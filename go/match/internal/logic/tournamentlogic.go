package logic

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"match/internal/authority"
	"match/internal/constants"
	"match/internal/playercontract"
	"match/internal/svc"
	"match/internal/tournament"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"
	battlepb "proto/battle"
	base "proto/common/base"
	cgpb "proto/content_guard"
	dspb "proto/data_service"
	mailpb "proto/mail"
	matchpb "proto/match"
	"shared/contentguard"
	"shared/generated/pb/table"
	"shared/serviceauth"
)

const (
	tournamentMailSenderKind uint32 = 6 // 对应 go/mail SenderKind("match") = 6
	tournamentMailCaller            = "match"
	tournamentLoopInterval          = 5 * time.Second
	// tournamentLevelLookupTimeout:读参赛等级的上限,与取公开昵称同一档(challengePublicName)。
	tournamentLevelLookupTimeout = time.Second
)

// TournamentLogic 实现全服赛季战队锦标赛《群仙问道赛》的 11 条客户端 RPC(465..475)。
type TournamentLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	logx.Logger
}

func NewTournamentLogic(ctx context.Context, svcCtx *svc.ServiceContext) *TournamentLogic {
	return &TournamentLogic{
		ctx:    ctx,
		svcCtx: svcCtx,
		Logger: logx.WithContext(ctx),
	}
}

func tournamentTip(id uint32) *base.TipInfoMessage {
	return &base.TipInfoMessage{Id: id}
}

func tournamentErrorTip(err error) uint32 {
	switch {
	case errors.Is(err, authority.ErrTournamentNotOpen):
		return constants.ErrTournamentNotOpen
	case errors.Is(err, authority.ErrTournamentStageClosed):
		return constants.ErrTournamentStageClosed
	case errors.Is(err, authority.ErrTournamentSquadNameInvalid):
		return constants.ErrTournamentSquadNameInvalid
	case errors.Is(err, authority.ErrTournamentAlreadyInSquad):
		return constants.ErrTournamentAlreadyInSquad
	case errors.Is(err, authority.ErrTournamentSquadNotFound):
		return constants.ErrTournamentSquadNotFound
	case errors.Is(err, authority.ErrTournamentNotCaptain):
		return constants.ErrTournamentNotCaptain
	case errors.Is(err, authority.ErrTournamentSquadFull):
		return constants.ErrTournamentSquadFull
	case errors.Is(err, authority.ErrTournamentSquadLocked):
		return constants.ErrTournamentSquadLocked
	case errors.Is(err, authority.ErrTournamentInviteNotFound):
		return constants.ErrTournamentInviteNotFound
	case errors.Is(err, authority.ErrTournamentMemberNotEnough):
		return constants.ErrTournamentMemberNotEnough
	case errors.Is(err, authority.ErrTournamentLineupInvalid):
		return constants.ErrTournamentLineupInvalid
	case errors.Is(err, authority.ErrTournamentQualifierLimit):
		return constants.ErrTournamentQualifierLimit
	case errors.Is(err, authority.ErrTournamentMatchNotReady):
		return constants.ErrTournamentMatchNotReady
	case errors.Is(err, authority.ErrTournamentAlreadyCheered):
		return constants.ErrTournamentAlreadyCheered
	case errors.Is(err, authority.ErrTournamentRewardUnavailable):
		return constants.ErrTournamentRewardUnavailable
	case errors.Is(err, authority.ErrTournamentEmblemInvalid):
		return constants.ErrTournamentEmblemInvalid
	case errors.Is(err, authority.ErrTournamentPredictionClosed):
		return constants.ErrTournamentPredictionClosed
	case errors.Is(err, authority.ErrTournamentPredictionTargetInvalid):
		return constants.ErrTournamentPredictionTargetInvalid
	case errors.Is(err, authority.ErrTournamentWarmupUnavailable):
		return constants.ErrTournamentWarmupUnavailable
	case errors.Is(err, authority.ErrTournamentFighterNotReady):
		// 复用组队的「有队员暂时无法开战」:阵容里有人区域探测过期,或正占着别的排队或对局。
		return uint32(table.TeamError_kTeamMemberNotReady)
	case errors.Is(err, authority.ErrTournamentInviteeNotFound):
		return uint32(table.TeamError_kTeamPlayerNotFound) // 复用组队的「没有这名玩家」
	case errors.Is(err, authority.ErrTournamentInviteLimit):
		return uint32(table.TeamError_kTeamInviteLimit) // 复用组队的「对方待处理的邀请过多」
	case errors.Is(err, authority.ErrTournamentGamesInFlight):
		return constants.ErrTournamentMatchNotReady
	default:
		return constants.ErrInternal
	}
}

