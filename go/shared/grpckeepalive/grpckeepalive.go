// Package grpckeepalive 是 Go 服务之间 gRPC 连接的连接层口径(docs/design/infra-reconnect-overview.md §2「服务间 gRPC」):
// 断掉的连接多久被发现、断开之后多久重连、服务端多久轮换一次老连接。
// 客户端一律经 shared/grpcclient 建连,不直接用这里的拨号选项;etcd 客户端经 shared/etcdwatch 只取重连那一项。
//
// # 多久发现连接已死
//
// 对端整机掉电或网络分区时,连接收不到 FIN/RST,成了半开连接。不开 keepalive,grpc-go 不设 TCP_USER_TIMEOUT,这条连接要等
// 内核重传超时(Linux tcp_retries2 缺省约 15 分钟)才报错。这期间落到它上面的每次调用都只能等到截止时间失败:
//   - 经 K8s Service 地址(ClusterIP)拨号的,整条连接固定落在 kube-proxy 建连那一刻选中的那个 Pod 上,别的副本活着也用不上;
//   - 经 etcd 发现的,死掉的实例要等租约到期(60 秒)才从名单里消失,之前仍会被选中。
//
// grpc-go 在开了 keepalive 的客户端连接上把 TCP_USER_TIMEOUT 设成 Timeout(gRFC A18):已发出的数据超过
// Timeout 还没有确认,内核就断开连接。断开之后均衡器不再选它;经 Service 地址的重新建连,由 kube-proxy 换到存活的副本
// (K8s 摘掉那个端点之前,新连接仍可能落到它上面建连失败,由 grpc 退避重试)。
//
// Time 取 5 分钟,不小于 grpc-go 服务端缺省强制策略的 MinTime(5 分钟,仓库里没有服务端改过这条策略):
// ping 更频繁会被对端以 too_many_pings 踢断(infra-reconnect-overview.md R16 的教训)。PermitWithoutStream 保持
// false,同样是对端缺省策略的要求。所以 ping 本身很少发出,起作用的主要是 TCP_USER_TIMEOUT。
// 对端改成更宽的强制策略之前,不要把 Time 调小。
package grpckeepalive

import (
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/keepalive"
)

const (
	pingInterval = 5 * time.Minute
	// ackTimeout 同时是 TCP_USER_TIMEOUT:对端整机消失后,一次调用发出去最多这么久连接就断开重连。
	ackTimeout = 10 * time.Second

	// maxReconnectDelay 是两次重连之间的最长间隔,与 C++ 侧 muduo_grpc BackoffOptions::max 同值。
	maxReconnectDelay = 5 * time.Second

	// 服务端连接轮换缺省值（移植自 xuanming-server/pkg/grpcserver）：
	// K8s L4 ClusterIP 按连接均衡，滚动更新或扩容时 HTTP/2 老连接若不断开，新副本长期分不到流量。
	// MaxConnectionAge 触发优雅 GOAWAY，在途 RPC 在 MaxConnectionAgeGrace 内排空，客户端透明重拨到新副本。
	DefaultMaxConnectionAge      = 15 * time.Minute
	DefaultMaxConnectionAgeGrace = 30 * time.Second
)

func params() keepalive.ClientParameters {
	return keepalive.ClientParameters{Time: pingInterval, Timeout: ackTimeout}
}

func serverParams(maxAge, grace time.Duration) keepalive.ServerParameters {
	if maxAge <= 0 {
		maxAge = DefaultMaxConnectionAge
	}
	if grace <= 0 {
		grace = DefaultMaxConnectionAgeGrace
	}
	return keepalive.ServerParameters{
		MaxConnectionAge:      maxAge,
		MaxConnectionAgeGrace: grace,
	}
}

func reconnectParams() grpc.ConnectParams {
	delays := backoff.DefaultConfig // 从 1 秒起,每次乘 1.6,抖 ±20%
	delays.MaxDelay = maxReconnectDelay
	return grpc.ConnectParams{Backoff: delays, MinConnectTimeout: maxReconnectDelay}
}

// ReconnectOption 把断开之后的重连间隔封顶在 5 秒(grpc 缺省 120 秒,加抖动最长 144 秒)。
//
// 缺省值是给公网上大量客户端用的。集群内的依赖停了几分钟再回来时,按缺省值还要再等两分多钟才去连,
// 对端早就好了,这段时间的调用却都当场失败。封顶之后每条连接最多约 4 秒试一次,对端承受得起。
//
// MinConnectTimeout 是单次建连的时限(缺省 20 秒):对端丢掉 SYN 时,一次建连要占满它才轮到下一次,所以取同一个值。
// 用了 WithConnectParams 就必须写它,不写就是 0。
func ReconnectOption() grpc.DialOption {
	return grpc.WithConnectParams(reconnectParams())
}

// DialOptions 是服务间连接的全部连接层选项:keepalive 与重连间隔。
func DialOptions() []grpc.DialOption {
	return []grpc.DialOption{grpc.WithKeepaliveParams(params()), ReconnectOption()}
}

// ServerOption 返回启用 MaxConnectionAge 优雅连接轮换的 gRPC 服务端选项。
// maxAge / grace 传 <= 0 时取默认 15m / 30s。
func ServerOption(maxAge, grace time.Duration) grpc.ServerOption {
	return grpc.KeepaliveParams(serverParams(maxAge, grace))
}
