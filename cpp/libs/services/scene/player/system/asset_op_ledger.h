#pragma once

// 通用资产通道账本纯函数(零 ECS / 零表 / 零全局状态 / 零时间依赖,可单测),设计文档
// docs/design/guild-phase2/04-asset-channel.md §4.4(窗口算法)、§4.29(流纪元与跳号上限)。
//
// 这里只回答四个问题,不碰实体、不改资产、不触发存盘:
//   1) 某 (玩家, 流) 上的某个 seq 在这本账本里是什么状态(没见过 / 已扣 / 已拒 /
//      滑出窗口 / 纪元不对 / 跳号过远);
//   2) 一次结局怎么写进账本(含窗口滑动、拒绝原因环、部分发放名单);
//   3) 换了流纪元怎么把整条流重置;
//   4) 从存档读出来的账本是否自洽(损坏就 fail-closed,由调用方挂标签关闭该玩家的资产通道)。
//
// 窗口:每条流一个 W = kAssetOpWindowBits 位窗口,覆盖 (watermark, watermark + W]。
// 位 i(i ∈ [0, W))对应 seq = watermark + 1 + i,存在第 i/64 个 fixed64 的第 i%64 位。
// 窗口只跟着"本纪元见过的最大 seq"上滑,不做"连续已见前缀压缩":压缩会把 Go 仍未决、
// scene 已记账的 seq 挤出窗口,Go 重查时就分不清当初是 APPLIED 还是 REJECTED。
//
// 线程模型:纯函数,状态全在入参里,由调用方(scene loop 线程)保证独占访问。
// 单测:cpp/tests/currency_test/asset_op_ledger_test.cpp。

#include <string>

#include "proto/common/component/asset_op_ledger_comp.pb.h"

// 窗口宽度 W = 256 位 = 4 个 fixed64。窗口内每个已记账 seq 留一条回执(32 字节请求摘要 + 关联号),
// 所以 W 直接决定账本在玩家存档里的体积上限;从 1024 缩到 256 的取舍与容量换算见
// docs/design/player-data-capacity-and-slimming-audit.md「资产账本窗口」。
// W 与 Go 侧 go/shared/assetop/classify.go 的 WindowBits 必须相等;Go 的 MaxSpan 上限按 W/2 卡死
// (types.go Limits.validate)。改 W 之前先改 04-asset-channel.md §4.4 / §4.29 的证明。
constexpr uint32_t kAssetOpWindowBits = 256;
constexpr int kAssetOpWindowWords = static_cast<int>(kAssetOpWindowBits / 64);
static_assert(kAssetOpWindowBits % 64 == 0, "窗口位数必须正好由整数个 fixed64 覆盖");

// 拒绝原因环的条数上限。它只用于展示:被挤掉的条目让原因退化成 0,不影响"某 seq 是
// APPLIED 还是 REJECTED"这个正确性判定(那只看位图)。
// 退化的**展示**后果不是零:reason 0 与中止占位不可区分,Go 的 FinalStatus 会把这条
// 业务拒绝判成 StatusAborted。账务两者相同,损失只有订单文案 —— 完整契约与代价换算写在
// asset_op_ledger.cpp 的 InsertRejection 上,改动前先读那段。
// 环只收非 0 原因:中止占位不占名额,所以真实业务里挤满 64 格比看上去更难。
constexpr int kAssetOpMaxRejections = 64;

// 部分发放名单的条数上限(§4.33)。它**不是**纯展示:被挤掉之后,对同一 seq 的重查会答
// APPLIED 且 partial = false,只看这一次答复的话,Go 会把它当成干净成功去做对侧入账。
// 之所以仍可接受(§4.33 明说"即使 64 条环被挤掉"):
//   1) 人工补偿的依据是记账当时那条 ERROR 日志([AssetOp] partial …),不依赖本名单;
//   2) 首次答复一定带 partial = true,Go 把它粘在行上的 last_reason 里,
//      `go/shared/assetop/decide.go:92` 判 `res.Partial || op.LastReason == ReasonPartialApplied`,
//      所以"曾见 partial"不会因为这里被挤掉而丢失。
// 真正要丢,得是"首次答复没送到 Go" 且 "同纪元同窗口内又攒了 64 条以上部分发放"同时成立。
// 全局到账不能依赖首次回包必达：整个窗口保留 partial，未决操作由 MaxSpan<=W/2 保护。
constexpr int kAssetOpMaxPartialSeqs = static_cast<int>(kAssetOpWindowBits);
constexpr size_t kAssetOpMaxInstanceBytes = 16 * 1024;
constexpr size_t kAssetOpMaxSnapshotBytes = 64 * 1024;
// 只计托管 snapshot，总摘要另由每流 W 位窗口与固定 SHA-256 长度限界。
constexpr size_t kAssetOpMaxPlayerReceiptBytes = 256 * 1024;

// 同纪元内允许的跳号上限:seq <= max_seq + W。超过一律 fail-closed(调用方回 UNKNOWN、
// 不记账、打 ERROR),证明见 §4.29。它同时兜住"Redis 回退到旧 blob 让 max_seq 变小"的情况。
// 与窗口同宽是证明取的值(Go 侧 MaxSeqJump = WindowBits),不单独调。
constexpr uint64_t kAssetOpMaxSeqJump = kAssetOpWindowBits;