// tournamentLevelTip 核对玩家已落盘的角色等级是否达到参赛门槛(TournamentRule.min_level),返回 0 表示放行。
// 只在玩家进入战队的两处调用:建队、接受邀请(docs/planning/season-team-tournament-v1.md 第八节)。
//   - 门槛 ≤ 1 不查:还没存过盘的新角色读到的等级是 0。
//   - 读不到(data_service 不可达、超时)回 ErrInternal、不放行:没核实过等级的人不进战队,与内容安全不可达时不建队同一口径。
//   - 回包里没有他也算读不到:建角时就写了资料行,在线的玩家一定查得到;data_service 遇到读不了的存档库只跳过那些玩家、不报错。
//     当成等级 0 的话,他的存档库一时读不了,满级玩家也会被告知等级不足。
//
// 等级取自 data_service 的展示资料,也就是最近一次落盘的等级。升级当场就会存盘(战斗升级随结算同一次存盘,
// GM 改等级立即请求存盘),正常几秒内可见。查等级在 SQL 事务外:等级只升不降,查完再写不会把不够格的人放进去。
func tournamentLevelTip(ctx context.Context, client dspb.DataServiceClient, minLevel uint32, playerID uint64) uint32 {
	if minLevel <= 1 {
		return 0
	}
	if client == nil {
		return constants.ErrInternal
	}
	lookup, cancel := context.WithTimeout(ctx, tournamentLevelLookupTimeout)
	defer cancel()
	resp, err := client.BatchGetPlayerDisplay(lookup, &dspb.BatchGetPlayerDisplayRequest{PlayerIds: []uint64{playerID}})
	if err != nil {
		logx.WithContext(ctx).Errorf("[tournament] level lookup failed player=%d: %v", playerID, err)
		return constants.ErrInternal
	}
	display := resp.GetPlayers()[playerID]
	if display == nil {
		logx.WithContext(ctx).Errorf("[tournament] level lookup returned nothing for player=%d; its player_store cannot be read right now", playerID)
		return constants.ErrInternal
	}
	if display.GetLevel() < minLevel {
		return constants.ErrTournamentLevelTooLow
	}
	return 0
}

// lookupPlayerZone 取玩家此刻所在的区,入队时记进成员行、之后不再改;没有位置记录是 0,读不到回错误。
func (l *TournamentLogic) lookupPlayerZone(pid uint64) (uint32, error) {
	loc, err := playercontract.LoadLocation(l.ctx, l.svcCtx, pid)
	return loc.GetZoneId(), err
}

func (l *TournamentLogic) GetTournamentOverview(in *matchpb.GetTournamentOverviewRequest) (*matchpb.GetTournamentOverviewResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.GetTournamentOverviewResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	resp, err := l.svcCtx.Authority.LoadTournamentOverview(l.ctx, playerID, in.GetIncludeHistory())
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] GetTournamentOverview failed player=%d: %v", playerID, err)
		}
		return &matchpb.GetTournamentOverviewResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	resp.ErrorMessage = tournamentTip(0)
	return resp, nil
}

func (l *TournamentLogic) CreateTournamentSquad(in *matchpb.CreateTournamentSquadRequest) (*matchpb.CreateTournamentSquadResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil || l.svcCtx.BattleIDGen == nil {
		return &matchpb.CreateTournamentSquadResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	if tip := tournamentLevelTip(l.ctx, l.svcCtx.DataServiceClient, l.svcCtx.Authority.TournamentCatalog().Rule().GetMinLevel(), playerID); tip != 0 {
		return &matchpb.CreateTournamentSquadResponse{ErrorMessage: tournamentTip(tip)}, nil
	}
	// UGC 队名先走 content_guard 内容安全审核(事务外执行,绝不放进 SQL 事务)。
	if l.svcCtx.ContentGuard != nil {
		res := l.svcCtx.ContentGuard.Check(l.ctx, cgpb.TextScene_TEXT_SCENE_GUILD_NAME, playerID, in.GetSquadName())
		if res.Verdict == contentguard.Unavailable {
			// 内容安全不可达:没检过的名字不建队,但这不是名字的问题,回服务端故障让玩家稍后再试。
			return &matchpb.CreateTournamentSquadResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
		}
		if res.Verdict != contentguard.Pass {
			return &matchpb.CreateTournamentSquadResponse{ErrorMessage: tournamentTip(constants.ErrTournamentSquadNameInvalid)}, nil
		}
	}
	squadID, err := l.svcCtx.BattleIDGen.Generate()
	if err != nil {
		l.Errorf("[tournament] CreateTournamentSquad id generate failed player=%d: %v", playerID, err)
		return &matchpb.CreateTournamentSquadResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	zoneID, err := l.lookupPlayerZone(playerID)
	if err != nil {
		l.Errorf("[tournament] CreateTournamentSquad zone lookup failed player=%d: %v", playerID, err)
		return &matchpb.CreateTournamentSquadResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	playerName := challengePublicName(l.ctx, l.svcCtx, playerID)
	squad, err := l.svcCtx.Authority.CreateTournamentSquad(l.ctx, playerID, playerName, zoneID, in.GetSquadName(), in.GetEmblemId(), squadID)
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] CreateTournamentSquad failed player=%d: %v", playerID, err)
		}
		return &matchpb.CreateTournamentSquadResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	return &matchpb.CreateTournamentSquadResponse{ErrorMessage: tournamentTip(0), Squad: squad}, nil
}

func (l *TournamentLogic) InviteTournamentMember(in *matchpb.InviteTournamentMemberRequest) (*matchpb.InviteTournamentMemberResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.InviteTournamentMemberResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	inviterName := challengePublicName(l.ctx, l.svcCtx, playerID)
	inv, err := l.svcCtx.Authority.InviteTournamentMember(l.ctx, playerID, in.GetTargetPlayerId(), inviterName)
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] InviteTournamentMember failed captain=%d target=%d: %v", playerID, in.GetTargetPlayerId(), err)
		}
		return &matchpb.InviteTournamentMemberResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	return &matchpb.InviteTournamentMemberResponse{ErrorMessage: tournamentTip(0), Invite: inv}, nil
}

