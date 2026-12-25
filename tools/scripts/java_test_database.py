#!/usr/bin/env python3
"""给一条 Java 真库用例准备一个 TiDB 库,把一个 Pod 启动时会拿到的环境变量以 JSON 打到标准输出。

走的就是线上那条路,用的就是线上那个工具 writer_authority:
    prepare-schema   K8s 里是 mall-schema 作业:建闸门表,再执行业务建表文件
    register         K8s 里是每个 Pod 的 init 容器:给账号登记一代写者,写出只能用一次的启动授权
所以用例里的 Java 代码拿到的也是线上那种只能增删改查业务表的账号,改表结构要另用属主(这里是 root)。

java_real_db_tests.py 直接调 database();商城每条用例一个库,由 Java 把本文件当子进程起(OwnedTiDbFixture)。
只对着一次性容器用:库和账号都不清理,容器删掉就都没了。
"""
import argparse
import base64
import hashlib
import json
import os
import re
import secrets
import subprocess
import uuid
from pathlib import Path

import go_real_db_tests as containers

# TiDB 镜像里没有 SQL 客户端。开着一个和它共用网络的 MySQL 容器,每次 exec 进去执行,比每次新起一个容器快得多。
CLIENT = 'tidb_client'
containers.SERVICES[CLIENT] = [containers.Container(
    'mysql', ['--network', f'container:{containers.container_name("tidb", 1)}'], ['mysql', '--version'], ['sleep', 'infinity'])]

OWNER = 'root@%'
# 线上是运维登记的物理库原件摘要;这里只是「同一个库」的标识,登记和启动两边一致就行。
PHYSICAL_AUTHORITY = hashlib.sha256(b'java-real-db-tests').digest()
GATE_TABLES = ('route_meta', 'writer_registry', 'writer_slot', 'writer_lifecycle_receipt',
               'sql_writer_drain_run', 'sql_writer_freeze_ticket', 'sql_writer_maintenance_receipt')


def execute_sql(sql):
    return containers.docker('exec', containers.container_name(CLIENT, 1),
                             'mysql', '-h127.0.0.1', '-P4000', '-uroot', '-N', '-B', '-e', sql).stdout.strip()


def writer_authority(tool, command, *options, **environment):
    # 外面的 MMORPG_* 一个都不带进去:prepare-schema 见到别的身份的变量会拒绝。
    inherited = {name: value for name, value in os.environ.items() if not name.startswith('MMORPG_')}
    result = subprocess.run([tool, '-command', command, *map(str, options)], env={**inherited, 'MMORPG_SQL_BACKEND': 'tidb', **environment},
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, encoding='utf-8', errors='replace')
    if result.returncode:
        raise RuntimeError(f'writer_authority {command} failed: {result.stdout.strip()}')


def create_schema(tool, ddl_file):
    schema = f'java_it_{uuid.uuid4().hex}'
    # TiDB 默认不执行 CHECK 约束,线上也是建库之前打开它。
    execute_sql('SET GLOBAL tidb_enable_check_constraint=ON; ' + containers.CREATE.format(schema))
    writer_authority(tool, 'prepare-schema', '-schema', schema, '-timeout', '60s', *(['-ddl-file', ddl_file] if ddl_file else []),
                     MMORPG_SQL_SCHEMA_DSN=containers.dsn(containers.TIDB, schema), MMORPG_SQL_SCHEMA_PRINCIPAL=OWNER)
    return schema


def create_account(schema, ddl_file):
    """闸门表只读,业务表增删改查:与线上给常驻进程的授权相同。"""
    user, password = f'java_{secrets.token_hex(8)}', secrets.token_hex(16)
    business = re.findall(r'CREATE TABLE IF NOT EXISTS (\w+)', Path(ddl_file).read_text(encoding='utf-8')) if ddl_file else []
    grants = [('SELECT', table) for table in GATE_TABLES] + [('SELECT,INSERT,UPDATE,DELETE', table) for table in business]
    execute_sql('; '.join([f"CREATE USER '{user}'@'%' IDENTIFIED BY '{password}'",
                           *(f"GRANT {privileges} ON {schema}.{table} TO '{user}'@'%'" for privileges, table in grants)]))
    return user, password


