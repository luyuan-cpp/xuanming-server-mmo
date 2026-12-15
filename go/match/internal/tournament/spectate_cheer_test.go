package tournament

import (
	"context"
	"strings"
	"testing"
	"time"

	"shared/clusterredis"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

// newCheerReplicas 起一个 miniredis 和两个连着它的喝彩入口,模拟两个 match 副本。
// 客户端带 match 私有集群的键守卫(与生产同一个构造器):键形不对或跨槽,用例当场报错。
func newCheerReplicas(t *testing.T) (mr *miniredis.Miniredis, replicaA, replicaB *SpectateCheerHub) {
	t.Helper()
	mr = miniredis.RunT(t)
	connect := func() *SpectateCheerHub {
		client, err := clusterredis.New(clusterredis.Config{Addrs: []string{mr.Addr()}, PoolSizePerNode: 2}, clusterredis.MatchPrivateKeys)
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		return NewSpectateCheerHub(client)
	}
	return mr, connect(), connect()
}

// 人气、冷却与近期队列由各副本共用:在 A 上喝彩,B 上立刻看得到,换到 B 上也躲不开冷却。
func TestSpectateCheerIsSharedAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	mr, replicaA, replicaB := newCheerReplicas(t)
	const battleID uint64 = 777001

	snap, cooldownHit, err := replicaA.Send(ctx, battleID, 1001, "青云子", 3, 0, 10000)
	require.NoError(t, err)
	require.False(t, cooldownHit)
	require.Equal(t, uint64(1), snap.CountA)
	require.Equal(t, uint64(0), snap.CountB)
	require.Equal(t, uint64(10000)+SpectateCheerCooldownMs, snap.CooldownUntilMs)
	require.Len(t, snap.RecentCheers, 1)
	require.Equal(t, uint64(1), snap.RecentCheers[0].Seq)
	require.Equal(t, uint32(3), snap.RecentCheers[0].PhraseId)
	require.Equal(t, "青云子", snap.RecentCheers[0].SenderName)

	snap, cooldownHit, err = replicaB.Send(ctx, battleID, 1001, "青云子", 6, 0, 12000)
	require.NoError(t, err)
	require.True(t, cooldownHit, "冷却跟人走,换副本不清零")
	require.Equal(t, uint64(1), snap.CountA, "冷却里的喝彩不计人气")
	require.Equal(t, uint64(10000)+SpectateCheerCooldownMs, snap.CooldownUntilMs)

	snap, cooldownHit, err = replicaB.Send(ctx, battleID, 1002, "", 6, 1, 13000)
	require.NoError(t, err)
	require.False(t, cooldownHit)
	require.Equal(t, uint64(1), snap.CountA)
	require.Equal(t, uint64(1), snap.CountB)
	require.Len(t, snap.RecentCheers, 2, "发送后连同上次拉取之后别人发的一起返回,客户端按 seq 去重")
	require.Empty(t, snap.RecentCheers[1].SenderName, "缺名字下发空串,占位由客户端显示")

	delta, err := replicaA.Snapshot(ctx, battleID, 1001, 1, 14000)
	require.NoError(t, err)
	require.Equal(t, uint64(1), delta.CountB)
	require.Len(t, delta.RecentCheers, 1, "只返回 seq > 1 的")
	require.Equal(t, uint64(2), delta.RecentCheers[0].Seq)

	mr.FastForward(time.Duration(SpectateCheerCooldownMs) * time.Millisecond)
	_, cooldownHit, err = replicaB.Send(ctx, battleID, 1001, "青云子", 6, 0, 15000)
	require.NoError(t, err)
	require.False(t, cooldownHit, "满 5 秒可以再喝彩")

	other, err := replicaA.Snapshot(ctx, battleID+1, 1001, 0, 15000)
	require.NoError(t, err)
	require.Zero(t, other.CountA+other.CountB, "各场互不影响")
	require.Empty(t, other.RecentCheers)
}

// 近期队列最多留 32 条,首次拉取只给最近 12 条;一场两小时没人喝彩,键自己过期。
func TestSpectateCheerRecentQueueIsBoundedAndExpires(t *testing.T) {
	ctx := context.Background()
	mr, hub, _ := newCheerReplicas(t)
	const battleID uint64 = 777002
	const sent = spectateCheerRingLimit + 8

	for player := uint64(1); player <= sent; player++ {
		_, cooldownHit, err := hub.Send(ctx, battleID, player, "道友", 1, 0, 10000)
		require.NoError(t, err)
		require.False(t, cooldownHit)
	}
	first, err := hub.Snapshot(ctx, battleID, 0, 0, 10000)
	require.NoError(t, err)
	require.Equal(t, uint64(sent), first.CountA)
	require.Len(t, first.RecentCheers, spectateCheerInitialReturn)
	require.Equal(t, uint64(sent), first.RecentCheers[spectateCheerInitialReturn-1].Seq)
	later, err := hub.Snapshot(ctx, battleID, 0, 1, 10000)
	require.NoError(t, err)
	require.Len(t, later.RecentCheers, spectateCheerRingLimit)

	mr.FastForward(spectateCheerIdleTTL)
	require.Empty(t, mr.Keys())
}

// Redis 不可用时报错,不能回一份人气归零的快照。
func TestSpectateCheerReportsRedisFailure(t *testing.T) {
	mr, hub, _ := newCheerReplicas(t)
	mr.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err := hub.Send(ctx, 777003, 1001, "青云子", 3, 0, 10000)
	require.Error(t, err)
	_, err = hub.Snapshot(ctx, 777003, 1001, 0, 10000)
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
