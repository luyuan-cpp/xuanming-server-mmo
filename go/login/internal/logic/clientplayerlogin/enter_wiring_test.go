package clientplayerloginlogic

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/panjf2000/ants/v2"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"login/internal/config"
	"login/internal/constants"
	"login/internal/logic/pkg/ctxkeys"
	"login/internal/logic/pkg/loginsession"
	"login/internal/logic/pkg/nppa"
	"login/internal/logic/pkg/playernamereg"
	"login/internal/logic/pkg/sessionfence"
	"login/internal/logic/pkg/sessionmanager"
	"login/internal/svc"
	pbbase "proto/common/base"
	dbpb "proto/common/database"
	plpb "proto/player_locator"
)

const (
	identityPlayerID  = uint64(7001)
	identityLockKey   = "player_locker:{7001}"
	identityLockToken = "lock-token-7001"
)

// EnterGame 接线:入场链是异步的,这里让它走最短的真实路径:player_locator 回「无会话」(FirstLogin),
// 之后 SetSession 回错误,链停在 gate 绑定 / scene_manager 之前。

const (
	enterWiringAccount     = "acct-enter-wiring"
	enterWiringSessionID   = uint32(5151)
	enterWiringIncarnation = uint64(1)
)

// enterWiringLocator 是 player_locator 的假客户端,只实现入场链在这段路上会碰的 RPC(GetSession /
// SetSession / Reconnect);别的走内嵌的 nil 接口,调到即 panic。计数与最后一次请求用原子量:
// 它们在入场链的 worker 上写。SetSession 与 Reconnect 都回错误,让链停在 persist。
type enterWiringLocator struct {
	plpb.PlayerLocatorClient
	// existing 非 nil 时 GetSession 回这条会话记录(顶号 / 短线重连用例);nil = 无会话(首登)。
	// 只在 EnterGame 之前写,之后只读。
	existing *plpb.PlayerSession

	setSessionCalls atomic.Int32
	lastSetSession  atomic.Pointer[plpb.SetSessionRequest]
	reconnectCalls  atomic.Int32
	lastReconnect   atomic.Pointer[plpb.ReconnectRequest]
}

func (f *enterWiringLocator) GetSession(context.Context, *plpb.GetSessionRequest, ...grpc.CallOption) (*plpb.GetSessionResponse, error) {
	if f.existing == nil {
		return &plpb.GetSessionResponse{}, nil
	}
	return &plpb.GetSessionResponse{Found: true, Session: proto.Clone(f.existing).(*plpb.PlayerSession)}, nil
}

func (f *enterWiringLocator) SetSession(_ context.Context, in *plpb.SetSessionRequest, _ ...grpc.CallOption) (*pbbase.Empty, error) {
	f.setSessionCalls.Add(1)
	f.lastSetSession.Store(in)
	return nil, errors.New("enter wiring test stops the chain at persist")
}

func (f *enterWiringLocator) Reconnect(_ context.Context, in *plpb.ReconnectRequest, _ ...grpc.CallOption) (*plpb.ReconnectResponse, error) {
	f.reconnectCalls.Add(1)
	f.lastReconnect.Store(in)
	return nil, errors.New("enter wiring test stops the chain at persist")
}

type enterWiringHarness struct {
	l        *EnterGameLogic
	rdb      *redis.Client
	registry *fakeNameRegistryClient
	locator  *enterWiringLocator
	pool     *ants.Pool
}

