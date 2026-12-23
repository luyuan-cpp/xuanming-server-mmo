"""返回 tip 码的 C++ 函数,成功只许返回 kSuccess,调用方只许与 kSuccess 比较:静态门禁与自测。只读源码,不编译、不联网。

tip 码全仓单轴(AGENTS.md §7 第 4 条,设计见 docs/design/tip-code-axis.md §2.14):成功就是 kSuccess(1000)。0 不是任何一个
tip 码,各 tip 枚举里值为 0 的 k*_errorOK 只是 proto 要求的占位。两种成功码并存过三次:战斗引擎(2026-12-18 前,12-10 新写的
投降用例因此按错了成功码)、场景技能与 gate 换角闸(12-21 前)、跨服旅行(12-22 前,0 写成具名常量 kTravelAccepted)。

查四件事。0 换个名字也算 0:值为 0 的 k*_errorOK 和具名整数常量(constexpr uint32_t kX = 0)先换成字面 0 再查。
1. 返回 tip 码的函数和 lambda,return 值不许是 0,三目运算的分支也不许。返回 tip 码的函数 = 返回 uint32_t,
   自己 return 过 tip 常量(cpp/generated/table/proto/tip/*_error_tip.pb.h 里值非 0 的枚举项),或把这类函数的结果原样 return 出去。
2. 调用方不许拿它们的结果(或接住结果的变量)与 0 比较、当布尔用;用例里的 EXPECT_EQ(f(), 0u)、EXPECT_TRUE(f()) 同样算。
   函数回 kSuccess 而调用方漏改,每次成功都会被当成失败,编译器不报,靠这一条挡。
3. 函数和 lambda 不许按「形参 != 0」决定写不写应答的 error_message(技能修习的几个 finish 这样写过):成功要传 kSuccess、与 kSuccess 比较。
4. 返回 tip 码的函数不许把配置表的 tip 格子(data/schema 里标了 cfg_tip_ref 的列)原样 return 出去:没填的格子就是 0,
   客户端会读成成功(技能权限格子 12-22 前就是这样)。先判 0,按坏表回 kInvalidTableData。
1、3、4 扫 cpp/libs 与 cpp/nodes 的产品代码,2 连同用例(cpp/tests、各节点的 tests/)一起扫。

谁跑、何时跑:CI「C++ 构建门禁」的 `test_cpp*`,动到 cpp/ 或本文件的每次推送和 PR 都跑。
红了怎么办:成功改成 `return kSuccess;`,调用方和用例一律与 kSuccess 比较。0 确实不是成功码、而是客户端协议里「没有提示」的取值时
(如 stop_tip_id),或是故意防 0 的兜底,登记到 ALLOWED,写明原因。

边界:
- 按函数名认调用。同名函数在别处返回别的类型时(如 Initialize 还有返回 bool 的),只认写明类名的调用(PlayerMissionSystem::Initialize(...));
  经函数指针调用的认不出来(gate 路由 lane 的发出钩子 gBeforeSend,由 routing_identity_test 的 client_request_lane_test 守着)。
- 接住结果的变量只追到所在的块结束或下一次赋值。
- 装在 tuple / pair / 结构体里返回的 tip 码不查。
- 格子先存进变量再返回的,不查有没有判 0(行为互斥、战斗状态互斥两张表由 skill_test 的 SkillPrecheckPolicyTest 守着)。

运行(仓库根目录):python -X utf8 -B tools/scripts/tests/test_cpp_tip_success_code.py -v
"""

from functools import lru_cache
from pathlib import Path
import re
import unittest

