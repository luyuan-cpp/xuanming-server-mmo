package server

import (
	"context"
	"data_service/internal/metrics"
	"data_service/internal/store"
	"errors"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	dspb "proto/data_service"
	"shared/accountdirectory"
	"time"
)

// accountLifecycleReader 是 ReadAccountDirectory 用的同一次目录读(列表 + 注销状态 + 实名 pi)。*store.AccountDirectoryStore 实现它;
// 单测替身没实现时退回只读列表。
type accountLifecycleReader interface {
	ReadWithLifecycle(ctx context.Context, account string, create bool) (*dspb.AccountDirectoryResponse, error)
}

func (s *DataServiceServer) admitDirectory(ctx context.Context, method string, req proto.Message) error {
	if s.svcCtx.AccountDirectoryAuth == nil || s.svcCtx.AccountDirectory == nil {
		return status.Error(codes.Unavailable, "the global account directory is not ready")
	}
	caller, err := s.svcCtx.AccountDirectoryAuth.Verify(ctx, accountdirectory.MethodPrefix+method, req)
	if err != nil || caller != "login" {
		return status.Error(codes.PermissionDenied, "invalid caller proof for the account directory")
	}
	return nil
}

// directoryError 把目录 store 的错误映射成 gRPC status;directoryRPCResult 按同一张映射给指标归类,两处一起改。
func directoryError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, accountdirectory.ErrNotCommitted):
		// 排在最前:它包着原因,原因可能也是别的哨兵。login 收到这个码才释放名字,所以提交结局未知的错误绝不能走到这里。
		logx.Errorf("[account-directory] create failed before the commit point: %v", err)
		return status.Error(codes.Aborted, "the account role was not committed")
	case errors.Is(err, accountdirectory.ErrRetryLater):
		// 排在哨兵前面:它可能包着读失败的原因。回 Aborted 不打成 Hold(规格 §3.6):重放同一请求是安全的。多数方法回它时
		// 这次调用没有结局未知的写;外观投影(UpdateRoleAppearance)写过之后失败也回它,那次写结局可能未知,但投影写的是
		// 存档里的已提交值,重放只会把副本再对成那个值。客户端按方法解读这个码,只有建角才算确定没提交。
		logx.Infof("[account-directory] unfinished, the caller replays the same request: %v", err)
		return status.Error(codes.Aborted, "account directory operation unfinished, replay the same request")
	case errors.Is(err, accountdirectory.ErrInvalid):
		return status.Error(codes.InvalidArgument, "invalid account directory argument")
	case errors.Is(err, accountdirectory.ErrMissing):
		return status.Error(codes.NotFound, "the account or role is not in the directory")
	case errors.Is(err, accountdirectory.ErrFull):
		return status.Error(codes.ResourceExhausted, "the account has reached the global role limit")
	case errors.Is(err, accountdirectory.ErrConflict):
		return status.Error(codes.FailedPrecondition, "the ownership or identity of the account role has changed")
	default:
		logx.Errorf("[account-directory] SQL dependency failed: %v", err)
		return status.Error(codes.Unavailable, "the global account directory is temporarily unavailable")
	}
}

// observeDirectoryRPC 在每个账号目录 RPC 的 defer 里记 data_service_account_directory_rpc_seconds;start 在 defer 语句处求值,
// 即 handler 入口,所以鉴权失败等提前返回也计入。
func observeDirectoryRPC(rpc string, start time.Time, err *error) {
	metrics.ObserveAccountDirectoryRPC(rpc, directoryRPCResult(*err), time.Since(start))
}

