package authority

import (
	"context"
	"testing"
	"time"

	pb "proto/match"
	teampb "proto/team"

	"github.com/stretchr/testify/require"
)

const receiptTestRetention = 30 * 24 * time.Hour

// drainRequestReceipts 用 limit 行一页把 kind 类收据从头清到末尾,回一共删掉的行数。
func drainRequestReceipts(t *testing.T, s *Store, kind RequestReceiptKind, limit int) int64 {
	t.Helper()
	var total int64
	cursor := RequestReceiptCursor{}
	for page := 0; page < 100; page++ {
		next, deleted, err := s.PurgeExpiredRequestReceipts(context.Background(), kind, receiptTestRetention, cursor, limit)
		require.NoError(t, err)
		total += deleted
		if cursor = next; cursor == (RequestReceiptCursor{}) {
			return total
		}
	}
	t.Fatal("请求收据清理翻了 100 页还没扫到末尾")
	return total
}

// insertDirectIntent 直接落一行点名成局意图(通用夹具插入不支持 spectator_exits 这种消息列)。
func insertDirectIntent(t *testing.T, s *Store, kind uint32, owner, low, battle uint64, cancelled bool, createdMs uint64) {
	t.Helper()
	_, err := s.DB.Exec("INSERT INTO match_direct_intent("+directColumns+",created_ms) VALUES(?,?,0,?,?,?,?,'',0,?,1,?,?)",
		kind, owner, low, []byte("payload"), battle, cancelled, []byte{}, []byte{}, createdMs)
	require.NoError(t, err)
}

// 组队动作回执:过了保留期的删掉;保留期内的、时间列为 0(年龄未知)的不删。一行一页也能清到末尾,游标回到开头。
func TestRequestReceiptTiDBPurgeDeletesExpiredTeamActionReceipts(t *testing.T) {
	s := testStore(t)
	now, err := s.Now(context.Background())
	require.NoError(t, err)
	for low, createdMs := range map[uint64]uint64{1: 1000, 2: 2000, 3: 3000, 4: now, 5: 0} {
		insertPendingFixture(t, s, "team_action_receipt", &teampb.TeamActionReceiptRecord{ActorId: 11, RequestHigh: 1, RequestLow: low, CreatedMs: createdMs})
	}
	require.EqualValues(t, 3, drainRequestReceipts(t, s, ReceiptTeamAction, 1))
	require.Equal(t, 2, countRows(t, s, "SELECT COUNT(*) FROM team_action_receipt WHERE actor_id=11 AND request_low IN (4,5)"))
	require.Equal(t, 2, countRows(t, s, "SELECT COUNT(*) FROM team_action_receipt"))
	require.Zero(t, drainRequestReceipts(t, s, ReceiptTeamAction, 100), "删过的不再删")
}

// 入队意图:只删终态(2 已提交、3 已撤销)且过了保留期的;等观战退出的(1)还在恢复游标里,多久都不删。
func TestRequestReceiptTiDBPurgeKeepsPendingJoinIntents(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	now, err := s.Now(ctx)
	require.NoError(t, err)
	rows := []struct {
		low       uint64
		state     uint32
		createdMs uint64
		kept      bool
	}{
		{1, 2, 1000, false},
		{2, 3, 1000, false},
		{3, 1, 1000, true},
		{4, 2, now, true},
		{5, 2, 0, true},
	}
	for _, row := range rows {
		insertPendingFixture(t, s, "match_join_intent", &pb.MatchJoinIntentRecord{PlayerId: 21, RequestHigh: 1, RequestLow: row.low, State: row.state, Cancelled: row.state == 3})
		// 时间列用 SQL 另改,不依赖生成代码里的字段名。
		_, err = s.DB.ExecContext(ctx, "UPDATE match_join_intent SET created_ms=? WHERE player_id=21 AND request_low=?", row.createdMs, row.low)
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, drainRequestReceipts(t, s, ReceiptJoinIntent, 100))
	for _, row := range rows {
		want := 0
		if row.kept {
			want = 1
		}
		require.Equal(t, want, countRows(t, s, "SELECT COUNT(*) FROM match_join_intent WHERE player_id=21 AND request_low=?", row.low), "request_low=%d", row.low)
	}
}

// 点名成局意图:只删 request_id 由客户端发的两种(kind 1、8)里已成局或已关闭、过了保留期的;没成局也没关闭的还在恢复游标里,不删;
// 别的类型由发起它的业务持有原件,不删。两种各清各的,清一种不动另一种。
func TestRequestReceiptTiDBPurgeDeletesOnlyTerminalSessionLaunchIntents(t *testing.T) {
	s := testStore(t)
	now, err := s.Now(context.Background())
	require.NoError(t, err)
	rows := []struct {
		kind        uint32
		low, battle uint64
		cancelled   bool
		createdMs   uint64
		kept        bool
	}{
		{DirectKindPlayerLaunch, 1, 900, false, 1000, false}, // 已成局
		{DirectKindPlayerLaunch, 2, 0, true, 1000, false},    // 已关闭
		{DirectKindPlayerLaunch, 3, 0, false, 1000, true},    // 等提交
		{DirectKindPlayerLaunch, 4, 901, false, now, true},   // 保留期内
		{DirectKindPlayerLaunch, 5, 902, false, 0, true},     // 年龄未知
		{DirectKindGuildActivity, 6, 903, false, 1000, true},
		{DirectKindChallenge, 7, 904, false, 1000, true},
		{DirectKindJianghuDuel, 8, 905, false, 1000, true},
		{DirectKindTacticalPuzzle, 9, 906, false, 1000, false},
		{DirectKindTacticalPuzzle, 10, 0, false, 1000, true}, // 等提交
	}
	for _, row := range rows {
		insertDirectIntent(t, s, row.kind, 31, row.low, row.battle, row.cancelled, row.createdMs)
	}
	require.EqualValues(t, 2, drainRequestReceipts(t, s, ReceiptPlayerLaunchIntent, 100))
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_direct_intent WHERE kind=8 AND request_low=9"), "清 kind=1 不动 kind=8")
	require.EqualValues(t, 1, drainRequestReceipts(t, s, ReceiptPuzzleLaunchIntent, 100))
	for _, row := range rows {
		want := 0
		if row.kept {
			want = 1
		}
		require.Equal(t, want, countRows(t, s, "SELECT COUNT(*) FROM match_direct_intent WHERE kind=? AND owner_id=31 AND request_low=?", row.kind, row.low), "kind=%d request_low=%d", row.kind, row.low)
	}
}

