package authoritysql

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestServicePoolsAcceptEveryFixedStatement:go/ 下写死的数据语句,服务连接池的校验(validatePermissionStatement)都要放行。
//
// 被它拒绝的语句照样能编译,用普通连接跑的库测也照样过,要等服务真去查才报错。2026-12-24 的真跑日志里,匹配的两项对账每分钟报一次
// errUnsupportedStatement:语句以左括号开头,校验不认。同样写法的全仓有 10 条,帮战结算、发约战、交易记录都在里面
// (docs/design/smoke-only-defect-gates.md「第七轮」)。
//
// 拼进来的变量看不到内容,按一个标识符算;CREATE、ALTER 这类走迁移池,不在这里查。
func TestServicePoolsAcceptEveryFixedStatement(t *testing.T) {
	dataStatement := regexp.MustCompile(`^[\s(]*(SELECT|INSERT|UPDATE|DELETE|REPLACE|WITH)\s`)
	files, checked := token.NewFileSet(), 0
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "vendor" || entry.Name() == "generated" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, ".pb.go") {
			return nil
		}
		file, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(node ast.Node) bool {
			expr, ok := node.(ast.Expr)
			if !ok {
				return true
			}
			query := fixedText(expr)
			if !dataStatement.MatchString(query) {
				return true
			}
			checked++
			if err := validatePermissionStatement(query, permissionWriter); err != nil {
				t.Errorf("%s: the service connection pool refuses this statement (%v); rewrite it, or teach statement.go to accept it: %s",
					files.Position(expr.Pos()), err, query)
			}
			return false
		})
		return nil
	})
	if err != nil {
		t.Fatalf("cannot scan Go files under go/: %v", err)
	}
	if checked < 1000 {
		t.Fatalf("found only %d fixed statements under go/ (about 1800 on 2026-12-24): the scan root or the pattern is wrong", checked)
	}
}

// fixedText 把字符串表达式里写死的部分按顺序拼起来,变量、函数调用这些看不到内容的写成 x。
func fixedText(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			text, _ := strconv.Unquote(e.Value) // 解析器已经认过这个字面量
			return text
		}
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			return fixedText(e.X) + fixedText(e.Y)
		}
	case *ast.ParenExpr:
		return fixedText(e.X)
	}
	return "x"
}
