package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"data_service/internal/svc"
	dspb "proto/data_service"
	"shared/accountdirectory"
	"shared/serviceauth"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type roleAppearanceUpdaterFake struct {
	calls        int
	playerID     uint64
	appearanceID string
	updated      bool
	err          error
}

func (f *roleAppearanceUpdaterFake) UpdateRoleAppearance(_ context.Context, playerID uint64, appearanceID string) (bool, error) {
	f.calls++
	f.playerID = playerID
	f.appearanceID = appearanceID
	return f.updated, f.err
}

func signUpdateRoleAppearance(t *testing.T, req *dspb.UpdateRoleAppearanceRequest, caller string, stamp uint64) {
	t.Helper()
	if err := serviceauth.Sign(accountdirectory.MethodPrefix+"UpdateRoleAppearance", req, caller, directoryTestSecret, stamp); err != nil {
		t.Fatalf("sign UpdateRoleAppearance: %v", err)
	}
}

func TestUpdateRoleAppearanceAuthValidationAndDelegation(t *testing.T) {
	for _, missing := range []string{"store", "auth"} {
		t.Run("missing-"+missing, func(t *testing.T) {
			sc := &svc.ServiceContext{RoleAppearances: &roleAppearanceUpdaterFake{}, RoleAdmissionAuth: roleAdmissionVerifier(t)}
			if missing == "store" {
				sc.RoleAppearances = nil
			} else {
				sc.RoleAdmissionAuth = nil
			}
			s := NewDataServiceServer(sc)
			req := &dspb.UpdateRoleAppearanceRequest{PlayerId: 1001, AppearanceId: "01_ice_sword_girl"}
			signUpdateRoleAppearance(t, req, "scene", uint64(time.Now().UnixMilli()))
			_, err := s.UpdateRoleAppearance(context.Background(), req)
			if status.Code(err) != codes.Unavailable {
				t.Fatalf("expected Unavailable, got %v", err)
			}
		})
	}

	for _, mode := range []string{"unsigned", "login", "body-changed"} {
		t.Run("auth-"+mode, func(t *testing.T) {
			fake := &roleAppearanceUpdaterFake{}
			s := NewDataServiceServer(&svc.ServiceContext{RoleAppearances: fake, RoleAdmissionAuth: roleAdmissionVerifier(t)})
			req := &dspb.UpdateRoleAppearanceRequest{PlayerId: 1001, AppearanceId: "01_ice_sword_girl"}
			caller := "scene"
			if mode == "login" {
				caller = "login"
			}
			if mode != "unsigned" {
				signUpdateRoleAppearance(t, req, caller, uint64(time.Now().UnixMilli()))
			}
			if mode == "body-changed" {
				req.AppearanceId = "00_reference_topright_boy"
			}
			_, err := s.UpdateRoleAppearance(context.Background(), req)
			if status.Code(err) != codes.PermissionDenied || fake.calls != 0 {
				t.Fatalf("expected PermissionDenied with 0 calls, got err=%v calls=%d", err, fake.calls)
			}
		})
	}

	// login 的对账触发(因外观在删除名单里隐藏角色或拒绝进游戏之前)走账号目录那一把密钥。scene 的密钥签成 login 不算,
	// login 的密钥没装配、签错、签成 scene 也不算:两种调用方各验各的密钥。
	t.Run("login-admitted-by-directory-key", func(t *testing.T) {
		const loginSecret = "account-directory-login-only-secret-0002"
		loginAuth, err := serviceauth.New(map[string]string{"login": loginSecret})
		if err != nil {
			t.Fatal(err)
		}
		sceneAuth, err := serviceauth.New(map[string]string{"scene": directoryTestSecret})
		if err != nil {
			t.Fatal(err)
		}
		const method = accountdirectory.MethodPrefix + "UpdateRoleAppearance"
		for _, tc := range []struct {
			name, caller, secret string
			directoryAuth        *serviceauth.Verifier
			want                 codes.Code
		}{
			{name: "login key", caller: "login", secret: loginSecret, directoryAuth: loginAuth, want: codes.OK},
			{name: "scene key still admitted", caller: "scene", secret: directoryTestSecret, directoryAuth: loginAuth, want: codes.OK},
			{name: "login signed with the scene key", caller: "login", secret: directoryTestSecret, directoryAuth: loginAuth, want: codes.PermissionDenied},
			{name: "scene signed with the login key", caller: "scene", secret: loginSecret, directoryAuth: loginAuth, want: codes.PermissionDenied},
			{name: "login key not configured", caller: "login", secret: loginSecret, directoryAuth: nil, want: codes.PermissionDenied},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fake := &roleAppearanceUpdaterFake{updated: true}
				s := NewDataServiceServer(&svc.ServiceContext{RoleAppearances: fake, RoleAdmissionAuth: sceneAuth, AccountDirectoryAuth: tc.directoryAuth})
				req := &dspb.UpdateRoleAppearanceRequest{PlayerId: 3003, AppearanceId: "04_mountain_guardian_boy"}
				if err := serviceauth.Sign(method, req, tc.caller, tc.secret, uint64(time.Now().UnixMilli())); err != nil {
					t.Fatalf("sign: %v", err)
				}
				resp, err := s.UpdateRoleAppearance(context.Background(), req)
				if status.Code(err) != tc.want {
					t.Fatalf("code = %v, want %v (err=%v)", status.Code(err), tc.want, err)
				}
				wantCalls := 0
				if tc.want == codes.OK {
					wantCalls = 1
					if !resp.GetUpdated() || fake.playerID != 3003 {
						t.Fatalf("unexpected success outcome: resp=%v fake=%+v", resp, fake)
					}
				}
				if fake.calls != wantCalls {
					t.Fatalf("store calls = %d, want %d", fake.calls, wantCalls)
				}
			})
		}
	})

	// 只装配了 login 那一把(scene 的密钥缺失)时服务仍然可用:login 的对账照常,scene 的触发验不过。
	t.Run("only-directory-key-configured", func(t *testing.T) {
		loginAuth, err := serviceauth.New(map[string]string{"login": directoryTestSecret})
		if err != nil {
			t.Fatal(err)
		}
		fake := &roleAppearanceUpdaterFake{}
		s := NewDataServiceServer(&svc.ServiceContext{RoleAppearances: fake, AccountDirectoryAuth: loginAuth})
		byLogin := &dspb.UpdateRoleAppearanceRequest{PlayerId: 3004, AppearanceId: "04_mountain_guardian_boy"}
		signUpdateRoleAppearance(t, byLogin, "login", uint64(time.Now().UnixMilli()))
		if _, err := s.UpdateRoleAppearance(context.Background(), byLogin); err != nil || fake.calls != 1 {
			t.Fatalf("login trigger rejected: err=%v calls=%d", err, fake.calls)
		}
		byScene := &dspb.UpdateRoleAppearanceRequest{PlayerId: 3004, AppearanceId: "04_mountain_guardian_boy"}
		signUpdateRoleAppearance(t, byScene, "scene", uint64(time.Now().UnixMilli()))
		if _, err := s.UpdateRoleAppearance(context.Background(), byScene); status.Code(err) != codes.PermissionDenied || fake.calls != 1 {
			t.Fatalf("scene trigger without the scene key: err=%v calls=%d", err, fake.calls)
		}
	})

	t.Run("invalid-argument", func(t *testing.T) {
		fake := &roleAppearanceUpdaterFake{}
		s := NewDataServiceServer(&svc.ServiceContext{RoleAppearances: fake, RoleAdmissionAuth: roleAdmissionVerifier(t)})
		req := &dspb.UpdateRoleAppearanceRequest{PlayerId: 1001, AppearanceId: "   "}
		signUpdateRoleAppearance(t, req, "scene", uint64(time.Now().UnixMilli()))
		_, err := s.UpdateRoleAppearance(context.Background(), req)
		if status.Code(err) != codes.InvalidArgument || fake.calls != 0 {
			t.Fatalf("expected InvalidArgument, got err=%v calls=%d", err, fake.calls)
		}
	})

	t.Run("ok-and-error-propagation", func(t *testing.T) {
		fake := &roleAppearanceUpdaterFake{updated: true}
		s := NewDataServiceServer(&svc.ServiceContext{RoleAppearances: fake, RoleAdmissionAuth: roleAdmissionVerifier(t)})
		req := &dspb.UpdateRoleAppearanceRequest{PlayerId: 2002, AppearanceId: "00_reference_topright_boy"}
		signUpdateRoleAppearance(t, req, "scene", uint64(time.Now().UnixMilli()))
		resp, err := s.UpdateRoleAppearance(context.Background(), req)
		if err != nil || !resp.GetUpdated() || fake.playerID != 2002 || fake.appearanceID != "00_reference_topright_boy" {
			t.Fatalf("unexpected success outcome: resp=%v err=%v fake=%+v", resp, err, fake)
		}

		fake.err = errors.New("db down")
		req2 := &dspb.UpdateRoleAppearanceRequest{PlayerId: 2002, AppearanceId: "09_bamboo_archer_girl"}
		signUpdateRoleAppearance(t, req2, "scene", uint64(time.Now().UnixMilli()))
		_, err = s.UpdateRoleAppearance(context.Background(), req2)
		if status.Code(err) == codes.OK {
			t.Fatalf("expected error propagation, got nil")
		}
	})
}
