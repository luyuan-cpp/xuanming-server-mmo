package logic

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"guild/internal/data"
	assetpb "proto/common/asset"
	pb "proto/guild"
	scenepb "proto/scene"
	"shared/assetop"
	"shared/generated/table"
)

// TestGuildEmblemPricesComeFromTable:报价只认 GuildEmblem 表,下发时按编号排;0 号默认帮徽与表里没有的编号都不可买。
func TestGuildEmblemPricesComeFromTable(t *testing.T) {
	orig := table.GuildEmblemTableManagerInstance
	t.Cleanup(func() { table.GuildEmblemTableManagerInstance = orig })
	table.GuildEmblemTableManagerInstance = table.NewGuildEmblemTableManager()
	assert.Empty(t, guildEmblemPrices(), "没加载配表时一枚都不卖")

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "guildemblem.json"),
		[]byte(`{"data":[{"id":2,"price_diamond":250},{"id":1,"price_diamond":190}]}`), 0o600))
	require.NoError(t, table.GuildEmblemTableManagerInstance.Load(dir, false))
	assert.Equal(t, []uint64{190, 250}, guildEmblemPrices())
	price, ok := guildEmblemPrice(2)
	assert.True(t, ok)
	assert.Equal(t, uint64(250), price)
	for _, id := range []uint32{0, 3} {
		_, ok := guildEmblemPrice(id)
		assert.False(t, ok, "emblem %d", id)
	}
}

// TestChargedDiamondReadsOrderPayload:重放报的是下单那一刻的价,与表里的现价无关。
func TestChargedDiamondReadsOrderPayload(t *testing.T) {
	payload, err := proto.Marshal(&assetpb.AssetBundle{Currencies: []*assetpb.CurrencyAmount{
		{CurrencyType: currencyTypeRealDiamond, Amount: 180},
	}})
	require.NoError(t, err)
	assert.Equal(t, uint64(180), chargedDiamond(data.AssetOpRow{OpID: 1, Payload: payload}))
	assert.Zero(t, chargedDiamond(data.AssetOpRow{OpID: 2}), "载荷缺失只影响展示,不让重放失败")
}

// ── 买断终结之后告诉谁(afterEmblemUnlockFinalized / fanOutEmblemChanged;不连库)──────────────
//
// 读帮会成员要 MySQL,所以拆成两段测:fanOutEmblemChanged 直接喂成员快照(收件人、操作者、摘要对不对);
// OnAssetFinalized 走不读库的那几条(没扣成、repo 没接线)。

// emblemFinalized 造一笔帮徽买断的终结摘要(下单人 42,帮会 9)。
func emblemFinalized(status assetop.Status) data.FinalizedOp {
	return data.FinalizedOp{
		OpID: 1, PlayerID: 42, GuildID: 9,
		Kind: pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_UNLOCK, Status: status,
	}
}

// TestFanOutEmblemChanged_BackgroundFinalizeTellsWholeGuild:后台循环终结的那一笔(下单时没有当场到账),
// 谁手上都没有回包 —— 全帮都推,下单人也推(他的界面还停在"处理中");摘要 bump 全帮的 GUILD。
func TestFanOutEmblemChanged_BackgroundFinalizeTellsWholeGuild(t *testing.T) {
	n, rec := &recordingNotifier{}, &recordingSyncBumper{}
	l := NewGuildLogic(nil, nil, nil, nil, WithNotifier(n), WithSyncBumper(rec))
	g := activityGuild(1, 42, 43, 44)

	l.fanOutEmblemChanged(context.Background(), &g, 42)

	require.Equal(t, 1, rec.count())
	assert.Equal(t, []uint64{42, 43, 44}, rec.calls[0].players, "全帮每个人的 GuildInfo 都变了,下单人也在内")
	assert.Equal(t, []scenepb.SyncDomain{syncGuild}, rec.calls[0].domains)
	pushes := n.pushesOf(pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_CHANGED)
	require.Len(t, pushes, 1)
	assert.Equal(t, 1, n.total(), "只推一条")
	assert.Equal(t, uint64(9), pushes[0].change.GetGuildId())
	assert.Zero(t, pushes[0].change.GetActorPlayerId(), "后台终结没有操作者")
	assert.Equal(t, uint64(42), pushes[0].change.GetTargetPlayerId())
	assert.Equal(t, []uint64{42, 43, 44}, pushes[0].recipients, "下单人手上没有回包,也要推")
}

