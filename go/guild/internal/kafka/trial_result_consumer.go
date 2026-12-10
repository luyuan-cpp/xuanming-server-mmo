package kafka

// 同道历练对局结果消费者(设计 docs/design/guild-phase2/06-activities.md §6.28)。
//
// 一局打完、match 把终局提交进 SQL 之后,match 的终局发件箱把 contracts.kafka.BattleResultEvent 发到全局 topic
// match-results(key = battle_id,payload 直接是事件、不套 *Command 信封)。只发 COMPLETE 的局:作废(ABORT)的局只在 SQL
// 记终局、不进这个 topic,历练作废的释放走巡检器读 match 的 SQL 终局(trial_launch.go)。battle 节点已不直接发这个 topic。
// match 用消费组 match-rating 读它算评分;guild 用**另一个**消费组 guild-trial 读同一个 topic,只挑出帮会同道历练的对局
// 交给结算。两个消费组各有各的位点,互不影响。
//
// 分工(只有一处权威,别在这里重复实现):
//
//	本文件   拉取 → 反序列化 → 过滤(是不是帮会历练)→ 调 handler → 决定"提交位点"还是"退避后重调"
//	handler  logic.GuildLogic.SettleTrialResult:结算事务、幂等闸门、毒消息标记全在它里面。本文件不碰 MySQL、不碰 Redis。
//
// 四条纪律:
//
//  1. **至少一次 + 幂等**。位点在 handler 回 nil 之后才提交(CommitInterval=0,逐条同步提交)。提交前崩溃、
//     重平衡、match 发件箱的重投都会让同一局再来一遍,由 handler 的幂等闸门
//     (对局行 SETTLED)挡住,回"已结算过",照常提交。
//  2. **暂时性失败不提交、不跳过、不设次数上限**(与 AGENTS §11.3"重试要有次数上限"的偏离,理由如下)。
//     handler 回 error = MySQL / Redis 故障、写冲突、号段不可用。这些都会自己好,而跳过 = 这一局的
//     帮贡、资金、物品永久不发(玩家资产路径,fail-closed)。所以按 1s、2s、4s … 封顶 30s 退避,一直重调到成功
//     或进程退出。
//     代价是**本进程的历练结果消费整个停在这条消息上,不只是它所在的那个分区**:消费是单协程串行的
//     (consume 是唯一的循环,重调就发生在这个协程里),而消费组 reader 把本进程分到的全部分区汇进同一个
//     FetchMessage —— 卡住期间一条也不再取,别的分区、别的 zone、别的帮的结果都跟着等。只有一个 guild 副本时
//     (它独占全部分区)等的是全服的历练结算;多副本时是这个副本名下的那几个分区(reader 的心跳在它自己的协程里
//     照常发,卡住不会触发重平衡把分区让给别的副本)。这段时间里:
//       - 已登记的对局,由巡检器在登记 ResultOverdue(默认 420s)之后从 match 权威库的 SQL 终局兜底结算
//         (巡检器在另一个协程,走同一个 SettleTrialResult);
//       - 没有登记行的对局(开战时登记失败、或 match 超时而实际已开战)只能等这里恢复。
//     不丢奖,只是晚到。它是可见的:guild_trial_result_total{result="handler_retry"} 持续上涨、消费组在本进程
//     名下**各个分区**的 lag 一起上涨,每次重调一条 ERROR。人工出口见 06 §6.35a 场景一。
//     为什么不按分区隔离(v1 的取舍):topic 的 key 是 battle_id,分区与 zone / 帮会没有对应关系,
//     一个帮会的在途对局散在每一个分区上,隔离换不来"别的帮不受影响";而 kafka-go 的
//     消费组 reader 不能按分区暂停,要隔离就得在进程内无上限地缓存被卡分区的后续消息。
//     不加抖动:每个进程同一时刻至多在重调 1 条,形不成惊群。
//     确定性失败(溢出、奖励包坏、上下文畸形)由 handler 自己标成毒消息并回 nil,不会走到这条路上。
//     生产路径(RelayAdmission 非 nil,走 kafkautil.BoundConsumerGroup)的重调由 owner 做(设计 docs/design/kafka-bound-consumer-group.md):
//     每次回调只试一次(processRecordOnce),失败后 owner 按同样的 1s~30s 退避(带抖动)原地重调,退避期间不占 serial,
//     别的分区照常结算;再均衡时 owner 不提交、把这条交还 Kafka,由新属主重投。
//     生产路径不再无限重调(2026-11-12):同一条失败 20 次(trialResultDeadLetterAttempts,约 7.5 分钟,长于巡检器的
//     ResultOverdue 420s)就写进死信 topic guild-trial-dlq、提交越过它,毒丸不再卡住本副本名下的分区;死信写成功才越过,
//     写不进就留在原处。已登记的对局在这之前多半已由巡检器结算(结算幂等);其余按 docs/ops/kafka-bound-consumer-runbook.md
//     修好原因后重放。只有不变量破坏、提交点越过保留期、保留期删掉了没处理的记录,或排空收尾核不到交还记录的结局,才 HOLD 并停止取新。
//  3. **与 guild 无关的消息只提交、不处理**。match-results 里绝大多数是普通对局(没有活动上下文)或别的活动类型;
//     它们的终局与 guild 无关。
//  4. **单次 handler 的 panic 只算一次暂时性失败**(safego.Run)。让它把消费 goroutine 带走的后果更糟:
//     reader 关闭 → 重平衡 → 别的副本接手同一条消息 → 同样 panic,最后全服没有消费者,而进程都还活着。
//     panic 不记排空 HOLD(2026-11-12 改):它和返回错误一样是这一条的一次失败,由 owner 退避重调,次数到上限转死信;
//     记 HOLD 会让之后的维护排空永远不成立,而这一条的结局其实是确定的(没提交)。
//
// 本文件不 import internal/logic 与 internal/config:svc 已经 import 了本包(GateCommandBuilder),
// 再从这里指回 logic,logic 就永远不能依赖 svc。结算入口与两个计数出口由 guild.go 以回调注入
// (写法同 go/match/internal/kafka/result_consumer.go)。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"shared/drainproof"
	"strconv"
	"strings"
	"sync"
	"time"

	kafkago "github.com/segmentio/kafka-go"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"

	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	matchpb "proto/match"
	"shared/kafkautil"
	"shared/safego"
	"shared/tracing/kafkagotrace"
)

