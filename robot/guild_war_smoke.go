package main

// guild-smoke 的帮战段(玩法 docs/planning/guild-play-v2.md,参战资格与名单 guild-play-v2-implementation-plan.md「参战名单规则」):
// 两名帮主 A、B 在 zone_a 各带一个帮,走一遍 约战 → 点选 → 挂牌直打 → 结算 → 江湖恩怨录。
// 由 RunGuildSmoke 在活动段之后调用(guild_smoke.war=true),账号见 90-consistency Y-09。
//
// 步骤:
//
//	W0. 两人登录进场,撤掉遗留申请、离开任何帮会,各建一个帮;都收起挂牌、关掉免战;用 GM 升到参战等级;
//	W1. A 读帮战总览 → 三座灵脉,没有约战;
//	W2. A 给 B 的帮下战书 → 待应战,B 的总览上是同一张;B 应战 → 生效;
//	W3. A 点选 B → 帮号、帮名对得上,而且点得动(刚升的等级要等存盘之后 guild 才读得到,没到就隔几秒再问);
//	W4. B 没挂牌时 A 在界面上点他 → kGuildWarTargetOffline;B 挂牌后再点 → 开局;两人自动打完;
//	W5. 轮询战报到结算 → 打法、胜负对得上,有约战加成、收益不递减,胜方拿到帮贡;两帮的总览里都有这一局,约战比分跟着变;
//	W6. A 读江湖恩怨录 → 受理;
//	收尾:两人各自解散帮会。
//
// 为什么要有这一段:2026-12-24 查出帮战有七条语句会被业务连接池整句拒掉,两个帮之间的结算、下战书都做不成,
// 而冒烟从没调过帮战接口,门禁一直看不见(docs/design/smoke-only-defect-gates.md 第七轮)。
//
// 可重复性:帮会每次新建,约战、比分和收益递减都跟着帮走或被约战豁免,同一天可以反复跑。
// 上一轮停在战斗中途会留下 battle:lock,对局结算后释放,等一等再跑即可。
//
// 前置(在 guild_smoke.yaml 头注释的基础上):guild 配了 MatchRpc、Activity.TrialResult.Enabled=true(帮战的结果走同一个消费组);
// scene 为 dev 运行模式、GM 客户端消息放行;战斗公网端口从 robot 所在机器可达(同历练段)。

import (
	"fmt"
	"os"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"proto/battle"
	guildpb "proto/guild"
	matchpb "proto/match"
	"proto/scene"
	"robot/config"
	"robot/generated/pb/game"
	"robot/metrics"

	tiptable "shared/generated/pb/table"
)

const (
	// warSmokeLevel 恰好是参战门槛 GuildWarRule.min_level。写死的理由同 guildSmokeLevel1MaxOfficers。
	warSmokeLevel uint32 = 15
	// warSmokeLeylines 是一个区的灵脉座数。
	warSmokeLeylines = 3
)

var tipGuildWarTargetOffline = uint32(tiptable.GuildError_kGuildWarTargetOffline)