// directoryRPCResult 按 handler 实际回给调用方的 gRPC code 归类,与 admitDirectory / admitRoleTrade / directoryError 的映射一一对应:
// NotFound(ErrMissing)→ not_found;PermissionDenied(调用证明无效)、InvalidArgument(ErrInvalid)、ResourceExhausted(ErrFull)、
// FailedPrecondition(ErrConflict)是明确拒绝 → rejected;Unavailable(目录未就绪、SQL 依赖失败)、
// Aborted(ErrNotCommitted 是提交点之前的依赖失败,ErrRetryLater 是投票问不齐、收尾没做完、外观投影没复核上)与其余一切
// (调用方取消 / 超时等)→ error。
func directoryRPCResult(err error) string {
	switch status.Code(err) {
	case codes.OK:
		return metrics.AccountDirectoryResultOK
	case codes.NotFound:
		return metrics.AccountDirectoryResultNotFound
	case codes.PermissionDenied, codes.InvalidArgument, codes.ResourceExhausted, codes.FailedPrecondition:
		return metrics.AccountDirectoryResultRejected
	default:
		return metrics.AccountDirectoryResultError
	}
}
func (s *DataServiceServer) ReadAccountDirectory(ctx context.Context, in *dspb.ReadAccountDirectoryRequest) (_ *dspb.AccountDirectoryResponse, err error) {
	defer observeDirectoryRPC(metrics.AccountDirectoryRPCRead, time.Now(), &err)
	if err := s.admitDirectory(ctx, "ReadAccountDirectory", in); err != nil {
		return nil, err
	}
	// 一律走同一次读:注销状态(docs/design/account-deletion.md §4.3)与实名 pi(real-name-anti-addiction.md §5.1)都在账号行上,
	// 同一条语句读出。注销没装配(冷静期配置非法)时不回注销状态,实名照回:不能因为注销没装配就让防沉迷把账号全当成没实名。
	if reader, ok := s.svcCtx.AccountDirectory.(accountLifecycleReader); ok {
		out, err := reader.ReadWithLifecycle(ctx, in.Account, in.CreateIfMissing)
		if err != nil {
			return nil, directoryError(err)
		}
		if s.svcCtx.AccountDeletions == nil {
			out.Lifecycle = nil
		}
		return out, nil
	}
	out, err := s.svcCtx.AccountDirectory.Read(ctx, in.Account, in.CreateIfMissing)
	if err != nil {
		return nil, directoryError(err)
	}
	return &dspb.AccountDirectoryResponse{Players: out}, nil
}
func (s *DataServiceServer) CreateAccountRole(ctx context.Context, in *dspb.CreateAccountRoleRequest) (_ *dspb.AccountDirectoryResponse, err error) {
	defer observeDirectoryRPC(metrics.AccountDirectoryRPCCreate, time.Now(), &err)
	if err := s.admitDirectory(ctx, "CreateAccountRole", in); err != nil {
		return nil, err
	}
	out, err := accountdirectory.CreateWithInitialCommit(ctx, s.svcCtx.AccountDirectory, in.Account, in.Role)
	if err != nil {
		return nil, directoryError(err)
	}
	return out, nil
}
func (s *DataServiceServer) LookupAccountRole(ctx context.Context, in *dspb.LookupAccountRoleRequest) (_ *dspb.AccountRoleOwnership, err error) {
	defer observeDirectoryRPC(metrics.AccountDirectoryRPCLookup, time.Now(), &err)
	if s.svcCtx.AccountDirectory == nil {
		return nil, status.Error(codes.Unavailable, "the global account directory is not ready")
	}
	if err := s.admitDirectory(ctx, "LookupAccountRole", in); err != nil {
		// 仅此只读方法允许trade独立密钥。Create/Repair/Remove仍只认login，不扩大写权限。
		accepted := false
		if auth := s.svcCtx.SceneManagerDirectoryAuth; auth != nil {
			caller, verifyErr := auth.Verify(ctx, accountdirectory.MethodPrefix+"LookupAccountRole", in)
			accepted = verifyErr == nil && caller == "scene_manager"
		}
		if !accepted {
			if s.svcCtx.AccountRoleTradeAuth == nil || s.svcCtx.AccountRoleTrades == nil {
				return nil, err
			}
			if tradeErr := s.admitRoleTrade(ctx, "LookupAccountRole", in); tradeErr != nil {
				return nil, tradeErr
			}
		}
	}
	out, err := s.svcCtx.AccountDirectory.Lookup(ctx, in.PlayerId)
	if err != nil || !in.IncludeAccountState {
		return out, directoryError(err)
	}
	// EnterGame 的入口闸门(docs/design/account-deletion.md §4.3):读不到状态就不放行,调用方重试。没装配注销时没有注销中的账号。
	if s.svcCtx.AccountDeletions != nil {
		state, err := s.svcCtx.AccountDeletions.AccountDeletionState(ctx, out.Account)
		if err != nil {
			return nil, directoryError(err)
		}
		out.AccountDeletionState = state
	}
	return out, nil
}

