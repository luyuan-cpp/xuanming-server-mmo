package kafkautil

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/IBM/sarama"
	"github.com/zeromicro/go-zero/core/logx"
)

// TopicSpec describes a topic to ensure exists with specific retention.
type TopicSpec struct {
	Name        string
	Partitions  int32
	RetentionMs int64 // -1 = use broker default
	// RetentionBytes 是每分区的 topic 级 retention.bytes:0 = 不管理(沿用 broker 的 log.retention.bytes);
	// >0 = 建 topic 时带上,并在每次启动时增量 SET;<0 拒绝 —— Kafka 里 -1 表示不限,会让磁盘无界。
	// K8s 上由 k8s_deploy.ps1 按 Kafka 盘预算渲染(docs/design/db-task-delivery-and-retention.md §B)。
	RetentionBytes int64
	// MaxMessageBytes 是 topic 级 max.message.bytes(压缩后的批):0 = 不管理,沿用 broker 缺省(约 1MiB)。
	MaxMessageBytes int64
	ReplicaFactor   int16 // 0 = use the deployment contract (DefaultReplicationFactor)
	// 严格耐久消息必须显式指定至少三副本，并强制 minISR>=2、禁用非同步副本选主。
	// 启动只配置并核验，不自动重分配已有副本；旧服务默认不启用。
	RequireDurability bool
	// AllowPartitionGrowth 把分区数从「不可变契约」放宽为「只许加、可以原地加」(2026-11-06,缺口清单第 15 条):
	// broker 上分区少于 Partitions 时原地加到 Partitions;多于 Partitions 时接受(Kafka 不能减分区,多出来的
	// 照样被消费组分走);不建、也不核不可变分区标记。
	// **只给消费端不依赖分区内顺序的 topic 打开**(目前只有 data_service 的两个审计 topic:流水按 tx_id 主键
	// INSERT IGNORE、快照按 guid 唯一键去重,见 docs/design/audit-pipeline-horizontal-scale-20261106.md §2.A)。
	// 扩分区会改变 key 到分区的映射,db、login 这类靠按玩家有序的 topic 绝不能打开。
	AllowPartitionGrowth bool
}

const (
	// EnvTopicReplicationFactor 是**部署级**的 topic 副本数契约:broker 有几个、topic 存几份,
	// 是部署决定的事,不是某个服务的配置。K8s 上由 k8s_deploy.ps1 按 -KafkaBrokers 统一注入到每个
	// go-svc(单 broker = 1,≥3 个 broker = 3);本机 / docker-compose 是单 broker,不设,取默认 1。
	//
	// 为什么不让 broker 的 default.replication.factor 说了算(CreateTopics 传 -1):那需要 CreateTopics v4
	// (KIP-464),而本仓库钉的 sarama v1.43.1 最高只发 v3,-1 会被 broker 以 InvalidReplicationFactor 拒掉。
	EnvTopicReplicationFactor = "KAFKA_TOPIC_REPLICATION_FACTOR"

	defaultTopicReplicationFactor int16 = 1
)

var (
	topicReplicationOnce sync.Once
	topicReplication     int16
	topicReplicationErr  error
)

// DefaultReplicationFactor 读一次 EnvTopicReplicationFactor 并缓存。不写取 1;写了却不合法返回错误,不回落
// (2026-12-11 起,与 kafkacmd 的命令契约同一口径;之前回落到 1)。回落到 1 会在多 broker 集群上把新建的 topic 建成单副本:
// 集群看起来有冗余,实际是单点,而 ensureTopics 的副本数核对只拦「少于契约」,拦不住契约本身被猜小。
// 唯一的调用方 EnsureTopics 因此不建也不核,调用方按各自「EnsureTopics 失败」的路径处理(依赖它的消费者不启动、定时重试并打 ERROR)。
func DefaultReplicationFactor() (int16, error) {
	topicReplicationOnce.Do(func() {
		topicReplication, topicReplicationErr = parseReplicationFactor(os.Getenv(EnvTopicReplicationFactor))
		if topicReplicationErr == nil {
			logx.Infof("kafkautil: topic replication contract replication_factor=%d", topicReplication)
		}
	})
	return topicReplication, topicReplicationErr
}

