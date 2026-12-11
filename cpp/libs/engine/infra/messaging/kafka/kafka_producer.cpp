#include "kafka_producer.h"
#include "muduo/base/Logging.h"
#include "messaging/kafka/kafka_trace_header.h"
#include "thread_context/trace_context_tls.h"

#include <algorithm>
#include <cstdint>
#include <limits>
#include <memory>
#include <utility>

namespace {
// 重建前 purge 旧实例之后,等它把 purge 回执吐完的上限(毫秒)。
// 取 200 而不是更大的值:purge() 是阻塞式的,它返回时被清掉的消息已经全部变成待取的回执,flush 只需把
// 回调派发完(限流后每条是微秒级),200ms 绰绰有余;而这段等待发生在调用 send() 的线程上 —— 对 scene
// 就是 loop 线程,它停多久,该节点全部玩家的 tick / AOI / RPC 应答就停多久。到点还没派发完的回执不再等,
// 用 outq_len() 一次性计入 DeliveryFailed(见 rebuildAfterFatal),账不丢。
//
// **这个上限只管 flush 这一步,不是整次重建的停顿上界。** 重建发生在调用 send() 的线程上
// (游戏主循环 / EventLoop),另外两步都没有超时:
//   - purge() 要等每个 broker 线程应答(third_party/librdkafka/src/rdkafka.c 的 rd_kafka_purge,
//     RD_POLL_INFINITE);
//   - 销毁旧实例(rd_kafka_destroy)要 join 库的主线程与全部 broker 线程。
// broker 只是连不上(TCP 不通)时这两步都是毫秒级;唯一的长停顿是某个 broker 线程正卡在 DNS 解析
// (getaddrinfo)里,那时要等解析器自己超时(十几秒量级)。它需要「fatal」与「DNS 故障」同时出现,
// 概率很低,目前接受。刻意不加 PURGE_NON_BLOCKING:它只让 purge 这一步不等,随后的销毁仍要 join
// 同一个卡住的线程,最坏停顿不会变短,反而可能让在途消息来不及出失败回执、漏计 DeliveryFailed。
// 真要让停顿有界,得把旧实例交给后台线程去销毁(已核实 rd_kafka_destroy 不回调 dr_cb),
// 并处理进程退出时该线程仍在运行的情况 —— 需要能编译、能实测时再做。重建结束的日志行带分步耗时
// (purge / drain / destroy / create),整次超过 2 × kPurgeDrainTimeoutMs 时升为 ERROR,先拿它量出真实停顿。
constexpr uint32_t kPurgeDrainTimeoutMs = 200;
} // namespace

namespace {
std::shared_ptr<kafka_producer_policy::PublicationRegistry> ProcessPublicationRegistry() {
    static const auto registry = std::make_shared<kafka_producer_policy::PublicationRegistry>();
    return registry;
}
}

KafkaProducer::KafkaProducer()
    : publicationRegistry(ProcessPublicationRegistry()), publicationOwner(publicationRegistry->Register()) {}

void KafkaProducer::CloseProcessAdmission() { ProcessPublicationRegistry()->CloseAdmission(); }
kafka_producer_policy::PublicationRegistry::Snapshot KafkaProducer::ProcessPublicationFrontier() {
    return ProcessPublicationRegistry()->Read();
}

bool KafkaProducer::StopAndJoin(std::chrono::milliseconds timeout) {
    publicationClosed = true;
    publicationRegistry->CloseOwner(publicationOwner);
    if(publicationRegistry->OwnerCallbacksActive(publicationOwner)){publicationRegistry->MarkUnknown(publicationOwner);return false;}
    const bool confirmed = flush(timeout) && publicationsSettled();
    if (!confirmed) { publicationRegistry->MarkUnknown(publicationOwner); }
    // reset 必须在原线程；其内部线程真正 join 返回后才更新共享账本。
    producer.reset();
    conf.reset();
    publicationRegistry->HandleJoined(publicationOwner);
    return confirmed;
}

void KafkaProducer::setBrokers(const std::string& brokers) {
	if (producer) return; // already created
	pendingBrokers = brokers;
	LOG_INFO << "KafkaProducer: brokers stored for lazy init: " << brokers;
}

