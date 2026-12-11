package clientplayerloginlogic

import (
	"context"
	"errors"
	"fmt"
	"login/internal/config"
	"login/internal/logic/pkg/ctxkeys"
	"login/internal/logic/pkg/homezone"
	"login/internal/logic/pkg/locker"
	"login/internal/logic/pkg/loginsession"
	"login/internal/logic/pkg/sessionfence"
	"login/internal/logic/pkg/sessionmanager"
	"login/internal/svc"
	login_proto_common "proto/common/base"
	kafkapb "proto/contracts/kafka"
	dspb "proto/data_service"
	login_proto "proto/login"
	smpb "proto/scene_manager"
	"shared/accountdirectory"
	"shared/cellroute"
	"shared/generated/pb/table"
	"shared/redisslot"
	"shared/tracing"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/zeromicro/go-zero/core/logx"
)

type EnterGameLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	logx.Logger
	// kicker 是 ReplaceLogin 踢旧会话用的发送能力;nil = 生产实现 l.svcCtx(见 replacedKicker)。只供单测替换。
	kicker replacedSessionKicker
	// binder 是通知 gate 绑定会话的发送能力;nil = 生产实现 l.svcCtx(见 sessionBinder)。只供单测替换。
	binder sessionBindSender
}

type enterGameSessionState struct {
	ownerRevision  uint64
	playerID       uint64
	sessionID      uint32
	gateID         string
	gateInstanceID string
	account        string
	requestID      string
	// ticketTargetZoneID 是本连接所持重定向票据的目标 zone(gate 验签后经 SessionDetails 透传);
	// 0 = 普通 AssignGate 票据。等于本 zone 时进场景不按 home_zone 弹回(CZ-8)。
	ticketTargetZoneID uint32
	// gate 连接会话栅栏(docs/design/client-request-ordering.md §6.2):fenceKey 是发起本次 EnterGame 的连接;
	// fenceGen 是入口处读到的 LeaveGame 计数,后台链绑定 / 进场前复查据此识别「期间已离开游戏」。
	fenceKey sessionfence.Key
	fenceGen uint64
	// minorPlayDeadlineMs 是这条连接在防沉迷会话账本里的截止时刻(未成年人当天能玩到的时刻,0 = 不限),随会话记录
	// 写进 player_locator:断线后的离线托管不越过它(docs/design/real-name-anti-addiction.md §5.4)。
	minorPlayDeadlineMs uint64
}

// enterGameChainBudget 是 EnterGame 后台链(预加载 → 写会话 → 绑 gate → 进场)的总预算。
// gate 连接会话栅栏里没绑定玩家、或已关闭的记录的寿命由它派生:记录必须比所有还可能读它的操作活得久(sessionfence.TTLFor)。
// 绑定了玩家的记录不用它:绑定只由 LeaveGame / Disconnect 解除,寿命由 sessionfence 自己管(包注释「寿命」)。
// gate 排空迁移的 kEnterGameSettle(cpp/nodes/gate/handler/rpc/drain_migration.h)不得短于本值,
// gate_drain_settle_crosslang_test.go 读头文件对拍;改长这里要同批改长那边。
const enterGameChainBudget = 5 * time.Minute

// EnterGameShutdownDrain 是 login 计划停机(滚动重启、缩容)时最多再等已受理的 EnterGame 后台链多久
// (docs/design/scene-node-planned-drain.md §9「Go 服务停机时限」)。main 的停机收尾(ServiceContext.Stop)本来就等这些链
// 实际返回,但 go-zero 缺省 5.5 秒就强杀进程:链被拦腰砍断时玩家既收不到进场也收不到失败提示,要等客户端 60 秒超时、
// 再重新登录。15 秒盖住一整次 scene_manager EnterScene 的超时(8 秒)加之前各步的正常耗时;比它还慢的链已经卡在下游,
// 砍断等同进程崩溃,由会话栅栏、owner_epoch 与玩家锁的 TTL 兜住数据。login 的宽限期 30 秒要盖住
// preStop 5 秒 + 强退时限(wrap-up 1 + 请求超时 4 + 本值 15 + 余量 1 = 21 秒)。
const EnterGameShutdownDrain = 15 * time.Second

var sessionFenceTTL = sessionfence.TTLFor(enterGameChainBudget)

func NewEnterGameLogic(ctx context.Context, svcCtx *svc.ServiceContext) *EnterGameLogic {
	return &EnterGameLogic{
		ctx:    ctx,
		svcCtx: svcCtx,
		Logger: logx.WithContext(ctx),
	}
}

