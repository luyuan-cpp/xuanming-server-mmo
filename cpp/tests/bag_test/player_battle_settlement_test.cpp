#include <gtest/gtest.h>
#include <google/protobuf/util/message_differencer.h>
#include "services/scene/core/system/scene_task_scope.h"
#include "muduo/net/EventLoop.h"
#include "engine/core/type_define/player_guid_comp.h"

#include <algorithm>
#include <array>
#include <chrono>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <functional>
#include <limits>
#include <map>
#include <memory>
#include <optional>
#include <string>
#include <string_view>
#include <vector>
#include <hiredis/hiredis.h>

#include "modules/condition/condition_type.h"
#include "modules/mission/comp/mission_comp.h"
#include "modules/mission/system/mission.h"
#include "modules/bag/bag_service.h"
#include "modules/bag/item_hold.h" // 战斗道具预留(battle-item-reservation.md)
#include "services/scene/player/system/player_mail_outbox.h" // 两包都放不下时掉落改投邮件(battle-overflow-mail.md)
#include "services/scene/player/system/player_season.h"
#include "services/scene/player/system/player_travel_pass.h"
#include "table/proto/tip/bag_error_tip.pb.h" // kBagInsufficientBagSpace:改投也接不住时带回的延后原因
#include "modules/bag/bag_system.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/bag/item_system.h"
#include "modules/id_segment/guid_segment_registry.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "modules/gain_block/gain_block_service.h"
#include "proto/battle/battle_data.pb.h"
#include "table/code/item_table.h"
#include "table/code/buff_table.h"
#include "combat/buff/comp/buff_comp.h" // 参战 Buff 的剩余回合按 BuffEntry::expireAtMs 换算
#include "services/battle/constants/turn_battle_constants.h"
#include "engine/core/time/system/time.h"
#include "table/code/pet_table.h"
#include "table/code/petrule_table.h"
#include "table/code/attributedimension_table.h"
#include "table/code/attributepool_table.h"
#include "table/code/attributeallocratio_table.h"
#include "table/code/attributerule_table.h"
#include "table/code/class_table.h"
#include "table/code/playerlevelexp_table.h"
#include "table/code/battleprogressionreward_table.h"
#include "table/code/battleprogressionrule_table.h"
#include "table/code/condition_table.h"
#include "table/code/dungeon_table.h"
#include "table/code/mission_table.h"
#include "table/code/monster_table.h"
#include "table/code/reward_table.h"
#include "table/code/worldtiderule_table.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/actor_attribute_state_comp.pb.h"
#include "proto/common/component/player_attribute_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_festival_beast_comp.pb.h"
#include "proto/common/component/player_login_comp.pb.h" // LOGIN_FIRST
#include "proto/common/component/player_pet_comp.pb.h"
#include "proto/common/component/player_skill_comp.pb.h"
#include "proto/common/component/battle_comp.pb.h"
#include "proto/scene/player_attribute.pb.h"
#include "proto/match/match_service.pb.h"
#include "services/scene/player/system/player_attribute.h"
#include "services/scene/player/comp/player_frozen_comp.h"
#include "services/scene/player/comp/player_ownership_comp.h"
#include "services/scene/player/comp/last_persisted_snapshot_comp.h"
#include "services/scene/player/system/player_mission.h"
#include "services/scene/player/system/player_equipment_material_reward.h"
#include "services/scene/player/system/player_pet.h" // PetSystem::kPoolOwnerPet:宝宝属性池有配的前置断言
#include "services/scene/player/system/role_admission_system.h"
#include "services/scene/player/system/player_inbox_registry.h"
#include "services/scene/player/system/player_inbox_rules.h"
#include "services/scene/player/system/player_inbox_system.h"
#include "services/scene/player/system/player_feature_snapshot.h" // PlayerBagSystem::RetrieveTemporary:延后结算靠取回腾位
#include "services/scene/player/comp/player_inbox_runtime_comp.h" // 取回后定向唤醒:断言别的域的状态一点没动
#include "proto/common/component/player_inbox_ledger_comp.pb.h"
#include "proto/player_inbox/player_inbox.pb.h"
#include "network/node_utils.h"
#include "proto/common/component/currency_comp.pb.h"
#include "proto/common/event/battle_event.pb.h"
#include "modules/mission/mission_events.h"
#include "services/scene/battle/system/battle_lock_rules.h"
#include "services/scene/battle/system/player_battle.h"
#include "services/scene/battle/system/battle_freeze_hold_rules.h" // 夹具注入的终局查询回答(TerminalAnswer)
#include "../mission_sample_tables.h"
// 本人近期战斗结果(docs/design/battle-result-recovery.md):持久组件、列表规则与客户端协议。
#include "proto/common/component/player_battle_result_comp.pb.h"
#include "proto/scene/player_battle_result.pb.h"
#include "services/scene/battle/system/battle_result_history.h"
#include "thread_context/ecs_context.h"
// 冻结窗口内资产通道仍被战斗闸挡下的回归(2026-10-30):真实 Debit 入口 + 签名 + 资产通道账本。
#include "proto/common/component/asset_op_ledger_comp.pb.h"
#include "security/token_security.h"
#include "services/scene/player/system/asset_op_auth.h"
#include "services/scene/player/system/asset_op_system.h"
#include "table/proto/tip/asset_error_tip.pb.h"

// 访问生产共用入口；不复制金币和任务副作用实现，不连接 Redis 或登录账号。
class PlayerBattleSettlementTestAccess {
public:
    static bool Snapshot(entt::entity player, BattlePlayerSnapshot& snapshot, uint32_t& errorTipId) {
        return PlayerBattleSystem::BuildBattleSnapshot(player, snapshot, errorTipId);
    }
    static bool Apply(entt::entity player, const BattleSettlementData& settlement) {
        return PlayerBattleSystem::ApplySettlementToEntity(player, settlement);
    }
    static bool LoginRecheckPending(entt::entity player) {
        return PlayerBattleSystem::IsLoginRecheckPending(player);
    }
    static void RunLoginRechecks() {
        PlayerBattleSystem::RunLoginRechecks();
    }
    static void ReleaseExpiredFightingFreeze(entt::entity player, uint64_t playerId, uint64_t battleId) {
        PlayerBattleSystem::ReleaseExpiredFightingFreeze(player, playerId, battleId);
    }
    static void ReapExpiredFreezes(uint64_t nowMs) {
        PlayerBattleSystem::ReapExpiredFreezes(nowMs);
    }
    static uint64_t ExpiredFightingBattleId(entt::entity player) {
        return PlayerBattleSystem::ExpiredFightingBattleId(player);
    }
    static battle_lock::LockRebuildDecision DecideLockRebuild(entt::entity player, uint64_t lockBattleId) {
        return PlayerBattleSystem::DecideLockRebuildFor(player, lockBattleId);
    }
    // PrepareBattle 写锁的同一个入口(本文件的夹具没有组快照所需的加载组件,走不到 PrepareBattle 的写锁那一步)。
    static uint64_t WriteBattleLock(uint64_t playerId, uint64_t battleId) {
        return PlayerBattleSystem::WriteBattleLockOnPrepare(playerId, battleId);
    }
    // 重建复核应答的判定与撤销,生产回调走同一个函数。
    static void RebuiltFreezeRecheckReply(uint64_t playerId, uint64_t battleId, uint32_t attemptNumber,
                                          battle_lock::ReplyShape shape, int64_t integer) {
        PlayerBattleSystem::OnRebuiltFreezeRecheckReply(playerId, battleId, attemptNumber, shape, integer);
    }
};

namespace {

// 收件箱记账之后会请求存盘(真实现是 PlayerLifecycleSystem::SavePlayer)。
// 单测不连 Redis,注入一个只计数的假实现;返回 false = 本次没有产生写入,
// 于是「已提交」只能落在 PlayerLastPersistedSnapshotComp 上 —— 用例不提交就正是「效果已写、还没落库」这个最关键的中间态。
int gPersistCalls = 0;
bool CountingPersist(entt::entity) {
    ++gPersistCalls;
    return false;
}

// 条件删锁命令的注入发送器(PlayerBattleSystem::SetBattleLockReleaseSenderForTest):只记下 (player_id, battle_id) 与回包入口,
// 不连 Redis。用例自己决定回灌什么样的回包,走的是与生产同一个具名回包处理函数。
struct RecordedLockRelease {
    uint64_t playerId{0};
    uint64_t battleId{0};
    std::function<void(redisReply*)> onReply;
};
std::vector<RecordedLockRelease> gLockReleases;
bool RecordLockRelease(uint64_t playerId, uint64_t battleId, std::function<void(redisReply*)> onReply) {
    gLockReleases.push_back({playerId, battleId, std::move(onReply)});
    return true;
}

// FIGHTING 冻结到期时的 SQL 终局查询(PlayerBattleSystem::SetBattleTerminalQueryForTest,2026-11-06):本文件的夹具
// 不连 match,这些局也没有 SQL 原件,一律当场回「没有可裁决原件」(NO_ORIGINAL)—— 到期照常解冻,与续冻上线之前的
// 到期收尾相同。续冻本身(COMPLETE 未应用、有原件的 NONE、上限、查询失败、资产通道 RETRY)由 battle_freeze_hold_test.cpp 盯住。
bool AnswerNoTerminalYet(uint64_t, std::function<void(battle_freeze_hold::TerminalAnswer)> done) {
    done(battle_freeze_hold::TerminalAnswer::kNoOriginal);
    return true;
}

// 组队跟随唤醒的注入(PlayerBattleSystem::SetFollowWakeFnForTest):记下被唤醒的实体,以及那一刻已经发出的删锁命令数
// (跟随链读 battle:lock fail-closed,删锁命令必须先于它进 hiredis 管道)。
std::vector<entt::entity> gFollowWakes;
std::vector<size_t> gLockReleasesAtFollowWake;
void RecordFollowWake(entt::entity player) {
    gFollowWakes.push_back(player);
    gLockReleasesAtFollowWake.push_back(gLockReleases.size());
}

// 条件删锁脚本的整数回包(1 = 锁是这一次删掉的,0 = 锁不在或已易主)。
redisReply IntegerReply(long long value) {
    redisReply reply{};
    reply.type = REDIS_REPLY_INTEGER;
    reply.integer = value;
    return reply;
}

// 锁脚本观察点(PlayerBattleSystem::SetLockScriptObserverForTest)的记录:不连 Redis 也能盯住「这一次会发什么」。
// 记录只能放在文件级;单测线程独占,ScopedLockScriptRecorder 进出各清一次,不跨用例残留。
// 夹具在当前测试线程建立 loop 和任务作用域，不连接 Redis；默认拒绝重试调度，未取得应答时当场放弃，
// 续期在首发前登记的在途链随之摘除,所以每一次首发都会回调一次,不会被去重挡掉。
// 要驱动重试链(去重、门禁放弃)的用例再叠一层 ScopedLockRetryCapture(见下)。
struct LockScriptCall {
    std::string op;
    uint64_t playerId = 0;
    uint64_t battleId = 0;
    uint64_t ttlSec = 0;
    std::string ctxPayload;
};
std::vector<LockScriptCall> gLockScriptCalls;

void RecordLockScriptCall(const char* op, uint64_t playerId, uint64_t battleId, uint64_t ttlSec,
                          const std::string& ctxPayload) {
    gLockScriptCalls.push_back(LockScriptCall{op, playerId, battleId, ttlSec, ctxPayload});
}

bool RejectLockRetry(uint64_t, std::function<void()>) { return false; }

class ScopedLockScriptRecorder {
public:
    ScopedLockScriptRecorder() {
        if (!muduo::net::EventLoop::getEventLoopOfCurrentThread()) loop = std::make_unique<muduo::net::EventLoop>();
        if (!SceneTaskScope::IsAccepting()) tasks = std::make_unique<SceneTaskScope>(*muduo::net::EventLoop::getEventLoopOfCurrentThread());
        PlayerBattleSystem::SetLockRetrySchedulerForTest(&RejectLockRetry);
        gLockScriptCalls.clear();
        PlayerBattleSystem::SetLockScriptObserverForTest(&RecordLockScriptCall);
    }
    ~ScopedLockScriptRecorder() {
        tasks.reset();
        if (this->loop) {
            this->loop->queueInLoop([loop = this->loop.get()] { loop->quit(); });
            this->loop->wakeup();
            this->loop->loop();
        }
        PlayerBattleSystem::SetLockScriptSenderForTest(nullptr);
        PlayerBattleSystem::SetLockRetrySchedulerForTest(nullptr);
        PlayerBattleSystem::SetLockScriptObserverForTest(nullptr);
        gLockScriptCalls.clear();
    }
    ScopedLockScriptRecorder(const ScopedLockScriptRecorder&) = delete;
    ScopedLockScriptRecorder& operator=(const ScopedLockScriptRecorder&) = delete;
    // 瞬态组停止:维护 P1、普通停机、身份冲突的第一步。战斗锁的写入链归持久组,不随它停。
    void Stop() { if (tasks) tasks->Stop(); }
    // 拆除前的 StopAll:持久组也结束本地等待。
    void StopAll() { if (tasks) tasks->StopAll(); }
private:
    std::unique_ptr<muduo::net::EventLoop> loop;
    std::unique_ptr<SceneTaskScope> tasks;

};

// 某一种锁脚本被发送(回调观察点)的次数。
size_t LockScriptCount(const std::string& op) {
    return static_cast<size_t>(std::count_if(gLockScriptCalls.begin(), gLockScriptCalls.end(),
        [&op](const LockScriptCall& call) { return call.op == op; }));
}

// 锁写入 / 续期重试的调度器注入(PlayerBattleSystem::SetLockRetrySchedulerForTest):收下每一次「排下一次重试」,
// 由用例手动触发,代替单测线程上不存在的 EventLoop::runAfter。同样是不带捕获的函数指针,队列只能放在文件级。
std::vector<std::function<void()>> gCapturedLockRetries;

bool CaptureLockRetry(uint64_t /*delayMs*/, std::function<void()> fire) {
    gCapturedLockRetries.push_back(std::move(fire));
    return true;
}

// 触发最早排上的一次重试。没有可触发的返回 false。
bool FireNextLockRetry() {
    if (gCapturedLockRetries.empty()) return false;
    auto fire = std::move(gCapturedLockRetries.front());
    gCapturedLockRetries.erase(gCapturedLockRetries.begin());
    fire();
    return true;
}

// 用例结束时把收下的重试链全部跑到终态:续期的在途登记是 thread_local,链不走到终态就会残留到后面的用例。
class ScopedLockRetryCapture {
public:
    ScopedLockRetryCapture() {
        gCapturedLockRetries.clear();
        PlayerBattleSystem::SetLockRetrySchedulerForTest(&CaptureLockRetry);
    }
    ~ScopedLockRetryCapture() {
        for (int guard = 0; guard < 256 && FireNextLockRetry(); ++guard) {
        }
        PlayerBattleSystem::SetLockRetrySchedulerForTest(nullptr);
        gCapturedLockRetries.clear();
    }
    ScopedLockRetryCapture(const ScopedLockRetryCapture&) = delete;
    ScopedLockRetryCapture& operator=(const ScopedLockRetryCapture&) = delete;
};

bool ArmSettlementMissionItemSegment(uint64_t lo = 100000, uint64_t hi = 200000) {
    auto& client = tlsGuidSegmentRegistry.Get(GuidKind::kItem);
    client.Reset();
    GuidSegmentClient::Options options;
    options.mixIds = false;
    options.kindName = "item";
    options.initialStep = 100000;
    if (!client.Enable(options, [](const std::string&, uint32_t) { return true; },
        [](GuidSegmentClient::TimerKind, double, std::function<void()>) {}, [] { return 0.0; })) return false;
    client.Warm();
    client.OnResponse(0, lo, hi);
    return client.IsReady();
}

class PlayerMissionWithoutSinkTest : public testing::Test {
protected:
    void SetUp() override {
        mission_samples::Install();
        ItemTableManager::Instance().Load();
        DungeonTableManager::Instance().Load();
        MonsterTableManager::Instance().Load();
        ASSERT_TRUE(ArmSettlementMissionItemSegment());
        // 结算入口要核对已确认的入场身份(ApplySettlementToEntity)。
        RoleAdmissionSystem::Dependencies dependencies;
        common::base::RoleAdmissionIdentity identity;
        identity.set_player_id(kPlayerId); identity.set_generation(1); identity.set_owner_revision(1);
        identity.set_owner_epoch(7); identity.set_scene_instance_id("battle-sql-test-scene");
        dependencies.confirmedAdmissions.push_back(identity);
        admission = std::make_unique<RoleAdmissionSystem::ScopedDependencies>(std::move(dependencies));
        player = tlsEcs.actorRegistry.create();
        tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, kPlayerId);
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 7;
        auto& bags = tlsEcs.actorRegistry.emplace<PlayerBagsComp>(player);
        for (auto& bag : bags.bags) bag.SetPlayerGuid(kPlayerId);
        ASSERT_EQ(kSuccess, PlayerMissionSystem::Initialize(player));
        tlsEcs.actorRegistry.emplace<BaseAttributesComp>(player).set_health(100);
        tlsEcs.actorRegistry.emplace<DerivedAttributesComp>(player).set_max_health(100);
        tlsEcs.actorRegistry.emplace<CurrencyComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerCurrencyComp>(player);
        // 近期战斗结果与赛季进度均属持久组件,生产里由加载创建;激活赛季期间结算缺 PlayerSeasonComp 会整笔 DEFER。
        tlsEcs.actorRegistry.emplace<PlayerBattleResultComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerSeasonComp>(player);
        ASSERT_TRUE(tlsEcs.playerList.emplace(kPlayerId, player).second);
    }
    void TearDown() override {
        tlsEcs.playerList.erase(kPlayerId);
        if (tlsEcs.actorRegistry.valid(player)) tlsEcs.actorRegistry.destroy(player);
        admission.reset();
        EXPECT_TRUE(ArmSettlementMissionItemSegment(1, uint64_t{1} << 54));
    }
    MissionsComp& Missions() { return tlsEcs.actorRegistry.get<MissionsContainerComp>(player).map.at(0); }
    Bag& Inventory() { return tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory]; }
    static constexpr Guid kPlayerId = 88448844;
    entt::entity player{entt::null};
    std::unique_ptr<RoleAdmissionSystem::ScopedDependencies> admission;
};

TEST_F(PlayerMissionWithoutSinkTest, BattleKillCompletesAndAutoGrantsWithoutAnyDispatcherSink) {
    ASSERT_TRUE(tlsEcs.dispatcher.sink<ConditionEvent>().empty());
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 4, 1000));
    Inventory().SetCapacityForRestore(4);
    BattleSettlementData settlement;
    settlement.set_player_id(kPlayerId);
    settlement.set_battle_id(801);
    settlement.set_health(100);
    auto* defeat = settlement.add_defeated_monsters();
    defeat->set_monster_config_id(1);
    defeat->set_count(1);

    EXPECT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));

    EXPECT_TRUE(Missions().IsComplete(4));
    EXPECT_FALSE(Missions().IsClaimable(4));
    uint32_t itemCount = 0;
    Inventory().ForEachItem([&itemCount](Guid, const ItemComp& item) { itemCount += item.size(); });
    EXPECT_EQ(4u, itemCount);
}

// 只为结算幂等用例调整内存表行,析构时还原;不把虚构怪物声明成正式副本来源。
class ScopedSettlementMissionRows {
public:
    bool Install() {
        mission_samples::Install();
        auto* mission = const_cast<MissionTable*>(MissionTableManager::Instance().FindByIdSilent(4).first);
        auto* first = const_cast<ConditionTable*>(ConditionTableManager::Instance().FindByIdSilent(1).first);
        auto* second = const_cast<ConditionTable*>(ConditionTableManager::Instance().FindByIdSilent(2).first);
        if (mission == nullptr || first == nullptr || second == nullptr) return false;
        missionBefore = *mission;
        firstBefore = *first;
        secondBefore = *second;
        installed = true;
        mission->clear_condition_id();
        mission->add_condition_id(1);
        mission->add_condition_id(2);
        mission->clear_target_count();
        mission->add_target_count(100);
        mission->add_target_count(100);
        first->clear_condition1();
        first->add_condition1(7001);
        second->clear_condition1();
        second->add_condition1(7002);
        return true;
    }
    ~ScopedSettlementMissionRows() {
        if (!installed) return;
        *const_cast<MissionTable*>(MissionTableManager::Instance().FindByIdSilent(4).first) = missionBefore;
        *const_cast<ConditionTable*>(ConditionTableManager::Instance().FindByIdSilent(1).first) = firstBefore;
        *const_cast<ConditionTable*>(ConditionTableManager::Instance().FindByIdSilent(2).first) = secondBefore;
    }
private:
    MissionTable missionBefore;
    ConditionTable firstBefore;
    ConditionTable secondBefore;
    bool installed{false};
};

class PlayerBattleSettlementTest : public testing::Test {
protected:
    void SetUp() override {
        // 缓存跨实体生命周期，所以每个测试/重复运行分配不同真实身份。
        static uint64_t nextPlayer = 9876500;
        playerId = ++nextPlayer;
        RoleAdmissionSystem::Dependencies dependencies;
        common::base::RoleAdmissionIdentity identity;
        identity.set_player_id(playerId); identity.set_generation(1); identity.set_owner_revision(1);
        identity.set_owner_epoch(7); identity.set_scene_instance_id("battle-sql-test-scene");
        dependencies.confirmedAdmissions.push_back(identity);
        admission = std::make_unique<RoleAdmissionSystem::ScopedDependencies>(std::move(dependencies));
        ASSERT_TRUE(missionRows.Install());
        CreatePlayerEntity();
        RegisterPlayer();
        settlement.set_player_id(playerId);
        settlement.set_battle_id(701);
        settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
        settlement.set_health(80);
        settlement.set_mana(20);
        settlement.set_gold_gain(12);
        for (const auto configId : {uint32_t{7002}, uint32_t{7001}}) {
            auto* defeat = settlement.add_defeated_monsters();
            defeat->set_monster_config_id(configId);
            defeat->set_count(1);
        }
        gPersistCalls = 0;
        // 删锁命令与跟随唤醒一律走记录器:单测不连 Redis,也要能断言「发没发、发给谁、回包之后做了什么」。
        gLockReleases.clear();
        gFollowWakes.clear();
        gLockReleasesAtFollowWake.clear();
        PlayerBattleSystem::SetBattleLockReleaseSenderForTest(&RecordLockRelease);
        PlayerBattleSystem::SetFollowWakeFnForTest(&RecordFollowWake);
        PlayerBattleSystem::SetBattleTerminalQueryForTest(&AnswerNoTerminalYet);
    }
    // 背包候选与收件箱状态机按 player_id 现取实体(tlsEcs.GetPlayer)。重建实体后必须重新登记。
    void RegisterPlayer() {
        tlsEcs.playerList.erase(playerId);
        tlsEcs.playerList.emplace(playerId, player);
    }
    void TearDown() override {
        PlayerBattleSystem::SetBattleLockReleaseSenderForTest(nullptr);
        PlayerBattleSystem::SetFollowWakeFnForTest(nullptr);
        PlayerBattleSystem::SetBattleTerminalQueryForTest(nullptr);
        gLockReleases.clear();
        gFollowWakes.clear();
        gLockReleasesAtFollowWake.clear();
        tlsEcs.playerList.erase(playerId);
        if (tlsEcs.actorRegistry.valid(player)) tlsEcs.actorRegistry.destroy(player);
        admission.reset();
    }
    void CreatePlayerEntity() {
        player = tlsEcs.actorRegistry.create();
        tlsEcs.actorRegistry.emplace<ClientRequestLedgerComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, Guid{playerId});
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 7;
        tlsEcs.actorRegistry.emplace<PlayerRoleAdmissionComp>(player, std::uint64_t{1}, std::uint64_t{1});
        auto& attributes = tlsEcs.actorRegistry.emplace<BaseAttributesComp>(player);
        attributes.set_health(100);
        attributes.set_mana(50);
        auto& derived = tlsEcs.actorRegistry.emplace<DerivedAttributesComp>(player);
        derived.set_max_health(100);
        derived.set_max_mana(50);
        tlsEcs.actorRegistry.emplace<CurrencyComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerCurrencyComp>(player);
        // 近期战斗结果与赛季进度均属持久组件,生产里由加载创建;激活赛季期间结算缺 PlayerSeasonComp 会整笔 DEFER。
        tlsEcs.actorRegistry.emplace<PlayerBattleResultComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerSeasonComp>(player);
        ASSERT_EQ(kSuccess, PlayerMissionSystem::Initialize(player));
        // 规则入口接取受控任务;正式可达性由独立的真实任务4无sink用例验证。
        auto& missions = tlsEcs.actorRegistry.get<MissionsContainerComp>(player).map.at(0);
        ASSERT_EQ(kSuccess, MissionSystem::AcceptMission({player, 4}, missions, MissionConfig::GetSingleton()));
    }
    // 模拟收件箱账本落进一次提交:快照只在提交之后才替换。
    void CommitInboxLedgerSnapshot() {
        PlayerAllData persisted;
        auto* first = persisted.mutable_player_database_data();
        first->set_player_id(playerId);
        first->mutable_inbox_ledger()->CopyFrom(tlsEcs.actorRegistry.get<PlayerInboxLedgerComp>(player));
        persisted.set_last_save_seq(++saveSeq);
        const auto source = std::make_shared<const PlayerAllData>(persisted);
        const auto committed = RoleAdmissionSystem::CaptureSnapshotCommit(player, source, 7, saveSeq);
        ASSERT_TRUE(static_cast<bool>(committed));
        committed();
        tlsEcs.actorRegistry.get_or_emplace<PlayerLastPersistedSnapshotComp>(player).Replace(*source);
    }
    uint32_t KillProgressAt(int slot) const {
        const auto* container = tlsEcs.actorRegistry.try_get<MissionsContainerComp>(player);
        const auto* missions = container != nullptr ? container->Get(0) : nullptr;
        if (missions == nullptr) return 0;
        const auto& active = missions->GetMissionList().missions();
        const auto it = active.find(4);
        if (it == active.end() || slot >= it->second.progress_size()) return 0;
        return it->second.progress(slot);
    }
    uint32_t KillProgress() const { return KillProgressAt(0) + KillProgressAt(1); }
    // 本人近期战斗结果的持久列表(含还没公开的局)与客户端查询看到的(只含已公开的局)。
    const PlayerBattleResultComp& Results() const { return tlsEcs.actorRegistry.get<PlayerBattleResultComp>(player); }
    GetRecentBattleResultsResponse QueryResults() const {
        GetRecentBattleResultsResponse response;
        EXPECT_EQ(static_cast<uint32_t>(kSuccess), PlayerBattleSystem::GetRecentBattleResults(player, response));
        return response;
    }
    void AddCurrencyGain(uint32_t type, uint64_t amount) {
        auto* gain = settlement.add_currency_gains();
        gain->set_currency_type(type);
        gain->set_amount(amount);
    }
    void ExpectCurrencySettlementRejectedWithoutEffects() {
        const auto currencyBefore = tlsEcs.actorRegistry.get<CurrencyComp>(player).SerializeAsString();
        EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
        EXPECT_EQ(currencyBefore, tlsEcs.actorRegistry.get<CurrencyComp>(player).SerializeAsString());
        EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
        EXPECT_EQ(50u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).mana());
        EXPECT_EQ(0u, KillProgress());
        EXPECT_EQ(0, gPersistCalls);
        EXPECT_EQ(0, Results().entries_size()) << "被拒的结算不记近期结果";
    }
    entt::entity player{entt::null};
    uint64_t playerId{};
    BattleSettlementData settlement;
    ScopedSettlementMissionRows missionRows;
    std::unique_ptr<RoleAdmissionSystem::ScopedDependencies> admission;
    uint64_t saveSeq{0};
};

TEST_F(PlayerBattleSettlementTest, QualifyingBattleCreditsMaterialAllowanceWithAllSettlementEffects) {
    settlement.set_match_mode(4); // 正式单人 PVE。
    settlement.set_total_rounds(3);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    const auto& allowance = tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).material_reward();
    EXPECT_EQ(10u, allowance.available_units());
    EXPECT_EQ(10u, allowance.lifetime_earned());
    EXPECT_EQ(0u, allowance.available_tradable_units());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    ASSERT_EQ(1, Results().entries_size());
    EXPECT_EQ(10u, Results().entries(0).material_credit_units_added());
    EXPECT_EQ(0u, Results().entries(0).material_tradable_units_added());
    EXPECT_FALSE(Results().entries(0).material_pvp_loss_ineligible());
}

TEST_F(PlayerBattleSettlementTest, MissingMaterialLedgerDefersQualifyingBattleBeforeGoldHealthAndMissions) {
    settlement.set_match_mode(4);
    settlement.set_total_rounds(3);
    tlsEcs.actorRegistry.remove<ClientRequestLedgerComp>(player);
    ExpectCurrencySettlementRejectedWithoutEffects();
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<ClientRequestLedgerComp>(player));
    tlsEcs.actorRegistry.emplace<ClientRequestLedgerComp>(player);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(10u, tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).material_reward().available_units());
}

TEST_F(PlayerBattleSettlementTest, InvalidBattleCurrencyDoesNotPublishPreparedMaterialAllowance) {
    settlement.set_match_mode(4);
    settlement.set_total_rounds(3);
    auto* invalid = settlement.add_currency_gains();
    invalid->set_currency_type(std::numeric_limits<uint32_t>::max());
    invalid->set_amount(1);
    const auto before = tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).SerializeAsString();
    ExpectCurrencySettlementRejectedWithoutEffects();
    EXPECT_EQ(before, tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).SerializeAsString());
}

TEST_F(PlayerBattleSettlementTest, ExperienceGainCreditsPersistedTotalAndResultWithoutChangingLevel) {
    auto& level = tlsEcs.actorRegistry.emplace<LevelComp>(player);
    level.set_level(42);
    level.set_total_exp(250);
    settlement.set_exp_gain(100);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(350u, level.total_exp());
    EXPECT_EQ(42u, level.level()); // 未配置升级曲线，不能擅自改等级。
    ASSERT_EQ(1, Results().entries_size());
    EXPECT_EQ(100u, Results().entries(0).exp_gain());
}

TEST_F(PlayerBattleSettlementTest, MissingExperienceComponentDefersWholeSettlementAndCanRetryAfterLoad) {
    settlement.set_exp_gain(100);
    ExpectCurrencySettlementRejectedWithoutEffects();
    auto& level = tlsEcs.actorRegistry.emplace<LevelComp>(player);
    level.set_level(1);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(100u, level.total_exp());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
}

TEST_F(PlayerBattleSettlementTest, ExperienceOverflowDefersAllEffectsAndExactUint64LimitCanApply) {
    auto& level = tlsEcs.actorRegistry.emplace<LevelComp>(player);
    level.set_level(90); // 携带的超上限存储等级也不得因经验入账被压回本版本上限。
    level.set_total_exp(std::numeric_limits<uint64_t>::max() - 99);
    settlement.set_exp_gain(100);
    ExpectCurrencySettlementRejectedWithoutEffects();
    EXPECT_EQ(std::numeric_limits<uint64_t>::max() - 99, level.total_exp());
    level.set_total_exp(std::numeric_limits<uint64_t>::max() - 100);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(std::numeric_limits<uint64_t>::max(), level.total_exp());
    EXPECT_EQ(90u, level.level());
    EXPECT_EQ(100u, Results().entries(0).exp_gain());
}

TEST_F(PlayerBattleSettlementTest, NewCurrencyGainsDoNotImplicitlyAddLegacyGold) {
    AddCurrencyGain(kCurrencyDiamond, 5);

    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(5u, CurrencySystem::GetBalance(player, kCurrencyDiamond));
}

TEST_F(PlayerBattleSettlementTest, LegacyGoldGainStillAppliesWithoutNewCurrencyGains) {
    ASSERT_EQ(0, settlement.currency_gains_size());
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyDiamond));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyBindDiamond));
}

// 故意把坏币种放在有效金币之后，证明预检覆盖整笔，而不是边校验边入账。
TEST_F(PlayerBattleSettlementTest, InvalidLaterCurrencyRejectsAllEffectsAndCanRetryAfterCorrection) {
    AddCurrencyGain(kCurrencyGold, 12);
    AddCurrencyGain(kCurrencyMax, 5);
    ExpectCurrencySettlementRejectedWithoutEffects();

    settlement.mutable_currency_gains(1)->set_currency_type(kCurrencyDiamond);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(5u, CurrencySystem::GetBalance(player, kCurrencyDiamond));
}

TEST_F(PlayerBattleSettlementTest, DuplicateCurrencyRejectsBeforeAnyCredit) {
    AddCurrencyGain(kCurrencyGold, 12);
    AddCurrencyGain(kCurrencyGold, 3);
    ExpectCurrencySettlementRejectedWithoutEffects();
}

TEST_F(PlayerBattleSettlementTest, OversizedLaterCurrencyRejectsBeforeAnyCredit) {
    AddCurrencyGain(kCurrencyGold, 12);
    AddCurrencyGain(kCurrencyDiamond,
        static_cast<uint64_t>(std::numeric_limits<int64_t>::max()) + 1);
    ExpectCurrencySettlementRejectedWithoutEffects();
}

TEST_F(PlayerBattleSettlementTest, LegacyGoldAboveSignedCreditRangeRejectsAllEffects) {
    settlement.set_gold_gain(static_cast<uint64_t>(std::numeric_limits<int64_t>::max()) + 1);
    ExpectCurrencySettlementRejectedWithoutEffects();
}

TEST_F(PlayerBattleSettlementTest, LargestSignedCurrencyGainIsCreditedWithoutNarrowing) {
    const auto amount = static_cast<uint64_t>(std::numeric_limits<int64_t>::max());
    AddCurrencyGain(kCurrencyDiamond, amount);

    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(amount, CurrencySystem::GetBalance(player, kCurrencyDiamond));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
}

TEST_F(PlayerBattleSettlementTest, LaterCurrencyBalanceOverflowRejectsBeforeEarlierCredit) {
    const auto largestCredit = std::numeric_limits<int64_t>::max();
    ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyDiamond, largestCredit));
    ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyDiamond, largestCredit));
    ASSERT_EQ(std::numeric_limits<uint64_t>::max() - 1,
              CurrencySystem::GetBalance(player, kCurrencyDiamond));
    AddCurrencyGain(kCurrencyGold, 12);
    AddCurrencyGain(kCurrencyDiamond, 2);
    ExpectCurrencySettlementRejectedWithoutEffects();
}

TEST_F(PlayerBattleSettlementTest, MissingCurrencyDebtComponentRejectsAllCurrencyGainsWithoutCreatingIt) {
    AddCurrencyGain(kCurrencyGold, 12);
    AddCurrencyGain(kCurrencyDiamond, 5);
    tlsEcs.actorRegistry.remove<PlayerCurrencyComp>(player);
    ExpectCurrencySettlementRejectedWithoutEffects();
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<PlayerCurrencyComp>(player));

    tlsEcs.actorRegistry.emplace<PlayerCurrencyComp>(player);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(5u, CurrencySystem::GetBalance(player, kCurrencyDiamond));
}

TEST_F(PlayerBattleSettlementTest, ZeroCurrencyGainSuppressesLegacyGoldWithoutCallingCredit) {
    AddCurrencyGain(kCurrencyDiamond, 0);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyDiamond));
    EXPECT_EQ(2u, KillProgress());
}

TEST_F(PlayerBattleSettlementTest, CurrencyFailureLeavesSideEffectsAndFreezeUntouchedAndCanRetry) {
    tlsEcs.actorRegistry.remove<CurrencyComp>(player);
    tlsEcs.actorRegistry.emplace<InBattleComp>(player).set_battle_id(settlement.battle_id());
    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health(), 100u);
    EXPECT_EQ(tlsEcs.actorRegistry.get<BaseAttributesComp>(player).mana(), 50u);
    EXPECT_EQ(0u, KillProgress());
    EXPECT_TRUE(tlsEcs.actorRegistry.all_of<InBattleComp>(player));
    tlsEcs.actorRegistry.emplace<CurrencyComp>(player);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 12u);
    EXPECT_EQ(KillProgress(), 2u);
}

// 空宠物列表是合法持久状态；整个组件缺失则是加载故障，不能跳过宝宝后仍发金币、记整笔水位。
TEST_F(PlayerBattleSettlementTest, MissingPetComponentRejectsBeforeCurrencyAndHealthChanges) {
    settlement.add_pets()->set_pet_id(901);
    ASSERT_FALSE(tlsEcs.actorRegistry.all_of<PlayerPetComp>(player));

    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(50u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).mana());
    EXPECT_EQ(0u, KillProgress());
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<PlayerPetComp>(player));
}

