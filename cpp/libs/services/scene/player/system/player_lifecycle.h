#pragma once
#include <array>
#include <atomic>
#include <chrono>
#include <cstdint>
#include <functional>
#include <iterator>
#include <memory>
#include <optional>
#include <string>
#include <string_view>
#include <unordered_map>
#include "engine/core/type_define/type_define.h"
#include "engine/core/utils/registry/scene_entity.h"
#include "engine/infra/storage/redis_cluster/redis_slot.h"
#include "deps/hiredis/hiredis.h"
#include "muduo/base/Logging.h"
#include "muduo/contrib/hiredis/Hiredis.h"
#include "proto/common/database/player_cache.pb.h"
#include "proto/common/component/player_async_comp.pb.h"
// ExitCause:HandleExitGameNode 的参数。写全路径:本头也被 modules 库(bag_service / currency_system)包含,
// 那个工程的包含目录里只有 cpp/libs,没有 cpp/libs/services/scene。
#include "services/scene/player/system/player_exit_intent.h"
#include "services/scene/player/system/exit_release_mark.h"
// 冻结硬上限 / 晚发闸的常量与纯判定(EnforceTravelFreezeCaps 等的参数类型)。写全路径,理由同上。
#include "services/scene/player/system/travel_freeze_cap.h"
// 疏散 / 排空改派的待确认表(SweepRelocateConfirms / PeekRelocateConfirm 的参数与返回类型、relocate_confirm_stats
// 的数组长度)。写全路径,理由同上。
#include "services/scene/player/system/relocate_confirm.h"
// 入场会话栅栏(JudgeEnter 的返回类型、PlayerLoginIdentityComp、enter_fence_stats)。写全路径,理由同上。
#include "services/scene/player/system/enter_fence.h"
// 断线保留(ExpireConnectionLostHolds 的参数类型、PlayerConnectionLostComp)。写全路径,理由同上。
#include "services/scene/player/system/connection_lost_hold.h"
// 托管落点提交之后的有界补救(SweepHostedPlacementRetries 的参数类型、PeekHostedPlacementRetry 的返回类型)。写全路径,理由同上。
#include "services/scene/player/system/hosted_placement_retry.h"

namespace scene_manager { class EnterSceneRequest; class EnterSceneResponse; }
namespace boost::cobalt { template<class T> struct task; }
namespace storage { class PlayerLocation; }
namespace prometheus_text { class Writer; }
// 按值传给 PlayerLifecycleSystem::HandleSceneChangeEnterSceneReply;定义在 player/comp/player_ownership_comp.h。
// 只前置声明:函数声明里的按值参数不要求完整类型,定义与调用都在 player_lifecycle.cpp(那里包含了组件头)。
struct PlayerSceneChangeInFlightComp;
class PlayerStoreClient;
struct PlayerStoreSaveResult;
struct PlayerStoreTransport;
struct GrpcCallOutcome;
namespace playerstore
{
class LoadAndClaimResponse;
}

// player:{id}:location 的解析(键名见 player_ownership_comp.h 的 LocationRedisKey)。全 C++ 只此一份,
// 读 location 的地方(ResolveTravelOutcome、队伍跟随、改派确认的只读核实)一律调它,不许再各抄一份。
// 放在这里而不是 player_ownership_comp.h:那个头被 player_frozen_comp.h 带进二十来个业务系统,
// 不该让它们都去包含 hiredis 与 storage.pb.h;本头本来就包含 hiredis(redisReply 已完整)。
namespace player_ownership
{
	// 解析一条 Redis 应答元素(GET 的应答,或 MGET 数组里的一项)里的 PlayerLocation 二进制。
	// NIL(键不存在)/ 非字符串 / 超长 / 解析失败都返回 false;返回 false 时 out 的内容不可用。
	bool ParsePlayerLocationElement(const redisReply *element, storage::PlayerLocation &out);
	bool ParsePlayerLocationBytes(std::string_view bytes, storage::PlayerLocation &out);
} // namespace player_ownership

// 一次 EnterScene 路由决策带给本节点的完整上下文:proto 入场信息 + 归属字段。
//
// homeZoneId / ownerEpoch 来自 PlayerEnterGameNodeRequest(gate 从 RoutePlayerEvent 透传),
// 是"这次路由决策"的值,不是持久化组件,所以不进 PlayerGameNodeEntryInfoComp 这个 proto comp;
// 只在建实体 / 重连时消费一次。0 的含义见 player/comp/player_ownership_comp.h。
// 一次载入生命周期里 A2′(建实体之前只读核对本轮登记的交接资格仍是现任;继承来的 handoff 标记由入场登记删除,
// cross-zone-scene-travel.md §12.6.3 第三步)的状态。挂在待入场上下文上:同一次载入期间的重连覆盖上下文时必须原样拷过去
// (PlayerLifecycleSystem::HandleEnterGameNode 的新载入分支),载入完成 / 放弃时随上下文一起消失。
// 只在 scene 逻辑线程上读写(PlayerEnterGameNode、Redis 回调、RedisSystem 定时器同一个 EventLoop)。
struct FenceConfirmState
{
	// 本次载入生命周期号(节点内单调,0 = 还没分配)。A2′ 的应答只按值捕获它,晚到时据此认出
	// "这次载入已经放弃 / 已经建了实体"。
	uint64_t lifecycle{0};
	// A2′ 当前针对的 epoch 与进度(只描述"针对 targetEpoch 的那一次",见 exit_release_mark::DecideFenceConfirmGate)。
	uint64_t targetEpoch{0};
	exit_release_mark::FenceConfirmPhase phase{exit_release_mark::FenceConfirmPhase::kNone};
	// 每发一次 EVAL 加一;应答只按值捕获发送时的值,不等于当前值的应答只记账、不参与闸门判定。
	uint32_t attemptSeq{0};
	// 针对 targetEpoch 已发出的次数与首发时刻(单调时钟),重发上限见 exit_release_mark::IsFenceConfirmExhausted。
	uint32_t attemptsSent{0};
	exit_release_mark::Clock::time_point firstSentAt{};
	exit_release_mark::Clock::time_point nextRetryAt{};
	// 本生命周期已发出、应答未到的 EVAL 数(可能跨 epoch 不止一个)。
	uint32_t outstandingReplies{0};
	// 载入已经完成、在等 A2′ 应答 / 重发时暂存的载入结果(M10:等待期间保留,不重新 GET)。
	std::shared_ptr<const PlayerAllData> stashedLoad;
};

struct PlayerEnterContext
{
	PlayerGameNodeEntryInfoComp enterInfo;
	uint32_t homeZoneId{0};
	uint64_t ownerEpoch{0};
	// 本次入场的登录代次(PlayerEnterGameNodeRequest.login_generation,gate 用本会话见过的最高代次盖章);0 = 上游未带。
	// 入场会话栅栏的输入,也是待入场上下文这一处"当前身份"的代次(scene-enter-session-fence.md §5.1 / §5.5)。
	// 不进存盘(G5)。
	uint64_t loginGeneration{0};
	// 本次入场出自哪个 gate 进程:SceneHandler::PlayerEnterGameNode 取请求所走入站连接的握手身份(gate 的 node_uuid),
	// 不取消息体自报的值。与 enterInfo.session_id 一起构成"哪一条会话"(enter_fence.h 的 SameGateInstance;
	// scene-enter-chain-residuals.md §14)。托管落点不经 gate 连接,取 scene_manager 在 location 里为断开的那次登录记下的
	// 实例(PlayerHostedPlacementEvent.gate_instance_id,§14.8)。空 = 未知,按会话号认。
	std::string gateInstanceId;
	uint64_t ownerRevision{0};
	uint64_t roleAdmissionGeneration{0};
	std::string handoffFence; // 原 SQL 确认后登记的 H，入场全过程按值保留
	FenceConfirmState fenceConfirm;
	// 托管落点(docs/design/player-connection-lost-hold.md §4.2):没有客户端在场的入场,由 scene_manager 的
	// PlayerHostedPlacementEvent 带来(gate 路由在"没有 gate 会话"时的等价物,PlayerLifecycleSystem::HandleHostedPlacement)。
	// enterInfo.session_id 与 loginGeneration 是断开的那次登录:照常当登录身份用(角色登记、入场栅栏、断线保留与接回判据),
	// 但不绑定 SessionMap、不推送任何消息;入场完成后按断线托管重建保留状态(EnterScene 末尾)。只在本节点内存里。
	bool hostedPlacement{false};

	// 入场失败时可以推提示的会话:托管落点没有在场的客户端,返回 0(SendTipToPendingSession 对 0 什么都不发)。
	SessionId NotifiableSessionId() const { return hostedPlacement ? 0 : enterInfo.session_id(); }
};

// 载入失败的原因。kDataNotFound:没有写权行(不是新号,新号的初始行由建角事务写好);kStoreError:连接、解析或回包故障。
// 两种都 fail-closed,不构造空存档。
enum class PlayerLoadFailureReason : uint8_t
{
	kDataNotFound,
	kStoreError,
};

// Map of player_id → enter-context for players whose load is in flight.
using PendingEnterMap = std::unordered_map<Guid, PlayerEnterContext>;

// 疏散 / 排空的改派票据,定义在 player_lifecycle.cpp(只有那里需要它的字段)。
struct EmergencyRelocateTicket;

// 归属 / epoch 健康计数。与 dirty_save_stats 同一套写法(relaxed atomic,
// 由 RedisSystem 的 30s 快照定时器打成一行 [OwnerEpoch] 日志,任一非 0 才打、级别 WARN);
// 另由 player_ownership_metrics.cpp 导出为 scene_owner_epoch_events_total{event},两处共用下面的 kFields。
//
//   stale_owner_write_rejected  存盘被 TiDB 写权行拒绝(go/db 回 STALE_OWNER / NOT_HOLDER / UNCLAIMED,
//                               HandlePlayerSaveRejected 判定本节点已被废黜)的次数。压测期应恒 0
//                               (cross-zone-scene-travel.md §6.3);非 0 = 曾出现双主,本节点那份内存态作废。
//                               玩家数据只存 TiDB 之前这里数的是 Redis epoch CAS 拒绝,含义相同。
//   stale_owner_rejected_exiting stale_owner_write_rejected 中实体正在退出的那一部分:退出存盘从未落地就被拒、差额
//                               随实体丢弃 = 回档的直接证据(docs/design/location-release-binding.md §3.7)。应恒 0。
namespace owner_epoch_stats
{
	inline std::atomic<uint64_t>& StaleOwnerWriteRejected()
	{
		static std::atomic<uint64_t> g_counter{0};
		return g_counter;
	}

	// stale_owner_write_rejected 里实体正带着 UnregisterPlayer 的那一部分:退出中的实体存盘被 owner CAS 拒绝,说明这次退出的
	// 存盘从未落地、内存差额随实体一起被丢弃 —— 回档的直接证据(docs/design/location-release-binding.md §3.7,审计 §2.1)。
	inline std::atomic<uint64_t>& StaleOwnerRejectedExiting()
	{
		static std::atomic<uint64_t> g_counter{0};
		return g_counter;
	}

	inline void IncStaleOwnerWriteRejected() { StaleOwnerWriteRejected().fetch_add(1, std::memory_order_relaxed); }
	inline void IncStaleOwnerRejectedExiting() { StaleOwnerRejectedExiting().fetch_add(1, std::memory_order_relaxed); }

	struct Snapshot
	{
		uint64_t staleOwnerWriteRejected;
		uint64_t staleOwnerRejectedExiting;

		bool Any() const
		{
			return staleOwnerWriteRejected + staleOwnerRejectedExiting > 0;
		}
	};

	inline Snapshot Read()
	{
		return Snapshot{
			StaleOwnerWriteRejected().load(std::memory_order_relaxed),
			StaleOwnerRejectedExiting().load(std::memory_order_relaxed)};
	}

	// [OwnerEpoch] 汇总行与 Prometheus 导出(scene_owner_epoch_events_total{event=key})共用的字段表,顺序即汇总行的顺序。
	struct Field
	{
		std::string_view key;
		uint64_t Snapshot::* value;
	};

	inline constexpr Field kFields[] = {
		{"stale_owner_write_rejected", &Snapshot::staleOwnerWriteRejected},
		{"stale_owner_rejected_exiting", &Snapshot::staleOwnerRejectedExiting},
	};
	static_assert(sizeof(Snapshot) == std::size(kFields) * sizeof(uint64_t),
				  "owner_epoch_stats::kFields must list every Snapshot counter");
} // namespace owner_epoch_stats

// 混版本持久字段保护:go/db 覆盖世代校验的拒写计数(docs/design/mixed-version-persist-field-protection.md §5.2)。
// 与 owner_epoch_stats 同一套写法(relaxed atomic),由 core/system/redis.cpp 每 30s 打成一行 [PersistSchema] 日志
// (有计数才打,级别 WARN),player_ownership_metrics.cpp 导出 scene_persist_schema_regression_rejected_total(2026-11-27 起)。
// 逐次另有一条带 metric=persist_schema_regression 的日志,玩家号只在那一行(deploy/k8s/README.md「玩家持久 schema 世代」小节)。正常应恒 0:
//   regression_rejected  判定倒退、拒写的次数。该玩家本次在线进度不落盘。
namespace persist_schema_stats
{
	inline std::atomic<uint64_t>& RegressionRejected()
	{
		static std::atomic<uint64_t> g_counter{0};
		return g_counter;
	}

	inline void IncRegressionRejected() { RegressionRejected().fetch_add(1, std::memory_order_relaxed); }

	struct Snapshot
	{
		uint64_t regressionRejected;

		bool Any() const { return regressionRejected > 0; }
	};

	inline Snapshot Read()
	{
		return Snapshot{RegressionRejected().load(std::memory_order_relaxed)};
	}
} // namespace persist_schema_stats

// 玩家存盘最终被确定性拒绝的计数(docs/design/player-save-direct-commit.md §4;第一轮数据审计 §4 第 2 条)。
// 与 save_seq_stats 同一套写法(relaxed atomic):core/system/redis.cpp 每 30s 打成一行 [PlayerStoreRefused] 日志
// (有计数才打,级别 WARN),player_ownership_metrics.cpp 导出 scene_player_store_save_refused_total{result};
// 两处共用 kCounterNames。逐次另有一条带 metric=player_store_save_refused 的 ERROR 日志,玩家号只在那一行。
//
// 只数 HandlePlayerSaveRefused 收到的结局,也就是**最终**的拒绝:排队里还有更新的快照时,这一笔不是结论(OnPlayerStoreSaveDone
// 的 lastSaveDecides),不计。写权拒绝(STALE_OWNER / NOT_HOLDER / UNCLAIMED)、OLDER_SEQ、SCHEMA_REGRESSED 各有自己的计数
// (owner_epoch_stats、save_seq_stats、persist_schema_stats),不在这里。
//
// 为什么 go/db 的 db_player_store_requests_total 不够:超过传输上限的那一笔由 scene 在发送前拒掉
// (player_store_client.cpp 按序列化大小预检,go/db 根本收不到)。被拒之后这名玩家每次存盘都会再被拒,退出时回到上一次提交,
// 本次在线的进度全部丢失。NO_OWNER、SCHEMA_TOO_NEW 不会走到这里(PlayerStoreClient 按「没有提交、等它好了再试」重试,
// go/db 的告警覆盖它们)。正常应恒 0,任一非 0 都要查:
//   too_large  payload 超预算(scene 发送前预检与 go/db 判定合计)
//   invalid    请求不合法(E、q、实例为空,kind 非法或重复),是 scene 侧的缺陷
//   other      以上之外的结局:序号饱和(result 为 UNSPECIFIED,save_seq_stats 的 exhausted 同时计一次)、本版本不认识的枚举值
namespace player_store_refused_stats
{
	enum class Counter : uint8_t
	{
		kTooLarge,
		kInvalid,
		kOther,

		kCount
	};

	inline constexpr std::size_t kCounterCount = static_cast<std::size_t>(Counter::kCount);

	inline constexpr const char *kCounterNames[] = {
		"too_large",
		"invalid",
		"other",
	};
	static_assert(std::size(kCounterNames) == kCounterCount, "kCounterNames 必须与 Counter 一一对应");

	inline std::atomic<uint64_t> &Slot(Counter counter)
	{
		static std::atomic<uint64_t> g_counters[kCounterCount]{};
		return g_counters[static_cast<std::size_t>(counter)];
	}

	inline void Inc(Counter counter) { Slot(counter).fetch_add(1, std::memory_order_relaxed); }

	struct Snapshot
	{
		std::array<uint64_t, kCounterCount> values{};

		bool Any() const
		{
			for (const uint64_t value : values)
			{
				if (value != 0)
				{
					return true;
				}
			}
			return false;
		}
	};

	inline Snapshot Read()
	{
		Snapshot snapshot;
		for (std::size_t i = 0; i < kCounterCount; ++i)
		{
			snapshot.values[i] = Slot(static_cast<Counter>(i)).load(std::memory_order_relaxed);
		}
		return snapshot;
	}
} // namespace player_store_refused_stats

// 归属交接(跨 zone 传送 / 同 zone 跨节点换图)的成败计数。与 owner_epoch_stats 同一套写法
// (relaxed atomic),由 player_lifecycle.cpp 每 30s 打成一行 [TravelHandoff]
// 日志:key=value 平铺、数值都是进程启动以来的累计值,有变化才打,级别 INFO;
// player_ownership_metrics.cpp 按下面的 kFields 导出为 scene_travel_handoff_*。
//
// 为什么需要:生产配置(scene_manager AllowUnsafeCrossNodeHandoff=false)下每一次跨节点换图都走
// 这条链,它是常规路径而不是异常路径。只有逐条日志的话,压测时「交接未成率」「冻结时长」无从统计,
// 归属反复核实不了也只能靠翻 ERROR 日志发现。与 owner_epoch_stats 分开:那三个值应恒 0、非 0 才打
// WARN;这里的值平时就非 0,混进同一行会让那条 WARN 每 30s 必出、失去告警意义。
//
//   started                进入交接(已冻结、已发起存盘)的次数
//   started_cross_zone     其中目标是别的 zone 的(跨 zone 传送);其余是同 zone 跨节点换图
//   granted                放行:归属已交给目标,源实体不存盘销毁
//   granted_without_reply  其中应答丢失 / 失败,靠核实 owner_epoch 或再入路由才知道已放行的。应接近 0
//   resolved_in_place      同 zone 重发后落回本节点,静默解冻(不算失败)
//   aborted                交接未成,解冻并回失败 tip。aborted / started = 交接未成率
//   exit_wins              交接在途时玩家退出,交接作废(退出优先)
//   save_watchdog_fired    交接存盘 30s 没落地,看门狗解冻(同时计入 aborted)
//   reply_watchdog_fired   EnterScene 应答 30s 没到,看门狗去核实归属
//   verify_deferred        核实归属或 B4 / B5 撤销后恢复没能当场得到结果(Redis 未连接 / 命令没发出 / 空应答或 ERROR),
//                          保持冻结,由 1s 冻结扫描重做。趋势类计数:同一玩家每次没有结果都计一次;Redis 断着时扫描不重做,
//                          也不计。持续增长 = 玩家域 Redis 在报错;单个玩家最迟在冻结上限(70s)被处置,
//                          看 freeze_cap_reached / mark_sent_destroyed(唯一例外见 destroy_deferred_unsettled_save)
//   frozen_ms_total        走到终态(granted / resolved_in_place / aborted / mark_sent_destroyed)的交接累计冻结毫秒数;
//   frozen_ms_max          平均冻结时长 = frozen_ms_total / (granted + resolved_in_place + aborted + mark_sent_destroyed),
//                          max 是单次最大值
//   withdraw_deferred      作废交接后撤回 handoff 标记没能当场确认(Redis 不通 / 命令没发出去 / 应答丢失或报错),
//                          条目留在待撤回表里重试。趋势类计数:同一条目每失败一次计一次。持续增长 = Redis 不稳
//   withdraw_expired       恒为 0,只为保住汇总行的 key 位置(player_ownership_metrics_test 钉住的历史顺序)。原义是"撤回到
//                          截止时刻仍未确认而放弃,或待撤回表满被淘汰";2026-11-11 起待撤回表没有截止、不设上限,条目只靠
//                          确认销账,再没有路径加它(见 handoff_mark_withdraw.h)。积压看每轮重试 WARN 汇总里的 pending
//   granted_client_reset   granted_without_reply 中,源端在销毁实体之前给客户端发了失败 tip + 踢线 34、
//                          让它断线回选服重登的次数(跨 zone 传送、放行却没收到放行应答、且 location
//                          确认是本次交接的等待落点,判据见 travel_outcome::ShouldResetClientOnGrant 与
//                          ResolveTravelOutcome)。重定向其实已送达时,客户端会先断开旧连接、实体先被
//                          "退出优先"销毁,走不到这里,所以它基本等于真正被踢回选服的人数。
//                          例外:gate-cmd 消费滞后超过 30s 时,一次"迟到但成功"的传送也会被踢回选服
//                          (踢线走 scene→gate TCP 直达,先于 Kafka 上的 124 到达)。应接近 0
//   reply_uncorrelated     兼容入口以 requestCorrelationId == 0 退回按 player_id 对应答的次数(见 enter_scene_reply)。
//                          生产关联号来自闭包捕获,旧版 SM 不回显也按捕获号认领;仅单测或绕过统一出口的调用可计数
//   reply_unmatched        被丢弃的可疑外来应答:有等待者、号对不上,且是拒绝 / 重定向 / 发生在交接期间
//                          (enter_scene_reply::IsSuspiciousUnmatched)——正是过去会被错吃成交接证据的那一类。
//                          基线接近 0,与"换图后立刻再换图 / 交接作废后立刻换图"的频率相关,只看突增。
//                          路由先到之后才到的纯成功迟到应答是常态,不计;非 0 回显与捕获身份不符同样计数
//   ── 冻结硬上限 / 晚发闸 /「标记已发出」统一收口(travel_freeze_cap.h)──
//   freeze_cap_reached     冻结满 travel_freeze_cap::kFreezeCap(70s,单调时钟)仍无结论而被处置的次数:标记没发出
//                          的那一支同时计入 aborted,已发出的那一支同时计入 mark_sent_destroyed。两道 30s 看门狗与
//                          35s 晚发闸都先于它收敛,应恒为 0;非 0 = 有归属核实不了(zone Redis 不可用 / 半开)
//   dispatch_window_closed 冻结超过 kDispatchWindow(35s)才走到发送点、被晚发闸拦下的次数:set_mark 阶段(SET 还没发)
//                          同时计入 aborted,enter_scene 阶段(SET 已 OK)同时计入 mark_sent_destroyed。应接近 0
//   mark_sent_destroyed    新终态:handoff 标记的 SET 已发出、归属无法在本节点核实,tip(会话活着时)+ 踢线 34 + 不存盘
//                          销毁(ConcludeHandoffAfterMarkSent)。四个收口点:冻结上限 / enter_scene 晚发闸 / SET 之后发现
//                          没有 gate 会话 / SET 之后发现没有 scene_manager。应接近 0
//   mark_sent_client_reset mark_sent_destroyed 的子集:销毁前给客户端发了 tip + 踢线 34(会话活着、实体不在退出中)
//   destroy_deferred_unsettled_save  标记已发出、该销毁了,但该玩家还有未落地的存盘而推迟销毁的次数(每次交接最多计一次)。
//                          StartTravelHandoff 快路径补写之后不可达,应恒为 0;非 0 = 冻结越过了上限(唯一允许的例外)
//   freeze_unstamped       交接组件上的单调冻结起点(frozenAtSteady)没打点、被上限扫描就地补记的次数。应恒为 0,
//                          非 0 = 有一条挂交接组件的路径漏写了它(只会晚处置,不会提前销毁)
//   watchdog_early_fire    存盘 / 应答看门狗比单调截止时刻早 1s 以上被 muduo 唤醒、按剩余时间重挂的次数。muduo 定时器
//                          已按单调时钟到期,应恒为 0;非 0 = 链进来的 muduo 没带单调时钟改动(如 Linux 未应用 overlay)
//                          且墙钟向前跳过 ≥1s(对时 / 人工改时间)
//   handoff_fastpath_forced 交接快路径判"盘上已是同一份"、但该 key 还有在途 / 排队中的存盘,改走一次真实存盘再写标记的
//                          次数(与退出链的 exit_fastpath_deferred 同一写法)。趋势值
//   ── GO-2 根治:源端原子取证的三种新结论(travel_outcome::Ownership,cross-zone-scene-travel.md §12.8 判定表)──
//   rolled_back_adopted    B5:取证读到本次交接标记原文的回滚回执(scene_manager 推路由失败、单调回滚到本节点),
//                          采纳回滚后的 epoch(E+2)、解冻并强制存盘一次。同时计入 aborted(或 resolved_in_place)。
//                          基线 0,非 0 = 出现过 Kafka 路由失败,对照 scene_manager 的 [RouteRollback] 日志
//   returned_after_grant   B7:epoch 变了、没有本次回执,location 却指回本节点本 zone(已放行后又回到本节点 / 回滚链 /
//                          owner_epoch 键被淘汰读成 0)。不解冻,沿用"已放行"分支不存盘销毁,同时计入 granted。基线 0
//   rollback_receipt_anomaly B6:回执是本次标记原文,其余交叉校验却不成立(键被淘汰后补种 / 新旧 scene_manager 混跑 /
//                          数据写坏)。按"标记已发出"收口(ConcludeHandoffAfterMarkSent,同时计入 mark_sent_destroyed)。应恒 0
//   sql_owner_rejected     标记脚本回 -1 / -2:同一冻结代次已被 Redis 归属明确废黜,实体不存盘销毁(DestroyDeposedPlayer,
//                          handoff_sql_owner_rejected)。这是独立终态,不计入 granted / aborted / exit_wins / mark_sent_destroyed。应恒 0
//   rollback_unconfirmed   B5′:回执是本次标记原文的待确认形态(scene_manager 把交接回滚到本节点 —— 推路由失败或铸造没确认落盘 ——
//                          回滚本身还没确认落盘,
//                          zone-redis-regression-guard-20261022.md §4.3.4)。不采纳,按"标记已发出"收口(ConcludeHandoffAfterMarkSent,
//                          同时计入 mark_sent_destroyed)。基线 0,非 0 = Redis 刷盘或副本落后期间发生过交接,对照 scene_manager 的
//                          owner_epoch_rollback_receipt_total{site="rollback"}
//
// started 减去 (granted + resolved_in_place + aborted + exit_wins + mark_sent_destroyed + sql_owner_rejected) = 仍在途的 +
// 交接期间被存盘 CAS 拒而销毁的(后者已计入 owner_epoch_stats::StaleOwnerWriteRejected)。
namespace travel_handoff_stats
{
	struct Counters
	{
		std::atomic<uint64_t> started{0};
		std::atomic<uint64_t> startedCrossZone{0};
		std::atomic<uint64_t> granted{0};
		std::atomic<uint64_t> grantedWithoutReply{0};
		std::atomic<uint64_t> resolvedInPlace{0};
		std::atomic<uint64_t> aborted{0};
		std::atomic<uint64_t> exitWins{0};
		std::atomic<uint64_t> saveWatchdogFired{0};
		std::atomic<uint64_t> replyWatchdogFired{0};
		std::atomic<uint64_t> verifyDeferred{0};
		std::atomic<uint64_t> frozenMsTotal{0};
		std::atomic<uint64_t> frozenMsMax{0};
		std::atomic<uint64_t> withdrawDeferred{0};
		std::atomic<uint64_t> withdrawExpired{0};
		std::atomic<uint64_t> grantedClientReset{0};
		std::atomic<uint64_t> replyUncorrelated{0};
		std::atomic<uint64_t> replyUnmatched{0};
		std::atomic<uint64_t> freezeCapReached{0};
		std::atomic<uint64_t> dispatchWindowClosed{0};
		std::atomic<uint64_t> markSentDestroyed{0};
		std::atomic<uint64_t> markSentClientReset{0};
		std::atomic<uint64_t> destroyDeferredUnsettledSave{0};
		std::atomic<uint64_t> freezeUnstamped{0};
		std::atomic<uint64_t> watchdogEarlyFire{0};
		std::atomic<uint64_t> handoffFastpathForced{0};
		std::atomic<uint64_t> rolledBackAdopted{0};
		std::atomic<uint64_t> returnedAfterGrant{0};
		std::atomic<uint64_t> rollbackReceiptAnomaly{0};
		// 交接 SQL 屏障三项,含义见上面的字段说明。
		std::atomic<uint64_t> sqlOwnerRejected{0};
		std::atomic<uint64_t> rollbackUnconfirmed{0};
	};

