package server

import (
	"context"
	"errors"
	"google.golang.org/protobuf/proto"
	"strings"
	"testing"
	"time"

	"player_inbox/internal/constants"
	"player_inbox/internal/inbox"

	inboxpb "proto/player_inbox"
	"shared/drainproof"
	"shared/rolefence"
	"shared/serverbase"
	"shared/serviceauth"

	"github.com/zeromicro/go-zero/core/logx/logtest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type fakeConsumer struct {
	err         error
	sawDeadline bool
}

const consumerFixtureSecret = "fixture-only-scene-inbox-signing-secret-000000"

type fakeBattleProducer struct {
	fakeConsumer
	calls int
}

func (f *fakeBattleProducer) EnqueueBattleSettlement(ctx context.Context, r *inboxpb.BattleSettlementInboxRequest) (*inboxpb.BattleSettlementInboxResponse, error) {
	f.calls++
	return &inboxpb.BattleSettlementInboxResponse{PlayerId: r.PlayerId, BattleId: r.BattleId, Seq: 42, State: inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING}, f.err
}
func (f *fakeBattleProducer) LookupBattleSettlement(ctx context.Context, r *inboxpb.BattleSettlementInboxRequest) (*inboxpb.BattleSettlementInboxResponse, error) {
	return f.EnqueueBattleSettlement(ctx, r)
}

func TestBattleProducerMethodsRequireIndependentSignatureAndBindReply(t *testing.T) {
	const secret = "fixture-only-match-inbox-secret-000000000000"
	store := &fakeBattleProducer{}
	s := newTestProducerServer(t, store, time.Second, secret)
	r := &inboxpb.BattleSettlementInboxRequest{PlayerId: 11, BattleId: 21, ExpectedOwnerAccount: "original", ExpectedOwnerRevision: 3, IssuedAtMs: 7, SettlementPayload: []byte{1}}
	method := inboxpb.PlayerInbox_EnqueueBattleSettlement_FullMethodName
	if _, err := s.EnqueueBattleSettlement(context.Background(), r); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("缺签名应拒: %v", err)
	}
	if err := serviceauth.Sign(method, r, "scene", consumerFixtureSecret, uint64(time.Now().UnixMilli())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueBattleSettlement(context.Background(), r); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Scene不能签Match生产入口: %v", err)
	}
	if err := serviceauth.Sign(method, r, "match", secret, uint64(time.Now().UnixMilli())); err != nil {
		t.Fatal(err)
	}
	changed := proto.Clone(r).(*inboxpb.BattleSettlementInboxRequest)
	changed.ExpectedOwnerRevision++
	if _, err := s.EnqueueBattleSettlement(context.Background(), changed); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("改owner原件应拒: %v", err)
	}
	if store.calls != 0 {
		t.Fatal("错误签名不得触存储")
	}
	resp, err := s.EnqueueBattleSettlement(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	v, err := serviceauth.New(map[string]string{"inbox": secret})
	if err != nil {
		t.Fatal(err)
	}
	if caller, err := v.Verify(context.Background(), method+"/reply", resp); err != nil || caller != "inbox" {
		t.Fatalf("回执签名无效: %s %v", caller, err)
	}
	digest, err := serviceauth.Digest(r)
	if err != nil || resp.RequestDigest != digest || resp.Seq != 42 {
		t.Fatal("回执未绑定原请求")
	}
	if _, err = s.LookupBattleSettlement(context.Background(), r); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Enqueue签名不能用于Lookup: %v", err)
	}
	method = inboxpb.PlayerInbox_LookupBattleSettlement_FullMethodName
	if err = serviceauth.Sign(method, r, "match", secret, uint64(time.Now().UnixMilli())); err != nil {
		t.Fatal(err)
	}
	if _, err = s.LookupBattleSettlement(context.Background(), r); err != nil {
		t.Fatal(err)
	}
}

