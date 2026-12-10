// Package ownerepoch 是玩家「归属 epoch」与「跨 zone 交接落盘标记」在 Redis 里的
// 键名 / 值格式契约:
//
//   - scene_manager:EnterScene 是唯一的归属变更闸口,负责铸造 epoch(取 max(当前值 + 1, 存档观察值 + 1, 当前毫秒),见 StoreObservedKey)、
//     用 Lua CAS 写 player:{id}:location,并在放行跨节点 / 跨 zone 交接前比对
//     handoff 标记(docs/design/cross-zone-scene-travel.md CZ-4);
//   - go/db 不读这些键:写权判定在提交事务里按 player_store 写权行做
//     (docs/design/player-save-direct-commit.md §4),代次随路由事件和认领请求传过去。
//
// C++ scene 节点是这两个键的另一半参与者(提交落定后写 handoff 标记),它不读本包,
// 只按下面写死的格式镜像一份。**改格式必须两边同改**,而且改错的表现是静默的:
// 标记比对失败时跨节点交接会一直被拒。
//
// 键与值(与 C++ 一字不差):
//
//	player:{player_id}:owner_epoch   纯十进制整数字符串(< 2^53)。只经 scene_manager 前进,
//	                                  只升不降:铸造取 max(当前值 + 1, 存档观察值 + 1, 当前毫秒墙钟)(墙钟地板,
//	                                  zone-redis-regression-guard-20261022.md §4.3.1),不保证
//	                                  恰好 +1;路由失败的回滚用 INCR(再进一格,从不退回旧值,
//	                                  cross-zone-scene-travel.md §12.8);
//	                                  键缺失时的补种只按已记录的值补回(scene_manager 按
//	                                  location 记录值 SETNX、C++ guard 存盘按缓存值)。
//	                                  不存在 / "0" 表示旧版未铸造,校验方一律跳过比对并计数
//	                                  (兼容窗口)。
//	player:{player_id}:handoff       "{epoch}:{saved_at_ms}"。源 scene 在 Redis 落地
//	                                  回调之后写,EX 300 秒。scene_manager 是另一个写入方,
//	                                  只在一处:路由失败回滚凭标记铸造的落点时,**只在原标记
//	                                  原样还在时**把它转写为 "{新 epoch}:{同一 saved_at_ms}"
//	                                  (后缀逐字节不变,同一 Lua 原子步骤,EX 同为 HandoffTTL)。
//	                                  scene_manager 仍然从不删除这个键;放行之后它自然过时,
//	                                  靠 TTL 回收。
//	player:{player_id}:holder_lease  持有进程的实例号,PX 15000。持有进程只在自己的节点身份不确认期间续
//	                                  (每 3 秒一次);scene_manager 只读:判死接管与判死释放之前看它,
//	                                  键还在就不按判死处理。见 HolderLeaseKey。
//	player:{player_id}:owner_epoch_confirmed  已确认落盘的 epoch(十进制),EX 7 天。只有 scene_manager 读写,
//	                                  C++ 不碰。不铸造就下发 epoch 之前必须等于要下发的值,见 ConfirmedKey。
//	player:{player_id}:owner_epoch_store_observed  存档写权行上见过的最大 owner_epoch(规范十进制),EX 7 天。
//	                                  C++ scene 在认领被 go/db 以 STALE_OWNER / NOT_HOLDER 拒绝时按应答里的写权行代次
//	                                  单调写入(只升不降);scene_manager 只读,铸造的新 epoch 必须大于它。见 StoreObservedKey。
//
// 回滚回执(player:{id}:location 里的 PlayerLocation.rollback_receipt,scene_manager 写、C++ 源 scene 读)有两种形态
// (zone-redis-regression-guard-20261022.md §4.3.4 两段回执):
//
//	"{epoch}:{saved_at_ms}"            正式回执 = 被回滚那次铸造所凭的标记原文。只在回滚后的 epoch 已确认落盘时出现,
//	                                    C++ 源端凭它采纳回滚后的 epoch(判定表 B5)。
//	"pending:{epoch}:{saved_at_ms}"    待确认回执(PendingRollbackReceiptPrefix + 标记原文)。回滚已写进 Redis 内存、
//	                                    落盘还没确认:C++ 源端不得采纳(判定表 B5′,按"标记已发出"收口);scene_manager
//	                                    在把这条 location 记的 epoch 交给任何节点之前,先确认落盘并把它改成正式回执。
//
// 本包刻意只依赖标准库与同模块的 redisslot:db 与 scene_manager 用的 Redis 客户端不同(go-redis vs
// go-zero),键名与解析放在这里,读写各自用自己的客户端。
package ownerepoch

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"shared/redisslot"
)

