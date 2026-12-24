#include "battle_room_manager.h"

#include <algorithm>
#include <charconv>
#include <limits>
#include <cstdlib>
#include <chrono>
#include <map>
#include <memory>
#include <string>
#include <string_view>
#include <unordered_map>
#include <utility>
#include <vector>

#include <yaml-cpp/yaml.h>
#include <google/protobuf/io/coded_stream.h>
#include <google/protobuf/io/zero_copy_stream_impl_lite.h>

#include "muduo/base/Logging.h"

#include "engine/infra/messaging/kafka/kafka_producer.h"
#include "metrics/metrics_registry.h"
#include "node/system/node/client_endpoint.h"
#include "node/system/node/node.h"
#include "node/system/node/node_command_route.h"
#include "node_config_manager.h"
#include "thread_context/node_context_manager.h"
#include "core/utils/random/random.h"
#include "network/node_utils.h"
#include "core/security/service_call_auth.h"
#include "grpc_client/match/match_internal_grpc_client.h"
#include "proto/match/match_internal.pb.h"
#include "time/system/time.h"

#include "battle_minor_play_deadline.h"
#include "battle_push_policy.h"
#include "battle_security.h"
#include "client/battle_client_edge.h"
#include "client/network_probe_security.h"

#include "constants/turn_battle_constants.h"
#include "data/battle_table_fingerprint.h"
// 活动上下文与逃跑 / 阵亡名单的回显组装(帮会同道历练,guild-phase2 §6.19–§6.21)。
#include "system/battle_result_activity.h"
#include "system/battle_actor_command_rules.h"

#include "proto/common/base/message.pb.h"
#include "proto/common/event/battle_event.pb.h"
#include "proto/contracts/kafka/gate_command.pb.h"
#include "proto/contracts/kafka/gate_event.pb.h"
#include "proto/contracts/kafka/match_event.pb.h"
#include "proto/contracts/kafka/scene_command.pb.h"

#include "table/proto/tip/common_error_tip.pb.h"
// kMatchSpectateFull(观众席满;battle→match 与 match→客户端共用)
#include "table/proto/tip/match_error_tip.pb.h"

// 事件 id 注册表常量:
//   contracts_kafka_gate_event_event_id.h  → ContractsKafkaPushToPlayerEventEventId(大厅公告回落)
//   common_event_battle_event_event_id.h   → BattleConfirmedEventEventId
#include "rpc/service_metadata/contracts_kafka_gate_event_event_id.h"
#include "rpc/service_metadata/common_event_battle_event_event_id.h"
// 客户端消息 id 常量(proto/battle/player_battle.proto 重生成后出现):
//   BattleClientPlayerNotifyBattleStartMessageId / NotifyTurnResult / NotifyBattleEnd
//   二期新增:NotifySpectateState / NotifySpectateTurnResult / NotifySpectateEnd
#include "rpc/service_metadata/player_battle_service_metadata.h"

namespace
{

    // 单房间观众席上限 kMaxObserversPerRoom 是 BattleRoomManager 的公开常量(头文件),测试直接引用。
    constexpr size_t kMaxSpectatorOperations = 100000;
    using battle_security::ValidSpectatorOperation;

    // 客户端 S2C 的信封(MessageContent,与大厅连接同一线协议)。直连单发、观众帧编码一次与中继 / 广播的 client_frame
    // 共用这一处,几条出口的字节一致。
    ::MessageContent ClientEnvelope(const uint32_t messageId, const ::google::protobuf::Message &message)
    {
        ::MessageContent content;
        content.set_message_id(messageId);
        content.set_serialized_message(message.SerializeAsString());
        return content;
    }

    // ---- Kafka 出站(设计文档 D6;不变量:target_instance_id 必填 + key=业务实体 ID) ----

    // 发一条 GateCommand 到目标 gate 的 topic。
    // key=player_id:同一玩家的大厅公告在 gate 侧保序(宪法 §7 不变量 3)。
    // battle 发往 gate 的命令只有给某个玩家的大厅公告,信封一律带目标 player_id。
    void SendGateCommand(const ::BattleRouting &routing, const uint64_t playerId,
                         const uint32_t eventId, std::string payload)
    {
        // 目标玩家身份栅栏 fail-closed(gate_event.proto PushToPlayerEvent.player_id):gate 对 0 放行不校验,
        // 等于把栅栏关掉,生产者一侧拒发。唯一调用方 PushMessageViaGate 把同一个值填进事件,这里一处同时拦住
        // 信封与事件。
        if (playerId == 0)
        {
            LOG_ERROR << "battle outbound GateCommand rejected: player_id is 0, event_id=" << eventId
                      << " gate_node_id=" << routing.gate_node_id();
            return;
        }
        // 不变量 2 fail-closed:空 instance id 会关闭 gate 侧防僵尸过滤,宁可丢弃并报错。
        if (routing.gate_instance_id().empty())
        {
            LOG_ERROR << "battle outbound GateCommand rejected: gate_instance_id is empty, player_id=" << playerId
                      << " event_id=" << eventId << " gate_node_id=" << routing.gate_node_id();
            return;
        }

        contracts::kafka::GateCommand command;
        command.set_event_id(eventId);
        command.set_player_id(playerId);
        // target_gate_id 是共享分区之后的**第一级**过滤:一个分区上坐着几百个 gate,
        // 数字比对先把绝大多数命令挡掉,再轮到 target_instance_id 的字符串比对
        // (node_kafka_command_filter.h)。以前一节点一 topic 时留 0 也能跑,现在留 0
        // 等于把便宜那一级关掉。
        command.set_target_gate_id(routing.gate_node_id());
        command.set_target_instance_id(routing.gate_instance_id());
        command.set_payload(std::move(payload));

        // topic + 分区必须一起算,不能再自己拼 "gate-"+id(见 node_command_route.h)。
        const auto route = node::kafka::ResolveCommandRoute(GateNodeService, routing.gate_node_id());
        const auto err = KafkaProducer::Instance().send(route.topic, command.SerializeAsString(),
                                                        std::to_string(playerId), route.partition);
        if (err != RdKafka::ERR_NO_ERROR)
        {
            LOG_ERROR << "battle outbound GateCommand send failed: topic=" << route.topic
                      << " partition=" << route.partition
                      << " player_id=" << playerId << " event_id=" << eventId << " err=" << err;
        }
    }

    // 大厅公告回落(Kafka→gate):MessageContent 包客户端协议消息,经 PushToPlayerEvent
    // 送到玩家的大厅 TCP 连接。只服务直连建立之前的大厅公告(NotifyBattleAssigned /
    // NotifyBattleStart,turn-based §22 D68);唯一调用方是 BattleRoomManager::PushLobbyAnnouncement,
    // 战斗帧绝不走这里。
    void PushMessageViaGate(const ::BattleRouting &routing, const uint64_t playerId,
                            const uint32_t messageId, const google::protobuf::Message &message)
    {
        contracts::kafka::PushToPlayerEvent event;
        event.set_session_id(routing.session_id());
        // session_id 的高位是会立即复用的 gate node_id、低位序号也会回绕,gate 投递前按它核对会话当前玩家
        // (routing-identity-audit-20260908.md R13);0 由 SendGateCommand 拒发。
        event.set_player_id(playerId);
        auto *content = event.mutable_message_content();
        content->set_message_id(messageId);
        content->set_serialized_message(message.SerializeAsString());

        SendGateCommand(routing, playerId, ContractsKafkaPushToPlayerEventEventId,
                        event.SerializeAsString());
    }

    // 战斗帧无活直连被丢弃时的采样日志(turn-based §22 D68)。准确总数是 battle_frames_dropped_no_direct_total
    // (BattleFrameConnOf 计数,CollectMetrics 导出);每个 messageId 首次必打,之后每 1024 次打一行,防掉线玩家
    // 每回合一条把日志放大(与直连面 LogRejectionSampled 同口径)。messageId 只可能是
    // BattleClientPlayer 的几条 Notify 号(进程内常量),键集合有界;单 loop 线程访问,无锁。
    void LogBattleFrameDroppedSampled(const uint64_t battleId, const uint64_t playerId,
                                      const uint32_t messageId)
    {
        static std::unordered_map<uint32_t, uint64_t> droppedByMessageId;
        uint64_t &count = droppedByMessageId[messageId];
        if ((count++ & 0x3FF) == 0)
        {
            LOG_INFO << "metric=battle_frame_dropped_no_direct message_id=" << messageId
                     << " dropped_total=" << count
                     << " latest_battle_id=" << battleId << " latest_player_id=" << playerId
                     << ",player has no live direct connection;battle frames do not fall back to gate(client requests GetBattleState after direct connection is ready)";
        }
    }

    // 发一条进程内事件到玩家所在 scene:SceneCommand{DispatchEvent, eventId, message}。
    // topic=scene-cmd_g<N> 的 scene_node_id % P 号分区,key=player_id
    // (同一玩家的确认保序 —— 分区已由 node_id 定死,key 只影响同分区内的批次,
    //  不影响落点,不变量 3 仍然成立)。
    // target_instance_id=BattleRouting.scene_instance_id(不变量 2 fail-closed)。
    void SendSceneEvent(const ::BattleRouting &routing, const uint64_t playerId,
                        const uint32_t eventId, const google::protobuf::Message &message,
                        const uint64_t battleIdForLog)
    {
        if (routing.scene_instance_id().empty())
        {
            LOG_ERROR << "battle outbound scene event rejected: scene_instance_id is empty, player_id=" << playerId
                      << " battle_id=" << battleIdForLog << " event_id=" << eventId;
            return;
        }
        const uint32_t sceneNodeId = routing.scene_node_id();
        if (sceneNodeId == 0)
        {
            LOG_ERROR << "battle outbound scene event rejected: scene_node_id is 0, player_id=" << playerId
                      << " battle_id=" << battleIdForLog << " event_id=" << eventId;
            return;
        }

        contracts::kafka::SceneCommand command;
        command.set_command_type(contracts::kafka::SceneCommand::DispatchEvent);
        command.set_player_id(playerId);
        command.set_target_scene_id(sceneNodeId);
        command.set_payload(message.SerializeAsString());
        command.set_target_instance_id(routing.scene_instance_id());
        command.set_event_id(eventId);

        const auto route = node::kafka::ResolveCommandRoute(SceneNodeService, sceneNodeId);
        const auto err = KafkaProducer::Instance().send(route.topic, command.SerializeAsString(),
                                                        std::to_string(playerId), route.partition);
        if (err != RdKafka::ERR_NO_ERROR)
        {
            LOG_ERROR << "battle outbound scene event send failed: topic=" << route.topic
                      << " partition=" << route.partition
                      << " player_id=" << playerId << " battle_id=" << battleIdForLog
                      << " event_id=" << eventId << " err=" << err;
        }
    }

    // 确认事件补发策略(与 scene 侧 player_battle.h 的锁保留期对齐):
    //   scene 备战期锁 EX = prepare_deadline 剩余秒数 + PlayerBattleSystem::kLockExtraTtlSec(60s),
    //   备战到期只摘组件不删锁,锁在期间迟到的确认仍可重建冻结。
    //   prepare_deadline = gather 起点 + match 的 matchedTicketTTLFor(组大小)(go/match queue.go),
    //   现行公式 ⌈N×6 + 2×5 + 3⌉ + 10 → 1/2/5/10 人依次 30/35/53/83s;最大组 10 人(5v5),
    //   所以锁最晚在 gather 起点 +83+60=143s 过期。补发窗口从建房起算,建房晚于 gather 起点,
    //   取 180s ≥ 143s,多出的 37s 吸收 match / scene / battle 三方墙钟偏差与锁 EX 的秒级取整。
    //   依赖:match 改 matchedTicketTTLFor 公式、把 MatchedTicketTTLSeconds 配到公式值之上、放大组
    //   上限,或 scene 改 kLockExtraTtlSec 时,本窗口必须同步保持 ≥ 最大 TTL + kLockExtraTtlSec。
    //   窗口内每 10s 一次(scene 已 FIGHTING 时幂等忽略,开销是每玩家一条小消息;收尾即停表)。
    constexpr uint64_t kConfirmResendWindowMs = 180 * 1000;
    constexpr double kConfirmResendIntervalSec = 10.0;

    // 确认:CreateBattle 成功后每玩家一条 BattleConfirmedEvent,scene 据此 PREPARING→FIGHTING
    // 并把作废期限从 prepare_deadline_ms 切到正式 deadline_ms(cross-zone-matchmaking.md §10)。
    // 首发 + 开局后窗口内周期补发(ResendBattleConfirmed);produce 失败只记日志,由下一次补发覆盖。
    void SendBattleConfirmedEvent(const ::BattleRouting &routing, const uint64_t playerId,
                                  const uint64_t battleId, const uint64_t deadlineMs)
    {
        ::BattleConfirmedEvent event;
        event.set_battle_id(battleId);
        event.set_player_id(playerId);
        event.set_deadline_ms(deadlineMs);
        SendSceneEvent(routing, playerId, BattleConfirmedEventEventId, event, battleId);
    }

    // ---- 配表指纹校验开关(cross-zone-matchmaking.md §10) ----

    enum class FingerprintMode
    {
        Off,     // 不校验
        Warn,    // 不一致只记 metric=battle_table_fingerprint_mismatch,照常开局(默认)
        Enforce, // 不一致拒绝 CreateBattle,metric=battle_table_fingerprint_reject
    };

    const char *FingerprintModeName(const FingerprintMode mode)
    {
        switch (mode)
        {
        case FingerprintMode::Off:
            return "off";
        case FingerprintMode::Enforce:
            return "enforce";
        case FingerprintMode::Warn:
        default:
            return "warn";
        }
    }

    bool ParseFingerprintMode(const std::string &text, FingerprintMode &out)
    {
        if (text == "off")
        {
            out = FingerprintMode::Off;
            return true;
        }
        if (text == "warn")
        {
            out = FingerprintMode::Warn;
            return true;
        }
        if (text == "enforce")
        {
            out = FingerprintMode::Enforce;
            return true;
        }
        return false;
    }

    // 配置载体:这个键只有 battle 读,没放进 GameConfig proto,这里直接用 yaml-cpp 读同一份 etc/game_config.yaml 的
    // `battle_table_fingerprint_mode` 键(与 Node::LoadConfigs 同路径规则:GAME_CONFIG_PATH
    // 环境变量优先),再允许 BATTLE_TABLE_FINGERPRINT_MODE 环境变量覆盖(K8s 灰度用)。
    // 进程内只读一次;缺键/读失败一律回默认 warn(灰度期宁可多告警不误拒开局)。
    FingerprintMode LoadFingerprintModeOnce()
    {
        FingerprintMode mode = FingerprintMode::Warn;

        std::string configPath = "etc/game_config.yaml";
        if (const char *envPath = std::getenv("GAME_CONFIG_PATH"); envPath != nullptr && envPath[0] != '\0')
        {
            configPath = envPath;
        }
        try
        {
            const YAML::Node root = YAML::LoadFile(configPath);
            if (root["battle_table_fingerprint_mode"])
            {
                const auto text = root["battle_table_fingerprint_mode"].as<std::string>();
                if (!ParseFingerprintMode(text, mode))
                {
                    LOG_WARN << "Invalid battle_table_fingerprint_mode;using default warn: value=" << text
                             << " path=" << configPath;
                }
            }
        }
        catch (const std::exception &ex)
        {
            LOG_WARN << "Failed to read battle_table_fingerprint_mode;using default warn: path=" << configPath
                     << " err=" << ex.what();
        }

        if (const char *envMode = std::getenv("BATTLE_TABLE_FINGERPRINT_MODE");
            envMode != nullptr && envMode[0] != '\0')
        {
            if (ParseFingerprintMode(envMode, mode))
            {
                LOG_INFO << "BATTLE_TABLE_FINGERPRINT_MODE env override applied: " << envMode;
            }
            else
            {
                LOG_WARN << "Invalid BATTLE_TABLE_FINGERPRINT_MODE;ignored: value=" << envMode;
            }
        }

        LOG_INFO << "battle table fingerprint validation mode: mode=" << FingerprintModeName(mode);
        return mode;
    }

    FingerprintMode CurrentFingerprintMode()
    {
        // 单 loop 线程访问;首次 CreateBattle 时读一次配置并缓存
        static const FingerprintMode mode = LoadFingerprintModeOnce();
        return mode;
    }

    // 校验 CreateBattleRequest 携带的指纹(request.table_fingerprint + 每个快照的
    // table_fingerprint,非空才比)与目标 provider 指纹一致。返回 false = 按 enforce 拒绝开局。
    // 不一致时按处置计一次 counters(fingerprintRejected / fingerprintContinued)。
    bool CheckTableFingerprintAgainst(const ::CreateBattleRequest &request, const std::string &self,
                                      BattleRoomManager::EventCounters &counters)
    {
        const auto mode = CurrentFingerprintMode();
        if (mode == FingerprintMode::Off)
        {
            return true;
        }

        // 收集所有不一致来源(request 本身 + 各玩家快照),一次日志说清楚
        std::string mismatches;
        if (!request.table_fingerprint().empty() && request.table_fingerprint() != self)
        {
            mismatches += " request=" + request.table_fingerprint();
        }
        for (const auto &snapshot : request.players())
        {
            if (!snapshot.table_fingerprint().empty() && snapshot.table_fingerprint() != self)
            {
                mismatches += " player_" + std::to_string(snapshot.player_id()) + "=" +
                              snapshot.table_fingerprint();
            }
        }
        if (mismatches.empty())
        {
            return true;
        }

        // 计数导出为 battle_table_fingerprint_mismatches_total{result}(CollectMetrics);结构化日志带 battle_id 与
        // 不一致的玩家指纹供排查,这些只在日志里,不做标签
        if (mode == FingerprintMode::Enforce)
        {
            ++counters.fingerprintRejected;
            LOG_ERROR << "metric=battle_table_fingerprint_reject battle_id=" << request.battle_id()
                      << " match_mode=" << request.match_mode()
                      << " self=" << self << " mismatch:" << mismatches
                      << ",table fingerprint mismatch;battle creation rejected(mode=enforce)";
            return false;
        }
        ++counters.fingerprintContinued;
        LOG_WARN << "metric=battle_table_fingerprint_mismatch battle_id=" << request.battle_id()
                 << " match_mode=" << request.match_mode()
                 << " self=" << self << " mismatch:" << mismatches
                 << ",table fingerprint mismatch;battle creation continues(mode=warn)";
        return true;
    }

} // namespace

BattleRoomManager &BattleRoomManager::Instance()
{
    // 单 loop 线程访问,无并发构造问题
    static BattleRoomManager instance;
    return instance;
}

void BattleRoomManager::SetDataProvider(std::shared_ptr<turnbattle::BattleDataProvider> provider)
{
    RegisterTableProvider(turnbattle::BattleTableFingerprint::Current(), std::move(provider), true);
}

void BattleRoomManager::RegisterTableProvider(
    const std::string &fingerprint,
    std::shared_ptr<turnbattle::BattleDataProvider> provider,
    const bool makeActive)
{
    if (!provider)
    {
        return;
    }
    const auto now = ProviderNow();
    ReapRetiredProviders(now);

    // 换新现役 provider 之前,把旧现役放进保留表 10 分钟,覆盖切换窗口里尚未切换的 scene。
    if (makeActive && dataProvider && !activeTableFingerprint.empty() &&
        activeTableFingerprint != fingerprint)
    {
        providersByFingerprint[activeTableFingerprint] =
            RetainedProvider{dataProvider, now + kTableProviderRetention};
    }
    if (!fingerprint.empty())
    {
        providersByFingerprint[fingerprint] =
            RetainedProvider{provider, now + kTableProviderRetention};
    }
    if (makeActive)
    {
        dataProvider = std::move(provider);
        activeTableFingerprint = fingerprint;
    }
}

void BattleRoomManager::ReapRetiredProviders(const std::chrono::steady_clock::time_point now)
{
    for (auto it = providersByFingerprint.begin(); it != providersByFingerprint.end();)
    {
        if (it->first != activeTableFingerprint && now >= it->second.retainUntil)
        {
            it = providersByFingerprint.erase(it);
        }
        else
        {
            ++it;
        }
    }
}

std::shared_ptr<turnbattle::BattleDataProvider> BattleRoomManager::ResolveProviderForRequest(
    const ::CreateBattleRequest &request,
    std::string &matchedFingerprint)
{
    ReapRetiredProviders(ProviderNow());

    // 确定请求侧携带的期望指纹(优先 request.table_fingerprint,否则取首个非空玩家快照指纹)。
    std::string requested = request.table_fingerprint();
    if (requested.empty())
    {
        for (const auto &snapshot : request.players())
        {
            if (!snapshot.table_fingerprint().empty())
            {
                requested = snapshot.table_fingerprint();
                break;
            }
        }
    }

    const std::string &activeFp = activeTableFingerprint.empty()
                                      ? turnbattle::BattleTableFingerprint::Current()
                                      : activeTableFingerprint;
    if (requested.empty() || requested == activeFp)
    {
        matchedFingerprint = activeFp;
        return dataProvider;
    }

    if (const auto it = providersByFingerprint.find(requested);
        it != providersByFingerprint.end() && it->second.provider)
    {
        matchedFingerprint = it->first;
        return it->second.provider;
    }

    matchedFingerprint = activeFp;
    return dataProvider;
}

BattleRoomManager::BattleRoom *BattleRoomManager::FindRoom(const uint64_t battleId)
{
    return rooms.Find(battleId);
}