func TestBattleProducerDistinguishesOriginalConflictFromUnknownFailure(t *testing.T) {
	const secret = "fixture-only-match-inbox-secret-000000000000"
	for _, tc := range []struct {
		name string
		err  error
		code codes.Code
	}{
		{"原件永久冲突", inbox.ErrBattleSettlementOriginal, codes.FailedPrecondition},
		{"角色冻结仍可恢复", inbox.ErrOriginalRole, codes.Unavailable},
		// 存储层对已删除角色按收据答或回 kPlayerInboxRoleRemoved(resultForRemovedRole),不再漏出这个错误;万一漏出也不当终局。
		{"漏出的角色已删除错误不当终局", inbox.ErrRoleRemoved, codes.Unavailable},
		{"未知SQL错误", errors.New("fixture DB error"), codes.Unavailable},
		{"提交取消仍未知", context.DeadlineExceeded, codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeBattleProducer{fakeConsumer: fakeConsumer{err: tc.err}}
			s := newTestProducerServer(t, store, time.Second, secret)
			for _, method := range []string{inboxpb.PlayerInbox_EnqueueBattleSettlement_FullMethodName, inboxpb.PlayerInbox_LookupBattleSettlement_FullMethodName} {
				req := &inboxpb.BattleSettlementInboxRequest{PlayerId: 11, BattleId: 21, ExpectedOwnerAccount: "original", ExpectedOwnerRevision: 3, IssuedAtMs: 7, SettlementPayload: []byte{1}}
				if err := serviceauth.Sign(method, req, "match", secret, uint64(time.Now().UnixMilli())); err != nil {
					t.Fatal(err)
				}
				var err error
				if method == inboxpb.PlayerInbox_EnqueueBattleSettlement_FullMethodName {
					_, err = s.EnqueueBattleSettlement(context.Background(), req)
				} else {
					_, err = s.LookupBattleSettlement(context.Background(), req)
				}
				if status.Code(err) != tc.code {
					t.Fatalf("原分类=%s，期望=%s", status.Code(err), tc.code)
				}
			}
		})
	}
}

// TestBattleProducerUnavailableWithoutMatchKey 钉住 B-2(2026-10-30):Match 结算密钥缺失或不足 32 字节时
// 生产面零值、Ready()=false,两个 Battle 方法即使带着「正确」签名也回 Unavailable,且不触存储;
// 不能借 Scene 的消费签名过这一面。环境变量不再被构造函数读取,设了也不影响零值生产面。
func TestBattleProducerUnavailableWithoutMatchKey(t *testing.T) {
	const secret = "fixture-only-match-inbox-secret-000000000000"
	t.Setenv(MatchProducerSecretEnv, secret) // 构造函数不读环境变量:设了也必须仍是未装配
	for _, raw := range []string{"", "  ", "short-match-secret"} {
		if p, err := NewMatchProducer(raw); err == nil || p.Ready() {
			t.Fatalf("密钥 %q 应构造失败且未就绪: ready=%v err=%v", raw, p.Ready(), err)
		}
	}
	if p, err := NewMatchProducer(secret); err != nil || !p.Ready() {
		t.Fatalf("有效密钥应就绪: ready=%v err=%v", p.Ready(), err)
	}
	store := &fakeBattleProducer{}
	s := newTestConsumer(t, store, time.Second)
	for _, method := range []string{inboxpb.PlayerInbox_EnqueueBattleSettlement_FullMethodName, inboxpb.PlayerInbox_LookupBattleSettlement_FullMethodName} {
		for _, caller := range []struct{ name, secret string }{{"match", secret}, {"scene", consumerFixtureSecret}} {
			req := &inboxpb.BattleSettlementInboxRequest{PlayerId: 11, BattleId: 21, ExpectedOwnerAccount: "original", ExpectedOwnerRevision: 3, IssuedAtMs: 7, SettlementPayload: []byte{1}}
			if err := serviceauth.Sign(method, req, caller.name, caller.secret, uint64(time.Now().UnixMilli())); err != nil {
				t.Fatal(err)
			}
			var err error
			if method == inboxpb.PlayerInbox_EnqueueBattleSettlement_FullMethodName {
				_, err = s.EnqueueBattleSettlement(context.Background(), req)
			} else {
				_, err = s.LookupBattleSettlement(context.Background(), req)
			}
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("%s 由 %s 签名,生产面未装配时应回 Unavailable: %v", method, caller.name, err)
			}
		}
	}
	if store.calls != 0 {
		t.Fatal("生产面未装配不得触存储")
	}
}

func newTestConsumer(t *testing.T, store ConsumerStore, budget time.Duration) *PlayerInboxServer {
	t.Helper()
	return newTestServer(t, store, budget, MatchProducer{})
}

// newTestProducerServer 装配带 Match 结算生产面的服务端(密钥由用例显式传入,不经环境变量)。
func newTestProducerServer(t *testing.T, store ConsumerStore, budget time.Duration, matchSecret string) *PlayerInboxServer {
	t.Helper()
	producer, err := NewMatchProducer(matchSecret)
	if err != nil {
		t.Fatal(err)
	}
	return newTestServer(t, store, budget, producer)
}

