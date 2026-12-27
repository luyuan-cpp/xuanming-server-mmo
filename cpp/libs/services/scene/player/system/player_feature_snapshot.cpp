#include "player_feature_snapshot.h"

#include <algorithm>
#include <limits>
#include <set>
#include <utility>

#include "muduo/base/Logging.h"
#include "thread_context/ecs_context.h"
#include "localization/server_text_ids.h"
#include "modules/bag/bag_service.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/condition/condition_util.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "proto/common/component/battle_comp.pb.h"  // InBattleComp:回合制战斗在途拒绝整理背包
#include "proto/common/rollback/transaction_log.pb.h"
#include "modules/mission/comp/mission_comp.h"
#include "proto/common/component/currency_comp.pb.h"
#include "proto/scene/player_activity.pb.h"
#include "proto/scene/player_bag.pb.h"
#include "proto/scene/player_mission.pb.h"
#include "table/code/condition_table.h"
#include "table/code/item_table.h"
#include "table/code/mission_table.h"
#include "table/proto/tip/bag_error_tip.pb.h"     // kBagTemporary* / kBagAddItemBagFull:临时格取回
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/mission_error_tip.pb.h"
#include "services/scene/player/system/client_request_ledger.h"
#include "services/scene/player/system/player_equip.h"
#include "services/scene/player/system/player_lifecycle.h" // IsPlayerFrozen:临时格取回的交接冻结闸
#include "services/scene/player/system/player_mutability.h"
#include "services/scene/player/system/player_mission.h"
#include "services/scene/player/system/player_activity_schedule.h"
#include "services/scene/player/system/player_activity.h"
#include "services/scene/player/system/player_festival_beast.h"
#include "services/scene/player/system/player_travel_pass.h"
#include "services/scene/player/system/utility_expand_rule.h"
#include "engine/core/time/system/time.h"

