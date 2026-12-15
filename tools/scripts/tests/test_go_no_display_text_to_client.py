"""Go 服务不把展示文字下发给客户端的静态门禁与自测。只读源码,不编译、不联网。

规则与原因见 docs/design/localization-ui-text-system.md §八:服务端只下发行 ID 和码,文字由客户端按自己的语种渲染;字段混了
几种来源时下发 localization.Encode / EncodeTable 令牌;玩家的名字查不到时发空串。把一句中文拼进应答,英文客户端就会看到
中文,而编译和单测都不会报错。查两件事:
1. 中文字符串字面量。放行命令行参数说明和指标的 Help;别的不下发的用途(屏蔽词表、发给支付渠道的商品名)登记到 LITERALS。
2. 读配置表的展示文字列(row.GetName()、row.GetMailTitle() …)。放行和空串比较的配表校验。

谁跑、何时跑:CI「玩家文字字段送检守卫」,每次推送和 PR 都跑。
红了怎么办:改成下发行 ID 或码。表里的文字,客户端在 Assets/Scripts/Proto/TableText/ 按 ID 查;其它文案进 UiText 表。
确实不下发的字面量才登记,写明它去了哪里。
边界:变量按「就近一次声明」认类型。把表行整个交给别的函数再取文字、用反射取列、从服务配置或上游接口拿来的文字,本脚本
看不到,评审时按同一规则把关。日志与错误值里的中文由 check_log_text_english.py 管。

运行(仓库根目录):python tools/scripts/tests/test_go_no_display_text_to_client.py -v
"""

from collections import defaultdict
from pathlib import Path
import re
import unittest

REPO = Path(__file__).resolve().parents[3]
# 不扫:第三方与生成代码、测试与测试夹具包、cmd/ 下的命令行工具(它们不给客户端发应答)。
SKIPPED = re.compile(r"/(?:vendor|generated|testdata|cmd|\w*test)/|^go/proto/|_test\.go$")

WORD_LIST = None  # 整个文件就是词表,加词不用改登记
# 路径 -> (条数, 去了哪里)。条数和登记不一致就判红:多了要先说明去处,少了把登记一起减。
LITERALS = {
    "go/content_guard/internal/contact/detector.go": (WORD_LIST, "违禁联系方式词表,只用来匹配"),
    "go/content_guard/internal/wordlist/matcher.go": (WORD_LIST, "冒充官方的保留词,只用来匹配"),
    "go/shared/playername/playername.go": (WORD_LIST, "角色名敏感词,只用来匹配"),
    "go/data_service/internal/routetoolcli/cli.go": (1, "route_tool 的命令行用法"),
    "go/data_service/internal/store/schema.go": (2, "建表语句的 COMMENT"),
    "go/match/internal/ranked/catalog.go": (12, "RankedPreset 配表镜像;视图不带文字,TestPresetViewsCarryNoDisplayText 钉住"),
    "go/match/internal/tournament/catalog.go": (27, "TournamentReward 配表镜像;视图不带文字,TestRewardTierViewsCarryNoDisplayText 钉住"),
    "go/payment/internal/channel/douyin.go": (1, "抖音下单的商品名,显示在渠道自己的支付页"),
    "go/payment/internal/config/config.go": (2, "微信、支付宝下单的商品描述缺省值,显示在渠道自己的支付页"),
    "go/payment/internal/core/service.go": (1, "渠道退款原因,显示在渠道自己的退款记录"),
    "go/player_locator/internal/logic/session_cas.go": (1, "Redis Lua 脚本里的注释"),
}