TEST_F(PlayerBattleSettlementTest, MissingBagComponentRejectsBeforeCurrencyAndHealthChanges) {
    auto* gained = settlement.add_items_gained();
    gained->set_item_table_id(7001);
    gained->set_count(1);
    ASSERT_FALSE(tlsEcs.actorRegistry.all_of<PlayerBagsComp>(player));

    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(0u, KillProgress());
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<PlayerBagsComp>(player));
}

TEST_F(PlayerBattleSettlementTest, MissingDerivedAttributesRejectsBeforeCurrencyAndCanRetryAfterRecovery) {
    tlsEcs.actorRegistry.remove<DerivedAttributesComp>(player);

    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(0u, KillProgress());
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<DerivedAttributesComp>(player));

    auto& derived = tlsEcs.actorRegistry.emplace<DerivedAttributesComp>(player);
    derived.set_max_health(100);
    derived.set_max_mana(50);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(80u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
}

TEST_F(PlayerBattleSettlementTest, MissingMissionComponentRejectsBeforeCurrencyAndProgressChanges) {
    tlsEcs.actorRegistry.remove<MissionsContainerComp>(player);

    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(0u, KillProgress());
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<MissionsContainerComp>(player));
}

TEST_F(PlayerBattleSettlementTest, SnapshotRejectsMissingPersistentOrDerivedInputsBeforeChangingOutput) {
    auto& registry = tlsEcs.actorRegistry;
    registry.emplace<LevelComp>(player);
    registry.emplace<PlayerUint32Comp>(player);
    registry.emplace<PlayerProfileComp>(player);
    registry.emplace<PlayerSkillListComp>(player);
    registry.emplace<PlayerPetComp>(player);
    registry.emplace<PlayerBagsComp>(player);

    const auto expectRefusedWithout = [&]<typename Comp>() {
        registry.remove<Comp>(player);
        BattlePlayerSnapshot snapshot;
        snapshot.set_player_id(901);
        uint32_t errorTipId = kSuccess;
        EXPECT_FALSE(PlayerBattleSettlementTestAccess::Snapshot(player, snapshot, errorTipId));
        EXPECT_EQ(kServiceUnavailable, errorTipId);
        EXPECT_EQ(901u, snapshot.player_id());
        EXPECT_FALSE(registry.all_of<Comp>(player));
        registry.emplace<Comp>(player);
    };
    expectRefusedWithout.template operator()<LevelComp>();
    expectRefusedWithout.template operator()<PlayerUint32Comp>();
    expectRefusedWithout.template operator()<PlayerProfileComp>();
    expectRefusedWithout.template operator()<PlayerSkillListComp>();
    expectRefusedWithout.template operator()<PlayerPetComp>();
    expectRefusedWithout.template operator()<PlayerBagsComp>();
    expectRefusedWithout.template operator()<DerivedAttributesComp>();
}

TEST_F(PlayerBattleSettlementTest, MissingAttributesCanRetryWithoutPrematureGoldCredit) {
    tlsEcs.actorRegistry.remove<BaseAttributesComp>(player);
    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
    EXPECT_EQ(0u, KillProgress());
    tlsEcs.actorRegistry.emplace<BaseAttributesComp>(player).set_health(100);
    EXPECT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 12u);
}

TEST_F(PlayerBattleSettlementTest, WrongPlayerCannotApplyOrPoisonValidRetry) {
    settlement.set_player_id(playerId + 1);
    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
    EXPECT_EQ(0u, KillProgress());
    settlement.set_player_id(playerId);
    EXPECT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 12u);
}
} // namespace

// ---------------------------------------------------------------------------
// 整笔可应用判据,以及收件箱执行入口(ApplyInboxSettlement)。
// 结算只走收件箱:效果与永久域水位在同一份快照里,同生共死;去重在 PlayerInboxSystem。
// ---------------------------------------------------------------------------

namespace {

// 冻结期必须整笔延后,而不是只挡金币和道具。
// 一笔「只有 HP + 击杀事实、没有金币也没有掉落」的 PVE 结算(打空怪,完全正常)
// 若穿过一道只看 gold/items 的窄闸:任务进度被推、血量被改,而此刻存盘被硬性跳过,改动随实体销毁一起没。
TEST_F(PlayerBattleSettlementTest, FrozenPlayerDefersSettlementWithNoGoldOrItems) {
    settlement.set_gold_gain(0);
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);

    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(0u, KillProgress());
    EXPECT_EQ(tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health(), 100u);
    EXPECT_EQ(gPersistCalls, 0);

    // 解冻后照常应用,奖励一次不差 —— 延后不是丢弃。
    tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(KillProgress(), 2u);
}

// 归属交接一挂上,存盘入口开头就直接跳过写盘。此时应用等于改了一份永远落不了盘
// 的内存态,必须整笔延后,条目留在收件箱,由目的地节点重拉。
TEST_F(PlayerBattleSettlementTest, TravelHandoffDefersWholeSettlement) {
    auto& handoff = tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
    handoff.requestedAtMs = 42;

    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
    EXPECT_EQ(0u, KillProgress());
}

// 全服 GainBlock 与单人 GM 封禁口径相同(InboxGoldBlockSkipsOnlyGoldAndAppliesTheRest):封禁是终局业务决定,
// 被封的币种这一局整笔不入账、解封后不补发,其余效果照常应用,结算整笔算已应用(收件箱据此记 APPLIED)。
// 2026-11-05 之前是整笔延后、解封后整笔补发:封禁期间这一局到不了 APPLIED,Match 的 ready 票一直占着。
TEST_F(PlayerBattleSettlementTest, GlobalCurrencyGainBlockSkipsOnlyBlockedGoldAndAppliesTheRest) {
    struct ScopedGlobalGoldBlock {
        const uint32_t gold = static_cast<uint32_t>(kCurrencyGold);
        const bool wasBlocked =
            GainBlockService::IsGloballyBlocked(GainBlockService::GainType::kCurrency, gold);
        ScopedGlobalGoldBlock() { GainBlockService::BlockGlobal(GainBlockService::GainType::kCurrency, gold); }
        ~ScopedGlobalGoldBlock() {
            if (!wasBlocked) GainBlockService::UnblockGlobal(GainBlockService::GainType::kCurrency, gold);
        }
    };
    ScopedGlobalGoldBlock block;
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u) << "被封的币种整笔不入账";
    EXPECT_EQ(KillProgress(), 2u);
    EXPECT_EQ(tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health(), 80u);
    EXPECT_TRUE(GainBlockService::IsGloballyBlocked(GainBlockService::GainType::kCurrency, block.gold)) << "结算不改封禁状态";
    ASSERT_EQ(1, Results().entries_size()) << "已应用的局照常记近期结果";
    EXPECT_EQ(0, Results().entries(0).currencies_size()) << "近期结果只记实际入账,被跳过的币种不记";
}

// 重复消费由PlayerInboxSystem永久域水位验证。
TEST_F(PlayerBattleSettlementTest, InboxSettlementUsesWholeEffectInputsWithoutOwnSave) {
    const auto result = PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString());
    EXPECT_EQ(PlayerInboxExecKind::kApplied, result.kind);
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(80u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(0, gPersistCalls) << "执行器不独立落盘：由Inbox效果+永久游标同快照保存";
}

// battle 节点的奖励档按同一张取值表(proto/common/base/currency_type.proto)校验,本二进制不认识的币种只可能来自
// 更新版本的 battle 节点:版本错位,收件箱停用本域、实体重建后重拉。不是 DEFER:会话内永远不会认识它,本地续做只会空转。
// 整笔零副作用;同包里与版本无关的坏项(重复币种)先判出,仍按原口径延后(混版本持久字段保护设计 §12)。
TEST_F(PlayerBattleSettlementTest, InboxSettlementWithCurrencyUnknownToThisVersionReportsVersionSkew) {
    AddCurrencyGain(kCurrencyGold, 12);
    AddCurrencyGain(static_cast<uint32_t>(kCurrencyMax), 5);
    ASSERT_FALSE(IsKnownCurrencyType(static_cast<uint32_t>(kCurrencyMax)));
    const auto currencyBefore = tlsEcs.actorRegistry.get<CurrencyComp>(player).SerializeAsString();

    EXPECT_EQ(PlayerInboxExecKind::kVersionSkew, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(currencyBefore, tlsEcs.actorRegistry.get<CurrencyComp>(player).SerializeAsString()) << "已知币种也不先入账";
    EXPECT_EQ(0u, KillProgress());
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(0, gPersistCalls);

    AddCurrencyGain(kCurrencyGold, 3);
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind)
        << "重复币种与版本无关,先于版本错位判出";
    EXPECT_EQ(currencyBefore, tlsEcs.actorRegistry.get<CurrencyComp>(player).SerializeAsString());
}

// 单人 GM 封禁了金币:这一局的金币整笔不入账、也不抵欠款(与 AddCurrency 拒绝被封币种的口径一致),
// 解封后不补发;HP 与击杀照常,执行器回 APPLIED。2026-11-05 之前整笔 DEFER:封禁期间这一局到不了 APPLIED
// (Match 的 ready 票停在 state 3,玩家不能再排全球匹配),解封后又整笔补发,违背封禁本意。
TEST_F(PlayerBattleSettlementTest, InboxGoldBlockSkipsOnlyGoldAndAppliesTheRest) {
    ASSERT_EQ(kSuccess, CurrencySystem::BlockCurrency(player, kCurrencyGold));
    // 欠款额大于这一局的金币:万一被错误入账,欠款也只会部分抵扣、不被删除,下面的引用一直有效。
    auto& debt = tlsEcs.actorRegistry.get<PlayerCurrencyComp>(player).debts[static_cast<uint32_t>(kCurrencyGold)];
    debt.owed = 100;
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "被封的币种整笔不入账";
    EXPECT_EQ(0u, debt.paid) << "被封的币种也不抵欠款";
    EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(80u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_TRUE(CurrencySystem::IsCurrencyBlocked(player, kCurrencyGold)) << "结算不改封禁状态";
    ASSERT_EQ(1, Results().entries_size()) << "已应用的局照常记近期结果";
    EXPECT_EQ(0, Results().entries(0).currencies_size()) << "近期结果只记实际入账,被跳过的币种不记";
}

TEST_F(PlayerBattleSettlementTest, InboxChecksNetGoldAfterActiveDebtAndNeverWrapsBalance) {
    auto& currency = tlsEcs.actorRegistry.get<CurrencyComp>(player);
    currency.mutable_values()->Resize(static_cast<int>(kCurrencyMax), 0);
    currency.set_values(static_cast<int>(kCurrencyGold), std::numeric_limits<uint64_t>::max() - 5);
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(0u, KillProgress());
    auto& debt = tlsEcs.actorRegistry.get<PlayerCurrencyComp>(player).debts[static_cast<uint32_t>(kCurrencyGold)];
    debt.owed = 10;
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(std::numeric_limits<uint64_t>::max() - 3, CurrencySystem::GetBalance(player, kCurrencyGold));
}

TEST_F(PlayerBattleSettlementTest, InboxMissingPlayerMissionScopeCannotDropKillOrCreditGold) {
    tlsEcs.actorRegistry.get<MissionsContainerComp>(player).map.clear();
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
}

TEST_F(PlayerBattleSettlementTest, InboxUnownedPetSkipsOnlyRetiredPetEffect) {
    auto& pets = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
    settlement.add_pets()->set_pet_id(911);
    const auto before = pets.SerializeAsString();
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(before, pets.SerializeAsString());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(80u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
}

// 玩家还带着这只宝宝,它的种类在本节点 Pet 表里查不到:整笔 DEFER、零副作用,不跳过这一只(2026-11-12)。
// Pet 表与 Item 表同一条规则(行 id 只增不删,cfg_ids_permanent):查不到只可能是这一行还没热更到本节点,或宝宝来自更新版本;
// 跳过就永久丢掉它的战后终值。原先按「种类行可能被删」只跳过这一只、其余照常 APPLIED
// (原名 InboxMissingPetTableSkipsOnlyThatPetEffect)。
TEST_F(PlayerBattleSettlementTest, InboxPetConfigUnknownToThisNodeDefersWholeSettlement) {
    auto& pets = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
    auto* pet = pets.add_pets(); pet->set_pet_id(911); pet->set_pet_table_id(UINT32_MAX); pet->set_health(17);
    settlement.add_pets()->set_pet_id(911);
    const auto before = pets.SerializeAsString();
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(before, pets.SerializeAsString());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "同一笔里的金币也不先发";
    EXPECT_EQ(0u, KillProgress());
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(0, Results().entries_size()) << "延后的结算不记近期结果";
}

// 整笔延后的那一局,热更把这只宝宝的种类行补到本节点之后重试即 APPLIED:宝宝的战后终值照写,金币与击杀到账。
// 摘行与热更的手法同 ScopedItemRowsNotYetHotUpdated:从主键索引里摘掉 = 还没热更到,重新加载整张表 = 热更到了。
TEST_F(PlayerBattleSettlementTest, InboxSettlementAppliesOnRetryOnceThePetRowIsHotUpdated) {
    PetTableManager::Instance().Load(); AttributePoolTableManager::Instance().Load();
    ASSERT_GT(PetTableManager::Instance().FindAll().data_size(), 0);
    ASSERT_FALSE(AttributePoolTableManager::Instance().GetByOwnerType(PetSystem::kPoolOwnerPet).empty())
        << "前置:宝宝属性池有配,否则这只宝宝的效果会按 pet_pool_missing 跳过";
    const uint32_t petTableId = PetTableManager::Instance().FindAll().data(0).id();
    auto& pets = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
    auto* pet = pets.add_pets(); pet->set_pet_id(911); pet->set_pet_table_id(petTableId); pet->set_health(17);
    auto* effect = settlement.add_pets(); effect->set_pet_id(911); effect->set_health(1);
    const auto payload = settlement.SerializeAsString();
    const auto before = pets.SerializeAsString();

    // 用例中途失败也把整张表加载回来,不把缺行的表漏给后面的用例。
    struct ReloadPetTableOnExit {
        ~ReloadPetTableOnExit() { PetTableManager::Instance().Load(); }
    } reloadOnExit;
    const_cast<PetTableManager::IdMapType&>(PetTableManager::Instance().GetIdMap()).erase(petTableId);
    ASSERT_FALSE(PetTableManager::Instance().Exists(petTableId)) << "前置:这只宝宝的种类行还没热更到";
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, payload).kind);
    EXPECT_EQ(before, pets.SerializeAsString());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, KillProgress());

    PetTableManager::Instance().Load(); // 热更到了
    ASSERT_TRUE(PetTableManager::Instance().Exists(petTableId));
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, payload).kind)
        << "同一份原件,种类行热更到之后本地续做即成功";
    EXPECT_NE(before, pets.SerializeAsString()) << "宝宝的战后终值写进去了,没有被跳过";
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(2u, KillProgress());
}

TEST_F(PlayerBattleSettlementTest, InboxMissingPetPoolSkipsOnlyThatPetEffect) {
    PetTableManager::Instance().Load(); AttributePoolTableManager::Instance().Load();
    ASSERT_GT(PetTableManager::Instance().FindAll().data_size(), 0);
    struct RestorePoolOwners {
        std::vector<std::pair<uint32_t, uint32_t>> rows;
        ~RestorePoolOwners() {
            for (const auto& [id, owner] : rows) {
                auto* row = const_cast<AttributePoolTable*>(AttributePoolTableManager::Instance().FindByIdSilent(id).first);
                EXPECT_NE(nullptr, row);
                if (row) row->set_owner_type(owner);
            }
        }
    } restore;
    for (const auto& row : AttributePoolTableManager::Instance().FindAll().data()) {
        auto* changed = const_cast<AttributePoolTable*>(&row);
        restore.rows.emplace_back(row.id(), row.owner_type()); changed->set_owner_type(0);
    }
    auto& pets = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
    auto* pet = pets.add_pets(); pet->set_pet_id(911);
    pet->set_pet_table_id(PetTableManager::Instance().FindAll().data(0).id()); pet->set_health(17);
    settlement.add_pets()->set_pet_id(911);
    const auto before = pets.SerializeAsString();
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(before, pets.SerializeAsString());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(2u, KillProgress());
}

TEST_F(PlayerBattleSettlementTest, InboxMissingUnknownOrDamagedPetStateStillDefersBeforeEffects) {
    settlement.add_pets()->set_pet_id(911);
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    auto& pets = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
    pets.GetReflection()->MutableUnknownFields(&pets)->AddVarint(900, 1);
    const auto opaque = pets.SerializeAsString();
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(opaque, pets.SerializeAsString());
    pets.Clear(); pets.add_pets()->set_pet_id(911); pets.add_pets()->set_pet_id(911);
    const auto damaged = pets.SerializeAsString();
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(damaged, pets.SerializeAsString());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, KillProgress());
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
}

TEST_F(PlayerBattleSettlementTest, InboxNestedUnknownFieldCannotBeSilentlyApplied) {
    auto* defeat = settlement.mutable_defeated_monsters(0);
    defeat->GetReflection()->MutableUnknownFields(defeat)->AddVarint(900, 1);
    EXPECT_EQ(PlayerInboxExecKind::kVersionSkew, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, KillProgress());
}

// C-3(2026-10-30):载荷上限只读类型规格(proto 的 max_payload_bytes 是唯一事实源),执行器里不再手写 16384。
// 超过上限的原件按版本错位拒执行、零副作用。去掉这道闸,下面这份能正常解码、语义完整的载荷会被当成 APPLIED。
TEST_F(PlayerBattleSettlementTest, InboxPayloadAboveTypeSpecLimitIsRefusedWithoutEffects) {
    const uint32_t limit = player_inbox_registry::MaxPayloadBytes(player_inbox::PLAYER_INBOX_MSG_BATTLE_SETTLEMENT);
    ASSERT_EQ(16384u, limit);
    while (settlement.ByteSizeLong() <= limit) {
        // monster_config_id = 0 的击杀事实不推任务,只占字节。
        for (int i = 0; i < 512; ++i) settlement.add_defeated_monsters()->set_count(1);
    }
    EXPECT_EQ(PlayerInboxExecKind::kVersionSkew, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, KillProgress());
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
}

TEST_F(PlayerBattleSettlementTest, InboxOldBattleCannotRewriteNextBattleHealthOrFreeze) {
    auto& current = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    current.set_battle_id(settlement.battle_id() + 1);
    const auto nextBytes = current.SerializeAsString();
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_TRUE(PlayerBattleSystem::CompleteInboxSettlement(player, settlement.SerializeAsString()));
    EXPECT_EQ(nextBytes, tlsEcs.actorRegistry.get<InBattleComp>(player).SerializeAsString());
    EXPECT_TRUE(gLockReleases.empty()) << "玩家在下一局里:旧局的确认不放锁(条件删本来也删不到,这里连命令都不发)";
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
}

} // namespace

// ---------------------------------------------------------------------------
// 2026-09-17 G1/G3:结算道具落地(docs/design/turn-battle-gap-closure.md)
// 覆盖:消耗按实际持有夹紧、掉落真入包、道具失败不得连累金币入账。
// 物品 id 用真实 Item 表里的可叠加物(10 / 11);bag_test 的 main 已 Load 过 ItemTable
// 并装好 item 号段基线。
// ---------------------------------------------------------------------------

namespace {

constexpr uint32_t kSettlementStackItem = 10;   // 可叠加
constexpr uint32_t kSettlementDropItem = 11;    // 可叠加
constexpr uint32_t kSettlementNonStackItem = 1; // 不可叠加(max_stack_size = 1):每件一个新实例

// 把 item 号段临时换成小区间的用例在析构时还原 bag_test 的号段基线(与 PlayerMissionWithoutSinkTest 同一基线)。
struct ScopedItemSegmentBaseline {
    ~ScopedItemSegmentBaseline() { EXPECT_TRUE(ArmSettlementMissionItemSegment(1, uint64_t{1} << 54)); }
};

class PlayerBattleSettlementItemTest : public PlayerBattleSettlementTest {
protected:
    void SetUp() override {
        PlayerBattleSettlementTest::SetUp();
        ItemTableManager::Instance().Load();
        auto& bags = tlsEcs.actorRegistry.emplace<PlayerBagsComp>(player);
        for (auto& bag : bags.bags) bag.SetPlayerGuid(Guid{playerId});
        bags.bags[kInventory].ExpandCapacity(20);
        // 待寄邮件是持久数据,生产里由加载创建(battle-overflow-mail.md)。
        tlsEcs.actorRegistry.emplace<PlayerMailOutboxComp>(player);
        // 两包都放不下时的改投邮件在本夹具里缺省关着(发件方视为未配置),不看进程环境里有没有发件密钥:
        // 下面「两包都满就整笔延后」的用例盯的正是改投接不住时的兜底。改投本身的用例用 EnableOverflowMail 打开。
        PlayerMailOutboxSystem::Dependencies withoutMail;
        withoutMail.senderConfigured = [] { return false; };
        PlayerMailOutboxSystem::SetDependenciesForTest(std::move(withoutMail));
    }
    void TearDown() override {
        PlayerMailOutboxSystem::SetDependenciesForTest({});
        PlayerBattleSettlementTest::TearDown();
    }
    Bag& Inventory() {
        return tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
    }
    Bag& Temporary() {
        return tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kTemporary];
    }
    PlayerMailOutboxComp& Outbox() { return tlsEcs.actorRegistry.get<PlayerMailOutboxComp>(player); }
    // 寄出去的一封(寄送替身收下的):回调由用例决定什么时候、以什么结果回。
    struct SentMail {
        uint64_t playerId{0};
        uint64_t requestId{0};
        PlayerMailOutboxSystem::SendDone done;
    };
    // 打开两包都放不下时的改投邮件:发件方视为已配置,寄送收进 sentMails,请求存盘只计数,时钟取 mailNowMs。
    // 落盘判定不换:用正式的那一个(最近一次已提交的存档快照里有这一条才寄)。
    void EnableOverflowMail() {
        PlayerMailOutboxSystem::Dependencies dependencies;
        dependencies.senderConfigured = [] { return true; };
        dependencies.send = [this](uint64_t to, const MailOutboxEntry& entry, PlayerMailOutboxSystem::SendDone done) {
            sentMails.push_back({to, entry.request_id(), std::move(done)});
            return PlayerMailOutboxSystem::SendStart::kSent;
        };
        dependencies.requestSave = [this](entt::entity, const char*) { ++mailSaveRequests; };
        dependencies.nowMs = [this] { return mailNowMs; };
        PlayerMailOutboxSystem::SetDependenciesForTest(std::move(dependencies));
    }
    // 模拟一次提交:收件箱账本与待寄邮件随同一份快照落盘(生产里是同一次 Marshal、同一个事务)。
    void CommitLedgerAndOutboxSnapshot() {
        PlayerAllData persisted;
        auto* first = persisted.mutable_player_database_data();
        first->set_player_id(playerId);
        first->mutable_inbox_ledger()->CopyFrom(tlsEcs.actorRegistry.get<PlayerInboxLedgerComp>(player));
        first->mutable_mail_outbox()->CopyFrom(Outbox());
        persisted.set_last_save_seq(++saveSeq);
        const auto source = std::make_shared<const PlayerAllData>(persisted);
        const auto committed = RoleAdmissionSystem::CaptureSnapshotCommit(player, source, 7, saveSeq);
        ASSERT_TRUE(static_cast<bool>(committed));
        committed();
        tlsEcs.actorRegistry.get_or_emplace<PlayerLastPersistedSnapshotComp>(player).Replace(*source);
    }
    std::vector<SentMail> sentMails;
    int mailSaveRequests{0};
    uint64_t mailNowMs{1'000'000};
    void GiveItem(uint32_t configId, uint32_t count) {
        InitItemParam param;
        param.itemPBComp.set_config_id(configId);
        param.itemPBComp.set_size(count);
        ASSERT_EQ(kSuccess, Inventory().AddItem(param));
    }
    std::map<Guid, std::string> ItemBytes() {
        std::map<Guid, std::string> out;
        Inventory().ForEachItem([&out](Guid guid, const ItemComp& item) { out.emplace(guid, item.SerializeAsString()); });
        return out;
    }
    void PrepareThreeCurrencyInboxExchange() {
        tlsEcs.actorRegistry.get<CurrencyComp>(player).mutable_values()->Resize(static_cast<int>(kCurrencyMax), 0);
        AddCurrencyGain(kCurrencyGold, 12);
        AddCurrencyGain(kCurrencyDiamond, 7);
        AddCurrencyGain(kCurrencyBindDiamond, 3);
        settlement.set_gold_gain(999); // 新集合存在时旧金币不能叠加，亦不能被Inbox旧入口单独解释。
        ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
        SetConsumed(kSettlementStackItem, 1);
        SetGained(kSettlementNonStackItem, 1);
    }
    void ExpectInboxExchangeRejectedWithoutEffects(PlayerInboxExecKind kind) {
        const auto money = tlsEcs.actorRegistry.get<CurrencyComp>(player).SerializeAsString();
        const auto items = ItemBytes();
        const auto slots = Inventory().GridSlots();
        EXPECT_EQ(kind, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
        EXPECT_EQ(money, tlsEcs.actorRegistry.get<CurrencyComp>(player).SerializeAsString());
        EXPECT_EQ(items, ItemBytes()); EXPECT_EQ(slots, Inventory().GridSlots());
        EXPECT_EQ(0u, Temporary().OccupiedGridCount());
        EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
        EXPECT_EQ(50u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).mana());
        EXPECT_EQ(0u, KillProgress()); EXPECT_EQ(0, gPersistCalls);
        EXPECT_EQ(0, Results().entries_size()) << "被拒的结算不记近期结果";
    }
    void SetConsumed(uint32_t configId, uint64_t count) {
        auto* entry = settlement.add_items_consumed();
        entry->set_item_table_id(configId);
        entry->set_count(count);
    }
    void SetGained(uint32_t configId, uint64_t count) {
        auto* entry = settlement.add_items_gained();
        entry->set_item_table_id(configId);
        entry->set_count(count);
    }
};

// 整笔候选的流水不得先于空间/规则/外层货币确认；用独立号段观察失败时没有流水铸号。
class ScopedPreparedExchangeSegments {
public:
    bool Install() {
        itemEnabled = tlsGuidSegmentRegistry.Get(GuidKind::kItem).IsEnabled();
        txEnabled = tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).IsEnabled();
        installed = true;
        return Arm(GuidKind::kItem, "item", 9100000, 9200000) && Arm(GuidKind::kTxLog, "txlog", 19100000, 19200000);
    }
    ~ScopedPreparedExchangeSegments() {
        if (!installed) return;
        tlsGuidSegmentRegistry.Get(GuidKind::kItem).Reset();
        tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Reset();
        if (itemEnabled) EXPECT_TRUE(Arm(GuidKind::kItem, "item", 1, uint64_t{1} << 54));
        if (txEnabled) EXPECT_TRUE(Arm(GuidKind::kTxLog, "txlog", 1, uint64_t{1} << 54));
    }
private:
    static bool Arm(GuidKind kind, const std::string& name, uint64_t low, uint64_t high) {
        auto& client = tlsGuidSegmentRegistry.Get(kind);
        client.Reset();
        GuidSegmentClient::Options options; options.mixIds = false; options.kindName = name; options.initialStep = 100000;
        if (!client.Enable(options, [](const std::string&, uint32_t) { return true; },
            [](GuidSegmentClient::TimerKind, double, std::function<void()>) {}, [] { return 0.0; })) return false;
        client.Warm(); client.OnResponse(0, low, high);
        return client.IsReady();
    }
    bool installed{false}, itemEnabled{false}, txEnabled{false};
};

// 复用正式Inbox状态机/执行器，依赖仅替换时钟、传输与存盘回执；不自行实现去重。
constexpr uint32_t kCompositionBattleDomain = player_inbox::PLAYER_INBOX_DOMAIN_SCENE_BATTLE_SETTLEMENT;
uint64_t gCompositionInboxNowMs = 1'000'000;
std::vector<player_inbox::FetchPlayerInboxRequest> gCompositionInboxFetches;
std::vector<player_inbox::AckPlayerInboxRequest> gCompositionInboxAcks;
NodeInfo gCompositionInboxNode;
const NodeInfo* gCompositionPreviousNode = nullptr;
uint64_t CompositionInboxNow() { return gCompositionInboxNowMs; }
bool CaptureCompositionInboxFetch(const player_inbox::FetchPlayerInboxRequest& request) {
    if (static_cast<uint32_t>(request.domain()) != kCompositionBattleDomain) return false;
    gCompositionInboxFetches.push_back(request); return true;
}
bool CaptureCompositionInboxAck(const player_inbox::AckPlayerInboxRequest& request) {
    if (static_cast<uint32_t>(request.domain()) != kCompositionBattleDomain) return false;
    gCompositionInboxAcks.push_back(request); return true;
}
class ScopedCompositionInbox {
public:
    ScopedCompositionInbox() {
        gCompositionInboxNowMs = 1'000'000;
        gCompositionInboxFetches.clear(); gCompositionInboxAcks.clear();
        const auto& old = GetNodeInfo();
        gCompositionPreviousNode = &old == &NodeInfo::default_instance() ? nullptr : &old;
        gCompositionInboxNode.Clear(); gCompositionInboxNode.set_node_id(4242);
        InstallLocalNodeInfo(&gCompositionInboxNode);
        PlayerInboxSystem::SetNowFnForTest(&CompositionInboxNow);
        PlayerInboxSystem::SetPersistFnForTest(&CountingPersist);
        PlayerInboxSystem::SetTransportForTest(&CaptureCompositionInboxFetch, &CaptureCompositionInboxAck);
        PlayerInboxSystem::SetConsumerConfigForTest(true, true, 0);
        // 与 scene main 同一处装配:背包「腾位通知」的订阅方是收件箱(bag_service.h)。取回唤醒的两条用例靠它。
        BagService::SetSpaceFreedListener(&PlayerInboxSystem::OnBagSpaceFreed);
    }
    ~ScopedCompositionInbox() {
        BagService::SetSpaceFreedListener(nullptr);
        PlayerInboxSystem::SetConsumerConfigForTest(false, false, 0);
        PlayerInboxSystem::SetTransportForTest(nullptr, nullptr);
        PlayerInboxSystem::SetPersistFnForTest(nullptr); PlayerInboxSystem::SetNowFnForTest(nullptr);
        InstallLocalNodeInfo(gCompositionPreviousNode); gCompositionPreviousNode = nullptr;
        gCompositionInboxFetches.clear(); gCompositionInboxAcks.clear();
    }
};

// 把一条战斗结算当作 Fetch 的回包喂给正式的收件箱状态机。request_id = battle_id(match 发件箱的口径)。
void RespondWithBattleSettlement(const player_inbox::FetchPlayerInboxRequest& fetch, const uint64_t playerId,
                                 const BattleSettlementData& settlement, const uint64_t seq) {
    player_inbox::FetchPlayerInboxResponse response;
    response.set_player_id(playerId); response.set_domain(fetch.domain());
    response.set_correlation_id(fetch.correlation_id()); response.set_fence(player_inbox::PLAYER_INBOX_FENCE_MATCH);
    auto* item = response.add_items(); item->set_seq(seq); item->set_request_id(settlement.battle_id());
    item->set_msg_type(player_inbox::PLAYER_INBOX_MSG_BATTLE_SETTLEMENT);
    item->set_payload(settlement.SerializeAsString()); item->set_delivery_count(1); item->set_created_ms(1);
    PlayerInboxSystem::OnFetchReply(playerId, kCompositionBattleDomain, fetch.correlation_id(), response);
}

// 终局协议 v1 的放锁时机(player-data-tidb-scaling-plan.md §5.4):效果已写、还没提交时,冻结与 battle:lock 都不动 ——
// 此刻放开,资产通道与下一局排队就会抢在这份存档落库之前;提交之后恰好放一次,再发收件箱确认。
TEST_F(PlayerBattleSettlementTest, InboxKeepsFreezeAndLockUntilSettlementCommitThenReleasesOnce)
{
    ScopedCompositionInbox inbox;
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);

    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(2u, KillProgress());
    EXPECT_TRUE(PlayerBattleSystem::IsInBattle(player)) << "没提交不解冻";
    EXPECT_TRUE(gLockReleases.empty()) << "没提交不放锁";
    EXPECT_TRUE(gFollowWakes.empty());
    EXPECT_TRUE(gCompositionInboxAcks.empty()) << "没提交不确认";
    PlayerInboxSystem::Tick();
    EXPECT_TRUE(gLockReleases.empty()) << "再转一拍也一样";

    ASSERT_NO_FATAL_FAILURE(CommitInboxLedgerSnapshot());
    PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gLockReleases.size());
    EXPECT_EQ(playerId, gLockReleases.front().playerId);
    EXPECT_EQ(settlement.battle_id(), gLockReleases.front().battleId);
    EXPECT_FALSE(PlayerBattleSystem::IsInBattle(player));
    ASSERT_EQ(1u, gFollowWakes.size());
    EXPECT_EQ(1u, gLockReleasesAtFollowWake.front()) << "删锁命令必须先于跟随链读锁";
    ASSERT_EQ(1u, gCompositionInboxAcks.size());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "放锁不重复任何效果";
}

// 崩溃窗口:结算已随存档提交、还没来得及放锁,进程就没了。重登时按锁重建出冻结(组件不落库),收件箱重放这一条:
// 账本里已有原结局,效果不再执行;提交确认之后照常解冻放锁,玩家不会一直卡到冻结到期。
TEST_F(PlayerBattleSettlementTest, ReplayAfterCrashReleasesRebuiltFreezeWithoutPayingAgain)
{
    ScopedCompositionInbox inbox;
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    tlsEcs.actorRegistry.emplace<InBattleComp>(player).set_battle_id(settlement.battle_id());
    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    ASSERT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    const auto persistedLedger = tlsEcs.actorRegistry.get<PlayerInboxLedgerComp>(player);
    ASSERT_TRUE(gLockReleases.empty());

    // 盘上的账本带着这一条,资产也在盘上;新实体只从盘上带回账本,用金币与进度为 0 证明效果没有再执行一遍。
    tlsEcs.playerList.erase(playerId);
    tlsEcs.actorRegistry.destroy(player);
    ASSERT_NO_FATAL_FAILURE(CreatePlayerEntity());
    RegisterPlayer();
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player, persistedLedger);
    auto& rebuilt = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    rebuilt.set_battle_id(settlement.battle_id());
    rebuilt.set_state(IN_BATTLE_STATE_FIGHTING);

    gCompositionInboxNowMs += player_inbox_rules::kMinCheckGapMs + 1;
    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(2u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "重放只报告账本里的事实,不再发奖";
    EXPECT_EQ(0u, KillProgress());
    EXPECT_TRUE(PlayerBattleSystem::IsInBattle(player));
    EXPECT_TRUE(gLockReleases.empty());

    ASSERT_NO_FATAL_FAILURE(CommitInboxLedgerSnapshot());
    PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gLockReleases.size());
    EXPECT_EQ(settlement.battle_id(), gLockReleases.front().battleId);
    EXPECT_FALSE(PlayerBattleSystem::IsInBattle(player));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
}

// ---------------------------------------------------------------------------
// 本人近期战斗结果(2026-11-05,docs/design/battle-result-recovery.md)
// 缺陷:断线期间结束的一局,终局通知丢了之后玩家再也看不到胜负与奖励明细(断线重连审计 §9.3)。
// 新行为:结果与奖励同一帧写进存档里的有界列表、同一次存盘提交,确认提交之后才对客户端公开;客户端落地时查。
// ---------------------------------------------------------------------------

PlayerBattleResult BattleResultFor(uint64_t battleId)
{
    PlayerBattleResult entry;
    entry.set_battle_id(battleId);
    entry.set_outcome(static_cast<uint32_t>(BATTLE_OUTCOME_SIDE_A_WIN));
    return entry;
}

