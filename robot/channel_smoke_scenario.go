package main

// channel-smoke 场景:单机器人对「玩家主动切线」做端到端冒烟
// (docs/design/world-channel-switch.md §3 协议 / §4.4 选线预检 / §10 验证清单):
//
//	C1 登录进场,记下当前 scene_id / scene_config_id(登录时 scene_manager 自动分到的那条线,下称"原线");
//	C2 列线:SceneInfoC2S(43)→ NotifySceneInfo(31)必须带 channel_directory。目录由 scene_manager 领导者
//	   每 2s 发布一次,不带就隔 3s 重试、最多试到 15s。目录形状:scene_config_id == 当前地图;channels 非空;
//	   channel_no 严格递增且 ≥ 1;恰有一条的 scene_id == 当前 scene_id;switch_enabled == true;
//	C3 选目标线:第一条 scene_id != 当前、state 为 SMOOTH / BUSY 的线。该地图只有 1 条线 → CHANNEL_SMOKE_SKIP;
//	C4 切线:EnterScene(63){scene_config_id = 当前地图, scene_id = 目标线},同步应答必须无错(= 已受理);
//	   到达 = 随后收到 NotifyEnterScene(79)且 scene_id == 目标线;
//	C4-hold 受理之后、到达之前立刻发一条只读的 GetCurrencyList(54),必须拿到正常回包、不能是 1003:目标线在别的
//	   scene 节点时这条请求正落在交接窗口里,gate 的场景 lane 把它留住、落地后重投
//	   (docs/design/client-scene-request-handoff-hold.md);被限流(1008)时 SKIP;
//	C5 再列线:恰有一条的 scene_id == 目标线,且两次目录里都出现的线 channel_no 不变(线号在线的生命周期内不变);
//	C6 冷却(目录 switch_cooldown_seconds > 0 才做):立刻切回原线 → 同步应答无错(已受理),5s 内收到
//	   SendTipToClient(23)且 id == kSceneChannelSwitchCooldown,期间没有 scene_id == 原线的 NotifyEnterScene;
//	   等冷却过期(从 C4 到达起算 switch_cooldown_seconds + 1s)再切回原线 → 成功;
//	C7 负例:请求切到当前所在的线 → 同步应答 tip == kEnterSceneYouInCurrentScene。
//
// 结果约定(供外层脚本消费):
//
//	全过 → 日志一行 `CHANNEL_SMOKE_OK player_id=… zone=… scene_config_id=… …`,退出码 0;
//	该地图只有 1 条线 → `CHANNEL_SMOKE_SKIP reason=single_channel …`,退出码 0。前置条件不满足不算失败,
//	  先例是帮会经济段:今日次数用完时走 degraded 分支并以 0 退出(guild_economy_smoke.go);
//	任一步失败 → `CHANNEL_SMOKE_FAIL step=… reason=…`,退出码 1。
//	每步通过另打一行 `[channel-smoke] PASS step=…`;某一步内被跳过的子断言打 `[channel-smoke] SKIP step=…`。
//
// 与其它冒烟不一样、不照做就会假绿或误报的三件事:
//   - 43 的应答类型是 Empty(scene 不回包),数据走 31 推送。31 由通用 handler 记到 gameobject.Player
//     (SetSceneInfoPush,带自增序号),本场景按序号等"这次请求带回来的那一份"。63 有同步应答,经 call 发出、
//     只按请求号认领(docs/design/client-rpc-callback.md §6),不进留底;79、23、34 以及 gate 对 43 的信封拒绝
//     (43 以 id = 0 发出,拒绝同样 id = 0)按到达顺序留底,每步在发请求**之前**记下标 mark、之后从 mark 起扫描 ——
//     上一步的推送不会被这一步误认;
//   - 切线受理后的失败有细分码:满 / 不可用 / 冷却各有自己的 tip,scene_manager 的其它拒绝才是 kEnterSceneFailed
//     (设计文档 §3.3)。所以 C6 断言的就是冷却码;C4 被拒且码是冷却时,是上一轮最后一次切线留下的冷却还没过
//     (同账号连着跑两轮必然遇到),等它过期后重试一次,重试仍被拒才判失败;
//   - 限流:43 / 63 都不在 MessageLimiter 表里,吃 gate 默认档(任意连续两个整秒内最多 3 次,超了回
//     kRateLimitExceeded 并累计非法包计数)。同一机器人相邻请求至少隔 channelSmokeRequestSpacing,
//     两次 43 之间至少隔 channelSmokeListSpacing。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"proto/common/base"
	"proto/scene"
	"robot/config"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/logic/handler"
	"robot/metrics"
	"robot/pkg"

	tiptable "shared/generated/pb/table"
)

// 账号前缀必须是 robot_ 才会命中 login 侧 DevPasswordAuth。
// 98xx 与 battle-smoke(9001-9004)、chat-smoke(9005/9006)、属性(9101)、宠物(9102)、guild-smoke(92xx)、
// team-smoke(93xx)、trade-smoke(94xx)、资产通道预留(95xx)、travel-smoke(9601)、friend-smoke(97xx)错开,
// 避免并行冒烟互相顶号。账号必须**不在任何队伍里**:队员切线后会被同节点的队长拉回去(设计文档 §6)。
const channelSmokeAccount = "robot_9801"

const (
	// 单次请求等同步应答 / 等 NotifySceneInfo 的预算。列线与同步应答都是本地毫秒级;10s 覆盖 gate→scene 首次路由建立。
	channelSmokeRpcTimeout = 10 * time.Second
	// 首登等进场的预算,与 prepareBehaviorClient / team-smoke 同值。
	channelSmokeSceneReadyTimeout = 15 * time.Second
	// 同一机器人相邻两个请求的最小间隔。1.1s 间隔下任一请求与前两次的秒差都 ≥ 2,gate 默认限流档
	// (3 次 / 窗口,推导见 chat_smoke_scenario.go 的 chatSmokeRequestSpacing)的缓冲区至多 2 条。
	channelSmokeRequestSpacing = 1100 * time.Millisecond
	// 两次 SceneInfoC2S 之间的最小间隔,与客户端单一发送出口的 2.5s 同值(设计文档 §7)。
	channelSmokeListSpacing = 2500 * time.Millisecond
	// 目录缺失时的重试节奏与总预算:scene_manager 每 2s 发布一次,3s 后重试必然跨过一个发布周期;
	// 15s 覆盖领导者切换后的第一轮发布。
	channelSmokeDirectoryRetryInterval = 3 * time.Second
	channelSmokeDirectoryRetryBudget   = 15 * time.Second
	// C6:冷却期内切回被受理之后,等失败 tip 的窗口。拒绝发生在 scene_manager 的预检(不走交接),本地毫秒级。
	channelSmokeRejectTimeout = 5 * time.Second
	// C6:等冷却过期时在 switch_cooldown_seconds 之上多等的余量(覆盖往返延迟与过期判定的时钟误差)。
	channelSmokeCooldownMargin = time.Second
	// C6:做"冷却期内被拒"断言所需的最小剩余冷却。剩得更少时请求可能在冷却过期后才到 scene_manager、
	// 被正常放行,断言会误报;此时跳过这条子断言(打 SKIP),只验"过期后能切回"。
	channelSmokeCooldownMinRemaining = 2 * time.Second
	// 留底扫描(推送 / 43 的信封拒绝)的轮询粒度。
	channelSmokePollInterval = 50 * time.Millisecond
)

