package logic

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	kafkacontracts "proto/contracts/kafka"
	game "scene_manager/generated/pb/game"
	"scene_manager/internal/constants"
	"scene_manager/internal/metrics"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"proto/scene_manager"
	"scene_manager/internal/svc"
	"shared/ownerauthority"
	"shared/ownerepoch"
	"shared/redisslot"
	"shared/tracing/kafkagotrace"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type EnterSceneLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	// assignGateForZone(ctx, svcCtx, targetZoneId, playerId):挑目标 zone 的 gate 并签
	// 绑定持票者的票据。字段化只为单测替换,真实实现是 AssignGateForZone。
	assignGateForZone func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error)
	// placementOrRouteAttempted:本次执行已经发出过(或可能已生效)一次落点写或一次路由 / 重定向推送。只用来填拒绝应答的
	// rejected_before_placement_or_route(EnterScene 的第一个 defer;口径见 proto 注释)。置位点就是写与推本身:
	// setLocationIdentityIfUnchanged 的调用点、placeLocation、routePlayerToGate、routeHostedPlayerToScene、sendRedirectToGate,
	// 以及会删 location 的 revokeUnqualifiedHolderOnLogin。
	// 以后新增落点写或推送,也要在发出之前置位;漏了,scene 在读不到 Redis 时可能盲踢一条已合法改绑到别处的会话
	// (docs/design/scene-enter-chain-residuals.md §15)。每次请求新建一个 EnterSceneLogic,不跨请求复用。
	placementOrRouteAttempted bool
	logx.Logger
}

const (
	enterSceneDedupeTTLSeconds    = 60
	enterSceneDedupeDonePrefix    = "done:"
	enterSceneDedupePendingPrefix = "pending:"
)

// enter_scene_rejected_total 的 reason 取值(本文件发出的:归属交接 / 跨 zone 传送,外加 scene_gone;
// 归属查询的三种 home_zone_* 在 home_zone.go)。
// 全部是固定字符串,低基数;玩家 id、标记原文只进日志。
//
// 换手门的 18 拆成三种,前缀统一为 handoff_pending:看总量用 reason=~"handoff_pending.*",
// 告警只盯后两种。不拆的话,生产配置(AllowUnsafeCrossNodeHandoff=false)下每一次跨节点换图的
// 第一跳都会 +1,这条指标的速率就只反映"换图有多频繁",看不出异常。
//
//	no_marker     预检时一份标记都没有。绝大多数是常规第一跳:源 scene 收到 18 才冻结 → 存盘 →
//	              写标记 → 重发(player_lifecycle.cpp StartTravelHandoff)。少数是源节点硬崩后留下
//	              的位置记录(标记永远不会出现,cross-zone-scene-travel.md §10.3 的已知限制)——
//	              这种要对照同期的放行量看:只拒不放才是异常。
//	stale_marker  有标记,但不是当前归属代际的(或写坏了)。源 scene 重发之后仍走到这里 = 它手里
//	              缓存的 epoch 已经不是 Redis 当前值(已被废黜),是要查的信号。也有常规来源:
//	              跨 zone 放行 / 疏散改派不删标记,旧标记在 300s TTL 内会被下一次跨节点换图的
//	              第一跳读到 —— 所以它的基线不是 0,但远低于 no_marker。
//	withdrawn     预检通过,落点 Lua 里再比时标记已被源 scene 撤回(应答超时 / 玩家退出)。
const (
	rejectReasonHandoffNoMarker    = "handoff_pending_no_marker"
	rejectReasonHandoffStaleMarker = "handoff_pending_stale_marker"
	rejectReasonHandoffWithdrawn   = "handoff_pending_withdrawn"
	// 跨 zone 传送指定的地图在目标 zone 没有任何世界频道,第一条腿在不可回头点之前拒绝。
	rejectReasonTravelMapUnavailable = "travel_map_unavailable"
	// 第二条腿:第一条腿记下的目标地图解析失败,已回落默认大世界(人照常落地,不是拒绝整个请求;
	// 记在这条指标上是因为"玩家指定的那张图"确实被拒了,而且它不该有稳定速率)。
	rejectReasonPendingMapFallback = "pending_map_fallback"
	// 短重连 / 顶号回原场景(resumeSceneOf):location 记的场景解析失败(副本已回收、属主节点已死且场景重建不了、
	// 读失败),已回落默认大世界 —— 与加回原场景之前的行为相同。人照常落地;记在这条指标上是因为"回到原处"没做到。
	rejectReasonResumeSceneFallback = "resume_scene_fallback"
	// destroy-while-entering:场景解析出来之后、预占人数之前被销毁(AtomicAddSceneMemberIfSceneExists
	// 返回 <0)。请求指定 scene_id 的进入才走这条预占路径;稳态应≈0,持续非 0 = 副本回收与进入在抢。
	rejectReasonSceneGone = "scene_gone"
	// 落点会话身份裁决(decidePlacementIdentity,scene-enter-chain-residuals.md §5.2 ①)拒绝,回私有码 25:
	// session_stale    请求代次比 location 记的旧:它所属的会话已被更新的登录取代(陈旧登录链、旧会话在途的换图)。
	//                  顶号竞态下偶发属正常。
	// session_conflict 代次相等而会话不同(违反 G2),应恒 0。
	rejectReasonSessionStale    = "session_stale"
	rejectReasonSessionConflict = "session_conflict"
	// wrong_zone:请求的 gate zone 不是本进程的 zone(control-plane-zone-scoping-20261105.md §3.3)。调用方只连本 zone 的
	// scene_manager,出现即说明发现键或前缀配错,应恒 0。
	rejectReasonWrongZone = "wrong_zone"
)

const luaDeleteEnterSceneDedupeIfValue = `
if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("DEL", KEYS[1])
end
return 0
`

const luaCompleteEnterSceneDedupe = `
if KEYS[2] ~= nil and redis.call('GET', KEYS[2]) ~= ARGV[4] then return 0 end
if redis.call("GET", KEYS[1]) == ARGV[1] then
    redis.call("SET", KEYS[1], ARGV[2], "EX", ARGV[3])
    return 1
end
return 0
`

func NewEnterSceneLogic(ctx context.Context, svcCtx *svc.ServiceContext) *EnterSceneLogic {
	return &EnterSceneLogic{
		ctx:               ctx,
		svcCtx:            svcCtx,
		assignGateForZone: AssignGateForZone,
		Logger:            logx.WithContext(ctx),
	}
}

func errResp(code uint32, msg string) *scene_manager.EnterSceneResponse {
	return &scene_manager.EnterSceneResponse{ErrorCode: code, ErrorMessage: msg}
}

func enterSceneRequestFingerprint(in *scene_manager.EnterSceneRequest) (string, error) {
	// correlation_id 与 login_generation 都不参与去重,进指纹都会把同一 request_id 的合法重试
	// 判成 IdempotencyConflict:
	//   - correlation_id 是"这一次发送"的标识,每次发送都不同;
	//   - login_generation 是 login 每条登录链铸一次的值(scene-enter-session-fence.md §3.3),
	//     login 对同一 request_id 的重试会重走登录链、铸出新值。命中缓存时重放首次应答、不补发
	//     路由是安全的:scene 上已放行的代次允许落后于会话记录(§3.1 G4),新代次已由 Bind 带给
	//     gate、由 gate 盖章转发(§4)。
	// 只对副本清零,不改入参(外层 defer 还要从 in 回显 correlation_id,路由事件要原样带
	// login_generation)。两者都为 0 时直接序列化 —— proto3 不序列化零值,不带它们的请求
	// 指纹与加字段之前逐字节相同,滚动升级期间新旧实例写下的去重条目互认。
	// owner_revision 是授权身份，必须保留：过户后复用同 request_id 不能重放卖家旧应答。
	target := in
	if in.CorrelationId != 0 || in.LoginGeneration != 0 {
		clone := proto.Clone(in).(*scene_manager.EnterSceneRequest)
		clone.CorrelationId = 0
		clone.LoginGeneration = 0
		target = clone
	}
	payload, err := (proto.MarshalOptions{Deterministic: true}).Marshal(target)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum[:]), nil
}

