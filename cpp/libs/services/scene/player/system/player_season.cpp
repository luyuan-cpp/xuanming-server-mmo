#include "player_season.h"

#include <algorithm>
#include <array>
#include <limits>
#include <optional>
#include <string>
#include <utility>
#include <vector>

#include <hiredis/hiredis.h>
#include <muduo/base/Logging.h>
#include <muduo/net/EventLoop.h>
#include <muduo/net/TimerId.h>

#include "battle/system/player_battle.h"
#include "core/utils/random/random.h"
#include "engine/core/time/system/time.h"
#include "engine/core/type_define/player_guid_comp.h"
#include "infra/storage/redis_cluster/redis_cluster_client.h"
#include "infra/storage/redis_cluster/redis_slot.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "localization/server_text_ids.h"
#include "player/system/client_request_ledger.h"
#include "player/system/player_attribute.h"
#include "player/system/player_equipment_material_reward.h"
#include "player/system/player_level_rules.h"
#include "player/system/player_lifecycle.h"
#include "player/system/player_mutability.h"
#include "player/system/player_skill.h"
#include "player/system/scheme_name_rules.h"
#include "player/system/utility_expand_rule.h"
#include "proto/battle/battle_data.pb.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/equipment_effects.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_season_comp.pb.h"
#include "proto/common/rollback/transaction_log.pb.h"
#include "proto/match/match_service.pb.h"
#include "proto/scene/player_season.pb.h"
#include "services/battle/constants/wuxing_expansion_rules.h"
#include "services/battle/system/season_rules.h"
#include "table/code/seasonrule_table.h"
#include "table/code/seasonseal_table.h"
#include "table/code/skill_table.h"
#include "table/proto/tip/attribute_error_tip.pb.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/rewarded_ad_error_tip.pb.h"
#include "table/proto/tip/season_error_tip.pb.h"
#include "thread_context/ecs_context.h"