// tip id 一律读导表器生成的枚举,不写字面量(AGENTS.md §7 不变量 5)。
var (
	tipChannelEnterSceneFailed  = uint32(tiptable.SceneError_kEnterSceneFailed)
	tipChannelYouInCurrentScene = uint32(tiptable.SceneError_kEnterSceneYouInCurrentScene)
	tipChannelChangingScene     = uint32(tiptable.SceneError_kEnterSceneChangingScene)
	tipChannelRateLimited       = uint32(tiptable.CommonError_kRateLimitExceeded)
	// 主动选线的三个业务拒绝(满 / 不可用 / 冷却),scene 侧由 PlayerLifecycleSystem::SceneChangeRejectionTip 翻出。
	tipChannelFull           = uint32(tiptable.SceneError_kEnterSceneSceneFull)
	tipChannelUnavailable    = uint32(tiptable.SceneError_kSceneChannelUnavailable)
	tipChannelSwitchCooldown = uint32(tiptable.SceneError_kSceneChannelSwitchCooldown)
)

// errChannelSmokeNoOutcome:一次已受理的切线请求在等待窗口内既没有到达也没有失败 tip。
// 单列成哨兵是因为两处调用方要补的说明不同(等到达 vs 等冷却的拒绝)。
var errChannelSmokeNoOutcome = errors.New("received neither NotifyEnterScene nor a failure tip within the wait window")

// errChannelSmokeRpcTimeout 是 caller 的超时哨兵:有同步应答的请求在 channelSmokeRpcTimeout 内没等到带本次请求号的回包。
// 调用方按它 errors.Is,换成各自原有的报错文案。
var errChannelSmokeRpcTimeout = errors.New("timed out waiting for the reply")

// channelSmokeRecord 是一条留底消息。
type channelSmokeRecord struct {
	messageId uint32
	// gate 级拒绝(限流 / 超长 / GM 闸 / scene 未就绪)走信封 MessageContent.error_message,此时 body 为空;
	// 白名单外的消息号 gate 直接丢弃、不回包,只能等到超时;推送恒为 0。
	// 留底里只有 SceneInfoC2S(43,以 id = 0 发出)的拒绝会带它;经 call 发出的请求,拒绝信封带请求号、交给 caller。
	envelopeTip uint32
	body        []byte
}

// channelSmokeBot 是本场景唯一的机器人会话。
type channelSmokeBot struct {
	account string
	gate    string // assign-gate 分配到的 gate 地址(host:port),只用于日志
	gc      *pkg.GameClient
	player  *gameobject.Player
	stats   *metrics.Stats

	// caller 发有同步应答的请求并只等它自己的回包(按请求号认领,见 smoke_rpc_call.go);
	// merchant-smoke 的查询 / 购买 / GM 加钱经同一个 caller。只由主流程调用。
	caller *smokeCaller

	// RecvLoop goroutine 写、主流程读,mu 保护。records 只追加。
	mu      sync.Mutex
	records []channelSmokeRecord

	// 以下只由主流程读写。
	lastRequestAt time.Time // 上一个请求(任意消息号)的发出时刻
	lastListAt    time.Time // 上一次 SceneInfoC2S 的发出时刻
}

