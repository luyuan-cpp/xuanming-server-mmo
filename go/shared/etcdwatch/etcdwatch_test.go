package etcdwatch

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/metadata"
)

// fakeWatcher 只记下 Watch 收到的 ctx 与参数,不连 etcd。
type fakeWatcher struct {
	ctx context.Context
	key string
}

func (f *fakeWatcher) Watch(ctx context.Context, key string, _ ...clientv3.OpOption) clientv3.WatchChan {
	f.ctx, f.key = ctx, key
	return make(chan clientv3.WatchResponse)
}
func (f *fakeWatcher) RequestProgress(context.Context) error { return nil }
func (f *fakeWatcher) Close() error                          { return nil }

func TestOpenRequiresLeader(t *testing.T) {
	w := &fakeWatcher{}
	_, _, stop := Open(context.Background(), w, time.Hour, "prefix/")
	defer stop()
	if w.key != "prefix/" {
		t.Fatalf("要按原 key watch: %q", w.key)
	}
	want, _ := metadata.FromOutgoingContext(clientv3.WithRequireLeader(context.Background()))
	got, ok := metadata.FromOutgoingContext(w.ctx)
	if !ok || len(want) == 0 {
		t.Fatalf("watch 的 ctx 必须带 RequireLeader 元数据: %v", got)
	}
	for k, v := range want {
		if g := got.Get(k); len(g) != len(v) || len(g) == 0 || g[0] != v[0] {
			t.Fatalf("RequireLeader 元数据 %s = %v,要 %v", k, g, v)
		}
	}
}

// stop 必须取消 watch 的子 ctx(否则每轮都泄漏一条 watch 子流),但不能取消调用方的 ctx。
func TestStopCancelsOnlyTheWatchContext(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	w := &fakeWatcher{}
	_, _, stop := Open(parent, w, time.Hour, "k")
	if w.ctx.Err() != nil {
		t.Fatal("stop 之前 watch 的 ctx 不能被取消")
	}
	stop()
	if w.ctx.Err() == nil {
		t.Fatal("stop 之后 watch 的 ctx 必须被取消")
	}
	if parent.Err() != nil {
		t.Fatal("stop 不能取消调用方的 ctx")
	}
}

func TestResyncFiresAfterInterval(t *testing.T) {
	_, resync, stop := Open(context.Background(), &fakeWatcher{}, 10*time.Millisecond, "k")
	defer stop()
	select {
	case <-resync:
	case <-time.After(5 * time.Second):
		t.Fatal("到了间隔 resync 必须可读")
	}
}

func TestWithFailoverKeepsExplicitValues(t *testing.T) {
	got := WithFailover(clientv3.Config{})
	if got.DialKeepAliveTime != KeepAliveTime || got.DialKeepAliveTimeout != KeepAliveTimeout || got.AutoSyncInterval != MemberSyncInterval {
		t.Fatalf("没配时补默认值: %v / %v / %v", got.DialKeepAliveTime, got.DialKeepAliveTimeout, got.AutoSyncInterval)
	}
	if len(got.DialOptions) != 1 {
		t.Fatalf("要带上重连间隔的封顶,否则 etcd 停几分钟再回来时最长还要等 144 秒才重连: %d 个拨号选项", len(got.DialOptions))
	}
	explicit := WithFailover(clientv3.Config{DialKeepAliveTime: 30 * time.Second, DialKeepAliveTimeout: 7 * time.Second, AutoSyncInterval: time.Minute})
	if explicit.DialKeepAliveTime != 30*time.Second || explicit.DialKeepAliveTimeout != 7*time.Second || explicit.AutoSyncInterval != time.Minute {
		t.Fatalf("显式配置不能被覆盖: %v / %v / %v", explicit.DialKeepAliveTime, explicit.DialKeepAliveTimeout, explicit.AutoSyncInterval)
	}
}

func TestWithKeepAliveNeverSyncsMembers(t *testing.T) {
	got := WithKeepAlive(clientv3.Config{})
	if got.DialKeepAliveTime != KeepAliveTime || got.DialKeepAliveTimeout != KeepAliveTimeout || got.AutoSyncInterval != 0 {
		t.Fatalf("集群外的工具只开 keepalive,同步成员会换成它解析不了的地址: %v / %v / %v",
			got.DialKeepAliveTime, got.DialKeepAliveTimeout, got.AutoSyncInterval)
	}
	if len(got.DialOptions) != 1 {
		t.Fatalf("集群外的工具同样要封顶重连间隔: %d 个拨号选项", len(got.DialOptions))
	}
}

// 常驻进程建 etcd 客户端漏了 WithFailover 不报错,要等某个 etcd 成员坏掉、连着它的进程一直不恢复才看得出来;
// 集群外跑的工具用了它也不报错,要等一次操作超过 30 秒才断。所以扫 go/ 与 tools/ 下的非测试源码,例外连同理由登记在这里。
func TestEtcdClientsUseWithFailover(t *testing.T) {
	exempt := map[string]string{
		"go/content_guard/cmd/lexicon/main.go":            "命令行工具,做完一件事就退出",
		"go/data_service/internal/idissuer/etcd_store.go": "登记处不能同步成员地址,见 newEtcdRegistryAt",
		"go/shared/dbplacement/placement.go":              "Dial 给集群外跑的 tools/dbmove 与一次性读用,常驻的 Watcher 自己建",
		"tools/merge_zone/main.go":                        "运维在集群外经 port-forward 跑",
	}
	repo := filepath.Join("..", "..", "..")
	found, clients := map[string]bool{}, 0
	for _, dir := range []string{"go", "tools"} {
		err := filepath.WalkDir(filepath.Join(repo, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				switch entry.Name() {
				case "vendor", "generated", "proto", "node_modules":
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
			rel, err := filepath.Rel(repo, path)
			if err != nil {
				return err
			}
			for _, line := range strings.Split(string(source), "\n") {
				if !strings.Contains(line, "clientv3.New(") || strings.HasPrefix(strings.TrimSpace(line), "//") {
					continue
				}
				clients++
				if !strings.Contains(line, "clientv3.New(etcdwatch.WithFailover(") {
					found[filepath.ToSlash(rel)] = true
				} else if dir == "tools" {
					t.Errorf("%s 在集群外跑,不能同步成员列表:改用 etcdwatch.WithKeepAlive,并在 exempt 里登记", rel)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if clients < 20 {
		t.Fatalf("只扫到 %d 处 clientv3.New,目录结构变了就同步改这里", clients)
	}
	for file := range found {
		if exempt[file] == "" {
			t.Errorf("%s 建 etcd 客户端没有经 etcdwatch.WithFailover:连着的成员坏了,它不会换到别的成员", file)
		}
	}
	for file := range exempt {
		if !found[file] {
			t.Errorf("%s 已经没有不经 WithFailover 的客户端:登记的理由(%s)还成立就改回去,不成立才删掉登记", file, exempt[file])
		}
	}
}
