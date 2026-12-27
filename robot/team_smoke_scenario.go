package main

// team-smoke 场景:四个机器人经 gate → client_rpc_router → TeamNodeService(go/match 进程内 internal/team)
// 对组队系统做端到端冒烟(docs/design/team-system.md §I.5):
//
//	S0 预备:四人各自 GetMyTeam,在队就解散(队长)或离队(队员)—— 同账号可反复跑;
//	S1 A 建队(队伍 zone == zone_a)→ B 申请 → A 拉取看到申请 → A 同意;B 收到 MEMBER_JOINED 推送,
//	   A 的回包与 B 的推送 version 递增;
//	S2 A 重放同一条"同意"→ 受理,成员仍是 2 人、B 只出现一次且 join_seq 不变(§D.6 重试安全);
//	S3 A 邀请 D → D 的 ListMyInvites 能看到 → D 拒绝(A 收 INVITE_CHANGED)→ A 再邀请 → D 接受;
//	S4 A 踢 D(D 收到 team_id=0 的 MEMBER_KICKED 视图,membership_epoch 变大)→ A 转让给 B → B 转回 A;
//	S5 D 申请 → A 拒绝 → D 收到 NotifyTeamEvent(APPLICATION_REJECTED);
//	S5b 队员 B 在队伍里点跨区传送 → 同步回 ZoneTravelInTeam,B 留在原地(scene 先读组队权威再判,见该步注释);
//	S6 跟随:A 换到同节点另一张地图(EnterSceneC2S,见 teamSmokeSwitchScene 注释)→ B 在 10s 内收到
//	   scene_id 与 A 相同的 EnterSceneS2C;
//	S7 整队开战:A、B 先各自地域探测(network_probe.go,开局读每名成员自己的探测结果)→ A 调 StartTeamMatch
//	   (带 request_id,回包 match_state=STARTING)→ B 收到 MATCH_STARTED(发起人 A 不收,以回包为准)
//	   → A、B 收到同一 battle_id 的 BattleStartS2C,自动战斗到终局;A、B 都收到 MATCH_ENDED
//	   (gather 开局成功、开战锁释放后即推,通常早于战斗结束,按 mark 扫描不会漏);
//	S8 确定性拒绝:B 单人 PVE 开战、尚未出招(持 battle:lock)时 A 发起开战 → TeamMemberInBattle,parameters[0] == B;
//	X1(cross_zone=true 且 expect_cross_zone_allowed=false)C 申请 A 的队伍、A 邀请 C → 都回 TeamCrossZoneDenied;
//	X2(cross_zone=true 且 expect_cross_zone_allowed=true)C 申请 → A 同意,视图里 C 的 zone_id == zone_b;
//	   A 换图时 C 不跟随;B 离队后 A+C 跨 zone 整队开战成功;
//	S9 A 解散,仍在队的其他成员收到 team_id=0 的 DISBANDED 视图。
//
// 结果约定(供外层脚本消费):
//
//	全过 → 日志一行 `TEAM_SMOKE_OK team_id=… zone_a=… player_a=… player_b=… player_d=… player_c=…`,退出码 0;
//	任一步失败 → `TEAM_SMOKE_FAIL step=… reason=…`,退出码 1。
//
// 与 guild-smoke 的同与不同:
//   - 请求/回包:同 guild_smoke_scenario.go,经 smokeCaller 按请求号(MessageContent.id)认领回包,信封拒绝与业务 tip 分开断言;
//   - 推送:组队、换场景、战斗推送都按到达顺序留底(pushes),每步在触发动作**之前**记下标 mark,
//     之后从 mark 起扫描 —— 推送先于等待到达也不会漏,上一步的推送也不会被这一步误认;
//   - 战斗:不复用 gameobject.Player 的 WaitBattleStart/WaitBattleEnd/WaitBattleAssigned。那几组信号是
//     sync.Once 一次性广播,而本场景同一会话要打多场(S7、S8、X2),第二场起会直接读到上一场的旧信号。
//     战斗直连是唯一战斗通路(turn-based §22 D73:gate 拒绝战斗上行,战斗帧只走直连),所以每场都从留底里
//     按 battle_id 找 NotifyBattleAssigned,用 dialBattleDirect 建直连(不走依赖一次性信号的
//     openBattleDirectConn);直连的回调就是 onMessage,直连推送并入同一份 pushes,在直连上开自动战斗。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"proto/battle"
	"proto/common/base"
	"proto/match"
	"proto/scene"
	teampb "proto/team"
	"robot/config"
	"robot/generated/pb/game"
	"robot/logic/gameobject"
	"robot/logic/handler"
	"robot/metrics"
	"robot/pkg"

	tiptable "shared/generated/pb/table"
)

// 账号前缀必须是 robot_ 才会命中 login 侧 DevPasswordAuth。
// 93xx 与 battle-smoke(9001/9002)、跨 zone 匹配(9003/9004)、chat-smoke(9005/9006)、属性(9101)、
// 宠物(9102)、guild-smoke(9201-9203)、trade-smoke(9401-9403)错开,避免并行冒烟互相顶号。
// 必须是**首次在各自 zone 建角**的账号:A/B/D 的 home zone 要是 zone_a、C 的要是 zone_b。
const (
	teamSmokeAccountA = "robot_9301" // 队长
	teamSmokeAccountB = "robot_9302" // 同区队员(申请入队、被跟随、参战)
	teamSmokeAccountD = "robot_9303" // 同区玩家(被邀请、被踢、申请被拒)
	teamSmokeAccountC = "robot_9304" // 别区玩家(cross_zone=true 才登录)
)

const (
	// 单次组队 RPC 的等待预算:大于路由服 ForwardTimeoutMs(5s),先看到路由服的信封拒绝而不是本地超时。
	teamSmokeRpcTimeout = 10 * time.Second
	// 等进场的预算,与 prepareBehaviorClient 同值。
	teamSmokeSceneReadyTimeout = 15 * time.Second
	// 等组队推送的预算。推送是提交后异步经 Kafka gate-cmd 下发(§G.3,整批预算 3s),10s 足够本地环境。
	teamSmokePushTimeout = 10 * time.Second
	// S6 跟随判定窗口(§I.5 写死 10s);也用作换图自身等 EnterSceneS2C 的预算。
	teamSmokeFollowTimeout = 10 * time.Second
	// X2 "C 不跟随"的观察窗口:同节点跟随在本地通常 1s 内完成,8s 内没有 EnterSceneS2C 视为未跟随。
	teamSmokeNoFollowWindow = 8 * time.Second
	// 开战预算:匹配 gather + battle 建房,与 battle-smoke 同值。
	teamSmokeBattleStartTimeout = 30 * time.Second
	// 终局预算:覆盖自动战斗打满回合上限的最坏情况,与 battle-smoke 同值。
	teamSmokeBattleEndTimeout = battleSmokeEndTimeout
	// 上一场战斗收尾的过渡态(结算落地前 battle:lock 仍在、ready 票据未清)的等待上限。
	// 过渡态有界:结算经 battle → Kafka → scene 应用,本地秒级;超过这个时间按真实故障失败。
	teamSmokeSettleTimeout = 20 * time.Second
	// 过渡态重试间隔。
	teamSmokeSettleRetryInterval = time.Second
	// 同一机器人相邻请求的最小间隔。team 消息号在 MessageLimiter 表里是每秒 3~5 次(J-19);
	// 冒烟不追求速度,400ms 远离上限。表没导出时吃默认 3 次 / 窗口,可能被信封拒绝(错误里会写明)。
	teamSmokeRequestSpacing = 400 * time.Millisecond
	// 推送扫描的轮询粒度。
	teamSmokePollInterval = 50 * time.Millisecond
)

// tip id 一律读导表器生成的枚举,不写字面量(AGENTS.md §7 不变量 5)。
var (
	tipTeamHomeZoneUnknown    = uint32(tiptable.TeamError_kTeamHomeZoneUnknown)
	tipTeamCrossZoneDenied    = uint32(tiptable.TeamError_kTeamCrossZoneDenied)
	tipTeamMemberInBattle     = uint32(tiptable.TeamError_kTeamMemberInBattle)
	tipTeamMemberNotReady     = uint32(tiptable.TeamError_kTeamMemberNotReady)
	tipTeamInMatch            = uint32(tiptable.TeamError_kTeamInMatch)
	tipTeamServiceUnavailable = uint32(tiptable.CommonError_kServiceUnavailable)
	tipZoneTravelInTeam       = uint32(tiptable.SceneError_kZoneTravelInTeam)
)

var errTeamSmokeTimeout = errors.New("timed out waiting")

// teamSmokeResponse 是组队响应的共同形状:业务拒绝码在响应体 error_message 里。
type teamSmokeResponse interface {
	proto.Message
	GetErrorMessage() *base.TipInfoMessage
}

// teamSmokePush 是一条留底的推送(或换场景 EnterSceneC2S 的 id = 0 回包,只用于诊断,见 enterSceneRejection)。
type teamSmokePush struct {
	messageId   uint32
	envelopeTip uint32 // gate / 路由服信封拒绝(body 为空);推送恒为 0
	body        []byte
}