// EnterScene routes a player into a scene, managed by SceneManager.
func (l *EnterSceneLogic) EnterScene(in *scene_manager.EnterSceneRequest) (response *scene_manager.EnterSceneResponse, returnErr error) {
	// 授权修订必须来自 login/原 scene 链，不能从新目录反查后替迟到请求补权。
	// 在任何去重缓存、Redis 预占或落点变更前拒绝，旧请求不能借缓存绕过此闸。
	if in == nil || in.OwnerRevision == 0 {
		return nil, status.Error(codes.InvalidArgument, "the owner_revision of the original account role is missing")
	}
	currentRole, roleErr := lookupPlaceableRole(l.ctx, l.svcCtx, in.PlayerId)
	if roleErr != nil {
		return nil, roleErr
	}
	if currentRole.OwnerRevision != in.OwnerRevision {
		return nil, status.Error(codes.FailedPrecondition, "the owner_revision of the original role is no longer current")
	}
	if err := observeCurrentRevision(l.svcCtx, in.PlayerId, in.OwnerRevision); err != nil {
		return nil, status.Error(codes.Unavailable, "updating the role revision projection failed")
	}
	// 回显 player_id:scene 节点的异步应答回调靠它把结果对回发起玩家(传送 / 疏散要据此
	// 收尾)。放在 defer 里覆盖所有返回路径,包括去重缓存的重放。
	//
	// correlation_id 同理放在这里回显,而且必须放在这里:这个 defer 最先注册、最后执行(LIFO),
	// 晚于下面去重 defer 的缓存写入,所以缓存里不含它,重放时回显的是本次请求的值——
	// scene 节点只认"这一次发送"的号。
	// GO-2 的回滚回显(owner_epoch_after_rollback)**不**在这里填:它属于"那一次执行的结果",只出现在
	// ErrKafkaRoute 应答上,由两处回滚调用点直接写进应答。错误应答不进去重缓存(下面的去重 defer 只缓存
	// ErrorCode==0),所以它也不存在"跟缓存一起重放"的问题。它只供日志排障,不是源端的采纳凭证。
	// rejected_before_placement_or_route 也在这里填:它说的是"这一次执行"有没有写过 / 推过,只有拒绝应答才可能为 true;
	// 成功应答(含去重重放)恒 false。
	defer func() {
		if response != nil {
			response.PlayerId = in.PlayerId
			response.CorrelationId = in.CorrelationId
			response.RejectedBeforePlacementOrRoute = response.ErrorCode != 0 && !l.placementOrRouteAttempted
		}
	}()
	// 能在任何 Redis 预占或 location 写入之前判定的路由错误先判掉。
	// broker 错误只能在真正发送时得知，后面由 exact-value CAS 回滚。
	if in.GateId != "" {
		if l.svcCtx.Kafka == nil {
			return errResp(constants.ErrKafkaRoute, "Kafka route writer is unavailable"), nil
		}
		if _, err := strconv.ParseUint(in.GateId, 10, 32); err != nil {
			return errResp(constants.ErrInvalidGateID, fmt.Sprintf("invalid gate id %q: %v", in.GateId, err)), nil
		}
		// CLAUDE.md §7 不变量 2:发往 {type}-{id} topic 的消息必须填 target_instance_id
		// （目标节点 UUID），空值等于关闭防僵尸过滤。gate-{id} 这个 topic 名只带业务
		// node_id，而 node_id 会被回收复用：老 gate 崩了、新 gate 顶上同一个 id，
		// 老 gate 若还没彻底退出就会把这条 GateCommand 一起消费掉，把玩家踢/重定向到
		// 一个已经不属于它的会话上。GateInstanceId 是唯一能区分两代进程的字段。
		//
		// fail-closed 是安全的:全部真实调用方都已填该字段 —— gate C++ 在
		// client_session_handler.cpp 两处 set_gate_instance_id(node_uuid),
		// login 透传 sessionDetails.GetGateInstanceId(),场景侧 4 个
		// EnterSceneRequest 构造点也都填了(此前审计记录里说"还有两处没填"
		// 是把 GsEnterSceneRequest(scene↔scene S2S)误认成了本 RPC 的请求)。
		if in.GateInstanceId == "" {
			return errResp(constants.ErrInvalidGateID,
				"missing gate_instance_id (required for gate anti-zombie filtering)"), nil
		}
	}
	// 托管落点(enter_hosted_placement.go):不带 gate、要带断开那次登录的身份,同样在任何写之前判掉。
	if resp := l.rejectMalformedHostedPlacement(in); resp != nil {
		return resp, nil
	}
	// 路由不变量(docs/design/control-plane-zone-scoping-20261105.md §3.3、§4.3):C++ gate / scene 与 login 只连本 zone 的
	// scene_manager,请求的 gate zone 恒是本进程的 zone。不是的话是调用方连错了实例(发现键或前缀配错):本进程不能替
	// 别的 zone 解析场景、预占人数、改成员 —— 那些都是别的 zone 的控制域键。在任何写入之前、一个字节都不改地拒绝。
	// gate_zone_id = 0(调用方没填)不在这里拒,后面按原有口径处理。
	if in.GateZoneId != 0 && in.GateZoneId != l.svcCtx.Config.ZoneId {
		metrics.ObserveEnterSceneRejected(in.GateZoneId, rejectReasonWrongZone)
		l.Logger.Errorf("[EnterScene] request from gate zone %d reached the scene_manager of zone %d; rejected without any write: player=%d gate=%s",
			in.GateZoneId, l.svcCtx.Config.ZoneId, in.PlayerId, in.GateId)
		return errResp(constants.ErrInvalidGateID,
			fmt.Sprintf("gate zone %d is served by its own scene_manager (this process serves zone %d)", in.GateZoneId, l.svcCtx.Config.ZoneId)), nil
	}

	var dedupeKey string
	var dedupeOwner string
	var dedupeFingerprint string
	dedupeOwned := false
	defer func() {
		if !dedupeOwned {
			return
		}
		// pending 只是进行中占位。失败终态必须释放；成功终态则以 CAS 覆盖成
		// 完整 protobuf 响应。唯一 owner 防止旧请求超过 TTL 后误删/覆盖后来者。
		if returnErr != nil || response == nil || response.ErrorCode != 0 {
			if err := l.deleteEnterSceneDedupeIfValue(dedupeKey, dedupeOwner); err != nil {
				l.Logger.Errorf("Failed to release EnterScene deduplication reservation for failed request: key=%s err=%v", dedupeKey, err)
			}
			return
		}

		payload, err := proto.Marshal(response)
		if err != nil {
			l.Logger.Errorf("Failed to serialize EnterScene success response: key=%s err=%v", dedupeKey, err)
			_ = l.deleteEnterSceneDedupeIfValue(dedupeKey, dedupeOwner)
			return
		}
		cached := enterSceneDedupeDonePrefix + "v2:" + revisionText(in.OwnerRevision) + ":" + dedupeFingerprint + ":" + base64.StdEncoding.EncodeToString(payload)
		if _, err := playerRedisEval(l.svcCtx, luaCompleteEnterSceneDedupe, enterSceneDedupeCompleteKeys(in.PlayerId, in.RequestId),
			dedupeOwner, cached, enterSceneDedupeTTLSeconds, revisionText(in.OwnerRevision)); err != nil {
			l.Logger.Errorf("Failed to cache complete EnterScene success response: key=%s err=%v", dedupeKey, err)
		}
	}()

	// 0. REQUEST-LEVEL DEDUPLICATION: If caller provided a request_id,
	//    use Redis SET NX to guarantee at-most-once processing.
	if in.RequestId != "" {
		dedupStart := time.Now()
		var fingerprintErr error
		dedupeFingerprint, fingerprintErr = enterSceneRequestFingerprint(in)
		if fingerprintErr != nil {
			metrics.ObserveEnterSceneStage(in.GateZoneId, metrics.EnterSceneStageDedup, time.Since(dedupStart))
			return errResp(constants.ErrEncodeEvent, fmt.Sprintf("EnterScene request fingerprint failed: %v", fingerprintErr)), nil
		}
		// request_id 的唯一性只在玩家作用域内成立；不同玩家可能由不同客户端
		// 生成相同值，绝不能因此重放另一名玩家的路由或 redirect token。
		dedupeKey = redisslot.EnterSceneDedupKey(in.PlayerId, in.RequestId)
		dedupeOwner = enterSceneDedupePendingPrefix + dedupeFingerprint + ":" + uuid.NewString()
		for attempt := 0; attempt < 2 && !dedupeOwned; attempt++ {
			ok, err := playerRedisSetnxEx(l.svcCtx, dedupeKey, dedupeOwner, enterSceneDedupeTTLSeconds)
			if err != nil {
				metrics.ObserveEnterSceneStage(in.GateZoneId, metrics.EnterSceneStageDedup, time.Since(dedupStart))
				return errResp(constants.ErrRedis, fmt.Sprintf("EnterScene dedupe unavailable: %v", err)), nil
			}
			if ok {
				dedupeOwned = true
				break
			}

			existing, getErr := playerRedisGet(l.svcCtx, dedupeKey)
			if getErr != nil {
				// 键可能恰好在 SETNX 与 GET 之间过期；再尝试一次 SETNX。
				continue
			}
			if strings.HasPrefix(existing, enterSceneDedupePendingPrefix) {
				parts := strings.SplitN(strings.TrimPrefix(existing, enterSceneDedupePendingPrefix), ":", 2)
				if len(parts) == 2 && parts[0] != dedupeFingerprint {
					metrics.ObserveEnterSceneStage(in.GateZoneId, metrics.EnterSceneStageDedup, time.Since(dedupStart))
					return errResp(constants.ErrEnterSceneIdempotencyConflict,
						"request_id already used by a different EnterScene request"), nil
				}
				metrics.ObserveEnterSceneStage(in.GateZoneId, metrics.EnterSceneStageDedup, time.Since(dedupStart))
				return errResp(constants.ErrEnterSceneInProgress,
					"EnterScene with the same request_id is still running, retry later"), nil
			}
			if strings.HasPrefix(existing, enterSceneDedupeDonePrefix) {
				parts := strings.SplitN(strings.TrimPrefix(existing, enterSceneDedupeDonePrefix), ":", 4)
				if len(parts) == 4 && parts[0] == "v2" && (parts[1] != revisionText(in.OwnerRevision) || parts[2] != dedupeFingerprint) {
					metrics.ObserveEnterSceneStage(in.GateZoneId, metrics.EnterSceneStageDedup, time.Since(dedupStart))
					return errResp(constants.ErrEnterSceneIdempotencyConflict,
						"request_id already used by a different EnterScene request"), nil
				}
				var decodeErr error
				var payload []byte
				if len(parts) == 4 && parts[0] == "v2" && parts[1] == revisionText(in.OwnerRevision) {
					payload, decodeErr = base64.StdEncoding.DecodeString(parts[3])
				} else {
					decodeErr = fmt.Errorf("legacy done entry is not bound to the original revision and cannot be replayed directly")
				}
				cached := &scene_manager.EnterSceneResponse{}
				if decodeErr == nil {
					decodeErr = proto.Unmarshal(payload, cached)
				}
				if decodeErr == nil && cached.ErrorCode == 0 {
					metrics.ObserveEnterSceneStage(in.GateZoneId, metrics.EnterSceneStageDedup, time.Since(dedupStart))
					l.Logger.Infof("Replaying complete EnterScene success response: request_id=%s player=%d corr=%d", in.RequestId, in.PlayerId, in.CorrelationId)
					return cached, nil
				}
				l.Logger.Errorf("EnterScene deduplication cache corrupted; clearing before reexecution: key=%s err=%v", dedupeKey, decodeErr)
			}

			// 未知旧格式或损坏的 done 只能按“读到的精确值”删除，不能 DEL
			// 掉并发请求刚写入的新 owner。
			if err := l.deleteEnterSceneDedupeIfValue(dedupeKey, existing); err != nil {
				metrics.ObserveEnterSceneStage(in.GateZoneId, metrics.EnterSceneStageDedup, time.Since(dedupStart))
				return errResp(constants.ErrRedis, fmt.Sprintf("EnterScene dedupe repair failed: %v", err)), nil
			}
		}
		metrics.ObserveEnterSceneStage(in.GateZoneId, metrics.EnterSceneStageDedup, time.Since(dedupStart))
		if !dedupeOwned {
			return errResp(constants.ErrEnterSceneInProgress,
				"EnterScene state for the same request_id is changing, retry later"), nil
		}
	}

	// 1. Determine the target zone.
	//    - Caller provided zone_id: use it (explicit cross-zone teleport).
	//    - sceneId != 0, no zone_id: 场景在本 zone 就是本 zone(ownZoneOfScene 只查本 zone 的
	//      scene:{ctl:<z>}:<id>:node,docs/design/redis-cluster-all-domains-20261110.md §3.3)。不在本 zone(别的 zone 的,
	//      或不存在)当没有记录,与下一条同样定去向,不往场景所在的 zone 重定向。
	//    - sceneId == 0, no zone_id: 只跟随「落在具体节点上」的 PlayerLocation 的 zone
	//      (GO-5,见下方第 1b 步),否则 GateZoneId(首登 —— gate zone = home zone)。
	targetZoneId := in.ZoneId
	if targetZoneId == 0 && in.SceneId != 0 {
		targetZoneId = ownZoneOfScene(l.svcCtx, in.SceneId)
	}
	currentLoc, currentLocRaw, currentLocTag, locErr := locationForRevision(l.svcCtx, in.PlayerId, in.OwnerRevision)
	if locErr != nil {
		return errResp(constants.ErrRedis, fmt.Sprintf("read player location failed, EnterScene rejected: %v", locErr)), nil
	}
	// 本次请求对归属 epoch 的**唯一一次**观察。换手门的标记比对、落点 Lua 的 CAS
	// 期望值、同落点重连下发的值,全部用它 —— 决策与提交锚在同一个 epoch 上,
	// 观察之后任何并发 EnterScene 的推进都会让本次落点 CAS 失败(见 placePlayerLocation)。
	observedEpoch, epochErr := currentOwnerEpoch(l.svcCtx, in.PlayerId)
	if epochErr != nil {
		return errResp(constants.ErrRedis, fmt.Sprintf("read player owner epoch failed, EnterScene rejected: %v", epochErr)), nil
	}
	// 落点会话身份裁决(scene-enter-chain-residuals.md §5.2 ①)。用**观察到的原始** location —— 下面
	// Gone / Dead 过滤只决定换手门放不放过,会把 currentLoc / currentLocRaw 清空,这里先留一份:
	//   - observedLocRaw 是之后所有落点 Lua 的原文期望(expectObservedLocation),观察之后 location 被改写 /
	//     删除即回 19,判定与提交之间没有窗口;currentLocRaw 继续只作回滚基线。
	//   - 位置在跨区分支、自动选线预占、同节点补种、任何落点写与路由之前:拒绝时本请求只动过去重占位
	//     (上面的 defer 在错误应答时释放),没有别的东西要退,这正是 C++ 把 25 列进
	//     SmRejectedBeforeAnyPlacementWrite 的依据。
	// identityRecord 是放行时应写入 location 的身份:常规 / 跨区落点随 placementGuard 写入,samePlacement
	// 与 location 记的不同时单独写(第 4 步)。
	observedLocRaw := currentLocRaw
	identityVerdict, identityRecord := decidePlacementIdentity(identityOfLocation(currentLoc), currentLoc != nil,
		identityOfEnterRequest(in))
	metrics.ObservePlacementIdentity(metrics.PlacementIdentitySiteEnter, identityVerdict.String())
	if !identityVerdict.admits() {
		return l.rejectSupersededPlacement(in, targetZoneId, identityVerdict, identityOfLocation(currentLoc)), nil
	}
	currentZoneID := uint32(0)
	if currentLoc != nil {
		currentZoneID = currentLoc.ZoneId
		// 没有 zone_id 的历史记录:场景在本 zone 才认本 zone,否则仍当 zone 未知(§3.3,同第 1 步)。
		if currentZoneID == 0 && currentLoc.SceneId != 0 {
			currentZoneID = ownZoneOfScene(l.svcCtx, currentLoc.SceneId)
		}
	}
	// 持有者存活租约(holder_lease.go):下面三个判死接管点在各自的判定成立之后都要问一句「持有进程是不是还活着」。
	// 一次请求至多读一次,三个点共用结论(整 zone 下线时前两个点会先后成立,不重复读、不重复计数);
	// 只在 currentLoc 非 nil 时调用。
	var liveHolder struct{ checked, blocks bool }
	liveHolderBlocks := func(site string) bool {
		if !liveHolder.checked {
			liveHolder.checked = true
			liveHolder.blocks = liveHolderBlocksTakeover(l.svcCtx, l.Logger, in.PlayerId, currentZoneID,
				leaveReleaseEpoch(observedEpoch, currentLoc), site)
		}
		return liveHolder.blocks
	}
	// 合服 / 下线 zone 留下的陈旧 location:旧 zone 在 etcd 注册表里已经没有任何
	// 场景节点,就不存在「老节点还在存盘」这件事,下面两道交接门禁守护的对象已经
	// 消失。此时把它当作没有位置记录处理,否则玩家从两条腿(经源区 Gate 走
	// 重定向、经目标区 Gate 直接落点)都会被换手门(ErrHandoffPending:死掉的
	// 源永远写不出落盘标记)永久挡在门外。判定规则见 playerLocationOwnerGone
	// (只认注册表的正面证据,负载集为空不算);拿不准一律沿用原拒绝。
	// 注册表的证据还要过持有者存活租约这一关:整个 zone 和 etcd 失联、进程却都活着时,
	// 持有进程在续租,不能把它名下的玩家当成没有位置记录接走。下面两个判死接管点同理。
	if currentLoc != nil && l.playerLocationOwnerGone(currentLoc, currentZoneID) && !liveHolderBlocks(holderLeaseSiteStaleLocation) {
		l.Logger.Infof("Ignoring stale player location in offline zone: player=%d stale_zone=%d stale_node=%s stale_scene=%d gate_zone=%d target_zone=%d",
			in.PlayerId, currentZoneID, currentLoc.GetNodeId(), currentLoc.GetSceneId(), in.GateZoneId, targetZoneId)
		// raw 一并清空:route 失败回滚时 CAS 会把 key DEL 掉而不是把陈旧值写回去;
		// 正常落点则由第 6 步的 SET 直接覆盖。
		currentLoc, currentLocRaw, currentZoneID = nil, "", 0
	}
	// takenOverLoc:本次请求若是从一个已死节点手里接管玩家,记下那条旧位置,落点成功后要把
	// 旧场景的人数还回去。
	var takenOverLoc *scene_manager.PlayerLocation
	var takenOverZone uint32
	// takenOverReplaced:接管的原因是持有进程被同号新进程顶替(GO-3),而不是节点死亡。只决定计入哪条指标。
	takenOverReplaced := false
	// 同一件事的**节点级**版本:zone 还活着,但位置记录指向的那一个节点已经确认死亡、
	// 且再入屏障已过。死掉的节点永远写不出 handoff 标记,不放行的话它名下的玩家会被
	// ErrHandoffPending 永久挡在门外,只能等运维手工清 location —— 一次单节点崩溃变成
	// 一批玩家进不了游戏。判定规则与「为什么这样是安全的」见 playerLocationOwnerDead。
	// 持有进程还在续存活租约时不接管:位置记录原样留着,请求照旧走下面的换手门(18),等它存盘释放或进程退出。
	if currentLoc != nil && l.playerLocationOwnerDead(currentLoc, currentZoneID) && !liveHolderBlocks(holderLeaseSiteDeadOwnerTakeover) {
		// 计数不在这里记:这之后还有若干**可重试**的拒绝(home_zone 不可用、epoch 冲突、
		// 目标 zone 无可用节点),上游退避重试时同一名玩家会把它刷成实际接管数的好几倍,
		// 而这条指标的判据正是「和当时在线数对得上」。落点确认成功后再记,见函数末尾。
		l.Logger.Infof("Location owner node confirmed dead and reentry barrier elapsed; treating as unowned: player=%d dead_zone=%d dead_node=%s dead_scene=%d owner_epoch=%d gate_zone=%d target_zone=%d",
			in.PlayerId, currentZoneID, currentLoc.GetNodeId(), currentLoc.GetSceneId(), observedEpoch, in.GateZoneId, targetZoneId)
		// 与上面同理把 raw 清空。旧场景的人数留到本次落点**成功之后**再还(见函数末尾的
		// 接管收尾的 releaseSceneMember):拒绝 / 回滚路径上不能动它。
		takenOverLoc, takenOverZone = currentLoc, currentZoneID
		currentLoc, currentLocRaw, currentZoneID = nil, "", 0
	}
	// 同一件事的**进程实例级**版本(GO-3):节点号还在册,但在册的已是重启后复用该号的新进程,持有这名玩家的
	// 旧进程实例已从注册表消失且再入屏障已过。不放行的话,新进程按原 epoch 登记交接资格必被拒(同 E 不同实例),
	// 落点又是同物理节点、不铸新 epoch,玩家永远进不来。判定规则见 playerLocationOwnerReplaced(owner_replaced.go)。
	// 放行后的处理与上面完全相同:按无持有者落点、铸新 epoch,接管计数与旧场景人数归还走同一套。
	// 屏障未过、或 etcd 复核没做成时,一个字节都不改地回可重试的 17:照旧路由只会让同号新进程按原 epoch 登记、必被拒。
	// 走到这里还没有任何预占或写入(人数预占在第 3 步),直接返回即可。
	if currentLoc != nil {
		replaced, _ := l.playerLocationOwnerReplaced(in.PlayerId, currentLoc, currentZoneID, observedEpoch, barrierSiteReplacedOwnerTakeover)
		switch replaced {
		case ownerReplacedTakeover:
			// 被顶替的旧进程还在续存活租约(它只是和 etcd 失联,节点号被新进程拿走):实体还在它内存里,不接管。
			// 和屏障未过同样回可重试的 17:照旧路由会落到同号新进程上按原 epoch 登记,必被拒。
			if liveHolderBlocks(holderLeaseSiteReplacedOwnerTakeover) {
				return errResp(constants.ErrSceneReentryBarrier,
					"location owner process was replaced by a new process reusing its node id but still renews its holder lease; retry"), nil
			}
			l.Logger.Infof("[OwnerReplaced] Location owner process was replaced by a new process reusing its node id and the reentry barrier elapsed; treating as unowned: player=%d zone=%d node=%s scene=%d owner_epoch=%d gate_zone=%d target_zone=%d",
				in.PlayerId, currentZoneID, currentLoc.GetNodeId(), currentLoc.GetSceneId(), observedEpoch, in.GateZoneId, targetZoneId)
			takenOverLoc, takenOverZone, takenOverReplaced = currentLoc, currentZoneID, true
			currentLoc, currentLocRaw, currentZoneID = nil, "", 0
		case ownerReplacedBarrierPending:
			return errResp(constants.ErrSceneReentryBarrier,
				"location owner process was replaced by a new process reusing its node id; reentry barrier not elapsed, retry"), nil
		case ownerReplacedUnverified:
			return errResp(constants.ErrSceneReentryBarrier,
				"location owner process looks replaced but the etcd re-check did not complete; retry"), nil
		}
	}
	// 「等待落点」= 跨 zone 交接的第一条腿已经放行(location 只剩目标 zone 与
	// epoch,node_id 为空),目标 zone 还没落点。此刻**没有任何节点持有该玩家**:
	// 源 scene 在收到重定向应答后已销毁实体,目标节点还没被派到。两道换手门守护
	// 的对象(可能仍在写的旧持有者)不存在,所以第二条腿的落点、以及再次跨 zone
	// 重定向都直接放行,只按常规铸造 epoch + CAS 落点。
	awaitingPlacement := currentLoc != nil && currentLoc.GetNodeId() == "" && currentLoc.GetOwnerEpoch() != 0
	// 等待落点里记的目标地图只在重定向票据有效期内采用(第 3 步);票据过期仍未落地
	// = 传送失败(CZ-8),过期的记录不再参与任何去向决策。
	awaitingExpired := awaitingPlacement && awaitingPlacementExpired(currentLoc, time.Now())
	// 1b. 没有显式去向(ZoneId == 0,且没有能解析出 zone 的 SceneId)时的去向 —— GO-5 决定(cross-zone-scene-travel.md
	//     §12.3 GO-5 / §12.6):访客短暂断线后在重连窗口内重登回到原处,超出窗口或主动登出回家。
	//     「窗口」就是 login 现成的断线租约:租约内的重登(ShortReconnect / ReplaceLogin)由 login 发
	//     ZoneId = 0,去向交给这里按 scene_manager 自己的 location 决定,不靠客户端记忆;租约到期后
	//     location 已被 LeaveScene 删掉,干净登出同理,自然落回 gate zone(= 回家)。
	//   - location 落在具体节点上(node_id 非空):跟随它的 zone。不是 gate zone 就走第 2 步的跨区
	//     重定向;目标就是玩家所在 zone,属 R7 a)「只送连接」,归属不动。
	//   - location 是「等待落点」(node_id 为空,跨 zone 传送途中):**不牵引**,按 gate zone 落点。
	//     传送途中断线、重连按「回到最后稳定位置」处理,等于这次传送作废;等待落点没有持有者,
	//     在 gate zone 落点照常铸造 + CAS,第 3b 步仍按传送残留查归属(GO-1 纵深防御)。
	//     牵引的话,第二条腿持续失败(目标 zone 落不了地)时每次从 gate zone 登录都会被送去目标
	//     zone 再失败一次,来回重定向直到票据过期。这取代了旧的 R8「等待落点在票据有效期内牵引
	//     去向」:R8 从此不可达,过期与否对去向不再有区别。
	//   - 没有 location,或它已被上面的 playerLocationOwnerGone / playerLocationOwnerDead 过滤掉:
	//     GateZoneId(不变)。
	//   跟随的是 location 里记的 zone_id(与旧语义相同);zone_id 为 0 的历史记录不跟随,按 gate zone。
	if targetZoneId == 0 {
		if currentLoc != nil && currentLoc.GetNodeId() != "" && currentLoc.ZoneId != 0 {
			targetZoneId = currentLoc.ZoneId
		}
	}
	if targetZoneId == 0 {
		targetZoneId = in.GateZoneId
	}

	// 2. CROSS-ZONE CHECK —— 必须在解析目标场景**之前**决定。
	//    Gate 不在目标 zone 时,本进程只负责把玩家送到目标 zone 的 Gate;目标
	//    场景由第二条腿上目标 zone 自己的 EnterScene 解析。若先解析再重定向,
	//    目标 zone 的过渡窗口(频道尚未建好 / 节点刚换代)会让第一条腿死在
	//    ErrNoAvailableNode 上,玩家永远到不了目标区 —— 这正是合服后源区
	//    玩家登录卡死的路径。这里不做任何预占,所以也没有需要成对释放的人数。
	crossZoneRedirect := in.GateZoneId != 0 && targetZoneId != 0 && in.GateZoneId != targetZoneId
	if crossZoneRedirect && in.HostedPlacement {
		// 托管落点没有 gate 可重定向,第二条腿也没有客户端去连:只限本 zone。此刻还没有任何预占与写入。
		return l.rejectHostedPlacementAcrossZones(in, targetZoneId), nil
	}
	if crossZoneRedirect {
		// 重定向分两种,只有第二种动归属:
		//  a) 目标 zone 就是玩家现在所在的 zone(访客掉线后从别区 gate 登录、或等待
		//     落点的玩家换了入口):只是把**连接**送过去,归属没变 —— 不过门、不写
		//     location、不铸造;第二条腿在目标 zone 里按同落点重连 / 常规换手门处理。
		//  b) 玩家要**离开**现在所在的 zone:某个节点可能仍持有并在写这名玩家,放行
		//     的唯一凭据是源 scene 已为当前 epoch 写出「已落盘」标记(CZ-4 第二道门)。
		//     放行 = 把 location 改成目标 zone 的「等待落点」。等待落点的位置没有
		//     持有者,不用过门;陈旧位置已在上面被过滤成 nil。
		//  没有位置记录(干净登出后的首次落点)同样只送连接,由第二条腿铸造。
		//  currentZoneID == 0(旧位置无法确定 zone)≠ 任何目标 zone,按 b) 过门,fail-closed。
		leavingZone := currentLoc != nil && currentZoneID != targetZoneId
		// 真的要动归属的放行(无论是否指定地图),在不可回头点之前先**只读**看一眼这张图在目标 zone
		// 开没开(CZ-5:失败要回源 scene 解冻并回 tip)。过了这一步就要铸 epoch、写等待落点、发 124,
		// 源 scene 随即销毁实体 —— 地图问题留到第二条腿才发现,玩家已经没有"原地"可回。
		// 与上面「不先解析场景」的约束不冲突:那条约束防的是预占式解析把**登录**重定向卡死在目标区的
		// 过渡窗口里;这里只看频道集合是否为空、不解析不预占,过渡窗口(频道在、暂时不可用)照常放行。
		// 没指定地图(scene_conf_id = 0,proto 明文支持:由目标 zone 挑默认大世界;DevAutoPilot / robot、
		// 以及要动归属的 login 重定向都是这个形态)同样要查:第二条腿对 conf=0 只找默认大世界、不回落,
		// 这里放过一张没开的默认大世界,玩家就会在源实体已销毁之后落不了地。口径见 rejectTravelToUnopenedMap。
		// 只送连接(!leavingZone)的重定向不写等待落点,不查。
		if leavingZone {
			if resp := l.rejectTravelToUnopenedMap(in, targetZoneId); resp != nil {
				return resp, nil
			}
		}
		// 同样在不可回头点之前:要动归属的放行先确认玩家**有** player_route 映射。第二条腿的 gate zone
		// 是目标 zone,「未映射 = 首登,按 gate zone」在那里等于把访客的存盘写进目标 zone 的库(§6
		// 不变量 2),而且零报错;到第二条腿才拒,玩家已被源 scene 销毁、落不了地。在这里拒,源 scene
		// 收到错误应答后 epoch 未变 → 解冻并回 tip(player_lifecycle.cpp ResolveTravelOutcome),玩家
		// 不受损。放在换手门之前:它是纯只读的前置条件,与标记就没就绪无关,没理由让一个注定过不去的
		// 请求先拿一次 18。查到的值本身用不上(第二条腿自己再查),这里只要「有映射」。
		// 未映射 / 映射为 0 / 查询失败都回 ErrHomeZoneUnavailable。只读,一个字节都不改。
		// 只送连接的重定向(!leavingZone,含 login 首登的 RedirectOnEnter)不动归属,不查。
		// 有意**不看** in.GateId(与 3b「没有 GateId 就不查」不同):3b 查的是要写进路由事件的值,没有
		// GateId 就没有消费者;这里查的是放行的前提 —— 等待落点无论有没有 GateId 都会写
		// (handleCrossZoneRedirect 只是不推 Redirect 事件),第二条腿的归属由它决定。
		if leavingZone {
			if _, hzResp := l.resolveHomeZone(in, homeZoneUnmappedRejectsTravel); hzResp != nil {
				return hzResp, nil
			}
		}
		// 目标地图随等待落点一起记下:第二条腿是目标 zone 的 login 发来的 EnterScene,不带地图。
		// 会话身份随等待落点一起写;原文期望用观察原文(陈旧 zone 被过滤成 nil 时观察原文仍在,落点 Lua
		// 要求它没被改过)。
		guard := placementGuard{observedEpoch: observedEpoch, mint: true, pendingSceneConfID: in.SceneConfId,
			identity: identityRecord, expectLoc: expectObservedLocation(observedLocRaw), ownerRevision: in.OwnerRevision, observedTag: currentLocTag}
		if leavingZone && !awaitingPlacement {
			resp, grant := l.requireHandoffCommitted(in, currentLoc, currentZoneID, targetZoneId, observedEpoch, "cross-zone redirect")
			if resp != nil {
				return resp, nil
			}
			guard.mint, guard.requiredMarker = grant.committed, grant.marker
		}
		crossStart := time.Now()
		resp, redirErr := l.handleCrossZoneRedirect(in, targetZoneId, currentLoc, currentLocRaw, currentZoneID,
			crossZonePlacement{place: leavingZone, guard: guard})
		metrics.ObserveEnterSceneStage(targetZoneId, metrics.EnterSceneStageCrossZone, time.Since(crossStart))
		// 跨 zone 第一条腿凭标记放行、等待落点已提交:同上,比值告警的分母。
		if redirErr == nil && resp.GetErrorCode() == 0 && guard.requiredMarker != "" {
			metrics.ObserveEnterSceneHandoffAdmitted(targetZoneId)
		}
		return resp, redirErr
	}

	// 2b. 玩家主动选线的预检(world-channel-switch.md §4.4,实现见 channel_pick.go)。
	//     只对 scene 节点客户端入口置位的请求生效;不置位的请求(自动选线、队伍跟随、镜像、疏散、登录、
	//     跨节点交接的重发)整段跳过,行为与加这段之前逐字节相同。
	//     放在这里:location 已读、陈旧位置已过滤,还没有任何预占与写入,也早于第 3 步的死节点改派
	//     和换手门 —— 预检纯只读,拒绝时没有东西要成对释放。
	//     预检只在第一跳做:跨节点切线的第一跳必拿 18,scene 节点存盘写标记后重发的那一条不带
	//     client_channel_pick,直接放行;所以冷却要记在第一跳上 —— 最终应答是 0 或 18 都起算
	//     (理由见 channelSwitchStartsCooldown)。defer 读的是具名返回值,覆盖其后所有返回路径。
	if in.ClientChannelPick && in.SceneId != 0 {
		pickResp, chargeCooldown := l.checkClientChannelPick(in, currentLoc, targetZoneId)
		if pickResp != nil {
			return pickResp, nil
		}
		if chargeCooldown {
			defer func() {
				if channelSwitchStartsCooldown(response, returnErr) {
					l.startChannelSwitchCooldown(in.PlayerId)
				}
			}()
		}
	}

	// 3. Resolve the target scene (sceneId + nodeId).
	//    跨 zone 传送的第二条腿:请求本身不带地图(目标 zone 的 login 不知道玩家要去哪张图),
	//    用第一条腿记在「等待落点」里的目标地图。只在这条记录仍然有效、且就是指向本次落点的
	//    zone 时采用;请求自己指定了场景 / 地图则以请求为准。
	sceneConfID := in.SceneConfId
	// confFromPending:这次要解析的地图不是请求指定的,而是第一条腿记下的。它决定解析失败时能不能回落。
	confFromPending := false
	if awaitingPlacement && !awaitingExpired && currentZoneID == targetZoneId &&
		in.SceneId == 0 && sceneConfID == 0 {
		sceneConfID = currentLoc.GetPendingSceneConfId()
		confFromPending = sceneConfID != 0
	}
	resolveStart := time.Now()
	// 3a. 短重连 / 顶号回原场景(resumeSceneOf,docs/design/player-connection-lost-hold.md §6)。解析成功通常就是下面
	//     第 4 步的同落点重连:断线保留中的实体还在原节点、原场景,直接接回。解析失败回落默认大世界,与加这一步之前
	//     相同;resolveSceneForEnter 对指定 scene_id 不做预占,失败时没有需要成对释放的人数。再入屏障未到不回落,
	//     照旧回可重试的 ErrSceneReentryBarrier:回落也只会撞上死节点的换手门(18),等屏障过了按死节点接管才对。
	resumeSceneID := resumeSceneOf(in, sceneConfID, currentLoc, awaitingPlacement, currentZoneID, targetZoneId)
	if resumeSceneID != 0 {
		// 原场景是正在回收的频道(缩容摘线时写的 scene:{ctl:<z>}:<id>:draining):排空自己会把人改派到默认大世界
		// (sweepDrainingWorldChannels 每拍对还有人的频道发 DestroyScene),回进去只会再被搬一次,直接按排空的去向走。
		// 标记读不到同样回落:回落就是加回原场景之前的行为,不会更糟。只多一次 EXISTS,只在短重连 / 顶号上发生。
		// resumeSceneOf 只在原场景就在目标 zone 时回它,所以标记按目标 zone 拼。
		if draining, drainErr := l.svcCtx.Redis.Exists(sceneDrainingKey(targetZoneId, resumeSceneID)); drainErr != nil || draining {
			metrics.ObserveEnterSceneRejected(targetZoneId, rejectReasonResumeSceneFallback)
			l.Logger.Infof("[Reconnect] Previous scene is draining or its draining mark is unreadable; using default world: player=%d zone=%d scene=%d draining=%v err=%v",
				in.PlayerId, targetZoneId, resumeSceneID, draining, drainErr)
			resumeSceneID = 0
		}
	}
	requestedSceneID := in.SceneId
	if resumeSceneID != 0 {
		requestedSceneID = resumeSceneID
	}
	// 疏散请求(源 scene 节点把玩家从要没了的场景里搬走,docs/design/scene-node-planned-drain.md §4.4)单独解析:
	// 原频道 → 同图 → 默认大世界,不选排空中的节点。它带 zone_id,不走上面的短重连回原场景;也不在等待落点上。
	resolveTarget := func() (uint64, string, bool, error) {
		if in.GetEvacuation() {
			return l.resolveEvacuationTarget(in, evacuationSourceNode(currentLoc, currentZoneID, targetZoneId), targetZoneId)
		}
		return l.resolveSceneForEnter(requestedSceneID, sceneConfID, targetZoneId, in.PlayerId)
	}
	sceneId, nodeId, reserved, err := resolveTarget()
	if err != nil && resumeSceneID != 0 && !errors.Is(err, ErrReentryBarrierPending) {
		metrics.ObserveEnterSceneRejected(targetZoneId, rejectReasonResumeSceneFallback)
		l.Logger.Infof("[Reconnect] Previous scene unavailable; falling back to default world: player=%d zone=%d scene=%d node=%s err=%v",
			in.PlayerId, targetZoneId, resumeSceneID, currentLoc.GetNodeId(), err)
		sceneId, nodeId, reserved, err = l.resolveSceneForEnter(0, 0, targetZoneId, in.PlayerId)
	}
	if err != nil && confFromPending {
		// 等待落点里记的地图解析不出来(两条腿之间频道被回收 / 节点全挂 / 满员,或第一条腿的只读检查
		// 因 Redis 抖动放过了一张没开的图):回落到默认大世界再试一次,**人必须能落地**。
		// 走到第二条腿的玩家已经被源 scene 销毁、没有"原地"可回;硬拒的话,等待落点在票据有效期
		// (redirectTokenTTLSeconds)内会把他每一次登录都牵回本 zone、读到同一个 pending 值、再失败
		// 一次,只能等过期。只对 pending 来的地图回落:请求自己指定的场景 / 地图解析失败仍然硬拒,
		// 那种请求的发起方还持有玩家,能把失败告诉他。
		// 第一次解析失败时 reserved 必为 false,没有需要成对释放的预占。
		metrics.ObserveEnterSceneRejected(targetZoneId, rejectReasonPendingMapFallback)
		l.Logger.Errorf("[Travel] Pending destination map unavailable; falling back to default world: player=%d target_zone=%d pending_scene_conf_id=%d err=%v",
			in.PlayerId, targetZoneId, sceneConfID, err)
		sceneId, nodeId, reserved, err = l.resolveSceneForEnter(0, 0, targetZoneId, in.PlayerId)
	}
	metrics.ObserveEnterSceneStage(targetZoneId, metrics.EnterSceneStageSceneResolve, time.Since(resolveStart))
	if err != nil {
		// 再入屏障未到是**可重试**的瞬时拒绝,不是"没有可用节点"。用独立错误码
		// 下发,上游才能区分「退避重试」与「这张图真的没节点了」。
		if errors.Is(err, ErrReentryBarrierPending) {
			return errResp(constants.ErrSceneReentryBarrier, err.Error()), nil
		}
		return errResp(constants.ErrNoAvailableNode, err.Error()), nil
	}
	if in.GateId != "" {
		if _, parseErr := strconv.ParseUint(nodeId, 10, 32); parseErr != nil {
			if reserved {
				l.releaseSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)
			}
			return errResp(constants.ErrInvalidNodeID,
				fmt.Sprintf("invalid scene node id %q: %v", nodeId, parseErr)), nil
		}
	}
	// 托管落点的事件要带目标节点的实例号(防僵尸);拿不到就在任何落点写之前可重试地拒绝(enter_hosted_placement.go)。
	hostedInstance := ""
	if in.HostedPlacement {
		instance, instanceResp := l.resolveHostedPlacementInstance(in, targetZoneId, nodeId)
		if instanceResp != nil {
			if reserved {
				l.releaseSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)
			}
			return instanceResp, nil
		}
		hostedInstance = instance
	}

	// 在任何旧场景扣减、ReleasePlayer、位置写入或 Gate 路由之前过换手门:跨节点
	// 进入新场景时旧节点可能仍在存盘,新节点会读到陈旧快照。放行凭据是源 scene
	// 为当前 epoch 写出的「已落盘」标记(CZ-4 第二道门,见 requireHandoffCommitted);
	// 已有位置记录的跨区重定向在第 2 步过的是同一道门,走到这里的都是同 zone 落点。
	//
	// NodeId 只在 zone 内唯一，不能只比较字符串。旧 zone 的 node "10" 与目标
	// zone 的 node "10" 仍是两个进程；若把它当同节点，会跳过 ReleasePlayer 并
	// 在没有落盘屏障时直接覆盖 location。仅以下两类能证明无需跨节点交接：
	//   1. scene_id/node_id 完全相同，且两边 zone 明确相同；
	//   2. 两边 zone 明确相同，且 node_id 相同的同节点切场景。
	// zone=0 的旧位置无法证明物理节点身份，按 fail-closed 处理，不回退到
	// 只比较 node_id 的歧义旧语义。等待落点的位置(node_id 为空)没有持有者,
	// 不算跨节点交接。
	samePlacement := currentLoc != nil && currentLoc.SceneId == sceneId && currentLoc.NodeId == nodeId &&
		currentZoneID != 0 && targetZoneId != 0 && currentZoneID == targetZoneId
	samePhysicalNode := currentLoc != nil && currentLoc.NodeId != "" && currentLoc.NodeId == nodeId &&
		currentZoneID != 0 && targetZoneId != 0 && currentZoneID == targetZoneId
	crossNodeHandoff := currentLoc != nil && !awaitingPlacement && !samePlacement && !samePhysicalNode
	// 换手门与 3b 归属查询都排在下面的同节点 owner_epoch 补种之前 —— 补种是本路径上对
	// location / owner_epoch 的**第一次写**,而 3b 的归属拒绝(ErrHomeZoneUnavailable)必须发生在
	// 任何这类写之前(player-storage-placement.md §8.2)。换手门只读(checkHandoffCommitted 只 GET
	// 标记),且与补种互斥(crossNodeHandoff 要求 !samePhysicalNode,补种要求 samePhysicalNode),
	// 挪到补种前面不改变任何一条请求的结局;放行凭据先记在 handoffGrant,guard 建好之后再套上。
	// 换手门仍在 3b 之前:跨节点换图的第一跳注定拿 18,没理由先为它查一次归属。
	var handoffGrant handoffVerdict
	if crossNodeHandoff {
		resp, grant := l.requireHandoffCommitted(in, currentLoc, currentZoneID, targetZoneId, observedEpoch, "scene handoff")
		if resp != nil {
			// 自动选择大世界频道会在 resolveSceneForEnter 内原子预占人数；拒绝
			// 请求时必须成对释放，不能让失败请求污染调度负载。
			if reserved {
				l.releaseSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)
			}
			// 登录撞上未释放的持有者(gate 崩溃后立刻从别的 gate 重登,location 指向挂着僵尸的旧节点):18 照回,
			// 回之前请持有节点按会话结束释放,否则要等旧会话清理到期才有人请它(location-release-binding.md §12)。
			// 只看「标记未就绪」的 18(无标记 / 非当前代);读标记失败(ErrRedis)不请。是否派发由
			// requestHolderReleaseForLogin 判定:只替最新的登录请求,scene 自发的请求一律不请。
			if resp.ErrorCode == constants.ErrHandoffPending &&
				l.requestHolderReleaseForLogin(in, currentLoc, currentZoneID, observedEpoch, identityVerdict) {
				// 请过释放之后:持有节点在当前代从未登记成功(拿不出资格)、且已过宽限时,由本服务带围栏撤销
				// (location-release-binding.md §17,unqualified_holder_revoke.go)。撤销与否都照回 18;撤销之后的重登看到
				// 没有 location,按无持有者落点铸造。
				l.revokeUnqualifiedHolderOnLogin(in, currentLoc, currentLocRaw, currentLocTag, currentZoneID, observedEpoch)
			}
			return resp, nil
		}
		handoffGrant = grant
	}

	// 3b. 归属 zone:随 RoutePlayerEvent 下发,scene 节点用它做入场归属核对(存盘不看它,落点由认领返回)。
	//     只有真的要发路由事件时才查;查不到(data_service 不可用)按可重试拒绝,
	//     不能带着 home_zone_id=0 把人派下去。
	//     「未映射 = 首登,按 gate zone」只对 gate zone 就是玩家所在 zone 的落点成立:没有任何位置
	//     记录的首次落点,或已有同 zone 位置记录的换图 / 重连(未回填的存量号一直这么存盘)。
	//     正在消费「等待落点」= 跨 zone 传送的第二条腿,gate zone 是目标 zone,未映射必须拒绝
	//     (纵深防御:第一条腿已经前置拒过,走到这里是两条腿之间映射丢了,或旧版本留下的记录)。
	//     过期的等待落点只要还被采用就同样拒:玩家此刻从哪个 zone 的 gate 进来都证明不了那就是他的
	//     归属。「被采用」= 没在上面被 playerLocationOwnerGone 过滤掉;等待落点所在 zone 已整 zone
	//     下线(注册表里没有任何节点)时 currentLoc 已是 nil,这里按首次落点回落 gate zone(该旁路只对未映射且已有
	//     等待落点的玩家可达,即旧版本遗留 / 映射丢失)。
	//     走到这里之前本请求只动过去重占位与场景预占(下面成对释放),location / owner_epoch 一个字节都没写。
	//     上面「拒绝先于任何写」只对要发路由的请求成立:既没有 GateId、也不是托管落点的请求不查归属,下面的第 6 步
	//     (铸 epoch + CAS 写 location)、第 6b 步(扣旧场景人数)与第 7b 步(跨节点时派发 ReleasePlayer)
	//     照常执行。TestEnterScene_HomeZoneNotQueriedWithoutGateRoute 钉住「不带 GateId 不发归属 RPC」。
	//     托管落点(hosted_placement)同样要发路由 —— 发给目标 scene 节点,它建实体要 home_zone —— 所以照查。
	var homeZoneID uint32
	if in.GateId != "" || in.HostedPlacement {
		unmappedPolicy := homeZoneUnmappedFallsBackToGateZone
		if awaitingPlacement {
			unmappedPolicy = homeZoneUnmappedRejectsTravel
		}
		hz, hzResp := l.resolveHomeZone(in, unmappedPolicy)
		if hzResp != nil {
			if reserved {
				l.releaseSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)
			}
			return hzResp, nil
		}
		homeZoneID = hz
	}

	// guard.mint:持有者换了才铸造。同节点换图持有者没换,不需要新代次。跨节点交接:过了标记门才铸;
	// dev 旁路下无标记放行时不铸,保持旧的竞态语义,让旧节点 ReleasePlayer 的释放存盘照常落地
	// (铸了之后新节点认领就把写权行的代次抬上去,旧节点的释放存盘必被拒,每次跨节点换图确定性回档)。
	//
	// 例外:同物理节点但观察到的 epoch 为 0(从未铸造过)也铸造(§12.6.9):go/db 拒绝代次为 0 的存盘和认领,
	// 持有节点手里必须有非 0 的值。路由到达后 EnterScene 第 0.5 步把缓存抬到新值(0 不覆盖、取 max),
	// 下一笔存盘带新值;持有者是自己,go/db 放行并抬代次(docs/design/player-save-direct-commit.md §4)。
	// epoch 为 0 的实体不会有在途交接(BeginTravelHandoff 在 epoch 为 0 时直接放弃,
	// requestedAtMs 不置位),DiscardStaleHandoffEntity 不会因更新的一代把它销毁。
	// 不这样做,「存量 location + 一直落回同节点」的玩家永远停在 0:帮会 B4c 让资产改动类 RPC 在
	// epoch == 0 时回 RETRY(fail-closed),这类玩家在换一次节点之前资产操作会一直 RETRY ——
	// B4c 依赖这一条。location 记的 epoch 非 0 的同节点落点仍不铸造(既有语义)。
	//
	// 判据看 location 记的 epoch,不要求键也读到 0(2026-11-12,zone-redis-regression-guard-20261022.md §4.3.4):
	// 键读到 M ≠ 0 而 location 记 0,按现有写入方只可能是上一次这种铸造之后走了 keep 回滚(只退 location,键停在铸出值)。
	// 那次铸造没确认落盘时 M 可能随 Redis 回退消失,不铸造就会把它原样下发 —— 正是两段回执要防的「下发没确认落盘的值」。
	// 所以再铸一次:新值 max(M+1, 墙钟)经 WAITAOF 确认之后才下发。推路由失败而路由其实已投递时,持有节点缓存着 M,
	// 新值更大,它按 max 采纳,存盘的写权行同一持有者照常放行。
	//
	// 反方向不能照搬:location 记的是上一次派给这个节点的路由事件所带的值,它非 0 而键读到 0,说明持有节点缓存
	// 着 N ≠ 0、只是键单独丢了(2026-10-12 起本地 compose 也改为 noeviction,K8s 一直是 noeviction,正常
	// 不会被单独淘汰;但手工 DEL 或共享库被误配成 allkeys-* 淘汰型(该键无 TTL,volatile-* 不会淘汰它)时
	// 读数相同,所以这条防御保留)。此时铸出 1,持有节点
	// 按 max 保留 N,这个键却停在 1,下一任持有者拿 1 认领被 go/db 判 STALE_OWNER,玩家进不了场。
	// 所以这种情形不铸造,并先按 location 记的 N 把键补种回去(SET NX),
	// 本次落点以 N 为观察值走不铸造的 CAS:location 继续记 N,路由事件带 N。
	// 只放过不补种是不够的:不铸造的落点把 location 的 epoch 写成观察值,0 会把 N 抹掉,之后在持有
	// 节点存盘之前的下一次同节点换图就与从未铸造过的玩家无从区分、照样铸造。
	// 补种没成功 = 观察之后这把键已存在:要么被并发请求写过(观察值 0 已过期),要么键值本身就是 "0"
	// 而 location 记着 N(按现有写入方 —— 铸造 / 不铸造 CAS / 回滚 Lua 都成对写 location 与键 ——
	// 构造不出来,但拿不准外部有没有单独写 "0" 的)。两种都直接回 19、不走落点:后一种若照常走不铸造的
	// CAS,"0" 比 "0" 会通过,location 里的 N 被抹成 0,正是上面要防的情形。前一种重试即收口;后一种
	// 会持续 19,直到持有节点干净登出把两边对齐 —— fail-closed 优先于抹掉 N。
	//
	// 已知残余(同节点 epoch 0 铸造):这次铸造不带 handoff 标记,luaMintEpochAndSetLocation 没有重放
	// 识别(只对标记铸造做,见 owner_epoch.go)。go-redis 在首发已执行、读超时后重发 EVAL 时,重发的
	// CAS 看到 epoch 已是铸出值 → 本次回 19:第 6 步退回目标场景预占人数、6b 不退旧场景人数、路由不发,
	// 两边人数各漂一次,location 短暂指向目标场景而持有节点仍在旧场景。频率 = 一次 Redis 读超时;
	// 客户端重试同落点重连 / 再次换图即收口。改动前同节点只走幂等的不铸造 CAS,这是本条新开的入口。
	// 同落点重连(samePlacement)在第 4 步提前返回、不走落点,仍原样下发观察值(存量玩家即 0,
	// 这类玩家要等一次换图 / 干净登出才会铸造,B4c 的资产 RPC 在此之前回 RETRY —— 已知残余);
	// 键丢失时它下发补种后的 N。
	if samePhysicalNode && observedEpoch == 0 && currentLoc.GetOwnerEpoch() != 0 {
		recordedEpoch := currentLoc.GetOwnerEpoch()
		reseeded, reseedErr := playerRedisSetnx(l.svcCtx, ownerepoch.OwnerEpochKey(in.PlayerId), strconv.FormatUint(recordedEpoch, 10))
		if reseedErr != nil {
			if reserved {
				l.releaseSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)
			}
			l.Logger.Errorf("[OwnerEpoch] owner_epoch key missing and backfill failed; rejecting same-node arrival: player=%d location_epoch=%d err=%v",
				in.PlayerId, recordedEpoch, reseedErr)
			return errResp(constants.ErrRedis, "owner epoch reseed failed; retry"), nil
		}
		if !reseeded {
			if reserved {
				l.releaseSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)
			}
			metrics.ObserveEnterSceneRejected(targetZoneId, "epoch_conflict")
			l.Logger.Errorf("[OwnerEpoch] Observed owner_epoch=0 while location records %d; key already exists during backfill, rejecting same-node arrival: player=%d node=%s",
				recordedEpoch, in.PlayerId, nodeId)
			return errResp(constants.ErrOwnerEpochConflict,
				"owner epoch changed while reseeding; retry"), nil
		}
		l.Logger.Errorf("[OwnerEpoch] owner_epoch key missing while location records %d: backfilling from location without minting epoch for same-node arrival: player=%d node=%s",
			recordedEpoch, in.PlayerId, nodeId)
		observedEpoch = recordedEpoch
	}
	// 走到这里 samePhysicalNode 为真时 currentLoc 必非 nil。只看 location 记的 0,键读到的是 0 还是 keep 回滚留下的铸出值
	// 都铸造(见上面「判据看 location 记的 epoch」一段)。
	sameNodeZeroMint := samePhysicalNode && currentLoc.GetOwnerEpoch() == 0
	// identity / expectLoc 见第 1 步之后的身份裁决:写入裁决给出的身份;原文期望显式取观察原文(无 location =
	// missing,否则 present),不留零值。死节点接管 / 陈旧 zone 把 currentLoc 清空,但观察原文仍在,落点同样
	// 要求它没被改过。
	guard := placementGuard{observedEpoch: observedEpoch, mint: !samePhysicalNode || sameNodeZeroMint,
		identity: identityRecord, expectLoc: expectObservedLocation(observedLocRaw), ownerRevision: in.OwnerRevision, observedTag: currentLocTag}
	if crossNodeHandoff {
		guard.mint, guard.requiredMarker = handoffGrant.committed, handoffGrant.marker
	}

	// 3d. 待确认回执(两段回执,zone-redis-regression-guard-20261022.md §4.3.4):location 记的 epoch 是一次回滚写下的值
	//     (推路由失败或铸造没确认落盘之后),回滚本身的落盘还没确认。不铸造就要把这个值交出去的落点(同落点重连、同物理节点换图、dev 旁路)先确认它
	//     落盘、把回执改成正式回执,再以改写后的 location 作为本次观察继续;确认不了就不下发(7 / 19 / 3 / ErrRedis,
	//     都在任何人数扣减与落点写之前)。铸造的落点不需要:新铸的值比它大,确认的是新值。
	//     典型来源:源端见到待确认回执按 B5′ 踢线之后,玩家重登落回原场景 —— 不在这里拦,重登就会原样下发那个没确认的值。
	if currentLoc != nil && !guard.mint && ownerepoch.IsPendingRollbackReceipt(currentLoc.GetRollbackReceipt()) {
		confirmedLoc, confirmedRaw, confirmedTag, confirmErr := confirmPendingRollbackLocation(l.ctx, l.svcCtx, l.Logger,
			in.PlayerId, currentLoc, currentLocRaw, currentLocTag, observedEpoch)
		if confirmErr != nil {
			if reserved {
				l.releaseSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)
			}
			return l.rejectUnconfirmedOwnerEpoch(in, targetZoneId, confirmErr), nil
		}
		currentLoc, currentLocRaw, currentLocTag, observedLocRaw = confirmedLoc, confirmedRaw, confirmedTag, confirmedRaw
		guard.expectLoc, guard.observedTag = expectObservedLocation(observedLocRaw), currentLocTag
	} else if currentLoc != nil && !guard.mint {
		// 3e. 已确认位点(zone-redis-regression-guard-20261022.md §4.3.5):不铸造就要把观察到的 epoch 交给节点时(同落点重连、
		//     同物理节点换图、dev 旁路),这个值必须确认过落盘。正常流程里它在铸造当时确认过、位点随即记下,这里只多一次读。
		//     位点对不上说明那次铸造没走完(没确认而回滚又没做成、scene_manager 中途退出、结果未知的首发迟到生效),或位点
		//     写丢了、过期了:当场确认,确认不了就不下发(7 / 19 / 3 / ErrRedis,同第 3d 步,都在任何人数扣减与落点写之前)。
		//     带待确认回执的 location 走上面的 3d,那里确认之后同样记位点。
		//     不发路由的请求(没有 GateId、也不是托管落点)不下发任何值,不查。同落点重连在 location 记 0 时下发的是 0
		//     (见第 4 步),没有值要确认。
		handoutEpoch := observedEpoch
		if samePlacement && currentLoc.GetOwnerEpoch() == 0 {
			handoutEpoch = 0
		}
		if handoutEpoch != 0 && (in.GateId != "" || in.HostedPlacement) {
			if confirmErr := ensureOwnerEpochConfirmed(l.ctx, l.svcCtx, l.Logger, in.PlayerId, handoutEpoch,
				currentLocRaw, currentLocTag); confirmErr != nil {
				if reserved {
					l.releaseSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)
				}
				return l.rejectUnconfirmedOwnerEpoch(in, targetZoneId, confirmErr), nil
			}
		}
	}

	// 4. IDEMPOTENCY CHECK: Is player already in the same scene on the same node?
	//    Location is unchanged, but we must still route the gate so the new
	//    session/connection is wired to the correct scene node.
	if currentLoc != nil {
		if samePlacement {
			// 预占碰巧选中了玩家已在的频道时,预占与已有的成员身份是同一个成员,不释放。这里顺手补一次:
			// 成员身份此前若被并发请求的释放摘掉过,重连时收敛回来。
			l.commitSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)
			// 会话身份(scene-enter-chain-residuals.md §5.2 ②):应写入的身份与 location 记的不同(新登录顶号、
			// 同会话代次抬高)时,在发路由之前把它写进 location —— 不写的话,迟到的旧会话 LeaveScene 看到的仍是
			// 旧身份,会把这次新登录的 location 删掉(b1),旧会话在途的同节点换图也照样放行(d1 / d2)。
			// 走到这里 currentLoc 没被过滤,与观察值是同一份;只改身份,owner_epoch 键不动。
			// CAS 失败(epoch 或 location 在观察之后被改写 / 删除)回 19、不发路由。身份没变则一个字节都不写。
			if identityRecord != identityOfLocation(currentLoc) {
				l.placementOrRouteAttempted = true
				if err := setLocationIdentityIfUnchanged(l.svcCtx, in.PlayerId, currentLoc, currentLocRaw,
					identityRecord, observedEpoch, in.OwnerRevision, currentLocTag); err != nil {
					if errors.Is(err, errOwnerEpochConflict) {
						metrics.ObserveEnterSceneRejected(targetZoneId, "epoch_conflict")
						l.Logger.Errorf("[PlacementIdentity] Same-placement identity write lost CAS (epoch or location advanced concurrently); no route sent: player=%d scene=%d node=%s session=%d login_generation=%d",
							in.PlayerId, sceneId, nodeId, identityRecord.sessionID, identityRecord.loginGeneration)
						return errResp(constants.ErrOwnerEpochConflict,
							"epoch or location advanced concurrently during same-placement identity update; retry"), nil
					}
					l.Logger.Errorf("[PlacementIdentity] Same-placement identity write failed: player=%d scene=%d err=%v",
						in.PlayerId, sceneId, err)
					return errResp(constants.ErrUpdateLocation, "Failed to update location identity"), nil
				}
			}
			l.Logger.Infof("Player %d already in scene %d, sending route to gate (reconnect)", in.PlayerId, sceneId)
			// 下发 location 记的那一代(zone-redis-regression-guard-20261022.md §4.3.4):location 记 0 而键读到 M ≠ 0 时,M 是上一次
			// 同节点 epoch 0 铸造之后 keep 回滚留下的值,可能没确认落盘,不能原样下发。持有节点按 max 采纳,0 不覆盖它手里的任何值;
			// 实体若要据此重建,得到的是 0(从未铸造的口径),下一次换图再铸新值。其余情形两者相同:落点脚本成对写键与 location,
			// 键丢失时上面已按 location 补种,待确认回执已在第 3d 步确认并改写,没有已确认位点的值已在第 3e 步确认。
			routedEpoch := observedEpoch
			if currentLoc.GetOwnerEpoch() == 0 {
				routedEpoch = 0
			}
			if in.GateId != "" {
				// 同一落点重连**不铸造** epoch:归属没有变,持有节点手里的缓存值
				// 必须继续等于 Redis 当前值。原样把观察到的值放进路由事件,节点若据此
				// 重建实体(实体已被 AFK 清掉的重连)拿到的也是同一代。
				//
				// 推路由失败**不回滚**上面写下的身份,只回 7(§5.2 ② v0.2):kafka-go 报错但 broker 其实已投递时,
				// 回滚会把身份退回旧会话,旧会话迟到的 LeaveScene 与身份完全相同而判 deleted(重开 b1),旧会话在途
				// 的换图也会被判同会话放行(重开 d2)。不回滚是安全的:身份写入不动人数;本请求的会话此时已提交,
				// 它自己最终的清理带的身份不小于当前身份,照样能删干净。
				if err := l.routePlayerToGate(in, nodeId, sceneId, homeZoneID, routedEpoch); err != nil {
					l.Logger.Errorf("Failed to route reconnecting player %d to gate: %v", in.PlayerId, err)
					return errResp(constants.ErrKafkaRoute, fmt.Sprintf("route player to gate failed: %v", err)), nil
				}
			} else if in.HostedPlacement {
				// 托管角色的 location 已经指向这个场景:通常是上一条托管落点的事件还没被目标节点消费。照样再发一次,
				// 让实体收敛到 location(scene 侧对"已在目标场景"幂等);失败只回 7,理由同上,不回滚。
				if err := l.routePlacement(in, nodeId, hostedInstance, sceneId, homeZoneID, routedEpoch,
					identityRecord.gateInstanceID); err != nil {
					l.Logger.Errorf("[HostedPlacement] failed to re-deliver same-placement hosted route for player %d: %v", in.PlayerId, err)
					return errResp(constants.ErrKafkaRoute, fmt.Sprintf("route hosted player to scene node failed: %v", err)), nil
				}
			}
			return &scene_manager.EnterSceneResponse{ErrorCode: 0}, nil
		}
	}

	if !reserved {
		reserveStart := time.Now()
		count, err := AtomicAddSceneMemberIfSceneExists(l.svcCtx, sceneId, targetZoneId, nodeId, in.PlayerId)
		if err != nil {
			metrics.ObserveEnterSceneStage(targetZoneId, metrics.EnterSceneStageReserve, time.Since(reserveStart))
			return errResp(constants.ErrUpdateLocation, fmt.Sprintf("reserve scene player count failed: %v", err)), nil
		}
		if count < 0 {
			metrics.ObserveEnterSceneStage(targetZoneId, metrics.EnterSceneStageReserve, time.Since(reserveStart))
			metrics.ObserveEnterSceneRejected(targetZoneId, rejectReasonSceneGone)
			return errResp(constants.ErrNoAvailableNode, fmt.Sprintf("scene %d disappeared during enter", sceneId)), nil
		}
		metrics.ObserveEnterSceneStage(targetZoneId, metrics.EnterSceneStageReserve, time.Since(reserveStart))
	}

	// (原第 5b 步「跨节点时通知旧节点 ReleasePlayer」已挪到第 7 步之后的第 7b 步:只在本请求提交之后才派发,
	//  见那里的说明,scene-enter-chain-residuals.md §4.2 ①。)

	// 6. Update Player Location (Source of Truth):铸造新 epoch + CAS 写 location,
	//    一段 Lua 原子完成。CAS 失败 = 并发 EnterScene 抢先推进了归属,或 location 原文在本次观察之后
	//    被改写 / 删除,本次不发路由(否则两个节点各拿一个 epoch、只有后者合法,前者白 load 一次)。
	//    铸造时同一条连接上紧跟 WAITAOF,本阶段耗时含落盘确认的等待(zone-redis-regression-guard-20261022.md §4.3.2)。
	updStart := time.Now()
	placed, updateErr := l.placeLocation(in.PlayerId, sceneId, nodeId, targetZoneId, guard)
	metrics.ObserveEnterSceneStage(targetZoneId, metrics.EnterSceneStageUpdateLoc, time.Since(updStart))
	// 铸造已写进 Redis 却没确认落盘:placed 有效,不在这里返回 —— 6b 照常扣旧场景人数,随后在第 7 步之前按
	// 「推路由失败」同一套回滚收尾(回滚确认生效后 rollbackEnterSceneAfterRouteFailure 把两边人数还回去)。
	mintNotDurable := errors.Is(updateErr, errOwnerEpochMintNotDurable)
	if errors.Is(updateErr, errOwnerEpochMintResultUnknown) {
		// 铸造结果未知:placed 是计划写下的落点,首发可能已生效。人数此时还没动过(6a / 6b 在后面),回滚与退人数的顺序见该函数。
		return l.rollbackUnknownMintResult(in, currentLoc, currentLocRaw, currentZoneID, placed, guard.requiredMarker,
			sameNodeZeroMint, targetZoneId, sceneId, nodeId, updateErr), nil
	}
	if updateErr != nil && !mintNotDurable {
		l.releaseSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)
		if errors.Is(updateErr, errHandoffWithdrawn) {
			metrics.ObserveEnterSceneRejected(targetZoneId, rejectReasonHandoffWithdrawn)
			l.Logger.Errorf("[Handoff] Source scene withdrew handoff marker during arrival; no route sent for this request: player=%d target_scene=%d target_node=%s",
				in.PlayerId, sceneId, nodeId)
			return errResp(constants.ErrHandoffPending, "source scene withdrew the handoff marker, retry later; player state untouched"), nil
		}
		if errors.Is(updateErr, errOwnerEpochConflict) {
			metrics.ObserveEnterSceneRejected(targetZoneId, "epoch_conflict")
			l.Logger.Errorf("Owner epoch or location advanced concurrently after observation; no route sent for this request: player=%d target_scene=%d target_node=%s",
				in.PlayerId, sceneId, nodeId)
			return errResp(constants.ErrOwnerEpochConflict,
				"owner epoch or location advanced concurrently; retry"), nil
		}
		l.Logger.Errorf("Failed to update player location: %v", updateErr)
		return errResp(constants.ErrUpdateLocation, "Failed to update location"), nil
	}

	// 6a. 落点已提交,再确认一次成员身份:预占之后、落点之前,别的请求可能把它摘掉过(scene_membership.go)。
	l.commitSceneMember(in.PlayerId, sceneId, targetZoneId, nodeId)

	// 6b. Remove the player from the old scene after the new reservation is
	// committed so concurrent world-channel selection sees the in-flight enter.
	// 同节点换图、同场景换节点时重叠的那部分成员身份由 removeSceneMember 按 location 保留。
	if currentLoc != nil && currentLoc.SceneId != 0 {
		l.releaseSceneMember(in.PlayerId, currentLoc.SceneId, currentZoneID, currentLoc.NodeId)
	}

	// 6c. 铸造没确认落盘(上面第 6 步的 errOwnerEpochMintNotDurable):新 epoch 不交给任何节点,不推路由,按推路由失败
	//     回滚并回 ErrKafkaRoute(可重试,C++ 源端走与推路由失败相同的取证路径)。回滚写下的 epoch 同样要确认落盘之后才许
	//     源端采纳,所以走两段回执(rollbackPlacementAfterPushFailure,zone-redis-regression-guard-20261022.md §4.3.4)。
	//     不看 GateId:没有 gate 的请求也不能把一个可能随 Redis 崩溃消失的 epoch 留在 location 里,让之后的同落点重连原样下发。
	if mintNotDurable {
		l.Logger.Errorf("[OwnerEpochMint] Minted owner_epoch not confirmed durable; not routing, rolling back location/epoch/counts: player=%d epoch=%d target_scene=%d target_node=%s err=%v",
			in.PlayerId, placed.epoch, sceneId, nodeId, updateErr)
		resp := errResp(constants.ErrKafkaRoute, fmt.Sprintf("owner epoch mint not durable: %v", updateErr))
		_, echo := l.rollbackEnterSceneAfterRouteFailure(in.PlayerId, currentLoc, currentLocRaw, currentZoneID,
			placed, guard.requiredMarker, sameNodeZeroMint, targetZoneId, sceneId, nodeId)
		resp.OwnerEpochAfterRollback = echo
		return resp, nil
	}

	// 6d. Optional linearizable SQL owner authority enforce gate (before Kafka route commit).
	var enforcedOwnerRec ownerauthority.OwnerRecord
	if ownerAuthorityMode(l.svcCtx) == "enforce" {
		oaRec, oaErr := syncOwnerAuthorityEnter(l.ctx, l.svcCtx, l.Logger,
			in.PlayerId, sceneId, nodeId, targetZoneId, placed.epoch, in.OwnerRevision, true)
		if oaErr != nil {
			resp := errResp(constants.ErrOwnerEpochConflict, fmt.Sprintf("owner authority rejected enter: %v", oaErr))
			_, echo := l.rollbackEnterSceneAfterRouteFailure(in.PlayerId, currentLoc, currentLocRaw, currentZoneID,
				placed, guard.requiredMarker, sameNodeZeroMint, targetZoneId, sceneId, nodeId)
			resp.OwnerEpochAfterRollback = echo
			return resp, nil
		}
		enforcedOwnerRec = oaRec
	}

	// 7. Send Route Command to Gate. Broker ACK is the transaction commit
	// point: only after it succeeds may the response be cached as successful.
	// 托管落点(hosted_placement)没有 gate:路由直接发给目标 scene 节点(PlayerHostedPlacementEvent),
	// 提交点与失败回滚和推 gate 路由完全相同(routePlacement,enter_hosted_placement.go)。
	if in.GateId != "" || in.HostedPlacement {
		routeStart := time.Now()
		if err := l.routePlacement(in, nodeId, hostedInstance, sceneId, homeZoneID, placed.epoch,
			identityRecord.gateInstanceID); err != nil {
			l.Logger.Errorf("Failed to route player %d to its new placement, rolling back location/epoch/counts: %v", in.PlayerId, err)
			// 回滚:location 退回本次之前的值,epoch 只进不退(GO-2,cross-zone-scene-travel.md §12.8)。
			// 铸造过的再 INCR 一格(bump);凭标记铸造的以「所凭标记原样还在」为前提,并写回执、转写标记。
			// 回执先写待确认形态,回滚确认落盘之后才改成正式回执,源 scene 只凭正式回执采纳新值(两段回执,
			// zone-redis-regression-guard-20261022.md §4.3.4:铸造确认过,回滚写下的是另一个值,要单独确认);
			// 标记已被目标节点消费 / 源端取走时保留本次落点(marker_gone)。
			// 同节点 epoch 0 的铸造走 keep(sameNodeZeroMint:epoch 保留铸出值,只退 location):路由的目标
			// 就是持有节点本身。没投递到 —— 持有节点缓存仍是 0,存盘不带 guard,1 拒不了它;kafka-go 报错但
			// broker 其实已投递 —— 缓存已是 1,再 INCR 会让它之后带 guard 的存盘被拒、实体被当废黜销毁。
			// 回显只在 bump 回滚确认生效时非 0,只供源端日志,不是采纳凭证。
			resp := errResp(constants.ErrKafkaRoute, fmt.Sprintf("route player to gate failed: %v", err))
			_, echo := l.rollbackEnterSceneAfterRouteFailure(in.PlayerId, currentLoc, currentLocRaw, currentZoneID,
				placed, guard.requiredMarker, sameNodeZeroMint, targetZoneId, sceneId, nodeId)
			syncOwnerAuthorityRollback(l.ctx, l.svcCtx, l.Logger, enforcedOwnerRec)
			resp.OwnerEpochAfterRollback = echo
			metrics.ObserveEnterSceneStage(targetZoneId, metrics.EnterSceneStageRouteGate, time.Since(routeStart))
			return resp, nil
		}
		metrics.ObserveEnterSceneStage(targetZoneId, metrics.EnterSceneStageRouteGate, time.Since(routeStart))
	} else {
		l.Logger.Infof("No GateID in EnterScene request for player %d", in.PlayerId)
	}

	// 7b. Cross-node switch: notify the old scene node to release the player so
	// it persists state and tears down the entity. Same-node switches skip this
	// because the C++ node reuses the in-memory entity directly.
	//
	// 只在本请求**提交之后**派发(scene-enter-chain-residuals.md §4.2 ①):带 GateId 的请求与托管落点以第 7 步路由
	// broker ACK 为提交点,其余不带 GateId 的以第 6 步落点成功为提交点,几种情形都走到这里。第 6 步的各个失败
	// 返回、第 7 步路由失败与回滚的返回都不派发 —— 以前派发排在落点之前,落点失败(B4)或路由回滚(B5 采纳
	// 回滚后的 epoch)之后迟到的释放会把仍持有归属的实体退掉,玩家挂在哑连接上只能重登。
	//
	// 请求带 expected_owner_epoch = observedEpoch:它同时是落点 CAS 已证实的「提交时刻的当前代」、换手门
	// 比对的标记 epoch,也是源实体写标记时的缓存值;scene 只在本地缓存恰好等于它时才执行退出(回滚采纳 E+2、
	// 回流后重新载入的实体一律忽略)。不用 currentLoc.OwnerEpoch:它可能因键被单独淘汰而与键值不一致。
	// 首发与重试带同一个值。
	//
	// Round 14: dispatchReleasePlayer is fully async — caller returns immediately
	// while the release + retry chain runs in a background goroutine. Previously
	// the sync 500ms deadline pinned EnterScene latency at ~535ms under 45k-bot
	// load, cascading into 71k robot-side scene-ready timeouts. AFK cleanup on
	// the old node remains the final fallback.
	//
	// 走到这里的跨节点交接要么已经过了「源已落盘」标记门,要么是 dev 旁路
	// (AllowUnsafeCrossNodeHandoff)。前者源节点已经存盘、只等这条应答销毁实体,
	// ReleasePlayer 是补一刀的幂等通知;后者 release 与新节点 load 之间仍没有
	// 持久化屏障,新节点可能读到旧节点尚未落盘的 stale 状态 —— 这正是旁路只许
	// 开发用的原因(派发推后一个 Kafka 写时延,这个窗口相应略增,只影响 dev)。
	// 同步等待也堵不住：C++ ReleasePlayer RPC 只保证 HandleExitGameNode **入队**了存盘，不保证已落盘。
	//
	// 兜底是第 6 步铸造的 owner_epoch:旧节点迟到的写在 player_store 的写权行上按 epoch 拒掉。
	if currentLoc != nil && currentLoc.NodeId != "" && !samePhysicalNode {
		relStart := time.Now()
		releaseDispatcher(l.ctx, l.svcCtx, l.Logger, currentZoneID,
			currentLoc.NodeId, in.PlayerId, sceneId, nodeId, observedEpoch)
		metrics.ObserveEnterSceneStage(targetZoneId, metrics.EnterSceneStageReleaseDispatch, time.Since(relStart))
	}

	// 走到这里 = 落点已提交、路由已发出,takenOverLoc 非空即一次**真实**接管(而不是一次
	// 之后又被可重试错误拒掉的尝试)。计数与归还旧场景人数都放在这一刻。
	if takenOverLoc != nil {
		if takenOverReplaced {
			metrics.ObserveEnterSceneOwnerReplacedTakeover(takenOverZone)
		} else {
			metrics.ObserveEnterSceneOwnerDeadTakeover(takenOverZone)
		}
	}
	if takenOverLoc != nil {
		l.releaseSceneMember(in.PlayerId, takenOverLoc.GetSceneId(), takenOverZone, takenOverLoc.GetNodeId())
	}
	// 凭标记放行的交接已提交:handoff_pending_no_marker 比值告警的分母(口径 B)。
	if guard.requiredMarker != "" {
		metrics.ObserveEnterSceneHandoffAdmitted(targetZoneId)
	}

	// 7c. Optional linearizable SQL owner authority shadow dual-write (non-blocking audit).
	if ownerAuthorityMode(l.svcCtx) == "shadow" {
		_, _ = syncOwnerAuthorityEnter(l.ctx, l.svcCtx, l.Logger,
			in.PlayerId, sceneId, nodeId, targetZoneId, placed.epoch, in.OwnerRevision, false)
	}

	l.Logger.Infof("Player %d entered scene %d on node %s (zone %d, home_zone %d, owner_epoch %d)",
		in.PlayerId, sceneId, nodeId, targetZoneId, homeZoneID, placed.epoch)
	return &scene_manager.EnterSceneResponse{ErrorCode: 0}, nil
}

