package authoritysql

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestServicePoolsInterpolateParams:go/ 下常驻进程自己建 MySQL 连接池的文件都要打开 InterpolateParams。
//
// 关着时每条带参数的语句都是 PREPARE、EXECUTE、CLOSE。它不报错,没有指标,只表现为「慢」:2026-12-18 的一键冒烟里,
// 好友、帮会、邮件、交易等服务的写请求要 0.6~2 秒,开着它的 match 和 data_service 是几十毫秒,冒烟照样全绿
// (docs/design/smoke-only-defect-gates.md「第六轮」)。经 Open 建的池由 poolConfig 统一打开;这里拦的是绕开 Open 自己建池的写法。
// cmd/ 下是迁移和一次性工具,sqltest 是测试夹具,都不在玩家请求的路径上,不查。
func TestServicePoolsInterpolateParams(t *testing.T) {
	pools := 0
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case "vendor", "cmd", "sqltest":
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
		if !bytes.Contains(source, []byte("mysql.NewConnector(")) && !bytes.Contains(source, []byte(`sql.Open("mysql"`)) {
			return nil // 只解析可能相关的文件;注释里提到这两个写法的在下面被排除
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, source, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		opensPool, interpolates := false, false
		ast.Inspect(file, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.CallExpr:
				opensPool = opensPool || opensMySQLPool(n)
			case *ast.AssignStmt:
				if len(n.Lhs) == 1 && len(n.Rhs) == 1 {
					field, isField := n.Lhs[0].(*ast.SelectorExpr)
					value, isName := n.Rhs[0].(*ast.Ident)
					interpolates = interpolates || (isField && isName && field.Sel.Name == "InterpolateParams" && value.Name == "true")
				}
			}
			return true
		})
		if !opensPool {
			return nil
		}
		pools++
		if !interpolates {
			t.Errorf("%s builds its own MySQL pool without InterpolateParams = true: every parameterised statement then costs PREPARE + EXECUTE + CLOSE; set it, or open the pool through authoritysql.Open", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("cannot scan Go files under go/: %v", err)
	}
	if pools == 0 {
		t.Fatal("found no MySQL pool under go/, yet this very package builds one: the scan root is wrong")
	}
}

// opensMySQLPool:这次调用是不是 mysql.NewConnector(...) 或 sql.Open("mysql", ...)。
func opensMySQLPool(call *ast.CallExpr) bool {
	function, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := function.X.(*ast.Ident)
	if !ok {
		return false
	}
	if pkg.Name == "mysql" {
		return function.Sel.Name == "NewConnector"
	}
	if pkg.Name != "sql" || function.Sel.Name != "Open" || len(call.Args) == 0 {
		return false
	}
	driverName, ok := call.Args[0].(*ast.BasicLit)
	return ok && driverName.Value == `"mysql"`
}
