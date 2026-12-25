// Package sessionmanager replaces Centre's in-memory session management.
// Session I/O is delegated to the player_locator gRPC service (single source of truth).
// Pure decision logic (DecideEnterGame, CanReconnect) remains local.
package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	comppb "proto/common/component"
	plpb "proto/player_locator"
	"shared/redisslot"
)

// ErrSessionChanged:会话记录在调用方读取之后被别的写者改过,player_locator 以 gRPC ABORTED 拒绝了这次写入
// (go/player_locator/internal/logic/setsessionlogic.go 的 sessionChangedError)。SetSession 与 Reconnect 都会带它:
// 后者是记录已经不是调用方读到的那条断线会话(租约到期被清理、已不在断线态、读写之间被改过)。
//
// 写入确定没有发生,不是结果未知;调用方应重读会话、重新走登录决策再写,不要原样重发
// (clientplayerlogin 的 commitEnterGameSession)。其余错误一律不带这个值;除了下面的 ErrSessionCleanupPending,调用方不得重做。
var ErrSessionChanged = errors.New("player session changed since it was read")

// ErrSessionCleanupPending:上一条会话的清理(断线租约到期、登出之后的 Gate / Scene 收尾)还没做完,player_locator 以
// gRPC FAILED_PRECONDITION 拒绝了这次首次写入(go/player_locator/internal/logic/session_cas.go 的同名错误)。
//
// 写入确定没有发生;清理做完之后同样的登录就能写进去。调用方限时等待后从读开始重做,等不到就按登录失败处理
// (clientplayerlogin 的 commitEnterGameSession)。马上重做没有用:重读还是同一个结果。
var ErrSessionCleanupPending = errors.New("previous player session cleanup is still pending")

// PlayerSession is the Login-side view of a player session.
// It mirrors player_locator.PlayerSession for local decision logic.
type PlayerSession struct {
	PlayerID       uint64 `json:"player_id"`
	SessionID      uint32 `json:"session_id"`
	GateID         string `json:"gate_id"`
	GateInstanceID string `json:"gate_instance_id"`
	SceneNodeID    string `json:"scene_node_id"`
	SceneID        uint64 `json:"scene_id"`
	Account        string `json:"account"`
	SessionVersion uint32 `json:"session_version"`
	State          int32  `json:"state"` // 0=unknown, 1=online, 2=disconnecting, 3=offline
	LastActiveTs   int64  `json:"last_active_ts"`
	RequestID      string `json:"request_id"`
	// LoginGeneration 是写下这条会话的登录链铸出的代次(login_generation.go);0 = 旧版 login 写入、无代次。
	// 下一次铸造以它为下限,保证 player_locator 提交点"严格递增"的校验能过(scene-enter-session-fence.md §3.4)。
	LoginGeneration uint64 `json:"login_generation"`
	// SessionIncarnation 是写下这条会话的 gate 连接的会话代次(SessionDetails.session_incarnation);0 = 旧版 login 写入。
	// player_locator 据此忽略同号旧连接迟到的断线(gate-online-identity.md §10.4「断线通知」)。
	SessionIncarnation uint64 `json:"session_incarnation"`
	// GateZoneID 是写下这条会话的 gate 连接所在的区号(login 的 Node.ZoneId);0 = 旧版 login 写入。
	// AssignGate 重连免排队直接按它判「会话是否在本区」(login-queue-2026-05.md §8)。
	GateZoneID uint32 `json:"gate_zone_id"`
	// MinorPlayDeadlineMs 是未成年人当天能玩到的时刻(Unix 毫秒),0 = 不限。player_locator 据此不让离线托管越过它
	// (docs/design/real-name-anti-addiction.md §5.4)。
	MinorPlayDeadlineMs uint64 `json:"minor_play_deadline_ms"`
}

// EnterGameDecision mirrors Centre's enum.
type EnterGameDecision int

const (
	FirstLogin     EnterGameDecision = 0
	ShortReconnect EnterGameDecision = 1
	ReplaceLogin   EnterGameDecision = 2
)

const (
	StateOnline        int32 = 1
	StateDisconnecting int32 = 2
	StateOffline       int32 = 3

	idempotencyTTL = 5 * time.Minute
)

