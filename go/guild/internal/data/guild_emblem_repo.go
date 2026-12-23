package data

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"guild/internal/constants"
	assetpb "proto/common/asset"
	rollbackpb "proto/common/rollback"
	pb "proto/guild"
	"shared/assetop"
)

const (
	opGuildEmblemEquip  = "emblem_equip"
	opGuildEmblemUnlock = "emblem_unlock"

	// sqlPendingEmblemUnlock 查本帮这枚徽记有没有在途的买断指令。走 idx_guild_asset_op_1(guild_id, op_id),
	// 一个帮的指令行有限(终态行过保留期就清),买断又是帮主才做的低频操作。
	// **有意读全部分区**(表按 player_id 分区,2026-12-18):在途单绑定的是帮会,下单的帮主可能已经交接并退帮,不能按玩家收窄。
	sqlPendingEmblemUnlock = "SELECT `op_id` FROM " + guildAssetOpTable +
		" WHERE `guild_id` = ? AND `kind` = ? AND `ref_id` = ? AND `status` = ? LIMIT 1"

	// sqlSelectEmblemUnlockAccelerateCandidates 是解散时提前截止的候选读:本帮全部还能中止的在途买断,不分哪一枚徽记,
	// 也不分是谁下的单。**不带任何锁定子句**(理由同 economy_repo.go 的 sqlSelectAccelerateCandidates*:候选读加锁就成了
	// "经二级索引先锁二级项",与终结路径的主键 CAS 在同一行上反序);同样走 idx_guild_asset_op_1(guild_id, op_id)。
	// 回完整主键,给随后的点锁、点改定位。**有意读全部分区**:理由同上一条,只在解散事务里跑一次。
	sqlSelectEmblemUnlockAccelerateCandidates = "SELECT `op_id`, `player_id` FROM " + guildAssetOpTable +
		" WHERE `guild_id` = ? AND `kind` = ? AND `status` = ? AND `deadline_ms` > ? ORDER BY `op_id`"
)