func newTestServer(t *testing.T, store ConsumerStore, budget time.Duration, producer MatchProducer) *PlayerInboxServer {
	t.Helper()
	scene, err := NewSceneCaller(consumerFixtureSecret)
	if err != nil {
		t.Fatal(err)
	}
	return NewPlayerInboxServer(store, budget, scene, producer)
}
func callFetch(t *testing.T, server *PlayerInboxServer, request *inboxpb.FetchPlayerInboxRequest) (*inboxpb.FetchPlayerInboxResponse, error) {
	t.Helper()
	if err := serviceauth.Sign("/player_inbox.PlayerInbox/FetchItems", request, "scene", consumerFixtureSecret, uint64(time.Now().UnixMilli())); err != nil {
		t.Fatal(err)
	}
	return server.FetchItems(context.Background(), request)
}
func callAck(t *testing.T, server *PlayerInboxServer, request *inboxpb.AckPlayerInboxRequest) (*inboxpb.AckPlayerInboxResponse, error) {
	t.Helper()
	if err := serviceauth.Sign("/player_inbox.PlayerInbox/AckItems", request, "scene", consumerFixtureSecret, uint64(time.Now().UnixMilli())); err != nil {
		t.Fatal(err)
	}
	return server.AckItems(context.Background(), request)
}

func TestConsumerRejectsUnsignedAndChangedOriginalRequest(t *testing.T) {
	store := &fakeConsumer{}
	server := newTestConsumer(t, store, time.Second)
	request := &inboxpb.FetchPlayerInboxRequest{PlayerId: 7}
	if _, err := server.FetchItems(context.Background(), request); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("缺场景签名应拒绝: %v", err)
	}
	if err := serviceauth.Sign("/player_inbox.PlayerInbox/FetchItems", request, "scene", consumerFixtureSecret, uint64(time.Now().UnixMilli())); err != nil {
		t.Fatal(err)
	}
	request.PlayerId = 8
	if _, err := server.FetchItems(context.Background(), request); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("原请求被修改应拒绝: %v", err)
	}
	if store.sawDeadline {
		t.Fatal("验签失败不得进入存储")
	}
}

func (f *fakeConsumer) Fetch(ctx context.Context, req *inboxpb.FetchPlayerInboxRequest) (*inboxpb.FetchPlayerInboxResponse, error) {
	_, f.sawDeadline = ctx.Deadline()
	if f.err != nil {
		return nil, f.err
	}
	return &inboxpb.FetchPlayerInboxResponse{PlayerId: req.GetPlayerId(), Fence: inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_NO_STREAM}, nil
}

func (f *fakeConsumer) Ack(ctx context.Context, req *inboxpb.AckPlayerInboxRequest) (*inboxpb.AckPlayerInboxResponse, error) {
	_, f.sawDeadline = ctx.Deadline()
	if f.err != nil {
		return nil, f.err
	}
	return &inboxpb.AckPlayerInboxResponse{PlayerId: req.GetPlayerId()}, nil
}

// TestConsumerServerFoldsFaultsInBand:存储故障 in-band 回 kPlayerInboxStoreUnavailable 并原样回显关联字段
// (scene 靠 player_id + domain + correlation_id 找回在途状态,设计 §7.11);gRPC 层永不报错。
func TestConsumerServerFoldsFaultsInBand(t *testing.T) {
	logtest.Discard(t)
	store := &fakeConsumer{err: errors.New("db down")}
	s := newTestConsumer(t, store, 2500*time.Millisecond)
	fetch, err := callFetch(t, s, &inboxpb.FetchPlayerInboxRequest{
		PlayerId: 7, Domain: inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_GM_SANCTION, CorrelationId: 11,
	})
	if err != nil || fetch.GetErrorMessage().GetId() != constants.ErrStoreUnavailable ||
		fetch.GetPlayerId() != 7 || fetch.GetCorrelationId() != 11 || fetch.GetDomain() == 0 {
		t.Fatalf("FetchItems = %+v, %v", fetch, err)
	}
	if !store.sawDeadline {
		t.Fatal("请求应带整请求预算截止时间")
	}
	ack, err := callAck(t, s, &inboxpb.AckPlayerInboxRequest{PlayerId: 7, CorrelationId: 12})
	if err != nil || ack.GetErrorMessage().GetId() != constants.ErrStoreUnavailable || ack.GetCorrelationId() != 12 {
		t.Fatalf("AckItems = %+v, %v", ack, err)
	}

	store.err = nil
	fetch, err = callFetch(t, s, &inboxpb.FetchPlayerInboxRequest{PlayerId: 8})
	if err != nil || fetch.GetErrorMessage() != nil || fetch.GetFence() != inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_NO_STREAM {
		t.Fatalf("成功路径应原样透传: %+v, %v", fetch, err)
	}
}

