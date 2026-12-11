package logic

import (
	"context"
	"errors"
	"time"

	"match/internal/authority"
	"match/internal/metrics"
	"match/internal/svc"
)

// 终局已落定的局的两份原件(终局原件与成局表里的建房原件)的保留期清空(2026-12-09,
// docs/design/player-data-capacity-and-slimming-audit.md「外围表清理」;数据面见 authority/completion_payload_purge.go)。
// 写法同剧本审核流水的保留期清理:StartRelayLoop 管 safego 点位、每轮 recover、活性与停机排空;一轮连续清页
// (retention_purge.go)。片按 battle_id 分给各副本,总吞吐随副本数增长。
const (
	// completionPayloadRetention 两份原件在终局落定后保留 30 天,供客诉与排查;过期后可签发试炼约战帖的局原件留着,其余清空
	// (authority/completion_payload_purge.go)。更早的资产流水查 transaction_log(保留 180 天)。
	completionPayloadRetention     = 30 * 24 * time.Hour
	completionPayloadPurgeInterval = time.Minute
	// completionPayloadPurgeBudget 是一步(清一页:一次读加一次改;或读最老一行)的时间预算,同剧本审核流水清理。
	completionPayloadPurgeBudget = 3 * time.Second
	// completionPayloadPurgeBatch 每页最多处置的局数。终局原件单行上限 960 KiB,改写要读整行,页比别的清理小。
	completionPayloadPurgeBatch = 100
)

// completionPayloadPurger 是清空循环要的能力(生产实现 *authority.Store),收窄成接口便于替身测试。
type completionPayloadPurger interface {
	ClearPublishedCompletionPayloads(ctx context.Context, retention time.Duration, after authority.CompletionPayloadCursor, limit int) (authority.CompletionPayloadCursor, int64, error)
	OldestUnclearedCompletionMs(ctx context.Context) (uint64, error)
}

// completionPayloadPurge 是清空循环的状态。游标只由这一个循环的 goroutine 读写,不加锁;进程重启从头扫即可(清过的行已不在扫描区间里)。
type completionPayloadPurge struct {
	after authority.CompletionPayloadCursor
}

func startCompletionPayloadPurge(ctx context.Context, s *svc.ServiceContext) {
	purge := &completionPayloadPurge{}
	metrics.SetRetentionMaxAge(metrics.RetentionPurgeCompletionPayload, completionPayloadRetention)
	s.StartRelayLoop(ctx, "match.completion_payload.purge", completionPayloadPurgeInterval, func(ctx context.Context) { purge.round(ctx, s.Authority) })
}

func (p *completionPayloadPurge) round(ctx context.Context, purger completionPayloadPurger) {
	observeRetentionRound(metrics.RetentionPurgeCompletionPayload, p.purgeAndMeasure(ctx, purger))
}

// purgeAndMeasure 连续清页,再读还没清空的最老一行报给逾期告警。失败的那一页不动游标;清空失败也照读最老一行。
func (p *completionPayloadPurge) purgeAndMeasure(ctx context.Context, purger completionPayloadPurger) error {
	purgeErr := drainRetentionPages(func() (bool, error) {
		pageCtx, cancel := context.WithTimeout(ctx, completionPayloadPurgeBudget)
		defer cancel()
		next, cleared, err := purger.ClearPublishedCompletionPayloads(pageCtx, completionPayloadRetention, p.after, completionPayloadPurgeBatch)
		if err != nil {
			return false, err
		}
		p.after = next
		metrics.ObserveCompletionPayloadCleared(cleared)
		return next != (authority.CompletionPayloadCursor{}), nil
	})
	readCtx, cancel := context.WithTimeout(ctx, completionPayloadPurgeBudget)
	defer cancel()
	oldestMs, readErr := purger.OldestUnclearedCompletionMs(readCtx)
	if readErr == nil {
		metrics.SetRetentionOldest(metrics.RetentionPurgeCompletionPayload, oldestMs)
	}
	return errors.Join(purgeErr, readErr)
}
