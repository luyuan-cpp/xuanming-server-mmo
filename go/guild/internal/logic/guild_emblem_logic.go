package logic

import (
	"context"
	"errors"
	"fmt"

	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"guild/internal/constants"
	"guild/internal/data"
	assetpb "proto/common/asset"
	rollbackpb "proto/common/rollback"
	pb "proto/guild"
	scenepb "proto/scene"
	"shared/assetop"
	tablepb "shared/generated/pb/table"
)

const (
	currencyTypeRealDiamond uint32 = 1 // CURRENCY_TYPE_DIAMOND=1，绝不扣帮会资金或绑定灵石
	assetKindEmblemUnlock          = "emblem_unlock"
)

// UnlockGuildEmblem 帮主自愿以个人真实灵石买断本帮永久定制徽记（价格在 GuildEmblem 表，零数值加成）。
func (l *GuildLogic) UnlockGuildEmblem(ctx context.Context, req *pb.UnlockGuildEmblemRequest) (*pb.UnlockGuildEmblemResponse, error) {
	eco := l.economy
	if eco == nil {
		return nil, errEconomyNotEnabled()
	}
	if req.GetClientRequestId() == 0 {
		return &pb.UnlockGuildEmblemResponse{
			ErrorMessage: tipErr(uint32(tablepb.CommonError_kInvalidParameter)),
		}, nil
	}
	resp, _, err := withClientRequest(req.GetClientRequestId(),
		func() (*pb.UnlockGuildEmblemResponse, string, bool, error) {
			return l.replayEmblemUnlock(ctx, eco, req)
		},
		func() (*pb.UnlockGuildEmblemResponse, string, error) { return l.unlockEmblemOnce(ctx, eco, req) },
		func(r *pb.UnlockGuildEmblemResponse) bool { return r.GetOpId() != 0 })
	return resp, err
}

func (l *GuildLogic) replayEmblemUnlock(ctx context.Context, eco *EconomyDeps, req *pb.UnlockGuildEmblemRequest) (*pb.UnlockGuildEmblemResponse, string, bool, error) {
	playerID, hit, found, err := l.clientRequestHit(ctx, eco, req.GetClientRequestId())
	if !found {
		return nil, "", false, err
	}
	if tip := clientRequestMismatch(hit, pb.GuildAssetOpKind_GUILD_ASSET_OP_KIND_EMBLEM_UNLOCK, req.GetEmblemId(), 1, 0); tip != nil {
		return &pb.UnlockGuildEmblemResponse{ErrorMessage: tip}, resultRequestConflict, true, nil
	}
	order, reason := orderViewOf(hit.Op.Status, hit.Op.LastReason, hit.Op.ReasonTipID)
	return &pb.UnlockGuildEmblemResponse{
		ErrorMessage: donationRejectTip(order, reason),
		Replayed:     true,
		OpId:         hit.Op.OpID,
		Status:       order,
		ReasonTipId:  reason,
		EmblemId:     hit.Op.RefID,
		CostDiamond:  chargedDiamond(hit.Op),
		Guild:        l.freshGuildInfo(ctx, hit.Op.GuildID, playerID),
	}, resultReplayed, true, nil
}

// chargedDiamond 是这笔买断下单时要扣的灵石,从指令载荷里读。不能拿表里的现价顶替:下单之后价格可能调过。
// 载荷解不开时回 0,只影响重放回包里的展示。
func chargedDiamond(row data.AssetOpRow) uint64 {
	op, err := row.AssetOp()
	if err != nil {
		logx.Errorf("[GuildEmblem] Read charged price for replay failed op_id=%d: %v", row.OpID, err)
		return 0
	}
	var total uint64
	for _, c := range op.Bundle.GetCurrencies() {
		total += c.GetAmount()
	}
	return total
}

