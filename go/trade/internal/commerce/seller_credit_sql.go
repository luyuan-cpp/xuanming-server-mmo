package commerce

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	tradepb "proto/trade"
	"shared/rolefence"
)

// SQLSellerCreditStore 把卖家信用存进 mmorpg_trade。事务走 Engine 的合同事务入口(roleTx),锁序与合同一致:先角色护栏行,后业务行。
// 建表由 schemamigrate 读取 proto/trade/trade_table.proto 完成，本实现不含任何 DDL。
type SQLSellerCreditStore struct{ Engine *Engine }

func (s *SQLSellerCreditStore) Profile(ctx context.Context, sellerPlayerID uint64) (*SellerCreditProfile, error) {
	return readSellerCredit(ctx, s.Engine.Repo.DB, sellerPlayerID)
}

func (s *SQLSellerCreditStore) Tx(ctx context.Context, players []uint64, body func(SellerCreditTx) error) error {
	return s.Engine.roleTx(ctx, func(tx *sql.Tx) error {
		facts, err := readRoleFacts(ctx, tx, s.Engine.Roles, players, true)
		if err != nil {
			return err
		}
		for _, fact := range facts {
			if fact.deleted {
				return roleConflict() // 删角清理已经跑过(RolePurge),再写就把清掉的账号、IP、设备又写回去
			}
		}
		return body(s.InTx(tx))
	})
}

func (s *SQLSellerCreditStore) InTx(tx *sql.Tx) SellerCreditTx {
	return sqlSellerCreditTx{tx: tx, nowMs: s.Engine.now()}
}

// sqlSellerCreditTx 是一笔已锁住卖家护栏行的事务。
type sqlSellerCreditTx struct {
	tx    *sql.Tx
	nowMs uint64
}

const sellerCreditColumns = "seller_player_id,owner_revision,owner_account,ownership_changed,ownership_changed_at_ms," +
	"epoch_started_at_ms,completed_orders,positive_reviews,neutral_reviews,negative_reviews,violation_count," +
	"env_credit_cleared,env_reset_count,last_env_changed_at_ms,last_ip,known_devices_json,known_networks_json,cleared_credit_json," +
	"credit_score,star_rating_tenths,positive_rate_bps,risk_tier,updated_ms"

func (t sqlSellerCreditTx) Profile(ctx context.Context, sellerPlayerID uint64) (*SellerCreditProfile, error) {
	return readSellerCredit(ctx, t.tx, sellerPlayerID)
}

