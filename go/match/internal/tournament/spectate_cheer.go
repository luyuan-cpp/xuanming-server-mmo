package tournament

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	matchpb "proto/match"

	redv9 "github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
)

const (
	// SpectateCheerCooldownMs 单观众观战预设喝彩冷却毫秒(5 秒防刷屏)。
	SpectateCheerCooldownMs uint64 = 5000
	// spectateCheerRingLimit 单场保留的近期喝彩条数上限(按递增 seq 读取)。
	spectateCheerRingLimit = 32
	// spectateCheerInitialReturn after_seq=0 时首次拉取返回最近条数上限。
	spectateCheerInitialReturn = 12
	// spectateCheerIdleTTL 一场最后一条喝彩之后,人气与近期队列再保留多久。
	spectateCheerIdleTTL = 2 * time.Hour
	// maxSenderNameRunes 喝彩展示名最大截断字符数。
	maxSenderNameRunes = 16
)

// SpectateCheerSnapshot 单次提交或拉取返回的权威观战喝彩状态。
type SpectateCheerSnapshot struct {
	BattleID        uint64
	CountA          uint64
	CountB          uint64
	CooldownUntilMs uint64
	RecentCheers    []*matchpb.TournamentSpectateCheerItem
	ServerTimeMs    uint64
}

// SpectateCheerHub 管理锦标赛 L0/L1/L2 通用观战预设喝彩的权威双边计数、5 秒限流与有界近期队列。
// 状态全在 match 私有 Redis,进程内不留数据:观众的发送与拉取落到哪个副本,看到的人气与 seq 都是同一份。
type SpectateCheerHub struct {
	redis redv9.UniversalClient
}

func NewSpectateCheerHub(matchRedis redv9.UniversalClient) *SpectateCheerHub {
	return &SpectateCheerHub{redis: matchRedis}
}

// 一场的键共用 hash tag {battle_id},落在同一个 slot,才能在一段 Lua 里原子更新。
func cheerRoomKey(battleID uint64) string { return fmt.Sprintf("spectate:cheer:room:{%d}", battleID) }
func cheerRecentKey(battleID uint64) string {
	return fmt.Sprintf("spectate:cheer:recent:{%d}", battleID)
}
func cheerCooldownKey(battleID, playerID uint64) string {
	return fmt.Sprintf("spectate:cheer:cooldown:{%d}:%d", battleID, playerID)
}

// recordCheerLua 原子记一条喝彩:占住本人冷却(到点由 Redis 自己过期)、给所选一边加一、取下一个 seq、
// 追加到有界近期队列并续期。返回 1 = 已记下;0 = 还在冷却,什么都没改。
//
// KEYS: 1=人气与 seq(hash) 2=近期喝彩(list,元素是 "<seq>:<喝彩原件>") 3=本人冷却(string,值是冷却结束毫秒)
// ARGV: 1=冷却结束毫秒 2=冷却毫秒 3=人气字段 4=喝彩原件 5=近期队列保留的起点下标 6=空闲保留秒数
var recordCheerLua = redv9.NewScript(`
if not redis.call('SET', KEYS[3], ARGV[1], 'NX', 'PX', ARGV[2]) then
  return 0
end
redis.call('HINCRBY', KEYS[1], ARGV[3], 1)
local seq = redis.call('HINCRBY', KEYS[1], 'seq', 1)
redis.call('RPUSH', KEYS[2], seq .. ':' .. ARGV[4])
redis.call('LTRIM', KEYS[2], ARGV[5], -1)
redis.call('EXPIRE', KEYS[1], ARGV[6])
redis.call('EXPIRE', KEYS[2], ARGV[6])
return 1
`)

