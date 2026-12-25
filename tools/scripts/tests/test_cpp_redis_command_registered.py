"""C++ 交给 Redis 集群客户端的命令必须在路由登记表里;只读源码,不编译、不运行服务。

redis_command_route.cpp 的 kCommandKeySpecs 是白名单:没登记的命令在本地就被拒(RouteRejectReason::kUnknownCommand),
根本发不到 Redis。单测的内存替身绕过了路由层,看不出来。2026-12-25 查出代工摊位的 HDEL、口碑台账的 HINCRBY 从写下那天起
就没登记过:线上撤摊位永远撤不掉、离线宗师的口碑一单都记不进去。

守卫:cpp/libs 与 cpp/nodes 里经集群客户端(tlsControlRedis / tlsPlayerRedis / RedisClusterClient)提交命令的源码,凡是
- 形如 "HSET %s %s %b" 的命令格式串(大写命令名开头、后面跟着格式符),
- 形如 constexpr char kMget[] = "MGET" 的命令名常量(参数数组提交时的 argv[0]),
命令名都要登记。识别靠正则,不是编译器:命令名运行时拼出来、或放进 std::string 的写法不在范围内,发现了就补进识别规则和自测。

红了:先想清楚这条命令的键在第几个参数,再到 kCommandKeySpecs 加一行,并补进 redis_cluster_logic_test.cpp 的路由用例。

运行(仓库根目录):python -X utf8 -B tools/scripts/tests/test_cpp_redis_command_registered.py -v
"""

from pathlib import Path
import re
import subprocess
import unittest


REPO = Path(__file__).resolve().parents[3]
ROUTE_TABLE = REPO / "cpp/libs/engine/infra/storage/redis_cluster/redis_command_route.cpp"
CLUSTER_CLIENT = re.compile(r"\b(?:tlsControlRedis|tlsPlayerRedis|RedisClusterClient)\b")
SUBMITS_COMMAND = re.compile(r"(?:\.|->)\s*command(?:ForKey|Argv)?\s*\(")
COMMENT = re.compile(r"/\*.*?\*/|//[^\n]*", re.S)
# "HSET %s ..."、"SCRIPT LOAD %s":大写命令名(可带一个大写子命令),空格,格式符
COMMAND_FORMAT = re.compile(r'"([A-Z]{2,})(?: [A-Z]+)? %')
# constexpr char kMget[] = "MGET";
COMMAND_NAME_CONSTANT = re.compile(r'\bconstexpr\s+char\s+k\w+\[\]\s*=\s*"([A-Z]{2,})"')


def registered_commands(route_table_text):
    return set(re.findall(r'\{"([A-Z]+)", KeyLayout::', route_table_text))


def commands_used(source_text):
    """源码里出现的命令名 -> 首次出现的行号。没经集群客户端提交命令的文件不看。"""
    if not CLUSTER_CLIENT.search(source_text) or not SUBMITS_COMMAND.search(source_text):
        return {}
    text = COMMENT.sub(lambda m: "\n" * m.group().count("\n"), source_text)
    used = {}
    for pattern in (COMMAND_FORMAT, COMMAND_NAME_CONSTANT):
        for match in pattern.finditer(text):
            used.setdefault(match.group(1), text.count("\n", 0, match.start()) + 1)
    return used


class RecognitionTest(unittest.TestCase):
    def test_reads_format_strings_and_name_constants(self):
        source = '''
            // tlsControlRedis.command(cb, "FLUSHALL %s");
            tlsControlRedis.command(cb, flag ? "HSETNX %s %s %b" : "HSET %s %s %b", key.c_str());
            tlsPlayerRedis.command(cb, "SCRIPT LOAD %s", lua);
            static constexpr char kMget[] = "MGET";
            LOG_WARN << "EVAL failed: " << reason;
        '''
        self.assertEqual({"HSETNX", "HSET", "SCRIPT", "MGET"}, set(commands_used(source)))

    def test_ignores_files_that_submit_nothing_through_the_cluster_client(self):
        self.assertEqual({}, commands_used('hiredis->command(cb, "SUBSCRIBE %s", channel);'))
        self.assertEqual({}, commands_used('tlsControlRedis.Shutdown(); std::printf("FATAL %s", reason);'))


class RedisCommandRegisteredTest(unittest.TestCase):
    def test_every_command_sent_through_the_cluster_client_is_registered(self):
        registered = registered_commands(ROUTE_TABLE.read_text(encoding="utf-8"))
        listed = subprocess.run(
            ["git", "ls-files", "-z", "-c", "-o", "--exclude-standard", "--",
             "cpp/libs/*.cpp", "cpp/libs/*.h", "cpp/nodes/*.cpp", "cpp/nodes/*.h"],
            cwd=REPO, capture_output=True, check=True).stdout.decode("utf-8").split("\0")
        used, unregistered = set(), []
        for path in filter(None, listed):
            file = REPO / path
            if not file.is_file():
                continue
            for command, line in commands_used(file.read_text(encoding="utf-8", errors="replace")).items():
                used.add(command)
                if command not in registered:
                    unregistered.append(f"{path}:{line} {command}")
        # 防止识别规则失灵、什么都没扫到还绿着
        self.assertLessEqual({"EVAL", "GET", "HDEL", "HGETALL", "HINCRBY", "MGET", "SPUBLISH"}, used)
        self.assertEqual([], sorted(unregistered), "these commands are rejected before reaching Redis; see the file header")


if __name__ == "__main__":
    unittest.main()
