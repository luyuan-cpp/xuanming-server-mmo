// V1 装备 5 档品相、只升不降打磨保底、重铸继承、防染毒绑定、率土式分卷宗技能制书与主城原子代打单测。
#include <gtest/gtest.h>
#include <muduo/net/EventLoop.h>

#include <algorithm>
#include <array>
#include <chrono>
#include <cstdint>
#include <functional>
#include <map>
#include <optional>
#include <string>
#include <utility>
#include <vector>

#include "core/type_define/player_guid_comp.h"
#include "engine/core/time/system/time.h"
#include "localization/server_text_ids.h"
#include "modules/bag/bag_service.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "modules/gain_block/gain_block_service.h"
#include "modules/id_segment/guid_segment_registry.h"
#include "network/node_utils.h"
#include "player/comp/player_frozen_comp.h"
#include "player/comp/player_ownership_comp.h"
#include "player/system/client_request_ledger.h"
#include "player/system/equip_attribute_rules.h"
#include "player/system/equip_craft_quality_rules.h"
#include "player/system/merged_zones.h"
#include "player/system/player_craft.h"
#include "player/system/player_equip.h"
#include "player/system/player_equipment_v1.h"
#include "player/system/player_mail_outbox.h"
#include "player/system/player_pet.h"
#include "player/system/player_skill.h"
#include "player/system/player_support_effects.h"
#include "player/system/proxy_stall_for_request.h"
#include "player/system/team_roster_for_request.h"
#include "proto/common/base/node.pb.h"
#include "proto/common/component/actor_attribute_state_comp.pb.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/currency_comp.pb.h"
#include "proto/common/component/equipment_effects.pb.h"
#include "proto/common/component/player_attribute_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_craft_comp.pb.h"
#include "proto/common/component/player_item_gain_block_comp.pb.h"
#include "proto/common/component/player_mail_outbox_comp.pb.h"
#include "proto/common/component/player_pet_comp.pb.h"
#include "proto/common/component/player_skill_comp.pb.h"
#include "proto/common/component/support_effects.pb.h"
#include "proto/common/component/team_comp.pb.h"
#include "proto/mail/mail_admin.pb.h"
#include "proto/scene/player_bag.pb.h"
#include "proto/scene/player_skill.pb.h"
#include "services/battle/system/support_effect_rules.h"
#include "table/code/attributeallocratio_table.h"
#include "table/code/attributedimension_table.h"
#include "table/code/attributepool_table.h"
#include "table/code/attributerule_table.h"
#include "table/code/class_table.h"
#include "table/code/equipaffixpool_table.h"
#include "table/code/equipaffixquality_table.h"
#include "table/code/equipaffixrule_table.h"
#include "table/code/equipartifact_table.h"
#include "table/code/equipattribute_table.h"
#include "table/code/equipattributecap_table.h"
#include "table/code/equipenhance_table.h"
#include "table/code/equipgem_table.h"
#include "table/code/equipgemsocket_table.h"
#include "table/code/equipslot_table.h"
#include "table/code/equipv1affix_table.h"
#include "table/code/item_table.h"
#include "table/code/pet_table.h"
#include "table/code/petrule_table.h"
#include "table/code/skill_table.h"
#include "table/code/skillscrollcraft_table.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/equip_error_tip.pb.h"
#include "table/proto/tip/skill_error_tip.pb.h"
#include "thread_context/ecs_context.h"

namespace {
constexpr Guid kBuyerId = 910001;
constexpr Guid kMasterId = 910002;
constexpr uint32_t kForgeMat = 3001;

bool ArmSegment(GuidKind kind, const std::string& name, uint64_t first, uint64_t last) {
    auto& client = tlsGuidSegmentRegistry.Get(kind);
    client.Reset();
    GuidSegmentClient::Options options;
    options.mixIds = false;
    options.kindName = name;
    options.initialStep = 100000;
    if (!client.Enable(options, [](const std::string&, uint32_t) { return true; },
        [](GuidSegmentClient::TimerKind, double, std::function<void()>) {}, [] { return 0.0; })) return false;
    client.Warm();
    client.OnResponse(0, first, last);
    return client.IsReady();
}

bool ArmItemSegment(uint64_t first = 5800000, uint64_t last = 5900000) {
    return ArmSegment(GuidKind::kItem, "item", first, last);
}

uint32_t gForcedQualityRoll = 0;
uint32_t FixedQualityRoll(uint32_t) { return gForcedQualityRoll; }

uint32_t gForcedCraftRoll = 0;
uint32_t FixedCraftRoll(uint32_t) { return gForcedCraftRoll; }

bool DummyPersist(entt::entity) { return true; }
bool FailPersist(entt::entity) { return false; }

class PlayerCraftQualityTest : public testing::Test {
protected:
    static void LoadAllTables() {
        ItemTableManager::Instance().Load();
        EquipV1AffixTableManager::Instance().Load();
        EquipAffixQualityTableManager::Instance().Load();
        EquipArtifactTableManager::Instance().Load();
        EquipSlotTableManager::Instance().Load();
        EquipAttributeTableManager::Instance().Load();
        EquipAttributeCapTableManager::Instance().Load();
        EquipAffixPoolTableManager::Instance().Load();
        EquipAffixRuleTableManager::Instance().Load();
        EquipEnhanceTableManager::Instance().Load();
        EquipGemTableManager::Instance().Load();
        EquipGemSocketTableManager::Instance().Load();
        ClassTableManager::Instance().Load();
        AttributeDimensionTableManager::Instance().Load();
        AttributePoolTableManager::Instance().Load();
        AttributeRuleTableManager::Instance().Load();
        AttributeAllocRatioTableManager::Instance().Load();
        SkillTableManager::Instance().Load();
        SkillScrollCraftTableManager::Instance().Load();
        PetTableManager::Instance().Load();
        PetRuleTableManager::Instance().Load();
        PlayerEquipmentV1System::InvalidateRulesCacheForTest();
    }

    entt::entity SpawnPlayer(Guid playerId, const std::string& name, uint64_t gold) {
        const auto entity = tlsEcs.actorRegistry.create();
        tlsEcs.actorRegistry.emplace<PlayerGuidComp>(entity, playerId);
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(entity).epoch = 5;
        auto& bags = tlsEcs.actorRegistry.emplace<PlayerBagsComp>(entity);
        for (auto& bag : bags.bags) bag.SetPlayerGuid(playerId);
        tlsEcs.actorRegistry.emplace<ClientRequestLedgerComp>(entity);
        tlsEcs.actorRegistry.emplace<PlayerCraftComp>(entity);
        tlsEcs.actorRegistry.emplace<PlayerMailOutboxComp>(entity);
        tlsEcs.actorRegistry.emplace<PlayerItemGainBlockComp>(entity);
        tlsEcs.actorRegistry.emplace<LevelComp>(entity).set_level(80);
        auto& uint32s = tlsEcs.actorRegistry.emplace<PlayerUint32Comp>(entity);
        uint32s.set_class_(1);
        tlsEcs.actorRegistry.emplace<PlayerProfileComp>(entity).set_name(name);
        tlsEcs.actorRegistry.emplace<PlayerSkillListComp>(entity);
        tlsEcs.actorRegistry.emplace<PlayerPetComp>(entity);
        auto& base = tlsEcs.actorRegistry.emplace<BaseAttributesComp>(entity);
        base.set_health(1000);
        base.set_mana(500);
        tlsEcs.actorRegistry.emplace<PlayerAttributeComp>(entity);
        tlsEcs.actorRegistry.emplace<DerivedAttributesComp>(entity);
        auto& currency = tlsEcs.actorRegistry.emplace<CurrencyComp>(entity);
        for (uint32_t kind = 0; kind < kCurrencyMax; ++kind) currency.add_values(0);
        currency.set_values(kCurrencyGold, gold);
        tlsEcs.actorRegistry.emplace<PlayerCurrencyComp>(entity);
        EXPECT_TRUE(tlsEcs.playerList.emplace(playerId, entity).second);
        return entity;
    }

    void SetUp() override {
        LoadAllTables();
        ASSERT_TRUE(ArmItemSegment());
        ASSERT_TRUE(ArmSegment(GuidKind::kTxLog, "txlog", 6800000, 6900000));
        PlayerCraftSystem::ClearProxyStallDirectoryForTest();
        // 内存里的摊位目录(生产是控制集群 Redis 上每区一张 Hash):写出口当场写下并确认,读出口当场读回。
        PlayerCraftSystem::SetProxyStallDirectoryWriterForTest(
            [this](const PlayerCraftSystem::ProxyStallWrite& write, PlayerCraftSystem::ProxyStallWriteDone written) {
                auto& directory = directoriesOnRedis[write.zoneId];
                if (!write.stallBytes.has_value()) {
                    directory.erase(write.masterId);
                } else if (write.onlyIfAbsent) {
                    directory.try_emplace(write.masterId, *write.stallBytes);
                } else {
                    directory[write.masterId] = *write.stallBytes;
                }
                written(true);
                return true;
            });
        PlayerCraftSystem::SetProxyStallDirectoryReaderForTest(
            [this](uint32_t zoneId, uint64_t masterId, PlayerCraftSystem::ProxyStallReadDone answered) {
                ++directoryReads;
                std::optional<CraftProxyStallInfo> stall;
                const auto& directory = directoriesOnRedis[zoneId];
                if (const auto entry = directory.find(masterId); entry != directory.end()) {
                    EXPECT_TRUE(stall.emplace().ParseFromString(entry->second));
                }
                answered(true, std::move(stall));
                return true;
            });
        mailSenderConfigured = true;
        mailNowMs = 10000;
        nextMailId = 500;
        sentMailRequests.clear();
        PlayerMailOutboxSystem::Dependencies deps;
        deps.senderConfigured = [this] { return mailSenderConfigured; };
        deps.isDurable = [](entt::entity, uint64_t) { return true; };
        deps.requestSave = [](entt::entity, const char*) {};
        deps.nowMs = [this] { return mailNowMs; };
        deps.send = [this](uint64_t ownerId, const MailOutboxEntry& entry, PlayerMailOutboxSystem::SendDone done) {
            mailpb::SendMailRequest req;
            if (!PlayerMailOutboxSystem::BuildSendRequest(ownerId, entry, req)) {
                return PlayerMailOutboxSystem::SendStart::kInvalidEntry;
            }
            sentMailRequests.push_back(req);
            pendingMailDone.push_back(std::move(done));
            return PlayerMailOutboxSystem::SendStart::kSent;
        };
        PlayerMailOutboxSystem::SetDependenciesForTest(std::move(deps));
        InstallReputationLedger();
        PlayerEquipmentV1System::SetPersistForTest(&DummyPersist);
        PlayerCraftSystem::SetPersistForTest(&DummyPersist);
        PlayerEquipmentV1System::SetQualityRollForTest(&FixedQualityRoll);
        PlayerCraftSystem::SetCraftRollForTest(&FixedCraftRoll);
        PlayerCraftSystem::SetCraftUnlockGateForTest(true);
        gForcedQualityRoll = 0;
        gForcedCraftRoll = 0;
        buyer = SpawnPlayer(kBuyerId, "侠客甲", 50000);
        master = SpawnPlayer(kMasterId, "欧冶子", 1000);
    }

    void TearDown() override {
        PlayerMailOutboxSystem::SetDependenciesForTest({});
        PlayerCraftSystem::SetProxyReputationLedgerForTest({});
        PlayerCraftSystem::SetProxyStallDirectoryWriterForTest({}); // 用例装的内存写出口捕获了用例的局部变量,先换回去
        PlayerCraftSystem::SetProxyStallDirectoryReaderForTest({});
        PlayerCraftSystem::ClearProxyStallDirectoryForTest();
        tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Reset();
        PlayerEquipmentV1System::SetPersistForTest(nullptr);
        PlayerCraftSystem::SetPersistForTest(nullptr);
        PlayerEquipmentV1System::SetQualityRollForTest(nullptr);
        PlayerCraftSystem::SetCraftRollForTest(nullptr);
        PlayerCraftSystem::SetCraftUnlockGateForTest(true);
        for (const auto id : {kBuyerId, kMasterId}) tlsEcs.playerList.erase(id);
        for (const auto e : {buyer, master}) {
            if (tlsEcs.actorRegistry.valid(e)) tlsEcs.actorRegistry.destroy(e);
        }
        LoadAllTables();
    }

    void FlushOutboxDeliveries() {
        for (int i = 0; i < 16; ++i) {
            const std::size_t before = pendingMailDone.size();
            mailNowMs += 1000;
            PlayerMailOutboxSystem::TickAt(mailNowMs);
            if (pendingMailDone.size() == before) break;
            auto callbacks = std::move(pendingMailDone);
            pendingMailDone.clear();
            for (auto& cb : callbacks) {
                cb(PlayerMailOutboxSystem::SendOutcome{true, 0, ++nextMailId});
            }
        }
    }

    // 内存里的摊位目录(区号 -> masterId -> 序列化的 CraftProxyStallInfo),SetUp 里接到目录的读写出口上。
    // directoryOnRedis 是 0 区那一份:单测没装节点信息时,本节点的区号就是 0。
    std::map<uint32_t, std::map<uint64_t, std::string>> directoriesOnRedis;
    std::map<uint64_t, std::string>& directoryOnRedis = directoriesOnRedis[0];
    int directoryReads{0};
    bool mailSenderConfigured{true};
    uint64_t mailNowMs{10000};
    uint64_t nextMailId{500};
    std::vector<mailpb::SendMailRequest> sentMailRequests;
    std::vector<PlayerMailOutboxSystem::SendDone> pendingMailDone;

    // 口碑待回账台账的内存实现(r2-craft#4),每区一份:字段名同 Redis(<id>:o 等)。取走在调用时就从台账删掉(同脚本在 Redis
    // 上执行),deferReputationTakes 为 true 时应答压住,由用例手动放出(模拟应答迟到)。不带区号的两个名字是 0 区那一份。
    std::map<uint32_t, std::map<std::string, int64_t>> reputationCountersByZone;
    std::map<uint32_t, std::map<uint64_t, std::string>> reputationBuyersByZone;
    std::map<std::string, int64_t>& reputationCounters = reputationCountersByZone[0];
    std::map<uint64_t, std::string>& reputationBuyers = reputationBuyersByZone[0];
    bool deferReputationTakes{false};
    std::vector<std::function<void()>> deferredReputationTakes;
    // 热榜小时桶的内存实现(设计稿 §2.6),每区一份:键 (UTC 小时序号, 宗师) -> (单数, 极品数)。读取按 [最新小时 - 23, 最新小时]
    // 求和,与生产的求和脚本同口径;hotReadUnknown 为 true 时模拟应答不明。
    using HotBuckets = std::map<std::pair<uint64_t, uint64_t>, std::pair<uint32_t, uint32_t>>;
    std::map<uint32_t, HotBuckets> hotBucketsByZone;
    HotBuckets& hotBuckets = hotBucketsByZone[0];
    bool hotReadUnknown{false};

    void InstallReputationLedger() {
        PlayerCraftSystem::ProxyReputationLedger ledger;
        ledger.add = [this](uint32_t zoneId, uint64_t masterId, const char* suffix, int64_t delta) {
            reputationCountersByZone[zoneId][std::to_string(masterId) + suffix] += delta;
        };
        ledger.addHot = [this](uint32_t zoneId, uint64_t masterId, uint64_t hourIndex, uint32_t orders, uint32_t supreme) {
            auto& bucket = hotBucketsByZone[zoneId][{hourIndex, masterId}];
            bucket.first += orders;
            bucket.second += supreme;
        };
        ledger.readHot = [this](uint32_t zoneId, uint64_t newestHour, PlayerCraftSystem::ProxyHotReadDone done) {
            if (hotReadUnknown) {
                done(std::nullopt);
                return true;
            }
            PlayerCraftSystem::ProxyHotTotals totals;
            for (const auto& [bucket, counts] : hotBucketsByZone[zoneId]) {
                const uint64_t hourIndex = bucket.first;
                if (hourIndex <= newestHour && hourIndex + 24u > newestHour) {
                    totals[bucket.second].first += counts.first;
                    totals[bucket.second].second += counts.second;
                }
            }
            done(totals);
            return true;
        };
        ledger.setLastBuyer = [this](uint32_t zoneId, uint64_t masterId, const std::string& buyerName) {
            if (!buyerName.empty()) reputationBuyersByZone[zoneId][masterId] = buyerName;
        };
        ledger.take = [this](uint32_t zoneId, uint64_t masterId, PlayerCraftSystem::ProxyReputationTakeDone done) {
            const std::string id = std::to_string(masterId);
            auto& counters = reputationCountersByZone[zoneId];
            auto& buyers = reputationBuyersByZone[zoneId];
            const auto takeField = [&](const char* suffix) {
                const auto it = counters.find(id + suffix);
                if (it == counters.end()) return int64_t{0};
                const int64_t value = std::max<int64_t>(it->second, 0);
                counters.erase(it);
                return value;
            };
            PlayerCraftSystem::TakenProxyReputation taken;
            taken.orders = static_cast<uint32_t>(takeField(":o"));
            taken.supreme = static_cast<uint32_t>(takeField(":s"));
            taken.rare = static_cast<uint32_t>(takeField(":r"));
            taken.netGold = static_cast<uint64_t>(takeField(":g"));
            if (const auto buyerIt = buyers.find(masterId); buyerIt != buyers.end()) {
                taken.lastBuyer = buyerIt->second;
                buyers.erase(buyerIt);
            }
            if (deferReputationTakes) {
                deferredReputationTakes.push_back([done = std::move(done), taken] { done(taken); });
            } else {
                done(taken);
            }
            return true;
        };
        PlayerCraftSystem::SetProxyReputationLedgerForTest(std::move(ledger));
    }

    Bag& InventoryOf(entt::entity e) { return tlsEcs.actorRegistry.get<PlayerBagsComp>(e).bags[kInventory]; }

    // 入口现读目录的替身:照生产入口的做法(scene_handler.cpp HoldForReadsBeforeDispatch)现读一次目录里这名宗师的条目,
    // 调用方把它装进 ProxyStallForRequest 再下单。空 = 目录里没有他。读出口答不上来(用例把它换成不通的)时判失败。
    std::optional<CraftProxyStallInfo> ReadDirectoryEntry(uint64_t masterId) {
        std::optional<CraftProxyStallInfo> entry;
        bool directoryAnswered = false;
        PlayerCraftSystem::ReadProxyStallForRequest(
            masterId, [&entry, &directoryAnswered](bool answered, std::optional<CraftProxyStallInfo> stall) {
                directoryAnswered = answered;
                entry = std::move(stall);
            });
        EXPECT_TRUE(directoryAnswered);
        return entry;
    }

    void GrantItem(entt::entity e, uint32_t configId, uint32_t count, bool bound) {
        InitItemParam param;
        param.itemPBComp.set_item_id(kInvalidGuid);
        param.itemPBComp.set_config_id(configId);
        param.itemPBComp.set_size(count);
        param.itemPBComp.set_bound(bound);
        ASSERT_EQ(kSuccess, BagService::AddItem(e, InventoryOf(e), param));
    }

    CommitEquipmentCraftResponse CommitEquip(entt::entity e, const EquipmentCraftChoice& choice, uint64_t keyOverride = 0) {
        GetEquipmentCraftRulesResponse rules;
        EXPECT_EQ(kSuccess, PlayerEquipmentV1System::GetRules(e, rules));
        CommitEquipmentCraftRequest req;
        *req.mutable_choice() = choice;
        req.set_rules_fingerprint(rules.rules_fingerprint());
        req.set_expected_forge_revision(rules.forge_revision());
        req.set_client_request_id(keyOverride != 0 ? keyOverride : ++nextKey);
        // 像客户端那样提交玩家确认过的预览:找宗师代打时带上预览报出的每手代打费,作为愿付上限。
        if (choice.proxy_master_player_id() != 0) {
            PreviewEquipmentCraftRequest previewReq;
            *previewReq.mutable_choice() = choice;
            PreviewEquipmentCraftResponse previewResp;
            if (PlayerEquipmentV1System::Preview(e, previewReq, previewResp) == kSuccess) {
                req.set_max_proxy_fee_gold(previewResp.preview().proxy_fee_gold());
            }
        }
        CommitEquipmentCraftResponse resp;
        PlayerEquipmentV1System::Commit(e, req, resp);
        return resp;
    }

    Guid ForgeAndInstall(entt::entity e, uint32_t equipConfigId, uint32_t slot, uint32_t affixId,
                         uint32_t forcedRollBps) {
        EquipmentCraftChoice create;
        create.set_operation(EquipmentCraftChoice::CREATE_ITEM);
        create.set_config_id(equipConfigId);
        const auto created = CommitEquip(e, create);
        EXPECT_EQ(CommitEquipmentCraftResponse::APPLIED, created.outcome()) << created.DebugString();

        gForcedQualityRoll = forcedRollBps;
        EquipmentCraftChoice install;
        install.set_operation(EquipmentCraftChoice::INSTALL_AFFIX);
        install.set_item_id(created.item_id());
        install.set_affix_slot(slot);
        install.set_affix_id(affixId);
        const auto installed = CommitEquip(e, install);
        EXPECT_EQ(CommitEquipmentCraftResponse::APPLIED, installed.outcome()) << installed.DebugString();
        return created.item_id();
    }

