#include "player_craft.h"

#include <algorithm>
#include <array>
#include <chrono>
#include <cstdint>
#include <limits>
#include <map>
#include <optional>
#include <random>
#include <set>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

#include <hiredis/hiredis.h>
#include <muduo/base/Logging.h>
#include <muduo/net/EventLoop.h>

#include "battle/system/player_battle.h"
#include "core/type_define/player_guid_comp.h"
#include "engine/core/time/system/time.h"
#include "engine/infra/storage/redis_cluster/redis_slot.h"
#include "grpc_client/data_service/data_service_grpc_client.h"
#include "infra/storage/redis_cluster/redis_cluster_client.h"
#include "modules/bag/bag_service.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "modules/gain_block/gain_block_service.h"
#include "network/node_utils.h"
#include "player/comp/player_ownership_comp.h"
#include "player/system/client_request_ledger.h"
#include "player/system/equip_craft_quality_rules.h"
#include "player/system/merged_zones.h"
#include "player/system/player_attribute.h"
#include "player/system/player_equipment_v1.h"
#include "player/system/player_lifecycle.h"
#include "player/system/player_mail_outbox.h"
#include "player/system/player_pet.h"
#include "player/system/player_skill.h"
#include "player/system/proxy_stall_for_request.h"
#include "player/system/team_roster_for_request.h"
#include "proto/common/base/node.pb.h"
#include "proto/common/component/currency_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_craft_comp.pb.h"
#include "proto/common/component/player_skill_comp.pb.h"
#include "proto/common/rollback/transaction_log.pb.h"
#include "proto/data_service/data_service.pb.h"
#include "proto/scene/player_skill.pb.h"
#include "table/code/item_table.h"
#include "table/code/skill_table.h"
#include "table/code/skillscrollcraft_table.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/equip_error_tip.pb.h"
#include "table/proto/tip/skill_error_tip.pb.h"
#include "thread_context/ecs_context.h"
#include "thread_context/node_context_manager.h"