// requireHandoffCommitted 是 CZ-4 的第二道换手门:玩家已有位置记录、且本次要把
// 他换到别的节点 / zone 时,源 scene 必须已经为**当前** owner_epoch 写出落盘标记
// (player:{id}:handoff),否则拒绝。返回 (nil, grant) 表示放行:grant.committed=true
// 是凭标记放行(源已落盘,落点要铸造新 epoch,且 grant.marker 要原样带进落点 Lua 再比
// 一次);false 是 dev 旁路放行(不铸造)。
//
// 拒绝是可重试的瞬时状态(与 ErrSceneReentryBarrier 同款):源 scene 的
// SavePlayer 落地回调之后才写标记,上游退避重试就会放行;它不改任何状态。
// site 只进日志,不进指标 label。指标 reason 按「预检时有没有读到标记」分成
// handoff_pending_no_marker / handoff_pending_stale_marker(含义与各自的基线见文件头的常量说明)。
//
// AllowUnsafeCrossNodeHandoff 是开发旁路:没有标记也放行,并且**不铸造** epoch,
// 只做「epoch 没被并发推进才写 location」的 CAS。旁路走的是旧的竞态语义 —— 改派、
// 路由提交之后异步通知旧节点 ReleasePlayer(第 7b 步);此时若铸造,旧节点的释放存盘可能晚于新节点认领、
// 被 go/db 拒掉,每次跨节点换图都可能丢掉最后一段进度,比旁路本来的
// 「可能读到旧快照」更糟。不铸造 = 新旧节点短暂同持一个 epoch,这正是 unsafe 的
// 含义,只许 dev 用。先看标记、后看旁路:旁路开着但源确实写了标记时照样走安全路径。
func (l *EnterSceneLogic) requireHandoffCommitted(in *scene_manager.EnterSceneRequest, currentLoc *scene_manager.PlayerLocation,
	currentZoneID, targetZoneId uint32, observedEpoch uint64, site string) (*scene_manager.EnterSceneResponse, handoffVerdict) {
	verdict, err := checkHandoffCommitted(l.svcCtx, in.PlayerId, observedEpoch)
	if err != nil {
		l.Logger.Errorf("[Handoff] %s failed to read handoff state; rejecting fail-closed: player=%d err=%v", site, in.PlayerId, err)
		return errResp(constants.ErrRedis, fmt.Sprintf("read player handoff state failed, rejected: %v", err)), handoffVerdict{}
	}
	if verdict.committed {
		return nil, verdict
	}
	if l.svcCtx.Config.AllowUnsafeCrossNodeHandoff {
		l.Logger.Infof("[Handoff] Dev bypass AllowUnsafeCrossNodeHandoff=true; allowing without persisted marker or minting epoch (%s): player=%d owner_epoch=%d old_scene=%d old_node=%s old_zone=%d target_zone=%d",
			site, in.PlayerId, observedEpoch, currentLoc.GetSceneId(), currentLoc.GetNodeId(), currentZoneID, targetZoneId)
		return nil, handoffVerdict{epoch: observedEpoch}
	}
	// 没有标记 = 常规第一跳;有标记却不是当前代际 = 源 scene 重发之后仍过不了门的那一类。
	// 两者分开计数,后者才有告警价值(verdict.marker 是预检读到的标记原文,空串 = 没有标记)。
	rejectReason := rejectReasonHandoffNoMarker
	if verdict.marker != "" {
		rejectReason = rejectReasonHandoffStaleMarker
	}
	metrics.ObserveEnterSceneRejected(targetZoneId, rejectReason)
	// Infof 而不是 Errorf:这不是异常。scene 节点事先不知道目标场景在不在本节点,跨节点换图的
	// 第一次请求注定拿到 18,它据此「冻结 → 存盘 → 写标记 → 重发」(player_lifecycle.cpp 的
	// StartTravelHandoff)。真正的异常是重发之后仍被 18 拒,看 handoff_pending_stale_marker 的速率;
	// scene 侧对应的是 [TravelHandoff] 汇总行里的 aborted。
	l.Logger.Infof("[Handoff] %s temporarily rejected: source scene has not persisted marker for current ownership generation (retryable): player=%d owner_epoch=%d handoff=%q old_scene=%d old_node=%s old_zone=%d gate_zone=%d target_zone=%d",
		site, in.PlayerId, verdict.epoch, verdict.marker, currentLoc.GetSceneId(), currentLoc.GetNodeId(),
		currentZoneID, in.GateZoneId, targetZoneId)
	return errResp(constants.ErrHandoffPending,
		fmt.Sprintf("source scene has not persisted yet (handoff marker for owner_epoch=%d is not ready), retry later; player state untouched", verdict.epoch)), handoffVerdict{}
}