func (l *EnterGameLogic) EnterGame(in *login_proto.EnterGameRequest) (*login_proto.EnterGameResponse, error) {
	resp := &login_proto.EnterGameResponse{ErrorMessage: &login_proto_common.TipInfoMessage{}}
	ctx := l.ctx

	// 1. Get Session
	sessionDetails, sessionFound := ctxkeys.GetSessionDetails(ctx)
	if !sessionFound || sessionDetails.SessionId <= 0 {
		logx.Error("SessionId not found or empty in context during login")
		resp.ErrorMessage = &login_proto_common.TipInfoMessage{Id: uint32(table.LoginError_kLoginSessionIdNotFound)}
		return resp, nil
	}
	sessionRef, hasIdentity := loginsession.RefOf(sessionDetails)
	if !hasIdentity {
		logMissingConnectionIdentity("EnterGame", sessionDetails)
		resp.ErrorMessage = &login_proto_common.TipInfoMessage{Id: uint32(table.LoginError_kLoginSessionIdNotFound)}
		return resp, nil
	}

	// 1b. 重定向票据的持票者绑定(cross-zone-scene-travel.md CZ-8 / §6 不变量 4)。
	//     跨 zone 传送的票据由 scene_manager 签给**某一个**玩家;这里是 player_id 已知、且尚未
	//     加锁 / 写任何会话状态的最早时刻,在此拒绝不留残留。0 = 普通 AssignGate 票据(签票时
	//     还没登录)/ dev 旁路,一律放行。
	if holder := sessionDetails.GetTicketPlayerId(); holder != 0 && holder != in.PlayerId {
		logx.Errorf("EnterGame rejected: redirect ticket holder mismatch ticket_player=%d request_player=%d session=%d",
			holder, in.PlayerId, sessionDetails.SessionId)
		resp.ErrorMessage = &login_proto_common.TipInfoMessage{Id: uint32(table.LoginError_kLoginEnterGameGuid)}
		return resp, nil
	}

	// 1c. Optional cellular ownership guard (docs/design/region-cell-routing-alignment.md).
	if err := checkCellRouteOwnership(l.svcCtx.CellRouter, config.AppConfig.CellRoute, in.PlayerId); err != nil {
		resp.ErrorMessage = &login_proto_common.TipInfoMessage{Id: uint32(table.LoginError_kLoginEnterGameGuid)}
		return resp, nil
	}

	// 2. Get account —— 只认本条 gate 连接的登录态(loginsession.RefOf),理由同 CreatePlayer 第 2 步:
	//    跳过 Login 的连接即使撞上旧 gate 进程的同号 session_id,也进不了别人的角色。
	account, err := loginsession.GetAccount(ctx, l.svcCtx.LoginRedis, sessionRef)
	if err != nil {
		logGetAccountFailure("EnterGame", sessionDetails, err)
		resp.ErrorMessage.Id = uint32(table.LoginError_kLoginSessionNotFound)
		return resp, nil
	}

	// 2b. gate 连接会话栅栏(docs/design/client-request-ordering.md §6.2):连接已断开就不再受理;
	//     这条连接已经绑定了别的角色(连发两次 EnterGame / 换角没先 LeaveGame)也拒绝,否则一个会话会绑两个角色。
	//     记下入口时的 LeaveGame 计数,后台链据此识别「受理之后已离开游戏」。在加玩家锁之前判,拒绝不留任何残留。
	fenceKey := sessionRef.Fence()
	outcome, fenceGen, fenceErr := sessionfence.CheckEnterGame(ctx, l.svcCtx.LoginRedis, fenceKey, in.PlayerId, sessionFenceTTL)
	if fenceErr != nil {
		logx.Errorf("EnterGame session fence check failed: playerId=%d session=%d err=%v", in.PlayerId, sessionDetails.SessionId, fenceErr)
		resp.ErrorMessage = &login_proto_common.TipInfoMessage{Id: uint32(table.LoginError_kLoginRedisError)}
		return resp, nil
	}
	switch outcome {
	case sessionfence.OutcomeClosed:
		// 回包也送不到(连接已断),复用既有码。
		resp.ErrorMessage.Id = uint32(table.LoginError_kLoginSessionNotFound)
		return resp, nil
	case sessionfence.OutcomeOtherPlayer:
		logx.Infof("EnterGame rejected: another role is already bound on this connection playerId=%d session=%d", in.PlayerId, sessionDetails.SessionId)
		resp.ErrorMessage = &login_proto_common.TipInfoMessage{Id: uint32(table.LoginError_kLoginInProgress)}
		return resp, nil
	}

	// 3. Lock to prevent concurrent login for the same player.
	//    Single attempt — NO retry/sleep loop. The RPC handler must never
	//    block. On contention we return kLoginInProgress immediately and the
	//    client retries; the heartbeat below keeps the lock alive across the
	//    full async chain so retries see the contended state.
	playerLocker := locker.NewRedisLocker(l.svcCtx.PlayerRedis)
	key := redisslot.PlayerLockerKey(in.PlayerId)
	lockTTL := time.Duration(config.AppConfig.Locker.PlayerLockTTL) * time.Second
	tryLocker, err := playerLocker.TryLock(ctx, key, lockTTL)
	if err != nil {
		logx.Errorf("EnterGame lock error for playerId=%d: %v", in.PlayerId, err)
		resp.ErrorMessage = &login_proto_common.TipInfoMessage{Id: uint32(table.LoginError_kLoginRedisError)}
		return resp, nil
	}
	if !tryLocker.IsLocked() {
		resp.ErrorMessage = &login_proto_common.TipInfoMessage{Id: uint32(table.LoginError_kLoginInProgress)}
		return resp, nil
	}

	flowState := buildEnterGameSessionState(in, sessionDetails, account)
	flowState.fenceKey = fenceKey
	flowState.fenceGen = fenceGen

	// Lock release is deferred until either the early-return paths below run
	// (validation failure / pool reject) or the background goroutine finishes
	// the async EnterGame chain. We track ownership via `lockHandedOff` so the
	// fallback defer here only fires when the goroutine never started.
	lockHandedOff := false
	defer func() {
		if lockHandedOff {
			return
		}
		releaseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		released, releaseErr := tryLocker.Release(releaseCtx)
		if releaseErr != nil {
			logx.Errorf("Failed to release lock for playerId=%d: %v", in.PlayerId, releaseErr)
		} else if !released {
			logx.Infof("Lock was not held by us (possibly expired) for playerId=%d", in.PlayerId)
		}
	}()

	// 未成年人当天的截止时刻要随会话记录写进 player_locator。账本读不了就不受理:不知道截止时刻的会话不能放进世界,
	// 否则带着月卡断线之后会被一直托管下去。
	playDeadlineMs, err := watchedPlayDeadlineMs(ctx, l.svcCtx, sessionRef)
	if err != nil {
		logx.Errorf("EnterGame anti-addiction ledger read failed: playerId=%d session=%d err=%v", in.PlayerId, sessionDetails.SessionId, err)
		resp.ErrorMessage = &login_proto_common.TipInfoMessage{Id: uint32(table.LoginError_kLoginRedisError)}
		return resp, nil
	}
	flowState.minorPlayDeadlineMs = playDeadlineMs

	// 入场身份只认 SQL 归属；陈旧 Redis 目录和反向键不能恢复已删除角色。
	if l.svcCtx.AccountDirectory == nil {
		resp.ErrorMessage.Id = uint32(table.LoginError_kLoginDataSerializeFailed)
		return resp, nil
	}
	ownership, err := l.lookupEnteringRole(ctx, in.PlayerId)
	// 目录里的外观只是存档的副本。副本说外观在删除名单里时,拒绝之前先向存档对一次账、重读归属(removed_appearance_recheck.go):
	// 下面的检查都落在重读到的这一份上。别人账号的角色不替它对账,直接走下面的归属检查。
	// 预算:不单设。只有副本落在删除名单里才走,一次投影(目录客户端每次调用封顶 2.5 秒)加一次归属强读,都在这次请求的
	// ctx 里,与上面的防沉迷账本读、归属读共用服务端请求超时;调小请求超时或在这之前再加步骤时,要把这两次调用算进总和
	// (loginlogic.go 的 roleListWithCurrentHomeZone 对角色列表那一步有同样的说明)。
	if err == nil && ownership.Account == account && removedCharacterAppearance(ownership.GetRole().GetAppearanceId()) {
		ownership, err = l.recheckRemovedAppearance(ctx, ownership)
	}
	if err != nil {
		resp.ErrorMessage.Id = uint32(table.LoginError_kLoginDataSerializeFailed)
		if errors.Is(err, accountdirectory.ErrMissing) {
			resp.ErrorMessage.Id = uint32(table.LoginError_kLoginEnterGameGuid)
		}
		return resp, nil
	}
	if ownership.Account != account {
		resp.ErrorMessage.Id = uint32(table.LoginError_kLoginEnterGameGuid)
		return resp, nil
	}
	// 冷静期 / 执行中的账号不能进游戏(docs/design/account-deletion.md §4.3):玩家先撤销注销。
	// 这一读与注销提交不在一个事务里,只是入口闸门;执行时在线的角色只会让删角放弃、执行者先踢线再重试。
	if ownership.AccountDeletionState != dspb.AccountDeletionState_ACCOUNT_DELETION_STATE_NONE {
		resp.ErrorMessage.Id = uint32(table.LoginError_kLoginAccountDeletionPending)
		return resp, nil
	}
	if removedCharacterAppearance(ownership.GetRole().GetAppearanceId()) {
		resp.ErrorMessage.Id = uint32(table.LoginError_kLoginEnterGameGuid)
		return resp, nil
	}
	// 角色挂着交易冻结(上架或过户中)。专门的码(2026-11-26):kLoginInProgress 只留给「这名角色的进场链还没结束」,
	// 客户端同一角色重发收到它会接着等进场结果;交易冻结一时半会儿解不了,等也白等,要直接告诉玩家。
	if ownership.TradeListingId != 0 {
		resp.ErrorMessage.Id = uint32(table.LoginError_kLoginRoleTradeFrozen)
		return resp, nil
	}
	flowState.ownerRevision = ownership.OwnerRevision

	// 5. Kick off the EnterGame chain asynchronously. The RPC returns immediately; the client
	//    gets the actual "in scene" notification when Gate consumes the BindSession event and
	//    Scene pushes enter-scene. 存档不在这里加载:scene 进场时直接从 TiDB 认领
	//    (docs/design/player-save-direct-commit.md §3)。
	//
	//    对客户端的契约:本 RPC 的应答**无错 = 已受理**,不等于已进场。之后链上任何一步
	//    没成(applyLoadedPlayerSession 失败,含 EnterScene 被 scene_manager
	//    拒绝),服务端经 gate 推一条 SendTipToClient,tip = kEnterSceneFailed
	//    (notifyEnterGameFailed)。客户端收到即可收口,自身等 NotifyEnterScene 的超时只作兜底。
	// flowState 在这里按值拷进闭包:入场前定好的字段必须在此之前赋完。
	enterCtx := flowState // value-copied state for the closure
	playerID := in.PlayerId

	// 后台链的 ctx 经 tracing.Detach 白名单剥离，仅保留 OTel trace/baggage 并显式附带 player_id 日志字段，
	// 彻底阻断 ctxkeys.SessionDetails 与请求 gRPC incoming metadata 逃逸到后台协程。
	// chainCancel both stops the timeout and cancels manually from the lost-lock heartbeat path.
	detachedCtx := logx.ContextWithFields(tracing.Detach(ctx), logx.Field("player_id", playerID))
	const chainBudget = enterGameChainBudget
	chainCtx, chainCancel := context.WithTimeout(detachedCtx, chainBudget)

	// chainStart is the t0 for the total latency histogram.
	// We start the clock here (not before TryLock) because the histograms
	// are measuring "what happens AFTER the lock is taken until we release
	// it", which is the exact window we need to attribute the err25 stalls
	// to a specific stage. See metrics.go for the bucket rationale.
	chainStart := time.Now()

	releaseLock := func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		released, releaseErr := tryLocker.Release(releaseCtx)
		if releaseErr != nil {
			logx.Errorf("Failed to release lock for playerId=%d: %v", playerID, releaseErr)
		} else if !released {
			logx.Infof("Lock was not held by us (possibly expired) for playerId=%d", playerID)
		}
	}

	// Heartbeat: renew lock every TTL/3 so a slow EnterGame chain never lets the lock expire mid-flight. If
	// we lose ownership (Redis flap, manual kill, etc.) we cancel chainCtx
	// to abort applyLoadedPlayerSession before it can issue a stale
	// EnterScene against an already-replaced session.
	stopHeartbeat := tryLocker.StartHeartbeat(
		lockTTL/3,
		lockTTL,
		func(err error) {
			logx.Errorf("EnterGame lost lock mid-chain [PlayerId=%d]: %v", playerID, err)
			chainCancel()
			// Mark this chain as "lock_lost" for the total histogram.
			observeTotal(chainStart, ResultLockLost)
		},
	)

	runEnterChain := func() {
		// 失败出口(契约见 notifyEnterGameFailed):本函数的 gRPC 应答早已同步回了"成功",
		// 链上之后的失败只能经 gate 推 tip 告诉客户端。failedStage 非空 = 客户端会因此等不到
		// NotifyEnterScene。这个 defer 注册在最前、因而**最后**执行 —— 排在停心跳与释放玩家锁
		// 之后:推送是一次同步 Kafka 写,Kafka 抖动时可能阻塞数秒,不能让它拉长持锁窗口
		// (持锁期间该账号的每次重连都是 kLoginInProgress)。
		// 反过来不成立:failedStage 只在下面的显式失败分支置位。本回调中途 panic 时 failedStage 仍为空,不通知,
		// 由客户端自己的 60s 进场超时兜底。
		failedStage := ""
		// bindSent 记住本链的 Bind 是否已写进 Kafka,决定失败 tip 带不带身份栅栏(见 notifyEnterGameFailed)。
		// 只在本回调所在的 goroutine 上读写。
		bindSent := false
		defer func() {
			if failedStage != "" {
				// 此时 chainCtx 已取消(chainCancel 先执行),用 detachedCtx 带 trace,推送本身不受链预算约束。
				notifyEnterGameFailed(detachedCtx, l.svcCtx, enterCtx, failedStage, bindSent)
			}
		}()
		defer chainCancel()
		defer releaseLock()
		// 会话落盘期间继续续租；退出时先停心跳，再释放锁。
		defer stopHeartbeat()

		// applySeconds wraps the whole apply phase (GetSession + persist
		// + BindGate + EnterScene). Sub-stages are recorded separately
		// inside applyLoadedPlayerSession.
		applyStart := time.Now()
		decision, applyErr := l.applyLoadedPlayerSession(chainCtx, enterCtx, &bindSent)
		applyResult := ResultSuccess
		if applyErr != nil {
			applyResult = ResultApplyFailed
		}
		applySeconds.ObserveFloat(time.Since(applyStart).Seconds(), applyResult)

		if applyErr != nil {
			logx.Errorf("EnterGame apply session failed [PlayerId=%d]: %v", playerID, applyErr)
			observeTotal(chainStart, ResultApplyFailed)
			// applyLoadedPlayerSession 的每一个 error 返回点(GetSession / 铸登录代次 / 会话落盘 /
			// BindSession / EnterScene 调用失败 / EnterScene 被拒)都发生在 scene_manager 放行之前,
			// 客户端都等不到 NotifyEnterScene;而它自行处置后返回 nil 的路径(跨区重定向已推给
			// gate、ReplaceLogin 踢旧会话失败只记日志)走不到这里,不会误报。
			failedStage = notifyStageApply
			return
		}
		logx.Infof("EnterGame complete (decision=%d) playerId=%d", decision, playerID)

		// 入场成功不删本连接的登录态：账号设备集按它判断这条连接是否还在（PruneStaleFromDeviceSet），
		// 由 LeaveGame / Disconnect 清理，过期遵循已有 TTL（过期后该连接不再计入设备软上限）。
		// 在线服务的原账号不读这条记录：它随 BindSessionEvent 交给 gate，由 gate 签名传递
		// （shared/roleidentity.SessionAccount）。
		observeTotal(chainStart, ResultSuccess)
	}

	ok := l.svcCtx.SubmitEnterChain(runEnterChain)

	if !ok {
		// Pool saturated — outer defer will release the lock since the
		// goroutine never ran. Surface back-pressure to the client.
		// 只记计数、不进 total_seconds 直方图:链没有启动,没有耗时可记(见 metrics.go 的 ResultPoolSaturated)。
		// 这是池掉单唯一进 Prometheus 的信号;svc.SubmitEnterChain 的进程内计数只进 [enter-chain-pool] 日志。
		totalCounter.Inc(ResultPoolSaturated)
		chainCancel()
		stopHeartbeat()
		// 链没启动,确定没受理:回「繁忙」,不回 kLoginInProgress(那个码让同一角色的重发接着等一条根本不存在的链,白等到超时)。
		resp.ErrorMessage.Id = uint32(table.LoginError_kLoginEnterGameBusy)
		return resp, nil
	}

	// Ownership of the lock has now transferred to the async chain;
	// suppress the outer defer.
	lockHandedOff = true

	// RPC returns success; client waits for Gate/Scene push to know they're in.
	resp.ErrorMessage = nil
	resp.PlayerId = in.PlayerId
	// 客户端按它判断本机待确认记录是不是角色换主人之前留下的(login.proto EnterGameResponse.owner_revision)。
	resp.OwnerRevision = ownership.OwnerRevision
	return resp, nil
}

