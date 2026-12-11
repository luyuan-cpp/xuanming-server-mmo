package logic

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	smpb "proto/scene_manager"
	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"
	"shared/kafkacmd"
	"shared/ownerepoch"
	"shared/redisslot"

	kafkago "github.com/segmentio/kafka-go"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"
)

// placementKeys 是落点脚本(铸造与不铸造两段)的 KEYS,全部在玩家自己的 slot 上(scene_keys_contract_test.go)。
func placementKeys(playerId uint64) []string {
	return []string{ownerepoch.OwnerEpochKey(playerId), getPlayerLocationKey(playerId), ownerepoch.HandoffKey(playerId), locationRevisionKey(playerId), locationRevisionFloorKey(playerId)}
}

func getPlayerLocationKey(playerId uint64) string {
	return redisslot.LocationKey(playerId)
}

// GateTopicName returns the Kafka topic name for gate control-plane commands.
//
// 控制面已经从"一个 gate 一个 topic"改成"一个类型一个 topic + 按 node_id % P 定分区"
// (docs/design/control-plane-topic-partitioning-20260908.md),所以 topic 名不再依赖
// gateId —— 参数留着只为调用点可读,落点由 GateCommandMessageFor 一起算。
func GateTopicName(gateId string) string {
	return kafkacmd.GateCommandTopic()
}

// GateCommandMessageFor 组一条发往指定 gate 的命令消息(topic + 显式分区一起给)。
// topic 与分区必须成对产生:分开拼一定会漂移,而漂移的表现是消息落到没人 assign
// 的分区上、Kafka 一个错都不报。
func GateCommandMessageFor(gateId string, key string, value []byte) (kafkago.Message, error) {
	return kafkacmd.GateCommandMessage(gateId, key, value)
}

// GetPlayerLocation retrieves the current scene and node for a player
func GetPlayerLocation(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64) (*smpb.PlayerLocation, error) {
	loc, _, err := getPlayerLocationWithRaw(svcCtx, playerId)
	return loc, err
}

func getPlayerLocationWithRaw(svcCtx *svc.ServiceContext, playerId uint64) (*smpb.PlayerLocation, string, error) {
	loc, raw, _, err := getPlayerLocationSnapshot(svcCtx, playerId)
	return loc, raw, err
}

// UpdatePlayerLocation 把玩家落到 (zone, scene, node),同时铸造一个新的归属 epoch。
//
// 这是 player:{id}:location 的**唯一**写入口(EnterScene 之外只有测试夹具会调它):
// location 与 owner_epoch 必须在同一段 Lua 里一起推进,分开写就会出现「epoch 已经
// 是 N+1、location 还写着 N」的窗口,C++ 侧的存盘 CAS 会据此把正常持有者当成
// 已废黜。细节见 placePlayerLocation。
//
// guard 的 identity 与 expectLoc 都留零值(无身份、原文期望 any),行为与加会话身份之前相同 ——
// 它只供测试夹具摆初始状态,不经过 EnterScene 的身份裁决。
func UpdatePlayerLocation(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64, sceneId uint64, nodeId string, zoneId uint32) error {
	observed, err := currentOwnerEpoch(svcCtx, playerId)
	if err != nil {
		return err
	}
	_, err = placePlayerLocationCtx(ctx, svcCtx, playerId, sceneId, nodeId, zoneId, placementGuard{observedEpoch: observed, mint: true})
	return err
}

// placedLocation 是一次成功落点留下的精确值,供路由失败时做 exact-value 回滚(回滚 Lua 以「location 仍是
// raw、epoch 仍是 epoch」为前提,见 owner_epoch.go luaRollbackPlayerPlacement)。
type placedLocation struct {
	revision    uint64
	tag         string
	previousTag string
	// epoch 是写进 location、并随 RoutePlayerEvent 下发的 owner_epoch:
	// 铸造时 = max(观察值 + 1, 存档观察值 + 1, 当前毫秒)(mintTargetEpoch),不铸造时 = 观察值本身。
	epoch uint64
	// minted 记录本次是否推进了 epoch,回滚据此选择 bump(再 INCR 一格,epoch 只进不退)或 keep
	// (epoch 键不动,只退 location);见 planRouteRollback。
	minted bool
	// raw 是写进 player:{id}:location 的精确 protobuf 字节。
	raw string
	// observedEpoch / observedRaw 是这次写入发出时所凭的前提:落点 Lua 的 epoch 期望值与 location 原文期望(missing 时为空串)。
	// 铸造结果未知的回滚用它们认出「首发还没生效」并把它作废(owner_epoch.go luaRollbackPlayerPlacement「作废」)。
	// 侧车的观察值就是上面的 previousTag。observedKnown 为 false = 原文期望是 any(测试夹具、UpdatePlayerLocation),
	// 没有可比的原文,不作废。
	observedEpoch uint64
	observedRaw   string
	observedKnown bool
}

