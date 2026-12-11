#pragma once

#include <chrono>
#include <cstdint>
#include <memory>

#include "proto/common/database/player_cache.pb.h"

// 最近一次确认提交的存档里,读者当「已提交」证据用的那几样字段。不是整份存档:背包、技能、赛季、手记这些没有读者,
// 不进快照(2026-12-11,docs/design/player-data-capacity-and-slimming-audit.md §9.4「已提交快照只留证据」)。
//
// 谁读、读什么(名单在 CopyEvidence,只此一处):
//   - 资产通道读 asset_op_ledger;收件箱(含战斗结算)读 inbox_ledger;待寄邮件读 mail_outbox;
//   - 活跃领奖读 mission_component 里的活跃账本;打造与材料领取读 client_request_ledger 的两个提交水位;
//   - 瑞兽领取读 festival_beast_component 的回执,以及宠物的身份(pet_id、pet_table_id);
//   - 上面每一处都核 player_id。committed_owner_epoch / committed_save_seq 说明这份是哪个代次、哪一笔提交的;
//   - 存盘:快照上没有当前代次的提交时,哪怕一行都没变也强制写一笔(SubmitPlayerSave 的 options.force),
//     否则上面这些读者等不到证据。
// 判脏不读它:写哪些行由 PlayerStoreClient 逐行和确认提交的字节比较决定。退出收敛也不读它:比的是刚落地的那份
// 和当前内存(player_exit::IsPersistedPayloadCurrent)。
//
// 生命周期:
//   - 第一次确认提交之后才创建(HandlePlayerAsyncSaved,或还有排队快照时的 OnPlayerStoreSaveDone)。
//     加载之后、第一次提交之前没有这个组件。
//   - 之后每次确认提交整份替换;实体销毁时随实体一起清掉。
//
// 代价:
//   - 内存:每个在线玩家一份证据字段。整份存档在内存里另有两份:ECS 实时数据、PlayerStoreClient 的 confirmed 字节
//     (docs/design/player-data-tidb-scaling-plan.md §4.6「常驻内存」)。
//   - CPU:Replace 深拷贝证据字段,每次确认提交一次。
//
// 用 unique_ptr:第一次提交之前不付分配的代价;组件独占这份数据,别的系统改不到。
struct PlayerLastPersistedSnapshotComp
{
    // 只含证据字段(见 CopyEvidence),其余字段读出来是空的;第一次确认提交之前是 nullptr。
    std::unique_ptr<PlayerAllData> snapshot;

    // Wall-clock millis when `snapshot` was set. Useful for forensics
    // ("how stale is our last-persisted state?") and for telemetry on
    // save-skip cadence. 0 when snapshot is nullptr.
    int64_t saved_at_ms{0};

    // 提交钩子提供的(E,q)。body中的fence仍保持0，last_save_seq仍从dirty快照剥离。
    uint64_t committed_owner_epoch{0};
    uint64_t committed_save_seq{0};

    // 钩子先于全局saved回调；只匹配同一个不可变源对象，旧/合并快照不借新回包补资格。
    // weak不延长异步客户端payload寿命，至多一个候选，下一次实际提交覆盖它。
    void RememberCommit(const std::shared_ptr<const PlayerAllData>& source, uint64_t epoch, uint64_t seq)
    {
        committedSource = source;
        sourceOwnerEpoch = epoch;
        sourceSaveSeq = seq;
    }

    // 用刚确认提交的 fresh 重建快照(深拷贝证据字段)并记下时间。
    //
    // 不带 last_save_seq(docs/design/db-write-fencing-mysql.md §7.3):它是每次写盘都变的存盘序号,
    // 不是业务数据;这份快照是哪一笔提交的由 committed_save_seq 记。
    void Replace(const PlayerAllData& fresh)
    {
        const auto source = committedSource.lock();
        const bool exact = source && source.get() == &fresh && sourceOwnerEpoch != 0
            && sourceSaveSeq != 0 && fresh.last_save_seq() == sourceSaveSeq;
        committed_owner_epoch = exact ? sourceOwnerEpoch : 0;
        committed_save_seq = exact ? sourceSaveSeq : 0;
        committedSource.reset(); sourceOwnerEpoch = 0; sourceSaveSeq = 0;
        if (!snapshot)
        {
            snapshot = std::make_unique<PlayerAllData>();
        }
        CopyEvidence(fresh.player_database_data(), *snapshot->mutable_player_database_data());
        saved_at_ms = std::chrono::duration_cast<std::chrono::milliseconds>(
            std::chrono::system_clock::now().time_since_epoch()).count();
    }

    // True iff a snapshot has been recorded (first save completed).
    bool HasSnapshot() const { return snapshot != nullptr; }

    // 仅当快照已由当前所有权代次(currentOwnerEpoch != 0)真实提交落盘(committed_save_seq != 0)时返回真。
    bool IsCommittedForOwner(uint64_t currentOwnerEpoch) const
    {
        return snapshot != nullptr && currentOwnerEpoch != 0 &&
               committed_owner_epoch == currentOwnerEpoch && committed_save_seq != 0;
    }

private:
    // 证据字段的唯一名单。要从快照读别的字段,先加到这里,并给 save_seq_test.cpp 的
    // SnapshotKeepsOnlyCommitEvidence 补断言;没加的字段在快照里读出来是空的。
    static void CopyEvidence(const player_database& from, player_database& to)
    {
        to.Clear();
        to.set_player_id(from.player_id());
        if (from.has_asset_op_ledger()) *to.mutable_asset_op_ledger() = from.asset_op_ledger();
        if (from.has_inbox_ledger()) *to.mutable_inbox_ledger() = from.inbox_ledger();
        if (from.has_mail_outbox()) *to.mutable_mail_outbox() = from.mail_outbox();
        if (from.has_mission_component()) *to.mutable_mission_component() = from.mission_component();
        if (from.has_festival_beast_component()) *to.mutable_festival_beast_component() = from.festival_beast_component();
        // 请求账本只留两个提交水位;逐条请求记录读者不看,而它们是这本账本里占内存的大头。
        if (from.has_client_request_ledger())
        {
            auto& ledger = *to.mutable_client_request_ledger();
            ledger.set_forge_revision(from.client_request_ledger().forge_revision());
            if (from.client_request_ledger().has_material_reward())
            {
                *ledger.mutable_material_reward() = from.client_request_ledger().material_reward();
            }
        }
        // 宠物只留身份:瑞兽领取只核「这只宠物已经落盘」。
        for (const auto& pet : from.pet_component().pets())
        {
            auto& kept = *to.mutable_pet_component()->add_pets();
            kept.set_pet_id(pet.pet_id());
            kept.set_pet_table_id(pet.pet_table_id());
        }
    }

    std::weak_ptr<const PlayerAllData> committedSource;
    uint64_t sourceOwnerEpoch{0};
    uint64_t sourceSaveSeq{0};
};
