package authority

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"shared/authoritysql"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"match/internal/catalog"
	"match/internal/config"
	"match/internal/ranked"
	"match/internal/ratingrule"
	"match/internal/scope"
	"match/internal/tournament"
	battlepb "proto/battle"
	pb "proto/match"
	"schemamigrate"
	"shared/dbplacement"
	"shared/placement"
	"shared/rolefence"
	"shared/roleidentity"
)

type Store struct {
	DB         *sql.DB
	Secret     []byte
	Config     config.GlobalMatchConf
	TeamConfig config.TeamConf // 启动时由同一SQL策略指纹准入，运行中不热改。
	roleGuard  func(context.Context, *sql.Tx, []*pb.MatchAuthorityTicketRecord) error
	entryGuard func(context.Context, *sql.Tx, []*pb.MatchAuthorityTicketRecord, *matchEntryOriginal) error
	// fence、fenceStates、admissions 由 ConfigureRoleFence 启动时装配，之后只读（见 role_identity.go）。
	fence       *rolefence.Guard
	fenceStates rolefence.StateReader
	admissions  rolefence.AdmissionVerifier
	// catalog 由 ConfigureMatchCatalog 装配,运行期可由表包热更通过 SwapCatalog 原子替换;schedule 之后只读。
	catalog           atomic.Pointer[catalog.Catalog]
	rankedCatalog     atomic.Pointer[ranked.Catalog]
	tournamentCatalog atomic.Pointer[tournament.Catalog]
	schedule          scope.Schedule
	// zones 是合服映射缓存，BindMergedZones 启动时写一次，之后只读（见 merged_zones.go）。
	zones *placement.MergedZoneCache
	// ratingCurve 是组内评分极差的容差曲线，EnsureGlobalPolicy 与 TeamConfig 一起装配（同一份策略指纹准入），
	// 之后只读；未装配（单测）时是零值，按 ratingrule.Curve 的默认值算（见 rated_spread.go）。
	ratingCurve ratingrule.Curve
	// workOwner 是后台工作按片分工的归属判定，BindWorkOwner 启动时写一次，之后只读；nil（单测）= 全部归本副本（见 work_owner.go）。
	workOwner func(key string) bool
	// partitioned 为真表示热表按 hashPartitionColumns 分了区，扫描可以只读几个分区（见 work_owner.go 的 fromPartitions）。打开时定，之后只读。
	partitioned bool
	// 截止作废取证由 BindDeadlineAbortProbe 在启动时装配，后台与 RPC 只读。
	deadlineProbe DeadlineAbortProbe
	// rankedNameLookup 解析论剑换季榜首展示昵称（生产绑定 data_service.BatchGetPlayerName，事务外调用）。
	rankedNameLookup RankedNameLookup
	// featuredCache 为全服论剑「问道名局」Top 5 热门流派提供 5 秒单飞进程内缓存，防止大厅并发读打爆 TiDB。
	featuredCache rankedFeaturedCache
	// tournamentTallies 是群仙问道赛总览与积分榜上助威数、预测人数、已报名队数的副本内一秒缓存(见 tournament_scale.go)。
	tournamentTallies tournamentTallyCache
}

// BindRankedNameLookup 在启动时注入论剑榜首昵称解析器；之后只读。
func (s *Store) BindRankedNameLookup(lookup RankedNameLookup) {
	if s != nil {
		s.rankedNameLookup = lookup
	}
}

const ticketColumns = "player_id,ticket,request_id,mode,config_id,team_size,state,enqueued_ms,not_before_ms,zone_id,rating_centi,formation_id,team_id,network_profile,expires_ms,selected_region,owner_account,owner_revision,ranked_context"
const formationColumns = "battle_id,operation_id,state,physical_region,target_node_id,target_instance_id,target_endpoint,mode,config_id,members,create_request,created_ms,deadline_ms,retry_at_ms,activity_context,requeue_on_failure,prepared,outcome_protocol_version,preflight_supported_version,preflight_instance_id,adopted_outcome_protocol_version,adopted_outcome_observed,release_track,ranked_context,ranked_season_id,tournament_context,custom_duel_rules,is_wuxing_tower,jianghu_duel_context,trial_vow_mask,tactical_puzzle_context,trial_restraint_tier"

var ErrJoinCancelled = errors.New("match request already cancelled")

func Open(ctx context.Context, c config.GlobalMatchConf) (*Store, error) {
	writer, err := authoritysql.LoadWriterConfig(os.Getenv)
	if err != nil {
		return nil, err
	}
	return OpenWithPermission(ctx, c, authoritysql.Writer(writer))
}

// OpenWithPermission 保留全部既有校验，由进程显式传同一 boot 的能力。
func OpenWithPermission(ctx context.Context, c config.GlobalMatchConf, permission authoritysql.Permission) (*Store, error) {
	secret := []byte(os.Getenv(c.ProbeSecretEnv))
	if len(secret) < 32 {
		return nil, errors.New("global match probe secret must be at least 32 bytes and injected from the environment")
	}
	if c.CrossRegionWaitSeconds == 0 || c.HardLatencyMs < 20 || c.HardLatencyMs > 1000 || c.ProbeTTLSeconds < 30 || c.ProbeTTLSeconds > 600 {
		return nil, errors.New("global match database or region config invalid")
	}
	dbPlacement, err := dbplacement.Start(ctx, c.DbPlacement)
	if err != nil {
		return nil, err
	}
	db, err := openAuthorityDatabaseWithPermission(ctx, c, permission, dbPlacement.OpenOptions()...)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			db.Close()
		}
	}()
	if err = requireCurrentSchema(ctx, db, c.Database, schemamigrate.Plan); err != nil {
		return nil, err
	}
	backend, err := authoritysql.ParseBackend(c.Backend)
	if err != nil {
		return nil, err
	}
	store := &Store{DB: db, Secret: secret, Config: c, partitioned: backend == authoritysql.BackendTiDB}
	if err = store.CheckCandidateIndexes(ctx); err != nil {
		return nil, err
	}
	ok = true
	return store, nil
}

type scanner interface{ Scan(...any) error }

func scanTicket(s scanner) (*pb.MatchAuthorityTicketRecord, error) {
	t := &pb.MatchAuthorityTicketRecord{}
	err := s.Scan(&t.PlayerId, &t.Ticket, &t.RequestId, &t.Mode, &t.ConfigId, &t.TeamSize, &t.State, &t.EnqueuedMs, &t.NotBeforeMs, &t.ZoneId, &t.RatingCenti, &t.FormationId, &t.TeamId, &t.NetworkProfile, &t.ExpiresMs, &t.SelectedRegion, &t.OwnerAccount, &t.OwnerRevision, &t.RankedContext)
	return t, err
}
func (s *Store) Ticket(ctx context.Context, pid uint64) (*pb.MatchAuthorityTicketRecord, error) {
	if _, present := roleidentity.Original(ctx); present {
		return s.ticketForActor(ctx, pid)
	}
	if _, e := s.DB.ExecContext(ctx, "UPDATE match_authority_ticket SET state=4 WHERE player_id=? AND state=1 AND expires_ms<=CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED)", pid); e != nil {
		return nil, e
	}
	return s.ObservedTicket(ctx, pid)
}