    entt::entity buyer{entt::null};
    entt::entity master{entt::null};
    uint64_t nextKey{900000};
};

TEST(EquipCraftQualityRulesTest, PureScalingPityMasteryAndProxyTaxAreExact) {
    // 800/400/300/200 乘 80/85/90/95/100 全部精确整除。
    EXPECT_EQ(640u, equipcraft::ScaleValueByQuality(800, 80));
    EXPECT_EQ(680u, equipcraft::ScaleValueByQuality(800, 85));
    EXPECT_EQ(720u, equipcraft::ScaleValueByQuality(800, 90));
    EXPECT_EQ(760u, equipcraft::ScaleValueByQuality(800, 95));
    EXPECT_EQ(800u, equipcraft::ScaleValueByQuality(800, 100));
    EXPECT_EQ(255u, equipcraft::ScaleValueByQuality(300, 85));
    EXPECT_EQ(190u, equipcraft::ScaleValueByQuality(200, 95));

    // 旧存档 quality_tier==0 兼容满值 5 档；速度豁免恒满 5 档。
    EXPECT_EQ(5u, equipcraft::EffectiveQualityTier(0, false));
    EXPECT_EQ(5u, equipcraft::EffectiveQualityTier(1, true));
    EXPECT_EQ(2u, equipcraft::EffectiveQualityTier(2, false));

    // 只升不降：3 档掷出 1 档保持 3 档，保底 +1。
    const auto stay = equipcraft::ResolvePolish(3, 2, 1, false);
    EXPECT_EQ(3u, stay.newTier);
    EXPECT_EQ(3u, stay.newPityCount);
    EXPECT_FALSE(stay.guaranteedByPity);

    // 第 8 次硬保底（当前已累计 7 次未极品）：即使掷出 1 档也必达 5 档并归零保底。
    const auto pity = equipcraft::ResolvePolish(3, 7, 1, false);
    EXPECT_EQ(5u, pity.newTier);
    EXPECT_EQ(0u, pity.newPityCount);
    EXPECT_TRUE(pity.guaranteedByPity);

    // 定星保底符直接满 5 档。
    const auto charm = equipcraft::ResolvePolish(1, 0, 1, true);
    EXPECT_EQ(5u, charm.newTier);
    EXPECT_EQ(0u, charm.newPityCount);
    EXPECT_TRUE(charm.guaranteedByPity);

    // 三档熟练度阈值与 5% 摆摊税。
    EXPECT_EQ(1u, equipcraft::MasteryTierForExp(0));
    EXPECT_EQ(1u, equipcraft::MasteryTierForExp(19));
    EXPECT_EQ(2u, equipcraft::MasteryTierForExp(20));
    EXPECT_EQ(3u, equipcraft::MasteryTierForExp(60));
    EXPECT_EQ(5u, equipcraft::ProxyTaxGold(100));
    EXPECT_EQ(95u, equipcraft::ProxyNetGold(100));
    EXPECT_EQ(3u, equipcraft::ProxyTaxGold(50));
    EXPECT_EQ(47u, equipcraft::ProxyNetGold(50));
}

TEST_F(PlayerCraftQualityTest, PolishIsOnlyUpReachesHardPityOnEighthAndPreservesAcrossReforge) {
    GrantItem(buyer, kForgeMat, 100, false);
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 20, false);

    // 首装掷出凡品 1 档（80%）：101 物理增伤满值 800 -> 640。
    const Guid weaponId = ForgeAndInstall(buyer, 3101, 1, 101, 0);
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Equip(buyer, weaponId, 3));
    EquipmentEffects effects;
    PlayerEquipmentV1System::CollectEffects(buyer, effects);
    EXPECT_EQ(640u, effects.physical_attack_bps());

    // 打磨第 1 次掷出 3 档（roll=7000，学徒权重 2500+3500=6000..8200 -> 3 档 90% = 720）。
    gForcedQualityRoll = 7000;
    EquipmentCraftChoice polish;
    polish.set_operation(EquipmentCraftChoice::POLISH_AFFIX);
    polish.set_item_id(weaponId);
    polish.set_affix_slot(1);
    polish.set_expected_polish_pity_count(0);
    const auto p1 = CommitEquip(buyer, polish);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, p1.outcome()) << p1.DebugString();
    EXPECT_EQ(3u, p1.result_quality_tier());
    EXPECT_EQ(1u, p1.result_polish_pity_count());
    EXPECT_FALSE(p1.guaranteed_by_pity());
    PlayerEquipmentV1System::CollectEffects(buyer, effects);
    EXPECT_EQ(720u, effects.physical_attack_bps());

    // 过期 expected_polish_pity_count=0 必须拒绝、不扣砂不扣银两。
    const auto goldBeforeReject = CurrencySystem::GetBalance(buyer, kCurrencyGold);
    const auto stalePity = CommitEquip(buyer, polish);
    EXPECT_EQ(CommitEquipmentCraftResponse::REJECTED, stalePity.outcome());
    EXPECT_EQ(kEquipPolishPityChanged, stalePity.error_message().id());
    EXPECT_EQ(goldBeforeReject, CurrencySystem::GetBalance(buyer, kCurrencyGold));

    // 第 2 次打磨掷出 1 档（roll=0）：只升不降，保持 3 档，保底升到 2。
    gForcedQualityRoll = 0;
    polish.set_expected_polish_pity_count(1);
    const auto p2 = CommitEquip(buyer, polish);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, p2.outcome());
    EXPECT_EQ(3u, p2.result_quality_tier());
    EXPECT_EQ(2u, p2.result_polish_pity_count());

    // 重铸换词条 101 -> 102（法术增伤）：100% 无损保留 3 档品相与保底进度 2！
    EquipmentCraftChoice reforge;
    reforge.set_operation(EquipmentCraftChoice::REFORGE_AFFIX);
    reforge.set_item_id(weaponId);
    reforge.set_affix_slot(1);
    reforge.set_affix_id(102);
    const auto rf = CommitEquip(buyer, reforge);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, rf.outcome()) << rf.DebugString();
    EXPECT_EQ(3u, rf.result_quality_tier());
    EXPECT_EQ(2u, rf.result_polish_pity_count());
    PlayerEquipmentV1System::CollectEffects(buyer, effects);
    EXPECT_EQ(0u, effects.physical_attack_bps());
    EXPECT_EQ(720u, effects.magic_attack_bps());

    // 同词条重铸拒绝（kEquipAffixReforgeSame）。
    const auto sameRf = CommitEquip(buyer, reforge);
    EXPECT_EQ(CommitEquipmentCraftResponse::REJECTED, sameRf.outcome());
    EXPECT_EQ(kEquipAffixReforgeSame, sameRf.error_message().id());

    // 继续打磨第 3..8 次（全部掷 1 档），第 8 次必触发硬保底达 5 档极品（800）且保底归零！
    for (uint32_t expectedPity = 2; expectedPity <= 7; ++expectedPity) {
        gForcedQualityRoll = 0;
        polish.set_expected_polish_pity_count(expectedPity);
        const auto step = CommitEquip(buyer, polish);
        ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, step.outcome()) << "pity=" << expectedPity;
        if (expectedPity < 7) {
            EXPECT_EQ(3u, step.result_quality_tier());
            EXPECT_EQ(expectedPity + 1, step.result_polish_pity_count());
            EXPECT_FALSE(step.guaranteed_by_pity());
        } else {
            EXPECT_EQ(5u, step.result_quality_tier());
            EXPECT_EQ(0u, step.result_polish_pity_count());
            EXPECT_TRUE(step.guaranteed_by_pity());
        }
    }
    PlayerEquipmentV1System::CollectEffects(buyer, effects);
    EXPECT_EQ(800u, effects.magic_attack_bps());

    // 极品词条不可继续打磨。
    polish.clear_expected_polish_pity_count();
    const auto overPolish = CommitEquip(buyer, polish);
    EXPECT_EQ(CommitEquipmentCraftResponse::REJECTED, overPolish.outcome());
    EXPECT_EQ(kEquipAffixAlreadyMaxQuality, overPolish.error_message().id());
}

TEST_F(PlayerCraftQualityTest, SpeedAffixIsExemptAndCannotExploitReforgeToFreeTierFive) {
    GrantItem(buyer, kForgeMat, 100, false);
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 5, false);

    // 3201 首饰安装 G02 速度词条（302）：即使随机为 0 也豁免恒满 5 档（100）。
    const Guid ringId = ForgeAndInstall(buyer, 3201, 1, 302, 0);
    const auto* ring = InventoryOf(buyer).GetItemCompByGuid(ringId);
    ASSERT_NE(nullptr, ring);
    EXPECT_EQ(5u, ring->equip().fixed_affixes(0).quality_tier());

    // 尝试打磨速度词条被拒（kEquipAffixPolishExempt）。
    EquipmentCraftChoice polish;
    polish.set_operation(EquipmentCraftChoice::POLISH_AFFIX);
    polish.set_item_id(ringId);
    polish.set_affix_slot(1);
    const auto blocked = CommitEquip(buyer, polish);
    EXPECT_EQ(CommitEquipmentCraftResponse::REJECTED, blocked.outcome());
    EXPECT_EQ(kEquipAffixPolishExempt, blocked.error_message().id());

    // 防漏洞：速度（豁免 5 档）重铸成非速度词条 301（气血）时重新掷品相，不能白嫖 5 档！
    gForcedQualityRoll = 0; // 1 档 80%
    EquipmentCraftChoice reforge;
    reforge.set_operation(EquipmentCraftChoice::REFORGE_AFFIX);
    reforge.set_item_id(ringId);
    reforge.set_affix_slot(1);
    reforge.set_affix_id(301);
    const auto rf = CommitEquip(buyer, reforge);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, rf.outcome());
    EXPECT_EQ(1u, rf.result_quality_tier());
}

TEST_F(PlayerCraftQualityTest, TradableEquipmentBlocksBoundSandAndCharmUnlessExplicitlyConfirmed) {
    GrantItem(buyer, kForgeMat, 50, false);
    const Guid weaponId = ForgeAndInstall(buyer, 3101, 1, 101, 0);
    ASSERT_FALSE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());

    // 仅发绑定重铸砂和绑定定星保底符。
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 5, true);
    GrantItem(buyer, equipcraft::kGuaranteeCharmConfigId, 1, true);

    // 默认 allow_bound_materials=false 拒绝染毒（kEquipBindConfirmRequired），装备仍可交易。
    EquipmentCraftChoice polish;
    polish.set_operation(EquipmentCraftChoice::POLISH_AFFIX);
    polish.set_item_id(weaponId);
    polish.set_affix_slot(1);
    polish.set_use_guarantee_charm(true);
    const auto blocked = CommitEquip(buyer, polish);
    EXPECT_EQ(CommitEquipmentCraftResponse::REJECTED, blocked.outcome());
    EXPECT_EQ(kEquipBindConfirmRequired, blocked.error_message().id());
    EXPECT_FALSE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());

    // 玩家明确二次确认 allow_bound_materials=true：扣绑定砂+绑定定星符，必出极品，装备永久变绑。
    polish.set_allow_bound_materials(true);
    const auto ok = CommitEquip(buyer, polish);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, ok.outcome()) << ok.DebugString();
    EXPECT_EQ(5u, ok.result_quality_tier());
    EXPECT_TRUE(ok.guaranteed_by_pity());
    EXPECT_TRUE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());
}

TEST_F(PlayerCraftQualityTest, AtomicProxyForgeStampsMasterSignatureAndBurnsFivePercentTax) {
    // 把 master 设为铸器宗师（60 经验）并开启代打摊位（手工费 100 银两）。
    tlsEcs.actorRegistry.get<PlayerCraftComp>(master).set_forge_mastery_exp(60);
    SetCraftProxyStallRequest openReq;
    openReq.set_open(true);
    openReq.set_proxy_forge_fee_gold(100);
    openReq.set_proxy_scroll_fee_gold(0);
    SetCraftProxyStallResponse openResp;
    PlayerCraftSystem::SetProxyStall(master, openReq, openResp);
    ASSERT_FALSE(openResp.has_error_message()) << openResp.DebugString();

    ListCraftProxyStallsResponse listResp;
    PlayerCraftSystem::ListProxyStalls(buyer, listResp);
    ASSERT_EQ(1, listResp.stalls_size());
    EXPECT_EQ(kMasterId, listResp.stalls(0).master_player_id());
    EXPECT_EQ("欧冶子", listResp.stalls(0).master_name());
    EXPECT_EQ(100u, listResp.stalls(0).proxy_forge_fee_gold());

    GrantItem(buyer, kForgeMat, 50, false);
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 5, false);
    const Guid weaponId = ForgeAndInstall(buyer, 3101, 1, 101, 0);

    const uint64_t buyerGoldBefore = CurrencySystem::GetBalance(buyer, kCurrencyGold);
    const uint64_t masterGoldBefore = CurrencySystem::GetBalance(master, kCurrencyGold);

    // 宗师极品率 10%（权重 9000..9999 -> 5 档），roll=9200 在学徒仅 4 档、在宗师直接 5 档！
    gForcedQualityRoll = 9200;
    EquipmentCraftChoice proxyPolish;
    proxyPolish.set_operation(EquipmentCraftChoice::POLISH_AFFIX);
    proxyPolish.set_item_id(weaponId);
    proxyPolish.set_affix_slot(1);
    proxyPolish.set_proxy_master_player_id(kMasterId);
    const auto resp = CommitEquip(buyer, proxyPolish);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, resp.outcome()) << resp.DebugString();
    EXPECT_EQ(5u, resp.result_quality_tier());

    // 买家装备仍在买家包里（从未移交）、刻上宗师署名；买家扣 20+100=120 银两，5 银两税销毁，
    // 95 净银两不再跨玩家直接改写余额，而是落买家 WALLET 持久出箱，经 MailAdmin -> mail_asset_op 异步入账。
    const auto* item = InventoryOf(buyer).GetItemCompByGuid(weaponId);
    ASSERT_NE(nullptr, item);
    EXPECT_EQ(kMasterId, item->equip().crafter_player_id());
    EXPECT_EQ("欧冶子", item->equip().crafter_name());
    EXPECT_EQ(buyerGoldBefore - 120u, CurrencySystem::GetBalance(buyer, kCurrencyGold));
    EXPECT_EQ(masterGoldBefore, CurrencySystem::GetBalance(master, kCurrencyGold));
    const auto& outbox = tlsEcs.actorRegistry.get<PlayerMailOutboxComp>(buyer);
    ASSERT_EQ(1, outbox.entries_size());
    EXPECT_EQ(static_cast<uint32_t>(mail_outbox_rules::MailOutboxSource::kCraftProxyFee), outbox.entries(0).source());
    EXPECT_EQ(kMasterId, outbox.entries(0).recipient_player_id());
    ASSERT_EQ(1, outbox.entries(0).currencies_size());
    EXPECT_EQ(0u, outbox.entries(0).currencies(0).currency_type());
    EXPECT_EQ(95u, outbox.entries(0).currencies(0).amount());

    FlushOutboxDeliveries();
    EXPECT_EQ(0, outbox.entries_size());
    ASSERT_EQ(1u, sentMailRequests.size());
    EXPECT_EQ(kMasterId, sentMailRequests[0].recipient_player_id());
    ASSERT_EQ(1, sentMailRequests[0].attachments().currencies_size());
    EXPECT_EQ(0u, sentMailRequests[0].attachments().currencies(0).currency_type());
    EXPECT_EQ(95u, sentMailRequests[0].attachments().currencies(0).amount());
}

TEST_F(PlayerCraftQualityTest, SkillScrollCraftingDismantleRareAntiLaunderingAndLearnGate) {
    EXPECT_TRUE(PlayerCraftSystem::ValidateTables());

    // 发可交易残页 100 + 绝学残卷 2 + 绑定天工秘墨 2。
    GrantItem(buyer, equipcraft::kScrollFragmentConfigId, 100, false);
    GrantItem(buyer, equipcraft::kRareScrollPageConfigId, 2, false);
    GrantItem(buyer, equipcraft::kRareScrollInkConfigId, 2, true);

    // 1. 常规卷宗 3（兵法成长卷：12020/12021/12022）定向拓印 12020 愈战愈勇（耗 40 残页 + 100 银两）。
    CraftSkillBookRequest craftReq;
    craftReq.set_mode(CraftSkillBookRequest::TARGETED_REGULAR);
    craftReq.set_scroll_id(3);
    craftReq.set_target_skill_table_id(12020);
    craftReq.set_expected_revision(0);
    craftReq.set_client_request_id(++nextKey);
    CraftSkillBookResponse craftResp;
    PlayerCraftSystem::CraftSkillBook(buyer, craftReq, craftResp);
    ASSERT_FALSE(craftResp.has_error_message()) << craftResp.DebugString();
    EXPECT_FALSE(craftResp.replayed());
    EXPECT_EQ(12020u, craftResp.crafted_book().skill_table_id());
    EXPECT_FALSE(craftResp.crafted_book().bound()); // 全可交易残页 -> 产物可交易。
    EXPECT_EQ(60u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kScrollFragmentConfigId));

    // 同键重放：不重复扣料，原样返回 replayed=true。
    CraftSkillBookResponse replayResp;
    PlayerCraftSystem::CraftSkillBook(buyer, craftReq, replayResp);
    ASSERT_FALSE(replayResp.has_error_message());
    EXPECT_TRUE(replayResp.replayed());
    EXPECT_EQ(craftResp.crafted_book().book_id(), replayResp.crafted_book().book_id());
    EXPECT_EQ(60u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kScrollFragmentConfigId));

    // 2. 默认已开启制书解锁门槛：未研习 12020 时 UpgradeSkill 拒绝（kSkillCraftBookRequired）。
    EXPECT_TRUE(PlayerCraftSystem::IsCraftUnlockGateEnabled());
    UpgradeSkillRequest upReq;
    upReq.set_skill_table_id(12020);
    upReq.set_expected_rank(0);
    upReq.set_count(1);
    UpgradeSkillResponse upResp;
    PlayerSkillSystem::UpgradeSkill(buyer, upReq, upResp);
    EXPECT_EQ(kSkillCraftBookRequired, upResp.error_message().id());

    // 先给玩家放一个既有技能 10002（rank=3），验证研习新书绝不顶掉老技能！
    auto* existingSkill = tlsEcs.actorRegistry.get<PlayerSkillListComp>(buyer).add_skill_list();
    existingSkill->set_skill_table_id(10002);
    existingSkill->set_rank(3);

    // 3. 研习 12020 技能书：永久解锁且保留 10002 rank=3。
    LearnSkillBookRequest learnReq;
    learnReq.set_book_id(craftResp.crafted_book().book_id());
    learnReq.set_pet_id(0);
    learnReq.set_expected_revision(1);
    learnReq.set_client_request_id(++nextKey);
    LearnSkillBookResponse learnResp;
    PlayerCraftSystem::LearnSkillBook(buyer, learnReq, learnResp);
    ASSERT_FALSE(learnResp.has_error_message()) << learnResp.DebugString();
    EXPECT_EQ(12020u, learnResp.learned_skill_table_id());
    EXPECT_TRUE(PlayerCraftSystem::IsSkillBookUnlocked(buyer, 12020));
    EXPECT_EQ(3u, PlayerSkillSystem::EffectiveRank(buyer, 10002));
    EXPECT_EQ(1u, PlayerSkillSystem::EffectiveRank(buyer, 12020));

    // 解锁后可以正常修习升重（1 -> 2）。
    upReq.set_expected_rank(1);
    PlayerSkillSystem::UpgradeSkill(buyer, upReq, upResp);
    EXPECT_FALSE(upResp.has_error_message()) << upResp.DebugString();
    EXPECT_EQ(2u, PlayerSkillSystem::EffectiveRank(buyer, 12020));

    // 4. 常规随机拓印 + 拆页 80%（返还 16 残页）。
    CraftSkillBookRequest randReq;
    randReq.set_mode(CraftSkillBookRequest::RANDOM_REGULAR);
    randReq.set_scroll_id(3);
    randReq.set_expected_revision(2);
    randReq.set_client_request_id(++nextKey);
    CraftSkillBookResponse randResp;
    gForcedCraftRoll = 1; // 卷 3 第 2 本（12021 深谋远虑）
    PlayerCraftSystem::CraftSkillBook(buyer, randReq, randResp);
    ASSERT_FALSE(randResp.has_error_message()) << randResp.DebugString();
    EXPECT_EQ(12021u, randResp.crafted_book().skill_table_id());
    EXPECT_EQ(40u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kScrollFragmentConfigId));

    DismantleSkillBookRequest disReq;
    disReq.set_book_id(randResp.crafted_book().book_id());
    disReq.set_expected_revision(3);
    disReq.set_client_request_id(++nextKey);
    DismantleSkillBookResponse disResp;
    PlayerCraftSystem::DismantleSkillBook(buyer, disReq, disResp);
    ASSERT_FALSE(disResp.has_error_message()) << disResp.DebugString();
    EXPECT_EQ(16u, disResp.refunded_fragments());
    EXPECT_EQ(56u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kScrollFragmentConfigId));

    // 5. 稀世双轨制书（卷 2：10041 玄镜映法）：防洗白硬隔离，强制 bound=true 且不可拆页。
    CraftSkillBookRequest rareReq;
    rareReq.set_mode(CraftSkillBookRequest::TARGETED_RARE);
    rareReq.set_scroll_id(2);
    rareReq.set_target_skill_table_id(10041);
    rareReq.set_expected_revision(4);
    rareReq.set_client_request_id(++nextKey);
    CraftSkillBookResponse rareResp;
    PlayerCraftSystem::CraftSkillBook(buyer, rareReq, rareResp);
    ASSERT_FALSE(rareResp.has_error_message()) << rareResp.DebugString();
    EXPECT_EQ(10041u, rareResp.crafted_book().skill_table_id());
    EXPECT_EQ(1u, rareResp.crafted_book().rarity_tier());
    EXPECT_TRUE(rareResp.crafted_book().bound());

    DismantleSkillBookRequest badDisReq;
    badDisReq.set_book_id(rareResp.crafted_book().book_id());
    badDisReq.set_expected_revision(5);
    badDisReq.set_client_request_id(++nextKey);
    DismantleSkillBookResponse badDisResp;
    PlayerCraftSystem::DismantleSkillBook(buyer, badDisReq, badDisResp);
    EXPECT_EQ(kSkillBookNotDismantlable, badDisResp.error_message().id());
}

