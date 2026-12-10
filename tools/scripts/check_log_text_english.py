#!/usr/bin/env python3
"""日志与控制台文案必须是英文(AGENTS.md §2)的静态守卫。

为什么有这个脚本:负责人 2026-11-06 在 AGENTS.md §2 规定「服务和脚本的日志文案(含标准输出和标准错误中的
诊断信息)必须使用英文」。2026-10-13(946ffd216)与 2026-11-10~12 各做过一次全仓清理,中间没有守卫,中文日志
又陆续长了回来。本脚本把清理后的状态钉住:CI 每次提交都跑,发现新的中文日志字面量就判红。

覆盖范围 —— 只查「直接写在输出调用里的字符串字面量」(高精度、低误报):
  Go          go/、robot/、tools/ 下非测试、非生成的 .go:logx.* / log.*、zap 风格的 Debug..Fatal 及其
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
  C++         cpp/ 下非测试、非生成、非第三方的源文件:LOG_* 宏所在语句、cout / cerr / clog、printf / fprintf /
              puts / perror。
  Java        java/*/src/main 下:log / LOG / logger / LOGGER 的 trace / debug / info / warn / error、
              System.out / System.err。
  Python      tools/、deploy/ 下非测试 .py:print(写到文件的 print(..., file=f) 除外)、logging / logger 的级别
              方法、sys.exit / SystemExit / sys.stdout|stderr.write,以及本文件内把参数直接交给这些调用的
              包装函数(如 fail())的调用点。
  PowerShell  tools/、deploy/ 下非测试 .ps1 / .psm1:Write-Host / Write-Warning / Write-Output / Write-Verbose /
              Write-Information 所在语句里的字符串(含括号内跨行与反引号续行)。
  Shell       tools/、deploy/、robot/ 下非测试 .sh 与 Dockerfile:echo / printf 所在行(heredoc 正文不查)。

不在范围(沿用 946ffd216 与 2026-11-10 的口径,这些可以是中文):
  注释与文档字符串;C++ / Java 的 throw、PowerShell throw、Python raise XxxError(Go 的错误值 2026-12-07
  起在范围内,见上);同一个字符串既当日志又当抛出的异常时按异常处理;客户端可见文案;配置与数据
  文件;告警 annotation;usage / 帮助文本;指标 Help;测试代码;生成代码;CI 步骤摘要;tools/archived。
  先赋给变量或常量、放进列表再打印或交给 errors.New 的间接字符串本脚本看不到(如 const msg = "..." 后
  errors.New(msg),或把中文当参数传进日志);Go 里跨包调用的格式化包装函数、参数不是 format + args 形态
  的包装函数(如 reject(reason string) 再写进日志),以及写进 RPC 应答字符串字段、由对端打进日志的诊断
  文案(如 EnterSceneResponse.error_message)也看不到。这些评审时照 §2 口径人工核对,口径与实例见
  docs/design/go-error-text-english.md §4。

例外登记:tools/scripts/log_text_english_allowlist.txt,一行一条「路径<TAB>源码行里的一段原文<TAB>原因」,
按路径 + 原文子串匹配(行号会漂移,不按行号)。没有命中任何发现的登记项同样判红,防止清单只增不减。

用法:python3 tools/scripts/check_log_text_english.py [--root <仓库根>]
退出码:0 = 干净;1 = 有违规或失效的登记项;2 = 用法或环境错误。
"""
from __future__ import annotations

import argparse
import ast
import os
import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

CJK = re.compile(r'[　-〿㐀-䶿一-鿿豈-﫿＀-￯]')

SCAN_ROOTS = ('go', 'cpp', 'java', 'robot', 'tools', 'deploy')
SKIP_DIR_NAMES = {'vendor', 'third_party', 'thirdparty', 'external', 'node_modules', 'generated',
                  '__pycache__', 'target', '.git'}
