//go:build integration

package logic

// 帮战开战入口 StartGuildWarBattle 走完整请求路径的回归用例(r2-gw#1,第 4 轮单 §7.1「剩余与取舍」第 1 条):
// 真 MySQL(帮会、灵脉、追杀令表)+ miniredis(玩家位置与分线目录)+ 抓包的 match 替身。总览与野外点选共用这套夹具,用例在文件末尾。
//
// 断言只看冻结进 match 开战请求的 GuildWar 上下文:结算按它动哪座灵脉的旗、结哪张追杀令,它就是 r2-gw#1 的落点。
// 纯函数 clientWarTargetHints 的表格用例在 war_logic_test.go;这里钉的是各分支怎么用它 ——
//   - 野外直打按目标所在场景推灵脉,非灵脉野外清零(客户端给的灵脉号不采信);
//   - 直打活人不采信客户端的灵脉号与追杀令号,追杀令只由服务端按目标自动挂钩,且过 BountyHuntable(同区、ACTIVE、全区榜或本帮发的单);
//   - 追杀榜直打只采信追杀令号,同样过 BountyHuntable,不合格的单整笔拒绝、不开局;
//   - 打守旗阵只采信灵脉号,防守帮取灵脉此刻的主人。
//
// 谁能被点、谁一起上由 war_roster.go 判,表格用例在 war_roster_test.go;这里只验事实真的从库、Redis、match 与等级来源读到了。
//
// 运行:`go test -tags integration ./internal/logic -run TestWarStartIntegration -count=1 -v`,设 GUILD_TEST_MYSQL_DSN。
// 库的用法与 economy_flow_integration_test.go 文件头一致:只借 DSN 的账号,每个用例自建一次性库、结束 DROP;DSN 为空时 Skip。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"guild/internal/constants"
	"guild/internal/data"
	"guild/internal/war"
	battlepb "proto/battle"
	friendpb "proto/friend"
	pb "proto/guild"
	matchpb "proto/match"
	plpb "proto/player_locator"
	scenepb "proto/scene"
	smpb "proto/scene_manager"
	tablepb "shared/generated/pb/table"
	"shared/redisslot"
)

// 三个帮各一名帮主:攻方帮 A(发起人)、目标所在的帮 B、第三方帮 C(占灵脉或发单的那一方)。
const (
	warStartZone      uint32 = 1
	warStartAttackerG uint64 = 7101
	warStartAttacker  uint64 = 8101
	warStartDefenderG uint64 = 7102
	warStartDefender  uint64 = 8102
	warStartThirdG    uint64 = 7103
	warStartThird     uint64 = 8103
)

// 灵脉号与所在地图取自 war.AllLeylines:1 观海长堤(图 9000)、2 瀑布镇(图 34)。
const (
	warStartLeylineBaxian    uint32 = 1
	warStartLeylineQinglan   uint32 = 2
	warStartQinglanSceneConf uint32 = 34
	warStartForgedBountyID   uint64 = 990001
	warStartHookedBountyID   uint64 = 990002
	warStartOffLeylineScene  uint64 = 41001
	warStartQinglanSceneInst uint64 = 42001
	warStartBountyLifetimeMs uint64 = 24 * 3600 * 1000
)

type warStartEnv struct {
	db      *sql.DB
	redis   *miniredis.Miniredis
	rdb     *goredis.Client
	match   *stubMatchInternalForWar
	levels  *stubWarLevels
	friends *stubWarFriends
	alerts  *recordingWarAlertNotifier
	logic   *GuildLogic
	nowMs   uint64
}

func newWarStartEnv(t *testing.T) *warStartEnv {
	t.Helper()
	dsn := os.Getenv("GUILD_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("GUILD_TEST_MYSQL_DSN 未设置,跳过帮战开战入口集成用例")
	}
	db := openEconomyFlowDB(t, dsn)

	mr := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	repo := data.NewGuildRepo(rdb, db, time.Minute)
	warRepo, err := data.NewWarRepo(repo)
	require.NoError(t, err)

	// 业务时钟钉死:追杀令的到期、金脉轮换都按它判,失败可复现。
	now := time.Now()
	nowMs := uint64(now.UnixMilli())
	minter := &sequenceMinter{}
	minter.next.Store(950_000)
	env := &warStartEnv{
		db: db, redis: mr, rdb: rdb, nowMs: nowMs,
		match:   &stubMatchInternalForWar{},
		levels:  &stubWarLevels{levels: map[uint64]uint32{}},
		friends: &stubWarFriends{resp: &friendpb.BatchCheckSocialRelationsResponse{}},
		alerts:  &recordingWarAlertNotifier{},
	}
	env.logic = NewGuildLogic(repo, nil, nil, &fakeHomeZones{zone: warStartZone}, WithNotifier(env.alerts),
		WithWar(WarDeps{
			Repo:         warRepo,
			OpIDs:        minter,
			BountyIDs:    minter,
			Match:        env.match,
			Display:      env.levels,
			Friends:      env.friends,
			PlayerRedis:  rdb,
			ControlRedis: rdb,
			Now:          func() time.Time { return now },
		}))
	env.seedGuild(t, warStartAttackerG, warStartAttacker)
	env.seedGuild(t, warStartDefenderG, warStartDefender)
	env.seedGuild(t, warStartThirdG, warStartThird)
	_, err = warRepo.EnsureZoneLeylines(context.Background(), warStartZone, nowMs)
	require.NoError(t, err)
	env.placePlayer(t, warStartAttacker, 0, warStartOffLeylineScene) // 不在场景里的人开不了战;要站在别处的用例自己再放
	return env
}

