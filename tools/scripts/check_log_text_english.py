#!/usr/bin/env python3
"""日志与控制台文案必须是英文(AGENTS.md §2)的静态守卫。

为什么有这个脚本:负责人 2026-11-06 在 AGENTS.md §2 规定「服务和脚本的日志文案(含标准输出和标准错误中的
诊断信息)必须使用英文」。2026-10-13(946ffd216)与 2026-11-10~12 各做过一次全仓清理,中间没有守卫,中文日志
又陆续长了回来。本脚本把清理后的状态钉住:CI 每次提交都跑,发现新的中文日志字面量就判红。

文件范围 —— 扫描目录(SCAN_ROOTS)与仓库根目录下手写的源码:测试、生成代码、第三方代码不查。语言按文件名认
  (language_of):Dockerfile.cpp、mail-Dockerfile 是 Dockerfile,不按扩展名当源码;.githooks/ 下的钩子按 Shell 查;
  代码模板(ue_config.cpp.j2、robot_rpc.go.tmpl)按它生成的语言查,查了模板就不必查生成物。目录名不代表没人用:
  tools/archived/ 里有镜像构建与子模块同步的正式入口,同样查(以上 2026-12-22 起)。

覆盖范围 —— 按中文剩得多不多,分两种查法(2026-12-22 起)。

一、剩得少的:注释以外的中文字面量一律报,是数据的写进例外登记。不看它流到哪里,所以先存进变量、放进列表、经过几层
函数再打印的也漏不掉。
  C++         全部,含 UE 配表模板;static_assert(编译期报错)与 throw 语句除外。
  Go          go/ 各服务与两个生成器(GO_OUTPUT_CALLS_ONLY)以外的全部,即 robot、各服务的 cmd 工具、tools、deploy。
              go/ 各服务的由 tools/scripts/tests/test_go_no_display_text_to_client.py 逐条登记,同样每次提交都跑。
  Java        GM 后台(java/gm_admin,界面与接口文案本来就是中文)以外的全部;throw 语句与异常构造除外。
  Shell       全部,含 Dockerfile、Git 钩子与 heredoc 正文。
  批处理      全部(.bat / .cmd,含仓库根目录下的启动脚本)。

二、剩得多的:只报会打印出来的。
  Go          logx.* / log.*、zap 风格的 Debug..Fatal 及其
              f / w / ln 变体、panic(...)、fmt.Print*、fmt.Fprint*(os.Stdout | os.Stderr, ...);以及错误值
              errors.New、fmt.Errorf、status.Error / Errorf / New / Newf(负责人 2026-12-07 定:错误会被拼进
              日志和跨服务的 gRPC 状态,同样用英文;面向玩家的文字只走 tip 码与本地化表)。调用内层的字面量
              一并算,例如 logx.Errorf("...: %v", fmt.Errorf("中文")) 或 errors.New(fmt.Sprintf("中文"))。
              实现 error 接口的 func (e T) Error() string 方法体里的字面量同样算(2026-12-08 补:自定义
              错误类型的文案就是错误值,与 errors.New 同口径)。同一个包里格式化包装函数的调用点同样算
              (2026-12-08 补,口径参照 go vet 的 printf 检查):最后两个参数是 format string, args ...any,
              把它们一并转交给 fmt.Sprintf / fmt.Errorf / 日志的 *f 方法等,结果落到错误或日志上,如
              notAllowed("...", args...)、orderingStepFail(step, "...", args...),判据见 go_format_wrappers;
              赋给变量的函数字面量同样算(2026-12-08 补),如 robot 各场景的
              fail := func(step, format string, args ...any)。
              flag 帮助、用法说明与指标 Help 同样算(负责人 2026-12-18 定,与日志同口径):flag 包与 FlagSet
              上定义 flag 的调用(FlagSet 指本文件里用 flag.NewFlagSet(...) 赋值或声明成 *flag.FlagSet 的名字),
              X.Usage = func() 的函数体,fmt.Fprint*(X.Output(), ...),名字含 usage 的常量与变量的字符串值,
              复合字面量里 Help: 键的值(Prometheus / go-zero 指标),以及 prometheus.NewDesc(...)。
  Java        log / LOG / logger / LOGGER 的 trace / debug / info / warn / error、System.out / System.err;
              Micrometer 各类 Meter.builder(...) 链上的 description(...)(指标说明,2026-12-18 起)。
  Python      print(写到文件的 print(..., file=f) 除外)、logging / logger 的级别方法、
              sys.exit / SystemExit / sys.stdout|stderr.write、argparse 的 parser.error / parser.exit,
              以及把参数直接交给这些调用的包装函数(如 fail())的调用点,定义在本文件里或从仓库里别的脚本导入
              (from mail_xlsx_patch import fail,2026-12-22 起)都算;argparse 的 ArgumentParser /
              add_argument / add_parser / add_subparsers / add_argument_group / add_mutually_exclusive_group
              调用里 help / description / epilog / usage / title / metavar 关键字参数与 add_argument_group 的
              位置参数(命令行帮助,2026-12-18 起;choices、default 这类取值不算)。
              先攒起来再打印的同样算(2026-12-22 起):同一个函数里先赋给变量、加进列表或字典,或由本文件的函数
              return,最后进了上述输出的字面量(plan.append("...") 之后 print("\\n".join(plan))),判据与不算的
              情形见 _py_collected_texts;往 x.errors / x.warnings 里加的字面量也算,校验结果由别的模块写进日志。
  PowerShell  Write-Host / Write-Warning / Write-Error / Write-Output / Write-Verbose / Write-Information 与
              [Console]::Error.WriteLine 这一组打印的文字:直接写在语句里的(含括号内跨行、反引号续行、
              "..." | Write-Host),以及先存进变量、对象属性、列表,或由函数返回、当参数传入,后来才打印的
              (2026-12-22 起)。从输出语句往回追到写死的文字为止,所有脚本一起追,见 _PsTextFlow。
  YAML        工作流与部署清单里内嵌脚本的 echo / printf / Write-* 所在行(2026-12-22 起),写进
              $GITHUB_STEP_SUMMARY 的不算;compose 必填变量 ${VAR:?说明} 的说明(2026-12-24 起)。

不在范围(沿用 946ffd216 与 2026-11-10 的口径,这些可以是中文):
  注释与文档字符串(argparse 的 description=__doc__ 复用的是文档字符串,同样不算);C++ / Java 的 throw、
  C++ static_assert、PowerShell throw、Python raise XxxError,哪怕它后来被 catch 住再打印(Go 的错误值
  2026-12-07 起在范围内,见上;同一段文字既打印又抛出的,按打印算);客户端可见文案;配置与数据文件;告警
  annotation;PowerShell 基于注释的帮助(它是注释);测试代码;生成代码;CI 步骤摘要。flag 帮助、用法说明与指标
  Help 2026-12-18 起在范围内,见上。

还看不到的:Python 里由别的文件的函数 return 过来再打印的、经过类方法的、放在字典里由 json.dumps 整份打出来的;
  GO_OUTPUT_CALLS_ONLY 的两个生成器、GM 后台与 YAML 内嵌脚本里,先存进变量再打印的。2026-12-24 逐条查过,现有代码里
  都没有;新代码评审时照 §2 口径核对,口径、实例与普查的办法见 docs/design/go-error-text-english.md §4 与 §13。

例外登记:tools/scripts/log_text_english_allowlist.txt,一行一条「路径<TAB>源码行里的一段原文<TAB>原因」,
按路径 + 原文子串匹配(行号会漂移,不按行号)。没有命中任何发现的登记项同样判红,防止清单只增不减。

用法:python3 tools/scripts/check_log_text_english.py [--root <仓库根>]
退出码:0 = 干净;1 = 有违规或失效的登记项;2 = 用法或环境错误。
"""
from __future__ import annotations

import argparse
import ast
import functools
import os
import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

CJK = re.compile(r'[　-〿㐀-䶿一-鿿豈-﫿＀-￯\ufffd]')  # \ufffd:不是合法 UTF-8 的字节,多半是按 GBK 存的中文

SCAN_ROOTS = ('go', 'cpp', 'java', 'robot', 'tools', 'deploy', '.githooks', '.github')
SKIP_DIR_NAMES = {'vendor', 'third_party', 'thirdparty', 'external', 'node_modules', 'generated',
                  '__pycache__', 'target', '.git'}
ALLOWLIST_REL = 'tools/scripts/log_text_english_allowlist.txt'
PLAIN_LITERAL = 'string literal'  # 文件头第一种查法报出来的:不在输出调用里,也没有登记


@dataclass(frozen=True)
class Finding:
    path: str
    line: int
    language: str
    sink: str
    line_text: str

    def render(self) -> str:
        text = self.line_text.strip()
        if len(text) > 160:
            text = text[:160] + '...'
        return f'{self.path}:{self.line}: [{self.language} {self.sink}] {text}'


@dataclass(frozen=True)
class AllowEntry:
    path: str
    fragment: str
    reason: str
    source_line: int


# ─────────────────────────────────────────────────────────────────────────────
# 文件筛选
# ─────────────────────────────────────────────────────────────────────────────

def list_candidate_files(root: Path) -> list[str]:
    """优先用 git 列出受跟踪与未忽略的新文件;没有 git 时退回目录遍历。仓库根目录只列文件(启动脚本、Dockerfile)。"""
    try:
        out = subprocess.run(['git', '-C', str(root), 'ls-files', '-co', '--exclude-standard', '--', *SCAN_ROOTS,
                              ':(glob)*'],
                             capture_output=True, check=True, env=dict(os.environ, GIT_NO_LAZY_FETCH='1'))
        files = [p for p in out.stdout.decode('utf-8', 'replace').split('\n') if p]
        return sorted(set(files))
    except (OSError, subprocess.CalledProcessError):
        files = [p.name for p in root.iterdir() if p.is_file()]
        for top in SCAN_ROOTS:
            for dirpath, dirnames, filenames in os.walk(root / top):
                dirnames[:] = [d for d in dirnames if d not in SKIP_DIR_NAMES]
                for name in filenames:
                    files.append(Path(dirpath, name).relative_to(root).as_posix())
        return sorted(files)


def is_excluded_path(rel: str) -> bool:
    parts = rel.split('/')
    if len(parts) > 1 and parts[0] not in SCAN_ROOTS:
        return True
    if rel.startswith('tools/scripts/third_party/'):
        return False  # 本仓自己写的三方库构建与校验脚本,不是引入的三方代码
    return any(p in SKIP_DIR_NAMES for p in parts[:-1])