// RunChannelSmoke 是 main.go `mode: channel-smoke` 的入口。
// 任一步失败直接以退出码 1 结束进程;全部通过或因只有 1 条线而跳过则正常返回(退出码 0)。
func RunChannelSmoke(cfg *config.Config) {
	// loginAndEnterScenario 从这个包级变量读认证方式(password / satoken)
	loginTestCfg = cfg

	stats := robotStatsRef
	if stats == nil {
		stats = metrics.NewStats()
	}
	arriveTimeout := time.Duration(cfg.ChannelSmoke.ArriveTimeoutSeconds) * time.Second
	maxCooldownWait := time.Duration(cfg.ChannelSmoke.MaxCooldownWaitSeconds) * time.Second

	var bot *channelSmokeBot
	cleanup := func() {
		if bot == nil {
			return
		}
		_ = leaveGame(bot.gc, stats)
		gameobject.PlayerList.Delete(bot.gc.PlayerId)
		bot.gc.Close()
	}
	fail := func(step, format string, args ...any) {
		zap.L().Error(fmt.Sprintf("CHANNEL_SMOKE_FAIL step=%s reason=%s", step, fmt.Sprintf(format, args...)))
		cleanup()
		_ = zap.L().Sync()
		os.Exit(1)
	}
	pass := func(step, format string, args ...any) {
		zap.L().Info(fmt.Sprintf("[channel-smoke] PASS step=%s %s", step, fmt.Sprintf(format, args...)))
	}
	skip := func(step, format string, args ...any) {
		zap.L().Warn(fmt.Sprintf("[channel-smoke] SKIP step=%s %s", step, fmt.Sprintf(format, args...)))
	}

	// ---- C1:登录进场 ----
	var err error
	bot, err = channelSmokeLogin(cfg, channelSmokeAccount, stats)
	if err != nil {
		fail("C1-login", "account=%s zone=%d err=%v", channelSmokeAccount, cfg.ZoneID, err)
	}
	// WaitSceneReady 返回时 NotifyEnterScene 的 handler 已经先写完场景信息(先 SetSceneInfo 后 Signal),读到的是进场那一条。
	originScene := bot.player.GetSceneID()
	sceneConfigId := bot.player.GetSceneConfigID()
	if originScene == 0 || sceneConfigId == 0 {
		fail("C1-login", "After entering scene_id=%d scene_config_id=%d; both must be nonzero", originScene, sceneConfigId)
	}
	pass("C1-login", "player_id=%d gate=%s scene_config_id=%d scene_id=%d",
		bot.gc.PlayerId, bot.gate, sceneConfigId, originScene)

	// ---- C2:列线 ----
	firstPush, err := bot.fetchDirectory()
	if err != nil {
		fail("C2-list", "%v", err)
	}
	if err := channelSmokeCheckDirectory(firstPush, cfg.ZoneID, sceneConfigId, originScene); err != nil {
		fail("C2-directory", "%v", err)
	}
	firstDir := firstPush.GetChannelDirectory()
	originNo := channelSmokeFindChannel(firstDir, originScene).GetChannelNo()
	pass("C2-list", "zone=%d channels=%d origin_channel=%d switch_cooldown_seconds=%d max_players_per_channel=%d updated_at_ms=%d directory: %s",
		firstDir.GetZoneId(), len(firstDir.GetChannels()), originNo, firstDir.GetSwitchCooldownSeconds(),
		firstDir.GetMaxPlayersPerChannel(), firstDir.GetUpdatedAtMs(), channelSmokeDescribe(firstDir))

	// ---- C3:选目标线 ----
	if len(firstDir.GetChannels()) == 1 {
		zap.L().Warn(fmt.Sprintf("CHANNEL_SMOKE_SKIP reason=single_channel player_id=%d zone=%d scene_config_id=%d scene_id=%d "+
			"This map has only 1 channel, so channel switching cannot be verified; configure this map with >=2 in scene_manager WorldChannelCountByConfId and rerun (channel listing passed)",
			bot.gc.PlayerId, firstDir.GetZoneId(), sceneConfigId, originScene))
		cleanup()
		_ = zap.L().Sync()
		return
	}
	target := channelSmokePickTarget(firstDir, originScene)
	if target == nil {
		// 不按 SKIP 处理:单机器人的环境里别的线全都不可选,要么环境坏了(节点判死 / 人数计数没对账),
		// 要么目录的状态判定有缺陷 —— 后者正是本冒烟要抓的。
		fail("C3-pick", "This map has %d channels, but no SMOOTH / BUSY channel other than the current one is selectable: %s. "+
			"UNAVAILABLE = the channel scene node is not alive or the scene:{id}:node mapping is missing; FULL = SCARD instance:<id>:members reached the per-channel limit %d"+
			" (stale counts not being cleared after node death is a known issue, design document section 9 item 3); CLOSING = the channel is being reclaimed",
			len(firstDir.GetChannels()), channelSmokeDescribe(firstDir), firstDir.GetMaxPlayersPerChannel())
	}
	targetScene, targetNo := target.GetSceneId(), target.GetChannelNo()
	pass("C3-pick", "target_scene=%d target_channel=%d state=%s player_count=%d",
		targetScene, targetNo, target.GetState(), target.GetPlayerCount())

	// ---- C4:切到目标线 ----
	cooldown := time.Duration(firstDir.GetSwitchCooldownSeconds()) * time.Second
	switchStart := time.Now()
	retriedAfterCooldown := false
	// 每次切线受理之后都发一条探测;只看最后那次(到达的那次)的结果。
	var probe channelSmokeProbe
	for {
		rejectTip, probed, err := bot.switchToProbing(sceneConfigId, targetScene, arriveTimeout, true)
		if err != nil {
			fail("C4-switch", "%v", err)
		}
		probe = probed
		if rejectTip == 0 {
			break
		}
		// 受理后被拒。唯一值得等一等再试的是冷却:同账号上一轮冒烟最后一次切线留下的冷却还没过。
		leftoverCooldown := !retriedAfterCooldown && rejectTip == tipChannelSwitchCooldown &&
			cooldown+channelSmokeCooldownMargin <= maxCooldownWait
		if !leftoverCooldown {
			fail("C4-switch", "Switching to target channel scene_id=%d (channel %d) was accepted, then rejected with tip=%d%s retried_after_cooldown=%t. "+
				"See scene_manager logs for the rejection reason (channel_closing / channel_conf_mismatch / channel_switch_disabled / "+
				"channel_full / channel_switch_cooldown)",
				targetScene, targetNo, rejectTip, channelSmokeTipHint(rejectTip), retriedAfterCooldown)
		}
		retriedAfterCooldown = true
		wait := cooldown + channelSmokeCooldownMargin
		zap.L().Warn("[channel-smoke] C4 hit a channel-switch cooldown left over from the previous run; waiting for expiry and retrying once",
			zap.Uint32("tip", rejectTip), zap.Duration("wait", wait))
		time.Sleep(wait)
	}
	// 冷却从 scene_manager 应答成功(或跨节点第一跳的 18)那一刻起算,必然早于机器人看到 NotifyEnterScene 的此刻;
	// 以此刻为起点等 switch_cooldown_seconds,只会多等、不会少等。
	switchedAt := time.Now()
	pass("C4-switch", "target_scene=%d target_channel=%d elapsed=%s retried_after_cooldown=%t",
		targetScene, targetNo, switchedAt.Sub(switchStart).Round(time.Millisecond), retriedAfterCooldown)

	// ---- C4-hold:切线途中发出的请求不被拒 ----
	switch {
	case !probe.probed:
		fail("C4-hold", "No probe was sent although the channel switch was accepted (robot defect)")
	case probe.err != nil:
		fail("C4-hold", "GetCurrencyList sent right after the accepted switch got no reply: %v. "+
			"Check the gate log [scene_lane] summary (inflight_lost / expired_on_hold) and the scene log for this session", probe.err)
	case probe.envelopeTip == tipChannelRateLimited:
		skip("C4-hold", "GetCurrencyList sent right after the accepted switch was rate limited (tip=%d); the hold path was not checked this run",
			probe.envelopeTip)
	case probe.envelopeTip != 0:
		fail("C4-hold", "GetCurrencyList sent right after the accepted switch was rejected with tip=%d%s. "+
			"During a cross-node switch the gate scene lane should hold the request and replay it on the target node: "+
			"check the gate log [scene_lane] summary (held / retry_verdicts / expired_on_hold / no_content) and the scene log "+
			"'request left to the gate for retry during ownership handoff'", probe.envelopeTip, channelSmokeTipHint(probe.envelopeTip))
	default:
		pass("C4-hold", "GetCurrencyList sent right after the accepted switch got a normal reply in %s "+
			"(a request held and replayed by the gate shows up as gate [scene_lane] summary held > 0)", probe.elapsed.Round(time.Millisecond))
	}

	// ---- C5:再列线 ----
	secondPush, err := bot.fetchDirectory()
	if err != nil {
		fail("C5-list", "%v", err)
	}
	if err := channelSmokeCheckDirectory(secondPush, cfg.ZoneID, sceneConfigId, targetScene); err != nil {
		fail("C5-directory", "After channel switch: %v", err)
	}
	secondDir := secondPush.GetChannelDirectory()
	shared, err := channelSmokeCheckChannelNosStable(firstDir, secondDir)
	if err != nil {
		fail("C5-channel-no", "%v; first: %s; second: %s", err, channelSmokeDescribe(firstDir), channelSmokeDescribe(secondDir))
	}
	pass("C5-list", "current_scene=%d current_channel=%d channels=%d channels_keeping_first_channel_no=%d",
		targetScene, targetNo, len(secondDir.GetChannels()), shared)

	// ---- C6:冷却 ----
	currentScene := targetScene
	cooldown = time.Duration(secondDir.GetSwitchCooldownSeconds()) * time.Second
	cooldownReject, cooldownSwitchBack := "skipped", "skipped"
	if cooldown == 0 {
		cooldownReject, cooldownSwitchBack = "no_cooldown", "no_cooldown"
		skip("C6-cooldown", "Directory switch_cooldown_seconds=0 (a negative scene_manager ChannelSwitch.CooldownSeconds means no cooldown); cooldown is not verified")
	} else {
		origin := channelSmokeFindChannel(secondDir, originScene)
		if origin == nil || !channelSmokeSelectable(origin.GetState()) {
			fail("C6-origin", "Original channel scene_id=%d (channel %d) is no longer selectable in the second directory (%s); rejection of switching back cannot distinguish a cooldown; "+
				"is autoscaling reclaiming this channel? Rerun later", originScene, originNo, channelSmokeDescribe(secondDir))
		}

		// 6a:冷却期内立刻切回原线,必须"已受理 → 随后失败 tip"。
		rejectMark := -1
		if remaining := cooldown - time.Since(switchedAt); remaining < channelSmokeCooldownMinRemaining {
			skip("C6-cooldown-reject", "%s have passed since the switch, so of the %s cooldown only %s remains (< %s): the request might reach scene_manager after the cooldown expires, "+
				"so the 'rejected during cooldown' sub-assertion is skipped (set ChannelSwitch.CooldownSeconds back to the default 10 to verify it fully)",
				time.Since(switchedAt).Round(time.Millisecond), cooldown, remaining.Round(time.Millisecond), channelSmokeCooldownMinRemaining)
		} else {
			since, syncTip, err := bot.requestEnterScene(sceneConfigId, originScene)
			if err != nil {
				fail("C6-cooldown-reject", "%v", err)
			}
			if syncTip != 0 {
				fail("C6-cooldown-reject", "Switching back to original channel scene_id=%d during cooldown returned synchronous tip=%d%s; expected success (accepted), with cooldown rejection sent by the subsequent SendTipToClient",
					originScene, syncTip, channelSmokeTipHint(syncTip))
			}
			arrived, asyncTip, err := bot.waitSwitchOutcome(since, originScene, channelSmokeRejectTimeout)
			if errors.Is(err, errChannelSmokeNoOutcome) {
				fail("C6-cooldown-reject", "Switching back to original channel scene_id=%d during cooldown was accepted, but neither a failure tip nor arrival was received within %s. "+
					"Cooldown rejection occurs in scene_manager preflight (without handoff) and should not take this long; when the original channel is on another scene node, "+
					"an accepted request requires handoff and may arrive after this window, which also indicates the cooldown was ineffective", originScene, channelSmokeRejectTimeout)
			}
			if err != nil {
				fail("C6-cooldown-reject", "Switching back to original channel scene_id=%d during cooldown was accepted, but waiting for its outcome failed: %v", originScene, err)
			}
			if arrived {
				fail("C6-cooldown-reject", "Cooldown was ineffective: immediately switching back after %s to original channel scene_id=%d succeeded (directory switch_cooldown_seconds=%d, expected rejection)",
					time.Since(switchedAt).Round(time.Millisecond), originScene, secondDir.GetSwitchCooldownSeconds())
			}
			if asyncTip != tipChannelSwitchCooldown {
				fail("C6-cooldown-reject", "Switching back during cooldown was accepted, then returned tip=%d%s; expected kSceneChannelSwitchCooldown(%d)",
					asyncTip, channelSmokeTipHint(asyncTip), tipChannelSwitchCooldown)
			}
			rejectMark = since
			cooldownReject = "checked"
			pass("C6-cooldown-reject", "origin_scene=%d tip=%d(kSceneChannelSwitchCooldown)", originScene, asyncTip)
		}

		// 6b:等冷却过期后切回原线,必须成功。
		if cooldown+channelSmokeCooldownMargin > maxCooldownWait {
			skip("C6-cooldown-switch-back", "Cooldown %s + margin %s exceeds channel_smoke.max_cooldown_wait_seconds=%s, so not waiting for it to expire; staying on the target channel for C7",
				cooldown, channelSmokeCooldownMargin, maxCooldownWait)
		} else {
			// 起点仍是 C4 的到达时刻而不是 6a 被拒的时刻:预检只读、被拒不该续冷却(设计文档 §4.4)。
			// 若实现在被拒时也写了冷却键,这里的切回会被拒 —— 正是要抓的缺陷。
			if wait := time.Until(switchedAt.Add(cooldown + channelSmokeCooldownMargin)); wait > 0 {
				zap.L().Info("[channel-smoke] C6 waiting for channel-switch cooldown expiry", zap.Duration("wait", wait.Round(time.Millisecond)))
				time.Sleep(wait)
			}
			// 6a 的"没有切回成功"要覆盖整个等待期:被拒之后迟到的 NotifyEnterScene 同样说明冷却没拦住。
			if rejectMark >= 0 && bot.enteredSince(rejectMark, originScene) {
				fail("C6-cooldown-reject", "Switching back during cooldown first received a failure tip, then NotifyEnterScene for scene_id=%d: rejection and admission both occurred", originScene)
			}
			rejectTip, err := bot.switchTo(sceneConfigId, originScene, arriveTimeout)
			if err != nil {
				fail("C6-cooldown-switch-back", "%v", err)
			}
			if rejectTip != 0 {
				fail("C6-cooldown-switch-back", "Switching back to original channel scene_id=%d was still rejected after cooldown expiry with tip=%d%s: %s since C4 arrival (cooldown %s). "+
					"The cooldown key TTL is incorrect, or the rejected 6a preflight renewed the cooldown (design document section 4.4: preflight is read-only and does not acquire cooldown)",
					originScene, rejectTip, channelSmokeTipHint(rejectTip), time.Since(switchedAt).Round(time.Millisecond), cooldown)
			}
			currentScene = originScene
			cooldownSwitchBack = "checked"
			pass("C6-cooldown-switch-back", "origin_scene=%d origin_channel=%d waited_since_switch=%s",
				originScene, originNo, time.Since(switchedAt).Round(time.Millisecond))
		}
	}

	// ---- C7:负例 —— 切到当前所在的线 ----
	_, syncTip, err := bot.requestEnterScene(sceneConfigId, currentScene)
	if err != nil {
		fail("C7-same-channel", "%v", err)
	}
	if syncTip != tipChannelYouInCurrentScene {
		fail("C7-same-channel", "Requesting the current channel scene_id=%d returned synchronous tip=%d%s; expected kEnterSceneYouInCurrentScene(%d)",
			currentScene, syncTip, channelSmokeTipHint(syncTip), tipChannelYouInCurrentScene)
	}
	pass("C7-same-channel", "current_scene=%d tip=%d(kEnterSceneYouInCurrentScene)", currentScene, syncTip)

	zap.L().Info(fmt.Sprintf("CHANNEL_SMOKE_OK player_id=%d zone=%d scene_config_id=%d channels=%d origin_scene=%d origin_channel=%d "+
		"target_scene=%d target_channel=%d final_scene=%d switch_cooldown_seconds=%d cooldown_reject=%s cooldown_switch_back=%s "+
		"retried_after_cooldown=%t",
		bot.gc.PlayerId, firstDir.GetZoneId(), sceneConfigId, len(firstDir.GetChannels()), originScene, originNo,
		targetScene, targetNo, currentScene, secondDir.GetSwitchCooldownSeconds(), cooldownReject, cooldownSwitchBack,
		retriedAfterCooldown))
	cleanup()
	_ = zap.L().Sync()
}

