package logic

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	scenepb "proto/scene"
	"scene_manager/internal/config"
	tablepb "shared/generated/pb/table"
	"shared/generated/table"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestWorldChannelRouting_ConfigValidation(t *testing.T) {
	// 默认合法（Fill-First + 软上限 200）。
	var def config.Config
	assert.NoError(t, def.ValidateWorldChannelRouting())
	assert.Equal(t, config.WorldChannelPickPolicyFillFirst, def.EffectiveChannelPickPolicy())
	assert.Equal(t, int64(200), def.EffectiveChannelSoftFillThreshold())

	// least_loaded 合法且软上限为 0。
	ll := config.Config{WorldChannelRouting: config.WorldChannelRoutingConfig{PickPolicy: config.WorldChannelPickPolicyLeastLoaded}}
	assert.NoError(t, ll.ValidateWorldChannelRouting())
	assert.Equal(t, int64(0), ll.EffectiveChannelSoftFillThreshold())

	// 非法策略名拒启。
	badPolicy := config.Config{WorldChannelRouting: config.WorldChannelRoutingConfig{PickPolicy: "random"}}
	assert.Error(t, badPolicy.ValidateWorldChannelRouting())

	// 负软上限拒启。
	badSoft := config.Config{WorldChannelRouting: config.WorldChannelRoutingConfig{SoftFillThreshold: -1}}
	assert.Error(t, badSoft.ValidateWorldChannelRouting())

	// 自动缩容开启时，软上限必须落在 [2*ScaleIn, ScaleOut) 迟滞带内。
	tooLow := config.Config{
		WorldChannelRouting: config.WorldChannelRoutingConfig{SoftFillThreshold: 150},
		WorldAutoscale:      config.WorldAutoscaleConfig{Enabled: true, ScaleInPlayerThreshold: 100, ScaleOutPlayerThreshold: 2000},
	}
	assert.Error(t, tooLow.ValidateWorldChannelRouting())

	tooHigh := config.Config{
		WorldChannelRouting: config.WorldChannelRoutingConfig{SoftFillThreshold: 2000},
		WorldAutoscale:      config.WorldAutoscaleConfig{Enabled: true, ScaleInPlayerThreshold: 100, ScaleOutPlayerThreshold: 2000},
	}
	assert.Error(t, tooHigh.ValidateWorldChannelRouting())

	okHysteresis := config.Config{
		WorldChannelRouting: config.WorldChannelRoutingConfig{SoftFillThreshold: 200},
		WorldAutoscale:      config.WorldAutoscaleConfig{Enabled: true, ScaleInPlayerThreshold: 100, ScaleOutPlayerThreshold: 2000},
	}
	assert.NoError(t, okHysteresis.ValidateWorldChannelRouting())
}

func TestReserveBestWorldChannelForEnter_FillFirstHonorsLineNoAndFallsBack(t *testing.T) {
	sc, mr := newTestSvcCtx(t, "node-1")
	sc.Config.WorldChannelRouting.SoftFillThreshold = 3
	const confID uint64 = 2
	// sceneB 数值更大但被编为 1 线，sceneA 数值更小但被编为 2 线，验证按线号而非 scene_id 优先聚人。
	const sceneA, sceneB uint64 = 9001, 9002
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "10")
	mr.SAdd(worldChannelsKey(testZoneId, confID), strconv.FormatUint(sceneA, 10), strconv.FormatUint(sceneB, 10))
	mr.Set(sceneNodeKey(testZoneId, sceneA), "10")
	mr.Set(sceneNodeKey(testZoneId, sceneB), "10")
	mr.HSet(worldChannelLineNoKey(testZoneId, confID), strconv.FormatUint(sceneB, 10), "1")
	mr.HSet(worldChannelLineNoKey(testZoneId, confID), strconv.FormatUint(sceneA, 10), "2")

	// 1 线已有 2 人 (<3)，2 线为空：Fill-First 仍优先把新玩家聚进 1 线。
	seedSceneMembers(mr, sceneB, 2)
	sid, nodeID, err := ReserveBestWorldChannelForEnter(context.Background(), sc, confID, testZoneId, 5001)
	require.NoError(t, err)
	assert.Equal(t, sceneB, sid)
	assert.Equal(t, "10", nodeID)

	// 现在 1 线已达软上限 3 人，下一名玩家自然溢出到 2 线。
	sid, _, err = ReserveBestWorldChannelForEnter(context.Background(), sc, confID, testZoneId, 5002)
	require.NoError(t, err)
	assert.Equal(t, sceneA, sid)

	// 两条线都 >= 软上限(1 线 4 人、2 线 3 人)时，回退至人数更少的 2 线。
	seedSceneMembers(mr, sceneB, 4)
	seedSceneMembers(mr, sceneA, 3)
	sid, _, err = ReserveBestWorldChannelForEnter(context.Background(), sc, confID, testZoneId, 5003)
	require.NoError(t, err)
	assert.Equal(t, sceneA, sid)
}