REPO = Path(__file__).resolve().parents[3]
TIP_HEADER_DIR = REPO / "cpp/generated/table/proto/tip"
SCHEMA_DIR = REPO / "data/schema"
BUILD_DIR = re.compile(r"/\.?build/")
TEST_SOURCE = re.compile(r"^cpp/tests/|/tests/|_test\.(cpp|cc|h|hpp)$")
QUALIFIERS = r"^[ \t]*(?:\[\[nodiscard\]\]\s*)?(?:(?:static|inline|constexpr|virtual|friend)\s+)*"
UINT32_FUNCTION = re.compile(QUALIFIERS + r"(?:std::)?uint32_t\s+((?:\w+::)*\w+)\s*\(", re.M)
ANY_FUNCTION = re.compile(QUALIFIERS + r"((?:const\s+)?[A-Za-z_][\w:]*(?:<[^;{}()]*>)?(?:\s*[&*]+)?)\s+((?:\w+::)*\w+)\s*\(", re.M)
# 不算撞名的「返回类型」:void 的结果没法拿来判;其余是语句关键字,不是类型
NOT_A_CLASH = {"uint32_t", "std::uint32_t", "void", "return", "else", "case", "co_return", "co_await", "throw", "new", "delete"}
LAMBDA = re.compile(r"\]\s*(?:\((?:[^()]|\([^()]*\))*\))?\s*(?:mutable\s*)?(?:noexcept\s*)?(?:->[^{};]*)?\{")
CALL = re.compile(r"\b(?:(\w+)::)?(\w+)\s*\(")
FORWARDED_CALL = re.compile(r"(?:[\w.:]|->)*?" + CALL.pattern)
ZERO = r"0[uUlL]*(?![\w.])"
ZERO_CONSTANT = re.compile(r"\b(?:constexpr|const)\s+(?:static\s+)?(?:(?:std::)?u?int\w*|unsigned|auto)\s+(k\w+)\s*(?:=\s*|\{\s*)" + ZERO + r"\s*\}?\s*;")
TIP_COLUMN = re.compile(r"\b(\w+) = \d+ \[[^\]]*\(cfg_tip_ref\) = true")
RESULT = "TIP_RESULT"  # 判断写法时代替整个调用表达式

# (路径, 函数名) -> (条数, 原因)。条数与实际不一致就判红:多了改代码,少了删登记。
ALLOWED = {
    ("cpp/libs/services/scene/player/system/player_skill.cpp", "StopTipOf"):
        (1, "回的是可选字段 stop_tip_id 的取值,0 = 按请求次数全部修成、没有停止原因(proto/scene/player_skill.proto),不是成功码"),
    ("cpp/nodes/battle/logic/battle_room_manager.cpp", "ValidateActorAction"):
        (1, "已经判过 != kSuccess 之后的兜底:校验码有的来自配置表的格子,万一是 0 就改回 kInvalidParameter,免得客户端读成「没有错误」"),
}


def tip_constants():
    """返回 (值非 0 的 tip 常量名, 值为 0 的占位名)。"""
    tips, placeholders = set(), set()
    for header in sorted(TIP_HEADER_DIR.glob("*_error_tip.pb.h")):
        for name, value in re.findall(r"^\s+(k\w+) = (\d+),?\s*$", header.read_text(encoding="utf-8"), re.M):
            (placeholders if value == "0" else tips).add(name)
    return tips, placeholders


def tip_columns():
    """返回配置表里存 tip 码的列名。"""
    return {name for schema in SCHEMA_DIR.glob("*_table.proto") for name in TIP_COLUMN.findall(schema.read_text(encoding="utf-8"))}


def blank_comments_and_literals(text):
    """注释、字符串、字符字面量的内容换成空白(换行保留),行号不变;先去掉数字分隔符,免得 86'400'000 被当成字符字面量。"""
    text = re.sub(r"(?<=[0-9])'(?=[0-9a-fA-F])", " ", text)

    def blank(match):
        body = match.group(0)
        if body[0] in "\"'":
            return body[0] + re.sub(r"[^\n]", " ", body[1:-1]) + body[0]
        return re.sub(r"[^\n]", " ", body)
    return re.sub(r"//[^\n]*|/\*.*?\*/|\"(?:[^\"\\\n]|\\.)*\"|'(?:[^'\\\n]|\\.)*'", blank, text, flags=re.S)


def zeros_spelled_out(code, zero_names):
    """值为 0 的具名常量(连同类名、命名空间前缀)换成字面 0:后面的检查只认 0 一种写法。"""
    used = sorted(zero_names & set(re.findall(r"\bk\w+", code)))
    return re.sub(rf"(?:\b\w+::|::)*\b(?:{'|'.join(used)})\b", "0", code) if used else code


def sources():
    """逐个给出 (仓库相对路径, 是不是用例, 去掉注释与字面量的源码)。"""
    for directory in ("cpp/libs", "cpp/nodes", "cpp/tests"):
        for path in sorted((REPO / directory).rglob("*")):
            relative = path.relative_to(REPO).as_posix()
            if path.suffix in (".h", ".hpp", ".cpp", ".cc") and not BUILD_DIR.search(relative):
                yield (relative, TEST_SOURCE.search(relative) is not None,
                       blank_comments_and_literals(path.read_text(encoding="utf-8", errors="replace")))


