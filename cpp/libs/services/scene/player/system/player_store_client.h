#pragma once

#include <bitset>
#include <chrono>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <memory>
#include <optional>
#include <string>
#include <unordered_map>
#include <unordered_set>
#include <vector>

#include "engine/config/player_store_path.h"
#include "engine/core/type_define/type_define.h"
#include "player/system/player_store_projection.h"
#include "proto/player_store/player_store.pb.h"

namespace boost::cobalt { template<class T> struct task; }

enum class PlayerStoreSaveStatus : uint8_t
{
    kCommitted,        // 已提交(COMMITTED 或 EQUAL)
    kAlreadyPersisted, // 排队的快照没有变化,不需要写
    kRejected,         // 明确没有提交,原因看 result;序号饱和时 result 是 UNSPECIFIED
};

struct PlayerStoreSaveResult
{
    PlayerStoreSaveStatus status{PlayerStoreSaveStatus::kRejected};
    playerstore::SavePlayerResult result{playerstore::SAVE_PLAYER_RESULT_UNSPECIFIED};
    uint64_t rowOwnerEpoch{0};
    uint64_t rowSaveSeq{0};
    // kCommitted、kRejected 是这一笔的代次和序号;kAlreadyPersisted 是上一次提交的值,没提交过是 0。
    uint64_t ownerEpoch{0};
    uint64_t saveSeq{0};
    // 这份快照发出之前就被更新的快照取代了:它没有被写,这里的结局属于取代它的那份。
    bool superseded{false};
};

// 玩家存盘的状态机(规格见 docs/design/player-save-direct-commit.md §5.1)。
//
// 每个玩家同时只有一个在途存盘。结果未知就用同样的内容、同一个序号、同一个代次重试,直到拿到明确结果
// 才发下一笔;在途期间到来的新快照覆盖 pending,排队的是完整快照,所以覆盖不丢行。
//
// 状态以 Guid 为键放在这里,不挂在实体上:实体销毁时存盘还可能在途,结果要有地方落。
// 存盘未落定时不能重新播种(Seed 返回 false),所以迟到的回包不可能改到重新加载之后的状态。
//
// 新旧版本混跑时,一行里可能有本二进制不认识的顶层字段(更新版本加的,或已退役字段的残留)。它们不进内存,
// 认领时按行取出、随播种存在这里(State::carried),之后每次收到投影结果都先接上它们再比脏、再发送:
// 本二进制改了一行里自己认识的字段,整行重写时不会把不认识的那部分抹掉(混版本设计 §4.2)。
// 更新版本才有的行不播种、不比脏、不写,库里那一行原样留着。
//
// 发出去却没确认提交的存盘可能晚到(规格 §3.1、§9 第 12 条)。go/db 判存盘只看代次、持有者、序号,本实例同代次重新认领之后
// 前两项和原来一样:认领之前发出、当时没提交的请求,更早的一次发送如果还卡在路上,晚到时序号比库里大就会被判提交,
// 和新实体的行拼在一起。所以这里按玩家记下「发出去了、还没等到 COMMITTED / EQUAL 的最大序号」(unconfirmedSaveSeq),
// 认领时作为 save_seq_floor 带给 go/db,由它在认领的事务里把写权行的序号抬到不低于这个值,晚到的只会是 EQUAL 或 OLDER_SEQ。
// 这张表不跟着 Forget 清:它管的正是状态被回收之后才晚到的请求。本进程重启后实例标识换了,旧请求过不了持有者那一关,不用记。
// 前提:本进程用这个实例标识发 SavePlayer 的只有这一个状态机(PlayerLifecycleSystem::PlayerStore,一个进程一个)。
// 绕开它另发存盘,或者同一个实例标识下再建一个状态机,那边发出的序号不在这张表里,认领带出去的下限就盖不住。
//
// 认领和存盘互相排队:认领先等这名玩家在途的存盘落定(RequestClaim);认领在途期间(已发出,或在两次重试之间)
// 新提交的快照压在 pending 里不发(pendingHeldForClaim),认领结束之后才发:成功就按认领播种的状态发,被拒就不发、
// 按被取代收掉。载入时没有实体,不会有快照进来(等认领期间实体被更新的路由丢弃的,压着的那份由 DropSaveHeldForClaim 作废);
// 换了客户端复用实体时实体还活着,它的存盘就排在认领后面,
// 认领结果未知也不按预算放弃,一直等到有结论(Options::claimOutcomeRequired;docs/design/player-save-direct-commit.md §9 第 13 条)。和认领并发的存盘会让认领带出去的序号下限盖不住它、认领只能作废重来。
//
// 传输、定时器、发号都是注入的,单测用假实现。单线程语义:所有入口都在 scene 逻辑线程上。
// 回包与定时器只借用实例身份。持久任务由所属 Scene loop 持有，排空前仍处理真实回包。
class PlayerStoreClient
{
public:
    using SaveStatus = PlayerStoreSaveStatus;
    using SaveResult = PlayerStoreSaveResult;