func parseReplicationFactor(raw string) (int16, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultTopicReplicationFactor, nil
	}
	v, err := strconv.ParseInt(raw, 10, 16)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("kafkautil: invalid %s=%q, want a positive integer; refusing to create or verify topics with a guessed replication factor",
			EnvTopicReplicationFactor, raw)
	}
	return int16(v), nil
}

// 只暴露初始化需要的管理操作，测试不连接真实 Kafka。
type topicAdmin interface {
	ListTopics() (map[string]sarama.TopicDetail, error)
	CreateTopic(string, *sarama.TopicDetail, bool) error
	CreatePartitions(topic string, count int32, assignment [][]int32, validateOnly bool) error
	IncrementalAlterConfig(sarama.ConfigResourceType, string, map[string]sarama.IncrementalAlterConfigsEntry, bool) error
}

// EnsureTopics creates missing topics, verifies an immutable partition-count
// contract, and applies retention config. Existing topics are never expanded in
// place: changing the partition count remaps keyed messages and breaks the
// per-player ordering cursor used by db service. A planned expansion must use a
// new topic generation after the old topic and retry queues are fully drained.
// (2026-11-06)例外:TopicSpec.AllowPartitionGrowth 打开的 topic 只许加分区、可以原地加,见该字段注释。
func EnsureTopics(brokers []string, specs []TopicSpec) error {
	replica, err := DefaultReplicationFactor()
	if err != nil {
		return err
	}
	cfg := sarama.NewConfig()
	cfg.Version = sarama.V3_0_0_0
	// 按契约建 topic 的客户端自己不请求自动建:sarama 缺省是 true(2026-12-11 起 broker 也已关掉自动建)。
	cfg.Metadata.AllowAutoTopicCreation = false

	admin, err := sarama.NewClusterAdmin(brokers, cfg)
	if err != nil {
		return fmt.Errorf("kafka admin connect: %w", err)
	}
	defer admin.Close()

	return ensureTopics(admin, specs, replica, time.Now, time.Sleep)
}

