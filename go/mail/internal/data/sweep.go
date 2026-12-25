package data

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"shared/assetop"
	"shared/authoritysql"
	"shared/workshard"
)

// Sweep 只回收过期的个人/纯文本广播邮件；冻结名单及其邮件原件保留作资格和幂等审计。
// PENDING/MANUAL领取、未终结资产指令、未知状态、零过期时间永不由普通过期清理删除。
// mail_box、号源和campaign清单不在此清理范围;终态资产指令由 SweepTerminalAssetOps 另清。总实删行数（含派生状态）不超过limit。
type SweepStats struct{ Candidates, Deleted, Invalid uint64 }
type SweepReport struct{ Personal, System, SystemState SweepStats }

// SweepWorkKind 是过期清理按片分工的归属键前缀,片号 = mail_id % 64(缺口清单第 25 条第四批,
// docs/design/assetop-redelivery-sharding-20261110.md §14.2)。与附件重投的 mail-assetop 不同名:同一片的重投与清理不必落在同一个副本上。
const SweepWorkKind = "mail-expiry-sweep"

// SweepShardColumn 是存清理片号的列(建信时写 mail_id % 64)。按 mail_id 而不按收件人:清理的单位是一封邮件;系统、帮会、活动邮件的
// owner_player_id 都是 0,按收件人分会全挤进第 0 片;mail_id 是发号器发的打散值,取模均匀。
//
// 候选读走 (work_shard, expire_ms) 索引,片号是它的边界:别的副本的片根本不读。条件要用 workshard.SQLShardColumnFilter 生成,
// 全部片都归本副本时也逐个列出片号,少了首列的等值这条索引用不上。2026-12-22 之前走 (kind, expire_ms)、片条件是回表之后的
// MOD(mail_id,64):到期时刻都是「现在 + 固定天数」,全服的个人邮件都写在那条索引同一段的末尾
// (docs/design/horizontal-scale-logical-db.md §8.7「片号列打头的索引」)。
const SweepShardColumn = "m.work_shard"

// AssetOpSweepShardColumn 是终态资产指令清理分片取模的列,归属沿用 SweepWorkKind(同一份片号分工)。按 player_id 不按 mail_id:
// 候选读走的 (status, next_attempt_ms, op_id, player_id) 索引带着它,片条件在索引上判,别的副本的行不回表(与 trade 的终态清理同口径)。
// 它也是 mail_asset_op 的分区列:片号就是分区号,候选读只读本副本负责的分区(assetOpSweepCandidateQuery)。
const AssetOpSweepShardColumn = "o.player_id"

// assetOpSweepEligible 是终态资产指令「可以物理删除」的条件,只有一个参数 cutoff(2026-12-09,
// docs/design/player-data-capacity-and-slimming-audit.md「外围表清理」):APPLIED / REJECTED / ABANDONED(2 / 3 / 5)且终结早于 cutoff ——
// 终结语句把 next_attempt_ms 写成终结时刻(asset_store.go),走 (status, next_attempt_ms, op_id, player_id) 索引。
// PENDING(1)与 MANUAL(4)永不删。终态行不再被任何路径读:重投只读 PENDING,角色护栏只找未终结的,领取幂等在 mail_state,
// seq 分配看 mail_player_op_seq 与 PENDING 行;删掉只少一份排查用的历史,与 guild / trade 的终态清理同口径。
const assetOpSweepEligible = "o.status IN (2,3,5) AND o.next_attempt_ms<?"

// sweepMessageDue 是邮件行自己的可删条件,只有一个参数 cutoff。
const sweepMessageDue = `m.expire_ms>0 AND m.expire_ms<? AND m.campaign_id=0 AND m.kind IN (1,2,3)`

// sweepEligible 是「可以物理删除」的条件,只有一个参数 cutoff。候选读与广播邮件删除前的点锁复核共用它。
//
// 两个子查询按 mail_id 找派生行、不带 player_id。mail_state、mail_asset_op 按 player_id 分区,所以这是有意的多分区读:
// 广播邮件(系统、帮会,owner_player_id=0)的派生行属于每一个点开过它的玩家,散在全部分区里,只能按 mail_id 找。
// 候选读也用它:每轮一条语句,候选里两种邮件都有,按 mail_id 对全部分区各探一次,次数不随候选条数涨。
const sweepEligible = sweepMessageDue + `
  AND NOT EXISTS(SELECT 1 FROM mail_state s WHERE s.mail_id=m.mail_id AND (s.claim_state IS NULL OR s.claim_state NOT IN (0,1,3)))
  AND NOT EXISTS(SELECT 1 FROM mail_asset_op o WHERE o.mail_id=m.mail_id AND (o.status IS NULL OR o.status NOT IN (2,3,5)))`

