#pragma once

#include <chrono>
#include <cstdint>
#include <memory>
#include <string>

#include "node/system/etcd/etcd_transport.h"

// muduo_grpc 通道上的 etcd 传输(docs/design/grpc-muduo-transport.md §13)。
//
//   * unary(Range / Put / DeleteRange / Txn / LeaseGrant / LeaseRevoke / LeaseTimeToLive):每次调用带截止时间
//     (grpc_call_deadline::Get(EtcdNodeService),与生成的 etcd 客户端同一配置)。注册请求按每次调用完成，
//     其它 unary 的失败按方法限频记录，发现侧继续按既有策略对账。
//   * Watch / LeaseKeepAlive 两条双向流常驻;任何原因结束都按退避重建:0.2s 起、×2、封顶 5s、±20% 抖动,
//     流活过 10s 再断则从 0.2s 重新开始,**不设次数上限**(§10.2 第 1 条的有意偏离)。
//     重建后回调 sink 的 OnWatchStreamRestarted / OnKeepAliveStreamRestarted,由 EtcdService 重新 Range 对账 / 补一拍。
//   * 通道开周期 keepalive(30s / 10s):靠 HTTP/2 PING 发现静默断链,etcd 服务端 keepalive 下限 5s,不会被 too_many_pings。
//   * 续约满 kUnansweredLimit 没有应答,或 unary 连续失败这么久,就扔掉连接重建一条(§13.10)。配置里只有一个负载均衡地址
//     (K8s 的 Service):坏掉的 etcd 成员会被摘出去,但已经连着它的连接不会断,HTTP/2 PING 也照样有回应,流在原连接上重建
//     还是落在它身上。只有重新建连,才会由 Service 换到健康成员。
//   * 地址在构造时解析一次(Node 构造期,loop 尚未运行):IPv4 字面量直接用,主机名 getaddrinfo,
//     失败每秒重试、最多 10 次,仍失败 LOG_FATAL(§13.6)。运行中不再做 DNS。
//
// 生命周期(AGENTS.md §11.7):内部状态由 shared_ptr 持有,通道 / 流 / 定时器的回调只绑 weak_ptr;
// 本对象析构或 Shutdown 后不再回调 sink。必须在 loop 线程上、loop 仍在运行时析构(EtcdService::Shutdown 负责)。
class MuduoEtcdTransport final : public EtcdTransport
{
public:
    // 下限:etcd 换 leader 期间,成员自己最多等 7s(5s 请求上限 + 2 个选举超时)才答复续约,更短会在正常换主时误换连接。
    // 上限:半个租约(NodeTTLSeconds / 2)内要容得下两次换连接,第一次可能又落到还没被摘掉的坏成员上;
    // k8s_deploy_contract.tests.ps1 按这里的值核对配置。
    static constexpr std::chrono::milliseconds kUnansweredLimit{10000};

    // endpoint:"host:port",可带 "http://" 前缀;不支持 TLS。解析失败 LOG_FATAL。单测把 unansweredLimit 调短。
    MuduoEtcdTransport(muduo::net::EventLoop &loop, const std::string &endpoint, EtcdResponseSink &sink,
                       std::chrono::milliseconds unansweredLimit = kUnansweredLimit);
    ~MuduoEtcdTransport() override;
    MuduoEtcdTransport(const MuduoEtcdTransport &) = delete;
    MuduoEtcdTransport &operator=(const MuduoEtcdTransport &) = delete;

    const char *Name() const override { return "muduo_h2"; }

    void Range(const etcdserverpb::RangeRequest &request) override;
    void Put(const etcdserverpb::PutRequest &request) override;
    void DeleteRange(const etcdserverpb::DeleteRangeRequest &request) override;
    void Txn(const etcdserverpb::TxnRequest &request,
             EtcdRegistrationCompletion<etcdserverpb::TxnResponse> done) override;
    void LeaseGrant(const etcdserverpb::LeaseGrantRequest &request,
                    EtcdRegistrationCompletion<etcdserverpb::LeaseGrantResponse> done) override;
    void LeaseRevoke(const etcdserverpb::LeaseRevokeRequest &request) override;
    void LeaseTimeToLive(const etcdserverpb::LeaseTimeToLiveRequest &request,
                         EtcdRegistrationCompletion<etcdserverpb::LeaseTimeToLiveResponse> done) override;
    void WatchWrite(const etcdserverpb::WatchRequest &request) override;
    void KeepAliveWrite(const etcdserverpb::LeaseKeepAliveRequest &request) override;
    void Shutdown() override;

private:
    class Core;
    std::shared_ptr<Core> core;
};
