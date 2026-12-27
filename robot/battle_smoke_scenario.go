package main

// battle-smoke 场景:两个机器人对本地服务端做"回合制战斗 + 观战"端到端冒烟。
//
// 兑现 docs/design/turn-based-battle-server.md §9 预留的 "robot battle 动作":
//   机器人 A(参战):地域探测 → JoinQueue(PVE_SOLO) → NotifyBattleStart → [直连 battle 节点 + GetBattleState 补拉]
//                   → 等观战就绪屏障 → [直连上 SetAutoBattle] → 等 Scene 持久结算后的 NotifyBattleEnd;
//   机器人 B(观战):等 A 开战 → WatchBattle(battle_id=0,观战匹配随机对局;带 request_id,观战不要探测)
//                   → NotifyBattleAssigned(role=OBSERVER,断言对局 == A 的对局) → [直连 battle 节点]
//                   → 握手快照 NotifySpectateState(断言从直连到达) → 等 NotifySpectateEnd
//                   → 断言观战回合数 ≥ 1。
//
// 方括号是战斗直连(docs/design/turn-based-battle-server.md §18;收缩后见 turn-based §22 D73):
// 直连是战斗唯一通路 —— gate 拒绝战斗上行(D66),战斗帧只走直连(D68),所以拨号失败即 FAIL,
// 没有经 gate 的回落可跑。观众首帧由 battle 在握手成功时经直连推送(D69)。
//
// 地域探测同样直连 battle 公网端口(network_probe.go):端口不可达或回执被拒 = FAIL step=a-network-probe。
//
// 直连心跳(C++ 仓 docs/design/gate-client-heartbeat.md §14):battle 在握手应答里通告心跳参数,robot 当场在直连上
// 发第一条。A、B 的直连各自至少要收到一条心跳回包,否则 FAIL step=a-direct-heartbeat / b-direct-heartbeat。
// 本场景不演练判死(停发心跳 30s 后被断开):PVE solo 一回合就结束,对局活不到判死阈值,判死的端到端由客户端验收。
//
// 结果约定(供外层脚本消费):
//   全部断言通过 → 日志一行 `BATTLE_SMOKE_OK battle_id=… a_turns=… b_spectate_turns=…
//                  a_direct_turns=… b_direct_spectate_turns=…`(直连计数恒 ≥ 1),
//                  进程退出码 0;
//   任一步失败   → 日志一行 `BATTLE_SMOKE_FAIL step=… reason=…`,进程退出码 1。
//
// 组织方式照 currency_crash_window_scenario.go:纯客户端脚本,复用
// login_test_scenarios.go 的 prepareBehaviorClient(登录 → 进场 → 起 RecvLoop),
// 战斗/观战信号走 gameobject.Player 的 WaitXxx/SignalXxx 通道
// (由 robot/logic/handler 下的 battle_* handler 触发)。
// JoinQueue / WatchBattle 走 Call,只等本次请求自己的回包(按 MessageContent.id 认领):拒绝(信封或响应体)
// 立即 FAIL;受理后开战 / 观众分配仍等上面的推送信号。

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"

	"proto/battle"
	"proto/match"
	"robot/config"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/metrics"
	"robot/pkg"
)

// 账号必须带 robot_ 前缀才能走 login 侧的 DevPasswordAuth(密码模式开发认证)。
// 用 9001/9002 高位编号,避开压测常用的 robot_0001..NNNN 区段,防止会话互踢。
const (
	battleSmokeAccountA = "robot_9001" // 参战方
	battleSmokeAccountB = "robot_9002" // 观战方
)

// battle-smoke 各步超时。开战 30s 是给匹配 + battle 节点建局的预算;
// 战斗/观战终局 300s:一回合 = 出手次数 × 1.5 秒 + 回合结束 3 秒,人宠对两只怪打满 30 回合约 270 秒。
const (
	battleSmokeStartTimeout    = 30 * time.Second
	battleSmokeSpectateTimeout = 15 * time.Second
	battleSmokeEndTimeout      = 300 * time.Second
)

// battleSmokeBot 是一个已登录进场的机器人会话。
type battleSmokeBot struct {
	account string
	gate    string // assign-gate 分配到的 gate 地址(host:port);跨 zone 冒烟用它证明两人落在不同 zone
	gc      *pkg.GameClient
	player  *gameobject.Player
}

