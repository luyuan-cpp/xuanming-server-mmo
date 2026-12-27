#!/usr/bin/env python3
"""在一次性容器上跑 Go 的真库用例(TiDB / MySQL / Redis / etcd / Kafka)。

    python tools/scripts/go_real_db_tests.py                      # 全部
    python tools/scripts/go_real_db_tests.py go/guild go/match    # 只跑这几个 Go 模块
    python tools/scripts/go_real_db_tests.py go/match --run TestX # 只跑这一条,修红的时候用
    python tools/scripts/go_real_db_tests.py --list               # 有哪些模块(JSON,CI 的矩阵用)

每组起全新的容器,跑完删掉;只绑 127.0.0.1,不挂数据卷。端口或容器名被占了就报错,不动别人的容器:
要 etcd 的几组写死了 127.0.0.1:2379,本机先停掉开发环境;上次被强行结束留下的 go-real-db-* 容器,手工删掉再跑。
三种情况判红:有用例失败,有没登记的 SKIP,一条都没跑到。所以绿了就是真的都跑过。

新写了要连真库的用例:把它的环境变量加进 SUITES;这里确实跑不了的,写进 NOT_RUN 或那一组的 allowed_skips,注明原因。
漏了登记,tools/scripts/tests/test_go_real_db_suites.py 会红。方案见 docs/design/smoke-only-defect-gates.md §7 D。
"""
import argparse
import collections
import contextlib
import dataclasses
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile
import time
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
DOCKER = ['docker', '--context', 'desktop-linux'] if os.name == 'nt' else ['docker']
READY_SECONDS = 180

# 有几个地址写死在用例里,别改:MYSQL 与 REDIS(go/login、go/mail)、ETCD(四个包)、两组 Kafka(go/mail、go/match)。
TIDB, TIDB_2 = '127.0.0.1:14000', '127.0.0.1:14001'
MYSQL, MYSQL_2 = '127.0.0.1:13316', '127.0.0.1:13317'
REDIS = '127.0.0.1:13379'
REDIS_CLUSTER = '127.0.0.1:17100,127.0.0.1:17101,127.0.0.1:17102'
ETCD = '127.0.0.1:2379'
ISSUER_ETCD = [f'127.0.0.1:{port}' for port in range(12371, 12376)]
KAFKA = '127.0.0.1:19092'
KAFKA_3 = '127.0.0.1:19492,127.0.0.1:19493,127.0.0.1:19494'


@dataclasses.dataclass(frozen=True)
class Container:
    image: str        # 镜像仓库名,版本跟着 deploy/ 的 compose 走
    options: list     # docker run 的选项
    probe: list       # docker exec 进去跑,退出码 0 就是就绪
    command: list = dataclasses.field(default_factory=list)


def tidb(address):
    return [Container('pingcap/tidb', ['-p', f'{address}:4000'], ['curl', '-fsS', 'http://127.0.0.1:10080/status'])]


def mysql(address):
    # 按 TCP 探测:镜像初始化期间的临时实例只听 socket,那时还不能用。
    return [Container('mysql', ['-p', f'{address}:3306', '-e', 'MYSQL_ALLOW_EMPTY_PASSWORD=yes', '-e', 'MYSQL_INITDB_SKIP_TZINFO=1'],
                      ['mysqladmin', 'ping', '-h127.0.0.1', '-uroot'])]


def etcd(address, token='go-real-db'):
    # 集群号由引导令牌算出来:令牌不同,集群号就不同。
    return [Container('quay.io/coreos/etcd', [
        '-p', f'{address}:2379', '-e', 'ETCD_LISTEN_CLIENT_URLS=http://0.0.0.0:2379',
        '-e', f'ETCD_ADVERTISE_CLIENT_URLS=http://{address}', '-e', f'ETCD_INITIAL_CLUSTER_TOKEN={token}'],
        ['etcdctl', 'endpoint', 'health'])]


