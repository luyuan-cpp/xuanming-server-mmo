package kafkacmd

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	kafkago "github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/protocol"
	"github.com/segmentio/kafka-go/protocol/produce"
)

// commandPartitionVectors 是 testdata/command_partition_vectors.json 的结构。
// 语言中立:C++ 侧(cpp/tests/kafka_command_test)读同一份文件跑同一批用例,
// 两端算出不同的分区 = 命令发到没人 assign 的分区上、静默全丢,这是必须被
// 编译期之外的东西盯住的一致性。
type commandPartitionVectors struct {
	DefaultPartitions int32  `json:"default_partitions"`
	DefaultGeneration uint32 `json:"default_generation"`
	Cases             []struct {
		Name            string `json:"name"`
		Base            string `json:"base"`
		NodeID          uint64 `json:"node_id"`
		Partitions      int32  `json:"partitions"`
		Generation      uint32 `json:"generation"`
		ExpectPartition int    `json:"expect_partition"`
		ExpectTopic     string `json:"expect_topic"`
	} `json:"cases"`
}

func loadCommandPartitionVectors(t *testing.T) commandPartitionVectors {
	t.Helper()
	data, err := os.ReadFile("testdata/command_partition_vectors.json")
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	var v commandPartitionVectors
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("parse vectors: %v", err)
	}
	if len(v.Cases) == 0 {
		t.Fatal("vector file has no cases")
	}
	return v
}

// TestCommandPartitionVectors 是与 C++ 的对拍本体。
func TestCommandPartitionVectors(t *testing.T) {
	v := loadCommandPartitionVectors(t)

	// 向量文件里写死的默认值必须与代码常量一致,否则"两边都按向量过了"却和
	// 线上跑的默认契约不是一回事。
	if v.DefaultPartitions != DefaultCommandTopicPartitions {
		t.Fatalf("vector default_partitions=%d but code has %d",
			v.DefaultPartitions, DefaultCommandTopicPartitions)
	}
	if v.DefaultGeneration != DefaultCommandTopicGeneration {
		t.Fatalf("vector default_generation=%d but code has %d",
			v.DefaultGeneration, DefaultCommandTopicGeneration)
	}

	for _, c := range v.Cases {
		got := CommandPartitionForNode(c.NodeID, c.Partitions)
		if got != c.ExpectPartition {
			t.Errorf("%s: partition for node %d with P=%d = %d, want %d",
				c.Name, c.NodeID, c.Partitions, got, c.ExpectPartition)
		}
		topic := CommandTopicName(c.Base, c.Generation)
		if topic != c.ExpectTopic {
			t.Errorf("%s: topic for base %q generation %d = %q, want %q",
				c.Name, c.Base, c.Generation, topic, c.ExpectTopic)
		}
	}
}

func TestCommandTopicBaseName(t *testing.T) {
	if got := CommandTopicBaseName("gate"); got != GateCommandTopicBase {
		t.Errorf("CommandTopicBaseName(gate) = %q, want %q", got, GateCommandTopicBase)
	}
	if got := CommandTopicBaseName("scene"); got != SceneCommandTopicBase {
		t.Errorf("CommandTopicBaseName(scene) = %q, want %q", got, SceneCommandTopicBase)
	}
	// 空短名不许拼出一个只有后缀的名字。
	if got := CommandTopicBaseName(""); got != "" {
		t.Errorf("CommandTopicBaseName(\"\") = %q, want empty", got)
	}
	if got := CommandTopicName("", 1); got != "" {
		t.Errorf("CommandTopicName(\"\", 1) = %q, want empty", got)
	}
}

func TestIsCommandTopic(t *testing.T) {
	cases := map[string]bool{
		"gate-cmd_g1":       true,
		"scene-cmd_g1":      true,
		"gate-cmd_g12":      true,
		"gate-cmd":          false,
		"gate-cmd_g":        false,
		"gate-cmd_gx":       false,
		"gate-5":            false,
		"db_task_zone_1_g1": false,
		"":                  false,
	}
	for topic, want := range cases {
		if got := IsCommandTopic(topic); got != want {
			t.Errorf("IsCommandTopic(%q) = %v, want %v", topic, got, want)
		}
	}
}

