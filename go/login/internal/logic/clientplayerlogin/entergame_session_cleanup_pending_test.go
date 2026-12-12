package clientplayerloginlogic

// EnterGame 提交会话时撞上「上一条会话的清理还没做完」,等一等再从读开始重做(entergamelogic.go commitEnterGameSession)。
// 等待的预算与节奏与进场那一步合用一份(enter_scene_retry.go enterGameWaitBudget),它们的用例在 enter_scene_retry_test.go。
//
// 来由是 2026-12-10 事故 §6.2:整服重启后,死 gate 上的会话 30 秒租约到期,player_locator 清理它要 1 秒左右
// (通知 Gate、调 SceneManager.LeaveScene),恰好在这 1 秒里登录的玩家被拒、收 3023,要登第二次。
// 这里盯四件事:清理做完就提交,玩家不用再登一次;等待有上限,等不到照旧失败;链被取消或 login 停机时立刻停等
// (同时在等的链数上限与让出池名额在 svc/enter_chain_pause_test.go);等待期间连接断开就收尾,不占着玩家锁等到底。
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

	"login/internal/logic/pkg/sessionfence"
	"login/internal/logic/pkg/sessionmanager"
)

// locatorCleanupPending 是 player_locator 对「上一条会话的清理还没做完」的应答(session_cas.go ErrSessionCleanupPending)。
func locatorCleanupPending() error {
	return status.Error(codes.FailedPrecondition, "previous session cleanup is still pending")
}

// 前两次写入撞上清理、第三次清理已做完:三遍都从读开始、各铸一次代次,最后按首次登录提交。不计「记录变了」的重做。
func TestEnterGame_FirstLoginWaitsOutPreviousSessionCleanup(t *testing.T) {
	useEnterGameWaitTiming(t, time.Minute, time.Millisecond, time.Millisecond)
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

// 清理一直没做完:等待预算用完之后按链失败收尾,错误仍带 ErrSessionCleanupPending;不无限重做。
func TestEnterGame_PreviousSessionCleanupStillPendingFailsAfterTheWaitBudget(t *testing.T) {
	useEnterGameWaitTiming(t, 200*time.Millisecond, time.Millisecond, 5*time.Millisecond)
	h := newKickHarness(t, nil, kickChainInstance)
	h.locator.setSessionErr = locatorCleanupPending()

	started := time.Now()
	err := h.apply(context.Background())

	if !errors.Is(err, sessionmanager.ErrSessionCleanupPending) {
		t.Fatalf("apply error = %v, want it to carry ErrSessionCleanupPending after the last wait", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("apply took %v, want it to stop at the wait budget", elapsed)
	}
	h.locator.mu.Lock()
	reads, writes := h.locator.getSessionCalls, len(h.locator.setSessions)
	h.locator.mu.Unlock()
	// 每次至少等半毫秒(标称 1 毫秒,最多随机缩短一半),200 毫秒的预算最多容得下 400 次重做。
	if reads != writes || writes < 2 || writes > 401 {
		t.Fatalf("GetSession calls = %d, SetSession calls = %d, want them equal, with at least one redo and no more than the budget allows", reads, writes)
	}
}

// 等待途中连接断开(Disconnect 关闭了栅栏):下一遍重做之前的复查拦下,链就此收尾放锁,玩家换一条连接重登时不用等它。
// 这时还什么都没提交,不补挂断线租约。
func TestEnterGame_DisconnectDuringTheCleanupWaitEndsTheChain(t *testing.T) {
	useEnterGameWaitTiming(t, time.Minute, time.Millisecond, time.Millisecond)
	h := newKickHarness(t, nil, kickChainInstance)
	h.locator.setSessionErr = locatorCleanupPending()
	h.locator.onSetSession = func() {
		if _, err := sessionfence.Close(context.Background(), h.rdb, h.state.fenceKey, time.Minute); err != nil {
			t.Errorf("close the session fence: %v", err)
		}
	}

	err := h.apply(context.Background())

	if err == nil || !strings.Contains(err.Error(), "session fence closed before redoing the session commit") {
		t.Fatalf("apply error = %v, want the fence recheck before the redo to stop the chain", err)
	}
	h.locator.mu.Lock()
	writes, leases := len(h.locator.setSessions), len(h.locator.disconnecting)
	h.locator.mu.Unlock()
	if writes != 1 || leases != 0 {
		t.Fatalf("SetSession calls = %d, SetDisconnecting calls = %d, want 1 and 0: no redo after the connection closed, nothing committed to undo", writes, leases)
	}
}

// 等待途中链被取消(心跳丢锁、链预算到期):立刻带着 locator 的拒绝返回,不把一分钟的等待坐满,也不再写。
func TestEnterGame_CanceledChainStopsWaitingForPreviousSessionCleanup(t *testing.T) {
	useEnterGameWaitTiming(t, time.Hour, time.Minute, time.Minute)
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

// 提交被拒时 login 已经开始停机(滚动重启):不等,立刻带着 locator 的拒绝返回,玩家马上收到失败提示去重进,
// 而不是等着等着被强退砍断、什么提示都没有。
func TestEnterGame_StoppingLoginDoesNotWaitForPreviousSessionCleanup(t *testing.T) {
	useEnterGameWaitTiming(t, time.Hour, time.Minute, time.Minute)
	h := newKickHarness(t, nil, kickChainInstance)
	h.locator.setSessionErr = locatorCleanupPending()
	h.locator.onSetSession = func() {
		if err := h.l.svcCtx.CloseSource(context.Background()); err != nil {
			t.Errorf("begin the shutdown: %v", err)
		}
	}

	started := time.Now()
	err := h.apply(context.Background())

	if !errors.Is(err, sessionmanager.ErrSessionCleanupPending) {
		t.Fatalf("apply error = %v, want the locator's cleanup-pending rejection", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("apply took %v, want it to end at once when login is stopping", elapsed)
	}
	h.locator.mu.Lock()
	writes := len(h.locator.setSessions)
	h.locator.mu.Unlock()
	if writes != 1 {
		t.Fatalf("SetSession calls = %d, want 1: a stopping login does not wait or redo", writes)
	}
}
