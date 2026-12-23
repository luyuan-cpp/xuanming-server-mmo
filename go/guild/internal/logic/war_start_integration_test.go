//go:build integration

package logic

// 帮战开战入口 StartGuildWarBattle 走完整请求路径的回归用例(r2-gw#1,第 4 轮单 §7.1「剩余与取舍」第 1 条):
// 真 MySQL(帮会、灵脉、追杀令表)+ miniredis(玩家位置与分线目录)+ 抓包的 match 替身。
//
// 断言只看冻结进 match 开战请求的 GuildWar 上下文:结算按它动哪座灵脉的旗、结哪张追杀令,它就是 r2-gw#1 的落点。
// 纯函数 clientWarTargetHints 的表格用例在 war_logic_test.go;这里钉的是各分支怎么用它 ——
//   - 野外直打按目标所在场景推灵脉,非灵脉野外清零(客户端给的灵脉号不采信);
//   - 直打活人不采信客户端的灵脉号与追杀令号,追杀令只由服务端按目标自动挂钩,且过 BountyHuntable(同区、ACTIVE、全区榜或本帮发的单);
//   - 追杀榜直打只采信追杀令号,同样过 BountyHuntable,不合格的单整笔拒绝、不开局;
//   - 打守旗阵只采信灵脉号,防守帮取灵脉此刻的主人。
//
// 运行:`go test -tags integration ./internal/logic -run TestWarStartIntegration -count=1 -v`,设 GUILD_TEST_MYSQL_DSN。
// 库的用法与 economy_flow_integration_test.go 文件头一致:只借 DSN 的账号,每个用例自建一次性库、结束 DROP;DSN 为空时 Skip。

import (
	"context"
	"database/sql"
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
	pb "proto/guild"
	scenepb "proto/scene"
	smpb "proto/scene_manager"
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
	warStartClientRequestID  uint64 = 31001
	warStartOffLeylineScene  uint64 = 41001
	warStartQinglanSceneInst uint64 = 42001
	warStartBountyLifetimeMs uint64 = 24 * 3600 * 1000
)

type warStartEnv struct {
	db    *sql.DB
	rdb   *goredis.Client
	match *stubMatchInternalForWar
	logic *GuildLogic
	nowMs uint64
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
	match := &stubMatchInternalForWar{}
	l := NewGuildLogic(repo, nil, nil, &fakeHomeZones{zone: warStartZone},
		WithWar(WarDeps{
			Repo:         warRepo,
			OpIDs:        minter,
			Match:        match,
			PlayerRedis:  rdb,
			ControlRedis: rdb,
			Now:          func() time.Time { return now },
		}))

	env := &warStartEnv{db: db, rdb: rdb, match: match, logic: l, nowMs: nowMs}
	env.seedGuild(t, warStartAttackerG, warStartAttacker)
	env.seedGuild(t, warStartDefenderG, warStartDefender)
	env.seedGuild(t, warStartThirdG, warStartThird)
	require.NoError(t, warRepo.EnsureZoneLeylines(context.Background(), warStartZone, nowMs))
	return env
}

// seedGuild 直接写 MySQL:1 级帮会、只有帮主一人(写法同 economyFlowEnv.seedGuild)。
func (e *warStartEnv) seedGuild(t *testing.T, guildID, leaderID uint64) {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("war-start-%d", guildID)
	_, err := e.db.ExecContext(ctx, `INSERT INTO guild
		(guild_id, name, name_norm, leader_id, level, announcement, create_time_ms, max_members, zone_id, score, funds)
		VALUES (?, ?, ?, ?, ?, '', 1, 30, ?, 0, 0)`,
		guildID, name, name, leaderID, constants.DefaultInitLevel, warStartZone)
	require.NoError(t, err)
	_, err = e.db.ExecContext(ctx, `INSERT INTO guild_member
		(guild_id, player_id, role, join_time_ms, last_active_ms, contribution_total, contribution_balance)
		VALUES (?, ?, ?, 1, 1, 0, 0)`, guildID, leaderID, constants.RoleLeader)
	require.NoError(t, err)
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
// 为 0 时不登记 —— resolvePlayerScene 只对照 warSceneConfigIDs(安全区主城与三座灵脉图)的目录,查不到就是「在线、地图未知」,即非灵脉、非安全区的野外。
// 目录键的拼法照抄 war_logic.go 的 resolvePlayerScene(那边改了这里要跟)。
func (e *warStartEnv) placePlayer(t *testing.T, playerID uint64, sceneConfigID uint32, sceneID uint64) {
	t.Helper()
	ctx := context.Background()
	loc, err := proto.Marshal(&smpb.PlayerLocation{SceneId: sceneID, ZoneId: warStartZone})
	require.NoError(t, err)
	require.NoError(t, e.rdb.Set(ctx, redisslot.LocationKey(playerID), loc, 0).Err())
	if sceneConfigID == 0 {
		return
	}
	dirKey := fmt.Sprintf("world_channel_directory:%s:%d",
		redisslot.ZoneControlTag(redisslot.ControlFamilySceneControl, warStartZone), sceneConfigID)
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
	req.ClientRequestId = warStartClientRequestID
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
			// 追杀榜直打要求目标在线且不在安全区:放在非灵脉野外。
			env.placePlayer(t, warStartDefender, 0, warStartOffLeylineScene)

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