ALLOWLIST_REL = 'tools/scripts/log_text_english_allowlist.txt'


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
    """优先用 git 列出受跟踪与未忽略的新文件;没有 git 时退回目录遍历。"""
    try:
        out = subprocess.run(['git', '-C', str(root), 'ls-files', '-co', '--exclude-standard', '--', *SCAN_ROOTS],
                             capture_output=True, check=True, env=dict(os.environ, GIT_NO_LAZY_FETCH='1'))
        files = [p for p in out.stdout.decode('utf-8', 'replace').split('\n') if p]
        return sorted(set(files))
    except (OSError, subprocess.CalledProcessError):
        files = []
        for top in SCAN_ROOTS:
            for dirpath, dirnames, filenames in os.walk(root / top):
                dirnames[:] = [d for d in dirnames if d not in SKIP_DIR_NAMES]
                for name in filenames:
                    files.append(Path(dirpath, name).relative_to(root).as_posix())
        return sorted(files)


def is_excluded_path(rel: str) -> bool:
    parts = rel.split('/')
    if parts[0] not in SCAN_ROOTS:
        return True
    if rel.startswith('tools/archived/'):
        return True
    return any(p in SKIP_DIR_NAMES for p in parts[:-1])


def is_test_path(rel: str) -> bool:
    name = rel.rsplit('/', 1)[-1]
    parts = rel.split('/')[:-1]
    if any(p in ('tests', 'test', 'testdata') for p in parts) or '/src/test/' in rel:
        return True
    return (name.endswith('_test.go') or name.endswith('.tests.ps1') or name.endswith('Test.java')
            or name.endswith('Tests.java') or (name.startswith('test_') and name.endswith('.py'))
            or name.endswith('_test.py') or name == 'conftest.py')


def is_generated_source(rel: str, src: str) -> bool:
    name = rel.rsplit('/', 1)[-1]
    if '.pb.' in name or name.endswith('_pb2.py'):
        return True
    head = src[:2000]
    return (('Code generated' in head and 'DO NOT EDIT' in head) or 'DO NOT EDIT' in head
            or 'Generated by the protocol buffer compiler' in head)


def language_of(rel: str) -> str | None:
    name = rel.rsplit('/', 1)[-1]
    low = name.lower()
    top = rel.split('/', 1)[0]
    if low.endswith('.go'):
        return 'go' if top in ('go', 'robot', 'tools') else None
    if low.endswith(('.cpp', '.cc', '.h', '.hpp', '.inl', '.ipp')):
        return 'cpp' if top == 'cpp' else None
    if low.endswith('.java'):
        return 'java' if top == 'java' and '/src/main/' in rel else None
    if low.endswith('.py'):
        return 'python' if top in ('tools', 'deploy') else None
    if low.endswith(('.ps1', '.psm1')):
        return 'powershell' if top in ('tools', 'deploy') else None
    if low.endswith(('.sh', '.bash')) or low == 'dockerfile' or low.startswith('dockerfile.'):
        return 'shell' if top in ('tools', 'deploy', 'robot') else None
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
        if last in ('Fprint', 'Fprintf', 'Fprintln') and first_arg in ('os.Stdout', 'os.Stderr'):
            return callee
        return None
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


def scan_go(rel: str, src: str, wrappers: frozenset[str] | None = None) -> list[Finding]:
    """wrappers 是同一个包里的格式化包装函数(scan_repository 按目录汇总后传入);不传时只认本文件里定义的。"""
    toks = _go_tokens(src)
    if wrappers is None:
        wrappers = go_format_wrappers([src])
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
                stack.append(callee if sink is None and _go_calls_wrapper(callee, wrappers) else sink)
            elif ch == '{' and _go_opens_error_method(src, toks, k):
                stack.append(GO_ERROR_METHOD_SINK)
            elif ch in '{[':
                stack.append(None)
            elif ch in ')}]' and stack:
                stack.pop()
            continue
        if t[0] != 'str' or not CJK.search(src[t[1]:t[2]]):
            continue
        sinks = [s for s in stack if s]
        if sinks:
            findings.append(Finding(rel, t[3], 'go', sinks[-1], lines[t[3] - 1]))
    return findings


# ─────────────────────────────────────────────────────────────────────────────
# C++
# ─────────────────────────────────────────────────────────────────────────────

CPP_CONSOLE = {'cout', 'cerr', 'clog', 'printf', 'fprintf', 'puts', 'fputs', 'wprintf', 'perror'}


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


