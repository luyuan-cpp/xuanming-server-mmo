// admission_recover 把已确认死掉的 scene 实例从一名玩家的写权行上摘掉。
//
// 持有节点判死时 scene_manager 会自动释放写权(ReleaseDeadPlayerStoreHolder)。这个工具只处理它够不着的情况:
// 节点在写 location 之前就死了,或者玩家释放之后、关登记之前死了,又有一笔角色交易在等这个实例排空。
// 摘掉之后,交易的 Begin / Confirm / Cancel 重试时会把它判为排空(store.fenceDeadTradeHolders)。
//
// 运维必须先确认实例已经死了:活着的实例被摘掉之后,它内存里没落盘的进度就丢了。
//
// 连接用修复身份(MMORPG_SQL_REPAIR_PRINCIPAL,授权由 tools/scripts/maintenance_drain.ps1 的 render-repair-role 生成,
// plan 与 apply 同一个身份),不是维护身份:维护身份不授业务表(负责人 2026-11-19 定)。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"data_service/internal/store"

	"github.com/go-sql-driver/mysql"

	"shared/accountdirectory"
	"shared/authoritysql"
	"shared/dbplacement"
)

type recoveryOptions struct {
	dsnEnv, schema, stores, mode, instance string
	logicalShards                          int
	playerID                               uint64
	confirmedDead                          bool
}

func main() {
	var o recoveryOptions
	flag.StringVar(&o.dsnEnv, "dsn-env", "ADMISSION_RECOVER_DSN", "name of the environment variable holding the global DB DSN")
	flag.StringVar(&o.schema, "schema", "", "directory base name (SnapshotMySQL.DBName); use it as the database name in the DSN")
	flag.IntVar(&o.logicalShards, "logical-shards", 1, "number of directory shards (Directory.LogicalShards)")
	flag.StringVar(&o.stores, "storage-ids", "", "storage_ids allowed to be accessed, comma separated")
	flag.Uint64Var(&o.playerID, "player-id", 0, "player ID")
	flag.StringVar(&o.instance, "holder-instance", "", "scene instance to remove; must equal the current holder on the owner row")
	flag.BoolVar(&o.confirmedDead, "confirmed-dead", false, "confirm that this instance is dead; required for apply")
	flag.StringVar(&o.mode, "mode", "plan", "plan only checks; apply writes")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runRecovery(ctx, o, os.Stdout, os.Stderr, nil)
	stop()
	os.Exit(code)
}

type releaseHolder func(ctx context.Context, player uint64, instance string, apply bool) (uint64, error)

func runRecovery(ctx context.Context, o recoveryOptions, out, errOut io.Writer, execute releaseHolder) int {
	if o.mode != "plan" && o.mode != "apply" {
		fmt.Fprintln(errOut, "mode must be plan or apply")
		return 2
	}
	if o.playerID == 0 || o.instance == "" {
		fmt.Fprintln(errOut, "player-id and holder-instance are required")
		return 2
	}
	if o.mode == "apply" && !o.confirmedDead {
		fmt.Fprintln(errOut, "apply requires -confirmed-dead")
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if execute == nil {
		ids, err := parseStorageIDs(o.stores)
		if err != nil {
			fmt.Fprintln(errOut, "invalid storage-ids")
			return 2
		}
		backend, err := authoritysql.LoadBackend(os.Getenv)
		if err != nil {
			fmt.Fprintln(errOut, "invalid "+authoritysql.BackendEnv)
			return 2
		}
		permission, err := authoritysql.LoadRepairPermission(os.Getenv)
		if err != nil {
			fmt.Fprintln(errOut, "missing SQL repair identity ("+authoritysql.RepairPrincipalEnv+")")
			return 2
		}
		// 从环境读 DSN 后只取连接配置,错误里不回显原 DSN 或密码。
		cfg, err := mysql.ParseDSN(os.Getenv(o.dsnEnv))
		if err != nil || cfg.DBName != o.schema || cfg.Net != "tcp" {
			fmt.Fprintln(errOut, "invalid SQL connection parameters")
			return 2
		}
		placement, err := dbplacement.ConfigFromEnv(os.Getenv)
		if err != nil {
			fmt.Fprintln(errOut, "invalid database placement")
			return 2
		}
		// 没有映射就连连接串里的地址:库搬走之后那是冻结的旧库,这个工具不过写者闸门,不能猜。
		if !placement.Enabled() {
			fmt.Fprintln(errOut, dbplacement.EnvConfig+" is required: without it this tool cannot tell where the database lives")
			return 2
		}
		directory, err := store.NewAccountDirectoryStore(store.MySQLConfig{
			Host: cfg.Addr, User: cfg.User, Password: cfg.Passwd, DBName: o.schema, Permission: permission, LogicalShards: o.logicalShards,
			// 目录片和存档库可能不在一个集群,逐库读一次映射。
			PoolOptionsFor: func(schema string) ([]authoritysql.OpenOption, error) {
				return dbplacement.ForOneShot(ctx, placement, schema)
			},
		}, backend, 100, 1)
		if err != nil {
			fmt.Fprintln(errOut, "cannot open the account directory")
			return 2
		}
		defer directory.Close()
		if err := directory.ConfigurePlayerStores(ids, store.PlayerStorePoolOptions{MaxOpenConn: 1, MaxIdleConn: 1}); err != nil {
			fmt.Fprintln(errOut, "invalid storage-ids")
			return 2
		}
		execute = directory.ReleaseHolderInstance
	}
	epoch, err := execute(ctx, o.playerID, o.instance, o.mode == "apply")
	if err != nil {
		// 底层错误可能含连接细节,只输出固定文案。
		switch {
		case errors.Is(err, authoritysql.ErrWriterFrozen):
			fmt.Fprintln(errOut, "refused: the writer gate of this database is frozen by a database move or a maintenance run; rerun after it ends")
		case errors.Is(err, accountdirectory.ErrConflict):
			fmt.Fprintln(errOut, "refused: the instance is not the current holder of this player")
		case errors.Is(err, accountdirectory.ErrMissing):
			fmt.Fprintln(errOut, "refused: this player has no owner row")
		default:
			fmt.Fprintln(errOut, "not confirmed: rejected or outcome unknown; rerun plan to check")
		}
		return 1
	}
	fmt.Fprintf(out, "mode=%s player=%d owner_epoch_before=%d\n", o.mode, o.playerID, epoch)
	return 0
}

func parseStorageIDs(raw string) ([]uint32, error) {
	var ids []uint32
	for _, part := range strings.Split(raw, ",") {
		id, err := strconv.ParseUint(strings.TrimSpace(part), 10, 32)
		if err != nil || id == 0 {
			return nil, errors.New("invalid storage id")
		}
		ids = append(ids, uint32(id))
	}
	return ids, nil
}