// teamSmokeBot 是一个已登录进场的机器人会话。
type teamSmokeBot struct {
	name    string // A/B/C/D,只用于日志
	account string
	zone    uint32
	gate    string
	gc      *pkg.GameClient
	player  *gameobject.Player
	stats   *metrics.Stats

	// caller 发组队请求与排队请求(matchCall)并只等它自己的回包(按请求号认领,见 smoke_rpc_call.go)。
	caller *smokeCaller

	// RecvLoop goroutine 写、场景流程读,mu 保护。
	mu     sync.Mutex
	pushes []teamSmokePush // 本会话留底的推送,按到达顺序;只追加

	// 只由"当前驱动这个机器人的那一个 goroutine"读写(主流程,或战斗期间该机器人自己的参战 goroutine)。
	lastRequestAt time.Time
}

// RunTeamSmoke 是 main.go `mode: team-smoke` 的入口。
// 任一步失败直接以退出码 1 结束进程;全部通过则正常返回(退出码 0)。
func RunTeamSmoke(cfg *config.Config) {
	// loginAndEnterScenario 从这个包级变量读认证方式(password / satoken)
	loginTestCfg = cfg

	stats := robotStatsRef
	if stats == nil {
		stats = metrics.NewStats()
	}
	sc := cfg.TeamSmoke

	type loginSpec struct {
		name    string
		account string
		zone    uint32
	}
	specs := []loginSpec{
		{"A", teamSmokeAccountA, sc.ZoneA},
		{"B", teamSmokeAccountB, sc.ZoneA},
		{"D", teamSmokeAccountD, sc.ZoneA},
	}
	if sc.CrossZone {
		specs = append(specs, loginSpec{"C", teamSmokeAccountC, sc.ZoneB})
	}

	var bots []*teamSmokeBot
	cleanup := func() {
		for _, bot := range bots {
			_ = leaveGame(bot.gc, stats)
			gameobject.PlayerList.Delete(bot.gc.PlayerId)
			bot.gc.Close()
		}
	}
	fail := func(step, format string, args ...any) {
		zap.L().Error(fmt.Sprintf("TEAM_SMOKE_FAIL step=%s reason=%s", step, fmt.Sprintf(format, args...)))
		cleanup()
		_ = zap.L().Sync()
		os.Exit(1)
	}

	// ---- 登录(并发) ----
	loggedIn := make([]*teamSmokeBot, len(specs))
	loginErrs := make([]error, len(specs))
	var wg sync.WaitGroup
	for i, spec := range specs {
		wg.Add(1)
		go func(idx int, spec loginSpec) {
			defer wg.Done()
			zoneCfg := *cfg
			zoneCfg.ZoneID = spec.zone
			loggedIn[idx], loginErrs[idx] = teamSmokeLogin(&zoneCfg, spec.name, spec.account, stats)
		}(i, spec)
	}
	wg.Wait()
	// 先收齐已登录的会话再判错:否则某人失败时其他人的会话不会被 cleanup 收尾。
	for _, bot := range loggedIn {
		if bot != nil {
			bots = append(bots, bot)
		}
	}
	for i, err := range loginErrs {
		if err != nil {
			fail("login", "account=%s zone=%d err=%v", specs[i].account, specs[i].zone, err)
		}
	}
	a, b, d := loggedIn[0], loggedIn[1], loggedIn[2]
	var c *teamSmokeBot
	if sc.CrossZone {
		c = loggedIn[3]
		// 本地各 zone 的 gate 端口不同;地址相同说明 C 其实进了 zone_a,跨区结论不成立。
		if c.gate == a.gate {
			fail("zone-placement", "C and A were assigned the same gate %s (zone_a=%d zone_b=%d); this is not a cross-zone run", a.gate, sc.ZoneA, sc.ZoneB)
		}
	}
	botByPlayer := make(map[uint64]*teamSmokeBot, len(bots))
	for _, bot := range bots {
		botByPlayer[bot.gc.PlayerId] = bot
	}
	zap.L().Info("[team-smoke] robots in scene",
		zap.Uint64("a", a.gc.PlayerId), zap.Uint64("b", b.gc.PlayerId), zap.Uint64("d", d.gc.PlayerId),
		zap.Bool("cross_zone", sc.CrossZone), zap.Bool("expect_cross_zone_allowed", sc.ExpectCrossZoneAllowed))

	// ---- S0:回到"不在任何队伍" ----
	for _, bot := range bots {
		if err := bot.leaveAnyTeam(); err != nil {
			fail("S0-prepare", "account=%s: %v", bot.account, err)
		}
	}

	// ---- S1:A 建队 → B 申请 → A 同意 ----
	createResp := &teampb.TeamResponse{}
	if err := a.expect(game.ClientPlayerTeamCreateTeamMessageId, &teampb.CreateTeamRequest{}, createResp, 0); err != nil {
		fail("S1-create", "%v", err)
	}
	created := createResp.GetTeam()
	tid := created.GetTeamId()
	if tid == 0 {
		fail("S1-create", "Team creation was accepted but the view has team_id=0")
	}
	if created.GetLeaderId() != a.gc.PlayerId || len(created.GetMembers()) != 1 {
		fail("S1-create", "leader_id=%d member count=%d, expected A=%d as the sole member and leader", created.GetLeaderId(), len(created.GetMembers()), a.gc.PlayerId)
	}
	if created.GetZoneId() != sc.ZoneA {
		fail("S1-create-zone", "Team zone_id=%d, expected creator A home zone %d (the account must first create its character in zone_a)", created.GetZoneId(), sc.ZoneA)
	}

	if err := b.expect(game.ClientPlayerTeamApplyJoinTeamMessageId,
		&teampb.ApplyJoinTeamRequest{TargetPlayerId: a.gc.PlayerId}, &teampb.TeamResponse{}, 0); err != nil {
		fail("S1-apply", "%v", err)
	}
	// 申请是否落进记录用拉取断言(确定性);队长的 APPLICATION_CHANGED 推送不在本步断言范围。
	afterApply, err := a.myTeam()
	if err != nil {
		fail("S1-apply-verify", "%v", err)
	}
	if !teamSmokeHasApplication(afterApply, b.gc.PlayerId) {
		fail("S1-apply-verify", "A view contains no application from B=%d (applications=%d)", b.gc.PlayerId, len(afterApply.GetApplications()))
	}
	if afterApply.GetVersion() <= created.GetVersion() {
		fail("S1-apply-version", "After applying version=%d, expected greater than creation version %d", afterApply.GetVersion(), created.GetVersion())
	}

	bMark := b.mark()
	approveResp := &teampb.TeamResponse{}
	approveReq := &teampb.HandleApplicationRequest{ApplicantId: b.gc.PlayerId, Approve: true, ExpectedTeamId: tid}
	if err := a.expect(game.ClientPlayerTeamHandleApplicationMessageId, approveReq, approveResp, 0); err != nil {
		fail("S1-approve", "%v", err)
	}
	approved := approveResp.GetTeam()
	bMember, bCount := teamSmokeMemberOf(approved, b.gc.PlayerId)
	if bCount != 1 || len(approved.GetMembers()) != 2 {
		fail("S1-approve", "After approval member count=%d and B appears %d times; expected 2 members with B exactly once", len(approved.GetMembers()), bCount)
	}
	if approved.GetVersion() <= afterApply.GetVersion() {
		fail("S1-approve-version", "After approval version=%d, expected greater than application version %d", approved.GetVersion(), afterApply.GetVersion())
	}
	joined, err := b.waitSnapshot(bMark, teamSmokePushTimeout, "B MEMBER_JOINED", func(s *teampb.TeamSnapshotS2C) bool {
		return s.GetReason() == teampb.TeamChangeReason_TEAM_CHANGE_REASON_MEMBER_JOINED && s.GetTeam().GetTeamId() == tid
	})
	if err != nil {
		fail("S1-joined-push", "%v", err)
	}
	if joined.GetTeam().GetVersion() < approved.GetVersion() {
		fail("S1-joined-push", "B received view version=%d, lower than A approval response version %d", joined.GetTeam().GetVersion(), approved.GetVersion())
	}
	if _, n := teamSmokeMemberOf(joined.GetTeam(), b.gc.PlayerId); n != 1 {
		fail("S1-joined-push", "B appears %d times in its received MEMBER_JOINED view", n)
	}
	zap.L().Info("[team-smoke] S1: team created and B joined",
		zap.Uint64("team_id", tid), zap.Uint64("version", approved.GetVersion()),
		zap.Uint64("b_epoch", joined.GetTeam().GetMembershipEpoch()))

	// ---- S2:重放"同意",状态只变化一次 ----
	replayResp := &teampb.TeamResponse{}
	if err := a.expect(game.ClientPlayerTeamHandleApplicationMessageId, approveReq, replayResp, 0); err != nil {
		fail("S2-replay", "%v", err)
	}
	replayed := replayResp.GetTeam()
	replayMember, replayCount := teamSmokeMemberOf(replayed, b.gc.PlayerId)
	if replayCount != 1 || len(replayed.GetMembers()) != 2 || replayMember.GetJoinSeq() != bMember.GetJoinSeq() {
		fail("S2-replay", "After replay member count=%d, B appears %d times, B join_seq=%d (first %d); expected exactly the same as the first approval",
			len(replayed.GetMembers()), replayCount, replayMember.GetJoinSeq(), bMember.GetJoinSeq())
	}
	// version 只记日志:无变化的幂等成功是否仍产生一次提交由实现决定,"状态只变化一次"以成员集合与 join_seq 为准。
	zap.L().Info("[team-smoke] S2: replayed approve is idempotent",
		zap.Uint64("version_before", approved.GetVersion()), zap.Uint64("version_after", replayed.GetVersion()))

	// ---- S3:邀请 D → D 拒绝 → 再邀请 → D 接受 ----
	inviteResp := &teampb.TeamResponse{}
	if err := a.expect(game.ClientPlayerTeamInviteToTeamMessageId,
		&teampb.InviteToTeamRequest{TargetPlayerId: d.gc.PlayerId, ExpectedTeamId: tid}, inviteResp, 0); err != nil {
		fail("S3-invite", "%v", err)
	}
	if !teamSmokeHasPendingInvite(inviteResp.GetTeam(), d.gc.PlayerId) {
		fail("S3-invite", "A response view contains no pending invitation sent to D=%d", d.gc.PlayerId)
	}
	invites := &teampb.ListMyInvitesResponse{}
	if err := d.expect(game.ClientPlayerTeamListMyInvitesMessageId, &teampb.ListMyInvitesRequest{}, invites, 0); err != nil {
		fail("S3-list-invites", "%v", err)
	}
	if !teamSmokeHasIncomingInvite(invites, tid) {
		fail("S3-list-invites", "D invitation list (%d entries) contains no team %d", len(invites.GetInvites()), tid)
	}
	aMark := a.mark()
	if err := d.expect(game.ClientPlayerTeamRespondInviteMessageId,
		&teampb.RespondInviteRequest{TeamId: tid, Accept: false}, &teampb.TeamResponse{}, 0); err != nil {
		fail("S3-decline", "%v", err)
	}
	if _, err := a.waitSnapshot(aMark, teamSmokePushTimeout, "A INVITE_CHANGED", func(s *teampb.TeamSnapshotS2C) bool {
		return s.GetReason() == teampb.TeamChangeReason_TEAM_CHANGE_REASON_INVITE_CHANGED &&
			s.GetTeam().GetTeamId() == tid && !teamSmokeHasPendingInvite(s.GetTeam(), d.gc.PlayerId)
	}); err != nil {
		fail("S3-decline-push", "%v", err)
	}
	// 对方已拒绝。再邀请是新意图，复用第一次的请求号只会得到旧回执。
	if err := a.expect(game.ClientPlayerTeamInviteToTeamMessageId,
		&teampb.InviteToTeamRequest{TargetPlayerId: d.gc.PlayerId, ExpectedTeamId: tid}, &teampb.TeamResponse{}, 0); err != nil {
		fail("S3-reinvite", "%v", err)
	}
	acceptResp := &teampb.TeamResponse{}
	if err := d.expect(game.ClientPlayerTeamRespondInviteMessageId,
		&teampb.RespondInviteRequest{TeamId: tid, Accept: true}, acceptResp, 0); err != nil {
		fail("S3-accept", "%v", err)
	}
	accepted := acceptResp.GetTeam()
	if _, n := teamSmokeMemberOf(accepted, d.gc.PlayerId); accepted.GetTeamId() != tid || n != 1 || len(accepted.GetMembers()) != 3 {
		fail("S3-accept", "After D accepts, view team_id=%d member count=%d D appears %d times; expected team %d with 3 members",
			accepted.GetTeamId(), len(accepted.GetMembers()), n, tid)
	}
	dEpochInTeam := accepted.GetMembershipEpoch()
	zap.L().Info("[team-smoke] S3: D declined then accepted the invite", zap.Uint64("d_epoch", dEpochInTeam))

	// ---- S4:踢 D;转让给 B 再转回 A ----
	dMark := d.mark()
	kickResp := &teampb.TeamResponse{}
	if err := a.expect(game.ClientPlayerTeamKickMemberMessageId,
		&teampb.KickMemberRequest{TargetPlayerId: d.gc.PlayerId, ExpectedTeamId: tid}, kickResp, 0); err != nil {
		fail("S4-kick", "%v", err)
	}
	if _, n := teamSmokeMemberOf(kickResp.GetTeam(), d.gc.PlayerId); n != 0 {
		fail("S4-kick", "Kick was accepted but A view still contains D")
	}
	kicked, err := d.waitSnapshot(dMark, teamSmokePushTimeout, "D MEMBER_KICKED", func(s *teampb.TeamSnapshotS2C) bool {
		return s.GetReason() == teampb.TeamChangeReason_TEAM_CHANGE_REASON_MEMBER_KICKED && s.GetTeam().GetTeamId() == 0
	})
	if err != nil {
		fail("S4-kick-push", "%v", err)
	}
	if kicked.GetTeam().GetMembershipEpoch() <= dEpochInTeam {
		fail("S4-kick-epoch", "D empty view after being kicked has membership_epoch=%d, expected greater than its epoch while in the team %d (section C.4)",
			kicked.GetTeam().GetMembershipEpoch(), dEpochInTeam)
	}
	toB := &teampb.TeamResponse{}
	if err := a.expect(game.ClientPlayerTeamTransferLeaderMessageId,
		&teampb.TransferLeaderRequest{TargetPlayerId: b.gc.PlayerId, ExpectedTeamId: tid}, toB, 0); err != nil {
		fail("S4-transfer-to-b", "%v", err)
	}
	if toB.GetTeam().GetLeaderId() != b.gc.PlayerId {
		fail("S4-transfer-to-b", "After transfer leader_id=%d, expected B=%d", toB.GetTeam().GetLeaderId(), b.gc.PlayerId)
	}
	toA := &teampb.TeamResponse{}
	if err := b.expect(game.ClientPlayerTeamTransferLeaderMessageId,
		&teampb.TransferLeaderRequest{TargetPlayerId: a.gc.PlayerId, ExpectedTeamId: tid}, toA, 0); err != nil {
		fail("S4-transfer-to-a", "%v", err)
	}
	if toA.GetTeam().GetLeaderId() != a.gc.PlayerId {
		fail("S4-transfer-to-a", "After transfer back leader_id=%d, expected A=%d", toA.GetTeam().GetLeaderId(), a.gc.PlayerId)
	}
	zap.L().Info("[team-smoke] S4: D kicked (epoch advanced), leadership A→B→A",
		zap.Uint64("d_epoch_after_kick", kicked.GetTeam().GetMembershipEpoch()))

	// ---- S5:D 申请,A 拒绝 → D 收 APPLICATION_REJECTED ----
	if err := d.expect(game.ClientPlayerTeamApplyJoinTeamMessageId,
		&teampb.ApplyJoinTeamRequest{TargetPlayerId: a.gc.PlayerId}, &teampb.TeamResponse{}, 0); err != nil {
		fail("S5-apply", "%v", err)
	}
	dMark = d.mark()
	rejectResp := &teampb.TeamResponse{}
	if err := a.expect(game.ClientPlayerTeamHandleApplicationMessageId,
		&teampb.HandleApplicationRequest{ApplicantId: d.gc.PlayerId, Approve: false, ExpectedTeamId: tid}, rejectResp, 0); err != nil {
		fail("S5-reject", "%v", err)
	}
	if teamSmokeHasApplication(rejectResp.GetTeam(), d.gc.PlayerId) {
		fail("S5-reject", "Rejection was accepted but A view still contains D application")
	}
	if _, err := d.waitTeamEvent(dMark, "D APPLICATION_REJECTED", func(e *teampb.TeamEventS2C) bool {
		return e.GetType() == teampb.TeamEventType_TEAM_EVENT_TYPE_APPLICATION_REJECTED && e.GetTeamId() == tid
	}); err != nil {
		fail("S5-rejected-event", "%v", err)
	}
	zap.L().Info("[team-smoke] S5: D's application rejected and notified")

	// ---- S5b:队员在队伍里点跨区传送 → 组队中不能传送 ----
	// scene 判「在不在队伍里」不看自己缓存的队伍号:入口先向组队权威现读一次,读完才执行
	// (docs/design/team-system.md §F.2 末「按成员关系放行或定价:先读权威再派发」)。这一步走的就是那条路:
	// 扣住请求 → 读权威 → 再派发 → 回拒绝码;那段入口代码在节点层,没有单测宿主,靠这里和 travel-smoke(不在队伍里、放行)两头守着。
	// 回的是「目标区服繁忙」而不是这个码 = scene 没读到组队权威(连不上 match、场景签名密钥没配、读超时)。
	// 目标区只要不是本区就行:请求在查目标区之前就被拒绝,B 留在原地,不影响后面的步骤。
	if err := b.expect(travelToZoneMessageId, newTravelToZoneRequest(sc.ZoneA+1, 0), newTravelToZoneResponse(), tipZoneTravelInTeam); err != nil {
		fail("S5b-travel-in-team", "%v", err)
	}
	zap.L().Info("[team-smoke] S5b: cross-zone travel refused while B is in a team")

	// ---- S6:A 换图,B 跟随 ----
	followTarget := teamSmokePickSceneConfig(sc.FollowSceneConfigIds, a.player.GetSceneConfigID(), b.player.GetSceneConfigID())
	if followTarget == 0 {
		fail("S6-config", "follow_scene_config_ids=%v has no configuration different from both A(%d) and B(%d) current maps",
			sc.FollowSceneConfigIds, a.player.GetSceneConfigID(), b.player.GetSceneConfigID())
	}
	bMark = b.mark()
	leaderScene, err := a.switchScene(followTarget)
	if err != nil {
		fail("S6-leader-switch", "%v", err)
	}
	if _, err := b.waitEnterScene(bMark, teamSmokeFollowTimeout, func(s *scene.EnterSceneS2C) bool {
		return s.GetSceneInfo().GetSceneId() == leaderScene
	}); err != nil {
		fail("S6-follow", "Within %s B did not enter A new scene_id=%d (prerequisite: A and B must be on the same scene node, DV-6): %v",
			teamSmokeFollowTimeout, leaderScene, err)
	}
	zap.L().Info("[team-smoke] S6: B followed A to the new scene",
		zap.Uint32("scene_config_id", followTarget), zap.Uint64("scene_id", leaderScene))

	// ---- S7:整队开战 ----
	battleId, err := teamSmokeTeamBattle(a, tid, sc.BattleConfigId, []*teamSmokeBot{a, b})
	if err != nil {
		fail("S7-team-battle", "%v", err)
	}
	zap.L().Info("[team-smoke] S7: team battle finished", zap.Uint64("battle_id", battleId))

	// ---- S8:B 在战斗中时 A 开战被拒 ----
	bSoloMark, bSoloBattle, err := b.startSoloBattle(sc.BattleConfigId, sc.ZoneA)
	if err != nil {
		fail("S8-b-solo-battle", "%v", err)
	}
	// 开战即直连(同 battle-smoke A,见 connectBattle 注释):下面的拒绝断言最长会重试 teamSmokeSettleTimeout(20s),
	// 远超一回合 kRoundDurationMs(6s);先断言后建直连,期间超时结算的回合没有活直连全被丢弃,
	// 单人 PVE 甚至可能先打完。
	bSoloDirect, err := b.connectBattle(bSoloMark, bSoloBattle)
	if err != nil {
		fail("S8-b-solo-connect", "%v", err)
	}
	// B 已建直连、尚未开自动战斗;scene 在 PrepareBattle 时已落 battle:lock(先于 CreateBattle / BattleStart)。
	if err := teamSmokeExpectMemberInBattle(a, tid, sc.BattleConfigId, b.gc.PlayerId); err != nil {
		fail("S8-in-battle-reject", "%v", err)
	}
	_, err = b.finishBattleOn(bSoloDirect, bSoloMark, bSoloBattle)
	// 显式关而不是 defer:defer 要到 RunTeamSmoke 返回才执行,直连会一路活过 X1/X2/S9;fail 走 os.Exit,defer 本就不跑。
	bSoloDirect.Close()
	if err != nil {
		fail("S8-b-solo-finish", "%v", err)
	}
	zap.L().Info("[team-smoke] S8: StartTeamMatch rejected while B was in battle", zap.Uint64("b_battle_id", bSoloBattle))

	// ---- X1 / X2:跨区 ----
	if c != nil && !sc.ExpectCrossZoneAllowed {
		if err := c.expect(game.ClientPlayerTeamApplyJoinTeamMessageId,
			&teampb.ApplyJoinTeamRequest{TargetPlayerId: a.gc.PlayerId}, &teampb.TeamResponse{}, tipTeamCrossZoneDenied); err != nil {
			fail("X1-apply", "%v", err)
		}
		if err := a.expect(game.ClientPlayerTeamInviteToTeamMessageId,
			&teampb.InviteToTeamRequest{TargetPlayerId: c.gc.PlayerId, ExpectedTeamId: tid}, &teampb.TeamResponse{}, tipTeamCrossZoneDenied); err != nil {
			fail("X1-invite", "%v", err)
		}
		zap.L().Info("[team-smoke] X1: cross-zone apply and invite denied")
	}
	if c != nil && sc.ExpectCrossZoneAllowed {
		if err := c.expect(game.ClientPlayerTeamApplyJoinTeamMessageId,
			&teampb.ApplyJoinTeamRequest{TargetPlayerId: a.gc.PlayerId}, &teampb.TeamResponse{}, 0); err != nil {
			fail("X2-apply", "%v", err)
		}
		approveC := &teampb.TeamResponse{}
		if err := a.expect(game.ClientPlayerTeamHandleApplicationMessageId,
			&teampb.HandleApplicationRequest{ApplicantId: c.gc.PlayerId, Approve: true, ExpectedTeamId: tid}, approveC, 0); err != nil {
			fail("X2-approve", "%v", err)
		}
		cMember, n := teamSmokeMemberOf(approveC.GetTeam(), c.gc.PlayerId)
		if n != 1 {
			fail("X2-approve", "After approval C appears %d times in the view", n)
		}
		if cMember.GetZoneId() != sc.ZoneB {
			fail("X2-member-zone", "C has zone_id=%d in the view, expected zone_b=%d (the account must first create its character in zone_b)", cMember.GetZoneId(), sc.ZoneB)
		}

		// A 换图:C 在别的 zone,不得跟随(§F.1 第 4 条)。
		noFollowTarget := teamSmokePickSceneConfig(sc.FollowSceneConfigIds, a.player.GetSceneConfigID())
		if noFollowTarget == 0 {
			fail("X2-config", "follow_scene_config_ids=%v has no configuration different from A current map (%d)", sc.FollowSceneConfigIds, a.player.GetSceneConfigID())
		}
		cMark := c.mark()
		if _, err := a.switchScene(noFollowTarget); err != nil {
			fail("X2-leader-switch", "%v", err)
		}
		if s, err := c.waitEnterScene(cMark, teamSmokeNoFollowWindow, nil); err == nil {
			fail("X2-no-follow", "After A changes maps, C in another zone received EnterSceneS2C scene_id=%d scene_config_id=%d; cross-zone following should not occur",
				s.GetSceneInfo().GetSceneId(), s.GetSceneInfo().GetSceneConfigId())
		} else if !errors.Is(err, errTeamSmokeTimeout) {
			fail("X2-no-follow", "%v", err)
		}

		// B 先离队,只剩 A+C 开战,证明跨 zone gather。
		leaveB := &teampb.TeamResponse{}
		if err := b.expect(game.ClientPlayerTeamLeaveTeamMessageId, &teampb.LeaveTeamRequest{ExpectedTeamId: tid}, leaveB, 0); err != nil {
			fail("X2-b-leave", "%v", err)
		}
		if leaveB.GetTeam().GetTeamId() != 0 {
			fail("X2-b-leave", "B leaving was accepted but view team_id=%d", leaveB.GetTeam().GetTeamId())
		}
		crossBattle, err := teamSmokeTeamBattle(a, tid, sc.BattleConfigId, []*teamSmokeBot{a, c})
		if err != nil {
			fail("X2-team-battle", "%v", err)
		}
		zap.L().Info("[team-smoke] X2: cross-zone member joined, did not follow, and fought with A",
			zap.Uint64("battle_id", crossBattle))
	}

	// ---- S9:解散 ----
	final, err := a.myTeam()
	if err != nil {
		fail("S9-read", "%v", err)
	}
	type disbandWaiter struct {
		bot  *teamSmokeBot
		mark int
	}
	var waiters []disbandWaiter
	for _, member := range final.GetMembers() {
		if member.GetPlayerId() == a.gc.PlayerId {
			continue
		}
		bot, ok := botByPlayer[member.GetPlayerId()]
		if !ok {
			fail("S9-read", "Team %d contains member %d who is not one of these smoke-test accounts", tid, member.GetPlayerId())
		}
		waiters = append(waiters, disbandWaiter{bot: bot, mark: bot.mark()})
	}
	disbandResp := &teampb.TeamResponse{}
	if err := a.expect(game.ClientPlayerTeamDisbandTeamMessageId, &teampb.DisbandTeamRequest{ExpectedTeamId: tid}, disbandResp, 0); err != nil {
		fail("S9-disband", "%v", err)
	}
	if disbandResp.GetTeam().GetTeamId() != 0 {
		fail("S9-disband", "Disband was accepted but A view team_id=%d", disbandResp.GetTeam().GetTeamId())
	}
	for _, w := range waiters {
		if _, err := w.bot.waitSnapshot(w.mark, teamSmokePushTimeout, w.bot.name+" DISBANDED", func(s *teampb.TeamSnapshotS2C) bool {
			return s.GetReason() == teampb.TeamChangeReason_TEAM_CHANGE_REASON_DISBANDED && s.GetTeam().GetTeamId() == 0
		}); err != nil {
			fail("S9-disband-push", "%v", err)
		}
	}

	playerC := uint64(0)
	if c != nil {
		playerC = c.gc.PlayerId
	}
	zap.L().Info(fmt.Sprintf("TEAM_SMOKE_OK team_id=%d zone_a=%d player_a=%d player_b=%d player_d=%d player_c=%d",
		tid, sc.ZoneA, a.gc.PlayerId, b.gc.PlayerId, d.gc.PlayerId, playerC),
		zap.Bool("cross_zone", sc.CrossZone), zap.Bool("expect_cross_zone_allowed", sc.ExpectCrossZoneAllowed))
	cleanup()
	_ = zap.L().Sync()
}

