package logic

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCreateOutcomeUnknownSuspectsBattleInstanceLoss 静态钉住「建房结果未知时把这一局记成可疑」的接线(不连库,任何环境都跑)。
//
// 建房途中 battle 崩溃的局没有客户端来补签(它们没拿到过战斗服地址),提前作废只能由 match 自己触发:建房请求没成
// (runFormationGather)与恢复时问不到原实例(runGlobalFormation)。两处都要连 Authority 与 battle 节点才跑得起来,
// 行为单测管不到。少了哪一处,这类局就没有触发、全员冻到权威截止(2026-12-10 事故 A2,那一局冻了 32 分钟)。
// 另钉住可疑表在起循环之前开好:没开时恢复第一拍记下的可疑局被丢掉,match 重启后的这类局要多冻一个工作租约(120 秒)。
func TestCreateOutcomeUnknownSuspectsBattleInstanceLoss(t *testing.T) {
	body := func(file, name string) *ast.BlockStmt {
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err)
		for _, decl := range parsed.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == name {
				return fn.Body
			}
		}
		require.FailNow(t, file+" 里找不到 "+name)
		return nil
	}
	// mentions:这段代码里出现过名为 name 的标识符(函数名、枚举值的选择子都算)。
	mentions := func(node ast.Node, name string) bool {
		found := false
		ast.Inspect(node, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == name {
				found = true
			}
			return !found
		})
		return found
	}

	// 恢复:向原实例查询失败或回 UNKNOWN 的分支。
	recoverySuspects := false
	ast.Inspect(body("global_match.go", "runGlobalFormation"), func(n ast.Node) bool {
		if branch, ok := n.(*ast.IfStmt); ok && mentions(branch.Cond, "BattleCreationState_BATTLE_CREATION_UNKNOWN") &&
			mentions(branch.Body, "suspectBattleInstanceLoss") {
			recoverySuspects = true
		}
		return true
	})
	require.True(t, recoverySuspects, "runGlobalFormation 向原实例查询失败或回 UNKNOWN 的分支必须调 suspectBattleInstanceLoss")

	// 首发:紧跟在 createBattle 之后的失败分支。
	gatherSuspects := false
	statements := body("gather.go", "runFormationGather").List
	for i := 0; i+1 < len(statements); i++ {
		assign, ok := statements[i].(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			continue
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			continue
		}
		if fun, ok := call.Fun.(*ast.Ident); !ok || fun.Name != "createBattle" {
			continue
		}
		failed, ok := statements[i+1].(*ast.IfStmt)
		gatherSuspects = ok && mentions(failed.Body, "suspectBattleInstanceLoss")
	}
	require.True(t, gatherSuspects, "runFormationGather 在 createBattle 失败的分支里必须调 suspectBattleInstanceLoss")

	// 可疑表要在起循环之前同步开好:恢复循环 500 毫秒一拍,早于取证循环的第一拍;没开时记下的可疑局会被丢掉。
	opensBeforeLoop := false
	for _, statement := range body("global_instance_loss.go", "StartBattleInstanceLossWatcher").List {
		expr, ok := statement.(*ast.ExprStmt)
		if !ok {
			continue
		}
		call, ok := expr.X.(*ast.CallExpr)
		if !ok {
			continue
		}
		if fun, ok := call.Fun.(*ast.SelectorExpr); ok {
			switch fun.Sel.Name {
			case "Round":
				opensBeforeLoop = true
			case "StartRelayLoop":
				require.True(t, opensBeforeLoop, "StartBattleInstanceLossWatcher 必须先同步调一次 Round 再起循环")
			}
		}
	}
	require.True(t, opensBeforeLoop, "StartBattleInstanceLossWatcher 必须先同步调一次 Round 再起循环")
}
