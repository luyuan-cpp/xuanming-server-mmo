#pragma once

#include <chrono>
#include <cstdint>
#include <functional>
#include <map>
#include <optional>
#include <string>
#include <utility>
#include <vector>
#include <entt/src/entt/entity/entity.hpp>

namespace muduo {
namespace net {
class EventLoop;
}
}

class CraftProxyStallInfo;
class GetSkillCraftingStateResponse;
class CraftSkillBookRequest;
class CraftSkillBookResponse;
class LearnSkillBookRequest;
class LearnSkillBookResponse;
class DismantleSkillBookRequest;
class DismantleSkillBookResponse;
class SealSkillBookRequest;
class SealSkillBookResponse;
class UnsealSkillBookRequest;
class UnsealSkillBookResponse;
class SetCraftProxyStallRequest;
class SetCraftProxyStallResponse;
class ListCraftProxyStallsResponse;
class ClaimScrollCollectionMilestoneRequest;
class ClaimScrollCollectionMilestoneResponse;
class BatchDismantleSkillBooksRequest;
class BatchDismantleSkillBooksResponse;
class AckCraftProxyDigestRequest;
class AckCraftProxyDigestResponse;
class SkillCraftMasterySnapshot;

// 有客户端请求在等的那次目录现读(PlayerCraftSystem::ReadProxyStallForRequest)最多等多久。到时按没读到处理:摊位不可用。
// 正常一次 HGET 是一毫秒上下;Redis 客户端在集群切换时会替一条命令重试到 10 秒(redis_slot_queues.h),请求等不了那么久。
// 代工请求先读组队权威、最后读目录,两段时限之和(player_team.h kRosterReadForRequestDeadline 1500 + 本值 = 1800)
// 必须小于 gate 场景 lane 的等待上限(nodes/gate/handler/rpc/client_scene_lane.h kMaxSceneLaneWait,2000),理由见那边的注释。
// 本值同时是「名单最多旧多久」的上界:名单读在前,目录读完才派发。
inline constexpr std::chrono::milliseconds kProxyStallReadForRequestDeadline{300};

// 率土式分卷宗永久技能制书、轻量化手艺熟练度与主城原子代打摊位系统。
// 只在 scene 逻辑线程调用；读路径不懒建 PlayerCraftComp；写路径接入 ClientRequestLedgerComp 幂等防重。
class PlayerCraftSystem {
public:
    // 启动/热更校验 EquipAffixQuality 与 SkillScrollCraft 表，并硬锁永久技能稀世占比 <= 10%。
    static bool ValidateTables();

    // 首测战斗验收期默认关闭“须制书解锁”门槛，验收完毕后按配置开启；单测可通过接缝切换。
    static bool IsCraftUnlockGateEnabled();
    static void SetCraftUnlockGateForTest(bool enabled);

    using CraftRollFn = uint32_t (*)(uint32_t bound);
    static void SetCraftRollForTest(CraftRollFn fn);

    static bool IsSkillBookUnlocked(entt::entity player, uint32_t skillTableId);
    static void FillMasterySnapshots(entt::entity player, SkillCraftMasterySnapshot& forgeOut,
                                     SkillCraftMasterySnapshot& scrollOut);

    static uint32_t GetState(entt::entity player, GetSkillCraftingStateResponse& response);
    static void CraftSkillBook(entt::entity player, const CraftSkillBookRequest& request,
                               CraftSkillBookResponse& response);
    static void LearnSkillBook(entt::entity player, const LearnSkillBookRequest& request,
                               LearnSkillBookResponse& response);
    static void DismantleSkillBook(entt::entity player, const DismantleSkillBookRequest& request,
                                   DismantleSkillBookResponse& response);
    static void SealSkillBook(entt::entity player, const SealSkillBookRequest& request,
                              SealSkillBookResponse& response);
    static void UnsealSkillBook(entt::entity player, const UnsealSkillBookRequest& request,
                                UnsealSkillBookResponse& response);
    static void SetProxyStall(entt::entity player, const SetCraftProxyStallRequest& request,
                              SetCraftProxyStallResponse& response);
    static void ListProxyStalls(entt::entity player, ListCraftProxyStallsResponse& response);
    static void ClaimScrollCollectionMilestone(entt::entity player,
                                               const ClaimScrollCollectionMilestoneRequest& request,
                                               ClaimScrollCollectionMilestoneResponse& response);
    static void BatchDismantleSkillBooks(entt::entity player, const BatchDismantleSkillBooksRequest& request,
                                         BatchDismantleSkillBooksResponse& response);
    static void AckProxyDigest(entt::entity player, const AckCraftProxyDigestRequest& request,
                               AckCraftProxyDigestResponse& response);

