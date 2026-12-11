package svc

// owner_epoch_mint.go:铸造 owner_epoch 专用的 Redis 通道(docs/design/zone-redis-regression-guard-20261022.md §4.3)。
//
// 两件事收在这里,对 logic 只露一个接口(OwnerEpochMinter):
//   - G3a 墙钟地板的「墙钟」:铸造目标值 = max(观察值 + 1, 当前毫秒),毫秒由这里给出。显式注入,单测可以钉死它;
//   - G3b 铸造后落盘确认:铸造 EVAL 与紧随的 WAITAOF 在同一条连接、同一个 pipeline 里发。WAITAOF 等的是「本连接最后一次
//     写」的复制偏移,换一条连接就覆盖不到这次铸造。AOF 与复制流都是单一有序日志,偏移 X 已落盘意味着 X 之前所有连接的写
//     都已落盘,所以确认同时覆盖了铸造之前的源端冻结存盘与交接标记(设计 §3「三点补充推导」第 2 条)。
//
// 为什么不用 ServiceContext.PlayerRedis 而另建客户端:
//   - WAITAOF 在 appendfsync everysec 下平均占住连接约 0.5s、最坏约 1s。放进共享池,首登尖峰会把 EnterScene 其余的读写一起饿住;
//   - 读超时要比 WAITAOF 的等待长,共享句柄的读超时给不了这么宽;
//   - 这条 pipeline 含 EVAL,共享句柄的守卫按规则会拒绝它(playerredis.ErrNonIdempotentInPipeline)。这里的 pipeline 只发给节点
//     客户端、不会自动重发,所以用 playerredis.NewPinned,键的规则由 EvalAndConfirm 发送前自己核(CheckKeys)。
//
// 契约:
//   - 连接身份(地址、账号、口令、TLS)取玩家域配置 Config.EffectivePlayerRedis(),铸造的键都在玩家域;
//   - **Cluster 下不能用 ClusterClient.Pipelined**:它按键分组发送,无键的 WAITAOF 会被发到任意节点,确认的是另一台机器的偏移。
//     所以先按第一个键取持有该 slot 的主节点(playerredis.MasterForKey),在它上面发 pipeline;
//   - 对 EVAL 而言 MOVED / ASK / TRYAGAIN / CLUSTERDOWN / LOADING / READONLY 都表示「没执行」:刷新路由表后重发,ASK 在同一条
//     pipeline 里前置 ASKING 发往目标节点。这一类重发有自己的上限,不计入「结果未知」的次数;
//   - EVAL 之后、WAITAOF 之前发生切主:WAITAOF 落到已降级的旧主上,回 cannot be used with replica instances,结论是
//     MintDurabilityError,logic 按推送失败回滚。回滚 Lua 在新主上做 CAS,铸造随切主丢了就回 superseded、什么都不改,没丢就正常回滚,
//     两种终态都自洽(设计 §4.3.3);
//   - 池上限固定 ownerEpochMintPoolSize(Cluster 下按节点计),不预建空闲连接。这个数就是 tools/scripts/k8s_deploy.ps1 Redis 连接总账
//     scene-manager 行的 Fixed,两边要一起改(契约测试钉住);
//   - ReadTimeout = max(WAITAOF 超时, 启动探针的 WAITAOF 等待) + 1s,WAITAOF 的服务端超时先于客户端读超时到期;ContextTimeoutEnabled:取连接排队与
//     读写都受调用方 ctx 截止约束,WAITAOF 的预算在发送前按 ctx 剩余算好;
//   - MaxRetries = -1 关掉 go-redis 的整条 pipeline 自动重发。go-redis 在 WAITAOF 读失败时也会把整条 pipeline(含已
//     生效的 EVAL)重发一遍,不凭标记的铸造重发只会撞 CAS 回 0,把「我已生效」误报成并发冲突。重发由 EvalAndConfirm 自己做,
//     **只在 EVAL 本身结果未知(传输错误)时**重发整条 pipeline;EVAL 已有回复之后不再重发,WAITAOF 的失败如实上报;
//   - 不挂熔断器:失败面已由重发次数、退避与 ctx 截止约束。
//
// 生命周期:NewServiceContext 构造、启动探针、Stop 时关闭。

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"scene_manager/internal/config"
	"shared/playerredis"

	goredis "github.com/redis/go-redis/v9"
)