// 启用了自定义方案以后,没装进方案的战法不生效。从书里学会的和修习学会的一样:当前方案有空槽就装上,满了不顶掉别的。
TEST_F(PlayerCraftQualityTest, LearningFromABookFillsAFreeSlotOfTheActiveScheme) {
    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(buyer);
    auto& skills = tlsEcs.actorRegistry.get<PlayerSkillListComp>(buyer);
    uint64_t nextBook = 900;
    const auto learn = [&](uint32_t skillId) {
        auto* book = craft.add_skill_books();
        book->set_book_id(++nextBook);
        book->set_skill_table_id(skillId);
        book->set_scroll_id(3);
        LearnSkillBookRequest request;
        request.set_book_id(nextBook);
        request.set_expected_revision(craft.scroll_craft_revision());
        request.set_client_request_id(++nextKey);
        LearnSkillBookResponse response;
        PlayerCraftSystem::LearnSkillBook(buyer, request, response);
        EXPECT_FALSE(response.has_error_message()) << response.DebugString();
    };
    learn(12020);
    EXPECT_EQ(0, skills.loadout_schemes_size()) << "没启用自定义方案:学会就生效,不替他建方案";

    skills.set_active_loadout_scheme_id(1);
    learn(12022);
    ASSERT_EQ(1, skills.loadout_schemes_size());
    auto& equipped = *skills.mutable_loadout_schemes(0)->mutable_passive_skill_ids();
    ASSERT_EQ(1, equipped.size());
    EXPECT_EQ(12022u, equipped.Get(0));
    EXPECT_TRUE(PlayerSkillSystem::IsSkillEquipped(buyer, 12022));

    equipped.Add(1);
    equipped.Add(2);
    learn(12021);
    EXPECT_EQ(3, equipped.size()) << "三个被动槽都满了";
    EXPECT_EQ(1u, PlayerSkillSystem::EffectiveRank(buyer, 12021)) << "照样学会,只是没装";
}

TEST_F(PlayerCraftQualityTest, UnsealTalismanStripsBoundProgressionAndInheritCopiesEnhanceAsBound) {
    GrantItem(buyer, kForgeMat, 200, false);
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 1, true);
    GrantItem(buyer, equipcraft::kUnsealTalismanConfigId, 2, true);
    GrantItem(buyer, equipcraft::kInheritTalismanConfigId, 2, true);

    // 1. 用可交易材料打造的武器，确认后拿绑定重铸砂打磨：转绑，并记下它原本可交易。再写入 +5 强化与宗师署名模拟已养成。
    const Guid boundWeaponId = ForgeAndInstall(buyer, 3101, 1, 101, 0);
    ASSERT_FALSE(InventoryOf(buyer).GetItemCompByGuid(boundWeaponId)->bound());
    EquipmentCraftChoice polish;
    polish.set_operation(EquipmentCraftChoice::POLISH_AFFIX);
    polish.set_item_id(boundWeaponId);
    polish.set_affix_slot(1);
    polish.set_allow_bound_materials(true);
    const auto polished = CommitEquip(buyer, polish);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, polished.outcome()) << polished.DebugString();
    auto* boundWeapon = InventoryOf(buyer).GetItemCompByGuid(boundWeaponId);
    ASSERT_NE(nullptr, boundWeapon);
    ASSERT_TRUE(boundWeapon->bound());
    ASSERT_TRUE(boundWeapon->equip().bound_from_tradable());
    boundWeapon->mutable_equip()->set_enhance_level(5);
    boundWeapon->mutable_equip()->set_enhance_pity_count(3);
    boundWeapon->mutable_equip()->set_crafter_name("青云宗师");
    boundWeapon->mutable_equip()->set_crafter_player_id(999);

    // 2. 再造一件同部位同等级副套武器（+0、可交易）用于测试流派副套继承符。
    EquipmentCraftChoice createAlt;
    createAlt.set_operation(EquipmentCraftChoice::CREATE_ITEM);
    createAlt.set_config_id(3101);
    const auto altCreated = CommitEquip(buyer, createAlt);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, altCreated.outcome()) << altCreated.DebugString();
    const Guid altWeaponId = altCreated.item_id();
    ASSERT_FALSE(InventoryOf(buyer).GetItemCompByGuid(altWeaponId)->bound());

    // 3. 流派副套继承符：把 boundWeapon (+5, pity=3) 继承到 altWeapon (+0)，altWeapon 升级为 +5 并强制转为绑定防洗白；源装备不动。
    EquipmentCraftChoice inherit;
    inherit.set_operation(EquipmentCraftChoice::INHERIT_ENHANCE);
    inherit.set_item_id(altWeaponId);
    inherit.set_source_item_id(boundWeaponId);
    const auto inheritResp = CommitEquip(buyer, inherit);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, inheritResp.outcome()) << inheritResp.DebugString();
    const auto* altAfter = InventoryOf(buyer).GetItemCompByGuid(altWeaponId);
    ASSERT_NE(nullptr, altAfter);
    EXPECT_EQ(5u, altAfter->equip().enhance_level());
    EXPECT_EQ(3u, altAfter->equip().enhance_pity_count());
    EXPECT_TRUE(altAfter->bound());
    EXPECT_TRUE(altAfter->equip().bound_from_tradable()) << "继承前可交易，以后能解封（解封会清掉继承来的强化）";
    EXPECT_EQ(5u, InventoryOf(buyer).GetItemCompByGuid(boundWeaponId)->equip().enhance_level());
    EXPECT_EQ(1u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kInheritTalismanConfigId));

    // 4. 解封剥离符：如果镶嵌了宝石必须先拒绝（防误销毁宝石）；取下宝石后剥离成功，清空所有绑定养成并恢复纯 T 原胚。
    boundWeapon = InventoryOf(buyer).GetItemCompByGuid(boundWeaponId);
    auto* gem = boundWeapon->mutable_equip()->add_gems();
    gem->set_socket(0);
    gem->set_gem_config_id(3201);
    EquipmentCraftChoice unseal;
    unseal.set_operation(EquipmentCraftChoice::UNSEAL_TO_TRADABLE);
    unseal.set_item_id(boundWeaponId);
    const auto blockedUnseal = CommitEquip(buyer, unseal);
    EXPECT_EQ(CommitEquipmentCraftResponse::REJECTED, blockedUnseal.outcome());

    boundWeapon->mutable_equip()->clear_gems();
    const auto unsealResp = CommitEquip(buyer, unseal);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, unsealResp.outcome()) << unsealResp.DebugString();
    const auto* unsealed = InventoryOf(buyer).GetItemCompByGuid(boundWeaponId);
    ASSERT_NE(nullptr, unsealed);
    EXPECT_FALSE(unsealed->bound());
    EXPECT_FALSE(unsealed->equip().bound_from_tradable());
    EXPECT_EQ(0u, unsealed->equip().enhance_level());
    EXPECT_EQ(0u, unsealed->equip().enhance_pity_count());
    EXPECT_EQ(0, unsealed->equip().fixed_affixes_size());
    EXPECT_TRUE(unsealed->equip().crafter_name().empty());
    EXPECT_EQ(0u, unsealed->equip().crafter_player_id());
    EXPECT_EQ(1u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kUnsealTalismanConfigId));
}

// 一出生就绑定的装备（绑定材料打造）解不开：解了就是拿一张符把绑定产出变成可交易的。预览与提交都拒，符不扣，装备不变。
// 展示也分得清：绑定，但不是「原本可交易」。
TEST_F(PlayerCraftQualityTest, UnsealRefusesEquipmentThatWasBornBound) {
    GrantItem(buyer, kForgeMat, 100, true);
    GrantItem(buyer, equipcraft::kUnsealTalismanConfigId, 1, true);
    const Guid weaponId = ForgeAndInstall(buyer, 3101, 1, 101, 0);
    const auto* weapon = InventoryOf(buyer).GetItemCompByGuid(weaponId);
    ASSERT_NE(nullptr, weapon);
    ASSERT_TRUE(weapon->bound());
    EXPECT_FALSE(weapon->equip().bound_from_tradable());
    const std::string before = weapon->SerializeAsString();
    BagItemInfo shown;
    PlayerEquipSystem::FillItemDisplay(*weapon, shown);
    EXPECT_TRUE(shown.bound());
    EXPECT_FALSE(shown.bound_from_tradable());

    EquipmentCraftChoice unseal;
    unseal.set_operation(EquipmentCraftChoice::UNSEAL_TO_TRADABLE);
    unseal.set_item_id(weaponId);
    PreviewEquipmentCraftRequest previewReq;
    *previewReq.mutable_choice() = unseal;
    PreviewEquipmentCraftResponse previewResp;
    EXPECT_EQ(kInvalidParameter, PlayerEquipmentV1System::Preview(buyer, previewReq, previewResp));
    const auto refused = CommitEquip(buyer, unseal);
    EXPECT_EQ(CommitEquipmentCraftResponse::REJECTED, refused.outcome());
    EXPECT_EQ(kInvalidParameter, refused.error_message().id());
    EXPECT_EQ(before, InventoryOf(buyer).GetItemCompByGuid(weaponId)->SerializeAsString());
    EXPECT_EQ(1u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kUnsealTalismanConfigId));
}

// 升上去的档位解封后还在，所以原本可交易的绑定装备升档只收流通银两：绑定银两再多也付不了、一分不扣。
// 一出生就绑定的解不开，照旧先扣绑定银两。
TEST_F(PlayerCraftQualityTest, UpgradingAnUnsealableItemNeverSpendsBoundGold) {
    constexpr uint32_t kWeaponLevel1 = 3101;
    constexpr uint32_t kWeaponLevel10 = 3111;
    const uint64_t cost = equipcraft::UpgradeTierGoldCost(1u, 1u, 10u);
    ASSERT_GT(cost, 0u);
    const auto forge = [&](bool boundMaterial) {
        GrantItem(buyer, kForgeMat, 20, boundMaterial);
        EquipmentCraftChoice create;
        create.set_operation(EquipmentCraftChoice::CREATE_ITEM);
        create.set_config_id(kWeaponLevel1);
        const auto created = CommitEquip(buyer, create);
        EXPECT_EQ(CommitEquipmentCraftResponse::APPLIED, created.outcome()) << created.DebugString();
        return created.item_id();
    };
    const auto upgradeOf = [](Guid itemId) {
        EquipmentCraftChoice upgrade;
        upgrade.set_operation(EquipmentCraftChoice::UPGRADE_TIER);
        upgrade.set_item_id(itemId);
        upgrade.set_config_id(kWeaponLevel10);
        return upgrade;
    };
    const Guid unsealableId = forge(false);
    BindExistingItem(*InventoryOf(buyer).GetItemCompByGuid(unsealableId));
    const Guid bornBoundId = forge(true);
    ASSERT_TRUE(InventoryOf(buyer).GetItemCompByGuid(bornBoundId)->bound());

    auto& currency = tlsEcs.actorRegistry.get<CurrencyComp>(buyer);
    currency.set_values(kCurrencyGold, cost - 1);
    currency.set_values(kCurrencyBindGold, cost * 10);
    const auto refused = CommitEquip(buyer, upgradeOf(unsealableId));
    EXPECT_EQ(CommitEquipmentCraftResponse::REJECTED, refused.outcome());
    EXPECT_EQ(kEquipCraftGoldNotEnough, refused.error_message().id());
    EXPECT_EQ(cost - 1, currency.values(kCurrencyGold));
    EXPECT_EQ(cost * 10, currency.values(kCurrencyBindGold));
    EXPECT_EQ(kWeaponLevel1, InventoryOf(buyer).GetItemCompByGuid(unsealableId)->config_id());

    currency.set_values(kCurrencyGold, cost);
    const auto upgraded = CommitEquip(buyer, upgradeOf(unsealableId));
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, upgraded.outcome()) << upgraded.DebugString();
    EXPECT_EQ(0u, currency.values(kCurrencyGold));
    EXPECT_EQ(cost * 10, currency.values(kCurrencyBindGold));
    EXPECT_TRUE(InventoryOf(buyer).GetItemCompByGuid(unsealableId)->equip().bound_from_tradable());

    const auto bornBoundUpgraded = CommitEquip(buyer, upgradeOf(bornBoundId));
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, bornBoundUpgraded.outcome()) << bornBoundUpgraded.DebugString();
    EXPECT_EQ(cost * 9, currency.values(kCurrencyBindGold));
}

TEST_F(PlayerCraftQualityTest, EnhanceAndCraftBindStrictlyOnActualBoundConsumptionWithoutFalseBinding) {
    // 1. 造纯可交易武器并装词条。
    GrantItem(buyer, kForgeMat, 100, false);
    const Guid weaponId = ForgeAndInstall(buyer, 3101, 1, 101, 0);
    ASSERT_FALSE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());

    // 2. PlanBoundPolicy 误绑回归：背包同时有充足可交易重铸砂(5)和绑定重铸砂(2)时，
    //    即使传 allow_bound_materials=true，也必须优先只扣可交易砂，预览 will_bind_item=false 且提交后保持纯 T。
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 5, false);
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 2, true);
    EquipmentCraftChoice polish;
    polish.set_operation(EquipmentCraftChoice::POLISH_AFFIX);
    polish.set_item_id(weaponId);
    polish.set_affix_slot(1);
    polish.set_allow_bound_materials(true);
    PreviewEquipmentCraftRequest previewReq;
    *previewReq.mutable_choice() = polish;
    PreviewEquipmentCraftResponse previewResp;
    ASSERT_EQ(kSuccess, PlayerEquipmentV1System::Preview(buyer, previewReq, previewResp));
    EXPECT_TRUE(previewResp.preview().available());
    EXPECT_FALSE(previewResp.preview().will_bind_item());
    EXPECT_FALSE(previewResp.preview().result().bound());

    gForcedQualityRoll = 7000;
    const auto polishResp = CommitEquip(buyer, polish);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, polishResp.outcome()) << polishResp.DebugString();
    EXPECT_FALSE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());
    EXPECT_EQ(4u, InventoryOf(buyer).GetTotalTradableItemCount(equipcraft::kPolishSandConfigId));
    EXPECT_EQ(6u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kPolishSandConfigId));

    // 3. Enhance() T/B 隔离与无误绑回归：
    //    3a. 背包同时有充足可交易百炼石(20)与绑定百炼石(10)时，哪怕 allowBoundMaterials=true 也不误扣绑定石染毒纯 T 装。
    constexpr uint32_t kEnhanceStone = 3002;
    GrantItem(buyer, kEnhanceStone, 20, false);
    GrantItem(buyer, kEnhanceStone, 10, true);
    PlayerEquipSystem::EnhanceOutcome enhanceOutcome;
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Enhance(buyer, weaponId, 0, enhanceOutcome, std::nullopt, /*allowBoundMaterials=*/true));
    EXPECT_TRUE(enhanceOutcome.success);
    EXPECT_EQ(1u, enhanceOutcome.level);
    EXPECT_FALSE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());
    EXPECT_EQ(18u, InventoryOf(buyer).GetTotalTradableItemCount(kEnhanceStone)); // +1 耗 2 颗纯可交易石
    EXPECT_EQ(28u, InventoryOf(buyer).GetTotalItemCount(kEnhanceStone));         // 10 颗绑定石原封未动

    //    3b. 清空可交易石，仅剩绑定石：默认 allowBoundMaterials=false 必须拦截 kEquipBindConfirmRequired，不扣石不变绑。
    ASSERT_EQ(kSuccess, BagService::RemoveItemsExact(buyer, InventoryOf(buyer), {{kEnhanceStone, 18}}, TX_EQUIP_ENHANCE, 1, "", true));
    EXPECT_EQ(0u, InventoryOf(buyer).GetTotalTradableItemCount(kEnhanceStone));
    EXPECT_EQ(10u, InventoryOf(buyer).GetTotalItemCount(kEnhanceStone));
    EXPECT_EQ(kEquipBindConfirmRequired, PlayerEquipSystem::Enhance(buyer, weaponId, 1, enhanceOutcome, std::nullopt, false));
    EXPECT_EQ(10u, InventoryOf(buyer).GetTotalItemCount(kEnhanceStone));
    EXPECT_FALSE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());

    //    3c. 显式确认 allowBoundMaterials=true：扣绑定石/天工淬灵符且装备永久转绑（即便 +11 失败也同样转绑防洗白）。
    auto* weapon = InventoryOf(buyer).GetItemCompByGuid(weaponId);
    ASSERT_NE(nullptr, weapon);
    weapon->mutable_equip()->set_enhance_level(10);
    GrantItem(buyer, kEnhanceStone, 100, true);
    GrantItem(buyer, equipcraft::kRefineTalismanConfigId, 29, true);
    PlayerEquipSystem::SetRandomSourceForTest([](uint64_t n) { return n > 0 ? n - 1 : 0; }); // 必败
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Enhance(buyer, weaponId, 10, enhanceOutcome, 0, /*allowBoundMaterials=*/true));
    PlayerEquipSystem::SetRandomSourceForTest(nullptr);
    EXPECT_FALSE(enhanceOutcome.success);
    EXPECT_EQ(10u, enhanceOutcome.level);
    EXPECT_EQ(1u, enhanceOutcome.pityCount);
    EXPECT_TRUE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());
    EXPECT_TRUE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->equip().bound_from_tradable());
}

TEST_F(PlayerCraftQualityTest, AlwaysBoundRuleAndBatchInitCreditPreserveBoundIsolation) {
    EXPECT_TRUE(equipcraft::IsAlwaysBoundItem(equipcraft::kBoundArtifactVoucherConfigId));
    EXPECT_TRUE(equipcraft::IsAlwaysBoundItem(equipcraft::kGuaranteeCharmConfigId));
    EXPECT_TRUE(equipcraft::IsAlwaysBoundItem(equipcraft::kRareScrollInkConfigId));
    EXPECT_TRUE(equipcraft::IsAlwaysBoundItem(equipcraft::kUnsealTalismanConfigId));
    EXPECT_TRUE(equipcraft::IsAlwaysBoundItem(equipcraft::kInheritTalismanConfigId));
    EXPECT_TRUE(equipcraft::IsAlwaysBoundItem(equipcraft::kRefineTalismanConfigId));
    EXPECT_FALSE(equipcraft::IsAlwaysBoundItem(equipcraft::kPolishSandConfigId));
    EXPECT_FALSE(equipcraft::IsAlwaysBoundItem(equipcraft::kScrollFragmentConfigId));
    EXPECT_FALSE(equipcraft::IsAlwaysBoundItem(equipcraft::kRareScrollPageConfigId));

    // 模拟 AssetOpSystem::Credit 的批次入包路径：3408 天工秘墨强制绑定，3407 绝学残卷保持可交易。
    std::vector<InitItemParam> creditItems;
    {
        InitItemParam page;
        page.itemPBComp.set_item_id(kInvalidGuid);
        page.itemPBComp.set_config_id(equipcraft::kRareScrollPageConfigId);
        page.itemPBComp.set_size(2);
        page.itemPBComp.set_bound(equipcraft::IsAlwaysBoundItem(equipcraft::kRareScrollPageConfigId));
        creditItems.push_back(std::move(page));
    }
    {
        InitItemParam ink;
        ink.itemPBComp.set_item_id(kInvalidGuid);
        ink.itemPBComp.set_config_id(equipcraft::kRareScrollInkConfigId);
        ink.itemPBComp.set_size(1);
        ink.itemPBComp.set_bound(equipcraft::IsAlwaysBoundItem(equipcraft::kRareScrollInkConfigId));
        creditItems.push_back(std::move(ink));
    }
    ASSERT_EQ(kSuccess, BagService::AddItems(buyer, InventoryOf(buyer), creditItems, TX_GUILD_SHOP, 99001u));
    EXPECT_EQ(2u, InventoryOf(buyer).GetTotalTradableItemCount(equipcraft::kRareScrollPageConfigId));
    EXPECT_EQ(1u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kRareScrollInkConfigId));
    EXPECT_EQ(0u, InventoryOf(buyer).GetTotalTradableItemCount(equipcraft::kRareScrollInkConfigId));
}

