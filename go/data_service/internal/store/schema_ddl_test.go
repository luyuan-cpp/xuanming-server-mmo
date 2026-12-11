package store

import (
	"strings"
	"testing"

	"github.com/luyuancpp/proto2mysql"
)

// 直接用本服务的真实描述符生成 DDL,钉住主键和主键布局:主键一律聚簇(docs/design/horizontal-scale-logical-db.md §8.6),
// 建表语句里不许再出现非聚簇那一套 TiDB 选项。聚簇属性建表后改不了,有人把选项加回 proto 时这里先红。
// bootstrapTables 里的表(player_name 与路由表)走手写 DDL,proto2mysql 生成的建表语句
// 对它们不作数;这里只验证它们能通过迁移前的表名守卫。
//
// 豁免判据必须用同包的 isBootstrapTable,不能写死成某一张表的名字:
// 后者在 player_name 进 TableMessages 的那一刻就把本测试打成 Fatal(primaryKeys 里查不到),
// 而真正该被这条断言拦住的是"新增**自动迁移**表忘了补主键与 TiDB 契约"。
// 表名清单只有 schema.go 一处答案,测试跟着它走,以后再加 bootstrap 表不用回来改这里。
func TestGlobalTableDDLContract(t *testing.T) {
	primaryKeys := map[string]string{
		"transaction_log":    "tx_id",
		"player_snapshot":    "id",
		"rollback_audit_log": "id",
		"gm_recall_batch":    "request_id",
		"gm_recall_op":       "op_id",
		"gm_recall_seq":      "player_id`,`stream",
		"gm_recall_source":   "tx_id",
	}
	for _, table := range TableMessages() {
		name, ok := proto2mysql.TableNameFromDescriptor(table.ProtoReflect().Descriptor())
		if !ok || name == "" {
			t.Fatalf("全局表 %s 缺少明确表名", table.ProtoReflect().Descriptor().FullName())
		}
		t.Run(name, func(t *testing.T) {
			model := proto2mysql.NewDB()
			model.RegisterTable(table)
			if err := assertTableNameLocked(model, table); err != nil {
				t.Fatal(err)
			}
			if isBootstrapTable(name) {
				return
			}
			key, ok := primaryKeys[name]
			if !ok {
				t.Fatalf("新增自动迁移表 %q 必须在 primaryKeys 里登记主键", name)
			}
			ddl := model.GetCreateTableSQL(table)
			if want := "PRIMARY KEY (`" + key + "`)"; !strings.Contains(ddl, want) {
				t.Errorf("建表语句丢失 %q:\n%s", want, ddl)
			}
			for _, banned := range []string{"NONCLUSTERED", "SHARD_ROW_ID_BITS", "PRE_SPLIT_REGIONS"} {
				if strings.Contains(ddl, banned) {
					t.Errorf("建表语句不许带 %q(主键一律聚簇):\n%s", banned, ddl)
				}
			}
		})
	}
}