def redis_cluster(addresses):
    """三个主节点放在一个容器里:客户端跟着节点宣告的 127.0.0.1:端口走,节点之间也用这个地址互联。"""
    ports = [address.rpartition(':')[2] for address in addresses.split(',')]
    each = f'for p in {" ".join(ports)}; do '
    boot = (each + 'redis-server --port $p --cluster-enabled yes --cluster-config-file nodes-$p.conf'
            ' --cluster-announce-ip 127.0.0.1 --save "" --daemonize yes; done; '
            f'until redis-cli --cluster create {addresses.replace(",", " ")} --cluster-yes; do sleep 1; done; sleep infinity')
    ready = each + 'redis-cli -p $p cluster info | grep -q cluster_state:ok || exit 1; done'
    publish = [option for port in ports for option in ('-p', f'127.0.0.1:{port}:{port}')]
    return [Container('redis', publish, ['sh', '-c', ready], ['sh', '-c', boot])]


def kafka(service, addresses):
    """KRaft 集群,一个地址一个 broker。都用第一个容器的网络,才能用各自宣告的 127.0.0.1 互联。"""
    ports = [int(address.rpartition(':')[2]) for address in addresses.split(',')]
    brokers = []
    for node, port in enumerate(ports, 1):
        settings = {
            'NODE_ID': node,
            'PROCESS_ROLES': 'broker,controller',
            'LISTENERS': f'PLAINTEXT://:{port},CONTROLLER://:{port + 10000}',
            'ADVERTISED_LISTENERS': f'PLAINTEXT://127.0.0.1:{port}',
            'LISTENER_SECURITY_PROTOCOL_MAP': 'CONTROLLER:PLAINTEXT,PLAINTEXT:PLAINTEXT',
            'CONTROLLER_LISTENER_NAMES': 'CONTROLLER',
            'CONTROLLER_QUORUM_VOTERS': ','.join(f'{n}@127.0.0.1:{p + 10000}' for n, p in enumerate(ports, 1)),
            'OFFSETS_TOPIC_REPLICATION_FACTOR': len(ports),
            'GROUP_INITIAL_REBALANCE_DELAY_MS': 0,
            'AUTO_CREATE_TOPICS_ENABLE': 'false',
            'HEAP_OPTS': '-Xmx512m',
        }
        network = [option for p in ports for option in ('-p', f'127.0.0.1:{p}:{p}')] if node == 1 else \
            ['--network', f'container:{container_name(service, 1)}']
        environment = [option for key, value in settings.items() for option in ('-e', f'KAFKA_{key}={value}')]
        brokers.append(Container('apache/kafka', network + environment,
                                 ['/opt/kafka/bin/kafka-topics.sh', '--bootstrap-server', f'127.0.0.1:{port}', '--list']))
    return brokers


def container_name(service, number):
    return f'go-real-db-{service}-{number}'


SERVICES = {
    'tidb': tidb(TIDB),
    'tidb2': tidb(TIDB_2),
    'mysql': mysql(MYSQL),
    'mysql2': mysql(MYSQL_2),
    'redis': [Container('redis', ['-p', f'{REDIS}:6379'], ['redis-cli', 'ping'], ['redis-server', '--appendonly', 'yes'])],
    'redis_cluster': redis_cluster(REDIS_CLUSTER),
    'etcd': etcd(ETCD),
    # 发号器:两对本地 etcd 加一个全局登记处。两对用同样的令牌,就是同一份清单部署到两个 K8s 集群的样子。
    'issuer_primary': etcd(ISSUER_ETCD[0], 'primary'),
    'issuer_secondary': etcd(ISSUER_ETCD[1], 'secondary'),
    'issuer_registry': etcd(ISSUER_ETCD[2], 'registry'),
    'issuer_primary2': etcd(ISSUER_ETCD[3], 'primary'),
    'issuer_secondary2': etcd(ISSUER_ETCD[4], 'secondary'),
    'kafka': kafka('kafka', KAFKA),
    'kafka3': kafka('kafka3', KAFKA_3),
}


