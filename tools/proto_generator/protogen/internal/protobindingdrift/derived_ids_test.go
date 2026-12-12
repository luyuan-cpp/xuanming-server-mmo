package protobindingdrift

// 生成器从描述符推导出来的号与表，绑定比对（protobindingdrift_test.go）管不到：
//   - proto/message_id.txt：RPC 方法（服务名 + 方法名）→ 消息号；proto/event_id.txt：事件消息 → 事件号。
//   - 各处消费它们的常量：Go 的 message_id.go / event_id.go，C++ 的 service_metadata 头文件。
//   - 客户端 RPC 路由服的路由表 route_table.go。
//
// 生成器先写 Go / C++ 绑定、后定号；定号的自检不过就中止（例如一次删掉 5 个以上 RPC 方法）。这时绑定已经是新的，
// 号文件和它后面的产物还是旧的，绑定比对照样通过：新方法在客户端、机器人和网关那里没有号，或路由服拒绝转发，
// 以前只有冒烟碰得到。这里只比对名字与号，不重算发号（空洞、墓碑规则由 internal/generator/cpp 的单测守着）。

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/descriptorpb"
)

const (
	messageIDFile  = "proto/message_id.txt"
	eventIDFile    = "proto/event_id.txt"
	routeTableFile = "go/client_rpc_router/generated/pb/game/route_table.go"

	// reservedIDPrefix 标出墓碑行 `N=reserved:<原名>`：方法或事件已从 proto 删掉，号永久保留、不再发。
	reservedIDPrefix = "reserved:"
)

// eventProtoDirs 是事件 proto 的目录与取哪些文件（etc/proto_gen.yaml 的 logic_event、contracts_kafka；生成器
// ReadAllProtoEvents：逻辑事件取全部，Kafka 契约只取 *_event.proto）。每个顶层消息是一个事件。
var eventProtoDirs = []struct{ dir, suffix string }{
	{"proto/common/event", ".proto"},
	{"proto/contracts/kafka", "_event.proto"},
}

var (
	goIDConstant  = regexp.MustCompile(`(?m)^const (\w+)(MessageId|EventId) = (\d+)$`)
	cppIDConstant = regexp.MustCompile(`(?m)^constexpr uint32_t (\w+)(MessageId|EventId) = (\d+);`)
	routeEntry    = regexp.MustCompile(`(?m)^\t(\w+)MessageId:\s+\{FullMethod: "([^"]+)",.*ClientProtocol: (true|false),`)
)

// route 是路由表的一条：gRPC 全限定方法，与所属 service 是不是客户端协议。
type route struct {
	fullMethod     string
	clientProtocol bool
}

func TestIDFilesAndRouteTableMatchProtoSources(t *testing.T) {
	sources := compileProtoSources(t)

	t.Run("message_id.txt", func(t *testing.T) {
		methods := make(map[string]bool)
		for _, file := range sources {
			for _, service := range file.GetService() {
				for _, method := range service.GetMethod() {
					key := rpcKey(service, method)
					if methods[key] {
						t.Errorf("two RPC methods share the message ID key %q (service name + method name); rename one of them", key)
					}
					methods[key] = true
				}
			}
		}
		checkNames(t, messageIDFile, methods)
	})

	t.Run("event_id.txt", func(t *testing.T) {
		events := make(map[string]bool)
		for _, source := range eventProtoDirs {
			matched := 0
			for name, file := range sources {
				if path.Dir(name) != source.dir || !strings.HasSuffix(name, source.suffix) {
					continue
				}
				matched++
				for _, message := range file.GetMessageType() {
					events[eventIDName(file.GetPackage(), message.GetName())] = true
				}
			}
			if matched == 0 {
				t.Errorf("no event proto matches %s/*%s; keep eventProtoDirs in step with etc/proto_gen.yaml", source.dir, source.suffix)
			}
		}
		checkNames(t, eventIDFile, events)
	})

	t.Run("route_table.go", func(t *testing.T) {
		option := serviceOptionNumber(t, sources, "OptionIsClientProtocolService")
		routes := make(map[string]route)
		var required []string
		for _, file := range sources {
			for _, service := range file.GetService() {
				serviceName := service.GetName()
				if file.GetPackage() != "" {
					serviceName = file.GetPackage() + "." + serviceName
				}
				client := boolServiceOption(service.GetOptions(), option)
				for _, method := range service.GetMethod() {
					key := rpcKey(service, method)
					routes[key] = route{"/" + serviceName + "/" + method.GetName(), client}
					// cc_generic_services 的 Scene 消息走 gate→scene 的 muduo TCP，到不了路由服。
					if client && !file.GetOptions().GetCcGenericServices() {
						required = append(required, key)
					}
				}
			}
		}
		if len(required) == 0 {
			t.Fatal("no client protocol gRPC method found in proto/: the service option lookup is broken")
		}

		table := make(map[string]route)
		for _, match := range routeEntry.FindAllSubmatch(readRepoFile(t, routeTableFile), -1) {
			table[string(match[1])] = route{string(match[2]), string(match[3]) == "true"}
		}
		var missing, stale []string
		for _, key := range required {
			if _, ok := table[key]; !ok {
				missing = append(missing, key)
			}
		}
		for key, entry := range table {
			if routes[key] != entry {
				stale = append(stale, fmt.Sprintf("%s (%s)", key, entry.fullMethod))
			}
		}
		reportNames(t, routeTableFile, "client protocol methods without a route", missing)
		reportNames(t, routeTableFile, "routes that do not match any method in proto/", stale)
	})
}

