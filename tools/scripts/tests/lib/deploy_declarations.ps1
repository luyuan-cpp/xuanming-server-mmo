<#
.SYNOPSIS
    渲染夹具用:从 k8s_deploy.ps1 的语法树里取出「声明」——全部函数定义,以及纯数据的顶层常量(按文件里的先后),
    返回脚本块;调用方逐个 dot-source,函数与常量就落在调用方(测试脚本)的作用域里:

        foreach ($declaration in (Get-DeployScriptDeclarations -Ast $ast)) { . $declaration }

.DESCRIPTION
    只导函数、不导常量的夹具,一碰到函数新读的脚本常量就取到 $null。2026-12-11 lobby_authority_render 与
    scene_planned_drain_deploy 都停在第一处 scene 渲染:New-CppPodAnnotationBlock 拿 $script:ControlRedisConfigHashAnnotation
    当键,报「Index operation failed; the array index evaluated to null」。部署脚本加载时这些常量都已赋好值,夹具照样赋好,
    以后部署脚本再加常量也不用逐个补进夹具。

    纯数据常量 = 顶层赋值的右边不调用命令、不调用 .NET 方法、不含脚本块,读到的变量只有 $true / $false / $null
    和排在它前面的纯数据常量。规则由 deploy_declarations.tests.ps1 钉住。
    不导的两类,由夹具按用例自己给值:
      - 读参数、环境变量,或调命令、调方法算出来的,如 $script:AssetOpsOn = $AssetOps -eq 'on'
        (调方法也算:[Environment]::GetEnvironmentVariable(...)、[IO.File]::ReadAllText(...) 读的是机器状态);
      - 含脚本块的解析器表(现在只有工作负载密钥目录 $script:WorkloadSecretCatalog):它的脚本块要先做密钥初始化才能求值,
        渲染夹具不做;目录不在时 Get-WorkloadSecretsFor 返回空,渲染结果不带工作负载密钥。
#>
function Get-DeployScriptDeclarations {
    param([Parameter(Mandatory = $true)][Management.Automation.Language.ScriptBlockAst]$Ast)

    $constants = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
    foreach ($statement in $Ast.EndBlock.Statements) {
        if ($statement -is [Management.Automation.Language.FunctionDefinitionAst]) {
            [scriptblock]::Create($statement.Extent.Text)
            continue
        }
        if ($statement -isnot [Management.Automation.Language.AssignmentStatementAst] -or
            $statement.Left -isnot [Management.Automation.Language.VariableExpressionAst]) {
            continue
        }
        $right = $statement.Right
        if ($null -ne $right.Find({ param($node)
                    $node -is [Management.Automation.Language.CommandAst] -or
                    $node -is [Management.Automation.Language.InvokeMemberExpressionAst] -or
                    $node -is [Management.Automation.Language.ScriptBlockExpressionAst] }, $true)) {
            continue
        }
        $readsNonConstant = $false
        foreach ($variable in $right.FindAll({ param($node) $node -is [Management.Automation.Language.VariableExpressionAst] }, $true)) {
            $name = $variable.VariablePath.UserPath -replace '^(script|global|local|private):', ''
            if ($name -notin @('true', 'false', 'null') -and -not $constants.Contains($name)) {
                $readsNonConstant = $true
                break
            }
        }
        if ($readsNonConstant) {
            continue
        }
        $null = $constants.Add(($statement.Left.VariablePath.UserPath -replace '^(script|global|local|private):', ''))
        [scriptblock]::Create($statement.Extent.Text)
    }
}