// BatchGetPlayerDisplay 只读、不鉴权,与 BatchGetPlayerName 同级:只有展示字段。
func (s *DataServiceServer) BatchGetPlayerDisplay(ctx context.Context, in *dspb.BatchGetPlayerDisplayRequest) (*dspb.BatchGetPlayerDisplayResponse, error) {
	if s.svcCtx.PlayerStoreDisplays == nil {
		return nil, status.Error(codes.Unavailable, "player store not configured")
	}
	if len(in.GetPlayerIds()) > store.PlayerDisplayBatchLimit {
		return nil, status.Errorf(codes.InvalidArgument, "player_ids exceed the limit of %d", store.PlayerDisplayBatchLimit)
	}
	players, err := s.svcCtx.PlayerStoreDisplays.ReadPlayerDisplays(ctx, in.GetPlayerIds())
	if err != nil {
		return nil, directoryError(err)
	}
	return &dspb.BatchGetPlayerDisplayResponse{Players: players}, nil
}

// ReleaseDeadPlayerStoreHolder 见 store.AccountDirectoryStore.ReleaseDeadPlayerStoreHolder 与 ReleaseDeadPlayerStoreHolderIfUnchanged。
// 只有 scene_manager 能调,新路径没打开时回 Unavailable:scene_manager 那边同样按开关调,走到这里说明两边配置不一致,不能假装释放了。
// 带 seen(LeaveScene 判死释放)时按读到的写权行比较并写,读之后有人认领过回 FailedPrecondition,调用方保留 location 重试;
// 不带 seen 只按代次判(无资格撤销之后的补释放)。
func (s *DataServiceServer) ReleaseDeadPlayerStoreHolder(ctx context.Context, in *dspb.ReleaseDeadPlayerStoreHolderRequest) (*emptypb.Empty, error) {
	if err := s.admitPlayerStoreHolders(ctx, "ReleaseDeadPlayerStoreHolder", in); err != nil {
		return nil, err
	}
	var err error
	if seen := in.GetSeen(); seen != nil {
		err = s.svcCtx.PlayerStoreHolders.ReleaseDeadPlayerStoreHolderIfUnchanged(ctx, in.GetPlayerId(), in.GetOwnerEpoch(), seen)
	} else {
		err = s.svcCtx.PlayerStoreHolders.ReleaseDeadPlayerStoreHolder(ctx, in.GetPlayerId(), in.GetOwnerEpoch())
	}
	if errors.Is(err, accountdirectory.ErrConflict) {
		return nil, status.Error(codes.FailedPrecondition, "player store holder row changed since it was read; re-read and re-check before releasing")
	}
	if err != nil {
		return nil, directoryError(err)
	}
	return &emptypb.Empty{}, nil
}

// ReadPlayerStoreHolder 见 store.AccountDirectoryStore.ReadPlayerStoreHolder:判死释放的第一步。鉴权与开关口径同 ReleaseDeadPlayerStoreHolder。
func (s *DataServiceServer) ReadPlayerStoreHolder(ctx context.Context, in *dspb.ReadPlayerStoreHolderRequest) (*dspb.ReadPlayerStoreHolderResponse, error) {
	if err := s.admitPlayerStoreHolders(ctx, "ReadPlayerStoreHolder", in); err != nil {
		return nil, err
	}
	holder, err := s.svcCtx.PlayerStoreHolders.ReadPlayerStoreHolder(ctx, in.GetPlayerId())
	if err != nil {
		return nil, directoryError(err)
	}
	return &dspb.ReadPlayerStoreHolderResponse{Found: holder != nil, Holder: holder}, nil
}