BattleRoomManager::BattleRoom *BattleRoomManager::EmplaceRoom(std::unique_ptr<BattleRoom> room)
{
    const auto battleId = room->battleId;
    // 先插表后回调(房间表保证):回调方(Agones 单元计数)看到的是"确实已创建"的房间
    auto *inserted = rooms.Emplace(battleId, std::move(room));
    if (inserted == nullptr)
    {
        // 表里那间保持原样;按值接管的新房间随形参销毁(插表前没有任何副作用)
        LOG_ERROR << "EmplaceRoom duplicate insertion(caller idempotency check failed);new room object discarded: battle_id=" << battleId;
    }
    return inserted;
}

void BattleRoomManager::EraseRoom(const uint64_t battleId)
{
    if (const auto *room = rooms.Find(battleId); room != nullptr && !room->observerOperations.empty())
    {
        const uint64_t now = TimeSystem::NowMillisecondsUTC();
        for (const auto &[observerId, operationId] : room->observerOperations)
        {
            const auto op = spectatorOperations.find(std::make_tuple(battleId, observerId, operationId));
            if (op == spectatorOperations.end())
            {
                continue;
            }
            if (op->second.admitBeforeMs <= now)
            {
                spectatorOperations.erase(op);
            }
            else
            {
                op->second.cancelled = true;
            }
        }
    }
    // 房间没了就不再替它出心跳(删房不经 END 的路径,如 SQL 终局长期拿不到决定的本地放弃,由 gate 按空闲超时收尾)
    spectateChannelFrameAt.erase(battleId);
    // 先移除后回调(房间表保证):最后一个房间移除后 Agones 才能回 Ready,顺序反了会在房间还在时放出容量
    rooms.Erase(battleId);
}

bool BattleRoomManager::OutcomeSigningKeyUsable(std::string_view secret)
{
    return token_security::TrimAscii(secret).size() >= 32;
}

bool BattleRoomManager::OutcomeSigningKeyReady(std::string_view secret)
{
    if (OutcomeSigningKeyUsable(secret)) return true;
    if (!outcomeKeyUnavailableLogged) {
        outcomeKeyUnavailableLogged = true;
        LOG_ERROR << "metric=battle_sql_outcome_key_unavailable protocol_version=1 disabled=1";
    }
    return false;
}

uint64_t BattleRoomManager::CreationNowMs() const
{
    return creationClock ? creationClock() : TimeSystem::NowMillisecondsUTC();
}