	inline Counters& Get()
	{
		static Counters g_counters;
		return g_counters;
	}

	inline void Inc(std::atomic<uint64_t>& counter) { counter.fetch_add(1, std::memory_order_relaxed); }

	// 记一次走到终态的交接的冻结时长。max 用"读-比-写"而不是 CAS 循环:计数只在 scene 的
	// 逻辑线程上写,relaxed 的含义与本文件其它计数一致(统计值,不参与任何判定)。
	inline void ObserveFrozenMs(uint64_t frozenMs)
	{
		auto& counters = Get();
		counters.frozenMsTotal.fetch_add(frozenMs, std::memory_order_relaxed);
		if (frozenMs > counters.frozenMsMax.load(std::memory_order_relaxed))
		{
			counters.frozenMsMax.store(frozenMs, std::memory_order_relaxed);
		}
	}

	struct Snapshot
	{
		uint64_t started{0};
		uint64_t startedCrossZone{0};
		uint64_t granted{0};
		uint64_t grantedWithoutReply{0};
		uint64_t resolvedInPlace{0};
		uint64_t aborted{0};
		uint64_t exitWins{0};
		uint64_t saveWatchdogFired{0};
		uint64_t replyWatchdogFired{0};
		uint64_t verifyDeferred{0};
		uint64_t frozenMsTotal{0};
		uint64_t frozenMsMax{0};
		uint64_t withdrawDeferred{0};
		uint64_t withdrawExpired{0};
		uint64_t grantedClientReset{0};
		uint64_t replyUncorrelated{0};
		uint64_t replyUnmatched{0};
		uint64_t freezeCapReached{0};
		uint64_t dispatchWindowClosed{0};
		uint64_t markSentDestroyed{0};
		uint64_t markSentClientReset{0};
		uint64_t destroyDeferredUnsettledSave{0};
		uint64_t freezeUnstamped{0};
		uint64_t watchdogEarlyFire{0};
		uint64_t handoffFastpathForced{0};
		uint64_t rolledBackAdopted{0};
		uint64_t returnedAfterGrant{0};
		uint64_t rollbackReceiptAnomaly{0};
		uint64_t sqlOwnerRejected{0};
		uint64_t rollbackUnconfirmed{0};

		bool operator==(const Snapshot&) const = default;
	};

	inline Snapshot Read()
	{
		const auto& counters = Get();
		Snapshot snapshot;
		snapshot.started = counters.started.load(std::memory_order_relaxed);
		snapshot.startedCrossZone = counters.startedCrossZone.load(std::memory_order_relaxed);
		snapshot.granted = counters.granted.load(std::memory_order_relaxed);
		snapshot.grantedWithoutReply = counters.grantedWithoutReply.load(std::memory_order_relaxed);
		snapshot.resolvedInPlace = counters.resolvedInPlace.load(std::memory_order_relaxed);
		snapshot.aborted = counters.aborted.load(std::memory_order_relaxed);
		snapshot.exitWins = counters.exitWins.load(std::memory_order_relaxed);
		snapshot.saveWatchdogFired = counters.saveWatchdogFired.load(std::memory_order_relaxed);
		snapshot.replyWatchdogFired = counters.replyWatchdogFired.load(std::memory_order_relaxed);
		snapshot.verifyDeferred = counters.verifyDeferred.load(std::memory_order_relaxed);
		snapshot.frozenMsTotal = counters.frozenMsTotal.load(std::memory_order_relaxed);
		snapshot.frozenMsMax = counters.frozenMsMax.load(std::memory_order_relaxed);
		snapshot.withdrawDeferred = counters.withdrawDeferred.load(std::memory_order_relaxed);
		snapshot.withdrawExpired = counters.withdrawExpired.load(std::memory_order_relaxed);
		snapshot.grantedClientReset = counters.grantedClientReset.load(std::memory_order_relaxed);
		snapshot.replyUncorrelated = counters.replyUncorrelated.load(std::memory_order_relaxed);
		snapshot.replyUnmatched = counters.replyUnmatched.load(std::memory_order_relaxed);
		snapshot.freezeCapReached = counters.freezeCapReached.load(std::memory_order_relaxed);
		snapshot.dispatchWindowClosed = counters.dispatchWindowClosed.load(std::memory_order_relaxed);
		snapshot.markSentDestroyed = counters.markSentDestroyed.load(std::memory_order_relaxed);
		snapshot.markSentClientReset = counters.markSentClientReset.load(std::memory_order_relaxed);
		snapshot.destroyDeferredUnsettledSave = counters.destroyDeferredUnsettledSave.load(std::memory_order_relaxed);
		snapshot.freezeUnstamped = counters.freezeUnstamped.load(std::memory_order_relaxed);
		snapshot.watchdogEarlyFire = counters.watchdogEarlyFire.load(std::memory_order_relaxed);
		snapshot.handoffFastpathForced = counters.handoffFastpathForced.load(std::memory_order_relaxed);
		snapshot.rolledBackAdopted = counters.rolledBackAdopted.load(std::memory_order_relaxed);
		snapshot.returnedAfterGrant = counters.returnedAfterGrant.load(std::memory_order_relaxed);
		snapshot.rollbackReceiptAnomaly = counters.rollbackReceiptAnomaly.load(std::memory_order_relaxed);
		snapshot.sqlOwnerRejected = counters.sqlOwnerRejected.load(std::memory_order_relaxed);
		snapshot.rollbackUnconfirmed = counters.rollbackUnconfirmed.load(std::memory_order_relaxed);
		return snapshot;
	}

	// [TravelHandoff] 汇总行与 Prometheus 导出(player_ownership_metrics.cpp)共用的字段表:key 即汇总行里的 key、
	// 也是指标的 event 标签值;顺序即汇总行的顺序(新 key 只追加在末尾,按位置解析的脚本不受影响)。
	// kind 区分事件次数与两项冻结时长:事件次数导出为 scene_travel_handoff_events_total{event=key},冻结时长单独导出。
	enum class FieldKind : uint8_t
	{
		kEvent,
		kFrozenMsTotal,
		kFrozenMsMax,
		kCount,
	};

	struct Field
	{
		std::string_view key;
		uint64_t Snapshot::* value;
		FieldKind kind;
	};

	inline constexpr Field kFields[] = {
		{"started", &Snapshot::started, FieldKind::kEvent},
		{"started_cross_zone", &Snapshot::startedCrossZone, FieldKind::kEvent},
		{"granted", &Snapshot::granted, FieldKind::kEvent},
		{"granted_without_reply", &Snapshot::grantedWithoutReply, FieldKind::kEvent},
		{"resolved_in_place", &Snapshot::resolvedInPlace, FieldKind::kEvent},
		{"aborted", &Snapshot::aborted, FieldKind::kEvent},
		{"exit_wins", &Snapshot::exitWins, FieldKind::kEvent},
		{"save_watchdog_fired", &Snapshot::saveWatchdogFired, FieldKind::kEvent},
		{"reply_watchdog_fired", &Snapshot::replyWatchdogFired, FieldKind::kEvent},
		{"verify_deferred", &Snapshot::verifyDeferred, FieldKind::kEvent},
		{"frozen_ms_total", &Snapshot::frozenMsTotal, FieldKind::kFrozenMsTotal},
		{"frozen_ms_max", &Snapshot::frozenMsMax, FieldKind::kFrozenMsMax},
		{"withdraw_deferred", &Snapshot::withdrawDeferred, FieldKind::kEvent},
		{"withdraw_expired", &Snapshot::withdrawExpired, FieldKind::kEvent},
		{"granted_client_reset", &Snapshot::grantedClientReset, FieldKind::kEvent},
		{"reply_uncorrelated", &Snapshot::replyUncorrelated, FieldKind::kEvent},
		{"reply_unmatched", &Snapshot::replyUnmatched, FieldKind::kEvent},
		{"freeze_cap_reached", &Snapshot::freezeCapReached, FieldKind::kEvent},
		{"dispatch_window_closed", &Snapshot::dispatchWindowClosed, FieldKind::kEvent},
		{"mark_sent_destroyed", &Snapshot::markSentDestroyed, FieldKind::kEvent},
		{"mark_sent_client_reset", &Snapshot::markSentClientReset, FieldKind::kEvent},
		{"destroy_deferred_unsettled_save", &Snapshot::destroyDeferredUnsettledSave, FieldKind::kEvent},
		{"freeze_unstamped", &Snapshot::freezeUnstamped, FieldKind::kEvent},
		{"watchdog_early_fire", &Snapshot::watchdogEarlyFire, FieldKind::kEvent},
		{"handoff_fastpath_forced", &Snapshot::handoffFastpathForced, FieldKind::kEvent},
		{"rolled_back_adopted", &Snapshot::rolledBackAdopted, FieldKind::kEvent},
		{"returned_after_grant", &Snapshot::returnedAfterGrant, FieldKind::kEvent},
		{"rollback_receipt_anomaly", &Snapshot::rollbackReceiptAnomaly, FieldKind::kEvent},
		{"sql_owner_rejected", &Snapshot::sqlOwnerRejected, FieldKind::kEvent},
		{"rollback_unconfirmed", &Snapshot::rollbackUnconfirmed, FieldKind::kEvent},
	};
	// Snapshot 只有 uint64 计数成员:加了成员却没进字段表,汇总行与指标都会漏掉它,这里在编译期拦住。
	static_assert(sizeof(Snapshot) == std::size(kFields) * sizeof(uint64_t),
				  "travel_handoff_stats::kFields must list every Snapshot counter");
} // namespace travel_handoff_stats

// 退出存盘收尾(Z1 修复,cross-zone-scene-travel.md §12.6.3 第一步)的计数。与 travel_handoff_stats
// 同一套写法(relaxed atomic、只在 scene 逻辑线程上写、player_id 不做 label),由 player_lifecycle.cpp 里与
// [TravelHandoff] 同款的 30s 定时器(第一次有玩家退出时挂上)打成一行 [ExitPersist]:key=value 平铺、
// 进程启动以来的累计值,有变化才打,级别 INFO。同样的 key 由 WritePlayerExitMetrics 导出为
// scene_exit_persist_events_total{event}(2026-11-27 起;下面两组同理)。
//
//   exit_superseded        退出存盘落地时发现已被一个更新的会话取代(player_exit::IsSupersedingSession),
//                          保留实体、摘退出标记。正常重连在 EnterScene 第 0 步就摘了标记,走不到这里,应接近 0
//   exit_intent_missing    带 UnregisterPlayer 却没有 PlayerExitIntentComp(成对约定被破坏)。fail-closed
//                          保留实体、摘 UnregisterPlayer。应恒 0,非 0 = 有路径漏挂 / 漏摘
//   exit_resave            落地内容与当前内存不一致,更新快照后重存。("还有未落地的存盘"只在落地回调之外的
//                          收尾口成立;落地回调里 HasUnsettledSave 恒为 false,见 player_store_client.h 的说明)
//                          偶发正常(退出存盘在途时的战斗结算 / 客户端操作已被拦,但仍有别的改动来源)
//   exit_resave_capped     重存到上限仍不收敛,fail-closed 保留实体(交周期存盘 / 再次退出请求 / 停机看门狗)。
//                          已知的逐帧改动源(客户端消息、战斗结算、移动积分)都已关掉,应接近 0;持续非 0 =
//                          还有未识别的改动源在改退出中的实体
//   exit_exhausted_rekick  超限保留的实体又收到一次退出请求(停机 exitAllPlayers 等),补发了一次存盘
//   exit_fastpath_deferred 退出时 dirty-save 快路径判"盘上已是同一份",但该 key 还有在途 / 排队中的存盘,
//                          改走一次真实存盘、等落地回调收尾(M4)
//   exit_client_msg_rejected 退出中的实体收到 ExitGame 以外的客户端消息,被丢弃(已回 tip 的与只丢弃的都计)
//   exit_deposed_on_reentry 进场路由命中本节点上的旧实体(退出中,或不在交接中的活实体),且 owner_epoch 显示
//                          中间有别的持有者(player_exit::IsDeposedOnReentry),不存盘销毁后从盘上重载。非 0 = 有退出
//                          曾被保留到租约之后(看 exit_resave_capped / exit_save_outran_lease),或本节点上
//                          留着没退出的僵尸实体(意图缺失分支保留的实体 / gate 崩溃没代发 ExitGame)
//   exit_save_outran_lease  退出存盘超过 30 秒重连租约才落地的退出次数(每次退出至多一次,与
//                          "save outran reconnect lease" WARN 同一处,2026-11-27 追加在行尾)。owner_epoch 非 0 时不再意味着
//                          覆盖(旧存盘被守卫拒掉),只作辅助信号:持续增长说明退出存盘慢,先看存盘耗时(scene_player_save_*)
namespace exit_persist_stats
{
	struct Counters
	{
		std::atomic<uint64_t> superseded{0};
		std::atomic<uint64_t> intentMissing{0};
		std::atomic<uint64_t> resave{0};
		std::atomic<uint64_t> resaveExhausted{0};
		std::atomic<uint64_t> exhaustedRekick{0};
		std::atomic<uint64_t> fastpathDeferred{0};
		std::atomic<uint64_t> clientMsgRejected{0};
		std::atomic<uint64_t> deposedOnReentry{0};
		std::atomic<uint64_t> saveOutranLease{0};
	};

	inline Counters& Get()
	{
		static Counters g_counters;
		return g_counters;
	}

	inline void Inc(std::atomic<uint64_t>& counter) { counter.fetch_add(1, std::memory_order_relaxed); }

	struct Snapshot
	{
		uint64_t superseded{0};
		uint64_t intentMissing{0};
		uint64_t resave{0};
		uint64_t resaveExhausted{0};
		uint64_t exhaustedRekick{0};
		uint64_t fastpathDeferred{0};
		uint64_t clientMsgRejected{0};
		uint64_t deposedOnReentry{0};
		uint64_t saveOutranLease{0};

		bool operator==(const Snapshot&) const = default;
	};

	inline Snapshot Read()
	{
		const auto& counters = Get();
		Snapshot snapshot;
		snapshot.superseded = counters.superseded.load(std::memory_order_relaxed);
		snapshot.intentMissing = counters.intentMissing.load(std::memory_order_relaxed);
		snapshot.resave = counters.resave.load(std::memory_order_relaxed);
		snapshot.resaveExhausted = counters.resaveExhausted.load(std::memory_order_relaxed);
		snapshot.exhaustedRekick = counters.exhaustedRekick.load(std::memory_order_relaxed);
		snapshot.fastpathDeferred = counters.fastpathDeferred.load(std::memory_order_relaxed);
		snapshot.clientMsgRejected = counters.clientMsgRejected.load(std::memory_order_relaxed);
		snapshot.deposedOnReentry = counters.deposedOnReentry.load(std::memory_order_relaxed);
		snapshot.saveOutranLease = counters.saveOutranLease.load(std::memory_order_relaxed);
		return snapshot;
	}
} // namespace exit_persist_stats

// 断线释放标记(A1′)与载入时核对交接资格(A2′)的计数(cross-zone-scene-travel.md §12.6.3 第二步 / 第三步)。
// 写法同 exit_persist_stats(relaxed atomic、player_id 不做 label),由 player_lifecycle.cpp
// 与 [ExitPersist] 同一个 30s 定时器打成一行 [ExitRelease](INFO,有变化才打,进程启动以来的累计值),
// 同样的 key 导出为 scene_exit_release_events_total{event}。
//
//   decisions[]           A1′ 每一次判定按结果计数,key 见 exit_release_mark::kExitReleaseDecisionNames:
//                         attempted = 判定为写、发出了条件写;skip_* = 各类不写的原因
//   written / epoch_moved A1′ 条件写返回 1 / 0(owner_epoch 已变,不写是对的)
//   failed                A1′ 空应答 / ERROR / 派发失败(Redis 不可用也算)。一律不重试
//   fenceConfirmResults[] A2′ 每一次 EVAL 的结果,key 见 exit_release_mark::kFenceConfirmResultNames
//   fence_confirm_failed  A2′ 失败(应答失败 + 派发失败),会有上限地重发
//   fence_confirm_refused 闸门拒建实体(核对不过 / 重发耗尽 / 没有针对本 epoch 的 A2′),已回 kEnterSceneFailed
//   superseded            A1′ 条件写返回 -2:本次消费的原 H 已被更新的登记 / 撤销 / 发布轮换(handoff_fence),不写是对的。
//                         追加在行尾(2026-10-23)
// 2026-12-07 删掉载入放弃补写(M7)的六个计数 inherit_rewritten / inherit_rewrite_skipped / inherit_rewrite_failed /
// inherit_rewrite_dropped_node_holds / inherit_rewrite_dropped_newer_load / inherit_rewrite_superseded:补写已退役
// (exit_release_mark.h A2′ 一节),A2′ 结果名表也随确认脚本只剩四项(cross-zone-scene-travel.md
// 「2026-12-07 A2′ 结果码收口与 M7 退役」)。
namespace exit_release_stats
{
	struct Counters
	{
		std::array<std::atomic<uint64_t>, exit_release_mark::kExitReleaseDecisionCount> decisions{};
		std::atomic<uint64_t> written{0};
		std::atomic<uint64_t> epochMoved{0};
		std::atomic<uint64_t> failed{0};
		std::array<std::atomic<uint64_t>, exit_release_mark::kFenceConfirmResultCount> fenceConfirmResults{};
		std::atomic<uint64_t> fenceConfirmFailed{0};
		std::atomic<uint64_t> fenceConfirmRefused{0};
		std::atomic<uint64_t> superseded{0};
	};

	inline Counters& Get()
	{
		static Counters g_counters;
		return g_counters;
	}

	inline void Inc(std::atomic<uint64_t>& counter) { counter.fetch_add(1, std::memory_order_relaxed); }

	struct Snapshot
	{
		std::array<uint64_t, exit_release_mark::kExitReleaseDecisionCount> decisions{};
		uint64_t written{0};
		uint64_t epochMoved{0};
		uint64_t failed{0};
		std::array<uint64_t, exit_release_mark::kFenceConfirmResultCount> fenceConfirmResults{};
		uint64_t fenceConfirmFailed{0};
		uint64_t fenceConfirmRefused{0};
		uint64_t superseded{0};

		bool operator==(const Snapshot&) const = default;
	};

	inline Snapshot Read()
	{
		const auto& counters = Get();
		Snapshot snapshot;
		for (std::size_t i = 0; i < snapshot.decisions.size(); ++i)
		{
			snapshot.decisions[i] = counters.decisions[i].load(std::memory_order_relaxed);
		}
		snapshot.written = counters.written.load(std::memory_order_relaxed);
		snapshot.epochMoved = counters.epochMoved.load(std::memory_order_relaxed);
		snapshot.failed = counters.failed.load(std::memory_order_relaxed);
		for (std::size_t i = 0; i < snapshot.fenceConfirmResults.size(); ++i)
		{
			snapshot.fenceConfirmResults[i] = counters.fenceConfirmResults[i].load(std::memory_order_relaxed);
		}
		snapshot.fenceConfirmFailed = counters.fenceConfirmFailed.load(std::memory_order_relaxed);
		snapshot.fenceConfirmRefused = counters.fenceConfirmRefused.load(std::memory_order_relaxed);
		snapshot.superseded = counters.superseded.load(std::memory_order_relaxed);
		return snapshot;
	}
} // namespace exit_release_stats