CJK = re.compile("[　-〿㐀-䶿一-鿿豈-﫿＀-￯]")
TOKEN = re.compile(r"""//[^\n]*|/\*.*?\*/|`[^`]*`|"(?:[^"\\\n]|\\.)*"|'(?:[^'\\\n]|\\.)*'""", re.S)
TEXT_COLUMN = r"\w*(?:Name|Desc|Description|Title|Nickname|Hint|Body|Summary|BadgeText|RoleTag|RewardPreview)"
TEXT_READ = re.compile(r"\b(\w+)(\[[^\]\n]*\]|\([^()\n]*\))?\.(Get" + TEXT_COLUMN + r"\(\)|" + TEXT_COLUMN + r"\b(?!\s*\())")
EMPTY_CHECK = re.compile(r"\s*\)?\s*[!=]=\s*\"\"")
TABLE_IMPORT = re.compile(r'(\w+)\s+"shared/generated/pb/table"')


def split_code(text):
    """返回(代码, 含中文的字符串位置)。代码里的注释和字符串内容换成空格,位置与换行不变。"""
    chinese = []

    def blank(match):
        body = match.group(0)
        if body[0] == "/":
            return re.sub(r"[^\n]", " ", body)
        if body[0] != "'" and CJK.search(body):
            chinese.append(match.start())
        return body[0] + re.sub(r"[^\n]", " ", body[1:-1]) + body[-1]
    return TOKEN.sub(blank, text), chinese


def is_flag_usage_or_metric_help(code, position, flag_sets):
    """由内向外看包着这个字符串的四层括号:参数所在的那一项是不是 Help:,或者是不是在调 flag / FlagSet 的方法。"""
    depth, levels, item_start = 0, 0, None
    for index in range(position - 1, -1, -1):
        char = code[index]
        if char in ")]}":
            depth += 1
        elif char in "([{" and depth:
            depth -= 1
        elif char in "([{":
            if re.match(r"\s*Help\s*:", code[index + 1 if item_start is None else item_start:position]):
                return True
            called = re.search(r"\b(\w+)\.\w+\s*$", code[max(0, index - 80):index])
            if called and called.group(1) in flag_sets:
                return True
            levels, item_start = levels + 1, None
            if levels == 4:
                return False
        elif char == "," and not depth and item_start is None:
            item_start = index + 1
    return False


def unregistered_chinese(text):
    """返回 [行号]:既不是参数说明、也不是指标 Help 的中文字符串。"""
    code, chinese = split_code(text)
    flag_sets = {"flag"} | set(re.findall(r"\b(\w+)\s*:?=\s*flag\.NewFlagSet\(", code)) | set(re.findall(r"\b(\w+)\s+\*flag\.FlagSet\b", code))
    return [code.count("\n", 0, position) + 1 for position in chinese if not is_flag_usage_or_metric_help(code, position, flag_sets)]


def row_type(text):
    """配置表行类型在这个文件里的写法,如 *tablepb.SkillTable;没导入表协议包时返回一个匹配不到的模式。"""
    aliases = TABLE_IMPORT.findall(text)
    return r"[*&](?:" + "|".join(aliases) + r")\.\w+Table\b" if aliases else r"(?!)"


def function_results(code, row):
    """返回 {函数名或函数类型字段名: 返回值里有没有表行}。"""
    results = {}
    for match in re.finditer(r"\bfunc\s+(?:\([^)]*\)\s*)?(\w+)\s*\(|\b(\w+)\s+func\(", code):
        depth, index = 1, match.end()
        while index < len(code) and depth:
            depth += {"(": 1, ")": -1}.get(code[index], 0)
            index += 1
        result = re.match(r"[^\n{]*", code[index:index + 300]).group(0)
        name = match.group(1) or match.group(2)
        results[name] = results.get(name, False) or re.search(row, result) is not None
    return results