TEST_F(PlayerCraftQualityTest, SealAndUnsealSkillBookPreserveIdentitySignatureBoundAndIdempotency) {
    // 1. 让 master 成为制卷宗师，给 buyer 用可交易残页拓印 2 本可交易常规书 + 1 本绑定常规书 + 1 本稀世书。
    tlsEcs.actorRegistry.get<PlayerCraftComp>(master).set_scroll_mastery_exp(60);
    SetCraftProxyStallRequest openReq;
    openReq.set_open(true);
    openReq.set_proxy_scroll_fee_gold(60);
    SetCraftProxyStallResponse openResp;
    PlayerCraftSystem::SetProxyStall(master, openReq, openResp);
    ASSERT_FALSE(openResp.has_error_message()) << openResp.DebugString();

    GrantItem(buyer, equipcraft::kScrollFragmentConfigId, 100, false);
    GrantItem(buyer, equipcraft::kRareScrollPageConfigId, 1, false);
    GrantItem(buyer, equipcraft::kRareScrollInkConfigId, 1, true);

    auto craftBook = [&](CraftSkillBookRequest::CraftMode mode, uint32_t scrollId, uint32_t targetSkillId,
                         uint64_t expectedRev, uint64_t proxyId, uint32_t forcedRoll) {
        gForcedCraftRoll = forcedRoll;
        CraftSkillBookRequest req;
        req.set_mode(mode);
        req.set_scroll_id(scrollId);
        req.set_target_skill_table_id(targetSkillId);
        req.set_expected_revision(expectedRev);
        req.set_client_request_id(++nextKey);
        req.set_proxy_master_player_id(proxyId);
        if (proxyId != 0) req.set_max_proxy_fee_gold(60); // 上面开摊定的代制费
        CraftSkillBookResponse resp;
        PlayerCraftSystem::CraftSkillBook(buyer, req, resp);
        EXPECT_FALSE(resp.has_error_message()) << resp.DebugString();
        return resp.crafted_book();
    };

    // 宗师代制 2 本不同常规可交易书（12020 愈战愈勇、12021 深谋远虑）
    const auto tradableBook1 = craftBook(CraftSkillBookRequest::RANDOM_REGULAR, 3, 0, 0, kMasterId, 0);
    const auto tradableBook2 = craftBook(CraftSkillBookRequest::RANDOM_REGULAR, 3, 0, 1, kMasterId, 1);
    ASSERT_FALSE(tradableBook1.bound());
    ASSERT_FALSE(tradableBook2.bound());
    ASSERT_EQ("欧冶子", tradableBook1.crafter_name());

    // 稀世书（绑定）不可封卷
    const auto rareBook = craftBook(CraftSkillBookRequest::TARGETED_RARE, 2, 10041, 2, 0, 0);
    ASSERT_TRUE(rareBook.bound());
    {
        SealSkillBookRequest badRare;
        badRare.set_book_id(rareBook.book_id());
        badRare.set_expected_revision(3);
        badRare.set_client_request_id(++nextKey);
        SealSkillBookResponse badResp;
        PlayerCraftSystem::SealSkillBook(buyer, badRare, badResp);
        EXPECT_TRUE(badResp.has_error_message());
        EXPECT_EQ(kInvalidParameter, badResp.error_message().id());
    }

    // 2. 封卷两本可交易常规书入包：各自独立占 1 格（绝不并堆），携带完整技能与宗师署名，支持幂等重放。
    SealSkillBookRequest seal1;
    seal1.set_book_id(tradableBook1.book_id());
    seal1.set_expected_revision(3);
    seal1.set_client_request_id(++nextKey);
    SealSkillBookResponse seal1Resp;
    PlayerCraftSystem::SealSkillBook(buyer, seal1, seal1Resp);
    ASSERT_FALSE(seal1Resp.has_error_message()) << seal1Resp.DebugString();
    EXPECT_FALSE(seal1Resp.replayed());
    EXPECT_NE(0u, seal1Resp.item_id());
    EXPECT_EQ(tradableBook1.skill_table_id(), seal1Resp.skill_table_id());

    // 同键重放：不重复创建背包道具，原样返回首次 item_id。
    SealSkillBookResponse seal1Replay;
    PlayerCraftSystem::SealSkillBook(buyer, seal1, seal1Replay);
    ASSERT_FALSE(seal1Replay.has_error_message());
    EXPECT_TRUE(seal1Replay.replayed());
    EXPECT_EQ(seal1Resp.item_id(), seal1Replay.item_id());
    EXPECT_EQ(1u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kSealedSkillBookConfigId));

    // 封卷第 2 本，校验独立实例与 BagItemInfo 投影。
    SealSkillBookRequest seal2;
    seal2.set_book_id(tradableBook2.book_id());
    seal2.set_expected_revision(4);
    seal2.set_client_request_id(++nextKey);
    SealSkillBookResponse seal2Resp;
    PlayerCraftSystem::SealSkillBook(buyer, seal2, seal2Resp);
    ASSERT_FALSE(seal2Resp.has_error_message()) << seal2Resp.DebugString();
    EXPECT_NE(seal1Resp.item_id(), seal2Resp.item_id());
    EXPECT_EQ(2u, InventoryOf(buyer).GetTotalTradableItemCount(equipcraft::kSealedSkillBookConfigId));

    const auto* sealedItem1 = InventoryOf(buyer).GetItemCompByGuid(seal1Resp.item_id());
    ASSERT_NE(nullptr, sealedItem1);
    EXPECT_TRUE(ItemStore::IsIndependentInstance(*sealedItem1));
    EXPECT_FALSE(sealedItem1->bound());
    EXPECT_TRUE(sealedItem1->has_sealed_skill_book());
    EXPECT_EQ(tradableBook1.skill_table_id(), sealedItem1->sealed_skill_book().skill_table_id());
    EXPECT_EQ("欧冶子", sealedItem1->sealed_skill_book().crafter_name());

    BagItemInfo display;
    PlayerEquipSystem::FillItemDisplay(*sealedItem1, display);
    EXPECT_TRUE(display.has_sealed_skill_book());
    EXPECT_EQ(tradableBook1.skill_table_id(), display.sealed_skill_book().skill_table_id());
    EXPECT_EQ(3u, display.sealed_skill_book().scroll_id());
    EXPECT_EQ("欧冶子", display.sealed_skill_book().crafter_name());
    EXPECT_EQ("欧冶子", display.crafter_name());

    // 3. 模拟交易过户到 master（把第 1 本封卷道籍原样放进 master 背包，开卷回书架后保留技能/署名且支持重放）。
    InitItemParam transferred;
    transferred.itemPBComp = *sealedItem1;
    transferred.itemPBComp.set_item_id(kInvalidGuid);
    ASSERT_EQ(kSuccess, BagService::AddItem(master, InventoryOf(master), transferred));
    Guid masterSealedId = 0;
    InventoryOf(master).ForEachItem([&](Guid guid, const ItemComp& it) {
        if (it.config_id() == equipcraft::kSealedSkillBookConfigId) masterSealedId = guid;
    });
    ASSERT_NE(0u, masterSealedId);

    UnsealSkillBookRequest unsealReq;
    unsealReq.set_item_id(masterSealedId);
    unsealReq.set_expected_revision(0);
    unsealReq.set_client_request_id(++nextKey);
    UnsealSkillBookResponse unsealResp;
    PlayerCraftSystem::UnsealSkillBook(master, unsealReq, unsealResp);
    ASSERT_FALSE(unsealResp.has_error_message()) << unsealResp.DebugString();
    EXPECT_FALSE(unsealResp.replayed());
    EXPECT_EQ(tradableBook1.skill_table_id(), unsealResp.unsealed_book().skill_table_id());
    EXPECT_EQ("欧冶子", unsealResp.unsealed_book().crafter_name());
    EXPECT_FALSE(unsealResp.unsealed_book().bound());
    EXPECT_EQ(0u, InventoryOf(master).GetTotalItemCount(equipcraft::kSealedSkillBookConfigId));

    // 开卷同键重放：不重复加书。
    UnsealSkillBookResponse unsealReplay;
    PlayerCraftSystem::UnsealSkillBook(master, unsealReq, unsealReplay);
    ASSERT_FALSE(unsealReplay.has_error_message());
    EXPECT_TRUE(unsealReplay.replayed());
    EXPECT_EQ(unsealResp.unsealed_book().book_id(), unsealReplay.unsealed_book().book_id());
    EXPECT_EQ(1, unsealReplay.state().skill_books_size());

    // 4. 防洗白：若 3414 封卷道籍本身 bound=true，开卷回书架必须继承 bound=true，且禁止再封卷。
    auto* sealedItem2 = InventoryOf(buyer).GetItemCompByGuid(seal2Resp.item_id());
    ASSERT_NE(nullptr, sealedItem2);
    sealedItem2->set_bound(true);
    UnsealSkillBookRequest unsealBoundReq;
    unsealBoundReq.set_item_id(seal2Resp.item_id());
    unsealBoundReq.set_expected_revision(5);
    unsealBoundReq.set_client_request_id(++nextKey);
    UnsealSkillBookResponse unsealBoundResp;
    PlayerCraftSystem::UnsealSkillBook(buyer, unsealBoundReq, unsealBoundResp);
    ASSERT_FALSE(unsealBoundResp.has_error_message()) << unsealBoundResp.DebugString();
    EXPECT_TRUE(unsealBoundResp.unsealed_book().bound());

    SealSkillBookRequest resealBound;
    resealBound.set_book_id(unsealBoundResp.unsealed_book().book_id());
    resealBound.set_expected_revision(6);
    resealBound.set_client_request_id(++nextKey);
    SealSkillBookResponse resealResp;
    PlayerCraftSystem::SealSkillBook(buyer, resealBound, resealResp);
    EXPECT_TRUE(resealResp.has_error_message());
    EXPECT_EQ(kInvalidParameter, resealResp.error_message().id());
}

TEST(EquipCraftQualityRulesTest, V2TitlesAndV4MilestoneBitsPureRules) {
    // V2 零属性雅号解锁门槛与署名格式化
    EXPECT_FALSE(equipcraft::IsCraftTitleUnlocked(1, 59, 0, 0, 0, 0));
    EXPECT_TRUE(equipcraft::IsCraftTitleUnlocked(1, 60, 0, 0, 0, 0));
    EXPECT_FALSE(equipcraft::IsCraftTitleUnlocked(2, 60, 0, 4, 0, 0));
    EXPECT_TRUE(equipcraft::IsCraftTitleUnlocked(2, 60, 0, 5, 0, 0));
    EXPECT_TRUE(equipcraft::IsCraftTitleUnlocked(6, 60, 60, 0, 0, 0));

    // V4 卷宗里程碑位图（低位在前、去尾0、高位未知bit透传）
    EXPECT_EQ(2u, equipcraft::ScrollHalfThreshold(3));
    EXPECT_EQ(28u, equipcraft::ScrollHalfThreshold(56));
    std::string bits;
    bits.push_back(static_cast<char>(0x00));
    bits.push_back(static_cast<char>(0x80)); // 预置高位未知 bit 15
    equipcraft::SetBit(bits, equipcraft::ScrollMilestoneBitIndex(3, equipcraft::kScrollMilestoneHalfTier));
    EXPECT_TRUE(equipcraft::HasBit(bits, 4));
    EXPECT_TRUE(equipcraft::HasBit(bits, 15)); // 高位未知 bit 原样保留
    EXPECT_FALSE(equipcraft::HasBit(bits, 5));
}

TEST_F(PlayerCraftQualityTest, V2MasterReputationTitlesShowcaseTagAndFormattedSignature) {
    auto& masterCraft = tlsEcs.actorRegistry.get<PlayerCraftComp>(master);
    masterCraft.set_forge_mastery_exp(60);
    masterCraft.set_scroll_mastery_exp(60);

    // 未解锁百炼宗师(title=2，需5次极品)与非法招牌(tag=99)均必须拒绝
    {
        SetCraftProxyStallRequest badTitle;
        badTitle.set_open(true);
        badTitle.set_proxy_forge_fee_gold(70);
        badTitle.set_proxy_scroll_fee_gold(70);
        badTitle.set_equipped_craft_title_id(2);
        SetCraftProxyStallResponse resp;
        PlayerCraftSystem::SetProxyStall(master, badTitle, resp);
        EXPECT_TRUE(resp.has_error_message());
        EXPECT_EQ(kInvalidParameter, resp.error_message().id());
    }
    {
        SetCraftProxyStallRequest badTag;
        badTag.set_open(true);
        badTag.set_proxy_forge_fee_gold(70);
        badTag.set_proxy_scroll_fee_gold(70);
        badTag.set_master_showcase_tag(99);
        SetCraftProxyStallResponse resp;
        PlayerCraftSystem::SetProxyStall(master, badTag, resp);
        EXPECT_TRUE(resp.has_error_message());
        EXPECT_EQ(kInvalidParameter, resp.error_message().id());
    }

    // 佩戴已解锁的「双绝天工(6)」与招牌「双绝天工名匠(4)」并开摊
    SetCraftProxyStallRequest openReq;
    openReq.set_open(true);
    openReq.set_proxy_forge_fee_gold(75);
    openReq.set_proxy_scroll_fee_gold(65);
    openReq.set_master_showcase_tag(4);
    openReq.set_equipped_craft_title_id(6);
    SetCraftProxyStallResponse openResp;
    PlayerCraftSystem::SetProxyStall(master, openReq, openResp);
    ASSERT_FALSE(openResp.has_error_message()) << openResp.DebugString();
    EXPECT_EQ(6u, openResp.state().equipped_craft_title_id());
    EXPECT_EQ(4u, openResp.state().master_showcase_tag());

    // 买家请宗师代打坯 + 代装词条掷出极品(roll=9999) + 代制 1 本稀世绝学书 -> 验证格式化署名与口碑三项统计递增
    GrantItem(buyer, kForgeMat, 100, false);
    EquipmentCraftChoice createProxy;
    createProxy.set_operation(EquipmentCraftChoice::CREATE_ITEM);
    createProxy.set_config_id(3101);
    createProxy.set_proxy_master_player_id(kMasterId);
    const auto createdProxy = CommitEquip(buyer, createProxy);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, createdProxy.outcome()) << createdProxy.DebugString();

    gForcedQualityRoll = 9999;
    EquipmentCraftChoice installProxy;
    installProxy.set_operation(EquipmentCraftChoice::INSTALL_AFFIX);
    installProxy.set_item_id(createdProxy.item_id());
    installProxy.set_affix_slot(1);
    installProxy.set_affix_id(101);
    installProxy.set_proxy_master_player_id(kMasterId);
    const auto installedProxy = CommitEquip(buyer, installProxy);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, installedProxy.outcome()) << installedProxy.DebugString();

    const Guid weaponId = createdProxy.item_id();
    const auto* weapon = InventoryOf(buyer).GetItemCompByGuid(weaponId);
    ASSERT_NE(nullptr, weapon);
    EXPECT_EQ(6u, weapon->equip().crafter_title_id());
    EXPECT_EQ("欧冶子", weapon->equip().crafter_name());
    EXPECT_EQ(kMasterId, weapon->equip().crafter_player_id());

    GrantItem(buyer, equipcraft::kRareScrollPageConfigId, 1, false);
    GrantItem(buyer, equipcraft::kRareScrollInkConfigId, 1, true);
    CraftSkillBookRequest rareReq;
    rareReq.set_mode(CraftSkillBookRequest::TARGETED_RARE);
    rareReq.set_scroll_id(2);
    rareReq.set_target_skill_table_id(10041);
    rareReq.set_expected_revision(0);
    rareReq.set_client_request_id(++nextKey);
    rareReq.set_proxy_master_player_id(kMasterId);
    rareReq.set_max_proxy_fee_gold(65);
    CraftSkillBookResponse rareResp;
    PlayerCraftSystem::CraftSkillBook(buyer, rareReq, rareResp);
    ASSERT_FALSE(rareResp.has_error_message()) << rareResp.DebugString();
    EXPECT_EQ(6u, rareResp.crafted_book().crafter_title_id());
    EXPECT_EQ("欧冶子", rareResp.crafted_book().crafter_name());

    ListCraftProxyStallsResponse listResp;
    PlayerCraftSystem::ListProxyStalls(buyer, listResp);
    ASSERT_EQ(1, listResp.stalls_size());
    const auto& stall = listResp.stalls(0);
    EXPECT_EQ(3u, stall.proxy_orders_completed()); // 造坯 + 装条 + 制稀世书
    EXPECT_EQ(1u, stall.supreme_forged_count());
    EXPECT_EQ(1u, stall.rare_books_crafted_count());
    EXPECT_EQ(4u, stall.master_showcase_tag());
    EXPECT_EQ(6u, stall.equipped_craft_title_id());
}

TEST_F(PlayerCraftQualityTest, V3BatchPolishStopsEarlyChargesActualAttemptsReplaysAndRespectsTradableGuard) {
    // 1. 造纯 T 武器并装 1 档凡品词条
    GrantItem(buyer, kForgeMat, 100, false);
    gForcedQualityRoll = 0; // 凡品(1)
    const Guid weaponId = ForgeAndInstall(buyer, 3101, 1, 101, 0);
    ASSERT_FALSE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());
    ASSERT_EQ(1u, InventoryOf(buyer).GetItemCompByGuid(weaponId)->equip().fixed_affixes(0).quality_tier());

    // 2. 给 6 份可交易砂，设连磨目标 珍品(4)，最多 8 手；序列掷骰：第 1 手 上品(7500->3)，第 2 手 珍品(8800->4) 应在第 2 手即停！
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 6, false);
    static std::vector<uint32_t> seqRolls;
    static std::size_t seqIdx = 0;
    seqRolls = {7500, 8800, 9999};
    seqIdx = 0;
    PlayerEquipmentV1System::SetQualityRollForTest([](uint32_t) -> uint32_t {
        return seqIdx < seqRolls.size() ? seqRolls[seqIdx++] : 0u;
    });

    const uint64_t goldBefore = CurrencySystem::GetBalance(buyer, kCurrencyGold);
    EquipmentCraftChoice batchChoice;
    batchChoice.set_operation(EquipmentCraftChoice::POLISH_AFFIX);
    batchChoice.set_item_id(weaponId);
    batchChoice.set_affix_slot(1);
    batchChoice.set_target_quality_tier(4);
    batchChoice.set_max_polish_attempts(8);

    PreviewEquipmentCraftRequest previewReq;
    *previewReq.mutable_choice() = batchChoice;
    PreviewEquipmentCraftResponse previewResp;
    ASSERT_EQ(kSuccess, PlayerEquipmentV1System::Preview(buyer, previewReq, previewResp));
    EXPECT_TRUE(previewResp.preview().available());
    EXPECT_EQ(6u, previewResp.preview().max_polish_attempts());
    EXPECT_EQ(6u, previewResp.preview().max_polish_sand_cost());
    EXPECT_EQ(120u, previewResp.preview().max_polish_gold_cost());

    CommitEquipmentCraftRequest commitReq;
    *commitReq.mutable_choice() = batchChoice;
    commitReq.set_rules_fingerprint(previewResp.preview().rules_fingerprint());
    commitReq.set_expected_forge_revision(previewResp.preview().expected_forge_revision());
    commitReq.set_client_request_id(++nextKey);
    CommitEquipmentCraftResponse commitResp;
    PlayerEquipmentV1System::Commit(buyer, commitReq, commitResp);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, commitResp.outcome()) << commitResp.DebugString();
    EXPECT_EQ(4u, commitResp.result_quality_tier());
    EXPECT_EQ(2u, commitResp.result_polish_pity_count());
    EXPECT_EQ(2u, commitResp.polish_attempts_used());
    EXPECT_EQ(40u, commitResp.actual_gold_spent());
    ASSERT_EQ(2, commitResp.polish_steps_size());
    EXPECT_EQ(3u, commitResp.polish_steps(0).tier_after());
    EXPECT_EQ(4u, commitResp.polish_steps(1).tier_after());
    EXPECT_EQ(4u, InventoryOf(buyer).GetTotalTradableItemCount(equipcraft::kPolishSandConfigId)); // 只扣 2 砂！
    EXPECT_EQ(goldBefore - 40u, CurrencySystem::GetBalance(buyer, kCurrencyGold));

    // 弱网重放：原样返回 2 手与 40 银两，绝不重复扣砂
    CommitEquipmentCraftResponse replayResp;
    PlayerEquipmentV1System::Commit(buyer, commitReq, replayResp);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, replayResp.outcome());
    EXPECT_TRUE(replayResp.replayed());
    EXPECT_EQ(2u, replayResp.polish_attempts_used());
    EXPECT_EQ(40u, replayResp.actual_gold_spent());
    EXPECT_EQ(4u, InventoryOf(buyer).GetTotalTradableItemCount(equipcraft::kPolishSandConfigId));

    // 3. 防绑定染毒测试：当前剩余 4 份可交易砂，再加 5 份绑定砂，但保持 allow_bound_materials=false，
    //    连磨至极品(5) 全程掷 0 -> 最多只耗尽 4 份可交易砂(累计保底 2+4=6)，绝不碰绑定砂，装备保持纯 T！
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 5, true);
    PlayerEquipmentV1System::SetQualityRollForTest([](uint32_t) -> uint32_t { return 0u; });
    EquipmentCraftChoice toMax;
    toMax.set_operation(EquipmentCraftChoice::POLISH_AFFIX);
    toMax.set_item_id(weaponId);
    toMax.set_affix_slot(1);
    toMax.set_target_quality_tier(5);
    toMax.set_max_polish_attempts(8);
    toMax.set_allow_bound_materials(false);
    const auto toMaxResp = CommitEquip(buyer, toMax);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, toMaxResp.outcome()) << toMaxResp.DebugString();
    EXPECT_EQ(4u, toMaxResp.polish_attempts_used());
    EXPECT_EQ(6u, toMaxResp.result_polish_pity_count());
    EXPECT_FALSE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());
    EXPECT_EQ(0u, InventoryOf(buyer).GetTotalTradableItemCount(equipcraft::kPolishSandConfigId));
    EXPECT_EQ(5u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kPolishSandConfigId)); // 5 份绑定砂完好无损

    // 4. 再补 2 份可交易砂，连磨至极品(5)：第 2 手(累计第 8 次)触发硬保底出极品！
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 2, false);
    const auto pityResp = CommitEquip(buyer, toMax);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, pityResp.outcome()) << pityResp.DebugString();
    EXPECT_EQ(2u, pityResp.polish_attempts_used());
    EXPECT_EQ(5u, pityResp.result_quality_tier());
    EXPECT_EQ(0u, pityResp.result_polish_pity_count());
    EXPECT_TRUE(pityResp.guaranteed_by_pity());
    EXPECT_FALSE(InventoryOf(buyer).GetItemCompByGuid(weaponId)->bound());
}