def dsn(address, database='', parameters=''):
    return f'root@tcp({address})/{database}{parameters}'


@dataclasses.dataclass(frozen=True)
class Suite:
    module: str                 # go.mod 所在目录
    packages: str               # 空格分隔
    services: str               # 要起哪些 SERVICES,空格分隔
    env: dict = dataclasses.field(default_factory=dict)
    fixture: str = ''           # 写者资格夹具(go/shared/authoritysql/sqltest)用哪种库:tidb / mysql / 不用
    sql: dict = dataclasses.field(default_factory=dict)       # 跑之前先在哪个服务上执行什么
    binaries: dict = dataclasses.field(default_factory=dict)  # 环境变量名 → 要先编成测试程序的模块
    tags: str = ''
    run: str = ''
    skip: str = ''
    allowed_skips: tuple = ()   # 登记过的 SKIP:用例名,或「用例名/子用例名」
    timeout: str = '30m'


UTF8 = '?parseTime=true&charset=utf8mb4'
# 库的字符集与 deploy/mysql-init 一致。
CREATE = 'CREATE DATABASE {} DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci'
# data_service 的夹具把空口令当成「没设」,会退回 yaml 里的口令,所以给它单独建一个带口令的管理账号。
IT_ADMIN_SQL = ("CREATE USER 'it_admin'@'%' IDENTIFIED BY 'one-off-container'; "
                "GRANT ALL PRIVILEGES ON *.* TO 'it_admin'@'%' WITH GRANT OPTION")
IT_ADMIN = {'DATA_SERVICE_IT_MYSQL_USER': 'it_admin', 'DATA_SERVICE_IT_MYSQL_PASSWORD': 'one-off-container'}
DATA_SERVICE = './internal/store ./internal/routing ./internal/kafka ./cmd/writer_authority'
DATA_SERVICE_ON_TIDB = '^(TestTiDB|TestRouteStore_TiDBClusteredShardsAndPresplit$)'