    // 恰好调用一次,不捕获实体句柄:回调时实体可能已经销毁,用 Guid 重新查。
    using SaveDone = std::function<void(const SaveResult &)>;

    struct SubmitOptions
    {
        // 最终存盘:提交后释放写权。没有脏行也要发,挂机下线是常态,不发的话写权永远不释放。
        bool release{false};
        // 没有脏行也要发一笔:调用方要的就是一次确定的提交。
        bool force{false};
        uint32_t schemaGen{0};
    };

    enum class SubmitResult : uint8_t
    {
        kAccepted,         // 已发送或已排队,结果走 SaveDone
        kAlreadyPersisted, // 没有变化也不需要释放,SaveDone 不会被调用
        kNotSeeded,        // 没有播种过,SaveDone 不会被调用
        kSeqExhausted,     // 序号饱和,这一笔没有发出去,SaveDone 不会被调用
        kStopped,          // Scene 已关闭持久任务准入，这份快照没有入队。
    };

    // ok=false 表示结果未知。response 只在回调期间有效。
    using SendDone = std::function<void(bool ok, const playerstore::SavePlayerResponse *response)>;
    // 返回 false = 此刻发不出去(没有可用节点),按退避重试,done 不会被调用。
    // 每次发送都要重新签名:签名有时间窗,故障久了不重签就永久失败。
    using SendFn = std::function<bool(const playerstore::SavePlayerRequest &request, SendDone done)>;
    using ScheduleFn = std::function<void(double delaySec, std::function<void()> fn)>;

    // 认领的传输。约定同 SendDone、SendFn。
    using ClaimDone = std::function<void(bool ok, const playerstore::LoadAndClaimResponse *response)>;
    using SendClaimFn = std::function<bool(const playerstore::LoadAndClaimRequest &request, ClaimDone done)>;
    using Clock = std::chrono::steady_clock;

    struct Options
    {
        SendFn send;
        ScheduleFn schedule;
        // 存盘序号。只有确定要写才取号。nullopt = 序号饱和,这一笔按拒绝处理,不回绕。
        std::function<std::optional<uint64_t>(Guid playerId)> nextSeq;
        // 本进程的 scene_instance_id。
        std::function<std::string()> instanceId;
        // 可选:有脏行时在 kProfile 的字节上打压测探针。比脏不看探针,否则玩家恒脏。
        std::function<void(Guid playerId, uint64_t saveSeq, std::string &profileBytes)> stampProfile;
        // 可选:这个玩家的在途和排队都清空时调用。
        std::function<void(Guid playerId)> onSettled;
        double retryMinSec{0.5};
        double retryMaxSec{5.0};
        // 可选:退避的抖动,入参是基础延迟,返回实际延迟。go/db 重启时在途的存盘同一拍失败,不抖就一起重试。
        std::function<double(double delaySec)> jitter;
        // 一笔存盘序列化后的上限,比传输上限(player_store_path::kMaxSaveRequestBytes)留出签名的余量。超过的发不出去:
        // 通道在本地就拒了,那会被当成结果未知永远重试,所以这里按 TOO_LARGE 处理。
        std::size_t maxRequestBytes{player_store_path::kMaxSaveRequestBytes - (64u * 1024)};

