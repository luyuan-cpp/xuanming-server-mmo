package logic

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"

	"player_locator/internal/svc"
	pb "proto/player_locator"
)

type ReconnectLogic struct {
	ctx    context.Context
	svcCtx *svc.ServiceContext
	logx.Logger
}

func NewReconnectLogic(ctx context.Context, svcCtx *svc.ServiceContext) *ReconnectLogic {
	return &ReconnectLogic{
		ctx:    ctx,
		svcCtx: svcCtx,
		Logger: logx.WithContext(ctx),
	}
}

// Reconnect 把断线中的会话接回 ONLINE。被拒分两类,调用方(login 的 commitEnterGameSession)据此决定重不重做:
//
//   - 记录已经不是调用方读到的那条断线会话(没有记录、已不在断线态、本次读写之间被改过):gRPC ABORTED(sessionChangedError)。
//     这次什么都没写;调用方重读会话、重新走登录决策再写。典型是断线租约恰好在调用方的 GetSession 与本次调用之间到期
//     (docs/design/location-release-binding.md §19.5)。2026-12-11 之前这三种也是应答里的 success=false,
//     调用方分不出能不能重做,一律按登录失败推 3023。
//   - 这条重连链自己不该成功(同一幂等键配了不同代次、账号对不上、登录代次不前进):应答里 success=false 加原因,
//     不是 gRPC 错误。重读重判也不会让它变合法,调用方按登录失败处理。
func (l *ReconnectLogic) Reconnect(in *pb.ReconnectRequest) (*pb.ReconnectResponse, error) {
	key := sessionKey(in.PlayerId)

	data, err := l.svcCtx.PlayerRedis.Get(l.ctx, key).Bytes()
	if err == redis.Nil {
		return nil, sessionChangedError("reconnect rejected for player %d: no session record", in.PlayerId)
	}
	if err != nil {
		return nil, err
	}

	session := &pb.PlayerSession{}
	if err := proto.Unmarshal(data, session); err != nil {
		return nil, err
	}
	if session.State == pb.PlayerSessionState_SESSION_STATE_ONLINE &&
		session.SessionId == in.NewSessionId && session.RequestId == in.RequestId {
		// 同一幂等键 (session_id, request_id) 只有代次也相等才算 RPC response 丢失后的同请求重放
		// (docs/design/scene-enter-chain-residuals.md §3.2 处置 2)。代次不等 = 失锁时两条并发重连链复用了
		// 同一个 request_id:回成功的话,第二条链会用自己更大的铸出值发 EnterScene,location 记下 (sB, gB) 而会话
		// 记录仍是第一条链的 (sB, gA),到期清理的 LeaveScene{sB, gA} 被 scene_manager 判 keep_newer、claim 被 ack,
		// location 从此无人删除(幽灵人数)。这是 keep_newer 不漏删的前提之一。
		// 同一幂等键配不同内容按幂等的通行做法拒绝,不当成功回:不走后面的代次栅栏与 CAS,记录一个字节都不改。
		// 代价是第二条链失败、同会话收 3023,客户端走短线重连收敛,只伤活性。双方都为 0(旧版 login)照旧算重放。
		if session.LoginGeneration != in.LoginGeneration {
			l.Infof("Reconnect: replay generation mismatch rejected as stale: player=%d session=%d request_id=%s current_generation=%d incoming_generation=%d",
				in.PlayerId, session.SessionId, in.RequestId, session.LoginGeneration, in.LoginGeneration)
			return &pb.ReconnectResponse{
				Success: false,
				ErrorMessage: fmt.Sprintf("stale reconnect: replay generation mismatch current=%d incoming=%d",
					session.LoginGeneration, in.LoginGeneration),
			}, nil
		}
		// RPC response 丢失后的同请求重放。
		return &pb.ReconnectResponse{Success: true, Session: session}, nil
	}
	if session.State != pb.PlayerSessionState_SESSION_STATE_DISCONNECTING {
		return nil, sessionChangedError("reconnect rejected for player %d: session %d is no longer disconnecting (state=%s)",
			in.PlayerId, session.SessionId, session.State)
	}
	if in.Account != "" && session.Account != "" && in.Account != session.Account {
		return &pb.ReconnectResponse{
			Success:      false,
			ErrorMessage: "session account mismatch",
		}, nil
	}
	// 代次栅栏排在同请求重放之后:重放的代次与记录相等,先判会把丢包重试误拒。
	// 判定基于本次读到的 data,随后的整字节 CAS 以同一份 data 为 expected,判与写之间没有窗口。
	if !loginGenerationAdvances(session.LoginGeneration, in.LoginGeneration) {
		return &pb.ReconnectResponse{
			Success: false,
			ErrorMessage: fmt.Sprintf("stale login generation: current=%d incoming=%d",
				session.LoginGeneration, in.LoginGeneration),
		}, nil
	}

	// 原地改写之前留一份旧会话,只用来推导 gate 索引(这里必然是 DISCONNECTING,推导为 "",按通用规则照传)。
	previous := proto.Clone(session).(*pb.PlayerSession)

	// Update session with new connection info
	session.SessionId = in.NewSessionId
	session.GateId = in.GateId
	session.GateInstanceId = in.GateInstanceId
	// 会话代次与 gate 所在区号都属于新连接,请求为 0(旧版 login)也如实写 0,不保留旧连接的值。
	session.SessionIncarnation = in.SessionIncarnation
	session.GateZoneId = in.GateZoneId
	// 未成年人的截止时刻属于这次登录:login 每次按防沉迷会话账本现填,0 = 不限也如实写 0。
	session.MinorPlayDeadlineMs = in.MinorPlayDeadlineMs
	session.TokenId = in.TokenId
	session.TokenExpiryMs = in.TokenExpiryMs
	session.RequestId = in.RequestId
	// 请求为 0(旧版 login)也照写 0:记录如实表示这条会话没有代次,不保留上一会话的值。
	session.LoginGeneration = in.LoginGeneration
	session.SessionVersion++
	session.State = pb.PlayerSessionState_SESSION_STATE_ONLINE
	session.LastActiveTs = time.Now().UnixMilli()

	updated, err := proto.Marshal(session)
	if err != nil {
		return nil, err
	}

	// ONLINE 写入、ready ZREM、processing claim 撤销在同一 Lua 里完成。
	// monitor 若已 claim 旧会话，其 token/payload 会在这里一起失效。
	result, err := replaceSessionAndCancelLease(l.ctx, l.svcCtx, in.PlayerId, data, updated, 0, previous, session)
	if err != nil {
		return nil, err
	}
	if result != replaceSessionApplied {
		// 不在这里自动重放读改写:走不走重连是调用方按它读到的记录定的,记录变了就由它重读重判,避免基于陈旧 session 生成新会话。
		return nil, sessionChangedError("reconnect rejected for player %d: session changed concurrently", in.PlayerId)
	}

	l.Infof("Reconnect: player=%d new_session=%d gate=%s version=%d login_generation=%d",
		in.PlayerId, in.NewSessionId, in.GateId, session.SessionVersion, session.LoginGeneration)

	return &pb.ReconnectResponse{
		Success: true,
		Session: session,
	}, nil
}