// defaultReplica 是 spec 没有显式写 ReplicaFactor 时用的副本数(生产路径传 DefaultReplicationFactor())。
func ensureTopics(admin topicAdmin, specs []TopicSpec, defaultReplica int16, now func() time.Time, sleep func(time.Duration)) error {
	existing, err := admin.ListTopics()
	if err != nil {
		return fmt.Errorf("kafka list topics: %w", err)
	}

	for _, spec := range specs {
		if strings.TrimSpace(spec.Name) == "" {
			return fmt.Errorf("kafka topic name is empty")
		}
		if spec.Partitions <= 0 {
			return fmt.Errorf("kafka topic %s has invalid partition contract %d", spec.Name, spec.Partitions)
		}
		if spec.RetentionBytes < 0 {
			return fmt.Errorf("kafka topic %s has invalid retention.bytes %d (0 = unmanaged, > 0 = bytes per partition)",
				spec.Name, spec.RetentionBytes)
		}
		if spec.RequireDurability && spec.ReplicaFactor < 3 {
			return fmt.Errorf("kafka topic %s durability requires an explicit ReplicaFactor >= 3, got %d", spec.Name, spec.ReplicaFactor)
		}
		replica := spec.ReplicaFactor
		if replica <= 0 {
			replica = defaultReplica
		}
		if replica <= 0 {
			replica = defaultTopicReplicationFactor
		}

		retentionStr := fmt.Sprintf("%d", spec.RetentionMs)
		retentionBytesStr := fmt.Sprintf("%d", spec.RetentionBytes)
		maxMessageBytesStr := fmt.Sprintf("%d", spec.MaxMessageBytes)
		minimumISR, uncleanElection := "2", "false"

		if _, exists := existing[spec.Name]; !exists {
			topicDetail := &sarama.TopicDetail{
				NumPartitions:     spec.Partitions,
				ReplicationFactor: replica,
			}
			createEntries := map[string]*string{}
			if spec.RetentionMs > 0 {
				createEntries["retention.ms"] = &retentionStr
			}
			if spec.RetentionBytes > 0 {
				createEntries["retention.bytes"] = &retentionBytesStr
			}
			if spec.MaxMessageBytes > 0 {
				createEntries["max.message.bytes"] = &maxMessageBytesStr
			}
			if spec.RequireDurability {
				createEntries["min.insync.replicas"] = &minimumISR
				createEntries["unclean.leader.election.enable"] = &uncleanElection
			}
			if len(createEntries) > 0 {
				topicDetail.ConfigEntries = createEntries
			}
			if err := admin.CreateTopic(spec.Name, topicDetail, false); err != nil && !errors.Is(err, sarama.ErrTopicAlreadyExists) {
				return fmt.Errorf("kafka create topic %s: %w", spec.Name, err)
			}
			logx.Infof("kafka topic create requested: %s (partitions=%d, replication=%d, retention=%dms)",
				spec.Name, spec.Partitions, replica, spec.RetentionMs)

			// 创建成功不代表每个 broker 已看到新 topic。login/db 并发启动时
			// AlreadyExists 也需等 metadata 可见，再沿用下面的分区和 marker 校验。
			existing, err = waitForCreatedTopicMetadata(admin, spec.Name, now, sleep)
			if err != nil {
				return err
			}
		}

		detail, exists := existing[spec.Name]
		if !exists {
			return fmt.Errorf("kafka topic %s is still absent after create", spec.Name)
		}
		if spec.AllowPartitionGrowth {
			if err := growPartitions(admin, spec, detail.NumPartitions); err != nil {
				return err
			}
		} else if detail.NumPartitions != spec.Partitions {
			return fmt.Errorf("kafka topic %s partition contract mismatch: broker=%d config=%d; in-place expansion is forbidden, drain the old topic/retry queues and switch both login+db to a new TopicGeneration",
				spec.Name, detail.NumPartitions, spec.Partitions)
		}
		// 副本数不够 = 这个 topic 仍然是单点:唯一持有它的 broker 一倒,消息就写不进、读不出,
		// 而集群看起来是"多 broker、有冗余"的。不在启动期拦下,就会一直带着假冗余跑到出事那天。
		// 副本数**多于**契约不算错(运维手工加过副本)。ReplicationFactor==0 表示元数据里没带副本信息,不猜。
		// 修法:topic 是空的就删掉重建;有数据就用 kafka-reassign-partitions.sh 补副本。副本数可以原地改
		// (与分区数不同,它不参与寻址),所以这里不要求换 TopicGeneration。
		if detail.ReplicationFactor > 0 && detail.ReplicationFactor < replica {
			return fmt.Errorf("kafka topic %s replication contract mismatch: broker=%d config=%d (%s); the topic has fewer replicas than the deployment requires, raise it with kafka-reassign-partitions.sh or recreate the empty topic",
				spec.Name, detail.ReplicationFactor, replica, EnvTopicReplicationFactor)
		}
		if spec.RequireDurability {
			if err := validateDurableReplicas(spec.Name, detail, replica); err != nil {
				return err
			}
			// 不降低运维已经明确设定的更高最小同步副本数。
			if configured := detail.ConfigEntries["min.insync.replicas"]; configured != nil {
				if value, err := strconv.ParseInt(*configured, 10, 32); err == nil && value > 2 {
					minimumISR = strconv.FormatInt(value, 10)
				}
			}
		}

		markerPrefix, expectedMarker := partitionContractMarker(spec.Name, spec.Partitions)
		markerExists := spec.AllowPartitionGrowth // 只许加的 topic 没有不可变分区标记,整段跳过
		for topicName := range existing {
			if spec.AllowPartitionGrowth || !strings.HasPrefix(topicName, markerPrefix) {
				continue
			}
			if topicName != expectedMarker {
				return fmt.Errorf("kafka topic %s immutable partition marker conflicts: found=%s expected=%s; use a new TopicGeneration",
					spec.Name, topicName, expectedMarker)
			}
			markerExists = true
		}
		if !markerExists {
			cleanupPolicy := "compact"
			markerDetail := &sarama.TopicDetail{
				NumPartitions:     1,
				ReplicationFactor: replica,
				ConfigEntries: map[string]*string{
					"cleanup.policy": &cleanupPolicy,
				},
			}
			if err := admin.CreateTopic(expectedMarker, markerDetail, false); err != nil && !errors.Is(err, sarama.ErrTopicAlreadyExists) {
				return fmt.Errorf("create immutable partition marker %s: %w", expectedMarker, err)
			}
			logx.Infof("kafka immutable partition marker ensured: topic=%s partitions=%d marker=%s",
				spec.Name, spec.Partitions, expectedMarker)
		}

		// 必须用增量接口:sarama 的 AlterConfig 走的是 Kafka 遗留 AlterConfigs
		// 协议,语义是**全量替换**该 topic 的动态配置 —— 只提交 retention.ms
		// 会把运维在 broker 上手工设过的其它覆盖项(cleanup.policy、
		// max.message.bytes 等)全部抹回默认值,而且每次服务启动都抹一遍。
		// IncrementalAlterConfigs(KIP-339,broker ≥2.3;上面 cfg.Version
		// 已声明 3.0)按条目 SET,只动列出的键。两个保留项合进一次调用,不管理的项不出现在条目里。
		entries := map[string]sarama.IncrementalAlterConfigsEntry{}
		if spec.RetentionMs > 0 {
			entries["retention.ms"] = sarama.IncrementalAlterConfigsEntry{
				Operation: sarama.IncrementalAlterConfigsOperationSet,
				Value:     &retentionStr,
			}
		}
		if spec.RetentionBytes > 0 {
			entries["retention.bytes"] = sarama.IncrementalAlterConfigsEntry{
				Operation: sarama.IncrementalAlterConfigsOperationSet,
				Value:     &retentionBytesStr,
			}
		}
		if spec.MaxMessageBytes > 0 {
			entries["max.message.bytes"] = sarama.IncrementalAlterConfigsEntry{
				Operation: sarama.IncrementalAlterConfigsOperationSet,
				Value:     &maxMessageBytesStr,
			}
		}
		if spec.RequireDurability {
			entries["min.insync.replicas"] = sarama.IncrementalAlterConfigsEntry{
				Operation: sarama.IncrementalAlterConfigsOperationSet, Value: &minimumISR,
			}
			entries["unclean.leader.election.enable"] = sarama.IncrementalAlterConfigsEntry{
				Operation: sarama.IncrementalAlterConfigsOperationSet, Value: &uncleanElection,
			}
		}
		if len(entries) > 0 {
			if err := admin.IncrementalAlterConfig(sarama.TopicResource, spec.Name, entries, false); err != nil {
				return fmt.Errorf("kafka alter topic %s managed configuration: %w", spec.Name, err)
			}
			logx.Infof("kafka topic %s retention updated: retention.ms=%d retention.bytes=%d",
				spec.Name, spec.RetentionMs, spec.RetentionBytes)
		}
	}

	return nil
}