// teamSmokeLogin 走完 AssignGate → 连接 → 登录 → 进场,并挂上本场景自己的 RecvLoop 回调。
// 与 guildSmokeLogin 同形;不走 prepareBehaviorClient:它的回调不认领组队回包,也不留底推送。
func teamSmokeLogin(cfg *config.Config, name, account string, stats *metrics.Stats) (*teamSmokeBot, error) {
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

	bot := &teamSmokeBot{
		name:    name,
		account: account,
		zone:    cfg.ZoneID,
		gate:    host + ":" + portStr,
		gc:      gc,
		player:  gameobject.NewPlayer(gc.PlayerId),
		stats:   stats,
		caller:  newSmokeCaller(gc, stats, account, teamSmokeRpcTimeout, errTeamSmokeTimeout),
	}
	gameobject.PlayerList.Set(gc.PlayerId, bot.player)
	go gc.RecvLoop(bot.onMessage)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), teamSmokeSceneReadyTimeout)
	defer waitCancel()
	if err := bot.player.WaitSceneReady(waitCtx); err != nil {
		gameobject.PlayerList.Delete(gc.PlayerId)
		gc.Close()
		return nil, fmt.Errorf("wait scene ready: %w", err)
	}
	return bot, nil
}

// onMessage:
//   - 组队请求与排队请求(JoinQueue / CancelQueue / GetQueueStatus)的回包(含信封拒绝)带请求号,由 GameClient
//     交给 caller,不会到这里;同号却 id = 0 的记一行后丢弃;
//   - 组队推送只留底,不再分发(本场景是唯一消费者);
//   - 换场景、战斗消息留底后仍交给通用分发,让 gameobject.Player 的场景信息等状态照常更新;
//   - gate 的 SendTipToClient 交给 caller 供快速失败。
func (b *teamSmokeBot) onMessage(client *pkg.GameClient, msg *base.MessageContent) {
	b.stats.MsgRecv()
	messageId := msg.GetMessageId()
	if teamSmokeIsTeamRequest(messageId) || teamSmokeIsQueueRequest(messageId) {
		smokeDropUncorrelatedReply(b.account, msg)
		return
	}
	if teamSmokeIsRecordedMessage(messageId) {
		b.mu.Lock()
		b.pushes = append(b.pushes, teamSmokePush{
			messageId:   messageId,
			envelopeTip: msg.GetErrorMessage().GetId(),
			body:        msg.GetSerializedMessage(),
		})
		b.mu.Unlock()
		if teamSmokeIsTeamPush(messageId) {
			return
		}
	}
	if messageId == game.SceneClientPlayerCommonSendTipToClientMessageId {
		b.caller.onGateTipMessage(msg)
	}
	handler.MessageBodyHandler(client, msg)
}

