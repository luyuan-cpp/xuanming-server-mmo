#include "muduo/net/EventLoop.h"
#include "muduo/base/Logging.h"

#include "node/system/node/node_entry.h"
#include "node/system/etcd/etcd_transport.h"
#include "node/system/node/client_endpoint.h"
#include "infra/agones/agones_client_endpoint_source.h"
#include "infra/agones/agones_gameserver_lifecycle.h"

#include "handler/rpc/battle_handler.h"
// 生成骨架:proto/battle/battle_node.proto 重生成后由生成器写出
// handler/grpc/battle_node.h(class BattleNodeImpl : muduo_grpc::Service,形态同 scene 的
// handler/grpc/scene_node_service.h:全部在节点 EventLoop 线程上执行,不创建线程)。
#include "handler/grpc/battle_node.h"
#include "logic/battle_room_manager.h"
#include "logic/pve_llm_director.h"
#include "client/battle_client_edge.h"
#include "client/network_probe_security.h"
#include "battle_admission_advertise.h"
#include "node/system/node/node_admission_publisher.h"
#include "battle_fault_point.h"
#include "battle_security.h"
#include "node_config_manager.h"
#include "time/comp/timer_task_comp.h"

#include "data/battle_table_fingerprint.h"
#include "data/table_battle_data_provider.h"

#include "proto/common/base/common.pb.h"
#include "proto/common/base/node.pb.h"

#include "table/code/skill_table.h"
#include "table/code/buff_table.h"
#include "table/code/cooldown_table.h"
#include "table/code/skillpermission_table.h"
#include "table/code/dungeon_table.h"
#include "table/code/monster_table.h"
#include "table/code/item_table.h"

#include <chrono>
#include <memory>
#include <optional>
#include <string>
#include <utility>
#include <cstdlib>
#include <filesystem>

using namespace muduo;
using namespace muduo::net;

namespace
{

    // Agones 排空标签键(集群外入口 D83)。跨语言字符串契约:Fleet 的
    // allocationOverflow.labels 与运维手动 `kubectl label gs` 用的是同一个键
    // (部署生成器 tools/scripts/lib/k8s_client_entry.ps1),改名必须两边同改。
    // lifecycle 只看键是否存在、不看值;解除排空 = 删掉标签。
    constexpr char kAgonesDrainLabelKey[] = "mmorpg.io/drain";

    // EventLoop 心跳周期(D84)。worker 在心跳超过 LifecycleOptions.loopStaleAfter(默认 10s)
    // 未更新时停发 /health,让 Agones 判 Unhealthy 并替换卡死的实例;周期必须远小于该阈值。
    constexpr double kLoopHeartbeatIntervalSec = 1.0;

    // 可分配状态对账周期(R6,battle_admission_advertise.h)。每拍只比对内存与回读,不一致才写 etcd;
    // 周期决定开闸 / 排空 / 解除排空最迟多久被 match 看到(排空标签本身每 5s 读一次,LifecycleOptions.drainPollInterval)。
    constexpr double kAdmissionAdvertiseIntervalSec = 1.0;

    // 计划排空的进程缺省预算:0 = 关闭(docs/design/scene-node-planned-drain.md §9)。等一局打完要几分钟,只有宽限期跟着
    // 调大才有意义:K8s 部署按 -BattleTerminationGracePeriodSeconds(缺省 330 秒 = 一局的成局期限 300 秒 + 停机 25 秒 + 余量)
    // 注入 MMORPG_PLANNED_DRAIN_BUDGET_SECONDS;没注入的(本机起进程)SIGTERM 行为与以前相同。
    constexpr std::chrono::seconds kBattlePlannedDrainDefaultBudget{0};

    // 日志用:"ip:port";未设置(podip 形态的 client_endpoint)打 "(unset)"。
    std::string EndpointForLog(const EndpointComp &endpoint)
    {
        if (endpoint.ip().empty() && endpoint.port() == 0)
        {
            return "(unset)";
        }
        return endpoint.ip() + ":" + std::to_string(endpoint.port());
    }

    // Agones 生命周期(D81–D84):房间是单元,第一个房间建出之前 allocate、最后一个房间移除之后回 Ready。
    // 放在 SetAfterStart 里:此时 gRPC server 已监听、etcd 已发布、直连面已装好,进程确实能接房间了,
    // 才有资格 POST /ready(提前 Ready 会让 Agones 把还接不住客户端的实例标成可分配)。
    // 非 Agones 环境(本地 / Deployment + hostPort)读不到 AGONES_SDK_HTTP_PORT,或 Windows 构建没有 curl
    // 传输层(未定义 MMORPG_AGONES_CURL):一律 StartDisabled —— 不起线程、不发 HTTP、许可恒放行。
    void StartAgonesLifecycle()
    {
        auto &lifecycle = agones::GameServerLifecycle::Instance();
        const auto agonesEnv = agones::ReadAgonesEnv();
        std::unique_ptr<agones::HttpTransport> transport;
        if (agonesEnv.enabled)
        {
            transport = agones::MakeDefaultHttpTransport();
        }
        if (transport == nullptr)
        {
            LOG_INFO << "battle Agones lifecycle disabled (enabled=" << agonesEnv.enabled
                     << ", transport=" << (agonesEnv.enabled ? "unavailable" : "n/a") << ")";
            lifecycle.StartDisabled();
            return;
        }

        // 与 scene 的差别:battle 开启 EventLoop 心跳绑定(D84)与排空标签(D83)。
        agones::LifecycleOptions options;
        options.requireLoopHeartbeat = true;
        options.drainLabelKey = kAgonesDrainLabelKey;
        lifecycle.Start(std::move(transport), agonesEnv.BaseUrl(), std::move(options));
    }

