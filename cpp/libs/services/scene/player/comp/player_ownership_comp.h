#pragma once

#include <chrono>
#include <cstdint>
#include <optional>
#include <string>
#include <string_view>

#include "engine/infra/storage/redis_cluster/redis_slot.h"

// 玩家归属三件套 —— 跨 zone 场景传送阶段 1 的 C++ 半边。
//
// 设计:docs/design/cross-zone-scene-travel.md §3 CZ-2..CZ-5、§6 不变量;
//       docs/design/scene-owner-reentry-barrier.md §3.3、§6。
//
// 三个组件都是纯运行时标记:不入 PlayerAllData、不序列化、不跨进程。它们描述的
// 是"这份数据归谁、由谁持有、正在交给谁",而这三件事只由 scene_manager 的
// EnterScene 闸口决定,节点只缓存、只校验、不铸造。
// 唯一的非路由写入口(GO-2 §12.8 判定表 B5):源端 ResolveTravelOutcome 在交接被 scene_manager 单调回滚到本节点时,
// 采纳 Redis 里回滚后的 owner_epoch(≥ E+2)。三条前提写死,缺一不可:同一段原子脚本先删掉本次交接这一族标记;
// location.rollback_receipt 逐字节等于本次标记原文(正式回执);location 指回本节点本 zone(且 epoch 至少前进两格)。
// 回执是待确认形态(kPendingRollbackReceiptPrefix + 标记原文)时一律不采纳(判定表 B5′):那次回滚还没确认落盘。
// 以后任何"读 Redis 采纳 epoch"的新代码都必须同时满足这三条(scene-owner-reentry-barrier.md §3.3)。
//
// ── Redis 键契约(Go 与 C++ 两边必须一字不差,改任何一边都要同步另一边)──
//   player:{player_id}:owner_epoch  纯十进制整数字符串(< 2^53)。只由 scene_manager 推进,单调递增、只进不退:铸造取
//                                    max(当前值 + 1, 墙钟毫秒)(zone-redis-regression-guard-20261022.md §4.3.1),不保证
//                                    恰好 +1;推路由失败或铸造没确认落盘之后的回滚再 INCR 一格(铸出值 M → M+1),无资格
//                                    撤销也 INCR 一格;任何值都不会被铸两次。节点在入场登记、写交接 / 释放标记、取证与恢复
//                                    资格时按它做条件比对;存盘的写权由 TiDB 写权行判,不再比这个键。
//   player:{player_id}:handoff      值 "{epoch}:{saved_at_ms}",语义 = 这一刻的状态已落盘、写它的节点
//                                    不再持有;EX 300 秒。scene_manager 只比对、从不删除。
//                                    **写入方与删除方不止一处**(写入口与各自消费的资格原件对照见
//                                    cross-zone-scene-travel.md「2026-10-23 r2-lc#1 / r2-lc#2:迟到标记写的写入口对照」):
//                                    写:BeginTravelHandoff(交接,存盘落地回调之后)、DispatchEmergencyRelocate
//                                        (疏散 / 排空改派,owner_epoch 条件写)、A1′(干净退出收敛、实体销毁前,
//                                        owner_epoch 条件写)、会话结束凭证(本节点完全不持有时消费核对过的资格原件,
//                                        location-release-binding.md §3.3)、scene_manager 回滚转写(推路由失败的 bump 回滚,只在
//                                        所凭原标记原样还在时,把它转写成 "{N+2}:{同一 saved_at_ms}",后缀逐字节不变)、
//                                        改派踢线前的兜底补写(疏散 / 排空的改派核实出没生效、要踢线时,按核实读到的
//                                        owner_epoch 条件写;已有同代标记时不写,见 relocate_confirm::DecideCredential)。
//                                    删:WithdrawHandoffMark(撤销本次资格时按 saved_at_ms 删)、ResolveTravelOutcome(原子取证脚本按
//                                        saved_at_ms 只删本次交接这一族:"E:t" 与转写出来的 "E+2:t")、
//                                        入场登记(RoleAdmissionSystem 发 handoff_sql_barrier::kRegisterFenceLua:owner_epoch
//                                        等于路由的 E 且资格原件 CAS 成功才登记,同一原子步骤删掉代际 ≤ E 的继承标记;
//                                        之后的 A2′ 只读核对、不删任何键;不带 owner_epoch 的路由在登记就被拒)。
//                                    不要假设"同节点新实体上不可能有有效标记":上一任的 A1′ 就写在同节点上,
//                                    只有入场登记能保证新持有期间不留有效标记。
//   player:{player_id}:location     PlayerLocation proto 二进制(Go 写),含 owner_epoch;路由失败回滚恢复出的那一条
//                                    还带 rollback_receipt(被回滚那次铸造所凭的标记原文,与 INCR 同一段 Lua 原子写入,
//                                    任何新落点整条重写 location 时随之消失)。回执有两种形态(zone-redis-regression-guard-
//                                    20261022.md §4.3.4 两段回执):正式回执 = 标记原文,只在回滚后的 epoch 已确认落盘时出现;
//                                    待确认回执 = kPendingRollbackReceiptPrefix + 标记原文,回滚还在等落盘确认,不得采纳。
//                                    C++ 读 location 的地方:ResolveTravelOutcome
//                                    (唯一读 rollback_receipt 的)、队伍跟随、改派确认的只读核实(只读 zone / node / scene,
//                                    不读回执、不采纳 epoch)。
//
// ── epoch 的 0 语义 ──
//   0 = 未知:本实体的存盘没有归属围栏(player_mutability 判 kOwnerEpochUnknown,不许改、不许消费资产)。
//   非 0 时"节点缓存值 == 写权行当前值"才允许写,否则本节点已被废黜。
namespace player_ownership
{
	// 玩家域键,带 {player_id} hash tag(docs/design/redis-player-store-cluster.md §5.2),同一玩家的键同 slot,
	// 多键 Lua 才合法。与 Go 逐字一致:go/shared/ownerepoch(OwnerEpochKey、HandoffKey)、go/shared/handofffence.Key、
	// go/shared/redisslot.LocationKey;金样见 cpp/tests/currency_test 的 PlayerDomainRedisKeysMatchGoContract。
	inline std::string OwnerEpochRedisKey(uint64_t playerId)
	{
		return "player:" + redis_slot::PlayerTag(playerId) + ":owner_epoch";
	}

