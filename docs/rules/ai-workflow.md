# AI 协作约定与模型档位规定

> 对应根索引 [AGENTS.md §10](../../AGENTS.md#10-ai-协作约定)。新电脑或新 AI Agent 启动前请先完成必装 Skills 安装 → [required-skills.md](required-skills.md)。

在 [权限边界](naming-and-boundaries.md#2-禁止事项与权限边界9) 内，AI 可写代码（C++ / Go / Java / proto / yaml / shell / ps1）、文档和测试；可跑本地 docker-compose / `dev_tools.ps1`，建议 commit message / PR 描述，执行代码与设计评审，分析 `stress_summarize` 输出。不同 Agent 按 §1 分工。

## 1. 编译 / 测试 / 压测协作（§10.1）

**Claude 可修改代码、测试和文档，但不执行编译、测试或压测命令；这些命令由 Gemini 执行。Codex 仅负责作图（UI / 美术素材 / 视觉精修），不参与编码、分析、编译、协议生成、测试、压测与运维收尾（原由 Codex 承担的除作图外的职责统归 Gemini）。**

- Claude ❌ 不跑 `msbuild` / `dotnet build` / `go build` / `go test` / `go vet` / `mvn` / `cmake` / `build.bat` / `build_linux.sh` 等任何构建、测试或压测命令，也不为“验证一下”而跑。
- Claude ✅ 改完代码后，给出 Gemini 可直接执行的细节：**目标工程/服务、具体命令、工作目录、环境变量、前置清理、期望产物、通过标准、失败时要保留的日志或摘要**。多个工程要说明先后顺序；C++ MSBuild 必须串行 `/m:1`，并发会报假的 C1041 / LNK1104。Go 的真库用例一律写 `python tools/scripts/go_real_db_tests.py <模块>`，不要自己拼连接串和夹具变量。
- Claude ✅ 改了 C++ 源码时，交付前先在仓库根跑 `python tools/scripts/tests/test_cpp_no_raw_pointer_member.py` 与 `python tools/scripts/tests/test_cpp_async_callback_capture.py`。它们都是只读的源码文本预检（几秒，不编译、不起服务），不在上面禁跑之列。类 / 结构体不得有裸指针成员，异步回调不得捕获 `[=]`/`[&]`/裸 `this`/裸引用或 `std::bind(..., this/shared_from_this())`，违例会被 `.githooks/pre-commit`、CI（`test_cpp*`）以及显式开启 `/p:RunNoRawPointerMemberCheck=true` 的 MSBuild AST 门禁拦截；写法见 [cpp-runtime-and-build.md](cpp-runtime-and-build.md#c-类成员不放裸指针no-raw-pointer-member-门禁) 与 [engineering-principles.md §11.7](engineering-principles.md#7-连接与回调生命周期117muduo强制)。命中自己的文件就改，命中别的会话正在写的文件只告知对方；争议情形以 Clang AST 门禁与规范为准。
- Claude ✅ 改了 Go 源码、`go.mod`、`vendor/`、`.gitignore`、`generated/` 下的产物或任何 `.xlsx` 时，交付前在仓库根跑 `python -X utf8 -B tools/scripts/check_commit_completeness.py`（只读，两秒内，同样不在禁跑之列）。它查三类「本机编得过、Linux CI 才缺文件」的漏提交：被 import 的本仓包目录没入库（被 `.gitignore` 忽略）、`robot/vendor` 里本仓模块的副本落后、索引里的文件名大小写与磁盘不一致（只有本机 Windows 查得出）。2026-12-10 main 红了 11 个 Go 模块就是这三类。它还查每个 `.xlsx` 是不是完整的工作簿：2026-12-12 一张写到一半、只剩 22 字节的表推上了 main。红了按脚本头的说明处理：要 `git add` 或 `git mv` 的写进交付说明，要 `go mod vendor` 的交给 Gemini（排在最后一次 `proto-gen-run` 之后）。提交前钩子 `.githooks/pre-commit` 也会带 `--staged` 跑它（每个检出启用一次 `git config core.hooksPath .githooks`），CI 每次推送跑一遍（`.github/workflows/commit-completeness.yml`）。
- Claude ✅ 改了 Go 源码或 Go 生成器（导表器、protogen 及其模板）时，交付前在仓库根跑 `python -X utf8 -B tools/scripts/check_go_format.py`（只读，几秒，同样不在禁跑之列）。入库的 `*.go`（`vendor/` 除外）必须与 gofmt 的输出逐字节相同。红了按脚本头的说明处理：手写文件 `gofmt -w` 后看一眼注释的差异（gofmt 会把文档注释里成对的 `''` 换成 `”`，空串要写成「空串」）；生成物不手改，修生成器让它落盘前排版（导表器经 `core/file_utils.write_file`，Go 生成器用 `go/format`），再交 Gemini 重新生成。提交前钩子带 `--staged` 跑它，CI 每次推送跑一遍（`.github/workflows/go-format.yml`）；设计见 [go-format-gate.md](../design/go-format-gate.md)。
- Gemini 按上述细节执行本地编译、测试、压测与汇总，不自行脑补压测口径或宣称性能结论。
- Claude 在没有 Gemini 运行结果前，**不得声称“编译通过”“测试绿”“已验证”**；交付说明必须如实写明“未编译，待 Gemini 验证”。

## 2. 执行与交付（§10.2）

- 默认直接执行：完成会话启动门禁 → 明确范围 → 改代码/proto/yaml/脚本/文档 → 由有权限的执行者跑受影响的 build/test/lint → 汇报改动范围、验证证据、未验证项和剩余风险。需要 commit 时等用户明确发话。
- **主分支 CI 当门禁看（2026-12-11 写入：负责人要求按最标准的做法补齐，条文是 Claude 拟的，负责人没有逐条确认）**。来由：`main` 上四个工作流从 11 月下旬红到 12-10 没有人看，其间一处编译错误在 CI 里比人工撞到早 17 个小时（[smoke-only-defect-gates.md](../design/smoke-only-defect-gates.md) 第 2 节）。负责人是纯 AI 开发，没有人顺手看结果，所以写成步骤：
  - **谁、何时**：每个会话开工时由当值的 Agent 查一次（会话启动门禁第 6 步，Claude 与 Gemini 都做；`gh` 的只读查询不在 §1 的禁跑之列）；每次推送之后由执行推送的 Agent 再查一次。
  - **怎么查**：`gh run list --branch main --limit 12 --json workflowName,conclusion,headSha,databaseId --jq '.[] | "\(.headSha[0:9]) \(.conclusion) \(.workflowName) #\(.databaseId)"'`；红的那一条用 `gh run view <编号> --log-failed` 看首错。改过 `mmorpg-client` 的会话在那边也查一次（2026-12-13 加：它的两个工作流红了一个多月没有人看，已知的原因见 [smoke-only-defect-gates.md](../design/smoke-only-defect-gates.md) 第 7 节 A「客户端仓的 CI」）。
  - **红了怎么办**：和本次任务有关（同一个模块或工作流）就先修再做；无关也要在回复里写明哪几个工作流红、首错是什么、有没有窗口在修。不能因为它一直是红的就不提。
  - **推送之后**：等这次提交的工作流跑完再收尾，结果写进交付说明；会话结束前没跑完就写明「CI 结果未看」，由下一个会话的开工检查接住。
  - 查不了（没有网络、`gh` 没登录）时写明没查，不当成绿。
- 动手前先检查工作区和相关文件的既有改动；不覆盖、回退或顺手整理他人的工作，不夹带任务外改动。
- **写回主工作区（负责人 2026-11-10 定）**：会话自己的 worktree 已删、桌面应用的守卫仍拦对主工作区的编辑时，在草稿目录改副本；写回前核对主仓文件与复制时逐字节相同，不同就用 `git merge-file` 三方合并，有冲突即停下；`docs/PROGRESS.md` 只纯追加。写回后用 `git diff` 逐文件核对只多了自己的改动，交付说明写明是这样写回的。不要跳过核对，直接用重定向、`sed -i` 或移动文件覆盖主仓文件。
- 失败时不假装成功；命令失败后不连续自动重试，不注释断言或跳过测试，不用 `git reset` / `git checkout --` 销毁进度。保留关键错误与日志摘要并报告，等待决策。
- 请求触犯权限禁令，或任务范围明显扩大、遗漏关键文件、规范文档冲突、预计改动 30+ 文件、需要安装/升级工具、修改系统环境、关闭防火墙、写 secrets、触碰生产、build 损坏其他服务或即将 push 时，立即停止并报告，等待授权或决策。

## 3. 模型档位规定（§10.3，强制，负责人 2026-11-20 定，2026-11-21 补充，2026-11-25 修订）

- **写/修改代码，以及需求分析、设计分析、思想分析、漏洞分析、步骤分析、执行步骤，必须使用各软件当时的最高档模型**，不得在低档模型上执行：
  - Claude Code：`Opus 5.6 Max`
  - Gemini：`Gemini 4 Neon Extra`
- **仅编译、生成、跑测试与冒烟使用低档模型**（发现需改代码或需做上述分析/步骤设计的问题时，先保留首错原文停下，切回最高档模型再处理）：
  - Gemini：`Carbon Medium`
  - Claude Code：`Opus 5 High`（按 §1 默认不跑构建命令，仅在负责人明确指定时用此档）
- **Codex 职责限定**：Codex 仅负责作图（UI / 美术素材 / 视觉精修），不参与编码、分析、编译、协议生成、测试、压测与运维收尾。

## 4. 设计方案强制落盘 `.md` 与异机作图交接（§10.4，强制，负责人 2026-11-21 定，2026-11-25 补充）

- 以后凡是编写策划或技术设计方案，**Claude Code（及其他 AI Agent）在写好设计之后，必须将完整的分析与方案保存到 `.md` 文件中**，不得只停留在对话回复里：
  - 必须落盘的内容涵盖：**需求分析、设计分析、思想分析、漏洞分析、步骤分析、执行步骤**以及最终设计方案。
  - 保存位置：**玩法策划与数值/经济设计写入 `docs/planning/<主题>.md`**，**UI/美术交接写入 `docs/planning/ui-handoff/<主题>.md`**，**技术架构与服务端工程设计写入 `docs/design/<主题>.md`**（或更新对应的既有文档；2026-11-25 路径迁移映射见 `docs/planning/MIGRATION-MAP.md`），新增文档后按 [AGENTS.md §5](../../AGENTS.md#5-决策记录入口) 运行 `python tools/scripts/gen_docs_index.py` 更新 `docs/README.md`。
- **玩法闭环与克制扩展要求**：玩法接入完毕后，必须确认全部玩法逻辑、游戏服务端代码、客户端代码及 UI 接入均已闭环；如玩法确实还能继续扩展得更好玩（且符合 `docs/planning/project-vision.md` 红线）则继续扩展，**不要硬扩展，没可玩性不要扩展**。
- **策划玩法禁止「像上班」（负责人 2026-11-26 强制）**：编写任何玩法、活动或数值策划前必过反“上班”红线——严禁每日签到/点雕像收菜/捐献打卡、日清活跃条与高额日限购倒逼、定时定点同时在线与强组队日清、帮会催打卡指标，以及零操作收益倒挂正常游玩；坚持“有空就玩、随时能停”（详规见 [project-vision.md](../planning/project-vision.md) 红线第 2 条）。
- **异机 Codex 新 UI / 作图交接铁律（严禁只给 `.md`、只告诉做什么 UI、不要告诉 GPT 定什么风格、与 Unity 彻底无关）**：
  - 需要让 Codex 制作新 UI / 美术素材时，必须明确告知负责人；协议、导表、编译与测试一律交 Gemini，**Codex 只用来作图**。
  - **另一台电脑上的 Codex 拿不到本机任何仓库文件或 `.md`**，因此 UI / 作图交接不能只提供 `.md` 路径：在落盘 `docs/planning/ui-handoff/<主题>.md` 留档之后，**必须在回复中直接输出可直接整段复制给 Codex 的纯功能作图信息**。
  - **输出目录固定放图仓 `D:\work\image\designs\<新专题目录>\` 且严禁与 Unity 有任何关系（强制红线）**：新做 UI 切图一律在图仓 `D:\work\image\designs\` 下新建专题目录存放；给 Codex 的作图信息中**绝对禁止出现** `Unity`、`uGUI`、`Prefab`、`Canvas`、`Sprite`、`spriteBorder`、`.meta`、`mmorpg-client`、`Assets/Resources/...`、C# 类/脚本名或协议/RPC 名（导入 Unity 与代码接线全部由本机研发负责；留档 `.md` 若需记录本机客户端导入映射，必须单列在文档末尾「本机研发导入备忘」，严禁混入复制给 Codex 的正文）。
  - **只告诉 Codex 做什么 UI，不要告诉 GPT / Codex 要定什么风格（强制红线）**：禁止在交接单或作图信息里写任何风格定位、画风词、材质词或色号/配色（如「道家 Q 版」「水墨」「青玉」「国风」「仙侠」「宣纸」「细金边」「#244C3E」等，也禁止抄旧文档或旧代码的配色词）；清单只写**要做什么 UI、用途、像素尺寸（及显示尺寸）、文件名、透明底（PNG-32）、文字留空规则、是否可拉伸（含左右/上下端头留白像素）及图仓输出目录 `D:\work\image\designs\<新专题目录>\`**。
