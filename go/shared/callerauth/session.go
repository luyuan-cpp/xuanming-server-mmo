package callerauth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	base "proto/common/base"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// 在线域验签闸门的指标。label 只放 Reason 的有限枚举，绝不放 caller 或玩家标识（低基数纪律）。
// 使用 promauto 直接注册到默认 Prometheus 注册表，不依赖 go-zero/core/prometheus.Enable()。
// 稳态下 result!="ok" 应恒 0：非 0 说明 gate 的签名私钥与服务的公钥列表不配对、时钟漂移超窗、签名格式被改写或有伪造调用。
var (
	sessionVerifyTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "caller_auth",
		Name:      "session_verify_total",
		Help:      "Signature verification results of internal requests that carry a session identity; see callerauth.Reason for the result values.",
	}, []string{"result"})
	sessionNonceOverflowTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "caller_auth",
		Name:      "nonce_overflow_total",
		Help:      "Times the nonce table exceeded its limit and was forced to rotate early; non-zero means the replay window of this process was temporarily shortened.",
	})
)

type authenticatedSessionKey struct{}

// AuthenticateContext 仅在验签成功后保存不可变身份副本；普通 metadata 解码不能制造这个标记。
// 失败仍返回可解码的声明，供 login 既有 dev/test 兼容适配器诊断；它不具有已认证标记。
func (v *Verifier) AuthenticateContext(ctx context.Context, method string) (context.Context, *base.SessionDetails, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if len(md.Get(MetaSessionDetail)) != 1 {
		return ctx, nil, ErrBadPayload
	}
	raw, err := base64.StdEncoding.DecodeString(md.Get(MetaSessionDetail)[0])
	if err != nil || len(raw) > 4096 {
		return ctx, nil, ErrBadPayload
	}
	detail := &base.SessionDetails{}
	if proto.Unmarshal(raw, detail) != nil {
		return ctx, nil, ErrBadPayload
	}
	for _, key := range []string{MetaCaller, MetaTimestamp, MetaNonce, MetaSignature} {
		if len(md.Get(key)) > 1 {
			return ctx, detail, ErrBadPayload
		}
	}
	_, verified := v.Verify(md, method, raw)
	if verified != nil {
		return ctx, detail, verified
	}
	if detail.SessionId == 0 || detail.GateInstanceId == "" || detail.SessionIncarnation == 0 {
		return ctx, nil, ErrBadPayload
	}
	return context.WithValue(ctx, authenticatedSessionKey{}, proto.Clone(detail)), detail, nil
}

// AuthenticatedSession 返回验签原件副本，防止业务的局部修改改变已认证事实。
func AuthenticatedSession(ctx context.Context) (*base.SessionDetails, bool) {
	detail, ok := ctx.Value(authenticatedSessionKey{}).(*base.SessionDetails)
	if !ok {
		return nil, false
	}
	return proto.Clone(detail).(*base.SessionDetails), true
}

// SessionInterceptor 只核带会话的内部请求；无会话的管理/后台方法继续走各自原准入。
// 原始 metadata 留给各服务已有的方法白名单和解码适配器，不将未验声明写成客户端 actor。
func SessionInterceptor(v *Verifier) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		if len(md.Get(MetaSessionDetail)) == 0 {
			return next(ctx, request)
		}
		verified, _, err := v.AuthenticateContext(ctx, info.FullMethod)
		sessionVerifyTotal.WithLabelValues(Reason(err)).Inc()
		if err != nil {
			return nil, status.Error(codes.Unauthenticated, "internal session identity verification failed")
		}
		return next(verified, request)
	}
}

// GateInterceptor 从装配层注入的环境读取验签公钥（PublicKeysEnv），缺失或格式不对即拒绝启动。
// 本进程只持公钥，签不出名。轮换不需要专门的开关：公钥列表里同时放新旧两把即可（keys.go）。
func GateInterceptor(getenv func(string) string) (grpc.UnaryServerInterceptor, error) {
	if getenv == nil {
		return nil, errors.New("callerauth: no environment reader for internal session verification")
	}
	keys, err := ParsePublicKeys(getenv(PublicKeysEnv))
	if err != nil {
		return nil, fmt.Errorf("callerauth: %s is missing or malformed: %w", PublicKeysEnv, err)
	}
	return SessionInterceptor(NewVerifier(Options{Keys: keys, Enforce: true, AllowedCallers: []string{"gate"},
		// 超限提前翻代只会缩短重放窗口、不会放行验签失败的请求；必须看得见，才知道该调上限还是有异常流量。
		OnNonceOverflow: func() {
			sessionNonceOverflowTotal.Inc()
			logx.Error("callerauth: nonce table exceeded its limit and was forced to rotate early; this process's replay window is temporarily shortened")
		},
	})), nil
}
