#include "gtest/gtest.h"
#include "core/utils/proto/proto_field_checker.h"
#include "engine/core/type_define/player_guid_comp.h"
#include "modules/bag/bag_service.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "modules/id_segment/guid_segment_registry.h"
#include "network/network_constants.h"
#include "player/system/player_pet.h"
#include "player/system/pet_entry_rules.h"
#include "player/comp/player_frozen_comp.h"
#include "player/comp/player_ownership_comp.h"
#include "proto/common/component/currency_comp.pb.h"
#include "proto/common/component/player_pet_comp.pb.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/battle_comp.pb.h"
#include "proto/scene/player_pet.pb.h"
#include "table/code/item_table.h"
#include "table/code/petentry_table.h"
#include "table/code/pettier_table.h"
#include "table/code/petrule_table.h"
#include "table/code/pet_table.h"
#include "table/code/attributepool_table.h"
#include "table/code/attributedimension_table.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/pet_error_tip.pb.h"
#include "thread_context/ecs_context.h"
#include <google/protobuf/unknown_field_set.h>

namespace {
class PetEntriesTest:public testing::Test {
protected:
 entt::entity player=entt::null;static constexpr uint64_t id=888;
 void SetUp()override {
  PetRuleTableManager::Instance().Load();PetEntryTableManager::Instance().Load();PetTierTableManager::Instance().Load();
  PetTableManager::Instance().Load();AttributePoolTableManager::Instance().Load();AttributeDimensionTableManager::Instance().Load();
  player=tlsEcs.actorRegistry.create();tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch=1;auto& c=tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);auto* p=c.add_pets();
  p->set_pet_id(id);p->set_pet_table_id(PetSystem::kStarterPetTableId);p->set_level(60);p->set_health(40);p->set_mana(80);
  tlsEcs.actorRegistry.emplace<LevelComp>(player).set_level(60);
 }
 void TearDown()override{tlsEcs.playerList.erase(9001u);if(tlsEcs.actorRegistry.valid(player))tlsEcs.actorRegistry.destroy(player);}
 PetInstance& Pet(){return *tlsEcs.actorRegistry.get<PlayerPetComp>(player).mutable_pets(0);}
 SavePetEntriesRequest Request(uint32_t points=2){PetEntriesInfo info;EXPECT_EQ(PetSystem::BuildEntries(player,id,info),kSuccess);SavePetEntriesRequest r;
  r.set_pet_id(id);r.set_state_version(info.state_version());r.set_config_version(info.config_version());r.set_request_id("entry-request-0001");(*r.mutable_target())[503]=points;return r;}
 SavePetEntriesResponse Save(const SavePetEntriesRequest& r){SavePetEntriesResponse out;PetSystem::SaveEntries(player,r,out);return out;}
};
TEST_F(PetEntriesTest, AuthoritativeCatalogBudgetAndZeroPointsDoNotAlterSkills) {
 PetEntriesInfo i;ASSERT_EQ(PetSystem::BuildEntries(player,id,i),kSuccess);EXPECT_EQ(i.total_points(),20u);EXPECT_EQ(i.entries_size(),21);
 EXPECT_EQ(i.remaining_points(),20u);EXPECT_TRUE(i.effective());EXPECT_EQ(i.effects().outgoing_heal_bps(),0u);EXPECT_EQ(i.state_version(),1u);
}
TEST_F(PetEntriesTest, WholeTargetCanDecreaseAndRedistributeWithoutChangingFourStatsOrVitals) {
 (*Pet().mutable_allocated())[401]=4;auto r=Request(10);auto first=Save(r);ASSERT_FALSE(first.has_error_message());
 EXPECT_EQ(first.entries().effects().outgoing_heal_bps(),500u);EXPECT_EQ(first.entries().remaining_points(),10u);
 r.set_request_id("entry-request-0002");r.set_state_version(first.entries().state_version());(*r.mutable_target())[503]=1;(*r.mutable_target())[501]=4;
 const auto second=Save(r);ASSERT_FALSE(second.has_error_message());EXPECT_EQ(second.entries().remaining_points(),15u);
 EXPECT_EQ(Pet().allocated().at(401),4u);EXPECT_EQ(Pet().health(),40u);EXPECT_EQ(Pet().mana(),80u);
}
TEST_F(PetEntriesTest, DurableReceiptSurvivesSerializationAndRetryIsExactlyOnce) {
 auto request=Request();const auto first=Save(request);ASSERT_FALSE(first.has_error_message());
 auto bytes=tlsEcs.actorRegistry.get<PlayerPetComp>(player).SerializeAsString();
 tlsEcs.actorRegistry.get<PlayerPetComp>(player).Clear();ASSERT_TRUE(tlsEcs.actorRegistry.get<PlayerPetComp>(player).ParseFromString(bytes));
 const auto replay=Save(request);EXPECT_FALSE(replay.has_error_message());EXPECT_TRUE(replay.replayed());EXPECT_EQ(replay.entries().state_version(),2u);
 (*request.mutable_target())[503]=3;EXPECT_TRUE(Save(request).has_error_message());EXPECT_EQ(Pet().entry_allocated().at(503),2u);
}
TEST_F(PetEntriesTest, ConcurrentOldVersionAndConfigRejectWithoutOverwriting) {
 auto a=Request();auto b=a;b.set_request_id("entry-request-0002");(*b.mutable_target())[503]=3;
 ASSERT_FALSE(Save(a).has_error_message());EXPECT_TRUE(Save(b).has_error_message());
 b.set_state_version(2);b.set_config_version(9999);EXPECT_TRUE(Save(b).has_error_message());EXPECT_EQ(Pet().entry_allocated().at(503),2u);
}
TEST_F(PetEntriesTest, RangeUnknownBudgetAndUnknownPersistedFieldsAreProtected) {
 auto r=Request(21);EXPECT_EQ(Save(r).error_message().id(),kPetDimensionCapExceeded);
 r=Request(20);(*r.mutable_target())[501]=1;EXPECT_EQ(Save(r).error_message().id(),kPetPointsNotEnough);
 r=Request();(*r.mutable_target())[9999]=1;EXPECT_EQ(Save(r).error_message().id(),kPetDimensionNotFound);
 (*Pet().mutable_entry_allocated())[9999]=3;Pet().GetReflection()->MutableUnknownFields(&Pet())->AddVarint(199,42);
 r=Request(18);EXPECT_EQ(Save(r).error_message().id(),kPetPointsNotEnough);
 r=Request(2);ASSERT_FALSE(Save(r).has_error_message());EXPECT_EQ(Pet().entry_allocated().at(9999),3u);
 EXPECT_EQ(Pet().GetReflection()->GetUnknownFields(Pet()).field_count(),1);
}
TEST_F(PetEntriesTest, OwnershipAndBattleFreezeHandoffLocksHaveNoMutation) {
 auto r=Request();r.set_pet_id(id+1);EXPECT_EQ(Save(r).error_message().id(),kPetNotFound);r.set_pet_id(id);
 tlsEcs.actorRegistry.emplace<InBattleComp>(player);EXPECT_EQ(Save(r).error_message().id(),kPetInBattle);tlsEcs.actorRegistry.remove<InBattleComp>(player);
 tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);EXPECT_TRUE(Save(r).has_error_message());tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);
 tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);EXPECT_TRUE(Save(r).has_error_message());EXPECT_TRUE(Pet().entry_allocated().empty());
}
TEST_F(PetEntriesTest, PreviewDoesNotWriteAndRejectsStaleState) {
 auto r=Request(4);PreviewPetEntriesRequest p;p.set_pet_id(id);p.set_state_version(r.state_version());p.set_config_version(r.config_version());*p.mutable_target()=r.target();
 PreviewPetEntriesResponse out;PetSystem::PreviewEntries(player,p,out);ASSERT_FALSE(out.has_error_message());EXPECT_EQ(out.entries().effects().outgoing_heal_bps(),200u);
 EXPECT_TRUE(Pet().entry_allocated().empty());EXPECT_TRUE(Pet().entry_last_request_id().empty());p.set_state_version(987);
 PetSystem::PreviewEntries(player,p,out);EXPECT_TRUE(out.has_error_message());EXPECT_TRUE(Pet().entry_allocated().empty());
}
TEST_F(PetEntriesTest, FiveTierIdentityIsIndependentOfQualityAndRetainedOnLoad) {
 Pet().set_cultivation_tier(4);PetInfo info;PetSystem::FillCultivationTier(Pet(),info);EXPECT_EQ(info.cultivation_tier(),4u);EXPECT_EQ(info.cultivation_tier_name(),"神兽");
 PetSystem::InitializeOnLoad(player);EXPECT_EQ(Pet().cultivation_tier(),4u);
 Pet().set_cultivation_tier(0);PetSystem::InitializeOnLoad(player);EXPECT_EQ(Pet().cultivation_tier(),1u);
}

