"""直连 Go 服务的 gRPC 选点不许只认 READY(规则见 docs/design/grpc-muduo-transport.md §19);只读源码,不编译、不运行服务。

Go 服务端按连接寿命换连接(go/shared/grpckeepalive:MaxConnectionAge 15min,grpc-go 加 ±10% 抖动,到点发 GOAWAY max_age),
muduo_grpc 通道随即回 IDLE,没有排队调用就不重连。只认 READY 的选点在那一刻一个都挑不到,换连接后的第一次调用就没发出去
(2026-12-11 在 player_store 上查实,player-save-direct-commit.md §5.2)。选点一律经 SendableGrpcNodes(node_utils.h):
有 READY 只挑 READY,没有再挑 IDLE / CONNECTING(调用排在通道上连上即发),TRANSIENT_FAILURE / SHUTDOWN 不挑。

守卫:cpp/libs 与 cpp/nodes 的生产源码里,拿 `ConnectivityState::kReady` 做 `==` / `!=` 比较就算一处只认 READY 的选点。
- switch 的 `case ...::kReady:` 不算(分级选点就是这么写的);别的枚举的 kReady(ChannelLinkEvent、SelectionTier)不算;
- 注释、字符串、原始字符串、字符字面量先等长替换成空白,行号不变;
- 不扫 muduo_grpc 通道自身的实现(它比较的是自己的状态,不是选点)、生成代码与测试目录。
例外(ALLOWED_FILES):要分清「没发出去」与「结果未知」的调用方可以只认 READY,写明理由登记在这里;登记了却不再比较的文件
算过期登记,同样报错。
识别靠正则,不是编译器:把比较藏进别名枚举、辅助函数或宏的写法不在守卫范围内,靠评审;发现漏网的写法时把它补进识别规则
和下面的自测用例。

运行(仓库根目录):python -X utf8 -B tools/scripts/tests/test_cpp_grpc_ready_only_pick.py -v
"""

from pathlib import Path
import re
import unittest


REPO = Path(__file__).resolve().parents[3]
SCAN_ROOTS = ("cpp/libs", "cpp/nodes")
SOURCE_SUFFIXES = {".h", ".hpp", ".cpp", ".cc"}
SKIPPED_PARTS = {"build", "Debug", "Release", "x64", "CMakeFiles", "generated", "tests"}
# 通道自身的实现:比较的是自己的连接状态,不是给调用挑节点
SKIPPED_PREFIXES = ("cpp/libs/engine/muduo_grpc/",)

# 允许只认 READY 的文件 → 理由(英文,会出现在诊断里)。
ALLOWED_FILES = {
    "cpp/libs/services/scene/player/system/player_store_client.cpp":
        "player saves must tell 'not sent' from 'outcome unknown' (docs/design/player-save-direct-commit.md §5.2)",
}

# 可带命名空间限定(muduo_grpc::、::muduo_grpc::)的 ConnectivityState::kReady
READY_STATE = r"(?:(?:\b[A-Za-z_]\w*)?\s*::\s*)*\bConnectivityState\s*::\s*kReady\b"
READY_COMPARISON = re.compile(r"[=!]=\s*" + READY_STATE + r"|" + READY_STATE + r"\s*[=!]=")
RAW_STRING_OPEN = re.compile(r'R"([^()\\\s]{0,16})\(')


def _blank(segment):
    # 等长换成空格、保留换行,偏移与行号不变
    return re.sub(r"[^\n]", " ", segment)


def _is_word_char(text, index):
    return 0 <= index < len(text) and (text[index].isalnum() or text[index] == "_")


def _quoted_end(text, start, quote):
    index = start + 1
    while index < len(text) and text[index] not in (quote, "\n"):
        index += 2 if text[index] == "\\" else 1
    return min(index + 1, len(text))


def strip_comments_and_literals(text):
    pieces = []
    index, length = 0, len(text)
    while index < length:
        end = None
        if text.startswith("//", index):
            end = text.find("\n", index)
            end = length if end < 0 else end
        elif text.startswith("/*", index):
            end = text.find("*/", index + 2)
            end = length if end < 0 else end + 2
        elif text.startswith('R"', index) and not _is_word_char(text, index - 1):
            opened = RAW_STRING_OPEN.match(text, index)
            if opened:
                close = ")" + opened.group(1) + '"'
                end = text.find(close, opened.end())
                end = length if end < 0 else end + len(close)
        elif text[index] == '"':
            end = _quoted_end(text, index, '"')
        elif text[index] == "'" and not _is_word_char(text, index - 1):
            # 前面紧挨着字母或数字的是数字分隔符(1'000'000),不是字符字面量
            end = _quoted_end(text, index, "'")
        if end is None:
            pieces.append(text[index])
            index += 1
        else:
            pieces.append(_blank(text[index:end]))
            index = end
    return "".join(pieces)


def ready_comparison_lines(text):
    """返回源码里拿 ConnectivityState::kReady 做相等 / 不等比较的行号(去重、升序)。"""
    code = strip_comments_and_literals(text)
    return sorted({code.count("\n", 0, match.start()) + 1 for match in READY_COMPARISON.finditer(code)})


