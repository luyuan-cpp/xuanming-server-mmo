#include "aoi_load.h"

#ifdef _WIN32
#include <WinSock2.h> // 必须排在 Windows.h 前面,理由见 network/process_info.cpp
#include <Windows.h>
#else
#include <ctime>
#endif

#include <algorithm>
#include <atomic>
#include <cmath>
#include <cstdint>
#include <limits>

#include "engine/core/metrics/metrics_registry.h"
#include "muduo/base/Logging.h"
#include "spatial/constants/aoi_priority.h"

namespace
{
// /metrics 的读数:模拟线程写,出口线程读,relaxed 足够(各自独立的读数,差一次可以接受)。
std::atomic<uint64_t> gStepUtilizationPercent{0};
std::atomic<uint64_t> gThreadUtilizationPercent{0};
std::atomic<uint64_t> gPressurePercent{0};
std::atomic<uint64_t> gTrimmedEntries{0};

void CollectAoiLoad(prometheus_text::Writer& writer)
{
    writer.BeginFamily("scene_aoi_load_step_utilization_percent",
                       "Smoothed simulation step time as a percentage of the fixed step on this scene node.",
                       prometheus_text::MetricType::kGauge);
    writer.Sample({}, gStepUtilizationPercent.load(std::memory_order_relaxed));
    writer.BeginFamily("scene_aoi_load_thread_utilization_percent",
                       "Smoothed CPU time of the scene logic thread as a percentage of elapsed time on this scene node. "
                       "Covers request handling as well as simulation steps.",
                       prometheus_text::MetricType::kGauge);
    writer.Sample({}, gThreadUtilizationPercent.load(std::memory_order_relaxed));
    writer.BeginFamily("scene_aoi_load_pressure_percent",
                       "AOI pressure applied to interest capacity: 0 means none, 100 means capacity at its floor.",
                       prometheus_text::MetricType::kGauge);
    writer.Sample({}, gPressurePercent.load(std::memory_order_relaxed));
    writer.BeginFamily("scene_aoi_load_trimmed_entries_total",
                       "Interest entries trimmed since process start because AOI capacity shrank under pressure.",
                       prometheus_text::MetricType::kCounter);
    writer.Sample({}, gTrimmedEntries.load(std::memory_order_relaxed));
}
} // namespace

double AoiLoadMonitor::ObserveThreadUtilization(const AoiLoadSample& sample)
{
    if (previousSample)
    {
        const double cpuSeconds = sample.threadCpuSeconds - previousSample->threadCpuSeconds;
        if (std::isfinite(cpuSeconds))
        {
            const double wallSeconds = sample.wallSeconds - previousSample->wallSeconds;
            smoothedThreadCpuSeconds += kAoiLoadSmoothing * (cpuSeconds - smoothedThreadCpuSeconds);
            smoothedWallSeconds += kAoiLoadSmoothing * (wallSeconds - smoothedWallSeconds);
        }
    }
    previousSample = sample;
    return smoothedWallSeconds > 0 ? smoothedThreadCpuSeconds / smoothedWallSeconds : 0;
}

bool AoiLoadMonitor::Observe(const AoiLoadSample& sample)
{
    if (!(sample.fixedDeltaSeconds > 0) || !std::isfinite(sample.stepSeconds))
    {
        return false;
    }
    const double stepUtilization = std::max(0.0, sample.stepSeconds / sample.fixedDeltaSeconds);
    smoothedStepUtilization += kAoiLoadSmoothing * (stepUtilization - smoothedStepUtilization);
    const double threadUtilization = ObserveThreadUtilization(sample);
    gStepUtilizationPercent.store(static_cast<uint64_t>(std::lround(smoothedStepUtilization * 100)),
                                  std::memory_order_relaxed);
    gThreadUtilizationPercent.store(static_cast<uint64_t>(std::lround(threadUtilization * 100)),
                                    std::memory_order_relaxed);

    // 步长累加有浮点误差(0.05 加 20 次不一定正好是 1.0),留一点余量,保证每 1 秒的第 20 步决定。
    constexpr double kTimeEpsilonSeconds = 1e-9;
    secondsSinceDecision += sample.fixedDeltaSeconds;
    if (secondsSinceDecision + kTimeEpsilonSeconds < kAoiLoadDecisionIntervalSeconds)
    {
        return false;
    }
    secondsSinceDecision = 0;

    const double utilization = std::max(smoothedStepUtilization, threadUtilization);
    const double raw = std::clamp((utilization - kAoiPressureLowUtilization) /
                                      (kAoiPressureHighUtilization - kAoiPressureLowUtilization),
                                  0.0, 1.0);
    const double scaled = raw * kAoiPressureLevels;
    ++decisionsSinceLevelChange;
    // 防抖:偏离当前档位超过 kAoiPressureHysteresisLevels 档才换,边界附近的小抖动不会让容量来回变。
    int next = level;
    if (scaled - level > kAoiPressureHysteresisLevels)
    {
        next = static_cast<int>(std::lround(scaled));
    }
    else if (level - scaled > kAoiPressureHysteresisLevels &&
             decisionsSinceLevelChange >= kAoiPressureReleaseDecisions)
    {
        next = level - 1;
    }
    if (next != level)
    {
        LOG_INFO << "AOI pressure level changed: " << level << " -> " << next << " of " << kAoiPressureLevels
                 << ", smoothed step utilization " << smoothedStepUtilization << ", smoothed thread utilization "
                 << threadUtilization;
        level = next;
        decisionsSinceLevelChange = 0;
        gPressurePercent.store(static_cast<uint64_t>(level) * 100 / kAoiPressureLevels, std::memory_order_relaxed);
    }
    return true;
}

double AoiLoadMonitor::PressureFactor() const
{
    return static_cast<double>(level) / kAoiPressureLevels;
}

double ThreadCpuSeconds()
{
#ifdef _WIN32
    FILETIME created{};
    FILETIME exited{};
    FILETIME kernel{};
    FILETIME user{};
    if (!::GetThreadTimes(::GetCurrentThread(), &created, &exited, &kernel, &user))
    {
        return std::numeric_limits<double>::quiet_NaN();
    }
    // FILETIME 的单位是 100 纳秒。
    const auto toSeconds = [](const FILETIME& time) {
        return static_cast<double>((static_cast<uint64_t>(time.dwHighDateTime) << 32) | time.dwLowDateTime) * 1e-7;
    };
    return toSeconds(kernel) + toSeconds(user);
#else
    timespec used{};
    if (::clock_gettime(CLOCK_THREAD_CPUTIME_ID, &used) != 0)
    {
        return std::numeric_limits<double>::quiet_NaN();
    }
    return static_cast<double>(used.tv_sec) + static_cast<double>(used.tv_nsec) * 1e-9;
#endif
}

void RegisterAoiLoadMetrics()
{
    if (!GlobalMetricsRegistry().Register("scene_aoi_load", &CollectAoiLoad))
    {
        LOG_ERROR << "[Metrics] collector scene_aoi_load is already registered";
    }
}

void aoi_load_stats::RecordTrimmedEntries(std::size_t count)
{
    if (count > 0)
    {
        gTrimmedEntries.fetch_add(count, std::memory_order_relaxed);
    }
}
