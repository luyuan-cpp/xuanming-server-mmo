#include "player/system/player_store_client.h"
#include "core/async/coroutine_callback.h"
#include "core/system/scene_task_scope.h"

#include <boost/cobalt/task.hpp>

#include <algorithm>
#include <cstdlib>
#include <cstring>
#include <memory>
#include <utility>

#include <node_config_manager.h>
#include "muduo/base/Logging.h"
#include "muduo_grpc/channel.h"

#include "core/network/grpc_client_call.h"
#include "core/security/service_call_auth.h"
#include "engine/config/player_store_path.h"
#include "grpc_client/player_store/player_store_grpc_client.h"
#include "modules/audit/audit_outbox_stats.h"
#include "node/system/node/muduo_grpc_channel_slot.h"
#include "player/system/player_store_claim_stats.h"
#include "player/system/save_timing_stats.h"
#include "proto/common/base/common.pb.h"
#include "proto/common/base/node.pb.h"
#include "thread_context/node_context_manager.h"
#include "time/system/time.h"
#include "utils/random/random.h"

namespace
{
    constexpr auto kProfileIndex = static_cast<std::size_t>(playerstore::PLAYER_STORE_KIND_PROFILE);
    constexpr char kSavePlayerMethod[] = "/playerstore.PlayerStore/SavePlayer";
    constexpr char kLoadAndClaimMethod[] = "/playerstore.PlayerStore/LoadAndClaim";
    constexpr char kSceneCaller[] = "scene";
    constexpr char kSecretEnv[] = "MMORPG_PLAYER_STORE_SECRET_SCENE";
    // 与 go/db 的 serviceauth 同一条线,短了 go/db 也会拒绝启动。
    constexpr std::size_t kMinSecretBytes = 32;
    // 连续失败时每这么多次打一条,第一次也打。退避封顶 5s 时约等于每分钟一条。
    constexpr uint32_t kFailureLogEveryN = 12;
    // go/db 提交了却没写审计发件箱(go/db 比 scene 旧):全进程第一次和此后每这么多次打一条,发布顺序错了时不刷屏。
    constexpr uint64_t kAuditNotWrittenLogEveryN = 1000;
    // 认领到本二进制不认识的内容(行里的未知顶层字段、更新版本才有的行):全进程第一次和此后每这么多次打一条。
    // 新旧版本混跑的窗口里每次进场都会遇到,逐条打会刷屏。
    constexpr uint64_t kCarriedClaimLogEveryN = 1000;
    // 认领带了存盘序号下限、带了而 go/db 没按它抬序号:各自全进程第一次和此后每这么多次打一条。
    // 平时不出现;一个节点被误判死、玩家成批回来,或者 go/db 比 scene 旧时会连着出现,逐条打会刷屏。
    constexpr uint64_t kClaimSaveSeqFloorLogEveryN = 1000;

    template<class Reply>
    struct AttemptResult
    {
        bool accepted{false};
        std::optional<Reply> reply;
    };

    template<class Reply>
    void DeliverAttempt(const std::function<void(AttemptResult<Reply>)>& done, bool ok, const Reply* reply)
    {
        AttemptResult<Reply> result{true, std::nullopt};
        if (ok && reply != nullptr) result.reply.emplace(*reply);
        done(std::move(result));
    }

    bool IsOwnerRejection(playerstore::SavePlayerResult result)
    {
        return result == playerstore::SAVE_PLAYER_STALE_OWNER || result == playerstore::SAVE_PLAYER_NOT_HOLDER ||
               result == playerstore::SAVE_PLAYER_UNCLAIMED;
    }

    // 每次发送都重新签名:签名有时间窗,故障久了不重签就永久失败。失败时已打日志。
    template <class Request>
    std::optional<Request> SignForPlayerStore(const Request &request, const char *method)
    {
        const char *secret = std::getenv(kSecretEnv);
        if (secret == nullptr)
        {
            LOG_ERROR << "[player_store] " << kSecretEnv << " is not set";
            return std::nullopt;
        }
        auto signedRequest = request;
        if (!service_call_auth::Sign(method, signedRequest, *signedRequest.mutable_auth(), kSceneCaller, secret,
                                     TimeSystem::NowMillisecondsUTC()))
        {
            LOG_ERROR << "[player_store] failed to sign " << method << " of player " << request.player_id();
            return std::nullopt;
        }
        return signedRequest;
    }

    entt::entity PickReadyPlayerStoreNode()
    {
        auto &registry = tlsNodeContextManager.GetRegistry(common::base::PlayerStoreNodeService);
        std::vector<entt::entity> ready;
        for (auto entity : registry.view<NodeInfo, MuduoGrpcChannelPtr>())
        {
            const auto &channel = registry.get<MuduoGrpcChannelPtr>(entity);
            if (channel && channel->GetState(/*tryToConnect=*/true) == muduo_grpc::ConnectivityState::kReady)
            {
                ready.push_back(entity);
            }
        }
        if (ready.empty())
        {
            return entt::null;
        }
        return ready[tlsRandom.Rand<std::size_t>(0, ready.size() - 1)];
    }
} // namespace

bool DetachedReleaseSettled(playerstore::SavePlayerResult result)
{
    switch (result)
    {
    case playerstore::SAVE_PLAYER_COMMITTED:
    case playerstore::SAVE_PLAYER_EQUAL:
    case playerstore::SAVE_PLAYER_NO_OWNER:
    case playerstore::SAVE_PLAYER_UNCLAIMED:
    case playerstore::SAVE_PLAYER_STALE_OWNER:
    case playerstore::SAVE_PLAYER_NOT_HOLDER:
    case playerstore::SAVE_PLAYER_OLDER_SEQ:
        return true;
    default:
        return false;
    }
}


PlayerStoreClient::PlayerStoreClient(Options options)
    : lifetime(std::make_shared<Lifetime>(Lifetime{std::ref(*this)})), options(std::move(options))
{
}

PlayerStoreClient::~PlayerStoreClient()
{
    lifetime->owner.reset();
}

PlayerStoreClient* PlayerStoreClient::ResolveOwner(const std::weak_ptr<Lifetime>& original)
{
    const auto lifetime = original.lock();
    return lifetime && lifetime->owner ? &lifetime->owner->get() : nullptr;
}


bool PlayerStoreClient::Seed(Guid playerId, uint32_t storageId, uint64_t ownerEpoch, uint64_t committedSaveSeq, player_store_rows::KindBytes confirmed,
                             player_store_rows::KindBytes carried)
{
    if (HasSavesAheadOfClaim(playerId))
    {
        return false;
    }
    State &state = states[playerId];
    state.storageId = storageId;
    state.ownerEpoch = ownerEpoch;
    state.confirmed = std::move(confirmed);
    // 每次播种都整份换掉:上一次认领带回的内容不留到这一次。
    state.carried = std::move(carried);
    state.hasCarried = std::any_of(state.carried.begin(), state.carried.end(), [](const std::string &bytes) { return !bytes.empty(); });
    state.uncertain.reset();
    // 认领时库里已经把 released 清成 0。
    state.releaseCommitted = false;
    state.committedOwnerEpoch = ownerEpoch;
    state.committedSaveSeq = committedSaveSeq;
    state.backoffSec = options.retryMinSec;
    state.sentFailures = 0;
    state.unsentAttempts = 0;
    return true;
}

