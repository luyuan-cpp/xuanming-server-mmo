package table

import (
	pb "shared/generated/pb/table"
)

// ============================================================
// Per-column component structs for UtilityExpandRuleTable
// ============================================================
// Scalar columns → value components
// Repeated columns → slice components
// ============================================================

type UtilityExpandRuleIdComp struct {
	Value uint32
}

type UtilityExpandRuleWarehouse_expand_slotsComp struct {
	Value uint32
}

type UtilityExpandRuleWarehouse_expand_price_diamondComp struct {
	Value uint64
}

type UtilityExpandRulePet_squad_slot_price_diamondComp struct {
	Value uint64
}

type UtilityExpandRuleSaved_build_expand_price_diamondComp struct {
	Value uint64
}

type UtilityExpandRuleLoadout_slot_price_diamondComp struct {
	Value uint64
}

// ============================================================
// Factory helpers — build component from a proto row
// ============================================================

func MakeUtilityExpandRuleIdComp(row *pb.UtilityExpandRuleTable) UtilityExpandRuleIdComp {
	return UtilityExpandRuleIdComp{Value: row.Id}
}

func MakeUtilityExpandRuleWarehouse_expand_slotsComp(row *pb.UtilityExpandRuleTable) UtilityExpandRuleWarehouse_expand_slotsComp {
	return UtilityExpandRuleWarehouse_expand_slotsComp{Value: row.WarehouseExpandSlots}
}

func MakeUtilityExpandRuleWarehouse_expand_price_diamondComp(row *pb.UtilityExpandRuleTable) UtilityExpandRuleWarehouse_expand_price_diamondComp {
	return UtilityExpandRuleWarehouse_expand_price_diamondComp{Value: row.WarehouseExpandPriceDiamond}
}

func MakeUtilityExpandRulePet_squad_slot_price_diamondComp(row *pb.UtilityExpandRuleTable) UtilityExpandRulePet_squad_slot_price_diamondComp {
	return UtilityExpandRulePet_squad_slot_price_diamondComp{Value: row.PetSquadSlotPriceDiamond}
}

func MakeUtilityExpandRuleSaved_build_expand_price_diamondComp(row *pb.UtilityExpandRuleTable) UtilityExpandRuleSaved_build_expand_price_diamondComp {
	return UtilityExpandRuleSaved_build_expand_price_diamondComp{Value: row.SavedBuildExpandPriceDiamond}
}

func MakeUtilityExpandRuleLoadout_slot_price_diamondComp(row *pb.UtilityExpandRuleTable) UtilityExpandRuleLoadout_slot_price_diamondComp {
	return UtilityExpandRuleLoadout_slot_price_diamondComp{Value: row.LoadoutSlotPriceDiamond}
}