// spectateReady 是"允许 A 开自动战斗"的屏障:PVE solo 秒杀(玩家 auto + 怪物无
// 属性一回合即结束,实测 ~100ms),战斗会在 B 走完 WatchBattle→match→AddObserver
// 一圈之前就销毁,B 必然扑空(battle 房间已不存在,回 tip_id=5)。故 A 收到
// BattleStart 后先不开自动战斗,阻塞在这个屏障上,等主流程确认 B 观战首帧到位再放行。
// 屏障只拦 SetAutoBattle,不拦直连:屏障期间回合超时照样结算,那些 TurnResult 只走直连
// (D68,没有活直连即丢弃),所以 A 在屏障**之前**就建好直连。
// 这只是冒烟脚本的时序编排;真实玩家战斗多回合、有决策时间,观战窗口天然充裕。
var spectateReady = make(chan struct{})

// battleSmokeFighterResult 是参战方 goroutine 的产出。
type battleSmokeFighterResult struct {
	step     string // 失败时所在步骤(成功为空)
	err      error  // 失败原因(成功为 nil)
	battleId uint64
	outcome  int32
	turns    int
	// directTurns 是从战斗直连收到的 NotifyTurnResult 条数(直连是唯一通路,成功时恒 ≥ 1)
	directTurns int
}

