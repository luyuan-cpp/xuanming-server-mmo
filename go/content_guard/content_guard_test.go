package main

import (
	"testing"

	base "proto/common/base"
)

// C++ scene 按枚举名派生的前缀发现本服务,部署脚本和网络策略也写着这个名字:数值和名字都不能悄悄变。
func TestNodeTypeAndDiscoveryPrefix(t *testing.T) {
	if uint32(nodeType) != 32 {
		t.Fatalf("ContentGuardNodeService should be 32, got %d", uint32(nodeType))
	}
	if got := base.ENodeType_name[int32(nodeType)] + ".rpc"; got != "ContentGuardNodeService.rpc" {
		t.Fatalf("discovery prefix should be ContentGuardNodeService.rpc, got %q", got)
	}
}

func TestParseListenOn(t *testing.T) {
	host, port := parseListenOn("127.0.0.1:50250")
	if host != "127.0.0.1" || port != 50250 {
		t.Fatalf("parseListenOn = %q, %d", host, port)
	}
	if host, port = parseListenOn("0.0.0.0:1"); host != "0.0.0.0" || port != 1 {
		t.Fatalf("parseListenOn = %q, %d", host, port)
	}
}
