package accountdirectory

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	dspb "proto/data_service"
	"shared/serviceauth"
)

type roleAppearanceRPC struct {
	dspb.DataServiceClient
	update func(context.Context, *dspb.UpdateRoleAppearanceRequest) (*dspb.UpdateRoleAppearanceResponse, error)
}

func (f roleAppearanceRPC) UpdateRoleAppearance(ctx context.Context, in *dspb.UpdateRoleAppearanceRequest, _ ...grpc.CallOption) (*dspb.UpdateRoleAppearanceResponse, error) {
	return f.update(ctx, in)
}

// login 的对账触发带 login 的调用证明(data_service 用账号目录那一把密钥验)和有界截止时间。
func TestProjectRoleAppearanceSignsAsLoginWithADeadline(t *testing.T) {
	secret := strings.Repeat("c", 32)
	verifier, err := serviceauth.New(map[string]string{"login": secret})
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient(roleAppearanceRPC{update: func(ctx context.Context, in *dspb.UpdateRoleAppearanceRequest) (*dspb.UpdateRoleAppearanceResponse, error) {
		if in.GetPlayerId() != 9201 || in.GetAppearanceId() != "04_mountain_guardian_boy" {
			t.Fatalf("request lost the role or the appearance the caller saw: %v", in)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("call has no deadline")
		}
		if caller, err := verifier.Verify(ctx, MethodPrefix+"UpdateRoleAppearance", in); err != nil || caller != "login" {
			t.Fatalf("caller proof rejected: caller=%q err=%v", caller, err)
		}
		return &dspb.UpdateRoleAppearanceResponse{Updated: true}, nil
	}}, secret)
	updated, err := client.ProjectRoleAppearance(context.Background(), 9201, "04_mountain_guardian_boy")
	if err != nil || !updated {
		t.Fatalf("updated=%t err=%v", updated, err)
	}
}

// 没对成账的每一种失败都回错误:调用方据此拒绝这一次或保留原列表,不会当成「已经对过」。
func TestProjectRoleAppearanceFailureIsNeverAnAnswer(t *testing.T) {
	secret := strings.Repeat("c", 32)
	for _, tc := range []struct {
		name string
		out  *dspb.UpdateRoleAppearanceResponse
		err  error
		want error
	}{
		{name: "外观在投影期间一直变,同参数重放", err: status.Error(codes.Aborted, "unfinished"), want: ErrRetryLater},
		{name: "依赖不可用", err: status.Error(codes.Unavailable, "down"), want: ErrUnavailable},
		{name: "调用证明被拒", err: status.Error(codes.PermissionDenied, "denied"), want: ErrUnavailable},
		{name: "空应答", want: ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient(roleAppearanceRPC{update: func(context.Context, *dspb.UpdateRoleAppearanceRequest) (*dspb.UpdateRoleAppearanceResponse, error) {
				return tc.out, tc.err
			}}, secret)
			updated, err := client.ProjectRoleAppearance(context.Background(), 9201, "04_mountain_guardian_boy")
			if updated || !errors.Is(err, tc.want) {
				t.Fatalf("updated=%t err=%v, want %v", updated, err, tc.want)
			}
		})
	}

	t.Run("没有目录客户端", func(t *testing.T) {
		updated, err := NewClient(nil, secret).ProjectRoleAppearance(context.Background(), 9201, "04_mountain_guardian_boy")
		if updated || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("updated=%t err=%v", updated, err)
		}
	})
}