// RunBattleSmoke 是 main.go `mode: battle-smoke` 的入口。
// 任一步失败直接以退出码 1 结束进程;全部通过则正常返回(退出码 0)。
func RunBattleSmoke(cfg *config.Config) {
	// prepareBehaviorClient 经 loginAndEnterScenario 读 loginTestCfg 决定认证方式
	// (password / satoken),这里先挂上配置。
	loginTestCfg = cfg

	// 子模式分流:lobby_spectate=true 走 LOBBY 档观战冒烟(battle_spectate_lobby_scenario.go);
	// cross_zone=true 走跨 zone 匹配冒烟(battle_smoke_cross_zone_scenario.go);
	// 否则下面的 PVE + L0 直连观战流程保持原样。
	if cfg.BattleSmoke.LobbySpectate {
		runBattleSpectateLobbySmoke(cfg)
		return
	}
	if cfg.BattleSmoke.CrossZone {
		runCrossZoneMatchSmoke(cfg)
		return
	}

	stats := robotStatsRef
	if stats == nil {
		stats = metrics.NewStats()
	}

	// bots 收集已登录的会话,fail 时统一优雅收尾(LeaveGame + 关连接,断线通知由 gate 在 TCP 关闭时合成),
	// 避免残留 ONLINE 会话把下一次冒烟顶成 ReplaceLogin(见 main.go 注释)。
	var bots []*battleSmokeBot
	cleanup := func() {
		for _, b := range bots {
			if b == nil || b.gc == nil {
				continue
			}
			_ = leaveGame(b.gc, stats)
			gameobject.PlayerList.Delete(b.gc.PlayerId)
			b.gc.Close()
		}
	}
	fail := func(step, format string, args ...any) {
		zap.L().Error(fmt.Sprintf("BATTLE_SMOKE_FAIL step=%s reason=%s", step, fmt.Sprintf(format, args...)))
		cleanup()
		_ = zap.L().Sync()
		os.Exit(1)
	}

	// ---- 步骤 1:A / B 并发登录进场 ----
	zap.L().Info("[battle-smoke] step 1: login both robots",
		zap.String("a", battleSmokeAccountA), zap.String("b", battleSmokeAccountB))

	botsArr := make([]*battleSmokeBot, 2)
	errsArr := make([]error, 2)
	var wg sync.WaitGroup
	for i, account := range []string{battleSmokeAccountA, battleSmokeAccountB} {
		wg.Add(1)
		go func(idx int, account string) {
			defer wg.Done()
			botsArr[idx], errsArr[idx] = battleSmokeLogin(cfg, account, stats)
		}(i, account)
	}
	wg.Wait()
	for i, err := range errsArr {
		if botsArr[i] != nil {
			bots = append(bots, botsArr[i])
		}
		if err != nil {
			fail("login", "account=%s err=%v", []string{battleSmokeAccountA, battleSmokeAccountB}[i], err)
		}
	}
	botA, botB := botsArr[0], botsArr[1]
	zap.L().Info("[battle-smoke] both robots in scene",
		zap.Uint64("a_player", botA.gc.PlayerId), zap.Uint64("b_player", botB.gc.PlayerId))

	// ---- 步骤 2:A 排队开战(goroutine 里跑完参战全程) ----
	aDone := make(chan battleSmokeFighterResult, 1)
	// aFailed 在 A 带着 error 结束时关闭(先交出结果再关;成功结束不关),让下面对 A 开战的等待提前醒来。
	aFailed := make(chan struct{})
	go func() {
		res := runBattleSmokeFighter(cfg, botA, stats)
		aDone <- res
		if res.err != nil {
			close(aFailed)
		}
	}()

	// ---- 步骤 3:B 等 A 的开战信号后进观战 ----
	// B 等在 A 的 battleStart 通道上(close 即广播,和 A 自己的等待互不抢占)。
	// 比 A 的 30s 预算略宽,保证先看到 A 侧的失败原因而不是 B 这边的超时;A 先失败(如 JoinQueue 被拒)时立即醒来。
	aBattleId, err := battleSmokeWaitStart(botA.player, battleSmokeStartTimeout+10*time.Second, aFailed)
	if err != nil {
		// A 侧大概率已经带着更具体的原因失败了;把它的结果捞出来优先呈现。
		select {
		case res := <-aDone:
			if res.err != nil {
				fail(res.step, "%v", res.err)
			}
		default:
		}
		fail("b-wait-battle-start", "timeout waiting A's battle start: %v", err)
	}
	zap.L().Info("[battle-smoke] step 3: B watch battle", zap.Uint64("a_battle_id", aBattleId))

	// battle_id=0 走"观战匹配"(服务端随机挑一场可观战对局)。
	// 当前全服只有 A 这一场,所以随后断言观战到的就是 A 的对局。
	// 观众分配的预算从发 WatchBattle 起算,回包与 NotifyBattleAssigned 推送共用(与迁移前同口径)。
	assignCtx, assignCancel := context.WithTimeout(context.Background(), battleSmokeSpectateTimeout)
	watchedBattleId, err := battleSmokeWatchBattle(botB, stats, battleSmokeSpectateTimeout)
	if err != nil {
		fail("b-watch-battle", "%v", err)
	}
	if watchedBattleId != aBattleId {
		fail("b-watch-battle-id", "WatchBattle picked battle_id=%d, expected A's battle_id=%d", watchedBattleId, aBattleId)
	}

	// B 的观战首帧只从直连来(D69):AddObserver 先为观众预签票据,经大厅推
	// NotifyBattleAssigned(role=OBSERVER);B 凭它直连,battle 在握手成功时经直连推一份
	// NotifySpectateState。所以顺序是"等观众分配 → 直连 → 等握手快照",不能先等快照。
	// 分配推送可能先于 WatchBattle 回包到达:它经 handler 写进 Player 的一次性广播,不会丢。
	bAssigned, err := botB.player.WaitBattleAssigned(assignCtx)
	assignCancel()
	if err != nil {
		fail("b-wait-battle-assigned", "no observer BattleAssigned within %s: %v", battleSmokeSpectateTimeout, err)
	}
	if bAssigned.GetRole() != battle.EBattleTicketRole_BATTLE_TICKET_ROLE_OBSERVER {
		fail("b-assigned-role", "B's BattleAssigned role=%s, expected %s",
			bAssigned.GetRole(), battle.EBattleTicketRole_BATTLE_TICKET_ROLE_OBSERVER)
	}
	if bAssigned.GetBattleId() != aBattleId {
		fail("b-assigned-battle-id", "observer ticket battle_id=%d, expected A's battle_id=%d",
			bAssigned.GetBattleId(), aBattleId)
	}

	bDirect, err := dialBattleDirect(botB.account, botB.gc.PlayerId, bAssigned, stats, dispatchBattleDirectDefault)
	if err != nil {
		fail("b-direct-connect", "%v", err)
	}
	defer bDirect.Close()

	specCtx, specCancel := context.WithTimeout(context.Background(), battleSmokeSpectateTimeout)
	specBattleId, err := botB.player.WaitSpectateState(specCtx)
	specCancel()
	if err != nil {
		fail("b-wait-spectate-state", "no SpectateState (handshake snapshot) within %s: %v", battleSmokeSpectateTimeout, err)
	}
	if specBattleId != aBattleId {
		fail("b-spectate-battle-id", "spectating battle_id=%d, expected A's battle_id=%d", specBattleId, aBattleId)
	}
	// 计数先于分发(dialBattleDirect 的 RecvLoop 回调),快照若来自直连,此刻计数必然已到。
	if bDirect.spectateStates.Load() < 1 {
		fail("b-direct-snapshot", "first SpectateState did not arrive on the direct connection (D69 snapshot on connect): %s",
			bDirect.summary())
	}
	zap.L().Info("[battle-smoke] B spectating A's battle",
		zap.Uint64("battle_id", specBattleId),
		zap.Uint32("observer_count", botB.player.GetSpectateObserverCount()))

	// B 观战首帧已到位,放行 A 开自动战斗推进对局(见 spectateReady 注释)。
	close(spectateReady)

	// ---- 步骤 4:B 等观战结束(战斗打完观众收 SPECTATE_END_BATTLE_FINISHED) ----
	bEndCtx, bEndCancel := context.WithTimeout(context.Background(), battleSmokeEndTimeout)
	specEndReason, err := botB.player.WaitSpectateEnd(bEndCtx)
	bEndCancel()
	if err != nil {
		fail("b-wait-spectate-end", "no SpectateEnd within %s: %v", battleSmokeEndTimeout, err)
	}
	if specEndReason != int32(battle.ESpectateEndReason_SPECTATE_END_BATTLE_FINISHED) {
		// 非正常收尾(节点停机/观众被清退)不视为冒烟失败主因,但要显式可见。
		zap.L().Warn("[battle-smoke] spectate ended with non-finish reason",
			zap.String("reason", battle.ESpectateEndReason(specEndReason).String()))
	}
	bSpectateTurns := botB.player.GetSpectateTurnCount()
	zap.L().Info("[battle-smoke] step 4: spectate finished",
		zap.String("reason", battle.ESpectateEndReason(specEndReason).String()),
		zap.Int("b_spectate_turns", bSpectateTurns))
	if bSpectateTurns < 1 {
		fail("b-spectate-turn-count", "spectator saw %d turn results, expected >= 1", bSpectateTurns)
	}
	// 观众的回合结果与观战结束只走直连(D68,不再经 gate 回落)
	bDirectSpectateTurns := int(bDirect.spectateTurns.Load())
	zap.L().Info("[battle-smoke] B direct-connect delivery", zap.String("counts", bDirect.summary()))
	if bDirectSpectateTurns < 1 || bDirect.spectateEnds.Load() < 1 {
		fail("b-direct-delivery", "observer direct connection saw %s, expected spectate_turns>=1 and spectate_ends>=1",
			bDirect.summary())
	}
	// 观众直连同样按通告发心跳、收回包(同 A 的 a-direct-heartbeat)。
	if bDirect.gc.HeartbeatReplies() < 1 {
		fail("b-direct-heartbeat", "observer direct connection got no ClientHeartbeatResponse (%s); battle did not advertise or answer heartbeats",
			bDirect.summary())
	}

	// ---- 步骤 5:收 A 的参战结果 ----
	var aRes battleSmokeFighterResult
	select {
	case aRes = <-aDone:
	case <-time.After(battleSmokeEndTimeout + 10*time.Second):
		fail("a-join", "fighter goroutine did not finish in time")
	}
	if aRes.err != nil {
		fail(aRes.step, "%v", aRes.err)
	}
	if aRes.turns < 1 {
		fail("a-turn-count", "fighter saw %d turn results, expected >= 1", aRes.turns)
	}
	if battle.EBattleOutcome(aRes.outcome) != battle.EBattleOutcome_BATTLE_OUTCOME_VOID &&
		battle.ESpectateEndReason(specEndReason) != battle.ESpectateEndReason_SPECTATE_END_BATTLE_FINISHED {
		fail("b-spectate-end-reason", "fighter finished with %s but spectator ended with %s",
			battle.EBattleOutcome(aRes.outcome).String(), battle.ESpectateEndReason(specEndReason).String())
	}

	// ---- 全部断言通过 ----
	zap.L().Info(fmt.Sprintf("BATTLE_SMOKE_OK battle_id=%d a_turns=%d b_spectate_turns=%d a_direct_turns=%d b_direct_spectate_turns=%d",
		aRes.battleId, aRes.turns, bSpectateTurns, aRes.directTurns, bDirectSpectateTurns),
		zap.String("a_outcome", battle.EBattleOutcome(aRes.outcome).String()),
		zap.String("b_end_reason", battle.ESpectateEndReason(specEndReason).String()))
	cleanup()
	// 正常返回,main 里该分支 return 后进程退出码为 0。
}