// HandoffTTL 是 handoff 标记的存活时间。写标记的主要是 C++ 源 scene(EX 300,与这里
// 一致);scene_manager 只在路由失败回滚时转写标记(原标记原样还在才写),EX 取的就是它。
// 两边改值必须同拍。
const HandoffTTL = 300 * time.Second

// OwnerEpochKey 返回 player:{<id>}:owner_epoch:玩家 id 以 hash tag 包住,与该玩家的其他玩家域键同槽
// (docs/design/redis-player-store-cluster.md §5.2)。C++ player_ownership::OwnerEpochRedisKey 与存盘严格 Lua
// 按同一形状逐字核对。
func OwnerEpochKey(playerID uint64) string {
	return "player:" + redisslot.PlayerTag(playerID) + ":owner_epoch"
}

// HandoffKey 返回 player:{<id>}:handoff。别和交接资格 hash player:{<id>}:handoff_fence(shared/handofffence)弄混,
// 两个键只差后缀。C++ player_ownership::HandoffRedisKey 与它逐字一致。
func HandoffKey(playerID uint64) string {
	return "player:" + redisslot.PlayerTag(playerID) + ":handoff"
}

// HolderLeaseTTL 是持有者存活租约的存活时间。写的一方是 C++ 持有进程(PX,player_ownership::kHolderLeaseTtlMs),
// 每 3 秒续一次;两边改值必须同拍。它要比 scene_manager 的再入屏障(缺省 20 秒)短:进程真死了,租约先于屏障过期,
// 不给死节点的接管加延迟。
const HolderLeaseTTL = 15 * time.Second

// HolderLeaseKey 返回 player:{<id>}:holder_lease:持有者存活租约,字符串,值是持有进程的实例号(NodeInfo.node_uuid)。
//
// 持有进程只在自己的节点身份不确认期间(etcd keepalive 迟到、重注册中、紧急疏散中)给内存里的每名玩家续这个键;
// scene_manager 在「持有节点已从 etcd 消失」这类判死接管与判死释放之前读它,键还在就说明持有进程活着、实体还在它内存里,
// 不按判死处理(scene_manager internal/logic/holder_lease.go)。身份确认时不写:那时节点在 etcd 在册,判死的前提不成立。
// 它只是协调用途,存档的围栏仍是 TiDB 的写权行。C++ player_ownership::HolderLeaseRedisKey 与它逐字一致。
func HolderLeaseKey(playerID uint64) string {
	return "player:" + redisslot.PlayerTag(playerID) + ":holder_lease"
}

// ConfirmedTTL 是已确认位点的存活时间。位点过期只会让下一次不铸造的下发多确认一次(缺失 = 没确认),不影响正确性;
// 给它 TTL 是为了不给每名玩家永久多留一把键。只有 scene_manager 用。
const ConfirmedTTL = 7 * 24 * time.Hour

// ConfirmedKey 返回 player:{<id>}:owner_epoch_confirmed:已确认落盘的归属 epoch(规范十进制串)。
//
// owner_epoch 是写进 Redis 内存的值,这把键是其中已经确认落盘的那个值(zone-redis-regression-guard-20261022.md §4.3.5)。
// scene_manager 拿到 WAITAOF 的确认之后把那个值写进来(铸造之后,或回滚之后的落盘确认之后);不铸造就要把观察到的 epoch
// 交给节点之前(同落点重连、同物理节点换图、dev 旁路),这把键必须恰好等于要下发的值,否则先确认落盘再下发。
//
// 缺失、过期、值对不上都按「没确认」处理:它丢了只会多确认一次,不会放过没确认的值。所以写它不等落盘,也不做 CAS。
// 只有 scene_manager 读写;C++ 不读不写,持有节点手里的 epoch 只来自路由事件。
func ConfirmedKey(playerID uint64) string {
	return "player:" + redisslot.PlayerTag(playerID) + ":owner_epoch_confirmed"
}

// StoreObservedKey 返回 player:{<id>}:owner_epoch_store_observed:存档写权行(TiDB player_store)上见过的最大归属 epoch。
//
// owner_epoch 键是代次计数,写权行是它的持久结果:每个持有者都按路由给的代次去 go/db 认领,写权行只升不降。zone Redis
// 回退时计数可能退到写权行后面;墙钟地板(G3a)在 scene_manager 时钟正常时让下一次铸造越过回退前的一切铸造,时钟落后时
// 铸出的值仍在写权行之下,新持有者的认领被拒(STALE_OWNER,同代次时 NOT_HOLDER)。被拒的 scene 把应答里写权行的代次
// 单调写进这把键(C++ player_ownership::kRecordStoreObservedOwnerEpochLua),scene_manager 下一次铸造取
// max(观察值 + 1, 本键 + 1, 当前毫秒),越过写权行(docs/design/player-save-direct-commit.md §9 第 8 条第三款)。
// 这是 Lamport / HLC 的接收规则:代次仍然只由 scene_manager 推进,scene 只报告它见到的值。
//
// 它只是活性提示,不参与任何围栏判定:丢了、过期了、被 Redis 回退吞掉,下一次认领被拒时会再报一次。C++ 写、scene_manager
// 只读;键形与 C++ player_ownership::OwnerEpochStoreObservedRedisKey 逐字一致,金样见 cpp/tests/currency_test 的
// PlayerDomainRedisKeysMatchGoContract。
func StoreObservedKey(playerID uint64) string {
	return "player:" + redisslot.PlayerTag(playerID) + ":owner_epoch_store_observed"
}