namespace {

PlayerSeasonSystem::PersistFn gSeasonPersistFn = &PlayerLifecycleSystem::SavePlayerForAssetCommit;

constexpr std::size_t kMaxRealmLeaderboardSize = 20u;
constexpr uint32_t kRealmLeaderboardRedisCap = 200u;
constexpr uint32_t kRealmLeaderboardTtlSec = 14u * 24u * 3600u;
constexpr double kRealmLeaderboardRefreshIntervalSec = 15.0;
constexpr std::size_t kMaxBookmarkTextBytes = 48u;
constexpr int kMaxBookmarkSkills = 12;
constexpr int kMaxBookmarkSigils = 10;

// 五行幻境两张周榜（本人 / 公平）在本进程的一份。定时器每 15 秒整榜换新，面板直接读它、不等 Redis。
// 榜的真相是每名玩家存档里的本周最佳（WuxingTowerWeeklyBest），Redis 与这份缓存都是投影，丢了能补回来。
struct RealmLeaderboardCache {
    uint32_t weekKey = 0u;
    std::vector<WuxingTowerLeaderboardEntry> entries;
};
thread_local std::array<RealmLeaderboardCache, 2> tlsRealmLeaderboards; // [0]=本人, [1]=公平

muduo::net::EventLoop* gRealmLeaderboardLoop = nullptr;
muduo::net::TimerId gRealmLeaderboardTimerId;
bool gRealmLeaderboardTimerActive = false;

RealmLeaderboardCache& LeaderboardCacheOf(bool useFreePreset) {
    return tlsRealmLeaderboards[useFreePreset ? 1u : 0u];
}

// 同一周内成绩只升不降：旧分更高就不写（换场景前后两边的写入到达顺序可能反过来）。
// 分数一样照样写：改了名字、或上次条目没写进去，都靠这一下补上。
constexpr const char* kRealmLeaderboardWriteLua =
    "local oldScore = tonumber(redis.call('ZSCORE', KEYS[1], ARGV[2])) "
    "if oldScore and oldScore > tonumber(ARGV[1]) then return 0 end "
    "redis.call('ZADD', KEYS[1], ARGV[1], ARGV[2]) "
    "redis.call('HSET', KEYS[2], ARGV[2], ARGV[3]) "
    "local total = redis.call('ZCARD', KEYS[1]) "
    "local cap = tonumber(ARGV[4]) "
    "if total > cap then "
    "  local pruned = redis.call('ZRANGE', KEYS[1], 0, total - cap - 1) "
    "  if #pruned > 0 then "
    "    redis.call('ZREM', KEYS[1], unpack(pruned)) "
    "    redis.call('HDEL', KEYS[2], unpack(pruned)) "
    "  end "
    "end "
    "redis.call('EXPIRE', KEYS[1], tonumber(ARGV[5])) "
    "redis.call('EXPIRE', KEYS[2], tonumber(ARGV[5])) "
    "return 1";

constexpr char kEvalCommand[] = "EVAL";
constexpr char kRealmLeaderboardReadLua[] =
    "local ids = redis.call('ZREVRANGE', KEYS[1], 0, tonumber(ARGV[1]) - 1) "
    "local out = {} "
    "for i = 1, #ids do "
    "  local raw = redis.call('HGET', KEYS[2], ids[i]) "
    "  if raw then out[#out + 1] = raw end "
    "end "
    "return out";

void SortAndTrimLeaderboard(std::vector<WuxingTowerLeaderboardEntry>& entries) {
    std::sort(entries.begin(), entries.end(),
              [](const WuxingTowerLeaderboardEntry& lhs, const WuxingTowerLeaderboardEntry& rhs) {
                  const int64_t lhsScore = PlayerSeasonSystem::RealmLeaderboardScore(lhs);
                  const int64_t rhsScore = PlayerSeasonSystem::RealmLeaderboardScore(rhs);
                  return lhsScore != rhsScore ? lhsScore > rhsScore : lhs.player_id() < rhs.player_id();
              });
    if (entries.size() > kMaxRealmLeaderboardSize) {
        entries.resize(kMaxRealmLeaderboardSize);
    }
}

void PublishRealmLeaderboardEntryToRedis(uint32_t weekKey, const WuxingTowerLeaderboardEntry& entry) {
    if (!tlsControlRedis.connected()) {
        return;
    }
    const std::string zsetKey = PlayerSeasonSystem::RealmLeaderboardZsetKey(weekKey, entry.use_free_preset());
    const std::string metaKey = PlayerSeasonSystem::RealmLeaderboardMetaKey(weekKey, entry.use_free_preset());
    const std::string score = std::to_string(PlayerSeasonSystem::RealmLeaderboardScore(entry));
    const std::string member = std::to_string(entry.player_id());
    const std::string bytes = entry.SerializeAsString();
    const std::string cap = std::to_string(kRealmLeaderboardRedisCap);
    const std::string ttl = std::to_string(kRealmLeaderboardTtlSec);
    const uint64_t playerId = entry.player_id();
    const int ret = tlsControlRedis.command(
        [weekKey, playerId](hiredis::Hiredis*, redisReply* reply) {
            // 空应答（断连、重试预算耗尽）不记：玩家下次开面板会照存档补发。Redis 明确拒绝才记，那是键或脚本写错了。
            if (reply != nullptr && reply->type == REDIS_REPLY_ERROR) {
                LOG_ERROR << "[WuxingRealmLB] metric=wuxing_realm_leaderboard_write_rejected week=" << weekKey
                          << " player_id=" << playerId << " err=" << (reply->str != nullptr ? reply->str : "");
            }
        },
        "EVAL %s 2 %s %s %s %s %b %s %s",
        kRealmLeaderboardWriteLua, zsetKey.c_str(), metaKey.c_str(),
        score.c_str(), member.c_str(), bytes.data(), bytes.size(), cap.c_str(), ttl.c_str());
    if (ret != REDIS_OK) {
        LOG_ERROR << "[WuxingRealmLB] metric=wuxing_realm_leaderboard_write_not_sent week=" << weekKey
                  << " player_id=" << playerId << " ret=" << ret;
    }
}

PlayerSeasonSystem::RealmLeaderboardPublishFn gRealmLeaderboardPublishFn = &PublishRealmLeaderboardEntryToRedis;

// 发布一条成绩：先换进本进程的榜（本人马上看得到），再发到控制集群（别的进程最迟 15 秒后看到）。
void PublishRealmLeaderboardEntry(uint32_t weekKey, const WuxingTowerLeaderboardEntry& entry) {
    auto& cache = LeaderboardCacheOf(entry.use_free_preset());
    if (cache.weekKey != weekKey) {
        cache.weekKey = weekKey;
        cache.entries.clear();
    }
    const auto shown = std::find_if(cache.entries.begin(), cache.entries.end(),
                                    [&entry](const auto& item) { return item.player_id() == entry.player_id(); });
    if (shown == cache.entries.end()) {
        cache.entries.push_back(entry);
    } else if (PlayerSeasonSystem::RealmLeaderboardScore(*shown) <= PlayerSeasonSystem::RealmLeaderboardScore(entry)) {
        *shown = entry;
    }
    SortAndTrimLeaderboard(cache.entries);
    gRealmLeaderboardPublishFn(weekKey, entry);
}

// 按存档里的本周最佳拼出这名玩家在一张周榜上的条目；本周还没有成绩时返回空。
std::optional<WuxingTowerLeaderboardEntry> BuildRealmLeaderboardEntry(entt::entity player,
                                                                      const WuxingTowerCompState& tower,
                                                                      uint32_t weekKey, bool useFreePreset) {
    const auto& best = useFreePreset ? tower.weekly_best_preset() : tower.weekly_best_self();
    const auto* guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
    if (tower.week_key() != weekKey || best.floor() == 0u || guid == nullptr || guid->value == 0u) {
        return std::nullopt;
    }
    WuxingTowerLeaderboardEntry entry;
    entry.set_player_id(guid->value);
    if (const auto* profile = tlsEcs.actorRegistry.try_get<PlayerProfileComp>(player); profile != nullptr) {
        entry.set_player_name(profile->name());
    }
    entry.set_best_floor(best.floor());
    entry.set_best_rounds(best.total_rounds());
    entry.set_formation_id(best.formation_id());
    *entry.mutable_sigil_ids() = best.sigil_ids();
    entry.set_use_free_preset(useFreePreset);
    entry.set_resonance_element(turnbattle::wuxing::ComputeActiveResonanceElement(best.sigil_ids()));
    entry.set_achieved_ms(best.achieved_ms());
    return entry;
}

// 开面板时核对：按存档我该在前 20、榜上却没有我，或内容旧了（上次没写进 Redis、改了名字），就再发一次。
void RepublishStaleRealmLeaderboardEntry(entt::entity player, const WuxingTowerCompState& tower,
                                         uint32_t weekKey, bool useFreePreset) {
    const auto entry = BuildRealmLeaderboardEntry(player, tower, weekKey, useFreePreset);
    if (!entry.has_value()) {
        return;
    }
    const auto& cache = LeaderboardCacheOf(useFreePreset);
    if (cache.weekKey == weekKey) {
        const int64_t myScore = PlayerSeasonSystem::RealmLeaderboardScore(*entry);
        const auto shown = std::find_if(cache.entries.begin(), cache.entries.end(),
                                        [&entry](const auto& item) { return item.player_id() == entry->player_id(); });
        const bool upToDate = shown != cache.entries.end()
            ? PlayerSeasonSystem::RealmLeaderboardScore(*shown) > myScore ||
                  shown->SerializeAsString() == entry->SerializeAsString()
            : cache.entries.size() >= kMaxRealmLeaderboardSize &&
                  PlayerSeasonSystem::RealmLeaderboardScore(cache.entries.back()) > myScore;
        if (upToDate) {
            return;
        }
    }
    PublishRealmLeaderboardEntry(weekKey, *entry);
}

// 把一张周榜的前 20 名整榜读回来。没读成就留着旧榜，下一拍再读。
// 必须声明只读（SideEffects::kNone，只有 commandArgv 能声明；它的 C 接口要指针数组，只在本函数内用）：
// 按「可能写」记账的话，这种 15 秒一次的读只要有一次在途时断线，进程的维护排空就再也等不到头。
void RequestRealmLeaderboard(uint32_t weekKey, bool useFreePreset) {
    const std::string zsetKey = PlayerSeasonSystem::RealmLeaderboardZsetKey(weekKey, useFreePreset);
    const std::string metaKey = PlayerSeasonSystem::RealmLeaderboardMetaKey(weekKey, useFreePreset);
    const std::string limit = std::to_string(kMaxRealmLeaderboardSize);
    std::array<const char*, 6> argv{kEvalCommand, kRealmLeaderboardReadLua, "2",
                                    zsetKey.c_str(), metaKey.c_str(), limit.c_str()};
    const std::array<std::size_t, 6> argvLen{sizeof(kEvalCommand) - 1, sizeof(kRealmLeaderboardReadLua) - 1, 1u,
                                             zsetKey.size(), metaKey.size(), limit.size()};
    const int ret = tlsControlRedis.commandArgv(
        [weekKey, useFreePreset](hiredis::Hiredis*, redisReply* reply) {
            if (reply == nullptr) {
                return;
            }
            if (reply->type != REDIS_REPLY_ARRAY) {
                LOG_ERROR << "[WuxingRealmLB] metric=wuxing_realm_leaderboard_read_rejected week=" << weekKey
                          << " preset=" << useFreePreset << " reply_type=" << reply->type
                          << " err=" << (reply->str != nullptr ? reply->str : "");
                return;
            }
            std::vector<WuxingTowerLeaderboardEntry> refreshed;
            refreshed.reserve(reply->elements);
            for (std::size_t i = 0; i < reply->elements; ++i) {
                const redisReply* item = reply->element[i];
                if (item == nullptr || item->type != REDIS_REPLY_STRING || item->str == nullptr ||
                    item->len > static_cast<std::size_t>(std::numeric_limits<int>::max())) {
                    continue;
                }
                WuxingTowerLeaderboardEntry parsed;
                if (parsed.ParseFromArray(item->str, static_cast<int>(item->len)) && parsed.player_id() != 0u) {
                    refreshed.emplace_back(std::move(parsed));
                }
            }
            SortAndTrimLeaderboard(refreshed);
            auto& cache = LeaderboardCacheOf(useFreePreset);
            // 换周前发出的读，回来时新周的榜可能已经在用了。
            if (cache.weekKey > weekKey) {
                return;
            }
            cache.weekKey = weekKey;
            cache.entries = std::move(refreshed);
        },
        static_cast<int>(argv.size()), argv.data(), argvLen.data(), RedisClusterClient::SideEffects::kNone);
    if (ret != REDIS_OK) {
        LOG_ERROR << "[WuxingRealmLB] metric=wuxing_realm_leaderboard_read_not_sent week=" << weekKey
                  << " preset=" << useFreePreset << " ret=" << ret;
    }
}

void RefreshRealmLeaderboards() {
    if (!tlsControlRedis.connected()) {
        return;
    }
    const uint32_t weekKey = seasonrules::WeekIndexAt(TimeSystem::NowMillisecondsUTC());
    for (const bool useFreePreset : {false, true}) {
        RequestRealmLeaderboard(weekKey, useFreePreset);
    }
}

void RotateTowerWeeklyStatsIfNeeded(WuxingTowerCompState& tower, uint32_t currentWeekKey) {
    if (tower.week_key() != currentWeekKey) {
        tower.set_week_key(currentWeekKey);
        tower.set_weekly_cleared_mask(0u);
        tower.clear_weekly_best_self();
        tower.clear_weekly_best_preset();
    }
}

// 有没有一局能继续打的幻境。规则版本对不上的旧局不算：规则改版后在途局作废，由玩家重开。
bool HasPlayableRun(const WuxingTowerCompState& tower) {
    return tower.run_active() && tower.run_id() != 0u &&
           tower.realm_version() == turnbattle::wuxing::kRealmV2Version &&
           tower.current_floor() >= 1u && tower.current_floor() <= turnbattle::wuxing::kRealmV2MaxNodes;
}

// 本周最好成绩：关数更高，或同为全通而总回合更少才换；一样好时留先到的那次。
void RecordWeeklyBestIfBetter(WuxingTowerCompState& tower, uint32_t clearedFloor, uint32_t formationId, uint64_t nowMs) {
    auto& best = tower.use_free_preset() ? *tower.mutable_weekly_best_preset() : *tower.mutable_weekly_best_self();
    const bool fullClear = clearedFloor == turnbattle::wuxing::kRealmV2MaxNodes;
    const bool better = clearedFloor != best.floor()
        ? clearedFloor > best.floor()
        : fullClear && tower.run_total_rounds() < best.total_rounds();
    if (!better) {
        return;
    }
    best.set_floor(clearedFloor);
    best.set_total_rounds(fullClear ? tower.run_total_rounds() : 0u);
    best.set_achieved_ms(nowMs);
    best.set_formation_id(formationId);
    *best.mutable_sigil_ids() = tower.active_sigil_ids();
}

// 给当前这一关抽三选一。战斗胜利、奇遇「五行悟道」、休整「同源寻策」与看广告换一批都走这一个口径：
// 奇遇按普通战抽；休整按精英战保底，并偏向持有最多的五行；其余就按这一关的战斗类型。
// 已持有的不再出现；换一批时眼前这三枚也不再出现，所以一定换出三枚新的。
std::vector<uint32_t> RollOfferForCurrentNode(const WuxingTowerCompState& tower, uint32_t rerollCount) {
    std::vector<uint32_t> excluded(tower.active_sigil_ids().begin(), tower.active_sigil_ids().end());
    excluded.insert(excluded.end(), tower.pending_offer_sigil_ids().begin(), tower.pending_offer_sigil_ids().end());
    uint32_t rollKind = tower.current_node_kind();
    uint32_t preferredElement = turnbattle::wuxing::kElementNone;
    if (rollKind == turnbattle::wuxing::kRealmNodeEvent) {
        rollKind = turnbattle::wuxing::kRealmNodeNormal;
    } else if (rollKind == turnbattle::wuxing::kRealmNodeRest) {
        rollKind = turnbattle::wuxing::kRealmNodeElite;
        preferredElement = turnbattle::wuxing::DominantBoonElement(tower.active_sigil_ids());
    }
    return turnbattle::wuxing::RollRealmBoonOffer(tower.run_seed(), tower.current_floor(), rollKind, rerollCount,
                                                  excluded, preferredElement);
}

void AdvanceToNextNode(WuxingTowerCompState& tower) {
    const uint32_t nextFloor = std::min<uint32_t>(turnbattle::wuxing::kRealmV2MaxNodes, tower.current_floor() + 1u);
    tower.set_current_floor(nextFloor);
    tower.set_current_node_kind(turnbattle::wuxing::RealmNodeDefaultKind(nextFloor));
}

void FillTowerState(entt::entity player, uint64_t nowMs, WuxingTowerStateSnapshot& out) {
    out.Clear();
    const uint32_t weekKey = seasonrules::WeekIndexAt(nowMs);
    out.set_week_key(weekKey);
    out.set_realm_version(turnbattle::wuxing::kRealmV2Version);
    out.set_max_floors(turnbattle::wuxing::kRealmV2MaxNodes);

    uint32_t floor = 1u;
    uint32_t nodeKind = turnbattle::wuxing::kRealmNodeNormal;
    uint32_t runWeekKey = weekKey;
    if (tlsEcs.actorRegistry.valid(player)) {
        if (const auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
            seasonComp != nullptr && seasonComp->has_wuxing_tower()) {
            const auto& tower = seasonComp->wuxing_tower();
            out.set_best_rounds_self(tower.best_rounds_self());
            out.set_best_rounds_preset(tower.best_rounds_preset());
            out.set_revision(tower.revision());
            // 本周首通位图与周最佳严格按当前周键过滤，但进行中的在途轮次跨周绝不清空！
            if (tower.week_key() == weekKey) {
                out.set_weekly_cleared_mask(tower.weekly_cleared_mask());
                out.set_weekly_best_floor(tower.weekly_best_self().floor());
                out.set_weekly_best_rounds(tower.weekly_best_self().total_rounds());
                out.set_weekly_best_floor_preset(tower.weekly_best_preset().floor());
                out.set_weekly_best_rounds_preset(tower.weekly_best_preset().total_rounds());
            }
            if (HasPlayableRun(tower)) {
                floor = tower.current_floor();
                nodeKind = tower.current_node_kind();
                runWeekKey = tower.run_week_key();
                out.set_run_active(true);
                out.set_run_id(tower.run_id());
                out.set_run_week_key(runWeekKey);
                out.set_use_free_preset(tower.use_free_preset());
                out.set_character_preset_id(tower.character_preset_id());
                out.set_pet_preset_id(tower.pet_preset_id());
                out.set_current_node_kind(nodeKind);
                out.set_pending_event_kind(tower.pending_event_kind());
                out.set_route_choice_mask(tower.route_choice_mask());
                out.set_run_total_rounds(tower.run_total_rounds());
                *out.mutable_active_sigil_ids() = tower.active_sigil_ids();
                *out.mutable_pending_offer_sigil_ids() = tower.pending_offer_sigil_ids();
                out.set_active_resonance_element(
                    turnbattle::wuxing::ComputeActiveResonanceElement(tower.active_sigil_ids()));
                out.set_ad_reroll_used(tower.ad_reroll_used_run_id() == tower.run_id());
            }
        }
    }
    out.set_current_floor(floor);
    out.set_current_floor_dungeon_id(turnbattle::wuxing::RealmNodeDungeonId(floor, nodeKind));
    out.set_current_floor_leyline_element(turnbattle::wuxing::TowerFloorLeylineElement(runWeekKey, floor));

    for (const bool useFreePreset : {false, true}) {
        const auto& cache = LeaderboardCacheOf(useFreePreset);
        if (cache.weekKey != weekKey) {
            continue;
        }
        for (std::size_t i = 0; i < cache.entries.size(); ++i) {
            auto* dst = useFreePreset ? out.add_weekly_leaderboard_preset() : out.add_weekly_leaderboard();
            *dst = cache.entries[i];
            dst->set_rank(static_cast<uint32_t>(i + 1u));
        }
    }
}

std::string ClampUtf8Prefix(const std::string& raw, std::size_t maxBytes) {
    if (raw.size() <= maxBytes) {
        return raw;
    }
    std::size_t cut = maxBytes;
    while (cut > 0 && (static_cast<unsigned char>(raw[cut]) & 0xC0u) == 0x80u) {
        --cut;
    }
    return raw.substr(0, cut);
}

void CopyBookmarkToView(const SavedBattleBuildBookmark& src, SavedBattleBuildBookmarkView& dst) {
    dst.set_bookmark_id(src.bookmark_id());
    dst.set_title(src.title());
    dst.set_source_battle_id(src.source_battle_id());
    dst.set_source_player_id(src.source_player_id());
    dst.set_source_player_name(src.source_player_name());
    dst.set_class_id(src.class_id());
    dst.set_formation_id(src.formation_id());
    dst.set_season_seal_id(src.season_seal_id());
    dst.set_active_pet_table_id(src.active_pet_table_id());
    dst.set_active_pet_name(src.active_pet_name());
    dst.clear_skill_table_ids();
    for (const uint32_t id : src.skill_table_ids()) {
        dst.add_skill_table_ids(id);
    }
    dst.clear_wuxing_sigil_ids();
    for (const uint32_t id : src.wuxing_sigil_ids()) {
        dst.add_wuxing_sigil_ids(id);
    }
    dst.set_saved_at_ms(src.saved_at_ms());
    dst.set_pin_replay(src.pin_replay());
    dst.set_wuxing_element(src.wuxing_element());
    dst.set_yinyang_stance(src.yinyang_stance());
}

uint32_t ResolveDefaultClassWuxing(entt::entity player) {
    const auto* uint32Comp = tlsEcs.actorRegistry.try_get<PlayerUint32Comp>(player);
    const uint32_t classId = uint32Comp != nullptr ? uint32Comp->class_() : 0u;
    const uint32_t def = turnbattle::wuxing::DefaultElementOfClass(classId);
    return turnbattle::wuxing::IsValidWuxingElement(def) ? def : turnbattle::wuxing::kElementMetal;
}

uint32_t ResolvePersistedUnlockedWuxingMask(entt::entity player, const PlayerSeasonComp& seasonComp) {
    uint32_t mask = seasonComp.unlocked_wuxing_mask() & turnbattle::wuxing::kAllWuxingElementsMask;
    if (turnbattle::wuxing::IsValidWuxingElement(seasonComp.wuxing_element())) {
        mask |= turnbattle::wuxing::WuxingElementBit(seasonComp.wuxing_element());
    }
    if (mask == 0u) {
        mask = turnbattle::wuxing::WuxingElementBit(ResolveDefaultClassWuxing(player));
    }
    return mask;
}

uint32_t EffectiveSavedBuildCapacity(const PlayerSeasonComp& comp) {
    const uint32_t extra = std::min(comp.extra_saved_build_slots(),
                                    PlayerSeasonSystem::kMaxSavedBuildCapacity - PlayerSeasonSystem::kBaseSavedBuildCapacity);
    return std::min(PlayerSeasonSystem::kMaxSavedBuildCapacity,
                    PlayerSeasonSystem::kBaseSavedBuildCapacity + extra);
}

seasonrules::RuleParams ToParams(const SeasonRuleTable& row) {
    seasonrules::RuleParams params;
    params.seasonId = row.id();
    params.startsAtMs = row.starts_at_ms();
    params.endsAtMs = row.ends_at_ms();
    params.enabled = row.enabled();
    params.sealMaxPoints = row.seal_max_points();
    params.pveWinPoints = row.pve_win_points();
    params.pvpWinPoints = row.pvp_win_points();
    params.pvpOtherPoints = row.pvp_other_points();
    params.maxHealthBpsCap = row.max_health_bps_cap();
    params.defenseBpsCap = row.defense_bps_cap();
    params.catchupCurrencyType = row.catchup_currency_type();
    params.catchupPricePerPoint = row.catchup_price_per_point();
    params.defaultSealId = row.default_seal_id();
    params.cycleOrder = row.cycle_order();
    params.cycleDurationDays = row.cycle_duration_days();
    return params;
}

bool IsValidSealRow(const SeasonSealTable& seal) {
    return seasonrules::ValidSealDefinition(seal.season_id(), seal.id(), seal.effect_id(),
                                            seal.bonus_bps(), seal.cap_bps(), seal.per_round_limit(),
                                            seal.battle_limit(), seal.active_rounds(), seal.health_threshold_bps(),
                                            seal.resonance_skill_id(), seal.resonance_kind(), seal.resonance_param());
}

const SeasonSealTable* FindValidSealForSeason(uint32_t seasonId, uint32_t sealId) {
    if (seasonId == 0 || sealId == 0) {
        return nullptr;
    }
    const auto* row = SeasonSealTableManager::Instance().FindByIdSilent(sealId).first;
    if (row == nullptr || row->season_id() != seasonId || !IsValidSealRow(*row)) {
        return nullptr;
    }
    return row;
}

struct ActiveSeasonResolution {
    uint32_t ruleId{0};
    seasonrules::ResolvedSeason resolved;