// seedGuild 直接写 MySQL:1 级帮会、只有到了参战门槛的帮主一人(写法同 economyFlowEnv.seedGuild)。
func (e *warStartEnv) seedGuild(t *testing.T, guildID, leaderID uint64) {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("war-start-%d", guildID)
	_, err := e.db.ExecContext(ctx, `INSERT INTO guild
		(guild_id, name, name_norm, leader_id, level, announcement, create_time_ms, max_members, zone_id, score, funds)
		VALUES (?, ?, ?, ?, ?, '', 1, 30, ?, 0, 0)`,
		guildID, name, name, leaderID, constants.DefaultInitLevel, warStartZone)
	require.NoError(t, err)
	e.seedMember(t, guildID, leaderID, constants.RoleLeader)
}

func (e *warStartEnv) seedMember(t *testing.T, guildID, playerID uint64, role uint32) {
	t.Helper()
	_, err := e.db.ExecContext(context.Background(), `INSERT INTO guild_member
		(guild_id, player_id, role, join_time_ms, last_active_ms, contribution_total, contribution_balance)
		VALUES (?, ?, ?, 1, 1, 0, 0)`, guildID, playerID, role)
	require.NoError(t, err)
	e.levels.levels[playerID] = war.DefaultMinLevel
}

func (e *warStartEnv) setLeylineOwner(t *testing.T, leylineID uint32, ownerGuildID uint64) {
	t.Helper()
	res, err := e.db.ExecContext(context.Background(),
		"UPDATE `guild_war_leyline` SET `owner_guild_id` = ? WHERE `zone_id` = ? AND `leyline_id` = ?",
		ownerGuildID, warStartZone, leylineID)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, n, "灵脉行应由 EnsureZoneLeylines 建好")
}

// warStartBounty 描述一张要直接落库的追杀令;没写的列按「银两档、未反杀、未结单」取。
type warStartBounty struct {
	bountyID      uint64
	zoneID        uint32
	issuerPlayer  uint64
	issuerGuildID uint64
	targetPlayer  uint64
	targetGuildID uint64
	publicBoard   uint32
	status        pb.GuildWarBountyStatus
	expiresAtMs   uint64
}

func (e *warStartEnv) seedBounty(t *testing.T, b warStartBounty) {
	t.Helper()
	_, err := e.db.ExecContext(context.Background(),
		"INSERT INTO `guild_war_bounty` (`bounty_id`,`zone_id`,`issuer_player_id`,`issuer_guild_id`,`target_player_id`,`target_guild_id`,`tier`,`escrow_silver`,`public_board`,`status`,`escrow_op_id`,`counter_kills`,`last_counter_attacker_id`,`hunter_player_id`,`created_at_ms`,`expires_at_ms`,`resolved_at_ms`,`escrow_guild_funds`) VALUES (?,?,?,?,?,?,1,5000,?,?,?,0,0,0,?,?,0,0)",
		b.bountyID, b.zoneID, b.issuerPlayer, b.issuerGuildID, b.targetPlayer, b.targetGuildID,
		b.publicBoard, uint32(b.status), b.bountyID+1_000_000, e.nowMs, b.expiresAtMs)
	require.NoError(t, err)
}

// activeBountyOnDefender 是一张挂在目标 B 身上、第三方帮 C 发的未过期追杀令;publicBoard / zoneID 由用例决定。
func (e *warStartEnv) activeBountyOnDefender(bountyID uint64, zoneID uint32, publicBoard uint32) warStartBounty {
	return warStartBounty{
		bountyID:      bountyID,
		zoneID:        zoneID,
		issuerPlayer:  warStartThird,
		issuerGuildID: warStartThirdG,
		targetPlayer:  warStartDefender,
		targetGuildID: warStartDefenderG,
		publicBoard:   publicBoard,
		status:        pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE,
		expiresAtMs:   e.nowMs + warStartBountyLifetimeMs,
	}
}