def line_at(code, position):
    return code.count("\n", 0, position) + 1


def closing(code, index, pair, depth=0):
    """从 index 往后找配平的右括号。depth=1 表示 index 已经在括号里面,找的是包住它的那一个。"""
    for bracket in re.compile(f"[{re.escape(pair)}]").finditer(code, index):
        depth += 1 if bracket.group() == pair[0] else -1
        if depth == 0:
            return bracket.start()
    return len(code)


def expression_start(code, index):
    """调用表达式从哪里开始:往前越过 room->engines[i].Get(). 这样的对象链。"""
    while index > 0:
        previous = code[index - 1]
        if previous in ")]":
            opening, depth = {")": "(", "]": "["}[previous], 0
            while index > 0:
                index -= 1
                depth += (code[index] == previous) - (code[index] == opening)
                if depth == 0:
                    break
        elif previous.isalnum() or previous in "_.:" or code[index - 2:index] == "->":
            index -= 2 if previous == ">" else 1
        else:
            break
    return index


def without_lambda_bodies(body):
    """lambda 体换成空白(长度不变):它的 return 属于 lambda。"""
    pieces, cursor = [], 0
    while (match := LAMBDA.search(body, cursor)) is not None:
        close = closing(body, match.end() - 1, "{}")
        pieces += [body[cursor:match.end()], re.sub(r"[^\n]", " ", body[match.end():close])]
        cursor = close
    return "".join(pieces) + body[cursor:]


def callables(code):
    """逐个给出 (名字, [(行号, return 表达式)], 自己的体):返回 uint32_t 的函数定义,以及全部 lambda(名字记作 lambda)。"""
    starts = [(match.end(), "lambda") for match in LAMBDA.finditer(code)]
    for match in UINT32_FUNCTION.finditer(code):
        close_paren = closing(code, match.end() - 1, "()")
        body_open = re.match(r"\s*(?:const\s*)?(?:noexcept\s*)?(?:override\s*)?(?:final\s*)?\{", code[close_paren + 1:close_paren + 80])
        if body_open is not None:  # 否则是声明
            starts.append((close_paren + 1 + body_open.end(), match.group(1)))
    for start, name in starts:
        body = without_lambda_bodies(code[start:closing(code, start, "{}", depth=1)])
        yield name, [(line_at(code, start + found.start()), " ".join(found.group(1).split()))
                     for found in re.finditer(r"\breturn\b([^;]*);", body)], body


def recognisable(tip_names, clashing):
    """凭哪些写法认得出对它们的调用:写明类名的全名,加上没有撞名的函数名。"""
    return {name for name in tip_names if "::" in name} | {name.split("::")[-1] for name in tip_names} - clashing


def is_tip_call(call, known):
    """call 是 CALL 或 FORWARDED_CALL 的匹配结果。"""
    return call is not None and (call.group(2) in known or f"{call.group(1)}::{call.group(2)}" in known)


def carries_tip(expression, body, tips, known):
    """return 表达式带出 tip 码:写着 tip 常量(只拿来比较的不算),或是返回 tip 码的函数的结果,或是存着这种结果的变量。"""
    if tips & set(re.findall(r"\bk\w+", re.sub(r"[=!]=\s*(?:::)?k\w+|\bk\w+\s*[=!]=", "", expression))):
        return True
    values = [expression] + (re.findall(rf"\b{expression}\s*=(?!=)\s*([^;]*)", body) if expression.isidentifier() else [])
    return any(is_tip_call(FORWARDED_CALL.match(value), known) for value in values)


def tip_function_names(functions, tips, clashing):
    """functions 是 callables() 的结果。返回返回 tip 码的函数名;转发别人结果的函数一层层补进来,直到不再增加。"""
    names, size = set(), -1
    while size != len(names):
        size, known = len(names), recognisable(names, clashing)
        names |= {name for name, returns, body in functions if name != "lambda" and name not in names
                  and any(carries_tip(expression, body, tips, known) for _, expression in returns)}
    return names


