// 战斗服故障点的开关判定与触发行为单测(battle_fault_point.h;用途见 docs/design/smoke-only-defect-gates.md 第 7 节 C「建房中」)。
//
// 与 battle_minor_play_deadline_test.cpp 同一种组织方式:不进 battle.vcxproj 的 ClCompile 列表,登记在
// cpp/tests/rpc_controller_test/rpc_controller_test.vcxproj 里随那个测试工程跑;头文件不依赖 muduo / protobuf,也可以独立编。
//
// 独立跑法(仓库根目录,Linux 或带 g++ 的容器;gtest 用仓库里已经 vendored 的那份):
//
//   GT=third_party/googletest/googletest
//   g++ -std=c++23 -I cpp/nodes/battle -I cpp/libs/engine/core -I "$GT/include" -I "$GT"
//       cpp/nodes/battle/tests/battle_fault_point_test.cpp
//       "$GT/src/gtest-all.cc" "$GT/src/gtest_main.cc"
//       -lssl -lcrypto -lpthread -o /tmp/battle_fault_point_test
//   /tmp/battle_fault_point_test
//
// (上面四行是同一条命令,换行只为可读;实际执行时接成一行。)

#include <gtest/gtest.h>

#include <string>

#include "battle_fault_point.h"

namespace
{

using battle_fault_point::FaultPoint;
using battle_fault_point::Resolve;
using battle_fault_point::Verdict;
using token_security::RunMode;

TEST(BattleFaultPoint, NotRequestedWhenUnsetOrBlank)
{
	for (const char *raw : {"", "   ", "\t\n"})
	{
		for (const RunMode mode : {RunMode::kProd, RunMode::kDev, RunMode::kTest})
		{
			const auto resolution = Resolve(raw, mode);
			EXPECT_EQ(resolution.verdict, Verdict::kNotRequested) << "raw=[" << raw << "]";
			EXPECT_EQ(resolution.point, FaultPoint::kNone);
		}
	}
}

TEST(BattleFaultPoint, ArmsOnlyInDevOrTest)
{
	for (const RunMode mode : {RunMode::kDev, RunMode::kTest})
	{
		const auto resolution = Resolve("  crash_before_create_battle_reply \n", mode);
		EXPECT_EQ(resolution.verdict, Verdict::kArmed);
		EXPECT_EQ(resolution.point, FaultPoint::kCrashBeforeCreateBattleReply);
	}
}

TEST(BattleFaultPoint, RefusedInProdWhateverTheName)
{
	for (const char *raw : {"crash_before_create_battle_reply", "no_such_point"})
	{
		const auto resolution = Resolve(raw, RunMode::kProd);
		EXPECT_EQ(resolution.verdict, Verdict::kRefusedInProd) << raw;
		EXPECT_EQ(resolution.point, FaultPoint::kNone) << "生产模式下点了名也不开";
	}
}

TEST(BattleFaultPoint, UnknownNameStaysDisabled)
{
	for (const char *raw : {"crash_before_create_battle", "CRASH_BEFORE_CREATE_BATTLE_REPLY", "crash_before_create_battle_reply,other"})
	{
		const auto resolution = Resolve(raw, RunMode::kDev);
		EXPECT_EQ(resolution.verdict, Verdict::kUnknownName) << raw;
		EXPECT_EQ(resolution.point, FaultPoint::kNone) << "名字要逐字对上,不猜";
	}
}

// 环境变量名、故障点名与触发行是演练脚本认的原文(tools/scripts/lib/fault_drill_common.ps1、
// tools/scripts/fault_drill_battle_crash.ps1),改了两边都要改。
TEST(BattleFaultPoint, ContractStrings)
{
	EXPECT_STREQ(battle_fault_point::kEnv, "BATTLE_FAULT_POINT");
	EXPECT_STREQ(battle_fault_point::Name(FaultPoint::kCrashBeforeCreateBattleReply), "crash_before_create_battle_reply");
	EXPECT_STREQ(battle_fault_point::Name(FaultPoint::kNone), "none");
}

// 演练脚本等的就是 stderr 里以这一段开头的一行(stdout 重定向到文件时整块缓冲,不可靠)。
TEST(BattleFaultPoint, AnnounceArmedWritesTheLineTheDrillWaitsFor)
{
	::testing::internal::CaptureStderr();
	battle_fault_point::AnnounceArmed(FaultPoint::kCrashBeforeCreateBattleReply);
	const std::string output = ::testing::internal::GetCapturedStderr();
	EXPECT_EQ(output.rfind("[FaultPoint] armed: crash_before_create_battle_reply ", 0), 0u) << output;
}

TEST(BattleFaultPoint, ExitProcessNowExitsWithTheFaultPointCode)
{
	// 子进程重新执行本测试程序再触发(与 battle_observer_contract_test.cpp 的 AssertInFreshOutcomeProcess 同一做法),父进程不受影响。
	struct RestoreDeathStyle
	{
		std::string previous;
		~RestoreDeathStyle() { GTEST_FLAG_SET(death_test_style, previous); }
	} restore{GTEST_FLAG_GET(death_test_style)};
	GTEST_FLAG_SET(death_test_style, "threadsafe");
	EXPECT_EXIT(battle_fault_point::ExitProcessNow(FaultPoint::kCrashBeforeCreateBattleReply, 42),
	            ::testing::ExitedWithCode(battle_fault_point::kExitCode),
	            "crash_before_create_battle_reply fired: battle_id=42");
}

} // namespace