	// 已落盘标记,字符串。别和交接资格 hash player:{id}:handoff_fence(handoff_sql_barrier.h)弄混,两个键只差后缀。
	inline std::string HandoffRedisKey(uint64_t playerId)
	{
		return "player:" + redis_slot::PlayerTag(playerId) + ":handoff";
	}

	// 交接资格 hash,字段名见 handoff_sql_barrier::kFenceField。
	inline std::string HandoffFenceRedisKey(uint64_t playerId)
	{
		return "player:" + redis_slot::PlayerTag(playerId) + ":handoff_fence";
	}

	// 玩家位置。值的解析只走 player_ownership::ParsePlayerLocationElement(player_lifecycle.h),不要各抄一份。
	inline std::string LocationRedisKey(uint64_t playerId)
	{
		return "player:" + redis_slot::PlayerTag(playerId) + ":location";
	}

	// 持有者存活租约:字符串,值 = 持有进程的实例号(NodeInfo.node_uuid),PX kHolderLeaseTtlMs。
	// 只在本节点身份不确认期间由持有进程给内存里的每名玩家续(PlayerLifecycleSystem::RenewHolderLeasesAtRisk,每 3 秒一次);
	// scene_manager 只读:「持有节点已从 etcd 消失」的判死接管与判死释放之前看它,键还在就不按判死处理
	// (go/scene_manager internal/logic/holder_lease.go)。身份确认时不写:那时节点在 etcd 在册,判死的前提不成立。
	// 协调用途,存档的围栏仍是 TiDB 写权行。与 Go shared/ownerepoch.HolderLeaseKey 逐字一致,
	// 金样见 cpp/tests/currency_test 的 PlayerDomainRedisKeysMatchGoContract。
	inline std::string HolderLeaseRedisKey(uint64_t playerId)
	{
		return "player:" + redis_slot::PlayerTag(playerId) + ":holder_lease";
	}