func TestIDConstantsMatchIDFiles(t *testing.T) {
	messageIDs, eventIDs := readIDFile(t, messageIDFile), readIDFile(t, eventIDFile)
	for _, pattern := range []string{"go/*/generated/pb/game/message_id.go", "robot/generated/pb/game/message_id.go"} {
		for _, file := range repoGlob(t, pattern) {
			checkIDs(t, file, messageIDs, idConstants(t, file, goIDConstant, "MessageId"))
		}
	}
	for _, file := range repoGlob(t, "go/*/generated/pb/game/event_id.go") {
		checkIDs(t, file, eventIDs, idConstants(t, file, goIDConstant, "EventId"))
	}

	// C++ 每个服务一份头文件，合起来才是全部的号；已删服务留下的旧头文件会作为「号文件里没有的名字」报出来。
	cppMessageIDs, cppEventIDs := make(map[string]uint64), make(map[string]uint64)
	for _, file := range repoGlob(t, "cpp/generated/rpc/service_metadata/*.h") {
		maps.Copy(cppMessageIDs, idConstants(t, file, cppIDConstant, "MessageId"))
		maps.Copy(cppEventIDs, idConstants(t, file, cppIDConstant, "EventId"))
	}
	checkIDs(t, "cpp/generated/rpc/service_metadata", messageIDs, cppMessageIDs)
	checkIDs(t, "cpp/generated/rpc/service_metadata", eventIDs, cppEventIDs)
}

// rpcKey 是消息号的键：服务名 + 方法名（生成器 MethodInfo.KeyName）。
func rpcKey(service *descriptorpb.ServiceDescriptorProto, method *descriptorpb.MethodDescriptorProto) string {
	return service.GetName() + method.GetName()
}