// readSellerCredit 读一名角色的档案,没有回 nil。事务里读不用再加锁:改它的人都先锁卖家的护栏行。
func readSellerCredit(ctx context.Context, db interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, sellerPlayerID uint64) (*SellerCreditProfile, error) {
	rec := &tradepb.TradeSellerCreditRecord{}
	err := db.QueryRowContext(ctx, "SELECT "+sellerCreditColumns+" FROM trade_seller_credit WHERE seller_player_id=?", sellerPlayerID).Scan(
		&rec.SellerPlayerId, &rec.OwnerRevision, &rec.OwnerAccount, &rec.OwnershipChanged, &rec.OwnershipChangedAtMs,
		&rec.EpochStartedAtMs, &rec.CompletedOrders, &rec.PositiveReviews, &rec.NeutralReviews, &rec.NegativeReviews, &rec.ViolationCount,
		&rec.EnvCreditCleared, &rec.EnvResetCount, &rec.LastEnvChangedAtMs, &rec.LastIp, &rec.KnownDevicesJson, &rec.KnownNetworksJson, &rec.ClearedCreditJson,
		&rec.CreditScore, &rec.StarRatingTenths, &rec.PositiveRateBps, &rec.RiskTier, &rec.UpdatedMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &SellerCreditProfile{
		SellerPlayerID:       rec.SellerPlayerId,
		OwnerAccount:         rec.OwnerAccount,
		OwnerRevision:        rec.OwnerRevision,
		OwnershipChanged:     rec.OwnershipChanged,
		OwnershipChangedAtMs: rec.OwnershipChangedAtMs,
		EpochStartedAtMs:     rec.EpochStartedAtMs,
		CompletedOrders:      rec.CompletedOrders,
		PositiveReviews:      rec.PositiveReviews,
		NeutralReviews:       rec.NeutralReviews,
		NegativeReviews:      rec.NegativeReviews,
		ViolationCount:       rec.ViolationCount,
		EnvCreditCleared:     rec.EnvCreditCleared,
		EnvResetCount:        rec.EnvResetCount,
		LastEnvChangedAtMs:   rec.LastEnvChangedAtMs,
		LastIP:               rec.LastIp,
		KnownDevices:         decodeStored[[]string](rec.KnownDevicesJson),
		KnownNetworks:        decodeStored[[]string](rec.KnownNetworksJson),
		Cleared:              decodeStored[ClearedSellerCredit](rec.ClearedCreditJson),
		CreditScore:          rec.CreditScore,
		StarRatingTenths:     rec.StarRatingTenths,
		PositiveRateBps:      rec.PositiveRateBps,
		RiskTier:             SellerRiskTier(rec.RiskTier),
	}, nil
}

// decodeStored 解档案里存成 JSON 的列:常用设备、常用网段、清 0 的留底。解不开当成还没有记录:下一次来源重新记起,
// 不因为坏数据把人清 0,也不让他的信用读不出来。
func decodeStored[T any](raw string) T {
	var value, empty T
	if json.Unmarshal([]byte(raw), &value) != nil {
		return empty
	}
	return value
}

func (t sqlSellerCreditTx) SaveProfile(ctx context.Context, p SellerCreditProfile) error {
	devices, err := json.Marshal(p.KnownDevices)
	if err != nil {
		return err
	}
	networks, err := json.Marshal(p.KnownNetworks)
	if err != nil {
		return err
	}
	cleared, err := json.Marshal(p.Cleared)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(ctx,
		"INSERT INTO trade_seller_credit ("+sellerCreditColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) "+
			"ON DUPLICATE KEY UPDATE owner_revision=VALUES(owner_revision),owner_account=VALUES(owner_account),ownership_changed=VALUES(ownership_changed),"+
			"ownership_changed_at_ms=VALUES(ownership_changed_at_ms),epoch_started_at_ms=VALUES(epoch_started_at_ms),"+
			"completed_orders=VALUES(completed_orders),positive_reviews=VALUES(positive_reviews),neutral_reviews=VALUES(neutral_reviews),"+
			"negative_reviews=VALUES(negative_reviews),violation_count=VALUES(violation_count),env_credit_cleared=VALUES(env_credit_cleared),"+
			"env_reset_count=VALUES(env_reset_count),last_env_changed_at_ms=VALUES(last_env_changed_at_ms),last_ip=VALUES(last_ip),"+
			"known_devices_json=VALUES(known_devices_json),known_networks_json=VALUES(known_networks_json),"+
			"cleared_credit_json=VALUES(cleared_credit_json),credit_score=VALUES(credit_score),"+
			"star_rating_tenths=VALUES(star_rating_tenths),positive_rate_bps=VALUES(positive_rate_bps),risk_tier=VALUES(risk_tier),updated_ms=VALUES(updated_ms)",
		p.SellerPlayerID, p.OwnerRevision, p.OwnerAccount, p.OwnershipChanged, p.OwnershipChangedAtMs,
		p.EpochStartedAtMs, p.CompletedOrders, p.PositiveReviews, p.NeutralReviews, p.NegativeReviews, p.ViolationCount,
		p.EnvCreditCleared, p.EnvResetCount, p.LastEnvChangedAtMs, p.LastIP, string(devices), string(networks), string(cleared),
		p.CreditScore, p.StarRatingTenths, p.PositiveRateBps, string(p.RiskTier), t.nowMs,
	)
	return err
}