func (l *GuildLogic) unlockEmblemOnce(ctx context.Context, eco *EconomyDeps, req *pb.UnlockGuildEmblemRequest) (*pb.UnlockGuildEmblemResponse, string, error) {
	start := eco.Now()
	playerID, g, tip, err := l.economyCaller(ctx)
	if err != nil {
		return nil, resultOfFault(err), err
	}
	if tip != nil {
		return &pb.UnlockGuildEmblemResponse{ErrorMessage: tip}, resultNotMember, nil
	}
	if eco.Loop == nil {
		return &pb.UnlockGuildEmblemResponse{ErrorMessage: assetChannelDisabledTip()}, resultDisabled, nil
	}
	price, ok := guildEmblemPrice(req.GetEmblemId())
	if !ok {
		return &pb.UnlockGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrEmblemInvalid),
		}, resultNotFound, nil
	}
	if req.GetExpectedPriceDiamond() != price {
		return &pb.UnlockGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrEmblemPriceChanged),
			EmblemId:     req.GetEmblemId(),
			CostDiamond:  price,
		}, resultOtherReject, nil
	}
	if g.LeaderID != playerID {
		return &pb.UnlockGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrNotLeader),
		}, resultRank, nil
	}
	if (g.UnlockedEmblemBits & (uint64(1) << (req.GetEmblemId() - 1))) != 0 {
		return &pb.UnlockGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrEmblemAlreadyUnlocked),
			EmblemId:     req.GetEmblemId(),
			Guild:        l.guildInfoFor(ctx, g, playerID),
		}, resultOtherReject, nil
	}
	deadlineAfterMs, ok := assetOpDeadlineMs()
	if !ok {
		return nil, resultError, status.Errorf(codes.Internal, "GuildRule row %d missing", guildRuleRowID)
	}
	bundle := &assetpb.AssetBundle{Currencies: []*assetpb.CurrencyAmount{{
		CurrencyType: currencyTypeRealDiamond,
		Amount:       price,
	}}}
	payload, err := proto.Marshal(bundle)
	if err != nil {
		return nil, resultError, fmt.Errorf("marshal emblem unlock bundle: %w", err)
	}
	token, err := newAssetOpToken()
	if err != nil {
		return nil, resultError, err
	}
	opID, tip := l.mintAssetOpID(ctx, eco, playerID)
	if tip != nil {
		return &pb.UnlockGuildEmblemResponse{ErrorMessage: tip}, resultIDUnavailable, nil
	}
	startMs := uint64(start.UnixMilli())
	deadlineMs := startMs + deadlineAfterMs
	reserved, err := eco.Repo.ReserveGuildEmblemUnlock(ctx, data.EmblemUnlockReserve{
		OpID:            opID,
		PlayerID:        playerID,
		GuildID:         g.GuildID,
		EmblemID:        req.GetEmblemId(),
		DeadlineMs:      deadlineMs,
		LeaseUntilMs:    startMs + durationMs(eco.Lease),
		LeaseToken:      token,
		NowMs:           startMs,
		Payload:         payload,
		ClientRequestID: req.GetClientRequestId(),
	})
	if errors.Is(err, data.ErrClientRequestReplayed) {
		return nil, resultReplayed, errClientRequestRaced
	}
	if errors.Is(err, data.ErrGuildEmblemAlreadyUnlocked) {
		return &pb.UnlockGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrEmblemAlreadyUnlocked),
			EmblemId:     req.GetEmblemId(),
		}, resultOtherReject, nil
	}
	if errors.Is(err, data.ErrRankTooLow) {
		return &pb.UnlockGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrNotLeader),
		}, resultRank, nil
	}
	if errors.Is(err, data.ErrGuildEmblemUnlockPending) {
		// 这枚徽记已有一笔买断在途:不再扣第二笔灵石,等那一笔有结局(到账即已解锁,没扣成才能重新买)。
		return &pb.UnlockGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrAssetPending),
			EmblemId:     req.GetEmblemId(),
			CostDiamond:  price,
		}, resultPendingGuard, nil
	}
	if err != nil {
		rejectTip, result, fault := l.economyTip(ctx, playerID, g.GuildID, err)
		if fault != nil {
			return nil, result, fault
		}
		return &pb.UnlockGuildEmblemResponse{ErrorMessage: rejectTip}, result, nil
	}
	l.deliverNow(ctx, eco, assetop.Op{
		OpID:          opID,
		PlayerID:      playerID,
		Stream:        assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_DEBIT,
		Seq:           reserved.Seq,
		StreamEpoch:   reserved.StreamEpoch,
		CorrelationID: opID,
		TxType:        uint32(rollbackpb.TransactionType_TX_GUILD_EMBLEM_UNLOCK),
		Bundle:        bundle,
		DeadlineMs:    deadlineMs,
		LeaseToken:    token,
	}, assetKindEmblemUnlock)

	// 「帮徽变了」的全帮推送与摘要不在这里发:它们挂在指令终结的提交后回调上(afterEmblemUnlockFinalized),
	// 当场到账与后台循环补到账共用那一处,也不依赖下面这次回读成功。
	order, reason := l.settledView(ctx, eco, assetop.OpKey{OpID: opID, PlayerID: playerID})
	return &pb.UnlockGuildEmblemResponse{
		ErrorMessage: donationRejectTip(order, reason),
		OpId:         opID,
		Status:       order,
		ReasonTipId:  reason,
		EmblemId:     req.GetEmblemId(),
		CostDiamond:  price,
		Guild:        l.freshGuildInfo(ctx, g.GuildID, playerID),
	}, resultApplied, nil
}

