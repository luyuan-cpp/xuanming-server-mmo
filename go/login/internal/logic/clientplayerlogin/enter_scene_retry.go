package clientplayerloginlogic

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"login/internal/logic/pkg/sessionfence"
	smpb "proto/scene_manager"

	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/zrpc"
)

// scene_manager 约定为「可重试的瞬时拒绝,不是故障」的四个 EnterScene 拒绝码:状态过一会儿自己会变,上游用同一个请求重发即可。
// 数值手抄自 go/scene_manager/internal/constants/errors.go(同名,前缀 Err 换成 smErr)。那是 scene_manager 自己的 error_code 轴,
// 不是 tip 轴,两个 Go 模块之间没有共享的定义;号不复用,enter_scene_retry_test.go 读那份源文件逐个核对。
const (
	smErrEnterSceneInProgress uint32 = 15 // 同一 request_id 的上一次执行还没结束
	smErrSceneReentryBarrier  uint32 = 17 // 持有者刚被判死或被同号新进程顶替,再入屏障还没过
	smErrHandoffPending       uint32 = 18 // 源 scene 还没为当前代次写出落盘标记
	smErrOwnerEpochConflict   uint32 = 19 // 并发的落点抢先改了归属,本次没有推路由
)

// isTransientEnterSceneRejection 判断 scene_manager 的这次拒绝是不是上面四种可重试的瞬时拒绝。
func isTransientEnterSceneRejection(code uint32) bool {
	switch code {
	case smErrEnterSceneInProgress, smErrSceneReentryBarrier, smErrHandoffPending, smErrOwnerEpochConflict:
		return true
	}
	return false
}

// 撞上瞬时拒绝之后等多久。都是变量:测试换成毫秒级的。
//   - enterSceneRetryBudget:从第一次发 EnterScene 起算,到点就不再重发,按最后一次拒绝收尾(客户端照旧收 3023)。
//     25 秒盖住缺省的再入屏障 20 秒(C++ 排空预算 15 秒 + 时钟余量 5 秒),再留出屏障到点后两次 etcd 复核与重发的余量。
//     上限由客户端定:它等进场通知 60 秒(GameClient.SceneEntryTimeoutSec)。链的前段(提交会话,含清理等待 5 秒)、
//     这 25 秒、再加最后一次 RPC(SceneManagerRpc.Timeout 13.5 秒)合计仍在 60 秒以内。
//     scene_manager 把屏障配得比 25 秒还长时,超出的那段照旧落到 3023。
//   - 第一次等 200 毫秒,逐次加倍,封顶 2 秒。15 / 18 / 19 通常一秒内就过去;17 要等到屏障结束,
//     之后每 2 秒重发一次,屏障结束后最多再晚 2 秒进场,每条在等的链对 scene_manager 每秒最多半次请求。
var (
	enterSceneRetryBudget    = 25 * time.Second
	enterSceneRetryFirstWait = 200 * time.Millisecond
	enterSceneRetryMaxWait   = 2 * time.Second
)

// maxEnterSceneRetryWaiters 是本进程同时在等 scene_manager 重发的入场链上限,超出的不等,照旧立刻失败。
//
// 理由同 maxSessionCleanupWaiters:在等的链占着入场链池的 worker(缺省 512)。一台 scene 崩溃之后,它上面几千名玩家重登时
// 都会撞上同一道 20 秒的屏障,不设上限会把池占满,别的玩家进不来。两种等待各自计数,最坏合计占缺省池的四分之一。
const maxEnterSceneRetryWaiters = 64

// enterSceneRetryWaiters 是此刻正在等 scene_manager 重发的入场链数。
var enterSceneRetryWaiters atomic.Int32

// enterSceneRetryWait 是第 resend 次重发(从 0 起)之前要等的时长。
func enterSceneRetryWait(resend int) time.Duration {
	wait := enterSceneRetryFirstWait
	for i := 0; i < resend && wait < enterSceneRetryMaxWait; i++ {
		wait *= 2
	}
	return min(wait, enterSceneRetryMaxWait)
}