    // 跨节点/离线名匠代打共享摊位目录与口碑/热榜异步台账（控制集群 Redis Hash + 本地写穿/定时刷新缓存）。
    static std::string ProxyStallDirectoryKey(uint32_t zoneId);
    static std::string ProxyReputationLedgerKey(uint32_t zoneId);
    // 西市热榜的小时桶(设计稿 §2.6):hourIndex = UTC 秒 / 3600;近 24 小时 = 当前小时与前 23 个小时的桶之和。
    static std::string ProxyHotBucketKey(uint32_t zoneId, uint64_t hourIndex);
    // 窗口里的 24 个桶键,从 newestHour 往前排;读热榜时就是这些 KEYS。
    static std::vector<std::string> ProxyHotWindowBucketKeys(uint32_t zoneId, uint64_t newestHour);
    // 以 newestHour 为窗口最新一小时重读热榜,覆盖本节点镜像。5 秒刷新按当前小时调;单测直接调,验证窗口滚动。
    static void RefreshProxyHotRanking(uint64_t newestHour);
    static void StartProxyStallDirectory(muduo::net::EventLoop* loop);
    static void StopProxyStallDirectory();
    static void SyncPlayerProxyStall(entt::entity player);
    // 从存档建好实体并进了场景之后调:开着摊的宗师照实体发布一次。不能更早:归属区由进场写进实体,早了不知道该挂到哪个区。
    static void OnPlayerLoaded(entt::entity player);
    // 寄给这名宗师的代工费被邮件服务退回「收件人已删角」之后调:注销时他的摊位已经摘过,还能下到单,说明有一次迟到的写入
    // 又把条目带了回来(设计稿 §9.5 第 7 条),从本区目录再摘一次。
    static void RemoveDeletedMasterStall(uint64_t masterPlayerId);
    static void RecordProxyOrderReputation(uint64_t masterPlayerId, uint32_t supremeDelta, uint32_t rareDelta,
                                           uint64_t netGoldEarned, const std::string& buyerName);
    // 宗师在线且可改时发起一次回账:从共享台账原子取走他的待回账再记进存档(r2-craft#4)。回 true = 已发起,
    // 入账在取走的应答里完成(单测的内存台账同步应答);本节点镜像只用来判断「可能有待回账」,不当数额用。
    static bool DrainPendingProxyReputation(entt::entity player);

    // 口碑待回账台账(docs/design/craft-proxy-reputation-digest-and-hot-ranking.md §2.3)。生产 = 控制集群 Redis Hash
    // ProxyReputationLedgerKey;单测经 SetProxyReputationLedgerForTest 换成内存实现。只在 scene loop 线程调用。
    struct TakenProxyReputation {
        uint32_t orders{0};
        uint32_t supreme{0};
        uint32_t rare{0};
        uint64_t netGold{0};
        std::string lastBuyer;
    };
    // taken 为空 = 结果未知(断连、应答畸形):可能已取走也可能没有,不得据此入账。
    using ProxyReputationTakeDone = std::function<void(std::optional<TakenProxyReputation> taken)>;
    // 近 24 小时热榜:宗师 -> (单数, 极品数)。totals 为空 = 结果未知,保留旧镜像。
    using ProxyHotTotals = std::map<uint64_t, std::pair<uint32_t, uint32_t>>;
    using ProxyHotReadDone = std::function<void(std::optional<ProxyHotTotals> totals)>;
    // zoneId 是台账所属的区:宗师的归属区(沿合服映射解析到最终区),不是节点所在区(设计稿 §9)。
    struct ProxyReputationLedger {
        // 一名宗师的一项待回账计数原子加 delta(HINCRBY);suffix 是 ":o" 这类字段后缀。
        std::function<void(uint32_t zoneId, uint64_t masterId, const char* suffix, int64_t delta)> add;
        // 给一名宗师 hourIndex 那个小时的热榜桶加单数与极品数(HINCRBY,并给桶续 25 小时过期)。
        std::function<void(uint32_t zoneId, uint64_t masterId, uint64_t hourIndex, uint32_t orders, uint32_t supreme)> addHot;
        // 读 newestHour 与之前 23 个小时的桶并按宗师求和(生产 = 一段同槽只读 Lua)。回 true 时 done 恰好调用一次;回 false = 没发出去。
        std::function<bool(uint32_t zoneId, uint64_t newestHour, ProxyHotReadDone done)> readHot;
        // 覆盖写最近一位买家名(HSET)。
        std::function<void(uint32_t zoneId, uint64_t masterId, const std::string& buyerName)> setLastBuyer;
        // 原子取走一名宗师的待回账(同一段脚本里读出并删除 o/s/r/g/b 五项)。回 true 时 done 恰好调用一次;回 false = 没发出去。
        std::function<bool(uint32_t zoneId, uint64_t masterId, ProxyReputationTakeDone done)> take;
    };
    // 没填的成员用生产实现补齐,传 {} 全部恢复生产实现。生产代码不调用。
    static void SetProxyReputationLedgerForTest(ProxyReputationLedger ledger);

