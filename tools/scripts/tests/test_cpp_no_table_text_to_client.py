"""C++ 服务端代码不读配置表的展示文字(name / desc / description / title / …)的静态门禁与自测。

只读源码,不编译、不联网。规则与原因见 docs/design/localization-ui-text-system.md §九:服务端只下发行 ID,客户端按 ID
查自己的配置表取当前语种的文字;字段混了几种来源时下发 localization::EncodeTable 令牌。把 `row->name()` 抄进应答
(哪怕先存进结构体再下发),英文客户端就会看到中文,而编译和单测都不会报错。

谁跑、何时跑:CI「C++ 构建门禁」的 `test_cpp*`,动到 cpp/ 或本文件的每次推送和 PR 都跑。
红了怎么办:改成下发行 ID,客户端在 Assets/Scripts/Proto/TableText/ 按 ID 查表;字段混了几种来源就用
localization::EncodeTable("表名", 行 ID, "列名")。只有不下发的用途(配表校验判空)才登记到 ALLOWED,写明原因。

判据:变量按「就近一次声明」认类型。声明成 XxxTable 的引用 / 指针 / 成员、来自 XxxTableManager::Instance()、来自返回
`const XxxTable*` 的函数、或遍历装着表行的容器,都算配置表行。对它调用文字列的取值函数即报。放行:紧跟 `.empty()`
的判空、LOG_* 语句。
边界:跨文件传递的 auto 变量、宏展开、把表行整个交给别的函数再取文字,本脚本看不到,评审时按同一规则把关。

运行(仓库根目录):python tools/scripts/tests/test_cpp_no_table_text_to_client.py -v
"""

from collections import Counter
from pathlib import Path
import re
import unittest

REPO = Path(__file__).resolve().parents[3]
SCAN_DIRS = ("cpp/libs", "cpp/nodes")
SKIPPED = re.compile(r"/(third_party|generated|tests|muduo_windows|build)/|_test\.(cpp|cc|h|hpp)$")
TEXT_COLUMN = r"(?:\w+_)?(?:name|desc|description|title|nickname|hint|body|summary|badge_text)"

# (路径, 命中的取值表达式) -> (次数, 原因)。只减不增:命中数和登记数不一致就判红。
APPEARANCE = "cpp/libs/services/scene/player/system/player_appearance.cpp"
ALLOWED = {
    (APPEARANCE, "row.archive_name()"): (1, "表校验:传记五项不许留白,不下发"),
    (APPEARANCE, "row.nickname()"): (1, "表校验:传记五项不许留白,不下发"),
    (APPEARANCE, "row.biography_summary()"): (1, "表校验:传记五项不许留白,不下发"),
    (APPEARANCE, "row.story_title()"): (1, "表校验:传记五项不许留白,不下发"),
    (APPEARANCE, "row.story_body()"): (1, "表校验:传记五项不许留白,不下发"),
    (APPEARANCE, "row.name()"): (3, "表校验:外观行名字不许留白,不下发"),
}


def blank_comments_and_strings(text):
    """注释和字符串内容换成空格(换行保留),位置与行号不变。"""
    def blank(match):
        body = match.group(0)
        if body[0] == '"':
            return '"' + re.sub(r"[^\n]", " ", body[1:-1]) + '"'
        return re.sub(r"[^\n]", " ", body)
    return re.sub(r'//[^\n]*|/\*.*?\*/|"(?:[^"\\\n]|\\.)*"', blank, text, flags=re.S)


def row_returning_functions(sources):
    return {name for text in sources for name in
            re.findall(r"const\s+\w+Table\s*\*\s*(?:\w+::)*(\w+)\s*\(", text)}


def declarations(text, row_functions):
    """返回 [(位置, 变量名, 是不是配置表行或整张表)]。"""
    found = []
    from_table = r"TableManager::Instance\(\)"
    if row_functions:
        from_table = "(?:" + from_table + r"|\b(?:" + "|".join(sorted(row_functions)) + r")\s*\()"
    for match in re.finditer(r"\b(?:const\s+)?([A-Za-z_]\w*(?:::\w+)*)\s*(?:const\s*)?[&*]+\s*(?:const\s*)?(\w+)\s*[,;)=:{]", text):
        if match.group(1) not in ("auto", "return", "const"):
            found.append((match.start(), match.group(2), match.group(1).split("::")[-1].endswith("Table")))
    for match in re.finditer(r"\b(\w+Table)\s+(\w+)\s*[;{=]", text):
        found.append((match.start(), match.group(2), True))
    for match in re.finditer(r"auto\s*(?:const\s*)?[&*]*\s*(?:\[\s*(\w+)[^\]]*\]|(\w+))\s*(=|:)\s*([^;{]*)", text):
        source = match.group(4)
        is_row = re.search(from_table, source) is not None
        if match.group(3) == ":":
            container = re.match(r"\s*(\w+)", source)
            earlier = [known for _, name, known in found if container is not None and name == container.group(1)]
            is_row = is_row or (bool(earlier) and earlier[-1]) or (container is not None and re.search(
                r"<\s*(?:const\s+)?\w+Table\b[^;]*>\s*&?\s*" + re.escape(container.group(1)) + r"\b", text) is not None)
        found.append((match.start(), match.group(1) or match.group(2), is_row))
    return sorted(found)