func (l *TournamentLogic) RespondTournamentInvite(in *matchpb.RespondTournamentInviteRequest) (*matchpb.RespondTournamentInviteResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.RespondTournamentInviteResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	// 拒绝邀请不入队,不看等级,也不用查在哪个区。
	var zoneID uint32
	if in.GetAccept() {
		if tip := tournamentLevelTip(l.ctx, l.svcCtx.DataServiceClient, l.svcCtx.Authority.TournamentCatalog().Rule().GetMinLevel(), playerID); tip != 0 {
			return &matchpb.RespondTournamentInviteResponse{ErrorMessage: tournamentTip(tip)}, nil
		}
		var err error
		if zoneID, err = l.lookupPlayerZone(playerID); err != nil {
			l.Errorf("[tournament] RespondTournamentInvite zone lookup failed player=%d squad=%d: %v", playerID, in.GetSquadId(), err)
			return &matchpb.RespondTournamentInviteResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
		}
	}
	playerName := challengePublicName(l.ctx, l.svcCtx, playerID)
	squad, err := l.svcCtx.Authority.RespondTournamentInvite(l.ctx, playerID, playerName, zoneID, in.GetSquadId(), in.GetAccept())
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] RespondTournamentInvite failed player=%d squad=%d: %v", playerID, in.GetSquadId(), err)
		}
		return &matchpb.RespondTournamentInviteResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	return &matchpb.RespondTournamentInviteResponse{ErrorMessage: tournamentTip(0), Squad: squad}, nil
}

func (l *TournamentLogic) LeaveTournamentSquad(in *matchpb.LeaveTournamentSquadRequest) (*matchpb.LeaveTournamentSquadResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.LeaveTournamentSquadResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	disbanded, squad, err := l.svcCtx.Authority.LeaveTournamentSquad(l.ctx, playerID, in.GetTargetPlayerId())
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] LeaveTournamentSquad failed actor=%d target=%d: %v", playerID, in.GetTargetPlayerId(), err)
		}
		return &matchpb.LeaveTournamentSquadResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	return &matchpb.LeaveTournamentSquadResponse{
		ErrorMessage:   tournamentTip(0),
		SquadDisbanded: disbanded,
		Squad:          squad,
	}, nil
}

func (l *TournamentLogic) UpdateTournamentLineup(in *matchpb.UpdateTournamentLineupRequest) (*matchpb.UpdateTournamentLineupResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.UpdateTournamentLineupResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	squad, err := l.svcCtx.Authority.UpdateTournamentLineup(l.ctx, playerID, in.GetStarterPlayerIds())
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] UpdateTournamentLineup failed captain=%d: %v", playerID, err)
		}
		return &matchpb.UpdateTournamentLineupResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	return &matchpb.UpdateTournamentLineupResponse{ErrorMessage: tournamentTip(0), Squad: squad}, nil
}

func (l *TournamentLogic) RegisterTournamentSquad(_ *matchpb.RegisterTournamentSquadRequest) (*matchpb.RegisterTournamentSquadResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.RegisterTournamentSquadResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	squad, err := l.svcCtx.Authority.RegisterTournamentSquad(l.ctx, playerID)
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] RegisterTournamentSquad failed captain=%d: %v", playerID, err)
		}
		return &matchpb.RegisterTournamentSquadResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	return &matchpb.RegisterTournamentSquadResponse{ErrorMessage: tournamentTip(0), Squad: squad}, nil
}

func (l *TournamentLogic) ListTournamentStandings(in *matchpb.ListTournamentStandingsRequest) (*matchpb.ListTournamentStandingsResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.ListTournamentStandingsResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	resp, err := l.svcCtx.Authority.ListTournamentStandings(l.ctx, in.GetSeasonId(), playerID, in.GetPage(), in.GetPageSize())
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] ListTournamentStandings failed season=%d: %v", in.GetSeasonId(), err)
		}
		return &matchpb.ListTournamentStandingsResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	resp.ErrorMessage = tournamentTip(0)
	return resp, nil
}

func (l *TournamentLogic) StartTournamentMatch(in *matchpb.StartTournamentMatchRequest) (*matchpb.StartTournamentMatchResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil || l.svcCtx.BattleIDGen == nil {
		return &matchpb.StartTournamentMatchResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	// 海选可能新建等待单,先在事务外预分配 match_id(绝不在 SQL 事务内调发号器)。
	var preMatchID uint64
	if in.GetMatchId() == 0 {
		var err error
		preMatchID, err = l.svcCtx.BattleIDGen.Generate()
		if err != nil {
			l.Errorf("[tournament] StartTournamentMatch id generate failed player=%d: %v", playerID, err)
			return &matchpb.StartTournamentMatchResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
		}
	}
	matchView, launch, err := l.svcCtx.Authority.PrepareTournamentMatch(l.ctx, playerID, in.GetMatchId(), in.GetLineupPlayerIds(), preMatchID)
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] StartTournamentMatch prepare failed captain=%d: %v", playerID, err)
		}
		return &matchpb.StartTournamentMatchResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	if launch == nil {
		launch = pairTournamentEntryNow(l.ctx, l.svcCtx, matchView)
	}
	if launch == nil {
		return &matchpb.StartTournamentMatchResponse{ErrorMessage: tournamentTip(0), Match: matchView}, nil
	}
	battleID, launchErr := launchTournamentSpec(l.ctx, l.svcCtx, launch)
	if launchErr != nil {
		l.Errorf("[tournament] launchTournamentSpec failed match=%d game=%d: %v", launch.MatchID, launch.GameIndex, launchErr)
		return &matchpb.StartTournamentMatchResponse{ErrorMessage: tournamentTip(constants.ErrTournamentMatchNotReady), Match: matchView}, nil
	}
	return &matchpb.StartTournamentMatchResponse{
		ErrorMessage: tournamentTip(0),
		Match:        launchedTournamentView(launch, battleID),
		BattleId:     battleID,
	}, nil
}

