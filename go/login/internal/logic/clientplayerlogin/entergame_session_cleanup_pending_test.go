package clientplayerloginlogic

// EnterGame 提交会话时撞上「上一条会话的清理还没做完」,等一等再从读开始重做(entergamelogic.go commitEnterGameSession、
// sessionCleanupWaits)。
//
// 来由是 2026-12-10 事故 §6.2:整服重启后,死 gate 上的会话 30 秒租约到期,player_locator 清理它要 1 秒左右
// (通知 Gate、调 SceneManager.LeaveScene),恰好在这 1 秒里登录的玩家被拒、收 3023,要登第二次。
// 这里盯三件事:清理做完就提交,玩家不用再登一次;等待有上限,等不到照旧失败;链被取消时立刻停等。
//
// 借用 entergame_kick_test.go 的 harness,existing 传 nil(没有会话记录 → FirstLogin);停点同样是 Bind 的 node-id 守卫。

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"login/internal/logic/pkg/sessionmanager"
)

// locatorCleanupPending 是 player_locator 对「上一条会话的清理还没做完」的应答(session_cas.go ErrSessionCleanupPending)。
func locatorCleanupPending() error {
	return status.Error(codes.FailedPrecondition, "previous session cleanup is still pending")
}

// useSessionCleanupWaits 把等待换成用例要的值,用例结束时还原。调它的用例都不并行:同包标了 t.Parallel 的用例
// 要等串行用例全部跑完(含这里的还原)才开始。
func useSessionCleanupWaits(t *testing.T, waits ...time.Duration) {
	t.Helper()
	old := sessionCleanupWaits
	sessionCleanupWaits = waits
	t.Cleanup(func() { sessionCleanupWaits = old })
}

// 前两次写入撞上清理、第三次清理已做完:三遍都从读开始、各铸一次代次,最后按首次登录提交。不计「记录变了」的重做。
func TestEnterGame_FirstLoginWaitsOutPreviousSessionCleanup(t *testing.T) {
	useSessionCleanupWaits(t, time.Millisecond, time.Millisecond, time.Millisecond)
	h := newKickHarness(t, nil, kickChainInstance)
	h.locator.setSessionErrs = []error{locatorCleanupPending(), locatorCleanupPending()}
	redoBefore := redoCount(t, "first")

	err := h.apply(context.Background())

	// 会话已提交;随后本链的 Bind 因 gate_node_id = 0 被守卫拒掉(harness 的停点)。
	if err == nil || !strings.Contains(err.Error(), "gate node id is 0") {
		t.Fatalf("apply error = %v, want the chain to commit the session and stop at the Bind node-id guard", err)
	}
	want := []string{"GetSession", "SetSession", "GetSession", "SetSession", "GetSession", "SetSession"}
	if got := h.events.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("event sequence = %v, want %v (wait, then re-read and re-write, until the cleanup is done)", got, want)
	}
	h.locator.mu.Lock()
	generations := make([]uint64, 0, len(h.locator.setSessions))
	for _, req := range h.locator.setSessions {
		generations = append(generations, req.GetSession().GetLoginGeneration())
	}
	h.locator.mu.Unlock()
	for i := 1; i < len(generations); i++ {
		if generations[i] <= generations[i-1] {
			t.Fatalf("login generations across attempts = %v, want strictly increasing (each attempt mints its own)", generations)
		}
	}
	if calls := h.kicker.recorded(); len(calls) != 0 {
		t.Fatalf("kicks = %+v, want none: a first login has no session to replace", calls)
	}
	if got := redoCount(t, "first") - redoBefore; got != 0 {
		t.Fatalf("login_enter_session_commit_redo_total{decision=\"first\"} delta = %v, want 0: waiting for cleanup is not a changed-record redo", got)
	}
}

// 清理一直没做完:等满 sessionCleanupWaits 之后按链失败收尾,错误仍带 ErrSessionCleanupPending;不无限重做。
func TestEnterGame_PreviousSessionCleanupStillPendingFailsAfterBoundedWaits(t *testing.T) {
	useSessionCleanupWaits(t, time.Millisecond, time.Millisecond)
	h := newKickHarness(t, nil, kickChainInstance)
	h.locator.setSessionErr = locatorCleanupPending()

	err := h.apply(context.Background())

	if !errors.Is(err, sessionmanager.ErrSessionCleanupPending) {
		t.Fatalf("apply error = %v, want it to carry ErrSessionCleanupPending after the last wait", err)
	}
	h.locator.mu.Lock()
	reads, writes := h.locator.getSessionCalls, len(h.locator.setSessions)
	h.locator.mu.Unlock()
	if want := len(sessionCleanupWaits) + 1; reads != want || writes != want {
		t.Fatalf("GetSession calls = %d, SetSession calls = %d, want %d each (one attempt, then one more after every wait)", reads, writes, want)
	}
}

// 等待途中链被取消(心跳丢锁、链预算到期):立刻带着 locator 的拒绝返回,不把一分钟的等待坐满,也不再写。
func TestEnterGame_CanceledChainStopsWaitingForPreviousSessionCleanup(t *testing.T) {
	useSessionCleanupWaits(t, time.Minute)
	h := newKickHarness(t, nil, kickChainInstance)
	h.locator.setSessionErr = locatorCleanupPending()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.locator.onSetSession = cancel

	started := time.Now()
	err := h.apply(ctx)

	if !errors.Is(err, sessionmanager.ErrSessionCleanupPending) {
		t.Fatalf("apply error = %v, want the locator's cleanup-pending rejection", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("apply took %v, want it to return as soon as the chain is canceled", elapsed)
	}
	h.locator.mu.Lock()
	writes := len(h.locator.setSessions)
	h.locator.mu.Unlock()
	if writes != 1 {
		t.Fatalf("SetSession calls = %d, want 1: a canceled chain does not redo", writes)
	}
}

// 同时在等的链已到上限(一台 scene 存盘卡住、它上面的玩家一起反复重登时):不等,照旧立刻失败,不占入场链池的 worker。
func TestEnterGame_TooManyChainsWaitingForCleanupFailsFast(t *testing.T) {
	useSessionCleanupWaits(t, time.Minute)
	sessionCleanupWaiters.Store(maxSessionCleanupWaiters)
	t.Cleanup(func() { sessionCleanupWaiters.Store(0) })
	h := newKickHarness(t, nil, kickChainInstance)
	h.locator.setSessionErr = locatorCleanupPending()

	started := time.Now()
	err := h.apply(context.Background())

	if !errors.Is(err, sessionmanager.ErrSessionCleanupPending) {
		t.Fatalf("apply error = %v, want the locator's cleanup-pending rejection", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("apply took %v, want it to fail at once when the waiter cap is reached", elapsed)
	}
	h.locator.mu.Lock()
	writes := len(h.locator.setSessions)
	h.locator.mu.Unlock()
	if writes != 1 {
		t.Fatalf("SetSession calls = %d, want 1: over the cap the chain does not wait or redo", writes)
	}
	if got := sessionCleanupWaiters.Load(); got != maxSessionCleanupWaiters {
		t.Fatalf("waiters = %d, want %d: a refused chain must give its slot back", got, maxSessionCleanupWaiters)
	}
}