// EnterGsType values derived from proto EnterGsType enum (player_login_comp.proto).
const (
	EnterGsTypeNone      = uint32(comppb.EnterGsType_LOGIN_NONE)
	EnterGsTypeFirst     = uint32(comppb.EnterGsType_LOGIN_FIRST)
	EnterGsTypeReplace   = uint32(comppb.EnterGsType_LOGIN_REPLACE)
	EnterGsTypeReconnect = uint32(comppb.EnterGsType_LOGIN_RECONNECT)
)

// DecisionToEnterGsType maps a login decision to the corresponding proto enter_gs_type value.
func DecisionToEnterGsType(d EnterGameDecision) uint32 {
	switch d {
	case FirstLogin:
		return EnterGsTypeFirst
	case ShortReconnect:
		return EnterGsTypeReconnect
	case ReplaceLogin:
		return EnterGsTypeReplace
	default:
		return EnterGsTypeNone
	}
}

type OnlineSessionInput struct {
	PlayerID       uint64
	SessionID      uint32
	GateID         string
	GateInstanceID string
	Account        string
	RequestID      string
	Now            time.Time
	// LoginGeneration 是本条登录链铸出的代次,原样写进会话记录。调用方保证非 0:铸造失败的链走不到写会话。
	LoginGeneration uint64
	// SessionIncarnation 是发起本次登录的 gate 连接的会话代次,原样写进会话记录。
	SessionIncarnation uint64
	// GateZoneID 是发起本次登录的 gate 连接所在的区号(login 的 Node.ZoneId),原样写进会话记录。
	GateZoneID uint32
	// MinorPlayDeadlineMs 是这次登录的未成年人截止时刻(防沉迷会话账本里的值),0 = 不限,原样写进会话记录。
	MinorPlayDeadlineMs uint64
}

func idempotencyKey(playerID uint64, requestID string) string {
	return redisslot.LoginIdempotentKey(playerID, requestID)
}

// ---- I/O functions (delegate to player_locator gRPC) ----

// GetSession retrieves the player session from player_locator. Returns nil if not found.
func GetSession(ctx context.Context, plClient plpb.PlayerLocatorClient, playerID uint64, opts ...grpc.CallOption) (*PlayerSession, error) {
	resp, err := plClient.GetSession(ctx, &plpb.GetSessionRequest{PlayerId: playerID}, opts...)
	if err != nil {
		return nil, fmt.Errorf("player_locator GetSession: %w", err)
	}
	if !resp.Found {
		return nil, nil
	}
	return fromProto(resp.Session), nil
}

// SetSession writes/overwrites a player session via player_locator.
//
// 记录在调用方读取之后变了(locator 回 ABORTED)时返回的错误带 ErrSessionChanged;上一条会话的清理还没做完
// (locator 回 FAILED_PRECONDITION)时带 ErrSessionCleanupPending。原错误一并保留。
func SetSession(ctx context.Context, plClient plpb.PlayerLocatorClient, session *PlayerSession) error {
	_, err := plClient.SetSession(ctx, &plpb.SetSessionRequest{Session: toProto(session)})
	if err == nil {
		return nil
	}
	switch status.Code(err) {
	case codes.Aborted:
		return fmt.Errorf("player_locator SetSession: %w: %w", ErrSessionChanged, err)
	case codes.FailedPrecondition:
		return fmt.Errorf("player_locator SetSession: %w: %w", ErrSessionCleanupPending, err)
	}
	return fmt.Errorf("player_locator SetSession: %w", err)
}

// SetSessionDisconnecting marks the session as disconnecting with a 30s lease via player_locator.
//
// gateInstanceID 是发起断线的 gate 实例 uuid(SessionDetails.gate_instance_id,或入场链 state 里的同一个值)。
// player_locator 在它与会话记录的实例号都非空且不等时,按旧实例迟到的上报忽略;空 = 不校验
// (docs/design/scene-enter-chain-residuals.md §6)。
// sessionIncarnation 是发起断线的那条 gate 连接的会话代次(SessionDetails.session_incarnation,或入场链 state 里的同一个值)。
// 同一规则:它与会话记录的代次都非 0 且不等时,player_locator 按同号旧连接迟到的上报忽略;0 = 不校验
// (docs/design/gate-online-identity.md §10.4「断线通知」)。
//
// 30s 也是 scene 断线保留的上界:C++ connection_lost_hold.h 的 kLoginReconnectLease 镜像这个值,并用 static_assert
// 保证角色在原地只留 25s、在租约到期之前退出(docs/design/player-connection-lost-hold.md §7)。改这里必须同步改那边。
func SetSessionDisconnecting(ctx context.Context, plClient plpb.PlayerLocatorClient, playerID uint64, sessionID uint32,
	gateInstanceID string, sessionIncarnation uint64,
) error {
	_, err := plClient.SetDisconnecting(ctx, &plpb.SetDisconnectingRequest{
		PlayerId:           playerID,
		SessionId:          sessionID,
		LeaseTtlSeconds:    30,
		GateInstanceId:     gateInstanceID,
		SessionIncarnation: sessionIncarnation,
	})
	if err != nil {
		return fmt.Errorf("player_locator SetDisconnecting: %w", err)
	}
	return nil
}

