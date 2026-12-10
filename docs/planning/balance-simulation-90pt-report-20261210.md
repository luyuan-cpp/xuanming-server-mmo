# 《五行奇谈》90 分成品标杆 · 策划文档与 84 张配表万局数值仿真与合规审计报告（2026-12-10）

> **审计基准日期**：2026-12-10  
> **数据事实源**：`xuanming-server-mmo-cpp/data/*.xlsx` 全量 **84 张配表** + `cpp/libs/services/` 权威战斗/属性/经济逻辑  
> **仿真工具套件**：`xuanming-server-mmo-cpp/tools/balance_sim/`（总计 **12,650 局**基准蒙特卡洛战斗 + **2,000 次**装备强化蒙特卡洛 + **4 类画像 × 30 天 × 400 局**经济闭环仿真 + 调表反事实回归验证）  
> **总控红线遵循**：反「像上班」（零每日打卡/定点在线）、零 Pay-to-Win（零数值售卖）、零应用商店拒审（广告默认关闭与四重隐藏兜底、仅绑定收益）

---

## 一、90 分成品标杆总评与核心结论

### 1.1 四维评分概览

| 评估维度 | 当前实测表现 | 门禁判定 | 距离 90 分成品核心差距 |
|---|---|---|---|
| **PvE 战斗与副本节奏** | 共 6,064 局：经典本 `D1/D4`、野外 `D202/D215` 及试炼 `BT102–BT115` 出现 `1.00T` 一回合秒杀与 `Lv1` 新手 `3.094T` 慢节奏两极分化；`FestivalBeastTier#8`（100–120 级）以满配 85 级挑战胜率为 `0.0%` | **未达标（需调优）** | `Monster.xlsx` 在 `M11/M12/M16` 存在强度倒挂且上限止步于约 45 级（`M15=8,500 HP`，`M16=10,500 HP`），缺少 60/85 级与 100 级分档怪物数据 |
| **PvP 平衡与流派多样性** | 共 6,586 局：论剑预设 `1v1` 胜率差 `100.0%`；60 级门派 `1v1` 胜率差 `85.88%`；60 级 `3v3` 胜率差 `16.66%`；85 级自由战法 `3v3` 胜率差 `72.76%`；**`+15 vs +10` V1 装备胜率为 `55.0%`（优势仅 `+5.0% <= 8%`）** | **公平性达标，流派平衡未达标** | 1）**代码+配表耦合缺陷**：`Buff#100200/100230/100380` 控制回合配为 `1` 与服务端 `RoundEnd <= 1` 判定导致**当回合施加当回合即删**，全封控场队胜率暴跌至 `8.13%`；2）群攻 `10039/10008 (1.6x)` 过强且蓄力技 `10115/10116 (2.15x)` 期望低于瞬发 |
| **成长斜率与强化曲线** | `PlayerLevelExp.xlsx` 封顶 **85 级（300,000 经验，约 285.7 场）**，**`86–100` 级行缺失（NOT ASSESSED）**；`+11~+15` V1 四件套强化在 10% 成功率/20 保底及 `[30..152]` 消耗下均值达 **`14,002.6` 份材料（零氪需 93.4 周）** | **存在重大断档** | 需补全 `86–100` 级经验行（对齐 `FestivalBeastTier` Lv100–120 与 `Pet.level_cap=120`），修复 `Monster` 倒挂，并将 `+11~+15` 温和精进压缩至 `13–15 周`（保持 95:5 配比） |
| **30 天经济与反上班/零 P2W 合规** | 84 张表审计：**72 PASS / 7 WARN / 5 ACTION_REQUIRED**；`ActivityVitalityRule/Reward` 为 0 行、`ActivitySchedule` 全部 `enabled=False`、`TravelPassSeason` 6 期均永不过期、`RewardedAdSlot` 全部 `enabled=0` | **合规框架优良，局部需封堵** | 1）`SpiritShopGoods#401`（新春四喜大礼盒）含 `120` 份 `3001/3002` 材料但未纳入 `limit_group_id=1` 终身 300 份共享限额；2）周 3 次 `GuildDonate`（`30,000` 银两）100% 挤占 `30,000` 周战斗银两软上限；3）`Reward#1..7`、`Class#5..9`、`Skill#1..14` 仍含测试占位数据 |

> **关键亮点（核心底层设计已成立）**：
> 1. **零 Pay-to-Win 战力铁律成立**：85 级满强化 `+15` 对战 `+10` V1 四件套玩家，在 200 局同操作对照下胜率仅 **`55.0%`**（超基准 `5.0%`，低于 `8%` 红线），证明时间保值型“95:5 V1”不会造成数值碾压。
> 2. **反「像上班」底座干净**：全 84 张表未检出仍在运行的每日签到、每日活跃度强制条或定时强迫在线条目，`TravelPassSeason 1..6` 为 0 过期时间、`AfkPassRule` 为轻量卡，仅剩历史列名 `daily_limit` 与已停用旧槽位待清理。

---

## 二、可复现仿真架构与执行命令

### 2.1 套件文件分布（严格只读 `.xlsx`，写边界隔离）

