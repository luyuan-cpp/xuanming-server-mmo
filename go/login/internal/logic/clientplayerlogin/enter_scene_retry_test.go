package clientplayerloginlogic

// 进场这一跳撞上 scene_manager 的可重试瞬时拒绝(15 / 17 / 18 / 19)时,限时等待后重发同一个请求
// (enter_scene_retry.go 的 enterSceneAfterRechecks)。提交会话时等上一条会话清理完(entergame_session_cleanup_pending_test.go)
// 用的是同一份等待预算、同一个节奏,预算与节奏的用例也在这里。
//
// 来由是 2026-12-09 的事故:整服重启后进场景被 17 拒绝,login 立刻推 3023,客户端退回选角,玩家要点好几次
// (docs/ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md §7.4)。这里盯七件事:
//   - 等过去就进,链成功收尾;重发的是同一个请求;
//   - 不可重试的码只发一次;
//   - 等待有上限:预算用完、链被取消、login 停机,都照旧按最后一次拒绝失败
//     (同时在等的链数上限与让出池名额在 svc/enter_chain_pause_test.go);
//   - 预算从提交会话起算,两段合用一份:前一段用掉的,这一段不再补;
//   - 每次重发之前先复查栅栏,等待期间连接断开就不再发;
//   - login 手抄的四个码与 scene_manager 的源文件一致;
//   - 等待预算与它两头的期限对得上:盖得住屏障,又短于客户端的等待与停机留给在跑的链的时间。
//
// 借用 entergame_kick_test.go 的 harness:existing 传 nil(首次登录);Bind 换成 bindRecorder,链才走得到 EnterScene。

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeromicro/go-zero/core/conf"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"login/internal/config"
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
	lastOpts []grpc.CallOption
}

