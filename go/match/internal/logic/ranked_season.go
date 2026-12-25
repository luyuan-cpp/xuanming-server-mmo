package logic

import (
	"context"
	"os"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
	"match/internal/metrics"
	"match/internal/svc"
	rankpb "proto/rank"
	"shared/grpcclient"
)

// rankedSeasonInterval 是论剑排位赛季后台的节拍:名局流派增量最多晚这么久并进汇总,换季每一步最多多等这么久。
const rankedSeasonInterval = 5 * time.Second

// rankedSeasonOverdueMaxAge:一轮三件事各有 10 秒期限,十分钟里一次都没读到赛季到期多久,就算读不到了。
const rankedSeasonOverdueMaxAge = 10 * time.Minute

// startRankedSeason 起论剑排位的赛季后台(authority.MaintainRankedSeasons):并流派增量、换季、给旧季收尾。
// 自成一个循环,不和投榜共用:旧季收尾要连着跑几分钟到几小时,投榜每两秒一轮。
func startRankedSeason(ctx context.Context, s *svc.ServiceContext) {
	metrics.RankedSeasonOverdueReading.Expect(rankedSeasonOverdueMaxAge)
	s.StartRelayLoop(ctx, "match.ranked_season", rankedSeasonInterval, func(ctx context.Context) {
		if err := maintainRankedSeasons(ctx, s); err != nil {
			s.HoldRelay(err)
			logx.Errorf("ranked season maintenance failed; the next round resumes from the last committed step: %v", err)
		}
	})
}

// maintainRankedSeasons 每轮建一条 rank 连接、用完就关:NewConn 不当场拨号,只有封榜那几步真调 rank 时才连,平时没有开销。
func maintainRankedSeasons(ctx context.Context, s *svc.ServiceContext) error {
	conf := s.Config.GlobalMatch
	conn, err := grpcclient.NewConn(conf.RankEndpoint)
	if err != nil {
		return err
	}
	defer conn.Close()
	return s.Authority.MaintainRankedSeasons(ctx, rankpb.NewRankAdminClient(conn), os.Getenv(conf.RankSecretEnv))
}
