#include "world.h"

#include <algorithm>

#include "actor/attribute/system/actor_attribute_calculator.h"
#include "actor/actor_net_id.h"
#include "actor/attribute/system/actor_state_attribute_sync.h"
#include "combat/buff/system/buff.h"
#include "combat/engagement/system/combat_engagement.h"
#include "combat/skill/system/skill.h"
#include "core/constants/fps.h"
#include "spatial/system/aoi.h"
#include "spatial/system/aoi_load.h"
#include "spatial/system/movement.h"
#include "frame/manager/frame_time.h"
#include "player/system/afk.h"
#include "player/system/player_team.h"
#include "player/system/team_follow_system.h"
#include "proto/common/component/frame_comp.pb.h"
#include "core/system/id_generator.h"
#include "node/system/node/node.h"
#include "thread_context/ecs_context.h"

using namespace std::chrono;

constexpr int kMaxSimulationIterationsPerFrame = 5;
constexpr double kMillisecondsToSeconds = 1000.0;

static uint64_t GetTimeInMilliseconds()
{
    return duration_cast<std::chrono::milliseconds>(steady_clock::now().time_since_epoch()).count();
}

void World::InitializeSystemBeforeConnect()
{
    actor_net_id::Install(tlsEcs.actorRegistry);
    tlsFrameTimeManager.frameTime.set_previous_time(GetTimeInMilliseconds());
    tlsFrameTimeManager.frameTime.set_target_fps(kTargetFPS);
    tlsFrameTimeManager.frameTime.set_delta_time(1.0 / tlsFrameTimeManager.frameTime.target_fps());
    // 刻意**不**在这里 SetNodeId:此刻路由 node_id 还没分配(恒 0),见 OnRoutingNodeIdAllocated。
}

void World::OnRoutingNodeIdAllocated(uint32_t nodeId)
{
    tlsIdGeneratorManager.SetNodeId(nodeId);
}

void World::Update()
{
    const auto currentTime = GetTimeInMilliseconds();
    const double deltaTime = static_cast<double>((currentTime - tlsFrameTimeManager.frameTime.previous_time())) / kMillisecondsToSeconds;
    tlsFrameTimeManager.frameTime.set_previous_time(currentTime);

    double accumulatedTime = std::clamp(tlsFrameTimeManager.frameTime.time_accumulator() + deltaTime, -1.0, 1.0);
    int simulationIterations = 0;
    const double fixedDeltaTime = tlsFrameTimeManager.frameTime.delta_time();
    // 服务器压力监控:每个场景线程一份,按逻辑线程有多忙调 AOI 关注容量(spatial/system/aoi_load.h)。
    static thread_local AoiLoadMonitor aoiLoad;

    while (accumulatedTime > fixedDeltaTime)
    {
        accumulatedTime -= fixedDeltaTime;
        if (simulationIterations < kMaxSimulationIterationsPerFrame)
        {
            const auto stepStart = steady_clock::now();

            // AFK detection must run first: it adds/removes AfkComp tags
            // that Movement, AOI, and sync systems use for exclusion.
            AfkSystem::Update(fixedDeltaTime);

            AoiSystem::Update(fixedDeltaTime);
            MovementSystem::Update(fixedDeltaTime);
            // 组队跟随在 Movement 之后:读的是队长本 tick 的最终位置;队员的新位置与队长一样
            // 在下一 tick 的 AoiSystem::Update 里进格。
            TeamFollowSystem::Update(fixedDeltaTime);
            // 队长离开本节点导致队形解散、去留有了结论的,原随从再跟一次(可能跟到别的节点去,
            // team-follow-server-trail.md §3.7)。没有在等的随从时零开销。
            PlayerTeamSystem::FollowAfterLeaderSettled();
            BuffSystem::Update(fixedDeltaTime);
            // 脱战计时:到时的交手关系结束,撤销双方的战斗关注。
            CombatEngagementSystem::Update(fixedDeltaTime);
            // 交手和施法都结束的,离开「战斗」状态;不离开的话,放过一次技能就再也不能跟随。
            SkillSystem::LeaveFinishedCombat();

            // Attribute calculation must run last (depends on state changes above)
            ActorAttributeCalculatorSystem::Update();
            ActorStateAttributeSyncSystem::Update(fixedDeltaTime);

            // 这一步的读数报给压力监控;到了做决定的时候(每秒一次)把压力写进各场景,容量变了就裁表或补回。
            const auto stepEnd = steady_clock::now();
            if (aoiLoad.Observe({.stepSeconds = duration<double>(stepEnd - stepStart).count(),
                                 .fixedDeltaSeconds = fixedDeltaTime,
                                 .threadCpuSeconds = ThreadCpuSeconds(),
                                 .wallSeconds = duration<double>(stepEnd.time_since_epoch()).count()}))
            {
                AoiSystem::ApplyServerPressure(aoiLoad.PressureFactor());
            }

            tlsFrameTimeManager.frameTime.set_current_frame(tlsFrameTimeManager.frameTime.current_frame() + 1);
        }
        simulationIterations++;
    }

    tlsFrameTimeManager.frameTime.set_time_accumulator(accumulatedTime);
}
