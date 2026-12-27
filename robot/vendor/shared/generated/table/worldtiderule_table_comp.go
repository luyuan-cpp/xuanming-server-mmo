package table

import (
	pb "shared/generated/pb/table"
)

// ============================================================
// Per-column component structs for WorldTideRuleTable
// ============================================================
// Scalar columns → value components
// Repeated columns → slice components
// ============================================================

type WorldTideRuleIdComp struct {
	Value uint32
}

type WorldTideRuleInterval_secondsComp struct {
	Value uint32
}

type WorldTideRuleDuration_secondsComp struct {
	Value uint32
}

type WorldTideRuleScene_idsComp struct {
	Values []uint32
}

// ============================================================
// Factory helpers — build component from a proto row
// ============================================================

func MakeWorldTideRuleIdComp(row *pb.WorldTideRuleTable) WorldTideRuleIdComp {
	return WorldTideRuleIdComp{Value: row.Id}
}

func MakeWorldTideRuleInterval_secondsComp(row *pb.WorldTideRuleTable) WorldTideRuleInterval_secondsComp {
	return WorldTideRuleInterval_secondsComp{Value: row.IntervalSeconds}
}

func MakeWorldTideRuleDuration_secondsComp(row *pb.WorldTideRuleTable) WorldTideRuleDuration_secondsComp {
	return WorldTideRuleDuration_secondsComp{Value: row.DurationSeconds}
}

func MakeWorldTideRuleScene_idsComp(row *pb.WorldTideRuleTable) WorldTideRuleScene_idsComp {
	return WorldTideRuleScene_idsComp{Values: row.SceneIds}
}