// TrialResultConsumerConfig 是消费者参数,由 guild.go 从 config.Config 装配。
type TrialResultConsumerConfig struct {
	RelayAdmission *drainproof.Session
	// Brokers 是 Kafka 地址(= guild 的 Kafka.Brokers)。
	Brokers []string
	// Topic 必须与 match 的 ResultTopic 相同(默认 match-results,全局、不带 zone 段;生产者只有 match 的终局发件箱)。
	Topic string
	// GroupID 是消费组(默认 guild-trial)。guild 的所有副本必须同组:同组分摊分区,每条结果只被一个副本处理。
	GroupID string
	// Partitions 必须与 match 的 ResultTopicPartitions 相同。topic 由先起的一方建出来,分区数建后不可变;
	// 与 broker 现状不一致时 EnsureTopics 报错,消费者不启动(每 30s 重试并打 ERROR),让部署问题暴露出来。
	Partitions        int32
	RequireDurability bool
}

// TopicSpec同时供启动门禁和后台消费者使用，防止先启动的Guild创建弱耐久topic。
func (c TrialResultConsumerConfig) TopicSpec() kafkautil.TopicSpec {
	spec := kafkautil.TopicSpec{Name: c.Topic, Partitions: c.Partitions, RetentionMs: trialResultTopicRetentionMs}
	if c.RequireDurability {
		spec.ReplicaFactor = 3
		spec.RequireDurability = true
	}
	return spec
}

// DeadLetterTopicSpec 是本消费组的死信 topic(<GroupID>-dlq,默认 guild-trial-dlq)契约,耐久要求跟结果 topic 走。
// 与 TopicSpec 一起出现在启动门禁和后台消费者的 EnsureTopics 里:写死信的 writer 不自动建 topic。
func (c TrialResultConsumerConfig) DeadLetterTopicSpec() kafkautil.TopicSpec {
	return kafkautil.DeadLetterTopicSpec(c.GroupID, c.RequireDurability)
}

// TopicSpecs 是消费者启动前要确保的全部 topic:结果 topic 与本组的死信 topic。
func (c TrialResultConsumerConfig) TopicSpecs() []kafkautil.TopicSpec {
	return []kafkautil.TopicSpec{c.TopicSpec(), c.DeadLetterTopicSpec()}
}

