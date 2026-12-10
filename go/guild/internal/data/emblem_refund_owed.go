package data

// 帮徽买断的待退款行 guild_emblem_refund_owed(2026-12-07,数据覆写审计 r2 第 5 轮复核;设计见
// docs/design/fair-monetization-v2-asset-seams.md §1.4)。
//
// 帮主用个人真实灵石买断帮徽。扣款到账时帮会已解散(或指令行的徽记编号无效):灵石已扣,徽记无处可置。
// 终结事务(GuildAssetStore.terminate)在买断指令 CAS 成 APPLIED 之后,同一事务插本表一行(insertEmblemRefundOwedTx):
// 欠款与指令离开 PENDING 同一次提交,进程在提交之后、打日志之前崩溃也丢不了。转换(ConvertEmblemRefundOwed)
// 把它变成一条 GUILD_CREDIT 退款指令,经资产通道恰好一次把原扣款包退回下单人。
//
// 为什么不在终结事务里直接插退款指令:插指令要先给下单人的 GUILD_CREDIT 流分 seq(锁 Q),终结事务此时已持 op 行(O),
// Q 在全序里排在 O 之前,反着取会成环;指令号要在事务外向发号器申请,事务里不调 RPC。所以先记账、后转换,
// 与帮战待入账行(war_credit_owed.go)同一套写法。区别只有一处:那边的指令号是结算事务前预发、存在行里的;
// 这里终结之前不知道要不要退,退款指令号由转换在事务外现发,幂等键是本行的主键(买断指令号)——
// 转换在持着他的护栏副本之后普通读到本行还在才插指令,插完同一事务点删本行,同一笔买断因此至多退一次。
//
// 锁序:护栏副本(事务里的第一把锁)→ … → Q → O → … → 本表(位置 25,全序末尾)。
// 写者三类:终结只插新行(主键是刚终结的买断指令号,不与任何已提交的行撞键);转换与删角清理点删,二者都先持他的护栏副本,
// 所以转换持锁之后的普通读是权威的。读路径一律普通读。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	assetpb "proto/common/asset"
	rollbackpb "proto/common/rollback"
	pb "proto/guild"
	"shared/assetop"
)

const guildEmblemRefundOwedTable = "guild_emblem_refund_owed"

const (
	emblemRefundOwedColumns = "`player_id`,`purchase_op_id`,`guild_id`,`emblem_id`,`payload`,`created_ms`"

	// sqlInsertEmblemRefundOwed:终结事务在全序末尾插新行。
	sqlInsertEmblemRefundOwed = "INSERT INTO `" + guildEmblemRefundOwedTable + "` (" + emblemRefundOwedColumns + ") VALUES (?,?,?,?,?,?)"

	// sqlSelectEmblemRefundOwedPage:循环的翻页普通读,按 (created_ms, player_id, purchase_op_id) 升序、键集游标
	// (展开式,同 sqlSelectWarCreditOwedPage)。
	sqlSelectEmblemRefundOwedPage = "SELECT " + emblemRefundOwedColumns + " FROM `" + guildEmblemRefundOwedTable + "`" +
		" WHERE `created_ms` > ? OR (`created_ms` = ? AND (`player_id` > ? OR (`player_id` = ? AND `purchase_op_id` > ?)))" +
		" ORDER BY `created_ms`, `player_id`, `purchase_op_id` LIMIT ?"

	// sqlDeleteEmblemRefundOwed:完整主键等值点删,不带复核条件。影响 0 行 = 别的副本已转走。
	sqlDeleteEmblemRefundOwed = "DELETE FROM `" + guildEmblemRefundOwedTable + "` WHERE `player_id` = ? AND `purchase_op_id` = ?"

	// sqlSelectEmblemRefundOwedExists:转换在持着他的护栏副本之后普通读本行还在不在(本行的删除者都先持这把锁)。
	sqlSelectEmblemRefundOwedExists = "SELECT 1 FROM `" + guildEmblemRefundOwedTable + "` WHERE `player_id` = ? AND `purchase_op_id` = ?"

	// sqlCountEmblemRefundOwedCapped:积压 gauge 用,数到上限为止(同 sqlCountWarCreditOwedCapped)。
	sqlCountEmblemRefundOwedCapped = "SELECT COUNT(*) FROM (SELECT 1 FROM `" + guildEmblemRefundOwedTable + "` LIMIT ?) AS capped"
)