TEST(BattleResultHistory, RecordAssignsIncreasingSeqAndKeepsTheNewestEntries)
{
    PlayerBattleResultComp history;
    std::vector<uint64_t> evicted;
    for (uint64_t battleId = 1; battleId <= battle_result::kMaxEntries + 2; ++battleId) {
        auto entry = BattleResultFor(battleId);
        entry.set_result_seq(999); // 调用方填的序号与已读标记都会被覆盖
        entry.set_seen(true);
        EXPECT_EQ(battle_result::RecordOutcome::kRecorded, battle_result::Record(history, entry, evicted));
    }
    EXPECT_EQ(static_cast<int>(battle_result::kMaxEntries), history.entries_size());
    EXPECT_EQ(static_cast<uint64_t>(battle_result::kMaxEntries + 2), history.last_result_seq());
    EXPECT_EQ((std::vector<uint64_t>{1, 2}), evicted) << "按 result_seq 从小到大淘汰";
    for (const auto& entry : history.entries()) {
        EXPECT_EQ(entry.battle_id(), entry.result_seq()) << "本例 battle_id 与写入顺序一致";
        EXPECT_FALSE(entry.seen()) << "新记录一律未读";
    }
}

TEST(BattleResultHistory, RecordKeepsTheFirstEntryOfABattleAndIgnoresZeroBattleId)
{
    PlayerBattleResultComp history;
    std::vector<uint64_t> evicted;
    auto first = BattleResultFor(7);
    first.set_total_rounds(3);
    ASSERT_EQ(battle_result::RecordOutcome::kRecorded, battle_result::Record(history, first, evicted));
    const auto before = history.SerializeAsString();
    auto again = BattleResultFor(7);
    again.set_total_rounds(9);
    EXPECT_EQ(battle_result::RecordOutcome::kDuplicateBattle, battle_result::Record(history, again, evicted));
    EXPECT_EQ(battle_result::RecordOutcome::kInvalidBattle, battle_result::Record(history, BattleResultFor(0), evicted));
    EXPECT_EQ(before, history.SerializeAsString()) << "按 battle_id 去重:保留第一条,什么都不改";
    EXPECT_TRUE(evicted.empty());
}

TEST(BattleResultHistory, RecordNeverReusesASeqWhenTheLoadedWatermarkLags)
{
    // 加载来的列表 last_result_seq 落后于现存条目:新条目仍排在现存最大序号之后,不撞号。
    PlayerBattleResultComp history;
    auto loaded = BattleResultFor(5);
    loaded.set_result_seq(7);
    *history.add_entries() = loaded;
    std::vector<uint64_t> evicted;
    ASSERT_EQ(battle_result::RecordOutcome::kRecorded, battle_result::Record(history, BattleResultFor(6), evicted));
    ASSERT_EQ(2, history.entries_size());
    EXPECT_EQ(8u, history.entries(1).result_seq());
    EXPECT_EQ(8u, history.last_result_seq());
}

TEST(BattleResultHistory, VisibleOrderComesFromResultSeqNotStorageIndexAndHidesUncommitted)
{
    PlayerBattleResultComp history;
    for (const auto& [battleId, seq] : std::vector<std::pair<uint64_t, uint64_t>>{{30, 3}, {10, 1}, {20, 2}}) {
        auto entry = BattleResultFor(battleId);
        entry.set_result_seq(seq);
        *history.add_entries() = entry;
    }
    const std::vector<uint64_t> noneHidden;
    std::vector<uint64_t> order;
    for (const auto* entry : battle_result::VisibleNewestFirst(history, noneHidden)) order.push_back(entry->battle_id());
    EXPECT_EQ((std::vector<uint64_t>{30, 20, 10}), order) << "新旧看 result_seq,不看下标(AGENTS §11.6)";
    const std::vector<uint64_t> uncommitted{30};
    order.clear();
    for (const auto* entry : battle_result::VisibleNewestFirst(history, uncommitted)) order.push_back(entry->battle_id());
    EXPECT_EQ((std::vector<uint64_t>{20, 10}), order) << "还没确认提交的局不公开";
}

TEST(BattleResultHistory, MarkSeenTouchesOnlyKnownPublishedEntriesAndIsIdempotent)
{
    PlayerBattleResultComp history;
    std::vector<uint64_t> evicted;
    for (const uint64_t battleId : std::vector<uint64_t>{11, 12, 13})
        ASSERT_EQ(battle_result::RecordOutcome::kRecorded, battle_result::Record(history, BattleResultFor(battleId), evicted));
    const std::vector<uint64_t> acked{11, 13, 11, 99};
    const std::vector<uint64_t> uncommitted{13};
    const std::vector<uint64_t> noneHidden;
    EXPECT_EQ(1u, battle_result::MarkSeen(history, acked, uncommitted)) << "13 还没公开,99 不认识,11 重复只算一次";
    EXPECT_EQ(1u, battle_result::MarkSeen(history, acked, noneHidden)) << "13 公开之后才接受确认";
    EXPECT_EQ(0u, battle_result::MarkSeen(history, acked, noneHidden)) << "幂等";
    std::vector<uint64_t> unread;
    for (const auto& entry : history.entries())
        if (!entry.seen()) unread.push_back(entry.battle_id());
    EXPECT_EQ((std::vector<uint64_t>{12}), unread);
}

TEST(BattleResultHistory, FillItemLinesSortsSkipsEmptyLinesAndTruncatesAboveTheLimit)
{
    std::vector<std::pair<uint32_t, uint32_t>> items;
    for (auto configId = static_cast<uint32_t>(battle_result::kMaxItemLinesPerList + 8); configId >= 1; --configId)
        items.emplace_back(configId, 1);
    items.emplace_back(0, 5);    // 配置号 0:跳过
    items.emplace_back(1000, 0); // 数量 0:跳过
    google::protobuf::RepeatedPtrField<PlayerBattleResultItem> lines;
    EXPECT_TRUE(battle_result::FillItemLines(items, lines));
    ASSERT_EQ(static_cast<int>(battle_result::kMaxItemLinesPerList), lines.size());
    for (int i = 0; i < lines.size(); ++i)
        EXPECT_EQ(static_cast<uint32_t>(i + 1), lines.Get(i).item_table_id()) << "按配置号升序,只留最小的那些";
    google::protobuf::RepeatedPtrField<PlayerBattleResultItem> few;
    EXPECT_FALSE(battle_result::FillItemLines({{5, 2}, {3, 1}}, few));
    ASSERT_EQ(2, few.size());
    EXPECT_EQ(3u, few.Get(0).item_table_id());
    EXPECT_EQ(2u, few.Get(1).count());
}

// 与奖励同一帧写进持久列表;存档确认提交之前客户端查不到,确认提交之后与 BattleEndS2C 同一时机公开,恰好一条。
TEST_F(PlayerBattleSettlementTest, InboxBattleResultIsRecordedWithRewardsAndPublishedOnlyAfterCommit)
{
    ScopedCompositionInbox inbox;
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    constexpr uint64_t kFinishedAtMs = 1'900'000'000'000;
    settlement.set_finished_at_ms(kFinishedAtMs);
    settlement.set_match_mode(5);
    settlement.set_battle_config_id(6);
    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);

    ASSERT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    ASSERT_EQ(1, Results().entries_size()) << "结果与奖励同一帧写入";
    const auto recorded = Results().entries(0);
    EXPECT_EQ(settlement.battle_id(), recorded.battle_id());
    EXPECT_EQ(1u, recorded.result_seq());
    EXPECT_EQ(static_cast<uint32_t>(BATTLE_OUTCOME_SIDE_A_WIN), recorded.outcome());
    EXPECT_EQ(0u, recorded.team_index());
    EXPECT_EQ(kFinishedAtMs, recorded.finished_at_ms());
    EXPECT_EQ(5u, recorded.match_mode());
    EXPECT_EQ(6u, recorded.battle_config_id());
    EXPECT_GT(recorded.settled_at_ms(), 0u);
    ASSERT_EQ(1, recorded.currencies_size());
    EXPECT_EQ(static_cast<uint32_t>(kCurrencyGold), recorded.currencies(0).currency_type());
    EXPECT_EQ(12u, recorded.currencies(0).amount());
    EXPECT_FALSE(recorded.seen());
    EXPECT_EQ(0, QueryResults().results_size()) << "存档确认提交之前不公开";
    PlayerInboxSystem::Tick();
    EXPECT_EQ(0, QueryResults().results_size()) << "再转一拍也一样";

    ASSERT_NO_FATAL_FAILURE(CommitInboxLedgerSnapshot());
    PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxAcks.size());
    const auto visible = QueryResults();
    ASSERT_EQ(1, visible.results_size()) << "断线期间结束的一局,重登后能查到,而且只一条";
    EXPECT_EQ(recorded.SerializeAsString(), visible.results(0).SerializeAsString());
    EXPECT_EQ(1, Results().entries_size());
}

// 崩溃窗口(提交之后、公开之前):盘上的结果随存档加载回来就是已提交的,直接可见;收件箱回放原结局不调执行器,
// 不写第二条;确认之后照常收尾,结果不变。
TEST_F(PlayerBattleSettlementTest, ReplayAfterCrashKeepsOneBattleResultAndTheLoadedResultIsVisible)
{
    ScopedCompositionInbox inbox;
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    tlsEcs.actorRegistry.emplace<InBattleComp>(player).set_battle_id(settlement.battle_id());
    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    ASSERT_EQ(1, Results().entries_size());

    // 这份存档(效果、账本、结果)已提交,进程随即崩溃:新实体只从盘上带回账本与结果。
    const auto persistedLedger = tlsEcs.actorRegistry.get<PlayerInboxLedgerComp>(player);
    const auto persistedResults = Results();
    tlsEcs.playerList.erase(playerId);
    tlsEcs.actorRegistry.destroy(player);
    ASSERT_NO_FATAL_FAILURE(CreatePlayerEntity());
    RegisterPlayer();
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player, persistedLedger);
    tlsEcs.actorRegistry.replace<PlayerBattleResultComp>(player, persistedResults);
    auto& rebuilt = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    rebuilt.set_battle_id(settlement.battle_id());
    rebuilt.set_state(IN_BATTLE_STATE_FIGHTING);
    const auto loaded = QueryResults();
    ASSERT_EQ(1, loaded.results_size()) << "盘上加载回来的结果都已提交,直接可见";
    EXPECT_EQ(settlement.battle_id(), loaded.results(0).battle_id());

    gCompositionInboxNowMs += player_inbox_rules::kMinCheckGapMs + 1;
    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(2u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "回放不再发奖";
    EXPECT_EQ(persistedResults.SerializeAsString(), Results().SerializeAsString()) << "回放不调执行器,不写第二条";

    ASSERT_NO_FATAL_FAILURE(CommitInboxLedgerSnapshot());
    PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gLockReleases.size());
    const auto afterReplay = QueryResults();
    ASSERT_EQ(1, afterReplay.results_size());
    EXPECT_EQ(persistedResults.entries(0).SerializeAsString(), afterReplay.results(0).SerializeAsString());
}

// 近期战斗结果是持久数据:缺了说明加载不变量已被破坏,结算整笔 DEFER、零副作用;查询与确认回 1003;都不补建。
TEST_F(PlayerBattleSettlementTest, MissingBattleResultHistoryDefersWholeSettlementWithoutCreatingIt)
{
    tlsEcs.actorRegistry.remove<PlayerBattleResultComp>(player);
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(0u, KillProgress());
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<PlayerBattleResultComp>(player)) << "结算路径不补建持久组件";

    GetRecentBattleResultsResponse response;
    EXPECT_EQ(static_cast<uint32_t>(kServiceUnavailable), PlayerBattleSystem::GetRecentBattleResults(player, response));
    EXPECT_EQ(0, response.results_size());
    AckBattleResultsRequest ack;
    ack.add_battle_ids(settlement.battle_id());
    EXPECT_EQ(static_cast<uint32_t>(kServiceUnavailable), PlayerBattleSystem::AckBattleResults(player, ack));
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<PlayerBattleResultComp>(player)) << "查询与确认同样不补建";

    tlsEcs.actorRegistry.emplace<PlayerBattleResultComp>(player); // 模拟加载修复之后
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(1, Results().entries_size());
}

// 确认已展示:只认已公开的局,不认识的局忽略,幂等;冻结中不改存档(1006);超过 10 个回 1015。
TEST_F(PlayerBattleSettlementTest, AckBattleResultsMarksOnlyPublishedResultsSeenAndIsIdempotent)
{
    ASSERT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    AckBattleResultsRequest ack;
    ack.add_battle_ids(settlement.battle_id());
    ack.add_battle_ids(999999); // 不认识的局:忽略
    EXPECT_EQ(static_cast<uint32_t>(kSuccess), PlayerBattleSystem::AckBattleResults(player, ack));
    EXPECT_FALSE(Results().entries(0).seen()) << "还没公开的局不接受确认";

    EXPECT_TRUE(PlayerBattleSystem::CompleteInboxSettlement(player, settlement.SerializeAsString()));
    ASSERT_EQ(1, QueryResults().results_size());
    EXPECT_FALSE(QueryResults().results(0).seen());

    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    EXPECT_EQ(static_cast<uint32_t>(kFeatureUnavailable), PlayerBattleSystem::AckBattleResults(player, ack));
    EXPECT_FALSE(Results().entries(0).seen()) << "冻结中不改存档";
    tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);

    EXPECT_EQ(static_cast<uint32_t>(kSuccess), PlayerBattleSystem::AckBattleResults(player, ack));
    EXPECT_TRUE(Results().entries(0).seen());
    const auto seenBytes = Results().SerializeAsString();
    EXPECT_EQ(static_cast<uint32_t>(kSuccess), PlayerBattleSystem::AckBattleResults(player, ack));
    EXPECT_EQ(seenBytes, Results().SerializeAsString()) << "重复确认无副作用";
    const auto visible = QueryResults();
    ASSERT_EQ(1, visible.results_size());
    EXPECT_TRUE(visible.results(0).seen());

    AckBattleResultsRequest tooMany;
    for (uint64_t battleId = 1; battleId <= battle_result::kMaxEntries + 1; ++battleId) tooMany.add_battle_ids(battleId);
    EXPECT_EQ(static_cast<uint32_t>(kArraySizeTooLargeInMessage), PlayerBattleSystem::AckBattleResults(player, tooMany));
    EXPECT_EQ(seenBytes, Results().SerializeAsString());
}

// 公开放在同局判断之外:应用与公开之间玩家已进了下一局,终局通知不推、下一局的冻结与锁不动,这一局的结果照样公开。
TEST_F(PlayerBattleSettlementTest, BattleResultIsPublishedEvenWhenThePlayerAlreadyEnteredTheNextBattle)
{
    ASSERT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(0, QueryResults().results_size());
    auto& next = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    next.set_battle_id(settlement.battle_id() + 1);
    next.set_state(IN_BATTLE_STATE_PREPARING);
    const auto nextBytes = next.SerializeAsString();
    EXPECT_TRUE(PlayerBattleSystem::CompleteInboxSettlement(player, settlement.SerializeAsString()));
    EXPECT_EQ(nextBytes, tlsEcs.actorRegistry.get<InBattleComp>(player).SerializeAsString());
    EXPECT_TRUE(gLockReleases.empty()) << "旧局的确认不碰下一局的锁";
    const auto visible = QueryResults();
    ASSERT_EQ(1, visible.results_size());
    EXPECT_EQ(settlement.battle_id(), visible.results(0).battle_id());
}

// 记的是本人实际入账,不是终局原件:消耗按实际持有夹紧,其余照实,与背包实际变化一致。
// 被封禁的掉落不记,见 InboxGlobalItemBlockSkipsOnlyTheBlockedDropAndAppliesTheRest;本节点表里查不到的掉落整笔延后、
// 这一局什么都不记,见 InboxDropWithConfigUnknownToThisNodeDefersWholeSettlement。
TEST_F(PlayerBattleSettlementItemTest, InboxBattleResultRecordsActualAmountsNotTheTerminalSource)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 1));
    SetConsumed(kSettlementStackItem, 3); // 原件要求扣 3,实际只持有 1
    SetGained(kSettlementDropItem, 2);
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementDropItem));
    EXPECT_EQ(0u, Inventory().GetTotalItemCount(kSettlementStackItem));

    ASSERT_EQ(1, Results().entries_size());
    const auto& recorded = Results().entries(0);
    ASSERT_EQ(1, recorded.items_consumed_size());
    EXPECT_EQ(kSettlementStackItem, recorded.items_consumed(0).item_table_id());
    EXPECT_EQ(1u, recorded.items_consumed(0).count()) << "按实际持有夹紧,不是原件里的 3";
    ASSERT_EQ(1, recorded.items_gained_size());
    EXPECT_EQ(kSettlementDropItem, recorded.items_gained(0).item_table_id());
    EXPECT_EQ(2u, recorded.items_gained(0).count());
    EXPECT_FALSE(recorded.lines_truncated());
    ASSERT_EQ(1, recorded.currencies_size());
    EXPECT_EQ(12u, recorded.currencies(0).amount());
}

TEST_F(PlayerBattleSettlementItemTest, InboxThreeCurrenciesUseOneAtomicCreditAndPermanentReplayIgnoresLegacyGold)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(PrepareThreeCurrencyInboxExchange());
    auto& level = tlsEcs.actorRegistry.emplace<LevelComp>(player);
    level.set_level(5); level.set_total_exp(250);
    settlement.set_exp_gain(100);
    ScopedCompositionInbox inbox;
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxFetches.size());
    const auto respond = [&](const player_inbox::FetchPlayerInboxRequest& fetch) {
        player_inbox::FetchPlayerInboxResponse response;
        response.set_player_id(playerId); response.set_domain(fetch.domain());
        response.set_correlation_id(fetch.correlation_id()); response.set_fence(player_inbox::PLAYER_INBOX_FENCE_MATCH);
        auto* item = response.add_items(); item->set_seq(10); item->set_request_id(settlement.battle_id());
        item->set_msg_type(player_inbox::PLAYER_INBOX_MSG_BATTLE_SETTLEMENT);
        item->set_payload(settlement.SerializeAsString()); item->set_delivery_count(1); item->set_created_ms(1);
        PlayerInboxSystem::OnFetchReply(playerId, kCompositionBattleDomain, fetch.correlation_id(), response);
    };
    respond(gCompositionInboxFetches.back());
    EXPECT_EQ(350u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    ASSERT_EQ(1, Results().entries_size());
    EXPECT_EQ(100u, Results().entries(0).exp_gain());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(7u, CurrencySystem::GetBalance(player, kCurrencyDiamond));
    EXPECT_EQ(3u, CurrencySystem::GetBalance(player, kCurrencyBindDiamond));
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(1u, Inventory().GetTotalItemCount(kSettlementNonStackItem));
    EXPECT_EQ(2u, KillProgress()); EXPECT_TRUE(gCompositionInboxAcks.empty());

    // 按既有Inbox夹具完成一次提交，不把persist函数返回值当证明。
    PlayerAllData persisted;
    auto* first = persisted.mutable_player_database_data(); first->set_player_id(playerId);
    first->mutable_currency()->CopyFrom(tlsEcs.actorRegistry.get<CurrencyComp>(player));
    first->mutable_level_component()->CopyFrom(tlsEcs.actorRegistry.get<LevelComp>(player));
    first->mutable_battle_results()->CopyFrom(Results());
    first->mutable_derived_attributes_component()->CopyFrom(tlsEcs.actorRegistry.get<BaseAttributesComp>(player));
    first->mutable_inbox_ledger()->CopyFrom(tlsEcs.actorRegistry.get<PlayerInboxLedgerComp>(player));
    persisted.set_last_save_seq(++saveSeq);
    const auto source = std::make_shared<const PlayerAllData>(persisted);
    const auto committed = RoleAdmissionSystem::CaptureSnapshotCommit(player, source, 7, saveSeq);
    ASSERT_TRUE(static_cast<bool>(committed)); committed();
    tlsEcs.actorRegistry.get_or_emplace<PlayerLastPersistedSnapshotComp>(player).Replace(*source);
    PlayerInboxSystem::Tick(); ASSERT_EQ(1u, gCompositionInboxAcks.size());
    const auto ack = gCompositionInboxAcks.back();
    ASSERT_EQ(1, ack.decisions_size());
    EXPECT_EQ(player_inbox::PLAYER_INBOX_OUTCOME_APPLIED, ack.decisions(0).outcome());
    player_inbox::AckPlayerInboxResponse acknowledged;
    acknowledged.set_player_id(playerId); acknowledged.set_domain(ack.domain());
    acknowledged.set_correlation_id(ack.correlation_id()); acknowledged.set_fence(player_inbox::PLAYER_INBOX_FENCE_MATCH);
    auto* finalized = acknowledged.add_results(); finalized->set_seq(ack.decisions(0).seq());
    finalized->set_result(player_inbox::PLAYER_INBOX_ACK_FINALIZED); finalized->set_state(player_inbox::PLAYER_INBOX_ITEM_APPLIED);
    PlayerInboxSystem::OnAckReply(playerId, kCompositionBattleDomain, ack.correlation_id(), acknowledged);

    const auto after = ItemBytes();
    tlsEcs.actorRegistry.get<BaseAttributesComp>(player).set_health(90);
    gCompositionInboxNowMs += player_inbox_rules::kMinCheckGapMs + 1;
    PlayerInboxSystem::OnNotifyEvent(playerId, kCompositionBattleDomain); PlayerInboxSystem::Tick();
    ASSERT_EQ(2u, gCompositionInboxFetches.size()); respond(gCompositionInboxFetches.back());
    EXPECT_EQ(350u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp()) << "已提交的同一结算重投不能重复加经验";
    EXPECT_EQ(1, Results().entries_size());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(7u, CurrencySystem::GetBalance(player, kCurrencyDiamond));
    EXPECT_EQ(3u, CurrencySystem::GetBalance(player, kCurrencyBindDiamond));
    EXPECT_EQ(after, ItemBytes()); EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(90u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    ASSERT_EQ(2u, gCompositionInboxAcks.size());
}

TEST_F(PlayerBattleSettlementItemTest, InboxLaterCurrencyOverflowRejectsMoneyItemsHealthAndMissionTogether)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(PrepareThreeCurrencyInboxExchange());
    tlsEcs.actorRegistry.get<CurrencyComp>(player).set_values(
        static_cast<int>(kCurrencyBindDiamond), std::numeric_limits<uint64_t>::max() - 2);
    ASSERT_NO_FATAL_FAILURE(ExpectInboxExchangeRejectedWithoutEffects(PlayerInboxExecKind::kDefer));
    tlsEcs.actorRegistry.get<CurrencyComp>(player).set_values(static_cast<int>(kCurrencyBindDiamond), 0);
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(7u, CurrencySystem::GetBalance(player, kCurrencyDiamond));
    EXPECT_EQ(3u, CurrencySystem::GetBalance(player, kCurrencyBindDiamond));
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(1u, Inventory().GetTotalItemCount(kSettlementNonStackItem)); EXPECT_EQ(2u, KillProgress());
}

// 排在最后的币种被单人封禁:只跳过这一种,前两种币、消耗、掉落、HP 与击杀在同一次提交里照常应用,每种币恰好一次。
// 2026-11-05 之前整笔 DEFER、解封后整笔补发(原名 InboxBlockedLaterCurrencyDefersWholeExchangeAndRetryCreditsEachCurrencyOnce)。
TEST_F(PlayerBattleSettlementItemTest, InboxBlockedLaterCurrencySkipsOnlyThatCurrencyAndAppliesTheWholeExchange)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(PrepareThreeCurrencyInboxExchange());
    ASSERT_EQ(kSuccess, CurrencySystem::BlockCurrency(player, kCurrencyBindDiamond));
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(7u, CurrencySystem::GetBalance(player, kCurrencyDiamond));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyBindDiamond)) << "被封的币种整笔不入账";
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(1u, Inventory().GetTotalItemCount(kSettlementNonStackItem)); EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(80u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_TRUE(CurrencySystem::IsCurrencyBlocked(player, kCurrencyBindDiamond)) << "结算不改封禁状态";
    ASSERT_EQ(1, Results().entries_size());
    const auto& recorded = Results().entries(0);
    ASSERT_EQ(2, recorded.currencies_size()) << "近期结果只记实际入账的两种币";
    EXPECT_EQ(static_cast<uint32_t>(kCurrencyGold), recorded.currencies(0).currency_type());
    EXPECT_EQ(12u, recorded.currencies(0).amount());
    EXPECT_EQ(static_cast<uint32_t>(kCurrencyDiamond), recorded.currencies(1).currency_type());
    EXPECT_EQ(7u, recorded.currencies(1).amount());
}

TEST_F(PlayerBattleSettlementItemTest, InboxUnknownDebtOnLaterCurrencyStopsBeforeAnyCreditOrConsumption)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(PrepareThreeCurrencyInboxExchange());
    CurrencyDebtEntry unknown;
    unknown.GetReflection()->MutableUnknownFields(&unknown)->AddVarint(900, 1);
    const auto carried = unknown_field_carry::Capture(unknown);
    auto& debt = tlsEcs.actorRegistry.get<PlayerCurrencyComp>(player).debts[static_cast<uint32_t>(kCurrencyBindDiamond)];
    debt.owed = 1; debt.unknownFields = carried;
    ASSERT_TRUE(CurrencySystem::DebtCarriesUnknownFields(player, kCurrencyBindDiamond));
    ASSERT_NO_FATAL_FAILURE(ExpectInboxExchangeRejectedWithoutEffects(PlayerInboxExecKind::kVersionSkew));
    EXPECT_EQ(0u, debt.paid); EXPECT_EQ(carried, debt.unknownFields);
}

TEST_F(PlayerBattleSettlementItemTest, InboxAdmissionChangeDuringCandidateInitializationCannotPartiallyCreditCurrencies)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(PrepareThreeCurrencyInboxExchange());
    const auto before = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(before.has_value());
    auto replacement = *before; replacement.set_owner_revision(before->owner_revision() + 1);
    int initialized = 0;
    struct ResetInitializer { ~ResetInitializer() { BagService::SetItemInstanceInitializer({}); } } reset;
    const auto installAdmission = [&](const common::base::RoleAdmissionIdentity& identity) {
        admission.reset();
        RoleAdmissionSystem::Dependencies dependencies;
        dependencies.confirmedAdmissions.push_back(identity);
        admission = std::make_unique<RoleAdmissionSystem::ScopedDependencies>(std::move(dependencies));
        auto& loaded = tlsEcs.actorRegistry.get<PlayerRoleAdmissionComp>(player);
        loaded.generation = identity.generation(); loaded.ownerRevision = identity.owner_revision();
    };
    BagService::SetItemInstanceInitializer([&](ItemComp&) {
        ++initialized;
        installAdmission(replacement); // 对抗性重入：容器候选未发布，最终提交必须再核入场原件。
    });
    ASSERT_NO_FATAL_FAILURE(ExpectInboxExchangeRejectedWithoutEffects(PlayerInboxExecKind::kDefer));
    EXPECT_EQ(1, initialized);
    const auto changed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(changed.has_value()); EXPECT_EQ(replacement.owner_revision(), changed->owner_revision());
    BagService::SetItemInstanceInitializer({}); installAdmission(*before);
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(7u, CurrencySystem::GetBalance(player, kCurrencyDiamond));
    EXPECT_EQ(3u, CurrencySystem::GetBalance(player, kCurrencyBindDiamond));
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(1u, Inventory().GetTotalItemCount(kSettlementNonStackItem)); EXPECT_EQ(2u, KillProgress());
}

// ---------------------------------------------------------------------------
// 两包都放不下时掉落改投邮件(2026-11-11,docs/design/battle-overflow-mail.md)
// 以前:人物背包与临时格都放不下就整笔延后,金币、任务进度、气血都卡着;人物背包里全是被押的道具、临时格也满时,
// 玩家腾不出任何位置,这一局一直结不了。
// 现在:这一局照常应用,掉落整批记进存档里的待寄队列(与扣消耗、入账同一帧、同一次存档),存档确认提交之后寄进邮箱。
// 改投接不住(没配发件方、待寄队列满、请求号暂缺)时才回到整笔延后 —— 本段之后几条「两包都满就延后」的用例盯的是这条兜底。
// ---------------------------------------------------------------------------

TEST_F(PlayerBattleSettlementItemTest, InboxFullBagsMailTheDropsAndApplyTheRestOfTheSettlement)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    EnableOverflowMail();
    Inventory().SetCapacityForRestore(1); Temporary().SetCapacityForRestore(0);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    SetConsumed(kSettlementStackItem, 1); SetGained(kSettlementNonStackItem, 1); SetGained(kSettlementDropItem, 2);
    const auto slots = Inventory().GridSlots();

    const auto applied = PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString());
    ASSERT_EQ(PlayerInboxExecKind::kApplied, applied.kind) << "两包都满不再拖住整笔结算";
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementStackItem)) << "消耗照常扣";
    EXPECT_EQ(slots, Inventory().GridSlots()) << "掉落一件都没进人物背包";
    EXPECT_EQ(0u, Temporary().OccupiedGridCount());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(0u, BagService::ConsecutiveGrantOverflowRejections(player)) << "接住了不算一次放不下";

    ASSERT_EQ(1, Outbox().entries_size()) << "整批掉落一封";
    const auto& entry = Outbox().entries(0);
    EXPECT_NE(0u, entry.request_id());
    EXPECT_EQ(static_cast<uint32_t>(mail_outbox_rules::MailOutboxSource::kBattleOverflow), entry.source());
    EXPECT_EQ(settlement.battle_id(), entry.source_id());
    ASSERT_EQ(2, entry.items_size());
    EXPECT_EQ(kSettlementNonStackItem, entry.items(0).config_id()); EXPECT_EQ(1u, entry.items(0).count());
    EXPECT_EQ(kSettlementDropItem, entry.items(1).config_id()); EXPECT_EQ(2u, entry.items(1).count());
    EXPECT_TRUE(mail_outbox_rules::Validate(Outbox()).empty()) << mail_outbox_rules::Validate(Outbox());

    ASSERT_EQ(1, Results().entries_size()) << "这一局照常记近期结果";
    EXPECT_TRUE(Results().entries(0).items_mailed()) << "客户端据此提示去邮箱领取";
    EXPECT_EQ(2, Results().entries(0).items_gained_size()) << "改投的掉落也是本人实得";
    EXPECT_TRUE(sentMails.empty()) << "应用结算这一帧不寄:要等存档确认提交";
}

// 放得下就不寄:改投只在两个包都放不下时发生。
TEST_F(PlayerBattleSettlementItemTest, InboxDropsThatFitTheBagsAreNotMailed)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    EnableOverflowMail();
    SetGained(kSettlementNonStackItem, 1);
    ASSERT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(1u, Inventory().GetTotalItemCount(kSettlementNonStackItem));
    EXPECT_EQ(0, Outbox().entries_size());
    ASSERT_EQ(1, Results().entries_size());
    EXPECT_FALSE(Results().entries(0).items_mailed());
}

// 改投接不住(待寄队列满:邮件长期寄不出去)时回到整笔延后,零副作用;延后原因照旧带 kBagInsufficientBagSpace ——
// 玩家从临时格取回腾位之后,PlayerInboxSystem::OnBagSpaceFreed 照样提前这一类延后。
TEST_F(PlayerBattleSettlementItemTest, InboxFullBagsDeferWhenTheOutboxCannotTakeTheDrops)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    EnableOverflowMail();
    for (std::size_t i = 0; i < mail_outbox_rules::kMaxEntries; ++i) {
        mail_outbox_rules::Append(Outbox(), 7000 + i, mail_outbox_rules::MailOutboxSource::kBattleOverflow, 1, "t", "b",
                                  {{kSettlementDropItem, 1}}, 1);
    }
    Inventory().SetCapacityForRestore(1); Temporary().SetCapacityForRestore(0);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    SetConsumed(kSettlementStackItem, 1); SetGained(kSettlementNonStackItem, 1);
    const auto outboxBefore = Outbox().SerializeAsString();

    const auto deferred = PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString());
    EXPECT_EQ(PlayerInboxExecKind::kDefer, deferred.kind);
    EXPECT_EQ(static_cast<uint32_t>(kBagInsufficientBagSpace), deferred.reason) << "仍按「背包放不下」分类,取回之后定向唤醒";
    EXPECT_EQ(outboxBefore, Outbox().SerializeAsString());
    EXPECT_EQ(3u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, KillProgress());
    EXPECT_EQ(1u, BagService::ConsecutiveGrantOverflowRejections(player));
    EXPECT_EQ(0, Results().entries_size());
}

// 改投不绕过道具预留:本局的消耗照常从自己的预留里扣、扣完释放;掉落进待寄队列。
// 这正是原来腾不出位置的那种局面 —— 人物背包里只有被押着的满堆,临时格也满。
TEST_F(PlayerBattleSettlementItemTest, InboxFullBagsOfHeldItemsStillSettleByMailingTheDrops)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    EnableOverflowMail();
    tlsEcs.actorRegistry.emplace<PlayerItemHoldComp>(player); // 持久数据,生产里由加载创建
    Inventory().SetCapacityForRestore(1); Temporary().SetCapacityForRestore(0);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    ASSERT_EQ(kSuccess, BagService::PlaceHold(player, settlement.battle_id(), item_hold::ItemHoldKind::kBattle,
                                              {{kSettlementStackItem, 3}}, /*createdAtMs=*/1, /*reviewAfterMs=*/2));
    SetConsumed(kSettlementStackItem, 1); SetGained(kSettlementNonStackItem, 1);

    ASSERT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementStackItem)) << "从本局预留里扣出";
    EXPECT_EQ(0, tlsEcs.actorRegistry.get<PlayerItemHoldComp>(player).holds_size()) << "结算应用之后预留释放";
    ASSERT_EQ(1, Outbox().entries_size());
    EXPECT_EQ(kSettlementNonStackItem, Outbox().entries(0).items(0).config_id());
}

// 整条链(正式的收件箱状态机、执行器与落盘判定):结算那一笔存档确认提交之前不寄 —— 此刻进程崩了,结算会重做,
// 邮件却已经发出,物品就多一份。提交之后才寄;邮件回了 mail_id 才删条目,并请求存盘。
TEST_F(PlayerBattleSettlementItemTest, InboxMailedDropsAreSentOnlyAfterTheSettlementCommits)
{
    ScopedCompositionInbox inbox;
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    EnableOverflowMail();
    Inventory().SetCapacityForRestore(1); Temporary().SetCapacityForRestore(0);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    SetConsumed(kSettlementStackItem, 1); SetGained(kSettlementNonStackItem, 1);

    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    ASSERT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "两包都满,这一局照常应用";
    ASSERT_EQ(1, Outbox().entries_size());
    const uint64_t requestId = Outbox().entries(0).request_id();

    PlayerMailOutboxSystem::TickAt(mailNowMs);
    EXPECT_TRUE(sentMails.empty()) << "结算还没提交:不寄";
    EXPECT_EQ(1, mailSaveRequests) << "条目还没落盘,请求一次存盘";

    ASSERT_NO_FATAL_FAILURE(CommitLedgerAndOutboxSnapshot());
    PlayerMailOutboxSystem::TickAt(mailNowMs);
    ASSERT_EQ(1u, sentMails.size()) << "提交之后才寄";
    EXPECT_EQ(playerId, sentMails[0].playerId);
    EXPECT_EQ(requestId, sentMails[0].requestId);
    EXPECT_EQ(1, Outbox().entries_size()) << "邮件还没回:条目留着";

    sentMails[0].done(PlayerMailOutboxSystem::SendOutcome{true, 0, 9100});
    EXPECT_EQ(0, Outbox().entries_size()) << "回了 mail_id 才删";
    EXPECT_EQ(2, mailSaveRequests) << "删条目之后请求存盘";
}

// 兜底:改投接不住时(本夹具缺省没配发件方)两包都满仍整笔延后,零副作用。
TEST_F(PlayerBattleSettlementItemTest, InboxFullBagsKeepConsumptionGoldHealthAndKillsUnchanged)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    Inventory().SetCapacityForRestore(1); Temporary().SetCapacityForRestore(0);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    SetConsumed(kSettlementStackItem, 1); SetGained(kSettlementNonStackItem, 1);
    const auto slots = Inventory().GridSlots();
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(3u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(slots, Inventory().GridSlots());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, KillProgress());
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
}