def is_test_path(rel: str) -> bool:
    name = rel.rsplit('/', 1)[-1]
    parts = rel.split('/')[:-1]
    if any(p in ('tests', 'test', 'testdata') for p in parts) or '/src/test/' in rel:
        return True
    return (name.endswith('_test.go') or name.endswith('.tests.ps1') or name.endswith('Test.java')
            or name.endswith('Tests.java') or (name.startswith('test_') and name.endswith('.py'))
            or name.endswith('_test.py') or name == 'conftest.py')


# 生成物的标记写在注释行开头。只在字符串或说明文字里提到它的是手写文件(如 protogen 的生成器源码),照查。
GENERATED_MARK = re.compile(r'(?m)^\s*(?://|#|\*)\s*(?:(?:Code g|G)enerated by\b.*)?DO NOT EDIT')
CODE_TEMPLATE = re.compile(r'\.(?:j2|tmpl)$')  # 代码模板:ue_config.cpp.j2、robot_rpc.go.tmpl


def is_generated_source(rel: str, src: str) -> bool:
    name = rel.rsplit('/', 1)[-1]
    if CODE_TEMPLATE.search(name):
        return False  # 模板里的标记是写给生成物的,模板自己是手写的
    return '.pb.' in name or name.endswith('_pb2.py') or GENERATED_MARK.search(src[:2000]) is not None


def language_of(rel: str) -> str | None:
    low = rel.rsplit('/', 1)[-1].lower()
    # 先认 Dockerfile 与钩子,再看扩展名:Dockerfile.cpp、Dockerfile.go 不是源码。
    if low.endswith('dockerfile') or low.startswith('dockerfile.') or rel.startswith('.githooks/'):
        return 'shell'
    low, templated = CODE_TEMPLATE.subn('', low)
    if low.endswith('.go'):
        return 'go'
    if low.endswith(('.cpp', '.cc', '.h', '.hpp', '.inl', '.ipp')):
        return 'cpp'
    if low.endswith('.java'):
        return 'java'
    if low.endswith('.py'):
        return None if templated else 'python'  # Python 模板不是合法的 Python,解析不出语法树
    if low.endswith(('.ps1', '.psm1')):
        return 'powershell'
    if low.endswith(('.sh', '.bash')):
        return 'shell'
    if low.endswith(('.bat', '.cmd')):
        return 'batch'
    if low.endswith(('.yml', '.yaml')):
        return 'yaml'
    return None


# ─────────────────────────────────────────────────────────────────────────────
# Go
# ─────────────────────────────────────────────────────────────────────────────

GO_LOG_METHODS = {
    'Info', 'Infof', 'Infov', 'Infow', 'Infoln', 'Error', 'Errorf', 'Errorv', 'Errorw', 'Errorln',
    'Debug', 'Debugf', 'Debugv', 'Debugw', 'Debugln', 'Slow', 'Slowf', 'Slowv', 'Sloww',
    'Severe', 'Severef', 'Stat', 'Statf', 'Alert', 'Must', 'Mustf', 'Warn', 'Warnf', 'Warnw', 'Warnln',
    'Warning', 'Warningf', 'Fatal', 'Fatalf', 'Fatalw', 'Fatalln', 'Panic', 'Panicf', 'Panicw', 'Panicln',
    'DPanic', 'DPanicf', 'DPanicw', 'Print', 'Printf', 'Println',
}
# 不是日志器、但碰巧有同名方法的接收者:错误构造、测试对象、字符串工具。
GO_NON_LOG_RECEIVERS = {'fmt', 'status', 'errors', 'xerrors', 'pkgerrors', 'grpcstatus', 't', 'b', 'tb', 'f',
                        'strings', 'bytes'}
# 错误值构造(2026-12-07 起在范围内,见文件头)。
GO_ERROR_CONSTRUCTORS = {'errors.New', 'fmt.Errorf', 'status.Error', 'status.Errorf', 'status.New', 'status.Newf'}
# 实现 error 接口的方法体(2026-12-08 起在范围内,见文件头)。
GO_ERROR_METHOD_SINK = 'Error() string'
# flag 帮助、用法说明与指标 Help(2026-12-18 起在范围内,见文件头)。
GO_FLAG_DEFINERS = {'Bool', 'BoolVar', 'BoolFunc', 'Duration', 'DurationVar', 'Float64', 'Float64Var', 'Func', 'Int',
                    'IntVar', 'Int64', 'Int64Var', 'String', 'StringVar', 'TextVar', 'Uint', 'UintVar', 'Uint64',
                    'Uint64Var', 'Var'}
GO_USAGE_FUNC_SINK = 'Usage func'
GO_USAGE_TEXT_SINK = 'usage text'
GO_METRIC_HELP_SINK = 'metric Help'
GO_USAGE_NAME = re.compile(r'(?i)usage')


def _go_tokens(src: str) -> list[tuple[str, int, int, int]]:
    toks = []
    i, n, line = 0, len(src), 1
    while i < n:
        c = src[i]
        if c == '\n':
            line += 1
            i += 1
            continue
        if c in ' \t\r﻿':
            i += 1
            continue
        if src.startswith('//', i):
            j = src.find('\n', i)
            i = n if j < 0 else j
            continue
        if src.startswith('/*', i):
            j = src.find('*/', i + 2)
            j = n if j < 0 else j + 2
            line += src.count('\n', i, j)
            i = j
            continue
        if c == '"':
            j = i + 1
            while j < n and src[j] not in '"\n':
                j += 2 if src[j] == '\\' else 1
            toks.append(('str', i, j + 1, line))
            i = j + 1
            continue
        if c == '`':
            j = src.find('`', i + 1)
            j = n if j < 0 else j + 1
            toks.append(('str', i, j, line))
            line += src.count('\n', i, j)
            i = j
            continue
        if c == "'":
            j = i + 1
            while j < n and src[j] not in "'\n":
                j += 2 if src[j] == '\\' else 1
            toks.append(('rune', i, j + 1, line))
            i = j + 1
            continue
        if c.isalpha() or c == '_':
            j = i
            while j < n and (src[j].isalnum() or src[j] == '_'):
                j += 1
            toks.append(('ident', i, j, line))
            i = j
            continue
        if c.isdigit():
            j = i
            while j < n and (src[j].isalnum() or src[j] in '._'):
                j += 1
            toks.append(('num', i, j, line))
            i = j
            continue
        toks.append(('punct', i, i + 1, line))
        i += 1
    return toks


def _go_callee(src: str, toks: list, k: int) -> str | None:
    """k 是 '(' 的下标;返回调用名,如 logx.Errorf、l.Logger.Infof、logger.Global.Warn。"""
    j = k - 1
    if j < 0 or toks[j][0] != 'ident':
        return None
    start, end = toks[j][1], toks[j][2]
    j -= 1
    while j >= 1 and src[toks[j][1]:toks[j][2]] == '.':
        prev = j - 1
        if toks[prev][0] == 'ident':
            start = toks[prev][1]
            j = prev - 1
            continue
        if src[toks[prev][1]:toks[prev][2]] == ')':
            depth, q = 0, prev
            while q >= 0:
                tq = src[toks[q][1]:toks[q][2]]
                if tq == ')':
                    depth += 1
                elif tq == '(':
                    depth -= 1
                    if depth == 0:
                        break
                q -= 1
            if q - 1 >= 0 and toks[q - 1][0] == 'ident':
                start = toks[q - 1][1]
                j = q - 2
                continue
        break
    return src[start:end]


def _go_first_arg(src: str, toks: list, k: int) -> str:
    depth, out = 0, []
    for t in toks[k + 1:]:
        tt = src[t[1]:t[2]]
        if tt in '([{':
            depth += 1
        elif tt in ')]}':
            if depth == 0:
                break
            depth -= 1
        elif tt == ',' and depth == 0:
            break
        out.append(tt)
    return ''.join(out)


def _go_opens_error_method(src: str, toks: list, k: int) -> bool:
    """k 是 '{' 的下标;它是否打开 func (接收者) Error() string 的方法体(同名的包级函数不算)。"""
    return k >= 5 and [src[t[1]:t[2]] for t in toks[k - 5:k]] == [')', 'Error', '(', ')', 'string']


def _go_sink(callee: str | None, first_arg: str) -> str | None:
    if not callee:
        return None
    if callee == 'panic':
        return 'panic'
    if callee in GO_ERROR_CONSTRUCTORS:
        return callee
    parts = callee.split('.')
    head, last = parts[0], parts[-1]
    if head in ('logx', 'log'):
        return callee
    if head == 'fmt':
        if last in ('Print', 'Printf', 'Println'):
            return callee
        # X.Output() 是 flag 包打印用法说明的去处(默认标准错误)。
        if last in ('Fprint', 'Fprintf', 'Fprintln') and (first_arg in ('os.Stdout', 'os.Stderr')
                                                          or first_arg.endswith('.Output()')):
            return callee
        return None
    if callee == 'prometheus.NewDesc':
        return callee
    if last in GO_LOG_METHODS and len(parts) >= 2 and head not in GO_NON_LOG_RECEIVERS:
        return callee
    return None


# printf 类调用:把格式串与参数拼成文字。格式化包装函数只认把格式参数转交给它们(或另一个包装函数)的。
GO_PRINTF_FUNCS = {'fmt.Sprintf', 'fmt.Errorf', 'fmt.Printf', 'fmt.Fprintf', 'status.Errorf', 'status.Newf'}
# 预筛:有参数列表以 ...any / ...interface{} 结尾的文件才可能定义格式化包装函数,其余文件不必切记号。
GO_VARIADIC_ANY_PARAM = re.compile(r'\.\.\.\s*(?:any|interface\s*\{\s*\})\s*\)')


def _go_close(src: str, toks: list, k: int) -> int:
    """k 是开括号的下标;返回与它配对的闭括号下标(配不上时返回最后一个记号)。"""
    depth = 0
    for j in range(k, len(toks)):
        if toks[j][0] != 'punct':
            continue
        ch = src[toks[j][1]]
        if ch in '([{':
            depth += 1
        elif ch in ')]}':
            depth -= 1
            if depth == 0:
                return j
    return len(toks) - 1


def _go_assigned_name(src: str, toks: list, k: int) -> str | None:
    """k 是 func;它是赋给变量的函数字面量(name := func(...)、name = func(...)、var name = func(...))时返回 name,
    如 robot 各场景的 fail / pass / skip。简化:闭包只在定义它的函数里可见,这里与具名包装函数一样按同包同名配对,
    同包别处若有同名的非包装调用会多报(2026-12-08 全仓实测多报 0 条);出现误报再按定义它的函数收窄作用域。"""
    def text(j: int) -> str:
        return src[toks[j][1]:toks[j][2]] if j >= 0 else ''

    if text(k - 1) != '=':
        return None
    j = k - 3 if text(k - 2) == ':' else k - 2
    if j < 0 or toks[j][0] != 'ident' or text(j - 1) == '.':
        return None
    return text(j)


