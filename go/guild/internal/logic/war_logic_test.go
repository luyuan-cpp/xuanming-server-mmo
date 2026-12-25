package logic

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"guild/internal/constants"
	"guild/internal/data"
	"guild/internal/war"
	battlepb "proto/battle"
	assetpb "proto/common/asset"
	pb "proto/guild"
	matchpb "proto/match"
	"shared/assetop"
	"shared/currencytype"
	"shared/serviceauth"
)

type stubMatchInternalForWar struct {
	matchpb.MatchInternalClient
	captured  *matchpb.StartGuildWarBattleRequest
	teams     map[uint64]*matchpb.PlayerTeam
	teamsErr  error
	teamsRead *matchpb.ReadPlayerTeamsRequest
}

func (s *stubMatchInternalForWar) ReadPlayerTeams(_ context.Context, in *matchpb.ReadPlayerTeamsRequest, _ ...grpc.CallOption) (*matchpb.ReadPlayerTeamsResponse, error) {
	s.teamsRead = proto.Clone(in).(*matchpb.ReadPlayerTeamsRequest)
	resp := &matchpb.ReadPlayerTeamsResponse{Teams: map[uint64]*matchpb.PlayerTeam{}}
	for _, id := range in.GetPlayerIds() {
		if team := s.teams[id]; team != nil {
			resp.Teams[id] = team
		}
	}
	return resp, s.teamsErr
}

func (s *stubMatchInternalForWar) StartGuildWarBattle(_ context.Context, in *matchpb.StartGuildWarBattleRequest, _ ...grpc.CallOption) (*matchpb.StartGuildWarBattleResponse, error) {
	s.captured = proto.Clone(in).(*matchpb.StartGuildWarBattleRequest)
	return &matchpb.StartGuildWarBattleResponse{BattleId: 778899}, nil
}

func TestGuildWarSignedStarterSignsAndPreservesPayload(t *testing.T) {
	const secret = "guild-war-signing-secret-at-least-32-bytes-long!"
	stub := &stubMatchInternalForWar{}
	starter, err := NewSignedWarStarter(stub, secret)
	require.NoError(t, err)

	req := &matchpb.StartGuildWarBattleRequest{
		MatchMode:         uint32(matchpb.MatchMode_MATCH_MODE_GUILD_WAR_PVP),
		AttackerPlayerIds: []uint64{101},
		DefenderPlayerIds: []uint64{202},
		ActivityContext: &battlepb.BattleActivityContext{
			Kind: battlepb.EBattleActivityKind_BATTLE_ACTIVITY_KIND_GUILD_WAR,
			GuildWar: &battlepb.GuildWarBattleContext{
				WarBattleKind:   uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD),
				AttackerGuildId: 10,
				DefenderGuildId: 20,
				ZoneId:          1,
			},
		},
	}
	resp, err := starter.StartGuildWarBattle(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, uint64(778899), resp.GetBattleId())
	require.NotNil(t, stub.captured)
	require.NotNil(t, stub.captured.GetAuth())
	require.Equal(t, "guild", stub.captured.GetAuth().GetCaller())

	verifier, err := serviceauth.New(map[string]string{"guild": secret})
	require.NoError(t, err)
	_, err = verifier.Verify(context.Background(), matchpb.MatchInternal_StartGuildWarBattle_FullMethodName, stub.captured)
	require.NoError(t, err)

	_, err = starter.ReadPlayerTeams(context.Background(), &matchpb.ReadPlayerTeamsRequest{PlayerIds: []uint64{101, 202}})
	require.NoError(t, err)
	_, err = verifier.Verify(context.Background(), matchpb.MatchInternal_ReadPlayerTeams_FullMethodName, stub.teamsRead)
	require.NoError(t, err)
}

