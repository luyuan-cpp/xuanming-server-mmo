package data

// 帮战追杀令与灵脉结算的真库用例(数据覆写审计 r2 第 4 轮 r2-gw#1~#3;设计见
// docs/planning/guild-play-v2-implementation-plan.md 末节「帮战追杀令与灵脉结算的数据一致性定案」)。
//
// GUILD_TEST_MYSQL_DSN 未设即 Skip(与 economy_repo_test.go 同一套夹具:库名只许 guild_test / guild_it_<pid>_<n>,
// 每个用例经 schemamigrate 重建全部表)。规则本身的组合在 war/rules_test.go 里纯函数覆盖,这里只验「同一事务里真的这样写了库」:
// 第 7 步目标不符不动追杀令、撕单两半的去向、日上限时整笔不转移、到期收尾重复跑只退一次、灵脉快照不一致回冲突。
// 第 2 层奖励对齐策划表之后(2026-12-07)另验:追杀 / 反杀奖励同事务入账、AI 局不碰连胜、首人个人态与约战行的锁内复核、
// 约战收官的结算宽限、递减用的近期对局查询。
//
// 时间一律 testNowMs 派生,不读墙钟。

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	assetpb "proto/common/asset"
	rollbackpb "proto/common/rollback"
	pb "proto/guild"
	"shared/assetop"
	"shared/currencytype"
	"shared/gameday"
	"shared/workshard"

	"guild/internal/constants"
	"guild/internal/war"
)

const (
	warTestZone        uint32 = 7
	warTestIssuerGuild uint64 = 9100
	warTestHunterGuild uint64 = 9200
	warTestTargetGuild uint64 = 9300
	warTestIssuer      uint64 = 9101
	warTestHunter      uint64 = 9201
	warTestHunter2     uint64 = 9202
	warTestTarget      uint64 = 9301
	warTestBounty      uint64 = 77001
	warTestRewardOp    uint64 = 880001
	warTestRefundOp    uint64 = 880002
)

var warTestWeekKey = gameday.WeekKey(time.UnixMilli(int64(testNowMs)))

type warFixture struct {
	econFixture
	war *WarRepo
}

// openWarFixture 建三个帮:发单帮(发布者)、猎手帮(两名猎手)、目标帮(目标)。资金全 0。
func openWarFixture(t *testing.T) warFixture {
	t.Helper()
	f := openEconomyFixture(t)
	repo, err := NewWarRepo(f.repo)
	require.NoError(t, err)
	seedManagedGuild(t, f.ctx, f.db, warTestIssuerGuild, warTestZone, 1, 30, warTestIssuer, nil)
	seedManagedGuild(t, f.ctx, f.db, warTestHunterGuild, warTestZone, 1, 30, warTestHunter,
		map[uint64]uint32{warTestHunter2: constants.RoleMember})
	seedManagedGuild(t, f.ctx, f.db, warTestTargetGuild, warTestZone, 1, 30, warTestTarget, nil)
	return warFixture{econFixture: f, war: repo}
}

// warTestWeeklySilver 与线上配表同值:每人每周 30,000 两全额,之后 20%,45,000 封顶。
var warTestWeeklySilver = war.WeeklySilverRule{SoftCap: 30000, DiminishedPermyriad: 2000, HardCap: 45000}

func warSilverBundle(silver uint64) ([]byte, error) {
	return proto.Marshal(&assetpb.AssetBundle{Currencies: []*assetpb.CurrencyAmount{{CurrencyType: currencytype.Gold, Amount: silver}}})
}

// warSeedLeylines 建好本区全部灵脉行。
func warSeedLeylines(t *testing.T, f warFixture) {
	t.Helper()
	_, err := f.war.EnsureZoneLeylines(f.ctx, warTestZone, testNowMs)
	require.NoError(t, err)
}

// warSeedBounty 直接插一张追杀令(绕开 PostBounty 的预扣流程,夹具要的是「已经 ACTIVE」的行)。
func warSeedBounty(t *testing.T, f warFixture, rec *pb.GuildWarBountyRecord) {
	t.Helper()
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_war_bounty (bounty_id,zone_id,issuer_player_id,issuer_guild_id,target_player_id,target_guild_id,tier,escrow_silver,public_board,status,escrow_op_id,counter_kills,last_counter_attacker_id,hunter_player_id,created_at_ms,expires_at_ms,resolved_at_ms,escrow_guild_funds) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		rec.GetBountyId(), rec.GetZoneId(), rec.GetIssuerPlayerId(), rec.GetIssuerGuildId(), rec.GetTargetPlayerId(), rec.GetTargetGuildId(),
		rec.GetTier(), rec.GetEscrowSilver(), rec.GetPublicBoard(), rec.GetStatus(), rec.GetEscrowOpId(), rec.GetCounterKills(),
		rec.GetLastCounterAttackerId(), rec.GetHunterPlayerId(), rec.GetCreatedAtMs(), rec.GetExpiresAtMs(), rec.GetResolvedAtMs(),
		rec.GetEscrowGuildFunds())
}

// warActiveSilverBounty:发单帮发的全区江湖榜银两档,托管 4501(奇数,钉住撕单取整),还有 1 小时到期。
func warActiveSilverBounty() *pb.GuildWarBountyRecord {
	return &pb.GuildWarBountyRecord{
		BountyId: warTestBounty, ZoneId: warTestZone,
		IssuerPlayerId: warTestIssuer, IssuerGuildId: warTestIssuerGuild,
		TargetPlayerId: warTestTarget, TargetGuildId: warTestTargetGuild,
		Tier:         uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_NORMAL_SILVER),
		EscrowSilver: 4501, PublicBoard: 1,
		Status:      uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE),
		CreatedAtMs: testNowMs - 3_600_000, ExpiresAtMs: testNowMs + 3_600_000,
	}
}

// warHuntInput 造一局「hunter 攻、defender 守」的追杀局结算输入:只带追杀令,不带战后奖励指令,便于数清本局插了哪些指令。
func warHuntInput(battleID, hunter, defender uint64, hunterWon bool) SettleWarBattleInput {
	outcome := uint32(2)
	if hunterWon {
		outcome = 1
	}
	return SettleWarBattleInput{
		Record: &pb.GuildWarBattleRecord{
			BattleId: battleID, ZoneId: warTestZone,
			WarBattleKind:   uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_BOUNTY_HUNT),
			BountyId:        warTestBounty,
			AttackerGuildId: warTestHunterGuild, DefenderGuildId: warTestTargetGuild,
			Outcome: outcome, TotalRounds: 6, DiminishPercent: 100,
			SummaryPayload: []byte("{}"), FinishedAtMs: testNowMs,
		},
		WeekKey: warTestWeekKey, DayKey: econDayKey, NowMs: testNowMs,
		ProtectSec: 10, PeaceCooldownSec: 60, BountyProtectSec: 1800, DailyPayoutLimit: 5,
		PlayerCredits: []PlayerSettlementCredit{
			{PlayerID: hunter, GuildID: warTestHunterGuild, TeamIndex: 0, Won: hunterWon, OpponentID: defender},
			{PlayerID: defender, GuildID: warTestTargetGuild, TeamIndex: 1, Won: !hunterWon, OpponentID: hunter},
		},
		BountyID: warTestBounty,
		BountyFacts: war.BountyFacts{
			WarBattleKind: pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_BOUNTY_HUNT,
			ZoneID:        warTestZone, HunterGuildID: warTestHunterGuild, HunterID: hunter, TargetID: defender,
			HunterWon: hunterWon, TargetWon: !hunterWon, CounterKillTear: 2, NowMs: testNowMs,
		},
		BountyRewardOpID: warTestRewardOp, BountyRefundOpID: warTestRefundOp,
		WeeklySilver: warTestWeeklySilver, BuildSilverBundle: warSilverBundle,
		LeaseUntilMs: testNowMs + econLeaseMs, LeaseToken: battleID,
	}
}

func warBounty(t *testing.T, f warFixture) *pb.GuildWarBountyRecord {
	t.Helper()
	b, err := f.war.GetBounty(f.ctx, warTestBounty)
	require.NoError(t, err)
	require.NotNil(t, b)
	return b
}

// warOpSilver 读一条指令,断言它是追杀令转账、交易类型是 wantTx(领赏 TX_GUILD_BOUNTY_PAYOUT;退发布人本金
// TX_GUILD_BOUNTY_REFUND,scene 不判获取封禁),返回收款人与银两数。
func warOpSilver(t *testing.T, f warFixture, opID uint64, wantTx rollbackpb.TransactionType) (playerID, silver uint64) {
	t.Helper()
	rec := econRecord(t, f.econFixture, opID)
	require.Equal(t, pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_BOUNTY_PAYOUT, rec.GetKind())
	require.Equal(t, uint32(wantTx), rec.GetTxType())
	require.Equal(t, uint32(assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT), rec.GetStream())
	var bundle assetpb.AssetBundle
	require.NoError(t, proto.Unmarshal(rec.GetPayload(), &bundle))
	require.Len(t, bundle.GetCurrencies(), 1)
	return rec.GetPlayerId(), bundle.GetCurrencies()[0].GetAmount()
}