def _go_format_funcs(src: str, toks: list):
    """逐个产出最后两个参数是「F string, A ...any(或 ...interface{})」的函数声明:
    (名字, F, A, 结果类型是否就是 error, 函数体左花括号下标, 函数体右花括号下标)。
    方法的名字前加点(.name),只与 x.name(...) 形式的调用点配对;包级函数只与裸调用 name(...) 配对。"""
    n = len(toks)

    def text(j: int) -> str:
        return src[toks[j][1]:toks[j][2]]

    for k in range(n - 1):
        if toks[k][0] != 'ident' or text(k) != 'func':
            continue
        j, prefix = k + 1, ''
        name = _go_assigned_name(src, toks, k) if text(j) == '(' else None
        if name is None:
            if text(j) == '(':  # 方法接收者;没赋给变量的函数字面量 func(...) 后面没有名字,下面自然跳过
                j, prefix = _go_close(src, toks, j) + 1, '.'
            if j >= n or toks[j][0] != 'ident':
                continue
            name, j = prefix + text(j), j + 1
            if j < n and text(j) == '[':  # 类型参数
                j = _go_close(src, toks, j) + 1
        if j >= n or text(j) != '(':
            continue
        close = _go_close(src, toks, j)
        groups: list[list[str]] = [[]]
        depth = 0
        for q in range(j + 1, close):
            tq = text(q)
            if toks[q][0] == 'punct' and tq in '([{':
                depth += 1
            elif toks[q][0] == 'punct' and tq in ')]}':
                depth -= 1
            if tq == ',' and depth == 0:
                groups.append([])
            else:
                groups[-1].append(tq)
        last = groups[-1]
        if (len(groups) < 2 or len(groups[-2]) != 2 or groups[-2][1] != 'string' or len(last) < 5
                or last[1:4] != ['.', '.', '.'] or ''.join(last[4:]) not in ('any', 'interface{}')):
            continue
        body = close + 1
        while body < n and text(body) not in ('{', 'func'):  # 跳过结果类型;其中的 interface{} / struct{...} 整段跳过
            if text(body) in ('interface', 'struct') and body + 1 < n and text(body + 1) == '{':
                body = _go_close(src, toks, body + 1)
            body += 1
        if body >= n or text(body) != '{':
            continue
        returns_error = [text(q) for q in range(close + 1, body)] == ['error']
        yield name, groups[-2][0], last[0], returns_error, body, _go_close(src, toks, body)


def _go_calls_wrapper(callee: str | None, wrappers: set[str] | frozenset[str]) -> bool:
    if not callee:
        return False
    return ('.' + callee.rsplit('.', 1)[1] if '.' in callee else callee) in wrappers


def _go_forwards_format(src: str, toks: list, k: int, format_param: str, args_param: str) -> bool:
    """k 是调用的左括号;实参里是否同时用到格式参数与 args_param...(允许 "前缀 "+format 这类拼接)。"""
    words = [src[t[1]:t[2]] for t in toks[k + 1:_go_close(src, toks, k)]]
    return format_param in words and any(words[i:i + 4] == [args_param, '.', '.', '.'] for i in range(len(words)))


def _go_is_format_wrapper(src: str, toks: list, func: tuple, wrappers: set[str]) -> bool:
    """函数体里有没有一处 printf 类调用转交了格式参数与可变参数,而且结果落到错误或日志上:这个调用本身是
    错误构造或日志、嵌在它们里面、本身是另一个包装函数,或者包装函数的结果类型就是 error。"""
    _, format_param, args_param, returns_error, start, end = func
    stack: list[bool] = []
    for k in range(start + 1, end):
        if toks[k][0] != 'punct':
            continue
        ch = src[toks[k][1]]
        if ch == '(':
            callee = _go_callee(src, toks, k)
            first = _go_first_arg(src, toks, k) if callee and callee.startswith('fmt.Fprint') else ''
            sink = _go_sink(callee, first) is not None
            wrapper = _go_calls_wrapper(callee, wrappers)
            printf = wrapper or callee in GO_PRINTF_FUNCS or (sink and callee.endswith('f'))
            if (printf and (sink or wrapper or returns_error or any(stack))
                    and _go_forwards_format(src, toks, k, format_param, args_param)):
                return True
            stack.append(sink)
        elif ch in '{[':
            stack.append(False)
        elif ch in ')}]' and stack:
            stack.pop()
    return False


def go_format_wrappers(sources) -> frozenset[str]:
    """认出一个包(同一目录下的非测试 .go)里的格式化包装函数,口径参照 go vet 的 printf 检查:最后两个参数是
    format string, args ...any,把 format 与 args... 一并转交给 printf 类调用,结果落到错误或日志上(见
    _go_is_format_wrapper)。例如 trade 的 notAllowed、robot 的 orderingStepFail、tools/dbmove 的 refusedf;
    拼 SQL 的 exec(query string, args ...any) 不转交给 printf 类调用,不算。包装函数再套包装函数的,
    迭代到不再增加为止。"""
    funcs = []
    for src in sources:
        if GO_VARIADIC_ANY_PARAM.search(src):
            toks = _go_tokens(src)
            funcs.extend((src, toks, func) for func in _go_format_funcs(src, toks))
    wrappers: set[str] = set()
    grew = True
    while grew:
        grew = False
        for src, toks, func in funcs:
            if func[0] not in wrappers and _go_is_format_wrapper(src, toks, func, wrappers):
                wrappers.add(func[0])
                grew = True
    return frozenset(wrappers)


def _go_flag_sets(src: str, toks: list) -> set[str]:
    """本文件里能定义 flag 的名字:flag 包本身、flag.CommandLine,以及用 flag.NewFlagSet(...) 赋值或声明成
    *flag.FlagSet 的变量、参数与字段。只按名字配对,不分作用域。"""
    words = [src[t[1]:t[2]] for t in toks]
    names = {'flag', 'CommandLine'}
    for k in range(len(toks) - 4):
        if toks[k][0] != 'ident':
            continue
        rest = words[k + 1:k + 6]
        if (rest[:4] == ['*', 'flag', '.', 'FlagSet'] or (rest[0] == '=' and rest[1:4] == ['flag', '.', 'NewFlagSet'])
                or (rest[:2] == [':', '='] and rest[2:5] == ['flag', '.', 'NewFlagSet'])):
            names.add(words[k])
    return names


def _go_defines_flag(callee: str | None, flag_sets: set[str]) -> bool:
    parts = (callee or '').split('.')
    return len(parts) >= 2 and parts[-1] in GO_FLAG_DEFINERS and parts[-2] in flag_sets


def _go_opens_usage_func(src: str, toks: list, k: int) -> bool:
    """k 是 '{' 的下标;它是否打开 X.Usage = func() 的函数体。"""
    return k >= 6 and [src[t[1]:t[2]] for t in toks[k - 6:k]] == ['.', 'Usage', '=', 'func', '(', ')']


def _go_keyed_texts(src: str, toks: list) -> dict[int, str]:
    """不在调用括号里、同样打给人看的字符串:复合字面量里 Help: 键的值(指标说明),名字含 usage 的常量与变量
    的字符串值(用法说明)。返回 {字符串记号下标: 汇点名}。"""
    words = [src[t[1]:t[2]] for t in toks]
    n = len(toks)
    found: dict[int, str] = {}
    for k in range(n - 2):
        if toks[k][0] != 'ident':
            continue
        if words[k] == 'Help' and words[k + 1] == ':' and words[k + 2] != '=' and (k == 0 or words[k - 1] != 'case'):
            depth, j = 0, k + 2
            while j < n:
                if toks[j][0] == 'punct' and words[j] in '([{':
                    depth += 1
                elif toks[j][0] == 'punct' and words[j] in ')]}':
                    if depth == 0:
                        break
                    depth -= 1
                elif words[j] == ',' and depth == 0:
                    break
                elif toks[j][0] == 'str':
                    found[j] = GO_METRIC_HELP_SINK
                j += 1
        elif GO_USAGE_NAME.search(words[k]):
            j = k + 2 if words[k + 1] == ':' else k + 1  # usage := ... / usage = ...
            if words[j] != '=' or (j + 1 < n and words[j + 1] == '='):
                continue
            j += 1
            while j < n and (toks[j][0] == 'str' or words[j] == '+'):
                if toks[j][0] == 'str':
                    found[j] = GO_USAGE_TEXT_SINK
                j += 1
    return found


# 只查输出调用的 Go 代码:go/ 各服务(cmd 工具除外)的中文由 test_go_no_display_text_to_client.py 逐条登记;两个生成器里近
# 200 处中文是怪物名、美术说明和写进生成物的注释。别处的中文字面量一律报。
GO_OUTPUT_CALLS_ONLY = re.compile(r'go/(?!.*/cmd/)|tools/(?:battle_art_gen|proto_generator)/')


def scan_go(rel: str, src: str, wrappers: frozenset[str] | None = None) -> list[Finding]:
    """wrappers 是同一个包里的格式化包装函数(scan_repository 按目录汇总后传入);不传时只认本文件里定义的。"""
    otherwise = None if GO_OUTPUT_CALLS_ONLY.match(rel) else PLAIN_LITERAL
    toks = _go_tokens(src)
    if wrappers is None:
        wrappers = go_format_wrappers([src])
    flag_sets = _go_flag_sets(src, toks)
    keyed = _go_keyed_texts(src, toks)
    lines = src.split('\n')
    stack: list[str | None] = []
    findings = []
    for k, t in enumerate(toks):
        if t[0] == 'punct':
            ch = src[t[1]]
            if ch == '(':
                callee = _go_callee(src, toks, k)
                first = _go_first_arg(src, toks, k) if callee and callee.startswith('fmt.Fprint') else ''
                sink = _go_sink(callee, first)
                if sink is None and (_go_calls_wrapper(callee, wrappers) or _go_defines_flag(callee, flag_sets)):
                    sink = callee
                stack.append(sink)
            elif ch == '{' and _go_opens_error_method(src, toks, k):
                stack.append(GO_ERROR_METHOD_SINK)
            elif ch == '{' and _go_opens_usage_func(src, toks, k):
                stack.append(GO_USAGE_FUNC_SINK)
            elif ch in '{[':
                stack.append(None)
            elif ch in ')}]' and stack:
                stack.pop()
            continue
        if t[0] != 'str' or not CJK.search(src[t[1]:t[2]]):
            continue
        sinks = [s for s in stack if s]
        sink = sinks[-1] if sinks else keyed.get(k, otherwise)
        if sink:
            findings.append(Finding(rel, t[3], 'go', sink, lines[t[3] - 1]))
    return findings