// TestParseNodeIDFailClosed:拿不到数字节点号就必须报错,不能默默发到 0 号分区
// (0 号分区上坐着 node_id 是 256 的倍数的那些节点,命令会被它们读到再丢弃)。
func TestParseNodeIDFailClosed(t *testing.T) {
	if _, err := ParseNodeID("not-a-number"); err == nil {
		t.Error("ParseNodeID accepted a non-numeric id")
	}
	if _, err := ParseNodeID(""); err == nil {
		t.Error("ParseNodeID accepted an empty id")
	}
	if _, err := GateCommandMessage("abc", "k", []byte("v")); err == nil {
		t.Error("GateCommandMessage accepted a non-numeric gate id")
	}
	id, err := ParseNodeID(" 42 ")
	if err != nil || id != 42 {
		t.Errorf("ParseNodeID(\" 42 \") = %d, %v; want 42, nil", id, err)
	}
}

// TestParseCommandContract:环境变量不写取默认值;写了却不合法必须报错、点名是哪个变量,不回落到默认值
// (2026-12-11 之前是回落,见 docs/design/control-plane-topic-partitioning-20260908.md §10.2)。
func TestParseCommandContract(t *testing.T) {
	got, err := parseCommandContract("", "  ")
	if err != nil || got != (CommandTopicContract{Partitions: DefaultCommandTopicPartitions, Generation: DefaultCommandTopicGeneration}) {
		t.Fatalf("unset env = %+v, %v; want the defaults", got, err)
	}
	got, err = parseCommandContract(" 128 ", "7")
	if err != nil || got != (CommandTopicContract{Partitions: 128, Generation: 7}) {
		t.Fatalf("valid env = %+v, %v; want {128 7}", got, err)
	}
	for _, bad := range []struct{ partitions, generation, variable string }{
		{"0", "", EnvCommandTopicPartitions},
		{"-1", "", EnvCommandTopicPartitions},
		{"abc", "", EnvCommandTopicPartitions},
		{"2147483648", "", EnvCommandTopicPartitions},
		{"", "0", EnvCommandTopicGeneration},
		{"", "-1", EnvCommandTopicGeneration},
		{"", "g2", EnvCommandTopicGeneration},
		{"", "4294967296", EnvCommandTopicGeneration},
	} {
		got, err := parseCommandContract(bad.partitions, bad.generation)
		if err == nil {
			t.Errorf("parseCommandContract(%q, %q) = %+v, nil; want an error instead of a fallback", bad.partitions, bad.generation, got)
			continue
		}
		if !strings.Contains(err.Error(), bad.variable) {
			t.Errorf("parseCommandContract(%q, %q) error %q does not name %s", bad.partitions, bad.generation, err, bad.variable)
		}
	}
}

func TestGateCommandMessageAddressing(t *testing.T) {
	msg, err := GateCommandMessage("300", "7", []byte("payload"))
	if err != nil {
		t.Fatalf("GateCommandMessage: %v", err)
	}
	if msg.Topic != GateCommandTopic() {
		t.Errorf("topic = %q, want %q", msg.Topic, GateCommandTopic())
	}
	if want := CommandPartitionForNode(300, DefaultCommandTopicPartitions); msg.Partition != want {
		t.Errorf("partition = %d, want %d", msg.Partition, want)
	}
}

// stubBalancer 记录自己有没有被调用,用来证明命令 topic 没有走 fallback。
type stubBalancer struct{ called bool }

func (s *stubBalancer) Balance(msg kafkago.Message, partitions ...int) int {
	s.called = true
	return 0
}