func warBattleRows(t *testing.T, f warFixture, battleID uint64) int {
	t.Helper()
	var n int
	require.NoError(t, f.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM guild_war_battle WHERE battle_id=?", battleID).Scan(&n))
	return n
}

// TestGuildWarBountyColumnsCoverEveryProtoField:guildWarBountyColumns 是全部读路径共用的手写列清单(扫描顺序按它排)。
// 往 GuildWarBountyRecord 加字段却忘了同步,新列会永远读成零值(escrow_guild_funds 读成 0 = 公费档到期一分不退)。不连库。
func TestGuildWarBountyColumnsCoverEveryProtoField(t *testing.T) {
	fields := (&pb.GuildWarBountyRecord{}).ProtoReflect().Descriptor().Fields()
	want := make([]string, 0, fields.Len())
	for i := 0; i < fields.Len(); i++ {
		want = append(want, string(fields.Get(i).Name()))
	}
	require.Equal(t, want, econSplitColumns(guildWarBountyColumns), "guildWarBountyColumns 的列名与顺序必须与 GuildWarBountyRecord 的字段序逐一一致")
}

// 第 7 步(r2-gw#1):本局防守方不是追杀令目标 —— 带着别人的 bounty_id 打任意一局 —— 不动追杀令、不发赏金,本局其余照常落定。
func TestSettleWarBattle_BountyTargetMismatchLeavesBountyActive(t *testing.T) {
	f := openWarFixture(t)
	warSeedBounty(t, f, warActiveSilverBounty())
	const bystander uint64 = 9302
	seedMemberRow(t, f.ctx, f.db, warTestTargetGuild, bystander, constants.RoleMember)

	out, err := f.war.SettleWarBattle(f.ctx, warHuntInput(5001, warTestHunter, bystander, true))
	require.NoError(t, err)
	assert.Zero(t, out.BountyTag)
	assert.Zero(t, out.BountyResolution, "没动追杀令:提交结果里没有去向,调用方不播结案")
	assert.Zero(t, out.BountyIssuerGuildID)
	assert.Empty(t, out.CreatedOps)
	assert.False(t, econOpExists(t, f.econFixture, warTestRewardOp), "目标不符不得发赏金")

	b := warBounty(t, f)
	assert.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE), b.GetStatus())
	assert.Zero(t, b.GetHunterPlayerId())
	assert.Equal(t, 1, warBattleRows(t, f, 5001), "这一局的其余结算照常提交")
}

// 追杀成功:销单、给猎手插领赏指令、占当日领赏次数、给目标 30 分钟免再挂保护,全在结算事务里一次提交(r2-gw#2)。
func TestSettleWarBattle_BountyHuntedPaysHunterInTheSameTransaction(t *testing.T) {
	f := openWarFixture(t)
	warSeedBounty(t, f, warActiveSilverBounty())

	out, err := f.war.SettleWarBattle(f.ctx, warHuntInput(5002, warTestHunter, warTestTarget, true))
	require.NoError(t, err)
	assert.Equal(t, war.BountyTagHunted, out.BountyTag)
	assert.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED), out.BountyResolution.Status, "提交结果带回写进库的去向(结案播报的判据)")
	assert.Equal(t, uint64(4501), out.BountyResolution.RewardSilver)
	assert.Equal(t, warTestIssuerGuild, out.BountyIssuerGuildID)
	require.Len(t, out.CreatedOps, 1)

	b := warBounty(t, f)
	assert.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED), b.GetStatus())
	assert.Equal(t, warTestHunter, b.GetHunterPlayerId())
	to, silver := warOpSilver(t, f, warTestRewardOp, rollbackpb.TransactionType_TX_GUILD_BOUNTY_PAYOUT)
	assert.Equal(t, warTestHunter, to)
	assert.Equal(t, uint64(4501), silver)
	assert.False(t, econOpExists(t, f.econFixture, warTestRefundOp), "追杀成功不退发布者")
	used, _ := econCounterUsed(t, f.econFixture, warTestHunter, pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT, bountyPayoutCounterRefID, econDayKey)
	assert.Equal(t, uint32(1), used)
	st, err := f.war.GetPlayerWarState(f.ctx, warTestTarget, warTestZone, warTestWeekKey)
	require.NoError(t, err)
	assert.Equal(t, testNowMs+1800*1000, st.GetBountyProtectUntilMs())

	// 追杀成功奖励(war.BountyHuntBonus:+100 帮贡 / +200 帮会资金 / +25 战功)同事务记给猎手与他这一局所在的帮。
	total, _, _ := econContribution(t, f.econFixture, warTestHunterGuild, warTestHunter)
	assert.Equal(t, uint64(100), total)
	assert.Equal(t, uint64(200), econFunds(t, f.econFixture, warTestHunterGuild))
	prog, err := f.war.GetWeeklyProgress(f.ctx, warTestHunterGuild, warTestWeekKey)
	require.NoError(t, err)
	assert.Equal(t, uint64(25), prog.GetGuildMerit())
	hunterSt, err := f.war.GetPlayerWarState(f.ctx, warTestHunter, warTestZone, warTestWeekKey)
	require.NoError(t, err)
	assert.Equal(t, uint64(25), hunterSt.GetWeeklyMerit())
	rec, err := f.war.GetWarBattle(f.ctx, 5002)
	require.NoError(t, err)
	assert.Equal(t, war.BountyTagHunted, rec.GetBountyOutcomeTag())
	assert.Equal(t, uint64(100), rec.GetJackpotContribution(), "对局记录的额外奖励几列是猎手这一局拿到的全部额外奖励")
	assert.Equal(t, uint64(4501), rec.GetJackpotSilver())
	assert.Equal(t, uint64(25), rec.GetJackpotMerit())
	assert.Equal(t, uint64(200), rec.GetAttackerFunds())

	// Kafka 重投同一局:幂等闸门挡住,不重复发赏金。
	_, err = f.war.SettleWarBattle(f.ctx, warHuntInput(5002, warTestHunter, warTestTarget, true))
	require.ErrorIs(t, err, ErrWarBattleAlreadyDone)
}

// 撕单两半去向(r2-gw#2):银两档一半(向下取整)给目标、其余退给发布者本人,两条指令与撕单同事务。撕单那一次也是一次反杀:
// 目标的那一半托管与反杀赏金(3,000)合成一条领赏指令。
func TestSettleWarBattle_BountyTornSplitsSilverBetweenTargetAndIssuer(t *testing.T) {
	f := openWarFixture(t)
	b := warActiveSilverBounty()
	b.CounterKills, b.LastCounterAttackerId = 1, warTestHunter // 已被第一名追兵反杀过
	warSeedBounty(t, f, b)

	out, err := f.war.SettleWarBattle(f.ctx, warHuntInput(5003, warTestHunter2, warTestTarget, false))
	require.NoError(t, err)
	assert.Equal(t, war.BountyTagTorn, out.BountyTag)
	assert.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_TORN_BY_TARGET), out.BountyResolution.Status)
	assert.Equal(t, uint64(2250), out.BountyResolution.RewardSilver)
	assert.Equal(t, warTestIssuerGuild, out.BountyIssuerGuildID)
	require.Len(t, out.CreatedOps, 2)

	assert.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_TORN_BY_TARGET), warBounty(t, f).GetStatus())
	toTarget, payout := warOpSilver(t, f, warTestRewardOp, rollbackpb.TransactionType_TX_GUILD_BOUNTY_PAYOUT)
	assert.Equal(t, warTestTarget, toTarget)
	assert.Equal(t, uint64(2250+3000), payout, "托管的一半加反杀赏金")
	toIssuer, rest := warOpSilver(t, f, warTestRefundOp, rollbackpb.TransactionType_TX_GUILD_BOUNTY_REFUND)
	assert.Equal(t, warTestIssuer, toIssuer)
	assert.Equal(t, uint64(2251), rest)
	assert.Equal(t, uint64(4501), out.BountyResolution.RewardSilver+rest, "托管两半合计等于托管")
	assert.Equal(t, uint64(150), econFunds(t, f.econFixture, warTestTargetGuild), "反杀赏金的帮会资金给目标这一局所在的帮")
}

// 公费档撕单:目标拿系统赏金池的一半银两,发单帮按实付资金退回一半(帮会资金,同事务),不退银两。
func TestSettleWarBattle_PublicBountyTornRefundsHalfTheFundsToIssuerGuild(t *testing.T) {
	f := openWarFixture(t)
	b := warActiveSilverBounty()
	b.Tier = uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC)
	b.EscrowSilver, b.EscrowGuildFunds = 6000, 2000
	b.CounterKills, b.LastCounterAttackerId = 1, warTestHunter
	warSeedBounty(t, f, b)
	before := econFunds(t, f.econFixture, warTestIssuerGuild)

	_, err := f.war.SettleWarBattle(f.ctx, warHuntInput(5004, warTestHunter2, warTestTarget, false))
	require.NoError(t, err)
	toTarget, payout := warOpSilver(t, f, warTestRewardOp, rollbackpb.TransactionType_TX_GUILD_BOUNTY_PAYOUT)
	assert.Equal(t, warTestTarget, toTarget)
	assert.Equal(t, uint64(3000+3000), payout, "系统赏金池的一半加反杀赏金")
	assert.False(t, econOpExists(t, f.econFixture, warTestRefundOp), "公费档不退银两")
	assert.Equal(t, before+1000, econFunds(t, f.econFixture, warTestIssuerGuild))
}

// 日上限(r2-gw#2):领赏人当日已领满就整笔不转移 —— 追杀令保持 ACTIVE、反杀数不加、不插指令,本局其余结算照常。
func TestSettleWarBattle_BountyPayoutLimitKeepsBountyAndEscrow(t *testing.T) {
	f := openWarFixture(t)
	warSeedBounty(t, f, warActiveSilverBounty())
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_daily_counter (player_id, counter_kind, ref_id, period_key, used_count, updated_ms) VALUES (?,?,?,?,?,?)",
		warTestHunter, int32(pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT), bountyPayoutCounterRefID, econDayKey, 5, testNowMs)

	out, err := f.war.SettleWarBattle(f.ctx, warHuntInput(5005, warTestHunter, warTestTarget, true))
	require.NoError(t, err)
	assert.Equal(t, warTestHunter, out.BountyHeldRecipientID)
	assert.Zero(t, out.BountyTag)
	assert.Zero(t, out.BountyResolution, "整笔不转移:没有结案,不播")
	assert.Empty(t, out.CreatedOps)
	b := warBounty(t, f)
	assert.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE), b.GetStatus())
	assert.Zero(t, b.GetHunterPlayerId())
	used, _ := econCounterUsed(t, f.econFixture, warTestHunter, pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT, bountyPayoutCounterRefID, econDayKey)
	assert.Equal(t, uint32(5), used, "不转移就不占次数")
	assert.Equal(t, 1, warBattleRows(t, f, 5005))
}