	// 租约的存活毫秒数,直接作 SET ... PX 的实参。与 Go shared/ownerepoch.HolderLeaseTTL(15 秒)同值,
	// go/scene_manager holder_lease_test.go 按下面这一行原文核对,改值要两边同改。
	// 取值:要盖住几次续期失败(每 3 秒一次),又要比 scene_manager 的再入屏障(缺省 20 秒)短 ——
	// 进程真死了租约先过期,不给死节点的接管加延迟。
	inline constexpr std::string_view kHolderLeaseTtlMs = "15000";

	// 存档写权行上见过的最大代次:字符串,规范十进制,EX kOwnerEpochStoreObservedTtlSec。认领被 go/db 以 STALE_OWNER /
	// NOT_HOLDER 拒绝时,scene 把应答里写权行的代次用 kRecordStoreObservedOwnerEpochLua 写进来(只升不降,
	// PlayerLifecycleSystem::HandlePlayerStoreClaimed);scene_manager 铸造时读它,新铸的代次越过它
	// (go/scene_manager internal/logic/owner_epoch.go mintTargetEpoch)。玩家域 Redis 回退、铸造的墙钟又落后于丢掉的
	// 那次铸造时,只靠墙钟地板会一直铸出写权行已经越过的代次;有了它,被挡住的玩家重登一次就恢复
	// (docs/design/player-save-direct-commit.md §9 第 8 条第三款)。代次仍然只由 scene_manager 推进,scene 只报告见到的值。
	// 只是活性提示,不参与任何围栏判定(存档的围栏是 TiDB 写权行):丢了、过期了、被 Redis 回退吞掉,下一次认领被拒时再报一次。
	// 与 Go shared/ownerepoch.StoreObservedKey 逐字一致,金样见 cpp/tests/currency_test 的 PlayerDomainRedisKeysMatchGoContract。
	inline std::string OwnerEpochStoreObservedRedisKey(uint64_t playerId)
	{
		return "player:" + redis_slot::PlayerTag(playerId) + ":owner_epoch_store_observed";
	}

	// 存档观察代次的存活秒数(7 天,同 owner_epoch_confirmed),直接作 SET ... EX 的实参。只管回收:
	// 过期之后这名玩家最多再被挡一次,认领被拒时又会写回来。
	inline constexpr std::string_view kOwnerEpochStoreObservedTtlSec = "604800";

