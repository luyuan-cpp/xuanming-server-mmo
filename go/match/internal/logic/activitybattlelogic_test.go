package logic

// 活动开局 MatchInternal.StartActivityBattle(docs/design/guild-phase2/06-activities.md §6.18、§6.40)在任何 SQL 之前的判定:
// 参数校验、客户端来源拒绝、request_id 约束、成员预检的前三步(会话 → 战斗锁 → 位置)。
// 这里的 ServiceContext 没有 Authority,放行的请求走到 SQL 就 panic。意图、全员占用与成局见 authority 包(需要 TiDB)。

import (
	"context"
	"strconv"
	"testing"
	"time"

	"match/internal/metrics"
	"match/internal/pkg/ctxkeys"
	"match/internal/playercontract"
	"match/internal/svc"

	battlepb "proto/battle"
	base "proto/common/base"
	matchpb "proto/match"
	plpb "proto/player_locator"
	"shared/redisslot"
	"shared/serviceauth"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	testActivityConfigId uint32 = 1
	testActivityGuildId  uint64 = 77_000_001
	testActivityDayKey   uint32 = 20260929
	activityKindTrial           = "guild_trial"
)

func testActivityContext(initiator uint64) *battlepb.BattleActivityContext {
	return &battlepb.BattleActivityContext{
		Kind:              battlepb.EBattleActivityKind_BATTLE_ACTIVITY_KIND_GUILD_TRIAL,
		GuildId:           testActivityGuildId,
		ActivityId:        3,
		PeriodKey:         testActivityDayKey,
		InitiatorPlayerId: initiator,
		GuildPeriodKey:    testActivityDayKey,
	}
}

// activityRequest 合法请求:发起人 = 名单首位(名单为空时发起人为 0)。
func activityRequest(members ...uint64) *matchpb.StartActivityBattleRequest {
	var initiator uint64
	if len(members) > 0 {
		initiator = members[0]
	}
	return &matchpb.StartActivityBattleRequest{
		BattleConfigId:  testActivityConfigId,
		MemberPlayerIds: members,
		ActivityContext: testActivityContext(initiator),
	}
}

func startActivityBattle(ctx context.Context, svcCtx *svc.ServiceContext, req *matchpb.StartActivityBattleRequest) (*matchpb.StartActivityBattleResponse, error) {
	return NewStartActivityBattleLogic(ctx, svcCtx).StartActivityBattle(req)
}

func requireActivityRejected(t *testing.T, resp *matchpb.StartActivityBattleResponse, err error,
	reject matchpb.ActivityBattleReject, offender uint64,
) {
	t.Helper()
	require.NoError(t, err, "业务拒绝走 reject,不回 gRPC 错误")
	require.NotNil(t, resp)
	require.Equal(t, reject, resp.GetReject())
	require.Equal(t, offender, resp.GetOffenderPlayerId())
	require.Zero(t, resp.GetBattleId(), "拒绝时不得回 battle_id")
}

