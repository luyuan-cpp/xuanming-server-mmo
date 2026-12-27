package logic

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"match/internal/authority"
	"match/internal/constants"
	"match/internal/discovery"
	"match/internal/metrics"
	"match/internal/pkg/ctxkeys"
	"match/internal/svc"
	battlepb "proto/battle"
	pb "proto/match"
	"shared/generated/pb/table"
	"shared/serviceauth"
)

// globalJoin 是入队的提交路径（docs/design/global-match-hierarchical-pools.md §3、§5.4）：
//   - 票据记 home zone（角色归属），范围树按它逐级放宽；
//   - 计分模式（1V1 / 5V5）读不到评分就拒绝入队，不按默认分进池（计分池不能混进错误的分数）；
//   - 单人档（PVE_SOLO、PVE_TEAM 1 人档）入队提交后立即尝试成局，失败的票留给池写者兜底。
func globalJoin(l *JoinQueueLogic, in *pb.JoinQueueRequest, required uint32) (*pb.JoinQueueResponse, error) {
	parsed, e := uuid.Parse(in.RequestId)
	if e != nil || parsed == uuid.Nil || parsed.String() != in.RequestId {
		return nil, status.Error(codes.InvalidArgument, "invalid match request id")
	}
	held, e := l.svcCtx.Authority.Ticket(l.ctx, authoritativePlayerID(l.ctx, in.PlayerId))
	if e != nil {
		return nil, e
	}
	// 上一局结清了就先放票(限时,放不成只记日志)。没放掉的票由下面的提交点照旧按占用回答:这次请求不落意图,请求号不作废。
	releaseFinishedTicket(l.ctx, l.svcCtx, held)
	d, _ := ctxkeys.GetSessionDetails(l.ctx)
	binding := authority.SessionBinding(l.ctx, d)
	if binding == "" || in.RequestId == "" || len(in.RequestId) > 64 || in.NetworkPlanId == "" {
		return &pb.JoinQueueResponse{ErrorCode: constants.ErrProbeRequired, ErrorMessage: tipErr(constants.ErrProbeRequired)}, nil
	}
	if in.GetIsWuxingTower() || in.GetTrialVowMask() != 0 || in.GetTrialRestraintTier() != 0 {
		reqHigh := binary.BigEndian.Uint64(parsed[:8])
		reqLow := binary.BigEndian.Uint64(parsed[8:])
		key := &pb.MatchDirectIntentRecord{Kind: 1, OwnerId: d.PlayerId, RequestHigh: reqHigh, RequestLow: reqLow}
		payload, merr := proto.MarshalOptions{Deterministic: true}.Marshal(in)
		if merr != nil {
			return &pb.JoinQueueResponse{ErrorCode: constants.ErrInternal, ErrorMessage: tipErr(constants.ErrInternal)}, nil
		}
		directMode := in.Mode
		if in.GetIsWuxingTower() {
			directMode = pb.MatchMode_MATCH_MODE_PVE_SOLO
		}
		f, derr := reserveGlobalDirect(l.ctx, l.svcCtx, key, payload, directMode, in.BattleConfigId, []uint64{d.PlayerId}, directOptions{
			isWuxingTower:      in.GetIsWuxingTower(),
			trialVowMask:       in.GetTrialVowMask(),
			trialRestraintTier: in.GetTrialRestraintTier(),
		})
		if derr != nil {
			return joinRejection(derr, "trial_direct"), nil
		}
		if f != nil && f.State < 4 {
			launchGlobalFormation(l.svcCtx, f)
		}
		if in.GetIsWuxingTower() {
			metrics.ObserveGlobalFlow("join", "wuxing_tower_accepted")
		} else {
			metrics.ObserveGlobalFlow("join", "trial_vow_accepted")
		}
		return &pb.JoinQueueResponse{QueueTicket: f.GetOperationId()}, nil
	}

	home, e := l.svcCtx.Authority.PlayerHomeZone(l.ctx, d.PlayerId)
	if e != nil {
		l.Errorf("[match] PlayerHomeZone failed player=%d: %v", d.PlayerId, e)
		return &pb.JoinQueueResponse{ErrorCode: constants.ErrInternal, ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	var rating float64
	if isRatedMode(in.Mode) {
		// 读本模式的评分轨道:与写进票的 mode、成局后 CreateBattleRequest.match_mode、结算时结果的 match_mode 是同一个值。
		if rating, e = loadRating(l.svcCtx, in.Mode, d.PlayerId); e != nil {
			l.Errorf("[match] loadRating failed player=%d mode=%s: %v", d.PlayerId, in.Mode, e)
			return &pb.JoinQueueResponse{ErrorCode: constants.ErrInternal, ErrorMessage: tipErr(constants.ErrInternal)}, nil
		}
	}

	t := &pb.MatchAuthorityTicketRecord{PlayerId: d.PlayerId, Ticket: uuid.NewString(), RequestId: in.RequestId, Mode: uint32(in.Mode), ConfigId: in.BattleConfigId, TeamSize: required, ZoneId: home, RatingCenti: int64(math.Round(rating * 100))}
	if in.Mode == pb.MatchMode_MATCH_MODE_PVP_TEAM {
		t.TeamSize = required / 2
		if in.BattleConfigId == l.svcCtx.ActiveRanked().BattleConfigId() || in.GetCharacterPresetId() != 0 || in.GetPetPresetId() != 0 || in.GetRankedRuleVersion() != 0 {
			rankedRaw, rErr := l.svcCtx.Authority.ResolveSoloRankedContext(l.ctx, d.PlayerId, in.GetCharacterPresetId(), in.GetPetPresetId(), in.GetRankedRuleVersion(), t.TeamSize)
			if rErr != nil {
				return joinRejection(rErr, "ranked_context"), nil
			}
			t.RankedContext = rankedRaw
		}
	} else if in.Mode == pb.MatchMode_MATCH_MODE_SKILL_CLONE {
		t.TeamSize = required / 2
		if in.GetRankedRuleVersion() != 0 && in.GetRankedRuleVersion() != l.svcCtx.ActiveRanked().RuleVersion() {
			return joinRejection(authority.ErrRankedRuleVersionMismatch, "skill_clone_rule_version"), nil
		}
	} else if in.Mode == pb.MatchMode_MATCH_MODE_POLARITY_5V5 ||
		l.svcCtx.ActiveCatalog().BossTrialKind(in.BattleConfigId) == 5 ||
		((l.svcCtx.ActiveCatalog().BossTrialKind(in.BattleConfigId) == 10 ||
			l.svcCtx.ActiveCatalog().BossTrialKind(in.BattleConfigId) == 11) &&
			(in.GetCharacterPresetId() != 0 || in.GetPetPresetId() != 0)) {
		presetRaw, rErr := l.svcCtx.Authority.ResolveFreePresetContext(l.ctx, d.PlayerId, in.GetCharacterPresetId(), in.GetPetPresetId(), in.GetRankedRuleVersion(), t.TeamSize)
		if rErr != nil {
			return joinRejection(rErr, "free_preset_context"), nil
		}
		t.RankedContext = presetRaw
	}
	prepared, exit, pending, e := l.svcCtx.Authority.PrepareJoin(l.ctx, t, in, binding)
	if e != nil {
		return joinRejection(e, "prepare_join"), nil
	}
	if prepared.RequestId != in.RequestId {
		return &pb.JoinQueueResponse{QueueTicket: prepared.Ticket, ErrorCode: constants.ErrAlreadyQueued, ErrorMessage: tipErr(constants.ErrAlreadyQueued)}, nil
	}
	if pending && exit != nil {
		if e = closeCapturedSpectatorExit(l.ctx, l.svcCtx, exit); e != nil {
			l.Infof("[match] closeCapturedSpectatorExit pending player=%d: %v", d.PlayerId, e)
			return &pb.JoinQueueResponse{ErrorCode: constants.ErrInternal, ErrorMessage: tipErr(constants.ErrInternal)}, nil
		}
	}
	t = prepared
	old, created, e := l.svcCtx.Authority.Join(l.ctx, t, in.NetworkPlanId, binding)
	if e != nil {
		return joinRejection(e, "authority_join"), nil
	}
	metrics.ObserveGlobalFlow("join", "accepted")
	if !created && old.RequestId != in.RequestId {
		return &pb.JoinQueueResponse{QueueTicket: old.Ticket, ErrorCode: constants.ErrAlreadyQueued, ErrorMessage: tipErr(constants.ErrAlreadyQueued)}, nil
	}
	if created && old.State == 1 && old.TeamSize == 1 && old.Mode != uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM) && old.Mode != uint32(pb.MatchMode_MATCH_MODE_SKILL_CLONE) {
		claimImmediately(l.ctx, l.svcCtx, old)
	}
	return &pb.JoinQueueResponse{QueueTicket: old.Ticket}, nil
}

// joinRejection 把入队失败映射成客户端可区分的提示：探测问题让客户端重新探测，其余按服务端故障处理。
func joinRejection(err error, stage string) *pb.JoinQueueResponse {
	switch {
	case errors.Is(err, authority.ErrProbeRequired):
		return &pb.JoinQueueResponse{ErrorCode: constants.ErrProbeRequired, ErrorMessage: tipErr(constants.ErrProbeRequired)}
	case errors.Is(err, authority.ErrNoRegionWithinLatency):
		return &pb.JoinQueueResponse{ErrorCode: constants.ErrNoRegionWithinLatency, ErrorMessage: tipErr(constants.ErrNoRegionWithinLatency)}
	case errors.Is(err, authority.ErrRankedSeasonSettling):
		return &pb.JoinQueueResponse{ErrorCode: constants.ErrRankedSeasonSettling, ErrorMessage: tipErr(constants.ErrRankedSeasonSettling)}
	case errors.Is(err, authority.ErrRankedRuleVersionMismatch):
		return &pb.JoinQueueResponse{ErrorCode: constants.ErrRankedRuleVersionMismatch, ErrorMessage: tipErr(constants.ErrRankedRuleVersionMismatch)}
	case errors.Is(err, authority.ErrRankedPresetInvalid):
		return &pb.JoinQueueResponse{ErrorCode: constants.ErrRankedPresetInvalid, ErrorMessage: tipErr(constants.ErrRankedPresetInvalid)}
	// 票或别的入场占用还没放(上一局没结清、已在排队、整队或历练占着)是业务拒绝,不是故障:不打错误日志,不回内部错误。
	// 建房的票先判:ErrTicketInBattle 也是 ErrMatchEntryOccupied。
	case errors.Is(err, authority.ErrTicketInBattle):
		return &pb.JoinQueueResponse{ErrorCode: constants.ErrInBattle, ErrorMessage: tipErr(constants.ErrInBattle)}
	case errors.Is(err, authority.ErrMatchEntryOccupied):
		return &pb.JoinQueueResponse{ErrorCode: constants.ErrAlreadyQueued, ErrorMessage: tipErr(constants.ErrAlreadyQueued)}
	default:
		logx.Errorf("[match] global join failed stage=%s: %v", stage, err)
		return &pb.JoinQueueResponse{ErrorCode: constants.ErrInternal, ErrorMessage: tipErr(constants.ErrInternal)}
	}
}

// directOptions 点名成局(切磋、活动、整队直接开战、帮会帮战)的附加参数。
type directOptions struct {
	// teamID 整队直接开战的队伍 id,写进每名成员的票据。
	teamID uint64
	// activityContext 非空:写进成局原件,建房时原样放进 CreateBattleRequest.activity_context。
	activityContext *battlepb.BattleActivityContext
	// tournamentContext 非空:写进成局原件,建房时原样放进 CreateBattleRequest.tournament_context(V2 BO3/五行灵脉)。
	tournamentContext *battlepb.TournamentBattleContext
	// memberTeams 非空:显式按玩家指定的阵营(0/1),写入 f.Members.TeamIndex 供 claimTx 与 gatherTeamAssignment 保留。
	memberTeams map[uint64]uint32
	// rankedContext 非空:写进成局原件（如道友切磋坊公平 3×3 免费模板, season_id=0, use_free_preset=true）。
	rankedContext *battlepb.RankedMatchContext
	// customDuelRules 非空:写进成局原件,建房时原样放进 PrepareBattleRequest / CreateBattleRequest。
	customDuelRules *battlepb.CustomDuelRules
	// isWuxingTower 为真:五行幻境单人周常爬塔,由 Scene 权威注入层数与符印上下文。
	isWuxingTower bool
	// trialVowMask 非 0:五行试炼志 V3 自选试炼誓约位图（bit 0..3）。
	trialVowMask uint32
	// trialRestraintTier 非 0:以弱胜强 V1 自愿压面板「束修破境」档位（1..3）。
	trialRestraintTier uint32
	// jianghuDuelContext 非空:天墉生死状一期开局上下文。成局时由 freezeJianghuCaptainOwners 补上双方队长归属修订号再写进成局原件,
	// 建房时原件里的这份原样放进 CreateBattleRequest;本字段传入的对象不改(它的确定性序列化是点名成局意图的幂等载荷)。
	jianghuDuelContext *battlepb.JianghuDuelBattleContext
	// tacticalPuzzleContext 非空:万象残局坊开局冻结上下文，原样写入 CreateBattleRequest。
	tacticalPuzzleContext *battlepb.TacticalPuzzleBattleContext
}

func reserveGlobalDirect(ctx context.Context, s *svc.ServiceContext, key *pb.MatchDirectIntentRecord, payload []byte, mode pb.MatchMode, config uint32, members []uint64, opts directOptions) (*pb.MatchFormationRecord, error) {
	if old, original, e := s.Authority.FindDirect(ctx, key); e != nil {
		return nil, e
	} else if old != nil {
		if !bytes.Equal(original, payload) {
			return nil, errors.New("same business intent has different battle launch content")
		}
		return old, nil
	}
	prepared, err := s.Authority.DirectAdmission(ctx, key)
	if err != nil {
		return nil, err
	}
	var f *pb.MatchFormationRecord
	var group []*pb.MatchAuthorityTicketRecord
	if prepared == nil || !prepared.ExitPrepared {
		f, group, err = buildGlobalDirect(ctx, s, mode, config, members, nil, opts)
		if err != nil {
			return nil, err
		}
	}
	prepared, err = s.Authority.PrepareDirectAdmission(ctx, key, payload, f, group)
	if err != nil {
		return nil, err
	}
	return resumeGlobalDirectAdmission(ctx, s, prepared)
}

func buildGlobalDirect(ctx context.Context, s *svc.ServiceContext, mode pb.MatchMode, config uint32, members []uint64, tickets map[uint64]string, opts directOptions) (*pb.MatchFormationRecord, []*pb.MatchAuthorityTicketRecord, error) {
	n, e := s.Authority.Now(ctx)
	if e != nil {
		return nil, nil, e
	}
	lat := map[uint64]map[uint32]uint32{}
	profiles := map[uint64]*pb.MatchNetworkProfile{}
	if _, e = releaseFinishedTickets(ctx, s, members...); e != nil {
		return nil, nil, e
	}
	for _, pid := range members {
		p, expires, e := s.Authority.Profile(ctx, pid)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return nil, nil, e
		}
		if e != nil || expires <= n {
			return nil, nil, fmt.Errorf("member region probe expired: %w", authority.ErrProbeRequired)
		}
		profiles[pid] = p
		lat[pid] = authority.Latencies(p, n, s.Config.GlobalMatch.HardLatencyMs)
	}
	// 点名成局（切磋、活动、整队直接开战）名单固定：在全员硬延迟内、且有可分配节点的机房里，
	// 选全员最大 RTT 最小者，其次 RTT 之和，再次机房号；机房内按负载选节点（battleplace）。
	nodes := s.BattleNodes.Snapshot()
	var region uint32
	bestMax, bestSum := uint32(math.MaxUint32), uint64(math.MaxUint64)
	for candidate := range s.Placement.Regions(nodes) {
		maxRTT := uint32(0)
		sum := uint64(0)
		eligible := true
		for _, pid := range members {
			rtt, ok := lat[pid][candidate]
			if !ok {
				eligible = false
				break
			}
			maxRTT = max(maxRTT, rtt)
			sum += uint64(rtt)
		}
		if eligible && (maxRTT < bestMax || (maxRTT == bestMax && (sum < bestSum || (sum == bestSum && candidate < region)))) {
			region, bestMax, bestSum = candidate, maxRTT, sum
		}
	}
	// 战斗按整局选轨道(发布轨道设计 §2.6):全员档案都是 canary 才先在 canary battle 节点里选,机房仍是上面按 stable 节点定的那个。
	memberProfiles := make([]*pb.MatchNetworkProfile, 0, len(members))
	for _, pid := range members {
		memberProfiles = append(memberProfiles, profiles[pid])
	}
	target, found := pickBattleNode(s, battleTrackOf(memberProfiles), nodes, region)
	if region == 0 || !found {
		return nil, nil, fmt.Errorf("no common data center for every member: %w", authority.ErrNoRegionWithinLatency)
	}
	id, e := s.BattleIDGen.Generate()
	if e != nil {
		return nil, nil, e
	}
	// ReleaseTrack 记选中节点的轨道:canary 局退回 stable 节点时就是 stable,观战按它判(发布轨道设计 §2.6)。
	f := &pb.MatchFormationRecord{BattleId: id, OperationId: uuid.NewString(), PhysicalRegion: target.PhysicalRegion, TargetNodeId: target.NodeId, TargetInstanceId: target.NodeUuid, TargetEndpoint: target.Endpoint, Mode: uint32(mode), ConfigId: config, ReleaseTrack: target.Track.String()}
	if opts.activityContext != nil {
		f.ActivityContext, e = proto.Marshal(opts.activityContext)
		if e != nil {
			return nil, nil, e
		}
	}
	if opts.tournamentContext != nil {
		f.TournamentContext, e = proto.MarshalOptions{Deterministic: true}.Marshal(opts.tournamentContext)
		if e != nil {
			return nil, nil, e
		}
	}
	if opts.rankedContext != nil {
		f.RankedContext, e = proto.MarshalOptions{Deterministic: true}.Marshal(opts.rankedContext)
		if e != nil {
			return nil, nil, e
		}
		f.RankedSeasonId = opts.rankedContext.GetSeasonId()
	}
	if opts.customDuelRules != nil {
		f.CustomDuelRules, e = proto.MarshalOptions{Deterministic: true}.Marshal(opts.customDuelRules)
		if e != nil {
			return nil, nil, e
		}
	}
	f.IsWuxingTower = opts.isWuxingTower
	f.TrialVowMask = opts.trialVowMask
	f.TrialRestraintTier = opts.trialRestraintTier
	if opts.jianghuDuelContext != nil {
		var frozen *battlepb.JianghuDuelBattleContext
		if frozen, e = freezeJianghuCaptainOwners(opts.jianghuDuelContext, profiles); e != nil {
			return nil, nil, e
		}
		f.JianghuDuelContext, e = proto.MarshalOptions{Deterministic: true}.Marshal(frozen)
		if e != nil {
			return nil, nil, e
		}
	}
	if opts.tacticalPuzzleContext != nil {
		f.TacticalPuzzleContext, e = proto.MarshalOptions{Deterministic: true}.Marshal(opts.tacticalPuzzleContext)
		if e != nil {
			return nil, nil, e
		}
	}
	var group []*pb.MatchAuthorityTicketRecord
	for _, pid := range members {
		ticket := tickets[pid]
		if ticket == "" {
			ticket = uuid.NewString()
		}
		if opts.memberTeams != nil {
			f.Members = append(f.Members, &pb.MatchFormationMember{
				PlayerId:  pid,
				Ticket:    ticket,
				TeamIndex: opts.memberTeams[pid],
			})
		}
		group = append(group, &pb.MatchAuthorityTicketRecord{PlayerId: pid, Ticket: ticket, RequestId: f.OperationId, Mode: uint32(mode), ConfigId: config, TeamSize: uint32(len(members)), TeamId: opts.teamID, OwnerAccount: profiles[pid].OwnerAccount, OwnerRevision: profiles[pid].OwnerRevision, RatingCenti: ratingSnapshotCenti(s, mode, pid)})
	}
	return f, group, nil
}