// placementGuard 是一次落点的并发前提,全部来自本次 EnterScene 开头的同一次观察。
type placementGuard struct {
	ownerRevision uint64
	observedTag   string
	// observedEpoch:落点 Lua 的 CAS 期望值(键不存在按 0)。
	observedEpoch uint64
	// mint:持有者换了才铸造新 epoch(见 placePlayerLocation)。
	mint bool
	// requiredMarker:非空 = 本次放行凭的是这份 handoff 标记原文,落点 Lua 里它必须
	// 原样还在(见 luaMintEpochAndSetLocation)。只对 mint=true 有意义。
	requiredMarker string
	// pendingSceneConfID 不是并发前提,是随「等待落点」一起写进 location 的目标地图
	// (PlayerLocation.pending_scene_conf_id);放在这里只为不再给 placePlayerLocation 加位置参数。
	// 常规落点(nodeId 非空)必须留 0。
	pendingSceneConfID uint64
	// identity 也不是并发前提,是本次落点要写进 location 的会话身份(decidePlacementIdentity 给出的
	// 「应写入的身份」,scene-enter-chain-residuals.md §5.2 ②)。零值 = 无身份,只有测试夹具会这样写。
	identity placementIdentity
	// expectLoc:location 原文期望(落点 Lua 的 ARGV[4] / ARGV[5],见 luaLocationExpectCheck)。
	// 零值 mode 即 any(不检查),**只供测试夹具与 UpdatePlayerLocation 使用**;生产构造点(跨区 guard、
	// 常规 guard、samePlacement 的身份写)必须用 expectObservedLocation 显式填 missing / present ——
	// 漏填时原文 CAS 静默失效,由 enterscene_identity_test.go 里每处构造点的「观察之后 location 变化 → 19」用例守住。
	expectLoc locationExpectation
}

// locationExpectMode 是落点 Lua 对 location 原文的期望模式(ARGV[4])。零值 = any。
type locationExpectMode uint8

const (
	// locationExpectAny:不检查(ARGV[4] 传空串)。只供测试夹具与 UpdatePlayerLocation。
	locationExpectAny locationExpectMode = iota
	// locationExpectMissing:观察时没有 location,提交时也必须没有。
	locationExpectMissing
	// locationExpectPresent:提交时 location 必须逐字节等于观察原文。
	locationExpectPresent
)

// luaArg 是 Lua 实参里的写法,与 luaLocationExpectCheck 的字面量一一对应。
func (m locationExpectMode) luaArg() string {
	switch m {
	case locationExpectMissing:
		return "missing"
	case locationExpectPresent:
		return "present"
	default:
		return ""
	}
}

// locationExpectation 是一次落点对 location 原文的期望:模式 + present 时的期望原文。
type locationExpectation struct {
	mode locationExpectMode
	raw  string
}

// expectObservedLocation 按本次 EnterScene 开头观察到的 location 原文给出期望:没有 location = missing,
// 否则 present + 观察原文。observedRaw 必须是 Gone / Dead 过滤**之前**的原文 —— 过滤只决定换手门放不放过,
// 提交时 Redis 里的 location 仍是观察到的那一份才说明观察之后没人改过它。
func expectObservedLocation(observedRaw string) locationExpectation {
	if observedRaw == "" {
		return locationExpectation{mode: locationExpectMissing}
	}
	return locationExpectation{mode: locationExpectPresent, raw: observedRaw}
}