// enterSceneAfterRechecks 先复查会话栅栏与账号目录,再调 SceneManager.EnterScene。scene_manager 回可重试的瞬时拒绝
// (isTransientEnterSceneRejection)时,限时等待后从复查开始,把同一个请求再发一次。
//
// 为什么在这里等:以前这四个码与别的拒绝一样立刻推 3023,客户端退回选角,玩家要再点一次,屏障没过还会再被打回来
// (2026-12-09 事故:整服重启后进场景要点好几次)。scene_manager 自己的约定就是「上游退避重试」,
// 放在服务端等,客户端与协议都不用改;与提交会话时等 player_locator 清理(commitEnterGameSession)是同一个做法。
//
// 为什么重发是安全的:请求原样不变,request_id 也不变。scene_manager 只缓存成功应答,成功之后再收到同一个请求就原样重放;
// 拒绝时它释放去重占位,重发就是一次新的执行,从读 location 开始重新判定。每次发之前都先复查:等待期间连接断开、
// 离开了游戏或角色被冻结,就不再发,与第一次发之前的复查是同一套。
//
// 返回 error:复查没过(已按原样补偿),或 RPC 本身失败。返回应答:成功;不可重试的拒绝;或者还是瞬时拒绝但不再等了
// (预算用完、同时在等的链已满、链被取消),这时是最后一次的拒绝,由调用方照旧按失败收尾。
func (l *EnterGameLogic) enterSceneAfterRechecks(ctx context.Context, state enterGameSessionState,
	req *smpb.EnterSceneRequest, timeout time.Duration) (*smpb.EnterSceneResponse, error) {
	deadline := time.Now().Add(enterSceneRetryBudget)
	for resend := 0; ; resend++ {
		// 进场前复查栅栏:绑定之后连接断开了(Disconnect 已读到绑定的玩家、自己挂了断线租约),或离开了游戏
		// (LeaveGame 已删会话),就不再进场,免得在 DISCONNECTING / 已离线之后又写入位置与实例人数。
		outcome, fenceErr := sessionfence.Recheck(ctx, l.svcCtx.LoginRedis, state.fenceKey, state.fenceGen)
		if fenceErr != nil {
			return nil, fmt.Errorf("session fence recheck before EnterScene for player %d: %w", state.playerID, fenceErr)
		}
		if outcome != sessionfence.OutcomeOK {
			return nil, fmt.Errorf("session fence %s before EnterScene for player %d session %d; not entering scene",
				outcome, state.playerID, state.sessionID)
		}
		if err := l.recheckAccountRoleEntry(ctx, state); err != nil {
			l.compensateFenceBind(ctx, state, false)
			return nil, err
		}
		// Stage observation: SceneManager.EnterScene RPC, one observation per send (waits between sends are not in it).
		// This is the prime suspect under load — it routes through SceneManager → Scene AssignScene + Kafka.
		// If err25 root cause is "async chain stalls", this histogram is where the long tail will appear.
		enterSceneTimer := observeStage(applyEnterSceneSeconds)
		resp, err := l.svcCtx.SceneManagerClient.EnterScene(ctx, req, zrpc.WithCallTimeout(timeout))
		enterSceneTimer()
		if err != nil {
			logx.Errorf("SceneManager.EnterScene failed for player %d: %v", state.playerID, err)
			return nil, err
		}
		if !isTransientEnterSceneRejection(resp.ErrorCode) {
			if resend > 0 {
				logx.Infof("[enter-scene] EnterScene settled after resends: player=%d code=%d resends=%d",
					state.playerID, resp.ErrorCode, resend)
			}
			return resp, nil
		}
		wait := enterSceneRetryWait(resend)
		if time.Until(deadline) < wait {
			logx.Infof("[enter-scene] resend budget used up; reporting the last transient rejection: player=%d code=%d resends=%d budget=%v",
				state.playerID, resp.ErrorCode, resend, enterSceneRetryBudget)
			return resp, nil
		}
		if resend == 0 {
			logx.Infof("[enter-scene] scene_manager asked for a later resend of EnterScene; waiting: player=%d code=%d msg=%s budget=%v",
				state.playerID, resp.ErrorCode, resp.ErrorMessage, enterSceneRetryBudget)
		}
		if !waitWithinLimit(ctx, &enterSceneRetryWaiters, maxEnterSceneRetryWaiters, wait) {
			logx.Infof("[enter-scene] not waiting to resend EnterScene (chain canceled or too many chains waiting): player=%d code=%d resends=%d",
				state.playerID, resp.ErrorCode, resend)
			return resp, nil
		}
	}
}
