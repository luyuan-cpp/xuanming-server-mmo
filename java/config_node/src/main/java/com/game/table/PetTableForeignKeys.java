package com.game.table;

import java.util.ArrayList;
import java.util.List;

/**
 * Foreign key helpers for PetTable.
 * DO NOT EDIT -- regenerate from Excel via Data Table Exporter.
 */
public final class PetTableForeignKeys {
    private PetTableForeignKeys() {}

    /** Resolve Pet.auto_plan_id -> AttributeAutoPlan row. */
    public static AttributeAutoPlanTable getAutoPlanIdRow(PetTable row) {
        return AttributeAutoPlanTableManager.getInstance().findById(row.getAutoPlanId());
    }

    /** Resolve Pet.auto_plan_id -> AttributeAutoPlan row (by Pet id). */
    public static AttributeAutoPlanTable getAutoPlanIdRow(int tableId) {
        PetTable row = PetTableManager.getInstance().findById(tableId);
        if (row == null) { return null; }
        return getAutoPlanIdRow(row);
    }

    // ---- Reverse FK (HasMany): find source rows by FK column value ----

    /** Reverse FK: find all Pet rows whose auto_plan_id == key. */
    public static List<PetTable> findRowsByAutoPlanId(int key) {
        return PetTableManager.getInstance().getByAutoPlanId(key);
    }

}
