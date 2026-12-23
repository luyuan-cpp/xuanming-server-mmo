// Package server 是 player_inbox 的 gRPC 适配层:PlayerInbox(scene 调 Fetch / Ack 与好友赠礼入账,Match 调 Battle 结算)
// 与 PlayerInboxAdmin(运维)。
// 只做「套整请求预算 → 调 inbox / logic → 故障折成 in-band kPlayerInboxStoreUnavailable」,不含业务判定。
//
// 错误码规定(设计 §1.4):所有响应只用 TipInfoMessage error_message,不带 uint32 error_code;
// handler 一律 `return resp, nil`,由 serverbase 拦截器按 Tip.xlsx 的 fault 列定性。
// 例外:运维口令不对由 AdminAuthInterceptor 回 gRPC PermissionDenied(设计 §11.4 验收)。
package server

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"player_inbox/internal/constants"
	"player_inbox/internal/inbox"

	base "proto/common/base"
	inboxpb "proto/player_inbox"
	"shared/accountdirectory"
	"shared/rolefence"
	"shared/serviceauth"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// ConsumerStore 是 scene 侧协议需要的存储能力(*inbox.Store 实现它)。
type ConsumerStore interface {
	Fetch(ctx context.Context, req *inboxpb.FetchPlayerInboxRequest) (*inboxpb.FetchPlayerInboxResponse, error)
	Ack(ctx context.Context, req *inboxpb.AckPlayerInboxRequest) (*inboxpb.AckPlayerInboxResponse, error)
}

// PlayerInboxServer 实现 inboxpb.PlayerInboxServer。
type PlayerInboxServer struct {
	inboxpb.UnimplementedPlayerInboxServer
	store    ConsumerStore
	budget   time.Duration
	scene    SceneCaller
	producer MatchProducer
}

// SceneCaller 是 scene 调用面的验签与回执签名材料。FetchItems、AckItems 与 EnqueueCosmeticGiftCredit 都由 scene 用
// 同一把密钥(accountdirectory.SceneSecretEnv)按方法签名;赠礼入账的回执也用它签,调用方名 "inbox"
// (scene 据回执退不退灵石,回执必须验得了真)。零值 = 未装配:这三个方法回 Unavailable。
type SceneCaller struct {
	verifier *serviceauth.Verifier
	secret   string
}

// NewSceneCaller 用 scene 密钥原文构造。缺失或去掉首尾空白后不足 32 字节返回错误。
func NewSceneCaller(rawSecret string) (SceneCaller, error) {
	secret := strings.TrimSpace(rawSecret)
	verifier, err := serviceauth.New(map[string]string{"scene": secret})
	if err != nil {
		return SceneCaller{}, errors.New("inbox: the scene admission signing secret is missing or shorter than 32 bytes")
	}
	return SceneCaller{verifier: verifier, secret: secret}, nil
}

// NewSceneCallerFromEnv 从环境变量读 scene 密钥(装配层用,缺失即拒启:没有它收件箱对 scene 毫无用处)。
func NewSceneCallerFromEnv() (SceneCaller, error) {
	return NewSceneCaller(os.Getenv(accountdirectory.SceneSecretEnv))
}

// MatchProducerSecretEnv 是 Match 结算生产面(EnqueueBattleSettlement / LookupBattleSettlement)签名密钥的环境变量名。
// K8s 只在全球匹配启用时注入(k8s_deploy.ps1 Add-PlayerInboxMatchSecretEnv,Secret domain-service-secrets 的 player-inbox-match)。
const MatchProducerSecretEnv = "MMORPG_PLAYER_INBOX_SECRET_MATCH"

// MatchProducer 是 Match 结算生产面的验签与回执签名材料。零值 = 未装配:两个方法一律回 Unavailable。
// 由装配层(player_inbox.go)构造后传给 NewPlayerInboxServer;构造函数不读环境变量。
type MatchProducer struct {
	verifier *serviceauth.Verifier
	secret   string
}