// 到期收尾(r2-gw#2):置 EXPIRED 并原路退回托管;同一张再跑一次(多副本并发、下一轮重扫)只退一次。
func TestExpireBounty_RefundsSilverOnceAcrossRepeatedRuns(t *testing.T) {
	f := openWarFixture(t)
	b := warActiveSilverBounty()
	b.ExpiresAtMs = testNowMs - 1
	warSeedBounty(t, f, b)

	due, err := f.war.ListDueBounties(f.ctx, testNowMs, BountyExpiryCursor{}, 10)
	require.NoError(t, err)
	require.Len(t, due, 1)

	bundle, err := warSilverBundle(4501)
	require.NoError(t, err)
	res, err := f.war.ExpireBounty(f.ctx, ExpireBountyInput{Bounty: due[0], RefundOpID: warTestRefundOp, RefundBundle: bundle, NowMs: testNowMs})
	require.NoError(t, err)
	assert.True(t, res.Expired)
	require.True(t, res.HasOp)
	to, silver := warOpSilver(t, f, warTestRefundOp, rollbackpb.TransactionType_TX_GUILD_BOUNTY_REFUND)
	assert.Equal(t, warTestIssuer, to)
	assert.Equal(t, uint64(4501), silver)
	assert.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_EXPIRED), warBounty(t, f).GetStatus())

	// 第二个副本拿着同一份候选再收一次:锁内复核已不是 ACTIVE,整笔回滚,不插第二条退款。
	res, err = f.war.ExpireBounty(f.ctx, ExpireBountyInput{Bounty: due[0], RefundOpID: warTestRefundOp + 1, RefundBundle: bundle, NowMs: testNowMs})
	require.NoError(t, err)
	assert.False(t, res.Expired)
	assert.False(t, econOpExists(t, f.econFixture, warTestRefundOp+1))
	due, err = f.war.ListDueBounties(f.ctx, testNowMs, BountyExpiryCursor{}, 10)
	require.NoError(t, err)
	assert.Empty(t, due)
}

// 公费档到期退实扣的帮会资金,也只退一次;扣款还没终结(status=1)的不在候选里、也收不了。
func TestExpireBounty_PublicFundsRefundOnceAndPendingEscrowUntouched(t *testing.T) {
	f := openWarFixture(t)
	pub := warActiveSilverBounty()
	pub.Tier = uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC)
	pub.EscrowSilver, pub.EscrowGuildFunds = 6000, 2000
	pub.ExpiresAtMs = testNowMs - 1
	warSeedBounty(t, f, pub)
	pending := warActiveSilverBounty()
	pending.BountyId, pending.TargetPlayerId = warTestBounty+1, warTestHunter2
	pending.Status = uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_PENDING)
	pending.ExpiresAtMs = testNowMs - 1
	warSeedBounty(t, f, pending)
	before := econFunds(t, f.econFixture, warTestIssuerGuild)

	due, err := f.war.ListDueBounties(f.ctx, testNowMs, BountyExpiryCursor{}, 10)
	require.NoError(t, err)
	require.Len(t, due, 1, "status=1 的不在候选里")
	for i := 0; i < 2; i++ {
		res, err := f.war.ExpireBounty(f.ctx, ExpireBountyInput{Bounty: due[0], NowMs: testNowMs})
		require.NoError(t, err)
		assert.Equal(t, i == 0, res.Expired, "run %d", i)
		assert.False(t, res.HasOp, "公费档不插银两指令")
	}
	assert.Equal(t, before+2000, econFunds(t, f.econFixture, warTestIssuerGuild))

	res, err := f.war.ExpireBounty(f.ctx, ExpireBountyInput{Bounty: pending, RefundOpID: warTestRefundOp, RefundBundle: []byte{1}, NowMs: testNowMs})
	require.NoError(t, err)
	assert.False(t, res.Expired, "扣款还没终结的不收")
	assert.False(t, econOpExists(t, f.econFixture, warTestRefundOp))
}

// 银两档追杀令的托管扣款终结时,追杀令在同一个终结事务里改状态(applyCounterparty):扣到账 → 追杀中(resolved_at 仍为 0);
// 被拒 / 中止 / 只扣到一部分 → 扣款未成(resolved_at = 终结时刻)。只扣到一部分是 2026-12-05 补上的:之前它与其他种类一样
// 跳过对侧账,追杀令永远停在"扣款确认中"—— 到期收尾与保留期清理都不认这个状态,它还在 24 小时内占着这个目标
// "同时只许一张"的名额(fair-monetization-v2-asset-seams.md §1.7;已扣的那部分转人工补偿)。
func TestPostBountyEscrowFinalizeSettlesTheBounty(t *testing.T) {
	const escrowOpID uint64 = 880101
	const finalNowMs = testNowMs + 50
	cases := []struct {
		name     string
		status   assetop.Status
		res      assetop.Result
		want     pb.GuildWarBountyStatus
		resolved uint64
	}{
		{"扣到账", assetop.StatusApplied, econAppliedResult(), pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE, 0},
		{"只扣到一部分", assetop.StatusAppliedPartial,
			assetop.Result{Outcome: assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_APPLIED, Durable: true, Partial: true},
			pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_FAILED, finalNowMs},
		{"被拒", assetop.StatusRejected, econRejectedResult(), pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_FAILED, finalNowMs},
		{"中止", assetop.StatusAborted, assetop.Result{}, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_FAILED, finalNowMs},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := openWarFixture(t)
			bundle, err := warSilverBundle(4500)
			require.NoError(t, err)
			rec, row, hasOp, err := f.war.PostBounty(f.ctx, PostBountyInput{
				BountyID: warTestBounty, ZoneID: warTestZone, WeekKey: warTestWeekKey, DayKey: econDayKey,
				IssuerPlayerID: warTestIssuer, IssuerGuildID: warTestIssuerGuild,
				TargetPlayerID: warTestTarget, TargetGuildID: warTestTargetGuild,
				Tier:       pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_NORMAL_SILVER,
				CostSilver: 4500, PoolSilver: 4500, PublicBoard: true, TTLSec: 3600,
				OpID: escrowOpID, DebitBundle: bundle,
				LeaseUntilMs: testNowMs + econLeaseMs, LeaseToken: escrowOpID, NowMs: testNowMs,
			})
			require.NoError(t, err)
			require.True(t, hasOp)
			require.Equal(t, pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_BOUNTY_ESCROW, row.Kind)
			require.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_PENDING), rec.GetStatus())
			// 到期索引以片号列打头(2026-12-22):发单写下的 work_shard 必须是 bounty_id % 64,漏写的行全落在第 0 片。
			var shard int
			require.NoError(t, f.db.QueryRowContext(f.ctx, "SELECT work_shard FROM guild_war_bounty WHERE bounty_id=?", rec.GetBountyId()).Scan(&shard))
			require.Equal(t, workshard.ShardOf(rec.GetBountyId()), shard)

			finalized, err := f.store.Finalize(f.ctx, assetop.Op{OpID: escrowOpID, PlayerID: warTestIssuer}, tc.status, tc.res, finalNowMs)
			require.NoError(t, err)
			require.True(t, finalized)

			b := warBounty(t, f)
			assert.Equal(t, uint32(tc.want), b.GetStatus())
			assert.Equal(t, tc.resolved, b.GetResolvedAtMs())
		})
	}
}

// 替帮里发追杀令要长老以上:不是受害者本人的帮众、以及动公费的帮众都不行。
func TestPostBounty_OnlyOfficersPostForTheGuild(t *testing.T) {
	f := openWarFixture(t)
	post := func(issuer uint64, needOfficer bool, tier pb.GuildWarBountyTier) error {
		_, _, _, err := f.war.PostBounty(f.ctx, PostBountyInput{
			NeedOfficer: needOfficer, BountyID: warTestBounty, ZoneID: warTestZone, WeekKey: warTestWeekKey, DayKey: econDayKey,
			IssuerPlayerID: issuer, IssuerGuildID: warTestHunterGuild, TargetPlayerID: warTestTarget, TargetGuildID: warTestTargetGuild,
			Tier: tier, PoolSilver: 4500, PublicBoard: true, TTLSec: 3600, NowMs: testNowMs,
		})
		return err
	}
	const normal, public = pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_NORMAL_SILVER, pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC
	require.ErrorIs(t, post(warTestHunter2, true, normal), ErrRankTooLow, "帮众替别人出头")
	require.ErrorIs(t, post(warTestHunter2, false, public), ErrRankTooLow, "帮众动公费")
	require.NoError(t, post(warTestHunter, true, normal), "帮主替帮里发")
}

// 灵脉快照(r2-gw#3):算 BannerDelta 之后、提交之前灵脉被另一场结算改过 → 回 ErrWarSettleStale,整笔不写;快照仍有效则照常落定。
func TestSettleWarBattle_StaleLeylineSnapshotConflicts(t *testing.T) {
	f := openWarFixture(t)
	warSeedLeylines(t, f)
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=?, banner_hp=? WHERE zone_id=? AND leyline_id=?",
		warTestTargetGuild, 500, warTestZone, 1)
	d := war.ApplyBannerImpact(nil, testNowMs, warTestTargetGuild, 500, 0, warTestHunterGuild, false, false, true, true, false)
	require.Less(t, d.HPAfter, uint32(500))

	in := warHuntInput(5006, warTestHunter, warTestTarget, true)
	in.BountyID = 0 // 只验灵脉
	in.Record.WarBattleKind = uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_LEYLINE_PVP)
	in.Record.LeylineId = 1
	in.BannerDelta = &d

	// 另一场结算抢先提交,把旗势扣到 260(取一个与 d.HPAfter 不同的值:被盲写覆盖的话这里会变成 d.HPAfter)。
	require.NotEqual(t, uint32(260), d.HPAfter)
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET banner_hp=? WHERE zone_id=? AND leyline_id=?", 260, warTestZone, 1)
	_, err := f.war.SettleWarBattle(f.ctx, in)
	require.ErrorIs(t, err, ErrWarSettleStale)
	assert.Zero(t, warBattleRows(t, f, 5006), "冲突时整笔回滚")
	rows, err := f.war.ListLeylines(f.ctx, warTestZone)
	require.NoError(t, err)
	cur, _ := war.FindLeylineBasis(rows, 1, warTestHunterGuild)
	assert.Equal(t, uint32(260), cur.GetBannerHp(), "先提交的扣减没有被覆盖")

	// 攻方帮另占着一座灵脉,也算快照过时(每帮限占 1 座的判定变了)。
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET banner_hp=? WHERE zone_id=? AND leyline_id=?", 500, warTestZone, 1)
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=? WHERE zone_id=? AND leyline_id=?", warTestHunterGuild, warTestZone, 2)
	_, err = f.war.SettleWarBattle(f.ctx, in)
	require.ErrorIs(t, err, ErrWarSettleStale)

	// 快照与库一致:照常落定,写的是算好的新旗势。
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=0 WHERE zone_id=? AND leyline_id=?", warTestZone, 2)
	_, err = f.war.SettleWarBattle(f.ctx, in)
	require.NoError(t, err)
	rows, err = f.war.ListLeylines(f.ctx, warTestZone)
	require.NoError(t, err)
	cur, _ = war.FindLeylineBasis(rows, 1, warTestHunterGuild)
	assert.Equal(t, d.HPAfter, cur.GetBannerHp())
}

