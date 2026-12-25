// Package catalog 把三张配置表编译成匹配服务用的不可变目录
// （docs/design/global-match-hierarchical-pools.md §3.1、§7）：
//
//   - PlayMode：匹配入口白名单，一行 = 一个 (模式, 怪物战斗模板) 组合可以排队或开战；
//   - Dungeon：怪物战斗模板本身（怪物组、人数上限、战斗时长），只描述"打什么"；
//   - ZoneGroup：zone 号段 → 大区，匹配范围树的中间层。
//
// 目录在进程启动时建一次，之后只读；校验失败直接拒绝启动（fail-closed），
// 不带着坏表开放任何入口。入队校验、按池撮合与提交点复核都只读这一份目录。
package catalog

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"match/internal/config"
	"match/internal/scope"

	battlepb "proto/battle"
	matchpb "proto/match"
	"shared/generated/table"

	"google.golang.org/protobuf/proto"
)

// DefaultBattleSeconds 是模板没有填 time_limit 或不在表里（切磋、江湖生死擂的模板 0）时的战斗时长。
// 一回合 = 出手次数 × 1.5 秒 + 回合结束 3 秒 + 收集指令最多 25 秒，30 回合的生死擂要打得完，
// 见 docs/planning/battle-round-flow-and-auto-command-v1.md §五。
const DefaultBattleSeconds = 1800

// MaxBattleSeconds 是单局战斗时长上限（负责人 2026-10-24 拍板 D6）。
const MaxBattleSeconds = 3600

// 回合制引擎按模板时限定回合上限的换算，镜像 cpp/libs/services/battle/constants/turn_battle_constants.h
// （TurnBattleEngine::Initialize）：maxRounds = max(1, ceil(time_limit × 1000 / kRoundDurationMs))，time_limit 为 0
// 或模板不在表里取 kDefaultMaxRounds。两边改动必须同步，TestRoundLimitMirrorsEngine 钉住这几个值。
const (
	EngineRoundDurationMs   = 6000 // turnbattle::kRoundDurationMs
	EngineDefaultRoundLimit = 300  // turnbattle::kDefaultMaxRounds
)

// DungeonRow 是 Dungeon 表里匹配用得到的部分。
type DungeonRow struct {
	Id               uint32
	SceneId          uint32
	MaxTeamSize      uint32
	TimeLimitSeconds uint32
	RoundLimit       uint32
	MonsterCount     int
	BossTrialKind    uint32
	Difficulty       uint32
	GuardMonsterId   uint32
}

// TrialJournalEntryRow 是 TrialJournalEntry 表里匹配建房冻结 trial_context 用得到的部分。
type TrialJournalEntryRow struct {
	Id          uint32
	SourceKind  uint32
	Difficulty  uint32
	VariantKey  string
	RuleVersion uint32
	SeasonId    uint32
	Enabled     bool
}

// PlayModeRow 是 PlayMode 表的一行。
type PlayModeRow struct {
	Id               uint32
	Mode             matchpb.MatchMode
	ConfigId         uint32
	Enabled          bool
	TeamSizeMax      uint32
	AllowedTeamSizes []uint32
}

// SeasonRuleRow 是 SeasonRule 表里匹配动态解析卷三当季试炼格用得到的部分（与 C++ seasonrules::ResolveActiveSeason 同口径）。
type SeasonRuleRow struct {
	Id                uint32
	StartsAtMs        uint64
	EndsAtMs          uint64
	Enabled           bool
	CycleOrder        uint32
	CycleDurationDays uint32
}

// Rows 是建目录的全部输入。生产由 Load 从导表产物读出，单测直接构造。
type Rows struct {
	Dungeons     []DungeonRow
	PlayModes    []PlayModeRow
	ZoneGroups   []scope.Range
	TrialEntries []TrialJournalEntryRow
	SeasonRules  []SeasonRuleRow
}

// Pool 是一个匹配池：同一池里的票才可能进同一局。TeamSize 与票据 team_size 同口径：
// PVE_SOLO 为 1，PVE_TEAM 为同场人数，1V1 为 2，5V5 为 10，PVP_TEAM 为每侧人数。
type Pool struct {
	Mode     matchpb.MatchMode
	ConfigId uint32
	TeamSize uint32
}

// Players 返回这个池一局的总人数。
func (p Pool) Players() int {
	if p.Mode == matchpb.MatchMode_MATCH_MODE_PVP_TEAM || p.Mode == matchpb.MatchMode_MATCH_MODE_SKILL_CLONE {
		return int(p.TeamSize) * 2
	}
	return int(p.TeamSize)
}

type templateKey struct {
	mode     matchpb.MatchMode
	configId uint32
}