namespace {

bool CanSortBagType(uint32_t bagType)
{
    return bagType == kInventory || bagType == kWarehouse;
}

void FillMission(entt::entity player, uint64_t nowMs, uint32_t missionId, uint32_t scope, const MissionsComp* missions,
                 const MissionTable* row, PlayerMissionInfo& out)
{
    out.set_mission_id(missionId);
    out.set_scope(scope);
    out.set_configured(row != nullptr);
    const MissionComp* active = nullptr;
    if (missions != nullptr)
    {
        const auto it = missions->GetMissionList().missions().find(missionId);
        if (it != missions->GetMissionList().missions().end()) active = &it->second;
        if (missions->IsClaimable(missionId)) out.set_status(PLAYER_MISSION_CLAIMABLE);
        else if (missions->IsComplete(missionId)) out.set_status(PLAYER_MISSION_COMPLETED);
        else if (active != nullptr)
        {
            const bool failed = active->status() == MissionComp::E_MISSION_TIME_OUT ||
                                active->status() == MissionComp::E_MISSION_FAILD;
            out.set_status(failed ? PLAYER_MISSION_FAILED : PLAYER_MISSION_ACTIVE);
        }
    }

    out.set_can_accept(false);
    out.set_can_claim(false);
    if (row == nullptr) {
        out.set_unavailable_reason(localization::Encode(localization::kServerMissionConfigUnavailable));
        return;
    }
    const auto accept = PlayerMissionSystem::CheckAccept(player, scope, missionId, nowMs);
    const auto claim = PlayerMissionSystem::CheckClaim(player, scope, missionId);
    out.set_can_accept(out.status() == PLAYER_MISSION_NOT_ACCEPTED && accept == kSuccess);
    out.set_can_claim(out.status() == PLAYER_MISSION_CLAIMABLE && claim == kSuccess);
    if (!out.can_accept() && !out.can_claim()) {
        if (out.status() == PLAYER_MISSION_ACTIVE) out.set_unavailable_reason(localization::Encode(localization::kServerMissionCompleteToClaim));
        else if (out.status() == PLAYER_MISSION_COMPLETED) out.set_unavailable_reason(localization::Encode(localization::kServerMissionCompleted));
        else if (out.status() == PLAYER_MISSION_FAILED) out.set_unavailable_reason(localization::Encode(localization::kServerMissionFailed));
        else if (out.status() == PLAYER_MISSION_CLAIMABLE) out.set_unavailable_reason(localization::Encode(localization::kServerMissionCannotClaimNow));
        else if (accept == kMissionTypeAlreadyExists) out.set_unavailable_reason(localization::Encode(localization::kServerMissionSameTypeActive));
        else if (row->mission_type() == 2) {
            PlayerActivityInfo schedule;
            PlayerActivityScheduleSystem::BuildInfo(missionId, nowMs, schedule);
            out.set_unavailable_reason(schedule.unavailable_reason());
        }
        else if (accept == kServiceUnavailable) out.set_unavailable_reason(localization::Encode(localization::kServerMissionFeatureNotOpen));
        else out.set_unavailable_reason(localization::Encode(localization::kServerMissionCannotAccept));
    }
    out.set_mission_type(row->mission_type());
    out.set_mission_sub_type(row->mission_sub_type());
    out.set_reward_id(row->reward_id());
    out.set_auto_reward(row->auto_reward() != 0);

    // 进度槽与原始目标索引一致，缺失条件不能挤占后续目标的进度。
    for (int index = 0; index < row->condition_id_size(); ++index)
    {
        const uint32_t conditionId = row->condition_id(index);
        auto* objective = out.add_objectives();
        objective->set_objective_index(static_cast<uint32_t>(index));
        objective->set_condition_id(conditionId);
        const auto [condition, lookupResult] = ConditionTableManager::Instance().FindByIdSilent(conditionId);
        if (condition == nullptr) continue;
        const uint32_t overrideTarget = index < row->target_count_size() ? row->target_count(index) : 0;
        const uint32_t target = overrideTarget > 0 ? overrideTarget : condition->target_count();
        const uint32_t progress = active != nullptr && index < active->progress_size()
            ? active->progress(index) : 0;
        objective->set_category(condition->condition_category());
        objective->set_target(target);
        objective->set_progress(progress);
        // 已完成记录没有历史计数；不伪造计数，完成位单独表达。
        objective->set_completed(out.status() == PLAYER_MISSION_COMPLETED ||
            out.status() == PLAYER_MISSION_CLAIMABLE ||
            (active != nullptr && condition_util::IsFulfilled(conditionId, progress, overrideTarget)));
    }
}

// 人物背包里每种物品被预留占住的数量(战斗道具预留,docs/design/battle-item-reservation.md),按 config_id 升序。
// 只读,经 BagService::HeldCount 问(读缺失按没有预留)。只列背包里此刻有的配置号,数量不超过这种物品的可计数总量:
// 给玩家看的是「包里这几样有多少动不了」,预留里多出来的部分(不变量被破坏时才会有)没有可标的格子。
void FillHeldItems(entt::entity player, const Bag& inventory, BagInfo& out)
{
    std::set<uint32_t> configIds;
    inventory.ForEachItem([&configIds](Guid, const ItemComp& item) { configIds.insert(item.config_id()); });
    for (const uint32_t configId : configIds)
    {
        const uint64_t held = BagService::HeldCount(player, inventory, configId);
        if (held == 0) continue;
        auto* line = out.add_held_items();
        line->set_config_id(configId);
        line->set_count(std::min<uint64_t>(held, inventory.GetTotalItemCount(configId)));
    }
}

// 仓库下一次扩容加几格、多少灵石。快照里的报价与购买时的核对都走这里;到上限或当前不卖时两项都是 0。
struct WarehouseExpandOffer
{
    uint32_t slots = 0;
    uint64_t priceDiamond = 0;
};

WarehouseExpandOffer NextWarehouseExpand(uint32_t capacity)
{
    const auto rule = UtilityExpandRule();
    if (capacity >= PlayerBagSystem::kWarehouseMaxExpandedCapacity || rule.warehouse_expand_slots() == 0u ||
        rule.warehouse_expand_price_diamond() == 0u)
    {
        return {};
    }
    return {std::min<uint32_t>(rule.warehouse_expand_slots(), PlayerBagSystem::kWarehouseMaxExpandedCapacity - capacity),
            rule.warehouse_expand_price_diamond()};
}

} // namespace