        SendClaimFn sendClaim;
        // 发送时才组请求:载入期间路由可能已经覆盖了待入场上下文。nullopt = 这次载入已经放弃。
        std::function<std::optional<playerstore::LoadAndClaimRequest>(Guid playerId)> claimRequest;
        // 认领结束,恰好一次。CLAIMED 时已经播种。response 为空 = 没有结论(预算用完、载入已放弃、响应不合法);
        // 结论有人等着用的认领(claimOutcomeRequired)不会因为预算用完走到这里。
        std::function<void(Guid playerId, const playerstore::LoadAndClaimResponse *response)> onClaimed;
        // 取出一行里本二进制不认识的顶层字段(原样的字节),没有时给空串;返回 false = 这一行解析不了,认领按没有结论处理。
        // 认领时逐行调用,结果随播种存下,之后每次写这一行都接在投影结果后面。生产接 player_store_rows::CarriedTopLevelBytes;
        // 不接就没有要带回的内容,只有单测可以不接(那里的行不是真的 protobuf):生产不接,更新版本写在行里的字段
        // 会在本二进制第一次重写那一行时丢掉。
        std::function<bool(const std::string &payload, std::string &carried)> carriedBytes;
        // 结果未知时的重试预算,从第一次发送算起。
        double claimBudgetSec{30.0};
        // 可选:这次认领的结论有没有人等着用。返回 true 时结果未知不受预算限制,按退避一直重试到有结论:认领也许已经落地,
        // 按「没有结论」收尾,调用方只能猜按哪个代次写。生产接的是「本节点还有这名玩家的实体」,即换了客户端复用实体
        // (docs/design/player-save-direct-commit.md §9 第 13 条);载入没有实体,照旧按预算放弃。到预算时才问,问的是那一刻。
        // 同实例同代次的重新认领 go/db 照样放行,重试不怕重。
        std::function<bool(Guid playerId)> claimOutcomeRequired;
        // 可选:缺省是单调时钟。
        std::function<Clock::time_point()> now;
        // 只顺带的行(PERSIST_ROW_SAVE_PIGGYBACK,即 LOCATION)被定时存盘推迟的上限(规格 §1.1)。
        // 从第一次推迟算起,超过它定时存盘就照常写。<= 0 = 不推迟,定时存盘遇到位置变化也写(压测对照用)。
        double piggybackFallbackSec{300.0};
        // 可选:提交水位。生产用它让审计记录跟着存盘提交走(AuditOutbox 类注释,docs/design/player-audit-outbox.md §5.2)。
        // Submit 收快照时调 commitMark 取一个单调值记在这份快照上;能确定「这份快照里的审计记录都已在库里」时,
        // 调 onCommittedThrough(玩家, 这份快照的水位)。确定的情形只有三种:这一笔 COMMITTED 或 EQUAL(带了审计记录时还要
        // go/db 回 audit_outbox_written);快照和已确认的内容一样、也没有到期的审计记录而不用写(Submit 回 kAlreadyPersisted,
        // 或排队的那份轮到时不用写)。被拒、结果未知、被更新的快照取代都不调;取代它的那份水位更大,提交时一并放行。
        // 推迟的定时存盘(DeferPeriodicSave)不进状态机,不会走到这里。
        std::function<uint64_t()> commitMark;
        std::function<void(Guid playerId, uint64_t commitMark)> onCommittedThrough;
        // 可选:审计发件箱,要和 commitMark 一起接。auditDue 回答这名玩家水位不大于这份快照的审计记录还有没有:有就算没有脏行
        // 也写一笔(净变化为零的改动同样有流水要交),定时存盘也不推迟。attachAudit 在组请求时把它们拷进请求;
        // 重试发的是同一份请求,审计记录和行一样同内容、同序号。到期的记录一笔全部带上(AuditOutbox::kMaxBytesPerPlayer 装得进
        // maxRequestBytes),提交之后按这份快照的水位放行:不分笔,改动和描述它的记录总在同一个事务里(设计 §5.2)。
        std::function<bool(Guid playerId, uint64_t commitMark)> auditDue;
        std::function<void(Guid playerId, uint64_t commitMark, playerstore::SavePlayerRequest &request)> attachAudit;
    };