void PlayerStoreClient::SetOwnerEpoch(Guid playerId, uint64_t ownerEpoch)
{
    const auto it = states.find(playerId);
    if (it != states.end())
    {
        it->second.ownerEpoch = ownerEpoch;
    }
}

bool PlayerStoreClient::HasUnsettled(Guid playerId) const
{
    if (detachedInFlight.count(playerId) != 0)
    {
        return true;
    }
    const auto it = states.find(playerId);
    return it != states.end() && (it->second.inflight.has_value() || it->second.pending.has_value());
}

bool PlayerStoreClient::MayBeMarkedReleased(Guid playerId) const
{
    const auto it = states.find(playerId);
    if (it == states.end())
    {
        return false;
    }
    const State &state = it->second;
    return state.releaseCommitted || (state.inflight.has_value() && state.inflight->request.release()) ||
           (state.pending.has_value() && state.pending->options.release);
}

std::vector<Guid> PlayerStoreClient::UnsettledPlayers() const
{
    std::vector<Guid> players(detachedInFlight.begin(), detachedInFlight.end());
    for (const auto &[playerId, state] : states)
    {
        if (state.inflight.has_value() || state.pending.has_value())
        {
            players.push_back(playerId);
        }
    }
    return players;
}

bool PlayerStoreClient::Forget(Guid playerId)
{
    if (HasUnsettled(playerId))
    {
        return false;
    }
    states.erase(playerId);
    return true;
}

bool PlayerStoreClient::ReleaseUnusedClaim(Guid playerId, uint32_t schemaGen)
{
    const auto it = states.find(playerId);
    if (it == states.end() || HasUnsettled(playerId) || it->second.releaseCommitted || !SceneTaskScope::IsDurableAccepting())
    {
        return false;
    }
    State &state = it->second;
    SubmitOptions release;
    release.release = true;
    release.schemaGen = schemaGen;
    Callbacks callbacks;
    callbacks.latest = [playerId](const SaveResult &result)
    {
        if (result.status != SaveStatus::kCommitted)
        {
            // 没释放成:写权行留在本实例名下,下次登录的认领照常接管;代次被别人越过时它本来就不归本实例了。
            LOG_WARN << "[player_store] release of player " << playerId << " after an abandoned load was not committed: "
                     << playerstore::SavePlayerResult_Name(result.result) << " row_owner_epoch=" << result.rowOwnerEpoch;
        }
    };
    // 拿已确认的整行当快照:没有脏行,这一笔只带 release(confirmed 里已含认领带回的未知字段,不再接一次)。
    const player_store_rows::KindBytes rows = state.confirmed;
    const uint64_t commitMark = options.commitMark ? options.commitMark() : 0;
    return Start(playerId, state, rows, release, callbacks, commitMark) == StartResult::kSent;
}

void PlayerStoreClient::AppendCarried(const State &state, player_store_rows::KindBytes &rows)
{
    if (!state.hasCarried)
    {
        return;
    }
    for (std::size_t kind = 1; kind < player_store_rows::kKindCount; ++kind)
    {
        rows[kind] += state.carried[kind];
    }
}

PlayerStoreClient::KindSet PlayerStoreClient::DirtyKinds(const State &state, const player_store_rows::KindBytes &rows) const
{
    KindSet dirty = state.uncertain;
    for (std::size_t kind = 1; kind < player_store_rows::kKindCount; ++kind)
    {
        if (rows[kind] != state.confirmed[kind])
        {
            dirty.set(kind);
        }
    }
    return dirty;
}

const PlayerStoreClient::KindSet &PlayerStoreClient::PiggybackKinds()
{
    static const KindSet kinds = []
    {
        KindSet set;
        for (std::size_t kind = 1; kind < player_store_rows::kKindCount; ++kind)
        {
            if (player_store_rows::IsDataKind(kind) &&
                player_store_rows::RowSavePolicy(kind) == PERSIST_ROW_SAVE_PIGGYBACK)
            {
                set.set(kind);
            }
        }
        return set;
    }();
    return kinds;
}

bool PlayerStoreClient::DeferPeriodicSave(Guid playerId, const player_store_rows::KindBytes &rows)
{
    if (options.piggybackFallbackSec <= 0)
    {
        return false;
    }
    const auto it = states.find(playerId);
    // 有在途或排队时不推迟:让这份快照照常并进排队,不改排队与回调的语义。
    if (it == states.end() || it->second.inflight.has_value() || it->second.pending.has_value())
    {
        return false;
    }
    State &state = it->second;
    // 有到期的审计记录就不推迟:它们要随这一笔交出去(docs/design/player-audit-outbox.md §5.2)。
    // 这份快照此刻才取,水位就是现在的水位。
    if (options.auditDue && options.auditDue(playerId, options.commitMark ? options.commitMark() : 0))
    {
        return false;
    }
    const KindSet &piggyback = PiggybackKinds();
    // 和 Submit 同一把尺子:接上认领时带回的未知字段再比。没有带回内容时(全网同一版本的常态)不拷贝。
    KindSet dirty;
    if (state.hasCarried)
    {
        player_store_rows::KindBytes composed = rows;
        AppendCarried(state, composed);
        dirty = DirtyKinds(state, composed);
    }
    else
    {
        dirty = DirtyKinds(state, rows);
    }
    // 一定要写的情况:有别的行脏(位置照样顺带写出去);只顺带的行结果未决(库里是哪一份不知道,不能拖);
    // 上一笔带着 release 或代次落后(Start 会强制写一笔)。没有任何变化时交给 Submit 判「已落盘」,计数照旧。
    if (dirty.none() || (dirty & ~piggyback).any() || (state.uncertain & piggyback).any() ||
        state.releaseCommitted || state.committedOwnerEpoch != state.ownerEpoch)
    {
        return false;
    }
    const auto now = Now();
    if (!state.piggybackDeferredSince)
    {
        state.piggybackDeferredSince = now;
        return true;
    }
    const std::chrono::duration<double> deferred = now - *state.piggybackDeferredSince;
    return deferred.count() < options.piggybackFallbackSec;
}

