# 92 交接说明(2026-09-19,给接手帮会二期剩余批次的人)

> 写给**下一个动手的人 / AI 会话**。前面 91 是批次计划,这一份是"到今天为止实际发生了什么、你从哪一行接着写"。
> 与 91 冲突时以本文的「已落码」与「待办」两节为准(91 的顺序与依赖仍然有效)。

## 0. 一句话状态

> **2026-09-20 更新**:换机接手后又落了 **B3a-2** 与 **B3b 的服务端部分**,现状以 §8 为准(含客户端仓与本机 Python 两个阻塞)。
> **2026-09-20 更新(二)**:**B5a 的 18 个非 xlsx 文件已落码**(4 个 xlsx 的内容与步骤已写成幂等脚本,待依赖装齐后执行),**B5d 详细设计已写**(`07-rollback-fail-closed.md`)。现状以 **§10** 为准;**导表前必须先跑 `guild_b5a_xlsx_patch.py new-tables`**(§10.0)。
> **2026-09-28 更新**:机器 A(`E:\work\xuanming-server-mmo`〔2026-12-08 更正:本文机器 A 的 `E:\work\xuanming-server-mmo` 与机器 B 的 `D:\luyuan\wuxingqitan\mmorpg` 都指本仓 `luyuan-cpp/xuanming-server-mmo`,`E:\work\mmorpg-client` 与 `D:\luyuan\wuxingqitan\mmorpg-client` 都指客户端仓 `luhailong-cpp/mmorpg-client`(AGENTS §9 按 GitHub 地址定位,不写死盘符)〕)接续落了 **B3b 客户端**与 **B6a-srv**(均**未编译、未导表、未 proto-gen**),表间全序末尾追加了 P(§12.2 第 1 条)。现状与待办以 **§13** 为准。

帮会二期 20 个批次里,**6 批已落码**(B1、B1b、B2s、B2c、B3a-1、B4a-client),
资产通道 **B4a-1 / B4b 由聚宝斋会话按本期设计落码**;**全部未编译、未跑测试、未跑导表器与 proto-gen**。
剩下 **11 批**(B3a-2、B3b、B5a–B5d、B6a-srv/cli、B6b-srv1/srv2/cli)+ 两个门禁(B4c、BK8s)。

## 1. 动手前必读(效力从高到低)

1. `README.md` §2/§3 —— **用户拍板,效力最高**。特别是 D2(帮会侧**不退款**)、U1(个人按游戏日 / 帮会按档期)、
   U2(历练**阵亡也得奖**,只排除逃跑)、货币三项改名(金币→银两、钻石→灵石、绑定钻石→绑定灵石)。
2. `90-consistency.md` 全文 —— **效力高于各节正文**。X-01~X-16 是阻断级,Y-01~Y-20 是重要级,G-01~G-08 是无人认领的全局缺口。
   **落码前先读点名本批的条目**,再读本节正文。
3. `05-economy.md` / `06-activities.md` 等各节顶部的「决策覆盖」「接口终稿」块 —— 效力高于同一文件的正文。
4. 各节正文。
5. 仓库 `AGENTS.md`(§7 不变量、§9 禁令、§10.1 分工、§11 工程原则)。

## 2. 已落码(未编译)

| 批次 | 内容 | 关键结果 |
|---|---|---|
| B1 | 帮会迁入独占库 `mmorpg_guild` | proto 为源 + `go/schemamigrate`;`-migrate` 入口;帮名唯一键 `uk_guild(name_norm)`;删 `guild_schema_migration` 门表 |
| B1b | `merge_zone` / `data_consistency_check` 的 `-guild-schema` | 帮会 SQL 全部改「库名.表名」;重名探测改比 `name_norm` |
| B2s | 管理与审批服务端(32 文件) | 删 `JoinGuild` 改申请制;8 个新 RPC + 下行 `NotifyGuildChanged`;`guild_manage_repo.go` 事务基座;`GuildRule`/`GuildLevel` 配表;9 个 tip |
| B2c | 客户端 + 限流 + robot 管理段(9 文件) | `GuildClient.cs` 222→462 行;MessageLimiter 8 行新号 + 19 号重定;robot M1–M10 |
| B3a-1 | 名字注册表(29 文件) | `go/shared/playername` 规则包;data_service 的 store/cache/logic 三层;`RoleNameRule` 配表;`profile_component = 15` |
| B4a-client | Pet/Attribute 客户端 27000–27008 镜像(2 文件) | 冻结/封禁/GM 路径会透传资产段码,原先只显示 `tip=N` |
| B3a-2(2026-09-20) | login 建角带名字(24 文件) | mint → 占名 → 登记 home zone → **Lua 围栏写账号 blob**;入场补齐 `backfillPlayerIdentity`;角色列表缺名回源;scene/Java 解析;merge_zone `buildCopyColumns`;stress "CreatePlayer stages" 段。细节与欠账见 §8.1 |
| B3b 服务端(2026-09-20) | guild 批量取名(7 文件) | `logic.WithPlayerNames`(Y-02)、成员/帮主/榜单/两个申请视图(Y-07)各一次批量查询、fail-open;robot `member-names`。**客户端 12 个文件未做**(阻塞见 §8.0) |
| (他人)B4a-1 / B4b | 通用资产通道 | `go/shared/assetop` + `go/shared/scenenode` + scene 三个 RPC + 账本 |

**B4a-2 不用做**:客户端面的 GM 统一闸门已由 P0-a 那批做掉(gate 按消息号闸 + scene 的
`player_gm_guard.h`,判据 `GATE_RUN_MODE`/`SCENE_RUN_MODE`,**未设 = prod = 拒**)。
`04-asset-channel.md` §4.12/§4.34 已标注"以代码为准,不存在 `client_gm_gate.h` 与 `MMORPG_ALLOW_CLIENT_GM`"。

## 3. 剩余批次(按依赖顺序)

| 序 | 批次 | 手改文件 | 依赖 | 正文 |
|---|---|---|---|---|
| ~~1~~ | ~~**B3a-2**~~ | 24 | B3a-1 | **已落码 2026-09-20**,待 Gemini 验证(§8.3) |
| 2 | **B3b 客户端** | 12 | B2c、B3a-2 | `03-names.md` §3.22–§3.23;服务端 7+1 个文件已落码。**被客户端仓阻塞**(§8.0) |
| ~~3~~ | ~~**B5a**~~ | 22 | B2c、B4b | **18 个已落码 2026-09-20**,4 个 xlsx 待跑脚本(§10.0);待用户验证(§10.4) |
| 4 | **B5b** | 21 | B5a | `05-economy.md` §5.15–§5.29 + 顶部「接口终稿」块 |
| 5 | **B5c** | 12 | B5b | `05-economy.md` §5.34–§5.40 |
| 6 | **B5d** | ≤18 | B5b | 详细设计已补:`07-rollback-fail-closed.md`(2026-09-20);落码前先让用户确认其中的拍板项 |
| 7 | **B6a-srv** | 30 | B5b | `06-activities.md` |
| 8 | **B6a-cli** | 9 | B6a-srv | 同上 |
| 9 | **B6b-srv1** | 17 | B6a-srv | 同上;与组队、属性会话协调 |
| 10 | **B6b-srv2** | 21 | B6b-srv1 | 同上 |
| 11 | **B6b-cli** | 6 | B6b-srv2 | 同上 |
| 门禁 | ~~**B4c**~~ | 5 | B4a-1 | **已落码 2026-09-21**(未编译):在既有 owner_epoch 上补缺口,不造 token 围栏,见 [08](./08-save-owner-fence.md) 与 §11。共享 / 预发环境开启帮会资产操作前须满足 **08 §8.3 六条**(含跨 zone 会话的 Z1 / GO-2 修复) |
| 上线 | **BK8s** | 另计 | B4c | `90-consistency.md` G-05 |

### 每批的关键坑(照这个查,别只看正文)

- **B3a-2**(login 建角与补齐):`profile_component` 列必须先按 `03-names.md` §3.15a 迁移(**阻断项**)。
  `merge_zone` 要改成**按列名拷贝**(现在是按位置),否则加列之后合服会串列。
  Tip 加在 `//login_error` 组尾。robot 账号按 Y-09 分配。
- **B3b**(成员显示名):Y-07 要求清单 +1(`guild_manage_logic.go` —— `ListGuildApplications` 的
  `GuildApplicantView.name` 与 `ListMyGuildApplications` 的 `leader_name` 也要走批量取名)。
  Y-08:成员页标签从"按编号查找"改成"按名字或编号",宽 230 放不下时字号改 26。
  > **2026-09-28 落码修正**:"改 26 号字"不可行 —— `GuildUiArt.Text` 会把字号抬到至少 30。实际落法是标签宽 260、
  > 输入框 (586, 440),右缘不动,见 `90-consistency.md` Y-08 的落码修正。
- **B5a**(资产三表 + 经济 RPC):表定义**以 `90-consistency.md` part2 §1 为准**(X-01:各节都没给全定义)。
  索引名 `idx_<表>_<n>` **从 0 起**(X-02),第三组是 `idx_guild_asset_op_2`。
  状态枚举要有 `APPLIED_PARTIAL = 5`(X-15)。**D2:不要退款分支**(不加 `GUILD_ASSET_OP_KIND_DONATE_REFUND`、
  不加 `TX_GUILD_DONATE_REFUND`、scene 白名单不动)。
- **B5b**(经济服务):**照 `05-economy.md` 顶部「B4b 落地后的接口终稿」块写,别照正文** ——
  `ListDue` 是两段非锁读(阈值用导出的 `assetop.FreshAttemptLimit`,不许写 3)、`Claim` 六参(含 `poisonUntilMs`)、
  `Reschedule` 的 `RowsAffected==0` 必须回 `assetop.ErrLeaseLost`。隔离级**不用显式传**(默认已是 RC)。
  X-13:计数器用**带上限的 upsert**,不要"锁不存在的行再插入"。
  开发密钥从 `run/secrets/assetop-dev.env` 取,**不要写死** `change-me-dev-…`(90 清单 G-04 已作废那个固定值)。
- **B5c**(客户端经济):X-05(`Accept` 的 switch 只加 `KGuildFundsInsufficient` 起的 10 个,别重复加 B2 已有的,
  否则 **CS8510**)、X-07(`DrainQueued` 的最终形态见 X-07 代码块,**必须保留**"申请列表不可见时 Refresh 刷角标"那一支,
  B2 的测试依赖它)、X-11(`UnsupportedActionsAreClearlyDisabled` 删到最后一个用例时要**删整个方法**,
  否则 NUnit 留下带参数无用例的方法)、X-12(总览断言文案改成 `"0 / 101"`、`"0 / 987"`)。
- **B5d**(回档 fail-closed):**先补详细设计再落码**。要点:data_service 回档前查帮会已应用的资产操作,默认拒绝。
- **B6a**(灯会/团圆):U1 —— 个人次数按**游戏日**(UTC+8 每天 05:00 重置),帮会级进度按**活动档期**。
  X-14:解散事务要在删成员之前删 `guild_activity_progress`(B6a)与 `guild_trial_battle`(B6b),
  位置在 `guild_manage_repo.go` 的 `DisbandGuild`(**不是** `guild_repo.go`)。
  > **2026-09-28 落码修正**:上面"在删成员之前"已被 09-21 死锁修复推翻。删成员行已前移到锁成员之后,
  > 删 P 的实际位置在**提前截止(O)之后、删 guild 之前**,做法是逐行点删。如果排到删申请或提前截止前面,
  > 就成了持着 P 回头取 A / O,违反表间全序。以 §12.4 解散一行与 `90-consistency.md` X-14 的落码修正为准。
  Y-03/Y-04:`changeKindLabel` 与 `invalidateAfterCommit` 的集合 B2s 已经一次写全,**B6 只调用不改**。
- **B6b**(同道历练):U2 —— **阵亡也得奖**,`candidates = team 0 − fled_player_ids`(不再减 `dead_player_ids`,
  该字段保留供统计)。

## 4. 生成器待办(必须按这个顺序,在任何编译之前)

本会话按 `AGENTS.md §10.1` 全程没跑构建/测试/生成命令,所以下面这些是**已知待办**,不是缺陷:

1. **导表** + **proto-gen**(仓库根):`dev.bat gen`,随后 `py tools/data_table_exporter/tools/gen_schema_index.py`。
   - 期望产物:`generated/tables/{guildrule,guildlevel,rolenamerule}.json`;
     `generated/code/proto/tip/*` 含 guild 9 码(14013–14021)、login 新码、asset 9 码(27000–27008);
     `proto/message_id.txt` 含 216–223(**19 号已由 `JoinGuild` 易主给 `SetGuildMemberRole`**)。
   - ⚠ `data/tip/Tip.xlsx` 同时有多个会话在写。改它**必须** openpyxl `load → insert_rows → save`,
     **禁止整表写回**(二进制不能 3-way 合并,整写等于删别人的码)。
2. **Go proto 产物**:`cd go && build.bat`。
   - `go/data_service` 现在**编译不过**是预期的:它引用 `dbpb.PlayerName`、`data_service.ReservePlayerName*` 等
     尚未生成的类型。跑完这步才谈编译。
   - `go/friend` 同理(friend 会话的移植也没跑生成器)。
3. **客户端**(`E:\work\mmorpg-client`):`pwsh -File tools/gen_proto.ps1`、`pwsh -File tools/gen_messageids.ps1`。
   - 现在 `MessageIds.cs` 只有 `ApplyJoinGuild=218`,其余 8 个要跑完才有。
4. **C++**:MSBuild **必须串行 `/m:1`**(并发会报假的 C1041/LNK1104)。
5. 之后才是各服务的 `go build ./... && go vet ./... && go test ./... -count=1`。

各批的完整 Gemini 验证序列在 `91-batches-and-codex.md` §2 与各节的"Gemini 验证"小节。

## 5. 多会话协作规矩(踩过坑,别重蹈)

- **动手前先问归属**:用 `ListAgents` 看还有谁在跑,`SendMessage` 问一句"这些文件是不是你的"。
  本仓同时有 4–5 个会话在写(帮会、聚宝斋/资产通道、friend 移植、跨 zone 传送、k8s 治理)。
- **只提交自己的文件**:`git add <逐个路径>`,不要 `git add -A`。工作区里常年有别人的在途改动。
  仓库有一个**每小时自动 WIP 提交**的任务,它会把所有脏文件一起提交 —— 这是既成事实,但你自己提交时别这么干。
- **改名/删符号之后要互扫**:两边改的不是同一行时,3-way 合并**零冲突**,但合完之后一侧可能引用了对面刚改名的符号。
  冲突检测抓不到,只有编译器能抓 —— 而现在没有编译器。做法:列出你删改的符号,在 main 上 grep,
  **排掉注释行与 `vendor/`、`generated/`、`*.pb.go`**(否则"历史说明"注释会刷出一堆假命中)。
  本会话靠这一条挡下过一次真编译错误(`tradeSchemaNamePattern` 改名后的悬空引用)。
- **别在别人 regen 的时段跑发号器/导表器**:会把号发在半成品上。

## 6. 本会话留下的欠账(如实记录)

- `5814bc5f8` 这次提交**夹带了 3 个 B2s/B2c 收尾文件**进 B3a-1 的提交,使那一批没法按提交单独复核或回滚。
  已推送,不重写历史,记在这里。
- **B5d 的详细设计还没补**(`90-consistency.md` D3 新增的子批,S4 4.38/4.39 只给了接口)。
- `data/AGENTS.md` 的配表索引与"合计 N 张表"计数,每加一张新表都要同步(B5/B6 还会加表)。
- `go/friend` 与 `go/trade` 目前在 main 上都是**编译不过**的状态(各自会话的移植没跑生成器),
  你做编译体检撞到它们,**不是帮会这条线引起的**。

## 7. B3a-1 收尾时新产生的欠账(2026-09-19,接手前先看)

1. **`assertUniqueColumns` 没有 DB 级用例**。这是本批新加的**启动期 fail-closed** 守卫:
   迁移时查 `INFORMATION_SCHEMA.STATISTICS`,要求 `player_name` 上存在**恰好只含 `name_norm` 一列、
   且不带前缀长度**的唯一索引。判据比"存在 NON_UNIQUE=0 的索引"更严,理由是
   `UNIQUE KEY (name_norm, player_id)` 也满足后者,但它只保证组合唯一,**每个 player_id 仍能再占一次同名**。
   落点应是 `schema_integration_test.go` 或 `player_name_store_integration_test.go`(建表后 `DROP INDEX`、
   或建成组合唯一键、或建成前缀索引,再跑 `migrateSchemaOn` 期望报错)。
2. **运维处方要跟上**:任何已有 `player_name` 表但缺这把键的环境,data_service 从此**拒绝启动**。
   处方 `ALTER TABLE player_name ADD UNIQUE KEY uk_player_name (name_norm)`,
   **执行前可能要先清掉 `name_norm` 重复行**,否则 ALTER 自己会 1062 失败。这段该进部署/运维文档。
3. **TiDB 上 `SUB_PART` 的取值没实测**。若 TiDB 对全长索引返回 0 而不是 NULL,
   `sql.NullInt64.Valid` 会为 true,守卫会把正常的 `uk_player_name` 误判成前缀索引 → **误拒启动**。
   验证:本机 TiDB 空库跑一次 `-migrate` 期望退出 0,再人工
   `SELECT INDEX_NAME, COLUMN_NAME, NON_UNIQUE, SUB_PART FROM INFORMATION_SCHEMA.STATISTICS WHERE TABLE_NAME='player_name'` 看一眼。
4. **`data/AGENTS.md` 的配表索引是生成块**(`<!-- BEGIN GENERATED: schema-index -->`,块头写着"不要手改")。
   本会话一度手写了 `RoleNameRule` 行,**已回退** —— 等 `gen_schema_index.py` 产出。
   跑完生成器后比对一次 `git diff`:预期新表 7 列 / 7 字段 / 1 行,合计 31→32 张表、361→368 列、222→229 字段;
   **不一致以生成器为准**。
5. **`Release` 用尽 3 次重试后返回 error**(上层映射成 Internal),不再误报 `ReleaseOutsideWindow`。
   这比原来诚实,但 login 补偿路径的错误分支与告警口径**可能要跟着调**(logic/server 层这次没动)。
6. **还有两处 data_service 的"四张表"陈旧注释不归帮会线**:`deploy/k8s/README.md:422`、
   `tools/scripts/k8s_deploy.ps1`(485/2141/2241/3749/3796),归 k8s 治理会话。
   **注意别误改 friend 的**:`mmorpg_friend` 确实是四张表。

## 8. 2026-09-20 换机接手后的状态(本机 `D:\luyuan\wuxingqitan\mmorpg`)

> 上一个会话(机器 A,`E:\work\xuanming-server-mmo`)周额度耗尽;本节由机器 B 上的会话接着写。
> 本文与各节设计里的 `E:\work\...` 路径一律换算成 `D:\luyuan\wuxingqitan\...`(客户端 `D:\luyuan\wuxingqitan\mmorpg-client`)。

### 8.0 两个阻塞(都需要用户出手,不是代码问题)

1. **客户端仓**:远端 `luhailong-cpp/mmorpg-client` 的 `main` 仍停在 `d2b165a`(09-14),**上面没有任何帮会文件**;帮会客户端基线
   (`GuildClient.cs` 218 行,B2c 之前)在分支 `origin/codex/guild-team-roster-v12`。§2 里写"已落码"的 **B2c 与 B4a-client 在该远端任何分支上都不存在**
   ——机器 A 的客户端领先约 542MB(含一个 320MB 的 PNG 提交),上行慢,整包推送在 100% 后被远端挂断(需分段推 + 调大 `http.postBuffer` + 钉 HTTP/1.1)。
   **在那几个提交落到远端之前,不要在本机旧基线上写任何客户端批次**(B3b 客户端、B5c、B6a-cli、B6b-cli):那会造出第二份分叉的 `GuildClient.cs`。
   接手前先 `git fetch` 客户端仓,确认 `GuildClient.cs` 已含 `ApplyJoinGuild` / `NotifyGuildChanged` 再动手。