// channelSmokeLogin 走完 AssignGate → 连接 → 登录 → 进场,并挂上本场景自己的 RecvLoop 回调。
// 与 teamSmokeLogin 同形;不走 prepareBehaviorClient:它的回调不留底,本场景要按到达顺序扫描推送
// (同步应答由 caller 按请求号认领,不经留底)。
func channelSmokeLogin(cfg *config.Config, account string, stats *metrics.Stats) (*channelSmokeBot, error) {
	host, portStr, tokenPayload, tokenSig, err := resolveGateAddrLocal(cfg)
	if err != nil {
		return nil, fmt.Errorf("resolve gate address: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return nil, fmt.Errorf("bad gate port %q: %w", portStr, err)
	}
	gc, err := connectAndVerify(host, port, account, tokenPayload, tokenSig)
	if err != nil {
		return nil, fmt.Errorf("connect gate: %w", err)
	}
	if err := loginAndEnterScenario(gc, cfg.Password, stats); err != nil {
		gc.Close()
		return nil, fmt.Errorf("login and enter: %w", err)
	}

	bot := &channelSmokeBot{
		account: account,
		gate:    host + ":" + portStr,
		gc:      gc,
		player:  gameobject.NewPlayer(gc.PlayerId),
		stats:   stats,
		caller:  newSmokeCaller(gc, stats, account, channelSmokeRpcTimeout, errChannelSmokeRpcTimeout),
	}
	gameobject.PlayerList.Set(gc.PlayerId, bot.player)
	go gc.RecvLoop(bot.onMessage)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), channelSmokeSceneReadyTimeout)
	defer waitCancel()
	if err := bot.player.WaitSceneReady(waitCtx); err != nil {
		gameobject.PlayerList.Delete(gc.PlayerId)
		gc.Close()
		return nil, fmt.Errorf("wait scene ready(account=%s): %w", account, err)
	}
	return bot, nil
}