func TestGuildWarSilverItemBundle(t *testing.T) {
	empty, err := buildSilverItemBundle(0)
	require.NoError(t, err)
	require.Nil(t, empty)

	raw, err := buildSilverItemBundle(5000, &assetpb.ItemGrant{ConfigId: 9001, Count: 2})
	require.NoError(t, err)
	var b assetpb.AssetBundle
	require.NoError(t, proto.Unmarshal(raw, &b))
	require.Len(t, b.GetCurrencies(), 1)
	require.Equal(t, currencytype.Gold, b.GetCurrencies()[0].GetCurrencyType())
	require.Equal(t, uint64(5000), b.GetCurrencies()[0].GetAmount())
	require.Len(t, b.GetItems(), 1)
	require.Equal(t, uint32(9001), b.GetItems()[0].GetConfigId())
}

// 守旗阵登记存的是 scene 抓拍的本人快照:展示列取自快照,快照不是本人的或超过载荷上限一律拒绝(不入库)。
func TestGarrisonRecordOfTakesTheDisplayColumnsFromTheCapturedSnapshot(t *testing.T) {
	snap := &battlepb.BattlePlayerSnapshot{
		PlayerId: 555, PlayerName: "云中客", Level: 58, AppearanceId: "look-7", AiControlled: true, TeamIndex: 1,
		Pets: []*battlepb.BattlePetSnapshot{{PetId: 9001, PetName: "", PetTableId: 12}, {PetId: 9002, PetName: "二宝", PetTableId: 16}},
	}
	rec, err := garrisonRecordOf(555, snap)
	require.NoError(t, err)
	require.Equal(t, uint64(555), rec.GetPlayerId())
	require.Equal(t, "云中客", rec.GetPlayerName())
	require.Equal(t, uint32(58), rec.GetLevel())
	require.Equal(t, "look-7", rec.GetAppearanceId())
	require.Empty(t, rec.GetPetName(), "没起名的灵宠存空串,客户端按种类显示")
	require.Equal(t, uint32(12), rec.GetPetTableId(), "展示首只出战灵宠")
	var stored battlepb.BattlePlayerSnapshot
	require.NoError(t, proto.Unmarshal(rec.GetSnapshotPayload(), &stored))
	require.True(t, proto.Equal(snap, &stored))

	_, err = garrisonRecordOf(556, snap)
	require.Error(t, err, "别人的快照不入库")
	_, err = garrisonRecordOf(555, nil)
	require.Error(t, err)
	huge := proto.Clone(snap).(*battlepb.BattlePlayerSnapshot)
	huge.PlayerName = string(make([]byte, maxGarrisonSnapshotBytes))
	_, err = garrisonRecordOf(555, huge)
	require.Error(t, err, "超过载荷上限按故障拒绝")
}

// 帮战分辨地图用的清单跟着灵脉表走:换图之后野外直打仍认得出灵脉(原先写死旧图号,换图后灵脉上的直打被当成普通野外)。
func TestWarSceneConfigIDsFollowTheLeylineTable(t *testing.T) {
	ids := warSceneConfigIDs()
	require.Contains(t, ids, war.SafeZoneSceneConfigID)
	for _, ley := range war.AllLeylines {
		require.Contains(t, ids, ley.SceneConfigID, "leyline %d", ley.ID)
	}
	require.Len(t, ids, len(war.AllLeylines)+1)
}

