package logic

import (
	"context"
	"os"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"match/internal/svc"
	rankpb "proto/rank"
	"shared/grpckeepalive"
	"shared/tracing"
)

// rankedSeasonInterval 是论剑排位赛季后台的节拍:名局流派增量最多晚这么久并进汇总,换季每一步最多多等这么久。
const rankedSeasonInterval = 5 * time.Second

// startRankedSeason 起论剑排位的赛季后台(authority.MaintainRankedSeasons):并流派增量、换季、给旧季收尾。
// 自成一个循环,不和投榜共用:旧季收尾要连着跑几分钟到几小时,投榜每两秒一轮。
func startRankedSeason(ctx context.Context, s *svc.ServiceContext) {
	s.StartRelayLoop(ctx, "match.ranked_season", rankedSeasonInterval, func(ctx context.Context) {
		if err := maintainRankedSeasons(ctx, s); err != nil {
			s.HoldRelay(err)
			logx.Errorf("ranked season maintenance failed; the next round resumes from the last committed step: %v", err)
		}
	})
}

// maintainRankedSeasons 每轮建一条 rank 连接、用完就关:grpc.NewClient 不当场拨号,只有封榜那几步真调 rank 时才连,平时没有开销。
// 裸客户端的选项同投榜(authority.RunRankPublisher)。
func maintainRankedSeasons(ctx context.Context, s *svc.ServiceContext) error {
	conf := s.Config.GlobalMatch
	conn, err := grpc.NewClient(conf.RankEndpoint, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(tracing.UnaryClientInterceptor()), grpckeepalive.DialOption())
	if err != nil {
		return err
	}
	defer conn.Close()
	return s.Authority.MaintainRankedSeasons(ctx, rankpb.NewRankAdminClient(conn), os.Getenv(conf.RankSecretEnv))
}