// placePlayer 写玩家位置(scene_manager 的 location 键)。sceneConfigID 非 0 时把这条线登记进该图的分线目录;
// 为 0 时不登记 —— playerScenesOf 只对照 warSceneConfigIDs(安全区主城与三座灵脉图)的目录,查不到就是「在线、地图未知」,即非灵脉、非安全区的野外。
func (e *warStartEnv) placePlayer(t *testing.T, playerID uint64, sceneConfigID uint32, sceneID uint64) {
	t.Helper()
	ctx := context.Background()
	loc, err := proto.Marshal(&smpb.PlayerLocation{SceneId: sceneID, ZoneId: warStartZone})
	require.NoError(t, err)
	require.NoError(t, e.rdb.Set(ctx, redisslot.LocationKey(playerID), loc, 0).Err())
	if sceneConfigID == 0 {
		return
	}
	dirKey := channelDirectoryKey(warStartZone, sceneConfigID)
	dir := &scenepb.SceneChannelDirectory{ZoneId: warStartZone, SceneConfigId: sceneConfigID}
	if cur, getErr := e.rdb.Get(ctx, dirKey).Bytes(); getErr == nil {
		require.NoError(t, proto.Unmarshal(cur, dir))
	}
	for _, ch := range dir.GetChannels() {
		if ch.GetSceneId() == sceneID {
			return
		}
	}
	dir.Channels = append(dir.Channels, &scenepb.SceneChannelInfo{SceneId: sceneID, ChannelNo: uint32(len(dir.GetChannels()) + 1)})
	raw, err := proto.Marshal(dir)
	require.NoError(t, err)
	require.NoError(t, e.rdb.Set(ctx, dirKey, raw, 0).Err())
}

// start 以攻方帮主的客户端会话发起开战;每次先清掉上一次抓到的 match 请求。
func (e *warStartEnv) start(t *testing.T, req *pb.StartGuildWarBattleRequest) *pb.StartGuildWarBattleResponse {
	t.Helper()
	e.match.captured = nil
	resp, err := e.logic.StartGuildWarBattle(clientCtx(warStartAttacker), req)
	require.NoError(t, err)
	return resp
}

// requireStarted 断言本次开战已送到 match,返回冻结进开战上下文的帮战部分。
func (e *warStartEnv) requireStarted(t *testing.T, resp *pb.StartGuildWarBattleResponse) *battlepb.GuildWarBattleContext {
	t.Helper()
	require.Nil(t, resp.GetErrorMessage(), "开战应被受理")
	require.NotNil(t, e.match.captured, "开战应送到 match")
	require.Equal(t, uint64(778899), resp.GetBattleId())
	require.NotZero(t, e.match.captured.GetRequestId(), "开战请求号由服务端现发")
	require.Equal(t, e.match.captured.GetRequestId(), e.match.captured.GetActivityContext().GetLaunchRequestId())
	gw := e.match.captured.GetActivityContext().GetGuildWar()
	require.NotNil(t, gw)
	require.Equal(t, warStartAttackerG, gw.GetAttackerGuildId())
	require.Equal(t, warStartZone, gw.GetZoneId())
	return gw
}

// 野外直打、目标在非灵脉野外:客户端塞来的灵脉号与追杀令号都不进开战上下文(r2-gw#1 顺手修的同类 ——
// 旧代码在非灵脉图上不清零客户端灵脉号,两个外帮在别人的灵脉上打架会改第三方的旗)。
func TestWarStartIntegrationFieldPlayerOffLeylineDropsClientHints(t *testing.T) {
	env := newWarStartEnv(t)
	env.setLeylineOwner(t, warStartLeylineBaxian, warStartThirdG)
	env.placePlayer(t, warStartAttacker, 0, warStartOffLeylineScene)
	env.placePlayer(t, warStartDefender, 0, warStartOffLeylineScene)

	resp := env.start(t, &pb.StartGuildWarBattleRequest{
		TargetKind:     pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_FIELD_PLAYER,
		TargetPlayerId: warStartDefender,
		LeylineId:      warStartLeylineBaxian,
		BountyId:       warStartForgedBountyID,
	})
	gw := env.requireStarted(t, resp)
	require.Zero(t, gw.GetLeylineId(), "非灵脉野外不该冻结任何灵脉号")
	require.Zero(t, gw.GetBountyId(), "野外直打不采信客户端的追杀令号")
	require.Equal(t, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD), gw.GetWarBattleKind())
	require.Equal(t, warStartDefenderG, gw.GetDefenderGuildId())
	require.Equal(t, pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD, resp.GetWarBattleKind())
}

// 野外直打、目标在灵脉图上:灵脉号按目标所在的图推(青岚镇),不是客户端给的沧澜港。
func TestWarStartIntegrationFieldPlayerOnLeylineUsesTheTargetScene(t *testing.T) {
	env := newWarStartEnv(t)
	env.setLeylineOwner(t, warStartLeylineBaxian, warStartThirdG)
	env.placePlayer(t, warStartAttacker, warStartQinglanSceneConf, warStartQinglanSceneInst)
	env.placePlayer(t, warStartDefender, warStartQinglanSceneConf, warStartQinglanSceneInst)

	resp := env.start(t, &pb.StartGuildWarBattleRequest{
		TargetKind:     pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_FIELD_PLAYER,
		TargetPlayerId: warStartDefender,
		LeylineId:      warStartLeylineBaxian,
	})
	gw := env.requireStarted(t, resp)
	require.Equal(t, warStartLeylineQinglan, gw.GetLeylineId(), "灵脉号只按目标所在场景推")
	require.Equal(t, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_LEYLINE_PVP), gw.GetWarBattleKind())
	require.Equal(t, warStartDefenderG, gw.GetDefenderGuildId())
}