// pace 让出与上一个请求的最小间隔(teamSmokeRequestSpacing)。
func (b *teamSmokeBot) pace() {
	if wait := teamSmokeRequestSpacing - time.Since(b.lastRequestAt); wait > 0 {
		time.Sleep(wait)
	}
}

// send 经大厅连接发一个不关联回包的请求(id = 0)。只用于不等自己回包的请求:换场景(等的是 NotifyEnterScene 推送,
// id = 0 的回包按消息号留底只供 enterSceneRejection 诊断)与 team-follow-smoke 的移动上报(scene TCP 上的单向消息)。
// 要等回包的请求走 call / matchCall(按请求号认领);SetAutoBattle 只能走直连,见 finishBattleOn。
func (b *teamSmokeBot) send(messageId uint32, request proto.Message) error {
	b.pace()
	if err := b.gc.SendRequest(messageId, request); err != nil {
		return fmt.Errorf("send message_id=%d account=%s: %w", messageId, b.account, err)
	}
	b.lastRequestAt = time.Now()
	b.stats.MsgSent()
	return nil
}

// mark 返回当前留底推送的条数,作为"从这之后到达的推送"的扫描起点。必须在触发推送的动作之前调用。
func (b *teamSmokeBot) mark() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pushes)
}

// call 发一个组队 / 排队请求并只等它自己的回包(smokeCaller.call;排队请求经 matchCall 进来)。
// 返回的 envelopeTip 非 0 表示 gate / 路由服级拒绝(信封 error_message,body 为空),此时 response 未填充;
// 为 0 时 response 已解码。gate 推 kServiceUnavailable 或超时返回 error。
func (b *teamSmokeBot) call(messageId uint32, request, response proto.Message) (envelopeTip uint32, err error) {
	if request != nil && teamSmokeIsTeamRequest(messageId) {
		// 写请求的 UUID 绑定原意图。填在原消息上，重试复用；队伍读请求没有此字段。
		message := request.ProtoReflect()
		field := message.Descriptor().Fields().ByName("request_id")
		if message.IsValid() && field != nil && message.Get(field).String() == "" {
			message.Set(field, protoreflect.ValueOfString(chatSmokeRequestId()))
		}
	}
	b.pace()
	b.lastRequestAt = time.Now()
	return b.caller.call(messageId, request, response)
}

