package clientplayerloginlogic

// EnterGame 走短线重连时,记录在本链读它之后已经不是那条断线会话:player_locator 回 ABORTED,本链从读开始重做
// (entergamelogic.go commitEnterGameSession;locator 一侧见 go/player_locator/internal/logic/reconnectlogic.go)。
//
// 来由:30 秒断线租约恰好在本链的 GetSession 与 Reconnect 之间到期,清理把会话删了。2026-12-11 之前 locator 用应答里的
// success=false 回绝,login 分不出能不能重做,整条链失败、给客户端推 3023,玩家要再登一次
// (docs/design/location-release-binding.md §19.5)。
// 这里盯三件事:该重做的重做,并接上清理屏障的等待,玩家一次进场就成功;重做有上限;重连链自己被拒(应答里的回绝)不重做。
//
// 借用 entergame_kick_test.go 的 harness;「提交成功」的停点同样是 Bind 的 node-id 守卫。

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

// locatorReconnectAborted 是 player_locator 对「记录已不是那条断线会话」的应答(reconnectlogic.go 的 sessionChangedError)。
func locatorReconnectAborted() error {
	return status.Error(codes.Aborted, "reconnect rejected for player 7101: no session record")
}

// 断线租约在读与 Reconnect 之间到期:重读时记录已被清理删掉,改按首次登录写;清理还没 ack,等一轮之后提交。
// 全程一条链,不给客户端推 3023。
func TestEnterGame_ShortReconnectInterruptedByLeaseExpiryRedoesAsFirstLoginAfterCleanup(t *testing.T) {
	useEnterGameWaitTiming(t, time.Minute, time.Millisecond, time.Millisecond)
	disconnecting := kickDisconnectingRecord(kickExistingRecord(kickOldSessionID, kickOldInstance))
	h := newKickHarness(t, disconnecting, kickChainInstance)
	h.locator.getSessionReplies = []kickGetSessionReply{{session: disconnecting}, {}} // 第二遍起读不到记录
	h.locator.reconnectErrs = []error{locatorReconnectAborted()}
	h.locator.setSessionErrs = []error{locatorCleanupPending()} // 第一次首登写入撞上清理屏障,第二次放行
	redoBefore := redoCount(t, "reconnect")

	err := h.apply(context.Background())

	// 会话已按首次登录提交;随后本链的 Bind 因 gate_node_id = 0 被守卫拒掉(harness 的停点)。
	if err == nil || !strings.Contains(err.Error(), "gate node id is 0") {
		t.Fatalf("apply error = %v, want the chain to commit the session and stop at the Bind node-id guard", err)
	}
	want := []string{"GetSession", "Reconnect", "GetSession", "SetSession", "GetSession", "SetSession"}
	if got := h.events.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("event sequence = %v, want %v (re-read after the rejected reconnect, then wait out the cleanup)", got, want)
	}
	if calls := h.kicker.recorded(); len(calls) != 0 {
		t.Fatalf("kicks = %+v, want none: the old session was removed by the lease cleanup, there is nobody to kick", calls)
	}

	h.locator.mu.Lock()
	reconnect := h.locator.reconnects[0]
	rejected, committed := h.locator.setSessions[0].GetSession(), h.locator.setSessions[1].GetSession()
	leases := len(h.locator.disconnecting)
	h.locator.mu.Unlock()
	if committed.GetPlayerId() != kickPlayerID || committed.GetSessionId() != kickChainSessionID ||
		committed.GetGateInstanceId() != kickChainInstance || committed.GetAccount() != kickAccount {
		t.Fatalf("committed session = %+v, want this chain's player, session, gate instance and account", committed)
	}
	// 每一遍各铸一次代次,逐遍严格递增(上一遍铸了没提交的号作废)。
	if reconnect.GetLoginGeneration() <= kickRecordGeneration ||
		rejected.GetLoginGeneration() <= reconnect.GetLoginGeneration() ||
		committed.GetLoginGeneration() <= rejected.GetLoginGeneration() {
		t.Fatalf("login generations = reconnect %d, rejected first login %d, committed first login %d; want strictly increasing above the record's %d",
			reconnect.GetLoginGeneration(), rejected.GetLoginGeneration(), committed.GetLoginGeneration(), kickRecordGeneration)
	}
	if leases != 0 {
		t.Fatalf("SetDisconnecting calls = %d, want 0: no rejected attempt committed anything, no lease to place", leases)
	}
	// 只有被拒的那次 Reconnect 算「记录变了」的重做;等清理不算。
	if got := redoCount(t, "reconnect") - redoBefore; got != 1 {
		t.Fatalf("login_enter_session_commit_redo_total{decision=\"reconnect\"} delta = %v, want 1", got)
	}
}