// ErrMalformedHandoff 表示 handoff 标记的值不是 "{epoch}:{saved_at_ms}"。
// 调用方应把它当作「没有可信标记」(fail-closed),而不是故障。
var ErrMalformedHandoff = errors.New("ownerepoch: malformed handoff marker")

// ParseEpoch 把 owner_epoch 键的原始值解析成整数。空串(键不存在,go-zero 的 Get
// 把 redis.Nil 吞成 "")按 0 返回,表示「未铸造」;非十进制整数才是错误。
func ParseEpoch(raw string) (uint64, error) {
	if raw == "" {
		return 0, nil
	}
	epoch, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("ownerepoch: invalid owner_epoch %q: %w", raw, err)
	}
	return epoch, nil
}

// Handoff 是一条已解析的交接落盘标记。
type Handoff struct {
	// Epoch 是源 scene 存盘时持有的归属 epoch。它等于当前 owner_epoch 才能证明
	// 「持有者本人已把最终态落地」;小于当前值说明标记来自更早的一次归属。
	Epoch uint64
	// SavedAtMs 是源 scene 观察到 Redis 落地回调的墙钟毫秒。只用于日志与排障,
	// 放行判定不看它(归属只认 epoch,不认时间)。
	SavedAtMs int64
}

// String 按契约格式 "{epoch}:{saved_at_ms}" 输出,与 C++ 写入的字节完全一致。
func (h Handoff) String() string {
	return strconv.FormatUint(h.Epoch, 10) + ":" + strconv.FormatInt(h.SavedAtMs, 10)
}

// ParseHandoff 解析 "{epoch}:{saved_at_ms}"。空串表示键不存在,返回 ErrMalformedHandoff
// 之外的、可用 errors.Is(err, ErrNoHandoff) 识别的哨兵,让调用方区分「没写」与「写坏」。
func ParseHandoff(raw string) (Handoff, error) {
	if raw == "" {
		return Handoff{}, ErrNoHandoff
	}
	epochText, savedText, ok := strings.Cut(raw, ":")
	if !ok {
		return Handoff{}, fmt.Errorf("%w: %q", ErrMalformedHandoff, raw)
	}
	epoch, err := strconv.ParseUint(epochText, 10, 64)
	if err != nil {
		return Handoff{}, fmt.Errorf("%w: %q: %v", ErrMalformedHandoff, raw, err)
	}
	savedAt, err := strconv.ParseInt(savedText, 10, 64)
	if err != nil {
		return Handoff{}, fmt.Errorf("%w: %q: %v", ErrMalformedHandoff, raw, err)
	}
	return Handoff{Epoch: epoch, SavedAtMs: savedAt}, nil
}

// ErrNoHandoff 表示 handoff 键不存在(源 scene 还没落盘,或标记已过 TTL)。
var ErrNoHandoff = errors.New("ownerepoch: no handoff marker")

// PendingRollbackReceiptPrefix 是待确认回执的前缀(见包注释)。C++ player_ownership::kPendingRollbackReceiptPrefix
// 与它逐字一致(scene_manager owner_epoch_crosslang_test.go 核对)。标记原文只由数字与一个冒号组成,带这个前缀的串
// 不可能等于任何标记原文,所以 C++ 按原文逐字节比对的 B5 天然认不出它。
const PendingRollbackReceiptPrefix = "pending:"

// PendingRollbackReceipt 返回标记原文 marker 的待确认回执。
func PendingRollbackReceipt(marker string) string {
	return PendingRollbackReceiptPrefix + marker
}

// IsPendingRollbackReceipt 报告 receipt 是不是待确认回执。
func IsPendingRollbackReceipt(receipt string) bool {
	return strings.HasPrefix(receipt, PendingRollbackReceiptPrefix)
}

// FinalRollbackReceipt 把待确认回执还原成正式回执(所凭标记原文);ok 为 false 表示 receipt 不是待确认回执。
func FinalRollbackReceipt(receipt string) (final string, ok bool) {
	return strings.CutPrefix(receipt, PendingRollbackReceiptPrefix)
}
