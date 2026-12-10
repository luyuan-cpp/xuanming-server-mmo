#pragma once

// BagMarshal — bridge between BagAllData proto (cross-zone payload /
// persistence blob) and the player's runtime bag state.
//
// Status (2026-08-27):
//   FULLY IMPLEMENTED. Both directions walk PlayerBagsComp's four fixed
//   bags plus dynamicBags_ and map them to/from BagAllData — see the
//   comment block at the top of bag_marshal.cpp for the exact shape.
//
//   (This block used to read "CURRENT BEHAVIOR (2026-05-16): no-op",
//   which stopped being true when the real implementation landed on
//   2026-05-17. It stayed stale for three months and is exactly the kind
//   of comment that sends someone down the wrong path during an incident,
//   so: if you change these functions, change this paragraph too.)
//
//   Schema (2026-12-09): ItemEntry = instance (15) + pos (4) + bag_type (5).
//   完整实例由 ItemEntry.instance 整份承载(含 equip 的 presence —— 有 equip = 已掷过属性,
//   见 docs/design/equipment-attributes.md §3.1 / §5 不变量 1 —— 以及新版本加的未知字段)。
//   旧版的 item_uuid / config_id / stack_size / acquire_seq / equip 投影已删除并 reserved,
//   新增实例属性加在 ItemComp 上,转换对不用改。
//   The ItemComp <-> ItemEntry mapping lives in ONE pair of file-local
//   functions in bag_marshal.cpp shared by fixed and dynamic bags.
//
//   ItemEntry.pos is a Bag SlotId. Its meaning is layout-strategy
//   dependent (flat = index, grid = y*width+x) but its wire type never
//   changes — see docs/design/bag-instance-layout-split.md §7.

#include "entt/src/entt/entity/registry.hpp"
#include "proto/common/database/bag_quest_mail_data.pb.h"

namespace bag_marshal
{
    // Read all bag/warehouse/equipment/temp items off the player's ECS
    // representation, write them to `out`.
    // 固定包按 bag_type、槽位升序，动态包按 bag_id、槽位升序；零数量实例不写出。
    // 本版本不认识的包类型(PlayerBagsComp::unsupportedBagTypes)的条目与容量原样追加在已知包之后。
    //
    // A player entity with no PlayerBagsComp yields an empty BagAllData
    // (that is the correct payload for an entity that hasn't been through
    // the lifecycle yet), not an error.
    //
    // 只读:不会给实体补建 PlayerBagsComp。注意上面那条「空记录」语义**不适用于存盘**:
    // 对已加载玩家,空 BagAllData 落盘就是清空全部物品。存盘入口
    // PlayerDatabaseMessageFieldsMarshal 会先确认 PlayerBagsComp 在场,缺失时整份拒绝,
    // 新增的存盘调用方必须走那个入口,不要直接拿本函数的输出落盘。
    void Marshal(entt::entity player, BagAllData& out);

    // Reverse direction: rebuild bag/warehouse/equipment/temp ECS state
    // from the BagAllData payload. Called on cross-zone destination
    // when receiving a migrating player, on player login when loading
    // from Redis, and on rollback when restoring a snapshot.
    //
    // get_or_emplace's the component, so it works on a fresh entity.
    // 装备栏容量至少为 kEquipmentCapacity 与正式命名槽最大 id + 1;旧档只补足容量,不重排已有槽。
    // 大于此下限的存档容量原样保留,其它固定包仍按存档容量恢复。
    // bag_type 越界的条目(本版本不认识的包类型)与下标 ≥ kBagTypeCount 的容量不进运行时包,
    // 存进 PlayerBagsComp::unsupportedBagTypes 原样携带,Marshal 时原样写回(打一行汇总 WARN,不丢)。
    // An entry whose recorded pos is unusable (out of range, or already
    // taken by another restored item) is relocated to a free slot rather
    // than dropped — position can change, the item must not vanish.
    // 零数量条目跳过；先扫描每包最大 acquire_seq，再按原出现顺序给零章旧档补章。
    // See Bag::InsertItemForRestore.
    void Unmarshal(entt::entity player, const BagAllData& in);
}