// Catalog 是编译后的只读目录。nil 目录只出现在手工构造 ServiceContext 的单测里：
// 此时没有白名单与大区，期限取默认值；生产启动时目录缺失会直接拒绝启动。
type Catalog struct {
	maxSize               map[templateKey]uint32          // 只含 enabled 的入口
	allowedSizes          map[templateKey]map[uint32]bool // 非空时仅开放列明的人数档（冷启动挡位开关）
	dungeons              map[uint32]DungeonRow
	trialContexts         map[uint32]*battlepb.TrialBattleContext            // 永久卷 Dungeon.id → 冻结试炼志上下文（卷一/卷二/卷四）
	seasonalTrialContexts map[uint32]map[uint32]*battlepb.TrialBattleContext // 卷三按 season_id → Dungeon.id → 冻结试炼志上下文（护卫救援/物法易势）
	rankedTrialBySeason   map[uint32]*battlepb.TrialBattleContext            // 卷三按 season_id → 正式人宠会武（PVP_TEAM）试炼上下文
	seasonRules           []SeasonRuleRow                                    // SeasonRule 排期（用于按时刻解析当季 season_id）
	zones                 *scope.Directory
	pools                 []Pool
}

// Load 从导表产物目录读匹配目录依赖的配置表并建目录。
func Load(tableDir string) (*Catalog, error) {
	if err := table.DungeonTableManagerInstance.Load(tableDir, false); err != nil {
		return nil, fmt.Errorf("catalog: load Dungeon table: %w", err)
	}
	if err := table.PlayModeTableManagerInstance.Load(tableDir, false); err != nil {
		return nil, fmt.Errorf("catalog: load PlayMode table: %w", err)
	}
	if err := table.ZoneGroupTableManagerInstance.Load(tableDir, false); err != nil {
		return nil, fmt.Errorf("catalog: load ZoneGroup table: %w", err)
	}
	if err := table.MonsterTableManagerInstance.Load(tableDir, false); err != nil {
		return nil, fmt.Errorf("catalog: load Monster table: %w", err)
	}
	if err := table.TrialJournalEntryTableManagerInstance.Load(tableDir, false); err != nil {
		return nil, fmt.Errorf("catalog: load TrialJournalEntry table: %w", err)
	}
	if err := table.SeasonRuleTableManagerInstance.Load(tableDir, false); err != nil {
		return nil, fmt.Errorf("catalog: load SeasonRule table: %w", err)
	}
	return buildFromManagers(
		table.DungeonTableManagerInstance,
		table.PlayModeTableManagerInstance,
		table.ZoneGroupTableManagerInstance,
		table.MonsterTableManagerInstance,
		table.TrialJournalEntryTableManagerInstance,
		table.SeasonRuleTableManagerInstance,
	)
}

// BuildFromTableSet 从候选 TableSet 编译不可变目录,不触碰全局表单例(两阶段热更与 --validate-tables 专用)。
func BuildFromTableSet(ts *table.TableSet) (*Catalog, error) {
	if ts == nil || ts.Dungeon == nil || ts.PlayMode == nil || ts.ZoneGroup == nil {
		return nil, errors.New("catalog: TableSet missing Dungeon/PlayMode/ZoneGroup tables")
	}
	return buildFromManagers(ts.Dungeon, ts.PlayMode, ts.ZoneGroup, ts.Monster, ts.TrialJournalEntry, ts.SeasonRule)
}

func buildFromManagers(
	dungeons *table.DungeonTableManager,
	playModes *table.PlayModeTableManager,
	zoneGroups *table.ZoneGroupTableManager,
	monsters *table.MonsterTableManager,
	trialEntries *table.TrialJournalEntryTableManager,
	seasonRules *table.SeasonRuleTableManager,
) (*Catalog, error) {
	var rows Rows
	for _, row := range dungeons.FindAll() {
		monsterCount := 0
		var guardMonsterId uint32
		for _, monsterId := range row.GetMonster() {
			if monsterId == 0 {
				continue
			}
			monsterCount++
			if guardMonsterId == 0 && monsters != nil {
				if m, ok := monsters.FindById(monsterId); ok && m.GetIsBoss() == 0 {
					guardMonsterId = monsterId
				}
			}
		}
		rows.Dungeons = append(rows.Dungeons, DungeonRow{
			Id:               row.GetId(),
			SceneId:          row.GetSceneId(),
			MaxTeamSize:      row.GetMaxTeamSize(),
			TimeLimitSeconds: row.GetTimeLimit(),
			RoundLimit:       row.GetRoundLimit(),
			MonsterCount:     monsterCount,
			BossTrialKind:    row.GetBossTrialKind(),
			Difficulty:       row.GetDifficulty(),
			GuardMonsterId:   guardMonsterId,
		})
	}
	for _, row := range playModes.FindAll() {
		var allowed []uint32
		for _, size := range row.GetAllowedTeamSizes() {
			if size != 0 {
				allowed = append(allowed, size)
			}
		}
		rows.PlayModes = append(rows.PlayModes, PlayModeRow{
			Id:               row.GetId(),
			Mode:             matchpb.MatchMode(row.GetMatchMode()),
			ConfigId:         row.GetBattleConfigId(),
			Enabled:          row.GetEnabled(),
			TeamSizeMax:      row.GetTeamSizeMax(),
			AllowedTeamSizes: allowed,
		})
	}
	for _, row := range zoneGroups.FindAll() {
		rows.ZoneGroups = append(rows.ZoneGroups, scope.Range{GroupID: row.GetGroupId(), ZoneBegin: row.GetZoneBegin(), ZoneEnd: row.GetZoneEnd()})
	}
	if trialEntries != nil {
		for _, row := range trialEntries.FindAll() {
			rows.TrialEntries = append(rows.TrialEntries, TrialJournalEntryRow{
				Id:          row.GetId(),
				SourceKind:  row.GetSourceKind(),
				Difficulty:  row.GetDifficulty(),
				VariantKey:  row.GetVariantKey(),
				RuleVersion: row.GetRuleVersion(),
				SeasonId:    row.GetSeasonId(),
				Enabled:     row.GetEnabled(),
			})
		}
	}
	if seasonRules != nil {
		for _, row := range seasonRules.FindAll() {
			rows.SeasonRules = append(rows.SeasonRules, SeasonRuleRow{
				Id:                row.GetId(),
				StartsAtMs:        row.GetStartsAtMs(),
				EndsAtMs:          row.GetEndsAtMs(),
				Enabled:           row.GetEnabled(),
				CycleOrder:        row.GetCycleOrder(),
				CycleDurationDays: row.GetCycleDurationDays(),
			})
		}
	}
	return New(rows)
}