# ─────────────────────────────────────────────────────────────────────────────
# C++
# ─────────────────────────────────────────────────────────────────────────────

def _cpp_tokens(src: str) -> list[tuple[str, int, int, int]]:
    toks = []
    i, n, line = 0, len(src), 1
    while i < n:
        c = src[i]
        if c == '\n':
            line += 1
            i += 1
            continue
        if c in ' \t\r\f\v﻿':
            i += 1
            continue
        if c == '\\' and i + 1 < n and src[i + 1] in '\r\n':
            i += 1
            continue
        if src.startswith('//', i):
            j = src.find('\n', i)
            i = n if j < 0 else j
            continue
        if src.startswith('/*', i):
            j = src.find('*/', i + 2)
            j = n if j < 0 else j + 2
            line += src.count('\n', i, j)
            i = j
            continue
        raw = re.match(r'(u8|u|U|L)?R"([^()\\ ]{0,16})\(', src[i:i + 24])
        if raw and (i == 0 or not (src[i - 1].isalnum() or src[i - 1] == '_')):
            marker = ')' + raw.group(2) + '"'
            j = src.find(marker, i + raw.end())
            j = n if j < 0 else j + len(marker)
            toks.append(('str', i, j, line))
            line += src.count('\n', i, j)
            i = j
            continue
        lit = re.match(r'(u8|u|U|L)?"', src[i:i + 3])
        if lit and (i == 0 or not (src[i - 1].isalnum() or src[i - 1] == '_') or lit.group(1) is None):
            j = i + lit.end()
            while j < n and src[j] not in '"\n':
                j += 2 if src[j] == '\\' else 1
            toks.append(('str', i, j + 1, line))
            i = j + 1
            continue
        if c == "'":
            j = i + 1
            while j < n and src[j] not in "'\n":
                j += 2 if src[j] == '\\' else 1
            toks.append(('char', i, j + 1, line))
            i = j + 1
            continue
        if c.isalpha() or c == '_':
            j = i
            while j < n and (src[j].isalnum() or src[j] == '_'):
                j += 1
            toks.append(('ident', i, j, line))
            i = j
            continue
        if c.isdigit():
            j = i
            while j < n and (src[j].isalnum() or src[j] in "._'"):
                j += 1
            toks.append(('num', i, j, line))
            i = j
            continue
        if c == '#':
            toks.append(('pp', i, i + 1, line))
            i += 1
            continue
        toks.append(('punct', i, i + 1, line))
        i += 1
    return toks


def scan_cpp(rel: str, src: str) -> list[Finding]:
    """static_assert 与 throw 语句(到分号为止)以外的中文字面量都报;多行的原始字符串报在第一处中文所在的行。"""
    lines = src.split('\n')
    findings = []
    exempt = False
    for kind, start, end, line in _cpp_tokens(src):
        text = src[start:end]
        if text == ';':
            exempt = False
        elif text in ('throw', 'static_assert'):
            exempt = True
        elif kind == 'str' and not exempt and (hit := CJK.search(text)):
            at = line + text.count('\n', 0, hit.start())
            findings.append(Finding(rel, at, 'cpp', PLAIN_LITERAL, lines[at - 1]))
    return findings


# ─────────────────────────────────────────────────────────────────────────────
# Java
# ─────────────────────────────────────────────────────────────────────────────

JAVA_LOG_RECEIVERS = {'log', 'LOG', 'logger', 'LOGGER', 'Log', 'LOGGER_AUDIT', 'auditLog', 'AUDIT_LOG'}
JAVA_LOG_METHODS = {'trace', 'debug', 'info', 'warn', 'error'}
JAVA_BACK_OFFICE = 'java/gm_admin/'  # GM 后台:200 多处界面与接口文案本来就是中文,只查输出调用
# 指标说明(2026-12-18 起在范围内):Micrometer 这些 Meter 的 builder(...) 链上的 description(...)。
JAVA_METER_TYPES = {'Counter', 'Gauge', 'Timer', 'DistributionSummary', 'LongTaskTimer', 'FunctionCounter',
                    'FunctionTimer', 'TimeGauge', 'MultiGauge'}


def _java_meter_description(toks: list, j: int) -> bool:
    """j 是方法名 description 的下标;往回找到语句开头,看它是不是挂在 Meter.builder(...) 链上。"""
    if j < 1 or toks[j - 1][1] != '.':
        return False
    for q in range(j - 2, 1, -1):
        if toks[q][0] == 'p' and toks[q][1] in ';{}':
            return False
        if toks[q][1] == 'builder' and toks[q - 1][1] == '.' and toks[q - 2][1] in JAVA_METER_TYPES:
            return True
    return False


def _java_tokens(src: str) -> list[tuple[str, str, int]]:
    toks = []
    i, n, line = 0, len(src), 1
    while i < n:
        c = src[i]
        if c == '\n':
            line += 1
            i += 1
            continue
        if c in ' \t\r﻿':
            i += 1
            continue
        if src.startswith('//', i):
            j = src.find('\n', i)
            i = n if j < 0 else j
            continue
        if src.startswith('/*', i):
            j = src.find('*/', i + 2)
            j = n if j < 0 else j + 2
            line += src.count('\n', i, j)
            i = j
            continue
        if src.startswith('"""', i):
            j = src.find('"""', i + 3)
            j = n if j < 0 else j + 3
            toks.append(('str', src[i:j], line))
            line += src.count('\n', i, j)
            i = j
            continue
        if c == '"':
            j = i + 1
            while j < n and src[j] not in '"\n':
                j += 2 if src[j] == '\\' else 1
            toks.append(('str', src[i:j + 1], line))
            i = j + 1
            continue
        if c == "'":
            j = i + 1
            while j < n and src[j] not in "'\n":
                j += 2 if src[j] == '\\' else 1
            toks.append(('chr', src[i:j + 1], line))
            i = j + 1
            continue
        if c.isalpha() or c in '_$':
            j = i
            while j < n and (src[j].isalnum() or src[j] in '_$'):
                j += 1
            toks.append(('id', src[i:j], line))
            i = j
            continue
        toks.append(('p', c, line))
        i += 1
    return toks


def _java_sink(toks: list, k: int) -> str | None:
    j = k - 1
    if j < 0 or toks[j][0] != 'id':
        return None
    if toks[j][1] == 'description' and _java_meter_description(toks, j):
        return 'description'
    parts = [toks[j][1]]
    j -= 1
    while j >= 1 and toks[j][1] == '.' and toks[j - 1][0] == 'id':
        parts.append(toks[j - 1][1])
        j -= 2
    parts.reverse()
    name = '.'.join(parts)
    if len(parts) >= 2 and parts[-1] in JAVA_LOG_METHODS and parts[-2] in JAVA_LOG_RECEIVERS:
        return name
    if name.startswith(('System.out.', 'System.err.')):
        return name
    return None


def scan_java(rel: str, src: str) -> list[Finding]:
    toks = _java_tokens(src)
    lines = src.split('\n')
    stack: list[str | None] = []
    findings = []
    exempt = False      # throw 语句或异常构造,到语句结束为止
    for k, (kind, text, line) in enumerate(toks):
        if kind == 'p':
            if text == '(':
                stack.append(_java_sink(toks, k))
            elif text == ')' and stack:
                stack.pop()
            elif text in ';{}':
                exempt = False
            continue
        if text == 'throw' or k and toks[k - 1][1] == 'new' and text.endswith(('Exception', 'Error')):
            exempt = True
        if kind != 'str' or not CJK.search(text):
            continue
        sinks = [s for s in stack if s]
        if sinks or not exempt and not rel.startswith(JAVA_BACK_OFFICE):
            findings.append(Finding(rel, line, 'java', sinks[-1] if sinks else PLAIN_LITERAL, lines[line - 1]))
    return findings


# ─────────────────────────────────────────────────────────────────────────────
# Python
# ─────────────────────────────────────────────────────────────────────────────

PY_LOG_METHODS = {'debug', 'info', 'warning', 'warn', 'error', 'exception', 'critical', 'fatal'}
PY_DIRECT_SINKS = {'print', 'sys.exit', 'SystemExit', 'exit', 'quit', 'sys.stderr.write', 'sys.stdout.write'}
# 命令行帮助(2026-12-18 起在范围内):argparse 这些调用里说明性的关键字参数,以及 add_argument_group 的位置参数。
PY_ARGPARSE_CALLS = {'ArgumentParser', 'add_argument', 'add_parser', 'add_subparsers', 'add_argument_group',
                     'add_mutually_exclusive_group'}
PY_ARGPARSE_TEXT_KEYWORDS = {'help', 'description', 'epilog', 'usage', 'title', 'metavar'}
PY_FUNCTION = (ast.FunctionDef, ast.AsyncFunctionDef)
_py_parse = functools.lru_cache(maxsize=None)(ast.parse)  # 一份源码要用三次:找包装函数、找导入、逐个字面量查
# 间接打印的文案(2026-12-22 起在范围内,见文件头)。校验结果对象上的诊断列表由别的模块逐条写进日志,往里加就算:
PY_REPORT_LIST_ADD = re.compile(r'\.(?:errors|warnings)\.(?:append|extend|insert)$')
PY_LIST_ADDERS = {'append', 'extend', 'insert'}
# 这些方法与函数把文字原样带过去;经过别的方法的按数据处理。
PY_TEXT_METHODS = {'join', 'format', 'strip', 'rstrip', 'lstrip', 'ljust', 'rjust', 'replace', 'split', 'splitlines',
                   'items', 'values', 'keys'}
PY_TEXT_FUNCS = {'str', 'repr', 'sorted', 'list', 'tuple', 'set', 'reversed', 'enumerate', 'zip'}


def _py_dotted(node: ast.AST) -> str | None:
    parts = []
    while isinstance(node, ast.Attribute):
        parts.append(node.attr)
        node = node.value
    if isinstance(node, ast.Name):
        parts.append(node.id)
        return '.'.join(reversed(parts))
    return None