// battleSmokeLogin 为一个账号走完整的 AssignGate → 连接 → 登录 → 进场流程。
// 每个机器人各自取一次 gate token(token 有 TTL 且按连接下发,不能共享)。
func battleSmokeLogin(cfg *config.Config, account string, stats *metrics.Stats) (*battleSmokeBot, error) {
	host, portStr, tokenPayload, tokenSig, err := resolveGateAddrLocal(cfg)
	if err != nil {
		return nil, fmt.Errorf("resolve gate address: %w", err)
	}
	port, _ := strconv.Atoi(portStr)

	zap.L().Info("[battle-smoke] logging in",
		zap.String("account", account), zap.String("gate", host+":"+portStr))

	gc, player, err := prepareBehaviorClient(host, port, account, cfg.Password, stats, tokenPayload, tokenSig)
	if err != nil {
		return nil, fmt.Errorf("prepare client: %w", err)
	}
	return &battleSmokeBot{account: account, gate: host + ":" + portStr, gc: gc, player: player}, nil
}

// battleSmokeWaitStart 等 player 的开战推送,至多 timeout;fighterFailed 关闭(参战 goroutine 带着 error 结束)时
// 提前返回 ctx 取消的错误。主流程据此立即呈现参战侧的具体原因(如 JoinQueue 被拒),不必等满预算才报一条笼统的超时。
// 只有失败才关 fighterFailed:参战方成功结束只可能在开战之后,不该打断任何开战等待。
func battleSmokeWaitStart(player *gameobject.Player, timeout time.Duration, fighterFailed <-chan struct{}) (uint64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	go func() {
		select {
		case <-fighterFailed:
			cancel()
		case <-ctx.Done():
		}
	}()
	return player.WaitBattleStart(ctx)
}