uint32_t PlayerBagSystem::BuildSnapshot(entt::entity player, uint32_t bagType, BagInfo& out)
{
    out.Clear();
    if (!tlsEcs.actorRegistry.valid(player)) return kThisEntityIsInvalid;
    if (bagType >= kBagTypeCount) return kInvalidParameter;
    const auto* bags = tlsEcs.actorRegistry.try_get<PlayerBagsComp>(player);
    if (bags == nullptr) return kServiceUnavailable;
    const auto& bag = bags->bags[bagType];
    if (!bag.IsLayerConsistent() || bag.Capacity() > std::numeric_limits<uint32_t>::max())
        return kInvalidTableData;

    auto* layout = out.mutable_layout();
    layout->set_bag_type(bagType);
    layout->set_capacity(static_cast<uint32_t>(bag.Capacity()));
    layout->set_can_sort(CanSortBagType(bagType));
    bag.ForEachItem([player, bags, &out, layout, &bag](Guid guid, const ItemComp& item) {
        auto* info = out.add_items();
        info->set_item_id(guid);
        info->set_config_id(item.config_id());
        info->set_count(item.size());
        const auto [row, lookupResult] = ItemTableManager::Instance().FindByIdSilent(item.config_id());
        if (row != nullptr)
        {
            info->set_max_stack(row->max_stack_size());
            info->set_equip_kind(row->equip_kind());
        }
        // 名称 / 描述 / 图标 / 佩戴要求 / 属性行(BagItemInfo 6–13 号字段)。客户端不加载配表,
        // 装备 tooltip 上的每一个字都来自这里;上限按当前表现查,所以改表后下一次开包就生效。
        PlayerEquipSystem::FillItemDisplay(item, *info);
        if (info->has_enhance_next()) {
            const auto& next = info->enhance_next();
            const bool hasPrimary = next.material_config_id() != 0 && next.material_count() > 0;
            const bool hasExtra = next.extra_material_config_id() != 0 && next.extra_material_count() > 0;
            bool hasEnoughTotal = true;
            bool needsBound = false;
            if (hasPrimary) {
                const uint64_t tradableAvail =
                    BagService::RemovableTradableCount(player, bags->bags[kInventory], next.material_config_id());
                const uint64_t totalAvail =
                    BagService::RemovableCount(player, bags->bags[kInventory], next.material_config_id());
                info->mutable_enhance_next()->set_tradable_material_available(tradableAvail);
                if (totalAvail < next.material_count()) hasEnoughTotal = false;
                if (tradableAvail < next.material_count()) needsBound = true;
            }
            if (hasExtra) {
                const uint64_t extraTradableAvail =
                    BagService::RemovableTradableCount(player, bags->bags[kInventory], next.extra_material_config_id());
                const uint64_t extraTotalAvail =
                    BagService::RemovableCount(player, bags->bags[kInventory], next.extra_material_config_id());
                info->mutable_enhance_next()->set_tradable_extra_material_available(extraTradableAvail);
                if (extraTotalAvail < next.extra_material_count()) hasEnoughTotal = false;
                if (extraTradableAvail < next.extra_material_count()) needsBound = true;
            }
            if (!item.bound() && (hasPrimary || hasExtra) && hasEnoughTotal && needsBound) {
                info->mutable_enhance_next()->set_will_bind_on_enhance(true);
            }
        }
        auto* slot = layout->add_slots();
        slot->set_slot(bag.GetItemPosByGuid(guid));
        slot->set_item_id(guid);
        const auto footprint = bag.GetItemFootprintByGuid(guid);
        slot->set_width(footprint.width);
        slot->set_height(footprint.height);
    });
    std::sort(out.mutable_items()->begin(), out.mutable_items()->end(),
        [](const BagItemInfo& left, const BagItemInfo& right) { return left.item_id() < right.item_id(); });
    std::sort(layout->mutable_slots()->begin(), layout->mutable_slots()->end(),
        [](const BagSlotInfo& left, const BagSlotInfo& right) { return left.slot() < right.slot(); });
    // 装备栏额外下发槽位定义(含空槽):客户端据此画出栏位、在空槽上显示部位名。
    // 必须在 set_capacity 与上面填完 slots 之后调 —— 它只下发槽号在容量内的槽,
    // 并且没有部位名的槽只在被占用时才下发(占用关系读 layout.slots)。
    if (bagType == kEquipment) PlayerEquipSystem::FillEquipSlots(*layout);
    // 人物背包额外下发被战斗道具预留占住的数量:客户端标出「战斗结算中」,选物品交易时只让选没被占住的部分。
    if (bagType == kInventory) FillHeldItems(player, bag, out);
    if (bagType == kWarehouse)
    {
        const auto offer = NextWarehouseExpand(layout->capacity());
        out.set_next_expand_slots(offer.slots);
        out.set_next_expand_price_diamond(offer.priceDiamond);
    }
    if (const auto* currency = tlsEcs.actorRegistry.try_get<CurrencyComp>(player))
        out.mutable_currency()->CopyFrom(*currency);
    return kSuccess;
}