// 直打活人:客户端指着别人身上的一张追杀令、外加一个灵脉号,两者都不采信;目标身上没有追杀令,本局就是普通面板直打。
func TestWarStartIntegrationLivePlayerDropsForgedBountyAndLeyline(t *testing.T) {
	env := newWarStartEnv(t)
	// 这张全区榜追杀令挂在第三方帮主身上,攻方帮本可以接,但不是本局的目标。
	env.seedBounty(t, warStartBounty{
		bountyID:      warStartForgedBountyID,
		zoneID:        warStartZone,
		issuerPlayer:  warStartDefender,
		issuerGuildID: warStartDefenderG,
		targetPlayer:  warStartThird,
		targetGuildID: warStartThirdG,
		publicBoard:   1,
		status:        pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE,
		expiresAtMs:   env.nowMs + warStartBountyLifetimeMs,
	})
	env.raiseChallenge(t, warStartDefender)

	resp := env.start(t, &pb.StartGuildWarBattleRequest{
		TargetKind:     pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_LIVE_PLAYER,
		TargetPlayerId: warStartDefender,
		LeylineId:      warStartLeylineBaxian,
		BountyId:       warStartForgedBountyID,
	})
	gw := env.requireStarted(t, resp)
	require.Zero(t, gw.GetLeylineId())
	require.Zero(t, gw.GetBountyId(), "直打活人不采信客户端的追杀令号")
	require.Equal(t, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_PANEL_PVP), gw.GetWarBattleKind())
	require.Equal(t, []uint64{warStartDefender}, env.match.captured.GetDefenderPlayerIds())
}

// 直打活人的自动挂钩:目标身上的追杀令只在 BountyHuntable 成立时挂进本局(同区、ACTIVE 未过期、全区榜或本帮发的单)。
func TestWarStartIntegrationLivePlayerAutoHooksOnlyHuntableBounties(t *testing.T) {
	cases := []struct {
		name        string
		zoneID      uint32
		publicBoard uint32
		wantHooked  bool
	}{
		{name: "全区榜同区的单挂钩", zoneID: warStartZone, publicBoard: 1, wantHooked: true},
		{name: "第三方帮只给本帮看的单不挂钩", zoneID: warStartZone, publicBoard: 0, wantHooked: false},
		{name: "别区的单不挂钩", zoneID: warStartZone + 1, publicBoard: 1, wantHooked: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newWarStartEnv(t)
			env.seedBounty(t, env.activeBountyOnDefender(warStartHookedBountyID, tc.zoneID, tc.publicBoard))
			env.raiseChallenge(t, warStartDefender)

			resp := env.start(t, &pb.StartGuildWarBattleRequest{
				TargetKind:     pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_LIVE_PLAYER,
				TargetPlayerId: warStartDefender,
			})
			gw := env.requireStarted(t, resp)
			if tc.wantHooked {
				require.Equal(t, warStartHookedBountyID, gw.GetBountyId())
				require.Equal(t, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_BOUNTY_HUNT), gw.GetWarBattleKind())
				return
			}
			require.Zero(t, gw.GetBountyId(), "接不了的追杀令不能挂进本局")
			require.Equal(t, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_PANEL_PVP), gw.GetWarBattleKind())
		})
	}
}

// 追杀榜直打:追杀令号是唯一采信的客户端字段,但单子同样要过 BountyHuntable;不合格整笔拒绝、不开局。
// 合格时灵脉号仍从 0 起,防守方是单上的目标。
func TestWarStartIntegrationBountyKindTrustsOnlyAHuntableBounty(t *testing.T) {
	cases := []struct {
		name        string
		zoneID      uint32
		publicBoard uint32
		wantStarted bool
	}{
		{name: "全区榜同区的单开局", zoneID: warStartZone, publicBoard: 1, wantStarted: true},
		{name: "第三方帮只给本帮看的单拒绝", zoneID: warStartZone, publicBoard: 0, wantStarted: false},
		{name: "别区的单拒绝", zoneID: warStartZone + 1, publicBoard: 1, wantStarted: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newWarStartEnv(t)
			env.seedBounty(t, env.activeBountyOnDefender(warStartHookedBountyID, tc.zoneID, tc.publicBoard))
			// 目标没挂牌,也不在灵脉图上:要追到他身边(同一条分线、不在主城)才打得了。
			env.placePlayer(t, warStartDefender, 0, warStartOffLeylineScene)
			env.placePlayer(t, warStartAttacker, 0, warStartOffLeylineScene)

			resp := env.start(t, &pb.StartGuildWarBattleRequest{
				TargetKind: pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_BOUNTY,
				BountyId:   warStartHookedBountyID,
				LeylineId:  warStartLeylineBaxian,
			})
			if !tc.wantStarted {
				require.Equal(t, constants.ErrWarBountyNotFound, resp.GetErrorMessage().GetId())
				require.Nil(t, env.match.captured, "接不了的追杀令不能开局")
				return
			}
			gw := env.requireStarted(t, resp)
			require.Equal(t, warStartHookedBountyID, gw.GetBountyId())
			require.Zero(t, gw.GetLeylineId(), "追杀榜直打不采信客户端的灵脉号")
			require.Equal(t, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_BOUNTY_HUNT), gw.GetWarBattleKind())
			require.Equal(t, warStartDefenderG, gw.GetDefenderGuildId())
			require.Equal(t, []uint64{warStartDefender}, env.match.captured.GetDefenderPlayerIds())
		})
	}
}

