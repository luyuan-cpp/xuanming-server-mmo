# 写死在代码里的数挪进配置表

> **状态**：2026-12-25 第一批在工作区改完：灵潮时间表、便利扩容价目、定制帮徽价目、追杀令文字。**没有生成、没有编译、没有跑测试**（交 Gemini，步骤见 §6.2），没有提交。
> **数值没变**：这次只换了数放在哪，现行的价格、间隔、时长都和原来一样。
> **要先导表**：代码已经用到三张新表，导表之前 scene、scene_manager、guild 和客户端都编不过。
> **Java 版、Python 版**：待做，登记在 [todo_zh.md](../notes/todo_zh.md) 与 Java 仓 `PARITY.md`。没做完之前的影响见 §4 第 7 条。

## 1. 需求分析

2026-12-25 负责人要求查一遍：本来该是配置的东西，有没有写死在代码里。查下来分两类：

- **同一个数写了好几份**，改了一处，别处还是旧的。这一类会直接出错，先改，就是本文这一批。
- **只写了一份，但写在代码里**，想调就要改代码、重新发版。这一类不出错，排在后面（§6.4）。

第一类有四处：

| 哪里 | 原来写在几处 | 只改一处会怎样 |
|---|---|---|
| 灵潮轮到哪张图、多久一轮、一轮多长 | Go `scene_manager` 的配置项（能改）；C++、Java、Python 的战斗入口各写死一份 | 地图上写着「灵潮进行中」，点进去被拒 |
| 仓库扩容、灵宠编队、配装收藏、流派席位，各 60 灵石 | C++ 四个常量；客户端发请求时写死 60，按钮文字里也写死 60 | 服务端改价后，客户端照旧报 60，全部被拒，按钮还写着 60 |
| 定制帮徽 180 / 300 灵石 | Go 一份，客户端两份 | 同上 |
| 追杀令的价码和税率 | 服务端早就读 `GuildWarRule` 表，客户端把「5,000 银两 · 10%税」写死在文案里 | 按钮写的和实际扣的对不上 |

目标：一个数只写在一个地方。改了它，扣的钱、显示的字、判断的结果一起变。

## 2. 设计分析

### 2.1 三张新表

都能热更（`cfg_hot_reload`），字段含义写在各自的 schema 里。

| 表 | 内容 | 谁读 |
|---|---|---|
| `WorldTideRule`（单行） | 轮转的地图、间隔秒、持续秒 | `go/scene_manager`：地图总览、今日旺地、神秘商人落点；C++ scene：灵潮副本能不能进 |
| `UtilityExpandRule`（单行） | 仓库每次加几格；仓库、编队、收藏、席位四个价 | 只有 C++ scene |
| `GuildEmblem`（一枚一行） | 价格 | 只有 `go/guild` |

追杀令没有新表，客户端改读已有的 `GuildWarRule`。

### 2.2 客户端的价从哪来

| 价 | 客户端从哪拿 |
|---|---|
| 真实灵石 | 服务端随状态下发，客户端原样显示、原样回传（`expected_price_diamond`），对不上就拒绝，不扣钱 |
| 银两、帮会资金（追杀令） | 客户端自己那份 `GuildWarRule` 表 |

协议加了三个字段，都是客户端可见的：

- `BagInfo.next_expand_price_diamond`、`BagInfo.next_expand_slots`：仓库下一次扩容多少灵石、加几格。
- `GuildInfo.emblem_price_diamond`：按编号排的帮徽价，第 1 个是 1 号。

编队、收藏、席位的报价字段原来就有，只是客户端没拿它当准，自己又写了一份 60。

### 2.3 价格 0 等于当前不卖

表里缺行、价格填 0，都按「当前不卖」处理：服务端下发 0，客户端不显示购买入口，购买请求一律拒绝。绝不当成免费。帮徽表更严，价格填 0 会被校验拒绝，整包不生效；想停卖某一枚，要另加字段。

## 3. 思想分析

