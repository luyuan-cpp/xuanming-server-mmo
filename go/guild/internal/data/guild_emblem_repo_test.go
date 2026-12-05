package data

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"guild/internal/constants"
	assetpb "proto/common/asset"
	rollbackpb "proto/common/rollback"
	pb "proto/guild"
	"shared/assetop"
)

// 帮徽买断的回归。真库用例的门控与夹具同 economy_repo_test.go(openEconomyFixture);没配库时 Skip,Skip 不代表通过。

// econEmblemUnlockPayload 是买断扣款的资产包(180 灵石)。
func econEmblemUnlockPayload(t *testing.T) []byte {
	t.Helper()
	payload, err := proto.Marshal(&assetpb.AssetBundle{
		Currencies: []*assetpb.CurrencyAmount{{CurrencyType: 1, Amount: 180}},
	})
	require.NoError(t, err)
	return payload
}

// econEmblemUnlock 造一笔帮主个人灵石买断徽记的预留入参(180 灵石)。
func econEmblemUnlock(t *testing.T, opID, leader, guildID uint64, emblemID uint32, clientRequestID, now uint64) EmblemUnlockReserve {
	t.Helper()
	return EmblemUnlockReserve{
		OpID: opID, PlayerID: leader, GuildID: guildID, EmblemID: emblemID,
		DeadlineMs: now + econDeadlineMs, LeaseUntilMs: now + econLeaseMs, LeaseToken: opID | 1<<62,
		NowMs: now, Payload: econEmblemUnlockPayload(t), ClientRequestID: clientRequestID,
	}
}

func econUnlockedEmblemBits(t *testing.T, f econFixture, guildID uint64) uint64 {
	t.Helper()
	var bits uint64
	require.NoError(t, f.db.QueryRowContext(f.ctx, "SELECT unlocked_emblem_bits FROM guild WHERE guild_id=?", guildID).Scan(&bits))
	return bits
}

// TestReserveGuildEmblemUnlock_OnePendingUnlockPerEmblem:同一枚徽记只许有一笔在途买断。
// 解锁位在灵石扣款到账时才置上;不拦的话第一笔还没有结局时换一个 client_request_id 再下一单,两笔都会扣到真实灵石,
// 位图却只置一次,第二笔白扣且没有退回路径(数据覆写审计 r2 第 5 轮)。
func TestReserveGuildEmblemUnlock_OnePendingUnlockPerEmblem(t *testing.T) {
	f := openEconomyFixture(t)
	const (
		guildID   uint64 = 7591
		leader    uint64 = 8591
		zone      uint32 = 3
		emblem    uint32 = 2
		emblemBit uint64 = 1 << (emblem - 1)
	)
	seedManagedGuild(t, f.ctx, f.db, guildID, zone, 1, 50, leader, nil)

	first := econEmblemUnlock(t, 9_590_001, leader, guildID, emblem, 501, testNowMs)
	_, err := f.econ.ReserveGuildEmblemUnlock(f.ctx, first)
	require.NoError(t, err)

	// 第一笔在途:同一枚徽记换一个请求号再买,拒绝,什么都不落。
	second := econEmblemUnlock(t, 9_590_002, leader, guildID, emblem, 502, testNowMs+1)
	_, err = f.econ.ReserveGuildEmblemUnlock(f.ctx, second)
	require.ErrorIs(t, err, ErrGuildEmblemUnlockPending)
	assert.Equal(t, 1, econOpCountInRange(t, f, 9_590_001, 9_590_099), "第二笔不落指令,不会再扣一次灵石")
	assert.Equal(t, uint64(2), econNextSeq(t, f, leader, assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_DEBIT), "被拒的预留不前进 seq")

	// 别的徽记不受影响。
	other := econEmblemUnlock(t, 9_590_003, leader, guildID, 5, 503, testNowMs+2)
	_, err = f.econ.ReserveGuildEmblemUnlock(f.ctx, other)
	require.NoError(t, err)

	// 第一笔没扣成:不解锁,这枚徽记可以重新买。
	finalized, err := f.store.Finalize(f.ctx, assetop.Op{OpID: first.OpID, PlayerID: leader},
		assetop.StatusRejected, econRejectedResult(), testNowMs+3)
	require.NoError(t, err)
	require.True(t, finalized)
	assert.Zero(t, econUnlockedEmblemBits(t, f, guildID)&emblemBit, "没扣成不解锁")
	retry := econEmblemUnlock(t, 9_590_004, leader, guildID, emblem, 504, testNowMs+4)
	_, err = f.econ.ReserveGuildEmblemUnlock(f.ctx, retry)
	require.NoError(t, err)

	// 重买的这一笔到账:置解锁位;此后再买回「已解锁」,不再是「在途」。
	finalized, err = f.store.Finalize(f.ctx, assetop.Op{OpID: retry.OpID, PlayerID: leader},
		assetop.StatusApplied, econAppliedResult(), testNowMs+5)
	require.NoError(t, err)
	require.True(t, finalized)
	assert.NotZero(t, econUnlockedEmblemBits(t, f, guildID)&emblemBit, "到账置解锁位")
	again := econEmblemUnlock(t, 9_590_005, leader, guildID, emblem, 505, testNowMs+6)
	_, err = f.econ.ReserveGuildEmblemUnlock(f.ctx, again)
	require.ErrorIs(t, err, ErrGuildEmblemAlreadyUnlocked)
}