const (
	// ownerEpochMintPoolSize 是铸造专用客户端每个节点的池上限,按 Little 定律定:每个 SM 副本同时在等 WAITAOF 的铸造数
	// ≈ 铸造速率 × 每次占住连接的时长(docs/design/zone-redis-regression-guard-20261022.md §4.3.3「吞吐与连接」,2026-11-12 定)。
	//   - 速率取 ownerEpochMintTargetRatePerSecond:容量模型里每个 SM 实例 EnterScene 的上限 194/s,全部按铸造算,偏保守
	//     (docs/design/capacity-model-hok-scale.md「scene_manager 数据面」一行;同节点换图、同落点重连不铸造);
	//   - 时长取 WAITAOF 的等待上限 config.MaxOwnerEpochMintWaitAOFTimeoutMs(2000ms,高可用下 numreplicas=1 最坏近 2s);
	//   - 玩家域 Redis Cluster 至少 ownerEpochMintMinPlayerRedisMasters 个主节点(k8s_deploy.ps1 -PlayerRedisMasters ≥ 3),
	//     铸造的键按 slot 均摊到各主节点,每节点分到 1/3。
	//   ⌈194 × 2 / 3⌉ = 130,TestOwnerEpochMintPoolSizeFollowsLittlesLaw 钉住这个算式。
	// 池是懒建的(MinIdleConns 0),平时实际连接数随负载走;这个数是上限,也是连接总账按满额记的数。只有一个主节点的拓扑(本机
	// 单实例、共享 Redis 高可用)下单个 SM 的铸造上限约为 池上限 / 占用:单实例约 130 次/s,高可用约 65 次/s;超出时排队等连接,
	// 等待受铸造截止约束,等不到回 ErrOwnerEpochMintNotSent(一个字节都没写,EnterScene 回 3 可重试)。这两种拓扑只用于本机与小规模部署。
	// 不上组提交:everysec 下各条连接上的 WAITAOF 本来就在等同一次后台刷盘、受益于同一次 GETACK,组提交省不下刷盘与副本上报,
	// 只省连接数,却要让凑批的铸造多等一个刷盘周期,高可用下更容易超出 2000ms、回滚变多;容量靠 SM 副本数 × 主节点数水平扩展。
	// 这个数就是 tools/scripts/k8s_deploy.ps1 Redis 连接总账 scene-manager 行的 PlayerFixed,两边要一起改(契约测试从这一行读字面量)。
	ownerEpochMintPoolSize = 130
	// ownerEpochMintTargetRatePerSecond / ownerEpochMintMinPlayerRedisMasters:ownerEpochMintPoolSize 的算式输入,见上。
	ownerEpochMintTargetRatePerSecond   = 194
	ownerEpochMintMinPlayerRedisMasters = 3
	// ownerEpochMintWriteTimeout 是写命令的套接字超时(铸造脚本与 WAITAOF 都很小)。
	ownerEpochMintWriteTimeout = 3 * time.Second
	// ownerEpochMintReadTimeoutSlack:读超时在 WAITAOF 超时之外多给的时间,让 WAITAOF 的服务端超时先于客户端读超时到期。
	ownerEpochMintReadTimeoutSlack = time.Second
	// ownerEpochMintAttempts 是 EVAL 结果未知(传输错误)时整条 pipeline 的最多发送次数,含首发。与 go-zero 客户端
	// 以前的自动重发同量级;重发能不能认出「首发已生效」由铸造脚本的重放识别决定(只对凭标记的铸造)。
	ownerEpochMintAttempts = 3
	// ownerEpochMintDeadlineMargin:WAITAOF 的等待上限 = min(配置值, ctx 剩余 − 本值),给回包留余量。
	ownerEpochMintDeadlineMargin = 100 * time.Millisecond
	// ownerEpochMintProbeTimeoutSlack:启动探针的 ctx 超时 = 探针 WAITAOF 的等待上限 + 本值。
	ownerEpochMintProbeTimeoutSlack = 2 * time.Second
	// ownerEpochMintProbeWaitAOFTimeout:启动探针里 WAITAOF 的最短等待。探针先写后等,等的是真实的刷盘与副本上报
	// (副本每秒一次 cron 上报,高可用最坏近 2s,docs/design/zone-redis-regression-guard-20261022.md §4.3.3),
	// 铸造的预算(WaitAOFTimeoutMs)对启动期太紧;取两者较大的那个。
	ownerEpochMintProbeWaitAOFTimeout = 5 * time.Second
	// ownerEpochMintProbeKeyPrefix:启动探针写的键(后面接 {n} 作 hash tag,Cluster 下据它挑一个落在被探节点上的 slot)。
	// 不是玩家键,不进 player:{id} 命名空间,带 TTL 自然消失。
	ownerEpochMintProbeKeyPrefix = "scene_manager:owner_epoch_mint_probe:"
	// ownerEpochMintProbeKeyTTL:探针键的存活时间。
	ownerEpochMintProbeKeyTTL = time.Minute
	// ownerEpochMintProbeKeySearchLimit:Cluster 下为一个主节点找落在它 slot 上的探针键最多试几个 tag。一个 tag 落在给定
	// 主节点上的概率约 1/主节点数,64 个主节点试 4096 个仍找不到的概率约 e^-64。
	ownerEpochMintProbeKeySearchLimit = 4096
	// ownerEpochMintRetryBackoffMin / Max:重发前的抖动等待,同时失败的请求错开重来。
	ownerEpochMintRetryBackoffMin = 10 * time.Millisecond
	ownerEpochMintRetryBackoffMax = 50 * time.Millisecond
	// ownerEpochMintNotExecutedLimit:「确定没执行」类错误回复的重发上限,不计入 ownerEpochMintAttempts。时间上还受铸造 ctx 的截止约束。
	// 切主与 slot 交接都是秒级,等待上限 × 次数约 3s,够撑过路由表刷新,撑不过时回错误,由上游重试整个请求。
	ownerEpochMintNotExecutedLimit = 16
	// ownerEpochMintNotExecutedBackoffMin / Max:这一类重发前的抖动等待。go-redis 的路由表是后台刷新的,发现 MOVED 之后马上重取
	// 多半还是旧节点。
	ownerEpochMintNotExecutedBackoffMin = 20 * time.Millisecond
	ownerEpochMintNotExecutedBackoffMax = 200 * time.Millisecond
)