bool KafkaProducer::init(const std::string& brokers) {
	if (publicationClosed || !publicationRegistry->BeginSend(publicationOwner)) { return false; }
	struct InitFinished {
		std::shared_ptr<kafka_producer_policy::PublicationRegistry> registry;
		kafka_producer_policy::PublicationRegistry::OwnerPtr owner;
		~InitFinished() { registry->EndSend(owner); }
	} initFinished{publicationRegistry, publicationOwner};
	if (producer) return true; // idempotent

	if (!createProducer(brokers)) {
		return false;
	}

	pendingBrokers.clear();
	LOG_INFO << "KafkaProducer initialized for brokers: " << brokers;
	return true;
}

bool KafkaProducer::createProducer(const std::string& brokers) {
	std::string errstr;

	// 先在局部变量里把 conf / producer 都建好,全部成功才换进成员:
	// 重建路径上半途失败时,不能留下「conf 是新的、producer 是空的」这种半截状态。
	std::unique_ptr<RdKafka::Conf> conf(RdKafka::Conf::create(RdKafka::Conf::CONF_GLOBAL));
	if (!conf) {
		LOG_ERROR << "Kafka conf create failed";
		return false;
	}
	if (conf->set("bootstrap.servers", brokers, errstr) != RdKafka::Conf::CONF_OK) {
		LOG_ERROR << "Kafka conf error: " << errstr;
		return false;
	}

	if (conf->set("dr_cb", this, errstr) != RdKafka::Conf::CONF_OK) {
		LOG_ERROR << "Kafka producer: failed to set dr_cb: " << errstr;
		return false;
	}
	if (conf->set("enable.sparse.connections", "true", errstr) != RdKafka::Conf::CONF_OK) {
		LOG_ERROR << "Kafka producer: failed to set enable.sparse.connections: " << errstr;
	}
	// 不让 broker 替生产者建 topic:librdkafka 对生产者的缺省是 true(对消费者是 false)。topic 只由部署侧预建
	// (kafka-topic-init)或 Go 服务启动时的 EnsureTopics 按契约建,漏建的 topic 发送失败,不会被建成 broker 缺省的 1 分区。
	// broker 也已关掉自动建(docs/design/control-plane-topic-partitioning-20260908.md §10),这里与 Go 生产者口径一致。
	// 设置失败只报错不拒建实例,理由同下面的分区器;broker 那一侧仍然拦着。
	if (conf->set("allow.auto.create.topics", "false", errstr) != RdKafka::Conf::CONF_OK) {
		LOG_ERROR << "Kafka producer: failed to set allow.auto.create.topics=false: " << errstr;
	}
	// 幂等生产者:内部重试时同一分区内保序、不重复(隐含 acks=all、max.in.flight<=5、retries 不封顶,
	// 这三项由 librdkafka 自行调整,这里**不要**再显式设置——设了不相容的值会让 create 直接失败)。
	// all ACK 是结果日志提交点；配置失败不能冒充已耐久确认。
	if (conf->set("enable.idempotence", "true", errstr) != RdKafka::Conf::CONF_OK) {
		LOG_ERROR << "Kafka producer: required idempotent all-ack policy unavailable: " << errstr;
		return false;
	}
	// 审计快照是整档 protobuf,可能超过 librdkafka 缺省的 1MB,produce 当场回 MSG_SIZE_TOO_LARGE,快照就没了。
	// message.max.bytes 按压缩前判断,放到和消费端 MaxBytes(go/data_service/internal/kafka/consumer.go,16MiB)相同;
	// lz4 在批上压缩,broker 收到的压缩后批受 topic 的 max.message.bytes 约束(EnsureTopics 设置)。
	// 设置失败不阻止建实例,理由同下面的分区器,只是大快照会发不出去。
	if (conf->set("message.max.bytes", "16777216", errstr) != RdKafka::Conf::CONF_OK) {
		LOG_ERROR << "Kafka producer: failed to set message.max.bytes: " << errstr;
	}
	if (conf->set("compression.codec", "lz4", errstr) != RdKafka::Conf::CONF_OK) {
		LOG_ERROR << "Kafka producer: failed to set compression.codec=lz4: " << errstr;
	}
	// 显式钉住分区器:partition = CRC-32/IEEE(key) mod N(按 uint32 取模)。同一业务实体的 key 落同一分区,
	// 换分区器就破坏了 AGENTS §7.3 的有序性,所以不随 librdkafka 升级漂移。值与 vendored librdkafka 2.14.0 的默认值相同。
	//
	// 这是 topic 级属性,设在 CONF_GLOBAL 上时 librdkafka 会落到默认 topic conf(rd_kafka_conf_set 的
	// fallthru),对本实例所有 topic 生效:battle 命令显式传分区不受影响。
	// 设置失败不阻止建实例:拒绝建实例会让本节点所有 Kafka 发送全部失败,这里只大声报出来(默认值本身就是契约值)。
	if (conf->set("partitioner", "consistent_random", errstr) != RdKafka::Conf::CONF_OK) {
		LOG_ERROR << "Kafka producer: failed to pin partitioner=consistent_random: "
			<< errstr;
	}
	// message.timeout.ms 刻意保持 librdkafka 缺省 300000(本仓任何地方都没有覆盖它)。

	std::unique_ptr<RdKafka::Producer> producer(RdKafka::Producer::create(conf.get(), errstr));
	if (!producer) {
		LOG_ERROR << "Kafka producer create failed: " << errstr;
		return false;
	}

	this->conf = std::move(conf);
	this->producer = std::move(producer);
	this->brokers = brokers;
	publicationRegistry->HandleOpened(publicationOwner);
	return true;
}

