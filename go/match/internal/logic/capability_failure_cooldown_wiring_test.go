package logic

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"match/internal/discovery"
	battlepb "proto/battle"
)

// TestCapabilityQueryFailureTakesTheInstanceOutOfPlacement 静态钉住「建房预检问不到目标实例时让本副本别再选它」的接线
// (不连库,任何环境都跑):地址上已是另一个实例 → Placement.MarkGone(永不再选);其余失败 → Placement.MarkUnavailable(熔断,
// 连续出事按次数递增)。
//
// 战斗服崩溃后它在 etcd 里的注册要等租约过期才消失(本机 180 秒),这期间选点仍会选中它:同负载取 NodeId 小者,
// 重启出来的新实例拿到的是更大的号。预检(queryOutcomeCapability)在原地址上问到的是新实例或拒连,本局干净失败回队;
// 不处理的话下一拍又选中同一个死实例,直到注册过期前一局都开不出来。这条路径要连 Authority、scene 与 battle 才跑得起来,
// 行为单测管不到;预检本身怎么分类见 TestQueryOutcomeCapabilityTellsAReplacedInstanceApart,
// 演练见 tools/scripts/fault_drill_battle_crash.ps1(docs/design/smoke-only-defect-gates.md 第 7 节 C)。
func TestCapabilityQueryFailureTakesTheInstanceOutOfPlacement(t *testing.T) {
	parsed, err := parser.ParseFile(token.NewFileSet(), "gather.go", nil, 0)
	require.NoError(t, err)

	branches := 0
	names := map[string]bool{}
	ast.Inspect(parsed, func(n ast.Node) bool {
		branch, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		// 只看条件恰好是 `cerr != nil` 的分支:cerr 是 queryOutcomeCapability 的错误,全文件只有这一处。
		cond, ok := branch.Cond.(*ast.BinaryExpr)
		if !ok || cond.Op != token.NEQ {
			return true
		}
		left, leftOk := cond.X.(*ast.Ident)
		right, rightOk := cond.Y.(*ast.Ident)
		if !leftOk || !rightOk || left.Name != "cerr" || right.Name != "nil" {
			return true
		}
		branches++
		ast.Inspect(branch.Body, func(m ast.Node) bool {
			if id, ok := m.(*ast.Ident); ok {
				names[id.Name] = true
			}
			return true
		})
		return true
	})
	// 夹具前提:变量改名后一个分支都找不到,本用例不能空转通过。
	require.Equal(t, 1, branches, "gather.go 里应当恰好有一处 `if cerr != nil`(queryOutcomeCapability 失败的分支);改了名字就同步改本用例")
	require.True(t, names["errBattleInstanceReplaced"], "queryOutcomeCapability 失败的分支必须区分「地址上已是另一个实例」")
	require.True(t, names["MarkGone"], "地址上已是另一个实例时必须调 Placement.MarkGone")
	require.True(t, names["MarkUnavailable"], "其余失败必须调 Placement.MarkUnavailable")
}

// TestQueryOutcomeCapabilityTellsAReplacedInstanceApart 在回环 gRPC 上的桩 battle(实例号不符时回空包,同真实 battle)上
// 跑建房预检:原实例应答 → 能力可用;地址上已是另一个实例 → errBattleInstanceReplaced;不带 operation 的查询回空包说明不了
// 地址上换了实例,原实例应答但这一局已不是 ABSENT 也只是能力不符,这两种都不能当成实例已不在。
func TestQueryOutcomeCapabilityTellsAReplacedInstanceApart(t *testing.T) {
	battle, endpoint := startNoRoomBattle(t, &noRoomCalls{})
	node := discovery.NodeEntry{NodeId: 7, NodeUuid: noRoomInstance, Endpoint: endpoint}
	query := func(operation, instance string) (*battlepb.QueryBattleCreationResponse, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return queryOutcomeCapability(ctx, node, &battlepb.CreateBattleRequest{BattleId: 3101, PlacementOperationId: operation, TargetInstanceId: instance})
	}

	answered, err := query(noRoomOperation, noRoomInstance)
	require.NoError(t, err)
	require.Equal(t, noRoomInstance, answered.GetTargetInstanceId())

	_, err = query(noRoomOperation, "crashed-instance")
	require.ErrorIs(t, err, errBattleInstanceReplaced)

	_, err = query("", "crashed-instance")
	require.Error(t, err)
	require.NotErrorIs(t, err, errBattleInstanceReplaced)

	battle.mu.Lock()
	battle.rooms[noRoomOperation] = true
	battle.mu.Unlock()
	_, err = query(noRoomOperation, noRoomInstance)
	require.Error(t, err)
	require.NotErrorIs(t, err, errBattleInstanceReplaced)
}