// ── 入账分流与终态清理(r2-gw#5 / #7) ───────────────────────────────────────────

// warFillCreditWindow 给 player 的 GUILD_CREDIT 流塞满 16 条未决兑换指令,返回纪元(与 activity_repo_integration_test.go 的
// actFillCreditWindow 同一写法;那个文件带 integration 构建标签,这里不能直接调)。
func warFillCreditWindow(t *testing.T, f warFixture, playerID, opBase uint64) uint64 {
	t.Helper()
	epoch := testNowMs - 100_000
	maxPending := uint64(assetop.DefaultLimits.MaxPending)
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_player_op_seq (player_id, stream, next_seq, epoch, updated_ms) VALUES (?, ?, ?, ?, ?)",
		playerID, uint32(assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT), maxPending+1, epoch, testNowMs)
	for i := range maxPending {
		econInsertOp(t, f.econFixture, econShopRecord(t, opBase+i, playerID, epoch, i+1))
	}
	return epoch
}

// warFreeCreditWindow 把 warFillCreditWindow 塞进去的兑换指令全部记成已到账,腾出空位。
func warFreeCreditWindow(t *testing.T, f warFixture, playerID uint64) {
	t.Helper()
	mustExec(t, f.ctx, f.db, "UPDATE guild_asset_op SET status=? WHERE player_id=? AND kind=?",
		int32(pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_APPLIED), playerID, int32(pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_SHOP))
}

// warAllOwed 按循环的翻页方式(每页 2 行)读完全部待入账行。
func warAllOwed(t *testing.T, f warFixture) []WarCreditOwed {
	t.Helper()
	var all []WarCreditOwed
	var cursor WarCreditOwedCursor
	for {
		page, err := f.war.ListWarCreditOwed(f.ctx, cursor, 2)
		require.NoError(t, err)
		all = append(all, page...)
		if len(page) < 2 {
			return all
		}
		cursor = page[len(page)-1].Cursor()
	}
}

// warRewardInput 造一局只带战后奖励的野外直打:attacker 胜,两人各有一条银两指令(attacker 1000、defender 2000)。
func warRewardInput(t *testing.T, battleID, attacker, defender, attackerOp, defenderOp uint64) SettleWarBattleInput {
	t.Helper()
	in := warHuntInput(battleID, attacker, defender, true)
	in.Record.WarBattleKind = uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD)
	in.Record.BountyId, in.BountyID, in.BountyFacts = 0, 0, war.BountyFacts{}
	for i, opID := range []uint64{attackerOp, defenderOp} {
		in.PlayerCredits[i].OpID, in.PlayerCredits[i].SilverGain = opID, uint64(1000*(i+1))
	}
	return in
}

// r2-gw#5:一名参战者本流未决已满(16 条)不挡整局 —— 对局落定、另一人照常入账;他那一笔不插指令、seq 不前进,原样记进待入账表。
// Kafka 重投被幂等闸门挡住,不多记;窗口仍满时转换什么都不写;腾出空位后转成恰好一条指令(op_id 就是预发的那个,第 17 个 seq);
// 别的副本拿同一行再转,行已不在,什么都不写、不烧 seq。
func TestSettleWarBattle_FullCreditWindowDefersOnlyThatPlayer(t *testing.T) {
	f := openWarFixture(t)
	const (
		battleID   uint64 = 5101
		hunterOp   uint64 = 880101
		targetOp   uint64 = 880102
		fillOpBase uint64 = 880200
	)
	epoch := warFillCreditWindow(t, f, warTestHunter, fillOpBase)
	maxPending := uint64(assetop.DefaultLimits.MaxPending)
	in := warRewardInput(t, battleID, warTestHunter, warTestTarget, hunterOp, targetOp)
	hunterBundle, err := warSilverBundle(in.PlayerCredits[0].SilverGain)
	require.NoError(t, err)

	out, err := f.war.SettleWarBattle(f.ctx, in)
	require.NoError(t, err, "一个人的积压不挡同局其他人的结算")
	assert.Equal(t, 1, warBattleRows(t, f, battleID))
	require.Len(t, out.CreatedOps, 1)
	assert.Equal(t, targetOp, out.CreatedOps[0].OpID, "另一名参战者照常入账")
	assert.False(t, econOpExists(t, f.econFixture, hunterOp), "未决已满者不插指令行")
	assert.Equal(t, maxPending+1, econNextSeq(t, f.econFixture, warTestHunter, assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT), "seq 不前进")
	want := WarCreditOwed{
		PlayerID: warTestHunter, OpID: hunterOp, GuildID: warTestHunterGuild,
		Kind: pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_WAR_REWARD, TxType: rollbackpb.TransactionType_TX_GUILD_WAR_REWARD,
		PeriodKey: warTestWeekKey, Payload: hunterBundle, SourceID: battleID, CreatedMs: testNowMs,
	}
	assert.Equal(t, []WarCreditOwed{want}, out.OwedCredits)
	owed := warAllOwed(t, f)
	require.Equal(t, []WarCreditOwed{want}, owed, "与结算同一事务落库")

	_, err = f.war.SettleWarBattle(f.ctx, in)
	require.ErrorIs(t, err, ErrWarBattleAlreadyDone)
	assert.Len(t, warAllOwed(t, f), 1, "重投不多记")

	later := testNowMs + 10_000
	status, err := f.war.ConvertWarCreditOwed(f.ctx, owed[0], later)
	require.NoError(t, err)
	assert.Equal(t, WarOwedStillFull, status)
	assert.False(t, econOpExists(t, f.econFixture, hunterOp))
	assert.Len(t, warAllOwed(t, f), 1)

	warFreeCreditWindow(t, f, warTestHunter)
	status, err = f.war.ConvertWarCreditOwed(f.ctx, owed[0], later)
	require.NoError(t, err)
	assert.Equal(t, WarOwedConverted, status)
	rec := econRecord(t, f.econFixture, hunterOp)
	assert.Equal(t, warTestHunter, rec.GetPlayerId())
	assert.Equal(t, warTestHunterGuild, rec.GetGuildId())
	assert.Equal(t, pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_WAR_REWARD, rec.GetKind())
	assert.Equal(t, uint32(rollbackpb.TransactionType_TX_GUILD_WAR_REWARD), rec.GetTxType())
	assert.Equal(t, pb.GuildAssetOpStatus_GUILD_ASSET_OP_STATUS_PENDING, rec.GetStatus())
	assert.Equal(t, maxPending+1, rec.GetSeq(), "第 17 个 seq")
	assert.Equal(t, epoch, rec.GetStreamEpoch())
	assert.Equal(t, warTestWeekKey, rec.GetPeriodKey())
	assert.Equal(t, hunterBundle, rec.GetPayload(), "奖励包原样转入")
	assert.Zero(t, rec.GetLeaseUntilMs(), "不持租约")
	assert.Equal(t, later, rec.GetNextAttemptMs(), "重投循环立刻可领")
	assert.Empty(t, warAllOwed(t, f), "转换与删待入账行在同一事务里")

	status, err = f.war.ConvertWarCreditOwed(f.ctx, owed[0], later+1)
	require.NoError(t, err)
	assert.Equal(t, WarOwedGone, status)
	assert.Equal(t, maxPending+2, econNextSeq(t, f.econFixture, warTestHunter, assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT), "回滚的转换不烧 seq")
}

// r2-gw#5:追杀令的领赏人本流未决已满时照样结单 —— 赏金记进待入账行、当日领赏次数照占(钱只是晚到),腾出空位后恰好补发一次。
func TestSettleWarBattle_BountyPayoutOwedWhenHunterWindowIsFull(t *testing.T) {
	f := openWarFixture(t)
	warSeedBounty(t, f, warActiveSilverBounty())
	warFillCreditWindow(t, f, warTestHunter, 880600)

	out, err := f.war.SettleWarBattle(f.ctx, warHuntInput(5102, warTestHunter, warTestTarget, true))
	require.NoError(t, err)
	assert.Equal(t, war.BountyTagHunted, out.BountyTag)
	assert.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED), warBounty(t, f).GetStatus())
	assert.False(t, econOpExists(t, f.econFixture, warTestRewardOp))
	used, _ := econCounterUsed(t, f.econFixture, warTestHunter, pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT, bountyPayoutCounterRefID, econDayKey)
	assert.Equal(t, uint32(1), used, "领赏记进待入账行也占次数")
	owed := warAllOwed(t, f)
	require.Len(t, owed, 1)
	assert.Equal(t, warTestRewardOp, owed[0].OpID)
	assert.Equal(t, pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_BOUNTY_PAYOUT, owed[0].Kind)
	assert.Equal(t, rollbackpb.TransactionType_TX_GUILD_BOUNTY_PAYOUT, owed[0].TxType)

	warFreeCreditWindow(t, f, warTestHunter)
	status, err := f.war.ConvertWarCreditOwed(f.ctx, owed[0], testNowMs+10_000)
	require.NoError(t, err)
	assert.Equal(t, WarOwedConverted, status)
	to, silver := warOpSilver(t, f, warTestRewardOp, rollbackpb.TransactionType_TX_GUILD_BOUNTY_PAYOUT)
	assert.Equal(t, warTestHunter, to)
	assert.Equal(t, uint64(4501), silver)
	assert.Empty(t, warAllOwed(t, f))
}