// battleSmokeJoinQueue 经大厅连接发 JoinQueue,只等它自己的回包(smokeCaller,按请求号认领),受理时返回 nil。
// battle-smoke 参战方与跨 zone 冒烟的 runCrossZoneFighter(rank-smoke 也复用)共用。
//
// 迁移前回包按消息号落进 MatchServiceJoinQueueHandler,它只打日志、不写 Player 状态,所以这里直接解析回包,
// 不再交给 handler。开战仍等 NotifyBattleStart 推送(handler 写进 Player 的一次性广播,先于回包到达也不会丢);
// 这里只让拒绝立即失败,不必等满开战预算才看到一条笼统的 "no BattleStart"。拒绝口径与 team-smoke 的
// startSoloBattle、features-smoke 的 HandleFeatureBattleMessage 一致:信封拒绝,或响应体 error_code / error_message
// 非零(已在队列中也带 queue_ticket,仍算拒绝)。
//
// 每次现建一个 smokeCaller:它同一时刻只服务一次等待,不与场景里别的 caller(如 rank-smoke 的)共用等待槽。
// 必须在大厅连接的 RecvLoop 已经起来之后、且不在 RecvLoop goroutine 上调用(prepareBehaviorClient /
// rankSmokeLogin 起 RecvLoop,调用方是参战 goroutine)。
//
// request 里的 request_id 与 network_plan_id 由调用方填:探测放在开战预算之外(ensureNetworkProbe),失败步骤单独报。
func battleSmokeJoinQueue(bot *battleSmokeBot, stats *metrics.Stats, request *match.JoinQueueRequest, timeout time.Duration) (err error) {
	defer func() {
		if err != nil {
			// 调用方可能先报另一侧的失败并直接退出(rank-smoke 的 collect 先读 A 再读 B),本侧的拒绝原因就没人呈现;
			// 迁移前由 MatchServiceJoinQueueHandler 打的拒绝日志随回包不再经 handler 而消失,所以在这里先留一行。
			zap.L().Warn("[battle-smoke] JoinQueue failed",
				zap.String("account", bot.account),
				zap.String("mode", request.GetMode().String()),
				zap.Error(err))
		}
	}()

	resp := &match.JoinQueueResponse{}
	caller := newSmokeCaller(bot.gc, stats, bot.account, timeout, nil)
	envelopeTip, err := caller.call(game.MatchServiceJoinQueueMessageId, request, resp)
	if err != nil {
		return fmt.Errorf("JoinQueue: %w", err)
	}
	if envelopeTip != 0 {
		// 1003 不只表示「没到 match」:路由 lane / rpc_reply_bridge 在 match 的调用失败或超时后也回它,此时 match 可能已受理。
		return fmt.Errorf("JoinQueue envelope rejected tip=%d by gate / client_rpc_router (tip=%d: no reachable match instance, "+
			"or the match call failed / timed out with outcome unknown)", envelopeTip, smokeTipServiceUnavailable)
	}
	if resp.GetErrorCode() != 0 || resp.GetErrorMessage().GetId() != 0 {
		return fmt.Errorf("JoinQueue rejected error_code=%d tip=%d params=%v",
			resp.GetErrorCode(), resp.GetErrorMessage().GetId(), resp.GetErrorMessage().GetParameters())
	}
	zap.L().Info("[battle-smoke] JoinQueue accepted",
		zap.String("account", bot.account),
		zap.String("mode", request.GetMode().String()),
		zap.Bool("ticket_present", resp.GetQueueTicket() != ""))
	return nil
}

