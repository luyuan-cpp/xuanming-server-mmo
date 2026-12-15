package kafkautil

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestKafkaGoWritersSetBatchTimeout:go/ 下非测试代码里每个 kafka-go 的 Writer 都要显式写 BatchTimeout。
//
// 同步写一条消息时,WriteMessages 要等攒满一批或满 BatchTimeout 才发出;不写就是 kafka-go 的缺省值 1 秒,每次写都白等一秒,
// 而它既不报错也没有指标,只表现为「慢」。2026-12-13 查出四个服务漏写(docs/design/location-release-binding.md §19.9):
// player_locator 的断线清理每个副本每秒只处理 1 名玩家、重登被「清理中」多挡一秒;chat 的世界频道推送上限只有 500ms,低流量时条条报超时;
// friend 的加好友应答慢一秒;match 的每局结算晚一秒。确有需要等更久时写出那个值即可,不要删这条测试。
func TestKafkaGoWritersSetBatchTimeout(t *testing.T) {
	const kafkaGoModulePath = "github.com/segmentio/kafka-go"
	writers := 0
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(source, []byte(kafkaGoModulePath)) {
			return err
		}
		files := token.NewFileSet()
		file, err := parser.ParseFile(files, path, source, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		kafkaGo := "" // 这个文件里 kafka-go 的包名;没有导入为空
		for _, imported := range file.Imports {
			if importPath, _ := strconv.Unquote(imported.Path.Value); importPath != kafkaGoModulePath {
				continue
			}
			kafkaGo = "kafka"
			if imported.Name != nil {
				kafkaGo = imported.Name.Name
			}
		}
		if kafkaGo == "" {
			return nil
		}
		ast.Inspect(file, func(node ast.Node) bool {
			literal, ok := node.(*ast.CompositeLit)
			if !ok {
				return true
			}
			typeName, ok := literal.Type.(*ast.SelectorExpr)
			if !ok || typeName.Sel.Name != "Writer" {
				return true
			}
			if pkg, ok := typeName.X.(*ast.Ident); !ok || pkg.Name != kafkaGo {
				return true
			}
			writers++
			for _, element := range literal.Elts {
				if field, ok := element.(*ast.KeyValueExpr); ok {
					if name, ok := field.Key.(*ast.Ident); ok && name.Name == "BatchTimeout" {
						return true
					}
				}
			}
			t.Errorf("%s builds a kafka-go Writer without BatchTimeout: every synchronous write then waits for the 1s default before it is sent; set it explicitly (the other writers use 5-10ms)",
				files.Position(literal.Pos()))
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("cannot scan Go files under go/: %v", err)
	}
	if writers == 0 {
		t.Fatal("found no kafka-go Writer under go/, yet this very package builds one: the scan root is wrong")
	}
}
