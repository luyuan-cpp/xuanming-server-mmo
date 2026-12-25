# 《群仙问道赛》全服赛季战队锦标赛设计方案（V1）

> 日期：2026-11-24  
> 状态：**设计定稿并启动全链路实现（C++/Go 服务端、独立 Java 服务端、Unity 客户端非 UI 联网与状态模型；UI 交接详见 [season-team-tournament-v1-ui-handoff.md](ui-handoff/season-team-tournament-v1-ui-handoff.md)）**  
> 上位红线：[项目设定](project-vision.md) · 经济总纲：[equipment-economy-charter.md](equipment-economy-charter.md) · 核心循环与赛季统一口径：[season-pvp-pve-economy-unified-v1.md](season-pvp-pve-economy-unified-v1.md) · L2 全服观战：[battle-spectate-tiered-fanout.md](../design/battle-spectate-tiered-fanout.md)

---

## 一、需求分析

### 1.1 产品定位与填补的空白
对照当前已定稿的三大战斗玩法：
- **首领试炼（PVE）**：解决单人/小队策略解题与装备起步；
- **人宠会武（`PVP_TEAM`）**：解决日常随时可打的个人 Elo 上分；
- **帮会玩法 V2**：解决本区全天无匹配干架、灵脉地盘争夺与江湖恩怨。

当前体系唯独缺少一个**「全服跨区 + 熟人固定战队 + 每赛季一次高光争冠 + 全服围观」**的终极舞台。本系统引入每赛季一届的**《群仙问道赛》全服玩家战队锦标赛**，达成四个核心目标：
1. **给真实养成一个全服最高展示舞台**：沿用正式会武与帮战 V2 统一口径，选手携本人真实装备（词条、法宝、+10/+11）、自由技能与宝宝出战。
2. **以熟人固定小队稳住跨季留存**：全服跨区自由组队报名，首发 **3 人出战 + 最多 1 名替补**（底层规则表支持 1–5 人出战，人口壮大后改表即扩 5V5），大幅降低 5 人缺 1 整队弃权的挫败感。
3. **不肝、不逼打卡、低人口冷启动绝不流产**：
   - 8 周赛季中，前 6 周自由报名与组队磨合；
   - 第 7 周为 **7 天宽时间窗海选积分赛**（任意时间打满至多 6 场即可，不卡点上班）；
   - 第 8 周仅集中 1 个周末打**全服单败淘汰赛与总决赛**，并自动接入既有 **L2 全服赛事观战广播** 与战报回放；
   - 按实际有效报名队数动态收缩淘汰赛规模（16 强 / 8 强 / 4 强 / 2 强直接决赛；不足 2 队直接结算参赛保底不流产）。
4. **保底实用 + 头部排面的健康奖励盘**：严守 [project-vision.md](project-vision.md) 六条红线，绝不发独占战力装备或可交易材料刷子口子；普通队完赛即领绑定重铸砂、悟道残页、灵兽口粮与银两，前 16 / 8 / 4 / 冠亚季获得全服专属称号、徽章与历届冠军殿堂永久留名；未入围全服玩家可免费助威（零付费、零押注）拿观赛纪念小礼。

### 1.2 上位红线准入四问自检（[project-vision.md](project-vision.md)）
1. **普通零氪玩家**：不花钱、每天只玩 10–30 分钟、不卡死每晚打卡，能否凑 2 个熟人报个名打满 2 场就稳拿保底重铸砂/悟道残页/银两？**通过**（海选 7 天宽窗随时开打，完赛 2 场不分胜负即达保底，且单场对局照常计入既有 660/周 150 装备材料池）。
2. **个人开发者收入**：有没有把付费流向送给工作室？**通过**（全赛奖励均为绑定自用耗材与荣耀称号/徽章，不产生可交易货源，反过来刺激玩家为赛季赛打磨装备词条、买永久外观与轻享卡配装槽）。
3. **物价与长期循环**：有没有无限产出可交易材料或通胀口子？**通过**（每账号角色每赛季严格只可归属 1 支战队、每档赛季奖主键去重终身发一次，全部绑定自用，绝不冲击银两集市与聚宝斋）。
4. **防骗与资产安全**：是否存在站外交易诱导或押注博彩风险？**通过**（无付费报名费、无竞猜押注池；免费助威每人每季 1 票零扣除，仅作活跃互动）。

---

## 二、设计分析

### 2.1 赛季四阶段状态机与时间布局
与 8 周赛季（56 天，配表 `TournamentRule` 全部可调）严格对齐，单赛季严格按以下 4 阶段单调推进（支持可恢复断点续跑与维护停服顺延）：

| 阶段枚举 (`TournamentStage`) | 默认天数 | 允许操作 | 阶段流转动作 |
|---|---:|---|---|
| `TOURNAMENT_STAGE_REGISTRATION (1)` | 42 天 | 建队、改阵容、发/受邀、退队/踢人、确认锁定报名、全服查列表 | 到达 `qualifier_start_ms` 时，将所有人数 `>= battle_team_size` 的已锁定/已满编战队置入海选池，未达人数门槛的草稿队标记 `EXPIRED` |
| `TOURNAMENT_STAGE_QUALIFIER (2)` | 7 天 | 已入池战队队长选 `battle_team_size` 名成员随时发起海选对局（每队最多 `qualifier_max_matches = 6` 场）；全服查积分榜与观战 | 到达 `knockout_start_ms` 时冻结海选排名，按实际合格队数确定淘汰赛规模 $K \in \{0, 2, 4, 8, 16\}$ 并生成确定性单败对阵树（非 2 的幂高位种子轮空 `BYE` 自动晋级） |
| `TOURNAMENT_STAGE_KNOCKOUT (3)` | 2 天 | 晋级队按当前轮次备战签到、双方就绪立即建房开战（自动标 `featured` L2 全服观战 + 录回放）；全服玩家免费助威（开赛前/指定窗口内限 1 票） | 每轮结束或到达单轮截止时刻推进下一轮（超时未到齐判弃权，双方未到齐按海选种子高者晋级）；总决赛决出胜负或到达 `settle_start_ms` 自动进入结算 |
| `TOURNAMENT_STAGE_SETTLED (4)` | 5 天展示 | 展示冠亚季/四强/八强/十六强与冠军殿堂、全服查历届记录、查询并领取赛季奖励（邮件自动投递 + 荣耀权益入账） | 到达 `end_ms` 自动开启下一赛季 `season_id + 1`（`REGISTRATION`），往届战队/赛程/荣誉永久可查 |

### 2.2 战队名册、报名锁定与海选/淘汰规则
1. **战队名册约束**：
   - 队名：长度 `2..12` Unicode 字符，去首尾空格、禁止控制字符；服务端强制接入既有 `content_guard` 审核（本地词库 + 平台审核）；归一化键 `name_norm`（小写去空白）在同一赛季内唯一。
   - **一人一季一队硬约束**：`match_tournament_member` 以 `(season_id, player_id)` 为主键，从数据库层彻底封死一人同时占两队或换队双领奖励。
   - 角色角色划分：`CAPTAIN (1)` 队长、`STARTER (2)` 首发、`SUBSTITUTE (3)` 替补。首发人数最多为 `battle_team_size`（默认 3），全队上限 `roster_max_size`（默认 4）。
   - 报名锁定：人数达到 `battle_team_size` 且首发已选齐后，队长调用 `RegisterTournamentSquad` 锁定战队（状态 `DRAFT -> REGISTERED`）。锁定后不可踢人/退队/改名，保证赛程名册稳定；锁定前可自由变更或解散。
   - 邀请（2026-12-22 补）：被邀请的人必须是还在的角色；一个人同时至多有 20 张待应答的战队邀请，满了队长会看到「对方待处理的邀请过多」。有人注销角色时怎么处理，见 9.12。
2. **海选宽窗积分赛**：
   - 胜 +3 分、平 +1 分、负 +0 分（参数全部来自 `TournamentRule`）。
   - 每队最多打 `qualifier_max_matches`（默认 6）场；为防止同一对战队刷分，同一对无序战队 `(min(squadA, squadB), max(squadA, squadB))` 在海选阶段至多交手 **1 场**（若全服活跃战队数 `<= 4` 允许放宽至最多 2 场以保证低人口可完赛）。
   - 排位确定性比较序：`qualifier_points DESC -> qualifier_wins DESC -> qualifier_draws DESC -> registered_ms ASC -> squad_id ASC`。
   - **成局方式（复用既有 `go/match` 权威管线）**：
     - 队长调用 `StartTournamentMatch` 携带本场出战阵容 `lineup_player_ids`（须全部为本队成员、去重、数量等于 `battle_team_size`、且均在线空闲）；
     - 海选期：提交战队待战单，服务端撮合另一支满足条件且同季未超交手上限的已就绪战队（或由后台撮合循环按等待/积分差配对），原子写入 `match_tournament_match`（`phase = QUALIFIER`）并调既有 `reserveGlobalDirect` + `gather` 管线开房；
     - 淘汰期：队长针对本队当前活跃淘汰赛 `match_id` 提交出战阵容确认就绪，当对阵双方均就绪时立即原子建房开打，并同步将 `battle_id` 写入 `spectate:featured:active`（触发全服 L2 观战推荐）。