// OwnerEpochMinter 是 logic 铸造 owner_epoch 用的执行面。生产实现是 *RedisOwnerEpochMinter;单测通过同一接口注入替身。
type OwnerEpochMinter interface {
	// NowMs 是 G3a 墙钟地板用的当前毫秒(Unix 毫秒)。
	NowMs() uint64
	// EvalAndConfirm 执行铸造脚本,并按配置确认这次写已落盘。返回 error 分三类:EVAL 被 Redis 拒绝(确定性错误,没执行);
	// 结果未知(errors.Is(err, ErrOwnerEpochMintResultUnknown),首发可能已生效);一次都没到达 Redis
	// (errors.Is(err, ErrOwnerEpochMintNotSent),一个字节都没改)。error 为 nil 时 MintEvalResult.Reply 是脚本回复,
	// Durability 是落盘结论;Attempts > 1 时回复来自重发,首发可能已生效。
	EvalAndConfirm(ctx context.Context, script string, keys []string, args ...any) (MintEvalResult, error)
}

// MintDurability 是铸造 EVAL 之后 WAITAOF 的结论。底层类型数的是结论种类数(现 4 种),纯内存使用。
type MintDurability uint8

const (
	// MintDurabilityDisabled:两项份数都配 0,没发 WAITAOF(启动时已打 ERROR)。
	MintDurabilityDisabled MintDurability = iota
	// MintDurabilityConfirmed:WAITAOF 回报的份数满足配置。
	MintDurabilityConfirmed
	// MintDurabilityNotDurable:WAITAOF 正常返回但份数不足(含服务端等满超时)。
	MintDurabilityNotDurable
	// MintDurabilityError:WAITAOF 被拒(appendonly no / Redis < 7.2)、回复形状不对或传输失败,落没落盘不知道。
	MintDurabilityError
)

// MintEvalResult 是一次 EvalAndConfirm 的结果(error 为 nil 时才有意义)。
type MintEvalResult struct {
	// Reply 是铸造脚本的回复原值(go-redis 的 int64)。
	Reply any
	// Durability 与 DurableErr:落盘结论与不满足时的原因(Disabled / Confirmed 时 DurableErr 为 nil)。
	Durability MintDurability
	DurableErr error
	// Attempts 是 pipeline 因结果未知而发送的次数(≥ 1)。> 1 说明首发结果未知、重发过,脚本回 0 时首发可能已生效。
	// 「确定没执行」的重发(MOVED 等)不计入。
	Attempts int
	// Elapsed 是最后一次 pipeline 的往返耗时(含 WAITAOF 的等待),给指标与铸造确认成功的那行日志用。
	Elapsed time.Duration
}

// ErrOwnerEpochMintNotSent:整条 pipeline 一次都没到达 Redis,Redis 一个字节都没改。两种来源:请求剩余时间已不够发一次
// WAITAOF(不足 1ms,一条都没发);此前没有结果未知的发送,而这一次连连接都没拿到(池等待超时、拨号失败、新连接握手失败,
// 见 errMintPipelineNotSent)。用 errors.Is 判,具体原因在包装链里。
var ErrOwnerEpochMintNotSent = errors.New("owner epoch mint not sent: nothing reached redis")

// ErrOwnerEpochMintResultUnknown:至少有一次发送「发出去了、结果未知」(传输错误、ctx 截止),最终也没拿到能说明它执行了
// 没有的回复;或者在那之后的重发被拒、被重定向、没发出去。首发可能已经生效(epoch 与 location 都已推进),也可能没有。
// 用 errors.Is 判,原因在包装链里。调用方必须当作「可能已写」:logic 用这次计划好的落点按原字节回滚(生效了就撤掉,
// 没生效就是空操作),不得当成没写,也不得当成写成了。
var ErrOwnerEpochMintResultUnknown = errors.New("owner epoch mint EVAL result unknown")

// unknownIfEarlier 在此前已有结果未知的发送时,把这一次的终止错误标成 ErrOwnerEpochMintResultUnknown:首发可能已经生效,
// 这一次的拒绝 / 重定向说明不了首发。earlier 为 nil 时原样返回 err。
func unknownIfEarlier(err, earlier error) error {
	if earlier == nil {
		return err
	}
	return fmt.Errorf("%w (earlier attempt: %v): %w", ErrOwnerEpochMintResultUnknown, earlier, err)
}