// battleSmokeWatchBattle 经大厅连接发 WatchBattle(battle_id=0,观战匹配),只等它自己的回包(按请求号认领),
// 受理时返回 match 选中的 battle_id。
//
// 迁移前回包按消息号落进 MatchServiceWatchBattleHandler,它只打日志、不写 Player 状态,所以这里直接解析回包。
// 拒绝(信封,或响应体 error_message,如对局已销毁时回的 kMatchBattleNotWatchable)立即返回 error,不必等满观众
// 分配的预算才看到一条笼统的超时;观众分配仍等 NotifyBattleAssigned 推送。调用约束同 battleSmokeJoinQueue。
//
// request_id 是这次观战意图的幂等键(match 要求规范小写 UUID,否则直接回 kMatchInternal)。本函数只发一次,所以现生成;
// 要加重试必须复用同一个值,且要注意意图关闭后同一个值只会重放原结论,换场得换新值。
func battleSmokeWatchBattle(bot *battleSmokeBot, stats *metrics.Stats, timeout time.Duration) (battleId uint64, err error) {
	defer func() {
		if err != nil {
			// 与 battleSmokeJoinQueue 对称:拒绝原因在帮助函数里先留一行,不依赖调用方怎样呈现。
			zap.L().Warn("[battle-smoke] WatchBattle failed",
				zap.String("account", bot.account),
				zap.Error(err))
		}
	}()

	request := &match.WatchBattleRequest{PlayerId: bot.gc.PlayerId, BattleId: 0, RequestId: chatSmokeRequestId()}
	resp := &match.WatchBattleResponse{}
	caller := newSmokeCaller(bot.gc, stats, bot.account, timeout, nil)
	envelopeTip, err := caller.call(game.MatchServiceWatchBattleMessageId, request, resp)
	if err != nil {
		return 0, fmt.Errorf("WatchBattle: %w", err)
	}
	if envelopeTip != 0 {
		// 1003 的含义同 battleSmokeJoinQueue:可能根本没到 match,也可能 match 的调用失败或超时、结果未知。
		return 0, fmt.Errorf("WatchBattle envelope rejected tip=%d by gate / client_rpc_router (tip=%d: no reachable match instance, "+
			"or the match call failed / timed out with outcome unknown)", envelopeTip, smokeTipServiceUnavailable)
	}
	if tip := resp.GetErrorMessage().GetId(); tip != 0 {
		return 0, fmt.Errorf("WatchBattle rejected tip=%d params=%v", tip, resp.GetErrorMessage().GetParameters())
	}
	zap.L().Info("[battle-smoke] WatchBattle accepted",
		zap.String("account", bot.account), zap.Uint64("battle_id", resp.GetBattleId()))
	return resp.GetBattleId(), nil
}

