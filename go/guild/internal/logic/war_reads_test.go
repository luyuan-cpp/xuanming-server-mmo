package logic

// 总览、一键开战、追踪与野外点选共用的几份批量 Redis 读:战斗锁、玩家所在场景、推荐分线。
// 读不到必须报错:当成「没在打」「不在线」「在野外」,玩家会照着错的面板去开战。

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"guild/internal/war"
	scenepb "proto/scene"
	smpb "proto/scene_manager"
	"shared/redisslot"
)

func newWarReads(t *testing.T) (*GuildLogic, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	return &GuildLogic{war: &WarDeps{PlayerRedis: rdb, ControlRedis: rdb}}, mr
}

func TestBattleLocksOf(t *testing.T) {
	l, mr := newWarReads(t)
	require.NoError(t, mr.Set(redisslot.BattleLockKey(1), "5001"))
	require.NoError(t, mr.Set(redisslot.BattleLockKey(3), "5003"))

	battles, err := l.battleLocksOf(context.Background(), 1, 2, 3)
	require.NoError(t, err)
	assert.Equal(t, map[uint64]uint64{1: 5001, 3: 5003}, battles)

	mr.SetError("ERR injected")
	_, err = l.battleLocksOf(context.Background(), 1)
	assert.Error(t, err)
}

func TestPlayerScenesOf(t *testing.T) {
	l, mr := newWarReads(t)
	put := func(key string, msg proto.Message) {
		t.Helper()
		raw, err := proto.Marshal(msg)
		require.NoError(t, err)
		require.NoError(t, mr.Set(key, string(raw)))
	}
	leylineMap := war.AllLeylines[1].SceneConfigID
	put(channelDirectoryKey(1, war.SafeZoneSceneConfigID), &scenepb.SceneChannelDirectory{Channels: []*scenepb.SceneChannelInfo{{SceneId: 500, ChannelNo: 1}}})
	put(channelDirectoryKey(1, leylineMap), &scenepb.SceneChannelDirectory{Channels: []*scenepb.SceneChannelInfo{{SceneId: 600, ChannelNo: 1}, {SceneId: 601, ChannelNo: 2}}})
	put(channelDirectoryKey(2, leylineMap), &scenepb.SceneChannelDirectory{Channels: []*scenepb.SceneChannelInfo{{SceneId: 700, ChannelNo: 7}}})
	put(redisslot.LocationKey(1), &smpb.PlayerLocation{SceneId: 601, ZoneId: 1})
	put(redisslot.LocationKey(2), &smpb.PlayerLocation{SceneId: 500}) // 没带区号,按问的那个区算
	put(redisslot.LocationKey(3), &smpb.PlayerLocation{SceneId: 999, ZoneId: 1})
	put(redisslot.LocationKey(4), &smpb.PlayerLocation{SceneId: 700, ZoneId: 2})

	scenes, err := l.playerScenesOf(context.Background(), 1, 1, 2, 3, 4, 5)
	require.NoError(t, err)
	assert.Equal(t, map[uint64]playerScene{
		1: {ZoneID: 1, SceneID: 601, ConfigID: leylineMap, ChannelNo: 2},
		2: {ZoneID: 1, SceneID: 500, ConfigID: war.SafeZoneSceneConfigID, ChannelNo: 1},
		3: {ZoneID: 1, SceneID: 999},
		4: {ZoneID: 2, SceneID: 700, ConfigID: leylineMap, ChannelNo: 7},
	}, scenes, "5 号不在线")

	require.NoError(t, mr.Set(channelDirectoryKey(1, war.SafeZoneSceneConfigID), "\x08"))
	_, err = l.playerScenesOf(context.Background(), 1, 2)
	assert.Error(t, err, "主城的目录解不开时,不能把站在主城里的人当成在野外")

	mr.SetError("ERR injected")
	_, err = l.playerScenesOf(context.Background(), 1, 1)
	assert.Error(t, err)
}

// 键由 scene_manager 写、帮会读,两边各拼各的:样子对不上就一张目录也读不到。那边的同款断言在 scene_keys_contract_test.go。
func TestChannelDirectoryKeyMatchesSceneManager(t *testing.T) {
	assert.Equal(t, "world_channel_directory:{ctl:1}:2", channelDirectoryKey(1, 2))
}

func TestRecommendedChannel(t *testing.T) {
	full := &scenepb.SceneChannelInfo{SceneId: 1, ChannelNo: 1, State: scenepb.SceneChannelState_SCENE_CHANNEL_STATE_FULL}
	busy := &scenepb.SceneChannelInfo{SceneId: 2, ChannelNo: 2, State: scenepb.SceneChannelState_SCENE_CHANNEL_STATE_BUSY}
	for _, tc := range []struct {
		name     string
		channels []*scenepb.SceneChannelInfo
		sceneID  uint64
	}{
		{"跳过爆满的线", []*scenepb.SceneChannelInfo{full, busy}, 2},
		{"全都爆满就取第一条", []*scenepb.SceneChannelInfo{full}, 1},
		{"没有线", nil, 0},
	} {
		sceneID, channelNo := recommendedChannel(&scenepb.SceneChannelDirectory{Channels: tc.channels})
		assert.Equal(t, tc.sceneID, sceneID, tc.name)
		assert.EqualValues(t, tc.sceneID, channelNo, tc.name)
	}
	sceneID, _ := recommendedChannel(nil)
	assert.Zero(t, sceneID, "目录没发布")
}
