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

// guildemblemSnapshot holds all parsed data and indices.
// Load() builds a new snapshot and swaps it in, replacing the old one.
type guildemblemSnapshot struct {
	data   []*pb.GuildEmblemTable
	kvData map[uint32]*pb.GuildEmblemTable
}

type GuildEmblemTableManager struct {
	// snap 指向不可变快照:Load 先整批建好新 snapshot,再原子换指针;读侧无锁 Load()。
	//
	// 热更契约:返回出去的 *pb 行属于**当时**那个快照。Go 有 GC,存着不会崩,
	// 但会永远拿到热更前的旧值。调用方**只存 id**,用的时候现查。
	// 不能退回裸字段 —— 热更的本质就是「服务跑着的时候再 Load 一次」,那一刻裸赋值与
	// 并发读就是数据竞争(go test -race 会报)。
	// 访问方法一律**在开头取一次**本地快照再用:同一次调用里多次 Load 可能拿到不同快照,
	// 表缩小时 data[rand.IntN(len(data))] 会越界。
	snap atomic.Pointer[guildemblemSnapshot]
}

var GuildEmblemTableManagerInstance = NewGuildEmblemTableManager()

func NewGuildEmblemTableManager() *GuildEmblemTableManager {
	m := &GuildEmblemTableManager{}
	m.snap.Store(&guildemblemSnapshot{
		kvData: make(map[uint32]*pb.GuildEmblemTable),
	})
	return m
}

func (m *GuildEmblemTableManager) Load(configDir string, useBinary bool) error {
	snap, err := m.loadSnapshot(configDir, useBinary)
	if err != nil {
		return err
	}
	m.snap.Store(snap)
	return nil
}

func (m *GuildEmblemTableManager) swapSnapshot(snap *guildemblemSnapshot) {
	if snap != nil {
		m.snap.Store(snap)
	}
}

func (m *GuildEmblemTableManager) loadSnapshot(configDir string, useBinary bool) (*guildemblemSnapshot, error) {
	var container pb.GuildEmblemTableData

	if useBinary {
		path := filepath.Join(configDir, "guildemblem.pb")
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("failed to read file: %w", err)
		}
		if err := proto.Unmarshal(raw, &container); err != nil {
			return nil, fmt.Errorf("failed to parse binary: %w", err)
		}
	} else {
		path := filepath.Join(configDir, "guildemblem.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("failed to read file: %w", err)
		}
		if err := protojson.Unmarshal(raw, &container); err != nil {
			return nil, fmt.Errorf("failed to parse json: %w", err)
		}
	}

	snap := &guildemblemSnapshot{
		kvData: make(map[uint32]*pb.GuildEmblemTable, len(container.Data)),
	}

	for _, row := range container.Data {
		snap.kvData[row.Id] = row
	}

	snap.data = container.Data
	return snap, nil
}

func (m *GuildEmblemTableManager) FindAll() []*pb.GuildEmblemTable {
	snap := m.snap.Load()
	return snap.data
}

func (m *GuildEmblemTableManager) FindById(id uint32) (*pb.GuildEmblemTable, bool) {
	snap := m.snap.Load()
	row, ok := snap.kvData[id]
	return row, ok
}

// ---- Exists ----

func (m *GuildEmblemTableManager) Exists(id uint32) bool {
	snap := m.snap.Load()
	_, ok := snap.kvData[id]
	return ok
}

// ---- Count ----

func (m *GuildEmblemTableManager) Count() int {
	snap := m.snap.Load()
	return len(snap.data)
}

// ---- FindByIds (IN) ----

func (m *GuildEmblemTableManager) FindByIds(ids []uint32) []*pb.GuildEmblemTable {
	snap := m.snap.Load()
	result := make([]*pb.GuildEmblemTable, 0, len(ids))
	for _, id := range ids {
		if row, ok := snap.kvData[id]; ok {
			result = append(result, row)
		}
	}
	return result
}

// ---- RandOne ----

func (m *GuildEmblemTableManager) RandOne() (*pb.GuildEmblemTable, bool) {
	snap := m.snap.Load()
	if len(snap.data) == 0 {
		return nil, false
	}
	return snap.data[rand.IntN(len(snap.data))], true
}

// ---- Where / First ----

func (m *GuildEmblemTableManager) Where(pred func(*pb.GuildEmblemTable) bool) []*pb.GuildEmblemTable {
	snap := m.snap.Load()
	var result []*pb.GuildEmblemTable
	for _, row := range snap.data {
		if pred(row) {
			result = append(result, row)
		}
	}
	return result
}

func (m *GuildEmblemTableManager) First(pred func(*pb.GuildEmblemTable) bool) (*pb.GuildEmblemTable, bool) {
	snap := m.snap.Load()
	for _, row := range snap.data {
		if pred(row) {
			return row, true
		}
	}
	return nil, false
}

// ---- Composite Key ----