// enterFailureTipPusher 是 notifyEnterGameFailed 唯一需要的能力:经 gate 给某个会话推一条 tip,分已绑定与未绑定两种会话。
// 生产实现是 *svc.ServiceContext(PushTipToSession / PushTipToUnboundSession)。只收这两个方法而不是整个 ServiceContext,
// 是因为其 KafkaClient 是具体类型、单测里起不出来;与 resolveEnterName 收 roleNameLookup 同做法。
//
// 本文件里发给 gate 的三种命令(tip、Bind、Kick)都收 ctx:只用来取 trace 写进 Kafka 消息头,不控制发送超时
// (见 svc.ServiceContext.SendBindSessionToGate 的注释)。
type enterFailureTipPusher interface {
	PushTipToSession(ctx context.Context, gateID string, gateInstanceID string, sessionID uint32, playerID uint64, tipID uint32) error
	PushTipToUnboundSession(ctx context.Context, gateID string, gateInstanceID string, sessionID uint32, playerID uint64, tipID uint32) error
}

// sessionBindSender 是通知 gate 绑定会话唯一需要的能力。生产实现是 *svc.ServiceContext(SendBindSessionToGate),
// 做法同 replacedSessionKicker:KafkaClient 是具体类型,单测里起不出来,收成接口才测得到 Bind 发出之后的链段。
type sessionBindSender interface {
	SendBindSessionToGate(ctx context.Context, gateID string, gateInstanceID string, event *kafkapb.BindSessionEvent) error
}

// replacedSessionKicker 是 ReplaceLogin 踢旧会话唯一需要的能力:经 gate 踢掉被替换的会话。
// 生产实现是 *svc.ServiceContext(KickSessionOnGate),做法同 enterFailureTipPusher:KafkaClient 是具体类型,
// 单测里起不出来,收成一个方法的接口才测得到「只在提交之后踢」(docs/design/scene-enter-chain-residuals.md §2.3)。
// playerID 与 loginGeneration 随 KickPlayerEvent payload 下发,供 gate 的 ClassifyKick 核对。
type replacedSessionKicker interface {
	KickSessionOnGate(ctx context.Context, gateID string, gateInstanceID string, sessionID uint32, playerID uint64, loginGeneration uint64) error
}

// replacedKicker 返回本次踢线用的 kicker:测试注入的优先,否则用生产的 l.svcCtx。
func (l *EnterGameLogic) replacedKicker() replacedSessionKicker {
	if l.kicker != nil {
		return l.kicker
	}
	return l.svcCtx
}

// sessionBinder 返回本次通知 gate 绑定用的发送能力:测试注入的优先,否则用生产的 l.svcCtx。
func (l *EnterGameLogic) sessionBinder() sessionBindSender {
	if l.binder != nil {
		return l.binder
	}
	return l.svcCtx
}

// notifyEnterGameFailed 是 EnterGame 异步链**唯一**的面向客户端的失败出口
// (只覆盖链上显式返回的失败;panic 路径不经过这里,见 EnterGame 里 runEnterChain 的 failedStage 注释)。
//
// 契约(cross-zone-scene-travel.md §12.5.2 / §12.5.4 CL-1):EnterGame 的 gRPC 应答无错 = 已受理;
// 之后进场没成,服务端经 gate 推 SendTipToClient,tip 固定为 scene_error 的 kEnterSceneFailed。
// 所有失败(预加载失败、apply 失败含 EnterScene 被拒)共用这一个码:客户端要做的事只有一件 ——
// 别再等 NotifyEnterScene 了;具体原因(scene_manager 的拒绝码等)只进服务端日志,不外发。
// 这个洞不是跨 zone 传送独有,普通登录同样如此;传送只是因为源实体此刻已销毁而后果更重。
//
// 这是 best-effort 的**通知**,不是状态变更:
//   - 不清登录会话、不踢线、不动玩家锁,既有处置一概不变。链失败后保留登录会话是刻意的(供客户端
//     在同一连接上重试);踢线会逼客户端回选服走全新登录,而带着旧 location 的全新登录多半又被
//     换手门以 18 拒绝,比留在原连接上更糟。客户端实情(2026-11-12 起,mmorpg-client GameClient.cs
//     EnterGameAndWaitScene 的 onReselect):有选角界面且连接还在时不拆连接、回到选角,在同一连接上
//     再进或换角;没有选角界面或连接已断时才拆连接回选服。robot 在同一连接上重发(见 §12.5.4 CL-1)。
//     本函数按"通知不改处置"不去动这份保留。
//   - 推送失败只记 ERROR + 计数,不向上传播、不重试:目标会话可能已经断开,重发没有意义;
//     客户端自己的 60s 超时仍是兜底。
//   - 已知的重复通知:EnterScene RPC 超时但 scene_manager 其实已放行时,客户端会先后收到
//     NotifyEnterScene 与这条 tip。客户端须按"已进场则忽略进场失败 tip"处理。
//
// state 里的 gate 寻址三元组在进入异步链之前就从 SessionDetails 按值抄好了(buildEnterGameSessionState),
// 所以预加载失败这种还没走到 apply 的分支同样拿得到。拿不到(gate_node_id 没填 = "0")就不推:硬造寻址只会被 buildGateCommandMessage 的
// fail-closed 守卫拒掉,这里提前分流只是为了让计数区分"无处可推"与"推了但失败"。
//
// bindSent = 本链的 Bind 已写进 Kafka。Bind 与 tip 同分区,tip 排在后面,gate 处理 tip 时会话已绑定本玩家,所以带真实 player_id,
// 身份栅栏照常生效。Bind 没发出(预加载失败、会话落盘失败等)时 gate 上的会话没有绑定本玩家,带真实 player_id 必被栅栏丢弃,
// 走未绑定的发送(player_id 留 0,理由见 login svc 的 buildPushTipToUnboundSessionCommand)。Bind 写 Kafka 报错时结果未知,
// 按没发出处理:player_id = 0 在两种情况下都能送达。
//
// stage 只用于日志与计数 label(notifyStageApply)。ctx 只用来取 trace,调用方传不会被取消的那份。
func notifyEnterGameFailed(ctx context.Context, pusher enterFailureTipPusher, state enterGameSessionState, stage string, bindSent bool) {
	if state.gateInstanceID == "" || state.gateID == "" || state.gateID == "0" {
		failureNotifyCounter.Inc(stage, notifyOutcomeSkippedNoGate)
		logx.Errorf("EnterGame failure tip not sent: session carries no gate address [PlayerId=%d session=%d stage=%s gate=%q]; client falls back to its own enter timeout",
			state.playerID, state.sessionID, stage, state.gateID)
		return
	}

	push := pusher.PushTipToUnboundSession
	if bindSent {
		push = pusher.PushTipToSession
	}
	tipID := uint32(table.SceneError_kEnterSceneFailed)
	if err := push(ctx, state.gateID, state.gateInstanceID, state.sessionID, state.playerID, tipID); err != nil {
		failureNotifyCounter.Inc(stage, notifyOutcomeFailed)
		logx.Errorf("EnterGame failure tip push failed [PlayerId=%d session=%d stage=%s gate=%s tip=%d]: %v; client falls back to its own enter timeout",
			state.playerID, state.sessionID, stage, state.gateID, tipID, err)
		return
	}
	failureNotifyCounter.Inc(stage, notifyOutcomeSent)
	logx.Infof("EnterGame failure tip sent [PlayerId=%d session=%d stage=%s gate=%s tip=%d]",
		state.playerID, state.sessionID, stage, state.gateID, tipID)
}

