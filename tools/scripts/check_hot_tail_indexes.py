#!/usr/bin/env python3
r"""末尾热点索引的静态守卫。规则与逐张表的结论见 docs/design/horizontal-scale-logical-db.md §8.7「其余几张照此办理」。

为什么有这个脚本:形状是「取值少的列(或者干脆没有)+ 时间」的索引,全服的写入永远落在每个取值那一段的末尾,TiDB 上就是一个 Region 扛着,
加节点分不开。2026-12-13 到 12-22 分四轮才把全仓的这种索引逐条定完。规则光写在文档里,下一个加表、加索引的人(多半是 AI)不会记得;
量小的时候又测不出来,只有全服同时写的时候才超。本脚本不编译、不连库,只读建表的文本。

判定(任意一条不满足就判红):
  1. 扫 proto/ 下每张表的主键、唯一键、普通索引,和 go/ 下非测试代码里手写的建表语句。一条键在第一个时间列之前没有一列能把写入打散
     (ID、片号、账号、哈希这类),就算这种形状,必须在 JUDGED 里登记,写明为什么可以留着。
  2. JUDGED 里登记了、扫描时却没有的,也红:索引已经改了或删了,登记要跟着删。

列是不是时间、能不能打散,按列名判(TIME_COLUMN、SCATTERING_COLUMN)。名字看不出来的,宁可报出来让人登记一条理由。

谁跑:CI 每次提交(.github/workflows/hot-tail-indexes.yml);改了表选项或建表语句的人在本机先跑一次,几秒。
红了怎么办:
  新加的索引    先问有没有读者,没有就别加。有,写入又随玩家操作涨:能分区就分区(各库的 table_placement.go),分不了就在最前面加片号列
                (workshard.ShardOf 写、workshard.SQLShardColumnFilter 或 AllShardsColumnFilter 读)。
  说得出上界    例外路径才写、运营操作才写、一个玩家只写一两次、服务自己控制节奏:在 JUDGED 登记一条,理由要写出上界从哪来。
                「量小」「低频」「以后再看」不算理由。
  列名误判      改 TIME_COLUMN 或 SCATTERING_COLUMN,并在单测里加一条。

用法:python3 tools/scripts/check_hot_tail_indexes.py [--root <仓库根>]
退出码:0 = 干净;1 = 有违规;2 = 用法或环境错误。
"""
from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

DESIGN = 'docs/design/horizontal-scale-logical-db.md'

# 时间类的列:时刻、期限、按天按周的周期键。
TIME_COLUMN = re.compile(r'(?:_ms|_at|_time|_until|_deadline|_ts|_day|_date|_ymd|period_key|week_key)$|^(?:created|updated|expires?)$')
# 能把写入打散的列:发号器的 ID、自然键的哈希、账号、片号。zone_id 也算:每个区的人数有上界,末尾数就是区数。
SCATTERING_COLUMN = re.compile(r'(?:_id|_id_low|_id_high|_hi|_lo|_high|_low|shard|account|_hash|_token|stream_key|name_norm|pod_name)$|^(?:id|account)$')
# 名字像 ID、取值却只有几个到几百个的列:同一时刻全服写同一个值,打不散。
FEW_VALUED_ID = re.compile(r'^(?:season_id|activity_id|dungeon_id|sku_id|market_id|\w*config_id)$')

_PARTITIONED = 'TiDB 上按哈希分 64 区,每条本地索引有 64 个末尾(各库的 table_placement.go;launch-irreversible-parameters.md 1.12、1.13)'
_EXCEPTION_PATH = '只在例外路径写,平时近空'
_OPERATOR = '运营或审核操作才写,不随在线人数涨'
_DIRECTORY = '账号目录分在 64 个目录片库里,每个库各有各的末尾'
_MATCH_MANUAL = '玩家主动发起的功能或发奖时才写,不是每场战斗必经(设计文档 §8.7「不处理的表」)'

