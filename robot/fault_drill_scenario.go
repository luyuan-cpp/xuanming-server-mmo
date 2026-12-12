package main

// fault-drill 模式:三个故障演练脚本(tools/scripts/fault_drill_*.ps1)用的机器人腿。
// 脚本负责杀进程、重启、读服务端日志与判定;机器人只做客户端这一侧的动作,并把每个阶段写成阶段文件供脚本等待
// (先写 .tmp 再改名,脚本不会读到半个文件)。设计、时点怎么卡与否决的做法见 docs/design/smoke-only-defect-gates.md 第 7 节 C。
//
//	hold        登录进场后保持在线(心跳由 GameClient 自动发),直到停止文件出现或到时限。不发 LeaveGame:
//	            场景 1 要它的会话与位置一直留在服务端,场景 3 要它在网关被杀后成为孤儿会话。
//	enter-once  连接、登录(必要时建角),可选地等放行文件,然后只发一次 EnterGame,记下是进了场还是收到了提示码。
//	            只发一次是关键:演练要看的是「第一次进场」,loginAndEnter 以外的重试会把被拒的那一次盖过去。
//	battle      单人 PVE:排队到开战;按配置在第一局拿到直连后停手等脚本杀战斗服;战斗直连不通时像真实客户端一样每隔几秒
//	            向 match 补签(开打之后的局只有补签能让 match 起疑);这一局作废后重新排队,新的一局正常打完算通过。
//
// 阶段文件(都在 fault_drill.phase_dir 下,机器人写的带 .json 后缀,内容含 at_ms):
//
//	hold.ready            hold 腿已进场                 {player_id}
//	enter.armed           enter-once 腿已登录、待发      {player_id}
//	enter.result          enter-once 腿的结果           {player_id, entered, tips, sent_at_ms, elapsed_ms,
//	                                                    enter_scene_failed_tip, saw_enter_scene_failed}
//	battle.entered        battle 腿已进场、探测已做      {player_id}
//	battle.queued.<n>     第 n 轮排队第一次被受理        {}
//	battle.started.<n>    第 n 局开战                   {battle_id}
//	battle.direct         第一局直连已建、未开自动战斗    {battle_id}
//	battle.void.<n>       第 n 局没有正常结束            {battle_id, how}
//	battle.finished       有一局正常结束                {battle_id, round, voided}
//
// 脚本放的文件(无后缀):enter.go 放行 enter-once 发 EnterGame;battle.go 放行 battle 腿开始排队;hold.stop 让 hold 腿退出。
//
// 结果约定(供脚本消费):成功打一行 `FAULT_DRILL_OK leg=…` 并以 0 退出;失败打一行
// `FAULT_DRILL_FAIL leg=… step=… reason=…` 并以 1 退出。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"proto/battle"
	"proto/common/base"
	"proto/login"
	"proto/match"
	"robot/config"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/logic/handler"
	"robot/metrics"
	"robot/pkg"

	tiptable "shared/generated/pb/table"
)

const (
	// 脚本放的文件名。
	faultDrillEnterGoFile  = "enter.go"
	faultDrillBattleGoFile = "battle.go"
	faultDrillStopFile     = "hold.stop"
	// 等放行文件的轮询粒度:场景 3 要在服务端日志出现某一行之后尽快发出 EnterGame,这里是机器人这一侧的延迟上限。
	faultDrillGoPoll = 20 * time.Millisecond
	// 等停止文件的轮询粒度。
	faultDrillStopPoll = 200 * time.Millisecond
	// 发出 EnterGame 之后等进场结果的预算。login 替玩家等上一条会话清理完、等 scene_manager 放行(如再入屏障)合用一份 25 秒
	// (go/login 的 enter_scene_retry.go enterGameWaitBudget),再加最后一次 EnterScene 的超时 13.5 秒。正常进场是亚秒级。
	faultDrillEnterTimeout = 45 * time.Second
	// 一次排队之后等开战的一小段:到点没开战就再排一次(成局被释放回队、上一局还没放人,都靠再排一次收敛)。
	faultDrillStartSlice = 5 * time.Second
	// 等终局的一小段:到点没等到就看战斗直连还通不通,不通就补签。客户端在战斗连接断开后也是几秒重试一次。
	faultDrillEndSlice = 3 * time.Second
	// 问一次战斗直连通不通的预算。
	faultDrillDirectProbeTimeout = 2 * time.Second
	// 补签这么多次还没等到终局,就开始试着排队:作废的终局不一定推到客户端,排得进去同样说明这一局已经不拦人了。
	faultDrillRequeueAfterTickets = 2
	// 让 LeaveGame 发出去再关连接。
	faultDrillLeaveFlush = 300 * time.Millisecond

	faultDrillQueueAccepted = "accepted"

	// 一局的收场方式。
	faultDrillBattleFinished = "finished" // 正常终局
	faultDrillBattleVoid     = "void"     // 收到作废的终局推送
	faultDrillBattleReleased = "released" // 没收到终局推送,但已经能重新排队
)