// 疏散 / 排空改派待确认表(relocate_confirm.h)的计数。写法同 exit_release_stats(relaxed atomic、
// player_id 不做 label、只在 scene 逻辑线程上写),由 player_lifecycle.cpp 与 [ExitPersist] / [ExitRelease] 同一个
// 30s 定时器打成一行 [RelocateConfirm](INFO,有变化才打,进程启动以来的累计值),同样的 key 导出为
// scene_relocate_confirm_events_total{event}。key 的原文与顺序见 player_lifecycle.cpp 的 VisitRelocateConfirmStats;
// 数组项的 key 取自 relocate_confirm 的名表(runbook 按原文 grep)。
//
//   ticketDecisions[]      票据取出时发不发改派(relocate_confirm::kTicketDecisionNames):dispatch = 票据没作废、进入派发
//                          (表满未跟踪的 untracked_overflow 与没发出去的 not_sent 也计在内);
//                          void_client_gone / void_session_replaced = 票据作废、不发,由 A1′ 按第一次退出原因接手
//   untracked_overflow     待确认表满(relocate_confirm::kMaxTracked),这次改派按旧行为发出、不跟踪。应恒 0
//   cancelled_on_reentry   进场路由回到本节点时该玩家还有一张没派发的票据,作废(那次退出不会再正常收尾)。
//                          整节点疏散中、带着票据那同一条有效会话的进场不作废(票据留给他下一次退出去消费,通常是
//                          节点最后的退出收尾;被打断的那次退出记过客户端断线的除外),这一项不动,另打一行
//                          "ticket kept on reentry"
//   ticket_dropped_deposed 实体被按"已废黜"销毁(DestroyDeposedPlayer)时手里还有没派发的票据:不改派、不踢。
//                          多数情形玩家已在别处;非 0 且伴随客户端卡住 = 排空 / 疏散发起的退出还没收敛就被冻结上限 /
//                          回执异常收口销毁(已知缺口:那条路只按"退出中 = 客户端已断开"处理)。
//                          整节点疏散中,同会话进场留下的票据随后撞上"废黜实体后重载"时也计在这里
//   reply_verified         认领到本次改派的应答、条目正在等它,转核实
//   reply_ignored          认领到应答,但条目已不在等它(还没发 / 已在核实 / 已落回本节点),只记日志
//   transport_failed       认领到本次改派的 gRPC 传输失败(结果未知,等到 settle 才核实)
//   not_sent               改派没发出去(scene_manager 注册表为空),转核实
//   mark_write_timeout     改派标记条件写的回调等到 kMarkWriteBudget 也没来,按没发出去转核实
//   reply_timeout          完成通知(应答或传输失败)等到 replyWait 也没来,转核实。每次调用都带 deadline,正常必有其一,
//                          应接近 0(只兜 scene_manager 节点在调用途中被摘除这类"完成通知永远不来")
//   verify_deferred        一次核实没读到(Redis 不可用 / 命令没发出去 / 空应答 / ERROR / 形状不对),1s 后重试。趋势类计数
//   settle_waits           核实被推到 settleAt 的次数:结果未知 / 还有请求结局未定时不许先读,或读到没变但现在还不许踢
//   outcomes[]             条目怎么收口(relocate_confirm::kOutcomeNames)。只有 kick_verified / kick_unverified 推了 tip + 34;
//                          gave_up_unverified = 读不到又不能排除已被放行,放弃、不踢(这条会话可能还挂着)
//   push[]                 踢线时按会话直推 gate 的结果(relocate_confirm::kGatePushResultNames,汇总行里加前缀 push_)
//   credentialActions[]    每次踢线补不补写重登凭证(relocate_confirm::kCredentialActionNames,汇总行里加前缀 credential_)。
//                          各项之和 == kick_verified + kick_unverified(踢线前本地复核改判成 landed_here / superseded 的不计)
//   credential_written / credential_epoch_moved / credential_failed
//                          补写(owner_epoch 条件写)的结果:写成 / owner_epoch 已变没写 / 失败(不重试)。
//                          credential_attempted == 这三项之和 + credential_superseded + 在途
//   credential_superseded  补写返回 -2:条目缓存的原 H 已被轮换(典型:改派自己已把它写成 F),不写。追加在行尾(2026-10-23)
//   hosted_resent          托管条目(离线托管的角色)核实没生效、又能证明 scene_manager 没放行他,把同一条改派重发了一次
//                          (relocate_confirm::ShouldResendHosted,每条至多 kMaxHostedResends 次)。托管条目"踢线"不推送,
//                          计在 push_no_client。追加在行尾(2026-11-12)
namespace relocate_confirm_stats
{
	struct Counters
	{
		std::array<std::atomic<uint64_t>, relocate_confirm::kTicketDecisionCount> ticketDecisions{};
		std::atomic<uint64_t> untrackedOverflow{0};
		std::atomic<uint64_t> cancelledOnReentry{0};
		std::atomic<uint64_t> ticketsDroppedDeposed{0};
		std::atomic<uint64_t> replyVerified{0};
		std::atomic<uint64_t> replyIgnored{0};
		std::atomic<uint64_t> transportFailed{0};
		std::atomic<uint64_t> notSent{0};
		std::atomic<uint64_t> markWriteTimeout{0};
		std::atomic<uint64_t> replyTimeout{0};
		std::atomic<uint64_t> verifyDeferred{0};
		std::atomic<uint64_t> settleWaits{0};
		std::array<std::atomic<uint64_t>, relocate_confirm::kOutcomeCount> outcomes{};
		std::array<std::atomic<uint64_t>, relocate_confirm::kGatePushResultCount> push{};
		std::array<std::atomic<uint64_t>, relocate_confirm::kCredentialActionCount> credentialActions{};
		std::atomic<uint64_t> credentialWritten{0};
		std::atomic<uint64_t> credentialEpochMoved{0};
		std::atomic<uint64_t> credentialFailed{0};
		std::atomic<uint64_t> credentialSuperseded{0};
		std::atomic<uint64_t> hostedResent{0};
	};

	inline Counters& Get()
	{
		static Counters g_counters;
		return g_counters;
	}

	inline void Inc(std::atomic<uint64_t>& counter) { counter.fetch_add(1, std::memory_order_relaxed); }

	struct Snapshot
	{
		std::array<uint64_t, relocate_confirm::kTicketDecisionCount> ticketDecisions{};
		uint64_t untrackedOverflow{0};
		uint64_t cancelledOnReentry{0};
		uint64_t ticketsDroppedDeposed{0};
		uint64_t replyVerified{0};
		uint64_t replyIgnored{0};
		uint64_t transportFailed{0};
		uint64_t notSent{0};
		uint64_t markWriteTimeout{0};
		uint64_t replyTimeout{0};
		uint64_t verifyDeferred{0};
		uint64_t settleWaits{0};
		std::array<uint64_t, relocate_confirm::kOutcomeCount> outcomes{};
		std::array<uint64_t, relocate_confirm::kGatePushResultCount> push{};
		std::array<uint64_t, relocate_confirm::kCredentialActionCount> credentialActions{};
		uint64_t credentialWritten{0};
		uint64_t credentialEpochMoved{0};
		uint64_t credentialFailed{0};
		uint64_t credentialSuperseded{0};
		uint64_t hostedResent{0};

		bool operator==(const Snapshot&) const = default;
	};

	inline Snapshot Read()
	{
		const auto& counters = Get();
		Snapshot snapshot;
		for (std::size_t i = 0; i < snapshot.ticketDecisions.size(); ++i)
		{
			snapshot.ticketDecisions[i] = counters.ticketDecisions[i].load(std::memory_order_relaxed);
		}
		snapshot.untrackedOverflow = counters.untrackedOverflow.load(std::memory_order_relaxed);
		snapshot.cancelledOnReentry = counters.cancelledOnReentry.load(std::memory_order_relaxed);
		snapshot.ticketsDroppedDeposed = counters.ticketsDroppedDeposed.load(std::memory_order_relaxed);
		snapshot.replyVerified = counters.replyVerified.load(std::memory_order_relaxed);
		snapshot.replyIgnored = counters.replyIgnored.load(std::memory_order_relaxed);
		snapshot.transportFailed = counters.transportFailed.load(std::memory_order_relaxed);
		snapshot.notSent = counters.notSent.load(std::memory_order_relaxed);
		snapshot.markWriteTimeout = counters.markWriteTimeout.load(std::memory_order_relaxed);
		snapshot.replyTimeout = counters.replyTimeout.load(std::memory_order_relaxed);
		snapshot.verifyDeferred = counters.verifyDeferred.load(std::memory_order_relaxed);
		snapshot.settleWaits = counters.settleWaits.load(std::memory_order_relaxed);
		for (std::size_t i = 0; i < snapshot.outcomes.size(); ++i)
		{
			snapshot.outcomes[i] = counters.outcomes[i].load(std::memory_order_relaxed);
		}
		for (std::size_t i = 0; i < snapshot.push.size(); ++i)
		{
			snapshot.push[i] = counters.push[i].load(std::memory_order_relaxed);
		}
		for (std::size_t i = 0; i < snapshot.credentialActions.size(); ++i)
		{
			snapshot.credentialActions[i] = counters.credentialActions[i].load(std::memory_order_relaxed);
		}
		snapshot.credentialWritten = counters.credentialWritten.load(std::memory_order_relaxed);
		snapshot.credentialEpochMoved = counters.credentialEpochMoved.load(std::memory_order_relaxed);
		snapshot.credentialFailed = counters.credentialFailed.load(std::memory_order_relaxed);
		snapshot.credentialSuperseded = counters.credentialSuperseded.load(std::memory_order_relaxed);
		snapshot.hostedResent = counters.hostedResent.load(std::memory_order_relaxed);
		return snapshot;
	}
} // namespace relocate_confirm_stats

// 退出收尾与断线保留的计数写成 Prometheus 指标(2026-11-27 起导出,原来只有日志),key 与日志同名、读同一份计数:
//   scene_exit_persist_events_total{event}           [ExitPersist] 行的 key(exit_persist_stats)
//   scene_exit_release_events_total{event}           [ExitRelease] 行的 key(exit_release_stats)
//   scene_relocate_confirm_events_total{event}       [RelocateConfirm] 行的 key(relocate_confirm_stats)
//   scene_connection_lost_hold_events_total{event}   [ConnectionLostHold] 日志里的 *_total(本线程计数)
//   scene_hosted_placement_watch_events_total{event} [HostedPlacementRetry] 日志里的 *_total(本线程计数)
// 每项进程一启动就以 0 导出;event 只取上面这些封闭的名字,不带玩家号(AGENTS.md §9)。
// 在 scene 逻辑线程(/metrics 出口所在的 loop)上调用;由 player_ownership_metrics.cpp 登记。
void WritePlayerExitMetrics(prometheus_text::Writer &writer);

namespace player_exit
{
	// 刚落地的 PlayerAllData 是否就是当前内存(M1 "比对后才销毁")。
	// 尺子和存盘判脏是同一把:两边都按行投影、确定性序列化,逐行比字节(PlayerStoreClient::DirtyKinds)。
	// 不再用 MessageDifferencer 逐字段比:它判 NaN 不等于自己,坐标里一旦有 NaN,退出永远判"不一致";
	// 退出存盘带 release,每轮都真写一笔,重存到上限后实体就滞留在节点上。
	// 只比进了行的字段:last_save_seq(存盘元数据,db-write-fencing-mysql.md §7.3)、player_id 与覆盖世代(0 组)
	// 都不进任何行,自然不参与。
	// 比之前把两边的 stress_test_probe 剔掉:探针只打在真正写盘的那份上,不剔的话开了 STRESS_TEST_PROBE 的构建
	// 永远判"不一致"。投影失败按"不一致"处理(不销毁实体)。
	// 入参不改,内部各拷一份再剔。只在退出收敛路径上调。
	bool IsPersistedPayloadCurrent(const PlayerAllData& landed, const PlayerAllData& current);
} // namespace player_exit

// 交接去留裁决(PlayerLifecycleSystem::ResolveTravelOutcome)手里的"证据":这次裁决是凭什么进来的。
// 替代原来的 bool replyWasSuccess —— 一个布尔分不清"显式失败""没收到应答""EnterScene 根本没发出去"
// "协议异常",而它们在"epoch 已变"时该不该让客户端断线重登答案不同(见 ShouldResetClientOnGrant)。
// 不许在"没能当场裁决"之后翻成 kNoReply:否则 kSucceeded(同 zone)会补一条假的失败 tip,
// kAnomalous / kMarkWriteUnknown 会被当成"没收到应答"踢线。所以 ResolveTravelOutcome 入口把非 kNoReply 的证据记到
// 交接组件上,之后任何一次裁决(1s 冻结扫描的重做、从不取消的应答看门狗,带进来的都是 kNoReply)都用 EffectiveEvidence
// 取记下的那条。
//
// 底层类型 uint8_t 数的是证据种类数(现 5 种)。纯内存使用,不进协议、不落库。kCount 固定为最后一项。
namespace travel_outcome
{
	enum class Evidence : uint8_t
	{
		kSucceeded,        // 同 zone 放行的成功应答(无 redirect),或进场路由已把交接中的玩家就地放进本节点的新场景
		kFailed,           // scene_manager 的显式失败应答(任何非 0 error_code)
		kNoReply,          // 应答看门狗到期(scene_manager 不可达 / zrpc 服务端超时:传输失败对交接只记日志,不当证据)
		kMarkWriteUnknown, // 写 handoff 标记的 SET 结果未知(连接断开,空 reply):EnterScene 根本没发出去
		kAnomalous,        // 跨 zone 却"成功且无 redirect":协议异常(典型是 scene_manager 版本错配)

		kCount
	};

	constexpr std::size_t kEvidenceCount = static_cast<std::size_t>(Evidence::kCount);

	// 只给日志用的名字,与枚举一一对应。数组长度由初始化项推导,漏加 / 多加一行都会被 static_assert 拦下。
	inline constexpr const char *kEvidenceNames[] = {
		"succeeded",
		"failed",
		"no_reply",
		"mark_write_unknown",
		"anomalous",
	};
	static_assert(std::size(kEvidenceNames) == kEvidenceCount, "kEvidenceNames 必须与 Evidence 一一对应");

	constexpr const char *EvidenceName(Evidence evidence)
	{
		const auto index = static_cast<std::size_t>(evidence);
		return index < kEvidenceCount ? kEvidenceNames[index] : "?";
	}

	// 裁决时实际采用的证据。交接组件上记下的证据(应答 / 路由落点带来的,见
	// PlayerTravelHandoffComp.recordedEvidence)优先于调用方这次带进来的证据:应答已到、但 Redis 不可用没能裁决之后,
	// 1s 冻结扫描的重做与从不取消的应答看门狗带进来的都是 kNoReply,不能让它们把真实证据盖成超时。
	// 记下的底层值越界(不该发生)视同没记,退回调用方证据。参数拆开传,单测不必构造组件。
	constexpr Evidence EffectiveEvidence(bool hasRecorded, uint8_t recorded, Evidence incoming)
	{
		return hasRecorded && recorded < kEvidenceCount ? static_cast<Evidence>(recorded) : incoming;
	}

	// 交接已被放行(owner_epoch 已变)、源端却没拿到放行应答时,要不要在销毁实体之前让客户端断线重登
	// (失败 tip + 踢线 34)。纯判据,只看"交接种类 + 证据";运行期还有三道条件由 ResolveTravelOutcome
	// 叠加(实体没在退出、location 是本次交接的等待落点,见 IsAwaitingPlacementOfHandoff)。
	//
	// 只对跨 zone 生效:第一条腿只推 RedirectToGateEvent、从不改绑 gate 上的会话;重定向真送达了,
	// 客户端会立即摘掉旧连接的处理器并在连上新 gate 后关掉旧连接,旧连接一断 gate 就给本节点发 ExitGame,
	// 实体先被"退出优先"销毁,根本走不到这里。所以此时会话仍绑在本节点、客户端拿不到任何结果,
	// 不踢它就挂在一条"连着但没有实体"的哑连接上。
	// 同 zone 排除:放行靠 RoutePlayerEvent 把**同一个会话**改绑到目标节点,客户端不断线,本节点收不到
	// ExitGame;而"没收到应答"常常是应答丢了、路由已经到了 —— 此时踢线会断掉一条合法会话。
	// kSucceeded / kAnomalous / kMarkWriteUnknown 排除:前两者不说明客户端没拿到结果;kMarkWriteUnknown 时
	// EnterScene 根本没发出去,epoch 的任何推进都不是本次交接造成的。
	constexpr bool ShouldResetClientOnGrant(bool crossZone, Evidence evidence)
	{
		return crossZone && (evidence == Evidence::kFailed || evidence == Evidence::kNoReply);
	}

	// 放行后读到的 location 是不是**本次交接自己第一条腿**写下的等待落点:没有节点持有(node_id 为空)、
	// zone 是本次交接的目标 zone、location 里记的 epoch 与同一次原子读到的 owner_epoch 相同且非 0。
	// 不满足就说明 epoch 是被别的请求推进的(例如同一会话上一条迟到的同 zone 换图凭这份标记把会话改绑到
	// 了本 zone 的别的节点,或另一设备顶号),这时踢线会误伤一条合法会话,只销毁、不踢。
	// 参数用拆开的字段而不是 storage::PlayerLocation,单测不必链 proto。
	constexpr bool IsAwaitingPlacementOfHandoff(bool locationNodeEmpty, uint32_t locationZoneId,
												uint64_t locationOwnerEpoch, uint32_t targetZoneId,
												uint64_t redisOwnerEpoch)
	{
		return locationNodeEmpty && targetZoneId != 0 && locationZoneId == targetZoneId && redisOwnerEpoch != 0 &&
			   locationOwnerEpoch == redisOwnerEpoch;
	}

	// ── GO-2 根治:源端原子取证(cross-zone-scene-travel.md §12.8 判定表)──────────────────────────────
	//
	// 取证脚本是 handoff_sql_barrier::kJudgeOutcomeLua(调用点 ResolveTravelOutcome 直接写本名;2026-12-08 删掉别名
	// kLuaJudgeTravelOutcome,名字跟实际脚本走)。Go 侧 owner_epoch_crosslang_test.go 逐字复制它,在 miniredis 上跑。
	//   KEYS[1] = player:{id}:owner_epoch   KEYS[2] = player:{id}:handoff_fence(hash)   KEYS[3] = player:{id}:handoff
	//   KEYS[4] = player:{id}:location(只读)
	//   ARGV[1] = 原 H(交接组件的 holderFence)   ARGV[2] = 本次发布的 F(没发布过 = 原 H)
	//   ARGV[3] = 本次取证固定的 R(revokedFence,重放逐字节相同)   ARGV[4] = 本次交接的 requestedAtMs(标记 "{E}:{t}" 里的 t)
	// 先验键型、三份资格记录与 owner_epoch:缺键、为 0、类型不对、记录写坏一律回 ERROR,此时一个字节都没写。之后只有两种成功
	// 应答,都是 {owner_epoch, location} 两元素数组(location 缺键为 nil):
	//   a. 原件仍是原 H / 本次 F / 本候选 R:无条件把原件写成 R(撤资格;已是 R 时重写同值,重放幂等),再只删本族标记,回读数。
	//   b. 原件已被别人取代(目标节点已登记 / 别的会话已接任,源端漏收了应答):一个字节不写,只回读数。2026-12-08 之前这一支
	//      回 ERROR,源端白冻到 70s 上限,再给已在目标节点的玩家补一条进场失败 tip(踢线被 gate 的来源栅栏挡掉)。
	//
	// 为什么只删本族(值形如 "数字:t" 且 t 与 ARGV[4] 逐字节相同):本次的原标记 "E:t" 与 scene_manager 回滚转写出来的
	//   "E+2:t"(后缀逐字节不变,见 go/scene_manager/internal/logic/owner_epoch.go luaRollbackPlayerPlacement)都能删到;
	//   别人的标记(后缀不同)一律不碰 —— 过期源的看门狗若无条件 DEL,会删掉现任持有者的活标记,把它那次路由失败的回滚
	//   变成 marker_gone,玩家在任何节点都没有实体。ms 恰好相同的碰撞,后果只是删了别人的标记(只伤活性)。
	// 为什么撤资格、删标记与读数在同一段脚本里(不变量 I0 机制 2):a 支"拿到有效应答 ⇒ 原件已是 R、本族标记已删、读数是
	//   这一刻的"。R 让 scene_manager 的铸造 / 回滚与目标节点的入场登记都再也不能凭本次资格动手,读到的就是终局。它**取代**了
	//   GO-2 之前"同一条不重放连接上先 DEL 后 MGET"的顺序保证;以后若拆回多条命令,**必须**同 slot 且不重放(tlsPlayerRedis
	//   的路由层:同 slot 停等,结果未知的命令绝不重放)。
	// 为什么 b 支什么都不写:原件是别人的,撤它会毁掉现任持有者。"已被取代"本身是单调事实(别人的登记已经可见,owner_epoch
	//   随之已前进,或同一实例更新世代已在同代登记),所以判定只会落到"已放行"一族(不存盘销毁)或 B4 / B5 的恢复,而恢复脚本
	//   kResumeFenceLua 要求原件仍是本次的 R,必回 0,不会解冻。本族标记也不删:回滚转写出来的标记留给玩家重登用,300s 过期。
	// 为什么不带 "#!lua"(共享前导 kFenceLuaHelpers)也不会"写失败、读成功":a 支的 HSET 无条件执行,只读副本 / MISCONF /
	//   min-replicas 不满足 / OOM 时它被拒,redis.call 抛错中止整段,客户端拿到 ERROR(B2),之前没有任何写。所以 a 支的
	//   HSET **不得**改成有条件执行。b 支只读,靠上一条的单调性兜底;踢不踢线另有 gate 的踢线来源栅栏把关。两支的写序由单测
	//   TravelOwnership.JudgeRevokesOriginalHolderBeforeReadingOwnership / JudgeLeavesASupersededQualificationUntouched 钉住。

	// 取证脚本成功之后,读数说明了什么(判定表 B4–B9)。纯判定,不依赖 hiredis / entt,单测见 cross_zone_test 的
	// TravelOwnership.*。底层类型 uint8_t 数的是结论种类数(现 7 种)。纯内存使用,不进协议、不落库。kCount 固定为最后一项。
	enum class Ownership : uint8_t
	{
		kUnchanged,        // B4:owner_epoch == 缓存值 → 解冻
		kRolledBackToSelf, // B5:回执 == 本次标记原文,且其余交叉校验全部成立 → 采纳回滚后的 epoch、解冻、强制存盘
		kReceiptAnomaly,   // B6:回执 == 本次标记原文,其余交叉校验任一不成立 → 判不清,按"标记已发出"收口
		kRollbackUnconfirmed, // B5′:回执 == 本次标记原文的待确认形态(回滚还没确认落盘)→ 不采纳,按"标记已发出"收口
		kReturnedToSelf,   // B7:epoch 变了、没有本次回执,location 却指回本节点本 zone → 不存盘销毁(沿用已放行分支)
		kMovedElsewhere,   // B8:epoch 变了,location 在别的节点 / 别的 zone / 是等待落点 → 已放行
		kLocationUnknown,  // B9:epoch 变了,location 缺失 / 解析失败 / 类型不对 → 已放行(location 已删或写坏)

		kCount
	};

	constexpr std::size_t kOwnershipCount = static_cast<std::size_t>(Ownership::kCount);