// freezeJianghuCaptainOwners 回一份带双方队长归属修订号的生死状上下文副本,写进成局原件。
//
// 修订号取自 profiles,与下面写进票据的是同一份:入场事务(PrepareDirectAdmission)持全员护栏副本行锁,按票据上的归属逐人核对,
// 对不上整笔拒绝,所以随成局一起提交的这两个值就是对局时刻的主人。个人恩怨录入账只认它们(applyJianghuDuelResult),
// 不在结果到达时再查:那时角色可能已经过户,查到的是别人。
//
// 不改调用方传入的原件:它的确定性序列化是点名成局意图的幂等载荷(reserveGlobalDirect 按字节比对),重试时必须逐字节相同,
// 而修订号只有到成局这一步才读得到。
func freezeJianghuCaptainOwners(duelCtx *battlepb.JianghuDuelBattleContext, profiles map[uint64]*pb.MatchNetworkProfile) (*battlepb.JianghuDuelBattleContext, error) {
	challengerRevision := profiles[duelCtx.GetChallengerCaptainId()].GetOwnerRevision()
	targetRevision := profiles[duelCtx.GetTargetCaptainId()].GetOwnerRevision()
	if challengerRevision == 0 || targetRevision == 0 {
		return nil, errors.New("jianghu duel captain is missing from the formation or has no owner revision")
	}
	frozen := proto.Clone(duelCtx).(*battlepb.JianghuDuelBattleContext)
	frozen.ChallengerCaptainOwnerRevision = challengerRevision
	frozen.TargetCaptainOwnerRevision = targetRevision
	return frozen, nil
}

