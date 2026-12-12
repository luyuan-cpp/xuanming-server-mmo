package team

// tip 码护栏(设计文档 docs/design/team-system.md §D.4;照抄 go/match/internal/constants/errors_test.go
// 的三条,前缀改为 TeamError_、域改为 team)。AGENTS §7 #5:tip 码只能由导表器发号。

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"shared/generated/tip"
	"shared/serverbase"
)

func tipCodes() map[string]uint32 {
	return map[string]uint32{
		"ErrPlayerId":                ErrPlayerId,
		"ErrMembersFull":             ErrMembersFull,
		"ErrMemberInTeam":            ErrMemberInTeam,
		"ErrMemberNotInTeam":         ErrMemberNotInTeam,
		"ErrKickSelf":                ErrKickSelf,
		"ErrKickNotLeader":           ErrKickNotLeader,
		"ErrAppointSelf":             ErrAppointSelf,
		"ErrAppointNotLeader":        ErrAppointNotLeader,
		"ErrApplicationNotFound":     ErrApplicationNotFound,
		"ErrNoTeam":                  ErrNoTeam,
		"ErrDisbandNotLeader":        ErrDisbandNotLeader,
		"ErrTargetOffline":           ErrTargetOffline,
		"ErrNotLeader":               ErrNotLeader,
		"ErrHomeZoneUnknown":         ErrHomeZoneUnknown,
		"ErrCrossZoneDenied":         ErrCrossZoneDenied,
		"ErrInviteNotFound":          ErrInviteNotFound,
		"ErrInviteLimit":             ErrInviteLimit,
		"ErrInMatch":                 ErrInMatch,
		"ErrMemberOffline":           ErrMemberOffline,
		"ErrMemberInBattle":          ErrMemberInBattle,
		"ErrMemberNotReady":          ErrMemberNotReady,
		"ErrDungeonNotOpen":          ErrDungeonNotOpen,
		"ErrSizeExceeded":            ErrSizeExceeded,
		"ErrStateChanged":            ErrStateChanged,
		"ErrInternal":                ErrInternal,
		"ErrPvpPartySize":            ErrPvpPartySize,
		"ErrRatingGapTooLarge":       ErrRatingGapTooLarge,
		"ErrRankedPresetUnconfirmed": ErrRankedPresetUnconfirmed,
		"ErrRankedPresetInvalid":     ErrRankedPresetInvalid,
	}
}

func teamSegment(t *testing.T) tip.Segment {
	t.Helper()
	for _, segment := range tip.Segments {
		if segment.Domain == "team" {
			return segment
		}
	}
	t.Fatal("生成的段表里没有 team 段")
	return tip.Segment{}
}

func TestTipCodesStayInTeamSegmentAndAreRecognized(t *testing.T) {
	segment := teamSegment(t)
	for name, code := range tipCodes() {
		if code < segment.Base || code >= segment.Base+segment.Width {
			t.Errorf("%s = %d 落在 team 段 [%d,%d) 之外", name, code,
				segment.Base, segment.Base+segment.Width)
		}
		if verdict := serverbase.TipVerdict(code); verdict == serverbase.VerdictUnknown {
			t.Errorf("%s = %d 未被生成段表识别", name, code)
		}
	}
}

func TestTipCodesAreUnique(t *testing.T) {
	seen := make(map[uint32]string)
	for name, code := range tipCodes() {
		if previous, exists := seen[code]; exists {
			t.Errorf("tip 码 %d 被 %s 与 %s 同时使用", code, previous, name)
		}
		seen[code] = name
	}
}

// TestInternalIsTheOnlyFault 故障分类来自 Tip.xlsx 的 fault 列(§D.4:只有 TeamInternal 标 1),
// 服务里不手写故障集合;这里只核对表与设计一致。
func TestInternalIsTheOnlyFault(t *testing.T) {
	for name, code := range tipCodes() {
		isFault := serverbase.TipVerdict(code) == serverbase.VerdictFault
		if isFault != (name == "ErrInternal") {
			t.Errorf("%s = %d 的 fault 分类为 %v,与设计 §D.4 不一致(只有 TeamInternal 是故障)", name, code, isFault)
		}
	}
}

func TestNoHandWrittenTipCodes(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "errors.go", nil, 0)
	if err != nil {
		t.Fatalf("解析 errors.go 失败: %v", err)
	}

	want := tipCodes()
	seen := make(map[string]struct{}, len(want))
	ast.Inspect(file, func(node ast.Node) bool {
		valueSpec, ok := node.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for index, name := range valueSpec.Names {
			if !strings.HasPrefix(name.Name, "Err") {
				continue
			}
			seen[name.Name] = struct{}{}
			if index >= len(valueSpec.Values) {
				t.Errorf("%s 必须显式写生成枚举引用,不能省略 RHS 继承上一常量", name.Name)
				continue
			}
			if !isGeneratedTipRef(valueSpec.Values[index], "TeamError_") {
				t.Errorf("%s 必须直接写成 uint32(table.TeamError_kTeamX),不能手写数字、别名或引用其他码轴",
					name.Name)
			}
		}
		return true
	})
	for name := range want {
		if _, ok := seen[name]; !ok {
			t.Errorf("tipCodes 声明了 %s,但 errors.go 没有对应 Err 常量", name)
		}
	}
	for name := range seen {
		if _, ok := want[name]; !ok {
			t.Errorf("errors.go 新增了 %s,必须同步纳入 tipCodes 的全量护栏", name)
		}
	}
}

func isGeneratedTipRef(expr ast.Expr, enumPrefix string) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	convert, ok := call.Fun.(*ast.Ident)
	if !ok || convert.Name != "uint32" {
		return false
	}
	selector, ok := call.Args[0].(*ast.SelectorExpr)
	if !ok || !strings.HasPrefix(selector.Sel.Name, enumPrefix) {
		return false
	}
	pkg, ok := selector.X.(*ast.Ident)
	return ok && pkg.Name == "table"
}