// 规格 §3.4:角色身份这一次核不过、目录读不到都不是故障:带内回非故障 tip,fence 留空,scene 退避重试。
// 这两条路径要么没开事务、要么已回滚,没有结局未知,排空证明不能 Hold。真正的存储故障照旧是故障。
func TestConsumerServerRoleNotVerifiedIsNotAFault(t *testing.T) {
	logtest.Discard(t)
	domain := inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_GM_SANCTION
	for name, cause := range map[string]error{
		"冻结或归属变了": inbox.ErrOriginalRole,
		"角色已删除":   inbox.ErrRoleRemoved,
		"目录读不到":   errors.Join(rolefence.ErrUnavailable, errors.New("data_service down")),
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestConsumer(t, &fakeConsumer{err: cause}, time.Second)
			gate := drainproof.New()
			admission := serverbase.RootAdmission(gate)
			out, err := admission(context.Background(), &inboxpb.FetchPlayerInboxRequest{PlayerId: 7, Domain: domain, CorrelationId: 11}, &grpc.UnaryServerInfo{FullMethod: "/player_inbox.PlayerInbox/FetchItems"}, func(_ context.Context, req any) (any, error) {
				return callFetch(t, s, req.(*inboxpb.FetchPlayerInboxRequest))
			})
			if err != nil {
				t.Fatal(err)
			}
			fetch := out.(*inboxpb.FetchPlayerInboxResponse)
			if fetch.GetErrorMessage().GetId() != constants.ErrStaleOwner || fetch.GetPlayerId() != 7 || fetch.GetDomain() != domain || fetch.GetCorrelationId() != 11 {
				t.Fatalf("FetchItems = %+v", fetch)
			}
			if fetch.GetFence() != inboxpb.PlayerInboxFenceVerdict_PLAYER_INBOX_FENCE_UNSPECIFIED {
				t.Fatalf("fence 要留空,否则 scene 会当成围栏判决: %v", fetch.GetFence())
			}
			if serverbase.TipVerdict(fetch.GetErrorMessage().GetId()) == serverbase.VerdictFault {
				t.Fatal("不能是故障码")
			}
			out, err = admission(context.Background(), &inboxpb.AckPlayerInboxRequest{PlayerId: 7, Domain: domain, CorrelationId: 12}, &grpc.UnaryServerInfo{FullMethod: "/player_inbox.PlayerInbox/AckItems"}, func(_ context.Context, req any) (any, error) {
				return callAck(t, s, req.(*inboxpb.AckPlayerInboxRequest))
			})
			if err != nil {
				t.Fatal(err)
			}
			ack := out.(*inboxpb.AckPlayerInboxResponse)
			if ack.GetErrorMessage().GetId() != constants.ErrStaleOwner || ack.GetCorrelationId() != 12 {
				t.Fatalf("AckItems = %+v", ack)
			}
			gate.CloseAdmission()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := gate.Wait(ctx); err != nil {
				t.Fatalf("排空证明不该 Hold: %v", err)
			}
		})
	}
}

// 真正的存储故障结局可能未知,照旧是故障码,排空证明要 Hold。
func TestConsumerServerStoreFaultStillHoldsDrain(t *testing.T) {
	logtest.Discard(t)
	s := newTestConsumer(t, &fakeConsumer{err: errors.New("db down")}, time.Second)
	gate := drainproof.New()
	if _, err := serverbase.RootAdmission(gate)(context.Background(), &inboxpb.FetchPlayerInboxRequest{PlayerId: 7}, &grpc.UnaryServerInfo{FullMethod: "/player_inbox.PlayerInbox/FetchItems"}, func(_ context.Context, req any) (any, error) {
		return callFetch(t, s, req.(*inboxpb.FetchPlayerInboxRequest))
	}); err != nil {
		t.Fatal(err)
	}
	gate.CloseAdmission()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := gate.Wait(ctx); !errors.Is(err, drainproof.ErrHold) {
		t.Fatalf("存储故障要 Hold: %v", err)
	}
}