// TestCommandPartitionBalancer:命令 topic 必须原样落在 Message.Partition 上,
// 其它 topic 交给 fallback。kafka-go 的 Writer 在写入路径上忽略 Message.Partition
// (只问 Balancer),这个 Balancer 就是把它接回来的那一环。
func TestCommandPartitionBalancer(t *testing.T) {
	all := make([]int, DefaultCommandTopicPartitions)
	for i := range all {
		all[i] = i
	}

	fallback := &stubBalancer{}
	b := &CommandPartitionBalancer{Fallback: fallback}

	cmd := kafkago.Message{Topic: GateCommandTopic(), Partition: 44, Key: []byte("k")}
	if got := b.Balance(cmd, all...); got != 44 {
		t.Errorf("command topic routed to partition %d, want 44", got)
	}
	if fallback.called {
		t.Error("command topic must not go through the fallback balancer")
	}

	other := kafkago.Message{Topic: "player_migrate", Partition: 44, Key: []byte("k")}
	if got := b.Balance(other, all...); got != 0 {
		t.Errorf("non-command topic partition = %d, want the fallback's 0", got)
	}
	if !fallback.called {
		t.Error("non-command topic must go through the fallback balancer")
	}

	// 契约不符(broker 只有 1 分区)时不降级:仍返回契约分区、不问 fallback。kafka-go 对元数据里没有的分区本地拒发
	// (下面的 TestKafkaGoRejectsProduceToPartitionMissingFromMetadata),WriteMessages 回错。
	// 回落到别的分区等于把命令写进没人读的地方,还向调用方报成功。
	fallback.called = false
	if got := b.Balance(cmd, 0); got != 44 {
		t.Errorf("out-of-contract partition = %d, want the contract partition 44 so that the write is rejected", got)
	}
	if fallback.called {
		t.Error("out-of-contract command must not fall back to a partition the target node does not read")
	}
}

// TestKafkaGoRejectsProduceToPartitionMissingFromMetadata 钉住 CommandPartitionBalancer 赖以 fail-closed 的库行为:
// kafka-go 的 produce 请求按集群元数据找分区 leader(transport.go 的 sendRequest 调 Broker),元数据里没有这个分区
// 就在本地回 protocol.ErrNoPartition,不发往 broker。升级 kafka-go 之后这条红了,说明「返回不存在的分区 = 写入失败」
// 不再成立,必须重新核对 Balance 的契约不符分支,不能只改这条测试。
func TestKafkaGoRejectsProduceToPartitionMissingFromMetadata(t *testing.T) {
	topic := CommandTopicName(GateCommandTopicBase, DefaultCommandTopicGeneration)
	// broker 上这个 topic 只有 1 个分区(比如 2026-12-11 关自动建之前被 auto-create 出来的)。
	cluster := protocol.Cluster{
		Brokers: map[int32]protocol.Broker{1: {ID: 1}},
		Topics: map[string]protocol.Topic{
			topic: {Name: topic, Partitions: map[int32]protocol.Partition{0: {ID: 0, Leader: 1}}},
		},
	}
	request := &produce.Request{Topics: []produce.RequestTopic{{
		Topic:      topic,
		Partitions: []produce.RequestPartition{{Partition: 44}},
	}}}
	if _, err := request.Broker(cluster); !errors.Is(err, protocol.ErrNoPartition) {
		t.Fatalf("produce to a partition missing from cluster metadata: err = %v, want protocol.ErrNoPartition", err)
	}
	request.Topics[0].Partitions[0].Partition = 0
	if _, err := request.Broker(cluster); err != nil {
		t.Fatalf("produce to an existing partition must be routed to its leader: %v", err)
	}
}

// autoTopicCreationEnabled 匹配 kafka-go(`AllowAutoTopicCreation: true`)与 sarama
// (`Metadata.AllowAutoTopicCreation = true`)两种写法。
var autoTopicCreationEnabled = regexp.MustCompile(`AllowAutoTopicCreation\s*[:=]\s*true`)

// saramaAutoTopicCreationDisabled 匹配 sarama 配置上显式关掉自动建的那一行。kafka-go 的 Writer 不写就是 false,
// sarama.NewConfig() 不写却是 true,所以 sarama 要求每份配置都显式关。
var saramaAutoTopicCreationDisabled = regexp.MustCompile(`\.Metadata\.AllowAutoTopicCreation\s*=\s*false`)

