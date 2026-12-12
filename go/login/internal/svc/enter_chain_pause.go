package svc

import (
	"context"
	"time"

	"github.com/panjf2000/ants/v2"
	"github.com/zeromicro/go-zero/core/logx"
)

// maxPausedEnterChains 是本进程同时停着等待的入场链上限,超出的不等,照旧立刻失败。
//
// 停着的链不占入场链池的名额(PauseEnterChain),上限管的是另外两样:
//   - 内存:每条链占着 goroutine、玩家锁心跳与会话数据,按 50 KB 估,1200 条约 60 MB(Pod 上限 512 Mi);
//   - 重试压给下游的请求量:每条平均 1.5 秒一次,合计约每秒 800 次(等清理的每次是会话记录一读一写),低于开新区时单个 login
//     每秒 2,500 条入场链的设计峰值。
//
// 1200 按「一台 scene 崩溃,它上面的人一起回来」定:每台 scene 设计 2,250 人(docs/design/capacity-model-hok-scale.md
// 的 c_scene),本 zone 两个 login 副本各分到约 1,125 条。名额按副本算,加副本就加名额。
const maxPausedEnterChains = 1200

// newEnterChainPool 建入场链池。非阻塞:池满时 Submit 立即返回失败,不让调用方卡住。
// 不能加 ants.WithPreAlloc:预分配的池改不了容量(Tune 不报错、直接忽略),PauseEnterChain 让出名额靠的就是改容量。
func newEnterChainPool(size int) (*ants.Pool, error) {
	return ants.NewPool(size,
		ants.WithNonblocking(true),
		ants.WithPanicHandler(func(p any) {
			logx.Errorf("enter chain pool task panic: %v", p)
		}),
	)
}

// PauseEnterChain 让一条在跑的入场链停下来等 pause 这么久,再重做刚才那一步。两处用它:提交会话时等上一条会话清理完
// (commitEnterGameSession),进场时等 scene_manager 放行(enterSceneAfterRechecks)。
//
// 返回 true = 等完了,可以重做。返回 false = 不要再等,调用方按手上那次拒绝收尾,原因有三种:链被取消(心跳丢锁、链预算到期);
// login 在停机(停机只给在跑的链 EnterGameShutdownDrain 这么久,坐等会被强退砍断,玩家连失败提示都收不到);
// 同时停着的链已满(maxPausedEnterChains)。
//
// 停着的链把池的名额让出来:容量临时加一,等完减回去。所以再多的人一起等,也不会把别的玩家挡在池外。
// 等完直接往下跑,不用重新排队要名额;在跑的链因此会短暂多于 EnterChainPool.Size,多出来的不超过 maxPausedEnterChains。
func (s *ServiceContext) PauseEnterChain(ctx context.Context, pause time.Duration) bool {
	if !s.addPausedEnterChains(1) {
		return false
	}
	defer s.addPausedEnterChains(-1)
	select {
	case <-ctx.Done():
		return false
	case <-s.enterChainStopSignal():
		return false
	case <-time.After(pause):
		return true
	}
}

// addPausedEnterChains 改停着的链数,并让池的容量始终等于 EnterChainPool.Size + 停着的链数。会超过上限时什么都不改,返回 false。
func (s *ServiceContext) addPausedEnterChains(delta int) bool {
	s.pausedEnterChainsMu.Lock()
	defer s.pausedEnterChainsMu.Unlock()
	if s.pausedEnterChains+delta > maxPausedEnterChains {
		return false
	}
	s.pausedEnterChains += delta
	if s.EnterChainPool != nil { // 不经池直接跑链的单测不设池
		s.EnterChainPool.Tune(s.EnterChainPool.Cap() + delta)
	}
	return true
}

func (s *ServiceContext) pausedEnterChainCount() int {
	s.pausedEnterChainsMu.Lock()
	defer s.pausedEnterChainsMu.Unlock()
	return s.pausedEnterChains
}

// enterChainStopSignal 是停机信号,CloseSource 关闭它。用到时才建,不经 NewServiceContext 建出来的实例也能用。
func (s *ServiceContext) enterChainStopSignal() chan struct{} {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.enterChainStop == nil {
		s.enterChainStop = make(chan struct{})
	}
	return s.enterChainStop
}
