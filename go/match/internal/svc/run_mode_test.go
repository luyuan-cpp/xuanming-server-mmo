package svc

import "testing"

// 锁的是「默认拒绝」:没设、拼错、生产都必须落在不放行一侧,与 C++ 的 GmClientMessageGate 用例同一口径
// (cpp/nodes/gate/tests/gate_security_test.cpp)。一旦有人把默认改成放行,这里立刻红。
func TestGmClientRpcAllowedByRunMode(t *testing.T) {
	cases := []struct {
		raw        string
		allowed    bool
		recognized bool
	}{
		{"", false, true},
		{"   ", false, true},
		{"prod", false, true},
		{" PRODUCTION ", false, true},
		{"release", false, true},
		{"live", false, true},
		{"dev", true, true},
		{"Dev", true, true},
		{" development\n", true, true},
		{"local", true, true},
		{"test", true, true},
		{"TESTING", true, true},
		{"develop", false, false},
		{"yes", false, false},
		{"1", false, false},
		{"dev,test", false, false},
	}
	for _, c := range cases {
		allowed, recognized := GmClientRpcAllowedByRunMode(c.raw)
		if allowed != c.allowed || recognized != c.recognized {
			t.Errorf("GmClientRpcAllowedByRunMode(%q) = (%v, %v), want (%v, %v)", c.raw, allowed, recognized, c.allowed, c.recognized)
		}
	}
}