// placePlayerLocation 写入 location,并按 mint 决定是否同时铸造新的归属 epoch;
// 「epoch 仍是 observedEpoch」的比对与写入在同一段 Lua 里原子完成。
//
// observedEpoch 是调用方在本次 EnterScene 开头读到的值(键不存在按 0),换手门的
// 标记比对用的也是它。这里**不重新 GET**:本次决策(源是否已落盘、要不要铸造)
// 全部建立在那一次观察上,观察之后只要有并发 EnterScene 推进过 epoch,CAS 就必须
// 失败 —— 返回 errOwnerEpochConflict,Redis 里**什么都没改**,调用方拒绝本次请求、
// 不发路由,由先到者决定归属。
//
// 同一段 Lua 还比 location 原文(guard.expectLoc,scene-enter-chain-residuals.md §5.2 ③):本次的会话身份判定
// 也建立在那一次观察上,观察之后 location 被改写或删除(另一次登录写了身份、LeaveScene 删了它)时同样返回
// errOwnerEpochConflict。owner_epoch CAS 只挡得住「有人铸造」,同节点不铸造的落点与 samePlacement 改写
// location 不动 epoch,只有原文期望挡得住。写入的 location 带 guard.identity。
//
// mint=true(持有者换了:首次落点 / 过了标记门的交接 / 跨 zone 放行 / 等待落点
// 的第二条腿)→ luaMintEpochAndSetLocation,location 里记 max(observedEpoch+1, 存档观察值+1, 当前毫秒)(G3a 墙钟地板 + 存档观察值,见 mintTargetEpoch)。
// mint=false(持有者没换:同节点换图;或 dev 旁路下无标记的跨节点交接,保持旧的
// 竞态语义让旧节点的释放存盘照常落地)→ luaSetLocationIfEpoch,epoch 不动。
//
// 为什么不是「先 INCR 得 N,再 CAS-SET location」:那样两条命令之间进程一旦崩溃,
// 侧车键会永久领先 location 一格,而当前持有者手里还是旧 epoch,它之后每一次存盘
// 都会被 C++ 的 epoch CAS 拒掉、最终销毁实体 —— 一次 scene_manager 崩溃变成玩家
// 被踢 + 最终态丢失。把 INCR 放进 Lua 与 SET 同一原子域,这个窗口就不存在;
// 「CAS 失败 = 有并发请求抢先铸造」的语义完全一样。
//
// nodeId 为空、sceneId 为 0 表示「跨 zone 交接已放行、等待目标 zone 落点」:
// 此时没有任何节点持有该玩家,只有 zone 与 epoch 有意义(cross-zone-scene-travel.md CZ-4)。
//
// 本函数不带 ctx,铸造的 WAITAOF 按配置值等、不受请求截止约束 —— 只给单测直接调用;生产入口(EnterScene 的两处落点、
// UpdatePlayerLocation)一律走 placePlayerLocationCtx。
func placePlayerLocation(svcCtx *svc.ServiceContext, playerId uint64, sceneId uint64, nodeId string, zoneId uint32,
	guard placementGuard) (placedLocation, error) {
	return placePlayerLocationCtx(context.Background(), svcCtx, playerId, sceneId, nodeId, zoneId, guard)
}