SUITES = [
    Suite('go/chat', './internal/authority', 'tidb', fixture='tidb', env={'CHAT_IT_TIDB': TIDB}),
    Suite('go/data_service', DATA_SERVICE, 'tidb', fixture='tidb', tags='integration', run=DATA_SERVICE_ON_TIDB,
          sql={'tidb': IT_ADMIN_SQL + '; SET GLOBAL tidb_enable_check_constraint=ON'},
          env={'ACCOUNT_DIRECTORY_TEST_DSN': dsn(TIDB), 'DATA_SERVICE_GUID_TIDB_DSN': dsn(TIDB),
               'DATA_SERVICE_GUID_MODE': 'dev', 'DATA_SERVICE_GUID_DEDICATED': '1',
               'DATA_SERVICE_IT_MYSQL_HOST': TIDB, **IT_ADMIN}),
    Suite('go/data_service', DATA_SERVICE, 'mysql', fixture='mysql', tags='integration', skip=DATA_SERVICE_ON_TIDB,
          sql={'mysql': IT_ADMIN_SQL}, env={'DATA_SERVICE_IT_MYSQL_HOST': MYSQL, **IT_ADMIN}),
    Suite('go/data_service', './internal/idissuer',
          'issuer_primary issuer_secondary issuer_registry issuer_primary2 issuer_secondary2', tags='etcd_integration',
          env={'MMORPG_ID_ISSUER_IT_PRIMARY': ISSUER_ETCD[0], 'MMORPG_ID_ISSUER_IT_SECONDARY': ISSUER_ETCD[1],
               'MMORPG_ID_ISSUER_IT_REGISTRY': ISSUER_ETCD[2], 'MMORPG_ID_ISSUER_IT_PRIMARY2': ISSUER_ETCD[3],
               'MMORPG_ID_ISSUER_IT_SECONDARY2': ISSUER_ETCD[4], 'MMORPG_ID_ISSUER_IT_SECOND_PAIR_SAME_TOKENS': '1'},
          # 分几段跑的演练:中间要人拍 etcd 快照再恢复,或者先生成证书再起 TLS 的 etcd。
          allowed_skips=('TestEtcdDrill', 'TestEtcdIntegration_WriteRegistryTLSFixture',
                         'TestEtcdIntegration_RegistryOverMutualTLS')),
    Suite('go/db', './internal/playerstore ./internal/auditoutbox', 'tidb', fixture='tidb', tags='integration',
          env={'GODB_MYSQL_ITEST_DSN': dsn(TIDB)}),
    Suite('go/friend', './internal/data ./internal/svc', 'mysql tidb',
          sql={'mysql': CREATE.format('friend_test'), 'tidb': CREATE.format('friend_test')},
          env={'FRIEND_TEST_MYSQL_DSN': dsn(MYSQL, 'friend_test', UTF8), 'FRIEND_REQUIRE_MYSQL_TESTS': '1',
               'FRIEND_TEST_TIDB_DSN': dsn(TIDB, 'friend_test', UTF8)},
          # 断言都跑完了,只是这一次没撞上竞态窗口,证明不了「重试生效」。
          allowed_skips=('TestCapacityRowReclaimRacesWithGuardedWrites',)),
    Suite('go/guild', './internal/data', 'mysql tidb redis', fixture='tidb', tags='integration',
          sql={'mysql': CREATE.format('guild_test')},
          env={'GUILD_TEST_MYSQL_DSN': dsn(MYSQL, 'guild_test', UTF8), 'GUILD_IT_MYSQL_DSN': dsn(MYSQL),
               'GUILD_ROLE_TEST_DSN': dsn(TIDB), 'GUILD_RANK_TEST_REDIS': f'redis://{REDIS}/0'}),
    Suite('go/guild', './internal/logic', 'tidb redis', fixture='tidb', tags='integration',
          env={'GUILD_TEST_MYSQL_DSN': dsn(TIDB, 'guild_test', UTF8), 'GUILD_QUOTA_TEST_REDIS': REDIS}),
    Suite('go/guild', './internal/node', 'etcd', tags='integration'),
    Suite('go/login', './internal/logic/pkg/auth ./internal/logic/pkg/token ./internal/svc', 'mysql redis',
          env={'LOGIN_TEST_LOCAL_AUTH_FIXTURES': '1', 'LOGIN_TOKEN_REQUIRE_REAL_REDIS': '1',
               'LOGIN_TOKEN_TEST_REDIS_ADDR': REDIS, 'LOGIN_TOKEN_TEST_REDIS_DB': '13'},
          # 拿真实环境的一个账号做只读核对,只能对着那个环境跑。
          allowed_skips=('TestSQLPasswordHashStoreIntegrationReadOnly',)),
    Suite('go/mail', '. ./internal/data', 'tidb', fixture='tidb', env={'MAIL_RANK_TEST_TIDB': TIDB},
          # 前一条是 go/match 整链用例的子进程;后一条要整套服务在跑。
          allowed_skips=('TestRankMailChainFixture', 'TestFullstackMailAttachmentsReachPlayerSQLExactlyOnce')),
    Suite('go/mail', './internal/notify', 'kafka redis',
          env={'MAIL_PUSH_TEST_KAFKA': KAFKA, 'KAFKA_COMMAND_TOPIC_PARTITIONS': '4', 'KAFKA_COMMAND_TOPIC_GENERATION': '20261016'}),
    Suite('go/match', './internal/authority ./internal/team ./internal/logic ./internal/server ./internal/kafka',
          'tidb kafka3', fixture='tidb', timeout='60m',
          env={'MATCH_IT_TIDB': TIDB, 'MATCH_IT_RESULT_KAFKA': KAFKA_3, 'RANK_MAIL_CHAIN_IT_TIDB': TIDB},
          binaries={'RANK_MAIL_CHAIN_MAIL_EXE': 'go/mail', 'RANK_MAIL_CHAIN_RANK_EXE': 'go/rank'}),
    Suite('go/payment', './internal/data', 'tidb', env={'PAYMENT_TEST_DSN': dsn(TIDB)}),
    Suite('go/player_inbox', './internal/inbox', 'tidb', fixture='tidb', tags='integration',
          env={'PLAYER_INBOX_TEST_MYSQL_DSN': dsn(TIDB, 'player_inbox_it', UTF8)}),
    Suite('go/rank', './internal/data', 'tidb', fixture='tidb', env={'MAIL_RANK_TEST_TIDB': TIDB}),
    Suite('go/scene_manager', './internal/logic ./internal/svc ./internal/noderegistry', 'redis etcd', tags='integration',
          env={'MMORPG_TEST_REDIS_ADDR': REDIS}),
    Suite('go/schemamigrate', '.', 'mysql', tags='integration', sql={'mysql': CREATE.format('schemamigrate_it')},
          env={'SCHEMAMIGRATE_TEST_MYSQL_DSN': dsn(MYSQL, 'schemamigrate_it')}),
    Suite('go/shared', './authoritysql ./rolefence', 'tidb', fixture='tidb',
          # 这个锁原语要列级授权,TiDB 8.5.6 起才有;它在 go/data_service 的 MySQL 那一组里跑。
          allowed_skips=('TestTiDBOldEpochWaitingSlotCannotSendBusinessSQL/LOCK_TOUCH',)),
    Suite('go/shared', './assetop', 'mysql', sql={'mysql': CREATE.format('assetop_it')},
          env={'ASSETOP_TEST_MYSQL_DSN': dsn(MYSQL, 'assetop_it'), 'ASSETOP_REQUIRE_MYSQL_TESTS': '1'}),
    Suite('go/shared', './assetopwake', 'redis_cluster', env={'ASSETOPWAKE_TEST_REDIS_CLUSTER': REDIS_CLUSTER}),
    Suite('go/shared', './dbplacement ./mergedzonecopy ./noderegistry ./snowflakealloc', 'etcd', tags='integration',
          env={'DBPLACEMENT_IT_ETCD': ETCD, 'MERGEDZONECOPY_IT_ETCD': ETCD}),
    Suite('go/shared', './kafkautil', 'kafka3',
          env={'KAFKA_DURABILITY_BROKERS': KAFKA_3, 'KAFKA_INTEGRATION_BROKER': KAFKA_3.split(',')[0]}),
    Suite('go/trade', './internal/commerce', 'tidb', fixture='tidb', env={'COMMERCE_TEST_DSN': dsn(TIDB)},
          # 要整套服务在跑。
          allowed_skips=('TestFullstackCrossZoneConsignmentPaysAndTransfersOriginalItem',)),
    Suite('go/trade', './internal/data', 'mysql', tags='integration', sql={'mysql': CREATE.format('trade_it')},
          env={'TRADE_TEST_MYSQL_DSN': dsn(MYSQL, 'trade_it', UTF8)}),
    Suite('tools/data_consistency_check', '.', 'mysql redis_cluster', tags='integration',
          sql={'mysql': CREATE.format('mail_consistency_it_1_1')},
          env={'MAIL_CONSISTENCY_TEST_MYSQL_DSN': dsn(MYSQL, 'mail_consistency_it_1_1'),
               'DATA_CONSISTENCY_IT_RANK_REDIS_ADDRS': REDIS_CLUSTER.split(',')[0], 'DATA_CONSISTENCY_IT_RANK_REDIS_CLUSTER': '1'},
          # 要先用 data_service -migrate 按正式配置建出全局库。
          allowed_skips=('TestRouteDBIntegration',)),
    Suite('tools/dbmove', '.', 'tidb tidb2',
          # 目标库要按快照读,TiDB 先核对垃圾回收的安全点。单机的 TiDB 没有回收进程,这一行得自己写。
          sql={'tidb2': "INSERT INTO mysql.tidb VALUES ('tikv_gc_safe_point','20160101-00:00:00 +0000','')"},
          env={'DBMOVE_IT_SOURCE_DSN': dsn(TIDB), 'DBMOVE_IT_TARGET_DSN': dsn(TIDB_2), 'MMORPG_SQL_BACKEND': 'tidb'}),
    Suite('tools/dbmove', '.', 'mysql mysql2',
          env={'DBMOVE_IT_SOURCE_DSN': dsn(MYSQL), 'DBMOVE_IT_TARGET_DSN': dsn(MYSQL_2), 'MMORPG_SQL_BACKEND': 'mysql'}),
    Suite('tools/merge_zone', '.', 'tidb', tags='merge_integration', env={'MERGE_ZONE_IT_DSN': dsn(TIDB), 'MMORPG_SQL_BACKEND': 'tidb'}),
    Suite('tools/merge_zone', '.', 'mysql', tags='merge_integration', env={'MERGE_ZONE_IT_DSN': dsn(MYSQL), 'MMORPG_SQL_BACKEND': 'mysql'}),
]