// tip id 读导表器生成的枚举,不写字面量(AGENTS.md §7)。客户端看到的「进入场景失败」提示就是它。
var faultDrillTipEnterSceneFailed = uint32(tiptable.SceneError_kEnterSceneFailed)

// faultDrillError 带着失败发生在哪一步,入口据此打 FAULT_DRILL_FAIL 行。
type faultDrillError struct {
	step   string
	reason string
}

func (e *faultDrillError) Error() string {
	return fmt.Sprintf("step=%s reason=%s", e.step, e.reason)
}

func faultDrillFailf(step, format string, args ...any) error {
	return &faultDrillError{step: step, reason: fmt.Sprintf(format, args...)}
}

// faultDrillPhases 读写阶段文件目录。
type faultDrillPhases struct {
	dir string
}

// write 写一个阶段文件 <name>.json:先写 .tmp 再改名,脚本要么看不到,要么看到完整内容。
func (p faultDrillPhases) write(name string, fields map[string]any) error {
	fields["at_ms"] = time.Now().UnixMilli()
	data, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("encode phase file %s: %w", name, err)
	}
	tmp := filepath.Join(p.dir, name+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write phase file %s: %w", name, err)
	}
	if err := os.Rename(tmp, filepath.Join(p.dir, name+".json")); err != nil {
		return fmt.Errorf("publish phase file %s: %w", name, err)
	}
	return nil
}

// exists 看脚本放的文件在不在。
func (p faultDrillPhases) exists(name string) bool {
	_, err := os.Stat(filepath.Join(p.dir, name))
	return err == nil
}

// waitGo 等脚本放出放行文件,到 deadline 还没有就返回 false。
func (p faultDrillPhases) waitGo(name string, deadline time.Time) bool {
	for !p.exists(name) {
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(faultDrillGoPoll)
	}
	return true
}

// RunFaultDrill 是 main.go `mode: fault-drill` 的入口。失败以退出码 1 结束进程。
func RunFaultDrill(cfg *config.Config) {
	// loginAndEnterScenario 从这个包级变量读认证方式(password / satoken)
	loginTestCfg = cfg

	stats := robotStatsRef
	if stats == nil {
		stats = metrics.NewStats()
	}

	drill := cfg.FaultDrill
	detail, err := runFaultDrillLeg(cfg, stats, drill)
	if err != nil {
		zap.L().Error(fmt.Sprintf("FAULT_DRILL_FAIL leg=%s %v", drill.Leg, err))
		_ = zap.L().Sync()
		os.Exit(1)
	}
	zap.L().Info(fmt.Sprintf("FAULT_DRILL_OK leg=%s %s", drill.Leg, detail))
	_ = zap.L().Sync()
}

func runFaultDrillLeg(cfg *config.Config, stats *metrics.Stats, drill config.FaultDrillConfig) (string, error) {
	if err := drill.Validate(); err != nil {
		return "", faultDrillFailf("config", "%v", err)
	}
	if err := os.MkdirAll(drill.PhaseDir, 0o755); err != nil {
		return "", faultDrillFailf("config", "create phase dir: %v", err)
	}
	phases := faultDrillPhases{dir: drill.PhaseDir}
	deadline := time.Now().Add(time.Duration(drill.DeadlineSeconds) * time.Second)
	switch drill.Leg {
	case "hold":
		return faultDrillHold(cfg, stats, drill, phases, deadline)
	case "enter-once":
		return faultDrillEnterOnce(cfg, stats, drill, phases, deadline)
	default: // Validate 只放行三条腿
		return faultDrillBattle(cfg, stats, drill, phases, deadline)
	}
}

// ---- hold ----