// EmblemRefundOwed 是欠下单人的一笔帮徽买断退款(guild_emblem_refund_owed 的一行)。
type EmblemRefundOwed struct {
	// PlayerID 付款的角色;PurchaseOpID 那笔已扣到账的买断指令号(主键,一笔买断至多退一次)。
	PlayerID, PurchaseOpID, GuildID uint64
	EmblemID                        uint32
	// Payload 是买断指令的扣款包(AssetBundle 序列化字节)原样,退款按它原额退回。
	Payload   []byte
	CreatedMs uint64
}

// EmblemRefundOwedCursor 是 ListEmblemRefundOwed 的键集游标:上一页最后一行的 (created_ms, player_id, purchase_op_id)。零值 = 从头读。
type EmblemRefundOwedCursor struct {
	CreatedMs, PlayerID, PurchaseOpID uint64
}

// Cursor 返回「读过这一行之后」的游标。
func (o EmblemRefundOwed) Cursor() EmblemRefundOwedCursor {
	return EmblemRefundOwedCursor{CreatedMs: o.CreatedMs, PlayerID: o.PlayerID, PurchaseOpID: o.PurchaseOpID}
}

// insertEmblemRefundOwedTx 在终结事务里记下一笔欠款:purchase 是刚 CAS 成 APPLIED 的买断指令的不可变列。
// 扣款包必须非空:空包转成的退款指令 scene 会判坏包,这笔灵石就再也退不回来,宁可让终结失败、留在 PENDING 重投并报错。
func insertEmblemRefundOwedTx(ctx context.Context, tx *sql.Tx, purchase assetOpImmutable, nowMs uint64) error {
	if purchase.OpID == 0 || purchase.PlayerID == 0 || len(purchase.Payload) == 0 || nowMs == 0 {
		return fmt.Errorf("emblem refund owed: needs non-zero purchase op (%d), player (%d), payload (%d bytes) and now (%d)",
			purchase.OpID, purchase.PlayerID, len(purchase.Payload), nowMs)
	}
	return execExactlyOneRow(ctx, tx,
		fmt.Sprintf("insert %s (player=%d purchase_op=%d)", guildEmblemRefundOwedTable, purchase.PlayerID, purchase.OpID),
		sqlInsertEmblemRefundOwed, purchase.PlayerID, purchase.OpID, purchase.GuildID, purchase.RefID, purchase.Payload, nowMs)
}

// CountEmblemRefundOwed 普通读待退款行数,至多数到 limit(积压 gauge guild_asset_emblem_refund_owed_rows)。
func (r *EconomyRepo) CountEmblemRefundOwed(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	var n int
	if err := r.db.QueryRowContext(ctx, sqlCountEmblemRefundOwedCapped, limit).Scan(&n); err != nil {
		return 0, fmt.Errorf("count %s: %w", guildEmblemRefundOwedTable, err)
	}
	return n, nil
}