def _py_is_sink(call: ast.Call) -> bool:
    name = _py_dotted(call.func)
    if not name:
        return False
    if name == 'print':
        # print(..., file=fh) 写的是文件内容,不是控制台。
        for kw in call.keywords:
            if kw.arg == 'file' and _py_dotted(kw.value) not in ('sys.stdout', 'sys.stderr'):
                return False
        return True
    if name in PY_DIRECT_SINKS:
        return True
    head, _, last = name.rpartition('.')
    if last in ('error', 'exit') and head.rpartition('.')[2].lower().endswith('parser'):
        return True  # argparse 的 parser.error / parser.exit 把说明打到标准错误
    return last in PY_LOG_METHODS and 'log' in head.lower()


def _py_argparse_text(call: ast.Call, name: str, child: ast.AST) -> bool:
    """child 是 call 的直接子节点(某个参数或 keyword);它是不是 argparse 调用里给人看的说明。"""
    if name.rpartition('.')[2] not in PY_ARGPARSE_CALLS:
        return False
    if isinstance(child, ast.keyword):
        return child.arg in PY_ARGPARSE_TEXT_KEYWORDS
    return name.endswith('add_argument_group') and child in call.args


@functools.lru_cache(maxsize=None)
def _py_output_wrappers(src: str) -> frozenset[str]:
    """src 里把参数直接交给输出调用的函数名,如 def fail(message): sys.exit(f'[ABORT] {message}')。"""
    try:
        tree = _py_parse(src)
    except SyntaxError:
        return frozenset()
    wrappers = set()
    for fn in ast.walk(tree):
        if not isinstance(fn, PY_FUNCTION):
            continue
        params = {a.arg for a in fn.args.args + fn.args.kwonlyargs}
        if fn.args.vararg:
            params.add(fn.args.vararg.arg)
        for node in ast.walk(fn):
            if isinstance(node, ast.Call) and _py_is_sink(node):
                used = {n.id for a in _py_arguments(node) for n in ast.walk(a) if isinstance(n, ast.Name)}
                if used & params:
                    wrappers.add(fn.name)
                    break
    return frozenset(wrappers)


def py_imported_wrappers(rel: str, src: str, sources: dict[str, str]) -> frozenset[str]:
    """rel 从仓库里别的脚本导入的输出包装函数,按它在 rel 里的写法返回(fail、as 后面的别名、模块名.fail)。

    sources 是全部 Python 源文件(路径 -> 内容)。脚本之间靠 sys.path 互相导入,所以先认同目录的文件,没有再按
    路径后缀找(core.schema_parity -> .../core/schema_parity.py)。"""
    def wrappers_of(module: str) -> set[str]:
        tail = module.replace('.', '/') + '.py'
        sibling = f"{rel.rpartition('/')[0]}/{tail}"
        paths = [sibling] if sibling in sources else [p for p in sources if p.endswith('/' + tail)]
        return set().union(*(_py_output_wrappers(sources[p]) for p in paths))

    try:
        tree = _py_parse(src)
    except SyntaxError:
        return frozenset()
    found: set[str] = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.ImportFrom) and node.module:
            known = wrappers_of(node.module)
            found.update(a.asname or a.name for a in node.names if a.name in known)
        elif isinstance(node, ast.Import):
            found.update(f'{a.asname or a.name}.{name}' for a in node.names for name in wrappers_of(a.name))
    return frozenset(found)


def _py_arguments(call: ast.Call) -> list[ast.AST]:
    return [*call.args, *(k.value for k in call.keywords)]


def _py_target_names(target: ast.AST) -> set[str]:
    """赋值或循环目标里的变量名;x[key] = ... 记在 x 上。"""
    if isinstance(target, ast.Name):
        return {target.id}
    if isinstance(target, (ast.Tuple, ast.List)):
        return set().union(*map(_py_target_names, target.elts))
    if isinstance(target, (ast.Starred, ast.Subscript)):
        return _py_target_names(target.value)
    return set()


def _py_text_leaves(expr: ast.AST | None) -> list[ast.AST]:
    """expr 的文字里会原样出现的变量与字面量。取字段、取单个下标、经过别的方法的都不算:那些是数据。
    按名字调用的函数记成变量「函数名()」,它 return 的文字从这里接上。"""
    if isinstance(expr, (ast.Name, ast.Constant)):
        return [expr]
    parts: list[ast.AST] = []
    if isinstance(expr, (ast.JoinedStr, ast.BoolOp)):
        parts = expr.values
    elif isinstance(expr, (ast.FormattedValue, ast.Starred)):
        parts = [expr.value]
    elif isinstance(expr, ast.BinOp):
        parts = [expr.left, expr.right]
    elif isinstance(expr, ast.IfExp):
        parts = [expr.body, expr.orelse]
    elif isinstance(expr, (ast.List, ast.Tuple)):
        parts = expr.elts
    elif isinstance(expr, ast.Subscript) and isinstance(expr.slice, ast.Slice):
        parts = [expr.value]
    elif isinstance(expr, (ast.GeneratorExp, ast.ListComp)):
        used = _py_text_names(expr.elt)
        parts = [expr.elt, *(g.iter for g in expr.generators if _py_target_names(g.target) & used)]
    elif isinstance(expr, ast.Call) and isinstance(expr.func, ast.Attribute) and expr.func.attr in PY_TEXT_METHODS:
        parts = [expr.func.value, *_py_arguments(expr)]
    elif isinstance(expr, ast.Call) and isinstance(expr.func, ast.Name):
        if expr.func.id not in PY_TEXT_FUNCS:
            return [ast.Name(id=f'{expr.func.id}()')]
        parts = _py_arguments(expr)
    return [leaf for part in parts for leaf in _py_text_leaves(part)]


def _py_text_names(expr: ast.AST | None) -> set[str]:
    return {leaf.id for leaf in _py_text_leaves(expr) if isinstance(leaf, ast.Name)}


def _py_scopes(tree: ast.Module) -> list[tuple[str, list[ast.AST]]]:
    """(函数名, 节点) 列表:最外层函数连同内嵌函数算一个作用域,函数之外的语句合成一个(函数名为空)。"""
    scopes, module_nodes, todo = [], [], list(tree.body)
    while todo:
        node = todo.pop()
        if isinstance(node, PY_FUNCTION):
            scopes.append((node.name, list(ast.walk(node))))
        else:
            module_nodes.append(node)
            todo.extend(ast.iter_child_nodes(node))
    return [*scopes, ('', module_nodes)]


def _py_collected_texts(tree: ast.Module, wrappers: frozenset[str]) -> list[tuple[str, ast.Constant]]:
    """先攒进变量、列表或由函数 return,后来才进输出调用的中文字面量:返回 (变量名或「函数名()」, 字面量)。

    从输出调用里的变量往回追来源(赋值、append / extend / insert、for 的遍历对象、函数的 return),追到没有新来源
    为止。变量按作用域区分,函数名全文件共用。两种不算:全大写的常量(数据表);直接写在 for 里的字面量(多是
    数据行)。"""
    shown = set()
    flows: list[tuple[set, set, list[ast.Constant]]] = []  # (接收文字的变量, 来源里的变量, 来源里的中文字面量)
    for index, (function_name, nodes) in enumerate(_py_scopes(tree)):
        def scoped(names: set[str], scope: int = index) -> set:
            return {n if n.endswith('()') else (scope, n) for n in names if not n.isupper()}

        def add_flow(targets: set, source: ast.AST | None) -> None:
            flows.append((targets, scoped(_py_text_names(source)),
                          [x for x in _py_text_leaves(source) if isinstance(x, ast.Constant)
                           and isinstance(x.value, str) and CJK.search(x.value)]))

        for node in nodes:
            if isinstance(node, ast.Assign):
                add_flow(scoped(set().union(*map(_py_target_names, node.targets))), node.value)
            elif isinstance(node, (ast.AugAssign, ast.AnnAssign)):
                add_flow(scoped(_py_target_names(node.target)), node.value)
            elif isinstance(node, (ast.For, ast.AsyncFor)):
                flows.append((scoped(_py_target_names(node.target)), scoped(_py_text_names(node.iter)), []))
            elif isinstance(node, ast.Return):
                add_flow({f'{function_name}()'}, node.value)
            elif isinstance(node, ast.Call):
                if _py_is_sink(node) or _py_dotted(node.func) in wrappers:
                    shown |= scoped(set().union(*map(_py_text_names, _py_arguments(node))))
                elif (isinstance(node.func, ast.Attribute) and node.func.attr in PY_LIST_ADDERS
                      and isinstance(node.func.value, ast.Name)):
                    for argument in node.args:
                        add_flow(scoped({node.func.value.id}), argument)

    while more := set().union(*(sources for targets, sources, _ in flows if targets & shown)) - shown:
        shown |= more
    return [(min(n if isinstance(n, str) else n[1] for n in targets & shown), text)
            for targets, _, texts in flows if targets & shown for text in texts]


def scan_python(rel: str, src: str, imported: frozenset[str] | None = None) -> list[Finding]:
    """imported 是从别的脚本导入的输出包装函数,见 py_imported_wrappers。"""
    try:
        tree = _py_parse(src)
    except SyntaxError as exc:
        return [Finding(rel, exc.lineno or 0, 'python', 'syntax-error', str(exc))]
    lines = src.split('\n')
    parents: dict[ast.AST, ast.AST] = {}
    for node in ast.walk(tree):
        for child in ast.iter_child_nodes(node):
            parents[child] = node
    wrappers = _py_output_wrappers(src) | (imported or frozenset())
    findings = [Finding(rel, text.lineno, 'python', f'{name} -> output', lines[text.lineno - 1])
                for name, text in _py_collected_texts(tree, wrappers)]
    for node in ast.walk(tree):
        if not (isinstance(node, ast.Constant) and isinstance(node.value, str)) or not CJK.search(node.value):
            continue
        child, p = node, parents.get(node)
        while p is not None and not isinstance(p, (*PY_FUNCTION, ast.ClassDef, ast.Module)):
            if isinstance(p, ast.Raise):
                break
            if isinstance(p, ast.Call):
                name = _py_dotted(p.func) or ''
                if (_py_is_sink(p) or name in wrappers or _py_argparse_text(p, name, child)
                        or PY_REPORT_LIST_ADD.search(name)):
                    findings.append(Finding(rel, node.lineno, 'python', name, lines[node.lineno - 1]))
                    break
            child, p = p, parents.get(p)
    return findings


# ─────────────────────────────────────────────────────────────────────────────
# PowerShell
# ─────────────────────────────────────────────────────────────────────────────