// checkCellRouteOwnership verifies deterministic 4096-slot cell ownership when CellRouter is enabled.
// When EnforceOwnership is false it logs foreign-cell arrivals without blocking (safe shadow rollout).
func checkCellRouteOwnership(router *cellroute.Router, cfg cellroute.Conf, playerID uint64) error {
	if router == nil {
		return nil
	}
	loc, err := router.Route(playerID)
	if err != nil {
		logx.Errorf("[cellroute] EnterGame route lookup failed player_id=%d err=%v", playerID, err)
		if cfg.EnforceOwnership {
			return err
		}
		return nil
	}
	if (cfg.SelfRegion != 0 || cfg.SelfCell != 0) && (loc.RegionID != cfg.SelfRegion || loc.CellID != cfg.SelfCell) {
		logx.Errorf("[cellroute] foreign cell EnterGame detected player_id=%d self=(%d,%d) owner=(%d,%d) logical_cell=%d enforce=%v",
			playerID, cfg.SelfRegion, cfg.SelfCell, loc.RegionID, loc.CellID, loc.LogicalCell, cfg.EnforceOwnership)
		if cfg.EnforceOwnership {
			return fmt.Errorf("player %d belongs to cell (%d,%d), not local cell (%d,%d)",
				playerID, loc.RegionID, loc.CellID, cfg.SelfRegion, cfg.SelfCell)
		}
	}
	return nil
}

func buildEnterGameSessionState(in *login_proto.EnterGameRequest, sessionDetails *login_proto_common.SessionDetails, account string) enterGameSessionState {
	return enterGameSessionState{
		playerID:       in.PlayerId,
		sessionID:      sessionDetails.SessionId,
		gateID:         strconv.FormatUint(uint64(sessionDetails.GetGateNodeId()), 10),
		gateInstanceID: sessionDetails.GetGateInstanceId(),
		account:        account,
		requestID:      in.GetRequestId(),

		ticketTargetZoneID: sessionDetails.GetTicketTargetZoneId(),
	}
}

// homeZoneOverrideAllowed 决定这次 EnterGame 能不能把 ZoneId 换成归属 zone。
//
// 只有「首次登录且 player_locator 里没有在场 scene」才允许。理由:重连(ShortReconnect)
// 与顶号(ReplaceLogin)都带着旧 zone 的 player:{id}:location,而 scene_manager 对「有定位且
// 要离开所在 zone」的请求要过换手门:源 scene 没为当前 owner_epoch 写出「已落盘」标记之前一律回
// 可重试的 18 ErrHandoffPending(历史上这里回的是 14 ErrUnsafeCrossNodeHandoff,该码已不再发出,
// 见 scene_manager constants/errors.go)。18 要等源 scene 落盘写标记才会放行,而登录请求自己
// 催不动这件事 —— 强行覆盖只会把本来能回到原 scene 的玩家变成撞 18 进不去。
// 重连 / 顶号的落点由 resolveEnterSceneRoute 交给 scene_manager 按 location 决定(GO-5)。
// 合服后的引导由角色列表的 zone 刷新负责,玩家下一次从目标 zone 登录即可。
func homeZoneOverrideAllowed(decision sessionmanager.EnterGameDecision, existing *sessionmanager.PlayerSession) bool {
	if decision != sessionmanager.FirstLogin {
		return false
	}
	return existing == nil || existing.SceneID == 0
}

// enterSceneRoute 是 EnterGame 发给 scene_manager 的落点意图,即 EnterSceneRequest 的
// ZoneId / SceneId。GateZoneId 不在这里:它恒为 login 自己的 zone,是「连接在哪」而不是「去哪」。
type enterSceneRoute struct {
	// zoneID 为 0 = 本次不指定去向,由 scene_manager 按它自己的 player:{id}:location 决定。
	zoneID  uint32
	sceneID uint64
}

// resolveEnterSceneRoute 决定 EnterScene 请求的去向。优先级自上而下,命中即止:
//
//  1. 持重定向票据且票据 target_zone_id == 本 zone(跨 zone 传送 / 重定向的第二条腿,CZ-8)
//     → ZoneId = 本 zone,SceneId 清零。**必须排在第 2 条之前**:第二条腿的登录发生在客户端
//     刚从源 gate 断开、30s 内连上目标 gate 的时候,源 gate 断线已把会话置成 DISCONNECTING,
//     decision 多半就是 ShortReconnect;若先按第 2 条发 ZoneId=0,就绕过了「票据指明来本 zone」
//     这层访客识别,落点改由 location 决定。
//  2. decision ∈ {ShortReconnect, ReplaceLogin} → ZoneId = 0(GO-5 的决定,§12.3 / §12.6):
//     访客(归属 A、正在访问 B)短暂断线后重登,**在重连窗口内回到原处(B),超出窗口或主动登出回家(A)**;
//     顶号则是新设备接管角色当前所在的位置。
//     「窗口」就是服务端现成的断线租约,不另造:gate 断线时 login 以显式的 LeaseTtlSeconds=30
//     把会话置成 DISCONNECTING(sessionmanager.SetSessionDisconnecting);租约内同账号重登被
//     DecideEnterGame / CanReconnect 判成 ShortReconnect,别的在线会话判成 ReplaceLogin。租约到期
//     (挂机月卡会顺延,见 player_locator leasemonitor.go)由 player_locator 调 LeaveScene 删掉
//     location,之后的重登是 FirstLogin → 走第 3 / 4 条;主动登出(LeaveGame → MarkOffline)同理。
//     去向由服务端决定、不靠客户端记住「上次在哪个区」:客户端崩溃重开、换设备都会把这份记忆弄丢,
//     而 location 是归属的唯一权威。scene_manager 在 ZoneId==0 时只跟随**落在具体节点上**的 location
//     (node_id 非空);「等待落点」(跨 zone 传送途中、node_id 为空)不牵引、按 gate zone 落点,
//     避免第二条腿持续失败时每次登录都被来回重定向。location 在别的 zone 时 scene_manager 回
//     「只送连接」的重定向(Redirect 非空、ErrorCode 0),本链走成功出口,不推 3023。
//     SceneId 清零:scene_manager 在 ZoneId==0 且 SceneId!=0 时,场景在它本 zone 的键里就直接定本 zone
//     (ownZoneOfScene,enterscenelogic.go「1. Determine the target zone」),绕过上面的 node_id 规则。会话里的 SceneID
//     今天恒为 0(player_locator leasemonitor.go resolveSceneManagerSceneID 的注释),但去向只能由
//     location 这一处权威决定,不给日后写进会话的陈旧 scene_id 留口子。
//  3. FirstLogin 且 RedirectOnEnter 命中(开关打开 + homeZoneOverrideAllowed + 归属 zone ≠ 本 zone)
//     → ZoneId = 归属 zone,SceneId 清零(合服后仍从源 zone 进来的玩家送去目标 zone)。
//  4. 其余 → ZoneId = 本 zone,SceneId = 0。能走到这里的只有 FirstLogin(DecideEnterGame 在
//     existing==nil 时才判 FirstLogin),没有会话可取 SceneID;同 zone 重连已由第 2 条接走。
//
// homeZones 为 nil 接口时第 3 条按「查不到」处理;*homezone.Resolver 的 nil 指针由其自身兜成
// ErrUnavailable,同样维持本 zone。
func resolveEnterSceneRoute(
	ctx context.Context,
	state enterGameSessionState,
	decision sessionmanager.EnterGameDecision,
	existing *sessionmanager.PlayerSession,
	ownZone uint32,
	redirectOnEnterEnabled bool,
	homeZones homezone.Lookup,
) enterSceneRoute {
	if homezone.TicketPinsZone(state.ticketTargetZoneID, ownZone) {
		// CZ-8:票据指明就是来本 zone 的(跨 zone 传送的第二条腿)。不查 home_zone、不弹回 ——
		// 否则打开 RedirectOnEnter 的目标 zone 会把访客再送回家,与客户端 RedirectFlow 的
		// 3 跳熔断互撞。existing.SceneID 若有也属于源 zone,清零让 scene_manager 在本 zone
		// 落点(它会读「等待落点」里记的目标地图;resolveScene 对跨 zone 的 scene 会直接拒)。
		logx.Infof("[travel] EnterGame player=%d arrived in zone=%d with redirect ticket; skipping home_zone redirect", state.playerID, ownZone)
		return enterSceneRoute{zoneID: ownZone, sceneID: 0}
	}

	if decision == sessionmanager.ShortReconnect || decision == sessionmanager.ReplaceLogin {
		logx.Infof("[travel] EnterGame player=%d decision=%s does not specify destination (ZoneId=0); scene_manager decides from location gate_zone=%d",
			state.playerID, decisionLabel(decision), ownZone)
		return enterSceneRoute{zoneID: 0, sceneID: 0}
	}

	if redirectOnEnterEnabled && homeZoneOverrideAllowed(decision, existing) {
		if home, redirected := homezone.ResolveEnterZone(ctx, homeZones, state.playerID, ownZone); redirected {
			// player_locator 里的 existing.SceneID 属于旧 zone,对目标 zone 没有意义,清零。
			// 现状(enterscenelogic.go「CROSS-ZONE CHECK」):scene_manager 的重定向判定**先于**
			// 场景解析,重定向分支既不读 SceneId 也不做任何预占,目标场景由第二条腿上目标 zone
			// 自己的 EnterScene 解析。早先是「先解析再重定向」,带着旧 zone 的 scene 会被
			// resolveScene 以「scene 属于 zone X、请求 zone Y」拒掉 —— 清零最初是为那个顺序加的,
			// 现在保留只是不把一个跨 zone 的 scene_id 递出去。
			return enterSceneRoute{zoneID: home, sceneID: 0}
		}
	}

	return enterSceneRoute{zoneID: ownZone, sceneID: 0}
}