func faultDrillHold(cfg *config.Config, stats *metrics.Stats, drill config.FaultDrillConfig,
	phases faultDrillPhases, deadline time.Time) (string, error) {
	bot, err := teamSmokeLogin(cfg, "hold", drill.Account, stats)
	if err != nil {
		return "", faultDrillFailf("login", "account=%s zone=%d err=%v", drill.Account, cfg.ZoneID, err)
	}
	if err := phases.write("hold.ready", map[string]any{"player_id": bot.gc.PlayerId}); err != nil {
		return "", faultDrillFailf("phase-file", "%v", err)
	}
	for time.Now().Before(deadline) && !phases.exists(faultDrillStopFile) {
		time.Sleep(faultDrillStopPoll)
	}
	// 不发 LeaveGame、不优雅关连接:演练要这条会话留在服务端(见文件头),进程退出时连接随之断开。
	return fmt.Sprintf("player_id=%d", bot.gc.PlayerId), nil
}

// ---- enter-once ----

// faultDrillEnterBot 记下进场期间收到的提示码。RecvLoop goroutine 写,主流程读。
type faultDrillEnterBot struct {
	stats *metrics.Stats
	// enterFailed 在收到「进入场景失败」提示时结束等待,不必等满预算。
	enterFailed context.CancelFunc

	mu   sync.Mutex
	tips []uint32
}

func (b *faultDrillEnterBot) onMessage(client *pkg.GameClient, msg *base.MessageContent) {
	b.stats.MsgRecv()
	if msg.GetMessageId() == game.SceneClientPlayerCommonSendTipToClientMessageId {
		var tip base.TipInfoMessage
		if err := proto.Unmarshal(msg.GetSerializedMessage(), &tip); err == nil && tip.GetId() != 0 {
			b.mu.Lock()
			b.tips = append(b.tips, tip.GetId())
			b.mu.Unlock()
			if tip.GetId() == faultDrillTipEnterSceneFailed {
				b.enterFailed()
			}
		}
	}
	handler.MessageBodyHandler(client, msg)
}

func (b *faultDrillEnterBot) seenTips() []uint32 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]uint32{}, b.tips...)
}