// TestFanOutEmblemChanged_SyncDeliverySkipsBuyerPush:当场到账的那一笔,下单人手上有回包,推送不含他;
// 摘要照样 bump 全帮(回包可能在断线时丢)。
func TestFanOutEmblemChanged_SyncDeliverySkipsBuyerPush(t *testing.T) {
	n, rec := &recordingNotifier{}, &recordingSyncBumper{}
	l := NewGuildLogic(nil, nil, nil, nil, WithNotifier(n), WithSyncBumper(rec))
	g := activityGuild(1, 42, 43, 44)

	l.fanOutEmblemChanged(withSyncDelivery(context.Background()), &g, 42)

	require.Equal(t, 1, rec.count())
	assert.Equal(t, []uint64{42, 43, 44}, rec.calls[0].players, "摘要含下单人")
	assert.Equal(t, []scenepb.SyncDomain{syncGuild}, rec.calls[0].domains)
	pushes := n.pushesOf(pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_CHANGED)
	require.Len(t, pushes, 1)
	assert.Equal(t, 1, n.total(), "只推一条")
	assert.Equal(t, uint64(42), pushes[0].change.GetActorPlayerId())
	assert.Zero(t, pushes[0].change.GetTargetPlayerId())
	assert.Equal(t, []uint64{43, 44}, pushes[0].recipients, "操作者不在收件人里")
}

// TestFanOutEmblemChanged_BuyerLeftBeforeLanding:买断在途时下单人已经离帮(转让帮主后退帮),之后才到账 ——
// 徽记照样是这个帮的,告诉现在还在帮里的人;收件人取终结之后的成员,已经不在帮里的下单人不在其中。
func TestFanOutEmblemChanged_BuyerLeftBeforeLanding(t *testing.T) {
	n, rec := &recordingNotifier{}, &recordingSyncBumper{}
	l := NewGuildLogic(nil, nil, nil, nil, WithNotifier(n), WithSyncBumper(rec))
	g := activityGuild(1, 43, 44)

	l.fanOutEmblemChanged(context.Background(), &g, 42)

	require.Equal(t, 1, rec.count())
	assert.Equal(t, []uint64{43, 44}, rec.calls[0].players)
	pushes := n.pushesOf(pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_CHANGED)
	require.Len(t, pushes, 1)
	assert.Equal(t, []uint64{43, 44}, pushes[0].recipients)
	assert.Equal(t, uint64(42), pushes[0].change.GetTargetPlayerId())
}

// TestFanOutEmblemChanged_GuildGone:徽记置上之后、重读之前帮会解散了 —— 没有人可以告知。
// (扣到账时帮会已经不在的那一笔不走到这里,见 TestOnAssetFinalizedEmblemUnlock_ChargedButNotPlacedTellsOnlyTheBuyer。)
func TestFanOutEmblemChanged_GuildGone(t *testing.T) {
	n, rec := &recordingNotifier{}, &recordingSyncBumper{}
	l := NewGuildLogic(nil, nil, nil, nil, WithNotifier(n), WithSyncBumper(rec))

	l.fanOutEmblemChanged(context.Background(), nil, 42)

	assert.Zero(t, rec.count())
	assert.Zero(t, n.total())
}

// TestOnAssetFinalizedEmblemUnlock_NotChargedTellsOnlyTheBuyer:没扣成的买断,帮会没有变 —— 不扇出、不推 EMBLEM_CHANGED;
// 异步(后台循环)终结时只给下单人推 EMBLEM_UNLOCK_NOT_CHARGED,同步投递不推(回包里已有结局);只 bump 下单人自己的 GUILD。
// 这几条也不读帮会:repo 是 nil,读了就会 panic。
func TestOnAssetFinalizedEmblemUnlock_NotChargedTellsOnlyTheBuyer(t *testing.T) {
	for _, status := range []assetop.Status{assetop.StatusRejected, assetop.StatusAborted, assetop.StatusAbandoned} {
		for _, syncDelivery := range []bool{false, true} {
			n, rec := &recordingNotifier{}, &recordingSyncBumper{}
			l := NewGuildLogic(nil, nil, nil, nil, WithNotifier(n), WithSyncBumper(rec))
			ctx := context.Background()
			if syncDelivery {
				ctx = withSyncDelivery(ctx)
			}

			l.OnAssetFinalized(ctx, emblemFinalized(status))

			require.Equal(t, 1, rec.count(), "status=%d sync=%t", status, syncDelivery)
			assert.Equal(t, []uint64{42}, rec.calls[0].players, "只 bump 下单人")
			assert.Equal(t, []scenepb.SyncDomain{syncGuild}, rec.calls[0].domains)
			if syncDelivery {
				assert.Zero(t, n.total(), "status=%d sync=%t", status, syncDelivery)
			} else {
				pushes := n.pushesOf(pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_UNLOCK_NOT_CHARGED)
				require.Len(t, pushes, 1, "status=%d sync=%t", status, syncDelivery)
				assert.Equal(t, 1, n.total(), "status=%d sync=%t", status, syncDelivery)
				assert.Equal(t, []uint64{42}, pushes[0].recipients)
				assert.Equal(t, uint64(42), pushes[0].change.GetTargetPlayerId())
			}
		}
	}
}

