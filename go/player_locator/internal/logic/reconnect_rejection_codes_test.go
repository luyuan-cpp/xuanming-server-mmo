package logic

// Reconnect 的回绝分两类(reconnectlogic.go 的方法说明):
//   - 记录已经不是调用方读到的那条断线会话 → gRPC ABORTED,login 重读会话、重新走登录决策;
//   - 这条重连链自己不该成功 → 应答里 success=false,login 按登录失败处理。
//
// 2026-12-11 之前第一类也是 success=false:断线租约恰好在 login 的 GetSession 与 Reconnect 之间到期时,login 分不出
// 能不能重做,给客户端推 3023,玩家要再登一次(docs/design/location-release-binding.md §19.5)。
// 两个方向都钉住。该回 ABORTED 的没回,玩家多登一次;不该回的回了,过时的重连链会拿着新铸的更大代次重做,
// 把比它新的会话顶掉。「没有记录」在 logic_test.go 的 TestReconnect_NoSession,代次不前进与同键不同代次在
// logic_test.go、reconnect_replay_generation_test.go。

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "proto/player_locator"
	"shared/redisslot"
)

// 别的登录链已经把会话接回 ONLINE(不同的会话号,不是本请求的重放):回 ABORTED,记录不动。
func TestReconnect_SessionNoLongerDisconnectingIsAborted(t *testing.T) {
	sc, _ := newTestSvcCtx(t)
	ctx := context.Background()
	const playerID uint64 = 18101

	_, err := NewSetSessionLogic(ctx, sc).SetSession(&pb.SetSessionRequest{Session: makeTestSession(playerID)})
	require.NoError(t, err)
	online := readSessionBytes(t, sc, playerID)

	_, err = NewReconnectLogic(ctx, sc).Reconnect(&pb.ReconnectRequest{
		PlayerId: playerID, NewSessionId: 201, GateId: "gate-2", GateInstanceId: "inst-2", RequestId: "req-reconnect",
	})

	require.Error(t, err)
	assert.Equal(t, codes.Aborted, status.Code(err), "the record is not the disconnecting session the caller read: must be ABORTED so login re-reads and re-decides")
	assert.Equal(t, online, readSessionBytes(t, sc, playerID), "a rejected reconnect must not change the record")
}

// 记录在本次调用的读与写之间被改过(整字节 CAS 落空):回 ABORTED,保留对方写下的字节,断线租约照旧。
func TestReconnect_RecordChangedBetweenReadAndWriteIsAborted(t *testing.T) {
	sc, mr := newTestSvcCtx(t)
	ctx := context.Background()
	const playerID uint64 = 18102

	_, err := NewSetSessionLogic(ctx, sc).SetSession(&pb.SetSessionRequest{Session: makeTestSession(playerID)})
	require.NoError(t, err)
	_, err = NewSetDisconnectingLogic(ctx, sc).SetDisconnecting(&pb.SetDisconnectingRequest{
		PlayerId: playerID, SessionId: 100, LeaseTtlSeconds: 30,
	})
	require.NoError(t, err)
	// 并发写者留下的记录:仍是 DISCONNECTING,只有 last_active_ts 不同,所以挡住这次重连的只能是整字节比较。
	changed := readSession(t, sc, playerID)
	changed.LastActiveTs++
	changedBytes, err := proto.Marshal(changed)
	require.NoError(t, err)

	var once sync.Once
	rec := newCommandRecorder()
	rec.after = func(cmd redis.Cmder) {
		if cmd.Name() != "get" || cmdArg(cmd, 1) != sessionKey(playerID) {
			return
		}
		// Reconnect 读完会话之后、提交之前,并发写者改了记录。
		once.Do(func() { require.NoError(t, mr.Set(sessionKey(playerID), string(changedBytes))) })
	}
	sc.PlayerRedis.AddHook(rec)

	_, err = NewReconnectLogic(ctx, sc).Reconnect(&pb.ReconnectRequest{
		PlayerId: playerID, NewSessionId: 201, GateId: "gate-2", GateInstanceId: "inst-2", RequestId: "req-reconnect",
	})

	require.Error(t, err)
	assert.Equal(t, codes.Aborted, status.Code(err), "the record changed between this call's read and write: must be ABORTED so login re-reads and re-decides")
	assert.Equal(t, changedBytes, readSessionBytes(t, sc, playerID), "a rejected reconnect must not overwrite the concurrent write")
	assert.Contains(t, leaseMembers(t, mr), "18102", "a rejected reconnect must not cancel the disconnect lease")
}

