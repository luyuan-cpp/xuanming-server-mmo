//go:build integration

package data

// 集成测试:公会归属 zone 的**权威来源**是 MySQL,不是 guild:v2:{g:<id>} 缓存。
//
// 跑法:  go test -tags=integration ./internal/data/...
// 连接参数默认取 etc/guild.yaml 的 MySQL.DataSource(本地 docker:
// root / deploy/docker-compose.yml 里的 MYSQL_ROOT_PASSWORD @ 127.0.0.1:3306),
// 可用 GUILD_IT_MYSQL_DSN 覆盖。库名**刻意不用 yaml 里的**:每个用例建一个
// guild_it_<pid>_<n> 一次性库,跑完 DROP,mmorpg 库一行都不碰。
// MySQL 连不上 / 没有建库权限 → Skip(与 data_service 的 storetest 同一约定)。
//
// 为什么必须打真库:被验的行为就是"在删除事务里 FOR UPDATE 读 zone_id",
// 用假 DB 替身写出来的测试只会验到替身自己的返回值。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// envDSN 覆盖 etc/guild.yaml 的 MySQL.DataSource。
	envDSN = "GUILD_IT_MYSQL_DSN"
	// envYaml 覆盖 guild.yaml 的路径。
	envYaml = "GUILD_IT_YAML"

	itDBPrefix        = "guild_it_"
	itConnTimeout     = 5 * time.Second
	errAccessDenied   = 1045
	errDBAccessDenied = 1044
)

var itDBCounter atomic.Uint32

// newRepoOnThrowawayDB 建一次性库 + 建表 + 起 miniredis,返回接好的 repo。
func newRepoOnThrowawayDB(t *testing.T) (*GuildRepo, *sql.DB, *miniredis.Miniredis) {
	t.Helper()

	baseDSN := resolveDSN(t)
	adminDSN, err := dsnWithDB(baseDSN, "")
	require.NoError(t, err)
	admin, err := sql.Open("mysql", adminDSN)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), itConnTimeout)
	defer cancel()
	if err := admin.PingContext(ctx); err != nil {
		admin.Close()
		if isMySQLErrNo(err, errAccessDenied) {
			t.Skipf("MySQL 拒绝该账号(设 %s 指向能 CREATE DATABASE 的账号): %v", envDSN, err)
		}
		t.Skipf("MySQL 不可达,跳过集成测试: %v", err)
	}

	name := fmt.Sprintf("%s%d_%d", itDBPrefix, os.Getpid(), itDBCounter.Add(1))
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE `"+name+"` DEFAULT CHARACTER SET utf8mb4"); err != nil {
		admin.Close()
		if isMySQLErrNo(err, errDBAccessDenied) {
			t.Skipf("该账号无法建库;用 %s 指向 root(本地口令见 deploy/docker-compose.yml): %v", envDSN, err)
		}
		t.Fatalf("建一次性库 %s 失败: %v", name, err)
	}

	itDSN, err := dsnWithDB(baseDSN, name)
	require.NoError(t, err)
	db, err := sql.Open("mysql", itDSN)
	require.NoError(t, err)
	t.Cleanup(func() {
		db.Close()
		dropCtx, dropCancel := context.WithTimeout(context.Background(), itConnTimeout)
		defer dropCancel()
		if _, err := admin.ExecContext(dropCtx, "DROP DATABASE IF EXISTS `"+name+"`"); err != nil {
			t.Errorf("DROP DATABASE %s 失败(请手工清理): %v", name, err)
		}
		admin.Close()
	})
	resetCtx, resetCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer resetCancel()
	resetGuildSchemaViaMigrate(t, resetCtx, db)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })

	return NewGuildRepo(rdb, db, time.Minute), db, mr
}