// placePlayerLocationCtx 是 placePlayerLocation 的本体。ctx 是请求 ctx:mint=true 时铸造的截止时间由它推出
// (ownerEpochMintContext,给铸造之后的同步推路由留足时间)。
//
// mint=true 的铸造经 svcCtx.OwnerEpochMint 执行:铸造 EVAL 与紧随的 WAITAOF 在同一条连接、同一个 pipeline 里
// (docs/design/zone-redis-regression-guard-20261022.md §4.3.2 G3b)。返回值在原有之外多三种:
//   - errOwnerEpochMintNotDurable(包装):铸造已写进 Redis 但没确认落盘,**placed 有效**,调用方按推路由失败回滚;
//   - errOwnerEpochMintResultUnknown(包装):铸造 EVAL 结果未知(svc 报结果未知,或重发之后回 0 / -1),首发可能已生效,
//     **placed 有效**(是这次计划写下的落点,连同它所凭的观察值),调用方回滚或作废、不推路由(见该哨兵的注释);
//   - svc.ErrOwnerEpochMintNotSent(errors.Is 可判):一次都没到达 Redis(预算不够发 WAITAOF、取不到连接),一个字节都没改;
//     调用方按通用落点错误回 3。
//
// mint=false 的 CAS 写不铸造新 epoch,不发 WAITAOF,走 svcCtx.PlayerRedis。
func placePlayerLocationCtx(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64, sceneId uint64, nodeId string, zoneId uint32,
	guard placementGuard) (placedLocation, error) {
	observedEpoch, mint := guard.observedEpoch, guard.mint
	placedEpoch := observedEpoch
	script := luaSetLocationIfEpoch
	clockBehind := false
	storeObserved := uint64(0)
	if mint {
		if svcCtx.OwnerEpochMint == nil {
			return placedLocation{}, errOwnerEpochMinterMissing
		}
		// 存档观察值只在铸造时读(多一次 GET,与玩家其余键同槽):不铸造的落点下发的是观察值,与它无关。
		// 它和本次观察之间不要求原子:读完之后才写进来的值这次没越过,认领再被拒一次、再报一次,下一次铸造就越过了。
		var storeErr error
		storeObserved, storeErr = storeObservedOwnerEpoch(svcCtx, playerId)
		if storeErr != nil {
			return placedLocation{}, storeErr
		}
		// 墙钟只在这里取一次:目标值写进 location 字节,也作为 ARGV[9] 随 EVAL 发出;铸造通道重发时带的是同一份
		// ARGV,重放识别才比得上(见 luaMintEpochAndSetLocation)。
		var targetErr error
		placedEpoch, clockBehind, targetErr = mintTargetEpoch(observedEpoch, storeObserved, svcCtx.OwnerEpochMint.NowMs())
		if targetErr != nil {
			return placedLocation{}, targetErr
		}
		script = luaMintEpochAndSetLocation
	}

	loc := &smpb.PlayerLocation{
		SceneId:    sceneId,
		NodeId:     nodeId,
		UpdateTime: uint64(time.Now().Unix()),
		ZoneId:     zoneId,
		OwnerEpoch: placedEpoch,

		PendingSceneConfId: guard.pendingSceneConfID,

		SessionId:       guard.identity.sessionID,
		LoginGeneration: guard.identity.loginGeneration,
		GateInstanceId:  guard.identity.gateInstanceID,
	}
	data, err := proto.Marshal(loc)
	if err != nil {
		return placedLocation{}, err
	}
	raw := string(data)

	keys := placementKeys(playerId)
	args := []any{strconv.FormatUint(observedEpoch, 10), raw, guard.requiredMarker,
		guard.expectLoc.mode.luaArg(), guard.expectLoc.raw, optionalRevisionText(guard.ownerRevision), locationRevisionTag(guard.ownerRevision, raw), guard.observedTag}
	// planned 是这次要写下的落点。成功时原样返回;铸造没确认落盘或结果未知时也原样交回,供调用方按原字节回滚。
	planned := placedLocation{epoch: placedEpoch, minted: mint, raw: raw, revision: guard.ownerRevision, tag: locationRevisionTag(guard.ownerRevision, raw), previousTag: guard.observedTag,
		observedEpoch: observedEpoch, observedRaw: guard.expectLoc.raw, observedKnown: guard.expectLoc.mode != locationExpectAny}
	var result any
	var minted svc.MintEvalResult
	if mint {
		args = append(args, strconv.FormatUint(placedEpoch, 10))
		mintCtx, cancel := ownerEpochMintContext(ctx, &svcCtx.Config)
		minted, err = svcCtx.OwnerEpochMint.EvalAndConfirm(mintCtx, script, keys, args...)
		cancel()
		if err != nil {
			if errors.Is(err, svc.ErrOwnerEpochMintResultUnknown) {
				return planned, fmt.Errorf("%w: %w", errOwnerEpochMintResultUnknown, err)
			}
			return placedLocation{}, err
		}
		result = minted.Reply
	} else {
		result, err = playerRedisEval(svcCtx, script, keys, args...)
		if err != nil {
			return placedLocation{}, err
		}
	}
	signed, parseErr := strconv.ParseInt(fmt.Sprint(result), 10, 64)
	if parseErr != nil {
		return placedLocation{}, fmt.Errorf("owner_epoch CAS returned an invalid value: %v: %w", result, parseErr)
	}
	replayed := false
	if mint {
		signed, replayed = decodeMintReply(signed)
	}
	if signed <= 0 && mint && minted.Attempts > 1 {
		// 首发结果未知、在新连接上重发后回 0 / -1:不凭标记的铸造(首次落点、等待落点的第二条腿、同节点 epoch 0)认不出自己的写;
		// 凭标记的铸造,源端可能在两次发送之间撤回或取证删掉了标记,重放识别也就认不出。首发可能已生效 —— 交回计划好的落点,
		// 由调用方回滚或作废(errOwnerEpochMintResultUnknown):生效了就按原字节撤掉,还没生效就作废,被并发改写则什么都不改。
		// 以前这里按并发冲突回 19、不回滚,生效了的落点会留在 Redis 里被之后的同落点重连原样下发。
		logx.Errorf("[OwnerEpochMint] mint EVAL resent after an unknown first result and the CAS now fails; the first attempt may have applied, rolling back the planned placement: player=%d observed_epoch=%d attempts=%d marker=%v reply=%d",
			playerId, observedEpoch, minted.Attempts, guard.requiredMarker != "", signed)
		return planned, fmt.Errorf("%w: resend after an unknown first result returned %d", errOwnerEpochMintResultUnknown, signed)
	}
	if signed == -1 {
		return placedLocation{}, errHandoffWithdrawn
	}
	if signed <= 0 {
		return placedLocation{}, errOwnerEpochConflict
	}
	returned := uint64(signed)
	if mint && returned != placedEpoch {
		// 脚本铸出的值与我们序列化进 location 的值不一致,只可能是 Lua 与这里的
		// 约定被改劈叉了。location 里的 epoch 已经是错的,必须当失败处理。
		return placedLocation{}, fmt.Errorf("owner_epoch mint result %d does not match the expected %d", returned, placedEpoch)
	}
	if clockBehind {
		// 只对真的写进 Redis 的铸造计(含重放识别命中);CAS 落败 / 标记撤回已在上面返回。
		metrics.ObserveOwnerEpochMintClockBehind()
	}
	if storeObserved > observedEpoch {
		// Redis 里的代次计数落在了存档写权行后面:zone Redis 回退过。判死释放把写权行抬到 location 这一代 + 1,计数要等
		// 下一次铸造才越过它,这期间恰好有旧代次的认领被拒也会偶发一次;无资格撤销只把写权行围到当前计数,触发不了。
		// 这次铸造已经越过写权行;持续出现按 zone-redis-regression-guard-20261022.md 排查 Redis 回退。
		metrics.ObserveOwnerEpochMintStoreAhead()
		logx.Errorf("[OwnerEpochMint] player=%d owner_epoch counter %d was behind the player_store write row (%d, reported by a refused claim); minted %d above it (zone Redis regression?)",
			playerId, observedEpoch, storeObserved, placedEpoch)
	}
	if replayed {
		// 铸造 EVAL 首发已生效、应答丢了,铸造通道在新连接上原样重发,被脚本认成「本请求已生效」(脚本在这一支把 epoch
		// 原值写回一次,所以紧随的 WAITAOF 覆盖首发那次写)。
		// 以前这里回 19、既不发重定向也不回滚;应恒近 0,持续出现说明 zone Redis 读超时频繁。
		metrics.ObserveEnterSceneMintReplayRecognized()
		logx.Infof("[MintReplay] player=%d epoch=%d zone=%d attempts=%d: owner_epoch mint EVAL was resent after an unknown result; recognised as this request's own write",
			playerId, placedEpoch, zoneId, minted.Attempts)
	}
	if mint {
		// 写进 Redis 的铸造才判落盘(上面 CAS 落败 / 标记撤回什么都没写,已经返回)。没确认时 planned 原样交回,供回滚。
		if err := observeMintDurability(minted); err != nil {
			return planned, err
		}
		if minted.Durability == svc.MintDurabilityConfirmed {
			// 等落盘确认是成功路径上唯一会到秒级的一段(everysec 下要等下一次后台刷盘),专用通道又不经 go-zero 的 Redis
			// 慢调用日志;指标随进程退出就没了,留一行给事后归因。2026-12-09 这段等待曾被误记成「启动后首条 Kafka 命令慢」
			// (docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md §7.6)。
			logx.Infof("[OwnerEpochMint] player=%d epoch=%d zone=%d durable confirm round trip %dms (mint EVAL + WAITAOF)",
				playerId, placedEpoch, zoneId, minted.Elapsed.Milliseconds())
		}
		// 确认到了(或落盘确认整个关闭):记下已确认位点,之后不铸造就下发这个值的落点不用再确认一次(owner_epoch.go「已确认位点」)。
		markOwnerEpochConfirmed(svcCtx, playerId, placedEpoch)
	}
	return planned, nil
}