func releaseGlobalFinished(ctx context.Context, s *svc.ServiceContext, t *pb.MatchAuthorityTicketRecord) (bool, error) {
	// 原实例消失/内存墓碑都不能证明个人到账；旧协议保持UNKNOWN。
	if s.RefreshBattleSettlement != nil {
		if err := s.RefreshBattleSettlement(ctx, t); err != nil {
			return false, err
		}
	}
	return s.Authority.ReleaseCompletedReady(ctx, t)
}

// 入口的抢先放票:每个只认空票的入口在占用判定之前,把上一局结算已经执行、只是票还没放的当场放掉。
// 不能让玩家等后台巡检(global_ready.go):它要扫遍全部已建房的票,一圈多长随在打的局数走。
//
// 这是抢先做的一步,不是判定:放不成(收件箱慢或没答上来、角色正冻结、超时)只记一行日志,入口照旧按没放的票判占用,
// 结论与没有这一步时相同。全部入口共用下面这组函数(docs/design/cross-zone-matchmaking.md 文末 2026-12-13 一节):
// 手里已经读到票的用 releaseFinishedTicket(入队、查排队状态、活动与帮战的预检),按名单读票的用 releaseFinishedTickets。

// finishedTicketReleaseBudget 是一次入口调用里抢先放票的时间上限,整份名单共用;调用方有截止时间时最多用掉剩下的一半,
// 后面真正的占用判定总有时间跑。正常放一张票是一次收件箱查询加一个短事务,几十毫秒。
const finishedTicketReleaseBudget = 500 * time.Millisecond

