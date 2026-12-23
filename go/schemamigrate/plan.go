package schemamigrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/luyuancpp/proto2mysql"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// SchemaMigrationsTable 是版本台账表名,与 go/db 相同。
const SchemaMigrationsTable = "schema_migrations"

// sharedTables 是 shared 往每个逻辑库里建的表(本 module 不许 import shared,只能把表名抄在这里):
// 写者闸门表由 authoritysql.EnsureCatalogSchema 建,角色护栏副本由 rolefence.EnsureSchema 建。
// 它们不在服务的 proto 表清单里,不算多余表。
var sharedTables = map[string]bool{
	"route_meta":                     true,
	"writer_registry":                true,
	"writer_slot":                    true,
	"writer_lifecycle_receipt":       true,
	"sql_writer_drain_run":           true,
	"sql_writer_freeze_ticket":       true,
	"sql_writer_maintenance_receipt": true,
	"db_move_sentinel":               true, // 搬库的哨兵表,和闸门表一起建
	"role_fence":                     true, // rolefence.TableName
}

// BaselineVersion 是「按表清单建全套表」这条迁移的固定版本号,与 go/db 相同。
const BaselineVersion int64 = 1

// BaselineName 是基线迁移在台账里的名字,与 go/db 相同。
const BaselineName = "0001_baseline_from_proto"

// driftNamePrefix 是漂移迁移在台账里的名字前缀,与 go/db 相同。
const driftNamePrefix = "auto_proto_sync_"

// tableNameRe 限定表名字符集与长度(MySQL / TiDB 标识符上限 64)。
// 表名来自 proto 选项而非玩家输入,但 DDL 无法参数化,收紧字符集比事后转义更省心。
var tableNameRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)

// createTableNameRe 从 proto2mysql 生成的建表语句里解出表名,用于表名守卫。
var createTableNameRe = regexp.MustCompile("^CREATE TABLE IF NOT EXISTS `([^`]+)`")

// backtickNameRe 解出一行里所有反引号包裹的标识符。
var backtickNameRe = regexp.MustCompile("`([^`]+)`")

// migration 是一条可执行的迁移。
//
// Version = 0 表示「由 runner 在执行前分配下一个可用版本号」,用于按实际库结构算出来的
// 漂移迁移 —— 它的身份由 Checksum 决定,不由人工编号决定。
type migration struct {
	Version    int64
	Name       string
	Checksum   string
	Statements []string
}

// Empty 报告这条迁移是否无事可做。
func (m migration) Empty() bool { return len(m.Statements) == 0 }

// columnSpec 是 proto 声明出来的一列。definition 是 proto2mysql 生成的整段列定义
// (类型 + NOT NULL / DEFAULT + COMMENT 'pb:N'),ADD / MODIFY COLUMN 原样使用,
// 保证补出来的列与建表时建出来的列逐字相同(pb:N 注释是 proto2mysql 按字段号识别列的依据)。
type columnSpec struct {
	name       string
	definition string
}

// tableSpec 是一张表的全部期望结构,全部从 proto2mysql 生成的建表语句反解,不自己再实现类型映射
// —— 自己抄一份映射必然与库漂移,后果是永远报「类型不一致」的假阳性。
type tableSpec struct {
	message    protoreflect.FullName
	name       string
	createSQL  string
	columns    []columnSpec
	primaryKey []string
	indexes    []string // 普通索引名(proto2mysql 命名为 idx_<表名>_<序号>)
	uniqueKey  string   // 唯一键名(uk_<表名>);没有则为空。proto2mysql 一张表至多生成一条唯一键
	// uniqueKeyColumns 是唯一键的列:setHashPartitions 判「唯一键含不含分区列」、漂移检查比对库里的列都用它。
	uniqueKeyColumns []string
	// indexColumns 是每条普通索引的列,按声明顺序,键为索引名。索引名只是序号,漂移检查除了比名字还要比列
	// (FindingIndexColumnsMismatch)。
	indexColumns map[string][]string
	// nonclusteredPK 表示 proto 声明了 OptionTiDBNonclusteredPK。不声明就是聚簇(TiDB 的默认,本仓的表一律聚簇)。
	nonclusteredPK bool
	// partition 是 TiDB 上的哈希分区,由 setHashPartitions 填;零值表示不分区。
	partition HashPartition
}

// tidbNonclusteredAnnotation 是 proto2mysql 给非聚簇主键追加的 TiDB 注释。
const tidbNonclusteredAnnotation = "/*T![clustered_index] NONCLUSTERED */"