// applyLoadedPlayerSession 是异步链的 apply 段。bindSent 在 Bind 写进 Kafka 之后置 true,调用方据此决定失败提示带不带身份栅栏
// (notifyEnterGameFailed);调用方必须传非 nil。
func (l *EnterGameLogic) applyLoadedPlayerSession(ctx context.Context, state enterGameSessionState, bindSent *bool) (sessionmanager.EnterGameDecision, error) {
	// 预加载可能晚于目录冻结／过户。异步链不能只沿用入口捕获的归属。
	if err := l.recheckAccountRoleEntry(ctx, state); err != nil {
		return sessionmanager.FirstLogin, err
	}
	// 读会话、定登录决策、铸登录代次并提交;记录在读与写之间被改过时在里面重做(commitEnterGameSession)。
	committed, err := l.commitEnterGameSession(ctx, state)
	if err != nil {
		return committed.decision, err
	}
	existing, decision := committed.existing, committed.decision
	loginGeneration, version := committed.loginGeneration, committed.version

	// gate 连接会话栅栏的绑定点(docs/design/client-request-ordering.md §6.2):会话已写入、还没通知 gate 绑定。
	// 与 Disconnect 的 sessionfence.Close 构成双边握手 —— 先关闭的,这里看到 closed;先绑定的,Close 读到玩家。
	// 两种顺序都收敛到「带租约的 DISCONNECTING」,玩家不会因为「受理之后、绑定之前断线」永久卡在 ONLINE。
	if err := l.bindSessionFence(ctx, state); err != nil {
		return decision, err
	}

	// Notify Gate: bind the session and carry the login decision so Gate can forward to Scene.
	// 代次随 Bind 一起到 gate:Bind 先于本次路由到达时,gate 按旧路由补发也要带本次的代次(§4)。
	enterGsType := sessionmanager.DecisionToEnterGsType(decision)
	bindTimer := observeStage(applyBindGateSeconds)
	bindErr := l.sessionBinder().SendBindSessionToGate(ctx,
		state.gateID, state.gateInstanceID,
		&kafkapb.BindSessionEvent{
			SessionId: state.sessionID, PlayerId: state.playerID, SessionVersion: version,
			EnterGsType: enterGsType, LoginGeneration: loginGeneration,
			AuthenticatedAccount: state.account, SessionIncarnation: state.fenceKey.Incarnation,
			OwnerRevision: state.ownerRevision,
		},
	)
	bindTimer()
	if bindErr != nil {
		logx.Errorf("Failed to send BindSessionToGate for player %d: %v", state.playerID, bindErr)
		return decision, bindErr
	}
	*bindSent = true

	// Route player to Scene node via SceneManager.
	// 去向(ZoneId / SceneId)的优先级见 resolveEnterSceneRoute;GateZoneId 保持 login 自己的 zone。
	// 两者不同时 scene_manager 的跨区重定向(enterscenelogic.go crossZoneRedirect)才会触发;
	// ZoneId=0(重连 / 顶号)时由 scene_manager 按 location 决定,location 在别的 zone 同样触发重定向。
	// 映射不可用 / 为 0 / 开关关闭 → 维持本 zone,不阻断进游戏。
	ownZone := config.AppConfig.Node.ZoneId
	route := resolveEnterSceneRoute(ctx, state, decision, existing, ownZone,
		config.AppConfig.HomeZone.RedirectOnEnterEnabled, l.svcCtx.HomeZone)
	smTimeout := time.Duration(config.AppConfig.SceneManagerRpc.Timeout) * time.Millisecond
	// 复查栅栏与账号目录之后进场;scene_manager 回可重试的瞬时拒绝时,在里面限时等待、重发同一个请求。
	enterResp, err := l.enterSceneAfterRechecks(ctx, state, buildEnterSceneRequest(state, route, ownZone, loginGeneration), smTimeout)
	if err != nil {
		return decision, err
	}
	if enterResp.ErrorCode != 0 {
		// 必须当失败返回:调用方(EnterGame 的异步链)只有在 applyErr != nil 时才会
		// 保留登录会话给客户端重试。以前这里只记
		// 一条 ERROR 就继续走 SetIdempotency + 清会话,于是 scene_manager 拒绝
		// (ErrNoAvailableNode / 可重试的 18 ErrHandoffPending / 20 ErrHomeZoneUnavailable …;
		// 历史上的 14 ErrUnsafeCrossNodeHandoff 已不再发出)之后客户端既等不到
		// RoutePlayer,重试又撞 kLoginSessionNotFound —— 玩家卡死且日志之外无迹可寻。
		//
		// 现在的契约(见 notifyEnterGameFailed):返回 error → 异步链在释放玩家锁之后经 gate
		// 给客户端推 kEnterSceneFailed,客户端不必再干等 NotifyEnterScene 的超时。具体拒绝码
		// 只进这条 error 的日志,不外发。登录会话照旧保留、**不踢线**:被拒的多数是可重试码,
		// 踢线会逼客户端回选服走全新登录,而带着旧 location 的全新登录多半又是 18。
		//
		// 2026-12-11 起,可重试的瞬时拒绝(15 / 17 / 18 / 19)先在 enterSceneAfterRechecks 里限时等待、重发;
		// 走到这里的是不可重试的拒绝,或者预算用完、没能等(同时在等的链已满、链被取消)的那一次。
		return decision, fmt.Errorf("scene_manager rejected EnterScene for player %d: code=%d msg=%s",
			state.playerID, enterResp.ErrorCode, enterResp.ErrorMessage)
	}

	// Cross-zone redirect: SceneManager already pushed RedirectToGateEvent to the gate.
	// Skip idempotency — the player hasn't entered a scene yet; they'll re-login in the new zone.
	// 重连 / 顶号发 ZoneId=0 时,location 在别的 zone 也走这里(「只送连接」的重定向,ErrorCode 0):
	// 返回 nil = 链的成功出口,不推 3023(见 notifyEnterGameFailed)。
	if enterResp.Redirect != nil {
		logx.Infof("Player %d cross-zone redirect to %s:%d",
			state.playerID, enterResp.Redirect.TargetGateIp, enterResp.Redirect.TargetGatePort)
		return decision, nil
	}

	if err := sessionmanager.SetIdempotency(ctx, l.svcCtx.PlayerRedis, state.playerID, state.requestID); err != nil {
		logx.Errorf("Failed to set idempotency for player %d: %v", state.playerID, err)
	}

	return decision, nil
}