func finishedTicketReleaseContext(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := finishedTicketReleaseBudget
	if deadline, bounded := ctx.Deadline(); bounded {
		budget = min(budget, time.Until(deadline)/2)
	}
	return context.WithTimeout(ctx, budget)
}

// tryReleaseFinished 在 call 给的时间里放一张 state=3 的票,放成了把 ticket.State 改成 4。
// 出了错只记日志、回 false:同一份名单后面的人不必再试。结算还没执行不算出错,回 true。
func tryReleaseFinished(call context.Context, s *svc.ServiceContext, ticket *pb.MatchAuthorityTicketRecord) bool {
	released, err := releaseGlobalFinished(call, s, ticket)
	if err != nil {
		logx.WithContext(call).Errorf("[match] Finished ticket not released at entry; it stays held: player=%d battle=%d err=%v", ticket.PlayerId, ticket.FormationId, err)
		return false
	}
	if released {
		ticket.State = 4
	}
	return true
}

// releaseFinishedTicket 放调用方已经读到的这一张票:是 3 就限时放一次,放成了 ticket.State 变成 4;没有票或不是 3 什么都不做。
func releaseFinishedTicket(ctx context.Context, s *svc.ServiceContext, ticket *pb.MatchAuthorityTicketRecord) {
	if ticket.GetState() != 3 {
		return
	}
	call, cancel := finishedTicketReleaseContext(ctx)
	defer cancel()
	tryReleaseFinished(call, s, ticket)
}

