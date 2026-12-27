# 文档总览

本目录是服务端的全部文档。第一次来,按下面的顺序读:

1. [design/ARCH.md](design/ARCH.md) —— 架构总览:进程划分、数据流、关键决策
2. [design/onboarding.md](design/onboarding.md) —— 开发者上手指南:环境、构建、起服
3. [ops/k8s-open-server-runbook.md](ops/k8s-open-server-runbook.md) —— 开服与部署的操作步骤
4. 之后按要改的模块,到下面的索引里找对应的设计文档

协议生成的当前命令、输入完整性与守护段规则见[生成器主说明](../tools/proto_generator/README.md)；旧 pbgen 三语杂记已由该入口与专项设计承接。

脚本归属见[脚本主说明](../tools/scripts/README.md)；C++ 串行构建与 scene 编译器 PDB 隔离见[C++ 主说明](../cpp/README.md)。

各玩法共用的设计原则见[项目设定](planning/project-vision.md)（完整目录迁移映射见 [planning/MIGRATION-MAP.md](planning/MIGRATION-MAP.md)）。

技能制作策划入口见 [自由技能体系分类总览](planning/skill-planning/README.md)：人物/宝宝主动、被动、追击、开场、公用战斗规则、流派搭配及实施清单；同效果合并与最新目标数、持续时间以该目录为准，尚未按新策划落码或改正式表。

[策略技能待定方案](planning/skill-planning/strategy-skills.md)另列14个人物、2个宝宝新技能候选；[率土式候选](planning/skill-planning/stzb-inspired.md)暂缓，等待负责人研究具体机制后再讨论。

[宝宝条目点与轻量培养](planning/skill-planning/pet-specialties.md)记录已确认的四维基础与人物装备／宝宝来源分工；宝宝输出、障碍、治疗、护盾共用条目点，替代原自选加成。总点数、收益、上限及五档名称／特色方案待定，旧固定自选流程与四专长仅留历史。

[宝宝条目点与 UI 制作交接](planning/skill-planning/pet-entries-ui.md)供另一台电脑制作统一预算、各项分配草稿、效果预览与战斗锁定；列出现有接口、新分配契约缺口及验收要求，不借用四维加点接口保存条目点，不写死点数或旧条目槽数。

[人物治疗、护盾、加点与 UI 交接建议稿](planning/skill-planning/character-support-ui.md)供另一台电脑制作人物界面：五块界面、现有接口、演示数据及待确认公式的边界。2026-11-17修正为A40独立主动护盾，已撤回P11过量治疗转盾。

**立即画图入口**：[人物／宝宝 UI 美术交接单](D:/work/image/designs/character-pet-ui-20261117/BRIEF.md)，按用户指定 `D:\work\image\designs` 道家Q版现成图继续制作；先出宝宝条目点主图，页面、布局、示例数据、状态与素材交付已列明，不等待后端或数值定案。

## 目录约定

> **2026-11-25 目录分拆公告**：`docs/design/` 仅存放**技术/架构/服务端工程设计文档**；全部**玩法策划与数值/经济设计**已迁至 [`planning/`](planning/)，**UI/美术交接单**已迁至 [`planning/ui-handoff/`](planning/ui-handoff/)，旧→新路径对照见 [MIGRATION-MAP.md](planning/MIGRATION-MAP.md)。

