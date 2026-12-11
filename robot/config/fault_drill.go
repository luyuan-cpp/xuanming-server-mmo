package config

import (
	"fmt"
	"path/filepath"
	"strings"
)

// FaultDrillConfig 是 "fault-drill" 模式的参数(robot/fault_drill_scenario.go)。
// 由 tools/scripts/fault_drill_*.ps1 为每条腿生成一份 yaml,不手写;做法见 docs/design/smoke-only-defect-gates.md 第 7 节 C。
type FaultDrillConfig struct {
	// Leg 选这次运行做哪条腿:hold(登录后保持在线)、enter-once(只发一次 EnterGame)、battle(排队打到一局正常结束)。
	Leg string `yaml:"leg"`
	// Account 须带 robot_ 前缀(login 的开发口令认证只认这个前缀)。
	Account string `yaml:"account"`
	// PhaseDir 是阶段文件目录的绝对路径:机器人往里写阶段文件,脚本往里放放行文件与停止文件。
	PhaseDir string `yaml:"phase_dir"`
	// DeadlineSeconds 是这条腿的总时限。hold 到点正常退出,其余两条腿到点按失败退出。
	DeadlineSeconds int `yaml:"deadline_seconds"`
	// WaitGoFile:等脚本放行再做关键动作。enter-once 在写出 enter.armed.json 之后等 enter.go 才发 EnterGame;
	// battle 在写出 battle.entered.json 之后等 battle.go 才开始排队。
	WaitGoFile bool `yaml:"wait_go_file"`
	// HoldFirstBattle(battle):第一局拿到直连后不开自动战斗,写 battle.direct.json 后停手,等脚本杀战斗服。
	HoldFirstBattle bool `yaml:"hold_first_battle"`
	// BattleConfigId(battle):单人 PVE 的战斗配置,0 按 1。
	BattleConfigId uint32 `yaml:"battle_config_id"`
}

// Validate 检查 fault-drill 的参数。由 RunFaultDrill 在入口调用。
func (c FaultDrillConfig) Validate() error {
	switch c.Leg {
	case "hold", "enter-once", "battle":
	default:
		return fmt.Errorf("fault_drill.leg must be hold, enter-once or battle, got %q", c.Leg)
	}
	if !strings.HasPrefix(c.Account, "robot_") {
		return fmt.Errorf("fault_drill.account must start with robot_, got %q", c.Account)
	}
	if !filepath.IsAbs(c.PhaseDir) {
		return fmt.Errorf("fault_drill.phase_dir must be an absolute path, got %q", c.PhaseDir)
	}
	if c.DeadlineSeconds <= 0 {
		return fmt.Errorf("fault_drill.deadline_seconds must be > 0, got %d", c.DeadlineSeconds)
	}
	return nil
}