// New 校验并编译目录。任何一行不合法都整体拒绝，不部分开放。
func New(rows Rows) (*Catalog, error) {
	c := &Catalog{
		maxSize:               map[templateKey]uint32{},
		allowedSizes:          map[templateKey]map[uint32]bool{},
		dungeons:              map[uint32]DungeonRow{},
		trialContexts:         map[uint32]*battlepb.TrialBattleContext{},
		seasonalTrialContexts: map[uint32]map[uint32]*battlepb.TrialBattleContext{},
		rankedTrialBySeason:   map[uint32]*battlepb.TrialBattleContext{},
		seasonRules:           append([]SeasonRuleRow(nil), rows.SeasonRules...),
	}
	for _, d := range rows.Dungeons {
		if _, dup := c.dungeons[d.Id]; dup || d.Id == 0 {
			return nil, fmt.Errorf("catalog: Dungeon row id=%d is duplicated or 0", d.Id)
		}
		c.dungeons[d.Id] = d
	}
	trialContexts, seasonalTrialContexts, rankedTrialBySeason, err := buildTrialContexts(c.dungeons, rows.TrialEntries)
	if err != nil {
		return nil, err
	}
	c.trialContexts = trialContexts
	c.seasonalTrialContexts = seasonalTrialContexts
	c.rankedTrialBySeason = rankedTrialBySeason
	seen := map[templateKey]uint32{}
	for _, row := range rows.PlayModes {
		key := templateKey{mode: row.Mode, configId: row.ConfigId}
		if prev, dup := seen[key]; dup {
			return nil, fmt.Errorf("catalog: PlayMode rows %d and %d have a duplicate (mode, template)", prev, row.Id)
		}
		seen[key] = row.Id
		if err := c.validate(row); err != nil {
			return nil, fmt.Errorf("catalog: PlayMode row %d: %w", row.Id, err)
		}
		if row.Enabled {
			c.maxSize[key] = row.TeamSizeMax
			if len(row.AllowedTeamSizes) > 0 {
				allowed := make(map[uint32]bool, len(row.AllowedTeamSizes))
				for _, size := range row.AllowedTeamSizes {
					allowed[size] = true
				}
				c.allowedSizes[key] = allowed
			}
		}
	}
	zones, err := scope.NewDirectory(rows.ZoneGroups)
	if err != nil {
		return nil, err
	}
	c.zones = zones
	c.pools = buildPools(c.maxSize, c.allowedSizes)
	return c, nil
}

