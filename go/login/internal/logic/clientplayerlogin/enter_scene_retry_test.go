package clientplayerloginlogic

// 进场这一跳撞上 scene_manager 的可重试瞬时拒绝(15 / 17 / 18 / 19)时,限时等待后重发同一个请求
// (enter_scene_retry.go 的 enterSceneAfterRechecks)。
//
// 来由是 2026-12-09 的事故:整服重启后进场景被 17 拒绝,login 立刻推 3023,客户端退回选角,玩家要点好几次
// (docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md §7.4)。这里盯五件事:
//   - 等过去就进,链成功收尾;重发的是同一个请求;
//   - 不可重试的码只发一次;
//   - 等待有上限:预算用完、同时在等的链已满、链被取消,都照旧按最后一次拒绝失败;
//   - 每次重发之前先复查栅栏,等待期间连接断开就不再发;
//   - login 手抄的四个码与 scene_manager 的源文件一致。
//
// 借用 entergame_kick_test.go 的 harness:existing 传 nil(首次登录);Bind 换成 bindRecorder,链才走得到 EnterScene。

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"login/internal/logic/pkg/sessionfence"
	smpb "proto/scene_manager"
)

// scriptedSceneManager 按 codes 依次应答 EnterScene(0 = 放行),用完之后一直回最后一个;记下收到的每个请求。
// onCall 在第 call 次(从 1 起)应答之前调用,可以为 nil。
type scriptedSceneManager struct {
	smpb.SceneManagerClient
	codes  []uint32
	onCall func(call int)

	mu       sync.Mutex
	requests []*smpb.EnterSceneRequest
}

func (s *scriptedSceneManager) EnterScene(_ context.Context, req *smpb.EnterSceneRequest, _ ...grpc.CallOption) (*smpb.EnterSceneResponse, error) {
	s.mu.Lock()
	s.requests = append(s.requests, proto.Clone(req).(*smpb.EnterSceneRequest))
	call := len(s.requests)
	s.mu.Unlock()
	if s.onCall != nil {
		s.onCall(call)
	}
	code := s.codes[min(call, len(s.codes))-1]
	return &smpb.EnterSceneResponse{ErrorCode: code, ErrorMessage: "scripted reply"}, nil
}

func (s *scriptedSceneManager) received() []*smpb.EnterSceneRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// useEnterSceneRetryTiming 把重发的预算与等待换成用例要的值,用例结束时还原。调它的用例都不并行,理由同 useSessionCleanupWaits。
func useEnterSceneRetryTiming(t *testing.T, budget, firstWait, maxWait time.Duration) {
	t.Helper()
	oldBudget, oldFirst, oldMax := enterSceneRetryBudget, enterSceneRetryFirstWait, enterSceneRetryMaxWait
	enterSceneRetryBudget, enterSceneRetryFirstWait, enterSceneRetryMaxWait = budget, firstWait, maxWait
	t.Cleanup(func() {
		enterSceneRetryBudget, enterSceneRetryFirstWait, enterSceneRetryMaxWait = oldBudget, oldFirst, oldMax
	})
}

// newEnterSceneHarness:首次登录,Bind 成功,EnterScene 由 sceneManager 按脚本应答。
func newEnterSceneHarness(t *testing.T, sceneManager *scriptedSceneManager) *kickHarness {
	t.Helper()
	h := newKickHarness(t, nil, kickChainInstance)
	h.l.binder = &bindRecorder{}
	h.l.svcCtx.SceneManagerClient = sceneManager
	return h
}