// 某个 (纪元, seq) 落在账本里的状态。最后一项固定为 kCount,同时用作名字表长度(AGENTS §11.2)。
enum class AssetOpSeqState : uint8_t {
    kInvalid,        // seq == 0、epoch == 0,或 watermark 已接近溢出
    kStaleEpoch,     // 请求纪元 < 账本纪元:旧流水簿上的号,结局不可采信
    kBehindWindow,   // seq <= watermark:已滑出窗口,结局不可知
    kUnseen,         // 窗口内未见(含"请求纪元更大、按空账本看"的情况)
    kAheadOfWindow,  // seq > watermark + W 但未超跳号上限:必为未见,记账时窗口会上滑
    kJumpTooFar,     // seq > max_seq + W(纪元更大时为 seq > W)
    kApplied,
    kRejected,
    kCount
};

// 一次结局要往账本里写什么。kAppliedPartial 在位图上与 kApplied 等价(都算"已应用、已终结"),
// 另外把 seq 记进 partial_seqs,供 Go 转人工补偿(§4.33)。
enum class AssetOpRecordKind : uint8_t { kApplied, kAppliedPartial, kRejected, kCount };

// 日志与测试失败信息用;未知值回 "?"。返回 const char*(不是 string_view):muduo 的
// LogStream 只认 const char* / std::string / StringPiece,string_view 进 LOG_ERROR 编不过。
const char* AssetOpSeqStateName(AssetOpSeqState state);

// 流不存在时返回 nullptr。nullptr 在 ClassifyAssetOpSeq 里等价于"纪元 0、watermark 0 的空账本"。
const AssetOpStreamLedger* FindAssetOpStream(const PlayerAssetOpLedgerComp& comp, AssetOpStream stream);

// 缺则按 stream 升序插入一条空账本(watermark 0、max_seq 0、两组位各 W/64 个 0、stream_epoch 0)。
// **调用约定**:只在确定接下来要 RecordAssetOpOutcome 时调用。新建出来的流 stream_epoch = 0,
// 要靠 Record 内部的纪元重置写上真实纪元;若建了流却没记账就存盘,下次加载时
// ValidateAssetOpLedger 会因 "stream_epoch = 0" 判损坏并对该玩家 fail-closed。
AssetOpStreamLedger& MutableAssetOpStream(PlayerAssetOpLedgerComp& comp, AssetOpStream stream);

// 分类顺序固定(§4.29 表格):
//   1) seq == 0 或 epoch == 0                     → kInvalid
//   2) epoch < 账本纪元                            → kStaleEpoch
//      epoch > 账本纪元                            → 按空账本看:seq <= W ? kUnseen : kJumpTooFar
//   3) watermark > UINT64_MAX - W                 → kInvalid(防溢出)
//   4) seq <= watermark                           → kBehindWindow
//      seq > max_seq + W                          → kJumpTooFar
//      seq > watermark + W                        → kAheadOfWindow
//   5) 看位:未置位 → kUnseen;applied 位 1 → kApplied;否则 kRejected
AssetOpSeqState ClassifyAssetOpSeq(const AssetOpStreamLedger* ledger, uint64_t epoch, uint64_t seq);

// 查窗口内某个被拒 seq 的原因 tip id;查不到(不在环里 / 被挤掉 / 不是拒绝)回 0。
uint32_t AssetOpRejectionReason(const AssetOpStreamLedger& ledger, uint64_t seq);

// seq 是否在"部分发放"名单里。前提是该 seq 已判为 kApplied,否则无意义。
bool IsAssetOpPartial(const AssetOpStreamLedger& ledger, uint64_t seq);

// 整条流重置到新纪元:watermark 0、两组位各 W/64 个 0、rejections 与 partial_seqs 清空、
// max_seq 0、stream_epoch = epoch。**只应由 RecordAssetOpOutcome 在确定要记账时调用**;
// 闸门回 RETRY 时不得重置,否则已见结局会凭空消失(违反 I2 结局固定)。
void ResetAssetOpStreamForEpoch(AssetOpStreamLedger& ledger, uint64_t epoch);

// 记一次结局。前置:ClassifyAssetOpSeq(&ledger, epoch, seq) ∈ {kUnseen, kAheadOfWindow},
// 且 kind != kCount。前置不满足时返回 false 且**不改动任何状态**(调用方 LOG_ERROR)。
// 通过前置后:epoch 更大则先整条流重置;必要时窗口上滑并清掉滑出窗口的原因/部分发放条目;
// 再置位、写名单、抬 max_seq。reasonTipId 只对 kRejected 有意义(0 = 中止占位):
// 0 不进拒绝原因环(占位没有原因可展示,查它照样回 0),非 0 才占环里的一格。
bool RecordAssetOpOutcome(AssetOpStreamLedger& ledger, uint64_t epoch, uint64_t seq,
                          AssetOpRecordKind kind, uint32_t reasonTipId);

// 加载校验。返回空串 = 通过;非空串是可直接进日志的损坏原因。
// 未上线无存量数据,损坏只可能来自 bug,处理是 fail-closed:调用方挂
// PlayerAssetOpLedgerInvalidComp,该玩家所有资产 RPC 回 RETRY + kAssetBlocked,**不改写**原数据。
std::string ValidateAssetOpLedger(const PlayerAssetOpLedgerComp& comp);