// 打守旗阵:灵脉号是唯一采信的客户端字段,防守帮取灵脉此刻的主人;客户端塞来的追杀令号不进开战上下文。
func TestWarStartIntegrationGarrisonTrustsOnlyTheLeyline(t *testing.T) {
	env := newWarStartEnv(t)
	env.setLeylineOwner(t, warStartLeylineBaxian, warStartThirdG)
	env.seedBounty(t, env.activeBountyOnDefender(warStartHookedBountyID, warStartZone, 1))

	resp := env.start(t, &pb.StartGuildWarBattleRequest{
		TargetKind: pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_LEYLINE_GARRISON,
		LeylineId:  warStartLeylineBaxian,
		BountyId:   warStartHookedBountyID,
	})
	gw := env.requireStarted(t, resp)
	require.Equal(t, warStartLeylineBaxian, gw.GetLeylineId())
	require.Zero(t, gw.GetBountyId(), "打守旗阵不采信客户端的追杀令号")
	require.Equal(t, warStartThirdG, gw.GetDefenderGuildId(), "防守帮取灵脉此刻的主人")
	require.Equal(t, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_GARRISON_SIEGE), gw.GetWarBattleKind())
	require.Empty(t, env.match.captured.GetDefenderPlayerIds(), "守旗阵没有真人守方")
	// 占领帮没登记守旗阵:不伪造玩家快照,换成该灵脉的守卫副本模板,由 battle 按模板刷镇守使怪物。
	require.Empty(t, env.match.captured.GetAiDefenderSnapshots())
	meta, ok := war.LeylineByID(warStartLeylineBaxian)
	require.True(t, ok)
	require.Equal(t, meta.GuardianBattleConfigID, env.match.captured.GetBattleConfigId())
}

// seedPlayerState 写一名玩家的帮战个人态:挂牌与否、免战与否、连胜(按赢过两个不同的人算)、最近活跃时刻。
func (e *warStartEnv) seedPlayerState(t *testing.T, playerID uint64, openChallenge, peaceMode, streak uint32, updatedMs uint64) {
	t.Helper()
	_, err := e.db.ExecContext(context.Background(),
		"INSERT INTO `guild_war_player_state` (`player_id`,`zone_id`,`open_challenge`,`peace_mode`,`streak_count`,`streak_distinct_count`,`updated_ms`) VALUES (?,?,?,?,?,2,?)",
		playerID, warStartZone, openChallenge, peaceMode, streak, updatedMs)
	require.NoError(t, err)
}

// raiseChallenge 让 playerID 挂着迎战站在普通野外:从面板上隔空点得到他。
func (e *warStartEnv) raiseChallenge(t *testing.T, playerID uint64) {
	t.Helper()
	e.seedPlayerState(t, playerID, 1, 0, 0, e.nowMs)
	e.placePlayer(t, playerID, 0, warStartOffLeylineScene)
}

// 每次开战一个新号:号是 match 判重的持久键,同一个帮两次开战撞了号,后一次就开不了。发不出号不开局。
func TestWarStartIntegrationMintsARequestIDPerStart(t *testing.T) {
	env := newWarStartEnv(t)
	siege := &pb.StartGuildWarBattleRequest{TargetKind: kindSiege, LeylineId: warStartLeylineBaxian}
	env.requireStarted(t, env.start(t, siege))
	first := env.match.captured.GetRequestId()
	env.requireStarted(t, env.start(t, siege))
	require.NotEqual(t, first, env.match.captured.GetRequestId())

	for _, minter := range []IDMinter{nil, &countingMinter{err: errors.New("id issuer is down")}, &countingMinter{id: 0}} {
		env.logic.war.OpIDs = minter
		require.Equal(t, constants.ErrIDGenUnavailable, env.start(t, siege).GetErrorMessage().GetId())
		require.Nil(t, env.match.captured)
	}
}

// 自己正在打时说的是自己,也不带上那一局的号:带了,客户端会把它当成「目标正在打」弹出去观战。
func TestWarStartIntegrationOwnBattleIsNotTheTargets(t *testing.T) {
	env := newWarStartEnv(t)
	require.NoError(t, env.redis.Set(redisslot.BattleLockKey(warStartAttacker), "5001"))
	resp := env.start(t, &pb.StartGuildWarBattleRequest{TargetKind: kindSiege, LeylineId: warStartLeylineBaxian})
	require.Equal(t, uint32(tablepb.MatchError_kMatchInBattle), resp.GetErrorMessage().GetId())
	require.Zero(t, resp.GetOffenderBattleId())
	require.Nil(t, env.match.captured)
}