// 整队开战:已关单(5)且过了保留期的整队连同成员占用行、同主键的点名成局意图一起删;没关单的、保留期内的整队及其从属行都不动。
// 删完之后原成员在占用护栏里是空闲的(占用行在而整队行不在会被判成占用中)。
func TestRequestReceiptTiDBPurgeDeletesClosedTeamLaunchWithItsRolesAndIntent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	now, err := s.Now(ctx)
	require.NoError(t, err)
	launches := []struct {
		low        uint64
		state      uint32
		enqueuedMs uint64
		kept       bool
	}{
		{1, 5, 1000, false},
		{2, 3, 1000, true}, // 成局中:没关单的不删
		{3, 5, now, true},  // 保留期内
	}
	const actor = uint64(41)
	for _, launch := range launches {
		insertPendingFixture(t, s, "team_launch", &teampb.TeamLaunchRecord{ActorId: actor, RequestHigh: 7, RequestLow: launch.low, TeamId: 500 + launch.low, State: launch.state, EnqueuedMs: launch.enqueuedMs, BattleId: 800 + launch.low, Payload: []byte("launch")})
		for _, member := range []uint64{actor, 42} {
			insertPendingFixture(t, s, "team_launch_role", &teampb.TeamLaunchRoleRecord{ActorId: actor, RequestHigh: 7, RequestLow: launch.low, PlayerId: member, State: launch.state})
		}
		_, err = s.DB.ExecContext(ctx, "INSERT INTO match_direct_intent("+directColumns+",created_ms) VALUES(1,?,7,?,?,?,0,'',0,?,0,?,?)", actor, launch.low, []byte("launch"), 800+launch.low, []byte{}, []byte{}, now)
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, drainRequestReceipts(t, s, ReceiptTeamLaunch, 100))
	for _, launch := range launches {
		wantLaunch, wantRoles := 0, 0
		if launch.kept {
			wantLaunch, wantRoles = 1, 2
		}
		require.Equal(t, wantLaunch, countRows(t, s, "SELECT COUNT(*) FROM team_launch WHERE actor_id=? AND request_high=7 AND request_low=?", actor, launch.low), "整队 request_low=%d", launch.low)
		require.Equal(t, wantRoles, countRows(t, s, "SELECT COUNT(*) FROM team_launch_role WHERE actor_id=? AND request_high=7 AND request_low=?", actor, launch.low), "成员占用行 request_low=%d", launch.low)
		// 意图自己还在保留期内(created_ms 是现在),随整队删掉的只有第一行。
		require.Equal(t, wantLaunch, countRows(t, s, "SELECT COUNT(*) FROM match_direct_intent WHERE kind=1 AND owner_id=? AND request_high=7 AND request_low=?", actor, launch.low), "意图 request_low=%d", launch.low)
	}
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM team_launch_role r LEFT JOIN team_launch l ON l.actor_id=r.actor_id AND l.request_high=r.request_high AND l.request_low=r.request_low WHERE l.actor_id IS NULL"), "不留没有整队行的占用行")
}

// 各副本只清自己负责的片:片不归本副本的玩家,过期收据留给负责它的副本。
func TestRequestReceiptTiDBPurgeOnlyTouchesOwnedShards(t *testing.T) {
	s := testStore(t)
	const mine, theirs = uint64(11), uint64(12)
	for _, actor := range []uint64{mine, theirs} {
		insertPendingFixture(t, s, "team_action_receipt", &teampb.TeamActionReceiptRecord{ActorId: actor, RequestHigh: 1, RequestLow: 1, CreatedMs: 1000})
	}
	s.BindWorkOwner(func(key string) bool { return key == workShardKey(workRequestReceipt, int(mine%WorkShards)) })
	require.EqualValues(t, 1, drainRequestReceipts(t, s, ReceiptTeamAction, 100))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM team_action_receipt WHERE actor_id=?", mine))
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM team_action_receipt WHERE actor_id=?", theirs))
}

// 装配错误(未知种类、保留期不是正数)一行都不删,按错误回。
func TestRequestReceiptPurgeRejectsUnknownKindAndNonPositiveRetention(t *testing.T) {
	s := &Store{}
	_, _, err := s.PurgeExpiredRequestReceipts(context.Background(), RequestReceiptKind(99), receiptTestRetention, RequestReceiptCursor{}, 100)
	require.Error(t, err)
	_, _, err = s.PurgeExpiredRequestReceipts(context.Background(), ReceiptTeamAction, 0, RequestReceiptCursor{}, 100)
	require.Error(t, err)
	for _, kind := range RequestReceiptKinds {
		require.NotEmpty(t, kind.String(), "清理循环里的每一类都要有写法与指标名")
	}
}