    const SeasonRuleTable* Rule() const {
        return ruleId == 0u ? nullptr : SeasonRuleTableManager::Instance().FindByIdSilent(ruleId).first;
    }
};

// 解析当前时刻唯一有效的活跃赛季（支持固定单季窗与无限期号自动循环；非法配置 fail-closed 返回空）。
ActiveSeasonResolution ResolveCurrentSeason(uint64_t nowMs) {
    ActiveSeasonResolution out;
    const auto& rows = SeasonRuleTableManager::Instance().FindAll().data();
    if (rows.empty()) {
        return out;
    }
    std::vector<seasonrules::RuleParams> params;
    params.reserve(static_cast<std::size_t>(rows.size()));
    for (const auto& row : rows) {
        params.push_back(ToParams(row));
    }
    const auto resolved = seasonrules::ResolveActiveSeason(params, nowMs);
    if (!resolved.active || resolved.invalidConfig || resolved.ruleIndex >= static_cast<std::size_t>(rows.size())) {
        return out;
    }
    const auto& activeRow = rows[static_cast<int>(resolved.ruleIndex)];
    if (FindValidSealForSeason(activeRow.id(), activeRow.default_seal_id()) == nullptr) {
        return out;
    }
    out.ruleId = activeRow.id();
    out.resolved = resolved;
    return out;
}

const PlayerSeasonSealRecord* FindRecord(const PlayerSeasonComp& comp, uint32_t seasonId) {
    for (const auto& record : comp.records()) {
        if (record.season_id() == seasonId) {
            return &record;
        }
    }
    return nullptr;
}

PlayerSeasonSealRecord* FindOrAddRecord(PlayerSeasonComp& comp, uint32_t seasonId) {
    for (auto& record : *comp.mutable_records()) {
        if (record.season_id() == seasonId) {
            return &record;
        }
    }
    auto* added = comp.add_records();
    added->set_season_id(seasonId);
    return added;
}

bool IsSeasonHonorUnlocked(const PlayerSeasonComp& comp, uint32_t seasonId) {
    if (seasonId == 0u) {
        return false;
    }
    if (seasonrules::IsHonorBitSet(comp.unlocked_honor_words(), seasonId)) {
        return true;
    }
    const auto* rule = SeasonRuleTableManager::Instance().FindByIdSilent(seasonId).first;
    if (rule == nullptr || rule->seal_max_points() == 0u) {
        return false;
    }
    const auto* rec = FindRecord(comp, seasonId);
    return rec != nullptr && rec->progress_points() >= rule->seal_max_points();
}

void SyncLegacyHonorsToBitmap(PlayerSeasonComp& comp) {
    for (const auto& rec : comp.records()) {
        if (rec.season_id() == 0u) {
            continue;
        }
        const auto* rule = SeasonRuleTableManager::Instance().FindByIdSilent(rec.season_id()).first;
        if (rule != nullptr && rule->seal_max_points() > 0u && rec.progress_points() >= rule->seal_max_points()) {
            seasonrules::SetHonorBitRepeated(comp.mutable_unlocked_honor_words(), rec.season_id());
            comp.mutable_retro_honor_progress()->erase(rec.season_id());
            if (comp.retro_honor_target_season_id() == rec.season_id()) {
                comp.set_retro_honor_target_season_id(0u);
            }
        }
    }
}

struct EffectiveProgress {
    uint32_t progress{0};
    uint32_t battlePoints{0};
    uint32_t catchupPoints{0};
};

EffectiveProgress ReadEffectiveTermProgress(const PlayerSeasonSealRecord* rec,
                                            uint32_t currentTerm, uint32_t maxPoints) {
    EffectiveProgress out;
    if (rec == nullptr || maxPoints == 0u) {
        return out;
    }
    const bool sameTerm = (rec->last_term() == currentTerm) || (rec->last_term() == 0u && currentTerm == 1u);
    if (!sameTerm) {
        return out;
    }
    out.progress = std::min(rec->progress_points(), maxPoints);
    out.battlePoints = std::min(rec->battle_points(), out.progress);
    out.catchupPoints = std::min(rec->catchup_points(), out.progress);
    return out;
}

PlayerSeasonSealRecord* SyncRecordForTerm(PlayerSeasonComp& comp, const SeasonRuleTable& rule, uint32_t currentTerm) {
    SyncLegacyHonorsToBitmap(comp);
    auto* record = FindOrAddRecord(comp, rule.id());
    if (record->last_term() == 0u && currentTerm == 1u) {
        record->set_last_term(1u);
    } else if (record->last_term() != currentTerm) {
        record->set_progress_points(0u);
        record->set_battle_points(0u);
        record->set_catchup_points(0u);
        record->set_last_term(currentTerm);
    }
    return record;
}

std::vector<uint32_t> AllConfiguredSeasonIdsAsc() {
    std::vector<uint32_t> ids;
    for (const auto& row : SeasonRuleTableManager::Instance().FindAll().data()) {
        if (row.id() != 0u && row.seal_max_points() > 0u) {
            ids.push_back(row.id());
        }
    }
    std::sort(ids.begin(), ids.end());
    ids.erase(std::unique(ids.begin(), ids.end()), ids.end());
    return ids;
}

uint32_t ResolveRetroHonorTarget(const PlayerSeasonComp& comp, uint32_t activeSeasonId,
                                 bool* outExplicit = nullptr) {
    if (outExplicit != nullptr) {
        *outExplicit = false;
    }
    const uint32_t explicitId = comp.retro_honor_target_season_id();
    if (explicitId != 0u && explicitId != activeSeasonId) {
        const auto* rule = SeasonRuleTableManager::Instance().FindByIdSilent(explicitId).first;
        if (rule != nullptr && rule->seal_max_points() > 0u && !IsSeasonHonorUnlocked(comp, explicitId)) {
            if (outExplicit != nullptr) {
                *outExplicit = true;
            }
            return explicitId;
        }
    }
    for (const uint32_t sid : AllConfiguredSeasonIdsAsc()) {
        if (sid != activeSeasonId && !IsSeasonHonorUnlocked(comp, sid)) {
            return sid;
        }
    }
    return 0u;
}

uint32_t EffectiveSealId(const SeasonRuleTable& rule, const PlayerSeasonSealRecord* record) {
    if (record != nullptr && record->equipped_seal_id() != 0 &&
        FindValidSealForSeason(rule.id(), record->equipped_seal_id()) != nullptr) {
        return record->equipped_seal_id();
    }
    return rule.default_seal_id();
}

uint32_t CheckWritable(entt::entity player) {
    if (!player_mutability::IsPlayerMutable(player)) {
        return kSeasonFrozen;
    }
    if (PlayerBattleSystem::IsInBattle(player)) {
        return kSeasonInBattle;
    }
    return kSuccess;
}

uint32_t BattlePointsFor(const SeasonRuleTable& rule, const BattleSettlementData& settlement) {
    const bool playerWon =
        (settlement.outcome() == BATTLE_OUTCOME_SIDE_A_WIN && settlement.player_team_index() == 0) ||
        (settlement.outcome() == BATTLE_OUTCOME_SIDE_B_WIN && settlement.player_team_index() == 1);
    switch (settlement.match_mode()) {
    case match::MATCH_MODE_PVE_SOLO:
    case match::MATCH_MODE_PVE_TEAM:
        return playerWon ? rule.pve_win_points() : 0u;
    case match::MATCH_MODE_1V1:
    case match::MATCH_MODE_5V5:
    case match::MATCH_MODE_PVP_TEAM:
        return playerWon ? rule.pvp_win_points() : rule.pvp_other_points();
    default:
        return 0u;
    }
}

void FillHonors(const PlayerSeasonComp& seasonComp, uint32_t activeSeasonId,
                uint32_t activeTerm, uint32_t retroTargetSeasonId, SeasonStateSnapshot& out) {
    // 永久零数值纪念印记与称谓：全量返回已配置赛季（按 id 升序），支持十季荣誉墙与一键切换往季追忆目标。
    for (const uint32_t sid : AllConfiguredSeasonIdsAsc()) {
        const auto* rule = SeasonRuleTableManager::Instance().FindByIdSilent(sid).first;
        if (rule == nullptr || rule->seal_max_points() == 0u) {
            continue;
        }
        const bool unlocked = IsSeasonHonorUnlocked(seasonComp, sid);
        const bool isCurrent = sid == activeSeasonId;
        uint32_t retroPts = 0u;
        if (!unlocked) {
            if (const auto it = seasonComp.retro_honor_progress().find(sid);
                it != seasonComp.retro_honor_progress().end()) {
                retroPts = std::min(it->second, rule->seal_max_points());
            }
        }
        uint32_t progress = 0u;
        if (unlocked) {
            progress = rule->seal_max_points();
        } else if (isCurrent) {
            progress = ReadEffectiveTermProgress(FindRecord(seasonComp, sid), activeTerm, rule->seal_max_points()).progress;
        } else {
            progress = retroPts;
        }
        auto* honor = out.add_honors();
        honor->set_season_id(sid);
        honor->set_honor_badge_icon_key(rule->honor_badge_icon_key());
        honor->set_progress_points(progress);
        honor->set_max_points(rule->seal_max_points());
        honor->set_unlocked(unlocked);
        honor->set_is_current_season(isCurrent);
        honor->set_is_retro_target(!unlocked && sid == retroTargetSeasonId);
        honor->set_retro_progress_points(retroPts);
    }
}

void FillWeeklyAffix(const ActiveSeasonResolution& active, uint64_t nowMs,
                     const std::vector<const SeasonSealTable*>& validSeals,
                     SeasonWeeklyAffixView& out) {
    out.Clear();
    if (active.ruleId == 0u) {
        return;
    }
    const uint32_t affixSeed = active.resolved.cyclePoolSize > 0u ? active.resolved.seasonTerm : active.ruleId;
    const uint32_t weekIndex = seasonrules::ComputeSeasonWeekIndex(active.resolved.termStartMs, nowMs);
    const uint32_t affixId = seasonrules::WeeklyAffixForWeek(affixSeed, weekIndex);
    if (!seasonrules::IsValidWeeklyAffixId(affixId)) {
        return;
    }
    out.set_week_index(weekIndex);
    out.set_affix_id(affixId);
    for (const auto* seal : validSeals) {
        if (seal != nullptr && seasonrules::IsSealEffectRecommendedForAffix(affixId, seal->effect_id())) {
            out.add_recommended_seal_ids(seal->id());
        }
    }
}

uint32_t FillState(entt::entity player, uint64_t nowMs, SeasonStateSnapshot& out) {
    out.Clear();
    out.set_server_now_ms(nowMs);
    if (!tlsEcs.actorRegistry.valid(player)) {
        return kEntityIsNull;
    }
    const auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    const auto* levelComp = tlsEcs.actorRegistry.try_get<LevelComp>(player);
    if (seasonComp == nullptr || levelComp == nullptr) {
        return kSeasonUnavailable;
    }
    // 阵法、本命五行阴阳拨片与配装收藏夹与赛季开关解耦，始终随赛季状态一并返回。
    out.set_equipped_formation_id(
        turnbattle::wuxing::IsValidFormationId(seasonComp->equipped_formation_id())
            ? seasonComp->equipped_formation_id()
            : 0u);
    out.set_wuxing_element(PlayerSeasonSystem::EffectiveWuxingElement(player));
    out.set_yinyang_stance(PlayerSeasonSystem::EffectiveYinYangStance(player));
    out.set_unlocked_wuxing_mask(PlayerSeasonSystem::EffectiveUnlockedWuxingMask(player));
    const uint32_t effLevel = playerlevel::CappedLevel(levelComp->level());
    out.set_wuxing_free_below_level(turnbattle::wuxing::kWuxingUnlockFreeBelowLevel);
    out.set_wuxing_unlock_cost_gold(
        effLevel < turnbattle::wuxing::kWuxingUnlockFreeBelowLevel
            ? 0ULL
            : turnbattle::wuxing::kWuxingUnlockCostGold);
    out.set_gold_with_bind_balance(CurrencySystem::GetSpendableGoldWithBind(player));
    for (const auto& bm : seasonComp->saved_builds()) {
        CopyBookmarkToView(bm, *out.add_saved_builds());
    }
    const uint32_t savedCap = EffectiveSavedBuildCapacity(*seasonComp);
    out.set_saved_build_capacity(savedCap);
    out.set_max_saved_build_capacity(PlayerSeasonSystem::kMaxSavedBuildCapacity);
    out.set_next_saved_build_expand_price_diamond(
        savedCap < PlayerSeasonSystem::kMaxSavedBuildCapacity
            ? UtilityExpandRule().saved_build_expand_price_diamond()
            : 0ULL);
    const auto active = ResolveCurrentSeason(nowMs);
    const auto* rule = active.Rule();
    bool retroExplicit = false;
    const uint32_t retroTargetId = ResolveRetroHonorTarget(
        *seasonComp, rule != nullptr ? rule->id() : 0u, &retroExplicit);
    out.set_retro_honor_target_season_id(retroTargetId);
    out.set_retro_honor_target_explicit(retroExplicit);
    if (rule == nullptr) {
        FillHonors(*seasonComp, 0u, 0u, retroTargetId, out);
        out.set_available(false);
        out.set_unavailable_reason(localization::Encode(localization::kServerSeasonNoActive));
        return kSuccess;
    }
    FillHonors(*seasonComp, rule->id(), active.resolved.seasonTerm, retroTargetId, out);

    const auto* record = FindRecord(*seasonComp, rule->id());
    const uint32_t equippedId = EffectiveSealId(*rule, record);
    const auto eff = ReadEffectiveTermProgress(record, active.resolved.seasonTerm, rule->seal_max_points());
    const uint32_t progress = eff.progress;
    const uint32_t battlePts = eff.battlePoints;
    const uint32_t catchupPts = eff.catchupPoints;
    const uint32_t healthBps = seasonrules::ScaledBonusBps(progress, rule->seal_max_points(), rule->max_health_bps_cap());
    const uint32_t defenseBps = seasonrules::ScaledBonusBps(progress, rule->seal_max_points(), rule->defense_bps_cap());

    out.set_available(true);
    out.set_season_id(rule->id());
    out.set_starts_at_ms(active.resolved.termStartMs);
    out.set_ends_at_ms(active.resolved.termEndMs);
    out.set_season_term(active.resolved.seasonTerm);
    out.set_cycle_index(active.resolved.cycleIndex);
    out.set_cycle_pool_size(active.resolved.cyclePoolSize);

    out.set_equipped_seal_id(equippedId);
    out.set_progress_points(progress);
    out.set_max_points(rule->seal_max_points());
    out.set_battle_points(battlePts);
    out.set_catchup_points(catchupPts);
    out.set_current_max_health_bps(healthBps);
    out.set_cap_max_health_bps(rule->max_health_bps_cap());
    out.set_current_defense_bps(defenseBps);
    out.set_cap_defense_bps(rule->defense_bps_cap());
    out.set_pve_win_points(rule->pve_win_points());
    out.set_pvp_win_points(rule->pvp_win_points());
    out.set_pvp_other_points(rule->pvp_other_points());

    out.set_catchup_currency_type(rule->catchup_currency_type());
    out.set_catchup_price_per_point(rule->catchup_price_per_point());
    seasonrules::CatchupPlan fullPlan;
    const bool hasCatchup = seasonrules::ComputeCatchupPlan(
        progress, rule->seal_max_points(), 0, rule->catchup_price_per_point(), fullPlan);
    out.set_catchup_remaining_total_price(hasCatchup ? fullPlan.totalPrice : 0u);
    out.set_currency_balance(CurrencySystem::GetBalance(
        player, static_cast<CurrencyType>(rule->catchup_currency_type())));
    out.set_revision(record != nullptr ? record->revision() : 0u);

    const uint32_t writableErr = CheckWritable(player);
    out.set_can_switch_seal(writableErr == kSuccess);
    out.set_can_catchup(writableErr == kSuccess && hasCatchup);
    if (writableErr == kSeasonInBattle) {
        out.set_action_unavailable_reason(localization::Encode(localization::kServerSeasonActionInBattle));
    } else if (writableErr != kSuccess) {
        out.set_action_unavailable_reason(localization::Encode(localization::kServerSeasonActionUnavailable));
    }

    // 本季可选赛季印列表（按 id 升序输出，确保跨端展示稳定）
    std::vector<const SeasonSealTable*> seals;
    for (const auto* seal : SeasonSealTableManager::Instance().GetBySeasonId(rule->id())) {
        if (seal != nullptr && IsValidSealRow(*seal)) {
            seals.push_back(seal);
        }
    }
    std::sort(seals.begin(), seals.end(), [](const SeasonSealTable* lhs, const SeasonSealTable* rhs) {
        return lhs->id() < rhs->id();
    });
    for (const auto* seal : seals) {
        auto* opt = out.add_seals();
        opt->set_seal_id(seal->id());
        opt->set_icon_key(seal->icon_key());
        opt->set_effect_id(seal->effect_id());
        opt->set_bonus_bps(seal->bonus_bps());
        opt->set_cap_bps(seal->cap_bps());
        opt->set_per_round_limit(seal->per_round_limit());
        opt->set_battle_limit(seal->battle_limit());
        opt->set_active_rounds(seal->active_rounds());
        opt->set_health_threshold_bps(seal->health_threshold_bps());
        opt->set_equipped(seal->id() == equippedId);
        opt->set_resonance_skill_id(seal->resonance_skill_id());
        opt->set_resonance_kind(seal->resonance_kind());
        opt->set_resonance_param(seal->resonance_param());
    }
    FillWeeklyAffix(active, nowMs, seals, *out.mutable_weekly_affix());

    // 本季免费限定技能列表（按 skill_table_id 升序）
    const uint32_t level = playerlevel::CappedLevel(levelComp->level());
    std::vector<const SkillTable*> seasonSkills;
    for (const auto& skill : SkillTableManager::Instance().FindAll().data()) {
        if (skill.season_id() == rule->id() && PlayerSkillSystem::IsFreeSkillFor(skill, 1)) {
            seasonSkills.push_back(&skill);
        }
    }
    std::sort(seasonSkills.begin(), seasonSkills.end(), [](const SkillTable* lhs, const SkillTable* rhs) {
        return lhs->id() < rhs->id();
    });
    for (const auto* skill : seasonSkills) {
        const uint32_t effRank = seasonrules::EffectiveSeasonalSkillRank(level, skill->unlock_level(), skill->max_rank());
        auto* entry = out.add_season_skills();
        entry->set_skill_table_id(skill->id());
        entry->set_icon_key(skill->icon_key());
        entry->set_target_team(skill->target_team());
        entry->set_max_targets(skill->max_targets());
        entry->set_mana_percent(skill->mana_percent());
        entry->set_cooldown_rounds(skill->cooldown_rounds());
        entry->set_unlock_level(skill->unlock_level());
        entry->set_max_rank(skill->max_rank());
        entry->set_effective_rank(effRank);
        entry->set_unlocked(effRank > 0);
        entry->set_ability_kind(skill->ability_kind());
        entry->set_caster_mask(skill->caster_mask());
        entry->set_action_tags(skill->action_tags());
    }
    return kSuccess;
}

} // namespace