// 屏障、交接、代次冲突、上一次执行未完各挡一次,第五次放行:链成功收尾,玩家不再收 3023;
// 五次发的是同一个请求,request_id 与登录代次都不变。
func TestEnterGame_TransientSceneManagerRejectionsAreWaitedOut(t *testing.T) {
	useEnterSceneRetryTiming(t, time.Minute, time.Millisecond, time.Millisecond)
	sceneManager := &scriptedSceneManager{codes: []uint32{
		smErrSceneReentryBarrier, smErrHandoffPending, smErrOwnerEpochConflict, smErrEnterSceneInProgress, 0,
	}}
	h := newEnterSceneHarness(t, sceneManager)

	if err := h.apply(context.Background()); err != nil {
		t.Fatalf("apply error = %v, want the chain to enter once scene_manager admits the request", err)
	}
	requests := sceneManager.received()
	if len(requests) != 5 {
		t.Fatalf("EnterScene calls = %d, want 5 (four transient rejections, then admitted)", len(requests))
	}
	if requests[0].GetRequestId() == "" {
		t.Fatal("request_id is empty; resending relies on scene_manager's request_id dedupe")
	}
	for i, req := range requests[1:] {
		if !proto.Equal(req, requests[0]) {
			t.Fatalf("resend %d = %v, want the first request %v unchanged", i+1, req, requests[0])
		}
	}
}

// 不可重试的拒绝(没有可用节点、推路由失败、归属 zone 查不到、落点会话已被取代)只发一次,照旧按失败收尾。
func TestEnterGame_NonTransientSceneManagerRejectionIsNotResent(t *testing.T) {
	useEnterSceneRetryTiming(t, time.Minute, time.Millisecond, time.Millisecond)
	for _, code := range []uint32{1, 7, 20, 25} {
		t.Run("code_"+strconv.FormatUint(uint64(code), 10), func(t *testing.T) {
			sceneManager := &scriptedSceneManager{codes: []uint32{code, 0}}
			h := newEnterSceneHarness(t, sceneManager)

			err := h.apply(context.Background())

			if err == nil || !strings.Contains(err.Error(), "code="+strconv.FormatUint(uint64(code), 10)+" ") {
				t.Fatalf("apply error = %v, want the code=%d rejection", err, code)
			}
			if calls := len(sceneManager.received()); calls != 1 {
				t.Fatalf("EnterScene calls = %d, want 1: code %d is not transient", calls, code)
			}
		})
	}
}

