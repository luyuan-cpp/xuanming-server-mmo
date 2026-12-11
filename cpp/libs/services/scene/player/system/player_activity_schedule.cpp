#include "player_activity_schedule.h"

#include "localization/server_text_ids.h"
#include "proto/scene/player_activity.pb.h"
#include "table/code/activityschedule_table.h"
#include "table/code/mission_table.h"
#include "table/proto/tip/common_error_tip.pb.h"

namespace {

uint32_t RejectConfiguration(PlayerActivityInfo& out, uint32_t error)
{
    out.Clear();
    out.set_unavailable_reason(localization::Encode(localization::kServerActivityConfigInvalid));
    return error;
}

} // namespace

uint32_t PlayerActivityScheduleSystem::CheckOpen(uint32_t missionId, uint64_t nowMs)
{
    PlayerActivityInfo info;
    const auto result = BuildInfo(missionId, nowMs, info);
    if (result != kSuccess) return result;
    return info.status() == PLAYER_ACTIVITY_OPEN ? kSuccess : kFeatureUnavailable;
}

uint32_t PlayerActivityScheduleSystem::BuildInfo(uint32_t missionId, uint64_t nowMs,
                                               PlayerActivityInfo& out)
{
    const auto [mission, missionResult] = MissionTableManager::Instance().FindByIdSilent(missionId);
    if (mission == nullptr) return RejectConfiguration(out, kInvalidTableId);
    const auto [schedule, scheduleResult] = ActivityScheduleTableManager::Instance().FindByIdSilent(missionId);
    return BuildInfo(*mission, schedule, nowMs, out);
}

uint32_t PlayerActivityScheduleSystem::BuildInfo(const MissionTable& mission,
                                               const ActivityScheduleTable* schedule,
                                               uint64_t nowMs, PlayerActivityInfo& out)
{
    out.Clear();
    if (mission.id() == 0 || mission.mission_type() != 2 ||
        (schedule != nullptr && schedule->id() != mission.id()))
        return RejectConfiguration(out, kInvalidTableData);

    if (schedule != nullptr)
    {
        const auto startMs = schedule->baseline_start_at_ms();
        const auto endMs = schedule->baseline_end_at_ms();
        const bool emptyWindow = startMs == 0 && endMs == 0;
        // 贡献来源依赖稳定内容身份；接取前拒绝坏配置，不能开放后再吞唯一完成通知。
        if (schedule->category() > PLAYER_ACTIVITY_CATEGORY_OTHER ||
            (schedule->vitality_points() > 0 &&
                (schedule->definition_key().empty() || schedule->configuration_revision() == 0)) ||
            (!emptyWindow && (startMs == 0 || endMs <= startMs)) ||
            (schedule->enabled() && emptyWindow))
            return RejectConfiguration(out, kInvalidTableData);
    }

    out.set_activity_id(mission.id());
    out.set_mission_id(mission.id());
    out.set_reward_id(mission.reward_id());
    out.set_mission_scope(0);
    out.set_entry_kind(PLAYER_ACTIVITY_ENTRY_MISSION);
    if (schedule != nullptr) {
        out.set_definition_key(schedule->definition_key());
        out.set_configuration_revision(schedule->configuration_revision());
        out.set_category(static_cast<PlayerActivityCategory>(schedule->category()));
        // 活动名与说明是混源字段（还有节日兽、通行证条目），下发配置表令牌；表里留空则不下发。
        if (!schedule->name().empty())
            out.set_name(localization::EncodeTable("ActivitySchedule", schedule->id(), "name"));
        if (!schedule->description().empty())
            out.set_description(localization::EncodeTable("ActivitySchedule", schedule->id(), "description"));
        out.set_icon_key(schedule->icon_key());
        out.set_vitality_points(schedule->vitality_points());
    }
    // 合法未排期不暴露停用的旧时间，避免客户端把它显示为有效安排。
    if (schedule == nullptr || !schedule->enabled())
    {
        out.set_status(PLAYER_ACTIVITY_UNSCHEDULED);
        out.set_unavailable_reason(localization::Encode(localization::kServerActivityUnscheduled));
        return kSuccess;
    }

    out.set_starts_at_ms(schedule->baseline_start_at_ms());
    out.set_ends_at_ms(schedule->baseline_end_at_ms());
    if (nowMs < out.starts_at_ms())
    {
        out.set_status(PLAYER_ACTIVITY_UPCOMING);
        out.set_unavailable_reason(localization::Encode(localization::kServerActivityUpcoming));
    }
    else if (nowMs >= out.ends_at_ms())
    {
        out.set_status(PLAYER_ACTIVITY_ENDED);
        out.set_unavailable_reason(localization::Encode(localization::kServerActivityEnded));
    }
    else
    {
        out.set_status(PLAYER_ACTIVITY_OPEN);
    }
    return kSuccess;
}