// enterGameSessionCommitAttempts 是「读会话 → 定登录决策 → 铸代次 → 提交」这段读改写最多做几遍。
//
// 它只数 player_locator 明确回「记录在你读它之后变了」(sessionmanager.ErrSessionChanged)的重做:那次写入确定没有提交,
// 改动也已经落定,重读就能看到。本链持有玩家锁,别的登录链进不来;能在读与写之间改记录的只有旧连接的断线上报
// (ONLINE → DISCONNECTING,一条连接只发生一次)与断线租约到期后的清理,所以 3 遍足够,用完仍冲突就按链失败收尾。
// 两遍之间不等待:冲突说明对方的写已经完成,没有什么可等的。「清理还没做完」的重做要等,另算(sessionCleanupWaits)。
const enterGameSessionCommitAttempts = 3

// sessionCleanupWaits 是提交会话撞上「上一条会话的清理还没做完」(sessionmanager.ErrSessionCleanupPending)时,每次重做之前
// 等多久;用完仍被拒就按链失败收尾(客户端收 3023)。合计 5 秒。
//
// 那次写入确定没有提交,清理做完(player_locator 的清理 ack)之后同样的登录就能写进去,所以等它比把玩家打回去再登一次好
// (2026-12-10 事故 §6.2:整服重启后恰好在清理的 1 秒里登录的玩家收 3023,要登第二次)。这个窗口正常只有一两秒:
// 断线租约到期后的清理要给 Gate 发一条通知、调一次 SceneManager.LeaveScene(当天实测 1.1 秒);登出时持有节点还没释放的,
// 清理首拍延后 2 秒(docs/design/location-release-binding.md §3.4)。5 秒把这两种都盖住。
// 更长的是存盘卡住这类异常(最长到清理的等待上限 600 秒),等不起,照旧失败:那是有意的 fail-closed。
// 逐次加倍:一批玩家同时撞上时(gate 崩溃 30 秒后租约一起到期),每人至多多读写 5 遍,不拿固定短间隔去轮询 locator。
// 等待期间本链照常持有玩家锁(心跳续租),同账号的别的登录仍是 kLoginInProgress。
// 是变量不是常量:测试换成毫秒级的。
var sessionCleanupWaits = []time.Duration{
	200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond, 2 * time.Second,
}

// maxSessionCleanupWaiters 是本进程同时在等「上一条会话的清理」的入场链上限,超出的不等,照旧立刻失败。
//
// 等待的链占着入场链池的 worker(EnterChainPool,缺省 512,按整段 apply 100 毫秒定的)。一台 scene 存盘卡住时,
// 它上面几千名玩家的清理会一起长时间做不完,他们反复重登的每一次都要占 worker 5 秒而不是几十毫秒,
// 不设上限会把池占满,别的玩家进不来(kLoginEnterGameBusy)。64 是缺省池的八分之一:平时同时在等的只有个位数。
const maxSessionCleanupWaiters = 64

// sessionCleanupWaiters 是此刻正在等的入场链数。
var sessionCleanupWaiters atomic.Int32

// waitForSessionCleanup 等 wait 这么久。返回 true = 等完了,可以重做;
// 返回 false = 不重做:链被取消(心跳丢锁、链预算到期),或同时在等的链已满(maxSessionCleanupWaiters)。
func waitForSessionCleanup(ctx context.Context, wait time.Duration) bool {
	return waitWithinLimit(ctx, &sessionCleanupWaiters, maxSessionCleanupWaiters, wait)
}

// waitWithinLimit 让入场链等 wait 这么久;waiters 是这一种等待此刻在等的链数,已有 limit 条在等时不等。
// 返回 true = 等完了;返回 false = 没等:链被取消(心跳丢锁、链预算到期),或同时在等的链已满。
// 提交会话等清理(waitForSessionCleanup)与进场等 scene_manager(enterSceneAfterRechecks)共用,各自计数。
func waitWithinLimit(ctx context.Context, waiters *atomic.Int32, limit int32, wait time.Duration) bool {
	if waiters.Add(1) > limit {
		waiters.Add(-1)
		return false
	}
	defer waiters.Add(-1)
	select {
	case <-ctx.Done():
		return false
	case <-time.After(wait):
		return true
	}
}

// committedEnterSession 是会话提交点的产物,apply 段后面的步骤(绑栅栏、Bind、进场)都以它为准。
type committedEnterSession struct {
	existing        *sessionmanager.PlayerSession    // 提交所依据的旧会话记录;没有为 nil
	decision        sessionmanager.EnterGameDecision // 按 existing 定的登录决策
	loginGeneration uint64                           // 本链铸出、已随会话提交的登录代次
	version         uint32                           // 提交后的会话版本
}

// commitEnterGameSession 读会话记录、定登录决策、铸登录代次并提交会话。
//
// 会话记录在本链读它之后被改过(sessionmanager.ErrSessionChanged)时从读开始重做,至多 enterGameSessionCommitAttempts 遍。
// 这是 gate 排空迁移与跨 zone 重定向会遇到的交错:客户端先关旧连接、再在新连接上 EnterGame,旧 gate 的断线上报
// 落在本链的读与写之间,按 ONLINE 定的顶号写入因版本对不上被拒。不重做的话这条链失败、给新连接推 3023,
// 玩家在本该无感的迁移途中被打回登录界面;重做时读到 DISCONNECTING,改走短线重连接回原实体
// (docs/design/gate-drain-session-migration.md §5)。
// 短线重连同理(2026-12-11 起):Reconnect 时记录已经不是本链读到的那条断线会话,locator 同样回 ABORTED。典型是 30 秒断线租约
// 恰好在本链的读与写之间到期、清理把会话删了;重做时读不到记录,改按首次登录写,清理还没 ack 就接上下面的等待
// (docs/design/location-release-binding.md §19.5)。
// 上一条会话的清理还没做完(sessionmanager.ErrSessionCleanupPending)时等一等再从读开始重做,等多久、等几次见
// sessionCleanupWaits;这种重做不占上面那 enterGameSessionCommitAttempts 遍。
// 其余错误(结果未知的超时、代次不前进、重连链自己被 locator 在应答里回绝)不重做,原样返回。
//
// 出错时返回值里的 decision 是最近一遍定下的决策(一遍都没定时为 FirstLogin),只供调用方打标签。
func (l *EnterGameLogic) commitEnterGameSession(ctx context.Context, state enterGameSessionState) (committedEnterSession, error) {
	var committed committedEnterSession
	attempt, cleanupWaits := 1, 0
	for {
		// Stage observation: GetSession round-trip to player_locator.
		getSessionTimer := observeStage(applyGetSessionSeconds)
		existing, err := sessionmanager.GetSession(ctx, l.svcCtx.PlayerLocatorClient, state.playerID)
		getSessionTimer()
		if err != nil {
			return committed, err
		}
		committed.existing = existing
		committed.decision = sessionmanager.DecideEnterGame(existing, state.account)

		// 登录代次:持锁、读到会话记录之后,写会话与踢线之前铸一次(scene-enter-session-fence.md §3.2 / §3.3)。
		// 踢线排在 SetSession 提交之后(persistEnterGameSession,scene-enter-chain-residuals.md §2.2 ①)。
		// 失败即链失败:带 0 继续会让 scene 按"旧版无代次"处理,已有代次的实体会拒掉这次合法登录。
		// 重做的每一遍各铸一次,下限取这一遍读到的记录;上一遍铸了没提交的号直接作废。
		committed.loginGeneration, err = mintEnterLoginGeneration(ctx, l.svcCtx.PlayerRedis, state.playerID, existing, time.Now())
		if err != nil {
			return committed, err
		}

		// Stage observation: persistEnterGameSession (SetSession or Reconnect).
		// Label by decision so the reconnect (CAS) tail doesn't get hidden by the
		// first/replace (write) tail.
		persistTimer := observeStage(applyPersistSessionSeconds, decisionLabel(committed.decision))
		committed.version, err = l.persistEnterGameSession(ctx, committed.decision, existing, state, committed.loginGeneration)
		persistTimer()
		if err == nil {
			return committed, nil
		}
		if errors.Is(err, sessionmanager.ErrSessionCleanupPending) && cleanupWaits < len(sessionCleanupWaits) {
			wait := sessionCleanupWaits[cleanupWaits]
			cleanupWaits++
			logx.Infof("[enter-session] previous session cleanup is still pending, waiting before redoing the commit: player=%d session=%d wait=%v round=%d/%d",
				state.playerID, state.sessionID, wait, cleanupWaits, len(sessionCleanupWaits))
			if !waitForSessionCleanup(ctx, wait) {
				// 链被取消,或同时在等的链已满:不再重做,带着 locator 的拒绝收尾。
				return committed, err
			}
			continue
		}
		if !errors.Is(err, sessionmanager.ErrSessionChanged) || attempt >= enterGameSessionCommitAttempts {
			return committed, err
		}
		sessionCommitRedoTotal.Inc(decisionLabel(committed.decision))
		logx.Infof("[enter-session] session record changed between read and write, redoing the commit: player=%d session=%d decision=%s attempt=%d/%d err=%v",
			state.playerID, state.sessionID, decisionLabel(committed.decision), attempt, enterGameSessionCommitAttempts, err)
		attempt++
	}
}

