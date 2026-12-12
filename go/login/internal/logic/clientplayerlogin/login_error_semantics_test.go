package clientplayerloginlogic

// Login 的失败语义回归(走真实 Login(),miniredis 承载 Redis)。
//
// 修复前三个问题:
//   - 认证失败一律回 2000(非故障码):微信 / QQ 不可用、AppSecret 失效与「code 无效」混在一起,in-band 告警看不到渠道故障;
//   - 账号目录读失败直接 return err:gRPC 变 UNKNOWN,Java 网关映射成 401,玩家被要求重走 OAuth;
//   - HTTP 路径 token 签发失败仍回成功、不带 token:第三方 code 已被消费,客户端拿空 token 卡在 gate 绑定那一步。
//
// 本包用例改写 config.AppConfig,不能加 t.Parallel()。

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"login/internal/config"
	"login/internal/constants"
	"login/internal/logic/pkg/auth"
	"login/internal/logic/pkg/token"
	"login/internal/svc"
	loginpb "proto/login"
	"shared/generated/pb/table"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// auth 注册表是进程级的、重名即 panic、没有注销接口:每个用例注册一个独立名字。
var semanticsAuthSequence atomic.Uint64

type semanticsProvider struct {
	account string
	err     error
}

func (p semanticsProvider) Validate(context.Context, string) (*auth.AuthResult, error) {
	if p.err != nil {
		return nil, p.err
	}
	return &auth.AuthResult{Account: p.account}, nil
}

type semanticsEnv struct {
	mr                *miniredis.Miniredis
	svcCtx            *svc.ServiceContext
	authType          string
	tokenStoreFailure *semanticsTokenStoreFailure // tokenRedisFails=false 时为 nil
}

// semanticsTokenStoreFailure 让令牌存储的每条业务命令都失败:签发是一段脚本,走单条命令,不走管线。连接握手放行
// (go-redis 的握手命令也经过钩子,CLIENT SETINFO 还走管线),失败的才是令牌命令本身,不是连不上。blocked 数被拦下的命令。
type semanticsTokenStoreFailure struct {
	blocked atomic.Int64
}

func isSemanticsHandshake(cmd redis.Cmder) bool {
	switch cmd.Name() {
	case "hello", "auth", "select", "client", "readonly":
		return true
	}
	return false
}

func (f *semanticsTokenStoreFailure) DialHook(next redis.DialHook) redis.DialHook { return next }

func (f *semanticsTokenStoreFailure) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if isSemanticsHandshake(cmd) {
			return next(ctx, cmd)
		}
		f.blocked.Add(1)
		return errors.New("injected token store failure")
	}
}

func (f *semanticsTokenStoreFailure) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if !isSemanticsHandshake(cmd) {
				f.blocked.Add(1)
				return errors.New("injected token store failure")
			}
		}
		return next(ctx, cmds)
	}
}

// newSemanticsEnv 起一个只有 HTTP 新路径会用到的 ServiceContext。tokenRedisFails=true 时 token 管理器
// 用独立 Redis 客户端在命令入口注入错误,模拟「账号目录可读、token 写不进去」。
func newSemanticsEnv(t *testing.T, provider semanticsProvider, tokenRedisFails bool) *semanticsEnv {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	previousConfig := config.AppConfig
	t.Cleanup(func() { config.AppConfig = previousConfig })
	config.AppConfig.Locker.AccountLockTTL = 10
	config.AppConfig.HomeZone.RefreshRoleListDisabled = true

	tokenRdb := rdb
	var storeFailure *semanticsTokenStoreFailure
	if tokenRedisFails {
		storeFailure = &semanticsTokenStoreFailure{}
		tokenRdb = redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
		tokenRdb.AddHook(storeFailure)
		t.Cleanup(func() { _ = tokenRdb.Close() })
	}
	tokens := token.NewManager(tokenRdb, token.Config{AccessTokenTTL: time.Hour, RefreshTokenTTL: 24 * time.Hour})

	authType := fmt.Sprintf("semantics-provider-%d", semanticsAuthSequence.Add(1))
	auth.Register(authType, provider)
	return &semanticsEnv{
		mr:                mr,
		svcCtx:            &svc.ServiceContext{ControlRedis: rdb, LoginRedis: rdb, AccountDirectory: fixtureDirectory(t, rdb), TokenManager: tokens},
		authType:          authType,
		tokenStoreFailure: storeFailure,
	}
}