3. **淘汰赛对阵树与低人口动态降档**：
   - 按海选有效战队数 $M$ 确定淘汰席位 $K$（2026-12-11 补：「有效」指海选打满 `participation_min_matches` 场的达标队，没打满的出局、不排种子、不定名次，见 9.6）：
     - $M < 2$：跳过淘汰赛直接进入 `SETTLED`（有 1 支达标队仍发参与保底，绝不报错卡死）；
     - $M = 2$：$K = 2$（1 轮，直接总决赛）；
     - $3 \le M \le 4$：$K = 4$（2 轮，半决赛 + 决赛）；
     - $5 \le M \le 8$：$K = 8$（3 轮，八强 + 半决赛 + 决赛）；
     - $M \ge 9$：$K = 16$（4 轮，十六强 → 总决赛；超过 `knockout_max_teams` 时取不超过它的最大 2 的幂）。
     - （2026-12-11 订正：原文写「$2 \le M < 4$ 取 2 强、$4 \le M < 8$ 取 4 强、$8 \le M < 16$ 取 8 强」。实现 `KnockoutBracketSize` 与单测 `TestKnockoutBracketSizeAndSeeding` 一直是取不小于 $M$ 的最小 2 的幂、空席由高位种子轮空，以实现为准。）
   - 标准种子对位（例如 8 强为 `1v8, 4v5, 2v7, 3v6`），若实际入围数不足 $K$，空槽记为 `squad_b_id = 0` 并直接置 `BYE` 自动晋级下一轮。
   - **单局平局与回合上限裁决**：
     - 沿用竞技模板 `Dungeon.id = 5`（720 秒 / 120 逻辑回合）；
     - 海选期平局双方各得 `qualifier_draw_points = 1` 分；
     - 淘汰赛若打满回合判平，按**淘汰赛决胜规则**确定晋级方：优先比较终局存活单位数（人物+宝宝），若仍平比较剩余气血百分比和（2026-12-22 补：代码原先比的是气血点数，气血上限高的一队占便宜；现在战斗结算带上每个人物与宝宝的气血上限，按各自剩下几成相加，见 9.12），若完全相同取海选种子顺位高者晋级，确保对阵树 100% 收敛无死循环。
4. **奖励结算与幂等投递**：
   - 进入 `SETTLED` 时，在事务内为每名符合条件的参赛队员计算其唯一最高名次档（`1 冠军 / 2 亚军 / 3 四强 / 4 八强 / 5 十六强 / 6 参赛保底`）以及免费助威命中档（`7 助威命中`），生成 `match_tournament_reward` 行（主键 `(season_id, player_id, tier_kind)`，永不重复）；
   - 道具与银两只经既有 `MailAdmin.SendPersonalMail`（`sender_kind = 6`, `caller = "match"`, `request_id = reward_id`）投递到玩家邮箱，由玩家在锦标赛界面调 `ClaimTournamentReward` 触发，同时确认发放状态并点亮荣誉称号与徽章。邮件请求只由奖励行决定（结算时冻结标题正文、不带 `expire_ms`），确认邮件已建才落已领取；发件没装配时带附件的奖励保持可领取，纯荣誉奖励照常领取（2026-11-26 改正：原文写「异步可靠投递」，代码里没有后台投递，原实现发件没装配时还会把奖励直接标成已领取、附件不发。定案与原因见第七节）；
   - 单局战斗本身在 `scene`（C++/Java）的 `EvaluateBattle` 中纳入 `MATCH_MODE_SEASON_TOURNAMENT = 11` 分支，遵循与 `PVP_TEAM` 相同的 660 / 周 150 装备材料与防挂机门槛，不让玩家为了打锦标赛亏损日常养成进度。

### 2.3 配置表、协议与存储架构（零新进程、逻辑库自治）
全部归属 `go/match`（逻辑库 `mmorpg_match`）与 Java `game-match`，严格遵守 `AGENTS.md §4 / §7 / §12`：

1. **新增 2 张权威配置表 + 扩充 1 行 `PlayMode`**：
   - `data/schema/tournamentrule_table.proto` + `data/TournamentRule.xlsx`（id = 1）；
   - `data/schema/tournamentreward_table.proto` + `data/TournamentReward.xlsx`（id = 1..7，主键 `id`、含 `tier_kind`、`min_rank`、`max_rank`、`gold_amount`、`item_ids`、`item_counts`、`title_code`、`badge_code`、`mail_title`、`mail_body`）；
   - `data/PlayMode.xlsx`：追加 `id = 401`, `match_mode = 11 (MATCH_MODE_SEASON_TOURNAMENT)`, `battle_config_id = 5`, `enabled = 1`, `team_size_max = 5`, `allowed_team_sizes = [3]`。
2. **协议契约（只追加，不破兼容）**：
   - `proto/match/match_service.proto`：
     - `MatchMode` 新增 `MATCH_MODE_SEASON_TOURNAMENT = 11`（预留 9/10 给帮战 V2，避免未来撞号）；
     - `MatchService` 末尾新增 11 个客户端 RPC：`GetTournamentOverview`、`CreateTournamentSquad`、`InviteTournamentMember`、`RespondTournamentInvite`、`LeaveTournamentSquad`、`UpdateTournamentLineup`、`RegisterTournamentSquad`、`ListTournamentStandings`、`StartTournamentMatch`、`CheerTournamentSquad`、`ClaimTournamentReward`。
   - `proto/match/match_authority.proto`：新增 7 张权威 SQL 表（`match_tournament_season`、`match_tournament_squad`、`match_tournament_member`、`match_tournament_invite`、`match_tournament_match`、`match_tournament_cheer`、`match_tournament_reward`）并登记到 `authority.Tables()` 及 Java `MatchFeatureTables`。
   - `data/tip/Tip.xlsx`：在 `//match_error` 段末尾追加 15 个语义化错误码（全仓单轴发号，严禁手写数字）。
3. **跨服务最小增量接线**：
   - `go/match`：新增 `internal/tournament`（纯规则/目录/对阵树/排序/校验，策略模式隔离海选与淘汰决胜）、`internal/authority/tournament*.go`（SQL 事务权威层）、`internal/logic/tournamentlogic.go`（11 个 RPC 处理器 + 后台赛程推进/海选撮合；领奖邮件在玩家领取时发，没有后台发奖 worker，2026-11-26 按代码改正）；更新 `spectate_visibility.go`（`PUBLIC`）、`battle_replay_policy.go`（`true`）、`catalog.go`、`gather.go`（按成局冻结双边分队）、`rating.go`（终局结果分流到锦标赛结算）；
   - `go/mail`：`SenderKind("match") = 6`，允许 `match` 服务带签名调用 `MailAdmin.SendPersonalMail` 投递赛季奖励邮件（2026-11-26 才真正接上：`go/mail/etc/mail.yaml` 的 `Producers` 加 `match`，K8s 与本机给 mail、match 注入同一把 `MAIL_PRODUCER_SECRET_MATCH`，K8s 的 match 配置补 `MailRpc`；此前全仓没有这把密钥的注入，见第七节）；
   - `cpp/libs/services/scene/player/system/player_equipment_material_reward.cpp`：`EvaluateBattle` 增加 `case match::MATCH_MODE_SEASON_TOURNAMENT:`（1 行，零新线程、零裸指针）；
   - `xuanming-server-mmo`（Java 独立服）：在 `game-match` 新增 `com.game.match.tournament.*`（`TournamentTables`、`TournamentRules`、`TournamentStore`、`TournamentService`、`TournamentHandlers`）并接入 `MatchMethods`、`MatchModes`、`SpectateVisibilityPolicy`、`MatchFeatureTables`、`MatchFeatureConfiguration`；在 `game-scene` 接入 `MATCH_MODE_SEASON_TOURNAMENT` 材料平权；同步更新 `PARITY.md`；
   - `mmorpg-client`（Unity 客户端非 UI）：新增 `Assets/Scripts/Game/Tournament/TournamentModels.cs` 与 `TournamentClient.cs`（纯 C#、零 `UnityEngine` 依赖、WebGL2/IL2CPP 兼容、连接与会话代次守护、`RpcGuard` 限流防连点）及 EditMode 单元测试 `TournamentClientTests.cs`。

---

## 三、思想分析

1. **为什么寄宿在 `go/match` 而不是另起一个 `go/tournament` 新服务？**  
   遵循 KISS 与逻辑库自治原则：锦标赛强依赖全服部署、成局原件、直接建房 `gather`、L2 观战推荐、战报回放与对局终局消费流。放在 `go/match` 作为高内聚子模块，既完全复用已有发号器、角色护栏、熔断与 TiDB 事务域，又避免跨服务分布式事务和额外的运维成本。
2. **为什么采用「7 天宽窗海选 + 1 周末淘汰决赛 + 动态降档」？**  
   老 MMO 的四周固定点联赛在低人口期必死（凑不齐 16 支 5 人队即流产，上班族被迫打卡弃坑）。宽窗海选彻底消除时间焦虑，动态降档（16→8→4→2）保证哪怕开服首季只有 4 支队也能打出一场全服观战的精彩总决赛。
3. **为什么采用策略化规则核（`internal/tournament` / `TournamentRules`）与数据库主键防重？**  
   把对阵树生成、种子对位、海选排名比较、淘汰平局决胜、名次奖励映射全部收敛为无状态纯函数，既便于 C++/Go 与 Java 双服逐条对齐单测，又保证重启重算完全确定；同时用 `(season_id, player_id)` 复合主键在存储层锁死“一人一队、一人一票、一档一奖”，把并发刷漏洞扼杀在数据库约束层。

---

## 四、漏洞分析与权威防线