TEST_F(PetEntriesTest, FullCatalogTargetPassesSceneFieldThresholdAndEmptyTargetClearsKnown) {
 PetEntriesInfo catalog;
 ASSERT_EQ(PetSystem::BuildEntries(player, id, catalog), kSuccess);
 ASSERT_EQ(catalog.entries_size(), 21);

 PreviewPetEntriesRequest previewReq;
 previewReq.set_pet_id(id);
 previewReq.set_state_version(catalog.state_version());
 previewReq.set_config_version(catalog.config_version());
 for (const auto& row : catalog.entries()) {
  (*previewReq.mutable_target())[row.id()] = row.id() == 501 ? 2u : 0u;
 }
 std::string details;
 EXPECT_FALSE(ProtoFieldChecker::CheckFieldSizes(previewReq, kProtoFieldCheckerThreshold, details)) << details;

 PreviewPetEntriesResponse previewResp;
 PetSystem::PreviewEntries(player, previewReq, previewResp);
 ASSERT_FALSE(previewResp.has_error_message());
 EXPECT_EQ(previewResp.entries().remaining_points(), 18u);

 auto saveReq = Request(3);
 auto firstSave = Save(saveReq);
 ASSERT_FALSE(firstSave.has_error_message());
 EXPECT_EQ(firstSave.entries().remaining_points(), 17u);

 SavePetEntriesRequest clearReq;
 clearReq.set_pet_id(id);
 clearReq.set_state_version(firstSave.entries().state_version());
 clearReq.set_config_version(firstSave.entries().config_version());
 clearReq.set_request_id("entry-request-clear-0001");
 const auto cleared = Save(clearReq);
 ASSERT_FALSE(cleared.has_error_message());
 EXPECT_EQ(cleared.entries().remaining_points(), 20u);
 EXPECT_TRUE(Pet().entry_allocated().empty());
}