// sweepEligiblePersonal 是同一个条件在个人邮件(owner_player_id 非 0)上的写法,三个参数:cutoff、收件人、收件人。
//
// 个人邮件的派生行只属于收件人:别人看不到这封(visiblePredicate 只认 owner_player_id),建不出状态行,也发不起领取。
// 所以派生表带上 player_id = 收件人,和 sweepEligible 判的是同一批行,但只读他那一个分区。
// 清理的大头是个人邮件,删一封要发三条语句、探五次派生表,各读 1 个分区和各读 64 个分区差出两个数量级。
const sweepEligiblePersonal = sweepMessageDue + `
  AND NOT EXISTS(SELECT 1 FROM mail_state s WHERE s.player_id=? AND s.mail_id=m.mail_id AND (s.claim_state IS NULL OR s.claim_state NOT IN (0,1,3)))
  AND NOT EXISTS(SELECT 1 FROM mail_asset_op o WHERE o.player_id=? AND o.mail_id=m.mail_id AND (o.status IS NULL OR o.status NOT IN (2,3,5)))`

// sweepCandidateQuery 读 owned 那些片里可删的邮件,条件在 LIMIT 之前:别的副本的片再早过期也不占本副本的名额。
// 不排先后(清哪封先、哪封后没有区别),取满 limit 封就停。2026-12-22 之前按到期时刻排序,要把到期的全读出来再取前 limit 封:
// 一轮清不完(到期的比 limit 多),或者跑 report_only 只数不删的时候,每一轮都把整个积压读一遍。
// owned 只来自 workshard.SQLShardColumnFilter(列名写死、片号只走绑定参数)。实参顺序:cutoff、片号……、limit。
// 多回一列 owner_player_id:逐封删除按它决定派生表读一个分区还是全部分区(sweepDeleteSQL)。
func sweepCandidateQuery(owned workshard.Filter) string {
	return "SELECT m.mail_id,m.kind,m.owner_player_id FROM mail_message m WHERE " + sweepEligible + " AND " + owned.SQL() + " LIMIT ?"
}

// boundSQL 是一条语句和它的实参。
type boundSQL struct {
	query string
	args  []any
}

// sweepCandidate 是候选读回的一封邮件。
type sweepCandidate struct {
	id, owner uint64
	kind      uint32
}

// sweepDeleteSQL 给删一封邮件的三条语句,依次是:点锁复核、删状态行(至多 remaining 行)、删邮件行。
//   - owner 非 0 是个人邮件:派生表都带 player_id = owner,只读收件人那一个分区(理由见 sweepEligiblePersonal);
//   - owner 为 0 是广播邮件:派生行散在全部分区,按 mail_id 读遍各分区(理由见 sweepEligible)。
//
// owner_player_id 建信之后不再改,用候选读读到的值不会过时。
func sweepDeleteSQL(id, owner, cutoff uint64, remaining int) (recheck, deleteStates, deleteMessage boundSQL) {
	const liveAssetOp = "(o.status IS NULL OR o.status NOT IN (2,3,5))"
	if owner != 0 {
		return boundSQL{"SELECT m.mail_id FROM mail_message m WHERE m.mail_id=? AND " + sweepEligiblePersonal + " FOR UPDATE", []any{id, cutoff, owner, owner}},
			boundSQL{"DELETE FROM mail_state WHERE player_id=? AND mail_id=? AND claim_state IN (0,1,3) LIMIT ?", []any{owner, id, remaining}},
			boundSQL{"DELETE FROM mail_message WHERE mail_id=? AND expire_ms>0 AND expire_ms<? AND campaign_id=0 AND NOT EXISTS(SELECT 1 FROM mail_state s WHERE s.player_id=? AND s.mail_id=?) AND NOT EXISTS(SELECT 1 FROM mail_asset_op o WHERE o.player_id=? AND o.mail_id=? AND " + liveAssetOp + ")", []any{id, cutoff, owner, id, owner, id}}
	}
	return boundSQL{"SELECT m.mail_id FROM mail_message m WHERE m.mail_id=? AND " + sweepEligible + " FOR UPDATE", []any{id, cutoff}},
		boundSQL{"DELETE FROM mail_state WHERE mail_id=? AND claim_state IN (0,1,3) LIMIT ?", []any{id, remaining}},
		boundSQL{"DELETE FROM mail_message WHERE mail_id=? AND expire_ms>0 AND expire_ms<? AND campaign_id=0 AND NOT EXISTS(SELECT 1 FROM mail_state s WHERE s.mail_id=?) AND NOT EXISTS(SELECT 1 FROM mail_asset_op o WHERE o.mail_id=? AND " + liveAssetOp + ")", []any{id, cutoff, id, id}}
}