// decodeMintReply 把 luaMintEpochAndSetLocation 的返回值拆成 (epoch 或状态码, 是否重放识别命中)。
// 只对铸造脚本调用:重放识别命中时脚本返回 -新epoch(≤ -2),其余返回值(-1 / 0 / 新 epoch)原样透传。
func decodeMintReply(signed int64) (int64, bool) {
	if signed < -1 {
		return -signed, true
	}
	return signed, false
}

// setLocationIdentityIfUnchanged 是 samePlacement(同一落点重连)的身份写(scene-enter-chain-residuals.md §5.2 ②):
// 克隆观察到的 location,保留 owner_epoch、rollback_receipt、update_time、pending_scene_conf_id 等全部字段,
// 只把会话身份改成 identity,用不铸造的 luaSetLocationIfEpoch 写回(present 模式,期望 = 观察原文,
// epoch = observedEpoch)。
//
//   - observed / observedRaw:本次 EnterScene 开头观察到的 location 与原文,必须成对且非空。
//   - 返回 errOwnerEpochConflict:epoch 被并发推进,或 location 在观察之后被改写 / 删除(例如 LeaveScene 删了它),
//     Redis 一个字节都没改;调用方回 19、不发路由。
//   - 只改身份,不动人数,也不动 owner_epoch 键:归属没变,持有节点的缓存必须继续合法。
//
// 调用方只在「应写入的身份 ≠ location 记的身份」时调用。写入之后若推路由失败,**不回滚身份**(§5.2 ② v0.2):
// kafka-go 报错但 broker 其实已投递时,回滚会把身份退回旧会话,重开迟到 LeaveScene 误删(b1)与陈旧换图放行(d2)。
func setLocationIdentityIfUnchanged(svcCtx *svc.ServiceContext, playerId uint64, observed *smpb.PlayerLocation,
	observedRaw string, identity placementIdentity, observedEpoch, ownerRevision uint64, observedTag string) error {
	if observed == nil || observedRaw == "" {
		return fmt.Errorf("same-placement identity write is missing the observed location: observed_nil=%v raw_len=%d", observed == nil, len(observedRaw))
	}
	updated := proto.Clone(observed).(*smpb.PlayerLocation)
	updated.SessionId = identity.sessionID
	updated.LoginGeneration = identity.loginGeneration
	updated.GateInstanceId = identity.gateInstanceID
	data, err := proto.Marshal(updated)
	if err != nil {
		return err
	}
	expect := expectObservedLocation(observedRaw)
	newTag := ""
	if observedTag != "" {
		newTag = locationRevisionTag(ownerRevision, string(data))
	}
	result, err := playerRedisEval(svcCtx, luaSetLocationIfEpoch,
		placementKeys(playerId),
		strconv.FormatUint(observedEpoch, 10), string(data), "", expect.mode.luaArg(), expect.raw, optionalRevisionText(ownerRevision), newTag, observedTag)
	if err != nil {
		return err
	}
	signed, parseErr := strconv.ParseInt(fmt.Sprint(result), 10, 64)
	if parseErr != nil {
		return fmt.Errorf("same-placement identity write returned an invalid value: %v: %w", result, parseErr)
	}
	if signed <= 0 {
		return errOwnerEpochConflict
	}
	return nil
}