func (c *Catalog) validate(row PlayModeRow) error {
	dungeon, hasDungeon := c.dungeons[row.ConfigId]
	if row.ConfigId != 0 && !hasDungeon {
		return fmt.Errorf("template %d is not in the Dungeon table", row.ConfigId)
	}
	// 瑞兽迎春(boss_trial_kind=7)仅允许经 scene -> MatchInternal.StartActivityBattle 准入，禁止进普通 PlayMode 队列。
	if hasDungeon && dungeon.BossTrialKind == 7 {
		return fmt.Errorf("festival beast template %d must not join the regular PlayMode whitelist", row.ConfigId)
	}
	switch row.Mode {
	case matchpb.MatchMode_MATCH_MODE_PVE_SOLO, matchpb.MatchMode_MATCH_MODE_PVE_TEAM:
		if !hasDungeon || dungeon.MonsterCount == 0 {
			return errors.New("PVE entry must reference a Dungeon row with a monster group")
		}
		if row.Mode == matchpb.MatchMode_MATCH_MODE_PVE_SOLO {
			if row.TeamSizeMax != 1 {
				return errors.New("PVE_SOLO team_size_max must be 1")
			}
			if len(row.AllowedTeamSizes) > 0 {
				return errors.New("PVE_SOLO must not configure allowed_team_sizes")
			}
		}
		if row.Mode == matchpb.MatchMode_MATCH_MODE_PVE_TEAM && (row.TeamSizeMax == 0 || row.TeamSizeMax > min(dungeon.MaxTeamSize, config.TeamCapacity)) {
			return fmt.Errorf("PVE_TEAM team size limit %d must be in 1..min(Dungeon.max_team_size=%d, %d)", row.TeamSizeMax, dungeon.MaxTeamSize, config.TeamCapacity)
		}
	case matchpb.MatchMode_MATCH_MODE_PVP_TEAM:
		if row.TeamSizeMax == 0 || row.TeamSizeMax > config.TeamCapacity {
			return fmt.Errorf("PVP_TEAM per-side team size limit %d must be in 1..%d", row.TeamSizeMax, config.TeamCapacity)
		}
	case matchpb.MatchMode_MATCH_MODE_SKILL_CLONE:
		if !hasDungeon || dungeon.MonsterCount != 0 || dungeon.BossTrialKind < 15 || dungeon.BossTrialKind > 17 {
			return fmt.Errorf("SKILL_CLONE template %d must reference a monster-free skill clone Dungeon row (boss_trial_kind=15..17)", row.ConfigId)
		}
		if row.TeamSizeMax == 0 || row.TeamSizeMax > config.TeamCapacity {
			return fmt.Errorf("SKILL_CLONE per-side team size limit %d must be in 1..%d", row.TeamSizeMax, config.TeamCapacity)
		}
	case matchpb.MatchMode_MATCH_MODE_1V1, matchpb.MatchMode_MATCH_MODE_5V5, matchpb.MatchMode_MATCH_MODE_PVP_CHALLENGE, matchpb.MatchMode_MATCH_MODE_POLARITY_5V5, matchpb.MatchMode_MATCH_MODE_JIANGHU_DUEL:
		if row.TeamSizeMax != 0 {
			return errors.New("1V1 / 5V5 / PVP_CHALLENGE / POLARITY_5V5 / JIANGHU_DUEL team size is fixed by the mode, team_size_max must be 0")
		}
		if len(row.AllowedTeamSizes) > 0 {
			return errors.New("fixed-size modes must not configure allowed_team_sizes")
		}
	default:
		return fmt.Errorf("unsupported match mode %d", uint32(row.Mode))
	}
	if len(row.AllowedTeamSizes) > 0 {
		seenSizes := make(map[uint32]bool, len(row.AllowedTeamSizes))
		for _, size := range row.AllowedTeamSizes {
			if size == 0 || size > row.TeamSizeMax {
				return fmt.Errorf("allowed_team_sizes entry %d is outside 1..team_size_max(%d)", size, row.TeamSizeMax)
			}
			if seenSizes[size] {
				return fmt.Errorf("allowed_team_sizes contains duplicate team size %d", size)
			}
			seenSizes[size] = true
		}
	}
	return nil
}

// buildPools 枚举全部开放入口的匹配池，按 (模式, 模板, 人数) 排序，结果确定。
func buildPools(maxSize map[templateKey]uint32, allowedSizes map[templateKey]map[uint32]bool) []Pool {
	var pools []Pool
	for key, limit := range maxSize {
		switch key.mode {
		case matchpb.MatchMode_MATCH_MODE_PVE_SOLO:
			pools = append(pools, Pool{Mode: key.mode, ConfigId: key.configId, TeamSize: 1})
		case matchpb.MatchMode_MATCH_MODE_PVE_TEAM, matchpb.MatchMode_MATCH_MODE_PVP_TEAM, matchpb.MatchMode_MATCH_MODE_SKILL_CLONE:
			allowed := allowedSizes[key]
			for size := uint32(1); size <= limit; size++ {
				if len(allowed) > 0 && !allowed[size] {
					continue
				}
				pools = append(pools, Pool{Mode: key.mode, ConfigId: key.configId, TeamSize: size})
			}
		case matchpb.MatchMode_MATCH_MODE_1V1:
			pools = append(pools, Pool{Mode: key.mode, ConfigId: key.configId, TeamSize: 2})
		case matchpb.MatchMode_MATCH_MODE_5V5, matchpb.MatchMode_MATCH_MODE_POLARITY_5V5:
			pools = append(pools, Pool{Mode: key.mode, ConfigId: key.configId, TeamSize: uint32(config.TeamCapacity * 2)})
		}
		// 切磋点名成局，不排队，没有池。
	}
	sort.Slice(pools, func(i, j int) bool {
		a, b := pools[i], pools[j]
		if a.Mode != b.Mode {
			return a.Mode < b.Mode
		}
		if a.ConfigId != b.ConfigId {
			return a.ConfigId < b.ConfigId
		}
		return a.TeamSize < b.TeamSize
	})
	return pools
}

// Open 报告 (模式, 模板) 是否是开放的入口。nil 目录（单测）视为全部开放。
func (c *Catalog) Open(mode matchpb.MatchMode, configId uint32) bool {
	if c == nil {
		return true
	}
	_, ok := c.maxSize[templateKey{mode: mode, configId: configId}]
	return ok
}

