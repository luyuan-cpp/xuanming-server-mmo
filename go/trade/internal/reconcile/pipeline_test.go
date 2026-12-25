package reconcile

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"trade/internal/data"

	assetpb "proto/common/asset"

	"shared/assetop"
)

// 资产管线的纯单测:不连库、不发 RPC。这里只钉住装配(拒绝什么、挂上什么)——
// 真正的投递语义在 shared/assetop 的单测里,端到端在冒烟里。

// newTestRepo 建一个**没有连接池**的 outbox 仓库。任何真的碰数据库的调用都会 panic,
// 这正是我们要的:用例一旦越过了"碰库之前"的边界,测试会当场炸而不是悄悄通过。
func newTestRepo(t *testing.T) *data.AssetOpRepo {
	t.Helper()
	repo, err := data.NewAssetOpRepo(nil, time.Second)
	if err != nil {
		t.Fatalf("NewAssetOpRepo: %v", err)
	}
	return repo
}

// newTestCaller 建一个**带 Signer** 的 Caller。不能用 &assetop.Caller{}:没有 Signer 的
// Caller 正是 New 要拒的那种形态,拿它当基准会把缺口固化进回归基线。
func newTestCaller(t *testing.T) *assetop.Caller {
	t.Helper()
	signer, err := assetop.NewSigner("trade", strings.Repeat("k", assetop.MinSecretLen))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	return &assetop.Caller{Signer: signer}
}