	// 只给日志用的名字,与枚举一一对应。数组长度由初始化项推导,漏加 / 多加一行都会被 static_assert 拦下。
	inline constexpr const char *kOwnershipNames[] = {
		"unchanged",
		"rolled_back_to_self",
		"receipt_anomaly",
		"rollback_unconfirmed",
		"returned_to_self",
		"moved_elsewhere",
		"location_unknown",
	};
	static_assert(std::size(kOwnershipNames) == kOwnershipCount, "kOwnershipNames 必须与 Ownership 一一对应");

	constexpr const char *OwnershipName(Ownership ownership)
	{
		const auto index = static_cast<std::size_t>(ownership);
		return index < kOwnershipCount ? kOwnershipNames[index] : "?";
	}

	// ClassifyOwnership 的输入,由 ResolveTravelOutcome 的取证回调从交接组件与脚本应答里采集。字段拆开传,单测不必链 proto。
	struct OwnershipFacts
	{
		uint64_t cachedEpoch{0};        // 发起这次取证时实体缓存的 owner_epoch(PlayerOwnerEpochComp)
		uint64_t markEpoch{0};          // 本次交接写标记用的 epoch(PlayerTravelHandoffComp.markEpoch;0 = SET 没发出去过)
		uint64_t redisEpoch{0};         // 脚本读到的 owner_epoch(脚本核过是非 0 十进制;缺键 / 为 0 在脚本里就回 ERROR,走 B2)
		bool locationParsed{false};     // location 存在且能解析
		bool locationOnSelf{false};     // location 指回本节点本 zone(与 player_team.cpp 队伍跟随同一判法)
		uint64_t locationOwnerEpoch{0}; // location 里记的 owner_epoch
		bool receiptIsMine{false};      // location.rollback_receipt 非空,且与本次标记原文 "{markEpoch}:{requestedAtMs}" 逐字节相同
		// location.rollback_receipt 与本次标记原文的待确认形态 "pending:{markEpoch}:{requestedAtMs}"
		// (player_ownership::PendingRollbackReceiptValue)逐字节相同。与 receiptIsMine 互斥。
		bool pendingReceiptIsMine{false};
	};

	// 判定顺序即优先级,每一步都只可能落向更保守的一侧:
	//   1. epoch 未变最先判,不看 location 与回执:脚本已在同一原子步骤里撤资格、删掉本族标记,"未变"同时证明此前从未放行
	//      (epoch 只升不降:铸造取 max(当前值 + 1, 墙钟毫秒),回滚是 INCR)、此后也再放不出去;原件已被取代时脚本不写,
	//      走到这里也只是去恢复,恢复脚本要求原件仍是本次的 R,必回 0,不解冻;
	//   2. location 解析不了就不看回执(回执就存在 location 里);
	//   2′. 回执是本次原文的待确认形态:scene_manager 回滚了这次交接(推路由失败或铸造没确认落盘),回滚本身还没确认落盘
	//      (zone-redis-regression-guard-20261022.md §4.3.4 两段回执)。采纳它就会拿着一个可能随切主消失的值继续持有,
	//      所以不看其余交叉校验,一律不采纳;它同样说明回滚之后再无新落点(新落点整条重写 location),收口与 B6 相同;
	//   3. 回执是本次原文时,只有"回滚之后再无任何落点"的全部交叉校验成立才采纳:markEpoch 就是缓存值、epoch 至少前进两格
	//      (本次铸造至少一格 + bump 回滚一格;墙钟地板之后铸造不再恰好 +1,zone-redis-regression-guard-20261022.md
	//      §4.3.1)、location 记的 epoch 与键一致、location 指回本节点本 zone。任一不成立即异常,不采纳。
	//      只要求「至少两格」仍然安全:回执只可能由凭本次标记原文铸造的那一次落点的 bump 回滚写出(回滚同时把标记转写成
	//      新 epoch,原文从此不在 Redis 里,不会有第二次凭它的铸造);回滚之后任何铸造或不铸造的落点都整条重写 location、
	//      不带这份回执;只改身份的同落点写保留回执,但不动 epoch。所以「回执是本次原文 + location 记的 epoch 等于键」
	//      就证明键值是那次回滚写下的;
	//   4. 其余按 location 指向分"回到本节点"与"在别处"。回执对不上时没有任何一条会走到采纳。
	constexpr Ownership ClassifyOwnership(const OwnershipFacts &facts)
	{
		if (facts.redisEpoch == facts.cachedEpoch)
		{
			return Ownership::kUnchanged;
		}
		if (!facts.locationParsed)
		{
			return Ownership::kLocationUnknown;
		}
		if (facts.pendingReceiptIsMine)
		{
			return Ownership::kRollbackUnconfirmed;
		}
		if (facts.receiptIsMine)
		{
			const bool consistent = facts.markEpoch != 0 && facts.markEpoch == facts.cachedEpoch &&
									facts.markEpoch <= UINT64_MAX - 2 && facts.redisEpoch >= facts.markEpoch + 2 &&
									facts.locationOwnerEpoch == facts.redisEpoch && facts.locationOnSelf;
			return consistent ? Ownership::kRolledBackToSelf : Ownership::kReceiptAnomaly;
		}
		return facts.locationOnSelf ? Ownership::kReturnedToSelf : Ownership::kMovedElsewhere;
	}
} // namespace travel_outcome

// EnterScene 应答的分发(PlayerLifecycleSystem::DispatchEnterSceneReply)。
//
// 为什么需要:旧的全局应答回调里没有请求上下文。只按 player_id 对应答时,传送在途期间到达的**任何**一条 EnterScene
// 应答(组队跟随 / 疏散 / 镜像自动进场 / 普通换图的迟到应答)都会被当成交接证据:证据被污染、标记被 DEL 撤回、
// 跨 zone 时还可能被误判成"已放行却没收到应答"而踢线。
//
// 契约:scene 进程内所有 EnterScene 都经统一出口发出(player_lifecycle.cpp 的 SendCorrelatedEnterScene),
// 每条都带一个非 0 的线程内单调号(EnterSceneRequest.correlation_id),scene_manager 原样回显在
// EnterSceneResponse.correlation_id。因此:
//   应答号非 0 ⇔ 它一定是本线程某一次具体发送的应答,只有号与等待者记下的号相等才归那个等待者;
//   应答号为 0 ⇔ scene_manager 没回显(旧版)。此时退回今天按 player_id 对应答的行为,不 fail-closed:
//                fail-closed 会让滚动窗口内每次交接的失败都冻满 30s 看门狗、同 zone 放行后源端冻结实体的 AOI
//                消息串到新场景的客户端(gate 栅栏只比 player_id)、看门狗无条件 DEL 误删新节点的标记、
//                exit_wins 失真 —— 换来的只是窗口期内没有今天的串号 bug(cross-zone-scene-travel.md
//                「EnterScene 应答关联号」)。
// 2026-10-17:关联号改由每次调用闭包捕获,上述回显为 0 的退路说明保留为旧模型背景。
// 生产 requestCorrelationId 恒非 0,即使旧版 SM 不回显也按捕获号精确认领。回显只作逐字段核对,非 0 且不一致即丢弃;
// 号比对仍防止迟到或已被顶替的完成认领当前等待者。requestCorrelationId 为 0 的兼容分支只剩单测与绕过统一出口的调用。
// 等待者只有两种:交接(PlayerTravelHandoffComp.enterSceneCorrelationId,0 = 交接的 EnterScene 还没发)与
// 普通换图(PlayerSceneChangeInFlightComp.correlationId)。二者按构造不共存:StartTravelHandoff 摘在途换图组件,
// 发送侧闸 IsSceneChangeBusy 挡住交接期间的普通换图。
// 疏散 / 排空改派是第三种等待者,但它没有实体(改派在实体销毁的同一个调用栈里发出),不进 Classify:由待确认表
// (relocate_confirm.h)在 DispatchEnterSceneReply / DispatchEnterSceneTransportFailure 的"实体已不在"分支按号认领。
//
// 底层类型 uint8_t 数的是去向种类数(现 7 种)。纯内存使用,不进协议、不落库。kCount 固定为最后一项。
namespace enter_scene_reply
{
	enum class Route : uint8_t
	{
		kTravelHandoff,            // 号匹配本代交接 → 交接裁决(correlated = true;GO-2 从不凭应答回显的 epoch 采纳,回显只进日志)
		kLegacyTravelHandoff,      // 旧版 SM 没回显、交接的 EnterScene 已发 → 交接裁决(correlated = false,同今天)
		kSceneChange,              // 号匹配在途换图 → 普通换图收尾(18 起同 zone 交接 / 失败回 tip / 跟随只记日志)
		kLegacySceneChange,        // 旧版 SM 没回显、有在途换图 → 普通换图收尾(同今天,§11.2 的 18 链不断)
		kSceneChangeDuringHandoff, // 交接在途时号匹配在途换图:按构造不可达。丢弃 + LOG_ERROR,不走普通换图分支
								   // (否则会在交接中给客户端补一条失败 tip)
		kUnmatched,                // 有等待者但号对不上,或交接的 EnterScene 还没发:不是它的,丢弃
		kNoWaiter,                 // 既无交接也无在途换图(路由先到后的迟到应答、未跟踪(表满)的改派 / 退出后重建的实体):no-op

		kCount
	};

	constexpr std::size_t kRouteCount = static_cast<std::size_t>(Route::kCount);

	// 只给日志用的名字,与枚举一一对应。数组长度由初始化项推导,漏加 / 多加一行都会被 static_assert 拦下。
	inline constexpr const char *kRouteNames[] = {
		"travel_handoff",
		"legacy_travel_handoff",
		"scene_change",
		"legacy_scene_change",
		"scene_change_during_handoff",
		"unmatched",
		"no_waiter",
	};
	static_assert(std::size(kRouteNames) == kRouteCount, "kRouteNames 必须与 Route 一一对应");

	constexpr const char *RouteName(Route route)
	{
		const auto index = static_cast<std::size_t>(route);
		return index < kRouteCount ? kRouteNames[index] : "?";
	}

	// 一条应答归谁。replyTag = 应答回显的号(0 = 旧版 SM 没回显);handoffTag / sceneChangeTag = 等待者记下的号。
	// 参数拆开传,单测不必构造组件。
	//   * 交接在途时只有本代交接自己的号能进交接段。handoffTag == 0(交接的 EnterScene 还没发,SET 在途或存盘在途)
	//     时任何应答都不可能是它的 —— 这也堵上了"requestedAtMs 在 SET 发出前就已置位"留下的错吃窗口;
	//   * 旧版 SM 下(replyTag == 0)退回按 player_id:有等待者就归等待者,与今天等价。
	constexpr Route Classify(uint64_t replyTag, bool handoffInFlight, uint64_t handoffTag, bool sceneChangeInFlight,
							 uint64_t sceneChangeTag)
	{
		if (handoffInFlight)
		{
			if (handoffTag != 0 && replyTag == handoffTag)
			{
				return Route::kTravelHandoff;
			}
			if (replyTag == 0)
			{
				return handoffTag != 0 ? Route::kLegacyTravelHandoff : Route::kUnmatched;
			}
			if (sceneChangeInFlight && replyTag == sceneChangeTag)
			{
				return Route::kSceneChangeDuringHandoff;
			}
			return Route::kUnmatched;
		}
		if (sceneChangeInFlight)
		{
			if (replyTag == 0)
			{
				return Route::kLegacySceneChange;
			}
			return replyTag == sceneChangeTag ? Route::kSceneChange : Route::kUnmatched;
		}
		return Route::kNoWaiter;
	}

	// 被丢弃的应答要不要计 reply_unmatched、打 INFO。只有"有等待者、号不符,并且是拒绝 / 重定向 / 发生在交接期间"
	// 的应答才是过去会被错吃的那一类;路由先到(EnterScene 3.1 已摘在途组件)之后才到、又撞上新一条换图的纯成功迟到
	// 应答是常态,计进来会让这个计数只反映换图频率,失去告警意义 —— 只打 DEBUG。
	constexpr bool IsSuspiciousUnmatched(Route route, bool handoffInFlight, bool rejected, bool hasRedirect)
	{
		if (route == Route::kSceneChangeDuringHandoff)
		{
			return true;
		}
		if (route == Route::kUnmatched)
		{
			return handoffInFlight || rejected || hasRedirect;
		}
		return false;
	}
} // namespace enter_scene_reply

class PlayerLifecycleSystem
{
public:
	static PendingEnterMap& GetPendingEnterMap();
	// 待入场条目的世代已不可能激活(RoleAdmissionSystem::Allows 不再放行:交易封存,或被 SQL 已确认、本节点却没能激活的
	// 更新世代取代)时,等真实载入与 A2′ 应答都结束再清掉,不触发新载入。封存的只清(冻结的角色不发释放凭证);
	// 被取代的按载入放弃收尾:推 kEnterSceneFailed、擦预登记映射(scene-enter-chain-residuals.md §16)。载入放弃不补写标记
	// (M7 已退役,见 exit_release_mark.h A2′ 一节)。
	// 没有条目或已清掉回 true;条目仍可激活、或还有在途步骤回 false。只在 scene 逻辑线程调用(RoleAdmissionSystem::Tick)。
	static bool DrainInadmissiblePendingEntry(Guid playerId);
	// 给被拒入场请求自己的会话推 kEnterSceneFailed。gateInstanceId 是请求出自的 gate 进程(PlayerEnterContext::gateInstanceId):
	// 非空时只推给那个进程,同号会话落在另一个进程上(同一 node_id 的新 gate)时不推,免得把 3023 推给新进程上的活玩家。
	static void RejectRoleAdmission(Guid playerId, SessionId sessionId, const std::string& gateInstanceId);
	static void FreezeRoleForTrade(Guid playerId);
	// 本节点更新世代 supersedingGeneration 的入场在 SQL 确认之后没能激活,更早世代的实体资格已被取代:绑着会话就先推进场失败
	// 再踢,随后按 ExitCause::kAdmissionSuperseded 走完整退出链(强制存盘、A1′ 判标记)。实体已按这个或更新的世代复用过、
	// 或本节点没有实体时什么都不做。由 RoleAdmissionSystem 在栅栏登记阶段被拒时调用(scene-enter-chain-residuals.md §16)。
	static void RetireSupersededHolder(Guid playerId, uint64_t supersedingGeneration);

	static void HandlePlayerAsyncLoaded(Guid player_id, const PlayerAllData& message);
	static void HandlePlayerAsyncLoadFailed(Guid player_id, PlayerLoadFailureReason reason);
	static void HandlePlayerAsyncSaved(Guid player_id, PlayerAllData& message);

	// 存盘被写权行拒绝(STALE_OWNER / NOT_HOLDER / UNCLAIMED):本节点缓存的 epoch 已不是当前值,
	// 说明 scene_manager 已把该玩家改派给别的节点 —— 我已被废黜。
	//
	// 处理是终态的:计数 stale_owner_write_rejected、LOG_ERROR,然后销毁本地实体、清
	// playerList / session 映射。**不再存盘、不发 relocate**:再存只会再被拒,改派也走
	// EnterScene、会拿着旧 epoch 撞门。被拒的值与实体当前缓存不等时先用当前 epoch 重存一次。
	static void HandlePlayerSaveRejected(Guid player_id, const std::string& redisKey, const std::string& rejectedEpoch);

	// 存档的世代比这个进程新(SCHEMA_REGRESSED,docs/design/mixed-version-persist-field-protection.md):这份数据被判为
	// 截断过,一行都没动,也不会有落地回调。按实体状态分派:
	//   退出中(UnregisterPlayer)        → DestroyDeposedPlayer 不存盘收尾(否则退出永远等不到落地回调);
	//   交接中且标记未发(requestedAtMs=0) → AbortTravelHandoff 解冻回 tip(SET 还没发,解冻安全);
	//   其余                            → 保留实体、打 ERROR、本次不落盘;之后每次存盘仍会被比较、仍会被拒。
	// 计数 regression_rejected。
	static void HandlePlayerSaveSchemaRejected(Guid player_id, const std::string& redisKey, const std::string& guardExpected);

	// ── 入场(PlayerEnterGameNode)与入场会话栅栏(enter_fence.h;scene-enter-session-fence.md §5)──

	// HandleEnterGameNode 的结果。只有 kLoadRequired 要调用方发起认领(RequestPlayerLoad)。
	enum class EnterGameNodeOutcome : uint8_t
	{
		kRejected,        // 栅栏拒绝:什么都没碰,已给请求自己的会话推 kEnterSceneFailed(会话有效时)
		kEnteredExisting, // 复用本节点上的实体,已走完 EnterScene(同一个客户端)
		kLoadRequired,    // 已预登记会话、写好待入场上下文,调用方接着发认领。载入还发起了 A2′;换了客户端复用实体的,
		                  // 认领的结论由 HandlePlayerStoreClaimed 完成入场(player-save-direct-commit.md §9 第 13 条)

		kCount
	};

	// 进场路由把玩家派到本节点(SceneHandler::PlayerEnterGameNode 的守护段只组上下文、调本函数)。顺序(设计 §5.3):
	//   0. 栅栏(只读):enter_fence::DecideAll(实体, 待入场, 改派条目)。拒 → 计数、WARN、推 tip、返回 kRejected;
	//   1. ReconcileRelocateOnReentry;2. 摘旧会话(只摘属于本玩家的映射);3. 交接 / 废黜两道 owner_epoch 判定;
	//   4. 实体在:同一个客户端 → EnterScene → kEnteredExisting;换了客户端 → 先把这次的登记(世代、交接资格)装到实体上,
	//      再照第 5 步登记、不发 A2′ → kLoadRequired,复用之前先认领(player-save-direct-commit.md §9 第 13 条);
	//   5. 预登记会话、覆盖待入场上下文(同一会话合并,§5.5);
	//   6. BeginFenceConfirm → kLoadRequired。
	// 只在 scene 逻辑线程上调用。
	static EnterGameNodeOutcome HandleEnterGameNode(Guid playerId, PlayerEnterContext ctx);

	// 只读:按本节点此刻的三处当前身份(实体 / 待入场 / 改派待确认条目)判一个入场请求,不计数、不打日志、不改任何状态。
	// 入口(角色登记前的预检与 HandleEnterGameNode 第 0 步)、UpdateSessionDetail(代次按 0 传)与单测共用。
	// gateInstanceId 是请求出自的 gate 进程(入站连接的握手身份),空 = 未知、按会话号认(enter_fence::SameGateInstance)。
	static enter_fence::Verdict JudgeEnter(Guid playerId, SessionId sessionId, uint64_t loginGeneration,
										   std::string_view gateInstanceId);

	// gate 转来的客户端消息(含 gate 断线代发的 ExitGame)是否出自另一个 gate 进程上的同号会话(scene-enter-chain-residuals.md
	// §14):玩家当前的会话(有实体看 PlayerLoginIdentityComp,载入在途看待入场上下文;换了客户端的复用等认领时两处都有,
	// 先看待入场上下文)与消息会话号相同,而两边的 gate 实例都已知且不同。是 = 同一 node_id 上老 gate 进程的旧连接
	// (老进程还没关停、新进程已发出同号),调用方不派发、不擦映射、不取消载入。
	// 会话号不同返回 false,留给调用方既有的陈旧会话守卫。只读、不计数。
	static bool IsStaleGateInstance(Guid playerId, SessionId sessionId, std::string_view gateInstanceId);

	// 这条会话换了客户端来复用本节点上的实体,复用之前的认领还没有结论(HandleEnterGameNode 第 4 步)。SceneHandler 按
	// 「载入中」处理这条会话的消息:ExitGame 擦预登记(取消这次入场),其余稍后重投;不能按陈旧会话擦掉它的映射。只读。
	static bool IsReuseEntryPendingForSession(Guid playerId, SessionId sessionId);

	// 换了客户端来复用本节点上的实体,复用之前的认领还没有结论(HandleEnterGameNode 第 4 步)。实体与待入场条目只在这个窗口里并存:
	// 别的入场在实体在时不登记待入场条目,载入只在擦掉条目之后才建实体。窗口里实体的存盘被拒、退出收尾都留给认领的结论;
	// 换图、交接不起(IsSceneChangeBusy);备战回故障码(PlayerBattleSystem::PrepareBattle:他正在重新登录,不是他不在)。只读。
	static bool IsReuseClaimPending(Guid playerId);

	// 只在 SessionMap[sessionId] 此刻映射到 playerId 时才擦,返回是否擦了(设计 §5.6)。gate 以同一 node_id 重启后
	// 会话序号从头发,同号会话可能已属于别的玩家;按自己快照里的旧号无条件擦,擦掉的是别人的在线映射。
	// SessionMap 的擦除点(RemovePlayerSession、EnterScene 换会话、覆盖待入场上下文、三条载入放弃路径)一律走它。
	static bool EraseSessionMappingIfOwned(SessionId sessionId, Guid playerId);

	// 把一次已放行的绑定写进实体的 PlayerLoginIdentityComp:会话有效才记会话号与 gate 实例,代次取 max。实例只在换了会话或
	// 带来了已知实例时改:同一会话的托管落点等不带实例的入场不把已知实例抹成未知。只由 EnterScene 第 1 步与
	// SceneHandler::UpdateSessionDetail 调用。非 per-tick 路径,内部用 get_or_emplace。
	static void RecordLoginIdentity(entt::entity player, SessionId sessionId, uint64_t loginGeneration,
									std::string_view gateInstanceId);

	// ctx.homeZoneId / ctx.ownerEpoch 非 0 时更新实体上的归属组件(重连 / 顶号复用实体的路径
	// 靠这里拿到 Go 给的当前 epoch;首登路径 InitPlayerFromAllData 先挂零值组件再经这里赋值)。
	// 最前面按实体自己的登录身份复核一次入场栅栏(设计 §5.4),拒绝时什么都不碰、计 bind_rejected。
	// 只有真实入场及后置处理完成才返回 true;纯预检拒绝不改会话、归属或取消退出。
	// stillOwnsEntry 可选:失败后是否仍由本次请求持有实体,供新建入口决定能否撤销实体。
	[[nodiscard]] static bool EnterScene(entt::entity player, const PlayerEnterContext& ctx, bool* stillOwnsEntry = nullptr);
	static void HandleBindPlayerToGateOK(entt::entity player);
	static void RemovePlayerSession(Guid player_id);
	static void RemovePlayerSession(entt::entity player);
	static void RemovePlayerSessionSilently(Guid playerId);
	static void DestroyPlayer(Guid player_id);

	// 推进退出流程:挂 UnregisterPlayer + PlayerExitIntentComp(抄下退出那一刻的会话与原因)→ 摘场景 →
	// 存盘;落地后由 HandlePlayerAsyncSaved 的退出分支比对收敛再销毁(§12.6.3 第一步)。
	// cause 决定收尾时写不写断线释放标记(A1′,见 exit_release_mark.h);默认 kUnspecified = 来源不明 = 不写。已在退出中时不重挂,
	// 按 player_exit::MergeExitCause 合并原因后返回。
	static void HandleExitGameNode(entt::entity player, ExitCause cause = ExitCause::kUnspecified);

	// 退出即冻结运动学:把 Velocity 清零(只改已有组件,不 emplace)。HandleExitGameNode 在
	// 第一次存盘之前调用。不清的话 MovementSystem 会继续积分退出中实体的 Transform(它不排除 UnregisterPlayer,
	// 摘掉 SceneEntityComp 后导航夹持也失效),退出存盘的收敛比对每轮都判不一致。重连后客户端会重新上报速度。
	// 公开只为单测能直接验证;业务代码不要在退出流程之外调用。唯一的例外是断线保留(HandleClientConnectionLost):
	// 掉线的角色要停在原地,效果与退出时停步完全相同。
	// 停步的实现是 MovementSystem::HaltMotion(同时给旁人补一条停步);退出链之外要停步的地方直接调它。
	static void StopMotionForExit(entt::entity player);

