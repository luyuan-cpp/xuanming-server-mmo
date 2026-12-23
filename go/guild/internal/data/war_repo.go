package data

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"

	"google.golang.org/protobuf/proto"

	assetpb "proto/common/asset"
	rollbackpb "proto/common/rollback"
	pb "proto/guild"
	"shared/assetop"
	"shared/workshard"

	"guild/internal/constants"
	"guild/internal/war"
)

// 帮会全天帮战 V2 仓储（锁序 13..19，全部接在 guild_name_hold=12 之后，绝不回头锁旧表）。
const (
	guildWarLeylineTable        = "guild_war_leyline"
	guildWarGarrisonTable       = "guild_war_garrison"
	guildWarWeeklyProgressTable = "guild_war_weekly_progress"
	guildWarPlayerStateTable    = "guild_war_player_state"
	guildWarBountyTable         = "guild_war_bounty"
	guildWarBattleTable         = "guild_war_battle"
	guildWarRivalryTable        = "guild_war_rivalry"
	guildWarFeudTable           = "guild_war_feud"
)

// bountyPayoutCounterRefID:每日领赏计数行(WAR_BOUNTY_PAYOUT)只有一行,ref_id 固定为 1。
const bountyPayoutCounterRefID uint32 = 1

var (
	ErrWarPeaceCooldown     = errors.New("war: peace cooldown active")
	ErrWarGarrisonFull      = errors.New("war: garrison slots full")
	ErrWarGarrisonCooldown  = errors.New("war: garrison refresh cooldown")
	ErrWarMilestoneLocked   = errors.New("war: milestone locked or merit insufficient")
	ErrWarMilestoneClaimed  = errors.New("war: milestone already claimed")
	ErrWarDividendEmpty     = errors.New("war: no claimable dividend shares")
	ErrWarBountyActive      = errors.New("war: target already has active bounty or immunity")
	ErrWarBountyLimit       = errors.New("war: bounty daily limit reached")
	ErrWarTrackCooldown     = errors.New("war: track cooldown active")
	ErrWarBattleAlreadyDone = errors.New("war: battle already settled")
	ErrWarFeudCooldown      = errors.New("war: feud issue cooldown active")
	ErrWarFeudAlreadyActive = errors.New("war: guild already has pending or active feud")
	ErrWarFeudNotFound      = errors.New("war: feud not found or resolved")
	// ErrWarSettleStale:结算事务在行锁内发现事务外读到的基准(灵脉快照、攻方帮会是否还在、追杀令普通读、领赏计数)
	// 已被并发结算或解散改掉,整笔回滚、什么都没写。调用方整笔重读重算(r2-gw#3),有界次数用完再交给 Kafka 重投。
	ErrWarSettleStale = errors.New("war: settlement basis changed by a concurrent writer")
	// errWarBountyNotDue:到期收尾锁住追杀令后发现它已不是到期的 ACTIVE(被结单 / 撕单 / 别的副本已收尾),整笔回滚。
	errWarBountyNotDue = errors.New("war: bounty no longer due for expiry")
)

type WarRepo struct {
	guilds *GuildRepo
	db     *sql.DB
	seq    assetop.SeqTables
}

func NewWarRepo(guilds *GuildRepo) (*WarRepo, error) {
	if guilds == nil {
		return nil, errors.New("guild war repo: nil GuildRepo")
	}
	seq, err := GuildSeqTables()
	if err != nil {
		return nil, fmt.Errorf("guild war repo: %w", err)
	}
	return &WarRepo{guilds: guilds, db: guilds.db, seq: seq}, nil
}

// EnsureZoneLeylines 确保指定 zone 的 3 座灵脉行存在（幂等 INSERT IGNORE）。
func (r *WarRepo) EnsureZoneLeylines(ctx context.Context, zoneID uint32, nowMs uint64) error {
	if zoneID == 0 {
		return nil
	}
	for _, meta := range war.AllLeylines {
		if _, err := r.db.ExecContext(ctx,
			"INSERT IGNORE INTO `"+guildWarLeylineTable+"` (`zone_id`,`leyline_id`,`owner_guild_id`,`banner_hp`,`shield_until_ms`,`captured_at_ms`,`last_dividend_at_ms`,`dividend_week_key`,`weekly_dividend_count`,`last_siege_alert_ms`,`updated_ms`) VALUES (?,?,0,?,0,0,?,0,0,0,?)",
			zoneID, meta.ID, war.DefaultLeylineCaptureInitHP, nowMs, nowMs); err != nil {
			return fmt.Errorf("ensure leyline zone=%d id=%d: %w", zoneID, meta.ID, err)
		}
	}
	return nil
}