// EquipGuildEmblem 仅帮主可切换帮会徽记（0=默认免费，1..6=须已在本帮 unlocked_emblem_bits 中解锁）。
func (r *GuildRepo) EquipGuildEmblem(ctx context.Context, guildID, leaderID uint64, emblemID uint32) (*GuildData, error) {
	if emblemID > constants.MaxGuildEmblemID {
		return nil, ErrGuildEmblemNotUnlocked
	}
	var out *GuildData
	err := r.inTx(withRoleTargets(ctx, leaderID), opGuildEmblemEquip, func(ctx context.Context, tx *sql.Tx) error {
		var (
			curLeader uint64
			bits      uint64
		)
		err := tx.QueryRowContext(ctx,
			`SELECT leader_id, unlocked_emblem_bits FROM guild WHERE guild_id = ? FOR UPDATE`,
			guildID).Scan(&curLeader, &bits)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrGuildGone
		}
		if err != nil {
			return fmt.Errorf("lock guild %d for emblem equip: %w", guildID, err)
		}
		var role uint32
		err = tx.QueryRowContext(ctx, sqlLockMemberRole, guildID, leaderID).Scan(&role)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotGuildMember
		}
		if err != nil {
			return fmt.Errorf("lock emblem operator %d in guild %d: %w", leaderID, guildID, err)
		}
		if curLeader != leaderID || constants.Rank(role) != constants.RankLeader {
			return ErrRankTooLow
		}
		if emblemID != 0 {
			bit := uint64(1) << (emblemID - 1)
			if (bits & bit) == 0 {
				return ErrGuildEmblemNotUnlocked
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE guild SET emblem_skin_id = ? WHERE guild_id = ?`,
			emblemID, guildID); err != nil {
			return fmt.Errorf("update guild %d emblem_skin_id: %w", guildID, err)
		}
		loaded, err := loadGuild(ctx, tx, guildID)
		if err != nil {
			return err
		}
		out = loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.invalidateGuildCache(ctx, guildID)
	return out, nil
}

// emblemUnlockPendingTx 报告本帮这枚徽记是否已有一笔买断在途。调用方必须已在 tx 里锁住 guild 行。
//
// 为什么要拦:解锁位在灵石扣款到账(APPLIED)时才置上(applyCounterparty),预留时只看解锁位的话,第一笔还没有结局时
// 再下一单 —— 换了 client_request_id 的重复点击、扣款卡在途时重试、交接帮主后新帮主再买 —— 两笔都会扣到真实灵石,
// 位图却只置一次,第二笔白扣,而且没有任何退回路径(数据覆写审计 r2 第 5 轮)。
//
// 为什么普通读就够(与 assetop.AllocateSeq 读未决行同一套理由,事务是 READ COMMITTED):
//  1. 买断预留都先在 guild 行上 FOR UPDATE,同一个帮的预留彼此串行;
//  2. 买断的 PENDING 行只由持有 guild 行锁的预留事务插入,前一笔提交之前后一笔连 guild 行都拿不到;
//  3. RC 下每条语句各取新快照,这条读发生在拿到 guild 行锁之后,前一笔已提交的 PENDING 行一定看得见;
//  4. 到账的终结先锁 guild 行、再改指令状态并置解锁位(lockCounterparty / applyCounterparty),同一事务提交,
//     所以看不到「指令已离开 PENDING 而解锁位还没置上」的中间态;没扣成的终结只会让这里读到的集合偏大,多拒不多放。
//
// 不对指令行加锁:加锁读经二级索引取锁,与终结路径的主键 CAS 在同一行上反序(assetop/seq.go 文件头记过的那个环)。
func emblemUnlockPendingTx(ctx context.Context, tx *sql.Tx, guildID uint64, emblemID uint32) (bool, error) {
	var opID uint64
	err := tx.QueryRowContext(ctx, sqlPendingEmblemUnlock, guildID,
		int32(pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_UNLOCK), emblemID,
		int32(pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING)).Scan(&opID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check pending emblem unlock (guild=%d emblem=%d): %w", guildID, emblemID, err)
	}
	return true, nil
}

// selectEmblemUnlockAccelerateCandidates 普通读本帮还能中止的在途买断的主键(op_id 升序)。只给解散事务用
// (economy_repo.go 的 accelerateDeadlinesOnDisband);调用方必须已在 tx 里锁住 guild 行 —— 候选集完整靠的就是它:
// 买断的 PENDING 行只由持有同一把 guild 行锁的预留事务插入,候选读发生在拿到锁之后,READ COMMITTED 下看得见此前已提交的全部行。
func selectEmblemUnlockAccelerateCandidates(ctx context.Context, tx *sql.Tx, guildID, now uint64) ([]assetop.OpKey, error) {
	keys, err := scanOpKeys(ctx, tx, sqlSelectEmblemUnlockAccelerateCandidates, guildID,
		int32(pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_UNLOCK), PendingStatus(), now)
	if err != nil {
		return nil, fmt.Errorf("select pending emblem unlocks of guild %d: %w", guildID, err)
	}
	return keys, nil
}

// EmblemUnlockReserve 帮主个人真实灵石买断帮会定制徽记的预留事务入参。
type EmblemUnlockReserve struct {
	OpID            uint64
	PlayerID        uint64
	GuildID         uint64
	EmblemID        uint32
	DeadlineMs      uint64
	LeaseUntilMs    uint64
	LeaseToken      uint64
	NowMs           uint64
	Payload         []byte
	ClientRequestID uint64
}

// ReserveGuildEmblemUnlock 帮主个人真实灵石买断定制徽记预留（GUILD_DEBIT 流，绝不扣帮会资金）。
// 锁序严格沿用 guild → guild_member → guild_player_op_seq → guild_asset_op → guild_client_request。
func (r *EconomyRepo) ReserveGuildEmblemUnlock(ctx context.Context, in EmblemUnlockReserve) (Reserved, error) {
	if in.OpID == 0 || in.PlayerID == 0 || in.GuildID == 0 || in.EmblemID == 0 || in.EmblemID > constants.MaxGuildEmblemID || len(in.Payload) == 0 {
		return Reserved{}, fmt.Errorf("invalid emblem unlock reserve input")
	}
	const stream = assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_DEBIT
	bit := uint64(1) << (in.EmblemID - 1)
	var out Reserved
	err := r.guilds.inTx(withRoleTargets(ctx, in.PlayerID), opGuildEmblemUnlock, func(ctx context.Context, tx *sql.Tx) error {
		var (
			curLeader uint64
			bits      uint64
		)
		err := tx.QueryRowContext(ctx,
			`SELECT leader_id, unlocked_emblem_bits FROM guild WHERE guild_id = ? FOR UPDATE`,
			in.GuildID).Scan(&curLeader, &bits)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrGuildGone
		}
		if err != nil {
			return fmt.Errorf("lock guild %d for emblem unlock: %w", in.GuildID, err)
		}
		var role uint32
		err = tx.QueryRowContext(ctx, sqlLockMemberRole, in.GuildID, in.PlayerID).Scan(&role)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotGuildMember
		}
		if err != nil {
			return fmt.Errorf("lock emblem buyer %d in guild %d: %w", in.PlayerID, in.GuildID, err)
		}
		if curLeader != in.PlayerID || constants.Rank(role) != constants.RankLeader {
			return ErrRankTooLow
		}
		if err := checkClientRequestTx(ctx, tx, in.PlayerID, in.ClientRequestID); err != nil {
			return err
		}
		if (bits & bit) != 0 {
			return ErrGuildEmblemAlreadyUnlocked
		}
		pending, err := emblemUnlockPendingTx(ctx, tx, in.GuildID, in.EmblemID)
		if err != nil {
			return err
		}
		if pending {
			return ErrGuildEmblemUnlockPending
		}
		if err := ensureSeqRowTx(ctx, tx, in.PlayerID, stream, in.NowMs); err != nil {
			return err
		}
		alloc, err := assetop.AllocateSeq(ctx, tx, r.seq, in.PlayerID, stream, assetop.DefaultLimits, in.NowMs)
		if err != nil {
			return err
		}
		if err := insertAssetOp(ctx, tx, &pb.GuildAssetOpRecord{
			OpId:          in.OpID,
			PlayerId:      in.PlayerID,
			Stream:        uint32(stream),
			Seq:           alloc.Seq,
			GuildId:       in.GuildID,
			Kind:          pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_UNLOCK,
			Status:        pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING,
			NextAttemptMs: in.LeaseUntilMs,
			DeadlineMs:    in.DeadlineMs,
			Payload:       in.Payload,
			RefId:         in.EmblemID,
			RefCount:      1,
			CreatedMs:     in.NowMs,
			UpdatedMs:     in.NowMs,
			LeaseUntilMs:  in.LeaseUntilMs,
			LeaseToken:    in.LeaseToken,
			TxType:        uint32(rollbackpb.TransactionType_TX_GUILD_EMBLEM_UNLOCK),
			StreamEpoch:   alloc.Epoch,
		}); err != nil {
			return err
		}
		if err := insertClientRequestTx(ctx, tx, in.PlayerID, in.ClientRequestID, in.OpID, in.NowMs); err != nil {
			return err
		}
		out = Reserved{Seq: alloc.Seq, StreamEpoch: alloc.Epoch}
		return nil
	})
	if err != nil {
		return Reserved{}, err
	}
	return out, nil
}