// errMintPipelineNotSent:这一次尝试的 pipeline 没有发出去 —— 找不到持有 slot 的主节点,或连接都没拿到。go-redis 9.17 在这种情形
// 只从 Pipelined 返回错误,不给任何一条命令设错误或值(MaxRetries=0 时 generalProcessPipeline 遇到「可重试」的取连接错误直接
// 退出重试循环,不调 setCmdsErr),所以 sendPipeline 必须自己认出来,不能把「EVAL 既无错误也无值」当成脚本回复交回去。
// 只在本文件内使用:EvalAndConfirm 据此区分「确定没发出去」与「发出去了、结果未知」。
var errMintPipelineNotSent = errors.New("owner epoch mint pipeline never reached redis")

// errUnexpectedWaitAOFReply:WAITAOF 的回复不是两个非负整数。确定性错误,不重试。
var errUnexpectedWaitAOFReply = errors.New("unexpected WAITAOF reply")

// mintAOFAck 是 WAITAOF 的确认要求,由已 Validate 的 config.OwnerEpochMintConfig 换算。
type mintAOFAck struct {
	numLocal    int
	numReplicas int
	timeout     time.Duration
}

// enabled 为 false(两项都是 0)时不发 WAITAOF。
func (a mintAOFAck) enabled() bool {
	return a.numLocal > 0 || a.numReplicas > 0
}

// RedisOwnerEpochMinter 是 OwnerEpochMinter 的生产实现:专用玩家域客户端 + 注入的墙钟。
type RedisOwnerEpochMinter struct {
	client goredis.UniversalClient
	// conf 是 client 的配置,ASK 重定向时按它临时连目标节点。
	conf  playerredis.Config
	ack   mintAOFAck
	nowMs func() uint64
}

var _ OwnerEpochMinter = (*RedisOwnerEpochMinter)(nil)

// NewRedisOwnerEpochMinter 建铸造专用客户端(go-redis 懒连接,构造本身不拨号)。conn 是玩家域配置;mint 必须已过 Validate;
// nowMs 是墙钟(生产传 WallClockMs,单测传固定值),不得为 nil。
func NewRedisOwnerEpochMinter(conn playerredis.Config, mint config.OwnerEpochMintConfig, nowMs func() uint64) (*RedisOwnerEpochMinter, error) {
	if nowMs == nil {
		return nil, errors.New("owner epoch mint: wall clock must not be nil")
	}
	if err := mint.Validate(); err != nil {
		return nil, err
	}
	ack := mintAOFAck{
		numLocal:    mint.NumLocal(),
		numReplicas: mint.NumReplicas(),
		timeout:     mint.EffectiveWaitAOFTimeout(),
	}
	conf := ownerEpochMintClientConfig(conn, ack)
	client, err := playerredis.NewPinned(conf)
	if err != nil {
		return nil, fmt.Errorf("owner epoch mint: %w", err)
	}
	return &RedisOwnerEpochMinter{client: client, conf: conf, ack: ack, nowMs: nowMs}, nil
}

// ownerEpochMintClientConfig 把玩家域配置换算成铸造专用客户端的配置(纯函数,单测直接测)。
// 连接身份与集群形态原样保留;池、超时按本文件头的契约。
func ownerEpochMintClientConfig(conn playerredis.Config, ack mintAOFAck) playerredis.Config {
	// 读超时要盖住这条连接上最长的一次 WAITAOF:铸造按 ack.timeout 等,启动探针按 max(ack.timeout,
	// ownerEpochMintProbeWaitAOFTimeout) 等。go-redis 读 pipeline 回复时按客户端的 ReadTimeout 设读截止(不看单条命令),
	// 只按铸造算的话探针会先在客户端读超时,把「副本份数不足」报成「连接 / ctx 问题」。运行期的铸造与确认都带请求截止,
	// 截止比它早,所以放宽它只影响没有截止的调用(单测夹具)。
	readTimeout := max(ack.timeout, ownerEpochMintProbeWaitAOFTimeout) + ownerEpochMintReadTimeoutSlack
	conn.PoolSizePerNode = ownerEpochMintPoolSize
	conn.WriteTimeoutMs = int(ownerEpochMintWriteTimeout.Milliseconds())
	conn.ReadTimeoutMs = int(readTimeout.Milliseconds())
	conn.PoolTimeoutMs = int((readTimeout + time.Second).Milliseconds())
	conn.DisableContextTimeout = false
	return conn
}

// WallClockMs 是生产用的墙钟:当前 Unix 毫秒。系统时钟早于 1970 时返回 0(地板不起作用,铸造退化为观察值 + 1)。
func WallClockMs() uint64 {
	ms := time.Now().UnixMilli()
	if ms < 0 {
		return 0
	}
	return uint64(ms)
}

// NowMs 实现 OwnerEpochMinter。
func (m *RedisOwnerEpochMinter) NowMs() uint64 {
	return m.nowMs()
}

// WaitsForAOF 报告铸造之后会不会发 WAITAOF。
func (m *RedisOwnerEpochMinter) WaitsForAOF() bool {
	return m.ack.enabled()
}

