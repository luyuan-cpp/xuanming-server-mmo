
package com.game.table;

import java.util.List;

/**
 * Auto-generated per-column component records for GuildEmblemTable.
 * DO NOT EDIT — regenerate from Excel via Data Table Exporter.
 */
public final class GuildEmblemTableComp {

    private GuildEmblemTableComp() {}

    // ============================================================
    // Scalar columns → value records
    // Repeated columns → list records
    // ============================================================


    public record Id(int value) {
        public static Id from(GuildEmblemTable row) {
            return new Id(row.getId());
        }
    }

    public record Price_diamond(long value) {
        public static Price_diamond from(GuildEmblemTable row) {
            return new Price_diamond(row.getPriceDiamond());
        }
    }

}