PlayerStoreClient::SubmitResult PlayerStoreClient::Submit(Guid playerId, player_store_rows::KindBytes rows, const SubmitOptions &submitOptions, SaveDone done)
{
    const auto it = states.find(playerId);
    if (it == states.end())
    {
        return SubmitResult::kNotSeeded;
    }
    if (!SceneTaskScope::IsDurableAccepting()) return SubmitResult::kStopped;
    State &state = it->second;
    // 投影结果只有本二进制认识的字段。先接上认领时带回的未知字段:下面比脏、排队、发送、确认用的都是要写进库的整行。
    // 只在这里接一次;状态机内部再用的行(排队的快照、续笔用的 confirmed)都已经是整行。
    AppendCarried(state, rows);
    // 快照就是调用方此刻的内存,水位要在这时取:之后再发生的改动不在这份快照里。
    const uint64_t commitMark = options.commitMark ? options.commitMark() : 0;
    // pending 非空也算忙:回调里再次 Submit 时,这份快照比 pending 新,不能抢到它前面发出去。
    // 认领在途时同样排队,压到认领结束(类注释)。
    const bool heldForClaim = !state.inflight.has_value() && !state.pending.has_value() && ClaimInFlight(playerId);
    if (state.inflight.has_value() || state.pending.has_value() || heldForClaim)
    {
        if (!state.pending.has_value())
        {
            state.pending.emplace();
            state.pendingHeldForClaim = heldForClaim;
        }
        Pending &pending = *state.pending;
        pending.rows = std::move(rows);
        pending.commitMark = std::max(pending.commitMark, commitMark);
        // force 粘性:被覆盖的那份要求的是「一定写一笔」,这个要求不能跟着快照一起丢。
        // release 不粘:最后一份说了算,断线重连复用实体时后来的存盘要把释放撤销。
        pending.options.force = pending.options.force || submitOptions.force;
        pending.options.release = submitOptions.release;
        pending.options.schemaGen = submitOptions.schemaGen;
        if (pending.callbacks.latest)
        {
            pending.callbacks.superseded.push_back(std::move(pending.callbacks.latest));
        }
        pending.callbacks.latest = std::move(done);
        return SubmitResult::kAccepted;
    }
    Callbacks callbacks;
    callbacks.latest = std::move(done);
    switch (Start(playerId, state, rows, submitOptions, callbacks, commitMark))
    {
    case StartResult::kSent:
        return SubmitResult::kAccepted;
    case StartResult::kNothingToWrite:
        // 和已确认的内容一样:这份快照里的改动早已在库里。
        NotifyCommittedThrough(playerId, commitMark);
        return SubmitResult::kAlreadyPersisted;
    case StartResult::kSeqExhausted:
    default:
        // 不走回调:调用方还在自己的栈上,回调里的处置可能销毁它正在用的实体。
        return SubmitResult::kSeqExhausted;
    }
}

PlayerStoreClient::StartResult PlayerStoreClient::Start(Guid playerId, State &state, const player_store_rows::KindBytes &rows, const SubmitOptions &submitOptions, Callbacks &callbacks,
                                                        uint64_t commitMark)
{
    const auto compareStart = save_timing_stats::Clock::now();
    KindSet dirty = DirtyKinds(state, rows);
    save_timing_stats::ObserveSince(save_timing_stats::Stage::kCompare, compareStart);
    const bool epochBehind = state.committedOwnerEpoch != state.ownerEpoch;
    // 水位不大于这份快照的审计记录还没交出去:没有脏行也要写一笔。净变化为零的改动(先 +100 后 −100)同样有流水要交,
    // 它们只能随存盘进发件箱(docs/design/player-audit-outbox.md §5.2)。
    const bool auditDue = options.auditDue && options.auditDue(playerId, commitMark);
    if (dirty.none() && !submitOptions.release && !submitOptions.force && !state.releaseCommitted && !epochBehind && !auditDue)
    {
        return StartResult::kNothingToWrite;
    }
    std::optional<uint64_t> saveSeq = options.nextSeq(playerId);
    if (!saveSeq)
    {
        return StartResult::kSeqExhausted;
    }
    // 不低于库里已确认的序号 + 1:不大于它的必定是 OLDER_SEQ,恰好相等还会被判 EQUAL、当成提交了而实际没写。
    // 有实体时发号器已观察过认领带回的序号(InitPlayerFromAllData),这一步不改变结果;没有实体时(ReleaseUnusedClaim)
    // 进程发号器可能没见过它:别的节点墙钟快,或者那名玩家挂着超界的个人下限。
    if (*saveSeq <= state.committedSaveSeq)
    {
        saveSeq = state.committedSaveSeq + 1;
    }
    InFlight inflight;
    auto &request = inflight.request;
    request.set_player_id(playerId);
    request.set_storage_id(state.storageId);
    request.set_owner_epoch(state.ownerEpoch);
    request.set_save_seq(*saveSeq);
    request.set_schema_gen(submitOptions.schemaGen);
    request.set_instance_id(options.instanceId());
    request.set_release(submitOptions.release);
    // 审计记录随这一笔交出去:go/db 在提交存档的同一个事务里写进发件箱。到期的一笔全部带上,只在这里拷一次,重试发的是同一份请求。
    if (options.attachAudit)
    {
        options.attachAudit(playerId, commitMark, request);
    }
    inflight.carriesAudit = request.transaction_logs_size() > 0 || request.audit_snapshots_size() > 0;

    std::string stampedProfile;
    const bool stamped = options.stampProfile && dirty.any();
    if (stamped)
    {
        stampedProfile = rows[kProfileIndex];
        options.stampProfile(playerId, *saveSeq, stampedProfile);
        dirty.set(kProfileIndex);
    }
    for (std::size_t kind = 1; kind < player_store_rows::kKindCount; ++kind)
    {
        if (!dirty.test(kind))
        {
            continue;
        }
        auto *row = request.add_rows();
        row->set_kind(static_cast<playerstore::PlayerStoreKind>(kind));
        row->set_payload(stamped && kind == kProfileIndex ? stampedProfile : rows[kind]);
        inflight.confirmOnCommit[kind] = rows[kind];
    }
    inflight.sentKinds = dirty;
    // 只顺带的行跟着这一笔写出去了:推迟的计时从下一次推迟重新开始(规格 §1.1)。
    if ((dirty & PiggybackKinds()).any())
    {
        state.piggybackDeferredSince.reset();
    }
    inflight.callbacks = std::move(callbacks);
    inflight.commitMark = commitMark;
    state.inflight.emplace(std::move(inflight));
    state.backoffSec = options.retryMinSec;
    state.sentFailures = 0;
    state.unsentAttempts = 0;
    if (const std::size_t requestBytes = state.inflight->request.ByteSizeLong(); requestBytes > options.maxRequestBytes)
    {
        // 和 go/db 回 TOO_LARGE 走同一条路。排到下一轮:调用方可能还在自己的栈上,回调里的处置可能销毁它正在用的实体。
        LOG_ERROR << "[player_store] save of player " << playerId << " is " << requestBytes << " bytes, over the transport budget "
                  << options.maxRequestBytes << "; refusing it without sending";
        const std::weak_ptr<Lifetime> original = lifetime;
        options.schedule(0.0, [original, playerId, attemptGen = ++state.attemptGen]()
        {
            if (!SceneTaskScope::IsDurableAccepting()) return;
            auto* owner = ResolveOwner(original);
            if (owner == nullptr) return;
            const auto it = owner->states.find(playerId);
            if (it == owner->states.end() || !it->second.inflight || it->second.attemptGen != attemptGen) return;
            playerstore::SavePlayerResponse response;
            response.set_result(playerstore::SAVE_PLAYER_TOO_LARGE);
            owner->HandleSaveResponse(playerId, it->second, response);
        });
        return StartResult::kSent;
    }
    Attempt(playerId, state);
    return StartResult::kSent;
}