func seedGuild(t *testing.T, db *sql.DB, guildID uint64, name string, zone uint32) {
	t.Helper()
	_, err := db.Exec(
		`INSERT INTO guild (guild_id, name, name_norm, leader_id, level, announcement, create_time_ms, max_members, zone_id, score, funds)
		 VALUES (?, ?, ?, ?, 1, '', 1, 50, ?, 0, 0)`, guildID, name, strings.ToLower(name), guildID+1, zone)
	require.NoError(t, err)
	_, err = db.Exec(
		`INSERT INTO guild_member (guild_id, player_id, role, join_time_ms, last_active_ms, contribution_total, contribution_balance)
		 VALUES (?, ?, 3, 1, 1, 0, 0)`, guildID, guildID+1)
	require.NoError(t, err)
}

// TestRemoveGuildFromRank_UsesAuthoritativeZoneNotCallerHint:调用方传错 zone 来清榜,
// 权威 zone 榜里的条目也要摘掉,否则榜首会留下一个查不到名字的公会。
func TestRemoveGuildFromRank_UsesAuthoritativeZoneNotCallerHint(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	ctx := context.Background()

	const (
		guildID    uint64 = 5001
		sourceZone uint32 = 10 // 调用方传错的 zone
		targetZone uint32 = 20 // MySQL 里的权威 zone
	)
	seedGuild(t, db, guildID, "ghost-candidate", targetZone)
	seedGuild(t, db, 5005, "source-neighbour", sourceZone) // 摘榜只走 guild 表里出现过的区

	// 两个分区榜里都放上它:目标 zone 是真实条目,源 zone 模拟历史残留。
	require.NoError(t, repo.UpdateGuildScore(ctx, guildID, targetZone, 999))
	require.NoError(t, repo.rdb.ZAdd(ctx, zoneRankKey(sourceZone),
		redis.Z{Score: 999, Member: guildID}).Err())

	require.NoError(t, repo.RemoveGuildFromRank(ctx, guildID, sourceZone))

	assertNotRanked(t, ctx, repo, zoneRankKey(targetZone), guildID)
	assertNotRanked(t, ctx, repo, zoneRankKey(sourceZone), guildID)
}

// TestDisbandPath_RemovesFromAuthoritativeZoneAfterRowIsGone 覆盖真实解散顺序:
// 先 DisbandGuild(行没了),再清榜。此时 MySQL 已经读不到 zone,唯一可信的来源
// 就是 DisbandResult.ZoneID —— 解散事务里 FOR UPDATE 读到的那个值。
func TestDisbandPath_RemovesFromAuthoritativeZoneAfterRowIsGone(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	ctx := context.Background()

	const (
		guildID    uint64 = 5002
		leaderID   uint64 = guildID + 1 // seedGuild 把 leader_id 与那行 role=3 都写成 guildID+1
		staleZone  uint32 = 11
		actualZone uint32 = 21
	)
	seedGuild(t, db, guildID, "disband-me", actualZone)
	seedGuild(t, db, 5007, "stale-zone-neighbour", staleZone) // 摘榜只走 guild 表里出现过的区
	require.NoError(t, repo.UpdateGuildScore(ctx, guildID, actualZone, 500))
	require.NoError(t, repo.rdb.ZAdd(ctx, zoneRankKey(staleZone),
		redis.Z{Score: 500, Member: guildID}).Err())

	// DisbandGuild 自己按 MySQL 的 leader_id 授权,所以必须传真帮主;
	// 传别人会拿到 ErrRankTooLow,而不是删掉帮会。
	res, err := repo.DisbandGuild(ctx, guildID, leaderID, testNowMs)
	require.NoError(t, err)
	zoneFromDelete := res.ZoneID
	assert.Equal(t, actualZone, zoneFromDelete,
		"DisbandGuild 必须返回删除事务里 FOR UPDATE 读到的权威 zone —— 清榜只有它可信")

	require.NoError(t, repo.RemoveGuildFromRank(ctx, guildID, zoneFromDelete))
	assertNotRanked(t, ctx, repo, zoneRankKey(actualZone), guildID)
	assertNotRanked(t, ctx, repo, zoneRankKey(staleZone), guildID)

	// 行确实没了(解散是真的发生了)。
	var n int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM guild WHERE guild_id=?", guildID).Scan(&n))
	assert.Zero(t, n)
}