| 潜在漏洞 / 攻击面 | 风险后果 | 权威硬防线 |
|---|---|---|
| **一人多队 / 借号换队重复领奖** | 玩家在甲队拿完场次再跳槽到冠军乙队，同时领两份赛季奖 | `match_tournament_member` 主键 `(season_id, player_id)` 物理强制一人一季一队；战队锁定报名后禁止退队/踢人；`match_tournament_reward` 主键 `(season_id, player_id, tier_kind)` 杜绝重领 |
| **海选刷分 / 小号互喂保送冠军** | 拿小号建 3 支假队连续匹配自家主队 6 场刷满分 | 海选同对无序战队最多交手 1 场（全服 `<=4` 队放宽至 2 场）；淘汰赛单败真刀真枪且全服公开 L2 观战 + 强制录回放可供复盘举报；单局材料沿用防挂机 3 回合/2 手操门槛 |
| **淘汰赛对手故意不到场卡死整棵对阵树** | 一方弃权或掉线导致半决赛永远打不完，全服无法决出冠军 | 每轮淘汰赛冻结绝对截止时刻 `deadline_ms`；到期仅一方就绪判其弃权胜，双方皆未就绪按海选种子高者自动晋级；对局 `VOID` 允许在窗口内重开，窗口结束自动裁决推进 |
| **淘汰赛打满 120 回合判平导致无法晋级** | 双方龟缩奶盾打平，不知道谁进下一轮 | 淘汰赛平局采用确定性四级决胜（存活单位数 → 剩余血量比例和 → 海选种子顺位 → 队 ID 兜底），100% 产生唯一晋级方 |
| **队长在海选/淘汰赛中途非法夹带非本队成员或重复 ID 开战** | 雇外部满装大佬顶号上场或传重复 `player_id` 绕过人数校验 | `StartTournamentMatch` 在事务内查 `match_tournament_member` 核对全员归属本队、去重、数量精确等于 `battle_team_size`，并逐人校验在线、场景位置与无战斗占用 |
| **战队名涉黄涉政或冒充官方名** | 违反国内版号与小程序内容安全红线 | `CreateTournamentSquad` 统一强制校验字符集与长度，并在事务外先过 `content_guard` 审核；归一化名 `name_norm` 在 `(season_id, name_norm)` 建唯一约束防同名冒充 |
| **并发点击领奖 / 邮件重试导致双发重铸砂与银两** | 弱网连点 `ClaimTournamentReward` 或发件箱崩溃重启双发道具 | 奖励行写入 `delivery_state` 状态机 + 唯一 `reward_id`；`MailAdmin.SendPersonalMail` 按 `(sender_kind=6, request_id=reward_id)` 幂等去重，重放返回同一 `mail_id` 绝不重发。前提是重放的请求逐字节相同：标题正文在结算时冻结进奖励行、请求不带 `expire_ms`（2026-11-26 补，原实现每次取当前时刻与当前配表，超时后重领必撞请求冲突，见第七节） |
| **发件没装配 / 邮件结果不明时吞掉附件** | 发件密钥没注入时领取把奖励标成已领取、附件没发；邮件超时被当成失败或成功都会错 | 带附件的奖励只有拿到 `mail_id` 才落已领取，其余一律保持可领取、玩家重领即补；非 dev/test 档开着锦标赛而发件没装配，match 启动即拒（第七节） |
| **双服（Go vs Java）契约或裁决漂移** | 同一对阵树种子对位、海选排序或平局决胜两版不一致 | 共享同一套 proto、Tip 错误码、配置表（经 `ContractSync.java` 校验），纯规则核在 Go 与 Java 均配备同口径边界单测（2/3/4/5/8/16 队对阵树、平局决胜、防重名/防多队/幂等领奖） |
| **客户端切号/断线异步回调串数据与连点风暴** | 旧账号回调覆盖新号战队视图、狂点报名打爆网关 | `TournamentClient` 全回调受 `(connectionIdentity, playerId, generation)` 保护，全部 RPC 接入 `RpcGuard` 限流与在途去重，纯 C# 零线程池满足 WebGL2 与 IL2CPP |

---

## 五、步骤分析

1. **阶段 1 · 文档与 UI 交接单落盘**：完成本文与 [season-team-tournament-v1-ui-handoff.md](ui-handoff/season-team-tournament-v1-ui-handoff.md)，刷新 `docs/README.md`。
2. **阶段 2 · 配表、Tip 与 Proto 源契约**：
   - 新增 `TournamentRule`、`TournamentReward` 表 schema 与 `.xlsx`，更新 `PlayMode.xlsx` 与 `Tip.xlsx`；
   - 扩展 `proto/match/match_service.proto` 与 `proto/match/match_authority.proto`；
   - 运行导表、`gen_schema_index.py`、`proto-gen-run` 与客户端同步脚本。
3. **阶段 3 · C++/Go 权威服务端实现**：
   - `go/match` 实现 `internal/tournament`、`internal/authority/tournament*.go`、`internal/logic/tournamentlogic.go`、`matchserviceserver.go` 接线、`spectate_visibility` / `battle_replay_policy` / `catalog` / `gather` / `rating` 联动与完整单测；
   - `go/mail` 增加 `match` 发件身份（`sender_kind = 6`）；
   - C++ `player_equipment_material_reward.cpp` 增加 `MATCH_MODE_SEASON_TOURNAMENT` 分支与单测。
4. **阶段 4 · 独立 Java 服务端对齐**：
   - 运行 `ContractSync.java` 同步最新客户端契约与配表；
   - 在 `game-match`、`game-scene`、`game-mail` 实现完整等价逻辑与单元测试；
   - 更新 `PARITY.md`。
5. **阶段 5 · Unity 客户端非 UI 联网与模型实现**：
   - 新增 `TournamentModels.cs`、`TournamentClient.cs`（含 `.meta`）及 EditMode 单元测试 `TournamentClientTests.cs`；
   - 在 `GameClient` / `GameplaySession` 接入挂载点供 UI 层（Gemini 制作）零改造消费。
6. **阶段 6 · 全仓门禁、编译与自动化测试验收**：
   - C++ 裸指针预检 + 线程源检查 + 串行 MSBuild `/m:1` + 单测；
   - Go `go test` 覆盖 `match`（含新增锦标赛全状态机与并发/幂等单测）与 `mail`；
   - Java `mvnw clean install` 与定向全套单测；
   - Unity `tools/client_compile_check.ps1` 与纯逻辑单测自检；
   - 追加 `docs/PROGRESS.md` 记录实跑证据。

---

## 六、执行步骤与验收标准

| 验收项 | 通过标准 |
|---|---|
| **配表与协议同步** | `TournamentRule` / `TournamentReward` / `PlayMode` / `Tip` 导表 0 错误；`gen_schema_index.py --check` 退出 0；C++/Go/Java/Unity 契约生成与 `ContractSync --check` 全通过 |
| **战队全生命周期** | 建队（含重名拦截与字符校验）→ 跨区邀请 → 接受入队 → 调整首发/替补 → 锁定报名；一人加两队被拒；锁定后退队/踢人被拒 |
| **海选宽窗与防互刷** | 两支已报名队各自选 3 人阵容开战 → 终局胜者 +3 分、负者 +0 分、平局 +1 分；满 6 场拒绝再排；大池中同两队重复交手被拦截 |
| **动态降档淘汰赛对阵树** | 覆盖 1 队（直接保底结算）、2 队（直接决赛）、3 队（1 轮空 + 决赛）、5 队（8 强含 3 轮空）、8 队、16 队完整生成、胜者晋级、平局确定性决胜、超时弃权推进直至决出总冠军 |
| **L2 全服观战与回放** | `MATCH_MODE_SEASON_TOURNAMENT` 在两版服务端均冻结 `SPECTATE_VISIBILITY_PUBLIC` 且 `record_replay = true`，淘汰赛自动写入 `featured` 索引 |
| **奖励与助威幂等** | 封榜生成唯一最高名次档 + 免费助威命中档；重复调用 `ClaimTournamentReward` 或重投发件箱绝不双发；660/周 150 装备材料池按 PVP 平权口径入账 |
| **客户端非 UI 与编译体检** | `TournamentClient` 通过切号隔离、状态刷新、建队/邀人/报名/排行榜/开战/助威/领奖全套单测；`tools/client_compile_check.ps1` 0 错误 |

---

## 七、领奖与邮件投递的数据一致性定案（2026-11-26，数据覆写审计 r2 第 4 轮）

> 状态：已落码，**未编译、未运行**（验证交 Gemini，命令见 7.6）。审计编号 r2-tn#1、r2-tn#2、r2-jh#2，原文见 [r2 审计文档](../design/data-overwrite-rollback-audit-r2-20261019.md) §3.12 与 [第 4 轮交接](../handoff/data-overwrite-audit-r2-round4-handoff-20261126.md) §3「批 W」。生死状退费的 scene 侧兜底（待退银两走 SQL 终局复核、入账成功再清标记、不覆盖旧标记）由 scene 那一批实现并写在 [生死状一期实施计划](battle-jianghu-grudge-duel-phase1-implementation-plan.md) 末节「普通战书银两预扣与退还的数据一致性定案」；本节只写 match 与 mail 这一侧。

### 7.1 定案后的领奖流程