func TestSelectOrRecoverWorldChannel_FillFirst(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Config.WorldChannelCount = 2
	sc.Config.WorldChannelRouting.SoftFillThreshold = 5
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "10")

	initWorldScenesForZone(context.Background(), sc, testZoneId, []uint64{1001}, true)
	lines, err := GetAllWorldChannels(context.Background(), sc, 1001, testZoneId)
	require.NoError(t, err)
	require.Len(t, lines, 2)
	sorted := sortedUniqueSceneIDs(lines)

	// 1 线有 4 人 (<5)，2 线 0 人 → 仍选 1 线。
	seedSceneMembersVia(sc, sorted[0], 4)
	best, _, err := SelectOrRecoverWorldChannel(context.Background(), sc, 1001, testZoneId)
	require.NoError(t, err)
	assert.Equal(t, sorted[0], best)

	// 1 线达到 5 人 → 溢出到 2 线。
	seedSceneMembersVia(sc, sorted[0], 5)
	best, _, err = SelectOrRecoverWorldChannel(context.Background(), sc, 1001, testZoneId)
	require.NoError(t, err)
	assert.Equal(t, sorted[1], best)
}

// loadWorldTideRule 换上从 dir 读出的灵潮时间表,用例结束换回原实例(本包用例都不调 t.Parallel)。
func loadWorldTideRule(t *testing.T, dir string) *tablepb.WorldTideRuleTable {
	t.Helper()
	orig := table.WorldTideRuleTableManagerInstance
	t.Cleanup(func() { table.WorldTideRuleTableManagerInstance = orig })
	table.WorldTideRuleTableManagerInstance = table.NewWorldTideRuleTableManager()
	require.NoError(t, table.WorldTideRuleTableManagerInstance.Load(dir, false))
	return worldTideRule()
}

// TestWorldTideRule_ExportedRowIsUsable 核对真实导表产物:服务端各处都不再兜底默认值,这一行填坏了灵潮就整个没了。
func TestWorldTideRule_ExportedRowIsUsable(t *testing.T) {
	const tablesDir = "../../../../generated/tables"
	rule := loadWorldTideRule(t, tablesDir)
	require.NotNil(t, rule, "WorldTideRule has no row id=1")
	assert.GreaterOrEqual(t, rule.GetIntervalSeconds(), uint32(60))
	assert.LessOrEqual(t, rule.GetIntervalSeconds(), uint32(86400))
	assert.GreaterOrEqual(t, rule.GetDurationSeconds(), uint32(30))
	assert.LessOrEqual(t, rule.GetDurationSeconds(), rule.GetIntervalSeconds())
	require.NotEmpty(t, rule.GetSceneIds())
	// 灵潮图必须在总览里,否则玩家看不到入口。
	assert.Subset(t, config.WorldMapPlayConfig{}.EffectiveOpenWorldMapIds(), rule.GetSceneIds())

	// 灵潮副本(210..219,C++ PrepareBattle 按此号段查时间表)所在的图必须轮得到,否则永远进不去。
	dungeons := table.NewDungeonTableManager()
	require.NoError(t, dungeons.Load(tablesDir, false))
	for _, row := range dungeons.FindAll() {
		if row.GetId() >= 210 && row.GetId() <= 219 {
			assert.Contains(t, rule.GetSceneIds(), row.GetSceneId(), "tide dungeon %d", row.GetId())
		}
	}
}