uint32_t PlayerBagSystem::Sort(entt::entity player, uint32_t bagType, BagInfo& out, bool& changed)
{
    out.Clear();
    changed = false;
    if (!tlsEcs.actorRegistry.valid(player)) return kThisEntityIsInvalid;
    if (!CanSortBagType(bagType)) return kInvalidParameter;
    auto* bags = tlsEcs.actorRegistry.try_get<PlayerBagsComp>(player);
    if (bags == nullptr) return kServiceUnavailable;
    auto& bag = bags->bags[bagType];
    if (!bag.IsLayerConsistent()) return kInvalidTableData;
    // 回合制战斗在途拒绝整理(moba-battle-target-architecture.md 红线 2)。
    // 整理会合并堆并退役一批 item_uuid,而结算扣除的流水正是按 item_uuid 关联的;
    // 战斗中整理会让"快照那一刻的实例集合"与结算落地时的对不上。
    if (tlsEcs.actorRegistry.any_of<InBattleComp>(player))
    {
        return kInvalidParameter;
    }

    // 跨节点交接冻结闸不在这里:它在 BagService::MergeAndCompact 开头(所有整理入口共用,先于任何改动),
    // 冻结中同样回 kInvalidParameter;回归用例 PlayerFeatureSnapshotTest.FrozenSortKeepsSourceLayoutUnchanged。
    const uint32_t result = BagService::SortByPlayerRequest(player, bag, &changed);
    if (result != kSuccess) return result;
    return BuildSnapshot(player, bagType, out);
}