1. **结算**（`AdvanceTournamentSeason` → `settleTournamentSeason`，进 `SETTLED` 的那一笔事务）：每条奖励行写入附件原件（确定性序列化的 `MailAttachments`）和邮件标题、正文。文案由 `tournament.RewardMailText` 生成，写进 `match_tournament_reward` 新增的 `mail_title` / `mail_body` 两列（`MatchTournamentRewardRecord` 字段 16、17，迁移器按 proto 自动 `ADD COLUMN`）。写进去的是指向 `TournamentReward` 配表那一格的本地化令牌（`@@i18n:tbl:TournamentReward:<档位>:mail_title` / `mail_body`），客户端打开邮件时按当时的语种显示。配表里任一档的标题或正文为空，锦标赛目录构建（`tournament.Build`）直接拒绝，服务起不来。（2026-12-13 修订：原来写入的是配表的中文原文，表里空着就用中文缺省文案，并按 mail 的长度口径校验；改成令牌以后，英文客户端不再收到中文信，长度校验也不再需要。见 [本地化设计](../design/localization-ui-text-system.md) §8.1。）
2. **玩家点领取**（`ClaimTournamentReward` → `claimTournamentRewards`），逐条处理可领取的行：
   - 没有附件的纯荣誉奖励：直接落已领取，`mail_id = 0`，不依赖邮件。
   - 有附件、发件没装配（没配 `MailRpc` 或没有发件密钥）：回 `kMatchInternal`，行不动。
   - 有附件、发件已装配：只由奖励行构造请求（`tournamentRewardMailRequest`：`sender_kind = 6`、`request_id = reward_id`、收件人取行里的 `player_id`、标题正文取行里冻结的值、附件取行里的原件、`expire_ms` 不填），签名后调 `MailAdmin.SendPersonalMail`。**拿到 `mail_id` 才落已领取**（`MarkTournamentRewardClaimed`，行锁加状态比较，重复落是空操作）；超时、断连、被拒、请求冲突一律不落。
   - 一条失败不挡其余：成功的照常落已领取，响应同时带回已领取的部分和第一条失败的提示。
3. **mail 判重**（`go/mail/internal/data/repo.go` 的 `Repo.Send`）：先按 `(sender_kind, request_id)` 查旧邮件、比请求摘要（`serviceauth.Digest`，清掉签名段后的确定性序列化）。摘要相同回原 `mail_id`（`Duplicated`），不同回请求冲突。这一步先于一切依赖当前时间的校验（有效期、满箱），`expire_ms` 为 0 时有效期在首次落库时按 `MaxPersonalMailTtlDays`（30 天）算。所以「邮件已建、已领取没落定」之后重领，拿回的是第一次建的那封。
4. **部署接线**：mail 的 `Producers` 认 `match`；match 带 `MailRpc` 与发件密钥 `MAIL_PRODUCER_SECRET_MATCH`；dev / test 以外的档位开着锦标赛而发件没装配，match 启动即拒（`svc.requireTournamentMail`）。

### 7.2 r2-tn#1：发件没装配时把奖励标成已领取、附件不发（high）

- **问题与触发时序**：
  1. 赛季结算写下奖励行，状态可领取，附件如冠军档的 12 万绑定银两加四种道具。
  2. 缺省部署下发件根本没接：全仓只有 go/match 自己读 `MAIL_PRODUCER_SECRET_MATCH`，`tools/scripts` 与 `deploy` 没有任何注入；`go/mail/etc/mail.yaml` 的 `Producers` 只有 admin / rank / guild / battle；K8s 渲染的 match 配置也没有 `MailRpc`。match 里 `MailAdmin` 为空或 `MailSecret` 为空。
  3. 玩家点领取，旧代码跳过发件，`mail_id = 0`，照常调 `MarkTournamentRewardClaimed` 置已领取。
  4. 行已是终态，`ClaimableTournamentRewards` 只读可领取的行，之后接好线也查不到它，附件永久丢失。每个领奖玩家都中招。
- **方案**：
  1. 领取 fail-closed：有附件而发件没装配，回可重试的内部错误，行保持可领取；纯荣誉奖励照常直接落已领取。
  2. 接线照 battle 的 `MAIL_PRODUCER_SECRET_BATTLE` 做：`go/mail/etc/mail.yaml` 加 `match: MAIL_PRODUCER_SECRET_MATCH`；`deploy/k8s/manifests/go-svc/mail.yaml` 注入同名变量；`k8s_deploy.ps1` 的 `Add-MatchAuthoritySecretEnv` 给 match 注入同名变量，match 的 ConfigMap 补 `MailRpc`（直连 `mail.<infra>:50900`）与 `MailSecretEnv`（只写变量名）；mail 的 gRPC 准入名单（`-NetworkPolicies on`）加 match；本机 `go_services.ps1` 经 `lib/producer_dev_secret.ps1` 给 mail 与 match 同一把开发密钥。mail 的发件计数多一个 `sender="match"` 取值。
  3. 非 dev / test 档开着锦标赛而发件没装配（含密钥不足 32 字节），match 启动即拒。
- **为什么这样选**：附件只有邮件这一条交付路径，「已领取」必须意味着「附件已经交给 mail」。行保持可领取，接好线之后玩家再点一次就补上，不需要对账或补发工具。启动即拒把配置错误暴露在发布时，而不是等玩家领奖才发现；dev / test 放行，因为本机与 docker 调试栈常常不起 mail，而领奖本身照样 fail-closed。纯荣誉奖励不依赖邮件，直接落已领取，称号徽章不被发件故障挡住。
- **被否决的做法**：
  - 发件没装配时照常落已领取（原实现，注释写「未配置时仍幂等落账已领取状态供本地/测试与荣誉展示」，已改掉）：附件被吞，行已终态，事后无从补发。为本机测试方便，生产上吞掉玩家资产。
  - 部署自动生成 `mail-producer-match`，像 `mail-producer-battle` 那样进托管键表 `$script:ManagedDomainServiceSecrets`：托管键表的定义是「zone 工作负载以 `optional: false` 引用的键」，契约测试按清单反查。只在 infra 用的键（`mail-producer-rank`、`mail-producer-guild`、`rank-producer-match`、`match-internal-guild` 等）一律由运维预置，mail 与 match 都在 infra，照 rank → mail 的先例预置。进托管表还会在部署 zone 的 Go 服务时把这把 infra 专用键复制进每个 zone namespace，违背最小权限。
  - 只靠启动校验、领取时不 fail-closed：dev / test 档、运行期热更打开锦标赛这两种情形仍会吞。
  - 发件没装配时改走别的交付通道（例如让 scene 在线入账）：多一条交付路径，幂等与对账要再做一遍，没有必要。
- **代价与边界**：
  - 运维要在 infra namespace 的 `domain-service-secrets` 预置 `mail-producer-match`（开服手册 §1「运维仍要预置的键」）。缺了 mail 与 match 都停在 `CreateContainerConfigError`，比静默吞奖励好。
  - 已经按旧模板抄过 match 的 `runtimeConfigSecret` 的环境，要按新的 `-DryRun` 模板重抄（多了 `MailRpc` 与 `MailSecretEnv`），否则 pro 档拒启。项目未上线，首次上线整批起步。
  - 没装配期间领奖一直回 `kMatchInternal`（fault 码，计入故障告警），这是有意的。
  - 启动校验只看启动那一刻的锦标赛开关；运行期热更打开锦标赛而发件没装配，只靠领取时 fail-closed 兜底。

### 7.3 r2-tn#2：领奖邮件请求不确定，超时一次就永久卡死（medium）

- **问题与触发时序**：
  1. 玩家领取，旧代码的请求里 `expire_ms` = 当前毫秒 + 30 天，标题正文取领取时刻的配表。
  2. mail 建信成功并提交，但 match 这边应答超时或断连；或者应答拿到了，`MarkTournamentRewardClaimed` 却失败（TiDB 抖动、进程在两步之间重启）。行仍是可领取。
  3. 玩家重领：时间已经前进，`expire_ms` 不同，请求摘要必然不同。mail 按 `(6, reward_id)` 找到旧邮件，摘要不符，回请求冲突；match 当失败返回，而且旧代码在循环里直接返回，排在后面的奖励也领不到。
  4. 之后每次重领都撞同一条冲突。邮件其实已经在玩家邮箱里，锦标赛这边却永远显示可领取，还挡住同批其它奖励。策划改了标题正文，同样触发。
- **方案**：
  1. 请求只由奖励行构造：`expire_ms` 传 0；标题正文在结算时冻结进奖励行（新增两列），领取时不读配表。
  2. 配表文案超出 mail 的校验口径时，目录构建拒绝，不让一份 mail 永远拒收的原件被冻结下来。
  3. 单条失败不中断循环，其余照常领取。
- **为什么这样选**：同一幂等键必须对应同一份请求原件，这是 mail 判重的契约；battle 溢出邮件也是「不带 `expire_ms`、按存档条目逐字段重建」。mail 判重先于时间校验，`expire_ms = 0` 让有效期由 mail 首次落库时决定，于是「超时之后重放」天然收敛到原 `mail_id`，不需要任何新协议。文案冻结进行而不是改成固定文案，保住了策划按档位写标题正文的能力；加列只牵动 proto 追加两列、三处结算 INSERT 与一处扫描，代价小，所以没走固定文案的退路。
- **被否决的做法**：
  - 遇到 mail 冲突就当作已发送：分不清是同一请求的重放（邮件已建，可以落已领取），还是别的请求占了这个号（这一份根本没发出去）。后一种会把没发出的奖励标成已领取，等于吞附件。
  - 每次领取取当前时刻与当前配表（原实现）：违反「同一幂等键 = 同一请求原件」，把一次超时变成永久卡死。
  - 改用固定文案、不读配表：能解决卡死，但丢掉按档位定制的文案；加列的代价不大，不值得退。
  - 给 mail 加「按 request_id 查结果」的接口，match 先查再发：多一个跨服务协议，判重已经能给出同样的答案。
