
package table

import (
    "fmt"
    "math/rand/v2"
    "os"
    "path/filepath"
    "sync/atomic"

    "google.golang.org/protobuf/encoding/protojson"
    "google.golang.org/protobuf/proto"
    pb "shared/generated/pb/table"
)



// equipenhanceSnapshot holds all parsed data and indices.
// Load() builds a new snapshot and swaps it in, replacing the old one.
type equipenhanceSnapshot struct {
    data   []*pb.EquipEnhanceTable
    kvData map[uint32]*pb.EquipEnhanceTable
    idxMaterialId map[uint32][]*pb.EquipEnhanceTable
    idxProfileId map[uint32][]*pb.EquipEnhanceTable
    idxExtraMaterialId map[uint32][]*pb.EquipEnhanceTable
}

type EquipEnhanceTableManager struct {
    // snap 指向不可变快照:Load 先整批建好新 snapshot,再原子换指针;读侧无锁 Load()。
    //
    // 热更契约:返回出去的 *pb 行属于**当时**那个快照。Go 有 GC,存着不会崩,
    // 但会永远拿到热更前的旧值。调用方**只存 id**,用的时候现查。
    // 不能退回裸字段 —— 热更的本质就是「服务跑着的时候再 Load 一次」,那一刻裸赋值与
    // 并发读就是数据竞争(go test -race 会报)。
    // 访问方法一律**在开头取一次**本地快照再用:同一次调用里多次 Load 可能拿到不同快照,
    // 表缩小时 data[rand.IntN(len(data))] 会越界。
    snap atomic.Pointer[equipenhanceSnapshot]
}

var EquipEnhanceTableManagerInstance = NewEquipEnhanceTableManager()

func NewEquipEnhanceTableManager() *EquipEnhanceTableManager {
    m := &EquipEnhanceTableManager{}
    m.snap.Store(&equipenhanceSnapshot{
        kvData: make(map[uint32]*pb.EquipEnhanceTable),
        idxMaterialId: make(map[uint32][]*pb.EquipEnhanceTable),
        idxProfileId: make(map[uint32][]*pb.EquipEnhanceTable),
        idxExtraMaterialId: make(map[uint32][]*pb.EquipEnhanceTable),
    })
    return m
}

func (m *EquipEnhanceTableManager) Load(configDir string, useBinary bool) error {
    snap, err := m.loadSnapshot(configDir, useBinary)
    if err != nil {
        return err
    }
    m.snap.Store(snap)
    return nil
}

func (m *EquipEnhanceTableManager) swapSnapshot(snap *equipenhanceSnapshot) {
    if snap != nil {
        m.snap.Store(snap)
    }
}

func (m *EquipEnhanceTableManager) loadSnapshot(configDir string, useBinary bool) (*equipenhanceSnapshot, error) {
    var container pb.EquipEnhanceTableData

    if useBinary {
        path := filepath.Join(configDir, "equipenhance.pb")
        raw, err := os.ReadFile(path)
        if err != nil {
            return nil, fmt.Errorf("failed to read file: %w", err)
        }
        if err := proto.Unmarshal(raw, &container); err != nil {
            return nil, fmt.Errorf("failed to parse binary: %w", err)
        }
    } else {
        path := filepath.Join(configDir, "equipenhance.json")
        raw, err := os.ReadFile(path)
        if err != nil {
            return nil, fmt.Errorf("failed to read file: %w", err)
        }
        if err := protojson.Unmarshal(raw, &container); err != nil {
            return nil, fmt.Errorf("failed to parse json: %w", err)
        }
    }

    snap := &equipenhanceSnapshot{
        kvData: make(map[uint32]*pb.EquipEnhanceTable, len(container.Data)),
        idxMaterialId: make(map[uint32][]*pb.EquipEnhanceTable),
        idxProfileId: make(map[uint32][]*pb.EquipEnhanceTable),
        idxExtraMaterialId: make(map[uint32][]*pb.EquipEnhanceTable),
    }

    for _, row := range container.Data {
        snap.kvData[row.Id] = row
        snap.idxMaterialId[row.MaterialId] = append(snap.idxMaterialId[row.MaterialId], row)
        snap.idxProfileId[row.ProfileId] = append(snap.idxProfileId[row.ProfileId], row)
        snap.idxExtraMaterialId[row.ExtraMaterialId] = append(snap.idxExtraMaterialId[row.ExtraMaterialId], row)
    }

    snap.data = container.Data
    return snap, nil
}

