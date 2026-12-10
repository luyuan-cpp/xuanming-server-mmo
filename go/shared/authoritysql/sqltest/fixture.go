// Package sqltest为真实SQL测试提供随机自有schema/主体及正式writer资格；生产不得引用。
package sqltest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	pb "proto/common/database"
	dbopts "proto/db"
	"shared/authoritysql"
	"shared/drainproof"
)

type Options struct {
	// AllowMySQL 表示这组用例在 MySQL 与 TiDB 上都要能跑:按真实引擎选档位(fixtureBackend),各自走正式核对。
	// 不写就只接受 TiDB。没有「什么都不核对」的第三种连接。
	AllowMySQL      bool
	AdminDSN        string
	AuthoritySchema string // 主逻辑库:Fixture.Catalog / Config / Permission / Freeze 都指它
	Generation      string
	// ProtectedSchemas 是夹具要建的全部逻辑库,含 AuthoritySchema。每个库各一份闸门和写资格,用 CatalogFor / PermissionFor 取。
	ProtectedSchemas        []string
	PhysicalAuthoritySHA256 []byte
	LockPrimitive           pb.SqlWriterBootGrant_LockPrimitive
	LockQualificationSHA256 []byte
	// RegisteredBy 写进夹具那一代 REGISTER 的 registered_by(登记这一代的工作负载身份)。缺省为空,等于在集群外登记;
	// 缩容收尾的用例填一个 K8s 身份,模拟 Pod 里的注册器登记的一代。
	RegisteredBy string
	// ReceiptDirectory 是 runner 保留的私有目录；SQL清理未知时原件仍可用于人工恢复。
	ReceiptDirectory string
	PrepareAuthority func(context.Context, *sql.DB, string, string) error
}
type Fixture struct {
	controlMu           sync.Mutex
	bootOptions         Options
	registration        *pb.SqlWriterLifecycleReceipt_Request
	registrationReceipt *pb.SqlWriterLifecycleReceipt
	registrationPending bool // REGISTER已开始而grant/Config未完整落定时，清理只保留，不猜测删除。
	maintenance         *fixtureMaintenance
	admin               *mysql.Config
	adminPrincipal      string
	backend             authoritysql.Backend
	Schema              *sql.DB
	Operator            *sql.DB
	Catalog             *authoritysql.Catalog
	Permission          authoritysql.Permission
	Config              authoritysql.WriterConfig
	Generation          string
	// 每个逻辑库一份:闸门 Catalog、它的 operator 池、写资格。主逻辑库的和上面三个字段相同。
	catalogs    map[string]*authoritysql.Catalog
	operators   map[string]*sql.DB
	writers     map[string]authoritysql.WriterConfig
	authority   string
	base        *mysql.Config
	user        string
	created     []string
	userCreated bool
	owner       []byte
	physical    []byte
	receiptPath string
	mu          sync.Mutex
	pools       []*sql.DB
	cleanup     sync.Once
	t           testing.TB
}

func randomBytes(size int) ([]byte, error) {
	value := make([]byte, size)
	_, err := rand.Read(value)
	return value, err
}
func identifier(value string) bool {
	if len(value) < 1 || len(value) > 64 {
		return false
	}
	for _, c := range []byte(value) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}
func q(value string) string { return "`" + value + "`" }

// OptionsFromEnv 只装配runner已核原件，不猜端口、主体、物理身份或锁资格。
func OptionsFromEnv(adminDSN string, authority string, protectedSchemas ...string) (Options, error) {
	physical, err := hex.DecodeString(os.Getenv("MMORPG_SQL_FIXTURE_PHYSICAL_AUTHORITY_SHA256"))
	if err != nil || len(physical) != 32 {
		return Options{}, errors.New("fixture physical authority digest missing")
	}
	qualification, err := hex.DecodeString(os.Getenv("MMORPG_SQL_FIXTURE_LOCK_QUALIFICATION_SHA256"))
	if err != nil || len(qualification) != 32 {
		return Options{}, errors.New("fixture real lock qualification digest missing")
	}
	var primitive pb.SqlWriterBootGrant_LockPrimitive
	switch os.Getenv("MMORPG_SQL_FIXTURE_LOCK_PRIMITIVE") {
	case "SELECT_ONLY":
		primitive = pb.SqlWriterBootGrant_SELECT_ONLY
	case "LOCK_TOUCH":
		primitive = pb.SqlWriterBootGrant_LOCK_TOUCH
	default:
		return Options{}, errors.New("fixture must specify a verified lock primitive")
	}
	schemas := []string{authority}
	seen := map[string]bool{authority: true}
	for _, name := range protectedSchemas {
		if !seen[name] {
			schemas = append(schemas, name)
			seen[name] = true
		}
	}
	sort.Strings(schemas)
	return Options{AdminDSN: adminDSN, AuthoritySchema: authority, ProtectedSchemas: schemas, PhysicalAuthoritySHA256: physical, LockPrimitive: primitive, LockQualificationSHA256: qualification, ReceiptDirectory: os.Getenv("MMORPG_SQL_FIXTURE_RECEIPT_DIR")}, nil
}