// rejectSupersededPlacement 组装落点会话身份裁决的拒绝应答(私有码 25,scene-enter-chain-residuals.md §5.2 ①)。
// 调用点在任何预占 / 补种 / 落点写 / 路由之前,这里也只记指标与日志,一个字节都不改。
//
// 指标 zone_id:判定时目标 zone 可能还没解析完(只有请求显式带 ZoneId 或 SceneId 能反查时才已知),
// 未知时用 gate zone,口径写在 enterSceneRejectedTotal 的注释里。日志是 Info:陈旧登录在顶号竞态下
// 是常态,不是故障;conflict 的异常性由指标 reason=session_conflict 单独表达。
func (l *EnterSceneLogic) rejectSupersededPlacement(in *scene_manager.EnterSceneRequest, knownTargetZone uint32,
	verdict placementVerdict, current placementIdentity) *scene_manager.EnterSceneResponse {
	reason := rejectReasonSessionStale
	if verdict == placementRejectConflict {
		reason = rejectReasonSessionConflict
	}
	zoneLabel := knownTargetZone
	if zoneLabel == 0 {
		zoneLabel = in.GateZoneId
	}
	metrics.ObserveEnterSceneRejected(zoneLabel, reason)
	l.Logger.Infof("[PlacementIdentity] EnterScene rejected before any placement write: player=%d verdict=%s request_session=%d request_generation=%d location_session=%d location_generation=%d corr=%d",
		in.PlayerId, verdict, in.SessionId, in.LoginGeneration, current.sessionID, current.loginGeneration, in.CorrelationId)
	return errResp(constants.ErrPlacementSessionSuperseded,
		fmt.Sprintf("placement session superseded by a newer login (%s), player state untouched; do not retry with the same session", verdict))
}