void PlayerStoreClient::Attempt(Guid playerId, State &state)
{
    if (!SceneTaskScope::IsDurableAccepting()) return;
    const uint64_t attemptGen = ++state.attemptGen;
    (void)SceneTaskScope::TryStartDurable(RunSaveAttempt(lifetime, playerId, attemptGen), "PlayerStoreSave");
}

boost::cobalt::task<void> PlayerStoreClient::RunSaveAttempt(std::weak_ptr<Lifetime> original, Guid playerId, uint64_t attemptGen)
{
    using Result = AttemptResult<playerstore::SavePlayerResponse>;
    auto submit = [&](auto done) {
        auto* owner = ResolveOwner(original);
        if (owner == nullptr) return false;
        const auto it = owner->states.find(playerId);
        if (it == owner->states.end() || !it->second.inflight || it->second.attemptGen != attemptGen) return false;
        return owner->options.send(it->second.inflight->request,
            [done = std::move(done)](bool ok, const playerstore::SavePlayerResponse* reply) {
                DeliverAttempt(done, ok, reply);
            });
    };
    auto& loop = *muduo::net::EventLoop::getEventLoopOfCurrentThread();
    auto outcome = co_await loop_async::AwaitCallback<Result>(loop, std::move(submit), Result{});
    // 最终拆除时只结束本地等待，未确认的快照仍未落定。
    if (!outcome || !SceneTaskScope::IsDurableAccepting()) co_return;
    auto* owner = ResolveOwner(original);
    if (owner == nullptr) co_return;
    const auto it = owner->states.find(playerId);
    if (it == owner->states.end() || !it->second.inflight || it->second.attemptGen != attemptGen) co_return;
    auto& state = it->second;
    const uint64_t saveSeq = state.inflight->request.save_seq();
    if (!outcome->reply)
    {
        // 已接纳但结局未知，可能已经提交。未接纳没有这次写入。
        if (outcome->accepted)
        {
            state.uncertain |= state.inflight->sentKinds;
            // 这一次发送之后还可能落库,哪怕重试先拿到了「被拒」:记下序号,下一次认领带给 go/db 作废(头文件类注释)。
            owner->NoteUnconfirmedSaveSeq(playerId, saveSeq);
        }
        owner->ScheduleRetry(playerId, state, outcome->accepted);
        co_return;
    }
    owner->UpdateUnconfirmedSaveSeqOnReply(playerId, saveSeq, *outcome->reply);
    owner->HandleSaveResponse(playerId, state, *outcome->reply);
}


void PlayerStoreClient::ScheduleRetry(Guid playerId, State &state, bool sent)
{
    // 发出去没结论的和没发出去的各自第一次、此后每 kFailureLogEveryN 次打一条,互不节流。
    uint32_t &attemptsOfThisKind = sent ? state.sentFailures : state.unsentAttempts;
    if (attemptsOfThisKind++ % kFailureLogEveryN == 0)
    {
        const uint64_t saveSeq = state.inflight->request.save_seq();
        if (sent)
        {
            LOG_ERROR << "[player_store] save of player " << playerId << " seq " << saveSeq << " has not reached a definite result after "
                      << state.sentFailures + state.unsentAttempts << " attempt(s); keeping the snapshot and retrying (metric=player_store_save_retry)";
        }
        else if (attemptsOfThisKind == 1)
        {
            // go/db 按连接寿命(MaxConnectionAge)送 GOAWAY 换连接,通道回到 IDLE,下一笔存盘必然碰上一次;退避后就发出去了(规格 §5.2「go/db 换连接之后」)。
            LOG_WARN << "[player_store] save of player " << playerId << " seq " << saveSeq
                     << " was not sent (no READY player store node, or the request could not be signed); keeping the snapshot and retrying"
                     << " (metric=player_store_save_retry)";
        }
        else
        {
            LOG_ERROR << "[player_store] save of player " << playerId << " seq " << saveSeq << " still could not be sent after "
                      << attemptsOfThisKind << " attempt(s) (no READY player store node, or the request could not be signed);"
                      << " keeping the snapshot and retrying (metric=player_store_save_retry)";
        }
    }
    const double delay = Jittered(state.backoffSec);
    state.backoffSec = std::min(state.backoffSec * 2.0, options.retryMaxSec);
    const std::weak_ptr<Lifetime> original = lifetime;
    options.schedule(delay, [original, playerId, attemptGen = state.attemptGen]()
    {
        auto* owner = ResolveOwner(original);
        if (owner == nullptr) return;
        const auto it = owner->states.find(playerId);
        if (it == owner->states.end() || !it->second.inflight || it->second.attemptGen != attemptGen) return;
        owner->Attempt(playerId, it->second);
    });
}

