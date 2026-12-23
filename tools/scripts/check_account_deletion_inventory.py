#!/usr/bin/env python3
"""带玩家身份的表必须写进账号注销的删除清单(docs/design/account-deletion.md §6.2)。

为什么有这个脚本:注销要真删,可是新加一张带账号、IP、设备号或名字的表时,编译和用例都不会问「删角收尾要不要清它」。
2026-12-22 补查时光 proto 里就有 41 张表不在清单里,其中卖家信用(账号、IP、设备号)和第三方登录标识(open_id)真的没有删。

规则:一张表只要有一列的名字像玩家号、账号、名字、第三方标识、IP 或设备号(IDENTITY),表名就必须用反引号写在 §6.2 里,
说清楚是删、去标识还是保留,以及理由。清单本身就是登记处。看着像、其实不是玩家信息的表登记在 NOT_PLAYER_DATA,写一句为什么;
登记了、扫描时却对不上的也红。

扫哪里:proto/ 里声明了表名的 message,go/ 非测试代码与 deploy/mysql-init/ 里手写的 CREATE TABLE。
查不到的:清单写了删、代码却没删;身份藏在 bytes 列里;新列的名字 IDENTITY 认不出。前两样靠各服务的 purge 用例,后一样把词加进 IDENTITY。

谁跑:CI 每次提交(.github/workflows/account-deletion-inventory.yml);加表、加列的人在本机先跑一次,几秒。
红了怎么办:先决定这张表在角色删除、账号注销时怎么处理。要删或去标识的,把语句加进那个服务的 purge(role_fence_purge.go;
账号级的加进 data_service 的 FinishDeletion)并补用例;要保留的,理由写清楚是谁还要用它。然后把表名写进 §6.2。
「只有 player_id、没有账号」可以是保留的理由(账号行删掉之后它还原不出人),「忘了」「量小」不是。

用法:python3 tools/scripts/check_account_deletion_inventory.py [--root <仓库根>]
退出码:0 = 干净;1 = 有违规;2 = 用法或环境错误。
"""
from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

INVENTORY = 'docs/design/account-deletion.md'

IDENTITY = re.compile(r'(?:^|_)(?:player\d?_id|(?:actor|leader|captain|author|sender|receiver|owner|applicant|invitee|entity)_id'
                      r'|account|account_id|name|nickname|open_id|ip|device_id)$')

# 表名 -> 为什么不是玩家信息。
NOT_PLAYER_DATA: dict[str, str] = {
    'guild_war_feud': '两个帮的约战,只有帮名',
    'owner_instance_lease': '节点进程的租约,pod_name 是节点名',
    'sql_writer_maintenance_receipt': '运维收据,topic_name 是 Kafka 主题名',
    'zone_config': '区服配置,name 是区名',
    'zone_whitelist': '区服白名单,账号编号由运维给测试号手填,不来自玩家',
}

_MESSAGE = re.compile(r'^message \w+ \{(.*?)^\}', re.S | re.M)
_TABLE_OPTION = re.compile(r'\(\s*OptionTableName\s*\)\s*=\s*"(\w+)"')
_FIELD = re.compile(r'^\s*(?:repeated\s+)?[\w.]+\s+(\w+)\s*=\s*\d+', re.M)
_CREATE = re.compile(r'CREATE TABLE(?: IF NOT EXISTS)? `?([a-z_]\w*)`?\s*\((.*?)(?:ENGINE|;)', re.S)
_COLUMN = re.compile(r'[(,"`\s]([a-z_]\w*)`?\s+(?:BIGINT|INT|VARCHAR|VARBINARY|CHAR|BINARY|TEXT|MEDIUMTEXT)\b', re.I)


def tables(root: Path) -> dict[str, tuple[str, list[str]]]:
    """表名 -> (第一次出现的文件, 像玩家身份的列)。没有这种列的表不返回。"""
    found: dict[str, tuple[str, list[str]]] = {}

    def add(table: str, path: Path, columns: list[str]) -> None:
        identity = sorted({column for column in columns if IDENTITY.search(column)})
        if identity:
            found.setdefault(table, (path.relative_to(root).as_posix(), identity))

    for path in sorted((root / 'proto').rglob('*.proto')):
        for body in _MESSAGE.findall(path.read_text(encoding='utf-8')):
            option = _TABLE_OPTION.search(body)
            if option:
                add(option[1], path, _FIELD.findall(body))
    handwritten = [path for path in sorted((root / 'go').rglob('*.go'))
                   if 'vendor' not in path.parts and not path.name.endswith(('_test.go', '.pb.go'))]
    for path in handwritten + sorted((root / 'deploy' / 'mysql-init').glob('*.sql')):
        source = path.read_text(encoding='utf-8')
        if 'CREATE TABLE' in source:
            for table, body in _CREATE.findall(source):
                add(table, path, _COLUMN.findall(body))
    return found


def listed(document: str) -> tuple[set[str], tuple[str, ...]]:
    """§6.2 里反引号开头的名字,以及写成「前缀*」的一族表。"""
    section = document[document.index('### 6.2 '):document.index('### 6.3 ')]
    names = re.findall(r'`([a-z]\w*)(\*?)', section)
    return {name for name, star in names if not star}, tuple(name for name, star in names if star)


def check(root: Path, not_player_data: dict[str, str]) -> list[str]:
    """返回全部问题(英文,一条一行);空表 = 干净。"""
    names, prefixes = listed((root / INVENTORY).read_text(encoding='utf-8'))
    found = tables(root)
    problems = [f'{path}: table {table} holds {", ".join(columns)} but is not classified in {INVENTORY} section 6.2'
                for table, (path, columns) in sorted(found.items())
                if table not in names and not table.startswith(prefixes) and table not in not_player_data]
    problems += [f'stale registration, no such table any more: {table}' for table in not_player_data if table not in found]
    return problems


def main() -> int:
    parser = argparse.ArgumentParser(description='Check that every table holding player identity is classified in the account deletion inventory.')
    parser.add_argument('--root', type=Path, default=Path(__file__).resolve().parents[2], help='repository root')
    root = parser.parse_args().root
    if not (root / INVENTORY).is_file():
        print(f'no {INVENTORY} under {root}', file=sys.stderr)
        return 2
    problems = check(root, NOT_PLAYER_DATA)
    for problem in problems:
        print(problem)
    if problems:
        print(f'{len(problems)} problem(s). How to fix: see the header of this script.')
        return 1
    print(f'OK: {len(tables(root))} tables with player identity, all classified.')
    return 0


if __name__ == '__main__':
    sys.exit(main())