def _cpp_statement_sink(src: str, toks: list, k: int) -> str | None:
    """从字面量往回走到语句开头,语句里出现 LOG_* 或控制台输出就算日志。"""
    j = k - 1
    while j >= 0:
        kind, a, b, _ = toks[j]
        text = src[a:b]
        if kind == 'pp' or (kind == 'punct' and text in ';{}'):
            break
        if kind == 'ident':
            if text.startswith('LOG_'):
                return text
            if text in CPP_CONSOLE:
                return text
        j -= 1
    return None


def scan_cpp(rel: str, src: str) -> list[Finding]:
    toks = _cpp_tokens(src)
    lines = src.split('\n')
    findings = []
    for k, t in enumerate(toks):
        if t[0] != 'str' or not CJK.search(src[t[1]:t[2]]):
            continue
        sink = _cpp_statement_sink(src, toks, k)
        if sink:
            findings.append(Finding(rel, t[3], 'cpp', sink, lines[t[3] - 1]))
    return findings


# ─────────────────────────────────────────────────────────────────────────────
# Java
# ─────────────────────────────────────────────────────────────────────────────

JAVA_LOG_RECEIVERS = {'log', 'LOG', 'logger', 'LOGGER', 'Log', 'LOGGER_AUDIT', 'auditLog', 'AUDIT_LOG'}
JAVA_LOG_METHODS = {'trace', 'debug', 'info', 'warn', 'error'}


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
    for k, (kind, text, line) in enumerate(toks):
        if kind == 'p':
            if text == '(':
                stack.append(_java_sink(toks, k))
            elif text == ')' and stack:
                stack.pop()
            continue
        if kind != 'str' or not CJK.search(text):
            continue
        sinks = [s for s in stack if s]
        if sinks:
            findings.append(Finding(rel, line, 'java', sinks[-1], lines[line - 1]))
    return findings


# ─────────────────────────────────────────────────────────────────────────────
# Python
# ─────────────────────────────────────────────────────────────────────────────

PY_LOG_METHODS = {'debug', 'info', 'warning', 'warn', 'error', 'exception', 'critical', 'fatal'}
PY_DIRECT_SINKS = {'print', 'sys.exit', 'SystemExit', 'exit', 'quit', 'sys.stderr.write', 'sys.stdout.write'}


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
    return last in PY_LOG_METHODS and 'log' in head.lower()


def scan_python(rel: str, src: str) -> list[Finding]:
    try:
        tree = ast.parse(src)
    except SyntaxError as exc:
        return [Finding(rel, exc.lineno or 0, 'python', 'syntax-error', str(exc))]
    lines = src.split('\n')
    parents: dict[ast.AST, ast.AST] = {}
    for node in ast.walk(tree):
        for child in ast.iter_child_nodes(node):
            parents[child] = node
    wrappers: set[str] = set()
    for fn in ast.walk(tree):
        if not isinstance(fn, (ast.FunctionDef, ast.AsyncFunctionDef)):
            continue
        params = {a.arg for a in fn.args.args + fn.args.kwonlyargs}
        if fn.args.vararg:
            params.add(fn.args.vararg.arg)
        for node in ast.walk(fn):
            if isinstance(node, ast.Call) and _py_is_sink(node):
                used = {n.id for a in list(node.args) + [k.value for k in node.keywords]
                        for n in ast.walk(a) if isinstance(n, ast.Name)}
                if used & params:
                    wrappers.add(fn.name)
                    break
    findings = []
    for node in ast.walk(tree):
        if not (isinstance(node, ast.Constant) and isinstance(node.value, str)) or not CJK.search(node.value):
            continue
        p = parents.get(node)
        while p is not None and not isinstance(p, (ast.FunctionDef, ast.AsyncFunctionDef, ast.ClassDef, ast.Module)):
            if isinstance(p, ast.Raise):
                break
            if isinstance(p, ast.Call):
                name = _py_dotted(p.func) or ''
                if _py_is_sink(p) or name in wrappers:
                    findings.append(Finding(rel, node.lineno, 'python', name, lines[node.lineno - 1]))
                    break
            p = parents.get(p)
    return findings


# ─────────────────────────────────────────────────────────────────────────────
# PowerShell
# ─────────────────────────────────────────────────────────────────────────────