namespace {
constexpr uint64_t kMaxPayableGold = static_cast<uint64_t>(std::numeric_limits<int64_t>::max());
constexpr double kProxyDirectoryRefreshIntervalSec = 5.0;
// 合服映射每隔多少个刷新拍重读一次(12 拍 = 一分钟)。合服极少发生,晚一分钟知道,只是源区的条目晚一分钟搬过来;
// 场景节点比别的服务多得多,不跟它们一样每 5 秒问一次 data_service(设计稿 §9.3)。
constexpr uint32_t kMergedZoneRefreshTicks = 12;
// 西市热榜按小时分桶(设计稿 §2.6):近 24 小时 = 当前小时与前 23 个小时的桶之和;桶每写一次续 25 小时过期,出窗后自然消失。
constexpr uint64_t kSecondsPerHour = 3600;
constexpr uint64_t kProxyHotWindowHours = 24;
constexpr long long kProxyHotBucketTtlSec = 25 * 3600;

struct PendingProxyReputation {
    uint32_t orders{0};
    uint32_t supreme{0};
    uint32_t rare{0};
    uint64_t netGold{0};
    std::string lastBuyer;
};

struct HotProxyCounters {
    uint32_t orders24h{0};
    uint32_t supreme24h{0};
};

// 正式默认开启制书解锁门槛：带 scroll_id 的常驻技能须先研习对应技能书解锁，再花银两修习升重。
bool gCraftUnlockGateEnabled = true;
PlayerCraftSystem::CraftRollFn gCraftRollFn = nullptr;
PlayerCraftSystem::PersistFn gCraftPersistFn = &PlayerLifecycleSystem::SavePlayerForAssetCommit;
thread_local std::map<uint64_t, CraftProxyStallInfo> tlsProxyStallDirectory;

// 摊位目录的写入要确认(docs/design/craft-proxy-offline-and-support-enhance.md §7)。
// 宗师改手工费、开关「同队免费」、收摊,别的节点只能从目录知道。写目录是异步的:命令没发出去、发出去之后断连、结果未知,
// Redis 客户端都不替业务重发(redis_cluster_client.h 的命令契约)。丢一次不补,别的节点就一直按旧条款成交。
// 所以每次发布都先记在这里,Redis 确认写下才摘掉;没确认的由定时器每一拍重发,宗师已经离开本节点也照发。
struct UnconfirmedStallPublish {
    uint64_t token{0}; // 发布序号(本线程单调递增):确认只认最新那次,旧发布迟到的确认不摘掉后来的
    PlayerCraftSystem::ProxyStallWrite write;
    uint32_t foldedFromZone{0}; // 非 0 = 合服时从这个源区的目录搬来的:确认写下之后,才从源区目录里删掉
};
// 一名宗师在一个区的目录里的位置:(区号, 宗师号)。按位置记而不是只按宗师记:合服搬目录时,同一名宗师既要写进最终区、又要从源区删掉。
using StallSlot = std::pair<uint32_t, uint64_t>;
thread_local std::map<StallSlot, UnconfirmedStallPublish> tlsUnconfirmedStallPublishes;
thread_local uint64_t tlsStallPublishToken = 0;
// 连续几拍开头都还有没确认的发布。只用来给日志限频(见 ResendUnconfirmedStallPublishes)。
thread_local uint32_t tlsUnconfirmedStallPublishRounds = 0;

// 下单现读目录(docs/design/craft-proxy-offline-and-support-enhance.md §8):入口为一条代工请求发出、还没作答的读。
// 目录的应答和期限定时器谁先到谁作答并摘掉记录,后到的那个找不到记录,什么都不做。
struct PendingStallRead {
    uint64_t masterId{0}; // 只用于日志
    PlayerCraftSystem::ProxyStallReadDone done;
};
thread_local std::map<uint64_t, PendingStallRead> tlsPendingStallReads;
thread_local uint64_t tlsStallReadToken = 0;
thread_local std::map<uint64_t, PendingProxyReputation> tlsPendingProxyReputation;
thread_local std::map<uint64_t, HotProxyCounters> tlsHotProxyCounters;
// 本节点正在从台账取走待回账的宗师:同一名宗师至多一次在途,入账(含存盘排程)期间不重入。
thread_local std::set<uint64_t> tlsProxyReputationTakesInFlight;
muduo::net::EventLoop* gProxyDirectoryLoop = nullptr;
muduo::net::TimerId gProxyDirectoryTimerId{};
bool gProxyDirectoryTimerActive = false;

// ── 摊位、口碑、热榜归哪个区(设计稿 §9)──
// 合服映射的本节点副本,启动后每分钟从 data_service 重读。还没读到过按「没有合服」算:最坏是源区的条目晚点搬过来,不会记错账。
thread_local MergedZones tlsMergedZones;
thread_local uint32_t tlsTicksUntilMergedZoneRead = 0;
// 连续几次没读到合服映射,只用来给日志限频。
thread_local uint32_t tlsMergedZoneReadFailures = 0;

// 本节点开的是哪个区的西市。源区的节点合服之后还会跑一段时间,那段时间它开的就是最终区的西市。
uint32_t LocalMarketZone() { return tlsMergedZones.Final(GetZoneId()); }

// 这名宗师的摊位和口碑归哪个区:看他的归属区,不看他此刻站在哪个区的节点上。照节点的区写,他到别的区做一趟客,
// 那边的目录里就永远留着一条没人对账的旧条款,口碑也会记到他取不到的台账里。
// 实体不在本节点(那么他的摊位是从本区目录读来的)、或归属区还不知道:按本节点的区算。
uint32_t MarketZoneOf(entt::entity master) {
    if (!tlsEcs.actorRegistry.valid(master)) return LocalMarketZone();
    const auto* home = tlsEcs.actorRegistry.try_get<PlayerHomeZoneComp>(master);
    return home == nullptr || home->homeZoneId == 0 ? LocalMarketZone() : tlsMergedZones.Final(home->homeZoneId);
}

uint32_t SaturatingAddU32(uint32_t a, uint32_t b) {
    const uint64_t sum = uint64_t{a} + uint64_t{b};
    return static_cast<uint32_t>(std::min<uint64_t>(sum, std::numeric_limits<uint32_t>::max()));
}

uint64_t SaturatingAddU64(uint64_t a, uint64_t b) {
    if (std::numeric_limits<uint64_t>::max() - a < b) return std::numeric_limits<uint64_t>::max();
    return a + b;
}

// 取不到名字返回空串:存盘与下发都带玩家 ID,显示时由客户端出本地化占位(如「宗师#ID」)。
std::string PlayerNameOf(entt::entity player) {
    const auto* profile = tlsEcs.actorRegistry.try_get<PlayerProfileComp>(player);
    return profile != nullptr ? profile->name() : std::string();
}

uint32_t ActiveCraftTitleId(const PlayerCraftComp& craft) {
    const uint32_t id = craft.equipped_craft_title_id();
    if (id == 0) return 0;
    return equipcraft::IsCraftTitleUnlocked(id, craft.forge_mastery_exp(), craft.scroll_mastery_exp(),
                                            craft.supreme_forged_count(), craft.rare_books_crafted_count(),
                                            craft.proxy_orders_completed())
        ? id : 0u;
}

bool ValidSharedStall(const CraftProxyStallInfo& stall) {
    if (stall.master_player_id() == 0) return false;
    const bool forgeOk = stall.forge_mastery_tier() >= equipcraft::kMasteryMaster &&
        equipcraft::ValidProxyFee(stall.proxy_forge_fee_gold());
    const bool scrollOk = stall.scroll_mastery_tier() >= equipcraft::kMasteryMaster &&
        equipcraft::ValidProxyFee(stall.proxy_scroll_fee_gold());
    return forgeOk || scrollOk;
}

uint32_t RollBelow(uint32_t bound) {
    if (bound <= 1) return 0;
    if (gCraftRollFn != nullptr) return gCraftRollFn(bound) % bound;
    thread_local std::mt19937_64 rng{std::random_device{}()};
    return static_cast<uint32_t>(std::uniform_int_distribution<uint32_t>(0, bound - 1)(rng));
}

const ItemTable* ItemRow(uint32_t id) {
    return ItemTableManager::Instance().FindByIdSilent(id).first;
}

const SkillTable* SkillRow(uint32_t id) {
    return SkillTableManager::Instance().FindByIdSilent(id).first;
}

const SkillScrollCraftTable* ScrollRow(uint32_t id) {
    return SkillScrollCraftTableManager::Instance().FindByIdSilent(id).first;
}

bool ValidStackableMaterial(uint32_t id, uint32_t count) {
    const auto* row = ItemRow(id);
    return id != 0 && count != 0 && row != nullptr && row->max_stack_size() != 0 &&
        row->equip_kind() == 0 && row->battle_usable() == 0;
}

std::vector<uint32_t> CollectScrollSkillIds(uint32_t scrollId) {
    std::vector<uint32_t> ids;
    for (const auto& skill : SkillTableManager::Instance().FindAll().data()) {
        if (skill.scroll_id() == scrollId && skill.season_id() == 0 && skill.battle_model() == 1) {
            ids.push_back(skill.id());
        }
    }
    std::sort(ids.begin(), ids.end());
    return ids;
}

uint32_t CheckPlayerReady(entt::entity player) {
    if (!tlsEcs.actorRegistry.valid(player)) return kEntityIsNull;
    const auto* guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
    const auto* craft = tlsEcs.actorRegistry.try_get<PlayerCraftComp>(player);
    const auto* bags = tlsEcs.actorRegistry.try_get<PlayerBagsComp>(player);
    const auto* ledger = tlsEcs.actorRegistry.try_get<ClientRequestLedgerComp>(player);
    if (guid == nullptr || guid->value == 0 || craft == nullptr || bags == nullptr || ledger == nullptr ||
        tlsEcs.actorRegistry.any_of<ClientRequestLedgerInvalidComp>(player) ||
        !client_request_ledger::Validate(*ledger).empty()) {
        return kServiceUnavailable;
    }
    return kSuccess;
}

uint32_t CheckWritable(entt::entity player) {
    if (!PlayerLifecycleSystem::IsPlayerMutable(player) || PlayerBattleSystem::IsInBattle(player)) {
        return kSkillUpgradeBusy;
    }
    return kSuccess;
}

bool BuildLocalStallSnapshot(entt::entity entity, uint64_t pid, CraftProxyStallInfo& out) {
    out.Clear();
    if (pid == 0 || !tlsEcs.actorRegistry.valid(entity)) return false;
    const auto* craft = tlsEcs.actorRegistry.try_get<PlayerCraftComp>(entity);
    if (craft == nullptr || !craft->proxy_stall_open()) return false;
    const uint32_t forgeTier = equipcraft::MasteryTierForExp(craft->forge_mastery_exp());
    const uint32_t scrollTier = equipcraft::MasteryTierForExp(craft->scroll_mastery_exp());
    const bool forgeOk = forgeTier >= equipcraft::kMasteryMaster &&
        equipcraft::ValidProxyFee(craft->proxy_forge_fee_gold());
    const bool scrollOk = scrollTier >= equipcraft::kMasteryMaster &&
        equipcraft::ValidProxyFee(craft->proxy_scroll_fee_gold());
    if (!forgeOk && !scrollOk) return false;
    out.set_master_player_id(pid);
    out.set_master_name(PlayerNameOf(entity));
    out.set_forge_mastery_tier(forgeTier);
    out.set_scroll_mastery_tier(scrollTier);
    out.set_top_quality_rate_bps(equipcraft::ForgeTopQualityRateBps(forgeTier));
    out.set_scroll_bonus_rate_bps(equipcraft::ScrollBonusFragmentRateBps(scrollTier));
    out.set_proxy_forge_fee_gold(forgeOk ? craft->proxy_forge_fee_gold() : 0u);
    out.set_proxy_scroll_fee_gold(scrollOk ? craft->proxy_scroll_fee_gold() : 0u);
    out.set_proxy_orders_completed(craft->proxy_orders_completed());
    out.set_supreme_forged_count(craft->supreme_forged_count());
    out.set_rare_books_crafted_count(craft->rare_books_crafted_count());
    out.set_master_showcase_tag(
        craft->master_showcase_tag() <= equipcraft::kMaxMasterShowcaseTag ? craft->master_showcase_tag() : 0u);
    out.set_equipped_craft_title_id(ActiveCraftTitleId(*craft));
    out.set_team_free_proxy(craft->team_free_proxy());
    out.set_viewer_gets_free_proxy(false);
    return true;
}

// 目录的生产写出口:HSET 写下一名宗师的摊位(只补缺时 HSETNX),stallBytes 为空则 HDEL 删掉。
// 契约见 PlayerCraftSystem::ProxyStallDirectoryWriter。
bool RedisWriteProxyStall(const PlayerCraftSystem::ProxyStallWrite& write, PlayerCraftSystem::ProxyStallWriteDone written) {
    if (!tlsControlRedis.connected()) return false;
    const std::string key = PlayerCraftSystem::ProxyStallDirectoryKey(write.zoneId);
    const std::string field = std::to_string(write.masterId);
    // 空应答(断连、重试预算耗尽)= 结果未知;错误应答 = Redis 没照办。两种都不算写下。
    const auto onReply = [written = std::move(written)](hiredis::Hiredis*, redisReply* reply) {
        written(reply != nullptr && reply->type != REDIS_REPLY_ERROR);
    };
    if (!write.stallBytes.has_value()) {
        return tlsControlRedis.command(onReply, "HDEL %s %s", key.c_str(), field.c_str()) == REDIS_OK;
    }
    return tlsControlRedis.command(onReply, write.onlyIfAbsent ? "HSETNX %s %s %b" : "HSET %s %s %b", key.c_str(),
                                   field.c_str(), write.stallBytes->data(), write.stallBytes->size()) == REDIS_OK;
}

// 当前生效的目录写出口。只在 scene loop 线程读写;函数内静态,理由同下面的 Ledger()。
PlayerCraftSystem::ProxyStallDirectoryWriter& StallDirectoryWriter() {
    static PlayerCraftSystem::ProxyStallDirectoryWriter writer = &RedisWriteProxyStall;
    return writer;
}

// 目录的生产读出口:HGET 一名宗师的条目。契约见 PlayerCraftSystem::ProxyStallDirectoryReader。
bool RedisReadProxyStall(uint32_t zoneId, uint64_t masterId, PlayerCraftSystem::ProxyStallReadDone answered) {
    if (!tlsControlRedis.connected()) return false;
    const std::string key = PlayerCraftSystem::ProxyStallDirectoryKey(zoneId);
    const std::string field = std::to_string(masterId);
    const auto onReply = [masterId, answered = std::move(answered)](hiredis::Hiredis*, redisReply* reply) {
        // 空应答(断连、重试预算耗尽)= 结果未知;错误应答 = Redis 没照办。两种都没有结论。
        if (reply == nullptr || reply->type == REDIS_REPLY_ERROR) {
            answered(false, std::nullopt);
            return;
        }
        CraftProxyStallInfo stall;
        // 没有这个字段 = 目录里没有这名宗师。条目在但不能用(解析不了、不合法、挂在别人名下)同样按没有摊位作答:
        // 目录确实答了,只是答的不是一份能成交的摊位。
        if (reply->type != REDIS_REPLY_STRING || reply->str == nullptr ||
            reply->len > static_cast<std::size_t>(std::numeric_limits<int>::max()) ||
            !stall.ParseFromArray(reply->str, static_cast<int>(reply->len)) || !ValidSharedStall(stall) ||
            stall.master_player_id() != masterId) {
            answered(true, std::nullopt);
            return;
        }
        stall.set_viewer_gets_free_proxy(false);
        answered(true, std::move(stall));
    };
    return tlsControlRedis.command(onReply, "HGET %s %s", key.c_str(), field.c_str()) == REDIS_OK;
}

// 当前生效的目录读出口。只在 scene loop 线程读写;函数内静态,理由同下面的 Ledger()。
PlayerCraftSystem::ProxyStallDirectoryReader& StallDirectoryReader() {
    static PlayerCraftSystem::ProxyStallDirectoryReader reader = &RedisReadProxyStall;
    return reader;
}

// 给序号为 token 的那次现读作答。已经答过(记录不在了)就什么都不做。
// noAnswerReason 只在 answered=false 时用:写进日志,说明这一单为什么会被拒。
void AnswerStallRead(uint64_t token, bool answered, std::optional<CraftProxyStallInfo> stall, const char* noAnswerReason) {
    const auto pending = tlsPendingStallReads.find(token);
    if (pending == tlsPendingStallReads.end()) return;
    // 先摘下来再回调:回调里会接着派发这条请求,派发过程中可能再发起一次读。
    const PendingStallRead read = std::move(pending->second);
    tlsPendingStallReads.erase(pending);
    if (!answered) {
        LOG_WARN << "[CraftProxyDir] metric=craft_proxy_stall_read_unanswered reason=" << noAnswerReason
                 << " master_id=" << read.masterId << "; the order is refused as stall unavailable";
    }
    read.done(answered, std::move(stall));
}

void RemoveStallFromRedis(uint32_t zoneId, uint64_t masterId);

// 把 slot 眼下没确认的那次发布发出去。没发出去就留着,等定时器下一拍。
void SendUnconfirmedStallPublish(StallSlot slot) {
    const auto unconfirmed = tlsUnconfirmedStallPublishes.find(slot);
    if (unconfirmed == tlsUnconfirmedStallPublishes.end()) return;
    // 先抄出来再交给写出口:写出口可能当场确认(单测的内存实现),确认会摘掉这条记录。
    const uint64_t token = unconfirmed->second.token;
    const PlayerCraftSystem::ProxyStallWrite write = unconfirmed->second.write;
    (void)StallDirectoryWriter()(write, [slot, token](bool written) {
        if (!written) return;
        // 按位置和发布序号对号:这期间又有新的发布,这次确认的就是旧内容,不算数。
        const auto confirmed = tlsUnconfirmedStallPublishes.find(slot);
        if (confirmed == tlsUnconfirmedStallPublishes.end() || confirmed->second.token != token) return;
        const uint32_t foldedFromZone = confirmed->second.foldedFromZone;
        tlsUnconfirmedStallPublishes.erase(confirmed);
        // 搬家先落地、再清旧的:中途进程没了,源区那条还在,下一轮从头再搬。
        if (foldedFromZone != 0) RemoveStallFromRedis(foldedFromZone, slot.second);
    });
}

// 记下「目录里这名宗师该是什么」并发出去。同一个位置只留最新的一次。
void PublishStallUntilConfirmed(PlayerCraftSystem::ProxyStallWrite write, uint32_t foldedFromZone = 0) {
    if (write.masterId == 0) return;
    const StallSlot slot{write.zoneId, write.masterId};
    tlsUnconfirmedStallPublishes[slot] = UnconfirmedStallPublish{++tlsStallPublishToken, std::move(write), foldedFromZone};
    SendUnconfirmedStallPublish(slot);
}

void PublishStallToRedis(uint32_t zoneId, uint64_t masterId, const CraftProxyStallInfo& stall) {
    PublishStallUntilConfirmed({.zoneId = zoneId, .masterId = masterId, .stallBytes = stall.SerializeAsString()});
}

void RemoveStallFromRedis(uint32_t zoneId, uint64_t masterId) {
    PublishStallUntilConfirmed({.zoneId = zoneId, .masterId = masterId, .stallBytes = std::nullopt});
}

// 照实体此刻的摊位发布到他归属区的目录。本节点的目录缓存只装本区的西市,做客的宗师不进缓存。
void PublishLiveStall(entt::entity master, uint64_t masterId, const CraftProxyStallInfo& live) {
    const uint32_t zoneId = MarketZoneOf(master);
    if (zoneId == LocalMarketZone()) tlsProxyStallDirectory[masterId] = live;
    PublishStallToRedis(zoneId, masterId, live);
}

// 定时器每一拍开头:把还没确认的发布重发一遍。重发的是每名宗师最新的那次,不会把目录倒回旧内容。
// 排在这一拍的整表读之前发:同一个键的命令按调用顺序执行,读回来的目录已经含这些写入。
void ResendUnconfirmedStallPublishes() {
    if (tlsUnconfirmedStallPublishes.empty()) {
        tlsUnconfirmedStallPublishRounds = 0;
        return;
    }
    // 连续第二拍还没确认才记(刚发出、确认还在路上的不算),之后每 12 拍(一分钟)一行。
    if ((++tlsUnconfirmedStallPublishRounds % 12) == 2) {
        LOG_WARN << "[CraftProxyDir] metric=craft_proxy_stall_publish_unconfirmed count="
                 << tlsUnconfirmedStallPublishes.size() << "; resending (other nodes keep the old stall terms until it lands)";
    }
    // 先抄下位置:写出口当场确认会摘掉记录,不边遍历边改。
    std::vector<StallSlot> slots;
    slots.reserve(tlsUnconfirmedStallPublishes.size());
    for (const auto& [slot, _] : tlsUnconfirmedStallPublishes) slots.push_back(slot);
    for (const StallSlot& slot : slots) SendUnconfirmedStallPublish(slot);
}

// 目录整表读回之后:本节点在线、可写的宗师以实体为准,目录里他的条目和实体此刻的摊位对不上,就照实体再发布一次。
// 确认过的写入也会对不上:宗师换节点前后两边的写入到达顺序反了、Redis 主从切换丢了已确认的写入、
// 离开本节点的宗师那次迟到的重发盖掉了他在新节点的发布。实体变了却没有发布的字段(改名、自己打出极品)也在这里补上。
// 冻结、交接、退出中的实体不算数:归属可能已经到了别的节点,由那边的实体对账,这边再发就是拿旧内容去盖。
// 来做客的宗师也不在这里对:他挂在归属区的目录里,见 ReconcileVisitingStalls。
void ReconcileLocalStallsWithDirectory(std::map<uint64_t, CraftProxyStallInfo>& directory) {
    const uint32_t zoneId = LocalMarketZone();
    uint32_t republished = 0;
    uint32_t removed = 0;
    for (const auto& [pid, entity] : tlsEcs.playerList) {
        if (pid == 0 || !tlsEcs.actorRegistry.valid(entity)) continue;
        const auto published = directory.find(pid);
        const auto* craft = tlsEcs.actorRegistry.try_get<PlayerCraftComp>(entity);
        // 绝大多数玩家:没开摊,目录里也没有他。
        if (published == directory.end() && (craft == nullptr || !craft->proxy_stall_open())) continue;
        if (MarketZoneOf(entity) != zoneId || !PlayerLifecycleSystem::IsPlayerMutable(entity)) continue;
        CraftProxyStallInfo live;
        if (BuildLocalStallSnapshot(entity, pid, live)) {
            if (published != directory.end() && published->second.SerializeAsString() == live.SerializeAsString()) continue;
            PublishStallToRedis(zoneId, pid, live);
            directory[pid] = std::move(live);
            ++republished;
        } else if (published != directory.end()) {
            RemoveStallFromRedis(zoneId, pid);
            directory.erase(published);
            ++removed;
        }
    }
    if (republished != 0 || removed != 0) {
        LOG_INFO << "[CraftProxyDir] metric=craft_proxy_stall_reconciled republished=" << republished
                 << " removed=" << removed;
    }
}

// 单独读到一名做客宗师在归属区目录里的条目(published 为空 = 目录里没有他)之后,照实体此刻的摊位对账。
void ReconcileVisitingStall(uint32_t zoneId, uint64_t masterId, const std::optional<CraftProxyStallInfo>& published) {
    // 应答在途时他可能已经离开、回家或被冻结:重新找实体,口径同 ReconcileLocalStallsWithDirectory。
    const entt::entity master = tlsEcs.GetPlayer(masterId);
    if (!tlsEcs.actorRegistry.valid(master) || MarketZoneOf(master) != zoneId ||
        !PlayerLifecycleSystem::IsPlayerMutable(master)) {
        return;
    }
    CraftProxyStallInfo live;
    if (BuildLocalStallSnapshot(master, masterId, live)) {
        if (published.has_value() && published->SerializeAsString() == live.SerializeAsString()) return;
        PublishStallToRedis(zoneId, masterId, live);
    } else if (published.has_value()) {
        RemoveStallFromRedis(zoneId, masterId);
    } else {
        return;
    }
    LOG_INFO << "[CraftProxyDir] metric=craft_proxy_visiting_stall_reconciled home_zone_id=" << zoneId
             << " master_id=" << masterId;
}

// 来做客的宗师:摊位挂在归属区的目录里,本节点整表读的是本区的,看不到他,所以逐个单独读一条。
// 只读手艺够开摊的;关着摊的也读,目录里可能还留着没删掉的旧条目。做客的宗师很少,每拍一人一次 HGET。
void ReconcileVisitingStalls() {
    const uint32_t localZone = LocalMarketZone();
    // 先抄下来:读出口可能当场作答(单测的内存实现)。
    std::vector<StallSlot> visiting;
    for (const auto& [pid, entity] : tlsEcs.playerList) {
        if (pid == 0 || !tlsEcs.actorRegistry.valid(entity)) continue;
        const uint32_t zoneId = MarketZoneOf(entity);
        const auto* craft = tlsEcs.actorRegistry.try_get<PlayerCraftComp>(entity);
        if (zoneId == localZone || craft == nullptr ||
            (equipcraft::MasteryTierForExp(craft->forge_mastery_exp()) < equipcraft::kMasteryMaster &&
             equipcraft::MasteryTierForExp(craft->scroll_mastery_exp()) < equipcraft::kMasteryMaster)) {
            continue;
        }
        visiting.emplace_back(zoneId, pid);
    }
    for (const StallSlot& slot : visiting) {
        const uint32_t zoneId = slot.first;
        const uint64_t masterId = slot.second;
        // 没发出去、没读到结论都不动,下一拍再对。
        (void)StallDirectoryReader()(zoneId, masterId,
            [zoneId, masterId](bool answered, std::optional<CraftProxyStallInfo> published) {
                if (answered) ReconcileVisitingStall(zoneId, masterId, published);
            });
    }
}

// 一次整表读回的落地:本节点在线宗师先按实体对账,再整表换掉本节点的目录缓存。
void ApplyProxyDirectoryRead(std::map<uint64_t, CraftProxyStallInfo> directory) {
    ReconcileLocalStallsWithDirectory(directory);
    tlsProxyStallDirectory = std::move(directory);
}

// 一个区的整张摊位目录。没读到(断连、Redis 拒绝、形状不对)回空。
std::optional<std::map<uint64_t, CraftProxyStallInfo>> ParseProxyDirectory(const redisReply* reply) {
    if (reply == nullptr) return std::nullopt;
    if (reply->type == REDIS_REPLY_ERROR) {
        LOG_WARN << "[CraftProxyDir] Redis rejected directory read; keeping cached stalls: err="
                 << (reply->str != nullptr ? reply->str : "");
        return std::nullopt;
    }
    if (reply->type != REDIS_REPLY_ARRAY || (reply->elements % 2) != 0) {
        LOG_WARN << "[CraftProxyDir] Unexpected directory reply shape; keeping cached stalls: reply_type="
                 << reply->type;
        return std::nullopt;
    }
    std::map<uint64_t, CraftProxyStallInfo> refreshed;
    for (std::size_t i = 0; i + 1 < reply->elements; i += 2) {
        const redisReply* val = reply->element[i + 1];
        if (val == nullptr || val->type != REDIS_REPLY_STRING || val->str == nullptr ||
            val->len > static_cast<std::size_t>(std::numeric_limits<int>::max())) {
            continue;
        }
        CraftProxyStallInfo parsed;
        if (!parsed.ParseFromArray(val->str, static_cast<int>(val->len)) || !ValidSharedStall(parsed)) {
            continue;
        }
        parsed.set_viewer_gets_free_proxy(false);
        refreshed[parsed.master_player_id()] = std::move(parsed);
    }
    return refreshed;
}

void RedisHIncrByReputation(uint32_t zoneId, uint64_t masterId, const char* suffix, int64_t delta) {
    if (!tlsControlRedis.connected() || masterId == 0 || delta == 0) return;
    const std::string key = PlayerCraftSystem::ProxyReputationLedgerKey(zoneId);
    const std::string field = std::to_string(masterId) + suffix;
    const int ret = tlsControlRedis.command(
        [](hiredis::Hiredis*, redisReply*) {},
        "HINCRBY %s %s %lld", key.c_str(), field.c_str(), static_cast<long long>(delta));
    if (ret != REDIS_OK) {
        LOG_WARN << "[CraftProxyRep] Failed to update control Redis counter: master_id=" << masterId
                 << " field=" << field << " delta=" << delta << " ret=" << ret;
    }
}

void RedisHSetReputationBuyer(uint32_t zoneId, uint64_t masterId, const std::string& buyerName) {
    if (!tlsControlRedis.connected() || masterId == 0 || buyerName.empty()) return;
    const std::string key = PlayerCraftSystem::ProxyReputationLedgerKey(zoneId);
    const std::string field = std::to_string(masterId) + ":b";
    const int ret = tlsControlRedis.command(
        [](hiredis::Hiredis*, redisReply*) {},
        "HSET %s %s %b", key.c_str(), field.c_str(), buyerName.data(), buyerName.size());
    if (ret != REDIS_OK) {
        LOG_WARN << "[CraftProxyRep] Failed to store last buyer in control Redis: master_id=" << masterId
                 << " ret=" << ret;
    }
}

// 热榜桶写入:<id>:o 加单数、有极品时 <id>:s 加极品数,再给桶续 25 小时过期,同一段脚本里执行。加数与续期
// 分开发时,两条之间断连会留下没设过期、永不回收的桶;合进一次执行就没有这个窗口。Python 版 ADD_PROXY_HOT_LUA 同文。
constexpr char kAddProxyHotLua[] =
    "local k=KEYS[1] local p=ARGV[1] "
    "redis.call('HINCRBY',k,p..':o',ARGV[2]) "
    "if tonumber(ARGV[3])>0 then redis.call('HINCRBY',k,p..':s',ARGV[3]) end "
    "redis.call('EXPIRE',k,ARGV[4]) "
    "return 1";

void RedisHIncrByHotBucket(uint32_t zoneId, uint64_t masterId, uint64_t hourIndex, uint32_t orders, uint32_t supreme) {
    if (!tlsControlRedis.connected() || masterId == 0 || orders == 0) return;
    const std::string key = PlayerCraftSystem::ProxyHotBucketKey(zoneId, hourIndex);
    const std::string master = std::to_string(masterId);
    const int ret = tlsControlRedis.command(
        [](hiredis::Hiredis*, redisReply*) {},
        "EVAL %s 1 %s %s %lld %lld %lld", kAddProxyHotLua, key.c_str(), master.c_str(),
        static_cast<long long>(orders), static_cast<long long>(supreme), kProxyHotBucketTtlSec);
    if (ret != REDIS_OK) {
        LOG_WARN << "[CraftProxyRep] Failed to update hot ranking bucket in control Redis: master_id=" << masterId
                 << " hour=" << hourIndex << " ret=" << ret;
    }
}

void ApplyReputationToCraftComp(PlayerCraftComp& craft, uint32_t ordersDelta, uint32_t supremeDelta,
                                uint32_t rareDelta, uint64_t netGoldDelta, const std::string& buyerName) {
    const uint32_t beforeMask = equipcraft::UnlockedCraftTitleMask(
        craft.forge_mastery_exp(), craft.scroll_mastery_exp(), craft.supreme_forged_count(),
        craft.rare_books_crafted_count(), craft.proxy_orders_completed());
    craft.set_proxy_orders_completed(SaturatingAddU32(craft.proxy_orders_completed(), ordersDelta));
    craft.set_supreme_forged_count(SaturatingAddU32(craft.supreme_forged_count(), supremeDelta));
    craft.set_rare_books_crafted_count(SaturatingAddU32(craft.rare_books_crafted_count(), rareDelta));
    const uint32_t afterMask = equipcraft::UnlockedCraftTitleMask(
        craft.forge_mastery_exp(), craft.scroll_mastery_exp(), craft.supreme_forged_count(),
        craft.rare_books_crafted_count(), craft.proxy_orders_completed());
    const uint32_t newlyUnlocked = equipcraft::NewlyUnlockedCraftTitleMask(beforeMask, afterMask);

    craft.set_unread_proxy_digest_orders(SaturatingAddU32(craft.unread_proxy_digest_orders(), ordersDelta));
    craft.set_unread_proxy_digest_supreme(SaturatingAddU32(craft.unread_proxy_digest_supreme(), supremeDelta));
    craft.set_unread_proxy_digest_rare(SaturatingAddU32(craft.unread_proxy_digest_rare(), rareDelta));
    craft.set_unread_proxy_digest_net_gold(SaturatingAddU64(craft.unread_proxy_digest_net_gold(), netGoldDelta));
    craft.set_unread_proxy_digest_new_titles_mask(craft.unread_proxy_digest_new_titles_mask() | newlyUnlocked);
    if (!buyerName.empty()) {
        craft.set_unread_proxy_digest_last_buyer(buyerName);
    }
}

bool ParseReputationField(std::string_view raw, uint64_t& masterId, std::string_view& suffix) {
    const std::size_t sep = raw.find(':');
    if (sep == std::string_view::npos || sep == 0 || sep + 1 >= raw.size()) return false;
    uint64_t parsed = 0;
    for (std::size_t i = 0; i < sep; ++i) {
        const char ch = raw[i];
        if (ch < '0' || ch > '9') return false;
        const uint64_t digit = static_cast<uint64_t>(ch - '0');
        if (parsed > (std::numeric_limits<uint64_t>::max() - digit) / 10u) return false;
        parsed = parsed * 10u + digit;
    }
    if (parsed == 0) return false;
    masterId = parsed;
    suffix = raw.substr(sep + 1);
    return true;
}

int64_t ParseNonNegativeInt64(std::string_view text) {
    if (text.empty()) return 0;
    bool neg = false;
    std::size_t idx = 0;
    if (text[0] == '-') {
        neg = true;
        idx = 1;
    }
    if (idx >= text.size()) return 0;
    int64_t val = 0;
    for (; idx < text.size(); ++idx) {
        const char ch = text[idx];
        if (ch < '0' || ch > '9') return 0;
        const int64_t digit = ch - '0';
        if (val > (std::numeric_limits<int64_t>::max() - digit) / 10) {
            return neg ? 0 : std::numeric_limits<int64_t>::max();
        }
        val = val * 10 + digit;
    }
    return neg ? 0 : val;
}

// ── 口碑待回账的取走与入账(r2-craft#4,设计见 craft-proxy-reputation-digest-and-hot-ranking.md §2.3)──
// 取走 = 同一段脚本里先 HMGET 再 HDEL:两个节点同时取同一名宗师,只有先执行的一方拿到值。字段与
// RecordProxyOrderReputation 写的一致(<id>:o/s/r/g/b);热榜在另外的小时桶键里,不在这张表。
constexpr char kTakeProxyReputationLua[] =
    "local k=KEYS[1] local p=ARGV[1] "
    "local v=redis.call('HMGET',k,p..':o',p..':s',p..':r',p..':g',p..':b') "
    "redis.call('HDEL',k,p..':o',p..':s',p..':r',p..':g',p..':b') "
    "return v";

// 取走脚本的应答是 5 项数组,缺的字段为 nil;负数(旧版回账多扣出来的)按 0 算,这一次已一并删掉。形状不对 = 结果未知。
std::optional<PlayerCraftSystem::TakenProxyReputation> ParseTakenReputation(const redisReply* reply) {
    if (reply == nullptr || reply->type != REDIS_REPLY_ARRAY || reply->elements != 5) return std::nullopt;
    std::array<std::string_view, 5> values{};
    for (std::size_t i = 0; i < values.size(); ++i) {
        const redisReply* el = reply->element[i];
        if (el == nullptr) return std::nullopt;
        if (el->type == REDIS_REPLY_NIL) continue;
        if (el->type != REDIS_REPLY_STRING || el->str == nullptr) return std::nullopt;
        values[i] = std::string_view(el->str, el->len);
    }
    const auto asU32 = [](std::string_view text) {
        return static_cast<uint32_t>(std::min<int64_t>(ParseNonNegativeInt64(text), std::numeric_limits<uint32_t>::max()));
    };
    PlayerCraftSystem::TakenProxyReputation taken;
    taken.orders = asU32(values[0]);
    taken.supreme = asU32(values[1]);
    taken.rare = asU32(values[2]);
    taken.netGold = static_cast<uint64_t>(ParseNonNegativeInt64(values[3]));
    if (!values[4].empty()) taken.lastBuyer.assign(values[4].data(), values[4].size());
    return taken;
}

bool RedisTakeReputation(uint32_t zoneId, uint64_t masterId, PlayerCraftSystem::ProxyReputationTakeDone done) {
    if (!tlsControlRedis.connected() || masterId == 0) return false;
    const std::string key = PlayerCraftSystem::ProxyReputationLedgerKey(zoneId);
    const std::string master = std::to_string(masterId);
    const int ret = tlsControlRedis.command(
        [done = std::move(done)](hiredis::Hiredis*, redisReply* reply) { done(ParseTakenReputation(reply)); },
        "EVAL %s 1 %s %s", kTakeProxyReputationLua, key.c_str(), master.c_str());
    if (ret != REDIS_OK) {
        LOG_WARN << "[CraftProxyRep] Reputation take command was not sent; pending stays in Redis: master_id=" << masterId
                 << " ret=" << ret;
        return false;
    }
    return true;
}

// 近 24 小时热榜 = KEYS 里的小时桶按字段求和(只读;同一 tag 同槽,一次执行读完)。应答形状同 HGETALL:字段、值交替。
// Python 版 SUM_PROXY_HOT_LUA 与这段逐字节相同(Python 单测钉文本)。
constexpr char kEvalCommand[] = "EVAL";
constexpr char kSumProxyHotLua[] =
    "local acc={} "
    "for i=1,#KEYS do "
    "local kv=redis.call('HGETALL',KEYS[i]) "
    "for j=1,#kv,2 do local n=tonumber(kv[j+1]) if n then acc[kv[j]]=(acc[kv[j]] or 0)+n end end "
    "end "
    "local out={} "
    "for f,n in pairs(acc) do out[#out+1]=f out[#out+1]=string.format('%d',n) end "
    "return out";

// 求和脚本的应答:<id>:o / <id>:s 与和交替。形状不对 = 结果未知,返回空。
std::optional<PlayerCraftSystem::ProxyHotTotals> ParseProxyHotTotals(const redisReply* reply) {
    if (reply == nullptr) return std::nullopt;
    if (reply->type == REDIS_REPLY_ERROR) {
        LOG_WARN << "[CraftProxyRep] Redis rejected hot ranking refresh; keeping cached counters: err="
                 << (reply->str != nullptr ? reply->str : "");
        return std::nullopt;
    }
    if (reply->type != REDIS_REPLY_ARRAY || (reply->elements % 2) != 0) {
        LOG_WARN << "[CraftProxyRep] Unexpected hot ranking reply shape; keeping cached counters: reply_type="
                 << reply->type;
        return std::nullopt;
    }
    PlayerCraftSystem::ProxyHotTotals totals;
    for (std::size_t i = 0; i + 1 < reply->elements; i += 2) {
        const redisReply* keyEl = reply->element[i];
        const redisReply* valEl = reply->element[i + 1];
        if (keyEl == nullptr || valEl == nullptr || keyEl->type != REDIS_REPLY_STRING ||
            valEl->type != REDIS_REPLY_STRING || keyEl->str == nullptr || valEl->str == nullptr) {
            continue;
        }
        uint64_t masterId = 0;
        std::string_view suffix;
        if (!ParseReputationField(std::string_view(keyEl->str, keyEl->len), masterId, suffix)) continue;
        const int64_t n = ParseNonNegativeInt64(std::string_view(valEl->str, valEl->len));
        if (n <= 0) continue;
        const auto clamped = static_cast<uint32_t>(std::min<int64_t>(n, std::numeric_limits<uint32_t>::max()));
        if (suffix == "o") {
            totals[masterId].first = clamped;
        } else if (suffix == "s") {
            totals[masterId].second = clamped;
        }
    }
    return totals;
}

// 读热榜窗口:键按参数数组传,不经格式串(commandArgv 的 C 接口要指针数组,只在本函数内用)。只读,SideEffects::kNone。
bool RedisReadHotTotals(uint32_t zoneId, uint64_t newestHour, PlayerCraftSystem::ProxyHotReadDone done) {
    if (!tlsControlRedis.connected()) return false;
    const std::vector<std::string> hotKeys = PlayerCraftSystem::ProxyHotWindowBucketKeys(zoneId, newestHour);
    const std::string numKeys = std::to_string(hotKeys.size());
    std::vector<const char*> argv{kEvalCommand, kSumProxyHotLua, numKeys.c_str()};
    std::vector<std::size_t> argvLen{sizeof(kEvalCommand) - 1, sizeof(kSumProxyHotLua) - 1, numKeys.size()};
    for (const auto& hotKey : hotKeys) {
        argv.push_back(hotKey.c_str());
        argvLen.push_back(hotKey.size());
    }
    const int ret = tlsControlRedis.commandArgv(
        [done = std::move(done)](hiredis::Hiredis*, redisReply* reply) { done(ParseProxyHotTotals(reply)); },
        static_cast<int>(argv.size()), argv.data(), argvLen.data(), RedisClusterClient::SideEffects::kNone);
    if (ret != REDIS_OK) {
        LOG_WARN << "[CraftProxyRep] Hot ranking refresh command was not sent; keeping cached counters: ret=" << ret;
        return false;
    }
    return true;
}

PlayerCraftSystem::ProxyReputationLedger WithDefaultLedger(PlayerCraftSystem::ProxyReputationLedger ledger) {
    if (!ledger.add) ledger.add = &RedisHIncrByReputation;
    if (!ledger.addHot) ledger.addHot = &RedisHIncrByHotBucket;
    if (!ledger.setLastBuyer) ledger.setLastBuyer = &RedisHSetReputationBuyer;
    if (!ledger.take) ledger.take = &RedisTakeReputation;
    if (!ledger.readHot) ledger.readHot = &RedisReadHotTotals;
    return ledger;
}

// 当前生效的台账。只在 scene loop 线程读写;函数内静态,不依赖别的翻译单元的初始化顺序。
PlayerCraftSystem::ProxyReputationLedger& Ledger() {
    static PlayerCraftSystem::ProxyReputationLedger ledger = WithDefaultLedger({});
    return ledger;
}

// 把一份取走的待回账加进 zoneId 的台账:入不了账时还回去,合服时搬进最终区,都是它。
void AddToReputationLedger(uint32_t zoneId, uint64_t masterId, const PlayerCraftSystem::TakenProxyReputation& taken) {
    if (taken.orders > 0) Ledger().add(zoneId, masterId, ":o", static_cast<int64_t>(taken.orders));
    if (taken.supreme > 0) Ledger().add(zoneId, masterId, ":s", static_cast<int64_t>(taken.supreme));
    if (taken.rare > 0) Ledger().add(zoneId, masterId, ":r", static_cast<int64_t>(taken.rare));
    if (taken.netGold > 0 && taken.netGold <= kMaxPayableGold) {
        Ledger().add(zoneId, masterId, ":g", static_cast<int64_t>(taken.netGold));
    }
    if (!taken.lastBuyer.empty()) Ledger().setLastBuyer(zoneId, masterId, taken.lastBuyer);
}

// 取走的应答回到 loop:按 player_id 重新找实体。数额只认取走的值;宗师已离开或存盘排不上,原样还回 zoneId 的台账,下一次再取。
void ApplyTakenProxyReputation(uint32_t zoneId, uint64_t masterId,
                               const std::optional<PlayerCraftSystem::TakenProxyReputation>& taken) {
    if (!taken.has_value()) {
        LOG_WARN << "[CraftProxyRep] Reputation take result unknown; nothing applied, the pending delta is either still in Redis"
                 << " or lost (display-only counters): master_id=" << masterId;
        return;
    }
    if (taken->orders == 0 && taken->supreme == 0 && taken->rare == 0 && taken->netGold == 0) {
        // 别的节点已取走,或本节点镜像过时(在途刷新带回的旧值):什么都不记,镜像这一条作废,下一次刷新以台账为准。
        tlsPendingProxyReputation.erase(masterId);
        return;
    }
    const entt::entity player = tlsEcs.GetPlayer(masterId);
    auto* craft = tlsEcs.actorRegistry.valid(player) && PlayerLifecycleSystem::IsPlayerMutable(player)
        ? tlsEcs.actorRegistry.try_get<PlayerCraftComp>(player)
        : nullptr;
    if (craft == nullptr) {
        AddToReputationLedger(zoneId, masterId, *taken);
        LOG_INFO << "[CraftProxyRep] Master is no longer mutable here; taken reputation given back to Redis: master_id="
                 << masterId << " orders=" << taken->orders;
        return;
    }
    const PlayerCraftComp backup = *craft;
    ApplyReputationToCraftComp(*craft, taken->orders, taken->supreme, taken->rare, taken->netGold, taken->lastBuyer);
    if (gCraftPersistFn == nullptr || !gCraftPersistFn(player)) {
        *craft = backup;
        AddToReputationLedger(zoneId, masterId, *taken);
        LOG_WARN << "[CraftProxyRep] Failed to persist drained proxy reputation; taken delta given back to Redis: master_id="
                 << masterId << " orders=" << taken->orders;
        return;
    }
    // 镜像扣掉取走的部分(只影响西市列表的叠加展示;取走之后本节点又记的增量留着)。存盘排程之后再查,不跨调用持迭代器。
    if (const auto mirror = tlsPendingProxyReputation.find(masterId); mirror != tlsPendingProxyReputation.end()) {
        auto& cur = mirror->second;
        cur.orders = cur.orders > taken->orders ? cur.orders - taken->orders : 0u;
        cur.supreme = cur.supreme > taken->supreme ? cur.supreme - taken->supreme : 0u;
        cur.rare = cur.rare > taken->rare ? cur.rare - taken->rare : 0u;
        cur.netGold = cur.netGold > taken->netGold ? cur.netGold - taken->netGold : 0u;
        if (cur.orders == 0 && cur.supreme == 0 && cur.rare == 0 && cur.netGold == 0) {
            tlsPendingProxyReputation.erase(mirror);
        }
    }
    CraftProxyStallInfo updatedStall;
    if (BuildLocalStallSnapshot(player, masterId, updatedStall)) PublishLiveStall(player, masterId, updatedStall);
    LOG_INFO << "[CraftProxyRep] Drained offline proxy reputation: master_id=" << masterId
             << " orders=" << taken->orders << " supreme=" << taken->supreme
             << " rare=" << taken->rare << " net_gold=" << taken->netGold;
}

// 一个区的整张待回账台账,去掉全 0 的。没读到(断连、Redis 拒绝、形状不对)回空。
std::optional<std::map<uint64_t, PendingProxyReputation>> ParsePendingReputation(const redisReply* reply) {
    if (reply == nullptr) return std::nullopt;
    if (reply->type == REDIS_REPLY_ERROR) {
        LOG_WARN << "[CraftProxyRep] Redis rejected reputation read; keeping cached counters: err="
                 << (reply->str != nullptr ? reply->str : "");
        return std::nullopt;
    }
    if (reply->type != REDIS_REPLY_ARRAY || (reply->elements % 2) != 0) {
        LOG_WARN << "[CraftProxyRep] Unexpected reputation reply shape; keeping cached counters: reply_type="
                 << reply->type;
        return std::nullopt;
    }
    std::map<uint64_t, PendingProxyReputation> pending;
    for (std::size_t i = 0; i + 1 < reply->elements; i += 2) {
        const redisReply* keyEl = reply->element[i];
        const redisReply* valEl = reply->element[i + 1];
        if (keyEl == nullptr || valEl == nullptr || keyEl->type != REDIS_REPLY_STRING ||
            valEl->type != REDIS_REPLY_STRING || keyEl->str == nullptr || valEl->str == nullptr) {
            continue;
        }
        uint64_t masterId = 0;
        std::string_view suffix;
        if (!ParseReputationField(std::string_view(keyEl->str, keyEl->len), masterId, suffix)) continue;
        const std::string_view valView(valEl->str, valEl->len);
        if (suffix == "o") {
            const int64_t n = ParseNonNegativeInt64(valView);
            if (n > 0) pending[masterId].orders = static_cast<uint32_t>(std::min<int64_t>(n, std::numeric_limits<uint32_t>::max()));
        } else if (suffix == "s") {
            const int64_t n = ParseNonNegativeInt64(valView);
            if (n > 0) pending[masterId].supreme = static_cast<uint32_t>(std::min<int64_t>(n, std::numeric_limits<uint32_t>::max()));
        } else if (suffix == "r") {
            const int64_t n = ParseNonNegativeInt64(valView);
            if (n > 0) pending[masterId].rare = static_cast<uint32_t>(std::min<int64_t>(n, std::numeric_limits<uint32_t>::max()));
        } else if (suffix == "g") {
            const int64_t n = ParseNonNegativeInt64(valView);
            if (n > 0) pending[masterId].netGold = static_cast<uint64_t>(n);
        } else if (suffix == "b") {
            pending[masterId].lastBuyer.assign(valView.data(), valView.size());
        }
    }
    for (auto it = pending.begin(); it != pending.end();) {
        if (it->second.orders == 0 && it->second.supreme == 0 && it->second.rare == 0 && it->second.netGold == 0) {
            it = pending.erase(it);
        } else {
            ++it;
        }
    }
    return pending;
}

void OnProxyReputationReply(const redisReply* reply) {
    auto pending = ParsePendingReputation(reply);
    if (!pending.has_value()) return;
    tlsPendingProxyReputation = std::move(*pending);

    // 同步完成后立即为本节点已在线且有待回账口碑的宗师执行回账。
    std::vector<entt::entity> toDrain;
    for (const auto& [masterId, _] : tlsPendingProxyReputation) {
        const entt::entity e = tlsEcs.GetPlayer(masterId);
        if (tlsEcs.actorRegistry.valid(e)) toDrain.push_back(e);
    }
    for (const entt::entity e : toDrain) {
        PlayerCraftSystem::DrainPendingProxyReputation(e);
    }
}

// ── 合服:源区的目录与台账搬进最终区(设计稿 §9.3)──
// 合服只写一份「源区 → 目标区」的映射,不动业务数据。目录和台账是按区分开的键,不搬的话,源区离线宗师的摊位在最终区的西市里
// 看不到,他没入账的口碑也再没有节点去取。每次读到映射都搬一遍:搬过的是空表,几个节点同时搬也不会搬重。
// 近 24 小时热榜的小时桶不搬:它自己 25 小时内过期,源区宗师的近期热度合服后从零累计。

// 源区目录里的摊位逐条写进最终区(目录里已经有他就以那条为准:那是他合服后自己发布的),确认写下之后再从源区删掉。
void FoldStallsIntoFinalZone(uint32_t sourceZone, const std::map<uint64_t, CraftProxyStallInfo>& stalls) {
    const uint32_t finalZone = tlsMergedZones.Final(sourceZone);
    if (finalZone == sourceZone) return; // 应答在途时映射撤了
    for (const auto& [masterId, stall] : stalls) {
        // 他在最终区刚发布过、还没确认:那是新条款,不能拿搬家的去顶掉它的重发。这一条下一轮再搬。
        if (tlsUnconfirmedStallPublishes.contains(StallSlot{finalZone, masterId})) continue;
        PublishStallUntilConfirmed({.zoneId = finalZone, .masterId = masterId, .stallBytes = stall.SerializeAsString(),
                                    .onlyIfAbsent = true},
                                   sourceZone);
    }
    if (!stalls.empty()) {
        LOG_INFO << "[CraftProxyDir] metric=craft_proxy_stall_folded source_zone_id=" << sourceZone
                 << " final_zone_id=" << finalZone << " count=" << stalls.size();
    }
}

// 源区台账里的待回账逐名宗师原子取走,再加进最终区的台账。取走只有一个节点拿得到值,所以几个节点同时搬不会加重。
// 取走之后进程没了,这名宗师这一份口碑就丢了(只影响展示);两张表不同槽,没有办法一步搬完。
void FoldReputationIntoFinalZone(uint32_t sourceZone, const std::vector<uint64_t>& masterIds) {
    const uint32_t finalZone = tlsMergedZones.Final(sourceZone);
    if (finalZone == sourceZone) return;
    for (const uint64_t masterId : masterIds) {
        (void)Ledger().take(sourceZone, masterId,
            [sourceZone, finalZone, masterId](std::optional<PlayerCraftSystem::TakenProxyReputation> taken) {
                if (taken.has_value()) {
                    AddToReputationLedger(finalZone, masterId, *taken);
                    return;
                }
                LOG_WARN << "[CraftProxyRep] Reputation take result unknown while folding a merged zone; the delta is either"
                         << " still in the source zone or lost (display-only counters): master_id=" << masterId
                         << " source_zone_id=" << sourceZone;
            });
    }
}

void FoldSourceZone(uint32_t sourceZone) {
    if (!tlsControlRedis.connected()) return;
    const std::string stallKey = PlayerCraftSystem::ProxyStallDirectoryKey(sourceZone);
    const int stallRet = tlsControlRedis.command(
        [sourceZone](hiredis::Hiredis*, redisReply* reply) {
            if (const auto stalls = ParseProxyDirectory(reply)) FoldStallsIntoFinalZone(sourceZone, *stalls);
        },
        "HGETALL %s", stallKey.c_str());
    const std::string reputationKey = PlayerCraftSystem::ProxyReputationLedgerKey(sourceZone);
    const int reputationRet = tlsControlRedis.command(
        [sourceZone](hiredis::Hiredis*, redisReply* reply) {
            const auto pending = ParsePendingReputation(reply);
            if (!pending.has_value()) return;
            std::vector<uint64_t> masterIds;
            masterIds.reserve(pending->size());
            for (const auto& [masterId, _] : *pending) masterIds.push_back(masterId);
            FoldReputationIntoFinalZone(sourceZone, masterIds);
        },
        "HGETALL %s", reputationKey.c_str());
    if (stallRet != REDIS_OK || reputationRet != REDIS_OK) {
        LOG_WARN << "[CraftProxyDir] Reading a merged zone was not sent; folding it again on the next merged zone read:"
                 << " source_zone_id=" << sourceZone << " stall_ret=" << stallRet << " reputation_ret=" << reputationRet;
    }
}

// 换上一份新读到的合服映射。解析不通(成环、跳数超限、目标区 0)就沿用旧的,回 false。
bool InstallMergedZones(const std::map<uint32_t, uint32_t>& mergedInto) {
    auto zones = MergedZones::Build(mergedInto);
    if (!zones.has_value()) {
        LOG_ERROR << "[CraftProxyDir] merged zone map cycles, exceeds the hop limit or targets zone 0; keeping the previous one:"
                  << " entries=" << mergedInto.size();
        return false;
    }
    tlsMergedZones = std::move(*zones);
    return true;
}

void OnMergedZonesUnread(const std::string& reason) {
    tlsTicksUntilMergedZoneRead = 0; // 下一拍就再试,不等满一分钟
    // 启动时 data_service 还没被发现,头一次读不到是正常的:连续第二次才记,之后每分钟一行。
    if ((++tlsMergedZoneReadFailures % kMergedZoneRefreshTicks) == 2) {
        LOG_WARN << "[CraftProxyDir] metric=craft_proxy_merged_zones_unread failures=" << tlsMergedZoneReadFailures
                 << " reason=" << reason << "; keeping the previous merged zone map";
    }
}

// 每 kMergedZoneRefreshTicks 拍从 data_service 重读一次合服映射,读到就把合进本区的源区搬过来。
void RefreshMergedZonesIfDue() {
    if (tlsTicksUntilMergedZoneRead > 0) {
        --tlsTicksUntilMergedZoneRead;
        return;
    }
    auto& dataServiceNodes = tlsNodeContextManager.GetRegistry(common::base::DataServiceNodeService);
    const auto sendable = SendableGrpcNodes(dataServiceNodes);
    if (sendable.empty()) {
        OnMergedZonesUnread("no sendable data_service node");
        return;
    }
    tlsTicksUntilMergedZoneRead = kMergedZoneRefreshTicks - 1;
    data_service::SendDataServiceGetMergedZones(
        dataServiceNodes, sendable.front(), google::protobuf::Empty{},
        [](const GrpcCallOutcome& outcome, const data_service::GetMergedZonesResponse* reply) {
            if (!outcome.ok() || reply == nullptr) {
                OnMergedZonesUnread("grpc_code=" + std::to_string(outcome.code) + " message=" + outcome.message);
                return;
            }
            tlsMergedZoneReadFailures = 0;
            std::map<uint32_t, uint32_t> mergedInto;
            for (const auto& entry : reply->merged_into()) mergedInto[entry.first] = entry.second;
            if (!InstallMergedZones(mergedInto)) return;
            for (const uint32_t sourceZone : tlsMergedZones.SourcesOf(LocalMarketZone())) FoldSourceZone(sourceZone);
        });
}

void RequestProxyDirectoryRefresh() {
    RefreshMergedZonesIfDue();
    ResendUnconfirmedStallPublishes();
    if (!tlsControlRedis.connected()) return;
    const uint32_t zoneId = LocalMarketZone();
    const std::string key = PlayerCraftSystem::ProxyStallDirectoryKey(zoneId);
    const int ret = tlsControlRedis.command(
        [](hiredis::Hiredis*, redisReply* reply) {
            if (auto directory = ParseProxyDirectory(reply)) ApplyProxyDirectoryRead(std::move(*directory));
        },
        "HGETALL %s", key.c_str());
    if (ret != REDIS_OK) {
        LOG_WARN << "[CraftProxyDir] Directory refresh command was not sent; keeping cached stalls: ret=" << ret;
    }
    const std::string repKey = PlayerCraftSystem::ProxyReputationLedgerKey(zoneId);
    const int repRet = tlsControlRedis.command(
        [](hiredis::Hiredis*, redisReply* reply) { OnProxyReputationReply(reply); },
        "HGETALL %s", repKey.c_str());
    if (repRet != REDIS_OK) {
        LOG_WARN << "[CraftProxyRep] Reputation refresh command was not sent; keeping cached counters: ret=" << repRet;
    }
    PlayerCraftSystem::RefreshProxyHotRanking(TimeSystem::NowSecondsUTC() / kSecondsPerHour);
    ReconcileVisitingStalls();
}

void FillStateSnapshot(entt::entity player, SkillCraftingStateSnapshot& out) {
    out.Clear();
    const auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
    const auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];