TEST_F(PlayerCraftQualityTest, V4ScrollMilestonesAndBatchDismantleGuardDuplicatesAndRareBooks) {
    // 1. 卷 3 共 3 项技能(12020/12021/12022)：先只解锁 1 项 -> 小成门槛 ceil(3/2)=2 必须拒绝
    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(buyer);
    craft.add_book_unlocked_skill_ids(12020);
    // 预置一个未知高位 bit 23 验证位图透传
    std::string initBits(3, '\0');
    initBits[2] = static_cast<char>(0x80);
    craft.set_claimed_scroll_milestone_bits(initBits);

    {
        ClaimScrollCollectionMilestoneRequest req;
        req.set_scroll_id(3);
        req.set_milestone_tier(1);
        req.set_expected_revision(0);
        req.set_client_request_id(++nextKey);
        ClaimScrollCollectionMilestoneResponse resp;
        PlayerCraftSystem::ClaimScrollCollectionMilestone(buyer, req, resp);
        EXPECT_TRUE(resp.has_error_message());
        EXPECT_EQ(kInvalidParameter, resp.error_message().id());
    }

    // 解锁第 2 项 -> 达小成，领 20 绑定残页 + 幂等重放 + 防二次领
    craft.add_book_unlocked_skill_ids(12021);
    ClaimScrollCollectionMilestoneRequest halfReq;
    halfReq.set_scroll_id(3);
    halfReq.set_milestone_tier(1);
    halfReq.set_expected_revision(0);
    halfReq.set_client_request_id(++nextKey);
    ClaimScrollCollectionMilestoneResponse halfResp;
    PlayerCraftSystem::ClaimScrollCollectionMilestone(buyer, halfReq, halfResp);
    ASSERT_FALSE(halfResp.has_error_message()) << halfResp.DebugString();
    EXPECT_EQ(20u, halfResp.rewarded_fragments());
    EXPECT_EQ(20u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kScrollFragmentConfigId));
    EXPECT_EQ(0u, InventoryOf(buyer).GetTotalTradableItemCount(equipcraft::kScrollFragmentConfigId)); // 强制绑定防洗白
    EXPECT_TRUE(equipcraft::HasBit(craft.claimed_scroll_milestone_bits(), 23)); // 高位未知 bit 透传保留

    ClaimScrollCollectionMilestoneResponse halfReplay;
    PlayerCraftSystem::ClaimScrollCollectionMilestone(buyer, halfReq, halfReplay);
    ASSERT_FALSE(halfReplay.has_error_message());
    EXPECT_TRUE(halfReplay.replayed());
    EXPECT_EQ(20u, halfReplay.rewarded_fragments());
    EXPECT_EQ(20u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kScrollFragmentConfigId));

    // 解锁第 3 项 -> 达圆满，领 40 绑定残页
    craft.add_book_unlocked_skill_ids(12022);
    ClaimScrollCollectionMilestoneRequest fullReq;
    fullReq.set_scroll_id(3);
    fullReq.set_milestone_tier(2);
    fullReq.set_expected_revision(1);
    fullReq.set_client_request_id(++nextKey);
    ClaimScrollCollectionMilestoneResponse fullResp;
    PlayerCraftSystem::ClaimScrollCollectionMilestone(buyer, fullReq, fullResp);
    ASSERT_FALSE(fullResp.has_error_message()) << fullResp.DebugString();
    EXPECT_EQ(40u, fullResp.rewarded_fragments());
    EXPECT_EQ(60u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kScrollFragmentConfigId));

    // 2. 批量拆页：先放入 3 本常规书 + 1 本稀世书
    auto addBook = [&](uint64_t id, uint32_t skillId, uint32_t scrollId, uint32_t rarity) {
        auto* b = craft.add_skill_books();
        b->set_book_id(id);
        b->set_skill_table_id(skillId);
        b->set_scroll_id(scrollId);
        b->set_rarity_tier(rarity);
        b->set_bound(false);
    };
    addBook(101, 12020, 3, 0);
    addBook(102, 12021, 3, 0);
    addBook(103, 12022, 3, 0);
    addBook(104, 10041, 2, 1);

    // 重复 book_id 整批拒
    {
        BatchDismantleSkillBooksRequest dupReq;
        dupReq.add_book_ids(101);
        dupReq.add_book_ids(101);
        dupReq.set_expected_revision(2);
        dupReq.set_client_request_id(++nextKey);
        BatchDismantleSkillBooksResponse resp;
        PlayerCraftSystem::BatchDismantleSkillBooks(buyer, dupReq, resp);
        EXPECT_TRUE(resp.has_error_message());
        EXPECT_EQ(kInvalidParameter, resp.error_message().id());
        EXPECT_EQ(4, craft.skill_books_size());
    }
    // 混入稀世书整批拒且零部分删除
    {
        BatchDismantleSkillBooksRequest rareReq;
        rareReq.add_book_ids(101);
        rareReq.add_book_ids(104);
        rareReq.set_expected_revision(2);
        rareReq.set_client_request_id(++nextKey);
        BatchDismantleSkillBooksResponse resp;
        PlayerCraftSystem::BatchDismantleSkillBooks(buyer, rareReq, resp);
        EXPECT_TRUE(resp.has_error_message());
        EXPECT_EQ(kSkillBookNotDismantlable, resp.error_message().id());
        EXPECT_EQ(4, craft.skill_books_size());
    }
    // 合法批量拆 3 本常规书 -> 返 48 绑定残页 + 留稀世书 + 幂等重放
    BatchDismantleSkillBooksRequest okReq;
    okReq.add_book_ids(101);
    okReq.add_book_ids(102);
    okReq.add_book_ids(103);
    okReq.set_expected_revision(2);
    okReq.set_client_request_id(++nextKey);
    BatchDismantleSkillBooksResponse okResp;
    PlayerCraftSystem::BatchDismantleSkillBooks(buyer, okReq, okResp);
    ASSERT_FALSE(okResp.has_error_message()) << okResp.DebugString();
    EXPECT_EQ(3u, okResp.dismantled_count());
    EXPECT_EQ(48u, okResp.refunded_fragments());
    EXPECT_EQ(1, craft.skill_books_size());
    EXPECT_EQ(108u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kScrollFragmentConfigId));

    BatchDismantleSkillBooksResponse okReplay;
    PlayerCraftSystem::BatchDismantleSkillBooks(buyer, okReq, okReplay);
    ASSERT_FALSE(okReplay.has_error_message());
    EXPECT_TRUE(okReplay.replayed());
    EXPECT_EQ(3u, okReplay.dismantled_count());
    EXPECT_EQ(48u, okReplay.refunded_fragments());
    EXPECT_EQ(108u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kScrollFragmentConfigId));
}

TEST_F(PlayerCraftQualityTest, V5TeamFreeProxyChargesTeammatesZeroCraftFee) {
    // 同队情义 0 费原子代打/代制。同不同队只认「为这条请求现读的组队权威名单」(TeamRosterForRequest,由入口装好),
    // 不看实体上缓存的 TeamId(docs/design/team-system.md §F.2 末「按成员关系放行或定价」)。
    auto& masterCraft = tlsEcs.actorRegistry.get<PlayerCraftComp>(master);
    masterCraft.set_forge_mastery_exp(60);
    masterCraft.set_scroll_mastery_exp(60);
    SetCraftProxyStallRequest openReq;
    openReq.set_open(true);
    openReq.set_proxy_forge_fee_gold(80);
    openReq.set_proxy_scroll_fee_gold(80);
    openReq.set_team_free_proxy(true);
    SetCraftProxyStallResponse openResp;
    PlayerCraftSystem::SetProxyStall(master, openReq, openResp);
    ASSERT_FALSE(openResp.has_error_message());

    const auto viewerGetsFree = [this] {
        ListCraftProxyStallsResponse stalls;
        PlayerCraftSystem::ListProxyStalls(buyer, stalls);
        EXPECT_EQ(1, stalls.stalls_size());
        return stalls.stalls_size() == 1 && stalls.stalls(0).team_free_proxy() && stalls.stalls(0).viewer_gets_free_proxy();
    };
    uint64_t scrollRevision = 0;
    const auto craftByMaster = [this, &scrollRevision](uint64_t maxProxyFeeGold) {
        gForcedCraftRoll = 0;
        CraftSkillBookRequest request;
        request.set_mode(CraftSkillBookRequest::RANDOM_REGULAR);
        request.set_scroll_id(3);
        request.set_expected_revision(scrollRevision);
        request.set_client_request_id(++nextKey);
        request.set_proxy_master_player_id(kMasterId);
        request.set_max_proxy_fee_gold(maxProxyFeeGold);
        CraftSkillBookResponse response;
        PlayerCraftSystem::CraftSkillBook(buyer, request, response);
        if (!response.has_error_message()) ++scrollRevision;
        return response;
    };
    const auto previewForgeByMaster = [this] {
        PreviewEquipmentCraftRequest request;
        request.mutable_choice()->set_operation(EquipmentCraftChoice::CREATE_ITEM);
        request.mutable_choice()->set_config_id(3101);
        request.mutable_choice()->set_proxy_master_player_id(kMasterId);
        PreviewEquipmentCraftResponse response;
        EXPECT_EQ(kSuccess, PlayerEquipmentV1System::Preview(buyer, request, response));
        return response.preview();
    };
    GrantItem(buyer, equipcraft::kScrollFragmentConfigId, 100, false); // 下面成交 4 本随机拓印,每本 20 张
    GrantItem(buyer, kForgeMat, 50, false);
    const uint64_t masterGoldBefore = CurrencySystem::GetBalance(master, kCurrencyGold);
    uint64_t buyerGold = CurrencySystem::GetBalance(buyer, kCurrencyGold);

    // 1. 没有为这条请求读到名单:不标免费,也不免费。缓存的 TeamId 说两人同队也不算数 —— 它可能已经过时。
    tlsEcs.actorRegistry.emplace_or_replace<TeamId>(buyer).set_team_id(777);
    tlsEcs.actorRegistry.emplace_or_replace<TeamId>(master).set_team_id(777);
    EXPECT_FALSE(viewerGetsFree());
    EXPECT_FALSE(previewForgeByMaster().team_free_proxy_applied());
    EXPECT_EQ(80u, previewForgeByMaster().proxy_fee_gold());
    {
        // 买家以为免费(愿付上限 0),实际要收 80:拒绝,什么都不扣。
        const auto refused = craftByMaster(0);
        EXPECT_EQ(kEquipProxyFeeChanged, refused.error_message().id());
        EXPECT_EQ(buyerGold, CurrencySystem::GetBalance(buyer, kCurrencyGold));
        EXPECT_EQ(0u, masterCraft.proxy_orders_completed());
    }

    // 2. 权威说买家不在任何队伍里:同上,按标价收;愿付上限低于标价就拒绝,够了才成交(基础 50 + 代制 80)。
    {
        const TeamRosterForRequest roster(buyer, {});
        EXPECT_FALSE(viewerGetsFree());
        EXPECT_EQ(kEquipProxyFeeChanged, craftByMaster(79).error_message().id());
        EXPECT_EQ(buyerGold, CurrencySystem::GetBalance(buyer, kCurrencyGold));
        const auto paid = craftByMaster(80);
        ASSERT_FALSE(paid.has_error_message()) << paid.DebugString();
        buyerGold -= 130u;
        EXPECT_EQ(buyerGold, CurrencySystem::GetBalance(buyer, kCurrencyGold));
    }

    // 3. 权威说两人同队:列表标免费,装备代打预览报 0 费,代制只扣基础 50 银两,宗师的署名与口碑照记。
    {
        const TeamRosterForRequest roster(buyer, {kBuyerId, kMasterId});
        EXPECT_TRUE(viewerGetsFree());
        EXPECT_TRUE(previewForgeByMaster().team_free_proxy_applied());
        EXPECT_EQ(0u, previewForgeByMaster().proxy_fee_gold());
        const auto free = craftByMaster(0);
        ASSERT_FALSE(free.has_error_message()) << free.DebugString();
        buyerGold -= 50u;
        EXPECT_EQ(buyerGold, CurrencySystem::GetBalance(buyer, kCurrencyGold)); // 只扣基础 50 银两,代制费 0
        EXPECT_EQ("欧冶子", free.crafted_book().crafter_name());

        // 买家看到的是旧报价(愿付 80)、此刻其实免费:照实际收,不因为「变便宜了」拒绝。
        const auto cheaper = craftByMaster(80);
        ASSERT_FALSE(cheaper.has_error_message()) << cheaper.DebugString();
        buyerGold -= 50u;
        EXPECT_EQ(buyerGold, CurrencySystem::GetBalance(buyer, kCurrencyGold));
    }
    EXPECT_EQ(masterGoldBefore, CurrencySystem::GetBalance(master, kCurrencyGold));
    EXPECT_EQ(3u, masterCraft.proxy_orders_completed());

    // 4. 买家在另一支队伍里(名单里没有宗师):不免费。
    {
        const TeamRosterForRequest roster(buyer, {kBuyerId, kMasterId + 1});
        EXPECT_FALSE(viewerGetsFree());
        EXPECT_EQ(kEquipProxyFeeChanged, craftByMaster(0).error_message().id());
        EXPECT_EQ(buyerGold, CurrencySystem::GetBalance(buyer, kCurrencyGold));
    }

    // 5. 宗师不在本节点(在别的 scene 节点上,或者下线了,摊位留在共享目录里):只看买家这一侧的名单就能判同队,
    //    照样免费。以前要两个人的实体都在同一个节点上才认,多节点部署时同队的人被照常收费。
    tlsEcs.playerList.erase(kMasterId);
    tlsEcs.actorRegistry.destroy(master);
    master = entt::null;
    {
        const TeamRosterForRequest roster(buyer, {kBuyerId, kMasterId});
        const ProxyStallForRequest freshStall(kMasterId, ReadDirectoryEntry(kMasterId)); // 入口现读的目录条目
        EXPECT_TRUE(viewerGetsFree());
        EXPECT_EQ(0u, previewForgeByMaster().proxy_fee_gold());
        const auto free = craftByMaster(0);
        ASSERT_FALSE(free.has_error_message()) << free.DebugString();
        EXPECT_EQ(buyerGold - 50u, CurrencySystem::GetBalance(buyer, kCurrencyGold));
    }
}

TEST_F(PlayerCraftQualityTest, CrossNodeAndOfflineMasterProxyCraftRollsSignatureAndPaysOutAsyncViaAssetOp) {
    // 1. 宗师开启双绝代打摊位（铸器 100 银两、制卷 80 银两，佩戴「双绝天工(6)」），随后彻底下线（从本节点移除并销毁实体）。
    auto& masterCraft = tlsEcs.actorRegistry.get<PlayerCraftComp>(master);
    masterCraft.set_forge_mastery_exp(60);
    masterCraft.set_scroll_mastery_exp(60);
    SetCraftProxyStallRequest openReq;
    openReq.set_open(true);
    openReq.set_proxy_forge_fee_gold(100);
    openReq.set_proxy_scroll_fee_gold(80);
    openReq.set_equipped_craft_title_id(6);
    openReq.set_master_showcase_tag(4);
    SetCraftProxyStallResponse openResp;
    PlayerCraftSystem::SetProxyStall(master, openReq, openResp);
    ASSERT_FALSE(openResp.has_error_message()) << openResp.DebugString();

    tlsEcs.playerList.erase(kMasterId);
    tlsEcs.actorRegistry.destroy(master);
    master = entt::null;

    // 2. 宗师离线后，共享目录仍展示其摊位（24 小时营业）。
    ListCraftProxyStallsResponse listResp;
    PlayerCraftSystem::ListProxyStalls(buyer, listResp);
    ASSERT_EQ(1, listResp.stalls_size());
    EXPECT_EQ(kMasterId, listResp.stalls(0).master_player_id());
    EXPECT_EQ("欧冶子", listResp.stalls(0).master_name());
    EXPECT_EQ(100u, listResp.stalls(0).proxy_forge_fee_gold());
    EXPECT_EQ(80u, listResp.stalls(0).proxy_scroll_fee_gold());
    EXPECT_EQ(6u, listResp.stalls(0).equipped_craft_title_id());

    // 3. 买家对离线宗师下单：装备代打磨（roll=9200 在宗师档直接出 5 档极品并刻雅号署名，扣 20+100=120 银两，95 净银两进出箱）。
    //    宗师不在本节点,下单只认入口为这条请求现读的目录条目(这里一次读好,3 到 6 步共用)。
    const ProxyStallForRequest freshStall(kMasterId, ReadDirectoryEntry(kMasterId));
    GrantItem(buyer, kForgeMat, 50, false);
    GrantItem(buyer, equipcraft::kPolishSandConfigId, 5, false);
    const Guid weaponId = ForgeAndInstall(buyer, 3101, 1, 101, 0);
    const uint64_t buyerGoldBefore = CurrencySystem::GetBalance(buyer, kCurrencyGold);

    gForcedQualityRoll = 9200;
    EquipmentCraftChoice proxyPolish;
    proxyPolish.set_operation(EquipmentCraftChoice::POLISH_AFFIX);
    proxyPolish.set_item_id(weaponId);
    proxyPolish.set_affix_slot(1);
    proxyPolish.set_proxy_master_player_id(kMasterId);
    const auto equipResp = CommitEquip(buyer, proxyPolish);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, equipResp.outcome()) << equipResp.DebugString();
    EXPECT_EQ(5u, equipResp.result_quality_tier());
    const auto* weapon = InventoryOf(buyer).GetItemCompByGuid(weaponId);
    ASSERT_NE(nullptr, weapon);
    EXPECT_EQ(kMasterId, weapon->equip().crafter_player_id());
    EXPECT_EQ(6u, weapon->equip().crafter_title_id());
    EXPECT_EQ("欧冶子", weapon->equip().crafter_name());
    EXPECT_EQ(buyerGoldBefore - 120u, CurrencySystem::GetBalance(buyer, kCurrencyGold));

    // 4. 买家继续对离线宗师下单：技能制书代制（扣 50+80=130 银两，76 净银两进出箱，刻雅号署名）。
    GrantItem(buyer, equipcraft::kScrollFragmentConfigId, 40, false);
    gForcedCraftRoll = 0;
    CraftSkillBookRequest scrollReq;
    scrollReq.set_mode(CraftSkillBookRequest::RANDOM_REGULAR);
    scrollReq.set_scroll_id(3);
    scrollReq.set_expected_revision(0);
    scrollReq.set_client_request_id(++nextKey);
    scrollReq.set_proxy_master_player_id(kMasterId);
    scrollReq.set_max_proxy_fee_gold(80);
    CraftSkillBookResponse scrollResp;
    PlayerCraftSystem::CraftSkillBook(buyer, scrollReq, scrollResp);
    ASSERT_FALSE(scrollResp.has_error_message()) << scrollResp.DebugString();
    EXPECT_EQ(kMasterId, scrollResp.crafted_book().crafter_player_id());
    EXPECT_EQ(6u, scrollResp.crafted_book().crafter_title_id());
    EXPECT_EQ("欧冶子", scrollResp.crafted_book().crafter_name());
    EXPECT_EQ(buyerGoldBefore - 250u, CurrencySystem::GetBalance(buyer, kCurrencyGold));

    // 5. 两笔 95% 净银两分成均落在买家出箱，Tick 投递发出确定性 MailAdmin.SendPersonalMail 后清空。
    const auto& outbox = tlsEcs.actorRegistry.get<PlayerMailOutboxComp>(buyer);
    ASSERT_EQ(2, outbox.entries_size());
    FlushOutboxDeliveries();
    EXPECT_EQ(0, outbox.entries_size());
    ASSERT_EQ(2u, sentMailRequests.size());
    EXPECT_EQ(kMasterId, sentMailRequests[0].recipient_player_id());
    EXPECT_EQ(95u, sentMailRequests[0].attachments().currencies(0).amount());
    EXPECT_EQ(kMasterId, sentMailRequests[1].recipient_player_id());
    EXPECT_EQ(76u, sentMailRequests[1].attachments().currencies(0).amount());

    // 6. 邮件发件通道未配置时 fail-closed 拒单且零扣费。
    mailSenderConfigured = false;
    const uint64_t goldBeforeFail = CurrencySystem::GetBalance(buyer, kCurrencyGold);
    EquipmentCraftChoice createProxy;
    createProxy.set_operation(EquipmentCraftChoice::CREATE_ITEM);
    createProxy.set_config_id(3101);
    createProxy.set_proxy_master_player_id(kMasterId);
    const auto blocked = CommitEquip(buyer, createProxy);
    EXPECT_NE(CommitEquipmentCraftResponse::APPLIED, blocked.outcome());
    EXPECT_EQ(goldBeforeFail, CurrencySystem::GetBalance(buyer, kCurrencyGold));
    EXPECT_EQ(0, outbox.entries_size());

    // 7. 从共享目录摘除后无法继续下单:现读到的是「目录里没有他」。
    mailSenderConfigured = true;
    directoryOnRedis.erase(kMasterId);
    PlayerCraftSystem::RemoveProxyStallForTest(kMasterId);
    const ProxyStallForRequest stallGone(kMasterId, ReadDirectoryEntry(kMasterId));
    PreviewEquipmentCraftRequest previewReq;
    *previewReq.mutable_choice() = createProxy;
    PreviewEquipmentCraftResponse previewResp;
    EXPECT_EQ(kEquipProxyMasterUnavailable, PlayerEquipmentV1System::Preview(buyer, previewReq, previewResp));
}

