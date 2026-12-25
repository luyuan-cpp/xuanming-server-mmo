package inbox

// 对账(设计 §9.3)的纯逻辑单测:判定谓词 finalizedLedgerGap(评审 M6)与账本可用性。读库一侧只有 store_integration_test.go 覆盖。
//
// 账本一律按真实形状构造:消费方每次裁决都入环、水位 = 最后一次裁决的 seq(C++ RecordDecision),
// 所以「有水位、空环」「水位越过环尾」这类生产里不可能出现的账本不在这里出现。

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"player_inbox/internal/constants"

	componentpb "proto/common/component"
	inboxpb "proto/player_inbox"
)

const (
	byConsumer = inboxpb.PlayerInboxFinalizer_PLAYER_INBOX_FINALIZER_CONSUMER
	byAdmin    = inboxpb.PlayerInboxFinalizer_PLAYER_INBOX_FINALIZER_ADMIN
)

// rcDecision 是环里的一条结局(类型 GM 封锁,同 rcRef)。
func rcDecision(seq, requestID uint64, outcome inboxpb.PlayerInboxOutcome, reason uint32) *componentpb.PlayerInboxDecision {
	return &componentpb.PlayerInboxDecision{Seq: seq, Outcome: uint32(outcome), Reason: reason, RequestId: requestID, MsgType: uint32(gmBlock)}
}

// rcCursor 是真实形状的游标:水位 = 环尾的 seq(环为空时为 0,即从未裁决过)。
func rcCursor(domain inboxpb.PlayerInboxDomain, recent ...*componentpb.PlayerInboxDecision) *componentpb.PlayerInboxDomainCursor {
	c := &componentpb.PlayerInboxDomainCursor{Domain: uint32(domain), Recent: recent}
	if len(recent) > 0 {
		c.DecidedThroughSeq = recent[len(recent)-1].GetSeq()
	}
	return c
}

func rcLedger(cursors ...*componentpb.PlayerInboxDomainCursor) *componentpb.PlayerInboxLedgerComp {
	return &componentpb.PlayerInboxLedgerComp{Cursors: cursors}
}

// rcRing 是从 first 起按 seq 连续、共 n 条的环(跳过 skip;skip=0 不跳),request_id = seq,结局 APPLIED。
func rcRing(first uint64, n int, skip uint64) *componentpb.PlayerInboxDomainCursor {
	var ds []*componentpb.PlayerInboxDecision
	for seq := first; len(ds) < n; seq++ {
		if seq == skip {
			continue
		}
		ds = append(ds, rcDecision(seq, seq, outApplied, 0))
	}
	return rcCursor(gmDomain, ds...)
}

// rcRef 是一条条目行的对账视图(类型 GM 封锁,原因码 0;state 可以是 PENDING)。
func rcRef(seq, requestID uint64, state inboxpb.PlayerInboxItemState, by inboxpb.PlayerInboxFinalizer) FinalizedRef {
	return FinalizedRef{
		PlayerID: 42, Domain: gmDomain, Seq: seq, State: state, RequestID: requestID, MsgType: gmBlock, FinalizedBy: by,
	}
}

// consumerRulesHeader 是 C++ 消费方规则头文件,相对本包目录(go/player_inbox/internal/inbox,go test 的工作目录)。
var consumerRulesHeader = filepath.Join("..", "..", "..", "..",
	"cpp", "libs", "services", "scene", "player", "system", "player_inbox_rules.h")

// cppRecentCapacityDecl 匹配 player_inbox_rules.h 里环容量的定义(`constexpr int kRecentCapacity = 32;`)。
var cppRecentCapacityDecl = regexp.MustCompile(`constexpr\s+int\s+kRecentCapacity\s*=\s*(\d+)\s*;`)