// 断线租约恰好在 login 的 GetSession 与 Reconnect 之间到期:清理已删掉会话,Gate / Scene 的收尾还没 ack。
// locator 这一侧的三步应答连起来是:Reconnect 回 ABORTED(login 重读,没有记录,改按首次登录写)→ 首次写入撞上清理屏障,
// 回 FAILED_PRECONDITION(login 等一等)→ 清理 ack 之后同样的写入提交。login 一侧的同一条序列见
// go/login/internal/logic/clientplayerlogin/entergame_reconnect_changed_test.go。
func TestReconnect_LeaseExpiredBeforeReconnectIsAbortedThenFirstLoginCommitsAfterCleanup(t *testing.T) {
	sc, _ := newTestSvcCtx(t)
	ctx := context.Background()
	const playerID uint64 = 18103

	_, err := NewSetSessionLogic(ctx, sc).SetSession(&pb.SetSessionRequest{Session: makeTestSession(playerID)})
	require.NoError(t, err)
	_, err = NewSetDisconnectingLogic(ctx, sc).SetDisconnecting(&pb.SetDisconnectingRequest{
		PlayerId: playerID, SessionId: 100, LeaseTtlSeconds: 1,
	})
	require.NoError(t, err)
	claims, err := claimExpiredLeases(ctx, sc, redisslot.PlayerSlot(playerID), time.Now().Add(2*time.Second), 10, 30*time.Second)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	committed, err := commitLeaseExpiry(ctx, sc, claims[0])
	require.NoError(t, err)
	require.Equal(t, 1, committed, "the expiry commit deletes the session record")

	_, err = NewReconnectLogic(ctx, sc).Reconnect(&pb.ReconnectRequest{
		PlayerId: playerID, NewSessionId: 201, GateId: "gate-2", GateInstanceId: "inst-2",
		Account: "test_account", RequestId: "req-reconnect", LoginGeneration: 1,
	})
	require.Error(t, err)
	require.Equal(t, codes.Aborted, status.Code(err), "the lease expired under the caller: must be ABORTED, not an in-band rejection")

	firstLogin := makeTestSession(playerID)
	firstLogin.SessionId = 201
	firstLogin.LoginGeneration = 2
	_, err = NewSetSessionLogic(ctx, sc).SetSession(&pb.SetSessionRequest{Session: firstLogin})
	require.ErrorIs(t, err, ErrSessionCleanupPending, "the cleanup barrier still holds until the claim is acked")

	require.NoError(t, ackLeaseClaim(ctx, sc, claims[0]))
	_, err = NewSetSessionLogic(ctx, sc).SetSession(&pb.SetSessionRequest{Session: firstLogin})
	require.NoError(t, err)
	stored := readSession(t, sc, playerID)
	assert.Equal(t, uint32(201), stored.SessionId)
	assert.Equal(t, pb.PlayerSessionState_SESSION_STATE_ONLINE, stored.State)
}

// 账号对不上不是「记录变了」:应答里 success=false,不回 ABORTED,记录与断线租约都不动。
func TestReconnect_AccountMismatchIsRejectedInBandNotAborted(t *testing.T) {
	sc, mr := newTestSvcCtx(t)
	ctx := context.Background()
	const playerID uint64 = 18104

	_, err := NewSetSessionLogic(ctx, sc).SetSession(&pb.SetSessionRequest{Session: makeTestSession(playerID)})
	require.NoError(t, err)
	_, err = NewSetDisconnectingLogic(ctx, sc).SetDisconnecting(&pb.SetDisconnectingRequest{
		PlayerId: playerID, SessionId: 100, LeaseTtlSeconds: 30,
	})
	require.NoError(t, err)
	disconnecting := readSessionBytes(t, sc, playerID)

	resp, err := NewReconnectLogic(ctx, sc).Reconnect(&pb.ReconnectRequest{
		PlayerId: playerID, NewSessionId: 201, GateId: "gate-2", GateInstanceId: "inst-2",
		Account: "another_account", RequestId: "req-reconnect",
	})

	require.NoError(t, err, "a reconnect chain that must not succeed is rejected in the reply, so login does not redo it")
	assert.False(t, resp.Success)
	assert.Contains(t, resp.ErrorMessage, "account mismatch")
	assert.Equal(t, disconnecting, readSessionBytes(t, sc, playerID), "a rejected reconnect must not change the record")
	assert.Contains(t, leaseMembers(t, mr), "18104", "a rejected reconnect must not cancel the disconnect lease")
}
