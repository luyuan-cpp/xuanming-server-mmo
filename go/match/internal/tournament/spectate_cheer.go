package tournament

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	matchpb "proto/match"

	"shared/safego"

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
	// cheerFlushInterval 每个副本把同一场的喝彩攒这么久再一起写。
	cheerFlushInterval = 100 * time.Millisecond
	// cheerFlushTimeout 写一批的上限:查名字、写 Redis、读回近况。
	cheerFlushTimeout = 3 * time.Second
	// maxSenderNameRunes 喝彩展示名最大截断字符数。
	maxSenderNameRunes = 16
)

var errCheerFlushUnfinished = errors.New("spectate cheer batch was not written")

// CheerRoom 一场此刻的双边人气与近期喝彩(seq 升序)。多个请求共用同一份,只读。
type CheerRoom struct {
	CountA uint64
	CountB uint64
	Recent []*matchpb.TournamentSpectateCheerItem
}

// After 取 seq > afterSeq 的喝彩;首次拉取(afterSeq=0)至多给最近 spectateCheerInitialReturn 条。
func (r *CheerRoom) After(afterSeq uint64) []*matchpb.TournamentSpectateCheerItem {
	first := sort.Search(len(r.Recent), func(i int) bool { return r.Recent[i].Seq > afterSeq })
	if afterSeq == 0 {
		first = max(first, len(r.Recent)-spectateCheerInitialReturn)
	}
	return r.Recent[first:]
}

// cheerBatch 本副本正在攒的一批喝彩。done 关上以后 room 与 err 才可读。
type cheerBatch struct {
	countA, countB uint64
	items          []*matchpb.TournamentSpectateCheerItem // 只留最后 spectateCheerRingLimit 条:更早的写进去也马上被挤掉
	senders        []uint64                               // 与 items 一一对应
	done           chan struct{}
	room           *CheerRoom
	err            error
}

// SpectateCheerHub 管理锦标赛 L0/L1/L2 通用观战预设喝彩的权威双边计数、5 秒限流与有界近期队列。
// 状态全在 match 私有 Redis:观众的发送与拉取落到哪个副本,看到的人气与 seq 都是同一份。
//
// 一场的人气与近期队列在同一个 slot 上,逐条写的话热门决赛的写入量跟着观众数涨,加副本也分不开。所以每个副本把同一场的喝彩
// 攒 cheerFlushInterval 一起写:每场每秒的写入次数至多是副本数的 10 倍,与观众数无关。发送者等到自己那一批写完才得到应答,
// 没写成就是没写成,不会先答成功再丢。进程内只有还没应答的这一批,副本停机时在途请求做完就空了。
type SpectateCheerHub struct {
	redis redv9.UniversalClient
	names func(ctx context.Context, players []uint64) map[uint64]string

	mu      sync.Mutex
	batches map[uint64]*cheerBatch
}

// NewSpectateCheerHub 建喝彩入口。names 批量查角色名(查不到的不在返回里),写入前每批只查一次。
func NewSpectateCheerHub(matchRedis redv9.UniversalClient, names func(ctx context.Context, players []uint64) map[uint64]string) *SpectateCheerHub {
	return &SpectateCheerHub{redis: matchRedis, names: names, batches: make(map[uint64]*cheerBatch)}
}

// 人气与近期队列共用 hash tag {battle_id},落在同一个 slot,才能在一段 Lua 里原子更新。
func cheerRoomKey(battleID uint64) string { return fmt.Sprintf("spectate:cheer:room:{%d}", battleID) }
func cheerRecentKey(battleID uint64) string {
	return fmt.Sprintf("spectate:cheer:recent:{%d}", battleID)
}

// 冷却按玩家分 slot:它是每次发送都要碰的键,跟着 {battle_id} 走就又全压在一场的那个 slot 上。
func cheerCooldownKey(battleID, playerID uint64) string {
	return fmt.Sprintf("spectate:cheer:cooldown:{%d}:%d", playerID, battleID)
}

// recordCheersLua 原子记一批喝彩:两边各加上这一批的条数,给要展示的每条取一个递增 seq、追加到有界近期队列,并续期。
//
// KEYS: 1=人气与 seq(hash) 2=近期喝彩(list,元素是 "<seq>:<喝彩原件>")
// ARGV: 1=A 边条数 2=B 边条数 3=近期队列保留的起点下标 4=空闲保留秒数 5...=喝彩原件
var recordCheersLua = redv9.NewScript(`
redis.call('HINCRBY', KEYS[1], 'count_a', ARGV[1])
redis.call('HINCRBY', KEYS[1], 'count_b', ARGV[2])
local base = redis.call('HINCRBY', KEYS[1], 'seq', #ARGV - 4) - #ARGV
for i = 5, #ARGV do
  redis.call('RPUSH', KEYS[2], (base + i) .. ':' .. ARGV[i])
end
redis.call('LTRIM', KEYS[2], ARGV[3], -1)
redis.call('EXPIRE', KEYS[1], ARGV[4])
redis.call('EXPIRE', KEYS[2], ARGV[4])
return 1
`)