// MaxTeamSize 返回入口的人数上限：PVE_SOLO 为 1，PVE_TEAM 为同场人数上限，PVP_TEAM 为每侧人数上限，
// 1V1 / 5V5 / 切磋 / 物法易势为 0（人数由模式决定）。未开放或 nil 目录返回 0。
func (c *Catalog) MaxTeamSize(mode matchpb.MatchMode, configId uint32) uint32 {
	if c == nil {
		return 0
	}
	return c.maxSize[templateKey{mode: mode, configId: configId}]
}

// AllowedTeamSize 报告 (模式, 模板) 是否开放指定的 teamSize 人数档。
// 未配白名单时退回 1..team_size_max 全开；配置了白名单时只允许列明的档位（如冷启动期仅开放 1V1 与 3V3）。
// nil 目录（单测）视为放行。
func (c *Catalog) AllowedTeamSize(mode matchpb.MatchMode, configId, teamSize uint32) bool {
	if c == nil {
		return true
	}
	key := templateKey{mode: mode, configId: configId}
	limit, ok := c.maxSize[key]
	if !ok || teamSize == 0 || teamSize > limit {
		return false
	}
	if allowed := c.allowedSizes[key]; len(allowed) > 0 {
		return allowed[teamSize]
	}
	return true
}

// AllowedTeamSizes 返回 (模式, 模板) 当前全部开放的每侧/同场人数档（升序）。
// 配置了 allowed_team_sizes 白名单时仅返回白名单，未配置时返回 1..team_size_max。
func (c *Catalog) AllowedTeamSizes(mode matchpb.MatchMode, configId uint32) []uint32 {
	if c == nil {
		return nil
	}
	key := templateKey{mode: mode, configId: configId}
	limit, ok := c.maxSize[key]
	if !ok || limit == 0 {
		return nil
	}
	allowed := c.allowedSizes[key]
	out := make([]uint32, 0, limit)
	for size := uint32(1); size <= limit; size++ {
		if len(allowed) > 0 && !allowed[size] {
			continue
		}
		out = append(out, size)
	}
	return out
}

// TrialVowMaskAll 是五行试炼志 V3 全部四项自选誓约合法位掩码（bit0 禁控 / bit1 单宝 / bit2 无宠 / bit3 紧缩回合）。
const TrialVowMaskAll uint32 = 0x0F

// ValidTrialVowMask 报告试炼誓约掩码是否只包含合法的 0..3 位。
func ValidTrialVowMask(mask uint32) bool {
	return (mask &^ TrialVowMaskAll) == 0
}

// MaxTrialRestraintTier 是「束修破境」三档压面板上限（0=常规100%，1=85%，2=70%，3=55%）。
const MaxTrialRestraintTier uint32 = 3

// ValidTrialRestraintTier 报告束修破境档位是否在 0..3 合法范围内。
func ValidTrialRestraintTier(tier uint32) bool {
	return tier <= MaxTrialRestraintTier
}

// RequiredWildSceneId 若该副本为卷四三境明雷首领（boss_trial_kind 12..14 且 scene_id > 1），返回必须身处的野外场景表 ID，否则返回 0。
func (c *Catalog) RequiredWildSceneId(configId uint32) uint32 {
	if c == nil {
		return 0
	}
	d, ok := c.dungeons[configId]
	if !ok || d.BossTrialKind < 12 || d.BossTrialKind > 14 || d.SceneId <= 1 {
		return 0
	}
	return d.SceneId
}

// IsPermanentBossTrialKind 报告 boss_trial_kind 是否属于支持试炼誓约的常驻首领试炼（卷一/卷二/卷四）。
func IsPermanentBossTrialKind(bossTrialKind uint32) bool {
	return (bossTrialKind >= 1 && bossTrialKind <= 4) ||
		bossTrialKind == 8 ||
		(bossTrialKind >= 12 && bossTrialKind <= 14)
}

// BossTrialKind 返回 Dungeon 表中该模板的 boss_trial_kind（0=常规，1..4/8=卷一二首领试炼，5=护卫救援，6=物法易势，7=瑞兽迎春，12..14=卷四三境明雷）。
func (c *Catalog) BossTrialKind(configId uint32) uint32 {
	if c == nil {
		return 0
	}
	return c.dungeons[configId].BossTrialKind
}

// SupportsTrialVows 报告该模板是否支持挂载试炼誓约（仅常驻卷一/卷二/卷四首领试炼）。
func (c *Catalog) SupportsTrialVows(configId uint32) bool {
	if c == nil {
		return false
	}
	d, ok := c.dungeons[configId]
	if !ok || !IsPermanentBossTrialKind(d.BossTrialKind) {
		return false
	}
	ctx := c.trialContexts[configId]
	return ctx != nil && ctx.GetJournalEntryId() != 0 && ctx.GetSeasonId() == 0
}

// Pools 返回全部开放入口的匹配池（只读，调用方不得修改）。
func (c *Catalog) Pools() []Pool {
	if c == nil {
		return nil
	}
	return c.pools
}