// TestDisbandGuild_AcceleratesPendingEmblemUnlocks:解散把本帮在途买断的截止提前到 now,重投循环下一轮改发中止,
// scene 还没扣的那一笔不再扣(数据覆写审计 r2-guild#3:帮会行删掉之后,扣款到账也无处置解锁位)。
// 候选按帮会找:下单的人已经不在帮里的那一笔一样提前;别的帮的买断不动。中止落定后指令正常终结,不算 orphan。
func TestDisbandGuild_AcceleratesPendingEmblemUnlocks(t *testing.T) {
	f := openEconomyFixture(t)
	orphans := econCaptureOrphans(t)
	const (
		guildID     uint64 = 7593
		otherGuild  uint64 = 7594
		leader      uint64 = 8593
		otherLeader uint64 = 8594
		formerBuyer uint64 = 8595 // 交接帮主后已退帮,名下还有一笔绑定本帮的在途买断
		zone        uint32 = 3

		formerBuyerOpID uint64 = 9_593_003
	)
	seedManagedGuild(t, f.ctx, f.db, guildID, zone, 1, 50, leader, nil)
	seedManagedGuild(t, f.ctx, f.db, otherGuild, zone, 1, 50, otherLeader, nil)

	own := econEmblemUnlock(t, 9_593_001, leader, guildID, 2, 531, testNowMs)
	_, err := f.econ.ReserveGuildEmblemUnlock(f.ctx, own)
	require.NoError(t, err)
	foreign := econEmblemUnlock(t, 9_593_002, otherLeader, otherGuild, 2, 532, testNowMs)
	_, err = f.econ.ReserveGuildEmblemUnlock(f.ctx, foreign)
	require.NoError(t, err)
	econInsertOp(t, f, &pb.GuildAssetOpRecord{
		OpId: formerBuyerOpID, PlayerId: formerBuyer, Stream: uint32(assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_DEBIT),
		Seq: 1, GuildId: guildID, Kind: pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_UNLOCK,
		Status:        pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING,
		NextAttemptMs: testNowMs + econLeaseMs, DeadlineMs: testNowMs + econDeadlineMs, Payload: econEmblemUnlockPayload(t),
		RefId: 5, RefCount: 1, CreatedMs: testNowMs, UpdatedMs: testNowMs,
		TxType: uint32(rollbackpb.TransactionType_TX_GUILD_EMBLEM_UNLOCK), StreamEpoch: testNowMs,
	})

	disbandAt := testNowMs + 100
	_, err = f.repo.DisbandGuild(f.ctx, guildID, leader, disbandAt)
	require.NoError(t, err)

	rec := econRecord(t, f, own.OpID)
	assert.Equal(t, pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING, rec.GetStatus(), "提前截止不终结指令,结局仍由 scene 的答复定")
	assert.Equal(t, disbandAt, rec.GetDeadlineMs(), "解散:在途买断的截止提前到 now")
	assert.Equal(t, disbandAt, rec.GetNextAttemptMs(), "next_attempt_ms 拉回 now")
	assert.Equal(t, own.LeaseUntilMs, rec.GetLeaseUntilMs(), "不抢租约")
	assert.Equal(t, disbandAt, econRecord(t, f, formerBuyerOpID).GetDeadlineMs(), "下单的人已不在帮里:候选按帮会找,一样提前")
	assert.Equal(t, foreign.DeadlineMs, econRecord(t, f, foreign.OpID).GetDeadlineMs(), "别的帮的买断不动")

	// 中止落定(scene 确认从未扣款):指令终结,没有 orphan,也没有要补偿的。
	finalized, err := f.store.Finalize(f.ctx, assetop.Op{OpID: own.OpID, PlayerID: leader}, assetop.StatusAborted,
		assetop.Result{Outcome: assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_REJECTED, Durable: true}, disbandAt+1)
	require.NoError(t, err)
	require.True(t, finalized)
	assert.Equal(t, pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_ABORTED, econRecord(t, f, own.OpID).GetStatus())
	assert.Empty(t, orphans())
}

