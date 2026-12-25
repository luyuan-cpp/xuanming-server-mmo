package logic

// 帮徽买断的原额自动退回(2026-12-07,docs/design/fair-monetization-v2-asset-seams.md §1.4)。
//
// 帮主用个人灵石买断帮徽,扣款到账时帮会已解散(或徽记编号无效):资产终结事务同一事务记一行待退款
// (data.insertEmblemRefundOwedTx)。本文件的转换把它变成一条 GUILD_CREDIT 退款指令,之后由资产重投循环投递,
// 原扣款包原样退回下单人。
//
// 与帮战待入账行(war_logic.go convertWarCreditOwed)同一套规矩,区别只有指令号:那边是结算事务前预发、存在行里的;
// 这边终结之前不知道要不要退,退款指令号由本循环在事务外现发(mintAssetOpID),没转成就作废(号段只进不退)。
// 幂等不靠号,靠待退款行的主键(买断指令号):转换在持着他的护栏副本之后读到本行还在才插指令,插完同一事务删本行。
//
// 水平扩展:每个 stable 副本都跑(挂在 trial_background.go 的待入队循环上),不选主、不分片、不加分布式锁;
// 多个副本同时转同一行,行锁把它们排成一列,先到的转走,后到的读到行已不在(EmblemRefundGone)、整笔回滚。
// 副本加减不影响正确性,只影响同一行被重复尝试的次数。

import (
	"context"

	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/metric"

	"guild/internal/data"
	"shared/authoritysql"
)

// 帮徽买断待退款积压:与帮战待入账同一写法,跟着同一个循环刷新;告警 GuildEmblemRefundOwedStuck(deploy/k8s/asset-channel-alerts.yaml)。
var guildAssetEmblemRefundOwedRows = metric.NewGaugeVec(&metric.GaugeVecOpts{
	Namespace: "guild",
	Subsystem: "asset",
	Name:      "emblem_refund_owed_rows",
	Help:      "Backlog rows in the emblem buyout pending refund table (counted up to 10000). Not going down for a long time means the buyer's pending ops stay full, the role stays frozen for a long time (consignment), or the allocator is unavailable.",
})

// emblemRefundOwedStats 是一轮帮徽买断待退款转换的小结(日志与单测用)。failed 不含「写闸门冻结」(确定没写,下一轮再来)。
type emblemRefundOwedStats struct {
	scanned, converted, stillFull, frozen, abandoned, gone, failed int
}

// convertEmblemRefundOwed 跑一轮帮徽买断待退款转换:从游标处翻页读 guild_emblem_refund_owed,逐行发号并转成退款指令
// (data.EconomyRepo.ConvertEmblemRefundOwed:护栏副本 → 分 seq → 插指令 → 删行,同一事务)。
// 一轮至多看 owedMaxRowsPerRound 行,看不完下一轮从游标接着看,读到表尾回到表头;某人本轮已判仍满 / 仍冻结,
// 他名下其余行本轮不再试(也不再为它们发号)。仍满、仍冻结都是确定的「什么都没写」,不算失败(不 Hold 排空):
// 寄售中的角色可能冻好几天,算失败的话排空就永远证明不了。发号失败与事务失败算失败。
func (l *GuildLogic) convertEmblemRefundOwed(ctx context.Context, after data.EmblemRefundOwedCursor) (data.EmblemRefundOwedCursor, emblemRefundOwedStats) {
	next := after
	var stats emblemRefundOwedStats
	eco := l.economy
	if eco == nil || eco.Repo == nil {
		return next, stats
	}
	waiting := make(map[uint64]struct{})
	for stats.scanned < owedMaxRowsPerRound {
		if ctx.Err() != nil {
			return next, stats
		}
		page, err := eco.Repo.ListEmblemRefundOwed(ctx, next, owedPageSize)
		if err != nil {
			if ctx.Err() == nil {
				stats.failed++
				logx.Errorf("[GuildEconomy] List owed emblem refunds failed, round ends: %v", err)
			}
			return next, stats
		}
		for _, owed := range page {
			if ctx.Err() != nil {
				return next, stats
			}
			stats.scanned++
			if _, skip := waiting[owed.PlayerID]; !skip {
				l.convertOneEmblemRefund(ctx, eco, owed, waiting, &stats)
			}
			next = owed.Cursor()
		}
		if len(page) < owedPageSize {
			next = data.EmblemRefundOwedCursor{}
			break
		}
	}
	if stats.converted > 0 || stats.abandoned > 0 || stats.failed > 0 {
		logx.Infof("[GuildEconomy] Owed emblem refund round: scanned=%d converted=%d still_full=%d frozen=%d abandoned=%d gone=%d failed=%d",
			stats.scanned, stats.converted, stats.stillFull, stats.frozen, stats.abandoned, stats.gone, stats.failed)
	}
	return next, stats
}