// TestLedgerRecentCapacityMatchesConsumer 钉住环容量与消费方一致(评审 R4):从 C++ player_inbox_rules.h 里读出
// kRecentCapacity,与 ledgerRecentCapacity 逐值比对(Java 版落码时同值)。只改一边,空洞判定的「环满」边界就与
// 消费方的裁剪对不上,validLedger 还会把消费方合法的满环判成不合法 —— 对账整体失效。
// 头文件读不到、定义改了写法都判红:这条守卫不能静默失效。
func TestLedgerRecentCapacityMatchesConsumer(t *testing.T) {
	src, err := os.ReadFile(consumerRulesHeader)
	if err != nil {
		t.Fatalf("读 C++ 消费方规则头文件 %s 失败(移动了文件就同步改这里): %v", consumerRulesHeader, err)
	}
	decls := cppRecentCapacityDecl.FindAllSubmatch(src, -1)
	if len(decls) != 1 {
		t.Fatalf("%s 里应恰有一处 `constexpr int kRecentCapacity = N;`,找到 %d 处(改了写法就同步改这里的正则)",
			consumerRulesHeader, len(decls))
	}
	cpp, err := strconv.Atoi(string(decls[0][1]))
	if err != nil {
		t.Fatal(err)
	}
	if ledgerRecentCapacity != cpp {
		t.Fatalf("ledgerRecentCapacity = %d, C++ kRecentCapacity = %d:两边必须同值", ledgerRecentCapacity, cpp)
	}
	// 同 C++ 的 static_assert:环至少装得下两批(一批在途确认、一批刚落盘,设计 §4.4)。
	if 2*constants.FetchMaxItems > ledgerRecentCapacity {
		t.Fatalf("环容量 %d 装不下两批 Fetch(每批 %d)", ledgerRecentCapacity, constants.FetchMaxItems)
	}
	if c := rcRing(100, ledgerRecentCapacity, 0); len(c.GetRecent()) != ledgerRecentCapacity ||
		c.GetDecidedThroughSeq() != uint64(100+ledgerRecentCapacity-1) {
		t.Fatalf("rcRing 构造的满环不对: len=%d dt=%d", len(c.GetRecent()), c.GetDecidedThroughSeq())
	}
}