// growPartitions 给 AllowPartitionGrowth 的 topic 把分区数补到配置值(2026-11-06)。current 是 broker 上的现值。
//   - 已不少于配置:什么都不做。多于配置时照收(Kafka 不能减分区,多出来的分区照样被消费组分走,不丢消息),
//     但记一行 Error:按配置值算的东西(lag 探针逐分区取位点、K8s 的 Kafka 盘预算)会漏掉多出来的那些分区,
//     要把配置调成 broker 上的实际值。
//   - 少于配置:原地 CreatePartitions 加到配置值。
//
// 多个副本同时启动会各自去加,后到的那个被 Kafka 以 INVALID_PARTITIONS(分区数不大于当前值)拒绝;所以加失败之后
// 重读一次元数据,已经不少于配置就当成功,仍少于配置才回错误(调用方 EnsureTopics 的错误由 data_service 稍后重试)。
func growPartitions(admin topicAdmin, spec TopicSpec, current int32) error {
	if current >= spec.Partitions {
		if current > spec.Partitions {
			logx.Errorf("kafka topic %s has %d partitions, more than the configured %d; consuming all of them (partitions only grow), "+
				"but anything sized by the configured value (per-partition lag probe, Kafka disk budget) misses the extra ones: set the configured partition count to %d",
				spec.Name, current, spec.Partitions, current)
		}
		return nil
	}
	if err := admin.CreatePartitions(spec.Name, spec.Partitions, nil, false); err != nil {
		topics, listErr := admin.ListTopics()
		if listErr != nil {
			return fmt.Errorf("kafka grow topic %s partitions %d -> %d: %w (re-reading metadata also failed: %v)",
				spec.Name, current, spec.Partitions, err, listErr)
		}
		if detail, ok := topics[spec.Name]; !ok || detail.NumPartitions < spec.Partitions {
			return fmt.Errorf("kafka grow topic %s partitions %d -> %d: %w", spec.Name, current, spec.Partitions, err)
		}
		logx.Infof("kafka topic %s already has >= %d partitions (grown by another instance)", spec.Name, spec.Partitions)
		return nil
	}
	logx.Infof("kafka topic %s partitions grown in place: %d -> %d", spec.Name, current, spec.Partitions)
	return nil
}