// bindSessionFence 在会话写入之后、通知 gate 绑定之前,把本连接登记为「绑定了 state.playerID」
// (docs/design/client-request-ordering.md §6.2)。
// 绑定失败时由本函数补偿,并返回 error 让后台链按失败收尾(不发 BindSession、不进场):
//   - 连接已断开:Disconnect 先到时这条连接还没绑定玩家(它带的 player_id 为 0),没能挂断线租约 → 这里补挂;
//   - 期间离开了游戏 / 连接上已绑定别的角色:删掉本次写入的会话(MarkOffline 按 session_id + version CAS);
//   - 绑定本身报错(结果未知):同「连接已断开」补挂断线租约 —— 链不会再发 BindSession,gate 之后的断线通知
//     不带这个玩家,脚本若没执行 Close 也读不到它,不补挂就会永久停在 ONLINE。连接还活着时客户端重试 EnterGame,
//     走短线重连接回;租约到期之前不会误清。
//
// 补偿用 WithoutCancel 派生的独立 ctx:走到这里时链 ctx 可能已被心跳丢锁取消(chainCancel)或临近链预算截止,
// markPlayerSessionDisconnectingWithRetry 在 ctx 已取消时直接放弃,只留一条 CRITICAL 日志(与 CreatePlayer 补偿同约定)。
func (l *EnterGameLogic) bindSessionFence(ctx context.Context, state enterGameSessionState) error {
	outcome, err := sessionfence.BindPlayer(ctx, l.svcCtx.LoginRedis, state.fenceKey, state.playerID, state.fenceGen)
	if err != nil {
		l.compensateFenceBind(ctx, state, true)
		return fmt.Errorf("session fence bind for player %d: %w; disconnect lease placed by the enter chain", state.playerID, err)
	}
	switch outcome {
	case sessionfence.OutcomeOK:
		return nil
	case sessionfence.OutcomeClosed:
		l.compensateFenceBind(ctx, state, true)
		return fmt.Errorf("gate connection closed before binding player %d session %d; disconnect lease placed by the enter chain",
			state.playerID, state.sessionID)
	default:
		l.compensateFenceBind(ctx, state, false)
		return fmt.Errorf("session fence %s when binding player %d session %d; session record removed",
			outcome, state.playerID, state.sessionID)
	}
}

// fenceBindCompensationTimeout 覆盖 markPlayerSessionDisconnectingWithRetry 的 4 次尝试(退避合计 1.4s)加每次 RPC。
const fenceBindCompensationTimeout = 10 * time.Second

// compensateFenceBind 撤销绑定失败时已写入的会话:placeLease = true 挂断线租约,否则删会话。
// ReplaceLogin 的 SetSession 报错、复读却确认已提交时也用它补挂断线租约(placeLease = true,
// scene-enter-chain-residuals.md §2.2 ②)。两处都带本链的 gate 实例号:本链写下的会话记录就是这个实例号,
// player_locator 的实例号校验因此放行(§6.2)。挂租约时再带本链的会话代次,同理与本链写下的记录相同。
func (l *EnterGameLogic) compensateFenceBind(ctx context.Context, state enterGameSessionState, placeLease bool) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fenceBindCompensationTimeout)
	defer cancel()
	if placeLease {
		markPlayerSessionDisconnectingWithRetry(cctx, l.svcCtx, state.playerID, state.sessionID, state.gateInstanceID, state.fenceKey.Incarnation)
		return
	}
	deletePlayerSession(cctx, l.svcCtx, state.playerID, state.sessionID, state.gateInstanceID)
}

// persistEnterGameSession persists the session and returns the new session version.
//
// loginGeneration 是本链铸出的登录代次,随 SetSession / Reconnect 的整字节 CAS 一起提交;
// player_locator 在记录与请求都非 0 时要求严格递增,失锁的并发登录链只有一条能提交(§3.4)。
//
// ReplaceLogin 的踢线排在 SetSession 提交**之后**、bindSessionFence 之前(scene-enter-chain-residuals.md §2.2 ①):
// 先踢后提交时,提交失败(失锁、ctx 取消、版本冲突)的链也会把当前合法会话踢掉。不能再晚:等 EnterScene 成功
// 再踢的话,EnterScene 被可重试码拒绝时记录已指向本链,旧设备却还在 scene 上照常游戏。
// SetSession 报错分两种:locator 明确回「记录变了」(sessionmanager.ErrSessionChanged)时确定没提交,直接返回、
// 由 commitEnterGameSession 重读重判;其余报错结果未知,用独立短超时复读一次消歧(settleReplaceLoginAfterSetSessionError)。
// Reconnect 报错一律原样返回,不复读消歧:带 ErrSessionChanged 的确定没提交,由 commitEnterGameSession 重读重判;
// 结果未知的照旧按链失败(「未知但已提交」的既有缺口见 scene-enter-chain-residuals.md §2.8)。
func (l *EnterGameLogic) persistEnterGameSession(
	ctx context.Context,
	decision sessionmanager.EnterGameDecision,
	existing *sessionmanager.PlayerSession,
	state enterGameSessionState,
	loginGeneration uint64,
) (uint32, error) {
	ownZone := config.AppConfig.Node.ZoneId
	switch decision {
	case sessionmanager.FirstLogin, sessionmanager.ReplaceLogin:
		newSession := sessionmanager.NewOnlineSession(existing, sessionmanager.OnlineSessionInput{
			PlayerID:           state.playerID,
			SessionID:          state.sessionID,
			GateID:             state.gateID,
			GateInstanceID:     state.gateInstanceID,
			GateZoneID:         ownZone,
			Account:            state.account,
			RequestID:          state.requestID,
			Now:                time.Now(),
			LoginGeneration:    loginGeneration,
			SessionIncarnation: state.fenceKey.Incarnation,

			MinorPlayDeadlineMs: state.minorPlayDeadlineMs,
		})
		if err := sessionmanager.SetSession(ctx, l.svcCtx.PlayerLocatorClient, newSession); err != nil {
			// 记录在本链读它之后变了,或上一条会话的清理还没做完:locator 明确没有写入,不用复读消歧,也没有可踢的旧会话
			// (后一种只在记录已经不存在时才回,顶号读到的那条旧会话已被登出或租约清理删掉)。
			// 原样返回,由 commitEnterGameSession 重读重判(后一种先等一等)。
			if errors.Is(err, sessionmanager.ErrSessionChanged) || errors.Is(err, sessionmanager.ErrSessionCleanupPending) {
				return 0, err
			}
			if decision == sessionmanager.ReplaceLogin {
				l.settleReplaceLoginAfterSetSessionError(ctx, existing, state, loginGeneration, err)
			}
			// 复读确认已提交时链也按失败收尾:bindSessionFence 还没执行,不能接着发 Bind / 进场。
			return 0, err
		}
		if decision == sessionmanager.ReplaceLogin {
			l.kickReplacedSessionAfterCommit(ctx, existing, state, loginGeneration)
		}
		return newSession.SessionVersion, nil
	case sessionmanager.ShortReconnect:
		updated, err := sessionmanager.Reconnect(
			ctx,
			l.svcCtx.PlayerLocatorClient,
			state.playerID,
			state.sessionID,
			state.gateID,
			state.gateInstanceID,
			state.fenceKey.Incarnation,
			ownZone,
			state.account,
			state.requestID,
			loginGeneration,
			state.minorPlayDeadlineMs,
		)
		if err != nil {
			return 0, err
		}
		// 应答回带的是会话记录。旧版 locator 不认请求里的代次,会原样回出上一条会话的值;下游(Bind、
		// EnterScene)一律用本链铸出的值,这里只留痕。go-zero logx 没有 WARN 级别,按仓库惯例取 ERROR
		// 并带 WARN 前缀:升级顺序是 locator 先于 login,稳态下出现即说明混版或 locator 没写进去。
		if updated.LoginGeneration != loginGeneration {
			logx.Errorf("[login-generation] WARN reconnect reply generation mismatch: player=%d session=%d minted=%d reply=%d; downstream uses the minted value",
				state.playerID, state.sessionID, loginGeneration, updated.LoginGeneration)
		}
		return updated.SessionVersion, nil
	default:
		return 0, nil
	}
}

// mintEnterLoginGeneration 为本条 EnterGame 链铸登录代次:下限取锁内读到的会话记录代次
// (没有记录为 0),now 由调用方给出(生产 time.Now(),测试可注入)。
// 错误不在这里打日志:调用方作为链失败返回,由 runEnterChain 统一记 ERROR 并推 3023。
func mintEnterLoginGeneration(ctx context.Context, rdb redis.UniversalClient, playerID uint64,
	existing *sessionmanager.PlayerSession, now time.Time,
) (uint64, error) {
	var sessionFloor uint64
	if existing != nil {
		sessionFloor = existing.LoginGeneration
	}
	return sessionmanager.MintLoginGeneration(ctx, rdb, playerID, sessionFloor, now)
}