- **真钱价为什么不让客户端读自己的表。** 客户端的表跟着资源包走，版本可能比服务器旧。真钱价显示错一次就是事故，所以只认服务端此刻的报价。
- **灵潮为什么不让 scene 去问 scene_manager。** 两边各按墙钟推算，只要读的是同一张表，结果就一样。为它多一次跨进程查询，战斗入口就多一个会超时的依赖。
- **上限为什么不进表。** 仓库 300 格、编队 5 套、收藏 48 条、席位 7 套，管的是存档里的数。填小了，已经买到上限的玩家就成了「超限」，要另写处理。真要调上限时再单独做。
- **为什么是三张小表，不是一张「全局参数大表」。** 谁读谁校验，热更时只动一个系统；大表里填错一格，会让不相干的服务一起拒绝整包。
- **帮徽编号为什么永久不变。** 已解锁状态存在 `guild.unlocked_emblem_bits` 的第「编号减一」位，换号就等于把别人买的那枚换掉。

## 4. 漏洞分析

1. **价格 0 被当成白送。** 客户端也报 0 时，「报价一致」会通过。仓库、编队、收藏先拒绝 0，再比对报价；席位拒绝总价 0；帮徽表不许填 0。
2. **改价那一刻，玩家手里还是旧价。** 服务端比对不上就拒绝，不扣钱。客户端随后要拿到新价，不然再点还是旧价：仓库原来就会重拉；编队、收藏、帮徽、装备窗口里的席位购买，这次补上了；技能窗口里的席位购买，拒绝回包里就带着新价。
3. **帮徽改价以后重放旧订单。** 回包说扣了多少，读的是订单里记下的数，不是现价。
4. **帮徽缺号。** 报价按下标给，中间缺一个号，后面每一枚都会标错价。校验要求编号从 1 起连续，不满足就整包不生效。
5. **旧客户端。** 旧客户端照旧报 60 / 180 / 300。价格没动时一切照常；动了价，它的按钮还写着旧价，点了全部被拒。所以**第一次改价之前，要先让新客户端铺开**。
6. **只热更了服务端的 `GuildWarRule`。** 追杀令按钮读的是客户端那份表，会继续显示旧数，而服务端按新数扣银两。改这张表时，客户端的表要一起发。
7. **新客户端连 Java 版、Python 版。** 这两版还没下发 `BagInfo`、`GuildInfo` 的新字段，新客户端看到的是 0，不显示仓库扩容和帮徽买断的入口。编队、收藏、席位不受影响，那两版本来就下发报价。
8. **灵潮表填错。** 灵潮副本所在的图不在轮转列表里，那个副本就永远进不去，没有自动检查。改这张表的人要自己对一遍，schema 里写了提醒。
9. **两个服务换表有先后。** 默认约好同一时刻切换，差的是时钟误差。用 `immediate=true` 时会错开几秒，这几秒里地图说「在潮」、入口可能还没放行，过几秒再点就好。

审核方面没有新风险：没有新增付费点，国内小游戏渠道原来不显示的购买入口现在仍不显示（`ClientDistributionPolicy.IapEnabled` 没动）。

## 5. 步骤分析

先后顺序是定死的，倒过来就会有一段时间对不上：

1. 建表、填现行数值。
2. 协议加报价字段。
3. 服务端改成读表并下发。
4. 客户端改成只认下发的报价，文案改成占位符。
5. 发布时先服务端、后客户端。新服务端配旧客户端，价格没动就完全照旧；旧服务端配新客户端，只是少两个购买入口，不会扣错钱。

## 6. 执行步骤

### 6.1 已经改的

- **表**：`data/WorldTideRule.xlsx`、`data/UtilityExpandRule.xlsx`、`data/GuildEmblem.xlsx` 与 `data/schema/` 下同名的三个 schema；C++ 表库工程登记了三张表。
- **协议**：`proto/scene/player_bag.proto`、`proto/guild/guild.proto`。
- **C++ scene**：灵潮入口 `player_battle`；四项扩容 `player_feature_snapshot`、`player_pet`、`player_season`、`player_skill`、`player_equip_loadout`，统一从 `utility_expand_rule.h` 取价。
- **Go**：`scene_manager` 删掉 `WorldMapPlay` 的 `TideCandidateMapIds`、`TideIntervalSeconds`、`TideDurationSeconds` 三个配置项，改读表；`guild` 的帮徽价改读表，校验接进 `ValidateEconomyTablesIn`。
- **客户端**：仓库、编队、收藏、席位、帮徽五处只认下发的报价，追杀令弹窗读 `GuildWarRule`。
- **文案**：`UiText_Ui.xlsx` 6 条、`UiText_Game.xlsx` 3 条，中英文一起改。
- **用例**：C++ `bag_test`、`skill_test`，Go `scene_manager`、`guild`，客户端 EditMode 都补了。仓库、编队、收藏、帮徽的用例价特意和现行的不一样，代码里要是还留着写死的数就会红；席位的 C++ 用例仍按 60 写，这一项靠 §6.2 第 7、8 步在游戏里看。