bool PlayerSeasonSystem::ValidateTables() {
    const auto& rules = SeasonRuleTableManager::Instance().FindAll().data();
    const auto& seals = SeasonSealTableManager::Instance().FindAll().data();
    if (rules.empty()) {
        if (!seals.empty()) {
            LOG_ERROR << "[PlayerSeason] table validation failed: SeasonSeal has rows while SeasonRule is empty";
            return false;
        }
        return true;
    }

    std::vector<seasonrules::RuleParams> ruleParams;
    ruleParams.reserve(static_cast<std::size_t>(rules.size()));
    for (const auto& rule : rules) {
        ruleParams.push_back(ToParams(rule));
        if (FindValidSealForSeason(rule.id(), rule.default_seal_id()) == nullptr) {
            LOG_ERROR << "[PlayerSeason] table validation failed: default_seal_id=" << rule.default_seal_id()
                      << " missing or invalid for season_id=" << rule.id();
            return false;
        }
    }
    if (const char* err = seasonrules::ValidateSchedule(ruleParams); err != nullptr) {
        LOG_ERROR << "[PlayerSeason] table validation failed: schedule error=" << err;
        return false;
    }

    const bool hasSkillsLoaded = !SkillTableManager::Instance().FindAll().data().empty();
    for (const auto& seal : seals) {
        if (!SeasonRuleTableManager::Instance().Exists(seal.season_id())) {
            LOG_ERROR << "[PlayerSeason] table validation failed: seal_id=" << seal.id()
                      << " references missing season_id=" << seal.season_id();
            return false;
        }
        if (!IsValidSealRow(seal)) {
            LOG_ERROR << "[PlayerSeason] table validation failed: seal_id=" << seal.id()
                      << " has invalid effect or resonance parameters";
            return false;
        }
        if (hasSkillsLoaded && seal.resonance_kind() != seasonrules::kResonanceNone) {
            const auto* skill = SkillTableManager::Instance().FindByIdSilent(seal.resonance_skill_id()).first;
            if (skill == nullptr || skill->season_id() != seal.season_id() || skill->battle_model() != 1u) {
                LOG_ERROR << "[PlayerSeason] table validation failed: seal_id=" << seal.id()
                          << " resonance_skill_id=" << seal.resonance_skill_id()
                          << " missing or season mismatch for season_id=" << seal.season_id();
                return false;
            }
        }
    }
    return true;
}

uint32_t PlayerSeasonSystem::ActiveSeasonId(uint64_t nowMs) {
    const auto active = ResolveCurrentSeason(nowMs);
    return active.ruleId;
}

uint32_t PlayerSeasonSystem::ActiveWeeklyAffixId(uint64_t nowMs) {
    const auto active = ResolveCurrentSeason(nowMs);
    if (active.ruleId == 0u) {
        return seasonrules::kWeeklyAffixNone;
    }
    const uint32_t affixSeed = active.resolved.cyclePoolSize > 0u ? active.resolved.seasonTerm : active.ruleId;
    return seasonrules::WeeklyAffixAt(affixSeed, active.resolved.termStartMs, nowMs);
}

uint32_t PlayerSeasonSystem::EquippedFormationId(entt::entity player) {
    if (!tlsEcs.actorRegistry.valid(player)) {
        return 0u;
    }
    const auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr || !turnbattle::wuxing::IsValidFormationId(seasonComp->equipped_formation_id())) {
        return 0u;
    }
    return seasonComp->equipped_formation_id();
}

uint32_t PlayerSeasonSystem::EffectiveWuxingElement(entt::entity player) {
    if (!tlsEcs.actorRegistry.valid(player)) {
        return turnbattle::wuxing::kElementMetal;
    }
    const auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp != nullptr && turnbattle::wuxing::IsValidWuxingElement(seasonComp->wuxing_element())) {
        return seasonComp->wuxing_element();
    }
    return ResolveDefaultClassWuxing(player);
}

uint32_t PlayerSeasonSystem::EffectiveYinYangStance(entt::entity player) {
    if (!tlsEcs.actorRegistry.valid(player)) {
        return turnbattle::wuxing::kStanceYang;
    }
    const auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    return turnbattle::wuxing::NormalizeYinYangStance(seasonComp != nullptr ? seasonComp->yinyang_stance() : 0u);
}

uint32_t PlayerSeasonSystem::EffectiveUnlockedWuxingMask(entt::entity player) {
    if (!tlsEcs.actorRegistry.valid(player)) {
        return 0u;
    }
    const auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    const auto* levelComp = tlsEcs.actorRegistry.try_get<LevelComp>(player);
    if (seasonComp == nullptr) {
        return turnbattle::wuxing::WuxingElementBit(ResolveDefaultClassWuxing(player));
    }
    if (levelComp != nullptr &&
        playerlevel::CappedLevel(levelComp->level()) < turnbattle::wuxing::kWuxingUnlockFreeBelowLevel) {
        return turnbattle::wuxing::kAllWuxingElementsMask;
    }
    return ResolvePersistedUnlockedWuxingMask(player, *seasonComp);
}

bool PlayerSeasonSystem::IsWuxingElementUnlockedForSwitch(entt::entity player, uint32_t element) {
    if (!turnbattle::wuxing::IsValidWuxingElement(element) || !tlsEcs.actorRegistry.valid(player)) {
        return false;
    }
    return (EffectiveUnlockedWuxingMask(player) & turnbattle::wuxing::WuxingElementBit(element)) != 0u;
}

bool PlayerSeasonSystem::IsEligibleBattle(const BattleSettlementData& settlement) {
    if (settlement.battle_id() == 0 || settlement.player_id() == 0 || settlement.fled() ||
        settlement.total_rounds() == 0 || settlement.player_team_index() > 1 ||
        (settlement.boss_trial_kind() >= 9u && settlement.boss_trial_kind() <= 11u) ||
        (settlement.outcome() != BATTLE_OUTCOME_SIDE_A_WIN &&
         settlement.outcome() != BATTLE_OUTCOME_SIDE_B_WIN &&
         settlement.outcome() != BATTLE_OUTCOME_DRAW)) {
        return false;
    }
    switch (settlement.match_mode()) {
    case match::MATCH_MODE_PVE_SOLO:
    case match::MATCH_MODE_PVE_TEAM:
        return (settlement.outcome() == BATTLE_OUTCOME_SIDE_A_WIN && settlement.player_team_index() == 0) ||
               (settlement.outcome() == BATTLE_OUTCOME_SIDE_B_WIN && settlement.player_team_index() == 1);
    case match::MATCH_MODE_1V1:
    case match::MATCH_MODE_5V5:
    case match::MATCH_MODE_PVP_TEAM: {
        if (!settlement.competitive_ranked()) {
            return true;
        }
        if (!settlement.participated()) {
            return false;
        }
        const bool playerWon =
            (settlement.outcome() == BATTLE_OUTCOME_SIDE_A_WIN && settlement.player_team_index() == 0) ||
            (settlement.outcome() == BATTLE_OUTCOME_SIDE_B_WIN && settlement.player_team_index() == 1);
        if (playerWon) {
            return true;
        }
        // 正式排位败局/平局复用材料总账的防挂机门槛，防止秒退/纯托管白嫖赛季印进度点。
        return settlement.total_rounds() >= PlayerEquipmentMaterialRewardSystem::kPvpMinRoundsForLoss &&
               settlement.manual_action_rounds() >= PlayerEquipmentMaterialRewardSystem::kPvpMinManualRoundsForLoss &&
               settlement.effective_combat_contribution();
    }
    default:
        return false;
    }
}