// r2-gw#5:到期收尾时发布者本流未决已满 —— 追杀令照样置 EXPIRED,退款记进待入账行(不再每轮失败重扫);再收一次不多记;
// 腾出空位后恰好补发一次。
func TestExpireBounty_FullIssuerWindowExpiresAndOwesTheRefund(t *testing.T) {
	f := openWarFixture(t)
	b := warActiveSilverBounty()
	b.ExpiresAtMs = testNowMs - 1
	warSeedBounty(t, f, b)
	warFillCreditWindow(t, f, warTestIssuer, 880300)
	bundle, err := warSilverBundle(4501)
	require.NoError(t, err)

	res, err := f.war.ExpireBounty(f.ctx, ExpireBountyInput{Bounty: b, RefundOpID: warTestRefundOp, RefundBundle: bundle, NowMs: testNowMs})
	require.NoError(t, err)
	assert.True(t, res.Expired, "发布者未决已满不挡到期")
	assert.True(t, res.RefundOwed)
	assert.False(t, res.HasOp)
	assert.False(t, econOpExists(t, f.econFixture, warTestRefundOp))
	assert.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_EXPIRED), warBounty(t, f).GetStatus())
	owed := warAllOwed(t, f)
	require.Len(t, owed, 1)
	assert.Equal(t, warTestIssuer, owed[0].PlayerID)
	assert.Equal(t, warTestRefundOp, owed[0].OpID)
	assert.Equal(t, warTestBounty, owed[0].SourceID)
	assert.Equal(t, rollbackpb.TransactionType_TX_GUILD_BOUNTY_REFUND, owed[0].TxType, "退的是发布人本人托管的本金,不判获取封禁")

	res, err = f.war.ExpireBounty(f.ctx, ExpireBountyInput{Bounty: b, RefundOpID: warTestRefundOp + 1, RefundBundle: bundle, NowMs: testNowMs})
	require.NoError(t, err)
	assert.False(t, res.Expired)
	assert.Len(t, warAllOwed(t, f), 1, "已收尾的单不多记")

	warFreeCreditWindow(t, f, warTestIssuer)
	status, err := f.war.ConvertWarCreditOwed(f.ctx, owed[0], testNowMs+10_000)
	require.NoError(t, err)
	assert.Equal(t, WarOwedConverted, status)
	to, silver := warOpSilver(t, f, warTestRefundOp, rollbackpb.TransactionType_TX_GUILD_BOUNTY_REFUND)
	assert.Equal(t, warTestIssuer, to)
	assert.Equal(t, uint64(4501), silver)
	assert.False(t, econOpExists(t, f.econFixture, warTestRefundOp+1))
}

// r2-gw#7:保留期清理只删到期已超保留期的终态行(结单 / 撕单 / 到期退回 / 扣款作废),每轮有上限;
// ACTIVE、扣款还没终结的,以及还在保留期内的终态行一律不动。
func TestPurgeTerminalBounties_DeletesOnlyOldTerminalRows(t *testing.T) {
	f := openWarFixture(t)
	const cutoff = testNowMs
	seed := func(id uint64, status pb.GuildWarBountyStatus, expiresAtMs uint64) {
		b := warActiveSilverBounty()
		b.BountyId, b.TargetPlayerId, b.Status, b.ExpiresAtMs = id, id, uint32(status), expiresAtMs
		warSeedBounty(t, f, b)
	}
	seed(1, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED, cutoff-1)
	seed(2, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_TORN_BY_TARGET, cutoff-1)
	seed(3, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_EXPIRED, cutoff-1)
	seed(4, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_FAILED, cutoff-1)
	seed(5, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE, cutoff-1)
	seed(6, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_PENDING, cutoff-1)
	seed(7, pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED, cutoff)

	n, err := f.war.PurgeTerminalBounties(f.ctx, cutoff, 3)
	require.NoError(t, err)
	assert.Equal(t, 3, n, "每轮有上限")
	n, err = f.war.PurgeTerminalBounties(f.ctx, cutoff, 100)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	n, err = f.war.PurgeTerminalBounties(f.ctx, cutoff, 100)
	require.NoError(t, err)
	assert.Zero(t, n)
	for id := uint64(1); id <= 7; id++ {
		b, err := f.war.GetBounty(f.ctx, id)
		require.NoError(t, err)
		assert.Equal(t, id >= 5, b != nil, "bounty %d", id)
	}
}

// 解散与破旗占灵脉的竞态(2026-12-07):旗势是按「攻方帮还在」算的,提交前攻方帮解散了 → 第 1 步锁攻方帮会行发现它没了,
// 回 ErrWarSettleStale、整笔不写;按「攻方帮已不在」重算,破旗回归无主,灵脉不会判给一个不存在的帮。
func TestSettleWarBattle_DisbandedAttackerCannotCaptureLeyline(t *testing.T) {
	f := openWarFixture(t)
	warSeedLeylines(t, f)
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=?, banner_hp=? WHERE zone_id=? AND leyline_id=?",
		warTestTargetGuild, 1, warTestZone, 1)
	planned := war.ApplyBannerImpact(nil, testNowMs, warTestTargetGuild, 1, 0, warTestHunterGuild, false, false, true, true, false)
	require.True(t, planned.CapturedByWinner)

	in := warHuntInput(5008, warTestHunter, warTestTarget, true)
	in.BountyID = 0 // 只验灵脉
	in.Record.WarBattleKind = uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_LEYLINE_PVP)
	in.Record.LeylineId = 1
	in.BannerDelta = &planned

	_, err := f.repo.DisbandGuild(f.ctx, warTestHunterGuild, warTestHunter, testNowMs)
	require.NoError(t, err)
	exists, err := f.war.GuildRowExists(f.ctx, warTestHunterGuild)
	require.NoError(t, err)
	require.False(t, exists)

	_, err = f.war.SettleWarBattle(f.ctx, in)
	require.ErrorIs(t, err, ErrWarSettleStale)
	assert.Zero(t, warBattleRows(t, f, 5008), "冲突时整笔回滚")

	replanned := war.ApplyBannerImpact(nil, testNowMs, warTestTargetGuild, 1, 0, warTestHunterGuild, false, !exists, true, true, false)
	require.True(t, replanned.BrokeBanner)
	require.False(t, replanned.CapturedByWinner)
	in.BannerDelta = &replanned
	_, err = f.war.SettleWarBattle(f.ctx, in)
	require.NoError(t, err)
	rows, err := f.war.ListLeylines(f.ctx, warTestZone)
	require.NoError(t, err)
	cur, _ := war.FindLeylineBasis(rows, 1, warTestHunterGuild)
	assert.Zero(t, cur.GetOwnerGuildId(), "破旗回归无主,不判给已解散的帮")
}

// 解散在同一事务里释放本帮灵脉、删本帮守旗快照(原先是提交之后另跑两条自动提交语句、错误被丢弃);别帮的灵脉与守旗不动。
func TestDisbandGuild_ReleasesLeylineAndGarrisonInTheSameTransaction(t *testing.T) {
	f := openWarFixture(t)
	warSeedLeylines(t, f)
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=?, shield_until_ms=? WHERE zone_id=? AND leyline_id=?",
		warTestHunterGuild, testNowMs+60_000, warTestZone, 2)
	mustExec(t, f.ctx, f.db, "UPDATE guild_war_leyline SET owner_guild_id=? WHERE zone_id=? AND leyline_id=?", warTestTargetGuild, warTestZone, 1)
	insertGarrison := "INSERT INTO guild_war_garrison (guild_id,slot_index,player_id,player_name,level,appearance_id,pet_name,pet_table_id,snapshot_payload,updated_ms) VALUES (?,?,?,?,?,?,?,?,?,?)"
	mustExec(t, f.ctx, f.db, insertGarrison, warTestHunterGuild, 1, warTestHunter, "hunter", 30, 0, "", 0, []byte{}, testNowMs)
	mustExec(t, f.ctx, f.db, insertGarrison, warTestHunterGuild, 2, warTestHunter2, "hunter2", 30, 0, "", 0, []byte{}, testNowMs)
	mustExec(t, f.ctx, f.db, insertGarrison, warTestTargetGuild, 1, warTestTarget, "target", 30, 0, "", 0, []byte{}, testNowMs)

	_, err := f.repo.DisbandGuild(f.ctx, warTestHunterGuild, warTestHunter, testNowMs+10)
	require.NoError(t, err)

	rows, err := f.war.ListLeylines(f.ctx, warTestZone)
	require.NoError(t, err)
	released, _ := war.FindLeylineBasis(rows, 2, 0)
	assert.Zero(t, released.GetOwnerGuildId(), "解散帮的灵脉回归无主")
	assert.Zero(t, released.GetShieldUntilMs())
	other, _ := war.FindLeylineBasis(rows, 1, 0)
	assert.Equal(t, warTestTargetGuild, other.GetOwnerGuildId(), "别帮的灵脉不动")
	garrisonRows := func(guildID uint64) int {
		var n int
		require.NoError(t, f.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM guild_war_garrison WHERE guild_id=?", guildID).Scan(&n))
		return n
	}
	assert.Zero(t, garrisonRows(warTestHunterGuild), "解散帮的守旗快照全删")
	assert.Equal(t, 1, garrisonRows(warTestTargetGuild), "别帮的守旗不动")
}

// ── 第 2 层奖励对齐策划表之后的结算一致性(docs/planning/guild-play-v2-implementation-plan.md「帮战奖励数值对齐策划表」) ──

// warPlainInput 造一局不挂追杀令的 kind 局:猎手攻、目标守,hunterWon 定胜负,不带战后奖励指令。
func warPlainInput(battleID uint64, kind pb.GuildWarBattleKind, hunterWon bool) SettleWarBattleInput {
	in := warHuntInput(battleID, warTestHunter, warTestTarget, hunterWon)
	in.Record.WarBattleKind = uint32(kind)
	in.Record.BountyId, in.BountyID, in.BountyFacts = 0, 0, war.BountyFacts{}
	return in
}