- **代价与边界**：
  - 结算之后改配表文案，不影响已结算的行（有意）。要改只能改库或清档。
  - 判重记录随邮件一起被过期清理删除。`Sweep.Mode` 开了删除模式（缺省 `report_only`，不删）之后，若邮件已建而已领取一直没落定，玩家又 37 天（有效期 30 天加保留 7 天）以上没重领，再领会新建一封；玩家若已领过第一封的附件，就多得一份。缺省配置下不会发生；开删除模式之前，要先给「已建信、已领取没落定」的行加对账（与 [battle 溢出邮件](../design/battle-overflow-mail.md) 的残余同一类）。
  - 响应同时带错误提示与已领取的部分。客户端若只看错误提示，已领取的那几条要等下一次刷新才显示，服务端状态是对的。
  - 邮箱满时 mail 回满箱，领取照样回 `kMatchInternal`，没有把 mail 的满箱提示透传给玩家（本批没改）。

### 7.4 r2-jh#2（match 侧）：生死状普通战书退费两条通道叠加成双退（medium，发件接线后可达）

- **问题与触发时序**：
  1. 发起方队长最后一个备战，scene 扣 500 银两，在 `PlayerJianghuComp` 记待退标记（随存档原子落盘），回 `jianghu_silver_fee_charged`。
  2. 之后 gather 失败（battle 节点不可分配、配表指纹不一致、原件落库失败等），`fail()` 先调 `refundJianghuSilverOnce`：插 `match_jianghu_refund` 标记，再以 `request_id = duel_invite_id` 发退费邮件。
  3. 邮件已建，应答却超时或断连：代码删掉标记、返回 false；`fail()` 随后以 `skip=false` 取消备战，scene 按待退标记在线再退一次。邮件 500 加在线 500，双退。单测还把「超时当失败、允许 scene 在线退」写成了断言。
  4. 有 Create 原件的分支（`globalAbortPrepared`）固定 `skip=false`，`fail()` 已经发过邮件时同样双退。
  5. 当时 match 的发件密钥没接线，`refundJianghuSilverOnce` 一进来就返回 false，这条路走不到；本批给 match 接上发件之后就可达，所以必须同批处理。
- **方案**：退费只留 scene 一条通道。match 侧删掉 `refundJianghuSilverOnce`、没有调用方的 `maybeRefundJianghuSilverForFormation`、退费标记表 `match_jianghu_refund`（建表随 proto 消息与迁移清单一起删，三个读写方法从 `JianghuStore` 接口删掉；全仓 grep 过，没有别的读者）；`fail()` 不再发信；`globalAbortPrepared` 去掉 `skipSilverRefund` 参数；解冻（`cancelPrepared`）一律不置 `skip_jianghu_silver_refund`。这个 proto 字段本批不动，scene 侧怎么处理由 scene 那一批定。match 发信只剩群仙问道赛领奖一处，有 AST 守卫钉住。
- **为什么这样选**：扣费和待退标记都在 scene 的玩家存档里、随存档原子提交，scene 是唯一知道「扣没扣、退没退」的一方。只留一条通道，「退没退」就只有一个事实源，不需要跨服务协调。
- **被否决的做法**：
  - 保留邮件通道，结果不明时保留标记、按同一原件重投：mail 这边能做到不重发，但 scene 的在线退走的是另一条路径（取消备战 RPC），要让 scene 知道「邮件已经接管」，就得在两个服务之间协调。scene 已经有随存档原子提交的待退标记，单通道更简单。
  - 保留邮件通道，取消时一律 `skip=true`：scene 在线退被关掉，邮件结果不明或邮件被拒时就成了漏退。
  - 只把「出错就删标记」改成「结果不明保留标记」：`globalAbortPrepared` 固定 `skip=false` 的分支照样双退。
- **代价与边界**：
  - 离线玩家拿回银两要等 scene 那批的终局复核（标记在存档里不丢，复核或下次上线时退），不再有邮件即时到账。
  - `match_jianghu_refund` 从迁移清单删除，迁移器不删表；旧库里若还在，是没人读写的孤表（项目未上线，不做迁移）。
  - `skip_jianghu_silver_refund` 字段仍在协议里，match 不再置 true。

### 7.5 改动清单

- go/match：`internal/logic/tournamentlogic.go`（领取重写，抽出 `claimTournamentRewards` / `claimOneTournamentReward` / `tournamentRewardMailRequest`）、`internal/authority/tournament.go`（结算写冻结文案、读写两列）、`internal/tournament/catalog.go`（`RewardMailText`、文案长度校验）、`internal/svc/servicecontext.go`（`requireTournamentMail` 启动校验）、`internal/logic/jianghu_duel_logic.go` / `gather.go` / `global_match.go`（退费单通道）、`internal/authority/jianghu_duel.go` / `schema.go`（删退费标记表与读写）；`proto/match/match_authority.proto`（奖励行加字段 16、17，删 `MatchJianghuRefundRecord`）。
- go/mail：`etc/mail.yaml`（`Producers` 加 `match`）、`internal/metrics/metrics.go` 与 `internal/server/server.go`（`sender="match"` 计数取值）。
- 部署与本机：`deploy/k8s/manifests/go-svc/mail.yaml`、`tools/scripts/k8s_deploy.ps1`（match 注入发件密钥、ConfigMap 补 `MailRpc` / `MailSecretEnv`、mail 准入名单加 match）、`tools/scripts/lib/producer_dev_secret.ps1`、`tools/scripts/go_services.ps1`；开服手册 §1 加 `mail-producer-match`。
- 测试（都没运行）：`go/match/internal/logic/tournament_reward_claim_test.go`（3 条）、`jianghu_refund_single_channel_test.go`（AST 守卫）、`jianghu_duel_logic_test.go`（删邮件退费断言，改为断言不发信）、`internal/tournament/rules_test.go`（1 条）、`internal/svc/servicecontext_test.go`（1 条）；`go/mail/internal/data/match_sender_identity_test.go`（1 条）、`internal/metrics/metrics_test.go`（序列数）；部署契约 `k8s_deploy_contract.tests.ps1`（mail 生产者、准入名单、新增 match 发件接线 1 条）、`k8s_migrate_gate.tests.ps1`、`lobby_authority_render.tests.ps1`、`logical_db_deploy_contract.tests.ps1`、`go_services_local_mysql.tests.ps1`。
- Java 版（独立仓）：只登记待做，本仓不写 Java 代码。

### 7.6 验证（交 Gemini）

1. 生成：`proto/match/match_authority.proto` 改了，先跑 `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`。这份 proto 不进客户端（Unity 只生成 `MatchService` / `MatchNetwork` / `MatchErrorTip`），不用同步客户端；`robot/vendor/proto/match` 的副本没有自动同步钩子，robot 不读这两个消息，旧副本不影响编译。
2. Go（各模块目录分别执行）：
   - `go/match`：`go build ./...`；`go vet ./internal/logic/ ./internal/authority/ ./internal/tournament/ ./internal/svc/`；`go test ./internal/logic/ -count=1 -run 'TestClaimTournamentRewards|TestTournamentRewardMailRequest|TestJianghuSilverRefundHasOnlyTheSceneChannel|TestJianghuDuel_' -v`；`go test ./internal/tournament/ ./internal/svc/ ./internal/authority/ -count=1`。新增与改名的用例全部 PASS，整包不新增失败。
   - `go/mail`：`go test ./internal/data/ -count=1 -run 'TestMatchSenderIdentityMatchesTournamentClaim|TestBattleSenderIdentityMatchesSceneOutbox' -v`；`go test ./internal/metrics/ ./internal/server/ -count=1`。
3. 部署契约（仓库根，PowerShell 7）：`k8s_deploy_contract.tests.ps1`、`k8s_migrate_gate.tests.ps1`、`lobby_authority_render.tests.ps1`、`logical_db_deploy_contract.tests.ps1`、`go_services_local_mysql.tests.ps1` 全部 `[PASS]`，重点是 mail 生产者五把、mail 准入名单含 `match` 与 `match-canary`、「match 发件接线」一条。

### 7.7 收件箱满时回满箱提示（2026-11-27 补，未编译）

- **问题**：mail 收件箱满时拒收并回 `kMailRecipientBoxFull`（不建邮件），领取把它和超时、断连一起报成 `kMatchInternal`。玩家只看到「内部错误」，不知道清出空位就能领，会一直重试或找客服。
- **方案**：`claimOneTournamentReward` 拿到 mail 的满箱提示时，原样回这个 tip（tip 码全仓单轴，客户端按 id 查文案），行保持可领取；其余失败照旧回内部错误。用例 `TestClaimTournamentRewardsPassesThroughRecipientBoxFull`：满箱那次不落已领取、不建邮件，清出空位后重领照常领到，只有一封。
- **为什么这样选**：满箱是唯一一个玩家自己能处理的拒收原因，透传只改一个分支，不碰判重、不碰「拿到 `mail_id` 才落已领取」。
- **被否决的做法**：把 mail 回的 tip 一律透传。请求冲突、参数非法这类是服务端问题，原样给玩家看只会误导，所以只透传满箱。另一种做法是 match 自己新增「领奖时收件箱满」的 tip，但那是同一件事的第二个码，违反单轴。
- **代价与边界**：响应里同时带错误和其余已领取的条目时，客户端原来先报错就返回，领到的那几条在界面上仍显示可领；2026-11-27 改成先把已领取的并进概览、再报错误（`mmorpg-client` 的 `TournamentClient.ClaimReward`，只调换两段的先后，没有加用例）。mail 若以后新增别的玩家可处理的拒收原因，要在这里逐个加，不会自动透传。