// New只创建原本缺席的指定随机schema；发现已有对象时拒绝，不接管、不清理。
// PrepareAuthority复用正式DDL owner，shared不手写第二份catalog schema。
func New(ctx context.Context, t testing.TB, opts Options) (result *Fixture, resultErr error) {
	t.Helper()
	if !identifier(opts.AuthoritySchema) || len(opts.PhysicalAuthoritySHA256) != 32 || len(opts.LockQualificationSHA256) != 32 || (opts.LockPrimitive != pb.SqlWriterBootGrant_SELECT_ONLY && opts.LockPrimitive != pb.SqlWriterBootGrant_LOCK_TOUCH) {
		return nil, errors.New("SQL fixture missing exact owner/schema/physical target or verified least-privilege evidence")
	}
	schemaNames := append([]string(nil), opts.ProtectedSchemas...)
	sort.Strings(schemaNames)
	containsAuthority := false
	for i, name := range schemaNames {
		if !identifier(name) || i > 0 && schemaNames[i-1] == name {
			return nil, errors.New("SQL fixture schema list invalid")
		}
		containsAuthority = containsAuthority || name == opts.AuthoritySchema
	}
	if !containsAuthority {
		return nil, errors.New("SQL fixture protected schema list must include the authority schema")
	}
	if opts.PrepareAuthority == nil {
		opts.PrepareAuthority = authoritysql.PrepareCatalogSchema
	}
	base, err := mysql.ParseDSN(opts.AdminDSN)
	if err != nil {
		return nil, errors.New("SQL fixture DSN invalid")
	}
	host, port, err := net.SplitHostPort(base.Addr)
	if err != nil || base.Net != "tcp" {
		return nil, errors.New("SQL fixture must use a numeric loopback TCP address")
	}
	ip := net.ParseIP(host)
	number, err := strconv.Atoi(port)
	if err != nil || ip == nil || !ip.IsLoopback() || number < 1 || number > 65535 {
		return nil, errors.New("SQL fixture refuses endpoints other than this task's loopback")
	}
	base.DBName = "mysql"
	backend, err := fixtureBackend(ctx, base, opts.AllowMySQL)
	if err != nil {
		return nil, err
	}
	probe, err := authoritysql.Open(ctx, base.FormatDSN(), "mysql", backend, 2, authoritysql.Reader())
	if err != nil {
		return nil, err
	}
	var principal string
	err = probe.QueryRowContext(ctx, "SELECT CURRENT_USER()").Scan(&principal)
	closeErr := probe.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	schema, err := authoritysql.OpenForMigration(ctx, base.FormatDSN(), "mysql", backend, authoritysql.Schema(principal))
	if err != nil {
		return nil, err
	}
	owner, err := randomBytes(32)
	if err != nil {
		schema.Close()
		return nil, err
	}
	f := &Fixture{Schema: schema, base: base, admin: base.Clone(), adminPrincipal: principal, backend: backend, authority: opts.AuthoritySchema, t: t, owner: owner, physical: append([]byte(nil), opts.PhysicalAuthoritySHA256...)}
	t.Cleanup(f.Close)
	defer func() {
		if resultErr != nil {
			f.Close()
		}
	}()
	receiptDir := opts.ReceiptDirectory
	if receiptDir == "" {
		receiptDir = os.Getenv("MMORPG_SQL_FIXTURE_RECEIPT_DIR")
	}
	if !filepath.IsAbs(receiptDir) {
		return nil, errors.New("SQL fixture missing the private receipt directory reserved by the runner")
	}
	if err := authoritysql.CheckPrivateControlDirectory(receiptDir); err != nil {
		return nil, errors.New("SQL fixture receipt directory is not an existing private directory")
	}
	f.receiptPath = filepath.Join(receiptDir, "sql-fixture-"+hex.EncodeToString(owner)+".owner")
	if err = authoritysql.WritePrivateControlFile(f.receiptPath, append(append([]byte(nil), owner...), opts.PhysicalAuthoritySHA256...)); err != nil {
		return nil, err
	}
	schemas := append([]string(nil), opts.ProtectedSchemas...)
	sort.Strings(schemas)
	found := false
	for i, name := range schemas {
		if !identifier(name) || i > 0 && name == schemas[i-1] {
			return nil, errors.New("SQL fixture schema list invalid")
		}
		if name == opts.AuthoritySchema {
			found = true
		}
		var count int
		if err = schema.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name=?", name).Scan(&count); err != nil {
			return nil, err
		}
		if count != 0 {
			return nil, errors.New("SQL fixture refuses to take over an existing schema")
		}
		if _, err = schema.ExecContext(ctx, "CREATE DATABASE "+q(name)); err != nil {
			return nil, err
		}
		// 已确认CREATE也不能代替持久归属。marker未确定时保留该库，绝不猜测清理。
		if _, err = schema.ExecContext(ctx, "CREATE TABLE "+q(name)+".`__sql_fixture_owner` (id TINYINT UNSIGNED NOT NULL,owner_nonce BINARY(32) NOT NULL,physical_sha256 BINARY(32) NOT NULL,normal_principal VARBINARY(288) NOT NULL DEFAULT '',PRIMARY KEY(id)) ENGINE=InnoDB"); err != nil {
			return nil, err
		}
		if _, err = schema.ExecContext(ctx, "INSERT INTO "+q(name)+".`__sql_fixture_owner`(id,owner_nonce,physical_sha256) VALUES(1,?,?)", owner, opts.PhysicalAuthoritySHA256); err != nil {
			return nil, err
		}
		f.created = append(f.created, name)
	}
	if !found {
		return nil, errors.New("SQL fixture protected schema list must include the authority schema")
	}
	generation := opts.Generation
	if generation == "" {
		id, err := randomBytes(16)
		if err != nil {
			return nil, err
		}
		generation = hex.EncodeToString(id)
	}
	f.Generation = generation
	// 预建回调含未限定的正规DDL，必须连接真正的authority schema，不能仍在mysql系统库。
	if err = schema.Close(); err != nil {
		return nil, err
	}
	base.DBName = opts.AuthoritySchema
	schema, err = authoritysql.OpenForMigration(ctx, base.FormatDSN(), opts.AuthoritySchema, f.backend, authoritysql.Schema(principal))
	if err != nil {
		return nil, err
	}
	f.Schema = schema
	if err = opts.PrepareAuthority(ctx, schema, opts.AuthoritySchema, generation); err != nil {
		return nil, err
	}
	// 闸门跟着逻辑库走:其余库各建一份,世代都用这个夹具的 generation。
	for _, name := range schemas {
		if name == opts.AuthoritySchema {
			continue
		}
		cfg := base.Clone()
		cfg.DBName = name
		prepare, err := authoritysql.OpenForMigration(ctx, cfg.FormatDSN(), name, f.backend, authoritysql.Schema(principal))
		if err != nil {
			return nil, err
		}
		err = authoritysql.PrepareCatalogSchema(ctx, prepare, name, generation)
		if closeErr := prepare.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return nil, err
		}
	}
	f.catalogs = make(map[string]*authoritysql.Catalog, len(schemas))
	f.operators = make(map[string]*sql.DB, len(schemas))
	f.writers = make(map[string]authoritysql.WriterConfig, len(schemas))
	for _, name := range schemas {
		cfg := base.Clone()
		cfg.DBName = name
		operator, err := authoritysql.Open(ctx, cfg.FormatDSN(), name, f.backend, 2, authoritysql.Operator(principal))
		if err != nil {
			return nil, err
		}
		f.operators[name] = operator
		f.catalogs[name], err = authoritysql.NewCatalog(operator, authoritysql.CatalogConfig{AuthoritySchema: name, Generation: generation, ProtectedSchemas: []string{name}, PhysicalAuthoritySHA256: opts.PhysicalAuthoritySHA256, Principal: principal})
		if err != nil {
			return nil, err
		}
	}
	f.Operator = f.operators[opts.AuthoritySchema]
	f.Catalog = f.catalogs[opts.AuthoritySchema]
	name, err := randomBytes(8)
	if err != nil {
		return nil, err
	}
	f.user = "writer_fixture_" + hex.EncodeToString(name)
	secret, err := randomBytes(32)
	if err != nil {
		return nil, err
	}
	password := hex.EncodeToString(secret)
	// 用户与密码只用随机hex，不接受SQL文本；从不进入日志、plan或grant原件。
	if _, err = schema.ExecContext(ctx, "CREATE USER '"+f.user+"'@'%' IDENTIFIED BY '"+password+"'"); err != nil {
		return nil, err
	}
	f.userCreated = true
	for _, name := range f.created {
		result, err := schema.ExecContext(ctx, "UPDATE "+q(name)+".`__sql_fixture_owner` SET normal_principal=? WHERE id=1 AND owner_nonce=? AND physical_sha256=?", []byte(f.user+"@%"), owner, opts.PhysicalAuthoritySHA256)
		if err != nil {
			return nil, err
		}
		rows, err := result.RowsAffected()
		if err != nil || rows != 1 {
			return nil, errors.New("fixture owned-schema principal record update not confirmed")
		}
	}
	for _, name := range schemas {
		for _, table := range []string{"route_meta", "writer_registry", "writer_slot", "writer_lifecycle_receipt", "sql_writer_drain_run", "sql_writer_freeze_ticket", "sql_writer_maintenance_receipt"} {
			if _, err = schema.ExecContext(ctx, "GRANT SELECT ON "+q(name)+"."+q(table)+" TO '"+f.user+"'@'%'"); err != nil {
				return nil, err
			}
		}
		if opts.LockPrimitive == pb.SqlWriterBootGrant_LOCK_TOUCH {
			if _, err = schema.ExecContext(ctx, "GRANT UPDATE(lock_touch) ON "+q(name)+".`writer_slot` TO '"+f.user+"'@'%'"); err != nil {
				return nil, err
			}
		}
	}
	f.bootOptions = opts
	f.bootOptions.ProtectedSchemas = append([]string(nil), schemas...)
	f.base = base.Clone()
	f.base.User = f.user
	f.base.Passwd = password
	if err = f.registerBoot(ctx, nil, schemas); err != nil {
		return nil, err
	}
	return f, nil
}