// afterEmblemUnlockFinalized 是 OnAssetFinalized 给帮徽买断开的分支:一笔买断**到账**之后,把「帮徽变了」告诉全帮;
// **没扣成**时只告诉下单人。
//
// 为什么到账不像捐献 / 兑换那样只告诉下单人:买断到账改的是**帮会**的字段(unlocked_emblem_bits、emblem_skin_id),
// 全帮每个人的 GuildInfo 都跟着变。
//
// 没扣成(REJECTED / ABORTED / ABANDONED)时帮会没有变,不扇出、也不能推 EMBLEM_CHANGED(客户端会提示"帮徽已更换")。
// 但下单人得知道结局:后台循环终结的那一笔,他最后看到的是回包里的"正在结算",而重拉 GuildInfo 只能看到徽记还锁着,
// 看不出这一笔已经了结、灵石没扣、可以重新买。所以给他一个人推 EMBLEM_UNLOCK_NOT_CHARGED(2026-12-05 补,
// fair-monetization-v2-asset-seams.md §1.6);同步投递里终结的不推 —— 结局已经在回包里(REJECTED 还带着拒绝原因的 tip)。
// 部分扣款(APPLIED_PARTIAL)什么都不推:"没扣成"对它不成立;单币种扣款实际不会出现,只可能来自人工终结,
// assetop 已记 ERROR 转人工补偿,由人工联系玩家。三种情形下单人的摘要都在 OnAssetFinalized 开头已经 bump。
//
// 扣到了账、徽记却没置上(op.EmblemRefundOwed:帮会已解散 / 编号无效,数据层同一事务已记待退款行)也只告诉下单人:
// 帮会没有变,"帮徽已更换"是假话;"没扣成"也不对,灵石此刻确实扣走了。所以单有一类 EMBLEM_UNLOCK_REFUNDING(2026-12-22 补):
// 没解锁、灵石正在原额退回;退款到账另推 DELIVERY_DONE(OnAssetFinalized 的 EMBLEM_REFUND 分支)。同步投递里终结的同样不推,
// 回包里 APPLIED 带着没置上的原因。有没有置上以数据层这次事务的结论为准,不靠下面重读帮会去猜:
// 2026-12-19 之前编号无效的那一笔帮会还在,读得到成员,全帮都收到一条"帮徽已更换"。
//
// 为什么挂在终结的提交后回调上,而不是写在 UnlockGuildEmblem 里(2026-12-05 之前写在那里):
//   - 后台重投循环终结的那一笔(下单时 scene 不可达、同步预算不够、玩家当时扣不了)根本不经过那个 RPC,
//     全帮与下单人都收不到任何提示,下单人的界面一直停在"处理中";
//   - 当场到账的那一笔,RPC 也可能在回读指令状态时失败或已被取消(客户端断线),那时帮徽其实已经换了。
//
// 两条路径共用这一处,与"资产终结的提示只有 OnAssetFinalized 一个出口"一致(landing-recovery-sync-digest.md §3.3 表第 8 行)。
//
// 收件人取**终结之后**的成员(GetGuild;terminate 在回调之前已经失效缓存),不是下单那一刻的:
// 后台循环可能在下单之后很久才终结,期间有人进出。
//
// 读失败只记日志:推送与摘要都是提示,事实源是库里的 guild 行,成员下次打开帮会界面时的拉取兜底;
// 它跑在提交之后,不能把一次已提交的终结报成失败,也不能 panic。
func (l *GuildLogic) afterEmblemUnlockFinalized(ctx context.Context, op data.FinalizedOp) {
	switch op.Status {
	case assetop.StatusApplied:
		if op.EmblemRefundOwed {
			l.tellEmblemBuyer(ctx, op, pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_UNLOCK_REFUNDING)
			return
		}
	case assetop.StatusRejected, assetop.StatusAborted, assetop.StatusAbandoned:
		l.tellEmblemBuyer(ctx, op, pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_UNLOCK_NOT_CHARGED)
		return
	default:
		return
	}
	if l.repo == nil {
		// 正常路径不会发生(生产必有 repo),与 notify / bumpSync 同一套防御。
		logx.Errorf("[GuildEmblem] Guild repo not wired; emblem change fan-out dropped op_id=%d guild_id=%d", op.OpID, op.GuildID)
		return
	}
	g, err := l.repo.GetGuild(ctx, op.GuildID)
	if err != nil {
		logx.Errorf("[GuildEmblem] Reload guild for emblem change fan-out failed op_id=%d guild_id=%d: %v", op.OpID, op.GuildID, err)
		return
	}
	l.fanOutEmblemChanged(ctx, g, op.PlayerID)
}