// EvalAndConfirm 实现 OwnerEpochMinter:在持有 keys[0] 所在 slot 的主节点上,同一个 pipeline 里先 EVAL、再 WAITAOF(开启时)。
//
// 判定:
//   - keys 不合键形规则(没带 tag、跨 slot):确定性的编程错误,一条都不发,返回 error;
//   - 发送前按 ctx 剩余算 WAITAOF 的等待上限:min(配置值, 剩余 − 100ms),**先截断成整毫秒**,不足 1ms 一条都不发
//     (WAITAOF 的 timeout 0 是无限阻塞)—— 还没有结果未知的发送时回 ErrOwnerEpochMintNotSent;
//   - EVAL 回 MOVED / ASK / TRYAGAIN / CLUSTERDOWN / LOADING / READONLY:确定没执行,刷新路由表后重发,不计入结果未知的次数,
//     有自己的上限 ownerEpochMintNotExecutedLimit;
//   - pipeline 没发出去(errMintPipelineNotSent:找不到 slot 主节点、池等待超时、拨号失败、新连接握手失败):确定没执行,**不重发**,
//     立即返回 —— 此前没有结果未知的发送时回 ErrOwnerEpochMintNotSent(包装),调用方据此知道 Redis 一个字节都没改,可以用剩下的
//     预算兜底;此前已有结果未知的发送时仍按结果未知返回。ctx 在等连接时到期,go-redis 给各条命令设的是 ctx 错误,与发出去之后
//     的读写失败分不开,按结果未知处理(保守一侧);
//   - EVAL 是其余错误回复(脚本 error_reply、WRONGTYPE、OOM 等):确定性的,不重发,返回 error;
//   - 此前已有结果未知的发送时,之后任何一种终止(重定向次数耗尽、预算不够、没发出去、被拒、重发耗尽)都包上
//     ErrOwnerEpochMintResultUnknown:这一次的结局说明不了首发;
//   - EVAL 传输错误(发出去之后读写失败、ctx 截止):结果未知,退避后在新连接上重发整条 pipeline,最多 ownerEpochMintAttempts 次。
//     首发若已生效,凭标记的铸造会被脚本的重放识别认出来;脚本在识别分支里把 owner_epoch 原值写回一次,所以新连接上的
//     WAITAOF 仍覆盖首发那次写。不凭标记的铸造认不出,重发回 0;调用方据 Attempts > 1 把它当结果未知,按原字节回滚;
//   - EVAL 有回复之后不再重发:WAITAOF 的结论原样写进 Durability,由调用方按「推送失败」处理不满足的情形。
func (m *RedisOwnerEpochMinter) EvalAndConfirm(ctx context.Context, script string, keys []string, args ...any) (MintEvalResult, error) {
	if len(keys) == 0 {
		return MintEvalResult{}, errors.New("owner epoch mint: script needs at least one key")
	}
	if err := playerredis.CheckKeys(keys); err != nil {
		return MintEvalResult{}, fmt.Errorf("owner epoch mint keys rejected, nothing sent: %w", err)
	}
	// lastErr 只记「发出去了、结果未知」的那一类错误:为 nil(等价于 attempt == 1)说明此前没有任何一次结果未知的发送。
	var lastErr error
	attempt := 1
	notExecuted := 0
	askAddr := ""
	for {
		var waitMs int64
		if m.ack.enabled() {
			deadline, hasDeadline := ctx.Deadline()
			var ok bool
			waitMs, ok = waitAOFBudgetMs(time.Now(), deadline, hasDeadline, m.ack.timeout, ownerEpochMintDeadlineMargin)
			if !ok {
				if lastErr == nil {
					return MintEvalResult{}, fmt.Errorf("%w: deadline budget too short for WAITAOF", ErrOwnerEpochMintNotSent)
				}
				return MintEvalResult{Attempts: attempt - 1},
					fmt.Errorf("%w after %d attempt(s), no budget left to resend: %w", ErrOwnerEpochMintResultUnknown, attempt-1, lastErr)
			}
		}

		started := time.Now()
		evalCmd, waitCmd, evalErr := m.sendPipeline(ctx, askAddr, script, keys, args, waitMs)
		elapsed := time.Since(started)
		askAddr = ""
		if evalErr == nil {
			durability, durableErr := m.judgeWaitAOF(waitCmd)
			return MintEvalResult{
				Reply:      evalCmd.Val(),
				Durability: durability,
				DurableErr: durableErr,
				Attempts:   attempt,
				Elapsed:    elapsed,
			}, nil
		}

		if kind, addr := playerredis.ClassifyNotExecuted(evalErr); kind != playerredis.NotExecutedNo {
			notExecuted++
			if notExecuted > ownerEpochMintNotExecutedLimit {
				return MintEvalResult{Attempts: attempt}, unknownIfEarlier(
					fmt.Errorf("owner epoch mint EVAL still redirected after %d resend(s): %w", ownerEpochMintNotExecutedLimit, evalErr), lastErr)
			}
			if kind == playerredis.NotExecutedAsk {
				askAddr = addr
				continue
			}
			playerredis.ReloadTopology(ctx, m.client)
			if err := sleepCtx(ctx, mintNotExecutedBackoff()); err != nil {
				return MintEvalResult{Attempts: attempt}, unknownIfEarlier(
					fmt.Errorf("owner epoch mint EVAL redirected and the retry wait ended (%v): %w", err, evalErr), lastErr)
			}
			continue
		}
		if errors.Is(evalErr, errMintPipelineNotSent) {
			// 这一次一个字节都没发出去,不在这里重试:多半是池被占满(每条连接都在等 WAITAOF)或节点连不上,再排一次队只会把调用方
			// 剩下的预算耗在等连接上,最后被 ctx 截止打成「结果未知」,调用方就没时间兜底了(例如回滚改走共享连接池)。
			// 排在错误回复的判断之前:新连接握手被拒(WRONGPASS 等)也是错误回复,但脚本根本没跑。
			if lastErr == nil {
				return MintEvalResult{}, fmt.Errorf("%w: %w", ErrOwnerEpochMintNotSent, evalErr)
			}
			return MintEvalResult{Attempts: attempt - 1},
				fmt.Errorf("%w after %d attempt(s); the resend never reached redis: %w (earlier unknown result: %v)", ErrOwnerEpochMintResultUnknown, attempt-1, evalErr, lastErr)
		}
		if isRedisErrorReply(evalErr) {
			// 首发若结果未知,这一次的拒绝(例如 OOM)说明不了首发有没有执行。
			return MintEvalResult{Attempts: attempt}, unknownIfEarlier(
				fmt.Errorf("owner epoch mint script rejected by redis (deterministic, not resent): %w", evalErr), lastErr)
		}

		lastErr = evalErr
		if attempt >= ownerEpochMintAttempts {
			return MintEvalResult{Attempts: attempt},
				fmt.Errorf("%w after %d attempt(s): %w", ErrOwnerEpochMintResultUnknown, attempt, lastErr)
		}
		if err := sleepCtx(ctx, mintRetryBackoff()); err != nil {
			return MintEvalResult{Attempts: attempt},
				fmt.Errorf("%w after %d attempt(s) (retry wait: %v): %w", ErrOwnerEpochMintResultUnknown, attempt, err, lastErr)
		}
		attempt++
	}
}