// Send 记一条观战预设喝彩,短语与阵营白名单由调用方先校验。cooldownHit 表示发送者还在冷却,这一条没有记。
// 两种结果都返回当前人气与最近若干条:客户端下次只拉 seq 更大的,只回自己这一条的话,上次拉取之后别人发的就永远漏掉了。
func (h *SpectateCheerHub) Send(ctx context.Context, battleID, playerID uint64, senderName string, phraseID, side uint32, nowMs uint64) (snapshot SpectateCheerSnapshot, cooldownHit bool, err error) {
	payload, err := proto.Marshal(&matchpb.TournamentSpectateCheerItem{
		PhraseId:   phraseID,
		Side:       side,
		SenderName: sanitizeCheerSenderName(senderName),
		CreatedMs:  nowMs,
	})
	if err != nil {
		return SpectateCheerSnapshot{}, false, err
	}
	countField := "count_a"
	if side != 0 {
		countField = "count_b"
	}
	recorded, err := recordCheerLua.Run(ctx, h.redis,
		[]string{cheerRoomKey(battleID), cheerRecentKey(battleID), cheerCooldownKey(battleID, playerID)},
		nowMs+SpectateCheerCooldownMs, SpectateCheerCooldownMs, countField, payload,
		-spectateCheerRingLimit, int(spectateCheerIdleTTL/time.Second),
	).Int()
	if err != nil {
		return SpectateCheerSnapshot{}, false, err
	}
	snapshot, err = h.Snapshot(ctx, battleID, playerID, 0, nowMs)
	return snapshot, recorded == 0, err
}

// Snapshot 只读查询某场战斗当前观战人气与 seq > afterSeq 的新增喝彩。
func (h *SpectateCheerHub) Snapshot(ctx context.Context, battleID, playerID, afterSeq, nowMs uint64) (SpectateCheerSnapshot, error) {
	pipe := h.redis.Pipeline()
	room := pipe.HGetAll(ctx, cheerRoomKey(battleID))
	recent := pipe.LRange(ctx, cheerRecentKey(battleID), 0, -1)
	// 冷却键放最后:没在冷却时 GET 回 redis.Nil,而 Exec 返回第一个错误,前两条真出错就不会被它盖住。
	cooldown := pipe.Get(ctx, cheerCooldownKey(battleID, playerID))
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redv9.Nil) {
		return SpectateCheerSnapshot{}, err
	}
	snapshot := SpectateCheerSnapshot{
		BattleID:        battleID,
		CountA:          parseCheerNumber(room.Val()["count_a"]),
		CountB:          parseCheerNumber(room.Val()["count_b"]),
		CooldownUntilMs: parseCheerNumber(cooldown.Val()),
		ServerTimeMs:    nowMs,
	}
	for _, entry := range recent.Val() {
		seqText, payload, _ := strings.Cut(entry, ":")
		item := &matchpb.TournamentSpectateCheerItem{}
		if err := proto.Unmarshal([]byte(payload), item); err != nil {
			return SpectateCheerSnapshot{}, fmt.Errorf("decode spectate cheer battle=%d seq=%s: %w", battleID, seqText, err)
		}
		if item.Seq = parseCheerNumber(seqText); item.Seq > afterSeq {
			snapshot.RecentCheers = append(snapshot.RecentCheers, item)
		}
	}
	if extra := len(snapshot.RecentCheers) - spectateCheerInitialReturn; afterSeq == 0 && extra > 0 {
		snapshot.RecentCheers = snapshot.RecentCheers[extra:]
	}
	return snapshot, nil
}

// parseCheerNumber 读 recordCheerLua 写下的十进制数;键或字段还不存在时是空串,按 0 算。
func parseCheerNumber(raw string) uint64 {
	n, _ := strconv.ParseUint(raw, 10, 64)
	return n
}

// sanitizeCheerSenderName 截断喝彩者公开展示名。缺名字就下发空串,客户端显示本地化占位。
func sanitizeCheerSenderName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	runes := []rune(trimmed)
	if len(runes) > maxSenderNameRunes {
		return string(runes[:maxSenderNameRunes])
	}
	return trimmed
}
