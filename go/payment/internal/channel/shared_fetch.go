package channel

import (
	"context"
	"errors"
	"sync"
	"time"

	"shared/safego"
)

// sharedFetchTimeout 是一次抓取的总时限,与等的人还剩多久无关。
const sharedFetchTimeout = 10 * time.Second

// errSharedFetchAborted 是抓取没跑完(panic)时等的人拿到的错误;panic 本身由 safego 记日志与指标。
var errSharedFetchAborted = errors.New("payment channel: shared fetch aborted")

// sharedFetch 合并同一时刻的抓取(访问令牌、公钥集):只发一次,在自己的协程里跑到底,等的人各按自己的 ctx 放弃。零值可用。
//
// 不让第一个请求自己去抓(2026-12-25 之前是这样):同步抓会把它拖到抓取的时限,商城、渠道回调那头早已超时;
// 改成跟着它的 ctx 取消也不行,抓到一半被掐断,后面每个请求都要从头再来一次。
type sharedFetch[T any] struct {
	mu       sync.Mutex
	inflight *fetchResult[T]
}

type fetchResult[T any] struct {
	done  chan struct{}
	value T
	err   error
}

// get 先看缓存,没命中就等正在跑的那次抓取,没有在跑的就发起一次。
// cached 在本结构的锁里调,只读内存;fetch 抓到之后自己写好缓存再返回 —— 写缓存在让出位置之前,所以不会刚抓完又抓一次。
func (s *sharedFetch[T]) get(ctx context.Context, cached func() (T, bool), fetch func(context.Context) (T, error)) (T, error) {
	s.mu.Lock()
	if value, ok := cached(); ok {
		s.mu.Unlock()
		return value, nil
	}
	running := s.inflight
	if running == nil {
		running = &fetchResult[T]{done: make(chan struct{}), err: errSharedFetchAborted}
		s.inflight = running
		safego.Go("payment.shared_fetch", func() {
			defer func() { // 抓取 panic 也要让出位置、叫醒等的人
				s.mu.Lock()
				s.inflight = nil
				s.mu.Unlock()
				close(running.done)
			}()
			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedFetchTimeout)
			defer cancel()
			running.value, running.err = fetch(fetchCtx)
		})
	}
	s.mu.Unlock()
	select {
	case <-running.done:
		return running.value, running.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// accessTokenCache 是渠道接口访问令牌的缓存:到期前 5 分钟换新,并发的换新合并成一次。now 与 source 必填。
type accessTokenCache struct {
	now    func() time.Time
	source func(context.Context) (token string, expiry time.Time, err error) // 向渠道换一个新令牌,缓存由本类型写

	fetches sharedFetch[string]
	mu      sync.Mutex
	token   string
	expiry  time.Time
}

func (c *accessTokenCache) get(ctx context.Context) (string, error) {
	return c.fetches.get(ctx, func() (string, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.token, c.token != "" && c.now().Before(c.expiry.Add(-5*time.Minute))
	}, func(ctx context.Context) (string, error) {
		token, expiry, err := c.source(ctx)
		if err != nil {
			return "", err
		}
		c.mu.Lock()
		c.token, c.expiry = token, expiry
		c.mu.Unlock()
		return token, nil
	})
}

// invalidate:渠道说这个令牌失效了,清掉它,下一次 get 换新。缓存里已经是别的令牌时不动。
func (c *accessTokenCache) invalidate(rejected string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == rejected {
		c.token = ""
	}
}