uint32_t PlayerSeasonSystem::PrepareBattleCredit(const PlayerSeasonComp& current,
                                                 const BattleSettlementData& settlement,
                                                 uint64_t nowMs,
                                                 PlayerSeasonComp& candidate,
                                                 bool& pointsIncreased,
                                                 bool* outTowerChanged,
                                                 seasonrules::BattleCreditDelta* outDelta) {
    candidate = current;
    pointsIncreased = false;
    if (outTowerChanged != nullptr) {
        *outTowerChanged = false;
    }
    if (outDelta != nullptr) {
        *outDelta = seasonrules::BattleCreditDelta{};
    }
    // 五行幻境结算：跨周保留的在途局照常推进；只有本周开的局才写本周首通位图与周榜，跨周打完的只记个人历史最速。
    if (settlement.has_tower_settlement() && settlement.tower_settlement().floor() != 0u) {
        const auto& ts = settlement.tower_settlement();
        const bool won = settlement.outcome() == BATTLE_OUTCOME_SIDE_A_WIN &&
                         settlement.player_team_index() == 0u && !settlement.fled();
        if (!won || !candidate.has_wuxing_tower()) {
            return kSuccess;
        }
        auto* tower = candidate.mutable_wuxing_tower();
        if (!HasPlayableRun(*tower) || tower->run_week_key() != ts.week_key() || tower->run_id() != ts.run_id() ||
            tower->current_floor() != ts.floor() || tower->pending_offer_sigil_ids_size() != 0 ||
            tower->pending_event_kind() != turnbattle::wuxing::kRealmEventNone) {
            return kSuccess;
        }

        const uint32_t currentWeekKey = seasonrules::WeekIndexAt(nowMs);
        tower->set_run_total_rounds(tower->run_total_rounds() + std::max<uint32_t>(1u, ts.total_rounds()));
        if (tower->run_week_key() == currentWeekKey) {
            RotateTowerWeeklyStatsIfNeeded(*tower, currentWeekKey);
            tower->set_weekly_cleared_mask(tower->weekly_cleared_mask() | (1u << (ts.floor() - 1u)));
            RecordWeeklyBestIfBetter(*tower, ts.floor(), candidate.equipped_formation_id(), nowMs);
        }

        if (ts.floor() == turnbattle::wuxing::kRealmV2MaxNodes) {
            tower->set_run_active(false);
            if (tower->use_free_preset()) {
                if (tower->best_rounds_preset() == 0u || tower->run_total_rounds() < tower->best_rounds_preset()) {
                    tower->set_best_rounds_preset(tower->run_total_rounds());
                }
            } else {
                if (tower->best_rounds_self() == 0u || tower->run_total_rounds() < tower->best_rounds_self()) {
                    tower->set_best_rounds_self(tower->run_total_rounds());
                }
            }
        } else {
            const auto offers = RollOfferForCurrentNode(*tower, tower->event_reroll_count());
            tower->mutable_pending_offer_sigil_ids()->Assign(offers.begin(), offers.end());
        }
        if (tower->revision() < std::numeric_limits<uint64_t>::max()) {
            tower->set_revision(tower->revision() + 1u);
        }
        if (outTowerChanged != nullptr) {
            *outTowerChanged = true;
        }
        return kSuccess;
    }
    if (!IsEligibleBattle(settlement)) {
        return kSuccess;
    }
    const auto active = ResolveCurrentSeason(nowMs);
    const auto* rule = active.Rule();
    if (rule == nullptr) {
        return kSuccess;
    }
    const uint32_t gain = BattlePointsFor(*rule, settlement);
    if (gain == 0) {
        return kSuccess;
    }
    auto* record = SyncRecordForTerm(candidate, *rule, active.resolved.seasonTerm);
    if (record->equipped_seal_id() == 0) {
        record->set_equipped_seal_id(rule->default_seal_id());
    }
    const uint32_t before = std::min(record->progress_points(), rule->seal_max_points());
    const bool wasAlreadyUnlocked = IsSeasonHonorUnlocked(candidate, rule->id());
    const uint32_t usedForCurrent = before < rule->seal_max_points()
        ? std::min(gain, rule->seal_max_points() - before)
        : 0u;
    const uint32_t after = before + usedForCurrent;
    bool currentHonorNewlyUnlocked = false;
    if (usedForCurrent > 0u) {
        record->set_progress_points(after);
        record->set_battle_points(record->battle_points() + usedForCurrent);
        pointsIncreased = true;
        if (after >= rule->seal_max_points()) {
            const bool newlySet = seasonrules::SetHonorBitRepeated(candidate.mutable_unlocked_honor_words(), rule->id());
            currentHonorNewlyUnlocked = newlySet && !wasAlreadyUnlocked;
            candidate.mutable_retro_honor_progress()->erase(rule->id());
            if (candidate.retro_honor_target_season_id() == rule->id()) {
                candidate.set_retro_honor_target_season_id(0u);
            }
        }
    }
    if (outDelta != nullptr) {
        outDelta->seasonId = rule->id();
        outDelta->pointsAdded = usedForCurrent;
        outDelta->progressAfter = after;
        outDelta->maxPoints = rule->seal_max_points();
        outDelta->honorNewlyUnlocked = currentHonorNewlyUnlocked;
    }

    // 满级溢出点数自动流向「往季徽章追忆」（纯玩法免费，永不涉及灵石购买）。
    const uint32_t overflow = gain - usedForCurrent;
    if (overflow > 0u) {
        const uint32_t retroTargetId = ResolveRetroHonorTarget(candidate, rule->id());
        if (retroTargetId != 0u) {
            const auto* targetRule = SeasonRuleTableManager::Instance().FindByIdSilent(retroTargetId).first;
            if (targetRule != nullptr && targetRule->seal_max_points() > 0u) {
                const uint32_t targetMax = targetRule->seal_max_points();
                uint32_t prevRetro = 0u;
                if (const auto it = candidate.retro_honor_progress().find(retroTargetId);
                    it != candidate.retro_honor_progress().end()) {
                    prevRetro = std::min(it->second, targetMax);
                }
                const uint32_t retroAdded = prevRetro < targetMax ? std::min(overflow, targetMax - prevRetro) : 0u;
                const uint32_t retroAfter = prevRetro + retroAdded;
                bool retroUnlocked = false;
                if (retroAdded > 0u) {
                    pointsIncreased = true;
                    if (retroAfter >= targetMax) {
                        retroUnlocked = seasonrules::SetHonorBitRepeated(
                            candidate.mutable_unlocked_honor_words(), retroTargetId);
                        candidate.mutable_retro_honor_progress()->erase(retroTargetId);
                        if (candidate.retro_honor_target_season_id() == retroTargetId) {
                            candidate.set_retro_honor_target_season_id(0u);
                        }
                    } else {
                        (*candidate.mutable_retro_honor_progress())[retroTargetId] = retroAfter;
                    }
                }
                if (outDelta != nullptr && retroAdded > 0u) {
                    outDelta->retroHonorSeasonId = retroTargetId;
                    outDelta->retroHonorPointsAdded = retroAdded;
                    outDelta->retroHonorProgressAfter = retroAfter;
                    outDelta->retroHonorMaxPoints = targetMax;
                    outDelta->retroHonorNewlyUnlocked = retroUnlocked;
                }
            }
        }
    }
    return kSuccess;
}

void PlayerSeasonSystem::CollectEffects(entt::entity player, uint64_t nowMs, EquipmentEffects& effects) {
    effects.clear_season_seal();
    effects.set_season_max_health_bps(0);
    effects.set_season_defense_bps(0);
    if (!tlsEcs.actorRegistry.valid(player)) {
        return;
    }
    const auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        return;
    }
    const auto active = ResolveCurrentSeason(nowMs);
    const auto* rule = active.Rule();
    if (rule == nullptr) {
        return;
    }
    const auto* record = FindRecord(*seasonComp, rule->id());
    const uint32_t sealId = EffectiveSealId(*rule, record);
    const auto* seal = FindValidSealForSeason(rule->id(), sealId);
    if (seal == nullptr) {
        return;
    }
    const uint32_t progress = ReadEffectiveTermProgress(record, active.resolved.seasonTerm, rule->seal_max_points()).progress;
    effects.set_season_max_health_bps(
        seasonrules::ScaledBonusBps(progress, rule->seal_max_points(), rule->max_health_bps_cap()));
    effects.set_season_defense_bps(
        seasonrules::ScaledBonusBps(progress, rule->seal_max_points(), rule->defense_bps_cap()));

    auto* dst = effects.mutable_season_seal();
    dst->set_season_id(rule->id());
    dst->set_seal_id(seal->id());
    dst->set_effect_id(seal->effect_id());
    dst->set_bonus_bps(seal->bonus_bps());
    dst->set_cap_bps(seal->cap_bps());
    dst->set_per_round_limit(seal->per_round_limit());
    dst->set_battle_limit(seal->battle_limit());
    dst->set_active_rounds(seal->active_rounds());
    dst->set_health_threshold_bps(seal->health_threshold_bps());
    dst->set_resonance_skill_id(seal->resonance_skill_id());
    dst->set_resonance_kind(seal->resonance_kind());
    dst->set_resonance_param(seal->resonance_param());
}

void PlayerSeasonSystem::CollectAvailableSeals(uint64_t nowMs, std::vector<SeasonSealEffect>& out) {
    out.clear();
    const auto active = ResolveCurrentSeason(nowMs);
    const auto* rule = active.Rule();
    if (rule == nullptr) {
        return;
    }
    std::vector<uint32_t> sealIds;
    for (const auto& seal : SeasonSealTableManager::Instance().FindAll().data()) {
        if (seal.season_id() == rule->id() && IsValidSealRow(seal)) {
            sealIds.push_back(seal.id());
        }
    }
    std::sort(sealIds.begin(), sealIds.end());
    for (const uint32_t sealId : sealIds) {
        const auto* seal = FindValidSealForSeason(rule->id(), sealId);
        if (seal == nullptr) {
            continue;
        }
        SeasonSealEffect effect;
        effect.set_season_id(rule->id());
        effect.set_seal_id(seal->id());
        effect.set_effect_id(seal->effect_id());
        effect.set_bonus_bps(seal->bonus_bps());
        effect.set_cap_bps(seal->cap_bps());
        effect.set_per_round_limit(seal->per_round_limit());
        effect.set_battle_limit(seal->battle_limit());
        effect.set_active_rounds(seal->active_rounds());
        effect.set_health_threshold_bps(seal->health_threshold_bps());
        effect.set_resonance_skill_id(seal->resonance_skill_id());
        effect.set_resonance_kind(seal->resonance_kind());
        effect.set_resonance_param(seal->resonance_param());
        out.emplace_back(std::move(effect));
    }
}

uint32_t PlayerSeasonSystem::GetState(entt::entity player, uint64_t nowMs, GetSeasonStateResponse& response) {
    response.Clear();
    return FillState(player, nowMs, *response.mutable_state());
}

void PlayerSeasonSystem::EquipSeal(entt::entity player, uint64_t nowMs,
                                   const EquipSeasonSealRequest& request,
                                   EquipSeasonSealResponse& response) {
    response.Clear();
    const auto finish = [&](uint32_t err) {
        if (err != kSuccess) {
            response.mutable_error_message()->set_id(err);
        }
        if (const uint32_t stateErr = FillState(player, nowMs, *response.mutable_state()); stateErr != kSuccess) {
            response.clear_state();
            if (err == kSuccess) {
                response.mutable_error_message()->set_id(stateErr);
            }
        }
    };

    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        finish(kSeasonUnavailable);
        return;
    }
    const auto active = ResolveCurrentSeason(nowMs);
    const auto* rule = active.Rule();
    if (rule == nullptr) {
        finish(kSeasonNotOpen);
        return;
    }
    if (request.season_id() == 0 || request.season_id() != rule->id()) {
        finish(kSeasonMismatch);
        return;
    }
    if (FindValidSealForSeason(rule->id(), request.seal_id()) == nullptr) {
        finish(kSeasonSealInvalid);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        finish(writableErr);
        return;
    }
    const uint32_t currentSealId = EffectiveSealId(*rule, FindRecord(*seasonComp, rule->id()));
    if (currentSealId == request.seal_id()) {
        finish(kSeasonSealAlreadyEquipped);
        return;
    }

    auto* record = SyncRecordForTerm(*seasonComp, *rule, active.resolved.seasonTerm);
    record->set_equipped_seal_id(request.seal_id());
    if (record->revision() < std::numeric_limits<uint64_t>::max()) {
        record->set_revision(record->revision() + 1);
    }

    const auto* guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
    LOG_INFO << "[PlayerSeason] Equipped season seal: player_id=" << (guid != nullptr ? guid->value : 0)
             << " season_id=" << rule->id() << " seal_id=" << request.seal_id();

    PlayerAttributeSystem::Recalculate(player, PlayerAttributeSystem::RecalcReason::kEquipmentChanged);
    PlayerAttributeSystem::PushPanel(player);
    PlayerLifecycleSystem::RequestKeyProgressSave(player, "season_seal_equipped");
    finish(kSuccess);
}

void PlayerSeasonSystem::Catchup(entt::entity player, uint64_t nowMs,
                                 const CatchupSeasonSealRequest& request,
                                 CatchupSeasonSealResponse& response) {
    response.Clear();
    const auto finish = [&](uint32_t err) {
        if (err != kSuccess) {
            response.mutable_error_message()->set_id(err);
        }
        if (const uint32_t stateErr = FillState(player, nowMs, *response.mutable_state()); stateErr != kSuccess) {
            response.clear_state();
            if (err == kSuccess) {
                response.mutable_error_message()->set_id(stateErr);
            }
        }
    };

    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    const uint64_t clientRequestId = request.client_request_id();
    if (clientRequestId == 0) {
        finish(kInvalidParameter);
        return;
    }

    // 1. 幂等查账排在一切状态校验之前，保证重放始终拿到首次结果（不双扣灵石）。
    std::string fingerprint = ClientRequestFingerprint(request);
    ClientRequestResult first;
    switch (client_request_dedup::Check(player, clientRequestId, ClientRequestKind::kCatchupSeasonSeal, fingerprint, first)) {
    case ClientRequestVerdict::kReplay:
        response.set_replayed(true);
        response.set_added_points(first.seasonCatchupPoints);
        response.set_spent_currency(first.seasonCatchupSpent);
        finish(kSuccess);
        return;
    case ClientRequestVerdict::kMismatch:
        finish(kInvalidParameter);
        return;
    case ClientRequestVerdict::kUnavailable:
        finish(kServiceUnavailable);
        return;
    default:
        break;
    }

    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        finish(kSeasonUnavailable);
        return;
    }
    const auto active = ResolveCurrentSeason(nowMs);
    const auto* rule = active.Rule();
    if (rule == nullptr) {
        finish(kSeasonNotOpen);
        return;
    }
    if (request.season_id() == 0 || request.season_id() != rule->id()) {
        finish(kSeasonMismatch);
        return;
    }
    if (rule->catchup_price_per_point() == 0) {
        finish(kSeasonCatchupDisabled);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        finish(writableErr);
        return;
    }

    const auto* existing = FindRecord(*seasonComp, rule->id());
    const uint32_t currentPoints = ReadEffectiveTermProgress(
        existing, active.resolved.seasonTerm, rule->seal_max_points()).progress;
    if (currentPoints >= rule->seal_max_points()) {
        finish(kSeasonSealAlreadyMax);
        return;
    }

    seasonrules::CatchupPlan plan;
    if (!seasonrules::ComputeCatchupPlan(currentPoints, rule->seal_max_points(),
                                         request.points_to_buy(), rule->catchup_price_per_point(), plan)) {
        // 请求补点数超出剩余上限（可能刚结算了一局导致剩余变少）：提示刷新报价。
        finish(kSeasonCatchupPriceChanged);
        return;
    }

    // 报价防呆：货币类型与总价必须和玩家界面看到的一致，防止热更或中途战斗结算导致误扣。
    if (request.expected_currency_type() != rule->catchup_currency_type() ||
        request.expected_total_price() != plan.totalPrice) {
        finish(kSeasonCatchupPriceChanged);
        return;
    }

    const auto currencyType = static_cast<CurrencyType>(rule->catchup_currency_type());
    const auto totalCost = static_cast<int64_t>(plan.totalPrice);
    if (!CurrencySystem::CanAfford(player, currencyType, totalCost)) {
        finish(kSeasonCatchupCurrencyNotEnough);
        return;
    }

    // 2. 原子扣款 -> 推进进度 -> 记幂等回执 -> 重算面板 -> 触发资产存盘（同步帧无让出；绝不溢出至往季追忆）。
    if (const uint32_t err = CurrencySystem::DeductCurrency(
            player, currencyType, totalCost, TX_SEASON_SEAL_CATCHUP, clientRequestId);
        err != kSuccess) {
        finish(err);
        return;
    }

    auto* record = SyncRecordForTerm(*seasonComp, *rule, active.resolved.seasonTerm);
    if (record->equipped_seal_id() == 0) {
        record->set_equipped_seal_id(rule->default_seal_id());
    }
    const uint32_t afterPoints = currentPoints + plan.pointsToBuy;
    record->set_progress_points(afterPoints);
    record->set_catchup_points(record->catchup_points() + plan.pointsToBuy);
    if (afterPoints >= rule->seal_max_points()) {
        seasonrules::SetHonorBitRepeated(seasonComp->mutable_unlocked_honor_words(), rule->id());
        seasonComp->mutable_retro_honor_progress()->erase(rule->id());
        if (seasonComp->retro_honor_target_season_id() == rule->id()) {
            seasonComp->set_retro_honor_target_season_id(0u);
        }
    }
    if (record->revision() < std::numeric_limits<uint64_t>::max()) {
        record->set_revision(record->revision() + 1);
    }

    ClientRequestResult applied;
    applied.seasonCatchupPoints = plan.pointsToBuy;
    applied.seasonCatchupSpent = plan.totalPrice;
    client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kCatchupSeasonSeal,
                                   std::move(fingerprint), applied);

    const auto* guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
    LOG_INFO << "[PlayerSeason] Catchup succeeded: player_id=" << (guid != nullptr ? guid->value : 0)
             << " season_id=" << rule->id() << " added_points=" << plan.pointsToBuy
             << " progress=" << record->progress_points() << "/" << rule->seal_max_points()
             << " spent=" << plan.totalPrice << " currency_type=" << rule->catchup_currency_type();

    PlayerAttributeSystem::Recalculate(player, PlayerAttributeSystem::RecalcReason::kEquipmentChanged);
    PlayerAttributeSystem::PushPanel(player);
    (void)gSeasonPersistFn(player);

    response.set_added_points(plan.pointsToBuy);
    response.set_spent_currency(plan.totalPrice);
    finish(kSuccess);
}