# (表, 列清单) -> 为什么可以留着。
JUDGED: dict[tuple[str, str], str] = {
    # 分了区的
    ('guild_asset_op', 'status,next_attempt_ms,op_id,player_id'): _PARTITIONED,
    ('guild_client_request', 'created_ms'): _PARTITIONED,
    ('guild_daily_counter', 'period_key'): _PARTITIONED,
    ('mail_asset_op', 'status,next_attempt_ms,op_id,player_id'): _PARTITIONED,
    ('trade_asset_op', 'status,next_attempt_ms,op_id,player_id'): _PARTITIONED,
    ('match_authority_ticket', 'state,enqueued_ms,player_id'): _PARTITIONED,
    ('match_battle_completion', 'decision,result_published,next_retry_ms,battle_id'): _PARTITIONED,
    ('match_battle_settlement_source', 'dispatch_state,inbox_state,next_retry_ms,battle_id,player_id'): _PARTITIONED,
    ('match_direct_intent', 'kind,created_ms,owner_id,request_high,request_low'): _PARTITIONED,
    ('match_formation', 'state,retry_at_ms'): _PARTITIONED,
    ('match_join_intent', 'created_ms,player_id,request_high,request_low'): _PARTITIONED,
    ('team_action_receipt', 'created_ms,actor_id,request_high,request_low'): _PARTITIONED,
    ('team_authority', 'state,idle_expires_ms,team_id'): _PARTITIONED,
    ('team_launch', 'state,enqueued_ms,actor_id,request_high,request_low'): _PARTITIONED,
    ('team_launch', 'state,mode,config_id,target_size,enqueued_ms,actor_id,request_high,request_low'): _PARTITIONED,
    ('team_launch', 'state,mode,config_id,target_size,pool_region,enqueued_ms,actor_id,request_high,request_low'): _PARTITIONED,
    # 说得出上界的
    ('trade_commerce', 'item_config_id,currency_type,fill_settled_ms,commerce_id'):
        '一种物品一个末尾,几百上千种;不是结案成交的行 fill_settled_ms 恒为 0,按打散的合同号散开(设计文档 §8.7 第 4 处)',
    ('friend_capacity', 'friend_count,created_ms'): '一个玩家一生只建一两次行;改计数的条目按建号时间散在段内',
    ('guild_trial_reward_owed', 'created_ms'): _EXCEPTION_PATH + '(发奖时未决指令已满才欠)',
    ('guild_war_credit_owed', 'created_ms'): _EXCEPTION_PATH + '(正常入账没成才欠)',
    ('guild_emblem_refund_owed', 'created_ms'): _EXCEPTION_PATH + '(退款一时入不了队才欠)',
    ('chat_platform_recheck', 'accepted_ms,sender_player_id'): _EXCEPTION_PATH + '(平台在先行时限里没答复才补审)',
    ('rank_mail_reward', 'status,next_attempt_ms'): '封榜时成批插入,一次至多 1 万行(RankExactLimit);发奖由服务自己的循环按批领取',
    ('gm_recall_batch', 'state,created_ms'): _OPERATOR,
    ('gm_recall_op', 'status,next_attempt_ms,op_id,player_id'): _OPERATOR,
    ('chat_world_retraction', 'accepted_ms,sender_player_id'): _OPERATOR,
    ('account_directory', 'deletion_state,deletion_execute_after_ms'): _DIRECTORY,
    ('account_role_ref', 'state,held_ms,created_ms'): _DIRECTORY,
    ('account_role_rename', 'state,updated_ms'): _DIRECTORY,
    ('account_role_trade', 'state,created_ms'): _DIRECTORY,
    ('match_spectator', 'updated_ms,player_id'): _MATCH_MANUAL,
    ('match_spectator_intent', 'state,created_ms,player_id,request_high,request_low'): _MATCH_MANUAL,
    ('match_battle_script', 'review_state,submitted_ms,script_id'): _MATCH_MANUAL,
    ('match_battle_script_review', 'reviewed_ms,script_id,revision'): _MATCH_MANUAL,
    ('match_tournament_reward', 'delivery_state,updated_ms,reward_id'): _MATCH_MANUAL,
    ('match_trial_challenge_card', 'expires_ms,card_id'): _MATCH_MANUAL,
    ('match_tactical_puzzle', 'state,published_ms,puzzle_id'): _MATCH_MANUAL,
}

_MESSAGE = re.compile(r'^message\s+\w+\s*\{(.*?)^\}', re.MULTILINE | re.DOTALL)
_OPTION = {name: re.compile(r'^\s*option\s*\(\s*Option' + name + r'\s*\)\s*=\s*"([^"]+)"', re.MULTILINE)
           for name in ('TableName', 'PrimaryKey', 'UniqueKey', 'Index')}