// 审计 cpp-economy#2(2026-11-05):临时格满了不再先进先出挤掉旧物。主包与临时格都放不下整批掉落时整笔延后:
// 消耗、金币、气血、击杀都不动,临时格里原有的那件也还在 —— 改动前它会被挤掉,这一局随即记成已应用。
// 来源(收件箱条目)保留,玩家从临时格取回、腾出位置后,下一次重试即应用。
TEST_F(PlayerBattleSettlementItemTest, InboxFullTemporaryBagIsNeverEvictedAndTheWholeSettlementDefers)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    constexpr Guid kOldestTemporaryItem = 9100001;
    Inventory().SetCapacityForRestore(1); Temporary().SetCapacityForRestore(1);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    Temporary().InsertItemForRestore(kOldestTemporaryItem, kSettlementNonStackItem, 1, 0, 1);
    SetConsumed(kSettlementStackItem, 1); SetGained(kSettlementNonStackItem, 1);
    const auto items = ItemBytes();
    const auto slots = Inventory().GridSlots();
    const auto temporarySlots = Temporary().GridSlots();
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_NE(nullptr, Temporary().GetItemCompByGuid(kOldestTemporaryItem)) << "the oldest temporary item is never pushed out";
    EXPECT_EQ(1u, Temporary().OccupiedGridCount());
    EXPECT_EQ(temporarySlots, Temporary().GridSlots());
    EXPECT_EQ(items, ItemBytes());
    EXPECT_EQ(slots, Inventory().GridSlots());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, KillProgress());
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(0, Results().entries_size()) << "a deferred settlement records no recent result";
}

// 评审修正(2026-11-06):两包都放不下而延后的那一局,这一局的冻结(InBattleComp)要等结算应用并确认提交之后才摘。
// 取回若在战斗中也拒,玩家在冻结到期之前腾不出位置,这一局就一直补不上。放行之后:冻结还挂着时取回一件,
// 临时格腾出两格,下一次重试整笔应用 —— 消耗、金币、击杀、掉落都到账,取回的那件原样在人物背包。
// 顺带钉住日志限频用的「连续放不下」计数:每次延后加一,整批发放成功归 0(BagService::ConsecutiveGrantOverflowRejections)。
TEST_F(PlayerBattleSettlementItemTest, InboxDeferredForFullBagsAppliesAfterARetrieveDuringTheBattle)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    constexpr Guid kParkedTemporaryItem = 9300003; // 在两个号段之外:不会与本例铸出的号撞上
    tlsEcs.actorRegistry.emplace<InBattleComp>(player).set_battle_id(settlement.battle_id());
    Inventory().SetCapacityForRestore(2); Temporary().SetCapacityForRestore(2);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));                              // 人物背包 1/2
    Temporary().InsertItemForRestore(kParkedTemporaryItem, kSettlementNonStackItem, 1, 0, 1); // 临时格 1/2
    SetConsumed(kSettlementStackItem, 1); SetGained(kSettlementNonStackItem, 2);              // 要两格:哪个包都放不下
    ASSERT_EQ(0u, BagService::ConsecutiveGrantOverflowRejections(player));
    ASSERT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    ASSERT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    // 日志节拍的计数(§6.6「日志节拍」):每次重试都放不下就加一,只给 WARN 限频,不改任何判定。
    EXPECT_EQ(1u, BagService::ConsecutiveGrantOverflowRejections(player));
    ASSERT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(2u, BagService::ConsecutiveGrantOverflowRejections(player));

    ASSERT_EQ(kSuccess, PlayerBagSystem::RetrieveTemporary(player, kParkedTemporaryItem, false))
        << "the battle freeze must not block the retrieve the deferred settlement is waiting for";
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(0u, BagService::ConsecutiveGrantOverflowRejections(player)) << "a successful grant ends the streak";
    EXPECT_NE(nullptr, Inventory().GetItemCompByGuid(kParkedTemporaryItem)) << "the retrieved item stays in the inventory";
    EXPECT_EQ(2u, Temporary().GetTotalItemCount(kSettlementNonStackItem)) << "both drops landed in the freed temporary bag";
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementStackItem)) << "the consumption was applied once";
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(2u, KillProgress());
}

// 收件箱一个域此刻的调度状态:取回之后的定向唤醒(PlayerInboxSystem::OnBagSpaceFreed)不许碰的那几样。
struct InboxDomainSchedule {
    uint32_t domain{0};
    uint64_t nextCheckMs{0};
    PlayerInboxDeferReason deferReason{PlayerInboxDeferReason::kNone};
    PlayerInboxPhase phase{PlayerInboxPhase::kIdle};
    uint32_t failStreak{0};
    bool operator==(const InboxDomainSchedule&) const = default;
};

std::vector<InboxDomainSchedule> InboxSchedulesExcept(entt::entity player, uint32_t skippedDomain) {
    std::vector<InboxDomainSchedule> schedules;
    for (const auto& state : tlsEcs.actorRegistry.get<PlayerInboxRuntimeComp>(player).domains)
        if (state.domain != skippedDomain)
            schedules.push_back({state.domain, state.nextCheckMs, state.deferReason, state.phase, state.failStreak});
    return schedules;
}

// 评审修正(2026-11-06):两包都满而整笔延后之后,取回成功经 PlayerInboxSystem::OnBagSpaceFreed 把这一域的下一次尝试
// 提到现在 —— 时钟不动、下一拍就整笔应用,不用等退避;没因背包放不下而延后的域(GM 处置域,局中被前置闸延后)一点不动。
// 走的是正式的收件箱状态机与执行器,只替换时钟、传输与存盘回执(ScopedCompositionInbox)。
TEST_F(PlayerBattleSettlementItemTest, InboxRetriesABagFullDeferOnTheNextTickAfterARetrieve)
{
    ScopedCompositionInbox inbox;
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    constexpr Guid kParkedTemporaryItem = 9300004; // 在两个号段之外
    Inventory().SetCapacityForRestore(2); Temporary().SetCapacityForRestore(2);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));                              // 人物背包 1/2
    Temporary().InsertItemForRestore(kParkedTemporaryItem, kSettlementNonStackItem, 1, 0, 1); // 临时格 1/2
    SetConsumed(kSettlementStackItem, 1); SetGained(kSettlementNonStackItem, 2);              // 要两格:哪个包都放不下

    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    ASSERT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "both bags are full: the whole settlement waits";
    PlayerInboxSystem::Tick();
    ASSERT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "without a retrieve it waits for the backoff";
    const auto othersBefore = InboxSchedulesExcept(player, kCompositionBattleDomain);
    ASSERT_FALSE(othersBefore.empty()) << "the GM sanction domain is consumed as well";

    ASSERT_EQ(kSuccess, PlayerBagSystem::RetrieveTemporary(player, kParkedTemporaryItem, false));
    EXPECT_EQ(othersBefore, InboxSchedulesExcept(player, kCompositionBattleDomain))
        << "a domain that was not deferred for bag space is left alone";
    PlayerInboxSystem::Tick(); // 时钟没动:同一时刻的下一拍
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "applied on the next tick, without waiting for the backoff";
    EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(2u, Temporary().GetTotalItemCount(kSettlementNonStackItem)) << "both drops landed in the freed temporary bag";
    EXPECT_EQ(1u, gCompositionInboxFetches.size()) << "the local copy was retried, nothing was fetched again";
    EXPECT_EQ(othersBefore, InboxSchedulesExcept(player, kCompositionBattleDomain));
}

// 只提前「因背包放不下」的延后:执行器为别的原因延后(这里是近期战斗结果组件缺失,在任何改动之前延后)时,
// 取回成功也不动它的退避 —— 原因已经消失,也要等退避到点才重试。
TEST_F(PlayerBattleSettlementItemTest, InboxBagSpaceFreedLeavesOtherExecutorDefersOnTheirBackoff)
{
    ScopedCompositionInbox inbox;
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    constexpr Guid kParkedTemporaryItem = 9300005;
    Temporary().InsertItemForRestore(kParkedTemporaryItem, kSettlementNonStackItem, 1, 0, 1); // 有东西可取回
    tlsEcs.actorRegistry.remove<PlayerBattleResultComp>(player); // 执行器在任何改动之前延后,原因与背包无关

    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    ASSERT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "deferred before any effect";
    ASSERT_EQ(0u, BagService::ConsecutiveGrantOverflowRejections(player)) << "not a bag-space deferral";
    tlsEcs.actorRegistry.emplace<PlayerBattleResultComp>(player); // 原因已经消失,但退避还没到

    ASSERT_EQ(kSuccess, PlayerBagSystem::RetrieveTemporary(player, kParkedTemporaryItem, false));
    PlayerInboxSystem::Tick();
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "a deferral for another reason keeps its backoff";

    gCompositionInboxNowMs += player_inbox_rules::kBackoffMaxMs + 1;
    PlayerInboxSystem::Tick();
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "retried once the backoff is due";
}

// 2026-11-12:唤醒不只来自临时格取回。人物背包里任何经 BagService 出包成功的操作都发「腾位通知」(bag_service.h),
// 这里是上架托管 / 寄出走的那个入口 RemoveItemsByGuid:两包都满而整笔延后的那一局,下一拍就整笔应用,不用等退避。
// 走正式的收件箱状态机与执行器,只替换时钟、传输与存盘回执(ScopedCompositionInbox,订阅方与 scene main 同一处装配)。
TEST_F(PlayerBattleSettlementItemTest, InboxRetriesABagFullDeferOnTheNextTickAfterAnItemLeavesTheInventory)
{
    ScopedCompositionInbox inbox;
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    constexpr Guid kListedItem = 9300006;    // 在两个号段之外
    constexpr Guid kParkedTemporaryItem = 9300007;
    Inventory().SetCapacityForRestore(3); Temporary().SetCapacityForRestore(1);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));                              // 人物背包 1/3
    Inventory().InsertItemForRestore(kListedItem, kSettlementNonStackItem, 1, 1, 1);          // 人物背包 2/3
    Temporary().InsertItemForRestore(kParkedTemporaryItem, kSettlementNonStackItem, 1, 0, 1); // 临时格 1/1
    SetConsumed(kSettlementStackItem, 1); SetGained(kSettlementNonStackItem, 2);              // 要两格:人物背包只空一格,临时格满

    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    ASSERT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "both bags are full: the whole settlement waits";
    PlayerInboxSystem::Tick();
    ASSERT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "without freed space it waits for the backoff";

    // 这一件被扣出人物背包(资产通道上架托管 / 寄出走的就是这个入口;不判战斗,D48):人物背包空出第二格。
    ASSERT_EQ(kSuccess, BagService::RemoveItemsByGuid(player, Inventory(), {kListedItem}, TX_AUCTION_SELL, 1));
    PlayerInboxSystem::Tick(); // 时钟没动:同一时刻的下一拍
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "applied on the next tick, without waiting for the backoff";
    EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementNonStackItem)) << "both drops landed in the freed inventory";
    EXPECT_EQ(1u, gCompositionInboxFetches.size()) << "the local copy was retried, nothing was fetched again";
}

TEST_F(PlayerBattleSettlementItemTest, InboxCommittedConsumptionSurvivesBattleUsableHotReloadAndPreservesOtherInstances)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementDropItem, 2));
    Guid consumedGuid = 0, opaqueGuid = 0;
    Inventory().ForEachItem([&](Guid guid, const ItemComp& item) {
        if (item.config_id() == kSettlementStackItem) consumedGuid = guid;
        if (item.config_id() == kSettlementDropItem) opaqueGuid = guid;
    });
    ASSERT_NE(0u, consumedGuid); ASSERT_NE(0u, opaqueGuid);
    auto* opaque = Inventory().GetItemCompByGuid(opaqueGuid);
    opaque->GetReflection()->MutableUnknownFields(opaque)->AddVarint(900, 7);
    const auto before = ItemBytes();
    const auto slots = Inventory().GridSlots();
    auto* row = const_cast<ItemTable*>(ItemTableManager::Instance().FindByIdSilent(kSettlementStackItem).first);
    ASSERT_NE(nullptr, row);
    struct RestoreBattleUsable { ItemTable& row; uint32_t old; ~RestoreBattleUsable() { row.set_battle_usable(old); } } restore{*row, row->battle_usable()};
    row->set_battle_usable(0);
    SetConsumed(kSettlementStackItem, 1);
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    const auto after = ItemBytes();
    ASSERT_EQ(before.size(), after.size()); ASSERT_EQ(2u, after.size());
    EXPECT_TRUE(after.contains(consumedGuid)); EXPECT_TRUE(after.contains(opaqueGuid));
    EXPECT_EQ(before.at(opaqueGuid), after.at(opaqueGuid));
    ItemComp expected; ASSERT_TRUE(expected.ParseFromString(before.at(consumedGuid))); expected.set_size(2);
    EXPECT_EQ(expected.SerializeAsString(), after.at(consumedGuid));
    EXPECT_EQ(slots, Inventory().GridSlots());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold)); EXPECT_EQ(2u, KillProgress());
}

TEST_F(PlayerBattleSettlementItemTest, InboxUnknownConsumedInstanceCannotBeDowngradedToOrdinaryQuantity)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    Guid guid = 0; Inventory().ForEachItem([&guid](Guid id, const ItemComp&) { guid = id; });
    ASSERT_NE(0u, guid);
    auto* item = Inventory().GetItemCompByGuid(guid);
    item->GetReflection()->MutableUnknownFields(item)->AddVarint(900, 7);
    const auto before = ItemBytes();
    const auto slots = Inventory().GridSlots();
    SetConsumed(kSettlementStackItem, 1);
    EXPECT_EQ(PlayerInboxExecKind::kVersionSkew, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(before, ItemBytes()); EXPECT_EQ(slots, Inventory().GridSlots());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)); EXPECT_EQ(0u, KillProgress());
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
}

TEST_F(PlayerBattleSettlementItemTest, InboxKnownConsumptionStillClampsToActualHeldInstances)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 1)); SetConsumed(kSettlementStackItem, 3);
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_TRUE(ItemBytes().empty()); EXPECT_EQ(0u, Inventory().OccupiedGridCount());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold)); EXPECT_EQ(2u, KillProgress());
}

// 战斗道具预留(battle-item-reservation.md):结算从本局自己的预留里扣 —— 押着的道具照样扣得出,不被夹紧;
// 扣完连同余量一起释放,与扣消耗同一帧。
TEST_F(PlayerBattleSettlementItemTest, InboxConsumesFromItsOwnHoldAndReleasesIt)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    tlsEcs.actorRegistry.emplace<PlayerItemHoldComp>(player); // 持久数据,生产里由加载创建
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    ASSERT_EQ(kSuccess, BagService::PlaceHold(player, settlement.battle_id(), item_hold::ItemHoldKind::kBattle,
                                              {{kSettlementStackItem, 3}}, 1, 2));
    ASSERT_EQ(0u, BagService::RemovableCount(player, Inventory(), kSettlementStackItem)) << "前提:三瓶都押着";
    SetConsumed(kSettlementStackItem, 2);
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(1u, Inventory().GetTotalItemCount(kSettlementStackItem)) << "本局的消耗从预留里扣出,没有被夹紧";
    EXPECT_EQ(0, tlsEcs.actorRegistry.get<PlayerItemHoldComp>(player).holds_size()) << "结算应用之后预留释放";
    EXPECT_EQ(1u, BagService::RemovableCount(player, Inventory(), kSettlementStackItem)) << "余量放开";
}

// 别的局押着的道具不许被这一局的结算扣走:按扣掉别的预留之后的数量夹紧,那一局的预留原样留着。
TEST_F(PlayerBattleSettlementItemTest, InboxCannotConsumeAnotherBattlesHold)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    tlsEcs.actorRegistry.emplace<PlayerItemHoldComp>(player);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    constexpr uint64_t kOtherBattle = 9701;
    ASSERT_NE(kOtherBattle, settlement.battle_id());
    ASSERT_EQ(kSuccess, BagService::PlaceHold(player, kOtherBattle, item_hold::ItemHoldKind::kBattle,
                                              {{kSettlementStackItem, 2}}, 1, 2));
    SetConsumed(kSettlementStackItem, 3);
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementStackItem)) << "只扣得出没被别的局押着的那一瓶";
    const auto& holds = tlsEcs.actorRegistry.get<PlayerItemHoldComp>(player);
    ASSERT_EQ(1, holds.holds_size());
    EXPECT_EQ(kOtherBattle, holds.holds(0).hold_id());
    EXPECT_EQ(2u, item_hold::HeldCount(holds, kSettlementStackItem));
}

// ---- 结算里有本节点 Item 表查不到的配置号:整笔 DEFER(2026-11-11,混版本持久字段保护设计 §13 第 10 条)----
//
// Item 表行 id 只增不删(导表器按 cfg_ids_permanent 守住),所以查不到只可能是这一行还没热更到本节点,或结算来自更新版本的
// battle 节点。整笔 DEFER、零副作用,热更到这一行之后本地续做即可成功。
// 2026-10-30 的旧口径(C-2)按「行可能被热更删掉」定:只剔除这一项、其余照常 APPLIED。行不会再被删之后,
// 剔除就是丢掉玩家这一局的掉落,所以这两条用例的期望从 APPLIED 改成了 DEFER。

// 掉落里有查不到的配置号(这里用一个表里没有的号):同一笔里查得到的掉落、金币、击杀与 HP 也都不动,不铸号、不记流水。
TEST_F(PlayerBattleSettlementItemTest, InboxDropWithConfigUnknownToThisNodeDefersWholeSettlement)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    constexpr uint32_t kUnknownConfig = 0x7FFFFFF1u;
    ASSERT_FALSE(ItemTableManager::Instance().Exists(kUnknownConfig)) << "前置:本节点表里没有这一行";
    SetGained(kSettlementDropItem, 2);
    SetGained(kUnknownConfig, 3);
    const auto itemGuidsBefore = tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available();
    const auto txGuidsBefore = tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Available();
    ASSERT_NO_FATAL_FAILURE(ExpectInboxExchangeRejectedWithoutEffects(PlayerInboxExecKind::kDefer));
    EXPECT_EQ(0u, Inventory().GetTotalItemCount(kSettlementDropItem)) << "查得到的那一种掉落也不先发";
    EXPECT_EQ(itemGuidsBefore, tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available()) << "没有铸新实例的号";
    EXPECT_EQ(txGuidsBefore, tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Available()) << "没有记流水";
    // 再试一次还是同一个结论,并且不带「背包放不下」的原因:腾背包不会把它提前,照常退避到这一行热更到为止。
    const auto retried = PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString());
    EXPECT_EQ(PlayerInboxExecKind::kDefer, retried.kind);
    EXPECT_EQ(0u, retried.reason);
}

// 消耗里有查不到的配置号:同样整笔 DEFER,同一笔里查得到的消耗也不扣;查不到的那一项不按「持有 0」夹紧后照常应用。
// 这不是版本错位:不停用整个战斗结算域(kVersionSkew 要等实体重建才重拉),本地退避重试即可。
// 行还在而玩家实例带未知字段,仍按版本错位(InboxUnknownConsumedInstanceCannotBeDowngradedToOrdinaryQuantity)。
TEST_F(PlayerBattleSettlementItemTest, InboxConsumptionWithConfigUnknownToThisNodeDefersWholeSettlement)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    constexpr uint32_t kUnknownConfig = 0x7FFFFFF2u;
    ASSERT_FALSE(ItemTableManager::Instance().Exists(kUnknownConfig)) << "前置:本节点表里没有这一行";
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    SetConsumed(kSettlementStackItem, 1);
    SetConsumed(kUnknownConfig, 2);
    ASSERT_NO_FATAL_FAILURE(ExpectInboxExchangeRejectedWithoutEffects(PlayerInboxExecKind::kDefer));
    EXPECT_EQ(3u, Inventory().GetTotalItemCount(kSettlementStackItem)) << "查得到的消耗也不先扣";
}

// 把几行从本节点 Item 表的主键索引里摘掉,模拟「这几行还没热更到本节点」:查行与 Exists 都走这份索引
// (与 player_equip_test 的 EditableEnhanceIndex 同一类手段)。HotUpdate() 就是热更本身:重新加载整张表,行回来。
// 析构时无条件再加载一次:用例中途失败也不把缺行的表漏给后面的用例。
class ScopedItemRowsNotYetHotUpdated {
public:
    explicit ScopedItemRowsNotYetHotUpdated(std::initializer_list<uint32_t> configIds) {
        auto& index = const_cast<ItemTableManager::IdMapType&>(ItemTableManager::Instance().GetIdMap());
        for (const uint32_t configId : configIds) index.erase(configId);
    }
    ~ScopedItemRowsNotYetHotUpdated() { HotUpdate(); }
    ScopedItemRowsNotYetHotUpdated(const ScopedItemRowsNotYetHotUpdated&) = delete;
    ScopedItemRowsNotYetHotUpdated& operator=(const ScopedItemRowsNotYetHotUpdated&) = delete;
    void HotUpdate() { ItemTableManager::Instance().Load(); }
};

// 整笔延后的那一局,热更把缺的行补到本节点之后重试即 APPLIED,与从未延后过的结算一样:延后期间什么都没动
// (这一局的道具预留也原样押着,不会被别的出口拿走),重试时消耗从预留里扣、掉落入包、金币 / 击杀 / HP 到账。
// 生产里重试由收件箱本地退避驱动(1s → 60s,不重新拉取),这里直接再调一次执行器。
TEST_F(PlayerBattleSettlementItemTest, InboxSettlementAppliesOnRetryOnceTheItemRowsAreHotUpdated)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    tlsEcs.actorRegistry.emplace<PlayerItemHoldComp>(player); // 持久数据,生产里由加载创建
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3)); // 铺底与建预留在摘行之前:入包要查行
    ASSERT_EQ(kSuccess, BagService::PlaceHold(player, settlement.battle_id(), item_hold::ItemHoldKind::kBattle,
                                              {{kSettlementStackItem, 3}}, 1, 2));
    SetConsumed(kSettlementStackItem, 2);
    SetGained(kSettlementDropItem, 2);
    const auto payload = settlement.SerializeAsString();

    ScopedItemRowsNotYetHotUpdated lagging{kSettlementStackItem, kSettlementDropItem};
    ASSERT_FALSE(ItemTableManager::Instance().Exists(kSettlementStackItem)) << "前置:消耗的那一行还没热更到";
    ASSERT_FALSE(ItemTableManager::Instance().Exists(kSettlementDropItem)) << "前置:掉落的那一行还没热更到";
    ASSERT_NO_FATAL_FAILURE(ExpectInboxExchangeRejectedWithoutEffects(PlayerInboxExecKind::kDefer));
    EXPECT_EQ(1, tlsEcs.actorRegistry.get<PlayerItemHoldComp>(player).holds_size()) << "延后不放这一局的道具预留";

    lagging.HotUpdate();
    ASSERT_TRUE(ItemTableManager::Instance().Exists(kSettlementStackItem));
    ASSERT_TRUE(ItemTableManager::Instance().Exists(kSettlementDropItem));
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, payload).kind)
        << "同一份原件,行热更到之后本地续做即成功";
    EXPECT_EQ(1u, Inventory().GetTotalItemCount(kSettlementStackItem)) << "消耗从预留里扣出";
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementDropItem)) << "掉落入包";
    EXPECT_EQ(0, tlsEcs.actorRegistry.get<PlayerItemHoldComp>(player).holds_size()) << "应用之后预留释放";
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(80u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(1, Results().entries_size()) << "延后那一次不记近期结果,应用这一次记一条";
}

TEST_F(PlayerBattleSettlementItemTest, InboxMissionRewardFailureRetainsClaimableEntitlement)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    auto* row = const_cast<MissionTable*>(MissionTableManager::Instance().FindByIdSilent(4).first);
    ASSERT_NE(nullptr, row);
    ASSERT_NE(nullptr, RewardTableManager::Instance().FindByIdSilent(row->reward_id()).first);
    row->set_target_count(0, 1); row->set_target_count(1, 1);
    Inventory().SetCapacityForRestore(0); Temporary().SetCapacityForRestore(0);
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    auto& missions = tlsEcs.actorRegistry.get<MissionsContainerComp>(player).map.at(MissionListComp::kPlayerMission);
    EXPECT_TRUE(missions.IsComplete(4)); EXPECT_TRUE(missions.IsClaimable(4));
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    ASSERT_EQ(kSuccess, PlayerMissionSystem::CheckClaim(player, MissionListComp::kPlayerMission, 4));
    EXPECT_EQ(0u, Inventory().OccupiedGridCount()) << "容量不足时自动任务奖励没有部分入包";
    Inventory().SetCapacityForRestore(20);
    EXPECT_EQ(kSuccess, PlayerMissionSystem::ClaimReward(player, MissionListComp::kPlayerMission, 4));
    EXPECT_FALSE(missions.IsClaimable(4));
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "后领不重加结算金币/击杀";
}

TEST_F(PlayerBattleSettlementItemTest, PreparedExchangeCannotConsumeOrCreditWhenBothTargetsReject)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    Inventory().SetCapacityForRestore(1); Temporary().SetCapacityForRestore(0);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    const auto slots = Inventory().GridSlots();
    const auto txBefore = tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Available();
    int credits = 0;
    const auto result = BagService::ConsumeInventoryAndGrant(player,
        {{kSettlementStackItem, 1}}, {{kSettlementNonStackItem, 1}}, 7001, "prepared-test", [&] {
            ++credits; return CurrencySystem::AddCurrency(player, kCurrencyGold, 5);
        });
    EXPECT_NE(kSuccess, result);
    EXPECT_EQ(0, credits);
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(3u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(slots, Inventory().GridSlots());
    EXPECT_EQ(0u, Temporary().OccupiedGridCount());
    EXPECT_EQ(txBefore, tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Available());
}

TEST_F(PlayerBattleSettlementItemTest, PreparedExchangeUsesSpaceFreedByConsumptionBeforeGrant)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    Inventory().SetCapacityForRestore(1); Temporary().SetCapacityForRestore(0);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 2));
    int credits = 0;
    ASSERT_EQ(kSuccess, BagService::ConsumeInventoryAndGrant(player,
        {{kSettlementStackItem, 2}}, {{kSettlementNonStackItem, 1}}, 7002, "prepared-test", [&] {
            ++credits; return CurrencySystem::AddCurrency(player, kCurrencyGold, 5);
        }));
    EXPECT_EQ(1, credits);
    EXPECT_EQ(5u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(1u, Inventory().GetTotalItemCount(kSettlementNonStackItem));
    EXPECT_TRUE(Inventory().IsLayerConsistent());
    EXPECT_EQ(0u, Temporary().OccupiedGridCount());
}

TEST_F(PlayerBattleSettlementItemTest, PreparedExchangeCommitsConsumptionAndWholeTemporaryBatchTogether)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    Inventory().SetCapacityForRestore(1); Temporary().SetCapacityForRestore(1);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    ASSERT_EQ(kSuccess, BagService::ConsumeInventoryAndGrant(player,
        {{kSettlementStackItem, 1}}, {{kSettlementNonStackItem, 1}}, 7003, "prepared-test"));
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(0u, Inventory().GetTotalItemCount(kSettlementNonStackItem));
    EXPECT_EQ(1u, Temporary().GetTotalItemCount(kSettlementNonStackItem));
    EXPECT_TRUE(Inventory().IsLayerConsistent()); EXPECT_TRUE(Temporary().IsLayerConsistent());
}

// 同一条回归落在 BagService 一层(审计 cpp-economy#2):临时格满了不淘汰,整笔拒绝发生在 beforeCommit(货币)之前 ——
// 回调一次都没跑,两个包逐字节不变,临时格里最早那件还在,也没有写任何流水。
TEST_F(PlayerBattleSettlementItemTest, PreparedExchangeFullTemporaryBagRefusesTheWholeGrantWithoutEvicting)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    constexpr Guid kOldestTemporaryItem = 9100002;
    Inventory().SetCapacityForRestore(1); Temporary().SetCapacityForRestore(1);
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    Temporary().InsertItemForRestore(kOldestTemporaryItem, kSettlementNonStackItem, 1, 0, 1);
    const auto items = ItemBytes();
    const auto temporarySlots = Temporary().GridSlots();
    const auto txBefore = tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Available();
    int credits = 0;
    EXPECT_NE(kSuccess, BagService::ConsumeInventoryAndGrant(player,
        {{kSettlementStackItem, 1}}, {{kSettlementDropItem, 1}}, 7006, "prepared-test", [&] {
            ++credits; return CurrencySystem::AddCurrency(player, kCurrencyGold, 5);
        }));
    EXPECT_EQ(0, credits) << "the currency callback only runs after every bag step has succeeded";
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(items, ItemBytes());
    EXPECT_NE(nullptr, Temporary().GetItemCompByGuid(kOldestTemporaryItem)) << "never evicted";
    EXPECT_EQ(1u, Temporary().OccupiedGridCount());
    EXPECT_EQ(temporarySlots, Temporary().GridSlots());
    EXPECT_EQ(txBefore, tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Available()) << "no transaction log was written";
}

TEST_F(PlayerBattleSettlementItemTest, PreparedExchangeExternalCreditRefusalPublishesNoBagOrLogs)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    const auto slots = Inventory().GridSlots();
    const auto txBefore = tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Available();
    int attempts = 0;
    EXPECT_NE(kSuccess, BagService::ConsumeInventoryAndGrant(player,
        {{kSettlementStackItem, 1}}, {{kSettlementDropItem, 1}}, 7004, "prepared-test", [&] {
            ++attempts; return uint32_t{kInvalidParameter};
        }));
    EXPECT_EQ(1, attempts);
    EXPECT_EQ(3u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(0u, Inventory().GetTotalItemCount(kSettlementDropItem));
    EXPECT_EQ(slots, Inventory().GridSlots());
    EXPECT_EQ(txBefore, tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Available());
}

TEST_F(PlayerBattleSettlementItemTest, PreparedExchangeGainBlockRejectsBeforeConsumptionOrCredit)
{
    ScopedPreparedExchangeSegments segments;
    ASSERT_TRUE(segments.Install());
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    struct RestoreBlock {
        bool original{GainBlockService::IsGloballyBlocked(GainBlockService::GainType::kItem, kSettlementDropItem)};
        RestoreBlock() { GainBlockService::BlockGlobal(GainBlockService::GainType::kItem, kSettlementDropItem); }
        ~RestoreBlock() { if (!original) GainBlockService::UnblockGlobal(GainBlockService::GainType::kItem, kSettlementDropItem); }
    } block;
    int credits = 0;
    EXPECT_NE(kSuccess, BagService::ConsumeInventoryAndGrant(player,
        {{kSettlementStackItem, 1}}, {{kSettlementDropItem, 1}}, 7005, "prepared-test", [&] {
            ++credits; return uint32_t{kSuccess};
        }));
    EXPECT_EQ(0, credits);
    EXPECT_EQ(3u, Inventory().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(0u, Inventory().GetTotalItemCount(kSettlementDropItem));
}

TEST_F(PlayerBattleSettlementItemTest, ConsumedForItemPlayerDoesNotHaveDoesNotFailSettlement) {
    SetConsumed(kSettlementStackItem, 2);
    SetGained(kSettlementDropItem, 1);

    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));

    EXPECT_EQ(Inventory().GetTotalItemCount(kSettlementStackItem), 0u);
    EXPECT_EQ(Inventory().GetTotalItemCount(kSettlementDropItem), 1u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 12u);
}

// 审计 cpp-economy#0(data-overwrite-rollback-audit-20261018.md §2.4):物品号段暂时发不出号。
// 在金币之前按掉落的新实例数上界预检号段余量:不够就整笔延后、零副作用,预检本身也不耗号。
// 号段续上后续做照常应用一次 —— 延后不是丢弃。
TEST_F(PlayerBattleSettlementItemTest, ItemGuidShortageDefersWholeSettlementBeforeGold) {
    ScopedItemSegmentBaseline restoreBaseline;
    GiveItem(kSettlementStackItem, 5);  // 铺底在换号段之前,用的是基线号段
    SetConsumed(kSettlementStackItem, 2);
    SetGained(kSettlementNonStackItem, 3);  // 3 件不可叠加 = 3 个新实例
    ASSERT_TRUE(ArmSettlementMissionItemSegment(99300000, 99300002));  // 只剩 2 个号

    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
    EXPECT_EQ(Inventory().GetTotalItemCount(kSettlementStackItem), 5u);
    EXPECT_EQ(Inventory().GetTotalItemCount(kSettlementNonStackItem), 0u);
    EXPECT_EQ(Temporary().GetTotalItemCount(kSettlementNonStackItem), 0u);
    EXPECT_EQ(0u, KillProgress());
    EXPECT_EQ(tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health(), 100u);
    EXPECT_EQ(gPersistCalls, 0);
    EXPECT_EQ(tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available(), 2u);

    ASSERT_TRUE(ArmSettlementMissionItemSegment(99400000, 99500000));  // 续段到达
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 12u);
    EXPECT_EQ(Inventory().GetTotalItemCount(kSettlementStackItem), 3u);
    EXPECT_EQ(Inventory().GetTotalItemCount(kSettlementNonStackItem), 3u);
    EXPECT_EQ(KillProgress(), 2u);
}

// 预检的上界也覆盖「主背包放不下 → 整批转投临时格」:主背包在空间规划阶段就拒绝,一个号都不铸,
// 转投临时格那一次最多铸 BagService::MaxNewInstancesFor 个。号段恰好只剩这么多时必须照常落地,
// 否则预检会把本可发放的掉落误判为号段不足,让结算无限延后。
TEST_F(PlayerBattleSettlementItemTest, ExactItemGuidCapacityCoversTemporaryFallback) {
    ScopedItemSegmentBaseline restoreBaseline;
    Inventory().SetCapacityForRestore(1);
    constexpr Guid oldItem = (uint64_t{1} << 60) + 9912;
    Inventory().InsertItemForRestore(oldItem, 3, 1, 0, 1);
    settlement.clear_defeated_monsters();
    SetGained(kSettlementStackItem, 3);  // 可叠加,各占 1 个新实例
    SetGained(kSettlementDropItem, 2);
    ASSERT_TRUE(ArmSettlementMissionItemSegment(99600000, 99600002));  // 恰好 2 个号

    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(1u, Inventory().OccupiedGridCount());
    EXPECT_EQ(3u, Temporary().GetTotalItemCount(kSettlementStackItem));
    EXPECT_EQ(2u, Temporary().GetTotalItemCount(kSettlementDropItem));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 12u);
    EXPECT_EQ(tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available(), 0u);
}

// 领段请求只计数、不自动回包的 item 号段(r2-battle#3 用例):Warm 的首段请求随即落下 [lo, hi)。
// step 同时是 MaxStep(minStep / maxStep 留 0 = 钉在初值上)。
int gSettlementSegmentFetches = 0;
bool ArmCountingItemSegment(uint64_t lo, uint64_t hi, uint32_t step = 100000) {
    auto& client = tlsGuidSegmentRegistry.Get(GuidKind::kItem);
    client.Reset();
    GuidSegmentClient::Options options;
    options.mixIds = false;
    options.kindName = "item";
    options.initialStep = step;
    gSettlementSegmentFetches = 0;
    if (!client.Enable(options, [](const std::string&, uint32_t) { ++gSettlementSegmentFetches; return true; },
        [](GuidSegmentClient::TimerKind, double, std::function<void()>) {}, [] { return 0.0; })) return false;
    client.Warm();
    client.OnResponse(0, lo, hi);
    return client.IsReady();
}

// 审计 R2 r2-battle#3(2026-11-06):「需要量 > 剩余 > 预取阈值、又没有下一段」。预检整笔 DEFER、一个号都不发,
// 而预取只在发号之后判阈值 —— 改动前没有人续段,这笔结算永远 DEFER,玩家的票停在 state 3。
// 现在预检判出不足就请号段客户端续一段(单飞),续的那一段落下之后的重试照常应用一次。
TEST_F(PlayerBattleSettlementItemTest, ItemGuidShortageAboveThePrefetchThresholdRequestsATopUp) {
    ScopedItemSegmentBaseline restoreBaseline;
    SetGained(kSettlementNonStackItem, 3);  // 3 件不可叠加 = 3 个新实例
    ASSERT_TRUE(ArmCountingItemSegment(99700000, 99700002));  // 剩 2 个号;预取阈值 ceil(0.1 × 2) = 1,剩余在阈值之上
    ASSERT_EQ(1, gSettlementSegmentFetches) << "前置:只有 Warm 的那一次领段";

    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement)) << "号不够:整笔 DEFER";
    EXPECT_EQ(2, gSettlementSegmentFetches) << "预检判出不足就续段";
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
    EXPECT_EQ(0u, KillProgress());
    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(2, gSettlementSegmentFetches) << "单飞:续段在途时重试不再多发";

    tlsGuidSegmentRegistry.Get(GuidKind::kItem).OnResponse(0, 99800000, 99900000);  // 续的那一段落下
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(Inventory().GetTotalItemCount(kSettlementNonStackItem), 3u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 12u);
    EXPECT_EQ(KillProgress(), 2u);
}