// 约战直打只打正在约战的那个帮:先打他们挂牌的人,没有就攻他们占着的灵脉,都没有就不开局。
// 第三方帮挂着牌、占着其余灵脉也不去打:那样的一局不计入约战。
func TestWarStartIntegrationFeudDuelOnlyFightsTheOpponent(t *testing.T) {
	env := newWarStartEnv(t)
	env.logic.onlineResolver = NewOnlineStatusResolver(env.rdb)
	for _, leyline := range war.AllLeylines {
		env.setLeylineOwner(t, leyline.ID, warStartThirdG)
	}
	env.raiseChallenge(t, warStartThird)
	writeSession(t, env.redis, warStartThird, plpb.PlayerSessionState_SESSION_STATE_ONLINE)
	duel := &pb.StartGuildWarBattleRequest{TargetKind: kindFeud}
	refused := func(want uint32) {
		t.Helper()
		require.Equal(t, want, env.start(t, duel).GetErrorMessage().GetId())
		require.Nil(t, env.match.captured)
	}

	refused(constants.ErrWarFeudNotFound)
	env.seedActiveFeud(t, 66601, warStartDefenderG, warStartAttackerG, env.nowMs+3_600_000)
	refused(constants.ErrWarTargetOffline)

	env.setLeylineOwner(t, warStartLeylineQinglan, warStartDefenderG)
	gw := env.requireStarted(t, env.start(t, duel))
	require.Equal(t, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_GARRISON_SIEGE), gw.GetWarBattleKind())
	require.Equal(t, warStartLeylineQinglan, gw.GetLeylineId())
	require.Equal(t, warStartDefenderG, gw.GetDefenderGuildId())

	env.raiseChallenge(t, warStartDefender)
	writeSession(t, env.redis, warStartDefender, plpb.PlayerSessionState_SESSION_STATE_ONLINE)
	gw = env.requireStarted(t, env.start(t, duel))
	require.Equal(t, []uint64{warStartDefender}, env.match.captured.GetDefenderPlayerIds())
	require.Equal(t, warStartDefenderG, gw.GetDefenderGuildId())

	_, err := env.db.ExecContext(context.Background(), "UPDATE guild_war_feud SET ends_at_ms = ?", env.nowMs)
	require.NoError(t, err)
	refused(constants.ErrWarFeudNotFound)
}

// 两队人当面开战:双方在同一条分线上的队友一起上。名单连同次序送给 match,也冻结进开战上下文(结算按它认首人)。
// 读不到队伍时不开局:按单人开,等于把对方一队人拆开打。
func TestWarStartIntegrationPartiesFightTogether(t *testing.T) {
	env := newWarStartEnv(t)
	const ourMate, theirMate = uint64(8111), uint64(8112)
	env.seedMember(t, warStartAttackerG, ourMate, constants.RoleMember)
	env.seedMember(t, warStartDefenderG, theirMate, constants.RoleMember)
	attackers, defenders := []uint64{warStartAttacker, ourMate}, []uint64{warStartDefender, theirMate}
	for _, playerID := range append(attackers, defenders...) {
		env.placePlayer(t, playerID, 0, warStartOffLeylineScene)
	}
	env.match.teams = map[uint64]*matchpb.PlayerTeam{
		warStartAttacker: {LeaderId: warStartAttacker, MemberIds: []uint64{ourMate, warStartAttacker}},
		warStartDefender: {LeaderId: theirMate, MemberIds: []uint64{theirMate, warStartDefender}},
	}
	field := &pb.StartGuildWarBattleRequest{
		TargetKind: pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_FIELD_PLAYER, TargetPlayerId: warStartDefender,
	}

	gw := env.requireStarted(t, env.start(t, field))
	require.Equal(t, attackers, env.match.captured.GetAttackerPlayerIds(), "发起人在前")
	require.Equal(t, defenders, env.match.captured.GetDefenderPlayerIds(), "被点的人在前,不管他是不是队长")
	require.Equal(t, attackers, gw.GetAttackerPlayerIds())
	require.Equal(t, defenders, gw.GetDefenderPlayerIds())

	env.match.teamsErr = errors.New("match is down")
	require.Equal(t, constants.ErrWarServiceBusy, env.start(t, field).GetErrorMessage().GetId())
	require.Nil(t, env.match.captured)
}

// 踢馆警报只响给占领帮,一分钟里连开几局也只响一次,旗势是大旗此刻的百分比。
func TestWarStartIntegrationSiegeAlertsTheOwnerOncePerMinute(t *testing.T) {
	env := newWarStartEnv(t)
	env.setLeylineOwner(t, warStartLeylineBaxian, warStartThirdG)
	for range 2 {
		env.requireStarted(t, env.start(t, &pb.StartGuildWarBattleRequest{
			TargetKind: pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_LEYLINE_GARRISON, LeylineId: warStartLeylineBaxian,
		}))
	}
	require.Equal(t, [][]uint64{{warStartThird}}, env.alerts.recipients)
	alert := env.alerts.alerts[0]
	require.Equal(t, pb.GuildWarAlertKind_GUILD_WAR_ALERT_KIND_LEYLINE_UNDER_SIEGE, alert.GetKind())
	require.Equal(t, "war-start-7101", alert.GetAttackerGuildName())
	require.Equal(t, "war-start-7103", alert.GetDefenderGuildName())
	require.Equal(t, war.DefaultLeylineCaptureInitHP*100/war.DefaultLeylineMaxBannerHP, alert.GetBannerHpPercent())
}

