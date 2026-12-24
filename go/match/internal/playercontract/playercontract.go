// Package playercontract 是 match 进程内"跨运行时玩家契约 key"的唯一实现:
// key 拼法、读取与解析、在线判定、经 gate Kafka 的下行推送。
//
// 为什么单独成包(docs/design/team-system.md §A.2):logic(排队 / 切磋 / 观战)与
// team(组队)都要读会话、位置、战斗锁并推送。这些原本是 logic 的未导出函数,
// team 引用不到,反向 import 又会成环;在 team 里手抄 key 拼法则让契约出现第二份
// 真相(AGENTS.md §11.2 DRY)。
//
// 依赖方向:logic → playercontract、team → playercontract;本包只依赖 svc / proto / shared,
// **不得** import logic 或 team。本包不记任何指标:推送结果由调用方记在各自的指标上
// (logic 记 match_kafka_push_total,team 记 team_push_total),互不串口径。
//
// 契约 key(写者都不是 match;match 只读,并且只经 svcCtx.PlayerRedis 读):
//
//	player:session:{<id>}    player_locator 写  PlayerSession protobuf
//	player:{<id>}:location   scene_manager 写   PlayerLocation protobuf
//	battle:lock:{<id>}       C++ scene 写       咨询性"是否在战斗中"(权威在 scene 的 InBattleComp)
//
// key 的唯一构造点在 shared/redisslot,跨语言金样也在那里;playercontract_test.go 再钉一遍 match 看到的字面量。
//
// 所有读函数都收 ctx:调用方的超时预算(team 的请求预算、推送批次预算)必须能截断
// Redis 往返。不关心预算的旧调用点传 context.Background(),单次读写受句柄的读写超时约束。
package playercontract

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"match/internal/svc"

	matchpb "proto/match"
	plpb "proto/player_locator"
	smpb "proto/scene_manager"

	"github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"
	"shared/kafkautil"
	"shared/redisslot"
)

// SessionKey 返回 player_locator 维护的会话键(值为 PlayerSession protobuf)。
func SessionKey(playerId uint64) string {
	return redisslot.SessionKey(playerId)
}

// LocationKey 返回 scene_manager 维护的玩家位置权威键(值为 PlayerLocation protobuf;
// 写者 go/scene_manager changesceneutil.go,契约记录见 cross-zone-matchmaking.md §5.4)。
func LocationKey(playerId uint64) string {
	return redisslot.LocationKey(playerId)
}

// BattleLockKey 返回 C++ scene 写的战斗锁键(值是 battle_id);match 只做咨询性读取(IsBattleLocked)。
func BattleLockKey(playerId uint64) string {
	return redisslot.BattleLockKey(playerId)
}

// ErrPlayerOffline 表示推送目标没有 ONLINE 会话(键不存在,或处于断线 / 离线态)。
// 调用方用 errors.Is 区分"不在线"(至多一次投递下的正常情况)与 Redis / Kafka 故障。
var ErrPlayerOffline = errors.New("player is offline")

// ParseSession 解析一条 player:session:{id} 的原始值。raw 为空串(键不存在,
// 包括 MGET 的缺失项)返回 (nil, nil);反序列化失败返回错误。
// 批量读(MGET)的调用方用它逐项解析,与 LoadSession 共用同一份解析。
func ParseSession(raw string) (*plpb.PlayerSession, error) {
	if raw == "" {
		return nil, nil
	}
	session := &plpb.PlayerSession{}
	if err := proto.Unmarshal([]byte(raw), session); err != nil {
		return nil, fmt.Errorf("unmarshal PlayerSession: %w", err)
	}
	return session, nil
}

// LoadSession 读 player:session:{id}(照 guild online_status_resolver 的读法)。
// 键不存在返回 (nil, nil);Redis 错误原样返回、不包装,由调用方各自补上下文;反序列化失败返回错误。
func LoadSession(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64) (*plpb.PlayerSession, error) {
	raw, err := getContractKey(ctx, svcCtx, SessionKey(playerId))
	if err != nil {
		return nil, err
	}
	return ParseSession(raw)
}

// getContractKey 读一个契约 key,键不存在返回 ("", nil)。
func getContractKey(ctx context.Context, svcCtx *svc.ServiceContext, key string) (string, error) {
	raw, err := svcCtx.PlayerRedis.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return raw, err
}

// IsSessionOnline 判定会话在线:只有 SESSION_STATE_ONLINE 算在线。断线等重连
// (DISCONNECTING,player_locator 的 30s 宽限)期间 key 仍在但不算在线 ——
// 不弹挑战窗、不推组队邀请。nil 视为不在线。
func IsSessionOnline(session *plpb.PlayerSession) bool {
	return session != nil && session.State == plpb.PlayerSessionState_SESSION_STATE_ONLINE
}

// IsOfflineHosted 判定挂机月卡离线托管:会话断线等重连(托管期间 player_locator 按月卡续租,键一直在)且
// player:afk_pass:{id} 投影未到期(docs/design/afk-offline-hosted-battle.md)。权威在 scene 的 OfflineHostedIdentity,
// 这里只是开战预检;Redis 读失败返回 error,调用方 fail-closed。
func IsOfflineHosted(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64, session *plpb.PlayerSession) (bool, error) {
	if session == nil || session.State != plpb.PlayerSessionState_SESSION_STATE_DISCONNECTING {
		return false, nil
	}
	expiryMs, err := AfkPassExpiryMs(ctx, svcCtx, playerId)
	return expiryMs > uint64(time.Now().UnixMilli()), err
}