def register(tool, private, schema, user):
    """给账号登记一代写者,返回启动要的五个变量。文件都放在 private 里,以账号名开头,互不重名。"""
    def path(name):
        return Path(private, f'{user}.{name}')

    def write(name, text):
        with open(os.open(path(name), os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), 'w', encoding='utf-8', newline='') as file:
            file.write(text)
        return hashlib.sha256(text.encode()).digest()

    def encoded(value):
        return base64.b64encode(value).decode()
    qualification = write('lock-qualification', 'one-off container\n')
    runtime = write('runtime.yaml', '# the Java tests do not read a runtime config\n')
    roster = write('roster.json', json.dumps({'format': 'SQL_WRITER_BOOT_ROSTER_V2', 'entries': [{
        'requests': [{
            'kind': 'REGISTER', 'authoritySchema': schema, 'protectedSchemas': [schema],
            'writer': {'generation': execute_sql(f'SELECT generation FROM {schema}.route_meta WHERE id=1'),
                       'sqlPrincipal': encoded(f'{user}@%'.encode()), 'state': 'ACTIVE'},
            'deploymentDigest': encoded(PHYSICAL_AUTHORITY),
            'lockPrimitive': 'SELECT_ONLY', 'lockQualificationSha256': encoded(qualification)}],
        'runtimeConfigPath': str(path('runtime.yaml')), 'runtimeConfigSha256': encoded(runtime)}]}))
    grant, deployment = path('grant.json'), str(uuid.uuid4())
    writer_authority(tool, 'register', '-timeout', '30s', '-input-root', private, '-roster', path('roster.json'),
                     '-roster-sha256', roster.hex(), '-lock-qualification', path('lock-qualification'),
                     '-runtime-config-output', path('selected.yaml'), '-boot-output', grant,
                     '-deployment-id', deployment, '-pod-name', 'java-test-0',
                     MMORPG_SQL_REGISTRAR_DSN=containers.dsn(containers.TIDB, schema), MMORPG_SQL_OPERATOR_PRINCIPAL=OWNER,
                     MMORPG_SQL_PHYSICAL_AUTHORITY_SHA256=PHYSICAL_AUTHORITY.hex())
    return {'MMORPG_SQL_WRITER_GRANT_FILE': str(grant),
            'MMORPG_SQL_WRITER_GRANT_SHA256': Path(f'{grant}.sha256').read_text(encoding='utf-8').strip(),
            'MMORPG_SQL_WRITER_CONSUME_DIR': str(private),
            'MMORPG_SQL_DEPLOYMENT_ID': deployment,
            'MMORPG_SQL_PHYSICAL_AUTHORITY_SHA256': PHYSICAL_AUTHORITY.hex()}


def database(tool, private, ddl_file='', schema=''):
    """建一个库并登记一代写者。给了 schema 就不建库,只在它上面再登记一代。
    每一代都用新账号:同一个账号再登记一次,它的上一代就退休了。private 要用 private_directory 建。"""
    schema = schema or create_schema(tool, ddl_file)
    user, password = create_account(schema, ddl_file)
    url = f'jdbc:mysql://{containers.TIDB}/{schema}'
    return {'MMORPG_SQL_JDBC_URL': url,
            'MMORPG_AUTHORITY_IT_JDBC_URL': url,  # authority_jdbc 的用例认这个名字
            'MMORPG_SQL_USERNAME': user, 'MMORPG_SQL_PASSWORD': password,
            **register(tool, private, schema, user)}


def main():
    parser = argparse.ArgumentParser(description='Create one TiDB database for a Java test and print the environment of a booted pod as JSON.')
    parser.add_argument('--tool', required=True, help='path of the writer_authority executable')
    parser.add_argument('--private', required=True, help='existing private directory for the boot grants')
    parser.add_argument('--ddl-file', default='', help='absolute path of the DDL of the business tables')
    parser.add_argument('--schema', default='', help='register one more writer on this database instead of creating a new one')
    arguments = parser.parse_args()
    print(json.dumps(database(**vars(arguments))))


if __name__ == '__main__':
    main()