    // 一拍可分配状态对账。写 etcd 与回读对账在 core(node_admission_publisher.h,与 scene 共用);battle 只决定期望值,
    // 并按自己的上下文打日志。只在 loop 线程调用(MutableNodeInfo 断言 loop 线程)。
    void ReconcileAdvertisedAdmission(Node &node, const battle_admission::AdmissionPhase phase,
                                      battle_admission::AdvertisePolicy &policy)
    {
        const bool grantsPermits = BattleNodeImpl::LifecycleGrantsPermits();
        const auto desired = battle_admission::DesiredAdvertised(phase, grantsPermits);
        const auto result = node_admission::Reconcile(node, desired, policy);
        if (result.action == battle_admission::AdvertiseAction::kNone)
        {
            return;
        }
        const char *observedName = result.observed ? battle_admission::ToString(*result.observed) : "absent";
        if (result.action == battle_admission::AdvertiseAction::kResend)
        {
            // 上次写出 kResendAfter 之后回读仍不一致:多半是 Put 静默丢了(etcd 抖动、传输流重建),也可能是 watch 回读滞后。
            LOG_WARN << "battle admission readback still stale; re-advertising to etcd: admission="
                     << battle_admission::ToString(desired) << " observed=" << observedName;
        }
        else
        {
            LOG_INFO << "battle admission advertised to etcd: admission=" << battle_admission::ToString(desired)
                     << " observed=" << observedName << " gate=" << battle_admission::ToString(phase)
                     << " lifecycle_grants_permits=" << (grantsPermits ? 1 : 0);
        }
    }

    // battle 节点运行时状态:match 控制面 gRPC 服务 + 客户端直连面。
    // 房间状态本身在 BattleRoomManager 单例里(纯内存,崩溃即战斗作废,设计文档 §8)。
    // gate → battle 的客户端消息 gRPC 中继(BattleClientPlayerGrpcImpl)已随收缩删除
    // (turn-based §22 D66/D67):直连是战斗唯一通路。
    struct BattleRuntimeContext
    {
        // match → battle 内部 gRPC(CreateBattle / DestroyBattle / AddObserver / RemoveObserver /
        // IssueBattleTicket)
        std::unique_ptr<BattleNodeImpl> battleNodeService;
        // 客户端直连面(设计文档 §18):装在节点自身 TCP 端口上,票据握手 + 战斗消息就地派发
        std::shared_ptr<BattleClientEdge> clientEdge;
        // 可分配状态发布(R6,battle_admission_advertise.h):对账决策状态 + loop 上每 kAdmissionAdvertiseIntervalSec 一拍的定时器。
        // 定时器回调只弱持有决策状态与准入闸、经 gNode 访问节点(AGENTS §11.7);定时器随 context 析构取消,context 晚于 Node 析构。
        std::shared_ptr<battle_admission::AdvertisePolicy> admissionAdvertise =
            std::make_shared<battle_admission::AdvertisePolicy>();
        TimerTaskComp admissionAdvertiseTimer;
        // 可选异步 PvE LLM 慢脑导演(默认关闭;寿命绑定 Node 主 EventLoop,停机前显式 Stop 并解绑)。
        std::shared_ptr<battle_ai::PveLlmDirector> pveLlmDirector;
    };