// NewMatchProducer 用 Match 专用密钥原文构造。缺失或去掉首尾空白后不足 32 字节返回错误;
// 专用面缺 key 只拒这一面,不能把 Scene / GM 密钥借给 Match。
func NewMatchProducer(rawSecret string) (MatchProducer, error) {
	verifier, err := serviceauth.New(map[string]string{"match": rawSecret})
	if err != nil {
		return MatchProducer{}, err
	}
	return MatchProducer{verifier: verifier, secret: rawSecret}, nil
}

// Ready 报告 Match 结算生产面是否已装配签名密钥。
func (p MatchProducer) Ready() bool { return p.verifier != nil }

// NewPlayerInboxServer。budget 是整请求 I/O 预算(config.RequestBudget,= Timeout − 回包余量);
// producer 为零值时 Battle 结算两个方法回 Unavailable(装配层 resolveMatchProducer 已据此打日志并把 gauge 置 0)。
func NewPlayerInboxServer(store ConsumerStore, budget time.Duration, scene SceneCaller, producer MatchProducer) *PlayerInboxServer {
	return &PlayerInboxServer{store: store, budget: budget, scene: scene, producer: producer}
}

func (s *PlayerInboxServer) authorize(ctx context.Context, method string, request proto.Message) error {
	if md, ok := metadata.FromIncomingContext(ctx); ok && len(md.Get("x-session-detail-bin")) != 0 {
		return status.Error(codes.PermissionDenied, "this inbox method only accepts internal scene calls")
	}
	if s.scene.verifier == nil {
		return status.Error(codes.Unavailable, "the scene signature verifier of the inbox is not configured")
	}
	caller, err := s.scene.verifier.Verify(ctx, method, request)
	if err != nil || caller != "scene" {
		return status.Error(codes.PermissionDenied, "invalid scene proof for the inbox")
	}
	return nil
}

func storeUnavailable() *base.TipInfoMessage {
	return &base.TipInfoMessage{Id: constants.ErrStoreUnavailable}
}

// roleNotVerified 判这次失败是不是角色身份这一次核不过:冻结、归属或入场登记变了,或者目录读不到。
// 这时要么还没开事务,要么事务已经回滚,没有结局未知,所以回非故障 tip,scene 照样退避重试。
// 回故障 tip 的话 PublicationAdmission 会把排空证明打成 Hold。真正的存储故障不在此列。
func roleNotVerified(err error) *base.TipInfoMessage {
	if errors.Is(err, inbox.ErrOriginalRole) || errors.Is(err, rolefence.ErrUnavailable) {
		return &base.TipInfoMessage{Id: constants.ErrStaleOwner}
	}
	return nil
}

// withBudget 给一次请求的全部 I/O 套同一个更早的截止时间:依赖变慢时先在预算内 in-band 回故障码,
// 不让 go-zero 的超时拦截器抢先回 DeadlineExceeded(同 trade P1-9)。
func withBudget(ctx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	if budget <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, budget)
}

// FetchItems 按 seq 升序拉 PENDING 条目并推进围栏(设计 §7.8)。
func (s *PlayerInboxServer) FetchItems(ctx context.Context, in *inboxpb.FetchPlayerInboxRequest) (*inboxpb.FetchPlayerInboxResponse, error) {
	if err := s.authorize(ctx, "/player_inbox.PlayerInbox/FetchItems", in); err != nil {
		return nil, err
	}
	ctx, cancel := withBudget(ctx, s.budget)
	defer cancel()
	resp, err := s.store.Fetch(ctx, in)
	if tip := roleNotVerified(err); tip != nil {
		logx.WithContext(ctx).Infof("[player_inbox] FetchItems role not verified player=%d domain=%d epoch=%d scene_node_id=%d: %v",
			in.GetPlayerId(), in.GetDomain(), in.GetOwnerEpoch(), in.GetSceneNodeId(), err)
		return &inboxpb.FetchPlayerInboxResponse{
			ErrorMessage: tip,
			PlayerId:     in.GetPlayerId(), Domain: in.GetDomain(), CorrelationId: in.GetCorrelationId(),
		}, nil
	}
	if err != nil {
		logx.WithContext(ctx).Errorf("[player_inbox] FetchItems failed player=%d domain=%d epoch=%d scene_node_id=%d: %v",
			in.GetPlayerId(), in.GetDomain(), in.GetOwnerEpoch(), in.GetSceneNodeId(), err)
		return &inboxpb.FetchPlayerInboxResponse{
			ErrorMessage: storeUnavailable(),
			PlayerId:     in.GetPlayerId(), Domain: in.GetDomain(), CorrelationId: in.GetCorrelationId(),
		}, nil
	}
	return resp, nil
}

