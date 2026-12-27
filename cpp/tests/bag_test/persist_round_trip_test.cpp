// 混版本持久字段保护的往返一致性测试(docs/design/mixed-version-persist-field-protection.md §4.3)。
//
// 守的是机制一的不变量:新版本写下、本二进制看不懂的字段,经过「加载 → 统一存盘入口」一跳之后一个都不丢、
// 不挪位置、不翻倍。做法是在一份覆盖全部持久组件的记录上,给每个可携带节点注入一个本版本不认识的 varint 字段,
// 走一次真实的 PlayerAllDataMessageFieldsUnmarshal → MarshalPlayerForPersist,再逐个核对。
//
// 新增持久字段 / 消息类型时:
//   - 新类型从玩家表 player_database 可达、又没进 BuildEveryPersistedType → 覆盖率断言失败,点名缺的类型;
//   - 新类型的装卸是「拆成运行时结构、存盘再逐字段拼回」→ 注入的字段丢失,点名丢在哪个类型;
//     要么像 CurrencyDebt 那样随对象携带未知字段,要么在 proto 上标 OptionPersistFrozen / OptionPersistUncarried
//     并按设计 §3.2 的规则走。
// 不连数据库、不写真实玩家数据,也不依赖号段分配或前一个用例的状态。

#include <gtest/gtest.h>

#include <google/protobuf/descriptor.h>
// IsProbeTarget 用到 Descriptor::options().map_entry(),要 MessageOptions 的完整定义;descriptor.h 只有前向声明。
#include <google/protobuf/descriptor.pb.h>
#include <google/protobuf/message.h>
#include <google/protobuf/unknown_field_set.h>
#include <google/protobuf/util/message_differencer.h>

#include <algorithm>
#include <cstdint>
#include <iterator>
#include <set>
#include <sstream>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

#include "actor/actor_net_id.h"
#include "core/system/id_generator.h"
#include "core/utils/bit_index/bit_index_util.h"
#include "engine/core/type_define/player_guid_comp.h"
#include "modules/bag/bag_system.h"
#include "persist_schema/persist_schema_gen.h"
#include "proto/common/component/item_base_comp.pb.h"
#include "proto/common/component/mission_comp.pb.h"
#include "proto/common/component/player_pet_comp.pb.h"
#include "proto/common/database/mysql_database_table.pb.h"
#include "proto/common/database/player_cache.pb.h"
#include "services/scene/player/comp/player_persist_carry_comp.h"
#include "services/scene/player/system/asset_op_ledger.h"
#include "services/scene/player/system/client_request_ledger.h"
#include "modules/bag/item_hold.h"
#include "services/scene/player/system/mail_outbox_rules.h"
#include "services/scene/player/system/player_attribute.h"
#include "services/scene/player/system/player_data_loader.h"
#include "services/scene/player/system/player_inbox_rules.h"
#include "services/scene/player/system/player_level_rules.h"
#include "services/scene/player/system/player_persist_marshal.h"
#include "services/scene/player/system/player_pet.h"
#include "table/code/attributedimension_table.h"
#include "table/code/attributepool_table.h"
#include "table/code/attributerule_table.h"
#include "table/code/bit_index/mission_table_id_bit_index.h"
#include "table/code/class_table.h"
#include "table/code/condition_table.h"
#include "table/code/mission_table.h"
#include "table/code/pet_table.h"
#include "table/code/petrule_table.h"
#include "table/code/skill_table.h"
#include "thread_context/ecs_context.h"
#include "../mission_sample_tables.h"

// Windows SDK 的同名宏会改写 protobuf 反射方法名，此处隔离宏污染。
#ifdef GetMessage
#undef GetMessage
#endif