// 评审修正(2026-11-06):掉落要的新实例比号段一段最多能给的(MaxStep)还多,续段永远凑不齐(kExceedsMaxStep)。
// 战斗结算不能拒收:奖励与消耗都在这一笔里,拒了就丢奖励或白喝药。所以整笔 DEFER(打 ERROR)、原件留在收件箱,
// 一点效果都不落、一个号都不领;与资产通道记终局拒绝不同。调大 IdSegments 的 MaxStep 之后下一次重试自愈。
TEST_F(PlayerBattleSettlementItemTest, ItemGuidNeedAboveTheMaxStepDefersTheWholeSettlementWithoutFetching) {
    ScopedItemSegmentBaseline restoreBaseline;
    SetGained(kSettlementNonStackItem, 3);  // 3 个新实例
    ASSERT_TRUE(ArmCountingItemSegment(99700000, 99700002, /*step=*/2));  // 剩 2 个号;一段最多 2 个
    ASSERT_EQ(1, gSettlementSegmentFetches);

    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement)) << "续段凑不齐也只延后,不拒收";
    EXPECT_FALSE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(1, gSettlementSegmentFetches) << "终局结论不领段";
    EXPECT_FALSE(tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().topUpPending);
    EXPECT_EQ(tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available(), 2u) << "一个号都没发";
    EXPECT_EQ(Inventory().GetTotalItemCount(kSettlementNonStackItem), 0u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
    EXPECT_EQ(0u, KillProgress());
}

// 上界口径:不可叠加按件计,可叠加按满堆向上取整;查不到配置行的项按 0 计
// (整批会因配置错误被拒、一个号都不铸,与号段余量无关,不能因此把结算挡成永久延后)。
TEST(BagServiceNewInstanceBound, CountsStacksPerConfigAndIgnoresUnknownRows) {
    ItemTableManager::Instance().Load();
    EXPECT_EQ(0u, BagService::MaxNewInstancesFor(ItemCountMap{}));
    EXPECT_EQ(3u, BagService::MaxNewInstancesFor(ItemCountMap{{kSettlementNonStackItem, 3}}));
    EXPECT_EQ(1u, BagService::MaxNewInstancesFor(ItemCountMap{{kSettlementStackItem, 999}}));
    EXPECT_EQ(2u, BagService::MaxNewInstancesFor(ItemCountMap{{kSettlementStackItem, 1000}}));
    EXPECT_EQ(4u, BagService::MaxNewInstancesFor(
        ItemCountMap{{kSettlementNonStackItem, 3}, {kSettlementDropItem, 5}}));
    EXPECT_EQ(0u, BagService::MaxNewInstancesFor(ItemCountMap{{999999999u, 7}}));
}

}  // namespace

namespace {

// ---- 2026-10-16:登录钩子「没问到」进复查(单测里没有 Redis 连接,RedisReady() 恒为 false)----
//
// 空应答与 Redis 不可用是同一类「没问到」;回调里按应答形状分流的判定由 routing_identity_test 的
// BattleLockLoginHook.* 盯住,这里盯调用点:没问到时挂复查标记、不当结论、不被 reaper 节拍丢掉。

// 读不了锁不等于没有锁:不重建冻结,等 Redis 恢复后的节拍重读。
TEST_F(PlayerBattleSettlementTest, EnterSceneWithoutRedisSchedulesLoginRecheck) {
    ASSERT_FALSE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player));
    PlayerBattleSystem::OnPlayerEnterScene(player, LOGIN_FIRST);
    EXPECT_TRUE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player));
    // 没问到就不是结论:不凭空冻结。
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
    EXPECT_EQ(gPersistCalls, 0);
}

// reaper 节拍遇到 Redis 仍不可用:标记原样保留,等 Redis 恢复后的节拍再跑;重复节拍不叠加副作用。
TEST_F(PlayerBattleSettlementTest, LoginRecheckSurvivesReaperTicksWhileRedisIsDown) {
    PlayerBattleSystem::OnPlayerEnterScene(player, LOGIN_FIRST);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player));
    for (int tick = 0; tick < 3; ++tick) {
        PlayerBattleSettlementTestAccess::RunLoginRechecks();
        EXPECT_TRUE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player)) << "tick " << tick;
    }
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
}

// 退出中的实体视同离线:节拍摘掉标记、不重跑(不论 Redis 是否可用),下次进场登录钩子重读。
TEST_F(PlayerBattleSettlementTest, ExitingPlayerLoginRecheckIsDroppedWithoutRerun) {
    PlayerBattleSystem::OnPlayerEnterScene(player, LOGIN_FIRST);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player));
    tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
    PlayerBattleSettlementTestAccess::RunLoginRechecks();
    EXPECT_FALSE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
}

// 跨 zone 交接中:标记保留、本轮不跑 —— 重跑会在即将销毁的源实体上按锁重建冻结并推重连提示。
// 交接完成随实体销毁;交接撤销后下一个节拍再跑。
// 注意:单测里 Redis 恒不可用,这条用例分不清「交接中保留」与「Redis 不可用保留」(第二轮评审指出);
// 两条分支的区分由 routing_identity_test 的 BattleLockLoginHook.RecheckEntryDecisionCoversEveryState 盯住。
TEST_F(PlayerBattleSettlementTest, TravelHandoffKeepsLoginRecheckForLater) {
    PlayerBattleSystem::OnPlayerEnterScene(player, LOGIN_FIRST);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player));
    tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
    PlayerBattleSettlementTestAccess::RunLoginRechecks();
    EXPECT_TRUE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
}

// 标记只挂在实体上:实体销毁即随之消失(下次进场登录钩子会重跑),不会留下指向已销毁实体的复查。
TEST_F(PlayerBattleSettlementTest, LoginRecheckDiesWithTheEntity) {
    PlayerBattleSystem::OnPlayerEnterScene(player, LOGIN_FIRST);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player));
    tlsEcs.actorRegistry.destroy(player);
    EXPECT_FALSE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player));
    PlayerBattleSettlementTestAccess::RunLoginRechecks();  // 无标记可跑,也不碰已销毁实体
    player = entt::null;  // TearDown 不再 destroy
}

// ---- 2026-10-19:reaper 判作废的局不再按锁重建(第二、三轮评审 P3)----
//
// 删锁没落地时锁还指向刚作废的那一局;按锁重建的两个入口(登录重建、迟到确认重建)都先比本实体记下的作废局,
// 相等就不重建、补一次条件删锁。比较本身由 routing_identity_test 的 BattleLockLoginHook.LockRebuild* 盯住
// (回调里才走得到,单测没有 Redis);这里盯「到期收尾时确实记下了作废局」这一步。

// FIGHTING 到期收尾:先记下作废局,再条件删锁、摘冻结。不应用、不发奖,也不再去 Redis 读任何结算。
TEST_F(PlayerBattleSettlementTest, FightingExpiryRemembersTheExpiredBattle) {
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    ASSERT_EQ(PlayerBattleSettlementTestAccess::ExpiredFightingBattleId(player), 0u);

    PlayerBattleSettlementTestAccess::ReleaseExpiredFightingFreeze(player, playerId, settlement.battle_id());

    EXPECT_EQ(PlayerBattleSettlementTestAccess::ExpiredFightingBattleId(player), settlement.battle_id());
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
    EXPECT_FALSE(PlayerBattleSettlementTestAccess::LoginRecheckPending(player));
    ASSERT_EQ(1u, gLockReleases.size());
    EXPECT_EQ(playerId, gLockReleases.front().playerId);
    EXPECT_EQ(settlement.battle_id(), gLockReleases.front().battleId);
    ASSERT_EQ(1u, gFollowWakes.size());
    EXPECT_EQ(1u, gLockReleasesAtFollowWake.front()) << "删锁命令必须先于跟随链读锁";
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
    EXPECT_EQ(gPersistCalls, 0);
}

// 冻结到期之后结算才到(收件箱迟迟没投到):照常应用一次、不把玩家冻回去;提交确认时条件删锁再发一次(幂等)。
TEST_F(PlayerBattleSettlementTest, SettlementArrivingAfterFreezeExpiryAppliesWithoutRefreezing) {
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    PlayerBattleSettlementTestAccess::ReleaseExpiredFightingFreeze(player, playerId, settlement.battle_id());
    ASSERT_EQ(1u, gLockReleases.size());

    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_FALSE(PlayerBattleSystem::IsInBattle(player));

    EXPECT_TRUE(PlayerBattleSystem::CompleteInboxSettlement(player, settlement.SerializeAsString()));
    EXPECT_FALSE(PlayerBattleSystem::IsInBattle(player));
    ASSERT_EQ(2u, gLockReleases.size());
    EXPECT_EQ(settlement.battle_id(), gLockReleases.back().battleId);
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
}

// 组件已不在时解冻早已发生,跟随链当时读到锁还在会跳过:只有这条命令确实删掉了锁才补一次跟随,落在现任实体上。
// 回包没落地 / 没删到 / 玩家已备战下一局都不补。摘组件那条路径不走这里,不会多跟随一次。
TEST_F(PlayerBattleSettlementTest, CompleteWithoutFreezeWakesFollowOnlyWhenThisCommandDeletedTheLock) {
    ASSERT_TRUE(PlayerBattleSystem::CompleteInboxSettlement(player, settlement.SerializeAsString()));
    ASSERT_EQ(1u, gLockReleases.size());
    EXPECT_EQ(settlement.battle_id(), gLockReleases.front().battleId);
    EXPECT_TRUE(gFollowWakes.empty()) << "回包之前不补";

    gLockReleases.front().onReply(nullptr);
    redisReply error{};
    error.type = REDIS_REPLY_ERROR;
    gLockReleases.front().onReply(&error);
    auto notDeleted = IntegerReply(0);
    gLockReleases.front().onReply(&notDeleted);
    EXPECT_TRUE(gFollowWakes.empty()) << "没落地的回包不能当成锁已放掉";

    auto deleted = IntegerReply(1);
    gLockReleases.front().onReply(&deleted);
    ASSERT_EQ(1u, gFollowWakes.size());
    EXPECT_EQ(player, gFollowWakes.front());

    tlsEcs.actorRegistry.emplace<InBattleComp>(player).set_battle_id(settlement.battle_id() + 1);
    gLockReleases.front().onReply(&deleted);
    EXPECT_EQ(1u, gFollowWakes.size()) << "已备战下一局:那一局解冻时自会触发跟随";
}

// 同一局的冻结还在:条件删锁恰好一次,且先于摘组件(跟随链读 battle:lock fail-closed);摘组件已触发跟随,回包不再补第二次。
TEST_F(PlayerBattleSettlementTest, CompleteReleasesLockBeforeRemovingFreezeOfTheSameBattle) {
    tlsEcs.actorRegistry.emplace<InBattleComp>(player).set_battle_id(settlement.battle_id());
    ASSERT_TRUE(PlayerBattleSystem::CompleteInboxSettlement(player, settlement.SerializeAsString()));
    EXPECT_FALSE(PlayerBattleSystem::IsInBattle(player));
    ASSERT_EQ(1u, gLockReleases.size());
    ASSERT_EQ(1u, gFollowWakes.size());
    EXPECT_EQ(1u, gLockReleasesAtFollowWake.front());
    auto deleted = IntegerReply(1);
    gLockReleases.front().onReply(&deleted);
    EXPECT_EQ(1u, gFollowWakes.size());
}

// 单槽:只留最近一局。锁还在时 match 拦着排队,只有锁没了才可能有下一局,那时旧值已无锁可比。
TEST_F(PlayerBattleSettlementTest, ExpiredBattleSlotKeepsOnlyTheLatest) {
    PlayerBattleSettlementTestAccess::ReleaseExpiredFightingFreeze(player, playerId, 801);
    PlayerBattleSettlementTestAccess::ReleaseExpiredFightingFreeze(player, playerId, 802);
    EXPECT_EQ(PlayerBattleSettlementTestAccess::ExpiredFightingBattleId(player), 802u);
}

// ---- 2026-10-19(合并前独立复核 P3-2):重建入口的裁决接线 ----
//
// 两个重建入口在 Redis 回调里调同一个 DecideLockRebuild(作废槽位 → ClassifyLockRebuild);
// 单测经 DecideLockRebuildFor 走同一个函数,盯住「槽位确实被读进裁决」。回调里的分支本身仍只靠评审与人工场景
// (单测没有 Redis,走不进回调)。

// FIGHTING 到期记下 701 之后:锁指向 701 不重建,锁指向别的局照常重建。
TEST_F(PlayerBattleSettlementTest, LockRebuildWiringReadsThisEntitysExpiredSlot) {
    using battle_lock::LockRebuildDecision;
    PlayerBattleSettlementTestAccess::ReleaseExpiredFightingFreeze(player, playerId, 701);
    EXPECT_EQ(PlayerBattleSettlementTestAccess::DecideLockRebuild(player, 701), LockRebuildDecision::kSkipExpired);
    EXPECT_EQ(PlayerBattleSettlementTestAccess::DecideLockRebuild(player, 702), LockRebuildDecision::kRebuild);
}

// 没有作废局的实体:照常重建(作废槽位为 0 不与任何锁值相等)。
TEST_F(PlayerBattleSettlementTest, LockRebuildWiringWithoutExpiryRebuilds) {
    EXPECT_EQ(PlayerBattleSettlementTestAccess::DecideLockRebuild(player, 701), battle_lock::LockRebuildDecision::kRebuild);
}

// 槽位只挂在实体上:实体销毁(重登会新建实体)即随之消失,读口对无效实体返回 0。
TEST_F(PlayerBattleSettlementTest, ExpiredBattleSlotDiesWithTheEntity) {
    PlayerBattleSettlementTestAccess::ReleaseExpiredFightingFreeze(player, playerId, settlement.battle_id());
    ASSERT_EQ(PlayerBattleSettlementTestAccess::ExpiredFightingBattleId(player), settlement.battle_id());
    tlsEcs.actorRegistry.destroy(player);
    EXPECT_EQ(PlayerBattleSettlementTestAccess::ExpiredFightingBattleId(player), 0u);
    player = entt::null;  // TearDown 不再 destroy
}

// ---- 2026-10-30:FIGHTING 冻结等到终局提交宽限 + 收件箱投递余量之后才算到期 ----
//
// Battle 在 deadline 才强制平局,Match 还允许 deadline 之后 60s 内提交 COMPLETE,结算再经收件箱投递到本节点。
// 改动前 reaper 在 deadline 一过就摘冻结:资产通道的战斗闸(只看 InBattleComp)提前放开,玩家能先把本局用掉的药
// 挂托管扣走,迟到的结算只能按当时持有量夹紧 —— 可逐局刷的有界资产复制。

// 纯判据:FIGHTING = deadline + 宽限 + 余量;PREPARING 判据不变;没有期限不判到期;上溢饱和。
TEST(BattleFreezeExpiry, FightingWaitsForTerminalGraceAndInboxMarginPreparingDoesNot) {
    EXPECT_EQ(60000u, PlayerBattleSystem::kTerminalOutcomeGraceMs)
        << "须与 go/match/internal/authority/completion.go terminalOutcomeGraceMs、Java TERMINAL_OUTCOME_GRACE_MS 同值";
    EXPECT_EQ(60000u, PlayerBattleSystem::kInboxSettlementDeliveryMarginMs);
    constexpr uint64_t kDeadlineMs = 1'800'000'000'000ULL;
    constexpr uint64_t kWindowMs =
        PlayerBattleSystem::kTerminalOutcomeGraceMs + PlayerBattleSystem::kInboxSettlementDeliveryMarginMs;
    EXPECT_EQ(kDeadlineMs + kWindowMs, PlayerBattleSystem::FreezeExpiresAtMs(false, kDeadlineMs, 0));
    EXPECT_EQ(kDeadlineMs + kWindowMs, PlayerBattleSystem::FreezeExpiresAtMs(false, kDeadlineMs, kDeadlineMs - 5000))
        << "FIGHTING 不看备战期限";
    EXPECT_EQ(0u, PlayerBattleSystem::FreezeExpiresAtMs(false, 0, 0)) << "没有期限:不判到期";
    EXPECT_EQ(kDeadlineMs - 5000, PlayerBattleSystem::FreezeExpiresAtMs(true, kDeadlineMs, kDeadlineMs - 5000))
        << "PREPARING 只看备战期限,不加宽限";
    EXPECT_EQ(kDeadlineMs, PlayerBattleSystem::FreezeExpiresAtMs(true, kDeadlineMs, 0))
        << "旧版 match 不填备战期限时退回 deadline";
    EXPECT_EQ(UINT64_MAX, PlayerBattleSystem::FreezeExpiresAtMs(false, UINT64_MAX - 1, 0)) << "上溢饱和,不回绕成很早的时刻";
    static_assert(PlayerBattleSystem::FreezeExpiresAtMs(false, 1, 0) == 1 + kWindowMs, "判据是编译期可求值的纯函数");
}

// reaper 拍落在 deadline 与 deadline + 宽限 + 余量之间:FIGHTING 冻结保留(作废槽位也不记);越过之后照常作废释放。
TEST_F(PlayerBattleSettlementTest, ReaperKeepsFightingFreezeUntilTerminalGraceAndInboxMarginPass) {
    constexpr uint64_t kDeadlineMs = 1'800'000'000'000ULL;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    inBattle.set_deadline_ms(kDeadlineMs);
    const uint64_t expiresAtMs = PlayerBattleSystem::FreezeExpiresAtMs(false, kDeadlineMs, 0);
    for (const uint64_t nowMs : {kDeadlineMs + 1, kDeadlineMs + PlayerBattleSystem::kTerminalOutcomeGraceMs + 1, expiresAtMs}) {
        PlayerBattleSettlementTestAccess::ReapExpiredFreezes(nowMs);
        EXPECT_TRUE(PlayerBattleSystem::IsInBattle(player)) << "now = deadline + " << (nowMs - kDeadlineMs) << "ms";
        EXPECT_EQ(0u, PlayerBattleSettlementTestAccess::ExpiredFightingBattleId(player));
        EXPECT_TRUE(gLockReleases.empty()) << "冻结还在,锁不能先放";
    }
    PlayerBattleSettlementTestAccess::ReapExpiredFreezes(expiresAtMs + 1);
    EXPECT_FALSE(PlayerBattleSystem::IsInBattle(player));
    EXPECT_EQ(settlement.battle_id(), PlayerBattleSettlementTestAccess::ExpiredFightingBattleId(player));
    ASSERT_EQ(1u, gLockReleases.size()) << "FIGHTING 到期:条件删锁,玩家不会卡在这一局";
    EXPECT_EQ(settlement.battle_id(), gLockReleases.front().battleId);
}

// PREPARING 判据不变:备战期限一过就摘组件(没有终局可等),也不记作废槽位(锁留到 TTL 给迟到确认重建)。
TEST_F(PlayerBattleSettlementTest, ReaperStillExpiresPreparingFreezeAtPrepareDeadline) {
    constexpr uint64_t kPrepareDeadlineMs = 1'800'000'000'000ULL;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_PREPARING);
    inBattle.set_deadline_ms(kPrepareDeadlineMs + 600000);
    inBattle.set_prepare_deadline_ms(kPrepareDeadlineMs);
    PlayerBattleSettlementTestAccess::ReapExpiredFreezes(kPrepareDeadlineMs);
    EXPECT_TRUE(PlayerBattleSystem::IsInBattle(player)) << "恰好到点还不算过期(严格大于才摘)";
    PlayerBattleSettlementTestAccess::ReapExpiredFreezes(kPrepareDeadlineMs + 1);
    EXPECT_FALSE(PlayerBattleSystem::IsInBattle(player));
    EXPECT_EQ(0u, PlayerBattleSettlementTestAccess::ExpiredFightingBattleId(player));
    EXPECT_TRUE(gLockReleases.empty()) << "PREPARING 到期不删锁,留给迟到的确认按锁重建";
}

// 资产通道注入:时钟、存盘、密钥都替掉,只为在冻结窗口里打一次真实的 Debit(签名与资产通道单测同一套路)。
constexpr std::string_view kBattleAssetOpSecret = "battle-asset-op-fixture-secret-0123456789";
int64_t gAssetOpNowMs = 0;
int64_t AssetOpNowMs() { return gAssetOpNowMs; }
bool AssetOpPersist(entt::entity) { return true; }
std::string AssetOpSecret(std::string_view) { return std::string(kBattleAssetOpSecret); }
struct ScopedAssetOpFakes {
    ScopedAssetOpFakes() {
        PlayerAssetOpSystem::SetNowFnForTest(&AssetOpNowMs);
        PlayerAssetOpSystem::SetPersistFnForTest(&AssetOpPersist);
        PlayerAssetOpSystem::SetSecretLookupForTest(&AssetOpSecret);
    }
    ~ScopedAssetOpFakes() {
        PlayerAssetOpSystem::SetNowFnForTest(nullptr);
        PlayerAssetOpSystem::SetPersistFnForTest(nullptr);
        PlayerAssetOpSystem::SetSecretLookupForTest(nullptr);
    }
};
// 帮会捐献流扣金币(GUILD_DEBIT / TX_GUILD_DONATE,caller = guild)。
::AssetOpResponse GuildDebitGold(uint64_t playerId, uint64_t seq, uint64_t amount) {
    ::AssetOpRequest request;
    request.set_player_id(playerId);
    request.set_stream(ASSET_OP_STREAM_GUILD_DEBIT);
    request.set_seq(seq);
    request.set_correlation_id(77);
    request.set_tx_type(static_cast<uint32_t>(TX_GUILD_DONATE));
    request.set_stream_epoch(100);
    auto* currency = request.mutable_bundle()->add_currencies();
    currency->set_currency_type(kCurrencyGold);
    currency->set_amount(amount);
    auto* auth = request.mutable_auth();
    auth->set_caller("guild");
    auth->set_timestamp_ms(static_cast<uint64_t>(gAssetOpNowMs));
    auth->set_signature_hex(token_security::HmacSha256Hex(kBattleAssetOpSecret, AssetOpCanonical("debit", request)));
    ::AssetOpResponse response;
    PlayerAssetOpSystem::Debit(request, response);
    return response;
}

// 宽限 + 余量窗口内,资产通道扣款照旧被战斗闸挡下(RETRY + kAssetInBattle、不记账、不扣钱);
// 冻结按新判据作废释放之后,同一 seq 重投照常扣款。
TEST_F(PlayerBattleSettlementTest, AssetDebitGetsInBattleRetryUntilFightingFreezeExpires) {
    ScopedAssetOpFakes fakes;
    tlsEcs.actorRegistry.emplace<PlayerAssetOpLedgerComp>(player); // 加载时无条件挂上的资产通道账本
    ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
    constexpr uint64_t kDeadlineMs = 1'800'000'000'000ULL;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    inBattle.set_deadline_ms(kDeadlineMs);
    const uint64_t expiresAtMs = PlayerBattleSystem::FreezeExpiresAtMs(false, kDeadlineMs, 0);

    const uint64_t inWindowMs = kDeadlineMs + PlayerBattleSystem::kTerminalOutcomeGraceMs + 1;
    gAssetOpNowMs = static_cast<int64_t>(inWindowMs);
    PlayerBattleSettlementTestAccess::ReapExpiredFreezes(inWindowMs);
    ASSERT_TRUE(PlayerBattleSystem::IsInBattle(player));
    const auto blocked = GuildDebitGold(playerId, 1, 30);
    EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, blocked.outcome());
    EXPECT_EQ(static_cast<uint32_t>(kAssetInBattle), blocked.reason().id());
    EXPECT_EQ(100u, CurrencySystem::GetBalance(player, kCurrencyGold));

    gAssetOpNowMs = static_cast<int64_t>(expiresAtMs + 1);
    PlayerBattleSettlementTestAccess::ReapExpiredFreezes(expiresAtMs + 1);
    ASSERT_FALSE(PlayerBattleSystem::IsInBattle(player));
    const auto applied = GuildDebitGold(playerId, 1, 30);
    EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, applied.outcome());
    EXPECT_EQ(70u, CurrencySystem::GetBalance(player, kCurrencyGold));
}

}  // namespace

// ============================================================================
// 备战与换图在途互斥(2026-10-15;turn-based-battle-server.md §23,Java 版对应 HandOffBattleExclusionTest
// 互斥表的 RESOLVING / FREEZING 两行)
// ============================================================================
#include "engine/core/time/system/time.h"
#include "modules/scene/comp/scene_comp.h"
#include "proto/scene/scene.pb.h"
#include "services/scene/player/system/player_exit_intent.h"
#include "services/scene/player/system/player_lifecycle.h"

namespace {

PrepareBattleRequest MakePrepareRequest(uint64_t playerId, uint64_t battleId) {
    PrepareBattleRequest request;
    request.set_player_id(playerId);
    request.set_battle_id(battleId);
    request.set_battle_node_id(3);
    request.set_deadline_ms(TimeSystem::NowMillisecondsUTC() + 300000);
    return request;
}

// 本夹具没挂等级 / 技能 / 背包等加载组件:过了换图闸之后会停在组快照那一步(kServiceUnavailable),
// 同样不留冻结。用它区分"被换图闸拒绝"与"放过了换图闸"。
constexpr uint32_t kRefusedAtSnapshot = kServiceUnavailable;

// 普通 EnterScene 的应答还没回(在途槽未过期):备战回 1006、不出快照、不挂冻结,也不动换图的在途记录。
// 修复前这里会放过换图闸(本夹具停在组快照;真实玩家会挂上 InBattleComp),随后落地的同节点路由
// 把战斗中的玩家换到别的场景。路由落地(EnterScene 3.1 摘在途槽)之后备战照常往下走。
TEST_F(PlayerBattleSettlementTest, PrepareRejectedWhileSceneChangeInFlight) {
    auto& pending = tlsEcs.actorRegistry.emplace<PlayerSceneChangeInFlightComp>(player);
    pending.sceneId = 2;
    pending.sentAtMs = TimeSystem::NowMillisecondsUTC();
    pending.correlationId = 77;
    ASSERT_TRUE(PlayerLifecycleSystem::IsSceneChangeBusy(player));

    PrepareBattleResponse response;
    PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, 801), response);

    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kFeatureUnavailable));
    EXPECT_FALSE(response.has_snapshot());
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
    const auto* stillPending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
    ASSERT_NE(stillPending, nullptr) << "备战拒绝不得收掉换图的在途记录";
    EXPECT_EQ(stillPending->correlationId, 77u);

    tlsEcs.actorRegistry.remove<PlayerSceneChangeInFlightComp>(player);
    PrepareBattleResponse afterLanding;
    PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, 802), afterLanding);
    EXPECT_EQ(afterLanding.error_message().id(), kRefusedAtSnapshot);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
}

// 镜像 CreateScene 在途(自动进场的 EnterScene 还没发)同样占着换图闸:备战回 1006,镜像在途记录原样,
// 完成回调仍能按令牌认领。完成回调摘槽之后备战照常往下走。
TEST_F(PlayerBattleSettlementTest, PrepareRejectedWhileMirrorCreateInFlight) {
    auto& mirror = tlsEcs.actorRegistry.emplace<PlayerMirrorCreateInFlightComp>(player);
    mirror.token = 5;
    mirror.sentAtMs = TimeSystem::NowMillisecondsUTC();
    mirror.mirrorConfigId = 9;
    ASSERT_TRUE(PlayerLifecycleSystem::IsSceneChangeBusy(player));

    PrepareBattleResponse response;
    PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, 805), response);

    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kFeatureUnavailable));
    EXPECT_FALSE(response.has_snapshot());
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
    const auto* stillMirror = tlsEcs.actorRegistry.try_get<PlayerMirrorCreateInFlightComp>(player);
    ASSERT_NE(stillMirror, nullptr) << "备战拒绝不得收掉镜像的在途记录";
    EXPECT_EQ(stillMirror->token, 5u);

    tlsEcs.actorRegistry.remove<PlayerMirrorCreateInFlightComp>(player);
    PrepareBattleResponse afterDone;
    PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, 806), afterDone);
    EXPECT_EQ(afterDone.error_message().id(), kRefusedAtSnapshot);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
}

// 交接冻结照旧拒绝:原来单独判 PlayerFrozenComp,改为 IsSceneChangeBusy 之后这一条不能丢。
TEST_F(PlayerBattleSettlementTest, PrepareRejectedWhileHandoffFrozen) {
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);

    PrepareBattleResponse response;
    PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, 803), response);

    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kFeatureUnavailable));
    EXPECT_FALSE(response.has_snapshot());
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
}

// 正在离开本节点的角色会话还挂在快照上,不单独拦就会在马上销毁的实体上占道具、扣银两。回哪个码决定 match 怪不怪他:
// 客户端已断开是他自己不在(业务码),会话还活着是服务器在搬他(故障码)。不拦时本夹具停在组快照,回的是第三个码。
TEST_F(PlayerBattleSettlementTest, PrepareRejectedWhileLeavingThisNode) {
    tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
    auto& exitIntent = tlsEcs.actorRegistry.emplace<PlayerExitIntentComp>(player);
    const std::pair<bool, uint32_t> cases[] = {{true, kFeatureUnavailable}, {false, kEntityIsNull}};
    for (const auto& [clientDisconnected, expectedTip] : cases) {
        exitIntent.clientDisconnected = clientDisconnected;
        PrepareBattleResponse response;
        PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, 807), response);
        EXPECT_EQ(response.error_message().id(), expectedTip) << "client_disconnected=" << clientDisconnected;
        EXPECT_FALSE(response.has_snapshot());
        EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
    }
}

// 换了客户端来复用实体、认领还没有结论(实体与待入场条目并存):他正在重新登录,回故障码,谁也不怪。
// 旧客户端留下的退出与断线标志不算数:按它会回业务码,所以这条排在「正在离开」之前。
TEST_F(PlayerBattleSettlementTest, PrepareDuringAReloginClaimIsNotBlamedOnThePlayer) {
    PlayerLifecycleSystem::GetPendingEnterMap()[playerId] = PlayerEnterContext{};
    EXPECT_TRUE(PlayerLifecycleSystem::IsReuseClaimPending(playerId));
    for (const bool exitOfTheDroppedClient : {false, true}) {
        if (exitOfTheDroppedClient) {
            tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
            tlsEcs.actorRegistry.emplace<PlayerExitIntentComp>(player).clientDisconnected = true;
        }
        PrepareBattleResponse response;
        PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, 812), response);
        EXPECT_EQ(response.error_message().id(), kEntityIsNull) << "exit_of_the_dropped_client=" << exitOfTheDroppedClient;
        EXPECT_FALSE(response.has_snapshot());
        EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
    }
    PlayerLifecycleSystem::GetPendingEnterMap().erase(playerId);
}

// 在途槽过了 TTL(应答与失败通知都没来),或时钟回拨(sent_at_ms 在未来):与发送侧闸同一个判据,
// 不再挡备战 —— 丢一条应答不能把玩家长期挡在战斗之外。
TEST_F(PlayerBattleSettlementTest, PrepareNotBlockedByExpiredSceneChangeSlot) {
    tlsEcs.actorRegistry.emplace<PlayerSceneChangeInFlightComp>(player);
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    const uint64_t sentAtCases[] = {1, nowMs + 600000};
    for (const uint64_t sentAtMs : sentAtCases) {
        tlsEcs.actorRegistry.get<PlayerSceneChangeInFlightComp>(player).sentAtMs = sentAtMs;
        ASSERT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player)) << "sent_at_ms=" << sentAtMs;

        PrepareBattleResponse response;
        PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, 804), response);
        EXPECT_EQ(response.error_message().id(), kRefusedAtSnapshot) << "sent_at_ms=" << sentAtMs;
        EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player)) << "sent_at_ms=" << sentAtMs;
    }
}

// 野外灵宠栖息地(allow_pet_capture=1 且 scene_id>1)必须身处对应野外图才能备战，主城演练(scene_id=1)不受限。
TEST_F(PlayerBattleSettlementTest, PrepareWildPetHabitatRequiresMatchingWildScene) {
    DungeonTableManager::Instance().Load();
    const auto* habitat = DungeonTableManager::Instance().FindByIdSilent(202).first;
    ASSERT_NE(habitat, nullptr);
    ASSERT_EQ(habitat->allow_pet_capture(), 1u);
    ASSERT_EQ(habitat->scene_id(), 9000u);

    const SceneEntity scene = tlsEcs.sceneRegistry.create();
    auto& sceneInfo = tlsEcs.sceneRegistry.emplace<SceneInfoComp>(scene);
    sceneInfo.set_scene_config_id(1);
    tlsEcs.actorRegistry.emplace<SceneEntityComp>(player, SceneEntityComp{scene});

    // 身在主城(1)请求观海长堤栖息地(202)：必须被场景校验拒绝。
    {
        auto req = MakePrepareRequest(playerId, 807);
        req.set_battle_config_id(202);
        PrepareBattleResponse resp;
        PlayerBattleSystem::PrepareBattle(req, resp);
        EXPECT_EQ(resp.error_message().id(), static_cast<uint32_t>(kFeatureUnavailable));
        EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
    }

    // 身在主城(1)请求普通捕宠演练(4, scene_id=1)：不触发野外场景限制，放行至快照阶段。
    {
        auto req = MakePrepareRequest(playerId, 808);
        req.set_battle_config_id(4);
        PrepareBattleResponse resp;
        PlayerBattleSystem::PrepareBattle(req, resp);
        EXPECT_EQ(resp.error_message().id(), kRefusedAtSnapshot);
    }

    // 切到观海长堤(9000)请求观海长堤栖息地(202)：通过场景校验，放行至快照阶段。
    sceneInfo.set_scene_config_id(9000);
    {
        auto req = MakePrepareRequest(playerId, 809);
        req.set_battle_config_id(202);
        PrepareBattleResponse resp;
        PlayerBattleSystem::PrepareBattle(req, resp);
        EXPECT_EQ(resp.error_message().id(), kRefusedAtSnapshot);
    }

    // 灵潮珍兽潮副本表项与确定性灵潮窗口判定。时间表取自 WorldTideRule,策划改表不用改这里。
    WorldTideRuleTableManager::Instance().Load();
    const auto* tideHabitat = DungeonTableManager::Instance().FindByIdSilent(212).first;
    ASSERT_NE(tideHabitat, nullptr);
    EXPECT_EQ(tideHabitat->allow_pet_capture(), 1u);
    EXPECT_EQ(tideHabitat->scene_id(), 9000u);
    const auto* tideRule = WorldTideRuleTableManager::Instance().FindByIdSilent(1u).first;
    ASSERT_NE(tideRule, nullptr);
    const uint64_t tideInterval = tideRule->interval_seconds();
    const uint64_t tideDuration = tideRule->duration_seconds();
    const int tideSceneCount = tideRule->scene_ids_size();
    ASSERT_GT(tideSceneCount, 1);
    ASSERT_GT(tideDuration, 0u);
    for (int round = 0; round <= tideSceneCount; ++round) // 多走一轮:轮完要回到第一张图
    {
        const uint32_t tideSceneId = tideRule->scene_ids(round % tideSceneCount);
        const uint64_t startsAt = tideInterval * static_cast<uint64_t>(round);
        EXPECT_TRUE(PlayerBattleSystem::IsWorldTideActiveOnScene(startsAt, tideSceneId));
        EXPECT_TRUE(PlayerBattleSystem::IsWorldTideActiveOnScene(startsAt + tideDuration - 1, tideSceneId));
        EXPECT_FALSE(PlayerBattleSystem::IsWorldTideActiveOnScene(startsAt + tideDuration, tideSceneId));
        EXPECT_FALSE(PlayerBattleSystem::IsWorldTideActiveOnScene(startsAt, tideRule->scene_ids((round + 1) % tideSceneCount)));
    }
    EXPECT_FALSE(PlayerBattleSystem::IsWorldTideActiveOnScene(0u, 0u));

    tlsEcs.actorRegistry.remove<SceneEntityComp>(player);
    tlsEcs.sceneRegistry.destroy(scene);
}

// 切磋一律满血满蓝入场,不看带没带自定义规则(wuxing-gameplay-expansions-v1.md 模块 C):场外 0 血也不拦。其余对人局 0 血照旧拒绝。
// 修复前只认自定义规则:不带规则的切磋按场外血蓝和道具入场。
TEST_F(PlayerBattleSettlementTest, PrepareChallengeIgnoresFieldVitalsWithOrWithoutCustomRules) {
    tlsEcs.actorRegistry.get<BaseAttributesComp>(player).set_health(0);
    const auto prepare = [&](match::MatchMode mode, bool customRules) {
        auto request = MakePrepareRequest(playerId, 813);
        request.set_match_mode(mode);
        if (customRules) request.mutable_custom_duel_rules();
        PrepareBattleResponse response;
        PlayerBattleSystem::PrepareBattle(request, response);
        return response.error_message().id();
    };
    EXPECT_EQ(prepare(match::MATCH_MODE_PVP_CHALLENGE, false), kRefusedAtSnapshot);
    EXPECT_EQ(prepare(match::MATCH_MODE_PVP_CHALLENGE, true), kRefusedAtSnapshot);
    EXPECT_EQ(prepare(match::MATCH_MODE_1V1, false), static_cast<uint32_t>(kFeatureUnavailable));
}