	// 重连取消退出(EnterScene 第 0 步):UnregisterPlayer 与 PlayerExitIntentComp 成对摘掉
	// (player_exit_intent.h 的成对约定)。两者都不在时 no-op。公开只为单测能直接验证成对摘除。
	static void CancelExitOnReconnect(entt::entity player);

	// 客户端连接意外断开(gate 代发 ExitGame,reason = EXIT_GAME_REASON_DISCONNECTED)的唯一入口
	// (docs/design/player-connection-lost-hold.md,常量与判定见 connection_lost_hold.h)。按 connection_lost_hold::Decide 处置:
	//   kHold        → 停步(StopMotionForExit)、挂 PlayerConnectionLostComp、请求一次关键进度存盘、确保到期扫描已挂上;
	//                  角色仍在场景与 AOI 里,窗口内新会话进场由 EnterScene 接回;
	//   kKeepHolding → 同一次断线的重复通知,什么都不做(窗口不延长);
	//   kExitNow     → HandleExitGameNode(kClientDisconnect),与加保留之前的断线处理相同。
	static void HandleClientConnectionLost(entt::entity player);

	// 断线保留到期扫描:保留满 connection_lost_hold::kHoldWindow 还没被接回的,按客户端断线退出。先收集、后处置
	// (退出会改 registry)。由 1s 定时器(player_lifecycle.cpp 的 EnsureConnectionLostHoldTimer,第一次保留时挂上)
	// 与单测调用,now 显式传入(单调时钟,AGENTS §11.2 显式依赖)。不是 per-tick 路径:平时只有断线未归的几个实体。
	static void ExpireConnectionLostHolds(connection_lost_hold::Clock::time_point now);

	// EnterScene 第 0 步:新的一次登录接回断线保留中的角色时摘掉 PlayerConnectionLostComp(判据 connection_lost_hold::IsResumedBy:
	// 会话号与断开时不同,或号相同而登录代次更大)。不在保留中、或进场不是新的一次登录时 no-op。公开只为单测能直接验证。
	static void ResumeConnectionLostHold(entt::entity player, SessionId incomingSessionId, uint64_t incomingLoginGeneration);

	// ── 离线托管的角色换场景(docs/design/player-connection-lost-hold.md §4.2)──

	// 断开的那次登录:离线托管中的角色在托管落点请求里、在目标节点上用的登录身份。
	struct HostedIdentity
	{
		SessionId sessionId{kInvalidSessionId};
		uint64_t loginGeneration{0};
	};

	// 离线托管中(断线保留 + 挂机月卡确认有效且离到期还远,connection_lost_hold::IsHosting,不在退出中)时返回断开那次登录的
	// 身份,否则空。服务器替没有客户端的角色换场景(组队跟随、跟随发起的跨节点交接的重发)只认它;没有登录代次的
	// 旧实体也返回空(scene_manager 与角色登记都要求非 0)。只读。
	static std::optional<HostedIdentity> OfflineHostedIdentity(entt::entity player);

	// 托管落点事件的字段(proto/common/event/player_placement_event.proto PlayerHostedPlacementEvent 一一对应)。
	// 节点层 handler 把事件抄成它再调下面的入口,scene 库不依赖事件的生成头,单测也直接构造它。
	struct HostedPlacement
	{
		Guid playerId{kInvalidGuid};
		uint64_t sceneId{0};
		uint32_t homeZoneId{0};
		uint64_t ownerEpoch{0};
		SessionId sessionId{kInvalidSessionId};
		uint64_t loginGeneration{0};
		uint64_t ownerRevision{0};
		// 断开的那次登录所在的 gate 进程(location 为它记下的实例);空 = 未知,不算字段不全。
		std::string gateInstanceId;
	};

	// 托管落点入口(PlayerPlacementEventHandler 的守护段只委托到这里)。字段不全(任一身份 / 归属字段为 0)的整条丢弃并打
	// ERROR;否则组一份 hostedPlacement 上下文交给 RoleAdmissionSystem::RequestEnter —— 与 gate 路由的
	// SceneHandler::PlayerEnterGameNode 同一条入场链:角色登记 → 交接栅栏 → HandleEnterGameNode(入场会话栅栏、
	// 复用本节点上的实体换场景,或认领载入)→ EnterScene(不绑会话、入场后重建断线托管)。
	// 重复 / 迟到的事件由入场会话栅栏(登录代次)与角色登记的在途比对挡住,已在目标场景时幂等。只在 scene 逻辑线程上调用。
	// 到达时本节点没有这名玩家的实体(跨节点搬来)就先登记一条看护(hosted_placement_retry.h,player-connection-lost-hold.md §4.4):
	// 这一次入场链没建出实体时,由 SweepHostedPlacementRetries 核实落点仍指着本节点后,用同一条落点有限次重试。
	static void HandleHostedPlacement(const HostedPlacement& placement);

	// HandleHostedPlacement 组的上下文(纯函数,单测直接验):hostedPlacement 置位、会话号与代次取断开的那次登录、
	// enter_gs_type 为 0(不是一次登录)。字段不全时为空。
	static std::optional<PlayerEnterContext> HostedPlacementContext(const HostedPlacement& placement);

	// 推进托管落点的看护(hosted_placement_retry.h 的契约):本节点已有实体的结清;入场链结束而没建出实体的进退避;
	// 退避到点的先读权威落点(只读脚本),读数仍指着这条落点才用同一条落点再走一遍入场链;用尽次数或超出总预算就放弃。
	// 节点疏散中、计划排空中、持久任务已停时不读、不重试。由 RedisSystem 的 1s 定时器驱动(与改派待确认表同一个节拍),
	// now 显式传入(单调时钟,单测注入)。表空时直接返回。只在 scene 逻辑线程上调。
	static void SweepHostedPlacementRetries(hosted_placement_retry::Clock::time_point now);

	// 看护表里还有多少条(排障日志与单测用;不进任何停机谓词:节点要走时本来就不再重试)。
	static std::size_t HostedPlacementRetriesPending();

	// 只读:取某个玩家当前看护的副本,没有则为空。只供单测与排障(先例:PeekRelocateConfirm),业务代码不要依赖它。
	static std::optional<hosted_placement_retry::Watch> PeekHostedPlacementRetry(Guid playerId);

	// 进场路由命中本节点上的旧实体(退出中的,或不在交接中的活实体)、且 owner_epoch 显示中间有别的持有者
	// (player_exit::IsDeposedOnReentry)时,按"被废黜"不存盘销毁它并返回 true,调用方随后从盘上重载。
	// 其余情况返回 false、什么都不做(照常复用实体)。只由 HandleEnterGameNode 调用,
	// 排在 DiscardStaleHandoffEntity 之后(交接已发起的实体由它先处理,任何更新的 epoch 都丢弃)。
	static bool DiscardDeposedEntityOnReentry(entt::entity player, uint64_t incomingOwnerEpoch);

	// ── A2′:新载入建实体之前核对本轮登记的交接资格(§12.6.3 第三步,M2 / M10;M7 放弃补写 2026-12-07 退役)──
	// HandleEnterGameNode 的新载入分支在登记待入场上下文之后、调用方发 AsyncLoad 之前调用。
	// 本生命周期还没针对 ctx.ownerEpoch == N 发过时,在 zone Redis 上发一段只读核对的原子 Lua
	// (handoff_sql_barrier::kConfirmFenceLua):owner_epoch 仍是 N、且交接资格仍是本轮登记的原 H 才回 0,否则回 -1;
	// 不删任何键 —— 继承来的标记已由入场登记(kRegisterFenceLua)原子删掉。只有 0 算核对通过,别的整数按未确认重发
	// (exit_release_mark::ClassifyFenceConfirmReply)。
	// 结果决定 HandlePlayerAsyncLoaded 的闸门(exit_release_mark::DecideFenceConfirmGate):已确认 → 建实体;
	// 在途 / 等重发 → 暂存载入结果;-1 / 重发耗尽 → 立即拒建实体、回 kEnterSceneFailed、擦掉预登记会话。
	// owner_epoch 为 0 的路由在角色登记就被拒(RoleAdmissionSystem::RequestEnter),走不到这里。待入场条目不存在时 no-op。
	static void BeginFenceConfirm(Guid playerId);

	// 有上限地重发失败的 A2′,并对超过截止时刻的(失败或在途)拒建实体。由 RedisSystem 的 1s 定时器驱动,只重发退避已到
	// (now >= 条目的 nextRetryAt)的。Redis 重连成功时不提前补发:负责人 2026-11-05 定「重连成功不做业务逻辑」
	// (docs/design/infra-reconnect-overview.md R14),原来区分重连回调的 reconnected 参数(重连时忽略退避)已删。
	// now 显式传入(单调时钟,AGENTS §11.2;单测注入合成时刻)。待入场表为空时零开销。
	static void RetryFenceConfirms(exit_release_mark::Clock::time_point now);

	// 已发出、应答未到的断线释放标记条件写数(A1′、改派踢线前的凭证补写、会话结束释放的凭证补写,R6)。计入停机 drain 谓词
	// (main.cpp 的 drained 条件)与 IsEmergencyRelocateDrained,受 Node drain 看门狗约束。
	static std::size_t ExitReleaseMarksInFlight();

	// 本节点身份当前是否确认有效(M3)的只读探针,由节点入口(nodes/scene/main.cpp)注入:scene 库不直接依赖
	// Node(单测宿主没有 Node,链进 node.cpp 会拖进整条 gRPC / etcd 依赖)。未注入 / 传空 = 身份不确认,
	// A1′ 一律不写(fail-closed)。探针只在 scene 逻辑线程上调用。
	// 每次调用(含传空)都把下面「身份不确认期间补存 / 续租」的节奏清零:新的探针从第 0 槽、未进入补存算起。
	static void SetNodeIdentityProbe(std::function<bool()> probe);

	// 身份不确认期间补存,每秒调一次(推导见 player_lifecycle.cpp kIdentityAtRiskSaveIntervalSec 上方的注释)。探针已注入、身份不确认、有在线
	// 玩家时,只给「玩家号 % 5 == 本秒的槽」的那批可改玩家(IsPlayerMutable)调 SavePlayer,每名玩家 5 秒一次;
	// 身份确认或没注入探针时什么都不做。由 SetNodeIdentityProbe 挂上的 1 秒定时器与单测调用,只在 scene 逻辑线程上。
	static void RunIdentityAtRiskSaves();

	// 身份不确认期间续持有者存活租约,每秒调一次(推导见 player_lifecycle.cpp kHolderLeaseRenewIntervalSec 上方的注释)。
	// 前提与 RunIdentityAtRiskSaves 相同;成立时给「玩家号 % 3 == 本秒的槽」的那批玩家各发一条
	// SET player:{id}:holder_lease <本进程实例号> PX 15000,每名玩家 3 秒一次。内存里有实体的玩家都续,不看可不可改。
	// scene_manager 判死接管之前读这个键,还在就不接管。由同一个 1 秒定时器与单测调用,只在 scene 逻辑线程上。
	static void RenewHolderLeasesAtRisk();

	// 续租命令的发送注入点。生产恒为空:走 tlsPlayerRedis。返回 false 表示没发出去。
	// 单测宿主没有玩家域 Redis,注入后可以看到每一条续期;传空恢复生产路径。
	using HolderLeaseSender = std::function<bool(Guid playerId, const std::string &instance)>;
	static void SetHolderLeaseSenderForTest(HolderLeaseSender sender);

	// 认领被拒(STALE_OWNER / NOT_HOLDER)时上报写权行代次的发送注入点(HandlePlayerStoreClaimed,
	// player_ownership::kRecordStoreObservedOwnerEpochLua)。生产恒为空:走 tlsPlayerRedis。
	// 单测宿主没有玩家域 Redis,注入后可以看到每一次上报;传空恢复生产路径。
	using StoreObservedOwnerEpochSender = std::function<void(Guid playerId, uint64_t rowOwnerEpoch)>;
	static void SetStoreObservedOwnerEpochSenderForTest(StoreObservedOwnerEpochSender sender);

	// 离线托管角色的在场心跳与托管归位信息(契约见 hosted_presence.h,设计 player-connection-lost-hold.md §4.5)。
	// 由 RedisSystem 的 1 秒节拍调用,只在 scene 逻辑线程上;nowUnixSec 是墙钟 Unix 秒(与月卡到期时刻同一口径)。
	// 本节点对其负责的托管角色(托管着、带托管改派票据退出中、托管改派待确认、托管落点看护)里,到了自己那一秒的各续一次心跳;
	// 托管着的那些顺带重写归位信息。同一名玩家一秒内至多一条。
	static void RefreshHostedPresence(uint64_t nowUnixSec);

	// 一条心跳写:returnRecord 为空 = 只续心跳。
	struct HostedPresenceWrite
	{
		Guid playerId{kInvalidGuid};
		std::string returnRecord;
		uint64_t returnTtlSec{0};
	};
	// 心跳的发送注入点。生产恒为空:走 tlsPlayerRedis。返回 false 表示没发出去(单测宿主没有玩家域 Redis,注入后看得到每一条)。
	using HostedPresenceSender = std::function<bool(const HostedPresenceWrite &write)>;
	static void SetHostedPresenceSenderForTest(HostedPresenceSender sender);

	// 只读查询有效玩家实体是否带有 PlayerFrozenComp。该标记用于同 zone / 跨 zone 的归属交接，
	// 也用于角色交易封存；业务修改必须保护已冻结的交接或交易原件，不能继续制造分叉。
	// 这里只查询这一种冻结标记，不涵盖 InBattleComp、UnregisterPlayer 等其他不可写原因，
	// 不等价于 IsPlayerMutable 的取反。player_migrate 旧搬数据链已按 cross-zone-scene-travel.md CZ-1 下线。
	//
	// 不变量 I3(Battle 结算闸 player_battle.cpp IsSettlementApplicable 依赖它,签名与语义不改):对不在退出中的实体,
	// 本函数为 false 的任何时刻,本节点一定仍是属主。能摘掉 PlayerFrozenComp 又保留实体的出口只有三类
	// (cross-zone-scene-travel.md §12.8 第十节):
	//   A1  本次交接没写出任何标记(SET 未发出 / 确定没写)—— 换手门只凭 epoch 等于观察值的标记放行,E 代标记只有本节点能写;
	//   B4  取证脚本原子删掉本族标记后读到 epoch == 缓存值 —— 此前没放行、此后放不出去;
	//   B5  同一脚本读到本次标记原文的回滚回执,且 epoch == 标记 epoch + 2 == location.owner_epoch、location 指回本节点本 zone
	//       —— 采纳回滚后的 epoch 与解冻在同一回调里完成。
	// 其余摘冻结的路径(DestroyDeposedPlayer、ConcludeHandoffAfterMarkSent、存盘被 CAS 拒、B7–B11)都同时销毁实体;
	// "退出优先"只作用于带 UnregisterPlayer 的实体,战斗侧把它视同离线。新增任何解冻路径都必须重过这条论证。
	static bool IsPlayerFrozen(entt::entity player);

	// 场景循环只读可写性入口；实体不存在或缺归属资格均拒绝，不创建组件。
	// 复用 player_mutability 唯一判据，使低层模块无需包含场景内部组件头。
	static bool IsPlayerMutable(entt::entity player);

	static entt::entity InitPlayerFromAllData(const PlayerAllData& playerAllData, const PlayerEnterContext& ctx);

	// 返回 true 表示"确实排入了一次提交,稍后会有 HandlePlayerAsyncSaved 回调";
	// 返回 false 只表示本次没有排入写入,包括已落盘相等、交接已发起以及校验拒绝。
	// 本接口保留资产/结算的 bool 函数指针契约;false 不能作为销毁实体或交接的成功凭据。
	// 生命周期内部通过 SavePlayerImpl 的 SaveResult 区分这些结果。
	//
	// 直接提交 player_store,落点用认领时返回的那个,写权在 go/db 的提交事务里判定(player-save-direct-commit.md §4)。
	static bool SavePlayer(entt::entity player);
	// 资产重查要求这一笔真的提交，必须重投当前整份载荷，不能被快照相等跳过。
	static bool SavePlayerForAssetCommit(entt::entity player);
	// 定时存盘(RedisSystem 的周期回调)专用。和 SavePlayer 相同,只多一条:只有只顺带的行(LOCATION)有变化时
	// 推迟这一笔,位置随下一笔有别的行要写的存盘、最终存盘或兜底一起写(player-save-direct-commit.md §1.1)。
	// 别的入口(资产、关键进度、下线、交接、停机)要的都是落盘,一律用 SavePlayer / SavePlayerImpl,不推迟。
	static bool SavePlayerPeriodic(entt::entity player);

	// 关键进度存盘(docs/design/player-data-tidb-scaling-plan.md §4):等级、任务这类玩家投入了时间的变化不等定时存盘。
	// 存盘不在调用方的栈上发生,调用方可能正处在一连串状态变化的中间(完成任务 → 自动领奖 → 接下一环)。
	// 每名玩家 1 秒内最多触发一次,窗口内的多次变化合并成到期时的一次;没有变化就不写。reason 只进 DEBUG 日志。
	static void RequestKeyProgressSave(entt::entity player, const char* reason);

	// 本线程的存盘状态机。第一次取用时按生产接线创建。
	static PlayerStoreClient& PlayerStore();

	// 这名玩家还有未落定的存盘(在途或排队)。
	static bool IsPlayerSaveUnsettled(Guid playerId);

	// 写权行此刻可能是本实例写下的 released=1(PlayerStoreClient::MayBeMarkedReleased)。本线程还没建存盘状态机时为假,
	// 也不顺手建它:按生产接线建会打开审计发件箱、挂上资产变动钩子。资产通道据它不应用新操作(player-save-direct-commit.md §9 第 9 条第三款)。
	static bool MayPlayerStoreBeMarkedReleased(Guid playerId);

	// 发起载入:从 TiDB 认领写权并读存档。结果走 HandlePlayerAsyncLoaded / HandlePlayerAsyncLoadFailed。
	static void RequestPlayerLoad(Guid playerId);
	// 这名玩家的载入还没有结果。
	static bool HasPendingPlayerLoad(Guid playerId);
	// 认领结束(PlayerStoreClient 的回调)。CLAIMED:把片段拼回 PlayerAllData、填回元数据,走 HandlePlayerAsyncLoaded;
	// 其余和没有结论:走 HandlePlayerAsyncLoadFailed(回 tip、清待入场条目)。
	// 实体在是换了客户端的复用(HandleEnterGameNode 第 4 步):CLAIMED 由 CompleteReuseAfterClaim 完成入场;被拒的实体已被废黜,
	// 不存盘销毁,玩家重登从库里载入。结果未知的认领在实体在时一直重试到有结论(PlayerStoreClient::Options::claimOutcomeRequired);
	// 没有可用的结果(行坏了、组不出请求)时实体的内存与代次保持原样,ResaveAfterAbandonedReuse 补存一笔定去留。
	static void HandlePlayerStoreClaimed(Guid playerId, const playerstore::LoadAndClaimResponse* response);

	// 停机拆除前留证据:存盘还没有明确结果的玩家,他们最后一次提交之后的进度随进程丢失。旧路径上是空操作。
	static void LogUnsettledPlayerStoreSaves();

	// ── 归属交接:源端释放链(CZ-5)──────────────────────────────────────────────
	// 跨 zone 传送与同 zone 跨节点换图共用同一条链,区别只有目标 zone 是不是本 zone。

	// scene_manager.EnterScene 的"暂拒"码:玩家已有位置记录、这次要换到别的节点,但源 scene 还没为
	// 当前归属代际写出落盘标记。对普通换图来说它不是错误,而是"请先存盘并出示标记再来" ——
	// HandleSceneChangeEnterSceneReply 据此起同 zone 交接。
	// 数值手抄自 go/scene_manager/internal/constants/errors.go 的 ErrHandoffPending:它走的是
	// scene_manager 自己的 error_code 轴(不是 tip 轴),Go 与 C++ 之间没有共享的生成物,
	// 改那边必须同步这里。全 C++ 只此一处定义,别处一律引用它,不许再写字面量 18。
	static constexpr uint32_t kSmErrHandoffPending = 18;

	// scene_manager.EnterScene 的另外七个拒绝码,只供下面的 SmRejectedBeforeAnyPlacementWrite 使用。与
	// kSmErrHandoffPending 同一条纪律:数值手抄自 go/scene_manager/internal/constants/errors.go(依次是 ErrNoAvailableNode /
	// ErrInvalidNodeID / ErrInvalidGateID / ErrRedis / ErrSceneReentryBarrier / ErrHomeZoneUnavailable /
	// ErrPlacementSessionSuperseded),
	// 走的是 scene_manager 自己的 error_code 轴、两边没有共享的生成物,改那边必须同步这里;全 C++ 只此一处定义,
	// 别处一律引用具名常量,不许再写字面量。
	static constexpr uint32_t kSmErrNoAvailableNode = 1;
	static constexpr uint32_t kSmErrInvalidNodeID = 4;
	static constexpr uint32_t kSmErrInvalidGateID = 5;
	static constexpr uint32_t kSmErrRedis = 8;
	static constexpr uint32_t kSmErrSceneReentryBarrier = 17;
	static constexpr uint32_t kSmErrHomeZoneUnavailable = 20;
	// 落点会话身份已被更新的登录取代(stale 或 conflict),scene_manager 一个字节都没改;陈旧请求方不应以同一会话重试
	// (docs/design/scene-enter-chain-residuals.md §5.2 ⑤)。交接收到它走 ResolveTravelOutcome(kFailed),与其余非 0 码相同。
	static constexpr uint32_t kSmErrPlacementSessionSuperseded = 25;
	// 玩家主动选线(EnterSceneRequest.client_channel_pick=true)的三个业务拒绝,别的 EnterScene 永远收不到
	// (docs/design/world-channel-switch.md §4.4;依次是 ErrChannelUnavailable / ErrChannelFull / ErrChannelSwitchCooldown)。
	// 只供下面的 SceneChangeRejectionTip 翻成能说明原因的 tip。
	static constexpr uint32_t kSmErrChannelUnavailable = 22;
	static constexpr uint32_t kSmErrChannelFull = 23;
	static constexpr uint32_t kSmErrChannelSwitchCooldown = 24;

	// scene_manager 拒绝了玩家自己发起的换图时,推给他的 tip 码。主动选线的三个业务拒绝各有自己的码,玩家看得到是满了、
	// 线不可用还是冷却中;其余拒绝玩家做不了什么,统一是 kEnterSceneFailed。
	// 新增一个码时,客户端的 SceneChannelClient.IsSwitchFailureTip 必须同批认它,否则客户端会等满 75 秒。
	static uint32_t SceneChangeRejectionTip(uint32_t smErrorCode);

