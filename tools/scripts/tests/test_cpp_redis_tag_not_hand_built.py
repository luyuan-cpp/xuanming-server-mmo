"""C++ 里的 Redis hash tag 只许由 redis_slot.h 的函数拼;只读源码,不编译、不运行服务。

控制集群的句柄只收登记过的 tag 形状 {<族前缀>:<身份>}(redis_slot.h 的 ControlFamily),别的 tag 在本地就被拒,根本发不到 Redis。
单测的内存替身绕过了路由层,看不出来。2026-12-25 查出五行幻境两张周榜从写下那天起就手拼了 "wuxing:realm:lb:{" + 周次 + "}":
线上每一次读写都被拒,榜单只活在本进程内存里,换场景、重启就没了,用例却一直是绿的。

守卫:cpp/libs 与 cpp/nodes 里
- 字符串拼接出来的 tag("...{" + 身份)一律不许,redis_slot.h 自己除外;
- 格式串里的 tag("...:{%llu}...")只许玩家域已有的那几个(身份就是 player_id),登记在 PLAYER_TAG_FORMATS。

红了:控制集群的键用 redis_slot::ControlTag(族, 身份),要新族就先在 redis_slot.h 与 go/shared/redisslot/control_keys.go 同序登记;
玩家域的键用 redis_slot::PlayerTag / PlayerIndexTag。

运行(仓库根目录):python -X utf8 -B tools/scripts/tests/test_cpp_redis_tag_not_hand_built.py -v
"""

from pathlib import Path
import re
import subprocess
import unittest


REPO = Path(__file__).resolve().parents[3]
TAG_HELPERS = "cpp/libs/engine/infra/storage/redis_cluster/redis_slot.h"
PLAYER_TAG_FORMATS = {
    ("cpp/libs/services/scene/battle/system/battle_lock_rules.h", "battle:lock:{%llu}"),
    ("cpp/libs/services/scene/battle/system/battle_lock_rules.h", "battle:ctx:{%llu}"),
    ("cpp/libs/services/scene/player/system/player_landing.h", "player:{%llu}:sync_digest"),
}
COMMENT = re.compile(r"/\*.*?\*/|//[^\n]*", re.S)
# "wuxing:realm:lb:{" + std::to_string(weekKey)、std::string("k:{").append(...)
CONCATENATED = re.compile(r'"((?:[^"\\\n]|\\.)*\{)"\s*(?:\+|\)\s*(?:\+|\.append\b))')
# "battle:lock:{%llu}"
FORMATTED = re.compile(r'"([^"\\\n]*:\{%[^"\\\n]*\}[^"\\\n]*)"')


def hand_built_tags(source_text):
    """(行号, 字面量) 列表;前一半是拼接出来的,后一半是格式串。"""
    text = COMMENT.sub(lambda m: "\n" * m.group().count("\n"), source_text)
    return [[(text.count("\n", 0, m.start()) + 1, m.group(1)) for m in pattern.finditer(text)]
            for pattern in (CONCATENATED, FORMATTED)]


class RecognitionTest(unittest.TestCase):
    def test_finds_concatenated_and_formatted_tags(self):
        concatenated, formatted = hand_built_tags('''
            // "old:{" + id + "}"
            return "wuxing:realm:lb:{" + std::to_string(weekKey) + "}:self";
            return std::string("k:{").append(id);
            constexpr char kFmt[] = "battle:lock:{%llu}";
            LOG_INFO << "state {" << n << "}";
        ''')
        self.assertEqual([(3, "wuxing:realm:lb:{"), (4, "k:{")], concatenated)
        self.assertEqual([(5, "battle:lock:{%llu}")], formatted)


class RedisTagNotHandBuiltTest(unittest.TestCase):
    def test_tags_come_from_the_shared_helpers(self):
        listed = subprocess.run(
            ["git", "ls-files", "-z", "-c", "-o", "--exclude-standard", "--",
             "cpp/libs/*.cpp", "cpp/libs/*.h", "cpp/nodes/*.cpp", "cpp/nodes/*.h"],
            cwd=REPO, capture_output=True, check=True).stdout.decode("utf-8").split("\0")
        concatenated, formatted, helper_tags = [], set(), 0
        for path in filter(None, listed):
            file = REPO / path
            if not file.is_file():
                continue
            built, fmts = hand_built_tags(file.read_text(encoding="utf-8", errors="replace"))
            if path == TAG_HELPERS:
                helper_tags = len(built)
            else:
                concatenated += [f"{path}:{line} {literal}" for line, literal in built]
            formatted |= {(path, literal) for _, literal in fmts}
        # 防止识别规则失灵、什么都没扫到还绿着
        self.assertGreater(helper_tags, 0)
        self.assertEqual([], concatenated, "build the tag with redis_slot::ControlTag / PlayerTag; see the file header")
        self.assertEqual(PLAYER_TAG_FORMATS, formatted, "register player_id formats only; see the file header")


if __name__ == "__main__":
    unittest.main()