	// 单调写入存档观察代次。KEYS[1] = OwnerEpochStoreObservedRedisKey;ARGV[1] = 写权行代次(规范十进制,非 0);
	// ARGV[2] = kOwnerEpochStoreObservedTtlSec。键里已有不小于它的规范值时不动、回 0;否则写入、回 1。
	// 键里是坏值时直接覆盖(scene_manager 读到坏值按 0 处理)。数值按「先比位数、再逐字节」比较,不转成 Lua 的 double
	// (超过 2^53 的整数在 double 里不精确),也不用字符串的 < (Redis 按 LC_COLLATE 比较)。
	// go/scene_manager internal/logic/owner_epoch_crosslang_test.go 取这段原文在 miniredis 上跑。
	inline constexpr std::string_view kRecordStoreObservedOwnerEpochLua = R"(
local function bytecmp(a,b)
    if #a~=#b then if #a>#b then return 1 else return -1 end end
    for i=1,#a do
        local x,y=string.byte(a,i),string.byte(b,i)
        if x~=y then if x>y then return 1 else return -1 end end
    end
    return 0
end
local function canonical(s)
    return type(s)=='string' and #s>0 and #s<=20 and string.match(s,'^[1-9]%d*$')~=nil
        and bytecmp(s,'18446744073709551615')<=0
end
if not canonical(ARGV[1]) then return redis.error_reply('OWNER_EPOCH_STORE_OBSERVED bad epoch') end
local current=redis.call('GET',KEYS[1])
if canonical(current) and bytecmp(current,ARGV[1])>=0 then return 0 end
redis.call('SET',KEYS[1],ARGV[1],'EX',ARGV[2])
return 1
)";

	// 离线托管角色的在场心跳:字符串,值 = 写入进程的实例号(NodeInfo.node_uuid,只供排障),存活时长见 hosted_presence.h。
	// 由此刻对这名托管角色负责的 scene 节点续(PlayerLifecycleSystem::RefreshHostedPresence):托管着他、带着托管改派票据退出中、
	// 持有托管改派待确认条目、持有托管落点看护。player_locator 只读:续租时键不在 = 没有节点对他负责,按托管归位信息替他重新落点
	// (docs/design/player-connection-lost-hold.md §4.5)。协调用途,与 Go shared/redisslot.HostedPresenceKey 逐字一致,
	// 金样见 cpp/tests/currency_test 的 PlayerDomainRedisKeysMatchGoContract。
	inline std::string HostedPresenceRedisKey(uint64_t playerId)
	{
		return "player:" + redis_slot::PlayerTag(playerId) + ":hosted_presence";
	}

	// 托管归位信息:字符串,值格式与存活时长见 hosted_presence.h(FormatReturnRecord、ReturnRecordTtlSec)。值只由托管着他的节点
	// 随在场心跳写;player_locator 读它组托管归位请求,续租时按当下的月卡对齐存活,归属修订被 scene_manager 判失效时按原文删。
	// 与 Go shared/redisslot.HostedReturnKey 逐字一致。
	inline std::string HostedReturnRedisKey(uint64_t playerId)
	{
		return "player:" + redis_slot::PlayerTag(playerId) + ":hosted_return";
	}

	// 挂机月卡的读投影:字符串,值 = 十进制到期 Unix 秒,SET 时带 EXAT 到期(docs/design/afk-monthly-card.md §5)。
	// 事实源是存档里的 PlayerUint64Comp.afk_pass_expires_at;只有 AfkPassSystem 按已提交的值写(提交回调、加载、托管心跳)。
	// 读方是 player_locator(续断线租约、托管归位);scene 自己读内存,不读它。与 Go shared/redisslot.AfkPassKey 逐字一致。
	inline std::string AfkPassRedisKey(uint64_t playerId)
	{
		return "player:afk_pass:" + redis_slot::PlayerTag(playerId);
	}

	// 交接标记的值格式 "{epoch}:{saved_at_ms}"。scene_manager 只解析冒号前的 epoch 与当前
	// owner_epoch 比对;saved_at_ms 仅供排障(看"落盘到放行"隔了多久)。
	inline std::string HandoffRedisValue(uint64_t epoch, uint64_t savedAtMs)
	{
		return std::to_string(epoch) + ":" + std::to_string(savedAtMs);
	}

	// 待确认回执的前缀(见文件头的 location 契约)。与 Go shared/ownerepoch.PendingRollbackReceiptPrefix 逐字一致,
	// go/scene_manager owner_epoch_crosslang_test.go 按下面这一行原文核对,改写法要两边同改。
	// 标记原文只由数字与一个冒号组成,带这个前缀的串不可能等于任何标记原文。
	inline constexpr std::string_view kPendingRollbackReceiptPrefix = "pending:";

	// 本次标记 "{epoch}:{saved_at_ms}" 的待确认回执:scene_manager 的凭标记回滚(推路由失败,或铸造没确认落盘)先写这一形态,
	// 回滚确认落盘才改成标记原文(正式回执)。取证读到它说明这次回滚还没确认落盘,不得采纳(判定表 B5′)。
	inline std::string PendingRollbackReceiptValue(uint64_t epoch, uint64_t savedAtMs)
	{
		return std::string(kPendingRollbackReceiptPrefix) + HandoffRedisValue(epoch, savedAtMs);
	}

	// 交接标记 TTL。放行后标记已无意义,300s 足够覆盖"源存盘落地 → 客户端重定向 →
	// 目标 zone 落点"的整条链(票据本身只有 5 分钟),过期即自然回收。
	inline constexpr int kHandoffMarkTtlSec = 300;
} // namespace player_ownership