// TestFinalizedLedgerGap 钉住 ReconcilePlayer 的判定谓词(评审 M6)。回归目标:原实现只比水位,
// 「seq=a 已 APPLIED、Redis 丢尾后水位回到 a 之前、之后 b(>a) 一执行水位又越过 a」被完全掩盖。
func TestFinalizedLedgerGap(t *testing.T) {
	short := rcCursor(gmDomain, rcDecision(20, 2, outApplied, 0)) // 环只有 1 条:从没裁剪过
	full := rcRing(100, ledgerRecentCapacity, 120)                // 满环 100..132,中间缺 120
	if len(full.GetRecent()) != ledgerRecentCapacity || full.GetDecidedThroughSeq() != 132 {
		t.Fatalf("满环构造不对: len=%d dt=%d", len(full.GetRecent()), full.GetDecidedThroughSeq())
	}
	rejected := rcCursor(gmDomain, rcDecision(30, 3, outRejected, 7))
	skipped := rcCursor(gmDomain,
		rcDecision(40, 4, outSkipped, uint32(inboxpb.PlayerInboxVoidReason_PLAYER_INBOX_VOID_QUARANTINED)))
	otherType := rcDecision(50, 5, outApplied, 0)
	otherType.MsgType = uint32(gmUnblock)
	typed := rcCursor(gmDomain, otherType)

	rejectedRef := func(reason uint32) FinalizedRef {
		f := rcRef(30, 3, stateRejected, byConsumer)
		f.OutcomeReason = reason
		return f
	}
	cases := []struct {
		name   string
		ref    FinalizedRef
		cursor *componentpb.PlayerInboxDomainCursor
		want   ledgerGap
	}{
		// 回归:原实现(只比水位)对下面这几条一律判「无差异」。
		{"首次处置就丢、被之后的条目掩盖(环不满,早于环头也要在环里)", rcRef(10, 1, stateApplied, byConsumer), short, gapMissingInRing},
		{"满环内的空洞", rcRef(120, 120, stateApplied, byConsumer), full, gapMissingInRing},
		{"同 seq 不同 request_id", rcRef(20, 5, stateApplied, byConsumer), short, gapRingMismatch},
		{"同 seq 同 request_id 但结局不同", rcRef(20, 2, stateRejected, byConsumer), short, gapRingMismatch},
		{"REJECTED 原因码不同", rejectedRef(8), rejected, gapRingMismatch},
		{"同 seq 同 request_id 但类型不同", rcRef(50, 5, stateApplied, byConsumer), typed, gapRingMismatch},

		// 原有口径:水位没到。
		{"水位没到这个 seq", rcRef(21, 3, stateApplied, byConsumer), short, gapBeyondWatermark},
		{"账本没有该域(水位 0)", rcRef(10, 1, stateApplied, byConsumer), nil, gapBeyondWatermark},
		{"SETTLED_UNKNOWN 越过水位照样报", rcRef(25, 9, stateUnknown, byConsumer), short, gapBeyondWatermark},
		{"满环之后的 seq 越过水位", rcRef(133, 133, stateApplied, byConsumer), full, gapBeyondWatermark},

		// 一致或无从核对。
		{"在环里且一致", rcRef(20, 2, stateApplied, byConsumer), short, gapNone},
		{"满环的环头", rcRef(100, 100, stateApplied, byConsumer), full, gapNone},
		{"满环、早于环头:已挤出,无从核对", rcRef(99, 99, stateApplied, byConsumer), full, gapNone},
		{"REJECTED 原因码相同", rejectedRef(7), rejected, gapNone},
		{"VOIDED ↔ SKIPPED(原因码不比)", rcRef(40, 4, stateVoided, byConsumer), skipped, gapNone},
		{"SETTLED_UNKNOWN 水位以内不报(UNKNOWN 不入环)", rcRef(15, 9, stateUnknown, byConsumer), short, gapNone},
		{"管理员终结的行不比对", rcRef(15, 9, stateVoided, byAdmin), short, gapNone},
		{"管理员终结、越过水位也不比对", rcRef(25, 9, stateVoided, byAdmin), short, gapNone},
		{"PENDING 不是终态,不比对", rcRef(15, 9, statePending, 0), short, gapNone},
	}
	for _, tc := range cases {
		if got := finalizedLedgerGap(tc.ref, tc.cursor); got != tc.want {
			t.Errorf("%s: gap = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestValidLedgerRingCapacity:结构不合法或环超过 32 条的账本当不了证据(对账结论 unknown,不是「无差异」;
// 强制作废判 LEDGER_INVALID,见 TestProveNeverExecuted)。环长检查原来只在对账一侧(评审 R2),现在并进 validLedger。
func TestValidLedgerRingCapacity(t *testing.T) {
	cases := []struct {
		name   string
		ledger *componentpb.PlayerInboxLedgerComp
		want   bool
	}{
		{"空账本(从未消费过)", rcLedger(), true},
		{"满环 32 条", rcLedger(rcRing(100, ledgerRecentCapacity, 0)), true},
		{"环 33 条:C++ ValidateLedger 同样拒绝", rcLedger(rcRing(100, ledgerRecentCapacity+1, 0)), false},
		{"同一个域两条游标", rcLedger(rcCursor(gmDomain, rcDecision(10, 1, outApplied, 0)), rcCursor(gmDomain)), false},
		{"环非严格升序", rcLedger(&componentpb.PlayerInboxDomainCursor{Domain: uint32(gmDomain), DecidedThroughSeq: 20,
			Recent: []*componentpb.PlayerInboxDecision{rcDecision(20, 2, outApplied, 0), rcDecision(10, 1, outApplied, 0)}}), false},
	}
	for _, tc := range cases {
		if got := validLedger(tc.ledger); got != tc.want {
			t.Errorf("%s: valid = %v, want %v", tc.name, got, tc.want)
		}
	}
}