// primaryKeyLayout 是这张表在 TiDB 上应有的 information_schema.TABLES.TIDB_PK_TYPE。
func (t tableSpec) primaryKeyLayout() string {
	if t.nonclusteredPK {
		return "NONCLUSTERED"
	}
	return "CLUSTERED"
}

// notPartitioned 是没分区的表的 partitionLayout。
const notPartitioned = "not partitioned"

// partitionLayoutOf 把分区方式写成一串文字,声明的和库里读回的都用它,直接比较。
func partitionLayoutOf(method, expression string, count int) string {
	return fmt.Sprintf("partitioned by %s(%s) into %d", method, expression, count)
}

// partitionLayout 是这张表在 TiDB 上应有的分区方式。
func (t tableSpec) partitionLayout() string {
	if t.partition.Count == 0 {
		return notPartitioned
	}
	return partitionLayoutOf("HASH", t.partition.Column, t.partition.Count)
}

// schema 是 Options.Tables 校验通过后的表清单,顺序即建表顺序。
type schema struct {
	tables []tableSpec
}

// buildSchema 校验表清单并从 proto 推导每张表的期望结构。纯内存,不碰库。
//
// 这里的失败都是代码 / proto 写错(ExitCode=1),不是需人工处理的库状态:
// 空清单、nil 元素、缺 OptionTableName、表名非法或重复、字段类型没有列映射、
// 缺主键或主键不是整数 / 枚举列(D-14 第 2 条)。
func buildSchema(messages []proto.Message) (*schema, error) {
	if len(messages) == 0 {
		return nil, errors.New("schemamigrate: Options.Tables is required and must not be empty")
	}
	sch := &schema{tables: make([]tableSpec, 0, len(messages))}
	owners := make(map[string]protoreflect.FullName, len(messages))
	for i, msg := range messages {
		if msg == nil {
			return nil, fmt.Errorf("schemamigrate: Options.Tables[%d] is nil", i)
		}
		spec, err := buildTable(msg)
		if err != nil {
			return nil, err
		}
		if prev, dup := owners[spec.name]; dup {
			return nil, fmt.Errorf("schemamigrate: duplicate table name %q: %s and %s declare the same OptionTableName", spec.name, prev, spec.message)
		}
		owners[spec.name] = spec.message
		sch.tables = append(sch.tables, spec)
	}
	return sch, nil
}

// buildTable 推导单张表的期望结构。
func buildTable(msg proto.Message) (tableSpec, error) {
	md := msg.ProtoReflect().Descriptor()
	spec := tableSpec{message: md.FullName()}

	// 表名守卫:proto2mysql 没读到 OptionTableName 时表名退化成 proto full name(带 package),
	// 迁移会静默建出一张新空表,存量数据对业务「消失」。所以必须显式声明。
	name, ok := proto2mysql.TableNameFromDescriptor(md)
	if !ok {
		return spec, fmt.Errorf("schemamigrate: table name guard: message %s does not declare OptionTableName; refusing to create a table named after the proto full name", md.FullName())
	}
	if !tableNameRe.MatchString(name) {
		return spec, fmt.Errorf("schemamigrate: message %s has invalid table name %q (only letters, digits and underscores, 1-64 characters)", md.FullName(), name)
	}
	if name == SchemaMigrationsTable {
		return spec, fmt.Errorf("schemamigrate: message %s uses table name %q, which is reserved for the migration ledger table", md.FullName(), name)
	}
	if err := checkFieldKinds(md, name); err != nil {
		return spec, err
	}

	// 表选项不合法(如主键引用不存在的字段)时 proto2mysql 不产出 DDL,Checked 版本带回原因。
	ddl, err := proto2mysql.GenerateCreateTableSQLChecked(msg)
	if err != nil {
		return spec, fmt.Errorf("schemamigrate: cannot map message %s to table %s: %w", md.FullName(), name, err)
	}
	ddl = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(ddl), ";"))
	m := createTableNameRe.FindStringSubmatch(ddl)
	if m == nil {
		return spec, fmt.Errorf("schemamigrate: table name guard: cannot parse the table name from the CREATE TABLE statement of message %s: %s", md.FullName(), collapse(ddl))
	}
	if m[1] != name {
		return spec, fmt.Errorf("schemamigrate: table name guard: message %s generated table name %q, which does not match OptionTableName %q", md.FullName(), m[1], name)
	}
	spec.name = name
	spec.createSQL = ddl

	lines := strings.Split(ddl, "\n")
	fields := md.Fields()
	for i := 0; i < fields.Len(); i++ {
		col := string(fields.Get(i).Name())
		def, ok := columnDefinition(lines, col)
		if !ok {
			// proto2mysql 输出格式变了而本包没跟上:宁可拒绝,也不带着「查不到列定义」去比对漂移。
			return spec, fmt.Errorf("schemamigrate: table %s: cannot parse the definition of column %s from the CREATE TABLE statement (proto2mysql output format does not match this package's parser): %s",
				name, col, collapse(ddl))
		}
		spec.columns = append(spec.columns, columnSpec{name: col, definition: def})
	}
	spec.primaryKey, spec.indexes, spec.indexColumns, spec.uniqueKey, spec.uniqueKeyColumns = parseKeys(lines)
	spec.nonclusteredPK = strings.Contains(ddl, tidbNonclusteredAnnotation)

	if len(spec.primaryKey) == 0 {
		return spec, fmt.Errorf("schemamigrate: table %s (message %s) does not declare OptionPrimaryKey; D-14 requires tables of new services to declare an integer primary key explicitly", name, md.FullName())
	}
	for _, col := range spec.primaryKey {
		fd := fields.ByName(protoreflect.Name(col))
		if fd == nil {
			return spec, fmt.Errorf("schemamigrate: table %s: primary key column %s is not a field of message %s", name, col, md.FullName())
		}
		if !isIntegerKeyField(fd) {
			return spec, fmt.Errorf("schemamigrate: table %s: primary key column %s has type %s; D-14 rule 2 only allows integer or enum columns as primary keys (no string / bytes primary keys)",
				name, col, fieldKindLabel(fd))
		}
	}
	return spec, nil
}

