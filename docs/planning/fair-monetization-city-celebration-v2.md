# 《五行奇谈》主城庆典「烟花与醒狮」升级策划与四仓工程方案（V2：双零红线 × ¥1 破冰阶梯 × 实景特效音效）

> **日期**：2026-12-08  
> **状态**：**策划定稿落盘（升级收口既有 B2-2「全城同乐」，待确认脏工作区边界后进入四仓实施）**  
> **上位宪法**：[项目设定 project-vision.md](project-vision.md)（严格守住七条红线、反「上班」禁令与五问准入自检）  
> **衔接基线**：[官方 95:5 与时间保值总纲](economy-95to5-time-value-v1.md) · [不肝不氪增收体系 V2 §2.2 B2-2](fair-monetization-expansion-v2.md) · [归元城去问道化与 8 NPC V1](guiyuan-city-npcs-and-character-play-v1.md) · [官方灵石百宝阁 V2](spirit-shop-v2-festival-and-bundles.md) · [位图存储与删表 ID 红线](../rules/bit-storage-and-table-ids.md)

---

## 一、需求分析

### 1.1 业务定位：情绪微氪 + 破冰消零头 + 主城年味放大器
- 玩家在安全主城（**归元城 `Scene 1`** / **青岚镇 `Scene 4`**）花费小额灵石放烟花、放迎春爆竹、放醒狮巡游，带来全城可见的持续特效演出与喜庆音效，是经典 MMO 经久不衰的**“一人买单、全城围观接龙”**社交情绪消费口：
  - **10 灵石（¥1）低门槛破冰**：几乎零决策阻力，专治买完月卡/外观/永久流派槽后残留零头灵石，同时撬动零氪玩家顺手点一发凑热闹；
  - **60 灵石（¥6）醒狮巡游 + 300 灵石（¥30）满城烟火**：拉开阶梯，承接春节、开服、合服、帮会庆功与社交整活的更高客单价需求；
  - **随时想放就放**：绝不做“每晚 8 点定点放烟花”逼玩家像上班打卡，春节仅作为主题氛围呈现与百宝阁常驻/节庆入口曝光。

### 1.2 现役 B2-2 基线诊断（基于四仓实码核查，避免重复造轮子）
四仓已存在 B2-2「全城同乐」基础骨架（`SceneAppearanceClientPlayer` RPC `594 CastCityCelebration` / `595 ClaimCityCelebrationGift` / `596 NotifyCityCelebration`，`Item 3418..3420`，`SpiritShopGoods 308..310`，客户端 `AppearanceClient.cs` + `AppearanceUiRoot.CelebrationAndGift.cs`），但与 2026-12-08 新拍板口径存在 **4 处核心冲突与缺口**：

1. **红线冲突（路人发绑银引发挂机蹭包隐患）**：现役 `ClaimCityCelebrationGift` 仍向路人发放 `CURRENCY_TYPE_BIND_GOLD = 3`（C++/Java 为 150/300/400，Python 甚至漂移为 150/350/450，周封顶 3000），容易诱发小号全天挂主城蹲大老板放烟花，违背本次明确拍板的**「双零原则」**；
2. **档位与春节主题缺失 + 历史旧名残留**：现役仅有 20/50/60 灵石三档且统一 120 秒，缺少 **¥1（10 灵石）爆竹破冰档**、**醒狮巡游档**与 **¥30 满城烟火大档**；`3418 天墉灵灯` 仍残留旧地名「天墉」；
3. **客户端缺乏实景特效、醒狮巡游与音效**：现役 `AppearanceUiRoot.CelebrationAndGift.cs` 仅弹出一条静态 HUD 浮条，既没有主城烟花绽放粒子、也没有醒狮巡游实体与爆竹/烟花/锣鼓音效，更缺少「静默观礼（屏蔽特效与音效）」开关，且施放入口藏在「衣柜 → 排面」底部难以发现；
4. **缺少施放者确定性长期回馈与面子反馈**：既不引入随机概率掉落（彻底远离付费抽奖合规雷区），又缺乏永久累计「福气值」解锁纯外观纪念及全城路人「摸狮头/抱拳贺岁」的实时致谢反馈。

### 1.3 上位红线五问准入自检（[project-vision.md §二](project-vision.md#二后续所有子文档准入自检写设计前必答-5-问)）