// CatalogFor 返回某个逻辑库的闸门;多逻辑库用例用它单独冻结一个库。
func (f *Fixture) CatalogFor(schema string) (*authoritysql.Catalog, error) {
	catalog, ok := f.catalogs[schema]
	if !ok {
		return nil, errors.New("SQL fixture refuses the gate of a schema it does not own")
	}
	return catalog, nil
}

// PermissionFor 返回某个逻辑库的写资格。闸门只放行自己库的连接,业务池要用它库自己的这一份。
func (f *Fixture) PermissionFor(schema string) (authoritysql.Permission, error) {
	writer, ok := f.writers[schema]
	if !ok {
		return authoritysql.Permission{}, errors.New("SQL fixture refuses writer permission for a schema it does not own")
	}
	return authoritysql.Writer(writer), nil
}
func (f *Fixture) DSN(schema string) string {
	cfg := f.base.Clone()
	cfg.DBName = schema
	return cfg.FormatDSN()
}

// Backend 是本夹具实际用的档位;测试自己开池时传它,不要写死。
func (f *Fixture) Backend() authoritysql.Backend { return f.backend }

// fixtureBackend 决定夹具走哪一档。不允许 MySQL 时就是 tidb,由 authoritysql.Open 核对;允许时问一次真实引擎,
// 而不是一律走 mysql 档 —— 那样连到 TiDB 会被 mysql 档正确地拒绝。判据与 authoritysql 的 mysql 档同口径。
func fixtureBackend(ctx context.Context, base *mysql.Config, allowMySQL bool) (authoritysql.Backend, error) {
	if !allowMySQL {
		return authoritysql.BackendTiDB, nil
	}
	db, err := sql.Open("mysql", base.FormatDSN())
	if err != nil {
		return "", err
	}
	defer db.Close()
	var version string
	var comment sql.NullString
	if err = db.QueryRowContext(ctx, "SELECT VERSION(),@@version_comment").Scan(&version, &comment); err != nil {
		return "", err
	}
	if strings.Contains(strings.ToLower(version+" "+comment.String), "tidb") {
		return authoritysql.BackendTiDB, nil
	}
	return authoritysql.BackendMySQL, nil
}
func (f *Fixture) Open(ctx context.Context, schema string, maxOpen int) (*sql.DB, error) {
	permission, err := f.PermissionFor(schema)
	if err != nil {
		return nil, errors.New("SQL fixture refuses a schema it does not own")
	}
	db, err := authoritysql.Open(ctx, f.DSN(schema), schema, f.backend, maxOpen, permission)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.pools = append(f.pools, db)
	f.mu.Unlock()
	return db, nil
}