// ListEmblemRefundOwed 按 (created_ms, player_id, purchase_op_id) 升序普通读一页待退款行,从 after 之后开始,至多 limit 行。
// 循环要翻页读完(每页用最后一行的 Cursor 作下一页的 after):队头若是长期收不了的人(角色寄售中),后面的人不能被饿死。
func (r *EconomyRepo) ListEmblemRefundOwed(ctx context.Context, after EmblemRefundOwedCursor, limit int) ([]EmblemRefundOwed, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx, sqlSelectEmblemRefundOwedPage,
		after.CreatedMs, after.CreatedMs, after.PlayerID, after.PlayerID, after.PurchaseOpID, limit)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", guildEmblemRefundOwedTable, err)
	}
	defer rows.Close()
	var out []EmblemRefundOwed
	for rows.Next() {
		var o EmblemRefundOwed
		if err := rows.Scan(&o.PlayerID, &o.PurchaseOpID, &o.GuildID, &o.EmblemID, &o.Payload, &o.CreatedMs); err != nil {
			return nil, fmt.Errorf("scan %s: %w", guildEmblemRefundOwedTable, err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s: %w", guildEmblemRefundOwedTable, err)
	}
	return out, nil
}

// EmblemRefundConvertStatus 是 ConvertEmblemRefundOwed 的去向。零值无效。
type EmblemRefundConvertStatus uint8

const (
	// EmblemRefundConverted:已插退款指令(PENDING、不持租约、立刻可领)并删掉待退款行(已提交)。
	EmblemRefundConverted EmblemRefundConvertStatus = iota + 1
	// EmblemRefundStillFull:他本流未决指令仍满,什么都没写。
	EmblemRefundStillFull
	// EmblemRefundFrozen:他的护栏副本自愈之后仍冻结,什么都没写。
	EmblemRefundFrozen
	// EmblemRefundAbandoned:角色已删除,删掉待退款行,这一笔放弃(已提交)。挂起判定挡着有欠款的角色进删角冻结,正常走不到这里。
	EmblemRefundAbandoned
	// EmblemRefundGone:待退款行已不在(别的副本刚转走),什么都没写。
	EmblemRefundGone
)

var (
	errEmblemRefundWindowFull = errors.New("emblem refund owed: credit window still full")
	errEmblemRefundFrozen     = errors.New("emblem refund owed: role fence still frozen")
	errEmblemRefundRowGone    = errors.New("emblem refund owed: row already converted")
)

// emblemRefundRecord 造一条帮徽买断退款指令:GUILD_CREDIT、PENDING、ref_count 1、不持租约、立刻可领;
// 不设截止(退的是玩家自己的钱,离线、背包满都只是等),扣款包原样退回。
func emblemRefundRecord(owed EmblemRefundOwed, refundOpID uint64, alloc assetop.Alloc, nowMs uint64) *pb.GuildAssetOpRecord {
	return &pb.GuildAssetOpRecord{
		OpId:          refundOpID,
		PlayerId:      owed.PlayerID,
		Stream:        uint32(assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT),
		Seq:           alloc.Seq,
		GuildId:       owed.GuildID,
		Kind:          pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_REFUND,
		Status:        pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING,
		NextAttemptMs: nowMs,
		Payload:       owed.Payload,
		RefId:         owed.EmblemID,
		RefCount:      1,
		CreatedMs:     nowMs,
		UpdatedMs:     nowMs,
		TxType:        uint32(rollbackpb.TransactionType_TX_GUILD_EMBLEM_REFUND),
		StreamEpoch:   alloc.Epoch,
	}
}

// ConvertEmblemRefundOwed 把一行待退款转成退款指令。refundOpID 是调用方在事务外向发号器新要的号;
// 没转成(仍满、冻结、已被别的副本转走、事务失败)时这个号作废,号段只进不退,不影响正确性。
//
// 事务 op=emblem_refund_owed:锁他的护栏副本(要自愈就由 Guard.RunTx 自愈后重来)→ 墓碑:点删本行放弃 / 冻结:回滚留着 →
// 建 seq 行(已有则不写)→ AllocateSeq(锁 Q;仍满:回滚留着)→ 普通读本行还在不在(不在 = 别的副本已转走,回滚)→
// 插 O(GUILD_CREDIT、EMBLEM_REFUND、TX_GUILD_EMBLEM_REFUND)→ 完整主键点删本行。
// 本行的删除者(转换、删角清理)都先持他的护栏副本,持着它之后的普通读就是权威的;同一笔买断因此至多变成一条退款指令。
func (r *EconomyRepo) ConvertEmblemRefundOwed(ctx context.Context, owed EmblemRefundOwed, refundOpID, nowMs uint64) (EmblemRefundConvertStatus, error) {
	if owed.PlayerID == 0 || owed.PurchaseOpID == 0 || len(owed.Payload) == 0 || refundOpID == 0 || nowMs == 0 {
		return 0, fmt.Errorf("emblem refund owed: needs non-zero player (%d), purchase op (%d), payload, refund op id (%d) and now (%d)",
			owed.PlayerID, owed.PurchaseOpID, refundOpID, nowMs)
	}
	const stream = assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT
	var fenceHealed, abandoned bool
	err := r.guilds.inTx(ctx, "emblem_refund_owed", func(ctx context.Context, tx *sql.Tx) error {
		abandoned = false
		verdicts, err := r.guilds.lockCreditFences(ctx, tx, []uint64{owed.PlayerID}, &fenceHealed)
		if err != nil {
			return err
		}
		switch verdicts[owed.PlayerID] {
		case creditFenceRemoved:
			abandoned = true
			return deleteEmblemRefundOwedTx(ctx, tx, owed)
		case creditFenceFrozen:
			return errEmblemRefundFrozen
		}
		if err := ensureSeqRowTx(ctx, tx, owed.PlayerID, stream, nowMs); err != nil {
			return err
		}
		alloc, err := assetop.AllocateSeq(ctx, tx, r.seq, owed.PlayerID, stream, assetop.DefaultLimits, nowMs)
		if errors.Is(err, assetop.ErrTooManyPending) {
			return errEmblemRefundWindowFull
		}
		if err != nil {
			return err
		}
		if found, err := lockRowExists(ctx, tx, sqlSelectEmblemRefundOwedExists, owed.PlayerID, owed.PurchaseOpID); err != nil {
			return fmt.Errorf("read %s (player=%d purchase_op=%d): %w", guildEmblemRefundOwedTable, owed.PlayerID, owed.PurchaseOpID, err)
		} else if !found {
			return errEmblemRefundRowGone
		}
		if err := insertAssetOp(ctx, tx, emblemRefundRecord(owed, refundOpID, alloc, nowMs)); err != nil {
			return err
		}
		return deleteEmblemRefundOwedTx(ctx, tx, owed)
	})
	switch {
	case err == nil && abandoned:
		return EmblemRefundAbandoned, nil
	case err == nil:
		return EmblemRefundConverted, nil
	case errors.Is(err, errEmblemRefundRowGone):
		return EmblemRefundGone, nil
	case errors.Is(err, errEmblemRefundWindowFull):
		return EmblemRefundStillFull, nil
	case errors.Is(err, errEmblemRefundFrozen):
		return EmblemRefundFrozen, nil
	}
	return 0, err
}

// deleteEmblemRefundOwedTx 完整主键点删一行待退款;影响 0 行回 errEmblemRefundRowGone。
func deleteEmblemRefundOwedTx(ctx context.Context, tx *sql.Tx, owed EmblemRefundOwed) error {
	res, err := tx.ExecContext(ctx, sqlDeleteEmblemRefundOwed, owed.PlayerID, owed.PurchaseOpID)
	if err != nil {
		return fmt.Errorf("delete %s (player=%d purchase_op=%d): %w", guildEmblemRefundOwedTable, owed.PlayerID, owed.PurchaseOpID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete %s (player=%d purchase_op=%d): read rows affected: %w", guildEmblemRefundOwedTable, owed.PlayerID, owed.PurchaseOpID, err)
	}
	switch affected {
	case 1:
		return nil
	case 0:
		return errEmblemRefundRowGone
	default:
		return fmt.Errorf("delete %s (player=%d purchase_op=%d): deleted %d rows", guildEmblemRefundOwedTable, owed.PlayerID, owed.PurchaseOpID, affected)
	}
}