    // 启动门禁:空 battle_token_secret 在生产模式下**拒绝启动**(照 gate 的
    // ValidateGateTokenSecretOrDie:弱入口必须由显式运行模式 BATTLE_RUN_MODE 授权,
    // 配置里恰好少了一项不算授权)。同时校验 battle_max_connections=0 只在 dev/test 合法。
    // 调用时机必须晚于 Node 构造(LoadConfigs 之后),所以放在 configure 回调第一句。
    void ValidateBattleClientEdgeConfigOrDie()
    {
        const auto &resolution = battle_security::ResolveRunModeOnce();
        if (!resolution.recognized)
        {
            LOG_WARN << "Unrecognized " << battle_security::kRunModeEnv << "='" << resolution.raw
                     << "', falling back to run_mode=prod. Valid values: prod|dev|test.";
        }
        const auto mode = resolution.mode;
        if(mode==battle_security::RunMode::kProd&&!network_probe::Enabled())
            LOG_FATAL << "Production battle must enable GLOBAL_MATCH_ENABLED and use global transactional authority placement";
        const auto &deploy = gNodeConfigManager.GetBaseDeployConfig();

        switch (battle_security::ClassifyTokenSecret(deploy.battle_token_secret(), mode))
        {
        case battle_security::TokenSecretVerdict::kEnforce:
            LOG_INFO << "Battle direct-connect ticket verification ENFORCED, run_mode="
                     << battle_security::RunModeName(mode);
            // 非空只是最低门槛。§18.6 的两条硬要求也在这里守:≥32 字节(HMAC-SHA256 输出
            // 32 字节,更短的密钥把暴力搜索空间塌到密钥长度上,票据可伪造为任意玩家),
            // 且 ≠ GateTokenSecret(分域:任一泄露不影响另一侧,D24)。prod 拒启,dev/test 只 WARN。
            switch (battle_security::ClassifySecretStrength(deploy.battle_token_secret(),
                                                            deploy.gate_token_secret()))
            {
            case battle_security::SecretStrengthVerdict::kOk:
                break;
            case battle_security::SecretStrengthVerdict::kTooShort:
                if (battle_security::IsNonProdMode(mode))
                {
                    LOG_WARN << "battle_token_secret is shorter than "
                             << battle_security::kMinTokenSecretBytes
                             << " bytes; tolerated only because run_mode=" << battle_security::RunModeName(mode);
                }
                else
                {
                    LOG_FATAL << "Refusing to start: battle_token_secret must be at least "
                              << battle_security::kMinTokenSecretBytes << " bytes while run_mode=prod.";
                }
                break;
            case battle_security::SecretStrengthVerdict::kSameAsGate:
                if (battle_security::IsNonProdMode(mode))
                {
                    LOG_WARN << "battle_token_secret equals gate_token_secret; tolerated only because run_mode="
                             << battle_security::RunModeName(mode)
                             << ". Production must use a distinct secret (trust-domain separation).";
                }
                else
                {
                    LOG_FATAL << "Refusing to start: battle_token_secret equals gate_token_secret while run_mode=prod"
                              << " (trust domains must be separate, design D24).";
                }
                break;
            }
            break;
        case battle_security::TokenSecretVerdict::kDevBypass:
            LOG_WARN << "SECURITY WARNING: battle_token_secret is EMPTY and "
                     << battle_security::kRunModeEnv << "=" << battle_security::RunModeName(mode)
                     << " -- direct-connect ticket signatures will NOT be verified."
                     << " NEVER run this configuration in production.";
            break;
        case battle_security::TokenSecretVerdict::kRefuse:
            // LOG_FATAL 会 abort:带着空密钥的 battle 直连面等于谁拿到 battle_id 都能进房
            LOG_FATAL << "Refusing to start: battle_token_secret is empty while run_mode=prod."
                      << " Set BattleTokenSecret in etc/base_deploy_config.yaml, or set "
                      << battle_security::kRunModeEnv << "=dev|test for a local run.";
            break;
        }

        if (deploy.battle_max_connections() == 0 && !battle_security::IsNonProdMode(mode))
        {
            LOG_FATAL << "Refusing to start: battle_max_connections=0 while run_mode=prod."
                      << " Set BattleMaxConnections in etc/base_deploy_config.yaml (1..65535).";
        }
    }

    // 启动:故障演练用的故障点(battle_fault_point.h)。只在 dev / test 运行模式下点名开启;生产模式或认不出的名字一律不开、打 ERROR,
    // 照常启动(只是演练开关,开不了不影响服务)。开启时另往 stderr 直写一行 armed,演练脚本认它(tools/scripts/lib/fault_drill_common.ps1)。
    void ConfigureFaultPoint()
    {
        const char *raw = std::getenv(battle_fault_point::kEnv);
        const auto resolution =
            battle_fault_point::Resolve(raw != nullptr ? std::string_view(raw) : std::string_view{}, battle_security::CurrentRunMode());
        switch (resolution.verdict)
        {
        case battle_fault_point::Verdict::kNotRequested:
            break;
        case battle_fault_point::Verdict::kArmed:
            LOG_WARN << "[FaultPoint] armed: " << battle_fault_point::Name(resolution.point)
                     << " -- this process exits on purpose when the point is reached (fault drill only)";
            battle_fault_point::AnnounceArmed(resolution.point);
            break;
        case battle_fault_point::Verdict::kRefusedInProd:
            LOG_ERROR << "[FaultPoint] " << battle_fault_point::kEnv << " is set but " << battle_security::kRunModeEnv
                      << " is not dev or test; fault points stay disabled";
            break;
        case battle_fault_point::Verdict::kUnknownName:
            LOG_ERROR << "[FaultPoint] unknown fault point name in " << battle_fault_point::kEnv
                      << "; fault points stay disabled";
            break;
        }
        BattleRoomManager::Instance().SetFaultPoint(resolution.point);
    }