// AckItems 登记消费方已落盘的结局(设计 §7.7)。
func (s *PlayerInboxServer) AckItems(ctx context.Context, in *inboxpb.AckPlayerInboxRequest) (*inboxpb.AckPlayerInboxResponse, error) {
	if err := s.authorize(ctx, "/player_inbox.PlayerInbox/AckItems", in); err != nil {
		return nil, err
	}
	ctx, cancel := withBudget(ctx, s.budget)
	defer cancel()
	resp, err := s.store.Ack(ctx, in)
	if tip := roleNotVerified(err); tip != nil {
		logx.WithContext(ctx).Infof("[player_inbox] AckItems role not verified player=%d domain=%d epoch=%d decisions=%d scene_node_id=%d: %v",
			in.GetPlayerId(), in.GetDomain(), in.GetOwnerEpoch(), len(in.GetDecisions()), in.GetSceneNodeId(), err)
		return &inboxpb.AckPlayerInboxResponse{
			ErrorMessage: tip,
			PlayerId:     in.GetPlayerId(), Domain: in.GetDomain(), CorrelationId: in.GetCorrelationId(),
		}, nil
	}
	if err != nil {
		logx.WithContext(ctx).Errorf("[player_inbox] AckItems failed player=%d domain=%d epoch=%d decisions=%d scene_node_id=%d: %v",
			in.GetPlayerId(), in.GetDomain(), in.GetOwnerEpoch(), len(in.GetDecisions()), in.GetSceneNodeId(), err)
		return &inboxpb.AckPlayerInboxResponse{
			ErrorMessage: storeUnavailable(),
			PlayerId:     in.GetPlayerId(), Domain: in.GetDomain(), CorrelationId: in.GetCorrelationId(),
		}, nil
	}
	return resp, nil
}

type battleSettlementStore interface {
	EnqueueBattleSettlement(context.Context, *inboxpb.BattleSettlementInboxRequest) (*inboxpb.BattleSettlementInboxResponse, error)
	LookupBattleSettlement(context.Context, *inboxpb.BattleSettlementInboxRequest) (*inboxpb.BattleSettlementInboxResponse, error)
}