// setHashPartitions 把 Options.HashPartitions 并进建表语句。子句写成 TiDB 的可执行注释,MySQL 当普通注释跳过,
// 所以建表之前不用先认出是哪一种库。声明写错(表不在清单里、分区列不在主键里、唯一键不含分区列)在碰库之前就报。
//
// 主键和唯一键都得含分区列,是 TiDB 的硬约束:唯一性靠索引判,分区表的索引是每个分区各一棵(本地索引),
// 键里没有分区列的话,同一个键值可以落进两个分区而互不相见。全局索引能绕开,但聚簇主键不能是全局的,本仓也不用它。
// 2026-12-18 之前这里直接拒绝带唯一键的表,那是比 TiDB 更严的规矩,资产指令表(唯一键以 player_id 打头)因此分不了区。
func (s *schema) setHashPartitions(partitions map[string]HashPartition) error {
	applied := 0
	for i := range s.tables {
		t := &s.tables[i]
		p, ok := partitions[t.name]
		if !ok {
			continue
		}
		if p.Count < 2 || !slices.Contains(t.primaryKey, p.Column) {
			return fmt.Errorf("schemamigrate: table %s cannot be hash-partitioned by %q into %d: the column must be part of PRIMARY KEY (%s) and at least 2 partitions are required",
				t.name, p.Column, p.Count, strings.Join(t.primaryKey, ","))
		}
		if t.uniqueKey != "" && !slices.Contains(t.uniqueKeyColumns, p.Column) {
			return fmt.Errorf("schemamigrate: table %s cannot be hash-partitioned by %q: unique key %s (%s) does not contain the partitioning column, so it could not stay unique across partitions",
				t.name, p.Column, t.uniqueKey, strings.Join(t.uniqueKeyColumns, ","))
		}
		t.partition = p
		t.createSQL += fmt.Sprintf(" /*T! PARTITION BY HASH(%s) PARTITIONS %d */", quoteIdent(p.Column), p.Count)
		applied++
	}
	if applied != len(partitions) {
		return fmt.Errorf("schemamigrate: Options.HashPartitions has %d tables but only %d of them are in Options.Tables", len(partitions), applied)
	}
	return nil
}

// checkFieldKinds 拒绝没有 MySQL 列类型映射的字段(sint* / fixed* / sfixed*)。
//
// proto2mysql 的 GetCreateTableSQL 对这些类型静默回落成 TEXT,建表一路成功,第一次写入才失败,
// 那时列已经建出来了。v0.2.0 的 GenerateCreateTableSQLChecked 也会拒绝,这里先按同一张映射表拦一次,给出带字段名的报错。
func checkFieldKinds(md protoreflect.MessageDescriptor, table string) error {
	fields := md.Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if fd.IsList() || fd.IsMap() || fd.Kind() == protoreflect.MessageKind {
			continue // 这三类统一落 MEDIUMBLOB / DATETIME(6),不查映射表
		}
		if _, ok := proto2mysql.MySQLFieldTypes[fd.Kind()]; !ok {
			return fmt.Errorf("schemamigrate: table %s: field %s of type %s has no MySQL column type mapping; use int32 / int64 / uint32 / uint64 instead",
				table, fd.Name(), fd.Kind())
		}
	}
	return nil
}

