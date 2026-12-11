package authoritysql

import (
	"strings"
	"testing"
)

// 「非聚簇主键 + 单独一块 SHARD_ROW_ID_BITS=4」的建表写法:收件箱审计表 2026-12-11 以前就是这样建的
// (proto2mysql v0.2.0 的 tidbTableOptionsSQL 在 PreSplit 为 0 时生成单独的 Shard 块)。
// 本仓的表改成聚簇主键之后,已经没有哪张表发这种写法(docs/design/horizontal-scale-logical-db.md §8.6);
// 白名单里这一项留给以后主键单调的表用,这里继续钉住迁移账号只认审过的那几种写法。
// 只保留权限包络相关的最小 DDL 表达,不连接数据库,也不依赖哪张真表的描述符。
func currentInboxAuditShardDDL(t *testing.T) string {
	t.Helper()
	return "CREATE TABLE IF NOT EXISTS `player_inbox_audit` (`shard` INT UNSIGNED NOT NULL, PRIMARY KEY (`shard`) /*T![clustered_index] NONCLUSTERED */) ENGINE=InnoDB /*T! SHARD_ROW_ID_BITS=4 */"
}

func TestSchemaPermissionAcceptsExistingInboxAuditShardBits4(t *testing.T) {
	if err := validatePermissionStatement(currentInboxAuditShardDDL(t), permissionSchema); err != nil {
		t.Fatalf("现有audit单Shard4迁移表达被Schema能力拒绝: %v", err)
	}
}

func TestInboxAuditShardDDLDoesNotBroadenNonSchemaPermissions(t *testing.T) {
	query := currentInboxAuditShardDDL(t)
	for _, tc := range []struct {
		name string
		kind permissionKind
	}{
		{"reader", permissionReader},
		{"writer", permissionWriter},
		{"operator", permissionOperator},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if validatePermissionStatement(query, tc.kind) == nil {
				t.Fatal("非Schema能力越界接受audit迁移DDL")
			}
		})
	}
}

func TestSchemaAuditShardAnnotationRejectsUnreviewedExecutableComments(t *testing.T) {
	query := currentInboxAuditShardDDL(t)
	for _, tc := range []struct {
		name, annotation string
	}{
		{"非4零值", "/*T! SHARD_ROW_ID_BITS=0 */"},
		{"非4正值", "/*T! SHARD_ROW_ID_BITS=5 */"},
		{"单独预切", "/*T! PRE_SPLIT_REGIONS=4 */"},
		{"未审预切组合", "/*T! SHARD_ROW_ID_BITS=4 PRE_SPLIT_REGIONS=5 */"},
		{"未知选项", "/*T! UNKNOWN_OPTION=4 */"},
		{"追加未知选项", "/*T! SHARD_ROW_ID_BITS=4 UNKNOWN_OPTION=1 */"},
		{"任意TiDB执行内容", "/*T! ; DROP TABLE other_table */"},
		{"MySQL执行注释", "/*!80000 SET autocommit=0 */"},
		{"MariaDB执行注释", "/*M! SHARD_ROW_ID_BITS=4 */"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := strings.Replace(query, "/*T! SHARD_ROW_ID_BITS=4 */", tc.annotation, 1)
			if validatePermissionStatement(candidate, permissionSchema) == nil {
				t.Fatal("Schema能力接受了未审定的可执行注释")
			}
		})
	}
}