bool KafkaProducer::ensureInitialized() {
	if (producer) return true;
	if (pendingBrokers.empty()) return false;
	return init(pendingBrokers);
}

KafkaProducer::~KafkaProducer() {
	// broker 不可用时不允许进程析构无限挂起;正常停机的
	// KafkaManager 也复用同一条有界 flush 路径。
	StopAndJoin(std::chrono::seconds(5));
	// 收尾:本线程再也不会有 send() 来驱动补报了。析构里的 flush() 本来就会打日志,这里再打一行是安全的。
	if (const std::uint64_t suppressed = failureLogThrottle.TakeSuppressed(); suppressed > 0) {
		logSuppressedSummary(suppressed);
	}
}

RdKafka::ErrorCode KafkaProducer::produceOnce(const std::string& topic, const std::string& message,
	const std::string& key, int32_t partition, const std::string& traceparent) {
	if (!producer) {
		return RdKafka::ERR__STATE;
	}

	// 有 trace 才建 headers(docs/design/distributed-tracing.md §5.4);没有时与改动前逐字节相同。
	std::unique_ptr<RdKafka::Headers> headers;
	if (!traceparent.empty()) {
		headers.reset(RdKafka::Headers::create());
		headers->add(std::string(kafka_trace::kTraceparentHeader), traceparent);
	}
	const RdKafka::ErrorCode resp = producer->produce(
		topic,
		partition,
		RdKafka::Producer::RK_MSG_COPY,
		const_cast<char*>(message.c_str()),
		message.size(),
		key.empty() ? nullptr : const_cast<char*>(key.c_str()),
		key.size(),
		0,
		headers.get(), nullptr);
	if (resp == RdKafka::ERR_NO_ERROR) {
		// produce 成功时 headers 归 librdkafka(随消息释放);失败时仍归调用方,由 unique_ptr 析构释放。
		(void)headers.release();
	}
	return resp;
}