// runBattleSmokeFighter 是参战方(A)的完整流程:
// 地域探测 → JoinQueue(PVE_SOLO) → 等 NotifyBattleStart → 直连(含 GetBattleState 补拉)→ 等观战屏障
// → 直连上 SetAutoBattle → 等 NotifyBattleEnd。
func runBattleSmokeFighter(cfg *config.Config, bot *battleSmokeBot, stats *metrics.Stats) battleSmokeFighterResult {
	zap.L().Info("[battle-smoke] step 2: A join queue",
		zap.String("account", bot.account),
		zap.String("mode", match.MatchMode_MATCH_MODE_PVE_SOLO.String()))

	planId, err := ensureNetworkProbe(bot.gc, stats, bot.account)
	if err != nil {
		return battleSmokeFighterResult{step: "a-network-probe", err: err}
	}

	// 开战预算从发 JoinQueue 起算,回包与 NotifyBattleStart 推送共用(与迁移前同口径)。
	startCtx, startCancel := context.WithTimeout(context.Background(), battleSmokeStartTimeout)
	// PVE solo 即时开战(伪匹配);battle_config_id=1 用表里第一行的战斗配置。
	if err := battleSmokeJoinQueue(bot, stats, &match.JoinQueueRequest{
		PlayerId:       bot.gc.PlayerId,
		Mode:           match.MatchMode_MATCH_MODE_PVE_SOLO,
		BattleConfigId: 1,
		ZoneId:         cfg.ZoneID,
		RequestId:      chatSmokeRequestId(),
		NetworkPlanId:  planId,
	}, battleSmokeStartTimeout); err != nil {
		startCancel()
		return battleSmokeFighterResult{step: "a-join-queue", err: err}
	}

	battleId, err := bot.player.WaitBattleStart(startCtx)
	startCancel()
	if err != nil {
		return battleSmokeFighterResult{step: "a-wait-battle-start",
			err: fmt.Errorf("no BattleStart within %s: %w", battleSmokeStartTimeout, err)}
	}

	// 战斗直连(§18 / turn-based §22 D73):开战后立刻建,不等观战屏障 —— 屏障期间回合超时
	// 照样结算,那些 TurnResult 只走直连(D68),晚连就丢。直连是战斗唯一通路,大厅那条连接
	// 不承载任何战斗上行;建不起来本局就打不了,直接 FAIL。
	direct, err := openBattleDirectConn(bot, stats)
	if err != nil {
		return battleSmokeFighterResult{step: "a-direct-connect", err: err, battleId: battleId}
	}
	defer direct.Close()
	if direct.battleId != battleId {
		return battleSmokeFighterResult{step: "a-direct-battle-id",
			err:      fmt.Errorf("direct handshake battle_id=%d != started battle_id=%d", direct.battleId, battleId),
			battleId: battleId}
	}

	// 秒杀防竞态:等主流程确认 B 已观战到位再开 auto 推进战斗(见 spectateReady 注释)。
	// 兜底 30s:即便 B 观战失败,也让 A 把战斗打完,好让主流程拿到 A 侧真实结果/超时。
	select {
	case <-spectateReady:
	case <-time.After(30 * time.Second):
		zap.L().Warn("[battle-smoke] A timed out waiting for spectating readiness; starting automatic battle to continue")
	}

	zap.L().Info("[battle-smoke] A battle started, enabling auto battle",
		zap.Uint64("battle_id", battleId))

	// 开自动战斗(只能经直连),battle 节点每回合替 A 出招,冒烟无需手工提交动作。
	if err := direct.Send(game.BattleClientPlayerSetAutoBattleMessageId, &battle.SetAutoBattleRequest{
		BattleId: battleId,
		Enabled:  true,
	}); err != nil {
		return battleSmokeFighterResult{step: "a-set-auto-battle",
			err: fmt.Errorf("send SetAutoBattle: %w", err), battleId: battleId}
	}
	stats.MsgSent()

	endCtx, endCancel := context.WithTimeout(context.Background(), battleSmokeEndTimeout)
	outcome, err := bot.player.WaitBattleEnd(endCtx)
	endCancel()
	if err != nil {
		return battleSmokeFighterResult{step: "a-wait-battle-end",
			err: fmt.Errorf("no BattleEnd within %s: %w", battleSmokeEndTimeout, err), battleId: battleId}
	}
	// 作废不是一种胜负:match 为这一局写了 ABORT(battle 进程失效、截止作废等,docs/design/battle-instance-loss-early-abort.md),
	// 全员没有任何结算。冒烟要的是一局打完的战斗,作废必须判失败,不能当成「收到了终局」。
	if battle.EBattleOutcome(outcome) == battle.EBattleOutcome_BATTLE_OUTCOME_VOID {
		return battleSmokeFighterResult{step: "a-battle-voided",
			err:      fmt.Errorf("battle_id=%d was voided by match (BATTLE_OUTCOME_VOID): its battle node was lost or the battle was aborted, nothing was settled", battleId),
			battleId: battleId, outcome: outcome}
	}

	turns := bot.player.GetTurnCount()
	directTurns := int(direct.turnResults.Load())
	zap.L().Info("[battle-smoke] A direct-connect delivery", zap.String("counts", direct.summary()))
	if err := direct.verifyFighterDelivery(); err != nil {
		return battleSmokeFighterResult{step: "a-direct-delivery",
			err: err, battleId: battleId, outcome: outcome, turns: turns}
	}
	// 直连心跳(gate-client-heartbeat.md §14):battle 在握手应答里通告参数,robot 当场发第一条,battle 必须回。
	// 没有回包说明 battle 没通告(robot 一条都没发)或没处理心跳;后者会把心跳当未知消息断开直连,前面的投递断言多半已先失败。
	if direct.gc.HeartbeatReplies() < 1 {
		return battleSmokeFighterResult{step: "a-direct-heartbeat",
			err: fmt.Errorf("fighter direct connection got no ClientHeartbeatResponse (%s); battle did not advertise or answer heartbeats",
				direct.summary()),
			battleId: battleId, outcome: outcome, turns: turns}
	}
	if err := battleSmokeSoloRewardError(battleId, outcome, bot.player.BattleEndPush()); err != nil {
		return battleSmokeFighterResult{step: "a-battle-reward", err: err, battleId: battleId, outcome: outcome, turns: turns}
	}
	zap.L().Info("[battle-smoke] A battle finished",
		zap.Uint64("battle_id", battleId),
		zap.String("outcome", battle.EBattleOutcome(outcome).String()),
		zap.Int("a_turns", turns), zap.Int("a_direct_turns", directTurns))
	return battleSmokeFighterResult{battleId: battleId, outcome: outcome, turns: turns, directTurns: directTurns}
}

