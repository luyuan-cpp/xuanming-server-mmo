#requires -Version 7
<#
.SYNOPSIS
    钉住 lib/deploy_declarations.ps1 的规则:渲染夹具从部署脚本取哪些声明、不取哪些。

.DESCRIPTION
    规则只看语法:顶层函数全取;顶层「变量 = 纯数据」才取——右边不调用命令或 .NET 方法、不含脚本块,读到的变量只有
    $true / $false / $null 和排在它前面的纯数据常量。下面先用一段小脚本逐类核对,再对正式的 k8s_deploy.ps1 核对:
    函数一个不少,两个渲染夹具(lobby_authority_render、scene_planned_drain_deploy)依赖的常量都在,含脚本块的
    工作负载密钥目录不在。只解析、不执行部署脚本。
#>
$ErrorActionPreference = 'Stop'
. "$PSScriptRoot/lib/test_harness.ps1"
. "$PSScriptRoot/lib/deploy_declarations.ps1"

function Get-DeclarationName {
    param([Parameter(Mandatory = $true)][scriptblock]$Declaration)
    $statement = $Declaration.Ast.EndBlock.Statements[0]
    if ($statement -is [Management.Automation.Language.FunctionDefinitionAst]) { return "function:$($statement.Name)" }
    return 'variable:' + ($statement.Left.VariablePath.UserPath -replace '^(script|global|local|private):', '')
}

$sampleSource = @'
param([string]$Mode = 'dev')
$script:SampleAnnotation = 'mmorpg.io/config-hash'
$script:SampleCallers = [ordered]@{ guild = @{ Env = 'GUILD_KEY' }; trade = @{ Env = 'TRADE_KEY' } }
$script:SampleDerived = "$($script:SampleAnnotation)/v2"
$script:SampleFlag = $true
$script:SampleFromParameter = $Mode -eq 'prod'
$script:SampleFromCommand = (Get-Date).Year
$script:SampleFromMethod = [Environment]::GetEnvironmentVariable('MMORPG_DECLARATIONS_TEST')
$script:SampleFromEnvironment = $env:MMORPG_DECLARATIONS_TEST
$script:SampleResolvers = @{ secret = { 'resolved-at-runtime' } }
$script:SampleAfterImpure = $script:SampleFromParameter
function Get-SampleAnnotation { $script:SampleAnnotation }
if ($Mode -eq 'prod') { $script:SampleInBranch = 1 }
'@
$sampleErrors = $null
$sampleAst = [Management.Automation.Language.Parser]::ParseInput($sampleSource, [ref]$null, [ref]$sampleErrors)
if ($sampleErrors.Count) { throw "sample script does not parse: $($sampleErrors[0].Message)" }
$sampleDeclarations = @(Get-DeployScriptDeclarations -Ast $sampleAst)

Test-Case '小脚本:纯数据常量与函数按文件先后取出;读参数、环境变量,调命令、调方法,含脚本块,写在分支里的都不取' {
    $names = @($sampleDeclarations | ForEach-Object { Get-DeclarationName -Declaration $_ }) -join ','
    Assert-Equal -Expected 'variable:SampleAnnotation,variable:SampleCallers,variable:SampleDerived,variable:SampleFlag,function:Get-SampleAnnotation' `
        -Actual $names -Because '规则只看语法;读了不纯的值(SampleAfterImpure)同样不纯'
}

# 与两个渲染夹具同一写法:在脚本作用域点引,常量与函数落在本脚本里。
foreach ($declaration in $sampleDeclarations) { . $declaration }

Test-Case '小脚本:点引之后常量的值与原脚本加载后相同,函数读得到常量' {
    Assert-Equal -Expected 'mmorpg.io/config-hash/v2' -Actual $SampleDerived -Because '引用前面常量的常量照样求值'
    Assert-Equal -Expected 'TRADE_KEY' -Actual $SampleCallers['trade'].Env -Because '表常量整张导入'
    Assert-Equal -Expected 'mmorpg.io/config-hash' -Actual (Get-SampleAnnotation) -Because '函数读的是导进来的常量'
    Assert-True -Condition ($null -eq (Get-Variable -Name SampleFromMethod -Scope Script -ErrorAction SilentlyContinue)) -Because '调方法得来的值不导'
}

$deployErrors = $null
$deployAst = [Management.Automation.Language.Parser]::ParseFile((Join-Path $PSScriptRoot '..' 'k8s_deploy.ps1'), [ref]$null, [ref]$deployErrors)
if ($deployErrors.Count) { throw "k8s_deploy.ps1 does not parse: $($deployErrors[0].Message)" }
$deployNames = @(Get-DeployScriptDeclarations -Ast $deployAst | ForEach-Object { Get-DeclarationName -Declaration $_ })

Test-Case 'k8s_deploy.ps1:顶层函数一个不少' {
    $functionCount = @($deployAst.EndBlock.Statements | Where-Object { $_ -is [Management.Automation.Language.FunctionDefinitionAst] }).Count
    Assert-Equal -Expected $functionCount -Actual @($deployNames | Where-Object { $_ -like 'function:*' }).Count -Because '函数全取'
}

Test-Case 'k8s_deploy.ps1:渲染夹具依赖的常量都在,含脚本块的工作负载密钥目录不在' {
    foreach ($name in 'ControlRedisConfigHashAnnotation', 'GoSvcCatalogue', 'AssetOpCallers') {
        Assert-True -Condition ($deployNames -contains "variable:$name") -Because "夹具读 `$script:$name;它不再是纯数据常量时,两个渲染夹具会读到 `$null"
    }
    Assert-True -Condition ($deployNames -notcontains 'variable:WorkloadSecretCatalog') -Because '它的脚本块要先做密钥初始化才能求值,渲染夹具不导'
}

exit (Complete-TestRun -SuiteName 'deploy_declarations')