## 八、参赛等级在服务端校验（2026-12-11，Claude）

### 8.1 需求分析：规则里有等级门槛，服务端没查

`TournamentRule.min_level`（首测 15，经 `TournamentSeasonView.min_level` 下发给客户端）从开赛起就在规则表里，但 match 的建队、邀请、接受邀请、报名都没读过它，客户端也没显示过它。1 级小号可以建队、入队、锁定报名，拿赛季奖励。这是 §7 B 补锦标赛报名写路径冒烟时核对规则发现的。

### 8.2 设计分析：在两个入队点查已落盘的等级

- **只在入队的那一刻查**：成员行只在两处写入——建队（队长成为第一个成员）和接受邀请。这两处在写库前查等级，不够回 `kMatchTournamentLevelTooLow`（`Tip.xlsx` 的 `//match_error` 段，码名 `MatchTournamentLevelTooLow`，补丁脚本 `tools/scripts/tournament_level_tip_xlsx_patch.py`），什么都不写。拒绝邀请不入队，不查。
- **等级从哪来**：data_service 的 `BatchGetPlayerDisplay`，即最近一次落盘的等级。不用客户端报的等级（不可信），也不去问 scene（match 不知道玩家在哪个 scene，跨区更麻烦，而且落盘的数据本来就归 data_service）。升级当场就落盘：战斗升级与结算同一次存盘，GM 改等级立即请求存盘，正常几秒内可见；兜底还有 60 秒一轮的定时存盘。
- **不进 SQL 事务**：查等级是一次 RPC，按 `AGENTS.md` §7 不能夹在持锁的事务里，所以在事务前查。等级只升不降（只有 dev 环境的 GM 能调低），查完到写库之间等级不会掉到门槛下，不存在「查时够、写时不够」。
- **失败就拒绝（fail-closed）**：data_service 不通、超时（1 秒），或者应答里没有这名玩家，都回 `ErrInternal`，不放行；从没存过盘的角色等级是 0，回等级不足。`min_level` 配成 0 或 1 等于不设门槛，不发 RPC。
  - 12-22 修订（设计文档 D54）：原写「角色不存在或从没存过盘，等级按 0 算」。建角时就写了资料行，所以存在的角色只要读得到，就一定在应答里；data_service 碰到读不了的存档库时只跳过那些玩家，不报错。应答里没有这名玩家，说明这会儿读不到，原做法会对满级玩家说「等级不足」，而且等级不足是正常拒绝，不进告警，没人会发现。
- **水平扩展**：match 不缓存等级、不存任何新状态，每次入队动作多一次只读 RPC；入队是低频操作，match 和 data_service 都照常按 CPU 加减副本。
- **客户端**：`TournamentClient.DescribeTip` 对这个码显示「角色达到 N 级才能参加群仙问道赛」，N 取已拉到的总览里本季的 `min_level`；还没拉到总览时显示不带数字的「角色等级不足」。文案是 `UiText_Game.xlsx` 的 `GAME_TOURNAMENT_0258`、`GAME_TOURNAMENT_0259`，英文译文另在 `TipText.xlsx`，同一个补丁脚本写入。

### 8.3 思想分析：被否决的做法

- **邀请时查被邀请人的等级**：邀请不入队，被邀请人可能在接受前升到门槛；真正写成员行的是接受那一步，查一次就够，邀请时再查只是多一次 RPC。
- **match 缓存或订阅玩家等级**：要处理失效、重启和多副本一致，换来的只是省掉低频入队上的一次读，不值得。
- **scene 把等级推给 match**：多一条跨服务的数据流和顺序问题，而 data_service 已经是落盘数据的唯一出口。
- **在报名（锁定）时统一查全队**：那时成员早已入队，被拒的玩家只能退队，体验差；而且报名只校验人数，加一轮批量读并不能替代入队时的校验。

### 8.4 漏洞分析

- 刚升级还没落盘的玩家会被拒一次，几秒后重试即可；回的是等级不足，不是内部错误，玩家看得懂。
- GM 在 dev 环境把已入队成员的等级调低，不会把他踢出战队；这只发生在 dev，不处理。
- data_service 故障时所有人都入不了队（fail-closed 的代价），与「宁可拒绝也不放过不合格的人」一致。

### 8.5 改动与验证

- 服务端：`go/match/internal/logic/tournamentlogic.go` 的 `tournamentLevelTip`，在 `CreateTournamentSquad` 与 `RespondTournamentInvite`（仅接受）里调用；`constants.ErrTournamentLevelTooLow`；单测 `go/match/internal/logic/tournament_level_gate_test.go`（达标、差一级、没存过盘、角色不存在、读不到、门槛为 1、两个入队点都先查等级）。
- 客户端：`mmorpg-client` 的 `TournamentClient.DescribeTip` 与 `FailServer`，EditMode 用例补两条断言。
- 冒烟：`robot/tournament_registration_smoke_scenario.go` 覆盖低等级建队被拒、低等级接受邀请被拒、GM 升级后建队、邀请、排阵、锁定报名（`docs/design/smoke-only-defect-gates.md` §7 B）。
- 未运行，待 Gemini：导表（Tip、TipText、UiText）、match 单测、客户端生成与编译检查、冒烟门禁。
- Java 版：同样的校验记为待办，见 Java 仓 `PARITY.md`。

## 九、开发期推进赛季阶段与整季冒烟（2026-12-11，Claude）

### 9.1 需求分析：报名期之后的玩法一直没有冒烟

一季 56 天，报名期就占 42 天（海选 7 天、淘汰 2 天、展示 5 天）。本机等不到海选，所以海选与淘汰赛对局、结算名次、领奖、助威与预测一直没有冒烟，只有报名写路径有（第八节）。需要一个只在开发环境能用、走真实推进代码的办法，把赛季推到下一阶段。由来见 `docs/design/smoke-only-defect-gates.md` §7 B「第二轮补齐」第 5 条。

### 9.2 设计分析：拨时钟，走定时推进的同一个入口

- **指令**：`MatchService.GmAdvanceTournamentStage{season_id, expected_stage}`，回推进之后的赛季视图。实现在 `go/match/internal/logic/tournament_gm_logic.go`。
- **一次推一步**：把赛季时钟拨到当前阶段的结束时刻，调用定时推进用的同一个入口 `AdvanceTournamentSeason`。四个阶段的结束时刻依次是 `qualifier_start_ms`、`knockout_start_ms`、`settle_start_ms`、`end_ms`。
  - 每一步做的事与真实日程到点时完全一样：报名截止时，人数够单场出战人数的草稿队转为已报名、不够的作废；海选截止时排对阵树；淘汰赛到 `settle_start_ms` 时，到期未开打的对局按 2.2 的弃权规则裁决，然后结算发奖；展示期满开下一赛季。
  - 永久 ID 照旧在事务外预分配。
- **防重**：只有请求里的（赛季号, 阶段）与现状一致才推，否则回 `kMatchTournamentStageClosed` 和现状。所以重发不会连推两步，定时推进先走了一步，GM 也不会再多推一步。
- **放行**：只在 dev / test 运行模式放行，两道锁与 `GmSetPlayerLevel` 相同：gate 按消息号拦，match 再按 `MATCH_RUN_MODE` 拦。生产 fail-closed，没有配置项能打开。细节见 `cpp/nodes/gate/SECURITY.md` §3。
- **对玩家没有变化**：不改表、不改赛程配置、不加新 tip 码，客户端只多一个生成出来的 RPC 方法，没有界面入口。
- **时间副作用**（只在用过它的开发库）：推进一整圈之后，下一赛季从上一季的 `end_ms` 开始，日程整体后移约 56 天，客户端显示的倒计时会变长。所有写入口只看阶段、不看时间，玩法不受影响；要回到真实日程就清库。

### 9.3 思想分析：被否决的做法

- **直接改库的夹具**：要分段手工跑，进不了一键冒烟门禁，而且绕开了推进代码，测不到它。
- **在规则表里把阶段时长配短**：表是所有环境共用的，会被带上线。
- **在 match 配置里加赛程覆盖项**：线上误开的风险面，又和 GM 放行链重复。
- **GM 直接改阶段字段、一次推到底、不带期望阶段**：分别是跳过生产代码、没法在阶段之间打对局、重发会连推两步，见设计文档 §7 B「第三轮补齐」第 6 条。

### 9.4 漏洞分析：补冒烟时查出的两处结算问题（已修）

1. **全季只有 1 支已报名战队时，它拿冠军档**。
   - 原因：不办淘汰赛时，没进淘汰赛的队按海选种子定名次，唯一一支就成了第 1 名，一场没打就拿冠军档奖励和冠军称号。2.2 第 3 点写的是 $M < 2$ 只发参与保底。
   - 改法：`tournament.FinalRankWithoutKnockout`。不办淘汰赛时名次为 0，只按完赛场次发参与保底。
   - 这在开发库很容易出现：报名冒烟每跑一次就留下一支没有对手的队。
2. **淘汰赛到期裁决按快照判**。
   - 原因：一批到期的对局是先一次查出、再逐个裁决的。前一场刚把胜者填进后一轮的槽位，快照里那还是空槽，于是后一轮被整场跳过，或者刚晋级的一方被当成缺席、判给另一方。
   - 何时出现：停服跨过几轮截止，或时钟一次拨到结算时刻，几轮会同批到期。
   - 改法：每场按事务里的最新行重读再裁决。