// sendPipeline 发一次 EVAL + WAITAOF。第三个返回值是 EVAL 的结论:nil = EVAL 有正常回复;包装 errMintPipelineNotSent = 这一次
// 一个字节都没发出去。askAddr 非空时前置 ASKING 发往这个节点,否则发往持有 keys[0] 所在 slot 的主节点。
func (m *RedisOwnerEpochMinter) sendPipeline(ctx context.Context, askAddr, script string, keys []string, args []any, waitMs int64) (*goredis.Cmd, *goredis.Cmd, error) {
	var node *goredis.Client
	if askAddr != "" {
		node = playerredis.NewNodeClient(m.conf, askAddr)
		defer func() { _ = node.Close() }()
	} else {
		var err error
		if node, err = playerredis.MasterForKey(ctx, m.client, keys[0]); err != nil {
			return nil, nil, fmt.Errorf("%w: locating the slot master: %w", errMintPipelineNotSent, err)
		}
	}
	var evalCmd, waitCmd *goredis.Cmd
	// 判据是逐条命令的结果:Pipelined 的返回值只是第一条失败命令的错误(EVAL 有回复、WAITAOF 读失败时它也非空)。
	// 只有一个例外要靠它 —— 连接都没拿到,见下。
	_, pipelineErr := node.Pipelined(ctx, func(p goredis.Pipeliner) error {
		if askAddr != "" {
			p.Do(ctx, "ASKING")
		}
		evalCmd = p.Eval(ctx, script, keys, args...)
		if m.ack.enabled() {
			waitCmd = p.Do(ctx, "WAITAOF", m.ack.numLocal, m.ack.numReplicas, waitMs)
		}
		return nil
	})
	if evalCmd == nil {
		return nil, nil, errors.New("pipeline callback was not invoked")
	}
	if err := evalCmd.Err(); err != nil {
		return evalCmd, waitCmd, err
	}
	if evalCmd.Val() == nil {
		// 连接都没拿到(池等待超时、拨号失败、新连接握手失败):go-redis 9.17 的 generalProcessPipeline 在 MaxRetries=0 时遇到这类
		// 「可重试」的取连接错误直接退出循环,不调 setCmdsErr,错误只从 Pipelined 返回,各条命令既没有错误也没有值。
		// 有回复的 EVAL 必有值或错误(脚本回 nil 时 go-redis 设 redis.Nil),所以「两样都没有」只可能是这种情形。
		// 以前这里按「EVAL 有回复」交回 Reply = nil:铸造报「CAS 返回值非法」,回滚被当成结果未知、不执行也不兜底。
		if pipelineErr == nil {
			pipelineErr = errors.New("EVAL has neither a reply nor an error")
		}
		return evalCmd, waitCmd, fmt.Errorf("%w: %w", errMintPipelineNotSent, pipelineErr)
	}
	return evalCmd, waitCmd, nil
}

