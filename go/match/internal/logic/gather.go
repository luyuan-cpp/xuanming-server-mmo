package logic

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"match/internal/authority"
	"match/internal/discovery"
	"match/internal/metrics"
	"match/internal/playercontract"
	"match/internal/puzzle"
	"match/internal/svc"

	battlepb "proto/battle"
	matchpb "proto/match"
	scenepb "proto/scene"
	smpb "proto/scene_manager"
	"shared/generated/tip"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// gather 各跳 RPC 的超时。
const (
	prepareBattleTimeout = 3 * time.Second
	createBattleTimeout  = 5 * time.Second
	rollbackTimeout      = 3 * time.Second
)

// kMaxBattleTeamSize 队伍上限 5(设计决策 D14,双侧强制):引擎 Initialize
// 同步校验每队 ≤ 5;match 侧组队人数上限按 min(配置值, 5) 收口 ——
// DungeonTable 存在 max_team_size=10 的历史行,代码收口比改表重导安全。
// 与引擎 constants/turn_battle_constants.h 的同名常量保持一致。
const kMaxBattleTeamSize = 5

// required5v5Players 5v5 凑满人数(设计决策 D15)。
const required5v5Players = kMaxBattleTeamSize * 2

// TableFingerprintMode 的三个取值(config.TableFingerprintMode,设计决策 D14)。
const (
	tableFingerprintOff     = "off"
	tableFingerprintWarn    = "warn"
	tableFingerprintEnforce = "enforce"
)

// preparedMember 记录一个已冻结(PrepareBattle 成功)的参与者,补偿时逐个解冻。
type preparedMember struct {
	playerId      uint64
	sceneEndpoint string
	snapshot      *battlepb.BattlePlayerSnapshot
	// tableFingerprint 是出快照的 scene 节点回报的战斗配表指纹
	// (PrepareBattleResponse.table_fingerprint);旧版 scene 不填则为空。
	tableFingerprint string
}

// battleNotAllocatableMessage 是 battle 节点 CreateBattle 被节点级准入拒绝时回的 gRPC 状态消息:
// 建房准入闸未开 / 已关(节点启动未完成 / 停机中),或拿不到分配许可(Agones 未就绪 / 排空中 /
// 许可被拒)。它与 codes.Unavailable 的**组合**是跨语言字符串契约(k8s-client-entry D82,C++ 侧
// cpp/nodes/battle/handler/grpc/battle_node.cpp 的 kBattleNotAllocatableMessage):battle 在 gRPC
// 线程上、runInLoop 之前查准入闸并取许可,loop 内插表前再复核一次准入闸,任一处拒绝都保证
// 没有任何副作用(没插表、没发确认事件)。
const battleNotAllocatableMessage = "battle_not_allocatable"

// errBattleNotAllocatable 由 createBattle 包装返回,标记"节点级准入拒绝、房间必未建成"
// (调用方用 errors.Is 判定,据此短时熔断这个实例)。
var errBattleNotAllocatable = errors.New("battle node temporarily not allocatable (" + battleNotAllocatableMessage + ")")

// errBattleInstanceReplaced 由 queryOutcomeCapability 包装返回,标记"登记的地址上应答的已是另一个实例":battle 对带着
// operation 的查询只在实例号与自己不符时回空包(cpp/nodes/battle/logic/battle_room_manager.cpp HandleQueryBattleCreation),
// 也就是登记的进程已经不在、同一端口上起了新进程而旧注册还没过期。实例号每个进程生成一次、不复用,
// 调用方据此让本副本从此不再选它(Placement.MarkGone)。
var errBattleInstanceReplaced = errors.New("battle endpoint answered as another instance")

// errPrepareRejected 标记确定由玩家自身状态导致的备战失败:不在线或未进场、scene 以业务码(非故障码)拒绝。
// 成局只凭它给玩家定罪(终止其单排票);读位置失败、RPC 超时或断连、scene 内部故障码等结果未知的
// 失败不定罪(docs/design/global-match-hierarchical-pools.md §5.5)。
var errPrepareRejected = errors.New("player cannot prepare for battle right now")

// gather 对 scene / battle 节点的 gRPC 调用抽成包级函数变量:生产走
// *RPC 实现(DialEndpoint 连接缓存 + 各自超时),测试换成 fake。
var (
	prepareBattleFn       = prepareBattleRPC
	cancelBattlePrepareFn = cancelBattlePrepareRPC
	createBattleFn        = createBattleRPC
)

