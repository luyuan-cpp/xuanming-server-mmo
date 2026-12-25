package grpcclient

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	directConstructor = regexp.MustCompile(`\b(zrpc\.(Must)?NewClient(WithTarget)?|grpc\.(NewClient|Dial|DialContext))\(`)
	serverConstructor = regexp.MustCompile(`\bzrpc\.(Must)?NewServer\(`)
)

// 下面两条破了都不会报错,要等对端掉电、或者 etcd 停几分钟,那条链路迟迟不恢复才看得出来。所以扫 go/ 下的非测试源码:
//   - 建连接只经本包;
//   - 地址不经 go-zero 登记(Etcd.Key 非空它就会登记,见 shared/noderegistry 包注释「服务地址」)。
//
// cmd/ 下是做完一件事就退出的命令行工具,用不着重连。
func TestServicesDoNotUseGoZeroDiscovery(t *testing.T) {
	root := filepath.Join("..", "..")
	uses, servers := 0, 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case "vendor", "generated", "proto", "cmd":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		uses += strings.Count(string(source), "grpcclient.")
		if filepath.Base(filepath.Dir(path)) == "grpcclient" {
			return nil
		}
		if serverConstructor.Match(source) {
			servers++
			// 配置本来就不许填 Etcd.Key 的服务(契约 D-13)没有可清的。
			config, _ := os.ReadFile(filepath.Join(filepath.Dir(path), "internal", "config", "config.go"))
			if !strings.Contains(string(source), `Etcd.Key = ""`) && !strings.Contains(string(config), "Etcd.Key must be empty") {
				t.Errorf("%s 建 zrpc server 之前要清空 Etcd.Key,服务名交给 noderegistry 的 Spec.ServiceKey", filepath.ToSlash(path))
			}
		}
		for i, line := range strings.Split(string(source), "\n") {
			if directConstructor.MatchString(line) && !strings.HasPrefix(strings.TrimSpace(line), "//") {
				t.Errorf("%s:%d 直接建了 gRPC 连接,改用 shared/grpcclient 的 NewClient / NewConn", filepath.ToSlash(path), i+1)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if uses < 25 || servers < 14 {
		t.Fatalf("只扫到 %d 处 grpcclient 用法、%d 个 zrpc server,目录结构变了就同步改这里", uses, servers)
	}
}