// enterSceneDedupeCompleteKeys 是 luaCompleteEnterSceneDedupe 的 KEYS,全部在玩家自己的 slot 上(scene_keys_contract_test.go)。
func enterSceneDedupeCompleteKeys(playerID uint64, requestID string) []string {
	return []string{redisslot.EnterSceneDedupKey(playerID, requestID), locationRevisionFloorKey(playerID)}
}

// releaseSceneMember 把玩家摘出场景与节点的成员集合(释放预占、离开旧场景、接管后摘旧场景)。
// 失败只记日志:这些路径的主结果已经定了,不能因为它改判;代价是该场景多留一个成员,直到这名玩家下一次离开它。
//
// 接管为什么也要摘:dead-node reconcile 只销毁**副本实例**;大世界频道会沿用同一个 scene_id 迁到
// 活节点上,成员集合原样保留。不摘的话,死节点上当时有 N 个玩家,这 N 个人陆续回来后那个频道的人数就
// 永久多 N —— 按最小人数选频道时一直躲着它,autoscale 也永远排不空它。接管落回同一个频道时,location 指向它,成员身份保留。
func (l *EnterSceneLogic) releaseSceneMember(playerID, sceneID uint64, zoneID uint32, nodeID string) {
	if err := removeSceneMember(l.svcCtx, playerID, sceneID, zoneID, nodeID); err != nil {
		l.Logger.Errorf("[SceneMembers] Failed to remove player from scene members; player count stays high until the player leaves that scene: player=%d scene=%d zone=%d node=%s err=%v",
			playerID, sceneID, zoneID, nodeID, err)
	}
}

// commitSceneMember 确认玩家是场景与节点的成员(落点已提交、回滚恢复旧落点)。
// 失败只记日志,理由同 releaseSceneMember;代价是人数少算一个,直到这名玩家重连或再次进场。
func (l *EnterSceneLogic) commitSceneMember(playerID, sceneID uint64, zoneID uint32, nodeID string) {
	if err := addSceneMember(l.svcCtx, playerID, sceneID, zoneID, nodeID); err != nil {
		l.Logger.Errorf("[SceneMembers] Failed to add player to scene members; player count stays low until the player re-enters: player=%d scene=%d zone=%d node=%s err=%v",
			playerID, sceneID, zoneID, nodeID, err)
	}
}

// playerLocationOwnerDead 判定 loc 记录的**那一个节点**是否已经确认死亡且再入屏障已过
// (所在 zone 仍有别的活节点;整 zone 下线走 playerLocationOwnerGone)。
//
// 为什么可以据此免掉 handoff 标记(CZ-4 第二道门):那道门守护的是「可能仍在写这名玩家
// 的旧持有者」。节点死了就没有这个对象;而「看上去死了其实没死」的僵尸由另外两层兜住 ——
//
//   - 再入屏障(scene-owner-reentry-barrier.md §3.2):节点从 etcd 消失后要等满屏障(默认 20s)才放行,
//     屏障未到本函数返回 false,请求照旧被换手门以可重试的 18 暂拒。屏障只是时间余量,证明不了老进程已停写:
//     C++ 失租时不疏散、不停写,只拿新租约按原 node_id 重注册(C++ node.h 的 NodeIdConflictReason),
//     进程暂停或只断了 etcd 的老进程过了屏障仍可能带着旧 epoch 存盘;kDrainBudget(15s)的紧急疏散
//     只在身份冲突时才跑(重注册 CAS 失败,或 Watch 发现 node_id 已被别的进程持有)。
//   - 写权行(docs/design/player-save-direct-commit.md §4):放行的安全性靠这一层。放行后的落点一定铸造新 epoch
//     (此时 currentLoc 已被当作不存在,走首次落点的 mint=true),新持有者认领时在 TiDB 事务里把代次抬上去,
//     僵尸手里的旧 epoch 之后每一次存盘都被 go/db 判 STALE_OWNER 并自毁。它不靠时间,屏障只是让这种交错少发生;
//     两层同时在位才放行 —— 这正是阶段 1 落完之后才补这条的原因。
//
// 代价:死节点没来得及提交的那段进度丢失,新节点读到的是最后一次提交。
// 只断了 etcd、过了屏障仍活着的老进程不在这里放行:它在身份不确认期间给内存里的每名玩家续存活租约,调用点在本函数
// 返回 true 之后还要过 liveHolderBlocksTakeover(holder_lease.go),租约在就不接管。租约那一层失效
// (玩家域 Redis 对那个节点也不可达)时才回到「只丢不盖」:老进程同时每 5 秒给玩家补存一次(C++ player_lifecycle.cpp 的
// RunIdentityAtRiskSaves),丢失上限约 5 秒(data-consistency-guarantee-map-20261020.md §6.2 第 4 条、§6.3 第 6 条)。
//
// 「死亡」要的是**正面证据**,不是「看不到它」:节点必须已经从 etcd 注册表里消失
// (租约到期 / 主动注销,见 isNodeGoneFromRegistry)。只看 Redis 负载集不够 —— 负载集的
// 成员资格由 leader 周期刷新,还会被别的路径短暂改写,缺席只说明「这一刻没看到它」。
// 若据此接管,一个只是暂时缺席的活节点名下正在玩的玩家,下一次换图会被直接派到别的节点、
// 读到最长一个存盘周期之前的旧档(本该走「18 → 冻结 → 存盘 → 标记」的安全交接)。
// (2026-09-19:world_init 曾经在一次 CreateScene RPC 超时后就摘负载集且不写 death_at,
// 那条路径已改成不碰负载集、并同样以 isNodeGoneFromRegistry 为改派前提,见 ba2337b0d。
// 本判定不依赖那次修复:负载集缺席在任何原因下都不单独构成死亡证据。)
// 进程已死但租约未到期的那几十秒里,请求照旧被 18 暂拒,租约到期后 death_at + 屏障走完即放行。
//
// 任何一步拿不准都 fail-closed(返回 false,沿用换手门的拒绝):
//   - zone 无法确定、node_id 为空(等待落点另有规则)→ false;
//   - 本进程尚未完成首次 etcd 全量同步,或节点仍在注册表里 → false;
//   - 本副本亲眼看到它消失还不到一个屏障时长 → false(不依赖 leader 写的 death_at,
//     见 load_reporter.go nodeGoneObservedAt);
//   - (zone,node) 身份有歧义(node_id 被复用、两代进程并存)→ false。注意 IsNodeAlive 对
//     歧义身份返回的是 false(它服务的是"别把场景派给它"),这里**不能**把那个 false
//     读成"死了",必须先单独判歧义;
//   - IsNodeAlive 在 Redis 抖动时按存活返回 → false;
//   - death_at 读失败 / 值非法 / 屏障未到 → reentryBarrierBlocks 为真 → false;
//   - 以上都放行之后,向 etcd 线性一致读复核它此刻确实不在册(ownZoneNodeGoneConfirmedByEtcd):还在册(本副本镜像滞后,
//     看到了它消失、没看到它重新注册)或读不到 → false。镜像只用来预筛,见 own_zone_gone_recheck.go(2026-12-04)。
func (l *EnterSceneLogic) playerLocationOwnerDead(loc *scene_manager.PlayerLocation, zoneID uint32) bool {
	if loc == nil || zoneID == 0 || loc.GetNodeId() == "" {
		return false
	}
	nodeID := loc.GetNodeId()
	if !ownsControlZone(l.svcCtx, zoneID) {
		// 位置落在别的 zone:本副本没有那个 zone 的 watch 镜像,也不读它的负载集与 death_at(控制域只读写本 zone,
		// docs/design/control-plane-zone-scoping-20261105.md §3.5、§4.3)。证据改为那个 zone 的 etcd 直读 + 本副本首次
		// 看到它不在册满一个再入屏障,不弱于本 zone 的 death_at。
		return foreignOwnerDead(l.ctx, l.svcCtx, zoneID, nodeID, barrierSiteDeadOwnerTakeover)
	}
	if isKnownNodeIdentityAmbiguous(zoneID, nodeID) {
		return false
	}
	if !isNodeGoneFromRegistry(zoneID, nodeID) {
		return false
	}
	if localGoneBarrierBlocks(l.svcCtx, zoneID, nodeID) {
		return false
	}
	if IsNodeAlive(l.svcCtx, zoneID, nodeID) {
		return false
	}
	if reentryBarrierBlocks(l.svcCtx, zoneID, nodeID, barrierSiteDeadOwnerTakeover) {
		return false
	}
	// 上面看的都是本副本的镜像与 Redis 里的记录。放行之前按 etcd 此刻的事实再判一次:镜像停住期间重新注册的节点,
	// 在镜像里仍是「已消失」(own_zone_gone_recheck.go)。排在最后:屏障没过的请求不读 etcd。
	return ownZoneNodeGoneConfirmedByEtcd(l.ctx, l.svcCtx, nodeID)
}