func TestWorldTideAndDailyHotspot_Deterministic(t *testing.T) {
	candidates := []uint32{2, 5}
	rule := &tablepb.WorldTideRuleTable{SceneIds: candidates, IntervalSeconds: 3600, DurationSeconds: 2400}
	// 第 0 小时内：第 0 秒激活，第 2399 秒激活，第 2400 秒休潮，第 3600 秒切到下一张图。
	t0 := worldTideAt(0, rule)
	assert.True(t, t0.GetActive())
	assert.Equal(t, uint32(2), t0.GetSceneConfigId())
	assert.Equal(t, uint64(0), t0.GetStartsAtMs())
	assert.Equal(t, uint64(2400_000), t0.GetEndsAtMs())
	assert.Equal(t, uint64(3600_000), t0.GetNextStartsAtMs())

	assert.True(t, worldTideAt(2399, rule).GetActive())

	tRest := worldTideAt(2400, rule)
	assert.False(t, tRest.GetActive())
	assert.Equal(t, uint32(2), tRest.GetSceneConfigId())

	tNext := worldTideAt(3600, rule)
	assert.True(t, tNext.GetActive())
	assert.Equal(t, uint32(5), tNext.GetSceneConfigId())
	assert.Equal(t, uint64(3600), tNext.GetRoundId())

	// 缺行(nil)与没填地图 / 间隔为 0:没有灵潮,也没有今日旺地。
	for _, empty := range []*tablepb.WorldTideRuleTable{
		nil,
		{IntervalSeconds: 3600, DurationSeconds: 2400},
		{SceneIds: candidates, DurationSeconds: 2400},
	} {
		assert.True(t, proto.Equal(&scenepb.WorldTideSnapshot{}, worldTideAt(100, empty)))
	}
	assert.Zero(t, dailyHotspotAt(100, nil))

	// 东八区 05:00 跨日（UTC 21:00）验证：2026-11-22 20:59:59 UTC 与 21:00:00 UTC 必须换图。
	beforeReset := time.Date(2026, 11, 22, 20, 59, 59, 0, time.UTC).Unix()
	atReset := time.Date(2026, 11, 22, 21, 0, 0, 0, time.UTC).Unix()
	assert.NotEqual(t, dailyHotspotAt(beforeReset, candidates), dailyHotspotAt(atReset, candidates))
}

