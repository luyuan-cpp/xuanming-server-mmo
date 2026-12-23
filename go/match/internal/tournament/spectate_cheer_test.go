package tournament

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shared/clusterredis"

	"github.com/alicebob/miniredis/v2"
	redv9 "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newCheerRedis(t *testing.T, mr *miniredis.Miniredis) redv9.UniversalClient {
	t.Helper()
	// 客户端带 match 私有集群的键守卫(与生产同一个构造器):键形不对或跨槽,用例当场报错。
	client, err := clusterredis.New(clusterredis.Config{Addrs: []string{mr.Addr()}, PoolSizePerNode: 8}, clusterredis.MatchPrivateKeys)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func cheerTestNames(_ context.Context, _ []uint64) map[uint64]string {
	return map[uint64]string{1001: "青云子"}
}

// newCheerReplicas 起一个 miniredis 和两个连着它的喝彩入口,模拟两个 match 副本。
func newCheerReplicas(t *testing.T) (mr *miniredis.Miniredis, replicaA, replicaB *SpectateCheerHub) {
	t.Helper()
	mr = miniredis.RunT(t)
	return mr, NewSpectateCheerHub(newCheerRedis(t, mr), cheerTestNames), NewSpectateCheerHub(newCheerRedis(t, mr), cheerTestNames)
}

// 人气、冷却与近期队列由各副本共用:在 A 上喝彩,B 上立刻看得到,换到 B 上也躲不开冷却。
func TestSpectateCheerIsSharedAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	mr, replicaA, replicaB := newCheerReplicas(t)
	const battleID uint64 = 777001

	room, until, err := replicaA.Send(ctx, battleID, 1001, 3, 0, 10000)
	require.NoError(t, err)
	require.NotNil(t, room)
	require.Equal(t, uint64(1), room.CountA)
	require.Zero(t, room.CountB)
	require.Equal(t, uint64(10000)+SpectateCheerCooldownMs, until)
	require.Len(t, room.Recent, 1)
	require.Equal(t, uint64(1), room.Recent[0].Seq)
	require.Equal(t, uint32(3), room.Recent[0].PhraseId)
	require.Equal(t, "青云子", room.Recent[0].SenderName)

	room, until, err = replicaB.Send(ctx, battleID, 1001, 6, 0, 12000)
	require.NoError(t, err)
	require.Nil(t, room, "冷却跟人走,换副本不清零")
	require.Equal(t, uint64(10000)+SpectateCheerCooldownMs, until)

	room, _, err = replicaB.Send(ctx, battleID, 1002, 6, 1, 13000)
	require.NoError(t, err)
	require.NotNil(t, room)
	require.Equal(t, uint64(1), room.CountA, "冷却里的喝彩不计人气")
	require.Equal(t, uint64(1), room.CountB)
	require.Len(t, room.Recent, 2, "发送后连同上次拉取之后别人发的一起返回,客户端按 seq 去重")
	require.Empty(t, room.Recent[1].SenderName, "缺名字下发空串,占位由客户端显示")

	room, err = replicaA.Room(ctx, battleID)
	require.NoError(t, err)
	require.Equal(t, uint64(1), room.CountB)
	require.Len(t, room.After(1), 1, "只返回 seq > 1 的")
	require.Equal(t, uint64(2), room.After(1)[0].Seq)
	require.Empty(t, room.After(2))
	cooldown, err := replicaA.Cooldown(ctx, battleID, 1002)
	require.NoError(t, err)
	require.Equal(t, uint64(13000)+SpectateCheerCooldownMs, cooldown)
	cooldown, err = replicaA.Cooldown(ctx, battleID, 1003)
	require.NoError(t, err)
	require.Zero(t, cooldown)

	mr.FastForward(time.Duration(SpectateCheerCooldownMs) * time.Millisecond)
	room, _, err = replicaB.Send(ctx, battleID, 1001, 6, 0, 15000)
	require.NoError(t, err)
	require.NotNil(t, room, "满 5 秒可以再喝彩")

	other, err := replicaA.Room(ctx, battleID+1)
	require.NoError(t, err)
	require.Zero(t, other.CountA+other.CountB, "各场互不影响")
	require.Empty(t, other.Recent)
}

// 同时喝彩的人攒成一批写:条数一条不少,近期队列最多留 32 条、序号连着,首次拉取只给最近 12 条;一场两小时没人喝彩,键自己过期。
func TestSpectateCheerBatchesConcurrentSends(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	var batches atomic.Int32
	hub := NewSpectateCheerHub(newCheerRedis(t, mr), func(context.Context, []uint64) map[uint64]string {
		batches.Add(1)
		return nil
	})
	const battleID uint64 = 777002
	const sent = spectateCheerRingLimit + 8

	var wg sync.WaitGroup
	errs := make([]error, sent)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, errs[i] = hub.Send(ctx, battleID, uint64(i+1), 1, uint32(i%2), 10000)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.Less(t, int(batches.Load()), sent, "concurrent cheers must share writes instead of writing one by one")

	room, err := hub.Room(ctx, battleID)
	require.NoError(t, err)
	require.Equal(t, uint64(sent/2), room.CountA)
	require.Equal(t, uint64(sent/2), room.CountB)
	require.Len(t, room.Recent, spectateCheerRingLimit)
	for i, item := range room.Recent {
		require.Equal(t, room.Recent[0].Seq+uint64(i), item.Seq)
	}
	require.Len(t, room.After(0), spectateCheerInitialReturn)
	require.Equal(t, room.Recent[spectateCheerRingLimit-1], room.After(0)[spectateCheerInitialReturn-1])
	require.Len(t, room.After(room.Recent[0].Seq), spectateCheerRingLimit-1)

	mr.FastForward(spectateCheerIdleTTL)
	require.Empty(t, mr.Keys())
}

// Redis 不可用时报错,不能回一份人气归零的近况;占住冷却之后那一批才写失败的,等着它的人同样得到错误。
func TestSpectateCheerReportsRedisFailure(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	hub := NewSpectateCheerHub(newCheerRedis(t, mr), func(context.Context, []uint64) map[uint64]string {
		mr.SetError("write refused")
		return nil
	})
	room, _, err := hub.Send(ctx, 777003, 1001, 3, 0, 10000)
	require.Error(t, err)
	require.Nil(t, room)
	_, _, err = hub.Send(ctx, 777003, 1002, 3, 0, 10000)
	require.Error(t, err)
	_, err = hub.Room(ctx, 777003)
	require.Error(t, err)
}

func TestSpectateCheerWhitelist(t *testing.T) {
	require.False(t, IsValidSpectateCheerPhrase(0))
	require.True(t, IsValidSpectateCheerPhrase(1))
	require.True(t, IsValidSpectateCheerPhrase(6))
	require.False(t, IsValidSpectateCheerPhrase(7))
	require.True(t, IsValidSpectateCheerSide(0))
	require.True(t, IsValidSpectateCheerSide(1))
	require.False(t, IsValidSpectateCheerSide(2))
}

// 缺名字时服务端不拼兜底名:喝彩下发空串,占位文字由客户端本地化显示。
func TestSanitizeCheerSenderName(t *testing.T) {
	require.Empty(t, sanitizeCheerSenderName("  "))
	require.Equal(t, "青风", sanitizeCheerSenderName(" 青风 "))
	require.Equal(t, strings.Repeat("剑", maxSenderNameRunes), sanitizeCheerSenderName(strings.Repeat("剑", maxSenderNameRunes+3)))
}
