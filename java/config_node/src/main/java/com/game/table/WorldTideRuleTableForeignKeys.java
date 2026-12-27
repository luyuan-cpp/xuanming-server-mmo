package com.game.table;

import java.util.ArrayList;
import java.util.List;

/**
 * Foreign key helpers for WorldTideRuleTable.
 * DO NOT EDIT -- regenerate from Excel via Data Table Exporter.
 */
public final class WorldTideRuleTableForeignKeys {
    private WorldTideRuleTableForeignKeys() {}

    /** Resolve WorldTideRule.scene_ids[] -> BaseScene rows. */
    public static List<BaseSceneTable> getSceneIdsRows(WorldTideRuleTable row) {
        List<BaseSceneTable> result = new ArrayList<>();
        for (int id : row.getSceneIdsList()) {
            BaseSceneTable r = BaseSceneTableManager.getInstance().findById(id);
            if (r != null) { result.add(r); }
        }
        return result;
    }

    /** Resolve WorldTideRule.scene_ids[] -> BaseScene rows (by WorldTideRule id). */
    public static List<BaseSceneTable> getSceneIdsRows(int tableId) {
        WorldTideRuleTable row = WorldTideRuleTableManager.getInstance().findById(tableId);
        if (row == null) { return List.of(); }
        return getSceneIdsRows(row);
    }

    // ---- Reverse FK (HasMany): find source rows by FK column value ----

}