// 玩家归属 zone,与进程所在 zone 无关。存盘不按它选库,落点由认领返回。
// 值来自 RoutePlayerEvent.home_zone_id → PlayerEnterGameNodeRequest.home_zone_id,
// 建实体时挂上;节点**不得**自己去 data_service 查(CZ-3:两次改派挨近时会读到后一次的值)。
//
// homeZoneId == 0:未知(gate / scene_manager 未填)。存盘不看它(规格 §7.1),只用于跨 zone 判定和日志。
struct PlayerHomeZoneComp
{
	uint32_t homeZoneId{0};
};

// 本节点持有该玩家时的归属 epoch(scene_manager 铸造,随 RoutePlayerEvent 下发)。
// 存盘时写进 SavePlayerRequest.owner_epoch,go/db 在提交事务里按写权行判定。
//
// epoch == 0:按构造不可达(scene_manager 对观察值为 0 的落点一律铸造,角色登记 RoleAdmissionSystem::RequestEnter
// 拒掉 epoch 0 的路由)。真出现时这个实体的存盘一律被拒(SubmitPlayerSave 不发,go/db 的 validateSave 也回 INVALID),
// 没有不带围栏的写。
// 重连 / 顶号路径若请求带非 0 epoch,取 max 更新:epoch 单调,Redis 当前值 ≥ 见过的最大值,
// 取 max 能挡住两条乱序到达的路由请求把缓存值倒退、进而把自己误判成被废黜。
// 写入口只有三个,都只升不降:路由(EnterScene 的 ctx.ownerEpoch);换了客户端的复用认领成功(CompleteReuseAfterClaim,
// 取认领响应里的代次,那也是某次路由给的);ResolveTravelOutcome 的 B5 采纳(前提见文件头"唯一的非路由写入口")。
struct PlayerOwnerEpochComp
{
	uint64_t epoch{0};
	// 只由本次已确认入场的原 fence 登记回包写入(AdoptRoleAdmission:入场时,换了客户端的复用提前到发起认领时),
	// 以及本实体自己那次交接撤销 / 恢复成功时换成新原件；冻结/退出/补写不得反查新 holder。
	// 里面的 E 可能比上面的 epoch 大:等认领期间登记已是新的,写权还没有结论。
	std::string handoffFence;
};