uint32_t PlayerBagSystem::RetrieveTemporary(entt::entity player, uint64_t itemId, bool takeAll)
{
    if (!tlsEcs.actorRegistry.valid(player)) return kThisEntityIsInvalid;
    // 纯参数校验先于状态校验:两样都给或都不给永远不可能成功,不该被报成「稍后再试」。
    if ((itemId != 0) == takeAll) return kInvalidParameter;
    auto* bags = tlsEcs.actorRegistry.try_get<PlayerBagsComp>(player);
    if (bags == nullptr) return kServiceUnavailable;
    const auto& temporary = bags->bags[kTemporary];
    if (!temporary.IsLayerConsistent() || !bags->bags[kInventory].IsLayerConsistent()) return kInvalidTableData;
    // 只拦交接冻结:冻结中改了也不会存盘(BagService 那一道只是兜底)。
    // **战斗中放行**(2026-11-06 评审修正):两包都放不下而整笔延后的那一局,InBattleComp 要等结算应用并确认提交之后
    // 才摘(CompleteInboxSettlement)。战斗中也拒的话,玩家在冻结到期之前取不回、腾不出位置,延后的结算就一直补不上。
    // 放行是安全的:人物背包只进不出(冻结清单「只增不减,方向安全」),战斗快照与结算扣消耗都只看人物背包,
    // 结算按持有夹紧时持有只会更多、不会少扣;临时格不参战;人物背包里已有的实例一个都不退役(整理在局中拒,正因为它会)。
    if (PlayerLifecycleSystem::IsPlayerFrozen(player))
        return kBagTemporaryRetrieveBusy;

    std::vector<Guid> guids;
    if (takeAll)
    {
        // 按入包先后(ItemStore::ForEach 的实例序):全或无,顺序只决定落在哪几格、先灌哪一堆,结果确定。
        temporary.ForEachItem([&guids](Guid guid, const ItemComp&) { guids.push_back(guid); });
        if (guids.empty()) return kSuccess; // 重发的「全部取回」在第一次已经成功时落到这里:什么都不动
    }
    else
    {
        // 「上一次其实已经取回、回包丢了」的重发也落在这里:东西已经在人物背包,两个包都不动。
        if (!temporary.ContainsGuid(itemId)) return kBagTemporaryItemNotFound;
        guids.push_back(itemId);
    }
    // 取回成功之后的收件箱唤醒不在这里:BagService 的出包入口统一发「腾位通知」(bag_service.h),
    // RetrieveFromTemporary 成功即按临时格通知一次,与使用、寄出、整理等别的腾位方式同一个出口(§6.6「腾位唤醒」)。
    const uint32_t result = BagService::RetrieveFromTemporary(player, guids);
    if (result == kSuccess)
    {
        return kSuccess;
    }
    // 人物背包放不下是玩家随手能触发的常规拒绝:换成这个入口自己的码,客户端提示腾位或改成一件一件取。
    return result == kBagAddItemBagFull ? uint32_t{kBagTemporaryRetrieveBagFull} : result;
}