func (s *scriptedSceneManager) EnterScene(_ context.Context, req *smpb.EnterSceneRequest, opts ...grpc.CallOption) (*smpb.EnterSceneResponse, error) {
	s.mu.Lock()
	s.requests = append(s.requests, proto.Clone(req).(*smpb.EnterSceneRequest))
	s.lastOpts = opts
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

// useEnterGameWaitTiming 把入场链的等待预算与节奏换成用例要的值,用例结束时还原。调它的用例都不并行:同包标了 t.Parallel 的
// 用例要等串行用例全部跑完(含这里的还原)才开始。
func useEnterGameWaitTiming(t *testing.T, budget, firstWait, maxWait time.Duration) {
	t.Helper()
	oldBudget, oldFirst, oldMax := enterGameWaitBudget, enterGameFirstWait, enterGameMaxWait
	enterGameWaitBudget, enterGameFirstWait, enterGameMaxWait = budget, firstWait, maxWait
	t.Cleanup(func() {
		enterGameWaitBudget, enterGameFirstWait, enterGameMaxWait = oldBudget, oldFirst, oldMax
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
	useEnterGameWaitTiming(t, time.Minute, time.Millisecond, time.Millisecond)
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

// player_locator 或 scene_manager 正在重启、一条能用的连接都没有时,链等它回来再发,不当场失败:
// 只重启一个服务的那一两秒里登录的玩家,不该被打回选角再点一次。等待由 gRPC 做,这里只核对两处都要了它。
func TestEnterGame_WaitsForDependenciesThatAreRestarting(t *testing.T) {
	sceneManager := &scriptedSceneManager{codes: []uint32{0}}
	h := newEnterSceneHarness(t, sceneManager)

	if err := h.apply(context.Background()); err != nil {
		t.Fatalf("apply error = %v", err)
	}
	if !slices.Contains(h.locator.getSessionOpts[0], grpc.WaitForReady(true)) {
		t.Error("player_locator GetSession fails at once while player_locator restarts, want it to wait for a connection")
	}
	if !slices.Contains(sceneManager.lastOpts, grpc.WaitForReady(true)) {
		t.Error("EnterScene fails at once while scene_manager restarts, want it to wait for a connection")
	}
}

// 不可重试的拒绝(没有可用节点、推路由失败、归属 zone 查不到、落点会话已被取代)只发一次,照旧按失败收尾。
func TestEnterGame_NonTransientSceneManagerRejectionIsNotResent(t *testing.T) {
	useEnterGameWaitTiming(t, time.Minute, time.Millisecond, time.Millisecond)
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
func TestEnterGame_TransientRejectionFailsAfterTheWaitBudget(t *testing.T) {
	useEnterGameWaitTiming(t, 200*time.Millisecond, time.Millisecond, 5*time.Millisecond)
	sceneManager := &scriptedSceneManager{codes: []uint32{smErrSceneReentryBarrier}}
	h := newEnterSceneHarness(t, sceneManager)

	started := time.Now()
	err := h.apply(context.Background())

	if err == nil || !strings.Contains(err.Error(), "code=17 ") {
		t.Fatalf("apply error = %v, want the last code=17 rejection once the budget is used up", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("apply took %v, want it to stop at the wait budget", elapsed)
	}
	// 每次至少等半毫秒(标称 1 毫秒,最多随机缩短一半),200 毫秒的预算最多容得下 400 次重发。
	if calls := len(sceneManager.received()); calls < 2 || calls > 401 {
		t.Fatalf("EnterScene calls = %d, want at least one resend and no more than the budget allows", calls)
	}
}

// 等待预算从提交会话起算,与等上一条会话清理合用一份:这里提交会话就用掉了全部预算,进场再被屏障挡住时不重发,
// 立刻按这次拒绝失败。各给一份的话最坏要等 25 + 25 + 13.5 秒,超过客户端等进场通知的 60 秒。
func TestEnterGame_TimeSpentCommittingTheSessionCountsAgainstTheWaitBudget(t *testing.T) {
	const budget = 20 * time.Millisecond
	useEnterGameWaitTiming(t, budget, time.Millisecond, time.Millisecond)
	sceneManager := &scriptedSceneManager{codes: []uint32{smErrSceneReentryBarrier, 0}}
	h := newEnterSceneHarness(t, sceneManager)
	h.locator.onSetSession = func() { time.Sleep(budget) }

	err := h.apply(context.Background())

	if err == nil || !strings.Contains(err.Error(), "code=17 ") {
		t.Fatalf("apply error = %v, want the code=17 rejection: the commit already used the whole budget", err)
	}
	if calls := len(sceneManager.received()); calls != 1 {
		t.Fatalf("EnterScene calls = %d, want 1: the wait budget is not granted a second time", calls)
	}
}

// 等待途中链被取消(心跳丢锁、链预算到期):立刻带着这次拒绝返回,不把一分钟的等待坐满,也不再发。
func TestEnterGame_CanceledChainStopsWaitingToResendEnterScene(t *testing.T) {
	useEnterGameWaitTiming(t, time.Hour, time.Minute, time.Minute)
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

// EnterScene 被拒时 login 已经开始停机(滚动重启):不等,立刻按这次拒绝失败,玩家马上收到失败提示、重进时落到别的副本。
// 停机只给在跑的链 EnterGameShutdownDrain(15 秒),等满 25 秒的话链会被强退砍断,玩家干等到客户端 60 秒超时。
func TestEnterGame_StoppingLoginDoesNotWaitToResendEnterScene(t *testing.T) {
	useEnterGameWaitTiming(t, time.Hour, time.Minute, time.Minute)
	var h *kickHarness
	sceneManager := &scriptedSceneManager{codes: []uint32{smErrSceneReentryBarrier}, onCall: func(int) {
		if err := h.l.svcCtx.CloseSource(context.Background()); err != nil {
			t.Errorf("begin the shutdown: %v", err)
		}
	}}
	h = newEnterSceneHarness(t, sceneManager)

	started := time.Now()
	err := h.apply(context.Background())

	if err == nil || !strings.Contains(err.Error(), "code=17 ") {
		t.Fatalf("apply error = %v, want the code=17 rejection", err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("apply took %v, want it to end at once when login is stopping", elapsed)
	}
	if calls := len(sceneManager.received()); calls != 1 {
		t.Fatalf("EnterScene calls = %d, want 1: a stopping login does not wait or resend", calls)
	}
}

// 等待途中连接断开(Disconnect 关闭了栅栏):下一次发之前的复查拦下,不再进场。
func TestEnterGame_DisconnectWhileWaitingStopsTheResend(t *testing.T) {
	useEnterGameWaitTiming(t, time.Minute, time.Millisecond, time.Millisecond)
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

	if err == nil || !strings.Contains(err.Error(), "session fence closed before EnterScene") {
		t.Fatalf("apply error = %v, want the fence recheck before the resend to stop the chain", err)
	}
	if calls := len(sceneManager.received()); calls != 1 {
		t.Fatalf("EnterScene calls = %d, want 1: nothing is resent after the connection closed", calls)
	}
}

// 等待逐次加倍、封顶,每次在 [一半, 全部] 里随机取:不低于一半(不空转),不高于标称值(屏障过后最多再晚 2 秒进场)。
func TestEnterGameRetryWaitBacksOffWithinItsBounds(t *testing.T) {
	nominal := []time.Duration{
		200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond,
		2 * time.Second, 2 * time.Second,
	}
	for round, want := range nominal {
		for range 100 {
			if got := enterGameRetryWait(round); got < want/2 || got > want {
				t.Fatalf("wait before retry %d = %v, want it within [%v, %v]", round, got, want/2, want)
			}
		}
	}
}

// 等待预算夹在两头的期限之间,任何一头改了都要回来看这里:
//   - 盖得住 scene_manager 的再入屏障,否则整服重启后进场景又要玩家自己点好几次。等的是上一条会话的清理时,屏障到点之后
//     清理那一侧至多再晚一个最短重试间隔(holderReleaseRetryMin),本链的下一次重试至多再晚 enterGameMaxWait,都要盖住;
//   - 一条链最坏的耗时短于客户端等进场通知的时间,否则玩家先超时、链还在跑;
//   - 一次 EnterScene 的 RPC 超时短于停机留给在跑的链的时间,否则滚动重启会把它砍在半路。
//
// K8s 的 ConfigMap 从 etc/login.yaml 镜像(k8s_deploy_contract.tests.ps1 守着),所以只读这一份。
func TestEnterGameWaitBudgetFitsTheDeadlinesAroundIt(t *testing.T) {
	var c config.Config
	if err := conf.Load("../../../etc/login.yaml", &c); err != nil {
		t.Fatalf("load etc/login.yaml: %v", err)
	}
	rpcTimeout := time.Duration(c.SceneManagerRpc.Timeout) * time.Millisecond

	// 屏障 = C++ 排空预算 + 时钟余量。
	const barrierSource = "../../../../scene_manager/internal/constants/reentry_barrier.go"
	barrier := declaredSeconds(t, barrierSource, "CppNodeDrainBudget") + declaredSeconds(t, barrierSource, "ReentryBarrierClockSkewMargin")
	cleanupLag := declaredSeconds(t, "../../../../scene_manager/internal/logic/leave_release.go", "holderReleaseRetryMin")
	if need := barrier + cleanupLag + enterGameMaxWait; enterGameWaitBudget <= need {
		t.Errorf("wait budget %v does not outlast %v (scene_manager's reentry barrier %v + cleanup retry lag %v + one wait of this chain %v)",
			enterGameWaitBudget, need, barrier, cleanupLag, enterGameMaxWait)
	}

	const clientSceneEntryTimeout = 60 * time.Second // mmorpg-client GameClient.SceneEntryTimeoutSec
	if worst := enterGameWaitBudget + rpcTimeout; worst >= clientSceneEntryTimeout {
		t.Errorf("a chain may take %v (wait budget + one EnterScene call), but the client gives up after %v", worst, clientSceneEntryTimeout)
	}

	if EnterGameShutdownDrain <= rpcTimeout {
		t.Errorf("EnterGameShutdownDrain %v does not outlast one EnterScene call (SceneManagerRpc.Timeout %v)", EnterGameShutdownDrain, rpcTimeout)
	}
}

// declaredSeconds 从 Go 源文件里读一个写成「name = N * time.Second」的常量。两个 Go 模块之间没有共享的定义,直接读那份源文件。
func declaredSeconds(t *testing.T, path, name string) time.Duration {
	t.Helper()
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	match := regexp.MustCompile(`(?m)^\s*(?:const )?` + name + `\s*= (\d+) \* time\.Second`).FindSubmatch(source)
	if match == nil {
		t.Fatalf("%s no longer declares %s as a number of seconds; update this test", path, name)
	}
	seconds, err := strconv.Atoi(string(match[1]))
	if err != nil {
		t.Fatalf("%s: %s: %v", path, name, err)
	}
	return time.Duration(seconds) * time.Second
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