// 参数校验:任一不满足 → INVALID_ARGUMENT、offender=0;指标 kind label 收敛到固定集合。带会话的 ctx → gRPC PermissionDenied。
func TestStartActivityBattleValidates(t *testing.T) {
	svcCtx, _ := newTestSvcCtx(t)
	all := []uint64{9601, 9602, 9603, 9604, 9605, 9606}

	cases := []struct {
		name  string
		kind  string
		build func() *matchpb.StartActivityBattleRequest
	}{
		{"0 人", activityKindTrial, func() *matchpb.StartActivityBattleRequest { return activityRequest() }},
		{"6 人超上限", activityKindTrial, func() *matchpb.StartActivityBattleRequest { return activityRequest(all...) }},
		{"名单重复", activityKindTrial, func() *matchpb.StartActivityBattleRequest { return activityRequest(9601, 9602, 9601) }},
		{"名单含 0", activityKindTrial, func() *matchpb.StartActivityBattleRequest { return activityRequest(9601, 0) }},
		{"battle_config_id 为 0", activityKindTrial, func() *matchpb.StartActivityBattleRequest {
			req := activityRequest(9601, 9602)
			req.BattleConfigId = 0
			return req
		}},
		{"guild_id 为 0", activityKindTrial, func() *matchpb.StartActivityBattleRequest {
			req := activityRequest(9601, 9602)
			req.ActivityContext.GuildId = 0
			return req
		}},
		{"activity_id 为 0", activityKindTrial, func() *matchpb.StartActivityBattleRequest {
			req := activityRequest(9601, 9602)
			req.ActivityContext.ActivityId = 0
			return req
		}},
		{"period_key 为 0", activityKindTrial, func() *matchpb.StartActivityBattleRequest {
			req := activityRequest(9601, 9602)
			req.ActivityContext.PeriodKey = 0
			return req
		}},
		{"guild_period_key 为 0", activityKindTrial, func() *matchpb.StartActivityBattleRequest {
			req := activityRequest(9601, 9602)
			req.ActivityContext.GuildPeriodKey = 0
			return req
		}},
		{"发起人不在首位", activityKindTrial, func() *matchpb.StartActivityBattleRequest {
			req := activityRequest(9601, 9602)
			req.ActivityContext.InitiatorPlayerId = 9602
			return req
		}},
		{"缺少上下文", "none", func() *matchpb.StartActivityBattleRequest {
			req := activityRequest(9601, 9602)
			req.ActivityContext = nil
			return req
		}},
		{"kind=NONE", "none", func() *matchpb.StartActivityBattleRequest {
			req := activityRequest(9601, 9602)
			req.ActivityContext.Kind = battlepb.EBattleActivityKind_BATTLE_ACTIVITY_KIND_NONE
			return req
		}},
		{"kind 未知", "unknown", func() *matchpb.StartActivityBattleRequest {
			req := activityRequest(9601, 9602)
			req.ActivityContext.Kind = battlepb.EBattleActivityKind(99)
			return req
		}},
		{"缺 request_id", activityKindTrial, func() *matchpb.StartActivityBattleRequest { return activityRequest(9601, 9602) }},
		{"launch_request_id 与 request_id 不符", activityKindTrial, func() *matchpb.StartActivityBattleRequest {
			req := activityRequest(9601, 9602)
			req.RequestId = 51
			req.ActivityContext.LaunchRequestId = 52
			return req
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseline := metrics.ActivityBattleValue(tc.kind, activityResultInvalid)
			resp, err := startActivityBattle(context.Background(), svcCtx, tc.build())
			requireActivityRejected(t, resp, err, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_INVALID_ARGUMENT, 0)
			require.Equal(t, baseline+1, metrics.ActivityBattleValue(tc.kind, activityResultInvalid),
				"kind label 必须收敛为 %q", tc.kind)
		})
	}

	// 带会话 = 客户端来源:gRPC PermissionDenied(拦截器被绕过时的第二道防线)。
	sessionCtx := ctxkeys.WithSessionDetails(context.Background(), &base.SessionDetails{SessionId: 1, PlayerId: 9601})
	resp, err := startActivityBattle(sessionCtx, svcCtx, activityRequest(9601, 9602))
	require.Nil(t, resp)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
}

// match 读不到 guild 的库,开局原件由 guild 的签名担保。这里的 ServiceContext 没有 Authority,放行的请求走到 SQL 就 panic。
func TestStartActivityBattleRequiresGuildSignature(t *testing.T) {
	const secret = "fixture-only-guild-call-secret-00000000"
	verifier, err := serviceauth.New(map[string]string{"guild": secret})
	require.NoError(t, err)
	valid := func() *matchpb.StartActivityBattleRequest {
		req := activityRequest(9601, 9602)
		req.RequestId = 51
		req.ActivityContext.LaunchRequestId = 51
		return req
	}
	sign := func(t *testing.T, req *matchpb.StartActivityBattleRequest, method, caller string) *matchpb.StartActivityBattleRequest {
		t.Helper()
		require.NoError(t, serviceauth.Sign(method, req, caller, secret, uint64(time.Now().UnixMilli())))
		return req
	}
	method := matchpb.MatchInternal_StartActivityBattle_FullMethodName
	tampered := sign(t, valid(), method, "guild")
	tampered.BattleConfigId++
	cases := []struct {
		name string
		auth *serviceauth.Verifier
		req  *matchpb.StartActivityBattleRequest
	}{
		{"没有签名", verifier, valid()},
		{"别的调用方", verifier, sign(t, valid(), method, "ops")},
		{"别的方法的签名", verifier, sign(t, valid(), matchpb.MatchInternal_CancelActivityBattle_FullMethodName, "guild")},
		{"签完改了正文", verifier, tampered},
		{"没配密钥", nil, sign(t, valid(), method, "guild")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svcCtx, _ := newTestSvcCtx(t)
			svcCtx.GuildCallAuth = tc.auth
			resp, err := startActivityBattle(context.Background(), svcCtx, tc.req)
			requireActivityRejected(t, resp, err, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_INTERNAL, 0)
		})
	}
}