def declarations(code, row, returns_row):
    """返回 [(位置, 变量名, 是不是表行或装着表行的容器)],按位置排序。"""
    found = []
    table_sets = set(re.findall(r"\b(\w+)\s+\*\w+\.TableSet\b", code))

    def latest(name):
        known = [is_row for _, other, is_row in found if other == name]
        return bool(known) and known[-1]

    def is_row_source(expression):
        if re.search(r"TableManagerInstance\.(?:Find|First|Where|RandOne|GetBy)", expression) or re.search(row, expression):
            return True
        from_set = re.match(r"\s*(\w+)\.\w+\.(?:Find|First|Where|RandOne|GetBy)", expression)
        if from_set and from_set.group(1) in table_sets:
            return True
        outer = re.match(r"\s*(?:\w+\.)*(\w+)\s*(\(|\[|$|\n)", expression)
        return outer is not None and (returns_row(outer.group(1)) if outer.group(2) == "(" else latest(outer.group(1)))

    declared = re.compile(r"\b((?:\w+\s*,\s*)*\w+)\s+(?:\.\.\.)?(?:\[\w*\]|map\[[\w.]+\])*(\*\w+(?:\.\w+)?)\b"
                          r"|\b((?:\w+\s*,\s*)*\w+)\s*:?=\s*(range\b)?([^\n{;=][^\n{;]*)")
    for match in declared.finditer(code):
        if match.group(1):
            names = re.split(r"\s*,\s*", match.group(1))
            found += [(match.start(), name, re.match(row, match.group(2)) is not None) for name in names]
            continue
        names = re.split(r"\s*,\s*", match.group(3))
        # for 的第一个变量是下标或键;其余赋值里,行总是第一个返回值。
        picked = 1 if match.group(4) else 0
        found += [(match.start(), name, index == picked and is_row_source(match.group(5))) for index, name in enumerate(names)]
    return found


def table_text_reads(text, functions=None, fields=frozenset()):
    """返回 [(行号, 取值表达式)]。functions:别处声明的 {函数名: 返回表行};fields:同包结构体里类型是表行的字段名。"""
    code, _ = split_code(text)
    row = row_type(text)
    known = {**(functions or {}), **function_results(code, row)}
    declared = declarations(code, row, lambda name: known.get(name, False))
    hits = []
    for match in TEXT_READ.finditer(code):
        if EMPTY_CHECK.match(code, match.end()):
            continue
        name, suffix = match.group(1), match.group(2) or ""
        if suffix.startswith("("):
            is_row = known.get(name, False)
        else:
            before = [is_row for position, other, is_row in declared if other == name and position < match.start()]
            is_row = before[-1] if before else name in fields
        if is_row:
            hits.append((code.count("\n", 0, match.start()) + 1, match.group(0)))
    return hits