// isIntegerKeyField 判断字段能否作主键列:单值的整数或枚举。
func isIntegerKeyField(fd protoreflect.FieldDescriptor) bool {
	if fd.IsList() || fd.IsMap() {
		return false
	}
	switch fd.Kind() {
	case protoreflect.Int32Kind, protoreflect.Int64Kind, protoreflect.Uint32Kind, protoreflect.Uint64Kind, protoreflect.EnumKind:
		return true
	default:
		return false
	}
}

func fieldKindLabel(fd protoreflect.FieldDescriptor) string {
	switch {
	case fd.IsMap():
		return "map"
	case fd.IsList():
		return "repeated " + fd.Kind().String()
	default:
		return fd.Kind().String()
	}
}

// columnDefinition 在建表语句里找 "  `列名` <定义>" 这一行,返回去掉尾逗号的定义。
func columnDefinition(lines []string, column string) (string, bool) {
	prefix := "  " + quoteIdent(column) + " "
	for _, line := range lines {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		def := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(line, prefix)), ","))
		if def == "" {
			return "", false
		}
		return def, true
	}
	return "", false
}

// parseKeys 从建表语句里解出主键列、普通索引名与各自的列、唯一键名与唯一键的列。
func parseKeys(lines []string) (primaryKey []string, indexes []string, indexColumns map[string][]string, uniqueKey string, uniqueKeyColumns []string) {
	indexColumns = map[string][]string{}
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "  PRIMARY KEY ("):
			// 形如 "  PRIMARY KEY (`a`,`b`) /*T![clustered_index] NONCLUSTERED */,":TiDB 注释里没有反引号。
			for _, m := range backtickNameRe.FindAllStringSubmatch(line, -1) {
				primaryKey = append(primaryKey, m[1])
			}
		case strings.HasPrefix(line, "  INDEX `"):
			// 形如 "  INDEX `idx_t_0` (`a`,`b`(191)),":第一个反引号名是索引名,其余是列。
			var name string
			for i, m := range backtickNameRe.FindAllStringSubmatch(line, -1) {
				if i == 0 {
					name = m[1]
					indexes = append(indexes, name)
					continue
				}
				indexColumns[name] = append(indexColumns[name], m[1])
			}
		case strings.HasPrefix(line, "  UNIQUE KEY `"):
			// 形如 "  UNIQUE KEY `uk_t` (`a`,`b`(191)),":第一个反引号名是键名,其余是列(前缀长度不带反引号)。
			for i, m := range backtickNameRe.FindAllStringSubmatch(line, -1) {
				if i == 0 {
					uniqueKey = m[1]
					continue
				}
				uniqueKeyColumns = append(uniqueKeyColumns, m[1])
			}
		}
	}
	return primaryKey, indexes, indexColumns, uniqueKey, uniqueKeyColumns
}

// baseline 生成 version=1 的建表基线:全部是 CREATE TABLE IF NOT EXISTS,对已存在的表是幂等的。
//
// checksum 只算表名集合(排序后):proto 加一个字段就会改变建表语句文本,如果 checksum 跟着变,
// 每次改 proto 都会被当成「基线变了」。列级变更与后加的表都走漂移迁移。
func (s *schema) baseline() migration {
	names := make([]string, 0, len(s.tables))
	statements := make([]string, 0, len(s.tables))
	for _, t := range s.tables {
		names = append(names, t.name)
		statements = append(statements, t.createSQL)
	}
	sort.Strings(names)
	return migration{
		Version:    BaselineVersion,
		Name:       BaselineName,
		Checksum:   checksum(names),
		Statements: statements,
	}
}

// driftOptions 控制漂移计算。
type driftOptions struct {
	// AllowModifyColumn 为 true 时把列类型漂移变成 MODIFY COLUMN;默认只进 Manual。
	AllowModifyColumn bool
	// CreateMissingTables 为 true 时对库里查不到的表生成 CREATE TABLE IF NOT EXISTS
	// (修「后加表建不出来」);基线尚未执行的 Plan 传 false,避免与基线语句重复。
	CreateMissingTables bool
}

// driftResult 是一次漂移计算的结果。
type driftResult struct {
	migration migration // Version 为 0,由 runner 分配
	findings  []Finding // 按 Message 排序;run 经 Report.add 按类别分进 Warnings / Manual
}

