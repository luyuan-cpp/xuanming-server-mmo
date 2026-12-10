package team

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"match/internal/authority"
	"match/internal/pkg/ctxkeys"
	"match/internal/svc"

	teampb "proto/team"
	"shared/accountdirectory"
	"shared/serviceauth"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const teamMembershipMethod = "/teampb.TeamAuthority/ReadMembership"

type AuthorityServer struct {
	teampb.UnimplementedTeamAuthorityServer
	svc      *svc.ServiceContext
	verifier *serviceauth.Verifier
	secret   string
}

func NewAuthorityServer(s *svc.ServiceContext) (*AuthorityServer, error) {
	secret := strings.TrimSpace(os.Getenv(accountdirectory.SceneSecretEnv))
	verifier, err := serviceauth.New(map[string]string{"scene": secret})
	if err != nil {
		return nil, errors.New("team: scene SQL team read signing secret missing or shorter than 32 bytes")
	}
	return &AuthorityServer{svc: s, verifier: verifier, secret: secret}, nil
}

func (s *AuthorityServer) ReadMembership(ctx context.Context, request *teampb.ReadTeamMembershipRequest) (*teampb.ReadTeamMembershipResponse, error) {
	if md, ok := metadata.FromIncomingContext(ctx); ok && len(md.Get("x-session-detail-bin")) != 0 {
		return nil, status.Error(codes.PermissionDenied, "only internal scene calls are allowed")
	}
	if _, ok := ctxkeys.GetSessionDetails(ctx); ok {
		return nil, status.Error(codes.PermissionDenied, "only internal scene calls are allowed")
	}
	caller, err := s.verifier.Verify(ctx, teamMembershipMethod, request)
	if err != nil || caller != "scene" {
		return nil, status.Error(codes.PermissionDenied, "scene caller proof invalid")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	digest, err := serviceauth.Digest(request)
	if err != nil {
		return nil, status.Error(codes.Internal, "failed to digest the request")
	}
	response := &teampb.ReadTeamMembershipResponse{RequestDigest: digest}
	member, record, err := s.svc.Authority.ReadTeamAdmission(ctx, request.GetAdmission())
	if err != nil {
		// 只读校验,没有结局未知:登记失效、角色冻结、目录这次读不到都带内回。回 Unavailable 的话 PublicationAdmission 会把排空证明打成 Hold。
		// 登记失效和冻结是常态,只有读失败才记错误。
		if !errors.Is(err, authority.ErrOriginalPlayer) {
			logx.WithContext(ctx).Errorf("[team] read membership failed: player=%d err=%v", request.GetAdmission().GetPlayerId(), err)
		}
		response.Retry = true
	} else {
		response.TeamId, response.MembershipEpoch = member.TeamId, member.Epoch
		if record != nil {
			data := &teampb.TeamAuthorityData{}
			if proto.Unmarshal(record.Payload, data) != nil {
				return nil, status.Error(codes.DataLoss, "SQL team original corrupted")
			}
			response.Version, response.Record = record.Version, data.Record
		}
	}
	if err = serviceauth.Sign(teamMembershipMethod+"/reply", response, "team", s.secret, uint64(time.Now().UnixMilli())); err != nil {
		return nil, status.Error(codes.Internal, "failed to sign the response")
	}
	return response, nil
}