class GoNoDisplayTextToClientTest(unittest.TestCase):
    IMPORT = 'import (\n\ttablepb "shared/generated/pb/table"\n)\n'

    def assertReads(self, code, expected):
        self.assertEqual([expression for _, expression in table_text_reads(self.IMPORT + code)], expected)

    def test_chinese_built_into_code_is_reported(self):
        self.assertEqual(unregistered_chinese('view.Name = fmt.Sprintf("第%d赛季", id)'), [1])
        self.assertEqual(unregistered_chinese('x := 1\nif name == "" {\n\treturn "道友"\n}'), [3])
        self.assertEqual(unregistered_chinese("return strings.Join(names, `、`)"), [1])

    def test_flag_usage_metric_help_comments_and_runes_are_allowed(self):
        self.assertEqual(unregistered_chinese('f := flag.String("f", "", "配置文件")\nflag.BoolVar(&x, "v", false, fmt.Sprintf("最多 %d", n))'), [])
        self.assertEqual(unregistered_chinese('sub := flag.NewFlagSet("a", flag.ExitOnError)\nsub.StringVar(&x, "n", "", "名字")'), [])
        self.assertEqual(unregistered_chinese('prometheus.CounterOpts{Name: "a", Help: "甲," +\n\t"乙"}'), [])
        self.assertEqual(unregistered_chinese("// 道友\nif r >= 'Ａ' { /* 道友 */ }"), [])
        self.assertEqual(unregistered_chinese('view{Help: "", Name: "道友"}'), [1], "只放行 Help 那一项")

    def test_copies_of_table_text_are_reported(self):
        self.assertReads("func view(row *tablepb.SkillTable) *V {\n\treturn &V{Name: row.GetName()}\n}", ["row.GetName()"])
        self.assertReads("row, ok := table.SkillTableManagerInstance.FindById(id)\nv.Name = row.Name", ["row.Name"])
        self.assertReads("func f(ts *table.TableSet) {\n\trows := ts.Skill.FindAll()\n\tfor _, r := range rows {\n\t\tuse(r.GetDescription())\n\t}\n}",
                         ["r.GetDescription()"])
        self.assertReads("type C struct {\n\tordered []*tablepb.TournamentRewardTable\n}\nfor _, r := range c.ordered {\n\tv.Desc = r.GetDesc()\n}",
                         ["r.GetDesc()"])
        self.assertReads("func Row(id uint32) *tablepb.PetTable {\n\treturn nil\n}\nv.Name = Row(1).GetName()\nx := Row(2)\nv.Name = x.GetName()",
                         ["Row(1).GetName()", "x.GetName()"])
        self.assertReads("rows := make([]*tablepb.PetTable, 0, 1)\nv.Name = rows[0].GetName()", ["rows[0].GetName()"])

    def test_tokens_checks_and_player_text_are_allowed(self):
        self.assertReads('func f(row *tablepb.PetTable) string {\n\treturn localization.EncodeTable("Pet", row.GetId(), "name")\n}', [])
        self.assertReads('func f(row *tablepb.PetTable) error {\n\tif strings.TrimSpace(row.GetName()) == "" || row.GetDesc() == "" {\n\t}\n}', [])
        self.assertReads("func f(row *tablepb.PetTable) {}\nfunc g(row *guildpb.GuildData) {\n\tv.Name = row.GetName()\n}", [])
        self.assertReads("row, ok := table.PetTableManagerInstance.FindById(id)\nrow := guilds[0]\nv.Name = row.GetName()", [])
        self.assertReads("v.Name = in.GetName()", [])

    def test_production_code_only_sends_ids_codes_or_tokens(self):
        sources = {}
        for path in sorted((REPO / "go").rglob("*.go")):
            relative = path.relative_to(REPO).as_posix()
            if not SKIPPED.search(relative):
                text = path.read_text(encoding="utf-8", errors="replace")
                if "Code generated" not in text[:500]:
                    sources[relative] = text
        self.assertGreater(len(sources), 500, "the Go source layout has changed; this guard is no longer scanning the services")

        results, fields = defaultdict(set), defaultdict(set)
        for path, text in sources.items():
            row = row_type(text)
            code, _ = split_code(text)
            for name, returns_row in function_results(code, row).items():
                results[name].add((path.rsplit("/", 1)[0], returns_row))
            fields[path.rsplit("/", 1)[0]].update(re.findall(r"\n\t(\w+)\s+(?:\[\w*\]|map\[[\w.]+\])*" + row, code))

        problems = []
        for path, text in sources.items():
            package = path.rsplit("/", 1)[0]
            # 同名函数以本包的为准;别处的同名函数只有全都返回表行时才算。
            functions = {name: any(is_row for where, is_row in found if where == package) if any(where == package for where, _ in found)
                         else all(is_row for _, is_row in found) for name, found in results.items()}
            problems += [f"{path}:{line}: {expression} reads config table text"
                         for line, expression in table_text_reads(text, functions, fields[package])]
            lines = unregistered_chinese(text)
            allowed, _ = LITERALS.get(path, (0, ""))
            if allowed is not WORD_LIST and len(lines) != allowed:
                problems.append(f"{path}: {len(lines)} Chinese string literal(s) at lines {lines}, {allowed} registered in LITERALS")
        problems += [f"{path}: registered in LITERALS but no longer scanned" for path in LITERALS if path not in sources]
        self.assertEqual(problems, [], "display text must not be built by the server; see this file's header")


if __name__ == "__main__":
    unittest.main()