namespace
{

using google::protobuf::Descriptor;
using google::protobuf::FieldDescriptor;
using google::protobuf::Message;
using google::protobuf::Reflection;
using google::protobuf::UnknownField;
using google::protobuf::UnknownFieldSet;

// 注入用的未知字段号:不超过 2^29-1,避开 protobuf 保留段 19000-19999,也远离任何真实字段号。
constexpr int kProbeFieldNumber = 412345;
// 标签从这里起逐个加一;与业务数值拉开距离,失败信息里一眼能认出是探针。
constexpr uint64_t kFirstProbeTag = 7000001;

// descriptor 的名字在不同 protobuf 版本里是 std::string 或 absl::string_view,统一看成 std::string_view。
template <typename Name>
std::string_view AsView(const Name &name)
{
    return std::string_view(name.data(), name.size());
}

bool IsFrozenType(const Descriptor &type)
{
    const auto name = AsView(type.full_name());
    const auto &frozen = persist_schema::kFrozenMessageTypes;
    return std::find(frozen.begin(), frozen.end(), name) != frozen.end();
}

bool IsUncarriedField(const FieldDescriptor &field)
{
    const auto name = AsView(field.full_name());
    const auto &uncarried = persist_schema::kUncarriedFields;
    return std::find(uncarried.begin(), uncarried.end(), name) != uncarried.end();
}

// 注入目标:非冻结、非 map entry 的节点。冻结节点由手写代码整层重建,本层未知字段按设计不携带(§3.2 R1);
// map entry 是 protobuf 合成的键值对,本身留不住未知字段。两者都只穿过、不注入。
bool IsProbeTarget(const Descriptor &type)
{
    return !IsFrozenType(type) && !type.options().map_entry();
}

// 只沿「可携带」的边往下走:消息类型字段,且不是未携带字段(投影、每次重写的探针、旧读者镜像)。
bool IsCarriedMessageEdge(const FieldDescriptor &field)
{
    return field.cpp_type() == FieldDescriptor::CPPTYPE_MESSAGE && !IsUncarriedField(field);
}

using ProbeHit = std::pair<uint64_t, std::string>; // (标签, 所在节点的类型全名)

struct ProbeLedger
{
    uint64_t nextTag{kFirstProbeTag};
    std::vector<ProbeHit> injected;
    std::set<std::string> injectedTypes;
};

// map 字段走重复字段的反射视图(protobuf 的 map 迭代器接口不对外);改动在之后序列化时同步回 map。
void InjectProbes(Message &message, ProbeLedger &ledger)
{
    const Descriptor &type = *message.GetDescriptor();
    const Reflection &reflection = *message.GetReflection();
    if (IsProbeTarget(type))
    {
        const uint64_t tag = ledger.nextTag++;
        reflection.MutableUnknownFields(&message)->AddVarint(kProbeFieldNumber, tag);
        std::string name(AsView(type.full_name()));
        ledger.injected.emplace_back(tag, name);
        ledger.injectedTypes.insert(std::move(name));
    }
    for (int i = 0; i < type.field_count(); ++i)
    {
        const FieldDescriptor &field = *type.field(i);
        if (!IsCarriedMessageEdge(field))
        {
            continue;
        }
        if (field.is_repeated())
        {
            const int size = reflection.FieldSize(message, &field);
            for (int j = 0; j < size; ++j)
            {
                InjectProbes(*reflection.MutableRepeatedMessage(&message, &field, j), ledger);
            }
        }
        else if (reflection.HasField(message, &field))
        {
            InjectProbes(*reflection.MutableMessage(&message, &field), ledger);
        }
    }
}

// 与注入同一套边;冻结节点和 map entry 上的探针也收:出现在那里就是「挪了位置」,类型对不上会被比出来。
void CollectProbes(const Message &message, std::vector<ProbeHit> &found)
{
    const Descriptor &type = *message.GetDescriptor();
    const Reflection &reflection = *message.GetReflection();
    const UnknownFieldSet &unknown = reflection.GetUnknownFields(message);
    for (int i = 0; i < unknown.field_count(); ++i)
    {
        const UnknownField &field = unknown.field(i);
        if (field.number() == kProbeFieldNumber && field.type() == UnknownField::TYPE_VARINT)
        {
            found.emplace_back(field.varint(), std::string(AsView(type.full_name())));
        }
    }
    for (int i = 0; i < type.field_count(); ++i)
    {
        const FieldDescriptor &field = *type.field(i);
        if (!IsCarriedMessageEdge(field))
        {
            continue;
        }
        if (field.is_repeated())
        {
            const int size = reflection.FieldSize(message, &field);
            for (int j = 0; j < size; ++j)
            {
                CollectProbes(reflection.GetRepeatedMessage(message, &field, j), found);
            }
        }
        else if (reflection.HasField(message, &field))
        {
            CollectProbes(reflection.GetMessage(message, &field), found);
        }
    }
}

// 覆盖率的口径:从 PlayerAllData(冻结根,下面就是玩家表 player_database)沿可携带的边可达的每个注入目标类型。
void CollectCarriedTypes(const Descriptor &type, std::set<std::string> &visited, std::set<std::string> &required)
{
    std::string name(AsView(type.full_name()));
    if (!visited.insert(name).second)
    {
        return;
    }
    if (IsProbeTarget(type))
    {
        required.insert(name);
    }
    for (int i = 0; i < type.field_count(); ++i)
    {
        const FieldDescriptor &field = *type.field(i);
        if (IsCarriedMessageEdge(field))
        {
            CollectCarriedTypes(*field.message_type(), visited, required);
        }
    }
}

// 失败时只列差异:丢了的(注入了、输出里没有或换了类型)与多出来的(翻倍、挪位置)。
std::string DescribeProbeDiff(std::vector<ProbeHit> expected, std::vector<ProbeHit> actual)
{
    std::sort(expected.begin(), expected.end());
    std::sort(actual.begin(), actual.end());
    std::vector<ProbeHit> lost;
    std::vector<ProbeHit> extra;
    std::set_difference(expected.begin(), expected.end(), actual.begin(), actual.end(), std::back_inserter(lost));
    std::set_difference(actual.begin(), actual.end(), expected.begin(), expected.end(), std::back_inserter(extra));
    std::ostringstream out;
    out << "lost(注入了但输出里没有,或不在原类型上):";
    for (const auto &[tag, typeName] : lost)
    {
        out << ' ' << typeName << '#' << tag;
    }
    out << "\nextra(输出里多出来的:翻倍或挪了位置):";
    for (const auto &[tag, typeName] : extra)
    {
        out << ' ' << typeName << '#' << tag;
    }
    return out.str();
}

std::string Join(const std::vector<std::string> &names)
{
    std::string joined;
    for (const auto &name : names)
    {
        if (!joined.empty())
        {
            joined += ", ";
        }
        joined += name;
    }
    return joined;
}

// MessageDifferencer 逐字段比较(map 字段不看顺序)。不比两个实例的 SerializeAsString:map 的序列化顺序不保证,
// 内容相同字节也可能不同。相等时返回空串,否则返回差异报告。
std::string DiffAgainst(const Message &expected, const Message &actual)
{
    google::protobuf::util::MessageDifferencer differencer;
    std::string report;
    differencer.ReportDifferencesToString(&report);
    return differencer.Compare(expected, actual) ? std::string() : report;
}

// 只留 allocated 的投影:宝宝的当前 HP / MP 会被加载重算夹到本版本上限(§12.1 W3),整只实例比不了。
PetInstance AllocatedOnly(const PetInstance &pet)
{
    PetInstance projection;
    *projection.mutable_allocated() = pet.allocated();
    return projection;
}

// 值域往返的断言:等级、技能列表、属性加点整份与输入相等;宝宝逐只比 pet_id、等级与 allocated,外加出战指向。
void ExpectValueDomainsKept(const player_database &input, const player_database &saved)
{
    const auto expectSame = [](const Message &want, const Message &got, const char *what) {
        const std::string diff = DiffAgainst(want, got);
        EXPECT_TRUE(diff.empty()) << what << " 被改写:\n" << diff;
    };
    expectSame(input.level_component(), saved.level_component(), "level_component");
    expectSame(input.skill_list(), saved.skill_list(), "skill_list");
    expectSame(input.attribute_component(), saved.attribute_component(), "attribute_component");
    EXPECT_EQ(input.pet_component().active_pet_id(), saved.pet_component().active_pet_id()) << "出战指向被改写";
    ASSERT_EQ(input.pet_component().pets_size(), saved.pet_component().pets_size());
    for (int i = 0; i < input.pet_component().pets_size(); ++i)
    {
        const auto &want = input.pet_component().pets(i);
        const auto &got = saved.pet_component().pets(i);
        SCOPED_TRACE(testing::Message() << "pet_id=" << want.pet_id());
        EXPECT_EQ(want.pet_id(), got.pet_id());
        EXPECT_EQ(want.level(), got.level()) << "宝宝等级被改写";
        expectSame(AllocatedOnly(want), AllocatedOnly(got), "pet.allocated");
    }
}

} // namespace

class PersistRoundTripTest : public testing::Test
{
protected:
    static constexpr uint64_t kPlayerId = (uint64_t{1} << 58) + 330;
    static constexpr uint64_t kAcceptedAtMs = 1900000000123;

    void SetUp() override
    {
        tlsIdGeneratorManager.SetNodeId(95);
        actor_net_id::Install(tlsEcs.actorRegistry);
        mission_samples::Install();
        ClassTableManager::Instance().Load();
        AttributePoolTableManager::Instance().Load();
        AttributeDimensionTableManager::Instance().Load();
        AttributeRuleTableManager::Instance().Load();
        // 用真实的表 ID 并加载技能表、宠物表:夹具要走的是「版本内认识这些 ID」的正常加载路径(设计 §4.3)。
        // 第 5 批起 SanitizeSkillList 对查不到表的技能也保留(不生效),但那是另一条路径,不在这里混测。
        SkillTableManager::Instance().Load();
        PetTableManager::Instance().Load();
        PetRuleTableManager::Instance().Load();
    }

    void TearDown() override
    {
        for (const auto player : players)
        {
            if (tlsEcs.actorRegistry.valid(player))
            {
                tlsEcs.actorRegistry.destroy(player);
            }
        }
    }

