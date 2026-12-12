package svc

// 入场链停下来等待(enter_chain_pause.go):停着的不占池的名额;链被取消、login 停机、停着的链已满时立刻返回。
//
// 停机那条是 2026-12-11 复查出的缺陷:等 scene_manager 放行最长 25 秒,计划停机只给在跑的链 15 秒,
// 等待不理会停机的话,滚动重启时这些链会被强退砍断,玩家既进不了场也收不到失败提示
// (docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md §7.4)。

import (
	"context"
	"testing"
	"time"
)

func newPauseTestService(t *testing.T, poolSize int) *ServiceContext {
	t.Helper()
	pool, err := newEnterChainPool(poolSize)
	if err != nil {
		t.Fatalf("enter chain pool: %v", err)
	}
	t.Cleanup(pool.Release)
	return &ServiceContext{EnterChainPool: pool}
}

// submitPausedChain 起一条链、等它停下来;链的 PauseEnterChain 返回值从返回的通道里取。
func submitPausedChain(t *testing.T, ctx context.Context, service *ServiceContext) <-chan bool {
	t.Helper()
	finished := make(chan bool, 1)
	if !service.SubmitEnterChain(func() { finished <- service.PauseEnterChain(ctx, time.Hour) }) {
		t.Fatal("the chain did not start on an empty pool")
	}
	deadline := time.Now().Add(10 * time.Second)
	for service.pausedEnterChainCount() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the chain never reached its pause")
		}
		time.Sleep(time.Millisecond)
	}
	return finished
}

func TestPauseEnterChainRunsTheFullPause(t *testing.T) {
	service := newPauseTestService(t, 1)
	if !service.PauseEnterChain(context.Background(), time.Millisecond) {
		t.Fatal("an undisturbed pause must report that the chain may go on")
	}
	if paused, capacity := service.pausedEnterChainCount(), service.EnterChainPool.Cap(); paused != 0 || capacity != 1 {
		t.Fatalf("after the pause: paused = %d, pool capacity = %d, want 0 and the configured 1", paused, capacity)
	}
}

// 池只有一个名额,它的主人停着:别的玩家的链照样能启动;醒来之后容量恢复原值。
// 建池时若加回 ants.WithPreAlloc,Tune 不生效,这里会红。
func TestPausedEnterChainLendsItsPoolSlot(t *testing.T) {
	service := newPauseTestService(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := submitPausedChain(t, ctx, service)

	ran := make(chan struct{})
	if !service.SubmitEnterChain(func() { close(ran) }) {
		t.Fatal("a paused chain must not keep another player out of the pool")
	}
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("the second chain was accepted but never ran")
	}

	cancel()
	if <-finished {
		t.Fatal("a canceled chain must not be told to go on")
	}
	if capacity := service.EnterChainPool.Cap(); capacity != 1 {
		t.Fatalf("pool capacity after the pause = %d, want the configured 1", capacity)
	}
}

// 停机开始:停着的链立刻醒来,CloseSource 等它收尾就能往下走,不用等满一小时;之后才停下来的链同样不等。
func TestStoppingLoginWakesPausedEnterChains(t *testing.T) {
	service := newPauseTestService(t, 1)
	finished := submitPausedChain(t, context.Background(), service)

	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := service.CloseSource(stopCtx); err != nil {
		t.Fatalf("CloseSource = %v, want it to return once the woken chain has finished", err)
	}
	if <-finished {
		t.Fatal("a chain woken by the shutdown must not be told to go on")
	}
	if service.PauseEnterChain(context.Background(), time.Minute) {
		t.Fatal("a chain that pauses after the shutdown began must not wait")
	}
}

func TestPauseEnterChainRefusesBeyondTheLimit(t *testing.T) {
	service := newPauseTestService(t, 1)
	service.pausedEnterChains = maxPausedEnterChains
	if service.PauseEnterChain(context.Background(), time.Minute) {
		t.Fatal("over the limit the chain must not wait")
	}
	if paused, capacity := service.pausedEnterChainCount(), service.EnterChainPool.Cap(); paused != maxPausedEnterChains || capacity != 1 {
		t.Fatalf("a refused pause changed the books: paused = %d, pool capacity = %d", paused, capacity)
	}
}