    explicit PlayerStoreClient(Options options);
    ~PlayerStoreClient();
    PlayerStoreClient(const PlayerStoreClient &) = delete;
    PlayerStoreClient &operator=(const PlayerStoreClient &) = delete;

    // 认领成功后调用。confirmed 必须是库里的原字节,不能是加载后重新序列化的结果:否则加载时改过的字段
    // 不会被写回。存盘未落定时返回 false,调用方要等落定再加载;为认领压着的快照不算(类注释),它等的就是这次播种。
    // committedSaveSeq 是响应里的 save_seq,新号是 0。
    // carried 是每一行里本二进制不认识的顶层字段(Options::carriedBytes 的结果),confirmed 里已经含着它们;
    // 之后 Submit、DeferPeriodicSave 收到的投影结果都先接上它们。缺省为空 = 行里没有要带回的内容。
    bool Seed(Guid playerId, uint32_t storageId, uint64_t ownerEpoch, uint64_t committedSaveSeq, player_store_rows::KindBytes confirmed,
              player_store_rows::KindBytes carried = {});

    // 本地代次变了(路由刷新、复用实体)。在途那笔不变,下一笔用新值。比库里新就算没有脏行也会写一笔,把代次抬上去。
    void SetOwnerEpoch(Guid playerId, uint64_t ownerEpoch);

    // 提交一份完整快照。rows 是未打探针的投影结果,只含本二进制认识的字段;认领时带回的未知字段由这里接上。
    SubmitResult Submit(Guid playerId, player_store_rows::KindBytes rows, const SubmitOptions &options, SaveDone done);

    // 发一笔不带状态的空行释放:实体已经没了(也没有播种状态)时用,比如会话结束凭证。storage_id 发 0,
    // 由 go/db 查落点。不重试:结果未知就算没释放,调用方的下一次请求会再来。done 恰好调用一次,ok=false 是结果未知。
    // 在途期间 HasUnsettled 为真:它提交时会把 released 置 1,不能和本节点的下一次认领交错。
    // 这名玩家已有没落定的存盘或释放(HasUnsettled 为真)时不发,同步以 ok=false 回调:同一玩家至多一笔在途。
    // 发出去却没确认提交的那一笔之后还可能落库:它的序号记进 unconfirmedSaveSeq,下一次认领带给 go/db 作废(类注释)。
    using ReleaseDone = std::function<void(bool ok, playerstore::SavePlayerResult result)>;
    void ReleaseDetached(Guid playerId, uint64_t ownerEpoch, uint32_t schemaGen, ReleaseDone done);

    // 认领成功了,这次载入却放弃了(本节点没有实体,也没有待入场条目):写权行还停在「本次代次、本实例、released=0」,
    // 给它发一笔不带数据行的释放(规格 §5.4、§9 第 8 条第一款)。走有状态的路径:结果未知按同一序号重试,
    // 在途期间 HasUnsettled 为真(认领与停机排空都等它),落定后由 onSettled 回收状态。
    // 不发时返回 false,调用方照旧 Forget:没有状态、有未落定的存盘(落定后 onSettled 回收)、上一笔确认提交的就是释放、
    // 持久任务已停收。有认领在途或在等时由调用方先判(HasPendingClaim),认领结束时会再来一次。
    bool ReleaseUnusedClaim(Guid playerId, uint32_t schemaGen);