    out.set_scroll_craft_revision(craft.scroll_craft_revision());
    PlayerCraftSystem::FillMasterySnapshots(player, *out.mutable_forge_mastery(), *out.mutable_scroll_mastery());

    std::vector<const SkillScrollCraftTable*> scrolls;
    for (const auto& row : SkillScrollCraftTableManager::Instance().FindAll().data()) {
        if (row.enabled() != 0) scrolls.push_back(&row);
    }
    std::sort(scrolls.begin(), scrolls.end(), [](const auto* a, const auto* b) { return a->id() < b->id(); });
    for (const auto* row : scrolls) {
        auto* entry = out.add_scrolls();
        entry->set_scroll_id(row->id());
        entry->set_rarity_tier(row->rarity_tier());
        entry->set_fragment_item_id(row->fragment_item_id());
        entry->set_random_fragment_count(row->random_fragment_count());
        entry->set_random_gold_cost(row->random_gold_cost());
        entry->set_targeted_fragment_count(row->targeted_fragment_count());
        entry->set_targeted_gold_cost(row->targeted_gold_cost());
        entry->set_dismantle_fragment_count(row->dismantle_fragment_count());
        entry->set_rare_scroll_item_id(row->rare_scroll_item_id());
        entry->set_rare_scroll_count(row->rare_scroll_count());
        entry->set_rare_ink_item_id(row->rare_ink_item_id());
        entry->set_rare_ink_count(row->rare_ink_count());
        entry->set_rare_gold_cost(row->rare_gold_cost());
        for (const auto skillId : CollectScrollSkillIds(row->id())) {
            entry->add_skill_table_ids(skillId);
        }
    }

