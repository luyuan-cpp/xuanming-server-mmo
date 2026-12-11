package sessionmanager

// Reconnect 把 player_locator 的 gRPC ABORTED 认成 ErrSessionChanged;应答里的 success=false 与其余错误都不认。
//
// 这个映射决定短线重连被拒之后 EnterGame 重不重做(clientplayerlogin 的 commitEnterGameSession):
// 认少了,断线租约恰好在读与 Reconnect 之间到期的玩家收 3023、要再登一次;
// 认多了,过时的重连链(登录代次不前进、同一幂等键配了不同代次)会拿着新铸的代次重做,把比它新的会话顶掉。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	plpb "proto/player_locator"
)

// reconnectOnlyLocator 只实现 Reconnect;别的方法走内嵌的 nil 接口,调到即 panic。
type reconnectOnlyLocator struct {
	plpb.PlayerLocatorClient
	resp *plpb.ReconnectResponse
	err  error
}

func (f *reconnectOnlyLocator) Reconnect(context.Context, *plpb.ReconnectRequest, ...grpc.CallOption) (*plpb.ReconnectResponse, error) {
	return f.resp, f.err
}

func reconnectThrough(locator plpb.PlayerLocatorClient) (*PlayerSession, error) {
	return Reconnect(context.Background(), locator, 1, 200, "gate-2", "inst-2", 7, 1, "acct", "req-1", 101, 0)
}

func TestReconnect_AbortedIsReportedAsSessionChanged(t *testing.T) {
	locatorErr := status.Error(codes.Aborted, "reconnect rejected for player 1: no session record")

	_, err := reconnectThrough(&reconnectOnlyLocator{err: locatorErr})

	if !errors.Is(err, ErrSessionChanged) {
		t.Fatalf("Reconnect error = %v, want it to carry ErrSessionChanged for a locator ABORTED", err)
	}
	// 原错误要留着:日志里得看得到 locator 说的是哪一种(没有记录、已不在断线态、读写之间被改过)。
	if !errors.Is(err, locatorErr) {
		t.Fatalf("Reconnect error = %v, want it to keep the locator's original error", err)
	}
}

func TestReconnect_RejectionInReplyIsNotSessionChanged(t *testing.T) {
	resp := &plpb.ReconnectResponse{ErrorMessage: "stale login generation: current=9 incoming=9"}

	_, err := reconnectThrough(&reconnectOnlyLocator{resp: resp})

	if err == nil || !strings.Contains(err.Error(), "stale login generation") {
		t.Fatalf("Reconnect error = %v, want it to carry the locator's rejection reason", err)
	}
	if errors.Is(err, ErrSessionChanged) {
		t.Fatalf("Reconnect error = %v, must not carry ErrSessionChanged: a stale reconnect chain is not redone", err)
	}
}

func TestReconnect_OtherFailuresAreNotSessionChanged(t *testing.T) {
	cases := map[string]error{
		"deadline exceeded (outcome unknown)": status.Error(codes.DeadlineExceeded, "context deadline exceeded"),
		"unavailable (outcome unknown)":       status.Error(codes.Unavailable, "connection refused"),
		"failed precondition":                 status.Error(codes.FailedPrecondition, "previous session cleanup is still pending"),
		"canceled chain":                      context.Canceled,
	}
	for name, locatorErr := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := reconnectThrough(&reconnectOnlyLocator{err: locatorErr})
			if err == nil {
				t.Fatal("Reconnect returned nil for a failed call")
			}
			if errors.Is(err, ErrSessionChanged) {
				t.Fatalf("Reconnect error = %v, must not carry ErrSessionChanged: only a definite concurrent change may be redone", err)
			}
			// Reconnect 不会撞上清理屏障(屏障只挡首次写入),这个码在这里不代表「等一等」。
			if errors.Is(err, ErrSessionCleanupPending) {
				t.Fatalf("Reconnect error = %v, must not carry ErrSessionCleanupPending", err)
			}
		})
	}
}

func TestReconnect_SuccessReturnsTheLocatorSession(t *testing.T) {
	resp := &plpb.ReconnectResponse{Success: true, Session: &plpb.PlayerSession{
		PlayerId: 1, SessionId: 200, SessionVersion: 6, LoginGeneration: 101,
		State: plpb.PlayerSessionState_SESSION_STATE_ONLINE,
	}}

	session, err := reconnectThrough(&reconnectOnlyLocator{resp: resp})

	if err != nil {
		t.Fatalf("Reconnect error = %v, want nil", err)
	}
	if session.SessionID != 200 || session.SessionVersion != 6 || session.LoginGeneration != 101 {
		t.Fatalf("Reconnect session = %+v, want the session the locator returned", session)
	}
}
