// mission_sample_tables.h — 任务单测自带的样例数据。
// 内容是正式表换成真实任务之前的开发期样例(任务 1～17、条件 1～29、奖励 1～7、活动排期 15～17),规则测试用它们覆盖
// 并行与顺序目标、重复目标、任务链、没有进度来源的条件。正式表改内容不影响这些测试。
// 怪物、副本、物品仍读正式表:1、2 号怪有副本使用,3、4 号怪没有。

#pragma once

#include <cstdint>
#include <initializer_list>
#include <memory>
#include <string>
#include <utility>

#include "table/code/activityschedule_table.h"
#include "table/code/condition_table.h"
#include "table/code/mission_table.h"
#include "table/code/reward_table.h"

namespace mission_samples
{
    // 只建 id 索引:任务代码不用其余索引。
    template <class Manager>
    void Publish(std::shared_ptr<typename Manager::Snapshot> snapshot)
    {
        for (const auto &row : snapshot->data.data())
            snapshot->idMap.emplace(row.id(), &row);
        Manager::Instance().InstallSnapshot(std::move(snapshot));
    }

    inline void InstallMissions()
    {
        auto snapshot = std::make_shared<MissionTableSnapshot>();
        // 有后续任务的几条,目标数与后续任务的编号相同(旧表就是这么填的)。
        const auto mission = [&snapshot](uint32_t id, std::initializer_list<uint32_t> conditions, uint32_t type, uint32_t subType,
                                         uint32_t conditionOrder, uint32_t autoReward, uint32_t nextMissionId = 0)
        {
            auto *row = snapshot->data.add_data();
            row->set_id(id);
            for (const uint32_t conditionId : conditions)
                row->add_condition_id(conditionId);
            row->set_mission_type(type);
            row->set_mission_sub_type(subType);
            row->set_condition_order(conditionOrder);
            row->set_auto_reward(autoReward);
            row->set_reward_id(1);
            if (nextMissionId == 0)
                return;
            row->add_next_mission_id(nextMissionId);
            row->add_target_count(nextMissionId);
            row->add_target_count(nextMissionId);
        };
        mission(1, {1, 2, 3, 4, 4, 4}, 1, 1, 0, 1);
        mission(2, {1, 6, 3, 8, 8, 8}, 1, 2, 1, 0);
        mission(3, {}, 1, 2, 0, 1);
        mission(4, {1}, 1, 1, 0, 1);
        mission(5, {}, 1, 1, 0, 1);
        mission(6, {1, 15, 19, 22, 24, 23}, 1, 1, 0, 1);
        mission(7, {1}, 1, 1, 0, 1, 8);
        mission(8, {1}, 1, 1, 0, 1, 9);
        mission(9, {2}, 1, 1, 0, 1, 10);
        mission(10, {3}, 1, 1, 0, 1, 11);
        mission(11, {4}, 1, 1, 0, 1, 12);
        mission(12, {1}, 1, 1, 0, 0);
        mission(13, {5}, 9, 1, 0, 1);
        mission(14, {27, 28}, 3, 1, 0, 1);
        mission(15, {1}, 2, 2, 0, 1);
        mission(16, {1}, 2, 1, 0, 1);
        mission(17, {29}, 2, 1, 0, 1);
        Publish<MissionTableManager>(std::move(snapshot));
    }

    inline void InstallConditions()
    {
        auto snapshot = std::make_shared<ConditionTableSnapshot>();
        const auto condition = [&snapshot](uint32_t id, uint32_t category, std::initializer_list<uint32_t> first,
                                           uint32_t target = 1, std::initializer_list<uint32_t> second = {})
        {
            auto *row = snapshot->data.add_data();
            row->set_id(id);
            row->set_condition_category(category);
            for (const uint32_t value : first)
                row->add_condition1(value);
            for (const uint32_t value : second)
                row->add_condition2(value);
            row->set_target_count(target);
        };
        for (uint32_t id = 1; id <= 4; ++id)
            condition(id, 1, {id});
        for (uint32_t id = 5; id <= 8; ++id)
            condition(id, 1, {id - 4}, 2);
        for (uint32_t id = 9; id <= 13; ++id)
            condition(id, 1, {id - 8}, 2);
        condition(14, 1, {}, 2);
        for (uint32_t id = 15; id <= 18; ++id)
            condition(id, 2, {id - 14});
        condition(19, 3, {1, 2, 3, 4});
        condition(20, 3, {5, 6, 7, 8});
        condition(21, 3, {1, 2});
        condition(22, 4, {1}, 1, {2, 2, 2, 2});
        condition(23, 5, {1}, 1, {1, 2, 3, 4});
        condition(24, 6, {10});
        condition(25, 1, {});
        condition(26, 7, {});
        condition(27, 8, {15});
        condition(28, 8, {16});
        condition(29, 1, {1}, 2);
        Publish<ConditionTableManager>(std::move(snapshot));
    }

    // 每份奖励都是 1 号物品 2 + 2 件;1 号物品不可堆叠,领一次占 4 格。
    inline void InstallRewards()
    {
        auto snapshot = std::make_shared<RewardTableSnapshot>();
        for (uint32_t id = 1; id <= 7; ++id)
        {
            auto *row = snapshot->data.add_data();
            row->set_id(id);
            for (int entry = 0; entry < 2; ++entry)
            {
                auto *reward = row->add_reward();
                reward->set_reward_item(1);
                reward->set_reward_count(2);
            }
        }
        Publish<RewardTableManager>(std::move(snapshot));
    }

    inline void InstallActivitySchedules()
    {
        auto snapshot = std::make_shared<ActivityScheduleTableSnapshot>();
        for (uint32_t id = 15; id <= 17; ++id)
        {
            auto *row = snapshot->data.add_data();
            row->set_id(id);
            row->set_definition_key("activity.mission." + std::to_string(id) + ".initial");
            row->set_configuration_revision(1);
        }
        Publish<ActivityScheduleTableManager>(std::move(snapshot));
    }

    inline void Install()
    {
        InstallMissions();
        InstallConditions();
        InstallRewards();
        InstallActivitySchedules();
    }
} // namespace mission_samples
