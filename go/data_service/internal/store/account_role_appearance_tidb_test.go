package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	base "proto/common/base"
	databasepb "proto/common/database"
	storepb "proto/player_store"
)

// 目录外观投影的真库用例(docs/design/role-appearance-directory-projection.md)。

// setCommittedAppearanceForTest 改写存档资料行里的永久外观,模拟 scene 的一次存盘提交。
func setCommittedAppearanceForTest(t *testing.T, db *sql.DB, schema string, player uint64, appearance string) {
	t.Helper()
	row, ok := readStoreRowForTest(t, db, schema, player, storepb.PlayerStoreKind_PLAYER_STORE_KIND_PROFILE)
	require.True(t, ok)
	var profile databasepb.PlayerDatabase
	require.NoError(t, proto.Unmarshal(row.payload, &profile))
	require.NotNil(t, profile.GetProfileComponent())
	profile.GetProfileComponent().AppearanceId = appearance
	raw, err := proto.Marshal(&profile)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE `"+schema+"`.`player_store` SET payload=? WHERE player_id=? AND kind=?",
		raw, player, int32(storepb.PlayerStoreKind_PLAYER_STORE_KIND_PROFILE))
	require.NoError(t, err)
}

// directoryAppearanceForTest 读目录里角色行的外观副本。
func directoryAppearanceForTest(t *testing.T, db *sql.DB, player uint64) string {
	t.Helper()
	var raw []byte
	require.NoError(t, db.QueryRow("SELECT role_proto FROM account_role WHERE player_id=?", player).Scan(&raw))
	var role base.AccountSimplePlayer
	require.NoError(t, proto.Unmarshal(raw, &role))
	return role.GetAppearanceId()
}

// 写进目录的只能是存档里已提交的外观:触发带来的值不同(迟到的重试、上一个持有节点发来的旧请求)时,
// 目录仍然跟权威值;以前写的是触发带来的值,旧请求晚到就把新外观盖回旧的。
func TestTiDBUpdateRoleAppearanceProjectsCommittedValue(t *testing.T) {
	s, db := accountDirectoryTiDB(t)
	_, schema := initialPlayerSchemaForTest(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	role := directRoleForTest(t, s, ctx, 3261)

	// 建角之后目录与存档都是 "look":对一次什么都不写。
	updated, err := s.UpdateRoleAppearance(ctx, role.PlayerId, "look")
	require.NoError(t, err)
	require.False(t, updated)

	// 存档提交了新外观,一条带着别的值的触发到达:目录写成已提交值,不是触发带来的值。
	setCommittedAppearanceForTest(t, db, schema, role.PlayerId, "committed-new")
	updated, err = s.UpdateRoleAppearance(ctx, role.PlayerId, "stale-trigger")
	require.NoError(t, err)
	require.True(t, updated)
	require.Equal(t, "committed-new", directoryAppearanceForTest(t, db, role.PlayerId))

	// 重放:幂等,不再写。
	updated, err = s.UpdateRoleAppearance(ctx, role.PlayerId, "committed-new")
	require.NoError(t, err)
	require.False(t, updated)
	require.Equal(t, "committed-new", directoryAppearanceForTest(t, db, role.PlayerId))

	// 没有路由 / 没有存档的角色:不是错误,什么都不写。
	updated, err = s.UpdateRoleAppearance(ctx, 987654322, "look")
	require.NoError(t, err)
	require.False(t, updated)
}

// 副本已等于存档时不开写事务:另一个事务锁着这一行,对账也不等锁、直接回「没写」。以前每次对账都 SELECT … FOR UPDATE,
// 会在这里等到截止时间;载入洪峰时这笔悲观事务和登录、进游戏、入场登记抢目录分片的连接。
func TestTiDBUpdateRoleAppearanceEqualReplicaTakesNoLock(t *testing.T) {
	s, db := accountDirectoryTiDB(t)
	initialPlayerSchemaForTest(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	role := directRoleForTest(t, s, ctx, 3262)

	holder, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback() }()
	var account string
	require.NoError(t, holder.QueryRowContext(ctx, "SELECT account FROM account_role WHERE player_id=? FOR UPDATE", role.PlayerId).Scan(&account))

	quick, cancelQuick := context.WithTimeout(ctx, 3*time.Second)
	defer cancelQuick()
	updated, err := s.UpdateRoleAppearance(quick, role.PlayerId, "look")
	require.NoError(t, err, "an equal replica must not wait for the row lock")
	require.False(t, updated)
}