// channelSmokeIsCallMessage:经 call 发出、回包只按请求号认领的请求消息号(恰好回一个包的方法)。
// 这些号上 id = 0 的消息不是本场景的回包,onMessage 丢弃它们。
func channelSmokeIsCallMessage(messageId uint32) bool {
	switch messageId {
	case game.SceneSceneClientPlayerEnterSceneMessageId,
		game.SceneCurrencyClientPlayerGetCurrencyListMessageId: // C4-hold 的探测请求
		return true
	}
	// merchant-smoke 复用本文件的机器人会话,它经 call 发的请求消息号由它自己登记(mystery_merchant_smoke_scenario.go)。
	return merchantSmokeIsCallMessage(messageId)
}

// channelSmokeIsRecorded:本场景按到达顺序留底的消息号(推送,以及以 id = 0 发出的 SceneInfoC2S 的信封拒绝)。
// NotifySceneInfo(31)不在其中:它由通用 handler 记到 Player 上,按序号等(见 requestSceneInfo)。
// EnterScene(63)也不在其中:它的同步应答带请求号,由 caller 认领,不会到 onMessage。
func channelSmokeIsRecorded(messageId uint32) bool {
	switch messageId {
	case game.SceneSceneClientPlayerSceneInfoC2SMessageId, // 应答类型是 Empty、scene 不回包;留底只为看见 gate 的信封拒绝(限流)
		game.SceneSceneClientPlayerNotifyEnterSceneMessageId,
		game.SceneClientPlayerCommonSendTipToClientMessageId,
		game.SceneClientPlayerCommonKickPlayerMessageId:
		return true
	}
	// merchant-smoke 另外要看的推送由它自己登记(mystery_merchant_smoke_scenario.go)。
	// 其中神秘商人的出现公告是发给全体在线玩家的,channel-smoke 运行期间也可能收到;多留底不影响本场景的断言 ——
	// 本文件里每一处读留底的地方都是按消息号挑自己要的那几种,别的条目一律跳过。
	return merchantSmokeIsRecorded(messageId)
}

// onMessage:推送(与 43 的信封拒绝)先留底,再转发给通用分发 —— NotifyEnterScene 更新 Player 的当前场景、
// NotifySceneInfo 把目录记到 Player 上,都靠通用 handler。
//
// 经 call 发出的请求(EnterScene,以及 merchant-smoke 的查询 / 购买 / GM 加钱),回包带请求号,由 GameClient
// 直接交给 caller,不会到这里,也就不进留底、不跑生成的 handler(本场景不依赖它们写的任何 Player 状态,
// 应答一律由调用方自己解码)。这些号上 id = 0 的消息说明服务端没回显请求号,交 smokeDropUncorrelatedReply 丢弃,
// 不交通用分发:信封拒绝(body 为空)落进 MessageBodyHandler 会被解成全零响应,EnterScene 的通用 handler
// (logic/handler/scene_scene_client_player_enter_scene.go)还会误打 "enter scene accepted"。
//
// 不把 SendTipToClient 交给 caller.onGateTipMessage:gate 只在 gRPC 转发失败时推 kServiceUnavailable
// (rpc_reply_bridge.cpp),本场景的请求都走 scene TCP 路径,拒绝一律是带请求号的信封。
func (b *channelSmokeBot) onMessage(client *pkg.GameClient, msg *base.MessageContent) {
	b.stats.MsgRecv()
	messageId := msg.GetMessageId()
	if channelSmokeIsCallMessage(messageId) {
		smokeDropUncorrelatedReply(b.account, msg)
		return
	}
	if channelSmokeIsRecorded(messageId) {
		b.mu.Lock()
		b.records = append(b.records, channelSmokeRecord{
			messageId:   messageId,
			envelopeTip: msg.GetErrorMessage().GetId(),
			body:        msg.GetSerializedMessage(),
		})
		b.mu.Unlock()
	}
	handler.MessageBodyHandler(client, msg)
}

// mark 返回当前留底条数,作为"从这之后到达的消息"的扫描起点。必须在发请求之前调用。
func (b *channelSmokeBot) mark() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.records)
}

// snapshot 返回 since 之后的留底副本。
func (b *channelSmokeBot) snapshot(since int) []channelSmokeRecord {
	b.mu.Lock()
	defer b.mu.Unlock()
	if since > len(b.records) {
		since = len(b.records)
	}
	return append([]channelSmokeRecord(nil), b.records[since:]...)
}

// send 按节奏(channelSmokeRequestSpacing)发一个不关联回包的请求(id = 0)。
// 只给应答类型为 Empty 的单向方法用(SceneInfoC2S、MoveStop):scene 对它们不回包,结果要从推送里等。
// 有同步应答的请求走 call。
func (b *channelSmokeBot) send(messageId uint32, request proto.Message) error {
	if wait := channelSmokeRequestSpacing - time.Since(b.lastRequestAt); wait > 0 {
		time.Sleep(wait)
	}
	if err := b.gc.SendRequest(messageId, request); err != nil {
		return fmt.Errorf("send message_id=%d account=%s: %w", messageId, b.account, err)
	}
	b.lastRequestAt = time.Now()
	b.stats.MsgSent()
	return nil
}

// call 按节奏(与 send 共用 channelSmokeRequestSpacing)发一个有同步应答的请求,并只等它自己的回包
// (smokeCaller.call,按 MessageContent.id 认领;上一次超时请求的迟到回包由 GameClient 计数后丢弃,不会被当成本次结果)。
//
// 返回的 envelopeTip 非 0 表示 gate 级拒绝(信封 error_message,body 为空:限流 / GM 闸 / 找不到节点 / scene 未就绪),
// 此时 response 未填充;为 0 时 response 已解码。超时返回包裹 errChannelSmokeRpcTimeout 的 error。
// 只用于恰好回一个包的方法;应答类型为 Empty 的方法 scene 不回包,用它必然超时,走 send。
// 禁止在 RecvLoop goroutine 上调用(smokeCaller 底下是 CallSync)。
func (b *channelSmokeBot) call(messageId uint32, request, response proto.Message) (envelopeTip uint32, err error) {
	if wait := channelSmokeRequestSpacing - time.Since(b.lastRequestAt); wait > 0 {
		time.Sleep(wait)
	}
	b.lastRequestAt = time.Now()
	return b.caller.call(messageId, request, response)
}