// TrialResultHandler 处理一条帮会历练的对局结果。
//
//   - 返回 nil:这一局有了定论(已结算 / 此前已结算过 / 帮会已解散 / 上下文不可用 / 已标成毒消息)。消费者提交位点。
//   - 返回 error:暂时性失败,什么都没提交。消费者**不提交位点**,退避后带同一条消息重调,直到成功或 ctx 结束。
//
// 必须幂等(同一条消息会被调任意多次),必须在 ctx 结束时尽快返回。每次调用的 ctx 带 trialResultHandleTimeout 的截止时间。
type TrialResultHandler func(ctx context.Context, ev *kafkapb.BattleResultEvent) error

// TrialResultCounters 是消费者自己的计数出口。指标在 logic 包注册(guild_trial_result_total、guild_trial_result_consumer_*),
// 本包不许另建同名指标(重复注册会 panic),所以经回调计数。字段为 nil = 不计(单测)。
type TrialResultCounters struct {
	// DecodeError:一条消息反序列化失败(生产路径转死信后提交,旧路径直接提交;都不再处理)。
	DecodeError func()
	// HandlerRetry:handler 回了暂时性错误,消费者将退避后重调(每次重调计一次)。
	HandlerRetry func()
	// LagObserver 接收消费组 lag 探针每一轮的结果(生产路径;告警 deploy/k8s/guild-trial-result-consumer-alerts.yaml)。
	// nil = 不起探针(单测)。
	LagObserver kafkautil.GroupLagObserver
}

const (
	// trialResultTopicRetentionMs:topic 保留 7 天。与 match 的 resultTopicRetentionMs 同值 ——
	// 两个服务启动时都会把这个 topic 的 retention.ms 设成自己的值,不同值会互相覆盖。
	trialResultTopicRetentionMs = 7 * 24 * 3600 * 1000
	// trialResultFetchBackoff:拉取失败(broker 抖动、重平衡)后的固定退避。
	trialResultFetchBackoff = time.Second
	// handler 暂时性失败的退避:1s 起、逐次翻倍、封顶 30s(06 §6.28 第 4 步)。
	trialResultRetryBackoffMin = time.Second
	trialResultRetryBackoffMax = 30 * time.Second
	// trialResultStartRetryInterval:启动时确保 topic 失败(Kafka 未就绪、分区数不符)后多久再试。
	// 不拒绝 guild 启动:帮会的其余功能不依赖 Kafka 消费(写法同 match_service.go 的结果消费者)。
	trialResultStartRetryInterval = 30 * time.Second
	// trialResultHandleTimeout:单次调 handler 的上限(纵深防御)。结算正常在几秒内结束
	// (结算事务有自己的子预算,提交后的同步投递合计封顶约 3.5s);某个依赖把调用挂住时,到点按一次暂时性失败处理,
	// 换来一条日志与一次计数,而不是一个不出声的、永远停住的消费者(纪律 2:停住的是本进程名下的全部分区)。
	// 到点时事务回滚(或提交结果不明),重调由幂等闸门兜住。
	trialResultHandleTimeout = 30 * time.Second
	// trialResultDeadLetterAttempts:生产路径同一条失败多少次转死信。owner 的退避 1s 起翻倍、30s 封顶、带抖动,约 4–7.5 分钟。
	// 已登记的对局到 ResultOverdue(420s)由巡检器从 match 的 SQL 终局结算,与转死信谁先谁后无关;死信里的那条重放时走幂等闸门。
	trialResultDeadLetterAttempts = 20
	// trialResultLagProbeInterval:消费组 lag 探针的周期(与 match 结果消费组的探针相同)。
	trialResultLagProbeInterval = 30 * time.Second
)

// safego 点位名:直接成为 safego_panic_total 的 label,必须是常量。
const (
	trialResultHandlePoint      = "guild.kafka.trial_results.handle"
	trialResultEnsureTopicPoint = "guild.kafka.trial_results.ensure_topic"
	trialResultLagProbePoint    = "guild.kafka.trial_results.lag_probe"
)

// errTrialHandlerPanicked:handler panic 被兜住后折成的暂时性错误(纪律 4)。栈由 safego 打在日志里。
var errTrialHandlerPanicked = errors.New("trial result handler panicked (see goroutine_panic log)")

// trialReader 是消费循环对 Kafka reader 的全部要求;*kafkago.Reader 满足它。抽成接口只为可测(不连真实 Kafka)。
type trialReader interface {
	FetchMessage(ctx context.Context) (kafkago.Message, error)
	CommitMessages(ctx context.Context, msgs ...kafkago.Message) error
	Close() error
}