void PlayerSeasonSystem::SetRetroHonorTarget(entt::entity player, uint64_t nowMs,
                                             const SetRetroHonorTargetRequest& request,
                                             SetRetroHonorTargetResponse& response) {
    response.Clear();
    const auto finish = [&](uint32_t err) {
        if (err != kSuccess) {
            response.mutable_error_message()->set_id(err);
        }
        if (const uint32_t stateErr = FillState(player, nowMs, *response.mutable_state()); stateErr != kSuccess) {
            response.clear_state();
            if (err == kSuccess) {
                response.mutable_error_message()->set_id(stateErr);
            }
        }
    };

    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        finish(kSeasonUnavailable);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        finish(writableErr);
        return;
    }

    SyncLegacyHonorsToBitmap(*seasonComp);
    const uint32_t targetSeasonId = request.season_id();
    if (targetSeasonId == 0u) {
        seasonComp->set_retro_honor_target_season_id(0u);
        PlayerLifecycleSystem::RequestKeyProgressSave(player, "season_retro_honor_target");
        finish(kSuccess);
        return;
    }

    const auto* targetRule = SeasonRuleTableManager::Instance().FindByIdSilent(targetSeasonId).first;
    const auto active = ResolveCurrentSeason(nowMs);
    if (targetRule == nullptr || targetRule->seal_max_points() == 0u ||
        (active.ruleId != 0u && active.ruleId == targetSeasonId)) {
        finish(kSeasonHonorTargetInvalid);
        return;
    }
    if (IsSeasonHonorUnlocked(*seasonComp, targetSeasonId)) {
        finish(kSeasonHonorAlreadyUnlocked);
        return;
    }

    seasonComp->set_retro_honor_target_season_id(targetSeasonId);
    const auto* guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
    LOG_INFO << "[PlayerSeason] Retro honor target updated: player_id=" << (guid != nullptr ? guid->value : 0)
             << " target_season_id=" << targetSeasonId;
    PlayerLifecycleSystem::RequestKeyProgressSave(player, "season_retro_honor_target");
    finish(kSuccess);
}

std::string PlayerSeasonSystem::RealmLeaderboardZsetKey(uint32_t weekKey, bool useFreePreset) {
    return "wuxing:realm:lb:" +
           redis_slot::ControlTag(redis_slot::ControlFamily::kRealmBoard, std::to_string(weekKey)) +
           (useFreePreset ? ":preset" : ":self");
}

std::string PlayerSeasonSystem::RealmLeaderboardMetaKey(uint32_t weekKey, bool useFreePreset) {
    return "wuxing:realm:lb_meta:" +
           redis_slot::ControlTag(redis_slot::ControlFamily::kRealmBoard, std::to_string(weekKey)) +
           (useFreePreset ? ":preset" : ":self");
}

int64_t PlayerSeasonSystem::RealmLeaderboardScore(const WuxingTowerLeaderboardEntry& entry) {
    constexpr int64_t kNotCleared = 999999;
    const int64_t rounds = entry.best_rounds() == 0u ? kNotCleared : std::min<int64_t>(entry.best_rounds(), kNotCleared);
    const int64_t secondsIntoWeek = seasonrules::SecondsIntoWeek(entry.achieved_ms());
    return (static_cast<int64_t>(entry.best_floor()) * 1000000 - rounds) * 1000000 + (999999 - secondsIntoWeek);
}

void PlayerSeasonSystem::OnTowerSettlementApplied(entt::entity player,
                                                  const PlayerSeasonComp& current,
                                                  uint64_t nowMs) {
    if (!tlsEcs.actorRegistry.valid(player) || !current.has_wuxing_tower()) {
        return;
    }
    const auto& tower = current.wuxing_tower();
    const uint32_t weekKey = seasonrules::WeekIndexAt(nowMs);
    if (const auto entry = BuildRealmLeaderboardEntry(player, tower, weekKey, tower.use_free_preset());
        entry.has_value()) {
        PublishRealmLeaderboardEntry(weekKey, *entry);
    }
}

void PlayerSeasonSystem::RepublishRealmLeaderboards(entt::entity player, uint64_t nowMs) {
    if (!tlsEcs.actorRegistry.valid(player)) {
        return;
    }
    const auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr || !seasonComp->has_wuxing_tower()) {
        return;
    }
    const uint32_t weekKey = seasonrules::WeekIndexAt(nowMs);
    for (const bool useFreePreset : {false, true}) {
        if (const auto entry = BuildRealmLeaderboardEntry(player, seasonComp->wuxing_tower(), weekKey, useFreePreset);
            entry.has_value()) {
            PublishRealmLeaderboardEntry(weekKey, *entry);
        }
    }
}

void PlayerSeasonSystem::StartRealmLeaderboardRefresh(muduo::net::EventLoop* loop) {
    if (loop == nullptr) {
        LOG_ERROR << "[WuxingRealmLB] StartRealmLeaderboardRefresh: loop is null";
        return;
    }
    StopRealmLeaderboardRefresh();
    gRealmLeaderboardLoop = loop;
    gRealmLeaderboardTimerId = loop->runEvery(kRealmLeaderboardRefreshIntervalSec, [] { RefreshRealmLeaderboards(); });
    gRealmLeaderboardTimerActive = true;
    RefreshRealmLeaderboards();
    LOG_INFO << "[WuxingRealmLB] Leaderboard refresh started, interval=" << kRealmLeaderboardRefreshIntervalSec << "s";
}

void PlayerSeasonSystem::StopRealmLeaderboardRefresh() {
    if (!gRealmLeaderboardTimerActive || gRealmLeaderboardLoop == nullptr) {
        return;
    }
    gRealmLeaderboardLoop->cancel(gRealmLeaderboardTimerId);
    gRealmLeaderboardTimerActive = false;
}

uint32_t PlayerSeasonSystem::PrepareWuxingTowerContext(entt::entity player,
                                                       uint64_t nowMs,
                                                       uint32_t battleConfigId,
                                                       WuxingTowerBattleContext& outContext,
                                                       uint32_t* outCharPresetId,
                                                       uint32_t* outPetPresetId) {
    (void)nowMs;
    outContext.Clear();
    if (outCharPresetId != nullptr) *outCharPresetId = 0u;
    if (outPetPresetId != nullptr) *outPetPresetId = 0u;
    if (!tlsEcs.actorRegistry.valid(player)) {
        return kEntityIsNull;
    }
    const auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr || !seasonComp->has_wuxing_tower()) {
        return kFeatureUnavailable;
    }
    const auto& tower = seasonComp->wuxing_tower();
    const uint32_t nodeKind = tower.current_node_kind();
    if (!HasPlayableRun(tower) || tower.pending_offer_sigil_ids_size() != 0 ||
        tower.pending_event_kind() != turnbattle::wuxing::kRealmEventNone ||
        !turnbattle::wuxing::IsRealmCombatNodeKind(nodeKind)) {
        return kFeatureUnavailable;
    }
    if (battleConfigId != turnbattle::wuxing::RealmNodeDungeonId(tower.current_floor(), nodeKind)) {
        return kInvalidParameter;
    }
    outContext.set_week_key(tower.run_week_key());
    outContext.set_run_id(tower.run_id());
    outContext.set_floor(tower.current_floor());
    outContext.set_leyline_element(static_cast<TournamentLeylineElement>(
        turnbattle::wuxing::TowerFloorLeylineElement(tower.run_week_key(), tower.current_floor())));
    outContext.set_realm_version(tower.realm_version());
    outContext.set_node_kind(nodeKind);
    outContext.set_use_free_preset(tower.use_free_preset());
    for (const uint32_t boonId : tower.active_sigil_ids()) {
        if (turnbattle::wuxing::IsValidRealmBoonId(boonId)) {
            outContext.add_active_sigil_ids(boonId);
        }
    }
    outContext.set_active_resonance_element(
        turnbattle::wuxing::ComputeActiveResonanceElement(outContext.active_sigil_ids()));
    if (tower.use_free_preset()) {
        const uint32_t charId = turnbattle::wuxing::IsValidFairCharPresetId(tower.character_preset_id())
            ? tower.character_preset_id()
            : turnbattle::wuxing::kDefaultFairCharPresetId;
        const uint32_t petId = turnbattle::wuxing::IsValidFairPetPresetId(tower.pet_preset_id())
            ? tower.pet_preset_id()
            : turnbattle::wuxing::kDefaultFairPetPresetId;
        if (outCharPresetId != nullptr) *outCharPresetId = charId;
        if (outPetPresetId != nullptr) *outPetPresetId = petId;
    }
    return kSuccess;
}

void PlayerSeasonSystem::EquipFormation(entt::entity player, uint64_t nowMs,
                                        const EquipWuxingFormationRequest& request,
                                        EquipWuxingFormationResponse& response) {
    response.Clear();
    const auto finish = [&](uint32_t err) {
        if (err != kSuccess) {
            response.mutable_error_message()->set_id(err);
        }
        response.set_equipped_formation_id(EquippedFormationId(player));
        (void)FillState(player, nowMs, *response.mutable_state());
    };
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        finish(kSeasonUnavailable);
        return;
    }
    if (!turnbattle::wuxing::IsValidFormationId(request.formation_id())) {
        finish(kInvalidParameter);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        finish(writableErr);
        return;
    }
    seasonComp->set_equipped_formation_id(request.formation_id());
    (void)gSeasonPersistFn(player);
    finish(kSuccess);
}

uint32_t PlayerSeasonSystem::TryEquipLinkedFormation(entt::entity player, uint32_t formationId) {
    if (!tlsEcs.actorRegistry.valid(player)) {
        return kEntityIsNull;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        return kSeasonUnavailable;
    }
    if (formationId == 0u || !turnbattle::wuxing::IsValidFormationId(formationId)) {
        return kInvalidParameter;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        return writableErr;
    }
    if (seasonComp->equipped_formation_id() == formationId) {
        return kSuccess;
    }
    seasonComp->set_equipped_formation_id(formationId);
    return kSuccess;
}