def zero_returns(functions, tips, tip_names, clashing):
    """返回 [(行号, 函数名, 说明)]:返回 tip 码的函数与 lambda 里,值(或三目运算的一个分支)是 0 的 return。"""
    is_zero = re.compile(rf"(?:^|\?|(?<!:):(?!:))\s*{ZERO}\s*(?=$|:(?!:))")
    known = recognisable(tip_names, clashing)
    return [(line, name, f"returns `{expression}`") for name, returns, body in functions
            if (any(carries_tip(expression, body, tips, known) for _, expression in returns) if name == "lambda" else name in tip_names)
            for line, expression in returns if is_zero.search(expression)]


def unchecked_table_cells(functions, tip_names, columns):
    """返回 [(行号, 函数名, 说明)]:返回 tip 码的函数把配置表的 tip 格子原样 return 出去。"""
    cell = re.compile(rf"(?:->|\.)(?:{'|'.join(sorted(columns))})\([^()]*\)$")
    return [(line, name, f"returns the table cell `{expression}` unchecked") for name, returns, _ in functions if name in tip_names
            for line, expression in returns if cell.search(expression)]


@lru_cache(maxsize=None)
def judged_as_zero_or_bool(name):
    """name 的值被拿去和 0 比,或当布尔用(只有 0 才算假,kSuccess 会被当成真)。"""
    return re.compile(rf"\b{name}\s*[=!]=\s*{ZERO}|(?<![\w.]){ZERO}\s*[=!]=\s*{name}\b|!\s*{name}\b"
                      rf"|(?:\b(?:if|while)\s*\(|;|&&|\|\|)\s*{name}\s*(?:\)|&&|\|\|)|\b{name}\s*(?:&&|\|\||\?)"
                      rf"|\b(?:EXPECT|ASSERT)_(?:EQ|NE)\s*\(\s*(?:{name}\s*,\s*{ZERO}|{ZERO}\s*,\s*{name}\b)"
                      rf"|\b(?:EXPECT|ASSERT)_(?:TRUE|FALSE)\s*\(\s*{name}\s*\)")


def clashing_names(code):
    """声明成返回别的类型的函数名(不含 uint32_t 与 void)。"""
    return {match.group(2).split("::")[-1] for match in ANY_FUNCTION.finditer(code)
            if " ".join(match.group(1).split()) not in NOT_A_CLASH}


def zero_judged_calls(code, tip_names, clashing):
    """返回 [(行号, 函数名, 说明)]:调用返回 tip 码的函数,结果或接住它的变量被当成「0 = 成功」来判。"""
    known, found = recognisable(tip_names, clashing), []
    for call in CALL.finditer(code):
        if not is_tip_call(call, known):
            continue
        start, end = expression_start(code, call.start()), closing(code, call.end() - 1, "()") + 1
        before = code[max(0, start - 80):start]
        judged = judged_as_zero_or_bool(RESULT).search(before + RESULT + code[end:end + 80])
        if judged is None and (assigned := re.search(r"\b(\w+)\s*=\s*$", before)) is not None:
            variable, scope = assigned.group(1), code[end:closing(code, end, "{}", depth=1)]
            overwritten = re.search(rf"\b{variable}\s*=(?!=)", scope)
            judged = judged_as_zero_or_bool(variable).search(scope[:overwritten.start()] if overwritten else scope)
        if judged is not None:
            shown = " ".join(judged.group(0).replace(RESULT, call.group(2) + "(...)").split())
            found.append((line_at(code, call.start()), call.group(2), f"result is judged against 0: `{shown}`"))
    return found


def replies_decided_by_zero(code):
    """返回 [(行号, 形参名, 说明)]:按「uint32_t 形参 != 0」决定写不写应答 error_message 的函数与 lambda。"""
    written = re.compile(r"\bif\s*\(\s*(\w+)\s*!=\s*" + ZERO + r"\s*\)\s*\{?\s*[\w.>()*-]*error_message\(\)\s*->\s*set_id\(\s*\1\s*\)")
    return [(line_at(code, match.start()), match.group(1), "decides the reply's error_message by `!= 0`") for match in written.finditer(code)
            if re.search(rf"[(,]\s*(?:const\s+)?(?:std::)?uint32_t\s+(?:const\s+)?{match.group(1)}\s*[,)=]", code[max(0, match.start() - 800):match.start()])]