// playerLocationOwnerGone 判定 loc 记录的属主节点是否已经**不可能**再写这名
// 玩家的数据 —— 只有这时才允许把这条位置记录当作不存在,绕过交接门禁。
//
// 以下条件全部成立才算「已消失」,任何一个拿不准都 fail-closed(返回 false,
// 沿用换手门的拒绝):
//
//  1. etcd 注册表里 loc 所在 zone 已没有任何场景节点(isZoneGoneFromRegistry)——
//     整个 zone 已下线的正面证据(合服后源区永久下线就是这个形态);本副本尚未
//     完成首次全量同步时拿不到。只看单个 node 不够:node_id 会被回收复用,老 zone
//     里换代顶上来的同号进程仍可能在写;zone 级别「一个注册都没有」才是「没人在写」
//     的证据。
//     **不能**只看负载集 scene_nodes:{ctl:<z>}:load 为空:负载键丢失 / 被淘汰时
//     ZCARD 读作 0、ZSCORE 为空、也没有 death_at,活着的持有节点会被判死 —— 玩家
//     从别区 gate 登录时陈旧位置被过滤,在 gate zone 直接落点并铸造新 epoch,持有
//     节点之后的存盘全被 go/db 拒绝,未落盘的进度回档(第二轮审计 r2-sm#3 的
//     同源缺陷,2026-10-19 起;LeaveScene 一侧见 judgeHolderRelease)。
//  2. 本副本亲眼看到 loc 的节点从注册表消失还不到一个屏障时长 → 不放行
//     (localGoneBarrierBlocks,与 playerLocationOwnerDead 同一口径,不依赖 leader 写的 death_at)。
//  3. 负载集为空 —— 注册已消失、leader 还没把成员摘干净(先写 death_at 再摘)时不抢跑。
//  4. IsNodeAlive(zone, node) 为 false —— 与 3 冗余,但它内部把 Redis 抖动
//     当作存活,正好补上 3 与本调用之间的状态变化窗口。
//  5. 再入屏障已过(node:{ctl:<z>}:<n>:death_at 不存在或已超过屏障时长)——
//     节点刚从 etcd 消失时,老进程可能仍在写:C++ 只有在重注册失败(kReRegistrationFailed)
//     时才走冲突关停,有界(kDrainBudget 15s)地存盘并改派玩家,其余失租只重注册、不停写。
//     屏障给这段写让出时间,免得新节点刚接手、老进程的最后一笔进度就被写权行拒掉而白丢;
//     它不是正确性依赖 —— 迟到的老进程写由 TiDB 写权行挡住(新节点 LoadAndClaim 抬代次后,
//     老进程回 STALE_OWNER / NOT_HOLDER)。这里不绕过它,是为了少丢进度。
//  6. 以上都放行之后,向 etcd 线性一致读复核本 zone 此刻确实一个场景节点都没有
//     (ownZoneEmptyConfirmedByEtcd):还有节点在册(本副本镜像滞后)或读不到 → 不放行。
//     1 看的是本副本的镜像,镜像停住期间重新注册的节点它看不到,见 own_zone_gone_recheck.go(2026-12-04)。
//
// 有持有节点的位置,1 蕴含该节点不在注册表、也不可能身份歧义,6 蕴含 etcd 里也没有该节点,1–6 合起来不弱于
// playerLocationOwnerDead 的全部条件:这里放行的,单节点判死也一定放行。两者分开只为口径 ——
// 整 zone 下线不计 dead_owner_takeover、不还旧场景人数,屏障计数记在 stale_location 站点。
// 等待落点(node_id 为空)没有持有节点,2、5 不适用。
//
// zone 无法确定(zone_id=0 且场景不在本 zone 的键里,ownZoneOfScene 回 0)时同样 fail-closed:
// 没有 zone 就无法证明物理节点身份,与门禁本身的口径一致。
func (l *EnterSceneLogic) playerLocationOwnerGone(loc *scene_manager.PlayerLocation, zoneID uint32) bool {
	if loc == nil || zoneID == 0 {
		return false
	}
	if !ownsControlZone(l.svcCtx, zoneID) {
		// 别的 zone(合服下线的源区就是这个形态,它的控制域实例可能已经撤掉):只看 etcd 里那个 zone 是否一个场景节点都没有,
		// 且本副本第一次看到它空已满一个再入屏障。不读它的负载集与 death_at(§3.5、§4.3);zone 级首次观察只会晚于其中任一
		// 节点的消失,屏障同样让出持有节点冲突关停(有界疏散存盘)的那段时间。
		return foreignZoneGone(l.ctx, l.svcCtx, zoneID, barrierSiteStaleLocation)
	}
	if !isZoneGoneFromRegistry(zoneID) {
		return false
	}
	nodeID := loc.GetNodeId()
	if nodeID != "" && localGoneBarrierBlocks(l.svcCtx, zoneID, nodeID) {
		return false
	}
	liveNodes, err := l.svcCtx.Redis.Zcard(nodeLoadKey(zoneID))
	if err != nil {
		l.Logger.Errorf("Failed to read zone node load set; stale-location check remains fail-closed: zone=%d node=%s err=%v",
			zoneID, nodeID, err)
		return false
	}
	if liveNodes > 0 {
		return false
	}
	if IsNodeAlive(l.svcCtx, zoneID, nodeID) {
		return false
	}
	if nodeID != "" && reentryBarrierBlocks(l.svcCtx, zoneID, nodeID, barrierSiteStaleLocation) {
		return false
	}
	// 与 playerLocationOwnerDead 同理:镜像与 Redis 都放行之后,按 etcd 此刻的事实再判一次本 zone 确实没有节点。
	return ownZoneEmptyConfirmedByEtcd(l.ctx, l.svcCtx)
}

// awaitingPlacementExpired 判定一条「等待落点」位置是否已经过了重定向票据的有效期。
// 票据过期 = 客户端已不可能凭它落到目标 zone(CZ-8),这条记录不再牵引后续登录的去向。
// 只比较秒级时间戳:UpdateTime 由 scene_manager 自己在放行时写入,不跨进程比时钟。
func awaitingPlacementExpired(loc *scene_manager.PlayerLocation, now time.Time) bool {
	return now.Unix()-int64(loc.GetUpdateTime()) > redirectTokenTTLSeconds
}

// rejectTravelToUnopenedMap 是跨 zone 传送第一条腿上对目标地图的**只读**检查:这张图在目标 zone 没开就拒绝
// (返回非 nil),此时一个字节都没改,源 scene 按失败应答解冻并回 tip。
//
// 2026-11-05 起不再读目标 zone 的频道集合(world_channels:{ctl:<z>}:<conf>):控制域只读写本 zone
// (docs/design/control-plane-zone-scoping-20261105.md §4.3)。判定改为 foreignZoneOpensWorldMap,不做解析、不预占:
//   - 图不在 World 表里 = 没开。副本 / 镜像的 conf id、客户端乱填的 id 都落在这里(每个 zone 只为 World 表里的图
//     铺频道,由世界频道初始化与自动扩缩容维护);
//   - 目标 zone 在 etcd 里没有能用来落地的大世界节点 = 没开(节点全没了,或全在计划排空;口径与选点相同,
//     见 hasWorldHostingRegistration),第二条腿必然落不了地;
//   - 有节点但频道暂时全不可用(节点刚换代、满员)照常放行:陈旧频道由第二条腿的解析懒修复,
//     指定了地图(conf≠0)时真落不进去,第二条腿回落默认大世界;conf=0 本身就是默认大世界,
//     没有回落(见下)。这里拒它,就把目标区的过渡窗口变成了"传送不可用"。
//   - 有节点而频道还没铺(目标 zone 刚起、领导者还没跑完世界频道初始化)照常放行:第二条腿当场补铺,领导者还没把
//     节点放进负载集时在请求期限内等它(world_channel_on_demand.go)。
//
// 查哪张图 —— 必须与第二条腿解析时用的是同一张:
//   - 请求指定了地图(conf≠0):就是它。第一条腿把它记进等待落点,第二条腿读出来解析。
//   - 没指定(conf=0):第一条腿记下的 pending 也是 0,第二条腿走 resolveSceneForEnter(0, 0, zone),
//     只找 defaultWorldConfID() 这一张图的频道,**不回落**(confFromPending=false)。所以这里也只查它,
//     取值走同一个函数,两边不会各看一张图。World 表为空 = 第二条腿必然解析失败,fail-closed 拒绝。
//
// etcd 读失败按放行处理(fail-open):这道检查只为给玩家一个更早、更准的拒绝,不是安全门;
// 归属安全由后面的换手门与 epoch CAS 保证。
func (l *EnterSceneLogic) rejectTravelToUnopenedMap(in *scene_manager.EnterSceneRequest, targetZoneId uint32) *scene_manager.EnterSceneResponse {
	confID, mapKind := in.SceneConfId, "requested map"
	if confID == 0 {
		mapKind = "default world"
		var ok bool
		if confID, ok = defaultWorldConfID(); !ok {
			metrics.ObserveEnterSceneRejected(targetZoneId, rejectReasonTravelMapUnavailable)
			l.Logger.Errorf("[Travel] Cross-zone travel rejected: request did not specify map and default world not configured (World table empty); no state changed: player=%d gate_zone=%d target_zone=%d",
				in.PlayerId, in.GateZoneId, targetZoneId)
			return errResp(constants.ErrNoAvailableNode,
				fmt.Sprintf("no default world scene configured for target zone %d; player state untouched", targetZoneId))
		}
	}
	// 目标 zone 恒不是本 zone(调用方只在跨 zone 重定向里调),它的频道集合在它自己的控制域里,本进程不读
	// (docs/design/control-plane-zone-scoping-20261105.md §4.3)。改为与 zone 无关的判定:图在 World 表里,
	// 且 etcd 里目标 zone 有能用来落地的大世界节点(foreignZoneOpensWorldMap)。
	open, err := foreignZoneOpensWorldMap(l.ctx, l.svcCtx, targetZoneId, confID)
	if err != nil {
		l.Logger.Errorf("[Travel] Failed to read target zone scene node registry; skipping map precheck (second leg resolves destination): player=%d target_zone=%d map=%s scene_conf_id=%d err=%v",
			in.PlayerId, targetZoneId, mapKind, confID, err)
		return nil
	}
	if open {
		return nil
	}
	metrics.ObserveEnterSceneRejected(targetZoneId, rejectReasonTravelMapUnavailable)
	l.Logger.Errorf("[Travel] Cross-zone travel rejected: target zone has no world channel for this map; no state changed: player=%d gate_zone=%d target_zone=%d map=%s scene_conf_id=%d",
		in.PlayerId, in.GateZoneId, targetZoneId, mapKind, confID)
	return errResp(constants.ErrNoAvailableNode,
		fmt.Sprintf("no world channel for conf %d in target zone %d; player state untouched", confID, targetZoneId))
}

// crossZonePlacement 描述跨 zone 重定向要不要动归属(由 EnterScene 第 2 步判定)。
type crossZonePlacement struct {
	// place=true:玩家要离开现在所在的 zone,把 location 改成目标 zone 的「等待落点」。
	// false:只送连接(目标 zone 就是玩家所在 zone,或根本没有位置记录),location 与
	// epoch 一个字节都不动。
	place bool
	// guard 是落点的并发前提(观察到的 epoch / 是否铸造 / 所凭的标记),原样交给 placePlayerLocation。
	guard placementGuard
}

// handleCrossZoneRedirect 是跨 zone 交接的第一条腿:挑目标 zone 的 Gate、签绑定
// 持票者的票据、(placement.place 时)把归属推进到「等待落点」,再把
// RedirectToGateEvent 推给当前 Gate。
//
// 顺序刻意是「先签票据(纯读 etcd,无副作用)→ 再提交 location → 最后发 Kafka」:
// 签不出票据(目标 zone 没有 gate)时一个字节都不改;Kafka 失败时只有 location
// 与 epoch 需要回滚。
//
// location 被**更新**成 {zone=目标, node_id="", scene_id=0, owner_epoch=N} 而不是删除
// (CZ-5):这样崩溃遗留能被 Offline-Return 规则识别,第二条腿也能凭 node_id 为空
// 知道「没有持有者」直接落点。源 scene 在收到本应答后销毁实体,所以从这一刻起
// 玩家不再算在旧场景人数里;旧场景的 ReleasePlayer 不需要(源自己就是发起方)。
func (l *EnterSceneLogic) handleCrossZoneRedirect(in *scene_manager.EnterSceneRequest, targetZoneId uint32,
	currentLoc *scene_manager.PlayerLocation, currentLocRaw string, currentZoneID uint32,
	placement crossZonePlacement) (*scene_manager.EnterSceneResponse, error) {
	l.Logger.Infof("Cross-zone detected: player %d gate_zone=%d target_zone=%d place=%v mint=%v, redirecting",
		in.PlayerId, in.GateZoneId, targetZoneId, placement.place, placement.guard.mint)

	redirect, err := l.assignGateForZone(l.ctx, l.svcCtx, targetZoneId, in.PlayerId)
	if err != nil {
		l.Logger.Errorf("Cross-zone redirect failed for player %d: %v", in.PlayerId, err)
		return errResp(constants.ErrNoAvailableNode, "no gate available in target zone"), nil
	}

	var placed placedLocation
	// rollbackPlaced 撤掉本次等待落点(推重定向失败,或铸造没确认落盘)。与同 zone 第 7 步同一套单调回滚(GO-2,§12.8);
	// 第一条腿不存在同节点 epoch 0 的铸造,keepMintedEpoch 恒 false(dev 旁路不铸造,自然走 keep)。
	// 回滚、还人数、回显三件事分开写:回显只看 echo,不能像以前串在一个 && 里那样被旧场景的
	// SceneId 条件短路掉(等待落点再次重定向时旧 location 的 SceneId 就是 0)。
	// 凭标记的 bump 走两段回执(rollbackPlacementAfterPushFailure),理由同同 zone 第 6c 步。
	rollbackPlaced := func(resp *scene_manager.EnterSceneResponse) {
		restored, echo := rollbackPlacementAfterPushFailure(l.ctx, l.svcCtx, l.Logger, in.PlayerId,
			currentLoc, currentLocRaw, currentZoneID, placed, placement.guard.requiredMarker, false)
		if restored && currentLoc != nil && currentLoc.SceneId != 0 {
			l.commitSceneMember(in.PlayerId, currentLoc.SceneId, currentZoneID, currentLoc.NodeId)
		}
		resp.OwnerEpochAfterRollback = echo
	}
	// notDurableErr 非 nil = 铸造已写进 Redis 却没确认落盘:placed 有效,先照常扣旧场景人数,再在推重定向之前按推送失败回滚(见下)。
	var notDurableErr error
	if placement.place {
		var placeErr error
		placed, placeErr = l.placeLocation(in.PlayerId, 0, "", targetZoneId, placement.guard)
		if errors.Is(placeErr, errOwnerEpochMintNotDurable) {
			notDurableErr, placeErr = placeErr, nil
		}
		if placeErr != nil {
			if errors.Is(placeErr, errOwnerEpochMintResultUnknown) {
				// 铸造结果未知:placed 是计划写下的等待落点,首发可能已生效,也可能还没到 Redis。不推重定向,先回滚或作废
				// (rollbackOrVoidUnknownMint),再按之后的 location 摘或留旧场景的成员身份(等待落点没有场景成员身份,不用退预占)。
				// 理由同同 zone 的 rollbackUnknownMintResult。
				l.Logger.Errorf("[OwnerEpochMint] Mint EVAL result unknown during cross-zone admission; no redirect sent, rolling back the planned placement: player=%d epoch=%d target_zone=%d err=%v",
					in.PlayerId, placed.epoch, targetZoneId, placeErr)
				resp := errResp(constants.ErrKafkaRoute, fmt.Sprintf("owner epoch mint result unknown: %v", placeErr))
				_, resp.OwnerEpochAfterRollback = rollbackOrVoidUnknownMint(l.ctx, l.svcCtx, l.Logger, in.PlayerId,
					currentLoc, currentLocRaw, currentZoneID, placed, placement.guard.requiredMarker, false)
				if currentLoc != nil && currentLoc.SceneId != 0 {
					l.releaseSceneMember(in.PlayerId, currentLoc.SceneId, currentZoneID, currentLoc.NodeId)
				}
				return resp, nil
			}
			if errors.Is(placeErr, errHandoffWithdrawn) {
				metrics.ObserveEnterSceneRejected(targetZoneId, rejectReasonHandoffWithdrawn)
				l.Logger.Errorf("[Handoff] Source scene withdrew handoff marker during cross-zone admission; no redirect sent for this request: player=%d target_zone=%d",
					in.PlayerId, targetZoneId)
				return errResp(constants.ErrHandoffPending, "source scene withdrew the handoff marker, retry later; player state untouched"), nil
			}
			if errors.Is(placeErr, errOwnerEpochConflict) {
				metrics.ObserveEnterSceneRejected(targetZoneId, "epoch_conflict")
				l.Logger.Errorf("Owner epoch or location advanced concurrently during cross-zone admission; no redirect sent for this request: player=%d target_zone=%d",
					in.PlayerId, targetZoneId)
				return errResp(constants.ErrOwnerEpochConflict,
					"owner epoch or location advanced concurrently; retry"), nil
			}
			l.Logger.Errorf("Failed to write pending arrival location during cross-zone admission: player=%d target_zone=%d err=%v", in.PlayerId, targetZoneId, placeErr)
			return errResp(constants.ErrUpdateLocation, "Failed to update location"), nil
		}
		if currentLoc != nil && currentLoc.SceneId != 0 {
			l.releaseSceneMember(in.PlayerId, currentLoc.SceneId, currentZoneID, currentLoc.NodeId)
		}
	}

	// 铸造没确认落盘:新 epoch 不随重定向交出去(第二条腿会在它之上落点),按推送失败回滚并回 ErrKafkaRoute。
	// 不看 GateId,理由同同 zone 第 6c 步。
	if notDurableErr != nil {
		l.Logger.Errorf("[OwnerEpochMint] Minted owner_epoch not confirmed durable during cross-zone admission; no redirect sent, rolling back location/epoch: player=%d epoch=%d target_zone=%d err=%v",
			in.PlayerId, placed.epoch, targetZoneId, notDurableErr)
		resp := errResp(constants.ErrKafkaRoute, fmt.Sprintf("owner epoch mint not durable: %v", notDurableErr))
		rollbackPlaced(resp)
		return resp, nil
	}

	// Redirect token 只有 broker ACK 后才能作为成功响应缓存，否则相同
	// request_id 会永久重放一份客户端从未收到的假成功。
	if in.GateId != "" {
		if err := l.sendRedirectToGate(in, redirect); err != nil {
			l.Logger.Errorf("Failed to push redirect to gate (placed=%v), rolling back location/epoch: %v", placement.place, err)
			resp := errResp(constants.ErrKafkaRoute, fmt.Sprintf("redirect to gate failed: %v", err))
			if placement.place {
				rollbackPlaced(resp)
			}
			return resp, nil
		}
	}

	if placement.place {
		l.Logger.Infof("Cross-zone handoff released: player=%d target_zone=%d owner_epoch=%d minted=%v (awaiting placement)",
			in.PlayerId, targetZoneId, placed.epoch, placed.minted)
	} else {
		l.Logger.Infof("Cross-zone redirect only (ownership unchanged): player=%d target_zone=%d", in.PlayerId, targetZoneId)
	}
	return &scene_manager.EnterSceneResponse{
		ErrorCode: 0,
		Redirect:  redirect,
	}, nil
}