// Send 记一条观战预设喝彩,短语与阵营白名单由调用方先校验。room 为 nil 且没有错误 = 还在冷却,这一条没有记;
// cooldownUntilMs 两种情况都是本人的冷却结束时刻。
// 记下时返回写完这一批之后的整份近况:客户端下次只拉 seq 更大的,只回自己这一条的话,上次拉取之后别人发的就永远漏掉了。
func (h *SpectateCheerHub) Send(ctx context.Context, battleID, playerID uint64, phraseID, side uint32, nowMs uint64) (room *CheerRoom, cooldownUntilMs uint64, err error) {
	cooldownUntilMs = nowMs + SpectateCheerCooldownMs
	taken, err := h.redis.SetNX(ctx, cheerCooldownKey(battleID, playerID), cooldownUntilMs, time.Duration(SpectateCheerCooldownMs)*time.Millisecond).Result()
	if err != nil {
		return nil, 0, err
	}
	if !taken {
		cooldownUntilMs, err = h.Cooldown(ctx, battleID, playerID)
		return nil, cooldownUntilMs, err
	}
	batch := h.join(battleID, playerID, &matchpb.TournamentSpectateCheerItem{PhraseId: phraseID, Side: side, CreatedMs: nowMs})
	select {
	case <-batch.done:
		return batch.room, cooldownUntilMs, batch.err
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
}

// join 把一条喝彩放进本副本这一场正在攒的那批;没有就新开一批,cheerFlushInterval 之后写出。
func (h *SpectateCheerHub) join(battleID, playerID uint64, item *matchpb.TournamentSpectateCheerItem) *cheerBatch {
	h.mu.Lock()
	defer h.mu.Unlock()
	batch := h.batches[battleID]
	if batch == nil {
		batch = &cheerBatch{done: make(chan struct{}), err: errCheerFlushUnfinished}
		h.batches[battleID] = batch
		safego.Go("match.spectate_cheer_flush", func() {
			defer close(batch.done)
			time.Sleep(cheerFlushInterval)
			h.mu.Lock()
			delete(h.batches, battleID) // 之后来的进下一批,这一批从这里起只有本 goroutine 在碰
			h.mu.Unlock()
			// 一批里有好几个人的喝彩,不跟着其中哪个请求的取消走。
			ctx, cancel := context.WithTimeout(context.Background(), cheerFlushTimeout)
			defer cancel()
			batch.room, batch.err = h.record(ctx, battleID, batch)
		})
	}
	if item.Side == 0 {
		batch.countA++
	} else {
		batch.countB++
	}
	batch.items, batch.senders = append(batch.items, item), append(batch.senders, playerID)
	if extra := len(batch.items) - spectateCheerRingLimit; extra > 0 {
		batch.items, batch.senders = batch.items[extra:], batch.senders[extra:]
	}
	return batch
}

func (h *SpectateCheerHub) record(ctx context.Context, battleID uint64, batch *cheerBatch) (*CheerRoom, error) {
	names := h.names(ctx, batch.senders)
	args := []any{batch.countA, batch.countB, -spectateCheerRingLimit, int(spectateCheerIdleTTL / time.Second)}
	for i, item := range batch.items {
		item.SenderName = sanitizeCheerSenderName(names[batch.senders[i]])
		payload, err := proto.Marshal(item)
		if err != nil {
			return nil, err
		}
		args = append(args, payload)
	}
	if err := recordCheersLua.Run(ctx, h.redis, []string{cheerRoomKey(battleID), cheerRecentKey(battleID)}, args...).Err(); err != nil {
		return nil, err
	}
	return h.Room(ctx, battleID)
}

// Room 读一场此刻的双边人气与近期喝彩。
func (h *SpectateCheerHub) Room(ctx context.Context, battleID uint64) (*CheerRoom, error) {
	pipe := h.redis.Pipeline()
	counts := pipe.HGetAll(ctx, cheerRoomKey(battleID))
	recent := pipe.LRange(ctx, cheerRecentKey(battleID), 0, -1)
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	room := &CheerRoom{CountA: parseCheerNumber(counts.Val()["count_a"]), CountB: parseCheerNumber(counts.Val()["count_b"])}
	for _, entry := range recent.Val() {
		seqText, payload, _ := strings.Cut(entry, ":")
		item := &matchpb.TournamentSpectateCheerItem{}
		if err := proto.Unmarshal([]byte(payload), item); err != nil {
			return nil, fmt.Errorf("decode spectate cheer battle=%d seq=%s: %w", battleID, seqText, err)
		}
		item.Seq = parseCheerNumber(seqText)
		room.Recent = append(room.Recent, item)
	}
	return room, nil
}

// Cooldown 本人在这一场的喝彩冷却到几时;没在冷却回 0。
func (h *SpectateCheerHub) Cooldown(ctx context.Context, battleID, playerID uint64) (uint64, error) {
	raw, err := h.redis.Get(ctx, cheerCooldownKey(battleID, playerID)).Result()
	if err != nil && !errors.Is(err, redv9.Nil) {
		return 0, err
	}
	return parseCheerNumber(raw), nil
}

// parseCheerNumber 读喝彩键里的十进制数;键或字段还不存在时是空串,按 0 算。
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