func (t sqlSellerCreditTx) ReviewByOrder(ctx context.Context, orderID string) (*SellerReviewRecord, error) {
	rec := &tradepb.TradeSellerReviewRecord{}
	err := t.tx.QueryRowContext(ctx,
		"SELECT order_id,seller_player_id,seller_owner_revision,buyer_player_id,buyer_account,buyer_ip,buyer_device_id,rating,counted_for_score,created_ms "+
			"FROM trade_seller_review WHERE order_id=?",
		orderID,
	).Scan(
		&rec.OrderId, &rec.SellerPlayerId, &rec.SellerOwnerRevision, &rec.BuyerPlayerId,
		&rec.BuyerAccount, &rec.BuyerIp, &rec.BuyerDeviceId, &rec.Rating, &rec.CountedForScore, &rec.CreatedMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &SellerReviewRecord{
		OrderID:             rec.OrderId,
		SellerPlayerID:      rec.SellerPlayerId,
		SellerOwnerRevision: rec.SellerOwnerRevision,
		BuyerPlayerID:       rec.BuyerPlayerId,
		BuyerAccount:        rec.BuyerAccount,
		BuyerIP:             rec.BuyerIp,
		BuyerDeviceID:       rec.BuyerDeviceId,
		Rating:              SellerReviewRating(rec.Rating),
		CountedForScore:     rec.CountedForScore,
		CreatedAtMs:         rec.CreatedMs,
	}, nil
}

func (t sqlSellerCreditTx) CountPairScoredReviews(ctx context.Context, key SellerCreditKey, buyerKey, buyerIP, buyerDeviceID string, sinceMs, nowMs uint64) (int, error) {
	var count int
	err := t.tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM (SELECT buyer_account,buyer_ip,buyer_device_id,counted_for_score FROM trade_seller_review "+
			"WHERE seller_player_id=? AND seller_owner_revision=? AND created_ms>=? AND created_ms<=? ORDER BY created_ms DESC LIMIT ?) recent "+
			"WHERE counted_for_score=1 AND (buyer_account=? OR (?<>'' AND buyer_ip=?) OR (?<>'' AND buyer_device_id=?))",
		key.SellerPlayerID, key.OwnerRevision, sinceMs, nowMs, pairReviewScanRows,
		buyerKey, buyerIP, buyerIP, buyerDeviceID, buyerDeviceID,
	).Scan(&count)
	return count, err
}

func (t sqlSellerCreditTx) SaveReview(ctx context.Context, rec SellerReviewRecord) error {
	_, err := t.tx.ExecContext(ctx,
		"INSERT INTO trade_seller_review (order_id,seller_player_id,seller_owner_revision,buyer_player_id,buyer_account,buyer_ip,buyer_device_id,rating,counted_for_score,comment,created_ms) "+
			"VALUES (?,?,?,?,?,?,?,?,?,?,?)",
		rec.OrderID, rec.SellerPlayerID, rec.SellerOwnerRevision, rec.BuyerPlayerID,
		rec.BuyerAccount, rec.BuyerIP, rec.BuyerDeviceID, uint32(rec.Rating), rec.CountedForScore, rec.Comment, rec.CreatedAtMs,
	)
	return err
}

// ForgetBuyer 按账号认「还没抹过」:写评价时账号必填(submitReviewTx),空的就是抹过的。
func (t sqlSellerCreditTx) ForgetBuyer(ctx context.Context, buyerPlayerID uint64, keepAccount string) (bool, error) {
	res, err := t.tx.ExecContext(ctx,
		"UPDATE trade_seller_review SET buyer_account='',buyer_ip='',buyer_device_id='',comment='' WHERE buyer_player_id=? AND buyer_account NOT IN ('',?) LIMIT ?",
		buyerPlayerID, keepAccount, rolefence.PurgeBatchRows)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == rolefence.PurgeBatchRows, err
}

const sellerViolationColumns = "commerce_id,seller_player_id,seller_owner_revision,seller_account," +
	"reason,recorded_ms,`operator`,approver,approval_id," +
	"revoke_reason,revoked_ms,revoke_operator,revoke_approver,revoke_approval_id"

func (t sqlSellerCreditTx) ViolationByContract(ctx context.Context, contractID uint64) (*SellerViolationRecord, error) {
	rec := &SellerViolationRecord{}
	err := t.tx.QueryRowContext(ctx, "SELECT "+sellerViolationColumns+" FROM trade_seller_violation WHERE commerce_id=?", contractID).Scan(
		&rec.ContractID, &rec.Seller.PlayerID, &rec.Seller.OwnerRevision, &rec.Seller.Account,
		&rec.Ruling.Reason, &rec.Ruling.AtMs, &rec.Ruling.Operator, &rec.Ruling.Approver, &rec.Ruling.ApprovalID,
		&rec.Revocation.Reason, &rec.Revocation.AtMs, &rec.Revocation.Operator, &rec.Revocation.Approver, &rec.Revocation.ApprovalID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (t sqlSellerCreditTx) SaveViolation(ctx context.Context, rec SellerViolationRecord) error {
	_, err := t.tx.ExecContext(ctx, "INSERT INTO trade_seller_violation ("+sellerViolationColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		rec.ContractID, rec.Seller.PlayerID, rec.Seller.OwnerRevision, rec.Seller.Account,
		rec.Ruling.Reason, rec.Ruling.AtMs, rec.Ruling.Operator, rec.Ruling.Approver, rec.Ruling.ApprovalID,
		rec.Revocation.Reason, rec.Revocation.AtMs, rec.Revocation.Operator, rec.Revocation.Approver, rec.Revocation.ApprovalID,
	)
	return err
}

// SaveRevocation 的条件里带 revoked_ms=0:合同的卖家改绑过时,两次撤销锁的可能不是同一名角色,靠它保证只有一次写得进去。
func (t sqlSellerCreditTx) SaveRevocation(ctx context.Context, contractID uint64, ruling SellerCreditRuling) error {
	res, err := t.tx.ExecContext(ctx,
		"UPDATE trade_seller_violation SET revoke_reason=?,revoked_ms=?,revoke_operator=?,revoke_approver=?,revoke_approval_id=? WHERE commerce_id=? AND revoked_ms=0",
		ruling.Reason, ruling.AtMs, ruling.Operator, ruling.Approver, ruling.ApprovalID, contractID,
	)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return noOpenViolation(contractID)
	}
	return nil
}