// admitPlayerStoreHolders:写权释放的两个 RPC 只认 scene_manager 的签名(释放会把持有者踢掉);新路径没打开时回 Unavailable。
func (s *DataServiceServer) admitPlayerStoreHolders(ctx context.Context, method string, req proto.Message) error {
	if s.svcCtx.PlayerStoreHolders == nil || s.svcCtx.SceneManagerDirectoryAuth == nil {
		return status.Error(codes.Unavailable, "player store holder release is not ready")
	}
	caller, err := s.svcCtx.SceneManagerDirectoryAuth.Verify(ctx, accountdirectory.MethodPrefix+method, req)
	if err != nil || caller != "scene_manager" {
		return status.Error(codes.PermissionDenied, "caller denied")
	}
	return nil
}

func (s *DataServiceServer) RepairAccountRole(ctx context.Context, in *dspb.RepairAccountRoleRequest) (_ *dspb.AccountDirectoryResponse, err error) {
	defer observeDirectoryRPC(metrics.AccountDirectoryRPCRepair, time.Now(), &err)
	if err := s.admitDirectory(ctx, "RepairAccountRole", in); err != nil {
		return nil, err
	}
	out, err := s.svcCtx.AccountDirectory.Repair(ctx, in.Account, in.Role, in.ExpectedOwnerRevision)
	if err != nil {
		return nil, directoryError(err)
	}
	return &dspb.AccountDirectoryResponse{Players: out}, nil
}
func (s *DataServiceServer) RemoveAccountRoles(ctx context.Context, in *dspb.RemoveAccountRolesRequest) (_ *emptypb.Empty, err error) {
	defer observeDirectoryRPC(metrics.AccountDirectoryRPCRemove, time.Now(), &err)
	if err := s.admitDirectory(ctx, "RemoveAccountRoles", in); err != nil {
		return nil, err
	}
	if err := s.svcCtx.AccountDirectory.Remove(ctx, in.Account, in.Roles); err != nil {
		return nil, directoryError(err)
	}
	return &emptypb.Empty{}, nil
}

// SetAccountRealName 把国家防沉迷系统给的 pi 写到账号行上,只写一次,只认 login(docs/design/real-name-anti-addiction.md §5.1)。
func (s *DataServiceServer) SetAccountRealName(ctx context.Context, in *dspb.SetAccountRealNameRequest) (*dspb.SetAccountRealNameResponse, error) {
	if err := s.admitDirectory(ctx, "SetAccountRealName", in); err != nil {
		return nil, err
	}
	if s.svcCtx.AccountRealNames == nil {
		return nil, status.Error(codes.Unavailable, "account real name store not configured")
	}
	stored, err := s.svcCtx.AccountRealNames.SetRealName(ctx, in.Account, in.RealNamePi)
	if err != nil {
		return nil, directoryError(err)
	}
	return &dspb.SetAccountRealNameResponse{RealNamePi: stored}, nil
}

// ResetAccountRealName 清掉账号行上的 pi(客服重置,§5.2 末),幂等,只认 login。
func (s *DataServiceServer) ResetAccountRealName(ctx context.Context, in *dspb.ResetAccountRealNameRequest) (*dspb.ResetAccountRealNameResponse, error) {
	if err := s.admitDirectory(ctx, "ResetAccountRealName", in); err != nil {
		return nil, err
	}
	if s.svcCtx.AccountRealNames == nil {
		return nil, status.Error(codes.Unavailable, "account real name store not configured")
	}
	had, err := s.svcCtx.AccountRealNames.ResetRealName(ctx, in.Account)
	if err != nil {
		return nil, directoryError(err)
	}
	return &dspb.ResetAccountRealNameResponse{HadRealName: had}, nil
}

