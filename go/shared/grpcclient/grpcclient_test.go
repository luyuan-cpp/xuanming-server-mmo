package grpcclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeromicro/go-zero/core/discov"
	"github.com/zeromicro/go-zero/zrpc"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/resolver"
)

// fakeEtcd 只实现发现用到的读与 watch,一次只服务一条 watch。
type fakeEtcd struct {
	clientv3.Watcher
	mu      sync.Mutex
	entries map[string]string
	readErr error
	changes chan clientv3.WatchResponse
}

func newFakeEtcd(entries map[string]string) *fakeEtcd {
	return &fakeEtcd{entries: entries, changes: make(chan clientv3.WatchResponse)}
}

func (f *fakeEtcd) Get(_ context.Context, prefix string, _ ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	snapshot := &clientv3.GetResponse{Header: &pb.ResponseHeader{Revision: 1}}
	for key, value := range f.entries {
		if strings.HasPrefix(key, prefix) {
			snapshot.Kvs = append(snapshot.Kvs, &mvccpb.KeyValue{Key: []byte(key), Value: []byte(value)})
		}
	}
	return snapshot, nil
}

func (f *fakeEtcd) Watch(context.Context, string, ...clientv3.OpOption) clientv3.WatchChan {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.changes
}

// put 登记一个实例,value 为空就是删除。返回时这次变动已经处理完:通道没有缓冲,第二条空应答收走说明第一条已经处理完。
func (f *fakeEtcd) put(key, value string) {
	event := &clientv3.Event{Type: clientv3.EventTypePut, Kv: &mvccpb.KeyValue{Key: []byte(key), Value: []byte(value)}}
	if value == "" {
		event.Type = clientv3.EventTypeDelete
	}
	f.mu.Lock()
	changes := f.changes
	f.mu.Unlock()
	changes <- clientv3.WatchResponse{Events: []*clientv3.Event{event}}
	changes <- clientv3.WatchResponse{}
}

// outage 让 watch 断开,之后的读都失败,直到 recover。
func (f *fakeEtcd) outage() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readErr = errors.New("etcd is down")
	close(f.changes)
	f.changes = make(chan clientv3.WatchResponse)
}

func (f *fakeEtcd) recover(entries map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readErr, f.entries = nil, entries
}

// recordedConn 记下发现交给 grpc 的名单。
type recordedConn struct {
	resolver.ClientConn
	lists  [][]string
	errors int
}

func (c *recordedConn) UpdateState(state resolver.State) error {
	var list []string
	for _, address := range state.Addresses {
		list = append(list, address.Addr)
	}
	c.lists = append(c.lists, list)
	return nil
}

func (c *recordedConn) ReportError(error) { c.errors++ }

func startResolver(t *testing.T, etcd etcdReader) *recordedConn {
	t.Helper()
	conn := &recordedConn{}
	r, err := etcdBuilder{etcd: etcd, key: "demo.rpc"}.Build(resolver.Target{}, conn, resolver.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return conn
}

func (c *recordedConn) expect(t *testing.T, want ...string) {
	t.Helper()
	synctest.Wait()
	if len(c.lists) == 0 {
		t.Fatalf("还没交出名单,要 %v", want)
	}
	if got := c.lists[len(c.lists)-1]; !slices.Equal(got, want) {
		t.Fatalf("名单 = %v,要 %v", got, want)
	}
}

func TestInstanceListFollowsEtcd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		etcd := newFakeEtcd(map[string]string{"demo.rpc/1": "10.0.0.2:1", "demo.rpc/2": "10.0.0.1:1", "demo.rpc.z2/1": "10.0.0.9:1"})
		conn := startResolver(t, etcd)
		conn.expect(t, "10.0.0.1:1", "10.0.0.2:1")
		etcd.put("demo.rpc/3", "10.0.0.3:1")
		conn.expect(t, "10.0.0.1:1", "10.0.0.2:1", "10.0.0.3:1")
		etcd.put("demo.rpc/1", "")
		conn.expect(t, "10.0.0.1:1", "10.0.0.3:1")
		// 同一个地址又登记了一条(进程崩溃后原地重启):名单不变,不用再交一次。
		before := len(conn.lists)
		etcd.put("demo.rpc/4", "10.0.0.3:1")
		synctest.Wait()
		if len(conn.lists) != before {
			t.Fatalf("名单没变就不该再交: %v", conn.lists[before:])
		}
	})
}

// etcd 停了、或者登记全没了,都不能把已知的名单清空:那会断开还活着的服务之间的连接。
func TestEtcdTroubleKeepsTheKnownList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		etcd := newFakeEtcd(map[string]string{"demo.rpc/1": "10.0.0.1:1"})
		conn := startResolver(t, etcd)
		conn.expect(t, "10.0.0.1:1")

		etcd.outage()
		time.Sleep(10 * time.Minute)
		conn.expect(t, "10.0.0.1:1")
		if len(conn.lists) != 1 || conn.errors == 0 {
			t.Fatalf("etcd 停着时只能报错误: 名单 %v,错误 %d 次", conn.lists, conn.errors)
		}

		etcd.recover(nil)
		time.Sleep(2 * retryDelay)
		conn.expect(t, "10.0.0.1:1")

		etcd.put("demo.rpc/2", "10.0.0.2:1")
		conn.expect(t, "10.0.0.2:1")
	})
}

func TestPickInstances(t *testing.T) {
	if got := pickInstances([]string{"b:1", "a:1", "b:1"}); !slices.Equal(got, []string{"a:1", "b:1"}) {
		t.Fatalf("要排序去重: %v", got)
	}
	var all []string
	for i := range 3 * maxInstances {
		all = append(all, fmt.Sprintf("10.0.0.%d:1", i))
	}
	picked := pickInstances(slices.Clone(all))
	if len(picked) != maxInstances {
		t.Fatalf("最多取 %d 个: %d", maxInstances, len(picked))
	}
	// 少了一个取中的实例,只补一个,其余不变。
	left := slices.DeleteFunc(slices.Clone(all), func(address string) bool { return address == picked[0] })
	again := pickInstances(left)
	kept := 0
	for _, address := range again {
		if slices.Contains(picked, address) {
			kept++
		}
	}
	if len(again) != maxInstances || kept != maxInstances-1 {
		t.Fatalf("名单少一个实例要只换一条连接: 取 %d 个,留下 %d 个", len(again), kept)
	}
}

// 整条路走一遍:zrpc 配置 → etcd 发现 → 真实连接。登记全没了之后,连接还活着就要照常能调。
func TestNewClientKeepsCallingWhenRegistrationsVanish(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	healthpb.RegisterHealthServer(server, health.NewServer())
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	etcd := newFakeEtcd(map[string]string{"demo.rpc/1": listener.Addr().String()})
	etcdClientsMu.Lock()
	etcdClients["fake-etcd:2379"] = etcd
	etcdClientsMu.Unlock()
	client, err := NewClient(zrpc.RpcClientConf{Etcd: discov.EtcdConf{Hosts: []string{"fake-etcd:2379"}, Key: "demo.rpc"}, Timeout: 5000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Conn().Close() })
	check := func() error {
		_, err := healthpb.NewHealthClient(client.Conn()).Check(context.Background(), &healthpb.HealthCheckRequest{})
		return err
	}
	if err := check(); err != nil {
		t.Fatalf("登记着的实例要能调通: %v", err)
	}
	etcd.put("demo.rpc/1", "")
	if err := check(); err != nil {
		t.Fatalf("登记没了但实例还活着,调用不能断: %v", err)
	}
}