// buildEnterSceneRequest 组装发给 scene_manager 的 EnterSceneRequest。纯函数,便于单测直接断言字段。
//
// 去向(ZoneId / SceneId)见 resolveEnterSceneRoute;GateZoneId 恒为 login 自己的 zone。
// LoginGeneration 是本链铸出的代次,scene_manager 原样透传进 RoutePlayerEvent(不进 request_id 指纹),
// gate 据此给 PlayerEnterGameNode 盖章,scene 入场栅栏据此拒绝跨会话的陈旧入场。
// CorrelationId 留 0:login 不按请求对应答(见 proto 注释)。
func buildEnterSceneRequest(state enterGameSessionState, route enterSceneRoute, ownZone uint32, loginGeneration uint64) *smpb.EnterSceneRequest {
	return &smpb.EnterSceneRequest{
		PlayerId:        state.playerID,
		SceneId:         route.sceneID,
		SessionId:       state.sessionID,
		RequestId:       state.requestID,
		GateId:          state.gateID,
		GateInstanceId:  state.gateInstanceID,
		GateZoneId:      ownZone,
		ZoneId:          route.zoneID,
		LoginGeneration: loginGeneration,
		OwnerRevision:   state.ownerRevision,
	}
}

// setSessionProbeTimeout 是 SetSession 结果未知时复读会话记录的预算。复读只为消歧,不重试:
// 读不到就按未提交处理(不踢、不挂租约),宁可旧设备多在线一会儿,也不在没提交时踢掉合法会话。
const setSessionProbeTimeout = 2 * time.Second

// kickReplacedSessionAfterCommit 在本链的会话记录确认已提交之后踢掉被替换的旧会话,并按结局计数。
// 踢线写 Kafka 失败只记 ERROR 并计数,不让链失败:提交已经发生,旧设备会因 scene 栅栏改绑而变哑(§2.2 ①)。
// ctx 只用来取 trace(踢线命令的消息头),已取消也照常发送。
func (l *EnterGameLogic) kickReplacedSessionAfterCommit(ctx context.Context, existing *sessionmanager.PlayerSession, state enterGameSessionState, loginGeneration uint64) {
	kickTotal.Inc(kickReplacedSession(ctx, l.replacedKicker(), existing, state, loginGeneration))
}

// settleReplaceLoginAfterSetSessionError 处理 ReplaceLogin 的 SetSession 报错(应答丢失、链 ctx 取消、locator 拒绝)。
//
// 报错不等于没提交:用独立短超时 ctx 复读一次(setSessionCommittedDespiteError)。
//   - 复读确认本链已提交:照常踢旧会话,并补挂断线租约。此刻 bindSessionFence 还没执行,链又按失败收尾,
//     当前 Unity 客户端收到 3023 就拆连接,断线时栅栏没有绑定玩家,Disconnect 收不到本玩家;被踢的旧连接的
//     SetDisconnecting 又因会话号不符被忽略。不补挂,记录会停在 ONLINE、没有租约(§2.2 ②)。连接若还活着、
//     客户端同连接重试,走短线重连接回,与绑定失败补偿同一语义。
//   - 复读失败或对不上:按未提交处理,不踢、不挂租约。
//
// 调用方照旧返回 SetSession 的原错误。
func (l *EnterGameLogic) settleReplaceLoginAfterSetSessionError(
	ctx context.Context,
	existing *sessionmanager.PlayerSession,
	state enterGameSessionState,
	loginGeneration uint64,
	setErr error,
) {
	if !l.setSessionCommittedDespiteError(ctx, state, loginGeneration) {
		kickTotal.Inc(kickResultSkipUncommitted)
		logx.Infof("[login-kick] SetSession failed and probe did not confirm commit: player=%d session=%d generation=%d err=%v; not kicking replaced session",
			state.playerID, state.sessionID, loginGeneration, setErr)
		return
	}
	logx.Errorf("[login-kick] WARN SetSession outcome unknown, probe confirms commit: player=%d session=%d generation=%d err=%v; kicking replaced session and placing disconnect lease",
		state.playerID, state.sessionID, loginGeneration, setErr)
	l.kickReplacedSessionAfterCommit(ctx, existing, state, loginGeneration)
	// 等价于绑定失败的补偿:独立于链 ctx(WithoutCancel)、预算覆盖 markPlayerSessionDisconnectingWithRetry 的退避重试,
	// 带本链的 gate 实例号(e:与本链写下的记录同一个实例号)。
	l.compensateFenceBind(ctx, state, true)
}

// setSessionCommittedDespiteError 在 SetSession 报错后复读一次会话记录,判断本链其实是否已经提交。
//
// ctx 从链 ctx 派生但去掉取消(WithoutCancel)、另设 setSessionProbeTimeout 截止:报错的常见原因之一正是链 ctx
// 已被心跳丢锁取消(onLost),沿用它复读必然失败。做法同 compensateFenceBind。
func (l *EnterGameLogic) setSessionCommittedDespiteError(ctx context.Context, state enterGameSessionState, loginGeneration uint64) bool {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setSessionProbeTimeout)
	defer cancel()
	record, err := sessionmanager.GetSession(pctx, l.svcCtx.PlayerLocatorClient, state.playerID)
	if err != nil {
		logx.Errorf("[login-kick] SetSession outcome probe failed: player=%d session=%d generation=%d err=%v; treating as uncommitted",
			state.playerID, state.sessionID, loginGeneration, err)
		return false
	}
	return setSessionProbeConfirmsCommit(record, state.sessionID, loginGeneration)
}

// setSessionProbeConfirmsCommit:复读到的记录是本链写下的,当且仅当会话号与本链相同、代次等于本链铸出值且非 0。
// 非 0 代次与会话一一对应(fence G2),所以代次相等足以排除「同号的另一次登录」;代次为 0 无从区分,按未提交处理。
func setSessionProbeConfirmsCommit(record *sessionmanager.PlayerSession, sessionID uint32, loginGeneration uint64) bool {
	return record != nil && loginGeneration != 0 &&
		record.SessionID == sessionID && record.LoginGeneration == loginGeneration
}

// kickReplacedSession 决定要不要踢被替换的旧会话,要踢就发出去;返回 kickTotal 的 result 供调用方计数。
// 只能在本链的会话记录确认已提交之后调用。按顺序判(scene-enter-chain-residuals.md §2.2 ⑤):
//
//  1. 旧记录缺 gate 寻址(GateID 或 GateInstanceID 为空)→ skip_no_target:buildGateCommandMessage 守卫一本来就拒空实例号。
//  2. 本链实例号为空 → skip_no_target,无论会话号:这条链必在 Bind 的守卫一失败、3023 也推不出去,
//     不能先踢掉旧设备再失败。
//  3. 会话号相同、实例号相同 → skip_same_session:同一连接重登。本链的 Bind 在踢线之后才发,本连接的 gate 会话
//     仍绑着上一次的更小代次,ClassifyKick 会判 kKick,所以必须在这里拦住自踢。
//  4. 会话号相同、两边实例号都非空且不同(同一 node_id 上的老 gate 进程还没关停、新进程发出了同号)→ 踢旧实例上的
//     旧连接,结局 sent / send_failed。target_instance_id 限定旧实例,新实例按防僵尸过滤丢弃这条命令。
//     旧实例关闭旧连接时会向 scene 发同号同玩家的 ExitGame、向 login 发 Disconnect:scene 按 (gate 实例, session_id)
//     认会话(scene-enter-chain-residuals.md §14),出自旧实例连接的 ExitGame 不派发;player_locator 按实例号忽略那条
//     断线上报(§6.2)。两者都是这一行的前提,发布顺序见设计稿 §0。
//  5. 会话号不同 → 踢,结局 sent / send_failed。
//
// 被踢会话所属玩家取本链玩家:会话记录按玩家键存取,被替换的就是本玩家的会话。不用记录里的 PlayerID,
// 免得字段缺失(0)时退化成 gate 不核对玩家的旧踢线。代次取本链铸出、已提交的值,gate 据此不踢承载更新登录的会话。
func kickReplacedSession(ctx context.Context, kicker replacedSessionKicker, existing *sessionmanager.PlayerSession, state enterGameSessionState, loginGeneration uint64) string {
	if existing == nil || existing.GateID == "" || existing.GateInstanceID == "" {
		return kickResultSkipNoTarget
	}
	if state.gateInstanceID == "" {
		return kickResultSkipNoTarget
	}
	if existing.SessionID == state.sessionID && existing.GateInstanceID == state.gateInstanceID {
		return kickResultSkipSameSession
	}

	if err := kicker.KickSessionOnGate(ctx, existing.GateID, existing.GateInstanceID, existing.SessionID, state.playerID, loginGeneration); err != nil {
		logx.Errorf("[login-kick] kick after commit failed: player=%d old_session=%d old_gate=%s old_instance=%s generation=%d err=%v; old device stays connected until the scene fence rebinds",
			state.playerID, existing.SessionID, existing.GateID, existing.GateInstanceID, loginGeneration, err)
		return kickResultSendFailed
	}
	logx.Infof("[login-kick] kicked replaced session after commit: player=%d old_session=%d old_gate=%s old_instance=%s new_session=%d new_instance=%s generation=%d",
		state.playerID, existing.SessionID, existing.GateID, existing.GateInstanceID, state.sessionID, state.gateInstanceID, loginGeneration)
	return kickResultSent
}
