// 由 proto 生成器(tools/proto_generator/protogen/internal/persistschema)按 proto/persist_schema_gen.txt 生成,不要手改。
// 设计:docs/design/mixed-version-persist-field-protection.md §3、§4.3。
#pragma once

#include <array>
#include <cstdint>
#include <string_view>

namespace persist_schema
{
// 本二进制认识的玩家持久 schema 世代。存盘给两张玩家表盖章 max(kPersistSchemaGen, 加载世代)(§3.3)。
inline constexpr uint32_t kPersistSchemaGen = 1;

// 显式冻结的持久消息类型全名(§3.2 R1)。往返一致性测试不在这些类型的节点上注入未知字段,但继续向下遍历。
inline constexpr std::array<std::string_view, 6> kFrozenMessageTypes = {
    "BagAllData",
    "BagAllData.DynamicBagData",
    "ItemEntry",
    "PlayerAllData",
    "QuestAllData",
    "QuestScopeData",
};

// 存盘时不原样携带的持久字段 "<消息全名>.<字段名>"(§3.2)。往返一致性测试不经由它们注入。
inline constexpr std::array<std::string_view, 1> kUncarriedFields = {
    "player_database.stress_test_probe",
};

// 已退役的持久字段(台账 retired 行,§3.1),按消息全名、字段号升序。残留字节照样原样携带;
// 判"带着更新版本的字段"(§4.4 守卫)时排除它们,见 unknown_field_carry::CarriesNewerVersionFields。
struct RetiredField
{
    std::string_view message; // 消息全名,不带前导点
    int number;
};
inline constexpr std::array<RetiredField, 39> kRetiredFields = {{
    {"ClientRequestRecord", 40},
    {"ClientRequestRecord", 41},
    {"FestivalBeastPeriodProgress", 4},
    {"FestivalBeastPermanentEligibility", 6},
    {"ItemEntry", 1},
    {"ItemEntry", 2},
    {"ItemEntry", 3},
    {"ItemEntry", 13},
    {"ItemEntry", 14},
    {"MissionListComp", 3},
    {"PlayerAllData", 3},
    {"PlayerAllData", 4},
    {"PlayerAllData", 5},
    {"PlayerAllData", 6},
    {"PlayerBattleResult", 44},
    {"PlayerBattleResult", 45},
    {"PlayerCraftComp", 16},
    {"PlayerCraftComp", 17},
    {"PlayerProfileComp", 20},
    {"PlayerProfileComp", 21},
    {"PlayerProfileComp", 25},
    {"PlayerRenameOp", 6},
    {"QuestAllData", 1},
    {"QuestAllData", 2},
    {"QuestAllData", 4},
    {"QuestScopeData", 3},
    {"TravelPassSeasonProgress", 8},
    {"TrialJournalCoopRecord", 3},
    {"TrialJournalSoloRecord", 2},
    {"WuxingTowerCompState", 9},
    {"WuxingTowerCompState", 10},
    {"WuxingTowerCompState", 22},
    {"WuxingTowerCompState", 23},
    {"player_database", 10},
    {"player_database", 17},
    {"player_database", 18},
    {"player_database", 19},
    {"player_database_1", 3},
    {"player_database_1", 4},
}};

// 字段 <message>#<number> 是否已退役。
[[nodiscard]] constexpr bool IsRetiredField(std::string_view message, int number)
{
    for (const auto &field : kRetiredFields)
    {
        if (field.number == number && field.message == message)
        {
            return true;
        }
    }
    return false;
}
} // namespace persist_schema
