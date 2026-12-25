package clientplayerloginlogic

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"login/internal/logic/pkg/sessionfence"
	smpb "proto/scene_manager"

	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/zrpc"
	"google.golang.org/grpc"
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

// 进场链撞上「过一会儿自己就好」的拒绝时等多久再试。两处共用:提交会话时等上一条会话清理完(commitEnterGameSession),
// 进场时等 scene_manager 放行(enterSceneAfterRechecks)。都是变量:测试换成毫秒级的。
//   - enterGameWaitBudget:从开始提交会话起算(applyLoadedPlayerSession),到点就不再试,按最后一次拒绝收尾(客户端照旧收 3023)。
//     两处合用一份,因为等的常常是同一道再入屏障:场景服被强杀之后,屏障过了才删得掉位置记录、清理才做得完;
//     而位置记录删掉之后,进场那一步就没有旧持有者要等了。各给一份的话,最坏会超过客户端的等待。
//     25 秒盖住缺省的屏障 20 秒(C++ 排空预算 15 秒 + 时钟余量 5 秒),再留出屏障到点后清理那一侧重试(至多晚 2 秒)
//     与本链下一次重试(至多晚 2 秒)的时间。
//     上限由客户端定:它等进场通知 60 秒(GameClient.SceneEntryTimeoutSec),这 25 秒加最后一次 RPC
//     (SceneManagerRpc.Timeout 13.5 秒)仍在 60 秒以内。这几个数的大小关系由 enter_scene_retry_test.go 钉住。
//     比 25 秒还长的照旧落到 3023:scene_manager 把屏障配得更长,持有节点的存盘卡住,或节点崩溃而它的 etcd 租约
//     (NodeTTLSeconds,60 秒)还没到期 —— 那段时间 scene_manager 不能认定节点已死。
//   - 第一次等 200 毫秒,逐次加倍,封顶 2 秒,每次再随机缩短(enterGameRetryWait)。平常的清理、15 / 19 与正常交接的 18
//     一两秒内就过去;屏障要等到它结束。
var (
	enterGameWaitBudget = 25 * time.Second
	enterGameFirstWait  = 200 * time.Millisecond
	enterGameMaxWait    = 2 * time.Second
)

// enterGameRetryWait 是第 round 次重试(从 0 起)之前要等的时长:逐次加倍、封顶,再在 [一半, 全部] 里随机取。
// 随机是为了错开:一台 scene 崩溃后它上面的人一起回来,撞上的是同一道屏障,不错开就会踩着同一个节拍成批重试。
func enterGameRetryWait(round int) time.Duration {
	wait := enterGameFirstWait
	for i := 0; i < round && wait < enterGameMaxWait; i++ {
		wait *= 2
	}
	wait = min(wait, enterGameMaxWait)
	return wait/2 + rand.N(wait/2+1)
}

// waitForRetry 等到第 round 次重试(从 0 起)该发的时候。返回 false = 不要再试,按手上这次拒绝收尾:waitUntil 之前等不完
// 这一次,或者 svc.PauseEnterChain 说不要再等(链被取消、login 在停机、同时在等的链已满)。
func (l *EnterGameLogic) waitForRetry(ctx context.Context, round int, waitUntil time.Time) bool {
	wait := enterGameRetryWait(round)
	return time.Until(waitUntil) >= wait && l.svcCtx.PauseEnterChain(ctx, wait)
}

// recheckSessionFence 复查本连接的栅栏:连接已断开,或受理之后离开过游戏,就返回 error,链到此为止。
// nextStep 是接下来本要做的那一步,只进错误文案。
func (l *EnterGameLogic) recheckSessionFence(ctx context.Context, state enterGameSessionState, nextStep string) error {
	outcome, err := sessionfence.Recheck(ctx, l.svcCtx.LoginRedis, state.fenceKey, state.fenceGen)
	if err != nil {
		return fmt.Errorf("session fence recheck before %s for player %d: %w", nextStep, state.playerID, err)
	}
	if outcome != sessionfence.OutcomeOK {
		return fmt.Errorf("session fence %s before %s for player %d session %d; the enter chain stops here",
			outcome, nextStep, state.playerID, state.sessionID)
	}
	return nil
}