// TrialResultConsumer 是历练对局结果的消费者。构造后只被 Run 的那一个 goroutine 使用。
type TrialResultConsumer struct {
	bound *kafkautil.BoundConsumerGroup
	// deadLetter 是生产路径 owner 的死信写入端,Run 返回前关掉(owner 的 Run 返回之后不会再写死信)。
	deadLetter *kafkautil.KafkaDeadLetterSink
	serial     sync.Mutex
	cfg        TrialResultConsumerConfig
	handle     TrialResultHandler
	counters   TrialResultCounters

	// 以下三个是与外界的接缝:生产取 NewTrialResultConsumer 填的默认实现,单测换成替身。
	ensureTopics func(brokers []string, specs []kafkautil.TopicSpec) error
	openReader   func(cfg TrialResultConsumerConfig) trialReader
	// sleep 可中断地等待 d;ctx 结束返回 false。
	sleep func(ctx context.Context, d time.Duration) bool
}

// NewTrialResultConsumer 校验参数并建消费者,不连 Kafka(连接发生在 Run 里)。
// 参数非法只可能是装配或配置错误,返回 error 由调用方决定拒启。
func NewTrialResultConsumer(cfg TrialResultConsumerConfig, handle TrialResultHandler, counters TrialResultCounters) (*TrialResultConsumer, error) {
	if handle == nil {
		return nil, errors.New("guild trial result consumer: nil handler")
	}
	brokers := make([]string, 0, len(cfg.Brokers))
	for _, broker := range cfg.Brokers {
		if strings.TrimSpace(broker) != "" {
			brokers = append(brokers, broker)
		}
	}
	if len(brokers) == 0 {
		return nil, errors.New("guild trial result consumer: Kafka.Brokers is empty, cannot consume battle results")
	}
	if strings.TrimSpace(cfg.Topic) == "" || strings.TrimSpace(cfg.GroupID) == "" {
		return nil, errors.New("guild trial result consumer: Topic / GroupID must not be empty")
	}
	if cfg.Partitions < 1 {
		return nil, fmt.Errorf("guild trial result consumer: Partitions (%d) must be >= 1 and equal match's ResultTopicPartitions", cfg.Partitions)
	}
	cfg.Brokers = brokers
	consumer := &TrialResultConsumer{
		cfg:          cfg,
		handle:       handle,
		counters:     counters,
		ensureTopics: kafkautil.EnsureTopics,
		openReader:   openTrialResultReader,
		sleep:        sleepTrialResult,
	}
	if cfg.RelayAdmission != nil {
		sink, err := kafkautil.NewKafkaDeadLetterSink(cfg.Brokers, cfg.DeadLetterTopicSpec())
		if err != nil {
			return nil, err
		}
		owner, err := kafkautil.NewBoundConsumerGroup(kafkautil.BoundConsumerGroupConfig{
			Group:          kafkago.ConsumerGroupConfig{ID: cfg.GroupID, Brokers: cfg.Brokers, Topics: []string{cfg.Topic}, StartOffset: kafkago.FirstOffset},
			Reader:         kafkago.ReaderConfig{MinBytes: 1, MaxBytes: 1 << 20, MaxWait: 500 * time.Millisecond},
			HandlerTimeout: 5 * time.Minute,
			DeadLetter:     &kafkautil.DeadLetterConfig{Sink: sink, MaxAttempts: trialResultDeadLetterAttempts},
		}, cfg.RelayAdmission, consumer.handleBound)
		if err != nil {
			_ = sink.Close()
			return nil, err
		}
		consumer.bound = owner
		consumer.deadLetter = sink
	}
	return consumer, nil
}

// openTrialResultReader 建消费组 reader(参数照 match 的结果消费者)。
func openTrialResultReader(cfg TrialResultConsumerConfig) trialReader {
	return kafkago.NewReader(kafkago.ReaderConfig{
		Brokers: cfg.Brokers,
		GroupID: cfg.GroupID,
		Topic:   cfg.Topic,
		// 新消费组从最早开始:guild 晚于 battle 启动、或首次上线时,已经发出的历练结果不能丢。
		// 普通对局在过滤那一步就跳过;带上下文而未结算的是真实的对局,补发是对的(06 §6.34 T12)。
		StartOffset: kafkago.FirstOffset,
		MinBytes:    1,
		MaxBytes:    1 << 20,
		MaxWait:     500 * time.Millisecond,
		// CommitInterval=0:每条处理完同步提交。崩溃最多重放一条,由幂等闸门兜住;
		// 也让"消费组 lag = 0"成为可信的验收判据(异步批量提交会让空闲时的 lag 停在非 0)。
		CommitInterval: 0,
	})
}