// releaseFinishedTickets 按名单读票并放票,整份名单共用一段时间;有一张出错就不再试后面的人。只有读票失败才回错误。
// 回每个人当前的票,没有票的人不在里面;结算还没执行的照样是 state=3。
func releaseFinishedTickets(ctx context.Context, s *svc.ServiceContext, players ...uint64) (map[uint64]*pb.MatchAuthorityTicketRecord, error) {
	call, cancel := finishedTicketReleaseContext(ctx)
	defer cancel()
	tickets := make(map[uint64]*pb.MatchAuthorityTicketRecord, len(players))
	trying := true
	for _, player := range players {
		ticket, err := s.Authority.ObservedTicket(ctx, player)
		if err != nil {
			return nil, err
		}
		if ticket == nil {
			continue
		}
		tickets[player] = ticket
		if ticket.State == 3 && trying {
			trying = tryReleaseFinished(call, s, ticket)
		}
	}
	return tickets, nil
}

func runGlobalRound(ctx context.Context, s *svc.ServiceContext) {
	ctx, cancelRound := context.WithTimeout(ctx, 30*time.Second)
	defer cancelRound()
	// 到期终局恢复(成功开房的 state4 等不在 Pending 里的成局)在独立循环 match.global.outcome.recover 里跑
	// (global_outcome_recover.go,2026-10-30):撮合轮不再调用它,也不碰它的翻页游标。
	pending, e := s.Authority.Pending(ctx)
	if e != nil {
		logx.Error("global match recovery query failed")
		return
	}
	// Pending 只回本副本负责的片(按 battle_id 分片,在 SQL 里过滤,见 authority/work_owner.go),副本之间不再抢同一批,
	// 一个副本的积压也挡不住别的副本。恢复的正确性只靠 AcquireWork 的工作租约与行锁,归属只是分工。
	for _, f := range pending {
		launchGlobalFormation(s, f)
	}
}

// launchGlobalFormation 为已提交的成局占一个备战槽并在后台推进；占不到槽就留给下一轮 Pending 恢复。
func launchGlobalFormation(s *svc.ServiceContext, f *pb.MatchFormationRecord) {
	if s.GlobalGatherSlots == nil {
		_ = s.RunRelay(func() error { runPlacedFormation(s, f); return nil })
		return
	}
	select {
	case s.GlobalGatherSlots <- struct{}{}:
	default:
		return
	}
	launchReservedFormation(s, f)
}

// launchReservedFormation 推进一个已经占好备战槽的成局，结束时释放槽。
func launchReservedFormation(s *svc.ServiceContext, f *pb.MatchFormationRecord) {
	if !s.LaunchRelayTask("match.global.gather", func() { defer func() { <-s.GlobalGatherSlots }(); runPlacedFormation(s, f) }) {
		<-s.GlobalGatherSlots
	}
}

// runPlacedFormation 在机房选点器里记一笔在途，再推进成局；在途数让同一机房的后续成局摊到别的节点。
func runPlacedFormation(s *svc.ServiceContext, f *pb.MatchFormationRecord) {
	if s.Placement != nil {
		s.Placement.Started(f.TargetInstanceId)
		defer s.Placement.Finished(f.TargetInstanceId)
	}
	runGlobalFormation(s, f)
}