RdKafka::ErrorCode KafkaProducer::send(const std::string& topic, const std::string& message,
	const std::string& key, int32_t partition) {
	using kafka_producer_policy::ProduceAction;
	if (publicationClosed || !publicationRegistry->BeginSend(publicationOwner)) { return RdKafka::ERR__STATE; }
	struct SendFinished {
		std::shared_ptr<kafka_producer_policy::PublicationRegistry> registry;
		kafka_producer_policy::PublicationRegistry::OwnerPtr owner;
		~SendFinished() { registry->EndSend(owner); }
	} sendFinished{publicationRegistry, publicationOwner};

	// 上一次 poll() 里的投递回执报告了 fatal:先把作废的实例换掉再发,别把这一条也搭进去。
	if (fatalPending) {
		rebuildAfterFatal("delivery report");
	}

	if (!ensureInitialized()) {
		kafka_producer_stats::IncProduceRejected();
		logFailure("[Kafka] Produce rejected (message NOT queued): producer unavailable"
			" (no brokers configured, or producer creation failed) topic=" + topic + " key=" + key);
		return RdKafka::ERR__STATE;
	}

	// trace 在调用方线程上取一次,同一次 send 里的重试带同一个值(docs/design/distributed-tracing.md §5.4)。
	// 阶段三(§10.3)起消息头带的是本次发送的 producer span 的上下文:当前 span 的子 span,消费端的 consumer span 以它为父。
	// 它覆盖这次 send(入 librdkafka 队列与重试),是 OTel 消息约定里的 send span,不等投递回执:本生产者的回执只在本线程
	// 下一次 send / flush 的 poll 里派发,等它会把两次发送之间的空闲算进 span(量的不是 broker 的确认耗时)。投递失败照旧
	// 记 ERROR 日志带 topic / key,并计入 DeliveryFailed。
	// 不在 trace 里的发送是空 span,消息头不带 trace,与改动前逐字节相同。
	tracing::PendingSpan span = tracing::PendingSpan::StartChildOf(
		tracing::Current(), tracing::SpanKind::kProducer, tracing::SpanSystem::kKafka, tracing::SpanName{topic});
	const std::string traceparent = kafka_trace::TraceparentOf(span.Context());
	RdKafka::ErrorCode resp = produceOnce(topic, message, key, partition, traceparent);
	switch (kafka_producer_policy::ClassifyProduceResult(resp)) {
	case ProduceAction::kAccepted:
		break;
	case ProduceAction::kRetryAfterPoll:
		// 队列满:非阻塞地取走已有结果的回执腾位置,再原样重试一次(见 kafka_producer_policy.h)。
		// 这次 poll 派发的是**别的**消息的回执:本条还没入队。
		producer->poll(0);
		resp = produceOnce(topic, message, key, partition, traceparent);
		break;
	case ProduceAction::kRebuildProducer:
		// 这个实例已经作废。重建成功就把当前这条在新实例上重试一次;
		// 处于重建冷却期或重建失败时 resp 保持 ERR__FATAL,由调用方按失败处理。
		if (rebuildAfterFatal("produce")) {
			resp = produceOnce(topic, message, key, partition, traceparent);
		}
		break;
	case ProduceAction::kReject:
	case ProduceAction::kCount:
		break;
	}

	if (resp != RdKafka::ERR_NO_ERROR) {
		span.SetError(RdKafka::err2str(resp));
	}
	span.End();
	if (resp != RdKafka::ERR_NO_ERROR) {
		kafka_producer_stats::IncProduceRejected();
		logFailure("[Kafka] Produce rejected (message NOT queued): topic=" + topic + " key=" + key
			+ " bytes=" + std::to_string(message.size()) + " err=" + RdKafka::err2str(resp));
	}
	else {
		publicationRegistry->Accepted(publicationOwner);
		// Producer ack per message — fires at steady-state Kafka write rate
		// (stress-1zone-45k saw 200+/s, which would burn ~17M INFO lines/day
		// on dev hosts). Keep the breadcrumb at DEBUG so it's available when
		// LogLevel is dropped but invisible at production WARN/INFO.
		LOG_DEBUG << "[Kafka] Message queued to topic " << topic;
	}

	poll(); // Ensure delivery callbacks are dispatched

	// 限流压掉的条数,在「窗口过期、之后不再失败」时靠这里补报:send() 是唯一的补报驱动点。放在 poll() 之后,
	// 让本次派发的回执先计完数。先用 PendingSuppressed() 预检,无失败时不必每条消息取一次时钟。
	if (failureLogThrottle.PendingSuppressed() > 0) {
		const std::uint64_t suppressed =
			failureLogThrottle.TakeExpiredSuppressed(std::chrono::steady_clock::now());
		if (suppressed > 0) {
			logSuppressedSummary(suppressed);
		}
	}

	return resp;
}

