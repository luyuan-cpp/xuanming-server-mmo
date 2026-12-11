package svc

import "strings"

// MatchRunModeEnv 是 match 的运行模式环境变量,只决定 GM 客户端指令(GmAdvanceTournamentStage)放不放行。
//
// 与 C++ 节点的 GATE_RUN_MODE / SCENE_RUN_MODE 同义、同解析(cpp/libs/engine/core/security/token_security.h
// ParseRunMode):每个节点各读自己的变量,默认值在安全侧。这是 GM 放行链的第二道锁:第一道在 gate
// 按消息号拦(cpp/nodes/gate/SECURITY.md §3),这里防的是绕开 gate 直连 match 的 gRPC 端口。
//
// 刻意不用 go-zero 配置里的 Mode:K8s 的 dev 档也会写 Mode: dev,配置能打开的闸不算闸。
// 生产部署不注入任何 *_RUN_MODE,所以生产恒为关闭;本地联调由 tools/scripts/start_game.ps1 显式设 dev。
const MatchRunModeEnv = "MATCH_RUN_MODE"

// GmClientRpcAllowedByRunMode 解析运行模式:只有 dev / test 放行 GM 客户端指令。
// 没设、生产、拼错一律不放行;recognized=false 表示值不认识(按生产处理),调用方据此打一行日志提醒。
func GmClientRpcAllowedByRunMode(raw string) (allowed bool, recognized bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "prod", "production", "release", "live":
		return false, true
	case "dev", "development", "local", "test", "testing":
		return true, true
	default:
		return false, false
	}
}