void PlayerBagSystem::ExpandCapacity(entt::entity player, const ExpandBagCapacityRequest& request,
                                     ExpandBagCapacityResponse& response)
{
    response.Clear();
    response.set_max_capacity(kWarehouseMaxExpandedCapacity);
    if (!tlsEcs.actorRegistry.valid(player))
    {
        response.mutable_error_message()->set_id(kThisEntityIsInvalid);
        return;
    }
    const uint64_t clientRequestId = request.client_request_id();
    if (clientRequestId == 0u || request.bag_type() != kWarehouse)
    {
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }
    const std::string fingerprint = ClientRequestFingerprint(request);
    ClientRequestResult first;
    const auto verdict = client_request_dedup::Check(
        player, clientRequestId, ClientRequestKind::kExpandBagCapacity, fingerprint, first);
    if (verdict == ClientRequestVerdict::kMismatch)
    {
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }
    if (verdict == ClientRequestVerdict::kUnavailable)
    {
        response.mutable_error_message()->set_id(kServiceUnavailable);
        return;
    }
    if (verdict == ClientRequestVerdict::kReplay)
    {
        response.set_replayed(true);
        response.set_new_capacity(first.bagExpandNewCapacity);
        response.set_spent_diamond(first.bagExpandSpentDiamond);
        response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
        if (BuildSnapshot(player, kWarehouse, *response.mutable_bag()) != kSuccess)
        {
            response.clear_bag();
        }
        return;
    }
    auto* bags = tlsEcs.actorRegistry.try_get<PlayerBagsComp>(player);
    if (bags == nullptr)
    {
        response.mutable_error_message()->set_id(kServiceUnavailable);
        return;
    }
    if (tlsEcs.actorRegistry.any_of<InBattleComp>(player) || !player_mutability::IsPlayerMutable(player))
    {
        response.mutable_error_message()->set_id(kBagTemporaryRetrieveBusy);
        return;
    }
    auto& warehouse = bags->bags[kWarehouse];
    if (!warehouse.IsLayerConsistent())
    {
        response.mutable_error_message()->set_id(kInvalidTableData);
        return;
    }
    const uint32_t currentCap = static_cast<uint32_t>(warehouse.Capacity());
    if (currentCap >= kWarehouseMaxExpandedCapacity)
    {
        response.mutable_error_message()->set_id(kBagExpandMaxReached);
        response.set_new_capacity(currentCap);
        response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
        return;
    }
    const auto offer = NextWarehouseExpand(currentCap);
    // 报价 0 = 当前不卖,先于比对拒绝:客户端也报 0 时不能白送。
    if (offer.priceDiamond == 0u || request.expected_capacity() != currentCap ||
        request.expected_price_diamond() != offer.priceDiamond)
    {
        response.mutable_error_message()->set_id(kBagExpandPriceChanged);
        response.set_new_capacity(currentCap);
        response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
        return;
    }
    // 仓库扩容仅扣真实充值灵石（CURRENCY_TYPE_DIAMOND=1），严禁绑定灵石替扣。
    if (const uint32_t err = CurrencySystem::DeductCurrency(
            player, kCurrencyDiamond, static_cast<int64_t>(offer.priceDiamond), TX_BAG_EXPAND, clientRequestId);
        err != kSuccess)
    {
        response.mutable_error_message()->set_id(err);
        response.set_new_capacity(currentCap);
        response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
        return;
    }
    warehouse.ExpandCapacity(offer.slots);
    const uint32_t newCap = static_cast<uint32_t>(warehouse.Capacity());
    ClientRequestResult rec;
    rec.bagExpandNewCapacity = newCap;
    rec.bagExpandSpentDiamond = offer.priceDiamond;
    client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kExpandBagCapacity, fingerprint, rec);
    (void)PlayerLifecycleSystem::SavePlayerForAssetCommit(player);
    LOG_INFO << "[PlayerBag] metric=warehouse_expanded player_id=" << tlsEcs.GetPlayerId(player)
             << " before=" << currentCap << " after=" << newCap
             << " spent_diamond=" << offer.priceDiamond
             << " client_request_id=" << clientRequestId;
    response.set_new_capacity(newCap);
    response.set_spent_diamond(offer.priceDiamond);
    response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
    if (BuildSnapshot(player, kWarehouse, *response.mutable_bag()) != kSuccess)
    {
        response.clear_bag();
    }
}

uint32_t PlayerMissionReadSystem::BuildList(entt::entity player, GetMissionListResponse& out)
{
    out.Clear();
    if (!tlsEcs.actorRegistry.valid(player)) return kThisEntityIsInvalid;
    const auto* container = tlsEcs.actorRegistry.try_get<MissionsContainerComp>(player);
    if (container == nullptr)
    {
        LOG_ERROR << "[PlayerMission] Missing persistent MissionsContainerComp, rejecting mission list read, entity="
                  << entt::to_integral(player);
        return kServiceUnavailable;
    }
    std::set<std::pair<uint32_t, uint32_t>> keys;
    for (const auto& row : MissionTableManager::Instance().FindAll().data())
        keys.emplace(MissionListComp::kPlayerMission, row.id());
    for (const auto& [scope, missions] : container->map)
    {
        for (const auto& [id, mission] : missions.GetMissionList().missions()) keys.emplace(scope, id);
        for (const auto& [id, bitIndex] : MissionBitMap)
            if (missions.IsComplete(id) || missions.IsClaimable(id)) keys.emplace(scope, id);
        for (const auto id : missions.GetUnmappedClaimableIds()) keys.emplace(scope, id);
    }
    for (const auto& [scope, id] : keys)
    {
        const auto [row, lookupResult] = MissionTableManager::Instance().FindByIdSilent(id);
        FillMission(player, TimeSystem::NowMillisecondsUTC(), id, scope, container->Get(scope), row, *out.add_missions());
    }
    out.set_state_persistent(true);
    return kSuccess;
}