// convertOneEmblemRefund 给一行待退款发号并转换,按去向记进 stats;仍满 / 仍冻结的下单人记进 waiting,本轮不再试他。
func (l *GuildLogic) convertOneEmblemRefund(ctx context.Context, eco *EconomyDeps, owed data.EmblemRefundOwed,
	waiting map[uint64]struct{}, stats *emblemRefundOwedStats) {
	refundOpID, tip := l.mintAssetOpID(ctx, eco, owed.PlayerID)
	if tip != nil {
		// mintAssetOpID 已打 ERROR;号发不出来就转不了,行留着,下一轮再来。
		if ctx.Err() == nil {
			stats.failed++
		}
		return
	}
	nowMs := uint64(eco.Now().UnixMilli())
	status, err := eco.Repo.ConvertEmblemRefundOwed(ctx, owed, refundOpID, nowMs)
	switch {
	case err != nil:
		if ctx.Err() == nil && !authoritysql.IsWriterFrozen(err) {
			stats.failed++
		}
		logx.Errorf("[GuildEconomy] Convert owed emblem refund of purchase op %d (player %d) failed, will retry on a later round: %v",
			owed.PurchaseOpID, owed.PlayerID, err)
	case status == data.EmblemRefundConverted:
		stats.converted++
		logx.Infof("[GuildEconomy] Owed emblem refund converted purchase_op_id=%d refund_op_id=%d player_id=%d guild_id=%d emblem_id=%d",
			owed.PurchaseOpID, refundOpID, owed.PlayerID, owed.GuildID, owed.EmblemID)
	case status == data.EmblemRefundStillFull:
		stats.stillFull++
		waiting[owed.PlayerID] = struct{}{}
	case status == data.EmblemRefundFrozen:
		stats.frozen++
		waiting[owed.PlayerID] = struct{}{}
	case status == data.EmblemRefundAbandoned:
		// 挂起判定挡着有欠款的角色进删角冻结,正常走不到;走到了说明角色是绕过护栏删掉的,打 ERROR 留痕。
		stats.abandoned++
		logx.Errorf("[GuildEconomy] Owed emblem refund of purchase op %d abandoned: player %d has been removed", owed.PurchaseOpID, owed.PlayerID)
	case status == data.EmblemRefundGone:
		stats.gone++
	}
}

// reportEmblemRefundOwedBacklog 上报帮徽买断待退款表的积压行数(数到 trialOwedRowsGaugeCap 为止)。读失败只记日志,gauge 保持上一轮的值。
func (l *GuildLogic) reportEmblemRefundOwedBacklog(ctx context.Context) {
	eco := l.economy
	if eco == nil || eco.Repo == nil || ctx.Err() != nil {
		return
	}
	n, err := eco.Repo.CountEmblemRefundOwed(ctx, trialOwedRowsGaugeCap)
	if err != nil {
		if ctx.Err() == nil {
			logx.Errorf("[GuildEconomy] Count owed emblem refunds failed, backlog gauge not updated: %v", err)
		}
		return
	}
	guildAssetEmblemRefundOwedRows.Set(float64(n))
	emblemRefundOwedRowsReading.Refreshed()
}