TEST_F(PlayerCraftQualityTest, SupportAndControlEnhancementFairBenefitWhileKeepingSpeedUnchanged) {
    GrantItem(buyer, kForgeMat, 400, false);
    gForcedQualityRoll = 9999; // 满 5 档品相

    // 1. 武器(3181)装 D03 施放治疗(103，满值 800 bps)：+0 -> 800，+10 -> 880(50% 份额)，+11 -> 884，+15 -> 900。
    const Guid weaponId = ForgeAndInstall(buyer, 3181, 1, 103, 9999);
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Equip(buyer, weaponId, 3));
    auto& equipBag = tlsEcs.actorRegistry.get<PlayerBagsComp>(buyer).bags[kEquipment];

    auto expectHealBps = [&](uint32_t expectedBps, uint32_t expectedCap) {
        EquipmentEffects effects;
        PlayerEquipmentV1System::CollectEffects(buyer, effects);
        EXPECT_EQ(expectedBps, effects.outgoing_heal_bps());
        EXPECT_TRUE(supportrules::ValidEquipmentSources(effects));
        ASSERT_GE(effects.support_sources_size(), 1);
        EXPECT_EQ(expectedCap, effects.support_sources(0).source_cap_bps());
        SupportEffectSummary summary;
        PlayerSupportEffectSystem::Build(buyer, summary);
        EXPECT_DOUBLE_EQ(static_cast<double>(expectedBps), summary.healing().total_bonus_bps());
        EXPECT_EQ(expectedCap, summary.healing().equipment_cap_bps());
    };

    expectHealBps(800u, 3200u);

    auto* wornWeapon = equipBag.GetItemCompByGuid(weaponId);
    ASSERT_NE(nullptr, wornWeapon);
    wornWeapon->mutable_equip()->set_enhance_level(10);
    expectHealBps(880u, 3520u);
    {
        BagItemInfo display;
        PlayerEquipSystem::FillItemDisplay(*wornWeapon, display);
        ASSERT_GE(display.fixed_affix_slots_size(), 1);
        EXPECT_EQ(880u, display.fixed_affix_slots(0).selected().value_bps());
    }

    wornWeapon->mutable_equip()->set_enhance_level(11);
    expectHealBps(884u, 3536u);
    wornWeapon->mutable_equip()->set_enhance_level(15);
    expectHealBps(900u, 3600u);

    // 2. 四件基础装全 +15 均装 D03 治疗：3600 bps 不被旧 3200 上限吞掉，且来源明细和严格恒等。
    const Guid hatId = ForgeAndInstall(buyer, 3182, 1, 103, 9999);
    const Guid armorId = ForgeAndInstall(buyer, 3183, 1, 103, 9999);
    const Guid shoesId = ForgeAndInstall(buyer, 3184, 1, 103, 9999);
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Equip(buyer, hatId, 4));
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Equip(buyer, armorId, 5));
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Equip(buyer, shoesId, 6));
    for (const Guid gid : {hatId, armorId, shoesId}) {
        auto* piece = equipBag.GetItemCompByGuid(gid);
        ASSERT_NE(nullptr, piece);
        piece->mutable_equip()->set_enhance_level(15);
    }
    expectHealBps(3600u, 3600u);

    // 3. 鞋子(3184) +15 速度红线：防御按 +25% 放大，基础速度(attr 11)增幅严格为 0！
    {
        const auto* wornShoes = equipBag.GetItemCompByGuid(shoesId);
        ASSERT_NE(nullptr, wornShoes);
        BagItemInfo shoesDisplay;
        PlayerEquipSystem::FillItemDisplay(*wornShoes, shoesDisplay);
        bool sawDefense = false;
        bool sawSpeed = false;
        for (const auto& line : shoesDisplay.base_attrs()) {
            if (line.attr_id() == 8u) {
                sawDefense = true;
                EXPECT_GT(line.enhance_bonus(), 0u);
            }
            if (line.attr_id() == 11u) {
                sawSpeed = true;
                EXPECT_EQ(0u, line.enhance_bonus());
            }
        }
        EXPECT_TRUE(sawDefense);
        EXPECT_TRUE(sawSpeed);
    }

    // 4. 控场命中(D05 封灵命中 105，满值 400 bps)在 +10/+11/+15 按 25% 克制份额受益：400 -> 420 -> 421 -> 425；四件 +15 -> 1700。
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Unequip(buyer, weaponId));
    const Guid ctrlWeaponId = ForgeAndInstall(buyer, 3181, 1, 105, 9999);
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Equip(buyer, ctrlWeaponId, 3));
    auto* ctrlWeapon = equipBag.GetItemCompByGuid(ctrlWeaponId);
    ASSERT_NE(nullptr, ctrlWeapon);
    ctrlWeapon->mutable_equip()->set_enhance_level(10);
    {
        EquipmentEffects effects;
        PlayerEquipmentV1System::CollectEffects(buyer, effects);
        EXPECT_EQ(420u, effects.ailment_hit_bps().at(1));
    }
    ctrlWeapon->mutable_equip()->set_enhance_level(11);
    {
        EquipmentEffects effects;
        PlayerEquipmentV1System::CollectEffects(buyer, effects);
        EXPECT_EQ(421u, effects.ailment_hit_bps().at(1));
    }
    ctrlWeapon->mutable_equip()->set_enhance_level(15);
    {
        EquipmentEffects effects;
        PlayerEquipmentV1System::CollectEffects(buyer, effects);
        EXPECT_EQ(425u, effects.ailment_hit_bps().at(1));
    }

    // 5. 纯输出 D01 物理攻击(101)在 +15 武器上不重复放大固定词条（基础伤害已享全额 +25%）。
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Unequip(buyer, ctrlWeaponId));
    const Guid dpsWeaponId = ForgeAndInstall(buyer, 3181, 1, 101, 9999);
    ASSERT_EQ(kSuccess, PlayerEquipSystem::Equip(buyer, dpsWeaponId, 3));
    auto* dpsWeapon = equipBag.GetItemCompByGuid(dpsWeaponId);
    ASSERT_NE(nullptr, dpsWeapon);
    dpsWeapon->mutable_equip()->set_enhance_level(15);
    {
        EquipmentEffects effects;
        PlayerEquipmentV1System::CollectEffects(buyer, effects);
        EXPECT_EQ(800u, effects.physical_attack_bps());
    }
}

TEST_F(PlayerCraftQualityTest, OfflineReputationTitleUnlockDigestAckAndWestMarketHotRankTop3) {
    // 1. 宗师已有 4 件极品（距百炼宗师 title=2 仅差 1 件），开启 24 小时代打摊位后下线。
    auto& masterCraft = tlsEcs.actorRegistry.get<PlayerCraftComp>(master);
    masterCraft.set_forge_mastery_exp(60);
    masterCraft.set_scroll_mastery_exp(60);
    masterCraft.set_supreme_forged_count(4);
    SetCraftProxyStallRequest stallReq;
    stallReq.set_open(true);
    stallReq.set_proxy_forge_fee_gold(100);
    stallReq.set_proxy_scroll_fee_gold(80);
    SetCraftProxyStallResponse stallResp;
    PlayerCraftSystem::SetProxyStall(master, stallReq, stallResp);
    ASSERT_EQ(0u, stallResp.error_message().id());

    // 模拟宗师下线离场。
    tlsEcs.playerList.erase(kMasterId);
    tlsEcs.actorRegistry.destroy(master);
    master = entt::null;

    // 2. 买家离线找宗师完成 1 单极品装备装条（手工费 100 -> 净 95）+ 1 单稀世技能书代制（手工费 80 -> 净 76）。
    //    宗师不在本节点,下单只认入口为这条请求现读的目录条目。
    const ProxyStallForRequest freshStall(kMasterId, ReadDirectoryEntry(kMasterId));
    GrantItem(buyer, kForgeMat, 40, false);
    GrantItem(buyer, equipcraft::kRareScrollPageConfigId, 1, false);
    GrantItem(buyer, equipcraft::kRareScrollInkConfigId, 1, true);

    EquipmentCraftChoice create;
    create.set_operation(EquipmentCraftChoice::CREATE_ITEM);
    create.set_config_id(3181);
    const auto created = CommitEquip(buyer, create);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, created.outcome());

    gForcedQualityRoll = 9999; // 5 档极品
    EquipmentCraftChoice install;
    install.set_operation(EquipmentCraftChoice::INSTALL_AFFIX);
    install.set_item_id(created.item_id());
    install.set_affix_slot(1);
    install.set_affix_id(103);
    install.set_proxy_master_player_id(kMasterId);
    const auto installed = CommitEquip(buyer, install);
    ASSERT_EQ(CommitEquipmentCraftResponse::APPLIED, installed.outcome());
    EXPECT_EQ(5u, installed.result_quality_tier());

    CraftSkillBookRequest rareReq;
    rareReq.set_mode(CraftSkillBookRequest::TARGETED_RARE);
    rareReq.set_scroll_id(2);
    rareReq.set_target_skill_table_id(10026);
    rareReq.set_expected_revision(0);
    rareReq.set_client_request_id(++nextKey);
    rareReq.set_proxy_master_player_id(kMasterId);
    rareReq.set_max_proxy_fee_gold(80);
    CraftSkillBookResponse rareResp;
    PlayerCraftSystem::CraftSkillBook(buyer, rareReq, rareResp);
    ASSERT_EQ(0u, rareResp.error_message().id()) << rareResp.DebugString();

    // 3. 宗师尚未上线，但西市列表实时叠加待回账口碑与热榜：单数 2、极品 5、稀世 1、近 24h 2 单 1 极品、hot_rank = 1。
    ListCraftProxyStallsResponse listWhileOffline;
    PlayerCraftSystem::ListProxyStalls(buyer, listWhileOffline);
    ASSERT_EQ(1, listWhileOffline.stalls_size());
    const auto& offlineRow = listWhileOffline.stalls(0);
    EXPECT_EQ(kMasterId, offlineRow.master_player_id());
    EXPECT_EQ(2u, offlineRow.proxy_orders_completed());
    EXPECT_EQ(5u, offlineRow.supreme_forged_count());
    EXPECT_EQ(1u, offlineRow.rare_books_crafted_count());
    EXPECT_EQ(2u, offlineRow.recent_24h_orders());
    EXPECT_EQ(1u, offlineRow.recent_24h_supreme());
    EXPECT_EQ(1u, offlineRow.hot_rank());

    // 4. 宗师重新登录载入旧档（仍为 4 件极品）：先模拟存盘失败，验证回滚且待回账不丢失。
    master = SpawnPlayer(kMasterId, "欧冶子", 1000);
    auto& reloadedCraft = tlsEcs.actorRegistry.get<PlayerCraftComp>(master);
    reloadedCraft.set_forge_mastery_exp(60);
    reloadedCraft.set_scroll_mastery_exp(60);
    reloadedCraft.set_supreme_forged_count(4);
    reloadedCraft.set_proxy_stall_open(true);
    reloadedCraft.set_proxy_forge_fee_gold(100);
    reloadedCraft.set_proxy_scroll_fee_gold(80);

    PlayerCraftSystem::SetPersistForTest(&FailPersist);
    // 取走已发起;存盘排不上时回滚存档,并把取走的增量原样还回台账(r2-craft#4)。
    EXPECT_TRUE(PlayerCraftSystem::DrainPendingProxyReputation(master));
    EXPECT_EQ(0u, reloadedCraft.proxy_orders_completed());
    EXPECT_EQ(4u, reloadedCraft.supreme_forged_count());
    EXPECT_EQ(2, reputationCounters[std::to_string(kMasterId) + ":o"]);
    EXPECT_EQ(171, reputationCounters[std::to_string(kMasterId) + ":g"]);

    // 恢复存盘成功：GetState 自动触发回账，解锁百炼宗师(title=2)，并产出完整未读营业战报。
    PlayerCraftSystem::SetPersistForTest(&DummyPersist);
    GetSkillCraftingStateResponse masterState;
    ASSERT_EQ(kSuccess, PlayerCraftSystem::GetState(master, masterState));
    EXPECT_EQ(2u, masterState.state().proxy_orders_completed());
    EXPECT_EQ(5u, masterState.state().supreme_forged_count());
    EXPECT_EQ(1u, masterState.state().rare_books_crafted_count());
    const auto& titles = masterState.state().unlocked_craft_title_ids();
    EXPECT_NE(titles.end(), std::find(titles.begin(), titles.end(), 2u));
    ASSERT_TRUE(masterState.state().has_unread_proxy_digest());
    const auto& digest = masterState.state().unread_proxy_digest();
    EXPECT_EQ(2u, digest.orders_completed());
    EXPECT_EQ(1u, digest.supreme_forged_count());
    EXPECT_EQ(1u, digest.rare_books_crafted_count());
    EXPECT_EQ(171u, digest.net_gold_earned());
    EXPECT_EQ("侠客甲", digest.last_buyer_name());
    EXPECT_EQ(1u << 1u, digest.newly_unlocked_title_mask());

    // 再次 GetState 不重复累加。
    GetSkillCraftingStateResponse secondState;
    ASSERT_EQ(kSuccess, PlayerCraftSystem::GetState(master, secondState));
    EXPECT_EQ(2u, secondState.state().proxy_orders_completed());
    EXPECT_EQ(2u, secondState.state().unread_proxy_digest().orders_completed());

    // 5. AckCraftProxyDigest 幂等清零未读战报。
    AckCraftProxyDigestRequest ackReq;
    AckCraftProxyDigestResponse ackResp;
    PlayerCraftSystem::AckProxyDigest(master, ackReq, ackResp);
    ASSERT_EQ(0u, ackResp.error_message().id());
    EXPECT_FALSE(ackResp.state().has_unread_proxy_digest());
    AckCraftProxyDigestResponse ackReplay;
    PlayerCraftSystem::AckProxyDigest(master, ackReq, ackReplay);
    ASSERT_EQ(0u, ackReplay.error_message().id());
    EXPECT_FALSE(ackReplay.state().has_unread_proxy_digest());

    // 6. 西市极品热榜 Top 3 排序与零成交不入榜校验。
    auto addRemoteMaster = [](uint64_t id, uint32_t orders24h, uint32_t supreme24h, uint32_t totalOrders) {
        CraftProxyStallInfo info;
        info.set_master_player_id(id);
        info.set_master_name("名匠" + std::to_string(id));
        info.set_forge_mastery_tier(equipcraft::kMasteryMaster);
        info.set_proxy_forge_fee_gold(80);
        info.set_proxy_orders_completed(totalOrders);
        PlayerCraftSystem::UpsertProxyStallForTest(info);
        for (uint32_t i = 0; i < orders24h; ++i) {
            PlayerCraftSystem::RecordProxyOrderReputation(id, i < supreme24h ? 1u : 0u, 0u, 76u, "路人");
        }
    };
    addRemoteMaster(920001, 2, 2, 0); // score = 2*3 + 2 = 8 -> Rank 1
    addRemoteMaster(920002, 3, 1, 0); // score = 1*3 + 3 = 6 -> Rank 2
    // kMasterId: score = 1*3 + 2 = 5 -> Rank 3
    addRemoteMaster(920003, 1, 0, 0); // score = 1 -> Rank 0 (4th)
    addRemoteMaster(920004, 0, 0, 0); // score = 0, no orders -> Rank 0

    ListCraftProxyStallsResponse rankedList;
    PlayerCraftSystem::ListProxyStalls(buyer, rankedList);
    std::map<uint64_t, uint32_t> ranks;
    for (const auto& s : rankedList.stalls()) {
        ranks[s.master_player_id()] = s.hot_rank();
    }
    EXPECT_EQ(1u, ranks[920001]);
    EXPECT_EQ(2u, ranks[920002]);
    EXPECT_EQ(3u, ranks[kMasterId]);
    EXPECT_EQ(0u, ranks[920003]);
    EXPECT_EQ(0u, ranks[920004]);
}

// r2-craft#4:回账以原子取走的数额为准。本节点镜像说有待回账、台账里已被别的节点取走时什么都不记;
// 取走的应答回来时宗师已离开本节点,原样还回台账,下次上线只记一次。
TEST_F(PlayerCraftQualityTest, ProxyReputationDrainTakesAtomicallyAndGivesBackWhenMasterLeft) {
    const std::string orders = std::to_string(kMasterId) + ":o";
    const auto takeMasterOffline = [this] {
        tlsEcs.playerList.erase(kMasterId);
        tlsEcs.actorRegistry.destroy(master);
        master = entt::null;
    };

    // 宗师离线时买家下单:本节点镜像与台账各记一单。
    takeMasterOffline();
    PlayerCraftSystem::RecordProxyOrderReputation(kMasterId, 1u, 0u, 95u, "侠客甲");
    ASSERT_EQ(1, reputationCounters[orders]);

    // 1. 别的节点已经取走(台账清空),本节点镜像还是旧值:宗师上线回账,什么都不记,镜像作废、不再发起。
    for (const char* suffix : {":o", ":s", ":g"}) reputationCounters.erase(std::to_string(kMasterId) + suffix);
    reputationBuyers.clear();
    master = SpawnPlayer(kMasterId, "欧冶子", 1000);
    const auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(master);
    EXPECT_TRUE(PlayerCraftSystem::DrainPendingProxyReputation(master));
    EXPECT_EQ(0u, craft.proxy_orders_completed());
    EXPECT_EQ(0u, craft.unread_proxy_digest_orders());
    EXPECT_FALSE(PlayerCraftSystem::DrainPendingProxyReputation(master));

    // 2. 取走已在台账执行、应答迟到,其间宗师离开本节点:应答回来时原样还回台账,存档不动;同一名宗师至多一次在途。
    takeMasterOffline();
    PlayerCraftSystem::RecordProxyOrderReputation(kMasterId, 0u, 1u, 76u, "侠客乙");
    master = SpawnPlayer(kMasterId, "欧冶子", 1000);
    deferReputationTakes = true;
    EXPECT_TRUE(PlayerCraftSystem::DrainPendingProxyReputation(master));
    EXPECT_EQ(0, reputationCounters[orders]);
    EXPECT_FALSE(PlayerCraftSystem::DrainPendingProxyReputation(master));
    takeMasterOffline();
    for (auto& reply : std::exchange(deferredReputationTakes, {})) reply();
    EXPECT_EQ(1, reputationCounters[orders]);
    EXPECT_EQ(1, reputationCounters[std::to_string(kMasterId) + ":r"]);
    EXPECT_EQ("侠客乙", reputationBuyers[kMasterId]);

    // 3. 宗师再上线:取到还回去的那一单,只记一次。
    deferReputationTakes = false;
    master = SpawnPlayer(kMasterId, "欧冶子", 1000);
    const auto& again = tlsEcs.actorRegistry.get<PlayerCraftComp>(master);
    EXPECT_TRUE(PlayerCraftSystem::DrainPendingProxyReputation(master));
    EXPECT_EQ(1u, again.proxy_orders_completed());
    EXPECT_EQ(1u, again.rare_books_crafted_count());
    EXPECT_EQ(76u, again.unread_proxy_digest_net_gold());
    EXPECT_EQ("侠客乙", again.unread_proxy_digest_last_buyer());
    EXPECT_FALSE(PlayerCraftSystem::DrainPendingProxyReputation(master));
    EXPECT_EQ(0, reputationCounters[orders]);
}

// 设计稿 §2.6:西市热榜按 UTC 小时分桶,近 24 小时 = 当前小时与前 23 个小时的桶之和。成交写进当前小时的桶,
// 不再往待回账表写 :24o / :24s(那两项只累加不归零,几天后就成了累计单数);桶键与待回账表同一 tag。
TEST_F(PlayerCraftQualityTest, ProxyHotRankingWritesCurrentHourBucketInsteadOfLedgerFields) {
    EXPECT_EQ("craft_proxy_hot:{ctl:7}:491234", PlayerCraftSystem::ProxyHotBucketKey(7, 491234));
    EXPECT_EQ("craft_proxy_reputation:{ctl:7}", PlayerCraftSystem::ProxyReputationLedgerKey(7));

    constexpr uint64_t kOfflineMasterId = 930001;
    const uint64_t hourBefore = TimeSystem::NowSecondsUTC() / 3600u;
    PlayerCraftSystem::RecordProxyOrderReputation(kOfflineMasterId, 1u, 0u, 95u, "侠客甲");
    PlayerCraftSystem::RecordProxyOrderReputation(kOfflineMasterId, 0u, 1u, 76u, "侠客乙");
    const uint64_t hourAfter = TimeSystem::NowSecondsUTC() / 3600u;

    uint32_t orders = 0;
    uint32_t supreme = 0;
    for (const auto& [bucket, counts] : hotBuckets) {
        EXPECT_EQ(kOfflineMasterId, bucket.second);
        EXPECT_GE(bucket.first, hourBefore);
        EXPECT_LE(bucket.first, hourAfter);
        orders += counts.first;
        supreme += counts.second;
    }
    EXPECT_EQ(2u, orders);
    EXPECT_EQ(1u, supreme);
    const std::string id = std::to_string(kOfflineMasterId);
    EXPECT_EQ(0u, reputationCounters.count(id + ":24o"));
    EXPECT_EQ(0u, reputationCounters.count(id + ":24s"));
    EXPECT_EQ(2, reputationCounters[id + ":o"]);
}