// 归属交接在途(CZ-5 源端释放链):冻结输入 → 存盘落地 → 写 handoff 标记 → 请求 EnterScene(目标)
// → 应答放行则销毁本地实体 / 应答错误则核实后解冻回 tip。两种交接共用这一个组件、同一条链:
//   * 跨 zone 传送        targetZoneId != GetZoneId()。入口是客户端 RPC
//                          SceneSceneClientPlayer.TravelToZone(PlayerLifecycleSystem::RequestZoneTravel
//                          校验 CZ-6)。放行的应答带 Redirect。
//   * 同 zone 跨节点换图  targetZoneId == GetZoneId()。入口是普通 EnterScene 被 scene_manager 以
//                          ErrHandoffPending(18)暂拒:scene 节点事先不知道目标场景在不在本节点,
//                          被拒才知道要"先存盘、出示标记"再请求一次。放行的应答**没有 Redirect**
//                          (error_code=0),只能靠 owner_epoch 变没变区分"已交给别的节点"与
//                          "重发后又落回本节点"(见 ResolveTravelOutcome)。
//
// 只由 PlayerLifecycleSystem::StartTravelHandoff 挂(唯一入口),并同时挂 PlayerFrozenComp 冻结输入
// (业务系统已按 PlayerFrozenComp 拦写,交接复用同一道闸)。两者成对挂、成对摘。
//
// 成员逐个赋值,不要用聚合初始化:字段还会加,位置参数一错位就是静默的错目标。
//
// targetZoneId  目标 zone;0 非法。等于本 zone = 同 zone 跨节点换图。
// sceneId       目标场景实例 id,填进 EnterSceneRequest.scene_id;0 = 不指定实例。跨 zone 传送恒为 0
//               (目标 zone 的实例由它自己的 scene_manager 挑);同 zone 换图照抄被 18 拒掉的那次
//               请求(加入已有镜像 / 副本时非 0)。
// sceneConfigId 目标地图配置 id,填进 EnterSceneRequest.scene_conf_id;0 = 让 scene_manager
//               按世界频道表挑大世界(与紧急疏散同款)。
// requestedAtMs 0 = 交接尚未发起(等本次存盘落地);非 0 = handoff 标记的 SET 可能已发出(已进缓冲 / 已执行 /
//               结果未知);EnterScene 发没发看 enterSceneCorrelationId。它在 SET 的 command() 之前就写了,命令发不
//               出去或 SET 收到 ERROR 应答时转 AbortTravelHandoff:先撤销资格,Redis 回 1 才摘组件,在那之前它仍非 0
//               (fail-closed,同 travel_freeze_cap::IsHandoffMarkSent)。冻结上限与晚发闸按它切"标记已发出":
//               已发出一侧它们只销毁、不解冻。
//               发起之后本节点**不得再写**该玩家(SavePlayer 直接跳过):标记一旦落地,
//               scene_manager 随时可能放行并 INCR epoch,再写只会被 CAS 拒、徒增
//               stale_owner_write_rejected 噪声。也是 EnterScene 应答超时看门狗的代际:
//               看门狗到期时 requestedAtMs 若已变化,说明是另一次交接,不动。
// markEpoch     BeginTravelHandoff 写 handoff 标记时用的 owner_epoch;0 = 写标记的 SET 没发出去过,或已确定盘上没有
//               这份标记(SET 收到 ERROR 应答;ResolveTravelOutcome 的取证脚本已原子删掉本族标记,判定表 B4 / B5)。
//               与 requestedAtMs 一起还原标记原文 "{markEpoch}:{requestedAtMs}":取证拿它逐字节认回滚回执(判定表
//               B5),退出优先的撤回拿它标识条目(PlayerLifecycleSystem::WithdrawHandoffMark)。不能到那时再去读
//               PlayerOwnerEpochComp:重连 / 顶号路径会把它取 max 更新,读到的未必是写标记那一刻的值。
// hasRecordedEvidence / recordedEvidence
//               本次交接已拿到的、比"看门狗到期"更具体的裁决证据(travel_outcome::Evidence 的底层值,
//               见 player_lifecycle.h;这里存底层值是为了不让组件头依赖系统头)。由
//               PlayerLifecycleSystem::ResolveTravelOutcome 在入口记下:应答 / 路由落点带来的证据若没能当场裁决,
//               之后再进来的(1s 冻结扫描的重做、不取消的应答看门狗)带的都是 kNoReply,裁决时必须用这里的证据,
//               否则同 zone 成功会补假失败 tip、跨 zone 协议异常会被当成"没收到应答"踢线。纯内存,随组件销毁。
// enterSceneCorrelationId
//               本代交接那条 EnterScene 的关联号(EnterSceneRequest.correlation_id),由 PublishAndEnterTravel
//               在发送时取号写入;0 = 交接的 EnterScene 还没发(SET 在途或还没开始)。只有回显号与它相等的
//               应答才算本代交接的应答(PlayerLifecycleSystem::DispatchEnterSceneReply)——requestedAtMs 在
//               SET 发出前就已置位,拿它当"已发"判据会把 SET 在途期间到达的外来应答错吃成交接证据。
//               每代只写一次;若被重写,只认最新一次。
//               冻结上限的收口日志也用它判"交接的 EnterScene 发没发出去"(enter_scene_sent=),不另设字段。
// frozenAtSteady
//               单调时钟(steady_clock)上的冻结起点,只由 StartTravelHandoff 与 PlayerFrozenComp 同时写,之后不改。
//               冻结硬上限与晚发闸(travel_freeze_cap.h)都以它为准。缺省值(时钟纪元)= "未打点":上限扫描发现时
//               就地补记为当前时刻并计 freeze_unstamped,不当作到期(漏打点只会晚处置,不会下一拍就被销毁)。
//               不复用 PlayerFrozenComp.frozenAtMs:那是墙钟,而且它是存盘阶段看门狗用来认代际的,不能动。
//               类型必须与 travel_freeze_cap::Clock::time_point 一致(player_lifecycle.cpp 有 static_assert);这里
//               直接写 std::chrono::steady_clock 而不包含 travel_freeze_cap.h,是为了不让这个被二十来个业务系统
//               间接包含的组件头依赖系统头。
// destroyDeferralReported
//               "handoff 标记已发出、该销毁了,但还有未落地的存盘,推迟销毁"(ConcludeHandoffAfterMarkSent)的
//               ERROR 与 destroy_deferred_unsettled_save 计数每次交接只打 / 只计一次;随组件销毁。
// serverInitiated
//               服务器替玩家发起的交接(组队跟随换到本 zone 别的节点,team-follow-server-trail.md §3.7):玩家没在等结果,
//               交接未成只记日志、不回失败 tip(AbortTravelHandoff)。离线托管中的角色只能由服务器发起,交接的重发改为
//               托管落点(不带 gate,player-connection-lost-hold.md §4.2)。"标记已发出、归属核实不了"仍按原规则踢线 ——
//               那是数据一致性的收口,与谁发起无关。只由 StartTravelHandoff 写。
struct PlayerTravelHandoffComp
{
	uint32_t targetZoneId{0};
	uint64_t sceneId{0};
	uint32_t sceneConfigId{0};
	uint64_t requestedAtMs{0};
	uint64_t markEpoch{0};
	bool serverInitiated{false};
	bool hasRecordedEvidence{false};
	uint8_t recordedEvidence{0};
	uint64_t enterSceneCorrelationId{0};
	std::chrono::steady_clock::time_point frozenAtSteady{};
	bool destroyDeferralReported{false};
	// 值捕获冻结前资格、拟发布资格及稳定撤销后继。回调必须同时核这些原值，不能命中新实体。
	std::string holderFence;
	std::string publishedFence;
	std::string revokedFence;
	std::string resumeFence; // 发出前固定，已提交丢回包只重放同一候选
	std::string resumeLocation;
	uint64_t resumeOwnerEpoch{0};
	// 核实归属(ResolveTravelOutcome)或随后的恢复没有结果(Redis 未连接 / 命令没发出 / 空应答或 ERROR),还欠一次核实:有值时由
	// 1s 冻结扫描(EnforceTravelFreezeCaps)按已固定的同一候选重做,值是上一次核实的原因(进日志)。每次核实开始时清空。
	std::optional<std::string> verifyRetryReason;
	// 撤销后继(新 H)。一经固定就是定局:这次交接不会再发布标记(BeginTravelHandoff),只等撤销确认后解冻。
	std::string cancelFence;
	// 撤销(cancelFence)或恢复(resumeFence)的命令在途;同一玩家同一时刻只有一条。
	bool cancellationPending{false};
	// 撤销脚本明确回 0(原资格已被别人轮换 / owner_epoch 已推进):1s 扫描不再重放 cancelFence,冻结到新 ctx 或硬上限。
	bool cancellationRefused{false};
	bool cancellationNotifyFailure{true};
	std::string cancellationReason;
};