// GetAccountRealName 给充值限额闸按玩家查实名,只读,只认 payment(§5.6)。
func (s *DataServiceServer) GetAccountRealName(ctx context.Context, in *dspb.GetAccountRealNameRequest) (*dspb.GetAccountRealNameResponse, error) {
	if s.svcCtx.AccountRealNames == nil || s.svcCtx.PaymentDirectoryAuth == nil {
		return nil, status.Error(codes.Unavailable, "account real name lookup not configured")
	}
	caller, err := s.svcCtx.PaymentDirectoryAuth.Verify(ctx, accountdirectory.MethodPrefix+"GetAccountRealName", in)
	if err != nil || caller != accountdirectory.PaymentCaller {
		return nil, status.Error(codes.PermissionDenied, "real name lookup proof invalid")
	}
	if in.PlayerId == 0 {
		return nil, status.Error(codes.InvalidArgument, "player_id required")
	}
	pi, found, err := s.svcCtx.AccountRealNames.RealNameOfPlayer(ctx, in.PlayerId)
	if err != nil {
		return nil, directoryError(err)
	}
	return &dspb.GetAccountRealNameResponse{Found: found, RealNamePi: pi}, nil
}

// UpsertAccountChannelIdentity 登记或刷新账号最近登录拿到的渠道标识与 open_id,只认 login。
func (s *DataServiceServer) UpsertAccountChannelIdentity(ctx context.Context, in *dspb.UpsertAccountChannelIdentityRequest) (*emptypb.Empty, error) {
	if err := s.admitDirectory(ctx, "UpsertAccountChannelIdentity", in); err != nil {
		return nil, err
	}
	if s.svcCtx.ChannelIdentities == nil {
		return nil, status.Error(codes.Unavailable, "channel identity store not configured")
	}
	if err := s.svcCtx.ChannelIdentities.UpsertChannelIdentity(ctx, in.GetAccount(), in.GetChannel(), in.GetOpenId()); err != nil {
		return nil, directoryError(err)
	}
	return &emptypb.Empty{}, nil
}

// GetPlayerChannelIdentity 查渠道身份与建号时刻(content_guard / chat 用,只读)。给了 player_id 按角色查;
// player_id 为 0 时按 account 查(建角送检时角色还没发号)。角色等级与聊天外观要读存档库,只在 chat 按角色查时给;
// content_guard 用不到它们,它给这次查询的时限只有 150 毫秒,不能让一个慢的存档库拖住送检。
func (s *DataServiceServer) GetPlayerChannelIdentity(ctx context.Context, in *dspb.GetPlayerChannelIdentityRequest) (*dspb.GetPlayerChannelIdentityResponse, error) {
	if s.svcCtx.ChannelIdentities == nil || s.svcCtx.ChannelIdentityAuth == nil {
		return nil, status.Error(codes.Unavailable, "channel identity store not configured")
	}
	// 应答里有账号与平台 openid:只给 content_guard 与 chat(验签器里只有这两个调用方)。
	caller, err := s.svcCtx.ChannelIdentityAuth.Verify(ctx, accountdirectory.MethodPrefix+"GetPlayerChannelIdentity", in)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, status.FromContextError(ctxErr).Err()
		}
		return nil, status.Error(codes.PermissionDenied, "channel identity lookup proof invalid")
	}
	if caller != accountdirectory.ContentGuardCaller && caller != accountdirectory.ChatCaller {
		return nil, status.Error(codes.PermissionDenied, "channel identity lookup proof invalid")
	}
	if in.GetPlayerId() == 0 && in.GetAccount() == "" {
		return nil, status.Error(codes.InvalidArgument, "player_id or account required")
	}
	var out *dspb.GetPlayerChannelIdentityResponse
	switch {
	case in.GetPlayerId() == 0:
		out, err = s.svcCtx.ChannelIdentities.ChannelIdentityOfAccount(ctx, in.GetAccount())
	case caller == accountdirectory.ChatCaller:
		out, err = s.svcCtx.ChannelIdentities.ChatProfileOfPlayer(ctx, in.GetPlayerId())
	default:
		out, err = s.svcCtx.ChannelIdentities.ChannelIdentityOfPlayer(ctx, in.GetPlayerId())
	}
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, accountdirectory.ErrUnavailable) {
			return &dspb.GetPlayerChannelIdentityResponse{Retry: true}, nil
		}
		if errors.Is(err, accountdirectory.ErrInvalid) {
			return nil, directoryError(err)
		}
		logx.Errorf("[channel-identity] read failed player=%d: %v", in.GetPlayerId(), err)
		return &dspb.GetPlayerChannelIdentityResponse{Retry: true}, nil
	}
	return out, nil
}
