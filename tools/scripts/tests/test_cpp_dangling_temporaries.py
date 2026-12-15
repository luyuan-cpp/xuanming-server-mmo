"""不许从已经析构的临时对象里读数据;只读源码,不编译、不联网。

查两种写法。2026-12-13 把战斗引擎 gtest 接到 Linux 时各查出 24 处和 2 处(docs/design/cpp-linux-unit-test-ci.md):

1. for (const auto& actor : engine.BuildStateSnapshot().actors())
   BuildStateSnapshot() 按值返回,快照是临时对象。C++23 的 P2718 让它活到循环结束:Windows 上的 MSVC
   (/std:c++latest)已经实现,Linux 上的 gcc 13 没有(gcc 15 起才有),在那里循环还没开始快照就析构了。
   Windows 上编译和单测都过,只有线上那份(Linux)读到释放后的内存。
2. const auto* actor = FindStateActor(engine.BuildStateSnapshot(), id);
   快照在这条语句结束时析构,下一行起指针就是悬空的。两个平台都错,只是不一定当场出错。

谁跑、何时跑:CI「C++ 构建门禁」的 `test_cpp*`,动到 cpp/ 或本文件的每次推送和 PR 都跑。
红了怎么办:先把对象存下来,再从它里面取。循环用带初始化语句的写法,作用域仍只在循环里:

    for (const auto snapshot = engine.BuildStateSnapshot(); const auto& actor : snapshot.actors())

判据:按返回类型给函数名分类,名字在全仓所有声明里都按值返回的才算(同名而有的返回引用的不算,宁可漏报不误报)。
第 2 种只查返回 protobuf 消息的函数:整数、枚举、pair 之类按值传给查找函数是正常写法。
放行:直接遍历返回值、直接取数据成员(这两种临时对象会延寿)、返回 span / string_view 这类视图。
边界:只认大写开头的自有函数名;`return Find(MakeThing(), id);` 和没写 `*` 的 `auto p = ...` 认不出来,靠评审。

运行(仓库根目录):python tools/scripts/tests/test_cpp_dangling_temporaries.py -v
"""

from pathlib import Path
import re
import unittest

from test_cpp_no_table_text_to_client import blank_comments_and_strings

REPO = Path(__file__).resolve().parents[3]
SCAN_DIRS = ("cpp/libs", "cpp/nodes", "cpp/tests")
# 生成的表管理器(FindAll 等)返回引用;只拿来认函数,不检查它们自己。
DECLARATION_ONLY_DIRS = ("cpp/generated/table/code",)
SKIPPED = re.compile(r"/(third_party|muduo_windows|build|x64|Debug|Release|CMakeFiles|\.build[^/]*)/")

TEMPLATE_ARGUMENTS = r"<(?:[^<>;{}]|<(?:[^<>;{}]|<[^<>;{}]*>)*>)*>"
DECLARATION = re.compile(
    r"(?<![\w.:>])(?P<type>[A-Za-z_][\w:]*(?:" + TEMPLATE_ARGUMENTS + r"(?:::\w+)*)?)"
    r"(?:\s+const\b)?(?:(?P<reference>\s*[&*][&*\s]*)|\s+)(?:\w+::)*(?P<name>[A-Z]\w*)\s*\("
)
NOT_A_TYPE = {"return", "co_return", "co_await", "co_yield", "new", "delete", "else", "throw", "case", "goto", "define"}
# auto 可能带尾置返回类型,span / view 析构了也不影响它指着的数据:都当作不按值返回。
VIEW_OR_UNKNOWN = re.compile(r"^(?:auto|decltype)$|span|view", re.I)
OWN_CALL = re.compile(r"\b([A-Z]\w*)\s*\(")
MEMBER_CALL = re.compile(r"\s*(?:(?:\.|->)\s*\w+\s*)*(?:\.|->)\s*(\w+)\s*(?:<[^<>()]*>)?\s*\(")
# `const auto* p = ...;`、`const Foo& f = ...;`、`if (auto* p = ...) {`
POINTER_OR_REFERENCE = re.compile(r"[\w>]\s*(?:const\s*)?[*&]+\s*(?:const\s+)?\w+\s*=(?!=)\s*([^;{}]*)[;{]")