// DeletePlayerLocation removes the player's location from Redis.
//
// 刻意**不删** player:{id}:owner_epoch:epoch 是单调递增的归属代际,删掉再从 1
// 开始铸造会让一个旧节点手里的旧值重新"合法";下一次 EnterScene 在它之上继续铸造(至少 +1)。
func DeletePlayerLocation(ctx context.Context, svcCtx *svc.ServiceContext, playerId uint64) error {
	return svcCtx.PlayerRedis.Del(ctx, getPlayerLocationKey(playerId)).Err()
}

// ownZoneOfScene 回答「只给了场景号,它在哪个 zone」:场景在本进程的 zone 时回本 zone,否则回 0(没有记录)。
//
// 场景所在的 zone 不再单独存一把键(原 scene:<id>:zone 与读它的 GetSceneZone / lookupSceneZone,2026-11-12 删):
// zone 已是场景键地址的一部分(scene:{ctl:<z>}:<id>:*),控制域只读本 zone 的键(docs/design/redis-cluster-all-domains-20261110.md
// §3.3)。所以别的 zone 的场景、已销毁的场景与读失败都回 0,与原来「scene:<id>:zone 没有记录」走同一个结局;调用方
// 拿到 0 时按各自「zone 未知」的口径处理(EnterScene 落回第 1b 步的去向,判死不认)。
func ownZoneOfScene(svcCtx *svc.ServiceContext, sceneID uint64) uint32 {
	own := svcCtx.Config.ZoneId
	exists, err := svcCtx.Redis.Exists(sceneNodeKey(own, sceneID))
	if err != nil || !exists {
		return 0
	}
	return own
}