// newEnterWiringHarness 起 miniredis,种下登录会话和账号 blob(players 即账号记录里的角色);名字注册表按 registry 应答。
// EnterGame 直接读全局 config.AppConfig,这里一并填成可跑的最小配置(与建角 harness 同做法)。
func newEnterWiringHarness(t *testing.T, players []*pbbase.AccountSimplePlayer, registry map[uint64]string) *enterWiringHarness {
	t.Helper()
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	t.Cleanup(mr.Close)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	// 用例结束时恢复,别的用例不得靠这里留下的全局配置(AGENTS.md §11.4)。
	previous := config.AppConfig
	t.Cleanup(func() { config.AppConfig = previous })
	config.AppConfig.Node.SessionExpireMin = 30
	config.AppConfig.Locker.PlayerLockTTL = 120
	config.AppConfig.Account.CacheExpire = time.Hour

	details := &pbbase.SessionDetails{SessionId: enterWiringSessionID, GateInstanceId: "gate-enter-wiring", SessionIncarnation: enterWiringIncarnation}
	ctx := ctxkeys.WithSessionDetails(context.Background(), details)
	seedLoginSession(t, ctx, rdb, details, enterWiringAccount)
	accountBlob, err := proto.Marshal(&dbpb.UserAccounts{
		SimplePlayers: &pbbase.AccountSimplePlayerList{Players: players},
	})
	if err != nil {
		t.Fatalf("marshal account: %v", err)
	}
	if err := rdb.Set(ctx, constants.GetAccountDataKey(enterWiringAccount), accountBlob, 0).Err(); err != nil {
		t.Fatalf("seed account blob: %v", err)
	}
	pool, err := ants.NewPool(1)
	if err != nil {
		t.Fatalf("enter chain pool: %v", err)
	}
	t.Cleanup(pool.Release)

	h := &enterWiringHarness{
		rdb:      rdb,
		registry: &fakeNameRegistryClient{names: registry},
		locator:  &enterWiringLocator{},
		pool:     pool,
	}
	h.l = NewEnterGameLogic(ctx, &svc.ServiceContext{
		ControlRedis: rdb, PlayerRedis: rdb, LoginRedis: rdb, AccountDirectory: fixtureDirectory(t, rdb),
		PlayerNames:         playernamereg.New(h.registry),
		PlayerLocatorClient: h.locator,
		EnterChainPool:      pool,
	})
	return h
}

// seedLoginSession 种下一条连接的登录态,与 Login 提交的第 1 步是同一段脚本。
func seedLoginSession(t *testing.T, ctx context.Context, rdb redis.UniversalClient, details *pbbase.SessionDetails, account string) {
	t.Helper()
	ref, ok := loginsession.RefOf(details)
	if !ok {
		t.Fatalf("seed session: incomplete connection identity %v", details)
	}
	if err := sessionfence.CommitLogin(ctx, rdb, ref.Fence(), account, loginsession.TTL()); err != nil {
		t.Fatalf("seed session: %v", err)
	}
}

// waitChain 等异步入场链收尾(含释放玩家锁)。ants 的 ReleaseTimeout 会等在跑的 worker 退出,
// 所以这是有上界的等待,不靠 sleep 轮询;5s 只是「链卡死」时的失败上界,不是时序假设。
func (h *enterWiringHarness) waitChain(t *testing.T) {
	t.Helper()
	if err := h.pool.ReleaseTimeout(5 * time.Second); err != nil {
		t.Fatalf("async enter chain did not finish: %v", err)
	}
}

// 写会话记录的两条路都要带本连接的会话代次(docs/design/gate-online-identity.md §10.4「断线通知」):首登 / 顶号走 SetSession,
// 短线重连走 Reconnect。带丢了记录就是 0,player_locator 不再比代次,同号旧连接迟到的断线又能把新会话转成 DISCONNECTING。
// wiringPlayers / wiringRecord / runEnterGame 见 entergame_login_generation_test.go。
func TestEnterGame_SessionIncarnationReachesTheSessionRecord(t *testing.T) {
	t.Run("set session", func(t *testing.T) {
		h := newEnterWiringHarness(t, wiringPlayers(), nil)
		h.runEnterGame(t)
		if got := h.locator.lastSetSession.Load().GetSession().GetSessionIncarnation(); got != enterWiringIncarnation {
			t.Fatalf("SetSession session_incarnation = %d, want the connection's %d", got, enterWiringIncarnation)
		}
	})
	t.Run("reconnect", func(t *testing.T) {
		h := newEnterWiringHarness(t, wiringPlayers(), nil)
		h.locator.existing = wiringRecord(sessionmanager.StateDisconnecting)
		h.runEnterGame(t)
		if got := h.locator.lastReconnect.Load().GetSessionIncarnation(); got != enterWiringIncarnation {
			t.Fatalf("ReconnectRequest.session_incarnation = %d, want the connection's %d", got, enterWiringIncarnation)
		}
	})
}