    // 认领写权并读出存档(规格 §3)。已有在途的不重发,完成时调用方用最新的待入场上下文。
    // 存盘未落定时先等它落定,每次重试之前也一样:同代次销毁重载时,晚到的那一笔会让库和内存分叉。结果未知就重试,认领是幂等的。
    // 落定只说明本进程不再等它;发出去却没确认提交的,每次发送都把最大序号作为 save_seq_floor 带上(类注释)。
    // 认领在途期间提交的快照压着,onClaimed 返回之后才放行(类注释)。
    void RequestClaim(Guid playerId);

    // 这次认领还没有结果(含等待存盘落定)。
    [[nodiscard]] bool HasPendingClaim(Guid playerId) const;

    [[nodiscard]] bool HasUnsettled(Guid playerId) const;

    // 写权行此刻可能是本实例写下的 released=1:最近一笔确认提交的是释放,或者有一笔释放在途、在排队。
    // 断线重连取消退出之后,清掉它的那一笔提交之前一直为真。资产通道据它不应用新操作(规格 §9 第 9 条第三款):
    // 自动放弃把 released=1 当作「不在线」,这时应用的改动不在那笔释放的快照里。没有状态时为假:这样的实体存不了盘。
    [[nodiscard]] bool MayBeMarkedReleased(Guid playerId) const;

    // 这个玩家的存盘都落定之后调用一次(提交或被拒都算);此刻没有未落定的存盘就立刻调用。
    // 取代旧路径同一条连接上的 PING 快路径。闭包不捕获实体句柄,用 Guid 重新查。
    void RunWhenSettled(Guid playerId, std::function<void()> fn);

    // 还有未落定存盘的玩家。只用于停机时留证据。
    [[nodiscard]] std::vector<Guid> UnsettledPlayers() const;

    // 玩家离开本节点且存盘已落定时调用。未落定返回 false,状态保留,等落定时由调用方再次 Forget。
    bool Forget(Guid playerId);

    // 作废为认领压着的快照(类注释),按被取代收掉;没有压着的就什么都不做。等认领期间实体按「别处已有更新的状态」丢弃时调:
    // 这份快照认领成功后才发,带的是认领的代次,写权行拦不住它,会盖掉认领刚读出来的内容。
    void DropSaveHeldForClaim(Guid playerId);

    // 只给定时存盘用(规格 §1.1「只顺带」):这份快照和上一次确认提交相比,只有只顺带的行有变化,
    // 而且这些行被推迟还不到 piggybackFallbackSec。返回 true 时调用方不提交这一笔,没有回调、不取号:
    // 位置留在内存里,随下一笔有别的行要写的存盘、最终存盘(下线、交接、停机都不调这个函数)或兜底一起写。
    // 其余情况返回 false,调用方照常 Submit:未播种、有在途或排队、有别的行脏、只顺带的行结果未决、
    // 上一笔带着 release、代次落后、超过兜底间隔、或者没有任何变化(交给 Submit 判「已落盘」)。
    // 只看行字节,不碰排队语义:推迟的快照从来没有进状态机,所以「已落盘」类结果永远不会代表一份没写的位置。
    [[nodiscard]] bool DeferPeriodicSave(Guid playerId, const player_store_rows::KindBytes &rows);

private:
    using KindSet = std::bitset<player_store_rows::kKindCount>;

    struct Callbacks
    {
        std::vector<SaveDone> superseded;
        SaveDone latest;
    };

    struct InFlight
    {
        // 重试发的就是它:同内容、同序号、同代次。
        playerstore::SavePlayerRequest request;
        KindSet sentKinds;
        // 提交成功后写进 confirmed 的字节,不含探针。
        player_store_rows::KindBytes confirmOnCommit;
        Callbacks callbacks;
        // 这份快照的提交水位(Options::commitMark)。提交并确认写了发件箱之后按它放行审计记录。
        uint64_t commitMark{0};
        // 请求里带了审计记录:提交时还要 go/db 回 audit_outbox_written 才放行(旧 go/db 会静默丢掉审计字段)。
        bool carriesAudit{false};
    };