// rpc 发请求并返回业务 tip(响应体 error_message.id,0 = 受理)。
// 信封拒绝与超时一律 error:它们说明请求没到 team 业务逻辑,不能当成 team 给的码去断言。
func (b *teamSmokeBot) rpc(messageId uint32, request proto.Message, response teamSmokeResponse) (uint32, error) {
	envelopeTip, err := b.call(messageId, request, response)
	if err != nil {
		return 0, err
	}
	if envelopeTip != 0 {
		return 0, fmt.Errorf("rejected by the gate/router envelope message_id=%d account=%s tip=%d (the request never reached the team business logic: tip=%d usually means the router has no "+
			"TeamNodeService instance or match returned a gRPC error; other common causes are gate rate limiting (MessageLimiter has no exported team quota) or gate not recognizing the message id)",
			messageId, b.account, envelopeTip, tipTeamServiceUnavailable)
	}
	return response.GetErrorMessage().GetId(), nil
}

// matchCall 发一个排队请求(MatchService 的 JoinQueue / CancelQueue / GetQueueStatus)并只等它自己的回包。
// 信封拒绝与超时一律 error(超时包裹 errTeamSmokeTimeout);返回 nil 时 response 已解码,业务拒绝码由调用方读响应体。
//
// MatchService 按文件路由选项经路由服 / 直连 gRPC 到 match,不走 scene TCP:CancelQueue 的响应虽是 Empty,
// gate 照样回一个带请求号的包(路由服无条件回,直连经 rpc_reply_bridge 回显请求号),所以能用 call 等。
// scene TCP 路径上响应为 Empty 的方法是单向的,不能这样等(docs/handoff/client-rpc-callback-robot-handoff-20261019.md §4)。
func (b *teamSmokeBot) matchCall(messageId uint32, request, response proto.Message) error {
	envelopeTip, err := b.call(messageId, request, response)
	if err != nil {
		return err
	}
	if envelopeTip != 0 {
		return fmt.Errorf("message_id=%d account=%s rejected by the envelope tip=%d", messageId, b.account, envelopeTip)
	}
	return nil
}

// expect 发请求并断言业务 tip 等于 want。
func (b *teamSmokeBot) expect(messageId uint32, request proto.Message, response teamSmokeResponse, want uint32) error {
	got, err := b.rpc(messageId, request, response)
	if err != nil {
		return err
	}
	if got == want {
		return nil
	}
	if got == tipTeamHomeZoneUnknown {
		return fmt.Errorf("message_id=%d account=%s rejected: tip=%d (data_service has no home zone mapping for this character; "+
			"for an old account run tools/merge_zone -backfill-home-zone, or switch to a robot_ account that logs in for the first time)", messageId, b.account, got)
	}
	return fmt.Errorf("message_id=%d account=%s want tip=%d, got tip=%d parameters=%v",
		messageId, b.account, want, got, response.GetErrorMessage().GetParameters())
}

// myTeam 拉自己当前的队伍视图(无队时 team_id=0)。
func (b *teamSmokeBot) myTeam() (*teampb.TeamView, error) {
	resp := &teampb.TeamResponse{}
	if err := b.expect(game.ClientPlayerTeamGetMyTeamMessageId, &teampb.GetMyTeamRequest{}, resp, 0); err != nil {
		return nil, err
	}
	return resp.GetTeam(), nil
}

// leaveAnyTeam 把机器人带回"不在任何队伍":上一轮失败可能留下队伍或成员关系。
func (b *teamSmokeBot) leaveAnyTeam() error {
	for attempt := 0; attempt < 3; attempt++ {
		view, err := b.myTeam()
		if err != nil {
			return err
		}
		tid := view.GetTeamId()
		if tid == 0 {
			return nil
		}
		resp := &teampb.TeamResponse{}
		var tip uint32
		if view.GetLeaderId() == b.gc.PlayerId {
			tip, err = b.rpc(game.ClientPlayerTeamDisbandTeamMessageId, &teampb.DisbandTeamRequest{ExpectedTeamId: tid}, resp)
		} else {
			tip, err = b.rpc(game.ClientPlayerTeamLeaveTeamMessageId, &teampb.LeaveTeamRequest{ExpectedTeamId: tid}, resp)
		}
		if err != nil {
			return fmt.Errorf("leave leftover team %d: %w", tid, err)
		}
		if tip == tipTeamInMatch {
			return fmt.Errorf("the battle-start lock of leftover team %d is still held (tip=%d: the previous run died while starting a battle; the lock expires on its own within about 101s), rerun later", tid, tip)
		}
		if tip != 0 {
			return fmt.Errorf("leave leftover team %d: tip=%d parameters=%v", tid, tip, resp.GetErrorMessage().GetParameters())
		}
	}
	return errors.New("still in a team after 3 consecutive leave / disband attempts")
}

