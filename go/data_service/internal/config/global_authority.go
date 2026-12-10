package config

import (
	"fmt"
	"sort"
	"strings"

	"shared/authoritysql"
	"shared/dirshard"
	"shared/placement"
)

const RoleProofDatabaseAllowlistEnv = "DB_ALLOWED_DATABASES"
const MaxRoleProofStorageIDs = 1024

// ResolveGlobalAuthority固定服务启动合同；迁移/route_tool保留自己的显式工具入口。
// 只读取库名白名单，不接凭据。storage_id仅从正规外部库名反解，不从请求、Regions或本实例Zone补齐。
func (c Config) ResolveGlobalAuthority(getenv func(string) string) (Config, error) {
	if _, err := authoritysql.ParseBackend(c.SnapshotMySQL.Backend); err != nil {
		return c, fmt.Errorf("SnapshotMySQL.Backend: %w", err)
	}
	c.RouteStore = c.RouteStore.Normalize()
	if !c.Store.Required || !c.AccountDirectory.RoleTradeSQLProof.Enabled {
		return c, fmt.Errorf("Store.Required and RoleTradeSQLProof.Enabled must both be true")
	}
	if err := c.RouteStore.Validate(); err != nil {
		return c, err
	}
	if err := dirshard.Validate(c.Directory.Shards()); err != nil {
		return c, fmt.Errorf("Directory.LogicalShards: %w", err)
	}
	proof := c.AccountDirectory.RoleTradeSQLProof
	envName := proof.AllowedDatabasesEnv
	if envName == "" {
		envName = RoleProofDatabaseAllowlistEnv
	}
	for n, ch := range envName {
		if !(ch >= 'A' && ch <= 'Z' || ch == '_' || n > 0 && ch >= '0' && ch <= '9') {
			return c, fmt.Errorf("RoleTradeSQLProof.AllowedDatabasesEnv is not a valid environment variable name")
		}
	}
	ids := append([]uint32(nil), proof.AllowedStorageIDs...)
	if value := getenv(envName); value != "" {
		fromEnv, err := StorageIDsFromDatabases(value)
		if err != nil {
			return c, err
		}
		if len(ids) > 0 {
			original, err := checkedStorageIDs(ids)
			if err != nil || len(original) != len(fromEnv) {
				return c, fmt.Errorf("RoleTradeSQLProof.AllowedStorageIDs does not match the player database allowlist")
			}
			for n := range original {
				if original[n] != fromEnv[n] {
					return c, fmt.Errorf("RoleTradeSQLProof.AllowedStorageIDs does not match the player database allowlist")
				}
			}
		}
		ids = fromEnv
	}
	ids, err := checkedStorageIDs(ids)
	if err != nil {
		return c, err
	}
	c.AccountDirectory.RoleTradeSQLProof.AllowedStorageIDs = ids
	c.AccountDirectory.RoleTradeSQLProof.AllowedDatabasesEnv = envName
	return c, nil
}

// WriterSchemas 是本进程要写的全部逻辑库:目录各片、流水库、配置的存档库。闸门跟着库走,每个库一份写资格。
// 写者启动目录按这份清单注册,多一份少一份都拒绝启动。
func (c Config) WriterSchemas() ([]string, error) {
	k := c.Directory.Shards()
	if err := dirshard.Validate(k); err != nil {
		return nil, fmt.Errorf("Directory.LogicalShards: %w", err)
	}
	schemas := dirshard.DirectoryDBNames(c.SnapshotMySQL.DBName, k)
	schemas = append(schemas, dirshard.LedgerDBName(c.SnapshotMySQL.DBName))
	for _, id := range c.AccountDirectory.RoleTradeSQLProof.AllowedStorageIDs {
		schema, ok := placement.StoreDBName(id)
		if !ok {
			return nil, fmt.Errorf("role SQL proof storage_id is invalid: %d", id)
		}
		schemas = append(schemas, schema)
	}
	return schemas, nil
}

func StorageIDsFromDatabases(value string) ([]uint32, error) {
	parts := strings.Split(value, ",")
	if len(parts) == 0 || len(parts) > MaxRoleProofStorageIDs {
		return nil, fmt.Errorf("the player database allowlist must name 1..1024 canonical player store databases")
	}
	ids := make([]uint32, 0, len(parts))
	for _, part := range parts {
		name := strings.TrimSpace(part)
		id, ok := placement.StorageIDFromDBName(name)
		canonical, valid := placement.StoreDBName(id)
		if !ok || !valid || canonical != name {
			return nil, fmt.Errorf("the player database allowlist contains a non-canonical player store database name")
		}
		ids = append(ids, id)
	}
	return checkedStorageIDs(ids)
}

func checkedStorageIDs(ids []uint32) ([]uint32, error) {
	if len(ids) < 1 || len(ids) > MaxRoleProofStorageIDs {
		return nil, fmt.Errorf("the role SQL proof needs 1..1024 storage_ids of configured player databases")
	}
	out := append([]uint32(nil), ids...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	for n, id := range out {
		if _, ok := placement.StoreDBName(id); !ok || n > 0 && out[n-1] == id {
			return nil, fmt.Errorf("role SQL proof storage_id is invalid or duplicated")
		}
	}
	return out, nil
}