// TestConsumerServerFaultLogsUseSceneNodeIDKey 是评审 R5 的回归:Fetch / Ack 故障的 ERROR 日志用 scene_node_id= 这个键,
// 与围栏 / Ack 异常日志、告警描述(player-inbox-alerts.yaml)和 runbook 同一写法 —— 值班按 |= "scene_node_id=9"
// 查 Loki 时不会漏掉这两条。原实现写的是 scene_node=。
func TestConsumerServerFaultLogsUseSceneNodeIDKey(t *testing.T) {
	logs := logtest.NewCollector(t)
	s := newTestConsumer(t, &fakeConsumer{err: errors.New("db down")}, 2500*time.Millisecond)
	domain := inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_SCENE_GM_SANCTION
	if _, err := callFetch(t, s, &inboxpb.FetchPlayerInboxRequest{PlayerId: 7, Domain: domain, SceneNodeId: 9}); err != nil {
		t.Fatal(err)
	}
	if _, err := callAck(t, s, &inboxpb.AckPlayerInboxRequest{PlayerId: 7, Domain: domain, SceneNodeId: 9}); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	for _, want := range []string{"FetchItems failed", "AckItems failed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("日志缺 %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "scene_node_id=9"); n != 2 {
		t.Fatalf("两条故障日志都应带 scene_node_id=9,找到 %d 处:\n%s", n, out)
	}
	if strings.Contains(out, "scene_node=") {
		t.Fatalf("不应再出现 scene_node= 这个键:\n%s", out)
	}
}

type fakeGiftCreditStore struct {
	fakeConsumer
	calls int
}

func (f *fakeGiftCreditStore) EnqueueCosmeticGiftCredit(ctx context.Context, r *inboxpb.CosmeticGiftCreditInboxRequest) (*inboxpb.CosmeticGiftCreditInboxResponse, error) {
	f.calls++
	_, f.sawDeadline = ctx.Deadline()
	if f.err != nil {
		return nil, f.err
	}
	return &inboxpb.CosmeticGiftCreditInboxResponse{RecipientPlayerId: r.GetRecipientPlayerId(), GiftId: 31, Seq: 42, Created: true, State: inboxpb.PlayerInboxItemState_PLAYER_INBOX_ITEM_PENDING}, nil
}

func giftCreditFixture() *inboxpb.CosmeticGiftCreditInboxRequest {
	payload, err := proto.Marshal(&inboxpb.CosmeticGiftCreditPayload{GiftId: 31, SenderPlayerId: 5, TargetKind: 5, TargetIdU32: 1, PaidDiamond: 80})
	if err != nil {
		panic(err)
	}
	return &inboxpb.CosmeticGiftCreditInboxRequest{RecipientPlayerId: 11, IssuedAtMs: 7, CreditPayload: payload}
}

// 赠礼入账只认 scene 对这个方法的签名(设计 §2.5 第 1 条)。回执绑定请求摘要、由收件箱用 scene 密钥以 "inbox" 签名:
// scene 凭回执决定退不退灵石,伪造的「角色已删除」会让送礼方白拿一次退款。
func TestGiftCreditRequiresSceneProofAndSignsTheReceipt(t *testing.T) {
	store := &fakeGiftCreditStore{}
	s := newTestConsumer(t, store, time.Second)
	method := inboxpb.PlayerInbox_EnqueueCosmeticGiftCredit_FullMethodName
	now := uint64(time.Now().UnixMilli())
	r := giftCreditFixture()
	if _, err := s.EnqueueCosmeticGiftCredit(context.Background(), r); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("缺签名应拒: %v", err)
	}
	if err := serviceauth.Sign(method, r, "match", "fixture-only-match-inbox-secret-000000000000", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueCosmeticGiftCredit(context.Background(), r); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Match 的密钥签不了赠礼入账: %v", err)
	}
	if err := serviceauth.Sign("/player_inbox.PlayerInbox/FetchItems", r, "scene", consumerFixtureSecret, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueCosmeticGiftCredit(context.Background(), r); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("给别的方法的 scene 签名不能拿来入箱: %v", err)
	}
	if err := serviceauth.Sign(method, r, "scene", consumerFixtureSecret, now); err != nil {
		t.Fatal(err)
	}
	changed := proto.Clone(r).(*inboxpb.CosmeticGiftCreditInboxRequest)
	changed.IssuedAtMs++
	if _, err := s.EnqueueCosmeticGiftCredit(context.Background(), changed); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("改了正文应拒: %v", err)
	}
	withSession := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-session-detail-bin", "client"))
	if _, err := s.EnqueueCosmeticGiftCredit(withSession, r); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("带客户端会话的调用应拒: %v", err)
	}
	if store.calls != 0 {
		t.Fatal("验签不过不得触存储")
	}
	resp, err := s.EnqueueCosmeticGiftCredit(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if !store.sawDeadline {
		t.Fatal("入箱应带整请求预算截止时间")
	}
	v, err := serviceauth.New(map[string]string{"inbox": consumerFixtureSecret})
	if err != nil {
		t.Fatal(err)
	}
	if caller, err := v.Verify(context.Background(), method+"/reply", resp); err != nil || caller != "inbox" {
		t.Fatalf("回执签名无效: %s %v", caller, err)
	}
	digest, err := serviceauth.Digest(r)
	if err != nil || resp.GetRequestDigest() != digest || resp.GetSeq() != 42 || !resp.GetCreated() {
		t.Fatalf("回执未绑定原请求: %+v", resp)
	}
}