// newTestPipeline 建一条装配完整的管线。
func newTestPipeline(t *testing.T) *Pipeline {
	t.Helper()
	p, err := New(Deps{Ops: newTestRepo(t), Caller: newTestCaller(t), Ledger: fakeLedger{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func TestNewRejectsIncompleteDeps(t *testing.T) {
	repo := newTestRepo(t)
	cases := []struct {
		name string
		deps Deps
		want error // nil 表示只要求"返回错误"
	}{
		{"缺 outbox 存储", Deps{Caller: newTestCaller(t)}, nil},
		{"缺 Caller(密钥未配)", Deps{Ops: repo}, ErrSignerMissing},
		// Caller 在但没带 Signer:Caller.Do 每次回 ErrNoSigner,decide 判 ActionRetry,
		// 于是每行无限重投、永不终结 —— 一条"收得下托管、就是投不出去"的管线。
		{"Caller 没带 Signer", Deps{Ops: repo, Caller: &assetop.Caller{}}, ErrSignerMissing},
		// 没有已提交账本:每笔终结都只能停在 AwaitDurable。
		{"缺已提交账本", Deps{Ops: repo, Caller: newTestCaller(t)}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := New(tc.deps)
			if err == nil {
				t.Fatal("应被拒绝")
			}
			if p != nil {
				t.Error("被拒绝时不能返回管线")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want errors.Is(..., %v)", err, tc.want)
			}
		})
	}
}

func TestNewAcceptsCompleteDeps(t *testing.T) {
	p, err := New(Deps{Ops: newTestRepo(t), Caller: newTestCaller(t), Ledger: fakeLedger{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p == nil {
		t.Fatal("应返回管线")
	}
}

// TestNilPipelineFailsInsteadOfPanicking:密钥缺失时 svc 把 Assets.Pipeline 留成 nil,
// 启动 / 停机 / 人工终结都会拿着这个 nil 调进来。必须以 ErrSignerMissing 返回,不 panic。
func TestNilPipelineFailsInsteadOfPanicking(t *testing.T) {
	var p *Pipeline
	if _, err := p.ResolveManually(context.Background(), assetop.ManualResolution{OpID: 1}); !errors.Is(err, ErrSignerMissing) {
		t.Errorf("空管线人工终结 err = %v, want errors.Is(..., ErrSignerMissing)", err)
	}
	p.Run(context.Background()) // 不得 panic,也不得阻塞(svc 的 wg 等的就是它返回)
}

// TestTradeStreamsAreTheTwoTradeStreams:I6 流独占 —— trade 只发这两条流的 seq。
// 多写一条(比如 GUILD_DEBIT)会让两个服务在同一条流上各自发号,seq 撞车。
func TestTradeStreamsAreTheTwoTradeStreams(t *testing.T) {
	got := TradeStreams()
	want := []assetpb.AssetOpStream{
		assetpb.AssetOpStream_ASSET_OP_STREAM_TRADE_DEBIT,
		assetpb.AssetOpStream_ASSET_OP_STREAM_TRADE_CREDIT,
	}
	if len(got) != len(want) {
		t.Fatalf("TradeStreams() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("TradeStreams()[%d] = %v, want %v", i, got[i], want[i])
		}
	}
	// 返回新切片:调用方改了不能影响下一个调用方。
	got[0] = assetpb.AssetOpStream_ASSET_OP_STREAM_UNSPECIFIED
	if TradeStreams()[0] != assetpb.AssetOpStream_ASSET_OP_STREAM_TRADE_DEBIT {
		t.Error("TradeStreams() 必须每次返回新切片")
	}
}

// TestLoopConstantsSatisfyAssetopValidation:循环参数与 scene 的 1024 seq 窗口、租约是一条
// 正确性证明。改坏其中一项(比如 Lease < OpBudget + 余量)会让同一行被两个副本同时处理。
func TestLoopConstantsSatisfyAssetopValidation(t *testing.T) {
	if _, err := New(Deps{Ops: newTestRepo(t), Caller: newTestCaller(t), Ledger: fakeLedger{}}); err != nil {
		t.Fatalf("本包的循环常量不被 assetop.NewLoop 接受: %v", err)
	}
	if loopOpBudget >= loopLease {
		t.Errorf("OpBudget(%v)必须显著小于 Lease(%v)", loopOpBudget, loopLease)
	}
	if CallTimeout >= loopOpBudget {
		t.Errorf("CallTimeout(%v)必须小于 OpBudget(%v),否则重查没有预算", CallTimeout, loopOpBudget)
	}
}

// TestManualResolverIsWiredIn:§4.38 的人工终结通道必须挂上 —— Loop.Manual 为 nil 时
// ResolveManually 只会回"manual resolver not configured",卡死的行(UNKNOWN 无限重排、玩家长期离线)
// 就没有任何受控的处置手段。这里用非法状态触发 assetop 的入参校验:能走到状态校验,
// 就说明没有在 Manual == nil 那一步被挡掉。
func TestManualResolverIsWiredIn(t *testing.T) {
	p := newTestPipeline(t)
	_, err := p.ResolveManually(context.Background(), assetop.ManualResolution{
		OpID: 1, Final: assetop.StatusPending, Operator: "ops", Reason: "test",
	})
	if err == nil {
		t.Fatal("PENDING 不是终结状态,应被拒绝")
	}
	if strings.Contains(err.Error(), "manual resolver not configured") {
		t.Errorf("Loop.Manual 没挂上:%v", err)
	}
}

// TestBindWorkOwner:重投分工(缺口清单第 25 条)绑得上 trade 的 outbox(AssetOpRepo 实现了 assetop.OwnedDueLister);
// owns 为 nil 拒绝,nil 管线回 ErrSignerMissing。绑定只记下判定,不碰库(newTestRepo 没有连接池,碰库会 panic)。
func TestBindWorkOwner(t *testing.T) {
	p := newTestPipeline(t)
	if err := p.BindWorkOwner(nil); err == nil {
		t.Fatal("owns 为 nil 必须拒绝:绑了分工却没有判定,扩副本时看不出分工没生效")
	}
	if err := p.BindWorkOwner(func(string) bool { return true }); err != nil {
		t.Fatalf("AssetOpRepo 实现了 OwnedDueLister,应绑得上: %v", err)
	}
	var nilPipeline *Pipeline
	if err := nilPipeline.BindWorkOwner(func(string) bool { return true }); !errors.Is(err, ErrSignerMissing) {
		t.Fatalf("nil 管线 err = %v, want errors.Is(..., ErrSignerMissing)", err)
	}
}