| 准入问题 | 核验结论 |
|---|---|
| **1. 普通零氪 / 反「上班」** | 0 概率、0 经济掉落、0 定时定点、0 缺勤惩罚；零氪 1 级进城即可免费看烟花、点醒狮套 15 分钟纯外观趣味头饰并抱拳贺岁，不上线也不亏 1 铜板进度；支持一键「静默观礼」关闭特效音效。**通过**。 |
| **2. 个人开发者收入（官方 95:5）** | 全 6 档庆典耗材 100% 走官方灵石百宝阁直售（仅扣真实充值灵石 `CURRENCY_TYPE_DIAMOND = 1`，全强制绑定），通过 ¥1 破冰消零头 + ¥6 醒狮互动 + ¥30 全城排面拉动社交复购，0 利益流向工作室。**通过**。 |
| **3. 物价与长期循环** | 彻底砍除路人绑定银两发放（`bind_gold_reward = 0`、`granted_bind_gold = 0`），全程 0 银两增发、0 可交易货源产出、0 战力加成；永久福气值仅解锁 `CosmeticShowcase` 绑定纯外观。**通过**。 |
| **4. 防骗与资产安全** | 沿用非 0 `client_request_id` 持久化幂等账本与原子耗物审计（`TX_SOCIAL_CELEBRATION_CAST`）；道具永久绑定无法站外倒卖或黑卡洗白；无自由文本输入，100% 走 8 条预设吉利话模板。**通过**。 |
| **5. 商店与平台过审 / 防下架** | **彻底取消随机概率奖励**，不触发 App Store 3.1.1 及国内随机抽取概率公示/付费抽奖审查；无自由输入免除涉敏 UGC 隐患；国内无版号小游戏端沿用 `ClientDistributionPolicy.Current.IapEnabled` 隐藏灵石购买跳转，仅保留纯视觉观礼。**通过**。 |

---

## 二、设计分析

### 2.1 核心双零原则（强制红线）

1. **0 概率（零随机奖励）**：
   - 放烟花、放醒狮、摸狮头、沾喜气**一律不包含任何随机掉落表、概率彩蛋或盲盒**。
   - 施放者付灵石 100% 确定获得：**主城全分线特效与音效演出** + **固定等额永久「福气值」** + **达标确定解锁的永久纯外观** + **全城路人实时「抱拳贺岁」点赞反馈**。
2. **0 经济蹭包（连 1 文绑定银两都不发）**：
   - `ClaimCityCelebrationGift` 不再发放任何 `CURRENCY_TYPE_BIND_GOLD`、流通银两、经验或道具（字段 `bind_gold_reward`、`granted_bind_gold`、`weekly_claimed_total`、`weekly_cap` 恒填 `0` 保持线格式兼容）。
   - 路人点击「摸狮头 / 抱拳贺岁」仅触发 **纯视觉互动**：自身获得 15–20 分钟**纯外观趣味表现状态**（头顶小福字 / 小红灯笼 / Q 版小醒狮头饰 / 金红福星光环，0 战力、仅客户端运行时展示不落库），同时为本场庆典与施放者累计 `+1` 获赞数并向施放者飘致谢提示。
   - 取消原 `kCelebrationMinLevel = 10` 等级门槛与周绑银上限拦截，1 级新手刚进归元城即可免费凑热闹互动。

### 2.2 六档主城庆典道具与灵石百宝阁货架（平滑兼容既有 `3418..3420`）

全部落 `SpiritShopGoods.xlsx` `tab_id = 3（外观便利）`，全强制 `bound = 1`、`currency_type = 1（真实灵石）`、`max_buy_per_request = 10`，**严禁删除或复用既有表 ID**：