// requestSceneInfo 发一次 SceneInfoC2S(43)并等它带回的 NotifySceneInfo(31)。
//
// 43 的应答类型是 Empty,scene 对这类方法不回包(scene_handler.cpp ProcessClientPlayerMessage),所以没有
// "回包到了"可等;等的是 Player 上的推送序号变大。本会话只有主流程会发 43,而 31 只在处理 43 时才发
// (scene 侧没有别的发送点),所以序号变大的那一份就是这次请求带回来的(上一次请求超时后迟到的推送也可能
// 被认领 —— 它同样是一份合法的目录快照,只是略旧)。
func (b *channelSmokeBot) requestSceneInfo() (*scene.SceneInfoS2C, error) {
	if wait := channelSmokeListSpacing - time.Since(b.lastListAt); wait > 0 {
		time.Sleep(wait)
	}
	since := b.mark()
	_, seqBefore := b.player.GetSceneInfoPush()
	if err := b.send(game.SceneSceneClientPlayerSceneInfoC2SMessageId, &scene.SceneInfoRequest{WithChannelDirectory: true}); err != nil {
		return nil, err
	}
	b.lastListAt = b.lastRequestAt

	deadline := time.Now().Add(channelSmokeRpcTimeout)
	for {
		if push, seq := b.player.GetSceneInfoPush(); push != nil && seq > seqBefore {
			return push, nil
		}
		for _, r := range b.snapshot(since) {
			switch r.messageId {
			case game.SceneSceneClientPlayerSceneInfoC2SMessageId:
				if r.envelopeTip != 0 {
					return nil, fmt.Errorf("SceneInfoC2S rejected by the gate envelope tip=%d%s: the request never reached scene",
						r.envelopeTip, channelSmokeTipHint(r.envelopeTip))
				}
			case game.SceneClientPlayerCommonKickPlayerMessageId:
				return nil, errors.New("received KickPlayer while waiting for NotifySceneInfo (account logged in elsewhere?)")
			}
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("no NotifySceneInfo within %s after sending SceneInfoC2S"+
				" (scene only logs and does not reply when the player is in no scene; or gate / scene is not running)", channelSmokeRpcTimeout)
		}
		time.Sleep(channelSmokePollInterval)
	}
}

// fetchDirectory 列线,直到拿到带 channel_directory 的 NotifySceneInfo。
// 不带目录时每 channelSmokeDirectoryRetryInterval 重试一次,最多试到 channelSmokeDirectoryRetryBudget。
func (b *channelSmokeBot) fetchDirectory() (*scene.SceneInfoS2C, error) {
	start := time.Now()
	for attempt := 1; ; attempt++ {
		push, err := b.requestSceneInfo()
		if err != nil {
			return nil, err
		}
		if push.GetChannelDirectory() != nil {
			return push, nil
		}
		// 副本 / 镜像里本来就不带目录(设计文档 §5 第 4 步),重试没有意义。
		for _, info := range push.GetSceneInfo() {
			if info.GetMirrorConfigId() != 0 || info.GetDungeonConfigId() != 0 {
				return nil, fmt.Errorf("current scene scene_id=%d is a dungeon / mirror (mirror_config_id=%d dungeon_config_id=%d), "+
					"which carries no channel directory; this smoke test needs the account on an open-world map",
					info.GetSceneId(), info.GetMirrorConfigId(), info.GetDungeonConfigId())
			}
		}
		if elapsed := time.Since(start); elapsed >= channelSmokeDirectoryRetryBudget {
			return nil, fmt.Errorf("listed channels %d times over %s, NotifySceneInfo never carried channel_directory; check in order: "+
				"whether a scene_manager instance became leader (only the leader publishes the directory); whether ChannelSwitch.DirectoryRefreshSeconds is negative (= never publish); "+
				"whether scene_manager and the scene nodes both run the new binaries with channel switching; whether the scene node's zone Redis is connected"+
				" (and is the same Redis as scene_manager's)", attempt, elapsed.Round(time.Millisecond))
		}
		zap.L().Info("[channel-smoke] NotifySceneInfo has no channel_directory; retrying later",
			zap.Int("attempt", attempt), zap.Duration("retry_in", channelSmokeDirectoryRetryInterval))
		time.Sleep(channelSmokeDirectoryRetryInterval)
	}
}

// requestEnterScene 发 EnterScene(63){scene_config_id, scene_id} 并只等它自己的同步应答(call,按请求号认领),
// 返回(本次请求之后的推送扫描起点, 同步应答的 tip)。
// tip == 0 只表示"已受理",不代表已到达(设计文档 §3.1);到达与受理后的失败都是推送,调用方从扫描起点等(waitSwitchOutcome)。
// gate 信封拒绝与等不到应答一律 error:它们说明请求没到 scene 的业务逻辑,不能当成 scene 给的码去断言。
func (b *channelSmokeBot) requestEnterScene(sceneConfigId uint32, sceneId uint64) (int, uint32, error) {
	// 扫描起点必须在发请求之前取:受理后的 NotifyEnterScene / SendTipToClient 紧跟应答到达,
	// 可能在 call 返回之前就已留底。
	since := b.mark()
	var response scene.EnterSceneC2SResponse
	envelopeTip, err := b.call(game.SceneSceneClientPlayerEnterSceneMessageId, &scene.EnterSceneC2SRequest{
		SceneInfo: &scene.SceneInfoComp{SceneConfigId: sceneConfigId, SceneId: sceneId},
	}, &response)
	if errors.Is(err, errChannelSmokeRpcTimeout) {
		return since, 0, fmt.Errorf("EnterScene{scene_config_id=%d scene_id=%d} got no synchronous reply within %s (gate / scene not running?)",
			sceneConfigId, sceneId, channelSmokeRpcTimeout)
	}
	if err != nil {
		return since, 0, fmt.Errorf("EnterScene{scene_config_id=%d scene_id=%d}: %w", sceneConfigId, sceneId, err)
	}
	if envelopeTip != 0 {
		return since, 0, fmt.Errorf("EnterScene{scene_config_id=%d scene_id=%d} rejected by the gate envelope tip=%d%s: the request never reached scene",
			sceneConfigId, sceneId, envelopeTip, channelSmokeTipHint(envelopeTip))
	}
	return since, response.GetErrorMessage().GetId(), nil
}

