package table

import (
	pb "shared/generated/pb/table"
)

// ============================================================
// Per-column component structs for GuildEmblemTable
// ============================================================
// Scalar columns → value components
// Repeated columns → slice components
// ============================================================

type GuildEmblemIdComp struct {
	Value uint32
}

type GuildEmblemPrice_diamondComp struct {
	Value uint64
}

// ============================================================
// Factory helpers — build component from a proto row
// ============================================================

func MakeGuildEmblemIdComp(row *pb.GuildEmblemTable) GuildEmblemIdComp {
	return GuildEmblemIdComp{Value: row.Id}
}

func MakeGuildEmblemPrice_diamondComp(row *pb.GuildEmblemTable) GuildEmblemPrice_diamondComp {
	return GuildEmblemPrice_diamondComp{Value: row.PriceDiamond}
}