// 一个区只回一次,不管区里有几个帮会;zone_id=0 的坏行不算区。
func TestGuildZones_ListsEachZoneOnce(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	zones, err := repo.guildZones(context.Background())
	require.NoError(t, err)
	require.Empty(t, zones)
	for i, zone := range []uint32{30, 10, 0, 30, 20, 10} {
		seedGuild(t, db, uint64(5200+i*2), fmt.Sprintf("zone-list-%d", i), zone)
	}
	zones, err = repo.guildZones(context.Background())
	require.NoError(t, err)
	require.Equal(t, []uint32{10, 20, 30}, zones)
}

// TestRemoveGuildFromRank_OtherGuildsUntouched:全分区榜清扫只针对这一个 guild_id。
func TestRemoveGuildFromRank_OtherGuildsUntouched(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	ctx := context.Background()

	seedGuild(t, db, 5003, "victim", 30)
	seedGuild(t, db, 5004, "bystander", 30)
	require.NoError(t, repo.UpdateGuildScore(ctx, 5003, 30, 100))
	require.NoError(t, repo.UpdateGuildScore(ctx, 5004, 30, 200))

	require.NoError(t, repo.RemoveGuildFromRank(ctx, 5003, 30))

	assertNotRanked(t, ctx, repo, zoneRankKey(30), 5003)
	score, err := repo.rdb.ZScore(ctx, zoneRankKey(30), "5004").Result()
	require.NoError(t, err)
	assert.Equal(t, float64(200), score, "同区其它公会必须原封不动")
}

// 合服不改写 guild.zone_id:写分按最终区进榜,源区的键不再增长;zone_id 还是建帮时的原始区。
func TestUpdateGuildScore_WritesTheFinalZoneRank(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	ctx := context.Background()
	const guildID uint64 = 5101
	seedGuild(t, db, guildID, "merged-source", 10)
	bindMergedZones(t, repo, map[uint32]uint32{10: 20})

	require.NoError(t, repo.UpdateGuildScore(ctx, guildID, 10, 777))

	score, err := repo.rdb.ZScore(ctx, zoneRankKey(20), fmt.Sprintf("%d", guildID)).Result()
	require.NoError(t, err)
	assert.Equal(t, float64(777), score)
	assertNotRanked(t, ctx, repo, zoneRankKey(10), guildID)
	assertNoGlobalRank(t, ctx, repo)
	var zone uint32
	require.NoError(t, db.QueryRow("SELECT zone_id FROM guild WHERE guild_id=?", guildID).Scan(&zone))
	assert.Equal(t, uint32(10), zone, "合服不改写 zone_id")
}

// 重建按当前映射:合服之后源区公会进最终区的榜,旧键被清掉;撤销之后重建,回到各自的区。
func TestRebuildRanks_FollowsTheCurrentMapping(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	ctx := context.Background()
	seedGuild(t, db, 5111, "from-source", 10)
	seedGuild(t, db, 5112, "from-target", 20)
	require.NoError(t, repo.rdb.ZAdd(ctx, zoneRankKey(10), redis.Z{Score: 1, Member: 5111}).Err())

	bindMergedZones(t, repo, map[uint32]uint32{10: 20})
	require.NoError(t, repo.RebuildRanks(ctx))
	assert.EqualValues(t, 2, repo.rdb.ZCard(ctx, zoneRankKey(20)).Val())
	assert.EqualValues(t, 0, repo.rdb.Exists(ctx, zoneRankKey(10)).Val(), "源区的旧键要清掉")
	assertNoGlobalRank(t, ctx, repo)

	bindMergedZones(t, repo, nil)
	require.NoError(t, repo.RebuildRanks(ctx))
	assert.EqualValues(t, 1, repo.rdb.ZCard(ctx, zoneRankKey(10)).Val())
	assert.EqualValues(t, 1, repo.rdb.ZCard(ctx, zoneRankKey(20)).Val())
}