// ObservedTicket 只读一眼这名角色当前的票,没有票回 nil:不加锁、不收到期票,也不要求他就是会话本人(队友、对手、名单成员都能读)。
// 只作预检:占用与释放都在各自持全员 P 的事务里重新核。
func (s *Store) ObservedTicket(ctx context.Context, pid uint64) (*pb.MatchAuthorityTicketRecord, error) {
	t, e := scanTicket(s.DB.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=?", pid))
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	return t, e
}
func now(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (uint64, error) {
	var n uint64
	err := q.QueryRowContext(ctx, "SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED)").Scan(&n)
	return n, err
}
func (s *Store) Now(ctx context.Context) (uint64, error) { return now(ctx, s.DB) }

func (s *Store) SavePlan(ctx context.Context, pid uint64, p *pb.MatchNetworkProfile, expires uint64) error {
	return s.Fenced(ctx, func() error { return s.savePlanOnce(ctx, pid, p, expires) })
}

func (s *Store) savePlanOnce(ctx context.Context, pid uint64, p *pb.MatchNetworkProfile, expires uint64) error {
	if p == nil {
		return ErrOriginalPlayer
	}
	actor := originalPlayer(ctx, pid)
	p = proto.Clone(p).(*pb.MatchNetworkProfile)
	p.OwnerAccount, p.OwnerRevision = actor.OwnerAccount, actor.OwnerRevision
	b, e := proto.Marshal(p)
	if e != nil {
		return e
	}
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = s.lockActor(ctx, tx, pid); e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, "INSERT INTO match_network_profile(player_id,payload,expires_ms) VALUES(?,?,?) ON DUPLICATE KEY UPDATE payload=VALUES(payload),expires_ms=VALUES(expires_ms)", pid, b, expires); e != nil {
		return e
	}
	return tx.Commit()
}
func (s *Store) Profile(ctx context.Context, pid uint64) (*pb.MatchNetworkProfile, uint64, error) {
	var b []byte
	var expires uint64
	e := s.DB.QueryRowContext(ctx, "SELECT payload,expires_ms FROM match_network_profile WHERE player_id=?", pid).Scan(&b, &expires)
	if e != nil {
		return nil, 0, e
	}
	p, e := DecodeProfile(b)
	return p, expires, e
}
func (s *Store) CommitProfile(ctx context.Context, pid uint64, plan, binding string, receipts []*pb.NetworkProbeReceipt, expires uint64) error {
	return s.Fenced(ctx, func() error { return s.commitProfileOnce(ctx, pid, plan, binding, receipts, expires) })
}

func (s *Store) commitProfileOnce(ctx context.Context, pid uint64, plan, binding string, receipts []*pb.NetworkProbeReceipt, expires uint64) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = s.lockActor(ctx, tx, pid); e != nil {
		return e
	}
	var b []byte
	var oldExpiry uint64
	if e = tx.QueryRowContext(ctx, "SELECT payload,expires_ms FROM match_network_profile WHERE player_id=? FOR UPDATE", pid).Scan(&b, &oldExpiry); e != nil {
		return e
	}
	p, e := DecodeProfile(b)
	if e != nil {
		return e
	}
	actor := originalPlayer(ctx, pid)
	if p.OwnerAccount != actor.OwnerAccount || p.OwnerRevision != actor.OwnerRevision {
		return ErrOriginalPlayer
	}
	n, e := now(ctx, tx)
	if e != nil {
		return e
	}
	if p.PlanId != plan || p.SessionBinding != binding || oldExpiry <= n || expires <= n {
		return errors.New("region plan no longer valid")
	}
	p.Receipts = receipts
	b, e = proto.Marshal(p)
	if e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, "UPDATE match_network_profile SET payload=?,expires_ms=? WHERE player_id=?", b, expires, pid); e != nil {
		return e
	}
	// 等待过程中刷新同一会话的实测数据，不修改票号或最初等待时刻。
	active, e := scanTicket(tx.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=? FOR UPDATE", pid))
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	// 整队unit固定入队时全员探测原件；单人刷新不得绕过P全员/Team/launch锁顺序改单票。
	// 入口已关闭的票不再续命：不刷新它的有效期，最长一个探测有效期后自然过期出队。
	if e == nil && active.State == 1 && active.TeamId == 0 && s.Catalog().Open(pb.MatchMode(active.Mode), active.ConfigId) {
		oldProfile, decodeErr := DecodeProfile(active.NetworkProfile)
		if decodeErr != nil {
			return decodeErr
		}
		if oldProfile.SessionBinding == binding {
			// 首选机房列跟着新原件重算（读页分段键，global-match-hierarchical-pools.md §5.2.1 第 6 条）：回执在票的有效期内都有效，
			// 撮合与提交点现算的首选机房只在这里变；不跟着改，换了首选机房的票会留在旧机房段的页里。
			if _, e = tx.ExecContext(ctx, "UPDATE match_authority_ticket SET network_profile=?,expires_ms=?,pool_region=? WHERE player_id=? AND state=1", b, expires, PreferredRegion(p, n), pid); e != nil {
				return e
			}
		}
	}
	return tx.Commit()
}

// Join 的锁和提交只在 SQL：同请求回放返回原票，不重置最初等待时间。
func (s *Store) Join(ctx context.Context, t *pb.MatchAuthorityTicketRecord, plan, binding string) (ticket *pb.MatchAuthorityTicketRecord, created bool, err error) {
	err = s.Fenced(ctx, func() (e error) { ticket, created, e = s.joinOnce(ctx, t, plan, binding); return e })
	return ticket, created, err
}

func (s *Store) joinOnce(ctx context.Context, t *pb.MatchAuthorityTicketRecord, plan, binding string) (*pb.MatchAuthorityTicketRecord, bool, error) {
	if t == nil {
		return nil, false, ErrOriginalPlayer
	}
	actor := originalPlayer(ctx, t.PlayerId)
	t = proto.Clone(t).(*pb.MatchAuthorityTicketRecord)
	t.OwnerAccount, t.OwnerRevision = actor.OwnerAccount, actor.OwnerRevision
	high, low, e := joinRequestParts(t.RequestId)
	if e != nil {
		return nil, false, e
	}
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return nil, false, e
	}
	defer tx.Rollback()
	if e = s.lockActor(ctx, tx, t.PlayerId); e != nil {
		return nil, false, e
	}
	if _, e = tx.ExecContext(ctx, "INSERT IGNORE INTO match_authority_ticket("+ticketColumns+") VALUES(?,'','',0,0,0,0,0,0,0,0,0,0,?,0,0,'',0,?)", t.PlayerId, []byte{}, []byte{}); e != nil {
		return nil, false, e
	}
	old, e := scanTicket(tx.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=? FOR UPDATE", t.PlayerId))
	if e != nil {
		return nil, false, e
	}
	// Join 与 Cancel 永远先争同一玩家行锁。历史不能只放当前票据，否则换票后重放旧请求会复活。
	var original []byte
	var cancelled bool
	var intentOwner string
	var intentRevision uint64
	var exitPrepared bool
	var exitRaw []byte
	pending := false
	e = tx.QueryRowContext(ctx, "SELECT ticket_record,cancelled,owner_account,owner_revision,exit_prepared,spectator_exit FROM match_join_intent WHERE player_id=? AND request_high=? AND request_low=?", t.PlayerId, high, low).Scan(&original, &cancelled, &intentOwner, &intentRevision, &exitPrepared, &exitRaw)
	if e == nil {
		if intentOwner != t.OwnerAccount || intentRevision != t.OwnerRevision {
			return nil, false, ErrOriginalPlayer
		}
		if cancelled {
			return nil, false, ErrJoinCancelled
		}
		replayed := &pb.MatchAuthorityTicketRecord{}
		if e = proto.Unmarshal(original, replayed); e != nil || replayed.Ticket == "" {
			return nil, false, errors.New("match intent original ticket corrupted")
		}
		if replayed.OwnerAccount != t.OwnerAccount || replayed.OwnerRevision != t.OwnerRevision {
			return nil, false, ErrOriginalPlayer
		}
		if replayed.Mode != t.Mode || replayed.ConfigId != t.ConfigId || replayed.TeamSize != t.TeamSize {
			return nil, false, errors.New("duplicate request has different match parameters")
		}
		if replayed.State != 0 {
			if old.Ticket == replayed.Ticket {
				replayed = old
			} else {
				replayed.State = 4
			}
			return replayed, false, tx.Commit()
		}
		if !exitPrepared || old.State != 0 || old.Ticket != replayed.Ticket || old.RequestId != replayed.RequestId {
			return nil, false, ErrOriginalPlayer
		}
		if len(exitRaw) != 0 {
			exit := &pb.MatchSpectatorRecord{}
			if proto.Unmarshal(exitRaw, exit) != nil || exit.PlayerId != t.PlayerId {
				return nil, false, ErrOriginalPlayer
			}
			if e = s.RequireSpectatorExitsClosedTx(ctx, tx, []*pb.MatchSpectatorRecord{exit}); e != nil {
				return nil, false, e
			}
		}
		t, pending = replayed, true
	}
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return nil, false, e
	}
	if e = s.requireMatchEntryTx(ctx, tx, []*pb.MatchAuthorityTicketRecord{t}, nil); e != nil {
		return nil, false, e
	}
	if e = s.RequireNoSpectators(ctx, tx, []uint64{t.PlayerId}); e != nil {
		return nil, false, e
	}
	currentTime, e := now(ctx, tx)
	if e != nil {
		return nil, false, e
	}
	if old.State == 1 && old.ExpiresMs <= currentTime {
		old.State = 4
		if _, e = tx.ExecContext(ctx, "UPDATE match_authority_ticket SET state=4 WHERE player_id=?", t.PlayerId); e != nil {
			return nil, false, e
		}
	}
	if !pending && old.RequestId == t.RequestId && old.Ticket != "" {
		if old.OwnerAccount != t.OwnerAccount || old.OwnerRevision != t.OwnerRevision {
			return nil, false, ErrOriginalPlayer
		}
		if old.Mode != t.Mode || old.ConfigId != t.ConfigId || old.TeamSize != t.TeamSize {
			return nil, false, errors.New("duplicate request has different match parameters")
		}
		if e = saveJoinIntent(ctx, tx, old); e != nil {
			return nil, false, e
		}
		return old, false, tx.Commit()
	}
	if !pending && old.State == 0 && TicketOccupied(old) {
		return nil, false, errors.New("player already has an original match intent pending commit")
	}
	if old.State > 0 && old.State < 4 {
		if old.OwnerAccount != t.OwnerAccount || old.OwnerRevision != t.OwnerRevision {
			return nil, false, ErrOriginalPlayer
		}
		return old, false, tx.Commit()
	}
	var b []byte
	var exp uint64
	if pending {
		b, exp = t.NetworkProfile, t.ExpiresMs
	} else if b, exp, e = s.joinProfileTx(ctx, tx, t, plan, binding); e != nil {
		return nil, false, e
	}
	n, e := now(ctx, tx)
	if e != nil {
		return nil, false, e
	}
	if pending {
		p, decodeErr := DecodeProfile(b)
		if decodeErr != nil {
			return nil, false, decodeErr
		}
		if p.PlanId != plan || p.SessionBinding != binding || exp <= n || len(Latencies(p, n, s.Config.HardLatencyMs)) == 0 || p.OwnerAccount != t.OwnerAccount || p.OwnerRevision != t.OwnerRevision {
			return nil, false, errors.New("original match probe expired, the original request must be cancelled")
		}
	}
	// 首选机房列只给读页分段用（global-match-hierarchical-pools.md §5.2.1 第 6 条），按刚落库的原件现算。
	poolRegion, e := preferredRegionOf(b, n)
	if e != nil {
		return nil, false, e
	}
	if t.Mode == uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM) && len(t.RankedContext) > 0 {
		if e = s.requireRankedAdmissionOpenTx(ctx, tx, n); e != nil {
			return nil, false, e
		}
	}
	t.State = 1
	t.EnqueuedMs = n
	t.NetworkProfile = b
	t.ExpiresMs = exp
	if t.RankedContext == nil {
		t.RankedContext = []byte{}
	}
	_, e = tx.ExecContext(ctx, "UPDATE match_authority_ticket SET ticket=?,request_id=?,mode=?,config_id=?,team_size=?,state=1,enqueued_ms=?,not_before_ms=0,zone_id=?,rating_centi=?,formation_id=0,team_id=?,network_profile=?,expires_ms=?,selected_region=0,pool_region=?,owner_account=?,owner_revision=?,ranked_context=? WHERE player_id=?", t.Ticket, t.RequestId, t.Mode, t.ConfigId, t.TeamSize, t.EnqueuedMs, t.ZoneId, t.RatingCenti, t.TeamId, t.NetworkProfile, t.ExpiresMs, poolRegion, t.OwnerAccount, t.OwnerRevision, t.RankedContext, t.PlayerId)
	if e != nil {
		return nil, false, e
	}
	if e = saveJoinIntent(ctx, tx, t); e != nil {
		return nil, false, e
	}
	return t, true, tx.Commit()
}