// placeLocation 是 EnterScene 的落点写(同 zone 第 6 步、跨 zone 第一条腿),写之前置上 placementOrRouteAttempted。
// 落点 Lua 自己回「什么都没改」(errHandoffWithdrawn / errOwnerEpochConflict)时恢复成写之前的值:玩家域句柄不自动重发
// (MaxRetries=-1),铸造通道重发之后的 0 / -1 已翻成 errOwnerEpochMintResultUnknown,这两个结论确定一个字节都没写。
// 其余错误一律算写过(结果未知、没确认落盘;没发出去的也按写过算,只会让 scene 少踢)。
func (l *EnterSceneLogic) placeLocation(playerID, sceneID uint64, nodeID string, zoneID uint32,
	guard placementGuard) (placedLocation, error) {
	attemptedBefore := l.placementOrRouteAttempted
	l.placementOrRouteAttempted = true
	placed, err := placePlayerLocationCtx(l.ctx, l.svcCtx, playerID, sceneID, nodeID, zoneID, guard)
	if errors.Is(err, errHandoffWithdrawn) || errors.Is(err, errOwnerEpochConflict) {
		l.placementOrRouteAttempted = attemptedBefore
	}
	return placed, err
}

// rollbackUnknownMintResult 收尾第 6 步铸造结果未知(errOwnerEpochMintResultUnknown):首发可能已生效,也可能还没到 Redis。
//
//  1. 不推路由。用计划好的落点回滚或作废(rollbackOrVoidUnknownMint,同一段脚本原子地二选一):首发生效了就按原字节撤掉
//     (凭标记的 bump 走两段回执),铸出的值作废、一次都没下发;首发还没生效就把它作废,之后再到也写不进去;状态已被
//     并发改写则什么都不改。回滚与迟到的首发谁先在 Redis 上执行都收得住。
//  2. 之后再退人数。人数只在第 6a / 6b 步动,这一支没走到那里;removeSceneMember 按当时的 location 保留重叠的成员身份,
//     所以先回滚、后退人数,各种结局都对得上:location 指回旧落点(回滚了、作废了,或首发根本没生效)时,目标场景的预占
//     被摘掉、旧场景的身份不动;回滚没做成而首发其实生效了,location 仍指向目标,预占留下当真,旧场景的身份被摘掉。
//  3. 回 7(ErrKafkaRoute,可重试):C++ 源端走与推路由失败相同的取证路径,登录侧照常重试。凭标记的作废删掉了所凭的标记,
//     源端取证读到「epoch 没变」照常解冻。
//
// 残余:收尾的这条 EVAL 自己一个字节都没到 Redis 时(连接都拿不到),首发之后仍可能生效,留下指向从未载入玩家的目标的
// 落点。它记的 epoch 不会被原样下发:不铸造就下发之前有第 3e 步的已确认位点那道闸。
func (l *EnterSceneLogic) rollbackUnknownMintResult(in *scene_manager.EnterSceneRequest, currentLoc *scene_manager.PlayerLocation,
	currentLocRaw string, currentZoneID uint32, placed placedLocation, requiredMarker string, keepMintedEpoch bool,
	targetZoneID uint32, sceneID uint64, nodeID string, cause error) *scene_manager.EnterSceneResponse {
	l.Logger.Errorf("[OwnerEpochMint] Mint EVAL result unknown; not routing, rolling back the planned placement: player=%d epoch=%d target_scene=%d target_node=%s err=%v",
		in.PlayerId, placed.epoch, sceneID, nodeID, cause)
	resp := errResp(constants.ErrKafkaRoute, fmt.Sprintf("owner epoch mint result unknown: %v", cause))
	_, resp.OwnerEpochAfterRollback = rollbackOrVoidUnknownMint(l.ctx, l.svcCtx, l.Logger, in.PlayerId,
		currentLoc, currentLocRaw, currentZoneID, placed, requiredMarker, keepMintedEpoch)
	l.releaseSceneMember(in.PlayerId, sceneID, targetZoneID, nodeID)
	if currentLoc != nil && currentLoc.SceneId != 0 {
		l.releaseSceneMember(in.PlayerId, currentLoc.SceneId, currentZoneID, currentLoc.NodeId)
	}
	return resp
}

// rejectUnconfirmedOwnerEpoch 把「不铸造就下发 epoch 之前的落盘确认」的失败翻成应答:第 3d 步(location 带待确认回执,
// confirmPendingRollbackLocation)与第 3e 步(已确认位点对不上,ensureOwnerEpochConfirmed)共用,错误清单见 confirmOwnerEpochDurable。
// 这些拒绝都发生在任何人数扣减、落点写与路由之前:确认脚本只把 owner_epoch 原值写回,状态一个字节都没变。
func (l *EnterSceneLogic) rejectUnconfirmedOwnerEpoch(in *scene_manager.EnterSceneRequest, zoneID uint32, err error) *scene_manager.EnterSceneResponse {
	switch {
	case errors.Is(err, errOwnerEpochConflict):
		metrics.ObserveEnterSceneRejected(zoneID, "epoch_conflict")
		return errResp(constants.ErrOwnerEpochConflict, "owner epoch or location advanced concurrently while confirming the owner epoch durable; retry")
	case errors.Is(err, errOwnerEpochNotConfirmed):
		return errResp(constants.ErrKafkaRoute, fmt.Sprintf("owner epoch not confirmed durable; not routed: %v", err))
	case errors.Is(err, svc.ErrOwnerEpochMintNotSent), errors.Is(err, errOwnerEpochMinterMissing):
		return errResp(constants.ErrUpdateLocation, "owner epoch durability confirmation not sent; retry")
	default:
		l.Logger.Errorf("[OwnerEpochConfirmed] owner epoch durability confirmation failed before routing: player=%d err=%v", in.PlayerId, err)
		return errResp(constants.ErrRedis, fmt.Sprintf("owner epoch durability confirmation failed: %v", err))
	}
}

// rollbackEnterSceneAfterRouteFailure 撤掉同 zone 第 7 步推路由失败的落点,并在回滚确认生效后把人数退回去
// (目标场景的预占退回、旧场景的人数还回去)。Redis 操作尽力而为:路由失败本身才是主错误,回滚的每一种
// 失败都已记日志供修复。
//
// location 回退,epoch 只进不退(理由见 luaRollbackPlayerPlacement):铸造过的再 INCR 一格;没铸造的落点与
// 同节点 epoch 0 的铸造(keepMintedEpoch)只退 location。requiredMarker 是本次铸造所凭的交接标记原文。
// 返回 (restored, echo):restored 为 false(marker_gone / target_registered / fence_not_proof / superseded /
// redis_error / plan_error)时人数一个都不动 —— 本次落点仍在 Redis 里,目标场景的预占与旧场景的扣减正对应它;echo 由调用方填进
// EnterSceneResponse.owner_epoch_after_rollback。
//
// 第 6c 步(铸造没确认落盘)与第 7 步(推路由失败)共用;凭标记的 bump 都走两段回执(rollbackPlacementAfterPushFailure)。
func (l *EnterSceneLogic) rollbackEnterSceneAfterRouteFailure(playerID uint64, old *scene_manager.PlayerLocation, oldRaw string,
	oldZoneID uint32, placed placedLocation, requiredMarker string, keepMintedEpoch bool,
	newZoneID uint32, newSceneID uint64, newNodeID string) (bool, uint64) {
	restored, echo := rollbackPlacementAfterPushFailure(l.ctx, l.svcCtx, l.Logger, playerID, old, oldRaw, oldZoneID,
		placed, requiredMarker, keepMintedEpoch)
	if !restored {
		return false, echo
	}

	// location 已退回旧值:摘新落点时重叠的成员身份保留,再确认旧落点的成员身份。
	l.releaseSceneMember(playerID, newSceneID, newZoneID, newNodeID)
	if old != nil && old.SceneId != 0 {
		// 旧 PlayerLocation.zone_id 可能来自历史数据而为 0；调用方已经按
		// ownZoneOfScene 解析出旧 zone，必须用解析结果恢复节点成员集合。
		l.commitSceneMember(playerID, old.SceneId, oldZoneID, old.NodeId)
	}
	return true, echo
}

func (l *EnterSceneLogic) deleteEnterSceneDedupeIfValue(key, expected string) error {
	_, err := playerRedisEval(l.svcCtx, luaDeleteEnterSceneDedupeIfValue, []string{key}, expected)
	return err
}

// sendRedirectToGate pushes a RedirectToGateEvent to the current Gate via Kafka.
func (l *EnterSceneLogic) sendRedirectToGate(in *scene_manager.EnterSceneRequest, redirect *scene_manager.RedirectToGateInfo) error {
	l.placementOrRouteAttempted = true // 推送报错时 broker 也可能已投递
	targetGateId, err := strconv.ParseUint(in.GateId, 10, 32)
	if err != nil {
		return fmt.Errorf("invalid gate id %q: %w", in.GateId, err)
	}

	event := &kafkacontracts.RedirectToGateEvent{
		PlayerId:        in.PlayerId,
		SessionId:       in.SessionId,
		TargetGateIp:    redirect.TargetGateIp,
		TargetGatePort:  redirect.TargetGatePort,
		TargetGateWsUrl: redirect.TargetGateWsUrl,
		TokenPayload:    redirect.TokenPayload,
		TokenSignature:  redirect.TokenSignature,
		TokenDeadline:   redirect.TokenDeadline,
	}
	payload, err := proto.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal RedirectToGateEvent: %w", err)
	}

	cmd := &kafkacontracts.GateCommand{
		PlayerId:         in.PlayerId,
		SessionId:        in.SessionId,
		TargetGateId:     uint32(targetGateId),
		TargetInstanceId: in.GateInstanceId,
		Payload:          payload,
		EventId:          uint32(game.ContractsKafkaRedirectToGateEventEventId),
	}
	bytes, err := proto.Marshal(cmd)
	if err != nil {
		return fmt.Errorf("marshal GateCommand: %w", err)
	}

	msg, err := GateCommandMessageFor(in.GateId, fmt.Sprintf("%d", in.PlayerId), bytes)
	if err != nil {
		return fmt.Errorf("address RedirectToGate command: %w", err)
	}
	// 不用可取消 context：kafka-go 在 context 返回后仍可能继续投递批次。
	// 真实 writer 由 MaxAttempts=1 + WriteTimeout 提供有界终态。WithoutCancel 同样不可取消,只多保留请求的值:
	// trace 写进消息头,gate 处理这条命令时接上同一次进场(docs/design/distributed-tracing.md §6.2)。
	sendCtx := context.WithoutCancel(l.ctx)
	msg.Headers = kafkagotrace.Headers(sendCtx)
	if err := l.svcCtx.Kafka.WriteMessages(sendCtx, msg); err != nil {
		return fmt.Errorf("push to Kafka topic %s partition %d: %w", msg.Topic, msg.Partition, err)
	}

	l.Logger.Infof("Pushed RedirectToGate to Kafka %s/%d for player %d (gate %s)",
		msg.Topic, msg.Partition, in.PlayerId, in.GateId)
	return nil
}

// resolveScene resolves the concrete (sceneId, nodeId) for an EnterScene request.
//   - sceneId != 0: direct lookup — the caller already knows the exact scene instance.
//   - sceneId == 0, sceneConfId != 0: auto-select least-loaded channel for the map.
//   - sceneId == 0, sceneConfId == 0: fallback to the first configured main scene.
func (l *EnterSceneLogic) resolveScene(sceneId uint64, sceneConfId uint64, zoneId uint32) (uint64, string, error) {
	// Case 1: exact scene instance specified.
	if sceneId != 0 {
		// 只读请求 zone 的属主键 scene:{ctl:<z>}:<id>:node(docs/design/redis-cluster-all-domains-20261110.md §3.3)。
		// 别的 zone 的场景在这里读不到,按下面的「查无此场景」拒绝:NodeId 只在 zone 内唯一,别的 zone 的场景若属主号恰好与
		// 本 zone 某个活节点同号,当成本 zone 的活场景会把玩家派到没有它的节点。原来靠 scene:<id>:zone 守卫拦,那把键已删。
		nodeId, err := l.svcCtx.Redis.Get(sceneNodeKey(zoneId, sceneId))
		if err != nil {
			return 0, "", fmt.Errorf("scene lookup failed: %w", err)
		}
		// 控制集群句柄的 Get 对「key 不存在」返回 ("", nil)（内部把 redis.Nil 吞掉，沿用 go-zero 句柄的形状），
		// 所以 err==nil 并不代表场景存在。必须在这里把「查无此场景」拦下来。
		//
		// 漏了这一句的后果不是"查不到"，而是"凭空造出一个幽灵场景"：
		// 空 nodeId 会一路走到下面的 IsNodeAlive(zone, "")——成员不存在返回 false——
		// 被当成「场景活着但它所在的节点死了」，于是进 dead-node 自愈分支，
		// 挑一个活节点并 Set(scene:{id}:node, newNode) 把映射无 TTL 地写出来。
		// 而 CreateScene 又被 sceneConfId==0 挡掉（follow / 客户端路径正是 0），
		// 结果是：映射有了、ECS 实体没有。随后 AtomicAddSceneMemberIfSceneExists
		// 的存在性守卫（EXISTS scene:{id}:node）正好看到这把刚被伪造出来的 key，
		// 守卫失效并继续加出成员 —— 一个不在任何活跃集合里、
		// 永远不会被回收的幽灵场景，玩家被派进去后无人接收。
		if nodeId == "" {
			return 0, "", fmt.Errorf("scene %d does not exist", sceneId)
		}
		// 重复 (zone,node) 注册是身份歧义，不是普通节点死亡。若继续走
		// dead-node 自愈会静默改写 scene ownership，等于在两个同号进程中
		// 随机选一个并把现有场景迁走；必须保持映射不动并拒绝本次请求。
		if isKnownNodeIdentityAmbiguous(zoneId, nodeId) {
			return 0, "", fmt.Errorf("scene %d maps to ambiguous node identity zone=%d node=%s", sceneId, zoneId, nodeId)
		}
		// Validate the mapped node is still alive; reassign if dead.
		if !IsNodeAlive(l.svcCtx, zoneId, nodeId) {
			return l.reassignSceneOffDeadNode(sceneId, sceneConfId, zoneId, nodeId)
		}
		return sceneId, nodeId, nil
	}

	// Need a scene_conf_id to allocate.
	if sceneConfId == 0 {
		defaultConf, ok := defaultWorldConfID()
		if !ok {
			return 0, "", fmt.Errorf("no scene_conf_id provided and no default world scene configured")
		}
		sceneConfId = defaultConf
	}

	// Case 2: auto-select least-loaded channel.
	sid, nid, err := SelectOrRecoverWorldChannel(l.ctx, l.svcCtx, sceneConfId, zoneId)
	if err != nil || sid == 0 {
		return 0, "", fmt.Errorf("no available channel for conf %d in zone %d", sceneConfId, zoneId)
	}
	return sid, nid, nil
}

// deadNodeReassignFollowUpTimeout 是死节点改派里收尾动作的时限:归属落地后提交 Agones 名额、没用上的名额放弃,
// CAS 落空后回收预建的实体。它们都不挂请求 ctx —— 请求超时或取消时,K8s / RPC 写入可能已经生效、
// 本端却拿到错误(名额白占一份,或实体没回收)。时限只为不让 EnterScene 的应答被拖住。
const deadNodeReassignFollowUpTimeout = 3 * time.Second