// warInsertBattle 直接插一行已结算对局(只填近期对局查询要用的几列),供递减查询用。
func warInsertBattle(t *testing.T, f warFixture, battleID uint64, kind pb.GuildWarBattleKind, leylineID uint32, attackerGuild, defenderGuild, finishedAtMs uint64) {
	t.Helper()
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_war_battle (battle_id,zone_id,war_battle_kind,leyline_id,bounty_id,attacker_guild_id,defender_guild_id,outcome,total_rounds,banner_hp_before,banner_hp_after,banner_shielded,bounty_outcome_tag,jackpot_contribution,jackpot_silver,jackpot_merit,diminish_percent,attacker_contribution,attacker_silver,attacker_funds,attacker_merit,defender_contribution,defender_silver,defender_funds,defender_merit,summary_payload,finished_at_ms) VALUES (?,?,?,?,0,?,?,1,6,0,0,0,0,0,0,0,100,0,0,0,0,0,0,0,0,?,?)",
		battleID, warTestZone, uint32(kind), leylineID, attackerGuild, defenderGuild, []byte("{}"), finishedAtMs)
}

// warSeedFeud 插一张进行中的宿敌约战:目标帮发起、猎手帮应战,比分 0:0,endsAtMs 到点。
func warSeedFeud(t *testing.T, f warFixture, feudID, endsAtMs uint64) {
	t.Helper()
	started := endsAtMs - 7_200_000
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_war_feud (feud_id,zone_id,issuer_guild_id,issuer_guild_name,target_guild_id,target_guild_name,status,issuer_wins,target_wins,issuer_merit,target_merit,created_at_ms,accept_deadline_ms,started_at_ms,ends_at_ms,winner_guild_id,updated_ms) VALUES (?,?,?,?,?,?,?,0,0,0,0,?,?,?,?,0,?)",
		feudID, warTestZone, warTestTargetGuild, "target-guild", warTestHunterGuild, "hunter-guild",
		uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE), started, started, started, endsAtMs, started)
}

// 反杀追兵(未到撕单数):目标拿反杀赏金(war.BountyCounterKillBonus)—— 3,000 银两走领赏指令、占一次当日领赏次数,
// 帮贡 / 战功 / 帮会资金同事务入账;追杀令仍 ACTIVE、反杀数 +1,托管不动。
func TestSettleWarBattle_CounterKillPaysTheTargetInTheSameTransaction(t *testing.T) {
	f := openWarFixture(t)
	warSeedBounty(t, f, warActiveSilverBounty())

	out, err := f.war.SettleWarBattle(f.ctx, warHuntInput(5006, warTestHunter, warTestTarget, false))
	require.NoError(t, err)
	assert.Equal(t, war.BountyTagCounterKill, out.BountyTag)
	require.Len(t, out.CreatedOps, 1)

	b := warBounty(t, f)
	assert.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE), b.GetStatus())
	assert.Equal(t, uint32(1), b.GetCounterKills())
	assert.Equal(t, warTestHunter, b.GetLastCounterAttackerId())
	to, silver := warOpSilver(t, f, warTestRewardOp, rollbackpb.TransactionType_TX_GUILD_BOUNTY_PAYOUT)
	assert.Equal(t, warTestTarget, to)
	assert.Equal(t, uint64(3000), silver)
	assert.False(t, econOpExists(t, f.econFixture, warTestRefundOp), "没撕单不退发布者")
	used, _ := econCounterUsed(t, f.econFixture, warTestTarget, pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT, bountyPayoutCounterRefID, econDayKey)
	assert.Equal(t, uint32(1), used, "反杀赏金也占当日领赏次数")

	total, _, _ := econContribution(t, f.econFixture, warTestTargetGuild, warTestTarget)
	assert.Equal(t, uint64(80), total)
	assert.Equal(t, uint64(150), econFunds(t, f.econFixture, warTestTargetGuild))
	prog, err := f.war.GetWeeklyProgress(f.ctx, warTestTargetGuild, warTestWeekKey)
	require.NoError(t, err)
	assert.Equal(t, uint64(20), prog.GetGuildMerit())
	rec, err := f.war.GetWarBattle(f.ctx, 5006)
	require.NoError(t, err)
	assert.Equal(t, war.BountyTagCounterKill, rec.GetBountyOutcomeTag())
	assert.Equal(t, uint64(80), rec.GetJackpotContribution())
	assert.Equal(t, uint64(3000), rec.GetJackpotSilver())
	assert.Equal(t, uint64(20), rec.GetJackpotMerit())
	assert.Equal(t, uint64(150), rec.GetDefenderFunds())
	assert.Zero(t, rec.GetAttackerFunds())
}

// 目标当日领赏已满:这次反杀整笔不算 —— 不发反杀赏金、反杀数不加(撕单数照旧),本局其余照常落定。
func TestSettleWarBattle_CounterKillHeldWhenTheTargetDailyPayoutIsFull(t *testing.T) {
	f := openWarFixture(t)
	warSeedBounty(t, f, warActiveSilverBounty())
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_daily_counter (player_id, counter_kind, ref_id, period_key, used_count, updated_ms) VALUES (?,?,?,?,?,?)",
		warTestTarget, int32(pb.GuildDailyCounterKind_GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_PAYOUT), bountyPayoutCounterRefID, econDayKey, 5, testNowMs)

	out, err := f.war.SettleWarBattle(f.ctx, warHuntInput(5007, warTestHunter, warTestTarget, false))
	require.NoError(t, err)
	assert.Equal(t, warTestTarget, out.BountyHeldRecipientID)
	assert.Equal(t, BountyHeldDailyLimit, out.BountyHeldReason)
	assert.Zero(t, out.BountyTag)
	assert.Empty(t, out.CreatedOps)
	assert.Zero(t, warBounty(t, f).GetCounterKills())
	assert.Zero(t, econFunds(t, f.econFixture, warTestTargetGuild), "额外奖励整笔不发")
	assert.Equal(t, 1, warBattleRows(t, f, 5007))
}

// 守旗阵 / 灵脉守卫这类 AI 局不计连胜(ExcludedFromStreak):赢了不叠、输了不断 —— 否则踢 AI 刷高连胜再让熟人终结就能套走悬赏。
func TestSettleWarBattle_AiSiegeNeitherExtendsNorBreaksTheStreak(t *testing.T) {
	f := openWarFixture(t)
	streak := func() uint32 {
		st, err := f.war.GetPlayerWarState(f.ctx, warTestHunter, warTestZone, warTestWeekKey)
		require.NoError(t, err)
		return st.GetStreakCount()
	}
	_, err := f.war.SettleWarBattle(f.ctx, warPlainInput(5201, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true))
	require.NoError(t, err)
	require.Equal(t, uint32(1), streak(), "真人局赢了叠连胜")

	for i, won := range []bool{true, false} {
		in := warPlainInput(5202+uint64(i), pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_GARRISON_SIEGE, won)
		in.PlayerCredits = in.PlayerCredits[:1] // 守旗阵的守方是 AI,没有真人入账
		in.PlayerCredits[0].ExcludedFromStreak = true
		_, err := f.war.SettleWarBattle(f.ctx, in)
		require.NoError(t, err)
		assert.Equal(t, uint32(1), streak(), "AI 局 won=%v 不碰连胜", won)
	}
	hist, err := f.war.GetWeeklyProgress(f.ctx, warTestTargetGuild, 0)
	require.NoError(t, err)
	assert.Zero(t, hist.GetFirstWinAtMs(), "守旗阵守方是 AI:守住了也不记建帮首胜史记")
}

// PlayerStateBasis:本局奖励按事务外读到的首人个人态算(终结连胜悬赏、递减)。锁住时不一样,说明期间另一局涉及他的结算先提交了
// —— 整笔不写、回冲突;按新的个人态重算后照常提交。
func TestSettleWarBattle_StalePlayerStateBasisConflicts(t *testing.T) {
	f := openWarFixture(t)
	basisOf := func(playerID uint64) PlayerStateBasis {
		st, err := f.war.GetPlayerWarState(f.ctx, playerID, warTestZone, warTestWeekKey)
		require.NoError(t, err)
		return PlayerStateBasisOf(playerID, st, warTestWeekKey)
	}
	staleTarget := basisOf(warTestTarget)
	assert.Equal(t, PlayerStateBasisOf(warTestTarget, nil, warTestWeekKey), staleTarget, "没有个人态行按全 0 记")

	// 另一局先提交:目标赢了一场,连胜与保护截止都变了。
	_, err := f.war.SettleWarBattle(f.ctx, warPlainInput(5301, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, false))
	require.NoError(t, err)

	in := warPlainInput(5302, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true)
	in.StateBases = []PlayerStateBasis{basisOf(warTestHunter), staleTarget}
	_, err = f.war.SettleWarBattle(f.ctx, in)
	require.ErrorIs(t, err, ErrWarSettleStale)
	assert.Zero(t, warBattleRows(t, f, 5302), "冲突时整笔回滚")

	in.StateBases[1] = basisOf(warTestTarget)
	_, err = f.war.SettleWarBattle(f.ctx, in)
	require.NoError(t, err)
	assert.Equal(t, 1, warBattleRows(t, f, 5302))
}