// 下单现读目录(docs/design/craft-proxy-offline-and-support-enhance.md §8):宗师不在本节点时,成交只认入口为这条请求现读的
// 目录条目,不认本节点 5 秒一刷的目录缓存;宗师就在本节点时认实体此刻的摊位。
TEST_F(PlayerCraftQualityTest, ProxyOrderForAbsentMasterTradesOnlyOnTheStallReadForThisRequest) {
    const auto openStallWithForgeFee = [this](uint64_t feeGold) {
        tlsEcs.actorRegistry.get<PlayerCraftComp>(master).set_forge_mastery_exp(60);
        SetCraftProxyStallRequest request;
        request.set_open(true);
        request.set_proxy_forge_fee_gold(feeGold);
        SetCraftProxyStallResponse response;
        PlayerCraftSystem::SetProxyStall(master, request, response);
        EXPECT_FALSE(response.has_error_message()) << response.DebugString();
    };
    const auto previewByMaster = [this](PreviewEquipmentCraftResponse& response) {
        PreviewEquipmentCraftRequest request;
        request.mutable_choice()->set_operation(EquipmentCraftChoice::CREATE_ITEM);
        request.mutable_choice()->set_config_id(3101);
        request.mutable_choice()->set_proxy_master_player_id(kMasterId);
        return PlayerEquipmentV1System::Preview(buyer, request, response);
    };
    // 摊位列表(出自本节点的目录缓存)里这名宗师的手工费;0 = 列表里没有他。
    const auto listedForgeFee = [this]() -> uint64_t {
        ListCraftProxyStallsResponse stalls;
        PlayerCraftSystem::ListProxyStalls(buyer, stalls);
        for (const auto& stall : stalls.stalls()) {
            if (stall.master_player_id() == kMasterId) return stall.proxy_forge_fee_gold();
        }
        return 0;
    };
    GrantItem(buyer, kForgeMat, 50, false);

    // 1. 宗师在本节点开摊(手工费 100)后离开本节点:目录和本节点的缓存里都是 100。
    openStallWithForgeFee(100);
    tlsEcs.playerList.erase(kMasterId);
    tlsEcs.actorRegistry.destroy(master);
    master = entt::null;
    EXPECT_EQ(100u, listedForgeFee());

    // 2. 入口没为这条请求读到条目(没读、Redis 不通、超过期限):缓存里明明有摊位,也不成交。
    {
        PreviewEquipmentCraftResponse response;
        EXPECT_EQ(kEquipProxyMasterUnavailable, previewByMaster(response));
    }
    //    为别的宗师读的条目不能拿来用。
    {
        const ProxyStallForRequest otherMaster(kMasterId + 1, ReadDirectoryEntry(kMasterId));
        PreviewEquipmentCraftResponse response;
        EXPECT_EQ(kEquipProxyMasterUnavailable, previewByMaster(response));
    }

    // 3. 宗师在别的节点把手工费改成 60:目录已经是新的,本节点的缓存还是 100。现读到 60 就按 60 报价,缓存跟着更新。
    {
        CraftProxyStallInfo changed;
        ASSERT_TRUE(changed.ParseFromString(directoryOnRedis.at(kMasterId)));
        changed.set_proxy_forge_fee_gold(60);
        directoryOnRedis[kMasterId] = changed.SerializeAsString();
    }
    EXPECT_EQ(100u, listedForgeFee());
    {
        const ProxyStallForRequest freshStall(kMasterId, ReadDirectoryEntry(kMasterId));
        PreviewEquipmentCraftResponse response;
        ASSERT_EQ(kSuccess, previewByMaster(response));
        EXPECT_EQ(60u, response.preview().proxy_fee_gold());
    }
    EXPECT_EQ(60u, listedForgeFee());

    // 4. 宗师在别的节点收了摊:目录里没有他了,缓存里还有。现读到「没有摊位」就拒绝,缓存里的也摘掉。
    directoryOnRedis.erase(kMasterId);
    {
        const ProxyStallForRequest stallGone(kMasterId, ReadDirectoryEntry(kMasterId));
        PreviewEquipmentCraftResponse response;
        EXPECT_EQ(kEquipProxyMasterUnavailable, previewByMaster(response));
    }
    EXPECT_EQ(0u, listedForgeFee());

    // 5. 宗师回到本节点(手工费 80):认实体此刻的摊位,不用现读;带着一份别处读来的条目(90)也不看它。
    master = SpawnPlayer(kMasterId, "欧冶子", 1000);
    openStallWithForgeFee(80);
    {
        PreviewEquipmentCraftResponse response;
        ASSERT_EQ(kSuccess, previewByMaster(response));
        EXPECT_EQ(80u, response.preview().proxy_fee_gold());
    }
    {
        CraftProxyStallInfo readElsewhere;
        ASSERT_TRUE(readElsewhere.ParseFromString(directoryOnRedis.at(kMasterId)));
        readElsewhere.set_proxy_forge_fee_gold(90);
        const ProxyStallForRequest staleRead(kMasterId, readElsewhere);
        PreviewEquipmentCraftResponse response;
        ASSERT_EQ(kSuccess, previewByMaster(response));
        EXPECT_EQ(80u, response.preview().proxy_fee_gold());
    }
}

// 现读目录恰好作答一次:目录的应答和期限谁先到算谁的,后到的不算。读发不出去、目录答不上来,都当场按「没读到」作答。
TEST_F(PlayerCraftQualityTest, ProxyStallReadForRequestIsAnsweredExactlyOnceByReplyOrDeadline) {
    struct Outcome {
        int calls{0};
        bool answered{false};
        bool hasStall{false};
    };
    const auto readInto = [](Outcome& outcome) {
        PlayerCraftSystem::ReadProxyStallForRequest(
            kMasterId, [&outcome](bool answered, std::optional<CraftProxyStallInfo> stall) {
                ++outcome.calls;
                outcome.answered = answered;
                outcome.hasStall = stall.has_value();
            });
    };

    // 1. 读发不出去(Redis 没连上):当场按「没读到」作答。
    PlayerCraftSystem::SetProxyStallDirectoryReaderForTest(
        [](uint32_t, uint64_t, PlayerCraftSystem::ProxyStallReadDone) { return false; });
    Outcome notSent;
    readInto(notSent);
    EXPECT_EQ(1, notSent.calls);
    EXPECT_FALSE(notSent.answered);

    // 2. 发出去了,目录答不上来(结果未知或 Redis 拒绝):没读到。
    PlayerCraftSystem::SetProxyStallDirectoryReaderForTest(
        [](uint32_t, uint64_t, PlayerCraftSystem::ProxyStallReadDone answered) {
            answered(false, std::nullopt);
            return true;
        });
    Outcome noReply;
    readInto(noReply);
    EXPECT_EQ(1, noReply.calls);
    EXPECT_FALSE(noReply.answered);

    // 3. 读出口收下不答,由用例决定什么时候答:期限靠真的事件循环计时。
    muduo::net::EventLoop loop;
    std::vector<PlayerCraftSystem::ProxyStallReadDone> heldAnswers;
    PlayerCraftSystem::SetProxyStallDirectoryReaderForTest(
        [&heldAnswers](uint32_t, uint64_t, PlayerCraftSystem::ProxyStallReadDone answered) {
            heldAnswers.push_back(std::move(answered));
            return true;
        });
    Outcome answeredInTime;
    Outcome answeredLate;
    readInto(answeredInTime);
    readInto(answeredLate);
    ASSERT_EQ(2u, heldAnswers.size());
    EXPECT_EQ(0, answeredInTime.calls);
    EXPECT_EQ(0, answeredLate.calls);

    // 第一次读:目录在期限内答了「挂着摊位」。
    CraftProxyStallInfo stall;
    stall.set_master_player_id(kMasterId);
    heldAnswers[0](true, stall);
    EXPECT_EQ(1, answeredInTime.calls);
    EXPECT_TRUE(answeredInTime.answered);
    EXPECT_TRUE(answeredInTime.hasStall);

    // 让事件循环走过期限:第二次读到期按「没读到」作答;第一次读已经答过,期限到了不再回调。
    loop.runAfter(std::chrono::duration<double>(kProxyStallReadForRequestDeadline).count() + 0.2, [&loop] { loop.quit(); });
    loop.loop();
    EXPECT_EQ(1, answeredInTime.calls);
    EXPECT_EQ(1, answeredLate.calls);
    EXPECT_FALSE(answeredLate.answered);

    // 期限之后目录的应答才到:不算数,不会让已经被拒的这一单再执行一次。
    heldAnswers[1](true, stall);
    EXPECT_EQ(1, answeredLate.calls);
    EXPECT_FALSE(answeredLate.answered);
}

// 设计稿 §2.6:刷新读「最新小时 + 前 23 个小时」共 24 个桶,桶和整体覆盖本节点镜像(两次刷新之间写穿的增量由它接替);
// 一单在第 23 个小时后仍在窗口里,第 24 个小时出窗;读取结果未知时保留旧镜像。
TEST_F(PlayerCraftQualityTest, ProxyHotRankingRefreshCountsLast24HourBucketsAndKeepsMirrorWhenUnknown) {
    const auto keys = PlayerCraftSystem::ProxyHotWindowBucketKeys(7, 1000);
    ASSERT_EQ(24u, keys.size());
    EXPECT_EQ("craft_proxy_hot:{ctl:7}:1000", keys.front());
    EXPECT_EQ("craft_proxy_hot:{ctl:7}:977", keys.back());

    constexpr uint64_t kRemoteMasterId = 930002;
    CraftProxyStallInfo info;
    info.set_master_player_id(kRemoteMasterId);
    info.set_master_name("名匠930002");
    info.set_forge_mastery_tier(equipcraft::kMasteryMaster);
    info.set_proxy_forge_fee_gold(80);
    PlayerCraftSystem::UpsertProxyStallForTest(info);
    PlayerCraftSystem::RecordProxyOrderReputation(kRemoteMasterId, 1u, 0u, 76u, "路人");
    ASSERT_EQ(1u, hotBuckets.size());
    const uint64_t orderHour = hotBuckets.begin()->first.first;

    const auto recent24h = [this, masterId = kRemoteMasterId]() -> std::pair<uint32_t, uint32_t> {
        ListCraftProxyStallsResponse list;
        PlayerCraftSystem::ListProxyStalls(buyer, list);
        for (const auto& s : list.stalls()) {
            if (s.master_player_id() == masterId) return {s.recent_24h_orders(), s.recent_24h_supreme()};
        }
        return {0u, 0u};
    };
    const std::pair<uint32_t, uint32_t> oneSupremeOrder{1u, 1u};
    const std::pair<uint32_t, uint32_t> none{0u, 0u};
    EXPECT_EQ(oneSupremeOrder, recent24h()); // 本节点写穿,刷新前就能看到

    PlayerCraftSystem::RefreshProxyHotRanking(orderHour + 23);
    EXPECT_EQ(oneSupremeOrder, recent24h());
    hotReadUnknown = true;
    PlayerCraftSystem::RefreshProxyHotRanking(orderHour + 24);
    EXPECT_EQ(oneSupremeOrder, recent24h());
    hotReadUnknown = false;
    PlayerCraftSystem::RefreshProxyHotRanking(orderHour + 24);
    EXPECT_EQ(none, recent24h());
}

// r2-craft#2:未学书架有上界。满了制书、开卷都拒绝且不动材料与银两(悬赏揭榜已迁 trade,不再往书架加书)。
TEST_F(PlayerCraftQualityTest, BookshelfCapRejectsCraftAndUnsealWithoutSideEffects) {
    auto fillShelf = [](PlayerCraftComp& craft, uint64_t firstBookId) {
        while (static_cast<uint32_t>(craft.skill_books_size()) < equipcraft::kMaxBookshelfBooks) {
            auto* book = craft.add_skill_books();
            book->set_book_id(firstBookId++);
            book->set_skill_table_id(12020);
            book->set_scroll_id(3);
            book->set_rarity_tier(0);
            book->set_bound(false);
        }
    };
    auto& buyerCraft = tlsEcs.actorRegistry.get<PlayerCraftComp>(buyer);
    fillShelf(buyerCraft, 1);
    buyerCraft.set_next_book_seq(equipcraft::kMaxBookshelfBooks + 1);

    // 封一本入包(书架 99),再补满到 100:手里有一枚可开卷的封卷道籍。
    SealSkillBookRequest sealReq;
    sealReq.set_book_id(1);
    sealReq.set_expected_revision(0);
    sealReq.set_client_request_id(++nextKey);
    SealSkillBookResponse sealResp;
    PlayerCraftSystem::SealSkillBook(buyer, sealReq, sealResp);
    ASSERT_FALSE(sealResp.has_error_message()) << sealResp.DebugString();
    fillShelf(buyerCraft, 1000);
    ASSERT_EQ(static_cast<int>(equipcraft::kMaxBookshelfBooks), buyerCraft.skill_books_size());

    // 1. 制书:书架满,拒绝,残页与银两都不动。
    GrantItem(buyer, equipcraft::kScrollFragmentConfigId, 40, false);
    const uint64_t goldBefore = CurrencySystem::GetBalance(buyer, kCurrencyGold);
    CraftSkillBookRequest craftReq;
    craftReq.set_mode(CraftSkillBookRequest::RANDOM_REGULAR);
    craftReq.set_scroll_id(3);
    craftReq.set_expected_revision(1);
    craftReq.set_client_request_id(++nextKey);
    CraftSkillBookResponse craftResp;
    PlayerCraftSystem::CraftSkillBook(buyer, craftReq, craftResp);
    ASSERT_TRUE(craftResp.has_error_message());
    EXPECT_EQ(static_cast<uint32_t>(kSkillBookshelfFull), craftResp.error_message().id());
    EXPECT_EQ(40u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kScrollFragmentConfigId));
    EXPECT_EQ(goldBefore, CurrencySystem::GetBalance(buyer, kCurrencyGold));
    EXPECT_EQ(static_cast<int>(equipcraft::kMaxBookshelfBooks), buyerCraft.skill_books_size());
    EXPECT_EQ(1u, buyerCraft.scroll_craft_revision());

    // 2. 开卷:书架满,拒绝,封卷道籍留在背包。
    UnsealSkillBookRequest unsealReq;
    unsealReq.set_item_id(sealResp.item_id());
    unsealReq.set_expected_revision(1);
    unsealReq.set_client_request_id(++nextKey);
    UnsealSkillBookResponse unsealResp;
    PlayerCraftSystem::UnsealSkillBook(buyer, unsealReq, unsealResp);
    ASSERT_TRUE(unsealResp.has_error_message());
    EXPECT_EQ(static_cast<uint32_t>(kSkillBookshelfFull), unsealResp.error_message().id());
    EXPECT_EQ(1u, InventoryOf(buyer).GetTotalItemCount(equipcraft::kSealedSkillBookConfigId));
    EXPECT_EQ(static_cast<int>(equipcraft::kMaxBookshelfBooks), buyerCraft.skill_books_size());
}

// 摊位目录的写入要确认(craft-proxy-offline-and-support-enhance.md §7)。以前发布是发了就不管:命令没发出去、结果未知都没人重发,
// 丢一次,别的节点就一直按旧的手工费和「同队免费」成交。现在没确认的发布每一拍重发,宗师离开本节点也照发;
// 宗师在线时,目录每次整表读回都按实体对账。
TEST_F(PlayerCraftQualityTest, ProxyStallDirectoryWritesAreResentUntilConfirmedAndOnlineMastersAreReconciled) {
    // 内存里的目录写出口:记下每次写入,由用例决定连不连得上、确不确认。
    struct DirectoryWrite {
        uint64_t masterId{0};
        std::optional<std::string> stallBytes; // 为空 = 删掉这名宗师的条目
        PlayerCraftSystem::ProxyStallWriteDone written;
    };
    std::vector<DirectoryWrite> writes;
    bool redisReachable = false;
    PlayerCraftSystem::SetProxyStallDirectoryWriterForTest(
        [&writes, &redisReachable](const PlayerCraftSystem::ProxyStallWrite& write,
                                   PlayerCraftSystem::ProxyStallWriteDone written) {
            if (!redisReachable) return false;
            writes.push_back(DirectoryWrite{write.masterId, write.stallBytes, std::move(written)});
            return true;
        });
    const auto stallOf = [](const DirectoryWrite& write) {
        CraftProxyStallInfo stall;
        if (write.stallBytes.has_value()) EXPECT_TRUE(stall.ParseFromString(*write.stallBytes));
        return stall;
    };
    const auto setStall = [this](bool open, uint64_t forgeFeeGold) {
        SetCraftProxyStallRequest request;
        request.set_open(open);
        request.set_proxy_forge_fee_gold(forgeFeeGold);
        SetCraftProxyStallResponse response;
        PlayerCraftSystem::SetProxyStall(master, request, response);
        EXPECT_FALSE(response.has_error_message()) << response.DebugString();
    };
    const auto resend = [] { PlayerCraftSystem::ResendUnconfirmedProxyStallPublishesForTest(); };
    tlsEcs.actorRegistry.get<PlayerCraftComp>(master).set_forge_mastery_exp(60);

    // 1. Redis 连不上:开摊的发布发不出去,先记着,每一拍再试。
    setStall(true, 80);
    resend();
    EXPECT_TRUE(writes.empty());

    // 2. 连上之后的下一拍补发,内容是开摊时的手工费。
    redisReachable = true;
    resend();
    ASSERT_EQ(1u, writes.size());
    EXPECT_EQ(kMasterId, writes[0].masterId);
    EXPECT_EQ(80u, stallOf(writes[0]).proxy_forge_fee_gold());

    // 3. 没等到确认宗师又改了价:只认最新这次。旧那次迟到的确认不算数,否则新价就没人重发了。
    setStall(true, 100);
    ASSERT_EQ(2u, writes.size());
    EXPECT_EQ(100u, stallOf(writes[1]).proxy_forge_fee_gold());
    writes[0].written(true);
    resend();
    ASSERT_EQ(3u, writes.size()) << "an older write's confirmation must not settle the newer publish";
    EXPECT_EQ(100u, stallOf(writes[2]).proxy_forge_fee_gold());
    writes[2].written(true);
    resend();
    EXPECT_EQ(3u, writes.size()) << "a confirmed publish is not resent";

    // 4. 结果未知(断连、Redis 没照办)不算确认,接着重发。
    setStall(true, 90);
    ASSERT_EQ(4u, writes.size());
    writes[3].written(false);
    resend();
    ASSERT_EQ(5u, writes.size());
    EXPECT_EQ(90u, stallOf(writes[4]).proxy_forge_fee_gold());

    // 5. 发布还没确认宗师就离开了本节点(下线、换节点):照样重发他最后要发布的内容,直到确认。
    tlsEcs.playerList.erase(kMasterId);
    tlsEcs.actorRegistry.destroy(master);
    master = entt::null;
    resend();
    ASSERT_EQ(6u, writes.size());
    EXPECT_EQ(kMasterId, writes[5].masterId);
    EXPECT_EQ(90u, stallOf(writes[5]).proxy_forge_fee_gold());
    writes[5].written(true);
    resend();
    EXPECT_EQ(6u, writes.size());

    // 6. 宗师回到本节点开摊(手工费 70),发布已确认。之后每次整表读回都按实体对账:
    master = SpawnPlayer(kMasterId, "欧冶子", 1000);
    tlsEcs.actorRegistry.get<PlayerCraftComp>(master).set_forge_mastery_exp(60);
    setStall(true, 70);
    ASSERT_EQ(7u, writes.size());
    writes[6].written(true);
    const CraftProxyStallInfo liveStall = stallOf(writes[6]);

    //    目录和实体一致:不动。
    PlayerCraftSystem::ApplyProxyStallDirectoryReadForTest({liveStall});
    EXPECT_EQ(7u, writes.size());

    //    目录里没有他(Redis 主从切换丢了确认过的写入):照实体补发。
    PlayerCraftSystem::ApplyProxyStallDirectoryReadForTest({});
    ASSERT_EQ(8u, writes.size());
    EXPECT_EQ(70u, stallOf(writes[7]).proxy_forge_fee_gold());
    writes[7].written(true);

    //    目录里是旧条款(别处迟到的写入盖掉了新的):照实体改回来。
    CraftProxyStallInfo staleStall = liveStall;
    staleStall.set_proxy_forge_fee_gold(60);
    staleStall.set_team_free_proxy(true);
    PlayerCraftSystem::ApplyProxyStallDirectoryReadForTest({staleStall});
    ASSERT_EQ(9u, writes.size());
    EXPECT_EQ(70u, stallOf(writes[8]).proxy_forge_fee_gold());
    EXPECT_FALSE(stallOf(writes[8]).team_free_proxy());
    writes[8].written(true);

    //    冻结中的实体不算数(归属可能已经到了别的节点,这边再发就是拿旧内容去盖):不补发,也不删。
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(master);
    PlayerCraftSystem::ApplyProxyStallDirectoryReadForTest({staleStall});
    EXPECT_EQ(9u, writes.size());
    tlsEcs.actorRegistry.remove<PlayerFrozenComp>(master);

    // 7. 宗师收了摊,目录里却还挂着(删除丢了):对账时删掉,买家的列表里也不再有他。
    setStall(false, 0);
    ASSERT_EQ(10u, writes.size());
    EXPECT_FALSE(writes[9].stallBytes.has_value());
    writes[9].written(true);
    PlayerCraftSystem::ApplyProxyStallDirectoryReadForTest({liveStall});
    ASSERT_EQ(11u, writes.size());
    EXPECT_EQ(kMasterId, writes[10].masterId);
    EXPECT_FALSE(writes[10].stallBytes.has_value());
    ListCraftProxyStallsResponse listed;
    PlayerCraftSystem::ListProxyStalls(buyer, listed);
    EXPECT_EQ(0, listed.stalls_size());

    PlayerCraftSystem::SetProxyStallDirectoryWriterForTest({});
}