| `Item.id` | `Goods.id` | 名称 | 售价（灵石 ≈ RMB） | 持续时长 | 演出形态 `celebration_kind` | 施放者永久福气值 | 路人抱拳纯视觉状态 `visual_buff_id` | 定位与说明 |
|---:|---:|---|---:|---:|---|---:|---|---|
| **3422**（新增） | **311** | **迎春小爆竹** | **10（¥1）** | **45 秒** | `1` · 局部红金爆竹连绽 + 脆响爆竹/小烟花音效 | **+10** | `1` · 头顶「小福字」（15 分钟） | **¥1 破冰 / 消零头 / 主城接龙主力** |
| **3423**（新增） | **312** | **祥狮献瑞** | **60（¥6）** | **150 秒** | `3` · Q 版醒狮归元城主干道闭环巡游 + 欢快锣鼓音效 + 撒红金彩纸 | **+60** | `3` · Q 版「小醒狮头饰」（15 分钟） | **春节核心社交整活中档（可场景直点摸狮头）** |
| **3424**（新增） | **313** | **满城烟火 · 天官赐福** | **300（¥30）** | **240 秒** | `5` · 全主城多层天空大烟花齐放 + 喜庆大鼓烟花连响 + 顶部醒目走马灯留名 | **+300** | `4` · 「金红福星光环」（20 分钟） | **节庆/合服/帮会庆功高排面大档** |
| 3418（兼容更名） | 308 | **归元灵灯**（原天墉灵灯） | 20（¥2） | 90 秒 | `2` · 主城祈福灵灯飘升 + 柔光微粒 + 轻铃音效 | +20 | `2` · 随身「小红灯笼」（15 分钟） | 去问道化收口，保留旧 ID 零破档 |
| 3419（兼容升级） | 309 | **庆功烟花** | 50（¥5） | 120 秒 | `1` · 庆功金银烟花连绽 + 烟花绽放音效 | +50 | `1` · 头顶「小福字」（15 分钟） | 绑银归 0，改为福气值 + 实景演出 |
| 3420（兼容升级） | 310 | **仙茶同乐席** | 60（¥6） | 150 秒 | `4` · 归元茶席落座摆件 + 茗香粒子 + 古筝清音 | +60 | `2` · 随身「小红灯笼」（15 分钟） | 绑银归 0，改为福气值 + 实景演出 |

> **统一数据源防漂移**：C++（`appearance_rules.h`）、Java（`AppearanceService.java`）、Python（`scene_appearance.py`）共用同一份精确 6 项表常量（彻底消除旧版 C++ 300/400 vs Python 350/450 的历史漂移）。

### 2.3 施放者确定性长期回馈：永久「福气值」× `CosmeticShowcase` 纯外观里程碑

- **永久不清零（契合「时间保值」）**：角色每次成功施放庆典道具，原子累加等额 `celebration_fortune_points`（随 `PlayerProfileComp` / `AppearanceState` 落库，跨赛季、跨春节永久保留）。
- **达标自动点亮既有 `CosmeticShowcase` 位图（零新增领取按钮、零新位图字段）**：
  在 `CosmeticShowcase.xlsx`（`cfg_ids_permanent = true`, `cfg_bit_index = true`）末尾新增 3 条专属纯外观（`card_item_id = 0`、`spirit_shop_goods_id = 0`，0 战力加成）：

| 累计福气值门槛 | `CosmeticShowcase.id` | `cosmetic_key` | `slot_kind` | 中文名称 | 效果说明 |
|---:|---:|---|---:|---|---|
| **10 福气**（¥1 即达） | **14** | `chat_bubble_spring_fortune` | `3`（聊天气泡） | **迎春福气气泡** | 红金年味聊天气泡，世界/帮会/私聊可见 |
| **100 福气** | **15** | `share_card_lion_dance` | `4`（分享卡底纹） | **祥狮贺岁战报帖** | `#TJC` / `#PUZ` 分享卡红金醒狮底纹 |
| **300 福气** | **16** | `formation_skin_lantern_fest` | `1`（脚底阵纹） | **万家灯火阵纹** | 战斗脚底红金祥云灯火阵纹，全服观战可见 |

- 施放结算同帧按阈值幂等置位 `showcase_cosmetic_owned_bits`，并将本次新解锁 ID 列表写入 `CastCityCelebrationResponse.newly_unlocked_showcase_ids`；已拥有时无声跳过不重复提示。

### 2.4 预设吉利话白名单（零自由输入 UGC 风险）

`blessing_template_id ∈ [0, 8]`（`0` 按道具默认模板回落；超出范围拒回 `kInvalidParameter`）：
1. `1`：「恭贺新春，万事胜意！」（3422 默认）
2. `2`：「金狮献瑞，招财进宝！」（3423 默认）
3. `3`：「万家灯火，天官赐福！」（3424 默认）
4. `4`：「归元灯明，道途顺遂！」（3418 默认）
5. `5`：「今朝同欢，捷报频传！」（3419 默认）
6. `6`：「以茶会友，岁岁常安！」（3420 默认）
7. `7`：「帮会同心，旗开得胜！」
8. `8`：「福星高照，喜乐长安！」