| 目录 | 放什么 | 不放什么 |
|------|--------|----------|
| [`rules/`](rules/) | 根 `AGENTS.md` 拆出的各章节完整规范（协议配表、位图与删 ID、压测、不变量、命名与权限、AI 协作、工程原则、C++ 运行时与构建命令） | 具体服务的单次设计方案、流水账 |
| [`planning/`](planning/) | 玩法策划、数值/经济/商业化设计、核心循环、赛季/帮战/首领/世界地图策划及成套技能策划（`skill-planning/`） | 底层网络/存储/K8s 技术架构文档 |
| [`planning/ui-handoff/`](planning/ui-handoff/) | 交付异机 Codex 的纯功能 UI 切图清单（只告诉 Codex 做什么 UI，严禁给 GPT 定画风/色号；输出目录一律放 `D:\work\image\designs\<新专题目录>\` 且与 Unity 完全无关；落盘后须在回复直接提供可复制正文） | 服务端技术设计、Unity/代码路径或自编画风/色号 |
| [`design/`](design/) | 技术架构与各服务工程设计决策:为什么这么做、协议/存储/分布式接口与不变量、落码记录 | 玩法策划、UI 美术交接、压测数据、交接说明、与本项目无关的学习笔记 |
| [`ops/`](ops/) | 运维手册(runbook)、事故复盘、发布检查清单 | 设计推导 |
| [`stress/`](stress/) | 每一轮压测的复盘,以及作为对比基线的 `prev-summary*.txt` | 压测方法论(那是 `design/` 或 `ops/` 的事) |
| [`handoff/`](handoff/) | 会话之间的交接说明与小结:做到哪、剩什么、怎么验 | 长期有效的设计(应沉淀回 `design/`) |
| [`notes/`](notes/) | 调研、问答记录、待办,以及与本项目无直接关系的学习笔记 | 规范性内容 |
| [`archive/`](archive/) | 已过期、仅作历史保留的文档(对应的代码或方案已不存在) | 仍然有效的任何东西 |
| [`teaching/`](teaching/) | 网络与数据结构入门的教学动图和示例代码 | — |
| [`PROGRESS.md`](PROGRESS.md) | 开发流水账,只追加 | — |

文件命名:小写、连字符分隔,服务或模块名打头(`gate-…`、`guild-…`),带日期的写成 `-YYYYMMDD` 后缀。
早期文档里的下划线命名与 `_en` / `_zh` 多语言副本是历史遗留,因为被源码注释按路径引用,没有改名。

新增或改名文档后,运行下面的命令刷新索引(只改两个标记行之间的内容):

```powershell
python tools/scripts/gen_docs_index.py
```

跨 zone 的完整节点图、源端双表 SQL ACK 交接时序、目标重登入场时序、[抵达后存盘与 go/db 选库](design/cross-zone-scene-travel.md#1551-zone-2-scene-正常存盘的完整时序)及水平扩展边界见 [跨 zone 场景传送 §15](design/cross-zone-scene-travel.md#15-跨-zone-完整节点与数据流程2026-10-20源码核对)（2026-10-20 源码核对，非本轮运行验收）。

Redis 物理水平扩展的选定方案（玩家域 Redis Cluster 按 `{player_id}` 分片、控制域另上控制集群 `redis-control`（见 [全部 Redis 上 Cluster](design/redis-cluster-all-domains-20261110.md)）、C++ 自研路由层同 slot 停等、补投索引按 slot、Redis ≥ 8.4 原子迁移）与分批计划见 [玩家态 Redis 集群化设计](design/redis-player-store-cluster.md)（2026-10-23 v2，第 1 批已落码未编译）。

全类型节点的平滑停机／缩容、水平扩展、灰度与金丝雀发布需求，及 C++/Go、独立 Java 两版的现状差距与验收口径，见 [节点生命周期与发布需求](design/node-lifecycle-elasticity-release-20261023.md)（2026-10-23，尚未完成全类型验收；§3.7 是 11-11 的逐节点核对）。scene 重启、缩容、滚动升级时把玩家疏散到别的节点的做法见 [scene 节点计划排空](design/scene-node-planned-drain.md)（2026-11-11 落码未编译）。灰度与金丝雀的选定方案（两条轨道、zone 内按 zone 灰度、会话轨道跟随 gate、全局服务金丝雀只接金丝雀会话的客户端请求、战斗按整局）与分批实施计划见 [发布轨道设计](design/release-track-gray-canary.md)（2026-11-05；批 1、2、2b、3a、3b（战斗按整局）全部已落码未编译），操作步骤见 [灰度与金丝雀发布手册](ops/release-track-canary-runbook.md)。

## 索引

<!-- BEGIN GENERATED INDEX: tools/scripts/gen_docs_index.py -->

### 策划与玩法设计文档(`planning/`)

#### 上位总纲与全局收口

- [gameplay-unified-design-v1.md](planning/gameplay-unified-design-v1.md) — 《五行奇谈》全局玩法统一收口设计方案与单一事实源总账（V1.1 拍板定稿）
- [MIGRATION-MAP.md](planning/MIGRATION-MAP.md) — 策划文档与 UI 美术交接路径迁移映射表（2026-11-25）
- [project-vision.md](planning/project-vision.md) — 项目设定

#### 核心循环、装备与经济商业化

- [activity-travel-pass-and-showcase-v1.md](planning/activity-travel-pass-and-showcase-v1.md) — 《五行奇谈》活动界面拉收入体系：「游历手记（不肝不逼氪双轨）」与体验种草设计（V1）
- [core-gameplay-loop.md](planning/core-gameplay-loop.md) — 《五行奇谈》核心循环 V1｜有空就玩
- [equipment-economy-charter.md](planning/equipment-economy-charter.md) — 《五行奇谈》个人开发经济体系、稳物价、官方 7:3 与游戏内防骗设计总纲
- [equipment-eight-slot-planning.md](planning/equipment-eight-slot-planning.md) — 八部位装备：养成规则与 UI、代码接入
- [equipment-enhance-v2-plus15-and-7to3.md](planning/equipment-enhance-v2-plus15-and-7to3.md) — 《五行奇谈》高阶装备强化 `+11 ~ +15` 与官方 7:3 双轨设计（V2）
- [equipment-loadout-presets-v1.md](planning/equipment-loadout-presets-v1.md) — 装备流派方案预设（方案 A · 7 套流派席位合一：装备 + 战法 + 加点共享）完整设计方案 V2
- [equipment-quality-and-skill-crafting-v1.md](planning/equipment-quality-and-skill-crafting-v1.md) — 《五行奇谈》V1 装备窄区间品相、率土式永久保值制书与轻量化手艺设计
- [equipment-quality-and-skill-crafting-v2-v5.md](planning/equipment-quality-and-skill-crafting-v2-v5.md) — 《五行奇谈》装备品相 · 技能制书 · 名匠手艺 V2–V5 演进策划与工程设计
- [equipment-recycling-trade-economy-candidate.md](planning/equipment-recycling-trade-economy-candidate.md) — 回收、玩家变现与当面交易：首发经济系统候选及 UI 交接
- [equipment-recycling-trade-economy-v1.md](planning/equipment-recycling-trade-economy-v1.md) — 旧装回收与玩家交易 V1
- [equipment-v1-affixes-artifacts.md](planning/equipment-v1-affixes-artifacts.md) — 装备首发规格 V1：正式词条池、数值与八件法宝
- [fair-monetization-city-celebration-v2.md](planning/fair-monetization-city-celebration-v2.md) — 《五行奇谈》主城庆典「烟花与醒狮」升级策划与四仓工程方案（V2：双零红线 × ¥1 破冰阶梯 × 实景特效音效）
- [fair-monetization-expansion-v2.md](planning/fair-monetization-expansion-v2.md) — 《五行奇谈》不肝不氪可持续增收体系升级总方案（V2：货架纵深 × 轻享卡升级 × 社交排面 × 合规 IAA × 海外/Steam）
- [player-leveling-and-battle-economy-v1.md](planning/player-leveling-and-battle-economy-v1.md) — 《五行奇谈》G1：角色平滑升级曲线与全玩法经验/银两产出闭环设计（V1）
- [season-pvp-pve-economy-unified-v1.md](planning/season-pvp-pve-economy-unified-v1.md) — 《五行奇谈》赛季、PVP/PVE 衔接与强化材料经济统一落地设计（V1 合入 A）
- [skill-build-loadout-7slots-v1.md](planning/skill-build-loadout-7slots-v1.md) — 7 套非永久「战法·加点」流派方案槽位系统完整设计方案（V1）
- [spirit-shop-and-starter-packs-v1.md](planning/spirit-shop-and-starter-packs-v1.md) — 《五行奇谈》P0 官方灵石百宝阁与绑定/终身限购首套提速包设计（V1）
- [spirit-shop-v2-festival-and-bundles.md](planning/spirit-shop-v2-festival-and-bundles.md) — 官方灵石百宝阁 V2 策划与工程方案（定时自动上下架 + 3–4 物品大礼包/多选一自选包 + 原价划线折扣 + 角色阶段解锁）

#### 战斗、首领与限时活动玩法

- [battle-festival-beast-implementation-contract.md](planning/battle-festival-beast-implementation-contract.md) — 「瑞兽迎春」活动实现设计与 UI Codex 独立接口契约
- [battle-festival-beast-logic-handoff.md](planning/battle-festival-beast-logic-handoff.md) — 瑞兽迎春：Gemini 逻辑实现交接
- [battle-festival-beast-v1.md](planning/battle-festival-beast-v1.md) — 瑞兽迎春：轻量活动首发 V1
- [battle-jianghu-grudge-duel-bounty-v1.md](planning/battle-jianghu-grudge-duel-bounty-v1.md) — 《五行奇谈》江湖恩怨、擂台生死状与灵潮劫火悬赏设计（V1）
- [battle-jianghu-grudge-duel-phase1-implementation-plan.md](planning/battle-jianghu-grudge-duel-phase1-implementation-plan.md) — 江湖恩怨与天墉生死状 · 一期（M1–M3）实施计划
- [battle-prep-skill-ban-v1.md](planning/battle-prep-skill-ban-v1.md) — 《五行奇谈》战前技能禁选（每方 3 Ban · 方案 A）玩法与全端工程设计（V1）
- [battle-round-flow-and-auto-command-v1.md](planning/battle-round-flow-and-auto-command-v1.md) — 《五行奇谈》战斗回合三阶段与自动指令设计（V1）
- [battle-season-one-simple-design.md](planning/battle-season-one-simple-design.md) — 破阵之季 · 首季玩法与 Gemini 逻辑交接
- [battle-skill-and-pet-cultivation-expansion.md](planning/battle-skill-and-pet-cultivation-expansion.md) — 战斗战法深度与宝宝养成全量扩展设计（扩展包 A+B+C+D）
- [battle-skill-clone-mode-v1.md](planning/battle-skill-clone-mode-v1.md) — 《五行奇谈》「万法同源 · 技能克隆」公平竞技玩法与全端工程设计（V1）
- [battle-spectate-chat-v1.md](planning/battle-spectate-chat-v1.md) — 《五行奇谈》局外人观战交流模式与个人禁交开关设计（V1）
- [battle-underdog-counterplay-and-solutions-v1.md](planning/battle-underdog-counterplay-and-solutions-v1.md) — 《五行奇谈》回合制「以弱胜强」四大策略爽点与候选玩法策划方案（V1）
- [boss-trial-planning-ui.md](planning/boss-trial-planning-ui.md) — 首领试炼：深度策略玩法 V2、UI 美术规格与双机交接
- [boss-trial-weekly-wuxing-affix-v1.md](planning/boss-trial-weekly-wuxing-affix-v1.md) — 首领试炼「周常五行词缀」V1 设计文档
- [turn-battle-presentation.md](planning/turn-battle-presentation.md) — 回合制战斗表现规格(问道 / 梦幻西游式演出)v1
- [wuxing-gameplay-expansions-v1.md](planning/wuxing-gameplay-expansions-v1.md) — 五行奇谈 · 三大核心玩法扩展统一设计（V1）

#### 论剑、帮战与全服赛季

- [guild-play-v1.md](planning/guild-play-v1.md) — 帮会玩法首发 V1 · 帮会会武与同道历练
- [guild-play-v2.md](planning/guild-play-v2.md) — 帮会玩法 V2 · 全天无匹配帮战、野外任意异帮直打、江湖追杀令与三灵脉争夺
- [guild-play-v2-implementation-plan.md](planning/guild-play-v2-implementation-plan.md) — 帮会玩法 V2（全天无匹配帮战、三灵脉争夺与江湖追杀令）实施计划
- [ranked-play-season-ui-candidate.md](planning/ranked-play-season-ui-candidate.md) — 论剑排位首发 V1 实施规格
- [ranked-play-v1-implementation.md](planning/ranked-play-v1-implementation.md) — 《论剑排位首发 V1》工程落盘设计
- [ranked-play-v2-overhaul.md](planning/ranked-play-v2-overhaul.md) — 《论剑 / 人宠会武》V2 玩法体验重做与双服客户端落地设计
- [ranked-play-v3-tactical-prep.md](planning/ranked-play-v3-tactical-prep.md) — 《论剑 / 人宠会武》V3 扩展设计：战前 15 秒明牌变阵（换赛季印 / 换首发宠）
- [ranked-play-v4-team-tactics-and-highlights.md](planning/ranked-play-v4-team-tactics-and-highlights.md) — 《论剑 / 人宠会武》V4 扩展设计：队内一键战术标点、本局战术复盘徽记与连胜破势
- [ranked-play-v5-midbattle-summon.md](planning/ranked-play-v5-midbattle-summon.md) — 《论剑 / 人宠会武》V5 扩展设计：临阵唤灵（单局限 1 次替补灵宠召唤 / 临场换宠）
- [ranked-play-v6-v7-rivalry-builds-live-rematch.md](planning/ranked-play-v6-v7-rivalry-builds-live-rematch.md) — 《论剑 / 人宠会武》V6 & V7 玩法策划与全端闭环设计
- [season-pvp-lunjian-v1-repaired.md](planning/season-pvp-lunjian-v1-repaired.md) — 《论剑 / 人宠会武》PVP 玩法设计体检、修复方案与 UI 补全清单（V1 修复版）
- [season-skills-and-seal-design.md](planning/season-skills-and-seal-design.md) — 《五行奇谈》赛季技能与单槽赛季印（方案 A）设计、实现与 UI 交接
- [season-team-tournament-v1.md](planning/season-team-tournament-v1.md) — 《群仙问道赛》全服赛季战队锦标赛设计方案（V1）
- [season-team-tournament-v2.md](planning/season-team-tournament-v2.md) — 《群仙问道赛》全服赛季战队锦标赛 V2 趣味扩展设计案
- [season-team-tournament-v3.md](planning/season-team-tournament-v3.md) — 《群仙问道赛》V3 全服狂欢与策略扩展设计方案（模块 D / E / F / G）
- [season-team-tournament-v4.md](planning/season-team-tournament-v4.md) — 《群仙问道赛》V4 策略博弈与长线荣耀扩展设计方案（模块 H / I / J）
- [season-ten-seasons-infinite-cycle-v4.md](planning/season-ten-seasons-infinite-cycle-v4.md) — 赛季玩法 V4：十季差异化主题池、无限期号自动循环与往季永久徽章追忆设计方案

#### 长期养成、外观收藏与大世界玩法

- [character-appearance-switch.md](planning/character-appearance-switch.md) — 角色形象永久收藏衣柜、形象卡解锁与 1 小时免费试用设计
- [character-background-collection-design.md](planning/character-background-collection-design.md) — 《五行奇谈》人物志与角色收藏设计
- [long-term-progression-v1.md](planning/long-term-progression-v1.md) — 《五行奇谈》长期养成首发规格 · 试炼手记
- [long-term-progression-v2.md](planning/long-term-progression-v2.md) — 《五行奇谈》长期养成与「五行试炼志」玩法优化设计（V2.1 终版）
- [wardrobe-pet-morph-and-skill-vfx-v1.md](planning/wardrobe-pet-morph-and-skill-vfx-v1.md) — 衣柜扩展：灵宠幻化与技能特效 V1 设计
- [world-map-play-v1.md](planning/world-map-play-v1.md) — 《五行奇谈》地图顺手拾取首版：野外主动捡，战斗优先
- [world-map-play-v2.md](planning/world-map-play-v2.md) — 《五行奇谈》世界地图生态、双层潮汐聚人与低人口在场感设计（V2）

#### 未分类

- [anti-chore-remediation-v1.md](planning/anti-chore-remediation-v1.md) — 《五行奇谈》全面反「上班打卡」体验整治与经济平滑化落地设计（V1）
- [balance-round3-rules-20261221.md](planning/balance-round3-rules-20261221.md) — 第三轮战斗规则与配表：平衡报告 0.10 十项落地（2026-12-21）
- [balance-round4-rules-20261221.md](planning/balance-round4-rules-20261221.md) — 第四轮战斗平衡：各流派胜率差都收进 8%（2026-12-22）
- [balance-simulation-90pt-report-20261210.md](planning/balance-simulation-90pt-report-20261210.md) — 《五行奇谈》90 分成品标杆 · 策划文档与 84 张配表万局数值仿真与合规审计报告（2026-12-10）
- [economy-95to5-time-value-v1.md](planning/economy-95to5-time-value-v1.md) — 《五行奇谈》「官方 95% : 玩家互通 5%」与「时间保值」战略升级策划与工程方案（V1）
- [growing-passive-skills-v2.md](planning/growing-passive-skills-v2.md) — 率土式叠加成长战法 V2 扩展设计（《兵法叠势卷》6 项永久成长被动）
- [guiyuan-city-npcs-and-character-play-v1.md](planning/guiyuan-city-npcs-and-character-play-v1.md) — 《五行奇谈》归元城全仓去问道化、8 位原创场景 NPC 与人物系统联动玩法设计（V1）
- [mission-and-reward-content-v1.md](planning/mission-and-reward-content-v1.md) — 任务与奖励内容 V1
- [rewarded-ad-compliance-and-economy-v1.md](planning/rewarded-ad-compliance-and-economy-v1.md) — 《五行奇谈》零拒审激励视频广告与绑定银两（双银两）合规创收策划方案（V1）
- [tactical-puzzle-workshop-v1.md](planning/tactical-puzzle-workshop-v1.md) — 《五行奇谈》万象残局坊（UGC 玩家自创回合残局工坊）V1 策划与技术设计方案
- [trial-journal-v3-wild-bosses-vows-replay-share.md](planning/trial-journal-v3-wild-bosses-vows-replay-share.md) — 《五行奇谈》五行试炼志 V3 扩展设计：卷四·三境明雷、试炼誓约与好友约战录像
- [trial-journal-v4-seasonal-s2-s10.md](planning/trial-journal-v4-seasonal-s2-s10.md) — 《五行奇谈》五行试炼志 V4：卷三·季游奇谈 S2–S10 全十季无缝轮换与技印共鸣解题
- [wuxing-affinity-yinyang-dial-v1.md](planning/wuxing-affinity-yinyang-dial-v1.md) — 《五行奇谈》本命五行 × 阴阳攻守拨片（5 行 × 2 态）策划与技术设计方案（V1）
- [wuxing-roguelike-realm-v2.md](planning/wuxing-roguelike-realm-v2.md) — 《五行奇谈》五行幻境 V2 · 五行奇策轻肉鸽秘境策划与工程设计方案

#### 成套策划

- [skill-planning/](planning/skill-planning/README.md) — 自由技能体系策划总览

### UI 与美术交接单(`planning/ui-handoff/`)

- [activity-travel-pass-ui-handoff.md](planning/ui-handoff/activity-travel-pass-ui-handoff.md) — 青云游历手记与活动种草卡 UI 美术作图交接清单
- [afk-team-and-scrolls-ui-handoff.md](planning/ui-handoff/afk-team-and-scrolls-ui-handoff.md) — 仙途轻享卡 / 离线托管简报 / 组队阵型与典籍前 3 卷纯功能 UI 交接清单
- [battle-art-prompts.md](planning/ui-handoff/battle-art-prompts.md) — 战斗美术生图提示词包与资产契约 v1
- [battle-festival-beast-ui-handoff.md](planning/ui-handoff/battle-festival-beast-ui-handoff.md) — 瑞兽迎春：另一台电脑 Codex 的 UI 交接
- [battle-prep-skill-ban-ui-handoff.md](planning/ui-handoff/battle-prep-skill-ban-ui-handoff.md) — 战前技能禁选（每方 3 Ban · 方案 A）UI 纯功能作图交接清单
- [battle-season-one-ui-handoff.md](planning/ui-handoff/battle-season-one-ui-handoff.md) — 破阵之季 · 给另一台电脑 Codex 的 UI 制作单
- [battle-spectate-chat-v1-ui-handoff.md](planning/ui-handoff/battle-spectate-chat-v1-ui-handoff.md) — 「局外人观战交流与个人禁交开关 V1」纯功能 UI 精修作图交接单（可选视觉升级）
- [craft-digest-and-ranked-v7-ui-handoff.md](planning/ui-handoff/craft-digest-and-ranked-v7-ui-handoff.md) — 西市名匠离线营业战报 + 论剑 V7 最后 12 张无字透明 UI 切图交接
- [economy-anti-scam-ui-codex-handoff.md](planning/ui-handoff/economy-anti-scam-ui-codex-handoff.md) — 经济防骗、卖家信用与官方 7:3 商城 UI 需求清单（纯功能规格，不定义美术风格）
- [equipment-craft-v2-v5-ui-handoff.md](planning/ui-handoff/equipment-craft-v2-v5-ui-handoff.md) — 《五行奇谈》装备品相与典籍制书 V2–V5 增量图标纯功能交接单
- [equipment-loadout-presets-ui-handoff.md](planning/ui-handoff/equipment-loadout-presets-ui-handoff.md) — 装备流派方案预设（一键多套换装）UI 纯功能需求清单
- [fair-monetization-b3-scrolls89-and-voucher-icons-handoff.md](planning/ui-handoff/fair-monetization-b3-scrolls89-and-voucher-icons-handoff.md) — 不肝不氪增收体系 V2（B3 第 8/9 卷技能卷宗与排面装饰券补图）异机 Codex 纯功能作图交接单
- [fair-monetization-b5-steam-dlc-ui-handoff.md](planning/ui-handoff/fair-monetization-b5-steam-dlc-ui-handoff.md) — 不肝不氪增收体系 V2（B5 · Steam 创始支持者纪念包）异机 Codex 纯功能作图交接单
- [fair-monetization-expansion-v2-ui-handoff.md](planning/ui-handoff/fair-monetization-expansion-v2-ui-handoff.md) — 不肝不氪增收体系 V2（B1–B4）异机 Codex 纯功能作图交接单
- [growing-passive-skills-v2-ui-handoff.md](planning/ui-handoff/growing-passive-skills-v2-ui-handoff.md) — 率土式叠加成长战法 V2（《兵法叠势卷》）纯功能图标交接单
- [guild-play-ui-handoff.md](planning/ui-handoff/guild-play-ui-handoff.md) — 帮会会武 · Unity UI 异机交接
- [guild-play-v2-ui-handoff.md](planning/ui-handoff/guild-play-v2-ui-handoff.md) — 帮会全天帮战 V2 · Unity UI 异机交接（给 ChatGPT / Codex 完整技术细节版）
- [guiyuan-city-npcs-ui-handoff.md](planning/ui-handoff/guiyuan-city-npcs-ui-handoff.md) — 归元城 8 位原创核心 NPC 与人物联动玩法 UI / 立绘作图交接单（交付异机 Codex）
- [jianghu-duel-v1-ui-handoff.md](planning/ui-handoff/jianghu-duel-v1-ui-handoff.md) — 江湖恩怨与天墉生死状一期（JianghuDuelV1）UI 纯功能作图交接单
- [latest-expansions-ui-handoff.md](planning/ui-handoff/latest-expansions-ui-handoff.md) — 近期新玩法剩余增量 UI 切片需求清单（论剑 V4 / 灵石百宝阁 / 青云游历手记 / 周常词缀与赛季荣誉 / 野外栖息地）
- [official-passport-ui-handoff.md](planning/ui-handoff/official-passport-ui-handoff.md) — 官方通行证与账号注册 · Unity UI 异机交接
- [ranked-play-v2-ui-handoff.md](planning/ui-handoff/ranked-play-v2-ui-handoff.md) — 《论剑 / 人宠会武》V2 Unity 客户端 UGUI 补全与新交互交接单（Codex 专供）
- [remaining-5-icons-ui-handoff.md](planning/ui-handoff/remaining-5-icons-ui-handoff.md) — 剩余 5 枚增量图标纯功能作图交接清单（典籍制书卷 1–3 + 百宝阁 V2 节庆礼盒）
- [season-honor-badges-s3-s10-ui-handoff.md](planning/ui-handoff/season-honor-badges-s3-s10-ui-handoff.md) — 赛季十季永久纪念徽章（S3–S10）作图交接
- [season-team-tournament-v1-ui-handoff.md](planning/ui-handoff/season-team-tournament-v1-ui-handoff.md) — 《群仙问道赛》全服赛季战队锦标赛 — UI 制作与联调交接规格（给 ChatGPT / Codex）
- [season-team-tournament-v2-ui-handoff.md](planning/ui-handoff/season-team-tournament-v2-ui-handoff.md) — 《群仙问道赛》V2 增量 UI 美术与原型制作任务书（直接交给 Codex）
- [season-team-tournament-v3-ui-handoff.md](planning/ui-handoff/season-team-tournament-v3-ui-handoff.md) — 《群仙问道赛》V3+V4 增量 UI 需求清单（模块 D / E / F / G / H / I / J）
- [skill-build-loadout-7slots-ui-handoff.md](planning/ui-handoff/skill-build-loadout-7slots-ui-handoff.md) — 7 套非永久「战法·加点」流派方案槽位 UI 纯功能作图交接单
- [tactical-puzzle-workshop-v1-ui-handoff.md](planning/ui-handoff/tactical-puzzle-workshop-v1-ui-handoff.md) — 「万象残局坊」玩家自创回合残局工坊 V1 纯功能 UI 作图交接单
- [trial-journal-v2-ui-handoff.md](planning/ui-handoff/trial-journal-v2-ui-handoff.md) — 《五行试炼志 V2》UI 功能需求与作图清单
- [trial-journal-v3-ui-handoff.md](planning/ui-handoff/trial-journal-v3-ui-handoff.md) — 《五行试炼志 V3》新增控件（卷四明雷、试炼誓约、好友约战帖）UI 作图交接清单
- [trial-journal-v4-seasonal-badges-ui-handoff.md](planning/ui-handoff/trial-journal-v4-seasonal-badges-ui-handoff.md) — 《五行试炼志 V4》卷三季游奇谈（S2–S10）专属名片印戳作图交接
- [wardrobe-cosmetic-vouchers-ui-handoff.md](planning/ui-handoff/wardrobe-cosmetic-vouchers-ui-handoff.md) — 衣柜外观解锁券（灵宠幻化符 / 技能特效卷）UI 纯功能作图交接清单
- [wardrobe-cosmetics-assets-handoff.md](planning/ui-handoff/wardrobe-cosmetics-assets-handoff.md) — 衣柜外观券、专属技能特效帧条与百宝阁切片纯功能作图交接清单
- [world-map-habitat-ui-handoff.md](planning/ui-handoff/world-map-habitat-ui-handoff.md) — 大世界野外灵宠栖息地 HUD 浮条 UI 美术作图交接清单
- [wuxing-roguelike-realm-v2-ui-handoff.md](planning/ui-handoff/wuxing-roguelike-realm-v2-ui-handoff.md) — 「五行幻境 V2 · 五行奇策轻肉鸽秘境」纯功能 UI 作图交接单

### 技术与架构设计文档(`design/`)

#### 总览与入门

- [ai-development-pipeline.md](design/ai-development-pipeline.md) — AI 开发流程管线第一版
- [ARCH.md](design/ARCH.md) — MMO 服务端架构总览 (ARCH.md)
- [architecture-current-state-vs-gaps-2026-05.md](design/architecture-current-state-vs-gaps-2026-05.md) — 架构现状盘点 vs 缺口清单 (2026-05)
- [capacity-model-hok-scale.md](design/capacity-model-hok-scale.md) — 容量模型：王者荣耀量级（S1 / S2 / S3）推算
- [cross-repo-port-comparison-20261123.md](design/cross-repo-port-comparison-20261123.md) — 双仓双向方案对比与移植设计（`xuanming-server` ↔ `xuanming-server-mmo-cpp`）
- [ecs.md](design/ecs.md) — ECS 设计规则 · [EN](design/ecs_en.md) · [中文](design/ecs_zh.md)
- [ecs-component-access-rules.md](design/ecs-component-access-rules.md) — ECS Component Access Rules
- [ecs-entt-misuse-audit-20261015.md](design/ecs-entt-misuse-audit-20261015.md) — entt 误用审计（2026-10-15）
- [mmo-massive-world-cell-direction.md](design/mmo-massive-world-cell-direction.md) — 万人同屏与大世界：多进程 cell 方向（以后做成实时 MMO 时才实施）
- [onboarding.md](design/onboarding.md) — 开发者上手指南 — MMO Server
- [table-api-reference.md](design/table-api-reference.md) — Configuration Table API Reference · [中文](design/table-api-reference-zh.md)

#### 接入层:网关、gate 与登录

- [account-deletion.md](design/account-deletion.md) — 账号注销与 Apple / Google 客户端登录接入
- [auth-provider-framework.md](design/auth-provider-framework.md) — Auth Provider Framework
- [client-access-band-routing.md](design/client-access-band-routing.md) — 客户端接入的标准形态，与 gate 按号段整体转发给路由服（client-rpc-router 续篇，D51–D64）
- [client-request-idempotency.md](design/client-request-idempotency.md) — 客户端请求幂等键：场景服经济操作的去重账本（随存档落盘）
- [client-request-ordering.md](design/client-request-ordering.md) — 客户端请求按会话保序:路由服水平扩展下的乱序修复(gate 路由 lane)
- [client-rpc-callback.md](design/client-rpc-callback.md) — 客户端请求自带回调:按请求号认领回包,生成类型化调用桩取代每消息 Handler
- [client-rpc-router.md](design/client-rpc-router.md) — 客户端 RPC 路由服(client_rpc_router):gate 唯一的 gRPC 目标
- [client-scene-request-handoff-hold.md](design/client-scene-request-handoff-hold.md) — 换场景节点期间的玩家消息：客户端请求在 gate 暂存并按序重投（场景 lane）
- [disconnect-reconnect-audit-20261020.md](design/disconnect-reconnect-audit-20261020.md) — 断线重连恢复审计（2026-10-20）
- [dual-token-authentication.md](design/dual-token-authentication.md) — Dual Token Authentication Design (Access + Refresh)
- [gate-client-heartbeat.md](design/gate-client-heartbeat.md) — gate 与客户端的连接存活:握手期限、应用层心跳与空闲超时
- [gate-connection-admission-control.md](design/gate-connection-admission-control.md) — gate 连接准入控制：muduo 无条件 accept 的业界解法与本仓落地 (2026-09-03)
- [gate-drain-session-migration.md](design/gate-drain-session-migration.md) — gate 排空时把在线玩家迁到同 zone 的其他 gate
- [gate-load-balancing-design.md](design/gate-load-balancing-design.md) — Gate 负载均衡、票据与重连边界
- [gate-login-rpc-boundary.md](design/gate-login-rpc-boundary.md) — Gate ↔ Login RPC 边界 (2026-05)
- [gate-online-identity.md](design/gate-online-identity.md) — Gate 在线身份：login 认证、gate 持有、签名传递、提交点复核
- [gate-scene-relay-architecture.md](design/gate-scene-relay-architecture.md) — Gate–Scene 连接规模与跨 zone 换 Gate
- [gate_client_high_water_mark.md](design/gate_client_high_water_mark.md) — Gate 客户端 TCP 高水位处理（重要） · [EN](design/gate_client_high_water_mark_en.md) · [中文](design/gate_client_high_water_mark_zh.md)
- [hmac-message-signing.md](design/hmac-message-signing.md) — Per-Message HMAC Signing — Design (todo.md #76)
- [java-gateway-portal-decision.md](design/java-gateway-portal-decision.md) — Java Gateway Portal Decision (2026-04-14)
- [k8s-client-entry.md](design/k8s-client-entry.md) — gate / battle 集群外客户端入口(D76–D93)
- [k8s_gate_exposure_guidance.md](design/k8s_gate_exposure_guidance.md) — K8s Gate Exposure Guidance / K8s gate 暴露方式指南 · [EN](design/k8s_gate_exposure_guidance_en.md) · [中文](design/k8s_gate_exposure_guidance_zh.md)
- [login-node-stateless-no-affinity.md](design/login-node-stateless-no-affinity.md) — Login Node: Stateless, No Session Affinity
- [login-queue-2026-05.md](design/login-queue-2026-05.md) — Login Queue (AssignGate Real Queue) — 2026-05
- [minigame-websocket-gate.md](design/minigame-websocket-gate.md) — 小游戏客户端经 WebSocket 连接 gate 与 battle(W1–W11)
- [official-passport-registration.md](design/official-passport-registration.md) — 官方通行证与账号注册接入设计（Casdoor OIDC）
- [open-server-rate-limit-design.md](design/open-server-rate-limit-design.md) — 开服登录削峰与排队入口
- [player-connection-lost-hold.md](design/player-connection-lost-hold.md) — 玩家断线保留与短重连回原处
- [player-locator-gate-session-index.md](design/player-locator-gate-session-index.md) — player_locator 会话对账:按 gate 实例建会话索引(2026-10-18)
- [player_login_flow.md](design/player_login_flow.md) — 玩家登录/断线/重连/替换登录/超时清理 — 最终态事件流 · [EN](design/player_login_flow_en.md) · [中文](design/player_login_flow_zh.md)
- [real-name-anti-addiction.md](design/real-name-anti-addiction.md) — 实名认证与未成年人防沉迷
- [serverlist-static-publish-2026-05.md](design/serverlist-static-publish-2026-05.md) — 区服列表：现行 Gateway 接口与静态发布提案
- [third-party-login-end-to-end-design.md](design/third-party-login-end-to-end-design.md) — QQ / 微信第三方登录端到端联调设计
- [zone-full-handling.md](design/zone-full-handling.md) — 区服满员处理（保留选区）

#### 场景、AOI 与分线

- [afk-detection-design.md](design/afk-detection-design.md) — AFK (挂机) Detection Design
- [agones-scene-node-high-density.md](design/agones-scene-node-high-density.md) — Agones 管理 Scene Node(高密度 GameServer)
- [aoi-directed-interest.md](design/aoi-directed-interest.md) — AOI 单向关注与范围外同步
- [aoi_priority_design.md](design/aoi_priority_design.md) — AOI Priority, Capacity & Visibility Design · [EN](design/aoi_priority_design_en.md) · [中文](design/aoi_priority_design_zh.md)
- [biyuan-water-palace-scene5-nav-20261123.md](design/biyuan-water-palace-scene5-nav-20261123.md) — 碧渊水宫本体（`biyuan-water-palace` / 场景 5）服务端导航与配表接入设计方案
- [broadcast-message-size-analysis.md](design/broadcast-message-size-analysis.md) — BroadcastToPlayers 消息体积分析
- [cross_scene_player_messaging.md](design/cross_scene_player_messaging.md) — Cross-Scene Player Messaging (跨场景玩家消息投递) · [EN](design/cross_scene_player_messaging_en.md) · [中文](design/cross_scene_player_messaging_zh.md)
- [enter-scene-zone-routing.md](design/enter-scene-zone-routing.md) — EnterScene 选区路由设计
- [minigame-remote-map-streaming-and-scene-gating.md](design/minigame-remote-map-streaming-and-scene-gating.md) — 小游戏与 App 双形态远程地图流式加载、CDN 分发与服务端切图门禁设计
- [nav-spawn-fix-2026-09-05.md](design/nav-spawn-fix-2026-09-05.md) — 客户端/服务端导航数据、出生点与位置纠正契约
- [pc-original-static-backgrounds-20261123.md](design/pc-original-static-backgrounds-20261123.md) — 端游原图静态背景服务端核实与双端 ID 对账设计（2026-11-23）
- [qinglan-town-scene4-nav-20261128.md](design/qinglan-town-scene4-nav-20261128.md) — 青岚镇（`qinglan-town` / 场景 4）双版服务端导航与联机配表接入设计方案
- [replace-legacy-current-maps-with-qdao-nav-20261124.md](design/replace-legacy-current-maps-with-qdao-nav-20261124.md) — 退役旧版 12.5 GB 三图（`CurrentMaps20261009`）、接通八景岛/月汐湾双端导航与主城临时替代方案
- [scene-actor-state-sync-and-client-hfsm-boundary.md](design/scene-actor-state-sync-and-client-hfsm-boundary.md) — 主角状态互斥即时同步与客户端 UnityHFSM 接入边界
- [scene-creation-architecture.md](design/scene-creation-architecture.md) — Scene Creation Architecture
- [scene-enter-chain-residuals.md](design/scene-enter-chain-residuals.md) — 进场链余项 a–e:踢线、离场、落点、释放与断线上报的身份栅栏
- [scene-enter-session-fence.md](design/scene-enter-session-fence.md) — 入场会话栅栏:登录代次(login_generation)
- [scene-external-data-views.md](design/scene-external-data-views.md) — 跨服务数据副本：按需缓存、版本视图与 C++ 协程边界
- [scene-navmesh-pipeline.md](design/scene-navmesh-pipeline.md) — 场景导航网格管线(Recast 烘焙 + 服务器寻路阻挡校验)
- [scene-node-loss-player-recovery.md](design/scene-node-loss-player-recovery.md) — 场景进程没了，上面的玩家怎么自动回来
- [scene-node-ownership-reconcile.md](design/scene-node-ownership-reconcile.md) — scene 节点的场景归属对账(缺口清单第 33 条)
- [scene-node-planned-drain.md](design/scene-node-planned-drain.md) — scene 节点计划排空：重启、缩容、滚动升级时把玩家搬到别的节点（2026-11-11）
- [scene-node-threading-model.md](design/scene-node-threading-model.md) — Scene Node 线程归属、帧循环与停机
- [scene-owner-reentry-barrier.md](design/scene-owner-reentry-barrier.md) — 场景所有权：再入屏障与 owner_epoch
- [scene-switch-release-design.md](design/scene-switch-release-design.md) — SceneManager跨节点切场景释放玩家方案选型
- [team-follow-server-trail.md](design/team-follow-server-trail.md) — 组队跟随:服务器沿队长轨迹驱动队员(2026-11-06 服务端源码已写;2026-11-10 补入场后补推、客户端已写,补跨节点与离线托管的跨场景跟随;均未编译未测试)
- [world-channel-autoscale.md](design/world-channel-autoscale.md) — 按人数自动扩缩容:大世界频道 / gate / Scene Node 进程
- [world-channel-placement-generation.md](design/world-channel-placement-generation.md) — 世界频道的放置代次
- [world-channel-switch.md](design/world-channel-switch.md) — 玩家主动切线(分线列表 + 选线切换)
- [world-channel-system.md](design/world-channel-system.md) — 主世界场景分线系统 (Main World Scene Lines)

#### 战斗与匹配技术架构

- [battle-balance-round3-engine.md](design/battle-balance-round3-engine.md) — 第三轮战斗规则的工程实现（2026-12-21）
- [battle-balance-round4-engine.md](design/battle-balance-round4-engine.md) — 第四轮战斗平衡的工程实现（2026-12-22）
- [battle-instance-loss-early-abort.md](design/battle-instance-loss-early-abort.md) — 战斗进程失效的提前作废与作废通知
- [battle-item-reservation.md](design/battle-item-reservation.md) — 战斗道具预留(两阶段:先预留,再扣减或作废)
- [battle-overflow-mail.md](design/battle-overflow-mail.md) — 战斗掉落两包都放不下时改投邮件
- [battle-report-replay.md](design/battle-report-replay.md) — 回合制战斗战报回放
- [battle-result-recovery.md](design/battle-result-recovery.md) — 战斗结果重登恢复:近期战斗结果
- [battle-script.md](design/battle-script.md) — 战斗剧本(battle script)
- [battle-skill-cast-verdict.md](design/battle-skill-cast-verdict.md) — 战斗技能可施放判定与技能面板展示（单一判定链 + 服务端逐技能禁用原因）
- [battle-spectate-tiered-fanout.md](design/battle-spectate-tiered-fanout.md) — 观战分级扩容：直连席 → gate 中继 → 全服广播
- [battle-transport-decision.md](design/battle-transport-decision.md) — battle 节点传输选型定谳(gRPC vs muduo TCP RPC vs Go)
- [configurable-templates.md](design/configurable-templates.md) — 战斗策略 / 活动 / 玩法模板可配置化（含玩家自定义模板）
- [global-match-hierarchical-pools.md](design/global-match-hierarchical-pools.md) — 全服匹配：按模板分池、逐级扩大范围、每池单写者
- [pve-humanlike-ai-and-slow-brain.md](design/pve-humanlike-ai-and-slow-brain.md) — 回合制 PvE 类玩家策略引擎与异步 LLM 慢脑导演设计
- [pve-team-size-matching.md](design/pve-team-size-matching.md) — PVE 人数档匹配:人越多怪越多
- [session-extractability-mmo-slg.md](design/session-extractability-mmo-slg.md) — 「战斗抽出去」这套做法能套到哪些玩法:MOBA / MMO / SLG 定谳
- [team-backfill-matching.md](design/team-backfill-matching.md) — 队伍补位匹配(已组好的队伍进人数档队列凑满 N 人)
- [turn-based-battle-server.md](design/turn-based-battle-server.md) — 回合制战斗服设计(turn-based battle server)
- [turn-battle-gap-closure.md](design/turn-battle-gap-closure.md) — 回合制战斗缺口收口 G1–G9(2026-09-17)

#### 业务服务与后台技术设计

- [activity_maintenance_auto_shift.md](design/activity_maintenance_auto_shift.md) — 活动遇停服自动顺延设计
- [admin-identity-and-dual-control.md](design/admin-identity-and-dual-control.md) — 后台管理员身份与高风险动作双人复核
- [afk-monthly-card.md](design/afk-monthly-card.md) — 挂机月卡:获得、开通与权益落库
- [bag-instance-layout-split.md](design/bag-instance-layout-split.md) — 背包:物品实例层 / 容器布局层拆分 (2026-08-27)
- [bag-rollback-feasibility-analysis.md](design/bag-rollback-feasibility-analysis.md) — Bag 回档可行性分析(per-service rollback)
- [bag-rule-policy-layering.md](design/bag-rule-policy-layering.md) — 背包:玩法规则的策略化分层 (2026-09-01)
- [bag-service-srp-refactor.md](design/bag-service-srp-refactor.md) — Bag → BagService SRP Refactor (2026-03-26) · [EN](design/bag-service-srp-refactor_en.md) · [中文](design/bag-service-srp-refactor_zh.md)
- [character-appearance-identity.md](design/character-appearance-identity.md) — 人物外观身份链
- [chat-sensitive-word-filter.md](design/chat-sensitive-word-filter.md) — Chat Sensitive-Word Filter — Design (todo.md #68)
- [chat-world-channel-fanout.md](design/chat-world-channel-fanout.md) — 世界频道:每副本近窗快照与推送扇出
- [class-skills.md](design/class-skills.md) — 四职业技能(class skills)服务端设计
- [equipment-attributes.md](design/equipment-attributes.md) — 装备属性系统(问道式:基础属性 + 蓝/粉/黄随机属性)
- [equipment-eight-slot-implementation.md](design/equipment-eight-slot-implementation.md) — 八部位装备：代码接入与验证
- [equipment-enhance-inlay.md](design/equipment-enhance-inlay.md) — 装备强化与镶嵌(装备属性系统二期)
- [exploit_loss_prevention.md](design/exploit_loss_prevention.md) — Exploit & Loss Prevention Systems (漏洞止损与回收系统) · [EN](design/exploit_loss_prevention_en.md) · [中文](design/exploit_loss_prevention_zh.md)
- [friend-client-spec-20260920.md](design/friend-client-spec-20260920.md) — friend 客户端任务规格(Unity,2026-09-20)
- [friend-persistence-architecture.md](design/friend-persistence-architecture.md) — Friend Service Persistence Architecture
- [friend-port-20260918.md](design/friend-port-20260918.md) — friend:移植为全局服务 + 客户端经路由服可达
- [guild-actor-architecture.md](design/guild-actor-architecture.md) — Guild 存储架构现状与 Actor 历史提案
- [guild-zone-client-access.md](design/guild-zone-client-access.md) — 公会:按 zone 隔离的客户端接入
- [guild_friend_service_notes_zh.md](design/guild_friend_service_notes_zh.md) — 公会与好友服务实现笔记
- [guild_ranking_architecture.md](design/guild_ranking_architecture.md) — 帮会排行榜架构 · [EN](design/guild_ranking_architecture_en.md) · [中文](design/guild_ranking_architecture_zh.md)
- [jeecg-gm-administration.md](design/jeecg-gm-administration.md) — 独立 JeecgBoot GM 管理系统
- [jubaozhai-market.md](design/jubaozhai-market.md) — 聚宝斋(玩家间人民币寄售交易)设计 — 2026-09-14
- [jubaozhai-rmb-consignment-plan.md](design/jubaozhai-rmb-consignment-plan.md) — 聚宝斋人民币寄售：买卖主流程分步计划（D-17 mall 路线）
- [leaderboard-system.md](design/leaderboard-system.md) — 排行榜(leaderboard / rank)v1 设计
- [mail-system.md](design/mail-system.md) — mail(邮件)M1:全局服务 + 系统邮件 / 定向邮件 + 领取短路
- [mall-administration.md](design/mall-administration.md) — 商城后台的受限经济命令
- [mystery-merchant.md](design/mystery-merchant.md) — 神秘商人(定时随机落线的折扣 NPC)
- [payment-recharge.md](design/payment-recharge.md) — 真钱充值设计(苹果 IAP / Google Play / 国内安卓 / 小游戏)
- [player-attribute-allocation.md](design/player-attribute-allocation.md) — 角色属性加点系统
- [player-features-ui.md](design/player-features-ui.md) — 背包、任务、活动客户端读取接口
- [player-pet.md](design/player-pet.md) — 宝宝(宠物)系统 —— 核心线
- [rename-and-content-safety.md](design/rename-and-content-safety.md) — 改名(角色 / 帮会)与内容安全
- [stall-system.md](design/stall-system.md) — 摆摊系统设计(草案)
- [team-system.md](design/team-system.md) — 组队系统设计(team-in-match)

#### 玩家数据与存储

- [account-role-authority.md](design/account-role-authority.md) — 账号角色目录的全局 SQL 权威
- [assetop-redelivery-sharding-20261110.md](design/assetop-redelivery-sharding-20261110.md) — 资产指令重投与终局发件箱按玩家分片(2026-11-10)
- [async-load-disconnect-reconnect-race.md](design/async-load-disconnect-reconnect-race.md) — 异步加载竞态：Redis 加载期间的断线与重连
- [audit-pipeline-horizontal-scale-20261106.md](design/audit-pipeline-horizontal-scale-20261106.md) — 审计流水链路的水平扩展(缺口清单第 15 条,2026-11-06)
- [data-consistency-guarantee-map-20261020.md](design/data-consistency-guarantee-map-20261020.md) — 数据一致性等级核对（2026-10-20）
- [data-overwrite-rollback-audit-20261018.md](design/data-overwrite-rollback-audit-20261018.md) — 全仓数据问题与覆盖回档审计（2026-10-18）
- [data-overwrite-rollback-audit-r2-20261019.md](design/data-overwrite-rollback-audit-r2-20261019.md) — 全仓数据问题与覆盖回档审计·第二轮（2026-10-19）
- [data-service-breaker-per-logical-db.md](design/data-service-breaker-per-logical-db.md) — data_service 的熔断:服务端从按方法改成按逻辑库,调用方关掉按方法的客户端熔断
- [data_service_role_and_scope.md](design/data_service_role_and_scope.md) — data_service 定位与边界
- [db-consumer-group-per-zone.md](design/db-consumer-group-per-zone.md) — go/db 存盘消费组按 zone 拆分与不停服交接
- [db-retry-owner-routing.md](design/db-retry-owner-routing.md) — go/db 重试只交给分区属主（④）与 Kafka 源入队的落盘确认（WAITAOF）
- [db-service-root-credentials.md](design/db-service-root-credentials.md) — go/db 的 MySQL 凭据与建库边界
- [db-task-delivery-and-retention.md](design/db-task-delivery-and-retention.md) — scene DBTask 投递失败后的重存与 db_task 保留期 / Kafka 盘预算（S5）
- [db-task-kafka-partition-contract.md](design/db-task-kafka-partition-contract.md) — DB Task Kafka 分区不可变契约
- [db-task-pipeline-bottlenecks.md](design/db-task-pipeline-bottlenecks.md) — 玩家存盘管线(go/db)的瓶颈、不停服转移与修复计划
- [db-task-store-unavailable-deferral.md](design/db-task-store-unavailable-deferral.md) — go/db 存盘任务：存储不可用时延后、不进死信（L-04）设计评审稿
- [db-write-fencing-mysql.md](design/db-write-fencing-mysql.md) — 玩家存盘 MySQL 条件写（围栏）：go/db、C++、proto、schema 详细设计
- [db_write_behind_dirty_flag_race.md](design/db_write_behind_dirty_flag_race.md) — DB Write-Behind 脏标记方案竞态分析 · [EN](design/db_write_behind_dirty_flag_race_en.md) · [中文](design/db_write_behind_dirty_flag_race_zh.md)
- [db_zone_isolation.md](design/db_zone_isolation.md) — DB Zone Isolation (2026-04-11)
- [global-data-layer-tidb-decision.md](design/global-data-layer-tidb-decision.md) — 全区全服数据层 + TiDB 架构决策
- [horizontal-scale-logical-db.md](design/horizontal-scale-logical-db.md) — 全层水平扩展:逻辑库自治、角色护栏、目录分片、不停服迁移、多地域
- [landing-recovery-sync-digest.md](design/landing-recovery-sync-digest.md) — 落地恢复：按域版本摘要、场景侧待办唤醒与超窗处置（2026-10-14）
- [launch-irreversible-parameters.md](design/launch-irreversible-parameters.md) — 上线后改不了的参数总表
- [mixed-version-persist-field-protection.md](design/mixed-version-persist-field-protection.md) — 新旧版本混跑时的玩家持久字段保护
- [new-player-first-enter-no-cold-read.md](design/new-player-first-enter-no-cold-read.md) — 新号首次进场免冷读:建角时写入 PlayerAllData 种子
- [player-async-save-loss-windows.md](design/player-async-save-loss-windows.md) — 玩家异步存盘：已修复问题、剩余丢失窗口与修复任务
- [player-audit-outbox.md](design/player-audit-outbox.md) — 玩家审计发件箱:审计流水与快照随存盘提交(断线重连 R13)
- [player-data-capacity-and-slimming-audit.md](design/player-data-capacity-and-slimming-audit.md) — 玩家满数据容量核算、全库存储审计与瘦身设计清单
- [player-data-tidb-scaling-plan.md](design/player-data-tidb-scaling-plan.md) — 玩家数据只存 TiDB 与全链路水平扩展:总体方案
- [player-inbox-service.md](design/player-inbox-service.md) — 玩家持久收件箱服务（player_inbox）设计
- [player-route-mapping-durability-proposal.md](design/player-route-mapping-durability-proposal.md) — 玩家归属与落点映射持久化:目录库是唯一真源,读写直连 TiDB(现行设计见 §15、§16;均未编译、未验证)
- [player-save-direct-commit.md](design/player-save-direct-commit.md) — 存盘直接提交 TiDB:落码规格
- [player-storage-placement.md](design/player-storage-placement.md) — 玩家存储落点(Placement):归属与存储拆分、单玩家搬库、Phase 2 全局库
- [player_live_data_export_runbook.md](design/player_live_data_export_runbook.md) — 玩家线上数据下线导出操作记录
- [proto-compare-dirty-save.md](design/proto-compare-dirty-save.md) — Proto-Compare-Driven Dirty Save — Design (todo.md #204 + #226)
- [realtime-cooldown-buff-persistence.md](design/realtime-cooldown-buff-persistence.md) — 实时技能冷却与 Buff 跨重登保留
- [redis-async-client-retry-fix.md](design/redis-async-client-retry-fix.md) — Redis 异步客户端重试、重连与生命周期
- [redis-cluster-all-domains-20261110.md](design/redis-cluster-all-domains-20261110.md) — 全部 Redis 上 Cluster:控制集群与各用途的分片设计(2026-11-10)
- [redis-player-store-cluster.md](design/redis-player-store-cluster.md) — 玩家态 Redis 集群化：物理水平扩展设计
- [reliable-player-inbox-20261014.md](design/reliable-player-inbox-20261014.md) — 重要玩家消息：持久收件箱、拉取恢复与迁移围栏（2026-10-14）
- [tidb-phase1-and-launch-readiness.md](design/tidb-phase1-and-launch-readiness.md) — TiDB Phase 1 设计与实施清单（含开服准备）
- [writer-roster-exhaustion-20261106.md](design/writer-roster-exhaustion-20261106.md) — 写者名册会用完、死写者会堆积(缺口清单第 22 条,2026-11-06)
- [zone-redis-regression-guard-20261022.md](design/zone-redis-regression-guard-20261022.md) — zone Redis 回退防护：「Redis 回退一族」6 条 low 的合并设计

#### 跨服、合服与回档

- [cross-server-currency-auth.md](design/cross-server-currency-auth.md) — Cross-Server Currency Deduction Authorization — Design (todo.md #207)
- [cross-server-rollback-gap-fixes.md](design/cross-server-rollback-gap-fixes.md) — 跨服回档 — 差距修复方案
- [cross-server-rollback-merge-audit.md](design/cross-server-rollback-merge-audit.md) — 跨服 / 回档 / 合服 — 现状盘点与差距分析
- [cross-zone-matchmaking.md](design/cross-zone-matchmaking.md) — 全服跨 Zone 匹配(Cross-Zone Matchmaking)
- [cross-zone-readiness-audit.md](design/cross-zone-readiness-audit.md) — 跨 Zone 就绪审计(Cross-Zone Readiness Audit)
- [cross-zone-scene-travel.md](design/cross-zone-scene-travel.md) — 跨 zone 场景传送(玩家去别的 zone 的地图游玩)
- [cross_server_architecture_principle.md](design/cross_server_architecture_principle.md) — MMO 跨服架构（全局设计文档） · [EN](design/cross_server_architecture_principle_en.md) · [中文](design/cross_server_architecture_principle_zh.md)
- [merge-zone-overhaul-20260908.md](design/merge-zone-overhaul-20260908.md) — 合服（merge_zone）链路整改 —— 全部修复与验证记录（2026-09-08）
- [microservice-zone-contract-20260914.md](design/microservice-zone-contract-20260914.md) — Go 微服务接入 zone 体系的契约 v1(首个落地:chat)
- [mmo_cross_server_architecture.md](design/mmo_cross_server_architecture.md) — MMO Cross-Server Architecture Design (Complete Reference) · [EN](design/mmo_cross_server_architecture_en.md) · [中文](design/mmo_cross_server_architecture_zh.md)
- [server-merge-gap-fixes.md](design/server-merge-gap-fixes.md) — 合服 — 差距修复方案
- [server_merge_design.md](design/server_merge_design.md) — 合服(Server Merge)设计文档
- [single_player_rollback.md](design/single_player_rollback.md) — Single-Player Rollback (单人回档) — MMO/MOBA Microservice Architecture · [EN](design/single_player_rollback_en.md) · [中文](design/single_player_rollback_zh.md)
- [zone_data_rollback.md](design/zone_data_rollback.md) — Zone 数据回档方案 · [EN](design/zone_data_rollback_en.md) · [中文](design/zone_data_rollback_zh.md)
- [zone_data_rollback_discard_tool.md](design/zone_data_rollback_discard_tool.md) — 整 zone 回档清理工具 zone_rollback_discard 设计（R9）

#### ID、节点身份与寻址

- [control-plane-topic-partitioning-20260908.md](design/control-plane-topic-partitioning-20260908.md) — 控制面命令 topic:从"一节点一 topic"改为"固定分区 + 按 node_id 取模寻址"
- [control-plane-zone-scoping-20261105.md](design/control-plane-zone-scoping-20261105.md) — 控制面按 zone 化与控制域 Redis 按 zone 分片(2026-11-05)
- [id-routing-session-status-20260909.md](design/id-routing-session-status-20260909.md) — ID / 寻址改造 —— 会话总结与遗留清单(2026-09-09)
- [linearizable-owner-authority.md](design/linearizable-owner-authority.md) — 线性一致 SQL 玩家归属权威与重连状态机设计（`go/shared/ownerauthority`）
- [location-release-binding.md](design/location-release-binding.md) — 删 location 绑定"持有者已释放"(审计 §2.1 修复)
- [node-id-overhaul-changelog-20260908.md](design/node-id-overhaul-changelog-20260908.md) — ID 与寻址身份改造 —— 逐文件改动说明(2026-09-08 最终版)
- [node-id-overhaul-plan-20260908.md](design/node-id-overhaul-plan-20260908.md) — Node ID / 永久 ID 改造方案(2026-09-08 草案,未落码)
- [node-id-overhaul-qa-20260908.md](design/node-id-overhaul-qa-20260908.md) — Node ID 改造 —— 问答全记录与改动细节(2026-09-08)
- [node-lifecycle-elasticity-release-20261023.md](design/node-lifecycle-elasticity-release-20261023.md) — 全类型节点：平滑停机、水平扩展与灰度／金丝雀发布需求
- [node-removal-grace-period.md](design/node-removal-grace-period.md) — Node Removal Grace Period (Consumer-side)
- [node_id_conflict_design.md](design/node_id_conflict_design.md) — Node ID 冲突处理设计（重要架构决策） · [EN](design/node_id_conflict_design_en.md) · [中文](design/node_id_conflict_design_zh.md)
- [region-cell-routing-alignment.md](design/region-cell-routing-alignment.md) — Region → Cell 确定性蜂窝路由对齐设计（`go/shared/cellroute`）
- [routing-identity-audit-20260908.md](design/routing-identity-audit-20260908.md) — 路由身份(routing node_id)对抗审计 —— 结论与修复清单(2026-09-08)
- [snowflake-guard-and-node-conflict.md](design/snowflake-guard-and-node-conflict.md) — SnowFlake Guard & Node ID Conflict Handling
- [snowflake-id-allocation.md](design/snowflake-id-allocation.md) — SnowFlake ID Allocation
- [snowflake-node-id-lease-recycling.md](design/snowflake-node-id-lease-recycling.md) — SnowFlake Node ID Lease-Based Recycling

#### 基础设施与中间件

- [alert-reading-freshness.md](design/alert-reading-freshness.md) — 告警读的数停更了，怎么发现
- [connection-fanout-subsetting-20261106.md](design/connection-fanout-subsetting-20261106.md) — 连接与发现扇出:路由服确定性子集、每类节点只发现自己用到的(2026-11-06)
- [distributed-tracing.md](design/distributed-tracing.md) — 分布式日志关联与链路追踪（todo.md #152）
- [error-reporting.md](design/error-reporting.md) — Error Aggregation & Reporting — Design (todo.md #250)
- [go-zero-rpc-timeout-fix.md](design/go-zero-rpc-timeout-fix.md) — go-zero RPC Client Timeout Fix
- [grpc-muduo-transport.md](design/grpc-muduo-transport.md) — C++ gRPC 传输改由 muduo 驱动(nghttp2 + 自有 gRPC 调用语义)
- [hashed-timing-wheel.md](design/hashed-timing-wheel.md) — Hashed Timing Wheel
- [infra-reconnect-overview.md](design/infra-reconnect-overview.md) — 断线重连：处理原则与各服务现状
- [kafka-bound-consumer-group.md](design/kafka-bound-consumer-group.md) — Kafka 消费组 owner(BoundConsumerGroup):再均衡、暂时失败、死信与排空收据
- [kafka-topic-retention-strategy.md](design/kafka-topic-retention-strategy.md) — Kafka topic 保留与耐久策略
- [muduo-rpc-channel.md](design/muduo-rpc-channel.md) — 节点间 muduo RPC:每次调用的回调、延后回包与完整的完成语义(RpcChannel 改造)
- [muduo-timer-cancellation-hazards.md](design/muduo-timer-cancellation-hazards.md) — muduo 定时器取消语义与野引用
- [no-single-node-horizontal-scaling-20261001.md](design/no-single-node-horizontal-scaling-20261001.md) — 消除单节点:所有服务都能水平扩展(2026-10-01)
- [player-handler-deferred-reply.md](design/player-handler-deferred-reply.md) — 玩家级 handler 延后完成(PlayerCallContext)
- [rpc-kill-switch.md](design/rpc-kill-switch.md) — RPC 热关停：节点 / 服务 / 方法三级（C++ 与 Go 同一套）
- [shared-redis-split-by-purpose.md](design/shared-redis-split-by-purpose.md) — 共享 Redis 按用途拆实例(G4a 设计稿,历史稿)
- [thread-count-monitoring.md](design/thread-count-monitoring.md) — Thread Count Monitoring & Control per Process · [EN](design/thread-count-monitoring_en.md) · [中文](design/thread-count-monitoring_zh.md)
- [traffic-statistics-design.md](design/traffic-statistics-design.md) — Traffic Statistics Design

#### 协议与配表工具链

- [config-table-hot-reload.md](design/config-table-hot-reload.md) — 配置表热更：表包、轨道指针与进程内整批切换（2026-11-20）
- [excel-6row-header-format.md](design/excel-6row-header-format.md) — 配置表格式说明入口（旧六行表头已停用） · [EN](design/excel-6row-header-format_en.md) · [中文](design/excel-6row-header-format_zh.md)
- [generated-table-header-decoupling-plan.md](design/generated-table-header-decoupling-plan.md) — 交接：mmorpg 导表器生成头文件解耦（①exprtk ②FK声明化 ③muduo）
- [hardcoded-config-to-tables.md](design/hardcoded-config-to-tables.md) — 写死在代码里的数挪进配置表
- [published-contract-compatibility-20261017.md](design/published-contract-compatibility-20261017.md) — 两套已发布客户端契约的合并兼容方案
- [tip-code-axis.md](design/tip-code-axis.md) — tip 码轴：段是发号器的输入

#### 构建、部署与发布

- [cpp_image_optimization.md](design/cpp_image_optimization.md) — C++ Docker Image Optimization & Split Debug Symbols · [EN](design/cpp_image_optimization_en.md) · [中文](design/cpp_image_optimization_zh.md)
- [docker_k8s_build_deploy.md](design/docker_k8s_build_deploy.md) — Docker & K8s Build/Deploy Guide (Windows) · [EN](design/docker_k8s_build_deploy_en.md) · [中文](design/docker_k8s_build_deploy_zh.md)
- [gateway-k8s-deployment.md](design/gateway-k8s-deployment.md) — Gateway Service Notes
- [gateway-zone-health-publish-20261111.md](design/gateway-zone-health-publish-20261111.md) — 网关区服健康:每 zone 发布汇总记录,网关只读汇总(2026-11-11)
- [release-packaging-standard-20260914.md](design/release-packaging-standard-20260914.md) — 服务端发布打包标准(对标 luyuan-go/xuanming-server)
- [release-track-gray-canary.md](design/release-track-gray-canary.md) — 发布轨道：灰度与金丝雀发布设计（2026-11-05）
- [rolling-update-restart-resilience-tests.md](design/rolling-update-restart-resilience-tests.md) — Rolling Update & Node Restart Resilience Tests
- [vs2026_cross_machine_compatibility.md](design/vs2026_cross_machine_compatibility.md) — VS2026 跨电脑兼容性维护记录 · [EN](design/vs2026_cross_machine_compatibility_en.md) · [中文](design/vs2026_cross_machine_compatibility_zh.md)
- [workload-secrets-via-k8s-secret.md](design/workload-secrets-via-k8s-secret.md) — 工作负载密钥只放 K8s Secret(2026-11-10)

#### 测试与机器人

- [data-consistency-stress-testing.md](design/data-consistency-stress-testing.md) — Player-Data Consistency: Stress Testing & Verification
- [login-test-anti-stuck-system.md](design/login-test-anti-stuck-system.md) — 登录回归套件与超时检测
- [robot-login-test-scenarios.md](design/robot-login-test-scenarios.md) — Robot Login Test Scenarios

#### 移植记录

- [xuanming-port-decisions-20260910.md](design/xuanming-port-decisions-20260910.md) — 玄冥移植:开工前决策记录(2026-09-10)
- [xuanming-port-feasibility-20260902.md](design/xuanming-port-feasibility-20260902.md) — XuanMing-Server → mmorpg/go 移植可行性定谳（2026-09-02）

#### 未分类

- [actor-isolation-review-20261127.md](design/actor-isolation-review-20261127.md) — Actor 隔离改造（2026-11-27 Gemini 批次）审阅结论
- [afk-offline-hosted-battle.md](design/afk-offline-hosted-battle.md) — 挂机月卡离线托管参战（问道式离线托管）
- [approach-pathfinding-nearest-walkable.md](design/approach-pathfinding-nearest-walkable.md) — 阻挡点贴近寻路（Approach Pathfinding）技术设计方案
- [batch-5maps-bajing-palace-tombf3-beihai-08200-nav-20261129.md](design/batch-5maps-bajing-palace-tombf3-beihai-08200-nav-20261129.md) — 五张双节高清地图（2 八景岛 / 16 宫观阶台 / 22 轩辕坟三层 / 23 北海沙滩 / 8200 地图 08200）四仓全量接入与严格导航设计
- [batch-7-maps-integration-20261130.md](design/batch-7-maps-integration-20261130.md) — 七张高清地图四仓全量接入与严格导航设计（2026-11-30，配表 v130）
- [batch-all-remaining-maps-20261202.md](design/batch-all-remaining-maps-20261202.md) — 全量剩余地图收口与 18 张高清升级全仓接入设计（`v138`，共 54 张在线大世界地图）
- [batch-eight-maps-integration-20261201.md](design/batch-eight-maps-integration-20261201.md) — 2026-12-01 九图核验与八张双节地图全链路接入设计（归元城/02000/04000/06000/11005/24000/太玄道观/60000）
- [batch-maps-11-14-19000-nav-20261129.md](design/batch-maps-11-14-19000-nav-20261129.md) — 2026-11-29 五张双节高清地图（11 轩辕坟二层 / 12 荷风水榭 / 13 玄潮泽 / 14 听竹里 / 19000）客户端 144 切片扩容、Alpha 保留与四仓严格导航设计
- [batch-six-maps-integration-20261202.md](design/batch-six-maps-integration-20261202.md) — 六张新交付节庆地图全仓接入设计（11000 / 五龙窟 28 / 01000 / 50001 / 凤凰山 29 / 40140）
- [classics-pure-q-roles-and-pets-integration.md](design/classics-pure-q-roles-and-pets-integration.md) — 名著纯 Q 版可玩角色（Unity 2D 骨骼 30fps）与 10 只灵宠全链路双端接入设计
- [cpp-linux-unit-test-ci.md](design/cpp-linux-unit-test-ci.md) — C++ gtest 接进 Linux CI
- [cpp-node-fd-exhaustion-handling.md](design/cpp-node-fd-exhaustion-handling.md) — C++ 节点文件描述符耗尽的处置：启动门槛、用量告警、accept 降级与崩溃原因可见 (2026-11-26)
- [craft-proxy-offline-and-support-enhance.md](design/craft-proxy-offline-and-support-enhance.md) — 跨节点/离线名匠代打与控辅强化公平受益设计
- [craft-proxy-reputation-digest-and-hot-ranking.md](design/craft-proxy-reputation-digest-and-hot-ranking.md) — 离线名匠口碑雅号异步回账、营业战报与西市极品热榜设计方案
- [cross-repo-port-batch4-20261127.md](design/cross-repo-port-batch4-20261127.md) — 双仓双向方案对比与移植设计 Batch 4（`xuanming-server` ↔ `xuanming-server-mmo-cpp`）
- [cross-repo-port-batch5-20261127.md](design/cross-repo-port-batch5-20261127.md) — 双仓双向方案对比与移植设计 Batch 5（`xuanming-server` ↔ `xuanming-server-mmo-cpp`）
- [cross-repo-port-batch6-20261127.md](design/cross-repo-port-batch6-20261127.md) — 双仓双向方案对比与移植设计 Batch 6（`xuanming-server` ↔ `xuanming-server-mmo-cpp`）
- [cross-repo-port-batch7-20261128.md](design/cross-repo-port-batch7-20261128.md) — 跨仓库方案对比与第七批双向移植设计（Batch 7 — 2026-11-28）
- [data-service-startup-isolation.md](design/data-service-startup-isolation.md) — data_service 启动期故障隔离:一个 SQL 集群连不上时照样启动
- [fair-monetization-v2-asset-seams.md](design/fair-monetization-v2-asset-seams.md) — 公平商业化 V2 的三处扣真实灵石接缝：帮徽买断、好友赠礼、Steam DLC
- [go-error-text-english.md](design/go-error-text-english.md) — Go 错误值文案英文化：口径、改法与核查流程
- [go-format-gate.md](design/go-format-gate.md) — Go 排版门禁（gofmt）
- [growth-underdog-deeplink-and-coldstart-v1.md](design/growth-underdog-deeplink-and-coldstart-v1.md) — 拉新与防流失三大产品小闭环技术设计（V1）：以弱胜强 A+C · 小游戏分享直达 · 冷启动防鬼服
- [guideng-market-scene9-and-map19003-nav-20261128.md](design/guideng-market-scene9-and-map19003-nav-20261128.md) — 桂灯集（`guideng-market` / 场景 9）、地图 19003（`map19003` / 场景 19003）与碧渊水宫 `v2` 四仓导航接入设计方案
- [hd4x-batch-and-legacy-cleanup-20261203.md](design/hd4x-batch-and-legacy-cleanup-20261203.md) — 高清双节地图批次收口（28/16/8100/30/1007/15000/23/23007/4000）与四仓旧小尺寸像素地图清理设计
- [hd4x-remaining8-and-new-scenes-20261204.md](design/hd4x-remaining8-and-new-scenes-20261204.md) — 剩余 8 张高清地图收口、新场景 `31`/`7000` 登记与全仓旧版清理设计（`v146`，共 55 张在线大世界地图）
- [localization-ui-text-system.md](design/localization-ui-text-system.md) — 客户端多语言文案表与 UI 取词接口技术设计方案
- [luting-ferry-v003-integration-20261204.md](design/luting-ferry-v003-integration-20261204.md) — 鹭汀渡 V3（场景 32）四仓全链路接入与 map17 轩辕坟三层（场景 22）远端溯源复核设计
- [map03000-wolong-hd8-20261206.md](design/map03000-wolong-hd8-20261206.md) — 卧龙坡 03000 双节 12445×12445 高清版（`pc03000-festivals-hd8-20261205-v001`）四仓升级与旧版清理（配表 v154）
- [map06000-lindi-hd4x-20261202-integration.md](design/map06000-lindi-hd4x-20261202-integration.md) — 06000 林地双节 4× 高清版（`pc06000-lindi-hd4x-20261202`）四仓全量接入与严格导航设计
- [map06000-lindi-nearfix-20261205.md](design/map06000-lindi-nearfix-20261205.md) — 林地 06000 双节近景返修新版四仓升级记录
- [map08000-and-yunyin-estate-nav-20261129.md](design/map08000-and-yunyin-estate-nav-20261129.md) — 2026-11-29 地图 08000（太极平台）与云隐仙府（4x RGBA32）四仓全量接入与严格导航设计
- [map08100-nav-20261128.md](design/map08100-nav-20261128.md) — 地图 08100（`sceneId = 8100`）双节客户端与四仓服务端导航接入
- [map08200-hd4x-20261202-integration.md](design/map08200-hd4x-20261202-integration.md) — 08200 岩洞双节高清新版（`pc08200-hd4x-20261202`）四仓全量接入与严格导航精修设计
- [map10100-nav-20261128.md](design/map10100-nav-20261128.md) — 地图 10100（`sceneId = 10100`）双节透明切片客户端与四仓严格导航设计（2026-11-28）
- [map15-hd4x-and-chitao-market-20261204.md](design/map15-hd4x-and-chitao-market-20261204.md) — 轩辕坟一层 HD4x（场景 10）升级与赤陶集（场景 33）全仓接入记录
- [map23000-hd-2048-integration-20261202.md](design/map23000-hd-2048-integration-20261202.md) — 地图 23000（场景 23000，`map23000`）11320×14150 满像素 2048² 切片四仓全量接入与严格导航设计
- [map50001-v004-roof-repair-20261205.md](design/map50001-v004-roof-repair-20261205.md) — 云台 50001 春节 #668 近景修复 v004 四仓升级记录
- [map60000-close-detail-20261205.md](design/map60000-close-detail-20261205.md) — 双殿 60000 近景修复版四仓升级记录
- [merged-zone-etcd-copy.md](design/merged-zone-etcd-copy.md) — 合服映射的 etcd 副本:目录第 0 片失联时 data_service 照样启动
- [ranked-play-production-architecture.md](design/ranked-play-production-architecture.md) — 《论剑 / 人宠会武》生产级强一致性与水平扩展架构设计
- [rewarded-ad-system.md](design/rewarded-ad-system.md) — 激励视频广告与绑定银两（`CURRENCY_TYPE_BIND_GOLD`）全端技术与零拒审工程设计
- [role-appearance-directory-projection.md](design/role-appearance-directory-projection.md) — 选角目录外观副本：投影一致性设计
- [skill-book-wanted-order-trade-escrow.md](design/skill-book-wanted-order-trade-escrow.md) — 悬赏求书迁 go/trade 托管合同与未学书架上限(数据覆写审计 r2 第 4 轮 craft#1、#2)
- [smoke-only-defect-gates.md](design/smoke-only-defect-gates.md) — 只有冒烟才暴露的问题：怎么变成自动门禁
- [starter-onboarding-weak-guide-v1.md](design/starter-onboarding-weak-guide-v1.md) — 新手四步非阻塞情景弱引导与路牌任务一键直达技术设计（V1）
- [summit-snow-scene18000-nav-20261128.md](design/summit-snow-scene18000-nav-20261128.md) — 18000 山顶雪区（`summit-snow` / 场景 18000）双版服务端导航与联机配表接入设计方案
- [team-voice-channel.md](design/team-voice-channel.md) — 组队实时语音通道技术设计方案（`ITeamVoiceChannel` 多端分流标准架构）
- [waterfall-town-map24000-nearfix-and-azure-provenance-20261205.md](design/waterfall-town-map24000-nearfix-and-azure-provenance-20261205.md) — 瀑布镇 34 新增 + 水田土路 24000 近景返修升级 + 五图 Azure 正式溯源对齐记录
- [waterwheel-courtyard-scene20000-nav-20261128.md](design/waterwheel-courtyard-scene20000-nav-20261128.md) — 水车庭院（`waterwheel-courtyard` / 场景 20000）双版服务端导航与联机配表接入设计方案
- [windmoon-07000-final-and-spring255-20261206.md](design/windmoon-07000-final-and-spring255-20261206.md) — 风月谷 07000 终版回执核验与春节 #255 花坛版（场景 35）四仓上线（配表 v153）
- [wuming-town-scene24-nav-20261130.md](design/wuming-town-scene24-nav-20261130.md) — 无名小镇（场景 24，`wuming-town`）双节高清地图四仓全量接入与严格导航设计
- [xuanyuan-tomb-f1-and-map19002-nav-20261128.md](design/xuanyuan-tomb-f1-and-map19002-nav-20261128.md) — 轩辕坟一层（场景 10）与地图 19002（场景 19002）双节接入与严格导航设计（2026-11-28）
- [yunqi-island-scene26-integration-20261130.md](design/yunqi-island-scene26-integration-20261130.md) — 云栖仙岛（场景 26）四仓全量接入与严格导航设计（2026-11-30，配表 v131）
- [yunxiao-palace-scene8-nav-20261128.md](design/yunxiao-palace-scene8-nav-20261128.md) — 云霄天宫（`yunxiao-palace` / 场景 8）双版服务端导航与联机配表接入设计方案

#### 成套技术设计

- [guild-phase2/](design/guild-phase2/README.md) — 帮会二期设计(管理审批 / 名字 / 资产通道 / 捐献升级商店 / 活动)

### 运维手册与事故复盘(`ops/`)

#### 事故复盘

- [incident-battle-create-crash-and-unknown-recovery-hang-2026-12-10.md](ops/incident-battle-create-crash-and-unknown-recovery-hang-2026-12-10.md) — 事故报告：联调进战触发 `battle.exe` 断言崩溃，重启后又卡死「连接战斗中」长达 32 分钟（含同批启动/编译阻塞与待审修复清单）
- [incident-friend-lock-order-deadlock-2026-09-21.md](ops/incident-friend-lock-order-deadlock-2026-09-21.md) — 事故报告:friend 锁定读被规划成索引全扫描,锁集越出守卫,真死锁 1213
- [incident-gate-tcpconnection-dtor-assert-2026-09-13.md](ops/incident-gate-tcpconnection-dtor-assert-2026-09-13.md) — 事故报告:gate 在 `~TcpConnection` 断言崩溃(thread_local 持有连接强引用)
- [incident-local-enter-game-3023-2026-10-22.md](ops/incident-local-enter-game-3023-2026-10-22.md) — 本地测试环境进场失败严重事故记录：3023 与存档协议、数据世代未闭环
- [incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md](ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md) — 事故报告:整机宕机后重启服务器,进场景要连上三次才进去(GO-3 再入屏障从第一次进场才起算)
- [incident-location-delete-rollback-2026-10-18.md](ops/incident-location-delete-rollback-2026-10-18.md) — 事故报告:删 location 不等持有者落盘,玩家回档到上一次成功存盘
- [incident-scene-ecs-gameplay-20261014.md](ops/incident-scene-ecs-gameplay-20261014.md) — 严重事故记录：任务、实时技能、Buff 与节点生命周期缺陷（2026-10-14）

#### 运维手册

- [audit-topic-generation-bump-runbook.md](ops/audit-topic-generation-bump-runbook.md) — 审计 topic 加分区与离线换代 Runbook(player_snapshot / transaction_log)
- [clock-sync-runbook.md](ops/clock-sync-runbook.md) — 时钟运维手册
- [cross-zone-failure-test-runbook.md](ops/cross-zone-failure-test-runbook.md) — 跨 Zone 传送 / 归属交接 失败场景测试 Runbook
- [db-move-runbook.md](ops/db-move-runbook.md) — 不停服搬逻辑库操作手册
- [etcd-maintenance-runbook.md](ops/etcd-maintenance-runbook.md) — etcd MVCC 压缩与空间维护 Runbook
- [gate-kernel-tuning-runbook.md](ops/gate-kernel-tuning-runbook.md) — Gate 内核调优 Runbook
- [grafana-loki-local-logs.md](ops/grafana-loki-local-logs.md) — 本地日志观测台:Grafana + Loki + Alloy(C++ / Go / Java 三语言统一接入)
- [id-issuer-runbook.md](ops/id-issuer-runbook.md) — 发号器运维手册
- [k8s-docker-desktop-troubleshooting.md](ops/k8s-docker-desktop-troubleshooting.md) — K8s Docker Desktop Troubleshooting Guide · [EN](ops/k8s-docker-desktop-troubleshooting_en.md) · [中文](ops/k8s-docker-desktop-troubleshooting_zh.md)
- [k8s-open-server-runbook.md](ops/k8s-open-server-runbook.md) — K8s 开服操作手册 · [EN](ops/k8s-open-server-runbook_en.md) · [中文](ops/k8s-open-server-runbook_zh.md)
- [kafka-bound-consumer-runbook.md](ops/kafka-bound-consumer-runbook.md) — Kafka 消费组 owner 运维手册:死信重放、保留期丢失与排空 HOLD
- [kafka-cluster-production-runbook.md](ops/kafka-cluster-production-runbook.md) — Kafka 集群化生产部署 Runbook
- [linux-staging-stress-runbook.md](ops/linux-staging-stress-runbook.md) — Linux Staging 部署 + 阶梯压测留位
- [log-management.md](ops/log-management.md) — Log Management
- [login-queue-stress-runbook.md](ops/login-queue-stress-runbook.md) — 登录排队压测 — 判读清单
- [match-formation-manual-abort-runbook.md](ops/match-formation-manual-abort-runbook.md) — 全球成局人工 ABORT 处置手册
- [merge-zone-runbook.md](ops/merge-zone-runbook.md) — 不停服合服操作手册
- [mysql-backup-pitr-runbook.md](ops/mysql-backup-pitr-runbook.md) — MySQL Backup & PITR Runbook
- [online-debug-data-fetch.md](ops/online-debug-data-fetch.md) — 线上玩家数据拉取与本地复现
- [open-new-region-runbook.md](ops/open-new-region-runbook.md) — 开新地域手册
- [player-inbox-runbook.md](ops/player-inbox-runbook.md) — 玩家持久收件箱(player_inbox)运维手册
- [redis-player-cluster-runbook.md](ops/redis-player-cluster-runbook.md) — Redis Cluster 运维手册(玩家域 redis-player、控制 redis-control)
- [release-checklist.md](ops/release-checklist.md) — 服务端发布清单
- [release-track-canary-runbook.md](ops/release-track-canary-runbook.md) — 灰度与金丝雀发布手册（2026-11-06）
- [run-directory.md](ops/run-directory.md) — `run/` — Runtime Artifacts
- [stress-3zone-runbook.md](ops/stress-3zone-runbook.md) — 3 Zone × 15000 压测 — Runbook(2026-05)
- [table-hot-reload-runbook.md](ops/table-hot-reload-runbook.md) — 配置表热更与表包分发运维手册
- [trade-commerce-quarantine-runbook.md](ops/trade-commerce-quarantine-runbook.md) — 交易合同隔离与角色冲突处置手册
- [wechat-qq-sandbox-runbook.md](ops/wechat-qq-sandbox-runbook.md) — WeChat / QQ Sandbox 接入清单 (todo #223 / U)

#### 其他

- [deferred-clawback-bypass-audit-2026-05.md](ops/deferred-clawback-bypass-audit-2026-05.md) — 补缴系统(Deferred Clawback)旁路审计报告
- [external-support-revenue-guide.md](ops/external-support-revenue-guide.md) — 《五行奇谈》游戏外独立开发者支持收入配置与零拒审运营手册
- [godb-pipeline-launch-todo.md](ops/godb-pipeline-launch-todo.md) — 存盘管线（go/db）上线待做
- [ponytail-setup.md](ops/ponytail-setup.md) — ponytail 安装：Claude Code、Codex、Gemini（新电脑照做）
- [pr-templates.md](ops/pr-templates.md) — PR Templates — HTTP /api/login Migration
- [scene-node-role-split.md](ops/scene-node-role-split.md) — Scene Node Role Split Runbook

### 压测复盘(`stress/`)

- [stress-1zone-25k-2026-05-28-callback-wait.md](stress/stress-1zone-25k-2026-05-28-callback-wait.md) — 25k 单 zone 压测:dispatcher GC tick → callback_wait 全链路修复
- [stress-1zone-25k-2026-05-28-deep-dive.md](stress/stress-1zone-25k-2026-05-28-deep-dive.md) — 深挖:46% 后台 preload_failed 完整解剖
- [stress-1zone-25k-2026-05-28-maxopenconn.md](stress/stress-1zone-25k-2026-05-28-maxopenconn.md) — MaxOpenConn 10→30 实测:解了一半,db worker 串行才是真上限
- [stress-1zone-25k-2026-05-28-subshard.md](stress/stress-1zone-25k-2026-05-28-subshard.md) — Worker sub-shard (方案 A):db consumer 单 worker 串行 → 4 路并行
- [stress-1zone-25k-2026-05-29-dispatcher-async-lpop.md](stress/stress-1zone-25k-2026-05-29-dispatcher-async-lpop.md) — Dispatcher subscriber 串行 LPop → 异步:解 95% callback_wait{failed}
- [stress-1zone-45k-2026-05-30-gate-kafka-consumer.md](stress/stress-1zone-45k-2026-05-30-gate-kafka-consumer.md) — 45k Round: gate-group-1 consumer 失活 → 主瓶颈
- [stress-1zone-45k-2026-05-31-db-kafka-partition-starvation.md](stress/stress-1zone-45k-2026-05-31-db-kafka-partition-starvation.md) — Symptoms (Round 10)
- [stress-1zone-45k-2026-05-partition-10.md](stress/stress-1zone-45k-2026-05-partition-10.md) — 单 zone 45k 压测:db_task partition 5→10 实测复盘
- [stress-1zone-45k-2026-06-01-cpp-cold-start-discovery-race.md](stress/stress-1zone-45k-2026-06-01-cpp-cold-start-discovery-race.md) — Stress 1-zone 45k — 2026-06-01 — C++ Cold-Start Discovery Race FIX VERIFIED
- [stress-1zone-45k-2026-06-01-round13-preload-failure.md](stress/stress-1zone-45k-2026-06-01-round13-preload-failure.md) — Stress Round 13 — 45k z1 — Preload TTL Bottleneck Postmortem
- [stress-1zone-45k-2026-06-01-round14.md](stress/stress-1zone-45k-2026-06-01-round14.md) — Round 14 — 1 Zone × 45k Robot Stress (2026-06-01)
- [stress-1zone-45k-2026-06-01-round15.md](stress/stress-1zone-45k-2026-06-01-round15.md) — Stress Test — 1 Zone × 45k Robots — Round 15 (2026-06-01)
- [stress-1zone-45k-2026-06-03-round17.md](stress/stress-1zone-45k-2026-06-03-round17.md) — Stress Test — 1 Zone × 45k Robots — Round 17 (2026-06-03)
- [stress-1zone-45k-2026-06-04-round18.md](stress/stress-1zone-45k-2026-06-04-round18.md) — Stress Test — 1 Zone × 45k Robots — Round 18 (2026-06-04)
- [stress-3zone-2026-05-23-postmortem.md](stress/stress-3zone-2026-05-23-postmortem.md) — 3 Zone × 15000 压测 — 复盘(2026-05-23)
- [stress-gap-items-verification-20261111.md](stress/stress-gap-items-verification-20261111.md) — 缺口清单压测项的复核方案(2026-11-11,未运行)
- [stress-spectate-fanout-20261121.md](stress/stress-spectate-fanout-20261121.md) — 观战分级扇出：Linux 帧大小与 Gate 单线程容量实测报告（2026-11-21）
- [stress-test-2026-05-ephemeral-port.md](stress/stress-test-2026-05-ephemeral-port.md) — 压测复盘: ephemeral port 扩容前后对比 (2026-05)
- [stress-test-2026-05-http-login.md](stress/stress-test-2026-05-http-login.md) — 端到端阶梯压测: HTTP /api/login 路径 (2026-05-09)
- [stress-test-progress.md](stress/stress-test-progress.md) — 1000-Robot Stress Test Progress

### 交接说明(`handoff/`)

- [account-deletion-handoff-20261120.md](handoff/account-deletion-handoff-20261120.md) — 账号注销与 Apple / Google 登录:全部验证交接(2026-11-20,交 Gemini;代码已改完,Gemini 只验证)
- [admin-identity-dual-control-batches4-7-handoff-20261126.md](handoff/admin-identity-dual-control-batches4-7-handoff-20261126.md) — 后台管理员身份与双人复核:批 4~7 交接(2026-11-26)
- [battle-report-replay-client.md](handoff/battle-report-replay-client.md) — 交接:战报回放的客户端细节(2026-11-06)
- [battle-script-review-retention-handoff-20261126.md](handoff/battle-script-review-retention-handoff-20261126.md) — 剧本审核流水保留期清理与 match 保留期告警:全部验证交接(2026-11-26,交 Gemini)
- [claude-session-leftovers-handoff-20261127.md](handoff/claude-session-leftovers-handoff-20261127.md) — 旧电脑一个会话的剩余事项（2026-11-27，做完删除本单）
- [config-table-hot-reload-handoff-20261126.md](handoff/config-table-hot-reload-handoff-20261126.md) — 配置表热更：验证与收尾交接（2026-11-26，交 Gemini）
- [data-consistency-review-handoff-20261126.md](handoff/data-consistency-review-handoff-20261126.md) — 数据一致性复查线:交 Gemini 验证(2026-11-26)
- [data-overwrite-audit-r2-handoff-20261126.md](handoff/data-overwrite-audit-r2-handoff-20261126.md) — 数据覆写审计第二轮（r2）验证交接（2026-11-26，交 Gemini）
- [data-overwrite-audit-r2-remaining-handoff-20261127.md](handoff/data-overwrite-audit-r2-remaining-handoff-20261127.md) — 数据覆写审计 r2：剩余工作总清单（2026-11-27 换电脑接手，做完即删）
- [data-overwrite-audit-r2-round4-handoff-20261126.md](handoff/data-overwrite-audit-r2-round4-handoff-20261126.md) — 数据覆写审计 r2·换视角查找第 4 轮：复核与修复交接（2026-11-26，交 Gemini）
- [login-queue-verification-handoff-20261126.md](handoff/login-queue-verification-handoff-20261126.md) — 登录排队:验证与开闸交接(2026-11-26,交 Gemini)
- [merged-zone-etcd-copy-handoff-20261127.md](handoff/merged-zone-etcd-copy-handoff-20261127.md) — 合服映射的 etcd 副本:换电脑接手交接(2026-11-27)
- [minigame-websocket-handoff-20261120.md](handoff/minigame-websocket-handoff-20261120.md) — 小游戏 WebSocket 入口:待验证项交接(2026-11-20 起交 Gemini,2026-11-26 按当前仓库校正)
- [new-computer-start-here-handoff-20261127.md](handoff/new-computer-start-here-handoff-20261127.md) — 换电脑接续：全部待做与旧电脑记忆要点（2026-11-27，做完删除本单）
- [passport-hardening-handoff-20261126.md](handoff/passport-hardening-handoff-20261126.md) — 官方通行证加固：验证交接（2026-11-26，交 Gemini；代码已改完，Gemini 只验证）
- [payment-integration-handoff-20261120.md](handoff/payment-integration-handoff-20261120.md) — 真钱支付接入:剩余事项(2026-11-26 更新,交 Gemini 与负责人)
- [player-data-slimming-handoff-20261209.md](handoff/player-data-slimming-handoff-20261209.md) — 玩家数据瘦身第一批：交接单（2026-12-09，2026-12-10 更新）
- [real-name-anti-addiction-handoff-20261126.md](handoff/real-name-anti-addiction-handoff-20261126.md) — 实名认证与防沉迷：代码已写完，全部验证交 Gemini（2026-11-26）
- [reconnect-metrics-leftovers-handoff-20261127.md](handoff/reconnect-metrics-leftovers-handoff-20261127.md) — 断线重连与 C++ 指标导出：换电脑后要做完的事（2026-11-27）
- [redis-cluster-all-domains-handoff-20261126.md](handoff/redis-cluster-all-domains-handoff-20261126.md) — 全部 Redis 上 Cluster(缺口第 34 条)验证交接(2026-11-26,交 Gemini)
- [review-suggestions-remaining-handoff-20261126.md](handoff/review-suggestions-remaining-handoff-20261126.md) — 11-19 评审建议项的剩余部分（2026-11-26 交接）
- [scene-gate-instance-session-handoff-20261126.md](handoff/scene-gate-instance-session-handoff-20261126.md) — scene 按 (gate 实例, session_id) 认会话(e 方案 C)全线:验证交接(2026-11-26,交 Gemini)
- [server-code-completion-20261120.md](handoff/server-code-completion-20261120.md) — 服务器代码完成度核对与决定(2026-11-20)
- [server-gap-audit-20261101.md](handoff/server-gap-audit-20261101.md) — 服务器代码缺口清单(2026-11-01)
- [server-gap-window-leftovers-handoff-20261127.md](handoff/server-gap-window-leftovers-handoff-20261127.md) — 缺口清单窗口的剩余验证（2026-11-27，做完删除本单）
- [spectate-tiered-fanout-followup-20261121.md](handoff/spectate-tiered-fanout-followup-20261121.md) — 观战分级扩容（L0 / L1 / L2）：环境受限后续验证交接（2026-11-21）
- [team-follow-afk-hosting-handoff-20261120.md](handoff/team-follow-afk-hosting-handoff-20261120.md) — 组队跟随 / 离线托管 / 挂机月卡 / 冷却与 Buff 跨重登:待验证项交接(2026-11-20,交 Gemini;2026-11-22 代码收口完,余编译/单测/冒烟交 Gemini)
- [third-party-login-and-anti-addiction-handoff-20261126.md](handoff/third-party-login-and-anti-addiction-handoff-20261126.md) — 第三方登录与实名防沉迷：全部验证交接（2026-11-26，交 Gemini；代码已改完，Gemini 只验证）

### 笔记(`notes/`)

- [2026-09-14-network-failures-and-process-pauses.md](notes/2026-09-14-network-failures-and-process-pauses.md) — 游戏服务器网络故障、网络分区与进程暂停：一手来源调研
- [2026-09-14-network-failures-and-process-pauses-verification.md](notes/2026-09-14-network-failures-and-process-pauses-verification.md) — 网络故障与进程暂停调研：独立证据复核
- [code-rigor-complete-qa-2026-09-23.md](notes/code-rigor-complete-qa-2026-09-23.md) — 如何提升写代码的严谨性——完整问答记录
- [config-switch-and-se-principles-complete-qa-20261217.md](notes/config-switch-and-se-principles-complete-qa-20261217.md) — 配置开关解耦与软件工程「道 · 法 · 术」——完整问答与全景文档
- [cpp-text-template-libraries-20261021.md](notes/cpp-text-template-libraries-20261021.md) — C++ 文本模板库选型建议（2026-10-21）
- [currency-crash-window-verification.md](notes/currency-crash-window-verification.md) — CurrencyComp 崩溃窗口验证方案
- [event-priority.md](notes/event-priority.md) — Events · [EN](notes/event-priority_en.md) · [中文](notes/event-priority_zh.md)
- [fixed-point-lockstep-and-state-sync-replay-qa-20261217.md](notes/fixed-point-lockstep-and-state-sync-replay-qa-20261217.md) — UE/Unity 定点数、MOBA/RTS 帧同步架构与状态同步录像回放——完整问答记录
- [function-extraction-reasoning.md](notes/function-extraction-reasoning.md) — 函数提取的思考话术
- [gameplay-introduction-and-resources-research-2026-09-01.md](notes/gameplay-introduction-and-resources-research-2026-09-01.md) — Gameplay 是什么：入门文章与开源项目
- [github-survivors-like-games-research-2026-08-27.md](notes/github-survivors-like-games-research-2026-08-27.md) — GitHub 幸存者割草类游戏源码调研
- [golang-backend-interview-qa.md](notes/golang-backend-interview-qa.md) — Golang 后端面试详细问答
- [mmorpg-stress-interview-qa.md](notes/mmorpg-stress-interview-qa.md) — MMORPG 项目压测容量与瓶颈优化面试回答
- [NOTES_zh.md](notes/NOTES_zh.md) — 项目笔记 / Project Notes(中文) · [EN](notes/NOTES_en.md)
- [player-data-loading-and-sharding-pain.md](notes/player-data-loading-and-sharding-pain.md) — 玩家数据加载与分库分表的痛点分析
- [redis-oom-data-safety-qa-record.md](notes/redis-oom-data-safety-qa-record.md) — Redis OOM / 数据安全 / 千万在线 — Q&A 决策记录
- [server-crash-memory-debugging-qa.md](notes/server-crash-memory-debugging-qa.md) — 游戏服务器线上崩溃和内存问题排查问答
- [todo_zh.md](notes/todo_zh.md) — 工程待办 / 设计备忘 · [EN](notes/todo_en.md)
- [zero-cognitive-load-code-patterns-cpp-java-qa-20261217.md](notes/zero-cognitive-load-code-patterns-cpp-java-qa-20261217.md) — 不给业务增加认知负担的代码实现全景与 C++ / Java 落地——完整问答记录

### 笔记(`notes/moba/`)

- [moba-battle-target-architecture.md](notes/moba/moba-battle-target-architecture.md) — 会话制对局(MOBA 形态)目标架构基准
- [moba-ds-server-interview-qa.md](notes/moba/moba-ds-server-interview-qa.md) — MOBA 服务器面试 Q&A — DS（Dedicated Server / 战斗服）
- [moba-ds-server-interview-qa-advanced.md](notes/moba/moba-ds-server-interview-qa-advanced.md) — MOBA DS 服务器面试 Q&A — 进阶篇
- [moba-non-ds-server-interview-qa.md](notes/moba/moba-non-ds-server-interview-qa.md) — MOBA 服务器面试 Q&A — 非 DS（大厅 / 匹配 / 房间 / 战绩 / 段位 / 社交）

### 笔记(`notes/slg/`)

- [slg-battle-interview-qa.md](notes/slg/slg-battle-interview-qa.md) — SLG 沙盘战斗系统面试 Q&A（率土之滨风格）
- [slg-interview-qa.md](notes/slg/slg-interview-qa.md) — 率土之滨 SLG 游戏服务器主程序面试 Q&A
- [slg-march-position-formula.md](notes/slg/slg-march-position-formula.md) — SLG 行军位置公式
- [slg-march-system-complete.md](notes/slg/slg-march-system-complete.md) — SLG 行军系统完整设计（率土之滨风格）
- [slg-pathfinding-interview-qa.md](notes/slg/slg-pathfinding-interview-qa.md) — SLG 沙盘寻路面试 Q&A（率土之滨风格）
- [slg-performance-interview-qa.md](notes/slg/slg-performance-interview-qa.md) — SLG 沙盘性能优化面试 Q&A（率土之滨风格）
- [slg-server-architecture-design.md](notes/slg/slg-server-architecture-design.md) — SLG Server Architecture Design (率土之滨 Style)
- [slg-server-complete-framework.md](notes/slg/slg-server-complete-framework.md) — 率土之滨 SLG 游戏服务器 —— 完整框架设计
- [slg-server-framework-complete.md](notes/slg/slg-server-framework-complete.md) — 率土之滨风格 SLG 游戏服务器框架 — 完整设计文档
- [slg-server-interview-complete-qa.md](notes/slg/slg-server-interview-complete-qa.md) — 率土之滨 SLG 服务器主程序面试 —— 全面 Q&A
- [slg-server-mainprog-interview-qa.md](notes/slg/slg-server-mainprog-interview-qa.md) — SLG 服务器主程序面试 Q&A（率土之滨风格）

### 历史归档(`archive/`)

- [centre_decommission_ha_checklist.md](archive/centre_decommission_ha_checklist.md) — Centre Decommission + HA Checklist (2026-03-15) · [EN](archive/centre_decommission_ha_checklist_en.md) · [中文](archive/centre_decommission_ha_checklist_zh.md)
- [centre_decommission_migration_plan.md](archive/centre_decommission_migration_plan.md) — Centre 去中心化迁移方案 (2026-03-15)
- [cross-zone-merge-rollback-audit-2026-05.md](archive/cross-zone-merge-rollback-audit-2026-05.md) — 跨服 / 合服 / 回档 — 真实实现状态审计
- [merge-zone-runbook-stop-the-world.md](archive/merge-zone-runbook-stop-the-world.md) — 合服操作手册(已作废:停服合服与别名合服过渡版)

<!-- END GENERATED INDEX -->


### AI 开发流程

- [ai-development-pipeline.md](design/ai-development-pipeline.md) — 第一版任务模板、统一验证入口、测试矩阵与版本绑定交付清单；客户端编译隔离示范及双后端基础验证。