// runGuildWarSmoke 任一步失败直接以退出码 1 结束进程(与 RunGuildSmoke 同一约定)。
func runGuildWarSmoke(cfg *config.Config, stats *metrics.Stats) {
	sc := cfg.GuildSmoke
	var bots []*guildSmokeBot
	cleanup := func() {
		for _, bot := range bots {
			actLogout(bot)
		}
	}
	fail := func(step, format string, args ...any) {
		zap.L().Error(fmt.Sprintf("GUILD_SMOKE_WAR_FAIL step=%s reason=%s", step, fmt.Sprintf(format, args...)))
		cleanup()
		_ = zap.L().Sync()
		os.Exit(1)
	}

	// ---- W0 ----
	zoneCfg := *cfg
	zoneCfg.ZoneID = sc.ZoneA
	var guilds []*guildpb.GuildInfo
	for _, account := range sc.WarAccounts {
		bot, err := guildSmokeLogin(&zoneCfg, account, stats)
		if err != nil {
			fail("W0-login", "account=%s zone=%d err=%v", account, sc.ZoneA, err)
		}
		bots = append(bots, bot)
		guilds = append(guilds, warSmokePrepare(bot, fail))
	}
	a, b := bots[0], bots[1]
	guildA, guildB := guilds[0], guilds[1]

	// ---- W1 ----
	overview := warSmokeOverview(a, fail, "W1")
	if len(overview.GetLeylines()) != warSmokeLeylines || overview.GetActiveFeud() != nil {
		fail("W1", "A sees %d leylines and active feud %v, expected %d leylines and no feud for a new guild",
			len(overview.GetLeylines()), overview.GetActiveFeud(), warSmokeLeylines)
	}

	// ---- W2 ----
	issued := &guildpb.IssueGuildWarFeudResponse{}
	if err := a.expect(game.GuildServiceIssueGuildWarFeudMessageId,
		&guildpb.IssueGuildWarFeudRequest{TargetGuildId: guildB.GetGuildId()}, issued, 0); err != nil {
		fail("W2-issue", "%v", err)
	}
	feudID := issued.GetFeud().GetFeudId()
	pending := guildpb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_PENDING
	if received := warSmokeOverview(b, fail, "W2-received").GetActiveFeud(); feudID == 0 || received.GetFeudId() != feudID || received.GetStatus() != pending {
		fail("W2-received", "A issued feud %d, B sees feud %d in status %s, expected the same feud in %s", feudID, received.GetFeudId(), received.GetStatus(), pending)
	}
	accepted := &guildpb.RespondGuildWarFeudResponse{}
	if err := b.expect(game.GuildServiceRespondGuildWarFeudMessageId,
		&guildpb.RespondGuildWarFeudRequest{FeudId: feudID, Accept: true}, accepted, 0); err != nil {
		fail("W2-accept", "%v", err)
	}
	if got, want := accepted.GetFeud().GetStatus(), guildpb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE; got != want {
		fail("W2-accept", "Feud %d is %s after B accepted, expected %s", feudID, got, want)
	}

	// ---- W3 ----
	// 等级的来路与 chat-smoke 相同(scene 存盘 → data_service),所以等的上限也用它那一份。
	deadline := time.Now().Add(chatSmokeLevelPersistBudget)
	for {
		nearby := &guildpb.InspectFieldWarTargetsResponse{}
		if err := a.expect(game.GuildServiceInspectFieldWarTargetsMessageId,
			&guildpb.InspectFieldWarTargetsRequest{PlayerIds: []uint64{b.gc.PlayerId}}, nearby, 0); err != nil {
			fail("W3", "%v", err)
		}
		if len(nearby.GetTargets()) != 1 {
			fail("W3", "Inspecting one player returned %d targets", len(nearby.GetTargets()))
		}
		target := nearby.GetTargets()[0]
		if target.GetPlayerId() != b.gc.PlayerId || target.GetGuildId() != guildB.GetGuildId() || target.GetGuildName() != guildB.GetName() {
			fail("W3", "Inspecting B returned player %d of guild %d %q, expected %d of %d %q",
				target.GetPlayerId(), target.GetGuildId(), target.GetGuildName(), b.gc.PlayerId, guildB.GetGuildId(), guildB.GetName())
		}
		if target.GetCanAttackNow() {
			break
		}
		if !time.Now().Before(deadline) {
			fail("W3", "B still cannot be attacked %s after both reached level %d (peace=%t protect_until_ms=%d in_battle=%t); guild reads the level scene last saved, "+
				"so check the guild log for [GuildWar] level errors and the scene log for failed saves",
				chatSmokeLevelPersistBudget, warSmokeLevel, target.GetPeaceMode(), target.GetProtectUntilMs(), target.GetInBattle())
		}
		time.Sleep(chatSmokeLevelRetryGap)
	}

	// ---- W4 ----
	for _, bot := range bots {
		if _, err := ensureNetworkProbe(bot.gc, bot.stats, bot.account); err != nil {
			fail("W4-network-probe", "%v", err)
		}
	}
	challenge := &guildpb.StartGuildWarBattleRequest{
		TargetKind: guildpb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_LIVE_PLAYER, TargetPlayerId: b.gc.PlayerId,
	}
	if err := a.expect(game.GuildServiceStartGuildWarBattleMessageId, challenge,
		&guildpb.StartGuildWarBattleResponse{}, tipGuildWarTargetOffline); err != nil {
		fail("W4-not-open", "B has not opened a challenge, so nobody may start a battle with B from the panel: %v", err)
	}
	warSmokeSetStance(b, true, fail, "W4-open")
	started := &guildpb.StartGuildWarBattleResponse{}
	if err := a.expect(game.GuildServiceStartGuildWarBattleMessageId, challenge, started, 0); err != nil {
		fail("W4-start", "%v", err)
	}
	battleID := started.GetBattleId()
	panelPvp := guildpb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_PANEL_PVP
	if battleID == 0 || started.GetWarBattleKind() != panelPvp {
		fail("W4-start", "Started battle %d of kind %s, expected %s", battleID, started.GetWarBattleKind(), panelPvp)
	}
	outcome := actAutoBattle(bots, battleID, fail, "W4")

	// ---- W5 ----
	// 攻方是战斗里的 A 边:赢的一方拿得到帮贡;平局两边都不一定有,不断言。
	resultA := warSmokeAwaitSettled(a, battleID, fail)
	resultB := warSmokeAwaitSettled(b, battleID, fail)
	if resultA.GetWarBattleKind() != panelPvp || resultA.GetOutcome() != uint32(outcome) || !resultA.GetFeudBonus() || resultA.GetDiminishPercent() != 100 {
		fail("W5-result", "Battle %d settled as kind=%s outcome=%d feud_bonus=%t diminish_percent=%d, expected %s / %d / true / 100 (the first battles of a feud are never diminished)",
			battleID, resultA.GetWarBattleKind(), resultA.GetOutcome(), resultA.GetFeudBonus(), resultA.GetDiminishPercent(), panelPvp, uint32(outcome))
	}
	var winsA, winsB uint32
	switch outcome {
	case battle.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN:
		winsA = 1
	case battle.EBattleOutcome_BATTLE_OUTCOME_SIDE_B_WIN:
		winsB = 1
	}
	if (winsA == 1 && resultA.GetContributionGain() == 0) || (winsB == 1 && resultB.GetContributionGain() == 0) {
		fail("W5-reward", "Battle %d ended with %s but the winner gained no contribution (A=%d B=%d)",
			battleID, outcome, resultA.GetContributionGain(), resultB.GetContributionGain())
	}
	for _, bot := range bots {
		overview := warSmokeOverview(bot, fail, "W5-overview")
		if !warSmokeHasLog(overview.GetRecentLogs(), battleID) {
			fail("W5-overview", "%s sees %d recent battles without battle %d", bot.account, len(overview.GetRecentLogs()), battleID)
		}
		if feud := overview.GetActiveFeud(); feud.GetFeudId() != feudID || feud.GetIssuerWins() != winsA || feud.GetTargetWins() != winsB {
			fail("W5-overview", "%s sees feud %d with score %d:%d, expected feud %d with %d:%d after %s",
				bot.account, feud.GetFeudId(), feud.GetIssuerWins(), feud.GetTargetWins(), feudID, winsA, winsB, outcome)
		}
	}

	// ---- W6 ----
	if err := a.expect(game.MatchServiceListJianghuGrudgesMessageId,
		&matchpb.ListJianghuGrudgesRequest{}, &matchpb.ListJianghuGrudgesResponse{}, 0); err != nil {
		fail("W6", "%v", err)
	}

	// ---- 收尾 ----
	for _, bot := range bots {
		if err := bot.leaveAnyGuild(); err != nil {
			fail("cleanup", "account=%s: %v", bot.account, err)
		}
	}
	zap.L().Info(fmt.Sprintf("GUILD_SMOKE_WAR_OK guild_a=%d guild_b=%d battle_id=%d outcome=%s",
		guildA.GetGuildId(), guildB.GetGuildId(), battleID, outcome))
	cleanup()
	_ = zap.L().Sync()
}