// 输方全员没拿到战功(逃跑 / 没过防挂机门槛)时,第 5 步原先不锁这一方帮的本周行,第 6 步给这一方的人改功臣榜却是整行写回:
// 别的事务(另一局结算加帮会战功、领分红加分红池)先持着这一行、后提交,它加的数就被这次写回的旧值盖掉。
// 现在第 5 步对两方帮的本周行都先锁住(2026-12-18 复核)。摆法:另一个事务先改这一行不提交,结算卡在这一行上,再放行。
func TestSettleWarBattle_LoserWithoutMeritKeepsConcurrentProgressWrites(t *testing.T) {
	f := openWarFixture(t)
	// 目标是本帮本周头号功臣(个人周战功 50);帮会战功 100,分红池 3。
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_war_weekly_progress (guild_id,week_key,guild_merit,dividend_pool_count,mvp1_player_id,mvp1_merit,mvp2_player_id,mvp2_merit,first_win_player1_id,first_win_player2_id,first_win_at_ms,updated_ms) VALUES (?,?,100,3,?,50,0,0,0,0,0,?)",
		warTestTargetGuild, warTestWeekKey, warTestTarget, testNowMs)
	mustExec(t, f.ctx, f.db,
		"INSERT INTO guild_war_player_state (player_id,zone_id,peace_mode,peace_ready_at_ms,open_challenge,protect_until_ms,streak_count,streak_distinct_count,streak_last_opponent_id,weekly_week_key,weekly_merit,milestone_claimed_mask,dividend_claimed_count,bounty_protect_until_ms,last_garrison_refresh_ms,last_track_ms,updated_ms) VALUES (?,?,0,0,0,0,0,0,0,?,50,0,0,0,0,0,?)",
		warTestTarget, warTestZone, warTestWeekKey, testNowMs)

	// 并发写者:持着目标帮的本周行,加了 30 帮会战功、2 份分红,还没提交。
	other, err := f.db.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	defer func() { _ = other.Rollback() }()
	_, err = other.ExecContext(f.ctx,
		"UPDATE guild_war_weekly_progress SET guild_merit = guild_merit + 30, dividend_pool_count = dividend_pool_count + 2 WHERE guild_id = ? AND week_key = ?",
		warTestTargetGuild, warTestWeekKey)
	require.NoError(t, err)

	// 本局猎手胜,目标一方没有战功(DefenderMeritAdd = 0)、也没赢。
	done := lockOrderGo(func() error {
		_, sErr := f.war.SettleWarBattle(f.ctx, warPlainInput(5351, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true))
		return sErr
	})
	lockOrderAwaitLockWaits(f.ctx, f.db, 1, 500*time.Millisecond)
	require.NoError(t, other.Commit())
	require.NoError(t, <-done)

	prog, err := f.war.GetWeeklyProgress(f.ctx, warTestTargetGuild, warTestWeekKey)
	require.NoError(t, err)
	assert.Equal(t, uint64(130), prog.GetGuildMerit(), "并发事务加的帮会战功不能被功臣榜的整行写回盖掉")
	assert.Equal(t, uint32(5), prog.GetDividendPoolCount(), "并发事务加的分红池同理")
	assert.Equal(t, warTestTarget, prog.GetMvp1PlayerId(), "功臣榜照常写回")
	assert.Equal(t, 1, warBattleRows(t, f, 5351))
}

// 宿敌约战比分在结算事务里计入(第 9b 步):胜场与两方帮本局实际入账的周战功。约战已收官、或本局结束时已过约战结束时刻,
// 回冲突、整笔不写(调用方重算成非约战局)。
func TestSettleWarBattle_FeudScoreCountsInTheSettlementTransaction(t *testing.T) {
	f := openWarFixture(t)
	const feudID uint64 = 66001
	warSeedFeud(t, f, feudID, testNowMs+3_600_000)

	in := warPlainInput(5401, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true) // 猎手帮(应战方)攻、胜
	in.FeudID = feudID
	in.AttackerMeritAdd, in.DefenderMeritAdd = 36, 15
	_, err := f.war.SettleWarBattle(f.ctx, in)
	require.NoError(t, err)
	feud, err := f.war.GetActiveFeudBetween(f.ctx, warTestHunterGuild, warTestTargetGuild, testNowMs)
	require.NoError(t, err)
	require.NotNil(t, feud)
	assert.Equal(t, uint32(1), feud.GetTargetWins(), "应战方攻下一局")
	assert.Zero(t, feud.GetIssuerWins())
	assert.Equal(t, uint64(36), feud.GetTargetMerit())
	assert.Equal(t, uint64(15), feud.GetIssuerMerit())

	cases := []struct {
		name  string
		query string
		args  []any
	}{
		{"本局结束时约战已到点", "UPDATE guild_war_feud SET ends_at_ms=? WHERE feud_id=?", []any{testNowMs, feudID}},
		{"约战已收官", "UPDATE guild_war_feud SET status=?, ends_at_ms=? WHERE feud_id=?",
			[]any{uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_FINISHED), testNowMs + 3_600_000, feudID}},
	}
	for i, tc := range cases {
		mustExec(t, f.ctx, f.db, tc.query, tc.args...)
		battleID := 5402 + uint64(i)
		next := warPlainInput(battleID, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true)
		next.FeudID = feudID
		_, err = f.war.SettleWarBattle(f.ctx, next)
		require.ErrorIs(t, err, ErrWarSettleStale, tc.name)
		assert.Zero(t, warBattleRows(t, f, battleID), tc.name)
	}
}

// 约战到点后留结算宽限(war.FeudSettleGraceSec,allowed lateness):宽限内还没收官,照实按进行中返回;约战结束前打完、宽限内才结算到的
// 对局照常计分;过了宽限才收官定胜负,而且只收一次。
func TestGetActiveOrPendingFeud_FinishesOnlyAfterTheSettleGrace(t *testing.T) {
	f := openWarFixture(t)
	const feudID uint64 = 66002
	warSeedFeud(t, f, feudID, testNowMs)
	grace := uint64(war.FeudSettleGraceSec) * 1000

	active, finished, err := f.war.GetActiveOrPendingFeud(f.ctx, warTestHunterGuild, testNowMs-1)
	require.NoError(t, err)
	require.NotNil(t, active, "到点前进行中")
	assert.Nil(t, finished)

	active, finished, err = f.war.GetActiveOrPendingFeud(f.ctx, warTestHunterGuild, testNowMs)
	require.NoError(t, err)
	require.NotNil(t, active, "宽限内还没收官,照实按进行中返回(面板展示由 logic 按 ends_at 判断)")
	assert.Equal(t, uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_ACTIVE), active.GetStatus())
	assert.Nil(t, finished, "宽限内不收官")

	late := warPlainInput(5501, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, true)
	late.Record.FinishedAtMs, late.NowMs = testNowMs-1000, testNowMs-1000 // 约战结束前 1 秒打完
	late.FeudID = feudID
	_, err = f.war.SettleWarBattle(f.ctx, late)
	require.NoError(t, err, "宽限内结算到的约战期内对局照常计分")

	active, finished, err = f.war.GetActiveOrPendingFeud(f.ctx, warTestHunterGuild, testNowMs+grace)
	require.NoError(t, err)
	assert.Nil(t, active)
	require.NotNil(t, finished, "过了宽限收官")
	assert.Equal(t, uint32(pb.GuildWarFeudStatus_GUILD_WAR_FEUD_STATUS_FINISHED), finished.GetStatus())
	assert.Equal(t, uint32(1), finished.GetTargetWins())
	assert.Equal(t, warTestHunterGuild, finished.GetWinnerGuildId(), "宽限内计入的那一局定了胜负")

	active, finished, err = f.war.GetActiveOrPendingFeud(f.ctx, warTestHunterGuild, testNowMs+grace+1)
	require.NoError(t, err)
	assert.Nil(t, active)
	assert.Nil(t, finished, "只收官一次(只播一次)")
}

// 同对手递减按两帮之间双向的近期对局算(ListRecentBattlesBetweenGuilds):攻守两个方向都算,别的帮、窗口外的不算。
// 守旗阵递减只看同一座守旗阵(ListRecentSiegesOnGarrison):同攻方帮、同守方帮(无主灵脉为 0)、同灵脉的守旗阵局。
func TestListRecentWarBattlesForDiminishing(t *testing.T) {
	f := openWarFixture(t)
	since := testNowMs - 1_800_000
	pvp := pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD
	siege := pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_GARRISON_SIEGE
	warInsertBattle(t, f, 5601, pvp, 0, warTestHunterGuild, warTestTargetGuild, testNowMs-1000)
	warInsertBattle(t, f, 5602, pvp, 0, warTestTargetGuild, warTestHunterGuild, testNowMs-2000) // 反方向
	warInsertBattle(t, f, 5603, pvp, 0, warTestHunterGuild, warTestIssuerGuild, testNowMs-500)  // 别的帮
	warInsertBattle(t, f, 5604, pvp, 0, warTestHunterGuild, warTestTargetGuild, since-1)        // 窗口外
	finishedTimes := func(rows []*pb.GuildWarBattleRecord) []uint64 {
		var out []uint64
		for _, r := range rows {
			out = append(out, r.GetFinishedAtMs())
		}
		return out
	}
	for _, pair := range [][2]uint64{{warTestHunterGuild, warTestTargetGuild}, {warTestTargetGuild, warTestHunterGuild}} {
		rows, err := f.war.ListRecentBattlesBetweenGuilds(f.ctx, pair[0], pair[1], since)
		require.NoError(t, err)
		assert.ElementsMatch(t, []uint64{testNowMs - 1000, testNowMs - 2000}, finishedTimes(rows), "%v", pair)
	}

	warInsertBattle(t, f, 5701, siege, 1, warTestHunterGuild, warTestTargetGuild, testNowMs-300)
	warInsertBattle(t, f, 5702, siege, 2, warTestHunterGuild, warTestTargetGuild, testNowMs-300) // 别的灵脉
	warInsertBattle(t, f, 5703, siege, 1, warTestHunterGuild, 0, testNowMs-400)                  // 无主时的灵脉守卫
	warInsertBattle(t, f, 5704, pvp, 1, warTestHunterGuild, warTestTargetGuild, testNowMs-300)   // 不是守旗阵
	rows, err := f.war.ListRecentSiegesOnGarrison(f.ctx, warTestHunterGuild, warTestTargetGuild, 1, since)
	require.NoError(t, err)
	assert.Equal(t, []uint64{testNowMs - 300}, finishedTimes(rows))
	rows, err = f.war.ListRecentSiegesOnGarrison(f.ctx, warTestHunterGuild, 0, 1, since)
	require.NoError(t, err)
	assert.Equal(t, []uint64{testNowMs - 400}, finishedTimes(rows))
}

// ── 守旗阵按成员真实养成登记(docs/planning/guild-play-v2-implementation-plan.md「守旗阵按成员真实养成登记」) ──

const warTestGarrisonGuild uint64 = 9400