	// scene_manager 以 smErrorCode 拒绝了一条 EnterScene 时,这次拒绝是否**一定**发生在该请求的任何落点写之前。
	// 只经 SmReplyProvesNoPlacementWrite 使用(与应答里 scene_manager 自己的声明一起判),不单独当凭据:单凭码推断出处要靠
	// 人工维护,scene_manager 以后在落点写之后也回一个白名单里的码时这里不会知道(scene-enter-chain-residuals.md §15)。
	// 判据:该码在 go/scene_manager/internal/logic/enterscenelogic.go(含 home_zone.go)里的**每一个**出处都早于本请求的
	//   落点写(铸造 owner_epoch / CAS 写 location)。同节点的 owner_epoch 补种只是把丢失的键按 location 记的值 SETNX 回去,
	//   不改变玩家在哪,不算落点写。18 的两个出处都满足:换手门只读;落点 Lua 发现标记已不是预检那一份时什么都不改。
	//   25 的唯一出处是落点会话身份判定 decidePlacementIdentity,它排在一切预占、补种、落点写与路由之前
	//   (Go 侧 errors.go 的注释写明「只许在任何落点写之前返回」)。
	// 被排除的码(一律 false),各有一个"落点可能已写"的出处:
	//   7  ErrKafkaRoute        既可能是 Kafka writer 为空的前置拒绝,也可能出在落点已写之后的推路由失败 —— 回滚成没成都回 7,
	//                           回滚没成(所凭标记已被目标节点删掉)等于已放行到别处;
	//   19 ErrOwnerEpochConflict 既可能是同节点补种冲突(没写),也可能是不凭标记的铸造被重发、首发其实已写;
	//   3  ErrUpdateLocation    既可能是预占人数失败,也可能是落点写入报错而结果未知;
	//   0 与其余未知码:不是拒绝,或没核过出处。
	// **scene_manager 新增或挪动拒绝点时必须复核这张表**;拿不准的码不要加进来 —— 漏加只会少踢(结清为
	// gave_up_unverified),多加会在读不到 Redis 时踢掉一条可能已合法改绑到别处的会话。
	// 放在这里而不是 relocate_confirm.h:那是不依赖本头的纯头,引用不了上面这些常量。
	static constexpr bool SmRejectedBeforeAnyPlacementWrite(uint32_t smErrorCode)
	{
		switch (smErrorCode)
		{
		case kSmErrNoAvailableNode:
		case kSmErrInvalidNodeID:
		case kSmErrInvalidGateID:
		case kSmErrRedis:
		case kSmErrSceneReentryBarrier:
		case kSmErrHandoffPending:
		case kSmErrHomeZoneUnavailable:
		case kSmErrPlacementSessionSuperseded:
			return true;
		default:
			return false;
		}
	}

	// 一条被认领的改派拒绝应答能否证明:拒绝发生在本请求任何落点写与路由推送之前。两条都要:
	//   1. scene_manager 在应答里明说了(EnterSceneResponse.rejected_before_placement_or_route,按本次执行的路径置位,
	//      不按码推断)—— 以后有人在落点写之后也回一个白名单里的码,声明照样是 false,不会盲踢;
	//   2. 拒绝码在上面核过出处的白名单里 —— 声明只管"本次执行",白名单里的码另外核过(19 / 7 / 3 这类不收)。
	// 旧版 scene_manager 不填 1,一律 false:读不到 Redis 时不盲踢、托管改派不重发,只伤活性(结清为 gave_up_unverified)。
	// 用途:relocate_confirm::ShouldKickUnverified 的 rejectedBeforeAnyPlacementWrite 入参,以及下面的托管重发判定。
	// 读得到 Redis 时踢不踢只看读数,与本函数无关。
	static constexpr bool SmReplyProvesNoPlacementWrite(uint32_t smErrorCode, bool replyRejectedBeforePlacementOrRoute)
	{
		return replyRejectedBeforePlacementOrRoute && SmRejectedBeforeAnyPlacementWrite(smErrorCode);
	}

	// 离线托管角色的改派被 scene_manager 拒绝之后,隔一会儿把同一条请求再发一次有没有可能成功(relocate_confirm::ShouldResendHosted
	// 的 rejectionRetryable 入参,docs/design/player-connection-lost-hold.md §4.3)。两条都要成立:
	//   1. SmReplyProvesNoPlacementWrite 为真 —— 应答证明拒绝发生在任何落点写之前,重发不会和上一次的写叠在一起;
	//   2. 拒因会自己消失 —— 没有去处(1:排空中节点多、频道还没迁好)、目标节点实例号还没同步进本副本的镜像(4)、Redis 抖动(8)、
	//      再入屏障还没过(17)、归属 zone 查询不可用(20)。
	// 排除:5(请求形状不对 / 跨 zone,重发一样被拒)、18(换手门不认这份标记:重发也拿同一份)、25(落点会话身份已被更新的登录取代:
	// 玩家已经回来了,不该替旧身份重发)。拿不准的码不要加:多加只是白白多问一次,漏加只是早一点结清。
	static constexpr bool SmRejectionRetryableForHostedRelocate(uint32_t smErrorCode, bool replyRejectedBeforePlacementOrRoute)
	{
		switch (smErrorCode)
		{
		case kSmErrNoAvailableNode:
		case kSmErrInvalidNodeID:
		case kSmErrRedis:
		case kSmErrSceneReentryBarrier:
		case kSmErrHomeZoneUnavailable:
			return SmReplyProvesNoPlacementWrite(smErrorCode, replyRejectedBeforePlacementOrRoute);
		default:
			return false;
		}
	}

	// 客户端 RPC SceneSceneClientPlayer.TravelToZone 的系统层入口(CZ-7),handler 只委托到这里。
	// 校验 CZ-6(战斗 / 备战在途、组队在途不可传送)与参数,通过后调 StartTravelHandoff。
	// 在不在队伍里只认为这条请求现读的组队权威(TeamRosterForRequest,由入口装好):调用方没装、或者读不到权威,
	// 一律回 kZoneTravelTargetBusy,不按缓存的 TeamId 放行。
	// 返回 kSuccess = 已受理(玩家已冻结、存盘已发起),**不代表已到达**。受理之后客户端只会看到三种结局之一:
	//   * 到达:随后收到 RedirectToGate;
	//   * 未成、原地恢复:随后收到 SendTipToClient,且已解冻(owner_epoch 没动;或 scene_manager 推路由失败、已把归属
	//     单调回滚到本节点并留下本次回执,本节点采纳回滚后的 epoch —— 两种都是玩家仍在本节点);
	//   * 未成、无法原地恢复(owner_epoch 已被推进、玩家已不在本节点,又没收到放行应答):SendTipToClient
	//     之后紧跟踢线 KickPlayer(34),实体销毁而不是解冻,客户端断线回选服重登(见 ResolveTravelOutcome)。
	//     handoff 标记已发出、但归属在本节点核实不了时同样是 tip + 34 + 不存盘销毁:冻结满 70s
	//     (travel_freeze_cap::kFreezeCap)、SET 的 OK 晚于 35s 晚发窗口才到,或 SET 之后才发现没有 gate 会话 /
	//     没有 scene_manager,或取证读到本次回滚回执却交叉校验不成立(ConcludeHandoffAfterMarkSent)。
	//     冻结满 70s 时标记没发出也一样 tip + 34 + 不存盘销毁(有未落定的存盘先等它落定):交接资格的撤销没确认,不能解冻。
	//     所以受理之后服务端最迟约 71s 一定给出结论。
	// 其余 = 拒绝的 tip id,未改任何状态。
	// 目标 zone 是否真的存在由 scene_manager 判(C++ 侧没有 zone 表):不存在时走"受理后未成"。
	// sceneConfigId:0 = 由目标 zone 挑默认大世界;非 0 必须是 World 表登记的世界图,否则同步拒绝
	// (kEnterSceneSceneNotFound)。这张图在目标 zone 开没开只有 scene_manager 知道:没开时同样走
	// "受理后未成"(它在放行之前只读检查,未改任何状态)。
	static uint32_t RequestZoneTravel(entt::entity player, uint32_t targetZoneId, uint32_t sceneConfigId);

	// 交接是谁发起的。底层类型 uint8_t 数的是发起方种类数(现 2 种)。
	//   kPlayer  玩家自己(客户端换图被 18 拒、跨 zone 传送):要活会话,失败回 tip;
	//   kServer  服务器替他发的(组队跟随换到本 zone 别的节点,team-follow-server-trail.md §3.7):失败只记日志;
	//            离线托管中的角色没有会话也可以发起,交接的重发改为托管落点(player-connection-lost-hold.md §4.2)。
	enum class TravelInitiator : uint8_t
	{
		kPlayer,
		kServer,

		kCount
	};

	// 发起一次归属交接的**唯一入口**:挂 PlayerTravelHandoffComp + PlayerFrozenComp,然后存盘;
	// 落地后由 BeginTravelHandoff 接手。调用方:RequestZoneTravel(跨 zone),以及
	// HandleSceneChangeEnterSceneReply 收到 18 时(同 zone 跨节点换图,targetZoneId = 本 zone;玩家自己换图按 kPlayer,
	// 组队跟随按 kServer)。
	// 返回 kSuccess = 已进入交接;其余 = 拒绝的 tip id,且未改任何状态(kServer 的调用方只记日志,不推给客户端)。
	// 自带一份最小校验(实体有效 / 未在退出 / 不在等复用认领 / 未在交接 / 不在战斗 / 会话活着 —— kServer 时离线托管中也算 —— /
	// 有可达的 scene_manager):18 到达时
	// 离发请求已经隔了一个往返,玩家可能刚进备战或刚断线,不能只信发请求那一刻的检查。scene_manager 预检的理由:
	// SET 之后才发现没有 SM 只能按"标记已发出"销毁并踢线,常见情形(请求时 SM 就不在)要在冻结之前挡住。
	// 冻结时同时在交接组件上打单调冻结起点(frozenAtSteady),冻结硬上限从这一刻起算。
	static uint32_t StartTravelHandoff(entt::entity player, uint32_t targetZoneId, uint64_t sceneId, uint32_t sceneConfigId,
									   TravelInitiator initiator = TravelInitiator::kPlayer);

	// 普通 EnterScene(客户端换图 / 镜像自动进场 / 队伍跟随)的发送侧闸:交接在途,或上一条
	// EnterScene 的应答 / 传输失败还没回来(TTL = SceneManager 的 gRPC deadline + 1s 内)时为真,调用方不得再发。应答已按 correlation_id 对号、不再串号;
	// 闸仍然必要,理由是在途记录只有一个槽(第二次登记会覆盖第一次的号,第一次的 18 就对不上号而被丢弃),
	// 以及旧版 scene_manager 不回显时仍按 player_id 对应答。详见 PlayerSceneChangeInFlightComp。
	// 该玩家有一份作废交接的撤销还没确认时同样为真(按 player_id 判,见 handoff_mark_withdraw.h):入场登记之上的
	// 第二道,旧标记万一还带着当前 owner_epoch 活着,这时发跨节点 EnterScene 会免存盘过门。
	// 换了客户端的复用正在等认领(IsReuseClaimPending)同样为真:认领一成就按那次路由重新落场景。备战也不放进来,
	// 但它先单独判这个窗口、回故障码。
	// 镜像 CreateScene 在途(PlayerMirrorCreateInFlightComp,同一 TTL 内)同样为真:镜像随后会自动进场,
	// 与它同时在途的换图 / 传送 / 跟随会让玩家被搬两次。闸只读;新普通换图、交接、退出提交或权威落点成功
	// 会摘掉旧镜像令牌,永久撤销其自动进场资格,不受随后 UTC 恢复影响。
	static bool IsSceneChangeBusy(entt::entity player);

	// 普通换图与镜像建场共用的在途有效期:发送时刻到现在小于 SceneManager deadline + 1s。
	// UTC 回拨同样视为失效;发送侧闸一旦因此放行,旧镜像完成只能摘自己的槽,不得提示或自动进场。
	static bool IsSceneChangeRequestWithinTtl(uint64_t sentAtMs);

	// 重试还没确认的 handoff 标记撤回(条目没有截止,重试到确认为止)。由 RedisSystem 的 1s 定时器驱动,只发到了重试间隔的。
	// Redis 重连成功时不提前补发:负责人 2026-11-05 定「重连成功不做业务逻辑」(infra-reconnect-overview.md R14),
	// 原来的 reconnected 参数(重连时忽略重试间隔、全部立刻重发)已删。
	// 表为空时零开销。没有初始化 RedisSystem 的宿主(单测)只登记、不重试。
	static void RetryPendingHandoffWithdrawals();

	// 冻结硬上限扫描(travel_freeze_cap.h):遍历所有挂着 PlayerTravelHandoffComp 的实体(**包括退出中的**:
	// 骨架没有给退出开例外),冻结满 travel_freeze_cap::kFreezeCap 的按 travel_freeze_cap::DecideFreezeCap 处置 ——
	// 两支都不解冻:handoff 标记没发出 → 有未落定的存盘先等它落定,然后 tip + 踢线 34 + 不存盘销毁(交接资格的
	// 撤销没确认);已发出 → ConcludeHandoffAfterMarkSent(tip + 踢线 34 + 不存盘销毁)。先收集、后处置(处置会改 registry)。
	// 没到上限的,撤销结果未知就按已固定的同一候选重放(travel_freeze_cap::ShouldReplayRevocation → AbortTravelHandoff);
	// 核实或恢复没有结果就再核实一次(verifyRetryReason → ResolveTravelOutcome,Redis 连着才试)。同一玩家同一时刻只有一条
	// 撤销或恢复在途,先重放撤销,后重做核实。
	// 由本文件的 1s 定时器(player_lifecycle.cpp 的 EnsureTravelFreezeCapTimer,第一次发起交接时挂上)与单测调用,
	// now 显式传入(单调时钟,AGENTS §11.2 显式依赖)。不是 per-tick 路径:平时只有 0 到几个交接实体。
	static void EnforceTravelFreezeCaps(travel_freeze_cap::Clock::time_point now);

	// 替在线玩家发普通 EnterScene(客户端换图 / 镜像自动进场 / 队伍跟随)的**唯一入口**:取一个关联号 →
	// 登记在途换图(PlayerSceneChangeInFlightComp:目标、发送时刻、playerRequested、号)→ 经统一出口带号发出 →
	// 返回号(只供调用方打日志)。应答回来时 DispatchEnterSceneReply 只把号相等的那条交给普通换图收尾
	// (18 起同 zone 交接 / 失败回 tip);旧版 scene_manager 不回显也按发送时捕获的号认领。
	// 在途目标直接取自 req(scene_id、scene_conf_id 窄化成 uint32):"记下的目标"与"发出的目标"只有一个来源。
	// 前置条件(入口内不重复判):调用方已过 IsSceneChangeBusy,且 smEntity 非空(已查 SelectSceneManagerEntity)。
	// 实体无效时不登记、照样发出(与旧的"登记函数 + 直调生成发送函数"两步写法行为一致)。req 会被写入 correlation_id。
	// playerRequested = false:服务器替玩家发的(队伍跟随),被拒只记日志,不起交接、不回 tip
	// (见 PlayerSceneChangeInFlightComp)。
	// 取代旧的在途登记函数:旧名删除而不是保留,漏改的调用点在所有编译配置下都是硬错误(不依赖 /WX)。
	static uint64_t RequestSceneChange(entt::entity player, entt::entity smEntity, ::scene_manager::EnterSceneRequest& req,
									   bool playerRequested = true);

	// 每一条 EnterScene 应答的入口,由 SendCorrelatedEnterScene 的每次调用回调调用(单测也可直接调)。
	// playerId / requestCorrelationId 是发送时按值捕获的身份;生产 requestCorrelationId 恒非 0,回显为 0 也按捕获值认领。
	// 分发规则见 enter_scene_reply::Classify:
	//   * playerId == 0 是调用方 bug → LOG_ERROR no-op;
	//   * 非 0 回显的 player_id 或 correlation_id 与捕获值不一致 → LOG_ERROR 丢弃,reply_unmatched +1;
	//   * requestCorrelationId == 0(仅兼容旧直接调用 / 单测)→ reply_uncorrelated +1,本线程首次 LOG_WARN,按 player_id 退回旧行为;
	//   * 实体已不在(玩家在途中断线,退出优先;疏散 / 排空改派的应答)→ 先交改派待确认表按号认领
	//     (relocate_confirm::DecideReplyClaim:认领后只触发核实,不直接定案);不认领才 LOG_INFO no-op;
	//   * kTravelHandoff / kLegacyTravelHandoff        → HandleTravelEnterSceneReply(交接裁决);
	//   * kSceneChange / kLegacySceneChange            → 先按值抄、再摘在途换图组件,交给 HandleSceneChangeEnterSceneReply;
	//   * kSceneChangeDuringHandoff(不变量被破坏)     → 丢弃,LOG_ERROR,reply_unmatched +1;
	//   * kUnmatched                                   → 丢弃;可疑的(IsSuspiciousUnmatched)reply_unmatched +1 并 LOG_INFO,
	//                                                    其余 LOG_DEBUG。外来的 redirect 也只记录、不销毁:SM 若真放行了,
	//                                                    本代请求会被拒,由 ResolveTravelOutcome 按 epoch 收敛;
	//   * kNoWaiter                                    → LOG_DEBUG no-op。
	static void DispatchEnterSceneReply(Guid playerId, uint64_t requestCorrelationId,
		const ::scene_manager::EnterSceneResponse& resp);

	// 每一条 EnterScene 传输失败(gRPC status 非 OK:deadline 到期 / scene_manager 不可达 / 服务端超时)的入口,
	// 由 SendCorrelatedEnterScene 的每次调用回调调用;playerId / requestCorrelationId 是发送时按值捕获的身份,
	// reason 是调用方拼好的方法名 + 状态码 + 消息(只用于日志,本系统不依赖 gRPC 头文件)。
	// 传输失败 = **结果未知**(scene_manager 可能已执行),只做不依赖对端结果的事
	// (docs/design/grpc-muduo-transport.md §16.5):
	//   * 按捕获的 requestCorrelationId 走同一个 enter_scene_reply::Classify,**不按 player_id**;号为 0 → LOG_ERROR 丢弃;
	//   * 实体已不在(疏散 / 排空的发送、途中退出)→ 先交改派待确认表按号认领(relocate_confirm::
	//     DecideTransportFailureClaim,只按号、没有 player_id 退路;认领后当作结果未知,等到 settle 才核实);
	//     不认领才 LOG_INFO no-op;
	//   * kTravelHandoff                    → 只记日志:不当失败证据、不提前核实,去留仍由应答看门狗 / 冻结上限裁决;
	//   * kSceneChange                      → 先按值抄、再摘在途换图组件;playerRequested 回 kEnterSceneServerBusy
	//                                         (不断言换图失败:路由事件可能随后到达),队伍跟随只记日志;
	//   * kSceneChangeDuringHandoff         → 不变量被破坏,LOG_ERROR 丢弃;
	//   * kUnmatched / kNoWaiter            → 记日志,不动任何等待者。
	static void DispatchEnterSceneTransportFailure(Guid playerId, uint64_t requestCorrelationId, const std::string& reason);

	// 交接是否已经发起(handoff 标记已写、EnterScene 已发)。此后本实体的去留只由 EnterScene 应答与
	// 看门狗裁决:ReleasePlayer 不得把它推进退出流程(见 HandleReleaseFromSceneManager)。
	static bool IsHandoffRequested(entt::entity player);

	// scene_manager.ReleasePlayer 的系统层入口(scene_node_service.cpp 的 HandleReleasePlayer 只委托到这里)。
	// 设计:docs/design/scene-enter-chain-residuals.md §4。按顺序:
	//   1. playerList 里找不到 → 计 not_found,DEBUG,幂等返回;
	//   2. 读 IsHandoffRequested,用 try_get 只读 PlayerOwnerEpochComp(缺失按 0),调纯判定 release_fence::Decide 并计数;
	//   3. 判为忽略(交接在途 / 迟到的旧释放 / 期望超前于缓存)→ 记日志后返回,**不**调 HandleExitGameNode,
	//      也不做 MergeExitCause 或超限重踢,不碰会话、待入场上下文、改派票据、待确认条目与退出意图;
	//   4. 判为释放 → HandleExitGameNode(kReleasedByTransfer)。
	// expectedOwnerEpoch = ReleasePlayerRequest.expected_owner_epoch(0 = 旧版 scene_manager,按旧行为释放并计数)。
	// 只读本地缓存,不读 Redis、不采纳 epoch(CZ-3)。scene 逻辑线程调用。targetSceneId / targetNodeId 只进日志。
	static void HandleReleaseFromSceneManager(Guid playerId, uint64_t expectedOwnerEpoch, uint64_t targetSceneId,
											  const std::string &targetNodeId);

	// scene_manager.ReleasePlayer(session_ended = true)的系统层入口:玩家的登录会话已结束、没有接手节点,scene_manager 的
	// LeaveScene 拿不到"持有者已释放"证据,请本节点释放(docs/design/location-release-binding.md §3.3)。按顺序:
	//   1. 本节点有该玩家实体:与交接释放同一个 release_fence::Decide(交接在途 / 缓存与期望不等 → 忽略);判释放之后再按
	//      release_fence::DecideSessionEndedBinding 比实体的 PlayerLoginIdentityComp 与覆盖身份(§13;实体已绑上更新的登录 /
	//      同代异会话 → 忽略并 WARN);都放行 → HandleExitGameNode(kClientDisconnect),存盘落地后由 A1′ 按既有判定写断线
	//      释放标记;已在退出中只合并原因;
	//   2. 本节点完全不持有(playerList 没有、没有待入场条目、没有改派待确认条目、没有在途的入场登记、没有未落地的存盘):
	//      release_fence::DecideSessionEndedCredential 判 write 之后,HGET handoff_fence 读现任资格原件;回调里
	//      重采判定并按 release_fence::DecideCredentialQualification 核对(仍完全不持有、原件是本进程实例在期望 E 下的资格),
	//      合格才以读到的原件做 CAS 写凭证标记(handoff_sql_barrier::kCredentialMarkLua,2026-10-23 起);覆盖身份不参与;
	//   3. playerList 里留着无效句柄:不写凭证(表不一致,fail-closed)。
	// coveredSessionId / coveredLoginGeneration = ReleasePlayerRequest.covered_session_id / covered_login_generation
	// (代次 0 = 旧版 scene_manager,只比 owner_epoch)。
	// keepHeld = ReleasePlayerRequest.keep_held(托管归位撞门,player-connection-lost-hold.md §4.5):为 true 时第 1 项整个不做
	// (本节点有实体就原样留着、计 session_ended_kept_held),只剩第 2、3 项。
	// 判定只读本地缓存、不采纳 epoch(CZ-3);第 2 项读的 Redis 原件只用作 CAS 的期望值,不改任何本地状态。scene 逻辑线程调用。
	static void HandleSessionEndedRelease(Guid playerId, uint64_t expectedOwnerEpoch, SessionId coveredSessionId,
										  uint64_t coveredLoginGeneration, bool keepHeld = false);

	// 进场路由(PlayerEnterGameNode)撞上一个交接已发起的旧实体,且路由带来的 owner_epoch 比实体
	// 缓存的新:说明那次交接其实已被放行(应答丢了,看门狗还没到期),玩家在别处玩过一圈又被
	// 派回本节点。旧实体的内存态是交接那一刻的,复用它 = 回档。按"被废黜"销毁(不存盘)并返回
	// true,调用方必须走 AsyncLoad 从盘上重新加载。其余情形返回 false、什么都不做。
	static bool DiscardStaleHandoffEntity(entt::entity player, uint64_t incomingOwnerEpoch);

	// 前置:实体已挂 PlayerTravelHandoffComp(+ PlayerFrozenComp 冻结输入),且**这一刻的
	// 状态已经在 Redis 落地**。两条到达路径:
	//   * SaveResult::kQueued → HandlePlayerAsyncSaved 落地回调自动调本函数;
	//   * SaveResult::kAlreadyPersisted 且没有未落地保存 → 调用方自己调。
	//   * SaveResult::kRejected → 不得调用本函数,必须保留源数据并撤销未发送标记的交接。
	// 与退出流程的 FinishExitAfterPersist 是同一种"落地后再收尾"的双路径约定。
	//
	// 动作:异步 SET player:{id}:handoff "{epoch}:{now_ms}" EX 300 → 回调里向 scene_manager
	// 请求 EnterScene(ZoneId=目标, SceneId, SceneConfId) → 应答经 DispatchEnterSceneReply 按号分到
	// HandleTravelEnterSceneReply。
	// 幂等:requestedAtMs 已非 0(交接已发起)则直接返回,不重复写标记、不重复请求。
	// 交接已在中止(AbortTravelHandoff 已固定撤销候选 cancelFence)也直接返回:只等撤销确认后解冻,迟到的存盘不再发布标记。
	// 失败分支按"handoff 标记的 SET 发没发出去"分两类(travel_freeze_cap::IsHandoffMarkSent):
	//   * SET 发出之前(冻结已超过 35s 晚发窗口 / 无 epoch / Redis 断连 / 命令没发出去),以及 SET 收到 ERROR 应答
	//     (确定没写,只处置同一代交接,见 HandleTravelMarkWriteRejected)→ 一律 AbortTravelHandoff 解冻回 tip,不悬挂;
	//   * SET 之后在 PublishAndEnterTravel 里(SET 的 OK 晚于晚发窗口才到 / 无 gate 会话 / 无 scene_manager)→
	//     一律 ConcludeHandoffAfterMarkSent(tip + 踢线 34 + 不存盘销毁),不解冻。
	static void BeginTravelHandoff(Guid playerId);