func (f *Fixture) OpenSchema(ctx context.Context, schema string) (*sql.DB, error) {
	allowed := false
	for _, name := range f.created {
		if name == schema {
			allowed = true
		}
	}
	if !allowed {
		return nil, errors.New("fixture refuses a schema preparation pool for a schema it does not own")
	}
	config := f.admin.Clone()
	config.DBName = schema
	db, err := authoritysql.OpenForMigration(ctx, config.FormatDSN(), schema, f.backend, authoritysql.Schema(f.adminPrincipal))
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.pools = append(f.pools, db)
	f.mu.Unlock()
	return db, nil
}

func (f *Fixture) GrantProtoTables(ctx context.Context, schema string, models []proto.Message) error {
	seen := make(map[string]bool)
	for _, model := range models {
		if model == nil {
			return errors.New("fixture proto table prototype is nil")
		}
		name, ok := proto.GetExtension(model.ProtoReflect().Descriptor().Options(), dbopts.E_OptionTableName).(string)
		if !ok || !identifier(name) {
			return errors.New("fixture proto does not declare a valid fixed table name")
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		if err := f.GrantTables(ctx, schema, name); err != nil {
			return err
		}
	}
	return nil
}
func (f *Fixture) GrantTables(ctx context.Context, schema string, tables ...string) error {
	allowed := false
	for _, name := range f.created {
		if name == schema {
			allowed = true
		}
	}
	if !allowed {
		return errors.New("SQL fixture refuses grants on a schema it does not own")
	}
	for _, table := range tables {
		if !identifier(table) {
			return errors.New("SQL fixture business table name invalid")
		}
		if table == "__sql_fixture_owner" {
			return errors.New("SQL fixture forbids the normal principal from modifying the ownership record")
		}
		switch table {
		case "route_meta", "writer_registry", "writer_slot", "writer_lifecycle_receipt", "sql_writer_drain_run", "sql_writer_freeze_ticket", "sql_writer_maintenance_receipt":
			return errors.New("SQL fixture forbids the normal principal from writing authority metadata")
		}
		if _, err := f.Schema.ExecContext(ctx, "GRANT SELECT,INSERT,UPDATE,DELETE ON "+q(schema)+"."+q(table)+" TO '"+f.user+"'@'%'"); err != nil {
			return err
		}
	}
	return nil
}
func (f *Fixture) Close() {
	f.cleanup.Do(func() {
		f.mu.Lock()
		pools := append([]*sql.DB(nil), f.pools...)
		f.mu.Unlock()
		for _, db := range pools {
			if err := db.Close(); err != nil {
				f.t.Errorf("fixture关闭业务池: %v", err)
			}
		}
		for _, operator := range f.operators {
			if err := operator.Close(); err != nil {
				f.t.Errorf("fixture关闭operator池: %v", err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// 所有归属先核，再做第一个清理副作用；未知或被替换的对象保留，不猜测接管。
		owned := f.Schema != nil && !f.registrationPending
		if len(f.created) > 0 {
			raw, err := authoritysql.ReadPrivateControlFile(f.receiptPath, 64)
			if err != nil || !bytes.Equal(raw, append(append([]byte(nil), f.owner...), f.physical...)) {
				owned = false
			}
		}
		for _, name := range f.created {
			if !owned {
				break
			}
			var owner, physical, principal []byte
			err := f.Schema.QueryRowContext(ctx, "SELECT owner_nonce,physical_sha256,normal_principal FROM "+q(name)+".`__sql_fixture_owner` WHERE id=1").Scan(&owner, &physical, &principal)
			if err != nil || !bytes.Equal(owner, f.owner) || !bytes.Equal(physical, f.physical) || (f.userCreated && string(principal) != f.user+"@%") {
				owned = false
			}
		}
		if !owned {
			f.t.Errorf("fixture归属或启动登记原件未完整确认，保留全部剩余对象与原件 %s", f.receiptPath)
		} else {
			if f.userCreated {
				if _, err := f.Schema.ExecContext(ctx, "DROP USER '"+f.user+"'@'%'"); err != nil {
					f.t.Errorf("fixture清理自有主体未确认，保留schema与原件: %v", err)
					owned = false
				}
			}
			if owned {
				names := append([]string(nil), f.created...)
				sort.Slice(names, func(i, j int) bool {
					if names[i] == f.authority {
						return false
					}
					if names[j] == f.authority {
						return true
					}
					return names[i] < names[j]
				})
				for _, name := range names {
					if _, err := f.Schema.ExecContext(ctx, "DROP DATABASE "+q(name)); err != nil {
						f.t.Errorf("fixture清理自有schema未确认，保留原件: %v", err)
						break
					}
				}
			}
		}
		if f.Schema != nil {
			if err := f.Schema.Close(); err != nil {
				f.t.Errorf("fixture关闭schema池: %v", err)
			}
		}
	})
}

// PrepareOwnedSchema只给测试构建调用：核同一夹具持久归属后复用业务的正规建表实现。
// 生产schema入口仍执行fresh-prestart门禁；本方法不构造或授予任何在线writer权限。
func (f *Fixture) PrepareOwnedSchema(ctx context.Context, schema string, prepare func(context.Context, *sql.DB) error) error {
	if prepare == nil {
		return errors.New("fixture missing an explicit schema prepare function")
	}
	db, err := f.OpenSchema(ctx, schema)
	if err != nil {
		return err
	}
	var owner, physical, principal []byte
	if err = db.QueryRowContext(ctx, "SELECT owner_nonce,physical_sha256,normal_principal FROM "+q(schema)+"."+q("__sql_fixture_owner")+" WHERE id=1").Scan(&owner, &physical, &principal); err != nil {
		return err
	}
	if !bytes.Equal(owner, f.owner) || !bytes.Equal(physical, f.physical) || string(principal) != f.user+"@%" {
		return errors.New("fixture schema persistent ownership drifted, refusing to prepare")
	}
	return prepare(ctx, db)
}

// registerBoot每次形成永久新身份；释放后从不重新激活旧writer或复用消费标记。
// schemas 里每个逻辑库各注册一份，同一身份、同一账号，写进一个grant集合文件，和真实进程的启动形状相同。
// 夹具的账号就是一个槽位:每次登记是这个槽位的下一代,序号取各库已有最大号 + 1,和注册器同一规则(writer-roster-exhaustion-20261106.md §5.3)。
func (f *Fixture) registerBoot(ctx context.Context, runID []byte, schemas []string) error {
	opts := f.bootOptions
	writerID, err := randomBytes(16)
	if err != nil {
		return err
	}
	instance, err := randomBytes(16)
	if err != nil {
		return err
	}
	principal := []byte(f.user + "@%")
	bootSeq := uint64(1)
	for _, schema := range schemas {
		latest, err := f.catalogs[schema].LatestBoot(ctx, principal)
		if err != nil {
			return err
		}
		if latest != nil && latest.BootSeq >= bootSeq {
			bootSeq = latest.BootSeq + 1
		}
	}
	registeredMs := uint64(time.Now().UnixMilli())
	deployment := "fixture-" + hex.EncodeToString(instance)
	set := &pb.SqlWriterBootGrantSet{Format: authoritysql.GrantSetFormat}
	// 在第一次提交前置pending；错误可能发生于提交之后，禁止清理猜测。
	f.registrationPending = true
	for _, schema := range schemas {
		catalog := f.catalogs[schema]
		meta, err := catalog.CurrentMeta(ctx)
		if err != nil {
			return err
		}
		requestID, err := randomBytes(16)
		if err != nil {
			return err
		}
		grantID, err := randomBytes(16)
		if err != nil {
			return err
		}
		writer := &pb.SqlWriterRegistry{WriterKey: writerID, Generation: f.Generation, InstanceId: instance, SqlPrincipal: principal, State: pb.SqlWriterRegistry_ACTIVE, RegisteredMs: registeredMs, BootSeq: bootSeq}
		request := &pb.SqlWriterLifecycleReceipt_Request{RequestId: requestID, Kind: pb.SqlWriterLifecycleReceipt_REGISTER, Writer: writer, ExpectedCatalogRevision: meta.CatalogRevision, AuthoritySchema: schema, ProtectedSchemas: []string{schema}, DeploymentDigest: f.physical, DeploymentId: deployment, LockPrimitive: opts.LockPrimitive, LockQualificationSha256: opts.LockQualificationSHA256, MaintenanceRunId: bytes.Clone(runID)}
		request.RegisteredBy = opts.RegisteredBy
		request, err = authoritysql.CanonicalRegistrationRequest(request)
		if err != nil {
			return err
		}
		writer = request.Writer
		if schema == f.authority {
			f.registration = request
			f.registrationReceipt = nil
		}
		registered, err := catalog.Register(ctx, request)
		if err != nil {
			return err
		}
		// REGISTER已经确认；随后的本机grant/Config失败也必须保留这次真实登记，不覆盖或换身份重试。
		if schema == f.authority {
			f.registrationReceipt = registered
		}
		set.Grants = append(set.Grants, &pb.SqlWriterBootGrant{Format: "SQL_WRITER_BOOT_V1", WriterKey: writerID, InstanceId: instance, Generation: f.Generation, AuthoritySchema: schema, ProtectedSchemas: []string{schema}, SqlPrincipal: writer.SqlPrincipal, RegistrationDigest: writer.RegistrationDigest, DeploymentId: deployment, GrantId: grantID, GrantedMs: writer.RegisteredMs, Permission: "NORMAL", PhysicalAuthoritySha256: f.physical, LockPrimitive: opts.LockPrimitive, LockQualificationSha256: opts.LockQualificationSHA256, MaintenanceRunId: bytes.Clone(runID)})
	}
	raw, err := protojson.Marshal(set)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	// 复用New已核私有ACL且保留原件的本run目录；Windows的Chmod不提供私有DACL。
	// grantID每次登记都是新随机原件，CREATE_NEW拒碰撞，消费标记也只属于本次grant。
	dir := filepath.Dir(f.receiptPath)
	path := filepath.Join(dir, "fixture-grant-"+hex.EncodeToString(set.Grants[0].GrantId)+".json")
	if err = authoritysql.WritePrivateControlFile(path, raw); err != nil {
		return err
	}
	env := map[string]string{"MMORPG_SQL_WRITER_GRANT_FILE": path, "MMORPG_SQL_WRITER_GRANT_SHA256": hex.EncodeToString(sum[:]), "MMORPG_SQL_WRITER_CONSUME_DIR": dir, "MMORPG_SQL_DEPLOYMENT_ID": deployment, "MMORPG_SQL_PHYSICAL_AUTHORITY_SHA256": hex.EncodeToString(f.physical)}
	configs, err := authoritysql.LoadWriterConfigs(func(name string) string { return env[name] })
	if err != nil {
		return err
	}
	for schema, config := range configs {
		f.writers[schema] = config
	}
	f.Config = f.writers[f.authority]
	f.Permission = authoritysql.Writer(f.Config)
	f.registrationPending = false
	return nil
}

type fixtureMaintenance struct {
	plan         *pb.SqlWriterMaintenanceReceipt_Plan
	planRaw      []byte
	manifest     []byte
	latest       *pb.SqlWriterMaintenanceReceipt
	nonSQL       *pb.SqlWriterMaintenanceReceipt
	frozen       *pb.SqlWriterMaintenanceReceipt
	releaseInput *pb.SqlWriterMaintenanceReceipt
	released     *pb.SqlWriterMaintenanceReceipt
	ticketID     []byte
	reopened     bool
}

func (f *Fixture) controlPin(raw []byte) (*pb.SqlWriterMaintenanceReceipt_SourcePin, error) {
	id, err := randomBytes(16)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(filepath.Dir(f.receiptPath), "fixture-control-"+hex.EncodeToString(id)+".json")
	if err = authoritysql.WritePrivateControlFile(path, raw); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return &pb.SqlWriterMaintenanceReceipt_SourcePin{AbsolutePath: path, Sha256: sum[:]}, nil
}
func (f *Fixture) maintenanceRequest(ctx context.Context, m *fixtureMaintenance, phase pb.SqlWriterDrainRun_Phase, kind pb.SqlWriterMaintenanceReceipt_Kind) (*pb.SqlWriterMaintenanceReceipt, error) {
	meta, err := f.Catalog.CurrentMeta(ctx)
	if err != nil {
		return nil, err
	}
	id, err := randomBytes(16)
	if err != nil {
		return nil, err
	}
	out := &pb.SqlWriterMaintenanceReceipt{RequestId: id, RunId: m.plan.RunId, Generation: f.Generation, BeforeEpoch: meta.WriterEpoch, AfterEpoch: meta.WriterEpoch, CatalogRevision: meta.CatalogRevision, PlanProto: m.planRaw, Kind: kind, RunPhase: phase, AttemptRevision: 1, Evidence: &pb.SqlWriterMaintenanceReceipt_Evidence{OperationId: m.plan.RunId, ManifestDigest: m.manifest}}
	if m.latest != nil {
		out.PriorReceiptId = bytes.Clone(m.latest.RequestId)
		out.PriorReceiptDigest = bytes.Clone(m.latest.ReceiptDigest)
	}
	return out, nil
}
func (f *Fixture) advanceFixture(ctx context.Context, m *fixtureMaintenance, input *pb.SqlWriterMaintenanceReceipt) error {
	sealed, err := authoritysql.SealMaintenanceRequest(input)
	if err != nil {
		return err
	}
	next := &pb.SqlWriterDrainRun{OperationId: m.plan.RunId, RequestDigest: sealed.RequestDigest, Generation: f.Generation, AttemptRevision: 1, ManifestProto: m.planRaw, ManifestDigest: m.manifest, Phase: input.RunPhase}
	m.latest, err = f.Catalog.Advance(ctx, next, sealed)
	return err
}

// Freeze只证明本夹具的同步SQL发行者关闭。没有Kafka/Redis发行者，不能用于全栈排空验收。
// 调用者须已join自己启动的业务goroutine；本方法关闭已登记测试池、永久Seal旧boot，再走正式退休和冻结。
func (f *Fixture) Freeze(ctx context.Context) (*pb.SqlWriterMaintenanceReceipt, error) {
	f.controlMu.Lock()
	defer f.controlMu.Unlock()
	if f.maintenance != nil && !f.maintenance.reopened {
		if f.maintenance.frozen != nil {
			return proto.Clone(f.maintenance.frozen).(*pb.SqlWriterMaintenanceReceipt), nil
		}
		return nil, errors.New("fixture maintenance already has an unfinished attempt, keeping state as is")
	}
	meta, err := f.Catalog.CurrentMeta(ctx)
	if err != nil {
		return nil, err
	}
	runID, err := randomBytes(16)
	if err != nil {
		return nil, err
	}
	issuerID, err := randomBytes(16)
	if err != nil {
		return nil, err
	}
	revival, err := randomBytes(16)
	if err != nil {
		return nil, err
	}
	pin, err := f.controlPin([]byte("本夹具只拥有同步SQL调用；不启动外部Kafka、Redis发布者或后台消费者。"))
	if err != nil {
		return nil, err
	}
	seed := &pb.SqlWriterMaintenanceReceipt_IssuerClosure{IssuerId: issuerID, InstanceId: f.Config.InstanceID(), PhysicalWriterKey: f.Config.WriterKey(), LogicalRole: "SOURCE", PermanentRevivalFenceId: revival, SourceEvidence: []*pb.SqlWriterMaintenanceReceipt_SourcePin{pin}}
	m := &fixtureMaintenance{plan: &pb.SqlWriterMaintenanceReceipt_Plan{PhysicalClusterIdentity: f.physical, AuthoritySchema: f.authority, ProtectedSchemas: []string{f.authority}, RunId: runID, BeforeEpoch: meta.WriterEpoch, CatalogRevision: meta.CatalogRevision, ActiveWriterKeys: [][]byte{f.Config.WriterKey()}, RootIssuers: []*pb.SqlWriterMaintenanceReceipt_IssuerClosure{seed}}}
	f.maintenance = m
	m.planRaw, err = (proto.MarshalOptions{Deterministic: true}).Marshal(m.plan)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(m.planRaw)
	m.manifest = digest[:]
	input, err := f.maintenanceRequest(ctx, m, pb.SqlWriterDrainRun_PLAN_FIXED, pb.SqlWriterMaintenanceReceipt_PHASE_EVENT)
	if err != nil {
		return nil, err
	}
	if err = f.advanceFixture(ctx, m, input); err != nil {
		return nil, err
	}
	f.mu.Lock()
	pools := append([]*sql.DB(nil), f.pools...)
	f.mu.Unlock()
	for _, pool := range pools {
		if err = pool.Close(); err != nil {
			return nil, err
		}
	}
	f.Config.Seal()
	root := drainproof.New()
	root.CloseAdmission()
	closed, err := root.Closure(ctx, seed)
	if err != nil {
		return nil, err
	}
	input, err = f.maintenanceRequest(ctx, m, pb.SqlWriterDrainRun_ROOTS_CLOSED, pb.SqlWriterMaintenanceReceipt_ROLE_CLOSED)
	if err != nil {
		return nil, err
	}
	input.Evidence.Detail = &pb.SqlWriterMaintenanceReceipt_Evidence_Publication{Publication: &pb.SqlWriterMaintenanceReceipt_PublicationEvidence{LogicalRoles: []*pb.SqlWriterMaintenanceReceipt_IssuerClosure{closed}}}
	if err = f.advanceFixture(ctx, m, input); err != nil {
		return nil, err
	}
	retire := proto.Clone(f.registration).(*pb.SqlWriterLifecycleReceipt_Request)
	retire.RequestId, err = randomBytes(16)
	if err != nil {
		return nil, err
	}
	retire.Kind = pb.SqlWriterLifecycleReceipt_RETIRE
	retire.MaintenanceRunId = runID
	retire.ExpectedEpoch = meta.WriterEpoch
	retire.ExpectedCatalogRevision = meta.CatalogRevision
	if _, err = f.Catalog.Retire(ctx, retire); err != nil {
		return nil, err
	}
	input, err = f.maintenanceRequest(ctx, m, pb.SqlWriterDrainRun_DRAINING, pb.SqlWriterMaintenanceReceipt_PHASE_EVENT)
	if err != nil {
		return nil, err
	}
	if err = f.advanceFixture(ctx, m, input); err != nil {
		return nil, err
	}
	input, err = f.maintenanceRequest(ctx, m, pb.SqlWriterDrainRun_NON_SQL_CLOSED, pb.SqlWriterMaintenanceReceipt_PHASE_EVENT)
	if err != nil {
		return nil, err
	}
	input.Evidence.Detail = &pb.SqlWriterMaintenanceReceipt_Evidence_NonSqlClosure{NonSqlClosure: &pb.SqlWriterMaintenanceReceipt_NonSqlClosureEvidence{}}
	if err = f.advanceFixture(ctx, m, input); err != nil {
		return nil, err
	}
	m.nonSQL = m.latest
	m.ticketID, err = randomBytes(16)
	if err != nil {
		return nil, err
	}
	input, err = f.maintenanceRequest(ctx, m, pb.SqlWriterDrainRun_SQL_FROZEN, pb.SqlWriterMaintenanceReceipt_FREEZE)
	if err != nil {
		return nil, err
	}
	input.AfterEpoch++
	input.Phase = pb.SqlWriterMaintenanceReceipt_FROZEN
	input.Evidence.Detail = &pb.SqlWriterMaintenanceReceipt_Evidence_Ticket{Ticket: &pb.SqlWriterMaintenanceReceipt_TicketEvidence{TicketId: m.ticketID, AuthorityOperationId: runID, BoundRequestId: input.RequestId}}
	input, err = authoritysql.SealMaintenanceRequest(input)
	if err != nil {
		return nil, err
	}
	var now uint64
	if err = f.Operator.QueryRowContext(ctx, "SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED)").Scan(&now); err != nil {
		return nil, err
	}
	ticket := &pb.SqlWriterFreezeTicket{TicketId: m.ticketID, OperationId: runID, AttemptRevision: 1, Generation: f.Generation, ManifestDigest: m.manifest, NonSqlReceiptDigest: m.nonSQL.ReceiptDigest, FreezeRequestId: input.RequestId, FreezeRequestDigest: input.RequestDigest, NotBeforeMs: now, ExpiresMs: now + 30000, State: pb.SqlWriterFreezeTicket_AVAILABLE, AuthorizationKind: pb.SqlWriterFreezeTicket_NORMAL_DRAIN_FREEZE}
	ticketDigest, err := authoritysql.SealFreezeTicketRequest(ticket)
	if err != nil {
		return nil, err
	}
	grant, err := f.maintenanceRequest(ctx, m, pb.SqlWriterDrainRun_FREEZE_AUTHORIZED, pb.SqlWriterMaintenanceReceipt_TICKET_GRANTED)
	if err != nil {
		return nil, err
	}
	grant.Evidence.Detail = &pb.SqlWriterMaintenanceReceipt_Evidence_Ticket{Ticket: &pb.SqlWriterMaintenanceReceipt_TicketEvidence{TicketId: m.ticketID, AuthorityOperationId: runID, BoundRequestId: input.RequestId, BoundRequestDigest: input.RequestDigest, TicketRequestDigest: ticketDigest}}
	grant, err = authoritysql.SealMaintenanceRequest(grant)
	if err != nil {
		return nil, err
	}
	if _, err = f.Catalog.GrantTicket(ctx, ticket, grant); err != nil {
		return nil, err
	}
	m.frozen, err = f.Catalog.Freeze(ctx, m.ticketID, input)
	if err != nil {
		return nil, err
	}
	m.latest = m.frozen
	return proto.Clone(m.frozen).(*pb.SqlWriterMaintenanceReceipt), nil
}
func (f *Fixture) PrepareRelease(ctx context.Context) ([]byte, *pb.SqlWriterMaintenanceReceipt, error) {
	f.controlMu.Lock()
	defer f.controlMu.Unlock()
	return f.prepareRelease(ctx)
}
func (f *Fixture) prepareRelease(ctx context.Context) ([]byte, *pb.SqlWriterMaintenanceReceipt, error) {
	m := f.maintenance
	if m == nil || m.frozen == nil || m.reopened {
		return nil, nil, errors.New("fixture missing the formal freeze for this round")
	}
	if m.releaseInput != nil {
		return bytes.Clone(m.ticketID), proto.Clone(m.releaseInput).(*pb.SqlWriterMaintenanceReceipt), nil
	}
	proof := &pb.SqlWriterMaintenanceReceipt_ReleaseReadiness{OriginalFreezeReceiptId: m.frozen.RequestId, OriginalFreezeReceiptDigest: m.frozen.ReceiptDigest, NonSqlClosedReceiptId: m.nonSQL.RequestId, NonSqlClosedReceiptDigest: m.nonSQL.ReceiptDigest}
	ready, err := f.maintenanceRequest(ctx, m, pb.SqlWriterDrainRun_RELEASE_READY, pb.SqlWriterMaintenanceReceipt_PHASE_EVENT)
	if err != nil {
		return nil, nil, err
	}
	ready.Evidence.Detail = &pb.SqlWriterMaintenanceReceipt_Evidence_ReleaseReadiness{ReleaseReadiness: proof}
	if err = f.advanceFixture(ctx, m, ready); err != nil {
		return nil, nil, err
	}
	input, err := f.maintenanceRequest(ctx, m, pb.SqlWriterDrainRun_SQL_RELEASED, pb.SqlWriterMaintenanceReceipt_RELEASE)
	if err != nil {
		return nil, nil, err
	}
	input.AfterEpoch++
	input.Phase = pb.SqlWriterMaintenanceReceipt_RELEASED
	input.Evidence.Detail = &pb.SqlWriterMaintenanceReceipt_Evidence_ReleaseReadiness{ReleaseReadiness: proto.Clone(proof).(*pb.SqlWriterMaintenanceReceipt_ReleaseReadiness)}
	m.releaseInput, err = authoritysql.SealMaintenanceRequest(input)
	if err != nil {
		return nil, nil, err
	}
	return bytes.Clone(m.ticketID), proto.Clone(m.releaseInput).(*pb.SqlWriterMaintenanceReceipt), nil
}
func (f *Fixture) Release(ctx context.Context) (*pb.SqlWriterMaintenanceReceipt, error) {
	f.controlMu.Lock()
	defer f.controlMu.Unlock()
	ticket, input, err := f.prepareRelease(ctx)
	if err != nil {
		return nil, err
	}
	released, err := f.Catalog.Release(ctx, ticket, input)
	if err != nil {
		return nil, err
	}
	f.maintenance.released = released
	if err = f.reopenAfterRelease(ctx); err != nil {
		return nil, err
	}
	return released, nil
}
func (f *Fixture) ReopenAfterRelease(ctx context.Context) error {
	f.controlMu.Lock()
	defer f.controlMu.Unlock()
	return f.reopenAfterRelease(ctx)
}
func (f *Fixture) reopenAfterRelease(ctx context.Context) error {
	m := f.maintenance
	if m == nil || m.releaseInput == nil {
		return errors.New("fixture release request not prepared")
	}
	if m.reopened {
		return nil
	}
	released, err := f.Catalog.MaintenanceReceipt(ctx, m.releaseInput.RequestId)
	if err != nil {
		return err
	}
	if released.Kind != pb.SqlWriterMaintenanceReceipt_RELEASE || released.RunPhase != pb.SqlWriterDrainRun_SQL_RELEASED || !bytes.Equal(released.RequestDigest, m.releaseInput.RequestDigest) {
		return errors.New("fixture release not yet confirmed committed")
	}
	m.released = released
	m.latest = released
	// 冻结和退休的只是主逻辑库,其余库的写资格还在用,不重新登记。
	if err = f.registerBoot(ctx, m.plan.RunId, []string{f.authority}); err != nil {
		return err
	}
	raw, err := protojson.Marshal(f.registrationReceipt)
	if err != nil {
		return err
	}
	registrationPin, err := f.controlPin(raw)
	if err != nil {
		return err
	}
	gate := drainproof.NewPrepared()
	now := uint64(time.Now().UnixMilli())
	seed := m.plan.RootIssuers[0]
	pins := []*pb.SqlWriterMaintenanceReceipt_SourcePin{registrationPin, seed.SourceEvidence[0]}
	ready := &pb.SqlWriterMaintenanceReceipt_IssuerReadiness{IssuerId: seed.IssuerId, InstanceId: f.Config.InstanceID(), PhysicalWriterKey: f.Config.WriterKey(), LogicalRole: seed.LogicalRole, RegistrationReceiptId: f.registrationReceipt.RequestId, RegistrationReceiptDigest: f.registrationReceipt.RequestDigest, PreparedClosedMs: now, ConsumerReadyFrontierDigest: gate.SnapshotDigest(), SourcePins: pins}
	if err = gate.OpenPrepared(); err != nil {
		return err
	}
	openID, err := randomBytes(16)
	if err != nil {
		return err
	}
	ack := &pb.SqlWriterMaintenanceReceipt_SourceOpenAck{OperationId: m.plan.RunId, ManifestDigest: m.manifest, IssuerId: ready.IssuerId, InstanceId: ready.InstanceId, PhysicalWriterKey: ready.PhysicalWriterKey, LogicalRole: ready.LogicalRole, RegistrationReceiptId: ready.RegistrationReceiptId, RegistrationReceiptDigest: ready.RegistrationReceiptDigest, OpenRequestId: openID, OpenedMs: uint64(time.Now().UnixMilli()), AcceptedFrontierDigest: gate.SnapshotDigest(), SourcePins: pins}
	raw, err = protojson.Marshal(ack)
	if err != nil {
		return err
	}
	ackPin, err := f.controlPin(raw)
	if err != nil {
		return err
	}
	input, err := f.maintenanceRequest(ctx, m, pb.SqlWriterDrainRun_PUBLICATION_REOPENED, pb.SqlWriterMaintenanceReceipt_PHASE_EVENT)
	if err != nil {
		return err
	}
	input.Evidence.Detail = &pb.SqlWriterMaintenanceReceipt_Evidence_PublicationReadiness{PublicationReadiness: &pb.SqlWriterMaintenanceReceipt_PublicationReadiness{ReleaseReceiptId: released.RequestId, ReleaseReceiptDigest: released.ReceiptDigest, PreparedBoots: []*pb.SqlWriterMaintenanceReceipt_IssuerReadiness{ready}, SourceOpenAcks: []*pb.SqlWriterMaintenanceReceipt_SourcePin{ackPin}}}
	if err = f.advanceFixture(ctx, m, input); err != nil {
		return err
	}
	m.reopened = true
	return nil
}

// OperatorDSN与OperatorPermission仅由该自有SQL夹具的维护调用方显式使用。
func (f *Fixture) OperatorDSN(schema string) (string, error) {
	owned := false
	for _, name := range f.created {
		owned = owned || name == schema
	}
	if !owned {
		return "", errors.New("fixture refuses maintenance on a schema it does not own")
	}
	config := f.admin.Clone()
	config.DBName = schema
	return config.FormatDSN(), nil
}
func (f *Fixture) OperatorPermission() authoritysql.Permission {
	return authoritysql.Operator(f.adminPrincipal)
}