// openGarrisonFixture 在 warFixture 之上建一个四人帮:帮主 9401、长老 9402、成员 9403 与 9404。
func openGarrisonFixture(t *testing.T) warFixture {
	t.Helper()
	f := openWarFixture(t)
	seedManagedGuild(t, f.ctx, f.db, warTestGarrisonGuild, warTestZone, 1, 30, 9401,
		map[uint64]uint32{9402: constants.RoleOfficer, 9403: constants.RoleMember, 9404: constants.RoleMember})
	return f
}

// warGarrisonRec 是 logic 按 scene 抓拍填好的一行(这里只关心展示列与载荷原样落库)。
func warGarrisonRec(playerID uint64, level uint32) *pb.GuildWarGarrisonRecord {
	return &pb.GuildWarGarrisonRecord{PlayerId: playerID, PlayerName: "guard", Level: level, SnapshotPayload: []byte{0x08, 0x01}}
}

func warRegisterGarrison(t *testing.T, f warFixture, playerID, nowMs uint64, maxSlots uint32) ([]*pb.GuildWarGarrisonRecord, uint64, error) {
	t.Helper()
	return f.war.RegisterGarrison(f.ctx, warTestGarrisonGuild, playerID, warTestZone, warTestWeekKey, warGarrisonRec(playerID, 60), nowMs, maxSlots, 60)
}

// warGarrisonLayout 把槽位列表写成 [槽号, 玩家号] 对,断言顺序与槽号用。
func warGarrisonLayout(slots []*pb.GuildWarGarrisonRecord) [][2]uint64 {
	out := make([][2]uint64, 0, len(slots))
	for _, s := range slots {
		out = append(out, [2]uint64{uint64(s.GetSlotIndex()), s.GetPlayerId()})
	}
	return out
}

// 置顶只在已占用的槽号之间轮换:目标先挪到临时槽号 0,前面的槽从后往前各后移一格,目标最后放进最小槽号。不连库。
func TestGarrisonPromoteMovesRotateOnlyTheOccupiedSlots(t *testing.T) {
	slots := []*pb.GuildWarGarrisonRecord{{SlotIndex: 1, PlayerId: 11}, {SlotIndex: 3, PlayerId: 33}, {SlotIndex: 4, PlayerId: 44}}
	assert.Equal(t, []garrisonSlotMove{{from: 4, to: 0}, {from: 3, to: 4}, {from: 1, to: 3}, {from: 0, to: 1}}, garrisonPromoteMoves(slots, 2))
	assert.Equal(t, []garrisonSlotMove{{from: 3, to: 0}, {from: 1, to: 3}, {from: 0, to: 1}}, garrisonPromoteMoves(slots, 1))
	assert.Equal(t, uint32(2), firstFreeGarrisonSlot(slots, 5))
	assert.Zero(t, firstFreeGarrisonSlot(slots[:1], 1))
	assert.Equal(t, uint32(3), garrisonSlotOf(slots, 33))
	assert.Zero(t, garrisonSlotOf(slots, 99))
}

// 登记按空槽依次占位、刷新留在原槽;冷却按本人上一次登记判,先下阵再登记也绕不开(原写法只在已有槽位时判);满员回 ErrWarGarrisonFull。
func TestRegisterGarrison_SlotsCooldownAndFull(t *testing.T) {
	f := openGarrisonFixture(t)
	_, next, err := warRegisterGarrison(t, f, 9401, testNowMs, 5)
	require.NoError(t, err)
	assert.Equal(t, testNowMs+60_000, next)
	_, _, err = warRegisterGarrison(t, f, 9403, testNowMs, 5)
	require.NoError(t, err)
	slots, _, err := warRegisterGarrison(t, f, 9404, testNowMs, 5)
	require.NoError(t, err)
	assert.Equal(t, [][2]uint64{{1, 9401}, {2, 9403}, {3, 9404}}, warGarrisonLayout(slots))
	assert.Empty(t, slots[0].GetSnapshotPayload(), "登记应答只带展示列")

	_, _, err = warRegisterGarrison(t, f, 9401, testNowMs+59_000, 5)
	require.ErrorIs(t, err, ErrWarGarrisonCooldown)
	_, err = f.war.WithdrawGarrison(f.ctx, warTestGarrisonGuild, 9401, 9401)
	require.NoError(t, err)
	_, _, err = warRegisterGarrison(t, f, 9401, testNowMs+59_000, 5)
	require.ErrorIs(t, err, ErrWarGarrisonCooldown, "先下阵再登记照样受冷却")
	slots, _, err = warRegisterGarrison(t, f, 9401, testNowMs+60_000, 5)
	require.NoError(t, err)
	assert.Equal(t, [][2]uint64{{1, 9401}, {2, 9403}, {3, 9404}}, warGarrisonLayout(slots), "下阵空出的 1 号槽由他重新占回")

	slots, _, err = f.war.RegisterGarrison(f.ctx, warTestGarrisonGuild, 9403, warTestZone, warTestWeekKey,
		warGarrisonRec(9403, 61), testNowMs+60_000, 5, 60)
	require.NoError(t, err)
	assert.Equal(t, [][2]uint64{{1, 9401}, {2, 9403}, {3, 9404}}, warGarrisonLayout(slots), "刷新留在原槽")
	assert.Equal(t, uint32(61), slots[1].GetLevel(), "展示列跟着新快照走")
	stored, err := f.war.ListGarrisonSnapshots(f.ctx, warTestGarrisonGuild)
	require.NoError(t, err)
	require.Len(t, stored, 3)
	assert.Equal(t, []byte{0x08, 0x01}, stored[1].GetSnapshotPayload(), "开局读得到载荷")

	_, _, err = warRegisterGarrison(t, f, 9402, testNowMs, 3)
	require.ErrorIs(t, err, ErrWarGarrisonFull)
	_, _, err = f.war.RegisterGarrison(f.ctx, warTestGarrisonGuild, warTestHunter, warTestZone, warTestWeekKey,
		warGarrisonRec(warTestHunter, 60), testNowMs, 5, 60)
	require.ErrorIs(t, err, ErrNotGuildMember, "别帮的人登记不进来")
}

// 撤下他人与置顶只认锁住的成员行里的帮主 / 长老;本人随时可下自己的阵;目标没有槽位或已在最前按幂等成功处理。
func TestWithdrawAndPromoteGarrison_RolesAndOrder(t *testing.T) {
	f := openGarrisonFixture(t)
	for _, player := range []uint64{9401, 9403, 9404} {
		_, _, err := warRegisterGarrison(t, f, player, testNowMs, 5)
		require.NoError(t, err)
	}
	_, err := f.war.WithdrawGarrison(f.ctx, warTestGarrisonGuild, 9403, 9404)
	require.ErrorIs(t, err, ErrRankTooLow, "成员不能撤下别人")
	_, err = f.war.PromoteGarrison(f.ctx, warTestGarrisonGuild, 9403, 9403)
	require.ErrorIs(t, err, ErrRankTooLow, "成员不能置顶,自己的也不行")
	_, err = f.war.PromoteGarrison(f.ctx, warTestGarrisonGuild, 9402, warTestHunter)
	require.ErrorIs(t, err, ErrTargetNotMember)

	slots, err := f.war.PromoteGarrison(f.ctx, warTestGarrisonGuild, 9402, 9404)
	require.NoError(t, err)
	assert.Equal(t, [][2]uint64{{1, 9404}, {2, 9401}, {3, 9403}}, warGarrisonLayout(slots), "长老把 3 号槽置顶,其余按原顺序后移")
	slots, err = f.war.PromoteGarrison(f.ctx, warTestGarrisonGuild, 9401, 9404)
	require.NoError(t, err)
	assert.Equal(t, [][2]uint64{{1, 9404}, {2, 9401}, {3, 9403}}, warGarrisonLayout(slots), "已在最前不动")
	slots, err = f.war.PromoteGarrison(f.ctx, warTestGarrisonGuild, 9401, 9402)
	require.NoError(t, err)
	assert.Len(t, slots, 3, "目标没有槽位不动")

	slots, err = f.war.WithdrawGarrison(f.ctx, warTestGarrisonGuild, 9402, 9401)
	require.NoError(t, err)
	assert.Equal(t, [][2]uint64{{1, 9404}, {3, 9403}}, warGarrisonLayout(slots), "长老撤下帮主,空槽留在原处")
	slots, err = f.war.PromoteGarrison(f.ctx, warTestGarrisonGuild, 9401, 9403)
	require.NoError(t, err)
	assert.Equal(t, [][2]uint64{{1, 9403}, {3, 9404}}, warGarrisonLayout(slots), "只在已占用的槽号之间轮换")
	for i := 0; i < 2; i++ {
		slots, err = f.war.WithdrawGarrison(f.ctx, warTestGarrisonGuild, 9403, 9403)
		require.NoError(t, err)
		assert.Equal(t, [][2]uint64{{3, 9404}}, warGarrisonLayout(slots), "本人下阵,重复下阵幂等")
	}
}

// 踢人、退帮在删成员行的同一事务里删他的守旗阵槽位(原先是提交之后另跑一条删除、错误被丢弃);别人的槽位不动。
func TestKickAndLeaveRemoveTheGarrisonSlotInTheSameTransaction(t *testing.T) {
	f := openGarrisonFixture(t)
	for _, player := range []uint64{9401, 9403, 9404} {
		_, _, err := warRegisterGarrison(t, f, player, testNowMs, 5)
		require.NoError(t, err)
	}
	_, err := f.repo.KickMember(f.ctx, warTestGarrisonGuild, 9401, 9403, testNowMs+10)
	require.NoError(t, err)
	_, err = f.repo.LeaveGuild(f.ctx, warTestGarrisonGuild, 9404, testNowMs+20)
	require.NoError(t, err)

	slots, err := f.war.ListGarrisonSlots(f.ctx, warTestGarrisonGuild)
	require.NoError(t, err)
	assert.Equal(t, [][2]uint64{{1, 9401}}, warGarrisonLayout(slots))
	var left int
	require.NoError(t, f.db.QueryRowContext(f.ctx, "SELECT COUNT(*) FROM guild_war_garrison WHERE player_id IN (?,?)", 9403, 9404).Scan(&left))
	assert.Zero(t, left, "被踢、退帮的人在任何帮都没有守旗槽")
}