void PlayerStoreClient::HandleSaveResponse(Guid playerId, State &state, const playerstore::SavePlayerResponse &response)
{
    const auto &request = state.inflight->request;
    SaveResult result;
    result.result = response.result();
    result.rowOwnerEpoch = response.row_owner_epoch();
    result.rowSaveSeq = response.row_save_seq();
    result.ownerEpoch = request.owner_epoch();
    result.saveSeq = request.save_seq();
    switch (response.result())
    {
    case playerstore::SAVE_PLAYER_COMMITTED:
    case playerstore::SAVE_PLAYER_EQUAL:
    {
        result.status = SaveStatus::kCommitted;
        // 带了审计记录却没有 audit_outbox_written:go/db 不认识审计字段(比 scene 旧),存档提交了、审计被它丢了。
        // 行照常确认;审计记录不放行,留在队列里随下一笔再交(docs/design/player-audit-outbox.md §5.2、§10)。
        const bool auditWritten = !state.inflight->carriesAudit || response.audit_outbox_written();
        if (!auditWritten)
        {
            audit_outbox_stats::IncStoreTooOld();
        }
        if (!auditWritten && auditNotWrittenCount++ % kAuditNotWrittenLogEveryN == 0)
        {
            LOG_ERROR << "[player_store] save of player " << playerId << " seq " << request.save_seq()
                      << " committed, but the store did not write its " << request.transaction_logs_size() << " transaction log(s) and "
                      << request.audit_snapshots_size() << " snapshot request(s) to the audit outbox (store older than scene?);"
                      << " keeping them for the next save (total=" << auditNotWrittenCount << ", metric=audit_outbox_store_too_old)";
        }
        Finish(playerId, state, result, /*committed=*/true, auditWritten);
        return;
    }
    case playerstore::SAVE_PLAYER_NO_OWNER:
    case playerstore::SAVE_PLAYER_SCHEMA_TOO_NEW:
    case playerstore::SAVE_PLAYER_RESULT_UNSPECIFIED:
        // 写权行还没有,或者 go/db 比 scene 旧(发布顺序问题)。这笔没有提交,等它好了再试。日志和结果未知同一个节流。
        if (state.sentFailures % kFailureLogEveryN == 0)
        {
            LOG_ERROR << "[player_store] save of player " << playerId << " seq " << request.save_seq()
                      << " will retry: " << playerstore::SavePlayerResult_Name(response.result());
        }
        ScheduleRetry(playerId, state, /*sent=*/true);
        return;
    default:
        // 这一笔明确没有提交,但之前结果未知的那次发送可能已经提交了,库里是哪一份不知道,
        // 所以这些行必须并入脏集,否则改回原值的行不会被写。
        LOG_ERROR << "[player_store] save of player " << playerId << " seq " << request.save_seq()
                  << " rejected: " << playerstore::SavePlayerResult_Name(response.result())
                  << " owner_epoch=" << request.owner_epoch() << " row_owner_epoch=" << response.row_owner_epoch()
                  << " row_save_seq=" << response.row_save_seq();
        state.uncertain |= state.inflight->sentKinds;
        // 排队的快照带着同一个代次,发出去也只会再被拒,一并丢弃;代次变了的照常发。
        if (IsOwnerRejection(response.result()) && state.pending.has_value() && state.ownerEpoch == request.owner_epoch())
        {
            Pending dropped = std::move(*state.pending);
            state.pending.reset();
            if (dropped.callbacks.latest)
            {
                dropped.callbacks.superseded.push_back(std::move(dropped.callbacks.latest));
            }
            result.status = SaveStatus::kRejected;
            Fire(dropped.callbacks, result);
        }
        result.status = SaveStatus::kRejected;
        Finish(playerId, state, result, /*committed=*/false);
        return;
    }
}

void PlayerStoreClient::Fire(Callbacks &callbacks, const SaveResult &result)
{
    SaveResult superseded = result;
    superseded.superseded = true;
    for (const auto &done : callbacks.superseded)
    {
        if (done)
        {
            done(superseded);
        }
    }
    if (callbacks.latest)
    {
        callbacks.latest(result);
    }
}

void PlayerStoreClient::Finish(Guid playerId, State &state, const SaveResult &result, bool committed, bool auditWritten)
{
    InFlight finished = std::move(*state.inflight);
    state.inflight.reset();
    if (committed)
    {
        for (std::size_t kind = 1; kind < player_store_rows::kKindCount; ++kind)
        {
            if (finished.sentKinds.test(kind))
            {
                state.confirmed[kind] = std::move(finished.confirmOnCommit[kind]);
                state.uncertain.reset(kind);
            }
        }
        state.releaseCommitted = finished.request.release();
        state.committedOwnerEpoch = finished.request.owner_epoch();
        state.committedSaveSeq = finished.request.save_seq();
        // 先放行再回调:回调里可能销毁实体,那之后还没放行的会被当成没落库丢掉。
        if (auditWritten)
        {
            NotifyCommittedThrough(playerId, finished.commitMark);
        }
    }
    // 回调里可能再次 Submit(进 pending),也可能 Forget,之后不再使用 state。
    Fire(finished.callbacks, result);
    Advance(playerId);
}

void PlayerStoreClient::NotifyCommittedThrough(Guid playerId, uint64_t commitMark) const
{
    if (options.onCommittedThrough)
    {
        options.onCommittedThrough(playerId, commitMark);
    }
}

void PlayerStoreClient::Advance(Guid playerId)
{
    // pending 可能没有变化，回调也可能再次 Submit 或关闭任务准入。
    while (SceneTaskScope::IsDurableAccepting())
    {
        const auto it = states.find(playerId);
        if (it == states.end())
        {
            // 回调里销毁了实体、回收了状态(被废黜):等着落定的调用方照样要通知,否则它们永远留在表里。
            NotifySettled(playerId);
            return;
        }
        if (it->second.inflight.has_value())
        {
            return;
        }
        State &state = it->second;
        if (!state.pending.has_value())
        {
            NotifySettled(playerId);
            return;
        }
        Pending next = std::move(*state.pending);
        state.pending.reset();
        const StartResult started = Start(playerId, state, next.rows, next.options, next.callbacks, next.commitMark);
        if (started == StartResult::kSent)
        {
            return;
        }
        SaveResult outcome;
        if (started == StartResult::kNothingToWrite)
        {
            outcome.status = SaveStatus::kAlreadyPersisted;
            outcome.ownerEpoch = state.committedOwnerEpoch;
            outcome.saveSeq = state.committedSaveSeq;
            // 排队的那份和已确认的内容一样:它里面的改动早已在库里。先放行再回调,理由同 Finish。
            NotifyCommittedThrough(playerId, next.commitMark);
        }
        Fire(next.callbacks, outcome);
    }
}

void PlayerStoreClient::RunWhenSettled(Guid playerId, std::function<void()> fn)
{
    if (!HasUnsettled(playerId))
    {
        fn();
        return;
    }
    settledWaiters[playerId].push_back(std::move(fn));
}

void PlayerStoreClient::NotifySettled(Guid playerId)
{
    if (options.onSettled)
    {
        options.onSettled(playerId);
    }
    if (const auto waiters = settledWaiters.find(playerId); waiters != settledWaiters.end())
    {
        auto fns = std::move(waiters->second);
        settledWaiters.erase(waiters);
        for (const auto &fn : fns)
        {
            fn();
        }
    }
    // 回调里可能又发了一笔存盘:等它的认领接着等。
    if (HasSavesAheadOfClaim(playerId))
    {
        return;
    }
    const auto claim = claims.find(playerId);
    if (claim != claims.end() && claim->second.waitingForSettle)
    {
        claim->second.waitingForSettle = false;
        StartClaim(playerId, claim->second);
    }
}