TEST_F(PetEntriesTest, StarterPetGrantedOnceForEmptyPlayerAndNeverDuplicated) {
 auto& seg = tlsGuidSegmentRegistry.Get(GuidKind::kItem);
 seg.Reset();
 GuidSegmentClient::Options opt;
 opt.mixIds = false;
 opt.kindName = "item";
 opt.initialStep = 1000;
 ASSERT_TRUE(seg.Enable(opt, [](const std::string&, uint32_t) { return true; },
  [](GuidSegmentClient::TimerKind, double, std::function<void()>) {}, [] { return 0.0; }));
 seg.Warm();
 seg.OnResponse(0, 500001, 500099);
 ASSERT_TRUE(seg.IsReady());

 // 1. 老号已有宠物：仅置一次性标记，不重复发绛铃
 auto& existingComp = tlsEcs.actorRegistry.get<PlayerPetComp>(player);
 ASSERT_EQ(existingComp.pets_size(), 1);
 EXPECT_FALSE(PetSystem::EnsureStarterPetGranted(player));
 EXPECT_TRUE(existingComp.starter_pet_granted());
 EXPECT_EQ(existingComp.pets_size(), 1);

 // 2. 无宠新号：发放 1 只绛铃(table_id=6)并自动出战
 entt::entity rookie = tlsEcs.actorRegistry.create();
 tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(rookie).epoch = 1;
 tlsEcs.actorRegistry.emplace<PlayerPetComp>(rookie);
 tlsEcs.actorRegistry.emplace<LevelComp>(rookie).set_level(1);

 EXPECT_TRUE(PetSystem::EnsureStarterPetGranted(rookie));
 const auto& rookieComp = tlsEcs.actorRegistry.get<PlayerPetComp>(rookie);
 ASSERT_EQ(rookieComp.pets_size(), 1);
 EXPECT_EQ(rookieComp.pets(0).pet_table_id(), PetSystem::kStarterPetTableId);
 EXPECT_EQ(rookieComp.active_pet_id(), rookieComp.pets(0).pet_id());
 EXPECT_TRUE(rookieComp.starter_pet_granted());

 // 3. 再次调用（即便清空宠栏模拟放生）也不再补发
 tlsEcs.actorRegistry.get<PlayerPetComp>(rookie).clear_pets();
 EXPECT_FALSE(PetSystem::EnsureStarterPetGranted(rookie));
 EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerPetComp>(rookie).pets_size(), 0);
 tlsEcs.actorRegistry.destroy(rookie);
}