# 不在这里跑的(目录或文件),写明谁在什么时候跑。
NOT_RUN = {
    'go/data_service/internal/faultdrill': '要真的场景服和场景管理进程:改了归属切换时由 Gemini 跑 tools/scripts/tests/run_ownership_fault_fullstack.ps1',
    'go/rank/rank_mail_chain_fixture_test.go': 'go/match 整链用例的子进程,跟着 go/match 那一组跑',
    'go/shared/assetop/scene_smoke_test.go': '要整套服务在跑:改了资产通道时由 Gemini 起服后跑,用法见文件头',
    'go/shared/grpcinterop': '对端是 C++ 的 muduo_grpc_test:改了 cpp/libs/engine/muduo_grpc 时由 Gemini 跑,用法见 docs/design/grpc-muduo-transport.md',
    'robot': '要整套服务在跑,或要真实导航图:由 Gemini 起服后跑',
    'tools/proto_generator/protogen/internal/protobindingdrift': '不连库,只要 protoc:go-modules-ci.yml 里生成器模块那一格在跑',
}


def say(text):
    """按 UTF-8 字节写:用例输出里有中文,Windows 控制台的默认编码写不出来。"""
    sys.stdout.buffer.write(text.encode('utf-8', 'replace'))
    sys.stdout.buffer.flush()


