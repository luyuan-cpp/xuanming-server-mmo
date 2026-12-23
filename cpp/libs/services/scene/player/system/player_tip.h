#pragma once

#include "entt/src/entt/entity/entity.hpp"

#include "engine/core/type_define/type_define.h"

namespace google::protobuf
{
class Message;
class MethodDescriptor;
}

namespace prometheus_text
{
class Writer;
}

class PlayerTipSystem
{
public:
    // 推送的码同样做故障定性(见 ObserveReplyTip),方法记 SceneClientPlayerCommon/SendTipToClient:
    // Empty 应答的方法失败只能走这里告诉玩家。
    static void SendToPlayer(entt::entity player, uint32_t tip_id, const StringVector& str_param);
    static void SendToPlayer(Guid player_id, uint32_t tip_id, const StringVector& str_param);

    // 读玩家请求应答里的 tip 码(error_message.id)做故障定性,与 Go 的 serverbase.UnaryInterceptor 同一个口径
    // (docs/design/tip-code-axis.md §2.13)。分类只认 Tip.xlsx 的 fault 列(生成的 table/code/tip/tip_faults.h):
    // 故障码打稳定事件名 rpc_inband_fault 的 ERROR 日志,并给 rpc_inband_fault_total{method,code} 加一,method 是「服务短名/方法」;
    // 业务拒绝、0、没有这个字段的应答(Empty)什么都不做。
    static void ObserveReplyTip(const google::protobuf::MethodDescriptor& method, const google::protobuf::Message& response);

    // 写出 rpc_inband_fault_total(MetricsRegistry 的采集回调)。
    static void WriteMetrics(prometheus_text::Writer& writer);
    static void RegisterMetrics();
};