def scan_source(relative_path, text):
    """返回 (行号, 原因) 列表;relative_path 用仓库内的正斜杠路径。诊断文案按 AGENTS.md §2 用英文。"""
    lines = ready_comparison_lines(text)
    if relative_path in ALLOWED_FILES:
        if not lines:
            return [(1, "stale ALLOWED_FILES entry: this file no longer compares against ConnectivityState::kReady; "
                        "remove it from ALLOWED_FILES")]
        return []
    return [
        (line, "READY-only gRPC node pick: after a Go server rotates the connection (GOAWAY max_age) the channel is "
               "IDLE and the first call is never sent; pick with SendableGrpcNodes (network/node_utils.h), or register "
               "the file in ALLOWED_FILES with the reason it must tell 'not sent' from 'outcome unknown'")
        for line in lines
    ]


def production_sources():
    for root in SCAN_ROOTS:
        for path in sorted((REPO / root).rglob("*")):
            if not path.is_file() or path.suffix not in SOURCE_SUFFIXES:
                continue
            relative = path.relative_to(REPO)
            if any(part in SKIPPED_PARTS or part.startswith(".build") for part in relative.parts):
                continue
            relative_path = relative.as_posix()
            if relative_path.startswith(SKIPPED_PREFIXES):
                continue
            # 个别第三方源码不是 UTF-8;替换解码只为不因编码报与本规则无关的错
            yield relative_path, path.read_text(encoding="utf-8-sig", errors="replace")


class ReadyOnlyPickDetectorTest(unittest.TestCase):
    """识别规则本身的用例:每条都是合成片段,不读仓库文件。"""

    OTHER = "cpp/libs/services/scene/player/system/example.cpp"
    STORE = "cpp/libs/services/scene/player/system/player_store_client.cpp"

    def test_ready_only_pick_is_reported(self):
        source = (
            "for (auto entity : registry.view<NodeInfo, MuduoGrpcChannelPtr>()) {\n"
            "    if (channel && channel->GetState(true) == muduo_grpc::ConnectivityState::kReady) return entity;\n"
            "}"
        )
        self.assertEqual([2], [line for line, _ in scan_source(self.OTHER, source)])

    def test_reversed_negated_and_wrapped_comparisons_are_reported(self):
        self.assertEqual([1], ready_comparison_lines("if (ConnectivityState::kReady != state) continue;"))
        self.assertEqual([1], ready_comparison_lines("ok = state == ::muduo_grpc::ConnectivityState :: kReady;"))
        self.assertEqual([2], ready_comparison_lines("if (channel->GetState(true)\n    == muduo_grpc::ConnectivityState::kReady) {}"))

    def test_switch_labels_and_other_enums_are_not_comparisons(self):
        source = (
            "switch (state) {\n"
            "case muduo_grpc::ConnectivityState::kReady: return SelectionTier::kReady;\n"
            "}\n"
            "if (event == muduo_grpc::ChannelLinkEvent::kReady) {}\n"
            "if (tier == SelectionTier::kReady) {}\n"
            "if (state != ConnectivityState::kShutdown) {}"
        )
        self.assertEqual([], ready_comparison_lines(source))

    def test_comments_and_literals_are_ignored(self):
        source = (
            "// channel->GetState(true) == muduo_grpc::ConnectivityState::kReady\n"
            "/* state == ConnectivityState::kReady */\n"
            'const char* text = "state == ConnectivityState::kReady";\n'
            'const char* raw = R"x(state == ConnectivityState::kReady)x";\n'
            "constexpr uint64_t kBig = 1'000'000;\n"
            "if (state == ConnectivityState::kReady) {}"
        )
        self.assertEqual([6], ready_comparison_lines(source))

    def test_allowed_file_passes_and_the_same_code_elsewhere_does_not(self):
        source = "if (channel->GetState(true) == muduo_grpc::ConnectivityState::kReady) return entity;"
        self.assertEqual([], scan_source(self.STORE, source))
        self.assertEqual(1, len(scan_source(self.OTHER, source)), "the exception belongs to its own file only")

    def test_stale_allowed_file_is_reported(self):
        self.assertEqual(1, len(scan_source(self.STORE, "const auto sendable = SendableGrpcNodes(registry);")))


class RepositoryReadyOnlyPickContractTest(unittest.TestCase):
    def test_allowed_files_still_exist(self):
        for relative_path in ALLOWED_FILES:
            with self.subTest(path=relative_path):
                self.assertTrue((REPO / relative_path).is_file(), "allowed file moved or deleted; update ALLOWED_FILES")

    def test_no_ready_only_grpc_node_pick_outside_the_allowed_files(self):
        sources = list(production_sources())
        self.assertGreater(len(sources), 100, "must scan all of cpp/libs and cpp/nodes, not a single directory")
        scanned = {relative_path for relative_path, _ in sources}
        for relative_path in ALLOWED_FILES:
            self.assertIn(relative_path, scanned, "an allowed file is skipped by the scan; the exception would go unchecked")
        problems = []
        for relative_path, text in sources:
            problems += [f"{relative_path}:{line}: {reason}" for line, reason in scan_source(relative_path, text)]
        self.assertEqual([], problems, "\n" + "\n".join(problems) + "\nSee docs/design/grpc-muduo-transport.md §19")


if __name__ == "__main__":
    unittest.main()