func (s *Store) Cancel(ctx context.Context, pid uint64, ticket string) error {
	return s.CancelIntent(ctx, pid, ticket, "")
}

func saveJoinIntent(ctx context.Context, tx *sql.Tx, t *pb.MatchAuthorityTicketRecord) error {
	high, low, e := joinRequestParts(t.RequestId)
	if e != nil {
		return e
	}
	b, e := proto.MarshalOptions{Deterministic: true}.Marshal(t)
	if e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, "INSERT INTO match_join_intent(player_id,request_id,ticket_record,cancelled,request_high,request_low,owner_account,owner_revision,state,created_ms) VALUES(?,?,?,0,?,?,?,?,2,"+fenceNowMsSQL+") ON DUPLICATE KEY UPDATE ticket_record=VALUES(ticket_record),state=2", t.PlayerId, t.RequestId, b, high, low, t.OwnerAccount, t.OwnerRevision)
	return e
}

func joinRequestParts(request string) (uint64, uint64, error) {
	parsed, e := uuid.Parse(request)
	if e != nil || parsed == uuid.Nil || parsed.String() != request {
		return 0, 0, errors.New("invalid match request id")
	}
	return binary.BigEndian.Uint64(parsed[:8]), binary.BigEndian.Uint64(parsed[8:]), nil
}

// CancelIntent 的提交是 UNKNOWN Join 可以安全放弃的唯一依据。墓碑不影响玩家的新 request_id。
// 点名的票或意图是角色过户前的主人留下的:现主人没有可撤的东西,原件原样不动,回成功(QueueRequestClosed 同口径)。
func (s *Store) CancelIntent(ctx context.Context, pid uint64, ticket, request string) error {
	err := s.Fenced(ctx, func() error { return s.cancelIntentOnce(ctx, pid, ticket, request) })
	if errors.Is(err, ErrForeignOriginal) {
		return nil
	}
	return err
}

func (s *Store) cancelIntentOnce(ctx context.Context, pid uint64, ticket, request string) error {
	if request != "" {
		if _, _, e := joinRequestParts(request); e != nil {
			return e
		}
	} else if ticket == "" {
		return errors.New("cancel requires the original request id or ticket")
	}
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = s.lockActor(ctx, tx, pid); e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, "INSERT IGNORE INTO match_authority_ticket("+ticketColumns+") VALUES(?,'','',0,0,0,0,0,0,0,0,0,0,?,0,0,'',0,?)", pid, []byte{}, []byte{}); e != nil {
		return e
	}
	old, e := scanTicket(tx.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=? FOR UPDATE", pid))
	if e != nil {
		return e
	}
	if request == "" && old.Ticket == ticket {
		request = old.RequestId
	}
	// lockActor 已核对会话是角色现主人:下面两处主人不同,都只能是过户前留下的原件。
	actor := originalPlayer(ctx, pid)
	if old.Ticket != "" && ((request != "" && old.RequestId == request) || (ticket != "" && old.Ticket == ticket)) && (old.OwnerAccount != actor.OwnerAccount || old.OwnerRevision != actor.OwnerRevision) {
		return ErrForeignOriginal
	}
	if request != "" {
		high, low, parseErr := joinRequestParts(request)
		if parseErr != nil {
			return parseErr
		}
		var owner string
		var revision uint64
		read := tx.QueryRowContext(ctx, "SELECT owner_account,owner_revision FROM match_join_intent WHERE player_id=? AND request_high=? AND request_low=? FOR UPDATE", pid, high, low).Scan(&owner, &revision)
		if read == nil && (owner != actor.OwnerAccount || revision != actor.OwnerRevision) {
			return ErrForeignOriginal
		}
		if read != nil && !errors.Is(read, sql.ErrNoRows) {
			return read
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO match_join_intent(player_id,request_id,ticket_record,cancelled,request_high,request_low,owner_account,owner_revision,state,created_ms) VALUES(?,?,?,1,?,?,?,?,3,"+fenceNowMsSQL+") ON DUPLICATE KEY UPDATE cancelled=1,state=3", pid, request, []byte{}, high, low, actor.OwnerAccount, actor.OwnerRevision); e != nil {
			return e
		}
	}
	if (old.State == 1 || (old.State == 0 && old.Ticket != "")) && ((request != "" && old.RequestId == request && (ticket == "" || old.Ticket == ticket)) || (request == "" && old.Ticket == ticket)) {
		if _, e = tx.ExecContext(ctx, "UPDATE match_authority_ticket SET state=4 WHERE player_id=? AND state IN(0,1)", pid); e != nil {
			return e
		}
	}
	return tx.Commit()
}

func (s *Store) RequestCancelled(ctx context.Context, pid uint64, request string) (cancelled bool, err error) {
	err = s.Fenced(ctx, func() (e error) { cancelled, e = s.requestCancelledOnce(ctx, pid, request); return e })
	return cancelled, err
}

// QueueRequestClosed 回答「这个请求号还会不会入队」。有撤销墓碑是不会;原件是角色过户前的主人留下的也是不会:
// 现主人沿它 Join 会被拒(joinOnce 核原主人),前主人的旧会话过不了护栏。GetQueueStatus 的 request_cancelled 用它,
// 客户端据此释放本机原意图;把后一种当故障回,客户端会永远卡在排队恢复里。
func (s *Store) QueueRequestClosed(ctx context.Context, pid uint64, request string) (bool, error) {
	cancelled, err := s.RequestCancelled(ctx, pid, request)
	if errors.Is(err, ErrForeignOriginal) {
		return true, nil
	}
	return cancelled, err
}