// Reconnect cancels the disconnect lease and restores the session to online via player_locator.
//
// loginGeneration 是本条重连链铸出的代次,由 player_locator 随整字节 CAS 写进会话记录。
// 返回值是 locator 回带的会话记录:旧版 locator 不认这个字段,会原样回出上一条会话的代次,
// 所以调用方下游一律用自己铸出的值,不用返回值里的(scene-enter-session-fence.md §3.4)。
// sessionIncarnation 与 gateZoneID 分别是发起重连的 gate 连接的会话代次与所在区号,player_locator 原样写进会话记录。
// minorPlayDeadlineMs 是这次登录的未成年人截止时刻(0 = 不限),同样原样写进会话记录,不沿用上一条连接的值。
//
// 被拒分两类(go/player_locator/internal/logic/reconnectlogic.go):locator 回 gRPC ABORTED 时返回的错误带 ErrSessionChanged,
// 原错误一并保留;应答里 success=false 的回绝(账号对不上、登录代次不前进、同一幂等键配了不同代次)是这条重连链自己
// 不该成功,不带 ErrSessionChanged,调用方不得重做。
func Reconnect(ctx context.Context, plClient plpb.PlayerLocatorClient, playerID uint64,
	newSessionID uint32, gateID string, gateInstanceID string, sessionIncarnation uint64, gateZoneID uint32,
	account string, requestID string, loginGeneration uint64, minorPlayDeadlineMs uint64,
) (*PlayerSession, error) {
	resp, err := plClient.Reconnect(ctx, &plpb.ReconnectRequest{
		PlayerId:            playerID,
		NewSessionId:        newSessionID,
		GateId:              gateID,
		GateInstanceId:      gateInstanceID,
		Account:             account,
		RequestId:           requestID,
		LoginGeneration:     loginGeneration,
		SessionIncarnation:  sessionIncarnation,
		GateZoneId:          gateZoneID,
		MinorPlayDeadlineMs: minorPlayDeadlineMs,
	})
	if err != nil {
		if status.Code(err) == codes.Aborted {
			return nil, fmt.Errorf("player_locator Reconnect: %w: %w", ErrSessionChanged, err)
		}
		return nil, fmt.Errorf("player_locator Reconnect: %w", err)
	}
	if !resp.Success {
		return nil, fmt.Errorf("reconnect failed: %s", resp.ErrorMessage)
	}
	return fromProto(resp.Session), nil
}

// DeleteSession removes only the exact Gate session that issued LeaveGame.
// A delayed request from a replaced connection is intentionally a successful no-op.
//
// expectedGateInstanceID 是发起登出的 gate 实例 uuid,原样随 MarkOffline 下发;空 = 旧口径,locator 不比较。
// 实例号**不做本地预检**:本地只按会话号挡掉常见的「被替换连接迟到的登出」,同号跨实例交给 player_locator
// 在 GET 到的同一份字节上原子判定,并在那里打 Info、计 player_locator_stale_gate_instance_total{op="mark_offline"}。
// 本地也比的话会先短路,locator 的日志与计数只在 GetSession 与 locator GET 之间记录被改写时才走得到,
// LeaveGame 这一面就观测不到了。代价是罕见的同号跨实例多一次 RPC(docs/design/scene-enter-chain-residuals.md §6.2)。
func DeleteSession(ctx context.Context, plClient plpb.PlayerLocatorClient, playerID uint64, expectedSessionID uint32, expectedGateInstanceID string) error {
	current, err := GetSession(ctx, plClient, playerID)
	if err != nil {
		return err
	}
	if current == nil || current.SessionID != expectedSessionID {
		return nil
	}

	_, err = plClient.MarkOffline(ctx, &plpb.MarkOfflineRequest{
		PlayerId:               playerID,
		ExpectedSessionId:      expectedSessionID,
		ExpectedSessionVersion: current.SessionVersion,
		ExpectedGateInstanceId: expectedGateInstanceID,
	})
	if err != nil {
		return fmt.Errorf("player_locator MarkOffline: %w", err)
	}
	return nil
}