PS_OUTPUT_CMDLETS = {'write-host', 'write-warning', 'write-error', 'write-output', 'write-verbose', 'write-information'}
PS_CONSOLE_WRITE = re.compile(r'::(?:Out\.|Error\.)?Write(?:Line)?$', re.I)  # [Console]::Error.WriteLine(...)
PS_COMMAND_STARTS = {None, 'nl', ';', '(', '{', '|', '=', '&', '&&', '||', 'return', 'throw'}  # 这些后面的词是命令,不是实参
PS_CONTROL_WORDS = {'throw', 'if', 'elseif', 'else', 'while', 'do', 'until', 'for', 'switch', 'try', 'catch', 'finally',
                    'trap', 'exit', 'break', 'continue', 'using'}  # 这些语句自己没有值;花括号里的语句另算
PS_LINE_JOINERS = {'+', ',', '|', '=', '-f', '-join', '-and', '-or', '&&', '||'}  # 行尾是它们时,语句接到下一行
PS_KEEPS_INPUT = {'where-object', '?', 'select-object', 'sort-object', 'out-string', 'tee-object', 'get-unique'}
PS_VARIABLE = re.compile(r'\$\{?(?:(\w+):)?(\w+)\}?((?:\.\w+)*)')
PS_ADD_CALL = re.compile(r'(\$.+)\.(?:add|addrange|insert|append|appendline|push|enqueue)$', re.I)
PS_COMMENT = re.compile(r'(?:(?:^|[\s}])(?:#|//)|^\s*--\s).*')  # 写进文件的注释:行首或空白之后的 # 与 //,行首的 SQL --
PS_STDOUT, PS_NOWHERE = ('', '', 'stdout'), ('', '', 'nowhere')


def _ps_scan_dq(src: str, i: int) -> int:
    """i 指向开头的双引号;返回结束引号之后的下标。处理反引号转义、"" 与 $( ) 里嵌套的字符串。"""
    n = len(src)
    j = i + 1
    while j < n:
        c = src[j]
        if c == '`':
            j += 2
            continue
        if c == '"':
            if j + 1 < n and src[j + 1] == '"':
                j += 2
                continue
            return j + 1
        if c == '$' and j + 1 < n and src[j + 1] == '(':
            j = _ps_scan_subexpression(src, j + 2)
            continue
        j += 1
    return n


def _ps_scan_sq(src: str, i: int) -> int:
    n = len(src)
    j = i + 1
    while j < n:
        if src[j] == "'":
            if j + 1 < n and src[j + 1] == "'":
                j += 2
                continue
            return j + 1
        j += 1
    return n


def _ps_scan_subexpression(src: str, j: int) -> int:
    """j 指向 $( 之后;返回与之配对的 ) 之后的下标。"""
    n, depth = len(src), 1
    while j < n and depth:
        c = src[j]
        if c == '"':
            j = _ps_scan_dq(src, j)
            continue
        if c == "'":
            j = _ps_scan_sq(src, j)
            continue
        if c == '(':
            depth += 1
        elif c == ')':
            depth -= 1
        j += 1
    return j


def _ps_tokens(src: str) -> list[tuple[str, str, int]]:
    toks: list[tuple[str, str, int]] = []
    i, n, line = 0, len(src), 1
    while i < n:
        c = src[i]
        if c == '\n':
            toks.append(('nl', '\n', line))
            line += 1
            i += 1
            continue
        if c in ' \t\r﻿':
            i += 1
            continue
        if c == '`' and i + 1 < n and src[i + 1] in '\r\n':
            # 反引号续行:吃掉换行,语句继续。
            i += 1
            while i < n and src[i] in '\r':
                i += 1
            if i < n and src[i] == '\n':
                line += 1
                i += 1
            continue
        if src.startswith('<#', i):
            j = src.find('#>', i + 2)
            j = n if j < 0 else j + 2
            line += src.count('\n', i, j)
            i = j
            continue
        if c == '#':
            j = src.find('\n', i)
            i = n if j < 0 else j
            continue
        if c == '@' and i + 1 < n and src[i + 1] in '"\'':
            quote = src[i + 1]
            eol = src.find('\n', i)
            if eol >= 0 and src[i + 2:eol].strip() == '':
                end = src.find('\n' + quote + '@', eol)
                if end < 0:
                    end = n - 1
                end = min(n, end + 3)
                toks.append(('str', src[i:end], line))
                line += src.count('\n', i, end)
                i = end
                continue
        if c == '"':
            j = _ps_scan_dq(src, i)
            toks.append(('str', src[i:j], line))
            line += src.count('\n', i, j)
            i = j
            continue
        if c == "'":
            j = _ps_scan_sq(src, i)
            toks.append(('str', src[i:j], line))
            line += src.count('\n', i, j)
            i = j
            continue
        if src.startswith('&&', i) or src.startswith('||', i):
            toks.append(('punct', src[i:i + 2], line))
            i += 2
            continue
        if c in '(){}[];|,=+':
            toks.append(('punct', c, line))
            i += 1
            continue
        j = i
        while j < n and src[j] not in ' \t\r\n(){}[];|,=+"\'`#':
            j += 1
        if j == i:
            j = i + 1
        toks.append(('word', src[i:j], line))
        i = j
    return toks