// switchScene 请求换到 configId 对应的地图,返回新场景的 scene_id。
//
// 换图消息核实(§I.5 S6 "待核实"):用客户端协议 SceneSceneClientPlayer.EnterScene(EnterSceneC2SRequest.scene_info.scene_config_id),
// 与 login_test_scenarios.go testSceneSwitch 同一条。链路:scene 的 SceneSceneClientPlayerHandler::EnterScene
// (cpp/nodes/scene/handler/rpc/player/player_scene_handler.cpp)→ SceneManager.EnterScene → RoutePlayerEvent →
// gate 同节点换图转发(commit cd918f4f8 的 gate_scene_route::ApplyRoute,LOGIN_NONE 也转发)→ scene HandleEnterScene
// → EnterSceneS2C。战斗在途时 scene 直接拒绝(kEnterSceneFailed)。
func (b *teamSmokeBot) switchScene(configId uint32) (uint64, error) {
	since := b.mark()
	if err := b.send(game.SceneSceneClientPlayerEnterSceneMessageId, &scene.EnterSceneC2SRequest{
		SceneInfo: &scene.SceneInfoComp{SceneConfigId: configId},
	}); err != nil {
		return 0, err
	}
	entered, err := b.waitEnterScene(since, teamSmokeFollowTimeout, func(s *scene.EnterSceneS2C) bool {
		return s.GetSceneInfo().GetSceneConfigId() == configId
	})
	if err != nil {
		if tip := b.enterSceneRejection(since); tip != 0 {
			return 0, fmt.Errorf("%s switching map to scene_config_id=%d rejected tip=%d (battle in progress / bad parameters / SceneManager not found)", b.name, configId, tip)
		}
		return 0, fmt.Errorf("%s switching map to scene_config_id=%d: %w", b.name, configId, err)
	}
	return entered.GetSceneInfo().GetSceneId(), nil
}

// enterSceneRejection 返回 since 之后 EnterSceneC2S 回包里的拒绝码(信封或响应体),0 = 没有拒绝。只用于诊断。
func (b *teamSmokeBot) enterSceneRejection(since int) uint32 {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.pushes[min(since, len(b.pushes)):] {
		if p.messageId != game.SceneSceneClientPlayerEnterSceneMessageId {
			continue
		}
		if p.envelopeTip != 0 {
			return p.envelopeTip
		}
		var resp scene.EnterSceneC2SResponse
		if err := proto.Unmarshal(p.body, &resp); err == nil && resp.GetErrorMessage().GetId() != 0 {
			return resp.GetErrorMessage().GetId()
		}
	}
	return 0
}

// networkProbe 保证本机器人持有未临近过期的地域探测结果,返回 JoinQueue 要带的计划号。
func (b *teamSmokeBot) networkProbe() (string, error) {
	return ensureNetworkProbe(b.gc, b.stats, b.account)
}

// teamSmokeEnsureNetworkProbes 让 bots 都持有可用的地域探测结果。整队开局读的是每名成员自己存在服务端的结果,
// StartTeamMatch 请求里不带计划号,所以发起之前全员都要探测过;缺一个,整单在服务端以内部错误失败。
func teamSmokeEnsureNetworkProbes(bots ...*teamSmokeBot) error {
	for _, bot := range bots {
		if _, err := bot.networkProbe(); err != nil {
			return fmt.Errorf("%s: %w", bot.name, err)
		}
	}
	return nil
}

// startSoloBattle 让本机器人单人 PVE(PVE_SOLO)开战,返回扫描起点与对局 id;不开自动战斗。
// 上一场结算落地前 battle:lock 仍在,JoinQueue 会被拒(过渡态):在 teamSmokeSettleTimeout 内重试,
// 重试是同一次开战意图,复用同一份请求(request_id 不变);被拒的那几次服务端没有留下意图。
func (b *teamSmokeBot) startSoloBattle(battleConfigId, zoneId uint32) (int, uint64, error) {
	planId, err := b.networkProbe()
	if err != nil {
		return 0, 0, fmt.Errorf("%s: %w", b.name, err)
	}
	request := &match.JoinQueueRequest{
		PlayerId:       b.gc.PlayerId,
		Mode:           match.MatchMode_MATCH_MODE_PVE_SOLO,
		BattleConfigId: battleConfigId,
		ZoneId:         zoneId,
		RequestId:      chatSmokeRequestId(),
		NetworkPlanId:  planId,
	}
	deadline := time.Now().Add(teamSmokeSettleTimeout)
	for {
		// mark 必须在发 JoinQueue 之前:受理后的 BattleAssigned / BattleStart 推送可能先于回包到达。
		since := b.mark()
		resp := &match.JoinQueueResponse{}
		if err := b.matchCall(game.MatchServiceJoinQueueMessageId, request, resp); err != nil {
			return 0, 0, fmt.Errorf("%s JoinQueue(PVE_SOLO): %w", b.name, err)
		}
		if resp.GetErrorCode() == 0 && resp.GetErrorMessage().GetId() == 0 {
			start, err := b.waitBattleStart(since)
			if err != nil {
				return 0, 0, err
			}
			return since, start.GetBattleId(), nil
		}
		if !time.Now().Before(deadline) {
			return 0, 0, fmt.Errorf("%s JoinQueue(PVE_SOLO) kept being rejected for %s error_code=%d tip=%d",
				b.name, teamSmokeSettleTimeout, resp.GetErrorCode(), resp.GetErrorMessage().GetId())
		}
		zap.L().Info("[team-smoke] solo JoinQueue rejected, retrying (previous battle may still be settling)",
			zap.String("bot", b.name), zap.Uint32("error_code", resp.GetErrorCode()), zap.Uint32("tip", resp.GetErrorMessage().GetId()))
		time.Sleep(teamSmokeSettleRetryInterval)
	}
}

// connectBattle 对 since 之后开始的对局 battleId 建战斗直连,返回的直连由调用方 Close。
//
// 直连是唯一战斗通路(turn-based §22 D73):落点分配按 battle_id 从 since 起的留底里找(先于 BattleStart
// 经大厅下发,D70),必须是参战票据。开战后就要立刻调用:回合按 kRoundDurationMs(6s)超时、由 battle
// 替未出招者填默认普攻结算,而回合结算只走直连(D68),没有活直连的那几回合直接丢弃 —— 拖得越久,
// 丢的回合越多;单人 PVE 甚至可能在直连建起来之前打完,房间销毁后握手会被拒(同 battle-smoke A 的
// "开战即直连")。
func (b *teamSmokeBot) connectBattle(since int, battleId uint64) (*battleDirectConn, error) {
	assigned, err := teamSmokeWaitPush(b, since, game.BattleClientPlayerNotifyBattleAssignedMessageId, teamSmokePushTimeout,
		func() *battle.BattleAssignedS2C { return &battle.BattleAssignedS2C{} },
		func(a *battle.BattleAssignedS2C) bool { return a.GetBattleId() == battleId })
	if err != nil {
		return nil, fmt.Errorf("%s waiting for BattleAssigned of battle_id=%d: %w", b.name, battleId, err)
	}
	if assigned.GetRole() != battle.EBattleTicketRole_BATTLE_TICKET_ROLE_PARTICIPANT {
		return nil, fmt.Errorf("%s BattleAssigned of battle_id=%d has role=%s, want a participant ticket", b.name, battleId, assigned.GetRole())
	}
	// stats 传 nil:onMessage 自己计 MsgRecv,避免重复计数。直连推送经 onMessage 并入同一份 pushes。
	direct, err := dialBattleDirect(b.account, b.gc.PlayerId, assigned, nil, b.onMessage)
	if err != nil {
		return nil, fmt.Errorf("%s direct connection to battle_id=%d: %w", b.name, battleId, err)
	}
	return direct, nil
}

// finishBattleOn 在 connectBattle 建好的直连上开自动战斗,等同一 battle_id 的终局,返回回合结算条数。
// 不关直连(归调用方)。
//
// 回合结算只走直连(D68),开战到直连就绪之间超时结算的回合不会补发,所以只统计直连就绪之后的回合。
// 终局包无论来自直连还是 scene 结算后的大厅推送,都落进同一份 pushes。
func (b *teamSmokeBot) finishBattleOn(direct *battleDirectConn, since int, battleId uint64) (int, error) {
	// 直连有独立的消息号限速,不走大厅连接的 pace。
	if err := direct.Send(game.BattleClientPlayerSetAutoBattleMessageId, &battle.SetAutoBattleRequest{
		BattleId: battleId,
		Enabled:  true,
	}); err != nil {
		return 0, fmt.Errorf("%s sending SetAutoBattle(battle_id=%d) over the direct connection: %w", b.name, battleId, err)
	}
	b.stats.MsgSent()
	if _, err := teamSmokeWaitPush(b, since, game.BattleClientPlayerNotifyBattleEndMessageId, teamSmokeBattleEndTimeout,
		func() *battle.BattleEndS2C { return &battle.BattleEndS2C{} },
		// 按 battle_id 过滤:登录补推的上一局结算、上一场的终局都不算(同 Player.SignalBattleEnd 的口径)。
		func(e *battle.BattleEndS2C) bool { return e.GetBattleId() == battleId }); err != nil {
		return 0, fmt.Errorf("%s waiting for BattleEnd of battle_id=%d: %w", b.name, battleId, err)
	}
	turns := b.countTurnResults(since, battleId)
	zap.L().Info("[team-smoke] battle direct-connect delivery",
		zap.String("bot", b.name), zap.Uint64("battle_id", battleId), zap.String("counts", direct.summary()))
	if turns < 1 {
		return turns, fmt.Errorf("%s in battle_id=%d received %d turn results, want >= 1", b.name, battleId, turns)
	}
	return turns, nil
}