// warSmokePrepare 把一名帮主带到干净的起点,返回他新建的帮。挂牌状态记在玩家身上、解散帮会清不掉,上一轮挂着的这里收起来。
func warSmokePrepare(bot *guildSmokeBot, fail econFail) *guildpb.GuildInfo {
	if err := bot.cancelAllApplications(); err != nil {
		fail("W0-prepare", "account=%s: %v", bot.account, err)
	}
	if err := bot.leaveAnyGuild(); err != nil {
		fail("W0-prepare", "account=%s: %v", bot.account, err)
	}
	created := &guildpb.CreateGuildResponse{}
	if err := bot.expect(game.GuildServiceCreateGuildMessageId,
		&guildpb.CreateGuildRequest{Name: "帮战测" + guildSmokeNonce()}, created, 0); err != nil {
		fail("W0-create", "%v", err)
	}
	if created.GetGuild().GetGuildId() == 0 {
		fail("W0-create", "Guild creation was accepted but the response contains no guild")
	}
	warSmokeSetStance(bot, false, fail, "W0-stance")
	panel, _, err := requestAttributePanel(bot.caller, game.SceneAttributeClientPlayerGmSetPlayerLevelMessageId,
		&scene.GmSetPlayerLevelRequest{Level: warSmokeLevel}, &scene.GmSetPlayerLevelResponse{})
	if err != nil {
		fail("W0-level", "account=%s GmSetPlayerLevel(%d): %v (scene must run in dev mode with GM client messages allowed)", bot.account, warSmokeLevel, err)
	}
	if panel.GetLevel() != warSmokeLevel {
		fail("W0-level", "account=%s is level %d after GmSetPlayerLevel(%d)", bot.account, panel.GetLevel(), warSmokeLevel)
	}
	return created.GetGuild()
}