func runGlobalFormation(s *svc.ServiceContext, f *pb.MatchFormationRecord) {
	metrics.ObserveGlobalFlow("recover", "attempt")
	ctx, cancel := context.WithTimeout(context.Background(), 110*time.Second)
	defer cancel()
	var acquireErr error
	f, acquireErr = s.Authority.AcquireWork(ctx, f.BattleId)
	if acquireErr != nil {
		if !errors.Is(acquireErr, authority.ErrWorkLease) && !errors.Is(acquireErr, authority.ErrAwaitingExpiredOutcome) {
			s.HoldRelay(acquireErr)
		}
		return
	}
	if f.State == 1 {
		var actx *battlepb.BattleActivityContext
		if len(f.ActivityContext) > 0 {
			actx = &battlepb.BattleActivityContext{}
			if proto.Unmarshal(f.ActivityContext, actx) != nil {
				return
			}
		}
		runFormationGather(s, f, actx)
		return
	}
	if len(f.CreateRequest) == 0 {
		if globalDestroy(s.Authority, f) {
			globalAbortPrepared(s, f)
		}
		return
	}
	conn, e := discovery.DialEndpoint(f.TargetEndpoint)
	if e != nil {
		s.HoldRelay(errors.New("match external outcome UNKNOWN"))
		s.HoldRelay(s.Authority.Unknown(ctx, f))
		return
	}
	client := battlepb.NewBattleNodeClient(conn)
	qctx, qcancel := context.WithTimeout(ctx, 3*time.Second)
	result, e := client.QueryBattleCreation(qctx, &battlepb.QueryBattleCreationRequest{BattleId: f.BattleId, PlacementOperationId: f.OperationId, TargetInstanceId: f.TargetInstanceId})
	qcancel()
	if e != nil || result.State == battlepb.BattleCreationState_BATTLE_CREATION_UNKNOWN {
		metrics.ObserveGlobalFlow("recover", "unknown")
		s.HoldRelay(errors.New("match external outcome UNKNOWN"))
		s.HoldRelay(s.Authority.Unknown(ctx, f))
		if e != nil || result.GetTargetInstanceId() == "" {
			// 问不到原执行实例,或回了空包(原地址上应答的不是原实例):记成可疑,由取证循环确认后提前作废(global_instance_loss.go)。
			// 建房途中 battle 崩溃的局没有客户端来补签(它们没拿到过战斗服地址),match 重启后只有这里能触发(2026-12-10 事故 A2)。
			// 放在 Unknown 之后:本轮对成局行的写已经做完,不与取证循环的作废事务交错。
			suspectBattleInstanceLoss(s, f.BattleId)
		}
		return
	}
	if result.State == battlepb.BattleCreationState_BATTLE_CREATION_PRESENT {
		if f.OutcomeProtocolVersion != 1 || result.GetTargetInstanceId() != f.TargetInstanceId {
			s.HoldRelay(errors.New("match external outcome UNKNOWN"))
			s.HoldRelay(s.Authority.Unknown(ctx, f))
			return
		}
		if e = s.Authority.RecordBattleAdopted(ctx, f, result.TargetInstanceId, result.AdoptedOutcomeProtocolVersion); e != nil {
			s.HoldRelay(e)
			return
		}
		if result.AdoptedOutcomeProtocolVersion != 1 {
			s.HoldRelay(errors.New("match external outcome UNKNOWN"))
			s.HoldRelay(s.Authority.Unknown(ctx, f))
			return
		}
		metrics.ObserveGlobalFlow("recover", "present")
		s.HoldRelay(s.Authority.Finish(ctx, f, true))
		return
	}
	if result.State == battlepb.BattleCreationState_BATTLE_CREATION_ABORTED {
		globalAbortPrepared(s, f)
		return
	}
	request := &battlepb.CreateBattleRequest{}
	if proto.Unmarshal(f.CreateRequest, request) != nil {
		s.HoldRelay(errors.New("match external outcome UNKNOWN"))
		s.HoldRelay(s.Authority.Unknown(ctx, f))
		return
	}
	n, e := s.Authority.Now(ctx)
	if e != nil {
		return
	}
	if n < request.AdmitBeforeMs {
		// 只重放发起前已持久的v1能力原件；不向旧实例补发或追认历史0。
		if f.OutcomeProtocolVersion != 1 || f.PreflightSupportedVersion != 1 || f.PreflightInstanceId != f.TargetInstanceId || request.OutcomeProtocolVersion != 1 || result.GetTargetInstanceId() != f.TargetInstanceId || result.GetSupportedOutcomeProtocolVersion() != 1 {
			s.HoldRelay(errors.New("match external outcome UNKNOWN"))
			s.HoldRelay(s.Authority.Unknown(ctx, f))
			return
		}
		// rooms 与 e 用赋值而不是 :=:下面的 errors.As 要看到的是这次建房的错误,不能被 if 里的同名变量遮蔽。
		var rooms uint32
		if rooms, e = createBattle(discovery.NodeEntry{NodeId: f.TargetNodeId, NodeUuid: f.TargetInstanceId, Endpoint: f.TargetEndpoint, PhysicalRegion: f.PhysicalRegion}, request); e == nil {
			// 负载随应答捎回(R6):恢复路径重放建房成功,同样记下节点此刻的房间数。
			if s.Placement != nil {
				s.Placement.Observe(f.TargetInstanceId, rooms)
			}
			if e = s.Authority.RecordBattleAdopted(ctx, f, f.TargetInstanceId, 1); e == nil {
				s.HoldRelay(s.Authority.Finish(ctx, f, true))
			} else {
				s.HoldRelay(e)
			}
			return
		}
		var adoption *outcomeAdoptionError
		if errors.As(e, &adoption) {
			s.HoldRelay(s.Authority.RecordBattleAdopted(ctx, f, adoption.instance, adoption.version))
			s.HoldRelay(errors.New("match external outcome UNKNOWN"))
			s.HoldRelay(s.Authority.Unknown(ctx, f))
			return
		}
	}
	if globalDestroy(s.Authority, f) {
		globalAbortPrepared(s, f)
	} else {
		s.HoldRelay(errors.New("match external outcome UNKNOWN"))
		s.HoldRelay(s.Authority.Unknown(ctx, f))
	}
}

// formationDestroyAuthority 是 globalDestroy 对成局权威的全部依赖，生产实现就是 *authority.Store。
// 收窄成接口只为测试隔离（2026-10-22 评审补，social-match-battle#0）：「无原件不等目标 Battle」这条短路
// 要有一条不起 TiDB、不起 Battle 的回归（global_destroy_test.go）。
type formationDestroyAuthority interface {
	CreateIntentPersisted(ctx context.Context, work *pb.MatchFormationRecord) (bool, error)
	battleAdoptionRecorder
}

// battleAdoptionRecorder 是 tombstoneAndConfirmAborted 查到房间在时记采用版本、提交 state 4 要的能力。
type battleAdoptionRecorder interface {
	RecordBattleAdopted(ctx context.Context, work *pb.MatchFormationRecord, instance string, version uint32) error
	Finish(ctx context.Context, work *pb.MatchFormationRecord, success bool) error
}