// pairTournamentEntryNow 本队刚登记或刷新了海选/热身等待单:当场为本队配一次,配上就在这次请求里开局、回包带 battle_id。
// 没配上或配对出错都只是继续等:驱动每轮还会整池配一次(PairTournamentEntries 兜底)。
func pairTournamentEntryNow(ctx context.Context, svcCtx *svc.ServiceContext, entry *matchpb.TournamentMatchView) *authority.TournamentLaunchSpec {
	if entry.GetState() != matchpb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT ||
		(entry.GetPhase() != matchpb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER && entry.GetPhase() != matchpb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP) {
		return nil
	}
	specs, err := svcCtx.Authority.PairTournamentEntries(ctx, entry.GetPhase(), entry.GetSquadAId())
	if err != nil {
		logx.WithContext(ctx).Errorf("[tournament] pair entry failed squad=%d phase=%d: %v", entry.GetSquadAId(), entry.GetPhase(), err)
	}
	// 只给本队配,至多一对。
	if len(specs) == 0 {
		return nil
	}
	return specs[0]
}

// launchedTournamentView 开局成功后回给队长的对局视图:就绪那一刻的视图补上这一局的 battle_id。
func launchedTournamentView(launch *authority.TournamentLaunchSpec, battleID uint64) *matchpb.TournamentMatchView {
	view := proto.Clone(launch.View).(*matchpb.TournamentMatchView)
	view.BattleId = battleID
	view.State = matchpb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE
	view.IntermissionDeadlineMs = 0
	return view
}

// launchTournamentSpec 复用既有直接开战管线(Kind=4 锦标赛直接成局)发起单局建房。
// 意图键 = (对局, 局序, 就绪时刻):同一次就绪重试得到同一个成局,每次重新就绪都是新键,作废过的旧意图与旧成局挡不住下一次。
// 对局行转 IN_BATTLE 在成局事务里与成局同时提交(authority.bindTournamentLaunchTx);这次就绪没开出局就按就绪时刻释放,
// 已作废的成局由成局侧在同一事务里释放(tournament_launch.go)。
func launchTournamentSpec(ctx context.Context, svcCtx *svc.ServiceContext, launch *authority.TournamentLaunchSpec) (uint64, error) {
	members := make([]uint64, 0, len(launch.TeamA)+len(launch.TeamB))
	members = append(members, launch.TeamA...)
	members = append(members, launch.TeamB...)
	gameIdx := launch.GameIndex
	if gameIdx == 0 {
		gameIdx = 1
	}
	bestOf := launch.BestOf
	if bestOf == 0 {
		bestOf = 1
	}
	key := &matchpb.MatchDirectIntentRecord{
		Kind:        authority.DirectKindTournament,
		OwnerId:     launch.MatchID,
		RequestHigh: uint64(gameIdx),
		RequestLow:  launch.ReadyMs,
	}
	payload := encodeTournamentLaunchPayload(launch)
	tCtx := &battlepb.TournamentBattleContext{
		SeasonId:             launch.SeasonID,
		MatchId:              launch.MatchID,
		BestOf:               bestOf,
		GameIndex:            gameIdx,
		WinsA:                launch.WinsA,
		WinsB:                launch.WinsB,
		LeylineElement:       launch.LeylineElement,
		SquadAId:             launch.SquadAId,
		SquadAName:           launch.SquadAName,
		SquadBId:             launch.SquadBId,
		SquadBName:           launch.SquadBName,
		SquadAEmblemId:       launch.SquadAEmblemID,
		SquadBEmblemId:       launch.SquadBEmblemID,
		IsWarmup:             launch.IsWarmup,
		IsThirdPlace:         launch.IsThirdPlace,
		SkillBanSlotsPerTeam: svcCtx.Authority.TournamentCatalog().Rule().GetSkillBanSlotsPerTeam(),
	}
	formation, err := reserveGlobalDirect(ctx, svcCtx, key, payload, matchpb.MatchMode_MATCH_MODE_SEASON_TOURNAMENT, launch.BattleConfigID, members, directOptions{tournamentContext: tCtx})
	if err == nil && formation.GetState() == 5 {
		err = errors.New("tournament launch formation already failed")
	}
	if err != nil {
		// 请求可能已超时,释放用独立的短上下文;释放失败也不卡死:READY 超时由驱动兜底释放。
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if releaseErr := svcCtx.Authority.ReleaseTournamentLaunch(releaseCtx, launch.MatchID, launch.ReadyMs); releaseErr != nil {
			logx.Errorf("[tournament] release launch failed match=%d ready_ms=%d: %v", launch.MatchID, launch.ReadyMs, releaseErr)
		}
		return 0, err
	}
	if formation.State < 4 {
		launchGlobalFormation(svcCtx, formation)
	}
	return formation.BattleId, nil
}

func encodeTournamentLaunchPayload(spec *authority.TournamentLaunchSpec) []byte {
	buf := make([]byte, 24+8*(len(spec.TeamA)+len(spec.TeamB)))
	binary.LittleEndian.PutUint64(buf[0:], spec.MatchID)
	binary.LittleEndian.PutUint32(buf[8:], spec.SeasonID)
	binary.LittleEndian.PutUint32(buf[12:], spec.BattleConfigID)
	binary.LittleEndian.PutUint32(buf[16:], spec.GameIndex)
	binary.LittleEndian.PutUint32(buf[20:], uint32(spec.LeylineElement))
	offset := 24
	for _, pid := range spec.TeamA {
		binary.LittleEndian.PutUint64(buf[offset:], pid)
		offset += 8
	}
	for _, pid := range spec.TeamB {
		binary.LittleEndian.PutUint64(buf[offset:], pid)
		offset += 8
	}
	return buf
}