// login 走 HTTP 新路径(上下文不带会话 = Java Gateway POST /api/login 直调)。
func (e *semanticsEnv) login(t *testing.T) *loginpb.LoginResponse {
	t.Helper()
	resp, err := NewLoginLogic(context.Background(), e.svcCtx).Login(&loginpb.LoginRequest{AuthType: e.authType, AuthToken: "code"})
	require.NoError(t, err, "失败必须走 in-band 码,不能变成 gRPC 错误(网关会把 UNKNOWN 映射成 401)")
	require.NotNil(t, resp)
	return resp
}

func requireLoginFailureTip(t *testing.T, resp *loginpb.LoginResponse, want table.LoginError) {
	t.Helper()
	require.NotNil(t, resp.ErrorMessage, "应带错误码")
	require.Equal(t, uint32(want), resp.ErrorMessage.Id)
	require.Empty(t, resp.AccessToken, "失败响应不得带 token")
	require.Empty(t, resp.RefreshToken, "失败响应不得带 token")
}

func TestLoginProviderUnavailableReturnsFaultTip(t *testing.T) {
	env := newSemanticsEnv(t, semanticsProvider{err: fmt.Errorf("wechat: http status 502: %w", auth.ErrProviderUnavailable)}, false)
	resp := env.login(t)
	requireLoginFailureTip(t, resp, table.LoginError_kLoginAuthProviderUnavailable)
	require.False(t, env.mr.Exists(constants.GetAccountDataKey("wx_any")), "认证失败不得初始化账号目录")
}

func TestLoginInvalidThirdPartyCredentialStillReturnsAccountNotFound(t *testing.T) {
	env := newSemanticsEnv(t, semanticsProvider{err: errors.New("wechat: errcode=40029")}, false)
	requireLoginFailureTip(t, env.login(t), table.LoginError_kLoginAccountNotFound)
}

func TestLoginAccountDirectorySQLFailureIsInBandFault(t *testing.T) {
	const account = "wx_redis_failure"
	env := newSemanticsEnv(t, semanticsProvider{account: account}, false)
	env.svcCtx.AccountDirectory.(*testDirectory).readErr = errors.New("SQL目录不可用")
	requireLoginFailureTip(t, env.login(t), table.LoginError_kLoginAccountDataLoadFailed)
}

// 建角读账号目录失败与登录回同一个码,不混进「建角暂时办不了」:告警按码名分组,混在一起就分不出坏的是目录读还是后面的写。
func TestCreatePlayerDirectoryReadFailureSharesLoginTip(t *testing.T) {
	n := newNameHarness(t)
	fixtureDirectory(t, n.rdb).readErr = errors.New("directory unavailable")
	requireTip(t, n.create(t, "云中君"), table.LoginError_kLoginAccountDataLoadFailed)
	if n.segment.calls != 0 || len(n.fake.reserveReqs) != 0 {
		t.Fatalf("mint/reserve calls = %d/%d, want 0/0", n.segment.calls, len(n.fake.reserveReqs))
	}
}

func TestLoginHTTPTokenIssueFailureReturnsFaultTip(t *testing.T) {
	const account = "wx_token_failure"
	env := newSemanticsEnv(t, semanticsProvider{account: account}, true)
	resp := env.login(t)
	requireLoginFailureTip(t, resp, table.LoginError_kLoginTokenIssueFailed)
	require.Empty(t, resp.Players, "签发失败不得返回角色列表冒充成功")
	require.Positive(t, env.tokenStoreFailure.blocked.Load(), "故障必须落在令牌命令上")
	require.Empty(t, env.mr.Keys(), "签发失败不得留下令牌键,账号锁也已释放")
}