func faultDrillEnterOnce(cfg *config.Config, stats *metrics.Stats, drill config.FaultDrillConfig,
	phases faultDrillPhases, deadline time.Time) (string, error) {
	host, portStr, tokenPayload, tokenSig, err := resolveGateAddrLocal(cfg)
	if err != nil {
		return "", faultDrillFailf("resolve-gate", "%v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", faultDrillFailf("resolve-gate", "bad gate port %q: %v", portStr, err)
	}
	gc, err := connectAndVerify(host, port, drill.Account, tokenPayload, tokenSig)
	if err != nil {
		return "", faultDrillFailf("connect", "gate=%s:%s err=%v", host, portStr, err)
	}
	defer gc.Close()

	// 登录与建角同 loginAndEnter 的前两步;第三步 EnterGame 拆出来单发,好卡时点。
	var lr login.LoginResponse
	if err := sendAndRecv(gc, stats, game.ClientPlayerLoginLoginMessageId,
		&login.LoginRequest{Account: gc.Account, Password: cfg.Password}, &lr); err != nil {
		return "", faultDrillFailf("login", "account=%s err=%v", gc.Account, err)
	}
	if lr.ErrorMessage != nil {
		return "", faultDrillFailf("login", "account=%s tip=%d", gc.Account, lr.ErrorMessage.GetId())
	}
	if len(lr.Players) == 0 {
		var cr login.CreatePlayerResponse
		if err := sendAndRecv(gc, stats, game.ClientPlayerLoginCreatePlayerMessageId, &login.CreatePlayerRequest{}, &cr); err != nil {
			return "", faultDrillFailf("create-player", "account=%s err=%v", gc.Account, err)
		}
		if cr.ErrorMessage != nil {
			return "", faultDrillFailf("create-player", "account=%s tip=%d", gc.Account, cr.ErrorMessage.GetId())
		}
		lr.Players = cr.Players
	}
	if len(lr.Players) == 0 {
		return "", faultDrillFailf("create-player", "account=%s has no player after create", gc.Account)
	}
	playerId := lr.Players[0].GetPlayer().GetPlayerId()

	if err := phases.write("enter.armed", map[string]any{"player_id": playerId}); err != nil {
		return "", faultDrillFailf("phase-file", "%v", err)
	}
	if drill.WaitGoFile && !phases.waitGo(faultDrillEnterGoFile, deadline) {
		return "", faultDrillFailf("wait-go", "player_id=%d the go file never appeared within %ds", playerId, drill.DeadlineSeconds)
	}

	sentAt := time.Now()
	// 结果文件带上「进入场景失败」的提示码与有没有见到它:脚本据此判定,不在脚本里手写提示码数字。
	writeResult := func(entered bool, tips []uint32) error {
		return phases.write("enter.result", map[string]any{
			"player_id":              playerId,
			"sent_at_ms":             sentAt.UnixMilli(),
			"elapsed_ms":             time.Since(sentAt).Milliseconds(),
			"entered":                entered,
			"tips":                   tips,
			"enter_scene_failed_tip": faultDrillTipEnterSceneFailed,
			"saw_enter_scene_failed": slices.Contains(tips, faultDrillTipEnterSceneFailed),
		})
	}
	reject := func(step string, tips []uint32, format string, args ...any) (string, error) {
		if err := writeResult(false, tips); err != nil {
			zap.L().Warn("[fault-drill] enter result not written", zap.Error(err))
		}
		return "", faultDrillFailf(step, format, args...)
	}

	var er login.EnterGameResponse
	if err := sendAndRecv(gc, stats, game.ClientPlayerLoginEnterGameMessageId, &login.EnterGameRequest{PlayerId: playerId}, &er); err != nil {
		var envelope *envelopeError
		if errors.As(err, &envelope) {
			return reject("enter-game", []uint32{envelope.tipID}, "player_id=%d rejected by the envelope tip=%d", playerId, envelope.tipID)
		}
		return reject("enter-game", []uint32{}, "player_id=%d err=%v", playerId, err)
	}
	if er.ErrorMessage != nil {
		return reject("enter-game", []uint32{er.ErrorMessage.GetId()}, "player_id=%d EnterGame answered tip=%d", playerId, er.ErrorMessage.GetId())
	}
	gc.PlayerId = er.PlayerId

	waitCtx, cancel := context.WithTimeout(context.Background(), faultDrillEnterTimeout)
	defer cancel()
	bot := &faultDrillEnterBot{stats: stats, enterFailed: cancel}
	player := gameobject.NewPlayer(gc.PlayerId)
	gameobject.PlayerList.Set(gc.PlayerId, player)
	defer gameobject.PlayerList.Delete(gc.PlayerId)
	go gc.RecvLoop(bot.onMessage)

	if err := player.WaitSceneReady(waitCtx); err != nil {
		tips := bot.seenTips()
		return reject("enter-scene", tips, "player_id=%d never entered the scene within %s tips=%v err=%v",
			playerId, faultDrillEnterTimeout, tips, err)
	}
	tips := bot.seenTips()
	elapsed := time.Since(sentAt)
	if err := writeResult(true, tips); err != nil {
		return "", faultDrillFailf("phase-file", "%v", err)
	}

	// 演练看完了,正常下线,不给下一次演练留会话。
	_ = leaveGame(gc, stats)
	time.Sleep(faultDrillLeaveFlush)
	return fmt.Sprintf("player_id=%d elapsed_ms=%d tips=%v", playerId, elapsed.Milliseconds(), tips), nil
}

// ---- battle ----

func faultDrillBattle(cfg *config.Config, stats *metrics.Stats, drill config.FaultDrillConfig,
	phases faultDrillPhases, deadline time.Time) (string, error) {
	bot, err := teamSmokeLogin(cfg, "drill", drill.Account, stats)
	if err != nil {
		return "", faultDrillFailf("login", "account=%s zone=%d err=%v", drill.Account, cfg.ZoneID, err)
	}
	defer func() {
		_ = leaveGame(bot.gc, stats)
		time.Sleep(faultDrillLeaveFlush)
		gameobject.PlayerList.Delete(bot.gc.PlayerId)
		bot.gc.Close()
	}()

	// 地域探测要连战斗服的客户端面:趁战斗服还活着先做一次。结果按玩家缓存,之后排队时复用。
	if _, err := bot.networkProbe(); err != nil {
		return "", faultDrillFailf("network-probe", "%v", err)
	}
	battleConfigId := drill.BattleConfigId
	if battleConfigId == 0 {
		battleConfigId = 1
	}
	if err := phases.write("battle.entered", map[string]any{"player_id": bot.gc.PlayerId}); err != nil {
		return "", faultDrillFailf("phase-file", "%v", err)
	}
	// 「建房前」要先杀战斗服再排队:等脚本放行,不然排队到建房只要几十毫秒,脚本来不及。
	if drill.WaitGoFile && !phases.waitGo(faultDrillBattleGoFile, deadline) {
		return "", faultDrillFailf("wait-go", "player_id=%d the go file never appeared within %ds", bot.gc.PlayerId, drill.DeadlineSeconds)
	}

	seen := map[uint64]bool{}
	voided := 0
	since := bot.mark()
	for round := 1; ; round++ {
		queued := fmt.Sprintf("battle.queued.%d", round)
		battleId, err := faultDrillStartBattle(bot, cfg.ZoneID, battleConfigId, since, seen, deadline, func() {
			if err := phases.write(queued, map[string]any{}); err != nil {
				zap.L().Warn("[fault-drill] queued phase file not written", zap.Error(err))
			}
		})
		if err != nil {
			return "", faultDrillFailf("start-battle", "round=%d voided=%d err=%v", round, voided, err)
		}
		seen[battleId] = true
		if err := phases.write(fmt.Sprintf("battle.started.%d", round), map[string]any{"battle_id": battleId}); err != nil {
			return "", faultDrillFailf("phase-file", "%v", err)
		}

		how, nextSince, err := faultDrillPlayBattle(bot, cfg.ZoneID, battleConfigId, since, battleId,
			drill.HoldFirstBattle && round == 1, phases, deadline)
		if err != nil {
			return "", faultDrillFailf("play-battle", "round=%d battle_id=%d voided=%d err=%v", round, battleId, voided, err)
		}
		if how == faultDrillBattleFinished {
			if err := phases.write("battle.finished", map[string]any{"battle_id": battleId, "round": round, "voided": voided}); err != nil {
				return "", faultDrillFailf("phase-file", "%v", err)
			}
			return fmt.Sprintf("player_id=%d rounds=%d voided=%d battle_id=%d", bot.gc.PlayerId, round, voided, battleId), nil
		}
		voided++
		if err := phases.write(fmt.Sprintf("battle.void.%d", round), map[string]any{"battle_id": battleId, "how": how}); err != nil {
			return "", faultDrillFailf("phase-file", "%v", err)
		}
		since = nextSince
	}
}

// faultDrillJoinQueue 发一次单人 PVE 排队,返回 faultDrillQueueAccepted 或一句没排上的原因。
// 每次都用新的 request_id:被拒的请求服务端不留意图,已在队里时再发一次只会被拒,都不产生第二张票。
func faultDrillJoinQueue(bot *teamSmokeBot, zoneId, battleConfigId uint32) string {
	planId, err := bot.networkProbe()
	if err != nil {
		return "network probe failed: " + err.Error()
	}
	resp := &match.JoinQueueResponse{}
	if err := bot.matchCall(game.MatchServiceJoinQueueMessageId, &match.JoinQueueRequest{
		PlayerId:       bot.gc.PlayerId,
		Mode:           match.MatchMode_MATCH_MODE_PVE_SOLO,
		BattleConfigId: battleConfigId,
		ZoneId:         zoneId,
		RequestId:      chatSmokeRequestId(),
		NetworkPlanId:  planId,
	}, resp); err != nil {
		return "not answered: " + err.Error()
	}
	if resp.GetErrorCode() != 0 || resp.GetErrorMessage().GetId() != 0 {
		return fmt.Sprintf("rejected error_code=%d tip=%d", resp.GetErrorCode(), resp.GetErrorMessage().GetId())
	}
	return faultDrillQueueAccepted
}

// faultDrillStartBattle 排队直到一局新的战斗开战,返回它的 battle_id。排不上(上一局还没放人、战斗服不在)与排上了却迟迟
// 不开战(成局被释放回队)都只是再排一次,直到总时限。since 是扫描推送的起点,seen 是已经打过的局;
// 这一轮第一次被受理时调一次 onAccepted(「建房中」的演练据此动手)。
func faultDrillStartBattle(bot *teamSmokeBot, zoneId, battleConfigId uint32, since int, seen map[uint64]bool,
	deadline time.Time, onAccepted func()) (uint64, error) {
	last := ""
	accepted := false
	for time.Now().Before(deadline) {
		state := faultDrillJoinQueue(bot, zoneId, battleConfigId)
		if state == faultDrillQueueAccepted && !accepted {
			accepted = true
			onAccepted()
		}
		if state != last {
			zap.L().Info("[fault-drill] JoinQueue", zap.String("result", state))
			last = state
		}
		start, err := teamSmokeWaitPush(bot, since, game.BattleClientPlayerNotifyBattleStartMessageId, faultDrillStartSlice,
			func() *battle.BattleStartS2C { return &battle.BattleStartS2C{} },
			func(s *battle.BattleStartS2C) bool { return s.GetBattleId() != 0 && !seen[s.GetBattleId()] })
		if err == nil {
			return start.GetBattleId(), nil
		}
		if !errors.Is(err, errTeamSmokeTimeout) {
			return 0, err
		}
	}
	return 0, fmt.Errorf("no battle started before the deadline, last JoinQueue result: %s", last)
}

// faultDrillPlayBattle 打 battleId 这一局,返回它的收场方式与下一轮扫描推送的起点。
// hold 为真时拿到直连后不开自动战斗,写 battle.direct 供脚本动手。
func faultDrillPlayBattle(bot *teamSmokeBot, zoneId, battleConfigId uint32, since int, battleId uint64, hold bool,
	phases faultDrillPhases, deadline time.Time) (string, int, error) {
	direct, err := bot.connectBattle(since, battleId)
	if err != nil {
		// 开战后战斗服随即被杀时拨不通:不算失败,按直连不通走补签。
		zap.L().Warn("[fault-drill] no direct connection to the battle", zap.Uint64("battle_id", battleId), zap.Error(err))
		direct = nil
	} else {
		defer direct.Close()
		if hold {
			if err := phases.write("battle.direct", map[string]any{"battle_id": battleId}); err != nil {
				return "", 0, err
			}
		} else if err := direct.Send(game.BattleClientPlayerSetAutoBattleMessageId,
			&battle.SetAutoBattleRequest{BattleId: battleId, Enabled: true}); err != nil {
			zap.L().Warn("[fault-drill] SetAutoBattle not sent", zap.Uint64("battle_id", battleId), zap.Error(err))
		}
	}

	tickets := 0
	for time.Now().Before(deadline) {
		end, err := teamSmokeWaitPush(bot, since, game.BattleClientPlayerNotifyBattleEndMessageId, faultDrillEndSlice,
			func() *battle.BattleEndS2C { return &battle.BattleEndS2C{} },
			func(e *battle.BattleEndS2C) bool { return e.GetBattleId() == battleId })
		if err == nil {
			if end.GetOutcome() == battle.EBattleOutcome_BATTLE_OUTCOME_VOID {
				return faultDrillBattleVoid, bot.mark(), nil
			}
			return faultDrillBattleFinished, bot.mark(), nil
		}
		if !errors.Is(err, errTeamSmokeTimeout) {
			return "", 0, err
		}
		if direct != nil && faultDrillDirectAlive(direct, battleId) {
			continue
		}
		// 战斗直连不通:像客户端一样向 match 补签。回什么都不判,要的只是让 match 看到这次补签。
		tickets++
		faultDrillRequestTicket(bot, battleId)
		if tickets < faultDrillRequeueAfterTickets {
			continue
		}
		mark := bot.mark()
		if faultDrillJoinQueue(bot, zoneId, battleConfigId) == faultDrillQueueAccepted {
			return faultDrillBattleReleased, mark, nil
		}
	}
	return "", 0, fmt.Errorf("the battle neither ended nor released the player before the deadline (ticket requests sent: %d)", tickets)
}

// faultDrillDirectAlive 问一次战斗直连还通不通:GetBattleState 有正常回包才算通。
// 信封拒绝也算不通:vendored muduo 断线后会静默重拨,战斗服重启后重拨到的是新实例上一条没握手的连接。
func faultDrillDirectAlive(direct *battleDirectConn, battleId uint64) bool {
	answered := make(chan bool, 1)
	direct.Call(game.BattleClientPlayerGetBattleStateMessageId, &battle.GetBattleStateRequest{BattleId: battleId},
		faultDrillDirectProbeTimeout, func(_ *base.MessageContent, err error) { answered <- err == nil })
	return <-answered
}

// faultDrillRequestTicket 向 match 补签一次,结果只记日志。
func faultDrillRequestTicket(bot *teamSmokeBot, battleId uint64) {
	resp := &battle.RequestBattleTicketResponse{}
	envelopeTip, err := bot.call(game.MatchServiceRequestBattleTicketMessageId, &battle.RequestBattleTicketRequest{BattleId: battleId}, resp)
	zap.L().Info("[fault-drill] RequestBattleTicket",
		zap.Uint64("battle_id", battleId),
		zap.Uint32("envelope_tip", envelopeTip),
		zap.Uint32("tip", resp.GetErrorMessage().GetId()),
		zap.Error(err))
}