// reassignSceneOffDeadNode 是 resolveScene 的死节点自愈:场景 sceneId 的属主 deadNode 已摘出负载集。
// 只给大世界频道做,顺序与 rebalance(migrateWorldChannel)相同:先在落点的 GameServer 上占 Agones 名额,
// 再在落点上建实体,然后用 reassignSceneNode 的 CAS 改归属,最后提交名额。
//
// 先占名额(docs/design/agones-scene-node-high-density.md §13.10):不把频道搬进 Agones 认为已经满了的进程。
// 属主已死、频道必须搬走,挑中的节点满了就交给 GSA 在本 zone 另挑一台有空位的,落点改成它;哪台都占不到就
// 不搬,归属一个字节不改,回错误由上游重试(FleetAutoscaler 扩出空位之后就能搬)。之后任何一步没成都放弃这次占的名额。
//
// 只给频道做:
//   - 频道是常驻的,死节点上那份必须在别处重建,玩家才有地方去;rebalance、init 与懒改派做的是同一件事。
//   - 副本 / 镜像是一次性的,状态随死节点一起丢了,过了屏障由死节点收尾(reconcileDeadNodeScenes)销毁。
//     在别处重建只能得到一个空壳,而且重建参数只能信请求带来的 scene_conf_id:这条路径上带 conf 的请求
//     都源自客户端 EnterSceneC2S(含被 18 拒后照抄重发的那一次),值不可信;镜像的 mirror_config_id /
//     creator_ids 也无从恢复。服务端发起的跟随、进镜像、登录本来就不带 conf,修复前也走不到重建。
//   - 频道身份以 world_channels:{ctl:<z>}:<conf> 的成员资格为准,请求的 conf 必须正是该频道所属的地图。
//     这同时堵住了拿一张对不上的 conf 把频道重建成别的地图(见 constants.ErrChannelUnavailable 的注释),
//     以及把别的 zone 的场景当成本 zone 的来重建 —— 频道集合按 zone 分开。
//     成员资格判两次:建实体之前先判一次,不是频道就不白建;提交时 reassignWorldChannelNode 在 CAS 脚本里
//     再判一次,与缩容排空的 SREM 互斥(见该函数注释)。
//
// 先建后改:反过来的话,两步之间玩家会被派到还没有这个场景的节点;CreateScene 一旦失败(节点拒绝、
// 请求 ctx 被截断),归属已经指过去,后续请求读到属主活着就直接用,要等下一次 initWorldScenesForZone
// 被触发(fullSync、节点上线、慢路径建频道、扩容,不是周期任务)才补建。先建的话,CreateScene 失败
// 一个字节都不改,下一次请求从头再来;CAS 落空时回收预建的实体。
//
// deadNode 是调用方读到的属主。读与写之间隔着屏障判定、选节点和一次 RPC,期间别的写者可能已经改派走:
// 另一个副本上的 EnterScene、rebalance、initWorldScenesForZone、懒改派,CAS 保证只有一个落地。
// 记账(属主映射、两侧 node:{ctl:<z>}:<n>:scenes、两侧 scene_count)由 CAS 脚本同批改,与
// scene_registration.go 登记新场景时写的三项一致。
//
// 「已摘出负载集」之外还要 etcd 确认属主不在册(world_channel_owner_gone.go,2026-12-05):负载集是领导者按自己的
// 镜像写的派生物,镜像停住时在册的活节点也会被留在外面。在册或读不到都不搬。
//
// 成员资格、屏障与 etcd 复核之后的搬迁(moveChannelOffDeadNode)在本进程里按频道合并(joinChannelMove,
// channel_move_flight.go):同时到的自愈与懒改派只跑一次,其余请求等它的结果。
func (l *EnterSceneLogic) reassignSceneOffDeadNode(sceneId, sceneConfId uint64, zoneId uint32, deadNode string) (uint64, string, error) {
	if sceneConfId == 0 {
		return 0, "", fmt.Errorf("scene %d is on dead node %s and cannot be recreated without scene_conf_id", sceneId, deadNode)
	}
	isChannel, err := l.svcCtx.Redis.Sismember(worldChannelsKey(zoneId, sceneConfId), strconv.FormatUint(sceneId, 10))
	if err != nil {
		return 0, "", fmt.Errorf("scene %d is on dead node %s and its world channel membership lookup failed: %w", sceneId, deadNode, err)
	}
	if !isChannel {
		return 0, "", fmt.Errorf("scene %d is on dead node %s and is not a channel of world map %d in zone %d; only world channels are rebuilt elsewhere, instances are destroyed by the dead-node reconcile",
			sceneId, deadNode, sceneConfId, zoneId)
	}
	// 再入屏障:节点刚从 etcd 消失不代表它已经停笔。C++ 老节点只在重注册失败
	// (kReRegistrationFailed)时才走冲突关停,有界(kDrainBudget 15s)地存盘并改派玩家;
	// 其余失租只重注册、不停写。屏障让这段写先落完,新节点再
	// CreateScene + load,免得老进程的最后一笔进度被写权行拒掉而白丢。
	// 它挡的是"交错造成的进度丢失",不是双写正确性:迟到的老进程写由 TiDB 写权行挡住
	// (新节点认领抬代次后回 STALE_OWNER / NOT_HOLDER,只丢不盖)。
	// 屏障没走完时**一个字节都不改**,返回可重试错误让上游带着同样的
	// scene_conf_id 退避重试。见 docs/design/scene-owner-reentry-barrier.md §3.2。
	if reentryBarrierBlocks(l.svcCtx, zoneId, deadNode, barrierSiteResolveScene) {
		return 0, "", fmt.Errorf("scene %d owner node %s was just declared dead and its reentry barrier has not elapsed: %w",
			sceneId, deadNode, ErrReentryBarrierPending)
	}
	// 「已摘出负载集」不是死亡的正面证据:负载集由领导者按自己的注册表镜像增删,镜像停住时一个失租后重新注册的活节点
	// 会一直留在外面。搬之前向 etcd 复核它确实不在册(world_channel_owner_gone.go,2026-12-05);在册或读不到都不搬,
	// 一个字节不改。回的是普通错误(不是 ErrReentryBarrierPending):上游按「这个场景暂时进不去」处理,短重连回落
	// 默认大世界,与下面占不到名额等「归属不变」的失败同一口径 —— 这不是等一个屏障就会过去的状态,要等领导者的视图恢复。
	if !worldChannelOwnerGoneConfirmedByEtcd(l.ctx, l.svcCtx, zoneId, deadNode) {
		return 0, "", fmt.Errorf("scene %d: owner node %s is not in the load set but etcd does not confirm it is gone; ownership unchanged",
			sceneId, deadNode)
	}
	// 同一进程里同时到的自愈按频道合并成一次(joinChannelMove,2026-11-11):节点一死,它上面的玩家会一起重连进这个
	// 频道,每个请求各占一次名额、各建一次实体,只会放大 K8s 写入与白建白拆。上面的廉价复核每个请求自己做:
	// 带不了 scene_conf_id、不是这张图的频道的请求不去发起或带坏别人的那一次。
	newNodeId, err := joinChannelMove(l.ctx, sceneId, func() (string, error) {
		return l.moveChannelOffDeadNode(sceneId, sceneConfId, zoneId, deadNode)
	})
	if err != nil {
		return 0, "", err
	}
	return sceneId, newNodeId, nil
}

// moveChannelOffDeadNode 是 reassignSceneOffDeadNode 的搬迁一半(调用方已做完成员资格、再入屏障与 etcd 的复核):挑节点、
// 先占名额、建实体、改派 CAS、提交名额,回频道此刻的属主。CAS 落空时回 adoptOwnerAfterLostReassign 重读到的属主。
func (l *EnterSceneLogic) moveChannelOffDeadNode(sceneId, sceneConfId uint64, zoneId uint32, deadNode string) (string, error) {
	// 频道只能落在能承载大世界的节点上(仅承载副本的节点会在 C++ EnterScene 按类型拒绝)。
	bestNodeId, err := GetBestNodeForPurpose(l.ctx, l.svcCtx, zoneId, constants.NodePurposeWorld)
	if err != nil {
		return "", fmt.Errorf("scene %d mapped to dead node %s and no live world-hosting node: %w", sceneId, deadNode, err)
	}
	// 先占名额:挑中的节点满了时落点换成回落分配挑的节点(见函数注释)。
	newNodeId, placement, ok := reserveAgonesRoomForWorldChannel(l.ctx, l.svcCtx, zoneId, sceneId, bestNodeId, true)
	if !ok {
		return "", fmt.Errorf("scene %d on dead node %s: no Agones room capacity in zone %d, ownership unchanged",
			sceneId, deadNode, zoneId)
	}
	if newNodeId == deadNode {
		// 回落分配挑中了属主自己:搬过去等于没搬。调用方刚向 etcd 复核过它不在册,走到这里是它的 GameServer 还在、
		// 本副本的镜像还留着它的 Pod 地址(GSA 按镜像里的 Pod 地址认节点),或它恰在复核之后注册了回来。
		l.abandonAgonesRoomAfterReassign(zoneId, placement, "fallback_picked_old_owner")
		return "", fmt.Errorf("scene %d on dead node %s: free allocation picked the dead owner, ownership unchanged",
			sceneId, deadNode)
	}
	// 再分配这次放置的代次,带着它建实体,挂请求 ctx(docs/design/world-channel-placement-generation.md)。
	// 任何失败(计数器出错、节点拒绝、请求被截断、超时)都在改归属之前返回,归属一个字节都没改,占的名额放弃。
	// 截断与超时的结论未知:节点可能已经建出实体,这份实体不回收 —— 下一次改派多半仍挑它,按 scene_id 幂等复用;
	// 与 migrateWorldChannel 建场景失败时的取舍相同。
	generation, err := allocatePlacementGeneration(l.svcCtx, zoneId)
	if err != nil {
		l.abandonAgonesRoomAfterReassign(zoneId, placement, "placement_generation_unavailable")
		return "", fmt.Errorf("scene %d on dead node %s, ownership unchanged: %w", sceneId, deadNode, err)
	}
	if _, err := RequestNodeCreateSceneAtGeneration(l.ctx, l.svcCtx, zoneId, newNodeId, uint32(sceneConfId), sceneId, generation); err != nil {
		l.abandonAgonesRoomAfterReassign(zoneId, placement, "create_scene_failed")
		return "", fmt.Errorf("scene %d on dead node %s: CreateScene on %s failed, ownership unchanged: %w", sceneId, deadNode, newNodeId, err)
	}
	if !reassignWorldChannelNode(l.svcCtx, zoneId, sceneId, deadNode, newNodeId, worldChannelsKey(zoneId, sceneConfId), generation) {
		_, owner, err := l.adoptOwnerAfterLostReassign(sceneId, sceneConfId, zoneId, deadNode, newNodeId, generation, placement)
		return owner, err
	}
	l.Logger.Infof("resolveScene: world channel %d was on dead node %s, reassigned to %s", sceneId, deadNode, newNodeId)
	l.commitAgonesRoomAfterReassign(sceneId, zoneId, newNodeId, placement)
	return newNodeId, nil
}

// adoptOwnerAfterLostReassign 处理 reassignSceneOffDeadNode 的 CAS 落空。此时 triedNode 上已经按放置代次 generation
// 预建了实体、在它的 GameServer 上占了名额(placement,没开 Agones 时为 nil);reassignWorldChannelNode 本次什么都没写,
// Redis 出错除外(脚本可能已执行,结论未知)。按这次的代次跑一次回收(reclaimUnownedWorldChannelEntity,限时
// deadNodeReassignFollowUpTimeout,不挂请求 ctx):在一个脚本里比对属主、抬代次高水位,属主不是 triedNode 才拆预建的
// 实体。比对时读到的属主就是重读结果,据此定应答,不再改派。
//
// 不为落空另开错误码:落空的常见原因是别的写者刚做完同一件事,答案已经在 Redis 里,
// 让玩家重试一圈拿到的也是这一次重读的结果。
//
//   - 比对失败:不知道预建的实体是不是现任属主的,不回收(同 destroyUnownedMigrationTarget),放弃这次的名额,回错误。
//     脚本其实已执行的话,旧条目仍记着,总数不少,之后由名额对账转过来。
//   - 属主就是 triedNode:预建的实体正是现任属主的实体 —— 别的写者挑了同一个节点,或者 Redis 报错而本次脚本
//     其实已执行。直接采用(高水位已抬到 generation,之后迁出时的拆除拆得到这份实体)。名额照常提交:别的写者已提交的,
//     记录已在这台上,这次的条目放弃;没提交的,这次就是那一份。两边都按条目,只会留一条(commitAgonesRoomTransfer)。
//
// 其余情况属主都不是 triedNode,预建的实体没有归属,已按 generation 回收(拆除失败只记日志:留下的空实体没有映射
// 指向它,不影响路由),这次的名额放弃,再按属主定结果:
//
//   - 属主是活节点:别的写者已接手,直接用它。
//   - 属主仍是 deadNode:不是被抢,是没改成 —— 第二道屏障拦下、频道在提交前被缩容排空摘出在役集合、代次过期,
//     或计数键损坏。屏障此刻仍未到就回可重试的 ErrReentryBarrierPending,否则按失败拒绝。
//   - 映射没了:场景已被销毁,与入口处「查无此场景」同一处理。
//   - 属主身份歧义或也不活:拒绝,不连环改派;下一次请求按当时的属主重新判定。
func (l *EnterSceneLogic) adoptOwnerAfterLostReassign(sceneId, sceneConfId uint64, zoneId uint32, deadNode, triedNode string,
	generation uint64, placement *agonesPlacement) (uint64, string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), deadNodeReassignFollowUpTimeout)
	reclaim, err := reclaimUnownedWorldChannelEntity(ctx, l.svcCtx, zoneId, sceneConfId, sceneId, triedNode, generation)
	cancel()
	if err != nil {
		l.abandonAgonesRoomAfterReassign(zoneId, placement, "reassign_outcome_unknown")
		return 0, "", fmt.Errorf("scene %d: reassign off dead node %s to %s has an unknown outcome and the owner check failed; the entity pre-created on %s is left in place: %w",
			sceneId, deadNode, triedNode, triedNode, err)
	}
	owner := reclaim.Owner
	if reclaim.Kept {
		l.Logger.Infof("resolveScene: scene %d reassign %s -> %s lost the CAS, but %s already owns it; adopting the pre-created entity",
			sceneId, deadNode, triedNode, triedNode)
		l.commitAgonesRoomAfterReassign(sceneId, zoneId, triedNode, placement)
		return sceneId, owner, nil
	}
	l.abandonAgonesRoomAfterReassign(zoneId, placement, "reassign_lost")

	if reclaim.DestroyErr != nil {
		l.Logger.Errorf("resolveScene: reclaiming unowned pre-created scene %d on %s failed (owner=%q): %v",
			sceneId, triedNode, owner, reclaim.DestroyErr)
	} else {
		l.Logger.Infof("resolveScene: reclaimed unowned pre-created scene %d on %s at placement generation %d (owner=%q)",
			sceneId, triedNode, generation, owner)
	}
	switch {
	case owner == "":
		return 0, "", fmt.Errorf("scene %d does not exist (destroyed while being reassigned off dead node %s)", sceneId, deadNode)
	case owner == deadNode:
		// 只取判定、不走 reentryBarrierBlocks:第二道屏障拦下时 reassignWorldChannelNode 已经记过日志与指标。
		if allowed, _ := CanReclaimDeadNode(l.svcCtx, zoneId, deadNode); !allowed {
			return 0, "", fmt.Errorf("scene %d owner node %s was just declared dead and its reentry barrier has not elapsed: %w",
				sceneId, deadNode, ErrReentryBarrierPending)
		}
		return 0, "", fmt.Errorf("scene %d: reassign off dead node %s to %s did not apply (channel left service, stale placement generation, or script error); ownership unchanged",
			sceneId, deadNode, triedNode)
	case isKnownNodeIdentityAmbiguous(zoneId, owner):
		return 0, "", fmt.Errorf("scene %d maps to ambiguous node identity zone=%d node=%s", sceneId, zoneId, owner)
	case !IsNodeAlive(l.svcCtx, zoneId, owner):
		return 0, "", fmt.Errorf("scene %d was moved off dead node %s to %s by another writer, and %s is not alive either", sceneId, deadNode, owner, owner)
	}
	l.Logger.Infof("resolveScene: scene %d reassign %s -> %s lost the CAS; current owner %s adopted", sceneId, deadNode, triedNode, owner)
	return sceneId, owner, nil
}

// commitAgonesRoomAfterReassign 在归属已经落到 newNode 之后,提交改派之前在 newNode 上预占的名额(commitReservedAgonesRoom:
// 写进记录、删旧条目)。名额只是容量记账,提交出错不拦本次进场:旧条目仍记着、新条目由在途占用护着,只会多记、不会少记,
// 在途占用过期之后对账按记录收拾。Agones 未启用时 placement 为 nil,什么都不做。
func (l *EnterSceneLogic) commitAgonesRoomAfterReassign(sceneId uint64, zoneId uint32, newNode string, placement *agonesPlacement) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), deadNodeReassignFollowUpTimeout)
	defer cancel()
	commitReservedAgonesRoom(ctx, l.svcCtx, zoneId, sceneId, newNode, placement)
}

// abandonAgonesRoomAfterReassign 放弃改派之前预占、最终没用上的名额(建实体失败、CAS 落空且属主不是落点等)。
// 删条目失败不用管:在途占用已删,没有记录指着的条目由对账当孤儿收。Agones 未启用时 placement 为 nil,什么都不做。
func (l *EnterSceneLogic) abandonAgonesRoomAfterReassign(zoneId uint32, placement *agonesPlacement, reason string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), deadNodeReassignFollowUpTimeout)
	defer cancel()
	abandonAgonesPlacement(ctx, l.svcCtx, zoneId, placement, reason)
}

func (l *EnterSceneLogic) resolveSceneForEnter(sceneId uint64, sceneConfId uint64, zoneId uint32, playerId uint64) (uint64, string, bool, error) {
	if sceneId != 0 {
		sid, nid, err := l.resolveScene(sceneId, sceneConfId, zoneId)
		return sid, nid, false, err
	}

	if sceneConfId == 0 {
		defaultConf, ok := defaultWorldConfID()
		if !ok {
			return 0, "", false, fmt.Errorf("no scene_conf_id provided and no default world scene configured")
		}
		sceneConfId = defaultConf
	}

	// 这张图一个频道都没有(zone 刚起、领导者还没铺完)时当场补铺再挑,与 CreateScene 的慢路径一致(world_channel_on_demand.go)。
	sid, nid, err := reserveWorldChannelCreatingOnDemand(l.ctx, l.svcCtx, sceneConfId, zoneId, playerId)
	if err != nil || sid == 0 {
		return 0, "", false, fmt.Errorf("no available channel for conf %d in zone %d", sceneConfId, zoneId)
	}
	return sid, nid, true, nil
}

// defaultWorldConfID 是「请求没指定地图(scene_conf_id = 0)时落哪张图」的唯一口径:World 表第一行
// (FindAll 返回的是按表序的切片,顺序确定)。场景解析(resolveScene / resolveSceneForEnter)与跨 zone
// 第一条腿的地图预检(rejectTravelToUnopenedMap)都从这里取 —— 预检与第二条腿必须看同一张图。
// ok=false:World 表为空,没有默认大世界可落。
func defaultWorldConfID() (uint64, bool) {
	wids := worldConfIds()
	if len(wids) == 0 {
		return 0, false
	}
	return wids[0], true
}

// routePlayerToGate builds a GateCommand and pushes it to the gate's Kafka topic.
//
// homeZoneID 与 ownerEpoch 必须随事件走,不能让 C++ 节点自己去 Redis / data_service
// 读:两次改派挨得近时,先派的节点若在后一次推进之后才读,会读到后一次的值并与
// 后派的节点一样自认为最新 —— 双主。事件里带的值才是「这一次路由决策」的值。
//
// login_generation 原样取 in.LoginGeneration,scene_manager 不补值(scene-enter-session-fence.md §4):
// 入场裁决在 scene 的入场栅栏;scene_manager 只在入口用它做落点会话身份裁决(decidePlacementIdentity),
// 不改写下发的值。scene 自发的 EnterScene 带实体已放行的代次(≤ gate 会话值,旧版 scene 为 0),
// gate 对同一角色按会话见过的最高值取 max 盖章。同节点顶号时 owner_epoch 不变,
// 这个值是 scene 区分新旧两次登录的唯一依据,所以同一落点重连那条路由也必须带本次请求的值。
func (l *EnterSceneLogic) routePlayerToGate(in *scene_manager.EnterSceneRequest, nodeId string, sceneId uint64,
	homeZoneID uint32, ownerEpoch uint64) error {
	l.placementOrRouteAttempted = true // 推送报错时 broker 也可能已投递
	targetNodeId, err := strconv.ParseUint(nodeId, 10, 32)
	if err != nil {
		return fmt.Errorf("invalid scene node id %q: %w", nodeId, err)
	}
	targetGateId, err := strconv.ParseUint(in.GateId, 10, 32)
	if err != nil {
		return fmt.Errorf("invalid gate id %q: %w", in.GateId, err)
	}

	event := &kafkacontracts.RoutePlayerEvent{
		SessionId:       in.SessionId,
		TargetNodeId:    uint32(targetNodeId),
		SceneId:         sceneId,
		PlayerId:        in.PlayerId,
		HomeZoneId:      homeZoneID,
		OwnerEpoch:      ownerEpoch,
		LoginGeneration: in.LoginGeneration,
		OwnerRevision:   in.OwnerRevision,
	}
	payload, err := proto.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal RoutePlayerEvent: %w", err)
	}

	cmd := &kafkacontracts.GateCommand{
		PlayerId:         in.PlayerId,
		TargetNodeId:     uint32(targetNodeId),
		SessionId:        in.SessionId,
		Payload:          payload,
		TargetGateId:     uint32(targetGateId),
		TargetInstanceId: in.GateInstanceId,
		EventId:          uint32(game.ContractsKafkaRoutePlayerEventEventId),
	}
	bytes, err := proto.Marshal(cmd)
	if err != nil {
		return fmt.Errorf("marshal GateCommand: %w", err)
	}

	msg, err := GateCommandMessageFor(in.GateId, fmt.Sprintf("%d", in.PlayerId), bytes)
	if err != nil {
		return fmt.Errorf("address RoutePlayer command: %w", err)
	}
	// 不用可取消 context：kafka-go 在 context 返回后仍可能继续投递批次。
	// 真实 writer 由 MaxAttempts=1 + WriteTimeout 提供有界终态。WithoutCancel 同样不可取消,只多保留请求的 trace
	// (同 sendRedirectToGate)。
	sendCtx := context.WithoutCancel(l.ctx)
	msg.Headers = kafkagotrace.Headers(sendCtx)
	if err := l.svcCtx.Kafka.WriteMessages(sendCtx, msg); err != nil {
		return fmt.Errorf("push to Kafka topic %s partition %d: %w", msg.Topic, msg.Partition, err)
	}

	l.Logger.Infof("Pushed RoutePlayer to Kafka %s/%d for player %d (gate %s) -> node %s home_zone=%d owner_epoch=%d login_generation=%d",
		msg.Topic, msg.Partition, in.PlayerId, in.GateId, nodeId, homeZoneID, ownerEpoch, in.LoginGeneration)
	return nil
}