2. ~~**本机没有 Python**~~ —— **2026-09-20 晚已作废,当时的判断是错的**。本机有 **Python 3.14.7 + pip 26.2.1**(`py -3 -V` / `py -0` 都能看到;之前那句 `No Installed Pythons Found` 大概率是在 PATH 上撞到了 WindowsApps 的商店占位桩,没走 `py -3`)。
   真实缺口只有一个:**导表器的 4 个依赖一个都没装**(`openpyxl` / `Jinja2` / `PyYAML` / `protobuf`,清单见 `tools/data_table_exporter/requirements.txt`)。一条命令补齐:
   ```
   py -3 -m pip install -r tools/data_table_exporter/requirements.txt
   ```
   装完之后 xlsx 与导表器都不再是阻塞。仍然不要为了绕开依赖去手拆 xlsx 的 zip/XML——那是多会话共写的二进制,写坏了没有 3-way 合并可救。

### 8.1 B3a-2 落码要点与欠账

**结构**:四个互不相交的文件域并行实现 → 每域对抗评审 → 回修 → 第二轮评审(续跑时评审阶段未命中缓存,等于对回修后的代码又审了一遍)→ 跨域互扫。
两轮共 13 条发现(2 major / 11 minor),全部逐条核实后处理;跨域互扫:清单无漏改,login 包两域契约、全仓改名互扫、未生成符号命名、go.mod 解析四项通过。

**两条 major(都已修,值得知道)**
- **围栏脚本回 -1 ≠ "blob 确定没写"**。设计原文在 -1 分支直接释放名字。但 login 的 Redis 客户端没设 `MaxRetries`,go-redis v9.16 默认 3,
  读超时的 EVALSHA 会被**原样重发**:第 1 次执行时锁还在、SET 已落地、回包超时;重发到达时锁已过期 → -1。照原文释放,结果是**角色已带名落盘、
  登记表里的名字却被删、别人可再占同名**,全程零报错。现在 -1 与"脚本报错"共用三态回读 `readBackAccountBlob`:含 → 成功;不含 → 释放;
  读不出 / 解析不了 → **保留登记 + 记孤儿**。`03-names.md §3.11` 已补修正说明。
- **`stress_summarize.ps1` 的 `name_orphan` 列在健康压测下恒为 n/a**,而验收口径是 orphan=0,分不清"没发生"与"指标没接上"。
  根因是无 label 的 CounterVec 在首次 Inc 前不输出序列。修法两层:login 起服预置为 0(见下),脚本保留"有 stage 序列而无孤儿序列 → 打印 0"作兜底。

**清单外的一处功能改动(已入清单,23 → 24)**:`go/login/login.go` 的 `startServer` 在 `zrpc.MustNewServer` **之后**调
`loginlogic.PrimeCreatePlayerMetrics()`。位置不能动:go-zero `core/metric` 的每次写入都要过 `prometheus.Enabled()`,开关由
`MustNewServer → SetUp → StartAgent` 打开;放进 `init()` / `NewServiceContext` 会被直接丢弃。不预置的话
`increase(login_create_player_name_orphan_total[..]) > 0` 的告警恰好漏掉**第一次**孤儿(序列从无到 1,窗口内只有一个样本)。

**我裁定的一个设计未定项**:`ReservePlayerName` 回了 login 不认识的 result 码 → 拒绝建角 **并补偿释放一次**(`uncertain=false`,无延迟第二次)。
理由:读不懂就不知道它是否意味着"已登记";释放是按 `(player_id, name)` 的条件删除,而该 id 是本次新铸且已放弃的,删了不可能误伤在役角色;
不释放则可能留下一个无日志、无计数的静默孤儿。`TestCreatePlayerName_UnknownReserveResultFailsClosed` 已钉住。**不同意就回退这一处**(`tryReserveName` 的 default 分支)。

**与设计不同、保留的实现选择**
- `tools/merge_zone/player_rows.go`:"按列名拷贝"与"列检查提到任何一张表开写之前"资产通道会话(04 §4.42)**已经落过**,本批没有重造第二套,
  只把判定抽成设计点名的纯函数 `buildCopyColumns`(集合不等 → fail-closed 报错;相等 → dst 顺序;列名含反引号 → 拒绝)。
- C++ gtest 两个用例的输入是 `StockedPlayer()` 存出来的完整记录再改 name,而不是设计写的空 cold 记录:全空 `player_database` 会走
  `health==0` 的新号初始化路径,该路径在本 fixture 里从未被既有用例跑过,无法在不编译的前提下确认它不触发断言。
- `playernamereg_test` 只 Load `RoleNameRule` 单表,不用 `LoadTables`(缺任一表文件就 `log.Fatalf`,整个测试进程退出)。

**欠账(接手前先看)**
1. **login 的 Redis 客户端是裸默认值**:`svc/servicecontext.go` 构造时只传了 Addr/Password/DB,`login.yaml` 里 `Node.RedisClient` 的
   Dial/Read/WriteTimeout 是**死配置**(根本没接线,3s 与 go-redis 默认值相同只是巧合);没开 `ContextTimeoutEnabled`,ctx 截止时间不约束 socket 读写;
   `MaxRetries` 默认 3,Redis 卡住时单条命令最长约 12.5s。`Locker.AccountLockTTL: 20` 因此**不是硬上界**,超时后的正确性完全靠围栏 + 回读。
   同类现象:`pkg/locker` 的 `TryLock`(SET NX)也会被重发——第一次已加锁成功但回包超时,重发得到"key 已存在",于是回 `kLoginInProgress`
   且这把锁无人释放,要等满 20s。是否显式设 `MaxRetries` / `ContextTimeoutEnabled` 并把三个超时接线,影响面是整个 login,**另立任务评估,本批不动**。
2. **`docs/design/team-system.md` §G.2(约 :1038)仍写"name 恒为空、scene 快照明写没有昵称组件(player_battle.cpp:442-443)"**,与本批
   `BuildBattleSnapshot` 改从 `PlayerProfileComp` 取名矛盾。未改:该文件当时有别的会话的在途改动,且 90 清单 G-07 指定由组队会话合入。
   同类:`docs/design/server-merge-gap-fixes.md:23` P0-G 仍写"项目当前根本没有玩家昵称字段"(结论"合服不需改名"仍成立,原因变成全服唯一)。
3. **self-heal 恢复出的 `AccountSimplePlayer` 仍然丢 class_id / gender / zone_id**(本批只多补了 name)。既有问题,未处理。
4. **早于名字功能的旧角色**在注册表里没有名字,每次 EnterGame 与每次 Login 角色列表都会多一次 Lookup(靠 data_service 60s 负缓存吸收;
   按设计不回写账号 blob,所以会一直回源)。缺名账号的 Login 是两跳串行,最坏 2×`HomeZone.RoleListLookupTimeout`(`config.go` / `login.yaml` 注释已写明)。
5. **gofmt 存量基线**:`clientplayerlogin/` 下的 `deprecation.go`、`entergamelogic.go`、`legacy_gate_killswitch.go`、`player_class_backfill.go`,
   以及 `tools/merge_zone/audit_resources.go`、`robot/login.go` 在 **HEAD 就未格式化**(hunk 都不在本批新增行上)。验证时 `gofmt -l` 的通过标准是
   "不超出这条基线",不要为了过检查整文件格式化(`AGENTS.md §11.2`)。
6. **孤儿的运维处置**:ERROR 日志 `[player-name] orphan reservation player_id=%d name=%q account=%s` 是手工释放的输入 → 带 `x-admin-token` 调
   `ReleasePlayerName{player_id,name}`;告警 `increase(login_create_player_name_orphan_total[10m]) > 0`。目前只在 `merge-zone-runbook.md §4.4`
   与 `03-names.md` 里有,还没有独立的 ops 条目(90 清单 G-07 要求进"运维"节)。
7. 三条只经静态核对、要 Gemini 运行时留意的测试前提:miniredis 下 `consumePostMergeFlags` 流水线对不存在的 key 回 `redis.Nil`;
   `ants.Pool.ReleaseTimeout` 会等在跑的 worker 退出;`PlayerAllData` 键存在时 `EnsurePlayerAllDataInRedisAsync` 走快路径、不解引用 nil 的
   dispatcher / Kafka。以及 miniredis"脚本内先 SET 再 `error_reply`,SET 不回滚"是推断。这几条若不成立,红的是用例构造,不是生产代码。

### 8.2 B3b 服务端落码要点

- 按 **Y-02** 用函数式 Option `logic.WithPlayerNames`(收到 nil 接口不做任何事),没有写正文里的 `SetPlayerNameResolver`;`03-names.md §3.21` 已补修正说明。
- 按 **Y-07** 两个申请视图也填名字;为了可测,把视图装配抽成私有方法 `applicantViews` / `myApplicationViews`(两个 RPC 的前半段要 MySQL,logic 包单测只有 miniredis 夹具)。
- `BatchResolve` 在发 RPC 之前判一次 `ctx.Err()`:请求 ctx 已结束就不发、**不计** `guild_player_name_lookup_failed_total`。否则 locator Redis 卡住时,
  排在前面的在线 MGET 吃光预算,取名立刻 DeadlineExceeded,告警会把排障引到 data_service 这个错误的依赖上。
- 该指标用 go-zero `core/metric` 是对的:guild 的配置内嵌 `zrpc.RpcServerConf` 且 `etc/guild.yaml` 配了 `Prometheus.Host`,开关会被打开(与 data_service 不同)。
  无 label,首次失败前序列不存在,告警写 `sum(rate(guild_player_name_lookup_failed_total[5m])) or vector(0)`。
- robot 的 `member-names` 步骤**依赖 B3a-2 已验证通过**:此前建的角色没有名字,它会失败并提示清哪些账号(含 Y-09 的 9211–9219)。
- **清单外的旧问题(已单独挂任务,未改)**:`OnlineStatusResolver.BatchResolve` 没有独立超时,locator Redis 客户端同样没开 `ContextTimeoutEnabled`;
  Redis 卡住时 handler 协程约 6s 才退出,活过 3500ms 业务预算与 zrpc 的 4000ms。
- Gemini 验证:`go/guild` 下 `gofmt -l guild.go internal/logic` → `go vet ./...` → `go test ./internal/logic/... -count=1 -race`;
  慢响应用例应在约 20ms 内结束,**单个用例耗时接近 5s = resolver 漏设超时、踩到了安全网,必须当失败上报**。robot 本批**不** `go mod vendor`(Y-10)。

### 8.3 B3a-2 Gemini 验证序列(串行;全部未执行)

