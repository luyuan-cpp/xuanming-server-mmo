package commerce

import (
	"context"
	"fmt"
	"testing"
	"time"

	rfpb "proto/role_fence"
	tradepb "proto/trade"
	"shared/rolefence"
	"shared/rolefence/fencetest"
	"shared/serviceauth"
	"trade/internal/data"

	"github.com/stretchr/testify/require"
)

// tradePurge 走真的 PurgeRemovedRole:鉴权、按版本合并墓碑、锁副本、清理,每批一个事务。
func tradePurge(t *testing.T, server *rolefence.ParticipantServer, player uint64) {
	t.Helper()
	in := &rfpb.PurgeRemovedRoleRequest{State: fenceOf(player, "", 2, 0, 2)}
	require.NoError(t, serviceauth.Sign(rfpb.RoleFenceParticipant_PurgeRemovedRole_FullMethodName, in, rolefence.CoordinatorCaller, fenceCoordinatorSecret, uint64(time.Now().UnixMilli())))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := server.PurgeRemovedRole(ctx, in)
	require.NoError(t, err)
	require.False(t, out.GetRetry(), "清理应一次成功")
}

// 删角收尾(docs/design/account-deletion.md §6.2):删他的收藏与卖家信用档案,他写过的评价不再带账号、IP、设备与评语;
// 别人的收藏与评价不动,seq 行、终态资产指令与违约凭证留着。
// 第二次调用没有可删的行,照样成功。
func TestTiDBRolePurgeDeletesFavoritesAndKeepsTradeRecords(t *testing.T) {
	e, install := tiDBEngineWithInstall(t)
	insertFenceFixture(t, install, "trade_favorite", &tradepb.TradeFavoriteRecord{PlayerId: 11, ListingId: 501, CreatedMs: 1})
	insertFenceFixture(t, install, "trade_favorite", &tradepb.TradeFavoriteRecord{PlayerId: 11, ListingId: 502, CreatedMs: 1})
	insertFenceFixture(t, install, "trade_favorite", &tradepb.TradeFavoriteRecord{PlayerId: 12, ListingId: 501, CreatedMs: 1})
	insertFenceFixture(t, install, "trade_player_op_seq", &tradepb.TradePlayerOpSeqRecord{PlayerId: 11, Stream: 3, NextSeq: 2, Epoch: 1, UpdatedMs: 1})
	insertFenceFixture(t, install, "trade_asset_op", &tradepb.TradeAssetOpRecord{OpId: 51, PlayerId: 11, Seq: 1, Status: tradepb.TradeAssetOpStatus(2)})
	insertFenceFixture(t, install, "trade_seller_credit", &tradepb.TradeSellerCreditRecord{SellerPlayerId: 11, OwnerRevision: 1, OwnerAccount: "account-11", LastIp: "192.0.2.11", KnownDevicesJson: `["dev-11"]`, KnownNetworksJson: `["192.0.2.0/24"]`})
	insertFenceFixture(t, install, "trade_seller_credit", &tradepb.TradeSellerCreditRecord{SellerPlayerId: 12, OwnerRevision: 1, OwnerAccount: "account-12"})
	insertFenceFixture(t, install, "trade_seller_review", &tradepb.TradeSellerReviewRecord{OrderId: "commerce:1", SellerPlayerId: 12, SellerOwnerRevision: 1, BuyerPlayerId: 11, BuyerAccount: "account-11", BuyerIp: "192.0.2.11", BuyerDeviceId: "dev-11", Rating: 1, Comment: "good"})
	insertFenceFixture(t, install, "trade_seller_review", &tradepb.TradeSellerReviewRecord{OrderId: "commerce:2", SellerPlayerId: 11, SellerOwnerRevision: 1, BuyerPlayerId: 12, BuyerAccount: "account-12", Rating: 1})
	insertFenceFixture(t, install, "trade_seller_violation", &tradepb.TradeSellerViolationRecord{CommerceId: 61, SellerPlayerId: 11, SellerOwnerRevision: 1, SellerAccount: "account-11"})
	db := e.Repo.DB
	server, err := rolefence.NewParticipantServer(db, RolePending, RolePurge, fenceCoordinatorSecret)
	require.NoError(t, err)
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		require.NoError(t, db.QueryRow(query, args...).Scan(&n))
		return n
	}
	for round := 0; round < 2; round++ {
		tradePurge(t, server, 11)
		require.Zero(t, count("SELECT COUNT(*) FROM trade_favorite WHERE player_id=11"))
		require.Equal(t, 1, count("SELECT COUNT(*) FROM trade_favorite WHERE player_id=12 AND listing_id=501"), "别人的收藏不动")
		require.Equal(t, 1, count("SELECT COUNT(*) FROM trade_player_op_seq WHERE player_id=11"), "seq 行永不删除")
		require.Equal(t, 1, count("SELECT COUNT(*) FROM trade_asset_op WHERE player_id=11"), "资产指令是对账记录,保留")
		require.Zero(t, count("SELECT COUNT(*) FROM trade_seller_credit WHERE seller_player_id=11"), "档案里有账号、IP、设备,整行删")
		require.Equal(t, 1, count("SELECT COUNT(*) FROM trade_seller_credit WHERE seller_player_id=12"), "别人的档案不动")
		require.Equal(t, 1, count("SELECT COUNT(*) FROM trade_seller_review WHERE order_id='commerce:1' AND rating=1 AND buyer_account='' AND buyer_ip='' AND buyer_device_id='' AND comment=''"), "他写的评价只留评分与订单号")
		require.Equal(t, 1, count("SELECT COUNT(*) FROM trade_seller_review WHERE order_id='commerce:2' AND buyer_account='account-12'"), "别人写给他的评价不动")
		require.Equal(t, 1, count("SELECT COUNT(*) FROM trade_seller_violation WHERE commerce_id=61"), "违约凭证是纠纷证据,保留")
		fence, err := rolefence.Read(context.Background(), db, 11)
		require.NoError(t, err)
		require.Empty(t, fence.Account, "副本已合并成墓碑")
	}

	// 注销前发出、收尾之后才落库的收藏:真库上也写不进去,别人的照常。
	favorites := data.NewListingRepo(db, 5*time.Second)
	err = favorites.InsertFavorite(context.Background(), &tradepb.TradeFavoriteRecord{PlayerId: 11, ListingId: 503, CreatedMs: 2})
	require.ErrorIs(t, err, rolefence.ErrRejected)
	require.Zero(t, count("SELECT COUNT(*) FROM trade_favorite WHERE player_id=11"))
	require.NoError(t, favorites.InsertFavorite(context.Background(), &tradepb.TradeFavoriteRecord{PlayerId: 12, ListingId: 503, CreatedMs: 2}))
}