### 2.5 协议与持久化增量（零新 RPC、零 DB 表迁移、100% 线兼容）

1. **持久化层（仅尾插字段，零破坏）**：
   - C++ `proto/common/component/player_comp.proto` `PlayerProfileComp`（尾号 24，`25` 已 `reserved`）：
     - `uint64 celebration_fortune_points = 26;`
     - `uint32 celebration_cheer_received = 27;`
   - Java `game-player-store/src/main/proto/game/storage/player_state.proto` `AppearanceState`（尾号 17）：
     - `uint64 celebration_fortune_points = 18;`
     - `uint32 celebration_cheer_received = 19;`
   - 既有 `celebration_week_start_ms`、`celebration_bind_gold_claimed` 字段**保留不删、不再写入**，确保旧档零解析报错；`ClientRequestRecord` 零新增字段。**（2026-12-11 修订：项目未上线、存档要全量清空，这两个字段已从存档删除并写了 `reserved`，见 [容量审计](../design/player-data-capacity-and-slimming-audit.md) §9.5。删的是落库的 `PlayerProfileComp` 20、21；外观信息回包里恒为 0 的同名字段没动。）**
2. **客户端可见协议（`proto/scene/player_appearance.proto`，纯末尾追加，不动 594/595/596 方法号）**：
   - `PlayerAppearanceInfo` 尾插：`uint64 celebration_fortune_points = 33;`、`uint32 celebration_cheer_received = 34;`；
   - `CastCityCelebrationRequest` 尾插：`uint32 blessing_template_id = 3;`；
   - `CityCelebrationView` 尾插：`uint32 blessing_template_id = 10;`、`uint32 celebration_kind = 11;`、`uint32 cheer_count = 12;`、`uint32 fortune_points_awarded = 13;`；
   - `CastCityCelebrationResponse` 尾插：`uint64 total_fortune_points = 4;`、`repeated uint32 newly_unlocked_showcase_ids = 5;`；
   - `ClaimCityCelebrationGiftResponse` 尾插：`uint32 visual_buff_id = 7;`、`uint64 visual_buff_expires_at_sec = 8;`、`uint32 cheer_count = 9;`（`granted_bind_gold / weekly_claimed_total / weekly_cap` 恒返 `0`）。
3. **服务端分线广播与后进场补同步**：
   - 同分线并发上限保持 `kCelebrationMaxActivePerScene = 5`；
   - 新增按角色切进安全主城后的**活跃庆典快照补推**（或随 `GetAppearanceInfo` / 场景入场推送当前分线未过期的活跃庆典列表，避免烟花放到第 20 秒才进城的玩家看不到天上的烟花与巡游醒狮）；
   - 路人抱拳贺岁成功后，仅当本场获赞数达到节流步长（前 5 次每次推、之后每 +5 次推一次，或施放者单播轻提醒）通知刷新，避免 200 人同时点赞制造广播风暴。

### 2.6 Unity 客户端主城实景演出、音效与交互接入（`mmorpg-client`）

