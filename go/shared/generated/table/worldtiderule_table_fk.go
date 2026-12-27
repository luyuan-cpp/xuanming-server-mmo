package table

import (
	pb "shared/generated/pb/table"
)

// ---------------------------------------------------------------------------
// Foreign key helpers for WorldTideRuleTable
// ---------------------------------------------------------------------------

// GetWorldTideRuleSceneIdsRows resolves WorldTideRule.scene_ids[] -> BaseScene rows.
func GetWorldTideRuleSceneIdsRows(row *pb.WorldTideRuleTable) []*pb.BaseSceneTable {
	var result []*pb.BaseSceneTable
	for _, id := range row.SceneIds {
		if r, ok := BaseSceneTableManagerInstance.FindById(id); ok {
			result = append(result, r)
		}
	}
	return result
}

// GetWorldTideRuleSceneIdsRowsById resolves WorldTideRule.scene_ids[] -> BaseScene rows (by WorldTideRule id).
func GetWorldTideRuleSceneIdsRowsById(tableId uint32) []*pb.BaseSceneTable {
	row, ok := WorldTideRuleTableManagerInstance.FindById(tableId)
	if !ok {
		return nil
	}
	return GetWorldTideRuleSceneIdsRows(row)
}

// ---------------------------------------------------------------------------
// Reverse FK (HasMany): find source rows by FK column value
// ---------------------------------------------------------------------------
