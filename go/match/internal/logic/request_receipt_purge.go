package logic

import (
	"context"
	"time"

	"match/internal/authority"
	"match/internal/metrics"
	"match/internal/svc"
)

// 玩家请求收据的保留期清理(2026-12-10,docs/design/player-data-capacity-and-slimming-audit.md §9.1;删哪些行、为什么能删见
// authority/request_receipt_purge.go)。写法同终局原件的保留期清空:StartRelayLoop 管 safego 点位、每轮 recover、活性与停机排空;
// 一轮连续清页(retention_purge.go)。各类收据共用这一轮的页数与时间上限:一类扫到末尾接着清下一类,全部扫完这一轮结束;
// 上限先到就停在当前这一类,下一轮接着清。片按发起请求的玩家 id 分给各副本,总吞吐随副本数增长。
//
// 不报「最老一行」:收据积压只多占存储,没有对玩家的保留期承诺;清理坏了由失败轮数(MatchRetentionPurgeFailing)与循环停摆告警报。
const (
	// requestReceiptRetention 终态收据从请求第一次落库起保留 30 天。客户端的原件从第一次落盘起只留 7 天、时钟拨回时最多 14 天
	// (mmorpg-client DurableRequestFileStore.MatchRequestMaxAge);要改短,先确认它仍远长于客户端那一头,否则删掉的 request_id 还会重放。
	requestReceiptRetention     = 30 * 24 * time.Hour
	requestReceiptPurgeInterval = time.Minute
	// requestReceiptPurgeBudget 是一步(清一页:一次读加一次删)的时间预算,同观战意图清理。
	requestReceiptPurgeBudget = 3 * time.Second
	// requestReceiptPurgeBatch 每页最多删的行数;只读索引、按主键删。
	requestReceiptPurgeBatch = 1000
)

// requestReceiptPurger 是清理循环要的能力(生产实现 *authority.Store),收窄成接口便于替身测试。
type requestReceiptPurger interface {
	PurgeExpiredRequestReceipts(ctx context.Context, kind authority.RequestReceiptKind, retention time.Duration, after authority.RequestReceiptCursor, limit int) (authority.RequestReceiptCursor, int64, error)
}

// requestReceiptPurge 是清理循环的状态:正在清第几类(authority.RequestReceiptKinds 的下标)、清到哪。只由这一个循环的 goroutine
// 读写,不加锁;进程重启从头扫即可。
type requestReceiptPurge struct {
	kind  int
	after authority.RequestReceiptCursor
}

func startRequestReceiptPurge(ctx context.Context, s *svc.ServiceContext) {
	purge := &requestReceiptPurge{}
	s.StartRelayLoop(ctx, "match.request_receipt.purge", requestReceiptPurgeInterval, func(ctx context.Context) { purge.round(ctx, s.Authority) })
}

// round 连续清页。失败的那一页不动游标也不换类,下一轮从同一页重试。
func (p *requestReceiptPurge) round(ctx context.Context, purger requestReceiptPurger) {
	observeRetentionRound(metrics.RetentionPurgeRequestReceipt, drainRetentionPages(func() (bool, error) {
		pageCtx, cancel := context.WithTimeout(ctx, requestReceiptPurgeBudget)
		defer cancel()
		kind := authority.RequestReceiptKinds[p.kind]
		next, deleted, err := purger.PurgeExpiredRequestReceipts(pageCtx, kind, requestReceiptRetention, p.after, requestReceiptPurgeBatch)
		if err != nil {
			return false, err
		}
		metrics.ObserveRequestReceiptsPurged(kind.String(), deleted)
		p.after = next
		if next != (authority.RequestReceiptCursor{}) {
			return true, nil
		}
		// 这一类扫到末尾,换下一类;回到第一类说明各类都扫过一遍,这一轮结束。
		p.kind = (p.kind + 1) % len(authority.RequestReceiptKinds)
		return p.kind != 0, nil
	}))
}