void BattleRoomManager::HandleCreateBattle(const ::CreateBattleRequest &request,
                                           ::CreateBattleResponse &response)
{
    const auto battleId = request.battle_id();
    response.set_battle_id(battleId);
    // 只有终局协议 v1:放置操作与目标实例是终局原件的身份,缺一不可;其它版本一律拒绝(player-data-tidb-scaling-plan.md §5.4)。
    if (request.outcome_protocol_version() != turnbattle::kOutcomeProtocolVersion ||
        request.placement_operation_id().empty() || request.target_instance_id().empty()) {
        response.mutable_error_message()->set_id(kInvalidParameter); return;
    }

    std::string canonical;
    {google::protobuf::io::StringOutputStream sink(&canonical);google::protobuf::io::CodedOutputStream output(&sink);
     output.SetSerializationDeterministic(true);if(!request.SerializeToCodedStream(&output)){response.mutable_error_message()->set_id(kInvalidParameter);return;}}
    const auto currentMs=CreationNowMs();
    // 墓碑保留覆盖所有合法迟到请求；过窗请求仍受admit_before硬拒绝。
    std::erase_if(creationOperations,[currentMs,&rooms=this->rooms](const auto& entry){return turnbattle::CreationReceiptExpired(entry.second.expiresMs,currentMs,rooms.Find(entry.first)!=nullptr);});
    if(!gNode||request.required_physical_region()==0||request.required_physical_region()!=network_probe::PhysicalRegion()||
       request.target_instance_id()!=gNode->GetNodeInfo().node_uuid())
    {response.mutable_error_message()->set_id(kInvalidParameter);return;}
    const auto old=creationOperations.find(battleId);
    if(old!=creationOperations.end())
    {
        const auto* originalRoom = FindRoom(battleId);
        if(old->second.aborted||old->second.operationId!=request.placement_operation_id()||
           old->second.canonicalRequest!=canonical||originalRoom==nullptr)
            response.mutable_error_message()->set_id(kInvalidParameter);
        else {
            response.set_adopted_outcome_protocol_version(originalRoom->outcomeProtocol);
            response.set_target_instance_id(originalRoom->targetInstance);
        }
        return;
    }
    if(request.admit_before_ms()==0||request.admit_before_ms()<=currentMs)
    {response.mutable_error_message()->set_id(kInvalidParameter);return;}

    // 既有操作在上方仍按原房间回显 adopted；缺密钥只禁止创建新房间，不降级。
    const char* outcomeSecret = std::getenv("MMORPG_MATCH_OUTCOME_SECRET_BATTLE");
    if (!OutcomeSigningKeyReady(outcomeSecret ? outcomeSecret : "")) {
        response.mutable_error_message()->set_id(kFeatureUnavailable);
        return;
    }

    // 幂等:match 补偿路径可能重试 CreateBattle
    if (FindRoom(battleId) != nullptr)
    {
        LOG_INFO << "CreateBattle idempotent hit: battle_id=" << battleId;
        return;
    }

    if (battleId == 0 || request.players_size() == 0)
    {
        LOG_ERROR << "CreateBattle invalid arguments: battle_id=" << battleId
                  << " players=" << request.players_size();
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    // 路由信息 fail-closed 校验:instance id 缺失意味着出站防僵尸过滤会被关闭,
    // 这样的战斗打完也送不回结果,直接拒绝开局让 match 走补偿。
    // 守旗阵 AI 托管守擂快照(ai_controlled=true)无真人路由,不发票、不推帧、不回写个人结算。
    uint32_t humanPlayerCount = 0;
    for (const auto &snapshot : request.players())
    {
        if (snapshot.ai_controlled())
        {
            continue;
        }
        ++humanPlayerCount;
        const auto &routing = snapshot.routing();
        if (routing.gate_instance_id().empty() || routing.scene_instance_id().empty())
        {
            LOG_ERROR << "CreateBattle incomplete routing information: battle_id=" << battleId
                      << " player_id=" << snapshot.player_id()
                      << " gate_instance_id=" << routing.gate_instance_id()
                      << " scene_instance_id=" << routing.scene_instance_id();
            response.mutable_error_message()->set_id(kInvalidParameter);
            return;
        }
    }
    if (humanPlayerCount == 0)
    {
        LOG_ERROR << "CreateBattle has no human participant: battle_id=" << battleId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    // 配表指纹(cross-zone-matchmaking.md §10;config-table-hot-reload.md §8.4):
    // 先按请求指纹在现役 + 退役保留列表里匹配 provider,命中则整局绑定该套不可变 TableSet;
    // 未命中按 warn/enforce 判定。
    std::string matchedFingerprint;
    auto roomProvider = ResolveProviderForRequest(request, matchedFingerprint);
    if (!CheckTableFingerprintAgainst(request, matchedFingerprint, eventCounters))
    {
        // TipInfoMessage 只有 id + parameters:说明文本放 parameters[0],match 日志可直接打出来
        response.mutable_error_message()->set_id(kFeatureUnavailable);
        response.mutable_error_message()->add_parameters(
            "battle table fingerprint mismatch: node=" +
            matchedFingerprint +
            " request=" + request.table_fingerprint());
        return;
    }

    auto room = std::make_unique<BattleRoom>(std::move(roomProvider));
    room->battleId = battleId;
    room->matchMode = request.match_mode();
    room->battleConfigId = request.battle_config_id();
    // 活动上下文原样保存(未填 = kind NONE);BuildResult 回显进终局原件,结果通道在 match(§6.20)
    room->activityContext = request.activity_context();
    room->rankedContext = request.ranked_context();
    if (request.has_jianghu_duel_context())
    {
        room->hasJianghuDuelContext = true;
        room->jianghuDuelContext = request.jianghu_duel_context();
    }
    // 观战可见性随原件冻结,只在这里赋值一次(AddObserver 的第二道闸据此执法;未填 = 不可观战)
    room->spectateVisibility = request.spectate_visibility();
    room->outcomeProtocol = request.outcome_protocol_version();
    room->placementOperation = request.placement_operation_id();
    room->targetInstance = request.target_instance_id();
    const bool isStandardPve =
        request.match_mode() == turnbattle::kMatchModePveSolo ||
        request.match_mode() == turnbattle::kMatchModePveTeam;
    if (autoHumanLikePveAiEnabled && isStandardPve)
    {
        room->engine.SetAutoHumanLikeMonsterAi(true);
    }
    if (!room->engine.Initialize(request))
    {
        LOG_ERROR << "CreateBattle engine initialization failed(invalid snapshot/table data): battle_id=" << battleId
                  << " battle_config_id=" << request.battle_config_id();
        response.mutable_error_message()->set_id(kInvalidTableData);
        return;
    }
    // 战斗剧本(battle-script.md §4.3):match 冻结的剧本过不了本节点配表的复核时整份忽略、该队出手照旧,
    // 对局照常进行(剧本只影响出招,不碰资产)。每条都记 ERROR:正常情况下 match 已用同一规则校验过,
    // 出现就说明两边配表版本不一致或编排层出错
    for (const auto &rejection : room->engine.ScriptRejections())
    {
        LOG_ERROR << "CreateBattle battle script ignored: battle_id=" << battleId
                  << " battle_config_id=" << request.battle_config_id() << " reason=" << rejection;
    }

    for (const auto &snapshot : request.players())
    {
        if (!snapshot.ai_controlled())
        {
            room->routingByPlayer.emplace(snapshot.player_id(), snapshot.routing());
            // 未成年人当天的截止时刻(match 从会话记录带来,0 = 不限的人不进表):随名单记下,必须先于下面的预签 ——
            // 票据期限要按它封顶(real-name-anti-addiction.md §5.4)
            if (snapshot.minor_play_deadline_ms() != 0)
            {
                room->minorPlayLimits[snapshot.player_id()].deadlineMs = snapshot.minor_play_deadline_ms();
            }
            if (snapshot.afk_hosting_until_ms() != 0)
            {
                room->afkHostingUntilMs[snapshot.player_id()] = snapshot.afk_hosting_until_ms();
            }
        }
        ::BattleActorBuildSummary summary;
        summary.set_player_id(snapshot.player_id());
        summary.set_name(snapshot.player_name());
        summary.set_team_index(snapshot.team_index());
        summary.set_class_id(snapshot.class_id());
        summary.set_level(snapshot.level());
        summary.set_formation_id(snapshot.formation_id());
        summary.set_wuxing_element(turnbattle::wuxing::ElementOfClass(snapshot.class_id()));
        if (snapshot.has_equipment_effects() && snapshot.equipment_effects().has_season_seal())
        {
            summary.set_season_seal_id(snapshot.equipment_effects().season_seal().seal_id());
        }
        if (snapshot.pets_size() > 0)
        {
            const auto &pet = snapshot.pets(0);
            const uint32_t petTableId = pet.combat_pet_table_id() != 0 ? pet.combat_pet_table_id() : pet.pet_table_id();
            summary.set_active_pet_table_id(petTableId);
            summary.set_active_pet_name(pet.pet_name());
            summary.set_active_pet_element(turnbattle::wuxing::ElementOfPet(petTableId));
        }
        for (const uint32_t skillId : snapshot.skill_table_ids())
        {
            if (summary.skill_table_ids_size() >= 12)
            {
                break;
            }
            summary.add_skill_table_ids(skillId);
        }
        if (snapshot.has_tower_context())
        {
            for (const uint32_t sigilId : snapshot.tower_context().active_sigil_ids())
            {
                summary.add_wuxing_sigil_ids(sigilId);
            }
        }
        summary.set_used_free_preset(request.has_ranked_context() && request.ranked_context().use_free_preset());
        room->replayActorBuilds.emplace_back(std::move(summary));
    }

    // 整场 deadline:超时强制平局收尾(battle_node.proto 契约)。
    // match 没填时按"回合上限 + 2 回合余量"兜底 —— 房间是纯内存对象,
    // 没有整场 deadline 的房间在玩家全部掉线后会靠回合超时一直空转到打满,
    // 这里的兜底保证任何房间的生存期都有界。
    const auto nowMs = TimeSystem::NowMillisecondsUTC();
    uint64_t deadlineMs = request.deadline_ms();
    if (deadlineMs <= nowMs)
    {
        deadlineMs = nowMs + static_cast<uint64_t>(turnbattle::kDefaultMaxRounds + 2) *
                                 turnbattle::kRoundDurationMs;
    }
    // 票据 expire_at_ms 取房间作废期限,必须在签票之前落到房间上
    room->deadlineMs = deadlineMs;

    // fail-closed 预签(turn-based §22 D70):直连是战斗唯一通路,签不出票的玩家连不上这局,
    // 放他进来只会让他全程挂机被默认普攻。所以在插表、装定时器、推送、发确认事件这些副作用
    // **之前**为全体参战者签好票;任一人签不出就整局拒绝 —— 此刻房间还是没插表的局部对象,
    // 拒绝等于什么都没发生,match 的通用补偿(DestroyBattle 幂等 → CancelBattlePrepare)即可收尾。
    std::map<uint64_t, ::BattleAssignedS2C> assignmentByPlayer;
    for (const auto &[playerId, routing] : room->routingByPlayer)
    {
        if (!BuildAssignment(*room, playerId, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                             assignmentByPlayer[playerId]))
        {
            LOG_ERROR << "metric=battle_ticket_issue_failed battle_id=" << battleId
                      << " player_id=" << playerId << " role=participant"
                      << ",participant ticket signing failed;battle creation rejected(kServiceUnavailable)";
            response.mutable_error_message()->set_id(kServiceUnavailable);
            return;
        }
    }

    // 纯构建/签票也可能耗尽准入预算，提交前再次拒绝过期的原操作。
    if(request.admit_before_ms()<=CreationNowMs())
    {response.mutable_error_message()->set_id(kInvalidParameter);return;}

    // 插表 = 房间生命周期起点(EmplaceRoom 随即通知 Agones 单元已创建);此前的拒绝路径都没有副作用
    auto *roomPtr = EmplaceRoom(std::move(room));
    if (roomPtr == nullptr)
    {
        // 开头已判过幂等且同一 loop 任务内无人插表,走到这里是程序缺陷(EmplaceRoom 已打 ERROR)。
        // 按幂等命中处理:回 OK、不设 error_message。表里那间同 battle_id 的房间是真的在打,
        // 回错误会诱发 match 的补偿 DestroyBattle(battle_id),把它一起销毁。
        return;
    }
    // canonical 已在任何插表/通知副作用之前成功序列化，失败路径不会留下房间。
    creationOperations[battleId]={request.placement_operation_id(),std::move(canonical),request.deadline_ms()+60000,false};

    roomPtr->recordReplay = request.record_replay();
    roomPtr->createdAtMs = request.created_at_ms();
    roomPtr->battleTimer.RunAfter(static_cast<double>(deadlineMs - nowMs) / 1000.0,
                                  [this, battleId]
                                  { OnBattleDeadline(battleId); });
    // 有未成年参战者时挂到点定时器(没有就什么都不挂):到点关他的直连,战斗照常进行
    ArmMinorPlayDeadlineTimer(*roomPtr);

    const bool inPrepPhase = roomPtr->engine.IsInPrepPhase();
    if (inPrepPhase)
    {
        // 论剑 V3 战前 15 秒明牌变阵期：延迟录制回放起点与第 1 回合计时至亮牌开打后。
        ArmPrepTimer(*roomPtr);
    }
    else
    {
        // 第一回合行动收集窗口
        ArmRoundTimer(*roomPtr);
        MaybeRequestSlowBrainAdvice(*roomPtr);
    }

    ::BattleStartS2C start;
    start.set_battle_id(battleId);
    *start.mutable_state() = roomPtr->engine.BuildStateSnapshot();
    start.mutable_state()->set_battle_id(battleId);
    // 引擎无时钟,指令起算与截止由节点按房间 timer 回填
    start.mutable_state()->set_action_window_start_ms(roomPtr->actionWindowStartMs);
    start.mutable_state()->set_action_deadline_ms(roomPtr->actionDeadlineMs);

    // 战报回放(battle-report-replay.md BR-8):原件让录才录;变阵期延后到 FinalizeBattlePrep 亮牌后再录起点。
    if (roomPtr->recordReplay && !inPrepPhase)
    {
        ::BattleStateS2C spectatorStart = start.state();
        RedactStateForViewer(spectatorStart, 0);
        roomPtr->replay.emplace(
            turnbattle::BattleReplayHeader{battleId, request.match_mode(), request.battle_config_id(), request.created_at_ms(),
                                           turnbattle::BattleTableFingerprint::Current(), roomPtr->replayActorBuilds},
            spectatorStart);
    }

    for (const auto &[playerId, routing] : roomPtr->routingByPlayer)
    {
        // 落点分配先于开战包(同 key 保序):两条都是大厅公告 —— 此刻还没有直连,
        // 经 Kafka→gate 回落下发;客户端拿到票据后建直连,此后的战斗帧只走直连
        PushAssignment(*roomPtr, playerId, routing, assignmentByPlayer.at(playerId));
        // 每人一份:剔除他人冷却、填本人道具余量(G7)。开局冷却本就是空的,
        // 这里主要是把 self_items 带给客户端,让道具面板一开局就有数
        ::BattleStartS2C personalStart = start;
        RedactStateForViewer(*personalStart.mutable_state(), playerId);
        FillSelfItems(*roomPtr, *personalStart.mutable_state(), playerId);
        PushLobbyAnnouncement(*roomPtr, playerId, routing, BattleClientPlayerNotifyBattleStartMessageId,
                              personalStart);
        // 向玩家所在 scene 确认开局:PREPARING→FIGHTING,作废期限切到本房间的正式 deadline
        // (与 battleTimer 同一个值,scene reaper 与房间强制收尾的时限口径一致)
        SendBattleConfirmedEvent(routing, playerId, battleId, deadlineMs);
    }

    // 确认事件有界周期补发:单次投递丢失/迟到时 scene 仍能在锁保留期内把冻结升级/重建
    roomPtr->confirmResendUntilMs = nowMs + kConfirmResendWindowMs;
    roomPtr->confirmResendTimer.RunEvery(kConfirmResendIntervalSec,
                                         [this, battleId]
                                         { ResendBattleConfirmed(battleId); });

    response.set_adopted_outcome_protocol_version(roomPtr->outcomeProtocol);
    response.set_target_instance_id(roomPtr->targetInstance);
    LOG_INFO << "CreateBattle succeeded: battle_id=" << battleId
             << " players=" << request.players_size()
             << " battle_config_id=" << request.battle_config_id()
             << " match_mode=" << request.match_mode()
             << " deadline_ms=" << deadlineMs
             << " spectate_visibility=" << ::eSpectateVisibility_Name(request.spectate_visibility())
             << " spectate_chat_enabled=" << (request.spectate_chat_enabled() ? "true" : "false")
             << " activity_kind=" << ::eBattleActivityKind_Name(request.activity_context().kind())
             << " activity_id=" << request.activity_context().activity_id()
             << " guild_id=" << request.activity_context().guild_id();
    // 故障演练「建房中」:房间、定时器都已建,开局公告与确认事件已交给 producer,应答还没回(Handle 返回后框架才发)。
    // 只有新建成功的这条路径会到这里;幂等命中与拒绝都在前面返回了。
    if (faultPoint == battle_fault_point::FaultPoint::kCrashBeforeCreateBattleReply)
    {
        battle_fault_point::ExitProcessNow(faultPoint, battleId);
    }
}

void BattleRoomManager::HandleDestroyBattle(const ::DestroyBattleRequest &request)
{
    const auto battleId = request.battle_id();
    // 房间只由 Match 的持久决定收尾。终局原件可能已提交,尚未收到决定不能先把相同对局宣布为作废;
    // 迟到的旧 worker 也不能销毁新 worker 已确认的同一房间。
    // 本检查与下面立墓碑同在 battle 逻辑线程,CreateBattle 不可能插在二者之间。
    if (FindRoom(battleId) != nullptr)
    {
        LOG_INFO << "DestroyBattle ignored: room still exists and only a match decision can end it, battle_id=" << battleId
                 << " reason=" << request.reason();
        return;
    }
    if(!request.placement_operation_id().empty())
    {
        if(!gNode||request.target_instance_id()!=gNode->GetNodeInfo().node_uuid())return;
        const auto old=creationOperations.find(battleId);
        if(old!=creationOperations.end()&&old->second.operationId!=request.placement_operation_id())return;
        auto& operation=creationOperations[battleId];operation.operationId=request.placement_operation_id();operation.aborted=true;
        operation.expiresMs=std::max(operation.expiresMs,CreationNowMs()+360000);
    }
    // 幂等:已销毁/从未建成都视为成功
    LOG_INFO << "DestroyBattle idempotent hit: battle_id=" << battleId
             << " reason=" << request.reason();
}

void BattleRoomManager::HandleQueryBattleCreation(const ::QueryBattleCreationRequest& request,::QueryBattleCreationResponse& response)
{
    if(!gNode||request.target_instance_id()!=gNode->GetNodeInfo().node_uuid()||request.placement_operation_id().empty())return;
    response.set_target_instance_id(gNode->GetNodeInfo().node_uuid());
    const char* secret = std::getenv("MMORPG_MATCH_OUTCOME_SECRET_BATTLE");
    response.set_supported_outcome_protocol_version(OutcomeSigningKeyReady(secret ? secret : "") ? turnbattle::kOutcomeProtocolVersion : 0);
    const auto found=creationOperations.find(request.battle_id());
    if(found==creationOperations.end()){response.set_state(BATTLE_CREATION_ABSENT);return;}
    if(found->second.operationId!=request.placement_operation_id())return;
    const auto* room = FindRoom(request.battle_id());
    if (room != nullptr) response.set_adopted_outcome_protocol_version(room->outcomeProtocol);
    response.set_state(found->second.aborted?BATTLE_CREATION_ABORTED:(room?BATTLE_CREATION_PRESENT:BATTLE_CREATION_ABSENT));
}

bool BattleRoomManager::AcceptsPlacementOperation(uint64_t id,const std::string& operation,const std::string& instance) const
{
    if(operation.empty())return instance.empty()&&!creationOperations.contains(id);
    if(!gNode||instance!=gNode->GetNodeInfo().node_uuid())return false;
    const auto old=creationOperations.find(id);
    return old==creationOperations.end()||old->second.operationId==operation;
}

void BattleRoomManager::HandleSubmitBattleAction(const ::SessionDetails &sessionDetails,
                                                 const ::SubmitBattleActionRequest &request,
                                                 ::SubmitBattleActionResponse &response)
{
    // 权威身份来自已验证的票据(直连面合成的 SessionDetails,turn-based D28),
    // 请求体里没有也不允许有 player_id
    const auto playerId = sessionDetails.player_id();
    if (playerId == 0)
    {
        LOG_WARN << "SubmitBattleAction session has no player identity: session_id=" << sessionDetails.session_id();
        response.mutable_error_message()->set_id(kPlayerNotFoundInSession);
        return;
    }

    auto *room = FindRoom(request.battle_id());
    if (room == nullptr)
    {
        // 常见竞态:战斗刚结束,客户端的行动包晚到
        LOG_DEBUG << "SubmitBattleAction room does not exist: battle_id=" << request.battle_id()
                  << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    // 防串房:battle_id 可被客户端伪造,必须校验参战名单
    if (room->routingByPlayer.find(playerId) == room->routingByPlayer.end())
    {
        LOG_WARN << "SubmitBattleAction player is not in this battle: battle_id=" << request.battle_id()
                 << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    if (TerminalPending(*room)) { response.mutable_error_message()->set_id(kServiceUnavailable); return; }
    const auto commandState = room->engine.BuildStateSnapshot();
    if (!turnbattle::CanCommandBattleActor(commandState, playerId, request))
    {
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }
    const auto actorId = request.actor_id() == 0 ? playerId : request.actor_id();
    // 先查后提交:校验码回给提交者(G2)。原先"一律回 OK"会让玩家点了吃药、
    // 客户端显示成功、回合结算却变成默认普攻,连原因都看不到 —— 玩家资产路径
    // 不许静默降级(AGENTS §11.3)。ValidateAction 零副作用,与 SubmitAction 的
    // 接受条件逐条同源。
    const uint32_t validation = room->engine.ValidateActorAction(playerId, actorId, request.action());
    if (validation != kSuccess)
    {
        LOG_DEBUG << "SubmitBattleAction validation failed: battle_id=" << request.battle_id()
                  << " player_id=" << playerId << " action=" << request.action().action_type()
                  << " code=" << validation;
        // 0 不是任何一个 tip 码(kCommon_errorOK=0),写进去客户端会读成"成功"却没落账。
        // 引擎已把坏表格子转成 kInvalidTableData,这里是最后一道兜底。
        if (validation == 0)
        {
            LOG_ERROR << "SubmitBattleAction validation returned 0(invalid table or engine contract violation): battle_id="
                      << request.battle_id() << " player_id=" << playerId;
        }
        response.mutable_error_message()->set_id(validation != 0 ? validation : kInvalidParameter);
        return;
    }

    // 非法行动引擎不落账,按未提交处理,回合超时的默认普攻兜底(引擎契约)
    const bool allReady = room->engine.SubmitAction(actorId, request.action());
    if (allReady)
    {
        // 全员就绪提前结算,不等 action_deadline。
        // 任何依赖 room 的响应字段都在这一行之前填完:结算可能把房间带进终局提交
        ResolveRound(room->battleId);
    }
}

void BattleRoomManager::HandleGetBattleState(const ::SessionDetails &sessionDetails,
                                             const ::GetBattleStateRequest &request,
                                             ::BattleStateS2C &response)
{
    // 权威身份来自已验证的票据(turn-based D28)。参战者直连就绪后的第一条包就是它
    // (§22 D69:参战者不在握手时推快照,由这里补拉)
    const auto playerId = sessionDetails.player_id();
    auto *room = FindRoom(request.battle_id());
    // 参战者与观众都放行(观众重进观战画面补拉同一份快照,§10.5)
    const bool isMember =
        room != nullptr && playerId != 0 &&
        (room->routingByPlayer.find(playerId) != room->routingByPlayer.end() ||
         room->routingByObserver.find(playerId) != room->routingByObserver.end());
    if (!isMember)
    {
        // 战斗已不存在(结束/作废)或既非参战者也非观众:回默认状态,battle_id 置 0,
        // 客户端据此丢弃本地战斗 UI(重连补拉的失败分支)
        LOG_DEBUG << "GetBattleState room missing or player unrelated: battle_id=" << request.battle_id()
                  << " player_id=" << playerId;
        response.Clear();
        return;
    }

    response = room->pendingVisibleState ? *room->pendingVisibleState : room->engine.BuildStateSnapshot();
    response.set_battle_id(room->battleId);
    // 引擎无时钟,指令起算与截止由节点回填
    response.set_action_window_start_ms(room->actionWindowStartMs);
    response.set_action_deadline_ms(room->actionDeadlineMs);
    // 补拉路径同样要脱敏 + 带本人道具余量(D39:收缩后客户端丢帧只能靠这条补,
    // 只改广播不改这里,重连一次就把对手冷却全看见了)
    const bool isObserver = room->routingByPlayer.find(playerId) == room->routingByPlayer.end();
    if (!isObserver)
    {
        room->engine.MarkPlayerEntered(playerId);
    }
    RedactStateForViewer(response, isObserver ? 0 : playerId);
    if (!isObserver)
    {
        FillSelfItems(*room, response, playerId);
    }
    else
    {
        room->engine.FillPrepStateForViewer(response, 0, room->prepDeadlineMs);
    }
}

void BattleRoomManager::PruneSpectatorOperations(uint64_t now)
{
    // 每次准入/取消最多处理128个过期项，不能每次遍历全部活动观战。
    // 过了 admit_before_ms 后 HandleAddObserver 入口直接拒收、HandleQueryObserver 读 room->observerOperations，
    // 无需继续占表；若只删 spectatorDeadlines 而保留 !cancelled 表项，房间走放弃删房或时钟回拨会永久泄漏。
    for (size_t count = 0; count < 128 && !spectatorDeadlines.empty(); ++count) {
        const auto deadline = spectatorDeadlines.begin();
        if (deadline->first > now) break;
        const auto operation = spectatorOperations.find(deadline->second);
        if (operation != spectatorOperations.end())
            spectatorOperations.erase(operation);
        spectatorDeadlines.erase(deadline);
    }
}
void BattleRoomManager::HandleQueryObserver(const ::QueryObserverRequest &request, ::QueryObserverResponse &response)
{
    if (!gNode || request.target_instance_id() != gNode->GetNodeInfo().node_uuid()
        || request.battle_id() == 0 || request.observer_player_id() == 0
        || !ValidSpectatorOperation(request.spectator_operation_id())) return;
    response.set_spectator_operation_id(request.spectator_operation_id());
    response.set_target_instance_id(request.target_instance_id());
    response.set_state(OBSERVER_ADMISSION_ABSENT);
    if (const auto* room = FindRoom(request.battle_id()); room != nullptr) {
        const auto original = room->observerOperations.find(request.observer_player_id());
        if (original != room->observerOperations.end() && original->second == request.spectator_operation_id()
            && room->routingByObserver.count(request.observer_player_id()) != 0) response.set_state(OBSERVER_ADMISSION_ACTIVE);
    }
}

void BattleRoomManager::HandleAddObserver(const ::AddObserverRequest &request,
                                          ::AddObserverResponse &response)
{
    const auto battleId = request.battle_id();
    const auto observerId = request.observer_player_id();

    const uint64_t now = TimeSystem::NowMillisecondsUTC();
    if (!gNode || request.target_instance_id() != gNode->GetNodeInfo().node_uuid()
        || !ValidSpectatorOperation(request.spectator_operation_id()) || request.admit_before_ms() <= now
        || request.admit_before_ms() - now > 30000 || observerId == 0 || battleId == 0) {
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }
    // 操作表仅本loop拥有；过了原准入截止的Add会在上面拒绝，才可回收该操作墓碑。
    PruneSpectatorOperations(now);
    const auto key = std::make_tuple(battleId, observerId, request.spectator_operation_id());
    const auto canonical = request.SerializeAsString();
    auto operation = spectatorOperations.find(key);
    if (operation != spectatorOperations.end()) {
        if (operation->second.admitBeforeMs != request.admit_before_ms()
            || operation->second.canonicalRequest != canonical) {
            response.mutable_error_message()->set_id(kInvalidParameter);
            return;
        }
        if (operation->second.cancelled) {
            // 同 op、同请求的重放回首次拒绝码:match 的前台请求与后台恢复可能并发发同一个 op,先到的回满员,
            // 后到的若回 kInvalidParameter,这次观战会被永久记成「无法观战」,而不是转中继档。
            const uint32_t firstReject = operation->second.rejectTip;
            response.mutable_error_message()->set_id(firstReject != 0 ? firstReject : kInvalidParameter);
            return;
        }
    } else {
        if (spectatorOperations.size() >= kMaxSpectatorOperations) {
            // 操作墓碑表满是节点级过载保护(表按原准入截止过期回收,稍后重试即可),不是观众席满员,
            // 不能回 kMatchSpectateFull 让客户端误以为这场人满。
            response.mutable_error_message()->set_id(kRateLimitExceeded);
            return;
        }
        operation = spectatorOperations.emplace(key, SpectatorOperation{request.admit_before_ms(), canonical, true}).first;
        spectatorDeadlines.emplace(request.admit_before_ms(), key);
    }
    // 所有失败都封闭原意图；只在完成准入/精确重放的成功分支恢复为active。
    operation->second.cancelled = true;
    // 下面有多个拒绝出口,首次拒绝码在退出时统一记进墓碑。按 key 重查、不握迭代器:拒绝路径上的 RetireObserver 可能已删掉这条墓碑。
    struct FirstRejectRecorder
    {
        std::map<SpectatorKey, SpectatorOperation> &operations;
        const SpectatorKey &key;
        const ::AddObserverResponse &response;
        ~FirstRejectRecorder()
        {
            const auto recorded = operations.find(key);
            if (recorded != operations.end() && recorded->second.cancelled && recorded->second.rejectTip == 0)
            {
                recorded->second.rejectTip = response.error_message().id();
            }
        }
    } recordFirstReject{spectatorOperations, key, response};
    auto *room = FindRoom(battleId);
    if (room == nullptr)
    {
        // kEntityIsNull 是 match 懒剔除 Redis 观战索引的信号(§10.2),别换 tip
        LOG_INFO << "AddObserver room does not exist: battle_id=" << battleId
                 << " observer=" << observerId;
        response.mutable_error_message()->set_id(kEntityIsNull);
        return;
    }

    // fail-closed:落点分配包是大厅公告,观众还没有直连时只能经 Kafka→gate 回落送达;
    // gate_instance_id 缺失会被防僵尸校验丢弃,观众永远拿不到票据、建不了直连,
    // 登记进来也是聋子观众,直接拒绝让 match 重组路由
    if (observerId == 0 || request.routing().gate_instance_id().empty())
    {
        LOG_ERROR << "AddObserver invalid arguments: battle_id=" << battleId
                  << " observer=" << observerId
                  << " gate_instance_id=" << request.routing().gate_instance_id();
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    // 参战者不能观战自己所在的战斗:directConnByPlayer 按 player_id 只有一个槽位,
    // 参战和观战共用,放行会让观战直连顶掉参战直连(D11 互斥的房间侧兜底)
    if (room->routingByPlayer.find(observerId) != room->routingByPlayer.end())
    {
        LOG_WARN << "AddObserver observer is a participant: battle_id=" << battleId
                 << " observer=" << observerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    // 幂等:match gRPC 超时重试命中存量登记。但 match 超时回滚(DEL 观战标记)后
    // 玩家可能换会话重试(重连换 gate/session),存量路由指向的是旧会话:
    // 不比对就重推,落点分配包打到旧会话,新会话永远拿不到票据。
    if (const auto it = room->routingByObserver.find(observerId);
        it != room->routingByObserver.end())
    {
        const auto active = room->observerOperations.find(observerId);
        if (active == room->observerOperations.end() || active->second != request.spectator_operation_id()) {
            response.mutable_error_message()->set_id(kInvalidParameter);
            return;
        }
        const bool sameSession =
            it->second.session_id() == request.routing().session_id() &&
            it->second.gate_node_id() == request.routing().gate_node_id() &&
            it->second.gate_instance_id() == request.routing().gate_instance_id();

        // 两条幂等路径都先重签(turn-based §22 D70 fail-closed)。签不出票 = 这名观众连不上直连、
        // 看不到任何战斗帧;而 match 收到任何错误都会 DEL 观战标记(watchbattlelogic),
        // 房间侧必须同步摘除并关其直连,否则 match 认为他已不在观战、房间里却还挂着他。
        ::BattleAssignedS2C assigned;
        if (!BuildAssignment(*room, observerId, ::BATTLE_TICKET_ROLE_OBSERVER, assigned, request.spectator_operation_id()))
        {
            LOG_ERROR << "metric=battle_ticket_issue_failed battle_id=" << battleId
                      << " player_id=" << observerId << " role=observer"
                      << " path=" << (sameSession ? "idempotent_same_session" : "idempotent_session_changed")
                      << ",spectator ticket signing failed;observer removed and request rejected(kServiceUnavailable)";
            RetireObserver(*room, observerId, "observer_ticket_issue_failed");
            response.mutable_error_message()->set_id(kServiceUnavailable);
            return;
        }

        if (sameSession)
        {
            // 同会话重试:重推落点分配;观战快照是战斗帧,已有活直连时照常直发,
            // 否则丢弃,由客户端建直连时握手快照补上(§22 D69)
            LOG_INFO << "AddObserver idempotent hit;assignment pushed again: battle_id=" << battleId
                     << " observer=" << observerId;
            PushAssignment(*room, observerId, it->second, assigned);
            PushSpectateState(*room, observerId);
            operation->second.cancelled = false;
            return;
        }
        LOG_INFO << "AddObserver idempotent hit but session changed;route refreshed: battle_id=" << battleId
                 << " observer=" << observerId
                 << " old_session_id=" << it->second.session_id()
                 << " new_session_id=" << request.routing().session_id();
        it->second = request.routing();
        room->observerNames[observerId] = request.observer_name();
        // 会话变了 = 旧客户端实例已不在(崩溃 / 换网):它留下的直连很可能半开,内核尚未
        // 感知、connected() 仍为 true,落点分配包会被写进死 socket 而不是回落到新会话。
        // 先关旧直连,让分配包走 Kafka→gate 到新会话;新客户端凭新票重新挂接,
        // 观战首帧随握手下发(§22 D69),这里不推 —— 直连刚关,推了也只会被战斗帧出口丢弃。
        CloseDirectConnectionOf(*room, observerId, "observer_session_changed");
        // 防御性计时:同 op 原件比对(canonicalRequest)已包含 routing,会话变了的同 op 请求在函数开头
        // 就回 kInvalidParameter,本分支在现有契约下走不到,只在以后放宽原件比对时才会生效。
        // 一旦走到:上面已把直连摘出表,旧连接随后的断开回调走 DetachDirectConnection 时什么都摘不到,
        // 不会替它计重连宽限;这里必须自己重新计时,否则新会话一直不来挂接,这个席位就永远不回收。
        StartObserverSeatGrace(*room, observerId, false);
        PushAssignment(*room, observerId, it->second, assigned);
        operation->second.cancelled = false;
        return;
    }

    // 停机排空之后不再接纳新观众(BeginRoomShutdown 置位):房间定时器已停、直连面不再接新连接,接进来的观众永远等不到下一帧,
    // match 还会为它开一份要等实例消失才关得掉的原件。回 kServiceUnavailable(与签不出票同码:match 落 16018、不剔索引);
    // 墓碑沿用上面已封闭的状态,首次拒绝码照常记下。已登记观众的幂等重放在上面照常放行(观战第二轮评审 R2-BATTLE 一般-2)。
    if (spectateAdmissionClosed)
    {
        LOG_INFO << "AddObserver rejected: node is shutting down, battle_id=" << battleId << " observer=" << observerId;
        response.mutable_error_message()->set_id(kServiceUnavailable);
        return;
    }

    // 可见性第二道闸(battle-spectate-tiered-fanout.md §10 第 6 条):match 已按同一份冻结的可见性拦过一道,
    // battle 再拦一次,match 漏判或绕过 match 的 Add 都进不了私密局。默认拒绝:只放行 PUBLIC,未填与 PRIVATE
    // 一样拒。回 kInvalidParameter:房间还在,不能回 kEntityIsNull(match 会懒剔除观战索引);也不是满员
    // (满员会驱动 match 转中继档)。墓碑沿用上面已封闭的状态,同 op 迟到的 Add 不会翻成准入。
    if (room->spectateVisibility != ::SPECTATE_VISIBILITY_PUBLIC)
    {
        LOG_WARN << "AddObserver rejected: battle is not open to spectators, battle_id=" << battleId
                 << " observer=" << observerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    // 席位按名单人数计:名单含已挂直连、待连接(登记后宽限内)与断线宽限中的观众,
    // 后两类到期由 ReclaimExpiredObserverSeats 回收腾位。幂等重放已在上面放行,不受满员影响。
    if (room->routingByObserver.size() >= kMaxObserversPerRoom)
    {
        LOG_INFO << "AddObserver spectator capacity reached: battle_id=" << battleId
                 << " observer=" << observerId << " cap=" << kMaxObserversPerRoom;
        response.mutable_error_message()->set_id(kMatchSpectateFull);
        return;
    }
    // 节点级观众席配额(口径同上按名单人数,跨全部房间求和):观众与参战者共用直连面的连接上限,
    // 全节点观众席封顶在注入的配额。与单房间满员同码,对 match 都是「直连席已满」。
    if (const auto nodeSeats = RegisteredObserverSeats(); nodeSeats >= observerSeatQuota)
    {
        LOG_INFO << "AddObserver node spectator quota reached: battle_id=" << battleId
                 << " observer=" << observerId << " node_observers=" << nodeSeats
                 << " quota=" << observerSeatQuota;
        response.mutable_error_message()->set_id(kMatchSpectateFull);
        return;
    }

    // 观众当天的截止时刻(未成年人;match 从会话记录带来,0 = 不限的人不进表)先于预签落到房间上:票据期限要按它封顶
    // (real-name-anti-addiction.md §5.4)。先清后写:表项只随登记写入、随 RetireObserver 删除,这里不沿用任何旧值。
    room->minorPlayLimits.erase(observerId);
    if (request.minor_play_deadline_ms() != 0)
    {
        room->minorPlayLimits[observerId].deadlineMs = request.minor_play_deadline_ms();
    }

    // fail-closed 预签(turn-based §22 D70):登记之前签票,签不出不登记 ——
    // 观众连不上直连就看不到任何战斗帧,登记进来只会占一个观众名额
    ::BattleAssignedS2C assigned;
    if (!BuildAssignment(*room, observerId, ::BATTLE_TICKET_ROLE_OBSERVER, assigned, request.spectator_operation_id()))
    {
        LOG_ERROR << "metric=battle_ticket_issue_failed battle_id=" << battleId
                  << " player_id=" << observerId << " role=observer path=new"
                  << ",spectator ticket signing failed;spectating rejected(kServiceUnavailable)";
        room->minorPlayLimits.erase(observerId);
        response.mutable_error_message()->set_id(kServiceUnavailable);
        return;
    }

    room->routingByObserver.emplace(observerId, request.routing());
    room->observerNames.emplace(observerId, request.observer_name());
    room->observerOperations.emplace(observerId, request.spectator_operation_id());
    operation->second.cancelled = false;
    // 从登记起计连接宽限:到期仍未挂上直连就回收席位,不让拿了票不来的观众一直占座
    StartObserverSeatGrace(*room, observerId, false);
    if (request.minor_play_deadline_ms() != 0)
    {
        // 未成年观众:到点关他的直连;已到点的下一轮 loop 就记为已截止,他手上的票此刻也已过期
        ArmMinorPlayDeadlineTimer(*room);
    }

    // 只下发落点分配(大厅公告)。观战首帧随直连握手下发(§22 D69 snapshot on connect):
    // 此刻观众一定还没有直连,在这里推首帧只会被战斗帧出口丢弃
    PushAssignment(*room, observerId, request.routing(), assigned);

    LOG_INFO << "AddObserver succeeded: battle_id=" << battleId
             << " observer=" << observerId << " name=" << request.observer_name()
             << " observers=" << room->routingByObserver.size();
}

void BattleRoomManager::HandleRemoveObserver(const ::RemoveObserverRequest &request, ::RemoveObserverResponse &response)
{
    const auto battleId = request.battle_id();
    const auto observerId = request.observer_player_id();

    const uint64_t now = TimeSystem::NowMillisecondsUTC();
    if (!gNode || request.target_instance_id() != gNode->GetNodeInfo().node_uuid()
        || !ValidSpectatorOperation(request.spectator_operation_id()) || request.admit_before_ms() == 0
        || (request.admit_before_ms() > now && request.admit_before_ms() - now > 30000)
        || battleId == 0 || observerId == 0) return;
    PruneSpectatorOperations(now);
    const auto key = std::make_tuple(battleId, observerId, request.spectator_operation_id());
    auto operation = spectatorOperations.find(key);
    if (operation != spectatorOperations.end() && operation->second.admitBeforeMs != request.admit_before_ms()) return;
    if (request.admit_before_ms() > now) {
        if (operation == spectatorOperations.end()) {
            if (spectatorOperations.size() >= kMaxSpectatorOperations) return;
            operation = spectatorOperations.emplace(key, SpectatorOperation{request.admit_before_ms(), {}, true}).first;
            spectatorDeadlines.emplace(request.admit_before_ms(), key);
        }
        operation->second.cancelled = true;
    }
    else if (operation != spectatorOperations.end()) spectatorOperations.erase(operation);
    response.set_cancelled(true);
    response.set_spectator_operation_id(request.spectator_operation_id());
    response.set_target_instance_id(request.target_instance_id());
    auto *room = FindRoom(battleId);
    if (room == nullptr)
    {
        // 幂等:房间已结束时观众早已随 FinishBattle/作废路径清退
        return;
    }
    const auto it = room->routingByObserver.find(observerId);
    const auto active = room->observerOperations.find(observerId);
    if (active == room->observerOperations.end() || active->second != request.spectator_operation_id()) return;
    if (it == room->routingByObserver.end())
    {
        // 原op已精确匹配：同时清掉失败准入遗留的私有槽，旧op不能清新op。
        RetireObserver(*room, observerId, "observer_removed");
        return;
    }

    // 被动清退(去排队互斥等):先告知原因再关直连,客户端据 reason 关观战 UI。
    // 战斗帧只走直连:观众没有直连时不回落,客户端只能靠自身超时 / 直连 FIN 收起观战 UI
    ::SpectateEndS2C end;
    end.set_battle_id(battleId);
    end.set_outcome(::BATTLE_OUTCOME_ONGOING);
    end.set_reason(::SPECTATE_END_REMOVED);
    PushBattleFrame(*room, observerId, BattleClientPlayerNotifySpectateEndMessageId, end);

    // 观众已不在名单,直连没有存在意义;SpectateEnd 已排队,shutdown 让它先 flush
    RetireObserver(*room, observerId, "observer_removed");

    LOG_INFO << "RemoveObserver completed: battle_id=" << battleId
             << " observer=" << observerId << " reason=" << request.reason();
}

void BattleRoomManager::HandleStopWatchBattle(const ::SessionDetails &sessionDetails,
                                              const ::StopWatchBattleRequest &request,
                                              ::StopWatchBattleResponse &response)
{
    // 权威身份来自已验证的票据(请求体里的 battle_id 可伪造,
    // 但只用来查房,身份不经它)
    const auto playerId = sessionDetails.player_id();
    if (playerId == 0)
    {
        LOG_WARN << "StopWatchBattle session has no player identity: session_id=" << sessionDetails.session_id();
        response.mutable_error_message()->set_id(kPlayerNotFoundInSession);
        return;
    }

    auto *room = FindRoom(request.battle_id());
    if (room == nullptr)
    {
        // 幂等:战斗刚结束,退出包晚到,视为成功
        return;
    }
    const auto it = room->routingByObserver.find(playerId);
    if (it == room->routingByObserver.end())
    {
        // 幂等:重复退出/从未观战都回成功
        return;
    }

    // 主动退出不推 SpectateEnd:是客户端自己发起的动作,回包即确认。
    // 退出请求可能就是从这条直连来的,应答由直连面在本函数返回后写出;关闭已推迟到本轮
    // loop 之后(CloseDirectConnectionOf 内部 queueInLoop),应答不会被丢
    RetireObserver(*room, playerId, "stop_watch");

    LOG_INFO << "StopWatchBattle completed: battle_id=" << room->battleId
             << " observer=" << playerId;
}

void BattleRoomManager::HandleSetAutoBattle(const ::SessionDetails &sessionDetails,
                                            const ::SetAutoBattleRequest &request,
                                            ::SetAutoBattleResponse &response)
{
    const auto playerId = sessionDetails.player_id();
    if (playerId == 0)
    {
        LOG_WARN << "SetAutoBattle session has no player identity: session_id=" << sessionDetails.session_id();
        response.mutable_error_message()->set_id(kPlayerNotFoundInSession);
        return;
    }

    auto *room = FindRoom(request.battle_id());
    if (room == nullptr)
    {
        LOG_DEBUG << "SetAutoBattle room does not exist: battle_id=" << request.battle_id()
                  << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    // 防串房/防观众冒充:只有参战者能切自动
    if (room->routingByPlayer.find(playerId) == room->routingByPlayer.end())
    {
        LOG_WARN << "SetAutoBattle player is not in this battle: battle_id=" << request.battle_id()
                 << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    if (TerminalPending(*room)) { response.mutable_error_message()->set_id(kServiceUnavailable); return; }
    // 置位前先采样就绪态,供下方判断本次置位是否触发"未就绪 -> 全员就绪"的翻转
    const bool wasAllReady = room->engine.AllPlayersReady();

    // 未死/未逃等状态校验在引擎内;成功返回 kSuccess,其余为 tip 错误码。
    const uint32_t result = room->engine.SetActorAuto(playerId, request.enabled());
    if (result != kSuccess)
    {
        response.mutable_error_message()->set_id(result);
        return;
    }

    // 问道式两段独立计时(2026-12-24):
    // 1) 已在指令收集阶段(nowMs >= actionWindowStartMs)且本次置位触发"未就绪 -> 全员就绪":立即结算;
    // 2) 仍在播上一回合攻击动画(nowMs < actionWindowStartMs)时点开启自动:绝不提前结算掐断当前攻击动画,
    //    改为等本回合攻击播完后再走 3 秒自动倒计时(kAutoCommandWindowMs);
    // 3) 取消自动把房间从"全员就绪"翻回"未就绪":重装 25s/18s 手动窗口(攻击中仍从演出结束时刻起算)。
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    const uint64_t targetBattleId = room->battleId;
    if (request.enabled() && !wasAllReady && room->engine.AllPlayersReady())
    {
        if (nowMs >= room->actionWindowStartMs)
        {
            ResolveRound(targetBattleId);
            room = FindRoom(targetBattleId);
        }
        else
        {
            RearmCommandWindow(*room, nowMs);
        }
    }
    else if (!request.enabled() && wasAllReady && !room->engine.AllPlayersReady())
    {
        RearmCommandWindow(*room, nowMs);
    }
    if (room != nullptr && !TerminalPending(*room))
    {
        response.set_action_window_start_ms(room->actionWindowStartMs);
        response.set_action_deadline_ms(room->actionDeadlineMs);
    }
}

void BattleRoomManager::HandleSurrenderBattle(const ::SessionDetails &sessionDetails,
                                              const ::SurrenderBattleRequest &request,
                                              ::SurrenderBattleResponse &response)
{
    const auto playerId = sessionDetails.player_id();
    if (playerId == 0)
    {
        LOG_WARN << "SurrenderBattle session has no player identity: session_id=" << sessionDetails.session_id();
        response.mutable_error_message()->set_id(kPlayerNotFoundInSession);
        return;
    }

    auto *room = FindRoom(request.battle_id());
    if (room == nullptr)
    {
        LOG_DEBUG << "SurrenderBattle room does not exist: battle_id=" << request.battle_id()
                  << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    if (room->routingByPlayer.find(playerId) == room->routingByPlayer.end())
    {
        LOG_WARN << "SurrenderBattle player is not in this battle: battle_id=" << request.battle_id()
                 << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    if (TerminalPending(*room))
    {
        response.mutable_error_message()->set_id(kServiceUnavailable);
        return;
    }

    auto visibleBefore = room->engine.BuildStateSnapshot();
    visibleBefore.set_battle_id(room->battleId);

    ::BattleSurrenderVoteState voteState;
    const uint32_t err = room->engine.SubmitSurrenderVote(playerId, request.agree(), &voteState);
    if (err != kSuccess)
    {
        response.mutable_error_message()->set_id(err);
        return;
    }

    *response.mutable_vote_state() = voteState;

    // 仅向投票所属同队成员推送投票变动，对手与观众一律不知情。
    ::SurrenderVoteS2C notify;
    notify.set_battle_id(room->battleId);
    *notify.mutable_vote_state() = voteState;
    for (const auto &[memberId, routing] : room->routingByPlayer)
    {
        (void)routing;
        const auto memberTeam = room->engine.TeamIndexOfPlayer(memberId);
        if (memberTeam.has_value() && *memberTeam == voteState.team_index())
        {
            PushBattleFrame(*room, memberId, BattleClientPlayerNotifySurrenderVoteMessageId, notify);
        }
    }

    const auto outcome = room->engine.Outcome();
    if (outcome != ::BATTLE_OUTCOME_ONGOING)
    {
        if (room->replay)
        {
            auto finalState = room->engine.BuildStateSnapshot();
            finalState.set_battle_id(room->battleId);
            RedactStateForViewer(finalState, 0);
            room->replay->MarkDeadlineDraw(finalState);
        }
        BeginResultCommit(*room, outcome, ::SPECTATE_END_BATTLE_FINISHED,
                          std::nullopt, std::move(visibleBefore));
    }
}

void BattleRoomManager::HandleUpdateBattlePrep(const ::SessionDetails &sessionDetails,
                                               const ::UpdateBattlePrepRequest &request,
                                               ::UpdateBattlePrepResponse &response)
{
    const auto playerId = sessionDetails.player_id();
    if (playerId == 0)
    {
        LOG_WARN << "UpdateBattlePrep session has no player identity: session_id=" << sessionDetails.session_id();
        response.mutable_error_message()->set_id(kPlayerNotFoundInSession);
        return;
    }

    auto *room = FindRoom(request.battle_id());
    if (room == nullptr)
    {
        LOG_DEBUG << "UpdateBattlePrep room does not exist: battle_id=" << request.battle_id()
                  << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    if (room->routingByPlayer.find(playerId) == room->routingByPlayer.end())
    {
        LOG_WARN << "UpdateBattlePrep player is not in this battle: battle_id=" << request.battle_id()
                 << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    if (TerminalPending(*room))
    {
        response.mutable_error_message()->set_id(kServiceUnavailable);
        return;
    }

    room->engine.MarkPlayerEntered(playerId);

    ::BattlePrepState selfPrep;
    const std::vector<uint32_t> bannedSkillIds(request.banned_skill_ids().begin(),
                                               request.banned_skill_ids().end());
    const std::vector<uint32_t> clonedSkillIds(request.cloned_skill_ids().begin(),
                                               request.cloned_skill_ids().end());
    const uint32_t err = room->engine.UpdateBattlePrep(
        playerId, request.selected_seal_id(), request.selected_pet_id(), request.ready(), &selfPrep,
        request.update_banned_skills(), bannedSkillIds,
        request.update_protected_skill(), request.protected_skill_id(),
        request.update_cloned_skills(), clonedSkillIds);
    if (err != kSuccess)
    {
        response.mutable_error_message()->set_id(err);
        return;
    }

    selfPrep.set_deadline_ms(room->prepDeadlineMs);
    *response.mutable_prep_state() = selfPrep;

    if (room->engine.AllPrepPlayersReady())
    {
        FinalizeBattlePrep(room->battleId);
        return;
    }

    // 仅向同队成员推送变阵同步（各自保留本人可选列表 + 共享本队选择），绝不向对手或观众泄密。
    const auto actorTeam = room->engine.TeamIndexOfPlayer(playerId);
    if (!actorTeam.has_value())
    {
        return;
    }
    for (const auto &[memberId, routing] : room->routingByPlayer)
    {
        (void)routing;
        const auto memberTeam = room->engine.TeamIndexOfPlayer(memberId);
        if (!memberTeam.has_value() || *memberTeam != *actorTeam)
        {
            continue;
        }
        ::BattleStateS2C tempState;
        room->engine.FillPrepStateForViewer(tempState, memberId, room->prepDeadlineMs);
        ::BattlePrepUpdateS2C notify;
        notify.set_battle_id(room->battleId);
        *notify.mutable_prep_state() = tempState.prep_state();
        PushBattleFrame(*room, memberId, BattleClientPlayerNotifyBattlePrepUpdateMessageId, notify);
    }
}

void BattleRoomManager::HandleSendBattlePing(const ::SessionDetails &sessionDetails,
                                             const ::SendBattlePingRequest &request,
                                             ::SendBattlePingResponse &response)
{
    const auto playerId = sessionDetails.player_id();
    if (playerId == 0)
    {
        LOG_WARN << "SendBattlePing session has no player identity: session_id=" << sessionDetails.session_id();
        response.mutable_error_message()->set_id(kPlayerNotFoundInSession);
        return;
    }

    auto *room = FindRoom(request.battle_id());
    if (room == nullptr)
    {
        LOG_DEBUG << "SendBattlePing room does not exist: battle_id=" << request.battle_id()
                  << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    if (room->routingByPlayer.find(playerId) == room->routingByPlayer.end())
    {
        LOG_WARN << "SendBattlePing player is not in this battle: battle_id=" << request.battle_id()
                 << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    if (TerminalPending(*room))
    {
        response.mutable_error_message()->set_id(kServiceUnavailable);
        return;
    }

    room->engine.MarkPlayerEntered(playerId);

    ::BattleTacticalPing ping;
    const uint32_t err = room->engine.SubmitBattlePing(
        playerId, request.target_actor_id(), request.kind(), &ping);
    if (err != kSuccess)
    {
        response.mutable_error_message()->set_id(err);
        return;
    }

    *response.mutable_ping() = ping;

    const auto actorTeam = room->engine.TeamIndexOfPlayer(playerId);
    if (!actorTeam.has_value())
    {
        return;
    }
    ::BattlePingS2C notify;
    notify.set_battle_id(room->battleId);
    *notify.mutable_ping() = ping;
    for (const auto &[memberId, routing] : room->routingByPlayer)
    {
        (void)routing;
        const auto memberTeam = room->engine.TeamIndexOfPlayer(memberId);
        if (!memberTeam.has_value() || *memberTeam != *actorTeam)
        {
            continue;
        }
        PushBattleFrame(*room, memberId, BattleClientPlayerNotifyBattlePingMessageId, notify);
    }
}

void BattleRoomManager::ArmPrepTimer(BattleRoom &room)
{
    room.actionDeadlineMs = 0;
    const uint64_t timeoutMs = room.engine.PrepTimeoutMs();
    room.prepDeadlineMs = TimeSystem::NowMillisecondsUTC() + timeoutMs;
    const auto battleId = room.battleId;
    room.prepTimer.RunAfter(static_cast<double>(timeoutMs) / 1000.0,
                            [this, battleId]
                            { FinalizeBattlePrep(battleId); });
}

void BattleRoomManager::FinalizeBattlePrep(const uint64_t battleId)
{
    auto *room = FindRoom(battleId);
    if (room == nullptr || TerminalPending(*room) || !room->engine.IsInPrepPhase())
    {
        return;
    }

    room->prepTimer.Cancel();
    room->prepDeadlineMs = 0;
    if (!room->engine.FinalizePrepPhase())
    {
        return;
    }

    room->engine.RefreshReplayActorBuilds(room->replayActorBuilds);

    ArmRoundTimer(*room);

    ::BattleStartS2C start;
    start.set_battle_id(battleId);
    *start.mutable_state() = room->engine.BuildStateSnapshot();
    start.mutable_state()->set_battle_id(battleId);
    start.mutable_state()->set_action_window_start_ms(room->actionWindowStartMs);
    start.mutable_state()->set_action_deadline_ms(room->actionDeadlineMs);

    if (room->recordReplay && !room->replay)
    {
        ::BattleStateS2C spectatorStart = start.state();
        RedactStateForViewer(spectatorStart, 0);
        room->replay.emplace(
            turnbattle::BattleReplayHeader{battleId, room->matchMode, room->battleConfigId, room->createdAtMs,
                                           turnbattle::BattleTableFingerprint::Current(), room->replayActorBuilds},
            spectatorStart);
    }

    for (const auto &[playerId, routing] : room->routingByPlayer)
    {
        ::BattleStartS2C personalStart = start;
        RedactStateForViewer(*personalStart.mutable_state(), playerId);
        FillSelfItems(*room, *personalStart.mutable_state(), playerId);
        PushLobbyAnnouncement(*room, playerId, routing, BattleClientPlayerNotifyBattleStartMessageId,
                              personalStart);
    }

    if (room->HasSpectateAudience())
    {
        for (const auto &[observerId, routing] : room->routingByObserver)
        {
            (void)routing;
            PushSpectateState(*room, observerId);
        }
        if (!room->relayGates.empty() || room->spectateBroadcast)
        {
            PublishToAllSpectateChannels(*room, BuildSpectateStateFrame(*room), std::chrono::steady_clock::now());
        }
    }

    LOG_INFO << "Battle tactical prep finalized: battle_id=" << battleId
             << " action_deadline_ms=" << room->actionDeadlineMs;
}

void BattleRoomManager::ArmRoundTimer(BattleRoom &room, const uint64_t playbackMs)
{
    // 问道式两段独立计时(2026-12-24 负责人定):
    //   1) 攻击演出阶段 [nowMs, nowMs + playbackMs):按本回合实际事件 1.0x 拍时长独立计时,不扣下一回合指令时间;
    //   2) 指令收集阶段 [actionWindowStartMs, actionDeadlineMs):手动 25s(首领试炼 18s),全员自动留 3s 自动倒计时缓冲。
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    const uint64_t manualWindowMs = room.engine.IsBossTrialBattle()
                                        ? turnbattle::kBossTrialActionTimeoutMs
                                        : turnbattle::kActionTimeoutMs;
    const uint64_t commandWindowMs = room.engine.AllPlayersReady()
                                         ? turnbattle::kAutoCommandWindowMs
                                         : manualWindowMs;
    room.actionWindowStartMs = nowMs + playbackMs;
    room.actionDeadlineMs = room.actionWindowStartMs + commandWindowMs;
    const uint64_t totalWaitMs = playbackMs + commandWindowMs;
    const auto battleId = room.battleId;
    // timer 回调按 battle_id 重查房间:房间可能在窗口内被销毁,不能捕获裸指针
    room.roundTimer.RunAfter(static_cast<double>(totalWaitMs) / 1000.0,
                             [this, battleId]
                             { ResolveRound(battleId); });
}

void BattleRoomManager::RearmCommandWindow(BattleRoom &room, const uint64_t nowMs)
{
    const uint64_t baseStartMs = std::max(nowMs, room.actionWindowStartMs);
    const uint64_t manualWindowMs = room.engine.IsBossTrialBattle()
                                        ? turnbattle::kBossTrialActionTimeoutMs
                                        : turnbattle::kActionTimeoutMs;
    const uint64_t commandWindowMs = room.engine.AllPlayersReady()
                                         ? turnbattle::kAutoCommandWindowMs
                                         : manualWindowMs;
    room.actionWindowStartMs = baseStartMs;
    room.actionDeadlineMs = baseStartMs + commandWindowMs;
    const uint64_t waitMs = room.actionDeadlineMs - nowMs;
    const auto battleId = room.battleId;
    room.roundTimer.Cancel();
    room.roundTimer.RunAfter(static_cast<double>(waitMs) / 1000.0,
                             [this, battleId]
                             { ResolveRound(battleId); });
}

void BattleRoomManager::SetPveLlmDirector(std::shared_ptr<battle_ai::PveLlmDirector> director)
{
    if (pveLlmDirector && pveLlmDirector != director)
    {
        pveLlmDirector->Stop();
    }
    pveLlmDirector = std::move(director);
}

void BattleRoomManager::MaybeRequestSlowBrainAdvice(BattleRoom &room)
{
    if (!pveLlmDirector || !pveLlmDirector->IsEnabled() || TerminalPending(room) ||
        !room.engine.HasMonsterAiControllers())
    {
        return;
    }
    const auto summary = room.engine.BuildMonsterAiTacticalSummary();
    if (!summary.has_value())
    {
        return;
    }
    if (!pveLlmDirector->ShouldTriggerForRound(summary->roundIndex, summary->bossPhase,
                                               room.lastSlowBrainRound, room.lastSlowBrainPhase))
    {
        return;
    }
    auto onApply = [weakMgr = WeakSelf()](const uint64_t targetBattleId,
                                          const turnbattle::MonsterAiDirectorDirective &directive) -> bool
    {
        const auto mgr = weakMgr.lock();
        if (!mgr)
        {
            return false;
        }
        auto *activeRoom = mgr->FindRoom(targetBattleId);
        if (activeRoom == nullptr || BattleRoomManager::TerminalPending(*activeRoom))
        {
            return false;
        }
        return activeRoom->engine.ApplyMonsterAiDirectorDirective(directive);
    };
    if (pveLlmDirector->RequestAdvice(*summary, std::move(onApply)))
    {
        room.lastSlowBrainRound = summary->roundIndex;
        room.lastSlowBrainPhase = summary->bossPhase;
    }
}

void BattleRoomManager::ResolveRound(const uint64_t battleId)
{
    auto *room = FindRoom(battleId);
    if (room == nullptr)
    {
        return;
    }
    if (TerminalPending(*room)) return;
    auto visibleBefore = room->engine.BuildStateSnapshot();
    visibleBefore.set_battle_id(battleId);

    // 全员就绪提前结算时,回合 timer 还挂着,先取消防止双重结算
    room->roundTimer.Cancel();

    ::TurnResultS2C result = room->engine.ResolveCurrentRound();
    const auto outcome = room->engine.Outcome();

    if (outcome == ::BATTLE_OUTCOME_ONGOING)
    {
        // 本回合攻击演出单独计时,下一回合指令收集从演出结束后独立起算
        ArmRoundTimer(*room, turnbattle::TurnBattleEngine::EstimateTurnPlaybackMs(result));
        MaybeRequestSlowBrainAdvice(*room);
        result.mutable_state()->set_action_window_start_ms(room->actionWindowStartMs);
        result.mutable_state()->set_action_deadline_ms(room->actionDeadlineMs);
    }
    else
    {
        room->actionWindowStartMs = 0;
        room->actionDeadlineMs = 0;
        result.mutable_state()->set_action_window_start_ms(0);
        result.mutable_state()->set_action_deadline_ms(0);
    }
    result.set_battle_id(battleId);
    result.mutable_state()->set_battle_id(battleId);
    // 出手序透传(表现规格 D3):引擎按速度排定的 actor_id 序,含本回合被跳过者,
    // 客户端据此播"行动预告条";参战者与观众收同一份 payload
    result.clear_action_order();
    for (const auto actorId : room->engine.LastActionOrder())
    {
        result.add_action_order(actorId);
    }
    // 战报回放:每一回合都录,包括分出胜负的最后一回合(它等 COMPLETE 之后才公布,战报本来也只在 COMPLETE 之后可见)。
    RecordReplayRound(*room, result);

    // 分出胜负:最后一回合帧连同终局一起等 Match 的持久决定,不提前公布。
    if (outcome != ::BATTLE_OUTCOME_ONGOING)
    {
        BeginResultCommit(*room, outcome, ::SPECTATE_END_BATTLE_FINISHED,
                          std::move(result), std::move(visibleBefore));
        return;
    }
    BroadcastTurnResult(*room, result);
}

void BattleRoomManager::OnBattleDeadline(const uint64_t battleId)
{
    auto *room = FindRoom(battleId);
    if (room == nullptr)
    {
        return;
    }
    if (TerminalPending(*room)) return;

    // 整场 deadline 打满仍未分出胜负:强制平局收尾(battle_node.proto 契约)。
    // 引擎无"强制终局"接口,由节点在结算数据上盖平局章。
    auto outcome = room->engine.Outcome();
    if (outcome == ::BATTLE_OUTCOME_ONGOING)
    {
        outcome = ::BATTLE_OUTCOME_DRAW;
    }
    LOG_WARN << "Battle duration limit reached;forcing completion: battle_id=" << battleId
             << " outcome=" << ::eBattleOutcome_Name(outcome);

    room->prepTimer.Cancel();
    room->prepDeadlineMs = 0;
    room->roundTimer.Cancel();
    // 战报回放:强制判平没有最后一回合帧,记下这一刻的状态(观众版)与结束原因。
    if (room->replay)
    {
        auto finalState = room->engine.BuildStateSnapshot();
        finalState.set_battle_id(battleId);
        RedactStateForViewer(finalState, 0);
        room->replay->MarkDeadlineDraw(finalState);
    }
    // 观众侧 deadline 强制收尾归 ABORTED(player_battle.proto 枚举注释口径);
    // outcome 带上强制盖章结果,观众端可与参战者的平局结算对齐展示
    BeginResultCommit(*room, outcome, ::SPECTATE_END_BATTLE_ABORTED,
                      std::nullopt, room->engine.BuildStateSnapshot());
}

void BattleRoomManager::ResendBattleConfirmed(const uint64_t battleId)
{
    auto *room = FindRoom(battleId);
    if (room == nullptr)
    {
        return;
    }
    const auto nowMs = TimeSystem::NowMillisecondsUTC();
    if (nowMs >= room->confirmResendUntilMs)
    {
        // 窗口已过:scene 侧锁也已过期,再补发无意义,停表
        room->confirmResendTimer.Cancel();
        return;
    }
    for (const auto &[playerId, routing] : room->routingByPlayer)
    {
        SendBattleConfirmedEvent(routing, playerId, battleId, room->deadlineMs);
    }
    LOG_INFO << "BattleConfirmedEvent periodic resend: battle_id=" << battleId
             << " players=" << room->routingByPlayer.size()
             << " remain_ms=" << (room->confirmResendUntilMs - nowMs);
}

contracts::kafka::BattleResultEvent BattleRoomManager::BuildResult(const BattleRoom& room, const ::eBattleOutcome outcome) const
{
    contracts::kafka::BattleResultEvent event;
    event.set_battle_id(room.battleId);
    event.set_match_mode(room.matchMode);
    event.set_battle_config_id(room.battleConfigId);
    event.set_outcome(outcome);
    event.set_winner_team_index(outcome == ::BATTLE_OUTCOME_SIDE_B_WIN ? 1u : 0u);
    std::map<uint32_t, std::vector<uint64_t>> teams;
    std::vector<uint64_t> fled, dead;
    std::vector<::BattleSettlementData> settlements;
    for (const auto& [playerId, routing] : room.routingByPlayer)
    {
        auto settlement = room.engine.BuildSettlement(playerId);
        teams[settlement.player_team_index()].push_back(playerId);
        event.set_total_rounds(settlement.total_rounds());
        if (settlement.fled()) fled.push_back(playerId);
        if (settlement.is_dead()) dead.push_back(playerId);
        settlements.push_back(std::move(settlement));
    }
    for (const auto& [teamIndex, players] : teams)
    {
        auto* team = event.add_teams();
        team->set_team_index(teamIndex);
        for (const auto player : players) team->add_player_ids(player);
    }
    event.set_finished_at_ms(TimeSystem::NowMillisecondsUTC());
    if (room.rankedContext.season_id() != 0)
    {
        *event.mutable_ranked_context() = room.rankedContext;
    }
    if (room.hasJianghuDuelContext)
    {
        *event.mutable_jianghu_duel_context() = room.jianghuDuelContext;
    }
    for (const auto& [playerId, routing] : room.routingByPlayer)
    {
        (void)routing;
        *event.add_participation_facts() = room.engine.BuildParticipationFact(playerId);
    }
    turnbattle::FillBattleResultActivityFields(room.activityContext, std::move(fled), std::move(dead), event);
    if (!turnbattle::FreezeBattleSettlementSource(event, std::move(settlements)))
    {
        ++eventCounters.settlementSourceInvalid;
        LOG_ERROR << "metric=battle_settlement_source_invalid;terminal remains unknown";
    }
    return event;
}

::match::CommitBattleOutcomeRequest BattleRoomManager::BuildOutcomeRequest(
    const BattleRoom &room, std::string rawResultPayload, std::optional<::BattleReplayEnvelope> replay)
{
    ::match::CommitBattleOutcomeRequest request;
    request.set_battle_id(room.battleId);
    request.set_placement_operation_id(room.placementOperation);
    request.set_target_instance_id(room.targetInstance);
    request.set_raw_result_payload(std::move(rawResultPayload));
    if (replay)
    {
        *request.mutable_replay() = std::move(*replay);
    }
    return request;
}

void BattleRoomManager::RecordReplayRound(BattleRoom &room, const ::TurnResultS2C &result) const
{
    if (!room.replay)
    {
        return;
    }
    // 与观众收到的同一份脱敏(BroadcastTurnResult 的观众版):不带任何人的冷却、道具余量与装备概率。
    ::TurnResultS2C spectate = result;
    RedactStateForViewer(*spectate.mutable_state(), 0);
    room.replay->AddRound(spectate);
}

void BattleRoomManager::BeginResultCommit(BattleRoom& room, const ::eBattleOutcome outcome,
    const ::eSpectateEndReason reason, std::optional<::TurnResultS2C> finalTurn, ::BattleStateS2C visibleBefore)
{
    if (TerminalPending(room)) return;
    room.prepTimer.Cancel(); room.prepDeadlineMs = 0;
    room.roundTimer.Cancel(); room.battleTimer.Cancel(); room.confirmResendTimer.Cancel();
    room.actionWindowStartMs = 0;
    room.actionDeadlineMs = 0;
    visibleBefore.set_battle_id(room.battleId);
    visibleBefore.set_action_window_start_ms(0);
    visibleBefore.set_action_deadline_ms(0);
    room.pendingVisibleState = std::move(visibleBefore);
    room.pendingFinalTurn = std::move(finalTurn); room.pendingSpectateReason = reason;
    room.outcomePending = true;
    room.outcomeSince = std::chrono::steady_clock::now();
    room.pendingResult = BuildResult(room, outcome);
    std::string rawResultPayload;
    // 原终局只计算一次；未知回执不允许重新取掉落、时间或目标UUID。
    if (room.pendingResult.settlement_format_version() != 1 ||
        !room.pendingResult.SerializeToString(&rawResultPayload) || rawResultPayload.empty()) {
        room.outcomeExhausted = true;
        LOG_ERROR << "metric=battle_sql_outcome_source_invalid;terminal remains unknown";
        // 这间房留在节点上排不空,周期提醒要靠滞留定时器(2026-10-22 评审补)。
        EnsureStuckRoomReporter();
        return;
    }
    // 战报回放与终局原件一起冻结,只算一次:重放时逐字节相同,摘要与签名都覆盖它(battle-report-replay.md BR-4、§6.3)。
    // 冻结失败(压缩失败、超上限)只让这一局没有回放,终局照常提交。
    std::optional<::BattleReplayEnvelope> outcomeReplay;
    if (room.replay)
    {
        outcomeReplay = room.replay->Freeze(room.pendingResult.outcome(), room.pendingResult.total_rounds(),
                                            room.pendingResult.finished_at_ms());
        room.replay.reset();
    }
    auto original = BuildOutcomeRequest(room, std::move(rawResultPayload), std::move(outcomeReplay));
    room.outcomeRequestDigest = service_call_auth::Digest(original);
    if (room.outcomeRequestDigest.empty()) { room.outcomeExhausted = true; EnsureStuckRoomReporter(); return; }
    room.frozenOutcomeRequest = std::move(original);
    sqlOutcomeRooms.insert(room.battleId);
    if (!sqlOutcomeTimer.IsActive()) sqlOutcomeTimer.RunEvery(1.0, [weak = WeakSelf()] {
        if (const auto self = weak.lock()) self->PumpSqlOutcomes();
    });
    PumpSqlOutcomes();
}

void BattleRoomManager::PumpSqlOutcomes()
{
    if (outcomeStopping) return;
    const auto now = std::chrono::steady_clock::now();
    // 第一遍:按冻结时长推进每局的重放阶段,收集这一拍到期(不在途、已到下次尝试时刻)的房间。放弃 / 越界只看时长,
    // 与此刻能不能发无关,所以每拍都要走完这一遍:要是没有能发的通道就整轮跳过,match 长期不可达时房间永远走不到放弃
    // 那一步(2026-11-05 第二轮评审)。按 (下次尝试时刻, battle_id) 记下,第二遍超出每拍上限时最早到期的先发。
    std::vector<std::pair<std::chrono::steady_clock::time_point, uint64_t>> due;
    const std::vector<uint64_t> ids(sqlOutcomeRooms.begin(), sqlOutcomeRooms.end());
    for (const auto battleId : ids) {
        auto* room = FindRoom(battleId);
        if (!room || !room->outcomePending) { sqlOutcomeRooms.erase(battleId); continue; }
        // 三段节奏见 result_commit.h 的 SqlOutcomeRetryInterval 说明(2026-10-30):快速重放 → 越界后慢速重放 → 上限后本地删房。
        const auto sinceFrozen = now - room->outcomeSince;
        if (turnbattle::SqlOutcomeReplayAbandoned(sinceFrozen)) {
            // 越界后又慢速重放满 kSqlOutcomeSlowReplaySpan 仍无决定(Match 长期不可达):本地删房。这不是 ABORT,
            // 不发布任何终局;终局仍由 Match 凭持久原件恢复裁决。在途回包到来时 FindRoom 落空,直接丢弃。
            LOG_ERROR << "metric=battle_sql_outcome_abandoned battle_id=" << battleId << " attempts=" << room->outcomeAttempt
                      << ",no SQL decision long after the replay span;room erased locally, match decides from its persisted original";
            CloseDirectConnections(*room, "sql_outcome_abandoned");
            sqlOutcomeRooms.erase(battleId);
            EraseRoom(battleId);
            continue;
        }
        if (!room->outcomeExhausted && turnbattle::SqlOutcomeSpanExceeded(sinceFrozen)) {
            // 快速重放跨度用尽不是 ABORT:保留冻结可见状态,转为慢速重放(不再移出待提交集合,否则房间永远留在节点上)。
            // Match 对同一原件按持久决定幂等回放,到权威截止后的 ABORT 也由 Match 自己落,慢速重放迟早拿到决定。
            room->outcomeExhausted = true;
            LOG_ERROR << "metric=battle_sql_outcome_unconfirmed battle_id=" << battleId;
            // 之后由滞留定时器每 60s 报 sql_unconfirmed=(ReportStuckOutcomeRooms,2026-10-22 评审补)。
            EnsureStuckRoomReporter();
        }
        if (room->outcomeInFlight || now < room->nextOutcomeAttempt) continue;
        due.emplace_back(room->nextOutcomeAttempt, battleId);
    }
    if (sqlOutcomeRooms.empty()) sqlOutcomeTimer.Cancel();
    if (due.empty()) return;

    // 第二遍:发。缺密钥、此刻没有能发的 match 通道都不算一次尝试、不推后,下一拍(1s)再试;只有真正发出才推后
    // (2026-11-05 修复,r2-battle#2 评审)。原来一进来就推后 5s:停机补提交时 match 通道恰好还在 CONNECTING
    // (GetState(true) 才刚触发连接),几百毫秒后就绪也要白等 5s,15s 排空预算里只够发 1~2 次。
    // 2026-12-11 起 IDLE / CONNECTING 的通道也算能发(调用排在通道上连上即发,见 PickSqlOutcomeSend),这种情形当拍就发出。
    // 能发的 match 副本每拍只挑一次,每局再从中随机选一个(第二轮评审:原来每局各扫一遍 match 注册表)。
    const char* rawSecret = std::getenv("MMORPG_MATCH_OUTCOME_SECRET_BATTLE");
    const std::string_view secret = rawSecret ? rawSecret : "";
    if (!OutcomeSigningKeyReady(secret)) return;
    const auto sendOutcome = PickSqlOutcomeSend();
    if (!sendOutcome) return;
    // 每拍至多发 sqlOutcomeSendsPerPump_ 局,最早到期的先发(从没发过的到期时刻是初值,排最前),其余留到下一拍
    // (第二轮评审补)。不设上限时,match 全部不可达期间积下的终局会在恢复后第一拍一起发出,多个 battle 副本同时打向
    // 刚恢复的 match;发出的局各按发送时刻推后,之后的重放也就错开在不同的拍上。
    // 停机排空窗口内不设上限:预算内拿不到决定的局会在截止后整局作废,突发只来自正在停机的副本。
    if (!outcomeShutdownFlush && due.size() > sqlOutcomeSendsPerPump) {
        const auto keep = due.begin() + static_cast<std::ptrdiff_t>(sqlOutcomeSendsPerPump);
        std::partial_sort(due.begin(), keep, due.end());
        due.erase(keep, due.end());
    }
    for (const auto& entry : due) {
        // 按 id 重查:前面一局的回复即使在发送栈内到达,删掉的也只是那一局自己。
        if (auto* room = FindRoom(entry.second); room != nullptr) SendSqlOutcome(*room, sendOutcome, secret, now);
    }
}

void BattleRoomManager::SendSqlOutcome(BattleRoom &room, const SqlOutcomeSend &sendOutcome, const std::string_view secret,
                                       const std::chrono::steady_clock::time_point now)
{
    constexpr std::string_view method = "/match.MatchInternal/CommitBattleOutcome";
    // 下面任何一步没走到真正发出(原件缺字段、次数用尽、签不出),都不推后下次尝试(见 PumpSqlOutcomes)。
    if (room.targetInstance.empty() || room.placementOperation.empty() ||
        !room.frozenOutcomeRequest || room.outcomeRequestDigest.empty()) return;
    if (room.outcomeAttempt == std::numeric_limits<uint64_t>::max()) return;
    const auto battleId = room.battleId;
    auto& request = *room.frozenOutcomeRequest;
    // 冻结原件除 auth 外永不修改:重放按冻结摘要直接签发,避免循环线程上重复拷贝与哈希整份回放正文(§6.3)。
    if (!service_call_auth::SignForDigest(method, room.outcomeRequestDigest, *request.mutable_auth(), "battle", secret,
                                          TimeSystem::NowMillisecondsUTC())) return;
    const auto attempt = ++room.outcomeAttempt;
    const auto op = room.placementOperation, instance = room.targetInstance, digest = room.outcomeRequestDigest;
    // 在途状态与下次尝试时刻都在发送之前记好;发送之后不再碰 room,回复只按 battle_id 重查房间。
    room.outcomeInFlight = true;
    // 停机排空窗口内要补提交的局不推后(2026-11-05 第二轮评审补):在途闸挡住重复发送,这次没拿到决定(失败或 UNKNOWN)
    // 就在下一拍换一个能发的副本重发,每局每秒至多一次,有界于 Node 的排空预算。match 副本滚动重启时回 GOAWAY /
    // UNAVAILABLE 很快,按 5s 推后会在 15s 预算里白等。窗口外按 SqlOutcomeRetryInterval 推后。
    const bool shutdownFlush = outcomeShutdownFlush &&
        turnbattle::NeedsShutdownOutcomeFlush(room.outcomePending, room.outcomeComplete, room.outcomeExhausted);
    room.nextOutcomeAttempt = shutdownFlush ? now : now + turnbattle::SqlOutcomeRetryInterval(room.outcomeExhausted);
    sendOutcome(request,
        [weak = WeakSelf(), battleId, attempt, op, instance, digest](const GrpcCallOutcome& outcome,
            const match::CommitBattleOutcomeResponse* reply) {
            const auto self = weak.lock();
            if (!self) return;
            if (self->outcomeStopping) {
                LOG_INFO << "event=battle_outcome_reply_after_stop battle_id=" << battleId
                         << " attempt=" << attempt << " code=" << outcome.code
                         << " reply_present=" << (reply != nullptr)
                         << " digest_matches=" << (reply && reply->request_digest() == digest);
                return;
            }
            auto* current = self->FindRoom(battleId);
            if (!current || !current->outcomePending || current->outcomeAttempt != attempt ||
                current->placementOperation != op || current->targetInstance != instance ||
                current->outcomeRequestDigest != digest) return;
            current->outcomeInFlight = false;
            const char* key = std::getenv("MMORPG_MATCH_OUTCOME_SECRET_BATTLE");
            if (!outcome.ok() || !reply || !key || reply->request_digest() != digest ||
                !service_call_auth::Verify("/match.MatchInternal/CommitBattleOutcome/reply", *reply,
                    reply->auth(), "match", key, TimeSystem::NowMillisecondsUTC())) return;
            if (reply->decision() == match::BATTLE_OUTCOME_DECISION_COMPLETE) {
                self->OnSqlOutcomeComplete(*current);
            } else if (reply->decision() == match::BATTLE_OUTCOME_DECISION_ABORT) {
                self->OnSqlOutcomeAbort(*current);
            } // UNKNOWN只重放同件。
        });
}

BattleRoomManager::SqlOutcomeSend BattleRoomManager::PickSqlOutcomeSend()
{
    if (sqlOutcomeRoute) return sqlOutcomeRoute();
    auto& registry = tlsNodeContextManager.GetRegistry(common::base::MatchNodeService);
    // SendableGrpcNodes:有 READY 只挑 READY,没有再挑 IDLE / CONNECTING(调用排在通道上连上即发),TRANSIENT_FAILURE 不挑。
    // 不只认 READY:match 换连接(MaxConnectionAge 约 15 分钟)后通道回 IDLE,只认 READY 时那一拍白白跳过;顺带的
    // GetState(true) 把 IDLE 通道踢去重连。
    auto sendable = SendableGrpcNodes(registry);
    if (sendable.empty()) return {};
    // 与收件箱同样在能发的候选里随机选择:每局各自随机选一个副本,跨Match副本仍只重放同一SQL原件,不固定首个实例。
    return [&registry, sendable = std::move(sendable)](const match::CommitBattleOutcomeRequest& request,
                                                       GrpcDone<match::CommitBattleOutcomeResponse> done) {
        const auto target = sendable[tlsRandom.Rand<std::size_t>(0, sendable.size() - 1)];
        match::SendMatchInternalCommitBattleOutcome(registry, target, request, std::move(done));
    };
}

void BattleRoomManager::OnSqlOutcomeComplete(BattleRoom &room)
{
    room.outcomeComplete = true;
    if (!FinishBattle(room)) return;
    RetireSqlOutcomeRoom(room.battleId);
}

void BattleRoomManager::OnSqlOutcomeAbort(BattleRoom &room)
{
    // 唯有Match持久ABORT才可宣布作废，绝不生成任何个人效果/来源。
    NotifySpectateEndAndClose(room, ::SPECTATE_END_BATTLE_ABORTED, ::BATTLE_OUTCOME_ONGOING);
    CloseDirectConnections(room, "sql_aborted");
    RetireSqlOutcomeRoom(room.battleId);
}

void BattleRoomManager::RetireSqlOutcomeRoom(const uint64_t battleId)
{
    sqlOutcomeRooms.erase(battleId);
    EraseRoom(battleId);
    if (sqlOutcomeRooms.empty()) sqlOutcomeTimer.Cancel();
}

bool BattleRoomManager::FinishBattle(BattleRoom &room)
{
    if (!room.outcomeComplete) return false;
    room.prepTimer.Cancel();
    room.prepDeadlineMs = 0;
    room.roundTimer.Cancel();
    room.battleTimer.Cancel();
    room.confirmResendTimer.Cancel();

    // 已确认的完整来源是唯一的终局原件；不得在决定之后再次计算掉落或终值。
    const auto &result = room.pendingResult;
    std::set<uint64_t> settled;
    for (const auto& settlement : result.settlements()) settled.insert(settlement.player_id());
    if (settled.size() != room.routingByPlayer.size())
    {
        ++eventCounters.settlementSourceMissing;
        LOG_ERROR << "metric=battle_settlement_source_missing;no terminal dispatched";
        return false;
    }
    for (const auto& [playerId, routing] : room.routingByPlayer)
        if (!settled.contains(playerId))
        {
            ++eventCounters.settlementSourceMemberMismatch;
            LOG_ERROR << "metric=battle_settlement_source_member_mismatch;no terminal dispatched";
            return false;
        }
    if (room.pendingFinalTurn) BroadcastTurnResult(room, *room.pendingFinalTurn);

    // 个人 BattleEndS2C 与资产可见性只由 Scene 在同 snapshot 双 SQL 确认之后通知;Battle 只发布公共终局帧。
    NotifySpectateEndAndClose(room, room.pendingSpectateReason, result.outcome());
    // 终局包已全部排队,直连从此没有存在意义:shutdown 让它们先 flush 再 FIN(D23)
    CloseDirectConnections(room, "battle_finished");

    LOG_INFO << "Battle ended: battle_id=" << room.battleId
             << " outcome=" << ::eBattleOutcome_Name(result.outcome())
             << " players=" << room.routingByPlayer.size()
             << " teams=" << result.teams_size()
             << " total_rounds=" << result.total_rounds()
             << " fled=" << result.fled_player_ids_size()
             << " dead=" << result.dead_player_ids_size()
             << " activity_kind=" << ::eBattleActivityKind_Name(room.activityContext.kind());
    return true;
}

void BattleRoomManager::BroadcastTurnResult(const BattleRoom &room, const ::TurnResultS2C &result)
{
    // 战斗帧只走直连(turn-based §22 D68):每玩家一条,同一条 TCP 连接天然保证
    // TurnResult 先于随后的 BattleEnd;没有活直连的玩家这一帧直接丢弃,直连就绪后 GetBattleState 补拉。
    // 每人一份拷贝:事件流(events/action_order)人人相同,只有 state 按视角裁剪(G7)。
    // 本来就是每个收信人各序列化一次,这里只多一次消息对象拷贝。
    for (const auto &[playerId, routing] : room.routingByPlayer)
    {
        ::TurnResultS2C personal = result;
        RedactStateForViewer(*personal.mutable_state(), playerId);
        FillSelfItems(room, *personal.mutable_state(), playerId);
        PushBattleFrame(room, playerId, BattleClientPlayerNotifyTurnResultMessageId, personal);
    }
    // 观众版只做一份(全员冷却都剔除、不带任何人的道具余量),消息号不同
    //(D8:客户端观战/参战两套状态机互不干扰);观众帧与收信人无关,同一份信封写给 L0 观众与中继 / 广播通道
    if (room.HasSpectateAudience())
    {
        ::TurnResultS2C spectate = result;
        RedactStateForViewer(*spectate.mutable_state(), 0);
        const auto envelope = ClientEnvelope(BattleClientPlayerNotifySpectateTurnResultMessageId, spectate);
        PushSpectatorFrame(room, envelope);
        PublishSpectateTurn(room, result.round_index(), envelope);
    }
}

void BattleRoomManager::RedactStateForViewer(::BattleStateS2C &state,
                                             const uint64_t viewerPlayerId) const
{
    // 道具余量是私有信息:统一在这里清掉,再由 FillSelfItems 只给本人回填。
    // 不依赖"BuildStateSnapshot 恰好不填 self_items"这一外部事实 —— 那是别处的实现细节。
    state.clear_self_items();
    state.clear_surrender_vote();
    state.clear_prep_state();
    state.clear_team_pings();
    state.clear_self_standby_pets();
    state.clear_self_summon_pet_remaining();
    // 战斗类属性(装备带来的必杀 / 连击 / 反击 / 反震 / 抗性概率)只供引擎判定:不分视角全员清掉,
    // 自己的看属性面板(equipment-attributes.md §4.5)。所有出站状态(开战包 / 回合结果 / 补拉 /
    // 观战首帧)都经过本函数,新增下发路径必须同样先过这里。
    turnbattle::TurnBattleEngine::StripEngineOnlyState(state);
    for (auto &actor : *state.mutable_actors())
    {
        // "自己的单位" = 本人 + 本人的宝宝(宝宝 actor_id 是局内号,归属看 owner_player_id)
        const bool isOwn = viewerPlayerId != 0 &&
                           (actor.actor_id() == viewerPlayerId ||
                            actor.owner_player_id() == viewerPlayerId);
        if (!isOwn)
        {
            actor.clear_skill_cooldown_rounds();
            // 被动 / 追击 / 开场技能清单只给本人与本人宝宝(技能面板只读展示用)
            actor.clear_runtime_skills();
            // 技能生效等级是配装强度,客户端只需要自己的;战报公开配装摘要也只列技能、不列等级
            actor.clear_skill_ranks();
        }
        // 逐技能禁用原因一律先清,再由 FillSelfItems 只给本人回填(与 self_items 同口径)
        actor.clear_skill_block_reasons();
        // 人物装备、被动和临时修正明细只给本人，队友、对手及录像/观战一律不下发。
        if (viewerPlayerId == 0 || actor.actor_id() != viewerPlayerId) actor.clear_support_effects();
    }
}

void BattleRoomManager::FillSelfItems(const BattleRoom &room, ::BattleStateS2C &state,
                                      const uint64_t viewerPlayerId) const
{
    state.clear_self_items();
    state.clear_surrender_vote();
    state.clear_prep_state();
    state.clear_team_pings();
    state.clear_self_standby_pets();
    state.clear_self_summon_pet_remaining();
    if (viewerPlayerId == 0)
    {
        return;
    }
    for (const auto &item : room.engine.SelfItems(viewerPlayerId))
    {
        *state.add_self_items() = item;
    }
    room.engine.FillSurrenderVoteForViewer(state, viewerPlayerId);
    room.engine.FillPrepStateForViewer(state, viewerPlayerId, room.prepDeadlineMs);
    room.engine.FillTeamPingsForViewer(state, viewerPlayerId);
    room.engine.FillSummonStateForViewer(state, viewerPlayerId);
    room.engine.FillSkillCastStateForViewer(state, viewerPlayerId);
}

::SpectateStateS2C BattleRoomManager::BuildSpectatorState(const BattleRoom &room, const uint32_t observerCount) const
{
    ::SpectateStateS2C state;
    *state.mutable_state() = room.pendingVisibleState ? *room.pendingVisibleState : room.engine.BuildStateSnapshot();
    state.mutable_state()->set_battle_id(room.battleId);
    // 引擎无时钟,行动截止由节点按房间 timer 回填(与参战者首帧同口径)
    state.mutable_state()->set_action_window_start_ms(room.actionWindowStartMs);
    state.mutable_state()->set_action_deadline_ms(room.actionDeadlineMs);
    // 观众视角:全员冷却剔除,不带任何人的道具余量(G7)
    RedactStateForViewer(*state.mutable_state(), 0);
    if (!room.pendingVisibleState)
    {
        room.engine.FillPrepStateForViewer(*state.mutable_state(), 0, room.prepDeadlineMs);
    }
    state.set_observer_count(observerCount);
    return state;
}

void BattleRoomManager::PushSpectateState(const BattleRoom &room, const uint64_t observerId) const
{
    // 只数有活直连的观众:待连接 / 断线宽限中的席位不算"正在看"(满员判定另按名单人数)
    PushBattleFrame(room, observerId, BattleClientPlayerNotifySpectateStateMessageId,
                    BuildSpectatorState(room, LiveObserverCount(room)));
}

uint32_t BattleRoomManager::LiveObserverCount(const BattleRoom &room) const
{
    uint32_t count = 0;
    for (const auto &[observerId, routing] : room.routingByObserver)
    {
        if (LiveDirectConnOf(room, observerId) != nullptr)
        {
            ++count;
        }
    }
    return count;
}

size_t BattleRoomManager::RegisteredObserverSeats() const
{
    size_t seats = 0;
    for (const auto battleId : rooms.Ids())
    {
        if (const auto *room = rooms.Find(battleId); room != nullptr)
        {
            seats += room->routingByObserver.size();
        }
    }
    return seats;
}

void BattleRoomManager::NotifySpectateEndAndClose(BattleRoom &room,
                                                  const ::eSpectateEndReason reason,
                                                  const ::eBattleOutcome outcome,
                                                  const bool immediateClose)
{
    // 房间收尾 / 作废:观众席不再回收(房间对象析构时定时器也会取消,这里显式收口)
    room.observerSeatTimer.Cancel();
    if (!room.HasSpectateAudience())
    {
        return;
    }

    ::SpectateEndS2C end;
    end.set_battle_id(room.battleId);
    end.set_outcome(outcome);
    end.set_reason(reason);
    // 同一帧只序列化一次:中继 / 广播通道与 L0 观众共用这份信封,reason 同值
    const auto envelope = ClientEnvelope(BattleClientPlayerNotifySpectateEndMessageId, end);
    PublishSpectateEnd(room, envelope);
    if (room.routingByObserver.empty())
    {
        return;
    }

    // 先抄名单再逐个摘除:RetireObserver 会改 routingByObserver
    std::vector<uint64_t> observers;
    observers.reserve(room.routingByObserver.size());
    for (const auto &[observerId, routing] : room.routingByObserver)
    {
        observers.push_back(observerId);
    }
    // 先把同一帧终局包推给全部观众(编码一次),再逐个摘除。关闭推迟到本轮 loop 之后(shutdown 等输出缓冲
    // 排空再 FIN),每条直连上仍是终局包先于 FIN,观众先看到结束原因。没有直连的观众收不到它(战斗帧不回落,§22 D68)
    PushSpectatorFrame(room, envelope);
    for (const auto observerId : observers)
    {
        RetireObserver(room, observerId, "spectate_end", immediateClose);
    }

    LOG_INFO << "Spectators removed: battle_id=" << room.battleId
             << " observers=" << observers.size()
             << " reason=" << ::eSpectateEndReason_Name(reason);

    // 防御:各表只经 RetireObserver 成套增删,这里应已为空;清一遍保证此后任何广播都打不到观众
    room.routingByObserver.clear();
    room.observerNames.clear();
    room.observerOperations.clear();
    room.observerSeatDeadlines.clear();
}

void BattleRoomManager::RetireObserver(BattleRoom &room, const uint64_t observerId, const char *reason,
                                       const bool immediateClose)
{
    if (const auto active = room.observerOperations.find(observerId); active != room.observerOperations.end())
    {
        // 封墓碑:原准入截止已过 → 迟到的同 op Add 会被 HandleAddObserver 的时间校验挡住,墓碑可删;
        // 未过 → 置 cancelled,同 op 迟到的 Add 不能翻成准入。墓碑不存在(已被删)时无事可做。
        const auto operation = spectatorOperations.find(std::make_tuple(room.battleId, observerId, active->second));
        if (operation != spectatorOperations.end())
        {
            if (operation->second.admitBeforeMs <= TimeSystem::NowMillisecondsUTC())
            {
                spectatorOperations.erase(operation);
            }
            else
            {
                operation->second.cancelled = true;
            }
        }
        room.observerOperations.erase(active);
    }
    room.routingByObserver.erase(observerId);
    room.observerNames.erase(observerId);
    room.observerSeatDeadlines.erase(observerId);
    // 未成年观众的直连限制随名单一起删;到点定时器不重挂(早到一次由 EnforceMinorPlayDeadlines 重挂)
    room.minorPlayLimits.erase(observerId);
    CloseDirectConnectionOf(room, observerId, reason, immediateClose);
}

void BattleRoomManager::StartObserverSeatGrace(BattleRoom &room, const uint64_t observerId, const bool reconnect)
{
    const auto grace = reconnect ? kObserverReconnectGrace : kObserverConnectGrace;
    room.observerSeatDeadlines[observerId] =
        BattleRoom::ObserverSeatDeadline{std::chrono::steady_clock::now() + grace, reconnect};
    ArmObserverSeatTimer(room);
}

void BattleRoomManager::ArmObserverSeatTimer(BattleRoom &room)
{
    if (room.observerSeatDeadlines.empty())
    {
        room.observerSeatTimer.Cancel();
        return;
    }
    auto earliest = room.observerSeatDeadlines.begin()->second.at;
    for (const auto &[observerId, deadline] : room.observerSeatDeadlines)
    {
        if (deadline.at < earliest)
        {
            earliest = deadline.at;
        }
    }
    // 已过期限按 0 延迟挂(本轮 loop 之后回收)。muduo 定时器的到期时钟与 steady_clock 不一定同源
    // (Linux 版按墙钟判定到期),与单调期限可能有偏差:早到时回收入口按单调时钟判定,没到的留着并重挂,
    // 不会提前回收;墙钟回拨只会让回收迟到。
    const double remainingSec = std::chrono::duration<double>(earliest - std::chrono::steady_clock::now()).count();
    const double delaySec = remainingSec > 0.0 ? remainingSec : 0.0;
    const bool armed = room.observerSeatTimer.RunAfter(
        delaySec,
        [weakSelf = WeakSelf(), battleId = room.battleId]
        {
            if (const auto self = weakSelf.lock())
            {
                self->ReclaimExpiredObserverSeats(battleId, std::chrono::steady_clock::now());
            }
        });
    if (!armed)
    {
        // 只可能是当前线程没有 EventLoop(装配错误):席位不会到期回收,响亮报出来
        LOG_ERROR << "observer seat timer arm failed: battle_id=" << room.battleId
                  << " pending_seats=" << room.observerSeatDeadlines.size();
    }
}

void BattleRoomManager::ReclaimExpiredObserverSeats(const uint64_t battleId,
                                                    const std::chrono::steady_clock::time_point now)
{
    auto *room = FindRoom(battleId);
    if (room == nullptr)
    {
        // 定时器迟到打到已销毁的房间:观众早已随收尾 / 作废路径清退
        return;
    }
    // 先抄到期名单再摘除:RetireObserver 会改期限表
    std::vector<std::pair<uint64_t, bool>> expired;
    for (const auto &[observerId, deadline] : room->observerSeatDeadlines)
    {
        if (deadline.at <= now)
        {
            expired.emplace_back(observerId, deadline.reconnect);
        }
    }
    for (const auto &[observerId, reconnect] : expired)
    {
        // 按 cause 计数,导出为 battle_observer_seats_reclaimed_total{cause}(CollectMetrics);battle_id / observer 只进日志供排查,不作标签
        ++(reconnect ? eventCounters.observerSeatsReclaimedReconnectTimeout : eventCounters.observerSeatsReclaimedConnectTimeout);
        LOG_INFO << "metric=battle_observer_seat_reclaimed cause="
                 << (reconnect ? "reconnect_timeout" : "connect_timeout")
                 << " battle_id=" << battleId << " observer=" << observerId;
        RetireObserver(*room, observerId, "observer_seat_reclaimed");
    }
    ArmObserverSeatTimer(*room);
}

// ---- 未成年人到点断开战斗直连(docs/design/real-name-anti-addiction.md §5.4) ----

void BattleRoomManager::ArmMinorPlayDeadlineTimer(BattleRoom &room)
{
    // 还没到点的人里最早的直连服务截止时刻。没有这样的人(绝大多数房间:全是成年人)就不挂
    std::optional<uint64_t> earliestCloseAtMs;
    for (const auto &[playerId, limit] : room.minorPlayLimits)
    {
        if (limit.ended)
        {
            continue;
        }
        const uint64_t closeAtMs = battle_minor_deadline::DirectCloseAtMs(limit.deadlineMs);
        if (!earliestCloseAtMs || closeAtMs < *earliestCloseAtMs)
        {
            earliestCloseAtMs = closeAtMs;
        }
    }
    if (!earliestCloseAtMs)
    {
        room.minorPlayDeadlineTimer.Cancel();
        return;
    }
    // 截止时刻是绝对的 Unix 毫秒,延迟按墙钟算;已到点的按 0 延迟挂(本轮 loop 之后执行)。到期时按墙钟重判:
    // 定时器早到(墙钟被校准过)时没到点的人留着并重挂,不会提前关;晚到只让关闭迟到,期间握手仍被票据期限挡住。
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    const double delaySec =
        *earliestCloseAtMs > nowMs ? static_cast<double>(*earliestCloseAtMs - nowMs) / 1000.0 : 0.0;
    const bool armed = room.minorPlayDeadlineTimer.RunAfter(
        delaySec,
        [weakSelf = WeakSelf(), battleId = room.battleId]
        {
            if (const auto self = weakSelf.lock())
            {
                self->EnforceMinorPlayDeadlines(battleId, TimeSystem::NowMillisecondsUTC());
            }
        });
    if (!armed)
    {
        // 只可能是当前线程没有 EventLoop(装配错误):到点不会主动关直连(握手仍被票据期限与准入判定挡住),响亮报出来
        LOG_ERROR << "minor play deadline timer arm failed: battle_id=" << room.battleId
                  << " limited_players=" << room.minorPlayLimits.size();
    }
}

void BattleRoomManager::EnforceMinorPlayDeadlines(const uint64_t battleId, const uint64_t nowMs)
{
    auto *room = FindRoom(battleId);
    if (room == nullptr)
    {
        // 定时器迟到打到已销毁的房间:直连早已随收尾 / 作废路径关闭
        return;
    }
    for (auto &[playerId, limit] : room->minorPlayLimits)
    {
        if (limit.ended || !battle_minor_deadline::Reached(limit.deadlineMs, nowMs))
        {
            continue;
        }
        limit.ended = true;
        // 只关连接:不摘表项、不碰战斗状态。断开回调(BattleClientEdge::HandleClosed → DetachDirectConnection)照常解绑,
        // 与掉线、空闲超时同一处置 —— 参战者的回合按超时自动出手,观众进重连宽限、期满回收席位。
        // forceClose 立刻把连接置成关闭中(真正的关闭排到之后的 loop 轮次),这一刻起战斗帧出口就不再往它写。
        const auto direct = room->directConnByPlayer.find(playerId);
        const auto conn = direct == room->directConnByPlayer.end() ? nullptr : direct->second.lock();
        const bool closing = conn && conn->connected();
        if (closing)
        {
            conn->forceClose();
        }
        // battle_id / player_id 只供排查,不作标签;按 metric= 行计数
        LOG_INFO << "metric=battle_minor_play_deadline_reached battle_id=" << battleId << " player_id=" << playerId
                 << " role=" << (room->routingByPlayer.count(playerId) != 0 ? "participant" : "observer")
                 << " play_deadline_ms=" << limit.deadlineMs << " direct_connection_closed=" << (closing ? 1 : 0);
    }
    ArmMinorPlayDeadlineTimer(*room);
}

std::size_t BattleRoomManager::ResolveSqlOutcomeSendsPerPump(const std::string_view rawValue, bool *valid)
{
    if (valid != nullptr) *valid = true;
    if (rawValue.empty()) return kDefaultSqlOutcomeSendsPerPump;
    std::size_t parsed = 0;
    const char *const begin = rawValue.data();
    const char *const end = begin + rawValue.size();
    const auto [ptr, ec] = std::from_chars(begin, end, parsed);
    if (ec != std::errc{} || ptr != end || parsed < kMinSqlOutcomeSendsPerPump || parsed > kMaxSqlOutcomeSendsPerPump)
    {
        if (valid != nullptr) *valid = false;
        return kDefaultSqlOutcomeSendsPerPump;
    }
    return parsed;
}

void BattleRoomManager::SetSqlOutcomeSendsPerPump(const std::size_t sends)
{
    sqlOutcomeSendsPerPump = std::clamp(sends, kMinSqlOutcomeSendsPerPump, kMaxSqlOutcomeSendsPerPump);
    LOG_INFO << "battle sql outcome sends per pump configured: sends_per_pump=" << sqlOutcomeSendsPerPump;
}

void BattleRoomManager::BeginRoomShutdown(const std::string &reason)
{
    if (pveLlmDirector)
    {
        pveLlmDirector->Stop();
    }
    // 观战准入先关:下面冻结的房间此后不会再出帧,排空期间到达的 AddObserver / Attach / Promote 一律回 kServiceUnavailable
    spectateAdmissionClosed = true;
    // 终局在这里不停(2026-10-23 修复,审计 r2-battle#2):已经算出、还没拿到 SQL 决定的终局,在停机排空窗口内立即再提交,
    // main.cpp 的 SetShutdownDrainComplete(CanFinishShutdownOutcomeFlush)等它们拿到 COMPLETE / ABORT,有界于 Node 的排空预算;
    // 停止闸到拆除前钩子(StopSqlOutcomes)才装。原来这里直接装停止闸、清空待提交集合:除了恰好在途的那一次,
    // 停机前一刻打完的局再没有机会提交,只能等 match 截止后判 ABORT,全员白打一局。
    // 从这里起是停机排空窗口(outcomeShutdownFlush_,只升不降):补提交不受每拍上限约束,没拿到决定就下一拍重发
    // (SendSqlOutcome)。不打断在途的那一次,但它的下次尝试时刻也清零(2026-11-05 第二轮评审补):它是窗口之前按 5s
    // 推后发出的,若很快失败(match 副本滚动重启回 GOAWAY / UNAVAILABLE),原来要等满 5s,现在回调清掉在途之后下一拍就换
    // 一个能发的副本重发;在途闸照旧挡住重复发送。
    outcomeShutdownFlush = true;
    std::size_t flushing = 0;
    for (const auto battleId : sqlOutcomeRooms)
    {
        auto *room = FindRoom(battleId);
        if (room == nullptr || !turnbattle::NeedsShutdownOutcomeFlush(room->outcomePending, room->outcomeComplete,
                                                                      room->outcomeExhausted))
            continue;
        room->nextOutcomeAttempt = {};
        ++flushing;
    }
    LOG_INFO << "event=battle_outcome_shutdown_flush pending=" << flushing << " reason=" << reason;
    if (flushing != 0) PumpSqlOutcomes();
    if (rooms.Empty())
    {
        return;
    }

    LOG_INFO << "Closing all battle rooms: rooms=" << rooms.Size() << " reason=" << reason;
    for (const auto battleId : rooms.Ids())
    {
        auto *room = FindRoom(battleId);
        if (room == nullptr)
        {
            continue;
        }
        room->prepTimer.Cancel();
        room->prepDeadlineMs = 0;
        room->roundTimer.Cancel();
        room->battleTimer.Cancel();
        room->confirmResendTimer.Cancel();
        // 正常停机不铸造ABORT，也不把UNKNOWN房间报已移除/Ready；Match凭原preflight恢复裁决。
        // 原loop关闭后在途回包可能失败；保留房间直到manager销毁，不再发布任何终局。
        // 2026-10-23:上面补提交的房间若在排空窗口内拿到 COMPLETE / ABORT,由回复处理照常收尾删房(lifecycle 已在
        // Stop 之后,删房只记账、不回 Ready);还在打的房间没有终局可交,按作废处理,match 在权威截止后判 ABORT。
        // 观众:还在打的房间此后不会再有任何一帧,告诉全部观众源站已停(166 SOURCE_LOST)并清退,同一帧编码一次发给
        // L0 直连与中继 / 广播通道。不发 ABORTED:作废只能由 Match 的持久 ABORT 宣布;SOURCE_LOST 不声称任何结果。
        // 有待提交终局的房间不发:排空窗口内拿到决定照常发真 END(2026-11-05 第二轮评审定,两版同口径)。
        if (!room->outcomePending)
        {
            NotifySpectateEndAndClose(*room, ::SPECTATE_END_SOURCE_LOST, ::BATTLE_OUTCOME_ONGOING,
                                      /*immediateClose=*/true);
        }
        CloseDirectConnections(*room, reason.c_str(), /*immediate=*/true);
    }
}

bool BattleRoomManager::CanFinishShutdownOutcomeFlush() const
{
    for (const auto battleId : sqlOutcomeRooms)
    {
        const auto *room = rooms.Find(battleId);
        if (room != nullptr && turnbattle::NeedsShutdownOutcomeFlush(room->outcomePending, room->outcomeComplete,
                                                                     room->outcomeExhausted))
            return false;
    }
    return true;
}

void BattleRoomManager::StopSqlOutcomes()
{
    outcomeStopping = true;
    LOG_INFO << "event=battle_outcome_stop_installed pending=" << sqlOutcomeRooms.size();
    // 排空预算用完仍没拿到 SQL 决定的终局逐局留痕:battle 这边再没有机会提交,match 在权威截止后原子判 ABORT,
    // 全员作废(除非某次在途提交其实已在 match 落库,那时是 COMPLETE,由 match 发件箱照常补发)。
    // 对账按 battle_id 查 match_battle_completion;battle_id 只进正文,不作 label。
    for (const auto battleId : sqlOutcomeRooms)
    {
        const auto *room = rooms.Find(battleId);
        if (room == nullptr || !turnbattle::NeedsShutdownOutcomeFlush(room->outcomePending, room->outcomeComplete,
                                                                      room->outcomeExhausted))
            continue;
        LOG_ERROR << "metric=battle_sql_outcome_unflushed_at_shutdown battle_id=" << battleId
                  << " attempts=" << room->outcomeAttempt
                  << ",terminal not confirmed before exit;match decides after the authority deadline"
                  << "(ABORT for every member unless an in-flight commit already landed)";
    }
    sqlOutcomeTimer.Cancel();
    sqlOutcomeRooms.clear();
    // 之后再也拿不到决定,不能再替这些房间续命:心跳一停,gate 按空闲超时收尾(合成 166 SOURCE_LOST)
    spectateKeepaliveTimer.Cancel();
    spectateChannelFrameAt.clear();
}

// ---- 客户端直连(设计文档 §18,D23-D28;下行出口 turn-based §22 D68) ----

void BattleRoomManager::SetClientEdge(BattleClientEdge *edge)
{
    if (edge == nullptr)
    {
        this->edge.reset();
        return;
    }
    this->edge = std::ref(*edge);
    // 观众配额是直连面连接预算的一部分,随借用直连面注入一次(调用时机见头文件)。
    const size_t effectiveMax = edge->EffectiveMaxConnections();
    SetObserverSeatQuota(ObserverSeatQuotaFor(effectiveMax));
    LOG_INFO << "battle observer seat quota set: quota=" << observerSeatQuota
             << " effective_max_connections=" << effectiveMax;
}

muduo::net::TcpConnectionPtr BattleRoomManager::LiveDirectConnOf(const BattleRoom &room,
                                                                 const uint64_t playerId) const
{
    if (!edge)
    {
        return nullptr;
    }
    const auto it = room.directConnByPlayer.find(playerId);
    if (it == room.directConnByPlayer.end())
    {
        return nullptr;
    }
    // 锁不住 == 直连已断 == 缺项(AGENTS.md §11.7:只存 weak,用时 lock)
    auto conn = it->second.lock();
    if (!conn || !conn->connected())
    {
        return nullptr;
    }
    return conn;
}

namespace
{
    // 经已验证的直连写一条 S2C。
    void SendOverDirect(const BattleClientEdge &edge, const muduo::net::TcpConnectionPtr &conn,
                        const uint32_t messageId, const ::google::protobuf::Message &message)
    {
        edge.Send(conn, ClientEnvelope(messageId, message));
    }
} // namespace

muduo::net::TcpConnectionPtr BattleRoomManager::BattleFrameConnOf(const BattleRoom &room, const uint64_t playerId,
                                                                  const uint32_t messageId) const
{
    auto conn = LiveDirectConnOf(room, playerId);
    switch (battle_push_policy::Decide(battle_push_policy::PushCategory::kBattleFrame, conn != nullptr))
    {
    case battle_push_policy::PushRoute::kDirect:
        return conn;
    case battle_push_policy::PushRoute::kViaGate:
        // 战斗帧的判定不会产出 kViaGate(tests/battle_push_policy_test.cpp 钉住);
        // 本出口也没有路由可回落,防御性按丢弃处理
    case battle_push_policy::PushRoute::kDrop:
        break;
    }
    ++eventCounters.framesDroppedNoDirect;
    LogBattleFrameDroppedSampled(room.battleId, playerId, messageId);
    return nullptr;
}

void BattleRoomManager::PushBattleFrame(const BattleRoom &room, const uint64_t playerId,
                                        const uint32_t messageId,
                                        const ::google::protobuf::Message &message) const
{
    if (const auto conn = BattleFrameConnOf(room, playerId, messageId))
    {
        SendOverDirect(edge->get(), conn, messageId, message);
    }
}

void BattleRoomManager::PushSpectatorFrame(const BattleRoom &room, const ::MessageContent &envelope) const
{
    if (room.routingByObserver.empty())
    {
        return;
    }
    // 一帧只分帧一次,逐条直连写出同一份字节(共享字节的写法约束见 BattleClientEdge::SendEncoded)
    const auto frame = BattleClientEdge::EncodeFrame(envelope);
    for (const auto &[observerId, routing] : room.routingByObserver)
    {
        if (const auto conn = BattleFrameConnOf(room, observerId, envelope.message_id()))
        {
            edge->get().SendEncoded(conn, frame);
        }
    }
}

void BattleRoomManager::PushLobbyAnnouncement(const BattleRoom &room, const uint64_t playerId,
                                              const ::BattleRouting &routing, const uint32_t messageId,
                                              const ::google::protobuf::Message &message) const
{
    const auto conn = LiveDirectConnOf(room, playerId);
    switch (battle_push_policy::Decide(battle_push_policy::PushCategory::kLobbyAnnouncement,
                                       conn != nullptr))
    {
    case battle_push_policy::PushRoute::kDirect:
        SendOverDirect(edge->get(), conn, messageId, message);
        return;
    case battle_push_policy::PushRoute::kViaGate:
        PushMessageViaGate(routing, playerId, messageId, message);
        return;
    case battle_push_policy::PushRoute::kDrop:
        // 大厅公告的判定不会产出 kDrop(单测钉住);真出现说明判定契约被改坏了,必须响
        LOG_ERROR << "battle lobby announcement marked for discard(battle_push_policy contract violation): battle_id=" << room.battleId
                  << " player_id=" << playerId << " message_id=" << messageId;
        return;
    }
}

bool BattleRoomManager::BuildAssignment(const BattleRoom &room, const uint64_t playerId,
                                        const ::eBattleTicketRole role, ::BattleAssignedS2C &out,
                                        std::string_view spectatorOperation) const
{
    const auto &deploy = gNodeConfigManager.GetBaseDeployConfig();
    const auto &secret = deploy.battle_token_secret();
    const auto verdict = battle_security::ClassifyTokenSecret(secret, battle_security::CurrentRunMode());
    if (verdict == battle_security::TokenSecretVerdict::kRefuse)
    {
        // 启动门禁已拒过一次;这里是纵深防御,不签空签名的票
        LOG_ERROR << "battle ticket issuance rejected: battle_token_secret is empty and run_mode=prod, battle_id="
                  << room.battleId << " player_id=" << playerId;
        return false;
    }
    if (gNode == nullptr)
    {
        return false;
    }
    // NodeInfo 由 Node 持有、只在 loop 线程写;跨线程读取不与写入同步。
    // 本函数仍只在 loop 线程执行(Handle* 由 muduo_grpc 服务端在 loop 线程上派发)。
    const auto &self = gNode->GetNodeInfo();
    // 客户端可达地址(集群外入口 D76/D78,规则唯一权威实现在 client_endpoint::ClientFacing):
    // client_endpoint 可用就用它;否则 required=false 时回落 endpoint(podip 形态),
    // required=true 或 endpoint 本身不可用时拿不到 —— 拒签,调用方按 D70 fail-closed 回 kServiceUnavailable。
    const bool required = gNode->ClientEndpointRequired();
    const auto clientFacing = client_endpoint::ClientFacing(self, required);
    if (!clientFacing)
    {
        LOG_ERROR << "battle ticket issuance rejected: this node has no client-reachable address, battle_id=" << room.battleId
                  << " player_id=" << playerId
                  << " endpoint=" << self.endpoint().ip() << ":" << self.endpoint().port()
                  << " client_endpoint=" << self.client_endpoint().ip() << ":" << self.client_endpoint().port()
                  << " required=" << (required ? 1 : 0);
        return false;
    }

    // 票据期限:房间作废期限;未成年人再按他的直连服务截止时刻封顶(real-name-anti-addiction.md §5.4),
    // 到点后同一张票握手即被直连面判过期。开局、观战接入与补签都走这里,三处同一个封顶。
    const auto minorLimit = room.minorPlayLimits.find(playerId);
    const uint64_t expireAtMs = battle_minor_deadline::TicketExpireAtMs(
        room.deadlineMs, minorLimit == room.minorPlayLimits.end() ? 0 : minorLimit->second.deadlineMs);

    ::BattleTicketPayload payload;
    payload.set_battle_id(room.battleId);
    payload.set_player_id(playerId);
    payload.set_battle_node_id(self.node_id());
    payload.set_battle_instance_id(self.node_uuid());
    payload.set_expire_at_ms(expireAtMs);
    payload.set_role(role);
    if (role == ::BATTLE_TICKET_ROLE_OBSERVER) {
        if (spectatorOperation.empty()) {
            const auto original = room.observerOperations.find(playerId);
            if (original == room.observerOperations.end()) return false;
            spectatorOperation = original->second;
        }
        if (!ValidSpectatorOperation(spectatorOperation)) return false;
        payload.set_spectator_operation_id(std::string(spectatorOperation));
    } else if (!spectatorOperation.empty()) return false;
    const std::string payloadBytes = payload.SerializeAsString();

    std::string signature;
    if (verdict == battle_security::TokenSecretVerdict::kEnforce)
    {
        signature = battle_security::SignTicket(secret, payloadBytes);
        if (signature.empty())
        {
            LOG_ERROR << "battle ticket signing failed(OpenSSL), battle_id=" << room.battleId
                      << " player_id=" << playerId;
            return false;
        }
    }
    // dev/test 空密钥:签名留空,直连面按同一判据跳过比对(battle_client_edge.cpp)

    out.Clear();
    out.set_battle_id(room.battleId);
    out.set_host(clientFacing->ip());
    out.set_port(clientFacing->port());
    // 小游戏客户端连这个 WebSocket 地址(docs/design/minigame-websocket-gate.md W9);没自报时为空串,原生客户端不读它。
    out.set_ws_url(self.client_ws_url());
    out.set_token_payload(payloadBytes);
    out.set_token_signature(signature);
    out.set_expire_at_ms(expireAtMs);
    out.set_role(role);
    return true;
}

void BattleRoomManager::PushAssignment(const BattleRoom &room, const uint64_t playerId,
                                       const ::BattleRouting &routing,
                                       const ::BattleAssignedS2C &assigned) const
{
    // 票据已由调用方预签(签不出时调用方已拒绝开局 / 拒绝观战,turn-based §22 D70)
    PushLobbyAnnouncement(room, playerId, routing, BattleClientPlayerNotifyBattleAssignedMessageId,
                          assigned);
}

bool BattleRoomManager::OwnsDirectConnection(uint64_t battleId, uint64_t playerId, ::eBattleTicketRole role,
    const muduo::net::TcpConnectionPtr &conn, std::string_view spectatorOperation)
{
    const auto* room = FindRoom(battleId);
    if (room == nullptr || !conn) return false;
    const auto direct = room->directConnByPlayer.find(playerId);
    if (direct == room->directConnByPlayer.end() || direct->second.lock() != conn) return false;
    if (role == BATTLE_TICKET_ROLE_PARTICIPANT) return spectatorOperation.empty() && room->routingByPlayer.count(playerId) != 0;
    const auto original = room->observerOperations.find(playerId);
    return role == BATTLE_TICKET_ROLE_OBSERVER && original != room->observerOperations.end()
        && original->second == spectatorOperation && room->routingByObserver.count(playerId) != 0;
}

bool BattleRoomManager::AttachDirectConnection(const uint64_t battleId, const uint64_t playerId,
                                               const ::eBattleTicketRole role,
                                               const muduo::net::TcpConnectionPtr &conn,
                                               uint32_t *gateSessionId, std::string_view spectatorOperation)
{
    auto *room = FindRoom(battleId);
    if (room == nullptr || !conn)
    {
        return false;
    }

    // 按票据角色核对名单:参战票只认参战名单,观众票只认观众名单(票不能换角色用)
    const ::BattleRouting *routing = nullptr;
    if (role == ::BATTLE_TICKET_ROLE_PARTICIPANT)
    {
        if (!spectatorOperation.empty()) return false;
        if (const auto it = room->routingByPlayer.find(playerId); it != room->routingByPlayer.end())
        {
            routing = &it->second;
        }
    }
    else if (role == ::BATTLE_TICKET_ROLE_OBSERVER)
    {
        const auto original = room->observerOperations.find(playerId);
        if (original == room->observerOperations.end() || spectatorOperation.empty() || original->second != spectatorOperation) return false;
        if (const auto it = room->routingByObserver.find(playerId); it != room->routingByObserver.end())
        {
            routing = &it->second;
        }
    }
    if (routing == nullptr)
    {
        LOG_WARN << "battle direct connection attachment rejected: player not in roster, battle_id=" << battleId
                 << " player_id=" << playerId << " role=" << ::eBattleTicketRole_Name(role);
        return false;
    }

    // 未成年人到点之后,本场不再接受他的握手(real-name-anti-addiction.md §5.4)。到点的票本身已过期(BuildAssignment
    // 按同一时点封顶),直连面会先按期限拒掉;这里不依赖票据期限,也不依赖定时器已经跑过:已截止或墙钟已到点都拒。
    if (const auto limit = room->minorPlayLimits.find(playerId);
        limit != room->minorPlayLimits.end() &&
        (limit->second.ended ||
         battle_minor_deadline::Reached(limit->second.deadlineMs, TimeSystem::NowMillisecondsUTC())))
    {
        LOG_INFO << "battle direct connection attachment rejected: minor play deadline reached, battle_id=" << battleId
                 << " player_id=" << playerId << " role=" << ::eBattleTicketRole_Name(role)
                 << " play_deadline_ms=" << limit->second.deadlineMs;
        return false;
    }

    auto &slot = room->directConnByPlayer[playerId];
    if (const auto old = slot.lock(); old && old != conn)
    {
        // 重连:先关旧的。forceClose 是 queueInLoop 异步的,旧连接的断开回调在本函数
        // 返回后才跑,那时 slot 已指向新连接,DetachDirectConnection 按身份比对不会误摘。
        LOG_INFO << "battle direct connection reconnected;replacing old connection: battle_id=" << battleId << " player_id=" << playerId
                 << " old_peer=" << old->peerAddress().toIpPort()
                 << " new_peer=" << conn->peerAddress().toIpPort();
        old->forceClose();
    }
    slot = conn;
    if (role == ::BATTLE_TICKET_ROLE_PARTICIPANT)
    {
        room->engine.MarkPlayerEntered(playerId);
    }
    if (role == ::BATTLE_TICKET_ROLE_OBSERVER)
    {
        // 挂上直连即停止席位计时(连接宽限 / 重连宽限)。不重挂定时器:早到一次由回收入口重挂
        room->observerSeatDeadlines.erase(playerId);
    }
    if (gateSessionId != nullptr)
    {
        *gateSessionId = routing->session_id();
    }
    return true;
}

void BattleRoomManager::DetachDirectConnection(const uint64_t battleId, const uint64_t playerId,
                                               const muduo::net::TcpConnectionPtr &conn)
{
    auto *room = FindRoom(battleId);
    if (room == nullptr)
    {
        return;
    }
    const auto it = room->directConnByPlayer.find(playerId);
    if (it != room->directConnByPlayer.end() && it->second.lock() == conn)
    {
        room->directConnByPlayer.erase(it);
        // 观众断线:仍在名单上就开始重连宽限,期内没重连即回收席位。
        // 主动摘除的路径(CloseDirectConnectionOf / CloseDirectConnections)先删表项,走不到这里。
        if (room->routingByObserver.count(playerId) != 0)
        {
            StartObserverSeatGrace(*room, playerId, true);
        }
        else if (room->routingByPlayer.count(playerId) != 0)
        {
            HostDisconnectedPlayer(*room, playerId);
        }
    }
}

void BattleRoomManager::HostDisconnectedPlayer(BattleRoom &room, const uint64_t playerId)
{
    const auto it = room.afkHostingUntilMs.find(playerId);
    if (it == room.afkHostingUntilMs.end() || TimeSystem::NowMillisecondsUTC() >= it->second || TerminalPending(room))
    {
        return;
    }
    const bool wasAllReady = room.engine.AllPlayersReady();
    // 已阵亡 / 已逃 / 变阵期 / 已是托管:引擎内自有判定,置不上就算了
    if (room.engine.SetActorAuto(playerId, true) != kSuccess)
    {
        return;
    }
    LOG_INFO << "Battle player disconnected with an active AFK pass; switched to auto: battle_id=" << room.battleId
             << " player_id=" << playerId;
    if (!wasAllReady && room.engine.AllPlayersReady())
    {
        RearmCommandWindow(room, TimeSystem::NowMillisecondsUTC());
    }
}

void BattleRoomManager::OnDirectConnectionVerified(const uint64_t battleId, const uint64_t playerId,
                                                   const ::eBattleTicketRole role)
{
    // 参战者:客户端直连就绪时自己 GetBattleState 补拉(robot 与 Unity 同口径),这里不推
    if (role != ::BATTLE_TICKET_ROLE_OBSERVER)
    {
        return;
    }
    const auto *room = FindRoom(battleId);
    if (room == nullptr || room->routingByObserver.find(playerId) == room->routingByObserver.end())
    {
        return;
    }
    // snapshot on connect(turn-based §22 D69):观战首帧只随直连下发。刚挂接的直连就在
    // directConnByPlayer 里,战斗帧出口会直发;万一握手应答写出后连接已断,照常按无直连丢弃,
    // 客户端重连握手时再推一次。
    PushSpectateState(*room, playerId);
}

namespace
{
    // 推迟到本轮 loop 之后再关:shutdown() 与 forceCloseWithDelay() 都会**同步**把连接切到
    // kDisconnecting(muduo TcpConnection.cc),之后 connected()==false、send 一律丢弃。而
    // 调用本函数的 Handle*(StopWatchBattle / 打出最后一击的 SubmitBattleAction / SetAutoBattle)
    // 的应答要等 Handle* 返回后由直连面写出。queueInLoop 保证:应答先入输出缓冲 → shutdown
    // 等排空再 FIN → 1s 后强关兜底不配合的对端。终局包(PushBattleFrame)早已在缓冲里,顺序不变。
    void ShutdownDirectConn(const muduo::net::TcpConnectionPtr &conn, const bool immediate)
    {
        if (!conn)
        {
            return;
        }
        if (immediate)
        {
            if (conn->connected())
            {
                conn->shutdown();
                conn->forceCloseWithDelay(1.0);
            }
            return;
        }
        std::weak_ptr<muduo::net::TcpConnection> weak = conn;
        conn->getLoop()->queueInLoop([weak]
                                     {
            if (const auto c = weak.lock(); c && c->connected())
            {
                c->shutdown();
                c->forceCloseWithDelay(1.0);
            } });
    }
} // namespace

void BattleRoomManager::CloseDirectConnectionOf(BattleRoom &room, const uint64_t playerId, const char *reason,
                                                const bool immediate)
{
    const auto it = room.directConnByPlayer.find(playerId);
    if (it == room.directConnByPlayer.end())
    {
        return;
    }
    if (const auto conn = it->second.lock(); conn && conn->connected())
    {
        LOG_INFO << "battle closing player direct connection: battle_id=" << room.battleId << " player_id=" << playerId
                 << " reason=" << reason;
        ShutdownDirectConn(conn, immediate);
    }
    // 表里立刻摘除:从此该玩家视为无活直连(战斗帧丢弃、大厅公告回落 Kafka→gate),
    // 不再往一条正在关闭的连接上写
    room.directConnByPlayer.erase(it);
}

void BattleRoomManager::CloseDirectConnections(BattleRoom &room, const char *reason, const bool immediate)
{
    if (room.directConnByPlayer.empty())
    {
        return;
    }
    LOG_INFO << "battle closing all room direct connections: battle_id=" << room.battleId
             << " count=" << room.directConnByPlayer.size() << " reason=" << reason;
    for (auto &[playerId, weakConn] : room.directConnByPlayer)
    {
        if (const auto conn = weakConn.lock(); conn && conn->connected())
        {
            ShutdownDirectConn(conn, immediate);
        }
    }
    room.directConnByPlayer.clear();
}

// ---- 滞留房间提醒 ----

void BattleRoomManager::EnsureStuckRoomReporter()
{
    if (stuckRoomReportTimer.IsActive())
    {
        return;
    }
    // 只绑 weak_ptr<自己>(AGENTS.md §11.7)。
    stuckRoomReportTimer.RunEvery(kStuckRoomReportIntervalSec,
                                   [weakSelf = WeakSelf()]
                                   {
                                       if (const auto self = weakSelf.lock())
                                       {
                                           self->ReportStuckOutcomeRooms();
                                       }
                                   });
}

void BattleRoomManager::ReportStuckOutcomeRooms()
{
    // 每轮从房间表现数一遍,不另记集合:房间表是唯一真相,房间被清掉后计数自然归零。一次性告警过了值班查询窗口就再没有信号。
    // battle_id 只放日志正文,不写成 key=value 字段(LogQL 解析字段会把它变成高基数 label)。
    // node_rooms = 本节点房间总数:值班打排空标签后等它降到与 stuck_total 相等,说明其余房间都已打完,再删 GameServer。
    // 房间数受节点容量约束,一行列全即可。metric 名沿用已登记的值班查询。
    std::size_t stuckTotal = 0;
    std::string stuckBattles;
    for (const auto battleId : rooms.Ids())
    {
        const auto *room = FindRoom(battleId);
        if (room == nullptr || !OutcomeStuck(*room))
        {
            continue;
        }
        ++stuckTotal;
        if (!stuckBattles.empty())
        {
            stuckBattles += ' ';
        }
        stuckBattles += std::to_string(battleId);
    }
    if (stuckTotal == 0)
    {
        return;
    }
    LOG_ERROR << "metric=battle_personal_settlement_staging_exhausted_rooms sql_unconfirmed=" << stuckTotal
              << " stuck_total=" << stuckTotal << " node_rooms=" << rooms.Size()
              << ";no SQL decision yet,this node cannot drain until these rooms are cleared;stuck battles: " << stuckBattles;
}

void BattleRoomManager::CollectMetrics(prometheus_text::Writer &writer) const
{
    using prometheus_text::MetricType;
    // 滞留房间按抓取时的房间表现数(与 ReportStuckOutcomeRooms 同一判据):房间清掉之后自然归零,不另记集合。
    uint64_t stuckRooms = 0;
    for (const auto battleId : rooms.Ids())
    {
        const auto *room = rooms.Find(battleId);
        if (room != nullptr && OutcomeStuck(*room))
        {
            ++stuckRooms;
        }
    }
    writer.BeginFamily("battle_rooms",
                       "Battle rooms on this node, including aborted rooms still waiting for a SQL outcome decision "
                       "(node_rooms in the stuck room report line).",
                       MetricType::kGauge);
    writer.Sample({}, rooms.Size());
    writer.BeginFamily("battle_sql_outcome_stuck_rooms",
                       "Battle rooms on this node whose SQL outcome still has no decision after the fast replay span "
                       "(sql_unconfirmed in the stuck room report line); the node cannot drain until they are cleared.",
                       MetricType::kGauge);
    writer.Sample({}, stuckRooms);
    writer.BeginFamily("battle_frames_dropped_no_direct_total",
                       "Battle frames dropped because the player had no live direct connection; the client fetches the "
                       "battle state again once its direct connection is ready.",
                       MetricType::kCounter);
    writer.Sample({}, eventCounters.framesDroppedNoDirect);
    writer.BeginFamily("battle_table_fingerprint_mismatches_total",
                       "CreateBattle requests whose battle table fingerprint did not match this node: rejected (enforce mode) "
                       "or continued (warn mode).",
                       MetricType::kCounter);
    writer.Sample({{"result", "rejected"}}, eventCounters.fingerprintRejected);
    writer.Sample({{"result", "continued"}}, eventCounters.fingerprintContinued);
    writer.BeginFamily("battle_observer_seats_reclaimed_total",
                       "Observer seats reclaimed because the observer never connected (connect_timeout) or did not reconnect "
                       "in time (reconnect_timeout).",
                       MetricType::kCounter);
    writer.Sample({{"cause", "connect_timeout"}}, eventCounters.observerSeatsReclaimedConnectTimeout);
    writer.Sample({{"cause", "reconnect_timeout"}}, eventCounters.observerSeatsReclaimedReconnectTimeout);
    writer.BeginFamily("battle_spectate_frames_not_sent_total",
                       "Spectate relay and broadcast frames not handed to the Kafka producer (dropped without retry; the next "
                       "frame carries the full state).",
                       MetricType::kCounter);
    writer.Sample({}, spectateFramePublisher.SendFailures());
    writer.BeginFamily("battle_settlement_source_failures_total",
                       "Battle results whose personal settlement source could not be frozen (invalid: the terminal stays unknown) "
                       "or did not match the participants (missing / member_mismatch: no terminal is dispatched).",
                       MetricType::kCounter);
    writer.Sample({{"kind", "invalid"}}, eventCounters.settlementSourceInvalid);
    writer.Sample({{"kind", "missing"}}, eventCounters.settlementSourceMissing);
    writer.Sample({{"kind", "member_mismatch"}}, eventCounters.settlementSourceMemberMismatch);
    // 环境变量在进程内只读,抓取时现判即可;与 OutcomeSigningKeyReady 不同,这里不打日志。
    const char *outcomeSecret = std::getenv("MMORPG_MATCH_OUTCOME_SECRET_BATTLE");
    writer.BeginFamily("battle_sql_outcome_signing_key_ready",
                       "1 when this node has a usable outcome signing key (MMORPG_MATCH_OUTCOME_SECRET_BATTLE, at least 32 bytes); "
                       "0 means the outcome protocol is disabled on this node and no battle result can be committed.",
                       MetricType::kGauge);
    writer.Sample({}, OutcomeSigningKeyUsable(outcomeSecret != nullptr ? outcomeSecret : "") ? 1 : 0);
    if (pveLlmDirector)
    {
        pveLlmDirector->CollectMetrics(writer);
    }
}

void BattleRoomManager::RegisterMetrics()
{
    // 采集回调在节点 /metrics 出口所在的主 loop 上执行,与本对象同线程;只绑 WeakSelf()(AGENTS.md §11.7)。
    const bool registered = GlobalMetricsRegistry().Register(
        "battle_rooms", [weak = WeakSelf()](prometheus_text::Writer &writer)
        {
            if (const auto self = weak.lock())
            {
                self->CollectMetrics(writer);
            }
        });
    if (!registered)
    {
        LOG_ERROR << "[Metrics] collector battle_rooms is already registered";
    }
}

void BattleRoomManager::HandleIssueBattleTicket(const ::IssueBattleTicketRequest &request,
                                                ::IssueBattleTicketResponse &response)
{
    // match 已从大厅会话 metadata 取得权威 player_id(客户端请求体里没有 player_id),
    // battle 只核对名单;这里的 0 只可能是 match 侧漏填,按参数错误拒绝而非 kPlayerNotFoundInSession
    const auto playerId = request.player_id();
    if (playerId == 0 || !gNode || request.target_instance_id() != gNode->GetNodeInfo().node_uuid())
    {
        LOG_WARN << "IssueBattleTicket request lacks player_id: battle_id=" << request.battle_id();
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    auto *room = FindRoom(request.battle_id());
    if (room == nullptr)
    {
        // 房间已结束/作废:match 原样透传,客户端据此丢弃本地战斗 UI(与 GetBattleState 空响应同语义)
        LOG_DEBUG << "IssueBattleTicket room does not exist: battle_id=" << request.battle_id()
                  << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    ::eBattleTicketRole role = ::BATTLE_TICKET_ROLE_NONE;
    if (room->routingByPlayer.find(playerId) != room->routingByPlayer.end())
    {
        if (!request.spectator_operation_id().empty()) { response.mutable_error_message()->set_id(kInvalidParameter); return; }
        role = ::BATTLE_TICKET_ROLE_PARTICIPANT;
    }
    else if (room->routingByObserver.find(playerId) != room->routingByObserver.end())
    {
        const auto original = room->observerOperations.find(playerId);
        if (original == room->observerOperations.end() || original->second != request.spectator_operation_id()) {
            response.mutable_error_message()->set_id(kInvalidParameter); return;
        }
        // 补签不碰观众席期限:宽限从登记 / 断线起算,补签若能续期,反复补签就能一直占座
        role = ::BATTLE_TICKET_ROLE_OBSERVER;
    }
    else
    {
        LOG_WARN << "IssueBattleTicket player is not in this battle: battle_id=" << request.battle_id()
                 << " player_id=" << playerId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    if (!BuildAssignment(*room, playerId, role, *response.mutable_assignment()))
    {
        response.clear_assignment();
        response.mutable_error_message()->set_id(kServiceUnavailable);
        return;
    }
    LOG_INFO << "IssueBattleTicket reissuance succeeded: battle_id=" << request.battle_id()
             << " player_id=" << playerId << " role=" << ::eBattleTicketRole_Name(role);
}

// ---- 观战中继(L1)/ 全服广播(L2)(battle-spectate-tiered-fanout.md §15.4) ----

BattleRoomManager::BattleRoom *BattleRoomManager::FindSpectateChannelRoom(const uint64_t battleId,
                                                                          const std::string &targetInstanceId,
                                                                          uint32_t &rejectTip)
{
    if (!gNode || targetInstanceId != gNode->GetNodeInfo().node_uuid())
    {
        LOG_WARN << "spectate channel request rejected: target instance mismatch, battle_id=" << battleId
                 << " target_instance_id=" << targetInstanceId;
        rejectTip = kInvalidParameter;
        return nullptr;
    }
    auto *room = FindRoom(battleId);
    if (room == nullptr)
    {
        // kEntityIsNull 是 match 懒剔除观战索引的信号(同 AddObserver),别换 tip
        LOG_INFO << "spectate channel request: room does not exist, battle_id=" << battleId;
        rejectTip = kEntityIsNull;
        return nullptr;
    }
    // 停机排空之后房间已冻结,不再出帧:新挂的 gate 只会拿到一帧冻结画面再等空闲超时,升档还会白占一份全服配额。
    // 房间其实还在,不能回 kEntityIsNull(与 AddObserver 同口径,R2-BATTLE 一般-2)
    if (spectateAdmissionClosed)
    {
        LOG_INFO << "spectate channel request rejected: node is shutting down, battle_id=" << battleId;
        rejectTip = kServiceUnavailable;
        return nullptr;
    }
    // 可见性闸(同 AddObserver 第二道闸):只放行 PUBLIC,未填与 PRIVATE 一样拒。房间其实还在,不能回 kEntityIsNull
    if (room->spectateVisibility != ::SPECTATE_VISIBILITY_PUBLIC)
    {
        LOG_WARN << "spectate channel request rejected: battle is not open to spectators, battle_id=" << battleId;
        rejectTip = kInvalidParameter;
        return nullptr;
    }
    return room;
}

void BattleRoomManager::HandleAttachRelayGate(const ::AttachRelayGateRequest &request,
                                              ::AttachRelayGateResponse &response)
{
    const auto battleId = request.battle_id();
    uint32_t rejectTip = 0;
    auto *room = FindSpectateChannelRoom(battleId, request.target_instance_id(), rejectTip);
    if (room == nullptr)
    {
        response.mutable_error_message()->set_id(rejectTip);
        return;
    }
    const auto gateNodeId = request.gate_node_id();
    const auto &gateInstanceId = request.gate_instance_id();
    // fail-closed(AGENTS.md §7.2):空目标会关掉 gate 侧的目标过滤,这样的 gate 不能进中继表
    if (gateNodeId == 0 || gateInstanceId.empty())
    {
        LOG_ERROR << "AttachRelayGate invalid gate target: battle_id=" << battleId << " gate_node_id=" << gateNodeId
                  << " gate_instance_id=" << gateInstanceId;
        response.mutable_error_message()->set_id(kInvalidParameter);
        return;
    }

    response.set_battle_instance_id(gNode->GetNodeInfo().node_uuid());
    response.set_deadline_ms(room->deadlineMs);
    if (room->spectateBroadcast)
    {
        response.set_broadcast(true);
        return;
    }
    auto &attachedInstanceId = room->relayGates[gateNodeId];
    if (attachedInstanceId == gateInstanceId)
    {
        return;
    }
    attachedInstanceId = gateInstanceId;
    // 只给这台 gate 补发关键帧:它从这一刻才开始读本场,其它 gate 已有缓存
    auto frame = BuildSpectateStateFrame(*room);
    spectateFramePublisher.PublishToRelayGate(frame, gateNodeId, gateInstanceId);
    // 首台 gate 挂上时它就是全部通道,刚补的 STATE 算一次全通道发帧;之后的挂接不刷新心跳时刻(别的 gate 没收到这一帧)
    TrackSpectateChannels(*room, std::chrono::steady_clock::now());
    LOG_INFO << "AttachRelayGate succeeded: battle_id=" << battleId << " gate_node_id=" << gateNodeId
             << " gate_instance_id=" << gateInstanceId << " relay_gates=" << room->relayGates.size();
}

void BattleRoomManager::HandlePromoteSpectateBroadcast(const ::PromoteSpectateBroadcastRequest &request,
                                                       ::PromoteSpectateBroadcastResponse &response)
{
    const auto battleId = request.battle_id();
    uint32_t rejectTip = 0;
    auto *room = FindSpectateChannelRoom(battleId, request.target_instance_id(), rejectTip);
    if (room == nullptr)
    {
        response.mutable_error_message()->set_id(rejectTip);
        return;
    }

    response.set_battle_instance_id(gNode->GetNodeInfo().node_uuid());
    response.set_deadline_ms(room->deadlineMs);
    if (room->spectateBroadcast)
    {
        return;
    }
    room->spectateBroadcast = true;
    // 升档之后全部通道就是广播 topic:这一帧 STATE 每台 gate 都读得到,心跳从这里起算
    const auto now = std::chrono::steady_clock::now();
    TrackSpectateChannels(*room, now);
    PublishToAllSpectateChannels(*room, BuildSpectateStateFrame(*room), now);
    LOG_INFO << "PromoteSpectateBroadcast succeeded: battle_id=" << battleId
             << " relay_gates=" << room->relayGates.size();
}

::contracts::kafka::SpectateFrameEvent BattleRoomManager::NewSpectateFrame(const BattleRoom &room,
                                                                           const ::contracts::kafka::eSpectateFrameKind kind,
                                                                           const uint32_t roundIndex,
                                                                           const ::MessageContent &envelope) const
{
    ::contracts::kafka::SpectateFrameEvent frame;
    frame.set_battle_id(room.battleId);
    // 通道都是核对过本实例之后才开的,走到这里 gNode 恒非空;真为空时实例留空,gate 按实例不符丢弃,不会误收
    if (gNode != nullptr)
    {
        frame.set_battle_instance_id(gNode->GetNodeInfo().node_uuid());
    }
    frame.set_round_index(roundIndex);
    frame.set_kind(kind);
    frame.set_client_frame(envelope.SerializeAsString());
    frame.set_deadline_ms(room.deadlineMs);
    return frame;
}

::contracts::kafka::SpectateFrameEvent BattleRoomManager::BuildSpectateStateFrame(const BattleRoom &room) const
{
    // observer_count = 0:中继 / 广播档的观众分散在各 gate,battle 不知道人数,0 表示未知(§15.1)
    const auto state = BuildSpectatorState(room, 0);
    return NewSpectateFrame(room, ::contracts::kafka::SPECTATE_FRAME_STATE, state.state().round_index(),
                            ClientEnvelope(BattleClientPlayerNotifySpectateStateMessageId, state));
}

void BattleRoomManager::PublishSpectateTurn(const BattleRoom &room, const uint32_t roundIndex,
                                            const ::MessageContent &envelope)
{
    if (!room.spectateBroadcast && room.relayGates.empty())
    {
        return;
    }
    PublishToAllSpectateChannels(room, NewSpectateFrame(room, ::contracts::kafka::SPECTATE_FRAME_TURN, roundIndex, envelope),
                                 std::chrono::steady_clock::now());
}

void BattleRoomManager::PublishSpectateEnd(const BattleRoom &room, const ::MessageContent &envelope)
{
    if (!room.spectateBroadcast && room.relayGates.empty())
    {
        return;
    }
    PublishToAllSpectateChannels(room,
                                 NewSpectateFrame(room, ::contracts::kafka::SPECTATE_FRAME_END,
                                                  room.engine.BuildStateSnapshot().round_index(), envelope),
                                 std::chrono::steady_clock::now());
    // END 之后 gate 已收尾,不再替本场出心跳
    spectateChannelFrameAt.erase(room.battleId);
}

void BattleRoomManager::PublishToAllSpectateChannels(const BattleRoom &room,
                                                     ::contracts::kafka::SpectateFrameEvent frame,
                                                     const std::chrono::steady_clock::time_point at)
{
    if (const auto tracked = spectateChannelFrameAt.find(room.battleId); tracked != spectateChannelFrameAt.end())
    {
        tracked->second = at;
    }
    // 升档之后只发广播:每台 gate 都在读它,再逐台中继只会让 battle 的产出继续随 gate 数增长(§3 档位规则);
    // 也只有这样 TURN 与 END 才同分区保序,中继 END 不会越过广播上的最后一回合 TURN。
    if (room.spectateBroadcast)
    {
        spectateFramePublisher.PublishToBroadcast(frame);
        return;
    }
    for (const auto &[gateNodeId, gateInstanceId] : room.relayGates)
    {
        spectateFramePublisher.PublishToRelayGate(frame, gateNodeId, gateInstanceId);
    }
}

void BattleRoomManager::TrackSpectateChannels(const BattleRoom &room, const std::chrono::steady_clock::time_point lastFrameAt)
{
    spectateChannelFrameAt.try_emplace(room.battleId, lastFrameAt);
    if (spectateKeepaliveTimer.IsActive())
    {
        return;
    }
    // 每秒一拍,心跳的实际间隔在 [kSpectateChannelKeepalive, +1s) 之间,离 gate 的失联超时还远(node_command_topic.h 的静态断言)
    spectateKeepaliveTimer.RunEvery(1.0, [weak = WeakSelf()] {
        if (const auto self = weak.lock())
        {
            self->PumpSpectateKeepalive(std::chrono::steady_clock::now(), TimeSystem::NowMillisecondsUTC());
        }
    });
}

void BattleRoomManager::PumpSpectateKeepalive(const std::chrono::steady_clock::time_point now, const uint64_t nowMs)
{
    // 先挑出到点的房间再发:发帧会刷新名单上的时刻,边遍历边改容易看错
    std::vector<uint64_t> due;
    for (auto it = spectateChannelFrameAt.begin(); it != spectateChannelFrameAt.end();)
    {
        const auto *room = FindRoom(it->first);
        // 过了期限宽限,gate 已按 deadline_ms 收尾,再发只会在 gate 上建没人订阅的条目
        if (room == nullptr || (room->deadlineMs != 0 && nowMs >= room->deadlineMs + node::kafka::kSpectateDeadlineGraceMs))
        {
            it = spectateChannelFrameAt.erase(it);
            continue;
        }
        if (now - it->second >= node::kafka::kSpectateChannelKeepalive)
        {
            due.push_back(it->first);
        }
        ++it;
    }
    for (const auto battleId : due)
    {
        if (const auto *room = FindRoom(battleId); room != nullptr)
        {
            // 心跳就是一帧当前的 STATE:等结果回执期间取冻结的可见状态(BuildSpectatorState),不提前泄露终局;
            // gate 只拿它刷新空闲计时与缓存,已在看的会话不收,还没收到过状态的会话借它补上首帧 161
            PublishToAllSpectateChannels(*room, BuildSpectateStateFrame(*room), now);
        }
    }
    if (spectateChannelFrameAt.empty())
    {
        spectateKeepaliveTimer.Cancel();
    }
}