def problems_against_allowed(findings, allowed):
    """findings 是 [(路径, 行号, 函数名, 说明)]。超出登记条数的逐条报出;登记了却找不到那么多条的,要求删登记。"""
    places = {}
    for path, line, name, what in findings:
        places.setdefault((path, name), []).append(f"{path}:{line}: {name} {what}")
    problems = [place for key, found in sorted(places.items()) if len(found) > allowed.get(key, (0, ""))[0] for place in found]
    return problems + [f"{path}: {name} is registered in ALLOWED x{count} but found x{len(places.get((path, name), []))}; shrink ALLOWED"
                       for (path, name), (count, _) in sorted(allowed.items()) if len(places.get((path, name), [])) < count]


class TipSuccessCodeTest(unittest.TestCase):
    TIPS = {"kSuccess", "kInvalidParameter"}
    ZERO_NAMES = {"kCommon_errorOK", "kTravelAccepted"}

    def assertZeroReturns(self, code, expected, clashing=frozenset()):
        functions = list(callables(zeros_spelled_out(blank_comments_and_literals(code), self.ZERO_NAMES)))
        names = tip_function_names(functions, self.TIPS, clashing)
        found = zero_returns(functions, self.TIPS, names, clashing)
        self.assertEqual([(line, name) for line, name, _ in found], expected)

    def assertJudgedCalls(self, code, expected, clashing=frozenset()):
        code = zeros_spelled_out(blank_comments_and_literals(code), self.ZERO_NAMES)
        found = zero_judged_calls(code, {"Engine::SetAuto", "MissionSystem::Initialize"}, clashing)
        self.assertEqual([(line, name) for line, name, _ in found], expected, code)

    def test_zero_success_in_tip_functions_is_reported(self):
        self.assertZeroReturns("uint32_t E::SetAuto(uint64_t id) {\n    if (id == 0) return kInvalidParameter;\n    return 0;\n}",
                               [(3, "E::SetAuto")])
        self.assertZeroReturns("uint32_t Vote(bool agree) const { if (!agree) { return 0u; } return kSuccess; }", [(1, "Vote")])
        self.assertZeroReturns("uint32_t Ping(bool ok) { return ok ? ::kCommon_errorOK : ::kInvalidParameter; }", [(1, "Ping")])
        self.assertZeroReturns("uint32_t Prep(bool bad) {\n    return bad\n        ? kInvalidParameter\n        : 0u;\n}", [(2, "Prep")])
        # 0 藏在具名常量后面
        self.assertZeroReturns("uint32_t Travel(bool bad) {\n    if (bad) return kInvalidParameter;\n    return Lifecycle::kTravelAccepted;\n}",
                               [(3, "Travel")])
        # 数字分隔符、字符字面量和注释里的 } 不许把函数体提前截断,否则后面的 return 0 就漏了
        self.assertZeroReturns("uint32_t F(uint64_t ms, char c) {\n    if (ms > 300'000 && c == '}') return kInvalidParameter;  // }\n"
                               "    return 0;\n}", [(3, "F")])
        # 同名重载不许后一个盖掉前一个
        self.assertZeroReturns("uint32_t Gate(int a) { return a ? kInvalidParameter : 0; }\n"
                               "uint32_t Gate(bool b) { return b ? kInvalidParameter : kSuccess; }", [(1, "Gate")])
        # 自己不写 tip 常量、只转发结果的函数,和 lambda,同样算
        self.assertZeroReturns("uint32_t Check(int a) { return a ? kInvalidParameter : kSuccess; }\n"
                               "uint32_t Gate(int a) { if (a > 9) return 0; const uint32_t tip = Check(a); return tip; }\n"
                               "uint32_t Entry(S& s) { return s.on ? 0 : 0; }\n"
                               "uint32_t Outer(S& s) { if (s.off) return 0; return s.gate->Gate(1); }", [(2, "Gate"), (4, "Outer")])
        self.assertZeroReturns("void F() { const auto check = [&](int a) { if (a) return kInvalidParameter; return 0; }; }", [(1, "lambda")])
        # 转发时撞名的只认写明类名的:ids.Get(i) 是 protobuf 的取元素,不是 LoadoutSystem::Get
        self.assertZeroReturns("uint32_t LoadoutSystem::Get(int a) { return a ? kInvalidParameter : kSuccess; }\n"
                               "uint32_t NextId() { if (i >= n) return 0; return ids.Get(i); }\n"
                               "uint32_t Entry(int a) { if (a > 9) return 0; return LoadoutSystem::Get(a); }", [(3, "Entry")], clashing={"Get"})

    def test_named_zero_constants_are_collected(self):
        code = ("static constexpr uint32_t kTravelAccepted = 0;\ninline constexpr uint32_t kNone{0u};\nconst int kOk = 0;\n"
                "constexpr uint32_t kFive = 5;\nconstexpr double kRate = 0.5;\nconstexpr uint32_t kMask = 0x10;\nuint32_t kept = 0;")
        self.assertEqual(ZERO_CONSTANT.findall(code), ["kTravelAccepted", "kNone", "kOk"])

    def test_counts_comments_and_comparisons_are_not_tip_returns(self):
        self.assertZeroReturns("uint32_t NextSlot(uint32_t team) const { if (team > 1) return 0; return count; }", [])
        self.assertZeroReturns("uint32_t Check() { const auto n = std::count_if(v.begin(), v.end(), [](int x) { return 0; });\n"
                               "    return n > 0 ? kSuccess : kInvalidParameter; }", [])
        self.assertZeroReturns("uint32_t Check() {\n    // return 0u;\n    LOG << \"return 0;\";\n    return kSuccess;\n}", [])
        self.assertZeroReturns("uint32_t SetAuto(uint64_t id);\nuint32_t Rank() const { return x == 0 ? kSuccess : kInvalidParameter; }", [])
        self.assertZeroReturns("uint32_t Pick() { return ok ? ns::kInvalidParameter : std::max(0u, kSuccess); }", [])
        self.assertZeroReturns("uint32_t Steps() { return Check() == kSuccess ? steps : 0; }", [])

    def test_callers_that_judge_the_result_against_zero_are_reported(self):
        for code in ("if (room->engine.SetAuto(id) != 0) return;",
                     "if (0u == engines[i].SetAuto(id)) return;",
                     "if (engine.SetAuto(id)) return;",
                     "const bool ok = ready && !engine.SetAuto(id);",
                     "return engine.SetAuto(f(id), 1) ? 1 : 2;",
                     "if (const auto err = engine.SetAuto(id); err != 0) return err;",
                     "if (const auto err = engine.SetAuto(id); err) return err;",
                     "EXPECT_EQ(engine.SetAuto(id), 0u);",
                     "ASSERT_NE(0, Engine::SetAuto(id));",
                     "if (const auto tip = engine.SetAuto(id); tip != Lifecycle::kTravelAccepted) return;",
                     "EXPECT_EQ(engine.SetAuto(id), Lifecycle::kTravelAccepted);",
                     "EXPECT_FALSE(engine.SetAuto(id));"):
            self.assertJudgedCalls(code, [(1, "SetAuto")])
        self.assertJudgedCalls("uint32_t err = 0;\nerr = engine.SetAuto(\n    id);\nLOG << id;\nif (!err) { return; }", [(2, "SetAuto")])
        # 名字在别处还返回别的类型:只认写明类名的调用
        self.assertJudgedCalls("if (!engine.Initialize(r)) return;\nif (MissionSystem::Initialize(p) != 0) return;",
                               [(2, "Initialize")], clashing={"Initialize"})
        self.assertEqual(clashing_names("bool Engine::Initialize(const R& r);\nvoid Handler::Reset(int a) {\nuint32_t Next();\n"
                                        "    return Check(a);\nconst Row* Find(int id);"), {"Initialize", "Find"})

    def test_callers_that_compare_with_k_success_are_allowed(self):
        for code in ("if (engine.SetAuto(id) != kSuccess) return;",
                     "if (const auto err = engine.SetAuto(id); err != kSuccess && count != 0) return err;",
                     "const auto err = engine.SetAuto(id);\nerr = Other();\nif (err != 0) return;",
                     "{ const auto err = engine.SetAuto(id); Use(err); }\nif (err != 0) return;",
                     "EXPECT_EQ(engine.SetAuto(id), kSuccess);\nEXPECT_EQ(reply.error_message().id(), 0u);",
                     "response.set_code(engine.SetAuto(0));\nif (steps == 0) return;"):
            self.assertJudgedCalls(code, [])

    def test_replies_decided_by_a_zero_parameter_are_reported(self):
        finish = "const auto finish = [&](uint32_t tip) {\n    if (tip != %s) { response.mutable_error_message()->set_id(tip); }\n};"
        self.assertEqual([(line, name) for line, name, _ in replies_decided_by_zero(finish % "0")], [(2, "tip")])
        self.assertEqual(replies_decided_by_zero(finish % "kSuccess"), [])
        self.assertEqual(replies_decided_by_zero("const auto tip = reply.error_message().id();\n"
                                                 "if (tip != 0) response.mutable_error_message()->set_id(tip);"), [])

    def test_table_cells_returned_unchecked_are_reported(self):
        functions = list(callables("uint32_t Can(int i) { if (i > 5) return kInvalidParameter; return row->skill_type(i); }\n"
                                   "uint32_t Checked(int i) { const uint32_t tip = row->skill_type(i);\n"
                                   "    return tip == 0 ? kInvalidParameter : tip; }"))
        found = unchecked_table_cells(functions, {"Can", "Checked"}, {"skill_type", "state_tip"})
        self.assertEqual([(line, name) for line, name, _ in found], [(1, "Can")])

    def test_allowed_entries_must_match_the_found_count(self):
        allowed = {("a.cpp", "StopTipOf"): (1, "")}
        stop = ("a.cpp", 3, "StopTipOf", "returns `0`")
        self.assertEqual(problems_against_allowed([stop], allowed), [])
        self.assertEqual(problems_against_allowed([stop, ("a.cpp", 9, "StopTipOf", "returns `0u`")], allowed),
                         ["a.cpp:3: StopTipOf returns `0`", "a.cpp:9: StopTipOf returns `0u`"])
        self.assertEqual(problems_against_allowed([("b.cpp", 5, "StopTipOf", "returns `0`")], allowed),
                         ["b.cpp:5: StopTipOf returns `0`",
                          "a.cpp: StopTipOf is registered in ALLOWED x1 but found x0; shrink ALLOWED"])

    def test_repository_uses_k_success_as_the_only_success_code(self):
        tips, placeholders = tip_constants()
        self.assertTrue({"kSuccess", "kInvalidParameter"} <= tips and "kCommon_errorOK" in placeholders,
                        f"no tip enums parsed from {TIP_HEADER_DIR}; fix this script before trusting a green run")
        columns = tip_columns()
        self.assertTrue({"skill_type", "state_tip"} <= columns,
                        f"no tip columns parsed from {SCHEMA_DIR}; fix this script before trusting a green run")
        files = list(sources())
        zero_names = (placeholders | {name for _, _, code in files for name in ZERO_CONSTANT.findall(code)}) - tips
        files = [(path, is_test, zeros_spelled_out(code, zero_names)) for path, is_test, code in files]
        clashing = set().union(*(clashing_names(code) for _, _, code in files))
        functions = {path: list(callables(code)) for path, is_test, code in files if not is_test}
        tip_names = tip_function_names([function for own in functions.values() for function in own], tips, clashing)
        expected = {"TurnBattleEngine::" + name for name in
                    ("ValidateAction", "SetActorAuto", "SubmitSurrenderVote", "UpdateBattlePrep", "SubmitBattlePing")}
        expected |= {"CheckSkillWritable", "EnterGameRoleSwitchRejectTip", "LoginTransitionRejectTip",
                     "PlayerLifecycleSystem::RequestZoneTravel", "PlayerLifecycleSystem::StartTravelHandoff"}
        self.assertTrue(expected <= tip_names, f"scanner no longer recognises {sorted(expected - tip_names)}: "
                        "renamed or removed (update this list), or this script broke; fix it before trusting a green run")
        findings = [(path, *found) for path, own in functions.items()
                    for found in zero_returns(own, tips, tip_names, clashing)]
        findings += [(path, *found) for path, own in functions.items() for found in unchecked_table_cells(own, tip_names, columns)]
        findings += [(path, *found) for path, _, code in files for found in zero_judged_calls(code, tip_names, clashing)]
        findings += [(path, *found) for path, is_test, code in files if not is_test for found in replies_decided_by_zero(code)]
        self.assertEqual(problems_against_allowed(findings, ALLOWED), [],
                         "kSuccess is the only success code: return it and compare with it, never with 0; see this file's header")


if __name__ == "__main__":
    unittest.main()