def table_text_reads(text, row_functions):
    """返回 [(行号, 取值表达式)]。"""
    text = blank_comments_and_strings(text)
    # 同名函数在本文件里返回别的类型(如 player_pet.cpp 的 PetInstance* FindPet)时,以本文件的为准。
    row_functions = row_functions - {name for kind, name in re.findall(r"\b(\w+)\s*\*\s*(?:\w+::)*(\w+)\s*\(", text)
                                     if not kind.endswith("Table")}
    declared = declarations(text, row_functions)
    hits = []
    for match in re.finditer(r"\b(\w+)\s*(->|\.)\s*(" + TEXT_COLUMN + r")\(\)(?!\s*\.\s*empty\(\))", text):
        before = [is_row for position, name, is_row in declared if name == match.group(1) and position < match.start()]
        if not before or not before[-1]:
            continue
        statement = text[max(text.rfind(mark, 0, match.start()) for mark in ";{}") + 1:match.start()]
        if "LOG_" in statement:
            continue
        hits.append((text.count("\n", 0, match.start()) + 1, match.group(1) + match.group(2) + match.group(3) + "()"))
    if row_functions:
        for match in re.finditer(r"\b(?:" + "|".join(sorted(row_functions)) + r")\s*\([^();]*(?:\([^()]*\)[^();]*)*\)\s*->\s*("
                                 + TEXT_COLUMN + r")\(\)(?!\s*\.\s*empty\(\))", text):
            hits.append((text.count("\n", 0, match.start()) + 1, re.sub(r"\s+", "", match.group(0))))
    return hits


class NoTableTextToClientTest(unittest.TestCase):
    ROW_FUNCTIONS = {"ItemRow"}

    def assertReads(self, code, expected):
        self.assertEqual([expression for _, expression in table_text_reads(code, self.ROW_FUNCTIONS)], expected)

    def test_copies_into_responses_are_reported(self):
        self.assertReads("const auto* row = SkillTableManager::Instance().FindByIdSilent(id).first;\nview.set_name(row->name());", ["row->name()"])
        self.assertReads("const auto [row, err] = PetTableManager::Instance().FindByIdSilent(id);\nout.name = row->name();", ["row->name()"])
        self.assertReads("void Fill(const EquipArtifactTable& row, Info& info) { info.set_description(row.description()); }", ["row.description()"])
        self.assertReads("for (const auto& row : ItemTableManager::Instance().FindAll().data()) list.push_back(row.name());", ["row.name()"])
        self.assertReads("const auto &rows = PetTableManager::Instance().FindAll().data();\nfor (const auto &row : rows) list.push_back(row.desc());", ["row.desc()"])
        self.assertReads("std::vector<const TrialJournalSealTable*> seals;\nfor (const auto* seal : seals) v->set_title(seal->title());", ["seal->title()"])
        self.assertReads("const auto* stone = ItemRow(id);\ncost.set_name(stone->name());", ["stone->name()"])
        self.assertReads("cost.set_name(ItemRow(id)->name());", ["ItemRow(id)->name()"])

    def test_tokens_checks_logs_and_player_text_are_allowed(self):
        self.assertReads('const PetTable* row = Find(id);\na.set_name(localization::EncodeTable("Pet", row->id(), "name"));', [])
        self.assertReads("const PetTable* row = Find(id);\nif (row->name().empty()) return;", [])
        self.assertReads('const PetTable* row = Find(id);\nLOG_ERROR << "bad row " << row->name();', [])
        self.assertReads("void A(const PetTable& pet);\nvoid B(const PetInstance& pet) { info.set_name(pet.name()); }", [])
        self.assertReads("PetInstance* ItemRow(int id);\nauto* pet = ItemRow(id);\ninfo.set_name(pet->name());", [])
        self.assertReads("// row->name()\nconst PetTable* row = Find(id);\nrow->icon_key();", [])

    def test_production_code_only_sends_ids_or_tokens(self):
        sources = {}
        for directory in SCAN_DIRS:
            for path in sorted((REPO / directory).rglob("*")):
                relative = path.relative_to(REPO).as_posix()
                if path.suffix in (".h", ".hpp", ".cpp", ".cc") and not SKIPPED.search("/" + relative):
                    sources[relative] = path.read_text(encoding="utf-8", errors="replace")
        row_functions = row_returning_functions(blank_comments_and_strings(text) for text in sources.values())
        reads, places = Counter(), {}
        for path, text in sources.items():
            for line, expression in table_text_reads(text, row_functions):
                reads[(path, expression)] += 1
                places.setdefault((path, expression), []).append(line)
        problems = [f"{path}:{places[(path, expression)]}: {expression} x{count}" for (path, expression), count in sorted(reads.items())
                    if count > ALLOWED.get((path, expression), (0, ""))[0]]
        problems += [f"{path}: {expression} is registered x{count} but only found x{reads[(path, expression)]}; shrink ALLOWED"
                     for (path, expression), (count, _) in sorted(ALLOWED.items()) if reads[(path, expression)] < count]
        self.assertEqual(problems, [], "config table text must not be read by server code; see this file's header")


if __name__ == "__main__":
    unittest.main()