def functions_returning_by_value(sources):
    """{函数名: 返回类型集合},类型去掉命名空间。"""
    by_value, otherwise = {}, set()
    for text in sources:
        for match in DECLARATION.finditer(text):
            returned = match.group("type")
            if returned in NOT_A_TYPE:
                continue
            if match.group("reference") or VIEW_OR_UNKNOWN.search(returned):
                otherwise.add(match.group("name"))
            else:
                by_value.setdefault(match.group("name"), set()).add(returned.split("::")[-1])
    return {name: types for name, types in by_value.items() if name not in otherwise}


def range_expressions(text):
    """逐个给出 (位置, range-for 冒号后面的表达式)。"""
    for match in re.finditer(r"\bfor\s*\(", text):
        depth, colon = 1, None
        for index in range(match.end(), len(text)):
            char = text[index]
            if char in "([{":
                depth += 1
            elif char in ")]}":
                depth -= 1
                if depth == 0:
                    break
            elif depth == 1 and char == ";":
                colon = None  # 冒号只可能在最后一个分号后面
            elif depth == 1 and char == ":" and colon is None and ":" not in (text[index - 1], text[index + 1]):
                colon = index
        if colon is not None:
            yield match.start(), text[colon + 1:index]


def closing_parenthesis(text, opening):
    depth = 0
    for index in range(opening, len(text)):
        depth += (text[index] == "(") - (text[index] == ")")
        if depth == 0:
            return index
    return len(text)


def enclosing_call(expression, position):
    """position 处的内容是哪个自有函数的实参;不是实参返回 None。"""
    depth = 0
    for index in range(position - 1, -1, -1):
        depth += (expression[index] == ")") - (expression[index] == "(")
        if depth < 0:
            name = re.search(r"\b([A-Z]\w*)\s*$", expression[:index])
            return name.group(1) if name else None
    return None


def loops_over_a_temporary(expression, by_value):
    for call in OWN_CALL.finditer(expression):
        if call.group(1) not in by_value:
            continue
        rest = expression[closing_parenthesis(expression, call.end() - 1) + 1:]
        member = MEMBER_CALL.match(rest)
        if member and member.group(1) not in by_value:  # 最后一步又按值返回的,遍历的是新对象
            return True
        if re.match(r"\s*\[", rest) or (not rest.strip() and expression.lstrip().startswith("*")):
            return True
    return False


def points_into_a_message(expression, by_value, message_types):
    for call in OWN_CALL.finditer(expression):
        if not by_value.get(call.group(1), {None}) <= message_types:
            continue
        rest = expression[closing_parenthesis(expression, call.end() - 1) + 1:]
        member = MEMBER_CALL.match(rest)
        if member and member.group(1) not in by_value:
            return True
        receiver = enclosing_call(expression, call.start()) if re.match(r"\s*[,)]", rest) else None
        if receiver is not None and receiver not in by_value:  # 按值返回的函数只是读一下实参,给出的是新对象
            return True
    return False


def dangling_lines(text, by_value, message_types):
    places = [position for position, expression in range_expressions(text)
              if loops_over_a_temporary(expression, by_value) or points_into_a_message(expression, by_value, message_types)]
    places += [match.start() for match in POINTER_OR_REFERENCE.finditer(text)
               if points_into_a_message(match.group(1), by_value, message_types)]
    return sorted(text.count("\n", 0, position) + 1 for position in places)


