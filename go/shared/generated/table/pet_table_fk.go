package table

import (
	pb "shared/generated/pb/table"
)

// ---------------------------------------------------------------------------
// Foreign key helpers for PetTable
// ---------------------------------------------------------------------------

// GetPetAutoPlanIdRow resolves Pet.auto_plan_id -> AttributeAutoPlan row.
func GetPetAutoPlanIdRow(row *pb.PetTable) (*pb.AttributeAutoPlanTable, bool) {
	return AttributeAutoPlanTableManagerInstance.FindById(row.AutoPlanId)
}

// GetPetAutoPlanIdRowById resolves Pet.auto_plan_id -> AttributeAutoPlan row (by Pet id).
func GetPetAutoPlanIdRowById(tableId uint32) (*pb.AttributeAutoPlanTable, bool) {
	row, ok := PetTableManagerInstance.FindById(tableId)
	if !ok {
		return nil, false
	}
	return GetPetAutoPlanIdRow(row)
}

// ---------------------------------------------------------------------------
// Reverse FK (HasMany): find source rows by FK column value
// ---------------------------------------------------------------------------

// FindPetRowsByAutoPlanId returns all Pet rows whose auto_plan_id == key.
func FindPetRowsByAutoPlanId(key uint32) []*pb.PetTable {
	return PetTableManagerInstance.GetByAutoPlanId(key)
}