    entt::entity NewPlayer()
    {
        const auto player = tlsEcs.actorRegistry.create();
        EXPECT_NE(0, actor_net_id::Assign(tlsEcs.actorRegistry, player));
        tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, kPlayerId);
        players.push_back(player);
        return player;
    }

    // 一次「旧二进制读到一份记录、原样存回」:在新实体上真实加载,再走统一存盘入口。
    [[nodiscard]] bool LoadAndMarshal(const PlayerAllData &input, PlayerAllData &out)
    {
        const auto player = NewPlayer();
        PlayerAllDataMessageFieldsUnmarshal(player, input);
        return player_persist::MarshalPlayerForPersist(player, kPlayerId, out);
    }

    // 覆盖全部持久组件的记录,每个可携带类型至少一个节点,且每个节点都撑得过加载期的校验与修补
    // (真实技能 / 宠物表 ID、自洽的资产账本与收件箱账本、合法的背包槽位)。
    // 新增持久组件时这里同步加一份数据 —— 漏了的话覆盖率断言会点名缺的类型。
    PlayerAllData BuildEveryPersistedType(uint32_t schemaGen)
    {
        const auto &skills = SkillTableManager::Instance().FindAll();
        const auto &pets = PetTableManager::Instance().FindAll();
        EXPECT_GT(skills.data_size(), 0) << "技能表为空,技能节点会在加载时被删掉";
        EXPECT_GT(pets.data_size(), 0) << "宠物表为空,夹具缺真实的宠物种类";
        const uint32_t skillTableId = skills.data_size() > 0 ? skills.data(0).id() : 0;
        const uint32_t petTableId = pets.data_size() > 0 ? pets.data(0).id() : 0;

        PlayerAllData all;
        auto &db = *all.mutable_player_database_data();
        db.set_player_id(kPlayerId);
        db.set_persist_schema_gen(schemaGen);

        auto &transform = *db.mutable_transform();
        transform.mutable_location()->set_x(12.5);
        transform.mutable_location()->set_y(-3.25);
        transform.mutable_location()->set_z(7.0);
        transform.mutable_rotation()->set_y(90.0);
        transform.mutable_scale()->set_x(1.0);
        transform.mutable_scale()->set_y(1.0);
        transform.mutable_scale()->set_z(1.0);

        db.mutable_uint64_pb_component()->set_registration_timestamp(1900000000);
        auto *skill = db.mutable_skill_list()->add_skill_list();
        skill->set_id((uint64_t{1} << 60) + 851);
        skill->set_skill_table_id(skillTableId);
        // 战法装配方案:只存不启用(active_loadout_scheme_id 留 0),不改变其余用例的技能生效口径。
        auto *skillScheme = db.mutable_skill_list()->add_loadout_schemes();
        skillScheme->set_scheme_id(1);
        skillScheme->set_role_tag(1);
        skillScheme->add_passive_skill_ids(skillTableId);
        skillScheme->set_name("round-trip");
        db.mutable_uint32_pb_component();
        db.mutable_derived_attributes_component()->set_health(100); // 活着:不走职业初值 / 复活修补
        db.mutable_derived_attributes_component()->set_mana(40);
        db.mutable_level_component()->set_level(30);
        db.mutable_level_component()->set_total_exp((uint64_t{1} << 50) + 123);

        auto &currency = *db.mutable_currency();
        currency.add_values(1000);
        currency.add_values(20);
        auto *debt = currency.add_debts();
        debt->set_currency_type(1);
        debt->set_owed(300);
        debt->set_paid(20);
        debt->set_reason("round-trip");
        debt->set_gm_operator("gm-test");
        debt->set_created_at(1900000000);

        auto &attribute = *db.mutable_attribute_component();
        auto *scheme = attribute.add_schemes();
        scheme->set_scheme_id(1);
        scheme->set_name("scheme-1");
        attribute.set_active_scheme_id(1);
        attribute.set_next_scheme_id(2);

        auto *pet = db.mutable_pet_component()->add_pets();
        pet->set_pet_id((uint64_t{1} << 60) + 801);
        pet->set_pet_table_id(petTableId);
        pet->set_level(30);
        pet->set_health(10);
        pet->set_mana(5);
        pet->set_created_at(1900000000);
        auto *entryPreset = pet->add_entry_presets();
        entryPreset->set_slot_id(1);
        entryPreset->set_tag(1);
        (*entryPreset->mutable_allocated())[503] = 2;
        // 编队预设里的 pet_id 必须是本存档里有的宝宝,加载会剔掉查无此宠的引用。
        auto *squadPreset = db.mutable_pet_component()->add_squad_presets();
        squadPreset->set_slot_id(1);
        squadPreset->set_tag(1);
        squadPreset->add_pet_ids(pet->pet_id());

        auto &profile = *db.mutable_profile_component();
        profile.set_name("round-trip");
        profile.set_appearance_id("a1");
        profile.set_gender(1);
        // 在途的改名与待入账的赠礼:下线时还没有结果的两种操作,丢了就是扣了卡 / 灵石没有下文。
        auto *renameOp = profile.mutable_rename_op();
        renameOp->set_seq(1);
        renameOp->set_name("round-trip-2");
        renameOp->set_hold_id((uint64_t{1} << 60) + 864);
        renameOp->set_card_item_id(3);
        renameOp->set_card_count(1);
        auto *giftDelivery = profile.add_cosmetic_gift_pending_deliveries();
        giftDelivery->set_gift_order_id((uint64_t{1} << 60) + 865);
        giftDelivery->set_target_player_id(kPlayerId + 1);
        giftDelivery->set_target_kind(1);
        giftDelivery->set_target_id_u32(101);
        giftDelivery->set_paid_diamond(60);
        giftDelivery->set_sender_name("round-trip");
        giftDelivery->set_issued_at_ms(1900000000000);

        // 背包:固定包里一件带装备实例数据(词条 + 宝石 + 固定词条)的物品、一件普通物品、一本封卷道籍,外加一个动态包。
        auto &bag = *db.mutable_bag_component();
        bag.add_capacities(80);  // kInventory
        bag.add_capacities(140); // kWarehouse
        auto *equipEntry = bag.add_items();
        auto &equipItem = *equipEntry->mutable_instance();
        equipItem.set_item_id((uint64_t{1} << 60) + 811);
        equipItem.set_config_id(1);
        equipItem.set_size(1);
        equipItem.set_acquire_seq(5);
        auto *affix = equipItem.mutable_equip()->add_affixes();
        affix->set_attr_id(3);
        affix->set_tier(1);
        affix->set_value(17);
        equipItem.mutable_equip()->set_enhance_level(5);
        auto *gem = equipItem.mutable_equip()->add_gems();
        gem->set_socket(1);
        gem->set_gem_config_id(2201);
        auto *fixedAffix = equipItem.mutable_equip()->add_fixed_affixes();
        fixedAffix->set_slot(1);
        fixedAffix->set_affix_id(101);
        fixedAffix->set_quality_tier(4);
        fixedAffix->set_polish_pity_count(5);
        equipEntry->set_pos(5);
        equipEntry->set_bag_type(static_cast<uint32_t>(kInventory));
        auto *plainEntry = bag.add_items();
        auto &plainItem = *plainEntry->mutable_instance();
        plainItem.set_item_id((uint64_t{1} << 60) + 812);
        plainItem.set_config_id(3);
        plainItem.set_size(2);
        plainItem.set_acquire_seq(6);
        plainEntry->set_pos(9);
        plainEntry->set_bag_type(static_cast<uint32_t>(kWarehouse));
        // 封卷道籍(3414):唯一带 sealed_skill_book 的物品。
        auto *sealedBookEntry = bag.add_items();
        auto &sealedBookItem = *sealedBookEntry->mutable_instance();
        sealedBookItem.set_item_id((uint64_t{1} << 60) + 814);
        sealedBookItem.set_config_id(3414);
        sealedBookItem.set_size(1);
        sealedBookItem.set_acquire_seq(8);
        sealedBookItem.mutable_sealed_skill_book()->set_skill_table_id(10041);
        sealedBookItem.mutable_sealed_skill_book()->set_scroll_id(2);
        sealedBookEntry->set_pos(10);
        sealedBookEntry->set_bag_type(static_cast<uint32_t>(kWarehouse));
        auto *dynamicBag = bag.add_dynamic_bags();
        dynamicBag->set_bag_id(90);
        dynamicBag->set_capacity(3);
        auto &dynamicItem = *dynamicBag->add_items()->mutable_instance();
        dynamicItem.set_item_id((uint64_t{1} << 60) + 813);
        dynamicItem.set_config_id(3);
        dynamicItem.set_size(1);
        dynamicItem.set_acquire_seq(7);

        // 任务:两个 scope 各一条进行中的任务(与 player_feature_persistence_test 同一份真实任务 ID)。
        auto &quest = *db.mutable_mission_component();
        auto *mainScope = quest.add_scopes();
        mainScope->set_scope(MissionListComp::kPlayerMission);
        auto &mainMission = (*mainScope->mutable_mission_list()->mutable_missions())[7];
        mainMission.set_id(7);
        mainMission.add_progress(5);
        // 已完成 11 与 15(活动任务,下面的账本给它记过积分),存档里是按位序的位图。
        std::string completedBits;
        SetPackedBit(completedBits, MissionBitMap.at(11));
        SetPackedBit(completedBits, MissionBitMap.at(15));
        mainScope->mutable_mission_list()->set_complete_missions(completedBits);
        // 活动三层账本均随任务快照携带；覆盖每层未知字段，不能靠标冻结绕过恢复校验。
        auto *activityLedger = mainScope->mutable_mission_list()->mutable_activity_ledger();
        std::string creditedBits;
        SetPackedBit(creditedBits, MissionBitMap.at(15));
        activityLedger->set_credited_missions(creditedBits);
        auto *activitySource = activityLedger->add_sources();
        activitySource->set_mission_scope(MissionListComp::kPlayerMission);
        activitySource->set_mission_id(15);
        activitySource->set_rule_id(47);
        activitySource->set_configuration_revision(2);
        activitySource->set_period_id(1900000000000);
        activitySource->set_points(8);
        auto *activityClaim = activityLedger->add_claims();
        activityClaim->set_rule_id(47);
        activityClaim->set_configuration_revision(2);
        activityClaim->set_period_id(1900000000000);
        activityClaim->set_threshold_id(7);
        activityClaim->set_request_id("persist-round-trip-activity");
        activityClaim->set_reward_id(1);
        activityClaim->set_claimed_at_ms(kAcceptedAtMs);
        auto *secondaryScope = quest.add_scopes();
        secondaryScope->set_scope(77);
        auto &secondaryMission = (*secondaryScope->mutable_mission_list()->mutable_missions())[7];
        secondaryMission.set_id(7);
        secondaryMission.add_progress(3);

        // 资产通道账本用真实的记账函数写;回执与快照手工补齐(含物品 / 宠物 / 货币),实例字节按生产写法
        // (asset_op_system.cpp)填与身份字段一致的完整序列化。末尾断言两本账本都过加载校验。
        auto &ledger = MutableAssetOpStream(*db.mutable_asset_op_ledger(), ASSET_OP_STREAM_GUILD_DEBIT);
        EXPECT_TRUE(RecordAssetOpOutcome(ledger, 3, 1, AssetOpRecordKind::kApplied, 0));
        EXPECT_TRUE(RecordAssetOpOutcome(ledger, 3, 2, AssetOpRecordKind::kRejected, 1006));
        auto *receipt = ledger.add_receipts();
        receipt->set_seq(1);
        receipt->set_request_digest(std::string(32, '\x5a'));
        receipt->set_correlation_id(77);
        auto *snapshotItem = receipt->mutable_snapshot()->add_items();
        snapshotItem->set_item_uuid((uint64_t{1} << 60) + 821);
        snapshotItem->set_config_id(3);
        snapshotItem->set_stack_size(1);
        ItemComp snapshotItemInstance;
        snapshotItemInstance.set_item_id(snapshotItem->item_uuid());
        snapshotItemInstance.set_config_id(snapshotItem->config_id());
        snapshotItemInstance.set_size(snapshotItem->stack_size());
        snapshotItem->set_instance_proto(snapshotItemInstance.SerializeAsString());
        auto *snapshotPet = receipt->mutable_snapshot()->mutable_pet();
        snapshotPet->set_pet_id((uint64_t{1} << 60) + 802);
        snapshotPet->set_pet_table_id(petTableId);
        snapshotPet->set_level(10);
        PetInstance snapshotPetInstance;
        snapshotPetInstance.set_pet_id(snapshotPet->pet_id());
        snapshotPetInstance.set_pet_table_id(snapshotPet->pet_table_id());
        snapshotPetInstance.set_level(snapshotPet->level());
        snapshotPet->set_instance_proto(snapshotPetInstance.SerializeAsString());
        receipt->mutable_snapshot()->mutable_currency()->set_currency_type(1);
        receipt->mutable_snapshot()->mutable_currency()->set_amount(50);

        // GM 回收的回执只带一条回收明细 AssetRecallLine,不带物品和宠物(asset_op_system.cpp 的 FinishRecall)。
        auto &recallLedger = MutableAssetOpStream(*db.mutable_asset_op_ledger(), ASSET_OP_STREAM_GM_RECALL);
        EXPECT_TRUE(RecordAssetOpOutcome(recallLedger, 3, 1, AssetOpRecordKind::kApplied, 0));
        auto *recallReceipt = recallLedger.add_receipts();
        recallReceipt->set_seq(1);
        recallReceipt->set_request_digest(std::string(32, '\x6b'));
        recallReceipt->set_correlation_id(78);
        auto *recallLine = recallReceipt->mutable_snapshot()->add_recall_lines();
        recallLine->set_currency_type(1);
        recallLine->set_requested(30);
        recallLine->set_taken(20);
        recallLine->set_debt(10);

        auto *cursor = db.mutable_inbox_ledger()->add_cursors();
        cursor->set_domain(1);
        cursor->set_decided_through_seq(5);
        auto *decision = cursor->add_recent();
        decision->set_seq(5);
        decision->set_outcome(1); // PLAYER_INBOX_OUTCOME_APPLIED
        decision->set_request_id(4242);
        decision->set_msg_type(1);

        // 单玩家物品获取封禁(player-inbox-service.md §2.2):加载原样挂上、存盘原样拷回,
        // PlayerItemGainBlockComp 这一层的未知字段要原样留下。
        db.mutable_item_gain_block()->add_item_config_ids(3);

        auto &merchant = *db.mutable_mystery_merchant();
        merchant.set_round_id(3);
        auto *purchase = merchant.add_purchases();
        purchase->set_goods_id(2);
        purchase->set_count(1);

        // 本人近期战斗结果(battle-result-recovery.md §4.1):一条记录,货币 / 掉落 / 消耗各一行,覆盖四个可携带类型。
        // 加载原样挂上、存盘原样拷回,不做整理,所以每层的未知字段都要原样留下。
        auto &battleResults = *db.mutable_battle_results();
        battleResults.set_last_result_seq(4);
        auto *battleResult = battleResults.add_entries();
        battleResult->set_result_seq(4);
        battleResult->set_battle_id((uint64_t{1} << 60) + 861);
        battleResult->set_outcome(1); // BATTLE_OUTCOME_SIDE_A_WIN
        battleResult->set_total_rounds(6);
        battleResult->set_finished_at_ms(1900000000000);
        battleResult->set_settled_at_ms(1900000001000);
        battleResult->set_items_mailed(true); // 掉落两个包都放不下、改由邮件发放(battle-overflow-mail.md)
        auto *resultCurrency = battleResult->add_currencies();
        resultCurrency->set_currency_type(0);
        resultCurrency->set_amount(12);
        auto *resultGained = battleResult->add_items_gained();
        resultGained->set_item_table_id(3);
        resultGained->set_count(2);
        auto *resultConsumed = battleResult->add_items_consumed();
        resultConsumed->set_item_table_id(3);
        resultConsumed->set_count(1);

        // 客户端请求幂等键账本(client-request-idempotency.md §5.3):一条强化记录,覆盖两个可携带类型。
        // 加载原样挂上、存盘原样拷回,不做整理(淘汰在下一次记账时做),所以每层的未知字段都要原样留下。
        auto &clientRequests = *db.mutable_client_request_ledger();
        clientRequests.set_next_seq(2);
        auto *clientRequest = clientRequests.add_records();
        clientRequest->set_key(0x1234'5678'9abc'def1ULL);
        clientRequest->set_kind(static_cast<uint32_t>(ClientRequestKind::kEnhanceEquip));
        clientRequest->set_fingerprint(std::string(kClientRequestFingerprintBytes, '\x3c'));
        clientRequest->set_seq(1);
        clientRequest->set_enhance_success(true);
        clientRequest->set_enhance_level(3);
        auto *battleEconomy = clientRequests.mutable_battle_economy();
        battleEconomy->set_week_starts_at_ms(1900000000000ULL);
        battleEconomy->set_battle_silver_this_week(600);
        battleEconomy->set_battle_exp_this_week(1000);
        battleEconomy->set_silver_rollover_soft_cap(50000);
        battleEconomy->set_silver_rollover_hard_cap(80000);
        auto *materialReward = clientRequests.mutable_material_reward();
        materialReward->set_migrated_to_v2(true);
        materialReward->set_lifetime_earned(660);
        materialReward->set_week_starts_at_ms(1814734800000ULL);
        materialReward->set_earned_this_week(40);
        materialReward->set_stage2_pool_cap(300);
        auto *rewardedAd = clientRequests.mutable_rewarded_ad();
        rewardedAd->set_week_starts_at_ms(1814734800000ULL);
        rewardedAd->set_claimed_this_week(1);
        rewardedAd->set_last_claim_at_ms(1814734900000ULL);
        rewardedAd->set_total_claimed_lifetime(9);
        (*rewardedAd->mutable_slot_claimed_this_week())[1] = 1;

        // 物品数量预留(battle-item-reservation.md):一份战斗预留、一行物品,覆盖三个可携带类型
        // (PlayerItemHoldComp / ItemHold / ItemHoldLine)。加载原样挂上、存盘原样拷回,不做整理,每层的未知字段都要原样留下。
        auto &itemHolds = *db.mutable_item_holds();
        auto *itemHold = itemHolds.add_holds();
        itemHold->set_hold_id((uint64_t{1} << 60) + 862);
        itemHold->set_kind(static_cast<uint32_t>(item_hold::ItemHoldKind::kBattle));
        itemHold->set_created_at_ms(1900000000000);
        itemHold->set_review_after_ms(1900000120000);
        auto *itemHoldLine = itemHold->add_lines();
        itemHoldLine->set_config_id(3);
        itemHoldLine->set_count(1);

        // 待寄邮件(battle-overflow-mail.md):一封战斗改投、一行物品,覆盖三个可携带类型
        // (PlayerMailOutboxComp / MailOutboxEntry / MailOutboxItem)。加载原样挂上、存盘原样拷回,每层的未知字段都要原样留下。
        auto &mailOutbox = *db.mutable_mail_outbox();
        auto *mailEntry = mailOutbox.add_entries();
        mailEntry->set_request_id((uint64_t{1} << 60) + 863);
        mailEntry->set_source(static_cast<uint32_t>(mail_outbox_rules::MailOutboxSource::kBattleOverflow));
        mailEntry->set_source_id((uint64_t{1} << 60) + 862);
        mailEntry->set_title("battle reward");
        mailEntry->set_body("bags were full");
        mailEntry->set_created_at_ms(1900000000000);
        auto *mailItem = mailEntry->add_items();
        mailItem->set_config_id(3);
        mailItem->set_count(1);
        auto *mailCurrency = mailEntry->add_currencies();
        mailCurrency->set_currency_type(1);
        mailCurrency->set_amount(10);

        // 技能冷却与下线保留的 Buff(realtime-cooldown-buff-persistence.md),覆盖三个可携带类型
        // (CooldownTimeListComp / CooldownTimeComp / SavedBuffComp)。冷却组件原样挂上、存盘原样拷回,
        // 开始时刻取过去的值,加载不改写;Buff 条目在只走 Unmarshal 的路径上停在暂存组件里,存盘原样写回。
        auto &cooldown = (*db.mutable_skill_cooldowns()->mutable_cooldown_list())[1];
        cooldown.set_cooldown_table_id(1);
        cooldown.set_start(1700000000000);
        auto *savedBuff = db.add_saved_buffs();
        savedBuff->set_buff_table_id(16);
        savedBuff->set_layer(1);
        savedBuff->set_expire_at_ms(1900000000000);

        // 赛季印单槽进度（season-skills-and-seal-design.md）：覆盖 PlayerSeasonComp / PlayerSeasonSealRecord。
        auto *seasonRecord = db.mutable_season_component()->add_records();
        seasonRecord->set_season_id(1);
        seasonRecord->set_equipped_seal_id(101);
        seasonRecord->set_progress_points(4);
        seasonRecord->set_battle_points(3);
        seasonRecord->set_catchup_points(1);
        seasonRecord->set_revision(2);
        // 同一组件上的流派收藏与五行幻境:覆盖 SavedBattleBuildBookmark / WuxingTowerCompState / WuxingTowerWeeklyBest。
        auto *savedBuild = db.mutable_season_component()->add_saved_builds();
        savedBuild->set_bookmark_id(1);
        savedBuild->set_title("round-trip");
        savedBuild->set_source_battle_id((uint64_t{1} << 60) + 866);
        savedBuild->set_source_player_id(kPlayerId + 1);
        savedBuild->set_class_id(1);
        savedBuild->add_skill_table_ids(skillTableId);
        savedBuild->set_saved_at_ms(1900000000000);
        savedBuild->set_pin_replay(true);
        auto *wuxingTower = db.mutable_season_component()->mutable_wuxing_tower();
        wuxingTower->set_week_key(1);
        wuxingTower->set_run_active(true);
        wuxingTower->set_run_id(3);
        wuxingTower->set_current_floor(2);
        wuxingTower->add_active_sigil_ids(601);
        wuxingTower->set_revision(4);
        wuxingTower->set_realm_version(2);
        wuxingTower->set_run_seed((uint64_t{1} << 63) + 867);
        auto *weeklyBest = wuxingTower->mutable_weekly_best_self();
        weeklyBest->set_floor(1);
        weeklyBest->set_achieved_ms(1900000000000);
        weeklyBest->set_formation_id(3);
        weeklyBest->add_sigil_ids(601);

        // 五行试炼志 V2（long-term-progression-v2.md）：覆盖全六层嵌套消息未知字段携带。
        auto &trialJournal = *db.mutable_trial_journal_component();
        trialJournal.set_lit_seal_bits(std::string(1, '\x05'));
        trialJournal.set_claimed_milestone_bits(std::string(1, '\x01'));
        trialJournal.set_state_revision(3);
        auto *trialRecord = trialJournal.add_records();
        trialRecord->set_entry_id(101);
        trialRecord->set_rule_version(1);
        auto *soloBest = trialRecord->mutable_solo_best();
        soloBest->set_best_rounds(6);
        auto *loadout = soloBest->mutable_loadout();
        loadout->set_pet_table_id(petTableId);
        loadout->add_artifact_effect_ids(1);
        loadout->add_artifact_effect_ids(8);
        loadout->set_season_seal_id(101);
        auto *coopBest = trialRecord->mutable_coop_best();
        coopBest->set_best_rounds(5);
        coopBest->set_party_size(2);
        coopBest->set_pet_table_id(petTableId);
        coopBest->add_teammate_names("partner-a");
        auto *seasonArchive = trialJournal.add_season_records();
        seasonArchive->set_season_id(1);
        seasonArchive->add_lit_seal_ids(3011);
        seasonArchive->add_claimed_milestone_ids(301);

        // 装备品相/技能制书/手艺熟练度与代打摊位（equipment-quality-and-skill-crafting-v1.md）：覆盖 PlayerCraftComp / CraftedSkillBookEntry。
        auto &craft = *db.mutable_craft_component();
        craft.set_forge_mastery_exp(25);
        craft.set_scroll_mastery_exp(62);
        craft.set_scroll_craft_revision(4);
        craft.set_next_book_seq(3);
        craft.set_proxy_stall_open(true);
        craft.set_proxy_forge_fee_gold(60);
        craft.set_proxy_scroll_fee_gold(80);
        craft.add_book_unlocked_skill_ids(10001);
        auto *craftBook = craft.add_skill_books();
        craftBook->set_book_id(2);
        craftBook->set_skill_table_id(10041);
        craftBook->set_scroll_id(2);
        craftBook->set_rarity_tier(1);
        craftBook->set_bound(true);
        craftBook->set_crafter_name("宗师测试");
        craftBook->set_crafter_player_id(db.player_id());
        craftBook->set_crafter_title_id(6);

        // 瑞兽迎春限时活动持久状态：覆盖 PlayerFestivalBeastComp 全部子消息。
        auto &festival = *db.mutable_festival_beast_component();
        festival.set_state_revision(5);
        auto *period = festival.add_period_progress();
        period->set_activity_instance_id(202601);
        period->set_wins(3);
        period->set_required_wins(3);
        period->set_reward_identity("festival_beast_chunxishou_v1");
        auto *elig = festival.add_eligibilities();
        elig->set_reward_identity("festival_beast_chunxishou_v1");
        elig->set_reward_definition_version(1);
        elig->set_reward_pet_table_id(101);
        elig->set_source_activity_instance_id(202601);
        elig->set_earned_at_ms(1795651200000);
        auto *fbReceipt = festival.add_claim_receipts();
        fbReceipt->set_reward_identity("festival_beast_chunxishou_v1");
        fbReceipt->set_request_id("7b64a021-8f2a-4c31-93ab-1a4d5c6e7f80");
        fbReceipt->set_reward_definition_version(1);
        fbReceipt->set_reward_pet_table_id(101);
        fbReceipt->set_pet_id(77001);
        fbReceipt->set_claimed_at_ms(1795651250000);
        auto *pending = festival.mutable_pending_launch();
        pending->set_request_id("3c8e72d4-9b11-4f9e-b1c2-998877665544");
        pending->set_activity_instance_id(202601);
        pending->set_config_revision(1);
        pending->set_reward_identity("festival_beast_chunxishou_v1");
        pending->set_locked_pet_id(77002);
        pending->set_locked_owner_level(30);
        pending->set_matched_tier_id(3);
        pending->set_battle_config_id(111);
        pending->set_launch_state(2);
        pending->set_battle_id(90002);
        pending->set_requested_at_ms(1795651300000);
        pending->set_admitted_at_ms(1795651301000);

        // 官方灵石百宝阁限购组件（spirit-shop-and-starter-packs-v1.md）：覆盖全部子消息。
        auto &spiritShop = *db.mutable_spirit_shop();
        spiritShop.set_shop_revision(2);
        auto *goodsRec = spiritShop.add_goods_records();
        goodsRec->set_goods_id(101);
        goodsRec->set_lifetime_bought(1);
        goodsRec->set_week_starts_at_ms(1795035600000ULL);
        goodsRec->set_weekly_bought(1);
        auto *groupRec = spiritShop.add_group_records();
        groupRec->set_group_id(1);
        groupRec->set_lifetime_used(60);
        groupRec->set_week_starts_at_ms(1795035600000ULL);
        groupRec->set_weekly_used(60);

        // 游历手记双轨进度与典藏状态（activity-travel-pass-and-showcase-v1.md）：覆盖全部子消息。
        auto &travelPass = *db.mutable_travel_pass();
        travelPass.set_pass_revision(3);
        travelPass.set_equipped_frame_key("frame_travel_qingyun_s1");
        travelPass.set_equipped_title_key("title_travel_qingyun_s1");
        auto *passSeason = travelPass.add_seasons();
        passSeason->set_pass_id(1);
        passSeason->set_progress_points(150);
        passSeason->set_premium_unlocked(true);
        passSeason->set_premium_unlocked_at_ms(1795521600000ULL);
        passSeason->set_free_claimed_mask(0x03ULL);
        passSeason->set_premium_claimed_mask(0x01ULL);
        passSeason->add_unlocked_cosmetic_keys("frame_travel_qingyun_s1");
        passSeason->add_unlocked_cosmetic_keys("title_travel_qingyun_s1");

        // 装备流派方案预设（equipment-loadout-presets-v1.md）：覆盖全部子消息与槽位映射。
        auto &equipLoadout = *db.mutable_equip_loadout_component();
        equipLoadout.set_unlocked_scheme_count(2);
        equipLoadout.set_active_scheme_id(2);
        equipLoadout.set_state_version(5);
        equipLoadout.set_last_request_id("loadout_req_000001");
        equipLoadout.set_last_base_version(4);
        equipLoadout.set_last_scheme_id(2);
        auto *loadoutScheme = equipLoadout.add_schemes();
        loadoutScheme->set_scheme_id(2);
        loadoutScheme->set_name("速攻流");
        loadoutScheme->set_role_tag(1);
        loadoutScheme->set_linked_skill_scheme_id(2);
        loadoutScheme->set_linked_attribute_scheme_id(1);
        auto *slotBinding = loadoutScheme->add_slots();
        slotBinding->set_slot(3);
        slotBinding->set_item_guid((uint64_t{1} << 60) + 999);

        // 江湖恩怨与天墉生死状(battle-jianghu-grudge-duel-bounty-v1.md):战败印记,外加一笔还没结清的预扣。
        auto &jianghu = *db.mutable_jianghu_component();
        jianghu.set_duel_refuse_strangers(true);
        jianghu.set_owner_revision(2);
        jianghu.set_defeat_mark_expires_at_ms(1900000000000);
        jianghu.set_defeat_mark_winner_id(kPlayerId + 1);
        jianghu.set_defeat_mark_winner_name("round-trip-rival");
        jianghu.set_defeat_mark_style_id(1);
        jianghu.set_defeat_mark_battle_id((uint64_t{1} << 60) + 867);
        jianghu.set_pending_silver_fee_battle_id((uint64_t{1} << 60) + 868);
        jianghu.set_pending_silver_fee_amount(500);
        jianghu.set_pending_silver_fee_review_after_ms(1900000120000);

        // 夹具自洽:校验不过时加载会挂失效标记、打 ERROR,往返仍能过,但测的就是一个被 fail-closed 的玩家了。
        EXPECT_TRUE(ValidateAssetOpLedger(db.asset_op_ledger()).empty()) << ValidateAssetOpLedger(db.asset_op_ledger());
        EXPECT_TRUE(player_inbox_rules::ValidateLedger(db.inbox_ledger()).empty())
            << player_inbox_rules::ValidateLedger(db.inbox_ledger());
        EXPECT_TRUE(client_request_ledger::Validate(db.client_request_ledger()).empty())
            << client_request_ledger::Validate(db.client_request_ledger());
        EXPECT_TRUE(item_hold::Validate(db.item_holds()).empty()) << item_hold::Validate(db.item_holds());
        EXPECT_TRUE(mail_outbox_rules::Validate(db.mail_outbox()).empty()) << mail_outbox_rules::Validate(db.mail_outbox());
        return all;
    }

    // 戳的期望值:max(本二进制世代, 加载世代),0 按 1(设计 §3.3)。player_database_1 删除之前取两表加载世代的最小值。
    static uint32_t ExpectedStamp(uint32_t schemaGen)
    {
        return std::max(persist_schema::kPersistSchemaGen, player_persist::EffectiveSchemaGen(schemaGen));
    }

    std::vector<entt::entity> players;
};