class _PsTextFlow:
    """文字怎样流到输出语句:先记下每个变量、返回值的来源,再从输出语句往回找写死的文字(printed)。

    PowerShell 里不进 throw 的中文还有 300 多处,多数是数据,没法像 C++ 那样逐条登记;而诊断常由 lib/*.ps1 的函数拼好、
    放进返回对象的 Reason,再由另一个脚本 Write-Warning。只看单条语句会漏掉大半,所以跨函数、跨文件追。

    节点是 (文件, 函数, 变量);函数为空 = 脚本层的变量,变量为空 = 这个函数的返回值。feeds[节点] 是它的来源列表,每条是
    (存进哪个属性, 来源):@{ Reason = "..." } 存进 ('reason',),整体赋值存进 ();来源是写死的文字 (文件, 行, 原文),或另一个
    节点的某个属性 (节点, 属性)。分属性是为了 $result.Commit 被打印时,不把同一个对象里的 Reason 也算上。

    只是近似:同名变量在一个函数里不分先后;同一个函数的所有调用点共用形参,所以报告里的输出位置可能是另一处调用的。
    """

    def __init__(self, sources: dict[str, str]):
        tokens = {rel: _ps_tokens(src) for rel, src in sources.items()}
        self.files_defining: dict[str, list[str]] = {}
        self.params: dict[tuple, list[str]] = {}
        self.feeds: dict[tuple, list] = {}
        self.outputs: list[tuple] = []
        self.positional: list[tuple] = []
        for rel, toks in tokens.items():
            for (_, word, _), (_, name, _) in zip(toks, toks[1:]):
                if word.lower() in ('function', 'filter'):
                    self.files_defining.setdefault(name.lower(), []).append(rel)
        for rel, toks in tokens.items():
            self._walk(rel, toks, '', PS_STDOUT, PS_NOWHERE)
        for callee, value in self.positional:      # 读完全部文件才知道每个函数有哪些形参
            for name in self.params.get(callee, ()):
                self._feed((*callee, name), value)

    # ── 切语句 ──

    def _walk(self, rel, toks, func, receiver, item):
        """receiver:没有人接的值交给谁(函数体里是返回值,$x = if (..) {..} 的花括号里是 $x);item:$_ 指什么。"""
        stmt, opens = [], []      # opens 的元素:None = 括号或 @{ },否则是外层语句的状态
        for k, tok in enumerate(toks):
            kind, text, line = tok
            punct = text if kind == 'punct' else ''
            if punct in ('(', '[') or punct == '{' and k and toks[k - 1][1] in ('@', '$'):
                opens.append(None)
            elif punct == '{':
                opens.append((func, receiver, item, stmt))
                func, receiver, item = self._enter_block(rel, func, receiver, item, stmt)
                stmt = []
                continue
            elif punct in (')', ']', '}') and opens:
                outer = opens.pop()
                if outer is not None:
                    self._statement(rel, func, receiver, item, stmt)
                    func, receiver, item, stmt = outer
                    tok = ('block', '{}', line)
            elif not (opens and opens[-1] is None) and (kind == 'nl' or punct == ';'):
                following = next((t[1].lower() for t in toks[k + 1:k + 40] if t[0] != 'nl'), '')
                joined = stmt and stmt[-1][1].lower() in PS_LINE_JOINERS and [t[1] for t in stmt[-2:]] != ['+', '+']
                if kind == 'nl' and (joined or following in ('|', 'else', 'elseif', 'catch', 'finally')):
                    continue
                self._statement(rel, func, receiver, item, stmt)
                stmt = []
                continue
            stmt.append(tok)
        self._statement(rel, func, receiver, item, stmt)

    def _enter_block(self, rel, func, receiver, item, stmt):
        head = stmt[0][1].lower() if stmt else ''
        if head in ('function', 'filter') and len(stmt) > 1:
            func = stmt[1][1].lower()
            self._declare_params(rel, func, stmt[2:])
            return func, (rel, func, ''), PS_NOWHERE
        if head == 'catch':
            return func, receiver, PS_NOWHERE      # 这里的 $_ 是异常,异常文案不在范围内
        pipe = max((i for i, t in enumerate(stmt) if t[1] == '|'), default=None)
        command = stmt[pipe + 1][1].lower() if pipe is not None and pipe + 1 < len(stmt) else ''
        if command in ('foreach-object', '%', 'where-object', '?'):
            item = (rel, func, f'$_ {stmt[pipe][2]} {pipe} {len(self.outputs)} {len(self.feeds)}')
            self._feed(item, self._sources(rel, func, PS_NOWHERE, stmt[self._pipeline_start(stmt, pipe):pipe]))
            if command in ('where-object', '?'):
                return func, PS_NOWHERE, item      # 花括号里是条件,不是值
        target = self._target(rel, func, stmt)
        if target:
            receiver = target[0]
        elif head == 'return':
            receiver = (rel, func, '')
        elif self._output(stmt) is not None:
            receiver = PS_STDOUT
        return func, receiver, item

    @staticmethod
    def _pipeline_start(stmt, pipe):
        depth, start = 0, pipe
        while start > 0:
            text = stmt[start - 1][1] if stmt[start - 1][0] == 'punct' else ''
            depth += (text in (')', ']', '}')) - (text in ('(', '[', '{'))
            if depth < 0 or depth == 0 and text == '=':
                break
            start -= 1
        return start + (stmt[start][1].lower() == 'return')

    def _declare_params(self, rel, func, toks):
        depth = 0
        for i, (kind, text, _) in enumerate(toks):
            if kind == 'punct':
                depth += (text in ('(', '[', '{')) - (text in (')', ']', '}'))
            elif depth == 1 and text.startswith('$'):
                name = text[1:].lower()
                self.params.setdefault((rel, func), []).append(name)
                if [t[1] for t in toks[i + 1:i + 2]] == ['=']:
                    self._feed((rel, func, name), self._sources(rel, func, PS_NOWHERE, toks[i + 2:i + 3]))

    # ── 一条语句 ──

    def _statement(self, rel, func, receiver, item, stmt):
        head = stmt[0][1].lower() if stmt else ''
        if not stmt or head in ('function', 'filter'):
            return
        if head == 'param':
            self._declare_params(rel, func, stmt[1:])
            return
        self._pass_arguments(rel, func, item, stmt)
        if head in PS_CONTROL_WORDS:
            return
        output = self._output(stmt)
        if output is not None:
            piped = output and stmt[output - 1][1] == '|'      # "..." | Write-Host
            text = stmt[:output - 1] if piped else stmt[output + 1:]
            self.outputs.append((stmt[output][1], rel, stmt[output][2], self._sources(rel, func, item, text)))
            return
        if head == 'foreach':
            loop = next((i for i, t in enumerate(stmt) if t[1].startswith('$')), None)
            if loop is not None:
                self._feed(self._node(rel, func, item, stmt[loop][1])[0], self._sources(rel, func, item, stmt[loop + 1:]))
            return
        target = self._target(rel, func, stmt)
        if target:
            node, prop, start = target
            self._feed(node, self._sources(rel, func, item, stmt[start:]), prop)
        elif head == 'return':
            self._feed((rel, func, ''), self._sources(rel, func, item, stmt[1:]))
        elif self._has_value(rel, stmt):
            self._feed(receiver, self._sources(rel, func, item, stmt))

    def _has_value(self, rel, stmt):
        """没有人接的语句有没有值往外送:字符串、变量、括号、数组、对象与本仓函数有;方法调用、静态方法与别的命令不算。"""
        kind, text, _ = stmt[0]
        if kind == 'str':
            return [t[0] for t in stmt[1:]] != ['block']      # switch 的分支标签
        if text == '[':
            return not any(t[1].startswith('::') for t in stmt)
        if text.startswith('$'):
            return len(stmt) == 1 or stmt[1][1] != '('
        return text in ('(', '@', ',') or bool(self._called(rel, stmt, 0))

    @staticmethod
    def _output(stmt):
        for i, (kind, text, _) in enumerate(stmt):
            if kind == 'word' and (PS_CONSOLE_WRITE.match(text) or text.lower() in PS_OUTPUT_CMDLETS
                                   and (stmt[i - 1][1].lower() if i else None) in PS_COMMAND_STARTS):
                return i
        return None

    def _target(self, rel, func, stmt):
        """$x = ..、$x.P = ..、$x += ..、$x.Add(..) 的接收方:(节点, 属性, 值从第几个记号开始);都不是返回 None。"""
        depth, target = 0, None
        for i, (kind, text, _) in enumerate(stmt):
            if kind == 'word' and stmt[i + 1:] and stmt[i + 1][1] == '(':
                added = PS_ADD_CALL.match(text)
                if added and i < 6:
                    return (*self._node(rel, func, PS_NOWHERE, added[1]), i + 1)
            if kind == 'punct':
                depth += (text in ('(', '[', '{')) - (text in (')', ']', '}'))
                if text == '=' and depth == 0:
                    name = next((t[1] for t in stmt[:i] if t[1].startswith('$')), '$null')
                    target = (*self._node(rel, func, PS_NOWHERE, name), i + 1)
                    if name.lower() != '$null':      # $null = $x.Add(..):接着找后面的 Add
                        break
        return target

    def _node(self, rel, func, item, text):
        """变量写法 → (节点, 取的属性):$script:a.B.C → ((文件, '', 'a'), ('b', 'c'))。"""
        scope, name, props = PS_VARIABLE.match(text).groups()
        prop = tuple(props.lower().split('.')[1:])
        if name == '_':
            return item, prop
        if name.lower() == 'null' or (scope or '').lower() == 'env':
            return PS_NOWHERE, ()
        return (rel, '' if (scope or '').lower() in ('script', 'global') else func, name.lower()), prop

    def _feed(self, node, sources, prop=()):
        if node != PS_NOWHERE:
            self.feeds.setdefault(node, []).extend((prop + p, s) for p, s in sources)

    # ── 函数调用 ──

    def _called(self, rel, toks, i):
        """第 i 个记号是对本仓函数的调用时,返回 [(文件, 函数)]:本文件定义了就是它,否则是所有同名的。"""
        name = toks[i][1].lower()
        files = self.files_defining.get(name) if toks[i][0] == 'word' else None
        if not files or (toks[i - 1][1].lower() if i else None) not in PS_COMMAND_STARTS:
            return []
        return [(f, name) for f in ([rel] if rel in files else files)]

    @staticmethod
    def _command_end(toks, i):
        depth = 0
        for j in range(i + 1, len(toks)):
            kind, text, _ = toks[j]
            if depth == 0 and (kind == 'nl' or kind == 'punct' and text in (')', ']', '}', ';', '|', '&&', '||')):
                return j
            if kind == 'punct':
                depth += (text in ('(', '[', '{')) - (text in (')', ']', '}'))
        return len(toks)

    def _pass_arguments(self, rel, func, item, toks):
        """把实参记成形参的来源。具名实参按名字;位置实参不分第几个,算给每个形参。"""
        for i in range(len(toks)):
            for callee in self._called(rel, toks, i):
                end, j = self._command_end(toks, i), i + 1
                while j < end:
                    name = None
                    if toks[j][0] == 'word' and re.match(r'-[A-Za-z]', toks[j][1]):
                        name = toks[j][1][1:].lower()
                        j += 1
                        if ':' in name or j >= end or re.match(r'-[A-Za-z]', toks[j][1]):
                            continue      # -Switch:$x 与不带值的开关
                    start, depth = j, 0
                    while j < end:      # 一个实参:一个记号、一组括号,或用逗号连起来的几个
                        text = toks[j][1] if toks[j][0] == 'punct' else ''
                        depth += (text in ('(', '[', '{')) - (text in (')', ']', '}'))
                        j += 1
                        if depth == 0 and toks[j - 1][1] not in ('@', '$', ',') and not (j < end and toks[j][1] == ','):
                            break
                    value = self._sources(rel, func, item, toks[start:j])
                    if name is None:
                        self.positional.append((callee, value))
                    else:
                        self._feed((*callee, name), value)

    # ── 表达式的来源 ──

    def _sources(self, rel, func, item, toks):
        found, prop, i, operand = [], (), 0, 0      # operand:最近一个操作数从 found 的第几个开始
        opens = [((), 0, None)]      # 每层括号:(外层的属性, 这一层从 found 的第几个开始, 是下标时它所属操作数的起点)
        while i < len(toks):
            kind, text, line = toks[i]
            punct = text if kind == 'punct' else ''
            called = self._called(rel, toks, i)
            if called:
                operand = len(found)
                found += [(prop, ((*c, ''), ())) for c in called]
                i = self._command_end(toks, i)
                continue
            if kind == 'str':
                operand = len(found)
                if CJK.search(text):
                    found.append((prop, (rel, line, text)))
                if not text.lstrip('@').startswith("'"):
                    found += [(prop, s) for s in self._embedded(rel, func, item, text, line)]
            elif punct in ('(', '[', '{'):
                index = punct == '[' and i > 0 and (toks[i - 1][1].startswith('$') or toks[i - 1][1] in (')', ']'))
                opens.append((prop, len(found), operand if index else None))
            elif punct in (')', ']', '}') and len(opens) > 1:
                prop, start, operand = opens.pop()
                if operand is None:
                    operand = start
                else:
                    del found[start:]      # 下标本身不是值
                member = re.match(r'\.(\w+)$', toks[i + 1][1]) if toks[i + 1:] else None
                if member and not (toks[i + 2:] and toks[i + 2][1] == '('):      # (...).Reason、$x[0].Reason
                    found[operand:] = [(p, (s[0], (*s[1], member[1].lower()))) for p, s in found[operand:] if len(s) == 2]
            elif punct == '|' and (toks[i + 1][1].lower() if toks[i + 1:] else '') not in PS_KEEPS_INPUT:
                del found[opens[-1][1]:]      # 管道的值是最后一段的;ForEach-Object 花括号里的语句已经单独记过
            elif kind == 'word' and PS_VARIABLE.match(text):
                operand = len(found)
                node, wanted = self._node(rel, func, item, text)
                if toks[i + 1:] and toks[i + 1][1] == '(':
                    wanted = wanted[:-1]      # $x.Trim() 的值还是 $x 的
                found.append((prop, (node, wanted)))
            i += 1
            if punct in ('{', ';') or kind == 'nl':      # @{ Key = ... }:后面的值存进 Key
                while i < len(toks) and toks[i][0] == 'nl':
                    i += 1
                if [t[1] for t in toks[i + 1:i + 2]] == ['=']:
                    prop = (*opens[-1][0], toks[i][1].strip('"\'').lower())
                    opens[-1] = (opens[-1][0], len(found), None)
                    i += 2
        return found

    def _embedded(self, rel, func, item, text, line):
        """双引号字符串里的变量与 $( ) 子表达式。写在注释后面的不算:"# $Comment" 是写进文件的注释。"""
        found, i = [], text.find('$')
        while i >= 0:
            start = i
            sub = text.startswith('$(', i)
            m = None if sub else PS_VARIABLE.match(text, i)
            i = _ps_scan_subexpression(text, i + 2) if sub else i + 1
            commented = PS_COMMENT.search(text[text.rfind('\n', 0, start) + 1:start].lstrip('@"\''))
            if not commented and text[start - 1] != '`':
                if sub:
                    node = (rel, func, f'$( {line} {start} {len(self.feeds)}')
                    base = line + text.count('\n', 0, start) - 1
                    self._walk(rel, [(k, t, n + base) for k, t, n in _ps_tokens(text[start + 2:i - 1])], func, node, item)
                    found.append((node, ()))
                elif m:      # "$x.y" 只展开 $x
                    found.append((self._node(rel, func, item, m[0].split('.')[0])[0], ()))
            i = text.find('$', i)
        return found

    # ── 往回找 ──

    def printed(self) -> dict[tuple, tuple]:
        """{(文件, 行, 原文): (输出语句, 它的文件, 它的行, 是否直接写在输出语句里)};记最近的那条输出语句。"""
        found: dict[tuple, tuple] = {}
        seen: set[tuple] = set()
        queue: list[tuple] = []      # 边走边往后加,先进先出

        def visit(source, path, where):
            if len(source) == 3:
                if not path:      # path 非空 = 要的是字符串的属性,如 $list.Count,不是文字
                    found.setdefault(source, where)
                return
            node, path = source[0], (*source[1], *path)[:2]      # 只记两层:$x = $x.Next 会越接越长
            if node != PS_NOWHERE and not any((node, path[:n]) in seen for n in range(len(path) + 1)):
                seen.add((node, path))
                queue.append((node, path, where))

        for label, rel, line, sources in [*self.outputs, ('stdout', '', 0, self.feeds.get(PS_STDOUT, []))]:
            for _, source in sources:
                visit(source, (), (label, rel, line, len(source) == 3))
        for node, path, (label, rel, line, _) in queue:
            where = (label, rel, line, False)
            if node not in self.feeds and node[1] and node[2] not in self.params.get(node[:2], ()):
                visit(((node[0], '', node[2]), ()), path, where)      # 函数里没有赋过值:读的是脚本层的变量
            for prop, source in self.feeds.get(node, ()):
                shared = min(len(prop), len(path))
                if prop[:shared] == path[:shared]:
                    visit(source, path[len(prop):], where)
        return found