// 首领试炼与切磋满血满蓝入场,战后也不动场外血蓝与宝宝(boss-trial-planning-ui.md §6.1);掉落与击杀任务照常。
// 修复前局内终值照写回来:残血的人打一场就满血出来,阵亡还白送一次回满。
TEST_F(PlayerBattleSettlementTest, BossTrialAndChallengeLeaveFieldVitalsAlone) {
    PetTableManager::Instance().Load();
    AttributePoolTableManager::Instance().Load();
    ASSERT_GT(PetTableManager::Instance().FindAll().data_size(), 0);
    auto& pets = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
    auto* pet = pets.add_pets();
    pet->set_pet_id(911);
    pet->set_pet_table_id(PetTableManager::Instance().FindAll().data(0).id());
    pet->set_health(17);
    const auto petsBefore = pets.SerializeAsString();
    auto& vitals = tlsEcs.actorRegistry.get<BaseAttributesComp>(player);
    vitals.set_health(37);
    vitals.set_mana(9);
    settlement.add_pets()->set_pet_id(911); // 局内阵亡
    settlement.set_health(0);
    settlement.set_mana(0);
    settlement.set_is_dead(true);

    const std::pair<uint32_t, uint32_t> modeAndTrialKind[] = {
        {match::MATCH_MODE_UNSPECIFIED, turnbattle::kBossTrialKindBreakRejuv},
        {match::MATCH_MODE_UNSPECIFIED, turnbattle::kBossTrialKindBreakDualGuard},
        {match::MATCH_MODE_UNSPECIFIED, turnbattle::kBossTrialKindGuardianRescue},
        {match::MATCH_MODE_PVP_CHALLENGE, 0u},
    };
    uint64_t battles = 0;
    for (const auto& [mode, trialKind] : modeAndTrialKind) {
        settlement.set_battle_id(settlement.battle_id() + 1);
        settlement.set_match_mode(mode);
        settlement.set_boss_trial_kind(trialKind);
        ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
        ++battles;
        EXPECT_EQ(37u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health()) << mode << "/" << trialKind;
        EXPECT_EQ(9u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).mana()) << mode << "/" << trialKind;
        EXPECT_EQ(petsBefore, tlsEcs.actorRegistry.get<PlayerPetComp>(player).SerializeAsString()) << mode << "/" << trialKind;
        EXPECT_EQ(12u * battles, CurrencySystem::GetBalance(player, kCurrencyGold)) << "收益照常入账";
        EXPECT_EQ(2u * battles, KillProgress()) << "击杀任务照常推进";
    }

    // 对照:普通对局照旧写回,阵亡按基础复活回满。
    settlement.set_battle_id(settlement.battle_id() + 1);
    settlement.set_match_mode(match::MATCH_MODE_UNSPECIFIED);
    settlement.set_boss_trial_kind(0);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_NE(petsBefore, tlsEcs.actorRegistry.get<PlayerPetComp>(player).SerializeAsString());
}

// 归元城原创 NPC 玩法（演武试招木桩=9、回合残局=10、人物奇谈=11）：
//   1) 必须身处归元城(scene_id=1)才可备战；
//   2) 演武木桩禁止挂免费预设，残局与奇谈允许可选免费预设；
//   3) 结算严格隔离：零装备材料、零战斗经验银两、零赛季印与游历手记点数。
TEST_F(PlayerBattleSettlementTest, GuiyuanNpcEncountersCheckScenePresetAndZeroRewards) {
    DungeonTableManager::Instance().Load();
    const auto* dummy = DungeonTableManager::Instance().FindByIdSilent(301).first;
    const auto* puzzle = DungeonTableManager::Instance().FindByIdSilent(311).first;
    const auto* tale = DungeonTableManager::Instance().FindByIdSilent(321).first;
    ASSERT_NE(dummy, nullptr);
    ASSERT_NE(puzzle, nullptr);
    ASSERT_NE(tale, nullptr);
    EXPECT_EQ(dummy->boss_trial_kind(), 9u);
    EXPECT_EQ(puzzle->boss_trial_kind(), 10u);
    EXPECT_EQ(tale->boss_trial_kind(), 11u);
    EXPECT_EQ(dummy->scene_id(), 1u);

    const SceneEntity scene = tlsEcs.sceneRegistry.create();
    auto& sceneInfo = tlsEcs.sceneRegistry.emplace<SceneInfoComp>(scene);
    sceneInfo.set_scene_config_id(2); // 身在野外八景岛
    tlsEcs.actorRegistry.emplace<SceneEntityComp>(player, SceneEntityComp{scene});

    // 野外不可开归元城演武木桩/残局/奇谈
    for (uint32_t cfgId : {301u, 311u, 321u}) {
        auto req = MakePrepareRequest(playerId, 900 + cfgId);
        req.set_battle_config_id(cfgId);
        PrepareBattleResponse resp;
        PlayerBattleSystem::PrepareBattle(req, resp);
        EXPECT_EQ(resp.error_message().id(), static_cast<uint32_t>(kFeatureUnavailable));
    }

    // 回到归元城(1)：演武木桩禁用免费预设，本人真实养成放行
    sceneInfo.set_scene_config_id(1);
    {
        auto req = MakePrepareRequest(playerId, 1301);
        req.set_battle_config_id(301);
        req.mutable_ranked_context()->set_use_free_preset(true);
        PrepareBattleResponse resp;
        PlayerBattleSystem::PrepareBattle(req, resp);
        EXPECT_EQ(resp.error_message().id(), static_cast<uint32_t>(kFeatureUnavailable));
    }
    {
        auto req = MakePrepareRequest(playerId, 1302);
        req.set_battle_config_id(301);
        PrepareBattleResponse resp;
        PlayerBattleSystem::PrepareBattle(req, resp);
        EXPECT_EQ(resp.error_message().id(), kRefusedAtSnapshot);
    }
    // 残局与奇谈允许可选免费预设
    for (uint32_t cfgId : {311u, 321u}) {
        auto req = MakePrepareRequest(playerId, 1400 + cfgId);
        req.set_battle_config_id(cfgId);
        req.mutable_ranked_context()->set_use_free_preset(true);
        PrepareBattleResponse resp;
        PlayerBattleSystem::PrepareBattle(req, resp);
        EXPECT_EQ(resp.error_message().id(), kRefusedAtSnapshot);
    }

    // 结算防刷验证：kind=9/10/11 全部零材料/零赛季/零游历/零经验银两
    for (uint32_t kind : {9u, 10u, 11u}) {
        BattleSettlementData s = settlement;
        s.set_match_mode(match::MATCH_MODE_PVE_SOLO);
        s.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
        s.set_player_team_index(0);
        s.set_total_rounds(4);
        s.set_boss_trial_kind(kind);
        EXPECT_FALSE(PlayerEquipmentMaterialRewardSystem::IsEligibleBattle(s));
        EXPECT_FALSE(PlayerSeasonSystem::IsEligibleBattle(s));
        EXPECT_FALSE(PlayerTravelPassSystem::IsEligibleBattle(s));
        uint32_t lookupMode = 0, diff = 0, tier = 0;
        EXPECT_FALSE(battleprogression::ResolveBattleLookupKey(s, lookupMode, diff, tier));
    }

    tlsEcs.actorRegistry.remove<SceneEntityComp>(player);
    tlsEcs.sceneRegistry.destroy(scene);
}

// ---------------------------------------------------------------------------
// 战斗锁写入可靠性(turn-battle-gap-closure.md §10):写锁与 ctx 一条 Lua、续期只延长、没问到有界重试、
// 已 FIGHTING 的重复确认顺带续期、重建复核只有首发回 0 才撤销。
// 单测没有 Redis:每一次发送都「没问到」。经 ScopedLockRetryCapture 收下重试、手动触发才能驱动重试链;
// 观察点(ScopedLockScriptRecorder)记录每一次真正准备发出的锁脚本。脚本本身的语义由 BattleLockContract.* 盯。
// 固定的未来时刻(2100-01-01 UTC):TTL 按发送时刻的墙钟算,用发送前后两次取时夹住,不依赖真实时间的取值。
// ---------------------------------------------------------------------------

constexpr uint64_t kFarFutureMs = 4102444800000ull;

// 写锁的每一次发送都按组件现状取值;重发前门禁:实体上的冻结已不是这一局(取消 / 结算 / 判废之后)就不再写,
// 否则会复活一把已删的锁,或者覆盖下一局的锁。
// 修复前:PrepareBattle 发两条 SET,没问到只打日志,锁缺失到战斗结束;玩家这时完整重登就重建不出冻结。
TEST_F(PlayerBattleSettlementTest, BattleLockWriteFollowsComponentAndStopsOnceFreezeIsNoLongerThisBattle) {
    ScopedLockScriptRecorder recorder;
    ScopedLockRetryCapture retries;
    const uint64_t battleId = settlement.battle_id();
    const uint64_t prepareDeadlineMs = kFarFutureMs;
    const uint64_t deadlineMs = kFarFutureMs + 300000;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(battleId);
    inBattle.set_battle_node_id(3);
    inBattle.set_state(IN_BATTLE_STATE_PREPARING);
    inBattle.set_deadline_ms(deadlineMs);
    inBattle.set_prepare_deadline_ms(prepareDeadlineMs);

    // 首发:一次 write_lock,TTL 按备战期限算,ctx 是组件此刻的序列化(含只有备战时知道的 battle_node_id);没问到排一次重试。
    const uint64_t sentNotBeforeMs = TimeSystem::NowMillisecondsUTC();
    const uint64_t ttlSec = PlayerBattleSettlementTestAccess::WriteBattleLock(playerId, battleId);
    const uint64_t sentNotAfterMs = TimeSystem::NowMillisecondsUTC();
    ASSERT_EQ(gLockScriptCalls.size(), 1u);
    const LockScriptCall first = gLockScriptCalls.front();
    EXPECT_EQ(first.op, "write_lock");
    EXPECT_EQ(first.playerId, playerId);
    EXPECT_EQ(first.battleId, battleId);
    EXPECT_EQ(first.ttlSec, ttlSec);
    EXPECT_GE(ttlSec, (prepareDeadlineMs - sentNotAfterMs) / 1000 + PlayerBattleSystem::kLockExtraTtlSec);
    EXPECT_LE(ttlSec, (prepareDeadlineMs - sentNotBeforeMs) / 1000 + PlayerBattleSystem::kLockExtraTtlSec);
    EXPECT_EQ(first.ctxPayload, inBattle.SerializeAsString());
    ASSERT_EQ(gCapturedLockRetries.size(), 1u);

    // 重发之前确认已到达:写的就是 FIGHTING 与按冻结到期时刻算的 TTL,不会把锁写回备战短期限。
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    ASSERT_TRUE(FireNextLockRetry());
    ASSERT_EQ(gLockScriptCalls.size(), 2u);
    EXPECT_EQ(gLockScriptCalls.back().op, "write_lock");
    EXPECT_EQ(gLockScriptCalls.back().ctxPayload, inBattle.SerializeAsString());
    EXPECT_GT(gLockScriptCalls.back().ttlSec, first.ttlSec);
    ASSERT_EQ(gCapturedLockRetries.size(), 1u);

    // 实体上已是别的局的冻结:不写,链到此为止。
    inBattle.set_battle_id(battleId + 1);
    ASSERT_TRUE(FireNextLockRetry());
    EXPECT_EQ(gLockScriptCalls.size(), 2u);
    EXPECT_TRUE(gCapturedLockRetries.empty());

    // 没有冻结:什么都不发,返回 0。
    tlsEcs.actorRegistry.remove<InBattleComp>(player);
    EXPECT_EQ(PlayerBattleSettlementTestAccess::WriteBattleLock(playerId, battleId), 0u);
    EXPECT_EQ(gLockScriptCalls.size(), 2u);
    EXPECT_TRUE(gCapturedLockRetries.empty());
}

// 实体已不在本节点(玩家下线):写锁重试放弃,不替一个已经不在的冻结写锁。
TEST_F(PlayerBattleSettlementTest, BattleLockWriteRetryStopsWhenPlayerLeftThisNode) {
    ScopedLockScriptRecorder recorder;
    ScopedLockRetryCapture retries;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_PREPARING);
    inBattle.set_deadline_ms(kFarFutureMs);
    PlayerBattleSettlementTestAccess::WriteBattleLock(playerId, settlement.battle_id());
    ASSERT_EQ(LockScriptCount("write_lock"), 1u);

    tlsEcs.playerList.erase(playerId);
    ASSERT_TRUE(FireNextLockRetry());
    EXPECT_EQ(LockScriptCount("write_lock"), 1u);
    EXPECT_TRUE(gCapturedLockRetries.empty());
    RegisterPlayer();
}

// 重试链有界:次数用尽就放弃(metric=battle_lock_write_gave_up),不再排。
TEST_F(PlayerBattleSettlementTest, BattleLockWriteRetryChainStopsAtMaxAttempts) {
    ScopedLockScriptRecorder recorder;
    ScopedLockRetryCapture retries;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_PREPARING);
    inBattle.set_deadline_ms(kFarFutureMs);

    PlayerBattleSettlementTestAccess::WriteBattleLock(playerId, settlement.battle_id());
    while (FireNextLockRetry()) {
    }
    EXPECT_EQ(LockScriptCount("write_lock"), size_t{battle_lock::kLockWriteMaxAttempts});
}

// 首次确认:PREPARING -> FIGHTING,续期按事件期限的冻结最晚到期时刻(含续冻上限,FreezeHoldDeadlineMs,2026-11-06)
// 算 TTL,ctx 落 FIGHTING 供登录重建。
TEST_F(PlayerBattleSettlementTest, FirstConfirmUpgradesToFightingAndRenewsFromFreezeExpiry) {
    ScopedLockScriptRecorder recorder;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_PREPARING);
    inBattle.set_deadline_ms(kFarFutureMs);
    inBattle.set_prepare_deadline_ms(kFarFutureMs - 200000);
    BattleConfirmedEvent event;
    event.set_player_id(playerId);
    event.set_battle_id(settlement.battle_id());
    event.set_deadline_ms(kFarFutureMs + 50000);

    const uint64_t sentNotBeforeMs = TimeSystem::NowMillisecondsUTC();
    PlayerBattleSystem::ConfirmBattle(event);
    const uint64_t sentNotAfterMs = TimeSystem::NowMillisecondsUTC();

    const auto& current = tlsEcs.actorRegistry.get<InBattleComp>(player);
    EXPECT_EQ(current.state(), IN_BATTLE_STATE_FIGHTING);
    EXPECT_EQ(current.deadline_ms(), event.deadline_ms());
    ASSERT_EQ(gLockScriptCalls.size(), 1u);
    const LockScriptCall renewal = gLockScriptCalls.front();
    EXPECT_EQ(renewal.op, "renew_lock");
    EXPECT_EQ(renewal.ctxPayload, current.SerializeAsString());
    const uint64_t lockUntilMs = PlayerBattleSystem::FreezeHoldDeadlineMs(event.deadline_ms());
    EXPECT_GE(renewal.ttlSec, (lockUntilMs - sentNotAfterMs) / 1000 + PlayerBattleSystem::kLockExtraTtlSec);
    EXPECT_LE(renewal.ttlSec, (lockUntilMs - sentNotBeforeMs) / 1000 + PlayerBattleSystem::kLockExtraTtlSec);
}

// 已 FIGHTING 的重复确认(Kafka 重投 / battle 开局后 180 秒内每 10 秒的周期补发):不再升级、不改期限
// (期限以首次确认写进组件的为准,不信重投事件),但顺带发一次条件续期,补上首次续期的丢失。
// 修复前:已 FIGHTING 直接返回,一条续期都不发 —— 首次续期没落地时锁在「备战期限 + 60 秒」就过期,而战斗时限默认 300 秒。
// 脚本「锁值匹配才动、只延长」本身由 BattleLockContract.RenewalOnlyExtendsKeepsCtxInStepAndNeverCreates 在真实 Redis 上盯住。
TEST_F(PlayerBattleSettlementTest, RepeatedConfirmRenewsLockOnceFromComponentStateWithoutChangingIt) {
    ScopedLockScriptRecorder recorder;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    const uint64_t deadlineMs = kFarFutureMs;
    inBattle.set_deadline_ms(deadlineMs);
    BattleConfirmedEvent event;
    event.set_player_id(playerId);
    event.set_battle_id(settlement.battle_id());
    event.set_deadline_ms(deadlineMs + 50000);  // 重投事件带的期限不同:按它算 TTL 会多出 50 秒

    const uint64_t sentNotBeforeMs = TimeSystem::NowMillisecondsUTC();
    PlayerBattleSystem::ConfirmBattle(event);
    const uint64_t sentNotAfterMs = TimeSystem::NowMillisecondsUTC();

    const auto* current = tlsEcs.actorRegistry.try_get<InBattleComp>(player);
    ASSERT_NE(current, nullptr);
    EXPECT_EQ(current->state(), IN_BATTLE_STATE_FIGHTING);
    EXPECT_EQ(current->deadline_ms(), deadlineMs);

    ASSERT_EQ(gLockScriptCalls.size(), 1u);
    const LockScriptCall renewal = gLockScriptCalls.front();
    EXPECT_EQ(renewal.op, "renew_lock");
    EXPECT_EQ(renewal.playerId, playerId);
    EXPECT_EQ(renewal.battleId, settlement.battle_id());
    // TTL = (组件期限的冻结最晚到期时刻 - 发送时刻) / 1000 + kLockExtraTtlSec(最晚到期含续冻上限,FreezeHoldDeadlineMs)。
    const uint64_t lockUntilMs = PlayerBattleSystem::FreezeHoldDeadlineMs(deadlineMs);
    EXPECT_GE(renewal.ttlSec, (lockUntilMs - sentNotAfterMs) / 1000 + PlayerBattleSystem::kLockExtraTtlSec);
    EXPECT_LE(renewal.ttlSec, (lockUntilMs - sentNotBeforeMs) / 1000 + PlayerBattleSystem::kLockExtraTtlSec);
    // ctx 就是组件此刻的序列化:解回来是这一局的 FIGHTING 与组件期限。
    EXPECT_EQ(renewal.ctxPayload, current->SerializeAsString());

    // 下一条周期补发:再发一次(单测线程没有在途的重试链,去重不挡首发)。
    PlayerBattleSystem::ConfirmBattle(event);
    EXPECT_EQ(LockScriptCount("renew_lock"), 2u);

    // 别的局的迟到确认:玩家已在这一局里,不动组件,也不发任何锁脚本。
    BattleConfirmedEvent stale = event;
    stale.set_battle_id(settlement.battle_id() + 1);
    gLockScriptCalls.clear();
    PlayerBattleSystem::ConfirmBattle(stale);
    EXPECT_TRUE(gLockScriptCalls.empty());
    EXPECT_EQ(tlsEcs.actorRegistry.get<InBattleComp>(player).battle_id(), settlement.battle_id());
}

// 同一局的续期,在途链还没走到终态时,周期补发的首发让给它(什么都不发);在途链每次重发都按组件现状重算
// TTL 与 ctx;门禁放弃(这一局在实体上已不是 FIGHTING)是终态,摘掉登记之后下一次首发照常发出。
// 摘漏了的话,最后一段的首发会被永远挡住,续期再也发不出去。
TEST_F(PlayerBattleSettlementTest, RenewChainYieldsToInFlightChainAndReleasesOnGateAbandon) {
    ScopedLockScriptRecorder recorder;
    ScopedLockRetryCapture retries;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    const uint64_t deadlineMs = kFarFutureMs;
    inBattle.set_deadline_ms(deadlineMs);
    BattleConfirmedEvent event;
    event.set_player_id(playerId);
    event.set_battle_id(settlement.battle_id());
    event.set_deadline_ms(deadlineMs);

    // 首发:发一次续期,没问到 → 排上一次重试,登记在途。
    PlayerBattleSystem::ConfirmBattle(event);
    ASSERT_EQ(LockScriptCount("renew_lock"), 1u);
    ASSERT_EQ(gCapturedLockRetries.size(), 1u);

    // 下一条周期补发:同键已有在途链 → 让路,不发、不再排重试。
    PlayerBattleSystem::ConfirmBattle(event);
    EXPECT_EQ(LockScriptCount("renew_lock"), 1u);
    EXPECT_EQ(gCapturedLockRetries.size(), 1u);

    // 在途链的重发按组件现状重算:把组件期限提前 100 秒,重发的 TTL 随之变短,ctx 是组件此刻的序列化。
    const uint64_t earlierDeadlineMs = deadlineMs - 100000;
    tlsEcs.actorRegistry.get<InBattleComp>(player).set_deadline_ms(earlierDeadlineMs);
    ASSERT_TRUE(FireNextLockRetry());
    ASSERT_EQ(LockScriptCount("renew_lock"), 2u);
    const LockScriptCall resend = gLockScriptCalls.back();
    EXPECT_EQ(resend.op, "renew_lock");
    EXPECT_LT(resend.ttlSec, gLockScriptCalls.front().ttlSec);
    EXPECT_EQ(resend.ctxPayload, tlsEcs.actorRegistry.get<InBattleComp>(player).SerializeAsString());
    ASSERT_EQ(gCapturedLockRetries.size(), 1u);  // 又没问到,排下一次

    // 门禁放弃:组件被摘(结算 / 判废已在本节点收尾),下一次重发什么都不发,链到此为止。
    tlsEcs.actorRegistry.remove<InBattleComp>(player);
    ASSERT_TRUE(FireNextLockRetry());
    EXPECT_EQ(LockScriptCount("renew_lock"), 2u);
    EXPECT_TRUE(gCapturedLockRetries.empty());

    // 登记已摘:这一局重新处于 FIGHTING 时,下一条周期补发的首发照常发出。
    auto& again = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    again.set_battle_id(settlement.battle_id());
    again.set_state(IN_BATTLE_STATE_FIGHTING);
    again.set_deadline_ms(deadlineMs);
    PlayerBattleSystem::ConfirmBattle(event);
    EXPECT_EQ(LockScriptCount("renew_lock"), 3u);
    // 剩下的这条链由 ScopedLockRetryCapture 析构时跑到次数用尽,不残留登记。
}

// 次数用尽也是终态:摘掉登记,下一条周期补发重新起链。摘漏了,Redis 恢复之后这一局的续期再也发不出去。
TEST_F(PlayerBattleSettlementTest, RenewChainReleasesAfterRetriesAreExhausted) {
    ScopedLockScriptRecorder recorder;
    ScopedLockRetryCapture retries;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    inBattle.set_deadline_ms(kFarFutureMs);
    BattleConfirmedEvent event;
    event.set_player_id(playerId);
    event.set_battle_id(settlement.battle_id());
    event.set_deadline_ms(kFarFutureMs);

    PlayerBattleSystem::ConfirmBattle(event);
    while (FireNextLockRetry()) {
    }
    EXPECT_EQ(LockScriptCount("renew_lock"), size_t{battle_lock::kLockWriteMaxAttempts});

    PlayerBattleSystem::ConfirmBattle(event);
    EXPECT_EQ(LockScriptCount("renew_lock"), size_t{battle_lock::kLockWriteMaxAttempts} + 1);
}

// 重建复核只有「首发拿到 0」才撤销重建 —— 那说明锁在「读锁」与「复核」之间被结算 / 取消删掉。
// 重试拿到的 0 可能只是锁按 TTL 自然过期(重试与读锁隔着数秒到数十秒),撤销会把仍在打的玩家解冻,所以保留冻结。
TEST_F(PlayerBattleSettlementTest, RebuildRecheckRevertsOnlyOnFirstAttemptZero) {
    using battle_lock::ReplyShape;
    const uint64_t battleId = settlement.battle_id();
    const auto freeze = [this](uint64_t id) {
        auto& inBattle = tlsEcs.actorRegistry.emplace_or_replace<InBattleComp>(player);
        inBattle.set_battle_id(id);
        inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    };

    // 重试拿到 0:保留。
    freeze(battleId);
    PlayerBattleSettlementTestAccess::RebuiltFreezeRecheckReply(playerId, battleId, 2, ReplyShape::kInteger, 0);
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));

    // 首发拿到 1(锁仍是这一局):重建成立,保留。
    PlayerBattleSettlementTestAccess::RebuiltFreezeRecheckReply(playerId, battleId, 1, ReplyShape::kInteger, 1);
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));

    // 没问到不是结论:保留(重试由发送方排)。
    PlayerBattleSettlementTestAccess::RebuiltFreezeRecheckReply(playerId, battleId, 1, ReplyShape::kNoReply, 0);
    PlayerBattleSettlementTestAccess::RebuiltFreezeRecheckReply(playerId, battleId, 1, ReplyShape::kError, 0);
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));

    // 实体上已是别的局的冻结:首发拿到 0 也不碰它。
    freeze(battleId + 1);
    PlayerBattleSettlementTestAccess::RebuiltFreezeRecheckReply(playerId, battleId, 1, ReplyShape::kInteger, 0);
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));
    EXPECT_EQ(tlsEcs.actorRegistry.get<InBattleComp>(player).battle_id(), battleId + 1);

    // 首发拿到 0 且组件仍是这一局:撤销。
    freeze(battleId);
    PlayerBattleSettlementTestAccess::RebuiltFreezeRecheckReply(playerId, battleId, 1, ReplyShape::kInteger, 0);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player));

    // 实体不在本节点(登记表里没有):什么都不做,也不崩。
    tlsEcs.playerList.erase(playerId);
    PlayerBattleSettlementTestAccess::RebuiltFreezeRecheckReply(playerId, battleId, 1, ReplyShape::kInteger, 0);
    RegisterPlayer();
}

// ---------------------------------------------------------------------------
// 战斗锁脚本契约(battle_lock_rules.h)。脚本文本契约不需要 Redis;真实 Redis 用例由 MMORPG_TEST_REDIS_ADDR 门控,
// 直接执行生产脚本,KEYS / ARGV 顺序与 player_battle.cpp 的 EVAL 一一对应,改脚本键位时这里先红。
// ---------------------------------------------------------------------------

struct RedisReplyDeleter {
    void operator()(redisReply* reply) const { freeReplyObject(reply); }
};

// 键按生产格式拼,所以在 Redis Cluster 上也同 slot。player_id 取 ≥ 2^63 的合成值:真实 player_id 在 63 位以内,
// 碰不到开发 Redis 里的真实键;每个夹具一个 nonce,重复运行互不干扰。析构时删掉本夹具碰过的两把键。
struct BattleLockRedisFixture {
    using Reply = std::unique_ptr<redisReply, RedisReplyDeleter>;
    std::unique_ptr<redisContext, decltype(&redisFree)> context{nullptr, &redisFree};
    uint64_t playerId = 0;
    std::string lockKey;
    std::string ctxKey;

    BattleLockRedisFixture() {
        const auto nonce = static_cast<uint64_t>(std::chrono::steady_clock::now().time_since_epoch().count());
        playerId = (uint64_t{1} << 63) + nonce % (uint64_t{1} << 62);
        lockKey = KeyOf(battle_lock::kBattleLockKeyFmt);
        ctxKey = KeyOf(battle_lock::kBattleCtxKeyFmt);
    }
    ~BattleLockRedisFixture() {
        if (context == nullptr || context->err != 0) return;
        (void)Run({"DEL", lockKey, ctxKey});
    }
    std::string KeyOf(const char* perPlayerFmt) const {
        char key[128];
        std::snprintf(key, sizeof(key), perPlayerFmt, static_cast<unsigned long long>(playerId));
        return key;
    }
    // endpoint = "host:port"(MMORPG_TEST_REDIS_ADDR)。
    void Connect(const std::string& endpoint) {
        const auto colon = endpoint.rfind(':');
        ASSERT_NE(std::string::npos, colon);
        ASSERT_GT(colon, 0u);
        char* tail = nullptr;
        const long port = std::strtol(endpoint.c_str() + colon + 1, &tail, 10);
        ASSERT_NE(nullptr, tail);
        ASSERT_EQ('\0', *tail);
        ASSERT_GT(port, 0);
        ASSERT_LE(port, 65535);
        const timeval timeout{1, 0};
        context.reset(redisConnectWithTimeout(endpoint.substr(0, colon).c_str(), static_cast<int>(port), timeout));
        ASSERT_NE(nullptr, context);
        ASSERT_EQ(0, context->err);
        ASSERT_EQ(REDIS_OK, redisSetTimeout(context.get(), timeout));
    }
    Reply Run(const std::vector<std::string>& command) {
        std::vector<const char*> arguments;
        std::vector<std::size_t> lengths;
        for (const auto& argument : command) {
            arguments.push_back(argument.data());
            lengths.push_back(argument.size());
        }
        return Reply(static_cast<redisReply*>(redisCommandArgv(context.get(),
            static_cast<int>(arguments.size()), arguments.data(), lengths.data())));
    }
    // EVAL 参数顺序与 player_battle.cpp 一致:KEYS = 锁、ctx;ARGV = battle_id、TTL 秒、ctx 序列化。
    Reply RunLockScript(const char* script, const std::string& battle, const std::string& ttlSec, const std::string& ctx) {
        return Run({"EVAL", script, "2", lockKey, ctxKey, battle, ttlSec, ctx});
    }
    long long TtlOf(const std::string& key) {
        const auto reply = Run({"TTL", key});
        return (reply != nullptr && reply->type == REDIS_REPLY_INTEGER) ? reply->integer : -3;
    }
};

void ExpectInteger(const BattleLockRedisFixture::Reply& reply, long long expected) {
    ASSERT_NE(nullptr, reply);
    ASSERT_EQ(REDIS_REPLY_INTEGER, reply->type);
    EXPECT_EQ(expected, reply->integer);
}

void ExpectString(const BattleLockRedisFixture::Reply& reply, const std::string& expected) {
    ASSERT_NE(nullptr, reply);
    ASSERT_EQ(REDIS_REPLY_STRING, reply->type);
    EXPECT_EQ(expected, std::string(reply->str, reply->len));
}

void ExpectStatusOk(const BattleLockRedisFixture::Reply& reply) {
    ASSERT_NE(nullptr, reply);
    ASSERT_EQ(REDIS_REPLY_STATUS, reply->type);
}

// 续期脚本绝不写锁的值:锁值不符先返回 0,之后才动 ctx 与 TTL。补写锁会让一条迟到的确认复活被取消 / 结算 / 判废删掉的锁。
TEST(BattleLockContract, RenewalNeverWritesTheLockValue) {
    const std::string script = battle_lock::kRenewBattleLockIfMatchScript;
    EXPECT_EQ(script.find("redis.call('SET', KEYS[1]"), std::string::npos);
    const auto guard = script.find("if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end");
    ASSERT_NE(guard, std::string::npos);
    const auto ctxWrite = script.find("redis.call('SET', KEYS[2], ARGV[3], 'EX', ttl)");
    const auto lockExpire = script.find("redis.call('EXPIRE', KEYS[1], ttl)");
    ASSERT_NE(ctxWrite, std::string::npos);
    ASSERT_NE(lockExpire, std::string::npos);
    EXPECT_LT(guard, ctxWrite);
    EXPECT_LT(guard, lockExpire);
}

// 写锁脚本:锁与 ctx 在同一条脚本里、用同一个 TTL 参数,两键要么都写、要么都没写。
TEST(BattleLockContract, WriteSetsLockAndCtxWithTheSameTtl) {
    const std::string script = battle_lock::kWriteBattleLockScript;
    EXPECT_NE(script.find("redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])"), std::string::npos);
    EXPECT_NE(script.find("redis.call('SET', KEYS[2], ARGV[3], 'EX', ARGV[2])"), std::string::npos);
}

// 只延长、不缩短;ctx 与锁同 TTL;锁属于别的局两键都不动;锁不在回 0 且不补写。
TEST(BattleLockContract, RenewalOnlyExtendsKeepsCtxInStepAndNeverCreates) {
    const char* address = std::getenv("MMORPG_TEST_REDIS_ADDR");
    if (address == nullptr || *address == '\0')
        GTEST_SKIP() << "未设置 MMORPG_TEST_REDIS_ADDR，跳过真实 Redis 战斗锁续期契约";
    BattleLockRedisFixture redis;
    ASSERT_NO_FATAL_FAILURE(redis.Connect(address));
    const char* renew = battle_lock::kRenewBattleLockIfMatchScript;

    // 锁 870 还剩 500 秒;一条重复确认只要 100 秒:不缩短。
    ASSERT_NO_FATAL_FAILURE(ExpectStatusOk(redis.Run({"SET", redis.lockKey, "870", "EX", "500"})));
    ASSERT_NO_FATAL_FAILURE(ExpectInteger(redis.RunLockScript(renew, "870", "100", "ctx-a"), 1));
    const long long keptTtl = redis.TtlOf(redis.lockKey);
    EXPECT_GT(keptTtl, 400);
    EXPECT_LE(keptTtl, 500);
    EXPECT_LE(std::llabs(keptTtl - redis.TtlOf(redis.ctxKey)), 1);
    ASSERT_NO_FATAL_FAILURE(ExpectString(redis.Run({"GET", redis.ctxKey}), "ctx-a"));

    // 要 900 秒:延长,ctx 跟着改写与延长。
    ASSERT_NO_FATAL_FAILURE(ExpectInteger(redis.RunLockScript(renew, "870", "900", "ctx-b"), 1));
    EXPECT_GT(redis.TtlOf(redis.lockKey), 800);
    EXPECT_GT(redis.TtlOf(redis.ctxKey), 800);
    ASSERT_NO_FATAL_FAILURE(ExpectString(redis.Run({"GET", redis.ctxKey}), "ctx-b"));

    // 锁属于别的局:回 0,锁与 ctx 原样。
    ASSERT_NO_FATAL_FAILURE(ExpectInteger(redis.RunLockScript(renew, "871", "900", "ctx-c"), 0));
    ASSERT_NO_FATAL_FAILURE(ExpectString(redis.Run({"GET", redis.lockKey}), "870"));
    ASSERT_NO_FATAL_FAILURE(ExpectString(redis.Run({"GET", redis.ctxKey}), "ctx-b"));

    // 锁不在(已被取消 / 结算 / 判废删掉):回 0,不补写。
    ASSERT_NO_FATAL_FAILURE(ExpectInteger(redis.Run({"DEL", redis.lockKey, redis.ctxKey}), 2));
    ASSERT_NO_FATAL_FAILURE(ExpectInteger(redis.RunLockScript(renew, "870", "900", "ctx-d"), 0));
    ASSERT_NO_FATAL_FAILURE(ExpectInteger(redis.Run({"EXISTS", redis.lockKey}), 0));
    ASSERT_NO_FATAL_FAILURE(ExpectInteger(redis.Run({"EXISTS", redis.ctxKey}), 0));
}

// 写锁:两键同值同 TTL;没问到之后的重发(同值)幂等。
TEST(BattleLockContract, WriteLandsLockAndCtxTogetherAndResendIsIdempotent) {
    const char* address = std::getenv("MMORPG_TEST_REDIS_ADDR");
    if (address == nullptr || *address == '\0')
        GTEST_SKIP() << "未设置 MMORPG_TEST_REDIS_ADDR，跳过真实 Redis 战斗锁写入契约";
    BattleLockRedisFixture redis;
    ASSERT_NO_FATAL_FAILURE(redis.Connect(address));
    const char* write = battle_lock::kWriteBattleLockScript;

    for (int send = 0; send < 2; ++send) {
        ASSERT_NO_FATAL_FAILURE(ExpectInteger(redis.RunLockScript(write, "880", "120", "ctx-880"), 1)) << "send " << send;
        ASSERT_NO_FATAL_FAILURE(ExpectString(redis.Run({"GET", redis.lockKey}), "880")) << "send " << send;
        ASSERT_NO_FATAL_FAILURE(ExpectString(redis.Run({"GET", redis.ctxKey}), "ctx-880")) << "send " << send;
        const long long lockTtl = redis.TtlOf(redis.lockKey);
        EXPECT_GT(lockTtl, 0) << "send " << send;
        EXPECT_LE(lockTtl, 120) << "send " << send;
        EXPECT_LE(std::llabs(lockTtl - redis.TtlOf(redis.ctxKey)), 1) << "send " << send;
    }
}

}  // namespace