    // 启动:客户端直连的准入参数(client/battle_connection_admission.h,与 gate 的 ConfigureConnectionAdmissionOrDie 同一做法)。
    // 总量上限就是 battle_max_connections(0 只在 dev/test,取硬上限);新建连接速率闸缺省由它推导,
    // BATTLE_ACCEPT_RATE_PER_SECOND / BATTLE_ACCEPT_BURST 可覆盖。两个变量写错就拒绝启动:带着一个没人知道的速率上限
    // 跑起来,比起不来更难查。在上面的门禁之后、Install 之前调。
    void ConfigureClientAdmissionOrDie(BattleClientEdge &edge)
    {
        const auto effectiveMaxConnections = static_cast<uint32_t>(edge.EffectiveMaxConnections());
        std::string error;
        const auto rateLimit = battle_connection_admission::ResolveRateLimit(
            std::getenv(battle_connection_admission::kAcceptRateEnv),
            std::getenv(battle_connection_admission::kAcceptBurstEnv), effectiveMaxConnections, error);
        // 未验签预算(与 gate 同一份规则,docs/design/gate-connection-admission-control.md P0-2):缺省由上限推导,
        // BATTLE_PREAUTH_* 可覆盖,写错同样拒启。
        const auto preAuthBudget =
            rateLimit ? battle_connection_admission::ResolvePreAuthBudget(
                            std::getenv(battle_connection_admission::kPreAuthBudgetEnv),
                            std::getenv(battle_connection_admission::kPreAuthEarlyDropStartEnv),
                            std::getenv(battle_connection_admission::kPreAuthEvictableAgeEnv), effectiveMaxConnections,
                            error)
                      : std::nullopt;
        // 按来源限速(与 gate 同一份规则,设计稿 P2-2):缺省关闭,BATTLE_SOURCE_RATE_PER_SECOND 打开;写错同样拒启。
        std::optional<battle_connection_admission::RateLimit> sourceRateLimit;
        const bool sourceRateResolved =
            preAuthBudget && battle_connection_admission::ResolveSourceRateLimit(
                                 std::getenv(battle_connection_admission::kSourceRateEnv),
                                 std::getenv(battle_connection_admission::kSourceBurstEnv), sourceRateLimit, error);
        if (!rateLimit || !preAuthBudget || !sourceRateResolved)
        {
            LOG_FATAL << "Refusing to start: " << error;
            return;
        }
        edge.ConfigureAdmission(*rateLimit, *preAuthBudget, sourceRateLimit);
        const auto suggestedSource = accept_admission::DefaultSourceRateLimit(effectiveMaxConnections);
        LOG_INFO << "Battle client connection admission ENFORCED at accept, max_connections=" << effectiveMaxConnections
                 << " accept_rate_per_second=" << rateLimit->perSecond << " accept_burst=" << rateLimit->burst
                 << " preauth_early_drop_start=" << preAuthBudget->earlyDropStart
                 << " preauth_budget=" << preAuthBudget->full
                 << " preauth_evictable_age_ms=" << preAuthBudget->minEvictableAge.count()
                 << " source_rate_per_second=" << (sourceRateLimit ? sourceRateLimit->perSecond : 0)
                 << " source_burst=" << (sourceRateLimit ? sourceRateLimit->burst : 0)
                 << " (overrides: " << battle_connection_admission::kAcceptRateEnv << " / "
                 << battle_connection_admission::kAcceptBurstEnv << ", " << battle_connection_admission::kPreAuthBudgetEnv
                 << " / " << battle_connection_admission::kPreAuthEarlyDropStartEnv << " / "
                 << battle_connection_admission::kPreAuthEvictableAgeEnv << ", " << battle_connection_admission::kSourceRateEnv
                 << " / " << battle_connection_admission::kSourceBurstEnv << "; suggested per-source "
                 << suggestedSource.perSecond << "/s burst " << suggestedSource.burst
                 << ", applies to public source addresses only)";
    }

    struct BattleNodeHooks
    {
        // 表加载完成钩子:battle 依赖 Skill/Buff/Cooldown/SkillPermission/Monster/Dungeon/Item
        // 七张表(引擎经 TableBattleDataProvider 读取,2026-09-17 起含 Item:战斗内用药效果读表)。
        // 这里只做就绪校验:空表说明数据目录配置有问题,尽早在日志里暴露。
        struct TableLoadHandler
        {
            static std::shared_ptr<const BattleRewardConfig> &ProcessBattleRewards()
            {
                static std::shared_ptr<const BattleRewardConfig> rewards;
                return rewards;
            }

            static void OnLoaded()
            {
                // 奖励配置独立于配置表包(docs/design/config-table-hot-reload.md §16 第 3 条):
                // 只在启动边界读一次文件,之后随每次热更的 TableSet 复用并校验物品引用。
                std::filesystem::path rewardPath = "etc/battle_rewards.json";
                if (const char *overridePath = std::getenv("BATTLE_REWARD_CONFIG_PATH"); overridePath && *overridePath)
                {
                    rewardPath = overridePath;
                }
                auto bootProvider = std::make_shared<turnbattle::TableBattleDataProvider>();
                if (!bootProvider->LoadBattleRewards(rewardPath.string()))
                {
                    LOG_FATAL << "Battle reward config rejected: " << rewardPath.string();
                }
                ProcessBattleRewards() = bootProvider->SharedRewards();
            }

            static bool Validate(std::string &err)
            {
                const auto skillRows = SkillTableManager::Instance().FindAll().data_size();
                const auto buffRows = BuffTableManager::Instance().FindAll().data_size();
                const auto dungeonRows = DungeonTableManager::Instance().FindAll().data_size();
                const auto monsterRows = MonsterTableManager::Instance().FindAll().data_size();
                if (skillRows == 0 || buffRows == 0 || dungeonRows == 0 || monsterRows == 0)
                {
                    err = "battle critical combat tables (Skill/Buff/Dungeon/Monster) must not be empty";
                    return false;
                }
                if (const auto &rewards = ProcessBattleRewards())
                {
                    TableSet staged;
                    staged.itemTable = ItemTableManager::Instance().CurrentSnapshot();
                    if (!turnbattle::TableBattleDataProvider::ValidateRewardsAgainst(*rewards, staged, err))
                    {
                        return false;
                    }
                }
                return true;
            }