// 评价一单一条、越积越多:超过一批时分几批抹(只挑还没抹过的),一次调用抹完;评分与订单号都留着。
func TestTiDBRolePurgeClearsReviewsInBatches(t *testing.T) {
	e, install := tiDBEngineWithInstall(t)
	const reviews = rolefence.PurgeBatchRows + 1
	fencetest.InsertRows(t, context.Background(), install, "trade_seller_review", "order_id,seller_player_id,seller_owner_revision,buyer_player_id,buyer_account,buyer_ip,buyer_device_id,rating,comment", reviews, func(i uint64) []any {
		return []any{fmt.Sprintf("commerce:%d", 100+i), 12, 1, 11, "account-11", "192.0.2.11", "dev-11", 1, "good"}
	})
	server, err := rolefence.NewParticipantServer(e.Repo.DB, RolePending, RolePurge, fenceCoordinatorSecret)
	require.NoError(t, err)

	tradePurge(t, server, 11)
	var cleared int
	require.NoError(t, e.Repo.DB.QueryRow("SELECT COUNT(*) FROM trade_seller_review WHERE buyer_player_id=11 AND rating=1 AND buyer_account='' AND buyer_ip='' AND buyer_device_id='' AND comment=''").Scan(&cleared))
	require.Equal(t, reviews, cleared)
}