void PlayerSeasonSystem::ConfigureWuxingAffinity(entt::entity player, uint64_t nowMs,
                                                 const ConfigureWuxingAffinityRequest& request,
                                                 ConfigureWuxingAffinityResponse& response) {
    response.Clear();
    uint64_t goldSpent = 0ULL;
    const auto finish = [&](uint32_t err) {
        if (err != kSuccess) {
            response.mutable_error_message()->set_id(err);
        }
        response.set_wuxing_element(EffectiveWuxingElement(player));
        response.set_yinyang_stance(EffectiveYinYangStance(player));
        response.set_unlocked_wuxing_mask(EffectiveUnlockedWuxingMask(player));
        response.set_gold_spent(goldSpent);
        (void)FillState(player, nowMs, *response.mutable_state());
    };
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    const auto* levelComp = tlsEcs.actorRegistry.try_get<LevelComp>(player);
    if (seasonComp == nullptr || levelComp == nullptr) {
        finish(kSeasonUnavailable);
        return;
    }
    if ((request.wuxing_element() == 0u && request.yinyang_stance() == 0u) ||
        (request.wuxing_element() != 0u && !turnbattle::wuxing::IsValidWuxingElement(request.wuxing_element())) ||
        (request.yinyang_stance() != 0u && !turnbattle::wuxing::IsValidYinYangStance(request.yinyang_stance()))) {
        finish(kInvalidParameter);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        finish(writableErr);
        return;
    }

    const uint32_t targetElem =
        request.wuxing_element() != 0u ? request.wuxing_element() : EffectiveWuxingElement(player);
    const uint32_t targetStance =
        request.yinyang_stance() != 0u ? request.yinyang_stance() : EffectiveYinYangStance(player);
    const uint32_t effLevel = playerlevel::CappedLevel(levelComp->level());
    const uint32_t targetBit = turnbattle::wuxing::WuxingElementBit(targetElem);
    uint32_t persistedMask = ResolvePersistedUnlockedWuxingMask(player, *seasonComp);

    if (effLevel < turnbattle::wuxing::kWuxingUnlockFreeBelowLevel) {
        // 新手期（<30 级）：0 银两自由体验全部 5 行并改选初始本命五行，不额外刷满其余 4 位防 29 级套利。
        persistedMask = targetBit;
    } else if ((persistedMask & targetBit) == 0u) {
        constexpr int64_t kCost = static_cast<int64_t>(turnbattle::wuxing::kWuxingUnlockCostGold);
        if (!CurrencySystem::CanAffordGoldWithBind(player, kCost)) {
            finish(kAttributeGoldNotEnough);
            return;
        }
        if (const uint32_t deductErr = CurrencySystem::DeductGoldPreferBind(player, kCost); deductErr != kSuccess) {
            finish(deductErr);
            return;
        }
        goldSpent = turnbattle::wuxing::kWuxingUnlockCostGold;
        persistedMask |= targetBit;
    }

    if (goldSpent == 0ULL &&
        seasonComp->wuxing_element() == targetElem &&
        seasonComp->yinyang_stance() == targetStance &&
        seasonComp->unlocked_wuxing_mask() == persistedMask) {
        finish(kSuccess);
        return;
    }

    seasonComp->set_wuxing_element(targetElem);
    seasonComp->set_yinyang_stance(targetStance);
    seasonComp->set_unlocked_wuxing_mask(persistedMask);
    (void)gSeasonPersistFn(player);
    finish(kSuccess);
}

uint32_t PlayerSeasonSystem::TryApplyLinkedWuxingAffinity(entt::entity player,
                                                          uint32_t wuxingElement,
                                                          uint32_t yinyangStance) {
    if (wuxingElement == 0u && yinyangStance == 0u) {
        return kSuccess;
    }
    if (!tlsEcs.actorRegistry.valid(player)) {
        return kEntityIsNull;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    const auto* levelComp = tlsEcs.actorRegistry.try_get<LevelComp>(player);
    if (seasonComp == nullptr || levelComp == nullptr) {
        return kSeasonUnavailable;
    }
    if ((wuxingElement != 0u && !IsWuxingElementUnlockedForSwitch(player, wuxingElement)) ||
        (yinyangStance != 0u && !turnbattle::wuxing::IsValidYinYangStance(yinyangStance))) {
        return kInvalidParameter;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        return writableErr;
    }
    const uint32_t targetElem = wuxingElement != 0u ? wuxingElement : EffectiveWuxingElement(player);
    const uint32_t targetStance = yinyangStance != 0u ? yinyangStance : EffectiveYinYangStance(player);
    const uint32_t effLevel = playerlevel::CappedLevel(levelComp->level());
    const uint32_t persistedMask = effLevel < turnbattle::wuxing::kWuxingUnlockFreeBelowLevel
        ? turnbattle::wuxing::WuxingElementBit(targetElem)
        : ResolvePersistedUnlockedWuxingMask(player, *seasonComp);
    seasonComp->set_wuxing_element(targetElem);
    seasonComp->set_yinyang_stance(targetStance);
    seasonComp->set_unlocked_wuxing_mask(persistedMask);
    return kSuccess;
}

uint32_t PlayerSeasonSystem::GetWuxingTowerState(entt::entity player, uint64_t nowMs,
                                                 GetWuxingTowerStateResponse& response) {
    response.Clear();
    if (!tlsEcs.actorRegistry.valid(player)) {
        return kEntityIsNull;
    }
    if (const auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
        seasonComp != nullptr && seasonComp->has_wuxing_tower()) {
        const uint32_t weekKey = seasonrules::WeekIndexAt(nowMs);
        for (const bool useFreePreset : {false, true}) {
            RepublishStaleRealmLeaderboardEntry(player, seasonComp->wuxing_tower(), weekKey, useFreePreset);
        }
    }
    FillTowerState(player, nowMs, *response.mutable_state());
    return kSuccess;
}

void PlayerSeasonSystem::StartWuxingTowerRun(entt::entity player, uint64_t nowMs,
                                             StartWuxingTowerRunResponse& response) {
    StartWuxingTowerRunRequest defaultReq;
    StartWuxingTowerRun(player, nowMs, defaultReq, response);
}

void PlayerSeasonSystem::StartWuxingTowerRun(entt::entity player, uint64_t nowMs,
                                             const StartWuxingTowerRunRequest& request,
                                             StartWuxingTowerRunResponse& response) {
    response.Clear();
    const auto finish = [&](uint32_t err) {
        if (err != kSuccess) {
            response.mutable_error_message()->set_id(err);
        }
        FillTowerState(player, nowMs, *response.mutable_state());
    };
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        finish(kSeasonUnavailable);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        finish(writableErr);
        return;
    }

    uint32_t charPresetId = 0u;
    uint32_t petPresetId = 0u;
    if (request.use_free_preset()) {
        charPresetId = request.character_preset_id() == 0u
            ? turnbattle::wuxing::kDefaultFairCharPresetId
            : request.character_preset_id();
        petPresetId = request.pet_preset_id() == 0u
            ? turnbattle::wuxing::kDefaultFairPetPresetId
            : request.pet_preset_id();
        if (!turnbattle::wuxing::IsValidFairCharPresetId(charPresetId) ||
            !turnbattle::wuxing::IsValidFairPetPresetId(petPresetId)) {
            finish(kInvalidParameter);
            return;
        }
    }

    const uint32_t weekKey = seasonrules::WeekIndexAt(nowMs);
    auto* tower = seasonComp->mutable_wuxing_tower();
    // 有一局没打完时不许直接重开：面板还没拿到最新状态就点了开局，不能把打到一半的局冲掉。要重开先放弃。
    if (HasPlayableRun(*tower)) {
        finish(kInvalidParameter);
        return;
    }
    RotateTowerWeeklyStatsIfNeeded(*tower, weekKey);
    tower->set_realm_version(turnbattle::wuxing::kRealmV2Version);
    tower->set_run_week_key(weekKey);
    tower->set_run_active(true);
    tower->set_run_id(tower->run_id() + 1u);
    tower->set_run_seed(tlsRandom.Rand<uint64_t>(0u, std::numeric_limits<uint64_t>::max()));
    tower->set_current_floor(1u);
    tower->set_current_node_kind(turnbattle::wuxing::kRealmNodeNormal);
    tower->set_pending_event_kind(turnbattle::wuxing::kRealmEventNone);
    tower->set_event_reroll_count(0u);
    tower->set_route_choice_mask(0u);
    tower->set_use_free_preset(request.use_free_preset());
    tower->set_character_preset_id(charPresetId);
    tower->set_pet_preset_id(petPresetId);
    tower->set_run_total_rounds(0u);
    tower->clear_active_sigil_ids();
    tower->clear_pending_offer_sigil_ids();
    if (tower->revision() < std::numeric_limits<uint64_t>::max()) {
        tower->set_revision(tower->revision() + 1u);
    }
    (void)gSeasonPersistFn(player);
    finish(kSuccess);
}

void PlayerSeasonSystem::PickWuxingTowerSigil(entt::entity player, uint64_t nowMs,
                                              const PickWuxingTowerSigilRequest& request,
                                              PickWuxingTowerSigilResponse& response) {
    response.Clear();
    const auto finish = [&](uint32_t err) {
        if (err != kSuccess) {
            response.mutable_error_message()->set_id(err);
        }
        FillTowerState(player, nowMs, *response.mutable_state());
    };
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        finish(kSeasonUnavailable);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        finish(writableErr);
        return;
    }
    auto* tower = seasonComp->mutable_wuxing_tower();
    if (!HasPlayableRun(*tower) || request.expected_run_id() != tower->run_id()) {
        finish(kInvalidParameter);
        return;
    }
    const auto& offers = tower->pending_offer_sigil_ids();
    if (std::find(offers.begin(), offers.end(), request.sigil_id()) == offers.end()) {
        finish(kInvalidParameter);
        return;
    }
    tower->add_active_sigil_ids(request.sigil_id());
    tower->clear_pending_offer_sigil_ids();
    AdvanceToNextNode(*tower);
    if (tower->revision() < std::numeric_limits<uint64_t>::max()) {
        tower->set_revision(tower->revision() + 1u);
    }
    (void)gSeasonPersistFn(player);
    finish(kSuccess);
}

void PlayerSeasonSystem::AbandonWuxingTowerRun(entt::entity player, uint64_t nowMs,
                                               const AbandonWuxingTowerRunRequest& request,
                                               AbandonWuxingTowerRunResponse& response) {
    response.Clear();
    const auto finish = [&](uint32_t err) {
        if (err != kSuccess) {
            response.mutable_error_message()->set_id(err);
        }
        FillTowerState(player, nowMs, *response.mutable_state());
    };
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        finish(kSeasonUnavailable);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        finish(writableErr);
        return;
    }
    auto* tower = seasonComp->mutable_wuxing_tower();
    if (request.expected_run_id() != 0u && request.expected_run_id() != tower->run_id()) {
        finish(kInvalidParameter);
        return;
    }
    tower->set_run_active(false);
    tower->set_current_floor(1u);
    tower->set_current_node_kind(turnbattle::wuxing::kRealmNodeNormal);
    tower->set_pending_event_kind(turnbattle::wuxing::kRealmEventNone);
    tower->set_route_choice_mask(0u);
    tower->set_event_reroll_count(0u);
    tower->set_run_total_rounds(0u);
    tower->clear_active_sigil_ids();
    tower->clear_pending_offer_sigil_ids();
    if (tower->revision() < std::numeric_limits<uint64_t>::max()) {
        tower->set_revision(tower->revision() + 1u);
    }
    (void)gSeasonPersistFn(player);
    finish(kSuccess);
}

void PlayerSeasonSystem::ChooseWuxingRealmBranch(entt::entity player, uint64_t nowMs,
                                                 const ChooseWuxingRealmBranchRequest& request,
                                                 ChooseWuxingRealmBranchResponse& response) {
    response.Clear();
    const auto finish = [&](uint32_t err) {
        if (err != kSuccess) {
            response.mutable_error_message()->set_id(err);
        }
        FillTowerState(player, nowMs, *response.mutable_state());
    };
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        finish(kSeasonUnavailable);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        finish(writableErr);
        return;
    }
    auto* tower = seasonComp->mutable_wuxing_tower();
    if (!HasPlayableRun(*tower) || request.expected_run_id() != tower->run_id() ||
        tower->current_node_kind() != turnbattle::wuxing::kRealmNodeNeedBranch ||
        tower->pending_offer_sigil_ids_size() != 0 ||
        tower->pending_event_kind() != turnbattle::wuxing::kRealmEventNone ||
        (request.branch() != turnbattle::wuxing::kRealmBranchElite &&
         request.branch() != turnbattle::wuxing::kRealmBranchSpecial)) {
        finish(kInvalidParameter);
        return;
    }
    if (request.branch() == turnbattle::wuxing::kRealmBranchElite) {
        tower->set_current_node_kind(turnbattle::wuxing::kRealmNodeElite);
    } else {
        const bool isNode2 = tower->current_floor() <= 2u;
        tower->set_route_choice_mask(tower->route_choice_mask() | (isNode2 ? 1u : 2u));
        tower->set_current_node_kind(isNode2 ? turnbattle::wuxing::kRealmNodeEvent : turnbattle::wuxing::kRealmNodeRest);
        tower->set_pending_event_kind(isNode2 ? turnbattle::wuxing::kRealmEventEncounter : turnbattle::wuxing::kRealmEventRest);
    }
    if (tower->revision() < std::numeric_limits<uint64_t>::max()) {
        tower->set_revision(tower->revision() + 1u);
    }
    (void)gSeasonPersistFn(player);
    finish(kSuccess);
}