    std::vector<CraftedSkillBookEntry> books(craft.skill_books().begin(), craft.skill_books().end());
    std::sort(books.begin(), books.end(), [](const auto& a, const auto& b) { return a.book_id() < b.book_id(); });
    for (const auto& b : books) *out.add_skill_books() = b;

    std::vector<uint32_t> unlocked(craft.book_unlocked_skill_ids().begin(), craft.book_unlocked_skill_ids().end());
    std::sort(unlocked.begin(), unlocked.end());
    unlocked.erase(std::unique(unlocked.begin(), unlocked.end()), unlocked.end());
    for (const auto id : unlocked) out.add_book_unlocked_skill_ids(id);

    out.set_gold_balance(CurrencySystem::GetBalance(player, kCurrencyGold));
    out.set_fragment_owned(inventory.GetTotalItemCount(equipcraft::kScrollFragmentConfigId));
    out.set_rare_scroll_owned(inventory.GetTotalItemCount(equipcraft::kRareScrollPageConfigId));
    out.set_rare_ink_owned(inventory.GetTotalItemCount(equipcraft::kRareScrollInkConfigId));
    out.set_proxy_stall_open(craft.proxy_stall_open());
    out.set_proxy_forge_fee_gold(craft.proxy_forge_fee_gold());
    out.set_proxy_scroll_fee_gold(craft.proxy_scroll_fee_gold());
    out.set_craft_unlock_gate_enabled(PlayerCraftSystem::IsCraftUnlockGateEnabled());
    out.set_proxy_orders_completed(craft.proxy_orders_completed());
    out.set_supreme_forged_count(craft.supreme_forged_count());
    out.set_rare_books_crafted_count(craft.rare_books_crafted_count());
    out.set_master_showcase_tag(craft.master_showcase_tag());
    out.set_equipped_craft_title_id(ActiveCraftTitleId(craft));
    for (const auto tid : equipcraft::UnlockedCraftTitleIds(
             craft.forge_mastery_exp(), craft.scroll_mastery_exp(), craft.supreme_forged_count(),
             craft.rare_books_crafted_count(), craft.proxy_orders_completed())) {
        out.add_unlocked_craft_title_ids(tid);
    }
    out.set_team_free_proxy(craft.team_free_proxy());
    out.set_claimed_scroll_milestone_bits(craft.claimed_scroll_milestone_bits());
    if (craft.unread_proxy_digest_orders() > 0 || craft.unread_proxy_digest_net_gold() > 0 ||
        craft.unread_proxy_digest_new_titles_mask() != 0) {
        auto* digest = out.mutable_unread_proxy_digest();
        digest->set_orders_completed(craft.unread_proxy_digest_orders());
        digest->set_supreme_forged_count(craft.unread_proxy_digest_supreme());
        digest->set_rare_books_crafted_count(craft.unread_proxy_digest_rare());
        digest->set_net_gold_earned(craft.unread_proxy_digest_net_gold());
        digest->set_last_buyer_name(craft.unread_proxy_digest_last_buyer());
        digest->set_newly_unlocked_title_mask(craft.unread_proxy_digest_new_titles_mask());
    }
}

int FindBookIndex(const PlayerCraftComp& craft, uint64_t bookId) {
    for (int i = 0; i < craft.skill_books_size(); ++i) {
        if (craft.skill_books(i).book_id() == bookId) return i;
    }
    return -1;
}

void RemoveBookAt(PlayerCraftComp& craft, int index) {
    auto* books = craft.mutable_skill_books();
    if (index < 0 || index >= books->size()) return;
    if (index != books->size() - 1) {
        books->SwapElements(index, books->size() - 1);
    }
    books->RemoveLast();
}
} // namespace

bool PlayerCraftSystem::ValidateTables() {
    if (PlayerEquipmentV1System::ValidateQualityTable() != kSuccess) {
        LOG_ERROR << "[PlayerCraft] EquipAffixQuality table validation failed";
        return false;
    }
    const auto& scrolls = SkillScrollCraftTableManager::Instance().FindAll().data();
    if (scrolls.empty()) {
        LOG_ERROR << "[PlayerCraft] SkillScrollCraft table is empty";
        return false;
    }
    std::map<uint32_t, uint32_t> scrollRarity;
    for (const auto& scroll : scrolls) {
        if (scroll.id() == 0 || scroll.rarity_tier() > 1) {
            LOG_ERROR << "[PlayerCraft] invalid SkillScrollCraft row id=" << scroll.id()
                      << " rarity_tier=" << scroll.rarity_tier();
            return false;
        }
        if (scroll.enabled() == 0) continue;
        scrollRarity[scroll.id()] = scroll.rarity_tier();
        if (scroll.rarity_tier() == 0) {
            if (!ValidStackableMaterial(scroll.fragment_item_id(), scroll.random_fragment_count()) ||
                scroll.targeted_fragment_count() < scroll.random_fragment_count() ||
                scroll.dismantle_fragment_count() == 0 ||
                scroll.dismantle_fragment_count() > scroll.random_fragment_count()) {
                LOG_ERROR << "[PlayerCraft] invalid regular scroll recipe id=" << scroll.id();
                return false;
            }
        } else {
            if (!ValidStackableMaterial(scroll.rare_scroll_item_id(), scroll.rare_scroll_count()) ||
                !ValidStackableMaterial(scroll.rare_ink_item_id(), scroll.rare_ink_count())) {
                LOG_ERROR << "[PlayerCraft] invalid rare scroll recipe id=" << scroll.id();
                return false;
            }
        }
    }

    uint32_t totalScrollSkills = 0;
    uint32_t rareScrollSkills = 0;
    std::map<uint32_t, uint32_t> perScrollCount;
    for (const auto& skill : SkillTableManager::Instance().FindAll().data()) {
        if (skill.scroll_id() == 0) continue;
        const auto it = scrollRarity.find(skill.scroll_id());
        if (it == scrollRarity.end() || skill.season_id() != 0 || skill.battle_model() != 1 ||
            skill.rarity_tier() != it->second) {
            LOG_ERROR << "[PlayerCraft] skill scroll binding invalid skill_id=" << skill.id()
                      << " scroll_id=" << skill.scroll_id() << " rarity_tier=" << skill.rarity_tier();
            return false;
        }
        ++totalScrollSkills;
        ++perScrollCount[skill.scroll_id()];
        if (skill.rarity_tier() == 1) ++rareScrollSkills;
    }
    for (const auto& [scrollId, rarity] : scrollRarity) {
        (void)rarity;
        if (perScrollCount[scrollId] == 0) {
            LOG_ERROR << "[PlayerCraft] enabled scroll has no skills scroll_id=" << scrollId;
            return false;
        }
    }
    // 硬红线：永久技能中稀世绝学占比严锁 <= 10%。
    if (totalScrollSkills == 0 ||
        uint64_t{rareScrollSkills} * 10000u > uint64_t{totalScrollSkills} * equipcraft::kMaxRareSkillRatioBps) {
        LOG_ERROR << "[PlayerCraft] rare skill ratio exceeds 10% hard cap: rare=" << rareScrollSkills
                  << " total=" << totalScrollSkills;
        return false;
    }
    return true;
}

bool PlayerCraftSystem::IsCraftUnlockGateEnabled() {
    return gCraftUnlockGateEnabled;
}

void PlayerCraftSystem::SetCraftUnlockGateForTest(bool enabled) {
    gCraftUnlockGateEnabled = enabled;
}

void PlayerCraftSystem::SetCraftRollForTest(CraftRollFn fn) {
    gCraftRollFn = fn;
}

bool PlayerCraftSystem::IsSkillBookUnlocked(entt::entity player, uint32_t skillTableId) {
    if (skillTableId == 0 || !tlsEcs.actorRegistry.valid(player)) return false;
    const auto* craft = tlsEcs.actorRegistry.try_get<PlayerCraftComp>(player);
    if (craft == nullptr) return false;
    for (const auto id : craft->book_unlocked_skill_ids()) {
        if (id == skillTableId) return true;
    }
    return false;
}

void PlayerCraftSystem::FillMasterySnapshots(entt::entity player, SkillCraftMasterySnapshot& forgeOut,
                                             SkillCraftMasterySnapshot& scrollOut) {
    forgeOut.Clear();
    scrollOut.Clear();
    uint32_t forgeExp = 0;
    uint32_t scrollExp = 0;
    if (tlsEcs.actorRegistry.valid(player)) {
        if (const auto* craft = tlsEcs.actorRegistry.try_get<PlayerCraftComp>(player); craft != nullptr) {
            forgeExp = craft->forge_mastery_exp();
            scrollExp = craft->scroll_mastery_exp();
        }
    }
    const uint32_t forgeTier = equipcraft::MasteryTierForExp(forgeExp);
    forgeOut.set_tier(forgeTier);
    forgeOut.set_tier_name(equipcraft::MasteryTierName(forgeTier));
    forgeOut.set_exp(forgeExp);
    forgeOut.set_next_tier_exp(equipcraft::MasteryNextExp(forgeExp));
    forgeOut.set_bonus_rate_bps(equipcraft::ForgeTopQualityRateBps(forgeTier));

    const uint32_t scrollTier = equipcraft::MasteryTierForExp(scrollExp);
    scrollOut.set_tier(scrollTier);
    scrollOut.set_tier_name(equipcraft::MasteryTierName(scrollTier));
    scrollOut.set_exp(scrollExp);
    scrollOut.set_next_tier_exp(equipcraft::MasteryNextExp(scrollExp));
    scrollOut.set_bonus_rate_bps(equipcraft::ScrollBonusFragmentRateBps(scrollTier));
}

uint32_t PlayerCraftSystem::GetState(entt::entity player, GetSkillCraftingStateResponse& response) {
    response.Clear();
    if (const auto err = CheckPlayerReady(player); err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        return err;
    }
    DrainPendingProxyReputation(player);
    FillStateSnapshot(player, *response.mutable_state());
    return kSuccess;
}