func (s *Store) requestCancelledOnce(ctx context.Context, pid uint64, request string) (bool, error) {
	if request == "" {
		return false, nil
	}
	high, low, e := joinRequestParts(request)
	if e != nil {
		return false, e
	}
	var cancelled bool
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return false, e
	}
	defer tx.Rollback()
	if e = s.lockActor(ctx, tx, pid); e != nil {
		return false, e
	}
	var owner string
	var revision uint64
	e = tx.QueryRowContext(ctx, "SELECT cancelled,owner_account,owner_revision FROM match_join_intent WHERE player_id=? AND request_high=? AND request_low=?", pid, high, low).Scan(&cancelled, &owner, &revision)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	// lockActor 已核对会话是角色现主人,墓碑主人不同就只能是过户前留下的。
	actor := originalPlayer(ctx, pid)
	if owner != actor.OwnerAccount || revision != actor.OwnerRevision {
		return false, ErrForeignOriginal
	}
	return cancelled, tx.Commit()
}
func (s *Store) Claim(ctx context.Context, f *pb.MatchFormationRecord, group []*pb.MatchAuthorityTicketRecord) error {
	return s.Fenced(ctx, func() error { return s.claimOnce(ctx, f, group) })
}

func (s *Store) claimOnce(ctx context.Context, f *pb.MatchFormationRecord, group []*pb.MatchAuthorityTicketRecord) error {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = s.claimTx(ctx, tx, f, group, nil); e != nil {
		return e
	}
	return tx.Commit()
}

func (s *Store) claimTx(ctx context.Context, tx *sql.Tx, f *pb.MatchFormationRecord, group []*pb.MatchAuthorityTicketRecord, source *matchEntryOriginal) error {
	if err := validatePvpTeamFormation(f, group); err != nil {
		return err
	}
	if e := s.lockOriginalPlayers(ctx, tx, group); e != nil {
		return e
	}
	if e := s.requireMatchEntryTx(ctx, tx, group, source); e != nil {
		return e
	}
	players := make([]uint64, 0, len(group))
	for _, member := range group {
		players = append(players, member.PlayerId)
	}
	if e := s.RequireNoSpectators(ctx, tx, players); e != nil {
		return e
	}
	locked := append([]*pb.MatchAuthorityTicketRecord(nil), group...)
	sort.Slice(locked, func(i, j int) bool { return locked[i].PlayerId < locked[j].PlayerId })
	actual := make(map[uint64]*pb.MatchAuthorityTicketRecord, len(locked))
	for _, want := range locked {
		t, e := scanTicket(tx.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=? FOR UPDATE", want.PlayerId))
		if e != nil {
			return e
		}
		actual[want.PlayerId] = t
	}
	n, e := now(ctx, tx)
	if e != nil {
		return e
	}
	allPreferred := true
	if isPvpTeamSideMode(f.Mode) {
		current := make([]*pb.MatchAuthorityTicketRecord, 0, len(group))
		for _, want := range group {
			current = append(current, actual[want.PlayerId])
		}
		if err := validatePvpTeamFormation(f, current); err != nil {
			return err
		}
	}
	for _, want := range locked {
		t := actual[want.PlayerId]
		p, e := DecodeProfile(t.NetworkProfile)
		if e != nil {
			return e
		}
		rtt, ok := Latencies(p, n, s.Config.HardLatencyMs)[f.PhysicalRegion]
		// 候选扫描之后可能等待行锁；整份探测的有效期也必须在提交点重新检查。
		if t.Ticket != want.Ticket || t.State != 1 || t.NotBeforeMs > n || t.ExpiresMs <= n || !ok || rtt == 0 || !bytes.Equal(t.NetworkProfile, want.NetworkProfile) || t.OwnerAccount != want.OwnerAccount || t.OwnerRevision != want.OwnerRevision || p.OwnerAccount != t.OwnerAccount || p.OwnerRevision != t.OwnerRevision {
			return ErrClaimStale
		}
		if PreferredRegion(p, n) != f.PhysicalRegion {
			allPreferred = false
		}
	}
	// RequeueOnFailure 只在排队成局上为真；点名成局（切磋、活动、整队直接开战）名单固定，不受下面三条约束。
	if f.RequeueOnFailure {
		current := make([]*pb.MatchAuthorityTicketRecord, 0, len(locked))
		for _, member := range locked {
			current = append(current, actual[member.PlayerId])
		}
		if !s.Catalog().Open(pb.MatchMode(f.Mode), f.ConfigId) {
			return ErrTemplateClosed
		}
		// 组里没有陌生人时不必等跨机房阈值：首选机房没有节点就直接放到硬延迟内的机房（D3）。
		if !allPreferred && !singleUnit(current) {
			wait := uint64(s.Config.CrossRegionWaitSeconds) * 1000
			for _, ticket := range current {
				if n < wait || ticket.EnqueuedMs > n-wait {
					return errors.New("cross-region formation requires every member's original wait to reach the threshold")
				}
			}
		}
		if _, admitted := s.admitScope(current, n); !admitted {
			return ErrScopeWait
		}
		if err := s.requireRatedSpread(f.Mode, current, n); err != nil {
			return err
		}
		if f.Mode == uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM) {
			if err := s.freezeRankedFormationContextTx(ctx, tx, f, current, n); err != nil {
				return err
			}
		} else if f.Mode == uint32(pb.MatchMode_MATCH_MODE_POLARITY_5V5) ||
			f.Mode == uint32(pb.MatchMode_MATCH_MODE_SKILL_CLONE) ||
			s.Catalog().BossTrialKind(f.ConfigId) == 5 {
			if err := s.freezeFreePresetFormationContextTx(ctx, tx, f, current); err != nil {
				return err
			}
		}
	}
	f.CreatedMs = n
	f.DeadlineMs = s.battleDeadlineMs(n, f.ConfigId)
	f.State = 1
	f.RetryAtMs = n
	sides := map[uint64]uint32{}
	captains := map[uint64]bool{} // 撮合带进来的队长标记(战斗剧本按队长选用,battle-script.md §5.2)
	for _, member := range f.Members {
		sides[member.PlayerId] = member.TeamIndex
		captains[member.PlayerId] = member.Captain
	}
	f.Members = nil
	for _, t := range group {
		f.Members = append(f.Members, &pb.MatchFormationMember{PlayerId: t.PlayerId, Ticket: t.Ticket, TeamIndex: sides[t.PlayerId], Captain: captains[t.PlayerId]})
	}
	// repeated 消息按 proto2mysql 的同一序列化格式写入，不制造平行成员模型。
	memberValue := &pb.MatchFormationRecord{Members: f.Members}
	mb, e := proto.Marshal(memberValue)
	if e != nil {
		return e
	}
	if f.ActivityContext == nil {
		f.ActivityContext = []byte{}
	}
	if f.RankedContext == nil {
		f.RankedContext = []byte{}
	}
	if f.TournamentContext == nil {
		f.TournamentContext = []byte{}
	}
	if f.CustomDuelRules == nil {
		f.CustomDuelRules = []byte{}
	}
	if f.JianghuDuelContext == nil {
		f.JianghuDuelContext = []byte{}
	}
	if f.TacticalPuzzleContext == nil {
		f.TacticalPuzzleContext = []byte{}
	}
	// release_track 是选点时按选中 battle 节点记下的轨道(发布轨道设计 §2.6),写入后不再改。
	_, e = tx.ExecContext(ctx, "INSERT INTO match_formation("+formationColumns+") VALUES("+strings.TrimSuffix(strings.Repeat("?,", 32), ",")+")", f.BattleId, f.OperationId, 1, f.PhysicalRegion, f.TargetNodeId, f.TargetInstanceId, f.TargetEndpoint, f.Mode, f.ConfigId, mb, []byte{}, f.CreatedMs, f.DeadlineMs, f.RetryAtMs, f.ActivityContext, f.RequeueOnFailure, []byte{}, uint32(0), uint32(0), "", uint32(0), false, f.ReleaseTrack, f.RankedContext, f.RankedSeasonId, f.TournamentContext, f.CustomDuelRules, f.IsWuxingTower, f.JianghuDuelContext, f.TrialVowMask, f.TacticalPuzzleContext, f.TrialRestraintTier)
	if e != nil {
		return e
	}
	for _, t := range locked {
		if _, e = tx.ExecContext(ctx, "UPDATE match_authority_ticket SET state=2,formation_id=?,selected_region=? WHERE player_id=? AND ticket=? AND state=1", f.BattleId, f.PhysicalRegion, t.PlayerId, t.Ticket); e != nil {
			return e
		}
	}
	if f.RankedSeasonId != 0 {
		return trackRankedFormationTx(ctx, tx, f.BattleId, f.RankedSeasonId) // 放在最后:成局闸只占到提交(ranked_rollover.go)
	}
	return nil
}