// battleSmokeSoloRewardError 核对单人 PvE 这一局的结算收益(BattleEndS2C 里与近期战斗结果同源的那几个字段)。
// 收益规则见 docs/planning/player-leveling-and-battle-economy-v1.md §2.4:赢了的经验取 battleprogressionreward 表
// (PVE_SOLO、胜)与怪物经验的较大者,满级照加,所以一定大于 0;银两受每周上限,封顶后可以是 0,但会带衰减标记。
// 输了或打平,经验和银两都是 0。结束推送没带收益字段、收益与胜负对不上,都说明 scene 的结算链路坏了。
func battleSmokeSoloRewardError(battleId uint64, outcome int32, push *battle.BattleEndS2C) error {
	if push == nil || push.GetBattleId() != battleId {
		return fmt.Errorf("battle_id=%d: the BattleEndS2C body was not recorded (got battle_id=%d)", battleId, push.GetBattleId())
	}
	exp, silver := push.GetExpGain(), push.GetSilverGain()
	if battle.EBattleOutcome(outcome) != battle.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN {
		if exp != 0 || silver != 0 {
			return fmt.Errorf("battle_id=%d ended %s but credited exp=%d silver=%d; a PvE loss or draw earns nothing",
				battleId, battle.EBattleOutcome(outcome), exp, silver)
		}
		return nil
	}
	if exp == 0 || push.GetTotalExpAfter() < exp {
		return fmt.Errorf("battle_id=%d was won but exp_gain=%d total_exp_after=%d; a PvE win always earns exp", battleId, exp, push.GetTotalExpAfter())
	}
	if push.GetLevelBefore() == 0 || push.GetLevelAfter() < push.GetLevelBefore() {
		return fmt.Errorf("battle_id=%d: level_before=%d level_after=%d (want level_before >= 1 and no level loss)",
			battleId, push.GetLevelBefore(), push.GetLevelAfter())
	}
	if silver == 0 && !push.GetBattleSilverDiminished() {
		return fmt.Errorf("battle_id=%d was won but silver_gain=0 without the weekly-cap flag battle_silver_diminished", battleId)
	}
	return nil
}