3. **GM 指令在 dev / test 下，任何已登录的客户端都能调**。这与其他 GM 客户端指令相同，只用于开发与冒烟，生产两道锁都关。
4. **整季冒烟不覆盖的**：四强以上的对阵树（半决赛、季军赛、轮空）、淘汰赛超时判负、BO3 局间超时代开、预测奖励（命中 2 场才发，两队只有一场决赛）。其中对阵树的推进由真库用例覆盖（第 2 条的用例是 3 支队、4 强带一个轮空）。（续补后已改：对阵树、超时判负、预测奖励由对阵树冒烟覆盖，局间超时代开进了整季冒烟，见 9.9。）

### 9.5 改动与验证

- 协议：`proto/match/match_service.proto` 的 `GmAdvanceTournamentStage` 与请求、回包两条消息。
- 服务端：
  - `go/match/internal/svc/run_mode.go`：`MATCH_RUN_MODE` 的解析。
  - `go/match/internal/logic/tournament_gm_logic.go`：GM 推进的实现。
  - `go/match/internal/authority/tournament.go`：两处修正。
  - `go/match/internal/tournament/rules.go`：`FinalRankWithoutKnockout`。顺带订正 `KnockoutBracketSize` 的注释与上面 2.2 第 3 点的分档，两处都与实现、单测不符。
  - 单测：`run_mode_test.go`、`tournament_gm_logic_test.go`、`rules_test.go`；真库用例 `tournament_advance_test.go`。
- gate：`cpp/nodes/gate/gate_gm_client_messages.h` 登记新消息号，说明见 `cpp/nodes/gate/SECURITY.md` §3。本地起服脚本与 debug compose 设 `MATCH_RUN_MODE=dev`。
- 冒烟：
  - 新场景 `robot/tournament_season_smoke_scenario.go`：两队报名、海选两场、BO3 决赛、结算、领奖、助威、预测。
  - 报名冒烟不在报名期时，改用 GM 推到下一个报名期。
  - 门禁运行清单当时 26 个场景，续补后 27 个（9.9）。
- 未运行，待 Gemini：proto 生成与客户端同步、match 单测与真库用例、robot 编译与单测、gate 编译、冒烟门禁。命令与预期输出见设计文档 §7 B「第三轮补齐」第 8 条。
- Java 版：GM 指令、两处修正与整季冒烟记为待办，见 Java 仓 `PARITY.md`。

### 9.6 海选没打满参与保底场次的队不进淘汰赛（2026-12-11 续补）

- **问题**：2.2 第 3 点按「海选有效战队数 $M$」定对阵树规模，但没定义什么叫「有效」。原实现是所有已报名的队都排种子。淘汰赛里对手不就绪时按种子判，一支一场海选都没打的队，可以靠对手缺席晋级、拿名次奖，违反 project-vision 红线 2「零操作收益倒挂正常游玩」。
- **定案**：「有效」就是海选打满 `participation_min_matches` 场（规则表 2 场），与参与保底是同一个门槛。
  - 海选截止时没打满的已报名队出局，不排种子、不定名次，什么奖励都没有：参与保底本来就要打满这个场数。
  - 达标队按海选积分序排种子，对阵树规模按达标队数 $M$ 定，分档同 2.2 第 3 点。
  - 达标队不足 2 支时不办淘汰赛，名次为 0，只按完赛场次发参与保底（9.4 第 1 条）。
- **界面**：讲淘汰赛资格的 4 句文案改为「海选达标」的说法。`UI_TOURNAMENT_0074` 的海选说明补上「与淘汰赛资格」；`0095`、`0176`、`0177` 的「有效报名战队」改为「海选达标战队」。补丁脚本 `tools/scripts/tournament_knockout_entry_text_xlsx_patch.py`，导表后客户端换文案。
- **否决**：
  - 门槛定为打满 1 场：和参与保底的门槛不一致。打了 1 场的队能拿名次档，却拿不到参与保底，奖励倒挂。
  - 没打满的队照样进对阵树，只排在达标队后面：它们仍能靠对手缺席晋级，问题还在。
- **用例**：真库 `TestTournamentAdvanceSeedsOnlySquadsThatPlayedTheMinimum`。

### 9.7 积分榜排序与晋级线（2026-12-11 续补）

- **问题**：淘汰赛期间，已出局的队排在还在对阵树里的队前面。客户端按名次画晋级线，可入围数不是 2 的幂时没有第 $K$ 名，名次有并列，没打满海选场次的队没有种子，线会画错。
- **定案**：积分榜分 4 段，依次是：已定冠亚军；还在对阵树里的队，按种子；其余已定名次的，按名次；没有名次的，按海选积分序。
  - 还在打的队名次只会比已出局的好，所以排在已出局的前面。决赛先于季军战打完时，季军战双方排在冠亚军之后。
  - 海选期所有队都在最后一段，即按海选积分序。
  - 晋级线画在最后一支对阵树里的队（种子 1..`KnockoutTeamCount`）之后。
- **用例**：`TestTournamentStandingsOrder`；对阵树冒烟在真库上断言结算后的榜序。

### 9.8 客户端后台续地域探测（2026-12-11 续补，生产缺陷）

- **问题**：成局要求阵容里每名队员的地域探测都没过期（默认 120 秒）。客户端原来只在本人操作时探测。可淘汰赛是后就绪的队长一就绪就开打，BO3 后面几局在局间到点自动开，这时多数队员没在操作，探测已过期，开局失败。
- **定案**：本队可能被拉进一局时（赛季在海选或淘汰赛、本队还没出局），客户端在后台续探测，与组队同一做法，实际约 50 秒探测一次。
  - 不开赛事界面的队员，进游戏后先拉一次总览，才知道自己在战队里。
  - 报名期、出局之后、结算之后都不探测。
- **否决**：放宽服务端的探测有效期（所有直连玩法共用）；不分阶段一直探测（一季 42 天的报名期全是白耗）。
- 实现与负载分析见设计文档 §7 B「第三轮补齐（续）」第 4 条、第 9 条。

### 9.9 续补的冒烟与开发期保护（2026-12-11）

- **GM 不越过在打的对局**：淘汰赛还有对局在打或在局间换阵时，GM 推进不拨钟，回「对局未就绪」和现状。
  - 否则依赖这一场的下一轮会被按缺席判掉，赛季当场结算；这一场的结果晚到，还会改写已结算的名次。
  - 实时推进碰不到这种情形（各轮截止相隔 4 小时），这里只防冒烟中途失败留下的对局。
  - （12-19 修订：生产上海选截止、结算时刻同样可能有对局在打。改为切淘汰赛与结算都在推进事务里等已就绪或在打的对局落定，GM 与定时推进同一道检查；局间换阵不再算在打，到截止按胜场裁决。见 9.10。）
- **整季冒烟覆盖局间自动开局**：决赛第 2 局改为等局间到点（`intermission_seconds`，默认 60 秒）由 match 自动开局。
- **新场景 `tournament_bracket_smoke`**：5 支队海选真打，8 强对阵树一局不打，GM 拨钟让各轮同批到期裁决（就绪的一方胜，都没就绪时种子高者胜）。
  - 按种子号 1～5 断言：名次 1、2、3、5、4，奖励档冠军、亚军、季军、八强、四强。
  - 观众的助威档与竞猜纪念礼（命中 2 场）都真实发放；结算后的积分榜按名次排。
- 门禁运行清单现在 27 个场景，两个锦标赛场景各给 1200 秒超时。
- **还没覆盖的**：淘汰赛按真实时间逐轮到期、季军战真打、16 强对阵树；客户端续探测只有单测和人工验证。
- 改动、验证、交 Gemini 的命令与预期输出，见设计文档 §7 B「第三轮补齐（续）」与「第三轮补齐」第 8 条。未运行，待 Gemini。
- **Java 版**：9.6、9.7 与 GM 的这道保护记为待办，见 Java 仓 `PARITY.md`。客户端两版共用，9.8 不用 Java 版做。

### 9.10 开局没打成怎么办、配对与切阶段（2026-12-19，Claude）

复审从就绪到打完的整条开局路径，连同助威与预测，查出 23 处问题，全部改掉了（12-21 第三次复读又查出 4 处，同样改掉，共 27 处）。下面是玩法上的定案；问题清单、实现、并发与水平扩展见设计文档 §7 B「第四轮补齐」。未运行，待 Gemini。

- **一局没打成**（开局失败、建房前失败、打到一半作废）：对局退回可重开的状态，不再永远停在「在打」。
  - 海选：局没开始的，缺席的一方退出，另一方留在原单上继续等配对；认不出谁缺席，后挂单的一方退出；两方都缺席就关单。打到一半作废的关单，由队长重新按开始，不自动再配：作废多在开打十几分钟之后，自动再配会把可能已经走开的人拉进新局。
  - 热身：关单。
  - 淘汰赛首局之前：回等待，缺席的一方要重新按就绪；作废的两方都重新按。到本场截止还没打，按截止裁决。
  - BO3 局间：局没开始的 15 秒后再试；作废的给满一段换阵时间再开。