void PlayerStoreClient::ReleaseDetached(Guid playerId, uint64_t ownerEpoch, uint32_t schemaGen, ReleaseDone done)
{
    // 同一玩家还有没落定的存盘或释放就不发(头文件注释):释放先落库会让晚到的那笔存盘被拒、丢数据;
    // 两笔释放并发时先回来的那笔会清掉 detachedInFlight 的标记,认领就不再等还在途的另一笔。
    if (HasUnsettled(playerId))
    {
        done(false, playerstore::SAVE_PLAYER_RESULT_UNSPECIFIED);
        return;
    }
    const std::optional<uint64_t> saveSeq = options.nextSeq(playerId);
    if (!saveSeq)
    {
        done(false, playerstore::SAVE_PLAYER_RESULT_UNSPECIFIED);
        return;
    }
    playerstore::SavePlayerRequest request;
    request.set_player_id(playerId);
    request.set_owner_epoch(ownerEpoch);
    request.set_save_seq(*saveSeq);
    request.set_schema_gen(schemaGen);
    request.set_instance_id(options.instanceId());
    request.set_release(true);
    detachedInFlight.insert(playerId);
    const std::weak_ptr<Lifetime> original = lifetime;
    // accepted 为假 = 没发出去(此刻没有可用节点),go/db 那边没有这一笔。
    auto complete = [original, playerId, releaseSeq = *saveSeq, done = std::move(done)](bool accepted, bool ok, const playerstore::SavePlayerResponse* response)
    {
        auto* owner = ResolveOwner(original);
        if (owner == nullptr) return;
        owner->detachedInFlight.erase(playerId);
        // 先记账再回调:下面的回调和落定通知都可能立刻发起认领。这一笔不重试,发出去却没有回音的话之后还可能落库、
        // 把 released 置 1:记下序号,下一次认领带给 go/db 作废(头文件类注释)。
        const bool replied = ok && response != nullptr;
        if (replied)
        {
            owner->UpdateUnconfirmedSaveSeqOnReply(playerId, releaseSeq, *response);
        }
        else if (accepted)
        {
            owner->NoteUnconfirmedSaveSeq(playerId, releaseSeq);
        }
        done(replied, response != nullptr ? response->result() : playerstore::SAVE_PLAYER_RESULT_UNSPECIFIED);
        owner = ResolveOwner(original);
        if (owner != nullptr && !owner->HasUnsettled(playerId))
        {
            owner->NotifySettled(playerId);
        }
    };
    const bool accepted = options.send(request, [complete](bool ok, const playerstore::SavePlayerResponse* response)
    {
        complete(/*accepted=*/true, ok, response);
    });
    if (!accepted) complete(/*accepted=*/false, /*ok=*/false, nullptr);
}

void PlayerStoreClient::UpdateUnconfirmedSaveSeqOnReply(Guid playerId, uint64_t saveSeq, const playerstore::SavePlayerResponse &response)
{
    const bool committed =
        response.result() == playerstore::SAVE_PLAYER_COMMITTED || response.result() == playerstore::SAVE_PLAYER_EQUAL;
    if (!committed)
    {
        // 回了话但没提交。这一次发送到此为止,仍然记下:同一笔请求更早的一次发送可能还在路上(那一次没有回音时已经记过,
        // 这里取大不变);传输层如果替我们重发过,还在路上的也是这个序号。
        NoteUnconfirmedSaveSeq(playerId, saveSeq);
    }
    // 回包说明写权行到过哪个序号:提交了就是这一笔的序号;被拒时是应答带回的写权行序号(go/db 锁着写权行读到的已提交值;
    // 没读到写权行就拒的带 0:没有写权行的 NO_OWNER,进事务前就拒的 INVALID、TOO_LARGE 与按行种类判的 SCHEMA_TOO_NEW)。
    // 写权行的序号只升不降,不大于它的请求(这一笔也在内)再也提交不了。
    ClearUnconfirmedSaveSeqThrough(playerId, committed ? saveSeq : response.row_save_seq());
}

void PlayerStoreClient::NoteUnconfirmedSaveSeq(Guid playerId, uint64_t saveSeq)
{
    uint64_t &noted = unconfirmedSaveSeq[playerId];
    noted = std::max(noted, saveSeq);
}

void PlayerStoreClient::ClearUnconfirmedSaveSeqThrough(Guid playerId, uint64_t rowSaveSeq)
{
    // 写权行的序号只升不降(存盘要求更大的序号才提交,认领取大):它到过 rowSaveSeq,不大于它的请求就再也提交不了。
    const auto noted = unconfirmedSaveSeq.find(playerId);
    if (noted != unconfirmedSaveSeq.end() && noted->second <= rowSaveSeq)
    {
        unconfirmedSaveSeq.erase(noted);
    }
}

uint64_t PlayerStoreClient::UnconfirmedSaveSeq(Guid playerId) const
{
    const auto noted = unconfirmedSaveSeq.find(playerId);
    return noted == unconfirmedSaveSeq.end() ? 0 : noted->second;
}

double PlayerStoreClient::Jittered(double delaySec) const
{
    return options.jitter ? options.jitter(delaySec) : delaySec;
}

PlayerStoreClient::Clock::time_point PlayerStoreClient::Now() const
{
    return options.now ? options.now() : Clock::now();
}

void PlayerStoreClient::RequestClaim(Guid playerId)
{
    if (!SceneTaskScope::IsDurableAccepting()) return;
    const auto [it, inserted] = claims.try_emplace(playerId);
    if (!inserted)
    {
        return;
    }
    if (HasSavesAheadOfClaim(playerId))
    {
        it->second.waitingForSettle = true;
        return;
    }
    StartClaim(playerId, it->second);
}

bool PlayerStoreClient::HasPendingClaim(Guid playerId) const
{
    return claims.count(playerId) != 0;
}

void PlayerStoreClient::StartClaim(Guid playerId, Claim &claim)
{
    claim.deadline = Now() + std::chrono::duration_cast<Clock::duration>(std::chrono::duration<double>(options.claimBudgetSec));
    claim.backoffSec = options.retryMinSec;
    AttemptClaim(playerId, claim);
}

void PlayerStoreClient::AttemptClaim(Guid playerId, Claim &claim)
{
    if (!SceneTaskScope::IsDurableAccepting()) return;
    // 每次发送之前都要求这名玩家没有未落定的存盘,重试也一样(第一次 RequestClaim 等过)。认领带着存盘序号下限:
    // 一笔还在重试的存盘如果已经记了序号,认领把写权行抬到它,那笔的重试就会收到 EQUAL、被当成提交了而实际没写。
    // 调用方今天不会在载入期间发存盘或空行释放,这里不把它押在调用方身上:等落定了由 NotifySettled 重新开始。
    // 为这次认领压着的快照不等:它等的是认领(类注释)。
    if (HasSavesAheadOfClaim(playerId))
    {
        claim.waitingForSettle = true;
        return;
    }
    auto request = options.claimRequest(playerId);
    if (!request)
    {
        FinishClaim(playerId, nullptr);
        return;
    }
    // 本实例为这名玩家发出去、还没确认提交的存盘:让 go/db 在认领的事务里把写权行的序号抬到不低于它,晚到的就落不了地
    // (头文件类注释)。每次发送都重新取。此刻这名玩家没有未落定的存盘(上面刚核过),这个值盖住了已经有结局的全部请求。
    // 认领在途期间提交的快照压着不发(Submit);空行释放由调用方先判 HasPendingClaim。万一发了,回包那里(RunClaimAttempt)会发现并重新认领。
    if (const uint64_t saveSeqFloor = UnconfirmedSaveSeq(playerId); saveSeqFloor != 0)
    {
        request->set_save_seq_floor(saveSeqFloor);
        player_store_claim_stats::IncSaveSeqFloorCarried();
        if (claimSaveSeqFloorCount++ % kClaimSaveSeqFloorLogEveryN == 0)
        {
            LOG_INFO << "[player_store] claim of player " << playerId << " carries save_seq_floor " << saveSeqFloor
                     << ": an earlier save of this instance was sent but never confirmed as committed, the claim voids it (total="
                     << claimSaveSeqFloorCount << ", metric=player_store_claim_save_seq_floor)";
        }
    }
    const uint64_t attemptGen = ++claim.attemptGen;
    (void)SceneTaskScope::TryStartDurable(
        RunClaimAttempt(lifetime, playerId, attemptGen, std::move(*request)), "PlayerStoreClaim");
}

