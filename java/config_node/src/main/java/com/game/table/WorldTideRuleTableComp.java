
package com.game.table;

import java.util.List;

/**
 * Auto-generated per-column component records for WorldTideRuleTable.
 * DO NOT EDIT — regenerate from Excel via Data Table Exporter.
 */
public final class WorldTideRuleTableComp {

    private WorldTideRuleTableComp() {}

    // ============================================================
    // Scalar columns → value records
    // Repeated columns → list records
    // ============================================================


    public record Id(int value) {
        public static Id from(WorldTideRuleTable row) {
            return new Id(row.getId());
        }
    }

    public record Interval_seconds(int value) {
        public static Interval_seconds from(WorldTideRuleTable row) {
            return new Interval_seconds(row.getIntervalSeconds());
        }
    }

    public record Duration_seconds(int value) {
        public static Duration_seconds from(WorldTideRuleTable row) {
            return new Duration_seconds(row.getDurationSeconds());
        }
    }

    public record Scene_ids(List<Integer> values) {
        public static Scene_ids from(WorldTideRuleTable row) {
            return new Scene_ids(row.getSceneIdsList());
        }
    }

}