// ============================================================================
// 战斗快照的等级读点(2026-11-05;混版本持久字段保护设计 §12.2,规则见 player_level_rules.h 文件头)
// ============================================================================
#include "proto/common/component/player_network_comp.pb.h"  // PlayerSessionSnapshotComp:组快照先解析 gate 路由
#include "services/scene/player/system/player_level_rules.h"
#include "proto/common/component/player_jianghu_comp.pb.h"  // 普通战书待退银两标记:备战扣款时写下的终局复核时刻
#include "engine/core/type_define/player_login_identity_comp.h"  // 会话所在的 gate 进程
#include "services/scene/player/comp/player_key_progress_save_comp.h"  // 预扣银两请求 1 秒内落盘的节流标记
#include "services/scene/player/system/connection_lost_hold.h"  // 离线托管中的人没有大厅会话也能参战
#include "table/code/jianghurule_table.h"  // 普通战书的银两价钱与玩法开关

namespace {

constexpr uint32_t kSnapshotLevelSessionId = 4242;
constexpr char kSnapshotGateInstance[] = "snapshot-test-gate";

// 组快照要求有活会话,而且知道它在哪个 gate 进程上。单测里没有发现过 gate 节点,实例只能来自登录身份。
void BindSnapshotSession(entt::entity player) {
    auto& registry = tlsEcs.actorRegistry;
    registry.emplace<PlayerSessionSnapshotComp>(player).set_gate_session_id(kSnapshotLevelSessionId);
    auto& identity = registry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kSnapshotLevelSessionId;
    identity.gateInstanceId = kSnapshotGateInstance;
}

// 断线保留并且已确认挂机月卡:离线托管中(PlayerLifecycleSystem::OfflineHostedIdentity 有值)。会话由调用方先摘掉。
void HostOffline(entt::entity player) {
    PlayerConnectionLostComp held{connection_lost_hold::Clock::now(), kSnapshotLevelSessionId, /*loginGeneration=*/41u};
    held.hostingStarted = true;
    held.afkPass = connection_lost_hold::AfkPass::kActive;
    held.afkPassExpiresAtSec = TimeSystem::NowSecondsUTC() + 3600;
    tlsEcs.actorRegistry.emplace_or_replace<PlayerConnectionLostComp>(player, held);
}

// 快照等级 = playerlevel::CappedLevel(存储等级):超上限按上限,0 按 1;LevelComp 的存储值原样携带,升回新版本后恢复。
// 引擎的伤害 / 回血 / 怪物参考等级都读快照等级:快照若照抄存储等级,超上限的玩家进了战斗就比合法的满级玩家更强。
// 本夹具默认不挂组快照要的加载组件(见 SnapshotRejectsMissingPersistentOrDerivedInputsBeforeChangingOutput),
// 这里补成能组出快照的最小玩家:空技能、空宠物、空背包都是合法的已加载状态。
TEST_F(PlayerBattleSettlementTest, SnapshotLevelIsTheCappedLevelAndTheStoredLevelIsCarried) {
    auto& registry = tlsEcs.actorRegistry;
    auto& level = registry.emplace<LevelComp>(player);
    registry.emplace<PlayerUint32Comp>(player);
    registry.emplace<PlayerProfileComp>(player);
    registry.emplace<PlayerSkillListComp>(player);
    registry.emplace<PlayerPetComp>(player);
    registry.emplace<PlayerBagsComp>(player);
    BindSnapshotSession(player);

    const auto expectSnapshotLevel = [&](uint32_t storedLevel, uint32_t effectiveLevel) {
        level.set_level(storedLevel);
        BattlePlayerSnapshot snapshot;
        uint32_t errorTipId = kSuccess;
        ASSERT_TRUE(PlayerBattleSettlementTestAccess::Snapshot(player, snapshot, errorTipId))
            << "stored level " << storedLevel << " tip " << errorTipId;
        EXPECT_EQ(playerId, snapshot.player_id());
        EXPECT_EQ(effectiveLevel, snapshot.level()) << "stored level " << storedLevel;
        EXPECT_EQ(storedLevel, level.level()) << "组快照不得改写存储等级";
    };
    // 新版本调高上限后回滚 scene、或混版本跨 zone 迁移带来的超上限等级
    expectSnapshotLevel(playerlevel::kMaxLevel + 15, playerlevel::kMaxLevel);
    // 新号加载期间(InitPlayerFromAllData 写 1 之前)的 0 级
    expectSnapshotLevel(0, 1);
    // 对照:上限本身原样生效
    expectSnapshotLevel(playerlevel::kMaxLevel, playerlevel::kMaxLevel);
}

// 战斗道具副本不含别的局还押着的数量(battle-item-reservation.md):那一局终局之前它们随时可能被它的结算扣走,
// 两局各把同一瓶药算进副本,总有一边扣不出。10、11 是 item.json 里可叠加、battle_usable 的行。
TEST_F(PlayerBattleSettlementTest, SnapshotItemsExcludeQuantitiesHeldByAnotherBattle) {
    ItemTableManager::Instance().Load();
    auto& registry = tlsEcs.actorRegistry;
    registry.emplace<LevelComp>(player).set_level(10);
    registry.emplace<PlayerUint32Comp>(player);
    registry.emplace<PlayerProfileComp>(player);
    registry.emplace<PlayerSkillListComp>(player);
    registry.emplace<PlayerPetComp>(player);
    BindSnapshotSession(player);
    auto& bags = registry.emplace<PlayerBagsComp>(player);
    for (auto& bag : bags.bags) bag.SetPlayerGuid(Guid{playerId});
    bags.bags[kInventory].SetCapacityForRestore(20);
    bags.bags[kInventory].InsertItemForRestore((uint64_t{1} << 60) + 9611, 10, /*stackSize=*/5, /*pos=*/0);
    bags.bags[kInventory].InsertItemForRestore((uint64_t{1} << 60) + 9612, 11, /*stackSize=*/2, /*pos=*/1);
    registry.emplace<PlayerItemHoldComp>(player);
    ASSERT_EQ(kSuccess, BagService::PlaceHold(player, 9702, item_hold::ItemHoldKind::kBattle, {{10, 3}, {11, 2}}, 1, 2));

    BattlePlayerSnapshot snapshot;
    uint32_t errorTipId = kSuccess;
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Snapshot(player, snapshot, errorTipId)) << "tip " << errorTipId;
    ASSERT_EQ(1, snapshot.items_size()) << "11 全被押着,不进副本";
    EXPECT_EQ(10u, snapshot.items(0).item_table_id());
    EXPECT_EQ(2u, snapshot.items(0).count()) << "5 瓶里押着 3 瓶,副本只带 2 瓶";
}

// 参战 Buff 的回合数按这条自己剩下的时间换算,不按表里的全量时长(docs/design/realtime-cooldown-buff-persistence.md);
// 已到点、到期回调还没跑的不带。11103 是 buff.json 里 12 秒的防御提升(非控制类,表里的全量时长折 2 回合)。
TEST_F(PlayerBattleSettlementTest, SnapshotBuffRoundsFollowTheRemainingTime) {
    BuffTableManager::Instance().Load();
    const auto* buffRow = BuffTableManager::Instance().FindByIdSilent(11103).first;
    ASSERT_NE(nullptr, buffRow);
    ASSERT_EQ(0u, buffRow->infinite_duration());
    ASSERT_EQ(2u, turnbattle::RoundsFromSeconds(buffRow->duration())) << "夹具前提:全量时长折 2 回合";
    auto& registry = tlsEcs.actorRegistry;
    registry.emplace<LevelComp>(player).set_level(10);
    registry.emplace<PlayerUint32Comp>(player);
    registry.emplace<PlayerProfileComp>(player);
    registry.emplace<PlayerSkillListComp>(player);
    registry.emplace<PlayerPetComp>(player);
    registry.emplace<PlayerBagsComp>(player);
    BindSnapshotSession(player);
    auto& buffs = registry.emplace<BuffListComp>(player);
    // 5 秒折 1 回合,留足组快照之前的余量;12 秒的全量时长折 2 回合。
    for (const auto [buffId, expireAtMs] : {std::pair<uint64_t, uint64_t>{1, TimeSystem::NowMillisecondsUTC() + 5000},
                                            std::pair<uint64_t, uint64_t>{2, 1}}) {
        BuffEntry entry;
        entry.buffPb.set_buff_id(buffId);
        entry.buffPb.set_buff_table_id(11103);
        entry.buffPb.set_layer(1);
        entry.expireAtMs = expireAtMs;
        buffs.emplace(buffId, std::move(entry));
    }

    BattlePlayerSnapshot snapshot;
    uint32_t errorTipId = kSuccess;
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Snapshot(player, snapshot, errorTipId)) << "tip " << errorTipId;
    ASSERT_EQ(1, snapshot.buffs_size()) << "已到点的不带";
    EXPECT_EQ(1u, snapshot.buffs(0).buff_id());
    EXPECT_EQ(1u, snapshot.buffs(0).remain_rounds()) << "还剩不到 5 秒折 1 回合,不按表里的 12 秒折 2 回合";
}

// 帮战守旗阵抓拍(docs/planning/guild-play-v2-implementation-plan.md「守旗阵按成员真实养成登记」):只读 —— 不挂冻结、不建道具预留、
// 实体上的血蓝与背包一点不动;快照只留养成:满血满蓝,不带路由、参战 buff、战斗道具、捕捉格与配表指纹,托管守方。
// 不在本节点、没有活会话的回拒绝原因,不填快照。
TEST_F(PlayerBattleSettlementTest, GarrisonSnapshotKeepsOnlyTheBuildAndChangesNothing) {
    BuffTableManager::Instance().Load();
    ItemTableManager::Instance().Load();
    auto& registry = tlsEcs.actorRegistry;
    registry.emplace<LevelComp>(player).set_level(30);
    registry.emplace<PlayerUint32Comp>(player);
    registry.emplace<PlayerProfileComp>(player);
    registry.emplace<PlayerSkillListComp>(player);
    registry.emplace<PlayerPetComp>(player);
    BindSnapshotSession(player);
    auto& bags = registry.emplace<PlayerBagsComp>(player);
    for (auto& bag : bags.bags) bag.SetPlayerGuid(Guid{playerId});
    bags.bags[kInventory].SetCapacityForRestore(20);
    bags.bags[kInventory].InsertItemForRestore((uint64_t{1} << 60) + 9711, 10, /*stackSize=*/5, /*pos=*/0);
    BuffEntry buff;
    buff.buffPb.set_buff_id(1);
    buff.buffPb.set_buff_table_id(11103);
    buff.buffPb.set_layer(1);
    buff.expireAtMs = TimeSystem::NowMillisecondsUTC() + 5000;
    registry.emplace<BuffListComp>(player).emplace(1, std::move(buff));
    registry.get<BaseAttributesComp>(player).set_health(40);  // 夹具的上限是 100 / 50
    registry.get<BaseAttributesComp>(player).set_mana(10);

    // 夹具前提:同一份输入组出来的普通快照确实带着这些场外状态。
    BattlePlayerSnapshot full;
    uint32_t errorTipId = kSuccess;
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Snapshot(player, full, errorTipId)) << "tip " << errorTipId;
    ASSERT_EQ(1, full.items_size());
    ASSERT_EQ(1, full.buffs_size());
    ASSERT_TRUE(full.has_routing());
    ASSERT_EQ(40u, full.base_attributes().health());

    CaptureGarrisonSnapshotRequest request;
    request.set_player_id(playerId);
    CaptureGarrisonSnapshotResponse response;
    PlayerBattleSystem::CaptureGarrisonSnapshot(request, response);
    ASSERT_EQ(0u, response.error_message().id());
    const auto& snapshot = response.snapshot();
    EXPECT_EQ(playerId, snapshot.player_id());
    EXPECT_EQ(30u, snapshot.level());
    EXPECT_EQ(100u, snapshot.base_attributes().health()) << "满血";
    EXPECT_EQ(50u, snapshot.base_attributes().mana()) << "满蓝";
    EXPECT_EQ(0, snapshot.items_size());
    EXPECT_EQ(0, snapshot.buffs_size());
    EXPECT_FALSE(snapshot.has_routing());
    EXPECT_TRUE(snapshot.table_fingerprint().empty()) << "存下来的旧指纹会让配表更新后的攻旗局被 battle 拒开";
    EXPECT_EQ(0u, snapshot.pet_capture_slots());
    EXPECT_TRUE(snapshot.ai_controlled());
    EXPECT_EQ(1u, snapshot.team_index());

    EXPECT_FALSE(registry.any_of<InBattleComp>(player)) << "只读:不冻结";
    EXPECT_FALSE(registry.any_of<PlayerItemHoldComp>(player)) << "只读:不建道具预留";
    EXPECT_EQ(40u, registry.get<BaseAttributesComp>(player).health()) << "实体上的血蓝不动";
    EXPECT_EQ(1u, registry.get<BuffListComp>(player).size());

    CaptureGarrisonSnapshotRequest absent;
    absent.set_player_id(playerId + 1000000);
    CaptureGarrisonSnapshotResponse absentResponse;
    PlayerBattleSystem::CaptureGarrisonSnapshot(absent, absentResponse);
    EXPECT_EQ(kEntityIsNull, absentResponse.error_message().id()) << "不在本节点";
    EXPECT_FALSE(absentResponse.has_snapshot());

    registry.get<PlayerSessionSnapshotComp>(player).set_gate_session_id(0);
    CaptureGarrisonSnapshotResponse offlineResponse;
    PlayerBattleSystem::CaptureGarrisonSnapshot(request, offlineResponse);
    EXPECT_EQ(kFeatureUnavailable, offlineResponse.error_message().id()) << "没有活会话";
    EXPECT_FALSE(offlineResponse.has_snapshot());

    HostOffline(player);
    CaptureGarrisonSnapshotResponse hostedResponse;
    PlayerBattleSystem::CaptureGarrisonSnapshot(request, hostedResponse);
    EXPECT_EQ(kFeatureUnavailable, hostedResponse.error_message().id()) << "离线托管能参战,守旗阵仍只收在线本人";
    EXPECT_FALSE(hostedResponse.has_snapshot());
}

// 匹配成局时没有活会话的人要在挂冻结、占道具、扣银两之前就拒掉:放进去的话 battle 会拒绝整局建房,而开局原件已经落库,
// 全队要冻结到 SQL 终局(turn-based-battle-server.md §23.5)。自己掉线回业务码(match 让他出局),会话活着、只是找不到它所在的
// gate 进程回故障码(谁也不怪)。同一个角色接回来就能备战。
TEST_F(PlayerBattleSettlementTest, PrepareRefusesAMemberWithoutAUsableClientSession) {
    auto& registry = tlsEcs.actorRegistry;
    registry.emplace<LevelComp>(player).set_level(10);
    registry.emplace<PlayerUint32Comp>(player);
    registry.emplace<PlayerProfileComp>(player);
    registry.emplace<PlayerSkillListComp>(player);
    registry.emplace<PlayerPetComp>(player);
    auto& bags = registry.emplace<PlayerBagsComp>(player);
    for (auto& bag : bags.bags) bag.SetPlayerGuid(Guid{playerId});
    BindSnapshotSession(player);
    auto& session = registry.get<PlayerSessionSnapshotComp>(player);
    auto& identity = registry.get<PlayerLoginIdentityComp>(player);
    ScopedLockScriptRecorder recorder; // 备战成功会走到写锁:不连 Redis
    const auto prepare = [&](uint64_t battleId) {
        PrepareBattleResponse response;
        PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, battleId), response);
        return response;
    };
    const auto expectRefused = [&](const PrepareBattleResponse& response, uint32_t expectedTip) {
        EXPECT_EQ(expectedTip, response.error_message().id());
        EXPECT_FALSE(response.has_snapshot());
        EXPECT_FALSE(registry.any_of<InBattleComp>(player));
    };

    session.set_gate_session_id(kInvalidSessionId); // 断线保留:实体在,会话已摘
    expectRefused(prepare(811), kFeatureUnavailable);

    session.set_gate_session_id(kSnapshotLevelSessionId);
    identity.gateInstanceId.clear();
    expectRefused(prepare(812), kServiceUnavailable);
    EXPECT_EQ(0u, LockScriptCount("write_lock"));

    identity.gateInstanceId = kSnapshotGateInstance;
    const auto prepared = prepare(813);
    EXPECT_EQ(0u, prepared.error_message().id());
    EXPECT_EQ(kSnapshotGateInstance, prepared.snapshot().routing().gate_instance_id());
    EXPECT_FALSE(prepared.snapshot().offline_hosted());
    EXPECT_TRUE(registry.any_of<InBattleComp>(player));
}

// 离线托管中的队员没有大厅会话,但要跟着在线队长参战(afk-offline-hosted-battle.md):gate 路由三项留空、标上 offline_hosted,
// scene 路由照填。修复前这里与断线一样回业务码,匹配预检放行了也开不了战。月卡过期就不再算托管,回到断线口径。
TEST_F(PlayerBattleSettlementTest, PrepareAdmitsAnOfflineHostedMemberWithAnEmptyGateRoute) {
    auto& registry = tlsEcs.actorRegistry;
    registry.emplace<LevelComp>(player).set_level(10);
    registry.emplace<PlayerUint32Comp>(player);
    registry.emplace<PlayerProfileComp>(player);
    registry.emplace<PlayerSkillListComp>(player);
    registry.emplace<PlayerPetComp>(player);
    auto& bags = registry.emplace<PlayerBagsComp>(player);
    for (auto& bag : bags.bags) bag.SetPlayerGuid(Guid{playerId});
    BindSnapshotSession(player);
    registry.get<PlayerSessionSnapshotComp>(player).set_gate_session_id(kInvalidSessionId);
    HostOffline(player);
    auto& held = registry.get<PlayerConnectionLostComp>(player);
    ScopedLockScriptRecorder recorder; // 备战成功会走到写锁:不连 Redis

    held.afkPassExpiresAtSec = TimeSystem::NowSecondsUTC();
    PrepareBattleResponse expired;
    PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, 821), expired);
    EXPECT_EQ(kFeatureUnavailable, expired.error_message().id());
    EXPECT_FALSE(registry.any_of<InBattleComp>(player));

    HostOffline(player);
    PrepareBattleResponse hosted;
    PlayerBattleSystem::PrepareBattle(MakePrepareRequest(playerId, 822), hosted);
    ASSERT_EQ(0u, hosted.error_message().id());
    EXPECT_TRUE(hosted.snapshot().offline_hosted());
    const auto& routing = hosted.snapshot().routing();
    EXPECT_EQ(0u, routing.session_id());
    EXPECT_EQ(0u, routing.gate_node_id());
    EXPECT_TRUE(routing.gate_instance_id().empty());
    EXPECT_EQ(GetNodeInfo().node_uuid(), routing.scene_instance_id());
    EXPECT_TRUE(registry.any_of<InBattleComp>(player));
}

// 普通生死状战书(r2-jh#1)预扣的 500 银两,与同一局的战斗道具预留共用一个终局复核时刻:FIGHTING 口径的冻结到期时刻
// (FreezeExpiresAtMs(false, deadline_ms, ·) = deadline_ms + 终局提交宽限 + 收件箱投递余量)。PrepareBattle 只算一次,
// 同时交给 PlaceHold 与 CommitPrepareSilverFee;冻结不在而标记还在时,reaper 过了这个时刻对这一局只发一次 SQL 终局查询,
// 一个回答同时收尾两样(ReviewBattleHoldsAndFees)。错传成备战期限或裸的 deadline_ms,复核会在终局还没落定时就开查、
// 拿到「还没有终局」只能空等,或者把正常进行的一局按没有原件退款。
// 本条走完整的 PrepareBattle,钉住传给 CommitPrepareSilverFee 的就是这个时刻(第 4 轮单 §7.3「剩余与取舍」原先没有直接单测的那一处)。
// 普通战书局的快照不带道具(满血蓝隔离局清空 items),所以这里只有银两一样;两样合并复核由 battle_freeze_hold_test.cpp 盯。
TEST_F(PlayerBattleSettlementTest, JianghuSilverWritPrepareStampsTheFeeWithTheFightingFreezeExpiry) {
    JianghuRuleTableManager::Instance().Load();
    auto& registry = tlsEcs.actorRegistry;
    // 能组出快照的最小玩家(同 SnapshotLevelIsTheCappedLevelAndTheStoredLevelIsCarried),加江湖组件与 1200 银两。
    registry.emplace<LevelComp>(player).set_level(50);
    registry.emplace<PlayerUint32Comp>(player);
    registry.emplace<PlayerProfileComp>(player);
    registry.emplace<PlayerSkillListComp>(player);
    registry.emplace<PlayerPetComp>(player);
    auto& bags = registry.emplace<PlayerBagsComp>(player);
    for (auto& bag : bags.bags) bag.SetPlayerGuid(Guid{playerId});
    BindSnapshotSession(player);
    registry.emplace<PlayerJianghuComp>(player);
    ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 1200));

    // 备战期限与战斗期限错开:备战期限、裸 deadline_ms、冻结到期时刻三个候选两两不同,传错哪一个都能看出来。
    constexpr uint64_t kBattleId = 85001;
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    auto request = MakePrepareRequest(playerId, kBattleId);
    request.set_prepare_deadline_ms(nowMs + 60000);
    request.set_deadline_ms(nowMs + 300000);
    request.set_match_mode(static_cast<uint32_t>(match::MATCH_MODE_JIANGHU_DUEL));
    auto* fee = request.mutable_jianghu_duel_fee();
    fee->set_duel_invite_id(85101);
    fee->set_writ_tier(static_cast<uint32_t>(match::JIANGHU_WRIT_TIER_SILVER));
    fee->set_silver_cost(500);

    PrepareBattleResponse response;
    {
        // 备战成功会走到写锁:不连 Redis,观察点记下这一发,重试当场放弃。
        ScopedLockScriptRecorder recorder;
        PlayerBattleSystem::PrepareBattle(request, response);
        EXPECT_EQ(1u, LockScriptCount("write_lock"));
        // 预扣是存档资产数据,要求 1 秒内落盘(挂上关键进度存盘)。断言之后摘掉节流组件:夹具的 loop 拆除时会跑一轮,
        // 定时器按 Guid 回查不到它就不存盘 —— 单测不连存储,不让它真去存。这一段不用 ASSERT:提前返回会把组件留给定时器。
        if (const auto* keySave = registry.try_get<PlayerKeyProgressSaveComp>(player); keySave != nullptr) {
            EXPECT_TRUE(keySave->armed);
            registry.remove<PlayerKeyProgressSaveComp>(player);
        } else {
            ADD_FAILURE() << "预扣银两之后应挂上关键进度存盘";
        }
    }

    ASSERT_EQ(0u, response.error_message().id());
    ASSERT_TRUE(response.has_snapshot());
    EXPECT_TRUE(response.jianghu_silver_fee_charged());
    const auto* inBattle = registry.try_get<InBattleComp>(player);
    ASSERT_NE(nullptr, inBattle);
    EXPECT_EQ(kBattleId, inBattle->battle_id());
    EXPECT_EQ(IN_BATTLE_STATE_PREPARING, inBattle->state());

    const auto& jianghu = registry.get<PlayerJianghuComp>(player);
    EXPECT_EQ(kBattleId, jianghu.pending_silver_fee_battle_id());
    EXPECT_EQ(500u, jianghu.pending_silver_fee_amount());
    EXPECT_EQ(700u, CurrencySystem::GetBalance(player, kCurrencyGold));

    // reaper 判 FIGHTING 冻结到期用的就是这个式子:待退银两的复核时刻要与它相同。
    const uint64_t fightingFreezeExpiryMs =
        PlayerBattleSystem::FreezeExpiresAtMs(/*preparing=*/false, inBattle->deadline_ms(), inBattle->prepare_deadline_ms());
    EXPECT_EQ(fightingFreezeExpiryMs, jianghu.pending_silver_fee_review_after_ms())
        << "复核时刻是冻结到期时刻(FIGHTING 口径),与同一局的道具预留共用";
    EXPECT_NE(request.prepare_deadline_ms(), jianghu.pending_silver_fee_review_after_ms()) << "不是备战期限";
    EXPECT_GT(jianghu.pending_silver_fee_review_after_ms(), request.deadline_ms()) << "要留出终局提交宽限与收件箱投递余量";
}

}  // namespace

namespace {
std::vector<std::function<void(redisReply*)>> coroutineLockReplies;
int CaptureCoroutineLock(const char*, uint64_t, uint64_t, uint64_t, const std::string&, std::function<void(redisReply*)> done) {
    coroutineLockReplies.push_back(std::move(done));
    return REDIS_OK;
}
int RejectCoroutineLock(const char*, uint64_t, uint64_t, uint64_t, const std::string&, std::function<void(redisReply*)>) {
    return REDIS_ERR;
}
}

TEST_F(PlayerBattleSettlementTest, CoroutineLockWaitAndStopIgnoreLateErrorAndTimer) {
    ScopedLockScriptRecorder recorder;
    ScopedLockRetryCapture retries;
    coroutineLockReplies.clear();
    PlayerBattleSystem::SetLockScriptSenderForTest(&CaptureCoroutineLock);
    auto& freeze = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    freeze.set_battle_id(settlement.battle_id());
    freeze.set_state(IN_BATTLE_STATE_FIGHTING);
    freeze.set_deadline_ms(9000000000000ULL);
    ASSERT_GT(PlayerBattleSettlementTestAccess::WriteBattleLock(playerId, settlement.battle_id()), 0u);
    ASSERT_EQ(coroutineLockReplies.size(), 1u);
    EXPECT_TRUE(gCapturedLockRetries.empty());
    auto* loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
    bool progressed = false;
    loop->queueInLoop([&] { progressed = true; loop->quit(); });
    loop->wakeup();
    loop->loop();
    EXPECT_TRUE(progressed);
    recorder.StopAll();
    coroutineLockReplies[0](nullptr);
    EXPECT_TRUE(gCapturedLockRetries.empty());
    EXPECT_EQ(LockScriptCount("write_lock"), 1u);
    coroutineLockReplies.clear();
}

TEST_F(PlayerBattleSettlementTest, CoroutineLockRejectRetriesThenRechecksCurrentFreeze) {
    ScopedLockScriptRecorder recorder;
    ScopedLockRetryCapture retries;
    PlayerBattleSystem::SetLockScriptSenderForTest(&RejectCoroutineLock);
    auto& freeze = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    freeze.set_battle_id(settlement.battle_id());
    freeze.set_state(IN_BATTLE_STATE_FIGHTING);
    freeze.set_deadline_ms(9000000000000ULL);
    ASSERT_GT(PlayerBattleSettlementTestAccess::WriteBattleLock(playerId, settlement.battle_id()), 0u);
    ASSERT_EQ(gCapturedLockRetries.size(), 1u);
    tlsEcs.actorRegistry.remove<InBattleComp>(player);
    ASSERT_TRUE(FireNextLockRetry());
    EXPECT_EQ(LockScriptCount("write_lock"), 1u);
    EXPECT_TRUE(gCapturedLockRetries.empty());
}

TEST_F(PlayerBattleSettlementTest, CoroutineLockIntegerIsFinalAndDuplicateReplyCannotRetry) {
    ScopedLockScriptRecorder recorder;
    ScopedLockRetryCapture retries;
    coroutineLockReplies.clear();
    PlayerBattleSystem::SetLockScriptSenderForTest(&CaptureCoroutineLock);
    auto& freeze = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    freeze.set_battle_id(settlement.battle_id());
    freeze.set_state(IN_BATTLE_STATE_FIGHTING);
    freeze.set_deadline_ms(9000000000000ULL);
    ASSERT_GT(PlayerBattleSettlementTestAccess::WriteBattleLock(playerId, settlement.battle_id()), 0u);
    auto reply = IntegerReply(0);
    coroutineLockReplies[0](&reply);
    coroutineLockReplies[0](nullptr);
    EXPECT_TRUE(gCapturedLockRetries.empty());
    EXPECT_TRUE(tlsEcs.actorRegistry.all_of<InBattleComp>(player));
    coroutineLockReplies.clear();
}

// 瞬态组停止(维护 P1、普通停机、身份冲突的第一步)之后,备战和 battle 的确认补发仍会到达。
// 写锁、续期以及它们的有界重试要照常推进,只有拆除前的 StopAll 才停。
// 修复前三条链挂在瞬态组上,一进入停机就停写:锁停在「备战期限 + 60 秒」,ctx 停在 PREPARING,
// 玩家在别的节点重登就重建不出冻结。
TEST_F(PlayerBattleSettlementTest, BattleLockWritesKeepRunningAfterGameplayStopUntilStopAll) {
    ScopedLockScriptRecorder recorder;
    ScopedLockRetryCapture retries;
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_PREPARING);
    inBattle.set_deadline_ms(kFarFutureMs);
    inBattle.set_prepare_deadline_ms(kFarFutureMs - 200000);
    recorder.Stop();
    ASSERT_FALSE(SceneTaskScope::IsAccepting());
    ASSERT_TRUE(SceneTaskScope::IsDurableAccepting());

    // 备战写锁:首发照常发出;没问到照常排重试,重试到点照常再发。
    EXPECT_GT(PlayerBattleSettlementTestAccess::WriteBattleLock(playerId, settlement.battle_id()), 0u);
    EXPECT_EQ(LockScriptCount("write_lock"), 1u);
    ASSERT_EQ(gCapturedLockRetries.size(), 1u);
    ASSERT_TRUE(FireNextLockRetry());
    EXPECT_EQ(LockScriptCount("write_lock"), 2u);
    ASSERT_EQ(gCapturedLockRetries.size(), 1u);

    // 确认补发:PREPARING -> FIGHTING,随后照常条件续期,没问到照常排重试。
    BattleConfirmedEvent event;
    event.set_player_id(playerId);
    event.set_battle_id(settlement.battle_id());
    event.set_deadline_ms(kFarFutureMs + 50000);
    PlayerBattleSystem::ConfirmBattle(event);
    EXPECT_EQ(tlsEcs.actorRegistry.get<InBattleComp>(player).state(), IN_BATTLE_STATE_FIGHTING);
    EXPECT_EQ(LockScriptCount("renew_lock"), 1u);
    ASSERT_EQ(gCapturedLockRetries.size(), 2u);

    // 拆除前的 StopAll:两条在途链都结束,排着的重试到点也不再发,新的写锁和续期都不再发起。
    recorder.StopAll();
    while (FireNextLockRetry()) {
    }
    EXPECT_EQ(LockScriptCount("write_lock"), 2u);
    EXPECT_EQ(LockScriptCount("renew_lock"), 1u);
    EXPECT_EQ(PlayerBattleSettlementTestAccess::WriteBattleLock(playerId, settlement.battle_id()), 0u);
    PlayerBattleSystem::ConfirmBattle(event);
    EXPECT_EQ(LockScriptCount("write_lock"), 2u);
    EXPECT_EQ(LockScriptCount("renew_lock"), 1u);
}

// ============================================================================
// 收件箱战斗结算遇到获得封禁(2026-11-05,负责人定):封禁是终局业务决定,只跳过被封的那部分。
// 被封的币种整笔不入账、被封的掉落不发,解封后都不补发;击杀、HP、未封的币种与掉落照常应用,结算记 APPLIED,
// Match 照常放 ready 票。与资产通道 Credit 的 REJECTED、已删除的旧结算路径的跳过同一口径。
// 2026-11-05 之前整笔 DEFER:封禁期间这一局永远到不了 APPLIED(玩家不能再排全球匹配),解封后又整笔补发。
// 冻结、溢出、满包、身份变化、版本错位仍整笔 DEFER / 停域(InboxLaterCurrencyOverflowRejectsMoneyItemsHealthAndMissionTogether、
// InboxFullBagsKeepConsumptionGoldHealthAndKillsUnchanged 等);BagService「任一项被封整批拒绝」的契约不变
// (PreparedExchangeGainBlockRejectsBeforeConsumptionOrCredit)。单人封禁与全服封禁走同一个判定,单人金币封禁见
// InboxGoldBlockSkipsOnlyGoldAndAppliesTheRest。
// ============================================================================
#include "proto/common/component/player_item_gain_block_comp.pb.h"  // PlayerItemGainBlockComp:单人物品获得封禁

namespace {

// 全服封禁一项获得,析构时还原(用例开始前就封着的不解封)。
struct ScopedGlobalGainBlock {
    ScopedGlobalGainBlock(GainBlockService::GainType blockedType, uint32_t blockedId)
        : type(blockedType), id(blockedId), wasBlocked(GainBlockService::IsGloballyBlocked(blockedType, blockedId)) {
        GainBlockService::BlockGlobal(type, id);
    }
    ~ScopedGlobalGainBlock() { if (!wasBlocked) GainBlockService::UnblockGlobal(type, id); }
    ScopedGlobalGainBlock(const ScopedGlobalGainBlock&) = delete;
    ScopedGlobalGainBlock& operator=(const ScopedGlobalGainBlock&) = delete;
    const GainBlockService::GainType type;
    const uint32_t id;
    const bool wasBlocked;
};

// 全服封禁了金币:同一笔里的钻石照常入账、HP 与击杀照常,收件箱按 APPLIED 确认(Match 只凭 APPLIED 收据放 ready 票)。
// 解封之后同一条目再投一次:收件箱按账本里的原结局回报、不再执行,被跳过的金币不补发。
TEST_F(PlayerBattleSettlementTest, InboxGlobalCurrencyBlockSkipsOnlyThatCurrencyAndUnblockDoesNotRepay)
{
    ScopedCompositionInbox inbox;
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    AddCurrencyGain(kCurrencyGold, 12);
    AddCurrencyGain(kCurrencyDiamond, 5);
    player_inbox::AckPlayerInboxRequest ack;
    {
        ScopedGlobalGainBlock goldBlock(GainBlockService::GainType::kCurrency, static_cast<uint32_t>(kCurrencyGold));
        PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
        ASSERT_EQ(1u, gCompositionInboxFetches.size());
        RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
        EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "被封的币种整笔不入账";
        EXPECT_EQ(5u, CurrencySystem::GetBalance(player, kCurrencyDiamond)) << "同一笔里未封的币种照常入账";
        EXPECT_EQ(2u, KillProgress());
        EXPECT_EQ(80u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
        ASSERT_EQ(1, Results().entries_size()) << "已应用的局照常记近期结果";
        ASSERT_EQ(1, Results().entries(0).currencies_size()) << "近期结果只记实际入账,被跳过的币种不记";
        EXPECT_EQ(static_cast<uint32_t>(kCurrencyDiamond), Results().entries(0).currencies(0).currency_type());
        EXPECT_EQ(5u, Results().entries(0).currencies(0).amount());

        ASSERT_NO_FATAL_FAILURE(CommitInboxLedgerSnapshot());
        PlayerInboxSystem::Tick();
        ASSERT_EQ(1u, gCompositionInboxAcks.size());
        ack = gCompositionInboxAcks.back();
        ASSERT_EQ(1, ack.decisions_size());
        EXPECT_EQ(player_inbox::PLAYER_INBOX_OUTCOME_APPLIED, ack.decisions(0).outcome())
            << "封禁期间照样记 APPLIED,不再整笔 DEFER";
    }

    // 收件箱服务确认落定;金币此时已解封(goldBlock 已析构),同一条目再投一次。
    ASSERT_FALSE(GainBlockService::IsGloballyBlocked(GainBlockService::GainType::kCurrency, static_cast<uint32_t>(kCurrencyGold)));
    player_inbox::AckPlayerInboxResponse acknowledged;
    acknowledged.set_player_id(playerId); acknowledged.set_domain(ack.domain());
    acknowledged.set_correlation_id(ack.correlation_id()); acknowledged.set_fence(player_inbox::PLAYER_INBOX_FENCE_MATCH);
    auto* finalized = acknowledged.add_results(); finalized->set_seq(ack.decisions(0).seq());
    finalized->set_result(player_inbox::PLAYER_INBOX_ACK_FINALIZED); finalized->set_state(player_inbox::PLAYER_INBOX_ITEM_APPLIED);
    PlayerInboxSystem::OnAckReply(playerId, kCompositionBattleDomain, ack.correlation_id(), acknowledged);
    gCompositionInboxNowMs += player_inbox_rules::kMinCheckGapMs + 1;
    PlayerInboxSystem::OnNotifyEvent(playerId, kCompositionBattleDomain); PlayerInboxSystem::Tick();
    ASSERT_EQ(2u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold)) << "解封不补发";
    EXPECT_EQ(5u, CurrencySystem::GetBalance(player, kCurrencyDiamond)) << "重放不再执行";
    EXPECT_EQ(1, Results().entries_size()) << "重放不写第二条近期结果";
}

// 全服封禁了一种掉落:只剔除这一项(不发、也不改投临时格),其余掉落、消耗、金币、击杀与 HP 照常应用,执行器回 APPLIED。
// 号段预检按剔除之后的掉落算:被封的 3 件不可叠加物不铸号,号段只剩 1 个号也够发未封的那一堆。
TEST_F(PlayerBattleSettlementItemTest, InboxGlobalItemBlockSkipsOnlyTheBlockedDropAndAppliesTheRest)
{
    ScopedItemSegmentBaseline restoreBaseline;
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3)); // 铺底在换号段之前,用的是基线号段
    SetConsumed(kSettlementStackItem, 1);
    SetGained(kSettlementNonStackItem, 3); // 被封:3 件不可叠加 = 3 个新实例
    SetGained(kSettlementDropItem, 2);     // 未封:可叠加,1 个新实例
    ScopedGlobalGainBlock block(GainBlockService::GainType::kItem, kSettlementNonStackItem);
    ASSERT_TRUE(ArmSettlementMissionItemSegment(99700000, 99700001)); // 只剩 1 个号

    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind)
        << "2026-11-05 之前:号段预检按原件要 4 个号、ConsumeInventoryAndGrant 整批回 kAssetBlocked,都整笔 DEFER";
    EXPECT_EQ(0u, Inventory().GetTotalItemCount(kSettlementNonStackItem)) << "被封的掉落不发";
    EXPECT_EQ(0u, Temporary().GetTotalItemCount(kSettlementNonStackItem)) << "也不改投临时格";
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementDropItem)) << "未封的掉落照常入包";
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementStackItem)) << "消耗照常扣";
    EXPECT_EQ(0u, tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available()) << "只为未封的那一堆铸了 1 个号";
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(80u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_TRUE(GainBlockService::IsGloballyBlocked(GainBlockService::GainType::kItem, kSettlementNonStackItem))
        << "结算不改封禁状态";
    ASSERT_EQ(1, Results().entries_size()) << "已应用的局照常记近期结果";
    const auto& recorded = Results().entries(0);
    ASSERT_EQ(1, recorded.items_gained_size()) << "近期结果只记实际入包的掉落";
    EXPECT_EQ(kSettlementDropItem, recorded.items_gained(0).item_table_id());
    EXPECT_EQ(2u, recorded.items_gained(0).count());
}