// 解散清榜:条目在最终区榜上,解散事务读到的是原始区,照样摘干净。
func TestDisbandPath_RemovesFromTheFinalZoneRank(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	ctx := context.Background()
	const (
		guildID  uint64 = 5121
		leaderID uint64 = guildID + 1
	)
	seedGuild(t, db, guildID, "merged-disband", 10)
	bindMergedZones(t, repo, map[uint32]uint32{10: 20})
	require.NoError(t, repo.UpdateGuildScore(ctx, guildID, 10, 100))

	res, err := repo.DisbandGuild(ctx, guildID, leaderID, testNowMs)
	require.NoError(t, err)
	assert.Equal(t, uint32(10), res.ZoneID)
	require.NoError(t, repo.RemoveGuildFromRank(ctx, guildID, res.ZoneID))

	assertNotRanked(t, ctx, repo, zoneRankKey(20), guildID)
}

// zone_id=0 的行是坏数据(帮会都按归属区建):分数照常落库、不报错,但写分与重建都不让它进任何榜;
// 同库的正常帮会照常上榜。删全服榜之前,这类行只进全服榜。
func TestUnzonedGuildIsPersistedButNeverRanked(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	ctx := context.Background()
	const (
		unzonedGuild uint64 = 5131
		zonedGuild   uint64 = 5135
	)
	seedGuild(t, db, unzonedGuild, "no-zone", 0)
	seedGuild(t, db, zonedGuild, "has-zone", 30)

	require.NoError(t, repo.UpdateGuildScore(ctx, unzonedGuild, 0, 321))
	var score int64
	require.NoError(t, db.QueryRow("SELECT score FROM guild WHERE guild_id=?", unzonedGuild).Scan(&score))
	assert.EqualValues(t, 321, score, "分数照常落库")
	assert.Empty(t, repo.rdb.Keys(ctx, "guild_rank*").Val(), "写分不建任何榜键")

	require.NoError(t, repo.RebuildRanks(ctx))
	assert.ElementsMatch(t, []string{zoneRankKey(30), zoneRankVersionKey(30)}, repo.rdb.Keys(ctx, "guild_rank*").Val(),
		"重建只留正常帮会所在区的榜和它的版本 HASH,不留锁键、全服键和墓碑")
	assert.EqualValues(t, 1, repo.rdb.ZCard(ctx, zoneRankKey(30)).Val())
}

// 写分在同一事务里把 score_version +1;提交在前的那次写分迟到,按版本被丢弃。
func TestUpdateGuildScore_BumpsTheVersionAndDropsALateOlderWrite(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	ctx := context.Background()
	const guildID uint64 = 5141
	seedGuild(t, db, guildID, "versioned", 30)

	require.NoError(t, repo.UpdateGuildScore(ctx, guildID, 30, 100))
	require.NoError(t, repo.UpdateGuildScore(ctx, guildID, 30, 200))
	var score int64
	var version uint64
	require.NoError(t, db.QueryRow("SELECT score, score_version FROM guild WHERE guild_id=?", guildID).Scan(&score, &version))
	assert.EqualValues(t, 200, score)
	assert.EqualValues(t, 2, version, "每次写分版本 +1")

	// 第一次写分(版本 1)的写榜这时才到。
	require.NoError(t, repo.publishRank(ctx, guildID, 30, 100, 1))
	got, err := repo.rdb.ZScore(ctx, zoneRankKey(30), fmt.Sprint(guildID)).Result()
	require.NoError(t, err)
	assert.Equal(t, float64(200), got, "旧版本迟到不得覆盖新版本")
}