void PlayerCraftSystem::CraftSkillBook(entt::entity player, const CraftSkillBookRequest& request,
                                       CraftSkillBookResponse& response) {
    response.Clear();
    response.set_client_request_id(request.client_request_id());
    const auto fail = [&](uint32_t tip) {
        response.mutable_error_message()->set_id(tip);
        if (CheckPlayerReady(player) == kSuccess) {
            FillStateSnapshot(player, *response.mutable_state());
        }
    };
    if (const auto err = CheckPlayerReady(player); err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        return;
    }
    if (request.client_request_id() == 0) {
        fail(kInvalidParameter);
        return;
    }

    const auto fingerprint = ClientRequestFingerprint(request);
    ClientRequestResult first;
    const auto verdict = client_request_dedup::Check(player, request.client_request_id(),
                                                     ClientRequestKind::kSkillScrollCraft, fingerprint, first);
    if (verdict == ClientRequestVerdict::kReplay) {
        response.set_replayed(true);
        response.set_bonus_fragments_granted(first.scrollBonusFragments);
        const auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
        if (const int idx = FindBookIndex(craft, first.craftedSkillBookId); idx >= 0) {
            *response.mutable_crafted_book() = craft.skill_books(idx);
        } else {
            response.mutable_crafted_book()->set_book_id(first.craftedSkillBookId);
            response.mutable_crafted_book()->set_skill_table_id(first.craftedSkillTableId);
        }
        FillStateSnapshot(player, *response.mutable_state());
        return;
    }
    if (verdict == ClientRequestVerdict::kMismatch) {
        fail(kInvalidParameter);
        return;
    }
    if (verdict != ClientRequestVerdict::kNew) {
        fail(kServiceUnavailable);
        return;
    }

    if (const auto busy = CheckWritable(player); busy != kSuccess) {
        fail(busy);
        return;
    }

    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
    auto& ledger = tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player);
    if (craft.scroll_craft_revision() == std::numeric_limits<uint64_t>::max() ||
        ledger.next_seq() == std::numeric_limits<uint64_t>::max()) {
        fail(kServiceUnavailable);
        return;
    }
    if (request.expected_revision() != craft.scroll_craft_revision()) {
        fail(kSkillCraftRevisionChanged);
        return;
    }
    // 书架满了不制书:扣料扣银之前判;提交段核修订号未变,书架在两次检查之间不会变多。
    if (static_cast<uint32_t>(craft.skill_books_size()) >= equipcraft::kMaxBookshelfBooks) {
        fail(kSkillBookshelfFull);
        return;
    }

    const auto* scroll = ScrollRow(request.scroll_id());
    if (scroll == nullptr || scroll->enabled() == 0) {
        fail(kSkillScrollInvalid);
        return;
    }
    const auto pool = CollectScrollSkillIds(scroll->id());
    if (pool.empty()) {
        fail(kSkillScrollInvalid);
        return;
    }

    const auto mode = request.mode();
    uint32_t chosenSkillId = 0;
    ItemCountMap consumed;
    uint64_t baseGoldCost = 0;
    if (mode == CraftSkillBookRequest::RANDOM_REGULAR) {
        if (scroll->rarity_tier() != 0 || request.target_skill_table_id() != 0) {
            fail(kSkillScrollInvalid);
            return;
        }
        chosenSkillId = pool[RollBelow(static_cast<uint32_t>(pool.size()))];
        consumed[scroll->fragment_item_id()] += scroll->random_fragment_count();
        baseGoldCost = scroll->random_gold_cost();
    } else if (mode == CraftSkillBookRequest::TARGETED_REGULAR) {
        if (scroll->rarity_tier() != 0 ||
            !std::binary_search(pool.begin(), pool.end(), request.target_skill_table_id())) {
            fail(kSkillScrollInvalid);
            return;
        }
        chosenSkillId = request.target_skill_table_id();
        consumed[scroll->fragment_item_id()] += scroll->targeted_fragment_count();
        baseGoldCost = scroll->targeted_gold_cost();
    } else if (mode == CraftSkillBookRequest::TARGETED_RARE) {
        if (scroll->rarity_tier() != 1 ||
            !std::binary_search(pool.begin(), pool.end(), request.target_skill_table_id())) {
            fail(kSkillScrollInvalid);
            return;
        }
        chosenSkillId = request.target_skill_table_id();
        consumed[scroll->rare_scroll_item_id()] += scroll->rare_scroll_count();
        consumed[scroll->rare_ink_item_id()] += scroll->rare_ink_count();
        baseGoldCost = scroll->rare_gold_cost();
    } else {
        fail(kInvalidParameter);
        return;
    }

    // 解析跨节点/离线名匠共享代制摊位（零物品移交；买家本地原子制书与署名，95% 净银两走 asset_op 异步入账）。
    const uint64_t buyerId = tlsEcs.GetPlayerId(player);
    uint64_t proxyMasterId = request.proxy_master_player_id();
    uint64_t proxyFeeGold = 0;
    uint64_t proxyNetGold = 0;
    uint32_t proxyMasterTitleId = 0;
    std::string proxyMasterName;
    uint32_t effectiveScrollTier = equipcraft::MasteryTierForExp(craft.scroll_mastery_exp());
    PlayerMailOutboxSystem::PreparedProxyFeeMail preparedProxyMail;
    if (proxyMasterId != 0) {
        CraftProxyStallInfo stall;
        if (!PlayerCraftSystem::ResolveSharedProxyStall(buyerId, proxyMasterId, false, true, stall)) {
            fail(kEquipProxyMasterUnavailable);
            return;
        }
        // 同队免费只认为这条请求现读的名单(team_roster_for_request.h),宗师不必在本节点;读不到组队权威就按不同队收费。
        const bool teamFree = stall.team_free_proxy() && TeamRosterForRequest::IsTeammate(player, proxyMasterId);
        proxyFeeGold = teamFree ? 0u : stall.proxy_scroll_fee_gold();
        // 买家只同意付到 max_proxy_fee_gold(下单时看到的报价):此刻更贵(宗师调了价、已经不同队)就不成交,更便宜照实际收。
        if (proxyFeeGold > request.max_proxy_fee_gold()) {
            fail(kEquipProxyFeeChanged);
            return;
        }
        proxyNetGold = equipcraft::ProxyNetGold(proxyFeeGold);
        if (proxyNetGold > 0 &&
            GainBlockService::IsGloballyBlocked(GainBlockService::GainType::kCurrency,
                                                static_cast<uint32_t>(kCurrencyGold))) {
            fail(kEquipProxyMasterUnavailable);
            return;
        }
        proxyMasterTitleId = stall.equipped_craft_title_id();
        proxyMasterName = stall.master_name();
        effectiveScrollTier = equipcraft::kMasteryMaster;
    }

    // 防洗白硬隔离：代工费(proxyFeeGold)永远只扣流通银两(kCurrencyGold)；
    // 仅稀世绝学定向制书(TARGETED_RARE，产物必定永久绑定)的系统手续费允许优先抵扣绑定银两。
    const bool allowBindForBaseFee = (mode == CraftSkillBookRequest::TARGETED_RARE);
    const uint64_t strictGold = proxyFeeGold + (allowBindForBaseFee ? 0u : baseGoldCost);
    const uint64_t preferBindGold = allowBindForBaseFee ? baseGoldCost : 0u;
    if ((strictGold > 0 || preferBindGold > 0) &&
        !CurrencySystem::CanAffordSplitGold(player, strictGold, preferBindGold)) {
        fail(kSkillGoldNotEnough);
        return;
    }
    const auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
    const auto matVerdict = BagService::CheckRemovable(player, inventory, consumed);
    if (matVerdict == BagService::RemovalVerdict::kInsufficient) {
        fail(kSkillCraftMaterialNotEnough);
        return;
    }
    if (matVerdict != BagService::RemovalVerdict::kEnough) {
        fail(kFeatureUnavailable);
        return;
    }
    if (proxyMasterId != 0 && proxyNetGold > 0) {
        const auto payoutErr = PlayerMailOutboxSystem::PrepareProxyFeePayout(
            player, proxyMasterId, proxyNetGold, request.client_request_id(),
            PlayerNameOf(player), preparedProxyMail);
        if (payoutErr != kSuccess) {
            fail(payoutErr);
            return;
        }
    }

    // 巧匠/宗师拓印常规书时按 5%/10% 概率返还 2 张绑定悟道残页（不提高稀世产出）。
    uint32_t bonusFragments = 0;
    std::vector<InitItemParam> gained;
    if (scroll->rarity_tier() == 0) {
        const uint32_t bonusRate = equipcraft::ScrollBonusFragmentRateBps(effectiveScrollTier);
        if (bonusRate > 0 && RollBelow(10000u) < bonusRate) {
            if (BagService::CheckInventoryExchangeSpace(player, consumed,
                                                        {{scroll->fragment_item_id(), equipcraft::kScrollBonusFragmentsCount}}) == kSuccess) {
                bonusFragments = equipcraft::kScrollBonusFragmentsCount;
                InitItemParam bonusParam;
                bonusParam.itemPBComp.set_item_id(kInvalidGuid);
                bonusParam.itemPBComp.set_config_id(scroll->fragment_item_id());
                bonusParam.itemPBComp.set_size(bonusFragments);
                bonusParam.itemPBComp.set_bound(true);
                gained.push_back(std::move(bonusParam));
            }
        }
    }

    const auto ledgerBefore = ledger.SerializeAsString();
    const uint64_t revBefore = craft.scroll_craft_revision();
    // 常规卷宗可交易残页充足时优先纯耗可交易残页，避免巧匠/宗师返还的少量绑定残页误染毒后续可交易技能书。
    const bool preferTradableOnly =
        (mode != CraftSkillBookRequest::TARGETED_RARE) &&
        BagService::RemovableTradableCount(player, inventory, scroll->fragment_item_id()) >=
            consumed.at(scroll->fragment_item_id());
    CraftedSkillBookEntry newBook;
    bool consumedBound = false;
    std::vector<GuidVector> written;
    const auto exErr = BagService::ExchangeInventoryExact(
        player, consumed, gained, {}, request.client_request_id(), "{\"operation\":\"skill_scroll_craft\"}", written,
        [&](const std::vector<GuidVector>&) -> uint32_t {
            if (ledger.SerializeAsString() != ledgerBefore || craft.scroll_craft_revision() != revBefore ||
                CheckWritable(player) != kSuccess) {
                return kFeatureUnavailable;
            }
            if ((strictGold > 0 || preferBindGold > 0) &&
                !CurrencySystem::CanAffordSplitGold(player, strictGold, preferBindGold)) {
                return kSkillGoldNotEnough;
            }
            if (proxyMasterId != 0) {
                CraftProxyStallInfo liveStall;
                if (!PlayerCraftSystem::ResolveSharedProxyStall(buyerId, proxyMasterId, false, true, liveStall)) {
                    return kEquipProxyMasterUnavailable;
                }
                const bool liveTeamFree = liveStall.team_free_proxy() &&
                    TeamRosterForRequest::IsTeammate(player, proxyMasterId);
                const uint64_t liveFee = liveTeamFree ? 0u : liveStall.proxy_scroll_fee_gold();
                if (liveFee != proxyFeeGold) {
                    return kEquipProxyMasterUnavailable;
                }
                if (proxyNetGold > 0 &&
                    GainBlockService::IsGloballyBlocked(GainBlockService::GainType::kCurrency,
                                                        static_cast<uint32_t>(kCurrencyGold))) {
                    return kEquipProxyMasterUnavailable;
                }
            }

            const uint64_t bookId = craft.next_book_seq() == 0 ? 1u : craft.next_book_seq();
            newBook.Clear();
            newBook.set_book_id(bookId);
            newBook.set_skill_table_id(chosenSkillId);
            newBook.set_scroll_id(scroll->id());
            newBook.set_rarity_tier(scroll->rarity_tier());
            // 防洗白硬隔离：稀世绝学消耗天工秘墨（或任何绑定材料）产物永久仅自用绑定；常规书按实扣材料绑定性决定。
            newBook.set_bound(mode == CraftSkillBookRequest::TARGETED_RARE ? true : consumedBound);
            if (effectiveScrollTier == equipcraft::kMasteryMaster) {
                const uint64_t signerId = proxyMasterId != 0 ? proxyMasterId : buyerId;
                newBook.set_crafter_player_id(signerId);
                newBook.set_crafter_title_id(proxyMasterId != 0 ? proxyMasterTitleId : ActiveCraftTitleId(craft));
                newBook.set_crafter_name(proxyMasterId != 0 ? proxyMasterName : PlayerNameOf(player));
            }

            ClientRequestResult applied;
            applied.craftedSkillBookId = bookId;
            applied.craftedSkillTableId = chosenSkillId;
            applied.scrollCraftRevision = revBefore + 1;
            applied.scrollBonusFragments = bonusFragments;

            ClientRequestLedgerComp nextLedger = ledger;
            if (!client_request_ledger::Remember(nextLedger, request.client_request_id(),
                                                 ClientRequestKind::kSkillScrollCraft, fingerprint, applied) ||
                !client_request_ledger::Validate(nextLedger).empty()) {
                return kServiceUnavailable;
            }
            if (strictGold > 0 || preferBindGold > 0) {
                const auto deductErr = CurrencySystem::DeductSplitGold(
                    player, strictGold, preferBindGold, TX_SKILL_SCROLL_CRAFT, request.client_request_id());
                if (deductErr != kSuccess) return kSkillGoldNotEnough;
            }
            if (proxyMasterId != 0 && proxyNetGold > 0) {
                // 95% 净银两写入买家同事务 WALLET 持久组的待寄邮件出箱，经邮件服务 asset_op 异步入账。
                PlayerMailOutboxSystem::CommitPreparedProxyFee(player, preparedProxyMail,
                                                               TimeSystem::NowMillisecondsUTC());
            }
            *craft.add_skill_books() = newBook;
            craft.set_next_book_seq(bookId + 1);
            craft.set_scroll_craft_revision(revBefore + 1);
            if (proxyMasterId == 0) {
                if (craft.scroll_mastery_exp() < std::numeric_limits<uint32_t>::max()) {
                    craft.set_scroll_mastery_exp(craft.scroll_mastery_exp() + 1);
                }
                if (mode == CraftSkillBookRequest::TARGETED_RARE &&
                    craft.rare_books_crafted_count() < std::numeric_limits<uint32_t>::max()) {
                    craft.set_rare_books_crafted_count(craft.rare_books_crafted_count() + 1u);
                }
            }
            ledger.Swap(&nextLedger);
            return kSuccess;
        }, preferTradableOnly, &consumedBound);

    if (exErr != kSuccess) {
        fail(exErr);
        return;
    }

    if (proxyMasterId != 0) {
        PlayerCraftSystem::RecordProxyOrderReputation(
            proxyMasterId, 0u, mode == CraftSkillBookRequest::TARGETED_RARE ? 1u : 0u,
            proxyNetGold, PlayerNameOf(player));
    }
    PlayerLifecycleSystem::RequestKeyProgressSave(player, "skill_scroll_craft");
    *response.mutable_crafted_book() = newBook;
    response.set_bonus_fragments_granted(bonusFragments);
    FillStateSnapshot(player, *response.mutable_state());
}

void PlayerCraftSystem::LearnSkillBook(entt::entity player, const LearnSkillBookRequest& request,
                                       LearnSkillBookResponse& response) {
    response.Clear();
    response.set_client_request_id(request.client_request_id());
    const auto fail = [&](uint32_t tip) {
        response.mutable_error_message()->set_id(tip);
        if (CheckPlayerReady(player) == kSuccess) {
            FillStateSnapshot(player, *response.mutable_state());
        }
    };
    if (const auto err = CheckPlayerReady(player); err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        return;
    }
    if (request.client_request_id() == 0 || request.book_id() == 0) {
        fail(kInvalidParameter);
        return;
    }

    const auto fingerprint = ClientRequestFingerprint(request);
    ClientRequestResult first;
    const auto verdict = client_request_dedup::Check(player, request.client_request_id(),
                                                     ClientRequestKind::kLearnSkillBook, fingerprint, first);
    if (verdict == ClientRequestVerdict::kReplay) {
        response.set_replayed(true);
        response.set_learned_skill_table_id(first.craftedSkillTableId);
        FillStateSnapshot(player, *response.mutable_state());
        return;
    }
    if (verdict == ClientRequestVerdict::kMismatch) {
        fail(kInvalidParameter);
        return;
    }
    if (verdict != ClientRequestVerdict::kNew) {
        fail(kServiceUnavailable);
        return;
    }

    if (const auto busy = CheckWritable(player); busy != kSuccess) {
        fail(busy);
        return;
    }

    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
    auto& ledger = tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player);
    if (craft.scroll_craft_revision() == std::numeric_limits<uint64_t>::max() ||
        ledger.next_seq() == std::numeric_limits<uint64_t>::max()) {
        fail(kServiceUnavailable);
        return;
    }
    if (request.expected_revision() != craft.scroll_craft_revision()) {
        fail(kSkillCraftRevisionChanged);
        return;
    }

    const int bookIdx = FindBookIndex(craft, request.book_id());
    if (bookIdx < 0) {
        fail(kSkillBookNotFound);
        return;
    }
    const uint32_t skillId = craft.skill_books(bookIdx).skill_table_id();
    const auto* row = SkillRow(skillId);
    if (row == nullptr || row->season_id() != 0 || row->battle_model() != 1) {
        fail(kInvalidTableId);
        return;
    }

    const uint32_t requiredMask = request.pet_id() == 0 ? 1u : 2u;
    if ((row->caster_mask() & requiredMask) == 0) {
        fail(kSkillNotInClass);
        return;
    }
    if (IsSkillBookUnlocked(player, skillId)) {
        fail(kSkillAlreadyBookUnlocked);
        return;
    }

    if (request.pet_id() == 0) {
        if (tlsEcs.actorRegistry.try_get<PlayerSkillListComp>(player) == nullptr) {
            fail(kServiceUnavailable);
            return;
        }
    } else {
        // 先校验宝宝存在性与可写状态，确保后面不发生半写。
        if (const auto petErr = PetSystem::CheckCanUnlockSkillFromBook(player, request.pet_id());
            petErr != kSuccess) {
            fail(petErr);
            return;
        }
    }

    ClientRequestResult applied;
    applied.craftedSkillBookId = request.book_id();
    applied.craftedSkillTableId = skillId;
    applied.scrollCraftRevision = craft.scroll_craft_revision() + 1;

    ClientRequestLedgerComp nextLedger = ledger;
    if (!client_request_ledger::Remember(nextLedger, request.client_request_id(),
                                         ClientRequestKind::kLearnSkillBook, fingerprint, applied) ||
        !client_request_ledger::Validate(nextLedger).empty()) {
        fail(kServiceUnavailable);
        return;
    }

    RemoveBookAt(craft, bookIdx);
    craft.add_book_unlocked_skill_ids(skillId);
    craft.set_scroll_craft_revision(applied.scrollCraftRevision);

    // 永久解锁且绝不顶掉任何已有技能。
    if (request.pet_id() == 0) {
        auto& skillList = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player);
        int existingIdx = -1;
        for (int i = 0; i < skillList.skill_list_size(); ++i) {
            if (skillList.skill_list(i).skill_table_id() == skillId) {
                existingIdx = i;
                break;
            }
        }
        if (existingIdx < 0) {
            auto* added = skillList.add_skill_list();
            added->set_skill_table_id(skillId);
            added->set_rank(1);
        } else if (skillList.skill_list(existingIdx).rank() == 0) {
            skillList.mutable_skill_list(existingIdx)->set_rank(1);
        }
        if (PlayerSkillSystem::IsPassiveSkill(*row)) {
            PlayerAttributeSystem::Recalculate(player, PlayerAttributeSystem::RecalcReason::kSkillChanged);
            PlayerAttributeSystem::PushPanel(player);
        }
    } else {
        (void)PetSystem::UnlockSkillFromBook(player, request.pet_id(), skillId);
    }

    ledger.Swap(&nextLedger);
    PlayerLifecycleSystem::RequestKeyProgressSave(player, "skill_book_learned");
    response.set_learned_skill_table_id(skillId);
    FillStateSnapshot(player, *response.mutable_state());
}