func (s *PlayerInboxServer) EnqueueBattleSettlement(ctx context.Context, in *inboxpb.BattleSettlementInboxRequest) (*inboxpb.BattleSettlementInboxResponse, error) {
	return s.battleSettlement(ctx, in, true)
}
func (s *PlayerInboxServer) LookupBattleSettlement(ctx context.Context, in *inboxpb.BattleSettlementInboxRequest) (*inboxpb.BattleSettlementInboxResponse, error) {
	return s.battleSettlement(ctx, in, false)
}
func (s *PlayerInboxServer) battleSettlement(ctx context.Context, in *inboxpb.BattleSettlementInboxRequest, enqueue bool) (*inboxpb.BattleSettlementInboxResponse, error) {
	method := inboxpb.PlayerInbox_LookupBattleSettlement_FullMethodName
	if enqueue {
		method = inboxpb.PlayerInbox_EnqueueBattleSettlement_FullMethodName
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok && len(md.Get("x-session-detail-bin")) != 0 {
		return nil, status.Error(codes.PermissionDenied, "settlement production is only allowed for internal Match calls")
	}
	if !s.producer.Ready() {
		return nil, status.Error(codes.Unavailable, "the Match settlement secret is not configured")
	}
	caller, err := s.producer.verifier.Verify(ctx, method, in)
	if err != nil || caller != "match" {
		return nil, status.Error(codes.PermissionDenied, "invalid Match proof for the settlement original")
	}
	store, ok := s.store.(battleSettlementStore)
	if !ok {
		return nil, status.Error(codes.Unavailable, "the settlement store is not configured")
	}
	digest, err := serviceauth.Digest(in)
	if err != nil {
		return nil, err
	}
	call, cancel := withBudget(ctx, s.budget)
	defer cancel()
	var resp *inboxpb.BattleSettlementInboxResponse
	if enqueue {
		resp, err = store.EnqueueBattleSettlement(call, in)
	} else {
		resp, err = store.LookupBattleSettlement(call, in)
	}
	if err != nil || resp == nil {
		if errors.Is(err, inbox.ErrBattleSettlementOriginal) {
			logx.Error("metric=inbox_battle_original_rejected reason=original_conflict")
			return nil, status.Error(codes.FailedPrecondition, "the settlement original has a permanent conflict")
		}
		logx.Error("metric=inbox_battle_receipt_unconfirmed reason=storage_or_transport")
		return nil, status.Error(codes.Unavailable, "the original settlement receipt is not confirmed yet")
	}
	resp.RequestDigest = digest
	if err = serviceauth.Sign(method+"/reply", resp, "inbox", s.producer.secret, uint64(time.Now().UnixMilli())); err != nil {
		return nil, status.Error(codes.Unavailable, "cannot sign the settlement receipt")
	}
	return resp, nil
}

type giftCreditStore interface {
	EnqueueCosmeticGiftCredit(context.Context, *inboxpb.CosmeticGiftCreditInboxRequest) (*inboxpb.CosmeticGiftCreditInboxResponse, error)
}

// EnqueueCosmeticGiftCredit 是送礼方所在的 scene 投好友赠礼入账的入口
// (docs/design/fair-monetization-v2-asset-seams.md §2.5 第 1 条):验 scene 签名 → 套整请求预算入箱 → 回执绑定请求摘要并签名。
// 业务结局在回执的 error_message 里。做不出结论时回 gRPC 错误、不带回执:角色这一次核不过(冻结、目录读不到)回 Aborted,
// 存储故障与超时回 Unavailable。scene 对两种一视同仁,当结局未知、退避重投(§2.3「结局映射」),同一张礼单最多入箱一次。
func (s *PlayerInboxServer) EnqueueCosmeticGiftCredit(ctx context.Context, in *inboxpb.CosmeticGiftCreditInboxRequest) (*inboxpb.CosmeticGiftCreditInboxResponse, error) {
	method := inboxpb.PlayerInbox_EnqueueCosmeticGiftCredit_FullMethodName
	if err := s.authorize(ctx, method, in); err != nil {
		return nil, err
	}
	store, ok := s.store.(giftCreditStore)
	if !ok {
		return nil, status.Error(codes.Unavailable, "the gift credit store is not configured")
	}
	digest, err := serviceauth.Digest(in)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "cannot digest the gift credit request")
	}
	call, cancel := withBudget(ctx, s.budget)
	defer cancel()
	resp, err := store.EnqueueCosmeticGiftCredit(call, in)
	if tip := roleNotVerified(err); tip != nil {
		logx.WithContext(ctx).Infof("[player_inbox] EnqueueCosmeticGiftCredit role not verified recipient=%d: %v", in.GetRecipientPlayerId(), err)
		// 受赠方挂着寄售、在过户、在删角时平时就会走到。事务没开或已回滚,没有结局未知的写,所以回 Aborted:
		// 回 Unavailable 会被 PublicationAdmission 当成结局未知,排空证明从此 Hold(horizontal-scale-logical-db.md §3.6)。
		return nil, status.Error(codes.Aborted, "the recipient role cannot be verified right now")
	}
	if err != nil || resp == nil {
		logx.WithContext(ctx).Errorf("[player_inbox] EnqueueCosmeticGiftCredit failed recipient=%d: %v", in.GetRecipientPlayerId(), err)
		return nil, status.Error(codes.Unavailable, "the gift credit outcome is not confirmed yet")
	}
	resp.RequestDigest = digest
	if err = serviceauth.Sign(method+"/reply", resp, "inbox", s.scene.secret, uint64(time.Now().UnixMilli())); err != nil {
		return nil, status.Error(codes.Unavailable, "cannot sign the gift credit receipt")
	}
	return resp, nil
}