void PlayerSeasonSystem::ResolveWuxingRealmEvent(entt::entity player, uint64_t nowMs,
                                                 const ResolveWuxingRealmEventRequest& request,
                                                 ResolveWuxingRealmEventResponse& response) {
    response.Clear();
    const auto finish = [&](uint32_t err) {
        if (err != kSuccess) {
            response.mutable_error_message()->set_id(err);
        }
        FillTowerState(player, nowMs, *response.mutable_state());
    };
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        finish(kSeasonUnavailable);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        finish(writableErr);
        return;
    }
    auto* tower = seasonComp->mutable_wuxing_tower();
    if (!HasPlayableRun(*tower) || request.expected_run_id() != tower->run_id() ||
        tower->pending_offer_sigil_ids_size() != 0 ||
        (tower->pending_event_kind() != turnbattle::wuxing::kRealmEventEncounter &&
         tower->pending_event_kind() != turnbattle::wuxing::kRealmEventRest) ||
        (request.option_index() != 1u && request.option_index() != 2u)) {
        finish(kInvalidParameter);
        return;
    }

    // 非战斗节点做完抉择就算通过这一关：本周开的局记进本周首通位图（周榜只认战斗打到的关数）。
    const uint32_t currentWeekKey = seasonrules::WeekIndexAt(nowMs);
    if (tower->run_week_key() == currentWeekKey) {
        RotateTowerWeeklyStatsIfNeeded(*tower, currentWeekKey);
        tower->set_weekly_cleared_mask(tower->weekly_cleared_mask() | (1u << (tower->current_floor() - 1u)));
    }
    const std::vector<uint32_t> owned(tower->active_sigil_ids().begin(), tower->active_sigil_ids().end());
    const auto grantUnownedBoon = [&] {
        const uint32_t boonId = turnbattle::wuxing::RollRealmEncounterBoon(tower->run_seed(), owned);
        if (boonId != 0u) {
            tower->add_active_sigil_ids(boonId);
            response.set_granted_boon_id(boonId);
        }
    };
    const auto offerThreeBoons = [&] {
        const auto offers = RollOfferForCurrentNode(*tower, tower->event_reroll_count());
        tower->mutable_pending_offer_sigil_ids()->Assign(offers.begin(), offers.end());
    };

    const uint32_t eventKind = tower->pending_event_kind();
    tower->set_pending_event_kind(turnbattle::wuxing::kRealmEventNone);
    if (eventKind == turnbattle::wuxing::kRealmEventEncounter) {
        if (request.option_index() == 1u) {
            // 道缘寻策：免战获赠 1 枚未持有的灵品奇策，直接去下一关。
            grantUnownedBoon();
            AdvanceToNextNode(*tower);
        } else {
            // 五行悟道：给出三选一奇策（选完去下一关）。
            offerThreeBoons();
        }
    } else {
        // 第 4 关右路：秘境休整
        if (request.option_index() == 1u) {
            // 奇策淬炼升品：把指定的（没指定或升不了就取头一枚能升的）奇策升成同五行更高一档；全都升不了时赠 1 枚未持有的奇策。
            int targetIdx = -1;
            uint32_t upgradedId = 0u;
            for (int i = 0; i < tower->active_sigil_ids_size(); ++i) {
                const uint32_t boonId = tower->active_sigil_ids(i);
                const uint32_t candidate = turnbattle::wuxing::NextUpgradeBoonId(boonId, owned);
                if (candidate != 0u && (targetIdx < 0 || boonId == request.target_boon_id())) {
                    targetIdx = i;
                    upgradedId = candidate;
                }
            }
            if (targetIdx >= 0) {
                tower->set_active_sigil_ids(targetIdx, upgradedId);
                response.set_granted_boon_id(upgradedId);
            } else {
                grantUnownedBoon();
            }
            AdvanceToNextNode(*tower);
        } else {
            // 同源寻策：偏向持有最多的五行给出三选一，冲刺 3 同系共鸣。
            tower->set_event_reroll_count(tower->event_reroll_count() + 1u);
            offerThreeBoons();
        }
    }

    if (tower->revision() < std::numeric_limits<uint64_t>::max()) {
        tower->set_revision(tower->revision() + 1u);
    }
    (void)gSeasonPersistFn(player);
    finish(kSuccess);
}

void PlayerSeasonSystem::SaveBattleBuildBookmark(entt::entity player, uint64_t nowMs,
                                                 const SaveBattleBuildBookmarkRequest& request,
                                                 SaveBattleBuildBookmarkResponse& response) {
    response.Clear();
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        response.mutable_error_message()->set_id(kSeasonUnavailable);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        response.mutable_error_message()->set_id(writableErr);
        return;
    }
    const auto& src = request.bookmark();
    if (!turnbattle::wuxing::IsValidFormationId(src.formation_id())) {
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    std::string title;
    if (src.title().empty()) {
        title = localization::Encode(localization::kServerBookmarkDefaultTitle);
    } else {
        title = ClampUtf8Prefix(src.title(), kMaxBookmarkTextBytes);
        const auto nameRes = schemename::ValidateSchemeNameDetailed(
            title, schemename::GetNameFilter(), static_cast<uint32_t>(kMaxBookmarkTextBytes));
        if (nameRes == schemename::ValidateResult::kFilterUnavailable) {
            response.mutable_error_message()->set_id(kServiceUnavailable);
            return;
        }
        if (nameRes != schemename::ValidateResult::kOk) {
            response.mutable_error_message()->set_id(kInvalidParameter);
            return;
        }
    }

    SavedBattleBuildBookmark* target = nullptr;
    uint64_t maxId = 0u;
    for (auto& existing : *seasonComp->mutable_saved_builds()) {
        maxId = std::max(maxId, existing.bookmark_id());
        if (src.bookmark_id() != 0u && existing.bookmark_id() == src.bookmark_id()) {
            target = &existing;
        }
    }
    if (target == nullptr) {
        if (static_cast<uint32_t>(seasonComp->saved_builds_size()) >= EffectiveSavedBuildCapacity(*seasonComp)) {
            response.mutable_error_message()->set_id(kInvalidParameter);
            for (const auto& bm : seasonComp->saved_builds()) {
                CopyBookmarkToView(bm, *response.add_all_bookmarks());
            }
            return;
        }
        target = seasonComp->add_saved_builds();
        target->set_bookmark_id(maxId + 1u);
    }
    target->set_title(title);
    target->set_source_battle_id(src.source_battle_id());
    target->set_source_player_id(src.source_player_id());
    target->set_source_player_name(ClampUtf8Prefix(src.source_player_name(), kMaxBookmarkTextBytes));
    target->set_class_id(src.class_id());
    target->set_formation_id(src.formation_id());
    target->set_season_seal_id(src.season_seal_id());
    target->set_active_pet_table_id(src.active_pet_table_id());
    target->set_active_pet_name(ClampUtf8Prefix(src.active_pet_name(), kMaxBookmarkTextBytes));
    target->clear_skill_table_ids();
    for (int i = 0; i < src.skill_table_ids_size() && i < kMaxBookmarkSkills; ++i) {
        target->add_skill_table_ids(src.skill_table_ids(i));
    }
    target->clear_wuxing_sigil_ids();
    for (int i = 0; i < src.wuxing_sigil_ids_size() && i < kMaxBookmarkSigils; ++i) {
        if (turnbattle::wuxing::IsValidRealmBoonId(src.wuxing_sigil_ids(i))) {
            target->add_wuxing_sigil_ids(src.wuxing_sigil_ids(i));
        }
    }
    target->set_saved_at_ms(nowMs);
    target->set_pin_replay(src.pin_replay() && src.source_battle_id() != 0u);
    target->set_wuxing_element(
        turnbattle::wuxing::IsValidWuxingElement(src.wuxing_element()) ? src.wuxing_element() : 0u);
    target->set_yinyang_stance(
        turnbattle::wuxing::IsValidYinYangStance(src.yinyang_stance()) ? src.yinyang_stance() : 0u);

    (void)gSeasonPersistFn(player);
    CopyBookmarkToView(*target, *response.mutable_saved());
    for (const auto& bm : seasonComp->saved_builds()) {
        CopyBookmarkToView(bm, *response.add_all_bookmarks());
    }
}

void PlayerSeasonSystem::DeleteBattleBuildBookmark(entt::entity player, uint64_t nowMs,
                                                   const DeleteBattleBuildBookmarkRequest& request,
                                                   DeleteBattleBuildBookmarkResponse& response) {
    (void)nowMs;
    response.Clear();
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        response.mutable_error_message()->set_id(kSeasonUnavailable);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        response.mutable_error_message()->set_id(writableErr);
        return;
    }
    auto* list = seasonComp->mutable_saved_builds();
    int foundIdx = -1;
    for (int i = 0; i < list->size(); ++i) {
        if (list->Get(i).bookmark_id() == request.bookmark_id()) {
            foundIdx = i;
            break;
        }
    }
    if (foundIdx < 0) {
        response.mutable_error_message()->set_id(kInvalidParameter);
    } else {
        list->DeleteSubrange(foundIdx, 1);
        (void)gSeasonPersistFn(player);
    }
    for (const auto& bm : seasonComp->saved_builds()) {
        CopyBookmarkToView(bm, *response.add_all_bookmarks());
    }
}

void PlayerSeasonSystem::ExpandSavedBuildSlots(entt::entity player, uint64_t nowMs,
                                               const ExpandSavedBuildSlotsRequest& request,
                                               ExpandSavedBuildSlotsResponse& response) {
    response.Clear();
    response.set_max_capacity(kMaxSavedBuildCapacity);
    if (!tlsEcs.actorRegistry.valid(player)) {
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }
    const uint64_t clientRequestId = request.client_request_id();
    if (clientRequestId == 0u) {
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }
    const std::string fingerprint = ClientRequestFingerprint(request);
    ClientRequestResult first;
    const auto verdict = client_request_dedup::Check(
        player, clientRequestId, ClientRequestKind::kExpandSavedBuildSlots, fingerprint, first);
    if (verdict == ClientRequestVerdict::kMismatch) {
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }
    if (verdict == ClientRequestVerdict::kUnavailable) {
        response.mutable_error_message()->set_id(kServiceUnavailable);
        return;
    }
    if (verdict == ClientRequestVerdict::kReplay) {
        response.set_replayed(true);
        response.set_new_capacity(first.buildBookmarkNewCapacity);
        response.set_spent_diamond(first.buildBookmarkSpentDiamond);
        response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
        GetSeasonStateResponse stateResp;
        if (GetState(player, nowMs, stateResp) == kSuccess) {
            *response.mutable_state() = std::move(*stateResp.mutable_state());
        }
        return;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        response.mutable_error_message()->set_id(kSeasonUnavailable);
        return;
    }
    if (const uint32_t writableErr = CheckWritable(player); writableErr != kSuccess) {
        response.mutable_error_message()->set_id(writableErr);
        return;
    }
    const uint32_t curCap = EffectiveSavedBuildCapacity(*seasonComp);
    if (curCap >= kMaxSavedBuildCapacity) {
        response.mutable_error_message()->set_id(kSeasonBuildBookmarkMaxExpanded);
        response.set_new_capacity(curCap);
        response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
        return;
    }
    const uint64_t expandPrice = UtilityExpandRule().saved_build_expand_price_diamond();
    // 价格 0 = 当前不卖,先于比对拒绝:客户端也报 0 时不能白送。
    if (expandPrice == 0u || request.expected_capacity() != curCap ||
        request.expected_price_diamond() != expandPrice) {
        response.mutable_error_message()->set_id(kSeasonBuildBookmarkPriceChanged);
        response.set_new_capacity(curCap);
        response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
        return;
    }
    if (const uint32_t err = CurrencySystem::DeductCurrency(
            player, kCurrencyDiamond, static_cast<int64_t>(expandPrice), TX_BUILD_BOOKMARK_EXPAND, clientRequestId);
        err != kSuccess) {
        response.mutable_error_message()->set_id(err);
        response.set_new_capacity(curCap);
        response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
        return;
    }
    const uint32_t nextCap = std::min(kMaxSavedBuildCapacity, curCap + kSavedBuildExpandStep);
    seasonComp->set_extra_saved_build_slots(nextCap - kBaseSavedBuildCapacity);
    ClientRequestResult rec;
    rec.buildBookmarkNewCapacity = nextCap;
    rec.buildBookmarkSpentDiamond = expandPrice;
    client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kExpandSavedBuildSlots, fingerprint, rec);
    (void)gSeasonPersistFn(player);
    LOG_INFO << "[PlayerSeason] metric=saved_build_slots_expanded player_id=" << tlsEcs.GetPlayerId(player)
             << " before=" << curCap << " after=" << nextCap
             << " spent_diamond=" << expandPrice
             << " client_request_id=" << clientRequestId;
    response.set_new_capacity(nextCap);
    response.set_spent_diamond(expandPrice);
    response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
    GetSeasonStateResponse stateResp;
    if (GetState(player, nowMs, stateResp) == kSuccess) {
        *response.mutable_state() = std::move(*stateResp.mutable_state());
    }
}

void PlayerSeasonSystem::SetPersistForTest(PersistFn fn) {
    gSeasonPersistFn = fn == nullptr ? &PlayerLifecycleSystem::SavePlayerForAssetCommit : fn;
}

uint32_t PlayerSeasonSystem::RerollWuxingTowerOffersByAd(entt::entity player, uint32_t expectedRunIdLow32,
                                                         std::vector<uint32_t>& outOffers, bool dryRun) {
    outOffers.clear();
    if (!tlsEcs.actorRegistry.valid(player)) {
        return kEntityIsNull;
    }
    auto* seasonComp = tlsEcs.actorRegistry.try_get<PlayerSeasonComp>(player);
    if (seasonComp == nullptr) {
        return kSeasonUnavailable;
    }
    if (!HasPlayableRun(seasonComp->wuxing_tower()) ||
        seasonComp->wuxing_tower().pending_offer_sigil_ids_size() == 0) {
        return kInvalidParameter;
    }
    auto* tower = seasonComp->mutable_wuxing_tower();
    if (expectedRunIdLow32 != 0u && static_cast<uint32_t>(tower->run_id()) != expectedRunIdLow32) {
        return kInvalidParameter;
    }
    // M-7 硬闸：每局幻境（按 run_id）最多允许激励视频重随 1 次，杜绝反复 SL。
    if (tower->ad_reroll_used_run_id() == tower->run_id()) {
        return kRewardedAdDailyLimitReached;
    }
    const uint32_t rerollCount = tower->event_reroll_count() + 1u;
    outOffers = RollOfferForCurrentNode(*tower, rerollCount);
    if (outOffers.empty()) {
        return kSeasonUnavailable;
    }
    if (dryRun) {
        return kSuccess;
    }
    tower->set_event_reroll_count(rerollCount);
    tower->set_ad_reroll_used_run_id(tower->run_id());
    tower->mutable_pending_offer_sigil_ids()->Assign(outOffers.begin(), outOffers.end());
    if (tower->revision() < std::numeric_limits<uint64_t>::max()) {
        tower->set_revision(tower->revision() + 1u);
    }
    (void)gSeasonPersistFn(player);
    return kSuccess;
}

void PlayerSeasonSystem::SetRealmLeaderboardPublishForTest(RealmLeaderboardPublishFn fn) {
    gRealmLeaderboardPublishFn = fn == nullptr ? &PublishRealmLeaderboardEntryToRedis : fn;
}

void PlayerSeasonSystem::ResetTowerLeaderboardForTest() {
    tlsRealmLeaderboards = {};
}
