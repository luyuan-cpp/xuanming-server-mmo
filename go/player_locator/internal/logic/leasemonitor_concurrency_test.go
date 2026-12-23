package logic

// 到期清理的并发处理与叫醒合批(docs/design/location-release-binding.md §19.9)。

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"

	common "proto/common/base"
	smpb "proto/scene_manager"
	"shared/redisslot"
)

// gatedLeaveClient 的 LeaveScene 先报到、再等放行:能同时等到几个报到,就有几条 claim 在同时处理。
type gatedLeaveClient struct {
	*fakeSceneManagerClient
	arrived chan struct{}
	release chan struct{}
}

func (g *gatedLeaveClient) LeaveScene(ctx context.Context, in *smpb.LeaveSceneRequest, opts ...grpc.CallOption) (*common.Empty, error) {
	g.arrived <- struct{}{}
	<-g.release
	return g.fakeSceneManagerClient.LeaveScene(ctx, in, opts...)
}

// 同一批到期的清理同时进行:一名玩家卡在下游时,别人的清理照常往下走。以前逐条处理,第二个人的 LeaveScene 要等第一个人的应答。
func TestLeaseMonitor_HandlesClaimsConcurrently(t *testing.T) {
	sc, mr, fake := scanTestSetup(t)
	pids := []uint64{21031, 21032, 21033}
	gated := &gatedLeaveClient{fakeSceneManagerClient: fake, arrived: make(chan struct{}, len(pids)), release: make(chan struct{})}
	releaseAll := sync.OnceFunc(func() { close(gated.release) })
	defer releaseAll()
	sc.SceneManagerClient = gated
	var owned fixedSlots
	for _, pid := range pids {
		scanTestDisconnect(t, sc, pid)
		owned = append(owned, redisslot.PlayerSlot(pid))
	}
	slices.Sort(owned)
	// ScanRound 与拍长相同:一拍探测完持有的全部 slot。
	m := scanTestMonitor(sc, owned, LeaseMonitorParams{PollInterval: time.Second, ScanRound: time.Second}, time.Now().Add(5*time.Second))

	ticked := make(chan struct{})
	go func() {
		defer close(ticked)
		m.tick(context.Background())
	}()
	for i := range pids {
		select {
		case <-gated.arrived:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d cleanups reached LeaveScene while the first one was still waiting for its reply", i, len(pids))
		}
	}
	releaseAll()
	select {
	case <-ticked:
	case <-time.After(5 * time.Second):
		t.Fatal("the tick did not return after every LeaveScene was answered")
	}

	assert.Len(t, fake.leaveCalls(), len(pids))
	assert.Empty(t, leaseMembers(t, mr))
	for _, pid := range pids {
		assert.False(t, mr.Exists(leaseKeysForPlayer(pid).processing), "一拍返回时这一批都已 ack")
	}
}

// 叫醒的 slot 里到期的人比一批的认领名额多时,也要全部处理完:叫醒已经从通道里取出来了,漏掉的没有人再提醒。
func TestLeaseMonitor_WokenSlotsAreProcessedPastTheBatchBudget(t *testing.T) {
	sc, mr, fake := scanTestSetup(t)
	crowded := pidsInSameSlot(21041, 3)
	crowdedSlot := redisslot.PlayerSlot(crowded[0])
	other := uint64(21042)
	for redisslot.PlayerSlot(other) == crowdedSlot {
		other++
	}
	for _, pid := range append(slices.Clone(crowded), other) {
		scanTestDisconnect(t, sc, pid)
	}
	m := scanTestMonitor(sc, fixedSlots(nil), LeaseMonitorParams{BatchSize: 2}, time.Now().Add(5*time.Second))

	m.processWokenSlots(context.Background(), []uint16{crowdedSlot, redisslot.PlayerSlot(other)})

	assert.Len(t, fake.leaveCalls(), 4, "名额是 2,同一个 slot 里的第 3 个人和排在后面的 slot 都不能漏")
	assert.Empty(t, leaseMembers(t, mr))
}

// 叫醒积压时一次取完排着队的,至多一批;超出一批的留给下一次。
func TestLeaseMonitor_WokenSlotsDrainUpToABatch(t *testing.T) {
	sc, _, _ := scanTestSetup(t)
	sc.LeaseCleanupWake = make(chan uint16, 3)
	for _, slot := range []uint16{2, 3, 4} {
		sc.LeaseCleanupWake <- slot
	}
	m := newLeaseMonitor(sc, fixedSlots(nil), LeaseMonitorParams{BatchSize: 3})

	assert.Equal(t, []uint16{1, 2, 3}, m.wokenSlots(1))
	assert.Equal(t, []uint16{5, 4}, m.wokenSlots(5))
	assert.Equal(t, []uint16{6}, m.wokenSlots(6), "没有排队的就只处理这一个")
}
