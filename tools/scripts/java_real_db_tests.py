#!/usr/bin/env python3
"""在一次性容器上跑 Java 的真库用例(TiDB / MySQL / Redis)。

    python tools/scripts/java_real_db_tests.py                                # 全部
    python tools/scripts/java_real_db_tests.py mall_game                      # 只跑这几个模块(java/ 下的目录名)
    python tools/scripts/java_real_db_tests.py mall_game --tests MockPayoutStoreTest#某个用例   # 修红的时候用,写法同 mvn -Dtest
    python tools/scripts/java_real_db_tests.py --list                         # 有哪些模块(JSON,CI 的矩阵用)

容器、端口和镜像版本都用 go_real_db_tests.py 那一份:每组起全新的,跑完只删自己建的,所以两个脚本不能同时跑。
三种情况判红:有用例失败,有用例被跳过,登记的类一条都没通过。所以绿了就是真的都跑过。
要有 Docker、Go 和 JDK 23;protoc 用仓库编好的那一个,没有就用 PATH 里的。

新写了要连真库的用例:把类名加进 SUITES;这里确实跑不了的,写进 NOT_RUN,注明原因。
漏了登记,tools/scripts/tests/test_java_real_db_suites.py 会红。方案见 docs/design/smoke-only-defect-gates.md §7 E。
"""
import argparse
import collections
import contextlib
import dataclasses
import hashlib
import json
import os
import shutil
import subprocess
import sys
import tempfile
import uuid
from pathlib import Path
from xml.etree import ElementTree

import go_real_db_tests as containers
import java_test_database

JAVA = containers.REPO / 'java'
PROTOC = containers.REPO / 'third_party/protobuf/install_vs2026_dbg/bin/protoc.exe'


@dataclasses.dataclass(frozen=True)
class Suite:
    module: str        # java/ 下的目录名
    services: str      # 要起 go_real_db_tests.py 的哪些 SERVICES,空格分隔
    tests: str         # 测试类,空格分隔
    env: dict = dataclasses.field(default_factory=dict)
    sql: dict = dataclasses.field(default_factory=dict)  # 跑之前先在哪个服务上执行什么
    boot: object = None  # 用例要写者资格时:拿到(工具路径, 私有目录),返回还要加的环境变量


def one_database(ddl_file=''):
    """整组用例共用一个库。"""
    return lambda tool, private: java_test_database.database(tool, private, ddl_file)


def database_per_test(ddl_file):
    """每条用例自己一个库:用例(OwnedTiDbFixture)每次把这条命令起成子进程。"""
    script = str(Path(java_test_database.__file__).resolve())
    return lambda tool, private: {'MMORPG_TEST_DATABASE_COMMAND': json.dumps(
        [sys.executable, script, '--tool', tool, '--private', private, '--ddl-file', ddl_file])}


def resource(path):
    return str(JAVA / path)


SUITES = [
    Suite('authority_jdbc', 'tidb tidb_client', 'AuthorityHikariTiDbTest', boot=one_database()),
    Suite('gateway_node', 'tidb mysql redis redis_cluster',
          'GatewaySchemaContractTest ZoneConfigUpsertLockOrderMySqlTest ZoneWhitelistUpsertLockOrderMySqlTest'
          ' RedisRateLimitStoreIntegrationTest RedisRateLimitStoreClusterIntegrationTest',
          # 连 TiDB 的两条用例要求显式给口令,Windows 的环境变量又传不了空值,所以另建一个带口令的账号。
          sql={'tidb': "CREATE USER 'gateway_it'@'%' IDENTIFIED BY 'one-off-container'; GRANT ALL PRIVILEGES ON *.* TO 'gateway_it'@'%'",
               'mysql': containers.CREATE.format('gateway_it')},
          env={'GATEWAY_SCHEMA_TIDB_URL': f'jdbc:mysql://{containers.TIDB}/',
               'GATEWAY_SCHEMA_TIDB_USER': 'gateway_it', 'GATEWAY_SCHEMA_TIDB_PASSWORD': 'one-off-container',
               'GATEWAY_TEST_MYSQL_URL': f'jdbc:mysql://{containers.MYSQL}/gateway_it', 'GATEWAY_TEST_MYSQL_USER': 'root',
               'GATEWAY_RATE_LIMIT_REDIS_URL': f'redis://{containers.REDIS}',
               'GATEWAY_RATE_LIMIT_REDIS_CLUSTER_NODES': containers.REDIS_CLUSTER}),
    # 平时这些存储用例跑在 H2 上,这里原样换成 TiDB 再跑一遍。
    Suite('mall_game', 'tidb tidb_client',
          'CatalogAdminPolicyTest CatalogAdminStoreTest CommerceStoreTest DeliveryStoreTest DiamondRechargeCatalogTest'
          ' ManualAdminStoreTest MockPaymentStoreTest MockPayoutStoreTest OfficialOrderOwnershipTest PaymentQueryControllerTest'
          ' PaymentRevisionStoreTest RmbConsignmentStoreTest StorageAndAuthTest TiDbEnvironmentIT CommerceTiDBHttpIT',
          boot=database_per_test(resource('mall_game/src/main/resources/db/schema.sql'))),
    Suite('springboot_satoken_auth_starter', 'tidb tidb_client', 'AuthSqlAuthorityTiDbTest',
          boot=one_database(resource('springboot_satoken_auth_starter/src/main/resources/db/auth-schema.sql'))),
]

# 不在这里跑的(模块/测试类),写明谁在什么时候跑。
NOT_RUN = {
    'gm_admin/SceneRuntimeProbeIT': '要真的场景服在跑,由 java/gm_admin/probe_scene.py 核对现场之后带着环境变量起:改了 GM 直连场景服的命令时由 Gemini 跑',
}


