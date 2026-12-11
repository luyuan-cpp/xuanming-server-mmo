//go:build integration

package logic

// 帮徽买断原额退回的端到端用例(fair-monetization-v2-asset-seams.md §1.4)。夹具同 economy_flow_integration_test.go
// (newEconomyFlowEnv:一次性真库 + 替身 scene);GUILD_TEST_MYSQL_DSN 未设即 Skip,Skip 不代表通过。
// 终结事务记下待退款行的那一步由 data 包的 TestFinalizeEmblemUnlock_ChargedAfterGuildDisbanded 钉住,这里从那一行起步。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"guild/internal/data"
	assetpb "proto/common/asset"
	rollbackpb "proto/common/rollback"
	pb "proto/guild"
	"shared/assetop"
)

// TestEconomyFlowEmblemRefundOwedIsRefundedOnce:一行待退款 → 循环发号并转成一条 GUILD_CREDIT 退款指令 →
// 重投循环把原扣款包退给下单人 → 只推他本人一条 DELIVERY_DONE(客户端重拉背包)。再跑一轮循环什么都不做。
func TestEconomyFlowEmblemRefundOwedIsRefundedOnce(t *testing.T) {
	const (
		buyer        uint64 = 6101
		purchaseOpID uint64 = 880_001 // 低于替身发号器的起点 900_000,不与退款指令号撞
		emblemID     uint32 = 3
	)
	env := newEconomyFlowEnv(t, 4)
	ctx := context.Background()
	payload, err := proto.Marshal(&assetpb.AssetBundle{
		Currencies: []*assetpb.CurrencyAmount{{CurrencyType: 1, Amount: 180}},
	})
	require.NoError(t, err)
	_, err = env.db.ExecContext(ctx,
		"INSERT INTO guild_emblem_refund_owed (player_id, purchase_op_id, guild_id, emblem_id, payload, created_ms) VALUES (?,?,?,?,?,?)",
		buyer, purchaseOpID, flowGuildID, emblemID, payload, uint64(env.clock.Now().UnixMilli()))
	require.NoError(t, err)

	cursor, stats := env.logic.convertEmblemRefundOwed(ctx, data.EmblemRefundOwedCursor{})
	assert.Equal(t, emblemRefundOwedStats{scanned: 1, converted: 1}, stats)
	assert.Equal(t, data.EmblemRefundOwedCursor{}, cursor, "读到表尾回到表头")

	var (
		refundOpID      uint64
		stream, txType  uint32
		status          int32
		refundedPayload []byte
	)
	require.NoError(t, env.db.QueryRowContext(ctx,
		"SELECT op_id, stream, tx_type, status, payload FROM guild_asset_op WHERE player_id = ? AND kind = ?",
		buyer, int32(pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_REFUND)).Scan(&refundOpID, &stream, &txType, &status, &refundedPayload))
	assert.Equal(t, uint32(assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT), stream)
	assert.Equal(t, uint32(rollbackpb.TransactionType_TX_GUILD_EMBLEM_REFUND), txType)
	assert.Equal(t, int32(pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING), status)
	assert.Equal(t, payload, refundedPayload, "原额退回")
	var owedLeft int
	require.NoError(t, env.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM guild_emblem_refund_owed").Scan(&owedLeft))
	assert.Zero(t, owedLeft, "待退款行与插指令同一事务删掉")

	env.scene.answer(always(flowApplied))
	assert.Equal(t, 1, env.loop.Tick(ctx), "退款指令立刻可领,不持租约")
	st, _ := env.opStatus(t, refundOpID)
	assert.Equal(t, pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_APPLIED, st)
	assert.Equal(t, []assetop.RPC{assetop.RPCCredit}, env.scene.callsFor(refundOpID), "退款走入账")
	pushes := env.notifier.pushesOf(pb.GuildChangeKind_GUILD_CHANGE_KIND_DELIVERY_DONE)
	require.Len(t, pushes, 1)
	assert.Equal(t, []uint64{buyer}, pushes[0].recipients, "只推下单人")
	assert.Equal(t, buyer, pushes[0].change.GetTargetPlayerId())

	_, stats = env.logic.convertEmblemRefundOwed(ctx, data.EmblemRefundOwedCursor{})
	assert.Equal(t, emblemRefundOwedStats{}, stats, "没有可转的行:不发号、不插指令")
	assert.Equal(t, 1, env.opCountOf(t, buyer), "同一笔买断至多一条退款指令")
}