// ReserveGroup 与成局在同一事务提交，预组队不会短暂暴露为可拆散的单人候选。
func (s *Store) ReserveGroup(ctx context.Context, f *pb.MatchFormationRecord, group []*pb.MatchAuthorityTicketRecord) error {
	return s.Fenced(ctx, func() error { return s.reserveGroupOnce(ctx, f, group) })
}

func (s *Store) reserveGroupOnce(ctx context.Context, f *pb.MatchFormationRecord, group []*pb.MatchAuthorityTicketRecord) error {
	if len(group) == 0 || len(group) > 10 {
		return errors.New("group size invalid")
	}
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = s.reserveGroupTx(ctx, tx, f, group, nil); e != nil {
		return e
	}
	return tx.Commit()
}

func (s *Store) reserveGroupTx(ctx context.Context, tx *sql.Tx, f *pb.MatchFormationRecord, group []*pb.MatchAuthorityTicketRecord, source *matchEntryOriginal) error {
	if e := s.lockOriginalPlayers(ctx, tx, group); e != nil {
		return e
	}
	if e := s.requireMatchEntryTx(ctx, tx, group, source); e != nil {
		return e
	}
	players := make([]uint64, 0, len(group))
	for _, member := range group {
		players = append(players, member.PlayerId)
	}
	if e := s.RequireNoSpectators(ctx, tx, players); e != nil {
		return e
	}
	n, e := now(ctx, tx)
	if e != nil {
		return e
	}
	ordered := append([]*pb.MatchAuthorityTicketRecord(nil), group...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].PlayerId < ordered[j].PlayerId })
	for i, t := range ordered {
		if t.PlayerId == 0 || (i > 0 && ordered[i-1].PlayerId == t.PlayerId) {
			return errors.New("group member identity invalid")
		}
		if _, e = tx.ExecContext(ctx, "INSERT IGNORE INTO match_authority_ticket("+ticketColumns+") VALUES(?,'','',0,0,0,0,0,0,0,0,0,0,?,0,0,'',0,?)", t.PlayerId, []byte{}, []byte{}); e != nil {
			return e
		}
		old, e := scanTicket(tx.QueryRowContext(ctx, "SELECT "+ticketColumns+" FROM match_authority_ticket WHERE player_id=? FOR UPDATE", t.PlayerId))
		if e != nil {
			return e
		}
		if TicketOccupied(old) && !(old.State == 0 && old.Ticket == t.Ticket && old.RequestId == t.RequestId && old.OwnerAccount == t.OwnerAccount && old.OwnerRevision == t.OwnerRevision) {
			return errors.New("group member already has an in-flight ticket")
		}
		var data []byte
		var exp uint64
		if e = tx.QueryRowContext(ctx, "SELECT payload,expires_ms FROM match_network_profile WHERE player_id=?", t.PlayerId).Scan(&data, &exp); e != nil {
			return e
		}
		p, e := DecodeProfile(data)
		if e != nil {
			return e
		}
		if p.OwnerAccount != t.OwnerAccount || p.OwnerRevision != t.OwnerRevision {
			return ErrOriginalPlayer
		}
		if exp <= n {
			return errors.New("group member's region probe expired")
		}
		if _, ok := Latencies(p, n, s.Config.HardLatencyMs)[f.PhysicalRegion]; !ok {
			return errors.New("group has no common data center within the hard latency limit")
		}
		t.NetworkProfile = data
		t.State = 1
		t.EnqueuedMs = n
		t.ExpiresMs = exp
		if _, e = tx.ExecContext(ctx, "UPDATE match_authority_ticket SET ticket=?,request_id=?,mode=?,config_id=?,team_size=?,state=1,enqueued_ms=?,not_before_ms=0,zone_id=?,rating_centi=?,formation_id=0,team_id=?,network_profile=?,expires_ms=?,selected_region=0,owner_account=?,owner_revision=? WHERE player_id=?", t.Ticket, t.RequestId, t.Mode, t.ConfigId, t.TeamSize, n, t.ZoneId, t.RatingCenti, t.TeamId, data, t.ExpiresMs, t.OwnerAccount, t.OwnerRevision, t.PlayerId); e != nil {
			return e
		}
	}
	if e = s.claimTx(ctx, tx, f, group, source); e != nil {
		return e
	}
	return nil
}

// FindDirect 是同一业务意图的恢复入口。查询缺失只表示当前没有已提交成局，不能授权换请求号重试。
func (s *Store) FindDirect(ctx context.Context, key *pb.MatchDirectIntentRecord) (formation *pb.MatchFormationRecord, payload []byte, err error) {
	err = s.Fenced(ctx, func() (e error) { formation, payload, e = s.findDirectOnce(ctx, key); return e })
	return formation, payload, err
}

func (s *Store) findDirectOnce(ctx context.Context, key *pb.MatchDirectIntentRecord) (*pb.MatchFormationRecord, []byte, error) {
	if key == nil {
		return nil, nil, ErrDirectConflict
	}
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return nil, nil, e
	}
	defer tx.Rollback()
	// 玩家本人发起的意图才有调用者可核;服务端代发的没有这名玩家的会话,不锁调用者(directIntentOwnedBySession)。
	sessionOwned := directIntentOwnedBySession(key.Kind)
	actor := originalPlayer(ctx, key.OwnerId)
	if sessionOwned {
		if e = s.lockActor(ctx, tx, key.OwnerId); e != nil {
			return nil, nil, e
		}
	}
	var id uint64
	var payload []byte
	var cancelled bool
	var owner string
	var revision uint64
	e = tx.QueryRowContext(ctx, "SELECT battle_id,payload,cancelled,owner_account,owner_revision FROM match_direct_intent WHERE kind=? AND owner_id=? AND request_high=? AND request_low=?", key.Kind, key.OwnerId, key.RequestHigh, key.RequestLow).Scan(&id, &payload, &cancelled, &owner, &revision)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if e != nil {
		return nil, nil, e
	}
	// 玩家本人发起的意图已由 lockActor 核对会话是角色现主人,原件主人不同就只能是过户前留下的。服务端代发的意图主人列是空的,没有可比的。
	if sessionOwned && (owner != actor.OwnerAccount || revision != actor.OwnerRevision) {
		return nil, nil, ErrForeignOriginal
	}
	if e = tx.Commit(); e != nil {
		return nil, nil, e
	}
	if cancelled {
		return nil, payload, ErrDirectCancelled
	}
	if id == 0 {
		return nil, payload, nil
	}
	f, e := s.Formation(ctx, id)
	return f, payload, e
}

// 拒战和应战竞争相同意图主键；拒战墓碑没有成局，迟到接受不能越过它。
func (s *Store) DeclineDirect(ctx context.Context, key *pb.MatchDirectIntentRecord, payload []byte) (declined bool, err error) {
	err = s.Fenced(ctx, func() (e error) { declined, e = s.declineDirectOnce(ctx, key, payload); return e })
	return declined, err
}

func (s *Store) declineDirectOnce(ctx context.Context, key *pb.MatchDirectIntentRecord, payload []byte) (bool, error) {
	if key == nil || key.Kind != 3 || key.OwnerId == 0 || (key.RequestHigh == 0 && key.RequestLow == 0) || len(payload) == 0 {
		return false, errors.New("decline-battle original intent invalid")
	}
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return false, e
	}
	defer tx.Rollback()
	if e = s.lockActor(ctx, tx, key.OwnerId); e != nil {
		return false, e
	}
	actor := originalPlayer(ctx, key.OwnerId)
	if _, e = tx.ExecContext(ctx, "INSERT IGNORE INTO match_direct_intent(kind,owner_id,request_high,request_low,payload,battle_id,cancelled,owner_account,owner_revision,created_ms) VALUES(?,?,?,?,?,0,0,?,?,"+fenceNowMsSQL+")", key.Kind, key.OwnerId, key.RequestHigh, key.RequestLow, payload, actor.OwnerAccount, actor.OwnerRevision); e != nil {
		return false, e
	}
	var original []byte
	var battle uint64
	var owner string
	var revision uint64
	if e = tx.QueryRowContext(ctx, "SELECT payload,battle_id,owner_account,owner_revision FROM match_direct_intent WHERE kind=? AND owner_id=? AND request_high=? AND request_low=? FOR UPDATE", key.Kind, key.OwnerId, key.RequestHigh, key.RequestLow).Scan(&original, &battle, &owner, &revision); e != nil {
		return false, e
	}
	if owner != actor.OwnerAccount || revision != actor.OwnerRevision {
		return false, ErrOriginalPlayer
	}
	return battle == 0 && bytes.Equal(original, payload), tx.Commit()
}