            static void OnCommitted(const std::shared_ptr<const TableSet> &tableSet)
            {
                const auto skillRows = SkillTableManager::Instance().FindAll().data_size();
                const auto buffRows = BuffTableManager::Instance().FindAll().data_size();
                const auto cooldownRows = CooldownTableManager::Instance().FindAll().data_size();
                const auto permissionRows = SkillPermissionTableManager::Instance().FindAll().data_size();
                const auto dungeonRows = DungeonTableManager::Instance().FindAll().data_size();
                const auto monsterRows = MonsterTableManager::Instance().FindAll().data_size();
                const auto itemRows = ItemTableManager::Instance().FindAll().data_size();

                LOG_INFO << "battle combat tables active: skill=" << skillRows
                         << " buff=" << buffRows
                         << " cooldown=" << cooldownRows
                         << " skill_permission=" << permissionRows
                         << " dungeon=" << dungeonRows
                         << " monster=" << monsterRows
                         << " item=" << itemRows;

                if (itemRows == 0)
                {
                    LOG_WARN << "battle Item table is empty:all battle items unavailable(ITEM actions will be rejected)";
                }
                if (skillRows == 0 || buffRows == 0 || dungeonRows == 0 || monsterRows == 0)
                {
                    LOG_ERROR << "battle critical combat tables are empty;turn engine cannot create battles;check table data directory";
                }

                const auto &fp = turnbattle::BattleTableFingerprint::Refresh();
                LOG_INFO << "battle combat table fingerprint: table_fingerprint=" << fp;

                auto provider = std::make_shared<turnbattle::TableBattleDataProvider>(
                    tableSet, ProcessBattleRewards());
                BattleRoomManager::Instance().RegisterTableProvider(fp, std::move(provider), true);
            }
        };

        // 客户端地址来源工厂(集群外入口 D79 / D81):只在 CLIENT_ENDPOINT_SOURCE=agones 时,由 Node 在
        // 构造期(InitRpcServer,etcd 分配与发布之前)调用一次,向本机 Agones sidecar 取
        // status.address + ports["client"] 作为自报的 client_endpoint(有界阻塞,最坏约 60s)。
        // Agones 未启用(无 AGONES_SDK_HTTP_PORT / AGONES_ENABLED=0)或本构建没有 curl 传输层(Windows)时
        // 返回 nullptr,Node 随即致命退出 —— 配了 agones 来源却不在 Agones 里跑是部署错误,fail-closed。
        struct ClientEndpointSourceFactory
        {
            static std::unique_ptr<client_endpoint::ExternalSource> Make()
            {
                return agones::MakeClientEndpointSourceFromEnv();
            }
        };

        // 刻意不声明 KafkaCommandType:battle 不消费 battle-{id} topic。
        //
        // 上下行的当前口径(直连收缩后,turn-based §22 D66-D68):
        //   * 客户端上行:只有本节点 TCP 端口上的直连面(BattleClientEdge);gate 与路由服
        //     都拒绝 BattleClientPlayer 的上行,不再有 gRPC 中继。
        //   * 客户端下行:战斗帧 BattleRoomManager::PushBattleFrame 只走直连,无活直连即丢弃;
        //     只有 NotifyBattleAssigned / NotifyBattleStart 经 PushLobbyAnnouncement 在无直连时
        //     回落 Kafka gate-cmd 的 PushToPlayerEvent(它们发生在直连建立之前)。
        //   * 控制面(match→battle 的 CreateBattle/DestroyBattle/AddObserver/
        //     RemoveObserver/IssueBattleTicket):恒走 gRPC,不受直连影响 —— 调用方是
        //     Go 服务,而自家 RPC0 信封没有请求关联 id,配不出应答
        //     (选型定谳见 docs/design/battle-transport-decision.md)。
        //   * 结算 / 确认 / 对局结果事件:恒走 Kafka producer;不再有任何 gate 绑定事件。
    };

} // namespace