// tellEmblemBuyer 把一笔买断的结局只推给下单人。同步投递里终结的不推:他手上有回包,结局就在里面。
func (l *GuildLogic) tellEmblemBuyer(ctx context.Context, op data.FinalizedOp, kind pb.GuildChangeKind) {
	if isSyncDelivery(ctx) {
		return
	}
	l.notify(ctx, kind, op.GuildID, 0, op.PlayerID, []uint64{op.PlayerID})
}

// fanOutEmblemChanged 把「帮徽变了」发给 g 里的人。g 为 nil = 徽记置上之后、重读之前帮会解散了:没有人可以告知。
// (扣到账却无处落位的那一笔在 afterEmblemUnlockFinalized 里已经返回,走不到这里。)
//
//   - 摘要(落地后的提示):全帮,两条路径都 bump —— 当场到账的回包与推送同样可能在断线时丢。
//   - 推送(在线时的提示):当场到账的,下单人手上有回包,不推他(§14:操作者不在收件人里);
//     后台循环终结的没有操作者,下单人也在等结局,全帮都推,target 填下单人(与 OnAssetFinalized 其它异步推送同形)。
func (l *GuildLogic) fanOutEmblemChanged(ctx context.Context, g *data.GuildData, buyerID uint64) {
	if g == nil {
		return
	}
	l.bumpSync(membersPlus(g), scenepb.SyncDomain_SYNC_DOMAIN_GUILD)
	if isSyncDelivery(ctx) {
		l.notify(ctx, pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_CHANGED, g.GuildID, buyerID, 0, membersExcept(g, buyerID))
		return
	}
	l.notify(ctx, pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_CHANGED, g.GuildID, 0, buyerID, membersExcept(g))
}

// EquipGuildEmblem 帮主免费在默认帮徽（0）与本帮已解锁的定制帮徽之间切换。
func (l *GuildLogic) EquipGuildEmblem(ctx context.Context, req *pb.EquipGuildEmblemRequest) (*pb.EquipGuildEmblemResponse, error) {
	who := callerOf(ctx, 0)
	if err := requireClientSession(who); err != nil {
		return nil, err
	}
	if _, exists := guildEmblemPrice(req.GetEmblemId()); !exists && req.GetEmblemId() != 0 {
		return &pb.EquipGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrEmblemInvalid),
		}, nil
	}
	g, err := l.repo.ResolvePlayerGuild(ctx, who.playerID)
	if err != nil {
		return nil, err
	}
	if g == nil || g.GuildID == 0 {
		return &pb.EquipGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrNotInGuild),
		}, nil
	}
	guildID := g.GuildID
	snapshot, err := l.repo.EquipGuildEmblem(ctx, guildID, who.playerID, req.GetEmblemId())
	switch {
	case err == nil:
	case errors.Is(err, data.ErrGuildEmblemNotUnlocked):
		return &pb.EquipGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrEmblemNotUnlocked),
		}, nil
	case errors.Is(err, data.ErrRankTooLow):
		return &pb.EquipGuildEmblemResponse{
			ErrorMessage: tipErr(constants.ErrNotLeader),
		}, nil
	default:
		if tip, mappedErr := l.mapWriteErr(ctx, who.playerID, guildID, guildID, err); mappedErr != nil || tip != nil {
			return &pb.EquipGuildEmblemResponse{ErrorMessage: tip}, mappedErr
		}
	}
	l.notify(ctx, pb.GuildChangeKind_GUILD_CHANGE_KIND_EMBLEM_CHANGED, guildID, who.playerID, 0,
		membersExcept(snapshot, who.playerID))
	l.bumpSync(membersPlus(snapshot), scenepb.SyncDomain_SYNC_DOMAIN_GUILD)
	return &pb.EquipGuildEmblemResponse{
		Guild: l.guildInfoFor(ctx, snapshot, who.playerID),
	}, nil
}
