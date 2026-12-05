package logic

// fullSync 读注册表带期限(2026-12-05,第二轮审计第 5 轮 partition-core,docs/design/cross-zone-scene-travel.md §11.6)。
//
// etcd 客户端默认等连接就绪(WaitForReady),不带期限的 Get 在 etcd 连不上时一直挂着:StartLoadReporter 既不打
// 「full sync failed」也不按 3 秒重试,设计文档与代码注释里「fullSync 每 3 秒失败一次」不成立。
// 修复前红的取法:把 fullSync 里的 readCtx 换回 ctx,本用例在等待上限处失败。
//
// 不需要真的 etcd:端点指向本机 1 号端口(没有服务在听),客户端照样建得出来(不加 WithBlock 时拨号不阻塞)。
// 本文件未运行(AGENTS §10.1),待 Gemini 执行。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"

	"scene_manager/internal/svc"
)

func TestFullSync_UnreachableEtcdFailsWithinReadTimeout(t *testing.T) {
	cli, err := clientv3.New(clientv3.Config{Endpoints: []string{"127.0.0.1:1"}, DialTimeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	sc := &svc.ServiceContext{Etcd: cli}
	sc.Config.ZoneId = 1

	done := make(chan error, 1)
	go func() {
		_, err := fullSync(context.Background(), sc)
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(zoneRegistryReadTimeout + 3*time.Second):
		t.Fatal("fullSync kept waiting on an unreachable etcd: the registry read has no deadline")
	}
}
