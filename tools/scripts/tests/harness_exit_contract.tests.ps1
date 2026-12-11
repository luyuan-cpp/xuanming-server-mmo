#requires -Version 7
<#
.SYNOPSIS
    用 lib/test_harness.ps1 的契约脚本,必须把 Complete-TestRun 的结果交给 exit。

.DESCRIPTION
    Complete-TestRun 只「返回」退出码(0 = 全绿),不自己退出。脚本末尾光调它、不写 exit 时,用例失败了进程照样
    退出 0,部署配置契约测试与 release.yml 都按退出码判,于是判成绿的。2026-12-11 修 k8s_table_bundle_contract
    (原来调的是不存在的 Complete-TestSuite)时差一点改成这样。
    认两种写法:`exit (Complete-TestRun …)`;`$x = Complete-TestRun …` 之后另有一行 `exit $x`。
    只读本目录一级的 .ps1,不执行它们。
#>
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"

Test-Case '点引 test_harness.ps1 的脚本都把 Complete-TestRun 的结果交给 exit' {
    $offenders = foreach ($file in Get-ChildItem -LiteralPath $PSScriptRoot -Filter *.ps1 -File) {
        $text = [IO.File]::ReadAllText($file.FullName)
        if ($text -notmatch '(?m)^\s*\.\s+.*test_harness\.ps1') { continue }
        if ($text -match '(?m)^\s*exit\s*\(\s*Complete-TestRun\b') { continue }
        $assigned = [regex]::Match($text, '(?m)^\s*\$(?<v>\w+)\s*=\s*Complete-TestRun\b')
        if ($assigned.Success -and $text -match ('(?m)^\s*exit\s+\$' + $assigned.Groups['v'].Value + '\b')) { continue }
        $file.Name
    }
    Assert-Equal -Expected '' -Actual (@($offenders) -join ', ') -Because '光调 Complete-TestRun 不 exit,用例失败时进程仍退出 0,CI 判绿'
}

exit (Complete-TestRun -SuiteName 'harness_exit_contract')