### 6.2 交 Gemini

红了把第一条报错原文交回 Claude Code，不要改用例绕过。跳过不算通过。

| 次序 | 目录 | 命令 | 通过标准 |
|---|---|---|---|
| 1 | `mmorpg-client` | `.\gen.bat` | 退出码 0。C++ 仓 `generated/tables` 下多出三张新表，`go/proto/guild/guild.pb.go` 里有 `EmblemPriceDiamond`，客户端编译检查通过 |
| 2 | `xuanming-server-mmo-cpp/robot` | `go mod vendor` | 退出码 0（协议和表变了，压测机器人的依赖副本要跟上） |
| 3 | `xuanming-server-mmo-cpp` | `pwsh -File tools/scripts/run_cpp_tests.ps1 -Build -Filter bag_test -LogDir build/verification/hardcoded-config-20261225`，再把 `-Filter` 换成 `skill_test` 跑一次 | 0 失败。重点看 `BatchB3_WarehousePetSquadAndBookmarkExpansions`、`BatchB3_ExpansionsWithoutPriceAreRefusedNotFree`、灵潮入口和席位买断的用例 |
| 4 | `xuanming-server-mmo-cpp/go/scene_manager`、`go/guild` | 前者 `go test ./internal/logic/... ./internal/config/... -count=1`，后者 `go test ./internal/logic/ ./internal/data/ -count=1` | 0 失败。重点看 `TestWorldTideRule_ExportedRowIsUsable`、`TestGuildEmblemPricesComeFromTable`、`TestChargedDiamondReadsOrderPayload` |
| 5 | `mmorpg-client` | `pwsh -File tools/run_localization_tests.ps1` | 0 失败（改过 9 条文案） |
| 6 | Unity 编辑器 | EditMode：`PlayerFeaturesClientTests`、`GameplayWindowTests`、`PetClientTests`、`PetPanelInteractionTests`、`SeasonClientTests`、`GuildClientTests`、`GuildWindowTests`、`GuildWarClientAndUiTests`、`EquipLoadoutUiTests`、`SkillLoadoutDraftTests`、`SkillPanelPresentationTests`、`AppearanceClientTests` | 0 失败 |
| 7 | `xuanming-server-mmo-cpp` | `pwsh -File tools/scripts/build_and_start_game.ps1`（不带 `-SkipGo`、`-SkipCpp`），开客户端看仓库、编队、收藏、席位、帮徽、追杀令六处 | 数字和现行一致 |
| 8 | 同上 | 把 `UtilityExpandRule` 的仓库价改成 70、席位价改成 90，导表重启，两样各看按钮并买一次；看完都改回 60 | 按钮写 70 和 90，扣的也是 70 和 90 |

### 6.3 以后改价怎么做

改 xlsx → 导表 → 按 [config-table-hot-reload.md](config-table-hot-reload.md) §12 发布。不用改代码。第一次改价前先看 §4 第 5 条。

加一枚帮徽要两边一起加：表里加一行，客户端 `UtilityExpandAndGuildEmblemCatalog` 加名字和图。

### 6.4 还没做的

按这个顺序往下走，每一批单独做：

1. 只写在一处、但写在代码里的经济数值，按系统逐个挪进各自的 `*Rule` 表。已经看到的：
   - `go/guild/internal/war/rules.go` 的三个缺省值 120 / 40 / 80，和表里的 100 / 60 / 35 不一样，缺行时会悄悄用错的数。
   - 文案里写死的价：`UI_GAMEPLAY_0008`、`UI_GAMEPLAY_0009`、`UI_SPIRITSHOP_0012`、`UI_TRAVELPASS_0006`、`UI_TRAVELPASS_0022`、`UI_JIANGHU_0013`、`UI_JIANGHU_0016`、`GAME_SKILLS_0070`、`GAME_SKILLS_0135`、`GAME_SKILLS_0181`、`UI_SKILLS_0237`。
   - 收藏夹每次加 12 条，服务端和客户端各写了一份。
2. NPC、副本卡片的数据，做成自己的表。
3. 界面坐标：先拿帮会窗口试一个，把代码里算出来的布局烘成预制体，再决定要不要铺开。