def docker(*arguments, check=True):
    result = subprocess.run([*DOCKER, *arguments], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, encoding='utf-8', errors='replace')
    if check and result.returncode:
        raise RuntimeError(f'docker {arguments[0]} failed: {result.stdout.strip()}')
    return result


def image_of(repository):
    """镜像取开发环境 compose 里钉的那一个,版本只写在那里。"""
    for compose in ('docker-compose.yml', 'docker-compose.tidb.yml'):
        pinned = re.search(rf'^\s*image: ({re.escape(repository)}:\S+)', (REPO / 'deploy' / compose).read_text(encoding='utf-8'), re.M)
        if pinned:
            return pinned[1]
    raise RuntimeError(f'no image of {repository} is pinned in the deploy/ compose files')


@contextlib.contextmanager
def running(services):
    """起这些服务,就绪了才交出去;退出时只删自己建的容器。"""
    created = []
    try:
        for service in services:
            for number, container in enumerate(SERVICES[service], 1):
                name = container_name(service, number)
                docker('create', '--name', name, *container.options, image_of(container.image), *container.command)
                created.append((name, container.probe))
                docker('start', name)
        for name, probe in created:
            deadline = time.monotonic() + READY_SECONDS
            while docker('exec', name, *probe, check=False).returncode:
                if time.monotonic() > deadline:
                    raise RuntimeError(f'{name} is not ready after {READY_SECONDS}s:\n{docker("logs", "--tail", "50", name, check=False).stdout}')
                time.sleep(1)
        yield
    finally:
        for name, _ in reversed(created):
            docker('rm', '-f', '-v', name, check=False)