// TestOnAssetFinalizedEmblemUnlock_PartialChargeIsLeftToManualCompensation:只扣到一部分灵石 —— 徽记没解锁
// (对侧账不做),这一笔转人工补偿(assetop 记 ERROR)。不推"没扣成":灵石确实扣了一部分,那句话是错的;
// 也不推"已解锁"。下单人自己的 GUILD 照常 bump;不读帮会(repo 是 nil)。
func TestOnAssetFinalizedEmblemUnlock_PartialChargeIsLeftToManualCompensation(t *testing.T) {
	n, rec := &recordingNotifier{}, &recordingSyncBumper{}
	l := NewGuildLogic(nil, nil, nil, nil, WithNotifier(n), WithSyncBumper(rec))

	l.OnAssetFinalized(context.Background(), emblemFinalized(assetop.StatusAppliedPartial))

	require.Equal(t, 1, rec.count())
	assert.Equal(t, []uint64{42}, rec.calls[0].players)
	assert.Zero(t, n.total())
}

// TestOnAssetFinalizedEmblemUnlock_AppliedWithoutRepoDoesNotPanic:提交之后的回调不能 panic。
// repo 没接线(只有单测会这样)时丢掉全帮那一份并记 ERROR;下单人自己的 bump 在这之前已经发出。
func TestOnAssetFinalizedEmblemUnlock_AppliedWithoutRepoDoesNotPanic(t *testing.T) {
	n, rec := &recordingNotifier{}, &recordingSyncBumper{}
	l := NewGuildLogic(nil, nil, nil, nil, WithNotifier(n), WithSyncBumper(rec))

	require.NotPanics(t, func() {
		l.OnAssetFinalized(context.Background(), emblemFinalized(assetop.StatusApplied))
	})

	require.Equal(t, 1, rec.count())
	assert.Equal(t, []uint64{42}, rec.calls[0].players)
	assert.Zero(t, n.total())
}

// TestOnAssetFinalizedEmblemUnlock_ChargedButNotPlacedTellsOnlyTheBuyer:灵石扣到了账、徽记却没置上(数据层已记待退款行,
// EmblemRefundOwed)—— 帮会没有变,不扇出、不推「帮徽已更换」;也不推「没扣成」(灵石此刻确实扣走了)。
// 后台终结时只给下单人推「没解锁、正在退款」,同步投递不推(回包带着原因);只 bump 下单人自己的 GUILD。
// 帮会特意留在缓存里(编号无效的那一种,帮会还在):2026-12-19 之前这一笔会读到成员、给全帮推一条「帮徽已更换」。
// 同一份缓存下真正置上的那一笔照常扇出,证明前面的"不推"不是因为读不到帮会。
func TestOnAssetFinalizedEmblemUnlock_ChargedButNotPlacedTellsOnlyTheBuyer(t *testing.T) {
	repo, mr := newCacheOnlyRepo(t)
	seedGuild(t, mr, activityGuild(1, 42, 43, 44), 0)
	n, rec := &recordingNotifier{}, &recordingSyncBumper{}
	l := NewGuildLogic(repo, nil, nil, nil, WithNotifier(n), WithSyncBumper(rec))
	notPlaced := emblemFinalized(assetop.StatusApplied)
	notPlaced.EmblemRefundOwed = true

	l.OnAssetFinalized(withSyncDelivery(context.Background()), notPlaced)

	assert.Zero(t, n.total(), "当场终结的,结局在回包里")

	l.OnAssetFinalized(context.Background(), notPlaced)

	require.Equal(t, 2, rec.count())
	assert.Equal(t, []uint64{42}, rec.calls[0].players, "只 bump 下单人,不 bump 全帮")
	assert.Equal(t, []uint64{42}, rec.calls[1].players, "只 bump 下单人,不 bump 全帮")
	refunding := n.pushesOf(pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_UNLOCK_REFUNDING)
	require.Len(t, refunding, 1)
	assert.Equal(t, 1, n.total(), "帮会没有变:不推「帮徽已更换」,也不推「没扣成」")
	assert.Equal(t, []uint64{42}, refunding[0].recipients)
	assert.Equal(t, uint64(42), refunding[0].change.GetTargetPlayerId())

	l.OnAssetFinalized(context.Background(), emblemFinalized(assetop.StatusApplied))

	pushes := n.pushesOf(pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_CHANGED)
	require.Len(t, pushes, 1, "真正置上的那一笔照常告诉全帮")
	assert.Equal(t, []uint64{42, 43, 44}, pushes[0].recipients)
}