// judgeWaitAOF 把 WAITAOF 那条命令的结果翻成结论。waitCmd 为 nil = 没发(两项都配 0)。
func (m *RedisOwnerEpochMinter) judgeWaitAOF(waitCmd *goredis.Cmd) (MintDurability, error) {
	if waitCmd == nil {
		return MintDurabilityDisabled, nil
	}
	return judgeWaitAOFReply(waitCmd, m.ack.numLocal, m.ack.numReplicas)
}

// judgeWaitAOFReply 是 judgeWaitAOF 的纯函数部分(单测用 goredis.NewCmd + SetVal / SetErr 构造回复)。
func judgeWaitAOFReply(waitCmd *goredis.Cmd, numLocal, numReplicas int) (MintDurability, error) {
	acks, err := waitCmd.Slice()
	if err != nil {
		if isRedisErrorReply(err) {
			return MintDurabilityError, fmt.Errorf("WAITAOF rejected (needs appendonly yes and Redis >= 7.2): %w", err)
		}
		return MintDurabilityError, fmt.Errorf("WAITAOF: %w", err)
	}
	if err := checkWaitAOFReply(acks, numLocal, numReplicas); err != nil {
		if errors.Is(err, errUnexpectedWaitAOFReply) {
			return MintDurabilityError, err
		}
		return MintDurabilityNotDurable, err
	}
	return MintDurabilityConfirmed, nil
}

// Probe 是启动期的 WAITAOF 能力探针:在每个主节点的同一条连接上先写一个探针键、再发 WAITAOF,报错或份数不足返回 error,
// 调用方据此拒启。未开启时什么都不发,返回 nil。
//
// 为什么在启动期挡:WAITAOF 的配置错误(appendonly no 回 ERR、Redis < 7.2 回 unknown command、NumReplicas 写了 1 而拓扑里
// 没有副本或副本没开 AOF)是确定性的,留到运行期就是每一次铸造都被当成未落盘回滚,所有换节点 / 首登都失败。
//
// 为什么要先写:WAITAOF 等的是本连接最后一次写的复制偏移。新连接没写过东西(偏移 0),本地份数立即算满;副本记的
// 刷盘偏移初值也是 0,没开 AOF 的副本从不上报(networking.c 的 repl_aof_off 初值、replication.c replicationSendAck 不发
// FACK),0 ≥ 0 照样计数 —— 不先写的探针查不出「副本没开 AOF」。先写一次,确认的就是真实的刷盘与副本上报。
// 等待取 max(配置值, ownerEpochMintProbeWaitAOFTimeout):配置值是铸造的预算,对启动期太紧,健康拓扑也可能偶尔判失败。
//
// Cluster 下逐个主节点探:配置错误可能只在其中一个节点上。主节点是副本时(探针之后才切的主)不在这里管,运行期按「未落盘」回滚。
func (m *RedisOwnerEpochMinter) Probe(ctx context.Context) error {
	if !m.ack.enabled() {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, m.probeWaitAOFTimeout()+ownerEpochMintProbeTimeoutSlack)
	defer cancel()
	return playerredis.ForEachMaster(probeCtx, m.client, m.probeNode)
}

// probeWaitAOFTimeout 是探针里 WAITAOF 的等待上限,见 Probe。
func (m *RedisOwnerEpochMinter) probeWaitAOFTimeout() time.Duration {
	return max(m.ack.timeout, ownerEpochMintProbeWaitAOFTimeout)
}

// probeKeyFor 给 node 找一个落在它自己 slot 上的探针键:单实例第一个就是;Cluster 下按 tag 逐个试,用路由表
// (playerredis.MasterForKey)认出持有者,与 node 按地址比。找不到返回 error(路由表还没覆盖到这个节点)。
func (m *RedisOwnerEpochMinter) probeKeyFor(ctx context.Context, node *goredis.Client) (string, error) {
	addr := node.Options().Addr
	for i := 0; i < ownerEpochMintProbeKeySearchLimit; i++ {
		key := fmt.Sprintf("%s{%d}", ownerEpochMintProbeKeyPrefix, i)
		owner, err := playerredis.MasterForKey(ctx, m.client, key)
		if err != nil {
			return "", fmt.Errorf("locating the slot master of probe key %s: %w", key, err)
		}
		if owner.Options().Addr == addr {
			return key, nil
		}
	}
	return "", fmt.Errorf("no probe key routes to master %s within %d tags", addr, ownerEpochMintProbeKeySearchLimit)
}