// 本人被 GM 封禁获得某物品(PlayerItemGainBlockComp):与全服封禁走同一个判定 GainBlockService::IsItemGainBlocked,
// 同样只剔除这一项。剔除若只看全服集合,被单人封禁的掉落仍会让 ConsumeInventoryAndGrant 整批回 kAssetBlocked、整笔无限 DEFER。
TEST_F(PlayerBattleSettlementItemTest, InboxPlayerItemBlockSkipsOnlyTheBlockedDropAndAppliesTheRest)
{
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    tlsEcs.actorRegistry.emplace<PlayerItemGainBlockComp>(player); // 持久组件,生产里由加载创建
    ASSERT_EQ(kSuccess, GainBlockService::BlockPlayerItemGain(player, kSettlementNonStackItem));
    ASSERT_FALSE(GainBlockService::IsGloballyBlocked(GainBlockService::GainType::kItem, kSettlementNonStackItem))
        << "前置:只有单人封禁";
    SetGained(kSettlementNonStackItem, 1); // 本人被封
    SetGained(kSettlementDropItem, 2);     // 未封

    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, settlement.SerializeAsString()).kind);
    EXPECT_EQ(0u, Inventory().GetTotalItemCount(kSettlementNonStackItem)) << "被封的掉落不发";
    EXPECT_EQ(0u, Temporary().GetTotalItemCount(kSettlementNonStackItem)) << "也不改投临时格";
    EXPECT_EQ(2u, Inventory().GetTotalItemCount(kSettlementDropItem)) << "未封的掉落照常入包";
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(2u, KillProgress());
    EXPECT_EQ(80u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_TRUE(GainBlockService::IsPlayerItemGainBlocked(player, kSettlementNonStackItem)) << "结算不改封禁状态";
    ASSERT_EQ(1, Results().entries_size()) << "已应用的局照常记近期结果";
    ASSERT_EQ(1, Results().entries(0).items_gained_size()) << "近期结果只记实际入包的掉落";
    EXPECT_EQ(kSettlementDropItem, Results().entries(0).items_gained(0).item_table_id());
}

// ── 作废结算(docs/design/battle-instance-loss-early-abort.md §5.2)────────────────────────────────
// Match 的 ABORT 给每名成员投一份 outcome = VOID、效果字段全空的结算(go/match/internal/authority/void_settlement.go)。

// 作废结算正文:只有身份、作废结局与展示字段,与 voidSettlementFor 同形。
BattleSettlementData VoidSettlementFor(const uint64_t playerId, const uint64_t battleId)
{
    BattleSettlementData voided;
    voided.set_player_id(playerId);
    voided.set_battle_id(battleId);
    voided.set_outcome(BATTLE_OUTCOME_VOID);
    voided.set_player_team_index(1);
    voided.set_finished_at_ms(1'900'000'000'000);
    voided.set_match_mode(5);
    voided.set_battle_config_id(6);
    return voided;
}

// 作废不进任何效果路径:血量、蓝量、货币、任务进度都不动(health = 0 若被当成战后终值回写,会把血量写成 0),
// 只记一条 VOID 近期结果,存档确认之前不公开。
TEST_F(PlayerBattleSettlementTest, InboxVoidSettlementAppliesNoEffectsAndRecordsAVoidResult)
{
    const auto voided = VoidSettlementFor(playerId, settlement.battle_id());
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, voided.SerializeAsString()).kind);
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health()) << "作废不回写血量";
    EXPECT_EQ(50u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).mana()) << "作废不回写蓝量";
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, KillProgress());
    ASSERT_EQ(1, Results().entries_size()) << "作废也记一条近期结果";
    const auto recorded = Results().entries(0);
    EXPECT_EQ(settlement.battle_id(), recorded.battle_id());
    EXPECT_EQ(static_cast<uint32_t>(BATTLE_OUTCOME_VOID), recorded.outcome());
    EXPECT_EQ(1u, recorded.team_index());
    EXPECT_EQ(1'900'000'000'000u, recorded.finished_at_ms());
    EXPECT_EQ(5u, recorded.match_mode());
    EXPECT_EQ(6u, recorded.battle_config_id());
    EXPECT_EQ(0, recorded.currencies_size());
    EXPECT_EQ(0, recorded.items_gained_size());
    EXPECT_EQ(0, recorded.items_consumed_size());
    EXPECT_EQ(0, QueryResults().results_size()) << "存档确认提交之前不公开";
}

// 正文带任何效果(这里是金币与血量终值)都是生产方缺陷:整笔 DEFER,不当作废也不当结算,零副作用。
TEST_F(PlayerBattleSettlementTest, InboxVoidSettlementCarryingEffectsIsDeferredWithoutSideEffects)
{
    auto voided = VoidSettlementFor(playerId, settlement.battle_id());
    voided.set_gold_gain(5);
    voided.set_health(1);
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, voided.SerializeAsString()).kind);
    EXPECT_EQ(100u, tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0, Results().entries_size());
}

// 身份不符(别人的作废)同样整笔 DEFER,不写结果。
TEST_F(PlayerBattleSettlementTest, InboxVoidSettlementForAnotherPlayerIsDeferred)
{
    const auto voided = VoidSettlementFor(playerId + 1, settlement.battle_id());
    EXPECT_EQ(PlayerInboxExecKind::kDefer, PlayerBattleSystem::ApplyInboxSettlement(player, voided.SerializeAsString()).kind);
    EXPECT_EQ(0, Results().entries_size());
}

// 存档确认提交之后:解冻(摘同一局的 InBattleComp)、条件删锁、公开 VOID 结果,与普通结算同一个公开点。
TEST_F(PlayerBattleSettlementTest, CompletedVoidSettlementUnfreezesReleasesLockAndPublishesResult)
{
    auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    inBattle.set_battle_id(settlement.battle_id());
    inBattle.set_state(IN_BATTLE_STATE_FIGHTING);
    const auto voided = VoidSettlementFor(playerId, settlement.battle_id());
    ASSERT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, voided.SerializeAsString()).kind);
    EXPECT_TRUE(tlsEcs.actorRegistry.all_of<InBattleComp>(player)) << "应用之后、确认提交之前冻结还在";

    EXPECT_TRUE(PlayerBattleSystem::CompleteInboxSettlement(player, voided.SerializeAsString()));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<InBattleComp>(player)) << "确认提交之后解冻";
    ASSERT_EQ(1u, gLockReleases.size());
    EXPECT_EQ(playerId, gLockReleases[0].playerId);
    EXPECT_EQ(settlement.battle_id(), gLockReleases[0].battleId);
    ASSERT_EQ(1, QueryResults().results_size());
    EXPECT_EQ(static_cast<uint32_t>(BATTLE_OUTCOME_VOID), QueryResults().results(0).outcome());
}

// 玩家已经在下一局里(上一局被 reaper 按期限解冻之后又开了一局):作废只公开结果,不碰新局的冻结与锁。
TEST_F(PlayerBattleSettlementTest, CompletedVoidSettlementLeavesTheNextBattleFrozen)
{
    constexpr uint64_t kNextBattle = 9702;
    ASSERT_NE(kNextBattle, settlement.battle_id());
    auto& next = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    next.set_battle_id(kNextBattle);
    next.set_state(IN_BATTLE_STATE_FIGHTING);
    const auto nextBytes = next.SerializeAsString();
    const auto voided = VoidSettlementFor(playerId, settlement.battle_id());
    ASSERT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, voided.SerializeAsString()).kind);
    EXPECT_TRUE(PlayerBattleSystem::CompleteInboxSettlement(player, voided.SerializeAsString()));
    EXPECT_EQ(nextBytes, tlsEcs.actorRegistry.get<InBattleComp>(player).SerializeAsString()) << "新局的冻结原样保留";
    EXPECT_TRUE(gLockReleases.empty()) << "不删新局的锁";
    ASSERT_EQ(1, QueryResults().results_size()) << "作废结果照样公开";
}

// 作废放回这一局押着的道具(一个都不扣),别的局的预留原样留着(battle-item-reservation.md)。
TEST_F(PlayerBattleSettlementItemTest, InboxVoidSettlementReleasesOnlyThisBattlesHoldWithoutConsuming)
{
    tlsEcs.actorRegistry.emplace<PlayerItemHoldComp>(player); // 持久数据,生产里由加载创建
    ASSERT_NO_FATAL_FAILURE(GiveItem(kSettlementStackItem, 3));
    constexpr uint64_t kOtherBattle = 9703;
    ASSERT_NE(kOtherBattle, settlement.battle_id());
    ASSERT_EQ(kSuccess, BagService::PlaceHold(player, settlement.battle_id(), item_hold::ItemHoldKind::kBattle,
                                              {{kSettlementStackItem, 2}}, 1, 2));
    ASSERT_EQ(kSuccess, BagService::PlaceHold(player, kOtherBattle, item_hold::ItemHoldKind::kBattle,
                                              {{kSettlementStackItem, 1}}, 1, 2));
    const auto voided = VoidSettlementFor(playerId, settlement.battle_id());
    EXPECT_EQ(PlayerInboxExecKind::kApplied, PlayerBattleSystem::ApplyInboxSettlement(player, voided.SerializeAsString()).kind);
    EXPECT_EQ(3u, Inventory().GetTotalItemCount(kSettlementStackItem)) << "作废一个都不扣";
    const auto& holds = tlsEcs.actorRegistry.get<PlayerItemHoldComp>(player);
    ASSERT_EQ(1, holds.holds_size()) << "这一局的预留已释放";
    EXPECT_EQ(kOtherBattle, holds.holds(0).hold_id());
    EXPECT_EQ(2u, BagService::RemovableCount(player, Inventory(), kSettlementStackItem)) << "只剩别的局押着的那一瓶";
}

}  // namespace

// 捕获宠物沿正式 Inbox 结算落地，与本局金币、物品、HP 和水位一并提交。
class PlayerBattleCaptureSettlementTest : public PlayerBattleSettlementItemTest {
protected:
    void SetUp() override {
        PlayerBattleSettlementItemTest::SetUp();
        PetTableManager::Instance().Load();
        PetRuleTableManager::Instance().Load();
        AttributePoolTableManager::Instance().Load();
        AttributeDimensionTableManager::Instance().Load();
        tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
        tlsEcs.actorRegistry.emplace<LevelComp>(player).set_level(20);
        ASSERT_NE(nullptr, PetTableManager::Instance().FindByIdSilent(PetSystem::kStarterPetTableId).first);
        ASSERT_GT(PetSystem::AvailableCaptureSlots(player), 0u);
        settlement.add_captured_pet_table_ids(PetSystem::kStarterPetTableId);
    }
    PlayerPetComp& Pets() { return tlsEcs.actorRegistry.get<PlayerPetComp>(player); }
};

TEST_F(PlayerBattleCaptureSettlementTest, UnknownCaptureDefersEntireBatchWithoutGrantingFirstPet) {
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    settlement.add_captured_pet_table_ids(UINT32_MAX);
    ASSERT_NO_FATAL_FAILURE(ExpectInboxExchangeRejectedWithoutEffects(PlayerInboxExecKind::kDefer));
    EXPECT_EQ(0, Pets().pets_size());
}

TEST_F(PlayerBattleCaptureSettlementTest, FullPetCapacityDefersGoldHealthAndKillsTogether) {
    const uint32_t capacity = PetSystem::AvailableCaptureSlots(player);
    for (uint32_t i = 0; i < capacity; ++i) {
        auto* pet = Pets().add_pets();
        pet->set_pet_id(1000 + i); pet->set_pet_table_id(PetSystem::kStarterPetTableId); pet->set_level(1);
    }
    const auto before = Pets().SerializeAsString();
    ASSERT_NO_FATAL_FAILURE(ExpectInboxExchangeRejectedWithoutEffects(PlayerInboxExecKind::kDefer));
    EXPECT_EQ(before, Pets().SerializeAsString());
}

TEST_F(PlayerBattleCaptureSettlementTest, FullItemBagsDoNotCommitPreparedCapture) {
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    Inventory().SetCapacityForRestore(0); Temporary().SetCapacityForRestore(0);
    SetGained(kSettlementNonStackItem, 1);
    ASSERT_NO_FATAL_FAILURE(ExpectInboxExchangeRejectedWithoutEffects(PlayerInboxExecKind::kDefer));
    EXPECT_EQ(0, Pets().pets_size());
}

TEST_F(PlayerBattleCaptureSettlementTest, PersistedInboxReplayDoesNotMintCapturedPetAgain) {
    ScopedPreparedExchangeSegments segments; ASSERT_TRUE(segments.Install());
    ScopedCompositionInbox inbox;
    const auto confirmed = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    ASSERT_TRUE(confirmed.has_value());
    RoleAdmissionSystem::Dependencies dependencies;
    dependencies.now = [] { return RoleAdmissionSystem::Clock::time_point(std::chrono::milliseconds(gCompositionInboxNowMs)); };
    dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{"battle-sql-test-scene", "4242", 1}; };
    dependencies.confirmedAdmissions.push_back(*confirmed);
    RoleAdmissionSystem::ScopedDependencies proof(std::move(dependencies));
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player);
    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(1u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    ASSERT_EQ(1, Pets().pets_size());
    EXPECT_EQ(PetSystem::kStarterPetTableId, Pets().pets(0).pet_table_id());
    EXPECT_NE(0u, Pets().pets(0).pet_id());
    EXPECT_EQ(12u, CurrencySystem::GetBalance(player, kCurrencyGold));
    const auto persistedPets = Pets();
    const auto persistedLedger = tlsEcs.actorRegistry.get<PlayerInboxLedgerComp>(player);

    // 同次存档中的宠物与永久水位重载后，重复投递只能复述原结局。
    tlsEcs.playerList.erase(playerId); tlsEcs.actorRegistry.destroy(player);
    ASSERT_NO_FATAL_FAILURE(CreatePlayerEntity()); RegisterPlayer();
    tlsEcs.actorRegistry.emplace<PlayerPetComp>(player, persistedPets);
    tlsEcs.actorRegistry.emplace<PlayerInboxLedgerComp>(player, persistedLedger);
    gCompositionInboxNowMs += player_inbox_rules::kMinCheckGapMs + 1;
    PlayerInboxSystem::OnPlayerLanded(player); PlayerInboxSystem::Tick();
    ASSERT_EQ(2u, gCompositionInboxFetches.size());
    RespondWithBattleSettlement(gCompositionInboxFetches.back(), playerId, settlement, 10);
    // PlayerPetComp 含 map 字段，拷贝后 SerializeAsString 顺序不保证，用 MessageDifferencer 逐字段比对。
    EXPECT_TRUE(google::protobuf::util::MessageDifferencer::Equals(persistedPets, Pets()));
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, KillProgress());
}

// ============================================================================
// G1: 玩家平滑升级曲线 (1->85) + 全玩法经验/银两周软上限结算验证
// ============================================================================
class PlayerBattleProgressionTest : public PlayerBattleSettlementTest {
protected:
    struct ScopedProgressionTables {
        std::shared_ptr<const PlayerLevelExpTableManager::Snapshot> prevLevelExp;
        std::shared_ptr<const BattleProgressionRewardTableManager::Snapshot> prevRewards;
        std::shared_ptr<const BattleProgressionRuleTableManager::Snapshot> prevRules;
        ScopedProgressionTables() {
            prevLevelExp = PlayerLevelExpTableManager::Instance().CurrentSnapshot();
            prevRewards = BattleProgressionRewardTableManager::Instance().CurrentSnapshot();
            prevRules = BattleProgressionRuleTableManager::Instance().CurrentSnapshot();
            PlayerLevelExpTableManager::Instance().Load();
            BattleProgressionRewardTableManager::Instance().Load();
            BattleProgressionRuleTableManager::Instance().Load();
        }
        ~ScopedProgressionTables() {
            PlayerLevelExpTableManager::Instance().InstallSnapshot(prevLevelExp);
            BattleProgressionRewardTableManager::Instance().InstallSnapshot(prevRewards);
            BattleProgressionRuleTableManager::Instance().InstallSnapshot(prevRules);
        }
    };

    void SetUp() override {
        PlayerBattleSettlementTest::SetUp();
        tables = std::make_unique<ScopedProgressionTables>();
        ClassTableManager::Instance().Load();
        AttributePoolTableManager::Instance().Load();
        AttributeDimensionTableManager::Instance().Load();
        AttributeAllocRatioTableManager::Instance().Load();
        AttributeRuleTableManager::Instance().Load();
        PetTableManager::Instance().Load();
        PetRuleTableManager::Instance().Load();

        auto& lvl = tlsEcs.actorRegistry.get_or_emplace<LevelComp>(player);
        lvl.set_level(1);
        lvl.set_total_exp(0);
        tlsEcs.actorRegistry.get_or_emplace<PlayerUint32Comp>(player).set_class_(1);
        (void)tlsEcs.actorRegistry.get_or_emplace<PlayerAttributeComp>(player);
        auto& bags = tlsEcs.actorRegistry.get_or_emplace<PlayerBagsComp>(player);
        for (auto& bag : bags.bags) bag.SetPlayerGuid(playerId);
        PlayerAttributeSystem::InitializeOnLoad(player);

        // 重置默认 settlement，避免继承父类 12 显式金币污染 G1 银两断言。
        settlement.set_gold_gain(0);
        settlement.set_exp_gain(0);
        settlement.clear_defeated_monsters();
        settlement.set_player_team_index(0);
        settlement.set_total_rounds(4);
        settlement.set_manual_action_rounds(3);
        settlement.set_effective_combat_contribution(true);
    }

    void TearDown() override {
        GainBlockService::ClearAllGlobalBlocks();
        tables.reset();
        PlayerBattleSettlementTest::TearDown();
    }

    std::unique_ptr<ScopedProgressionTables> tables;
};

TEST_F(PlayerBattleProgressionTest, ExportedProgressionTablesPassStartupValidationAndMilestones) {
    EXPECT_TRUE(PlayerAttributeSystem::ValidateProgressionTables());
    const auto rows = PlayerAttributeSystem::LoadLevelExpRows();
    ASSERT_EQ(85u, rows.size());
    EXPECT_EQ(0u, rows[0].requiredTotalExp);       // Lv1
    EXPECT_EQ(900u, rows[3].requiredTotalExp);     // Lv4 (首胜 1000 EXP 直升 Lv4)
    EXPECT_EQ(4500u, rows[9].requiredTotalExp);    // Lv10
    EXPECT_EQ(20000u, rows[29].requiredTotalExp);  // Lv30
    EXPECT_EQ(70000u, rows[59].requiredTotalExp);  // Lv60
    EXPECT_EQ(210000u, rows[79].requiredTotalExp); // Lv80
    EXPECT_EQ(300000u, rows[84].requiredTotalExp); // Lv85
}

TEST_F(PlayerBattleProgressionTest, FirstPveSoloBossWinJumpsLv1ToLv4UpdatesPanelAndPet) {
    auto& petComp = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
    auto* pet = petComp.add_pets();
    pet->set_pet_id(5001);
    pet->set_pet_table_id(PetSystem::kStarterPetTableId);
    pet->set_level(1);

    settlement.set_match_mode(match::MATCH_MODE_PVE_SOLO);
    settlement.set_battle_difficulty(1);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));

    const auto& lvl = tlsEcs.actorRegistry.get<LevelComp>(player);
    EXPECT_EQ(4u, lvl.level());
    EXPECT_EQ(1000u, lvl.total_exp());
    EXPECT_EQ(600u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(4u, petComp.pets(0).level());

    AttributePanelInfo panel;
    ASSERT_EQ(kSuccess, PlayerAttributeSystem::BuildPanel(player, panel));
    EXPECT_EQ(4u, panel.level());
    EXPECT_EQ(1000u, panel.total_exp());
    EXPECT_EQ(100u, panel.current_level_exp());
    EXPECT_EQ(500u, panel.next_level_exp());
    EXPECT_FALSE(panel.is_max_level());

    ASSERT_EQ(1, Results().entries_size());
    const auto& res = Results().entries(0);
    EXPECT_EQ(1u, res.level_before());
    EXPECT_EQ(4u, res.level_after());
    EXPECT_EQ(1000u, res.exp_gain());
    ASSERT_EQ(1, res.currencies_size());
    EXPECT_EQ(static_cast<uint32_t>(kCurrencyGold), res.currencies(0).currency_type());
    EXPECT_EQ(600u, res.currencies(0).amount());
    EXPECT_EQ(1000u, res.total_exp_after());
    EXPECT_EQ(1400u, res.next_level_total_exp());
    EXPECT_FALSE(res.battle_silver_diminished());
}

TEST_F(PlayerBattleProgressionTest, IsolatedPvpTeamWinGrantsProgressionWithoutBattleDamage) {
    const uint32_t hpBefore = tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health();
    const uint32_t mpBefore = tlsEcs.actorRegistry.get<BaseAttributesComp>(player).mana();

    settlement.set_match_mode(match::MATCH_MODE_PVP_TEAM);
    settlement.set_use_free_preset(true);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    settlement.set_health(1);
    settlement.set_mana(0);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));

    const auto& lvl = tlsEcs.actorRegistry.get<LevelComp>(player);
    EXPECT_EQ(4u, lvl.level());
    EXPECT_EQ(1300u, lvl.total_exp());
    EXPECT_EQ(1000u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_GE(tlsEcs.actorRegistry.get<BaseAttributesComp>(player).health(), hpBefore);
    EXPECT_GE(tlsEcs.actorRegistry.get<BaseAttributesComp>(player).mana(), mpBefore);
    ASSERT_EQ(1, Results().entries_size());
    EXPECT_EQ(1300u, Results().entries(0).exp_gain());
    ASSERT_EQ(1, Results().entries(0).currencies_size());
    EXPECT_EQ(1000u, Results().entries(0).currencies(0).amount());
    EXPECT_EQ(4u, Results().entries(0).level_after());
}

TEST_F(PlayerBattleProgressionTest, UnqualifiedPvpLossChallengeAndFestivalBeastGrantZero) {
    // 1. 不达标 PVP 负（回合不足 3）
    settlement.set_battle_id(8101);
    settlement.set_match_mode(match::MATCH_MODE_5V5);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_B_WIN);
    settlement.set_total_rounds(2);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(0u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));

    // 2. 切磋胜局恒为 0
    settlement.set_battle_id(8102);
    settlement.set_match_mode(match::MATCH_MODE_PVP_CHALLENGE);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    settlement.set_total_rounds(5);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(0u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));

    // 3. 瑞兽迎春关闭普通经验与银两（纯规则硬拒 + 结算分支跳过）
    {
        BattleSettlementData fb = settlement;
        fb.set_battle_id(8103);
        fb.set_match_mode(match::MATCH_MODE_PVE_TEAM);
        fb.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
        fb.mutable_festival_beast()->set_activity_instance_id(99);
        uint32_t lm = 0, diff = 0, tier = 0;
        EXPECT_FALSE(battleprogression::ResolveBattleLookupKey(fb, lm, diff, tier));
        BattleEconomyLedger cur, cand;
        battleprogression::BattleProgressionDelta fbDelta;
        battleprogression::WeeklySilverRule rule;
        ASSERT_TRUE(PlayerAttributeSystem::LoadWeeklySilverRule(rule));
        battleprogression::PrepareEconomyLedger(cur, 1000, fb, 0, 0,
            PlayerAttributeSystem::LoadBattleProgressionRewards(), &rule, cand, fbDelta);
        EXPECT_EQ(0u, fbDelta.expGain);
        EXPECT_EQ(0u, fbDelta.silverGain);
    }

    // 4. 达标 5V5 负局给安慰奖励 (+800 EXP, +500 银两，对应 BattleProgressionReward 表第 10 行)
    settlement.set_battle_id(8104);
    settlement.set_match_mode(match::MATCH_MODE_5V5);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_B_WIN);
    settlement.set_total_rounds(4);
    settlement.set_manual_action_rounds(2);
    settlement.set_effective_combat_contribution(true);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(800u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(500u, CurrencySystem::GetBalance(player, kCurrencyGold));
}

TEST_F(PlayerBattleProgressionTest, GuildWarGrantsExpOnlyWithZeroSilver) {
    settlement.set_battle_id(8201);
    settlement.set_match_mode(match::MATCH_MODE_GUILD_WAR_PVP);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(800u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).battle_economy().battle_silver_this_week());

    settlement.set_battle_id(8202);
    settlement.set_match_mode(match::MATCH_MODE_GUILD_WAR_SIEGE);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(1300u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
}

// 万法同源（技能克隆）公共场的奖励与物法易势 5V5 同一口径：胜局和达标负局都有经验、银两。
TEST_F(PlayerBattleProgressionTest, SkillCloneGrantsExpAndSilverLikePolarity) {
    settlement.set_match_mode(match::MATCH_MODE_SKILL_CLONE);
    settlement.set_use_free_preset(true);
    settlement.set_battle_id(8251);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(1300u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(1000u, CurrencySystem::GetBalance(player, kCurrencyGold));

    settlement.set_battle_id(8252);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_B_WIN);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(1300u + 800u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(1000u + 500u, CurrencySystem::GetBalance(player, kCurrencyGold));
}

// 少一行奖励，结算不会报错，只是那种局白打；表校验必须在启动和热更时拦下来。
TEST_F(PlayerBattleProgressionTest, TableValidationRejectsAModeWithoutItsRewardRow) {
    auto withoutSkillCloneLoss = std::make_shared<BattleProgressionRewardTableManager::Snapshot>();
    for (const auto& row : BattleProgressionRewardTableManager::Instance().FindAll().data()) {
        if (row.match_mode() == match::MATCH_MODE_SKILL_CLONE &&
            row.outcome_tier() == battleprogression::kOutcomeTierQualifiedNonWin) {
            continue;
        }
        *withoutSkillCloneLoss->data.add_data() = row;
    }
    BattleProgressionRewardTableManager::Instance().InstallSnapshot(withoutSkillCloneLoss);
    EXPECT_FALSE(PlayerAttributeSystem::ValidateProgressionTables());
}

// 五行幻境胜局按 PVE 能评出材料份数，但一份都不入账，战果里也就不能写，否则结算横幅会显示没到手的材料。
TEST_F(PlayerBattleProgressionTest, WuxingTowerWinRecordsNoMaterialUnitsBecauseNoneAreCredited) {
    settlement.set_battle_id(8261);
    settlement.set_match_mode(match::MATCH_MODE_PVE_SOLO);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    settlement.mutable_tower_settlement()->set_floor(1);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(1000u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(0u, tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).material_reward().available_units());
    ASSERT_EQ(1, Results().entries_size());
    EXPECT_EQ(0u, Results().entries(0).material_credit_units_added());
}

TEST_F(PlayerBattleProgressionTest, WeeklySilverCapSplitsAcrossSoftCapAndClampsAtHardCapWhileExpFull) {
    battleprogression::WeeklySilverRule rule;
    ASSERT_TRUE(PlayerAttributeSystem::LoadWeeklySilverRule(rule));
    const auto rewards = PlayerAttributeSystem::LoadBattleProgressionRewards();

    // 1. 跨 30,000 软上限精确拆分：已有 29,500 + 原始 1,000 -> 500 满额 + 500*20% = 600，账本到 30,100。
    auto& economy = *tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).mutable_battle_economy();
    economy.set_week_starts_at_ms(std::numeric_limits<uint64_t>::max() - 10);
    economy.set_battle_silver_this_week(29500);
    settlement.set_battle_id(8301);
    settlement.set_match_mode(match::MATCH_MODE_PVE_TEAM);
    settlement.set_battle_difficulty(2); // 1300 EXP, 1000 silver
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(1300u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(600u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(30100u, tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).battle_economy().battle_silver_this_week());
    ASSERT_EQ(1, Results().entries_size());
    EXPECT_TRUE(Results().entries(0).battle_silver_diminished());

    // 2. 逼近 45,000 硬封顶：已有 44,900 + 原始 1,000 (衰减后 200，受余量 100 截断) -> 实得 100，再胜实得 0 但经验仍满额。
    tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).mutable_battle_economy()->set_battle_silver_this_week(44900);
    settlement.set_battle_id(8302);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(2600u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(700u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(45000u, tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).battle_economy().battle_silver_this_week());

    settlement.set_battle_id(8303);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(3900u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(700u, CurrencySystem::GetBalance(player, kCurrencyGold));

    // 3. 纯规则跨周清零与抗时钟回拨验证
    BattleEconomyLedger cur;
    cur.set_week_starts_at_ms(2000);
    cur.set_battle_silver_this_week(45000);
    BattleEconomyLedger candRollback;
    battleprogression::BattleProgressionDelta deltaRollback;
    battleprogression::PrepareEconomyLedger(cur, 1000, settlement, 0, 0, rewards, &rule, candRollback, deltaRollback);
    EXPECT_EQ(2000u, candRollback.week_starts_at_ms());
    EXPECT_EQ(0u, deltaRollback.silverGain);

    BattleEconomyLedger candNewWeek;
    battleprogression::BattleProgressionDelta deltaNewWeek;
    battleprogression::PrepareEconomyLedger(cur, 3000, settlement, 0, 0, rewards, &rule, candNewWeek, deltaNewWeek);
    EXPECT_EQ(3000u, candNewWeek.week_starts_at_ms());
    EXPECT_EQ(1000u, deltaNewWeek.silverGain);
    EXPECT_EQ(1000u, candNewWeek.battle_silver_this_week());
    EXPECT_FALSE(deltaNewWeek.silverDiminished);
}

TEST_F(PlayerBattleProgressionTest, BlockedGoldSkipsSilverWithoutConsumingWeeklyCap) {
    ASSERT_EQ(kSuccess, CurrencySystem::BlockCurrency(player, kCurrencyGold));
    settlement.set_battle_id(8401);
    settlement.set_match_mode(match::MATCH_MODE_PVE_SOLO);
    settlement.set_battle_difficulty(1);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(1000u, tlsEcs.actorRegistry.get<LevelComp>(player).total_exp());
    EXPECT_EQ(4u, tlsEcs.actorRegistry.get<LevelComp>(player).level());
    EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(0u, tlsEcs.actorRegistry.get<ClientRequestLedgerComp>(player).battle_economy().battle_silver_this_week());
}

TEST_F(PlayerBattleProgressionTest, MixedVersionAndGmHighLevelNeverDowngradeOnExpGain) {
    const auto rows = PlayerAttributeSystem::LoadLevelExpRows();

    // 1. 混版本超上限携带档 (stored=90 > 85) 不降级
    battleprogression::LevelProgressResult mixed;
    ASSERT_TRUE(battleprogression::ResolveLevelForExp(90, 0, 1000, rows, mixed));
    EXPECT_EQ(90u, mixed.storedLevelAfter);
    EXPECT_EQ(85u, mixed.levelAfter);
    EXPECT_FALSE(mixed.leveledUp);
    EXPECT_EQ(1000u, mixed.totalExpAfter);

    // 2. GM 调 60 级但 total_exp=0 的号，打赢一局得 1000 EXP 绝不回退到 Lv4
    auto& lvl = tlsEcs.actorRegistry.get<LevelComp>(player);
    lvl.set_level(60);
    lvl.set_total_exp(0);
    settlement.set_battle_id(8501);
    settlement.set_match_mode(match::MATCH_MODE_PVE_SOLO);
    settlement.set_battle_difficulty(1);
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    ASSERT_TRUE(PlayerBattleSettlementTestAccess::Apply(player, settlement));
    EXPECT_EQ(60u, lvl.level());
    EXPECT_EQ(1000u, lvl.total_exp());
    AttributePanelInfo panel;
    ASSERT_EQ(kSuccess, PlayerAttributeSystem::BuildPanel(player, panel));
    EXPECT_EQ(0u, panel.current_level_exp()); // 防止无符号下溢
}

TEST_F(PlayerBattleProgressionTest, BattleSilverRolloverPoolAccumulatesUpToThreeWeeksAndCapsFreshAccount) {
    battleprogression::WeeklySilverRule rule{30000, 2000, 45000};
    const auto rewards = PlayerAttributeSystem::LoadBattleProgressionRewards();
    settlement.set_battle_id(8601);
    settlement.set_match_mode(match::MATCH_MODE_PVE_SOLO);
    settlement.set_battle_difficulty(2); // 困难 PVE 胜 1000 银两
    settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);

    const uint64_t w1 = 10ULL * battleprogression::kWeekMs;
    BattleEconomyLedger cur;
    BattleEconomyLedger cand1;
    battleprogression::BattleProgressionDelta d1;
    // 1. 新号首周初始化为单周 30k/45k（防新号首日 3 倍爆发）。
    battleprogression::PrepareEconomyLedger(cur, w1, settlement, 0, 0, rewards, &rule, cand1, d1);
    EXPECT_EQ(30000u, cand1.silver_rollover_soft_cap());
    EXPECT_EQ(45000u, cand1.silver_rollover_hard_cap());
    EXPECT_EQ(30000u, d1.weeklySilverSoftCap);
    EXPECT_EQ(1000u, cand1.battle_silver_this_week());

    // 2. 第 1 周仅用 10,000（结余 20,000 软 / 35,000 硬），第 2 周回归滚存至 50,000 / 80,000。
    cand1.set_battle_silver_this_week(10000);
    BattleEconomyLedger cand2;
    battleprogression::BattleProgressionDelta d2;
    battleprogression::PrepareEconomyLedger(cand1, w1 + battleprogression::kWeekMs, settlement, 0, 0, rewards, &rule, cand2, d2);
    EXPECT_EQ(50000u, cand2.silver_rollover_soft_cap());
    EXPECT_EQ(80000u, cand2.silver_rollover_hard_cap());
    EXPECT_EQ(50000u, d2.weeklySilverSoftCap);
    EXPECT_EQ(1000u, d2.silverGain);
    EXPECT_FALSE(d2.silverDiminished);

    // 3. 离开 10 周回归：严格封顶 3 周 = 90,000 软上限 / 135,000 硬封顶。
    BattleEconomyLedger cand10;
    battleprogression::BattleProgressionDelta d10;
    battleprogression::PrepareEconomyLedger(cand2, w1 + 11ULL * battleprogression::kWeekMs, settlement, 0, 0, rewards, &rule, cand10, d10);
    EXPECT_EQ(90000u, cand10.silver_rollover_soft_cap());
    EXPECT_EQ(135000u, cand10.silver_rollover_hard_cap());
    EXPECT_EQ(90000u, d10.weeklySilverSoftCap);
}