// §4.3 步骤 1-4:每个可携带节点上的未知字段,经一次加载与存盘,原样留在同类型的节点上。
TEST_F(PersistRoundTripTest, UnknownFieldsOnEveryCarriedNodeSurviveLoadAndSave)
{
    const uint32_t loadedGen = persist_schema::kPersistSchemaGen + 3;

    // 第一跳只为得到「加载期修补之后」的稳定形状;注入从这份基线出发,避免把加载修补误判成丢字段。
    PlayerAllData baseline;
    ASSERT_TRUE(LoadAndMarshal(BuildEveryPersistedType(loadedGen), baseline));

    ProbeLedger ledger;
    PlayerAllData probed(baseline);
    InjectProbes(probed, ledger);
    ASSERT_FALSE(ledger.injected.empty());

    // 覆盖率:可携带集合里的每个类型都至少注入过一个节点,否则这个测试守不住它。
    std::set<std::string> visited;
    std::set<std::string> required;
    CollectCarriedTypes(*PlayerAllData::descriptor(), visited, required);
    std::vector<std::string> uncovered;
    for (const auto &name : required)
    {
        if (!ledger.injectedTypes.contains(name))
        {
            uncovered.push_back(name);
        }
    }
    EXPECT_TRUE(uncovered.empty())
        << "夹具没有覆盖这些可携带类型(在 BuildEveryPersistedType 里补一个能撑过加载的节点,"
           "或在 proto 上按设计 §3.2 标冻结 / 未携带): "
        << Join(uncovered);

    // 走字节:等价于新版本写下的记录被本二进制解析,新字段落进各层 UnknownFieldSet。
    PlayerAllData fromNewerVersion;
    ASSERT_TRUE(fromNewerVersion.ParseFromString(probed.SerializeAsString()));

    PlayerAllData resaved;
    ASSERT_TRUE(LoadAndMarshal(fromNewerVersion, resaved));
    std::vector<ProbeHit> found;
    CollectProbes(resaved, found);
    auto expected = ledger.injected;
    std::sort(expected.begin(), expected.end());
    std::sort(found.begin(), found.end());
    EXPECT_EQ(expected, found) << DescribeProbeDiff(expected, found);

    // 存回去的记录再被读一次也一样:输出本身就是下一跳的输入,探针不会越传越少。
    PlayerAllData resavedAgain;
    ASSERT_TRUE(LoadAndMarshal(resaved, resavedAgain));
    std::vector<ProbeHit> foundAgain;
    CollectProbes(resavedAgain, foundAgain);
    std::sort(foundAgain.begin(), foundAgain.end());
    EXPECT_EQ(expected, foundAgain) << DescribeProbeDiff(expected, foundAgain);

    EXPECT_EQ(ExpectedStamp(loadedGen), resaved.player_database_data().persist_schema_gen());
}