// waitSwitchOutcome 从 since 起按到达顺序扫描,返回一次**已受理**的切线请求的结局:
//
//	arrived == true              收到 scene_id == target 的 NotifyEnterScene(79);
//	arrived == false, tip != 0   收到 SendTipToClient(23):受理后失败,玩家留在原线。
//
// 进了别的场景、被踢都返回 error;窗口内两者都没等到返回包裹 errChannelSmokeNoOutcome 的 error。
// 本场景的机器人不在队伍里、不发别的请求,窗口内出现的 tip 只可能属于这次切线。
func (b *channelSmokeBot) waitSwitchOutcome(since int, target uint64, timeout time.Duration) (arrived bool, tip uint32, err error) {
	deadline := time.Now().Add(timeout)
	for {
		for _, r := range b.snapshot(since) {
			switch r.messageId {
			case game.SceneSceneClientPlayerNotifyEnterSceneMessageId:
				var entered scene.EnterSceneS2C
				if err := proto.Unmarshal(r.body, &entered); err != nil {
					return false, 0, fmt.Errorf("decode NotifyEnterScene: %w", err)
				}
				if got := entered.GetSceneInfo().GetSceneId(); got != target {
					return false, 0, fmt.Errorf("requested a switch to scene_id=%d but received NotifyEnterScene for scene_id=%d scene_config_id=%d"+
						" (account pulled away by its team leader? target channel reassigned elsewhere while draining?)",
						target, got, entered.GetSceneInfo().GetSceneConfigId())
				}
				return true, 0, nil
			case game.SceneClientPlayerCommonSendTipToClientMessageId:
				var pushed base.TipInfoMessage
				if err := proto.Unmarshal(r.body, &pushed); err != nil {
					return false, 0, fmt.Errorf("decode SendTipToClient: %w", err)
				}
				if pushed.GetId() != 0 {
					return false, pushed.GetId(), nil
				}
			case game.SceneClientPlayerCommonKickPlayerMessageId:
				return false, 0, errors.New("received KickPlayer during the channel switch (gate kicks when forwarding the scene entry to scene exceeds its budget; or the account logged in elsewhere)")
			}
		}
		if !time.Now().Before(deadline) {
			return false, 0, fmt.Errorf("scene_id=%d %w(%s)", target, errChannelSmokeNoOutcome, timeout)
		}
		time.Sleep(channelSmokePollInterval)
	}
}

// switchTo 请求切到 target 并等结局。返回 (0, nil) = 已到达;(tip, nil) = 受理后被拒(玩家留在原线);
// 同步应答带 tip、信封拒绝、进了别的场景、被踢、等不到结局都返回 error。
func (b *channelSmokeBot) switchTo(sceneConfigId uint32, target uint64, timeout time.Duration) (uint32, error) {
	rejectTip, _, err := b.switchToProbing(sceneConfigId, target, timeout, false)
	return rejectTip, err
}

// switchToProbing 与 switchTo 相同;probe 为真时,在切线请求受理之后、等结局之前立刻发一条只读请求
// (probeDuringSwitch),探测结果一并返回。没发探测(probe 为假,或切线没被受理)时探测结果的 probed 为假。
func (b *channelSmokeBot) switchToProbing(sceneConfigId uint32, target uint64, timeout time.Duration, probe bool) (uint32, channelSmokeProbe, error) {
	since, syncTip, err := b.requestEnterScene(sceneConfigId, target)
	if err != nil {
		return 0, channelSmokeProbe{}, err
	}
	if syncTip != 0 {
		return 0, channelSmokeProbe{}, fmt.Errorf("EnterScene{scene_config_id=%d scene_id=%d} synchronous reply tip=%d%s, want no error (accepted)",
			sceneConfigId, target, syncTip, channelSmokeTipHint(syncTip))
	}
	var probed channelSmokeProbe
	if probe {
		probed = b.probeDuringSwitch()
	}
	arrived, rejectTip, err := b.waitSwitchOutcome(since, target, timeout)
	if errors.Is(err, errChannelSmokeNoOutcome) {
		return 0, probed, fmt.Errorf("channel switch accepted but no outcome: %w; a target channel on another scene node goes through the freeze -> save -> write mark -> resend handoff chain, "+
			"so raise channel_smoke.arrive_timeout_seconds; if a same-node switch still times out, check the scene_manager EnterScene log and the gate scene-entry forwarding log", err)
	}
	if err != nil {
		return 0, probed, err
	}
	if arrived {
		return 0, probed, nil
	}
	return rejectTip, probed, nil
}

// channelSmokeProbe 是 C4-hold 探测的结果:切线请求受理后立刻发出的那条只读请求拿到了什么。
type channelSmokeProbe struct {
	probed      bool          // 发过探测
	envelopeTip uint32        // gate 级信封拒绝码;0 = 正常回包
	elapsed     time.Duration // 从发出到拿到结局
	err         error         // 等不到回包等传输层错误
}

// probeDuringSwitch 在切线请求受理之后立刻(不等 channelSmokeRequestSpacing)发一条只读的 GetCurrencyList,只等它自己的回包。
//
// 目标线在别的 scene 节点时,这条请求正好落在交接窗口里:源节点冻结、实体销毁、目标节点载入,哪一段都受理不了它。
// gate 的场景 lane 把它留住、等玩家落到目标节点之后重投(docs/design/client-scene-request-handoff-hold.md),所以它应当拿到
// 正常回包,而不是 1003。目标线在同一个节点时没有交接,它照常被受理。两种情况都应当是正常回包。
// 机器人分不出这次切线跨没跨节点:要确认「留住并重投」这条路径真的走过,看 gate 日志 [scene_lane] summary 的 held。
//
// 限流:与切线请求紧挨着发。切线请求与它之前的那个请求至少隔 channelSmokeRequestSpacing,所以任意连续两个整秒里
// 最多三条(上一个请求、切线、探测),没超过 gate 默认档(每两个整秒 3 次);仍被限流(1008)时调用方按 SKIP 处理。
func (b *channelSmokeBot) probeDuringSwitch() channelSmokeProbe {
	start := time.Now()
	b.lastRequestAt = start
	var response scene.GetCurrencyListResponse
	envelopeTip, err := b.caller.call(game.SceneCurrencyClientPlayerGetCurrencyListMessageId, &scene.GetCurrencyListRequest{}, &response)
	return channelSmokeProbe{probed: true, envelopeTip: envelopeTip, elapsed: time.Since(start), err: err}
}