// enterSceneAfterRechecks 先复查会话栅栏与账号目录,再调 SceneManager.EnterScene。scene_manager 回可重试的瞬时拒绝
// (isTransientEnterSceneRejection)时,限时等待后从复查开始,把同一个请求再发一次。
//
// 为什么在这里等:以前这四个码与别的拒绝一样立刻推 3023,客户端退回选角,玩家要再点一次,屏障没过还会再被打回来
// (2026-12-09 事故:整服重启后进场景要点好几次)。scene_manager 自己的约定就是「上游退避重试」,
// 放在服务端等,客户端与协议都不用改;与提交会话时等 player_locator 清理(commitEnterGameSession)是同一个做法,
// waitUntil 也是同一个。
//
// 为什么重发是安全的:请求原样不变,request_id 也不变。scene_manager 只缓存成功应答,成功之后再收到同一个请求就原样重放;
// 拒绝时它释放去重占位,重发就是一次新的执行,从读 location 开始重新判定。每次发之前都先复查:等待期间连接断开、
// 离开了游戏或角色被冻结,就不再发,与第一次发之前的复查是同一套。
//
// 返回 error:复查没过(已按原样补偿),或 RPC 本身失败。返回应答:成功;不可重试的拒绝;或者还是瞬时拒绝但不再等了
// (waitForRetry),这时是最后一次的拒绝,由调用方照旧按失败收尾。
func (l *EnterGameLogic) enterSceneAfterRechecks(ctx context.Context, state enterGameSessionState,
	req *smpb.EnterSceneRequest, timeout time.Duration, waitUntil time.Time) (*smpb.EnterSceneResponse, error) {
	for resend := 0; ; resend++ {
		// 进场前复查栅栏:绑定之后连接断开了(Disconnect 已读到绑定的玩家、自己挂了断线租约),或离开了游戏
		// (LeaveGame 已删会话),就不再进场,免得在 DISCONNECTING / 已离线之后又写入位置与实例人数。
		if err := l.recheckSessionFence(ctx, state, "EnterScene"); err != nil {
			return nil, err
		}
		if err := l.recheckAccountRoleEntry(ctx, state); err != nil {
			l.compensateFenceBind(ctx, state, false)
			return nil, err
		}
		// Stage observation: SceneManager.EnterScene RPC, one observation per send (waits between sends are not in it).
		// This is the prime suspect under load — it routes through SceneManager → Scene AssignScene + Kafka.
		// If err25 root cause is "async chain stalls", this histogram is where the long tail will appear.
		// WaitForReady:scene_manager 正在重启、一条能用的连接都没有时,等它回来再发(至多 timeout),理由同
		// commitEnterGameSession 的 GetSession。发出去之后断线照旧报错:那时它可能已经执行了一半。
		enterSceneTimer := observeStage(applyEnterSceneSeconds)
		resp, err := l.svcCtx.SceneManagerClient.EnterScene(ctx, req, zrpc.WithCallTimeout(timeout), grpc.WaitForReady(true))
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
		if resend == 0 {
			logx.Infof("[enter-scene] scene_manager asked for a later resend of EnterScene; waiting: player=%d code=%d msg=%s budget=%v",
				state.playerID, resp.ErrorCode, resp.ErrorMessage, time.Until(waitUntil).Round(time.Millisecond))
		}
		if !l.waitForRetry(ctx, resend, waitUntil) {
			logx.Infof("[enter-scene] not resending EnterScene any more (wait budget used up, chain canceled, login stopping, or too many chains waiting): player=%d code=%d resends=%d",
				state.playerID, resp.ErrorCode, resend)
			return resp, nil
		}
	}
}
