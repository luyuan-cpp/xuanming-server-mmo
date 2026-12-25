package inbox

import (
	"context"
	"fmt"

	"player_inbox/internal/constants"

	componentpb "proto/common/component"
	inboxpb "proto/player_inbox"

	"github.com/zeromicro/go-zero/core/logx"
)

// 对账(设计 §9.3):收件箱的终结记录 vs 玩家**已落盘**的消费账本。只有运维手工的单人入口 ReconcilePlayer。
//
// 存档回退不靠定时扫描发现:玩家换归属后头一次拉取时当场核对(checksCursorBehind),报警之后再用这里逐人查全。
// 原来每小时一轮的定时对账 2026-12-24 删除:它每轮至多核对 2000 名玩家,战斗结算的量级下永远只是抽样,加副本也追不上。
//
// 账本经 data_service.GetPlayerInboxLedger 读(TiDB player_store 资产行,和写权行出自同一条语句)。读不到存档(found=false)时
// 结论是 unknown,不比对;账本结构不合法(validLedger,与 C++ ValidateLedger 同口径)也是「无法核对」,不是「无差异」。

// LedgerReader 读一名玩家已落盘的收件箱账本。found=false = 没有这名玩家的存档;
// found=true 时账本非 nil(玩家从未消费过收件箱时是空消息)。
type LedgerReader interface {
	ReadInboxLedger(ctx context.Context, playerID uint64) (ledger *componentpb.PlayerInboxLedgerComp, found bool, err error)
}

// DecidedThrough 返回账本里某个域的水位;账本里没有该域时为 0。按 domain 字段查找,不靠下标(AGENTS §11.6)。
func DecidedThrough(ledger *componentpb.PlayerInboxLedgerComp, domain inboxpb.PlayerInboxDomain) uint64 {
	for _, c := range ledger.GetCursors() {
		if c.GetDomain() == uint32(domain) {
			return c.GetDecidedThroughSeq()
		}
	}
	return 0
}

// ReconcilePlayer 是运维手工对账入口:按单个玩家比对收件箱与已落盘账本,报告两类差异
// (FINAL_NOT_IN_LEDGER / PENDING_BUT_DECIDED,见 reconcileDiff)。只读,不改任何状态。
// 账本结构不合法时返回 error(适配层折成 kPlayerInboxStoreUnavailable 并记 ERROR):那份账本当不了证据,
// 回一个空的 diffs 会被读成「无差异」。
func (s *Store) ReconcilePlayer(ctx context.Context, req *inboxpb.ReconcilePlayerInboxRequest, ledgers LedgerReader) (*inboxpb.ReconcilePlayerInboxResponse, error) {
	resp := &inboxpb.ReconcilePlayerInboxResponse{}
	domain := req.GetDomain()
	if req.GetPlayerId() == 0 {
		resp.ErrorMessage = tipOf(constants.ErrInvalidParameter)
		return resp, nil
	}
	if domain != inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_UNSPECIFIED {
		if _, ok := s.registry.Domain(domain); !ok {
			resp.ErrorMessage = tipOf(constants.ErrInvalidParameter)
			return resp, nil
		}
	}
	if ledgers == nil {
		return nil, fmt.Errorf("inbox: ReconcilePlayer has no ledger reader")
	}
	readCtx, cancel := context.WithTimeout(ctx, constants.LedgerReadTimeout)
	ledger, found, err := ledgers.ReadInboxLedger(readCtx, req.GetPlayerId())
	cancel()
	if err != nil {
		return nil, fmt.Errorf("inbox: read persisted ledger player=%d: %w", req.GetPlayerId(), err)
	}
	resp.LedgerFound = found
	if !found {
		return resp, nil // unknown:读不到存档,不比对
	}
	if !validLedger(ledger) {
		return nil, fmt.Errorf("inbox: persisted inbox ledger of player=%d is structurally invalid "+
			"(duplicate/zero domain, ring not ascending or beyond the watermark, unrecordable outcome, zero request_id, "+
			"or more than %d ring entries); reconcile result is unknown", req.GetPlayerId(), ledgerRecentCapacity)
	}

	// 一页一页比对,只留有差异的行:读完这名玩家的全部条目行,读不全就回错误(forEachPlayerItemsPage)。
	// 回包只有一种 FINAL_NOT_IN_LEDGER,是哪一种缺口写进日志(runbook §10.2 按 gap= 处置)。
	var diffs []*inboxpb.PlayerInboxReconcileDiff
	err = s.forEachPlayerItemsPage(ctx, req.GetPlayerId(), domain, playerItemsPageSize, func(refs []FinalizedRef) error {
		for _, ref := range refs {
			if gap := finalizedLedgerGap(ref, findCursor(ledger, uint32(ref.Domain))); gap != gapNone {
				logx.WithContext(ctx).Errorf("[player_inbox] Reconcile mismatch player=%d domain=%d seq=%d request_id=%d msg_type=%d state=%d gap=%s",
					ref.PlayerID, ref.Domain, ref.Seq, ref.RequestID, ref.MsgType, ref.State, gap)
			}
		}
		diffs = appendReconcileDiffs(diffs, ledger, refs)
		return nil
	})
	if err != nil {
		return nil, err
	}

	shard := RowShard(req.GetPlayerId())
	domains := []inboxpb.PlayerInboxDomain{domain}
	if domain == inboxpb.PlayerInboxDomain_PLAYER_INBOX_DOMAIN_UNSPECIFIED {
		domains = s.registry.Domains()
	}
	streams := make(map[inboxpb.PlayerInboxDomain]*inboxpb.PlayerInboxStream, len(domains))
	for _, d := range domains {
		st, err := readStream(ctx, s.db, shard, req.GetPlayerId(), d)
		if err != nil {
			return nil, err
		}
		if st != nil {
			streams[d] = st
		}
	}
	resp.Cursors, resp.Diffs = reconcileCursors(domains, streams, ledger), diffs
	return resp, nil
}