// Sarama 的 ReplicationFactor 只来自第一个分区，严格路径必须逐分区核对真实分配。
// 元数据缺失不能当作已达标；启动期间不发任何副本重分配操作。
func validateDurableReplicas(topic string, detail sarama.TopicDetail, required int16) error {
	if detail.ReplicationFactor < required || len(detail.ReplicaAssignment) != int(detail.NumPartitions) {
		return fmt.Errorf("kafka topic %s durability replica metadata is unknown, incomplete or below %d", topic, required)
	}
	for partition := int32(0); partition < detail.NumPartitions; partition++ {
		replicas := detail.ReplicaAssignment[partition]
		brokers := make(map[int32]struct{}, len(replicas))
		for _, broker := range replicas {
			if broker < 0 {
				return fmt.Errorf("kafka topic %s durability partition %d has invalid broker metadata", topic, partition)
			}
			brokers[broker] = struct{}{}
		}
		if len(brokers) != len(replicas) || len(brokers) < int(required) {
			return fmt.Errorf("kafka topic %s durability partition %d needs at least %d distinct replicas, got %v; reassign replicas administratively before startup",
				topic, partition, required, replicas)
		}
	}
	return nil
}

const (
	topicMetadataVisibilityTimeout = 10 * time.Second
	topicMetadataPollInterval      = 100 * time.Millisecond
)

// 只重试已请求创建却暂不可见的 metadata；查询错误直接返回，不能掩盖权限或网络故障。
// 截止使用单调时间并计入查询耗时。Sarama 的 ListTopics 不接受 context，单次在途
// 查询仍受其 socket 超时约束；这里不另开无法取消的 goroutine，也不在截止后继续操作。
func waitForCreatedTopicMetadata(admin topicAdmin, topic string, now func() time.Time, sleep func(time.Duration)) (map[string]sarama.TopicDetail, error) {
	deadline := now().Add(topicMetadataVisibilityTimeout)
	for now().Before(deadline) {
		topics, err := admin.ListTopics()
		if err != nil {
			return nil, fmt.Errorf("kafka refresh topics after creating %s: %w", topic, err)
		}
		remaining := deadline.Sub(now())
		if remaining <= 0 {
			break
		}
		if _, exists := topics[topic]; exists {
			return topics, nil
		}
		delay := topicMetadataPollInterval
		if delay > remaining {
			delay = remaining
		}
		sleep(delay)
	}
	return nil, fmt.Errorf("kafka topic %s metadata still absent or query unfinished within %s after create: %w", topic, topicMetadataVisibilityTimeout, context.DeadlineExceeded)
}

func partitionContractMarker(topic string, partitions int32) (prefix, name string) {
	sum := sha256.Sum256([]byte(topic))
	prefix = fmt.Sprintf("__mmorpg_partition_contract_%x_p", sum)
	return prefix, fmt.Sprintf("%s%d", prefix, partitions)
}