// record 记一项报告,文案按 format / args 拼成英文。
func (r *driftResult) record(f Finding, format string, args ...any) {
	f.Message = fmt.Sprintf(format, args...)
	r.findings = append(r.findings, f)
}

// recordIndexColumnsMismatch 在库里这条索引(或唯一键)的列与 proto 声明的不一样时记一项;列名不分大小写,次序要一致。
//
// 索引名只是序号(idx_<表名>_<序号>),唯一键名只跟表名走:proto 里把一条索引原位换掉,或者删掉排在前面的一条,
// 没重建的库里同名的那条还是旧的列。只比名字的话这种库照常通过检查,读它的语句却用不上索引,该删的索引也还留着
// (2026-12-21,好友申请表与交易合同表原位换索引时查出)。
func (r *driftResult) recordIndexColumnsMismatch(table, index string, liveColumns, declared []string) {
	if slices.EqualFunc(liveColumns, declared, strings.EqualFold) {
		return
	}
	r.record(Finding{Kind: FindingIndexColumnsMismatch, Table: table, Index: index},
		"index columns mismatch: table %s index %s is on (%s) in the database, proto declares (%s); "+
			"index names only carry a position, so editing the index list leaves the old index in place under the same name; "+
			"drop and recreate the index, or the table",
		table, index, strings.Join(liveColumns, ","), strings.Join(declared, ","))
}