// runFormationGather 推进一局已在 SQL 提交的成局,执行开局管线(设计文档 §3.1/§3.2):
//
//	逐参与者:读 player:{id}:location 定位 scene 节点 → 持久化端点 → gRPC Scene.PrepareBattle 收快照
//	→ 全齐后证明目标实例支持 SQL 终局协议、把建房原件写进成局(SaveSupportedIntent)
//	→ gRPC BattleNode.CreateBattle(seed 用 crypto/rand)→ 记采用版本并提交 state 4
//
// battle_id、机房、目标实例在成局事务里已固定,这里不换节点、不重选。失败时:
//   - 发房之前失败且能证明原 operation 不会建房(globalDestroy)→ globalAbortPrepared 解冻并收尾,
//     肇事者(掉线、不在场景、配表不一致)的单排票终止,其余成员保留原入队时刻回队;
//   - 证明不了,或 Create 结果未知 → 标记 Unknown,由工作租约到期后的恢复与唯一 SQL 终局收尾。
//
// 同步执行,返回是否开局成功;调用方负责放进后台任务并持有工作租约。
func runFormationGather(svcCtx *svc.ServiceContext, f *matchpb.MatchFormationRecord, activityContext *battlepb.BattleActivityContext) bool {
	start := time.Now()
	mode := matchpb.MatchMode(f.Mode)
	modeName := mode.String()
	battleId := f.BattleId
	members := make([]uint64, 0, len(f.Members))
	for _, member := range f.Members {
		members = append(members, member.PlayerId)
	}

	var jianghuCtx *battlepb.JianghuDuelBattleContext

	fail := func(outcome string, failedPlayer uint64) bool {
		if globalDestroy(svcCtx.Authority, f) {
			// 生死状普通战书银两只由 scene 退:解冻一律不要求跳过,scene 按存档里的待退标记退一次(r2 第 4 轮,不再发退费邮件)。
			globalAbortPrepared(svcCtx, f, failedPlayer)
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = svcCtx.Authority.Unknown(ctx, f)
			cancel()
		}
		metrics.ObserveGather(modeName, outcome, time.Since(start))
		return false
	}

	battleNode := discovery.NodeEntry{NodeId: f.TargetNodeId, NodeUuid: f.TargetInstanceId, Endpoint: f.TargetEndpoint, PhysicalRegion: f.PhysicalRegion}
	teams, err := gatherTeamAssignment(svcCtx, f, members)
	if err != nil {
		logx.Errorf("[gather] Invalid explicit team assignment battle=%d: %v", battleId, err)
		return fail("internal", 0)
	}

	// prepare_deadline_ms:备战作废期限(matchedTicketTTLFor 按组大小算的最坏 gather 耗时),且不晚于工作租约。
	// 进程在 gather 中崩溃时,已冻结者靠 scene 在 PREPARING 态按这个期限解冻并把 battle:lock 收窄到同一窗口
	// (设计决策 D13;deadline_ms 语义不变,CreateBattle 成功后仍是战斗本身的作废期限)。
	deadlineMs := f.DeadlineMs
	prepareDeadlineMs := min(f.CreatedMs+uint64(matchedTicketTTLFor(svcCtx, uint32(len(members))))*1000, f.RetryAtMs-1000)

	var rankedCtx *battlepb.RankedMatchContext
	if len(f.RankedContext) > 0 {
		rankedCtx = &battlepb.RankedMatchContext{}
		if err := proto.Unmarshal(f.RankedContext, rankedCtx); err != nil {
			logx.Errorf("[gather] Invalid frozen ranked context battle=%d: %v", battleId, err)
			return fail("internal", 0)
		}
	}
	var tournamentCtx *battlepb.TournamentBattleContext
	if len(f.TournamentContext) > 0 {
		tournamentCtx = &battlepb.TournamentBattleContext{}
		if err := proto.Unmarshal(f.TournamentContext, tournamentCtx); err != nil {
			logx.Errorf("[gather] Invalid frozen tournament context battle=%d: %v", battleId, err)
			return fail("internal", 0)
		}
	}
	var customDuelRules *battlepb.CustomDuelRules
	if len(f.CustomDuelRules) > 0 {
		customDuelRules = &battlepb.CustomDuelRules{}
		if err := proto.Unmarshal(f.CustomDuelRules, customDuelRules); err != nil {
			logx.Errorf("[gather] Invalid frozen custom duel rules battle=%d: %v", battleId, err)
			return fail("internal", 0)
		}
	}
	if len(f.JianghuDuelContext) > 0 {
		jianghuCtx = &battlepb.JianghuDuelBattleContext{}
		if err := proto.Unmarshal(f.JianghuDuelContext, jianghuCtx); err != nil {
			logx.Errorf("[gather] Invalid frozen jianghu duel context battle=%d: %v", battleId, err)
			return fail("internal", 0)
		}
	}
	var tacticalPuzzleCtx *battlepb.TacticalPuzzleBattleContext
	if len(f.TacticalPuzzleContext) > 0 {
		tacticalPuzzleCtx = &battlepb.TacticalPuzzleBattleContext{}
		if err := proto.Unmarshal(f.TacticalPuzzleContext, tacticalPuzzleCtx); err != nil {
			logx.Errorf("[gather] Invalid frozen tactical puzzle context battle=%d: %v", battleId, err)
			return fail("internal", 0)
		}
	}

	var tournamentCaptains map[uint64]bool
	if tournamentCtx != nil && svcCtx.Authority != nil {
		var err error
		capCtx, capCancel := context.WithTimeout(context.Background(), 2*time.Second)
		tournamentCaptains, err = svcCtx.Authority.LoadTournamentSquadCaptains(
			capCtx, tournamentCtx.GetSquadAId(), tournamentCtx.GetSquadBId())
		capCancel()
		if err != nil {
			// 不带队长标记照样开得了战,可是战前禁选同票时队长说了不算,而谁都看不出来。
			logx.Errorf("[gather] Tournament captain lookup failed battle=%d: %v", battleId, err)
			return fail("internal", 0)
		}
	}

	// 天墉生死状把发起方队长放到最后冻结收快照：其余任意成员掉线/拒绝时绝不触发发起方扣银两或道具暂扣。
	prepareOrder := make([]int, len(members))
	for i := range members {
		prepareOrder[i] = i
	}
	if jianghuCtx != nil && jianghuCtx.GetChallengerCaptainId() != 0 {
		captainIdx := -1
		for idx, pid := range members {
			if pid == jianghuCtx.GetChallengerCaptainId() {
				captainIdx = idx
				break
			}
		}
		if captainIdx >= 0 && captainIdx < len(prepareOrder)-1 {
			prepareOrder = append(prepareOrder[:captainIdx], prepareOrder[captainIdx+1:]...)
			prepareOrder = append(prepareOrder, captainIdx)
		}
	}

	// 逐参与者冻结收快照。
	var prepared []preparedMember
	for step, i := range prepareOrder {
		playerId := members[i]
		var jianghuFee *scenepb.JianghuDuelPrepareFee
		if jianghuCtx != nil && playerId == jianghuCtx.GetChallengerCaptainId() {
			rule := loadJianghuRule()
			jianghuFee = &scenepb.JianghuDuelPrepareFee{
				DuelInviteId: jianghuCtx.GetDuelInviteId(),
				WritTier:     jianghuCtx.GetWritTier(),
				ItemConfigId: rule.goldWritItemID,
				SilverCost:   rule.silverWritCost,
			}
		}
		endpoint, resp, err := preparePlayerFencedWithJianghuFee(svcCtx, playerId, battleId, battleNode.NodeId, deadlineMs, prepareDeadlineMs, f.ConfigId, uint32(mode), rankedCtx, activityContext, f.IsWuxingTower, customDuelRules, jianghuFee, func(endpoint string) error {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			return svcCtx.Authority.Prepared(ctx, f, playerId, endpoint)
		})
		if err != nil {
			logx.Errorf("[gather] PrepareBattle failed battle=%d player=%d (member %d/%d): %v",
				battleId, playerId, step+1, len(members), err)
			outcome := "prepare_failed"
			if endpoint == "" {
				outcome = "no_location"
			}
			culprit := uint64(0) // 结果未知的失败不定罪,全员保留原入队时刻回队
			if errors.Is(err, errPrepareRejected) {
				culprit = playerId
			}
			return fail(outcome, culprit)
		}
		snapshot := resp.GetSnapshot()
		snapshot.TeamIndex = teams[i]
		if tournamentCaptains[playerId] {
			snapshot.IsTeamCaptain = true
		}
		prepared = append(prepared, preparedMember{
			playerId:         playerId,
			sceneEndpoint:    endpoint,
			snapshot:         snapshot,
			tableFingerprint: resp.GetTableFingerprint(),
		})
	}

	// 组内 zone 组成(可观测性,设计决策 D8)。
	observeZoneMix(modeName, battleId, prepared)

	// 配表指纹比对(设计决策 D14):全员非空且两两一致才透传给 battle;
	// 不一致按 TableFingerprintMode 处理,enforce 下肇事者 = 与多数派不一致者,其余成员回队。
	tableFingerprint, offender, ok := checkTableFingerprints(svcCtx, modeName, battleId, prepared)
	if !ok {
		return fail("fingerprint_mismatch", offender)
	}

	// seed 用 crypto/rand 生成 uint64(引擎确定性 RNG 的种子)；万象残局坊按 (puzzle_id, spec_revision) 派生固定种子，确保所有破局者盘面一致。
	var seed uint64
	if tacticalPuzzleCtx != nil && tacticalPuzzleCtx.GetPuzzleId() != 0 {
		seed = puzzle.DeterministicSeed(tacticalPuzzleCtx.GetPuzzleId(), tacticalPuzzleCtx.GetSpecRevision())
	} else {
		var seedErr error
		seed, seedErr = randomSeed()
		if seedErr != nil {
			logx.Errorf("[gather] Failed to generate random seed battle=%d: %v", battleId, seedErr)
			return fail("internal", 0)
		}
	}
	snapshots := make([]*battlepb.BattlePlayerSnapshot, 0, len(prepared))
	for _, p := range prepared {
		snapshots = append(snapshots, p.snapshot)
	}
	// 帮会守旗阵踢馆（GUILD_WAR_SIEGE）：从已提交的直接开局意图原件载入 AI 托管守擂快照，跳过 PrepareBattle。
	var garrison []*battlepb.BattlePlayerSnapshot
	if mode == matchpb.MatchMode_MATCH_MODE_GUILD_WAR_SIEGE && svcCtx.Authority != nil {
		ctxAI, cancelAI := context.WithTimeout(context.Background(), 3*time.Second)
		rawIntent, aiErr := svcCtx.Authority.DirectPayloadByBattle(ctxAI, 6, battleId)
		cancelAI()
		if aiErr != nil || len(rawIntent) == 0 {
			logx.Errorf("[gather] Failed to load guild war AI defender intent battle=%d: %v", battleId, aiErr)
			return fail("internal", 0)
		}
		var gwReq matchpb.StartGuildWarBattleRequest
		// 快照可以为空:没有守旗阵时守方由 battle_config_id 的灵脉守卫副本模板出镇守使怪物(battle 按模板刷怪)。
		if err := proto.Unmarshal(rawIntent, &gwReq); err != nil {
			logx.Errorf("[gather] Invalid guild war AI defender payload battle=%d: %v", battleId, err)
			return fail("internal", 0)
		}
		// 守方的环境(赛季号、周词缀)取进攻方这一刻的备战快照;攻旗局至少有一名进攻方(validateStartGuildWarBattle)。
		var env *battlepb.BattlePlayerSnapshot
		if len(prepared) > 0 {
			env = prepared[0].snapshot
		}
		var garrisonErr error
		garrison, garrisonErr = garrisonDefenderSnapshots(gwReq.GetAiDefenderSnapshots(), env)
		if garrisonErr != nil {
			logx.Errorf("[gather] Invalid guild war AI defender snapshot battle=%d: %v", battleId, garrisonErr)
			return fail("internal", 0)
		}
		snapshots = append(snapshots, garrison...)
	}
	createdAtMs := createOriginalCreatedAtMs(nowMs(), f.CreatedMs)
	var teamScripts []*battlepb.BattleTeamScript
	if rankedCtx == nil || !rankedCtx.GetUseFreePreset() {
		teamScripts = resolveTeamScripts(svcCtx, f, teams, garrison)
	}
	var trialCtx *battlepb.TrialBattleContext
	if !f.IsWuxingTower {
		trialCtx = svcCtx.ActiveCatalog().TrialContextFor(mode, f.ConfigId, activityContext, rankedCtx)
		if trialCtx != nil {
			if f.TrialVowMask != 0 {
				trialCtx.ChallengeVowMask = f.TrialVowMask
			}
			if f.TrialRestraintTier != 0 {
				trialCtx.RestraintTier = f.TrialRestraintTier
			}
		}
	}
	spectateVisibility := spectateVisibilityForRankedBattle(mode, activityContext, customDuelRules, rankedCtx)
	createReq := &battlepb.CreateBattleRequest{
		BattleId:               battleId,
		BattleConfigId:         f.ConfigId,
		Players:                snapshots,
		Seed:                   seed,
		MatchMode:              uint32(mode),
		CreatedAtMs:            createdAtMs,
		DeadlineMs:             deadlineMs,
		TableFingerprint:       tableFingerprint,
		ActivityContext:        activityContext,
		SpectateVisibility:     spectateVisibility,
		SpectateChatEnabled:    spectateChatEnabledForBattle(svcCtx.Config.SpectateChat, mode, spectateVisibility, activityContext, snapshots),
		RecordReplay:           recordReplayForBattle(svcCtx.Config.BattleReport.Enabled, mode, trialCtx, tacticalPuzzleCtx),
		RequiredPhysicalRegion: f.PhysicalRegion,
		PlacementOperationId:   f.OperationId,
		TargetInstanceId:       f.TargetInstanceId,
		AdmitBeforeMs:          prepareDeadlineMs,
		OutcomeProtocolVersion: 1,
		// 每一方的战斗剧本按值冻结进原件(battle-script.md §5.2);论剑排位自动战斗只用预设内技能,不带玩家自定义剧本。
		TeamScripts:           teamScripts,
		RankedContext:         rankedCtx,
		TrialContext:          trialCtx,
		TournamentContext:     tournamentCtx,
		CustomDuelRules:       customDuelRules,
		JianghuDuelContext:    jianghuCtx,
		TacticalPuzzleContext: tacticalPuzzleCtx,
	}
	// 先证明原UUID支持SQL终局门禁；不支持的节点会忽略Create新字段，因此不能直接试发。
	capctx, capcancel := context.WithTimeout(context.Background(), 3*time.Second)
	capability, cerr := queryOutcomeCapability(capctx, battleNode, createReq)
	capcancel()
	if errors.Is(cerr, errBattleNotAllocatable) {
		// 节点此刻不接新房(启动未完成、排空或停机):原件还没落库,本局干净失败、全员保留原入队时刻回队;
		// 本副本熔断这个实例,后续成局在同机房换节点。落库之后才被拒的话,就只能等唯一 SQL 终局。
		if svcCtx.Placement != nil {
			svcCtx.Placement.MarkUnavailable(f.TargetInstanceId)
		}
		return fail("not_allocatable", 0)
	}
	if cerr != nil {
		// 问不到这台节点,或在它的地址上应答的不是登记的那个实例(进程崩了、注册还没过期):原件同样还没落库,本局干净失败、
		// 全员保留原入队时刻回队。也要让本副本别再选它:不然它在注册过期之前每一次成局都会被再选中(同负载取 NodeId 小者),
		// 战斗服崩溃重启后的这段时间(注册 TTL 60 秒)一局都开不出来,作废的局放出来的人也排不进新局。
		// 地址上已是另一个实例时,登记的实例不会再回来,本副本永不再选它;其余(连不上、超时、能力不符)熔断,
		// 连续出事按次数递增(battleplace.MaxCooldown)。
		if svcCtx.Placement != nil {
			if errors.Is(cerr, errBattleInstanceReplaced) {
				svcCtx.Placement.MarkGone(f.TargetInstanceId)
			} else {
				svcCtx.Placement.MarkUnavailable(f.TargetInstanceId)
			}
		}
		return fail("outcome_capability_missing", 0)
	}
	payload, merr := proto.MarshalOptions{Deterministic: true}.Marshal(createReq)
	if merr != nil {
		return fail("intent_failed", 0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	canonical, merr := svcCtx.Authority.SaveSupportedIntent(ctx, f, payload, capability)
	cancel()
	if merr != nil {
		return fail(intentFailureOutcome(merr), 0)
	}
	if merr = proto.Unmarshal(canonical, createReq); merr != nil {
		return fail("intent_failed", 0)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	workErr := svcCtx.Authority.CheckWork(ctx, f)
	cancel()
	if workErr != nil {
		return false
	}
	rooms, err := createBattle(battleNode, createReq)
	if err != nil {
		if errors.Is(err, errBattleNotAllocatable) && svcCtx.Placement != nil {
			// 节点级准入拒绝:本副本短时熔断这个实例,后续成局在同机房换节点。
			// 原件仍按下面的 UNKNOWN 走唯一 SQL 终局,不因"房间必未建成"提前释放。
			svcCtx.Placement.MarkUnavailable(f.TargetInstanceId)
		}
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
		var adoption *outcomeAdoptionError
		if errors.As(err, &adoption) {
			if observationErr := svcCtx.Authority.RecordBattleAdopted(ctx, f, adoption.instance, adoption.version); observationErr != nil {
				logx.Error("[gather] Adopted outcome protocol version not persisted yet; keeping original for recovery")
			}
		}
		_ = svcCtx.Authority.Unknown(ctx, f)
		cancel()
		// 建房没成:原实例也许已经不在了。记成可疑,不等工作租约到期后的恢复才第一次怀疑(最长 120 秒);取证循环只做只读查询,
		// 原实例应答就撤出(准入拒绝、业务拒绝都属于这种),确认不在才提前作废(global_instance_loss.go)。
		suspectBattleInstanceLoss(svcCtx, f.BattleId)
		return false
	}
	// 负载随应答捎回(R6):记下这台节点此刻的房间数,本副本后续在同机房选点时据此比较负载。
	if svcCtx.Placement != nil {
		svcCtx.Placement.Observe(f.TargetInstanceId, rooms)
	}

	// 成功收尾:提交 state 4,后续状态由 battle 节点的 BattleStartS2C / 结算链路接管。
	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	e := svcCtx.Authority.RecordBattleAdopted(ctx, f, createReq.TargetInstanceId, 1)
	if e == nil {
		e = svcCtx.Authority.Finish(ctx, f, true)
	}
	cancel()
	if e != nil {
		logx.Error("[gather] Battle created but authority commit unconfirmed; keeping original intent for recovery")
		return false
	}

	// 公开这场战斗:入活跃集合(best-effort;补签与按 battle_id 观战都读成局原件,不靠这一步)。
	addSpectateActive(svcCtx, battleId, createdAtMs, createReq.GetSpectateVisibility())
	if mode == matchpb.MatchMode_MATCH_MODE_PVP_TEAM {
		addSpectateRanked(svcCtx, battleId, createdAtMs, createReq.GetSpectateVisibility(), rankedCtx)
	}
	if jianghuCtx != nil {
		publishJianghuDuelStartNotice(svcCtx, battleId, jianghuCtx)
	}
	if matchpb.MatchMode(f.Mode) == matchpb.MatchMode_MATCH_MODE_SEASON_TOURNAMENT {
		if svcCtx.MatchRedis != nil && (tournamentCtx == nil || !tournamentCtx.GetIsWarmup()) {
			// 全服赛季战队锦标赛正式局同时写标记键与精选索引(复用 markSpectateFeatured),列表置顶且 spectatePromoteDue 可触发升 L2。
			featuredCtx, featuredCancel := context.WithTimeout(context.Background(), spectateRedisOpTimeout)
			_ = markSpectateFeatured(featuredCtx, svcCtx, battleId)
			featuredCancel()
		}
		if tournamentCtx != nil && tournamentCtx.GetSeasonId() != 0 && svcCtx.Authority != nil {
			// V3 真实外观自动回填:把场景权威快照中的角色名/门派/性别/appearance_id 最佳努力写回战队名册,供冠军殿堂与天墉城玉座永久展示获批立绘。
			syncCtx, syncCancel := context.WithTimeout(context.Background(), 2*time.Second)
			if err := svcCtx.Authority.SyncTournamentMemberProfiles(syncCtx, tournamentCtx.GetSeasonId(), snapshots); err != nil {
				// 开战不等它:名册里的名字与外观留着旧的,下一场建房再补。
				logx.Errorf("[gather] tournament member profile sync failed battle=%d season=%d: %v", battleId, tournamentCtx.GetSeasonId(), err)
			}
			syncCancel()
		}
	}
	logx.Infof("[gather] Battle started successfully battle=%d mode=%s config=%d node=%d members=%v elapsed=%s",
		battleId, modeName, f.ConfigId, battleNode.NodeId, members, time.Since(start))
	metrics.ObserveGather(modeName, "success", time.Since(start))
	return true
}

// createOriginalCreatedAtMs 给 Create 原件取创建时刻:本机墙钟与成局时刻取大,原件创建时刻不早于成局时刻(2026-11-05 修复)。
// 成局 created_ms 是 TiDB 时刻,本机墙钟可能落后;早于它的原件终局永远裁决不了,SaveSupportedIntent 会拒收、本局干净失败回队。
// 取 TiDB 当前时刻也不能代替这个下限:多个 tidb-server 的时钟也不完全一致,下限只能由成局时刻自己给。
// 这个值只作展示与观战排序,battle 不据它做任何判定;落库前锁内还会核它早于 deadline。
func createOriginalCreatedAtMs(localNowMs, formationCreatedMs uint64) uint64 {
	return max(localNowMs, formationCreatedMs)
}

// intentFailureOutcome 给 SaveSupportedIntent 的失败选 match_gather_total 的 outcome(2026-11-05 评审修正):
// 原件落库前被判终局不可裁决(authority.ErrUnterminableOriginal,多半是 match 与 TiDB 的时钟偏差)单独计
// original_unterminable,值班据它告警;落库事务本身的失败(TiDB 抖动、租约丢失)仍计 intent_failed,不触发那条告警。
func intentFailureOutcome(err error) string {
	if errors.Is(err, authority.ErrUnterminableOriginal) {
		return "original_unterminable"
	}
	return "intent_failed"
}

// gatherTeamAssignment 给成局成员分队。PVP_TEAM 与帮会帮战的分边在提交点已写进成局原件,不重新计算;其余模式按 teamAssignment。
func gatherTeamAssignment(s *svc.ServiceContext, f *matchpb.MatchFormationRecord, members []uint64) ([]uint32, error) {
	mode := matchpb.MatchMode(f.Mode)
	isGuildWar := mode == matchpb.MatchMode_MATCH_MODE_GUILD_WAR_PVP || mode == matchpb.MatchMode_MATCH_MODE_GUILD_WAR_SIEGE
	if mode != matchpb.MatchMode_MATCH_MODE_PVP_TEAM && mode != matchpb.MatchMode_MATCH_MODE_SKILL_CLONE && mode != matchpb.MatchMode_MATCH_MODE_JIANGHU_DUEL && !isGuildWar {
		return teamAssignment(s, mode, f.BattleId, members), nil
	}
	assignments := make(map[uint64]uint32, len(f.Members))
	for _, member := range f.Members {
		if _, duplicate := assignments[member.PlayerId]; duplicate {
			return nil, fmt.Errorf("formation original has duplicate members")
		}
		assignments[member.PlayerId] = member.TeamIndex
	}
	if len(assignments) != len(members) {
		return nil, fmt.Errorf("PVP side assignment roster incomplete")
	}
	counts := [2]uint32{}
	teams := make([]uint32, len(members))
	seen := make(map[uint64]bool, len(members))
	for i, player := range members {
		side, ok := assignments[player]
		if !ok || side > 1 || player == 0 || seen[player] {
			return nil, fmt.Errorf("PVP side assignment member or team index invalid")
		}
		seen[player] = true
		teams[i] = side
		counts[side]++
	}
	if mode == matchpb.MatchMode_MATCH_MODE_GUILD_WAR_PVP {
		if counts[0] == 0 || counts[1] == 0 || counts[0] > kMaxBattleTeamSize || counts[1] > kMaxBattleTeamSize {
			return nil, fmt.Errorf("guild war PVP battle requires 1 to 5 human players on each side")
		}
		return teams, nil
	}
	if mode == matchpb.MatchMode_MATCH_MODE_GUILD_WAR_SIEGE {
		if counts[0] == 0 || counts[0] > kMaxBattleTeamSize || counts[1] != 0 {
			return nil, fmt.Errorf("guild war siege requires 1 to 5 attackers and an AI flag-guard lineup as the defender")
		}
		return teams, nil
	}
	if counts[0] == 0 || counts[0] != counts[1] || counts[0] > kMaxBattleTeamSize {
		return nil, fmt.Errorf("PVP sides must be equal in size with 1 to 5 players each")
	}
	return teams, nil
}

// preparePlayerFenced 定位玩家所在 scene 节点并调 PrepareBattle,返回校验过的响应
// (快照非空且属于这名玩家,未成年人截止时刻已按会话记录盖上;调用方另取 table_fingerprint)。返回的 endpoint 为空表示
// 还没定位到对端(位置或会话缺失 / 读失败、节点未注册),用于区分 no_location 与 prepare_failed 两类指标。
// before 在冻结 RPC 之前持久化精确端点，并校验本代工作租约。
func preparePlayerFenced(svcCtx *svc.ServiceContext, playerId, battleId uint64, battleNodeId uint32, deadlineMs, prepareDeadlineMs uint64, battleConfigId, matchMode uint32, rankedCtx *battlepb.RankedMatchContext, activityCtx *battlepb.BattleActivityContext, before func(string) error) (string, *scenepb.PrepareBattleResponse, error) {
	return preparePlayerFencedWithExtras(svcCtx, playerId, battleId, battleNodeId, deadlineMs, prepareDeadlineMs, battleConfigId, matchMode, rankedCtx, activityCtx, false, nil, before)
}

func preparePlayerFencedWithExtras(svcCtx *svc.ServiceContext, playerId, battleId uint64, battleNodeId uint32, deadlineMs, prepareDeadlineMs uint64, battleConfigId, matchMode uint32, rankedCtx *battlepb.RankedMatchContext, activityCtx *battlepb.BattleActivityContext, isWuxingTower bool, customDuelRules *battlepb.CustomDuelRules, before func(string) error) (string, *scenepb.PrepareBattleResponse, error) {
	return preparePlayerFencedWithJianghuFee(svcCtx, playerId, battleId, battleNodeId, deadlineMs, prepareDeadlineMs, battleConfigId, matchMode, rankedCtx, activityCtx, isWuxingTower, customDuelRules, nil, before)
}

func preparePlayerFencedWithJianghuFee(svcCtx *svc.ServiceContext, playerId, battleId uint64, battleNodeId uint32, deadlineMs, prepareDeadlineMs uint64, battleConfigId, matchMode uint32, rankedCtx *battlepb.RankedMatchContext, activityCtx *battlepb.BattleActivityContext, isWuxingTower bool, customDuelRules *battlepb.CustomDuelRules, jianghuFee *scenepb.JianghuDuelPrepareFee, before func(string) error) (string, *scenepb.PrepareBattleResponse, error) {
	// player:{id}:location 由 scene_manager 写(protobuf PlayerLocation),
	// 是玩家 scene 定位的共享契约(设计文档 §5.4 / go/scene_manager changesceneutil.go);
	// 带 zone_id,所以任意 zone 的玩家都能定位到自己 zone 的 scene 节点。
	loc, err := loadPlayerLocation(svcCtx, playerId)
	if err != nil {
		return "", nil, err
	}
	if loc == nil {
		return "", nil, fmt.Errorf("player location not found (offline or not in a scene): %w", errPrepareRejected)
	}
	// 未成年人当天的截止时刻在玩家会话记录里(PlayerSession.minor_play_deadline_ms,login 进游戏时写,0 = 不限),
	// 成局时盖到快照上带给 battle:票据按它封顶,到点关战斗直连(docs/design/real-name-anti-addiction.md §5.4)。
	// 读不到会话就不知道他有没有截止时刻,不能当成不限放进战斗:读失败与读位置失败同口径(结果未知,不定罪);
	// 没有会话记录就是不在线,与没有位置同口径(定罪)。都在冻结之前判,不白冻一次。
	session, err := loadPlayerSession(svcCtx, playerId)
	if err != nil {
		return "", nil, fmt.Errorf("read player session: %w", err)
	}
	if session == nil {
		return "", nil, fmt.Errorf("player session not found (offline): %w", errPrepareRejected)
	}

	endpoint, err := svcCtx.SceneNodes.EndpointOf(loc.ZoneId, loc.NodeId)
	if err != nil {
		return "", nil, fmt.Errorf("locate scene node (zone=%d node=%s): %w", loc.ZoneId, loc.NodeId, err)
	}

	if before != nil {
		if err = before(endpoint); err != nil {
			return endpoint, nil, err
		}
	}
	resp, err := prepareBattleFn(endpoint, &scenepb.PrepareBattleRequest{
		PlayerId:          playerId,
		BattleId:          battleId,
		BattleNodeId:      battleNodeId,
		DeadlineMs:        deadlineMs,
		PrepareDeadlineMs: prepareDeadlineMs,
		RankedContext:     rankedCtx,
		BattleConfigId:    battleConfigId,
		MatchMode:         matchMode,
		ActivityContext:   activityCtx,
		IsWuxingTower:     isWuxingTower,
		CustomDuelRules:   customDuelRules,
		JianghuDuelFee:    jianghuFee,
	})
	if err != nil {
		return endpoint, nil, fmt.Errorf("PrepareBattle RPC failed: %w", err)
	}
	if id := resp.GetErrorMessage().GetId(); id != 0 {
		if tip.IsFault(id) {
			return endpoint, nil, fmt.Errorf("scene battle preparation internal fault tip_id=%d", id)
		}
		return endpoint, nil, fmt.Errorf("scene rejected battle preparation tip_id=%d: %w", id, errPrepareRejected)
	}
	if resp.GetSnapshot() == nil {
		return endpoint, nil, fmt.Errorf("scene returned an empty snapshot")
	}
	// 快照必须属于这名玩家(2026-11-05 评审修正):玩家号错或为 0 的快照组进 Create,原件名单就与成局成员对不上,
	// COMPLETE 永远裁决不了。和空快照一样是 scene 协议异常,不定罪;落库前 SaveSupportedIntent 还会按同一名单判据再拦一次。
	if got := resp.GetSnapshot().GetPlayerId(); got != playerId {
		return endpoint, nil, fmt.Errorf("scene returned a snapshot of player %d, not the preparing player", got)
	}
	// 无条件按会话记录覆盖:scene 不知道年龄,它填的值(应为 0)不作数;成年人如实写 0。
	resp.GetSnapshot().MinorPlayDeadlineMs = session.GetMinorPlayDeadlineMs()
	if err = stampOfflineHosting(svcCtx, resp.GetSnapshot(), matchMode, battleConfigId); err != nil {
		return endpoint, nil, err
	}
	return endpoint, resp, nil
}

// stampOfflineHosting 离线托管只在 match 这一处放行(afk-offline-hosted-battle.md §3/§4)。
// 本场不放行、scene 却说他托管中(预检之后才断线):与断线同口径定罪,他出局、其余人回队。必须在落开局原件之前拒:
// 托管中的快照没有 gate 路由,放进原件 battle 会拒绝整局建房,全队要冻结到 SQL 终局。
// 放行就盖上挂机月卡到期时刻,battle 在他中途直连断开时据此开自动。月卡读不出来只影响中途托管,不拦开战。
func stampOfflineHosting(svcCtx *svc.ServiceContext, snapshot *battlepb.BattlePlayerSnapshot, matchMode, battleConfigId uint32) error {
	snapshot.AfkHostingUntilMs = 0
	if !playercontract.OfflineHostedAllowed(matchpb.MatchMode(matchMode), svcCtx.ActiveCatalog().BossTrialKind(battleConfigId),
		svcCtx.Config.Team.OfflineHostedPvp) {
		if snapshot.GetOfflineHosted() {
			return fmt.Errorf("player is hosted offline and this battle does not allow it: %w", errPrepareRejected)
		}
		return nil
	}
	until, err := playercontract.AfkPassExpiryMs(context.Background(), svcCtx, snapshot.GetPlayerId())
	if err != nil {
		logx.Errorf("[match] Failed to read AFK pass; mid-battle hosting disabled for this battle player=%d: %v", snapshot.GetPlayerId(), err)
		return nil
	}
	snapshot.AfkHostingUntilMs = until
	return nil
}

// prepareBattleRPC 调 scene 节点冻结玩家并抽快照(prepareBattleFn 的生产实现)。
// 走 gRPC 专用控制面 SceneNodeGrpc(scene.proto 的 Scene 服务是 cc_generic_services
// 的 muduo TCP 形态,C++ 侧无法以 gRPC 实现,先例见 CreateScene/DestroyScene)。
// 消息类型定义在 scene.proto(scenepb),SceneNodeGrpc 服务只引用不重复定义。
func prepareBattleRPC(endpoint string, req *scenepb.PrepareBattleRequest) (*scenepb.PrepareBattleResponse, error) {
	conn, err := discovery.DialEndpoint(endpoint)
	if err != nil {
		return nil, fmt.Errorf("dial scene node: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), prepareBattleTimeout)
	defer cancel()
	return smpb.NewSceneNodeGrpcClient(conn).PrepareBattle(ctx, req)
}

// checkTableFingerprints 比对一组已冻结成员回报的配表指纹(设计决策 D14)。
// 返回 (透传给 battle 的指纹, 肇事者, 是否放行):
//   - 全员非空且两两一致 → (指纹, 0, true);
//   - off → 不比对不透传 ("", 0, true);
//   - 不一致或部分为空:warn → 记 Error 日志 + 指标后放行 ("", 0, true);
//     enforce → ("", 肇事者, false),调用方按 prepare 失败补偿。
//
// 肇事者 = 与多数派不一致者(成员序里第一个):多数派只在非空指纹里选(空 =
// 该 scene 没回报,本身就是可疑方,不能靠"空"凑成多数);全员皆空时没有
// 多数派可言,记第一位成员 —— enforce 下这等于拒绝所有不回报指纹的 scene,
// 是开 enforce 的前提(灰度期用 warn)。
func checkTableFingerprints(svcCtx *svc.ServiceContext, modeName string, battleId uint64,
	prepared []preparedMember,
) (string, uint64, bool) {
	fpMode := svcCtx.Config.TableFingerprintMode
	if fpMode == "" {
		fpMode = tableFingerprintWarn
	}
	if fpMode == tableFingerprintOff || len(prepared) == 0 {
		return "", 0, true
	}

	// 多数派:非空指纹按出现次数取最多,平票取成员序靠前者。
	counts := make(map[string]int, len(prepared))
	majority := ""
	for _, p := range prepared {
		fp := p.tableFingerprint
		if fp == "" {
			continue
		}
		counts[fp]++
		if majority == "" || counts[fp] > counts[majority] {
			majority = fp
		}
	}
	var offender uint64
	perMember := make([]string, 0, len(prepared))
	for _, p := range prepared {
		perMember = append(perMember, fmt.Sprintf("%d=%q", p.playerId, p.tableFingerprint))
		if offender == 0 && (majority == "" || p.tableFingerprint != majority) {
			offender = p.playerId
		}
	}
	if offender == 0 {
		return majority, 0, true
	}

	metrics.ObserveTableFingerprintMismatch(fpMode)
	if fpMode == tableFingerprintEnforce {
		logx.Errorf("[gather] Configuration fingerprints differ; rejecting battle start (enforce) battle=%d mode=%s majority=%q offender=%d members=%v",
			battleId, modeName, majority, offender, perMember)
		return "", offender, false
	}
	logx.Errorf("[gather] Configuration fingerprints differ; starting battle normally (warn; fingerprint not forwarded) battle=%d mode=%s majority=%q offender=%d members=%v",
		battleId, modeName, majority, offender, perMember)
	return "", 0, true
}

// observeZoneMix 统计一组已冻结成员的 zone 去重数:1 个 zone 记 single,否则 cross
// (gather_zone_mix_total{mode,mix}),并把每人 zone 打进日志。zone 取自快照的
// BattleRouting.zone_id —— 它是 scene 在 PrepareBattle 时从自身配置填的。
func observeZoneMix(modeName string, battleId uint64, prepared []preparedMember) {
	zones := make(map[uint32]struct{}, len(prepared))
	perMember := make([]string, 0, len(prepared))
	for _, p := range prepared {
		zone := p.snapshot.GetRouting().GetZoneId()
		zones[zone] = struct{}{}
		perMember = append(perMember, fmt.Sprintf("%d@z%d", p.playerId, zone))
	}
	mix := "single"
	if len(zones) > 1 {
		mix = "cross"
	}
	logx.Infof("[gather] Group zone composition battle=%d mode=%s zone_mix=%s zones=%d members=%v",
		battleId, modeName, mix, len(zones), perMember)
	metrics.ObserveGatherZoneMix(modeName, mix)
}

// cancelPrepared 对已冻结者逐个解冻(尽力而为;彻底失败由 scene 侧
// InBattleComp.deadline_ms 的 reaper 兜底,见补偿矩阵)。
// 不置 skip_jianghu_silver_refund:生死状普通战书银两只由 scene 退(r2 第 4 轮),match 没有别的退费通道可以让 scene 跳过。
func cancelPrepared(svcCtx *svc.ServiceContext, prepared []preparedMember, battleId uint64) {
	for _, p := range prepared {
		err := cancelBattlePrepareFn(p.sceneEndpoint, &scenepb.CancelBattlePrepareRequest{
			PlayerId: p.playerId,
			BattleId: battleId,
		})
		if err != nil {
			logx.Errorf("[gather] CancelBattlePrepare failed (scene reaper will unfreeze at deadline) battle=%d player=%d endpoint=%s: %v",
				battleId, p.playerId, p.sceneEndpoint, err)
			continue
		}
		logx.Infof("[gather] Player unfrozen battle=%d player=%d", battleId, p.playerId)
	}
}

// cancelBattlePrepareRPC 调 scene 节点解冻(cancelBattlePrepareFn 的生产实现)。
func cancelBattlePrepareRPC(endpoint string, req *scenepb.CancelBattlePrepareRequest) error {
	conn, err := discovery.DialEndpoint(endpoint)
	if err != nil {
		return fmt.Errorf("dial scene node: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), rollbackTimeout)
	defer cancel()
	_, err = smpb.NewSceneNodeGrpcClient(conn).CancelBattlePrepare(ctx, req)
	return err
}

// createBattle 调 battle 节点建房。成功时返回节点随应答捎回的房间数(CreateBattleResponse.room_count,
// 0 = 节点没上报),调用方交给 Placement.Observe 比较负载(R6)。返回的错误分三类:
//   - 包装了 errBattleNotAllocatable(errors.Is 可判):节点级准入拒绝,battle 侧无副作用;
//   - 其余 RPC 失败:请求可能已送达、房间可能已建成,结果未知;
//   - battle 业务拒绝(tip≠0)或回执不符 / 明确未采用协议 1(outcomeAdoptionError)。
func createBattle(node discovery.NodeEntry, req *battlepb.CreateBattleRequest) (uint32, error) {
	resp, err := createBattleFn(node.Endpoint, req)
	if err != nil {
		if isBattleNotAllocatable(err) {
			return 0, fmt.Errorf("battle node refused allocation node=%d: %w", node.NodeId, errBattleNotAllocatable)
		}
		return 0, fmt.Errorf("CreateBattle RPC failed: %w", err)
	}
	if resp.GetErrorMessage().GetId() != 0 {
		return 0, fmt.Errorf("battle node refused to create the room tip_id=%d", resp.GetErrorMessage().GetId())
	}
	if resp.GetBattleId() != req.BattleId || resp.GetTargetInstanceId() != req.TargetInstanceId {
		return 0, errors.New("Battle create receipt does not match the original battle or original UUID")
	}
	if resp.GetAdoptedOutcomeProtocolVersion() != 1 {
		return 0, &outcomeAdoptionError{instance: resp.TargetInstanceId, version: resp.AdoptedOutcomeProtocolVersion}
	}
	return resp.GetRoomCount(), nil
}

type outcomeAdoptionError struct {
	instance string
	version  uint32
}

func (e *outcomeAdoptionError) Error() string {
	return "original Battle create explicitly did not adopt outcome protocol 1, retroactive confirmation is forbidden"
}

func queryOutcomeCapability(ctx context.Context, node discovery.NodeEntry, req *battlepb.CreateBattleRequest) (*battlepb.QueryBattleCreationResponse, error) {
	conn, err := discovery.DialEndpoint(node.Endpoint)
	if err != nil {
		return nil, err
	}
	resp, err := battlepb.NewBattleNodeClient(conn).QueryBattleCreation(ctx, &battlepb.QueryBattleCreationRequest{BattleId: req.BattleId, PlacementOperationId: req.PlacementOperationId, TargetInstanceId: req.TargetInstanceId})
	if err != nil {
		return nil, err
	}
	if resp.GetTargetInstanceId() == "" && req.PlacementOperationId != "" {
		return nil, fmt.Errorf("battle node at %s no longer runs instance %s node=%d: %w", node.Endpoint, req.TargetInstanceId, node.NodeId, errBattleInstanceReplaced)
	}
	if resp.GetTargetInstanceId() != req.TargetInstanceId || resp.GetSupportedOutcomeProtocolVersion() != 1 || resp.GetState() != battlepb.BattleCreationState_BATTLE_CREATION_ABSENT {
		return nil, errors.New("original node capability unknown or original creation not ABSENT, Create must not be sent")
	}
	if resp.GetRejectsNewBattles() {
		return nil, fmt.Errorf("battle node not accepting new rooms right now node=%d: %w", node.NodeId, errBattleNotAllocatable)
	}
	return resp, nil
}

// isBattleNotAllocatable 判定 CreateBattle 的 gRPC 错误是否为节点级准入拒绝(k8s-client-entry D82):
// 状态码 Unavailable 与消息 battle_not_allocatable 必须**同时精确**匹配。只看 Unavailable 不够 ——
// 连接断开、对端重启同样回 Unavailable,那时请求可能已送达、房间可能已建成。
func isBattleNotAllocatable(err error) bool {
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.Unavailable && st.Message() == battleNotAllocatableMessage
}

// createBattleRPC 是 createBattleFn 的生产实现。gRPC 状态错误必须原样返回、不在这里包装:
// 包装后 status.FromError 取到的消息是整段错误文本,isBattleNotAllocatable 判不中。
func createBattleRPC(endpoint string, req *battlepb.CreateBattleRequest) (*battlepb.CreateBattleResponse, error) {
	conn, err := discovery.DialEndpoint(endpoint)
	if err != nil {
		return nil, fmt.Errorf("dial battle node: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), createBattleTimeout)
	defer cancel()
	return battlepb.NewBattleNodeClient(conn).CreateBattle(ctx, req)
}

// teamAssignment 给一组成员分队,返回与 members 同下标的队号。5v5 读各成员
// 评分后按 assignBalancedTeams 蛇形平衡(§11;评分读失败者按默认分参与),
// 其余模式走 teamIndexFor 的成员序语义;1v1 再按 battle_id 决定两人是否对调。
func teamAssignment(svcCtx *svc.ServiceContext, mode matchpb.MatchMode, battleId uint64, members []uint64) []uint32 {
	if mode == matchpb.MatchMode_MATCH_MODE_5V5 {
		ratings := loadRatings(svcCtx, mode, members)
		teams := assignBalancedTeams(members, ratings)
		perMember := make([]string, 0, len(members))
		for i, pid := range members {
			perMember = append(perMember, fmt.Sprintf("%d=%s@t%d", pid, formatRating(ratings[pid]), teams[i]))
		}
		logx.Infof("[gather] 5v5 teams assigned by rating in snake order battle=%d members=%v", battleId, perMember)
		return teams
	}
	teams := make([]uint32, len(members))
	for i := range members {
		teams[i] = teamIndexFor(mode, i, len(members))
	}
	if mode == matchpb.MatchMode_MATCH_MODE_1V1 && len(members) == 2 {
		// 0 队不再恒归排在前面的锚点(等待最久者):按 battle_id 决定是否对调,同一局重放结果不变
		// (docs/design/global-match-hierarchical-pools.md §8)。切磋保持发起者在 0 队。
		flip := sideFlip(battleId)
		teams[0], teams[1] = teams[0]^flip, teams[1]^flip
	}
	return teams
}

// sideFlip 是 battle_id 经 splitmix64 终混后的最低位(0 或 1)。battle_id 现在已经打散,低位本身也均匀;
// 终混是 snowflake 时期留下的(当时低位是秒内序号,低并发时几乎恒为 0),保留它不依赖 id 的布局。
func sideFlip(battleId uint64) uint32 {
	x := battleId + 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return uint32((x ^ (x >> 31)) & 1)
}

// teamIndexFor 决定参与者的队伍编号:1v1/切磋语义不变(memberIndex 即队号,
// 前后两人各一队);5v5 不走这里(teamAssignment 按评分蛇形分队,§11;
// 这里保留"前半 team 0、后半 team 1"作为无评分时的成员序语义,D15);
// PVE 全员 0 队(怪物侧由 battle 节点按 DungeonTable 生成,恒为 1 队对手)。
func teamIndexFor(mode matchpb.MatchMode, memberIndex int, required int) uint32 {
	switch mode {
	case matchpb.MatchMode_MATCH_MODE_1V1, matchpb.MatchMode_MATCH_MODE_PVP_CHALLENGE:
		return uint32(memberIndex)
	case matchpb.MatchMode_MATCH_MODE_5V5, matchpb.MatchMode_MATCH_MODE_POLARITY_5V5, matchpb.MatchMode_MATCH_MODE_SEASON_TOURNAMENT:
		if required > 0 && memberIndex >= required/2 {
			return 1
		}
		return 0
	default:
		return 0
	}
}

// randomSeed 用 crypto/rand 生成引擎种子(设计文档 §5.4;引擎内所有随机
// 只走该种子驱动的确定性 RNG,宪法新增不变量 #5)。
func randomSeed() (uint64, error) {
	var buf [8]byte
	if _, err := cryptorand.Read(buf[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(buf[:]), nil
}