// eventIDName 是事件号的名字：包名各段首字母大写，再接消息名（生成器 buildEventIdName）。
func eventIDName(pkg, message string) string {
	var name strings.Builder
	for _, part := range strings.Split(pkg, ".") {
		if part != "" {
			name.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return name.String() + message
}

// readIDFile 读号文件的活号（名字 → 号），跳过墓碑。行的形状不对、重号、重名都直接判失败：
// 生成器同样拒绝这样的文件，合并冲突留下的标记行也在这里报出来。
func readIDFile(t *testing.T, file string) map[string]uint64 {
	t.Helper()
	ids := make(map[string]uint64)
	owners := make(map[uint64]string)
	for i, line := range strings.Split(string(readRepoFile(t, file)), "\n") {
		if line == "" {
			continue
		}
		number, name, _ := strings.Cut(line, "=")
		id, err := strconv.ParseUint(number, 10, 32)
		if err != nil || name == "" {
			t.Fatalf("%s line %d is malformed: %q", file, i+1, line)
		}
		if owner, ok := owners[id]; ok {
			t.Fatalf("%s line %d reuses ID %d of %s", file, i+1, id, owner)
		}
		owners[id] = name
		if strings.HasPrefix(name, reservedIDPrefix) {
			continue
		}
		if _, ok := ids[name]; ok {
			t.Fatalf("%s line %d repeats %s", file, i+1, name)
		}
		ids[name] = id
	}
	return ids
}

// checkNames 比对号文件的活号与 proto 推出来的名字，不看号。
func checkNames(t *testing.T, idFile string, want map[string]bool) {
	t.Helper()
	active := readIDFile(t, idFile)
	var missing, stale []string
	for name := range want {
		if _, ok := active[name]; !ok {
			missing = append(missing, name)
		}
	}
	for name := range active {
		if !want[name] {
			stale = append(stale, name)
		}
	}
	reportNames(t, idFile, "names in proto/ without an ID", missing)
	reportNames(t, idFile, "IDs for names no longer in proto/", stale)
}

// checkIDs 比对生成物里的号与号文件，名字与号都要相同。
func checkIDs(t *testing.T, file string, want, got map[string]uint64) {
	t.Helper()
	var missing, extra, renumbered []string
	for name, id := range want {
		if other, ok := got[name]; !ok {
			missing = append(missing, name)
		} else if other != id {
			renumbered = append(renumbered, fmt.Sprintf("%s=%d (ID file: %d)", name, other, id))
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			extra = append(extra, name)
		}
	}
	reportNames(t, file, "IDs missing from this output", missing)
	reportNames(t, file, "names not in the ID file", extra)
	reportNames(t, file, "IDs that differ from the ID file", renumbered)
}

func reportNames(t *testing.T, file, problem string, names []string) {
	t.Helper()
	if len(names) == 0 {
		return
	}
	slices.Sort(names)
	t.Errorf("%s: %s (%d): %s; %s", file, problem, len(names), strings.Join(names, ", "), regenerateProtocol)
}

// idConstants 取一份生成物里以 suffix 结尾的号常量，去掉后缀后按名字索引。
func idConstants(t *testing.T, file string, pattern *regexp.Regexp, suffix string) map[string]uint64 {
	t.Helper()
	ids := make(map[string]uint64)
	for _, match := range pattern.FindAllSubmatch(readRepoFile(t, file), -1) {
		if string(match[2]) != suffix {
			continue
		}
		id, err := strconv.ParseUint(string(match[3]), 10, 32)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		ids[string(match[1])] = id
	}
	return ids
}

// serviceOptionNumber 在编出来的描述符里找一个 service 选项的扩展号（声明在 proto/db/proto_option.proto）。
func serviceOptionNumber(t *testing.T, sources map[string]*descriptorpb.FileDescriptorProto, name string) protowire.Number {
	t.Helper()
	for _, file := range sources {
		for _, extension := range file.GetExtension() {
			if extension.GetName() == name && extension.GetExtendee() == ".google.protobuf.ServiceOptions" {
				return protowire.Number(extension.GetNumber())
			}
		}
	}
	t.Fatalf("service option %s is not declared under proto/", name)
	return 0
}

// boolServiceOption 读一个 bool 扩展选项。本包不引入选项的 Go 包，所以它留在未识别字段里，直接按线格式读。
func boolServiceOption(options *descriptorpb.ServiceOptions, number protowire.Number) bool {
	for raw := []byte(options.ProtoReflect().GetUnknown()); len(raw) > 0; {
		field, wireType, length := protowire.ConsumeField(raw)
		if length < 0 {
			return false
		}
		if field == number && wireType == protowire.VarintType {
			_, _, tagLength := protowire.ConsumeTag(raw)
			value, _ := protowire.ConsumeVarint(raw[tagLength:])
			return value != 0
		}
		raw = raw[length:]
	}
	return false
}

// repoGlob 按仓库相对的模式找文件，返回仓库相对路径（正斜杠）；一个都没有就判失败，不空转成绿。
func repoGlob(t *testing.T, pattern string) []string {
	t.Helper()
	root := absoluteRepoPath(t, ".")
	matches, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(pattern)))
	if err != nil || len(matches) == 0 {
		t.Fatalf("no file matches %s (%v)", pattern, err)
	}
	files := make([]string, len(matches))
	for i, match := range matches {
		relative, err := filepath.Rel(root, match)
		if err != nil {
			t.Fatalf("resolve %s: %v", match, err)
		}
		files[i] = filepath.ToSlash(relative)
	}
	return files
}

func readRepoFile(t *testing.T, file string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(file)))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	return bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
}