def execute_sql(service, sql):
    # TiDB 镜像里没有 SQL 客户端,统一借 MySQL 镜像里的。
    port = '4000' if service.startswith('tidb') else '3306'
    docker('run', '--rm', '--network', f'container:{container_name(service, 1)}', image_of('mysql'),
           'mysql', '-h127.0.0.1', f'-P{port}', '-uroot', '-e', sql)


def private_directory(path):
    """建一个只有当前账号能读写的目录(Windows 上还有 SYSTEM 和管理员):写者资格的私有文件只肯放在这样的目录里。"""
    if os.name != 'nt':
        path.mkdir(mode=0o700)
        return
    path.mkdir()  # 不带 mode:Python 3.12.4 起 0o700 会多写一条「所有者权限」,icacls 去不掉,Go 那边见到就拒绝
    system = Path(os.environ['SystemRoot'], 'System32')
    user = subprocess.run([system / 'whoami.exe', '/user'], capture_output=True, check=True).stdout
    sid = re.search(rb'S-1-[0-9-]+', user)[0].decode()
    grants = [f'*{principal}:(OI)(CI)F' for principal in (sid, 'S-1-5-18', 'S-1-5-32-544')]
    subprocess.run([system / 'icacls.exe', path, '/inheritance:r', '/grant:r', *grants], check=True, stdout=subprocess.DEVNULL)


def fixture_env(backend, address, receipts):
    """写者资格夹具要的变量,取值与 tools/scripts/sql_fixture_env.ps1 相同。两个摘要在测试里只是这个库的标识。"""
    private_directory(receipts)

    def digest(text):
        return hashlib.sha256(text.encode()).hexdigest()
    return {
        'MMORPG_SQL_BACKEND': backend,
        'MMORPG_SQL_FIXTURE_ADMIN_DSN': dsn(address),
        'MMORPG_SQL_FIXTURE_PHYSICAL_AUTHORITY_SHA256': digest(f'LOCAL_TEST_PHYSICAL_V1:{backend}:{address}'),
        'MMORPG_SQL_FIXTURE_LOCK_QUALIFICATION_SHA256': digest(f'LOCAL_TEST_LOCK_QUALIFICATION_V1:{backend}'),
        'MMORPG_SQL_FIXTURE_LOCK_PRIMITIVE': {'tidb': 'SELECT_ONLY', 'mysql': 'LOCK_TOUCH'}[backend],
        'MMORPG_SQL_FIXTURE_RECEIPT_DIR': str(receipts),
    }


def read_results(lines, allowed_skips, show):
    """读 go test -json 的输出,返回 (通过几条, 问题清单)。只有出问题的用例才把它的输出给人看。"""
    output, passed, problems = collections.defaultdict(list), 0, []
    for line in lines:
        event = json.loads(line)
        test, action, text = event.get('Test'), event['Action'], event.get('Output', '')
        if not test:  # 编译错误,或者整个包的结论
            show(text)
            continue
        key = event['Package'], test
        if action == 'output':
            output[key].append(text)
        elif action in ('pass', 'fail', 'skip'):
            own = ''.join(output.pop(key, []))
            top = test.partition('/')[0]
            if action == 'pass':
                passed += 1
            elif action == 'fail' or not {test, top} & set(allowed_skips):
                problems.append(f'{action} {test}')
                show(own)
            if test == top:
                show(f'{action:4} {test} ({event.get("Elapsed", 0)}s)\n')
    for (_, test), own in output.items():  # 超时或进程崩了:有开头,没有结论
        problems.append(f'unfinished {test}')
        show(''.join(own))
    return passed, problems