// 屏障一直不过:预算用完就按最后一次拒绝收尾,错误仍带 17,不无限重发。
func TestEnterGame_TransientRejectionFailsAfterResendBudget(t *testing.T) {
	useEnterSceneRetryTiming(t, 30*time.Millisecond, time.Millisecond, 5*time.Millisecond)
	sceneManager := &scriptedSceneManager{codes: []uint32{smErrSceneReentryBarrier}}
	h := newEnterSceneHarness(t, sceneManager)

	started := time.Now()
	err := h.apply(context.Background())

	if err == nil || !strings.Contains(err.Error(), "code=17 ") {
		t.Fatalf("apply error = %v, want the last code=17 rejection once the budget is used up", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("apply took %v, want it to stop at the resend budget", elapsed)
	}
	// 每次至少等 1 毫秒,30 毫秒的预算最多容得下 30 次重发。
	if calls := len(sceneManager.received()); calls < 2 || calls > 31 {
		t.Fatalf("EnterScene calls = %d, want at least one resend and no more than the budget allows", calls)
	}
}

// 等待途中链被取消(心跳丢锁、链预算到期):立刻带着这次拒绝返回,不把一分钟的等待坐满,也不再发。
func TestEnterGame_CanceledChainStopsWaitingToResendEnterScene(t *testing.T) {
	useEnterSceneRetryTiming(t, time.Hour, time.Minute, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sceneManager := &scriptedSceneManager{codes: []uint32{smErrSceneReentryBarrier}, onCall: func(int) { cancel() }}
	h := newEnterSceneHarness(t, sceneManager)

	started := time.Now()
	err := h.apply(ctx)

	if err == nil || !strings.Contains(err.Error(), "code=17 ") {
		t.Fatalf("apply error = %v, want the code=17 rejection", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("apply took %v, want it to return as soon as the chain is canceled", elapsed)
	}
	if calls := len(sceneManager.received()); calls != 1 {
		t.Fatalf("EnterScene calls = %d, want 1: a canceled chain does not resend", calls)
	}
}

// 同时在等的链已到上限(一台 scene 崩溃、它上面的玩家一起重登时):不等,立刻按这次拒绝失败,名额原样还回。
func TestEnterGame_TooManyChainsWaitingToResendEnterSceneFailsFast(t *testing.T) {
	useEnterSceneRetryTiming(t, time.Hour, time.Minute, time.Minute)
	enterSceneRetryWaiters.Store(maxEnterSceneRetryWaiters)
	t.Cleanup(func() { enterSceneRetryWaiters.Store(0) })
	sceneManager := &scriptedSceneManager{codes: []uint32{smErrSceneReentryBarrier}}
	h := newEnterSceneHarness(t, sceneManager)

	started := time.Now()
	err := h.apply(context.Background())

	if err == nil || !strings.Contains(err.Error(), "code=17 ") {
		t.Fatalf("apply error = %v, want the code=17 rejection", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("apply took %v, want it to fail at once when the waiter cap is reached", elapsed)
	}
	if calls := len(sceneManager.received()); calls != 1 {
		t.Fatalf("EnterScene calls = %d, want 1: over the cap the chain does not wait or resend", calls)
	}
	if got := enterSceneRetryWaiters.Load(); got != maxEnterSceneRetryWaiters {
		t.Fatalf("waiters = %d, want %d: a refused chain must give its slot back", got, maxEnterSceneRetryWaiters)
	}
}

// 等待途中连接断开(Disconnect 关闭了栅栏):下一次发之前的复查拦下,不再进场。
func TestEnterGame_DisconnectWhileWaitingStopsTheResend(t *testing.T) {
	useEnterSceneRetryTiming(t, time.Minute, time.Millisecond, time.Millisecond)
	var h *kickHarness
	sceneManager := &scriptedSceneManager{codes: []uint32{smErrSceneReentryBarrier, 0}}
	sceneManager.onCall = func(call int) {
		if call != 1 {
			return
		}
		if _, err := sessionfence.Close(context.Background(), h.rdb, h.state.fenceKey, time.Minute); err != nil {
			t.Errorf("close the session fence: %v", err)
		}
	}
	h = newEnterSceneHarness(t, sceneManager)

	err := h.apply(context.Background())

	if err == nil || !strings.Contains(err.Error(), "not entering scene") {
		t.Fatalf("apply error = %v, want the fence recheck before the resend to stop the chain", err)
	}
	if calls := len(sceneManager.received()); calls != 1 {
		t.Fatalf("EnterScene calls = %d, want 1: nothing is resent after the connection closed", calls)
	}
}

// login 手抄的四个码必须与 scene_manager 的源头逐个相等。两个 Go 模块之间没有共享的定义,这里直接读那份源文件:
// 那边改了名字或数值,login 的单测(push 到 main 时 Go 全模块门禁全量跑)当场红。
func TestTransientEnterSceneRejectionCodesMatchSceneManager(t *testing.T) {
	const source = "../../../../scene_manager/internal/constants/errors.go"
	file, err := parser.ParseFile(token.NewFileSet(), source, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", source, err)
	}
	declared := map[string]uint32{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok || len(value.Names) != 1 || len(value.Values) != 1 {
				continue
			}
			literal, ok := value.Values[0].(*ast.BasicLit)
			if !ok || literal.Kind != token.INT {
				continue
			}
			n, err := strconv.ParseUint(literal.Value, 10, 32)
			if err != nil {
				t.Fatalf("%s: %s = %s: %v", source, value.Names[0].Name, literal.Value, err)
			}
			declared[value.Names[0].Name] = uint32(n)
		}
	}
	copies := map[string]uint32{
		"ErrEnterSceneInProgress": smErrEnterSceneInProgress,
		"ErrSceneReentryBarrier":  smErrSceneReentryBarrier,
		"ErrHandoffPending":       smErrHandoffPending,
		"ErrOwnerEpochConflict":   smErrOwnerEpochConflict,
	}
	for name, copied := range copies {
		got, ok := declared[name]
		if !ok {
			t.Errorf("%s no longer declares %s; update the copy in enter_scene_retry.go", source, name)
			continue
		}
		if got != copied {
			t.Errorf("%s = %d in %s, but login copies %d", name, got, source, copied)
		}
		if !isTransientEnterSceneRejection(copied) {
			t.Errorf("%s (%d) is copied but not treated as transient", name, copied)
		}
	}
}
