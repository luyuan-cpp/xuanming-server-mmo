package logic

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// deadHolderReleaseCommitMarginMs 是判死释放第 3 步在截止时刻之前发出的 COMMIT、截止之后才在 go/db 落地的余量。
// go/db 的事务受请求 ctx 的截止时刻约束(shardTx / ExecContext),截止之后只剩已经发出的 COMMIT 还会落地。
const deadHolderReleaseCommitMarginMs = 2000

// 节点身份恢复之后的补存尾段(docs/design/player-save-direct-commit.md §9 第 13 条)的跨配置契约。
//
// 判死释放第 2 步向 etcd 复核持有实例不在册,第 3 步(ReleaseDeadPlayerStoreHolderIfUnchanged)用 LeaveScene 的请求 ctx,
// 最晚在本服务 zrpc Timeout 到期时发出。持有节点在第 2 步之后才重新注册、身份确认又不早于重新注册,所以从持有节点看到身份确认算起,
// 在途的释放过了 Timeout + 余量要么已经落地,要么作废。C++ player_lifecycle.cpp 的恢复尾段最后一轮(没有改动也强制写一笔,
// 核对写权还在)必须在那之后才开始:(kIdentityRecoveryTailSec − kIdentityAtRiskSaveIntervalSec) × 1000 ≥ Timeout + 余量。
// 调大 Timeout 而没同步 C++ 常量,恢复前在途的释放就可能落在最后一轮核对之后,玩家在已被围住的实体上一直玩到下一轮定时存盘。
// 第 3 步改成不带请求 ctx(例如 context.Background())也会让这条契约失效,见 dead_holder_release.go 文件头。
// 找不到 C++ 源码(只拷了 go/ 的构建环境)时跳过。
func TestIdentityRecoveryTailCoversInFlightDeadHolderRelease(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(crossLangRepoRoot,
		filepath.FromSlash("cpp/libs/services/scene/player/system/player_lifecycle.cpp")))
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("找不到 C++ 源码(只拷了 go/ 的构建环境),跳过跨配置检查")
	}
	require.NoError(t, err)
	// 连类型一起钉住:改成别的写法会按设计报"找不到",不会拿错的数去比而误绿。
	tailSeconds := firstIntSubmatchForTest(t, `constexpr uint64_t kIdentityRecoveryTailSec = (\d+);`, string(src),
		"player_lifecycle.cpp 里以 constexpr uint64_t 声明的 kIdentityRecoveryTailSec")
	cadenceSeconds := firstIntSubmatchForTest(t, `constexpr uint64_t kIdentityAtRiskSaveIntervalSec = (\d+);`, string(src),
		"player_lifecycle.cpp 里以 constexpr uint64_t 声明的 kIdentityAtRiskSaveIntervalSec")

	etc, err := os.ReadFile(filepath.Join("..", "..", "etc", "scene_manager_service.yaml"))
	require.NoError(t, err)
	// Timeout 是文件顶层的键(行首无缩进);写成别的形式就让用例失败,不退回 go-zero 的缺省值去比。
	timeoutMs := firstIntSubmatchForTest(t, `(?m)^Timeout:\s*(\d+)\s*(?:#.*)?$`, string(etc),
		"scene_manager_service.yaml 顶层的 Timeout(裸十进制毫秒)")

	require.Positive(t, timeoutMs, "Timeout <= 0 时 go-zero 不装超时拦截器,在途的释放没有上界")
	require.Positive(t, cadenceSeconds)
	require.Greaterf(t, tailSeconds, cadenceSeconds, "恢复尾段 %ds 不长于补存间隔 %ds:没有最后一轮之前的那一段", tailSeconds, cadenceSeconds)
	need := timeoutMs + deadHolderReleaseCommitMarginMs
	require.GreaterOrEqualf(t, (tailSeconds-cadenceSeconds)*1000, need,
		"C++ kIdentityRecoveryTailSec=%ds 减去补存间隔 %ds 小于 scene_manager Timeout(%dms)+ %dms = %dms:两边必须同步调整",
		tailSeconds, cadenceSeconds, timeoutMs, deadHolderReleaseCommitMarginMs, need)
}