func DirectUUIDKey(kind uint32, owner uint64, request string) (*pb.MatchDirectIntentRecord, error) {
	high, low, e := joinRequestParts(request)
	if e != nil {
		return nil, e
	}
	return &pb.MatchDirectIntentRecord{Kind: kind, OwnerId: owner, RequestHigh: high, RequestLow: low}, nil
}

// ReserveDirect 原业务意图、全成员占用和固定机房成局一次提交；超时重试返回原成局，不再发新 operation。
func (s *Store) ReserveDirect(ctx context.Context, key *pb.MatchDirectIntentRecord, payload []byte, f *pb.MatchFormationRecord, group []*pb.MatchAuthorityTicketRecord) (*pb.MatchFormationRecord, error) {
	original, err := s.PrepareDirectAdmission(ctx, key, payload, f, group)
	if err != nil {
		return nil, err
	}
	if original.BattleId != 0 {
		return s.Formation(ctx, original.BattleId)
	}
	return s.CompletePreparedDirect(ctx, original)
}
func scanFormation(s scanner) (*pb.MatchFormationRecord, error) {
	f := &pb.MatchFormationRecord{}
	var members, prepared []byte
	// release_track 是迁移补出来的 MEDIUMTEXT 列(proto2mysql 对非键 string 列不写默认值):补列之前写的行读出来是 NULL,按空串处理,即 stable。
	var releaseTrack sql.NullString
	var rankedCtx, tournamentCtx, customDuelRules, jianghuDuelCtx, tacticalPuzzleCtx []byte
	var rankedSeason, trialVowMask, trialRestraintTier sql.NullInt64
	var isWuxingTower sql.NullBool
	e := s.Scan(&f.BattleId, &f.OperationId, &f.State, &f.PhysicalRegion, &f.TargetNodeId, &f.TargetInstanceId, &f.TargetEndpoint, &f.Mode, &f.ConfigId, &members, &f.CreateRequest, &f.CreatedMs, &f.DeadlineMs, &f.RetryAtMs, &f.ActivityContext, &f.RequeueOnFailure, &prepared, &f.OutcomeProtocolVersion, &f.PreflightSupportedVersion, &f.PreflightInstanceId, &f.AdoptedOutcomeProtocolVersion, &f.AdoptedOutcomeObserved, &releaseTrack, &rankedCtx, &rankedSeason, &tournamentCtx, &customDuelRules, &isWuxingTower, &jianghuDuelCtx, &trialVowMask, &tacticalPuzzleCtx, &trialRestraintTier)
	if e != nil {
		return nil, e
	}
	f.ReleaseTrack = releaseTrack.String
	f.RankedContext = rankedCtx
	f.TournamentContext = tournamentCtx
	f.CustomDuelRules = customDuelRules
	f.IsWuxingTower = isWuxingTower.Valid && isWuxingTower.Bool
	f.JianghuDuelContext = jianghuDuelCtx
	f.TacticalPuzzleContext = tacticalPuzzleCtx
	if rankedSeason.Valid && rankedSeason.Int64 > 0 {
		f.RankedSeasonId = uint32(rankedSeason.Int64)
	}
	if trialVowMask.Valid && trialVowMask.Int64 > 0 {
		f.TrialVowMask = uint32(trialVowMask.Int64)
	}
	if trialRestraintTier.Valid && trialRestraintTier.Int64 > 0 {
		f.TrialRestraintTier = uint32(trialRestraintTier.Int64)
	}
	m := &pb.MatchFormationRecord{}
	if e = proto.Unmarshal(members, m); e != nil {
		return nil, e
	}
	f.Members = m.Members
	if e = proto.Unmarshal(prepared, m); e != nil {
		return nil, e
	}
	f.Prepared = m.Prepared
	return f, nil
}

// retry_at_ms 同时是工作租约的代次和截止时间，只有当前代次才能提交状态。
// 租约不续期：所有备战/建房准入期限不超过本代次；失联后须到期才能恢复。
// 开打成功（state 4）之后不再有租约，这一列改记到期终局恢复下次访问这一局的时刻：finish 排在权威截止加宽限，等证据时再往后排，
// COMPLETE 落库后是 terminalOutcomeNoRetryMs。沿 (state,retry_at_ms) 的扫描因此只读得到此刻该办的局。
var ErrWorkLease = errors.New("formation work lease expired or held by another replica")

const WorkLeaseMs uint64 = 120000

// ErrAwaitingExpiredOutcome 表示成局已过权威截止、不再发工作租约（2026-10-22 修复，social-match-battle#0）：
// 自动路径会裁决的(autoTerminalOriginal)只剩到期终局恢复一个出口,其余只能人工处置(formationfix)。判定规则见 awaitsExpiredOutcome。
var ErrAwaitingExpiredOutcome = errors.New("formation passed its authority deadline, only expired outcome recovery or manual resolution can decide it")

// awaitsExpiredOutcome：已持久 Create 原件且已过权威截止的成局，不再发工作租约，也不进 Pending 候选。
// 原件可裁决的，唯一出口是 RecoverExpiredOutcomes 在原 P→formation 锁内争唯一 SQL 终局，而它要求工作租约已经到期；
// worker 此时能做的只剩查询目标 Battle 后 Unknown，每次取租约都把 retry_at 再推后 120 秒，多副本巡检或重放的开局请求
// 一直抢在前面时，到期出口迟迟走不到，票据停在 state 2/3。
// 2026-11-06 起不分终局协议(原先只拦 v1,评审 B4 残余):成局行协议不是 1 的局任何自动路径都不裁决,过截止后仍被
// AcquireWork 每次续 120 秒,retry_at_ms 一直在变,人工处置工具也因摘要与租约不断变化而处置不了,只能空转。
// 现在它们与其余不可裁决的局一样停住:巡检计数(CountStrandedExpiredFormations)、formationfix 处置。
// expiredOutcomeSQL 是同一规则的 SQL 写法，供候选扫描在索引侧过滤，两处必须一起改。
func awaitsExpiredOutcome(f *pb.MatchFormationRecord, nowMs uint64) bool {
	return len(f.CreateRequest) != 0 && f.DeadlineMs != 0 && f.DeadlineMs <= nowMs
}

const expiredOutcomeSQL = "(LENGTH(create_request)>0 AND deadline_ms>0 AND deadline_ms<=CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED))"

// expiredInFlightSQL 圈出「已过权威截止加终局宽限、仍在途(state 2/3/4)、带持久 Create 原件、排期已到」的成局
// (表别名 f),按顺序绑定两个参数:TiDB 时刻、TiDB 时刻减 terminalOutcomeGraceMs。人工处置的列表
// (ListStrandedFormations)与巡检计数(CountStrandedExpiredFormations)共用这一条,两边口径一致(2026-11-06)。
// 排期已到(retry_at_ms 不晚于此刻,2026-12-18)让索引 (state,retry_at_ms) 只读此刻该办的局。原先的条件是「COMPLETE 还没退休」
// (retry_at_ms < terminalOutcomeNoRetryMs),每次都要读过全部在打的局、再逐行回表看截止。还在打的局排在截止加宽限
// (Store.finish),两个条件一起把它们挡在索引范围之外。已过截止加宽限、排期却没到的只有两种,都不是此刻要人处置的:
// 工作租约没到期(至多再过一个 WorkLeaseMs),自动路径正等下次取证(至多 deadlineHeldPatienceMs)。
const expiredInFlightSQL = "f.state IN(2,3,4) AND f.retry_at_ms<=? AND f.deadline_ms>0 AND f.deadline_ms<=? AND LENGTH(f.create_request)>0"

// dueFormationAuditRows 是巡检的两个计数(CountStrandedExpiredFormations、CountOverdueDeadlineAborts)每个状态最多看的局数。
// 排期已到的局平时接近 0,恢复停过一阵之后会积到几十万:每个副本每分钟都读完它们的话,读数自己先超时,还和恢复抢同一个库。
const dueFormationAuditRows = 1000