// 本节点替在线玩家发出、应答还没回来的**普通** EnterScene(客户端换图 / 镜像创建后的自动进场 /
// 队伍跟随)。
//
// 为什么需要:EnterSceneResponse 不带请求内容(只回显 player_id 与 correlation_id)。scene_manager
// 以 18 暂拒时,只有靠它才知道"刚才要去哪"、才能用同一个目标起交接(StartTravelHandoff)。
// 应答按 correlation_id 对号(PlayerLifecycleSystem::DispatchEnterSceneReply),只有号相等的应答才会
// 摘它、起交接或回 tip,不再串号:过了 TTL 才到的迟到应答、上一次请求的应答对不上号,直接丢弃。
//
// 发送侧互斥(IsSceneChangeBusy)仍然必要,理由是**组件只有一个槽**:第二次登记会覆盖第一次的号,
// 第一次随后到达的 18 就对不上号而被丢弃,玩家既没换成图也收不到提示。旧版 scene_manager 不回显
// correlation_id(应答号为 0)时退回按 player_id 匹配,两条请求分不开,同样只能靠这道闸。
// 队伍跟随也必须挂:不挂的话发送侧闸看不见它,客户端换图会与它同时在途;旧版 scene_manager 下
// 跟随的应答仍会按 player_id 摘掉客户端那条换图的记录,那条随后到达的 18 找不到目标、同 zone
// 交接不发起。挂上之后同一玩家的普通 EnterScene 始终串行。
// 疏散 / 排空发的 EnterScene 不挂它(发完实体就销毁了):它们的等待者是改派待确认表(relocate_confirm.h),
// 应答与传输失败在"实体已不在"分支按关联号认领。
// 应答或传输失败到达即摘(DispatchEnterSceneReply / DispatchEnterSceneTransportFailure;生成的 gRPC 客户端
// 保证每次调用在 deadline 内以其一收场);完成通知永远不来时靠 sentAtMs 的 TTL(SceneManager deadline + 1s)
// 自然失效,不需要定时器。
//
// correlationId    本次 EnterScene 的关联号(EnterSceneRequest.correlation_id),由
//                  PlayerLifecycleSystem::RequestSceneChange 写入,经它登记的恒非 0;默认值 0 = 未登记。
//
// playerRequested  这次换图是不是玩家自己要的。true(默认)= 客户端在等结果:18 要起交接,其它失败
//                  要回 tip。false = 服务器替他发的队伍跟随:玩家没在等,18(队长在本 zone 别的节点)起
//                  服务器发起的交接(PlayerTravelHandoffComp.serverInitiated,2026-11-10 起取代 team-system.md
//                  DV-6 的"跟随不跨节点"),其它被拒只记日志、队员留在原场景,都不回 tip ——
//                  否则玩家会凭空收到一条"进入场景失败"。
struct PlayerSceneChangeInFlightComp
{
	uint64_t sceneId{0};
	uint32_t sceneConfigId{0};
	uint64_t sentAtMs{0};
	bool playerRequested{true};
	uint64_t correlationId{0};
};