// 写分不拿榜维护锁:别的副本正持着锁重建,写分照常完成。改之前写分要等这把锁(最多 5 秒),这里的 2 秒预算一定超时。
func TestUpdateGuildScore_DoesNotWaitForTheMaintenanceLock(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	ctx := context.Background()
	const guildID uint64 = 5142
	seedGuild(t, db, guildID, "lock-free", 30)
	require.NoError(t, repo.rdb.Set(ctx, guildRankLockKey(30), "rebuild-elsewhere", time.Minute).Err())

	short, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	require.NoError(t, repo.UpdateGuildScore(short, guildID, 30, 300))

	got, err := repo.rdb.ZScore(ctx, zoneRankKey(30), fmt.Sprint(guildID)).Result()
	require.NoError(t, err)
	assert.Equal(t, float64(300), got)
	assert.Equal(t, "rebuild-elsewhere", repo.rdb.Get(ctx, guildRankLockKey(30)).Val())
}

// 解散之后,解散前已提交的那次写分才写榜:被墓碑拒绝,帮会不回到榜上;解散之后再写分直接回 ErrGuildGone。
func TestDisbandPath_LateScoreWriteDoesNotResurrect(t *testing.T) {
	repo, db, _ := newRepoOnThrowawayDB(t)
	ctx := context.Background()
	const (
		guildID  uint64 = 5143
		leaderID uint64 = guildID + 1 // seedGuild 把 leader_id 与那行 role=3 都写成 guildID+1
	)
	seedGuild(t, db, guildID, "late-writer", 30)
	require.NoError(t, repo.UpdateGuildScore(ctx, guildID, 30, 400))

	res, err := repo.DisbandGuild(ctx, guildID, leaderID, testNowMs)
	require.NoError(t, err)
	require.NoError(t, repo.RemoveGuildFromRank(ctx, guildID, res.ZoneID))

	require.NoError(t, repo.publishRank(ctx, guildID, res.ZoneID, 400, 1))
	assertNotRanked(t, ctx, repo, zoneRankKey(30), guildID)
	assert.ErrorIs(t, repo.UpdateGuildScore(ctx, guildID, 30, 500), ErrGuildGone)
}

// beforeFirstScriptHook 在被测客户端发出第一条脚本(EVAL / EVALSHA)之前跑一次 inject。RebuildRanks 先读快照、再拿各区
// 维护锁(SET NX,不是脚本),第一条脚本是合并快照,inject 正好落在「快照已读完、还没合并」这个窗口里。
// 写榜脚本逐条发、不进 pipeline(guild_repo.go rankScriptsOneByOne),所以钩在单条命令上。
type beforeFirstScriptHook struct {
	once   sync.Once
	inject func()
}

func (h *beforeFirstScriptHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *beforeFirstScriptHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if name := cmd.Name(); name == "eval" || name == "evalsha" {
			h.once.Do(h.inject)
		}
		return next(ctx, cmd)
	}
}

