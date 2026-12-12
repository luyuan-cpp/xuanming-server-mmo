#pragma once

// 战斗服故障点:只在开发 / 测试运行模式下生效、点名开启的「到这一步就让进程立即退出」开关,给故障演练制造确定的崩溃时点
// (docs/design/smoke-only-defect-gates.md 第 7 节 C「建房中」)。
//
// 为什么要它:建房在 battle 里是一个 loop 任务,从收到请求到回应答只有几毫秒,从外面杀进程卡不准这个时点,演练只能碰运气、
// 落点要事后对日志才知道。业界通行的做法是在代码里留命名故障点,由环境变量或测试命令点名开启:etcd 的 gofail
// (GOFAIL_FAILPOINTS)、TiKV 的 fail-rs(FAILPOINTS)、MongoDB 的 configureFailPoint(要先开 enableTestCommands)、
// RocksDB 的 TEST_SYNC_POINT(只编进测试构建)。这里取其中最小的一种:进程启动时读一次环境变量,点了名的故障点到达时退出进程。
//
// 安全边界(fail-closed):
//   - 只在 BATTLE_RUN_MODE=dev / test 下生效(与直连开发旁路同一个运行模式判定,battle_security.h)。生产模式下点了名也不开,
//     启动日志打 ERROR。部署链(k8s_deploy.ps1)从不注入 BATTLE_RUN_MODE,生产恒为 prod。
//   - 认不出的名字不开(打 ERROR),不会因为拼错名字在意外的地方崩。
//   - 只在启动时读一次,运行期没有开关入口:不加管理接口,不多一块攻击面。
//
// 纯函数头,不依赖 muduo / protobuf;单测 tests/battle_fault_point_test.cpp。

#include "security/token_security.h"

#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <string>
#include <string_view>

namespace battle_fault_point
{

// 点名故障点的环境变量,值是故障点名字;没设或全是空白 = 不开。
inline constexpr char kEnv[] = "BATTLE_FAULT_POINT";

enum class FaultPoint
{
	kNone,
	// 建房成功、应答还没回给 match 时退出(BattleRoomManager::HandleCreateBattle 成功路径末尾)。此刻房间与定时器已建,
	// 开局公告与确认事件已交给 Kafka producer(送没送到不确定,与真实崩溃一样),match 等不到应答。
	kCrashBeforeCreateBattleReply,
};

inline constexpr char kCrashBeforeCreateBattleReplyName[] = "crash_before_create_battle_reply";

// 故障点退出进程用的退出码。演练按进程已退出判定,不看退出码;取一个不和常见退出码(0、1、abort 的 3)重的值,事后从退出码也认得出。
inline constexpr int kExitCode = 86;

inline const char *Name(FaultPoint point)
{
	switch (point)
	{
	case FaultPoint::kCrashBeforeCreateBattleReply:
		return kCrashBeforeCreateBattleReplyName;
	case FaultPoint::kNone:
		break;
	}
	return "none";
}

enum class Verdict
{
	kNotRequested,  // 没点名
	kArmed,         // 已开启
	kRefusedInProd, // 点了名,但运行模式不是 dev / test:不开
	kUnknownName,   // dev / test 下点了一个认不出的名字:不开
};

struct Resolution
{
	FaultPoint point = FaultPoint::kNone;
	Verdict verdict = Verdict::kNotRequested;
};

// 先判运行模式、再认名字:生产模式下点了什么都回 kRefusedInProd。
inline Resolution Resolve(std::string_view raw, token_security::RunMode mode)
{
	const std::string name = token_security::TrimAscii(raw);
	if (name.empty())
	{
		return {};
	}
	if (!token_security::IsNonProdMode(mode))
	{
		return {FaultPoint::kNone, Verdict::kRefusedInProd};
	}
	if (name == kCrashBeforeCreateBattleReplyName)
	{
		return {FaultPoint::kCrashBeforeCreateBattleReply, Verdict::kArmed};
	}
	return {FaultPoint::kNone, Verdict::kUnknownName};
}

// 开启成功时往 stderr 直写一行(stderr 不缓冲),演练脚本据此确认故障点已开:控制台日志重定向到文件时整块缓冲,
// 什么时候落盘说不准。这一行是演练脚本认的原文,改了要同步。
inline void AnnounceArmed(FaultPoint point)
{
	std::fprintf(stderr, "[FaultPoint] armed: %s -- this process exits on purpose when the point is reached (fault drill only)\n",
	             Name(point));
	std::fflush(stderr);
}

// 故障点触发:往 stderr 写一行后立即退出进程,不跑析构、不刷日志缓冲(就是要像崩溃)。
// 不用 abort():Windows Debug 构建会弹断言框等人点,进程不退(与 config.cpp 的 RejectStartup 同一理由)。
// 这一行是演练脚本认的原文(tools/scripts/lib/fault_drill_common.ps1),改了要同步;行里不能出现判红关键字(FATAL、Check failed 等)。
[[noreturn]] inline void ExitProcessNow(FaultPoint point, uint64_t battleId)
{
	std::fprintf(stderr, "[FaultPoint] %s fired: battle_id=%llu; exiting the process now to simulate a crash\n", Name(point),
	             static_cast<unsigned long long>(battleId));
	std::fflush(stderr);
	std::_Exit(kExitCode);
}

} // namespace battle_fault_point