_CREATE_TABLE = re.compile(r'CREATE TABLE(?: IF NOT EXISTS)?\s+`?(\w+)`?\s*\(')
_DDL_KEY = re.compile(r'\b(?:PRIMARY KEY|UNIQUE KEY|UNIQUE INDEX|KEY|INDEX)\s*`?\w*`?\s*\(((?:[^()]|\(\d+\))*)\)')


def hot_tail(columns: list[str]) -> bool:
    """这条键的写入是不是都落在末尾:第一个时间列之前没有能打散的列。没有时间列的不算。"""
    for column in columns:
        if TIME_COLUMN.search(column):
            return True
        if SCATTERING_COLUMN.search(column) and not FEW_VALUED_ID.search(column):
            return False
    return False


def split_columns(text: str) -> list[str]:
    return [re.sub(r'\(\d+\)', '', column).strip(' `') for column in text.split(',')]


def proto_keys(text: str):
    """一份 proto 里每张表的每条键:(表, 列清单)。注释行里的选项不算(选项语句必须在行首)。"""
    for message in _MESSAGE.finditer(text):
        body = message.group(1)
        table = _OPTION['TableName'].search(body)
        if not table:
            continue
        for name in ('PrimaryKey', 'UniqueKey', 'Index'):
            found = _OPTION[name].search(body)
            for key in (found.group(1).split(';') if found else ()):
                yield table.group(1), split_columns(key)


def ddl_keys(text: str):
    """一份 Go 源码里手写建表语句的每条键。先把拆成几段的字符串字面量接起来,再按括号配对取出表体。"""
    joined = re.sub(r'"\s*\+\s*"', '', text).replace('\\n', ' ')
    for create in _CREATE_TABLE.finditer(joined):
        end, depth = create.end(), 1
        while end < len(joined) and depth:
            depth += {'(': 1, ')': -1}.get(joined[end], 0)
            end += 1
        for key in _DDL_KEY.finditer(joined[create.end():end]):
            yield create.group(1), split_columns(key.group(1))


def sources(root: Path):
    for path in sorted((root / 'proto').rglob('*.proto')):
        yield path, proto_keys
    for path in sorted((root / 'go').rglob('*.go')):
        if 'vendor' not in path.parts and not path.name.endswith(('_test.go', '.pb.go')):
            yield path, ddl_keys


def check(root: Path, judged: dict[tuple[str, str], str]) -> list[str]:
    """返回全部问题(英文,一条一行);空表 = 干净。"""
    problems: list[str] = []
    seen: set[tuple[str, str]] = set()
    for path, keys in sources(root):
        text = path.read_text(encoding='utf-8', errors='replace')
        if keys is ddl_keys and 'CREATE TABLE' not in text:
            continue
        for table, columns in keys(text):
            entry = (table, ','.join(columns))
            if not hot_tail(columns) or entry in seen:
                continue
            seen.add(entry)
            if entry not in judged:
                problems.append(f'{path.relative_to(root).as_posix()}: key ({entry[1]}) of table {table} puts every write at the '
                                'tail of one time range')
    for table, columns in sorted(judged.keys() - seen):
        problems.append(f'JUDGED: key ({columns}) of table {table} is no longer declared anywhere, remove the entry')
    return problems


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description='Static guard against indexes whose writes all land on one time tail.')
    parser.add_argument('--root', default=str(Path(__file__).resolve().parents[2]), help='repository root')
    root = Path(parser.parse_args(argv).root).resolve()
    if not (root / 'AGENTS.md').is_file():
        print(f'error: {root} does not look like the repository root (AGENTS.md not found)', file=sys.stderr)
        return 2
    problems = check(root, JUDGED)
    for problem in problems:
        print(problem)
    if problems:
        print(f'hot-tail index check FAILED: {len(problems)} problem(s). Drop an index nobody reads, hash-partition the table, or '
              f'lead the index with a stored shard column; register a bounded exception in JUDGED. Rules: {DESIGN} section 8.7.')
        return 1
    print(f'hot-tail index check passed: {len(JUDGED)} judged keys')
    return 0


if __name__ == '__main__':
    sys.exit(main())