// r2-gw#1:客户端的 leyline_id 只在打守旗阵时采信,bounty_id 只在追杀榜直打时采信;直打活人 / 野外直打 / 一键开战一律丢弃,
// 由服务端按目标推(野外按目标所在场景推灵脉,直打活人按目标自动挂钩追杀令)。
func TestClientWarTargetHintsTrustsOnlyTheFieldOfItsOwnKind(t *testing.T) {
	req := &pb.StartGuildWarBattleRequest{LeylineId: 2, BountyId: 424242, TargetPlayerId: 7}
	cases := []struct {
		kind        pb.GuildWarTargetKind
		wantLeyline uint32
		wantBounty  uint64
	}{
		{pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_LEYLINE_GARRISON, 2, 0},
		{pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_BOUNTY, 0, 424242},
		{pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_LIVE_PLAYER, 0, 0},
		{pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_FIELD_PLAYER, 0, 0},
		{pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_QUICK_AUTO, 0, 0},
		{pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_FEUD_OPPONENT, 0, 0},
		{pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_UNSPECIFIED, 0, 0},
	}
	for _, tc := range cases {
		leyline, bounty := clientWarTargetHints(tc.kind, req)
		require.Equal(t, tc.wantLeyline, leyline, tc.kind.String())
		require.Equal(t, tc.wantBounty, bounty, tc.kind.String())
	}
}

func TestWarBountyExpiryEveryRoundsFoldsToAboutOneMinute(t *testing.T) {
	require.Equal(t, 6, warBountyExpiryEveryRounds(10*time.Second))
	require.Equal(t, 60, warBountyExpiryEveryRounds(time.Second))
	require.Equal(t, 1, warBountyExpiryEveryRounds(time.Minute))
	require.Equal(t, 1, warBountyExpiryEveryRounds(0))
}

func TestGuildWarRPCsFailClosedWithoutSessionOrWarDeps(t *testing.T) {
	l := &GuildLogic{}

	// 无客户端会话一律拒收 Unauthenticated / PermissionDenied。
	_, err := l.GetGuildWarOverview(context.Background(), &pb.GetGuildWarOverviewRequest{})
	require.Error(t, err)
	st, ok := status.FromError(err)
	require.True(t, ok)
	require.Contains(t, []codes.Code{codes.Unauthenticated, codes.PermissionDenied}, st.Code())

	// 带合法客户端会话但未装配 war 依赖时回 ErrWarNotOpen（不返回 gRPC 故障）。
	ctx := clientCtx(1001)
	ovResp, err := l.GetGuildWarOverview(ctx, &pb.GetGuildWarOverviewRequest{})
	require.NoError(t, err)
	require.Equal(t, constants.ErrWarNotOpen, ovResp.GetErrorMessage().GetId())

	startResp, err := l.StartGuildWarBattle(ctx, &pb.StartGuildWarBattleRequest{
		TargetKind: pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_QUICK_AUTO,
	})
	require.NoError(t, err)
	require.Equal(t, constants.ErrWarNotOpen, startResp.GetErrorMessage().GetId())

	feudResp, err := l.IssueGuildWarFeud(ctx, &pb.IssueGuildWarFeudRequest{TargetGuildId: 20})
	require.NoError(t, err)
	require.Equal(t, constants.ErrWarNotOpen, feudResp.GetErrorMessage().GetId())

	respondResp, err := l.RespondGuildWarFeud(ctx, &pb.RespondGuildWarFeudRequest{FeudId: 1, Accept: true})
	require.NoError(t, err)
	require.Equal(t, constants.ErrWarNotOpen, respondResp.GetErrorMessage().GetId())
}