boost::cobalt::task<void> PlayerStoreClient::RunClaimAttempt(std::weak_ptr<Lifetime> original, Guid playerId,
    uint64_t attemptGen, playerstore::LoadAndClaimRequest request)
{
    using Result = AttemptResult<playerstore::LoadAndClaimResponse>;
    auto submit = [&](auto done) {
        auto* owner = ResolveOwner(original);
        if (owner == nullptr) return false;
        return owner->options.sendClaim(request,
            [done = std::move(done)](bool ok, const playerstore::LoadAndClaimResponse* reply) {
                DeliverAttempt(done, ok, reply);
            });
    };
    auto& loop = *muduo::net::EventLoop::getEventLoopOfCurrentThread();
    auto outcome = co_await loop_async::AwaitCallback<Result>(loop, std::move(submit), Result{});
    if (!outcome || !SceneTaskScope::IsDurableAccepting()) co_return;
    auto* owner = ResolveOwner(original);
    if (owner == nullptr) co_return;
    const auto it = owner->claims.find(playerId);
    if (it == owner->claims.end() || it->second.attemptGen != attemptGen) co_return;
    const auto& response = outcome->reply;
    if (!response)
    {
        owner->ScheduleClaimRetry(playerId, it->second);
        co_return;
    }
    // 应答带着写权行此刻的序号:认领成功时是按下限抬过之后的值,被拒时是库里原来的值(没读到写权行就拒的带 0)。
    // 写权行到过它,不大于它的旧请求再到 go/db 只会是 EQUAL 或 OLDER_SEQ,记录可以清。
    owner->ClearUnconfirmedSaveSeqThrough(playerId, response->save_seq());
    if (response->result() != playerstore::LOAD_AND_CLAIM_CLAIMED)
    {
        // 认领在途时待入场条目被新路由覆盖,带去的旧代次被拒(库里已越过它,或者同代次归了别人):路由已经给了更新的代次,
        // 立刻用它再认领一次,预算照旧(规格 §9 第 9 条第二款)。每次都要求代次严格变大,不会空转。
        std::optional<playerstore::LoadAndClaimRequest> current;
        if (response->result() == playerstore::LOAD_AND_CLAIM_STALE_OWNER || response->result() == playerstore::LOAD_AND_CLAIM_NOT_HOLDER)
        {
            current = owner->options.claimRequest(playerId);
        }
        if (current && current->owner_epoch() > request.owner_epoch())
        {
            LOG_INFO << "[player_store] claim of player " << playerId << " at owner_epoch " << request.owner_epoch() << " was refused ("
                     << playerstore::LoadAndClaimResult_Name(response->result()) << ", row owner_epoch " << response->owner_epoch()
                     << ") while the route moved to owner_epoch " << current->owner_epoch() << "; claiming again with the newer epoch";
            owner->AttemptClaim(playerId, it->second);
            co_return;
        }
        owner->FinishClaim(playerId, &*response);
        co_return;
    }

    if (const uint64_t unconfirmed = owner->UnconfirmedSaveSeq(playerId); unconfirmed != 0)
    {
        // 认领成功了,还有记录没被盖住。
        if (response->save_seq() >= request.save_seq_floor())
        {
            // 这次带的下限 go/db 照办了,多出来的是这次发送之后才记下的:不用这次的结果建实体,带着新的下限再认领一次
            // (认领幂等,预算照旧)。调用方今天不会在载入期间发存盘,这里只是不把这条不变量押在调用方身上。
            LOG_WARN << "[player_store] claim of player " << playerId << " landed before an unconfirmed save of this instance was recorded"
                     << " (save_seq " << unconfirmed << " above the claimed " << response->save_seq() << "); claiming again with the larger floor";
            owner->ScheduleClaimRetry(playerId, it->second);
            co_return;
        }
        // go/db 没按下限抬序号:它比 scene 旧,不认识 save_seq_floor(发布顺序应当是 go/db 先)。和没有这个字段时一样照常进场,
        // 记录留着,下一次认领再带。计数导出到 /metrics,告警 ScenePlayerStoreClaimFloorIgnored(deploy/k8s/player-store-alerts.yaml)。
        player_store_claim_stats::IncSaveSeqFloorIgnored();
        if (owner->claimSaveSeqFloorIgnoredCount++ % kClaimSaveSeqFloorLogEveryN == 0)
        {
            LOG_ERROR << "[player_store] claim of player " << playerId << " asked for save_seq_floor " << request.save_seq_floor()
                      << " but the store answered save_seq " << response->save_seq()
                      << " (store older than scene?); an earlier unconfirmed save of this instance may still land (total="
                      << owner->claimSaveSeqFloorIgnoredCount << ", metric=player_store_claim_save_seq_floor_ignored)";
        }
    }

    player_store_rows::KindBytes confirmed;
    player_store_rows::KindBytes carried;
    std::size_t carriedRows = 0;
    std::size_t newerRows = 0;
    for (const auto &row : response->rows())
    {
        const auto kind = static_cast<std::size_t>(row.kind());
        // 更新版本才有的行:不读、不播种。本二进制不会写它,库里那一行原样留着(player_store_projection.h IsNewerKind)。
        if (player_store_rows::IsNewerKind(kind))
        {
            ++newerRows;
            continue;
        }
        // 剩下不是数据行的只有退役号(旧分行布局的 1、2、5):按现在的分行解读别的布局写的行会丢字段(规格 §1.1)。
        if (!player_store_rows::IsDataKind(kind))
        {
            LOG_ERROR << "[player_store] claim of player " << playerId << " returned a retired kind " << kind
                      << " (a row from a retired row layout; the project has not launched, rebuild the database)";
            owner->FinishClaim(playerId, nullptr);
            co_return;
        }
        // 这一行里本二进制不认识的顶层字段:取出来随播种存下,之后每次写这一行都接回去(头文件类注释)。
        if (owner->options.carriedBytes)
        {
            if (!owner->options.carriedBytes(row.payload(), carried[kind]))
            {
                LOG_ERROR << "[player_store] claim of player " << playerId << " returned a row of kind " << kind
                          << " that cannot be parsed; refusing the entry";
                owner->FinishClaim(playerId, nullptr);
                co_return;
            }
            carriedRows += carried[kind].empty() ? 0 : 1;
        }
        confirmed[kind] = row.payload();
    }
    // 全网同一版本、也没有退役字段残留时两个数都是 0,不打。全进程第一次和此后每 kCarriedClaimLogEveryN 次打一条。
    if ((carriedRows != 0 || newerRows != 0) && owner->carriedClaimCount++ % kCarriedClaimLogEveryN == 0)
    {
        LOG_INFO << "[player_store] claim of player " << playerId << " holds data this build does not know: unknown top-level fields in "
                 << carriedRows << " row(s) are carried back on every write, " << newerRows
                 << " row(s) of newer kinds are left untouched (total=" << owner->carriedClaimCount
                 << ", metric=player_store_claim_carried)";
    }
    if (!owner->Seed(playerId, response->storage_id(), response->owner_epoch(), response->save_seq(), std::move(confirmed), std::move(carried)))
    {
        LOG_ERROR << "[player_store] claim of player " << playerId << " landed while a save is unsettled; refusing the entry";
        owner->FinishClaim(playerId, nullptr);
        co_return;
    }
    owner->FinishClaim(playerId, &*response);
}