	// handoff 标记的 SET 收到 ERROR 应答(Redis 明确没执行)。只由 BeginTravelHandoff 的 SET 回调调用;公开只为单测
	// 能直接验证代际判断,业务代码不要调。requestedAtMs = 发出这条 SET 的那一代交接(回调按值捕获)。
	// 只有实体上的交接组件仍是**同一代**(requestedAtMs 相等)才清 markEpoch(标记确定不存在,不登记撤回)并
	// AbortTravelHandoff;代际不符 / 组件不在 / 实体不在一律只记日志、什么都不动。
	// 为什么必须比代际:冻结硬上限让"销毁后同节点重登、再发起新一代交接"成为可能。旧一代 SET 的 ERROR 应答迟到时,
	// 新一代的 SET 可能已经发出 —— 不看代际就 Abort 会把新一代错误解冻(违反骨架 I2 / I3),还会按新一代的
	// markEpoch 登记撤回、删掉它刚写下的标记。今天 SET、A2′ 与取证都在该玩家的 slot 上停等,旧 ERROR 应当先于新实体的 A2′
	// 应答到达(新实体还建不出来),但那是路由层实现的性质,不是这里可以依赖的契约。
	static void HandleTravelMarkWriteRejected(Guid playerId, uint64_t requestedAtMs, const char *err);

	// ── 节点身份冲突时的紧急疏散 ────────────────────────────────────────────
	// 本节点的 etcd 身份失效(租约过期 / node_id 被别人抢走)时调用。
	// 步骤固定为「先抄会话 -> 存盘 -> 存盘落地后再改派」:
	//   * 会话信息必须在实体销毁前抄下来,否则改派时拿不到 gate / session;
	//   * 改派必须等存盘落地,否则新 scene node 会从 Redis 读到存盘前的旧数据(回档)。
	// 改派本身走 SceneManager.EnterScene(scene_id=0 / scene_conf_id=0),
	// 由 SceneManager 按世界频道表选一个存活节点上的大世界频道 ——
	// 副本节点挂掉和大世界节点挂掉走同一条路径,落点都是大世界。
	// 改派不是发完即忘:票据被消费时登记进待确认表(见下面的 ReconcileRelocateOnReentry / SweepRelocateConfirms),
	// 核实出改派没生效才按票据里的会话踢线。疏散中的确认阶段只读 Redis、只推 gate,不写任何玩家键。
	static void BeginEmergencyRelocateAll();

	// ── 单场景排空(世界频道缩容)────────────────────────────────────────
	// 把某个场景里**残留的**玩家全部改派到大世界,走的是和整节点疏散
	// 完全相同的一条路径:存盘 -> 落地后请求 SceneManager.EnterScene(0,0)
	// -> 摘会话 -> 销毁本地实体。
	//
	// 与 BeginEmergencyRelocateAll 的区别只有两点:
	//   1. 范围是一个场景,不是整个节点;
	//   2. **不**设 tlsEmergencyRelocating —— 节点自己不退出,还要继续服务
	//      别的场景。把它标成"疏散中"会让 Node 的 drain 看门狗误判。
	//
	// 返回登记了改派票据的玩家数(在线的与离线托管中的都计;普通断线保留中的只存盘、不计入);计划排空期间返回
	// 新排进限速队列的人数。
	// 调用方不应假设返回后玩家已经走完:改派是异步的,要靠"下一拍再看
	// 场景空没空"来收敛。
	// 每个被消费的票据同样登记进待确认表:改派被拒 / 没发出去 / 落回本节点后载入没成时,核实后踢线让客户端重登
	// (离线托管的角色没有客户端:不推送,能证明没被放行时有界重发,见 player-connection-lost-hold.md §4.3)。
	// 票据带去向提示(relocate_target.h):原频道与原地图,由 scene_manager 按「原频道 → 同图 → 默认大世界」解析。
	static std::size_t BeginSceneDrain(SceneEntity sceneEntity);

	// ── 计划排空(docs/design/scene-node-planned-drain.md §4.7)──────────────────────────────────────────
	// 计划排空开始:此后 BeginSceneDrain 把住户放进限速队列,由 PumpPlannedEvacuations 按 relocationsPerSecond(0 = 不限)
	// 取出发起疏散。进程只排空一次,重复调用 no-op。以下几个函数都只在 scene 逻辑线程上调。
	static void BeginPlannedDrain(uint32_t relocationsPerSecond);
	// 把本节点全部在线、不在退出中的玩家排进疏散队列(自疏散时刻,§4.5)。返回新排进的人数。计划排空没开始时 no-op。
	static std::size_t QueueAllPlayersForPlannedDrain();
	// 按限速取出排队的玩家、发起疏散(出队时按玩家那一刻所在的场景算去向)。now 用单调时钟,由调用方的定时器传入。
	static void PumpPlannedEvacuations(std::chrono::steady_clock::time_point now);
	// 疏散队列里还有多少人(进度日志用)。
	static std::size_t PlannedEvacuationsQueued();
	// 本节点此刻持有的玩家实体数(进度日志用)。
	static std::size_t LocalPlayerCount();
	// 计划排空是否收敛:队列空、票据清空、交接标记与断线释放标记没有在途、待确认表清空、本地没有玩家实体。
	static bool IsPlannedDrainSettled();

	// 疏散是否收敛:所有玩家都存盘完成、改派请求都已派发、本地实体都已销毁,并且待确认表已清空
	// (每一次改派都有了结论:已在别处 / 已落回本节点 / 已踢线 / 已放弃)。
	// 供 Node 的有界 drain 看门狗轮询:等待确认表受那道看门狗(15s)约束。
	// scene_manager 的显式拒绝通常亚秒返回,等它回来正是疏散里唯一还能替玩家做的事;结果未知(传输失败)或还有请求
	// 结局未定的条目要等到 settle 才读,这一道看门狗之内多半等不到,会让 drain 跑满看门狗并打 ERROR —— 这是如实的信号。
	// 看门狗到期**不等于**这些条目被丢下:Node 随后走 Shutdown,停机谓词(nodes/scene/main.cpp)同样等待确认表清空、
	// 再给一道 15s,期间 1s 扫描照常跑 —— settle 恰好落在这第二个窗口里的条目会被读到并踢线(只读 Redis、只推 gate;
	// 凭证补写仍被"疏散中身份未确认"的闸挡住)。到第二道看门狗也到期时还剩的条目才是真的只放弃、不踢。
	// 代价:scene_manager 不可达时,失去身份的节点从约 15s 退出变成最长约 30s。
	static bool IsEmergencyRelocateDrained();

	// ── 疏散 / 排空改派的待确认表(契约与判定见 relocate_confirm.h;设计见 cross-zone-scene-travel.md
	//    「CPP-3 疏散 / 排空改派的待确认表」)──────────────────────────────────────────

	// 进场路由把玩家派回了本节点。HandleEnterGameNode 调用:排在入场会话栅栏放行之后(陈旧路由带着别的会话到达时
	// 会把条目误结清,所以必须先过栅栏),擦旧会话、丢弃旧实体、登记待入场条目之前。换了客户端的复用等到认领之后,由
	// CompleteReuseAfterClaim 再调一次:等认领期间排空可能又签了票据。
	//   1. 该玩家还没派发的改派票据作废(cancelled_on_reentry):这次进场要么复用实体并取消退出,要么废黜实体后重载,
	//      那次退出都不会再正常收尾;留着票据只会在下一次、会话已换的退出里被误消费。
	//      例外(relocate_confirm::CancelsTicketOnReentry):整节点疏散中、sessionId 就是票据里那条有效会话、且被打断的
	//      那次退出没有记过客户端断线时,票据留着,由他下一次退出收敛时消费 —— 通常是节点最后的退出收尾,疏散期间
	//      别的原因发起的退出同样会消费它(疏散只发一轮票,删掉的话被这条路由留在将死节点上的玩家既不改派也不踢)。
	//      留下的票据若随后撞上"废黜实体后重载",由 DestroyDeposedPlayer 删掉并计 ticket_dropped_deposed。
	//   2. 他有待确认条目时:sessionId 与票据里的会话相同 → 本节点替他发的改派有了去向,转入"落地等载入"(kLanding),
	//      由 SweepRelocateConfirms 等实体建出来,载入被放弃就核实后踢;sessionId 不同或为 0 → 玩家已重登、旧会话已死,
	//      按 superseded 结清,不踢。
	// hostedPlacement:这次进场是托管落点(sessionId 是断开那次登录)。托管落点从不取消退出(EnterScene 对退出中的实体直接
	// 丢下这条落点),被它"打断"的退出照常收尾、票据照常被消费,所以第 1 步不作废票据 —— 作废的话,组队跟随的同节点托管落点
	// 恰好撞上排空退出时,他会存盘下线而不是被改派(player-connection-lost-hold.md §4.3)。第 2 步不受影响。
	// gateInstanceId:进场出自的 gate 进程(PlayerEnterContext::gateInstanceId)。"与票据是同一条会话"按 (gate 实例, session_id)
	// 认(enter_fence::SameGateInstance):会话号相同而实例不同是另一个进程上的另一条会话,按会话不同处理。空 = 未知,只比会话号。
	// 没有票据也没有条目时 no-op。
	static void ReconcileRelocateOnReentry(Guid playerId, SessionId sessionId, bool hostedPlacement = false,
										   std::string_view gateInstanceId = {});

	// 推进待确认表:各阶段的截止时刻、核实的首发与重发、落地条目看实体建出来没有、读不到时的处置。由 RedisSystem 的
	// 1s 定时器驱动,与标记撤回、A2′ 重发同一个节拍。核实只在条目自己的 nextVerifyAt 到了才(重)发:Redis 重连成功时
	// 不提前补发(负责人 2026-11-05 定「重连成功不做业务逻辑」,infra-reconnect-overview.md R14),原来的 reconnected
	// 参数已删。
	// now 显式传入(单调时钟,AGENTS §11.2;单测注入时间)。表空时直接返回。只在 scene 逻辑线程上调。
	static void SweepRelocateConfirms(relocate_confirm::Clock::time_point now);

	// 待确认表里还有多少条。计入停机 drain 谓词(nodes/scene/main.cpp)与 IsEmergencyRelocateDrained。
	static std::size_t RelocateConfirmsPending();

	// 把还没收口的条目打进日志:一条 WARN 汇总(按阶段计数)+ 每条一行 INFO。drain 只剩待确认表时由调用方调一次
	// (site 只进日志,例如 "shutdown_drain"),让看门狗到期后被放弃的条目有据可查。表空时什么都不打。
	static void LogRelocateConfirmBacklog(const char *site);

	// 只读:取某个玩家当前条目的副本,没有则为空。只供单测与排障(先例:GetPendingEnterMap),业务代码不要依赖它。
	static std::optional<relocate_confirm::Entry> PeekRelocateConfirm(Guid playerId);

	// 托管条目的有界重发(player-connection-lost-hold.md §4.3):只由核实应答在 relocate_confirm::ShouldResendHosted 为真、且等过
	// HostedResendDelay 之后的那次核实仍读到没变时调用。按条目里抄下的身份(断开那次登录)、去向提示与归属修订重建托管票据,
	// 条目回到 kMarkWriting 后照派发路径(TrackRelocateDispatch → SendEmergencyRelocateEnterScene)再发一次,计 hosted_resent。
	// 沿用派发时写的标记,不新写任何键。条目已不在、不是托管条目或不在 kVerifying 时 no-op。只在 scene 逻辑线程上调。
	static void ResendHostedRelocate(Guid playerId, uint64_t seq, relocate_confirm::Clock::time_point now);

	// 玩家是否正在等待退出收尾：只查询有效实体上的 UnregisterPlayer 标记。
	// 退出存盘、释放及改派等收尾完成前，该标记可能持续存在；实体销毁或重连接回后为 false。
	// 它不表示所有存盘是否在途，周期或资产存盘的未落定状态应查询 IsPlayerSaveUnsettled。
	// 只允许在所属 scene EventLoop 线程调用；其他线程须投递到该线程再读取，不能并发访问 ECS。
	static bool IsPlayerExitPending(Guid playerId);

private:
	// 仅供内存回归驱动真实取证应答入口,不增加产品调用面或替换归属判定。
	friend class PlayerTravelOutcomeTestAccess;
	friend class PlayerStoreDirectTestAccess;

	// 存盘确实落地之后的统一收尾:紧急疏散改派(如果在疏散中)-> 断线释放标记(A1′,条件满足才写)
	// -> 摘会话 -> 销毁实体。异步存盘回调与"快路径没写盘"两条路径都走这里,避免两份收尾逻辑漂移。
	// 换了客户端的复用在等认领时不收尾,实体留给认领的结论(player-save-direct-commit.md §9 第 13 条)。
	static void FinishExitAfterPersist(Guid playerId);

	// 换了客户端的复用,认领成功之后:入场前提还在就 EnterScene,不在就放弃这次入场;不管成没成,实体都采纳认领代次,
	// 没成的再补存一笔(ResaveAfterAbandonedReuse)。只由 HandlePlayerStoreClaimed 调用。
	static void CompleteReuseAfterClaim(entt::entity player, Guid playerId, uint64_t claimedOwnerEpoch);
	// 复用没成(认领没有可用的结果,或者认领成功而入场作废)时强制存盘一笔:等认领期间退出收尾与存盘被拒都留给了认领,
	// 由这一笔的结局接着走(退出中的落地后收尾,被拒按被废黜处置)。
	static void ResaveAfterAbandonedReuse(entt::entity player, Guid playerId);

	// 向 SceneManager 请求把该玩家改派到大世界频道。只在疏散票据存在时生效,
	// 消费即删除(幂等)。返回 true = 本次消费了票据(改派自己写 handoff 标记,A1′ 不得再写)。
	// 标记是 owner_epoch 条件写(与 A1′ 同一段 handoff_sql_barrier::kReleaseMarkLua):epoch 已被回滚推进时不写,
	// 不覆盖 scene_manager 转写出来的 "E+2:t"(GO-2 §12.8);写没写成都照常发改派。
	// 票据取出后先过 relocate_confirm::DecideTicket:本次退出期间客户端已断线(意图组件的 clientDisconnected),或实体
	// 当前的会话已不是票据那一条 → 票据作废,不发改派,返回 false(A1′ 按第一次退出原因接手)。给死会话改派,
	// scene_manager 放行后路由会在 gate 被丢掉,location 停在一个从未载入该玩家的节点上。
	// 托管票据(离线托管的角色)改过 relocate_confirm::DecideHostedTicket:断线是它的前提,只在实体又绑上活会话、或登录身份
	// 已不是票据那一次时作废。它发的是托管落点(不带 gate,scene_manager 提交后直接推给目标 scene 节点,§4.2),
	// 登记的条目带 hosted 标志(待确认表对它不推送、可有界重发,player-connection-lost-hold.md §4.3)。
	// 发的改派登记进待确认表(表满时计 untracked_overflow,按旧行为发出、不跟踪)。条件写的结果只记在条目上进日志,
	// 不进任何判定:owner_epoch 已变时本次没写、scene_manager 凭的是别人的标记,从"写没写成"推不出有没有被放行。
	// earlierEnterSceneMayReply:本节点替他发出的更早 EnterScene(退出优先作废的交接、还在途的普通换图)可能稍后才被
	// 处理,由 FinishExitAfterPersist 在调用前算好(见 relocate_confirm::RequestOutcomeUnsettled)。
	static bool DispatchEmergencyRelocate(Guid playerId, bool earlierEnterSceneMayReply);

	// 改派标记的条件写有了结局(或根本没写)之后:发出改派的 EnterScene 并推进条目。写标记回调、命令没发出去、
	// 不写标记三条路径都走这里。seq = 条目号(Table::Add 的返回值,回调按值带着它);0 = 这次改派没被跟踪,直接发。
	// 条目已不在 kMarkWriting(已结清 / 进场路由已先把他带回本节点 / 写标记超时已转核实)时不再发 —— 那次改派已有去向。
	// 发出去 → 条目转 kAwaitingReply;没发出去(scene_manager 注册表为空)→ 计 not_sent 并立即核实。
	// markWrite 只记到条目上进日志。
	using EnterSceneDone = std::function<void(const GrpcCallOutcome&, const ::scene_manager::EnterSceneResponse*)>;
	static uint64_t TrackRelocateDispatch(Guid playerId, uint64_t seq, const EmergencyRelocateTicket &ticket,
										 relocate_confirm::MarkWrite markWrite, EnterSceneDone done = {});
	struct RelocateMarkAttempt;
	static boost::cobalt::task<void> PublishAndDispatchRelocate(RelocateMarkAttempt attempt);

	// 抄改派票据 + 推进退出流程。整节点疏散与单场景排空共用。
	// 返回 true 表示他会被改派:玩家有活着的 gate 会话(在线票据),或正离线托管中(OfflineHostedIdentity,托管票据,
	// player-connection-lost-hold.md §4.3),或手里已有一张前一次排空发的托管票据(那次退出已摘掉保留,票据照样会被消费)。
	// 其余(普通 25 秒断线保留、退出中而没有票据)只存盘、返回 false。
	// cause:整节点疏散传 kIdentityConflict,单场景排空与计划排空传 kSceneDrain(原样交给 HandleExitGameNode)。
	static bool EnqueueRelocateTicket(entt::entity playerEntity, const char *reasonTag, ExitCause cause);
	// 计划排空期间把玩家放进限速队列。已在队里或已有改派票据时不重复排,返回 false。
	static bool QueuePlannedEvacuation(entt::entity playerEntity);

	// 已排队与已落盘相等是两种成功证据;拒绝保存不能被当成它们中的任一种。
	// 已发起交接时,完整状态已经在写标记之前落盘,本节点不得再写;退出按原交接裁决收尾。
	enum class SaveResult : uint8_t
	{
		kQueued,
		kAlreadyPersisted,
		kHandoffAlreadyRequested,
		kRejected,
		// 定时存盘推迟了只顺带的行(player-save-direct-commit.md §1.1):这一笔没有提交,不是落盘证据。
		// 只有 SaveTrigger::kPeriodic 的存盘会得到它。
		kDeferred,
		kCount,
	};

	// 谁发起的存盘。只有定时存盘允许推迟只顺带的行;其余入口都是调用方要它落盘。
	enum class SaveTrigger : uint8_t
	{
		kOnDemand,  // 资产、关键进度、下线、交接、停机、疏散:有变化就写
		kPeriodic,  // 定时存盘:只有只顺带的行有变化、且推迟不到兜底间隔时不写
	};

	// SavePlayer 的本体。allowSkipWhenPersisted = false 时跳过 dirty-save 快路径,
	// 但持久组件缺失仍拒绝,交接已发起时的"不得再写"仍然生效。快路径判"盘上已是同一份",但同 key 还有在途 / 排队中的存盘时,
	// 必须改走一次真实存盘、等落地回调收尾。调用方:
	//   * 退出流程的 M4 分支(HandleExitGameNode,exit_fastpath_deferred,§12.6.4 M4);
	//   * StartTravelHandoff 的快路径补写(handoff_fastpath_forced):保证写 handoff 标记之前没有更早的未落地存盘,
	//     也就是"SET 发出 ⇒ Redis ⊇ 冻结内存"(骨架 I1);
	//   * ResolveTravelOutcome 的 B5 采纳(rolled_back_adopted,GO-2 §12.8):采纳回滚后的 epoch(E+2)、解冻之后立即写一次。
	//     一是把写权行抬到 E+2,挡住幽灵持有者可能落下的 E+1;二是恢复"快照 == 库"的前提 ——
	//     目标节点若在回滚前提交过一份,不强制写的话 dirty-save 快路径会误判"盘上已是同一份"。
	//   * SavePlayerForAssetCommit:资产重查要求这一笔真的提交,即使快照相等也必须重投整份载荷。
	// 不给 SavePlayer 加默认参数:它以函数指针形式被引用(asset_op_system.cpp 的 PersistFn)。
	static SaveResult SavePlayerImpl(entt::entity player, bool allowSkipWhenPersisted,
									 SaveTrigger trigger = SaveTrigger::kOnDemand);

	// 存盘的后半段(docs/design/player-save-direct-commit.md §5.1):校验、marshal、交接跳过
	// 都在 SavePlayerImpl 里;这里投影成行、交给状态机。是否跳过由状态机比对库里已确认的字节决定:
	// allowSkipWhenPersisted = false 或快照上没有当前代次的提交时强制写一笔;退出中的每一笔都带 release,
	// 所以挂机下线也会真的发出去、等到回调。
	// trigger 为 kPeriodic、不带 release、不必强制写时,先问状态机能不能推迟只顺带的行(DeferPeriodicSave)。
	static SaveResult SubmitPlayerSave(entt::entity player, Guid playerId, const std::shared_ptr<PlayerAllData>& message,
									   bool allowSkipWhenPersisted, SaveTrigger trigger);

	// 状态机的回调。提交成功走 HandlePlayerAsyncSaved(有排队的快照时不走:这份不是最终态);
	// 拒绝映射:STALE_OWNER / NOT_HOLDER / UNCLAIMED → HandlePlayerSaveRejected,
	// SCHEMA_REGRESSED → HandlePlayerSaveSchemaRejected,OLDER_SEQ → 抬序号重存,其余 → HandlePlayerSaveRefused。
	static void OnPlayerStoreSaveDone(Guid playerId, const std::shared_ptr<PlayerAllData>& message,
									  bool tradeFreezeSave, const PlayerStoreSaveResult& result);

	// 确定性拒绝(INVALID、TOO_LARGE、序号饱和):这一笔没有写,库里还是上一次提交的内容。按 DisposeRefusedSave 处置。
	static void HandlePlayerSaveRefused(Guid playerId, const PlayerStoreSaveResult& result);

	// 一笔存盘被明确拒绝、不会再有落地回调时,按实体状态收尾:
	//   退出中(UnregisterPlayer)        → 回 tip 并踢线(会话还在时),不存盘销毁,否则退出永远等不到收尾;
	//                                     换了客户端的复用正在等认领时不处置,留给认领的结论(§9 第 13 条);
	//   交接中且标记未发(requestedAtMs=0) → AbortTravelHandoff;
	//   其余                            → 保留实体,这次不落盘,之后的存盘照常再试。
	static void DisposeRefusedSave(Guid playerId, const char* exitReasonTag, const char* handoffAbortReason);

	// 持有状态机实例的线程局部槽。单测经它重置。
	static std::unique_ptr<PlayerStoreClient>& PlayerStoreSlot();
	// 按生产接线重建状态机,只把传输与定时器换成给定的。仅供单测。
	static void InstallPlayerStoreTransport(const PlayerStoreTransport& transport);