// ZoneNode 返回 home zone 在范围树上的位置；nil 目录下所有 zone 都未分大区。
// 调用方传解析合服之后的最终区（票上存的是原始区）。
func (c *Catalog) ZoneNode(zone uint32) scope.Node {
	if c == nil {
		return scope.Node{Zone: zone}
	}
	return c.zones.NodeOf(zone)
}

// BattleSeconds 返回模板的战斗时长：Dungeon.time_limit，未填或模板不在表里取 DefaultBattleSeconds，
// 不超过 MaxBattleSeconds。成局期限 = 提交时刻 + 备战预算 + 本值。
func (c *Catalog) BattleSeconds(configId uint32) uint32 {
	if c == nil {
		return DefaultBattleSeconds
	}
	dungeon, ok := c.dungeons[configId]
	if !ok || dungeon.TimeLimitSeconds == 0 {
		return DefaultBattleSeconds
	}
	return min(dungeon.TimeLimitSeconds, MaxBattleSeconds)
}

// SkillCloneRuleForDungeon 返回模板对应的技能克隆规则枚举（15→1镜像百法，16→2暗弈共池，17→3万法归一，其余→0）。
func (c *Catalog) SkillCloneRuleForDungeon(configId uint32) battlepb.SkillCloneRuleKind {
	switch c.BossTrialKind(configId) {
	case 15:
		return battlepb.SkillCloneRuleKind_SKILL_CLONE_GLOBAL_SET
	case 16:
		return battlepb.SkillCloneRuleKind_SKILL_CLONE_TEAM_SPLIT
	case 17:
		return battlepb.SkillCloneRuleKind_SKILL_CLONE_SINGLE_SKILL
	default:
		return battlepb.SkillCloneRuleKind_SKILL_CLONE_NONE
	}
}

// RoundLimit 返回引擎给这个模板定的回合上限，与引擎同一换算（见 EngineRoundDurationMs）。回合打满时引擎判
// 进攻方（0 队）负，计分局把它改判平局（logic.ratedScoreA）。
// 它和 BattleSeconds 是两个量：BattleSeconds 是 match 给的整场期限（缺省 DefaultBattleSeconds、截断到 MaxBattleSeconds），
// 期限打满由 battle 直接判平；回合上限只看表里的 time_limit，不截断、缺省 300 回合。
// nil 目录（单测）与不在表里的模板（含切磋的模板 0）取引擎缺省。
func (c *Catalog) RoundLimit(configId uint32) uint32 {
	if c == nil {
		return EngineDefaultRoundLimit
	}
	dungeon, ok := c.dungeons[configId]
	if !ok {
		return EngineDefaultRoundLimit
	}
	if dungeon.RoundLimit > 0 {
		return dungeon.RoundLimit
	}
	if dungeon.TimeLimitSeconds == 0 {
		return EngineDefaultRoundLimit
	}
	// time_limit ≥ 1 秒时向上取整至少是 1 回合，引擎里的 max(1, …) 在这里自然成立。
	return uint32((uint64(dungeon.TimeLimitSeconds)*1000 + EngineRoundDurationMs - 1) / EngineRoundDurationMs)
}

type trialVariantKey struct {
	seasonId   uint32
	sourceKind uint32
	difficulty uint32
	variantKey string
}

// bossTrialVariant 将 Dungeon.boss_trial_kind 映射到 TrialJournalEntry.(source_kind, variant_key)。
func bossTrialVariant(bossTrialKind uint32) (uint32, string, bool) {
	switch bossTrialKind {
	case 1:
		return 1, "rejuvenation", true
	case 2:
		return 1, "bulwark", true
	case 3:
		return 1, "barrier", true
	case 4:
		return 1, "venom", true
	case 5:
		return 2, "rescue", true
	case 6:
		return 3, "polarity_5v5", true
	case 8:
		return 1, "dual_guard", true
	case 12:
		return 1, "wild_wind", true
	case 13:
		return 1, "wild_bell", true
	case 14:
		return 1, "wild_tide", true
	default:
		return 0, "", false
	}
}