int main(int argc, char *argv[])
{
    if (const auto exitCode = table_bundle::RunValidateTablesCli(argc, argv, &BattleNodeHooks::TableLoadHandler::Validate))
    {
        return *exitCode;
    }
    // 检查旧的 NODE_ETCD_TRANSPORT 环境变量(etcd 只剩 muduo_h2 传输;设成 grpc 会打 WARN),须在 Node 构造前调用。
    etcd_transport::InstallFromEnv();
    return node::entry::RunSimpleNodeMainWithOwnedContext<BattleHandler, BattleRuntimeContext, BattleNodeHooks>(
        common::base::BattleNodeService,
        // Match是全局SQL终局权威，按框架全局池发现，不限当前zone；个人奖励只由其持久Inbox重投。
        // gate/scene旧路由仍来自快照，不在这里新增玩家位置查询。
        Node::CanConnectNodeTypeList{common::base::MatchNodeService},
        // 只发现 Match(docs/design/connection-fanout-subsetting-20261106.md §3.4)。自身类型 Battle 不在里面:battle 是全服
        // 一个池,按前缀看同类每台都要看全部 battle(B² 项);这里只看本节点自己那一条发现键,劫持检测、注册自检与
        // 可分配状态对账的回读(node_admission::Observed)都只找自己。选号读全服分配清单,不靠同类快照。
        Node::DiscoveryNodeTypeList{common::base::MatchNodeService},
        [](Node &node, BattleRuntimeContext &context)
        {
            node.MutableNodeInfo().set_physical_region(network_probe::PhysicalRegion());
            // 可分配状态(R6):etcd 首次发布带的是 CLOSED;建房准入闸打开、Agones 放行许可之后,由对账定时器改写成 OPEN
            // (battle_admission_advertise.h)。启动窗口里 match 据此不选本节点,不必等建房被准入闸拒绝、再熔断 30 秒。
            node.MutableNodeInfo().set_admission(NODE_ADMISSION_CLOSED);
            if(network_probe::Enabled())
            {
                if(network_probe::PhysicalRegion()==0||network_probe::Secret().size()<32)
                    LOG_FATAL << "Global matching requires a nonzero PHYSICAL_REGION and a MATCH_PROBE_SECRET of at least 32 bytes";
            }
            // gRPC 服务要在 etcd 端口分配之前注册:框架看到 HasGrpcServices()
            // 为真才会派生 gRPC 端口(TCP + 30000)并在 server 就绪后发布服务发现
            // (node_allocator.cpp / PublishDiscoveryAfterGrpcReady)。context 先于 Node 构造、晚于 Node 析构,
            // 满足「服务必须活过 Node」(方法表闭包捕获服务的 this)。
            context.battleNodeService = std::make_unique<BattleNodeImpl>(*node.GetLoop());
            node.RegisterGrpcService(*context.battleNodeService);

            // 客户端直连面(设计文档 §18):先过安全门禁,再装配。
            ValidateBattleClientEdgeConfigOrDie();
            ConfigureFaultPoint();
            context.clientEdge = std::make_shared<BattleClientEdge>();
            ConfigureClientAdmissionOrDie(*context.clientEdge);
            BattleRoomManager::Instance().SetClientEdge(context.clientEdge.get());
            // 房间数、滞留房间与几类只打采样日志的事件计数挂到节点的 Prometheus 出口(设了 MMORPG_METRICS_PORT 才有出口,
            // node.cpp 的 StartMetricsExporter;2026-11-27 起,原来只有日志)。
            BattleRoomManager::Instance().RegisterMetrics();
            {
                const char *rawAutoAi = std::getenv("MMORPG_PVE_MONSTER_AI_ENABLED");
                const bool autoAiEnabled =
                    rawAutoAi == nullptr ||
                    (std::string_view(rawAutoAi) != "0" && std::string_view(rawAutoAi) != "false");
                BattleRoomManager::Instance().SetAutoHumanLikePveAiEnabled(autoAiEnabled);
                if (!autoAiEnabled)
                {
                    LOG_INFO << "MMORPG_PVE_MONSTER_AI_ENABLED=0; automatic human-like PvE monster AI disabled";
                }
                const auto llmConfig = battle_ai::LoadPveLlmConfigFromEnv();
                if (llmConfig.enabled)
                {
                    context.pveLlmDirector = battle_ai::PveLlmDirector::Create(*node.GetLoop(), llmConfig);
                    BattleRoomManager::Instance().SetPveLlmDirector(context.pveLlmDirector);
                }
            }
            {
                bool sendsValid = true;
                const char *rawSends = std::getenv(BattleRoomManager::kSqlOutcomeSendsPerPumpEnv.data());
                const std::size_t sendsPerPump = BattleRoomManager::ResolveSqlOutcomeSendsPerPump(
                    rawSends != nullptr ? std::string_view(rawSends) : std::string_view{}, &sendsValid);
                if (!sendsValid)
                {
                    LOG_WARN << "Invalid " << BattleRoomManager::kSqlOutcomeSendsPerPumpEnv.data()
                             << " value; falling back to default sends_per_pump=" << sendsPerPump;
                }
                BattleRoomManager::Instance().SetSqlOutcomeSendsPerPump(sendsPerPump);
            }

            // 房间 = Agones 单元(D82 / D85):房间表(battle_room_table.h,只能经 Emplace / Erase 增删)
            // 每次插表 / 移除恰好回调一次,转发到 GameServerLifecycle 的单元计数,key = battle_id(活跃房间之间唯一)。
            // lifecycle 是进程级静态单例,寿命覆盖 EventLoop,回调里不捕获任何对象。
            // lifecycle 为 Disabled 时这两个调用只记账、不发 HTTP。
            BattleRoomManager::Instance().SetRoomLifecycleHooks(BattleRoomManager::RoomLifecycleHooks{
                [](const uint64_t battleId)
                { agones::GameServerLifecycle::Instance().OnUnitCreated(battleId); },
                [](const uint64_t battleId)
                { agones::GameServerLifecycle::Instance().OnUnitDestroyed(battleId); }});

            // 节点自身的 TCP 端口(NodeInfo.endpoint,框架分配并发布到 etcd)原本挂的是节点间
            // RpcCodec。battle 以 PROTOCOL_GRPC 注册(node.cpp 按 IsGrpcOnlyNodeType 设
            // protocol_type),发现方 node_connector 按 protocol_type 分派,只会拨它的 gRPC 端口、
            // 不会经这个 TCP 端口握手 —— 所以可以把它整个让给客户端直连
            //(与 gate main.cpp 覆写 GetTcpServer 回调同一时机:StartRpcServer 之后)。
            node.SetAfterStart([&context](Node &n)
                               {
                context.clientEdge->Install(n.GetTcpServer());

                // 两个地址都打出来(集群外入口 D76):endpoint 是集群内身份(直连面监听在它的端口上),
                // client_endpoint 是自报的客户端可达地址(未设置 = podip 形态,客户端直接用 endpoint);
                // client_facing 是票据里真正下发的地址(ClientFacing,与 BuildAssignment 同一规则)。
                // NodeInfo 由 Node 持有且跨线程读写不同步;此处在 loop 线程读取。
                const auto &info = n.GetNodeInfo();
                const bool required = n.ClientEndpointRequired();
                const auto clientFacing = client_endpoint::ClientFacing(info, required);
                LOG_INFO << "battle client direct connection endpoint ready: endpoint=" << EndpointForLog(info.endpoint())
                         << " client_endpoint=" << EndpointForLog(info.client_endpoint())
                         << " client_facing=" << (clientFacing ? EndpointForLog(*clientFacing) : std::string("(none)"))
                         << " client_endpoint_required=" << (required ? 1 : 0)
                         << " max_connections=" << gNodeConfigManager.GetBaseDeployConfig().battle_max_connections()
                         << " run_mode=" << battle_security::RunModeName(battle_security::CurrentRunMode());
                if (!clientFacing)
                {
                    // Node 构造期已校验过 CLIENT_ENDPOINT_*,正常走不到;真走到了每张票都会签发失败
                    // (CreateBattle / AddObserver / IssueBattleTicket 一律 kServiceUnavailable),必须响。
                    LOG_ERROR << "battle has no client-reachable address:all ticket issuance will be rejected(fail-closed)";
                }

                // 直连面装好之后才起 Agones lifecycle:POST /ready 意味着可分配,分配出去的房间
                // 玩家马上就要来连直连面。
                StartAgonesLifecycle();

                // EventLoop 心跳(D84):/health 只在 loop 还在转时才发。lifecycle 为 Disabled 时只是一次
                // 原子写,没有读者。lifecycle 是静态单例,回调不捕获任何对象(§11.7 无需 weak 绑定)。
                n.GetLoop()->runEvery(kLoopHeartbeatIntervalSec, []
                                      { agones::GameServerLifecycle::Instance().TouchLoopHeartbeat(); });

                // 最后才开建房准入闸(battle_admission_gate.h):etcd 发布早于本回调,match 可能已经拨过来;
                // 开闸之前 lifecycle 还是默认的 Disabled,许可会不经 allocate 放行,所以那段时间的 CreateBattle
                // 由闸拒绝(UNAVAILABLE battle_not_allocatable,match 换节点)。开闸之后才走正常的许可判定。
                if (!context.battleNodeService->OpenAdmission())
                {
                    LOG_WARN << "battle shutdown started before startup completed;room admission gate remains closed";
                }

                // 可分配状态对账(R6,battle_admission_advertise.h):不在本回调里直接写 etcd —— 正常启动时服务键的 PutIfAbsent
                // 刚发出、还没回,维护预备启动时甚至还没发,此刻 Put 会抢在注册 CAS 之前把服务键建出来。由定时器在注册链空闲、
                // 回读看得到自己的键之后把 CLOSED 改写成 OPEN,之后跟进 Agones 排空 / 解除排空;停机关闸当场另对账一次(closeSource)。
                // 回调只弱持有准入闸与决策状态,经 gNode 访问节点,不捕获 this / Node(AGENTS §11.7)。
                context.admissionAdvertiseTimer.RunEvery(
                    kAdmissionAdvertiseIntervalSec,
                    [gate = context.battleNodeService->AdmissionGateView(),
                     policy = std::weak_ptr<battle_admission::AdvertisePolicy>(context.admissionAdvertise)]
                    {
                        const auto admission = gate.lock();
                        const auto state = policy.lock();
                        if (admission == nullptr || state == nullptr || gNode == nullptr)
                        {
                            return;
                        }
                        ReconcileAdvertisedAdmission(*gNode, admission->Phase(), *state);
                    }); });

            // 停机收尾,顺序固定:
            //   0) 关建房准入闸(终态)。必须先于作废:本 hook 返回后框架才进入 gRPC 排空,排空期间已收完的
            //      CreateBattle 照常派发,已放行、还排在 loop 队列里的许可回调也会在本任务之后执行 —— 不先关闸,
            //      它们会在作废之后照常建房、发确认事件,房间随进程退出无声丢失。关闸与作废在同一个 loop 任务里,
            //      排在后面的建房在守护段第 1 道闸或许可回调里的复核时必被拒
            //      (UNAVAILABLE battle_not_allocatable,match 换节点),与 lifecycle 当时的状态无关;
            //      房间不再增加;
            //   1) 所有房间停定时器、关直连,不铸造任何终局(scene 侧 reaper 按冻结到期解冻,设计文档 §3.2)。
            //      观众:还在打的房间发 166 SOURCE_LOST 并清退(不发 ABORTED,作废只由 match 的持久 ABORT 宣布);
            //      有待提交终局的房间不发,排空窗口内拿到决定再照常发 END(2026-11-05 更正,原文「观众不收 SpectateEnd」已过时)。
            //      已算出、还没拿到 SQL 决定的终局立即再提交一轮,还在打的房间由 match 在权威截止后判 ABORT;
            //      房间留在表里,拿到决定才删,不回 Ready;
            //   2) 断开全部客户端直连;
            //   3) 停 Agones lifecycle worker 并 join(Stop 幂等)。
            //      Stop 经取消令牌中止在途的 allocate / health 等,
            //      不等满超时,通常毫秒级、最坏约 1s(libcurl 空闲期进度回调粒度;grpc-muduo-transport.md §15.16)。
            //      关闸时作用域已在当前 loop 拒绝本地等待；Stop 之后投回的许可只释放 RAII，不重复处理调用。
            //      刻意**不**调 /shutdown:SIGTERM 通常就是 Agones 删 Pod 发来的,再回敬 /shutdown 是递归删除。
            // 框架随后进入 gRPC 排空(全部在 loop 内:停听、两段 GOAWAY、已收完的调用照常派发,约 3s 硬上限;
            // docs/design/grpc-muduo-transport.md §15.10),并 flush Kafka producer。
            // 2026-10-23 修复(审计 r2-battle#2):第 1) 步已算出、还没拿到 SQL 决定的终局不作废,立即再提交一轮;
            // 下面的排空谓词等它们落定,拆除前钩子才装停止闸。
            auto closeSource = [&context](Node &n)
                                   {
                // accept 处的准入闸同一刻关源:之后的新直连在建 TcpConnection 之前就以 RST 拒掉(reason = shutting_down)。
                // 下面替换连接回调留作第二道:准入回调要等 Install 之后才装上。
                if (context.clientEdge)
                {
                    context.clientEdge->CloseSource();
                }
                // 只替换后续新连接的回调；既有连接保留原 DOWN 回调，ConnectionCount 归零前不能签 P1。
                if (n.IsServiceStarted()) {
                    n.GetTcpServer().setConnectionCallback([](const TcpConnectionPtr& conn) { if (conn->connected()) conn->forceClose(); });
                    n.GetTcpServer().setMessageCallback([](const TcpConnectionPtr& conn, muduo::net::Buffer* buffer, Timestamp) { buffer->retrieveAll(); conn->forceClose(); });
                }
                context.battleNodeService->CloseAdmission();
                // 关闸当场把 CLOSED 对账进 etcd,不等下一拍:match 越早看到,越少白拨(被拒的建房还会让它熔断本节点 30 秒)。
                // 写不出去(注册链不空闲 / 回读看不到自己的键)时内存里已是 CLOSED,定时器后续几拍或框架的重注册会补上。
                if (const auto gate = context.battleNodeService->AdmissionGateView().lock())
                {
                    ReconcileAdvertisedAdmission(n, gate->Phase(), *context.admissionAdvertise);
                }
                BattleRoomManager::Instance().BeginRoomShutdown("node_shutdown");
                if (context.clientEdge)
                {
                    context.clientEdge->DisconnectAll("node_shutdown");
                }
                agones::GameServerLifecycle::Instance().Stop(); };
            node.SetBeforeShutdown(closeSource);
            node.SetMaintenanceInboundRelay(); // match已接收调用的下游；直连客户端/建房根单独关闭。
            node.SetMaintenanceSourceClose(closeSource);
            node.SetMaintenanceRelayStop([](Node &) { BattleRoomManager::Instance().StopSqlOutcomes(); });
            // 停机排空门:补提交的 v1 终局都拿到 COMPLETE / ABORT 才放行收尾,出站到 match 的通道在此之前一直可用
            // (FinalizeShutdownInLoop 才关)。有界:Node 的排空预算(node.cpp kShutdownDrainBudget,15s)到了照常收尾,
            // battle 的 terminationGracePeriodSeconds(tools/scripts/lib/k8s_client_entry.ps1 New-BattleFleetYaml 默认 30s)
            // 覆盖这段等待。没有待提交终局时立即为真。
            // 单例寿命覆盖 loop,回调不捕获任何对象。
            node.SetShutdownDrainComplete([&context](Node &)
                                          { return (!context.clientEdge || context.clientEdge->ConnectionCount() == 0) && BattleRoomManager::Instance().CanFinishShutdownOutcomeFlush(); });
            // 拆除前钩子:出站通道已关,但停止闸之后仍可能有在途调用的失败回调到达(FinalizeTeardownInLoop 先调本钩子、后等
            // 本地完成排空),由 outcomeStopping_ 吞掉,不产生副作用(2026-11-05 更正)。停止闸在这里才装,
            // 并把排空预算内仍没落定的终局逐局打进日志(match 在权威截止后判 ABORT)。
            node.SetBeforeTeardown([&context](Node &)
                                   {
                                       BattleRoomManager::Instance().SetPveLlmDirector(nullptr);
                                       if (context.pveLlmDirector)
                                       {
                                           context.pveLlmDirector->Stop();
                                           context.pveLlmDirector.reset();
                                       }
                                       BattleRoomManager::Instance().StopSqlOutcomes();
                                   });

            // 计划排空(docs/design/scene-node-planned-drain.md §4.1、§9):SIGTERM 先只关建房准入、不作废在打的房间,
            // 等它们自然打完、终局拿到 SQL 决定(房间离表)再进普通停机;到预算还没打完的照旧走上面的停机收尾
            // (match 在权威截止后判 ABORT)。Agones 形态的排空标签本来就是这个语义(关准入、房间归零后回 Ready)。
            // 进程缺省关闭,K8s 部署按 battle 宽限期注入 MMORPG_PLANNED_DRAIN_BUDGET_SECONDS 打开(kBattlePlannedDrainDefaultBudget)。
            node.SetPlannedDrain(
                [&context](Node &n)
                {
                    context.battleNodeService->CloseAdmission();
                    // 关闸当场把 CLOSED 对账进 etcd,与 closeSource 同一个理由:match 越早看到,越少白拨。
                    if (const auto gate = context.battleNodeService->AdmissionGateView().lock())
                    {
                        ReconcileAdvertisedAdmission(n, gate->Phase(), *context.admissionAdvertise);
                    }
                    LOG_INFO << "[PlannedDrain] battle admission closed; waiting for live rooms to finish. rooms="
                             << BattleRoomManager::Instance().RoomCount();
                },
                [](Node &)
                { return BattleRoomManager::Instance().RoomCount() == 0; },
                kBattlePlannedDrainDefaultBudget);
        });
}
