package logic

import (
	"context"
	"time"

	"match/internal/metrics"
	"match/internal/svc"
)

// InitGatherSlots 建本副本的备战槽(GlobalMatch.GatherSlots)。它属于数据面:RespondChallenge、整队开战、帮会历练开局等
// RPC 提交成局后要占槽异步备战,槽为 nil 时会在 RPC 里同步跑最长约 110 秒的备战、超过调用超时。
// StartMatcherLoop 会调它;不起撮合循环的 canary 副本(发布轨道设计 §2.5)要单独调。
func InitGatherSlots(svcCtx *svc.ServiceContext) {
	svcCtx.GlobalGatherSlots = make(chan struct{}, svcCtx.Config.GlobalMatch.GatherSlotCount())
}

// StartMatcherLoop 启动匹配的全部后台循环。多副本安全:撮合按池归属分工(poolowner),提交点在 SQL 事务里复核,
// 恢复靠工作租约与行锁;循环本身不持任何 Redis 锁。
func StartMatcherLoop(ctx context.Context, svcCtx *svc.ServiceContext) {
	InitGatherSlots(svcCtx)
	readyCursor := &globalReadyCursor{}
	svcCtx.StartRelayLoop(ctx, "match.global.ready.scan", 500*time.Millisecond, func(ctx context.Context) { readyCursor.round(ctx, svcCtx) })
	// 到期终局恢复自成一个循环(2026-10-30,global_outcome_recover.go):翻页游标是这个循环的局部状态,只有它读写;
	// 不按池归属分工,所有副本都跑,幂等靠 SQL 行锁与条件。装配在 GlobalGatherSlots 之后,与成局发起的初始化顺序无关。
	outcomeRecovery := &globalOutcomeRecovery{}
	svcCtx.StartRelayLoop(ctx, "match.global.outcome.recover", globalOutcomeRecoverInterval, func(ctx context.Context) {
		outcomeRecovery.round(ctx, svcCtx.Authority, svcCtx.HoldRelay)
	})
	// 已提交成局的 Pending 恢复与新成局分开两个循环:恢复变慢不拖住撮合节拍。
	svcCtx.StartSourceLoop(ctx, "match.global", 500*time.Millisecond, func(ctx context.Context) { runGlobalRound(ctx, svcCtx) })
	StartGlobalPoolMatcher(ctx, svcCtx)
	// 到期成局巡检只报数(2026-10-22 评审补,global_expired_audit.go),与上面的恢复循环分开:不占它的 500ms 节拍。
	// 三组读数连着十拍一次都没读成就算读不到(metrics/outcome.go)。
	metrics.StrandedFormationsReading.Expect(10 * globalExpiredAuditInterval)
	metrics.DeadlineAbortOverdueReading.Expect(10 * globalExpiredAuditInterval)
	metrics.OutcomeOutboxBacklogReading.Expect(10 * globalExpiredAuditInterval)
	svcCtx.StartRelayLoop(ctx, "match.global.expired.audit", globalExpiredAuditInterval, func(ctx context.Context) { auditStrandedExpiredFormations(ctx, svcCtx) })
	// 观战索引定期清理与意图保留期清理(global_spectator.go)。
	startGlobalSpectateMaintenance(ctx, svcCtx, globalSpectateCleanupInterval, globalSpectatorIntentPurgeInterval)
	// 剧本审核流水的保留期清理(battle_script_review_purge.go)。
	startBattleScriptReviewPurge(ctx, svcCtx)
	// 已发布终局原件的保留期清空(completion_payload_purge.go)。
	startCompletionPayloadPurge(ctx, svcCtx)
	// 玩家请求收据的保留期清理(request_receipt_purge.go)。
	startRequestReceiptPurge(ctx, svcCtx)
	// 论剑排位的赛季后台:并流派增量、换季、给旧季收尾(ranked_season.go)。
	startRankedSeason(ctx, svcCtx)
}