// 每一遍都读到断线会话、Reconnect 每一遍都被拒:做满 enterGameSessionCommitAttempts 遍后按链失败收尾,不无限重做,不写会话。
func TestEnterGame_ReconnectAbortedOnEveryAttemptFailsAfterBoundedRedos(t *testing.T) {
	disconnecting := kickDisconnectingRecord(kickExistingRecord(kickOldSessionID, kickOldInstance))
	h := newKickHarness(t, disconnecting, kickChainInstance)
	for range enterGameSessionCommitAttempts {
		h.locator.reconnectErrs = append(h.locator.reconnectErrs, locatorReconnectAborted())
	}
	redoBefore := redoCount(t, "reconnect")

	err := h.apply(context.Background())

	if !errors.Is(err, sessionmanager.ErrSessionChanged) {
		t.Fatalf("apply error = %v, want it to carry ErrSessionChanged after the last attempt", err)
	}
	h.locator.mu.Lock()
	reads, reconnects, writes := h.locator.getSessionCalls, len(h.locator.reconnects), len(h.locator.setSessions)
	generations := make([]uint64, 0, reconnects)
	for _, req := range h.locator.reconnects {
		generations = append(generations, req.GetLoginGeneration())
	}
	h.locator.mu.Unlock()
	if reads != enterGameSessionCommitAttempts || reconnects != enterGameSessionCommitAttempts || writes != 0 {
		t.Fatalf("GetSession calls = %d, Reconnect calls = %d, SetSession calls = %d; want %d, %d, 0 (one read per reconnect, no session write)",
			reads, reconnects, writes, enterGameSessionCommitAttempts, enterGameSessionCommitAttempts)
	}
	for i := 1; i < len(generations); i++ {
		if generations[i] <= generations[i-1] {
			t.Fatalf("login generations across attempts = %v, want strictly increasing (each attempt mints its own)", generations)
		}
	}
	if got, want := redoCount(t, "reconnect")-redoBefore, float64(enterGameSessionCommitAttempts-1); got != want {
		t.Fatalf("login_enter_session_commit_redo_total{decision=\"reconnect\"} delta = %v, want %v", got, want)
	}
}

// 重连链自己被拒(登录代次不前进、账号对不上、同一幂等键配了不同代次):locator 在应答里回绝,不是 ABORTED,不重做。
// 重做会让过时的链拿着新铸的更大代次再来一遍,把比它新的会话顶掉。
func TestEnterGame_ReconnectRejectedInReplyIsNotRedone(t *testing.T) {
	disconnecting := kickDisconnectingRecord(kickExistingRecord(kickOldSessionID, kickOldInstance))
	h := newKickHarness(t, disconnecting, kickChainInstance)
	h.locator.reconnectRejection = "stale login generation: current=2000 incoming=1001"
	redoBefore := redoCount(t, "reconnect")

	err := h.apply(context.Background())

	if err == nil || !strings.Contains(err.Error(), "stale login generation") {
		t.Fatalf("apply error = %v, want the locator's in-reply rejection", err)
	}
	if errors.Is(err, sessionmanager.ErrSessionChanged) {
		t.Fatalf("apply error = %v, must not carry ErrSessionChanged: a stale reconnect chain is not redone", err)
	}
	if got, want := h.events.snapshot(), []string{"GetSession", "Reconnect"}; !slices.Equal(got, want) {
		t.Fatalf("event sequence = %v, want %v (one reconnect, no re-read)", got, want)
	}
	if got := redoCount(t, "reconnect") - redoBefore; got != 0 {
		t.Fatalf("login_enter_session_commit_redo_total{decision=\"reconnect\"} delta = %v, want 0", got)
	}
}