func (l *TournamentLogic) CheerTournamentSquad(in *matchpb.CheerTournamentSquadRequest) (*matchpb.CheerTournamentSquadResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.CheerTournamentSquadResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	count, err := l.svcCtx.Authority.CheerTournamentSquad(l.ctx, playerID, in.GetSquadId())
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] CheerTournamentSquad failed player=%d squad=%d: %v", playerID, in.GetSquadId(), err)
		}
		return &matchpb.CheerTournamentSquadResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	return &matchpb.CheerTournamentSquadResponse{
		ErrorMessage:    tournamentTip(0),
		SquadId:         in.GetSquadId(),
		SquadCheerCount: count,
	}, nil
}

func (l *TournamentLogic) ClaimTournamentReward(in *matchpb.ClaimTournamentRewardRequest) (*matchpb.ClaimTournamentRewardResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.ClaimTournamentRewardResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	return claimTournamentRewards(l.ctx, l.svcCtx.Authority, l.svcCtx.MailAdmin, l.svcCtx.MailSecret, playerID, in.GetSeasonId()), nil
}

// tournamentRewardStore 是领奖用到的两条权威读写,生产由 *authority.Store 实现;抽出来只为单测换内存替身。
type tournamentRewardStore interface {
	ClaimableTournamentRewards(ctx context.Context, playerID uint64, seasonID uint32) ([]*matchpb.MatchTournamentRewardRecord, error)
	MarkTournamentRewardClaimed(ctx context.Context, seasonID uint32, playerID uint64, tierKind uint32, mailID uint64) (*matchpb.TournamentPlayerRewardView, error)
}

// claimTournamentRewards 逐条领取玩家待领的锦标赛奖励(群仙问道赛设计 V1 第七节,数据覆写审计 r2 第 4 轮):
//   - 带附件的奖励只经邮件发:发件没装配就回内部错误、行保持可领取,不把附件吞成「已领取」;不带附件的荣誉奖励直接落已领取;
//   - 邮件请求只由奖励行决定(tournamentRewardMailRequest),重领逐字节同一请求,mail 判重回原 mail_id;
//   - 一条失败不挡其余:成功的照常落已领取,响应带回已领取的部分与第一条失败的提示。
func claimTournamentRewards(ctx context.Context, store tournamentRewardStore, mail mailpb.MailAdminClient, mailSecret string, playerID uint64, seasonID uint32) *matchpb.ClaimTournamentRewardResponse {
	pending, err := store.ClaimableTournamentRewards(ctx, playerID, seasonID)
	if err != nil {
		logx.WithContext(ctx).Errorf("[tournament] ClaimableTournamentRewards failed player=%d: %v", playerID, err)
		return &matchpb.ClaimTournamentRewardResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}
	}
	if len(pending) == 0 {
		return &matchpb.ClaimTournamentRewardResponse{ErrorMessage: tournamentTip(constants.ErrTournamentRewardUnavailable)}
	}
	claimed := make([]*matchpb.TournamentPlayerRewardView, 0, len(pending))
	failedTip := uint32(0)
	for _, r := range pending {
		view, tip := claimOneTournamentReward(ctx, store, mail, mailSecret, playerID, r)
		if tip != 0 {
			if failedTip == 0 {
				failedTip = tip
			}
			continue
		}
		claimed = append(claimed, view)
	}
	return &matchpb.ClaimTournamentRewardResponse{ErrorMessage: tournamentTip(failedTip), ClaimedRewards: claimed}
}

// claimOneTournamentReward 领一条奖励,失败回 tip(行保持可领取,玩家重领即补)。只有确认邮件已建(拿到 mail_id)才落已领取:
// 超时、断连、被拒、请求冲突一律不落,不把「结果不明」当「已发送」。
func claimOneTournamentReward(ctx context.Context, store tournamentRewardStore, mail mailpb.MailAdminClient, mailSecret string, playerID uint64, r *matchpb.MatchTournamentRewardRecord) (*matchpb.TournamentPlayerRewardView, uint32) {
	logger := logx.WithContext(ctx)
	var atts mailpb.MailAttachments
	if err := proto.Unmarshal(r.Attachments, &atts); err != nil {
		logger.Errorf("[tournament] Corrupt attachments for reward=%d: %v", r.RewardId, err)
		return nil, constants.ErrInternal
	}
	mailID := uint64(0)
	if len(atts.GetCurrencies())+len(atts.GetItems()) > 0 {
		if mail == nil || mailSecret == "" {
			logger.Errorf("[tournament] Mail delivery is not configured (MailRpc / MailSecretEnv); reward=%d stays claimable", r.RewardId)
			return nil, constants.ErrInternal
		}
		mailReq := tournamentRewardMailRequest(r, &atts)
		nowMs := uint64(time.Now().UnixMilli())
		if err := serviceauth.Sign(mailpb.MailAdmin_SendPersonalMail_FullMethodName, mailReq, tournamentMailCaller, mailSecret, nowMs); err != nil {
			logger.Errorf("[tournament] Sign SendPersonalMail failed reward=%d: %v", r.RewardId, err)
			return nil, constants.ErrInternal
		}
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		mailResp, callErr := mail.SendPersonalMail(callCtx, mailReq)
		cancel()
		// 收件箱满是玩家自己能处理的:原样回 mail 的满箱提示(tip 全仓单轴),行保持可领取,清出空位再领即补。
		if fullTip := uint32(table.MailError_kMailRecipientBoxFull); callErr == nil && mailResp.GetErrorMessage().GetId() == fullTip {
			logger.Infof("[tournament] Recipient mailbox is full for reward=%d; reward stays claimable", r.RewardId)
			return nil, fullTip
		}
		if callErr != nil || mailResp.GetErrorMessage().GetId() != 0 || mailResp.GetMailId() == 0 {
			logger.Errorf("[tournament] SendPersonalMail failed reward=%d tip=%d err=%v; reward stays claimable", r.RewardId, mailResp.GetErrorMessage().GetId(), callErr)
			return nil, constants.ErrInternal
		}
		mailID = mailResp.GetMailId()
	}
	view, err := store.MarkTournamentRewardClaimed(ctx, r.SeasonId, playerID, r.TierKind, mailID)
	if err != nil {
		logger.Errorf("[tournament] MarkTournamentRewardClaimed failed reward=%d mail=%d: %v", r.RewardId, mailID, err)
		return nil, constants.ErrInternal
	}
	return view, 0
}