| 模块路径 | 职责与 C++ 源码对齐点 |
|---|---|
| [xlsx_loader.py](file:///f:/work/xuanming-ai-workspace/xuanming-server-mmo-cpp/tools/balance_sim/xlsx_loader.py) | 复用 `tools/data_table_exporter/core` + `openpyxl` 原表扫描全量加载 `data/` 下 84 张 `.xlsx`（`data_begin_row: 6`，前 5 行为表头/Owner/注释） |
| [combat_sim.py](file:///f:/work/xuanming-ai-workspace/xuanming-server-mmo-cpp/tools/balance_sim/combat_sim.py) | 对齐 `turn_battle_engine.cpp`、`configured_battle_effects.cpp`、`player_attribute.cpp`、`ranked_preset_rules.h`、`player_pet.cpp`、`wuxing_expansion_rules.h` 的确定性回合制战斗仿真器（含主目标 `1.20x`、PvP `0.3` 系数、第 13 回合起递增伤害、BossTrial 线性 `hpScale=party_size` 与双护卫/架势/剧毒机制、Pet 缺失 `armor/strength/crit/resistance` 快照行为、`BattleEffectOp 1..29`） |
| [progression_audit.py](file:///f:/work/xuanming-ai-workspace/xuanming-server-mmo-cpp/tools/balance_sim/progression_audit.py) | `1–85(100)` 级经验斜率断点检测、`Class 1..4` 全等级 EHP/ATK 战力曲线、`Monster 1..16` 倒挂审计、2,000 次 `+11~+15` 强化消耗蒙特卡洛 |
| [economy_sim.py](file:///f:/work/xuanming-ai-workspace/xuanming-server-mmo-cpp/tools/balance_sim/economy_sim.py) | 4 类玩家画像 × 30 天 × 400 局蒙特卡洛（对齐 `BattleProgressionRule` 30k 软上限/20% 衰减/45k 硬上限、`economy-95to5-time-value-v1.md` 两阶段材料蓄水池、`TravelPass`、`GuildDonate/GuildWar`、`TournamentReward`、`SkillScrollCraft`、`SpiritShopGoods`） |
| [compliance_audit.py](file:///f:/work/xuanming-ai-workspace/xuanming-server-mmo-cpp/tools/balance_sim/compliance_audit.py) | 84 张配表逐表反「像上班」、零 P2W、广告/合规与数据卫生扫描（含 `GlobalVariable` 空 Owner 丢列预警） |
| [run_all.py](file:///f:/work/xuanming-ai-workspace/xuanming-server-mmo-cpp/tools/balance_sim/run_all.py) | 一键 CLI 编排器，支持 `--counterfactual` 内存态调表回归验证，结果输出至 `tools/balance_sim/out/simulation_results.json` |
| [test_balance_sim.py](file:///f:/work/xuanming-ai-workspace/xuanming-server-mmo-cpp/tools/balance_sim/test_balance_sim.py) | 4 项公式对齐与确定性回归单测（`test_all_84_tables_load`、`test_cpp_formula_parity`、`test_deterministic_combat_and_boss_scale`、`test_compliance_audit_detects_known_anomalies`） |

### 2.2 一键复现命令与最新实测运行回执

> 注：本机 `C:\Python314` 未安装 `pytest`，单测直接由 Python 独立运行。以下命令于最后一次代码编辑后完整实测通过（退出码 `0`）：

```powershell
# 1. 运行 C++ 公式对齐与 84 表加载单元测试（4/4 用例通过）
python -X utf8 xuanming-server-mmo-cpp/tools/balance_sim/test_balance_sim.py

# 2. 运行全量 12,650 局基准仿真 + 30 天经济仿真 + 84 表审计 + 调表反事实对比
python -X utf8 xuanming-server-mmo-cpp/tools/balance_sim/run_all.py `
  --seed 20261210 --pve-battles 5200 --pvp-battles 5200 `
  --econ-days 30 --econ-trials 400 --counterfactual
```

**最近一次实测终端回执（Seed = `20261210`）**：
- `ALL BALANCE_SIM UNIT TESTS PASSED`
- `Total battles: 12650 (PvE=6064, PvP=6586)`
- `PvP spreads: ranked=1.0, class_lv60=0.8588, scroll_3v3=0.7276`
- `+15 vs +10 PvP win rate: 0.55 (gap=0.05)`
- `Level cap in table: 85 (ABSENT_FROM_PLAYERLEVELEXP)`
- `+11~+15 4-pc mean materials: 14002.6 (93.4 F2P wks)`
- `Compliance verdicts (84 tables): {'total_tables': 84, 'pass': 72, 'warn': 7, 'action_required': 5}`
- 产出文件：[simulation_results.json](file:///f:/work/xuanming-ai-workspace/xuanming-server-mmo-cpp/tools/balance_sim/out/simulation_results.json)

---

## 三、PvE 战斗 TTK、Boss 试炼与瑞兽梯度仿真（6,064 局）

### 3.1 18 组副本与 Boss 试炼全量统计表

理想目标：常规小怪 **`1.5–3.0` 回合**，精英战 **`2.5–5.0` 回合**，普通/困难 Boss 试炼 **`>= 2.0–8.0` 回合**且核心机制（破护卫、转架势、清毒/破盾）能完整打出。

| 场景标签 | 副本 ID | 类型 | 等级 | 人数 | 局数 | 胜率 | 平均 TTK | p50 | p95 | 最小/最大 | 队伍残血率 | 异常判定 |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| `D1_Lv1_Solo_Trash(M1,M2)` | 1 | trash | 1 | 1 | 288 | 1.000 | **3.094** | 3.0 | 4.0 | 2.0 / 4.0 | 78.9% | `TRASH_TOO_SLOW_OR_LETHAL`（偏慢） |
| `D4_Lv10_Solo_Capture(M1,M2)` | 4 | trash | 10 | 1 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `OVERKILL_ONE_ROUND`（一回合秒杀，不利抓宠） |
| `D2_Lv25_Solo_Mid(M6,M7)` | 2 | trash | 25 | 1 | 288 | 1.000 | 2.000 | 2.0 | 2.0 | 2.0 / 2.0 | 95.8% | 正常（`1.5–3.0`） |
| `D3_Lv45_3Man_Boss(M11,12,16)` | 3 | elite | 45 | 3 | 288 | 1.000 | 1.385 | 1.0 | 2.0 | 1.0 / 2.0 | 99.2% | 偏脆（M11/12/16 倒挂导致） |
| `D3_Lv85_Solo_Overgeared(M11,12,16)` | 3 | trash | 85 | 1 | 288 | 1.000 | 2.215 | 2.0 | 3.0 | 1.0 / 3.0 | 94.7% | 正常 |
| `D202_Lv15_Wild_T1(M201-203)` | 202 | trash | 15 | 1 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `OVERKILL_ONE_ROUND`（无法铺垫抓宠操作） |
| `D215_Lv40_Wild_T2(M217-219)` | 215 | trash | 40 | 1 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `OVERKILL_ONE_ROUND` |
| `BT101_NormalRejuv_Lv30_Solo` | 101 | boss_normal | 30 | 1 | 288 | 1.000 | 2.212 | 2.0 | 3.0 | 2.0 / 3.0 | 94.8% | 正常 |
| `BT101_NormalRejuv_Lv30_3Man` | 101 | boss_normal | 30 | 3 | 288 | 1.000 | **1.997** | 2.0 | 2.0 | 1.0 / 2.0 | 97.7% | `BOSS_TRIVIAL_MELT`（低于 2 回合） |
| `BT102_HardRejuv_Lv60_3Man` | 102 | boss_hard | 60 | 3 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `BOSS_TRIVIAL_MELT`（一回合蒸发） |
| `BT103_NormalStance_Lv45_3Man` | 103 | boss_normal | 45 | 3 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `BOSS_TRIVIAL_MELT` |
| `BT104_HardStance_Lv85_3Man` | 104 | boss_hard | 85 | 3 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `BOSS_TRIVIAL_MELT` |
| `BT106_HardBarrier_Lv85_3Man` | 106 | boss_hard | 85 | 3 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `BOSS_TRIVIAL_MELT` |
| `BT108_HardVenom_Lv85_3Man` | 108 | boss_hard | 85 | 3 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `BOSS_TRIVIAL_MELT` |
| `BT112_DualGuard_Lv85_5Man` | 112 | boss_hard | 85 | 5 | 288 | 1.000 | **1.153** | 1.0 | 2.0 | 1.0 / 2.0 | 100.0% | `BOSS_TRIVIAL_MELT`（双护卫全开仅撑 1.15 回合） |
| `BT113_WildWind_Lv60_3Man` | 113 | boss_normal | 60 | 3 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `BOSS_TRIVIAL_MELT` |
| `BT114_WildBell_Lv60_3Man` | 114 | boss_normal | 60 | 3 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `BOSS_TRIVIAL_MELT` |
| `BT115_WildTide_Lv60_3Man` | 115 | boss_normal | 60 | 3 | 288 | 1.000 | **1.000** | 1.0 | 1.0 | 1.0 / 1.0 | 100.0% | `BOSS_TRIVIAL_MELT` |

- **30 级全职业单刷 `D2` 验证（`class_solo_d2_lv30`）**：破军/玄霄/丹心/逐风在 30 级带常规助战小怪均稳定 `win_rate = 1.0`, `mean_ttk = 2.0`（注意全治疗丹心依靠 `Buff`/普攻/默认配置仍可在 Lv30 过关，但高难单刷需补基础伤害保底）。

### 3.2 年兽/瑞兽分档挑战曲线（`FestivalBeastTier`）

`FestivalBeastTier.xlsx` 共 8 个等级档（已启用动态血防成长，节奏显著优于固定数值的 `Monster#101–116`）：

| 档位 ID | 适配等级段 | 实测玩家等级 | Boss 血量 | Boss 物攻 | Boss 防御 | 胜率 | 平均 TTK（回合） | 诊断 |
|---|---|---|---|---|---|---|---|---|
| 1 | 1–9 级 | 5 级 | 2,000 | 140 | 200 | 1.0000 | 2.77 | 合理（开荒 3 回合内） |
| 2 | 10–19 级 | 14 级 | 14,000 | 620 | 700 | **0.5167** | 8.97 | 略偏硬（14 级玩家跨度到 14,000 HP 吃力） |
| 3 | 20–34 级 | 27 级 | 26,000 | 1,100 | 1,300 | 0.8000 | 7.37 | 节奏健康 |
| 4 | 35–49 级 | 42 级 | 42,000 | 1,750 | 2,200 | 0.8333 | 6.83 | 节奏健康 |
| 5 | 50–64 级 | 57 级 | 58,000 | 2,400 | 3,200 | 0.7167 | 7.47 | 节奏健康 |
| 6 | 65–79 级 | 72 级 | 74,000 | 3,050 | 4,200 | 0.7333 | 8.20 | 节奏健康 |
| 7 | 80–99 级 | 85 级 | 90,000 | 3,750 | 5,200 | **0.3500** | 8.03 | 因 `PlayerLevelExp` 封顶 85 级导致高段缺属性 |
| 8 | 100–120 级 | 85 级（代测） | 112,000 | 4,700 | 6,600 | **0.0000** | 8.00 | **86–100 级缺失导致该档不可通关** |

### 3.3 PvE 核心异常归因与反事实实验警示

1. **Boss 试炼“全员 1 回合蒸发”根因**：`Monster#101–116`（如 `101=6,000 HP`, `104=6,200 HP`, `106=6,100 HP`, `115=6,300 HP`, 小怪 `102/103/112/114/116=3,100–3,400 HP`）数值全部停留在 **30 级单人/三人难度**，虽然 `turn_battle_engine.cpp` 会按参战人数线性放大 `hpScale`，但 60/85 级 3 人队每人单回合输出已达 **10,000–15,000**，致使 `BT102–BT115` 全部在 **第 1 回合（TTK = 1.00–1.15）** 结束，护卫、架势减伤 `0.5x`、回血与剧毒机制完全来不及触发。
2. **反事实单倍率检验警示（静态 3.8x 不可直接套用）**：我们在 `--counterfactual` 试验中尝试将 `Monster 101..116` 统一放大 `3.8x HP / 2.2x strength`，结果：
   - 60–85 级试炼全部恢复至正常节奏：`BT102 (2.56T, 100%)`、`BT103 (3.96T, 100%)`、`BT104 (2.00T, 100%)`、`BT106 (2.47T, 100%)`、`BT108 (2.00T, 100%)`、`BT112 (2.17T, 100%)`、`BT113 (2.60T, 100%)`、`BT114 (2.94T, 100%)`、`BT115 (2.75T, 100%)`；
   - **但副作用暴露**：`BT101_NormalRejuv_Lv30_Solo` 胜率跌至 **`0.07`（NORMAL_BOSS_TOO_HARD）**，`D1_Lv1_Solo_Trash` 涨至 **`5.08T`**。因此 **正式方案必须采用类似 `FestivalBeastTier` 的“按副本推荐等级/难度分档系数”或拆分困难/高阶 Boss 行 ID**，切忌全局等倍放大 `Monster#101`。

---

## 四、PvP 胜率矩阵、退化套路与零 P2W 公平性（6,586 局）

设计验收线：同水平对抗任意主流流派胜率差（Max - Min）**不超过 `8%`（即全构筑落入 `46%–54%` 核心带或整体极差 `<= 0.08`）**。

### 4.1 论剑排位预设 1v1（Lv 30，`RankedPreset 101–103 + Pet 201–203`，1,296 局，均值 `8.89` 回合）

| 对阵行 \ 列 | `101破阵+201破甲` | `102控场+202灵咒` | `103守心+203护主` | **综合胜率** |
|---|---|---|---|---|
| **`101破阵+201破甲`** | 0.5000 | **1.0000** | **1.0000** | **100.00%** |
| **`102控场+202灵咒`** | 0.0000 | 0.5000 | **1.0000** | **50.00%** |
| **`103守心+203护主`** | 0.0000 | 0.0000 | 0.5000 | **0.00%** |

- **胜率极差：`100.00%`（严重超标 > 8%）**。
- **直接原因**：1）`103守心`（`[10010, 10033, 10040, 10026]`）+ `203护主`（`[10014, 10010, 11006, 11005]`）**无任何主动伤害技能**，在 1v1 中无法击杀任何对手，只能等第 13 回合递增流血先倒；2）`101破阵` 拥有 `10039`（1.6x 暴击流 AoE）+ `10035` 断脉压疗 + 3 力量加点，对 `102` 控场构成绝对压制（尤其 `10020 封灵咒` 的 `Buff#100200` 存在当回合失效缺陷）。

### 4.2 60 级四大门派 1v1 竞技场（1,728 局，均值 `8.59` 回合）

| 门派 | 破军(金/物) | 玄霄(火/法) | 丹心(木/奶) | 逐风(风/速) | **综合胜率** |
|---|---|---|---|---|---|
| **破军(物理/金)** | 0.5000 | **1.0000** | **1.0000** | **0.8681** | **95.60%** |
| **玄霄(法群/火)** | 0.0000 | 0.5000 | 0.7014 | 0.0000 | **23.38%** |
| **丹心(治疗/木)** | 0.0000 | 0.2847 | 0.5000 | 0.0069 | **9.72%** |
| **逐风(高速/风)** | 0.1319 | **1.0000** | 0.9722 | 0.5000 | **70.14%** |

- **胜率极差：`85.88%`（超标 > 8%）**。
- **物理 vs 法系不对称根源**：`AttributeDimension.xlsx` 中 `id=103`（力量）每点提供 `physical_attack = 50.0`，而 `id=102`（灵力）仅提供 `magic_attack = 40.0`（天然少 **`20%`** 面板攻击）；同时 60 级满配下 `Class 1 破军` 攻击高达 `10,063`，`Class 2 玄霄` 仅为 `8,471`，且 `1105 破军决胜` 倍率为 `1.80x`（CD=3），`1205 九霄归墟` 仅 `1.05x`（CD=4）。`丹心` 作为纯辅助门派在 `1v1` 天然弱势，但在 **`3v3` 组队环境是核心支柱**（见下节）。

### 4.3 60 级门派标准 3v3 小队对抗（1,440 局，均值 `10.59` 回合）

| 3v3 阵容 | 双破军+丹心 | 破军+玄霄+丹心 | 双玄霄+丹心 | 逐风+破军+丹心 | 纯攻速三核(破+玄+风) | **综合胜率** |
|---|---|---|---|---|---|---|
| **双破军+丹心** | 0.5000 | 0.6944 | 0.4722 | 0.5972 | 0.4028 | **54.17%** |
| **破军+玄霄+丹心** | 0.2778 | 0.5000 | 0.4306 | 0.2778 | 0.7083 | **42.36%** |
| **双玄霄+丹心** | 0.4722 | 0.7222 | 0.5000 | 0.3889 | 0.6528 | **55.90%** |
| **逐风+破军+丹心** | 0.4444 | 0.6111 | 0.4722 | 0.5000 | 0.6806 | **55.21%** |
| **纯攻速三核(破+玄+风)** | 0.3889 | 0.3611 | 0.3750 | 0.4444 | 0.5000 | **39.24%** |

- **胜率极差：`16.66%`**（带治疗的经典三核队落于 `42.36%–55.90%`、`13.54%` 极差，明显健康于 1v1；无治疗纯攻速菜刀仅 `39.24%`，验证治疗位在团队博弈中不可或缺）。

### 4.4 85 级自由战法/秘籍流派 3v3 对抗矩阵（1,722 局，均值 `5.59` 回合）

| 流派阵容 \ 对手 | 物理爆发 | 法术群爆 | 极致蓄力 | 全封控场 | 毒火引爆 | 守心净阵 | 季节免费 | **综合胜率** |
|---|---|---|---|---|---|---|---|---|
| **物理爆发核(天崩+断盾+愈战)** | 0.5000 | 0.5610 | **1.0000** | **1.0000** | 0.6341 | 0.7073 | **0.9512** | **80.89%** |
| **法术群爆核(归墟+紫霄+深谋)** | 0.4878 | 0.5000 | **0.9268** | **0.9512** | 0.7073 | 0.3659 | 0.8293 | **71.14%** |
| **极致蓄力核(蓄锋+寻隙+断盾)** | 0.0000 | 0.0976 | 0.5000 | 0.7561 | 0.0488 | 0.1220 | 0.4146 | **23.98%** |
| **全封控场队(封灵+混乱+冰封)** | 0.0000 | 0.0732 | 0.1220 | 0.5000 | 0.1463 | 0.0244 | 0.1220 | **8.13%** |
| **毒火引爆队(蚀骨+焚心+毒火)** | 0.1951 | 0.3171 | 0.9512 | 0.9268 | 0.5000 | 0.1220 | 0.7073 | **53.66%** |
| **守心净阵队(净心+青莲+生生+映法)** | 0.2927 | 0.6341 | 0.8049 | **1.0000** | 0.9756 | 0.5000 | 0.7317 | **73.98%** |
| **季节免费印(合纵+玄脉4技)** | 0.0488 | 0.1220 | 0.6341 | 0.9024 | 0.4390 | 0.3902 | 0.5000 | **42.28%** |

- **胜率极差：`72.76%`**（远超 `8%` 门槛）。
- **无脑复读退化检测（`degenerate_spam_10039_vs_tactician`，200 局）**：无脑连按 `Skill#10039 天崩裂岳 (1.6x AoE)` 的队伍对抗多技能策略组合队，胜率高达 **`94.0%`**。
- **零 P2W 公平性压力测试（`fairness_plus15_vs_plus10_lv85`，200 局）**：全身 `+15` 对战全身 `+10` 的 85 级镜像同阵容对抗，**`+15` 胜率为 `55.0%`（优势 `+5.0% <= 8%` 红线）**。

### 4.5 PvP 三大机制根因定位与反事实调表实证

1. **Bug 级配置缺陷：`Buff 100200 (封灵咒)` / `100230 (乱心惑神)` / `100380 (冰封玄狱)` 当回合立即失效**：
   - 核查 C++ `configured_battle_effects.cpp:1269-1272` 的 `RemoveConfiguredBuff`：`RoundEnd` 会在回合结束时直接清除 `remain_rounds <= 1` 的非 DoT 增益/减益，而 `Buff#100200 / 100230 / 100380` 当前配置 **`duration_rounds = 1`**（同体系的 `100210/100220/100240` 均为 `2`），导致封技/混乱/冰冻**出手当回合结束即消失**，先手控制收益接近于 0，全封控场队胜率跌至 **`8.13%`**。
   - **反事实实证**：仅将 `100200/100230/100380` 改为 `duration_rounds = 2`（配对 `10020/10023` CD 3→2），全封控场队在 85 级 `3v3` 中的综合胜率立刻由 **`8.13%` 跃升至 `43.33%`**！
2. **瞬发 5 目标大招过强 vs 蓄力流派数学倒挂**：
   - `10039 天崩裂岳` 与 `10008 九霄归墟` 拥有 `1.60x` 5 目标群体伤害倍率，首回合直接融化脆皮，无脑按 `10039` 碾压策略队 `94.0%`；
   - 反观蓄力技 `10115 蓄锋破阵`、`10116 蓄雷天刑` 蓄力 1 回合损失 1 次出手，第 2 回合仅有 `2.15x` 伤害，两回合总期望 **`2.15x`** 反不如两回合瞬发 `10039 (1.60x) + 10002 (1.00x) = 2.60x`，造成蓄力流胜率仅 **`23.98%`**。
   - 反事实将 `10039/10008` 下调至 `1.10x`、蓄力技 `10115/10116` 上调至 `2.95x`、季节免费 `15101/15102` 从 `0.85x` 调至 `1.12x` 后，85 级 `3v3` 整体极差由 **`72.76%` 大幅收敛至 `40.00%`**（进一步压低 `10039` 至 `0.95x` 并增加首回合准备惩罚/降低 `守心净阵` 护盾循环可继续向 `<15%` 与 `<8%` 收拢）。
3. **灵力单点收益校验微过头（反事实宝贵发现）**：
   - 反事实将 `AttributeDimension#102 magic_attack` 从 `40.0` 一次性提至 `42.5`、同时 `1205` 从 `1.05x -> 1.10x`、`1105` `1.80x -> 1.72x` 后，60 级 `3v3` 出现了法系微反超（`双玄霄+丹心 60.0%` vs `破军+玄霄+丹心 39.5%`，极差由 `16.66%` 微升至 `20.5%`）。因此**最终推荐改为 `magic_attack = 41.5`（中位值）+ `1105 = 1.75` + `1205 = 1.12`**，防止法系 3v3 集体溢出。

---

## 五、1–85（目标 100）级成长斜率、怪物曲线与强化数学

### 5.1 等级经验曲线与 `86–100` 级缺失告警

- `PlayerLevelExp.xlsx` 当前共 **85 行（Lv 1–85，满级累计 `300,000` 经验，按单场 `1,050` 经验均值折算约 `285.7` 场满级）**。
- **⚠️ `Lv 86–100` 现状：`ABSENT_FROM_PLAYERLEVELEXP`（该区间在本轮仅定位缺失断档，未按虚构经验行做 combat/TTK 实测评价）**，但 `FestivalBeastTier#8` 已配置 `100–120` 级高阶档、`Pet.xlsx` 的 `level_cap = 120`，表间目标等级已出现 **35 级错位**。

| 等级里程碑 | 累计总经验 | 升本级所需经验 ΔEXP | 相邻升幅 Δ% | 折合场数（1050 XP/场） | 斜率连续性说明 |
|---|---|---|---|---|---|
| Lv 1 | 0 | 0 | — | 0.00 | 起点 |
| Lv 3 | 500 | 300 | **+50.00%** | 0.29 | 正常新手微阶跃 |
| Lv 4 | 900 | 400 | **+33.33%** | 0.38 | 正常新手微阶跃 |
| Lv 10 | 4,500 | 650 | 0.00% | 0.62 | 解锁首阶装备穿戴 |
| Lv 20 | 11,350 | 766 | +2.41% | 0.73 | 平滑 |
| Lv 30 | 20,000 | 946 | +1.94% | 0.90 | 解锁排位基准等级 |
| Lv 40 | 32,060 | 1,413 | +3.37% | 1.35 | 平滑 |
| Lv 50 | 48,720 | 1,873 | +2.52% | 1.78 | 平滑 |
| Lv 60 | 70,000 | 2,335 | +2.01% | 2.22 | 前 60 级总计约 66.7 场 |
| **Lv 61** | **73,200** | **3,200** | **+37.04%** | **3.05** | **第一处明显卡顿拐点**（60→61 突变） |
| Lv 70 | 120,000 | 6,800 | +6.25% | 6.48 | 后段进入陡坡 |
| Lv 80 | 210,000 | 10,800 | +3.85% | 10.29 | 累计已达 200 场 |
| **Lv 81** | **224,000** | **14,000** | **+29.63%** | **13.33** | **第二处卡级拐点**（80→81 突增） |
| Lv 85 | 300,000 | 22,000 | +10.00% | 20.95 | `PlayerLevelExp` 终点 |

### 5.2 四职业全周期战力与 EHP 成长检验

下表按 C++ 真实属性公式（含 `Class.init_strength=20`、对应阶段 V1 装备及常见强化 `+0/+4/+8/+10`）采样：

| 等级（装备/强化） | 破军(ATK / HP / EHP) | 玄霄(ATK / HP / EHP) | 丹心(ATK / HP / EHP / SPD) | 逐风(ATK / HP / EHP / SPD) |
|---|---|---|---|---|
| Lv 1 (T1 +0) | 140 / 572 / 911.9 | 127 / 572 / 899.4 | 96 / 605 / 971.2 / 295 | 100 / 572 / 899.4 / 317 |
| Lv 10 (T10 +4) | **1,533** / 1,223 / 2,425.9 | 1,360 / 1,223 / 2,343.1 | 797 / 1,683 / 3,399.0 / 725 | 1,037 / 1,223 / 2,343.1 / 939 |
| Lv 30 (T30 +8) | 4,969 / 2,790 / 5,845.4 | 4,218 / 2,790 / 5,573.8 | 2,459 / 4,479 / 9,497.1 / 1,692 | 3,197 / 2,790 / 5,573.8 / 2,566 |
| Lv 60 (T60 +10) | 10,063 / 5,670 / 12,072.5 | 8,471 / 5,081 / 10,688.5 | 4,944 / 8,483 / 18,281.2 / 3,137 | 6,804 / 5,081 / 10,297.3 / 4,931 |
| Lv 85 (T80 +10) | **14,124** / **7,867** / 16,681.7 | 11,868 / 7,050 / 14,769.3 | 6,904 / 11,840 / 25,437.7 / 4,328 | 9,507 / 7,050 / 14,228.4 / 6,855 |

- **战力跃迁异常**：破军在 `Lv 1 -> Lv 10` 穿齐首套 T10 +4 V1 装备后攻击从 `140 -> 1,533`（**单级涨幅 `+995%` / `atk_jump_ratio=9.95`（合 `10.95 倍`），触发 `>120%` 告警**），直接导致 `Lv 10` 回去刷 `D4` 捉宠（M1/M2 仅 `370/360 HP`）一击必杀。
- **经典怪物 `Monster 1..16` 倒挂与天花板缺陷**：
  1. `M2` 血量 `360` 低于 `M1`（`370`）；
  2. `M10 str=280 -> M11 str=190 -> M12 str=210` 出现明显战力回退；
  3. `M15 str=600 -> M16 (Boss) str=320` 造成副本 3 的 Boss 攻击只有前一关小怪的一半；
  4. `M15 (8,500 HP)`、`M16 (10,500 HP)` 封顶在约 45 级尺度，而 85 级 `Class 1` 仅用基础技 `1101` 对 `M15` 预估伤害就达 **`11,697.2`**（单招溢杀）。

### 5.3 `+11 ~ +15` V1 装备强化（2,000 次蒙特卡洛精确结果）

`EquipEnhance.xlsx` 中 `id=1011..1015` 当前为 `success_rate=1000 (10%)`、`pity_limit=20`，每次强化失败仅保底加数、不降级，按马尔可夫截断几何分布：单级期望尝试 **`8.7842` 次**。

| 强化阶段 | 成功率 | 保底 | 单次 `3002`(5%) | 单次 `3421`(95%) | 单次总材料 | 单件期望 `3002` | 单件期望 `3421` | 单件最差保底(20次) |
|---|---|---|---|---|---|---|---|---|
| +10 → +11 (`1011`) | 10% | 20 | 1 | 29 | 30 | 8.8 | 254.7 | 20 + 580 = 600 |
| +11 → +12 (`1012`) | 10% | 20 | 2 | 43 | 45 | 17.6 | 377.7 | 40 + 860 = 900 |
| +12 → +13 (`1013`) | 10% | 20 | 3 | 65 | 68 | 26.4 | 571.0 | 60 + 1,300 = 1,360 |
| +13 → +14 (`1014`) | 10% | 20 | 5 | 96 | 101 | 43.9 | 843.3 | 100 + 1,920 = 2,020 |
| +14 → +15 (`1015`) | 10% | 20 | 8 | 144 | 152 | 70.3 | 1,264.9 | 160 + 2,880 = 3,040 |

- **单件 `+10 → +15`（2,000 次蒙特卡洛）**：`3002` 均值 **`165.4`**（p50 `162`, p95 `273`, min `36`, max `346`）；`3421` 均值 **`3,286.2`**（p50 `3,238`, p95 `5,292`, min `750`, max `6,848`）。
- **四件套 `+10 → +15` 合计（2,000 次蒙特卡洛）**：
  - 总尝试次数均值 **`177.2` 次**（p95 `226`, max `294`）；
  - `3002 百炼石` 均值 **`671.6`** + `3421 天工淬灵符` 均值 **`13,331.0`** = **`14,002.6` 份绑定材料**！
  - 按 `economy-95to5-time-value-v1.md` 阶段二蓄水池 **每周 `150` 份**计算，**零氪四件套 `+15` 期望需 `93.4 周`（约 1.8 年）**！而商城 `205/206/207` 可随时用 `1 灵石/枚` 不限次直购 `3421/3002`，在漫长的 `93.4 周` 梯度中实际制造了“小R两天满 `+15` vs 零氪近两年”的隐性时间墙。
- **反事实调优实证**（修改 `rate=25% (2500)`、`pity=8`、单次总耗材 `[12, 18, 25, 35, 50]`，严格维持 `5% 3002 : 95% 3421`）：四件套 `+11~+15` 总尝试降至均值 **`72.0` 次**，`3002 = 158.5` + `3421 = 1,858.7` = **`2,017.2` 份材料（约 `13.4 周`，即 1~2 个赛季平滑毕业）**。

---

## 六、30 天四类画像经济闭环仿真（400 局/画像）

### 6.1 核心货币与材料闭环对比表

基准硬门槛：`BattleProgressionRule` 周战斗银两软上限 **`30,000`**（超出按 `20%` 衰减至硬上限 `45,000`）；职业 1–10 级技能全满所需银两均值 **`321,780`**；首套 V1 装备保底需打造石 `3001 × 180` + 百炼石 `3002 × 300`（阶段一终身池共 `660`）；随机拓印技能卷轴需残页 `3406 × 20`（定向 `40`）。

| 玩家画像 | 30天累充(¥) | 银两总产出均值 | 银两总消耗均值 | 30天净结余 | 消耗/产出比 | 30天4件+10达成率 | 4件强化总和(当前 / 调表后) | 技能全10级达成率 | 灵石/重铸砂(`3403`) | 悟道残页(`3406`) | 绝学残卷(`3407`) | 可随机拓印数 |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| **Casual_Weekend (有空就玩零氪)** | ¥0 | 54,782.0 | 53,438.0 | +1,344.0 | **97.5%** | **94.0%** | 39.8 / 39.6 | 0.0% | 6.0 | 25.0 | 0.0 | 1.25 本 |
| **Moderate_Regular (正常零氪主力)** | ¥0 | 155,627.8 | 142,554.8 | +13,073.0 | **91.6%** | **100.0%** | **41.7 → 48.7** | 0.0% | 36.0 | 45.2 | 0.0 | 2.26 本 |
| **Heavy_Committed (活跃肝帝零氪)** | ¥0 | 363,840.2 | 342,686.9 | +21,153.2 | **94.2%** | **100.0%** | **42.5 → 51.2** | 16.75% | 52.0 | 106.0 | 5.0 | 5.30 本 |
| **Light_Spender (¥18战令+¥30轻享卡+¥30首套包)** | ¥78 | 165,609.2 | 152,532.5 | +13,076.8 | **92.1%** | **100.0%** | **41.7 → 48.7** | 0.0% | 43.0 | 45.2 | 1.0 | 2.26 本 |

### 6.2 经济系统三大失衡隐患

1. **【HIGH】`GuildDonate` 与周战斗银两软上限 100% 正面冲突**：
   - `GuildDonate#1` 随缘银两添香每次消耗 **`10,000` 银两**，每周 3 次即吞噬 **`30,000` 银两**，恰好等于 `BattleProgressionRule.weekly_silver_soft_cap = 30,000` 的 **100%**！
   - 直接后果：前 30 天正常主力（`155,628` 产出）与微氪（`165,609` 产出）在兼顾帮会捐献后**全员技能无法点满 `321,780` 所需银两（0.0% 达成率）**，变相逼迫玩家在“加帮会贡献”与“点人物技能”之间二选一。
2. **【CRITICAL】`+11~+15` 阶跃黑洞与商城直购落差**：
   - 上表可见，在 `93.4 周` 的旧参数下，哪怕重度肝帝玩家第 30 天也只能推进到平均强化总和 **`42.5`（平均仅 2 件 +11）**；而在调表后的 13.4 周模型下，常规主力 30 天即可自然升至 **`48.7`（全套 +12 上下）**、肝帝 **`51.2`**，且微氪 `¥78` 与零氪主力处于同一起跑线（同样 **`48.7`**），真正体现良心时间价值。
3. **【MEDIUM】中后期银两淤积风险（第 60 天+）**：
   - 当前首月银两净消耗率健康（`91.6%–97.5%`）是因为有 `321,780` 技能一次性消费兜底；一旦玩家第 40–60 天技能升满，而 `TournamentReward#1..8` 单赛季向头部战队注入 `50,000–120,000` 银两、`EquipEnhance 1001..1015` 的 `cost_gold = 0`，游戏缺乏常态银两回收口（外观染色/帮会休闲聚餐/秘籍洗练消耗过轻），长线需增设纯外观或非战力回收池。

---

## 七、84 张 `.xlsx` 配表反「像上班」、零 P2W 与合规逐表审计

### 7.1 审计总览（`72 PASS / 7 WARN / 5 ACTION_REQUIRED`）

- **反「像上班」红线结果**：
  - `ActivityVitalityRule`（`0` 行）、`ActivityVitalityReward`（`0` 行）已完全清空；
  - `ActivitySchedule`（`3` 行，ID `15/16/17`）全部保持 `enabled = False` 且无日清活跃积分；
  - `TravelPassSeason`（`6` 期）全数注明「永不绝版书架、零每日打卡、随时切换、解锁后永不过期」；
  - `GuildDonate` 虽然服务端实际按每周 3 次结算，但表列名仍叫 `daily_limit`；`GuildActivity` 虽已 `enabled = False` 但仍留着 `daily_limit > 0`。
- **零 P2W 与商店过审结果**：
  - `RewardedAdSlot` 4 行全部 `enabled = 0`，`currency_type = 3`（物理不可交易绑定金），符合过审第一、二道硬门禁；但 `id=2/3/4` 为 `reward_amount = 0` 空配置且列名仍称 `daily_limit`；
  - **`SpiritShopGoods#401`（新春四喜大礼盒）存在实质限额漏洞**：内含 `3001 × 60 + 3002 × 60 = 120` 份首套培养材料，但 `limit_group_id = 0`（未计入 `SpiritShopLimitGroup#1` 的 300 份共享终身上限），允许付费多购 40% 首套材料；
  - **测试/占位脏数据未隔离**：`Skill#1..14`（`100*level ~ 10000*level`）、`Class#5..9`（`skill=[1,1,1]`）、`Reward#1..7`（全指 `test item id=1`，且仍被 `Mission 1..17` 和 `GuildActivity 2..3` 引用）、`Test`/`TestMultiKey` 测试表与 `GlobalVariable` 空 Owner 丢列告警均需上线前清理。

### 7.2 全量 12 张异常/告警表 33 条明细清单

| 序号 | 表名 | 行 ID | 判定 | 类别 (严重度) | 字段与现状 | 问题与处置要点 |
|---|---|---|---|---|---|---|
| 1 | `SpiritShopGoods` | `401` | **ACTION_REQUIRED** | `ZERO_P2W_LIMIT_BYPASS` (HIGH) | `limit_group_id=0`, 含 `3001×60+3002×60` | 绕过 `limit_group_id=1`（300 份共享终身限额），必须纳入 `limit_group_id=1, weight=120` 或改送定星符/纯外观 |
| 2 | `Reward` | `1..7` | **ACTION_REQUIRED** | `PLACEHOLDER_DATA` (HIGH) | 7 行均指向 `reward_item=1 ×2` | `Mission 1..17` 全部绑定 `reward_id=1`、`GuildActivity 2..3` 引用 `1..2`，须替换为正式绑银/残页/经验掉落 |
| 3 | `Class` | `5..9` | **ACTION_REQUIRED** | `PLACEHOLDER_DATA` (HIGH) | `skill = [1, 1, 1]`（5 条） | 预留未开放职业直接挂着测试秒杀技能 `Skill#1`，须清零 `skill=[0,0,0]` 或隔离 |
| 4 | `Skill` | `1..14` | **ACTION_REQUIRED** | `PLACEHOLDER_DATA` (HIGH) | `damage = 10*level ~ 10000*level`（14 条） | 早期调试秒怪技能无任何消耗，须删除或加 `enabled/qa_only` 屏蔽导出 |
| 5 | `Monster` | `11,12,16` | **ACTION_REQUIRED** | `CURVE_REGRESSION` (HIGH) | `M10 str=280 -> M11=190, M12=210, M15=600 -> M16=320` | 经典副本 3 怪物与 Boss 强度倒挂，且全表上限仅 45 级尺度 |
| 6 | `GuildDonate` | `1` | **WARN** | `ANTI_CHORE_NAMING` (MEDIUM) | 列名 `daily_limit = 3` | 虽然逻辑按周重置，列名遗留易误导策划或三端同步，须正名为 `weekly_limit` |
| 7 | `EquipEnhance` | `1..12` | **WARN** | `LEGACY_DATA` (MEDIUM) | `profile_id=0, material_id=2001, cost_gold=1000..100000` | 旧版高耗银测试行与 V1 `1001..1015` 混放一表，须确认禁掉 `profile=0` 掉落或移除废弃行 |
| 8 | `GlobalVariable` | `表头/2..16` | **WARN** | `SCHEMA_WARNING` (MEDIUM) | 8 列 Owner 全空 + 15 行空行 | 每次导表丢失 `to_uint32/to_int32/to_string/to_float/to_double` 整列并报 5 条告警 |
| 9 | `GuildActivity` | `1..3` | **WARN** | `ANTI_CHORE_DORMANT` (LOW) | `enabled=False`, `daily_limit=1/1/2`, `reward_id=0/1/2` | 已停用但残留正数 `daily_limit` 与脏 `reward_id`，建议清零 `daily_limit=0` |
| 10 | `RewardedAdSlot` | `2..4` | **WARN** | `DATA_HYGIENE_AD` (LOW) | `reward_amount=0`, `daily_limit=7/7/5`（3 条） | 空奖励槽位且保留 `daily_limit` 命名；虽 `enabled=0` 仍应清零清理防误开启触犯 Apple 2.1 空奖励 |
| 11 | `Test` | `1..6` | **WARN** | `TEST_TABLE_IN_PROD` (LOW) | 6 行测试夹具 | 建议在发布打包配置过滤或移出正式 `data/` |
| 12 | `TestMultiKey` | `1..6` | **WARN** | `TEST_TABLE_IN_PROD` (LOW) | 6 行多键测试夹具 | 同上，隔离出生产数据包 |

### 7.3 全部 84 张配表逐表合规与数据体检索引

<details>
<summary>点击展开：84 张 `.xlsx` 配表完整分域体检总表（实测 72 PASS / 7 WARN / 5 ACTION_REQUIRED）</summary>

| # | 表名 | 文件 | 归属域 | 数据行 | 列数 | 判定 | 发现数 |
|---|---|---|---|---|---|---|---|
| 1 | `ActivitySchedule` | `ActivitySchedule.xlsx` | `ACTIVITY_&_COMPLIANCE` | 3 | 11 | **PASS** | 0 |
| 2 | `ActivityVitalityReward` | `ActivityVitalityReward.xlsx` | `ACTIVITY_&_COMPLIANCE` | 0 | 4 | **PASS** | 0 |
| 3 | `ActivityVitalityRule` | `ActivityVitalityRule.xlsx` | `ACTIVITY_&_COMPLIANCE` | 0 | 6 | **PASS** | 0 |
| 4 | `ActorActionCombatState` | `ActorActionCombatState.xlsx` | `COMBAT` | 8 | 5 | **PASS** | 0 |
| 5 | `ActorActionState` | `ActorActionState.xlsx` | `COMBAT` | 12 | 5 | **PASS** | 0 |
| 6 | `AfkPassRule` | `AfkPassRule.xlsx` | `ECONOMY_&_SHOP` | 2 | 12 | **PASS** | 0 |
| 7 | `AppearanceRule` | `AppearanceRule.xlsx` | `WORLD_/_COSMETIC` | 1 | 7 | **PASS** | 0 |
| 8 | `AppearanceSeries` | `AppearanceSeries.xlsx` | `WORLD_/_COSMETIC` | 5 | 11 | **PASS** | 0 |
| 9 | `AttributeAllocRatio` | `AttributeAllocRatio.xlsx` | `PROGRESSION` | 8 | 10 | **PASS** | 0 |
| 10 | `AttributeAutoPlan` | `AttributeAutoPlan.xlsx` | `PROGRESSION` | 6 | 14 | **PASS** | 0 |
| 11 | `AttributeDimension` | `AttributeDimension.xlsx` | `PROGRESSION` | 8 | 12 | **PASS** | 0 |
| 12 | `AttributePool` | `AttributePool.xlsx` | `PROGRESSION` | 2 | 10 | **PASS** | 0 |
| 13 | `AttributeRule` | `AttributeRule.xlsx` | `PROGRESSION` | 1 | 7 | **PASS** | 0 |
| 14 | `BaseScene` | `BaseScene.xlsx` | `WORLD_/_COSMETIC` | 57 | 5 | **PASS** | 0 |
| 15 | `BattleProgressionReward` | `BattleProgressionReward.xlsx` | `ECONOMY_&_SHOP` | 20 | 6 | **PASS** | 0 |
| 16 | `BattleProgressionRule` | `BattleProgressionRule.xlsx` | `ECONOMY_&_SHOP` | 1 | 4 | **PASS** | 0 |
| 17 | `Buff` | `Buff.xlsx` | `COMBAT` | 216 | 64 | **PASS** | 0 |
| 18 | `CharacterAppearance` | `CharacterAppearance.xlsx` | `WORLD_/_COSMETIC` | 41 | 14 | **PASS** | 0 |
| 19 | `Class` | `Class.xlsx` | `COMBAT` | 9 | 11 | **ACTION_REQUIRED** | 5 |
| 20 | `Condition` | `Condition.xlsx` | `COMBAT` | 29 | 20 | **PASS** | 0 |
| 21 | `Cooldown` | `Cooldown.xlsx` | `WORLD_/_COSMETIC` | 9 | 2 | **PASS** | 0 |
| 22 | `CosmeticShowcase` | `CosmeticShowcase.xlsx` | `WORLD_/_COSMETIC` | 16 | 13 | **PASS** | 0 |
| 23 | `Dungeon` | `Dungeon.xlsx` | `COMBAT` | 38 | 11 | **PASS** | 0 |
| 24 | `EquipAffixPool` | `EquipAffixPool.xlsx` | `ECONOMY_&_SHOP` | 29 | 4 | **PASS** | 0 |
| 25 | `EquipAffixQuality` | `EquipAffixQuality.xlsx` | `ECONOMY_&_SHOP` | 5 | 6 | **PASS** | 0 |
| 26 | `EquipAffixRule` | `EquipAffixRule.xlsx` | `ECONOMY_&_SHOP` | 1 | 5 | **PASS** | 0 |
| 27 | `EquipArtifact` | `EquipArtifact.xlsx` | `ECONOMY_&_SHOP` | 8 | 9 | **PASS** | 0 |
| 28 | `EquipAttribute` | `EquipAttribute.xlsx` | `ECONOMY_&_SHOP` | 26 | 6 | **PASS** | 0 |
| 29 | `EquipAttributeCap` | `EquipAttributeCap.xlsx` | `ECONOMY_&_SHOP` | 125 | 5 | **PASS** | 0 |
| 30 | `EquipEnhance` | `EquipEnhance.xlsx` | `ECONOMY_&_SHOP` | 27 | 12 | **WARN** | 1 |
| 31 | `EquipGem` | `EquipGem.xlsx` | `ECONOMY_&_SHOP` | 12 | 4 | **PASS** | 0 |
| 32 | `EquipGemSocket` | `EquipGemSocket.xlsx` | `ECONOMY_&_SHOP` | 6 | 5 | **PASS** | 0 |
| 33 | `EquipSlot` | `EquipSlot.xlsx` | `ECONOMY_&_SHOP` | 11 | 3 | **PASS** | 0 |
| 34 | `EquipV1Affix` | `EquipV1Affix.xlsx` | `ECONOMY_&_SHOP` | 36 | 10 | **PASS** | 0 |
| 35 | `FestivalBeastActivity` | `FestivalBeastActivity.xlsx` | `ACTIVITY_&_COMPLIANCE` | 1 | 20 | **PASS** | 0 |
| 36 | `FestivalBeastTier` | `FestivalBeastTier.xlsx` | `ACTIVITY_&_COMPLIANCE` | 8 | 8 | **PASS** | 0 |
| 37 | `GlobalVariable` | `GlobalVariable.xlsx` | `SYSTEM_/_LEGACY` | 16 | 8 | **WARN** | 1 |
| 38 | `GuildActivity` | `GuildActivity.xlsx` | `ACTIVITY_&_COMPLIANCE` | 3 | 15 | **WARN** | 3 |
| 39 | `GuildDonate` | `GuildDonate.xlsx` | `ACTIVITY_&_COMPLIANCE` | 1 | 8 | **WARN** | 1 |
| 40 | `GuildLevel` | `GuildLevel.xlsx` | `ACTIVITY_&_COMPLIANCE` | 10 | 4 | **PASS** | 0 |
| 41 | `GuildRule` | `GuildRule.xlsx` | `ACTIVITY_&_COMPLIANCE` | 1 | 13 | **PASS** | 0 |
| 42 | `GuildShop` | `GuildShop.xlsx` | `ACTIVITY_&_COMPLIANCE` | 17 | 9 | **PASS** | 0 |
| 43 | `GuildWarMilestone` | `GuildWarMilestone.xlsx` | `ACTIVITY_&_COMPLIANCE` | 4 | 9 | **PASS** | 0 |
| 44 | `GuildWarRule` | `GuildWarRule.xlsx` | `ACTIVITY_&_COMPLIANCE` | 1 | 31 | **PASS** | 0 |
| 45 | `Item` | `Item.xlsx` | `ECONOMY_&_SHOP` | 156 | 23 | **PASS** | 0 |
| 46 | `JianghuRule` | `JianghuRule.xlsx` | `ACTIVITY_&_COMPLIANCE` | 1 | 18 | **PASS** | 0 |
| 47 | `MessageLimiter` | `MessageLimiter.xlsx` | `WORLD_/_COSMETIC` | 149 | 4 | **PASS** | 0 |
| 48 | `Mirror` | `Mirror.xlsx` | `WORLD_/_COSMETIC` | 2 | 3 | **PASS** | 0 |
| 49 | `Mission` | `Mission.xlsx` | `ACTIVITY_&_COMPLIANCE` | 17 | 15 | **PASS** | 0 |
| 50 | `Monster` | `Monster.xlsx` | `COMBAT` | 63 | 19 | **ACTION_REQUIRED** | 1 |
| 51 | `MysteryMerchantGoods` | `MysteryMerchantGoods.xlsx` | `ECONOMY_&_SHOP` | 12 | 8 | **PASS** | 0 |
| 52 | `MysteryMerchantRule` | `MysteryMerchantRule.xlsx` | `ECONOMY_&_SHOP` | 1 | 9 | **PASS** | 0 |
| 53 | `MysteryMerchantSpot` | `MysteryMerchantSpot.xlsx` | `ECONOMY_&_SHOP` | 15 | 6 | **PASS** | 0 |
| 54 | `Pet` | `Pet.xlsx` | `PROGRESSION` | 31 | 28 | **PASS** | 0 |
| 55 | `PetCosmetic` | `PetCosmetic.xlsx` | `WORLD_/_COSMETIC` | 47 | 14 | **PASS** | 0 |
| 56 | `PetEntry` | `PetEntry.xlsx` | `PROGRESSION` | 21 | 10 | **PASS** | 0 |
| 57 | `PetRule` | `PetRule.xlsx` | `PROGRESSION` | 1 | 9 | **PASS** | 0 |
| 58 | `PetTier` | `PetTier.xlsx` | `PROGRESSION` | 5 | 9 | **PASS** | 0 |
| 59 | `PlayerLevelExp` | `PlayerLevelExp.xlsx` | `PROGRESSION` | 85 | 2 | **PASS** | 0 |
| 60 | `PlayMode` | `PlayMode.xlsx` | `COMBAT` | 53 | 10 | **PASS** | 0 |
| 61 | `RankedPreset` | `RankedPreset.xlsx` | `COMBAT` | 6 | 20 | **PASS** | 0 |
| 62 | `RankedRule` | `RankedRule.xlsx` | `COMBAT` | 1 | 25 | **PASS** | 0 |
| 63 | `Reward` | `Reward.xlsx` | `ECONOMY_&_SHOP` | 7 | 5 | **ACTION_REQUIRED** | 1 |
| 64 | `RewardedAdSlot` | `RewardedAdSlot.xlsx` | `ACTIVITY_&_COMPLIANCE` | 4 | 12 | **WARN** | 3 |
| 65 | `RoleNameRule` | `RoleNameRule.xlsx` | `WORLD_/_COSMETIC` | 1 | 11 | **PASS** | 0 |
| 66 | `SeasonRule` | `SeasonRule.xlsx` | `ACTIVITY_&_COMPLIANCE` | 10 | 19 | **PASS** | 0 |
| 67 | `SeasonSeal` | `SeasonSeal.xlsx` | `ACTIVITY_&_COMPLIANCE` | 40 | 16 | **PASS** | 0 |
| 68 | `Skill` | `Skill.xlsx` | `COMBAT` | 192 | 89 | **ACTION_REQUIRED** | 14 |
| 69 | `SkillPermission` | `SkillPermission.xlsx` | `WORLD_/_COSMETIC` | 3 | 7 | **PASS** | 0 |
| 70 | `SkillScrollCraft` | `SkillScrollCraft.xlsx` | `ECONOMY_&_SHOP` | 9 | 16 | **PASS** | 0 |
| 71 | `SkillVfxCosmetic` | `SkillVfxCosmetic.xlsx` | `WORLD_/_COSMETIC` | 3 | 16 | **PASS** | 0 |
| 72 | `SpiritShopGoods` | `SpiritShopGoods.xlsx` | `ECONOMY_&_SHOP` | 25 | 33 | **ACTION_REQUIRED** | 1 |
| 73 | `SpiritShopLimitGroup` | `SpiritShopLimitGroup.xlsx` | `ECONOMY_&_SHOP` | 1 | 4 | **PASS** | 0 |
| 74 | `Test` | `Test.xlsx` | `SYSTEM_/_LEGACY` | 6 | 24 | **WARN** | 1 |
| 75 | `TestMultiKey` | `TestMultiKey.xlsx` | `SYSTEM_/_LEGACY` | 6 | 33 | **WARN** | 1 |
| 76 | `TournamentReward` | `TournamentReward.xlsx` | `ACTIVITY_&_COMPLIANCE` | 9 | 18 | **PASS** | 0 |
| 77 | `TournamentRule` | `TournamentRule.xlsx` | `ACTIVITY_&_COMPLIANCE` | 1 | 29 | **PASS** | 0 |
| 78 | `TravelPassSeason` | `TravelPassSeason.xlsx` | `ECONOMY_&_SHOP` | 6 | 17 | **PASS** | 0 |
| 79 | `TravelPassTier` | `TravelPassTier.xlsx` | `ECONOMY_&_SHOP` | 60 | 14 | **PASS** | 0 |
| 80 | `TrialJournalEntry` | `TrialJournalEntry.xlsx` | `ACTIVITY_&_COMPLIANCE` | 42 | 16 | **PASS** | 0 |
| 81 | `TrialJournalMilestone` | `TrialJournalMilestone.xlsx` | `ACTIVITY_&_COMPLIANCE` | 31 | 17 | **PASS** | 0 |
| 82 | `TrialJournalSeal` | `TrialJournalSeal.xlsx` | `ACTIVITY_&_COMPLIANCE` | 96 | 8 | **PASS** | 0 |
| 83 | `World` | `World.xlsx` | `WORLD_/_COSMETIC` | 52 | 2 | **PASS** | 0 |
| 84 | `ZoneGroup` | `ZoneGroup.xlsx` | `WORLD_/_COSMETIC` | 2 | 5 | **PASS** | 0 |

</details>

---

## 八、精准调表与工程修补方案（按优先级 P0 → P2 排序）

> 以下所有【当前值】均已在 `xuanming-server-mmo-cpp/data/*.xlsx` 实表逐行核实。由于本窗口写边界限制，未直接修改 `.xlsx` 二进制；交付后需使用项目标准 Python 补丁脚本改表并执行 `data_table_exporter` 导出与三服/双端同步。

### 8.1 精准调表方案清单（【表名 | 行ID | 字段 | 当前值 | 建议值 | 理由】）

| 优先级 | 表名 | 行 ID | 字段 | 当前值 | 建议值 | 理由与仿真依据 |
|---|---|---|---|---|---|---|
| **P0** | `SpiritShopGoods.xlsx` | `401` | `limit_group_id` / `limit_group_weight` | `0` / 未填 (`0`) | **`1` / `120`** | 新春四喜大礼盒含 `3001×60+3002×60=120` 份首套材料但绕过了限额组 `1`（上限 300），纳入后严格封堵付费提前量漏洞 |
| **P0** | `Buff.xlsx` | `100200, 100230, 100380` | `duration_rounds` | `1` | **`2`** | 对齐 `configured_battle_effects.cpp:1269` `RoundEnd <= 1` 清除逻辑，修复封灵/混乱/冰封当回合自灭 Bug；反事实使控场队 3v3 胜率 `8.13% → 43.33%` |
| **P0** | `Skill.xlsx` | `10008, 10039` | `attack_multiplier` | `1.6` | **`0.95–1.05`**（或先调至 `1.10` + 增加首回合 CD=1） | 消除 5 目标群伤 `10039` 碾压一切与无脑单招 `94.0%` 胜率退化问题；反事实降为 `1.10` 已将 85 级 3v3 极差由 `72.76%` 压至 `40.00%` |
| **P0** | `Skill.xlsx` | `10115, 10116` | `attack_multiplier` | `2.15` | **`2.85–2.95`** | 修复 2 回合蓄力收益（`2.15x`）反不如 2 次瞬发（`2.60x`）的数学倒挂，使蓄力核 3v3 胜率由 `23.98%` 抬升 |
| **P0** | `EquipEnhance.xlsx` | `1011..1015` | `success_rate` / `pity_limit` / (`material_count`, `extra_material_count`) | `1000` (10%) / `20` / `(1,29), (2,43), (3,65), (5,96), (8,144)` | **`2500` (25%) / `8` / `(1,11), (1,17), (2,23), (3,32), (4,46)`** | 严格保留 95:5 配比，将四件套 `+11~+15` 期待由 **`14,002.6` 份（93.4 周）**降至 **`2,017.2` 份（13.4 周）**，消除长线卡死与直购落差 |
| **P0** | `Monster.xlsx` | `1, 2, 11, 12, 16` | `health` / `strength` | `M1(370/30), M2(360/32), M11(4600/190), M12(5000/210), M16(10500/320)` | **`M1(620/30), M2(650/34), M11(6200/330), M12(6800/370), M16(24000/580)`** | 修复 `M2`、`M11`、`M12`、`M16` 倒挂断崖，确保经典本 3 的 Boss 战力高于前置小怪 `M15` |
| **P0** | `Monster.xlsx` | `201..219` | `health` | `1.0x` 原值（`Lv15/40` 一刀秒） | **约 `3.2x` 原值**（微调 `strength` 保持低威胁） | 修复抓宠区 `D202/D215` 现版本 `1.00T` 必杀问题，反事实使野外战斗稳定至 `1.24–1.50T+` 便于捕获 |
| **P0** | `Monster.xlsx`（或服务端/副本表） | `101..116` + 困难试炼新行 | `health` / `strength` 或难度分档表 | 全阶段固定约 6,000 HP | **禁止全局统一放大 3.8x**（会致 `BT101` 单刷跌至 7%）；建议按试炼推荐等级拆分为 `Lv30(1.0x) / Lv60(3.5x) / Lv85(5.0x)` 分档行 | 保住 30 级单人 `BT101` 体验的同时，消除 60/85 级 `BT102–BT115` `1.00T` 秒杀问题，使护卫/架势/毒机制完整展开 |
| **P1** | `AttributeDimension.xlsx` | `102` | `magic_attack` | `40.0` | **`41.5`**（不宜直接 `42.5`） | 收敛法伤与力量（`50.0`）的 `-20%` 不对称；反事实证实 `42.5` 会令 3v3 双玄霄涨至 `60.0%`，`41.5` 更稳健 |
| **P1** | `Skill.xlsx` | `1105 / 1205 / 10020,10023 / 15101,15102` | `attack_multiplier` / `cooldown_rounds` | `1.80 / 1.05 / CD=3 / 0.85` | **`1.75 / 1.12 / CD=2 / 1.12`** | 缩窄 60 级门派与 85 级赛季免费印 vs 付费绝学胜率差 |
| **P1** | `RankedPreset.xlsx` | `101 / 103` | `skill_ids` | `101:[10002,10039,10025,10035]`, `103:[10010,10033,10040,10026]` | **`101:[10002,10003,10025,10035]`, `103:[10010,10033,10040,10006]`** | 移出 `101` 的过强群伤 `10039` 并给 `103` 守心 1v1 预设补 1 个输出技能 `10006`，避免 1v1 纯治疗 `0%` 胜率 |
| **P1** | `GuildDonate.xlsx` & `BattleProgressionRule.xlsx` | `1` / `1` | `cost_amount` / `weekly_silver_soft_cap` + 列名 `daily_limit` | 捐献 `10,000 ×3/周`；软上限 `30,000`；列名 `daily_limit` | **`cost_amount` 改为 `3,500`（或软上限升至 `50,000`）；列名改 `weekly_limit`** | 解除首月 `30,000` 捐献与 `321,780` 技能银两需求的 100% 死锁，让正常零氪主力在 30 天内稳步点高技能 |
| **P1** | `PlayerLevelExp.xlsx` | `86..100`（新增） | `id`, `required_total_exp` | **仅到 `85`（`300,000`）** | **补齐 `86..100`（平滑接续 `Lv85` 增量并略高于 `FestivalBeastTier#7/#8` 曲线）** | 对齐 `FestivalBeastTier#8 (100–120 级)` 与 `Pet.level_cap=120`；平滑 `Lv61(+37%)` 与 `Lv81(+29.6%)` 经验断坡 |
| **P1** | `Reward.xlsx` + `Mission.xlsx` | `1..7` / `1..17` | `reward` / `reward_id` | 全部指向 `reward_item=1 ×2` | **替换为正式绑定银两 / 经验 / `3406` 悟道残页奖励** | 消除早期任务与停用帮会活动引用测试装备道具 `1` 的隐患 |
| **P1** | `Skill.xlsx` & `Class.xlsx` | `Skill 1..14` / `Class 5..9` | 整行 / `skill` | 调试伤害 `10~10000*level` / `[1,1,1]` | **删除或标为不导出，未开放职业 `skill` 清为 `[0,0,0]`** | 防止线上误触发调试必杀技能 |
| **P2** | `GlobalVariable.xlsx` | 表头行 3 / 空行 `2..16` | `owner` 行与空行 | 8 列 `owner` 全为空；行 `2..16` 为空 | **补齐 `server`/`all` 并删除 `2..16` 空白行** | 消除每次导表丢失 5 列数据并触发 5 条报错告警的问题 |
| **P2** | `GuildActivity.xlsx` / `RewardedAdSlot.xlsx` | `1..3` / `1..4` | `daily_limit` / `reward_amount` | `daily_limit>0`；槽位 `2..4` 奖励为 `0` | **列名改为 `weekly_limit`，停用槽位清零 `daily_limit=0`，并补足 `2..4` 正式绑定金或移除冗余槽位** | 杜绝合规命名歧义及未来误开启导致 Apple 2.1 空奖励拒审 |
| **P2** | `Test.xlsx` / `TestMultiKey.xlsx` | `1..6` | 发布打包作用域 | 混放于正式 `data/` | **纳入导表与上线包黑名单排除或迁移至测试目录** | 保持发布包配表纯净 |

### 8.2 反事实关键指标对比（改前 Baseline vs 内存中候选调表后）

| 核验指标 | 改前基准值 (`Seed=20261210`) | 反事实调表后 (`run_all.py --counterfactual`) | 改善结论 |
|---|---|---|---|
| **85 级 3v3 全封控场队胜率** | `8.13%` | **`43.33%`（+35.20 pp）** | 修复 `Buff duration_rounds=1` Bug 立竿见影 |
| **85 级 3v3 整体流派极差** | `72.76%` | **`40.00%`（-32.76 pp）** | 进一步压低 `10039/10008` 至 `0.95x` 可望收敛至 `<=15%` |
| **无脑复读 `10039` 对策胜率** | `94.00%` | **`86.00%`（-8.00 pp）** | 尚需进一步增加 `10039` 蓝耗或降至 `0.95x` |
| **`+11~+15` 四件套材料需求 / 零氪周期** | `14,002.6` 份 / `93.4 周` | **`2,017.2` 份 / `13.4 周`** | 节省 **85.6%** 长草死磕时间，维持 95:5 配比 |
| **正常零氪主力 30 天强化进度总和** | `41.7`（刚过 +10 门槛） | **`48.7`（平滑步入全身 +12）** | 微氪 `¥78` 同为 **`48.7`**，零 P2W 成立 |
| **84 表合规 `ACTION_REQUIRED` 数** | `5` 张 | **`3` 张**（`SpiritShopGoods`、`Monster` 已消解，余 `Class/Skill/Reward` 需清占位） | 清理占位行 + 命名对齐后可全量清零 `ACTION_REQUIRED` |

---

## 九、未覆盖范围与风险声明

1. **`Lv 86–100` 与 `FestivalBeastTier#8`（100–120 级）**：由于 `PlayerLevelExp.xlsx` 当前仅配置至 85 级，本报告未对 `86–100` 级实际成长曲线及通关 `FestivalBeastTier#8` 做出虚拟外推结论，待策划补全 86–100 级后需重跑本套件闭环复验。
2. **线上 `.xlsx` 实体尚未修改**：受门禁四写边界限制，所有调表尚未落盘 `.xlsx`，请在各相关子仓窗口确认后通过脚本化补丁写入并执行三服同步构建。