func buildTrialContexts(
	dungeons map[uint32]DungeonRow,
	entries []TrialJournalEntryRow,
) (map[uint32]*battlepb.TrialBattleContext, map[uint32]map[uint32]*battlepb.TrialBattleContext, map[uint32]*battlepb.TrialBattleContext, error) {
	byVariant := make(map[trialVariantKey]TrialJournalEntryRow, len(entries))
	seasons := make(map[uint32]bool)
	for _, entry := range entries {
		if !entry.Enabled {
			continue
		}
		if entry.Id == 0 || entry.RuleVersion == 0 {
			return nil, nil, nil, fmt.Errorf("catalog: TrialJournalEntry row id=%d is missing a valid id or rule_version", entry.Id)
		}
		key := trialVariantKey{
			seasonId:   entry.SeasonId,
			sourceKind: entry.SourceKind,
			difficulty: entry.Difficulty,
			variantKey: entry.VariantKey,
		}
		if prev, dup := byVariant[key]; dup {
			return nil, nil, nil, fmt.Errorf("catalog: TrialJournalEntry rows %d and %d have a duplicate (season_id=%d, source_kind=%d, difficulty=%d, variant_key=%q)",
				prev.Id, entry.Id, entry.SeasonId, entry.SourceKind, entry.Difficulty, entry.VariantKey)
		}
		byVariant[key] = entry
		if entry.SeasonId != 0 {
			seasons[entry.SeasonId] = true
		}
	}
	permanent := make(map[uint32]*battlepb.TrialBattleContext)
	seasonal := make(map[uint32]map[uint32]*battlepb.TrialBattleContext)
	for _, d := range dungeons {
		sourceKind, variantKey, ok := bossTrialVariant(d.BossTrialKind)
		if !ok {
			continue
		}
		if entry, matched := byVariant[trialVariantKey{seasonId: 0, sourceKind: sourceKind, difficulty: d.Difficulty, variantKey: variantKey}]; matched {
			permanent[d.Id] = &battlepb.TrialBattleContext{
				JournalEntryId:      entry.Id,
				TrialRuleVersion:    entry.RuleVersion,
				SeasonId:            0,
				GuardMonsterTableId: d.GuardMonsterId,
			}
			continue
		}
		for sid := range seasons {
			entry, matched := byVariant[trialVariantKey{seasonId: sid, sourceKind: sourceKind, difficulty: d.Difficulty, variantKey: variantKey}]
			if !matched {
				continue
			}
			byDungeon := seasonal[sid]
			if byDungeon == nil {
				byDungeon = make(map[uint32]*battlepb.TrialBattleContext)
				seasonal[sid] = byDungeon
			}
			byDungeon[d.Id] = &battlepb.TrialBattleContext{
				JournalEntryId:      entry.Id,
				TrialRuleVersion:    entry.RuleVersion,
				SeasonId:            sid,
				GuardMonsterTableId: d.GuardMonsterId,
			}
		}
	}
	rankedBySeason := make(map[uint32]*battlepb.TrialBattleContext)
	for sid := range seasons {
		if entry, ok := byVariant[trialVariantKey{seasonId: sid, sourceKind: 4, difficulty: 0, variantKey: "ranked_pvp"}]; ok {
			rankedBySeason[sid] = &battlepb.TrialBattleContext{
				JournalEntryId:   entry.Id,
				TrialRuleVersion: entry.RuleVersion,
				SeasonId:         sid,
			}
		}
	}
	return permanent, seasonal, rankedBySeason, nil
}

const (
	seasonMinCycleDurationDays = 7
	seasonMaxCycleDurationDays = 180
	seasonMsPerDay             = uint64(24 * 3600 * 1000)
)

// resolveActiveSeason 与 C++ seasonrules::ResolveActiveSeason 同口径：固定单季窗与无限自动循环池双模式确定性解析。
func resolveActiveSeason(rules []SeasonRuleRow, nowMs uint64) (seasonId uint32, seasonTerm uint32, cycleMode bool) {
	if len(rules) == 0 {
		return 0, 0, false
	}
	anyCycle := false
	for _, r := range rules {
		if r.Id == 0 || (r.EndsAtMs != 0 && r.EndsAtMs <= r.StartsAtMs) {
			return 0, 0, false
		}
		if r.CycleDurationDays != 0 {
			if r.CycleDurationDays < seasonMinCycleDurationDays || r.CycleDurationDays > seasonMaxCycleDurationDays {
				return 0, 0, false
			}
			anyCycle = true
		}
	}
	if !anyCycle {
		for i := range rules {
			if !rules[i].Enabled {
				continue
			}
			for j := i + 1; j < len(rules); j++ {
				if !rules[j].Enabled {
					continue
				}
				aBeforeB := rules[i].EndsAtMs != 0 && rules[i].EndsAtMs <= rules[j].StartsAtMs
				bBeforeA := rules[j].EndsAtMs != 0 && rules[j].EndsAtMs <= rules[i].StartsAtMs
				if !aBeforeB && !bBeforeA {
					return 0, 0, false
				}
			}
		}
		for _, r := range rules {
			if !r.Enabled || nowMs < r.StartsAtMs || (r.EndsAtMs != 0 && nowMs >= r.EndsAtMs) {
				continue
			}
			return r.Id, 1, false
		}
		return 0, 0, false
	}
	var pool []SeasonRuleRow
	var sharedDuration uint32
	for _, r := range rules {
		if r.CycleOrder == 0 {
			if r.Enabled || r.CycleDurationDays != 0 {
				return 0, 0, true
			}
			continue
		}
		if !r.Enabled || r.CycleDurationDays < seasonMinCycleDurationDays || r.CycleDurationDays > seasonMaxCycleDurationDays {
			return 0, 0, true
		}
		if sharedDuration == 0 {
			sharedDuration = r.CycleDurationDays
		} else if sharedDuration != r.CycleDurationDays {
			return 0, 0, true
		}
		pool = append(pool, r)
	}
	if len(pool) == 0 {
		return 0, 0, true
	}
	sort.Slice(pool, func(i, j int) bool { return pool[i].CycleOrder < pool[j].CycleOrder })
	for i, r := range pool {
		if r.CycleOrder != uint32(i+1) {
			return 0, 0, true
		}
	}
	anchorMs := pool[0].StartsAtMs
	if anchorMs == 0 || nowMs < anchorMs {
		return 0, 0, true
	}
	periodMs := uint64(sharedDuration) * seasonMsPerDay
	elapsed := (nowMs - anchorMs) / periodMs
	active := pool[elapsed%uint64(len(pool))]
	return active.Id, uint32(elapsed + 1), true
}