// ---- Pure logic (no I/O) ----

// DecideEnterGame implements the login decision logic.
func DecideEnterGame(existing *PlayerSession, incomingAccount string) EnterGameDecision {
	if existing == nil {
		return FirstLogin
	}
	if CanReconnect(existing, incomingAccount) {
		return ShortReconnect
	}
	return ReplaceLogin
}

func CanReconnect(existing *PlayerSession, incomingAccount string) bool {
	if existing == nil {
		return false
	}
	return existing.State == StateDisconnecting && existing.Account == incomingAccount
}

func NewOnlineSession(existing *PlayerSession, input OnlineSessionInput) *PlayerSession {
	session := &PlayerSession{
		PlayerID: input.PlayerID,
	}
	if existing != nil {
		session.SessionVersion = existing.SessionVersion
	}
	applyOnlineSession(session, input)
	session.SessionVersion = nextSessionVersion(existing)
	return session
}

// ---- Idempotency (stays in Redis — not session-related) ----

func SetIdempotency(ctx context.Context, rdb redis.UniversalClient, playerID uint64, requestID string) error {
	if requestID == "" {
		return nil
	}
	key := idempotencyKey(playerID, requestID)
	return rdb.Set(ctx, key, "1", idempotencyTTL).Err()
}

// ---- Proto conversion helpers ----

func toProto(s *PlayerSession) *plpb.PlayerSession {
	return &plpb.PlayerSession{
		PlayerId:           s.PlayerID,
		SessionId:          s.SessionID,
		GateId:             s.GateID,
		GateInstanceId:     s.GateInstanceID,
		SceneNodeId:        s.SceneNodeID,
		SceneId:            s.SceneID,
		SessionVersion:     s.SessionVersion,
		State:              plpb.PlayerSessionState(s.State),
		LastActiveTs:       s.LastActiveTs,
		RequestId:          s.RequestID,
		Account:            s.Account,
		LoginGeneration:    s.LoginGeneration,
		SessionIncarnation: s.SessionIncarnation,
		GateZoneId:         s.GateZoneID,

		MinorPlayDeadlineMs: s.MinorPlayDeadlineMs,
	}
}

func fromProto(pb *plpb.PlayerSession) *PlayerSession {
	if pb == nil {
		return nil
	}
	return &PlayerSession{
		PlayerID:           pb.PlayerId,
		SessionID:          pb.SessionId,
		GateID:             pb.GateId,
		GateInstanceID:     pb.GateInstanceId,
		SceneNodeID:        pb.SceneNodeId,
		SceneID:            pb.SceneId,
		Account:            pb.Account,
		SessionVersion:     pb.SessionVersion,
		State:              int32(pb.State),
		LastActiveTs:       pb.LastActiveTs,
		RequestID:          pb.RequestId,
		LoginGeneration:    pb.LoginGeneration,
		SessionIncarnation: pb.SessionIncarnation,
		GateZoneID:         pb.GateZoneId,

		MinorPlayDeadlineMs: pb.MinorPlayDeadlineMs,
	}
}

func applyOnlineSession(session *PlayerSession, input OnlineSessionInput) {
	now := input.Now
	if now.IsZero() {
		now = time.Now()
	}

	session.PlayerID = input.PlayerID
	session.SessionID = input.SessionID
	session.GateID = input.GateID
	session.GateInstanceID = input.GateInstanceID
	session.GateZoneID = input.GateZoneID
	session.MinorPlayDeadlineMs = input.MinorPlayDeadlineMs
	session.SessionIncarnation = input.SessionIncarnation
	session.Account = input.Account
	session.State = StateOnline
	session.LastActiveTs = now.UnixMilli()
	session.RequestID = input.RequestID
	session.LoginGeneration = input.LoginGeneration
}

func nextSessionVersion(existing *PlayerSession) uint32 {
	if existing == nil {
		return 1
	}
	return existing.SessionVersion + 1
}