void PlayerCraftSystem::DismantleSkillBook(entt::entity player, const DismantleSkillBookRequest& request,
                                           DismantleSkillBookResponse& response) {
    response.Clear();
    response.set_client_request_id(request.client_request_id());
    const auto fail = [&](uint32_t tip) {
        response.mutable_error_message()->set_id(tip);
        if (CheckPlayerReady(player) == kSuccess) {
            FillStateSnapshot(player, *response.mutable_state());
        }
    };
    if (const auto err = CheckPlayerReady(player); err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        return;
    }
    if (request.client_request_id() == 0 || request.book_id() == 0) {
        fail(kInvalidParameter);
        return;
    }

    const auto fingerprint = ClientRequestFingerprint(request);
    ClientRequestResult first;
    const auto verdict = client_request_dedup::Check(player, request.client_request_id(),
                                                     ClientRequestKind::kDismantleSkillBook, fingerprint, first);
    if (verdict == ClientRequestVerdict::kReplay) {
        response.set_replayed(true);
        response.set_refunded_fragments(first.scrollBonusFragments);
        FillStateSnapshot(player, *response.mutable_state());
        return;
    }
    if (verdict == ClientRequestVerdict::kMismatch) {
        fail(kInvalidParameter);
        return;
    }
    if (verdict != ClientRequestVerdict::kNew) {
        fail(kServiceUnavailable);
        return;
    }

    if (const auto busy = CheckWritable(player); busy != kSuccess) {
        fail(busy);
        return;
    }

    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
    auto& ledger = tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player);
    if (craft.scroll_craft_revision() == std::numeric_limits<uint64_t>::max() ||
        ledger.next_seq() == std::numeric_limits<uint64_t>::max()) {
        fail(kServiceUnavailable);
        return;
    }
    if (request.expected_revision() != craft.scroll_craft_revision()) {
        fail(kSkillCraftRevisionChanged);
        return;
    }

    const int bookIdx = FindBookIndex(craft, request.book_id());
    if (bookIdx < 0) {
        fail(kSkillBookNotFound);
        return;
    }
    const CraftedSkillBookEntry book = craft.skill_books(bookIdx);
    if (book.rarity_tier() != 0) {
        fail(kSkillBookNotDismantlable);
        return;
    }
    const auto* scroll = ScrollRow(book.scroll_id());
    if (scroll == nullptr || scroll->dismantle_fragment_count() == 0 ||
        !ValidStackableMaterial(scroll->fragment_item_id(), scroll->dismantle_fragment_count())) {
        fail(kSkillBookNotDismantlable);
        return;
    }

    InitItemParam refundParam;
    refundParam.itemPBComp.set_item_id(kInvalidGuid);
    refundParam.itemPBComp.set_config_id(scroll->fragment_item_id());
    refundParam.itemPBComp.set_size(scroll->dismantle_fragment_count());
    refundParam.itemPBComp.set_bound(book.bound());

    const auto ledgerBefore = ledger.SerializeAsString();
    const uint64_t revBefore = craft.scroll_craft_revision();
    std::vector<GuidVector> written;
    const auto exErr = BagService::ExchangeInventoryExact(
        player, {}, {refundParam}, {}, request.client_request_id(), "{\"operation\":\"skill_book_dismantle\"}", written,
        [&](const std::vector<GuidVector>&) -> uint32_t {
            if (ledger.SerializeAsString() != ledgerBefore || craft.scroll_craft_revision() != revBefore ||
                CheckWritable(player) != kSuccess) {
                return kFeatureUnavailable;
            }
            const int currentIdx = FindBookIndex(craft, request.book_id());
            if (currentIdx < 0) return kSkillBookNotFound;

            ClientRequestResult applied;
            applied.craftedSkillBookId = book.book_id();
            applied.craftedSkillTableId = book.skill_table_id();
            applied.scrollCraftRevision = revBefore + 1;
            applied.scrollBonusFragments = scroll->dismantle_fragment_count();

            ClientRequestLedgerComp nextLedger = ledger;
            if (!client_request_ledger::Remember(nextLedger, request.client_request_id(),
                                                 ClientRequestKind::kDismantleSkillBook, fingerprint, applied) ||
                !client_request_ledger::Validate(nextLedger).empty()) {
                return kServiceUnavailable;
            }
            RemoveBookAt(craft, currentIdx);
            craft.set_scroll_craft_revision(revBefore + 1);
            ledger.Swap(&nextLedger);
            return kSuccess;
        });

    if (exErr != kSuccess) {
        fail(exErr);
        return;
    }

    PlayerLifecycleSystem::RequestKeyProgressSave(player, "skill_book_dismantled");
    response.set_refunded_fragments(scroll->dismantle_fragment_count());
    FillStateSnapshot(player, *response.mutable_state());
}

void PlayerCraftSystem::SealSkillBook(entt::entity player, const SealSkillBookRequest& request,
                                      SealSkillBookResponse& response) {
    response.Clear();
    response.set_client_request_id(request.client_request_id());
    const auto fail = [&](uint32_t tip) {
        response.mutable_error_message()->set_id(tip);
        if (CheckPlayerReady(player) == kSuccess) {
            FillStateSnapshot(player, *response.mutable_state());
        }
    };
    if (const auto err = CheckPlayerReady(player); err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        return;
    }
    if (request.client_request_id() == 0 || request.book_id() == 0) {
        fail(kInvalidParameter);
        return;
    }

    const auto fingerprint = ClientRequestFingerprint(request);
    ClientRequestResult first;
    const auto verdict = client_request_dedup::Check(player, request.client_request_id(),
                                                     ClientRequestKind::kSealSkillBook, fingerprint, first);
    if (verdict == ClientRequestVerdict::kReplay) {
        response.set_replayed(true);
        response.set_item_id(first.sealedBookItemId);
        response.set_skill_table_id(first.craftedSkillTableId);
        FillStateSnapshot(player, *response.mutable_state());
        return;
    }
    if (verdict == ClientRequestVerdict::kMismatch) {
        fail(kInvalidParameter);
        return;
    }
    if (verdict != ClientRequestVerdict::kNew) {
        fail(kServiceUnavailable);
        return;
    }

    if (const auto busy = CheckWritable(player); busy != kSuccess) {
        fail(busy);
        return;
    }

    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
    auto& ledger = tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player);
    if (craft.scroll_craft_revision() == std::numeric_limits<uint64_t>::max() ||
        ledger.next_seq() == std::numeric_limits<uint64_t>::max()) {
        fail(kServiceUnavailable);
        return;
    }
    if (request.expected_revision() != craft.scroll_craft_revision()) {
        fail(kSkillCraftRevisionChanged);
        return;
    }

    const int bookIdx = FindBookIndex(craft, request.book_id());
    if (bookIdx < 0) {
        fail(kSkillBookNotFound);
        return;
    }
    const CraftedSkillBookEntry book = craft.skill_books(bookIdx);
    // 防洗白硬隔离：仅未绑定常规技能书允许封卷入包流通；稀世绝学或绑定书一律拒绝。
    if (book.bound() || book.rarity_tier() != 0 || book.skill_table_id() == 0 ||
        !SkillTableManager::Instance().Exists(book.skill_table_id())) {
        fail(kInvalidParameter);
        return;
    }
    const auto* sealedItemRow = ItemTableManager::Instance().FindByIdSilent(equipcraft::kSealedSkillBookConfigId).first;
    if (sealedItemRow == nullptr || sealedItemRow->max_stack_size() != 1 || sealedItemRow->equip_kind() != 0) {
        fail(kInvalidTableData);
        return;
    }

    InitItemParam sealedParam;
    sealedParam.itemPBComp.set_item_id(kInvalidGuid);
    sealedParam.itemPBComp.set_config_id(equipcraft::kSealedSkillBookConfigId);
    sealedParam.itemPBComp.set_size(1);
    sealedParam.itemPBComp.set_bound(false);
    auto* sealedData = sealedParam.itemPBComp.mutable_sealed_skill_book();
    sealedData->set_skill_table_id(book.skill_table_id());
    sealedData->set_scroll_id(book.scroll_id());
    sealedData->set_rarity_tier(0);
    if (!book.crafter_name().empty()) sealedData->set_crafter_name(book.crafter_name());
    if (book.crafter_player_id() != 0) sealedData->set_crafter_player_id(book.crafter_player_id());
    if (book.crafter_title_id() != 0) sealedData->set_crafter_title_id(book.crafter_title_id());

    const auto ledgerBefore = ledger.SerializeAsString();
    const uint64_t revBefore = craft.scroll_craft_revision();
    Guid createdItemId = 0;
    std::vector<GuidVector> written;
    const auto exErr = BagService::ExchangeInventoryExact(
        player, {}, {sealedParam}, {}, request.client_request_id(), "{\"operation\":\"skill_book_seal\"}", written,
        [&](const std::vector<GuidVector>& createdGuids) -> uint32_t {
            if (ledger.SerializeAsString() != ledgerBefore || craft.scroll_craft_revision() != revBefore ||
                CheckWritable(player) != kSuccess) {
                return kFeatureUnavailable;
            }
            if (createdGuids.size() != 1 || createdGuids[0].size() != 1 || createdGuids[0][0] == 0) {
                return kServiceUnavailable;
            }
            const int currentIdx = FindBookIndex(craft, request.book_id());
            if (currentIdx < 0) return kSkillBookNotFound;

            createdItemId = createdGuids[0][0];
            ClientRequestResult applied;
            applied.craftedSkillBookId = book.book_id();
            applied.craftedSkillTableId = book.skill_table_id();
            applied.scrollCraftRevision = revBefore + 1;
            applied.sealedBookItemId = createdItemId;

            ClientRequestLedgerComp nextLedger = ledger;
            if (!client_request_ledger::Remember(nextLedger, request.client_request_id(),
                                                 ClientRequestKind::kSealSkillBook, fingerprint, applied) ||
                !client_request_ledger::Validate(nextLedger).empty()) {
                return kServiceUnavailable;
            }
            RemoveBookAt(craft, currentIdx);
            craft.set_scroll_craft_revision(revBefore + 1);
            ledger.Swap(&nextLedger);
            return kSuccess;
        });

    if (exErr != kSuccess) {
        fail(exErr);
        return;
    }

    PlayerLifecycleSystem::RequestKeyProgressSave(player, "skill_book_sealed");
    response.set_item_id(createdItemId);
    response.set_skill_table_id(book.skill_table_id());
    FillStateSnapshot(player, *response.mutable_state());
}

void PlayerCraftSystem::UnsealSkillBook(entt::entity player, const UnsealSkillBookRequest& request,
                                        UnsealSkillBookResponse& response) {
    response.Clear();
    response.set_client_request_id(request.client_request_id());
    const auto fail = [&](uint32_t tip) {
        response.mutable_error_message()->set_id(tip);
        if (CheckPlayerReady(player) == kSuccess) {
            FillStateSnapshot(player, *response.mutable_state());
        }
    };
    if (const auto err = CheckPlayerReady(player); err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        return;
    }
    if (request.client_request_id() == 0 || request.item_id() == 0) {
        fail(kInvalidParameter);
        return;
    }

    const auto fingerprint = ClientRequestFingerprint(request);
    ClientRequestResult first;
    const auto verdict = client_request_dedup::Check(player, request.client_request_id(),
                                                     ClientRequestKind::kUnsealSkillBook, fingerprint, first);
    if (verdict == ClientRequestVerdict::kReplay) {
        response.set_replayed(true);
        const auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
        if (const int idx = FindBookIndex(craft, first.craftedSkillBookId); idx >= 0) {
            *response.mutable_unsealed_book() = craft.skill_books(idx);
        } else {
            response.mutable_unsealed_book()->set_book_id(first.craftedSkillBookId);
            response.mutable_unsealed_book()->set_skill_table_id(first.craftedSkillTableId);
        }
        FillStateSnapshot(player, *response.mutable_state());
        return;
    }
    if (verdict == ClientRequestVerdict::kMismatch) {
        fail(kInvalidParameter);
        return;
    }
    if (verdict != ClientRequestVerdict::kNew) {
        fail(kServiceUnavailable);
        return;
    }

    if (const auto busy = CheckWritable(player); busy != kSuccess) {
        fail(busy);
        return;
    }

    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
    auto& ledger = tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player);
    auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
    if (craft.scroll_craft_revision() == std::numeric_limits<uint64_t>::max() ||
        craft.next_book_seq() == std::numeric_limits<uint64_t>::max() ||
        ledger.next_seq() == std::numeric_limits<uint64_t>::max()) {
        fail(kServiceUnavailable);
        return;
    }
    if (request.expected_revision() != craft.scroll_craft_revision()) {
        fail(kSkillCraftRevisionChanged);
        return;
    }

    const auto* item = inventory.GetItemCompByGuid(request.item_id());
    if (item == nullptr) {
        fail(kSkillBookNotFound);
        return;
    }
    if (item->config_id() != equipcraft::kSealedSkillBookConfigId || item->size() != 1 ||
        !item->has_sealed_skill_book()) {
        fail(kInvalidParameter);
        return;
    }
    const auto& sealed = item->sealed_skill_book();
    if (sealed.skill_table_id() == 0 || sealed.rarity_tier() != 0 ||
        !SkillTableManager::Instance().Exists(sealed.skill_table_id())) {
        fail(kInvalidParameter);
        return;
    }
    if (BagService::CheckRemovableInstances(player, inventory, {request.item_id()}) != BagService::RemovalVerdict::kEnough) {
        fail(kFeatureUnavailable);
        return;
    }
    // 书架满了不开卷,封卷道籍留在背包里。
    if (static_cast<uint32_t>(craft.skill_books_size()) >= equipcraft::kMaxBookshelfBooks) {
        fail(kSkillBookshelfFull);
        return;
    }

    const uint64_t bookId = craft.next_book_seq() == 0 ? 1u : craft.next_book_seq();
    const uint64_t revBefore = craft.scroll_craft_revision();
    CraftedSkillBookEntry newBook;
    newBook.set_book_id(bookId);
    newBook.set_skill_table_id(sealed.skill_table_id());
    newBook.set_scroll_id(sealed.scroll_id());
    newBook.set_rarity_tier(0);
    // 防洗白：若封卷道具本身带绑定标记，开卷回书架后严格继承绑定。
    newBook.set_bound(item->bound());
    if (!sealed.crafter_name().empty()) newBook.set_crafter_name(sealed.crafter_name());
    if (sealed.crafter_player_id() != 0) newBook.set_crafter_player_id(sealed.crafter_player_id());
    if (sealed.crafter_title_id() != 0) newBook.set_crafter_title_id(sealed.crafter_title_id());

    ClientRequestResult applied;
    applied.craftedSkillBookId = bookId;
    applied.craftedSkillTableId = sealed.skill_table_id();
    applied.scrollCraftRevision = revBefore + 1;
    applied.sealedBookItemId = request.item_id();

    ClientRequestLedgerComp nextLedger = ledger;
    if (!client_request_ledger::Remember(nextLedger, request.client_request_id(),
                                         ClientRequestKind::kUnsealSkillBook, fingerprint, applied) ||
        !client_request_ledger::Validate(nextLedger).empty()) {
        fail(kServiceUnavailable);
        return;
    }

    const auto removeErr = BagService::RemoveItem(player, inventory, request.item_id());
    if (removeErr != kSuccess) {
        fail(removeErr);
        return;
    }

    *craft.add_skill_books() = newBook;
    craft.set_next_book_seq(bookId + 1);
    craft.set_scroll_craft_revision(revBefore + 1);
    ledger.Swap(&nextLedger);

    PlayerLifecycleSystem::RequestKeyProgressSave(player, "skill_book_unsealed");
    *response.mutable_unsealed_book() = newBook;
    FillStateSnapshot(player, *response.mutable_state());
}