// AfkPassExpiryMs 读挂机月卡到期时刻(Unix 毫秒;0 = 没有月卡或值坏了,与 player_locator afkPassState 同口径)。
// 投影 player:afk_pass:{id} 由 scene 按已提交的存档写(秒)。Redis 读失败返回 error。
func AfkPassExpiryMs(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64) (uint64, error) {
	raw, err := getContractKey(ctx, svcCtx, redisslot.AfkPassKey(playerId))
	if err != nil || raw == "" {
		return 0, err
	}
	expiry, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, nil
	}
	return expiry * 1000, nil
}

// OfflineHostedAllowed 离线托管队员能不能跟队开这场战(afk-offline-hosted-battle.md §4):首领(boss_trial_kind != 0)一律不放;
// PVE 组队放行;单人 PVE 没有队长带,不放;其余(PVP)看配置 Team.OfflineHostedPvp。
func OfflineHostedAllowed(mode matchpb.MatchMode, bossTrialKind uint32, pvpEnabled bool) bool {
	if bossTrialKind != 0 {
		return false
	}
	switch mode {
	case matchpb.MatchMode_MATCH_MODE_PVE_TEAM:
		return true
	case matchpb.MatchMode_MATCH_MODE_PVE_SOLO, matchpb.MatchMode_MATCH_MODE_UNSPECIFIED:
		return false
	default:
		return pvpEnabled
	}
}

// LoadLocation 读 player:{id}:location。键不存在返回 (nil, nil):玩家不在线或还没进场。
// Redis 错误与反序列化失败都包装后返回。JoinQueue 取 zone、gather 定位 scene 节点、
// 观战取观众 zone、组队开战预检共用这一份解析。
func LoadLocation(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64) (*smpb.PlayerLocation, error) {
	raw, err := getContractKey(ctx, svcCtx, LocationKey(playerId))
	if err != nil {
		return nil, fmt.Errorf("read player location: %w", err)
	}
	if raw == "" {
		return nil, nil
	}
	loc := &smpb.PlayerLocation{}
	if err := proto.Unmarshal([]byte(raw), loc); err != nil {
		return nil, fmt.Errorf("unmarshal player location: %w", err)
	}
	return loc, nil
}

// IsBattleLocked 咨询性检查 battle:lock:{player_id}。权威判定仍在 scene 的 InBattleComp,
// 这里只是提前挡住明显不合法的请求。Redis 出错时返回 (true, err):fail-closed,
// 宁可拒绝排队 / 开战,也不能放进双战斗。
func IsBattleLocked(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64) (bool, error) {
	n, err := svcCtx.PlayerRedis.Exists(ctx, BattleLockKey(playerId)).Result()
	if err != nil {
		return true, fmt.Errorf("check battle:lock: %w", err)
	}
	return n == 1, nil
}

// BattleLockBattleID 读取 battle:lock:{player_id} 对应的战斗号（值由 scene 写为十进制 battle_id）。
// 键不存在返回 (0, false, nil)；存在返回 (battleId, true, nil)；Redis 出错按 fail-closed 返回 (0, true, err)。
func BattleLockBattleID(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64) (uint64, bool, error) {
	raw, err := svcCtx.PlayerRedis.Get(ctx, BattleLockKey(playerId)).Result()
	if errors.Is(err, redis.Nil) {
		return 0, false, nil
	}
	if err != nil {
		return 0, true, fmt.Errorf("read battle:lock: %w", err)
	}
	id, _ := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	return id, true, nil
}

// PushToPlayer 把 S2C 消息经 Kafka gate-cmd_g<N> 的 gate_node_id % P 号分区推给玩家客户端
// (cross-zone-matchmaking.md D6 下行路径)。共享收口 kafkautil.PushToPlayer 会 fail-closed
// 拒绝空 gate_instance_id(AGENTS.md §7 #2 防僵尸不变量)。
//
// 契约:
//   - 投递语义至多一次:目标没有 ONLINE 会话时不推,返回 ErrPlayerOffline;
//   - 读会话失败、序列化失败、Kafka 写失败返回错误(非 ErrPlayerOffline);
//   - ctx 同时约束读会话与 Kafka 写入,本函数**不另加超时**,预算由调用方给;
//     补偿 / 异步推送不要直接继承请求 ctx(请求结束即取消);
//   - 不记指标:match_kafka_push_total 由 logic 的 pushToPlayer 包装记(与改造前同口径),
//     team 只记 team_push_total(离线记 offline,不算 error);
//   - 线程安全:只读 svcCtx 上的共享句柄。
func PushToPlayer(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64, messageId uint32, msg proto.Message) error {
	session, err := LoadSession(ctx, svcCtx, playerId)
	if err != nil {
		return fmt.Errorf("read player session: %w", err)
	}
	if !IsSessionOnline(session) {
		return ErrPlayerOffline
	}

	body, err := proto.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal S2C message: %w", err)
	}

	err = kafkautil.PushToPlayer(ctx, svcCtx.Kafka, svcCtx.GateCommandBuilder, kafkautil.PlayerGateInfo{
		PlayerID:       playerId,
		SessionID:      session.SessionId,
		GateID:         session.GateId,
		GateInstanceID: session.GateInstanceId,
	}, messageId, body)
	if err != nil {
		logx.Errorf("[match] Push failed player=%d message_id=%d: %v", playerId, messageId, err)
		return err
	}
	return nil
}