// 做不出结论的失败都没有回执,scene 当结局未知重投,不会据此退款。状态码分两种:角色这一次核不过回 Aborted,
// 事务没开或已回滚,排空证明不能 Hold(冻结是常态,Hold 不会自己清零);存储故障、超时回 Unavailable,结局可能未知,照旧 Hold。
func TestGiftCreditFailuresCarryNoReceipt(t *testing.T) {
	logtest.Discard(t)
	for _, tc := range []struct {
		name string
		err  error
		code codes.Code
		hold bool
	}{
		{"受赠方冻结", inbox.ErrOriginalRole, codes.Aborted, false},
		{"角色目录读不到", rolefence.ErrUnavailable, codes.Aborted, false},
		{"库故障", errors.New("fixture DB error"), codes.Unavailable, true},
		{"预算用尽", context.DeadlineExceeded, codes.Unavailable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeGiftCreditStore{fakeConsumer: fakeConsumer{err: tc.err}}
			s := newTestConsumer(t, store, time.Second)
			r := giftCreditFixture()
			if err := serviceauth.Sign(inboxpb.PlayerInbox_EnqueueCosmeticGiftCredit_FullMethodName, r, "scene", consumerFixtureSecret,
				uint64(time.Now().UnixMilli())); err != nil {
				t.Fatal(err)
			}
			gate := drainproof.New()
			var resp *inboxpb.CosmeticGiftCreditInboxResponse
			_, err := serverbase.RootAdmission(gate)(context.Background(), r,
				&grpc.UnaryServerInfo{FullMethod: inboxpb.PlayerInbox_EnqueueCosmeticGiftCredit_FullMethodName},
				func(ctx context.Context, req any) (any, error) {
					var callErr error
					resp, callErr = s.EnqueueCosmeticGiftCredit(ctx, req.(*inboxpb.CosmeticGiftCreditInboxRequest))
					return resp, callErr
				})
			if status.Code(err) != tc.code || resp != nil {
				t.Fatalf("应回 %v 且不带回执: resp=%+v err=%v", tc.code, resp, err)
			}
			gate.CloseAdmission()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if waitErr := gate.Wait(ctx); errors.Is(waitErr, drainproof.ErrHold) != tc.hold || (!tc.hold && waitErr != nil) {
				t.Fatalf("排空结果 = %v, want hold=%t", waitErr, tc.hold)
			}
		})
	}
}

// scene 密钥缺失或太短时构造失败;零值调用面让赠礼入账回 Unavailable,不触存储。
func TestGiftCreditUnavailableWithoutSceneKey(t *testing.T) {
	for _, raw := range []string{"", "   ", "short-scene-secret"} {
		if _, err := NewSceneCaller(raw); err == nil {
			t.Fatalf("密钥 %q 应构造失败", raw)
		}
	}
	store := &fakeGiftCreditStore{}
	s := NewPlayerInboxServer(store, time.Second, SceneCaller{}, MatchProducer{})
	r := giftCreditFixture()
	if err := serviceauth.Sign(inboxpb.PlayerInbox_EnqueueCosmeticGiftCredit_FullMethodName, r, "scene", consumerFixtureSecret,
		uint64(time.Now().UnixMilli())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueCosmeticGiftCredit(context.Background(), r); status.Code(err) != codes.Unavailable || store.calls != 0 {
		t.Fatalf("未装配应回 Unavailable 且不触存储: %v calls=%d", err, store.calls)
	}
}