// tournamentRewardMailRequest 只由奖励行构造领奖邮件请求:文案取结算时冻结在行里的值(不读当前配表),ExpireMs 不填
// (mail 首次落库时按 MaxPersonalMailTtlDays 算)。同一条奖励每次重领逐字节相同,mail 的 (sender_kind, request_id) 判重
// 先于一切依赖当前时间的校验,邮件已建而已领取没落定时重领回原 mail_id,不会撞成请求冲突。
func tournamentRewardMailRequest(r *matchpb.MatchTournamentRewardRecord, atts *mailpb.MailAttachments) *mailpb.SendMailRequest {
	return &mailpb.SendMailRequest{
		SenderKind:        tournamentMailSenderKind,
		RequestId:         r.RewardId,
		RecipientPlayerId: r.PlayerId,
		Title:             r.MailTitle,
		Body:              r.MailBody,
		Attachments:       atts,
	}
}

// SendTournamentSpectateCheer V2 观战底部预设喝彩(严格白名单 1..6 + 5 秒冷却 + 全 L0/L1/L2 观众通用)。
func (l *TournamentLogic) SendTournamentSpectateCheer(in *matchpb.SendTournamentSpectateCheerRequest) (*matchpb.SendTournamentSpectateCheerResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil {
		return &matchpb.SendTournamentSpectateCheerResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	battleID := in.GetBattleId()
	if battleID == 0 || !tournament.IsValidSpectateCheerPhrase(in.GetPhraseId()) || !tournament.IsValidSpectateCheerSide(in.GetSide()) {
		return &matchpb.SendTournamentSpectateCheerResponse{ErrorMessage: tournamentTip(constants.ErrTournamentSpectateCheerInvalid)}, nil
	}
	nowMs := uint64(time.Now().UnixMilli())
	room, err := loadSpectateRoom(l.ctx, l.svcCtx, battleID, nowMs)
	if err != nil {
		l.Errorf("[tournament] SendTournamentSpectateCheer load formation failed player=%d battle=%d: %v", playerID, battleID, err)
		return &matchpb.SendTournamentSpectateCheerResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	if room == nil || !room.tournament {
		return &matchpb.SendTournamentSpectateCheerResponse{ErrorMessage: tournamentTip(constants.ErrTournamentSpectateCheerInvalid)}, nil
	}
	// 本局参战者不能给这场喝彩(battle-spectate-chat-v1.md 阶段 2):人气条是观众的声音。只拦发,不拦拉:
	// 拉到的人气数与预设短语本来就向全体观众公开,不是对局情报。
	if _, isParticipant := room.participants[playerID]; isParticipant {
		return &matchpb.SendTournamentSpectateCheerResponse{ErrorMessage: tournamentTip(constants.ErrTournamentSpectateCheerInvalid)}, nil
	}
	feed, cooldownUntilMs, err := l.svcCtx.SpectateCheers.Send(l.ctx, battleID, playerID, in.GetPhraseId(), in.GetSide(), nowMs)
	tipCode := uint32(0)
	if err == nil && feed == nil {
		tipCode = constants.ErrTournamentSpectateCheerCooldown
		feed, err = l.loadCheerFeed(battleID)
	}
	if err != nil {
		l.Errorf("[tournament] SendTournamentSpectateCheer failed player=%d battle=%d: %v", playerID, battleID, err)
		return &matchpb.SendTournamentSpectateCheerResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	return &matchpb.SendTournamentSpectateCheerResponse{
		ErrorMessage:    tournamentTip(tipCode),
		BattleId:        battleID,
		CountA:          feed.CountA,
		CountB:          feed.CountB,
		CooldownUntilMs: cooldownUntilMs,
		RecentCheers:    feed.After(0),
		ServerTimeMs:    nowMs,
	}, nil
}

// GetTournamentSpectateCheer V2 拉取指定锦标赛对局最新双边人气计数与增量预设喝彩。
func (l *TournamentLogic) GetTournamentSpectateCheer(in *matchpb.GetTournamentSpectateCheerRequest) (*matchpb.GetTournamentSpectateCheerResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if l.svcCtx == nil {
		return &matchpb.GetTournamentSpectateCheerResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	battleID := in.GetBattleId()
	if battleID == 0 {
		return &matchpb.GetTournamentSpectateCheerResponse{ErrorMessage: tournamentTip(constants.ErrTournamentSpectateCheerInvalid)}, nil
	}
	feed, err := l.loadCheerFeed(battleID)
	var cooldownUntilMs uint64
	if err == nil && in.GetAfterSeq() == 0 && len(feed.Recent) > 0 {
		// 本人的冷却只在刚进场时读:之后每次发送的应答都带着它,客户端自己倒数。还没人喝过彩,就没有人在冷却。
		cooldownUntilMs, err = l.svcCtx.SpectateCheers.Cooldown(l.ctx, battleID, playerID)
	}
	if err != nil {
		l.Errorf("[tournament] GetTournamentSpectateCheer failed player=%d battle=%d: %v", playerID, battleID, err)
		return &matchpb.GetTournamentSpectateCheerResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	return &matchpb.GetTournamentSpectateCheerResponse{
		ErrorMessage:    tournamentTip(0),
		BattleId:        battleID,
		CountA:          feed.CountA,
		CountB:          feed.CountB,
		CooldownUntilMs: cooldownUntilMs,
		RecentCheers:    feed.After(in.GetAfterSeq()),
		ServerTimeMs:    uint64(time.Now().UnixMilli()),
	}, nil
}

// loadCheerFeed 读一场的人气与近期喝彩,经本副本的 1 秒缓存(svc.SpectateCheerFeeds)。
func (l *TournamentLogic) loadCheerFeed(battleID uint64) (*tournament.CheerRoom, error) {
	return loadSpectateCached(l.ctx, l.svcCtx.SpectateCheerFeeds, battleID, func(ctx context.Context) (*tournament.CheerRoom, error) {
		return l.svcCtx.SpectateCheers.Room(ctx, battleID)
	})
}

// ---- 《群仙问道赛》V3 增量 RPC：队徽更换 / 赛前零积分热身约战 / 神机问道免费竞猜 ----

func (l *TournamentLogic) UpdateTournamentSquadEmblem(in *matchpb.UpdateTournamentSquadEmblemRequest) (*matchpb.UpdateTournamentSquadEmblemResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.UpdateTournamentSquadEmblemResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	squad, err := l.svcCtx.Authority.UpdateTournamentSquadEmblem(l.ctx, playerID, in.GetEmblemId())
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] UpdateTournamentSquadEmblem failed captain=%d emblem=%d: %v", playerID, in.GetEmblemId(), err)
		}
		return &matchpb.UpdateTournamentSquadEmblemResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	return &matchpb.UpdateTournamentSquadEmblemResponse{ErrorMessage: tournamentTip(0), Squad: squad}, nil
}

func (l *TournamentLogic) StartTournamentWarmup(in *matchpb.StartTournamentWarmupRequest) (*matchpb.StartTournamentWarmupResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil || l.svcCtx.BattleIDGen == nil {
		return &matchpb.StartTournamentWarmupResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	preMatchID, err := l.svcCtx.BattleIDGen.Generate()
	if err != nil {
		l.Errorf("[tournament] StartTournamentWarmup id generate failed player=%d: %v", playerID, err)
		return &matchpb.StartTournamentWarmupResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	matchView, err := l.svcCtx.Authority.PrepareTournamentWarmup(l.ctx, playerID, in.GetTargetSquadId(), in.GetLeylineElement(), in.GetLineupPlayerIds(), preMatchID)
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] StartTournamentWarmup prepare failed captain=%d: %v", playerID, err)
		}
		return &matchpb.StartTournamentWarmupResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	launch := pairTournamentEntryNow(l.ctx, l.svcCtx, matchView)
	if launch == nil {
		return &matchpb.StartTournamentWarmupResponse{ErrorMessage: tournamentTip(0), Match: matchView}, nil
	}
	battleID, launchErr := launchTournamentSpec(l.ctx, l.svcCtx, launch)
	if launchErr != nil {
		l.Errorf("[tournament] StartTournamentWarmup launch failed match=%d: %v", launch.MatchID, launchErr)
		return &matchpb.StartTournamentWarmupResponse{ErrorMessage: tournamentTip(constants.ErrTournamentMatchNotReady), Match: matchView}, nil
	}
	return &matchpb.StartTournamentWarmupResponse{
		ErrorMessage: tournamentTip(0),
		Match:        launchedTournamentView(launch, battleID),
		BattleId:     battleID,
	}, nil
}

func (l *TournamentLogic) PredictTournamentMatch(in *matchpb.PredictTournamentMatchRequest) (*matchpb.PredictTournamentMatchResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.PredictTournamentMatchResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	playerName := challengePublicName(l.ctx, l.svcCtx, playerID)
	countA, countB, err := l.svcCtx.Authority.PredictTournamentMatch(l.ctx, playerID, playerName, in.GetMatchId(), in.GetPredictedSquadId())
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] PredictTournamentMatch failed player=%d match=%d: %v", playerID, in.GetMatchId(), err)
		}
		return &matchpb.PredictTournamentMatchResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	return &matchpb.PredictTournamentMatchResponse{
		ErrorMessage:     tournamentTip(0),
		MatchId:          in.GetMatchId(),
		PredictedSquadId: in.GetPredictedSquadId(),
		PredictCountA:    countA,
		PredictCountB:    countB,
	}, nil
}

func (l *TournamentLogic) GetTournamentPredictionBoard(in *matchpb.GetTournamentPredictionBoardRequest) (*matchpb.GetTournamentPredictionBoardResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.GetTournamentPredictionBoardResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	resp, err := l.svcCtx.Authority.LoadTournamentPredictionBoard(l.ctx, in.GetSeasonId(), playerID)
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] GetTournamentPredictionBoard failed season=%d: %v", in.GetSeasonId(), err)
		}
		return &matchpb.GetTournamentPredictionBoardResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	resp.ErrorMessage = tournamentTip(0)
	return resp, nil
}