// sweepInvalidCountQuery 数 owned 那些片里 expire_ms = 0 的行,至多数到 limit(只计数不修不删)。走 (work_shard, expire_ms) 索引,
// 只读命中的行;2026-12-22 之前是按 mail_id 取前 limit 行当样本,表一大就几乎看不见非法行。
// 各副本只数自己的片,计数跨副本求和不重复。实参顺序:片号……、limit。
func sweepInvalidCountQuery(owned workshard.Filter) string {
	return "SELECT COUNT(*) FROM (SELECT 1 FROM mail_message m WHERE " + owned.SQL() + " AND m.expire_ms=0 LIMIT ?) invalid"
}

// Sweep 清 owned 那些片里保留期外的邮件。owned 是本副本负责的片(片号 = mail_id % 64,由 workshard.SQLShardColumnFilter 按 SweepShardColumn 生成),
// 零值不过滤(清全部片,但用不上清理索引,只给用例用)。正确性不靠分工:每封都在点锁之后按原条件复核再删,两个副本删同一封,后到的复核落空。
func (r *Repo) Sweep(ctx context.Context, cutoff uint64, limit int, deleteRows bool, owned workshard.Filter) (report SweepReport, err error) {
	if cutoff == 0 || limit < 1 || limit > 10000 {
		return report, ErrInvalid
	}
	args := append([]any{cutoff}, owned.Args()...)
	rows, e := r.db.QueryContext(ctx, sweepCandidateQuery(owned), append(args, limit)...)
	if e != nil {
		return report, e
	}
	var candidates []sweepCandidate
	for rows.Next() {
		var c sweepCandidate
		if e = rows.Scan(&c.id, &c.kind, &c.owner); e != nil {
			rows.Close()
			return report, e
		}
		candidates = append(candidates, c)
		if c.kind == 1 {
			report.Personal.Candidates++
		} else {
			report.System.Candidates++
		}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return report, e
	}
	// 非法行只计数(至多 limit)，不修复也不删除。
	e = r.db.QueryRowContext(ctx, sweepInvalidCountQuery(owned), append(append([]any{}, owned.Args()...), limit)...).Scan(&report.Personal.Invalid)
	if e != nil {
		return report, e
	}
	if !deleteRows {
		return report, nil
	}
	remaining := limit
	err = sweepEach(ctx, candidates, func(c sweepCandidate) error {
		if remaining == 0 {
			return nil
		}
		states, removed, err := r.sweepMessage(ctx, c, cutoff, remaining)
		if err != nil {
			return fmt.Errorf("sweep mail_id=%d: %w", c.id, err)
		}
		remaining -= int(states + removed)
		report.SystemState.Deleted += uint64(states)
		if c.kind == 1 {
			report.Personal.Deleted += uint64(removed)
		} else {
			report.System.Deleted += uint64(removed)
		}
		return nil
	})
	return report, err
}

// sweepEach 逐条清理。一条删不掉不挡后面的:候选读不排先后,同一批候选下一轮多半还是它们,停在坏的那条,它后面的就一直没人清。
// 闸门冻结、预算用完(ctx 结束)时停下,接着试也是同样的结果。
//
// 只回第一个错误(带上失败条数),不 Join:先有一条删除结局不明、后来才冻结的一轮,回出去的必须是前者 ——
// 调用方按 authoritysql.IsWriterFrozen 判「这一轮确定没写」,被冻结盖住就漏打排空 HOLD。
func sweepEach[T any](ctx context.Context, candidates []T, sweep func(T) error) error {
	var first error
	failed := 0
	for _, candidate := range candidates {
		err := sweep(candidate)
		if err == nil {
			continue
		}
		failed++
		if first == nil {
			first = err
		}
		if ctx.Err() != nil || authoritysql.IsWriterFrozen(err) {
			break
		}
	}
	if failed > 1 {
		return fmt.Errorf("%d candidates failed, first: %w", failed, first)
	}
	return first
}