// enteredSince 报告 since 之后是否收到过 scene_id == sceneId 的 NotifyEnterScene(不等待)。
func (b *channelSmokeBot) enteredSince(since int, sceneId uint64) bool {
	for _, r := range b.snapshot(since) {
		if r.messageId != game.SceneSceneClientPlayerNotifyEnterSceneMessageId {
			continue
		}
		var entered scene.EnterSceneS2C
		if err := proto.Unmarshal(r.body, &entered); err == nil && entered.GetSceneInfo().GetSceneId() == sceneId {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 纯函数
// ---------------------------------------------------------------------------

// channelSmokeCheckDirectory 校验一份 NotifySceneInfo 里的分线目录(设计文档 §3.1)。
// wantZone 为 0(登录时由 server-list 自动选区)时不校验 zone_id。
func channelSmokeCheckDirectory(push *scene.SceneInfoS2C, wantZone, wantSceneConfigId uint32, currentScene uint64) error {
	dir := push.GetChannelDirectory()
	if dir == nil {
		return errors.New("NotifySceneInfo carries no channel_directory")
	}
	if wantZone != 0 && dir.GetZoneId() != wantZone {
		return fmt.Errorf("directory zone_id=%d, want the login zone %d (scene node read another zone's directory key?)", dir.GetZoneId(), wantZone)
	}
	if dir.GetSceneConfigId() != wantSceneConfigId {
		return fmt.Errorf("directory scene_config_id=%d, want the current map %d", dir.GetSceneConfigId(), wantSceneConfigId)
	}
	channels := dir.GetChannels()
	if len(channels) == 0 {
		return errors.New("directory channels is empty (scene_manager must not publish a directory when it has neither active nor draining channels)")
	}
	seenScene := make(map[uint64]struct{}, len(channels))
	foundCurrent := false
	var previousNo uint32
	for i, channel := range channels {
		no, sceneId := channel.GetChannelNo(), channel.GetSceneId()
		if no < 1 {
			return fmt.Errorf("entry %d scene_id=%d has channel_no=%d, channel numbers must be >= 1; directory: %s", i+1, sceneId, no, channelSmokeDescribe(dir))
		}
		if i > 0 && no <= previousNo {
			return fmt.Errorf("channel_no is not strictly increasing: entry %d is %d, the previous one is %d (the directory must be sorted by channel number ascending without duplicates); directory: %s",
				i+1, no, previousNo, channelSmokeDescribe(dir))
		}
		previousNo = no
		if sceneId == 0 {
			return fmt.Errorf("entry %d (channel %d) has scene_id=0; directory: %s", i+1, no, channelSmokeDescribe(dir))
		}
		if _, duplicated := seenScene[sceneId]; duplicated {
			return fmt.Errorf("scene_id=%d appears more than once in the directory; directory: %s", sceneId, channelSmokeDescribe(dir))
		}
		seenScene[sceneId] = struct{}{}
		if sceneId == currentScene {
			foundCurrent = true
		}
	}
	// scene_id 已保证不重复,所以"恰有一条等于当前线"只剩"有没有"。
	if !foundCurrent {
		return fmt.Errorf("the directory lacks the current channel scene_id=%d (want exactly one entry); directory: %s", currentScene, channelSmokeDescribe(dir))
	}
	if !dir.GetSwitchEnabled() {
		return errors.New("directory switch_enabled=false: scene_manager has ChannelSwitch.Disabled on, so player-initiated channel switching is off; turn it off and rerun")
	}
	// scene_info 是服务端取的"玩家当前场景"(每次恰好一条)。它与机器人按 NotifyEnterScene 记下的当前线不一致,
	// 说明 31 推的不是这名玩家此刻所在的场景。没带 scene_info 时不判(目录是本冒烟的断言对象,scene_info 只是旁证)。
	if infos := push.GetSceneInfo(); len(infos) > 0 && infos[0].GetSceneId() != currentScene {
		return fmt.Errorf("NotifySceneInfo.scene_info[0].scene_id=%d, but the robot is currently in scene_id=%d", infos[0].GetSceneId(), currentScene)
	}
	return nil
}

// channelSmokeCheckChannelNosStable 断言两份目录里都出现的线,线号没有变(设计文档 §4.2:线在役或回收中期间线号不变)。
// 只比交集:两次列线之间自动伸缩可能新建或销毁了别的线。返回交集大小。
func channelSmokeCheckChannelNosStable(before, after *scene.SceneChannelDirectory) (int, error) {
	beforeNo := make(map[uint64]uint32, len(before.GetChannels()))
	for _, channel := range before.GetChannels() {
		beforeNo[channel.GetSceneId()] = channel.GetChannelNo()
	}
	shared := 0
	for _, channel := range after.GetChannels() {
		no, ok := beforeNo[channel.GetSceneId()]
		if !ok {
			continue
		}
		shared++
		if no != channel.GetChannelNo() {
			return shared, fmt.Errorf("scene_id=%d changed its channel number from %d to %d (a channel's number must not change during its lifetime)",
				channel.GetSceneId(), no, channel.GetChannelNo())
		}
	}
	return shared, nil
}

// channelSmokeSelectable:只有 SMOOTH / BUSY 可以被玩家主动选中(设计文档 §3.1)。
func channelSmokeSelectable(state scene.SceneChannelState) bool {
	return state == scene.SceneChannelState_SCENE_CHANNEL_STATE_SMOOTH ||
		state == scene.SceneChannelState_SCENE_CHANNEL_STATE_BUSY
}

// channelSmokePickTarget 按目录顺序(线号升序)返回第一条不是当前线、且可选的线;没有返回 nil。
func channelSmokePickTarget(dir *scene.SceneChannelDirectory, currentScene uint64) *scene.SceneChannelInfo {
	for _, channel := range dir.GetChannels() {
		if channel.GetSceneId() != currentScene && channelSmokeSelectable(channel.GetState()) {
			return channel
		}
	}
	return nil
}

// channelSmokeFindChannel 返回目录里 scene_id == sceneId 的线;没有返回 nil(生成的 getter 对 nil 接收者安全)。
func channelSmokeFindChannel(dir *scene.SceneChannelDirectory, sceneId uint64) *scene.SceneChannelInfo {
	for _, channel := range dir.GetChannels() {
		if channel.GetSceneId() == sceneId {
			return channel
		}
	}
	return nil
}

// channelSmokeDescribe 把目录写成一行,供日志与失败原因使用。
func channelSmokeDescribe(dir *scene.SceneChannelDirectory) string {
	parts := make([]string, 0, len(dir.GetChannels()))
	for _, channel := range dir.GetChannels() {
		parts = append(parts, fmt.Sprintf("channel %d{scene_id=%d %s players=%d}",
			channel.GetChannelNo(), channel.GetSceneId(), channel.GetState(), channel.GetPlayerCount()))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

// channelSmokeTipHint 给本场景会遇到的几个 tip 配一句人话(拼在 "tip=<数字>" 后面);不认识的返回空串。
func channelSmokeTipHint(tip uint32) string {
	switch tip {
	case tipChannelEnterSceneFailed:
		return " (kEnterSceneFailed: synchronous = a battle is in flight; asynchronous = scene_manager rejected it for a reason other than full / unavailable / cooldown; see its logs)"
	case tipChannelYouInCurrentScene:
		return " (kEnterSceneYouInCurrentScene: already on this channel)"
	case tipChannelChangingScene:
		return " (kEnterSceneChangingScene: the previous scene change has not finished; the in-flight record on the scene side was not cleared)"
	case tipChannelRateLimited:
		return " (kRateLimitExceeded: gate rate limit; see channelSmokeRequestSpacing / channelSmokeListSpacing for request spacing)"
	case tipChannelFull:
		return " (kEnterSceneSceneFull: the channel is at its player cap)"
	case tipChannelUnavailable:
		return " (kSceneChannelUnavailable: the channel is draining, belongs to another map, or channel switching is disabled)"
	case tipChannelSwitchCooldown:
		return " (kSceneChannelSwitchCooldown: the previous switch is still on cooldown)"
	}
	return ""
}