func TestPublishWorldChannelDirectoriesForZone_PublishesWorldMapOverview(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	// 固定一份时间表,不读真表:策划调灵潮不该弄红这条用例。
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "worldtiderule.json"),
		[]byte(`{"data":[{"id":1,"scene_ids":[9000,30,34],"interval_seconds":3600,"duration_seconds":2400}]}`), 0o600))
	loadWorldTideRule(t, dir)
	// 准备 World 表：1(主城)、9000(观海长堤)、30(古庙庭院)、34(瀑布镇)、15(云隐仙府，不在默认开放总览)。
	t.Cleanup(SetWorldConfIdsForTest([]uint64{1, 9000, 30, 34, 15}))
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "10")

	seedMap := func(confID uint64, sceneID uint64, players int) {
		mr.SAdd(worldChannelsKey(testZoneId, confID), strconv.FormatUint(sceneID, 10))
		mr.Set(sceneNodeKey(testZoneId, sceneID), "10")
		if players > 0 {
			seedSceneMembers(mr, sceneID, players)
		}
	}
	seedMap(1, 10001, 10)   // >=8 -> CROWDED
	seedMap(9000, 60001, 3) // 1..7 -> ACTIVE
	seedMap(30, 30001, 2)   // 1..7 -> ACTIVE（默认开放野外图）
	seedMap(34, 40001, 0)   // 0 -> QUIET
	seedMap(15, 100001, 20) // 不在 OpenWorldMapIds [1,30,34,9000]，不应进入总览

	now := time.Unix(2*3600+600, 0).UTC() // roundIndex=2 -> candidates[2]=34 灵潮激活中
	// 放一名在场的神秘商人到地图 34。
	merchant := &scenepb.MysteryMerchantState{
		ZoneId:        testZoneId,
		RoundId:       7200,
		Revision:      1,
		SceneConfigId: 34,
		SceneId:       40001,
		ChannelNo:     1,
		AppearAtMs:    7200_000,
		ExpireAtMs:    9000_000,
	}
	mBytes, err := proto.Marshal(merchant)
	require.NoError(t, err)
	mr.HSet(mysteryMerchantKey(testZoneId), MysteryMerchantStateField, string(mBytes))

	published := PublishWorldChannelDirectoriesForZone(context.Background(), sc, testZoneId, now)
	assert.Equal(t, 5, published)

	raw, err := mr.Get(worldMapOverviewKey(testZoneId))
	require.NoError(t, err)
	var overview scenepb.WorldMapOverview
	require.NoError(t, proto.Unmarshal([]byte(raw), &overview))
	assert.Equal(t, uint32(testZoneId), overview.GetZoneId())
	assert.Equal(t, uint64(now.UnixMilli()), overview.GetUpdatedAtMs())
	assert.True(t, overview.GetTide().GetActive())
	assert.Equal(t, uint32(34), overview.GetTide().GetSceneConfigId())
	assert.Equal(t, uint64(40001), overview.GetTide().GetRecommendedSceneId())
	assert.Equal(t, uint32(1), overview.GetTide().GetRecommendedChannelNo())

	// 仅包含开放图 [1, 30, 34, 9000]，不含非默认总览图 15；协议约定按 scene_config_id 升序下发，与配置里的先后无关。
	require.Len(t, overview.GetMaps(), 4)
	assert.Equal(t, uint32(1), overview.GetMaps()[0].GetSceneConfigId())
	assert.Equal(t, scenepb.WorldMapHeatLevel_WORLD_MAP_HEAT_LEVEL_CROWDED, overview.GetMaps()[0].GetHeatLevel())
	assert.Equal(t, uint32(10), overview.GetMaps()[0].GetTotalPlayerCount())
	assert.False(t, overview.GetMaps()[0].GetIsTideMap())

	assert.Equal(t, uint32(30), overview.GetMaps()[1].GetSceneConfigId())
	assert.Equal(t, scenepb.WorldMapHeatLevel_WORLD_MAP_HEAT_LEVEL_ACTIVE, overview.GetMaps()[1].GetHeatLevel())
	assert.False(t, overview.GetMaps()[1].GetIsTideMap())

	assert.Equal(t, uint32(34), overview.GetMaps()[2].GetSceneConfigId())
	assert.Equal(t, scenepb.WorldMapHeatLevel_WORLD_MAP_HEAT_LEVEL_QUIET, overview.GetMaps()[2].GetHeatLevel())
	assert.True(t, overview.GetMaps()[2].GetIsTideMap())
	assert.True(t, overview.GetMaps()[2].GetHasMysteryMerchant())
	assert.Equal(t, uint64(40001), overview.GetMaps()[2].GetRecommendedSceneId())

	assert.Equal(t, uint32(9000), overview.GetMaps()[3].GetSceneConfigId())
	assert.Equal(t, scenepb.WorldMapHeatLevel_WORLD_MAP_HEAT_LEVEL_ACTIVE, overview.GetMaps()[3].GetHeatLevel())
	assert.False(t, overview.GetMaps()[3].GetHasMysteryMerchant())
}

func TestPickMerchantChannelWithTideBias(t *testing.T) {
	candidates := []merchantChannel{
		{confID: 1, sceneID: 101, channelNo: 1},
		{confID: 2, sceneID: 201, channelNo: 1},
		{confID: 2, sceneID: 202, channelNo: 2},
		{confID: 5, sceneID: 501, channelNo: 1},
	}

	// 命中灵潮倾向（roll 20 < 80）：优先落到灵潮图 2 的最小线号 201。
	got, ok := pickMerchantChannelWithTideBias(candidates, 101, 2, 80, &scriptedMerchantRand{values: []uint64{20}})
	require.True(t, ok)
	assert.Equal(t, uint64(201), got.sceneID)

	// 上一轮恰好在 201：避开 201 后仍落在灵潮图 2 的 202。
	got, ok = pickMerchantChannelWithTideBias(candidates, 201, 2, 80, &scriptedMerchantRand{values: []uint64{10}})
	require.True(t, ok)
	assert.Equal(t, uint64(202), got.sceneID)

	// 未命中灵潮倾向（roll 95 >= 80）：从避让后的全池随机挑（下标 0 -> 101）。
	got, ok = pickMerchantChannelWithTideBias(candidates, 501, 2, 80, &scriptedMerchantRand{values: []uint64{95, 0}})
	require.True(t, ok)
	assert.Equal(t, uint64(101), got.sceneID)

	// 倾向关闭（bias=0）：不额外消耗随机数，直接全池选。
	got, ok = pickMerchantChannelWithTideBias(candidates, 0, 2, 0, &scriptedMerchantRand{values: []uint64{3}})
	require.True(t, ok)
	assert.Equal(t, uint64(501), got.sceneID)
}