// 发追杀令要有过节:他近一天里赢过本帮。好友之间不行,问不到是不是好友也不行。
func TestWarStartIntegrationBountyNeedsAGrievance(t *testing.T) {
	env := newWarStartEnv(t)
	post := func() uint32 {
		resp, err := env.logic.PostGuildWarBounty(clientCtx(warStartAttacker), &pb.PostGuildWarBountyRequest{
			TargetPlayerId: warStartDefender, Tier: pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_NORMAL_SILVER, PublicBoard: true,
		})
		require.NoError(t, err)
		return resp.GetErrorMessage().GetId()
	}
	require.Equal(t, constants.ErrWarBountyInvalidTarget, post(), "他没赢过本帮")

	summary, err := json.Marshal(warBattleSummary{AttackerIDs: []uint64{warStartDefender}, DefenderIDs: []uint64{warStartAttacker}})
	require.NoError(t, err)
	_, err = env.db.ExecContext(context.Background(),
		"INSERT INTO `guild_war_battle` (`battle_id`,`zone_id`,`war_battle_kind`,`attacker_guild_id`,`defender_guild_id`,`outcome`,`summary_payload`,`finished_at_ms`) VALUES (?,?,?,?,?,1,?,?)",
		6001, warStartZone, uint32(pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD), warStartDefenderG, warStartAttackerG, summary, env.nowMs-1000)
	require.NoError(t, err)

	env.friends.resp.AllAreFriends = true
	require.Equal(t, constants.ErrWarBountyInvalidTarget, post(), "好友")
	env.friends.err = errors.New("friend service is down")
	require.Equal(t, constants.ErrWarServiceBusy, post())
	env.friends.err, env.friends.resp.AllAreFriends = nil, false
	require.Zero(t, post())
	require.Equal(t, constants.ErrWarBountyAlreadyActive, post(), "他身上已经挂着一张")
}

// 切回和平免战:打着的时候不行;在主城立刻生效,在别处要等脱战满冷却。
func TestWarStartIntegrationPeaceWaitsOutTheCooldownExceptInTheMainCity(t *testing.T) {
	env := newWarStartEnv(t)
	setPeace := func(on bool) uint32 {
		resp, err := env.logic.SetGuildWarStance(clientCtx(warStartAttacker), &pb.SetGuildWarStanceRequest{SetPeaceMode: proto.Bool(on)})
		require.NoError(t, err)
		return resp.GetErrorMessage().GetId()
	}
	env.placePlayer(t, warStartAttacker, 0, warStartOffLeylineScene)
	require.NoError(t, env.redis.Set(redisslot.BattleLockKey(warStartAttacker), "5001"))
	require.Equal(t, constants.ErrWarPeaceCooldown, setPeace(true), "正在打")
	env.redis.Del(redisslot.BattleLockKey(warStartAttacker))

	require.Zero(t, setPeace(true))
	require.Zero(t, setPeace(false), "开战意随时可以,从此刻起算冷却")
	require.Equal(t, constants.ErrWarPeaceCooldown, setPeace(true))
	env.placePlayer(t, warStartAttacker, war.SafeZoneSceneConfigID, 43001)
	require.Zero(t, setPeace(true), "人在主城")
}

// 刚离帮的人去领分红:映射缓存还指着旧帮,事务里查不到他。要回「你不在帮会」,不是服务器内部错误;缓存顺手改对。
func TestWarStartIntegrationClaimAfterLeavingSaysNotInGuild(t *testing.T) {
	env := newWarStartEnv(t)
	_, err := env.logic.GetGuildWarOverview(clientCtx(warStartAttacker), &pb.GetGuildWarOverviewRequest{}) // 先让映射进缓存
	require.NoError(t, err)
	_, err = env.db.ExecContext(context.Background(), "DELETE FROM guild_member WHERE player_id = ?", warStartAttacker)
	require.NoError(t, err)

	claimed, err := env.logic.ClaimGuildWarDividend(clientCtx(warStartAttacker), &pb.ClaimGuildWarDividendRequest{})
	require.NoError(t, err)
	require.Equal(t, constants.ErrNotInGuild, claimed.GetErrorMessage().GetId())
	guildID, err := env.logic.repo.GetPlayerGuildID(context.Background(), warStartAttacker)
	require.NoError(t, err)
	require.Zero(t, guildID)
}

// 一键开战只找此刻在线的挂牌玩家:最近活跃的那个已经下线(挂牌标记还在),要跳过他打下一个。在线与否读不出来时整笔报错、不开局。
func TestWarStartIntegrationQuickAutoSkipsOfflineChallengers(t *testing.T) {
	env := newWarStartEnv(t)
	env.logic.onlineResolver = NewOnlineStatusResolver(env.rdb)
	env.seedPlayerState(t, warStartThird, 1, 0, 0, env.nowMs)
	env.seedPlayerState(t, warStartDefender, 1, 0, 0, env.nowMs-1000)
	env.placePlayer(t, warStartDefender, 0, warStartOffLeylineScene)
	writeSession(t, env.redis, warStartDefender, plpb.PlayerSessionState_SESSION_STATE_ONLINE)
	quickAuto := &pb.StartGuildWarBattleRequest{TargetKind: pb.GuildWarTargetKind_GUILD_WAR_TARGET_KIND_QUICK_AUTO}

	gw := env.requireStarted(t, env.start(t, quickAuto))
	require.Equal(t, []uint64{warStartDefender}, env.match.captured.GetDefenderPlayerIds())
	require.Equal(t, warStartDefenderG, gw.GetDefenderGuildId())

	require.NoError(t, env.redis.Set(playerSessionKey(warStartThird), "\x08")) // 解不开的会话
	env.match.captured = nil
	_, err := env.logic.StartGuildWarBattle(clientCtx(warStartAttacker), quickAuto)
	require.Error(t, err)
	require.Nil(t, env.match.captured, "不能当成没有活人、改去打守旗阵")
}