    struct Pending
    {
        player_store_rows::KindBytes rows;
        SubmitOptions options;
        Callbacks callbacks;
        // 排队的是最新一份快照,水位取最新的(单调,取代的那份更小)。
        uint64_t commitMark{0};
    };

    struct State
    {
        uint32_t storageId{0};
        uint64_t ownerEpoch{0};
        player_store_rows::KindBytes confirmed;
        // 认领时每一行里本二进制不认识的顶层字段,原样的字节。本二进制改不到它们,所以在下一次播种之前不变;
        // 写这一行时接在投影结果后面。hasCarried 为假(全网同一版本时的常态)就不做任何拼接。
        player_store_rows::KindBytes carried;
        bool hasCarried{false};
        // 结果未决的 kind:上一笔可能已经提交,不知道库里是哪一份,所以必须再写一次。
        KindSet uncertain;
        // 上一次提交带着 release:库里 released=1,后面的存盘即使没有脏行也要写一笔把它清掉。
        bool releaseCommitted{false};
        // 库里已确认的代次与序号:认领或上一次提交的值。代次落后于 ownerEpoch 时必须写一笔。
        uint64_t committedOwnerEpoch{0};
        uint64_t committedSaveSeq{0};
        std::optional<InFlight> inflight;
        std::optional<Pending> pending;
        // pending 是认领在途时提交、压着等认领结束的快照(类注释)。认领的落定等待与播种都不等它;它仍算未落定(HasUnsettled)。
        bool pendingHeldForClaim{false};
        double backoffSec{0};
        // 每次发送 +1;回包和定时器带着当时的值,只对当次生效。
        uint64_t attemptGen{0};
        // 这一笔还没落定的尝试次数,只用来打日志。发出去了却没有结论的(结果未知、可重试的拒绝)和没发出去的分开数:
        // 没发出去的第一次是 go/db 换连接之后的常态,只记 WARN(ScheduleRetry,规格 §5.1)。
        uint32_t sentFailures{0};
        uint32_t unsentAttempts{0};
        // 只顺带的行第一次被定时存盘推迟的时刻(单调时钟)。Start 发出一笔带着这些行的存盘时清掉,
        // 所以它量的是「位置有多久没跟着任何一笔写出去」,超过 piggybackFallbackSec 定时存盘就照常写。
        std::optional<Clock::time_point> piggybackDeferredSince;
    };

    enum class StartResult : uint8_t
    {
        kSent,
        kNothingToWrite,
        kSeqExhausted,
    };

    struct Claim
    {
        bool waitingForSettle{false};
        // 第一次发送时定下。
        Clock::time_point deadline{};
        double backoffSec{0};
        // 每次发送 +1;回包和定时器带着当时的值,只对当次生效。
        uint64_t attemptGen{0};
        uint32_t failedAttempts{0};
        // 结论有人等着用、已越过预算还在重试(Options::claimOutcomeRequired):日志只在越过的那一下打。
        bool pastBudget{false};
    };

