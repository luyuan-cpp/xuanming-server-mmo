package locker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// replaySetNXHook 让下一条 SET(SETNX)照常执行、但把结果改成 false(一次性),模拟首发已经写入、回包丢了之后
// 客户端自动重发,重发看到「已存在」。
type replaySetNXHook struct {
	armed atomic.Bool
}

func (h *replaySetNXHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *replaySetNXHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if boolCmd, ok := cmd.(*redis.BoolCmd); ok && cmd.Name() == "set" && h.armed.CompareAndSwap(true, false) {
			boolCmd.SetVal(false)
		}
		return err
	}
}

func (h *replaySetNXHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// lostReplySetNXHook 让下一条 SET(SETNX)照常执行、但回报错并取消调用方的 ctx(一次性):模拟取消恰落在 SETNX 在途,
// 值写进去了、回包没拿到。
type lostReplySetNXHook struct {
	armed  atomic.Bool
	cancel context.CancelFunc
}

func (h *lostReplySetNXHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *lostReplySetNXHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && cmd.Name() == "set" && h.armed.CompareAndSwap(true, false) {
			h.cancel()
			cmd.SetErr(context.Canceled)
			return context.Canceled
		}
		return err
	}
}

func (h *lostReplySetNXHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// failGetHook 让下一条 GET 不发出、直接报错(一次性):模拟回「已存在」之后的属主核对失败。
type failGetHook struct {
	armed atomic.Bool
}

func (h *failGetHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *failGetHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "get" && h.armed.CompareAndSwap(true, false) {
			err := errors.New("injected get failure")
			cmd.SetErr(err)
			return err
		}
		return next(ctx, cmd)
	}
}

func (h *failGetHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// 锁里是自己这一次写进去的值:TryLock 必须认作已拿到,否则锁空占到 TTL 过期
// (docs/design/infra-reconnect-overview.md §4 R8)。
func TestTryLock_RecognizesOwnWriteAfterReplayedSetNX(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	hook := &replaySetNXHook{}
	hook.armed.Store(true)
	client.AddHook(hook)

	lock, err := NewRedisLocker(client).TryLock(context.Background(), "lock:replay", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !lock.IsLocked() {
		t.Fatal("锁里是自己这一次的值,必须认作已拿到")
	}
	if got, err := mr.Get("lock:replay"); err != nil || got != lock.Value {
		t.Fatalf("锁值应为本次的 %q,实际 %q (%v)", lock.Value, got, err)
	}
}

// 锁确实是别人的:不能误认成自己的。
func TestTryLock_DoesNotAdoptSomeoneElsesLock(t *testing.T) {
	mr := miniredis.RunT(t)
	if err := mr.Set("lock:taken", "someone-else"); err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	lock, err := NewRedisLocker(client).TryLock(context.Background(), "lock:taken", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if lock.IsLocked() {
		t.Fatal("锁属于别人时不能认作已拿到")
	}
}

// 2026-12-07(infra-reconnect-overview.md §4 R8 的 12-07 补记):SETNX 结局不明(写进去了、回包没拿到)且调用方的 ctx
// 已经取消。TryLock 报错之前要放掉这次的值,不然这把锁没人持有、空占到 TTL,同一玩家或账号在 TTL 内一直「正在登录」;
// 释放不能跟着已取消的 ctx 走(go-redis 取连接之前先看 ctx,命令发不出去)。
// 变异:去掉 SETNX 报错分支里的释放,或让释放用调用方的 ctx,这条红。
func TestTryLock_ReleasesItsValueWhenSetNXOutcomeIsUnknown(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hook := &lostReplySetNXHook{cancel: cancel}
	hook.armed.Store(true)
	client.AddHook(hook)

	if _, err := NewRedisLocker(client).TryLock(ctx, "lock:unknown", time.Minute); err == nil {
		t.Fatal("SETNX 报错时 TryLock 应当报错")
	}
	if mr.Exists("lock:unknown") {
		t.Fatal("结局不明的那次写入应已放掉,锁不能空占到 TTL")
	}
}

// 回「已存在」之后属主核对失败:锁里可能正是自己这一次的值,同样要放掉,再按没拿到返回。
// 变异:去掉核对报错分支里的释放,这条红。
func TestTryLock_ReleasesItsValueWhenOwnershipCheckFails(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	replay := &replaySetNXHook{}
	replay.armed.Store(true)
	failGet := &failGetHook{}
	failGet.armed.Store(true)
	client.AddHook(replay)
	client.AddHook(failGet)

	lock, err := NewRedisLocker(client).TryLock(context.Background(), "lock:check-failed", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if lock.IsLocked() {
		t.Fatal("属主核对失败时不能认作已拿到")
	}
	if mr.Exists("lock:check-failed") {
		t.Fatal("属主核对失败时锁里可能是自己这一次的值,应已放掉")
	}
}