TEST_F(PetEntriesTest, EntryPresetsSwitchAtomicallyPreserveEachSlotAndReplayIdempotently) {
 // 在方案 1 保存 503=6 点。
 auto save1 = Request(6);
 const auto saved1 = Save(save1);
 ASSERT_FALSE(saved1.has_error_message());
 EXPECT_EQ(saved1.entries().active_preset_slot(), 1u);
 EXPECT_EQ(saved1.entries().presets_size(), 3);

 // 切换至方案 2 并标记为「控场(2)」。
 SwitchPetEntryPresetRequest sw2;
 sw2.set_pet_id(id);
 sw2.set_slot_id(2);
 sw2.set_tag(2);
 sw2.set_state_version(saved1.entries().state_version());
 sw2.set_config_version(saved1.entries().config_version());
 sw2.set_request_id("preset-switch-slot2-0001");
 SwitchPetEntryPresetResponse sw2Resp;
 PetSystem::SwitchEntryPreset(player, sw2, sw2Resp);
 ASSERT_FALSE(sw2Resp.has_error_message());
 EXPECT_EQ(sw2Resp.entries().active_preset_slot(), 2u);
 EXPECT_EQ(sw2Resp.entries().remaining_points(), 20u);

 // 同 request_id 重放必须幂等且不递增版本。
 SwitchPetEntryPresetResponse sw2Replay;
 PetSystem::SwitchEntryPreset(player, sw2, sw2Replay);
 ASSERT_FALSE(sw2Replay.has_error_message());
 EXPECT_TRUE(sw2Replay.replayed());
 EXPECT_EQ(sw2Replay.entries().state_version(), sw2Resp.entries().state_version());

 // 在方案 2 保存 501=4 点，再切回方案 1 确认 503=6 完整保留。
 SavePetEntriesRequest save2;
 save2.set_pet_id(id);
 save2.set_state_version(sw2Resp.entries().state_version());
 save2.set_config_version(sw2Resp.entries().config_version());
 save2.set_request_id("entry-request-slot2-0001");
 (*save2.mutable_target())[501] = 4;
 const auto saved2 = Save(save2);
 ASSERT_FALSE(saved2.has_error_message());

 SwitchPetEntryPresetRequest sw1;
 sw1.set_pet_id(id);
 sw1.set_slot_id(1);
 sw1.set_tag(petentries::kKeepPresetTag);
 sw1.set_state_version(saved2.entries().state_version());
 sw1.set_config_version(saved2.entries().config_version());
 sw1.set_request_id("preset-switch-slot1-0001");
 SwitchPetEntryPresetResponse sw1Resp;
 PetSystem::SwitchEntryPreset(player, sw1, sw1Resp);
 ASSERT_FALSE(sw1Resp.has_error_message());
 EXPECT_EQ(sw1Resp.entries().active_preset_slot(), 1u);
 EXPECT_EQ(sw1Resp.entries().remaining_points(), 14u);
 EXPECT_EQ(Pet().entry_allocated().at(503), 6u);
}