// ---- 《群仙问道赛》V4 增量 RPC：BO3 五行灵脉禁选 + 本季名局录 ----

func (l *TournamentLogic) BanTournamentLeyline(in *matchpb.BanTournamentLeylineRequest) (*matchpb.BanTournamentLeylineResponse, error) {
	playerID := authoritativePlayerID(l.ctx, 0)
	if playerID == 0 || l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.BanTournamentLeylineResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	if in.GetMatchId() == 0 || !tournament.IsValidLeylineElement(in.GetLeylineElement()) {
		return &matchpb.BanTournamentLeylineResponse{ErrorMessage: tournamentTip(constants.ErrTournamentMatchNotReady)}, nil
	}
	matchView, err := l.svcCtx.Authority.BanTournamentLeyline(l.ctx, playerID, in.GetMatchId(), in.GetLeylineElement())
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] BanTournamentLeyline failed captain=%d match=%d: %v", playerID, in.GetMatchId(), err)
		}
		return &matchpb.BanTournamentLeylineResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	return &matchpb.BanTournamentLeylineResponse{ErrorMessage: tournamentTip(0), Match: matchView}, nil
}

func (l *TournamentLogic) GetTournamentHighlights(in *matchpb.GetTournamentHighlightsRequest) (*matchpb.GetTournamentHighlightsResponse, error) {
	if l.svcCtx == nil || l.svcCtx.Authority == nil {
		return &matchpb.GetTournamentHighlightsResponse{ErrorMessage: tournamentTip(constants.ErrInternal)}, nil
	}
	resp, err := l.svcCtx.Authority.LoadTournamentHighlights(l.ctx, in.GetSeasonId())
	if err != nil {
		code := tournamentErrorTip(err)
		if code == constants.ErrInternal {
			l.Errorf("[tournament] GetTournamentHighlights failed season=%d: %v", in.GetSeasonId(), err)
		}
		return &matchpb.GetTournamentHighlightsResponse{ErrorMessage: tournamentTip(code)}, nil
	}
	resp.ErrorMessage = tournamentTip(0)
	return resp, nil
}

