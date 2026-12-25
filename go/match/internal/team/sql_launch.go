package team

import (
	"context"
	"database/sql"
	"errors"

	"match/internal/authority"
	"match/internal/catalog"
	"match/internal/constants"
	"match/internal/playercontract"

	matchpb "proto/match"
	teampb "proto/team"
	"shared/generated/pb/table"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

// StartTeamMatch 整队开战(§E.1)。先按 (调用者, request_id) 查持久 launch 原件,有就沿原件续推;没有就走一轮:
//
//  1. Mutate(BindCaller, Refresh):未绑定 / 记录缺失 → 4013 + 当前视图;惰性转让 / 过期清理有提交 → 整轮重来;
//  2. 队长、开战锁有效性(SQL 时钟);3. 副本人数与目标人数;4. roster = 队长在前再按 join_seq;
//  5. 逐成员预检(会话 → 战斗锁 → 位置 → 票据),失败时 parameters[0] 带该成员 pid;
//  6. 持久 launch 原件与开战锁同一事务提交(版本钉死在第 1 步);版本已变 → 整轮重来,最多 matchStartRounds 轮且不超出请求预算;
//  7. 沿原件提交成局(满队直接开局),或进队列(补位与 PVP)。
//
// 提交结果未知时原 request_id 查询 / 重试,不按未知去删除 SQL 成局。
func (s *Service) StartTeamMatch(ctx context.Context, caller uint64, in *teampb.StartTeamMatchRequest) *teampb.TeamResponse {
	mode, validMode := normalizeTeamMatchMode(uint32(in.GetMatchMode()))
	if !validMode {
		return s.respond(ctx, caller, ErrDungeonNotOpen, 0)
	}
	if _, err := authority.DirectUUIDKey(1, caller, in.GetRequestId()); err != nil {
		return s.respond(ctx, caller, uint32(table.CommonError_kInvalidParameter), 0)
	}
	launch, err := s.svcCtx.Authority.TeamLaunch(ctx, caller, in.RequestId)
	if errors.Is(err, authority.ErrForeignOriginal) {
		// 请求号是角色过户前的主人用过的,现主人不能沿它提交:按业务拒绝回确定回执,客户端据此释放本机原意图。
		response := s.respond(ctx, caller, uint32(table.CommonError_kInvalidParameter), 0)
		response.MatchIntent = &teampb.TeamMatchIntent{RequestId: in.RequestId, State: authority.TeamMatchIntentForeign}
		return response
	}
	if err != nil {
		return s.respond(ctx, caller, ErrInternal, 0)
	}
	if launch != nil {
		data, err := authority.DecodeTeamLaunch(launch)
		if err != nil || !proto.Equal(data.Original.Request, in) {
			return s.respond(ctx, caller, uint32(table.CommonError_kInvalidParameter), 0)
		}
		return s.resumeSQLTeamLaunch(ctx, caller, launch)
	}
	for attempt := 0; attempt < matchStartRounds && ctx.Err() == nil; attempt++ {
		result, err := s.store.Mutate(ctx, BindCaller(caller, in.ExpectedTeamId), RefreshOp(caller))
		if err != nil {
			return s.respond(ctx, caller, ErrInternal, 0)
		}
		s.mutateEffects(ctx, caller, methodStartTeamMatch, result)
		if result.Outcome == OutcomeCommitted {
			continue
		}
		if result.Outcome == OutcomeNotBound || result.Outcome == OutcomeRecordMissing {
			return s.respond(ctx, caller, ErrNoTeam, 0)
		}
		if result.Outcome == OutcomeRejected {
			return s.respond(ctx, caller, result.Code, result.CodeParam)
		}
		snap := result.Snapshot
		if code := CheckMatchStart(snap.Record, caller, snap.NowMs); code != 0 {
			return s.matchReject(ctx, caller, code, 0, &snap)
		}
		limit := s.starter.TeamSizeFor(uint32(mode), in.BattleConfigId)
		if code := CheckMatchTeamSize(snap.Record, limit); code != 0 {
			return s.matchReject(ctx, caller, code, 0, &snap)
		}
		size := in.TargetTeamSize
		if size == 0 {
			size = uint32(len(snap.Record.Members))
		}
		if size < uint32(len(snap.Record.Members)) || size > limit {
			return s.matchReject(ctx, caller, ErrSizeExceeded, 0, &snap)
		}
		if !s.svcCtx.ActiveCatalog().AllowedTeamSize(mode, in.BattleConfigId, size) {
			return s.matchReject(ctx, caller, ErrDungeonNotOpen, 0, &snap)
		}
		if code := CheckPvpPartySize(mode, size, uint32(len(snap.Record.Members))); code != 0 {
			return s.matchReject(ctx, caller, code, 0, &snap)
		}
		if mode != matchpb.MatchMode_MATCH_MODE_PVP_TEAM && size > uint32(len(snap.Record.Members)) && s.svcCtx.Config.Team.FillQueueDisabled {
			return s.matchReject(ctx, caller, ErrDungeonNotOpen, 0, &snap)
		}
		if vowMask, restraintTier := in.GetTrialVowMask(), in.GetTrialRestraintTier(); vowMask != 0 || restraintTier != 0 {
			if !catalog.ValidTrialVowMask(vowMask) ||
				!catalog.ValidTrialRestraintTier(restraintTier) ||
				mode != matchpb.MatchMode_MATCH_MODE_PVE_TEAM ||
				size != uint32(len(snap.Record.Members)) ||
				!s.svcCtx.ActiveCatalog().SupportsTrialVows(in.BattleConfigId) {
				return s.matchReject(ctx, caller, ErrDungeonNotOpen, 0, &snap)
			}
		}
		roster := MatchRoster(snap.Record)
		if mode == matchpb.MatchMode_MATCH_MODE_PVP_TEAM && in.GetRankedRuleVersion() != 0 {
			if curVer := s.svcCtx.ActiveRanked().RuleVersion(); curVer != 0 && in.GetRankedRuleVersion() != curVer {
				return s.matchReject(ctx, caller, ErrRankedPresetInvalid, 0, &snap)
			}
		}
		allowHosted := playercontract.OfflineHostedAllowed(mode, s.svcCtx.ActiveCatalog().BossTrialKind(in.BattleConfigId),
			s.svcCtx.Config.Team.OfflineHostedPvp)
		code, culprit := s.preflightMatch(ctx, roster, caller, allowHosted)
		if code != 0 {
			return s.matchReject(ctx, caller, code, culprit, &snap)
		}
		ttl := uint32(s.starter.MatchLockTTLSeconds(len(roster)))
		pinned, created, err := s.store.sql.createLaunch(ctx, &snap, caller, in, uuid.NewString(), roster, ttl)
		if err != nil {
			return s.respond(ctx, caller, ErrInternal, 0)
		}
		if pinned.Retry {
			continue
		}
		if pinned.Code != 0 {
			return s.respond(ctx, caller, pinned.Code, pinned.CodeParam)
		}
		if pinned.Commit != nil {
			s.publish(ctx, caller, []*CommitResult{pinned.Commit})
		}
		return s.resumeSQLTeamLaunch(ctx, caller, created)
	}
	return s.respond(ctx, caller, ErrStateChanged, 0)
}

func (s *Service) resumeSQLTeamLaunch(ctx context.Context, caller uint64, launch *teampb.TeamLaunchRecord) *teampb.TeamResponse {
	data, err := authority.DecodeTeamLaunch(launch)
	if err != nil {
		return s.respond(ctx, caller, ErrInternal, 0)
	}
	var code uint32
	if launch.State == 5 && launch.BattleId == 0 {
		code = ErrStateChanged
	}
	if launch.State == 1 {
		formation, err := s.starter.ReserveSQLTeamMatch(ctx, launch)
		if err != nil {
			return s.respond(ctx, caller, ErrInternal, 0)
		}
		if formation != nil {
			launch.BattleId, launch.State = formation.BattleId, 3
		}
	}
	response := s.respond(ctx, caller, code, 0)
	intent, err := s.svcCtx.Authority.TeamMatchIntent(ctx, caller, data.Original.Request.RequestId)
	if err != nil {
		return s.respond(ctx, caller, ErrInternal, 0)
	}
	response.MatchIntent = intent
	return response
}

func (s *sqlTeamStore) createLaunch(ctx context.Context, snap *Snapshot, caller uint64, request *teampb.StartTeamMatchRequest, token string, roster []uint64, ttl uint32) (pinned *PinnedResult, launch *teampb.TeamLaunchRecord, err error) {
	err = s.authority.Fenced(ctx, func() (e error) {
		pinned, launch, e = s.createLaunchOnce(ctx, snap, caller, request, token, roster, ttl)
		return e
	})
	return pinned, launch, err
}

func (s *sqlTeamStore) createLaunchOnce(ctx context.Context, snap *Snapshot, caller uint64, request *teampb.StartTeamMatchRequest, token string, roster []uint64, ttl uint32) (*PinnedResult, *teampb.TeamLaunchRecord, error) {
	key, err := authority.DirectUUIDKey(1, caller, request.RequestId)
	if err != nil {
		return nil, nil, err
	}
	observed, err := loadSQLTeam(ctx, s.authority.DB, snap.TeamId, false)
	if err != nil {
		return nil, nil, err
	}
	tx, err := s.authority.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	locked, err := s.authority.CaptureTeamOriginals(ctx, tx, caller, observed.data.Members, 0)
	if err != nil {
		return nil, nil, err
	}
	var actors []*matchpb.MatchAuthorityTicketRecord
	for _, role := range locked {
		actors = append(actors, &matchpb.MatchAuthorityTicketRecord{PlayerId: role.PlayerId, OwnerAccount: role.OwnerAccount, OwnerRevision: role.OwnerRevision})
	}
	exits, err := s.authority.CaptureSpectatorExitsTx(ctx, tx, actors)
	if err != nil {
		return nil, nil, err
	}
	if cancelled, cancelErr := s.authority.TeamStartCancelledTx(ctx, tx, caller, key.RequestHigh, key.RequestLow); cancelErr != nil {
		return nil, nil, cancelErr
	} else if cancelled {
		return &PinnedResult{Code: ErrStateChanged}, nil, nil
	}
	current, err := loadSQLTeam(ctx, tx, snap.TeamId, true)
	if err != nil {
		return nil, nil, err
	}
	if !sameSQLTeam(current, observed) || current.version != snap.Version {
		return &PinnedResult{Retry: true}, nil, nil
	}
	previous, err := s.authority.TeamLaunchTx(ctx, tx, caller, key.RequestHigh, key.RequestLow)
	if err != nil {
		return nil, nil, err
	}
	if previous != nil {
		data, decodeErr := authority.DecodeTeamLaunch(previous)
		if decodeErr != nil || !proto.Equal(data.GetOriginal().GetRequest(), request) {
			return nil, nil, authority.ErrDirectConflict
		}
		// 本轮可能只在事务内标记了新看到的观战；重放已有意图必须回滚它，不能清退新watch。
		return &PinnedResult{}, previous, nil
	}
	if err = s.authority.RequireNewTeamLaunchTx(ctx, tx, locked); err != nil {
		return nil, nil, err
	}
	// 没关的整队单发起人必是现队长(理由见 authority.CancelTeamQueuedTx),按他查只读一个分区;调用者不是队长时也查得到。
	var active uint64
	err = tx.QueryRowContext(ctx, "SELECT actor_id FROM team_launch WHERE actor_id=? AND team_id=? AND state IN(1,2,3) ORDER BY state,enqueued_ms,actor_id,request_high,request_low LIMIT 1 FOR UPDATE", current.data.GetRecord().GetLeaderId(), snap.TeamId).Scan(&active)
	if err == nil {
		return &PinnedResult{Code: ErrInMatch}, nil, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, nil, err
	}
	stamp, err := teamSQLNow(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	size := request.TargetTeamSize
	mode, validMode := normalizeTeamMatchMode(uint32(request.GetMatchMode()))
	if !validMode {
		return nil, nil, authority.ErrDirectConflict
	}
	if size == 0 {
		size = uint32(len(roster))
	}
	decision := LockMatch(current.data.Record, caller, token, roster, stamp+uint64(ttl)*1000, stamp)
	if decision.Code != 0 {
		return &PinnedResult{Code: decision.Code, CodeParam: decision.CodeParam}, nil, nil
	}
	// LockMatch 已确认 roster 就是当前成员,这些路由行都在 CaptureTeamOriginals 里锁住了。
	zones, err := s.authority.TeamHomeZonesTx(ctx, tx, roster)
	if err != nil {
		return nil, nil, err
	}
	// 人数档真人 PVP 的组队限制(设计文档开头第 9、10 条):按锁住的名单判,拒绝时整笔回滚,名册和开战锁都没动。
	if code := CheckPvpPartySize(mode, size, uint32(len(roster))); code != 0 {
		return &PinnedResult{Code: code}, nil, nil
	}
	if err = s.authority.RequirePartyRatingGapTx(ctx, tx, uint32(mode), roster); err != nil {
		if errors.Is(err, authority.ErrPartyRatingGap) {
			return &PinnedResult{Code: ErrRatingGapTooLarge}, nil, nil
		}
		return nil, nil, err
	}
	var rankedSeasonID, rankedRuleVer uint32
	if mode == matchpb.MatchMode_MATCH_MODE_PVP_TEAM && (request.BattleConfigId == s.authority.RankedCatalog().BattleConfigId() || request.GetRankedRuleVersion() != 0) {
		cat := s.authority.RankedCatalog()
		rankedRuleVer = cat.RuleVersion()
		if request.GetRankedRuleVersion() != 0 && request.GetRankedRuleVersion() != rankedRuleVer {
			return &PinnedResult{Code: constants.ErrRankedRuleVersionMismatch}, nil, nil
		}
		// 必须在既有事务 tx 内查询当前赛季，禁止在持有行锁与连接时嵌套 BeginTx 引发连接池死锁。
		curSeason, seasonErr := s.authority.EnsureActiveSeasonTx(ctx, tx, stamp)
		if seasonErr != nil {
			return nil, nil, seasonErr
		}
		if curSeason.GetState() != uint32(matchpb.RankedSeasonState_RANKED_SEASON_STATE_ACTIVE) || (curSeason.GetEndMs() > 0 && stamp >= curSeason.GetEndMs()) {
			return &PinnedResult{Code: constants.ErrRankedSeasonSettling}, nil, nil
		}
		rankedSeasonID = curSeason.GetSeasonId()
	}
	queued := mode == matchpb.MatchMode_MATCH_MODE_PVP_TEAM || size > uint32(len(roster))
	if queued && len(exits) == 0 {
		decision.Record.MatchLockToken = ""
		decision.Record.MatchLockExpireAtMs = 0
		decision.Record.MatchLockRoster = nil
		decision.Reason = teampb.TeamChangeReason_TEAM_CHANGE_REASON_MATCH_QUEUED
	} else {
		decision.Record.MatchLockExpireAtMs = 0
	}
	data, err := nextSQLTeamData(current.data, decision, RefreshOp(caller), locked)
	if err != nil {
		return nil, nil, err
	}
	commit, code, param, err := s.commitDecision(ctx, tx, snap.TeamId, current, data, decision, stamp)
	if err != nil {
		return nil, nil, err
	}
	if code != 0 {
		return &PinnedResult{Code: code, CodeParam: param}, nil, nil
	}
	original := &teampb.TeamLaunchOriginal{Actor: originalByPlayer(locked, caller), TeamId: snap.TeamId, TeamVersion: commit.Version, LockToken: token, Request: proto.Clone(request).(*teampb.StartTeamMatchRequest), Zones: zones, LockTtlSeconds: ttl, EnqueuedMs: stamp, RankedSeasonId: rankedSeasonID, RankedRuleVersion: rankedRuleVer}
	for index, player := range roster {
		lm := &teampb.TeamLaunchMember{Original: originalByPlayer(locked, player), RosterOrder: uint32(index + 1), Ticket: uuid.NewString()}
		if rankedSeasonID != 0 {
			if m := FindMember(current.data.Record, player); m != nil {
				lm.CharacterPresetId = m.GetRankedCharacterPresetId()
				lm.PetPresetId = m.GetRankedPetPresetId()
				lm.RankedRuleVersion = m.GetRankedRuleVersion()
			}
		}
		original.Members = append(original.Members, lm)
	}
	requestBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	if err != nil {
		return nil, nil, err
	}
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(&teampb.TeamLaunchData{Members: original.Members, RequestPayload: requestBytes, TeamRecord: decision.Record, Original: original, SpectatorExits: exits})
	if err != nil {
		return nil, nil, err
	}
	launch := &teampb.TeamLaunchRecord{ActorId: caller, RequestHigh: key.RequestHigh, RequestLow: key.RequestLow, TeamId: snap.TeamId, TeamVersion: commit.Version, LockToken: token, ConfigId: request.BattleConfigId, TargetSize: size, MemberCount: uint32(len(roster)), State: 1, EnqueuedMs: stamp, Payload: payload, OwnerAccount: original.Actor.OwnerAccount, OwnerRevision: original.Actor.OwnerRevision, Mode: uint32(mode)}
	if err = s.authority.InsertTeamLaunchTx(ctx, tx, launch); err != nil {
		// 撤销合服留下的跨区队伍:是业务拒绝,不是故障。这个事务整体回滚,名册和开战锁都没动。
		if errors.Is(err, authority.ErrTeamCrossZone) {
			return &PinnedResult{Code: ErrCrossZoneDenied}, nil, nil
		}
		return nil, nil, err
	}
	if queued && len(exits) == 0 {
		if err = s.authority.EnqueueTeamLaunchTx(ctx, tx, launch); err != nil {
			return nil, nil, err
		}
		launch.State = 2
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, err
	}
	return &PinnedResult{Commit: commit}, launch, nil
}