// 写会话记录的两条路都要带本 login 所在区号(docs/design/login-queue-2026-05.md §8 / §14):
// 首登 / 顶号走 SetSession,短线重连走 Reconnect。AssignGate 重连免排队直接以 gate_zone_id 判定是否在本区。
func TestEnterGame_GateZoneIDReachesTheSessionRecord(t *testing.T) {
	const ownZone = uint32(7)
	t.Run("set session", func(t *testing.T) {
		h := newEnterWiringHarness(t, wiringPlayers(), nil)
		config.AppConfig.Node.ZoneId = ownZone
		h.runEnterGame(t)
		if got := h.locator.lastSetSession.Load().GetSession().GetGateZoneId(); got != ownZone {
			t.Fatalf("SetSession gate_zone_id = %d, want login zone %d", got, ownZone)
		}
	})
	t.Run("reconnect", func(t *testing.T) {
		h := newEnterWiringHarness(t, wiringPlayers(), nil)
		config.AppConfig.Node.ZoneId = ownZone
		h.locator.existing = wiringRecord(sessionmanager.StateDisconnecting)
		h.runEnterGame(t)
		if got := h.locator.lastReconnect.Load().GetGateZoneId(); got != ownZone {
			t.Fatalf("ReconnectRequest.gate_zone_id = %d, want login zone %d", got, ownZone)
		}
	})
}

// 未成年人当天的截止时刻要随会话记录写进 player_locator(docs/design/real-name-anti-addiction.md §5.4):它记在防沉迷会话账本里,
// 进游戏时取出;首登 / 顶号走 SetSession,短线重连走 Reconnect。带丢了,带着月卡断线的未成年人会被一直托管下去。
func TestEnterGame_MinorPlayDeadlineReachesTheSessionRecord(t *testing.T) {
	deadline := time.Now().Add(30 * time.Minute).Truncate(time.Millisecond)
	want := uint64(deadline.UnixMilli())
	// watch 打开防沉迷,并像 gate 上的 Login 那样把这条连接登记进账本(只带截止时刻)。
	watch := func(t *testing.T, h *enterWiringHarness, playDeadline time.Time) {
		t.Helper()
		ledger := nppa.NewLedger(h.rdb, loginsession.TTL())
		h.l.svcCtx.AntiAddiction = &svc.AntiAddiction{Ledger: ledger}
		if playDeadline.IsZero() {
			return
		}
		ref, _ := loginsession.RefOf(&pbbase.SessionDetails{
			SessionId: enterWiringSessionID, GateInstanceId: "gate-enter-wiring", SessionIncarnation: enterWiringIncarnation,
		})
		if err := ledger.Begin(context.Background(), ref.DeviceMember(), "", "", playDeadline); err != nil {
			t.Fatalf("seed ledger: %v", err)
		}
	}
	t.Run("set session", func(t *testing.T) {
		h := newEnterWiringHarness(t, wiringPlayers(), nil)
		watch(t, h, deadline)
		h.runEnterGame(t)
		if got := h.locator.lastSetSession.Load().GetSession().GetMinorPlayDeadlineMs(); got != want {
			t.Fatalf("SetSession minor_play_deadline_ms = %d, want the ledger's %d", got, want)
		}
	})
	t.Run("reconnect", func(t *testing.T) {
		h := newEnterWiringHarness(t, wiringPlayers(), nil)
		watch(t, h, deadline)
		h.locator.existing = wiringRecord(sessionmanager.StateDisconnecting)
		h.runEnterGame(t)
		if got := h.locator.lastReconnect.Load().GetMinorPlayDeadlineMs(); got != want {
			t.Fatalf("ReconnectRequest.minor_play_deadline_ms = %d, want the ledger's %d", got, want)
		}
	})
	// 账本里没有这条连接(成年人走平台渠道)或没有截止时刻:写 0,不限。
	t.Run("no deadline", func(t *testing.T) {
		h := newEnterWiringHarness(t, wiringPlayers(), nil)
		watch(t, h, time.Time{})
		h.runEnterGame(t)
		if got := h.locator.lastSetSession.Load().GetSession().GetMinorPlayDeadlineMs(); got != 0 {
			t.Fatalf("SetSession minor_play_deadline_ms = %d, want 0 for a connection without a deadline", got)
		}
	})
}