uint32_t PlayerActivityReadSystem::BuildList(entt::entity player, uint64_t serverTimeMs,
                                           GetActivityListResponse& out)
{
    out.Clear();
    if (!tlsEcs.actorRegistry.valid(player)) return kThisEntityIsInvalid;
    if (!tlsEcs.actorRegistry.all_of<MissionsContainerComp>(player))
    {
        LOG_ERROR << "[PlayerActivity] Missing persistent MissionsContainerComp, rejecting activity list read, entity="
                  << entt::to_integral(player);
        return kServiceUnavailable;
    }
    out.set_server_time_ms(serverTimeMs);
    if (const auto result = PlayerActivitySystem::BuildVitality(player, serverTimeMs, *out.mutable_vitality()); result != kSuccess)
        return result;
    const auto* missions = tlsEcs.actorRegistry.get<MissionsContainerComp>(player).Get(MissionListComp::kPlayerMission);
    for (const auto& row : MissionTableManager::Instance().FindAll().data())
    {
        if (row.mission_type() != 2) continue;
        auto* info = out.add_activities();
        const auto scheduleResult = PlayerActivityScheduleSystem::BuildInfo(row.id(), serverTimeMs, *info);
        if (scheduleResult != kSuccess) {
            // 保留目录身份以解释异常配置，不能把清空后的 id=0 伪装成新活动。
            info->set_activity_id(row.id());
            info->set_mission_id(row.id());
            continue;
        }
        // 现有任务不可重复接取；这里的次数是每角色终身一次，绝不是每日目标计数。
        info->set_completion_count_known(missions != nullptr);
        info->set_completed_count(missions != nullptr && missions->IsComplete(row.id()) ? 1 : 0);
        info->set_completion_limit(1);
        info->set_completion_period(localization::Encode(localization::kServerActivityPeriodOncePerChar));
        if (const auto rewardResult = PlayerActivitySystem::FillRewardDisplay(row.reward_id(), *info); rewardResult != kSuccess) {
            info->set_unavailable_reason(localization::Encode(localization::kServerActivityRewardConfigInvalid));
            info->set_can_participate(false);
            continue;
        }
        const auto acceptance = PlayerMissionSystem::CheckAccept(
            player, MissionListComp::kPlayerMission, row.id(), serverTimeMs);
        info->set_can_participate(info->status() == PLAYER_ACTIVITY_OPEN && acceptance == kSuccess);
        if (info->status() == PLAYER_ACTIVITY_OPEN && !info->can_participate()) {
            if (acceptance == kMissionIdRepeated || acceptance == kMissionAlreadyCompleted)
                info->set_unavailable_reason(localization::Encode(localization::kServerActivityCheckMissionPage));
            else if (acceptance == kMissionTypeAlreadyExists)
                info->set_unavailable_reason(localization::Encode(localization::kServerActivityFinishSameTypeMission));
            else info->set_unavailable_reason(localization::Encode(localization::kServerActivityConditionNotMet));
        }
    }
    PlayerFestivalBeastSystem::AppendActivityCatalogEntry(player, serverTimeMs, out);
    PlayerTravelPassSystem::AppendActivityCatalogEntries(player, serverTimeMs, out);
    std::sort(out.mutable_activities()->begin(), out.mutable_activities()->end(),
        [](const PlayerActivityInfo& left, const PlayerActivityInfo& right) {
            return left.activity_id() < right.activity_id();
        });
    return kSuccess;
}