// 调用方复用同一份输出(上一次的落盘快照)时,顶层与欠款携带的未知字段是替换而不是追加,不会越存越多。
TEST_F(PersistRoundTripTest, MarshalIntoReusedOutputDoesNotDuplicateCarriedFields)
{
    PlayerAllData baseline;
    ASSERT_TRUE(LoadAndMarshal(BuildEveryPersistedType(0), baseline));
    ProbeLedger ledger;
    InjectProbes(baseline, ledger);
    PlayerAllData fromNewerVersion;
    ASSERT_TRUE(fromNewerVersion.ParseFromString(baseline.SerializeAsString()));

    const auto player = NewPlayer();
    PlayerAllDataMessageFieldsUnmarshal(player, fromNewerVersion);
    PlayerAllData out;
    ASSERT_TRUE(player_persist::MarshalPlayerForPersist(player, kPlayerId, out));
    ASSERT_TRUE(player_persist::MarshalPlayerForPersist(player, kPlayerId, out));

    std::vector<ProbeHit> found;
    CollectProbes(out, found);
    auto expected = ledger.injected;
    std::sort(expected.begin(), expected.end());
    std::sort(found.begin(), found.end());
    EXPECT_EQ(expected, found) << DescribeProbeDiff(expected, found);
}

// 购买去重回执与更高版本的宠物字段一起携带；加载/重存不能把已付款请求变回可执行。
TEST_F(PersistRoundTripTest, PetPurchaseReceiptAndUnknownFieldsSurviveLoadAndResave)
{
    PlayerAllData baseline;
    ASSERT_TRUE(LoadAndMarshal(BuildEveryPersistedType(0), baseline));
    auto &pets = *baseline.mutable_player_database_data()->mutable_pet_component();
    ASSERT_GT(pets.pets_size(), 0);
    pets.set_last_purchase_sequence((uint64_t{1} << 45) + 9);
    pets.set_last_purchase_pet_table_id(pets.pets(0).pet_table_id());
    pets.set_last_purchase_pet_id(pets.pets(0).pet_id());
    pets.set_last_purchase_price_gold((uint64_t{1} << 40) + 777);
    pets.GetReflection()->MutableUnknownFields(&pets)->AddVarint(kProbeFieldNumber, 8675309);
    // 新条目池与五阶沿同一持久组件落盘；正式加载/重存必须完整保留请求去重上下文。
    auto& cultivated = *pets.mutable_pets(0);
    (*cultivated.mutable_entry_allocated())[503] = 2;
    (*cultivated.mutable_entry_allocated())[9999] = 3; // 更新版本的条目不能被旧加载路径删掉。
    cultivated.set_entry_state_version(7);
    cultivated.set_entry_last_request_id("persist-pet-entries-0001");
    cultivated.set_entry_last_base_version(6);
    cultivated.set_entry_last_config_version(1);
    *cultivated.mutable_entry_last_target() = cultivated.entry_allocated();
    cultivated.set_cultivation_tier(4);
    cultivated.GetReflection()->MutableUnknownFields(&cultivated)->AddVarint(kProbeFieldNumber, 445566);
    const auto expected = pets;

    PlayerAllData decoded;
    ASSERT_TRUE(decoded.ParseFromString(baseline.SerializeAsString()));
    PlayerAllData resaved;
    ASSERT_TRUE(LoadAndMarshal(decoded, resaved));
    EXPECT_TRUE(DiffAgainst(expected, resaved.player_database_data().pet_component()).empty());
    PlayerAllData resavedAgain;
    ASSERT_TRUE(LoadAndMarshal(resaved, resavedAgain));
    EXPECT_TRUE(DiffAgainst(expected, resavedAgain.player_database_data().pet_component()).empty());
}