func (m *EquipEnhanceTableManager) FindAll() []*pb.EquipEnhanceTable {
    snap := m.snap.Load()
    return snap.data
}

func (m *EquipEnhanceTableManager) FindById(id uint32) (*pb.EquipEnhanceTable, bool) {
    snap := m.snap.Load()
    row, ok := snap.kvData[id]
    return row, ok
}


func (m *EquipEnhanceTableManager) GetByMaterialId(key uint32) []*pb.EquipEnhanceTable {
    snap := m.snap.Load()
    return snap.idxMaterialId[key]
}


func (m *EquipEnhanceTableManager) GetByProfileId(key uint32) []*pb.EquipEnhanceTable {
    snap := m.snap.Load()
    return snap.idxProfileId[key]
}


func (m *EquipEnhanceTableManager) GetByExtraMaterialId(key uint32) []*pb.EquipEnhanceTable {
    snap := m.snap.Load()
    return snap.idxExtraMaterialId[key]
}



// ---- Exists ----

func (m *EquipEnhanceTableManager) Exists(id uint32) bool {
    snap := m.snap.Load()
    _, ok := snap.kvData[id]
    return ok
}



// ---- Count ----

func (m *EquipEnhanceTableManager) Count() int {
    snap := m.snap.Load()
    return len(snap.data)
}


func (m *EquipEnhanceTableManager) CountByMaterialIdIndex(key uint32) int {
    snap := m.snap.Load()
    return len(snap.idxMaterialId[key])
}


func (m *EquipEnhanceTableManager) CountByProfileIdIndex(key uint32) int {
    snap := m.snap.Load()
    return len(snap.idxProfileId[key])
}


func (m *EquipEnhanceTableManager) CountByExtraMaterialIdIndex(key uint32) int {
    snap := m.snap.Load()
    return len(snap.idxExtraMaterialId[key])
}



// ---- FindByIds (IN) ----

func (m *EquipEnhanceTableManager) FindByIds(ids []uint32) []*pb.EquipEnhanceTable {
    snap := m.snap.Load()
    result := make([]*pb.EquipEnhanceTable, 0, len(ids))
    for _, id := range ids {
        if row, ok := snap.kvData[id]; ok {
            result = append(result, row)
        }
    }
    return result
}

// ---- RandOne ----

func (m *EquipEnhanceTableManager) RandOne() (*pb.EquipEnhanceTable, bool) {
    snap := m.snap.Load()
    if len(snap.data) == 0 {
        return nil, false
    }
    return snap.data[rand.IntN(len(snap.data))], true
}



// ---- Where / First ----

func (m *EquipEnhanceTableManager) Where(pred func(*pb.EquipEnhanceTable) bool) []*pb.EquipEnhanceTable {
    snap := m.snap.Load()
    var result []*pb.EquipEnhanceTable
    for _, row := range snap.data {
        if pred(row) {
            result = append(result, row)
        }
    }
    return result
}

func (m *EquipEnhanceTableManager) First(pred func(*pb.EquipEnhanceTable) bool) (*pb.EquipEnhanceTable, bool) {
    snap := m.snap.Load()
    for _, row := range snap.data {
        if pred(row) {
            return row, true
        }
    }
    return nil, false
}
// FK: material_id → Item.id

// FK: extra_material_id → Item.id


// ---- Composite Key ----