def build(module, *arguments, env):
    """编译测试程序。本机全核编译触发过宿主机重启,只给两路;跑用例时不限。"""
    if 'CI' not in env:
        env = {**env, 'GOMAXPROCS': '2', 'GOFLAGS': f"{env.get('GOFLAGS', '')} -p=2".strip()}
    subprocess.run(['go', 'test', *arguments], cwd=REPO / module, env=env, check=True)


def go_test(suite, env, only):
    """跑一组,返回 (通过几条, 问题清单)。"""
    options = ['-count=1'] + ([f'-tags={suite.tags}'] if suite.tags else [])
    packages = suite.packages.split()
    # 先只编译不跑:下面的 -p=1 是为了让各包轮流用同一套库,编译不必也跟着一个一个来。
    build(suite.module, *options, '-run=^$', *packages, env=env)
    selection = [f'-run={only or suite.run}'] if only or suite.run else []
    selection += [f'-skip={suite.skip}'] if suite.skip else []
    with subprocess.Popen(['go', 'test', *options, '-json', '-p=1', f'-timeout={suite.timeout}', *selection, *packages],
                          cwd=REPO / suite.module, env=env, stdout=subprocess.PIPE, encoding='utf-8', errors='replace') as process:
        passed, problems = read_results(process.stdout, suite.allowed_skips, say)
    if process.returncode and not problems:
        problems = [f'go test exited with {process.returncode}']
    if not passed and not problems and not only:  # --run 只点几条,多数组里没有它们;一条都没有由 main 判
        problems = ['no test ran']
    return passed, problems


def run_suite(suite, only):
    services = suite.services.split()
    with tempfile.TemporaryDirectory(prefix='go-real-db-', ignore_cleanup_errors=True) as scratch, running(services):
        env = {**os.environ, **suite.env}
        if suite.fixture:
            env.update(fixture_env(suite.fixture, {'tidb': TIDB, 'mysql': MYSQL}[suite.fixture], Path(scratch, 'receipts')))
        for service, sql in suite.sql.items():
            execute_sql(service, sql)
        for variable, module in suite.binaries.items():
            env[variable] = str(Path(scratch, variable + '.exe'))
            build(module, '-c', '-o', env[variable], '.', env=env)
        return go_test(suite, env, only)


def main():
    parser = argparse.ArgumentParser(description='Run the Go tests that need real databases on one-off containers.')
    parser.add_argument('modules', nargs='*', help='Go module directories, for example go/guild; all of them by default')
    parser.add_argument('--run', default='', help='only run tests matching this regular expression')
    parser.add_argument('--list', action='store_true', help='print the module directories as JSON and exit')
    arguments = parser.parse_args()
    known = sorted({suite.module for suite in SUITES})
    if arguments.list:
        print(json.dumps(known))
        return 0
    wanted = [module.replace('\\', '/').strip('/') for module in arguments.modules] or known
    if set(wanted) - set(known):
        parser.error(f'no real-database tests are registered for {sorted(set(wanted) - set(known))}')

    summary, total, red = [], 0, 0
    for suite in SUITES:
        # 同一批包按库拆成两组时,--run 点名的用例只在属于它的那一组里跑。
        if suite.module not in wanted or arguments.run and suite.run and not re.match(suite.run, arguments.run.strip('^$')):
            continue
        title = f'{suite.module} {suite.packages} [{suite.services}]'
        say(f'\n== {title}\n')
        try:
            passed, problems = run_suite(suite, arguments.run)
        except (RuntimeError, OSError, subprocess.CalledProcessError) as error:
            passed, problems = 0, [str(error)]
        total += passed
        red += bool(problems)
        summary.append(f'{"RED  " if problems else "green"} {title}: {passed} passed' + ''.join(f'\n        {problem}' for problem in problems))
    say('\n== summary\n' + '\n'.join(summary) + f'\n{total} tests passed, {red} suites red\n')
    return 1 if red or not total else 0


if __name__ == '__main__':
    sys.exit(main())
