package server

import (
	"context"
	"strings"

	dspb "proto/data_service"
	"shared/accountdirectory"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxAppearanceIDBytes = 64

// UpdateRoleAppearance 处理角色永久外观的目录投影触发(docs/design/role-appearance-directory-projection.md)。
// 请求里的 appearance_id 只是触发方看到的值:写进目录的是存档里已提交的外观(store.UpdateRoleAppearance),
// 所以同一请求重发、迟到、乱序都无害。
func (s *DataServiceServer) UpdateRoleAppearance(ctx context.Context, in *dspb.UpdateRoleAppearanceRequest) (*dspb.UpdateRoleAppearanceResponse, error) {
	if s.svcCtx.RoleAppearances == nil || (s.svcCtx.RoleAdmissionAuth == nil && s.svcCtx.AccountDirectoryAuth == nil) {
		return nil, status.Error(codes.Unavailable, "role appearance service is unavailable")
	}
	if !s.roleAppearanceCallerAdmitted(ctx, in) {
		return nil, status.Error(codes.PermissionDenied, "invalid caller proof for role appearance update")
	}
	appearanceID := strings.TrimSpace(in.GetAppearanceId())
	if in.GetPlayerId() == 0 || appearanceID == "" || len(appearanceID) > maxAppearanceIDBytes {
		return nil, status.Error(codes.InvalidArgument, "player_id and appearance_id must be valid")
	}
	updated, err := s.svcCtx.RoleAppearances.UpdateRoleAppearance(ctx, in.GetPlayerId(), appearanceID)
	if err != nil {
		return nil, directoryError(err)
	}
	return &dspb.UpdateRoleAppearanceResponse{Updated: updated}, nil
}

// roleAppearanceCallerAdmitted 认两种调用证明,各用各的密钥:
//   - scene(RoleAdmissionAuth,与入场登记、改名共用):存盘提交之后的触发、载入时的对账;
//   - login(AccountDirectoryAuth,账号目录那一把):因外观在删除名单里隐藏角色或拒绝进游戏之前的对账(设计文档 §3.5)。
//
// 放开给 login 不扩大它的写权限:这个 RPC 写进目录的值取自存档,谁来调都只能把副本刷成已提交的那个外观。
func (s *DataServiceServer) roleAppearanceCallerAdmitted(ctx context.Context, in *dspb.UpdateRoleAppearanceRequest) bool {
	const method = accountdirectory.MethodPrefix + "UpdateRoleAppearance"
	if auth := s.svcCtx.RoleAdmissionAuth; auth != nil {
		if caller, err := auth.Verify(ctx, method, in); err == nil && caller == "scene" {
			return true
		}
	}
	if auth := s.svcCtx.AccountDirectoryAuth; auth != nil {
		if caller, err := auth.Verify(ctx, method, in); err == nil && caller == "login" {
			return true
		}
	}
	return false
}