// TestNoGoKafkaClientAllowsAutoTopicCreation:go/ 下任何非测试代码都不许让 Kafka 客户端自动建 topic。
//
// 客户端一旦允许自动建,而 broker 也允许,缺失的 topic 就被建成 broker 缺省的 1 分区:按分区寻址的 topic(命令、观战、
// 世界频道)契约被永久破坏,其余 topic 也绕过了预建时声明的保留期与副本数。2026-12-11 起 broker 已关自动建
// (TestBrokersAndCppClientsDisableAutoTopicCreation),这一条是第二道:有人拿开着自动建的 broker 跑服务时客户端也不去建。
// topic 只由部署侧预建(kafka-topic-init)或服务启动时 kafkautil.EnsureTopics 按契约建。
// 2026-12-11 之前 scene_manager 与 match 的命令 Writer 开着它。确有需要时在这里加带理由的例外,不要删这条测试。
func TestNoGoKafkaClientAllowsAutoTopicCreation(t *testing.T) {
	goRoot := filepath.Join("..", "..")
	scanned := 0
	err := filepath.WalkDir(goRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if name := entry.Name(); name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		scanned++
		saramaConfigs, saramaConfigsDisabled := 0, 0
		for index, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if autoTopicCreationEnabled.MatchString(line) {
				t.Errorf("%s:%d enables Kafka auto topic creation; topics must be provisioned by kafka-topic-init or kafkautil.EnsureTopics", path, index+1)
			}
			saramaConfigs += strings.Count(line, "sarama.NewConfig()")
			if saramaAutoTopicCreationDisabled.MatchString(line) {
				saramaConfigsDisabled++
			}
		}
		if saramaConfigsDisabled < saramaConfigs {
			t.Errorf("%s builds %d sarama config(s) but sets Metadata.AllowAutoTopicCreation = false only %d time(s); sarama defaults it to true",
				path, saramaConfigs, saramaConfigsDisabled)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", goRoot, err)
	}
	// 目录结构变了、一个文件都没扫到时不能当成通过。
	if scanned < 100 {
		t.Fatalf("scanned only %d Go files under %s; the go/ tree was not found", scanned, goRoot)
	}
}

// TestBrokersAndCppClientsDisableAutoTopicCreation:三份 broker 定义与 C++ 客户端也不许自动建 topic(2026-12-11)。
//
// broker 这一项是根:客户端开关只管它自己发的元数据请求,kafka-go 消费组读分区时发的元数据请求写死了
// AllowAutoTopicCreation: true(kafka-go conn.go 的 ReadPartitions),librdkafka 的生产者缺省也是 true。
// 只要 broker 允许,总有客户端会把缺失的 topic 建成 1 分区。见 docs/design/control-plane-topic-partitioning-20260908.md §10。
func TestBrokersAndCppClientsDisableAutoTopicCreation(t *testing.T) {
	repoRoot := filepath.Join("..", "..", "..")
	checks := []struct {
		path    string
		pattern string
	}{
		{"deploy/docker-compose.yml", `(?m)^\s*-\s*KAFKA_AUTO_CREATE_TOPICS_ENABLE=false\s*$`},
		{"deploy/debug/compose.game.yml", `(?m)^\s*KAFKA_AUTO_CREATE_TOPICS_ENABLE:\s*"false"\s*$`},
		{"deploy/k8s/manifests/infra/kafka.yaml", `(?m)^\s*-\s*name:\s*KAFKA_AUTO_CREATE_TOPICS_ENABLE\s*\n\s*value:\s*"false"\s*$`},
		{"cpp/libs/engine/infra/messaging/kafka/kafka_consumer.cpp", `conf->set\("allow\.auto\.create\.topics",\s*"false"`},
		{"cpp/libs/engine/infra/messaging/kafka/kafka_producer.cpp", `conf->set\("allow\.auto\.create\.topics",\s*"false"`},
	}
	for _, check := range checks {
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(check.path)))
		if err != nil {
			t.Fatalf("read %s: %v", check.path, err)
		}
		// Windows 检出可能是 CRLF,先统一成 LF,上面的多行正则才对得上。
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		if !regexp.MustCompile(check.pattern).MatchString(text) {
			t.Errorf("%s must disable Kafka auto topic creation (pattern %q not found)", check.path, check.pattern)
		}
	}
}