1. **独立轻量主城演出控制器（`Assets/Scripts/World/CityCelebrationStage.cs` + `CityCelebrationAudio.cs`）**：
   - **烟花 / 爆竹粒子演出（`kind = 1 / 5`）**：使用运行时轻量程序化 `ParticleSystem` + 柔和发光材质（或现成星火贴图），按档位区分节奏：
     - `3422 迎春小爆竹`（45s）：施放位置上方低空暖红金碎花连发（每 1.8 秒一簇，小范围轻快感）；
     - `3419 庆功烟花`（120s）：中高空双色菊花烟花绽放（每 3 秒一轮）；
     - `3424 满城烟火`（240s）：全城视野多点错峰升空礼花 + 顶部喜庆横幅流光（硬控全场景同屏粒子预算：WebGL/移动端 ≤ 120 粒子，PC ≤ 300 粒子，防低端机掉帧）。
   - **醒狮主城巡游实体（`kind = 3`）**：
     - 在归元城（`BaseScene 1`）沿 `data/scene_nav_bin/current_maps/main/guiyuan-rebuild-20261127/navigation.json` 已验单连通域 `component = 0` 的中心环线巡游：
       `taiji_west (125.0, 64.0) → spawn (150.0, 64.0) → taiji_east (176.0, 64.0) → weapon_front (187.5, 96.0) → bank_avenue (155.0, 96.0) → taiji_west (125.0, 64.0)`（青岚镇 `Scene 4` 环出生广场小圈巡游）；
     - 巡游醒狮附带轻微上下跳跃律动、朝向翻转、沿途红金纸屑与头顶「点击摸狮头」提示；点击实体或 HUD 浮条按钮均调用 `ClaimCityCelebrationGift`；
     - 专属美术交付前复用安全原创图标/占位精灵渲染，落图后零代码侵入切换。
   - **主城庆典音效（`CityCelebrationAudio.cs`，WebGL2 兼容）**：
     - 支持优先加载 `Assets/Resources/Audio/Celebration/` 下短促 `.ogg/.wav`（`sfx_firecracker`、`sfx_firework_burst`、`sfx_lion_dance_drum`、`sfx_lantern_chime`、`sfx_cheer_gong`）；若外部音频尚未导入，内置零依赖程序化 PCM `AudioClip` 合成兜底（爆竹白噪脉冲、烟花低频爆裂+高频沙响、醒狮锣鼓节拍），保证第 1 天实机即有声效；
     - 并发声道硬限 **2 轨** + 距离/时间节流（单音效最小冷却 0.6s），绝不刺耳炸音；进战斗/离城/关闭页面自动淡出停播。
2. **主城 HUD 快捷入口与「静默观礼」开关**：
   - 在主城安全区 HUD 新增轻量「庆典」入口按钮（非安全区自动隐藏），弹出紧凑庆典面板：
     - 6 款庆典道具卡片（突出置顶 `3422 ¥1 爆竹`、`3423 ¥6 醒狮`、`3424 ¥30 满城烟火`）、当前背包余量、直接「燃放/巡游」按钮；无货且 `ClientDistributionPolicy.Current.IapEnabled == true` 时显示「去百宝阁获取（跳 `tab_id = 3`）」，无版号小游戏期自动隐藏购买跳转；
     - 预设吉利话下拉/芯片选择器（8 条白名单，无输入框）；
     - 永久福气值进度条（`当前福气 / 10 / 100 / 300` 及对应 3 件纯外观状态）与「累计获赞」计数；
     - **「静默观礼」开关**（同时放在庆典 HUD 浮条右上角）：持久化至 `PlayerPrefs`，开启后立即销毁/隐藏在播粒子、醒狮特效与静音，随时可恢复。
3. **路人纯视觉头饰/光环挂点**：
   - 收到 `ClaimCityCelebrationGiftResponse(visual_buff_id > 0)` 后，在本地角色头顶 `WorldNameplate` 旁挂轻量纯视觉小标识/光环（持续至 `visual_buff_expires_at_sec`，进战自动暂停显示、回城继续、到期自动清理），0 数值、0 经济。

---

## 三、思想分析

1. **为什么升级既有 B2-2 `CityCelebration`，而不是重起炉灶新建 RPC 与服务？**
   - 四仓已把 `594/595/596` 协议、幂等账本 `kCastCityCelebration / kClaimCityCelebrationGift`、安全城校验、分线广播与单测骨架建好。复用原 RPC 仅做末尾纯追加与零绑银语义收口，改动最小、零协议号浪费、零历史代码腐烂。
2. **为什么把路人绑银彻底归 0，连「每周上限 3000」都一并撤掉？**
   - 只要还有一丝经济收益，就会在玩家心理种下“进城挂着不领就亏了”的上班感，也会引来脚本小号占满主城分线名额；彻底归 0 经济收益后，留下的 100% 是无压看戏、点醒狮讨彩头、给施放者点赞的纯粹年味与情绪互动。
3. **为什么施放者长期回馈复用 `CosmeticShowcase`（`#14/#15/#16`），而不是单做一套新称号/新成就系统？**
   - `CosmeticShowcase` 已完整打通战斗阵纹、聊天气泡、分享卡底纹的跨服权威透传与衣柜第 4 页签展示，直接挂入 10 / 100 / 300 福气自动解锁，既让玩家花 ¥1 第一发就立刻永久收获一款春节聊天气泡（极强首购正反馈），又省掉一整套重复 UI 与存储代码。