// 野外点选:附近每个人各归各的帮、姿态、战斗与追杀令;自己和 0 号不出现,没入帮的人不能打。
func TestWarStartIntegrationInspectReadsEachNearbyPlayer(t *testing.T) {
	env := newWarStartEnv(t)
	const fighting, stranger = uint64(5001), uint64(8999)
	env.seedBounty(t, env.activeBountyOnDefender(warStartHookedBountyID, warStartZone, 1))
	env.seedPlayerState(t, warStartThird, 0, 1, 4, env.nowMs)
	require.NoError(t, env.redis.Set(redisslot.BattleLockKey(warStartThird), fmt.Sprint(fighting)))

	resp, err := env.logic.InspectFieldWarTargets(clientCtx(warStartAttacker),
		&pb.InspectFieldWarTargetsRequest{PlayerIds: []uint64{0, warStartAttacker, warStartDefender, warStartThird, stranger}})
	require.NoError(t, err)
	require.Nil(t, resp.GetErrorMessage())
	require.Len(t, resp.GetTargets(), 3)
	for i, want := range []*pb.FieldWarTargetBrief{
		{PlayerId: warStartDefender, GuildId: warStartDefenderG, GuildName: "war-start-7102", CanAttackNow: true,
			ActiveBountyId: warStartHookedBountyID, ActiveBountyRewardSilver: 5000, ActiveBountyTier: pb.GuildWarBountyTier(1)},
		{PlayerId: warStartThird, GuildId: warStartThirdG, GuildName: "war-start-7103", PeaceMode: true, Streak: 4, InBattle: true, BattleId: fighting},
		{PlayerId: stranger},
	} {
		require.True(t, proto.Equal(want, resp.GetTargets()[i]), "want %v, got %v", want, resp.GetTargets()[i])
	}
}

// 总览整页走一遍:每份名单都取得到、归到对的人和帮上。这套夹具的连接就是业务连接池,语句过不了校验器的话这里会报错。
func TestWarStartIntegrationOverviewFillsEverySection(t *testing.T) {
	env := newWarStartEnv(t)
	env.setLeylineOwner(t, warStartLeylineQinglan, warStartThirdG)
	env.placePlayer(t, warStartDefender, warStartQinglanSceneConf, warStartQinglanSceneInst)
	env.seedBounty(t, env.activeBountyOnDefender(warStartHookedBountyID, warStartZone, 1))
	env.seedPlayerState(t, warStartDefender, 1, 0, 0, env.nowMs)
	env.seedPlayerState(t, warStartThird, 0, 0, 5, env.nowMs)

	resp, err := env.logic.GetGuildWarOverview(clientCtx(warStartAttacker), &pb.GetGuildWarOverviewRequest{})
	require.NoError(t, err)
	require.Nil(t, resp.GetErrorMessage())

	require.Len(t, resp.GetLeylines(), len(war.AllLeylines))
	qinglan := resp.GetLeylines()[warStartLeylineQinglan-1]
	require.Equal(t, "war-start-7103", qinglan.GetOwnerGuildName())
	require.Equal(t, warStartQinglanSceneInst, qinglan.GetRecommendedSceneId())
	require.Empty(t, resp.GetLeylines()[warStartLeylineBaxian-1].GetOwnerGuildName(), "无主灵脉")

	require.Len(t, resp.GetLiveTargets(), 1)
	challenger := resp.GetLiveTargets()[0]
	require.Equal(t, warStartDefender, challenger.GetPlayerId())
	require.Equal(t, "war-start-7102", challenger.GetGuildName())
	require.Equal(t, warStartHookedBountyID, challenger.GetActiveBountyId())
	require.EqualValues(t, 1, challenger.GetPartySize(), "没组队算一人")

	require.Len(t, resp.GetStreakBounties(), 1)
	require.Equal(t, warStartThird, resp.GetStreakBounties()[0].GetPlayerId())
	require.Equal(t, "war-start-7103", resp.GetStreakBounties()[0].GetGuildName())

	require.Len(t, resp.GetBounties(), 1)
	bounty := resp.GetBounties()[0]
	require.Equal(t, "war-start-7102", bounty.GetTargetGuildName())
	require.Equal(t, "war-start-7103", bounty.GetIssuerGuildName())
	require.True(t, bounty.GetTargetOnline())
	require.True(t, bounty.GetCanDirectAttack())
	require.Equal(t, warStartQinglanSceneConf, bounty.GetLastSceneConfigId())
}