```text
【总则】
- 仓库根是 D:\luyuan\wuxingqitan\mmorpg。设计 §3.20 里的 E:\work\xuanming-server-mmo 是旧机器路径,不要照抄。
- 全程串行,任何一步失败就停下报告,不连续重试。
- 同一时刻只允许一个构建方(90 清单 G-08),MSBuild 必须 /m:1 /nr:false。
- 本批和 B3a-1 都未编译、未运行,所以序列里含 B3a-1 的补验证。
- 工作树里还有 B3b(go/guild、robot/guild_smoke_scenario.go)和其它会话的未提交改动(go/scene_manager、cpp 的 player_lifecycle / asset_op / cross_zone_test 等)。失败先看文件归属,再定是不是 B3a-2 的问题。

步骤 0|生成前快照。
- 工作目录:仓库根。
- 命令:`git status --short data proto generated tools/data_table_exporter/state go/proto go/shared/generated robot/vendor cpp/generated > ..\tmp\b3a2-verify\status-before.txt`(先建目录)。
- 同时与聚宝斋、组队、聊天会话确认:此刻没人在跑导表、proto-gen 或 MSBuild;Tip.xlsx 和 MessageLimiter.xlsx 没有他人未提交修改。
- 通过标准:快照已保存。
- 失败保留:冲突方名单。

步骤 1|导表加 proto 重生。
- 工作目录:仓库根。
- 命令:`.\dev.bat gen`。前置:protoc 35.1 和 protoc-gen-go 在 PATH。
- 通过标准:
  - 退出码 0;
  - 新出现 generated/tables/rolenamerule.json(数据行 id=1,min_chars=2,max_chars=12,generated_prefix=道友,generated_suffix_len=6,max_generate_attempts=5);
  - 新出现 go/shared/generated/table/rolenamerule_table.go 和 go/shared/generated/pb/table/rolenamerule_table.pb.go;
  - go/shared/generated/pb/table/login_error_tip.pb.go 含 LoginError_kRoleNameInvalid / kRoleNameTaken / kRoleNameSensitive(fault 列为空,不进 go/shared/generated/tip/faults.go);
  - 新出现 cpp/generated/table/code/rolenamerule_table.{h,cpp} 和 proto/rolenamerule_table.pb.{h,cc};
  - 生成器的段与码自检无报错。
- 失败保留:导表器和生成器的完整输出。生成器报 kMaxRpcMethodCount 超限时停下,不手改上限(G-06)。

步骤 2|Go 侧 proto 产物。
- 工作目录:go。
- 命令:`pwsh -NoProfile -ExecutionPolicy Bypass -File .\build.ps1`。它等价于 build.bat,但 build.bat 末尾有 pause,非交互环境请直接调 ps1。
- 通过标准:
  - 退出码 0;
  - `grep -c ReservePlayerName go/proto/data_service/data_service_grpc.pb.go` > 0;
  - go/proto/common/base/user_accounts.pb.go 含 `func (x *AccountSimplePlayer) GetName`;
  - go/proto/login/login.pb.go 含 `func (x *CreatePlayerRequest) GetName`;
  - go/proto/common/database/mysql_database_table.pb.go 含 ProfileComponent;
  - go/proto/common/component 含 PlayerProfileComp;
  - cpp/generated/proto/common/component/player_comp.pb.h 含 PlayerProfileComp;
  - cpp 的 scene_node_service.cpp 仍含 AcquireCreatePermitBlocking(G-08);
    (2026-10-16 更正:今后改为 AcquireAllocationPermitAsync 命中、AcquireAllocationPermitBlocking 不得命中 ——
    grpc-muduo-transport 第 4 批起 Agones 块在守护段 grpc.CreateScene.guard 里、走异步许可,见该文 §15.14 第 3 步;本节其余是历史执行记录。)
  - 再跑一次步骤 0 的 git status 存为 status-after-gen.txt,与 before 对比,他人未提交产物不得变化,diff 只允许本批和 B3a-1 的新增。
- 失败保留:build.ps1 输出和两份 status。

步骤 3|B3a-1 补验证(前置能力)。
- 工作目录:go/shared。
  - 命令:`go test ./playername/... ./generated/table/... -count=1`。
- 工作目录:go/data_service。
  - 命令:`go vet ./...`,`go test ./internal/... -count=1`。
  - 然后设 `$env:DATA_SERVICE_IT_MYSQL_USER='root'`,跑 `go test -tags=integration ./internal/store/... -run 'PlayerName|Schema' -count=1`。
- 依次在 go/login、go/match、go/guild、go/db、go/trade、go/scene_manager 里跑 `go build ./...`。
- 通过标准:全部退出码 0。集成测试 Skip 不算通过,改用 root 重跑。
- go/friend 编译不过是 friend 移植会话的既定状态,不计。scene_manager 若失败,先看是不是它自己的未提交改动(owner_epoch)。
- 失败保留:`go test -v` 输出的首个 FAIL 段,`go build` 的首屏错误。

步骤 4|§3.15a zone 库加列。阻断项:必须在任何新版 go/db 或 scene 启动之前做。
- 工作目录:go/db。
- 命令:`go run ./cmd/migrate -f etc/db.yaml -command plan`。
  - plan 里只允许出现下面六条 `ALTER TABLE player_database ADD COLUMN ...`(G-03),已经迁移过的列不会再出现,所以实际可能只有其中几条,也可能为空(B4a 或回合制战斗那边已先跑过 up):
    - `profile_component`(15,本批);
    - `asset_op_ledger`(16,B4a);
    - `settlement_ledger`(17,回合制战斗结算幂等,来自 docs/design/turn-battle-gap-closure.md §9.3,不属于帮会批次);
    - `fence_owner_epoch`(18)、`fence_save_seq`(19)(MySQL 行内围栏,来自 docs/design/db-write-fencing-mysql.md §3.2,不属于帮会批次,2026-10-15 起);
    - `inbox_ledger`(20,玩家收件箱消费端账本,来自 docs/design/player-inbox-service.md §4.4,不属于帮会批次,2026-10-15 起;只加在 player_database);
    - 另允许 `ALTER TABLE player_database_1 ADD COLUMN` 的 `fence_owner_epoch`(3)、`fence_save_seq`(4)(同上)。
  - 为什么要放行 settlement_ledger:`-command up` 按 plan 整条执行,不能挑列;17 号字段已在 proto 和生成物里,这列不加,新版 go/db 存盘同样 unknown column 失败。
  - 上面这些列之外出现任何语句(别的列、别的表、MODIFY / DROP)先停下核对。
  - plan 里 18 起的列(fence_*、inbox_ledger)和 profile_component 或 settlement_ledger 同时出现时也先停下:语句按字母排序执行,迁移后的列序会和新库建表不一致(G-03)。
  - 库名白名单拒绝时,按 cmd/migrate/main.go 的注释设置 DB_ALLOWED_DATABASES。
- 然后跑 `-command up`。plan 为空时这一步可跳过,直接做下面的核对。
- 每个 zone 库核对:对 profile_component、asset_op_ledger、settlement_ledger、fence_owner_epoch、fence_save_seq、inbox_ledger 各跑一次 `SHOW COLUMNS FROM player_database LIKE '<列名>';`,再对 fence_owner_epoch、fence_save_seq 各跑一次 `SHOW COLUMNS FROM player_database_1 LIKE '<列名>';`,各返回 1 行。
- 本机多 zone 时,对每份 zone 的 db 配置重复一遍。run/etc/go_services/z<N>_db.yaml 由启动脚本生成,当前机器上还没有这个目录,以实际存在的配置为准。
- 通过标准:plan 只含上面所列的 ADD COLUMN(或为空),跑了 up 的话退出码 0,每个库上述各次 SHOW COLUMNS 各返回 1 行。
- 失败保留:plan 全文和 up 输出。

步骤 5|go/login 静态检查。
- 工作目录:go/login。
- 命令 1:`gofmt -l login.go etc internal/svc internal/config internal/logic/pkg/playernamereg internal/logic/clientplayerlogin`。
  - 通过标准:输出不超出存量基线 clientplayerlogin 下的 deprecation.go、entergamelogic.go、legacy_gate_killswitch.go、player_class_backfill.go。这四个在 HEAD 就未格式化,不要顺手格式化。
- 命令 2:`go vet ./...`。
  - 通过标准:0 告警。重点看 lostcancel、copylocks、printf。
- 失败保留:vet 全文。

步骤 6|go/login 单测。
- 工作目录:go/login。
- 命令(a):`go test ./internal/logic/pkg/playernamereg/ -count=1 -v`。TestRules_FromGeneratedTable 依赖步骤 1 产出的 generated/tables/rolenamerule.json。
- 命令(b):`go test ./internal/logic/clientplayerlogin/ -race -count=1 -run 'TestEnterGame_PlayerNameReachesIdentityBackfill|TestRoleListWithCurrentHomeZone_|TestBackfillPlayerIdentity_|TestResolveEnterName|TestFillMissingRoleNames_'`。
- 命令(c):`go test ./internal/logic/clientplayerlogin/ -count=1 -run 'TestReservePlayerName_BudgetBelowOneReserveRPC|TestHasBudget|TestCreatePlayerName_|TestCreatePlayer_'`。
- 命令(d):整体跑 `go test ./internal/logic/clientplayerlogin/... ./internal/logic/pkg/playernamereg/... ./internal/logic/admin/... ./internal/svc/... -race -count=1`。
- 通过标准:全部 PASS,无 DATA RACE。
- 失败保留:`-v` 输出里首个 FAIL 用例的断言行,它上方的 logx ERROR 行,ants 的 `worker exits from panic` 栈(如果有)。

步骤 7|robot(90 清单 Y-10)。
- 工作目录:robot。
- 命令 1:`go mod vendor`。
- 命令 2:`git status --short robot/vendor`。
  - 只允许出现 vendor/proto/**、vendor/shared/generated/** 和 modules.txt。出现他人路径就停。
  - go.mod 和 go.sum 不应变化。
- 命令 3:`go build ./...`。
- 通过标准:
  - 退出码 0;
  - vendor/proto/common/base/user_accounts.pb.go 含 GetName;
  - vendor/proto/login/login.pb.go 含 CreatePlayerRequest.GetName。
- gofmt 基线:robot/login.go 在 HEAD 就未格式化(:349 的 struct 字面量对齐),不算本批的问题。
- 失败保留:go mod vendor 的输出,go build 的首屏错误。报 inconsistent vendoring 时停下报告。

步骤 8|tools/merge_zone。
- 工作目录:tools/merge_zone。
- 命令 1:`go vet ./...`。
- 命令 2:`go test ./... -count=1 -run 'BuildCopyColumns|AuditPlayerNameConflicts'`。
- 命令 3:`go test ./... -count=1`。集成用例带 //go:build merge_integration 标签,不会被带上。
- 通过标准:全部 PASS。
- gofmt 基线:audit_resources.go 在 HEAD 就未格式化(:480 的注释缩进),不算本批的问题。
- 失败保留:`-v` 输出的首个 FAIL。

步骤 9|go/guild(B3b 已在工作树,只做回归编译,不算 B3a-2 的验收)。
- 工作目录:go/guild。
- 命令:`go build ./...`,`go test ./internal/logic/ -count=1 -run 'PlayerName|Names'`。
- 失败单独记到 B3b 名下。

步骤 10|Java 网关。
- 工作目录:java/gateway_node。
- 命令:`mvn -q test -Dtest=LoginRpcClientParseTest,LoginRpcClientRetryTest`。
- 通过标准:
  - BUILD SUCCESS;
  - ParseTest 的 4 个用例(字段 5 有名 / 无字段 5 时 name 为 null / 未知字段 6 被跳过 / 其余)全过;
  - RetryTest 无回归。
- 失败保留:target/surefire-reports 下两个类的 txt 和 xml 报告。

步骤 11|C++(Debug x64,严格串行)。
- 工作目录:仓库根。
- 先按依赖顺序逐工程跑 `msbuild <vcxproj> /m:1 /nr:false /p:Configuration=Debug /p:Platform=x64 /nologo /v:minimal`,顺序如下:
  1. cpp/generated/proto/proto.vcxproj;
  2. cpp/generated/table/table.vcxproj;
  3. cpp/libs/engine/core/core.vcxproj;
  4. cpp/libs/modules/modules.vcxproj;
  5. cpp/libs/services/scene/scene.vcxproj;
  6. cpp/libs/services/battle/battle.vcxproj;
  7. cpp/tests/bag_test/bag_test.vcxproj;
  8. cpp/nodes/scene/scene.vcxproj;
  9. cpp/nodes/battle/battle.vcxproj。
- 也可以一次性跑 `msbuild game.sln /m:1 /nr:false /p:Configuration=Debug /p:Platform=x64`,再跑 `pwsh tools/scripts/run_cpp_tests.ps1 -Build -Filter bag_test`。
- 运行测试:
  - `build\cpp\tests\bag_test.exe --gtest_filter=PlayerFeaturePersistenceTest.*`,以仓库根为工作目录。缺 zlibd.dll 或 rdkafka*.dll 时先用 run_cpp_tests.ps1 同步 DLL。
  - 再跑整个 bag_test 回归。
- 通过标准:
  - 0 error;
  - PlayerFeaturePersistenceTest 全过,含新增的 ProfileNameRoundTripsThroughDatabaseRecord 和 MissingProfileComponentLoadsEmptyName;
  - bag_test 其余用例无回归。cpp/tests/bag_test/player_battle_settlement_test.cpp 整个文件属于回合制战斗(docs/design/turn-battle-gap-closure.md),不属于本批:
    - PlayerBattleSettlementTest.* 里"2026-09-25 §9.3"注释段下的 4 个,加上 BattleSettlementLedgerRule.*,是 §9.3 新增;
    - PlayerBattleSettlementItemTest.* 是 G1/G3(该文 §4);
    - PlayerBattleSettlementTest.* 其余 5 个更早,但测试夹具和所测的 player_battle.cpp 之后又被 G 系列和 §9.3 改过。
    - 这个文件的当前版本连同它测的代码从未编译、从未跑过,所以哪一个都谈不上"回归"。失败时照样保留输出并报告,按上面的划分记到 turn-battle-gap-closure.md 对应小节,不算本批不通过,也不算本批的回归。
- no-raw-pointer-member 因缺工具 SKIP,不计为静态检查通过。
- 归因:本批只动了 player_database_loader.cpp、player_battle.cpp、player_feature_persistence_test.cpp 三个文件,且只动了其中与名字(profile_component)相关的行。
  - player_database_loader.cpp、player_battle.cpp 里其余的回合制战斗改动都来自 docs/design/turn-battle-gap-closure.md,不是本批的:§9.3 结算幂等(settlement_ledger 的 Marshal / Unmarshal、结算账本、AckSettlementPending 销账等,连同 battle_settlement_ledger.h),以及 player_battle.cpp 里更早的 G1/G3 道具结算(该文 §4)。cpp/tests/bag_test/player_battle_settlement_test.cpp 整个文件同样属于回合制战斗,划分见上面 bag_test 那条。
  - 编译错误或测试失败落在这些改动上时,保留首个 error / FAIL 原样报告,帮会这边不要动手修。
  - 错误落在 player_lifecycle、asset_op_system、cross_zone_test 等文件时,属于其它会话。
- 失败保留:msbuild 日志里首个 error 前后 30 行,gtest 的 XML 或控制台输出。

步骤 12|stress_summarize 脚本体检(只读,不是压测)。
- 工作目录:仓库根。
- 命令:对任一含 login 快照的既有 RunDir 跑 `pwsh tools/scripts/stress_summarize.ps1 -RunDir <dir>`。
- 通过标准:
  - 脚本不报语法错;
  - 新增的「CreatePlayer stages」段出现,列为 mint / name / register / account_write / name_orphan;
  - 旧版 login 的快照整行是 n/a,其余各段输出与改动前逐字一致。
- 失败保留:脚本完整输出。

步骤 13|端到端冒烟(需要用户先授权删数据,见 91 文档 §2)。
- 前置清理:
  1. 全栈停。
  2. `redis-cli DEL account:robot_0000 account:robot_0001 account:robot_0002 account:robot_0003 account:robot_9001 account:robot_9002 account:robot_9201 account:robot_9202 account:robot_9203`。
  3. 按 Y-09 追加 account:robot_9211 到 9219,以及 account:robot_9501。
  4. 本机 dev 也可以直接 `redis-cli FLUSHALL`。
  5. 不要清 MySQL 的 testdb(id_segment 水位在里面)。全局库 player_name 可以 TRUNCATE。〔2026-12-08 更正:2026-10-30 起发号水位不在 testdb,在 etcd 的 `/id_issuer/`、`/id_registry/` 两组键里;清 etcd 时保留这两组(`docs/ops/id-issuer-runbook.md` §1、`docs/rules/stress-testing.md` 第 6 条)〕
- 确认 login 的 TableDir 下有 rolenamerule.json,然后全栈起(新版 go/db、scene、login、data_service、java gateway)。
- 起服核对:
  - login 日志含 `[player-name] registry client ready: name_len=[2,12] generated_prefix="道友" suffix_len=6 max_generate_attempts=5`;
  - login 日志没有 `RoleNameRule config invalid`;
  - `curl -s http://127.0.0.1:9101/metrics | findstr login_create_player_name_orphan_total` 输出值为 0 的序列(这验证 PrimeCreatePlayerMetrics 生效)。
- 冒烟(工作目录 robot):
  - `robot.exe -c etc/robot_smoke.yaml`,退出码 0;
  - MySQL 全局库:`SELECT COUNT(*) FROM player_name WHERE name LIKE '道友%';` 的结果 ≥ 本次新建的角色数;
  - Redis:`GET player:name:<新角色 id>` 与库里一致;
  - zone 库:`SELECT profile_component FROM player_database WHERE player_id=<id>` 在首次入场并存盘后非空;
  - `robot.exe -c etc/battle_smoke.yaml`,观战摘要 player_names 非空;
  - 回归 `robot.exe -c etc/guild_smoke.yaml`,期望 GUILD_SMOKE_OK。member-names 步骤属于 B3b,失败文案会提示清哪些账号。
- 失败保留:robot 日志,login 和 data_service 日志里的 `[player-name]` 与 `[role-name]` 行,/metrics 里 login_create_player_* 的全部序列。