// sweepMessage 在一个事务里删一封邮件的状态行(至多 remaining 行)和邮件行,返回各删了几行。
// 点锁复核落空(已被别的副本删掉,或又变得不可删)回 0。
func (r *Repo) sweepMessage(ctx context.Context, c sweepCandidate, cutoff uint64, remaining int) (states, removed int64, err error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }() // 提交之后是空操作
	recheck, deleteStates, deleteMessage := sweepDeleteSQL(c.id, c.owner, cutoff, remaining)
	var locked uint64
	err = tx.QueryRowContext(ctx, recheck.query, recheck.args...).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	// 保留期至少一天，已过期请求不再能创建新的领取；仍在途和人工状态在同一事务重新复核。
	if states, err = execRows(ctx, tx, deleteStates); err != nil {
		return 0, 0, err
	}
	if int(states) < remaining {
		if removed, err = execRows(ctx, tx, deleteMessage); err != nil {
			return 0, 0, err
		}
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}
	return states, removed, nil
}

func execRows(ctx context.Context, tx *sql.Tx, statement boundSQL) (int64, error) {
	result, err := tx.ExecContext(ctx, statement.query, statement.args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// assetOpSweepCandidateQuery 读 owned 那些片里可删的终态资产指令,片条件在 LIMIT 之前。实参顺序:cutoff、片号……、limit。
// 回完整主键 (op_id, player_id),逐行点删只读一个分区;partitioned 为真时来源只读本副本负责的分区(分区号 = 片号,
// PARTITION 子句里没有占位符,实参不变)。
func assetOpSweepCandidateQuery(owned workshard.Filter, partitioned bool) string {
	return "SELECT o.op_id,o.player_id FROM " + owned.From("mail_asset_op", hashPartitionColumn, partitioned) + " o WHERE " + assetOpSweepEligible + " AND " + owned.SQL() + " LIMIT ?"
}

// SweepTerminalAssetOps 清 owned 那些片里终结早于 cutoff 的资产指令,至多 limit 行;owned 按 AssetOpSweepShardColumn 生成,
// 零值不过滤。候选读不加锁;删按主键逐行点删并带原条件复核(终态行不会再变,复核只挡候选读之后已被别的副本删掉的行),
// 只锁要删的那一行,不碰正在入行、终结的 PENDING 行。deleteRows 为 false(report_only)只回候选数。
func (r *Repo) SweepTerminalAssetOps(ctx context.Context, cutoff uint64, limit int, deleteRows bool, owned workshard.Filter) (stats SweepStats, err error) {
	if cutoff == 0 || limit < 1 || limit > 10000 {
		return stats, ErrInvalid
	}
	args := append([]any{cutoff}, owned.Args()...)
	rows, err := r.db.QueryContext(ctx, assetOpSweepCandidateQuery(owned, r.partitioned), append(args, limit)...)
	if err != nil {
		return stats, err
	}
	var keys []assetop.OpKey
	for rows.Next() {
		var key assetop.OpKey
		if err = rows.Scan(&key.OpID, &key.PlayerID); err != nil {
			rows.Close()
			return stats, err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return stats, err
	}
	stats.Candidates = uint64(len(keys))
	if !deleteRows {
		return stats, nil
	}
	err = sweepEach(ctx, keys, func(key assetop.OpKey) error {
		result, err := r.db.ExecContext(ctx, "DELETE FROM mail_asset_op WHERE op_id=? AND player_id=? AND status IN (2,3,5) AND next_attempt_ms<?", key.OpID, key.PlayerID, cutoff)
		if err != nil {
			return fmt.Errorf("sweep op_id=%d: %w", key.OpID, err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("sweep op_id=%d: %w", key.OpID, err)
		}
		stats.Deleted += uint64(n)
		return nil
	})
	return stats, err
}