func TestLoginHTTPSuccessStillIssuesTokens(t *testing.T) {
	const account = "wx_success"
	env := newSemanticsEnv(t, semanticsProvider{account: account}, false)
	resp := env.login(t)
	require.Nil(t, resp.ErrorMessage)
	require.NotEmpty(t, resp.AccessToken)
	require.NotEmpty(t, resp.RefreshToken)
	_, err := env.svcCtx.AccountDirectory.Read(context.Background(), account, false)
	require.NoError(t, err, "成功登录应初始化SQL目录")
}

func TestAuthFailureTip(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want table.LoginError
	}{
		{name: "provider unavailable", err: fmt.Errorf("qq: bad json: %w", auth.ErrProviderUnavailable), want: table.LoginError_kLoginAuthProviderUnavailable},
		{name: "wrapped twice", err: fmt.Errorf("outer: %w", fmt.Errorf("wechat: http error: %w: %w", context.DeadlineExceeded, auth.ErrProviderUnavailable)), want: table.LoginError_kLoginAuthProviderUnavailable},
		{name: "invalid credentials", err: auth.ErrInvalidCredentials, want: table.LoginError_kLoginAccountNotFound},
		{name: "password disabled", err: auth.ErrPasswordAuthDisabled, want: table.LoginError_kLoginAccountNotFound},
		{name: "unknown auth type", err: errors.New("unknown auth type: foo"), want: table.LoginError_kLoginAccountNotFound},
		{name: "passport session refused", err: errPassportSessionRefused, want: table.LoginError_kLoginPassportCredentialChanged},
	}
	for _, tc := range cases {
		if got := authFailureTip(tc.err); got != uint32(tc.want) {
			t.Errorf("%s: authFailureTip = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// cancelOnFirstCommandHook 在第一条业务命令到达时取消请求 ctx(握手命令放行),模拟持锁期间客户端断开或 zrpc 超时。
type cancelOnFirstCommandHook struct {
	fired  atomic.Bool
	cancel context.CancelFunc
}

func (h *cancelOnFirstCommandHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *cancelOnFirstCommandHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if !isSemanticsHandshake(cmd) && h.fired.CompareAndSwap(false, true) {
			h.cancel()
		}
		return next(ctx, cmd)
	}
}

func (h *cancelOnFirstCommandHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// 2026-12-07:请求 ctx 在持锁期间被取消,账号锁照样释放。修复前释放拿请求 ctx,go-redis 取连接之前先看 ctx,释放命令发不出去,
// 锁要等 AccountLockTTL 过期,期间同账号重登一律 kLoginInProgress(建角锁 10-13 已按同一原因改过,登录这里漏了)。
// 令牌签发是拿锁之后的一步,签发的第一条命令到达时取消请求 ctx。变异:把 Login 第 1 步 defer 里的 releaseCtx 换回 l.ctx,这条红。
func TestLoginReleasesTheAccountLockAfterTheRequestIsCanceled(t *testing.T) {
	const account = "wx_canceled_mid_login"
	env := newSemanticsEnv(t, semanticsProvider{account: account}, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tokenRdb := redis.NewClient(&redis.Options{Addr: env.mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = tokenRdb.Close() })
	tokenRdb.AddHook(&cancelOnFirstCommandHook{cancel: cancel})
	env.svcCtx.TokenManager = token.NewManager(tokenRdb, token.Config{AccessTokenTTL: time.Hour, RefreshTokenTTL: 24 * time.Hour})

	resp, err := NewLoginLogic(ctx, env.svcCtx).Login(&loginpb.LoginRequest{AuthType: env.authType, AuthToken: "code"})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Error(t, ctx.Err(), "持锁期间请求 ctx 应已取消,否则这条用例测不到修复")
	require.False(t, env.mr.Exists(accountLoginLockKey(account)), "请求 ctx 取消之后账号锁也要释放,不能空占到 AccountLockTTL")
}
