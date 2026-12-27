#pragma once

#include <cstddef>
#include <optional>

// 服务器压力监控(AOI 负载调节)。
//
// 每个模拟步报一次读数,算出逻辑线程有多忙,映射成压力因子 [0, 1],量化成 kAoiPressureLevels 档
// (常量见 spatial/constants/aoi_priority.h)。压力由 AoiSystem::ApplyServerPressure 写进各场景的
// ScenePressureComp,InterestSystem 据此把关注容量从 kAoiListCapacityMax 线性调到 kAoiListCapacityMin:
// 线程忙不过来时每个观察者少显示、少同步几个,先保住模拟步不超时;超出的条目按权重裁掉,压力回落后补回。
//
// 有多忙取下面两路里较大的一路,都按 kAoiLoadSmoothing 平滑:
//   * 模拟步耗时 / 步长。量的是墙钟:线程抢不到 CPU、被容器限额掐住时,只有它会涨。
//   * 逻辑线程用掉的 CPU 时间 / 过去的时间。移动广播在收到移动 RPC 时当场扇出,不在模拟步里,只有它看得见。
//
// 加压一步到位,松压每 kAoiPressureReleaseDecisions 次决定最多一档:名额一收,负载跟着降,立刻全放开又会超,
// 名额就在两头来回跳。推演与取舍见 docs/design/aoi-directed-interest.md「服务器压力」。
// 不碰 ECS:World::Update 为每个场景线程持有一份,测试直接构造。读数顺带写进 /metrics 的 relaxed 计数。

// 一个模拟步跑完时的读数,单位都是秒。
struct AoiLoadSample
{
    double stepSeconds = 0;       // 这一步的耗时
    double fixedDeltaSeconds = 0; // 步长
    double threadCpuSeconds = 0;  // 本线程到此刻累计用掉的 CPU 时间(ThreadCpuSeconds)
    double wallSeconds = 0;       // 单调时钟此刻的读数
};

class AoiLoadMonitor
{
public:
    // 报一个模拟步。返回 true 表示到了做决定的时候(每 kAoiLoadDecisionIntervalSeconds 一次),
    // 调用方要把 PressureFactor() 写进各场景;档位没变时写入是无操作。步长不为正或耗时不是有限数时忽略。
    bool Observe(const AoiLoadSample& sample);

    // 当前压力因子,0、1 / kAoiPressureLevels、…、1 之一;0 表示不受压。
    [[nodiscard]] double PressureFactor() const;

private:
    // 平滑后的线程忙碌度。CPU 时间与墙钟时间各自平滑再相除,等于按时间加权:
    // 处理 RPC 卡了半秒再连补几步时,那半秒不会被几个很短的间隔冲淡。
    double ObserveThreadUtilization(const AoiLoadSample& sample);

    double smoothedStepUtilization = 0;
    double smoothedThreadCpuSeconds = 0;
    double smoothedWallSeconds = 0;
    std::optional<AoiLoadSample> previousSample;
    double secondsSinceDecision = 0;
    int decisionsSinceLevelChange = 0;
    int level = 0;
};

// 本线程累计用掉的 CPU 时间(秒)。系统调用失败时是 NaN,监控就只看模拟步耗时。
// Windows 按时钟滴答记账(约 15 毫秒一跳),单步的增量很粗,平滑之后才能用;Linux 是纳秒级。
[[nodiscard]] double ThreadCpuSeconds();

// 把压力监控的读数挂到 /metrics(scene_aoi_load_*)。scene 节点启动时调一次。
void RegisterAoiLoadMetrics();

namespace aoi_load_stats
{
// 记关注表因容量收缩被裁掉的条目数(AoiSystem::ApplyServerPressure 调)。
void RecordTrimmedEntries(std::size_t count);
} // namespace aoi_load_stats
