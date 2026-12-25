// Package grpcclient 是 Go 服务建 gRPC 客户端连接的唯一入口(docs/design/infra-reconnect-overview.md §1.6)。
//
//   - NewClient / MustNewClient:按 zrpc 配置连,用法与 zrpc 的同名函数一样。
//   - NewConn:连一个已知 "ip:port" 的节点。
//
// 两者都带 grpckeepalive.DialOptions:半开连接 10 秒内断开,断开之后最多隔 5 秒重连一次。经 etcd 发现的,
// 发现也由本包做,不用 go-zero 自带的(理由见 discovery.go)。绕过这里直接建连,usage_guard_test.go 会报错。
package grpcclient

import (
	"fmt"

	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/zrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"shared/grpckeepalive"
	"shared/tracing"
)

// NewClient 按配置建一个 zrpc 客户端。options 排在本包的选项之后,同一项以调用方为准。
func NewClient(c zrpc.RpcClientConf, options ...zrpc.ClientOption) (zrpc.Client, error) {
	var base []zrpc.ClientOption
	for _, option := range grpckeepalive.DialOptions() {
		base = append(base, zrpc.WithDialOption(option))
	}
	if len(c.Endpoints) == 0 && c.Target == "" && c.Etcd.Validate() == nil {
		etcd, err := sharedEtcd(c.Etcd.Hosts)
		if err != nil {
			return nil, fmt.Errorf("create the etcd client to discover %s: %w", c.Etcd.Key, err)
		}
		c.Target = etcdScheme + ":///" + c.Etcd.Key
		base = append(base,
			zrpc.WithDialOption(grpc.WithResolvers(etcdBuilder{etcd: etcd, key: c.Etcd.Key})),
			// 缺省空闲 30 分钟就丢掉已知地址,下次调用再重新发现:那时 etcd 恰好停着就没有地址可用。
			zrpc.WithDialOption(grpc.WithIdleTimeout(0)))
	}
	return zrpc.NewClient(c, append(base, options...)...)
}

// MustNewClient 同 NewClient,失败时记日志并退出进程。
func MustNewClient(c zrpc.RpcClientConf, options ...zrpc.ClientOption) zrpc.Client {
	client, err := NewClient(c, options...)
	logx.Must(err)
	return client
}

// NewConn 建一条到已知节点的连接。集群内网,不加密;不当场连网,第一次调用才连。
// 不经 zrpc,所以 traceparent 由 shared/tracing 的拦截器写(docs/design/distributed-tracing.md §6.2)。
func NewConn(endpoint string) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(endpoint, append(grpckeepalive.DialOptions(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(tracing.UnaryClientInterceptor()))...)
	if err != nil {
		return nil, fmt.Errorf("grpc dial %s: %w", endpoint, err)
	}
	return conn, nil
}