    // rows 是只含本二进制认识的字段的投影结果;接上认领时带回的未知字段,才是要和 confirmed 比、要写进库的字节。
    static void AppendCarried(const State &state, player_store_rows::KindBytes &rows);
    // rows 必须已经接上带回的未知字段(AppendCarried)。
    [[nodiscard]] KindSet DirtyKinds(const State &state, const player_store_rows::KindBytes &rows) const;
    // 存盘方式是 PERSIST_ROW_SAVE_PIGGYBACK 的行。由 proto 选项决定,启动校验之后不变。
    [[nodiscard]] static const KindSet &PiggybackKinds();
    // 开始一笔。没有发出去时 callbacks 不动,由调用方处置。commitMark 记到发出去的这一笔上。
    StartResult Start(Guid playerId, State &state, const player_store_rows::KindBytes &rows, const SubmitOptions &submitOptions, Callbacks &callbacks,
                      uint64_t commitMark);
    // 这份快照(水位 commitMark)里的改动已确定在库里:交给 Options::onCommittedThrough。
    void NotifyCommittedThrough(Guid playerId, uint64_t commitMark) const;
    void Attempt(Guid playerId, State &state);
    // sent:这次请求交给了传输(结果未知,或可重试的拒绝);false 是没发出去(没有 READY 的节点、签名失败),go/db 没有这一笔。
    void ScheduleRetry(Guid playerId, State &state, bool sent);
    void HandleSaveResponse(Guid playerId, State &state, const playerstore::SavePlayerResponse &response);
    // committed 时更新已确认的行;auditWritten 为假(带了审计记录而 go/db 没写发件箱)时不放行审计记录,留到下一笔再交。
    void Finish(Guid playerId, State &state, const SaveResult &result, bool committed, bool auditWritten = true);
    void Advance(Guid playerId);
    // 这个玩家的存盘都落定了:通知调用方,再放行等着它的认领。
    void NotifySettled(Guid playerId);
    static void Fire(Callbacks &callbacks, const SaveResult &result);

    [[nodiscard]] double Jittered(double delaySec) const;
    [[nodiscard]] Clock::time_point Now() const;
    void StartClaim(Guid playerId, Claim &claim);
    void AttemptClaim(Guid playerId, Claim &claim);
    void ScheduleClaimRetry(Guid playerId, Claim &claim);
    void FinishClaim(Guid playerId, const playerstore::LoadAndClaimResponse *response);
    // 认领已过了落定等待、发出去了或在两次重试之间:这时提交的快照要压着。
    [[nodiscard]] bool ClaimInFlight(Guid playerId) const;
    // 认领要等它落定的存盘:在途的、空行释放、排在在途后面的快照。为认领压着的快照不算,它等的是认领。
    [[nodiscard]] bool HasSavesAheadOfClaim(Guid playerId) const;
    // 认领结束、没有新的认领在途时放行压着的快照。被拒时不发,按被取代收掉:写权已不在本实例,发出去也只会被拒。
    void ReleaseHeldForClaim(Guid playerId, bool claimRefused);

    // 一次已接纳的发送有了回包。不是 COMMITTED / EQUAL 的先记下这一笔;再按回包说明的写权行序号清记录:提交了是这一笔的序号,
    // 被拒时是应答带回的 row_save_seq。要在处理回包之前调:处理里会回调,回调里可能立刻发起认领。
    void UpdateUnconfirmedSaveSeqOnReply(Guid playerId, uint64_t saveSeq, const playerstore::SavePlayerResponse &response);
    // saveSeq 发出去了,没等到 COMMITTED / EQUAL。
    void NoteUnconfirmedSaveSeq(Guid playerId, uint64_t saveSeq);
    // 写权行的序号已经到过 rowSaveSeq:不大于它的记录不用再留。应答没读到写权行时带 0,记录的序号都比它大,不清。
    void ClearUnconfirmedSaveSeqThrough(Guid playerId, uint64_t rowSaveSeq);
    // 这名玩家发出去、还没确认提交的最大存盘序号;没有是 0。
    [[nodiscard]] uint64_t UnconfirmedSaveSeq(Guid playerId) const;

    struct Lifetime
    {
        std::optional<std::reference_wrapper<PlayerStoreClient>> owner;
    };
    static PlayerStoreClient* ResolveOwner(const std::weak_ptr<Lifetime>& original);
    static boost::cobalt::task<void> RunSaveAttempt(std::weak_ptr<Lifetime> original, Guid playerId, uint64_t attemptGen);
    static boost::cobalt::task<void> RunClaimAttempt(std::weak_ptr<Lifetime> original, Guid playerId,
        uint64_t attemptGen, playerstore::LoadAndClaimRequest request);