// r2-gw#8:野外点选面板(InspectFieldWarTargets)只露查看者有资格接的单,与追杀榜、开战挂钩、追踪同一口径(war.BountyHuntable):
// 仅发单帮可见的追杀令对别帮一律为空(号、赏金、档位都不露),发单帮自己与全区江湖榜照常显示;别区、已过期、没有单都为空。
func TestFieldTargetBountyHidesGuildOnlyBountiesFromOtherGuilds(t *testing.T) {
	const zone, issuerGuild, otherGuild, nowMs = uint32(7), uint64(9100), uint64(9200), uint64(1_700_000_000_000)
	guildOnly := &pb.GuildWarBountyRecord{
		BountyId: 77001, ZoneId: zone, IssuerGuildId: issuerGuild, PublicBoard: 0,
		Tier: uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_NORMAL_SILVER), EscrowSilver: 4500,
		Status: uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE), ExpiresAtMs: nowMs + 60_000,
	}
	id, silver, tier := fieldTargetBounty(guildOnly, zone, otherGuild, nowMs)
	require.Zero(t, id, "别帮看不到仅本帮可见的单号")
	require.Zero(t, silver, "别帮看不到它的赏金")
	require.Equal(t, pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_UNSPECIFIED, tier)

	id, silver, tier = fieldTargetBounty(guildOnly, zone, issuerGuild, nowMs)
	require.Equal(t, uint64(77001), id, "发单帮自己照常显示")
	require.Equal(t, uint64(4500), silver)
	require.Equal(t, pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_NORMAL_SILVER, tier)

	public := proto.Clone(guildOnly).(*pb.GuildWarBountyRecord)
	public.PublicBoard = 1
	id, _, _ = fieldTargetBounty(public, zone, otherGuild, nowMs)
	require.Equal(t, uint64(77001), id, "全区江湖榜谁都看得到")
	id, _, _ = fieldTargetBounty(public, zone+1, otherGuild, nowMs)
	require.Zero(t, id, "别区的单不显示")
	id, _, _ = fieldTargetBounty(public, zone, otherGuild, nowMs+60_000)
	require.Zero(t, id, "已过期的单不显示")
	id, _, _ = fieldTargetBounty(nil, zone, otherGuild, nowMs)
	require.Zero(t, id)
}

// ── 帮战资产指令的当场投递 ───────────────────────────────────────

// markerRecordingApplier 是假 scene:一律回 RETRY(背包满、玩家不在线这一类),记下每次投递时 ctx 上有没有同步投递标记。
type markerRecordingApplier struct {
	mu      sync.Mutex
	markers []bool
}

var _ assetop.Applier = (*markerRecordingApplier)(nil)

func (a *markerRecordingApplier) Do(ctx context.Context, _ assetop.RPC, _ *assetpb.AssetOpRequest) (assetop.Result, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.markers = append(a.markers, isSyncDelivery(ctx))
	return assetop.Result{Outcome: assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_RETRY}, nil
}

// leaseRecordingStore 记下改期时带来的租约令牌:真库的 Reschedule 按它做 CAS,带错(比如 0)就是 ErrLeaseLost。
// 其余三个方法沿用 countingAssetStore。
type leaseRecordingStore struct {
	countingAssetStore
	tokenMu sync.Mutex
	tokens  []uint64
}

func (s *leaseRecordingStore) Reschedule(_ context.Context, op assetop.Op, _ uint64, _ assetop.Result, _ uint64) error {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	s.tokens = append(s.tokens, op.LeaseToken)
	return nil
}

// TestDeliverWarOpNowCarriesLeaseTokenAndSyncMarker:帮战资产指令的当场投递
//   - 带上插行时写进行里的租约令牌(AssetOpRow.AssetOp() 不带令牌,"领取方自己填"):带 0 投下去,scene 回 RETRY 时
//     Reschedule 的令牌 CAS 落空(ErrLeaseLost),这一行要干等到插行租约过期才轮到重投循环;
//   - 玩家 RPC 那条路(syncDeliverWarOp)打同步投递标记,帮战结算(deliverWarOpNow)不打 —— 结算时没有人拿着回包,
//     终结回调得照常推送;
//   - 被改期(行仍 PENDING,交给重投循环)报 PENDING,不报"已到账"。
func TestDeliverWarOpNowCarriesLeaseTokenAndSyncMarker(t *testing.T) {
	applier := &markerRecordingApplier{}
	store := &leaseRecordingStore{}
	loop, err := assetop.NewLoop(assetop.DefaultLoopConfig(), store, applier, nil, time.Now)
	require.NoError(t, err)
	l := NewGuildLogic(nil, nil, nil, nil)
	l.war = &WarDeps{Loop: loop, SyncBudget: defaultSyncBudget}
	payload, err := buildSilverItemBundle(500)
	require.NoError(t, err)
	row := data.AssetOpRow{
		OpID: 7001, PlayerID: 42, GuildID: 9,
		Stream: assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT, Seq: 1, StreamEpoch: 1,
		Kind: pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_WAR_REWARD, Payload: payload,
	}
	pending := pb.GuildAssetOrderStatus_GUILD_ASSET_ORDER_STATUS_PENDING

	assert.Equal(t, pending, l.syncDeliverWarOp(context.Background(), row, 7001), "领取 / 发单:令牌 = op_id")
	assert.Equal(t, pending, l.deliverWarOpNow(context.Background(), row, 900123), "结算:令牌 = battle_id")

	assert.Equal(t, []bool{true, false}, applier.markers)
	assert.Equal(t, []uint64{7001, 900123}, store.tokens)
}