// 本节点替在线玩家发出、还没完成的镜像 CreateScene(EnterSceneC2S 的镜像分支:先建镜像,再按回来的
// scene_id 自动进场)。
//
// 为什么需要:建镜像这一段 EnterScene 还没发,玩家身上没有 PlayerSceneChangeInFlightComp。不登记的话
// IsSceneChangeBusy 看不见它,这期间的客户端换图、跨 zone 传送、队伍跟随都会放行,与随后的自动进场
// 同时在途(client-request-ordering.md §7.2 第 7 条)。
//
// 为什么不复用 PlayerSceneChangeInFlightComp:那个槽记的是一条已经发出的 EnterScene(目标场景 + 关联号),
// EnterScene 应答按它分类(enter_scene_reply::Classify)。建镜像时既没有目标 scene_id,也没有 EnterScene
// 关联号;塞进那个槽,旧版 scene_manager 不回显号的 EnterScene 应答会按 player_id 把它当普通换图收尾,
// 退出链也会把它误判成"可能还有 EnterScene 应答要来"。两个组件由 IsSceneChangeBusy 一起判,对调用方仍是
// "同一玩家同时只有一件换图在途"。
//
// 按需状态(ecs-component-access-rules.md):只由 PlayerSceneSystem::RequestEnterMirrorScene 在发出之前创建;
// 由 CreateMirrorAndEnter 在恢复后按 token 认领并摘除。生成的 gRPC 客户端
// 保证每次调用的完成回调恰好一次(成功 / 业务失败 / 传输失败都会到);完成通知永远不来时,靠 sentAtMs 的
// TTL 自然失效,TTL 与普通换图取同一个值(SceneManager 的 gRPC deadline + 1s)。完成认领还要复核同一
// TTL:令牌匹配但已过期或 UTC 回拨,摘掉本槽后直接丢弃,不得给后来的换图推提示或自动进旧镜像。
//
// 普通换图/交接/退出提交、权威落点成功时也摘本组件:后来的意图永久取代旧镜像,不能只依赖可恢复的墙钟 TTL。
// token  本次建镜像的令牌(本线程单调递增,恒非 0)。完成回调按它认领,对不上说明已被顶替或实体已重建,丢弃。
struct PlayerMirrorCreateInFlightComp
{
	uint64_t token{0};
	uint64_t sentAtMs{0};
	uint32_t mirrorConfigId{0};
	uint64_t sourceSceneId{0};
};