// drift 比对真实库结构与 proto 期望,产出可执行语句与报告项。
//
// 可执行语句只有两类:缺表 → CREATE TABLE IF NOT EXISTS;缺列 → ADD COLUMN(授权后外加 MODIFY COLUMN)。
// 它们都不会丢数据,且在新服务的小表上代价可控。其余差异一律只报告,每项带结构化类别(FindingKind),
// 进哪一边由类别决定(FindingKind.needsManual):
//   - Manual(阻断启动,ExitCode=4):列类型漂移、缺主键、主键列不符、缺唯一键、TiDB 上主键的聚簇属性或哈希分区不符。
//     缺唯一键会让 INSERT IGNORE / ON DUPLICATE KEY 的幂等语义失效,补唯一键前要先去重,只能人工做。
//   - Warnings(不阻断):多余列、多余表、缺普通索引。多余列 / 多余表是回滚到旧版本二进制时的正常
//     形态(新版本加的列 / 表旧版本不认识),把它们当阻断项会让回滚后的副本起不来;缺普通索引只影响性能。
func (s *schema) drift(live liveSchema, o driftOptions) driftResult {
	var res driftResult
	var creates, alters []string
	declared := make(map[string]struct{}, len(s.tables))

	for _, t := range s.tables {
		declared[t.name] = struct{}{}
		lt, ok := live[t.name]
		if !ok {
			if o.CreateMissingTables {
				creates = append(creates, t.createSQL)
			}
			continue
		}

		known := make(map[string]struct{}, len(t.columns))
		for _, col := range t.columns {
			known[col.name] = struct{}{}
			current, exists := lt.columns[col.name]
			switch {
			case !exists:
				alters = append(alters, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", quoteIdent(t.name), quoteIdent(col.name), col.definition))
			case typesCompatible(current, col.definition):
			case o.AllowModifyColumn:
				alters = append(alters, fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s %s", quoteIdent(t.name), quoteIdent(col.name), col.definition))
			default:
				res.record(Finding{Kind: FindingColumnTypeDrift, Table: t.name, Column: col.name},
					"column type drift (not modified automatically): %s.%s is %q, proto expects %q; "+
						"rerun with AllowModifyColumn=true after assessing the impact, or ALTER it manually",
					t.name, col.name, current, col.definition)
			}
		}
		for _, name := range lt.columnOrder {
			if _, ok := known[name]; !ok {
				res.record(Finding{Kind: FindingExtraColumn, Table: t.name, Column: name},
					"extra column (never dropped): %s.%s is not declared in proto", t.name, name)
			}
		}

		switch {
		case len(lt.primaryKey) == 0:
			res.record(Finding{Kind: FindingMissingPrimaryKey, Table: t.name},
				"missing primary key: table %s should have PRIMARY KEY (%s) per proto but has none; "+
					"primary-key deduplication no longer holds, add it manually (deduplicate rows first if any are duplicated)",
				t.name, strings.Join(t.primaryKey, ","))
		case !slices.Equal(lt.primaryKey, t.primaryKey):
			res.record(Finding{Kind: FindingPrimaryKeyMismatch, Table: t.name},
				"primary key mismatch: table %s has PRIMARY KEY (%s), proto expects (%s); review manually",
				t.name, strings.Join(lt.primaryKey, ","), strings.Join(t.primaryKey, ","))
		}
		// TiDB 上主键是聚簇还是非聚簇,建表后改不了(docs/design/horizontal-scale-logical-db.md §8.6)。
		// 对不上说明这张表是按旧布局建的,或者不是经本仓的迁移建的(建表连接在会话上钉了 tidb_enable_clustered_index=ON):只能重建表。
		if want := t.primaryKeyLayout(); len(lt.primaryKey) > 0 && lt.primaryKeyLayout != "" && !strings.EqualFold(lt.primaryKeyLayout, want) {
			res.record(Finding{Kind: FindingPrimaryKeyLayoutMismatch, Table: t.name},
				"primary key layout mismatch: table %s is %s on TiDB, proto declares %s; "+
					"TiDB cannot convert a primary key between clustered and non-clustered in place, drop and recreate the table",
				t.name, lt.primaryKeyLayout, want)
		}
		// 分区也是建表时定下的:CREATE TABLE IF NOT EXISTS 不会给已有的表补分区。
		if want := t.partitionLayout(); lt.partitionLayout != "" && lt.partitionLayout != want {
			res.record(Finding{Kind: FindingPartitionLayoutMismatch, Table: t.name},
				"partition layout mismatch: table %s is %s on TiDB, this service expects it to be %s; "+
					"partitioning is fixed when the table is created and changing it copies every row, drop and recreate the table",
				t.name, lt.partitionLayout, want)
		}
		for _, idx := range t.indexes {
			liveColumns, ok := lt.indexes[idx]
			if !ok {
				res.record(Finding{Kind: FindingMissingIndex, Table: t.name, Index: idx},
					"missing index (not created automatically): table %s lacks index %s declared in proto", t.name, idx)
				continue
			}
			res.recordIndexColumnsMismatch(t.name, idx, liveColumns, t.indexColumns[idx])
		}
		if t.uniqueKey != "" {
			liveColumns, ok := lt.indexes[t.uniqueKey]
			if !ok {
				res.record(Finding{Kind: FindingMissingUniqueKey, Table: t.name, Index: t.uniqueKey},
					"missing unique key: table %s lacks unique key %s declared in proto; "+
						"deduplication no longer holds, create it manually (deduplicate rows first if any are duplicated)",
					t.name, t.uniqueKey)
			} else {
				res.recordIndexColumnsMismatch(t.name, t.uniqueKey, liveColumns, t.uniqueKeyColumns)
			}
		}
	}

	for _, name := range live.tableNames() {
		if name == SchemaMigrationsTable || sharedTables[name] {
			continue
		}
		if _, ok := declared[name]; !ok {
			res.record(Finding{Kind: FindingExtraTable, Table: name},
				"extra table (never dropped): %s is not in the table list", name)
		}
	}
	// 按文案排序:Warnings / Manual 各自有序;文案以类别开头,同类项排在一起。
	slices.SortFunc(res.findings, func(a, b Finding) int { return strings.Compare(a.Message, b.Message) })

	// 执行顺序:先建缺的表,再改已有的表;两类互不依赖(不建外键)。身份按排序后的集合算,与顺序无关。
	statements := append(creates, alters...)
	if len(statements) > 0 {
		sorted := slices.Clone(statements)
		sort.Strings(sorted)
		sum := checksum(sorted)
		res.migration = migration{
			Name:       driftNamePrefix + sum[:12],
			Checksum:   sum,
			Statements: statements,
		}
	}
	return res
}

// liveTable 是库里一张表的真实结构。
type liveTable struct {
	columns     map[string]string // 列名 → COLUMN_TYPE(含长度与 unsigned)
	columnOrder []string          // 按 ORDINAL_POSITION
	primaryKey  []string          // 按 SEQ_IN_INDEX
	// indexes 是索引名(含 PRIMARY 与唯一键)→ 列,按 SEQ_IN_INDEX;函数索引的那一列没有列名,记成空串。
	indexes map[string][]string
	// primaryKeyLayout 是 TiDB 的 TIDB_PK_TYPE(CLUSTERED / NONCLUSTERED)。MySQL 没有这个概念,留空,漂移检查不比。
	primaryKeyLayout string
	// partitionLayout 是 TiDB 上的分区方式(notPartitioned 或 partitionLayoutOf 的结果)。MySQL 上不分区,留空,漂移检查不比。
	partitionLayout string
}

// liveSchema 是目标库的真实结构,键为表名。
type liveSchema map[string]*liveTable

// addColumn 记录一列;表第一次出现时建出条目。
func (l liveSchema) addColumn(table, column, columnType string) {
	t, ok := l[table]
	if !ok {
		t = &liveTable{columns: map[string]string{}, indexes: map[string][]string{}}
		l[table] = t
	}
	if _, dup := t.columns[column]; !dup {
		t.columnOrder = append(t.columnOrder, column)
	}
	t.columns[column] = columnType
}

// addIndexColumn 记录一条索引里的一列。只认已经在 COLUMNS 里出现过的表。
func (l liveSchema) addIndexColumn(table, index, column string) {
	t, ok := l[table]
	if !ok {
		return
	}
	t.indexes[index] = append(t.indexes[index], column)
	if index == "PRIMARY" && column != "" {
		t.primaryKey = append(t.primaryKey, column)
	}
}

// tableNames 返回排好序的表名。
func (l liveSchema) tableNames() []string {
	names := make([]string, 0, len(l))
	for name := range l {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// queryer 是 *sql.DB / *sql.Conn 的查询子集。
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// loadLiveSchema 读出目标库全部表的列、主键与索引。
func loadLiveSchema(ctx context.Context, q queryer, database string) (liveSchema, error) {
	live := liveSchema{}

	rows, err := q.QueryContext(ctx,
		"SELECT TABLE_NAME, COLUMN_NAME, COLUMN_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME, ORDINAL_POSITION",
		database)
	if err != nil {
		return nil, fmt.Errorf("schemamigrate: query information_schema.COLUMNS of database %q: %w", database, err)
	}
	for rows.Next() {
		var table, column, columnType string
		if err := rows.Scan(&table, &column, &columnType); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("schemamigrate: scan information_schema.COLUMNS row of database %q: %w", database, err)
		}
		live.addColumn(table, column, columnType)
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("schemamigrate: iterate information_schema.COLUMNS of database %q: %w", database, err)
	}

	rows, err = q.QueryContext(ctx,
		"SELECT TABLE_NAME, INDEX_NAME, COLUMN_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME, INDEX_NAME, SEQ_IN_INDEX",
		database)
	if err != nil {
		return nil, fmt.Errorf("schemamigrate: query information_schema.STATISTICS of database %q: %w", database, err)
	}
	for rows.Next() {
		var table, index string
		var column sql.NullString // MySQL 8 的函数索引没有列名
		if err := rows.Scan(&table, &index, &column); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("schemamigrate: scan information_schema.STATISTICS row of database %q: %w", database, err)
		}
		live.addIndexColumn(table, index, column.String)
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("schemamigrate: iterate information_schema.STATISTICS of database %q: %w", database, err)
	}
	// 主键的聚簇属性和分区只有 TiDB 上才核:MySQL 没有 TIDB_PK_TYPE 这一列,分区子句对它也只是注释。
	tidb, err := serverIsTiDB(ctx, q, database)
	if err != nil || !tidb {
		return live, err
	}
	if err := loadPrimaryKeyLayouts(ctx, q, database, live); err != nil {
		return nil, err
	}
	if err := loadPartitionLayouts(ctx, q, database, live); err != nil {
		return nil, err
	}
	return live, nil
}

// serverIsTiDB 按版本串判断这条连接是不是 TiDB。
func serverIsTiDB(ctx context.Context, q queryer, database string) (bool, error) {
	rows, err := q.QueryContext(ctx, "SELECT VERSION()")
	if err != nil {
		return false, fmt.Errorf("schemamigrate: query the server version of database %q: %w", database, err)
	}
	var version string
	for rows.Next() {
		if err := rows.Scan(&version); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("schemamigrate: scan the server version of database %q: %w", database, err)
		}
	}
	if err := closeRows(rows); err != nil {
		return false, fmt.Errorf("schemamigrate: read the server version of database %q: %w", database, err)
	}
	return strings.Contains(version, "TiDB"), nil
}

// loadPrimaryKeyLayouts 读出 TiDB 上每张表的主键是聚簇还是非聚簇,记进 live。
func loadPrimaryKeyLayouts(ctx context.Context, q queryer, database string, live liveSchema) error {
	rows, err := q.QueryContext(ctx, "SELECT TABLE_NAME, TIDB_PK_TYPE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?", database)
	if err != nil {
		return fmt.Errorf("schemamigrate: query information_schema.TABLES.TIDB_PK_TYPE of database %q: %w", database, err)
	}
	for rows.Next() {
		var table string
		var layout sql.NullString
		if err := rows.Scan(&table, &layout); err != nil {
			_ = rows.Close()
			return fmt.Errorf("schemamigrate: scan information_schema.TABLES.TIDB_PK_TYPE row of database %q: %w", database, err)
		}
		if t, ok := live[table]; ok {
			t.primaryKeyLayout = layout.String
		}
	}
	if err := closeRows(rows); err != nil {
		return fmt.Errorf("schemamigrate: iterate information_schema.TABLES.TIDB_PK_TYPE of database %q: %w", database, err)
	}
	return nil
}

// loadPartitionLayouts 读出 TiDB 上每张表的分区方式,记进 live。没分区的表在 PARTITIONS 里也有一行,方法是 NULL;表达式带反引号。
func loadPartitionLayouts(ctx context.Context, q queryer, database string, live liveSchema) error {
	for _, t := range live {
		t.partitionLayout = notPartitioned
	}
	rows, err := q.QueryContext(ctx,
		"SELECT TABLE_NAME, PARTITION_METHOD, PARTITION_EXPRESSION, COUNT(*) FROM information_schema.PARTITIONS WHERE TABLE_SCHEMA = ? GROUP BY TABLE_NAME, PARTITION_METHOD, PARTITION_EXPRESSION",
		database)
	if err != nil {
		return fmt.Errorf("schemamigrate: query information_schema.PARTITIONS of database %q: %w", database, err)
	}
	for rows.Next() {
		var table string
		var method, expression sql.NullString
		var count int
		if err := rows.Scan(&table, &method, &expression, &count); err != nil {
			_ = rows.Close()
			return fmt.Errorf("schemamigrate: scan information_schema.PARTITIONS row of database %q: %w", database, err)
		}
		if t, ok := live[table]; ok && method.String != "" {
			t.partitionLayout = partitionLayoutOf(strings.ToUpper(method.String), strings.ReplaceAll(expression.String, "`", ""), count)
		}
	}
	if err := closeRows(rows); err != nil {
		return fmt.Errorf("schemamigrate: iterate information_schema.PARTITIONS of database %q: %w", database, err)
	}
	return nil
}

// closeRows 关闭结果集并返回遍历期间的错误。
func closeRows(rows *sql.Rows) error {
	iterErr := rows.Err()
	closeErr := rows.Close()
	if iterErr != nil {
		return iterErr
	}
	return closeErr
}

// typesCompatible 判断库里的真实列类型是否已经满足 proto 声明。
//
// 只比「基础类型 + unsigned」,不比长度、默认值与注释:长度差异(int(10) vs int,TiDB 会带显示宽度)
// 报出来只会制造噪音,真正危险的是基础类型换了族(varchar → mediumtext 会让主键做不了)。
func typesCompatible(current, target string) bool {
	c := parseColumnType(current)
	t := parseColumnType(target)
	return c.base == t.base && c.unsigned == t.unsigned
}

type columnType struct {
	base     string
	unsigned bool
}

// parseColumnType 把 "bigint unsigned NOT NULL DEFAULT 0 COMMENT 'pb:1'" / "tinyint(1)"
// 之类的串归一成 {base, unsigned}。
func parseColumnType(raw string) columnType {
	s := strings.ToLower(strings.TrimSpace(raw))
	for _, cut := range []string{" comment ", " default "} {
		if idx := strings.Index(s, cut); idx >= 0 {
			s = s[:idx]
		}
	}
	for _, kw := range []string{" not null", " null", " auto_increment", " zerofill"} {
		s = strings.ReplaceAll(s, kw, "")
	}
	// 去掉长度 / 精度括号,包括 enum('a','b') 这种带逗号的。
	if open := strings.IndexByte(s, '('); open >= 0 {
		if end := strings.LastIndexByte(s, ')'); end > open {
			s = s[:open] + s[end+1:]
		}
	}
	fields := strings.Fields(s)
	out := columnType{}
	if len(fields) > 0 {
		out.base = fields[0]
	}
	for _, f := range fields[1:] {
		if f == "unsigned" {
			out.unsigned = true
		}
	}
	return out
}

// quoteIdent 反引号转义标识符。
func quoteIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// checksum 对一组字符串算 sha256(每项后接换行),口径与 go/db 相同。
func checksum(parts []string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// shortSum 取 checksum 前 12 位,用于日志。
func shortSum(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}

// collapse 把多行 DDL 压成一行,方便进日志与报告。
func collapse(stmt string) string {
	return strings.Join(strings.Fields(stmt), " ")
}

// collapseAll 对一组语句逐条 collapse。
func collapseAll(statements []string) []string {
	out := make([]string, len(statements))
	for i, s := range statements {
		out[i] = collapse(s)
	}
	return out
}