// 持久化的意图正文不含签名:每次重试的时间戳不同,取消也按这份正文比。
func TestActivityStartPayloadIgnoresAuth(t *testing.T) {
	const secret = "fixture-only-guild-call-secret-00000000"
	req := activityRequest(9601, 9602)
	req.RequestId = 51
	unsigned, err := activityStartPayload(req)
	require.NoError(t, err)
	require.NoError(t, serviceauth.Sign(matchpb.MatchInternal_StartActivityBattle_FullMethodName, req, "guild", secret, uint64(time.Now().UnixMilli())))
	signed, err := activityStartPayload(req)
	require.NoError(t, err)
	require.Equal(t, unsigned, signed)
	require.NotNil(t, req.Auth, "不改调用方手里的请求")
}

// 成员预检的固定顺序:会话 → 战斗锁 → 位置;票据那一步读 SQL,在 authority 包覆盖。Redis 故障 fail-closed。
func TestActivityPrecheckMember(t *testing.T) {
	const player = uint64(9611)
	setDisconnecting := func(t *testing.T, mr *miniredis.Miniredis) {
		raw, err := proto.Marshal(&plpb.PlayerSession{
			GateId: "3", GateInstanceId: "gate-inst-3", State: plpb.PlayerSessionState_SESSION_STATE_DISCONNECTING,
		})
		require.NoError(t, err)
		require.NoError(t, mr.Set(playercontract.SessionKey(player), string(raw)))
	}
	cases := []struct {
		name   string
		setup  func(t *testing.T, mr *miniredis.Miniredis)
		reject matchpb.ActivityBattleReject
	}{
		{"无会话", func(_ *testing.T, mr *miniredis.Miniredis) { mr.Del(playercontract.SessionKey(player)) },
			matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_OFFLINE},
		{"断线等重连", setDisconnecting, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_OFFLINE},
		{"持有战斗锁", func(t *testing.T, mr *miniredis.Miniredis) {
			require.NoError(t, mr.Set(playercontract.BattleLockKey(player), "1"))
		}, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_IN_BATTLE},
		{"没有场景位置", func(_ *testing.T, mr *miniredis.Miniredis) { mr.Del(playercontract.LocationKey(player)) },
			matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_NOT_READY},
		{"会话读不出来", func(t *testing.T, mr *miniredis.Miniredis) {
			require.NoError(t, mr.Set(playercontract.SessionKey(player), "\x0a\x05ab"))
		}, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_INTERNAL},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svcCtx, mr := newTestSvcCtx(t)
			setPlayerSessionOnline(t, mr, player)
			setPlayerLocation(t, mr, player, 1)
			c.setup(t, mr)

			got := NewStartActivityBattleLogic(context.Background(), svcCtx).precheckMember(player, false)

			require.Equal(t, c.reject, got)
		})
	}

	// 挂机月卡离线托管:只有调用方放行(allowHosted)且月卡未到期才过会话这一步(afk-offline-hosted-battle.md §4)。
	// 都挂上战斗锁:过了会话就停在战斗锁(IN_BATTLE),不走到读 SQL 的票据那一步。
	hostedCases := []struct {
		name        string
		passExpiry  time.Duration // 0 = 没有月卡键
		allowHosted bool
		reject      matchpb.ActivityBattleReject
	}{
		{"托管且放行", time.Hour, true, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_IN_BATTLE},
		{"托管但本场不放行", time.Hour, false, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_OFFLINE},
		{"月卡已到期", -time.Minute, true, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_OFFLINE},
		{"没有月卡", 0, true, matchpb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_OFFLINE},
	}
	for _, c := range hostedCases {
		t.Run(c.name, func(t *testing.T) {
			svcCtx, mr := newTestSvcCtx(t)
			setPlayerLocation(t, mr, player, 1)
			setDisconnecting(t, mr)
			require.NoError(t, mr.Set(playercontract.BattleLockKey(player), "1"))
			if c.passExpiry != 0 {
				require.NoError(t, mr.Set(redisslot.AfkPassKey(player), strconv.FormatInt(time.Now().Add(c.passExpiry).Unix(), 10)))
			}

			got := NewStartActivityBattleLogic(context.Background(), svcCtx).precheckMember(player, c.allowHosted)

			require.Equal(t, c.reject, got)
		})
	}
}

func TestActivityKindLabelStaysBounded(t *testing.T) {
	require.Equal(t, activityKindTrial, activityKindLabel(battlepb.EBattleActivityKind_BATTLE_ACTIVITY_KIND_GUILD_TRIAL))
	require.Equal(t, "none", activityKindLabel(battlepb.EBattleActivityKind_BATTLE_ACTIVITY_KIND_NONE))
	require.Equal(t, "unknown", activityKindLabel(battlepb.EBattleActivityKind(99)))
}