	// "我已被废黜"的统一销毁:不存盘、不改派(疏散票据作废)、摘冻结 / 交接标记、摘场景、摘会话、销毁实体。
	// 入口:存盘被 epoch CAS 拒(HandlePlayerSaveRejected)、交接被放行(EnterScene 应答 Redirect /
	// ResolveTravelOutcome 判出 epoch 已变 —— 含 B7:epoch 变了、没有本次回滚回执、location 却指回本节点,
	// 同样不解冻而销毁)、进场路由撞上过期的交接实体(DiscardStaleHandoffEntity)、
	// handoff 标记已发出但归属核实不了(ConcludeHandoffAfterMarkSent,reasonTag = travel_freeze_cap::MarkSentSiteName)。
	// 退出流程永久拒存时也由本入口不存盘丢弃,不写释放或交接标记。非 routine 的日志只说明本地状态被丢弃;
	// 归属未知的判读以它前一行的 [ZoneTravel][MarkSentDestroy](ownership UNKNOWN)为准。
	// routine = 这是交接成功的正常收尾,收尾日志打 INFO;否则打 WARN(异常信号,要留证据)。
	// 本函数自己**不给客户端发任何消息**,而且它会摘会话(RemovePlayerSession),之后再也发不出去。
	// 需要让客户端断线重登的调用方(ResolveTravelOutcome 的"跨 zone 已放行却没收到放行应答"分支)
	// 必须在调用本函数**之前**发失败 tip + 踢线 34,实体随后销毁而不是解冻。
	static void DestroyDeposedPlayer(Guid playerId, const char *reasonTag, bool routine = false);

	// 撤回本节点写下的 handoff 标记 "{markEpoch}:{requestedAtMs}" 并撤销这次交接的资格,只用于"退出优先"作废交接的两处
	// (HandlePlayerAsyncSaved 与 FinishExitAfterPersist;在线的 AbortTravelHandoff 另走自己的撤销,确认之前保持冻结)。
	// 先登记进待撤回表,再发撤销脚本(handoff_sql_barrier::kRevokeFenceLua);只有拿到 Redis 的整数应答才销账。
	// Redis 不通 / 命令没发出去 / 应答丢失或报错:首发 LOG_ERROR + withdraw_deferred,条目留表,由
	// RetryPendingHandoffWithdrawals 重试到确认为止 —— 没有截止,表不设上限、不拒收也不淘汰;期间 IsSceneChangeBusy
	// 对该玩家返回 true。site 只进日志,标明是哪个撤回点。
	static void WithdrawHandoffMark(Guid playerId, uint64_t markEpoch, uint64_t requestedAtMs, const char *site,
        const std::string& holderFence, const std::string& publishedFence);

	// 交接未成 **且已确认没有被放行**:先确认这次交接的资格已在 Redis 换成新 H,再摘 PlayerTravelHandoffComp +
	// PlayerFrozenComp、按情形回 tip;不再发 best-effort 撤回(WithdrawHandoffMark 只留给"退出优先"的两处)。只有两类调用方:
	//   * handoff 标记的 SET 没发出(或确定没写)的失败分支 —— 此时不可能被放行(不变量 I0):BeginTravelHandoff 里的
	//     各分支(含 set_mark 阶段的晚发闸、同一代 SET 的 ERROR 应答 HandleTravelMarkWriteRejected)、存盘阶段的
	//     拒存 / 看门狗。这一类先经 kRevokeFenceLua 把原 H 换成新 H(cancelFence,即使标记从未写成也轮换),回 1 之后
	//     才解冻;Redis 不通 / 应答未知 / 回 0 都保持冻结,不以 TTL 推断撤销成功。结果未知的由 1s 冻结扫描
	//     (EnforceTravelFreezeCaps)按同一候选重放(脚本对已落地的同一候选幂等回 1);回 0 = 明确拒绝,记
	//     cancellationRefused、不再重放。冻结满上限仍未确认就按"标记未发出 / 已发出"两支收口、不存盘销毁
	//     (ExpireTravelFreeze 不再经这里解冻)。撤销候选一经固定就是定局,BeginTravelHandoff 不会再为这次交接发布标记;
	//   * ResumeTravelAfterRevocation 回 1 之后(判定表 B4 epoch 未变 / B5 采纳回滚回执):取证脚本已删掉本族标记、
	//     把原 H 换成 R,恢复脚本又换回新 H,回调里清 markEpoch 再调用这里。
	// PublishAndEnterTravel 已不再调用它(那里 SET 已 OK,走 ConcludeHandoffAfterMarkSent)。已无交接意图时幂等 no-op。
	//   notifyFailure = true  → 回失败 tip 让客户端收起遮罩:跨 zone 传送未成 kZoneTravelTargetBusy,
	//                           同 zone 换图未成 kEnterSceneFailed(按组件里的 targetZoneId 自己分);
	//   notifyFailure = false → 静默解冻。只用于"同 zone 重发后落回了本节点":换图其实成功了,场景由
	//                           PlayerEnterGameNode → EnterScene 就地切换,再发失败 tip 是误报。
	static void AbortTravelHandoff(Guid playerId, const char *reason, bool notifyFailure = true);
	// 判定表 B4 / B5 的唯一恢复口:把取证脚本换成的 R 经 kResumeFenceLua 换回新 H(targetEpoch 只认原 epoch 或已交叉核过的
	// 回滚 epoch,location 整字节 CAS)。候选在第一次发出前固定在交接组件上(resumeFence),之后只重放同一候选。
	// 回 1 → 采纳 epoch 与新 H、清 markEpoch、AbortTravelHandoff 解冻(B5 再强制存盘一次);回 0 = 明确拒绝,保持冻结到上限;
	// Redis 未连接 / 命令没发出 / 空应答或 ERROR = 结果未知,保持冻结、计 verify_deferred,由 1s 冻结扫描经
	// ResolveTravelOutcome 重发(与取证的 B2 同一口径)。撤销或恢复还在途时不并发,也记下来等扫描再核实。
    static void ResumeTravelAfterRevocation(Guid playerId, uint64_t requestedAtMs, uint64_t targetEpoch,
        const std::string& originalLocation, const std::string& reason, travel_outcome::Evidence evidence);

	// handoff 标记的 SET 发出之后(requestedAtMs != 0),凡是"应答本身不足以判定去留"的情形都走这里,先判清楚有没有被
	// 放行(GO-2 判定表,cross-zone-scene-travel.md §12.8)。取证是**一次** EVAL handoff_sql_barrier::kJudgeOutcomeLua
	// (契约见 travel_outcome 段):原件仍是本次的 H / F / R 时,在同一原子步骤里撤成 R、只删本次交接这一族标记("E:t" 与
	// 回滚转写出来的 "E+2:t"),再读 owner_epoch 与 location;之后 scene_manager 的铸造 / 回滚与目标节点的登记都再也不能
	// 凭本次资格动手,读到的就是终局。原件已被别人取代时脚本一个字节不写、只回读数,判定只会落到"已放行"一族或恢复被拒。
	// 结论由 travel_outcome::ClassifyOwnership 给出;SET 发出后**只有两种正向证据能解冻**,其余一律不存盘销毁:
	//   B2  Redis 未连接 / 命令发不出 / 脚本 ERROR(键型或资格记录写坏;只读副本、MISCONF、min-replicas、OOM 时撤资格那一处
	//       写被拒、脚本中止,什么也没写)/ 应答形状不对
	//       → 判不清:保持冻结,由 1s 冻结扫描重做(证据已记在组件上),终局交给冻结硬上限(ConcludeHandoffAfterMarkSent)。
	//       解冻一个可能已被放行的玩家 = 同一名玩家在两处同时活着;销毁也没意义(重登同样要读 Redis)。
	//   B4  kUnchanged        epoch == 缓存值 → 正向证据一:ResumeTravelAfterRevocation 按原 epoch 把 R 换回新 H,回 1 之后
	//                         清 markEpoch(脚本已删本族标记,不再登记撤回 —— 否则撤回应答之前 Redis 一断,IsSceneChangeBusy
	//                         会把玩家一直挡到撤回确认)、AbortTravelHandoff 解冻(kSucceeded 静默,其余回失败 tip)。
	//                         恢复结果未知同 B2:保持冻结,由 1s 冻结扫描重发。
	//   B5  kRolledBackToSelf 回执 == 本次标记原文、markEpoch == 缓存值、epoch ≥ markEpoch+2 且 == location.owner_epoch、
	//                         location 指回本节点本 zone → 正向证据二:先确认能形成完整存盘记录,再经 ResumeTravelAfterRevocation
	//                         按回滚 epoch 换回新 H,回 1 之后采纳 epoch → 清 markEpoch → rolled_back_adopted +1
	//                         → AbortTravelHandoff 解冻 → SavePlayerImpl(强制写一次)。恢复结果未知同 B4。
	//                         这是"节点不得自己读 Redis 取 epoch"(CZ-3)的唯一例外,三条前提写死:原子脚本先删本族标记;
	//                         回执逐字节等于本次标记原文;location 指回本节点本 zone。
	//   B6  kReceiptAnomaly   回执是本次原文,B5 其余条件任一不成立(键被淘汰后补种 / 新旧 SM 混跑 / 数据写坏)→ 判不清:
	//                         rollback_receipt_anomaly +1,ConcludeHandoffAfterMarkSent(kReceiptAnomaly,tip + 34 + 不存盘销毁)。
	//                         可以踢:回执是本次原文说明回滚之后再无新落点,能用本会话发 EnterScene 的只有冻结中的本节点。
	//   B5′ kRollbackUnconfirmed 回执是本次原文的待确认形态(scene_manager 回滚了这次交接 —— 推路由失败或铸造没确认落盘 ——
	//                         回滚本身还没确认落盘,
	//                         zone-redis-regression-guard-20261022.md §4.3.4)→ 不采纳:采纳等于拿着一个可能随切主消失的值继续持有、
	//                         再随强制存盘把写权行抬上去。rollback_unconfirmed +1,ConcludeHandoffAfterMarkSent(kRollbackUnconfirmed,
	//                         tip + 34 + 不存盘销毁),踢线的理由同 B6。玩家重登落回本节点时,scene_manager 先确认那次回滚落盘、
	//                         把回执改成正式回执,再下发 epoch。
	//   B7  kReturnedToSelf   epoch 变了、无本次回执,location 却指回本节点本 zone(放行后又回来 / 回滚链 / 键被淘汰读成 0)
	//                         → returned_after_grant +1,沿用下面"已放行"分支不存盘销毁;不踢(会话可能正合法地绑在本节点)。
	//   B8  kMovedElsewhere / B9 kLocationUnknown → "已放行"分支(不变)。
	// "已放行"分支:kSucceeded 是同 zone 放行的正常收尾(granted,routine 销毁);其它证据计 granted_without_reply 后销毁,
	// 此时若同时满足下面全部条件,**销毁之前**先回失败 tip(kZoneTravelTargetBusy)并紧跟踢线 34,让客户端断线回选服重登:
	//   a) travel_outcome::ShouldResetClientOnGrant(跨 zone,且证据是 kFailed / kNoReply);
	//   b) 实体上没有 UnregisterPlayer(玩家已在退出,会话由退出流程收尾;纵深防御);
	//   c) location 能解析,且是本次交接的等待落点(travel_outcome::IsAwaitingPlacementOfHandoff)。
	//   任一不满足只销毁,并 LOG_WARN 说明为何不踢。location 在回调里只解析一次,判定与这里的判据共用。
	// 应答回显的 owner_epoch_after_rollback 绝不参与判定(应答可能丢;回滚后第三方可凭转写标记铸出更新的 epoch,
	// 号码匹配的应答照样带着旧回显)。requestedAtMs 是交接代际,回调到达时不符即 no-op。
	//
	// evidence(不给默认值,调用方必须说清凭什么进来)。入口处非 kNoReply 的证据记到交接组件上;实际裁决
	// 用 travel_outcome::EffectiveEvidence(组件上记下的优先),取证回调里按回调那一刻的组件再取一次 ——
	// 应答在看门狗那次核实已发出、尚未回来时到达,同样以应答证据为准:
	//   kSucceeded:同 zone 放行的成功应答(无 redirect),或进场路由已经把交接中的玩家就地放进了新场景
	//               (EnterScene 3.2 步,不等应答 —— 应答可能丢)。归属没动 = 重发后落回了本节点
	//               (同物理节点不铸造 epoch),静默解冻;归属已动 = 正常放行。
	//               这条路也必须经过取证脚本的删除:否则标记会带着没变的 epoch 再活 300s,玩家解冻后继续
	//               产生新状态,下一次跨节点 EnterScene 会凭这份旧标记被直接放行,新节点读到的是旧档。
	//   其它:归属没动 = 交接未成,解冻并回失败 tip;归属已动按上面各行。
	static void ResolveTravelOutcome(Guid playerId, uint64_t requestedAtMs, const char *reason,
									 travel_outcome::Evidence evidence);

	// ResolveTravelOutcome 取证脚本应答的处置(判定表 B2 形状非法 / B4–B9),只由它的 EVAL 回调调用。
	// 参数都是回调按值捕获的:id + 代际 + 发起取证时的缓存 epoch + 原因文本 + 发起时的证据(§11.7,不绑对象)。
	// 回调到达时实体不在 / 代际不符即 no-op;reply 为空(连接断开)按 B2 处理。
	static void JudgeTravelOutcomeReply(Guid playerId, uint64_t requestedAtMs, uint64_t cachedEpoch,
										const std::string &reasonText, travel_outcome::Evidence dispatchedEvidence,
										const redisReply *reply);

	// 冻结上限到期的单个处置(EnforceTravelFreezeCaps 收集阶段之后逐个调)。按 id 重查实体与交接组件、重算冻结时长、
	// 重新 DecideFreezeCap,不信任收集阶段的判定(前一个玩家的处置可能已经改了 registry)。
	static void ExpireTravelFreeze(Guid playerId, travel_freeze_cap::Clock::time_point now);

	// "handoff 标记的 SET 已发出、归属在本节点核实不了"的统一收口。
	// 前置条件:SET 已发出(requestedAtMs != 0,travel_freeze_cap::IsHandoffMarkSent);被破坏时 LOG_ERROR 并退回
	// AbortTravelHandoff(SET 未发出一侧,按 I0 安全)。
	// 动作:
	//   * 该玩家还有未落地的存盘 → 不销毁,返回 false(每次交接只告警 / 计数一次),由下一拍上限扫描重判。
	//     这是冻结硬上限唯一允许的例外:此刻不存盘销毁,那笔在途存盘随后落地会把盘改回中间态、成为永久状态;
	//   * 否则:会话活着且实体不在退出中 → 先发失败 tip + 踢线 34(reason = 同一个 tip:跨 zone kZoneTravelTargetBusy,
	//     同 zone kEnterSceneFailed),再 DestroyDeposedPlayer(不存盘),返回 true。**必须先踢再销毁**:
	//     DestroyDeposedPlayer 会摘会话,之后两条都发不出去。
	// 为什么不解冻:标记已发出,scene_manager 随时可能(或已经)凭它放行并推进 epoch,解冻 = 同一玩家两处同时活着
	//   (SET 发出后只有 ResolveTravelOutcome 的两类正向证据能解冻:原子删掉本族标记后读到 epoch 未变,或读到本次标记
	//   原文的回滚回执且交叉校验成立。本函数手里两样都没有)。
	// 为什么不发任何 Redis 命令、不撤回标记:走到这里多半就是 Redis 不可用;销毁之后"标记时刻的状态已落盘、本节点
	//   不再持有"成了事实,标记与断线释放标记 A1′ 同义 —— 重登挑到别的节点凭它过换手门,同节点重登由入场登记删掉;
	//   撤回只会伤活性(18 循环)。例外是 B6 与 B5′(site=travel_receipt_anomaly / travel_rollback_unconfirmed):取证脚本已在
	//   同一原子步骤里删掉本族标记(原标记 E:t 与转写出来的 E+2:t),Redis 里没有可当 A1′ 用的标记;重登被挑到别的节点会一直回
	//   ErrHandoffPending,直到 location 被 LeaveScene 清掉或挑回本节点。只伤活性,B6 按设计应恒为 0,B5′ 只在 Redis 刷盘或
	//   副本落后期间出现。
	// 为什么同 zone 也踢:此刻 epoch 状态未知(已放行且会话已改绑 / 已放行但路由丢了 / 没放行 / 铸造后又回滚),
	//   后三种不踢就是一条哑连接,scene 又没有强制 gate 断开的 RPC;只有第一种会多踢一次,数据安全。
	// 调用点(site 只进日志、并作 DestroyDeposedPlayer 的 reasonTag):冻结上限(ExpireTravelFreeze)、enter_scene 阶段
	// 晚发闸、SET 之后发现没有 gate 会话、SET 之后发现没有 scene_manager(这三处都在 PublishAndEnterTravel)、
	// 取证读到本次回执但交叉校验不成立(JudgeTravelOutcomeReply,判定表 B6)。
	static bool ConcludeHandoffAfterMarkSent(Guid playerId, travel_freeze_cap::MarkSentSite site,
											 travel_freeze_cap::Clock::time_point now);

	// 疏散 / 排空的改派请求本体(EnterScene(zone=本 zone, scene_id=0))。票据按值传入:
	// 调用时本地实体多半已经销毁。
	// 返回发出的关联号;0 = 没发出去(scene_manager 注册表为空。号恒非 0,0 是天然的哨兵)。
	// trackSeq = 这次改派在待确认表里的条目号,0 = 未跟踪。非 0 且条目仍在 kMarkWriting 时,**先**把号记到条目上
	// (Table::MarkSent:转 kAwaitingReply,应答与 settle 的钟从此刻起算)**再**交给 gRPC —— 统一出口
	// SendCorrelatedEnterScene 的前置条件"先记到等待者上再发"。应答 / 传输失败回来时靠这个号认领。
	// 托管票据发托管落点:hosted_placement 置位、不带 gate,会话号与代次是断开那次登录(scene_manager 的请求形状预检要求)。
	static uint64_t SendEmergencyRelocateEnterScene(Guid playerId, const EmergencyRelocateTicket &ticket,
													uint64_t trackSeq, EnterSceneDone done);

	// 持久存盘已有成功证据后，发布本代标记并等待本次 EnterScene。看门狗与归属核实仍由交接状态机裁决。
	struct TravelMarkAttempt;
	static boost::cobalt::task<void> PublishAndEnterTravel(TravelMarkAttempt attempt);

	// 交接的 EnterScene 应答(DispatchEnterSceneReply 分到 kTravelHandoff / kLegacyTravelHandoff 才会进来,
	// 调用时实体有效、交接组件在)。
	//   * requestedAtMs == 0 / 组件不在   → 不可达(号只在 SET 回调里、requestedAtMs 置位之后才写),防御性 LOG_ERROR 后返回;
	//   * error_code != 0               → 不能直接解冻:失败应答不证明 scene_manager 没铸造过 epoch
	//                                     (例如路由发送失败后的回滚本身也可能失败,或回滚已把 epoch 推进两格)。
	//                                     日志带上 owner_epoch_after_rollback 回显,然后以证据 kFailed 走
	//                                     ResolveTravelOutcome 核实后再决定解冻 / 采纳回滚 / 销毁;跨 zone 且确认已被
	//                                     放行时,销毁之前先回失败 tip 并紧跟踢线 34(客户端没拿到重定向,
	//                                     不踢就挂在哑连接上);
	//   * 带 redirect                   → 跨 zone 放行,scene_manager 已推进 epoch,本节点不再持有该玩家:
	//                                     与退出同款销毁(摘场景 / 摘会话 / 销毁实体),**不再存盘**;
	//   * 无错无 redirect、目标是本 zone → 同 zone 放行的正常形态。是交给了别的节点还是重发后落回了
	//                                     本节点,应答本身分不出来,以 kSucceeded 走 ResolveTravelOutcome 按 epoch 判;
	//   * 无错无 redirect、目标是别的 zone → 协议异常,LOG_ERROR 后以 kAnomalous 走 ResolveTravelOutcome
	//                                     (已被放行时只销毁、不踢线)。
	// correlated:true = 应答号与本代交接记下的号相等(kTravelHandoff);false = 旧版 SM 没回显、按 player_id
	// 退回来的(kLegacyTravelHandoff)。本项只用于日志。GO-2 **从不凭应答回显采纳** epoch —— correlated 为 true 也不采纳:
	// EnterSceneResponse.owner_epoch_after_rollback 只进日志,采纳只认 ResolveTravelOutcome 原子取证读到的 Redis 回执
	// (判定表 B5),"外来 epoch 进入裁决"在任何版本组合下都不会发生。
	static void HandleTravelEnterSceneReply(entt::entity playerEntity, Guid playerId,
											const ::scene_manager::EnterSceneResponse& resp, bool correlated);

	// 普通换图的 EnterScene 应答(DispatchEnterSceneReply 分到 kSceneChange / kLegacySceneChange 才会进来;
	// 在途组件已由 Dispatch 按值抄下并摘掉,target 按值传入,从类型上排除 remove 之后引用悬空):
	//   * playerRequested=false          → 队伍跟随的应答:18(队长在本 zone 别的节点)按同一个目标起服务器发起的交接
	//                                      (TravelInitiator::kServer,team-follow-server-trail.md §3.7),其余被拒只记日志;
	//                                      都不回 tip;
	//   * error_code == 18               → 目标场景在别的节点:用记下的目标 StartTravelHandoff(本 zone)——§11.2 被动交接链;
	//   * 其它非 0                       → 换图失败,回 SceneChangeRejectionTip 给的 tip(EnterSceneC2S 的同步应答早已返回
	//                                      "已受理");
	//   * 0                              → 同节点换图成功,组件已摘,无事可做。
	static void HandleSceneChangeEnterSceneReply(entt::entity playerEntity, Guid playerId,
												 PlayerSceneChangeInFlightComp target,
												 const ::scene_manager::EnterSceneResponse& resp);

	// EnterScene 应答看门狗:一次性定时器,PublishAndEnterTravel 发出 EnterScene 时挂一次,到期时若同一代(requestedAtMs
	// 相同)的交接仍在途,以 kNoReply 走 ResolveTravelOutcome。不取消:应答已到而没能裁决时它照样到期,带进去的 kNoReply
	// 会被交接组件上记下的应答证据覆盖(travel_outcome::EffectiveEvidence)。核实没有结果时不重挂它,由 1s 冻结扫描重做。
	// 只按值捕获 playerId + 代际 + 原资格,回调里按 id 回查实体(§11.7)。
	// 预算 travel_freeze_cap::kReplyBudget(30s):muduo 定时器唤醒(已按单调时钟到期),仍按单调截止时刻复核 —— 提前 1s 以上醒来
	// 就按剩余时间重挂(计 watchdog_early_fire),容差 1s 以内直接执行。重挂次数不封顶,整段冻结由冻结硬上限封顶。
	static void ArmTravelReplyWatchdog(Guid playerId, uint64_t requestedAtMs);

	// 存盘阶段看门狗:覆盖"已冻结、存盘在途、交接还没发起(requestedAtMs == 0)"这一段 ——
	// 应答看门狗要到 EnterScene 发出才挂,Redis 长时间不可用时本看门狗是这一段的主兜底;它没能按时触发时
	// (例如 loop 长时间阻塞推迟了 muduo 定时器),存盘晚于 35s 才落地的由晚发闸(BeginTravelHandoff 的 set_mark 阶段)
	// 拦下不写标记,一直不落地的由 70s 冻结上限的"标记未发出"分支(ExpireTravelFreeze)收口:不解冻,等存盘落定之后
	// 不存盘销毁。到期仍未发起就 AbortTravelHandoff(标记没写,不可能已被放行;它先撤销交接资格,Redis 回 1 才解冻)。
	// 代际用 PlayerFrozenComp.frozenAtMs。
	// 预算 travel_freeze_cap::kSaveBudget(30s),与应答看门狗同样按单调截止时刻复核(容差 1s)。
	static void ArmTravelSaveWatchdog(Guid playerId, int64_t frozenAtMs);
};
