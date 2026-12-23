package ranked

import (
	"math"
	"path/filepath"
	"testing"

	matchpb "proto/match"
	tablepb "shared/generated/pb/table"
	"shared/generated/table"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestBuildFromRealTables(t *testing.T) {
	tableDir := filepath.Join("..", "..", "..", "..", "generated", "tables")
	ts, err := table.Prepare(tableDir, false)
	require.NoError(t, err)

	cat, err := BuildFromTableSet(ts)
	require.NoError(t, err)
	require.Equal(t, uint32(4), cat.RuleVersion())
	require.Equal(t, uint32(5), cat.BattleConfigId())
	require.Equal(t, uint32(6), cat.WinMilestoneMatches())
	require.Len(t, cat.PresetViews(), 6)
	require.Len(t, cat.Fingerprint(), 64)
	require.Equal(t, DefaultFallback().Fingerprint(), cat.Fingerprint(), "DefaultFallback 必须与真实 V2 配表保持同一确定性指纹")
	for _, view := range cat.PresetViews() {
		require.Len(t, view.GetSkillIds(), 4, "V2 预设 id=%d 必须满编 4 技能", view.GetPresetId())
	}

	defC, defP := cat.DefaultPresets()
	require.Equal(t, uint32(101), defC)
	require.Equal(t, uint32(201), defP)

	for _, cid := range []uint32{101, 102, 103} {
		for _, pid := range []uint32{201, 202, 203} {
			require.True(t, cat.IsValidPair(cid, pid), "pair (%d,%d) should be valid", cid, pid)
		}
	}
	require.False(t, cat.IsValidPair(201, 101))
	require.False(t, cat.IsValidPair(999, 201))
	require.False(t, cat.IsValidPair(101, 999))

	// 支援预设(守心 103、护主 203)只在每侧 3 人及以上的对人局提供,打怪(0)不受限;默认预设各档都可用。
	// docs/planning/balance-round3-rules-20261221.md 第 5 项
	for _, id := range []uint32{103, 203} {
		require.False(t, cat.IsAvailableForPvpTeamSize(id, 1), "preset %d in 1V1", id)
		require.False(t, cat.IsAvailableForPvpTeamSize(id, 2), "preset %d in 2V2", id)
		require.True(t, cat.IsAvailableForPvpTeamSize(id, 3), "preset %d in 3V3", id)
		require.True(t, cat.IsAvailableForPvpTeamSize(id, 5), "preset %d in 5V5", id)
		require.True(t, cat.IsAvailableForPvpTeamSize(id, 0), "preset %d in PVE", id)
	}
	for _, id := range []uint32{101, 102, 201, 202} {
		require.True(t, cat.IsAvailableForPvpTeamSize(id, 1), "preset %d in 1V1", id)
	}
	require.False(t, cat.IsAvailableForPvpTeamSize(999, 0))

	// 残局坊的禁招名单按它判断:人物、宝宝预设都查,没带的技能和不存在的预设都是 false。
	require.True(t, cat.PresetCarriesSkill(101, 10039))
	require.True(t, cat.PresetCarriesSkill(201, 13005))
	require.False(t, cat.PresetCarriesSkill(101, 10023))
	require.False(t, cat.PresetCarriesSkill(999, 10039))

	// V2 五段边界与未亮段规则(新号 1500 初试起步，净胜 2 场 1532 破冰升青锋)
	require.Equal(t, matchpb.RankedTier_RANKED_TIER_UNSPECIFIED, cat.TierFor(185000, false))
	require.Equal(t, matchpb.RankedTier_RANKED_TIER_CHUSHI, cat.TierFor(150000, true))
	require.Equal(t, matchpb.RankedTier_RANKED_TIER_CHUSHI, cat.TierFor(151999, true))
	require.Equal(t, matchpb.RankedTier_RANKED_TIER_QINGFENG, cat.TierFor(152000, true))
	require.Equal(t, matchpb.RankedTier_RANKED_TIER_QINGFENG, cat.TierFor(159999, true))
	require.Equal(t, matchpb.RankedTier_RANKED_TIER_YUNZHANG, cat.TierFor(160000, true))
	require.Equal(t, matchpb.RankedTier_RANKED_TIER_TIANSHU, cat.TierFor(172000, true))
	require.Equal(t, matchpb.RankedTier_RANKED_TIER_WUSHUANG, cat.TierFor(185000, true))

	// 硬上限分差窗口: 永不退化为 +Inf
	curve := cat.RankedCurve()
	require.Equal(t, uint32(100), curve.SpreadPoints(0))
	require.Equal(t, uint32(100), curve.SpreadPoints(29))
	require.Equal(t, uint32(200), curve.SpreadPoints(30))
	require.Equal(t, uint32(200), curve.SpreadPoints(89))
	require.Equal(t, uint32(300), curve.SpreadPoints(90))
	require.Equal(t, uint32(300), curve.SpreadPoints(36000))
	require.False(t, math.IsInf(curve.AnchorCenti(999_999_000), 1))
	require.Equal(t, 30000.0, curve.AnchorCenti(999_999_000))
}

func TestBuildRejectsBrokenPresets(t *testing.T) {
	base := DefaultFallback().Rule()
	badWeight := []*tablepb.RankedPresetTable{
		{Id: 101, RoleKind: RoleKindCharacter, WeightCon: 2, WeightSpi: 2, WeightStr: 2, WeightAgi: 0, SkillIds: []uint32{10002}},
		{Id: 203, RoleKind: RoleKindPet, PetTableId: 12, WeightCon: 2, WeightSpi: 2, WeightStr: 0, WeightAgi: 1, SkillIds: []uint32{10010}, PetEntryIds: []uint32{503}, PetEntryPoints: []uint32{20}},
	}
	_, err := NewFromRows(base, badWeight)
	require.Error(t, err)

	badBudget := []*tablepb.RankedPresetTable{
		{Id: 101, RoleKind: RoleKindCharacter, WeightCon: 1, WeightSpi: 0, WeightStr: 3, WeightAgi: 1, SkillIds: []uint32{10002}},
		{Id: 203, RoleKind: RoleKindPet, PetTableId: 12, WeightCon: 2, WeightSpi: 2, WeightStr: 0, WeightAgi: 1, SkillIds: []uint32{10010}, PetEntryIds: []uint32{503}, PetEntryPoints: []uint32{15}},
	}
	_, err = NewFromRows(base, badBudget)
	require.Error(t, err)
}

// 默认预设是存档与各入口兜底的值,1V1 也得能用:默认宝宝指向只在 3 人及以上提供的护主(203)时整表拒绝。
func TestBuildRejectsDefaultPresetNotOfferedIn1v1(t *testing.T) {
	fallback := DefaultFallback()
	rule := proto.Clone(fallback.Rule()).(*tablepb.RankedRuleTable)
	rule.DefaultPetPresetId = 203
	_, err := NewFromRows(rule, fallback.sorted)
	require.ErrorContains(t, err, "offered in 1V1")
}

// 预设视图只下发 ID、资源码和数值,名字、定位由客户端按 preset_id 查 RankedPreset 表(本地化设计第八节)。
// 兜底目录的表行带着中文,视图里出现一个汉字,就是又有人把表里的文字抄进了应答。
func TestPresetViewsCarryNoDisplayText(t *testing.T) {
	views := DefaultFallback().PresetViews()
	require.NotEmpty(t, views)
	for _, view := range views {
		raw, err := protojson.Marshal(view)
		require.NoError(t, err)
		require.NotRegexp(t, `\p{Han}`, string(raw), "preset %d", view.GetPresetId())
	}
}