void PlayerCraftSystem::SetProxyStall(entt::entity player, const SetCraftProxyStallRequest& request,
                                      SetCraftProxyStallResponse& response) {
    response.Clear();
    const auto fail = [&](uint32_t tip) {
        response.mutable_error_message()->set_id(tip);
        if (CheckPlayerReady(player) == kSuccess) {
            FillStateSnapshot(player, *response.mutable_state());
        }
    };
    if (const auto err = CheckPlayerReady(player); err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        return;
    }
    if (const auto busy = CheckWritable(player); busy != kSuccess) {
        fail(busy);
        return;
    }

    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
    if (request.master_showcase_tag() > equipcraft::kMaxMasterShowcaseTag) {
        fail(kInvalidParameter);
        return;
    }
    if (request.equipped_craft_title_id() != 0 &&
        !equipcraft::IsCraftTitleUnlocked(request.equipped_craft_title_id(), craft.forge_mastery_exp(),
                                          craft.scroll_mastery_exp(), craft.supreme_forged_count(),
                                          craft.rare_books_crafted_count(), craft.proxy_orders_completed())) {
        fail(kInvalidParameter);
        return;
    }

    const bool forgeMaster = equipcraft::MasteryTierForExp(craft.forge_mastery_exp()) >= equipcraft::kMasteryMaster;
    const bool scrollMaster = equipcraft::MasteryTierForExp(craft.scroll_mastery_exp()) >= equipcraft::kMasteryMaster;
    if (!request.open()) {
        craft.set_proxy_stall_open(false);
        if (forgeMaster || scrollMaster) {
            craft.set_master_showcase_tag(request.master_showcase_tag());
            craft.set_equipped_craft_title_id(request.equipped_craft_title_id());
            craft.set_team_free_proxy(request.team_free_proxy());
        }
        SyncPlayerProxyStall(player);
        PlayerLifecycleSystem::RequestKeyProgressSave(player, "craft_proxy_stall_closed");
        FillStateSnapshot(player, *response.mutable_state());
        return;
    }

    if (!forgeMaster && !scrollMaster) {
        fail(kSkillProxyStallRequiresMaster);
        return;
    }
    if (forgeMaster && !equipcraft::ValidProxyFee(request.proxy_forge_fee_gold())) {
        fail(kSkillProxyFeeInvalid);
        return;
    }
    if (!forgeMaster && request.proxy_forge_fee_gold() != 0 && !equipcraft::ValidProxyFee(request.proxy_forge_fee_gold())) {
        fail(kSkillProxyFeeInvalid);
        return;
    }
    if (scrollMaster && !equipcraft::ValidProxyFee(request.proxy_scroll_fee_gold())) {
        fail(kSkillProxyFeeInvalid);
        return;
    }
    if (!scrollMaster && request.proxy_scroll_fee_gold() != 0 && !equipcraft::ValidProxyFee(request.proxy_scroll_fee_gold())) {
        fail(kSkillProxyFeeInvalid);
        return;
    }

    craft.set_proxy_stall_open(true);
    craft.set_proxy_forge_fee_gold(forgeMaster ? request.proxy_forge_fee_gold() : 0u);
    craft.set_proxy_scroll_fee_gold(scrollMaster ? request.proxy_scroll_fee_gold() : 0u);
    craft.set_master_showcase_tag(request.master_showcase_tag());
    craft.set_equipped_craft_title_id(request.equipped_craft_title_id());
    craft.set_team_free_proxy(request.team_free_proxy());
    SyncPlayerProxyStall(player);
    PlayerLifecycleSystem::RequestKeyProgressSave(player, "craft_proxy_stall_opened");
    FillStateSnapshot(player, *response.mutable_state());
}

void PlayerCraftSystem::ListProxyStalls(entt::entity player, ListCraftProxyStallsResponse& response) {
    response.Clear();
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    std::map<uint64_t, CraftProxyStallInfo> merged = tlsProxyStallDirectory;
    for (const auto& [pid, entity] : tlsEcs.playerList) {
        if (pid == 0 || !tlsEcs.actorRegistry.valid(entity)) continue;
        if (!PlayerLifecycleSystem::IsPlayerMutable(entity)) {
            merged.erase(pid);
            continue;
        }
        CraftProxyStallInfo live;
        if (BuildLocalStallSnapshot(entity, pid, live)) {
            merged[pid] = std::move(live);
        } else {
            merged.erase(pid);
        }
    }
    std::vector<CraftProxyStallInfo> rows;
    rows.reserve(merged.size());
    for (auto& [pid, stall] : merged) {
        if (!ValidSharedStall(stall)) continue;
        if (const auto pit = tlsPendingProxyReputation.find(pid); pit != tlsPendingProxyReputation.end()) {
            stall.set_proxy_orders_completed(SaturatingAddU32(stall.proxy_orders_completed(), pit->second.orders));
            stall.set_supreme_forged_count(SaturatingAddU32(stall.supreme_forged_count(), pit->second.supreme));
            stall.set_rare_books_crafted_count(SaturatingAddU32(stall.rare_books_crafted_count(), pit->second.rare));
        }
        if (const auto hit = tlsHotProxyCounters.find(pid); hit != tlsHotProxyCounters.end()) {
            stall.set_recent_24h_orders(hit->second.orders24h);
            stall.set_recent_24h_supreme(hit->second.supreme24h);
        } else {
            stall.set_recent_24h_orders(0u);
            stall.set_recent_24h_supreme(0u);
        }
        stall.set_hot_rank(0u);
        // 「你可以免费」同样只认为这条请求现读的名单;读不到组队权威时一律不标,与下单时的定价一致。
        stall.set_viewer_gets_free_proxy(stall.team_free_proxy() && TeamRosterForRequest::IsTeammate(player, pid));
        rows.push_back(std::move(stall));
    }

    // 评选全区西市「极品热榜」Top 3（热榜分 = 近 24h 极品*3 + 近 24h 单数，再按累计极品与口碑稳定破平局）。
    std::vector<std::size_t> rankIdx;
    rankIdx.reserve(rows.size());
    for (std::size_t i = 0; i < rows.size(); ++i) {
        const auto& s = rows[i];
        if (s.recent_24h_orders() > 0 || s.proxy_orders_completed() > 0 || s.supreme_forged_count() > 0) {
            rankIdx.push_back(i);
        }
    }
    std::sort(rankIdx.begin(), rankIdx.end(), [&](std::size_t a, std::size_t b) {
        const auto& sa = rows[a];
        const auto& sb = rows[b];
        const uint64_t scoreA = equipcraft::HotRankScore(sa.recent_24h_orders(), sa.recent_24h_supreme());
        const uint64_t scoreB = equipcraft::HotRankScore(sb.recent_24h_orders(), sb.recent_24h_supreme());
        if (scoreA != scoreB) return scoreA > scoreB;
        if (sa.recent_24h_supreme() != sb.recent_24h_supreme()) return sa.recent_24h_supreme() > sb.recent_24h_supreme();
        if (sa.supreme_forged_count() != sb.supreme_forged_count()) return sa.supreme_forged_count() > sb.supreme_forged_count();
        if (sa.proxy_orders_completed() != sb.proxy_orders_completed()) return sa.proxy_orders_completed() > sb.proxy_orders_completed();
        return sa.master_player_id() < sb.master_player_id();
    });
    for (std::size_t r = 0; r < rankIdx.size() && r < equipcraft::kHotRankTopLimit; ++r) {
        rows[rankIdx[r]].set_hot_rank(static_cast<uint32_t>(r + 1u));
    }
    for (auto& stall : rows) {
        *response.add_stalls() = std::move(stall);
    }
}

void PlayerCraftSystem::AckProxyDigest(entt::entity player, const AckCraftProxyDigestRequest&,
                                       AckCraftProxyDigestResponse& response) {
    response.Clear();
    const auto fail = [&](uint32_t tip) {
        response.mutable_error_message()->set_id(tip);
        if (CheckPlayerReady(player) == kSuccess) {
            FillStateSnapshot(player, *response.mutable_state());
        }
    };
    if (const auto err = CheckPlayerReady(player); err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        return;
    }
    if (const auto busy = CheckWritable(player); busy != kSuccess) {
        fail(busy);
        return;
    }
    DrainPendingProxyReputation(player);
    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
    const bool hadDigest = craft.unread_proxy_digest_orders() > 0 ||
        craft.unread_proxy_digest_supreme() > 0 ||
        craft.unread_proxy_digest_rare() > 0 ||
        craft.unread_proxy_digest_net_gold() > 0 ||
        !craft.unread_proxy_digest_last_buyer().empty() ||
        craft.unread_proxy_digest_new_titles_mask() != 0;
    if (hadDigest) {
        craft.set_unread_proxy_digest_orders(0u);
        craft.set_unread_proxy_digest_supreme(0u);
        craft.set_unread_proxy_digest_rare(0u);
        craft.set_unread_proxy_digest_net_gold(0u);
        craft.clear_unread_proxy_digest_last_buyer();
        craft.set_unread_proxy_digest_new_titles_mask(0u);
        PlayerLifecycleSystem::RequestKeyProgressSave(player, "craft_proxy_digest_acked");
    }
    FillStateSnapshot(player, *response.mutable_state());
}

std::string PlayerCraftSystem::ProxyStallDirectoryKey(uint32_t zoneId) {
    return "craft_proxy_stall:" + redis_slot::ZoneControlTag(redis_slot::ControlFamily::kSceneControl, zoneId);
}

std::string PlayerCraftSystem::ProxyReputationLedgerKey(uint32_t zoneId) {
    return "craft_proxy_reputation:" + redis_slot::ZoneControlTag(redis_slot::ControlFamily::kSceneControl, zoneId);
}

std::string PlayerCraftSystem::ProxyHotBucketKey(uint32_t zoneId, uint64_t hourIndex) {
    return "craft_proxy_hot:" + redis_slot::ZoneControlTag(redis_slot::ControlFamily::kSceneControl, zoneId) + ":" +
        std::to_string(hourIndex);
}

std::vector<std::string> PlayerCraftSystem::ProxyHotWindowBucketKeys(uint32_t zoneId, uint64_t newestHour) {
    std::vector<std::string> keys;
    keys.reserve(kProxyHotWindowHours);
    for (uint64_t back = 0; back < kProxyHotWindowHours && back <= newestHour; ++back) {
        keys.push_back(ProxyHotBucketKey(zoneId, newestHour - back));
    }
    return keys;
}

void PlayerCraftSystem::RefreshProxyHotRanking(uint64_t newestHour) {
    // 应答回到 loop 后整体覆盖镜像(两次刷新之间写穿的增量由这次的桶和接替);结果未知保留旧镜像。
    Ledger().readHot(LocalMarketZone(), newestHour, [](std::optional<ProxyHotTotals> totals) {
        if (!totals.has_value()) return;
        std::map<uint64_t, HotProxyCounters> hot;
        for (const auto& [masterId, counts] : *totals) {
            if (counts.first == 0 && counts.second == 0) continue;
            hot[masterId] = HotProxyCounters{counts.first, counts.second};
        }
        tlsHotProxyCounters = std::move(hot);
    });
}

void PlayerCraftSystem::StartProxyStallDirectory(muduo::net::EventLoop* loop) {
    if (loop == nullptr) {
        LOG_ERROR << "[CraftProxyDir] StartProxyStallDirectory: loop is null";
        return;
    }
    if (gProxyDirectoryTimerActive && gProxyDirectoryLoop != nullptr) {
        gProxyDirectoryLoop->cancel(gProxyDirectoryTimerId);
        gProxyDirectoryTimerActive = false;
    }
    gProxyDirectoryLoop = loop;
    gProxyDirectoryTimerId = loop->runEvery(kProxyDirectoryRefreshIntervalSec, [] { RequestProxyDirectoryRefresh(); });
    gProxyDirectoryTimerActive = true;
    RequestProxyDirectoryRefresh();
    LOG_INFO << "[CraftProxyDir] Proxy stall directory refresh started, interval=" << kProxyDirectoryRefreshIntervalSec
             << "s";
}

void PlayerCraftSystem::StopProxyStallDirectory() {
    if (!gProxyDirectoryTimerActive || gProxyDirectoryLoop == nullptr) return;
    gProxyDirectoryLoop->cancel(gProxyDirectoryTimerId);
    gProxyDirectoryTimerActive = false;
    LOG_INFO << "[CraftProxyDir] Proxy stall directory refresh stopped";
}

void PlayerCraftSystem::RecordProxyOrderReputation(uint64_t masterPlayerId, uint32_t supremeDelta, uint32_t rareDelta,
                                                   uint64_t netGoldEarned, const std::string& buyerName) {
    if (masterPlayerId == 0) return;
    const entt::entity localMaster = tlsEcs.GetPlayer(masterPlayerId);
    // 记到他归属区的台账与热榜。两个镜像只装本区的:来做客的宗师在这里成交,不进本区的热榜。
    const uint32_t zoneId = MarketZoneOf(localMaster);
    const bool mirroredHere = zoneId == LocalMarketZone();
    if (mirroredHere) {
        // 本节点镜像先加上,下一次整表刷新以 Redis 上近 24 个小时桶的和为准(过窗的单数在那时退出)。
        auto& hot = tlsHotProxyCounters[masterPlayerId];
        hot.orders24h = SaturatingAddU32(hot.orders24h, 1u);
        hot.supreme24h = SaturatingAddU32(hot.supreme24h, supremeDelta);
    }
    Ledger().addHot(zoneId, masterPlayerId, TimeSystem::NowSecondsUTC() / kSecondsPerHour, 1u, supremeDelta);

    if (tlsEcs.actorRegistry.valid(localMaster) && PlayerLifecycleSystem::IsPlayerMutable(localMaster)) {
        if (auto* masterCraft = tlsEcs.actorRegistry.try_get<PlayerCraftComp>(localMaster);
            masterCraft != nullptr) {
            ApplyReputationToCraftComp(*masterCraft, 1u, supremeDelta, rareDelta, netGoldEarned, buyerName);
            SyncPlayerProxyStall(localMaster);
            PlayerLifecycleSystem::RequestKeyProgressSave(localMaster, "craft_proxy_reputation_updated");
            return;
        }
    }

    // 宗师离线或在跨节点：写入共享待回账台账（本地镜像 + Redis HINCRBY 原子累加）。
    if (mirroredHere) {
        auto& pending = tlsPendingProxyReputation[masterPlayerId];
        pending.orders = SaturatingAddU32(pending.orders, 1u);
        pending.supreme = SaturatingAddU32(pending.supreme, supremeDelta);
        pending.rare = SaturatingAddU32(pending.rare, rareDelta);
        pending.netGold = SaturatingAddU64(pending.netGold, netGoldEarned);
        if (!buyerName.empty()) pending.lastBuyer = buyerName;
    }
    AddToReputationLedger(zoneId, masterPlayerId,
                          {.orders = 1u, .supreme = supremeDelta, .rare = rareDelta, .netGold = netGoldEarned,
                           .lastBuyer = buyerName});
}

bool PlayerCraftSystem::DrainPendingProxyReputation(entt::entity player) {
    if (!tlsEcs.actorRegistry.valid(player) || !PlayerLifecycleSystem::IsPlayerMutable(player)) return false;
    const uint64_t pid = tlsEcs.GetPlayerId(player);
    if (pid == 0 || tlsProxyReputationTakesInFlight.count(pid) > 0) return false;
    if (tlsEcs.actorRegistry.try_get<PlayerCraftComp>(player) == nullptr) return false;
    const auto it = tlsPendingProxyReputation.find(pid);
    if (it == tlsPendingProxyReputation.end()) return false;
    const PendingProxyReputation& hint = it->second;
    if (hint.orders == 0 && hint.supreme == 0 && hint.rare == 0 && hint.netGold == 0) {
        tlsPendingProxyReputation.erase(it);
        return false;
    }

    // 镜像只说明「可能有待回账」:它可能过时(别的节点已回过账,或在途的整表刷新带回了回账前的值),照它的数额入账
    // 会把同一批口碑记两次(r2-craft#4)。数额以原子取走的为准,入账与「还回去」都在应答里做。
    // 镜像是本区台账的,所以取的也是本区的。做客的宗师不在镜像里,他的口碑在归属区的台账里等他回家再取。
    const uint32_t zoneId = LocalMarketZone();
    tlsProxyReputationTakesInFlight.insert(pid);
    const bool sent = Ledger().take(zoneId, pid, [zoneId, pid](std::optional<TakenProxyReputation> taken) {
        ApplyTakenProxyReputation(zoneId, pid, taken);
        tlsProxyReputationTakesInFlight.erase(pid);
    });
    if (!sent) {
        tlsProxyReputationTakesInFlight.erase(pid);
        return false;
    }
    return true;
}

void PlayerCraftSystem::SyncPlayerProxyStall(entt::entity player) {
    if (!tlsEcs.actorRegistry.valid(player)) return;
    const uint64_t pid = tlsEcs.GetPlayerId(player);
    if (pid == 0) return;
    DrainPendingProxyReputation(player);
    CraftProxyStallInfo snapshot;
    if (BuildLocalStallSnapshot(player, pid, snapshot)) {
        PublishLiveStall(player, pid, snapshot);
        return;
    }
    if (tlsProxyStallDirectory.erase(pid) > 0) {
        RemoveStallFromRedis(MarketZoneOf(player), pid);
    } else if (const auto* craft = tlsEcs.actorRegistry.try_get<PlayerCraftComp>(player);
               craft != nullptr && !craft->proxy_stall_open()) {
        RemoveStallFromRedis(MarketZoneOf(player), pid);
    }
}

void PlayerCraftSystem::OnPlayerLoaded(entt::entity player) {
    const auto* craft = tlsEcs.actorRegistry.try_get<PlayerCraftComp>(player);
    if (craft != nullptr && craft->proxy_stall_open()) SyncPlayerProxyStall(player);
}