// TestDeliverWarOpNowUndecodableRowStaysPending:指令行载荷解不开(坏行)时不投、报 PENDING —— 行已提交,交给重投循环与对账。
func TestDeliverWarOpNowUndecodableRowStaysPending(t *testing.T) {
	applier := &markerRecordingApplier{}
	store := &leaseRecordingStore{}
	loop, err := assetop.NewLoop(assetop.DefaultLoopConfig(), store, applier, nil, time.Now)
	require.NoError(t, err)
	l := NewGuildLogic(nil, nil, nil, nil)
	l.war = &WarDeps{Loop: loop, SyncBudget: defaultSyncBudget}

	got := l.syncDeliverWarOp(context.Background(), data.AssetOpRow{OpID: 7002, PlayerID: 42,
		Stream: assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT, Seq: 1, StreamEpoch: 1}, 7002)

	assert.Equal(t, pb.GuildAssetOrderStatus_GUILD_ASSET_ORDER_STATUS_PENDING, got)
	assert.Empty(t, applier.markers, "坏行不投")
}

// TestWarOrderStatusOf:只有这一次当场投递真的终结了才报终态,且终态与经济页同一张映射(库内 ABANDONED 对外报 ABORTED);
// 投递出错或被改期一律报 PENDING。2026-12-05 之前只要不报错就报 APPLIED,被改期、被拒的也提示"已领取"。
func TestWarOrderStatusOf(t *testing.T) {
	cases := []struct {
		name string
		p    assetop.Processed
		err  error
		want pb.GuildAssetOrderStatus
	}{
		{"投递出错", assetop.Processed{Finalized: true, Status: assetop.StatusApplied}, errors.New("boom"), pb.GuildAssetOrderStatus_GUILD_ASSET_ORDER_STATUS_PENDING},
		{"被改期", assetop.Processed{}, nil, pb.GuildAssetOrderStatus_GUILD_ASSET_ORDER_STATUS_PENDING},
		{"到账", assetop.Processed{Finalized: true, Status: assetop.StatusApplied}, nil, pb.GuildAssetOrderStatus_GUILD_ASSET_ORDER_STATUS_APPLIED},
		{"部分到账", assetop.Processed{Finalized: true, Status: assetop.StatusAppliedPartial}, nil, pb.GuildAssetOrderStatus_GUILD_ASSET_ORDER_STATUS_APPLIED_PARTIAL},
		{"被拒", assetop.Processed{Finalized: true, Status: assetop.StatusRejected}, nil, pb.GuildAssetOrderStatus_GUILD_ASSET_ORDER_STATUS_REJECTED},
		{"中止", assetop.Processed{Finalized: true, Status: assetop.StatusAborted}, nil, pb.GuildAssetOrderStatus_GUILD_ASSET_ORDER_STATUS_ABORTED},
		{"放弃", assetop.Processed{Finalized: true, Status: assetop.StatusAbandoned}, nil, pb.GuildAssetOrderStatus_GUILD_ASSET_ORDER_STATUS_ABORTED},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, warOrderStatusOf(tc.p, tc.err), tc.name)
	}
}