class DanglingTemporariesTest(unittest.TestCase):
    MESSAGES = {"BattleStateS2C"}
    BY_VALUE = functions_returning_by_value([
        "BattleStateS2C BuildStateSnapshot() const;\nstd::unique_ptr<List> MakeList();\nstd::vector<std::string> Names();\n"
        "static Stats ReadStats();\nconst Registry& Shared();\nRegistry* Find(uint64_t id);\nstd::span<const Row> Rows();\n"
        "Config Load();\nconst Config& Load(int version);\nuint64_t PetActor(const BattleStateS2C& state);\n"
        "const Actor* FindActor(const BattleStateS2C& state, uint64_t id);\nvoid F() { return Parse(text); }"
    ])

    def assertDangling(self, code, expected):
        self.assertEqual(bool(dangling_lines(code, self.BY_VALUE, self.MESSAGES)), expected, code)

    def test_functions_are_classified_by_return_type(self):
        self.assertEqual(set(self.BY_VALUE), {"BuildStateSnapshot", "MakeList", "Names", "ReadStats", "PetActor", "F"})

    def test_looping_over_a_dead_temporary_is_reported(self):
        self.assertDangling("for (const auto& a : engine.BuildStateSnapshot().actors()) {}", True)
        self.assertDangling("for (const auto& a : engine->BuildStateSnapshot().boss().buffs()) {}", True)
        self.assertDangling("for (auto& x : *MakeList()) {}", True)
        self.assertDangling("for (auto& x : MakeList()->items()) {}", True)
        self.assertDangling("for (char c : Names()[0]) {}", True)
        self.assertDangling("for (int i = 0; const auto& t : e.BuildStateSnapshot(i ? 1 : 2).telegraphs()) {}", True)
        self.assertDangling("for (const auto& b : FindActor(e.BuildStateSnapshot(), id)->buffs()) {}", True)

    def test_keeping_a_pointer_into_a_dead_message_is_reported(self):
        self.assertDangling("const auto* a = FindActor(engine.BuildStateSnapshot(), id);", True)
        self.assertDangling("const Actor *a = FindActor(\n    engine.BuildStateSnapshot(), id);", True)
        self.assertDangling("if (const auto* a = FindActor(engine.BuildStateSnapshot(), id)) { Use(a); }", True)
        self.assertDangling("const auto& a = engine.BuildStateSnapshot().actors(0);", True)

    def test_objects_that_outlive_their_use_are_allowed(self):
        self.assertDangling("for (const auto snapshot = e.BuildStateSnapshot(); const auto& a : snapshot.actors()) {}", False)
        self.assertDangling("for (const auto& name : Names()) {}", False)
        self.assertDangling("for (const auto& sweep : ReadStats().sweeps) {}", False)
        self.assertDangling("for (const auto& name : ReadStats().Names()) {}", False)
        self.assertDangling("for (const auto& x : Shared().items()) {}", False)
        self.assertDangling("for (const auto& x : Find(id)->items()) {}", False)
        self.assertDangling("for (const auto& row : Rows().subspan(1)) {}", False)
        self.assertDangling("for (const auto& x : Load(2).items()) {}", False)
        self.assertDangling("for (int i = 0; i < n; i += big ? 2 : 1) { Use(e.BuildStateSnapshot().actors()); }", False)
        self.assertDangling("const auto& state = e.BuildStateSnapshot();\nconst auto* a = FindActor(state, id);", False)
        self.assertDangling("const auto a = *FindActor(e.BuildStateSnapshot(), id);", False)
        self.assertDangling("EXPECT_EQ(FindActor(e.BuildStateSnapshot(), id)->hp(), 1);", False)
        self.assertDangling("auto* pet = Find(PetActor(e.BuildStateSnapshot()));", False)
        self.assertDangling("const auto* found = Find(ReadStats());", False)

    def test_repository_never_reads_a_dead_temporary(self):
        texts = {}
        for directory in SCAN_DIRS + DECLARATION_ONLY_DIRS:
            for path in sorted((REPO / directory).rglob("*")):
                relative = path.relative_to(REPO).as_posix()
                if path.suffix in (".h", ".hpp", ".cpp", ".cc") and not SKIPPED.search("/" + relative):
                    texts[relative] = blank_comments_and_strings(path.read_text(encoding="utf-8-sig", errors="replace"))
        message_types = {name for path in (REPO / "proto").rglob("*.proto")
                         for name in re.findall(r"^\s*message\s+(\w+)", path.read_text(encoding="utf-8"), re.M)}
        by_value = functions_returning_by_value(texts.values())
        self.assertLessEqual(by_value.get("BuildStateSnapshot", {None}), message_types,
                             "the classifier no longer recognises a function known to return a message by value")
        problems = [f"{relative}:{line}" for relative, text in texts.items() if relative.startswith(SCAN_DIRS)
                    for line in dangling_lines(text, by_value, message_types)]
        self.assertEqual(problems, [], "\nThese lines read a temporary object after it is destroyed. Store the object first:"
                         "\n    for (const auto snapshot = engine.BuildStateSnapshot(); const auto& actor : snapshot.actors())\n"
                         + "\n".join(problems))


if __name__ == "__main__":
    unittest.main()