// dueFormationIDs 取排期已到的在途成局里最早到期的一批,每个状态至多 dueFormationAuditRows 局。只读索引 (state,retry_at_ms),不回表。
func (s *Store) dueFormationIDs(ctx context.Context, stamp uint64) ([]uint64, error) {
	const head = "(SELECT battle_id FROM match_formation WHERE state=? AND retry_at_ms<=? ORDER BY retry_at_ms LIMIT ?)"
	rows, err := s.DB.QueryContext(ctx, head+" UNION ALL "+head+" UNION ALL "+head,
		2, stamp, dueFormationAuditRows, 3, stamp, dueFormationAuditRows, 4, stamp, dueFormationAuditRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// CountStrandedExpiredFormations 数过了截止、到期终局恢复却裁决不了的成局（2026-10-22 评审补，social-match-battle#0）：
// expiredInFlightSQL 圈出的成局里，不满足到期恢复候选形状 recoverableOutcomeShapeSQL 的（终局协议不是 1、能力证据缺失、
// preflight_instance 与 target 不一致、adopted 观察值不合法、operation 为空等），即 formationfix 列表里 shape_invalid 一类。
// 它们领不到租约、不进 Pending、也不会被到期恢复选中，票据静默停在 state 2/3/4，所以由巡检单独报数。
// 2026-11-06 与人工处置列表对齐口径：补上 state 4（已开局的同类局同样没有出口）与非 v1 成局（原先 expiredOutcomeSQL 只认 v1，
// 它们根本不在计数里）；截止加终局宽限之后才算（与列表、到期恢复同一分界），COMPLETE 已退休的不算。
// 2026-12-18 起只数排期已到的（见 expiredInFlightSQL）：工作租约还没到期的局等租约到期才数进来，至多晚一个 WorkLeaseMs。
// 只读，只给报数用，不参与任何释放判定；处置见 cross-zone-matchmaking.md §13.3。只看 dueFormationIDs 取出的那一批（2026-12-22）：
// 这类局没人改它们的排期，一直排在最前面；积压超过一批时这个数是下界。
// 形状合格但 Create 正文与成局字段对不上（original_mismatch）的一类 SQL 判不出，不计入：到期恢复每次访问时计
// global_flow_total{stage="recover",outcome="original_mismatch"}，列表里单列一类。
func (s *Store) CountStrandedExpiredFormations(ctx context.Context) (uint64, error) {
	stamp, err := s.Now(ctx)
	if err != nil {
		return 0, err
	}
	if stamp < terminalOutcomeGraceMs {
		return 0, nil
	}
	ids, err := s.dueFormationIDs(ctx, stamp)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	var stranded uint64
	err = s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM match_formation f WHERE "+expiredInFlightSQL+" AND NOT ("+recoverableOutcomeShapeSQL+") AND f.battle_id IN("+sqlPlaceholders(len(ids))+")",
		uint64Args([]any{stamp, stamp - terminalOutcomeGraceMs}, ids)...).Scan(&stranded)
	return stranded, err
}

func (s *Store) AcquireWork(ctx context.Context, id uint64) (*pb.MatchFormationRecord, error) {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	f, e := scanFormation(tx.QueryRowContext(ctx, "SELECT "+formationColumns+" FROM match_formation WHERE battle_id=? FOR UPDATE", id))
	if e != nil {
		return nil, e
	}
	n, e := now(ctx, tx)
	if e != nil {
		return nil, e
	}
	if f.State >= 4 || f.RetryAtMs > n {
		return nil, ErrWorkLease
	}
	if awaitsExpiredOutcome(f, n) {
		return nil, ErrAwaitingExpiredOutcome
	}
	if f.State == 1 && f.RetryAtMs != f.CreatedMs {
		f.State = 3
	}
	f.RetryAtMs = n + WorkLeaseMs
	if _, e = tx.ExecContext(ctx, "UPDATE match_formation SET retry_at_ms=?,state=? WHERE battle_id=?", f.RetryAtMs, f.State, id); e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	return f, nil
}
func checkWork(ctx context.Context, tx *sql.Tx, f, work *pb.MatchFormationRecord) error {
	n, e := now(ctx, tx)
	if e != nil {
		return e
	}
	if work == nil || work.BattleId != f.BattleId || work.RetryAtMs == 0 || f.RetryAtMs != work.RetryAtMs || f.RetryAtMs <= n || f.State >= 4 {
		return ErrWorkLease
	}
	return nil
}
func (s *Store) CheckWork(ctx context.Context, work *pb.MatchFormationRecord) error {
	if work == nil {
		return ErrWorkLease
	}
	var active bool
	e := s.DB.QueryRowContext(ctx, "SELECT state IN(1,2,3) AND retry_at_ms=? AND retry_at_ms>CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED) FROM match_formation WHERE battle_id=?", work.RetryAtMs, work.BattleId).Scan(&active)
	if e != nil {
		return e
	}
	if !active {
		return ErrWorkLease
	}
	return nil
}

// CreateIntentPersisted 在本代工作租约仍有效时回答原 operation 是否已持久 Create 原件；租约失效回 ErrWorkLease。
// 返回 false 是"原 operation 从未、也不会再向任何 Battle 发出 Create"的正面证据：gather 只在
// SaveSupportedIntent 于同一租约提交成功、且发送前 CheckWork 仍有效之后才发 Create，而租约被接管后
// 旧 worker 的 SaveIntent / CheckWork 都因 retry_at 不符被拒。持租约者本身不会与这次读取并发写原件。
// 调用方据此不必等目标 Battle 应答即可按发房前失败收尾（2026-10-22 修复，social-match-battle#0）。
func (s *Store) CreateIntentPersisted(ctx context.Context, work *pb.MatchFormationRecord) (bool, error) {
	if work == nil {
		return false, ErrWorkLease
	}
	var persisted bool
	e := s.DB.QueryRowContext(ctx, "SELECT LENGTH(create_request)>0 FROM match_formation WHERE battle_id=? AND state IN(1,2,3) AND retry_at_ms=? AND retry_at_ms>CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED)", work.BattleId, work.RetryAtMs).Scan(&persisted)
	if errors.Is(e, sql.ErrNoRows) {
		return false, ErrWorkLease
	}
	return persisted, e
}

// 先持久备战时精确端点，恢复取消不再重新读取可能已经迁移的玩家位置。
func (s *Store) Prepared(ctx context.Context, work *pb.MatchFormationRecord, pid uint64, endpoint string) error {
	id := work.GetBattleId()
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	f, e := scanFormation(tx.QueryRowContext(ctx, "SELECT "+formationColumns+" FROM match_formation WHERE battle_id=? FOR UPDATE", id))
	if e != nil {
		return e
	}
	if e = checkWork(ctx, tx, f, work); e != nil {
		return e
	}
	if f.State != 1 {
		return errors.New("formation owning the preparation already entered recovery or a terminal state")
	}
	for _, p := range f.Prepared {
		if p.PlayerId == pid {
			return nil
		}
	}
	f.Prepared = append(f.Prepared, &pb.MatchPreparedEndpoint{PlayerId: pid, Endpoint: endpoint})
	b, e := proto.Marshal(&pb.MatchFormationRecord{Prepared: f.Prepared})
	if e != nil {
		return e
	}
	if _, e = tx.ExecContext(ctx, "UPDATE match_formation SET prepared=? WHERE battle_id=? AND state=1", b, id); e != nil {
		return e
	}
	return tx.Commit()
}
func (s *Store) Formation(ctx context.Context, id uint64) (*pb.MatchFormationRecord, error) {
	return scanFormation(s.DB.QueryRowContext(ctx, "SELECT "+formationColumns+" FROM match_formation WHERE battle_id=?", id))
}

// Pending 读本副本负责的、到期待推进的成局（片号 = battle_id，见 work_owner.go）。按片过滤放在 LIMIT 之前：
// 一个副本备战槽满了、手里积压的成局留在队头，也占不住别的副本的名额。推进的互斥仍靠 AcquireWork 的工作租约。
func (s *Store) Pending(ctx context.Context) ([]*pb.MatchFormationRecord, error) {
	source, owned, shardArgs := s.WorkShardScan(workFormationRecovery, "match_formation")
	// 过截止、已持久 Create 原件的成局（2026-11-06 起不分终局协议，见 awaitsExpiredOutcome）不在这里：可裁决的只归到期终局恢复，
	// 其余只能人工处置；留在这里既领不到租约，还会占住前 32 个名额挡住后面的成局。
	r, e := s.DB.QueryContext(ctx, "SELECT "+formationColumns+" FROM "+source+" WHERE state IN(1,2,3) AND retry_at_ms<=CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED) AND NOT "+expiredOutcomeSQL+" AND "+owned+" ORDER BY retry_at_ms LIMIT 32", shardArgs...)
	if e != nil {
		return nil, e
	}
	defer r.Close()
	var out []*pb.MatchFormationRecord
	for r.Next() {
		f, e := scanFormation(r)
		if e != nil {
			return nil, e
		}
		out = append(out, f)
	}
	return out, r.Err()
}
func (s *Store) SaveIntent(ctx context.Context, work *pb.MatchFormationRecord, request []byte) ([]byte, error) {
	return s.saveIntent(ctx, work, request, nil)
}

// 能力证明和完整v1正文先于任何Create提交，adopted必须另取原创建回执。
func (s *Store) SaveSupportedIntent(ctx context.Context, work *pb.MatchFormationRecord, request []byte, capability *battlepb.QueryBattleCreationResponse) ([]byte, error) {
	if work == nil || capability == nil || capability.TargetInstanceId != work.TargetInstanceId || capability.SupportedOutcomeProtocolVersion != 1 || capability.State != battlepb.BattleCreationState_BATTLE_CREATION_ABSENT {
		return nil, errors.New("original Battle instance did not prove outcome protocol 1 support or already has an unknown creation")
	}
	r := &battlepb.CreateBattleRequest{}
	if proto.Unmarshal(request, r) != nil || r.BattleId != work.BattleId || r.PlacementOperationId != work.OperationId || r.TargetInstanceId != work.TargetInstanceId || r.OutcomeProtocolVersion != 1 || r.DeadlineMs == 0 {
		return nil, errors.New("outcome protocol Create original incomplete")
	}
	return s.saveIntent(ctx, work, request, capability)
}
func (s *Store) saveIntent(ctx context.Context, work *pb.MatchFormationRecord, request []byte, capability *battlepb.QueryBattleCreationResponse) ([]byte, error) {
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	f, e := scanFormation(tx.QueryRowContext(ctx, "SELECT "+formationColumns+" FROM match_formation WHERE battle_id=? FOR UPDATE", work.GetBattleId()))
	if e != nil {
		return nil, e
	}
	if e = checkWork(ctx, tx, f, work); e != nil {
		return nil, e
	}
	if f.State == 1 {
		version, supported, instance := uint32(0), uint32(0), ""
		if capability != nil {
			version, supported, instance = 1, 1, capability.TargetInstanceId
			// 2026-11-05 修复:落库前在锁内跑 COMPLETE 只看原件的全部判据(含截止 ABORT 读的那部分),不合格就不持久、不发 Create(validateSupportedIntent)。
			if e = validateSupportedIntent(f, request, instance); e != nil {
				return nil, e
			}
		}
		if _, e = tx.ExecContext(ctx, "UPDATE match_formation SET state=2,create_request=?,outcome_protocol_version=?,preflight_supported_version=?,preflight_instance_id=? WHERE battle_id=?", request, version, supported, instance, f.BattleId); e != nil {
			return nil, e
		}
		f.CreateRequest = request
	} else if !bytes.Equal(f.CreateRequest, request) || (capability != nil && (f.OutcomeProtocolVersion != 1 || f.PreflightSupportedVersion != 1 || f.PreflightInstanceId != capability.TargetInstanceId)) {
		return nil, errors.New("persisted Create original or capability evidence conflict")
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	return f.CreateRequest, nil
}

func (s *Store) RecordBattleAdopted(ctx context.Context, work *pb.MatchFormationRecord, instance string, version uint32) error {
	if work == nil || instance != work.TargetInstanceId {
		return errors.New("Battle adopted-version original mismatch")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	f, err := scanFormation(tx.QueryRowContext(ctx, "SELECT "+formationColumns+" FROM match_formation WHERE battle_id=? FOR UPDATE", work.BattleId))
	if err != nil {
		return err
	}
	// 回执可能迟于工作租约；事实属于固定原op/UUID，不能因换worker丢掉明确adopted0。
	if f.OperationId != work.OperationId || f.TargetInstanceId != work.TargetInstanceId {
		return errors.New("adopted-version receipt original operation mismatch")
	}
	if f.OutcomeProtocolVersion != 1 || f.PreflightSupportedVersion != 1 || f.PreflightInstanceId != instance || f.TargetInstanceId != instance || (f.AdoptedOutcomeObserved && f.AdoptedOutcomeProtocolVersion != version) {
		return errors.New("missing original pre-launch capability evidence or adopted receipt conflict")
	}
	if _, err = tx.ExecContext(ctx, "UPDATE match_formation SET adopted_outcome_protocol_version=?,adopted_outcome_observed=1 WHERE battle_id=?", version, work.BattleId); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) Unknown(ctx context.Context, work *pb.MatchFormationRecord) error {
	if work == nil {
		return ErrWorkLease
	}
	r, e := s.DB.ExecContext(ctx, "UPDATE match_formation SET state=3 WHERE battle_id=? AND retry_at_ms=? AND retry_at_ms>CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED) AND state IN(1,2,3)", work.BattleId, work.RetryAtMs)
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e == nil && n == 0 {
		return s.CheckWork(ctx, work) // 已是 UNKNOWN 的同代重放仍然幂等。
	}
	return e
}
func (s *Store) Finish(ctx context.Context, work *pb.MatchFormationRecord, success bool) error {
	return s.finish(ctx, work, success, nil)
}

// FinishFailed 是发房前失败的收尾，culprits 是确定由自己导致失败的成员（掉线、不在场景、配表不一致）。
// 排队成局失败时，肇事者的票直接终止、不回队，其余成员保留原入队时刻回队。
// 肇事者属于整队时绝不拆队：队伍收尾见到他这张终止的票，就把整单撤出队列（requeueFailedTeamLaunchTx）。
func (s *Store) FinishFailed(ctx context.Context, work *pb.MatchFormationRecord, culprits []uint64) error {
	return s.finish(ctx, work, false, culprits)
}

func (s *Store) finish(ctx context.Context, work *pb.MatchFormationRecord, success bool, culprits []uint64) error {
	id := work.GetBattleId()
	tx, e := s.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	f, e := scanFormation(tx.QueryRowContext(ctx, "SELECT "+formationColumns+" FROM match_formation WHERE battle_id=? FOR UPDATE", id))
	if e != nil {
		return e
	}
	if e = checkWork(ctx, tx, f, work); e != nil {
		return e
	}
	// 发房前失败可沿原合同释放；一旦持久Create，运行时ABORTED/连接失败都不等于
	// 本权威已提交ABORT。保留原票给唯一SQL终局恢复，绝不能先state5或换新轮票。
	if !success && len(f.CreateRequest) != 0 {
		return errors.New("persisted Create original exists, failure cleanup must wait for the single SQL terminal outcome")
	}
	n, e := now(ctx, tx)
	if e != nil {
		return e
	}
	state, ticketState, retryAt := uint32(5), uint32(4), f.RetryAtMs
	if success {
		state = 4
		ticketState = 3
		// 开打成功:权威截止加宽限之前这一局没有终局可恢复,把到期恢复下次访问它的时刻直接排到那时(2026-12-18)。
		// 原先留着工作租约的值,两分钟内就过期,此后到期恢复的每一页、每分钟的两条巡检都要沿 (state,retry_at_ms) 读过全部在打的局。
		// 租约到此为止:state 4 不再发租约(AcquireWork),持租者之后的提交也被 checkWork 按 state 拒掉。
		retryAt = saturatingAddMs(f.DeadlineMs, terminalOutcomeGraceMs)
	}
	if !success && f.RequeueOnFailure {
		ticketState = 1
	}
	if _, e = tx.ExecContext(ctx, "UPDATE match_formation SET state=?,retry_at_ms=? WHERE battle_id=?", state, retryAt, id); e != nil {
		return e
	}
	culprit := make(map[uint64]bool, len(culprits))
	for _, player := range culprits {
		culprit[player] = true
	}
	for _, m := range f.Members {
		memberState := ticketState
		formationID, region := id, f.PhysicalRegion
		var notBefore uint64
		if memberState == 1 {
			formationID = 0
			region = 0
			notBefore = n + 1000
			if culprit[m.PlayerId] {
				memberState = 4
			}
		}
		if _, e = tx.ExecContext(ctx, "UPDATE match_authority_ticket SET state=?,formation_id=?,selected_region=?,not_before_ms=? WHERE player_id=? AND ticket=? AND formation_id=?", memberState, formationID, region, notBefore, m.PlayerId, m.Ticket, id); e != nil {
			return e
		}
	}
	if !success {
		// 群仙问道赛这一局发房前失败:对局在同一事务里退回可重开的状态,确定缺席的一方撤掉就绪(tournament_launch.go)。
		if e = s.releaseTournamentBattleTx(ctx, tx, f, tournamentLaunchFailed, culprits, n); e != nil {
			return e
		}
		if e = settleRankedBattleTx(ctx, tx, id, f.RankedSeasonId, nil); e != nil {
			return e
		}
	}
	return tx.Commit()
}