// tournamentIDAllocator 在事务外按需预分配锦标赛永久 ID(淘汰赛对局、奖励行),定时推进与 GM 推进共用。
func tournamentIDAllocator(svcCtx *svc.ServiceContext) func(count int) ([]uint64, error) {
	return func(count int) ([]uint64, error) {
		ids := make([]uint64, 0, count)
		for i := 0; i < count; i++ {
			id, err := svcCtx.BattleIDGen.Generate()
			if err != nil {
				return nil, fmt.Errorf("allocate tournament id %d/%d: %w", i+1, count, err)
			}
			ids = append(ids, id)
		}
		return ids, nil
	}
}

// StartTournamentLoop 启动全服赛季锦标赛驱动(按 OwnsWork("tournament:driver") 同一时刻一个副本跑,换副本接着跑;正确性只靠 SQL 行锁与复核):
// 每轮依次推进阶段(还有对局在打就等)、释放超时没开出局的就绪、开到点的 BO3 下一局、撤离线队的等待单、整池配对海选与热身并开局。
func StartTournamentLoop(ctx context.Context, svcCtx *svc.ServiceContext) {
	if svcCtx == nil || svcCtx.Authority == nil || svcCtx.BattleIDGen == nil {
		return
	}
	svcCtx.LaunchRelayTask("match.tournament.driver", func() {
		ticker := time.NewTicker(tournamentLoopInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !svcCtx.OwnsWork("tournament:driver") {
					continue
				}
				tickCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				runTournamentDriverTick(tickCtx, ctx, svcCtx)
				cancel()
			}
		}
	})
}

// runTournamentDriverTick 驱动的一轮。每一步出错只记日志,不挡后面的步骤;已转 READY 的规格即使同一步后来出错也照样开局。
func runTournamentDriverTick(tickCtx, loopCtx context.Context, svcCtx *svc.ServiceContext) {
	logStep := func(step string, err error) {
		if err != nil && loopCtx.Err() == nil {
			logx.Errorf("[tournament] driver %s failed: %v", step, err)
		}
	}
	launchAll := func(kind string, specs []*authority.TournamentLaunchSpec) {
		for _, spec := range specs {
			if _, err := launchTournamentSpec(tickCtx, svcCtx, spec); err != nil && loopCtx.Err() == nil {
				logx.Errorf("[tournament] driver %s launch failed match=%d game=%d: %v", kind, spec.MatchID, spec.GameIndex, err)
			}
		}
	}
	// 还有对局已就绪或在打时阶段先不切,是正常等待,不记错误。
	if err := svcCtx.Authority.AdvanceTournamentSeason(tickCtx, 0, tournamentIDAllocator(svcCtx)); !errors.Is(err, authority.ErrTournamentGamesInFlight) {
		logStep("season advance", err)
	}
	logStep("stale ready release", svcCtx.Authority.ReleaseStaleTournamentLaunches(tickCtx))
	dueSpecs, err := svcCtx.Authority.TakeDueIntermissionLaunches(tickCtx)
	logStep("intermission scan", err)
	launchAll("intermission", dueSpecs)
	logStep("offline entry withdraw", svcCtx.Authority.WithdrawOfflineTournamentEntries(tickCtx))
	for _, phase := range []matchpb.TournamentMatchPhase{matchpb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER, matchpb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP} {
		specs, err := svcCtx.Authority.PairTournamentEntries(tickCtx, phase, 0)
		logStep("entry pairing", err)
		launchAll("pairing", specs)
	}
}
