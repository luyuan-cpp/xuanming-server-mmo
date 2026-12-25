package grpcclient

// 经 etcd 发现服务地址。不用 go-zero 自带的(core/discov),它有三处不合用,又都没有配置项可改:
//
//   - 它的 etcd 客户端没有 keepalive,重连间隔会涨到 120 秒:etcd 停几分钟再回来,名单还要再等两分钟多才恢复。
//   - 它登记的地址只有 10 秒租约。etcd 一停,全部服务的地址就跟着过期;etcd 回来之后登记方也要等同样久才重新登记。
//     (登记方改由 shared/noderegistry 写,见它的包注释「服务地址」。)
//   - 名单变空时它断开全部连接。etcd 出故障,会把还活着的服务之间的调用一起打断。
//
// 这里读同一批 key(<服务名>/<实例> = "ip:port")。读不到、或者读到空名单时,已有的连接照用。

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/resolver"

	"shared/etcdwatch"
	"shared/safego"
)

const (
	etcdScheme = "etcd"
	// loadTimeout 是读一次全量名单的时限。
	loadTimeout = 5 * time.Second
	// retryDelay 是名单断了之后多久重读。
	retryDelay = 2 * time.Second
	// maxInstances 是一个客户端最多连的实例数,与 go-zero 自带发现的取值相同:连接总数不随「客户端数 × 实例数」涨。
	maxInstances = 32
)

var (
	etcdClientsMu sync.Mutex
	etcdClients   = map[string]etcdReader{}

	instanceSeed = maphash.MakeSeed()
)

// sharedEtcd 让同一组 etcd 地址在进程里共用一个客户端。用到进程退出,不关。
func sharedEtcd(hosts []string) (etcdReader, error) {
	cluster := strings.Join(slices.Sorted(slices.Values(hosts)), ",")
	etcdClientsMu.Lock()
	defer etcdClientsMu.Unlock()
	if client, ok := etcdClients[cluster]; ok {
		return client, nil
	}
	client, err := clientv3.New(etcdwatch.WithFailover(clientv3.Config{Endpoints: hosts, DialTimeout: loadTimeout}))
	if err != nil {
		return nil, err
	}
	etcdClients[cluster] = client
	return client, nil
}

// etcdReader 是发现用到的那部分 *clientv3.Client。
type etcdReader interface {
	Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error)
	clientv3.Watcher
}

type etcdBuilder struct {
	etcd etcdReader
	key  string
}

func (etcdBuilder) Scheme() string { return etcdScheme }

// Build 不能阻塞(grpc 的约定),读 etcd 放在后台。
func (b etcdBuilder) Build(_ resolver.Target, cc resolver.ClientConn, _ resolver.BuildOptions) (resolver.Resolver, error) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &etcdResolver{etcd: b.etcd, prefix: b.key + "/", cc: cc, cancel: cancel}
	safego.Go("grpcclient.resolve", func() { r.run(ctx) })
	return r, nil
}

// etcdResolver 把 etcd 里一个服务的实例名单交给一条 grpc 连接。除 cancel 外只在 run 的 goroutine 里用。
type etcdResolver struct {
	etcd   etcdReader
	prefix string
	cc     resolver.ClientConn
	cancel context.CancelFunc

	published []string // 上一次交给 grpc 的名单
	failure   string   // 当前的失败原因,空 = 正常。同一个原因只记一行日志
}

// ResolveNow 不用做什么:名单一变 watch 就会推过来。
func (r *etcdResolver) ResolveNow(resolver.ResolveNowOptions) {}

func (r *etcdResolver) Close() { r.cancel() }

func (r *etcdResolver) run(ctx context.Context) {
	for ctx.Err() == nil {
		safego.Run("grpcclient.resolve", func() { r.follow(ctx) })
		select {
		case <-ctx.Done():
		case <-time.After(retryDelay):
		}
	}
}

// follow 读一次全量,再跟着 watch 更新,直到 watch 断开、出错,或者到点该重新对账(etcdwatch.ResyncInterval)。
func (r *etcdResolver) follow(ctx context.Context) {
	loadCtx, cancel := context.WithTimeout(ctx, loadTimeout)
	snapshot, err := r.etcd.Get(loadCtx, r.prefix, clientv3.WithPrefix())
	cancel()
	if err != nil {
		r.fail(ctx, fmt.Errorf("read the instance list from etcd: %w", err))
		return
	}
	instances := make(map[string]string, len(snapshot.Kvs))
	for _, kv := range snapshot.Kvs {
		instances[string(kv.Key)] = string(kv.Value)
	}
	r.publish(ctx, instances)

	changes, resync, stop := etcdwatch.Open(ctx, r.etcd, etcdwatch.ResyncInterval, r.prefix,
		clientv3.WithPrefix(), clientv3.WithRev(snapshot.Header.Revision+1))
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-resync:
			return
		case change, ok := <-changes:
			if !ok {
				return
			}
			if err := change.Err(); err != nil {
				r.fail(ctx, fmt.Errorf("watch the instance list in etcd: %w", err))
				return
			}
			for _, event := range change.Events {
				if event.Type == clientv3.EventTypeDelete {
					delete(instances, string(event.Kv.Key))
				} else {
					instances[string(event.Kv.Key)] = string(event.Kv.Value)
				}
			}
			r.publish(ctx, instances)
		}
	}
}

// publish 把名单交给 grpc。空名单不交:交了 grpc 会断开全部连接。
func (r *etcdResolver) publish(ctx context.Context, instances map[string]string) {
	addresses := pickInstances(slices.Collect(maps.Values(instances)))
	if len(addresses) == 0 {
		r.fail(ctx, errors.New("no instance is registered in etcd"))
		return
	}
	if r.failure == "" && slices.Equal(addresses, r.published) {
		return
	}
	var state resolver.State
	for _, address := range addresses {
		state.Addresses = append(state.Addresses, resolver.Address{Addr: address})
	}
	if err := r.cc.UpdateState(state); err != nil {
		r.fail(ctx, fmt.Errorf("apply the instance list: %w", err))
		return
	}
	r.published, r.failure = addresses, ""
	logx.Infof("[grpcclient] %s resolves to %v", r.prefix, addresses)
}

// fail 只报告拿不到名单:已有的连接照用;一条连接都没有时,调用当场失败,不会等到超时。
func (r *etcdResolver) fail(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	if reason := err.Error(); reason != r.failure {
		r.failure = reason
		logx.Errorf("[grpcclient] %s is unresolved, existing connections stay in use: %v", r.prefix, err)
	}
	r.cc.ReportError(fmt.Errorf("resolve %s: %w", r.prefix, err))
}

// pickInstances 排序并去重(进程崩溃后原地重启,旧登记过期之前同一个地址有两条)。实例多于 maxInstances 时,
// 每个进程按自己的哈希种子取固定的一批:各进程取的不同,负载是散开的;名单变动时已取中的基本不变,不用整批换连接。
func pickInstances(addresses []string) []string {
	slices.Sort(addresses)
	addresses = slices.Compact(addresses)
	if len(addresses) <= maxInstances {
		return addresses
	}
	slices.SortFunc(addresses, func(a, b string) int {
		return cmp.Compare(maphash.String(instanceSeed, a), maphash.String(instanceSeed, b))
	})
	addresses = addresses[:maxInstances]
	slices.Sort(addresses)
	return addresses
}