// warSmokeSetStance 关掉免战,并挂上或收起「迎战」。
func warSmokeSetStance(bot *guildSmokeBot, openChallenge bool, fail econFail, step string) {
	resp := &guildpb.SetGuildWarStanceResponse{}
	if err := bot.expect(game.GuildServiceSetGuildWarStanceMessageId,
		&guildpb.SetGuildWarStanceRequest{SetPeaceMode: proto.Bool(false), SetOpenChallenge: proto.Bool(openChallenge)}, resp, 0); err != nil {
		fail(step, "%v", err)
	}
	if stance := resp.GetMyStance(); stance.GetPeaceMode() || stance.GetOpenChallenge() != openChallenge {
		fail(step, "%s has peace=%t open_challenge=%t after asking for false / %t", bot.account, stance.GetPeaceMode(), stance.GetOpenChallenge(), openChallenge)
	}
}

func warSmokeOverview(bot *guildSmokeBot, fail econFail, step string) *guildpb.GetGuildWarOverviewResponse {
	resp := &guildpb.GetGuildWarOverviewResponse{}
	if err := bot.expect(game.GuildServiceGetGuildWarOverviewMessageId, &guildpb.GetGuildWarOverviewRequest{}, resp, 0); err != nil {
		fail(step, "Reading the war overview: %v", err)
	}
	return resp
}

// warSmokeAwaitSettled 轮询 bot 的战报到这一局结算为止。结算与历练走同一条路(match-results → guild 消费组),等的上限也用它那一份。
func warSmokeAwaitSettled(bot *guildSmokeBot, battleID uint64, fail econFail) *guildpb.GetGuildWarBattleResultResponse {
	deadline := time.Now().Add(actTrialSettleTimeout)
	for {
		resp := &guildpb.GetGuildWarBattleResultResponse{}
		if err := bot.expect(game.GuildServiceGetGuildWarBattleResultMessageId,
			&guildpb.GetGuildWarBattleResultRequest{BattleId: battleID}, resp, 0); err != nil {
			fail("W5-settle", "%v", err)
		}
		if resp.GetSettled() {
			return resp
		}
		if !time.Now().Before(deadline) {
			fail("W5-settle", "Battle %d is still unsettled for %s %s after it ended; check the guild log for settlement errors of this battle and that consumer group guild-trial is running",
				battleID, bot.account, actTrialSettleTimeout)
		}
		time.Sleep(econSettlePoll)
	}
}

func warSmokeHasLog(logs []*guildpb.GuildWarRecentLogView, battleID uint64) bool {
	for _, entry := range logs {
		if entry.GetBattleId() == battleID {
			return entry.GetSelfParticipated()
		}
	}
	return false
}