PS_OUTPUT_CMDLETS = {'write-host', 'write-warning', 'write-output', 'write-verbose', 'write-information'}
PS_STATEMENT_STARTS = {None, 'nl', ';', '{', '(', '|', '&&', '||'}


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


def scan_powershell(rel: str, src: str) -> list[Finding]:
    toks = _ps_tokens(src)
    lines = src.split('\n')
    findings = []
    prev_sig: str | None = None
    for k, (kind, text, line) in enumerate(toks):
        if kind == 'word' and text.lower() in PS_OUTPUT_CMDLETS and prev_sig in PS_STATEMENT_STARTS:
            depth = 0
            for kind2, text2, line2 in toks[k + 1:]:
                if kind2 == 'punct' and text2 in '([{':
                    depth += 1
                elif kind2 == 'punct' and text2 in ')]}':
                    if depth == 0:
                        break
                    depth -= 1
                elif depth == 0 and (kind2 == 'nl' or (kind2 == 'punct' and text2 in (';', '|', '&&', '||'))):
                    break
                elif kind2 == 'str' and CJK.search(text2):
                    findings.append(Finding(rel, line2, 'powershell', text, lines[line2 - 1]))
        if kind == 'nl':
            prev_sig = 'nl'
        elif kind == 'punct':
            prev_sig = text
        else:
            prev_sig = 'value'
    return findings


# ─────────────────────────────────────────────────────────────────────────────
# Shell / Dockerfile
# ─────────────────────────────────────────────────────────────────────────────

SH_OUTPUT = re.compile(r'(^|[\s;&|({`])(echo|printf)(\s|$)')
SH_HEREDOC = re.compile(r"<<-?\s*(['\"]?)([A-Za-z_][A-Za-z0-9_]*)\1")


def _sh_strip_comment(raw: str) -> str:
    quote = None
    for j, ch in enumerate(raw):
        if quote:
            if ch == '\\' and quote == '"':
                continue
            if ch == quote:
                quote = None
            continue
        if ch in '"\'':
            quote = ch
        elif ch == '#' and (j == 0 or raw[j - 1] in ' \t;'):
            return raw[:j]
    return raw


def scan_shell(rel: str, src: str) -> list[Finding]:
    findings = []
    heredoc: str | None = None
    for no, raw in enumerate(src.split('\n'), start=1):
        if heredoc is not None:
            if raw.strip() == heredoc:
                heredoc = None
            continue
        code = _sh_strip_comment(raw)
        m = SH_HEREDOC.search(code)
        if m:
            heredoc = m.group(2)
        if CJK.search(code) and SH_OUTPUT.search(code):
            findings.append(Finding(rel, no, 'shell', 'echo/printf', raw))
    return findings


SCANNERS = {
    'go': scan_go,
    'cpp': scan_cpp,
    'java': scan_java,
    'python': scan_python,
    'powershell': scan_powershell,
    'shell': scan_shell,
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

def scan_file(rel: str, src: str, go_wrappers: frozenset[str] | None = None) -> list[Finding]:
    """单文件入口(单元测试直接调用):按路径决定语言与是否跳过。go_wrappers 见 scan_go。"""
    if is_excluded_path(rel) or is_test_path(rel):
        return []
    language = language_of(rel)
    if language is None or not CJK.search(src) or is_generated_source(rel, src):
        return []
    found = scan_go(rel, src, go_wrappers) if language == 'go' else SCANNERS[language](rel, src)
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
    for rel in list_candidate_files(root):
        language = language_of(rel)
        if is_excluded_path(rel) or is_test_path(rel) or language is None:
            continue
        if language == 'go':
            go_packages.setdefault(rel.rpartition('/')[0], []).append(rel)
            continue
        src = _read_source(root, rel)
        if src is not None:
            findings.extend(scan_file(rel, src))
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
        print(f'log text check FAILED: {len(findings)} CJK literal(s) in log/console calls, {len(stale)} stale allowlist entr(ies). '
              f'Write log text in English (AGENTS.md §2); see the header of tools/scripts/check_log_text_english.py '
              f'for what is covered and how to register a justified exception.', file=sys.stderr)
        return 1
    print('log text check passed: no CJK literals in log/console calls')
    return 0


if __name__ == '__main__':
    sys.exit(main())
