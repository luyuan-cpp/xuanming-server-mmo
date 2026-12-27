
package com.game.table;

import java.util.List;

/**
 * Auto-generated per-column component records for UtilityExpandRuleTable.
 * DO NOT EDIT — regenerate from Excel via Data Table Exporter.
 */
public final class UtilityExpandRuleTableComp {

    private UtilityExpandRuleTableComp() {}

    // ============================================================
    // Scalar columns → value records
    // Repeated columns → list records
    // ============================================================


    public record Id(int value) {
        public static Id from(UtilityExpandRuleTable row) {
            return new Id(row.getId());
        }
    }

    public record Warehouse_expand_slots(int value) {
        public static Warehouse_expand_slots from(UtilityExpandRuleTable row) {
            return new Warehouse_expand_slots(row.getWarehouseExpandSlots());
        }
    }

    public record Warehouse_expand_price_diamond(long value) {
        public static Warehouse_expand_price_diamond from(UtilityExpandRuleTable row) {
            return new Warehouse_expand_price_diamond(row.getWarehouseExpandPriceDiamond());
        }
    }

    public record Pet_squad_slot_price_diamond(long value) {
        public static Pet_squad_slot_price_diamond from(UtilityExpandRuleTable row) {
            return new Pet_squad_slot_price_diamond(row.getPetSquadSlotPriceDiamond());
        }
    }

    public record Saved_build_expand_price_diamond(long value) {
        public static Saved_build_expand_price_diamond from(UtilityExpandRuleTable row) {
            return new Saved_build_expand_price_diamond(row.getSavedBuildExpandPriceDiamond());
        }
    }

    public record Loadout_slot_price_diamond(long value) {
        public static Loadout_slot_price_diamond from(UtilityExpandRuleTable row) {
            return new Loadout_slot_price_diamond(row.getLoadoutSlotPriceDiamond());
        }
    }

}