def scan_powershell(sources: dict[str, str]) -> list[Finding]:
    """sources(路径 -> 内容)一起查,因为文字常由 lib/*.ps1 的函数返回、由另一个脚本打印。报在每一行中文上,一行报一次。"""
    findings: dict[tuple[str, int], Finding] = {}
    for (rel, line, text), (label, at, at_line, direct) in _PsTextFlow(sources).printed().items():
        lines = sources[rel].split('\n')
        for n, part in enumerate(text.split('\n')):
            # 从别处流过来的整份清单(YAML、SQL)在 -DryRun 时会整个打印,里面的注释不算
            if CJK.search(part if direct else PS_COMMENT.sub('', part.lstrip('@"\''))):
                sink = label if direct else f'{label} at {at}:{at_line}' if at else label
                findings.setdefault((rel, line + n), Finding(rel, line + n, 'powershell', sink, lines[line + n - 1]))
    return list(findings.values())


# ─────────────────────────────────────────────────────────────────────────────
# Shell / Dockerfile、批处理、YAML
# ─────────────────────────────────────────────────────────────────────────────

BATCH_COMMENT = re.compile(r'(?i)(?:^|&)\s*@?(?:rem\b|::).*')
YAML_OUTPUT = re.compile(r'(^|[\s;&|({`])(echo|printf|Write-(?:Host|Output|Warning|Error|Verbose|Information))(\s|$)'
                         r'|\$\{\w+:?\?')  # compose 的 ${VAR:?说明}:变量没配时 docker compose 把说明打到标准错误
YAML_TEMPLATE = re.compile(r'\{\{.*?\}\}')  # {{ $value | printf "%.0f" }} 是告警与 Helm 模板,不是命令


def _sh_strip_comment(raw: str) -> str:
    quote, escaped = None, False
    for j, ch in enumerate(raw):
        if escaped:
            escaped = False
        elif ch == '\\' and quote != "'":
            escaped = True
        elif quote:
            if ch == quote:
                quote = None
        elif ch in '"\'':
            quote = ch
        elif ch == '#' and (j == 0 or raw[j - 1] in ' \t;'):
            return raw[:j]
    return raw


def scan_shell(rel: str, src: str) -> list[Finding]:
    return [Finding(rel, no, 'shell', PLAIN_LITERAL, raw) for no, raw in enumerate(src.split('\n'), start=1)
            if CJK.search(_sh_strip_comment(raw))]


def scan_batch(rel: str, src: str) -> list[Finding]:
    return [Finding(rel, no, 'batch', PLAIN_LITERAL, raw) for no, raw in enumerate(src.split('\n'), start=1)
            if CJK.search(BATCH_COMMENT.sub('', raw))]


def scan_yaml(rel: str, src: str) -> list[Finding]:
    """内嵌脚本里 echo / printf / Write-* 所在行,与 compose 的 ${VAR:?说明} 所在行。写进 $GITHUB_STEP_SUMMARY 的
    不算,整组重定向的 { echo ...; } >> "$GITHUB_STEP_SUMMARY" 也不算。"""
    findings: list[Finding] = []
    groups: list[int] = []      # 每层花括号开始时 findings 有几条
    for no, raw in enumerate(src.split('\n'), start=1):
        code = YAML_TEMPLATE.sub('', _sh_strip_comment(raw)).strip()
        summary = 'GITHUB_STEP_SUMMARY' in code
        if code.startswith('}') and groups:
            start = groups.pop()
            if summary:
                del findings[start:]
        if code.endswith('{'):
            groups.append(len(findings))
        if not summary and CJK.search(code) and YAML_OUTPUT.search(code):
            findings.append(Finding(rel, no, 'yaml', 'echo/printf/${VAR:?}', raw))
    return findings


SCANNERS = {
    'go': scan_go,
    'cpp': scan_cpp,
    'java': scan_java,
    'python': scan_python,
    'powershell': lambda rel, src: scan_powershell({rel: src}),
    'shell': scan_shell,
    'batch': scan_batch,
    'yaml': scan_yaml,
}


# ─────────────────────────────────────────────────────────────────────────────
# 例外登记
# ─────────────────────────────────────────────────────────────────────────────

def load_allowlist(path: Path) -> list[AllowEntry]:
    entries = []
    if not path.is_file():
        return entries
    for no, raw in enumerate(path.read_text(encoding='utf-8').split('\n'), start=1):
        line = raw.rstrip('\r')
        if not line.strip() or line.lstrip().startswith('#'):
            continue
        cols = line.split('\t')
        if len(cols) != 3 or not all(c.strip() for c in cols):
            raise ValueError(f'{ALLOWLIST_REL}:{no}: expected "path<TAB>fragment<TAB>reason", got {line!r}')
        entries.append(AllowEntry(cols[0].strip(), cols[1], cols[2].strip(), no))
    return entries


def apply_allowlist(findings: list[Finding], entries: list[AllowEntry]) -> tuple[list[Finding], list[AllowEntry]]:
    used: set[AllowEntry] = set()
    remaining = []
    for f in findings:
        hit = next((e for e in entries if e.path == f.path and e.fragment in f.line_text), None)
        if hit is None:
            remaining.append(f)
        else:
            used.add(hit)
    stale = [e for e in entries if e not in used]
    return remaining, stale


# ─────────────────────────────────────────────────────────────────────────────
# 入口
# ─────────────────────────────────────────────────────────────────────────────

def scan_file(rel: str, src: str, wrappers: frozenset[str] | None = None) -> list[Finding]:
    """单文件入口(单元测试直接调用):按路径决定语言与是否跳过。wrappers 是定义在别的文件里、本文件用得到的
    包装函数:Go 见 scan_go,Python 见 scan_python。"""
    if is_excluded_path(rel) or is_test_path(rel):
        return []
    language = language_of(rel)
    if language is None or not CJK.search(src) or is_generated_source(rel, src):
        return []
    shared = (wrappers,) if language in ('go', 'python') else ()
    found = SCANNERS[language](rel, src, *shared)
    # Python 的 AST 是广度优先遍历,按行号排一次,输出与测试都不依赖遍历顺序。
    return sorted(found, key=lambda f: f.line)


def _read_source(root: Path, rel: str) -> str | None:
    try:
        return (root / rel).read_text(encoding='utf-8-sig', errors='replace')
    except OSError:
        return None


def scan_repository(root: Path) -> list[Finding]:
    findings = []
    go_packages: dict[str, list[str]] = {}
    python_sources: dict[str, str] = {}
    powershell_sources: dict[str, str] = {}      # 没有中文的也要:中文可能经它的函数转手,或者由它打印
    for rel in list_candidate_files(root):
        language = language_of(rel)
        if is_excluded_path(rel) or is_test_path(rel) or language is None:
            continue
        if language == 'go':
            go_packages.setdefault(rel.rpartition('/')[0], []).append(rel)
            continue
        src = _read_source(root, rel)
        if src is None:
            continue
        if language == 'python':
            python_sources[rel] = src
        elif language == 'powershell' and not is_generated_source(rel, src):
            powershell_sources[rel] = src
        else:
            findings.extend(scan_file(rel, src))
    findings.extend(scan_powershell(powershell_sources))
    # Python 的包装函数常从另一个脚本导入(from mail_xlsx_patch import fail):读完全部 Python 文件再逐个查。
    for rel, src in python_sources.items():
        if CJK.search(src):
            findings.extend(scan_file(rel, src, py_imported_wrappers(rel, src, python_sources)))
    # Go 的格式化包装函数常定义在同一个包(目录)的另一个文件里:先按包认出包装函数,再逐文件查调用点。
    for rels in go_packages.values():
        sources = {}
        for rel in rels:
            src = _read_source(root, rel)
            if src is not None:
                sources[rel] = src
        if not any(CJK.search(src) for src in sources.values()):
            continue
        wrappers = go_format_wrappers(sources.values())
        for rel, src in sources.items():
            findings.extend(scan_file(rel, src, wrappers))
    findings.sort(key=lambda f: (f.path, f.line))
    return findings


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description='Fail when log / console output literals contain CJK text (AGENTS.md §2).')
    parser.add_argument('--root', default=str(Path(__file__).resolve().parents[2]), help='repository root')
    args = parser.parse_args(argv)
    root = Path(args.root).resolve()
    if not (root / 'AGENTS.md').is_file():
        print(f'error: {root} does not look like the repository root (AGENTS.md not found)', file=sys.stderr)
        return 2
    try:
        entries = load_allowlist(root / ALLOWLIST_REL)
    except ValueError as exc:
        print(f'error: {exc}', file=sys.stderr)
        return 2
    findings, stale = apply_allowlist(scan_repository(root), entries)
    for f in findings:
        print(f.render())
    for e in stale:
        print(f'{ALLOWLIST_REL}:{e.source_line}: stale allowlist entry (no finding matches): {e.path} {e.fragment!r}')
    if findings or stale:
        print(f'log text check FAILED: {len(findings)} CJK literal(s) that are printed or not registered as data, '
              f'{len(stale)} stale allowlist entr(ies). Write log text in English (AGENTS.md §2); see the header of '
              f'tools/scripts/check_log_text_english.py for what is covered and how to register data in {ALLOWLIST_REL}.',
              file=sys.stderr)
        return 1
    print('log text check passed: no CJK text is printed, and every literal that must be registered is')
    return 0


if __name__ == '__main__':
    sys.exit(main())