bool PlayerCraftSystem::ResolveSharedProxyStall(uint64_t buyerPlayerId, uint64_t masterPlayerId,
                                                bool requireForge, bool requireScroll,
                                                CraftProxyStallInfo& out) {
    out.Clear();
    if (masterPlayerId == 0 || masterPlayerId == buyerPlayerId) return false;
    const entt::entity localMaster = tlsEcs.GetPlayer(masterPlayerId);
    if (tlsEcs.actorRegistry.valid(localMaster)) {
        // 不动目录缓存:列表对本节点的宗师本来就只看实体。
        if (!PlayerLifecycleSystem::IsPlayerMutable(localMaster) ||
            !BuildLocalStallSnapshot(localMaster, masterPlayerId, out)) {
            return false;
        }
    } else {
        // 宗师不在本节点:只认入口为这条请求现读的目录条目(proxy_stall_for_request.h),不认 5 秒一刷的缓存。
        // 缓存里的条款可能是宗师几秒前已经改掉的;按它成交,就是替他按旧价、旧的免费开关、已经收掉的摊位接单。
        // 读到的结果顺带写回缓存:买家被拒之后刷新列表,看到的就是刚读到的那一份。
        switch (ProxyStallForRequest::Lookup(masterPlayerId, out)) {
        case ProxyStallForRequest::Reading::kStall:
            if (!ValidSharedStall(out)) return false; // 生产的读出口已经校验过;这里守住「不合法的摊位不成交」
            tlsProxyStallDirectory[masterPlayerId] = out;
            break;
        case ProxyStallForRequest::Reading::kNoStall:
            tlsProxyStallDirectory.erase(masterPlayerId);
            return false;
        case ProxyStallForRequest::Reading::kNotRead:
            return false;
        }
    }
    if (requireForge && (out.forge_mastery_tier() < equipcraft::kMasteryMaster ||
                         !equipcraft::ValidProxyFee(out.proxy_forge_fee_gold()))) {
        out.Clear();
        return false;
    }
    if (requireScroll && (out.scroll_mastery_tier() < equipcraft::kMasteryMaster ||
                          !equipcraft::ValidProxyFee(out.proxy_scroll_fee_gold()))) {
        out.Clear();
        return false;
    }
    return true;
}

void PlayerCraftSystem::SetPersistForTest(PersistFn fn) {
    gCraftPersistFn = fn == nullptr ? &PlayerLifecycleSystem::SavePlayerForAssetCommit : fn;
}

void PlayerCraftSystem::UpsertProxyStallForTest(const CraftProxyStallInfo& stall) {
    if (ValidSharedStall(stall)) {
        CraftProxyStallInfo clean = stall;
        clean.set_viewer_gets_free_proxy(false);
        tlsProxyStallDirectory[clean.master_player_id()] = std::move(clean);
    }
}

void PlayerCraftSystem::RemoveProxyStallForTest(uint64_t masterPlayerId) {
    tlsProxyStallDirectory.erase(masterPlayerId);
    tlsPendingProxyReputation.erase(masterPlayerId);
    tlsHotProxyCounters.erase(masterPlayerId);
    tlsProxyReputationTakesInFlight.erase(masterPlayerId);
}

void PlayerCraftSystem::ReadProxyStallForRequest(uint64_t masterPlayerId, ProxyStallReadDone done) {
    const uint64_t token = ++tlsStallReadToken;
    tlsPendingStallReads.emplace(token, PendingStallRead{masterPlayerId, std::move(done)});
    // 买家是照本区的摊位列表点的,读的就是本区的目录。
    const bool sent = StallDirectoryReader()(
        LocalMarketZone(), masterPlayerId, [token](bool answered, std::optional<CraftProxyStallInfo> stall) {
            AnswerStallRead(token, answered, std::move(stall), "no_answer");
        });
    if (!sent) {
        AnswerStallRead(token, false, std::nullopt, "not_sent");
        return;
    }
    // 读出口可能当场作答(单测的内存实现):记录已经摘掉,不用挂期限。
    if (tlsPendingStallReads.find(token) == tlsPendingStallReads.end()) return;
    // 没有 loop 的线程(不起事件循环的单测)挂不了期限:读出口的应答就是全部。scene loop 线程一定有。
    auto* loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
    if (loop == nullptr) return;
    loop->runAfter(std::chrono::duration<double>(kProxyStallReadForRequestDeadline).count(), [token] {
        AnswerStallRead(token, false, std::nullopt, "deadline");
    });
}

void PlayerCraftSystem::SetProxyStallDirectoryReaderForTest(ProxyStallDirectoryReader reader) {
    StallDirectoryReader() = reader ? std::move(reader) : ProxyStallDirectoryReader(&RedisReadProxyStall);
    tlsPendingStallReads.clear();
}

void PlayerCraftSystem::SetProxyStallDirectoryWriterForTest(ProxyStallDirectoryWriter writer) {
    StallDirectoryWriter() = writer ? std::move(writer) : ProxyStallDirectoryWriter(&RedisWriteProxyStall);
    tlsUnconfirmedStallPublishes.clear();
    tlsUnconfirmedStallPublishRounds = 0;
}

void PlayerCraftSystem::ApplyProxyStallDirectoryReadForTest(const std::vector<CraftProxyStallInfo>& stalls) {
    std::map<uint64_t, CraftProxyStallInfo> directory;
    for (const auto& stall : stalls) directory[stall.master_player_id()] = stall;
    ApplyProxyDirectoryRead(std::move(directory));
}

void PlayerCraftSystem::ResendUnconfirmedProxyStallPublishesForTest() {
    ResendUnconfirmedStallPublishes();
}

void PlayerCraftSystem::ReconcileVisitingProxyStallsForTest() {
    ReconcileVisitingStalls();
}

bool PlayerCraftSystem::SetMergedZonesForTest(const std::map<uint32_t, uint32_t>& mergedInto) {
    return InstallMergedZones(mergedInto);
}

void PlayerCraftSystem::FoldSourceZoneForTest(uint32_t sourceZoneId, const std::vector<CraftProxyStallInfo>& stalls,
                                              const std::vector<uint64_t>& mastersWithPendingReputation) {
    std::map<uint64_t, CraftProxyStallInfo> directory;
    for (const auto& stall : stalls) directory[stall.master_player_id()] = stall;
    FoldStallsIntoFinalZone(sourceZoneId, directory);
    FoldReputationIntoFinalZone(sourceZoneId, mastersWithPendingReputation);
}

void PlayerCraftSystem::ClearProxyStallDirectoryForTest() {
    tlsMergedZones = MergedZones{};
    tlsProxyStallDirectory.clear();
    tlsUnconfirmedStallPublishes.clear();
    tlsUnconfirmedStallPublishRounds = 0;
    tlsPendingProxyReputation.clear();
    tlsHotProxyCounters.clear();
    tlsProxyReputationTakesInFlight.clear();
}

void PlayerCraftSystem::SetProxyReputationLedgerForTest(ProxyReputationLedger ledger) {
    Ledger() = WithDefaultLedger(std::move(ledger));
}

void PlayerCraftSystem::ClaimScrollCollectionMilestone(entt::entity player,
                                                       const ClaimScrollCollectionMilestoneRequest& request,
                                                       ClaimScrollCollectionMilestoneResponse& response) {
    response.Clear();
    response.set_client_request_id(request.client_request_id());
    const auto fail = [&](uint32_t tip) {
        response.mutable_error_message()->set_id(tip);
        if (CheckPlayerReady(player) == kSuccess) {
            FillStateSnapshot(player, *response.mutable_state());
        }
    };
    if (const auto err = CheckPlayerReady(player); err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        return;
    }
    if (request.client_request_id() == 0 || request.scroll_id() == 0 ||
        (request.milestone_tier() != equipcraft::kScrollMilestoneHalfTier &&
         request.milestone_tier() != equipcraft::kScrollMilestoneFullTier)) {
        fail(kInvalidParameter);
        return;
    }

    const auto fingerprint = ClientRequestFingerprint(request);
    ClientRequestResult first;
    const auto verdict = client_request_dedup::Check(player, request.client_request_id(),
                                                     ClientRequestKind::kClaimScrollMilestone, fingerprint, first);
    if (verdict == ClientRequestVerdict::kReplay) {
        response.set_replayed(true);
        response.set_rewarded_fragments(first.scrollBonusFragments);
        FillStateSnapshot(player, *response.mutable_state());
        return;
    }
    if (verdict == ClientRequestVerdict::kMismatch) {
        fail(kInvalidParameter);
        return;
    }
    if (verdict != ClientRequestVerdict::kNew) {
        fail(kServiceUnavailable);
        return;
    }
    if (const auto busy = CheckWritable(player); busy != kSuccess) {
        fail(busy);
        return;
    }

    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
    auto& ledger = tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player);
    if (craft.scroll_craft_revision() == std::numeric_limits<uint64_t>::max() ||
        ledger.next_seq() == std::numeric_limits<uint64_t>::max()) {
        fail(kServiceUnavailable);
        return;
    }
    if (request.expected_revision() != craft.scroll_craft_revision()) {
        fail(kSkillCraftRevisionChanged);
        return;
    }

    const auto* scroll = ScrollRow(request.scroll_id());
    if (scroll == nullptr || scroll->enabled() == 0) {
        fail(kSkillScrollInvalid);
        return;
    }
    const auto scrollSkills = CollectScrollSkillIds(request.scroll_id());
    if (scrollSkills.empty()) {
        fail(kSkillScrollInvalid);
        return;
    }
    std::set<uint32_t> unlocked(craft.book_unlocked_skill_ids().begin(), craft.book_unlocked_skill_ids().end());
    uint32_t unlockedInScroll = 0;
    for (const auto sid : scrollSkills) {
        if (unlocked.count(sid) != 0) ++unlockedInScroll;
    }
    const uint32_t required = request.milestone_tier() == equipcraft::kScrollMilestoneHalfTier
        ? equipcraft::ScrollHalfThreshold(static_cast<uint32_t>(scrollSkills.size()))
        : static_cast<uint32_t>(scrollSkills.size());
    if (unlockedInScroll < required) {
        fail(kInvalidParameter);
        return;
    }
    const uint32_t bitIdx = equipcraft::ScrollMilestoneBitIndex(request.scroll_id(), request.milestone_tier());
    if (equipcraft::HasBit(craft.claimed_scroll_milestone_bits(), bitIdx)) {
        fail(kInvalidParameter);
        return;
    }

    const uint32_t rewardCount = equipcraft::ScrollMilestoneRewardFragments(request.milestone_tier());
    const uint32_t fragItemId = scroll->fragment_item_id() != 0
        ? scroll->fragment_item_id() : equipcraft::kScrollFragmentConfigId;
    if (!ValidStackableMaterial(fragItemId, rewardCount)) {
        fail(kInvalidTableData);
        return;
    }
    if (const auto spaceErr = BagService::CheckInventoryExchangeSpace(player, {}, {{fragItemId, rewardCount}}, false, true);
        spaceErr != kSuccess) {
        fail(spaceErr);
        return;
    }

    std::vector<InitItemParam> gained;
    InitItemParam param;
    param.itemPBComp.set_item_id(kInvalidGuid);
    param.itemPBComp.set_config_id(fragItemId);
    param.itemPBComp.set_size(rewardCount);
    param.itemPBComp.set_bound(true);
    gained.push_back(std::move(param));

    const auto ledgerBefore = ledger.SerializeAsString();
    const uint64_t revBefore = craft.scroll_craft_revision();
    std::vector<GuidVector> written;
    const auto exErr = BagService::ExchangeInventoryExact(
        player, {}, gained, {}, request.client_request_id(), "{\"operation\":\"claim_scroll_milestone\"}", written,
        [&](const std::vector<GuidVector>&) -> uint32_t {
            if (ledger.SerializeAsString() != ledgerBefore || craft.scroll_craft_revision() != revBefore ||
                CheckWritable(player) != kSuccess ||
                equipcraft::HasBit(craft.claimed_scroll_milestone_bits(), bitIdx)) {
                return kFeatureUnavailable;
            }
            ClientRequestResult applied;
            applied.scrollCraftRevision = revBefore + 1;
            applied.scrollBonusFragments = rewardCount;
            ClientRequestLedgerComp nextLedger = ledger;
            if (!client_request_ledger::Remember(nextLedger, request.client_request_id(),
                                                 ClientRequestKind::kClaimScrollMilestone, fingerprint, applied) ||
                !client_request_ledger::Validate(nextLedger).empty()) {
                return kServiceUnavailable;
            }
            equipcraft::SetBit(*craft.mutable_claimed_scroll_milestone_bits(), bitIdx);
            craft.set_scroll_craft_revision(revBefore + 1);
            ledger.Swap(&nextLedger);
            return kSuccess;
        });
    if (exErr != kSuccess) {
        fail(exErr);
        return;
    }

    PlayerLifecycleSystem::RequestKeyProgressSave(player, "scroll_milestone_claimed");
    response.set_rewarded_fragments(rewardCount);
    FillStateSnapshot(player, *response.mutable_state());
}

void PlayerCraftSystem::BatchDismantleSkillBooks(entt::entity player, const BatchDismantleSkillBooksRequest& request,
                                                 BatchDismantleSkillBooksResponse& response) {
    response.Clear();
    response.set_client_request_id(request.client_request_id());
    const auto fail = [&](uint32_t tip) {
        response.mutable_error_message()->set_id(tip);
        if (CheckPlayerReady(player) == kSuccess) {
            FillStateSnapshot(player, *response.mutable_state());
        }
    };
    if (const auto err = CheckPlayerReady(player); err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        return;
    }
    if (request.client_request_id() == 0 || request.book_ids_size() <= 0 ||
        static_cast<uint32_t>(request.book_ids_size()) > equipcraft::kMaxBatchDismantleCount) {
        fail(kInvalidParameter);
        return;
    }

    const auto fingerprint = ClientRequestFingerprint(request);
    ClientRequestResult first;
    const auto verdict = client_request_dedup::Check(player, request.client_request_id(),
                                                     ClientRequestKind::kBatchDismantleSkillBooks, fingerprint, first);
    if (verdict == ClientRequestVerdict::kReplay) {
        response.set_replayed(true);
        response.set_dismantled_count(first.craftedSkillTableId);
        response.set_refunded_fragments(first.scrollBonusFragments);
        FillStateSnapshot(player, *response.mutable_state());
        return;
    }
    if (verdict == ClientRequestVerdict::kMismatch) {
        fail(kInvalidParameter);
        return;
    }
    if (verdict != ClientRequestVerdict::kNew) {
        fail(kServiceUnavailable);
        return;
    }
    if (const auto busy = CheckWritable(player); busy != kSuccess) {
        fail(busy);
        return;
    }

    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(player);
    auto& ledger = tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player);
    if (craft.scroll_craft_revision() == std::numeric_limits<uint64_t>::max() ||
        ledger.next_seq() == std::numeric_limits<uint64_t>::max()) {
        fail(kServiceUnavailable);
        return;
    }
    if (request.expected_revision() != craft.scroll_craft_revision()) {
        fail(kSkillCraftRevisionChanged);
        return;
    }

    std::set<uint64_t> uniqueBookIds;
    std::map<uint32_t, uint32_t> refundByItem;
    uint32_t totalRefund = 0;
    for (const auto bookId : request.book_ids()) {
        if (bookId == 0 || !uniqueBookIds.insert(bookId).second) {
            fail(kInvalidParameter);
            return;
        }
        const int idx = FindBookIndex(craft, bookId);
        if (idx < 0) {
            fail(kSkillBookNotFound);
            return;
        }
        const auto& book = craft.skill_books(idx);
        if (book.rarity_tier() != 0) {
            fail(kSkillBookNotDismantlable);
            return;
        }
        const auto* scroll = ScrollRow(book.scroll_id());
        if (scroll == nullptr || scroll->dismantle_fragment_count() == 0 ||
            !ValidStackableMaterial(scroll->fragment_item_id(), scroll->dismantle_fragment_count())) {
            fail(kSkillBookNotDismantlable);
            return;
        }
        refundByItem[scroll->fragment_item_id()] += scroll->dismantle_fragment_count();
        totalRefund += scroll->dismantle_fragment_count();
    }

    ItemCountMap gainedCounts;
    std::vector<InitItemParam> gained;
    for (const auto& [itemId, count] : refundByItem) {
        gainedCounts[itemId] = count;
        InitItemParam param;
        param.itemPBComp.set_item_id(kInvalidGuid);
        param.itemPBComp.set_config_id(itemId);
        param.itemPBComp.set_size(count);
        param.itemPBComp.set_bound(true);
        gained.push_back(std::move(param));
    }
    if (const auto spaceErr = BagService::CheckInventoryExchangeSpace(player, {}, gainedCounts, false, true);
        spaceErr != kSuccess) {
        fail(spaceErr);
        return;
    }

    const auto ledgerBefore = ledger.SerializeAsString();
    const uint64_t revBefore = craft.scroll_craft_revision();
    const uint32_t dismantledCount = static_cast<uint32_t>(uniqueBookIds.size());
    std::vector<GuidVector> written;
    const auto exErr = BagService::ExchangeInventoryExact(
        player, {}, gained, {}, request.client_request_id(), "{\"operation\":\"batch_dismantle_skill_books\"}", written,
        [&](const std::vector<GuidVector>&) -> uint32_t {
            if (ledger.SerializeAsString() != ledgerBefore || craft.scroll_craft_revision() != revBefore ||
                CheckWritable(player) != kSuccess) {
                return kFeatureUnavailable;
            }
            for (const auto bookId : uniqueBookIds) {
                if (FindBookIndex(craft, bookId) < 0) return kSkillBookNotFound;
            }
            ClientRequestResult applied;
            applied.craftedSkillTableId = dismantledCount;
            applied.scrollCraftRevision = revBefore + 1;
            applied.scrollBonusFragments = totalRefund;
            ClientRequestLedgerComp nextLedger = ledger;
            if (!client_request_ledger::Remember(nextLedger, request.client_request_id(),
                                                 ClientRequestKind::kBatchDismantleSkillBooks, fingerprint, applied) ||
                !client_request_ledger::Validate(nextLedger).empty()) {
                return kServiceUnavailable;
            }
            for (const auto bookId : uniqueBookIds) {
                RemoveBookAt(craft, FindBookIndex(craft, bookId));
            }
            craft.set_scroll_craft_revision(revBefore + 1);
            ledger.Swap(&nextLedger);
            return kSuccess;
        });
    if (exErr != kSuccess) {
        fail(exErr);
        return;
    }

    PlayerLifecycleSystem::RequestKeyProgressSave(player, "skill_books_batch_dismantled");
    response.set_dismantled_count(dismantledCount);
    response.set_refunded_fragments(totalRefund);
    FillStateSnapshot(player, *response.mutable_state());
}
