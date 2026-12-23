// Package workshardtest 放「按 ID 哈希分区、分区号 = workshard 片号」的表用的源码检查。只给单测用:读 Go 源码,不连库。
package workshardtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// PartitionedTables 是一个包里按同一列哈希分区的表,和这个包里有意读多个分区的语句。
type PartitionedTables struct {
	// Column 是分区列。
	Column string
	// Tables 是分区表的表名。
	Tables []string
	// MultiPartition 登记有意读多个分区的语句:键是语句文本里的一段(够认出这条语句就行),值是原因。
	MultiPartition map[string]string
	// MinStatements 是至少该认出多少条碰分区表的语句。认出的更少,说明源码里 SQL 的写法变了,这项检查已经不起作用。
	MinStatements int
}

// CheckStatementsReadOnePartition 检查 dir 这个包(不含 _test.go)里碰分区表的每一条语句:
// 要么每处都带分区列的等值条件(`列 = ?` 或 `列 IN (…)`),要么登记在 MultiPartition 里。
//
// TiDB 只从等值和 IN 推出该读哪个分区;别的条件(范围、MOD、别的列)会把全部分区各读一遍。
// 这里红了:给语句带上分区列;确实该读多个分区的,登记原因。登记了却不再出现的条目也算红。
//
// 两类语句不归这里管:插入(一行落哪个分区由值决定);来源由 workshard.Filter.From 拼的后台扫描
// (表名不直接跟在 FROM 后面)—— 它们只读本副本负责的分区,由各包自己的用例钉住。
func CheckStatementsReadOnePartition(t testing.TB, dir string, tables PartitionedTables) {
	t.Helper()
	problems, err := statementProblems(dir, tables)
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range problems {
		t.Error(problem)
	}
}

// statementProblems 列出 dir 这个包不满足 CheckStatementsReadOnePartition 的地方,一条一句话。
func statementProblems(dir string, tables PartitionedTables) ([]string, error) {
	found, err := statements(dir)
	if err != nil {
		return nil, err
	}
	// 表名和列名都是调用方写死的标识符,直接拼进正则。
	tableUse := regexp.MustCompile("\\b(?:FROM|JOIN|UPDATE)\\s+`?(?:" + strings.Join(tables.Tables, "|") + ")\\b")
	columnEquals := regexp.MustCompile("\\b" + tables.Column + "`?\\s*(?:=\\s*\\?|IN\\s*\\()")

	var problems []string
	registrationUsed := map[string]bool{}
	checked := 0
	for _, s := range found {
		uses := len(tableUse.FindAllString(s.text, -1))
		if uses == 0 {
			continue
		}
		checked++
		if len(columnEquals.FindAllString(s.text, -1)) >= uses {
			continue
		}
		registered := false
		for fragment := range tables.MultiPartition {
			if strings.Contains(s.text, fragment) {
				registrationUsed[fragment], registered = true, true
			}
		}
		if !registered {
			problems = append(problems, fmt.Sprintf(
				"%s: statement on a hash-partitioned table lacks `%s = ?` / `%s IN (...)` at every use and is not registered as a multi-partition read:\n  %s",
				s.position, tables.Column, tables.Column, strings.Join(strings.Fields(s.text), " ")))
		}
	}
	if checked < tables.MinStatements {
		problems = append(problems, fmt.Sprintf(
			"recognized only %d statement(s) on the partitioned tables, expected at least %d: the way SQL is written in %s has changed and this check no longer covers it",
			checked, tables.MinStatements, dir))
	}
	for _, fragment := range slices.Sorted(maps.Keys(tables.MultiPartition)) {
		if !registrationUsed[fragment] {
			problems = append(problems, fmt.Sprintf(
				"registered multi-partition statement is no longer in the source, remove the entry: %q (%s)",
				fragment, tables.MultiPartition[fragment]))
		}
	}
	return problems, nil
}

// statement 是源码里的一个字符串表达式拼出来的文本。
type statement struct {
	position string // 文件:行:列
	text     string
}

// statements 取出 dir 里(不含 _test.go)每一个字符串表达式的文本:字面量,或者含字面量的 + 拼接。
// 拼接里的包级常量、变量按声明时的值代入(表名常量就是这样拼进语句的);函数调用、局部变量这些求不出值的项换成一个空格。
func statements(dir string) ([]statement, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	fileSet := token.NewFileSet()
	var files []*ast.File
	declared := map[string]ast.Expr{}
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fileSet, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
		for _, declaration := range file.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok || (general.Tok != token.CONST && general.Tok != token.VAR) {
				continue
			}
			for _, spec := range general.Specs {
				values := spec.(*ast.ValueSpec)
				for i, name := range values.Names {
					if i < len(values.Values) {
						declared[name.Name] = values.Values[i]
					}
				}
			}
		}
	}

	var found []statement
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			expression, ok := node.(ast.Expr)
			if !ok {
				return true
			}
			text, ok := stringText(expression, declared)
			if !ok {
				return true
			}
			found = append(found, statement{position: fileSet.Position(expression.Pos()).String(), text: text})
			return false // 整个表达式已经求过值,里面的字面量不再各算一遍
		})
	}
	return found, nil
}

// stringText 求一个字符串表达式的文本;expression 不是字符串字面量、也不是含字符串字面量的 + 拼接时回 false。
func stringText(expression ast.Expr, declared map[string]ast.Expr) (string, bool) {
	switch e := expression.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		text, err := strconv.Unquote(e.Value)
		return text, err == nil
	case *ast.ParenExpr:
		return stringText(e.X, declared)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		left, leftIsString := operandText(e.X, declared)
		right, rightIsString := operandText(e.Y, declared)
		return left + right, leftIsString || rightIsString
	}
	return "", false
}

// operandText 求拼接里的一项:字面量和嵌套的拼接照求;包级常量、变量代入声明时的值;其余换成一个空格。
func operandText(operand ast.Expr, declared map[string]ast.Expr) (string, bool) {
	if text, ok := stringText(operand, declared); ok {
		return text, true
	}
	if name, ok := operand.(*ast.Ident); ok {
		if value, ok := declared[name.Name]; ok {
			return operandText(value, declared)
		}
	}
	return " ", false
}