void PlayerStoreClient::ScheduleClaimRetry(Guid playerId, Claim &claim)
{
    if (Now() >= claim.deadline)
    {
        // 结论有人等着用(Options::claimOutcomeRequired):认领也许已经落地,按没有结论收尾,调用方就得猜代次。按退避接着试。
        if (options.claimOutcomeRequired && options.claimOutcomeRequired(playerId))
        {
            if (!claim.pastBudget)
            {
                claim.pastBudget = true;
                LOG_WARN << "[player_store] claim of player " << playerId << " has no usable result after " << claim.failedAttempts + 1
                         << " attempt(s), but a live entity depends on its outcome; retrying until the store answers";
            }
        }
        else
        {
            LOG_ERROR << "[player_store] claim of player " << playerId << " has no usable result after " << claim.failedAttempts + 1
                      << " attempt(s) (outcome unknown, or its save_seq_floor missed a save recorded while it was in flight);"
                      << " giving up this entry (metric=player_store_claim_budget_exhausted)";
            FinishClaim(playerId, nullptr);
            return;
        }
    }
    ++claim.failedAttempts;
    const double delay = Jittered(claim.backoffSec);
    claim.backoffSec = std::min(claim.backoffSec * 2.0, options.retryMaxSec);
    const std::weak_ptr<Lifetime> original = lifetime;
    options.schedule(delay, [original, playerId, attemptGen = claim.attemptGen]()
    {
        auto* owner = ResolveOwner(original);
        if (owner == nullptr) return;
        const auto it = owner->claims.find(playerId);
        if (it == owner->claims.end() || it->second.attemptGen != attemptGen) return;
        owner->AttemptClaim(playerId, it->second);
    });
}

void PlayerStoreClient::FinishClaim(Guid playerId, const playerstore::LoadAndClaimResponse *response)
{
    claims.erase(playerId);
    const bool refused = response != nullptr && response->result() != playerstore::LOAD_AND_CLAIM_CLAIMED;
    options.onClaimed(playerId, response);
    // 放在回调之后:复用实体的入场在回调里完成(采纳代次、取消退出),那时再提交的快照并进压着的这份,一起按新状态发。
    ReleaseHeldForClaim(playerId, refused);
}

bool PlayerStoreClient::ClaimInFlight(Guid playerId) const
{
    const auto it = claims.find(playerId);
    return it != claims.end() && !it->second.waitingForSettle;
}

bool PlayerStoreClient::HasSavesAheadOfClaim(Guid playerId) const
{
    if (detachedInFlight.count(playerId) != 0)
    {
        return true;
    }
    const auto it = states.find(playerId);
    return it != states.end() && (it->second.inflight.has_value() || (it->second.pending.has_value() && !it->second.pendingHeldForClaim));
}

void PlayerStoreClient::ReleaseHeldForClaim(Guid playerId, bool claimRefused)
{
    const auto it = states.find(playerId);
    // 回调里又发起了认领(复用时路由把代次推高了):接着压到那一次结束。
    if (it == states.end() || !it->second.pendingHeldForClaim || ClaimInFlight(playerId))
    {
        return;
    }
    if (claimRefused)
    {
        DropSaveHeldForClaim(playerId);
        return;
    }
    it->second.pendingHeldForClaim = false;
    Advance(playerId);
}

void PlayerStoreClient::DropSaveHeldForClaim(Guid playerId)
{
    const auto it = states.find(playerId);
    if (it == states.end() || !it->second.pendingHeldForClaim)
    {
        return;
    }
    it->second.pendingHeldForClaim = false;
    if (it->second.pending.has_value())
    {
        Pending dropped = std::move(*it->second.pending);
        it->second.pending.reset();
        SaveResult outcome;
        outcome.superseded = true;
        Fire(dropped.callbacks, outcome);
    }
    Advance(playerId);
}

bool ValidatePlayerStoreStartup(std::string &error)
{
    if (!player_store_rows::ValidatePersistGroups(error))
    {
        return false;
    }
    const char *secret = std::getenv(kSecretEnv);
    if (secret == nullptr || std::strlen(secret) < kMinSecretBytes)
    {
        error = std::string(kSecretEnv) + " must be set to at least " + std::to_string(kMinSecretBytes) + " bytes";
        return false;
    }
    return true;
}

bool SendPlayerStoreSaveOverGrpc(const playerstore::SavePlayerRequest &request, PlayerStoreClient::SendDone done)
{
    const auto signedRequest = SignForPlayerStore(request, kSavePlayerMethod);
    if (!signedRequest)
    {
        return false;
    }
    const entt::entity node = PickReadyPlayerStoreNode();
    if (node == entt::null)
    {
        return false;
    }
    playerstore::SendPlayerStoreSavePlayer(
        tlsNodeContextManager.GetRegistry(common::base::PlayerStoreNodeService), node, *signedRequest,
        [done = std::move(done)](const GrpcCallOutcome &outcome, const playerstore::SavePlayerResponse *reply)
        {
            done(outcome.ok() && reply != nullptr, reply);
        });
    return true;
}

bool SendPlayerStoreClaimOverGrpc(const playerstore::LoadAndClaimRequest &request, PlayerStoreClient::ClaimDone done)
{
    const auto signedRequest = SignForPlayerStore(request, kLoadAndClaimMethod);
    if (!signedRequest)
    {
        return false;
    }
    const entt::entity node = PickReadyPlayerStoreNode();
    if (node == entt::null)
    {
        return false;
    }
    playerstore::SendPlayerStoreLoadAndClaim(
        tlsNodeContextManager.GetRegistry(common::base::PlayerStoreNodeService), node, *signedRequest,
        [done = std::move(done)](const GrpcCallOutcome &outcome, const playerstore::LoadAndClaimResponse *reply)
        {
            done(outcome.ok() && reply != nullptr, reply);
        });
    return true;
}