    // 对一个区的摊位目录的一次写入。
    struct ProxyStallWrite {
        uint32_t zoneId{0};                    // 写哪个区的目录
        uint64_t masterId{0};
        std::optional<std::string> stallBytes; // 序列化好的 CraftProxyStallInfo;为空 = 删掉这名宗师的条目
        bool onlyIfAbsent{false};              // 目录里已经有他就保持原样,同样算写下。只有合服搬源区目录时用(设计稿 §9.3)
    };
    // 摊位目录的写出口(docs/design/craft-proxy-offline-and-support-enhance.md §7「目录的写入要确认」)。
    // 生产 = 控制集群 Redis Hash ProxyStallDirectoryKey 的 HSET / HSETNX / HDEL;单测经 SetProxyStallDirectoryWriterForTest 换成内存实现。
    // 回 true 时 written 恰好调用一次:true = 确认写下了,false = 没写成或结果未知;回 false = 没发出去,written 不会被调用。
    // 没确认的发布由本系统记着、每个刷新周期重发,写出口自己不用重试。只在 scene loop 线程调用。
    using ProxyStallWriteDone = std::function<void(bool written)>;
    using ProxyStallDirectoryWriter = std::function<bool(const ProxyStallWrite& write, ProxyStallWriteDone written)>;

    // 为一条代工请求现读目录里一名宗师的条目(docs/design/craft-proxy-offline-and-support-enhance.md §8「下单现读目录」)。
    // 入口(SceneHandler::ProcessClientPlayerMessage)在派发之前调,把结果装进 ProxyStallForRequest;下单只认那一份。
    //   answered=true           目录给了结论:stall 是他挂着的摊位(已校验合法);目录里没有这名宗师、或条目不能用时为空
    //   answered=false          没读到结论(没发出去、结果未知、Redis 拒绝、超过 kProxyStallReadForRequestDeadline),stall 为空
    // done 恰好调用一次,可能在本函数返回之前。只在 scene loop 线程调用。
    using ProxyStallReadDone = std::function<void(bool answered, std::optional<CraftProxyStallInfo> stall)>;
    static void ReadProxyStallForRequest(uint64_t masterPlayerId, ProxyStallReadDone done);
    // 目录的单条读出口。生产 = 控制集群 Redis Hash ProxyStallDirectoryKey 的 HGET;单测经
    // SetProxyStallDirectoryReaderForTest 换成内存实现。回 true 时 answered 恰好调用一次(含义同上);
    // 回 false = 没发出去,answered 不会被调用。期限由 ReadProxyStallForRequest 管,读出口自己不用计时。
    using ProxyStallDirectoryReader = std::function<bool(uint32_t zoneId, uint64_t masterId, ProxyStallReadDone answered)>;
    // 传 {} 恢复生产实现;同时丢掉还在等的读。生产代码不调用。
    static void SetProxyStallDirectoryReaderForTest(ProxyStallDirectoryReader reader);
    // 传 {} 恢复生产实现;同时清掉还没确认的发布。生产代码不调用。
    static void SetProxyStallDirectoryWriterForTest(ProxyStallDirectoryWriter writer);
    // 单测:照「整表读回,目录里此刻是这些摊位」的处理走一遍 —— 本节点在线宗师按实体对账,再整表换掉本节点的目录缓存。
    static void ApplyProxyStallDirectoryReadForTest(const std::vector<CraftProxyStallInfo>& stalls);
    // 单测:定时器每一拍开头做的事 —— 把还没确认的发布重发一遍。
    static void ResendUnconfirmedProxyStallPublishesForTest();
    // 单测:定时器每一拍末尾做的事 —— 来做客的宗师逐个读归属区目录里他那一条,照实体对账(设计稿 §9.2)。
    static void ReconcileVisitingProxyStallsForTest();
    // 单测:照「读到了这份合服映射(源区 → 目标区)」换掉本节点的副本,不去搬源区的目录。映射解析不通时保持原样,回 false。
    static bool SetMergedZonesForTest(const std::map<uint32_t, uint32_t>& mergedInto);
    // 单测:照「源区目录里此刻是这些摊位、台账里这些宗师有待回账」把它们搬进最终区(设计稿 §9.3)。
    static void FoldSourceZoneForTest(uint32_t sourceZoneId, const std::vector<CraftProxyStallInfo>& stalls,
                                      const std::vector<uint64_t>& mastersWithPendingReputation);
    // 买家找 masterPlayerId 代工时按哪份摊位条款成交。宗师在本节点且可写:实体此刻的摊位;
    // 不在本节点:入口为这条请求现读的目录条目(ProxyStallForRequest),没读到就答 false,不看本节点的目录缓存。
    // 宗师所在节点写不进目录的那段时间,别的节点读到的仍是旧条目;留着它的前提是「代工不消耗宗师任何东西」
    // (docs/design/craft-proxy-offline-and-support-enhance.md §8.4 第 5 条)。给宗师加接单上限、体力之类之前先回去看那一条。
    static bool ResolveSharedProxyStall(uint64_t buyerPlayerId, uint64_t masterPlayerId,
                                        bool requireForge, bool requireScroll,
                                        CraftProxyStallInfo& out);
    using PersistFn = bool (*)(entt::entity);
    static void SetPersistForTest(PersistFn fn);
    static void UpsertProxyStallForTest(const CraftProxyStallInfo& stall);
    static void RemoveProxyStallForTest(uint64_t masterPlayerId);
    static void ClearProxyStallDirectoryForTest();
};