// globalDestroy 返回 true 表示原 operation 已确定不会在目标 Battle 上建房，调用方才可按发房前失败收尾。
// 只是判定，不提交任何释放：释放与计数在 globalAbortPrepared。
// true 有两种来源，不能混用：本代租约下没有 Create 原件（不问 Battle），或原件已持久且原实例回 ABORTED。
// 只认第二种的调用方（提前 ABORT）直接调 tombstoneAndConfirmAborted，不经这里的短路。
func globalDestroy(store formationDestroyAuthority, f *pb.MatchFormationRecord) bool {
	check, stop := context.WithTimeout(context.Background(), 3*time.Second)
	intentPersisted, err := store.CreateIntentPersisted(check, f)
	stop()
	if err != nil {
		return false
	}
	if !intentPersisted {
		// 2026-10-22 修复（social-match-battle#0）：本代租约下没有 Create 原件，就证明原 operation 从未、
		// 也不会再发出 Create（见 CreateIntentPersisted），目标 Battle 上不可能有这局，不必等它应答。
		// 原先这里要求目标实例回 ABORTED：实例从注册中心消失、拨号或查询失败、同端点换了新 UUID
		// （目标 UUID 不符时 Battle 直接空回包）都拿不到，state 2 票据就被永久卡住。
		// 真正的释放仍是 globalAbortPrepared → Finish(false)，它在行锁内复核同一租约且仍无原件。
		return true
	}
	return tombstoneAndConfirmAborted(store, f)
}

// tombstoneAndConfirmAborted 只问原执行实例、不看 SQL：向原 TargetInstanceId 发 DestroyBattle（原 operation，
// reason=global_match_abort_if_absent），再查询同一 operation。Battle 在逻辑线程里对尚无房间的原操作立拒收墓碑、
// 有房间则忽略，所以只有查到 ABORTED 且回显的实例就是原 TargetInstanceId 才返回 true：原实例上这份 Create 现在没建、
// 墓碑保留期内也建不了。拨号或任一 RPC 失败、实例不符（Battle 空回包）、UNKNOWN、PRESENT 都返回 false。
// PRESENT 且实例相符时按既有规则记采用版本，采用 1 则提交 state 4。2026-11-05 从 globalDestroy 拆出（评审修正）：
// 提前 ABORT 的证据只能来自这里，不能借 globalDestroy「无原件」那条不问 Battle 的 true。
// 两次 RPC 本身在 askOriginalInstance（截止作废取证复用同一次交互，global_deadline_evidence.go）；DestroyBattle 失败一律返回 false。
func tombstoneAndConfirmAborted(store battleAdoptionRecorder, f *pb.MatchFormationRecord) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	answer := askOriginalInstance(ctx, f)
	if answer.destroyErr != nil || answer.queryErr != nil {
		return false
	}
	q := answer.query
	if q.State == battlepb.BattleCreationState_BATTLE_CREATION_PRESENT {
		if f.OutcomeProtocolVersion == 1 && q.GetTargetInstanceId() == f.TargetInstanceId {
			if e := store.RecordBattleAdopted(ctx, f, q.TargetInstanceId, q.AdoptedOutcomeProtocolVersion); e == nil && q.AdoptedOutcomeProtocolVersion == 1 {
				_ = store.Finish(ctx, f, true)
			}
		}
	}
	return q.State == battlepb.BattleCreationState_BATTLE_CREATION_ABORTED && q.GetTargetInstanceId() == f.TargetInstanceId
}

// 薄协议适配与全局编排同层；唯一业务提交点仍为Authority原事务。
func CommitBattleOutcome(ctx context.Context, s *svc.ServiceContext, in *pb.CommitBattleOutcomeRequest) (*pb.CommitBattleOutcomeResponse, error) {
	if details, client := ctxkeys.GetSessionDetails(ctx); client && details != nil {
		return nil, status.Error(codes.PermissionDenied, "clients cannot commit an internal battle outcome")
	}
	if s == nil || s.BattleOutcomeAuth == nil {
		return nil, status.Error(codes.Unavailable, "battle outcome dedicated signer not wired")
	}
	method := pb.MatchInternal_CommitBattleOutcome_FullMethodName
	caller, err := s.BattleOutcomeAuth.Verify(ctx, method, in)
	if err != nil || caller != "battle" {
		return nil, status.Error(codes.PermissionDenied, "Battle original outcome proof invalid")
	}
	digest, err := serviceauth.Digest(in)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "outcome original invalid")
	}
	decision, err := s.Authority.CommitBattleOutcome(ctx, in)
	if err != nil {
		if errors.Is(err, authority.ErrBattleOutcomeOriginal) {
			// battle_id 与校验原因只进正文(2026-11-05):值班要据此定位是哪一局、哪条规则。
			logx.Errorf("metric=match_terminal_outcome_rejected reason=original_conflict battle_id=%d: %v", in.GetBattleId(), err)
			return nil, status.Error(codes.FailedPrecondition, "outcome original has a permanent conflict")
		}
		logx.Errorf("metric=match_terminal_outcome_unconfirmed reason=storage_or_transport battle_id=%d: %v", in.GetBattleId(), err)
		return nil, status.Error(codes.Unavailable, "original outcome commit not yet confirmed")
	}
	// 终局已落库,这场的观战数据不再需要。尽力而为,失败只记日志,不影响终局回执。
	releaseSpectateOnOutcome(s, in.GetBattleId())
	out := &pb.CommitBattleOutcomeResponse{Decision: decision, RequestDigest: digest}
	if err = serviceauth.Sign(method+"/reply", out, "match", s.BattleOutcomeSecret, uint64(time.Now().UnixMilli())); err != nil {
		return nil, status.Error(codes.Unavailable, "outcome receipt cannot be signed")
	}
	return out, nil
}

