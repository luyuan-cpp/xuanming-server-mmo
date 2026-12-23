#pragma once

#include <chrono>
#include <cstdint>
#include <deque>
#include <unordered_map>

#include "proto/common/base/node.pb.h"
#include "services/gate/session/comp/session_info_comp.h"

// 场景服没了之后,关掉留在它上面、又没等到新去处的会话(docs/design/scene-node-loss-player-recovery.md)。
//
// 场景服从注册中心消失时(进程崩溃、退出、丢了注册),gate 只把会话的 scene 指向置空。改派只由进场请求触发,没有别处会替
// 里面的玩家补一条路由:不处理的话连接还在、画面停住、每个操作都回 1003,要玩家自己退出重进。关掉连接之后客户端自动重连,
// 走掉线重登那条完整的进场链路,归属与再入屏障仍由 scene_manager 一处裁决。
//
// 不当场关:场景服计划停机时先把人搬走再注销,改派路由走 Kafka,可能比注册中心的删除晚到一点,所以等 kRerouteGrace。
//
// 这里只有判定,不碰连接;怎么关由调用方给(scene_entry_dispatch.cpp),单测在 cpp/tests/routing_identity_test。
// 只在 gate 主 EventLoop 线程上用。
namespace gate_scene_node_loss
{
// 改派路由比注册中心的删除晚到的余量,正常是毫秒到亚秒级。取值同 scene_route_helper.h 的 kSceneEntryNodeDiscoveryBudget:
// 那边是路由先到、节点后到,这边反过来,等的是同样两条通道对齐。
inline constexpr std::chrono::milliseconds kRerouteGrace{3000};

// 人还算在场景里,却既没有 scene、也没有去处在路上。另外三种会话各有自己的收尾,不归这里关:
//   - sceneId 为 0:已经回到选角界面;
//   - 有进场欠账:新路由到了、正在转发,超限由它自己收口(3023);
//   - redirectedAt 有值:已经让客户端换到别的 gate,由滞留关闭收尾(handler/rpc/drain_migration.h)。
inline bool IsStranded(const SessionInfo &session)
{
    return session.sceneId != 0 && !session.HasNodeEntity(common::base::SceneNodeService) &&
           !session.pendingSceneEntry.has_value() && !session.redirectedAt.has_value();
}

// 丢了场景服的会话,按登记先后排队等宽限到期。只记会话号与会话代次,不持有连接:
// 期间会话断开、或会话号被新连接复用,到期时核对不上就丢掉。
class StrandedSessionQueue
{
public:
    void Note(const SessionId sessionId, const SessionInfo &session, const SceneEntryClock::time_point now)
    {
        entries.push_back({sessionId, session.incarnation, now + kRerouteGrace});
    }

    // 宽限到期、仍然没有去处的会话逐个交给 closeSession(SessionId, SessionInfo &)。closeSession 不得增删会话表。
    template <typename CloseSession>
    void CloseDue(std::unordered_map<SessionId, SessionInfo> &sessions, const SceneEntryClock::time_point now,
                  CloseSession &&closeSession)
    {
        while (!entries.empty() && entries.front().closeAt <= now)
        {
            const Entry entry = entries.front();
            entries.pop_front();
            const auto it = sessions.find(entry.sessionId);
            if (it != sessions.end() && it->second.incarnation == entry.incarnation && IsStranded(it->second))
            {
                closeSession(entry.sessionId, it->second);
            }
        }
    }

private:
    struct Entry
    {
        SessionId sessionId{};
        uint64_t incarnation{0};
        SceneEntryClock::time_point closeAt{};
    };

    std::deque<Entry> entries;
};
} // namespace gate_scene_node_loss