bool KafkaProducer::rebuildAfterFatal(const char* trigger) {
	if (!rebuildGate.TryAcquire(std::chrono::steady_clock::now())) {
		// 冷却期内不重建:fatal 的成因若还在,新实例会立刻再次 fatal,每次 send() 都销毁、
		// 重建一整套 librdkafka 线程只会雪上加霜。fatalPending_ 保持原值,冷却期过后再来。
		return false;
	}

	std::string reason = "unknown";
	if (producer) {
		std::string errstr;
		const RdKafka::ErrorCode code = producer->fatal_error(errstr);
		reason = RdKafka::err2str(code) + ": " + errstr;
	}
	kafka_producer_stats::IncFatalRebuilds();
	LOG_ERROR << "[Kafka] Producer instance entered a fatal state and is being rebuilt (trigger=" << trigger
		<< ", reason=" << reason << "). Messages still queued in the old instance are lost and will be"
		<< " reported as delivery failures.";

	// 分步计时:整次重建都停在调用 send() 的线程上(scene 即 loop 线程),下面四步里只有 drain 有上限。
	// 「要不要把旧实例交给后台线程销毁」取决于 destroy 这一步实测有多长 —— 那样做会引入进程退出时
	// 后台线程仍在 rd_kafka_destroy 里的新故障面(vendored librdkafka 链接 OpenSSL,后者在 atexit 里做全局
	// 清理),没有实测数据不值得换。数字打在重建结束的那一行日志里,fatal 专项实测时直接读。
	using RebuildClock = std::chrono::steady_clock;
	const auto elapsedMs = [](RebuildClock::time_point from, RebuildClock::time_point to) {
		return std::chrono::duration_cast<std::chrono::milliseconds>(to - from).count();
	};
	const auto rebuildStart = RebuildClock::now();
	long long purgeMs = 0;
	long long drainMs = 0;
	long long destroyMs = 0;

	const std::string brokers = this->brokers;
	if (producer) {
		// purge 让旧实例队列里的消息立刻以失败回执收场(计入 DeliveryFailed、带 key 记日志),
		// 而不是陪着析构一起等到超时;rebuilding_ 期间涌出来的失败回执不代表新的 fatal。
		rebuilding = true;
		const auto purgeStart = RebuildClock::now();
		if (pendingMessageCount() != 0) { publicationRegistry->MarkUnknown(publicationOwner); }
		producer->purge(RdKafka::Producer::PURGE_QUEUE | RdKafka::Producer::PURGE_INFLIGHT);
		const auto drainStart = RebuildClock::now();
		producer->flush(kPurgeDrainTimeoutMs);
		const auto drainEnd = RebuildClock::now();
		rebuilding = false;
		purgeMs = elapsedMs(purgeStart, drainStart);
		drainMs = elapsedMs(drainStart, drainEnd);
		// flush 到点仍未派发完的回执:这些消息同样丢了,只是没机会逐条经过 dr_cb。一次性补记,
		// 让 DeliveryFailed 仍然等于「确定没送到的条数」。
		if (const int abandoned = producer->outq_len(); abandoned > 0) {
			kafka_producer_stats::AddDeliveryFailed(static_cast<std::uint64_t>(abandoned));
			LOG_ERROR << "[Kafka] " << abandoned << " messages were still queued in the fatal producer instance when the "
				<< kPurgeDrainTimeoutMs << "ms drain budget ran out; counted as delivery failures without per-message logs.";
		}
		// purge 吐出来的失败回执绝大多数会被限流压掉;紧跟着重建日志把条数报出来,
		// 不要让「这次重建丢了多少条」等到十几秒后的下一次 send() 才出现。
		if (const std::uint64_t suppressed = failureLogThrottle.TakeSuppressed(); suppressed > 0) {
			logSuppressedSummary(suppressed);
		}
		const auto destroyStart = RebuildClock::now();
		producer.reset();
		destroyMs = elapsedMs(destroyStart, RebuildClock::now());
	}
	fatalPending = false;

	const auto createStart = RebuildClock::now();
	const bool created = createProducer(brokers);
	const auto rebuildEnd = RebuildClock::now();
	const long long createMs = elapsedMs(createStart, rebuildEnd);
	const long long stallMs = elapsedMs(rebuildStart, rebuildEnd);

	if (!created) {
		// 留给下一次 send() 经 ensureInitialized() 惰性重试。
		pendingBrokers = brokers;
		LOG_ERROR << "[Kafka] Producer rebuild failed; will retry lazily on the next send()"
			<< " (caller thread stalled " << stallMs << "ms: purge=" << purgeMs << " drain=" << drainMs
			<< " destroy=" << destroyMs << " create=" << createMs << ")";
		return false;
	}

	// 整次停顿超过 drain 预算的两倍,说明 purge / destroy 里有步骤卡住了(典型是 broker 线程卡在 DNS 解析),
	// 升到 ERROR 让它在日志台上能被搜到;正常情况是几十毫秒,留在 INFO。
	if (stallMs > 2LL * kPurgeDrainTimeoutMs) {
		LOG_ERROR << "[Kafka] Producer rebuilt after fatal error, but the caller thread stalled " << stallMs
			<< "ms (purge=" << purgeMs << " drain=" << drainMs << " destroy=" << destroyMs
			<< " create=" << createMs << "), brokers: " << brokers;
	}
	else {
		LOG_INFO << "[Kafka] Producer rebuilt after fatal error in " << stallMs << "ms (purge=" << purgeMs
			<< " drain=" << drainMs << " destroy=" << destroyMs << " create=" << createMs << "), brokers: " << brokers;
	}
	return true;
}