- **BO3 局间缺席判负**（取代 V2 第 4 节「备战失败超过 2 次判负」）：过了下一局开局时刻 30 秒，仍只有一方凑不齐探测有效、没被别的对局占着的阵容，那一方这一局判负；这一局没开打，没有战报。两方都凑不齐不判，到本场截止按已打的胜场裁决。以判负收场的系列赛只发冠军荣誉，不发零封与逆转。
- **到期裁决**：依次比系列赛胜场、只有一方按了就绪、海选种子。BO3 打到 1:0 到了截止，判领先的一方，不按种子推翻比分。另一个槽位的上一轮对局还在打时，不裁这一场：空着的槽位还会有人来。季军战两个槽位都空，关场，不定胜者。
- **海选与热身配对**：两张等待单只要双方都能开战、有共同机房就配上，不再只配最早挂的那张（等待的队很多时不保证先等的先配上，见 9.12）；等待中的队长不用再按，服务器每 5 秒整池配一遍。阵容里有人离线超过探测有效期的等待单会被撤掉，队长回来重新按开始即可。阵容里有人暂时不能开战（探测过期、正在别处排队或对局）时，回「有队员暂时无法开战」。
- **淘汰赛已就绪以后**：再按开始不改阵容，开局用就绪那一刻的阵容；禁灵脉只在双方就绪之前可以改。
- **切阶段**：海选截止与结算时刻，都先等已就绪或在打的对局打完再切，它们的结果要计入积分、种子与名次。热身不计积分，不等。
- **报名期热身**：人数够出战的战队，队员的客户端在报名期也后台续探测；人数不够的，界面没开时每分钟重拉一次总览，人一拉满就开始续探测。
- **报名期有人退队**：本队挂着的热身单作废，队长按新名单重新按开始；已经配上或在打的那一局照常打完。挂单时记下的阵容里可能就有走掉的人，不作废的话会把他拉进热身。
- **免费助威的截止**：报名期、海选期随时可投；淘汰赛期只在开打之前，对阵树里有一局就绪、开打、打完或判负以后就不再收（排对阵树时定下的轮空不算开打）。助威猜的是谁进四强，开打以后结果渐渐明朗，晚投就稳中，只剩四队时投谁都中，观赛纪念礼就成了白拿。这就是第二节阶段表里的「开赛前」。
  - 界面上收不收由服务端说了算（12-21 补）：总览和积分榜都带一个「本季还收不收助威」的标记，服务端用拦截助威请求的同一条规则算出来。封盘以后，主厅底部助威区的「去选队助威」换成「查看榜单」，积分榜每行不再有助威按钮。原先客户端自己照着规则再推一遍，主厅那颗按钮漏了，封盘以后还亮着，点进去却投不了。不让客户端推，是因为它看不全：开没开打要看整棵对阵树，结算开没开工客户端根本看不到；两份规则以后改一处还会漏一处。也不采用「下发封盘时刻」或「按钮常亮、点了再拒」：开打时刻由两队就绪决定，事先定不下来；常亮正是这次要修的样子。玩家停在主厅时刚好开打，按钮要到下次刷新才变，这时点进去积分榜会重新拉取，按钮随之消失，即便点了也会被拒。
  - 复核后再补三处（12-21，设计文档 D29–D31）：
    - 截止以后本人没投，助威区的说明不再邀请去投，改成「本季助威已截止，可在榜单查看各战队的助威人气」。玩家看得见的字不用「封盘」，避开押注的联想。
    - 上一条说的「点进去积分榜会重新拉取」原先并不成立：本地已有积分榜时不拉，海选期主厅为显示前五强自动拉过的那份会被直接拿来显示。现在点「去选队助威」或「查看榜单」都重拉当季第一页；在积分榜上点助威、竞猜被拒，也会连积分榜一起刷新。
    - 赛事总开关关着时，这个标记也答「不收」。
- **神机竞猜的截止**：每场淘汰赛在首局开打之前可以投、可以改；首局一开打就锁整个系列赛。BO3 下一局就绪时，前面几局的结果已经知道，不能借机改投领先的一方。
- **Java 版**：本节全部记为待办，见 Java 仓 `PARITY.md`。客户端两版共用，客户端部分不用 Java 版做。

### 9.11 全服规模下的推进、榜单与竞猜（2026-12-21，Claude）

按 DAU 1 亿复审，切阶段、结算、助威与预测的计数、积分榜与竞猜榜都改成了全服规模也做得动的做法。实现、取舍与容量估算见设计文档 §7 B「锦标赛按 DAU 1 亿复审」。玩家看得见的变化：

- **报名截止以后**：人数够出战的草稿队由服务器分批转为已报名，报名时刻一律记为截止那一刻，与转到哪一批无关。全服草稿队多时要几分钟才转完，转完之前这几支队还不能开始海选。
- **海选积分榜**：报名期与海选期最多列到第 10000 名。
- **淘汰赛开始以后**：对阵树以外、打满保底场次的队，由服务器按海选名次分批接着往下定名次；还没轮到的队显示为已出局，本来也没有比赛可打。海选没打满保底场次的队不定名次、不上积分榜，「我的战队」里仍看得到自己的队。
- **助威与竞猜的截止**：在 9.10 的截止之外，结算一开始就不再收；已经结算的预测不能改投。
- **单场预测的结算**：比赛打完以后由服务器分批结算，神机问道榜按批跟上；一场决赛有几百万人预测时，要十几分钟才全部结算完，整季结算也等它。
- **神机问道榜**：只列前 50 名，之外显示「未上榜」。同积分、同命中场数时，最后一次命中的那场比赛先打完的排在前面。
- **计数显示**：总览与积分榜上的助威数、预测人数、已报名队数最多晚一秒；自己刚助威、刚预测时，回包里的数已经算进了自己这一票。
- **结算发奖**：分批发，奖励一发到就可以领；全服人数很多时，全部发完要几个小时。
- **Java 版**：本节记为待办，见 Java 仓 `PARITY.md`。客户端两版共用，本节没有改客户端。

### 9.12 第四次复读后的变化（2026-12-22，Claude）

把服务端与客户端的锦标赛代码从头再读了一遍，又查出 22 处问题，全部改掉了；另有两处并发问题是别的窗口同一天查出并改掉的。问题清单、流程、取舍与交 Gemini 的命令见设计文档 §7 B「锦标赛第四次复读」。未运行，待 Gemini。玩家看得见的变化：

- **邀请**：只能邀请还在的角色，对方已注销或不存在时提示「未找到匹配的道友」。一个人同时至多有 20 张待应答的邀请，满了提示「对方待处理的邀请过多」；过期的不算，同一支队重新邀请不占新名额。原先没有上限，而总览只列最新 20 张，别人可以把他真正想应的那张挤出去。
- **队员注销角色**：
  - 还没报名的队：按退队处理，腾出名额；走的是队长，就交给首发位最靠前的队友；最后一人也注销了，这支队解散，队名可以再用。
  - 已报名的队：名单锁定，人数不变，他的名字去掉；他是队长的话，队长交给名单里排最前、还没注销的队友，比赛照常打。四人队由新队长换替补上场；三人队少了一个就凑不齐首发，后面的比赛只能弃权，和队员一直不上线一样。不把他移出名单、更不作废整队：队友没有做错什么。
  - 他的助威、竞猜、奖励、邀请一并删除，之后赛季结算也不再给他发奖（12-25 补），队友的奖励照发；战报、对阵树、冠军名册里只剩编号。
- **淘汰赛判平**：存活单位数相同时，比的是每个人物与宝宝各自剩下几成气血之和，不是气血点数。
- **不办淘汰赛的赛季**（达标队不足 2 支）：切到淘汰赛以后不再收助威，没有四强可猜。
- **配对**：等待的队超过 100 支时，每支队从名单里不同的位置找起，不会有队一直轮不到；但也不保证先等的一定先配上。互相点名的热身，人再多也找得到对方。一场里先挂单的一方仍是主场，灵脉先听它的。
- **赛程推进**：报名截止、切淘汰赛、结算这几拍活再多，也给 BO3 下一局、海选配对留出时间，不会整段停摆。
- **观战喝彩与观战交流**：人再多也不会慢下来。自己的喝彩最多晚 0.1 秒有回应，看到别人的最多再晚 1 秒。
- **界面**：
  - 全服榜和总览的「前 5 强」只显示对得上的那一季、那一页，拉取中就显示「正在拉取」，不再拿往届的顶着；每次进全服榜都重新拉取。
  - 换一场观战以后，上一场的人气不会再串过来；喝彩太快的提示只出现在喝彩条上，不再弹到赛事窗口里。
  - 禁灵脉以后，本场的竞猜人数和自己投的票不再瞬间归零。
  - 观战交流里，自己发言时别人刚好也在说，别人的那几句不会再丢。
- **不改的一处**：赛季中途注销的队员，结算时仍会占一行奖励，没有名字，也没人能领。
- **Java 版**：服务端部分记为待办，见 Java 仓 `PARITY.md`；界面部分两版共用。

### 9.13 第六轮复审之后的变化（2026-12-22，Claude）

把 12-21 以后的改动又审了一遍，再查出三处，都改掉了（设计文档 §7 B「第六轮」第 8 条，D54–D56）。未运行，待 Gemini。玩家看得见的变化：

- **等级查不到时不再说「等级不足」**：存档库一时读不了，建队、应邀会提示服务内部错误，稍后再试就行。原先满级玩家也会看到「等级不足」。
- **全服榜的助威按钮**：淘汰赛开打之前，榜上还列着没进对阵树的队。它们已经出局，投了一定被拒，所以那一行不再给「免费助威」，改显示「已止步」。
- **热身、竞猜、禁灵脉被关掉时不给按钮**：规则表里这三个开关可以在开服中途改。原先关掉以后界面照样给按钮，点了才被拒；现在界面跟着服务端给的开关走，赛事总开关关着时竞猜按钮也一样收起。神机问道榜照样能看。
- **Java 版**：服务端部分记为待办，见 Java 仓 `PARITY.md`；界面部分两版共用。