// 盖戳:取 max(本二进制世代, 加载世代);未盖戳(0)按 1。
// player_database_1 删除之前两表同值、取两表加载世代的最小值;现在只有一张表。
TEST_F(PersistRoundTripTest, StampIsMaxOfBinaryAndLoadedGeneration)
{
    const uint32_t k = persist_schema::kPersistSchemaGen;
    for (const uint32_t loadedGen : {0u, 1u, k, k + 3})
    {
        SCOPED_TRACE(testing::Message() << "loaded=" << loadedGen);
        PlayerAllData saved;
        ASSERT_TRUE(LoadAndMarshal(BuildEveryPersistedType(loadedGen), saved));
        EXPECT_EQ(ExpectedStamp(loadedGen), saved.player_database_data().persist_schema_gen());
        EXPECT_EQ(kPlayerId, saved.player_database_data().player_id());
    }
    // 显式钉住结果,免得 ExpectedStamp 与被测实现一起写错。
    EXPECT_EQ(k, ExpectedStamp(0)) << "机制上线前的记录 / 新号种子 → 本二进制世代";
    EXPECT_EQ(k + 3, ExpectedStamp(k + 3)) << "比本二进制新的记录保留更高的戳";
}

// Carry 组件是持久数据类:缺了就整份拒存,不补空组件(补空等于把新版本写进来的整列抹掉)。
TEST_F(PersistRoundTripTest, MarshalRefusesWhenTheCarryComponentIsMissing)
{
    const auto player = NewPlayer();
    PlayerAllDataMessageFieldsUnmarshal(player, BuildEveryPersistedType(0));
    tlsEcs.actorRegistry.remove<PlayerDatabaseCarryComp>(player);
    PlayerAllData previous;
    previous.mutable_player_database_data()->set_player_id(kPlayerId + 1);
    const auto previousBytes = previous.SerializeAsString();
    EXPECT_FALSE(player_persist::MarshalPlayerForPersist(player, kPlayerId, previous));
    EXPECT_EQ(previousBytes, previous.SerializeAsString()) << "拒绝必须保留原输出";
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<PlayerDatabaseCarryComp>(player)) << "存盘只读,不得补建缺失的载体";
}