void KafkaProducer::logFailure(const std::string& line) {
	const auto decision = failureLogThrottle.OnFailure(std::chrono::steady_clock::now());
	if (decision.suppressedBeforeThis > 0) {
		logSuppressedSummary(decision.suppressedBeforeThis);
	}
	if (decision.logThisOne) {
		LOG_ERROR << line;
	}
}

void KafkaProducer::logSuppressedSummary(std::uint64_t suppressed) {
	const auto totals = kafka_producer_stats::Read();
	LOG_ERROR << "[Kafka] " << suppressed
		<< " producer failure log lines were suppressed by the log throttle; process totals:"
		<< " delivery_failed=" << totals.deliveryFailed
		<< " produce_rejected=" << totals.produceRejected
		<< " fatal_rebuilds=" << totals.fatalRebuilds;
}

void KafkaProducer::dr_cb(RdKafka::Message& message) {
    kafka_producer_policy::PublicationCallbackScope phase(publicationRegistry,publicationOwner);
	const RdKafka::ErrorCode err = message.err();
	publicationRegistry->Delivered(publicationOwner, err == RdKafka::ERR_NO_ERROR);
	if (err == RdKafka::ERR_NO_ERROR) {
		// Per-message delivery breadcrumb — same volume as send() success.
		// Demote to DEBUG; failures surface at ERROR below.
		LOG_DEBUG << "[Kafka] Delivered message to topic " << message.topic_name()
			<< " [" << message.partition() << "] at offset "
			<< message.offset();
		return;
	}

	// 回执失败可能是UNKNOWN；超时/purge不能证明broker没有接受，维护闭合必须继续HOLD。
	// 不在这里重发旧载荷,理由见 kafka_producer.h 顶部「投递语义」。
	kafka_producer_stats::IncDeliveryFailed();

	// 对未来版本的防御:librdkafka 2.14 不会给投递回执填 ERR__FATAL(fatal 时库自己 purge 队列,
	// 排队中的消息以 ERR__PURGE_QUEUE 收场),实际的识别点是 send() 里 produce() 的返回码。
	// 回执是在 poll() / flush() 的调用栈里回调的,此刻不能销毁实例:只置位,下一次 send() 处理。
	if (kafka_producer_policy::IsFatalDeliveryError(err) && !rebuilding) {
		fatalPending = true;
	}

	// key 要带上:对存档类消息它就是玩家 id,出了事要能知道是谁的存档没落库。
	const std::string* key = message.key();
	logFailure("[Kafka] Delivery failed (message lost): topic=" + message.topic_name()
		+ " partition=" + std::to_string(message.partition())
		+ " key=" + (key != nullptr ? *key : std::string())
		+ " bytes=" + std::to_string(message.len())
		+ " err=" + RdKafka::err2str(err) + " (" + message.errstr() + ")"
		+ (kafka_producer_policy::IsPurgeDeliveryError(err)
			? " [purged: the producer instance went fatal or is being rebuilt]" : ""));
}

void KafkaProducer::poll() {
	if (!producer) {
		return;
	}

	producer->poll(0); // 0 = non-blocking
	// 其他 producer 线程只在自己的 poll 点协作 join；主线程绝不代为调用线程局部句柄。
	if (publicationRegistry->Closed() && pendingMessageCount() == 0) { StopAndJoin(std::chrono::milliseconds(0)); }
}

bool KafkaProducer::flush(std::chrono::milliseconds timeout) {
	if (!producer) {
		return true;
	}

	const auto timeoutCount = std::clamp<std::int64_t>(
		static_cast<std::int64_t>(timeout.count()), 0, std::numeric_limits<int>::max());
	const RdKafka::ErrorCode error = producer->flush(static_cast<int>(timeoutCount));
	const std::size_t pending = pendingMessageCount();
	const bool complete = error == RdKafka::ERR_NO_ERROR && pending == 0 && publicationsSettled();

	// 零超时是停机 barrier 每 100ms 调用的非阻塞轮询;中间状态不刷屏,
	// 最终的有界 flush 再记录一次失败。
	if (!complete && timeoutCount > 0) {
		LOG_ERROR << "Kafka producer flush timed out or failed: timeout_ms=" << timeoutCount
			<< " pending=" << pending << " error=" << RdKafka::err2str(error);
	}
	return complete;
}

std::size_t KafkaProducer::pendingMessageCount() const {
	if (!producer) {
		return 0;
	}
	const int pending = producer->outq_len();
	return pending > 0 ? static_cast<std::size_t>(pending) : 0;
}