// countTurnResults 统计 since 之后属于 battleId 的回合结算推送条数(不等待)。
func (b *teamSmokeBot) countTurnResults(since int, battleId uint64) int {
	b.mu.Lock()
	batch := append([]teamSmokePush(nil), b.pushes[min(since, len(b.pushes)):]...)
	b.mu.Unlock()
	count := 0
	for _, p := range batch {
		if p.messageId != game.BattleClientPlayerNotifyTurnResultMessageId {
			continue
		}
		var result battle.TurnResultS2C
		if err := proto.Unmarshal(p.body, &result); err == nil && result.GetBattleId() == battleId {
			count++
		}
	}
	return count
}

func (b *teamSmokeBot) waitSnapshot(since int, timeout time.Duration, what string, pred func(*teampb.TeamSnapshotS2C) bool) (*teampb.TeamSnapshotS2C, error) {
	snapshot, err := teamSmokeWaitPush(b, since, game.ClientPlayerTeamNotifyTeamSnapshotMessageId, timeout,
		func() *teampb.TeamSnapshotS2C { return &teampb.TeamSnapshotS2C{} }, pred)
	if err != nil {
		return nil, fmt.Errorf("waiting for NotifyTeamSnapshot (%s): %w", what, err)
	}
	return snapshot, nil
}

func (b *teamSmokeBot) waitTeamEvent(since int, what string, pred func(*teampb.TeamEventS2C) bool) (*teampb.TeamEventS2C, error) {
	event, err := teamSmokeWaitPush(b, since, game.ClientPlayerTeamNotifyTeamEventMessageId, teamSmokePushTimeout,
		func() *teampb.TeamEventS2C { return &teampb.TeamEventS2C{} }, pred)
	if err != nil {
		return nil, fmt.Errorf("waiting for NotifyTeamEvent (%s): %w", what, err)
	}
	return event, nil
}

func (b *teamSmokeBot) waitEnterScene(since int, timeout time.Duration, pred func(*scene.EnterSceneS2C) bool) (*scene.EnterSceneS2C, error) {
	return teamSmokeWaitPush(b, since, game.SceneSceneClientPlayerNotifyEnterSceneMessageId, timeout,
		func() *scene.EnterSceneS2C { return &scene.EnterSceneS2C{} }, pred)
}

func (b *teamSmokeBot) waitBattleStart(since int) (*battle.BattleStartS2C, error) {
	start, err := teamSmokeWaitPush(b, since, game.BattleClientPlayerNotifyBattleStartMessageId, teamSmokeBattleStartTimeout,
		func() *battle.BattleStartS2C { return &battle.BattleStartS2C{} },
		func(s *battle.BattleStartS2C) bool { return s.GetBattleId() != 0 })
	if err != nil {
		return nil, fmt.Errorf("%s waiting for BattleStart: %w", b.name, err)
	}
	return start, nil
}

// teamSmokeWaitPush 从下标 since 起按到达顺序扫描 bot 的留底推送,返回第一条消息号为 messageId 且满足 pred
// (nil = 任意)的推送;信封拒绝直接返回 error。超时返回包裹 errTeamSmokeTimeout 的 error。
// 只用于等推送(id = 0):请求的回包带请求号、不进留底,要等回包走 call / matchCall。
func teamSmokeWaitPush[T proto.Message](bot *teamSmokeBot, since int, messageId uint32, timeout time.Duration,
	newMsg func() T, pred func(T) bool) (T, error) {
	var zero T
	next := since
	unmatched := 0
	var lastUnmatched T
	deadline := time.Now().Add(timeout)
	for {
		bot.mu.Lock()
		if next > len(bot.pushes) {
			next = len(bot.pushes)
		}
		batch := append([]teamSmokePush(nil), bot.pushes[next:]...)
		bot.mu.Unlock()
		next += len(batch)

		for _, p := range batch {
			if p.messageId != messageId {
				continue
			}
			if p.envelopeTip != 0 {
				return zero, fmt.Errorf("message_id=%d account=%s rejected by the envelope tip=%d", messageId, bot.account, p.envelopeTip)
			}
			msg := newMsg()
			if err := proto.Unmarshal(p.body, msg); err != nil {
				return zero, fmt.Errorf("decode message_id=%d account=%s: %w", messageId, bot.account, err)
			}
			if pred == nil || pred(msg) {
				return msg, nil
			}
			unmatched, lastUnmatched = unmatched+1, msg
		}
		if !time.Now().Before(deadline) {
			return zero, fmt.Errorf("message_id=%d account=%s %w(%s); %s", messageId, bot.account, errTeamSmokeTimeout, timeout,
				teamSmokeUnmatchedPushes(unmatched, lastUnmatched))
		}
		time.Sleep(teamSmokePollInterval)
	}
}

// teamSmokeUnmatchedPushes 写进等推送超时的报错:等的这个消息号到了几条、最后一条的内容。
// 「一条都没到」查下发链路,「到了但内容没对上」查内容,两种红不必再靠重跑去分
// (2026-12-18 组队凑人冒烟的 P2 红在等 MATCH_QUEUED,当时的日志分不出是哪一种)。
func teamSmokeUnmatchedPushes(count int, last proto.Message) string {
	if count == 0 {
		return "no push with this message id arrived"
	}
	return fmt.Sprintf("%d push(es) with this message id arrived but did not match, the last one: {%v}", count, last)
}

// teamSmokeStartTeamMatch 队长发起整队开战直到受理,返回受理回包里的视图。
// 上一场结算落地前队员仍持 battle:lock(TeamMemberInBattle)、上一场的 ready 票据未清(TeamMemberNotReady)
// 都是有界过渡态:在 teamSmokeSettleTimeout 内重试;其它拒绝码立即失败。被拒时服务端不加锁,重试没有副作用。
// request_id 必填(规范 UUID,否则 kInvalidParameter),一次发起一个,重试复用同一份请求。
func teamSmokeStartTeamMatch(leader *teamSmokeBot, tid uint64, battleConfigId uint32) (*teampb.TeamView, error) {
	deadline := time.Now().Add(teamSmokeSettleTimeout)
	request := &teampb.StartTeamMatchRequest{BattleConfigId: battleConfigId, ExpectedTeamId: tid, RequestId: chatSmokeRequestId()}
	for {
		resp := &teampb.TeamResponse{}
		tip, err := leader.rpc(game.ClientPlayerTeamStartTeamMatchMessageId, request, resp)
		if err != nil {
			return nil, err
		}
		if tip == 0 {
			return resp.GetTeam(), nil
		}
		transient := tip == tipTeamMemberInBattle || tip == tipTeamMemberNotReady
		if !transient || !time.Now().Before(deadline) {
			return nil, fmt.Errorf("StartTeamMatch(battle_config_id=%d) rejected tip=%d parameters=%v",
				battleConfigId, tip, resp.GetErrorMessage().GetParameters())
		}
		zap.L().Info("[team-smoke] StartTeamMatch hit a settling member, retrying",
			zap.Uint32("tip", tip), zap.Strings("parameters", resp.GetErrorMessage().GetParameters()))
		time.Sleep(teamSmokeSettleRetryInterval)
	}
}

// teamSmokeExpectMemberInBattle 断言队长开战被拒且码为 TeamMemberInBattle、parameters[0] 是 inBattle。
// 若先撞到的是另一名队员(上一场结算尚未落地),在 teamSmokeSettleTimeout 内重试。
func teamSmokeExpectMemberInBattle(leader *teamSmokeBot, tid uint64, battleConfigId uint32, inBattle uint64) error {
	want := strconv.FormatUint(inBattle, 10)
	deadline := time.Now().Add(teamSmokeSettleTimeout)
	request := &teampb.StartTeamMatchRequest{BattleConfigId: battleConfigId, ExpectedTeamId: tid, RequestId: chatSmokeRequestId()}
	for {
		resp := &teampb.TeamResponse{}
		tip, err := leader.rpc(game.ClientPlayerTeamStartTeamMatchMessageId, request, resp)
		if err != nil {
			return err
		}
		params := resp.GetErrorMessage().GetParameters()
		if tip == 0 {
			return fmt.Errorf("player %s is in battle, yet StartTeamMatch was accepted (match_state=%s)", want, resp.GetTeam().GetMatchState())
		}
		if tip == tipTeamMemberInBattle && len(params) > 0 && params[0] == want {
			return nil
		}
		settling := tip == tipTeamMemberInBattle || tip == tipTeamMemberNotReady
		if !settling || !time.Now().Before(deadline) {
			return fmt.Errorf("want tip=%d parameters[0]=%s, got tip=%d parameters=%v", tipTeamMemberInBattle, want, tip, params)
		}
		time.Sleep(teamSmokeSettleRetryInterval)
	}
}