// ActiveSeasonIdAt 返回指定时刻的活跃主题赛季 ID（与 C++ PlayerSeasonSystem::ActiveSeasonId 同口径）。
func (c *Catalog) ActiveSeasonIdAt(nowMs uint64) uint32 {
	if c == nil {
		return 0
	}
	sid, _, _ := resolveActiveSeason(c.seasonRules, nowMs)
	return sid
}

// TrialContextFor 返回本局应冻结进 CreateBattleRequest.trial_context 的试炼志上下文。
// 覆盖：卷一/卷二/卷四永久首领试炼与卷三当季护卫救援（PVE_SOLO/PVE_TEAM）、卷三当季物法易势（POLARITY_5V5）与卷三当季人宠会武（PVP_TEAM）。
// 帮会活动战、切磋与未配试炼志格子的普通副本一律返回 nil。
func (c *Catalog) TrialContextFor(
	mode matchpb.MatchMode,
	configId uint32,
	activityContext *battlepb.BattleActivityContext,
	rankedCtx *battlepb.RankedMatchContext,
) *battlepb.TrialBattleContext {
	return c.TrialContextForAt(mode, configId, activityContext, rankedCtx, uint64(time.Now().UnixMilli()))
}

// TrialContextForAt 按指定 UTC 毫秒时刻解析试炼志上下文（便于跨季与无限循环确定性单测）。
func (c *Catalog) TrialContextForAt(
	mode matchpb.MatchMode,
	configId uint32,
	activityContext *battlepb.BattleActivityContext,
	rankedCtx *battlepb.RankedMatchContext,
	nowMs uint64,
) *battlepb.TrialBattleContext {
	if c == nil || activityContext != nil {
		return nil
	}
	switch mode {
	case matchpb.MatchMode_MATCH_MODE_PVE_SOLO, matchpb.MatchMode_MATCH_MODE_PVE_TEAM, matchpb.MatchMode_MATCH_MODE_POLARITY_5V5:
		// 仅排斥带正式排位赛季的上下文；免费预设娱乐场（SeasonId==0, UseFreePreset==true）须保留卷三当季护卫救援/物法易势试炼志上下文。
		if rankedCtx != nil && rankedCtx.GetSeasonId() != 0 {
			return nil
		}
		if ctx, ok := c.trialContexts[configId]; ok && ctx != nil {
			return proto.Clone(ctx).(*battlepb.TrialBattleContext)
		}
		var targetSeason uint32
		if len(c.seasonRules) > 0 {
			targetSeason, _, _ = resolveActiveSeason(c.seasonRules, nowMs)
		} else if len(c.seasonalTrialContexts) == 1 {
			for sid := range c.seasonalTrialContexts {
				targetSeason = sid
			}
		}
		if targetSeason == 0 {
			return nil
		}
		if byDungeon := c.seasonalTrialContexts[targetSeason]; byDungeon != nil {
			if ctx, ok := byDungeon[configId]; ok && ctx != nil {
				return proto.Clone(ctx).(*battlepb.TrialBattleContext)
			}
		}
		return nil
	case matchpb.MatchMode_MATCH_MODE_PVP_TEAM:
		if len(c.seasonRules) > 0 {
			sid, term, cycleMode := resolveActiveSeason(c.seasonRules, nowMs)
			if sid == 0 {
				return nil
			}
			if rankedCtx != nil && rankedCtx.GetSeasonId() != 0 {
				if !cycleMode && rankedCtx.GetSeasonId() != sid {
					return nil
				}
				if cycleMode && rankedCtx.GetSeasonId() != sid && rankedCtx.GetSeasonId() != term {
					return nil
				}
			}
			if ctx := c.rankedTrialBySeason[sid]; ctx != nil {
				return proto.Clone(ctx).(*battlepb.TrialBattleContext)
			}
			return nil
		}
		if rankedCtx != nil && rankedCtx.GetSeasonId() != 0 {
			if ctx := c.rankedTrialBySeason[rankedCtx.GetSeasonId()]; ctx != nil {
				return proto.Clone(ctx).(*battlepb.TrialBattleContext)
			}
			return nil
		}
		if len(c.rankedTrialBySeason) == 1 {
			for _, ctx := range c.rankedTrialBySeason {
				if ctx != nil {
					return proto.Clone(ctx).(*battlepb.TrialBattleContext)
				}
			}
		}
		return nil
	default:
		return nil
	}
}