步骤 14|负载(严格按 AGENTS §6.2,漏任何一步就重来)。
- 跑前:
  - 把上一轮 stress_summarize 的输出存成 prev-summary.txt;
  - 清 robot/logs 下的旧 stress-* 目录(留 1 个)、bin/log/*、tools/scripts/.run 的 pid 和 log;
  - Redis FLUSHALL;
  - kafka-offset-reset;
  - 全局库 player_name 可 TRUNCATE,testdb 的 id_segment 保留。〔2026-12-08 更正:同上,现在要保留的是 etcd 的 `/id_issuer/`、`/id_registry/`〕
- 命令:`robot\robot.exe -c etc/robot.stress-200.yaml`。
- 期间:`pwsh tools/scripts/stress_snap.ps1 -RunDir robot/logs/stress-<name>-<ts> -StartTime '<yyyy-MM-dd HH:mm:ss>' -Stages 2,5,10,15,18`。
- 跑后:`pwsh tools/scripts/stress_summarize.ps1 -RunDir <同上>`。
- 通过标准(必须有与 prev-summary.txt 的二维对比表才算完成):
  - 「CreatePlayer stages」里 name 段的均值 < 50ms;
  - name_orphan = 0;
  - EnterGame 的 fail% 不劣于基线。
- 压测期间不上传任何日志。
- 没有对比表,不得声称性能结论。

【交付口径】
- Gemini 回报每一步的实际退出码和证据路径(建议放 ..\tmp\b3a2-verify\)。
- 任何一步未执行,都要明确写「未验证」。
- Claude 侧在拿到这些结果之前,不得声称编译通过或测试通过。
```

---

## 9. 下一期工作单:B5a(2026-09-20 写,给接手的会话)

> 本节是**可直接照着开工**的工作单。与 §3 的总表冲突时以本节为准(本节更新)。
> 当前 `main` = `94f1ea2f4`(B3a-2 + B3b 服务端已合入并推送)。

### 9.1 本期做什么

**主任务:B5a —— 帮会经济的协议、配表、游戏日与号段登记。** 它是 B5b(经济服务)/ B5c(客户端)的硬前置,自己不含业务逻辑。

**并行可做:B5d 的详细设计**(不是落码)。`91` 把"先补详细设计"列为 B5d 的硬前置,而 S4 4.38/4.39 只给了接口。它是纯设计、不碰配表也不碰客户端,随时可写。要点已在 §9.6。

**不要碰**:B3b 客户端、B5c、B6a-cli、B6b-cli —— 客户端仓缺 B2c 基线,见 §8.0。

### 9.2 效力顺序(冲突时按这个,**比正文重要**)

1. `README.md` §2/§3 —— 用户拍板。
2. **`05-economy.md` 顶部的两个覆盖块**(「决策覆盖 D2」与「B4b 落地后的接口终稿」)—— 它们**明文作废了本节正文的一批写法**,不先读会照着废稿写。
3. `90-consistency.md` —— 尤其 **part2 §1**(资产三表的完整 proto,正文里根本没有)、X-01/X-02/X-04/X-13/X-15、G-03、G-04、Y-12。
4. `05-economy.md` 正文。
5. 仓库 `AGENTS.md`。

### 9.3 落码前先核这几条(我已替你查过,是现状)

- **`proto/guild/guild_db.proto` 现在只有 4 个 message**(`guild` / `guild_player_state` / `guild_member` / `guild_application`),**资产三表一行都没有**。按 X-01,`guild_asset_op` / `guild_player_op_seq` / `guild_daily_counter` 的完整定义由 B5a 照 **`90-consistency.md` part2 §1** 原样写入 —— 不要去 S1 或 §5.6 找"增量列",那两处都不全。
- **`go/guild/internal/data/tables.go` 的 `Tables()` 现在返回 4 张表**,新表要按 part2 §1 末尾给的**锁序**追加:guild → guild_player_state → guild_member → guild_application → guild_player_op_seq → guild_asset_op → guild_daily_counter。顺序即锁序,不能随便排。
- B1 的测试已按 X-09 改成由 `Tables()` 派生,所以加表**不会**打挂 `len(Tables)==4` 那类断言;但新表形状的断言要自己在集成测试里补。
  **(落码后订正,见 §10.2 ①:只有 `guild_test.go:228` 的表数断言是派生的;`guild_repo_test.go` 的 `guildTestDropTables` 仍是手写清单,加表必须同步追加。)**
- `go/shared/assetop`、`go/shared/scenenode` 已由聚宝斋会话落码(`795ea9f6a`),**签名以磁盘上的 `go/shared/assetop/reconcile.go` 为准**,别照正文抄。

### 9.4 文件数与清单(正文的 21 是旧数)

`05-economy.md §5.41` 写 21,至少要减两项:

- **减 `data/GuildLevel.xlsx`** —— X-04 / D1:GuildLevel 全表取 B2 的 10 级,B5a 不改它。
- **减 `proto/common/rollback/transaction_log.proto`** —— D2 删退款分支,不新增 `TX_GUILD_DONATE_REFUND`。

→ **19**。另外 D2 还明写「`kAssetOpStreamRules` 的 GUILD_CREDIT 一行**不改**,B4a 的 scene 白名单与 `static_assert` 均不动」,所以清单第 14/15 项(`player_asset_op.cpp`、`asset_op_system_test.cpp`)**要按 D2 复核是否还需要改**;如果确实不用改,文件数再减。开工时自己核一遍并在交付说明里写清最终数。

### 9.5 按"要不要 Python"把 B5a 切成两半

用户已拍板:**Python 由用户自己装,导表器 / proto-gen / 编译 / 测试也由用户自己跑**;Claude 只写代码与配表内容。(**2026-09-20 晚订正**:本机其实有 Python 3.14.7,缺的只是导表器的 4 个依赖,见 §8.0 阻塞 2;下面这条"两半"的切法仍然成立,B 半只是从"等装 Python"变成"等装依赖 + 等 proto-gen 发号"。)所以:

**A. 现在就能做(不需要 Python,15 个左右)**

- `proto/guild/guild_db.proto` —— 资产三表 + 三个枚举(照 part2 §1)。**索引名 `idx_<表>_<n>` 从 0 起**(X-02),第三组是 `idx_guild_asset_op_2` 不是 `_3`;`GuildAssetOpStatus` 要有 `APPLIED_PARTIAL = 5`(X-15);**不加** `GUILD_ASSET_OP_KIND_DONATE_REFUND`(D2)。
- `proto/guild/guild.proto` —— 经济 RPC 与视图消息(§5.5);`GuildAssetOrderStatus` 同样要 `APPLIED_PARTIAL = 5`。
- `data/schema/guilddonate_table.proto`、`data/schema/guildshop_table.proto`(新)—— 配表的 schema 是 **.proto 文本文件**,不是 xlsx,现在就能写(`data/AGENTS.md` 有完整规矩)。
- `go/shared/gameday/gameday.go` + `_test.go`(新)—— 游戏日:UTC+8 每天 05:00 重置(U1)。B5 是首个使用者。
- `go/guild/internal/data/tables.go` —— 追加三张表(§9.3 的锁序)。**§5.41 漏列了它**,X-09 点名要加。
- `cpp/generated/table/CMakeLists.txt` / `table.vcxproj` / `.filters` —— 登记两张新表的 `.cpp/.pb.cc/.h`。
- `go/data_service` 的 `config.go` / `id_segment_store.go` / `etc/data_service.yaml` + `tools/scripts/k8s_deploy.ps1` —— `BootstrapTags` 加 `guild_asset_op` 号段(G-04)。**这四个文件必须与 B5b 同次或更早部署**,否则 guild 取不到号段,经济写 RPC 全挂。注意 Y-14:data_service 这几个文件多批共改,错误码一律"落码时末码 +1",不写死数字。

**B. 等依赖装齐才能做(4 个 xlsx)**

- `data/GuildDonate.xlsx`(新,3 档)、`data/GuildShop.xlsx`(新,11 件)—— 默认数值见 `README.md` §4。
- `data/tip/Tip.xlsx` —— `//guild_error` 组尾追加 10 个码(§5.12 / Y-05 的 B5a 一行)。
- `data/MessageLimiter.xlsx` —— 5 行(G-01 的 B5a 一行),**按 proto-gen 实际发出的号填,所以必须在 proto-gen 之后**。

> ⚠ **改 xlsx 只能 openpyxl `load → 改/insert_rows → save`,禁止整表写回**:这几个表同时有多个会话在写,二进制不能 3-way 合并,整写等于删掉别人的行。friend 会话近期会改 `Tip.xlsx` 的 B211 单元格(`FriendBlocked` 文案),别和它同时写。

### 9.6 B5d 详细设计要写什么(并行任务,无阻塞)

目标:**回档 fail-closed**。现状是 `rollback_logic.go` 把已终结的 guild 行留着不回滚,于是回档会**复制**帮会资金与帮贡(D3 / S4 C10)。

已给定的接口(S4 4.38/4.39,`04-asset-channel.md:1534-1566`):

- guild 新增内部 RPC `ListAppliedAssetOpsSince{zone_id, player_ids, since_ms, after_op_id, limit}` → `{ops, next_after_op_id}`,`GuildAssetOpBrief{op_id, player_id, guild_id, stream, kind, status, funds_delta, contribution_delta, updated_ms}`,limit ≤500。
- data_service 新增内部 RPC `GetPlayerAssetOpLedger{player_id}` → `{found, ledger}`,读 zone Redis 的玩家 blob,只读;它实现 `go/shared/assetop/reconcile.go:173` 已有的 `LedgerReader` 接口(B4b 已落,**先读磁盘上的签名**)。
- 放置规则见 **G-10**:新文件 `proto/guild/guild_internal.proto`,不标客户端协议选项(照 `trade_admin.proto`);guild 的会话拦截器对带会话 metadata 的 `GuildInternal.*` 回 `PermissionDenied`;`GetPlayerAssetOpLedger` 放 `DataService`。两者占消息号,**不进 MessageLimiter、不进客户端白名单**。
- 查询写法见 **part2 §3 最后一行**:`ListAppliedAssetOpsSince` 不要用 S4 原文的 `updated_ms > since_ms`(无索引),改 `status IN (?APPLIED,?APPLIED_PARTIAL) AND next_attempt_ms > ?since` 走 `idx_guild_asset_op_0`,再按 `guild_id` 关联 `guild.zone_id`;**`since_ms` 早于 `now − TerminalRetentionDays` 时无法证明,默认拒绝回档**。

设计要补的是接口之外的东西:**data_service 调 guild 的鉴权与拒绝语义**(91 §2 把它列为"B5d 前"要用户确认的事)、guild 不可达时的行为(Y-13:**调用失败也拒绝**)、`accept_guild_divergence` 显式放行时逐行记什么日志、分页与 500 上限怎么和 `RollbackZone` 的批量玩家清单配合、以及告警 `accept_guild_divergence` 的口径。**不采纳**"自动生成反向 Debit"(评审 #9:玩家可能离线或余额不足,补偿本身又会卡住)。

### 9.7 协作与提交(踩过坑)

- 本仓多个 Claude 会话**共用同一个 `main` 工作树**,现在工作区里还有跨 zone 传送会话的在途改动(`go/scene_manager/**`、`cpp/player_lifecycle`、`asset_op_system`、`cross_zone_test`、`deploy/k8s/scene-manager-*`)。动手前 `ListAgents` + `SendMessage` 报一次文件范围。
- 提交一律 `git commit -- <显式路径>` 或逐个 `git add <路径>`,**不要 `git add -A`**;提交前 `git diff --cached` 逐行看,只核对文件名不够(PROGRESS.md 被卷过行)。
- 要开分支的话**不要在主工作树 `checkout -b`**(会把别的会话的 HEAD 一起带走);用 `git worktree add` 另开目录,逐路径复制后提交。B3a-2 就是这么合的。
- friend 会话近期会跑一次带客户端的全量 proto-gen,会**重写 `../mmorpg-client/Assets/Scripts/Net/Generated/` 并新增 31 个 handler 桩**。如果那时你正好在动客户端,先协调。

### 9.8 交付时必须写清

按 `AGENTS.md §10.1`:Claude 不跑构建 / 测试 / 导表 / proto-gen,交付说明必须如实写「**未编译,待用户验证**」,并给出用户可直接执行的命令序列(工作目录、命令、前置清理、期望产物、通过标准、失败时保留什么)。B5a 的验证序列骨架在 `05-economy.md §5.42`,但**路径要换成本机 `D:\luyuan\wuxingqitan\mmorpg`**,且第 6 步的 `SHOW CREATE TABLE` 断言按 X-02 改成 `idx_guild_asset_op_2`。

---

## 10. B5a 落码记录(2026-09-20,机器 B;**未编译、未导表、未 proto-gen,待用户验证**)

> 基线 `aecea79b0`。本节与 §9 冲突时以本节为准(§9 是开工前写的工作单,本节是落码后的事实)。
> `05-economy.md` 正文被本批证伪的句子,汇总在该文件顶部新增的「B5a 落地订正」覆盖块里。
> B5d 的详细设计另见 [07-rollback-fail-closed.md](./07-rollback-fail-closed.md)。

### 10.0 先看这一条:导表前必须先建两个 xlsx

`data/schema/guilddonate_table.proto`、`guildshop_table.proto` 已落盘,但 `data/GuildDonate.xlsx`、`GuildShop.xlsx` 当时还没有。**2026-09-20 晚已由用户跑 `new-tables` 生成,这条阻塞已解除**;下文保留作原因说明。
**导表器要求 schema 与 xlsx 成对**(`tools/data_table_exporter/core/table_source.py:113-116`):现在任何人跑 `dev.bat gen` / `dev.bat export` /
`gen_schema_index.py`,都会以「这些权威 schema 没有对应的源表:GuildDonate, GuildShop」整批失败,产物一个字节不落盘(读表在管线最前,连 Tip 发号都跑不到)。

- 解法只有一步:`python tools/scripts/guild_b5a_xlsx_patch.py new-tables`(幂等)。两份 schema 的文件头也写了这句话,撞到报错的人打开 schema 就能看到。
- **每小时自动 WIP 提交会把两份 schema 先单独带进 main**。另一台有 Python 的机器拉到后导表会失败,属预期;**两个 xlsx 只在一台机器上生成并提交**
  (openpyxl 每次写出的字节都不同,两台各生成一份会撞成二进制 add/add 冲突),其它机器等 pull。
- 同理,C++ 表工程已登记 12 个**尚不存在**的生成物(另有 B3a-1 登记的 `rolenamerule_*` 同样从未产出),所以**导表之前编 `table.vcxproj` 必然 C1083**,
  而 scene / gate 都依赖它。顺序只能是:建 xlsx → 导表 → 才允许任何 C++ 构建。要在导表之前先编别的会话的 C++,用 `git worktree add` 到一个不含这三处登记的提交上编,
  **不要在共用主工作树里 `git stash`**(期间文件会被别的会话改、被 WIP 任务卷走)。

### 10.1 实际手改清单(A 半 18 个,已落;B 半 4 个 xlsx,待跑脚本)

| # | 文件 | 改了什么 |
|---|---|---|
| 1 | `proto/guild/guild.proto` | 经济段:`GuildAssetOrderStatus`(含 `APPLIED_PARTIAL = 5`,X-15)、4 个视图、10 个请求/响应;`GuildService` 末尾 5 个 rpc |
| 2 | `proto/guild/guild_db.proto` | 3 个枚举 + 资产三表,照 90 part2 §1;**没有** `DONATE_REFUND`(D2),4 号留空并写明原因 |
| 3–4 | `data/schema/guilddonate_table.proto`、`guildshop_table.proto`(新) | 配表 schema |
| 5–6 | `go/shared/gameday/gameday.go`、`gameday_test.go`(新) | 游戏日 / 游戏周;另导出 `PeriodNone/Daily/Weekly` 三个常量(与 `GuildShop.limit_period` 同值,免得 B5b 写魔法数) |
| 7 | `go/guild/internal/data/tables.go` | `Tables()` 按锁序追加三表 |
| 8 | `go/guild/internal/data/guild_repo_test.go` | **清单外 +1**:`guildTestDropTables` 加三表(10.2 ①) |
| 9 | `go/guild/internal/session/session.go` | **从 B5b 提前**:`ClientMethods` 登记 5 个新方法(10.2 ②) |
| 10 | `go/guild/internal/data/asset_tables_shape_test.go`(新) | **清单外 +1**:真库断言三表的键与索引(10.2 ③) |
| 11–13 | `cpp/generated/table/CMakeLists.txt`、`table.vcxproj`、`table.vcxproj.filters` | 登记两张表的生成物:guilddonate 5 个文件、guildshop 7 个(带外键,多 `_fk.h/.cpp`);纯新增 53 行、0 删除 |
| 14–17 | `go/data_service/internal/config/config.go`、`internal/store/id_segment_store.go`、`etc/data_service.yaml`、`tools/scripts/k8s_deploy.ps1` | `BootstrapTags` 加 `guild_asset_op` |
| 18 | `tools/scripts/guild_b5a_xlsx_patch.py`(新) | B 半的配表内容 + 三个幂等子命令;**从未运行过**(静态评审过一轮,5 条意见已改) |
| B1–B2 | `data/GuildDonate.xlsx`、`data/GuildShop.xlsx`(新) | **已生成(2026-09-20 晚,用户在终端跑 `new-tables`)**:3 行 / 11 行;读回逐格核对无误,`--dry-run` 复跑报"已是目标状态";`gen_schema_index.py` 已跑,索引 31 → 34 张(+RoleNameRule +GuildDonate +GuildShop),与预期一致 |
| B3 | `data/tip/Tip.xlsx` | 脚本 `tip-codes` 在 `//guild_error` 组尾 insert_rows 10 行(预期发号 14022–14031) |
| B4 | `data/MessageLimiter.xlsx` | 脚本 `message-limiter` 追加 5 行,**必须在 proto-gen 之后** |

**最终数 = 18 + 4 = 22。** 相对 §5.41 的 21:−`GuildLevel.xlsx`(X-04)−`transaction_log.proto`(D2)−scene 白名单 −其测试
(D2 复核:`asset_op_system.cpp` 的 `kAssetOpStreamRules` GUILD_CREDIT 行已含 `TX_GUILD_SHOP / TX_GUILD_ACTIVITY_REWARD`,确实不用动;§5.41 写的 `player_asset_op.cpp` 不存在)
+`tables.go` +`guild_repo_test.go` +`session.go` +形状测试 +脚本。
文档(不计名额):号段清单的四处镜像(`deploy/k8s/README.md`、`deploy/k8s/AGENTS.md`、`docs/design/data_service_role_and_scope.md`、
`xuanming-port-decisions-20260910.md` 的 D-14 补笔,G-07)、`05-economy.md` 顶部订正块、`90-consistency.md` 三处加注、`06-activities.md:455` 的索引名、`91` 的 B5a / B5b 两行。

### 10.2 与工作单 / 设计不同的地方(都有依据)

① **§9.3 说"加表不会打挂 `len(Tables)==4` 那类断言"——只对了一半。** `go/guild/guild_test.go:228` 确实已改成与 `data.Tables()` 比;
但 `internal/data/guild_repo_test.go` 的 `guildTestDropTables` **仍是手写清单**,`TestDropListCoversTables` 断言 `len(Tables())+1`。不加就红,且集成用例会在残留表上跑。B6a / B6b 加表时同理。

② **`session.go` 提前到 B5a。** `session_test.go` 的 `TestClientMethodsCoverEveryRPCExceptScoreWrites` 遍历 `ServiceDesc.Methods`,要求每个 rpc 要么在 `ClientMethods`、
要么在 `internalOnly`——这条测试的设计意图就是"新增 rpc 必须当场表态"。五个方法语义上就是客户端方法(§5.5.3),所以与 proto 同批登记;
B5b 落实现之前,它们过了会话闸门后由 `UnimplementedGuildServiceServer` 回 `Unimplemented`。客户端在 B5c 之前不会发这 5 个号。**B5b 清单相应 −1。**

③ **形状测试。** X-09 要求"后续批次在各自集成测试里断言新表形状",part2 §1 末条要求核对复合唯一键真的建出来。与其留给人工 `SHOW CREATE TABLE`,
不如写成断言:索引集合、每个索引的列序与唯一性、三个枚举列的类型。需 `GUILD_TEST_MYSQL_DSN`,未设即 Skip。

④ **enum 列保持 enum,没有降成 uint32。** 核过 proto2mysql v0.1.1:enum → `int NOT NULL DEFAULT 0`;`go/schemamigrate/plan.go` 的主键类型白名单含 `EnumKind` 且有单测。
trade 已有 enum 列进索引的先例;**enum 进复合主键(`guild_daily_counter.counter_kind`)在本仓生产 proto 里是第一次**,形状测试覆盖它。

⑤ `GuildAssetOrderStatus` 补了 `APPLIED_PARTIAL = 5`(X-15);tip 文案标点随 `Tip.xlsx` 既有行用全角;GuildShop 204 的等级要求按 X-04 取 **6**。

### 10.3 本批查出来、工作单里没有的事

1. **schema 与 xlsx 必须成对**(10.0)。§9.5 那句"schema 是 .proto 文本文件,现在就能写"没提这个后果。已通知 friend 会话,它的用户执行序列会把 `new-tables` 排在最前。
2. **Tip 的号不是按行位置发的。** 导表器把已发的号按码名持久化在 `tools/data_table_exporter/state/mapping/tip_enum_ids/tip_enum_ids.json`,新码名按表内出现顺序取本段最小空位
   (`enum_gen._assign_tip_ids`)。所以"插到中间会让后面的码错位"是误解;"只追加在组尾"是 Y-05 的批次约定。**多会话各自导表时真正的冲突点是这份 state 文件**:
   两边给新码发了同一个空位时,后合入的一方重导,不要手改 state。组头与说明行的判据是"`//` 后是否紧贴非空白"(不是"有没有 `base=`")。
3. **聚宝斋的 `trade_asset_op` 号段从未登记。** `go/trade/internal/svc/assetchannel.go:47-54` 写明"必须登记四处",但四处清单里都没有它
   (`git log -S'trade_asset_op' -- go/data_service tools/scripts/k8s_deploy.ps1` 为空)。staging / prod 的 `AllowAutoSeed=false` 下 trade 的资产指令取不到号。
   **没替它加**(不是帮会线,且会与聚宝斋会话改同一行);挂给聚宝斋会话 / 用户。
4. `data/AGENTS.md` 的配表索引现在就是陈旧的(写 31 张,缺 `RoleNameRule`);导表后跑 `gen_schema_index.py`,预期 31 → **34** 张(+RoleNameRule +GuildDonate +GuildShop),以生成器为准。
5. 资产表里 `payload` / `resolved_by` / `resolve_reason` 会建成**可空**的 `MEDIUMBLOB` / `MEDIUMTEXT`(没有 NOT NULL、没有默认值)。B5b 的 INSERT 要显式写空值,
   否则读出来是 NULL,`Scan` 进 `string` / `[]byte` 以外的类型会失败。trade 的同形表是同样的约束。

### 10.4 用户验证序列(工作目录 `D:\luyuan\wuxingqitan\mmorpg`;全部未执行)

```text
【总则】串行执行;任何一步失败就停,保留该步完整输出(导表器 / 生成器末 200 行、第一个编译错误的上下文、失败用例输出)。
        与 friend 会话的序列合并时,顺序为:本批 new-tables → 本批 tip-codes → friend tip-text → 导表 → proto-gen
        → 两边各自的 message-limiter → 再导表。两份 xlsx 脚本都要 load→save 同一个文件,不得并发。
        开始前:git status --short data/tip/Tip.xlsx data/MessageLimiter.xlsx 必须为空(90 清单 G-08)。

0. 前置(**2026-09-20 晚实测**):本机已有 **Python 3.14.7 + pip 26.2.1**,但导表器的 4 个依赖一个都没装(`py -3 -m pip list` 只有 3 行)。一条命令补齐:
     ```
     py -3 -m pip install -r tools/data_table_exporter/requirements.txt
     ```
   `where python` 的第一条命中是 `WindowsAppspython.exe`(商店占位桩),所以**下面各步的 `python` 一律写 `py -3`**;§8.0 当初那句 "No Installed Pythons Found" 多半就是撞上了这个桩。
   依赖清单含 `protobuf>=7.35.1,<8`(checked-in protoc 35.1 的 gencode 要求);openpyxl 在 3.14 上是纯 Python 包,装最新版即可。
   要把脚本输出重定向进日志时,先执行 [Console]::OutputEncoding=[Text.Encoding]::UTF8(脚本强制 utf-8 输出,PowerShell 管道默认按 cp936 解码会显示乱码;只影响显示)。

1. 建两张新配表(任何导表之前):
     python tools/scripts/guild_b5a_xlsx_patch.py new-tables --dry-run
     python tools/scripts/guild_b5a_xlsx_patch.py new-tables
   期望:data/GuildDonate.xlsx、data/GuildShop.xlsx 出现;再跑一次输出"已是目标状态"。
   失败保留:脚本输出。脚本从未运行过,异常栈若指向脚本自身的行号,把栈贴回来即可。

2. Tip 加 10 个码:
     python tools/scripts/guild_b5a_xlsx_patch.py tip-codes --dry-run     # 先看插入位置:应在 //friend_error 组头之前(现第 203 行)
     python tools/scripts/guild_b5a_xlsx_patch.py tip-codes
   期望:"//guild_error 段 22 -> 32 个码,其余 N 个段与原有 M 行逐格一致"。

3. 导表:
     dev.bat export
     py tools/data_table_exporter/tools/gen_schema_index.py
   通过标准:generated/tables/guilddonate.json 3 行、guildshop.json 11 行(204 的 required_guild_level = 6);
     guild_error 的 tip 产物含 kGuildFundsInsufficient … kGuildContributionInsufficient 共 10 个新码,id = 14022..14031;
     tip_enum_ids.json 的 diff 只增不改;
     cpp/generated/table 下出现 code/guilddonate_table.{h,cpp}、code/guilddonate_table_comp.h、proto/guilddonate_table.pb.{h,cc}、
     code/guildshop_table.{h,cpp}、code/guildshop_table_comp.h、code/guildshop_table_fk.{h,cpp}、proto/guildshop_table.pb.{h,cc}
     (12 个,与工程登记逐一对上,缺任何一个都要回报);
     data/AGENTS.md 索引出现 GuildDonate(8 列 / 3 行)、GuildShop(9 列 / 11 行 / 外键 item_id→Item.id)。
   然后把两份 schema 与两个 xlsx 用同一条提交进库(如果 WIP 任务还没把 schema 带走;未跟踪文件要先 add,单用 commit -- <路径> 会报 pathspec 不匹配):
     git add data/schema/guilddonate_table.proto data/schema/guildshop_table.proto data/GuildDonate.xlsx data/GuildShop.xlsx
     git commit -- data/schema/guilddonate_table.proto data/schema/guildshop_table.proto data/GuildDonate.xlsx data/GuildShop.xlsx

4. proto-gen(dev.bat proto 会先重建 proto-gen.exe;本机那份是 09-09 的旧构建,不重建会吞掉 scene_node_service.cpp 的 Agones 块):
   【2026-09-20 晚实况,先读】22:10:40 有一次 proto-gen 是**旧的 09-09 生成器**跑的(当时 proto-gen-build 因 protogen 仍 require
   被移动过的 proto2mysql v0.1.0 而失败,旧版 dev_tools.ps1 没中止、照旧拿旧 exe 跑)。后果与处置:
   - protogen 已由"Data table exporter schema errors"会话按 D-14 改到 v0.1.1 + replace(未编译);dev_tools.ps1 的 Invoke-ProtoGenBuild
     已改成 go build 失败即 throw。protogen 目录要先跑一次 go mod tidy 补全 go.sum(v0.1.1 新带 gorm / go-sql-driver 等)。
   - **scene_node_service.cpp 的 Agones 块被吞了**(本机 git diff:-35 行,AcquireCreatePermitBlocking 命中 0)。
     任何 C++ 构建之前必须先恢复,并在正确的生成器跑完后复查仍命中。
   - 那次运行已把本批 5 个方法写进 proto/message_id.txt,**下次运行保留这些号**:
       GuildServiceDonateToGuild=53、GuildServiceUpgradeGuild=76、GuildServiceGetGuildDonateOptions=120、
       GuildServiceGetGuildShop=228、GuildServiceBuyGuildShopGoods=233。
     其中 53 / 76 / 120 是 friend 改名(FriendService → ClientPlayerFriend)释放出来、被生成器重新发出的号。
     项目未上线,可以接受;代价是**旧客户端构建若还发旧的 FriendService 号,会落到帮会经济方法上**,客户端必须随 B5c 重生 MessageIds.cs。
     MessageLimiter.xlsx 里这 5 个号目前都没有行(已核),message-limiter 会干净追加 5 行。
   - 当前 message_id.txt 最大 id = 238,正确生成器跑完后 kMaxRpcMethodCount 应为 239。

     dev.bat proto
   通过标准:git diff proto/message_id.txt 里属于本批的新增恰好 5 行
     GuildService{GetGuildDonateOptions,DonateToGuild,UpgradeGuild,GetGuildShop,BuyGuildShopGoods},且号码与上面记下的 53/76/120/228/233 一致;
     除 friend 改名(FriendService* 行被 ClientPlayerFriend* 取代)与 data_service 三个名字 rpc 之外,已有行的号一个不变;
     go/proto/guild/guild.pb.go 含 GuildShopOrderView 与 GUILD_ASSET_ORDER_STATUS_APPLIED_PARTIAL,
     guild_db.pb.go 含 GuildAssetOpRecord / GuildPlayerOpSeqRecord / GuildDailyCounterRecord;
     git grep -n DONATE_REFUND -- proto go/proto 为 0 行(D2);
     记录 kMaxRpcMethodCount,应 = message_id.txt 最大 id + 1(G-06:生成器报容量错就停,不手改上限);
     Select-String cpp/nodes/scene/handler/grpc/scene_node_service.cpp -Pattern AcquireCreatePermitBlocking 必须命中(G-08)。
     (2026-10-16 更正:今后 -Pattern 改为 AcquireAllocationPermitAsync,同 §8.3 B3a-2 步骤 2 的更正。)

5. 限流行(proto-gen 之后):
     python tools/scripts/guild_b5a_xlsx_patch.py message-limiter --dry-run
     python tools/scripts/guild_b5a_xlsx_patch.py message-limiter
     dev.bat export
   通过标准:generated/tables/messagelimiter.json 能查到这 5 个 id(读 10 / 写 5,窗口 1s,tip 1000)。

6. Go(各自目录;gofmt 只看本批文件):
     cd go\shared       ; gofmt -l gameday ; go vet ./gameday/... ; go test ./gameday/... -count=1
     cd go\data_service ; go vet ./internal/config/... ./internal/store/... ; go test ./internal/config/... ./internal/store/... -count=1
     cd go\guild        ; gofmt -l internal/data/tables.go internal/data/guild_repo_test.go internal/data/asset_tables_shape_test.go internal/session/session.go
                          go build ./... ; go vet ./... ; go test ./... -count=1
   通过标准:gofmt -l 无输出(有输出只对**列出的那几个本批文件**跑 gofmt -w,不要整目录格式化);gameday 全绿;
     go/guild 里 TestDropListCoversTables、TestClientMethodsCoverEveryRPCExceptScoreWrites、TestNotifyPlaceholdersAreNeverClientCallable 绿;
     未设 DSN 时真库用例为 SKIP。
   注意:go/guild 还叠着 B2s / B3b 等从未编译过的批次,编译错误先看文件归属——不在 10.1 的 #7–#10 里的不是 B5a 引入的。

7. 真库形状(本地 dev 账号,DSN 不写进文件;库名只能是 guild_test 或 guild_it_<pid>_<n>):
     $env:GUILD_TEST_MYSQL_DSN = "<user>:<pass>@tcp(127.0.0.1:3306)/guild_test?parseTime=true"
     cd go\guild ; go test ./internal/data -run TestAssetTablesShape -count=1 -v
   通过标准:PASS。它断言 uk_guild_asset_op、idx_guild_asset_op_0/1/2 的列序、idx_guild_daily_counter_0、三个枚举列为 int。
     失败 = proto2mysql 对复合唯一键 / 枚举主键的支持与预期不符:停下回报,不要退化成单列唯一键。

8. 开发库(新表由 schemamigrate 自动补建,**不需要** DROP DATABASE):
     cd go\data_service ; go run . -f etc/data_service.yaml -migrate
     cd go\guild        ; go run . -f etc/guild.yaml -migrate
   通过标准:全局库 SELECT biz_tag FROM id_segment WHERE biz_tag='guild_asset_op' 返回 1 行;〔2026-12-08 更正:表已删,这一项改为 `guild_asset_op` 在 `IdSegment.Tags` 三处清单里(`id_issuer_deploy_contract.tests.ps1` 通过)〕
     SHOW TABLES FROM mmorpg_guild 含 guild_player_op_seq / guild_asset_op / guild_daily_counter;
     guild -migrate 退出码 0(3 = 迁移锁被占,4 = 有需人工项,保留输出)。

9. C++(必须串行,且必须在第 3 步之后):
     msbuild cpp\generated\table\table.vcxproj /m:1 /nr:false /p:Configuration=Debug /p:Platform=x64
   通过标准:0 error。C1083 找不到 rolenamerule_* / guilddonate_* / guildshop_* = 第 3 步没产出对应文件,回到第 3 步查。

10. robot(90 清单 Y-10:本批改了 robot 会 import 的 proto,须 vendor;05 §5.42 第 8 步"不要擅自 vendor"的说法被 Y-10 覆盖):
     cd robot ; go mod vendor ; git status --short robot/vendor
    通过标准:只出现 robot/vendor/proto/guild 下的生成文件(robot 现在不 import gameday);出现别的路径就停。

部署顺序(Y-12,新增了客户端消息号):路由服 → gate(重载 MessageLimiter)→ guild。
data_service 的四个号段文件必须与 B5b 同次或更早部署;存量环境先跑一次 data_service -migrate 建出 guild_asset_op 行。
```

### 10.5 给 B5b 的接口备忘

- `GuildAssetOrderStatus`(客户端)与 `GuildAssetOpStatus`(库)数值逐项相同,视图装配可按值转换;新增状态两边同加。
- `gameday.PeriodKey(row.limit_period, now)`:`ok=false` 当配置错误拒绝;`key=0` 表示不占计数行。一次请求只取一次 `now`。
- `resolved_by` ≤64、`resolve_reason` ≤191 的长度库不保证(string 列是 `MEDIUMTEXT`),`assetopfix` 写入前自己校验;这三列可空,见 10.3 第 5 条。
- op_id 号段的 biz_tag 在 `idsegment.Options.BizTag`(**不是** `Minter.Name`,后者只进日志);常量值 `"guild_asset_op"`。
- B5b 清单:−`session.go`、−`tables.go`(都已随 B5a 落;X-09 让 B5b 加 `tables.go` 的那一项作废)。
- **`GuildAssetStore.Finalize` 必须同写 `next_attempt_ms = nowMs`(B5d 设计 U5b,漏了是 fail-open)。** 05 §5.19.3 的 SQL 写了 `next_attempt_ms = ?now, updated_ms = ?now`,但 B5b 实现者真正照着写的 Store 契约——`go/shared/assetop/reconcile.go:136-138` 的 `Finalize` 注释——只列了 `status / durable / last_outcome / last_reason / updated_ms`,**没有 `next_attempt_ms`**(已核实)。照注释落码,终态行的 `next_attempt_ms` 会停在最后一次重排时刻,B5d 的回档检查(`next_attempt_ms > since`)漏行 = 回档复制资产,§5.22 的清理判龄也偏早。`assetopfix` 的人工终结同理。以 05 §5.19.3 为准;那条注释属 shared/assetop 的持有会话(聚宝斋),本批没改,B5b 交付前点名核对。
- B6a 注意:`06-activities.md:1862` 评审表里仍有一处 `idx_guild_asset_op_3`(历史记录,未改),正文 :455 已订正为 `_2`。

### 10.6 评审记录

五个维度并行评审 + 逐维度对抗复核(默认每条发现是错的,证实才保留):协议与建表、gameday(含逐条手算 30 余个日期期望值)、工程 / 号段 / 表清单 / 白名单三个维度**零发现**;
xlsx 脚本 5 条(1 major:发号机制的注释写错;4 minor:幂等判定、核对覆盖面、组头判据、措辞)全部已改;完整性 8 条(schema/xlsx 配对窗口、C++ 登记的顺序约束、
交接记录缺失、验证序列漏项、四条文档过期)全部已处理,其中 1 条部分证伪(91 的 B5a 行当时已改)。

### 10.7 提交

本批**未提交**(等用户发话;每小时 WIP 任务可能先把它们带走,那是既成事实)。自己提交时按 §9.7:`git add` 逐路径 → `git diff --cached` 逐行看 → `git commit`。
未跟踪的新文件要逐个列:`data/schema/guilddonate_table.proto`、`data/schema/guildshop_table.proto`、`go/shared/gameday/gameday.go`、`go/shared/gameday/gameday_test.go`、
`go/guild/internal/data/asset_tables_shape_test.go`、`tools/scripts/guild_b5a_xlsx_patch.py`、`docs/design/guild-phase2/07-rollback-fail-closed.md`。
不要带上 `tools/scripts/friend_xlsx_patch.py`(friend 会话的)。

**两个与 friend 会话共用、不能整文件提交的文件**(2026-09-20 晚核实):
- `tools/scripts/k8s_deploy.ps1` 有两个互不相干的未提交 hunk:**本批只有约 2273 行那一行**(`BootstrapTags` 加 `guild_asset_op`);约 2833 行 friend ConfigMap 的 Sweep 段注释是 friend 会话的。只暂存自己那一块:
  - 手工:`git add -p tools/scripts/k8s_deploy.ps1`,对含 `guild_asset_op` 的 hunk 答 `y`、其余答 `n`;
  - 或非交互:`git diff -U0 -- tools/scripts/k8s_deploy.ps1 > k8s.patch`,手删掉 `@@ -2833` 起的那个 hunk,再 `git apply --cached --unidiff-zero k8s.patch`。
  - 暂存后 `git diff --cached -- tools/scripts/k8s_deploy.ps1` 必须只剩 1 删 1 增。
- `PROGRESS.md` 末尾是两条相邻的未提交条目(本批 B5a 一条、friend 一条)。两边已约定:谁先提交就一并带走对方那条,但提交说明里只写自己的工作。

---

## 11. 2026-09-21 进展:B5a 生成链已跑通 + B4c 落码(机器 B;**B4c 未编译**)

### 11.1 B5a:四个 xlsx 与生成链都已完成(用户在终端执行)

- 本机其实有 Python 3.14.7(§8.0 阻塞 2 已作废);依赖装齐后用户跑了 `new-tables` / `tip-codes` / 导表 / proto-gen / `message-limiter` / 再导表。
- 已核对(只读):`GuildDonate.xlsx` 3 行、`GuildShop.xlsx` 11 行(204 等级 6);`//guild_error` 新码 id = **14022–14031**;
  `cpp/generated/table` 下 12 个新生成物与 B5a 的工程登记逐一对上(`rolenamerule_*` 也已产出);
  5 个消息号 = **DonateToGuild 53 / UpgradeGuild 76 / GetGuildDonateOptions 120 / GetGuildShop 228 / BuyGuildShopGoods 233**(与 §10.4 实况一致,未变);
  `scene_node_service.cpp` 的 Agones 块已恢复(`AcquireCreatePermitBlocking` 命中 1);`go/proto/guild/guild.pb.go` 含经济段新消息。
- 提交状态:B5a 的代码、schema、两个新 xlsx、`Tip.xlsx` 已被每小时 WIP 提交 `4624ddf9e` 带进 main;**`data/MessageLimiter.xlsx` 与它的导表产物(`generated/tables/messagelimiter.*`、`manifest.json`)此刻仍未提交**。
- **仍未跑的 B5a 验证**:§10.4 第 6–10 步(Go 测试、`TestAssetTablesShape` 真库形状、两个 `-migrate`、`table.vcxproj` 编译、robot vendor)。

### 11.2 B4c:玩家存盘属主围栏(5 个手改文件,未编译)

设计与全部论证在 [08-save-owner-fence.md](./08-save-owner-fence.md)。一句话:**04 §4.35 的 token 围栏不实施** —— 跨 zone 会话后来落的 owner_epoch 机制
(scene_manager 铸造 epoch、守卫 Lua、被拒自毁、DBTask 带 epoch)已经堵住跨节点版 K1;B4c 只补它的四处缺口。

| # | 文件 | 改了什么 |
|---|---|---|
| 1 | `cpp/libs/services/scene/player/system/asset_op_system.cpp` | `HasFencedOwnership`;`IsPlayerMutable` 追加;`Decide` 第 5 步加一支:owner_epoch = 0 / 组件缺失时改动类 RPC 回 RETRY + `kAssetFrozen`,打 `[AssetOp] blocked: owner_epoch unknown` |
| 2 | `cpp/libs/engine/infra/storage/redis_client/redis_client.h` | 修同 key 存盘新旧颠倒(`EnqueueSave` 顶替排队旧值、继承退避);新增只读 `HasUnsettledSave`(给跨 zone 会话的 Z1 修复复用,接口已经对方确认) |
| 3 | `cpp/tests/currency_test/asset_op_system_test.cpp` | 夹具补 epoch = 1;`OwnerEpoch*` 四个用例 |
| 4 | `cpp/tests/currency_test/currency_test.cpp` | 队列顺序 / `HasUnsettledSave` / 守卫脚本结构 5 个纯内存用例;2 个真 Redis 用例(读 `MMORPG_TEST_REDIS_ADDR`,未设跳过) |
| 5 | `deploy/k8s/owner-epoch-alerts.yaml`(新) | `DbStaleOwnerWriteRejected`、`DbOwnerEpochLegacyZero` 两条 PrometheusRule |

文档(不计名额):08(新)、04 / 90 / 91 / 07 的订正标注、跨 zone 会话 runbook 末尾追加 §9(scene 侧三条值班 LogQL,判定不变)。

**要用户知道的三件事**

1. **门禁变了**(08 §8.3):共享 / 预发环境开启帮会资产操作前,除 B4c 外还要:Z1 修复、GO-2 修复(都归跨 zone 会话,同属"帮会已记账、玩家侧被旧数据盖回"的复制路径)、
   `AllowUnsafeCrossNodeHandoff = false`、`owner_epoch_unknown` 与 `legacy_zero` 恒 0、玩家 blob 与 owner_epoch 在同一非 Cluster Redis 实例。
2. **epoch = 0 的代价**:卡在 0 的存量玩家(存量 location + 一直落回同节点)在换一次节点之前资产操作会一直 RETRY;根治是 scene_manager 观察值为 0 时同节点也铸造(跨 zone 会话的一行改动,排在首次编译之后)。dev 压测前清 Redis 即不受影响。
3. **评审发现的一条既有残余**:login 预加载 EXISTS → 无条件 SET,Redis 丢键且玩家在线时可用旧数据盖掉已 durable 的 blob;修法 `SetNX`,归 login 批次(08 §8.4)。

**做法**:4 路只读侦察 + 综合 + 逐条对抗复核的缺口分析(6 条候选、5 条成立)→ 与跨 zone 会话逐条核对并约定分工(对方 `cross-zone-scene-travel.md` §12.6.9)→ 设计 → 落码 →
三视角对抗评审 + 逐条证伪(**无 blocker**,代码行为全部核对成立;16 条注释 / 文档口径已订正,2 条证伪,记录在 08 §8.9)。

**验证**:序列在 08 §8.6,全部未执行。C++ 编译必须在导表之后(已满足)、MSBuild 串行 `/m:1`。真 Redis 用例建议做一次"注释掉顶替分支应当变红"的回归证据。

**提交**:B4c 未提交。自己提交时逐路径 add;`docs/ops/cross-zone-failure-test-runbook.md` 虽是跨 zone 会话的文件,§9 那段算本批(对方已确认由本批提交)。

(2026-09-21 补:B4c 已由用户提交为 `4a86f2b2d`。跨 zone 会话已落 "owner_epoch 为 0 时同节点也铸造"(`enterscenelogic.go` sameNodeZeroMint,条件为 owner_epoch 键与 location 记录的 epoch 都是 0;键丢失而 location 记着 N 时按 N 补种、不铸造),上面第 2 条的根治已有代码,**未编译、未测试**;scene 的 `save outran reconnect lease` 现在每次退出只打一条,runbook §9 那条 LogQL 阈值是 `> 0`,不受影响。)

---

## 12. 2026-09-21 B5b 帮会经济服务 + go/guild 死锁全量修复(机器 B;**全部未编译、未跑测试,待用户验证**)

### 12.0 先看这几条

- **提交状态**:B5b 主体(约 26 个文件)已被别的会话的 WIP 提交 `9cef7b2ec`("保存跨服释放、角色外观、公会经济与好友锁序改动")带进 main,那一刻死锁修复正做到一半。**死锁修复的后续改动仍未提交**:`go/guild` 下 14 个修改文件 + 5 个新文件(清单见 12.3)。以 `git status --short -- go/guild` 为准。
- **用户硬要求"go/guild 不能有死锁"**(2026-09-21)。本批按此做了四轮修复 + 逐轮修后审计(清单 → 两两找环 → 对抗反驳 → 查漏),最后一轮独立收敛检查的结论见 12.4 末。**所有结论都来自静态推演,没有一条经过真库运行**;验收以 12.6 的真库回归为准。
- **跨会话硬依赖**:guild 依赖"数据库死锁审计与修复"会话在 `go/shared/assetop/seq.go` 里的修法 A(`AllocateSeq` 的本纪元未决行查询改为普通读,契约要求调用事务是 READ COMMITTED)。该改动与本批**必须同一批发布**;guild 先上而 shared 回退,审计 #4 的环(未决行"二级 → 主键"与终结 CAS 反序)会回来。
- **部署前提**(违反任一条都可能重新出现死锁,写进上线清单):
  1. MySQL ≥ 8.0.29(启动期 `CheckServerVersion` 会拒绝更低版本与 MariaDB);`deploy/docker-compose.yml` 现用 `mysql:latest`、K8s 用 `mysql:8.0` 浮动标签,建议钉到 `mysql:8.4`。
  2. TiDB 必须是悲观事务 + READ COMMITTED,且**不得**打开 `[pessimistic-txn] pessimistic-auto-commit`(guild 的 Claim 是 autocommit 单 key 写,它不成环的论证依赖 autocommit 走乐观模式;之前发给别的会话的"打开它作纵深防御"已撤回)。TiDB 需支持 `GET_LOCK`(启动建哨兵行用,与 schemamigrate 同一前提)。
  3. 新旧版本 guild **不得混跑**:旧版本在 Redis 互斥 / 事务外建 seq 行 / 旧锁序下运行,混跑期间原来的环会复现(被重试吸收,但违反硬要求)。停服切换或按区整体切换。
  4. 合服工具 `tools/merge_zone` 跑之前必须先置闸门并排空写流量(审计 #17 的整区改写由另一会话改成按主键逐行点更新;建帮、审批、任免不在事务内查闸门)。TiDB 下 merge_zone 的自动提交点更新与 DisbandGuild 还有一条检测器看不见的互等,修法(每行包成悲观短事务、先点锁)已转给死锁审计会话。
  5. **表结构变更(ALTER)只在 mmorpg_guild 没有 guild 写流量时执行**:DDL 的元数据锁与行锁会混成 InnoDB / MDL 各自都检测不到的环(例:建帮持 S(0) 后首次触碰 guild 表 ‖ 审批持 guild 行等 S(0) ‖ 排队的 ALTER),只能靠 1s / 5s 超时打破。生产设 `Schema.AutoMigrate=false`,由迁移 Job 在停流量后执行;本地起服的 ensureSchema 发生在本进程开始服务之前,多开实例时先停旧实例。

### 12.1 B5b 做了什么(设计与决策)

实现契约的裁决(A–K)原文在本会话 scratchpad,要点如下,均已落码:

| # | 裁决 |
|---|---|
| A | `KickMember` / `LeaveGuild` / `DisbandGuild` 末尾加 `now uint64`(与 `ApplyToGuild` 的显式 now 惯例一致);死锁修复后 `DisbandGuild` 又加了第 5 个参数 `fence FenceFunc`(§12.2 第 6 条) |
| B | inTx 的 op 固定集合追加 `donate` / `shop` / `insert_guard` |
| C | Store 子预算:Finalize / ResolveManually 2000ms、Claim / 读 1000ms;Loop 路径被 assetop 的 settleContext 截到 700ms |
| D | `AssetOp.Enabled=false` = 资产通道整体关闭:捐献 / 兑换在发号之前回 `kGuildAssetPending`,升级与两个读 RPC 照常;**整段缺失即关闭**(默认 false),本地 `etc/guild.yaml` 显式打开。05:923"只停重投、同步照常"作废(没签名器发不出同步请求),依据 08 §8.3 与 07:237 |
| E | assetopfix 人工终结不置 durable、只开 `applied` / `aborted`、`-reason` 必填 |
| F | DONATE+APPLIED 帮会在、捐献者已离帮:只记资金,计 `guild_asset_orphan_total{kind="donate",what="member_gone"}` |
| G | 插行租约取 `AssetOp.LeaseMs`;启动期 `ValidateAssetOpTiming` 要求 `LeaseMs + ReconcileIntervalMs < asset_op_deadline_seconds`、`retry_base ≤ MaxBackoffMs` |
| I | `go/shared/assetop/reconcile.go:136-138` 的 Finalize 契约注释漏 `next_attempt_ms`,属共享库持有会话,本批不改(guild 的 Finalize 与 ResolveManually 都已同写 `next_attempt_ms = now`,07 §7.4.1) |
| K | 删 `HandlerBudget`:同步投递预算 = `min(2500ms, ctx 剩余 − 1000ms)`,不足 300ms 跳过并计 `guild_asset_sync_skipped_total` |

其它落定:经济哨兵错误放 `guild_repo.go` 既有 var 块;op_id 发号复用 logic 的 `IDMinter`(号段 `guild_asset_op`,**无 snowflake 回退**);AssetError 原因码直接用 `assetop.Reason*`;D2 的退款分支零残留。

**B5b 文件**(已在 `9cef7b2ec`,之后被死锁修复继续改):
- data:`guild_repo.go`、`economy_repo.go`、`asset_store.go`、`guild_manage_repo.go`、`economy_repo_test.go`、`economy_lock_plan_mysql_test.go`、`guild_manage_repo_test.go`、`rank_zone_integration_test.go`
- logic:`economy_config.go`、`economy_config_test.go`、`economy_logic.go`、`economy_logic_test.go`、`economy_flow_integration_test.go`(`//go:build integration`)、`guild_logic.go`、`guild_manage_logic.go`
- 其余:`server/guild_server.go`、`constants/constants.go` + `constants_test.go`、`svc/asset_op.go` + `asset_op_test.go`、`svc/servicecontext.go`、`config/config.go` + `config_test.go`、`guild.go`、`etc/guild.yaml`、`cmd/assetopfix/main.go`、`tools/scripts/go_services.ps1`(只给 guild 注入 `MMORPG_ASSET_OP_SECRET_GUILD`,值取自 `run/secrets/assetop-dev.env`,不写死、不回显,`finally` 还原)

### 12.2 死锁修复:统一口径(以代码注释为准,这里是索引)

1. **表间全序** G(guild) < S(guild_player_state,player_id 升序,**0 号哨兵最小**) < M(guild_member) < A(guild_application) < Q(guild_player_op_seq) < O(guild_asset_op) < C(guild_daily_counter) **< P(guild_activity_progress)**(P 于 2026-09-28 随 B6a 追加)。登记过的例外(均已论证不成环,见 `guild_repo.go` / `guild_manage_repo.go` 函数头):CreateGuild 的**新** guild 行放在最后插;审批通过在锁 A(G,p) 之后插 M(G,p);Disband 最后删 guild 行、Transfer 改 leader_id 时才碰 guild 的二级项;**P 只在持有同帮 G 行锁时写,因此豁免第 6 条"多 key 写之前先完整主键点锁"**(2026-09-28 追加,见 `tables.go` / `activity_repo.go` 函数头)。
2. **锁定语句只做完整主键等值点操作**;`guild_member`(主键 (guild_id, player_id) 另有 uk(player_id))上的锁定 SELECT / UPDATE 一律 `FORCE INDEX (PRIMARY)`;`IN (?,?)` 拆成按主键升序的点查;需要按二级条件找行时"普通读候选 → 按主键升序逐行点锁 → 带复核条件点改 / 点删"。
3. **玩家守卫**:插 / 删成员行的事务(建帮、审批通过、踢人、退帮、解散)先锁该玩家的 S(p);解散按 player_id 升序锁全体成员的 S。
4. **全局插入守卫 S(0)**:`guild_player_state` 里 player_id=0 的哨兵行。持有者只有三类 —— 建帮、审批通过(唯一二级索引查重插入者,消除 next-key S 与插入意向互等,审计 G-OUT1)、首次建状态行的短事务(消除首插者回滚后的锁继承互等,G-C3)。启动期 `EnsureGlobalInsertGuard` 在 `GET_LOCK` 下建行,缺行即拒启;运行期缺行 fail-closed。**这是数据约定变更**:`guild_player_state` 不再是"每玩家一行"(proto 注释与 01-storage.md 待改,见 12.7)。
5. **seq 行首次建行**挪进 T-D / T-S 事务、成员行锁之下(普通读,缺行才插)。`economy_repo.go` 的 `sqlEnsureSeqRow` 是 assetop 建行 SQL 的**临时副本**(有逐列比对测试守着),等共享库提供 `assetop.EnsureSeqRowTx` 后删掉改调它。
6. **TiDB 专项**:凡是悲观事务也会改的行,多 key 写(改到二级索引列、删行)一律进显式 RC 事务,且**写之前先用完整主键点锁**(`sqlLockAssetOp` / `sqlSelectApplicationExpire`),让所有竞争者先在 PRIMARY 上串行;Claim 保持 autocommit(只写行 key)。
7. **其余**:连接串显式 `transaction_isolation='READ-COMMITTED'`(autocommit 语句也走 RC);`DisbandGuild` 在事务内按 `guild.zone_id` 查合服闸门(内部 / GM 路径也挡住);清理任务改为"普通读候选 → 每行一个短事务点锁再点删",计数行截止至少保留 8 天(上一周期的行切换后至少再留 24h,避开跨切点的兑换预留);申请后的本帮过期清理移出事务、每次最多 10 行;`EnsureSeqRowRetry` 已不再使用。

对应 friend / 死锁审计会话的编号:#2(申请表二级索引)、#3(本帮过期清理跨帮扫描)、#5 / #10(提前截止)、#6(建帮 uk 回滚)、#16(seq 首插者回滚)、#17-6(解散闸门)全部已修;#4 / #15 由共享库修法 A 解决。本会话审计另查出并修掉:离帮删成员行 ‖ 别帮审批同一玩家(缺玩家守卫)、G-C2(TiDB 乐观 autocommit 与悲观写者 TTL 级互等)、G-OUT1、G-C3、C1(启动期多副本建哨兵)、C2(seq 首插者)、C5 / C6(TiDB 计数行)、V1 / V2(TiDB 多 key 写前无点锁)、计数行清理与跨切周预留。反驳成立(不修):G-C1(8.0.29 起已持 S 再升 X 可越过排队的 X,Bug #11745929)。

> **2026-09-28 落码修正(B6a-srv)**:第 1 条的表间全序末尾追加 **P**(`guild_activity_progress`),现为
> `G < S < M < A < Q < O < C < P`;B6b 的 `guild_trial_battle` 与 `guild_trial_reward_owed` 再依次接在 P 之后(`tables.go` 的 `Tables()` 注释)。
> "登记过的例外"新增一条:**P 只在持有同帮 G 行锁时写,因此豁免第 6 条"多 key 写之前先完整主键点锁"**。
> 豁免的是这两处写法:点灯 / 团圆先 upsert P、再按主键点锁读回;解散(2026-12-22 起还有清旧期,见本节末尾)先普通读候选、再按主键升序逐行点删。两处写之前都没有单独的主键点锁。
> P 是 TiDB 非聚簇主键表,一次写要锁 {行 key, PRIMARY key} 两个 key。
> - **为什么能豁免**:P 的每个锁定者和写者,第一把锁都是同一 guild_id 的 G 行 `FOR UPDATE`,所以同一帮的 P 行任何时刻只有一个持锁者在推进。
>   TiDB 在语句末尾并行锁那两个 key 时没有第二个竞争者,不会各持一半互等。MySQL READ COMMITTED 下,upsert 命中已有行只在聚簇主键上加
>   **记录锁**(LOCK_REC_NOT_GAP),不锁间隙、不挡别帮插入;本事务此后只再写已持有的行,所以只有单向等待(与 `activity_repo.go` 文件头第 5 条一致)。
> - **后续改代码必须守的约束**(违反任一条,豁免即失效,第 6 条重新适用):
>   ① 只在已持有该帮 G 行锁(FOR UPDATE)的事务里锁或写 P。捐献、兑换只普通读 G,**不得**碰 P。
>   ② 锁定语句只做完整主键 `(guild_id, activity_id, period_key)` 等值点操作,不写 `DELETE … WHERE guild_id = ?` 这类前缀范围删。
>   ③ 读路径(`GetGuildActivities`、团圆预检)只用普通读。
>   ④ 旧期由写出新一期的那笔事务清(2026-12-22,见本节末尾),满足 ①。以后若另加不持 G 行锁的后台清理,**不享受豁免**:
>   照计数行清理的做法,逐行 RC 短事务"主键点锁 → 带复核点删",而且只删已不可能再被写的旧期行。
> - **风险**:`activity_repo_static_test.go`(不带 build tag,普通 `go test ./...` 必跑)的 `TestActivityLockOrderInSource` 按源码顺序钉住现有事务的语句次序,但钉不住"有人新增一条不先锁 G 的 P 写路径"。评审时要人工对照约束 ①。
> - **出处**:`go/guild/internal/data/tables.go` 的 `Tables()` 注释;`activity_repo.go` 文件头的"取锁序列 / 为什么不成环",以及 `deleteGuildActivityProgress` 函数头。
>   本条只登记现状,**没有改动任何事务的取锁顺序**。

> **2026-10-08 落码修正(B6b-srv2 数据层:同道历练)**:第 1 条的表间全序末尾再接两张表,现为
> `G < S < M < A < Q < O < C < P < T < W`(T = `guild_trial_battle`,位置 9;W = `guild_trial_reward_owed`,位置 10)。
> 以下各点**全部来自静态推演**,没有一条经过真库运行,验收以 §12.4 落码修正末尾列的真库回归为准。
>
> **(1)"新插 O 行"例外没有采用。** B6a 在 `tables.go` 预先登记过历练结算"按 player_id 升序逐人 (Q → O)"的写法,
> 它从第二人起是持着前一人新插的 O 行去锁下一人的 Q,要靠"本事务新插的 O 行在提交前没人拿得到"才不成环,并要求落码时在这里登记复核。
> 落码时改成了**先按 player_id 升序锁完全部合格者的 Q,再逐人插 O**:结算严格守 `Q < O`,不依赖任何例外。
> - 代价:每个得奖者多一次点锁往返(`AllocateSeq` 对已持有的 Q 行再 `FOR UPDATE` 一次,不是新的取锁位置),至多 5 人。
> - 换来的:以后有人给 `guild_asset_op` 加锁定范围扫描、或按 `(player_id, stream)` 前缀锁行,结算不会因此成环。
> - `tables.go` 里那条预登记已改写为"未采用";`activity_repo_static_test.go` 的 `TestTrialSeqGuardsLockedBeforeAnyOpInsert`
>   钉住"锁 Q 的步骤里不出现任何碰 `guild_asset_op` 的调用"。要改回逐人写法,得先把那条例外重新论证并登记到这里。
>
> **(2)"登记过的例外"新增一条:T 只在持有该行 `guild_id` 对应的 G 行锁时插入 / 锁定 / 写,因此与 P 一样豁免第 6 条。**
> T 的写者一共五类,第一把锁都是 G:登记(`RegisterTrialBattle`)、结算(`SettleTrialBattleTx`)、毒消息标记(`MarkTrialBattlePoison`)、
> 巡检判过期(`ExpireTrialBattle`)、解散(`deleteGuildTrialBattles`)。2026-12-22 起另有第六类:保留期清理,不持 G,见本节末尾。
> - **为什么能豁免**:同一帮的 T 行任何时刻只有一个持锁者在推进。TiDB 下插入 / 点改 / 点删在语句末尾并行锁 {行 key, PRIMARY key}
>   没有第二个竞争者;同一 `battle_id` 的插入者至多一个在途,首插者回滚时没有排队者,不会出现第 4 条要消的那类
>   "查重锁被继承成间隙锁、插入意向互挡"的 1213。有行时的写法仍是"完整主键点锁 → 完整主键点改"(不带复核条件,状态在锁内读回后在 Go 里判)。
> - **顺带得到的**:持着 G 之后对 T 的**普通读**是权威的,所以结算把"已结算(重复事件)/ 属于别帮"放在事务开头用普通读判定,
>   重复事件不必先把奖发一遍再回滚;锁定语句仍排在位置 9。06 §6.30"幂等检查放最后是锁序要求"只对**锁定语句**成立。
> - **后续改代码必须守的约束**(违反任一条,豁免即失效):
>   ① 只在已持有该行 `guild_id` 的 G 行锁(FOR UPDATE)的事务里插入、锁定或写 T;不持 G 的路径(视图、巡检候选读、
>      以及 2026-10-08 评审修复加的**结算入口终态预读**)只许普通读。预读是结算开事务**之前**的一次自动提交读(`TrialBattle`),
>      不取任何锁、不在任何事务里,所以不进 §12.4 的取锁序列;它只把"SETTLED 且归属相符"当结论(SETTLED 行不可变:
>      五类写者没有一类会改或删它;2026-12-22 起留满保留期会被清掉,预读照样成立,见本节末尾),读到别的状态一律不下结论,仍由持着 G 的普通读判。将来若新增会把 SETTLED 行改回别的状态的路径,要回头复核这条。
>   ② 锁定语句只做完整主键 `battle_id` 等值点操作;按 `guild_id` / `state` 找行一律"普通读候选 → 主键升序逐行点操作"。
>   ③ **帮会已解散(G 行不存在)时不写 T**。结算回 GuildGone、标记回 GuildGone、判过期回 false,都不落行。
>      06 §6.30 的"单表补插 `SETTLED/GUILD_GONE`"与 §6.31 的"单表 upsert"作废:那是不持守卫的 upsert,
>      消费者与巡检器同时处理同一局时,两条 `INSERT … ON DUPLICATE KEY UPDATE` 在 TiDB 上会各持 {行 key, PRIMARY key} 的一半。
>      枚举值 `GUILD_TRIAL_SETTLE_RESULT_GUILD_GONE = 3` 保留但不写入。
>   ④ 登记不是 06 §6.26 写的自动提交 upsert,而是"G FOR UPDATE → 普通读 → 缺行才插"的短事务(op=`trial_register`):
>      否则它就是一个能与结算 / 标记同时插同一 `battle_id` 的无守卫插入者。
>   ⑤ 将来给 T 做保留期清理(v1.1)时,活帮会的行照 ① 先锁 G;已解散帮会留下的行不再有任何写者,清理者之间用
>      "逐行短事务:主键点锁 → 点删"彼此排队即可。(2026-12-22 已落地,没有先锁 G,理由见本节末尾。)
> - **不在论证之内的输入**:同一 `battle_id` 的结果事件带着两个不同的 `guild_id`。上下文由 guild 自己发给 match、battle 原样回显,
>   正常流程不会出现;真出现时后到者在普通读那一步判 ContextMismatch(不去锁别帮的行),并发下最坏是一次插入撞键报内部错误后重试收敛。
>
> **(3)解散只删本帮 STARTED(在途)的 T 行,不删历史行。** X-14 写的"删 `guild_trial_battle`"按此收窄(06 §6.41 I12 同步收窄)。
> - **为什么必须删在途行**:帮会行一删,就再没有路径能写它们(约束 ①),会永远停在 STARTED,卡在巡检器
>   `state = STARTED ORDER BY created_ms` 扫描的队头。
> - **为什么不删全部**:v1 不清理 T(2026-12-22 起留满保留期就清,但活跃的帮随时留着三个多月的对局,结论不变),
>   活跃的满员帮一天可新增上百行(一局一行,败局不消耗次数),历史行随帮会寿命线性增长;
>   在解散事务(`txBudgetDisband` 2500ms)里逐行点删全部历史,老帮会每次都会超预算,永远解散不掉。在途行数有上界(一人同时至多在一局里)。
> - 留下的 SETTLED / EXPIRED 行此后不可变、不在巡检里,留满保留期由后台清(2026-12-22)。为了让候选读是索引内的范围读,
>   `idx_guild_trial_battle_0` 定成了 `(guild_id, state)`(06 §6.5 原写 `(guild_id)`)。
>
> **(4)W 的写者与取锁。** 结算在全序末尾插新行;转换(`ConvertOwedReward`,op=`trial_owed`)的序列是
> `Q(p, GUILD_CREDIT) FOR UPDATE(AllocateSeq)→ 插 O 新行 → W 完整主键点删`,第一把锁是 Q;诊断计数是自动提交、只改无索引列 `attempts`
> 的单 key 写(与第 6 条里 Claim 的形状相同)。
> - 转换**不建 seq 行**,所以不需要第 5 条的成员行守卫:W 行只会由结算在 seq 分配被拒时写下,那时该玩家本流的 seq 行已存在且永不删除。
>   06 §6.32 第 2 步写的"事务外 `EnsureSeqRow`"作废(它正是第 5 条消掉的写法)。
> - 同一 W 行的两个转换者先在 Q(p) 上串行,后到者点删影响 0 行即整体回滚。
> - 持有全部合格者**本帮** M 行的结算,只可能在 Q(p, GUILD_CREDIT) 上等两类不经本帮成员行的事务:兑换被拒的终结(记给玩家旧帮的指令,
>   `[M(旧帮,p)] → Q → op 点锁 → 退 SHOP 计数`;同帮的那种要先拿 M(本帮,p),排在结算后面)与转换。两者拿到 Q(p) 之后要的都不是结算
>   持有的行(已提交的 op 行 / SHOP 计数行 / 已提交的 W 行),结算只会单向等待。捐献的退款分支锁的是 GUILD_DEBIT 流的 seq 行,没有交集。
>
> **(5)计数行:结算写的是历史周期键。** 第 7 条的清理短事务不持 seq 行,它与带上限 upsert 永不相遇靠的是"upsert 只写当前周期"。
> 结算写的是**开战时**的游戏日键,不天然满足。`trialCounterPeriodWritable` 把前提补上:周期键必须严格晚于
> `DayKey(now − minCounterCleanupAge + 1h)`,否则不发奖、回 `ErrActivityPoison`(确定性失败,走毒消息标记,人工补发)。
> 会被它拦下的只有在 guild 这里滞留了约 7 天的结果 —— battle 的结果记录与 Kafka 本来也只留 7 天(06 §6.34 T11)。
> 另:结算在**持有 Q 之后**才普通读各人的次数,所以正常运行下带上限 upsert 不会再判"达上限";06 §6.30 e 步的 `errRetryTx` 只剩兜底作用。
>
> **(6)已登记的风险。**
> - `errRetryTx` 经 `inTx` 的重试通道走,每次都会让 `guild_tx_deadlock_total{op="trial_settle"}` 加 1(`txDeadlockObserved`)。
>   它不是死锁,但 §12.8 的告警 `increase(guild_tx_deadlock_total[10m]) > 0` 分不出来。正常运行下不会触发(见第 5 点);
>   真触发说明有路径绕过 seq 行守卫写了活动计数行,本来就该有人看。
> - T 行 v1 不清理,全表只增不减(2026-12-22 起留满保留期就清,见本节末尾);W 行在玩家长期不清背包时一直留着(`guild_trial_owed_rows` gauge 看得见)。
> - 结算事务最重时(5 人、全员得奖、带物品)约 50–60 条主键点语句,走默认 1500ms 子预算,**未经测量**;上线前与解散一起用真库量 p99。
>
> **出处**:`go/guild/internal/data/tables.go` 的 `Tables()` 注释(T、W 两段);`activity_repo.go` 文件头"取锁序列"与"为什么不成环"第 7–11 条,
> 以及 `deleteGuildTrialBattles`、`ConvertOwedReward`、`trialCounterPeriodWritable` 的函数头。
> 本条**没有改动任何既有事务的取锁顺序**:解散只是在删 P 与删 G 之间插入一步,其余都是新增的事务。

> **2026-12-22 修正(写出新一期时顺手清 P 的旧期)**:P 原来只增不减,正式环境历练每天一行,最多每天 3 行。
> - **问题**:解散要逐行删 P,往返数随帮会存在的天数涨。老帮会会超出解散的 2.5 秒;删角收尾走同一段,只有 2 秒。
>   整个事务回滚后重试还是一样多,帮会就解散不掉。T 当初正是因为这个只删在途行(上面 B6b 第 (3) 点),P 漏了。
> - **做法**:点灯 / 团圆和历练结算 upsert P 时,如果插出了新行(这一期的第一笔),就在同一笔事务里清同一帮、同一活动的旧期:
>   普通读候选,主键升序逐行点删,一次最多 10 行,剩下的下一期接着清(`upsertActivityProgress`、`deleteExpiredActivityProgress`)。
>   P 只在开新一期时变多,所以清理挂在这里就够;每个活动至多留十来行,解散照旧逐行点删。活动下架后不再有新一期,最后那几行留到解散,不会再变多。
> - **清哪些**:期键比正在写的小,而且 8 天没人写过(`updated_ms` 早于 `minCounterCleanupAge`)。
>   - 不能只看日期:有档期的灯会 / 团圆整个档期都用开始那天的键,进行中的那一期键可能很老,删了资金会再发一次。
>   - 8 天不能改短:迟到的历练结算还会写开战那天的行,最晚能晚到约 8 天(`trialCounterPeriodWritable`)。清早了,那天的胜场从 0 重数,资金多发。
>     `TestTrialCounterPeriodWritable` 钉着这个关系。
> - **为什么不会死锁**:两个写入点都已持有同帮的 G(约束 ①),这些行没有第二个竞争者。P 仍在 C 之后、T 之前,取锁顺序没有变。
> - **被否决的做法**:
>   - 后台任务按 `period_key` 扫:要给它建索引,而新写的期键都挤在索引末尾,又是一个热点;不持 G 的清理还得另外处理与写者的互锁。
>   - 解散时一条语句删一批:行数还是一直涨;表很小时 MySQL 可能改走全表扫描,两帮同时解散会互等。
>   - 只加长解散的预算:行数还在涨,迟早又超。
> - (2026-12-24 修订)CI 已经编译并跑过不连库的用例,语句形状由 `TestActivityStatementsShape` 守着;真库用例见 `docs/design/account-deletion.md`
>   §6.1 的「用例」,由 CI「Go 真库用例」跑(`docs/design/smoke-only-defect-gates.md` §7 D),还没有结果。

> **2026-12-22 修正(T 有了保留期清理,没有照第 (2) 点 ⑤ 的预案先锁 G)**:T 一局一行,结算靠它去重,不清就随总局数一直涨
> (`docs/design/horizontal-scale-logical-db.md` §8.7「只增不减的表要有保留期」)。
> - **做法**:历练结束满 101 天,后台把这一次历练的名单投影、对局行、开局原件、大厅在一笔事务里整组删掉(`TrialLobbyRepo.PurgeEndedTrials`)。
>   各副本都跑,靠大厅行上的条件更新认领,谁认领谁清。
> - **为什么只锁大厅、不锁 G**:到期的历练早就是终态,前五类写者都不再碰这些行;还会碰它们的只有重放,重放也先锁大厅,在同一行上排队。
>   去锁 G 反而让后台清理和帮会的日常操作抢同一把锁。
> - **为什么清掉去重行也不会重复入账**:消费入口拒收结束超过 100 天的结果(`ResultPastReplayWindow`),清理总比入口晚一天。

### 12.3 本批未提交的文件(死锁修复,`9cef7b2ec` 之后)

修改 14:`go/guild/guild.go`;`internal/data/` 的 `asset_store.go`、`economy_repo.go`、`guild_manage_repo.go`、`guild_repo.go`、`economy_repo_test.go`、`economy_lock_plan_mysql_test.go`、`guild_manage_repo_test.go`、`guild_repo_test.go`、`rank_zone_integration_test.go`;`internal/logic/` 的 `guild_logic.go`、`guild_manage_logic.go`、`economy_logic_test.go`、`economy_flow_integration_test.go`。
新建 5:`internal/data/guild_lock_order_mysql_test.go`(并发回归)、`guild_lock_plan_mysql_test.go`(B2 语句 EXPLAIN 回归)、`point_lock_order_test.go`(AST 检查"先点锁后写")、`server_version.go` + `server_version_test.go`(版本下限)。
文档:本节、`PROGRESS.md` 末尾一条、05 §5.42 第 7 步的 `-run` 正则订正。

### 12.4 最终取锁序列(摘要;完整论证在各函数头注释)

| 事务 | 取锁序列 |
|---|---|
| 启动建哨兵 | GET_LOCK → 普通读 → 插 S(0) |
| 首次建状态行 | S(0) → 普通读 → 插 S(p↑) |
| 建帮 | S(0) → S(p) → 插 M(新,p) → A(*,p)↑ 点锁点删 → 插 G(新) |
| 审批通过 | [预读] G → S(0) → S(p) → M(审批人) → A(G,p) → 插 M(G,p) → A(*,p)↑ |
| 审批拒绝 / 过期 / 撤回 | G → M(审批人) → A(G,p) 点锁 → 删 / 撤回:A(G,p) 点锁 → 条件删 |
| 申请 | G → S(p) → 本人过期 A↑ 点锁点删 → A(G,p) FOR UPDATE → 刷新或 IODKU;提交后本帮过期 ≤10 行各一短事务 |
| 踢人 / 退帮 | [预读] G → S(t) → M↑ → 删 M → A(*,t)↑ → O↑(点锁 → 带复核点改) |
| 解散 | G → 闸门 → S(全员↑) → M(全员↑) → 删 M → A↑ → O↑ → P↑ 逐行点删 → 删 G |
| 任免 / 转让 / 公告 / 升级 / 积分 | G → [M↑] → UPDATE |
| 捐献 / 兑换预留 | G 普通读 → M(G,p) → [缺行插 Q] → Q FOR UPDATE → 插 O → C(IODKU) |
| 点灯 / 团圆(B6a,2026-09-28 追加) | G FOR UPDATE → 闸门 → M(G,p) 点锁 → [缺行插 Q] → Q(p,GUILD_CREDIT) FOR UPDATE(有物品奖励由 AllocateSeq 锁,否则守卫点锁)→ [插 O] → C(带上限 IODKU) → P(G,活动,期键) IODKU → [新开一期时:同活动旧期 P↑ 逐行点删] → P 点锁读回 → 再写已持有的 G.funds / P 锁存 / M 帮贡 |
| 终结 / 人工终结 | 捐献 APPLIED:G → M → O 点锁 → CAS;被拒 / 中止:[M] → Q → O 点锁 → CAS → 退 C |
| 重排 / 毒行 | 事务:O 点锁 → 带 lease_token 复核的 UPDATE |
| Claim | autocommit,只改无索引列 |
| 清理 | 每行一短事务:点锁 O / C → 带复核点删 |

收敛检查(最后一轮,两路独立视角从零找环):**[结论见 PROGRESS 同日条目与本节 12.8]**。

> **2026-09-28 落码修正(B6a-srv)**:上表有两处改动。
> 1. **新增"点灯 / 团圆"一行**,序列照 `activity_repo.go` 文件头"取锁序列"与 `participate` 的语句次序抄录。要点:
>    - 闸门在锁住 G 之后、用行里的 `zone_id` 判定,与解散同形。
>    - 没有物品奖励时也锁 Q(`sqlLockSeqGuard`)。计数行的每个悲观写者都要先持同一 (p, 流) 的 seq 行(死锁复核 C6)。
>      活动计数行归 GUILD_CREDIT 流,也就是活动发奖走的那条流。
>    - 团圆在未锁存且人数不达标时回 `ErrActivityThresholdNotReached`,整体回滚,进度行也不留。
>    - P 之后对 G / M 的写,是本事务对已持有行的再写,不算新的取锁位置。
> 2. **解散一行**在 `O↑` 与 `删 G` 之间插入删 P(`deleteGuildActivityProgress`,做法是普通读候选、再按主键升序逐行点删)。
>    这一步必须排在提前截止之后。如果排到删申请或提前截止之前,就成了持着 P 回头取 A / O。
> 
> 上面"收敛检查"的结论出自 09-21,**不覆盖 P**。P 相关事务不成环的论证目前只有 `activity_repo.go` 文件头的静态推演(逐条对照 §12.2)。
> 真库证据要等 §12.6 补的 `TestActivity` 并发回归跑出来,在那之前不能宣称 P 无死锁。本条没有改动任何既有事务的取锁顺序。

> **2026-10-08 落码修正(B6b-srv2 数据层:同道历练)**:上表新增三行、改一行,序列照 `activity_repo.go` 文件头"取锁序列"抄录。
>
> | 事务 | 取锁序列 |
> |---|---|
> | 历练结算(op=`trial_settle`) | G FOR UPDATE → 闸门 → [T 普通读:判重复 / 判归属] → M(G,候选人↑)主键逐行点锁 → Q(合格者↑,GUILD_CREDIT):[缺行插 Q] → 守卫点锁,**先锁完全部 Q** → [C 普通读:定得奖名单] → O(得奖者↑ 插新行;AllocateSeq 再锁的是已持有的 Q)→ C(得奖者↑ 带上限 IODKU)→ P(G,活动,游戏日键)IODKU → P 点锁读回 → 再写已持有的 G.funds / P 胜场计数 / M 帮贡 → T(缺行插入;有行则主键点锁 → 点改)→ W(未决已满者↑ 插新行) |
> | 历练登记 / 毒消息标记 / 巡检判过期(op=`trial_register` / `trial_mark`) | G FOR UPDATE → [T 普通读] → T 插新行,或主键点锁 → 完整主键点改 |
> | 待入队物品转换(op=`trial_owed`) | Q(p,GUILD_CREDIT)FOR UPDATE(AllocateSeq)→ 插 O 新行 → W(p,battle_id)完整主键点删;诊断计数另走自动提交(只改无索引列) |
> | 解散(改) | G → 闸门 → S(全员↑) → M(全员↑) → 删 M → A↑ → O↑ → P↑ 逐行点删 → **T↑(本帮 STARTED 行)逐行点删** → 删 G |
>
> 要点:
> - 结算**不**用"逐人 (Q → O)":先锁完全部 Q 再插 O,严格守全序(§12.2 落码修正第 1 点)。不发奖的局(负 / 平 / 配表缺行)只走 `G → [T 普通读] → T`。
> - **2026-10-08 评审修复没有改动上表任何一行**。结算入口新增的终态预读(06 §6.29 落码修正第 10 点)发生在 `SettleTrialBattleTx` 开事务之前,
>   是不持锁的自动提交读:读到 SETTLED 就不再开事务(重复结果少一次 G 行锁),读到别的状态照旧走上面那一行序列。
>   它不引入新的锁、不引入新的等待边,不成环的论证不变。
> - 结算里 M / Q / O / C / W 的多行一律按 player_id 升序;候选由调用方给(team 0 − 逃跑,U2:含阵亡者),repo 去重排序。
> - 帮会行不存在时,结算、标记、判过期都在第一步结束,不写任何表(§12.2 落码修正第 2 点 ③)。
> - 解散删 T 这一步必须排在删 P 之后、删 G 之前,理由与删 P 相同:排到删申请或提前截止之前,就成了持着 T 回头取 A / O。
>   它只删 STARTED 行(§12.2 落码修正第 3 点);`guild_trial_reward_owed` 不删。
> - 源码次序由 `activity_repo_static_test.go` 的 `TestActivityLockOrderInSource`(不带 build tag,普通 `go test ./...` 必跑)钉住:
>   先钉 `settleTrialBattle` 里各步骤的先后,再逐个钉步骤内部的语句先后;`DisbandGuild` 的次序表加了 `deleteGuildTrialBattles`。
>
> 上面"收敛检查"的结论出自 09-21,**不覆盖 P、T、W**。T / W 相关事务不成环的论证目前只有 `activity_repo.go` 文件头第 7–11 条的静态推演。
> 真库证据要等下面这组并发回归跑出来(与 §12.6 第 5b 步同一套前提:独占实例、MySQL ≥ 8.0.29、`-p 1`、账号有 CREATE / DROP DATABASE 与 PROCESS 权限),
> 在那之前不能宣称 T / W 无死锁:
> ```
> $env:GUILD_IT_MYSQL_DSN = "<账号>@tcp(127.0.0.1:3306)/"    # 口令不写进任何文件;库名被忽略
> go test -tags=integration -p 1 -count=1 -v -run "TestActivityIT_Trial|TestActivityIT_DisbandDeletesStartedTrial" ./internal/data
> ```
> - 判死锁的四条并发用例(都比对 InnoDB 的 LATEST DETECTED DEADLOCK):`TestActivityIT_TrialConcurrentDuplicateSettlesOnce`(同一局 6 路结算)、
>   `TestActivityIT_TrialConcurrentWithLanternAndShop`(结算 ‖ 点灯 ‖ 兑换预留,同帮同人)、`TestActivityIT_TrialConcurrentSettleVersusDisband`、
>   `TestActivityIT_TrialConcurrentOwedConvert`(转换 ‖ 转换 ‖ 兑换预留)。通过标准同 5b:全部 PASS,**不许出现 SKIP**。
> - **前置**:本批的 `proto/guild/guild_db.proto`(两表两枚举)已 proto-gen。否则 `go/proto/guild` 里没有 `GuildTrialBattleRecord` 等类型,包在编译阶段就失败。
> - TiDB 上这些用例只能按概率撞;T 的"各持一半"类互等在 MySQL 上本来就不成环,所以 MySQL 全绿**不能**当作 TiDB 下的证据。

### 12.5 仍需用户 / 别的会话拍板或处理

1. **全局串行的可用性代价**:建帮、审批通过、首次建状态行在 S(0) 上全服串行;持有者在后续锁上最多等 1s,期间排队者可能 1205 → 客户端收到 `GuildBusyRetry`。压测若证明是瓶颈再议。
2. **审批通过是 P1 的第二个例外**(先锁申请行再插成员行):已论证不成环,需主设计确认接受。
3. **共享库**:`EnsureSeqRowTx` 落地后删 `sqlEnsureSeqRow` 副本;`seq.go` 约 123 行"Finalize 不锁 seq 行"对 guild 已不准确;`go/trade` 的事务外建 seq 行与 guild 的 C2 同形;`reconcile.go:136-138` 注释漏 `next_attempt_ms`;assetop 传输失败时覆盖 `last_outcome=0`,assetopfix 分不清"scene 回 UNKNOWN"与"没拿到答复"(工具里已加第 0 步人工核对)。
4. `go/guild/go.mod` 的 `prometheus/client_golang` 仍标 `// indirect`(svc 已直接 import),下次 `go mod tidy` 会改它。
5. `tools/scripts/lib/assetop_dev_secret.ps1` 的 `Set-StrictMode -Off` 会随 dot-source 带进调用脚本(现无影响)。
6. 单独用 `go_services.ps1` 起 trade 仍拿不到 TRADE 密钥(不在本批范围)。

### 12.6 用户验证序列(工作目录 `D:\luyuan\wuxingqitan\mmorpg\go\guild`;全部未执行;串行)

```
1) gofmt -l .                                   # 期望无输出;有输出就 gofmt -w 列出的文件后重跑
2) go build ./... ; go build ./cmd/assetopfix
3) go vet ./... ; go vet -tags integration ./...
4) go test ./... -count=1                        # 不设 DSN:真库用例全部 SKIP,其余全绿
5) 真库(MySQL ≥ 8.0.29;账号需 CREATE/DROP DATABASE 与 PROCESS 权限;独占实例;库名只能 guild_test):
   $env:GUILD_TEST_MYSQL_DSN = "<本地 dev 账号>/guild_test?..."   # 不写进任何文件
   go test ./internal/data -p 1 -count=1 -v
   go test -tags integration ./internal/logic -p 1 -count=1 -v
   通过标准:锁序 / EXPLAIN / 并发回归(TestGuildLockOrder* / TestGuildInsertGuard* / TestEconomyLockOrder* /
   *LockingStatements* / TestCheckServerVersion_TestDatabase)显示 PASS 而不是 SKIP;记下 SELECT VERSION()。
6) 可选强证据:临时撤掉某一处修复(如 FORCE INDEX 或玩家守卫),对应并发用例应当变红,再恢复。
7) TiDB(悲观 + RC,pessimistic-auto-commit 保持默认 false):把 DSN 指向 TiDB 重跑第 5 步的 data 包部分。
8) 运行时:etc/guild.yaml 的 AssetOp.Enabled=true 起 guild,日志应出现 goroutine
   guild.scene_node_watch / guild.asset_op_reconcile / guild.asset_op_cleanup 与版本自检 Info;
   核对 guild 的 PlayerLocatorRedis 与 scene 写 player:{id}:location 是同一实例。
9) 字面量守卫(仓库根):rg -n "(stream|counter_kind|kind)\s*=\s*[0-9]" go/guild/internal/data   → 0 行
                       rg -n "status\s*=\s*[0-5]\b" go/guild/internal/data                   → 0 行
                       rg -n "change-me-dev" go tools                                        → 0 行
```
失败时保留:失败用例名与断言、`-v` 输出、`SHOW ENGINE INNODB STATUS` 的 LATEST DETECTED DEADLOCK 段、MySQL 版本。

> **2026-09-28 落码修正(B6a-srv)**:在第 5 步之后补一步帮会活动的真库并发回归。要求同第 5 步:串行执行、独占实例、MySQL ≥ 8.0.29。
> ```
> 5b) $env:GUILD_IT_MYSQL_DSN = "<有 CREATE/DROP DATABASE 与 PROCESS 权限的账号>@tcp(127.0.0.1:3306)/"   # 口令不写进任何文件;库名被忽略
>     go test -tags=integration -p 1 -count=1 -v -run TestActivity ./internal/data
> ```
> - **通过标准**:全部 PASS,**不许出现 SKIP**。用例只在 DSN 未设置时 Skip;设置了却连不上或建不了库会直接红,不能当 Skip 处理。
> - **判据**:并发用例(`TestActivityIT_LanternConcurrent*`、`TestActivityIT_ConcurrentLanternVersusDisband`、`TestActivityIT_ConcurrentLanternVersusShopSamePlayer`)
>   比对 InnoDB 的 LATEST DETECTED DEADLOCK 段来判死锁。原因是 `inTx` 会吸收 1213 并重跑,只看返回值看不见死锁。
>   `-p 1` 是为了防止别的包的并发测试覆盖死锁现场。
> - **隔离**:每个用例自建一次性库 `guild_it_<pid>_<n>`,结束时 DROP,不碰 `mmorpg_guild`。
> - **失败时保留**:内容同上。
> - **工作目录**:`go\guild`(机器 A 为 `E:\work\xuanming-server-mmo\go\guild`)。
> - **前置**:B6a 的导表与 proto-gen 已跑完(§13.2 ①)。否则 `go/proto/guild` 里没有 `GuildActivityProgressRecord`,包在编译阶段就失败。

### 12.7 文档待同步(本批只改了本节与 05 §5.42 第 7 步)

01-storage.md §2.1 规则 4("判定用加锁读")→ 守卫之下 RC 普通读;§2.1 补 P2 / P3 / P4、全局插入守卫与 CreateGuild / 审批通过两个例外;"guild_player_state 每玩家一行"→ 另有 0 号哨兵(proto 注释同改,需重生);02-management.md §6.1"操作者与目标用一条语句 IN (?,?)"→ 两次点锁、§6.2a 补 transaction_isolation、I3 锁序加 S、CancelApplication 改 RC 短事务;05-economy.md §5.15 / §5.20 / §5.22(seq 行在事务内建、提前截止与清理改点锁点删);90 X-14 的解散顺序改为"删成员 → 删申请 → 提前截止";`docs/ops/incident-friend-lock-order-deadlock-2026-09-21.md` §7.2 的 guild 三行标为已修;运维节补 assetopfix 与告警(见 12.8)。

> **2026-09-28 落码修正**:"90 X-14 的解散顺序"这一项已同步,见 X-14 的落码修正。同步后的顺序是:删成员 → 删申请 → 提前截止 → **删 P**(B6a 新增,逐行点删)→ 删 G。
> 本清单里其余各项本轮没有处理,仍然待同步。

### 12.8 运维要点

- **assetopfix**:`assetopfix -f etc/guild.yaml list [-min-age-min 60] [-limit 50]`;`assetopfix -f etc/guild.yaml resolve -op <id> -as applied|aborted -operator <名字> -reason <依据> -confirm <id> -txlog-checked [-force]`。前置:PENDING、创建早于 30 分钟、`last_outcome=0 且 attempts≥10`(`-force` 只跳这一条)。**last_outcome=0 也包括传输失败 / 超时**:动手前先确认 scene 可达、Loki 里循环仍在报 `[AssetOp] Scene returned UNKNOWN; not finalizing op_id=<id>`。退出码 0 成功 / 1 出错 / 2 前置不满足 / 3 已非 PENDING。审计行 `[AssetOpManual] …` 为 ERROR 级。
- **告警**(建议,BK8s 落规则):`increase(assetop_unknown_total{service="guild"}[10m]) > 0`;`assetop_pending_oldest_age_seconds{service="guild",stream="2"} > 86400`;`increase(assetop_partial_total{service="guild"}[1h]) > 0`(部分发放需人工补偿);`increase(guild_tx_deadlock_total[10m]) > 0`(本批的验收指标:应恒为 0);`guild_cache_invalidate_failed_total`、`guild_asset_orphan_total` 持续上升。
- **密钥**:只从环境变量 `MMORPG_ASSET_OP_SECRET_GUILD` 读(≥32 字节,缺失 / 过短且 `AssetOp.Enabled=true` 即拒启);本机由 `go_services.ps1` / `start_game.ps1` 从 `run/secrets/assetop-dev.env` 注入。
- **门禁**:共享 / 预发环境开启 `AssetOp.Enabled` 前满足 08 §8.3 六条。

---

## 13. 2026-10-09 收口:二期全部批次已落码并进主干(机器 A;2026-10-10 补:客户端生成物、限流表源行、配表索引)

服务端仓 `E:\work\xuanming-server-mmo`,客户端仓 `E:\work\mmorpg-client`。§8–§12 写于机器 B(`D:\luyuan\wuxingqitan\mmorpg`),照做时把路径换成本机路径。
本节取代 2026-09-28 版的 §13(那一版写的"B6a 未导表、未 proto-gen""name_norm 待迁"都已过期)。

### 13.0 先看这几条

- **二期 20 个批次的代码都在主干了**:服务端 `origin/main` 含 `43e5a9953e`,客户端 `origin/main` 含 `de41479f` 与 `f5370798`(生成物)。
- **"go/guild 不能有死锁"仍是硬要求**。B6b 把表间全序接到 `… < P < T(guild_trial_battle) < W(guild_trial_reward_owed)`;
  历练结算**没有使用**预登记的"新插 O 行"例外,而是先锁完全部 Q 再插 O(§12.2 / §12.4 的 2026-10-08 落码修正)。
- **落码的会话(Claude)一条构建、测试、生成命令都没跑**(AGENTS §10.1)。下面"运行证据"一列全部引自 Codex 写在
  `docs/PROGRESS.md` 2026-10-08 各条里的实跑记录,不是落码会话自己的结论;没有列出证据的格子 = 没有任何运行证据。
- **客户端主干已恢复可编译**(2026-10-10,`f5370798`):`de41479f` 引用的活动协议类型、消息号和错误码已补齐,离线编译 393 个文件 0 错误。
  `de41479f` 到 `f5370798` 之间的主干编不过(31 个 CS0246),二分定位问题时避开这一段。

### 13.1 各批次落在哪、有什么运行证据

| 批次 | 提交 | 运行证据(Gemini,2026-10-08) | 与设计的偏差记在哪 |
|---|---|---|---|
| B3b 名字(服务端 + 客户端) | 服务端早先已在主干;客户端 `90c38fd` | 无 | `03-names.md` §3.22 / §3.24 落码修正;`90-consistency.md` Y-08 |
| B5c 帮会经济客户端 + robot 经济冒烟 | 客户端 `98cd0d9`;robot 在主干 | 无(组队会话的编译检查发生在评审修复之前) | `05-economy.md` 各节落码修正;`mmorpg-client/Docs/GuildUI.md` |
| B5d 回档前检查帮会资产分歧(三子批) | 主干;评审修复 `7708581eeb`、`64f0e3301c`、`4f1b6b2544`、`43e5a9953e` | data_service 构建成功;`guildcheck` 用例通过;config 与 ledger / recall 定向回归 64 个顶层、85 个含子用例通过。guild 侧见 B6b-srv2 行 | `07-rollback-fail-closed.md` 各节落码修正(清理水位 §7.4.2、复查预算 §7.5.3 第 7 条、AssetOp 段缺失) |
| B6a-srv 灯会 / 团圆 | `ed75ad177` 起,在主干 | guild.exe 构建成功;constants / activity / logic / data 四包 58 个顶层用例通过(基线 `c14ddf7`) | §12.2、§12.4;`06-activities.md` §6.46 落码修正 |
| B6b-srv1 battle + match | 主干 | match 的活动 / 内部 RPC / 会话用例通过;`battle_data`、`match_internal`、`match_event` 的 pb 文件单独编译 0 警告 0 错误。**battle 节点整体未构建** | `06-activities.md` §6.17–§6.21 落码修正 |
| B6b-srv2 历练结算 + robot S9–S15 + match_internal 工程登记 | `43e5a9953e` | guild.exe 重新构建成功;config / kafka / data / logic / svc 五包 164 个顶层、226 个子用例通过,0 失败 0 跳过(只用 miniredis 与进程内替身,**没连真库、Kafka、match**) | `06-activities.md` 顶部"落码状态"与 §6.22–§6.35a、§6.49;§12.2 / §12.4 |
| B6a-cli + B6b-cli 活动页与历练 | 客户端 `de41479f`;生成物 `f5370798` | 2026-10-10 落码会话在客户端仓本机实跑:生成后 `client_compile_check.ps1` 393 个文件 0 错误(生成前 31 个);帮会测试程序集与帮会编辑器脚本单独编译各 0 错误;`GuildClientTests` 139 条在 Unity 自带的 Mono 上用真实 NUnit 断言执行,138 条通过、1 条要调引擎原生接口跑不了(把一句文案改坏后同一跑法报 2 条断言失败,确认能抓错)。**没跑**:`GuildWindowTests` 54 条与截图验收(要编辑器) | `mmorpg-client/Docs/GuildUI.md`「同道历练」;提交说明 |

B5d 用户没有回答选择题,按设计推荐项落码:Q1 = 方案 A(guild 内部 RPC 无凭据,靠会话身份拒绝客户端,**NetworkPolicy 待补**)、
Q2 = 三个 `Rollback*` 一律要 `x-admin-token`、Q3 = 写后分歧只报错 + 告警 + 人工补偿、Q4 = 拆三批、
U9 = "不可证明"可被合法放行覆盖、U10 = 静态 Endpoints(`127.0.0.1:50300`)。要改口径先改 `07-rollback-fail-closed.md` 再改代码。

评审情况:B5d 两轮、B6b-srv2 一轮、B6 客户端一轮,都是"多视角查找 → 三票核验 → 修复"。确认的全部是 P2,没有 P0 / P1;
**修复之后没有再跑下一轮评审**。B6b-srv2 的 Gemini 用例是在含修复的 `43e5a9953e` 上跑的。

### 13.2 待办(按顺序;生成与构建交 Gemini 或用户执行)

① **客户端生成 —— 帮会三份已补(2026-10-10,`f5370798`),整份重跑留给装备批次**。
   已做:`Guild.cs`、`GuildErrorTip.cs` 用 protoc 35.1 按 `tools/gen_proto.ps1` 的参数只对帮会两个 proto 生成(源 = 服务端 `origin/main` `f478fa9c43`);
   `MessageIds.cs` 只并入 `tools/gen_messageids.ps1` 输出里新增的 239–243 五行。同一条 protoc 命令重生成 `Chat.cs`、`LoginErrorTip.cs` 与库里内容一致(只差行尾)。
   **没有整份跑两个脚本,原因都在装备批次**:`gen_proto.ps1` 的文件表里有 `generated/code/proto/tip/equip_error_tip.proto`,服务端主干还没有这个文件,protoc 整份失败;
   `gen_messageids.ps1` 整份输出会删掉 `EquipItem` / `UnequipItem`(它们的号还没进服务端主干的 `proto/message_id.txt`)。装备批次的服务端生成进主干之后,
   再整份跑一次(都带 `-ProtoRoot`),帮会这三份应当不再有差异。
   还欠:EditMode 的 `GuildWindowTests`(54 条)与 `GuildUiVerification.CaptureAll` 截图(26 张),要 Unity 编辑器。

② **RPC 包装生成**(仓库根目录,全量 proto-gen):`guild_internal`、`match_internal` 两组 C++ 包装代码(grpc_client、service_metadata)
   与三个内部 RPC(`GuildInternal.ListAppliedAssetOpsSince`、`MatchInternal.StartActivityBattle`、`DataService.GetPlayerAssetOpLedger`)的消息号还没生成。
   Codex 记录:包装生成器被本机 Windows 应用控制策略拦截(CodeIntegrity 3077 / 3033),没有绕过。**这一步不过,gate / scene / battle 三个节点编不过。**
   工程登记已就位(`cpp/generated` 下 proto / grpc_client / rpc 各 8 处,guild_internal 与 match_internal 都登了),文件名以生成后的 `git status` 为准,对不上就改登记。

③ **`data/MessageLimiter.xlsx` 的活动 5 行 —— 源表已补(2026-10-10),产物还没重导**。已追加 239 / 240 / 242 / 243 各 5/1s、241(`GetGuildActivities`)10/1s,
   用 openpyxl `load → append → save`。**没有重导产物**,两个原因:主干上叠着装备批次还没导出的表与 tip(沙盒导表读到 39 张表、`equip_error` 段,
   整份导表会连带产出别人的两百多项差异,不该由帮会这边单方面采用);当时本机内存见底(提交余量约 1 GB),protoc 起不来(退出码 `0xC000012D`)。
   等装备批次的导表一起出,`generated/tables/messagelimiter.{json,pb}` 与 `manifest.json` 会自然带上这五行;在那之前这五个 RPC 走默认限流(3 / 窗口),活动页连点会被限。
   别的会话若也在改这张 xlsx,二进制合不了,后合的一方用 openpyxl 重新追加自己的行(§4)。

④ **`robot` 执行 `go mod vendor`**:`robot/vendor/proto/guild/guild.pb.go` 还是没有活动类型的旧版本,robot 目前编不过。
   执行后 `git status --short robot/vendor` 只允许出现本期 proto 与表生成物路径;出现别的会话的路径就停下报告。

⑤ **配表索引 —— 已重生成(2026-10-10)**:`data/AGENTS.md` 的生成块现在有 `GuildActivity`、`GuildRule` 10 列、`MessageLimiter` 73 行,
   也带上了主干里装备批次已有的五张表(索引只反映 `data/schema` 与源表的现状)。以后改表照旧重跑 `gen_schema_index.py`。

⑥ **重编并替换 `bin/go_services/guild.exe`**。`name_norm` 列已迁,不用再迁表:
   已迁(2026-10-08,会话「帮会库 name_norm 列迁移」执行):本机 MySQL `mmorpg_guild.guild.name_norm` = `varchar(191) utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'pb:11'`,
   `uk_guild` 整列唯一(information_schema 核到 NON_UNIQUE=0、SUB_PART=NULL),表 0 行、其余表未动。`bin/go_services/guild.exe` 已换成过渡版
   (`1ad634443d` + 从 `9da27f9a4d` 覆盖 go/guild 与 go/schemamigrate 的 go.mod / go.sum、schemamigrate/plan.go、plan_test.go;proto2mysql v0.2.0;7 张表;不含 B6a / GuildInternal),
   旧 v0.1.1 改名 `guild.exe.v0.1.1-20260922.bak`。实测:新 exe `-migrate` 迁前退出码 4 / 迁后 0;旧 exe 对新表退出码 4;新 exe 经 `go_services.ps1 start-exe` 真实启动到 50300 LISTEN。
   明细见 `docs/PROGRESS.md` 2026-10-08 条目,证据在 `run/verify-guild-name-norm-20261001/`。
   过渡版用旧生成码加载配表,**导表之后它会在 LoadTables 退出**,所以要用主干重编的 guild.exe 覆盖它;新 exe 首启自动补建
   `guild_activity_progress`、`guild_trial_battle`、`guild_trial_reward_owed` 三张表。

⑦ **真库与联机验证**(都还没跑):见 §13.3。

⑧ **K8s**:guild 的清单由「单点加固」会话写,照最终的 `go/guild/etc/guild.yaml` 抄(本期新增 `MatchRpc`、`Activity.TrialResult` 两段)。
   还欠:B5d Q1 要的 NetworkPolicy;k8s 里 data_service 没配 `GuildInternalRpc`(回档一律被拒,`07` §7.9.1)。
   **2026-10-16 更新(「消除单节点」会话,未编译未测试)**:清单、ConfigMap(`AssetOp` / `Activity` 整块从 guild.yaml 原样搬运,`AssetOp.Enabled` 固定 false)、
   `guild-migrate` Job、镜像登记已落码;data_service 的 K8s ConfigMap 已配 `GuildInternalRpc`(按 Service 名 `guild.<infra>:50300`)与三个 `Rollback*` 的 `MethodTimeouts`。
   同批改了 go/guild 两处:注册进 etcd 的地址改走 `advertisedHost`(K8s 上 `ListenOn` 是 0.0.0.0,原样写进 NodeInfo 路由服拨不通)、
   `MySQL.MaxOpenConn / MaxIdleConn`(以前不设上限)。NetworkPolicy 与资产通道开关在 BK8s 后续块。见 `deploy/k8s/README.md`「帮会 guild」。
   **2026-10-16 第二块(同一会话,未编译未测试)**:`k8s_deploy.ps1 -AssetOps on|off`(签名密钥 `MMORPG_ASSET_OP_SECRET_GUILD/_TRADE` 经 Secret 注入 guild / trade / scene,
   guild / trade 的 `AssetOp.Enabled` 跟随开关,三方 Pod 模板带密钥指纹并做跨命令核对)与 `-NetworkPolicies on|off`(scene 50000 / guild 50300 / match 50500 的 gRPC 口准入),
   两者默认 off;`-AssetOps on` 必须同时 `-NetworkPolicies on`。放行名单按现在的代码重排,与 G-05 原文有三处出入(scene 加 player-inbox、match 加 gate 回退、guild 不放 match),
   见 `deploy/k8s/README.md`「gRPC 口准入与资产通道」。告警与 Loki ruler 仍在后续块。

⑨ **Java 版(AGENTS §12)**:帮会二期整体**待做**。Java 仓不在机器 A,`PARITY.md` 没有登记;客户端可见契约(guild.proto 的活动消息、
   消息号 239–243、tip 14032–14041、GuildActivity 表)已在本仓主干,Java 版对齐时以这些为准。

### 13.3 验证入口(除 §13.1 列出的单测外,全部未执行)

- **B6b-srv2**:`06-activities.md` §6.46 B6b-srv2。真库集成用例要设 `GUILD_IT_MYSQL_DSN`(不是早期文档写的 `GUILD_TEST_MYSQL_DSN`):
  `go test -tags=integration -p 1 -count=1 -v -run "TestActivityIT_" ./internal/data`,通过标准是无 SKIP、无 InnoDB 死锁段。之后跑本文件 §12.6 全序列与第 5b 步。
- **部署顺序**:battle → match → 路由服与 gate → guild(match 新而 battle 旧时结果不带活动上下文,玩家白打)。
  guild 的 `PlayerLocatorRedis` 必须与 battle 的 zone Redis 同实例同 DB;`Activity.TrialResult.Partitions` 须等于 match 的结果 topic 分区数;
  `Activity.TrialResult.Enabled: true` 必须显式写,不写就不消费。
- **冒烟**:`robot` 下 `.\robot.exe -c etc/guild_smoke.yaml`(现为 `trial: true`),须同时输出 `GUILD_SMOKE_OK`、`GUILD_SMOKE_ACTIVITIES_OK`;
  S10 假设三人自动战斗能打赢 Dungeon[1],没有运行证据,输了会在 S10 失败。
- **B5d**:`07-rollback-fail-closed.md` §7.10.3(D / L / R 系列与手工回档演练)。
- **客户端**:还欠 EditMode 的 `GuildWindowTests`(54 条)与 `GuildUiVerification.CaptureAll`(26 张图,目视 `05-activities`、`12-trial-picker`、`13-trial-invite`),要 Unity 编辑器;
  `GuildClientTests` 的编辑器外跑法(真实 `nunit.framework.dll` + Unity 自带 Mono + 一个反射调度的小执行器)见客户端提交 `f5370798` 的说明。
- 失败时先看文件归属:go/guild 上叠着 B2s / B3b / B5b / 死锁修复 / B6a / B6b 多个批次。

### 13.4 已知边界与欠账(都不是待修缺陷,动之前先看这里)

- **历练结果消费是单协程**:一条结果持续失败(合服闸门、发号器不可用)时,本副本名下**全部分区**都停,不只所在分区;单副本时就是全服。
  不丢奖:有登记行的对局由巡检器在 420 秒后从结果键兜底。没做按分区隔离(理由与人工出口见 `06-activities.md` §6.35a)。
- **人工补发 / 重放工具没做**;§6.35a 的两种手工跳过(写终态行、位点前移)都没演练过。
- `guild_trial_battle` v1 没有清理;解散帮会只删进行中的对局行,历史行保留。
- 结果滞留约 7 天以上会被判成毒消息(结算要写"开战日"的计数行,过旧的周期键不再写)。
- B5d:调大 `AssetOp.TerminalRetentionDays` 之后的(新值 − 旧值)天内不要清空 guild 的全局 Redis(清理水位在那里,`07` §7.9.3 第 8 条);
  调大 data_service 的 `GuildCheckBudgetSeconds` 时,三个 `Rollback*` 的 `MethodTimeouts` 每秒要加 2 秒(复查预算跟着检查预算走)。
- `Tip.xlsx` 里 25012 / 26013 的文案还是"金币不足",货币改名(银两 / 灵石)没有同步到这两行。
- TiDB 下的无死锁结论只有静态推演;MySQL 上的集成用例全绿也不能当 TiDB 的证据。