4. **为什么客户端采用“程序化粒子 + 音频兜底 + 可热换美术/音效资源”策略？**
   - 既不卡在等待外部特效/音频外包才能跑通功能，又能严格把 WebGL2 小游戏的内存与粒子数锁死在安全线内，后续美术和音频到位只需往固定目录放图/放音即可无代码升级。

---

## 四、漏洞分析与强制防线

| 编号 | 潜在漏洞 / 风险场景 | 破坏后果 | 强制防线（单测必覆盖） |
|---|---|---|---|
| **C-1** | **旧版绑银残留或四端参数漂移**（如 Python 仍发 150/350/450 绑银） | 违背 0 经济蹭包红线，小号挂城刷绑银 | C++ / Java / Python 三服统一 `bind_gold_reward = 0`、`granted_bind_gold = 0`，移除 `AddCurrency(BindGold)` 调用，并补跨服一致单测强断言 `bind_gold` 零变动 |
| **C-2** | **付费随机掉落或隐藏概率暗门** | 触发 App Store 3.1.1 / 国内抽奖拒审与口碑崩塌 | 服务端 `CastCityCelebration` / `ClaimCityCelebrationGift` 严禁引用任何 RNG；福气值与 `#14/#15/#16` 里程碑 100% 确定性累加与置位 |
| **C-3** | **连放刷屏导致主城帧率崩盘或音频炸麦** | 低端机/微信小游戏闪退，普通玩家烦躁退游 | ① 服务端每分线活跃上限硬锁 5 场 + `MessageLimiter` 限流；② 客户端硬控粒子预算（移动/WebGL ≤ 120、PC ≤ 300）与音效最多 2 轨并发；③ 浮条与面板均提供一键「静默观礼」开关 |
| **C-4** | **恶意构造非法 `blessing_template_id` 或企图注入自由文本** | 涉敏违禁词导致商店下架 | 协议只传 `uint32 blessing_template_id`（无 `string` 字段），服务端强校验 `<= 8`（否则 `kInvalidParameter`），客户端只查本地化白名单文案 |
| **C-5** | **多人反复点击同一场烟花刷爆施放者「获赞数」与致谢广播** | 广播风暴 + 假人气刷榜 | 服务端每场 `claimedPlayerIds` 集合去重（每场每人限抱拳 1 次，重复回 `kCityCelebrationAlreadyClaimed`），且点赞广播节流推送 |
| **C-6** | **玩家弱网重发同一 `client_request_id` 企图双倍加福气值或双扣道具** | 刷福气值白嫖外观或冤枉多扣灵石道具 | 沿用 `ClientRequestLedger` 完整请求指纹校验：同键同参幂等重放不扣物、不加福气；同键换道具或换模板号直接拒回 `kInvalidParameter` |
| **C-7** | **进城晚于烟花施放，或离城/进战/断线后粒子音效泄漏** | 错过正在巡游的醒狮，或战斗界面继续放爆竹 | 切入安全主城时同步活跃庆典；客户端 `CityCelebrationStage` / `CityCelebrationAudio` 监听离城、进战斗、断线、换角色与 `OnDestroy` 事件，立即回收粒子/醒狮实体并停止全部 `AudioSource` |
| **C-8** | **国内无版号小游戏端露出灵石购买按钮** | 微信/抖音小游戏直接拒审或封禁 | 庆典面板的「去百宝阁获取」按钮严格门控于 `ClientDistributionPolicy.Current.IapEnabled`，无版号小游戏端仅展示观礼与已有道具，0 充值/内购入口 |
| **C-9** | **当前多仓未提交脏工作区冲突（2026-12-08 实况）** | `xuanming-server-mmo-cpp` 现有 `Item.xlsx`、`SpiritShopGoods.xlsx`、`player_comp.proto`、`appearance_rules.h`、`player_appearance.cpp` 等 29 项未提交改动（`xuanming-server-mmo` 与 `mmorpg-client` 亦然），贸然跑全仓生成易混入他线进度 | 本轮先 100% 无冲突落盘本方案与索引；动手改表/协议/代码前先确认是否直接在当前工作树叠做或等既有工作流提交收口 |

---

## 五、步骤分析（分阶段闭环与验收门槛）