// 补签只读持久创建意图，Redis投影丢失不构成“战斗已结束”的证据。
func globalRequestBattleTicket(ctx context.Context, s *svc.ServiceContext, pid, id uint64) (*battlepb.RequestBattleTicketResponse, error) {
	observerOperation, authErr := s.Authority.AuthorizeBattleTicket(ctx, pid, id)
	if authErr != nil {
		return nil, authErr
	}
	f, e := s.Authority.Formation(ctx, id)
	if errors.Is(e, sql.ErrNoRows) {
		return &battlepb.RequestBattleTicketResponse{ErrorMessage: tipErr(uint32(table.CommonError_kInvalidParameter))}, nil
	}
	if e != nil {
		return nil, e
	}
	// battle 自己验证参战者和已登记观众，SQL 落点不依赖 Redis 展示索引。
	if f.State == 5 {
		return &battlepb.RequestBattleTicketResponse{ErrorMessage: tipErr(uint32(table.CommonError_kInvalidParameter))}, nil
	}
	conn, e := discovery.DialEndpoint(f.TargetEndpoint)
	if e != nil {
		return nil, e
	}
	qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	client := battlepb.NewBattleNodeClient(conn)
	q, e := client.QueryBattleCreation(qctx, &battlepb.QueryBattleCreationRequest{BattleId: id, PlacementOperationId: f.OperationId, TargetInstanceId: f.TargetInstanceId})
	if e != nil {
		// 问不到原执行实例:它也许已经不在了。记成可疑,由取证循环确认后提前作废(global_instance_loss.go);这一次的回包不变。
		suspectBattleInstanceLoss(s, id)
		return nil, e
	}
	if q.GetTargetInstanceId() == "" {
		// 回了空包:原地址上应答的不是原实例(battle 对不符的实例号不回显)。同样记成可疑。
		suspectBattleInstanceLoss(s, id)
	}
	if q.State == battlepb.BattleCreationState_BATTLE_CREATION_UNKNOWN || f.State < 2 {
		return &battlepb.RequestBattleTicketResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
	}
	if q.State != battlepb.BattleCreationState_BATTLE_CREATION_PRESENT {
		if f.State != 4 && q.State != battlepb.BattleCreationState_BATTLE_CREATION_ABORTED {
			return &battlepb.RequestBattleTicketResponse{ErrorMessage: tipErr(constants.ErrInternal)}, nil
		}
		return &battlepb.RequestBattleTicketResponse{ErrorMessage: tipErr(uint32(table.CommonError_kInvalidParameter))}, nil
	}
	r, e := client.IssueBattleTicket(qctx, &battlepb.IssueBattleTicketRequest{BattleId: id, PlayerId: pid, SpectatorOperationId: observerOperation, TargetInstanceId: f.TargetInstanceId})
	if e != nil {
		return nil, e
	}
	return &battlepb.RequestBattleTicketResponse{ErrorMessage: r.ErrorMessage, Assignment: r.Assignment}, nil
}

// globalAbortPrepared 收尾发房前失败的成局。culprits 是确定由自己导致失败的成员(0 忽略):
// 没有 Create 原件时,肇事者(他在整队里就是整队)出局、其余成员回队(authority.FinishFailed);有原件时等唯一 SQL 终局。
// 两条分支解冻时都不要求 scene 跳过生死状银两退还:退费只有 scene 一条通道(数据覆写审计 r2 第 4 轮)。
func globalAbortPrepared(s *svc.ServiceContext, f *pb.MatchFormationRecord, culprits ...uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	latest, e := s.Authority.Formation(ctx, f.BattleId)
	cancel()
	if e != nil || latest.RetryAtMs != f.RetryAtMs {
		return
	}
	f = latest
	var prepared []preparedMember
	for _, m := range f.Prepared {
		prepared = append(prepared, preparedMember{playerId: m.PlayerId, sceneEndpoint: m.Endpoint})
	}
	if len(f.CreateRequest) != 0 {
		// 已发房的runtime ABORTED也不能先释放原票；仅唯一SQL ABORT允许清原备战。
		// UNKNOWN等原工作租约/固定deadline巡检收尾，COMPLETE仍等待个人APPLIED。
		// 2026-11-05:原执行实例能证明这份 Create 没建、以后也不会再建时,先争提前 ABORT,不等截止(global_no_room_abort.go)。
		decision, err := abortProvablyNoRoom(s.Authority, f)
		if err == nil && decision != pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_ABORT {
			terminalCtx, terminalCancel := context.WithTimeout(context.Background(), 3*time.Second)
			decision, err = s.Authority.RecoverExpiredOutcome(terminalCtx, f)
			terminalCancel()
		}
		s.HoldRelay(err)
		if err == nil && decision == pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_ABORT {
			// CreateRequest 已落库并提交唯一 SQL ABORT：终局发件箱会向 scene 投递 BATTLE_OUTCOME_VOID，
			// 由 scene 侧 OnBattlePrepareCancelled / OnBattleVoid 原子单次退还普通战书银两并清零标记(match 不发退费邮件)。
			cancelPrepared(s, prepared, f.BattleId)
		} else if err == nil {
			// 这一次没能作废(准入还没关、原实例没应答,或原实例答房间在、这一局刚被记成开打)。原实例若已经不在,不必等到截止:记成可疑,取证循环只做只读查询,
			// 原实例应答就撤出,确认不在就提前作废(global_instance_loss.go)。备战中的成员由作废结算解冻。
			suspectBattleInstanceLoss(s, f.BattleId)
		}
		return
	}
	check, stop := context.WithTimeout(context.Background(), 3*time.Second)
	e = s.Authority.CheckWork(check, f)
	stop()
	if e != nil {
		return
	}
	// 无 CreateRequest:scene 按存档里的待退标记在线退普通战书银两;没扣过费的 scene 侧标记本身为 0,不退。
	cancelPrepared(s, prepared, f.BattleId)
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer finishCancel()
	// 走到这里的成局都没有 Create 原件（上面有原件的已经返回）。计数只在提交之后打（2026-10-22 评审补）：
	// 原先在 globalDestroy 判定时就计 abort/no_create_intent，之后租约变化、CheckWork 或 Finish 失败都没有释放，
	// 值班会把「尝试」读成「已释放」。
	if e := s.Authority.FinishFailed(finishCtx, f, culprits); e != nil {
		s.HoldRelay(e)
		metrics.ObserveGlobalFlow("abort", "no_create_intent_unconfirmed")
		logx.Error("global match abort commit unconfirmed")
		return
	}
	metrics.ObserveGlobalFlow("abort", "no_create_intent_released")
	logx.Infof("global formation released before create: no persisted create intent battle_id=%d", f.BattleId)
}