// TestFinalizeEmblemUnlock_ChargedAfterGuildDisbanded:中止没赶上 —— scene 已经把灵石扣到账,终结时帮会行却不在了。
// 指令必须照常终结(报错只会让它永远停在 PENDING 反复重投,灵石也回不来),并且记到 orphan{emblem_unlock,guild_gone}:
// 修复前这条分支什么都不做,真实灵石白扣且不留任何痕迹(r2-guild#3)。提交后的 ERROR 日志是人工补偿的入口。
func TestFinalizeEmblemUnlock_ChargedAfterGuildDisbanded(t *testing.T) {
	f := openEconomyFixture(t)
	orphans := econCaptureOrphans(t)
	const (
		guildID uint64 = 7592
		leader  uint64 = 8592
		zone    uint32 = 3
	)
	seedManagedGuild(t, f.ctx, f.db, guildID, zone, 1, 50, leader, nil)
	unlock := econEmblemUnlock(t, 9_592_001, leader, guildID, 3, 521, testNowMs)
	_, err := f.econ.ReserveGuildEmblemUnlock(f.ctx, unlock)
	require.NoError(t, err)

	_, err = f.repo.DisbandGuild(f.ctx, guildID, leader, testNowMs+100)
	require.NoError(t, err)

	finalized, err := f.store.Finalize(f.ctx, assetop.Op{OpID: unlock.OpID, PlayerID: leader},
		assetop.StatusApplied, econAppliedResult(), testNowMs+101)
	require.NoError(t, err)
	require.True(t, finalized, "指令照常终结")
	assert.Equal(t, pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_APPLIED, econRecord(t, f, unlock.OpID).GetStatus())
	assert.Equal(t, []string{"emblem_unlock/guild_gone"}, orphans())

	// 同一个结局重放:CAS 落空,不再计第二次(否则一笔扣款会被当成两笔去补偿)。
	finalized, err = f.store.Finalize(f.ctx, assetop.Op{OpID: unlock.OpID, PlayerID: leader},
		assetop.StatusApplied, econAppliedResult(), testNowMs+102)
	require.NoError(t, err)
	assert.False(t, finalized)
	assert.Len(t, orphans(), 1, "同一笔只计一次")
}

// TestApplyCounterparty_EmblemUnlockWithNowhereToLand:灵石扣到账而解锁位置不上的情形都记 orphan 并标要人工补偿;
// 没扣成的结局不欠任何人。不连库:tx 为 nil,走到任何一条 SQL 都会 panic,顺带钉住这些分支一条语句都不发。
func TestApplyCounterparty_EmblemUnlockWithNowhereToLand(t *testing.T) {
	unlock := assetOpImmutable{
		OpID: 1, PlayerID: 2, GuildID: 3, RefID: 2, RefCount: 1,
		Kind: pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_UNLOCK,
	}
	cases := []struct {
		name     string
		emblemID uint32
		locks    counterpartyLocks
		what     string
	}{
		{"帮会已解散", 2, counterpartyLocks{}, orphanWhatGuildGone},
		{"徽记编号为 0", 0, counterpartyLocks{guildOK: true}, orphanWhatEmblemUnknown},
		{"徽记编号超出位图", constants.MaxGuildEmblemID + 1, counterpartyLocks{guildOK: true}, orphanWhatEmblemUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := unlock
			row.RefID = tc.emblemID
			out, err := applyCounterparty(context.Background(), nil, row, assetop.StatusApplied, tc.locks, testNowMs)
			require.NoError(t, err)
			assert.Equal(t, counterpartyOutcome{orphanKind: orphanKindEmblemUnlock, orphanWhat: tc.what, compensationOwed: true}, out)
		})
	}

	for _, status := range []assetop.Status{
		assetop.StatusRejected, assetop.StatusAborted, assetop.StatusAbandoned, assetop.StatusAppliedPartial,
	} {
		out, err := applyCounterparty(context.Background(), nil, unlock, status, counterpartyLocks{}, testNowMs)
		require.NoError(t, err)
		assert.Equal(t, counterpartyOutcome{}, out, "%s:灵石没扣成(或部分到账另走人工),不记 orphan", status)
	}
}
