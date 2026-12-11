package kafkautil

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// minimumKafkaGoVersion 是 go/ 下各模块 go.mod 允许要求的 github.com/segmentio/kafka-go 最低版本。
// v0.4.47 的消费组把 JoinGroup 写死成 v1;Apache Kafka 4.0.0 删掉了 JoinGroup v0–v1(KIP-896,4.0.1 / 4.1.0 因 KAFKA-19444 才加回),
// broker 收到就断开连接,group.Next 每次返回 EOF,消费组一次也入不了组、一条也不消费
// (2026-12-10 本机 data_service 两个审计组与 guild-trial 整轮没消费,见 docs/design/kafka-bound-consumer-group.md §16)。
// v0.4.50 的 Conn.joinGroup 在 v1、v2 之间协商,已按本机模块缓存里的源码核对;v0.4.48 的发布说明写了支持 Kafka 4.0,源码没有核对,所以下限取 v0.4.50。
const minimumKafkaGoVersion = "v0.4.50"

// 仓库没有 go.work,每个服务按自己的 go.mod 选 kafka-go 版本(go/shared 的要求只是下限,服务自己写多少就编进多少),
// 所以逐个检查 go/ 下的每个 go.mod,不只看 shared。replace 掉 kafka-go 的一律判红:这里看不出它实际编进哪个版本。
func TestGoModulesRequireKafkaGoThatSendsJoinGroupV2(t *testing.T) {
	const kafkaGoModulePath = "github.com/segmentio/kafka-go"
	checked := 0
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() != "go.mod" {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		block := "" // 所在的 require ( … ) / replace ( … ) 块;单行指令为空
		for _, line := range strings.Split(string(content), "\n") {
			fields := strings.Fields(strings.SplitN(line, "//", 2)[0])
			switch {
			case len(fields) == 0:
				continue
			case len(fields) == 2 && fields[1] == "(":
				block = fields[0]
				continue
			case fields[0] == ")":
				block = ""
				continue
			}
			directive := block
			if directive == "" {
				directive, fields = fields[0], fields[1:]
			}
			if len(fields) < 2 || fields[0] != kafkaGoModulePath {
				continue
			}
			switch directive {
			case "require":
				checked++
				if !semverAtLeast(fields[1], minimumKafkaGoVersion) {
					t.Errorf("%s requires %s %s, whose consumer group sends JoinGroup v1 only; Kafka 4.0.0 closes the connection on it and the group never joins: require %s or later",
						filepath.ToSlash(path), kafkaGoModulePath, fields[1], minimumKafkaGoVersion)
				}
			case "replace":
				t.Errorf("%s replaces %s; this check cannot tell which version gets built", filepath.ToSlash(path), kafkaGoModulePath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("cannot scan go.mod files under go/: %v", err)
	}
	if checked == 0 {
		t.Fatal("found no go.mod under go/ that requires github.com/segmentio/kafka-go, yet go/shared does: the scan root is wrong")
	}
}

var semverPattern = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)

// semverAtLeast 报告 version >= minimum。minimum 必须是不带后缀的正式版;version 带预发布后缀(含伪版本)时排在同号正式版之前。
// 解析不了的一律返回 false(宁可误报)。
func semverAtLeast(version, minimum string) bool {
	have := semverPattern.FindStringSubmatch(version)
	want := semverPattern.FindStringSubmatch(minimum)
	if have == nil || want == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		h, _ := strconv.Atoi(have[i])
		w, _ := strconv.Atoi(want[i])
		if h != w {
			return h > w
		}
	}
	return have[4] == ""
}

func TestSemverAtLeast(t *testing.T) {
	cases := []struct {
		version string
		want    bool
	}{
		{"v0.4.47", false},
		{"v0.4.49", false},
		{"v0.4.50", true},
		{"v0.4.51", true},
		{"v0.5.0", true},
		{"v1.0.0", true},
		{"v0.4.50-0.20260101000000-abcdefabcdef", false}, // 伪版本:v0.4.50 之前的提交
		{"v0.4.51-0.20260101000000-abcdefabcdef", true},  // 伪版本:v0.4.50 之后的提交
		{"v0.4.50+incompatible", true},
		{"0.4.50", false},
		{"latest", false},
	}
	for _, c := range cases {
		if got := semverAtLeast(c.version, "v0.4.50"); got != c.want {
			t.Errorf("semverAtLeast(%q, v0.4.50) = %v, want %v", c.version, got, c.want)
		}
	}
}