    std::shared_ptr<Lifetime> lifetime;
    Options options;
    // 提交了带审计记录的一笔、go/db 却没写发件箱的次数,只给日志节流用。
    uint64_t auditNotWrittenCount{0};
    // 认领到本二进制不认识的内容(行里的未知顶层字段、更新版本才有的行)的次数,只给日志节流用。
    uint64_t carriedClaimCount{0};
    // 认领带了存盘序号下限的次数、带了而 go/db 没按它抬序号的次数,只给日志节流用。
    uint64_t claimSaveSeqFloorCount{0};
    uint64_t claimSaveSeqFloorIgnoredCount{0};
    std::unordered_map<Guid, State> states;
    // 按玩家记本实例发出去、还没等到 COMMITTED / EQUAL 的最大存盘序号(类注释),认领时作为 save_seq_floor 带出去。
    // 记:一次发送被接纳了,没有回音,或者回的不是 COMMITTED / EQUAL。清只有一条依据:回包说明写权行的序号到过 R
    // (这一笔确认提交、拒绝应答带回的 row_save_seq、认领应答里的 save_seq),写权行的序号只升不降,不大于 R 的请求再也提交不了。
    // 平时是空的;留下的是结果未知或被拒、写权行还没越过它的玩家,条数不超过本进程见过的玩家数。
    std::unordered_map<Guid, uint64_t> unconfirmedSaveSeq;
    // 在途的空行释放。只记有没有:ReleaseDetached 保证同一玩家至多一笔在途。
    std::unordered_set<Guid> detachedInFlight;
    std::unordered_map<Guid, Claim> claims;
    std::unordered_map<Guid, std::vector<std::function<void()>>> settledWaiters;
};

// 传输与定时器:生产用 gRPC 和事件循环,单测换成假的,其余接线不变。
struct PlayerStoreTransport
{
    PlayerStoreClient::SendFn send;
    PlayerStoreClient::ScheduleFn schedule;
    PlayerStoreClient::SendClaimFn sendClaim;
    // 可选:空 = 单调时钟。单测用它把认领推过重试预算。
    std::function<PlayerStoreClient::Clock::time_point()> now;
};

// 无状态释放的这个结局能不能让调用方写释放标记。调用方这时已经没有实体,也没有未落定的存盘,这个实例不会再写了,
// 所以只要结局说明这笔释放不用再试,标记的语义就成立:
//   COMMITTED、EQUAL         释放提交了;
//   NO_OWNER、UNCLAIMED      这个实例在这个代次上没有认领过,没有什么要释放;
//   STALE_OWNER、NOT_HOLDER  写权行已经不归这个实例(判死释放过,或者新铸的代次恰好等于库里的值);
//   OLDER_SEQ                这个实例还是持有者,但发号器落后于库里:released 留在 0,下次登录解。
// 这些不写标记的话,同节点重登不铸造、认领一直被拒,玩家要锁死到节点重启。
// 其余(INVALID、世代不符)是部署或代码问题,不写,修好之后下一次 LeaveScene 再来。
bool DetachedReleaseSettled(playerstore::SavePlayerResult result);


// 新路径的启动校验:字段分组完整、密钥合格。false 时 error 说明原因,调用方拒绝启动。
bool ValidatePlayerStoreStartup(std::string &error);

// 生产用的发送函数:选本 zone 内已连接的 go/db,用 MMORPG_PLAYER_STORE_SECRET_SCENE 重新签名后发送。
bool SendPlayerStoreSaveOverGrpc(const playerstore::SavePlayerRequest &request, PlayerStoreClient::SendDone done);
// 同上,用于认领。
bool SendPlayerStoreClaimOverGrpc(const playerstore::LoadAndClaimRequest &request, PlayerStoreClient::ClaimDone done);