| 阶段 | 改动范围 | 验收门槛 |
|---|---|---|
| **阶段 0（本轮已完成）** | 落盘本方案 `docs/planning/fair-monetization-city-celebration-v2.md` 并运行 `gen_docs_index.py` 更新 `docs/README.md` | `python tools/scripts/gen_docs_index.py --check` 退出 0，零触碰既有脏文件 |
| **阶段 1（权威配表与协议增量）** | 编写幂等补丁脚本 `tools/scripts/city_celebration_v2_xlsx_patch.py`（新增 `Item 3422..3424`、`SpiritShopGoods 311..313`、`CosmeticShowcase 14..16`；`3418/308` 更名 `归元灵灯` 并清理绑银描述；补多语言与 Tip 文案）；尾插 `player_comp.proto`、`player_appearance.proto`；跑 `dev.bat gen` 与客户端同步 | 导表与 `proto-gen` 全绿，零删表 ID，既有位图序零变化 |
| **阶段 2（C++ 权威服闭环）** | 更新 `appearance_rules.h`、`player_appearance.cpp`（6 档时长/福气/视觉状态表、0 绑银、`blessing_template_id` 校验、永久福气值自动点亮 `#14/#15/#16`、点赞计数与节流通知、进城补推），补齐 `player_appearance_test.cpp` 单测 | 静态门禁（裸指针 + 异步回调）+ `msbuild /m:1` + `bag_test` 全绿 |
| **阶段 3（Java + Python 双服对齐）** | Java 同步契约、更新 `AppearanceState`（18..19）、`AppearanceService`、`AppearanceFeatureTest` 与 `PARITY.md`；Python 同步 `scene_appearance.py`（消除 350/450 漂移并归 0 绑银）与 `test_scene_gm_afk_appearance.py` | Java Maven 单测全绿 + Python `pytest` 全绿 |
| **阶段 4（Unity 主城演出、音效与 UI 闭环）** | 更新 `AppearanceClient.cs`、`AppearanceUiArt.cs`、`AppearanceUiRoot.CelebrationAndGift.cs`；新增 `CityCelebrationStage.cs`（烟花粒子池 + 归元城醒狮巡游实体 + 路人纯视觉头饰挂点）、`CityCelebrationAudio.cs`（程序化兜底 + 外置音频加载 + 2 轨并发限制）及主城 HUD 庆典快捷面板与「静默观礼」开关；补齐 NUnit 单测 | `client_compile_check.ps1` + NUnit（含无版号隐藏 IAP、静默开关、进战/断线回收）全绿 |
| **阶段 5（可选：美术与音效精修）** | 产出 3 款春节庆典道具图标、巡游醒狮静态/轻帧贴图、3 件福气外观切片（气泡/分享卡/阵纹）及 5 段短促 `.ogg` 音效，落位固定目录零代码换肤 | 实机主城验真：¥1 爆竹 / ¥6 醒狮巡游 / ¥30 满城烟火 + 静音切换无卡顿 |

---

## 六、执行步骤（开工标准指令清单）

1. **阶段 0（已完成）**：
   - [x] 核查四仓既有 B2-2 `CityCelebration` 实现、`Item / SpiritShopGoods / CosmeticShowcase` 现役号段、`PlayerProfileComp / AppearanceState` 尾号与归元城 `guiyuan-rebuild-20261127/navigation.json` 单连通巡游地标；
   - [x] 落盘本方案并校验 `docs/README.md` 索引。
2. **确认工作区收口策略后按序执行阶段 1 → 阶段 4**：
   - 阶段 1：`python tools/scripts/city_celebration_v2_xlsx_patch.py` → `dev_tools.ps1 -Command proto-gen-run` → `mmorpg-client/tools/gen_proto.ps1` & `gen_messageids.ps1`；
   - 阶段 2：C++ 改码 → `python tools/scripts/test_cpp_no_raw_pointer_member.py` & `test_cpp_async_callback_capture.py` → 串行编译与 `bag_test`；
   - 阶段 3：Java `ContractSync` + 改码 + `mvn test`；Python 改码 + `pytest`；
   - 阶段 4：Unity 客户端主城特效/醒狮巡游/音效/快捷面板与单测 → `tools/client_compile_check.ps1` + NUnit 回归；
   - 阶段 5（按需）：生成或交接醒狮/爆竹/烟花与 3 件福气外观素材及音效，实机联调验真后追加 `docs/PROGRESS.md`。