// teamSmokeTeamBattle 队长整队开战:队长以回包 STARTING 为准,其余队员等 MATCH_STARTED;全员等同一 battle_id 的
// BattleStart、自动战斗到终局,最后全员(含队长)等 MATCH_ENDED。fighters 必须恰好是当前队伍全员(队长在内)。返回 battle_id。
func teamSmokeTeamBattle(leader *teamSmokeBot, tid uint64, battleConfigId uint32, fighters []*teamSmokeBot) (uint64, error) {
	if err := teamSmokeEnsureNetworkProbes(fighters...); err != nil {
		return 0, err
	}
	marks := make([]int, len(fighters))
	for i, fighter := range fighters {
		marks[i] = fighter.mark()
	}
	view, err := teamSmokeStartTeamMatch(leader, tid, battleConfigId)
	if err != nil {
		return 0, err
	}
	if view.GetMatchState() != teampb.TeamMatchState_TEAM_MATCH_STATE_STARTING {
		return 0, fmt.Errorf("StartTeamMatch accepted but match_state=%s, want STARTING", view.GetMatchState())
	}
	for i, fighter := range fighters {
		// 发起人不收 MATCH_STARTED:服务端不给 RPC 调用者推快照(go/match/internal/team/notify.go pushCommit),
		// 他的回包就是同一次加锁提交构建的视图,上面已断言 STARTING。
		if fighter == leader {
			continue
		}
		if _, err := fighter.waitSnapshot(marks[i], teamSmokePushTimeout, fighter.name+" MATCH_STARTED", func(s *teampb.TeamSnapshotS2C) bool {
			return s.GetReason() == teampb.TeamChangeReason_TEAM_CHANGE_REASON_MATCH_STARTED && s.GetTeam().GetTeamId() == tid
		}); err != nil {
			return 0, err
		}
	}

	// 每人一个 goroutine 跑"等开战 → 建直连 → 直连上自动战斗 → 等终局";goroutine 内只驱动自己那个机器人。
	type fightResult struct {
		battleId uint64
		turns    int
		err      error
	}
	results := make([]fightResult, len(fighters))
	var wg sync.WaitGroup
	for i, fighter := range fighters {
		wg.Add(1)
		go func(idx int, bot *teamSmokeBot) {
			defer wg.Done()
			start, err := bot.waitBattleStart(marks[idx])
			if err != nil {
				results[idx].err = err
				return
			}
			results[idx].battleId = start.GetBattleId()
			direct, err := bot.connectBattle(marks[idx], start.GetBattleId())
			if err != nil {
				results[idx].err = err
				return
			}
			defer direct.Close()
			results[idx].turns, results[idx].err = bot.finishBattleOn(direct, marks[idx], start.GetBattleId())
		}(i, fighter)
	}
	wg.Wait()

	battleId := uint64(0)
	for i, result := range results {
		if result.err != nil {
			return 0, result.err
		}
		if i == 0 {
			battleId = result.battleId
			continue
		}
		if result.battleId != battleId {
			return 0, fmt.Errorf("%s battle_id=%d differs from %s battle_id=%d: the team did not enter the same battle", fighters[i].name, result.battleId, fighters[0].name, battleId)
		}
	}

	for i, fighter := range fighters {
		ended, err := fighter.waitSnapshot(marks[i], teamSmokePushTimeout, fighter.name+" MATCH_ENDED/FAILED", func(s *teampb.TeamSnapshotS2C) bool {
			reason := s.GetReason()
			return s.GetTeam().GetTeamId() == tid && (reason == teampb.TeamChangeReason_TEAM_CHANGE_REASON_MATCH_ENDED ||
				reason == teampb.TeamChangeReason_TEAM_CHANGE_REASON_MATCH_FAILED)
		})
		if err != nil {
			return 0, err
		}
		if ended.GetReason() != teampb.TeamChangeReason_TEAM_CHANGE_REASON_MATCH_ENDED {
			return 0, fmt.Errorf("%s received %s tip=%d parameters=%v, want MATCH_ENDED", fighter.name, ended.GetReason(),
				ended.GetTip().GetId(), ended.GetTip().GetParameters())
		}
	}
	return battleId, nil
}

// ---------------------------------------------------------------------------
// 纯函数
// ---------------------------------------------------------------------------

// teamSmokeIsTeamRequest:12 个组队请求 RPC。它们的回包经 smokeCaller 按请求号认领;onMessage 只拦下同号却 id = 0 的。
func teamSmokeIsTeamRequest(messageId uint32) bool {
	switch messageId {
	case game.ClientPlayerTeamCreateTeamMessageId,
		game.ClientPlayerTeamGetMyTeamMessageId,
		game.ClientPlayerTeamApplyJoinTeamMessageId,
		game.ClientPlayerTeamHandleApplicationMessageId,
		game.ClientPlayerTeamInviteToTeamMessageId,
		game.ClientPlayerTeamRespondInviteMessageId,
		game.ClientPlayerTeamListMyInvitesMessageId,
		game.ClientPlayerTeamLeaveTeamMessageId,
		game.ClientPlayerTeamKickMemberMessageId,
		game.ClientPlayerTeamTransferLeaderMessageId,
		game.ClientPlayerTeamDisbandTeamMessageId,
		game.ClientPlayerTeamStartTeamMatchMessageId:
		return true
	}
	return false
}

// teamSmokeIsTeamPush:3 个组队推送。
func teamSmokeIsTeamPush(messageId uint32) bool {
	switch messageId {
	case game.ClientPlayerTeamNotifyTeamSnapshotMessageId,
		game.ClientPlayerTeamNotifyTeamInviteMessageId,
		game.ClientPlayerTeamNotifyTeamEventMessageId:
		return true
	}
	return false
}

// teamSmokeIsQueueRequest:经 matchCall 发的 3 个排队 RPC(startSoloBattle 与 team_backfill_smoke_scenario.go 用)。
// 它们的回包经 smokeCaller 按请求号认领;onMessage 只拦下同号却 id = 0 的。
func teamSmokeIsQueueRequest(messageId uint32) bool {
	switch messageId {
	case game.MatchServiceJoinQueueMessageId,
		game.MatchServiceCancelQueueMessageId,
		game.MatchServiceGetQueueStatusMessageId:
		return true
	}
	return false
}

// teamSmokeIsRecordedMessage:需要按到达顺序留底的消息(组队推送 + 换场景 + 战斗)。
// EnterSceneC2S 的回包随 send 以 id = 0 回来,留底只供 enterSceneRejection 诊断;
// 战斗里的 NotifyBattleAssigned 是 connectBattle 按 battle_id 找直连落点用的。
func teamSmokeIsRecordedMessage(messageId uint32) bool {
	if teamSmokeIsTeamPush(messageId) {
		return true
	}
	switch messageId {
	case game.SceneSceneClientPlayerNotifyEnterSceneMessageId,
		game.SceneSceneClientPlayerEnterSceneMessageId,
		game.BattleClientPlayerNotifyBattleAssignedMessageId,
		game.BattleClientPlayerNotifyBattleStartMessageId,
		game.BattleClientPlayerNotifyTurnResultMessageId,
		game.BattleClientPlayerNotifyBattleEndMessageId:
		return true
	}
	return false
}

// teamSmokeMemberOf 返回视图里 playerId 的成员条目与出现次数(成员集合语义,出现 2 次即服务端缺陷)。
func teamSmokeMemberOf(view *teampb.TeamView, playerId uint64) (*teampb.TeamMemberView, int) {
	var found *teampb.TeamMemberView
	count := 0
	for _, member := range view.GetMembers() {
		if member.GetPlayerId() == playerId {
			found = member
			count++
		}
	}
	return found, count
}

func teamSmokeHasApplication(view *teampb.TeamView, playerId uint64) bool {
	for _, application := range view.GetApplications() {
		if application.GetPlayer().GetPlayerId() == playerId {
			return true
		}
	}
	return false
}

func teamSmokeHasPendingInvite(view *teampb.TeamView, playerId uint64) bool {
	for _, invite := range view.GetPendingInvites() {
		if invite.GetInvitee().GetPlayerId() == playerId {
			return true
		}
	}
	return false
}

func teamSmokeHasIncomingInvite(resp *teampb.ListMyInvitesResponse, tid uint64) bool {
	for _, invite := range resp.GetInvites() {
		if invite.GetTeamId() == tid {
			return true
		}
	}
	return false
}

// teamSmokePickSceneConfig 按配置顺序返回第一个不在 excluded 里的地图配置 id;没有返回 0。
// S6 要排除 A、B 两人的当前地图:若 B 已经在目标图,A 换过去不会触发 B 的进场,跟随断言就失真。
func teamSmokePickSceneConfig(candidates []uint32, excluded ...uint32) uint32 {
	for _, candidate := range candidates {
		skip := false
		for _, e := range excluded {
			if candidate == e {
				skip = true
				break
			}
		}
		if !skip {
			return candidate
		}
	}
	return 0
}