func (m *RedisOwnerEpochMinter) probeNode(ctx context.Context, node *goredis.Client) error {
	timeoutMs := m.probeWaitAOFTimeout().Milliseconds()
	key, err := m.probeKeyFor(ctx, node)
	if err != nil {
		return fmt.Errorf("owner epoch mint WAITAOF probe: %w", err)
	}
	var setCmd *goredis.StatusCmd
	var waitCmd *goredis.Cmd
	// 探针键的写与 WAITAOF 必须在同一条连接上,所以放进同一个 pipeline。判据是逐条命令的结果;Pipelined 的返回值只用于
	// 「连接都没拿到」这一种情形(各条命令既无错误也无值,见 sendPipeline)。
	_, pipelineErr := node.Pipelined(ctx, func(p goredis.Pipeliner) error {
		setCmd = p.Set(ctx, key, fmt.Sprint(time.Now().UnixMilli()), ownerEpochMintProbeKeyTTL)
		waitCmd = p.Do(ctx, "WAITAOF", m.ack.numLocal, m.ack.numReplicas, timeoutMs)
		return nil
	})
	if setCmd == nil || waitCmd == nil {
		return errors.New("owner epoch mint WAITAOF probe: pipeline callback was not invoked")
	}
	if err := setCmd.Err(); err != nil {
		if !isRedisErrorReply(err) {
			return fmt.Errorf("owner epoch mint WAITAOF probe not executed (connection / context): %w", err)
		}
		return fmt.Errorf("owner epoch mint WAITAOF probe write of %s rejected: %w", key, err)
	}
	if setCmd.Val() == "" {
		if pipelineErr == nil {
			pipelineErr = errors.New("probe write has neither a reply nor an error")
		}
		return fmt.Errorf("owner epoch mint WAITAOF probe not executed (connection / context): %w", pipelineErr)
	}
	acks, err := waitCmd.Slice()
	if err != nil {
		if !isRedisErrorReply(err) {
			// 没执行(连不上、ctx 已结束)单独报,否则会报成「needs appendonly yes」,把运维引错方向。
			return fmt.Errorf("owner epoch mint WAITAOF probe not executed (connection / context): %w", err)
		}
		return fmt.Errorf("owner epoch mint WAITAOF %d %d %d failed (needs appendonly yes and Redis >= 7.2; "+
			"set OwnerEpochMint.WaitAOFNumLocal/WaitAOFNumReplicas to 0 only where no AOF exists): %w",
			m.ack.numLocal, m.ack.numReplicas, timeoutMs, err)
	}
	if err := checkWaitAOFReply(acks, m.ack.numLocal, m.ack.numReplicas); err != nil {
		return fmt.Errorf("owner epoch mint WAITAOF probe (check OwnerEpochMint.WaitAOFNumLocal / WaitAOFNumReplicas against the topology): %w", err)
	}
	return nil
}

// Close 关闭专用客户端。
func (m *RedisOwnerEpochMinter) Close() error {
	return m.client.Close()
}

// 以下是本通道的纯函数。全仓现在只有 scene_manager 发 WAITAOF:go/db 重试入队与 data_service 路由发布那两份同名实现已随
// 存档迁 TiDB、映射直读 TiDB 删除,没有别的副本要同步改。

// isRedisErrorReply 判断 err 是不是 Redis 回的错误回复(确定性错误)。网络错误、ctx 错误都不是。
func isRedisErrorReply(err error) bool {
	var re goredis.Error
	return errors.As(err, &re)
}

// checkWaitAOFReply 判断 WAITAOF 的回复 [numlocal, numreplicas] 是否满足要求的份数。
// 份数不足回普通错误;形状不对回 errUnexpectedWaitAOFReply。
func checkWaitAOFReply(vals []any, numLocal, numReplicas int) error {
	if len(vals) != 2 {
		return fmt.Errorf("%w: %d elements %v, want [numlocal, numreplicas]", errUnexpectedWaitAOFReply, len(vals), vals)
	}
	local, localOK := vals[0].(int64)
	replicas, replicasOK := vals[1].(int64)
	if !localOK || !replicasOK || local < 0 || replicas < 0 {
		return fmt.Errorf("%w: %v", errUnexpectedWaitAOFReply, vals)
	}
	if local < int64(numLocal) || replicas < int64(numReplicas) {
		return fmt.Errorf("WAITAOF acked numlocal=%d numreplicas=%d, want at least %d and %d", local, replicas, numLocal, numReplicas)
	}
	return nil
}

// waitAOFBudgetMs 算本次 WAITAOF 的 timeout(毫秒):min(configured, 截止前剩余 − margin),**先截断成整毫秒再判断**。
// 结果小于 1 时 ok=false,调用方不得发送 —— WAITAOF 的 timeout 为 0 表示无限阻塞。没有截止时间时取 configured。
func waitAOFBudgetMs(now, deadline time.Time, hasDeadline bool, configured, margin time.Duration) (int64, bool) {
	budget := configured
	if hasDeadline {
		if remaining := deadline.Sub(now) - margin; remaining < budget {
			budget = remaining
		}
	}
	ms := budget.Milliseconds()
	if ms < 1 {
		return 0, false
	}
	return ms, true
}

// mintRetryBackoff 在 [Min, Max] 内均匀取一个等待时长。
func mintRetryBackoff() time.Duration {
	return ownerEpochMintRetryBackoffMin + rand.N(ownerEpochMintRetryBackoffMax-ownerEpochMintRetryBackoffMin+1)
}

// mintNotExecutedBackoff 在 [Min, Max] 内均匀取一个等待时长。
func mintNotExecutedBackoff() time.Duration {
	return ownerEpochMintNotExecutedBackoffMin + rand.N(ownerEpochMintNotExecutedBackoffMax-ownerEpochMintNotExecutedBackoffMin+1)
}

// sleepCtx 可取消的等待:ctx 先结束就立即返回 ctx.Err()。
func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