func (r *WarRepo) ListLeylines(ctx context.Context, zoneID uint32) ([]*pb.GuildWarLeylineRecord, error) {
	rows, err := r.db.QueryContext(ctx,
		"SELECT `zone_id`,`leyline_id`,`owner_guild_id`,`banner_hp`,`shield_until_ms`,`captured_at_ms`,`last_dividend_at_ms`,`dividend_week_key`,`weekly_dividend_count`,`last_siege_alert_ms`,`updated_ms` FROM `"+guildWarLeylineTable+"` WHERE `zone_id` = ? ORDER BY `leyline_id` ASC",
		zoneID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.GuildWarLeylineRecord
	for rows.Next() {
		rec := &pb.GuildWarLeylineRecord{}
		if err := rows.Scan(&rec.ZoneId, &rec.LeylineId, &rec.OwnerGuildId, &rec.BannerHp, &rec.ShieldUntilMs,
			&rec.CapturedAtMs, &rec.LastDividendAtMs, &rec.DividendWeekKey, &rec.WeeklyDividendCount,
			&rec.LastSiegeAlertMs, &rec.UpdatedMs); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ListGarrisonSlots 读本帮守旗阵槽位的展示列(不含快照载荷),按槽号升序。总览与登记应答用;快照载荷只在开战时读
// (ListGarrisonSnapshots),真实养成快照一份可达几十 KiB,总览一次要看最多四个帮。
func (r *WarRepo) ListGarrisonSlots(ctx context.Context, guildID uint64) ([]*pb.GuildWarGarrisonRecord, error) {
	return readGarrisonSlots(ctx, r.db, guildID)
}

// ListGarrisonSnapshots 读本帮全部槽位的槽号、玩家号与快照载荷(至多 GuildWarRule.garrison_max_slots 行),按槽号升序,
// 给攻旗开局挑守方用。普通读:开局只要某一刻已提交的阵容,不与登记互斥。
func (r *WarRepo) ListGarrisonSnapshots(ctx context.Context, guildID uint64) ([]*pb.GuildWarGarrisonRecord, error) {
	rows, err := r.db.QueryContext(ctx,
		"SELECT `slot_index`,`player_id`,`snapshot_payload` FROM `"+guildWarGarrisonTable+"` WHERE `guild_id` = ? ORDER BY `slot_index` ASC",
		guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.GuildWarGarrisonRecord
	for rows.Next() {
		rec := &pb.GuildWarGarrisonRecord{GuildId: guildID}
		if err := rows.Scan(&rec.SlotIndex, &rec.PlayerId, &rec.SnapshotPayload); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *WarRepo) GetWeeklyProgress(ctx context.Context, guildID uint64, weekKey uint32) (*pb.GuildWarWeeklyProgressRecord, error) {
	rec := &pb.GuildWarWeeklyProgressRecord{GuildId: guildID, WeekKey: weekKey}
	err := r.db.QueryRowContext(ctx,
		"SELECT `guild_merit`,`dividend_pool_count`,`mvp1_player_id`,`mvp1_merit`,`mvp2_player_id`,`mvp2_merit`,`first_win_player1_id`,`first_win_player2_id`,`first_win_at_ms`,`updated_ms` FROM `"+guildWarWeeklyProgressTable+"` WHERE `guild_id` = ? AND `week_key` = ?",
		guildID, weekKey).Scan(&rec.GuildMerit, &rec.DividendPoolCount, &rec.Mvp1PlayerId, &rec.Mvp1Merit,
		&rec.Mvp2PlayerId, &rec.Mvp2Merit, &rec.FirstWinPlayer1Id, &rec.FirstWinPlayer2Id, &rec.FirstWinAtMs, &rec.UpdatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, nil
	}
	return rec, err
}

func (r *WarRepo) GetPlayerWarState(ctx context.Context, playerID uint64, zoneID uint32, weekKey uint32) (*pb.GuildWarPlayerStateRecord, error) {
	rec := &pb.GuildWarPlayerStateRecord{PlayerId: playerID, ZoneId: zoneID, WeeklyWeekKey: weekKey}
	err := r.db.QueryRowContext(ctx,
		"SELECT `zone_id`,`peace_mode`,`peace_ready_at_ms`,`open_challenge`,`protect_until_ms`,`streak_count`,`streak_distinct_count`,`streak_last_opponent_id`,`weekly_week_key`,`weekly_merit`,`milestone_claimed_mask`,`dividend_claimed_count`,`bounty_protect_until_ms`,`last_garrison_refresh_ms`,`last_track_ms`,`updated_ms` FROM `"+guildWarPlayerStateTable+"` WHERE `player_id` = ?",
		playerID).Scan(&rec.ZoneId, &rec.PeaceMode, &rec.PeaceReadyAtMs, &rec.OpenChallenge, &rec.ProtectUntilMs,
		&rec.StreakCount, &rec.StreakDistinctCount, &rec.StreakLastOpponentId, &rec.WeeklyWeekKey, &rec.WeeklyMerit,
		&rec.MilestoneClaimedMask, &rec.DividendClaimedCount, &rec.BountyProtectUntilMs, &rec.LastGarrisonRefreshMs,
		&rec.LastTrackMs, &rec.UpdatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, nil
	}
	if err != nil {
		return nil, err
	}
	if rec.WeeklyWeekKey != weekKey {
		rec.WeeklyWeekKey = weekKey
		rec.WeeklyMerit = 0
		rec.MilestoneClaimedMask = 0
		rec.DividendClaimedCount = 0
	}
	return rec, nil
}

func (r *WarRepo) ListOpenChallengePlayers(ctx context.Context, zoneID uint32, limit int) ([]*pb.GuildWarPlayerStateRecord, error) {
	if limit <= 0 || limit > 64 {
		limit = 30
	}
	rows, err := r.db.QueryContext(ctx,
		"SELECT `player_id`,`zone_id`,`peace_mode`,`peace_ready_at_ms`,`open_challenge`,`protect_until_ms`,`streak_count`,`streak_distinct_count`,`weekly_merit` FROM `"+guildWarPlayerStateTable+"` WHERE `zone_id` = ? AND `open_challenge` = 1 AND `peace_mode` = 0 ORDER BY `updated_ms` DESC LIMIT ?",
		zoneID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.GuildWarPlayerStateRecord
	for rows.Next() {
		rec := &pb.GuildWarPlayerStateRecord{}
		if err := rows.Scan(&rec.PlayerId, &rec.ZoneId, &rec.PeaceMode, &rec.PeaceReadyAtMs, &rec.OpenChallenge,
			&rec.ProtectUntilMs, &rec.StreakCount, &rec.StreakDistinctCount, &rec.WeeklyMerit); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *WarRepo) ListStreakLeaders(ctx context.Context, zoneID uint32, limit int) ([]*pb.GuildWarPlayerStateRecord, error) {
	if limit <= 0 || limit > 20 {
		limit = 8
	}
	rows, err := r.db.QueryContext(ctx,
		"SELECT `player_id`,`zone_id`,`streak_count`,`streak_distinct_count` FROM `"+guildWarPlayerStateTable+"` WHERE `zone_id` = ? AND `streak_count` >= 3 AND `streak_distinct_count` >= 2 ORDER BY `streak_count` DESC, `updated_ms` DESC LIMIT ?",
		zoneID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.GuildWarPlayerStateRecord
	for rows.Next() {
		rec := &pb.GuildWarPlayerStateRecord{}
		if err := rows.Scan(&rec.PlayerId, &rec.ZoneId, &rec.StreakCount, &rec.StreakDistinctCount); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *WarRepo) UpsertPlayerStance(ctx context.Context, playerID uint64, zoneID uint32, weekKey uint32, peaceMode, openChallenge bool, nowMs uint64, cooldownSec uint32) (*pb.GuildWarPlayerStateRecord, error) {
	var out *pb.GuildWarPlayerStateRecord
	err := r.guilds.inTx(ctx, "war_set_stance", func(ctx context.Context, tx *sql.Tx) error {
		cur, err := lockPlayerWarStateTx(ctx, tx, playerID, zoneID, weekKey, nowMs)
		if err != nil {
			return err
		}
		// 从战意(0)切回和平免战(1)需经过脱战 60s 冷却；和平免战开启时自动关闭挂牌迎战。
		if peaceMode && cur.PeaceMode == 0 && nowMs < cur.PeaceReadyAtMs {
			return ErrWarPeaceCooldown
		}
		if peaceMode {
			cur.PeaceMode = 1
			cur.OpenChallenge = 0
		} else {
			if cur.PeaceMode == 1 && cooldownSec > 0 {
				// 主动开启战意后立刻进入冷却窗口，防打完立刻秒切和平躲反击。
				cur.PeaceReadyAtMs = nowMs + uint64(cooldownSec)*1000
			}
			cur.PeaceMode = 0
			if openChallenge {
				cur.OpenChallenge = 1
			} else {
				cur.OpenChallenge = 0
			}
		}
		cur.ZoneId = zoneID
		cur.UpdatedMs = nowMs
		if err := savePlayerWarStateTx(ctx, tx, cur); err != nil {
			return err
		}
		out = cur
		return nil
	})
	return out, err
}

// RegisterGarrison 登记 / 刷新本人的守旗阵槽位。rec 是 logic 按 scene 抓拍的本人快照填好的展示列与载荷,
// guild_id、slot_index、updated_ms 由这里定。返回登记之后的本帮槽位(展示列)与本人下次可刷新的时刻。
//
// 锁序 guild(1)→ guild_member(3,本人)→ guild_war_garrison(14,普通读 + 主键点写)→ guild_war_player_state(16,本人)。
// 守旗阵的写者(登记、下阵、置顶、踢人、退帮、解散、删角收尾)都先持本帮 guild 行锁,持锁之后普通读到的槽位就是全集,
// 选空槽、搬槽不会与别人交错。原写法只锁成员行与已有的槽位行:守旗阵为空时两人同时登记都选中 1 号槽,后提交的那条
// ON DUPLICATE KEY UPDATE 把先登记的人整行覆盖,先登记的人却收到了成功。
// 冷却按本人上一次登记的时刻判,与此刻有没有槽位无关(原写法只在已有槽位时判,先下阵再登记就绕开了冷却)。
// 冷却在锁住个人帮战状态行之后判:槽位已写也没关系,冷却未到整笔回滚。
// player_id 在全表唯一:他离帮、被踢、帮会解散时同一事务删掉他的槽位,别帮残留的行只会来自这条不变量被破坏,
// 那时插入撞唯一键、按内部错误失败,不替他悄悄改写别帮的行。
// 错误语义:ErrGuildGone / ErrNotGuildMember / ErrWarGarrisonFull / ErrWarGarrisonCooldown / ErrWriteConflict。
func (r *WarRepo) RegisterGarrison(ctx context.Context, guildID, playerID uint64, zoneID, weekKey uint32, rec *pb.GuildWarGarrisonRecord, nowMs uint64, maxSlots, cooldownSec uint32) ([]*pb.GuildWarGarrisonRecord, uint64, error) {
	var slots []*pb.GuildWarGarrisonRecord
	var nextRefreshMs uint64
	err := r.guilds.inTx(ctx, "war_garrison_register", func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockGuildRow(ctx, tx, guildID); err != nil {
			return err
		}
		if err := lockGarrisonOperator(ctx, tx, guildID, playerID, playerID, false); err != nil {
			return err
		}
		existing, err := readGarrisonSlots(ctx, tx, guildID)
		if err != nil {
			return err
		}
		if slot := garrisonSlotOf(existing, playerID); slot != 0 {
			// 不用 execExactlyOneRow:DSN 不开 CLIENT_FOUND_ROWS,值没变时 RowsAffected 为 0;行在不在已由持锁的普通读证明。
			if _, err := tx.ExecContext(ctx,
				"UPDATE `"+guildWarGarrisonTable+"` SET `player_name`=?,`level`=?,`appearance_id`=?,`pet_name`=?,`pet_table_id`=?,`snapshot_payload`=?,`updated_ms`=? WHERE `guild_id` = ? AND `slot_index` = ?",
				rec.GetPlayerName(), rec.GetLevel(), rec.GetAppearanceId(), rec.GetPetName(), rec.GetPetTableId(), rec.GetSnapshotPayload(), nowMs, guildID, slot); err != nil {
				return fmt.Errorf("refresh garrison slot %d of player %d in guild %d: %w", slot, playerID, guildID, err)
			}
		} else {
			slot = firstFreeGarrisonSlot(existing, maxSlots)
			if slot == 0 {
				return ErrWarGarrisonFull
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO `"+guildWarGarrisonTable+"` (`guild_id`,`slot_index`,`player_id`,`player_name`,`level`,`appearance_id`,`pet_name`,`pet_table_id`,`snapshot_payload`,`updated_ms`) VALUES (?,?,?,?,?,?,?,?,?,?)",
				guildID, slot, playerID, rec.GetPlayerName(), rec.GetLevel(), rec.GetAppearanceId(), rec.GetPetName(), rec.GetPetTableId(), rec.GetSnapshotPayload(), nowMs); err != nil {
				return fmt.Errorf("insert garrison slot %d of player %d in guild %d: %w", slot, playerID, guildID, err)
			}
		}
		pstate, err := lockPlayerWarStateTx(ctx, tx, playerID, zoneID, weekKey, nowMs)
		if err != nil {
			return err
		}
		cdMs := uint64(cooldownSec) * 1000
		if pstate.LastGarrisonRefreshMs > 0 && nowMs < pstate.LastGarrisonRefreshMs+cdMs {
			return ErrWarGarrisonCooldown
		}
		pstate.LastGarrisonRefreshMs = nowMs
		pstate.UpdatedMs = nowMs
		if err := savePlayerWarStateTx(ctx, tx, pstate); err != nil {
			return err
		}
		nextRefreshMs = nowMs + cdMs
		slots, err = readGarrisonSlots(ctx, tx, guildID)
		return err
	})
	return slots, nextRefreshMs, err
}

// WithdrawGarrison 撤下 targetID 的守旗阵槽位:targetID == actorID 是本人下阵,否则操作者须是帮主 / 长老(锁内复核权威职位)。
// 目标没有槽位按幂等成功处理。返回撤下之后的本帮槽位。下阵不动冷却:冷却只管多久能再抓拍一次。
// 锁序 guild(1)→ guild_member(3)→ guild_war_garrison(14)。
// 错误语义:ErrGuildGone / ErrNotGuildMember / ErrTargetNotMember / ErrRankTooLow / ErrWriteConflict。
func (r *WarRepo) WithdrawGarrison(ctx context.Context, guildID, actorID, targetID uint64) ([]*pb.GuildWarGarrisonRecord, error) {
	var slots []*pb.GuildWarGarrisonRecord
	err := r.guilds.inTx(ctx, "war_garrison_withdraw", func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockGuildRow(ctx, tx, guildID); err != nil {
			return err
		}
		if err := lockGarrisonOperator(ctx, tx, guildID, actorID, targetID, false); err != nil {
			return err
		}
		if err := deleteGarrisonOfPlayerTx(ctx, tx, guildID, targetID); err != nil {
			return err
		}
		var err error
		slots, err = readGarrisonSlots(ctx, tx, guildID)
		return err
	})
	return slots, err
}

// PromoteGarrison 帮主 / 长老把 targetID 的槽位置顶:目标移到本帮当前占用的最小槽号,排在它前面的槽按原顺序各后移一格
// (只在已占用的槽号之间轮换,空槽留在原处)。攻旗开局按槽号取前三名,置顶就是让他一定上场。
// 目标没有槽位、或已经在最前,按幂等成功处理。返回置顶之后的本帮槽位。
// 换槽步骤见 garrisonPromoteMoves,每一步都是完整主键点改。锁序 guild(1)→ guild_member(3)→ guild_war_garrison(14)。
// 错误语义:ErrGuildGone / ErrNotGuildMember / ErrTargetNotMember / ErrRankTooLow / ErrWriteConflict。
func (r *WarRepo) PromoteGarrison(ctx context.Context, guildID, actorID, targetID uint64) ([]*pb.GuildWarGarrisonRecord, error) {
	var slots []*pb.GuildWarGarrisonRecord
	err := r.guilds.inTx(ctx, "war_garrison_promote", func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockGuildRow(ctx, tx, guildID); err != nil {
			return err
		}
		if err := lockGarrisonOperator(ctx, tx, guildID, actorID, targetID, true); err != nil {
			return err
		}
		existing, err := readGarrisonSlots(ctx, tx, guildID)
		if err != nil {
			return err
		}
		at := slices.IndexFunc(existing, func(s *pb.GuildWarGarrisonRecord) bool { return s.GetPlayerId() == targetID })
		if at <= 0 {
			slots = existing
			return nil
		}
		for _, move := range garrisonPromoteMoves(existing, at) {
			if err := execExactlyOneRow(ctx, tx, fmt.Sprintf("move garrison slot %d to %d in guild %d", move.from, move.to, guildID),
				"UPDATE `"+guildWarGarrisonTable+"` SET `slot_index` = ? WHERE `guild_id` = ? AND `slot_index` = ?",
				move.to, guildID, move.from); err != nil {
				return err
			}
		}
		slots, err = readGarrisonSlots(ctx, tx, guildID)
		return err
	})
	return slots, err
}

// garrisonSlotMove 是置顶时的一步换槽:把 from 槽号的行改到 to 槽号。
type garrisonSlotMove struct{ from, to uint32 }

// garrisonPromoteMoves 给出把 slots[at] 置顶的换槽步骤(slots 按槽号升序,0 < at < len(slots))。
// 主键 (guild_id, slot_index) 唯一,不能直接互换:目标先挪到临时槽号 0(槽号从 1 起,0 永远空着),
// 排在它前面的槽从后往前各后移到下一个已占用的槽号,最后把目标放进腾出的最小槽号。
func garrisonPromoteMoves(slots []*pb.GuildWarGarrisonRecord, at int) []garrisonSlotMove {
	moves := []garrisonSlotMove{{from: slots[at].GetSlotIndex(), to: 0}}
	for i := at; i > 0; i-- {
		moves = append(moves, garrisonSlotMove{from: slots[i-1].GetSlotIndex(), to: slots[i].GetSlotIndex()})
	}
	return append(moves, garrisonSlotMove{from: 0, to: slots[0].GetSlotIndex()})
}

// garrisonSlotOf 返回 playerID 占着的槽号;没有槽位返回 0。
func garrisonSlotOf(slots []*pb.GuildWarGarrisonRecord, playerID uint64) uint32 {
	for _, s := range slots {
		if s.GetPlayerId() == playerID {
			return s.GetSlotIndex()
		}
	}
	return 0
}

// firstFreeGarrisonSlot 返回 1..maxSlots 里最小的空槽号;满了返回 0。
func firstFreeGarrisonSlot(slots []*pb.GuildWarGarrisonRecord, maxSlots uint32) uint32 {
	for idx := uint32(1); idx <= maxSlots; idx++ {
		if !slices.ContainsFunc(slots, func(s *pb.GuildWarGarrisonRecord) bool { return s.GetSlotIndex() == idx }) {
			return idx
		}
	}
	return 0
}

// lockGarrisonOperator 锁成员行并复核守旗阵操作的权限(锁序位置 3,前置:已持本帮 guild 行锁)。
// actorID == targetID:本人须仍是本帮成员,officerOnly(置顶)时还须是帮主 / 长老。
// 管理他人:操作者与目标按 player_id 升序点锁(lockMemberPair),操作者须是帮主 / 长老,目标须仍是本帮成员。
// 职位只认锁住的 MySQL 行,不认缓存。
func lockGarrisonOperator(ctx context.Context, tx *sql.Tx, guildID, actorID, targetID uint64, officerOnly bool) error {
	var actorRole uint32
	if actorID == targetID {
		role, found, err := lockMemberRole(ctx, tx, guildID, actorID)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotGuildMember
		}
		if !officerOnly {
			return nil
		}
		actorRole = role
	} else {
		role, _, err := lockMemberPair(ctx, tx, guildID, actorID, targetID)
		if err != nil {
			return err
		}
		actorRole = role
	}
	if constants.Rank(actorRole) < constants.RankOfficer {
		return ErrRankTooLow
	}
	return nil
}

// deleteGarrisonOfPlayerTx 删 playerID 在本帮的守旗阵槽位(下阵、踢人、退帮;锁序位置 14)。没有槽位是空操作。
// 前置:已持本帮 guild 行锁 —— 守旗阵的写者都先锁它,持锁之后普通读出的槽号就是提交点的事实,按完整主键点删即可
// (不写按 player_id 的删除:锁集随执行计划变,guild_manage_repo.go 文件头 (b))。
func deleteGarrisonOfPlayerTx(ctx context.Context, tx *sql.Tx, guildID, playerID uint64) error {
	slots, err := readIDColumn(ctx, tx, "SELECT `slot_index` FROM `"+guildWarGarrisonTable+"` WHERE `guild_id` = ? AND `player_id` = ?", guildID, playerID)
	if err != nil {
		return fmt.Errorf("read garrison slot of player %d in guild %d: %w", playerID, guildID, err)
	}
	for _, slot := range slots {
		if _, err := tx.ExecContext(ctx, "DELETE FROM `"+guildWarGarrisonTable+"` WHERE `guild_id` = ? AND `slot_index` = ?", guildID, slot); err != nil {
			return fmt.Errorf("delete garrison slot %d of player %d in guild %d: %w", slot, playerID, guildID, err)
		}
	}
	return nil
}

// GuildRowExists 普通读帮会行是否还在(读 MySQL,不读缓存:解散提交之后的缓存失效可能落后)。只给帮战结算定旗势计划用,
// 结算事务第 1 步锁住同一行复核(BannerDelta.AttackerGuildGone)。
func (r *WarRepo) GuildRowExists(ctx context.Context, guildID uint64) (bool, error) {
	var one int
	err := r.db.QueryRowContext(ctx, "SELECT 1 FROM `guild` WHERE `guild_id` = ?", guildID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// releaseGuildWarHoldingsTx 是解散事务里帮战的那一段(锁序 13 灵脉 → 14 守旗快照;排在删历练对局之后、删 guild 行之前):
// 释放本帮占着的灵脉(主人与护盾清零),删本帮守旗快照。与删帮会行同一事务提交 —— 原先是解散提交之后再自动提交两条语句、
// 错误被丢弃,中间崩溃或语句失败,灵脉就永远插着一个已不存在的帮的旗;结算在两者之间把灵脉判给正在解散的帮也同样留下这面旗。
//
// 候选集完整性:把灵脉判给某帮的写者只有帮战结算破旗,它在第 1 步先锁攻方帮会行(SettleWarBattle 函数头「灵脉」一条);
// 本事务一直持有本帮 guild 行锁,所以持锁之后普通读(READ COMMITTED,每条语句一份新快照)出的本帮灵脉就是全集。
// 候选按主键 (zone_id, leyline_id) 升序逐行点锁、锁内复核主人仍是本帮再点改:读到之后、点锁之前被别帮破旗夺走的那座不动。
// 守旗快照的写者都先持本帮 guild 行锁(RegisterGarrison 函数头),本事务一直持有它,候选同样稳定;按主键
// (guild_id, slot_index) 升序逐行点删,不写前缀范围删(锁集随执行计划变,理由同 DisbandGuild 函数头)。
func releaseGuildWarHoldingsTx(ctx context.Context, tx *sql.Tx, guildID, nowMs uint64) error {
	type leylineKey struct{ zoneID, leylineID uint32 }
	var owned []leylineKey
	rows, err := tx.QueryContext(ctx,
		"SELECT `zone_id`,`leyline_id` FROM `"+guildWarLeylineTable+"` WHERE `owner_guild_id` = ? ORDER BY `zone_id`,`leyline_id`", guildID)
	if err != nil {
		return fmt.Errorf("read leylines owned by disbanded guild %d: %w", guildID, err)
	}
	for rows.Next() {
		var k leylineKey
		if err = rows.Scan(&k.zoneID, &k.leylineID); err != nil {
			break
		}
		owned = append(owned, k)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("read leylines owned by disbanded guild %d: %w", guildID, err)
	}
	for _, k := range owned {
		var owner uint64
		err := tx.QueryRowContext(ctx,
			"SELECT `owner_guild_id` FROM `"+guildWarLeylineTable+"` WHERE `zone_id` = ? AND `leyline_id` = ? FOR UPDATE",
			k.zoneID, k.leylineID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != guildID) {
			continue
		}
		if err != nil {
			return fmt.Errorf("lock leyline zone=%d id=%d of disbanded guild %d: %w", k.zoneID, k.leylineID, guildID, err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE `"+guildWarLeylineTable+"` SET `owner_guild_id` = 0, `shield_until_ms` = 0, `updated_ms` = ? WHERE `zone_id` = ? AND `leyline_id` = ?",
			nowMs, k.zoneID, k.leylineID); err != nil {
			return fmt.Errorf("release leyline zone=%d id=%d of disbanded guild %d: %w", k.zoneID, k.leylineID, guildID, err)
		}
	}

	slots, err := readIDColumn(ctx, tx, "SELECT `slot_index` FROM `"+guildWarGarrisonTable+"` WHERE `guild_id` = ? ORDER BY `slot_index`", guildID)
	if err != nil {
		return fmt.Errorf("read garrison of disbanded guild %d: %w", guildID, err)
	}
	for _, slot := range slots {
		if _, err := tx.ExecContext(ctx, "DELETE FROM `"+guildWarGarrisonTable+"` WHERE `guild_id` = ? AND `slot_index` = ?", guildID, slot); err != nil {
			return fmt.Errorf("delete garrison slot %d of disbanded guild %d: %w", slot, guildID, err)
		}
	}
	return nil
}

type ClaimMilestoneInput struct {
	GuildID          uint64
	PlayerID         uint64
	ZoneID           uint32
	WeekKey          uint32
	MilestoneID      uint32
	RequiredMerit    uint64
	MinPersonalMerit uint64
	ContributionGain uint64
	OpID             uint64
	BundleBytes      []byte
	LeaseUntilMs     uint64
	LeaseToken       uint64
	NowMs            uint64
}

func (r *WarRepo) ClaimMilestone(ctx context.Context, in ClaimMilestoneInput) (AssetOpRow, bool, error) {
	var createdOp AssetOpRow
	var hasAssetOp bool
	err := r.guilds.inTx(ctx, "war_claim_milestone", func(ctx context.Context, tx *sql.Tx) error {
		// 锁序：M(guild_member) -> Q(seq) -> O(asset_op) -> weekly_progress -> player_state。
		ok, err := lockRowExists(ctx, tx, sqlLockMemberRole, in.GuildID, in.PlayerID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotGuildMember
		}
		// 普通读先检是否已达标与已领（锁内会再复核），避免不合格请求白分配 seq。
		prog, err := loadWeeklyProgressTx(ctx, tx, in.GuildID, in.WeekKey, false)
		if err != nil {
			return err
		}
		if prog.GuildMerit < in.RequiredMerit {
			return ErrWarMilestoneLocked
		}
		bit := uint32(1) << (in.MilestoneID - 1)
		if len(in.BundleBytes) > 0 && in.OpID != 0 {
			stream := assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT
			if err := ensureSeqRowTx(ctx, tx, in.PlayerID, stream, in.NowMs); err != nil {
				return err
			}
			alloc, err := assetop.AllocateSeq(ctx, tx, r.seq, in.PlayerID, stream, assetop.DefaultLimits, in.NowMs)
			if err != nil {
				return err
			}
			opRec := &pb.GuildAssetOpRecord{
				OpId:          in.OpID,
				PlayerId:      in.PlayerID,
				Stream:        uint32(stream),
				Seq:           alloc.Seq,
				GuildId:       in.GuildID,
				Kind:          pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_WAR_REWARD,
				Status:        pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING,
				NextAttemptMs: in.LeaseUntilMs,
				Payload:       in.BundleBytes,
				RefId:         in.MilestoneID,
				RefCount:      1,
				PeriodKey:     in.WeekKey,
				CreatedMs:     in.NowMs,
				UpdatedMs:     in.NowMs,
				LeaseUntilMs:  in.LeaseUntilMs,
				LeaseToken:    in.LeaseToken,
				TxType:        uint32(rollbackpb.TransactionType_TX_GUILD_WAR_REWARD),
				StreamEpoch:   alloc.Epoch,
			}
			if err := insertAssetOp(ctx, tx, opRec); err != nil {
				return err
			}
			createdOp = assetOpRowFrom(opRec)
			hasAssetOp = true
		}
		pstate, err := lockPlayerWarStateTx(ctx, tx, in.PlayerID, in.ZoneID, in.WeekKey, in.NowMs)
		if err != nil {
			return err
		}
		if pstate.WeeklyMerit < in.MinPersonalMerit {
			return ErrWarMilestoneLocked
		}
		if (pstate.MilestoneClaimedMask & bit) != 0 {
			return ErrWarMilestoneClaimed
		}
		pstate.MilestoneClaimedMask |= bit
		pstate.UpdatedMs = in.NowMs
		if err := savePlayerWarStateTx(ctx, tx, pstate); err != nil {
			return err
		}
		if in.ContributionGain > 0 {
			if _, err := tx.ExecContext(ctx,
				"UPDATE `guild_member` SET `contribution_balance` = `contribution_balance` + ?, `contribution_total` = `contribution_total` + ? WHERE `guild_id` = ? AND `player_id` = ?",
				in.ContributionGain, in.ContributionGain, in.GuildID, in.PlayerID); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		r.guilds.invalidateAfterCommit(ctx, "war_claim_milestone", in.GuildID)
	}
	return createdOp, hasAssetOp, err
}

type ClaimDividendInput struct {
	GuildID          uint64
	PlayerID         uint64
	ZoneID           uint32
	WeekKey          uint32
	MinPersonalMerit uint64
	GuildWeeklyCap   uint32
	PlayerWeeklyCap  uint32
	IntervalSec      uint32
	SilverPerShare   uint64
	ContribPerShare  uint64
	OpID             uint64
	BuildBundle      func(silver uint64) ([]byte, error)
	LeaseUntilMs     uint64
	LeaseToken       uint64
	NowMs            uint64
}

type ClaimDividendResult struct {
	SharesClaimed uint32
	SilverGain    uint64
	ContribGain   uint64
	Op            AssetOpRow
	HasOp         bool
}

func (r *WarRepo) ClaimDividend(ctx context.Context, in ClaimDividendInput) (ClaimDividendResult, error) {
	var res ClaimDividendResult
	err := r.guilds.inTx(ctx, "war_claim_dividend", func(ctx context.Context, tx *sql.Tx) error {
		ok, err := lockRowExists(ctx, tx, sqlLockMemberRole, in.GuildID, in.PlayerID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotGuildMember
		}
		// 先在锁序前预读估算可领份数，按需推进灵脉每小时分红（严格锁序：M -> Q -> O -> leyline -> weekly_progress -> player_state）。
		// 注意：先锁 Q/O 后再锁 leyline -> weekly_progress -> player_state 保证锁序单调；如最终算出 0 份直接回滚不留脏 op。
		var availShares uint32
		if prog, err := loadWeeklyProgressTx(ctx, tx, in.GuildID, in.WeekKey, false); err == nil {
			availShares = prog.DividendPoolCount
		}
		// 估算尚未结算进 weekly_progress 的整小时份数。
		pendingHours := estimatePendingDividendSharesTx(ctx, tx, in.ZoneID, in.GuildID, in.WeekKey, in.IntervalSec, in.GuildWeeklyCap, in.NowMs)
		estPool := availShares + pendingHours
		if estPool > in.GuildWeeklyCap {
			estPool = in.GuildWeeklyCap
		}
		pstatePreview, err := loadPlayerWarStatePlainTx(ctx, tx, in.PlayerID, in.ZoneID, in.WeekKey)
		if err != nil {
			return err
		}
		if pstatePreview.WeeklyMerit < in.MinPersonalMerit {
			return ErrWarMilestoneLocked
		}
		if pstatePreview.DividendClaimedCount >= in.PlayerWeeklyCap || pstatePreview.DividendClaimedCount >= estPool {
			return ErrWarDividendEmpty
		}
		claimable := estPool - pstatePreview.DividendClaimedCount
		if pstatePreview.DividendClaimedCount+claimable > in.PlayerWeeklyCap {
			claimable = in.PlayerWeeklyCap - pstatePreview.DividendClaimedCount
		}

		// 先按最终确定的份数预留资产指令（锁序 Q -> O），若锁住 leyline/progress 后实算与估算不同则回滚重试。
		silverTotal := uint64(claimable) * in.SilverPerShare
		if silverTotal > 0 && in.OpID != 0 && in.BuildBundle != nil {
			bundleBytes, err := in.BuildBundle(silverTotal)
			if err != nil {
				return err
			}
			stream := assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT
			if err := ensureSeqRowTx(ctx, tx, in.PlayerID, stream, in.NowMs); err != nil {
				return err
			}
			alloc, err := assetop.AllocateSeq(ctx, tx, r.seq, in.PlayerID, stream, assetop.DefaultLimits, in.NowMs)
			if err != nil {
				return err
			}
			opRec := &pb.GuildAssetOpRecord{
				OpId:          in.OpID,
				PlayerId:      in.PlayerID,
				Stream:        uint32(stream),
				Seq:           alloc.Seq,
				GuildId:       in.GuildID,
				Kind:          pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_WAR_REWARD,
				Status:        pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING,
				NextAttemptMs: in.LeaseUntilMs,
				Payload:       bundleBytes,
				RefId:         in.WeekKey,
				RefCount:      claimable,
				PeriodKey:     in.WeekKey,
				CreatedMs:     in.NowMs,
				UpdatedMs:     in.NowMs,
				LeaseUntilMs:  in.LeaseUntilMs,
				LeaseToken:    in.LeaseToken,
				TxType:        uint32(rollbackpb.TransactionType_TX_GUILD_WAR_REWARD),
				StreamEpoch:   alloc.Epoch,
			}
			if err := insertAssetOp(ctx, tx, opRec); err != nil {
				return err
			}
			res.Op = assetOpRowFrom(opRec)
			res.HasOp = true
		}

		added, err := accrueGuildDividendTx(ctx, tx, in.ZoneID, in.GuildID, in.WeekKey, in.IntervalSec, in.GuildWeeklyCap, in.NowMs)
		if err != nil {
			return err
		}
		prog, err := loadWeeklyProgressTx(ctx, tx, in.GuildID, in.WeekKey, true)
		if err != nil {
			return err
		}
		if added > 0 {
			prog.DividendPoolCount += added
			if prog.DividendPoolCount > in.GuildWeeklyCap {
				prog.DividendPoolCount = in.GuildWeeklyCap
			}
			prog.UpdatedMs = in.NowMs
			if err := saveWeeklyProgressTx(ctx, tx, prog); err != nil {
				return err
			}
		}
		pstate, err := lockPlayerWarStateTx(ctx, tx, in.PlayerID, in.ZoneID, in.WeekKey, in.NowMs)
		if err != nil {
			return err
		}
		if pstate.WeeklyMerit < in.MinPersonalMerit {
			return ErrWarMilestoneLocked
		}
		realClaimable := uint32(0)
		if prog.DividendPoolCount > pstate.DividendClaimedCount && pstate.DividendClaimedCount < in.PlayerWeeklyCap {
			realClaimable = prog.DividendPoolCount - pstate.DividendClaimedCount
			if pstate.DividendClaimedCount+realClaimable > in.PlayerWeeklyCap {
				realClaimable = in.PlayerWeeklyCap - pstate.DividendClaimedCount
			}
		}
		if realClaimable == 0 {
			return ErrWarDividendEmpty
		}
		if realClaimable != claimable {
			return ErrWriteConflict
		}
		pstate.DividendClaimedCount += realClaimable
		pstate.UpdatedMs = in.NowMs
		if err := savePlayerWarStateTx(ctx, tx, pstate); err != nil {
			return err
		}
		contribTotal := uint64(realClaimable) * in.ContribPerShare
		if contribTotal > 0 {
			if _, err := tx.ExecContext(ctx,
				"UPDATE `guild_member` SET `contribution_balance` = `contribution_balance` + ?, `contribution_total` = `contribution_total` + ? WHERE `guild_id` = ? AND `player_id` = ?",
				contribTotal, contribTotal, in.GuildID, in.PlayerID); err != nil {
				return err
			}
		}
		res.SharesClaimed = realClaimable
		res.SilverGain = silverTotal
		res.ContribGain = contribTotal
		return nil
	})
	if err == nil {
		r.guilds.invalidateAfterCommit(ctx, "war_claim_dividend", in.GuildID)
	}
	return res, err
}

type PostBountyInput struct {
	BountyID         uint64
	ZoneID           uint32
	WeekKey          uint32
	DayKey           uint32
	IssuerPlayerID   uint64
	IssuerGuildID    uint64
	TargetPlayerID   uint64
	TargetGuildID    uint64
	Tier             pb.GuildWarBountyTier
	CostSilver       uint64
	CostGuildFunds   uint64
	PoolSilver       uint64
	PublicBoard      bool
	PublicDailyLimit uint32
	TTLSec           uint32
	OpID             uint64
	DebitBundle      []byte
	LeaseUntilMs     uint64
	LeaseToken       uint64
	NowMs            uint64
}

func (r *WarRepo) PostBounty(ctx context.Context, in PostBountyInput) (*pb.GuildWarBountyRecord, AssetOpRow, bool, error) {
	var created *pb.GuildWarBountyRecord
	var opRow AssetOpRow
	var hasOp bool
	err := r.guilds.inTx(ctx, "war_post_bounty", func(ctx context.Context, tx *sql.Tx) error {
		// 锁序：G(如公费档扣帮会资金) -> M(issuer) -> Q -> O -> C(公费日限) -> player_state(target保护期) -> bounty -> rivalry。
		if in.CostGuildFunds > 0 {
			var funds uint64
			err := tx.QueryRowContext(ctx, "SELECT `funds` FROM `guild` WHERE `guild_id` = ? FOR UPDATE", in.IssuerGuildID).Scan(&funds)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrGuildGone
			}
			if err != nil {
				return err
			}
			if funds < in.CostGuildFunds {
				return ErrFundsInsufficient
			}
			if _, err := tx.ExecContext(ctx, "UPDATE `guild` SET `funds` = `funds` - ? WHERE `guild_id` = ?", in.CostGuildFunds, in.IssuerGuildID); err != nil {
				return err
			}
		}
		var role uint32
		err := tx.QueryRowContext(ctx, sqlLockMemberRole, in.IssuerGuildID, in.IssuerPlayerID).Scan(&role)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotGuildMember
		}
		if err != nil {
			return err
		}
		if in.Tier == pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC && role == 0 {
			return ErrRankTooLow
		}
		// 银两档：走 GUILD_DEBIT TX_GUILD_BOUNTY_ESCROW 扣款，终结后激活追杀令(1->2)；公费档直接 ACTIVE(2)。
		bountyStatus := uint32(2)
		escrowOpID := uint64(0)
		if in.CostSilver > 0 && in.OpID != 0 && len(in.DebitBundle) > 0 {
			stream := assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_DEBIT
			if err := ensureSeqRowTx(ctx, tx, in.IssuerPlayerID, stream, in.NowMs); err != nil {
				return err
			}
			alloc, err := assetop.AllocateSeq(ctx, tx, r.seq, in.IssuerPlayerID, stream, assetop.DefaultLimits, in.NowMs)
			if err != nil {
				return err
			}
			opRec := &pb.GuildAssetOpRecord{
				OpId:          in.OpID,
				PlayerId:      in.IssuerPlayerID,
				Stream:        uint32(stream),
				Seq:           alloc.Seq,
				GuildId:       in.IssuerGuildID,
				Kind:          pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_BOUNTY_ESCROW,
				Status:        pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING,
				NextAttemptMs: in.LeaseUntilMs,
				DeadlineMs:    in.NowMs + 60_000,
				Payload:       in.DebitBundle,
				RefId:         uint32(in.Tier),
				RefCount:      1,
				PeriodKey:     in.DayKey,
				CreatedMs:     in.NowMs,
				UpdatedMs:     in.NowMs,
				LeaseUntilMs:  in.LeaseUntilMs,
				LeaseToken:    in.LeaseToken,
				TxType:        uint32(rollbackpb.TransactionType_TX_GUILD_BOUNTY_ESCROW),
				StreamEpoch:   alloc.Epoch,
			}
			if err := insertAssetOp(ctx, tx, opRec); err != nil {
				return err
			}
			opRow = assetOpRowFrom(opRec)
			hasOp = true
			bountyStatus = 1 // ESCROW_PENDING
			escrowOpID = in.OpID
		} else if in.PublicDailyLimit > 0 {
			limited, err := upsertCounterWithLimit(ctx, tx, in.IssuerGuildID,
				pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_PUBLIC_BOUNTY, 1, in.DayKey, 1, in.PublicDailyLimit, in.NowMs)
			if err != nil {
				return err
			}
			if limited {
				return ErrWarBountyLimit
			}
		}

		// 检查目标是否处于 30 分钟免再挂保护期或已有未结追杀令。
		targetState, err := lockPlayerWarStateTx(ctx, tx, in.TargetPlayerID, in.ZoneID, in.WeekKey, in.NowMs)
		if err != nil {
			return err
		}
		if in.NowMs < targetState.BountyProtectUntilMs {
			return ErrWarBountyActive
		}
		var activeCnt int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM `"+guildWarBountyTable+"` WHERE `target_player_id` = ? AND `status` IN (1, 2) AND `expires_at_ms` > ?",
			in.TargetPlayerID, in.NowMs).Scan(&activeCnt); err != nil {
			return err
		}
		if activeCnt > 0 {
			return ErrWarBountyActive
		}

		pubFlag := uint32(0)
		if in.PublicBoard {
			pubFlag = 1
		}
		expiresAt := in.NowMs + uint64(in.TTLSec)*1000
		rec := &pb.GuildWarBountyRecord{
			BountyId:       in.BountyID,
			ZoneId:         in.ZoneID,
			IssuerPlayerId: in.IssuerPlayerID,
			IssuerGuildId:  in.IssuerGuildID,
			TargetPlayerId: in.TargetPlayerID,
			TargetGuildId:  in.TargetGuildID,
			Tier:           uint32(in.Tier),
			EscrowSilver:   in.PoolSilver,
			PublicBoard:    pubFlag,
			Status:         bountyStatus,
			EscrowOpId:     escrowOpID,
			CreatedAtMs:    in.NowMs,
			ExpiresAtMs:    expiresAt,
			// 公费档实扣的帮会资金记在单上:到期与撕单按它退,不按退款那一刻的配表(配表热更不会让退款多退或少退)。
			EscrowGuildFunds: in.CostGuildFunds,
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO `"+guildWarBountyTable+"` (`bounty_id`,`zone_id`,`issuer_player_id`,`issuer_guild_id`,`target_player_id`,`target_guild_id`,`tier`,`escrow_silver`,`public_board`,`status`,`escrow_op_id`,`counter_kills`,`last_counter_attacker_id`,`hunter_player_id`,`created_at_ms`,`expires_at_ms`,`resolved_at_ms`,`escrow_guild_funds`,`work_shard`) VALUES (?,?,?,?,?,?,?,?,?,?,?,0,0,0,?,?,0,?,?)",
			rec.BountyId, rec.ZoneId, rec.IssuerPlayerId, rec.IssuerGuildId, rec.TargetPlayerId, rec.TargetGuildId,
			rec.Tier, rec.EscrowSilver, rec.PublicBoard, rec.Status, rec.EscrowOpId, rec.CreatedAtMs, rec.ExpiresAtMs,
			rec.EscrowGuildFunds, workshard.ShardOf(rec.BountyId)); err != nil {
			return err
		}
		// 互挂追杀令直接标记本周宿敌（guild_war_rivalry 锁序 19 > bounty 17）。
		if in.IssuerGuildID != 0 && in.TargetGuildID != 0 && in.IssuerGuildID != in.TargetGuildID {
			if err := markRivalryTx(ctx, tx, in.IssuerGuildID, in.TargetGuildID, in.WeekKey, 0, true, in.NowMs); err != nil {
				return err
			}
		}
		created = rec
		return nil
	})
	if err == nil && in.CostGuildFunds > 0 {
		r.guilds.invalidateAfterCommit(ctx, "war_post_bounty", in.IssuerGuildID)
	}
	return created, opRow, hasOp, err
}

// guildWarBountyColumns 是 guild_war_bounty 全部列的读取顺序,与 scanBountyRow 一一对应(全部读路径共用,加列只改这两处)。
const guildWarBountyColumns = "`bounty_id`,`zone_id`,`issuer_player_id`,`issuer_guild_id`,`target_player_id`,`target_guild_id`,`tier`,`escrow_silver`,`public_board`,`status`,`escrow_op_id`,`counter_kills`,`last_counter_attacker_id`,`hunter_player_id`,`created_at_ms`,`expires_at_ms`,`resolved_at_ms`,`escrow_guild_funds`,`work_shard`"

// scanBountyRow 按 guildWarBountyColumns 的列序扫一行;没有行返回 (nil, nil)。
func scanBountyRow(scan func(dest ...any) error) (*pb.GuildWarBountyRecord, error) {
	rec := &pb.GuildWarBountyRecord{}
	err := scan(&rec.BountyId, &rec.ZoneId, &rec.IssuerPlayerId, &rec.IssuerGuildId, &rec.TargetPlayerId,
		&rec.TargetGuildId, &rec.Tier, &rec.EscrowSilver, &rec.PublicBoard, &rec.Status, &rec.EscrowOpId,
		&rec.CounterKills, &rec.LastCounterAttackerId, &rec.HunterPlayerId, &rec.CreatedAtMs, &rec.ExpiresAtMs, &rec.ResolvedAtMs,
		&rec.EscrowGuildFunds, &rec.WorkShard)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (r *WarRepo) ListActiveBounties(ctx context.Context, zoneID uint32, myGuildID uint64, nowMs uint64) ([]*pb.GuildWarBountyRecord, error) {
	rows, err := r.db.QueryContext(ctx,
		"SELECT "+guildWarBountyColumns+" FROM `"+guildWarBountyTable+"` WHERE `zone_id` = ? AND `status` IN (1, 2) AND `expires_at_ms` > ? AND (`public_board` = 1 OR `issuer_guild_id` = ?) ORDER BY `created_at_ms` DESC LIMIT 50",
		zoneID, nowMs, myGuildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBounties(rows)
}

func (r *WarRepo) GetBounty(ctx context.Context, bountyID uint64) (*pb.GuildWarBountyRecord, error) {
	return scanBountyRow(r.db.QueryRowContext(ctx,
		"SELECT "+guildWarBountyColumns+" FROM `"+guildWarBountyTable+"` WHERE `bounty_id` = ?", bountyID).Scan)
}

func (r *WarRepo) ActiveBountyByTarget(ctx context.Context, targetPlayerID uint64, nowMs uint64) (*pb.GuildWarBountyRecord, error) {
	return scanBountyRow(r.db.QueryRowContext(ctx,
		"SELECT "+guildWarBountyColumns+" FROM `"+guildWarBountyTable+"` WHERE `target_player_id` = ? AND `status` = 2 AND `expires_at_ms` > ? LIMIT 1",
		targetPlayerID, nowMs).Scan)
}

// BountyExpiryCursor 是到期收尾翻页的位置:按 (expires_at_ms, bounty_id) 升序,取上一页最后一行的这两列;零值 = 从头开始。
type BountyExpiryCursor struct {
	ExpiresAtMs uint64
	BountyID    uint64
}

// ListDueBounties 普通读一页「ACTIVE 且 expires_at_ms <= dueBeforeMs」的追杀令,按 (expires_at_ms, bounty_id) 升序、
// 从 after 之后开始,至多 limit 行(走索引 (work_shard, status, expires_at_ms),片号全列,跨片的先后由 ORDER BY 排)。只给到期收尾当候选:结论由 ExpireBounty 在行锁内复核。
// 后台按游标翻页而不是每轮只取最老的一页:退款一时进不了队(发布者未决指令已满)的行会留在原处,不能挡住排在后面的。
func (r *WarRepo) ListDueBounties(ctx context.Context, dueBeforeMs uint64, after BountyExpiryCursor, limit int) ([]*pb.GuildWarBountyRecord, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx,
		"SELECT "+guildWarBountyColumns+" FROM `"+guildWarBountyTable+"` WHERE "+everyWorkShard.SQL()+" AND `status` = ? AND `expires_at_ms` <= ? AND `expires_at_ms` >= ? AND (`expires_at_ms` > ? OR `bounty_id` > ?) ORDER BY `expires_at_ms` ASC, `bounty_id` ASC LIMIT ?",
		slices.Concat(everyWorkShard.Args(), []any{uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE), dueBeforeMs, after.ExpiresAtMs, after.ExpiresAtMs, after.BountyID, limit})...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBounties(rows)
}

// 终态追杀令的保留期清理(r2-gw#7)。终态 = 3 COMPLETED / 4 TORN_BY_TARGET / 5 EXPIRED / 6 ESCROW_FAILED,它们不会再变:
// 扣款终结只改 status = 1 的行,结算第 7 步与到期收尾在行锁内只认 ACTIVE。1 ESCROW_PENDING 与 2 ACTIVE 永远不删。
// 候选走索引 (work_shard, status, expires_at_ms) 普通读,片号全列;删按清理短事务的写法(asset_store.go execCleanupDelete 同一纪律):
// 一行一个事务,主键点锁 → 锁内复核仍是终态且过了保留期 → 完整主键点删(TiDB 走点写快路径,不与同一行的悲观写者各持一半)。
// 实参:片号……、四个终态、截止时刻、limit。
var sqlSelectPurgeableBounties = "SELECT `bounty_id` FROM `" + guildWarBountyTable + "` WHERE " + everyWorkShard.SQL() + " AND `status` IN (?,?,?,?) AND `expires_at_ms` < ? LIMIT ?"

// terminalBountyStatuses 是可被保留期清理删除的四个终态,顺序与 sqlSelectPurgeableBounties 的 IN (?,?,?,?) 一一对应。
var terminalBountyStatuses = []uint32{
	uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED),
	uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_TORN_BY_TARGET),
	uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_EXPIRED),
	uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_FAILED),
}

// PurgeTerminalBounties 删至多 limit 张「终态且 expires_at_ms < expiredBeforeMs」的追杀令,返回删掉的行数(r2-gw#7)。
// 按到期时刻判龄:终态时刻不晚于到期后约 16 分钟(到期收尾的宽限 + 一轮),保留期远长于这点差。
// 删掉的行谁都不再需要:扣款终结只找 status = 1 的行;结算按 bounty_id 读到终态行与读不到行是同一结论(都不动追杀令,ResolveBounty);
// 战报的追杀结果存在对局行自己的列里;bounty_id 是发号器永久 ID,不会被新单复用。单行失败就停在这一行,剩下的下一轮再删。
func (r *WarRepo) PurgeTerminalBounties(ctx context.Context, expiredBeforeMs uint64, limit int) (int, error) {
	if limit <= 0 || expiredBeforeMs == 0 {
		return 0, nil
	}
	args := slices.Clone(everyWorkShard.Args())
	for _, status := range terminalBountyStatuses {
		args = append(args, status)
	}
	rows, err := r.db.QueryContext(ctx, sqlSelectPurgeableBounties, append(args, expiredBeforeMs, limit)...)
	if err != nil {
		return 0, fmt.Errorf("list purgeable bounties: %w", err)
	}
	var ids []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan purgeable bounty: %w", err)
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, fmt.Errorf("iterate purgeable bounties: %w", err)
	}
	deleted := 0
	for _, id := range ids {
		var removed bool
		err := r.guilds.inTx(ctx, "war_purge_bounty", func(ctx context.Context, tx *sql.Tx) error {
			removed = false
			b, err := loadBountyTx(ctx, tx, id, true)
			if err != nil {
				return err
			}
			if b == nil || !slices.Contains(terminalBountyStatuses, b.GetStatus()) || b.GetExpiresAtMs() >= expiredBeforeMs {
				return nil // 已被别的副本删掉;不再符合条件的(不该出现)不删
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM `"+guildWarBountyTable+"` WHERE `bounty_id` = ?", id); err != nil {
				return err
			}
			removed = true
			return nil
		})
		if err != nil {
			return deleted, fmt.Errorf("purge terminal bounty %d: %w", id, err)
		}
		if removed {
			deleted++
		}
	}
	return deleted, nil
}

func (r *WarRepo) MarkTrackCooldown(ctx context.Context, playerID uint64, zoneID, weekKey uint32, nowMs uint64, cooldownSec uint32) (uint64, error) {
	var nextAt uint64
	err := r.guilds.inTx(ctx, "war_track_bounty", func(ctx context.Context, tx *sql.Tx) error {
		st, err := lockPlayerWarStateTx(ctx, tx, playerID, zoneID, weekKey, nowMs)
		if err != nil {
			return err
		}
		cdMs := uint64(cooldownSec) * 1000
		if st.LastTrackMs > 0 && nowMs < st.LastTrackMs+cdMs {
			return ErrWarTrackCooldown
		}
		st.LastTrackMs = nowMs
		st.UpdatedMs = nowMs
		if err := savePlayerWarStateTx(ctx, tx, st); err != nil {
			return err
		}
		nextAt = nowMs + cdMs
		return nil
	})
	return nextAt, err
}

// ListRivals 列出本帮这一周的宿敌帮会。帮会号可能在一行的 low 也可能在 high,各有一条 (帮会, week_key) 索引,所以两边各查一次、
// 只读这一周交过手的那几行;写成一条 OR 就两条索引都用不上。
func (r *WarRepo) ListRivals(ctx context.Context, guildID uint64, weekKey uint32) ([]uint64, error) {
	rows, err := r.db.QueryContext(ctx,
		"(SELECT `guild_id_high`,`clash_count`,`bounty_marked` FROM `"+guildWarRivalryTable+"` WHERE `guild_id_low` = ? AND `week_key` = ?)"+
			" UNION ALL (SELECT `guild_id_low`,`clash_count`,`bounty_marked` FROM `"+guildWarRivalryTable+"` WHERE `guild_id_high` = ? AND `week_key` = ?)",
		guildID, weekKey, guildID, weekKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rivals []uint64
	for rows.Next() {
		var opponent uint64
		var clash, bmark uint32
		if err := rows.Scan(&opponent, &clash, &bmark); err != nil {
			return nil, err
		}
		if war.IsRivalryActive(clash, bmark != 0) {
			rivals = append(rivals, opponent)
		}
	}
	return rivals, rows.Err()
}

const guildWarBattleColumns = "`battle_id`,`zone_id`,`war_battle_kind`,`leyline_id`,`bounty_id`,`attacker_guild_id`,`defender_guild_id`,`outcome`,`total_rounds`,`banner_hp_before`,`banner_hp_after`,`banner_shielded`,`bounty_outcome_tag`,`jackpot_contribution`,`jackpot_silver`,`jackpot_merit`,`diminish_percent`,`attacker_contribution`,`attacker_silver`,`attacker_funds`,`attacker_merit`,`defender_contribution`,`defender_silver`,`defender_funds`,`defender_merit`,`summary_payload`,`finished_at_ms`"

func scanWarBattle(scan func(dest ...any) error) (*pb.GuildWarBattleRecord, error) {
	rec := &pb.GuildWarBattleRecord{}
	err := scan(&rec.BattleId, &rec.ZoneId, &rec.WarBattleKind, &rec.LeylineId, &rec.BountyId,
		&rec.AttackerGuildId, &rec.DefenderGuildId, &rec.Outcome, &rec.TotalRounds, &rec.BannerHpBefore,
		&rec.BannerHpAfter, &rec.BannerShielded, &rec.BountyOutcomeTag, &rec.JackpotContribution,
		&rec.JackpotSilver, &rec.JackpotMerit, &rec.DiminishPercent, &rec.AttackerContribution, &rec.AttackerSilver,
		&rec.AttackerFunds, &rec.AttackerMerit, &rec.DefenderContribution, &rec.DefenderSilver,
		&rec.DefenderFunds, &rec.DefenderMerit, &rec.SummaryPayload, &rec.FinishedAtMs)
	return rec, err
}

// ListRecentBattles 列出本帮最近 limit 场对局,攻守两边都算,新的在前。攻方、守方各有一条 (帮会, finished_at_ms) 索引,
// 所以两边各取最近 limit 场再合起来取:写成一条 OR,就要把本帮有史以来的对局连同战报全读出来再排。
func (r *WarRepo) ListRecentBattles(ctx context.Context, guildID uint64, limit int) ([]*pb.GuildWarBattleRecord, error) {
	if limit <= 0 || limit > 30 {
		limit = 30
	}
	rows, err := r.db.QueryContext(ctx,
		"(SELECT "+guildWarBattleColumns+" FROM `"+guildWarBattleTable+"` WHERE `attacker_guild_id` = ? ORDER BY `finished_at_ms` DESC LIMIT ?)"+
			" UNION ALL (SELECT "+guildWarBattleColumns+" FROM `"+guildWarBattleTable+"` WHERE `defender_guild_id` = ? ORDER BY `finished_at_ms` DESC LIMIT ?)"+
			" ORDER BY `finished_at_ms` DESC LIMIT ?",
		guildID, limit, guildID, limit, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.GuildWarBattleRecord
	for rows.Next() {
		rec, err := scanWarBattle(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// recentPairScanLimit:同对手递减一次每个方向最多看多少场。按 (attacker_guild_id, defender_guild_id, finished_at_ms) 索引
// (idx_guild_war_battle_2)只读两帮 30 分钟内的交手,递减到第 4 场就归零,200 场足够;超出说明两帮 30 分钟内互打了 200 场以上,
// 要挤掉同一对人更早的交手,得先打 200 场别的对局,而那些对局本身也在递减,换不来收益。
const recentPairScanLimit = 200

// ListRecentBattlesBetweenGuilds 列出两帮自 sinceMs 起互为攻守的对局(两个方向都算),只带摘要与结束时刻。
// 同对手递减按本局双方首人在其中交过手的场数算,摘要由调用方解析。不能只看一帮最近 N 场:帮里打得多时,
// 同一对人更早的交手会被挤出这 N 场,递减就失效了。
func (r *WarRepo) ListRecentBattlesBetweenGuilds(ctx context.Context, guildA, guildB uint64, sinceMs uint64) ([]*pb.GuildWarBattleRecord, error) {
	const oneDirection = "SELECT `summary_payload`,`finished_at_ms` FROM `" + guildWarBattleTable + "` WHERE `attacker_guild_id` = ? AND `finished_at_ms` >= ? AND `defender_guild_id` = ? ORDER BY `finished_at_ms` DESC LIMIT ?"
	rows, err := r.db.QueryContext(ctx, "("+oneDirection+") UNION ALL ("+oneDirection+")",
		guildA, sinceMs, guildB, recentPairScanLimit, guildB, sinceMs, guildA, recentPairScanLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.GuildWarBattleRecord
	for rows.Next() {
		rec := &pb.GuildWarBattleRecord{}
		if err := rows.Scan(&rec.SummaryPayload, &rec.FinishedAtMs); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// recentSiegeScanLimit:守旗阵递减一次最多看多少场。按 (attacker_guild_id, defender_guild_id, finished_at_ms) 索引只读本帮 30 分钟内
// 打这一帮的局(再按种类与灵脉过滤),递减到第 9 场就归零,200 场足够覆盖;超出说明一帮 30 分钟内对同一座守旗阵打了 200 场以上,
// 多出的那些本来也拿 0。
const recentSiegeScanLimit = 200

// ListRecentSiegesOnGarrison 列出 attackerGuildID 自 sinceMs 起打 defenderGuildID 那座 leylineID 守旗阵(无主灵脉 defenderGuildID 为 0)
// 的对局,新的在前,只带摘要与结束时刻。守旗阵递减按本局攻方首人在其中出现的场数算,摘要由调用方解析。
func (r *WarRepo) ListRecentSiegesOnGarrison(ctx context.Context, attackerGuildID, defenderGuildID uint64, leylineID uint32, sinceMs uint64) ([]*pb.GuildWarBattleRecord, error) {
	rows, err := r.db.QueryContext(ctx,
		"SELECT `summary_payload`,`finished_at_ms` FROM `"+guildWarBattleTable+"` WHERE `attacker_guild_id` = ? AND `finished_at_ms` >= ? AND `war_battle_kind` = ? AND `defender_guild_id` = ? AND `leyline_id` = ? ORDER BY `finished_at_ms` DESC LIMIT ?",
		attackerGuildID, sinceMs, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_GARRISON_SIEGE), defenderGuildID, leylineID, recentSiegeScanLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.GuildWarBattleRecord
	for rows.Next() {
		rec := &pb.GuildWarBattleRecord{}
		if err := rows.Scan(&rec.SummaryPayload, &rec.FinishedAtMs); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *WarRepo) GetWarBattle(ctx context.Context, battleID uint64) (*pb.GuildWarBattleRecord, error) {
	rec, err := scanWarBattle(r.db.QueryRowContext(ctx,
		"SELECT "+guildWarBattleColumns+" FROM `"+guildWarBattleTable+"` WHERE `battle_id` = ?", battleID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rec, err
}

// PlayerSettlementCredit 单名参战者在帮战结算事务中的资产、帮贡与战功入账计划。
type PlayerSettlementCredit struct {
	PlayerID         uint64
	GuildID          uint64
	TeamIndex        uint32
	Won              bool
	Draw             bool
	ContributionGain uint64
	SilverGain       uint64
	MeritGain        uint64
	OpID             uint64
	CreditBundle     []byte
	TxType           rollbackpb.TransactionType
	OpKind           pb.GuildAssetOpKind
	OpponentID       uint64
	RepeatOpponent   bool
	// ExcludedFromStreak:本局不计连胜(打守旗阵 / 灵脉守卫这类 AI 局)—— 赢了不叠、输了不断。连胜悬赏只认真人对战,
	// 否则先踢 AI 把连胜刷高、再让熟人终结,就能套走最高档悬赏。
	ExcludedFromStreak bool
}

type SettleWarBattleInput struct {
	Record           *pb.GuildWarBattleRecord
	WeekKey          uint32
	DayKey           uint32
	NowMs            uint64
	ProtectSec       uint32
	PeaceCooldownSec uint32
	BountyProtectSec uint32
	DailyPayoutLimit uint32
	// 两方帮这一局入账的帮会资金与帮会周战功(调用方按每人实得算好:基础奖励过了防挂机门槛的人、连胜终结与破旗首功)。
	// 追杀令的奖励由第 0 步定下的去向在本事务里另加(BountyResolution.Bonus),不在这几项里。
	AttackerGuildFunds uint64
	DefenderGuildFunds uint64
	AttackerMeritAdd   uint64
	DefenderMeritAdd   uint64
	// BannerDelta 是事务外按快照算好的灵脉变化,自带算它时的快照;第 4 步在行锁内逐项比对,不符回 ErrWarSettleStale(r2-gw#3)。
	BannerDelta *war.BannerDelta
	// StateBases 是事务外算本局奖励时读到的两方首人个人态;第 6 步锁住各人的个人态逐项比对,不符回 ErrWarSettleStale(见 PlayerStateBasis)。
	StateBases []PlayerStateBasis
	// FeudID 非 0:本局按两帮正在进行的宿敌约战结算(收益 +25%、前 3 场免递减)。第 9b 步锁住约战行复核仍在进行,
	// 并在同一事务里计入比分与两方战功;已结束回 ErrWarSettleStale(重算时按非约战局结算)。
	FeudID        uint64
	PlayerCredits []PlayerSettlementCredit
	// 追杀令(第 7 步,r2-gw#1 / #2)。BountyID 为 0 = 本局没有挂钩追杀令。BountyFacts 只取结算消息与开战时服务端冻结的上下文。
	// 两枚指令号在事务前发好(领赏 / 撕单退发布者),本局用不上就丢弃,号不要求连续。
	// BuildSilverBundle 只装银两这一条货币:退发布者的那一笔,scene 按「恰好一条货币、不带物品」校验
	// (asset_op_system.cpp 的应用闸门),夹带别的整包判坏包、本金退不回去。
	BountyID          uint64
	BountyFacts       war.BountyFacts
	BountyRewardOpID  uint64
	BountyRefundOpID  uint64
	BuildSilverBundle func(silver uint64) ([]byte, error)
	LeaseUntilMs      uint64
	LeaseToken        uint64
}

type SettleWarBattleOutput struct {
	CreatedOps       []AssetOpRow
	BountyTag        uint32
	FirstWinRecorded bool
	// BountyHeldRecipientID 非 0:追杀令本局本该结单,但这名领赏人收不了,整笔不转移、追杀令原样保留(调用方打日志)。
	// 原因见 BountyHeldReason。
	BountyHeldRecipientID uint64
	BountyHeldReason      BountyHeldReason
	// BountyIssuerGuildGone:公费档撕单要退给发单帮的那一半资金,因为帮会已解散而没退(调用方打日志)。
	BountyIssuerGuildGone bool
	// BountyResolution:第 7 步锁内复核后写回追杀令的去向,也就是这一次提交的结果;本局没动追杀令时为零值(没挂钩,
	// 或领赏人收不了而整笔不转移)。BountyIssuerGuildID 是这张追杀令的发单帮,只在动了时填。调用方据此判断这一局
	// 是不是真的结了单(Status 变成 COMPLETED / TORN_BY_TARGET)并播报结案:对局幂等闸门保证同一局只提交一次。
	// 去向里的 Bonus(追杀成功 / 反杀追兵的额外奖励)已在同一事务里记给领赏人与他这一局所在的帮。
	BountyResolution    war.BountyResolution
	BountyIssuerGuildID uint64
	// OwedCredits:没能当场插指令、在同一事务里记进待入账表的入账(本流未决已满,或护栏冻结中),由待入队物品循环补插(r2-gw#5 / #6)。
	OwedCredits []WarCreditOwed
	// FencedPlayers / RemovedPlayers:护栏副本冻结中(资产入账改记待入账)/ 已删除(这一局给他的什么都不写)的目标,升序(调用方打日志)。
	FencedPlayers, RemovedPlayers []uint64
}

// PlayerStateBasis 是事务外算一局奖励时读到的一名参战者个人态里结算会改的几列。这一局的终结连胜悬赏按输方首人的连胜算,
// 同对手 / 同守旗阵递减按之后读到的近期对局算;它们都假定读的时候没有另一局涉及同一人的结算正在提交。第 6 步锁住他的个人态
// 逐项比对:每一局结算都会改参战者的保护截止(本局结束时刻 + 保护秒数)与连胜,不符就说明期间另一局先提交了,整笔重算 ——
// 否则同一段连胜被并发的两局各终结一次、悬赏发两份,或互刷的两局并发结算谁也看不见对方、都按 100% 发。
type PlayerStateBasis struct {
	PlayerID             uint64
	ProtectUntilMs       uint64
	StreakCount          uint32
	StreakDistinctCount  uint32
	StreakLastOpponentID uint64
}

// PlayerStateBasisOf 取 st(没有个人态行时为 nil,按全 0 记)里结算会改的几列。
func PlayerStateBasisOf(playerID uint64, st *pb.GuildWarPlayerStateRecord) PlayerStateBasis {
	return PlayerStateBasis{
		PlayerID:             playerID,
		ProtectUntilMs:       st.GetProtectUntilMs(),
		StreakCount:          st.GetStreakCount(),
		StreakDistinctCount:  st.GetStreakDistinctCount(),
		StreakLastOpponentID: st.GetStreakLastOpponentId(),
	}
}

// Holds 报告锁住的个人态 st 仍是读快照时的样子。
func (b PlayerStateBasis) Holds(st *pb.GuildWarPlayerStateRecord) bool {
	return b == PlayerStateBasisOf(b.PlayerID, st)
}

// BountyHeldReason 是追杀令本局整笔不转移的原因(日志用)。
type BountyHeldReason uint8

const (
	// BountyHeldNone:没有扣下。
	BountyHeldNone BountyHeldReason = iota
	// BountyHeldDailyLimit:领赏人当日领赏已满。
	BountyHeldDailyLimit
	// BountyHeldRecipientRemoved:领赏人角色已删除。赏金转给谁都不对,托管留着,没人结单就到期原路退回发布者(r2-gw#6)。
	BountyHeldRecipientRemoved
)

// warSettleOp 是结算事务第 3 步要插的一条 GUILD_CREDIT 指令:战后奖励与追杀令转账并成一个按 player_id 升序的序列。
type warSettleOp struct {
	playerID  uint64
	guildID   uint64
	opID      uint64
	payload   []byte
	kind      pb.GuildAssetOpKind
	txType    rollbackpb.TransactionType
	refID     uint32
	periodKey uint32
}

// bountyTransferOps 把追杀令去向里的银两转账变成第 3 步的指令:领赏(占当日领赏计数,period_key = 游戏日)与
// 撕单退发布者本人的另一半(不占计数)。都记 ref_id = 档位,与发单时的预扣指令同口径。
// 交易类型分开记:领赏是新增获得(TX_GUILD_BOUNTY_PAYOUT,scene 照常判获取封禁);退发布者的那一半是他本人托管的本金
// (TX_GUILD_BOUNTY_REFUND,不判获取封禁 —— 判了的话被封禁的发布人这笔退款记成终局拒绝,本金就此消失)。
func bountyTransferOps(plan war.BountyResolution, b *pb.GuildWarBountyRecord, in SettleWarBattleInput) ([]warSettleOp, error) {
	var ops []warSettleOp
	add := func(playerID, guildID, opID, silver uint64, periodKey uint32, txType rollbackpb.TransactionType) error {
		if silver == 0 {
			return nil
		}
		if playerID == 0 || opID == 0 || in.BuildSilverBundle == nil {
			return fmt.Errorf("war settle: bounty %d transfer of %d silver to player %d lacks a pre-minted op id or bundle builder", in.BountyID, silver, playerID)
		}
		payload, err := in.BuildSilverBundle(silver)
		if err != nil {
			return fmt.Errorf("war settle: build bounty %d bundle: %w", in.BountyID, err)
		}
		ops = append(ops, warSettleOp{
			playerID: playerID, guildID: guildID, opID: opID, payload: payload,
			kind:   pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_BOUNTY_PAYOUT,
			txType: txType,
			refID:  b.GetTier(), periodKey: periodKey,
		})
		return nil
	}
	// 托管份额与反杀赏金合成一条领赏指令,记领赏人这一局所在的帮(与同局战后奖励同口径,只作审计)。
	if err := add(plan.RewardRecipientID, bountyRecipientGuild(plan, in), in.BountyRewardOpID, plan.PayoutSilver(), in.DayKey,
		rollbackpb.TransactionType_TX_GUILD_BOUNTY_PAYOUT); err != nil {
		return nil, err
	}
	if err := add(b.GetIssuerPlayerId(), b.GetIssuerGuildId(), in.BountyRefundOpID, plan.IssuerRefundSilver, 0,
		rollbackpb.TransactionType_TX_GUILD_BOUNTY_REFUND); err != nil {
		return nil, err
	}
	return ops, nil
}

// bountyRecipientGuild 是追杀令领赏人这一局所在的帮(成局时冻结):猎手是本局攻方首人,目标是守方首人。
func bountyRecipientGuild(plan war.BountyResolution, in SettleWarBattleInput) uint64 {
	if plan.RewardRecipientID == in.BountyFacts.HunterID {
		return in.Record.GetAttackerGuildId()
	}
	return in.Record.GetDefenderGuildId()
}

// addBountyBonusToCredit 把追杀令去向里的帮贡与战功加到领赏人这一局的入账上(帮会资金在第 1 步、银两在领赏指令里)。
// 领赏人一定是本局参战者(ResolveBounty 要求猎手 / 目标就是攻 / 守方首人);找不到说明调用方给的入账不全,整笔报错不提交。
func addBountyBonusToCredit(credits []PlayerSettlementCredit, plan war.BountyResolution) error {
	if plan.Bonus.Contribution == 0 && plan.Bonus.Merit == 0 {
		return nil
	}
	for i := range credits {
		if credits[i].PlayerID == plan.RewardRecipientID {
			credits[i].ContributionGain += plan.Bonus.Contribution
			credits[i].MeritGain += plan.Bonus.Merit
			return nil
		}
	}
	return fmt.Errorf("war settle: bounty reward recipient %d is not among the battle credits", plan.RewardRecipientID)
}

// SettleWarBattle 在一个事务里落一局帮战的全部结算(锁序 护栏副本 → G → M → Q → O → C → 灵脉 → 周进度 → 个人态 → 追杀令 → 对局
// → 宿敌 → 约战 → 待入账)。
//
// 两类基准来自锁序靠后、却要在靠前步骤里用到的数据,一律「先普通读定计划、到它的锁序位置再锁住复核」,不符回 ErrWarSettleStale
// (整笔回滚,调用方重读重算):
//   - 灵脉(r2-gw#3):BannerDelta 是调用方按事务外快照算的;第 4 步点锁本区全部灵脉,快照不符即回冲突。破旗时第 1 步还锁
//     攻方帮会行(不加资金也锁),复核算旗势时读到的「攻方帮还在不在」(BannerDelta.AttackerGuildGone):解散事务先锁同一行,
//     两者在这一行上串行 —— 结算先提交,解散随后在同一事务里释放这座灵脉;解散先提交,结算读到帮会行没了就回冲突,
//     重算时破旗回归无主。帮会行删了不会复活(永久 ID 不复用),重算必然收敛;
//   - 追杀令(r2-gw#1 / #2):第 0 步普通读追杀令与领赏人当日计数定出去向,第 1 / 2 / 3 步据此加退款资金与追杀 / 反杀奖励的
//     帮会资金、锁成员行并加奖励帮贡、插转账指令,第 3b 步占领赏计数(被并发占满即冲突),第 5 / 6 步加奖励战功,第 7 步点锁追杀令
//     重算一遍,与计划不同即冲突。转账、奖励与状态变更因此同事务提交,不会出现「追杀令已结、赏金没发」或「赏金发了、追杀令没结」。
//
// 入账按人分流(r2-gw#5 / #6,war_credit_owed.go):第 F 步锁全部入账目标的护栏副本;某人收不了(护栏冻结中、本流未决已满)
// 只把他那一笔记进待入账表,已删除的人这一局什么都不写 —— 一个人的状态挡不住同局其他人的结算。
func (r *WarRepo) SettleWarBattle(ctx context.Context, in SettleWarBattleInput) (SettleWarBattleOutput, error) {
	var out SettleWarBattleOutput
	rec := in.Record
	// 第 7 步按追杀令去向改 rec 的几列(结局标记、额外奖励、领赏人那一方的帮会资金);inTx 遇 1213 会整段重跑闭包,
	// 每次都从这份原值开始,不会重复累加。
	baseRec := proto.Clone(rec).(*pb.GuildWarBattleRecord)
	var refundedIssuerGuild uint64
	// fenceHealed:第 F 步已经让 Guard.RunTx 自愈过一次护栏副本(跨闭包的重跑保留),之后还冻结的才按真冻结分流。
	var fenceHealed bool
	err := r.guilds.inTx(ctx, "war_settle_battle", func(ctx context.Context, tx *sql.Tx) error {
		out = SettleWarBattleOutput{}
		refundedIssuerGuild = 0
		proto.Reset(rec)
		proto.Merge(rec, baseRec)
		// 幂等预查（普通读）。
		var existingID uint64
		if err := tx.QueryRowContext(ctx, "SELECT `battle_id` FROM `"+guildWarBattleTable+"` WHERE `battle_id` = ?", rec.BattleId).Scan(&existingID); err == nil {
			return ErrWarBattleAlreadyDone
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		// 0. 追杀令去向计划(普通读,不加锁;第 7 步在锁内复核)。领赏人当日已领满:整笔不转移,追杀令原样保留、反杀数不加 ——
		//    满上限还结单,要么把托管退回发布者(发布者白拿回本金、猎手白打),要么没收(销毁玩家的钱),两样都不对。
		//    追杀成功(托管赏金)与每一次计数的反杀(反杀赏金)都要付银两,所以两种都受这道上限。
		var plan war.BountyResolution
		var bounty *pb.GuildWarBountyRecord
		if in.BountyID != 0 {
			b, err := loadBountyTx(ctx, tx, in.BountyID, false)
			if err != nil {
				return err
			}
			bounty = b
			plan = war.ResolveBounty(b, in.BountyFacts)
			if plan.PayoutSilver() > 0 && in.DailyPayoutLimit > 0 {
				used, err := readBountyPayoutCountTx(ctx, tx, plan.RewardRecipientID, in.DayKey)
				if err != nil {
					return err
				}
				if used >= in.DailyPayoutLimit {
					out.BountyHeldRecipientID, out.BountyHeldReason = plan.RewardRecipientID, BountyHeldDailyLimit
					plan = war.BountyResolution{}
				}
			}
		}

		// F. 护栏副本(r2-gw#6;事务里第一把锁,先于 guild 行):本局每个可能被写到的玩家 —— 参战者、追杀令领赏人、撕单退款的发布者 ——
		//    按 player_id 升序锁副本逐个判。冻结中:资产入账改记待入账行(帮贡、个人态照写,它们不是挂起项);已删除:他的行一律不写,
		//    领赏人已删除则追杀令整笔不转移(托管不销毁,到期原路退回)。
		targets := make([]uint64, 0, len(in.PlayerCredits)+2)
		for _, c := range in.PlayerCredits {
			targets = append(targets, c.PlayerID)
		}
		if plan.Touch {
			targets = append(targets, plan.RewardRecipientID)
			if plan.IssuerRefundSilver > 0 {
				targets = append(targets, bounty.GetIssuerPlayerId())
			}
		}
		verdicts, err := r.guilds.lockCreditFences(ctx, tx, targets, &fenceHealed)
		if err != nil {
			return err
		}
		out.FencedPlayers = playersWithVerdict(verdicts, creditFenceFrozen)
		out.RemovedPlayers = playersWithVerdict(verdicts, creditFenceRemoved)
		if plan.Touch && verdicts[plan.RewardRecipientID] == creditFenceRemoved {
			out.BountyHeldRecipientID, out.BountyHeldReason = plan.RewardRecipientID, BountyHeldRecipientRemoved
			plan = war.BountyResolution{}
		}
		// 去向到这里定下(第 7 步只复核、不再改)。追杀 / 反杀奖励给领赏人与他这一局所在的帮。
		bonusGuild := bountyRecipientGuild(plan, in)

		// 1. 按 guild_id 升序锁涉及帮会（锁序位置 1: guild）并加帮会资金(含公费档撕单退给发单帮的那一半、追杀 / 反杀奖励的资金)。
		guildFunds := map[uint64]uint64{}
		if rec.AttackerGuildId != 0 && in.AttackerGuildFunds > 0 {
			guildFunds[rec.AttackerGuildId] += in.AttackerGuildFunds
		}
		if rec.DefenderGuildId != 0 && in.DefenderGuildFunds > 0 {
			guildFunds[rec.DefenderGuildId] += in.DefenderGuildFunds
		}
		if plan.IssuerRefundGuildFunds > 0 {
			guildFunds[bounty.GetIssuerGuildId()] += plan.IssuerRefundGuildFunds
		}
		if bonusGuild != 0 && plan.Bonus.GuildFunds > 0 {
			guildFunds[bonusGuild] += plan.Bonus.GuildFunds
		}
		// 破旗时攻方帮会行不加资金也要锁:复核 BannerDelta.AttackerGuildGone(见函数头「灵脉」一条)。
		verifyAttackerGuild := rec.LeylineId > 0 && in.BannerDelta != nil && in.BannerDelta.BrokeBanner && rec.AttackerGuildId != 0
		if _, listed := guildFunds[rec.AttackerGuildId]; verifyAttackerGuild && !listed {
			guildFunds[rec.AttackerGuildId] = 0 // 只入锁集
		}
		guildIDs := make([]uint64, 0, len(guildFunds))
		for gid := range guildFunds {
			guildIDs = append(guildIDs, gid)
		}
		sort.Slice(guildIDs, func(i, j int) bool { return guildIDs[i] < guildIDs[j] })
		for _, gid := range guildIDs {
			ok, err := lockRowExists(ctx, tx, sqlLockGuildFunds, gid)
			if err != nil {
				return err
			}
			if verifyAttackerGuild && gid == rec.AttackerGuildId && ok == in.BannerDelta.AttackerGuildGone {
				return ErrWarSettleStale // 算旗势之后攻方帮解散了:重算,破旗回归无主
			}
			if ok {
				if guildFunds[gid] > 0 {
					if _, err := tx.ExecContext(ctx, "UPDATE `guild` SET `funds` = `funds` + ? WHERE `guild_id` = ?", guildFunds[gid], gid); err != nil {
						return err
					}
				}
				if plan.IssuerRefundGuildFunds > 0 && gid == bounty.GetIssuerGuildId() {
					refundedIssuerGuild = gid
				}
			} else if plan.IssuerRefundGuildFunds > 0 && gid == bounty.GetIssuerGuildId() {
				out.BountyIssuerGuildGone = true // 帮会已解散:这一半不退(调用方打日志),目标那一半照发
			}
		}

		// 2. 按 (guild_id, player_id) 升序锁成员并加帮贡（锁序位置 3: guild_member）。撕单退银两给发布者时一并锁他的成员行
		//    (只作 seq 建行守卫,不加帮贡;领赏与退款都不要求此刻仍在帮内,与战后奖励一致)。追杀 / 反杀奖励的帮贡与战功
		//    先并进领赏人这一局的入账,第 2 / 6 步随他的入账一起写。
		credits := append([]PlayerSettlementCredit(nil), in.PlayerCredits...)
		if err := addBountyBonusToCredit(credits, plan); err != nil {
			return err
		}
		memberLocks := append([]PlayerSettlementCredit(nil), credits...)
		if plan.IssuerRefundSilver > 0 {
			memberLocks = append(memberLocks, PlayerSettlementCredit{PlayerID: bounty.GetIssuerPlayerId(), GuildID: bounty.GetIssuerGuildId()})
		}
		sort.Slice(memberLocks, func(i, j int) bool {
			if memberLocks[i].GuildID != memberLocks[j].GuildID {
				return memberLocks[i].GuildID < memberLocks[j].GuildID
			}
			return memberLocks[i].PlayerID < memberLocks[j].PlayerID
		})
		for _, c := range memberLocks {
			if c.GuildID == 0 || c.PlayerID == 0 || verdicts[c.PlayerID] == creditFenceRemoved {
				continue
			}
			if ok, err := lockRowExists(ctx, tx, sqlLockMemberRole, c.GuildID, c.PlayerID); err != nil {
				return err
			} else if ok && c.ContributionGain > 0 {
				if _, err := tx.ExecContext(ctx,
					"UPDATE `guild_member` SET `contribution_balance` = `contribution_balance` + ?, `contribution_total` = `contribution_total` + ? WHERE `guild_id` = ? AND `player_id` = ?",
					c.ContributionGain, c.ContributionGain, c.GuildID, c.PlayerID); err != nil {
					return err
				}
			}
		}

		// 3. 按 player_id 升序建 seq 并插 GUILD_CREDIT 资产指令（锁序位置 5 -> 6）:战后奖励与追杀令转账并成一个序列,全程单调。
		sort.Slice(credits, func(i, j int) bool { return credits[i].PlayerID < credits[j].PlayerID })
		ops := make([]warSettleOp, 0, len(credits)+2)
		for _, c := range credits {
			if c.PlayerID == 0 || c.OpID == 0 || len(c.CreditBundle) == 0 {
				continue
			}
			kind := c.OpKind
			if kind == 0 {
				kind = pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_WAR_REWARD
			}
			txType := c.TxType
			if txType == 0 {
				txType = rollbackpb.TransactionType_TX_GUILD_WAR_REWARD
			}
			ops = append(ops, warSettleOp{playerID: c.PlayerID, guildID: c.GuildID, opID: c.OpID, payload: c.CreditBundle,
				kind: kind, txType: txType, refID: rec.LeylineId, periodKey: in.WeekKey})
		}
		if plan.Touch {
			transfers, err := bountyTransferOps(plan, bounty, in)
			if err != nil {
				return err
			}
			ops = append(ops, transfers...)
		}
		sort.SliceStable(ops, func(i, j int) bool { return ops[i].playerID < ops[j].playerID })
		// 收不了的人(护栏冻结中、本流未决已满)只把他那一笔记进待入账行,在全序末尾(第 10 步)插入;已删除的人这一笔放弃(r2-gw#5 / #6)。
		var owed []WarCreditOwed
		lease := warOpLease{nextAttemptMs: in.LeaseUntilMs, untilMs: in.LeaseUntilMs, token: in.LeaseToken}
		for _, o := range ops {
			verdict := verdicts[o.playerID]
			if verdict == creditFenceRemoved {
				continue
			}
			credit := WarCreditOwed{PlayerID: o.playerID, OpID: o.opID, GuildID: o.guildID, Kind: o.kind, TxType: o.txType,
				RefID: o.refID, PeriodKey: o.periodKey, Payload: o.payload, SourceID: rec.BattleId}
			created, owe, err := r.creditOrOweTx(ctx, tx, credit, verdict == creditFenceFrozen, lease, in.NowMs)
			if err != nil {
				return err
			}
			if owe != nil {
				owed = append(owed, *owe)
				continue
			}
			out.CreatedOps = append(out.CreatedOps, *created)
		}

		// 3b. 占领赏人当日领赏次数(锁序 C;上一步已经锁住他的 GUILD_CREDIT seq 行 —— 领赏记进待入账行时也照锁 ——
		//     满足计数写者的守卫前提)。领赏记进待入账行也占次数:钱只是晚到,不是没领。
		//     第 0 步普通读时还没满、此刻被并发领赏占满:整笔重读重算,下一次会走「整笔不转移」。
		if plan.PayoutSilver() > 0 && in.DailyPayoutLimit > 0 {
			limited, err := upsertCounterWithLimit(ctx, tx, plan.RewardRecipientID,
				pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT, bountyPayoutCounterRefID, in.DayKey, 1, in.DailyPayoutLimit, in.NowMs)
			if err != nil {
				return err
			}
			if limited {
				return ErrWarSettleStale
			}
		}

		// 4. 更新灵脉归属、旗势与护盾（锁序 13: guild_war_leyline）。先按 leyline_id 升序点锁本区全部灵脉,与算 BannerDelta 用的
		//    事务外快照逐项比对(目标灵脉的主人 / 旗势 / 护盾,攻方是否已占别的灵脉):并发的两场结算由此串行,后提交的那场
		//    读到的快照已过时 → 回冲突重算,不会覆盖先提交的扣减、不会重复发破旗赏金,也不会让一帮同时占两座(r2-gw#3)。
		if rec.LeylineId > 0 && in.BannerDelta != nil {
			rows, err := lockZoneLeylinesTx(ctx, tx, rec.ZoneId)
			if err != nil {
				return err
			}
			if cur, ownsOther := war.FindLeylineBasis(rows, rec.LeylineId, rec.AttackerGuildId); !in.BannerDelta.BasisHolds(cur, ownsOther) {
				return ErrWarSettleStale
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE `"+guildWarLeylineTable+"` SET `owner_guild_id` = ?, `banner_hp` = ?, `shield_until_ms` = ?, `captured_at_ms` = CASE WHEN ? THEN ? ELSE `captured_at_ms` END, `updated_ms` = ? WHERE `zone_id` = ? AND `leyline_id` = ?",
				in.BannerDelta.OwnerAfter, in.BannerDelta.HPAfter, in.BannerDelta.ShieldUntilAfter,
				in.BannerDelta.CapturedByWinner, in.NowMs, in.NowMs, rec.ZoneId, rec.LeylineId); err != nil {
				return err
			}
		}

		// 5. 更新帮会周进度 + 本周前 2 名功臣 + 建帮首胜史记（锁序 15: guild_war_weekly_progress）。
		updateProg := func(gid uint64, addMerit uint64, teamIdx uint32, teamWon bool) error {
			if gid == 0 {
				return nil
			}
			// 这一方没加战功也没赢,本周行照样先锁住:第 6 步给这一方的人改功臣榜是整行写回(updateWeeklyMvpTx),
			// 行没锁住时写回的是普通读到的旧值,会盖掉并发结算刚加的帮会战功、并发领分红刚加的分红池(2026-12-18 复核)。
			prog, err := loadWeeklyProgressTx(ctx, tx, gid, in.WeekKey, true)
			if err != nil {
				return err
			}
			if addMerit == 0 && !teamWon {
				return nil
			}
			prog.GuildMerit += addMerit
			prog.UpdatedMs = in.NowMs
			if err := saveWeeklyProgressTx(ctx, tx, prog); err != nil {
				return err
			}
			if !teamWon {
				return nil
			}
			// 建帮首胜史记记的是这一方打赢的真人。守旗阵的守方是 AI(本局没有守方入账),守住了也不算本帮首胜,不留一条没有名字的史记。
			var p1, p2 uint64
			for _, c := range credits {
				if c.GuildID == gid && c.TeamIndex == teamIdx {
					if p1 == 0 {
						p1 = c.PlayerID
					} else if p2 == 0 {
						p2 = c.PlayerID
						break
					}
				}
			}
			if p1 != 0 {
				hist, err := loadWeeklyProgressTx(ctx, tx, gid, 0, true)
				if err != nil {
					return err
				}
				if hist.FirstWinAtMs == 0 {
					hist.FirstWinPlayer1Id = p1
					hist.FirstWinPlayer2Id = p2
					hist.FirstWinAtMs = in.NowMs
					hist.UpdatedMs = in.NowMs
					if err := saveWeeklyProgressTx(ctx, tx, hist); err != nil {
						return err
					}
					out.FirstWinRecorded = true
				}
			}
			return nil
		}
		attackerMerit, defenderMerit := in.AttackerMeritAdd, in.DefenderMeritAdd
		if bonusGuild == rec.AttackerGuildId {
			attackerMerit += plan.Bonus.Merit
		} else {
			defenderMerit += plan.Bonus.Merit
		}
		// 两方帮的本周行按 guild_id 升序取锁(同一张表里的行序,与第 1、2 步同理):攻守互换的两局同时结算,不会各持一行互等。
		type progressSide struct {
			guildID, merit uint64
			teamIndex      uint32
			won            bool
		}
		sides := []progressSide{
			{rec.AttackerGuildId, attackerMerit, 0, rec.Outcome == 1},
			{rec.DefenderGuildId, defenderMerit, 1, rec.Outcome == 2}, // 无主灵脉的守方帮号是 0,updateProg 里直接跳过
		}
		sort.Slice(sides, func(i, j int) bool { return sides[i].guildID < sides[j].guildID })
		for _, s := range sides {
			if err := updateProg(s.guildID, s.merit, s.teamIndex, s.won); err != nil {
				return err
			}
		}

		// 6. 更新个人帮战状态（战后 10s 保护、脱战 60s 冷却、连胜、周战功、MVP 榜更新；锁序 16）。已删除的人不建、不写(墓碑之后
		//    本库不许再有他的业务写入,删角收尾才不用两阶段)。
		for _, c := range credits {
			if verdicts[c.PlayerID] == creditFenceRemoved {
				continue
			}
			st, err := lockPlayerWarStateTx(ctx, tx, c.PlayerID, rec.ZoneId, in.WeekKey, in.NowMs)
			if err != nil {
				return err
			}
			// 本局奖励按事务外读到的首人个人态算(PlayerStateBasis):锁住之后不一样,说明期间另一局涉及他的结算先提交了,整笔重算。
			for _, b := range in.StateBases {
				if b.PlayerID == c.PlayerID && !b.Holds(st) {
					return ErrWarSettleStale
				}
			}
			st.ProtectUntilMs = in.NowMs + uint64(in.ProtectSec)*1000
			st.PeaceReadyAtMs = in.NowMs + uint64(in.PeaceCooldownSec)*1000
			st.WeeklyMerit += c.MeritGain
			switch {
			case c.ExcludedFromStreak:
				// AI 局不碰连胜。
			case c.Won:
				// 同对手 30 分钟内不叠连胜。
				if !c.RepeatOpponent {
					st.StreakCount++
					if c.OpponentID != 0 && c.OpponentID != st.StreakLastOpponentId {
						st.StreakDistinctCount++
						st.StreakLastOpponentId = c.OpponentID
					}
				}
			case !c.Draw:
				st.StreakCount = 0
				st.StreakDistinctCount = 0
				st.StreakLastOpponentId = 0
			}
			// 被追杀销单后给目标 30 分钟免再挂保护。目标一定在本局守方名单里(ResolveBounty 要求守方首人就是目标),行已在本循环锁住。
			if plan.Status == uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED) && c.PlayerID == bounty.GetTargetPlayerId() {
				st.BountyProtectUntilMs = in.NowMs + uint64(in.BountyProtectSec)*1000
			}
			st.UpdatedMs = in.NowMs
			if err := savePlayerWarStateTx(ctx, tx, st); err != nil {
				return err
			}
			if c.GuildID != 0 && st.WeeklyMerit > 0 {
				if err := updateWeeklyMvpTx(ctx, tx, c.GuildID, in.WeekKey, c.PlayerID, st.WeeklyMerit, in.NowMs); err != nil {
					return err
				}
			}
		}

		// 7. 追杀令结单 / 反杀计数 / 撕单（锁序 17: guild_war_bounty）。点锁之后按锁内的行再算一次去向,与第 0 步的计划
		//    逐字段相同才写:中间被别的结算、到期收尾改过(状态、反杀数、过期)就回冲突重算,第 1~3b 步按旧计划做的转账一并回滚。
		//    写回的是锁内算出的整行新值,本局不涉及追杀令(计划 Touch=false)就根本不碰这张表。
		if plan.Touch {
			locked, err := loadBountyTx(ctx, tx, in.BountyID, true)
			if err != nil {
				return err
			}
			if war.ResolveBounty(locked, in.BountyFacts) != plan {
				return ErrWarSettleStale
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE `"+guildWarBountyTable+"` SET `status` = ?, `counter_kills` = ?, `last_counter_attacker_id` = ?, `hunter_player_id` = ?, `resolved_at_ms` = ? WHERE `bounty_id` = ?",
				plan.Status, plan.CounterKills, plan.LastCounterAttackerID, plan.HunterPlayerID, plan.ResolvedAtMs, in.BountyID); err != nil {
				return err
			}
			out.BountyTag = plan.OutcomeTag
			out.BountyResolution, out.BountyIssuerGuildID = plan, locked.GetIssuerGuildId()
			// 对局记录的额外奖励几列记的是领赏人(本局胜方首人)这一局拿到的全部额外奖励,结算页按它给本人展示。
			rec.BountyOutcomeTag = plan.OutcomeTag
			rec.JackpotContribution += plan.Bonus.Contribution
			rec.JackpotSilver += plan.PayoutSilver()
			rec.JackpotMerit += plan.Bonus.Merit
			if bonusGuild == rec.AttackerGuildId {
				rec.AttackerFunds += plan.Bonus.GuildFunds
			} else {
				rec.DefenderFunds += plan.Bonus.GuildFunds
			}
		}

		// 8. 写入终局幂等记录（锁序 18: guild_war_battle）。
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO `"+guildWarBattleTable+"` (`battle_id`,`zone_id`,`war_battle_kind`,`leyline_id`,`bounty_id`,`attacker_guild_id`,`defender_guild_id`,`outcome`,`total_rounds`,`banner_hp_before`,`banner_hp_after`,`banner_shielded`,`bounty_outcome_tag`,`jackpot_contribution`,`jackpot_silver`,`jackpot_merit`,`diminish_percent`,`attacker_contribution`,`attacker_silver`,`attacker_funds`,`attacker_merit`,`defender_contribution`,`defender_silver`,`defender_funds`,`defender_merit`,`summary_payload`,`finished_at_ms`,`"+workShardColumn+"`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			rec.BattleId, rec.ZoneId, rec.WarBattleKind, rec.LeylineId, rec.BountyId,
			rec.AttackerGuildId, rec.DefenderGuildId, rec.Outcome, rec.TotalRounds,
			rec.BannerHpBefore, rec.BannerHpAfter, rec.BannerShielded, rec.BountyOutcomeTag,
			rec.JackpotContribution, rec.JackpotSilver, rec.JackpotMerit, rec.DiminishPercent,
			rec.AttackerContribution, rec.AttackerSilver, rec.AttackerFunds, rec.AttackerMerit,
			rec.DefenderContribution, rec.DefenderSilver, rec.DefenderFunds, rec.DefenderMerit,
			rec.SummaryPayload, rec.FinishedAtMs, workshard.ShardOf(rec.BattleId)); err != nil {
			return err
		}

		// 9. 更新两帮本周宿敌交锋次数（锁序 19: guild_war_rivalry）。
		if rec.AttackerGuildId != 0 && rec.DefenderGuildId != 0 && rec.AttackerGuildId != rec.DefenderGuildId {
			if err := markRivalryTx(ctx, tx, rec.AttackerGuildId, rec.DefenderGuildId, in.WeekKey, 1, false, in.NowMs); err != nil {
				return err
			}
		}

		// 9b. 宿敌约战比分(锁序 22: guild_war_feud):与本局其余结算同一事务计入,战功取第 5 步两方帮实际入账的周战功
		//     (含追杀 / 反杀奖励)。约战在事务外判定为进行中、此刻已结束:本局的约战加成不该再给,整笔重算。
		if in.FeudID != 0 {
			if err := recordFeudBattleTx(ctx, tx, in.FeudID, rec.AttackerGuildId, rec.DefenderGuildId,
				rec.Outcome == 1, rec.Outcome == 2, attackerMerit, defenderMerit, in.NowMs); err != nil { // outcome 1 攻方胜 / 2 守方胜,与第 5 步同口径
				return err
			}
		}

		// 10. 待入账行(锁序位置 24,全序末尾;r2-gw#5 / #6):第 3 步没能当场插指令的那几笔,与本局其余结算同一事务提交。
		//     第 8 步的对局幂等闸门已保证这是本局首次落定;转换时原样用这里的 op_id,同一笔不会入账两次。
		if err := insertWarCreditOwedTx(ctx, tx, owed); err != nil {
			return err
		}
		out.OwedCredits = owed
		return nil
	})
	if err == nil {
		if rec.AttackerGuildId != 0 {
			r.guilds.invalidateAfterCommit(ctx, "war_settle", rec.AttackerGuildId)
		}
		if rec.DefenderGuildId != 0 && rec.DefenderGuildId != rec.AttackerGuildId {
			r.guilds.invalidateAfterCommit(ctx, "war_settle", rec.DefenderGuildId)
		}
		if refundedIssuerGuild != 0 && refundedIssuerGuild != rec.AttackerGuildId && refundedIssuerGuild != rec.DefenderGuildId {
			r.guilds.invalidateAfterCommit(ctx, "war_settle", refundedIssuerGuild) // 公费档撕单把一半资金退给了发单帮
		}
	}
	return out, err
}

// ExpireBountyInput 是一张到期追杀令的收尾输入。Bounty 是候选普通读到的行,退款额按它算,锁内复核不变。
type ExpireBountyInput struct {
	Bounty       *pb.GuildWarBountyRecord
	RefundOpID   uint64 // 银两档退款指令号(事务前发好);公费档不需要
	RefundBundle []byte // 只装退回的银两这一条货币:scene 按「恰好一条货币、不带物品」校验本金退还
	NowMs        uint64
}

// ExpireBountyResult:Expired=false 表示锁内复核时它已不是到期的 ACTIVE(被结单 / 撕单 / 别的副本已收尾),整笔回滚、什么都没写。
type ExpireBountyResult struct {
	Expired         bool
	Op              AssetOpRow // 银两档退给发布者的 GUILD_CREDIT 指令
	HasOp           bool
	IssuerGuildGone bool // 公费档:发单帮已解散,资金不退(调用方打日志)
	// RefundOwed:银两档退款没能当场插指令(发布者本流未决已满,或护栏冻结中),已在同一事务记进待入账行,由待入队物品循环补插。
	RefundOwed bool
	// RefundAbandoned:发布者角色已删除,银两退款放弃(追杀令照样置 EXPIRED,调用方打日志)。
	RefundAbandoned bool
}

// ExpireBounty 收尾一张到期的 ACTIVE 追杀令(r2-gw#2):同一事务置 EXPIRED 并原路退回托管 —— 银两档给发布者插 GUILD_CREDIT
// (TX_GUILD_BOUNTY_PAYOUT,不持租约、立刻可被重投循环领走),公费档把实扣的帮会资金加回发单帮。
// 发布者收不了(本流未决已满、护栏冻结中)时退款记进待入账行,追杀令照样到期;角色已删除时银两退款放弃(r2-gw#5 / #6)。
//
// 锁序:发布者护栏副本(银两档)→ G(公费档退资金)→ M(发布者成员行,seq 建行守卫)→ Q → O(银两档退款指令)
// → guild_war_bounty(位置 17,主键点锁 + 状态复核)→ 待入账行(位置 24)。
// 多副本同时收尾同一张:后到者在护栏副本、G / Q 或追杀令行上排在先到者后面,锁到时状态已不是 ACTIVE → 回滚,只退一次;
// 与结算第 7 步之间同理(谁先提交谁算数,另一方锁内复核失败)。
func (r *WarRepo) ExpireBounty(ctx context.Context, in ExpireBountyInput) (ExpireBountyResult, error) {
	b := in.Bounty
	if b == nil || b.GetBountyId() == 0 || in.NowMs == 0 {
		return ExpireBountyResult{}, errors.New("war expire bounty: needs a candidate bounty and a non-zero now")
	}
	silver, funds := war.BountyExpiryRefund(b)
	if silver > 0 && (in.RefundOpID == 0 || len(in.RefundBundle) == 0) {
		return ExpireBountyResult{}, fmt.Errorf("war expire bounty %d: silver refund %d needs a pre-minted op id and bundle", b.GetBountyId(), silver)
	}
	var res ExpireBountyResult
	var fenceHealed bool
	err := r.guilds.inTx(ctx, "war_expire_bounty", func(ctx context.Context, tx *sql.Tx) error {
		res = ExpireBountyResult{}
		// 银两档退给发布者本人:先锁他的护栏副本(事务第一把锁,r2-gw#6)。公费档退的是帮会资金,不涉及任何角色。
		issuerVerdict := creditFenceOpen
		if silver > 0 {
			verdicts, err := r.guilds.lockCreditFences(ctx, tx, []uint64{b.GetIssuerPlayerId()}, &fenceHealed)
			if err != nil {
				return err
			}
			issuerVerdict = verdicts[b.GetIssuerPlayerId()]
		}
		if funds > 0 {
			ok, err := lockRowExists(ctx, tx, sqlLockGuildFunds, b.GetIssuerGuildId())
			if err != nil {
				return err
			}
			if ok {
				if _, err := tx.ExecContext(ctx, "UPDATE `guild` SET `funds` = `funds` + ? WHERE `guild_id` = ?", funds, b.GetIssuerGuildId()); err != nil {
					return err
				}
			} else {
				res.IssuerGuildGone = true
			}
		}
		var owed []WarCreditOwed
		switch {
		case silver > 0 && issuerVerdict == creditFenceRemoved:
			// 角色已删除:退给谁都不对,也不能再写他的行(删角收尾删过他的 seq 行)。追杀令照样到期,托管随角色一起作废。
			res.RefundAbandoned = true
		case silver > 0:
			// 发布者此刻不在原帮也照退(钱是他本人的),成员行只作 seq 建行守卫。
			if _, err := lockRowExists(ctx, tx, sqlLockMemberRole, b.GetIssuerGuildId(), b.GetIssuerPlayerId()); err != nil {
				return err
			}
			// 交易类型记 TX_GUILD_BOUNTY_REFUND:退的是发布人本人托管的本金,scene 不判获取封禁(见 bountyTransferOps)。
			refund := WarCreditOwed{PlayerID: b.GetIssuerPlayerId(), OpID: in.RefundOpID, GuildID: b.GetIssuerGuildId(),
				Kind: pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_BOUNTY_PAYOUT, TxType: rollbackpb.TransactionType_TX_GUILD_BOUNTY_REFUND,
				RefID: b.GetTier(), Payload: in.RefundBundle, SourceID: b.GetBountyId()}
			created, owe, err := r.creditOrOweTx(ctx, tx, refund, issuerVerdict == creditFenceFrozen, warOpLease{nextAttemptMs: in.NowMs}, in.NowMs)
			if err != nil {
				return err
			}
			if owe != nil {
				owed = append(owed, *owe)
				res.RefundOwed = true
			} else {
				res.Op, res.HasOp = *created, true
			}
		}
		locked, err := loadBountyTx(ctx, tx, b.GetBountyId(), true)
		if err != nil {
			return err
		}
		if locked == nil || locked.GetStatus() != uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE) || locked.GetExpiresAtMs() > in.NowMs ||
			locked.GetIssuerPlayerId() != b.GetIssuerPlayerId() || locked.GetIssuerGuildId() != b.GetIssuerGuildId() {
			return errWarBountyNotDue
		}
		if lockedSilver, lockedFunds := war.BountyExpiryRefund(locked); lockedSilver != silver || lockedFunds != funds {
			return errWarBountyNotDue
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE `"+guildWarBountyTable+"` SET `status` = ?, `resolved_at_ms` = ? WHERE `bounty_id` = ?",
			uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_EXPIRED), in.NowMs, b.GetBountyId()); err != nil {
			return err
		}
		if err := insertWarCreditOwedTx(ctx, tx, owed); err != nil {
			return err
		}
		res.Expired = true
		return nil
	})
	if errors.Is(err, errWarBountyNotDue) {
		return ExpireBountyResult{}, nil
	}
	if err == nil && funds > 0 && !res.IssuerGuildGone {
		r.guilds.invalidateAfterCommit(ctx, "war_expire_bounty", b.GetIssuerGuildId())
	}
	return res, err
}

// ── 内部事务辅助 ─────────────────────────────────────────────────────────────

// garrisonSlotColumns 是守旗阵的展示列(不含 snapshot_payload)。
const garrisonSlotColumns = "`guild_id`,`slot_index`,`player_id`,`player_name`,`level`,`appearance_id`,`pet_name`,`pet_table_id`,`updated_ms`"

// readGarrisonSlots 普通读本帮守旗阵槽位的展示列,按槽号升序。q 是 *sql.DB(事务外的视图)或 *sql.Tx(写事务里,
// 已持本帮 guild 行锁:守旗阵的写者都先锁它,读到的就是提交点的全集)。
func readGarrisonSlots(ctx context.Context, q queryer, guildID uint64) ([]*pb.GuildWarGarrisonRecord, error) {
	rows, err := q.QueryContext(ctx,
		"SELECT "+garrisonSlotColumns+" FROM `"+guildWarGarrisonTable+"` WHERE `guild_id` = ? ORDER BY `slot_index` ASC", guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*pb.GuildWarGarrisonRecord
	for rows.Next() {
		rec := &pb.GuildWarGarrisonRecord{}
		if err := rows.Scan(&rec.GuildId, &rec.SlotIndex, &rec.PlayerId, &rec.PlayerName, &rec.Level,
			&rec.AppearanceId, &rec.PetName, &rec.PetTableId, &rec.UpdatedMs); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func loadPlayerWarStatePlainTx(ctx context.Context, tx *sql.Tx, playerID uint64, zoneID, weekKey uint32) (*pb.GuildWarPlayerStateRecord, error) {
	rec := &pb.GuildWarPlayerStateRecord{PlayerId: playerID, ZoneId: zoneID, WeeklyWeekKey: weekKey}
	err := tx.QueryRowContext(ctx,
		"SELECT `zone_id`,`peace_mode`,`peace_ready_at_ms`,`open_challenge`,`protect_until_ms`,`streak_count`,`streak_distinct_count`,`streak_last_opponent_id`,`weekly_week_key`,`weekly_merit`,`milestone_claimed_mask`,`dividend_claimed_count`,`bounty_protect_until_ms`,`last_garrison_refresh_ms`,`last_track_ms`,`updated_ms` FROM `"+guildWarPlayerStateTable+"` WHERE `player_id` = ?",
		playerID).Scan(&rec.ZoneId, &rec.PeaceMode, &rec.PeaceReadyAtMs, &rec.OpenChallenge, &rec.ProtectUntilMs,
		&rec.StreakCount, &rec.StreakDistinctCount, &rec.StreakLastOpponentId, &rec.WeeklyWeekKey, &rec.WeeklyMerit,
		&rec.MilestoneClaimedMask, &rec.DividendClaimedCount, &rec.BountyProtectUntilMs, &rec.LastGarrisonRefreshMs,
		&rec.LastTrackMs, &rec.UpdatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, nil
	}
	if err != nil {
		return nil, err
	}
	if rec.WeeklyWeekKey != weekKey {
		rec.WeeklyWeekKey = weekKey
		rec.WeeklyMerit = 0
		rec.MilestoneClaimedMask = 0
		rec.DividendClaimedCount = 0
	}
	return rec, nil
}

func lockPlayerWarStateTx(ctx context.Context, tx *sql.Tx, playerID uint64, zoneID, weekKey uint32, nowMs uint64) (*pb.GuildWarPlayerStateRecord, error) {
	if _, err := tx.ExecContext(ctx,
		"INSERT IGNORE INTO `"+guildWarPlayerStateTable+"` (`player_id`,`zone_id`,`peace_mode`,`peace_ready_at_ms`,`open_challenge`,`protect_until_ms`,`streak_count`,`streak_distinct_count`,`streak_last_opponent_id`,`weekly_week_key`,`weekly_merit`,`milestone_claimed_mask`,`dividend_claimed_count`,`bounty_protect_until_ms`,`last_garrison_refresh_ms`,`last_track_ms`,`updated_ms`) VALUES (?,?,0,0,0,0,0,0,0,?,0,0,0,0,0,0,?)",
		playerID, zoneID, weekKey, nowMs); err != nil {
		return nil, err
	}
	rec := &pb.GuildWarPlayerStateRecord{PlayerId: playerID}
	if err := tx.QueryRowContext(ctx,
		"SELECT `zone_id`,`peace_mode`,`peace_ready_at_ms`,`open_challenge`,`protect_until_ms`,`streak_count`,`streak_distinct_count`,`streak_last_opponent_id`,`weekly_week_key`,`weekly_merit`,`milestone_claimed_mask`,`dividend_claimed_count`,`bounty_protect_until_ms`,`last_garrison_refresh_ms`,`last_track_ms`,`updated_ms` FROM `"+guildWarPlayerStateTable+"` WHERE `player_id` = ? FOR UPDATE",
		playerID).Scan(&rec.ZoneId, &rec.PeaceMode, &rec.PeaceReadyAtMs, &rec.OpenChallenge, &rec.ProtectUntilMs,
		&rec.StreakCount, &rec.StreakDistinctCount, &rec.StreakLastOpponentId, &rec.WeeklyWeekKey, &rec.WeeklyMerit,
		&rec.MilestoneClaimedMask, &rec.DividendClaimedCount, &rec.BountyProtectUntilMs, &rec.LastGarrisonRefreshMs,
		&rec.LastTrackMs, &rec.UpdatedMs); err != nil {
		return nil, err
	}
	if rec.WeeklyWeekKey != weekKey {
		rec.WeeklyWeekKey = weekKey
		rec.WeeklyMerit = 0
		rec.MilestoneClaimedMask = 0
		rec.DividendClaimedCount = 0
	}
	return rec, nil
}

func savePlayerWarStateTx(ctx context.Context, tx *sql.Tx, rec *pb.GuildWarPlayerStateRecord) error {
	_, err := tx.ExecContext(ctx,
		"UPDATE `"+guildWarPlayerStateTable+"` SET `zone_id`=?,`peace_mode`=?,`peace_ready_at_ms`=?,`open_challenge`=?,`protect_until_ms`=?,`streak_count`=?,`streak_distinct_count`=?,`streak_last_opponent_id`=?,`weekly_week_key`=?,`weekly_merit`=?,`milestone_claimed_mask`=?,`dividend_claimed_count`=?,`bounty_protect_until_ms`=?,`last_garrison_refresh_ms`=?,`last_track_ms`=?,`updated_ms`=? WHERE `player_id`=?",
		rec.ZoneId, rec.PeaceMode, rec.PeaceReadyAtMs, rec.OpenChallenge, rec.ProtectUntilMs,
		rec.StreakCount, rec.StreakDistinctCount, rec.StreakLastOpponentId, rec.WeeklyWeekKey, rec.WeeklyMerit,
		rec.MilestoneClaimedMask, rec.DividendClaimedCount, rec.BountyProtectUntilMs, rec.LastGarrisonRefreshMs,
		rec.LastTrackMs, rec.UpdatedMs, rec.PlayerId)
	return err
}

// loadWeeklyProgressTx 读本帮某一周的进度;forUpdate 时没有行就先建,再锁住。
// 往周的行没有读者:谁建了新一周的行,谁就把本帮往周的删掉。week_key=0 是首胜史记,一直留着。
func loadWeeklyProgressTx(ctx context.Context, tx *sql.Tx, guildID uint64, weekKey uint32, forUpdate bool) (*pb.GuildWarWeeklyProgressRecord, error) {
	if forUpdate {
		result, err := tx.ExecContext(ctx,
			"INSERT IGNORE INTO `"+guildWarWeeklyProgressTable+"` (`guild_id`,`week_key`,`guild_merit`,`dividend_pool_count`,`mvp1_player_id`,`mvp1_merit`,`mvp2_player_id`,`mvp2_merit`,`first_win_player1_id`,`first_win_player2_id`,`first_win_at_ms`,`updated_ms`) VALUES (?,?,0,0,0,0,0,0,0,0,0,0)",
			guildID, weekKey)
		if err != nil {
			return nil, err
		}
		created, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if created > 0 && weekKey > 0 {
			if _, err := tx.ExecContext(ctx, "DELETE FROM `"+guildWarWeeklyProgressTable+"` WHERE `guild_id`=? AND `week_key`>0 AND `week_key`<?", guildID, weekKey); err != nil {
				return nil, err
			}
		}
	}
	q := "SELECT `guild_merit`,`dividend_pool_count`,`mvp1_player_id`,`mvp1_merit`,`mvp2_player_id`,`mvp2_merit`,`first_win_player1_id`,`first_win_player2_id`,`first_win_at_ms`,`updated_ms` FROM `" + guildWarWeeklyProgressTable + "` WHERE `guild_id` = ? AND `week_key` = ?"
	if forUpdate {
		q += " FOR UPDATE"
	}
	rec := &pb.GuildWarWeeklyProgressRecord{GuildId: guildID, WeekKey: weekKey}
	err := tx.QueryRowContext(ctx, q, guildID, weekKey).Scan(&rec.GuildMerit, &rec.DividendPoolCount,
		&rec.Mvp1PlayerId, &rec.Mvp1Merit, &rec.Mvp2PlayerId, &rec.Mvp2Merit,
		&rec.FirstWinPlayer1Id, &rec.FirstWinPlayer2Id, &rec.FirstWinAtMs, &rec.UpdatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, nil
	}
	return rec, err
}

func saveWeeklyProgressTx(ctx context.Context, tx *sql.Tx, rec *pb.GuildWarWeeklyProgressRecord) error {
	_, err := tx.ExecContext(ctx,
		"UPDATE `"+guildWarWeeklyProgressTable+"` SET `guild_merit`=?,`dividend_pool_count`=?,`mvp1_player_id`=?,`mvp1_merit`=?,`mvp2_player_id`=?,`mvp2_merit`=?,`first_win_player1_id`=?,`first_win_player2_id`=?,`first_win_at_ms`=?,`updated_ms`=? WHERE `guild_id`=? AND `week_key`=?",
		rec.GuildMerit, rec.DividendPoolCount, rec.Mvp1PlayerId, rec.Mvp1Merit, rec.Mvp2PlayerId, rec.Mvp2Merit,
		rec.FirstWinPlayer1Id, rec.FirstWinPlayer2Id, rec.FirstWinAtMs, rec.UpdatedMs, rec.GuildId, rec.WeekKey)
	return err
}

// updateWeeklyMvpTx 按某人的本周战功改本帮本周功臣榜前两名:普通读整行、改两个名次、整行写回。
// 调用方必须已在本事务里锁住这一行(SettleWarBattle 第 5 步对两方帮都锁):没锁住的话写回的是旧值,会盖掉并发事务对
// 帮会战功、分红池的修改。
func updateWeeklyMvpTx(ctx context.Context, tx *sql.Tx, guildID uint64, weekKey uint32, playerID, merit, nowMs uint64) error {
	prog, err := loadWeeklyProgressTx(ctx, tx, guildID, weekKey, false)
	if err != nil {
		return err
	}
	if playerID == prog.Mvp1PlayerId {
		prog.Mvp1Merit = merit
	} else if playerID == prog.Mvp2PlayerId {
		prog.Mvp2Merit = merit
		if prog.Mvp2Merit > prog.Mvp1Merit {
			prog.Mvp1PlayerId, prog.Mvp2PlayerId = prog.Mvp2PlayerId, prog.Mvp1PlayerId
			prog.Mvp1Merit, prog.Mvp2Merit = prog.Mvp2Merit, prog.Mvp1Merit
		}
	} else if merit > prog.Mvp1Merit {
		prog.Mvp2PlayerId, prog.Mvp2Merit = prog.Mvp1PlayerId, prog.Mvp1Merit
		prog.Mvp1PlayerId, prog.Mvp1Merit = playerID, merit
	} else if merit > prog.Mvp2Merit {
		prog.Mvp2PlayerId, prog.Mvp2Merit = playerID, merit
	} else {
		return nil
	}
	prog.UpdatedMs = nowMs
	return saveWeeklyProgressTx(ctx, tx, prog)
}

func estimatePendingDividendSharesTx(ctx context.Context, tx *sql.Tx, zoneID uint32, guildID uint64, weekKey, intervalSec, capShares uint32, nowMs uint64) uint32 {
	if intervalSec == 0 || guildID == 0 {
		return 0
	}
	var lastDiv uint64
	var divWeek, weeklyCnt uint32
	err := tx.QueryRowContext(ctx,
		"SELECT `last_dividend_at_ms`,`dividend_week_key`,`weekly_dividend_count` FROM `"+guildWarLeylineTable+"` WHERE `zone_id` = ? AND `owner_guild_id` = ? LIMIT 1",
		zoneID, guildID).Scan(&lastDiv, &divWeek, &weeklyCnt)
	if err != nil {
		return 0
	}
	if divWeek != weekKey {
		weeklyCnt = 0
	}
	if weeklyCnt >= capShares || lastDiv == 0 || nowMs <= lastDiv {
		return 0
	}
	elapsed := uint32((nowMs - lastDiv) / (uint64(intervalSec) * 1000))
	if weeklyCnt+elapsed > capShares {
		elapsed = capShares - weeklyCnt
	}
	return elapsed
}

func accrueGuildDividendTx(ctx context.Context, tx *sql.Tx, zoneID uint32, guildID uint64, weekKey, intervalSec, capShares uint32, nowMs uint64) (uint32, error) {
	if intervalSec == 0 || guildID == 0 {
		return 0, nil
	}
	var leylineID uint32
	var lastDiv uint64
	var divWeek, weeklyCnt uint32
	err := tx.QueryRowContext(ctx,
		"SELECT `leyline_id`,`last_dividend_at_ms`,`dividend_week_key`,`weekly_dividend_count` FROM `"+guildWarLeylineTable+"` WHERE `zone_id` = ? AND `owner_guild_id` = ? LIMIT 1 FOR UPDATE",
		zoneID, guildID).Scan(&leylineID, &lastDiv, &divWeek, &weeklyCnt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if divWeek != weekKey {
		divWeek = weekKey
		weeklyCnt = 0
	}
	stepMs := uint64(intervalSec) * 1000
	if lastDiv == 0 {
		lastDiv = nowMs
	}
	if nowMs <= lastDiv || weeklyCnt >= capShares {
		return 0, nil
	}
	elapsed := uint32((nowMs - lastDiv) / stepMs)
	if elapsed == 0 {
		return 0, nil
	}
	if weeklyCnt+elapsed > capShares {
		elapsed = capShares - weeklyCnt
	}
	nextLast := lastDiv + uint64(elapsed)*stepMs
	weeklyCnt += elapsed
	if _, err := tx.ExecContext(ctx,
		"UPDATE `"+guildWarLeylineTable+"` SET `last_dividend_at_ms`=?,`dividend_week_key`=?,`weekly_dividend_count`=?,`updated_ms`=? WHERE `zone_id`=? AND `leyline_id`=?",
		nextLast, divWeek, weeklyCnt, nowMs, zoneID, leylineID); err != nil {
		return 0, err
	}
	return elapsed, nil
}

// loadBountyTx 在事务里按主键读一张追杀令。forUpdate=true 是写前的完整主键点锁(锁序位置 17,TiDB 走 Point_Get);
// false 是结算定计划用的普通读(不加锁,结论在锁序末尾由点锁复核)。
func loadBountyTx(ctx context.Context, tx *sql.Tx, bountyID uint64, forUpdate bool) (*pb.GuildWarBountyRecord, error) {
	q := "SELECT " + guildWarBountyColumns + " FROM `" + guildWarBountyTable + "` WHERE `bounty_id` = ?"
	if forUpdate {
		q += " FOR UPDATE"
	}
	return scanBountyRow(tx.QueryRowContext(ctx, q, bountyID).Scan)
}

func scanBounties(rows *sql.Rows) ([]*pb.GuildWarBountyRecord, error) {
	var out []*pb.GuildWarBountyRecord
	for rows.Next() {
		rec, err := scanBountyRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// lockZoneLeylinesTx 按 leyline_id 升序逐行点锁本区全部灵脉(锁序位置 13;完整主键等值 + FOR UPDATE,不做范围锁),
// 返回锁到的行(行由 EnsureZoneLeylines 预建,缺行就不在结果里)。所有结算者同序取锁,彼此只会排队、不会成环。
func lockZoneLeylinesTx(ctx context.Context, tx *sql.Tx, zoneID uint32) ([]*pb.GuildWarLeylineRecord, error) {
	out := make([]*pb.GuildWarLeylineRecord, 0, len(war.AllLeylines))
	for _, meta := range war.AllLeylines { // AllLeylines 按 ID 升序
		rec := &pb.GuildWarLeylineRecord{}
		err := tx.QueryRowContext(ctx,
			"SELECT `zone_id`,`leyline_id`,`owner_guild_id`,`banner_hp`,`shield_until_ms`,`captured_at_ms`,`last_dividend_at_ms`,`dividend_week_key`,`weekly_dividend_count`,`last_siege_alert_ms`,`updated_ms` FROM `"+guildWarLeylineTable+"` WHERE `zone_id` = ? AND `leyline_id` = ? FOR UPDATE",
			zoneID, meta.ID).Scan(&rec.ZoneId, &rec.LeylineId, &rec.OwnerGuildId, &rec.BannerHp, &rec.ShieldUntilMs,
			&rec.CapturedAtMs, &rec.LastDividendAtMs, &rec.DividendWeekKey, &rec.WeeklyDividendCount,
			&rec.LastSiegeAlertMs, &rec.UpdatedMs)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("lock leyline zone=%d id=%d: %w", zoneID, meta.ID, err)
		}
		out = append(out, rec)
	}
	return out, nil
}

// readBountyPayoutCountTx 普通读某人某游戏日已领的追杀 / 撕单赏金次数(完整主键等值;没有计数行 = 0)。
// 只给结算定计划用;真正占次数的是持着 seq 行之后的 upsertCounterWithLimit。
func readBountyPayoutCountTx(ctx context.Context, tx *sql.Tx, playerID uint64, dayKey uint32) (uint32, error) {
	var used uint32
	err := tx.QueryRowContext(ctx,
		"SELECT `used_count` FROM `guild_daily_counter` WHERE `player_id` = ? AND `counter_kind` = ? AND `ref_id` = ? AND `period_key` = ?",
		playerID, int32(pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT), bountyPayoutCounterRefID, dayKey).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return used, err
}

// markRivalryTx 给两帮的宿敌行加交手次数或记互挂追杀。一对帮会只有一行,记最近交手那一周:这次是新的一周,计数从头来过;
// 这次还是上一周(跨周时刻提交得晚的事务),整笔不算,不能把新一周的计数盖回去。
// week_key 要最后赋值:前面两列按它的旧值判是不是换了周,MySQL 从左到右赋值,先改了它后面读到的就是新值。
func markRivalryTx(ctx context.Context, tx *sql.Tx, g1, g2 uint64, weekKey uint32, addClash uint32, bountyMark bool, nowMs uint64) error {
	low, high := g1, g2
	if low > high {
		low, high = high, low
	}
	bm := uint32(0)
	if bountyMark {
		bm = 1
	}
	_, err := tx.ExecContext(ctx,
		"INSERT INTO `"+guildWarRivalryTable+"` (`guild_id_low`,`guild_id_high`,`week_key`,`clash_count`,`bounty_marked`,`updated_ms`) VALUES (?,?,?,?,?,?) ON DUPLICATE KEY UPDATE "+
			"`clash_count` = CASE WHEN `week_key` = VALUES(`week_key`) THEN `clash_count` + VALUES(`clash_count`) WHEN `week_key` < VALUES(`week_key`) THEN VALUES(`clash_count`) ELSE `clash_count` END, "+
			"`bounty_marked` = CASE WHEN `week_key` = VALUES(`week_key`) THEN GREATEST(`bounty_marked`, VALUES(`bounty_marked`)) WHEN `week_key` < VALUES(`week_key`) THEN VALUES(`bounty_marked`) ELSE `bounty_marked` END, "+
			"`updated_ms` = VALUES(`updated_ms`), `week_key` = GREATEST(`week_key`, VALUES(`week_key`))",
		low, high, weekKey, addClash, bm, nowMs)
	return err
}

// ── 帮战 V2.5 · 宿敌约战战书仓储（锁序 22: guild_war_feud，独立短事务，绝不回头锁旧表）──
//
// 一封战书的两帮各在 issuer_guild_id、target_guild_id 一列,各有一条 (帮会, status, created_at_ms) 索引。按「本帮发的或发给本帮的」查,
// 都是两边各查一次再合起来:写成一条 OR 就两条索引都用不上。一个帮同时至多一封没结束的战书(IssueFeud),每边最多读一两行。

const guildWarFeudColumns = "`feud_id`,`zone_id`,`issuer_guild_id`,`issuer_guild_name`,`target_guild_id`,`target_guild_name`,`status`,`issuer_wins`,`target_wins`,`issuer_merit`,`target_merit`,`created_at_ms`,`accept_deadline_ms`,`started_at_ms`,`ends_at_ms`,`winner_guild_id`,`updated_ms`"

func scanFeudRow(scan func(dest ...any) error) (*pb.GuildWarFeudRecord, error) {
	rec := &pb.GuildWarFeudRecord{}
	err := scan(&rec.FeudId, &rec.ZoneId, &rec.IssuerGuildId, &rec.IssuerGuildName,
		&rec.TargetGuildId, &rec.TargetGuildName, &rec.Status, &rec.IssuerWins, &rec.TargetWins,
		&rec.IssuerMerit, &rec.TargetMerit, &rec.CreatedAtMs, &rec.AcceptDeadlineMs,
		&rec.StartedAtMs, &rec.EndsAtMs, &rec.WinnerGuildId, &rec.UpdatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rec, err
}

// GetActiveOrPendingFeud 返回本帮当前待应答或激战中的约战战书，并惰性收口已超时的战书。
// 到点后、结算宽限(war.FeudSettleAtMs)内的约战还没收官,照实按进行中返回;展示与发新战书的冷却由调用方按 ends_at 判断。
func (r *WarRepo) GetActiveOrPendingFeud(ctx context.Context, guildID uint64, nowMs uint64) (*pb.GuildWarFeudRecord, *pb.GuildWarFeudRecord, error) {
	row := r.db.QueryRowContext(ctx,
		"(SELECT "+guildWarFeudColumns+" FROM `"+guildWarFeudTable+"` WHERE `issuer_guild_id`=? AND `status` IN (1,2))"+
			" UNION ALL (SELECT "+guildWarFeudColumns+" FROM `"+guildWarFeudTable+"` WHERE `target_guild_id`=? AND `status` IN (1,2))"+
			" ORDER BY `created_at_ms` DESC LIMIT 1",
		guildID, guildID)
	rec, err := scanFeudRow(row.Scan)
	if err != nil || rec == nil {
		return nil, nil, err
	}
	if rec.GetStatus() == uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_PENDING) && rec.GetAcceptDeadlineMs() > 0 && nowMs >= rec.GetAcceptDeadlineMs() {
		_, _ = r.db.ExecContext(ctx,
			"UPDATE `"+guildWarFeudTable+"` SET `status`=?,`updated_ms`=? WHERE `feud_id`=? AND `status`=1",
			uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_EXPIRED), nowMs, rec.GetFeudId())
		return nil, nil, nil
	}
	if rec.GetStatus() == uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE) && rec.GetEndsAtMs() > 0 && nowMs >= rec.GetEndsAtMs() {
		if nowMs < war.FeudSettleAtMs(rec.GetEndsAtMs()) {
			// 已到点、还在结算宽限内:先不收官 —— 约战结束前打完、结果还在路上的对局仍要计分。
			return rec, nil, nil
		}
		// 胜方按这次普通读到的比分定;条件里带上这份比分,读后有帮战结算计入了比分(结算事务锁约战行)就不收官,下次读再收,
		// 不会漏算收官前最后几局。
		winner := war.ResolveFeudWinner(rec.GetIssuerGuildId(), rec.GetTargetGuildId(), rec.GetIssuerWins(), rec.GetTargetWins(), rec.GetIssuerMerit(), rec.GetTargetMerit())
		res, uErr := r.db.ExecContext(ctx,
			"UPDATE `"+guildWarFeudTable+"` SET `status`=?,`winner_guild_id`=?,`updated_ms`=? WHERE `feud_id`=? AND `status`=2 AND `issuer_wins`=? AND `target_wins`=? AND `issuer_merit`=? AND `target_merit`=?",
			uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_FINISHED), winner, nowMs, rec.GetFeudId(),
			rec.GetIssuerWins(), rec.GetTargetWins(), rec.GetIssuerMerit(), rec.GetTargetMerit())
		if uErr == nil {
			if aff, _ := res.RowsAffected(); aff > 0 {
				rec.Status = uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_FINISHED)
				rec.WinnerGuildId = winner
				rec.UpdatedMs = nowMs
				return nil, rec, nil
			}
		}
		return nil, nil, nil
	}
	return rec, nil, nil
}

// GetLastFinishedFeud 返回本帮最近一场打完的约战。上一封没结束发不了下一封,所以按发出时刻排和按打完时刻排是同一个次序。
func (r *WarRepo) GetLastFinishedFeud(ctx context.Context, guildID uint64) (*pb.GuildWarFeudRecord, error) {
	row := r.db.QueryRowContext(ctx,
		"(SELECT "+guildWarFeudColumns+" FROM `"+guildWarFeudTable+"` WHERE `issuer_guild_id`=? AND `status`=3 ORDER BY `created_at_ms` DESC LIMIT 1)"+
			" UNION ALL (SELECT "+guildWarFeudColumns+" FROM `"+guildWarFeudTable+"` WHERE `target_guild_id`=? AND `status`=3 ORDER BY `created_at_ms` DESC LIMIT 1)"+
			" ORDER BY `created_at_ms` DESC LIMIT 1",
		guildID, guildID)
	return scanFeudRow(row.Scan)
}

// FeudCooldownEndsAt 返回本帮下一次可以发战书的时刻;不在冷却里返回 0。被拒绝、没人应的战书不占冷却。
// 只看冷却窗里发出的,不翻本帮历来发过的战书。
func (r *WarRepo) FeudCooldownEndsAt(ctx context.Context, issuerGuildID uint64, cooldownSec uint32, nowMs uint64) (uint64, error) {
	return feudCooldownEndsAt(ctx, r.db, issuerGuildID, cooldownSec, nowMs)
}

func feudCooldownEndsAt(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, issuerGuildID uint64, cooldownSec uint32, nowMs uint64) (uint64, error) {
	cooldownMs := uint64(cooldownSec) * 1000
	var lastIssued uint64
	if err := q.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(`created_at_ms`), 0) FROM `"+guildWarFeudTable+"` WHERE `issuer_guild_id`=? AND `status` IN (1,2,3) AND `created_at_ms`>?",
		issuerGuildID, nowMs-min(nowMs, cooldownMs)).Scan(&lastIssued); err != nil || lastIssued == 0 {
		return 0, err
	}
	return lastIssued + cooldownMs, nil
}

// IssueFeud 发一封约战战书。一个帮同时至多一封待应答或进行中的战书:战书还没写进去时没有行可锁,所以先按帮会号升序锁住两帮的
// 帮会行(锁序位置 1)再查,同时发来的战书在帮会行上排队,后到的查得到先提交的那一封。
// 错误语义:ErrGuildGone(两帮之一刚解散)/ ErrWarFeudAlreadyActive / ErrWarFeudCooldown / ErrWriteConflict。
func (r *WarRepo) IssueFeud(ctx context.Context, rec *pb.GuildWarFeudRecord, cooldownSec uint32, nowMs uint64) (*pb.GuildWarFeudRecord, error) {
	issuer, target := rec.GetIssuerGuildId(), rec.GetTargetGuildId()
	if _, _, err := r.GetActiveOrPendingFeud(ctx, issuer, nowMs); err != nil {
		return nil, err
	}
	if _, _, err := r.GetActiveOrPendingFeud(ctx, target, nowMs); err != nil {
		return nil, err
	}
	err := r.guilds.inTx(ctx, "war_feud_issue", func(ctx context.Context, tx *sql.Tx) error {
		for _, guildID := range []uint64{min(issuer, target), max(issuer, target)} {
			if _, err := lockGuildRow(ctx, tx, guildID); err != nil {
				return err
			}
		}
		var unfinished uint64
		err := tx.QueryRowContext(ctx,
			"(SELECT `feud_id` FROM `"+guildWarFeudTable+"` WHERE `issuer_guild_id` IN (?,?) AND `status` IN (1,2))"+
				" UNION ALL (SELECT `feud_id` FROM `"+guildWarFeudTable+"` WHERE `target_guild_id` IN (?,?) AND `status` IN (1,2)) LIMIT 1",
			issuer, target, issuer, target).Scan(&unfinished)
		if err == nil {
			return ErrWarFeudAlreadyActive
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		cooldownEndsAt, err := feudCooldownEndsAt(ctx, tx, issuer, cooldownSec, nowMs)
		if err != nil {
			return err
		}
		if cooldownEndsAt > 0 {
			return ErrWarFeudCooldown
		}
		_, err = tx.ExecContext(ctx,
			"INSERT INTO `"+guildWarFeudTable+"` (`feud_id`,`zone_id`,`issuer_guild_id`,`issuer_guild_name`,`target_guild_id`,`target_guild_name`,`status`,`issuer_wins`,`target_wins`,`issuer_merit`,`target_merit`,`created_at_ms`,`accept_deadline_ms`,`started_at_ms`,`ends_at_ms`,`winner_guild_id`,`updated_ms`) VALUES (?,?,?,?,?,?,1,0,0,0,0,?,?,0,0,0,?)",
			rec.GetFeudId(), rec.GetZoneId(), issuer, rec.GetIssuerGuildName(),
			target, rec.GetTargetGuildName(), rec.GetCreatedAtMs(), rec.GetAcceptDeadlineMs(), nowMs)
		return err
	})
	if err != nil {
		return nil, err
	}
	rec.Status = uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_PENDING)
	rec.UpdatedMs = nowMs
	return rec, nil
}

func (r *WarRepo) RespondFeud(ctx context.Context, feudID, responderGuildID uint64, accept bool, durationSec uint32, nowMs uint64) (*pb.GuildWarFeudRecord, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx,
		"SELECT "+guildWarFeudColumns+" FROM `"+guildWarFeudTable+"` WHERE `feud_id`=? FOR UPDATE",
		feudID)
	rec, err := scanFeudRow(row.Scan)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.GetStatus() != uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_PENDING) {
		return nil, ErrWarFeudNotFound
	}
	if rec.GetAcceptDeadlineMs() > 0 && nowMs >= rec.GetAcceptDeadlineMs() {
		_, _ = tx.ExecContext(ctx, "UPDATE `"+guildWarFeudTable+"` SET `status`=?,`updated_ms`=? WHERE `feud_id`=?",
			uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_EXPIRED), nowMs, feudID)
		_ = tx.Commit()
		return nil, ErrWarFeudNotFound
	}
	if accept {
		if responderGuildID != rec.GetTargetGuildId() {
			return nil, ErrWarFeudNotFound
		}
		endsAt := nowMs + uint64(durationSec)*1000
		if _, err := tx.ExecContext(ctx,
			"UPDATE `"+guildWarFeudTable+"` SET `status`=?,`started_at_ms`=?,`ends_at_ms`=?,`updated_ms`=? WHERE `feud_id`=?",
			uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE), nowMs, endsAt, nowMs, feudID); err != nil {
			return nil, err
		}
		rec.Status = uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE)
		rec.StartedAtMs = nowMs
		rec.EndsAtMs = endsAt
		rec.UpdatedMs = nowMs
	} else {
		if responderGuildID != rec.GetTargetGuildId() && responderGuildID != rec.GetIssuerGuildId() {
			return nil, ErrWarFeudNotFound
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE `"+guildWarFeudTable+"` SET `status`=?,`updated_ms`=? WHERE `feud_id`=?",
			uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_DECLINED), nowMs, feudID); err != nil {
			return nil, err
		}
		rec.Status = uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_DECLINED)
		rec.UpdatedMs = nowMs
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rec, nil
}

// GetActiveFeudBetween 查询两帮当前是否处于 2 小时宿敌约战激战窗口内。
func (r *WarRepo) GetActiveFeudBetween(ctx context.Context, g1, g2 uint64, nowMs uint64) (*pb.GuildWarFeudRecord, error) {
	if g1 == 0 || g2 == 0 || g1 == g2 {
		return nil, nil
	}
	row := r.db.QueryRowContext(ctx,
		"(SELECT "+guildWarFeudColumns+" FROM `"+guildWarFeudTable+"` WHERE `issuer_guild_id`=? AND `status`=2 AND `target_guild_id`=?)"+
			" UNION ALL (SELECT "+guildWarFeudColumns+" FROM `"+guildWarFeudTable+"` WHERE `issuer_guild_id`=? AND `status`=2 AND `target_guild_id`=?) LIMIT 1",
		g1, g2, g2, g1)
	rec, err := scanFeudRow(row.Scan)
	if err != nil || rec == nil {
		return nil, err
	}
	if rec.GetEndsAtMs() > 0 && nowMs >= rec.GetEndsAtMs() {
		return nil, nil
	}
	return rec, nil
}

// recordFeudBattleTx 在帮战结算事务里(第 9b 步)计入一场宿敌约战:锁住约战行,复核它仍在进行(进行中、本局结束时刻没过约战结束时刻、
// 交战的正是约战两帮),然后加比分与两方战功。复核不过回 ErrWarSettleStale:结算按「约战进行中」给了 +25% 与免递减,约战已收官
// 就该整笔重算成非约战局。约战到点收官不在这里(本局结束一定早于约战结束),由 GetActiveOrPendingFeud 过了结算宽限
// (war.FeudSettleGraceSec)再惰性收口;宽限过后才到的对局查不到进行中的约战,按非约战局结算。
func recordFeudBattleTx(ctx context.Context, tx *sql.Tx, feudID, atkGuildID, defGuildID uint64, atkWon, defWon bool, atkMerit, defMerit, nowMs uint64) error {
	row := tx.QueryRowContext(ctx,
		"SELECT "+guildWarFeudColumns+" FROM `"+guildWarFeudTable+"` WHERE `feud_id`=? FOR UPDATE",
		feudID)
	rec, err := scanFeudRow(row.Scan)
	if err != nil {
		return err
	}
	if rec == nil || rec.GetStatus() != uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE) ||
		(rec.GetEndsAtMs() > 0 && nowMs >= rec.GetEndsAtMs()) {
		return ErrWarSettleStale
	}
	switch {
	case atkGuildID == rec.GetIssuerGuildId() && defGuildID == rec.GetTargetGuildId():
		if atkWon {
			rec.IssuerWins++
		} else if defWon {
			rec.TargetWins++
		}
		rec.IssuerMerit += atkMerit
		rec.TargetMerit += defMerit
	case atkGuildID == rec.GetTargetGuildId() && defGuildID == rec.GetIssuerGuildId():
		if atkWon {
			rec.TargetWins++
		} else if defWon {
			rec.IssuerWins++
		}
		rec.TargetMerit += atkMerit
		rec.IssuerMerit += defMerit
	default:
		return fmt.Errorf("war settle: feud %d is not between guilds %d and %d", feudID, atkGuildID, defGuildID)
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE `"+guildWarFeudTable+"` SET `issuer_wins`=?,`target_wins`=?,`issuer_merit`=?,`target_merit`=?,`updated_ms`=? WHERE `feud_id`=?",
		rec.GetIssuerWins(), rec.GetTargetWins(), rec.GetIssuerMerit(), rec.GetTargetMerit(), nowMs, feudID); err != nil {
		return err
	}
	return nil
}
