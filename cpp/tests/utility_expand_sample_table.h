// utility_expand_sample_table.h — 便利扩容单测自带的价目(UtilityExpandRule),正式表调价不影响这些测试。
// 各项价格故意互不相同:哪一处又把数写死、或读错了列,对应的用例就对不上。

#pragma once

#include <cstdint>
#include <memory>
#include <utility>

#include "table/code/utilityexpandrule_table.h"

namespace utility_expand_samples
{
    inline constexpr uint32_t kWarehouseSlots = 30u;
    inline constexpr uint64_t kWarehousePrice = 70u;
    inline constexpr uint64_t kPetSquadSlotPrice = 80u;
    inline constexpr uint64_t kSavedBuildPrice = 90u;
    inline constexpr uint64_t kLoadoutSlotPrice = 60u;

    inline void InstallPrices()
    {
        auto snapshot = std::make_shared<UtilityExpandRuleTableSnapshot>();
        auto *row = snapshot->data.add_data();
        row->set_id(1u);
        row->set_warehouse_expand_slots(kWarehouseSlots);
        row->set_warehouse_expand_price_diamond(kWarehousePrice);
        row->set_pet_squad_slot_price_diamond(kPetSquadSlotPrice);
        row->set_saved_build_expand_price_diamond(kSavedBuildPrice);
        row->set_loadout_slot_price_diamond(kLoadoutSlotPrice);
        snapshot->idMap.emplace(row->id(), row);
        UtilityExpandRuleTableManager::Instance().InstallSnapshot(std::move(snapshot));
    }

    // 空表:哪一项都没有价,即都不卖。
    inline void InstallNothingForSale()
    {
        UtilityExpandRuleTableManager::Instance().InstallSnapshot(std::make_shared<UtilityExpandRuleTableSnapshot>());
    }
}