@contextlib.contextmanager
def private_scratch():
    """放编出来的工具和启动授权,用完删掉。
    Windows 上不能放 %TEMP%:Java 只肯执行「上面每一级目录都只有自己人能改」的小程序,而别的软件会给 %TEMP% 加账号。
    用户目录下的 .mmorpg 合格,本机起服脚本(lib/sql_boot_catalog_local.ps1)也把它放在那里。"""
    parent = Path.home() / '.mmorpg' if os.name == 'nt' else Path(tempfile.gettempdir())
    parent.mkdir(exist_ok=True)
    scratch = parent / f'java-real-db-{uuid.uuid4().hex}'
    containers.private_directory(scratch)
    try:
        yield scratch
    finally:
        shutil.rmtree(scratch, ignore_errors=True)


def go_build(module, command, directory):
    """编译线上用的 Go 工具。本机全核编译触发过宿主机重启,只给两路。"""
    executable = str(directory / f'{command}.exe')
    subprocess.run(['go', 'build', '-p=2', '-o', executable, f'./cmd/{command}'], cwd=containers.REPO / module,
                   env={**os.environ, 'GOMAXPROCS': '2'}, check=True)
    return executable


def private_file_helper(directory):
    """Windows 上 Java 读写私有文件要借一个小程序,并核对它的摘要。"""
    if os.name != 'nt':
        return {}
    helper = go_build('go/shared', 'private_control_file', directory)
    return {'MMORPG_SQL_PRIVATE_FILE_HELPER': helper,
            'MMORPG_SQL_PRIVATE_FILE_HELPER_SHA256': hashlib.sha256(Path(helper).read_bytes()).hexdigest()}


def read_reports(reports, classes):
    """读 surefire 的报告,返回 (通过几条, 问题清单)。"""
    passed, problems = collections.Counter(), []
    for report in sorted(reports):
        for case in ElementTree.parse(report).iter('testcase'):
            test = case.get('classname').rpartition('.')[2]
            unwanted = next((kind for kind in ('failure', 'error', 'skipped') if case.find(kind) is not None), None)
            if unwanted:
                problems.append(f'{unwanted} {test}.{case.get("name")}')
            else:
                passed[test] += 1
    problems += [f'no test of {test} passed' for test in classes if not passed[test]]
    return passed.total(), problems


def protoc():
    found = PROTOC if PROTOC.exists() else shutil.which('protoc')
    if not found:
        raise RuntimeError('protoc is not on PATH; authority_jdbc needs it to build')
    return Path(found)


def maven_test(suite, only, env):
    """跑一组,返回 (通过几条, 问题清单)。"""
    reports = JAVA / suite.module / 'target/surefire-reports'
    for old in reports.glob('TEST-*.xml'):  # 上一次的报告留着,会被当成这一次的
        old.unlink()
    classes = suite.tests.split()
    wrapper = [str(JAVA / 'gateway_node/mvnw.cmd')] if os.name == 'nt' else ['bash', 'gateway_node/mvnw']
    # failIfNoSpecifiedTests:-am 连带的模块里没有点名的类;类名写错由下面判红。timeout:整组最多一小时。
    result = subprocess.run([*wrapper, '-B', '--no-transfer-progress', f'-Dprotoc.spec={protoc().as_uri()}', '-pl', suite.module, '-am',
                             'test', f'-Dtest={only or ",".join(classes)}', '-Dsurefire.failIfNoSpecifiedTests=false', '-Dsurefire.timeout=3600'],
                            cwd=JAVA, env=env)
    passed, problems = read_reports(reports.glob('TEST-*.xml'), () if only else classes)
    if not problems and (result.returncode or not passed):
        problems = [f'mvn exited with {result.returncode}']
    return passed, problems


def run_suite(suite, only):
    with private_scratch() as scratch, containers.running(suite.services.split()):
        env = {**os.environ, **suite.env}
        for service, sql in suite.sql.items():
            containers.execute_sql(service, sql)
        if suite.boot:
            env.update(suite.boot(go_build('go/data_service', 'writer_authority', scratch), str(scratch)), **private_file_helper(scratch))
        return maven_test(suite, only, env)


def main():
    parser = argparse.ArgumentParser(description='Run the Java tests that need real databases on one-off containers.')
    parser.add_argument('modules', nargs='*', help='module directories under java/, for example mall_game; all of them by default')
    parser.add_argument('--tests', default='', help='only run these tests of the one named module, written as for mvn -Dtest')
    parser.add_argument('--list', action='store_true', help='print the module directories as JSON and exit')
    arguments = parser.parse_args()
    known = [suite.module for suite in SUITES]
    if arguments.list:
        print(json.dumps(known))
        return 0
    wanted = arguments.modules or known
    if set(wanted) - set(known):
        parser.error(f'no real-database tests are registered for {sorted(set(wanted) - set(known))}')
    if arguments.tests and len(wanted) != 1:
        parser.error('--tests needs exactly one module')

    summary, red = [], False
    for suite in SUITES:
        if suite.module not in wanted:
            continue
        containers.say(f'\n== {suite.module} [{suite.services}]\n')
        try:
            passed, problems = run_suite(suite, arguments.tests)
        except (RuntimeError, OSError, subprocess.CalledProcessError) as error:
            passed, problems = 0, [str(error)]
        red |= bool(problems)
        summary.append(f'{"RED  " if problems else "green"} {suite.module}: {passed} passed' + ''.join(f'\n        {problem}' for problem in problems))
    containers.say('\n== summary\n' + '\n'.join(summary) + '\n')
    return int(red)


if __name__ == '__main__':
    sys.exit(main())
