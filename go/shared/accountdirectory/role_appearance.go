package accountdirectory

import (
	"context"

	dspb "proto/data_service"
)

// RoleAppearanceProjector 请 data_service 把角色存档里已提交的永久外观投影到账号目录
// (docs/design/role-appearance-directory-projection.md §3.5)。只有 login 用,*Client 实现它。
// 与 Directory 分开:不让 Directory 的所有替身都跟着多实现这个方法。
type RoleAppearanceProjector interface {
	// ProjectRoleAppearance 触发一次投影并等它做完。seenAppearanceID 是调用方在目录副本里看到的外观,只当触发:
	// data_service 写进目录的是它自己从存档读到的已提交外观。返回目录副本是否被改写;
	// 没改写说明副本本来就等于已提交的外观(或这名角色没有存档、已删除)。
	ProjectRoleAppearance(ctx context.Context, player uint64, seenAppearanceID string) (bool, error)
}

var _ RoleAppearanceProjector = (*Client)(nil)

func (c *Client) ProjectRoleAppearance(ctx context.Context, player uint64, seenAppearanceID string) (bool, error) {
	in := &dspb.UpdateRoleAppearanceRequest{PlayerId: player, AppearanceId: seenAppearanceID}
	call, cancel, err := c.prepare(ctx, "UpdateRoleAppearance", in)
	if err != nil {
		return false, err
	}
	defer cancel()
	out, err := c.rpc.UpdateRoleAppearance(call, in)
	if err != nil {
		return false, classify(err)
	}
	if out == nil {
		return false, ErrUnavailable
	}
	return out.GetUpdated(), nil
}