// §12.1 持久值域:新版本写下、超出本版本值域的值,经两跳「加载 → 统一存盘入口」原样往返。
// 本版本只按自己的配置算生效值(超上限的存储等级按上限、超额的加点池不生效、未知维度键不生效、
// 超 max_rank 的重数按表上限生效……),不改写持久组件 —— 加载期改掉的东西会随下一次存盘落库,升回新版本也恢复不了。
//
// 只比本批规则管的组件:level_component、skill_list、attribute_component 整份,以及每只宝宝的 allocated
// (外加宝宝等级与出战指向)。不比的字段与原因:
//   - derived_attributes_component(BaseAttributesComp)与宝宝实例的当前 HP / MP:加载重算按本版本上限向下夹,
//     是设计内接受的改写(§12.1 W3,消耗型状态);speed / armor 等是每次加载按本版本重算的派生缓存(§12.1 N13);
//   - 其余组件(背包、任务、货币、各本账本):不涉及本用例构造的值域,由上面几个用例与各自的测试覆盖。
TEST_F(PersistRoundTripTest, ValueDomainsBeyondThisBuildSurviveLoadAndSave)
{
    constexpr uint32_t kClassId = 1;
    constexpr uint32_t kStoredLevel = playerlevel::kMaxLevel + 15;
    constexpr uint32_t kUnknownDimensionId = 987654;    // 本版本维度表里没有的维度,写在角色方案里
    constexpr uint32_t kUnknownPetDimensionId = 987655; // 同上,写在宝宝身上

    // 在共享夹具的一份拷贝上改,不动 BuildEveryPersistedType:其余用例测的是版本内认识这些值的正常路径。
    PlayerAllData input = BuildEveryPersistedType(0);
    auto &db = *input.mutable_player_database_data();

    // —— 职业与存储等级:新版本把上限提高到 kMaxLevel 以上之后升上去的等级 ——
    db.mutable_uint32_pb_component()->set_class_(kClassId);
    db.mutable_level_component()->set_level(kStoredLevel);

    // —— 技能列表。表 ID 从本版本的表里现取,只存 id 不存表行指针(表行只在下一次 Load 之前有效)——
    const auto *classRow = ClassTableManager::Instance().FindByIdSilent(kClassId).first;
    ASSERT_NE(nullptr, classRow) << "职业表里没有职业 " << kClassId;
    std::set<uint32_t> seedIds;
    for (const uint32_t seedId : classRow->skill())
    {
        if (seedId != 0)
        {
            seedIds.insert(seedId);
        }
    }
    ASSERT_FALSE(seedIds.empty()) << "职业 " << kClassId << " 没有初始技能,覆盖不到「种子已在列表里」这条路径";
    uint32_t overRankSkillId = 0; // 本职业、非种子、有重数上限:存一个高于本版本 max_rank 的重数
    uint32_t overRankMaxRank = 0;
    uint32_t unrankedSkillId = 0; // 本职业、非种子:存 rank 0(新版本里它可能已改成通用技能)
    uint32_t generalSkillId = 0;  // 通用技能:存非 0 的 rank(新版本里它可能已改成职业技能)
    for (const auto &row : SkillTableManager::Instance().FindAll().data())
    {
        if (seedIds.contains(row.id()))
        {
            continue;
        }
        if (row.class_id() == kClassId)
        {
            if (overRankSkillId == 0 && row.max_rank() > 0)
            {
                overRankSkillId = row.id();
                overRankMaxRank = row.max_rank();
            }
            else if (unrankedSkillId == 0)
            {
                unrankedSkillId = row.id();
            }
        }
        else if (row.class_id() == 0 && generalSkillId == 0)
        {
            generalSkillId = row.id();
        }
    }
    ASSERT_NE(0u, overRankSkillId) << "技能表里没有职业 " << kClassId << " 的、max_rank > 0 的非种子技能";
    ASSERT_NE(0u, unrankedSkillId) << "技能表里没有职业 " << kClassId << " 的第二个非种子技能";
    ASSERT_NE(0u, generalSkillId) << "技能表里没有通用技能(class_id = 0)";

    auto &skillList = *db.mutable_skill_list();
    skillList.clear_skill_list();
    uint64_t nextSkillGuid = (uint64_t{1} << 60) + 860;
    const auto addSkill = [&skillList, &nextSkillGuid](uint32_t skillTableId, uint32_t rank) {
        auto *entry = skillList.add_skill_list();
        entry->set_id(nextSkillGuid++);
        entry->set_skill_table_id(skillTableId);
        entry->set_rank(rank);
    };
    // 种子全在列表里且已学(职业技能 1 重):GrantInitialSkills 既不追加、也不原地补重数,列表只经历加载本身的处理。
    for (const uint32_t seedId : seedIds)
    {
        const auto *seedRow = SkillTableManager::Instance().FindByIdSilent(seedId).first;
        addSkill(seedId, (seedRow != nullptr && seedRow->class_id() != 0) ? 1 : 0);
    }
    addSkill(overRankSkillId, overRankMaxRank + 5);
    addSkill(unrankedSkillId, 0);
    addSkill(generalSkillId, 3);

    // —— 角色加点:已知维度合计超过本版本 kMaxLevel 级的总量(新版本按更高的上限加的点),外加一个未知维度 ——
    std::vector<uint32_t> playerDims;
    uint64_t playerTotalBound = 0;
    for (const auto &pool : AttributePoolTableManager::Instance().FindAll().data())
    {
        for (const auto *dim : AttributeDimensionTableManager::Instance().GetByPoolId(pool.id()))
        {
            if (PlayerAttributeSystem::IsPlayerDimension(dim->id()))
            {
                playerDims.push_back(dim->id());
            }
        }
        if (!playerDims.empty())
        {
            // kMaxLevel 级总量的上界:TotalPoints 还要扣掉解锁前的等级,只会更小;夹具没有 bonus_points。
            playerTotalBound =
                uint64_t{pool.base_points()} + uint64_t{pool.points_per_level()} * playerlevel::kMaxLevel;
            break;
        }
    }
    ASSERT_FALSE(playerDims.empty()) << "属性池表里没有角色池维度";
    ASSERT_LT(playerTotalBound, uint64_t{UINT32_MAX});
    ASSERT_EQ(1, db.attribute_component().schemes_size());
    auto &allocated = *db.mutable_attribute_component()->mutable_schemes(0)->mutable_allocated();
    allocated[playerDims[0]] = static_cast<uint32_t>(playerTotalBound + 1);
    if (playerDims.size() > 1)
    {
        allocated[playerDims[1]] = 7;
    }
    ASSERT_FALSE(AttributeDimensionTableManager::Instance().Exists(kUnknownDimensionId));
    allocated[kUnknownDimensionId] = 30;

    // —— 宝宝:等级不低于主人的生效等级(kMaxLevel),加载时的等级跟随只升不降,不会改它;宝宝池已知维度超过本版本
    //     按宝宝等级算的总量,外加两个对宝宝未知的键(表里没有的维度、归角色池的维度)——
    bool foundPetPool = false;
    uint32_t petPoolId = 0;
    uint64_t petTotalBound = 0;
    for (const auto &pool : AttributePoolTableManager::Instance().FindAll().data())
    {
        if (pool.owner_type() == PetSystem::kPoolOwnerPet)
        {
            foundPetPool = true;
            petPoolId = pool.id();
            petTotalBound = uint64_t{pool.base_points()} + uint64_t{pool.points_per_level()} * kStoredLevel;
            break;
        }
    }
    ASSERT_TRUE(foundPetPool) << "属性池表里没有宝宝池(owner_type=" << PetSystem::kPoolOwnerPet << ")";
    ASSERT_LT(petTotalBound, uint64_t{UINT32_MAX});
    const auto &petDims = AttributeDimensionTableManager::Instance().GetByPoolId(petPoolId);
    ASSERT_FALSE(petDims.empty()) << "宝宝池没有维度";
    ASSERT_EQ(1, db.pet_component().pets_size());
    auto &pet = *db.mutable_pet_component()->mutable_pets(0);
    pet.set_level(kStoredLevel);
    auto &petAllocated = *pet.mutable_allocated();
    petAllocated[petDims.front()->id()] = static_cast<uint32_t>(petTotalBound + 1);
    ASSERT_FALSE(AttributeDimensionTableManager::Instance().Exists(kUnknownPetDimensionId));
    petAllocated[kUnknownPetDimensionId] = 20;
    petAllocated[playerDims[0]] = 4;
    // 出战指向这只宝宝:主人生效等级低于宝宝等级,加载不取消出战(只在升级重算时取消;召唤与战斗快照在运行期按等级拦)。
    db.mutable_pet_component()->set_active_pet_id(pet.pet_id());

    // 第一跳:本二进制读到新版本写下的记录,原样存回。
    PlayerAllData firstHop;
    ASSERT_TRUE(LoadAndMarshal(input, firstHop));
    {
        SCOPED_TRACE("第一跳");
        ExpectValueDomainsKept(input.player_database_data(), firstHop.player_database_data());
    }

    // 第二跳:存回去的记录再被读一次,仍与新版本写下的输入相同(没有攒到下一次加载才发生的改写)。
    PlayerAllData secondHop;
    ASSERT_TRUE(LoadAndMarshal(firstHop, secondHop));
    {
        SCOPED_TRACE("第二跳");
        ExpectValueDomainsKept(input.player_database_data(), secondHop.player_database_data());
    }
}
