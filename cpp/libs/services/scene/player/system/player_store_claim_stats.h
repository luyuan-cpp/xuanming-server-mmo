#pragma once

#include <atomic>
#include <cstdint>

// 认领时存盘序号下限的两个事件计数(docs/design/player-save-direct-commit.md §3.1)。与 audit_outbox_stats 的 store_too_old
// 同一套写法(relaxed atomic,进程启动以来的累计值):PlayerStoreClient 计数,player_ownership_metrics.cpp 导出,
// 告警在 deploy/k8s/player-store-alerts.yaml 的 scene.player-store 组,两边的名字由 tools/scripts/tests/k8s_deploy_contract.tests.ps1 核对。
// 指标名就是日志标签加前缀 scene_、后缀 _total;逐次另有一行带那个 metric= 标签的日志(全进程第一次和此后每 1000 次一条),
// 玩家号只在那一行,不进指标。
//
// 线程:写在 scene 逻辑线程(存盘状态机是线程局部的);计数是进程级的原子量,出口读取时不加锁。
namespace player_store_claim_stats
{
    // 认领带了存盘序号下限:本实例给这名玩家发出去的存盘有没确认提交的,认领让 go/db 把它们作废
    // (metric=player_store_claim_save_seq_floor)。按发送计,重试也计。平时为 0;一个节点被误判死、玩家成批回来时连着涨。
    // 只进看板,不告警。
    inline std::atomic<uint64_t> &SaveSeqFloorCarriedCounter()
    {
        static std::atomic<uint64_t> g_counter{0};
        return g_counter;
    }

    inline void IncSaveSeqFloorCarried() { SaveSeqFloorCarriedCounter().fetch_add(1, std::memory_order_relaxed); }

    inline uint64_t ReadSaveSeqFloorCarried() { return SaveSeqFloorCarriedCounter().load(std::memory_order_relaxed); }

    // 认领成功了,go/db 却没按下限抬写权行的序号:它比 scene 旧,不认识 save_seq_floor
    // (metric=player_store_claim_save_seq_floor_ignored)。玩家照常进场,库里已提交的数据不受影响;只是这段时间本实例认领之前发出、
    // 没确认提交的请求晚到时仍可能被判提交。发布次序是先 go/db、再 scene,健康时恒 0,出现就报。
    inline std::atomic<uint64_t> &SaveSeqFloorIgnoredCounter()
    {
        static std::atomic<uint64_t> g_counter{0};
        return g_counter;
    }

    inline void IncSaveSeqFloorIgnored() { SaveSeqFloorIgnoredCounter().fetch_add(1, std::memory_order_relaxed); }

    inline uint64_t ReadSaveSeqFloorIgnored() { return SaveSeqFloorIgnoredCounter().load(std::memory_order_relaxed); }
} // namespace player_store_claim_stats