// sleepTrialResult 可中断的等待;ctx 结束返回 false。
func sleepTrialResult(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Run 阻塞运行消费者,直到 ctx 结束:确保 topic 存在(失败每 30s 重试,不放弃)→ 建 reader → 逐条消费。
//
// 调用方负责把它放进自己的 goroutine(guild.go 用 safego.Go("guild.kafka.trial_results"))。
// ctx 结束后在有界时间内返回:等待与拉取都可中断;正在进行的 handler 靠它自己响应 ctx;
// 正在进行的"确保 topic"(sarama 的管理连接不接受 ctx)会被丢下,由它自己的套接字超时收尾。
// 返回前关闭 reader(离开消费组,分区交还给别的副本)。Run 只应调用一次。
func (c *TrialResultConsumer) Run(ctx context.Context) {
	if c.bound != nil {
		c.runBound(ctx)
		return
	}
	if !c.waitForTopic(ctx) {
		return
	}
	reader := c.openReader(c.cfg)
	defer func() {
		if err := reader.Close(); err != nil {
			if c.cfg.RelayAdmission != nil {
				c.cfg.RelayAdmission.Hold()
			}
			logx.Errorf("[GuildTrial] Failed to close trial result reader: %v", err)
		}
	}()
	// 这一行是部署验收的判据(06 §6.46 B6b-srv2):topic 与 group 都**不带** _zN 后缀。改文案要同步改文档。
	logx.Infof("[GuildTrial] Trial result consumer started topic=%s group=%s partitions=%d brokers=%v",
		c.cfg.Topic, c.cfg.GroupID, c.cfg.Partitions, c.cfg.Brokers)
	c.consume(ctx, reader)
	logx.Info("[GuildTrial] Trial result consumer stopped")
}

// runBound 是生产路径(kafkautil.BoundConsumerGroup)的 Run:起 lag 探针 → 确保结果 topic 与本组死信 topic → 跑 owner,
// 直到 ctx 结束。返回前等探针退出、关掉死信写入端(此时 owner 的 Run 已返回,不会再写死信)。
//
// 启动检查同步做，不能遗留未 join 的 topic 管理任务。失败（Kafka 暂不可达）每 30s 重试、不放弃：这时还没接纳任何记录，
// 没有未知结局，不记 HOLD；ctx 先结束就不启动 owner（之后的 CloseAndReport 给零接纳收据）。
func (c *TrialResultConsumer) runBound(ctx context.Context) {
	defer func() {
		if err := c.deadLetter.Close(); err != nil {
			logx.Errorf("[GuildTrial] Failed to close the dead-letter writer of trial results: %v", err)
		}
	}()
	// lag 探针与消费本身无关:topic 还没确保好、owner 卡在一条上、甚至 HOLD 之后,它照样报(连不上就按实例报探针失明)——
	// 这正是要发现的情形;所以它最先起、跟 ctx 走,不跟 owner 走。
	probeDone := c.startLagProbe(ctx)
	defer func() { <-probeDone }()
	for attempt := 1; ; attempt++ {
		err := c.ensureTopics(c.cfg.Brokers, c.cfg.TopicSpecs())
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		logx.Errorf("[GuildTrial] Failed to ensure trial result topic %s and dead-letter topic %s; consumer owner not started, retrying after %v (attempt %d): %v",
			c.cfg.Topic, kafkautil.DeadLetterTopic(c.cfg.GroupID), trialResultStartRetryInterval, attempt, err)
		if !c.sleep(ctx, trialResultStartRetryInterval) {
			return
		}
	}
	// owner 遇再均衡与暂时失败不返回（原地重试、交还重投或转死信）；返回 error 只可能是 HOLD：
	// 不变量破坏、提交点越过保留期、保留期删掉了没处理的记录。此后不再取新，修复后重启进程。
	if err := c.bound.Run(ctx); err != nil {
		c.cfg.RelayAdmission.Hold()
		logx.Errorf("[GuildTrial] Trial result consumer HOLD: %v", err)
	}
}

// startLagProbe 起本消费组的 lag 探针(只读 broker 上本组的已提交位点与日志起止,每 30s 一轮,结果交给 counters.LagObserver),
// 返回它的退出信号;没装观察者(单测)就不起探针、返回已关闭的信号。探针跟 ctx 走,runBound 返回前等它退出(关停 join 不漏)。
func (c *TrialResultConsumer) startLagProbe(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	if c.counters.LagObserver == nil {
		close(done)
		return done
	}
	targets := []kafkautil.GroupLagTarget{{Group: c.cfg.GroupID, Topic: c.cfg.Topic, Partitions: c.cfg.Partitions}}
	safego.Go(trialResultLagProbePoint, func() {
		defer close(done)
		kafkautil.RunGroupLagProbe(ctx, c.cfg.Brokers, trialResultLagProbeInterval, trialResultLagProbePoint, targets, c.counters.LagObserver)
	})
	return done
}

// waitForTopic 确保 topic 存在且分区数与配置一致,失败就每 trialResultStartRetryInterval 重试。
// 返回 false = ctx 已结束(从未成功)。
func (c *TrialResultConsumer) waitForTopic(ctx context.Context) bool {
	for attempt := 1; ; attempt++ {
		err := c.ensureTopicWithin(ctx)
		if err == nil {
			if attempt > 1 {
				logx.Infof("[GuildTrial] Trial result topic %s ready (attempt %d)", c.cfg.Topic, attempt)
			}
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		// 这段时间里历练照常能开战,结果先落在 topic 与 SQL 终局里,消费者起来后从最早位点补上。
		logx.Errorf("[GuildTrial] Failed to ensure trial result topic %s(partitions=%d); result consumption not started, retrying after %v (attempt %d): %v",
			c.cfg.Topic, c.cfg.Partitions, trialResultStartRetryInterval, attempt, err)
		if !c.sleep(ctx, trialResultStartRetryInterval) {
			return false
		}
	}
}

// ensureTopicWithin 调一次 ensureTopics,但不让它拖住退出:管理连接不接受 ctx,连不上时要等到它自己的拨号超时。
// 所以放进单独的协程,本协程在"结果到达"与"ctx 结束"之间择先。被丢下的协程不会泄漏:通道带 1 格缓冲,
// 它最迟在套接字超时后返回(写法同 logic 的 lockedBattleID)。
func (c *TrialResultConsumer) ensureTopicWithin(ctx context.Context) error {
	done := make(chan error, 1)
	specs := []kafkautil.TopicSpec{c.cfg.TopicSpec()}
	safego.Go(trialResultEnsureTopicPoint, func() {
		// 先放一个兜底值:ensureTopics 若 panic,defer 仍把它送出去,等的一方不会永远等下去。
		err := errors.New("ensure topics panicked (see goroutine_panic log)")
		defer func() { done <- err }()
		err = c.ensureTopics(c.cfg.Brokers, specs)
	})
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// consume 是消费主循环:拉取 → 处理 → 提交,直到 ctx 结束或 reader 被关闭。
//
// 它是本进程里**唯一**取消息的地方,严格串行:process 不返回就不取下一条。reader 把本进程分到的全部分区汇成一路,
// 所以一条消息在 settle 里重调期间,别的分区的消息同样不被取走(文件头纪律 2 的影响面就来自这里)。
func (c *TrialResultConsumer) consume(ctx context.Context, reader trialReader) {
	for {
		finish := func() {}
		if c.cfg.RelayAdmission != nil {
			accepted, err := c.cfg.RelayAdmission.Enter()
			if err != nil {
				return
			}
			finish = accepted
		}
		msg, err := reader.FetchMessage(ctx)
		if err != nil {
			finish()
			// 只认自己的 ctx:它没结束而错误恰好是 context.Canceled 时(reader 内部的取消),按普通拉取失败退避重试,
			// 不能据此退出 —— 那会让消费者不出声地停掉。
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, io.EOF) {
				// reader 已被关闭(只可能是别处误关):继续拉只会空转,退出并留下一条 ERROR。
				logx.Error("[GuildTrial] Trial result reader closed; consumer loop exiting (this process no longer consumes trial results, restart required)")
				return
			}
			logx.Errorf("[GuildTrial] Failed to fetch trial result; retrying after %v: %v", trialResultFetchBackoff, err)
			if !c.sleep(ctx, trialResultFetchBackoff) {
				return
			}
			continue
		}
		processed := func() (ok bool) {
			defer finish()
			defer func() {
				if recovered := recover(); recovered != nil {
					if c.cfg.RelayAdmission != nil {
						c.cfg.RelayAdmission.Hold()
					}
					panic(recovered)
				}
				if !ok && c.cfg.RelayAdmission != nil {
					c.cfg.RelayAdmission.Hold()
				}
			}()
			return c.process(ctx, reader, msg)
		}()
		if !processed {
			return
		}
	}
}

// process 处理一条消息。返回 false = ctx 已结束,**这条消息没有提交**,调用方应退出。
func (c *TrialResultConsumer) process(ctx context.Context, reader trialReader, msg kafkago.Message) bool {
	if !c.processRecord(ctx, msg) {
		return false
	}
	c.commit(ctx, reader, msg)
	return true
}

func (c *TrialResultConsumer) processRecord(ctx context.Context, msg kafkago.Message) bool {
	// 这条消息的处理(结算、之后的帮会推送)与逐条日志接上 match 发结果时的 trace(docs/design/distributed-tracing.md §6.2);
	// 取消仍由消费者的 ctx 决定。
	ctx = kafkagotrace.ContextFrom(ctx, msg.Headers)
	ev, ok, err := c.trialResultOf(ctx, msg)
	if err != nil || !ok {
		// 旧路径(没有排空 owner、没有死信)对坏消息仍是跳过并提交;生产路径转死信,见 processRecordOnce。
		return true
	}
	return c.settle(ctx, msg, ev)
}

// trialResultOf 解码并过滤一条消息。err 非 nil = 解不出(已记日志与计数),用 %w 包着 kafkautil.ErrUnprocessable;
// ok=false 且 err 为 nil = 不是帮会历练,不用结算。ctx 只用来给逐条日志带上消息自己的 trace。
func (c *TrialResultConsumer) trialResultOf(ctx context.Context, msg kafkago.Message) (*kafkapb.BattleResultEvent, bool, error) {
	ev := &kafkapb.BattleResultEvent{}
	if err := proto.Unmarshal(msg.Value, ev); err != nil {
		// 坏消息重试不会变好。生产路径把它交给 owner 转死信(guild-trial-dlq,原件保全、提交越过),旧路径跳过并提交;
		// 都不再卡住分区。它若真是一局历练,match 权威库的 SQL 终局还在,巡检器会在结果超时后从那里取回来处理。
		logx.WithContext(ctx).Errorf("[GuildTrial] Failed to deserialize battle result; not retried partition=%d offset=%d key=%s: %v",
			msg.Partition, msg.Offset, string(msg.Key), err)
		countIfSet(c.counters.DecodeError)
		return nil, false, fmt.Errorf("%w: battle result partition=%d offset=%d cannot be decoded: %v", kafkautil.ErrUnprocessable, msg.Partition, msg.Offset, err)
	}
	if !isGuildTrialResult(ev) {
		return nil, false, nil
	}
	if key := string(msg.Key); key != "" && key != strconv.FormatUint(ev.GetBattleId(), 10) {
		// key 契约是 battle_id(同一局的重发落在同一分区、保持有序)。不一致只记日志,以 payload 里的 battle_id 为准。
		logx.WithContext(ctx).Errorf("[GuildTrial] Trial result key=%s differs from battle_id=%d partition=%d offset=%d",
			key, ev.GetBattleId(), msg.Partition, msg.Offset)
	}
	return ev, true, nil
}

// handleBound 是交给 BoundConsumerGroup 的回调:与 consume 路径共用 serial,handler 不会被并发调用。
func (c *TrialResultConsumer) handleBound(call context.Context, message kafkago.Message) error {
	c.serial.Lock()
	defer c.serial.Unlock()
	if err := call.Err(); err != nil {
		return err
	}
	return c.processRecordOnce(call, message)
}

// processRecordOnce 是 BoundConsumerGroup 路径的单次处理:解码 / 过滤同 processRecord,历练结果只调一次 handler。
// 返回 error = 这一次没结算成,什么都没提交:owner 按 1s 起翻倍、封顶 30s 的退避原地重调同一条(纪律 2 的重试挪到 owner,
// 退避期间不占 serial,别的分区照常结算),失败到 trialResultDeadLetterAttempts 次转死信;代次结束(再均衡)时 owner 把它
// 交还 Kafka,由新属主重投,幂等闸门兜住。解不出的消息返回包着 kafkautil.ErrUnprocessable 的错误:owner 不重试、直接转死信。
// 不在这里循环重试:那样一次再均衡要等到 HandlerTimeout(5 分钟)才放手,本副本会被踢出消费组再触发一轮再均衡。
func (c *TrialResultConsumer) processRecordOnce(ctx context.Context, msg kafkago.Message) error {
	ctx = kafkagotrace.ContextFrom(ctx, msg.Headers) // 同 processRecord:接上消息自己的 trace
	ev, ok, err := c.trialResultOf(ctx, msg)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if err := c.attempt(ctx, ev); err != nil {
		countIfSet(c.counters.HandlerRetry)
		logx.WithContext(ctx).Errorf("[GuildTrial] Trial result processing failed; offset not committed, the consumer owner retries the same record with backoff battle=%d guild=%d partition=%d offset=%d: %v",
			ev.GetBattleId(), ev.GetActivityContext().GetGuildId(), msg.Partition, msg.Offset, err)
		return err
	}
	return nil
}

// isGuildTrialResult 报告一条结果是否属于帮会同道历练或帮会全天帮战 V2。
func isGuildTrialResult(ev *kafkapb.BattleResultEvent) bool {
	if ev == nil {
		return false
	}
	k := ev.GetActivityContext().GetKind()
	if k == battlepb.EBattleActivityKind_BATTLE_ACTIVITY_KIND_GUILD_TRIAL ||
		k == battlepb.EBattleActivityKind_BATTLE_ACTIVITY_KIND_GUILD_WAR {
		return true
	}
	if ev.GetMatchMode() == uint32(matchpb.MatchMode_MATCH_MODE_JIANGHU_DUEL) {
		duel := ev.GetJianghuDuelContext()
		return duel != nil && duel.GetSideAGuildId() != 0 && duel.GetSideBGuildId() != 0 && duel.GetSideAGuildId() != duel.GetSideBGuildId()
	}
	return false
}

// settle 调 handler 直到它回 nil(纪律 2)。返回 false = ctx 已结束、handler 仍未成功,调用方不得提交。
// 重调发生在消费协程里:它不返回,本进程名下**全部分区**的历练结果都不再被取走(不只是 msg.Partition)。
func (c *TrialResultConsumer) settle(ctx context.Context, msg kafkago.Message, ev *kafkapb.BattleResultEvent) bool {
	backoff := trialResultRetryBackoffMin
	for attempt := 1; ; attempt++ {
		err := c.attempt(ctx, ev)
		if err == nil {
			if attempt > 1 {
				logx.WithContext(ctx).Infof("[GuildTrial] Trial result processed successfully on attempt %d battle=%d partition=%d offset=%d",
					attempt, ev.GetBattleId(), msg.Partition, msg.Offset)
			}
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		countIfSet(c.counters.HandlerRetry)
		logx.WithContext(ctx).Errorf("[GuildTrial] Trial result processing failed (attempt %d); offset not committed, retrying after %v; trial result consumption in this process (all assigned partitions) paused until this record succeeds battle=%d guild=%d partition=%d offset=%d: %v",
			attempt, backoff, ev.GetBattleId(), ev.GetActivityContext().GetGuildId(), msg.Partition, msg.Offset, err)
		if !c.sleep(ctx, backoff) {
			return false
		}
		backoff = min(backoff*2, trialResultRetryBackoffMax)
	}
}

// attempt 调一次 handler:带单次上限,并把 panic 折成暂时性错误(纪律 4)。
// panic 不记排空 HOLD:这一条没提交、结局确定,owner 退避重调,次数到上限转死信(生产路径);旧路径照常退避重调。
func (c *TrialResultConsumer) attempt(ctx context.Context, ev *kafkapb.BattleResultEvent) error {
	attemptCtx, cancel := context.WithTimeout(ctx, trialResultHandleTimeout)
	defer cancel()
	var err error
	if ok := safego.Run(trialResultHandlePoint, func() { err = c.handle(attemptCtx, ev) }); !ok {
		return errTrialHandlerPanicked
	}
	return err
}

// commit 同步提交一条消息的位点。失败只记日志:下一次提交会覆盖它;在那之前崩溃则重放到上次成功提交处,
// 由幂等闸门兜住。ctx 已结束时的失败不记(进程正在退出,重启后重放一条)。
func (c *TrialResultConsumer) commit(ctx context.Context, reader trialReader, msg kafkago.Message) {
	if err := reader.CommitMessages(ctx, msg); err != nil {
		if c.cfg.RelayAdmission != nil {
			c.cfg.RelayAdmission.Hold()
		}
		logx.Errorf("[GuildTrial] Failed to commit trial result offset partition=%d offset=%d: %v", msg.Partition, msg.Offset, err)
	}
}

// countIfSet 调一个可为 nil 的计数回调。
func countIfSet(fn func()) {
	if fn != nil {
		fn()
	}
}

// Owner 返回同一个实际 ConsumerGroup，供主程序装配停止、P8 与 P9；旧无 owner 构造返回 nil。
func (c *TrialResultConsumer) Owner() *kafkautil.BoundConsumerGroup { return c.bound }
