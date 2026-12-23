package commerce

// listing_limit.go —— 一名角色最多能同时挂几单,按卖家信用档定
// (规则 docs/planning/equipment-economy-charter.md §2.3.1 第 5 条,为什么这样定 docs/design/jubaozhai-market.md §15.14)。

import (
	"context"
	"database/sql"

	"google.golang.org/protobuf/proto"

	tradepb "proto/trade"
)

const (
	// 集市栏位:寄售与集市买卖单合起来最多几单。普通玩家 10 单,仙途轻享卡生效期 20 单(纯便利零战力),高信誉老店再多 5 单。
	BaseMarketListingLimit      = 10
	LightCardMarketListingLimit = 20
	TrustedSellerExtraListings  = 5
	// GuardedSellerListingLimit 是要保守的卖家(guarded)四种卖货合起来最多几单:寄售、集市卖单、拍卖、人民币寄售。轻享卡也不加。
	GuardedSellerListingLimit = 5
)

// guarded 表示这名卖家要保守对待:受限档,或者换过主人、被清过 0 之后还没重新攒够成交。头一次开店的新卖家不算。
func (p SellerCreditProfile) guarded() bool {
	return p.RiskTier == SellerRiskTierRestricted ||
		p.RiskTier == SellerRiskTierNewOrTransferred && (p.OwnershipChanged || p.EnvCreditCleared)
}

// marketSlots 在普通或轻享卡的集市栏位上,给高信誉老店再加几个。
func (p SellerCreditProfile) marketSlots(base int) int {
	if p.RiskTier == SellerRiskTierTrusted {
		return base + TrustedSellerExtraListings
	}
	return base
}

func (e *Engine) MarketListingLimit(ctx context.Context, playerID uint64) int {
	if e != nil && e.AfkPassActive != nil && e.AfkPassActive(ctx, playerID) {
		return LightCardMarketListingLimit
	}
	return BaseMarketListingLimit
}

// ListingLimit 是卖家在自己的信用页上看到的「同时在售上限」:要保守的卖家是四种卖货合起来的数,其余是集市栏位。
func (e *Engine) ListingLimit(ctx context.Context, seller SellerCreditProfile) int {
	if seller.guarded() {
		return GuardedSellerListingLimit
	}
	return seller.marketSlots(e.MarketListingLimit(ctx, seller.SellerPlayerID))
}

func usesMarketSlot(r *tradepb.TradeCommerceRecord) bool { return r.Kind == 3 || r.Kind == 4 }

func isMarketBuyOrder(r *tradepb.TradeCommerceRecord) bool {
	return r.Kind == 4 && r.Side == uint32(tradepb.MarketOrderSide_MARKET_ORDER_SIDE_BUY)
}

// createListing 建一张卖货合同或集市买单:在建单事务里、锁住这名角色的护栏行之后核对还有没有空位,满了回 ErrOrderLimit。
// 他别的建单、改他信用的事务都先锁同一行,所以数到的在售单数与读到的信用档都是最新的,两笔同时建单不会一起越过上限。
func (e *Engine) createListing(ctx context.Context, player uint64, id string, input proto.Message, r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) (*tradepb.TradeCommerceRecord, error) {
	slots := 0
	if usesMarketSlot(r) {
		slots = e.MarketListingLimit(ctx, player) // 查轻享卡要读 Redis,放在事务外面
	}
	return e.createLocked(ctx, player, id, input, r, w, func(ctx context.Context, tx *sql.Tx) error {
		return e.checkListingLimit(ctx, tx, r, slots)
	})
}

func (e *Engine) checkListingLimit(ctx context.Context, tx *sql.Tx, r *tradepb.TradeCommerceRecord, slots int) error {
	seller, err := e.sellerCreditTx(ctx, tx, r.SellerPlayerId)
	if err != nil {
		return err
	}
	if seller.guarded() && !isMarketBuyOrder(r) {
		open, err := countOpenSales(ctx, tx, r.SellerPlayerId, GuardedSellerListingLimit)
		if err != nil {
			return err
		}
		if open >= GuardedSellerListingLimit {
			return ErrOrderLimit
		}
	}
	if !usesMarketSlot(r) {
		return nil
	}
	slots = seller.marketSlots(slots)
	open, err := countActiveSellerListings(ctx, tx, r.SellerPlayerId, slots)
	if err != nil {
		return err
	}
	if open >= slots {
		return ErrOrderLimit
	}
	return nil
}

// sellerCreditTx 在建单事务里读这名角色现任的信用。没接信用的部署(没开角色交易)回零值:不保守,也不加栏位。
func (e *Engine) sellerCreditTx(ctx context.Context, tx *sql.Tx, player uint64) (SellerCreditProfile, error) {
	if e.Credits == nil {
		return SellerCreditProfile{}, nil
	}
	owned, err := e.Roles.Ownership(ctx, tx, player)
	if err != nil {
		return SellerCreditProfile{}, err
	}
	profile, _, err := loadEpochProfile(ctx, e.Credits.Store.InTx(tx), player, owned.GetAccount(), owned.GetOwnerRevision(), e.now())
	return profile, err
}

// countActiveSellerListings 数集市栏位:没结案的寄售与集市买卖单,数到 limit 为止。
func countActiveSellerListings(ctx context.Context, tx *sql.Tx, seller uint64, limit int) (int, error) {
	return countRows(tx.QueryContext(ctx,
		"SELECT commerce_id FROM trade_commerce WHERE seller_player_id=? AND kind IN (3,4) AND parent_id=0 AND status NOT IN (?,?) ORDER BY commerce_id LIMIT ? FOR UPDATE",
		seller, Cancelled, Settled, limit))
}

// countOpenSales 数没结案的四种卖货:寄售、集市卖单、拍卖、人民币寄售,数到 limit 为止。
func countOpenSales(ctx context.Context, tx *sql.Tx, seller uint64, limit int) (int, error) {
	return countRows(tx.QueryContext(ctx,
		"SELECT commerce_id FROM trade_commerce WHERE seller_player_id=? AND (kind IN (3,5,6) OR kind=4 AND side=?) AND parent_id=0 AND status NOT IN (?,?) ORDER BY commerce_id LIMIT ? FOR UPDATE",
		seller, uint32(tradepb.MarketOrderSide_MARKET_ORDER_SIDE_SELL), Cancelled, Settled, limit))
}

func countRows(rows *sql.Rows, err error) (int, error) {
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}