// ── 摊位、口碑、热榜归宗师的归属区(craft-proxy-offline-and-support-enhance.md §9)──

// 本节点是 zoneId 区的节点;析构时恢复成没装节点信息(GetZoneId() = 0)。
class ScopedLocalZone {
public:
    explicit ScopedLocalZone(uint32_t zoneId) {
        node.set_zone_id(zoneId);
        InstallLocalNodeInfo(&node);
    }
    ~ScopedLocalZone() { InstallLocalNodeInfo(nullptr); }
    ScopedLocalZone(const ScopedLocalZone&) = delete;
    ScopedLocalZone& operator=(const ScopedLocalZone&) = delete;

private:
    NodeInfo node;
};

class PlayerCraftHomeZoneTest : public PlayerCraftQualityTest {
protected:
    void SetHomeZone(entt::entity player, uint32_t zoneId) {
        tlsEcs.actorRegistry.emplace_or_replace<PlayerHomeZoneComp>(player).homeZoneId = zoneId;
    }

    void SetMasterStall(bool open, uint64_t forgeFeeGold) {
        tlsEcs.actorRegistry.get<PlayerCraftComp>(master).set_forge_mastery_exp(60);
        SetCraftProxyStallRequest request;
        request.set_open(open);
        request.set_proxy_forge_fee_gold(forgeFeeGold);
        SetCraftProxyStallResponse response;
        PlayerCraftSystem::SetProxyStall(master, request, response);
        EXPECT_FALSE(response.has_error_message()) << response.DebugString();
    }

    void TakeMasterOffline() {
        tlsEcs.playerList.erase(kMasterId);
        tlsEcs.actorRegistry.destroy(master);
        master = entt::null;
    }

    // zoneId 区目录里这名宗师的手工费;0 = 目录里没有他。
    uint64_t FeeInDirectory(uint32_t zoneId, uint64_t masterId = kMasterId) {
        const auto& directory = directoriesOnRedis[zoneId];
        const auto entry = directory.find(masterId);
        if (entry == directory.end()) return 0;
        CraftProxyStallInfo stall;
        EXPECT_TRUE(stall.ParseFromString(entry->second));
        return stall.proxy_forge_fee_gold();
    }

    // 买家的摊位列表里这名宗师的手工费;0 = 列表里没有他。
    uint64_t FeeInBuyerList() {
        ListCraftProxyStallsResponse listed;
        PlayerCraftSystem::ListProxyStalls(buyer, listed);
        for (const auto& stall : listed.stalls()) {
            if (stall.master_player_id() == kMasterId) return stall.proxy_forge_fee_gold();
        }
        return 0;
    }

    static CraftProxyStallInfo StallOf(uint64_t masterId, uint64_t forgeFeeGold) {
        CraftProxyStallInfo stall;
        stall.set_master_player_id(masterId);
        stall.set_master_name("名匠" + std::to_string(masterId));
        stall.set_forge_mastery_tier(equipcraft::kMasteryMaster);
        stall.set_proxy_forge_fee_gold(forgeFeeGold);
        return stall;
    }

    uint32_t HotOrdersInZone(uint32_t zoneId) {
        uint32_t orders = 0;
        for (const auto& [_, counts] : hotBucketsByZone[zoneId]) orders += counts.first;
        return orders;
    }

    static std::string OrdersField(uint64_t masterId) { return std::to_string(masterId) + ":o"; }
};

// 以前照节点所在区写:1 区的宗师到 2 区做客,摊位就发布进 2 区的目录,他回家之后没有节点再去对账,2 区永远挂着旧条款。
TEST_F(PlayerCraftHomeZoneTest, VisitingMasterIsListedInHisHomeZoneOnly) {
    const ScopedLocalZone visitedZone(2);
    SetHomeZone(master, 1);

    // 开摊、改价、收摊都落在归属区的目录,做客区的目录里从头到尾没有他。
    SetMasterStall(true, 80);
    EXPECT_EQ(80u, FeeInDirectory(1));
    SetMasterStall(true, 100);
    EXPECT_EQ(100u, FeeInDirectory(1));
    EXPECT_TRUE(directoriesOnRedis[2].empty());

    // 站在同一个节点上的买家看得到他(面对面);他一走,这边的列表里就没有他了,归属区的摊位照样挂着。
    EXPECT_EQ(100u, FeeInBuyerList());
    TakeMasterOffline();
    EXPECT_EQ(0u, FeeInBuyerList());
    EXPECT_EQ(100u, FeeInDirectory(1));

    // 再来做客时收摊:从归属区的目录里删掉。
    master = SpawnPlayer(kMasterId, "欧冶子", 1000);
    SetHomeZone(master, 1);
    SetMasterStall(false, 0);
    EXPECT_EQ(0u, FeeInDirectory(1));
}

// 从存档建好实体、进了场景之后发布一次:那时归属区已经写进实体。关着摊的不发布。
TEST_F(PlayerCraftHomeZoneTest, LoadedMasterPublishesOnceHomeZoneIsKnown) {
    const ScopedLocalZone visitedZone(2);
    auto& craft = tlsEcs.actorRegistry.get<PlayerCraftComp>(master);
    craft.set_forge_mastery_exp(60);
    craft.set_proxy_forge_fee_gold(90);
    PlayerCraftSystem::OnPlayerLoaded(master);
    EXPECT_TRUE(directoriesOnRedis[1].empty());

    craft.set_proxy_stall_open(true);
    SetHomeZone(master, 1);
    PlayerCraftSystem::OnPlayerLoaded(master);
    EXPECT_EQ(90u, FeeInDirectory(1));
    EXPECT_TRUE(directoriesOnRedis[2].empty());
}

// 归属区还不知道(0)时按本节点的区算;知道之后按归属区沿合服映射解析到的最终区算。
TEST_F(PlayerCraftHomeZoneTest, MarketZoneFollowsMergedZonesAndFallsBackToTheNodeZone) {
    const ScopedLocalZone nodeZone(7);
    SetHomeZone(master, 0);
    SetMasterStall(true, 80);
    EXPECT_EQ(80u, FeeInDirectory(7));

    // 3 区合进 5 区、5 区又合进 7 区:3 区的宗师就挂在 7 区,不是来做客的。
    ASSERT_TRUE(PlayerCraftSystem::SetMergedZonesForTest({{3, 5}, {5, 7}}));
    SetHomeZone(master, 3);
    SetMasterStall(true, 100);
    EXPECT_EQ(100u, FeeInDirectory(7));
    EXPECT_TRUE(directoriesOnRedis[3].empty());
    EXPECT_TRUE(directoriesOnRedis[5].empty());

    // 成环的映射整份不用,沿用上一份。
    EXPECT_FALSE(PlayerCraftSystem::SetMergedZonesForTest({{3, 5}, {5, 3}}));
    SetMasterStall(true, 90);
    EXPECT_EQ(90u, FeeInDirectory(7));
}

// 源区的节点合服之后还会跑一段时间:它上面的玩家归属区已经是最终区,列表、现读、发布都走最终区的目录。
TEST_F(PlayerCraftHomeZoneTest, SourceZoneNodeServesTheFinalZoneMarketAfterMerge) {
    const ScopedLocalZone nodeZone(5);
    ASSERT_TRUE(PlayerCraftSystem::SetMergedZonesForTest({{5, 7}}));
    SetHomeZone(master, 7);
    SetMasterStall(true, 100);
    EXPECT_EQ(100u, FeeInDirectory(7));
    EXPECT_TRUE(directoriesOnRedis[5].empty());

    std::optional<CraftProxyStallInfo> read;
    PlayerCraftSystem::ReadProxyStallForRequest(kMasterId, [&read](bool answered, std::optional<CraftProxyStallInfo> stall) {
        EXPECT_TRUE(answered);
        read = std::move(stall);
    });
    ASSERT_TRUE(read.has_value());
    EXPECT_EQ(100u, read->proxy_forge_fee_gold());
}

// 整表读回的是本区目录,看不到来做客的宗师:逐个单独读归属区目录里他那一条来对账。
TEST_F(PlayerCraftHomeZoneTest, VisitingMasterIsReconciledAgainstHisHomeZoneEntry) {
    const ScopedLocalZone visitedZone(2);
    SetHomeZone(master, 1);
    SetMasterStall(true, 100);
    const std::string live = directoriesOnRedis[1].at(kMasterId);

    // 一致:只读不写。整表读回来的本区目录里没有他,也不会把他补进去。
    directoryReads = 0;
    PlayerCraftSystem::ReconcileVisitingProxyStallsForTest();
    EXPECT_EQ(1, directoryReads);
    PlayerCraftSystem::ApplyProxyStallDirectoryReadForTest({});
    EXPECT_TRUE(directoriesOnRedis[2].empty());

    // 确认过的写入丢了、被迟到的旧内容盖掉:照实体补回来。
    directoriesOnRedis[1].clear();
    PlayerCraftSystem::ReconcileVisitingProxyStallsForTest();
    EXPECT_EQ(live, directoriesOnRedis[1].at(kMasterId));
    directoriesOnRedis[1][kMasterId] = StallOf(kMasterId, 60).SerializeAsString();
    PlayerCraftSystem::ReconcileVisitingProxyStallsForTest();
    EXPECT_EQ(live, directoriesOnRedis[1].at(kMasterId));

    // 冻结中的实体不算数。
    directoriesOnRedis[1].clear();
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(master);
    PlayerCraftSystem::ReconcileVisitingProxyStallsForTest();
    EXPECT_TRUE(directoriesOnRedis[1].empty());
    tlsEcs.actorRegistry.remove<PlayerFrozenComp>(master);

    // 收了摊,目录里却还挂着(删除丢了):删掉。
    SetMasterStall(false, 0);
    directoriesOnRedis[1][kMasterId] = live;
    PlayerCraftSystem::ReconcileVisitingProxyStallsForTest();
    EXPECT_TRUE(directoriesOnRedis[1].empty());

    // 目录答不上来:什么都不动。
    directoriesOnRedis[1][kMasterId] = live;
    PlayerCraftSystem::SetProxyStallDirectoryReaderForTest(
        [](uint32_t, uint64_t, PlayerCraftSystem::ProxyStallReadDone answered) {
            answered(false, std::nullopt);
            return true;
        });
    PlayerCraftSystem::ReconcileVisitingProxyStallsForTest();
    EXPECT_EQ(live, directoriesOnRedis[1].at(kMasterId));

    // 应答在途时他回了家(这里用改归属区模拟):这份应答不算数。
    PlayerCraftSystem::ProxyStallReadDone held;
    PlayerCraftSystem::SetProxyStallDirectoryReaderForTest(
        [&held](uint32_t, uint64_t, PlayerCraftSystem::ProxyStallReadDone answered) {
            held = std::move(answered);
            return true;
        });
    PlayerCraftSystem::ReconcileVisitingProxyStallsForTest();
    SetHomeZone(master, 2);
    held(true, StallOf(kMasterId, 60));
    EXPECT_EQ(live, directoriesOnRedis[1].at(kMasterId));

    // 在家的宗师、手艺不够开摊的宗师不单独读。
    held = nullptr;
    PlayerCraftSystem::ReconcileVisitingProxyStallsForTest();
    SetHomeZone(master, 1);
    tlsEcs.actorRegistry.get<PlayerCraftComp>(master).set_forge_mastery_exp(0);
    PlayerCraftSystem::ReconcileVisitingProxyStallsForTest();
    EXPECT_FALSE(static_cast<bool>(held));
}

// 口碑与热榜记进归属区:做客时的成交不进做客区的热榜与台账,做客期间也不去取别的单,回家再取。
TEST_F(PlayerCraftHomeZoneTest, ReputationGoesToTheHomeZoneLedgerAndIsDrainedAtHome) {
    {
        const ScopedLocalZone visitedZone(2);
        SetHomeZone(master, 1);

        // 他就在本节点且可写:口碑当场进存档,热榜记在归属区。
        PlayerCraftSystem::RecordProxyOrderReputation(kMasterId, 1u, 0u, 95u, "侠客甲");
        EXPECT_EQ(1u, tlsEcs.actorRegistry.get<PlayerCraftComp>(master).proxy_orders_completed());
        EXPECT_EQ(1u, HotOrdersInZone(1));
        EXPECT_EQ(0u, HotOrdersInZone(2));

        // 他在本节点但冻结着:待回账进归属区的台账。做客期间不取。
        tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(master);
        PlayerCraftSystem::RecordProxyOrderReputation(kMasterId, 0u, 0u, 95u, "侠客乙");
        tlsEcs.actorRegistry.remove<PlayerFrozenComp>(master);
        EXPECT_EQ(1, reputationCountersByZone[1][OrdersField(kMasterId)]);
        EXPECT_TRUE(reputationCountersByZone[2].empty());
        EXPECT_FALSE(PlayerCraftSystem::DrainPendingProxyReputation(master));

        // 不在本节点的宗师:他的摊位是从本区目录读来的,就记在本区。
        PlayerCraftSystem::RecordProxyOrderReputation(930001, 0u, 0u, 95u, "侠客甲");
        EXPECT_EQ(1, reputationCountersByZone[2][OrdersField(930001)]);
        EXPECT_EQ(1u, HotOrdersInZone(2));
    }

    // 回到家:连同家里这边新记的一单,一次取走入账。
    const ScopedLocalZone homeZone(1);
    TakeMasterOffline();
    PlayerCraftSystem::RecordProxyOrderReputation(kMasterId, 0u, 0u, 95u, "侠客丙");
    ASSERT_EQ(2, reputationCountersByZone[1][OrdersField(kMasterId)]);
    master = SpawnPlayer(kMasterId, "欧冶子", 1000);
    SetHomeZone(master, 1);
    EXPECT_TRUE(PlayerCraftSystem::DrainPendingProxyReputation(master));
    EXPECT_EQ(2u, tlsEcs.actorRegistry.get<PlayerCraftComp>(master).proxy_orders_completed());
    EXPECT_EQ(0, reputationCountersByZone[1][OrdersField(kMasterId)]);
}

// 合服:源区目录与台账搬进最终区。最终区已经有的条目是合服后自己发布的,以它为准;几个节点同时搬、反复搬都不会搬重。
TEST_F(PlayerCraftHomeZoneTest, MergedSourceZoneIsFoldedIntoTheFinalZone) {
    constexpr uint64_t kMovedMasterId = 940001;
    const ScopedLocalZone finalZone(7);
    ASSERT_TRUE(PlayerCraftSystem::SetMergedZonesForTest({{5, 7}}));

    const CraftProxyStallInfo oldStall = StallOf(kMasterId, 60);
    const CraftProxyStallInfo movedStall = StallOf(kMovedMasterId, 70);
    directoriesOnRedis[5][kMasterId] = oldStall.SerializeAsString();
    directoriesOnRedis[5][kMovedMasterId] = movedStall.SerializeAsString();
    directoriesOnRedis[7][kMasterId] = StallOf(kMasterId, 100).SerializeAsString();
    reputationCountersByZone[5][OrdersField(kMovedMasterId)] = 2;
    reputationCountersByZone[5][std::to_string(kMovedMasterId) + ":g"] = 190;
    reputationBuyersByZone[5][kMovedMasterId] = "侠客甲";
    reputationCountersByZone[7][OrdersField(kMovedMasterId)] = 1;

    const auto foldOnce = [&] {
        PlayerCraftSystem::FoldSourceZoneForTest(5, {oldStall, movedStall}, {kMovedMasterId});
    };
    foldOnce();
    EXPECT_EQ(100u, FeeInDirectory(7));
    EXPECT_EQ(70u, FeeInDirectory(7, kMovedMasterId));
    EXPECT_TRUE(directoriesOnRedis[5].empty());
    EXPECT_EQ(3, reputationCountersByZone[7][OrdersField(kMovedMasterId)]);
    EXPECT_EQ(190, reputationCountersByZone[7][std::to_string(kMovedMasterId) + ":g"]);
    EXPECT_EQ("侠客甲", reputationBuyersByZone[7][kMovedMasterId]);
    EXPECT_TRUE(reputationCountersByZone[5].empty());

    // 另一个节点手里拿着搬之前读到的那份再搬一遍:目录和口碑都不变。
    foldOnce();
    EXPECT_EQ(70u, FeeInDirectory(7, kMovedMasterId));
    EXPECT_TRUE(directoriesOnRedis[5].empty());
    EXPECT_EQ(3, reputationCountersByZone[7][OrdersField(kMovedMasterId)]);

    // 应答在途时映射撤了:什么都不搬。
    ASSERT_TRUE(PlayerCraftSystem::SetMergedZonesForTest({}));
    directoriesOnRedis[5][kMasterId] = oldStall.SerializeAsString();
    PlayerCraftSystem::FoldSourceZoneForTest(5, {oldStall}, {kMasterId});
    EXPECT_EQ(60u, FeeInDirectory(5));
}

// 搬家先写进最终区,确认写下之后才从源区删;宗师自己刚发布、还没确认的条款不能被搬家的顶掉。
TEST_F(PlayerCraftHomeZoneTest, FoldDeletesTheSourceEntryOnlyAfterTheFinalZoneConfirmed) {
    const ScopedLocalZone finalZone(7);
    ASSERT_TRUE(PlayerCraftSystem::SetMergedZonesForTest({{5, 7}}));
    struct HeldWrite {
        PlayerCraftSystem::ProxyStallWrite write;
        PlayerCraftSystem::ProxyStallWriteDone written;
    };
    std::vector<HeldWrite> writes;
    PlayerCraftSystem::SetProxyStallDirectoryWriterForTest(
        [&writes](const PlayerCraftSystem::ProxyStallWrite& write, PlayerCraftSystem::ProxyStallWriteDone written) {
            writes.push_back(HeldWrite{write, std::move(written)});
            return true;
        });
    // 先把回调抄出来再调:确认一次搬家会接着发一次删除,writes 会扩容。
    const auto answer = [&writes](std::size_t index, bool written) {
        const auto done = writes[index].written;
        done(written);
    };

    const CraftProxyStallInfo oldStall = StallOf(kMasterId, 60);
    PlayerCraftSystem::FoldSourceZoneForTest(5, {oldStall}, {});
    ASSERT_EQ(1u, writes.size());
    EXPECT_EQ(7u, writes[0].write.zoneId);
    EXPECT_TRUE(writes[0].write.onlyIfAbsent);
    EXPECT_EQ(oldStall.SerializeAsString(), writes[0].write.stallBytes);

    // 没确认:下一拍重发的还是写最终区,源区的不动。
    answer(0, false);
    PlayerCraftSystem::ResendUnconfirmedProxyStallPublishesForTest();
    ASSERT_EQ(2u, writes.size());
    EXPECT_EQ(7u, writes[1].write.zoneId);
    answer(1, true);
    ASSERT_EQ(3u, writes.size());
    EXPECT_EQ(5u, writes[2].write.zoneId);
    EXPECT_EQ(kMasterId, writes[2].write.masterId);
    EXPECT_FALSE(writes[2].write.stallBytes.has_value());
    answer(2, true);

    // 宗师在最终区改了价、还没确认:这一轮不搬他,重发的仍是他自己的新条款。
    SetHomeZone(master, 7);
    SetMasterStall(true, 100);
    ASSERT_EQ(4u, writes.size());
    PlayerCraftSystem::FoldSourceZoneForTest(5, {oldStall}, {});
    EXPECT_EQ(4u, writes.size());
    PlayerCraftSystem::ResendUnconfirmedProxyStallPublishesForTest();
    ASSERT_EQ(5u, writes.size());
    EXPECT_FALSE(writes[4].write.onlyIfAbsent);
    CraftProxyStallInfo resent;
    ASSERT_TRUE(resent.ParseFromString(writes[4].write.stallBytes.value_or("")));
    EXPECT_EQ(100u, resent.proxy_forge_fee_gold());

    PlayerCraftSystem::SetProxyStallDirectoryWriterForTest({});
}

// 合服映射的解析与 Go 的 placement.MergedZones 同一套边界:16 跳成功,17 跳、成环、目标区 0 整份不用。
TEST(MergedZonesTest, ResolvesChainsAndRejectsBrokenMaps) {
    const MergedZones none;
    EXPECT_EQ(5u, none.Final(5));
    EXPECT_TRUE(none.SourcesOf(5).empty());

    const auto zones = MergedZones::Build({{3, 5}, {5, 7}, {9, 7}, {11, 12}});
    ASSERT_TRUE(zones.has_value());
    EXPECT_EQ(7u, zones->Final(3));
    EXPECT_EQ(7u, zones->Final(5));
    EXPECT_EQ(7u, zones->Final(7));
    EXPECT_EQ(4u, zones->Final(4));
    EXPECT_EQ((std::vector<uint32_t>{3, 5, 9}), zones->SourcesOf(7));
    EXPECT_TRUE(zones->SourcesOf(5).empty());

    std::map<uint32_t, uint32_t> chain;
    for (uint32_t zone = 1; zone <= 16; ++zone) chain[zone] = zone + 1;
    ASSERT_TRUE(MergedZones::Build(chain).has_value());
    EXPECT_EQ(17u, MergedZones::Build(chain)->Final(1));
    chain[17] = 18;
    EXPECT_FALSE(MergedZones::Build(chain).has_value());

    EXPECT_FALSE(MergedZones::Build({{1, 2}, {2, 1}}).has_value());
    EXPECT_FALSE(MergedZones::Build({{1, 1}}).has_value());
    EXPECT_FALSE(MergedZones::Build({{1, 0}}).has_value());
}

} // namespace