func (h *beforeFirstScriptHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// newSecondRepo 是同一个库、同一个 Redis 上的另一个副本(自己的连接,不带被测客户端的钩子)。
func newSecondRepo(t *testing.T, db *sql.DB, mr *miniredis.Miniredis) *GuildRepo {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	return NewGuildRepo(rdb, db, time.Minute)
}

// 重建不覆盖并发的新写入:快照读完、合并之前,另一个副本提交并写榜了新分数,合并不把它盖回快照里的旧分。
// 改之前这次写分要等重建手里的维护锁,等满 5 秒报错。
func TestRebuildRanks_KeepsAScoreWrittenDuringTheRebuild(t *testing.T) {
	repo, db, mr := newRepoOnThrowawayDB(t)
	ctx := context.Background()
	const guildID uint64 = 5151
	seedGuild(t, db, guildID, "racing-writer", 30)
	require.NoError(t, repo.UpdateGuildScore(ctx, guildID, 30, 10))
	other := newSecondRepo(t, db, mr)
	repo.rdb.AddHook(&beforeFirstScriptHook{inject: func() {
		require.NoError(t, other.UpdateGuildScore(ctx, guildID, 30, 999))
	}})

	require.NoError(t, repo.RebuildRanks(ctx))

	got, err := repo.rdb.ZScore(ctx, zoneRankKey(30), fmt.Sprint(guildID)).Result()
	require.NoError(t, err)
	assert.Equal(t, float64(999), got)
}

// 快照之后才建的帮会不被重建删除:它不在快照里,删之前回库复核,库里有、又属于这个区,就留着。
func TestRebuildRanks_KeepsAGuildCreatedDuringTheRebuild(t *testing.T) {
	repo, db, mr := newRepoOnThrowawayDB(t)
	ctx := context.Background()
	const (
		existing uint64 = 5161
		created  uint64 = 5165
	)
	seedGuild(t, db, existing, "already-there", 30)
	other := newSecondRepo(t, db, mr)
	repo.rdb.AddHook(&beforeFirstScriptHook{inject: func() {
		seedGuild(t, db, created, "created-mid-rebuild", 30)
		require.NoError(t, other.AddNewGuildToRank(ctx, created, 30))
	}})

	require.NoError(t, repo.RebuildRanks(ctx))

	for _, id := range []uint64{existing, created} {
		_, err := repo.rdb.ZScore(ctx, zoneRankKey(30), fmt.Sprint(id)).Result()
		assert.NoError(t, err, "guild %d 应该在榜上", id)
	}
}

// assertNoGlobalRank:帮会榜只有分区榜,写分与重建都不得再建全服键 guild_rank(docs/design/gate-online-identity.md §9.6)。
func assertNoGlobalRank(t *testing.T, ctx context.Context, repo *GuildRepo) {
	t.Helper()
	assert.EqualValues(t, 0, repo.rdb.Exists(ctx, "guild_rank").Val(), "不应存在全服帮会榜")
}

func assertNotRanked(t *testing.T, ctx context.Context, repo *GuildRepo, key string, guildID uint64) {
	t.Helper()
	_, err := repo.rdb.ZScore(ctx, key, fmt.Sprintf("%d", guildID)).Result()
	assert.ErrorIs(t, err, redis.Nil, "guild %d 不该还在 %s 里", guildID, key)
}

// ── DSN 解析 ────────────────────────────────────────────────────

// resolveDSN 取 guild.yaml 的 MySQL.DataSource,可被 GUILD_IT_MYSQL_DSN 覆盖。
// 不用 go-zero conf 加载整份 Config(那会触发 RpcServerConf 的必填校验),
// 直接从 yaml 里正则抓那一行 —— 这里只需要一个 DSN。
func resolveDSN(t *testing.T) string {
	t.Helper()
	if v := os.Getenv(envDSN); v != "" {
		return v
	}
	path := findGuildYaml(t)
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "读 %s", path)
	m := regexp.MustCompile(`(?m)^\s*DataSource:\s*"?([^"\r\n]+)"?\s*$`).FindSubmatch(raw)
	if m == nil {
		t.Fatalf("%s 里找不到 MySQL.DataSource;用 %s 指定 DSN", path, envDSN)
	}
	return strings.TrimSpace(string(m[1]))
}

func findGuildYaml(t *testing.T) string {
	t.Helper()
	if v := os.Getenv(envYaml); v != "" {
		return v
	}
	dir, err := os.Getwd()
	require.NoError(t, err)
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, "etc", "guild.yaml")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("在 %s 之上找不到 etc/guild.yaml;设 %s 或 %s", dir, envYaml, envDSN)
	return ""
}

// dsnWithDB 换掉 DSN 里的库名(空 = 不选库,用于建库/删库的管理连接)。
// 用驱动自己的解析器,免得手写字符串切割在带 # 的口令上出错。
func dsnWithDB(dsn, dbName string) (string, error) {
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		return "", fmt.Errorf("parse DSN: %w", err)
	}
	cfg.DBName = dbName
	return cfg.FormatDSN(), nil
}

func isMySQLErrNo(err error, number uint16) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && me.Number == number
}