TEST_F(PetEntriesTest, AscendTierConsumesMaterialAndGoldAtomicallyAndExpandsEntryBudget) {
 ItemTableManager::Instance().Load();
 auto& seg = tlsGuidSegmentRegistry.Get(GuidKind::kItem);
 seg.Reset();
 GuidSegmentClient::Options opt;
 opt.mixIds = false; opt.kindName = "item"; opt.initialStep = 1000;
 ASSERT_TRUE(seg.Enable(opt, [](const std::string&, uint32_t) { return true; },
  [](GuidSegmentClient::TimerKind, double, std::function<void()>) {}, [] { return 0.0; }));
 seg.Warm(); seg.OnResponse(0, 600001, 600099);

 tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, 9001u);
 tlsEcs.playerList[9001u] = player;
 auto& bags = tlsEcs.actorRegistry.emplace<PlayerBagsComp>(player);
 for (auto& bag : bags.bags) bag.SetPlayerGuid(9001u);
 auto& cur = tlsEcs.actorRegistry.emplace<CurrencyComp>(player);
 for (uint32_t k = 0; k < kCurrencyMax; ++k) cur.add_values(0);
 cur.set_values(kCurrencyGold, 1000);
 tlsEcs.actorRegistry.emplace<PlayerCurrencyComp>(player);

 // 缺材料时拒绝且不扣银两。
 AscendPetTierRequest req;
 req.set_pet_id(id);
 req.set_expected_tier(1);
 req.set_client_request_id(88001);
 AscendPetTierResponse resp;
 PetSystem::AscendTier(player, req, resp);
 EXPECT_EQ(resp.error_message().id(), kPetTierMaterialNotEnough);
 EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 1000u);

 // 补足 10 份 3406 悟道残页后突破至 2 阶（变异），条目点预算 20 -> 22。
 InitItemParam mat;
 mat.itemPBComp.set_item_id(kInvalidGuid);
 mat.itemPBComp.set_config_id(3406);
 mat.itemPBComp.set_size(10);
 ASSERT_EQ(BagService::AddItem(player, bags.bags[kInventory], mat), kSuccess);

 PetSystem::AscendTier(player, req, resp);
 ASSERT_FALSE(resp.has_error_message());
 EXPECT_EQ(resp.new_tier(), 2u);
 EXPECT_EQ(Pet().cultivation_tier(), 2u);
 EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 500u);
 EXPECT_EQ(bags.bags[kInventory].GetTotalItemCount(3406), 0u);
 PetEntriesInfo entries;
 ASSERT_EQ(PetSystem::BuildEntries(player, id, entries), kSuccess);
 EXPECT_EQ(entries.total_points(), 22u);

 // 幂等重放不重复扣费且返回 replayed=true。
 AscendPetTierResponse replay;
 PetSystem::AscendTier(player, req, replay);
 ASSERT_FALSE(replay.has_error_message());
 EXPECT_TRUE(replay.replayed());
 EXPECT_EQ(replay.new_tier(), 2u);
 EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 500u);
}
}
