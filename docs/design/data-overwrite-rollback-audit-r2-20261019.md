# 全仓数据问题与覆盖回档审计·第二轮（2026-10-19）

> 只读静态审计，**未编译、未运行**。对象是 2026-10-19 的工作区，包括其他会话尚未提交的改动。
> 本文登记问题、修复方向与最终状态。修复的代码改动在各条 PROGRESS 条目里；全部要按 AGENTS.md §10.1 交 Gemini 验证，并按 §12 同步 Java 版（Java 待做已登记在 Java 仓 `PARITY.md` 2026-11-06「数据覆写审计第二轮遗留修复」）。
> 第一轮见 [data-overwrite-rollback-audit-20261018.md](data-overwrite-rollback-audit-20261018.md)。本轮按该文 §8 第 3 步执行。
> **状态：已收口（2026-11-06）；2026-11-10 补跑换视角查找第 2、3 轮（§3.10、§3.11），第 3 轮仍有新发现，按轮数上限停止。** 新增 4 个编号：r2-ps#11（medium，仅混版窗口，对抗复核成立）、r2-trade#1（low）、r2-doc#1 / #2（low，文档）。**2026-11-12 这 4 条都已落码**（批 S、T、U，见 §6「2026-11-12」），未编译；2026-11-20 补了三批的独立评审，批 T 一条必修已改（§6「2026-11-20」）；同一轮其余六批与客户端的独立评审（§6「2026-11-19」，按本机日期记）另有 3 条必修，已改；维护身份在业务表上的写权限，负责人 11-19 定为新增修复身份，已落码未编译。原留待的 Java 商城付款金额不符，已由另一会话于 11-10 修完（未编译）。全部条目的最终状态以 **§5.0** 为准；所有「已修」都**未编译、未测试**，没有一条有运行证据。
> 经过：第一波（增量对抗评审 4 路）、第二波（新落码增量评审 6 路）、第三波两批 10 路（§3.6、§3.7）、第四波的第一轮 low 复核（§3.8）与换视角查找第 1 轮（§3.9）；10-23～24 负责人要求把发现修完；11-05 负责人要求「都按最标准的做」，本会话按 10-30 映射直读 TiDB、10-31 玩家数据只存 TiDB 之后的代码把三份审计的全部条目重判一遍，仍成立的分批修完，每批都经独立评审与修一轮（§6「2026-11-06 收口」）。

## 0. 前置检查（§8 第 1、2 步）

| 步骤 | 状态（截至 2026-10-19） | 依据 |
|---|---|---|
| 第 1 步：验证已落的修复 | **未完成。** §2.1：协议生成、6 个 Go 服务编译、C++ 增量构建已过；player_locator 测试、`routing_identity_test`、`cross_zone_test` 运行和真实环境故障演练没做；`EnterFenceEcs.LoadCallbackBindsNewestAdmitted` 夹具失败等负责人决定。§2.2：7 步验证一步都没跑。§2.3：login 两个包 249 例通过，没跑真实多 gate 环境 | 第一轮 §7；PROGRESS 2026-10-19 各 Codex 条目 |
| 第 2 步：修剩余 medium | 第一波时**未开始**。第二波时：§2.4 三处已落码（随 `53361d055` 提交，未编译、未测试），第二波按"可能有缺陷"审了；§2.5 仍未动手 | 第一轮 §7；PROGRESS「审计 §2.4 战斗结算三处：丢数据修复」 |
| 字段保护设计 | 第一波时**未落码**。第二波时：第 1 批（台账、生成器、冻结 option）与第 2 批 go/db 部分随 `53361d055` 提交，设计升到 v0.4；C++ 携带的三个头文件（`unknown_field_carry.h`、`player_persist_carry_comp.h`、`player_persist_marshal.h`）还是工作区未跟踪文件，HEAD 上的 `player_database_loader.cpp` 不含携带逻辑。第二波审了已落部分，见 §3.3 | [mixed-version-persist-field-protection.md](mixed-version-persist-field-protection.md) §9；工作区观察 |

由于前置没完成，(a) 增量评审把 §2.1、§2.2、§2.3 的修复都当作"可能有缺陷"来查。

## 1. 结论

**最终结论（2026-11-06；11-10 补换视角查找第 2、3 轮）：**

- 本轮共登记 94 个编号（其中 22 个是第 5 轮的：12-04 查找 8 个，12-07 独立复核时又查出 1 个，12-07 晚分区推演的三张尾巴卡与并回复核又查出 8 个，12-08 两张尾巴卡复核第二轮又查出 3 个，12-22 分区推演窗口逐行复读又查出 2 个，见本条末）。第一至三波、第一轮 low 复核与换视角查找第 1～3 轮 50 个，**没有 high**：medium 12 条（r2-battle#1、r2-mz#1、r2-ps#1、r2-lc#1、r2-lc#2、r2-login#1、r2-guild#1、r2-match#1、r2-rr#5、r2-kc#1、r2-v1#1、r2-ps#11），其余 38 条 low。换视角查找第 4 轮（2026-11-26，§3.12）17 个：high 3 条（r2-gw#1、r2-gw#2、r2-tn#1）、medium 6 条、low 8 条；修复时又查出 5 个（r2-gw#5～#8、r2-tn#3）。几乎都在 11-20 以后新加的玩法代码里。换视角查找第 5 轮（2026-12-04，§3.13）8 个：没有 high，medium 3 条（r2-mall#2、r2-guild#2、r2-gift#1）、low 5 条（r2-mall#3、r2-jh#4、r2-guild#3、r2-ds#3、r2-sm#4）；12-07 独立复核时又查出 1 条 medium（r2-mall#4）；12-07 晚分区推演的三张尾巴卡与并回复核又查出 8 条，都是 low（r2-lc#3～#6、r2-doc#3～#5、r2-conn#1），都当场改了（未编译、未运行）；12-08 C++ 交接与 Go 认领发号两张尾巴卡复核第二轮又查出 3 条 low（r2-lc#7、r2-ops#3、r2-ds#4），也当场改了（未编译、未运行），12-09 并回复核同意；12-22 分区推演窗口换 Opus 5.6 Max 逐行复读这一路的代码，又查出 2 条 low（r2-lc#8、r2-lc#9，都只伤在线玩家的活性，不丢数据、不回档），当场改了（未编译、未运行）。
- **换视角查找**（§3.9～§3.11）：第 1 轮新 medium 2 条、low 3 条；第 2 轮新 low 2 条（r2-trade#1、r2-doc#1）；第 3 轮新 medium 1 条、low 1 条（r2-ps#11、r2-doc#2）。三轮都有新发现，当时按交接 §4.2 的 3 轮上限停止，没有达到「连续两轮无新发现」。11-10 新增的 4 条 11-12 都已落码（未编译）。之后负责人定继续跑：第 4 轮 11-26 跑完（§3.12），仍有新发现，第 5 轮等第 4 轮修完再开（r2 剩余单 §6）。
- **处置结果**（逐条见 §5.0）：
  - 已修、仍成立：r2-gate#1、r2-sm#1/#2/#3、r2-ds#1、r2-lc#1/#2、r2-ps#2/#5/#8/#9 是 10 月修的；11-05～06 本会话又修了 r2-kc#1、r2-ps#6/#7、r2-mail#1/#2、r2-mm#1、r2-dcc#1、r2-battle#3、r2-v1#1 的残余窗口、r2-equip#1、r2-inbox#1（文档），以及不在本表编号体系里的 cpp-economy#2、handover-single-writer-v#1 的 scene_manager 侧、第一轮 §4 第 2、5、7（下游）、9、18、19、20、21 条、一致性保证图 §6.2 第 10 条和多集群 PITR 建角残留。
  - 其他会话修：r2-battle#2、r2-guild#1（「数据覆盖审计交接文档」）、r2-v1#1 主路径与 r2-v1#2（「全球经济系统代码审核」）、r2-ps#10（混版本持久化）。
  - 随迁移失效（机制已删）：r2-db#1/#2/#3、r2-rr#1~#5、r2-ps#1（go/db 侧）、r2-ps#3/#4、r2-low#1/#2（代码部分）、r2-login#1、r2-battle#1/#4、r2-mz#1/#2、r2-ds#2。
  - 负责人拍板：r2-match#1（10-23，首发开全球匹配）。
- **独立评审查出并修掉的必修**共 8 处（R1、R2a、R2b、R3～R7 八轮，见 §6 收口段），其中 6 处会直接丢数据或给丢数据背书：排空框架把被保留期删掉、谁都没处理过的记录记成已结清；`ReleasePlayerName` 被拒时也写不可逆墓碑；奖励尝试上限让还能领几十天的奖励被提前放弃；临时格取回在战斗中被拒，延后的结算一直补不上；号段续段误报 buffers_full 导致结算永久延后；状态缺失的 FIGHTING 冻结永远解不了冻。
- **仍开着**（2026-11-30 更新）：~~第 4 轮各批复核~~（11-26、11-27 做完，都通过）；~~悬赏求书批 C、批 B~~（11-27 写完）；~~guild 人工终结的条件写补比 `attempts`~~（11-27 写完，早期各批 4 条遗留清零）；~~各批记下的顺带发现与「剩余与取舍」~~（11-27、11-30 逐条过完，按缺陷修的写了五项，见 §3.12 末）；~~选角页回选上限的用例~~（11-30 写完）。第 4 轮查找的 17 条与修复时查出的 5 条全部写完，**都未生成、未编译、未运行**。剩下两件，都在 [r2 剩余工作交接单](../handoff/data-overwrite-audit-r2-remaining-handoff-20261127.md)：① Gemini 按它 §5 跑全部验证（只跑，红了保留首错原文交回 Claude Code）；② 第 5 轮查找（它 §6，开跑前向负责人说明用量、拿到同意）。要到第 5 轮起连续两轮没有新发现、中间的新发现也修完，r2 才算代码全部修好。
- **仍开着（2026-12-04 更新）**：第 5 轮查找跑完（§3.13），8 条里 6 条当场改了代码，都未生成、未编译、未运行。还开着五件：① 第 5 轮修复的独立复核（三张任务卡，等负责人启动）；② 没改完的几处（r2-gift#1、r2-guild#3、r2-mall#2 的两处残余、r2-ds#3 的残余 1、r2-sm#4 同族的世界频道改派复核），见 §3.13 末；③ 加载链一路留给负责人定的一项（认领时抬序号，[player-save-direct-commit.md](player-save-direct-commit.md) §9 第 12 条）；④ 第 6 轮查找：第 5 轮有新发现，必须再跑，本周 Fable 额度已用 59%，几时开等负责人定；⑤ Gemini 验证：11-30 以来 `docs/PROGRESS.md` 里还没有任何验证结果，第 4 轮与第 5 轮的修复都排在它后面。**12-05 补记**：② 里的 r2-guild#3 与 r2-mall#2 的两处残余已在跨服务资产查找窗口改完（未编译、未运行、未复核，见 §3.13 末与 §5.0）；r2-gift#1 的改造窗口已接着做；r2-ds#3 的残余 1 与 r2-sm#4 同族的世界频道改派复核归各自的原窗口，这里没有动。**12-07 补记**：r2-sm#4 同族的世界频道改派复核，分区推演窗口 12-05 已写完（五处，`cross-zone-scene-travel.md` §11.7），同窗口又补了「读不到本 zone 注册表的副本不当领导者」（§11.8）与「注册表读带期限、复核持续读不到告警」（§11.6「同批订正」），都未编译、未运行、未复核，见 §3.13 末与 §5.0。
- **仍开着（2026-12-07 更新，以本条为准）**：第 5 轮独立复核 12-07 做完（§3.13 末「独立复核（2026-12-07）」）：复核了 7 条（r2-gift#1 在另一个窗口改造，没进这轮），都成立，级别都同意；必修 8 处都已改完；复核时又查出 1 条 medium（r2-mall#4），复核窗口当场修了。12-04 记的「没改完的几处」都已改完，r2-gift#1 生产仍未接线。这些改动都未生成、未编译、未运行。还开着四件：① 第 5 轮后段新写的代码还没有第二人复核（六组，12-25 加了第 7 组，清单见 §3.13 末），各窗口都建议 12-10 Fable 额度重置后用 Fable 5.2 Max 复核；② 第 6 轮查找：第 5 轮有新发现，必须再跑；③ Gemini 验证：第 4、5 轮的修复都还没跑；④ 还在跑的支线：存盘直连 §9 第 8、9 条残余（加载链一支，复核窗口等它改完再核）；分区推演一支的三张尾巴卡（C++ 交接与释放粘合、Go 认领发号与写者名册、连接与会话层，查到就修，回报后由分区推演窗口并回）；Go 错误值文案英文化（见 §3.13 末）。①② 几时开、用哪档模型，等负责人定。**12-07 晚补记**：④ 里分区推演的三张尾巴卡都已回报，分区推演窗口复核后并回 `partition-core.json`：新查出 low 8 条（r2-lc#3～#6、r2-doc#3～#5、r2-conn#1，见 §3.13 表末与 §5.0），都当场改了，未编译、未运行、还没有第二人复核（算进 ① 的第 4 组）；④ 里这一项关闭。
- **负责人 11-26 定**：悬赏求书（r2-craft#1）改走 go/trade 托管；第 4 轮修完后跑第 5 轮，旧核心机制的网络分区推演并进同一轮。详见第 4 轮交接单 §3「其余」与 §6。
- **原记的两项转出已落码**（2026-11-26 核对）：match 不可用跨过截止 + 60s 把已打完的局 ABORT：全球终局收尾批 B5 给 ABORT 加了硬上限，最晚约在截止 + 14.2 分钟（PROGRESS 2026-11-11「go/match 全球局终局协议收尾批 B5」及同日后续条目）。第一轮第 12 条评级停写卡消费：全服匹配第四批改为评分照记、跳过投榜、不阻塞消费（PROGRESS 2026-11-06「全服匹配第四批」，纯单测已过）。11-10 新增 4 条已于 11-12 落码（批 S、T、U，§6「2026-11-12」），11-20 的评审修正与可选项也已落码；混版设计 §8.2 的世代预检定案不做。各批的已知残余写在对应 PROGRESS 条目的「残余」里，都已接受或另有负责方。11-19 交负责人定的两项都已定并落码（§6「2026-11-19」）：维护身份在业务表上的写权限定为新增修复身份；排空框架在组从没提交过的分区上，接纳第一条记录之前先把它提交成起点。
- **验证现状**（2026-12-22 查 CI 订正）：已提交的修复在 `0235a026e`（12-21）上编译过：C++ 三个节点（Linux）真编译绿，Go 全部模块 `go build ./...` 与 `go test -count=1 ./...`（不带 `-race`）绿。C++ 单测（除战斗引擎外）、冒烟与实库用例都还没跑；本地还没提交的改动不在其中，编译情况以各条 PROGRESS 为准。验证交 Gemini。顺序、通过标准和各批 PROGRESS 条目的索引见[验证交接单](../handoff/data-overwrite-audit-r2-handoff-20261126.md)；11-19 以前的条目只在 `git show ccf2840b2:docs/PROGRESS.md`。

**各波当时的结论**（写于对应日期，状态以 §5.0 为准）：

**截至第二波：** 新增 3 条 medium、22 条 low，没有 high。3 条 medium 在缺省配置下都不触发：两条在缺省关闭的功能里（全球匹配、合服 copy 模式），一条只在上线后的滚动发布混版窗口出现。前两条主会话抽查了代码路径，都属实；三条的对抗复核都排在第四波。

**第一波：**

- 第一波 4 路增量对抗评审，覆盖 §2.1 修复的 Go 侧和 C++/gate 侧、go/db 世代门禁与补投、data_service 读路由与调试导入。**没有新的 high 或 medium**，新增 **9 条 low**。
- 其中 3 条是第一轮修复本身的缺陷：
  - §2.1 的 R5 在"LeaveGame 先于本次登录的 Bind 到达 gate"时不成立；
  - §2.2 的补投把发布失败也计入次数，Kafka 故障约 21 分钟后意图停在 exhausted，不会自愈；
  - §2.1 的 LeaveScene 把"负载表里查不到持有节点"当作释放证据。
- 第一轮的 2 个重点点名项复核成立、无新缺陷：
  - data_service `LoadPlayerData` 字段与版本同读；
  - data-service#1（debug_import 的 uint64 精度）的修复。
- 600s 兜底强删会退回 §2.1 原问题，这一点设计已登记为有意 fail-open（[location-release-binding.md](location-release-binding.md):173-181），本轮不重报。L2、L3 是让它比设计预期更早、更常触发的两个新入口。

**第二波**（第一波之后又合入 7 个提交，含字段保护、§2.4 修复、路由自动对账，以及从别的分支合入的神秘商人、邮件清扫、组队匹配）：

- 6 路：字段保护、§2.4 战斗结算修复、神秘商人、路由自动对账、合服工具、login。新增 3 条 medium、13 条 low。
- **r2-ps#1（medium，仅混版窗口）**：字段保护的台账在 bootstrap 期间把新增持久字段一律记为世代 1。上线时若没把台账切到 active，之后第一次带新持久列的滚动发布里，旧 go/db 会把新列静默丢掉或读成旧值，C1 / C1b / C2 都拦不住。查找员的两份输出对严重度有分歧（medium / low），待复核裁决。修复只需上线前切 active 并写进发布清单。
- **r2-battle#1（medium，§2.4 修复缺陷）**：全球对局个人结算的落库重试轮会无条件重写全部成员的 pending。已被 scene 应用并销账的成员，pending 会复活，下次登录重复发奖。门控在 `GlobalMatch.Enabled`（缺省 false）。
- **r2-mz#1（medium）**：合服 copy 模式在拷行后删掉 `save_barrier`、保留 owner_epoch，以前登录过的被拷玩家全部无法登录，直到人工跑屏障恢复；合服手册里没有这一步。fail-closed，不丢数据。门控在 `-player-rows-mode copy`（缺省 pin，但多 data Redis 集群部署只能用 copy）。
- §2.4 的另外两处修复（cpp-economy#0 号段预检、cpp-economy#1 区分封禁与冻结）推翻不成，只发现 1 条预检不催续段的 low。
- 字段保护在缺省配置下 go/db 侧实际不生效：产物世代为 1、台账在 bootstrap，C1/C1b/C2 都走不到，C0 要等人工写引导关闭标记。C++ 携带还只在工作区未跟踪文件里；只提交已跟踪文件会断构建，停在 HEAD 时第一轮 low「存盘不保留未知字段」仍成立。
- 神秘商人：购买三步同线程同步完成、同行同次落盘，没有共享库存，冻结闸与退出闸都覆盖，只有 1 条限购可被绕过的 low（付费购买，不复制资产）。
- login：第一轮 §4 的「账号 blob 有两个写者不走建角锁」在当前代码里已不成立，四个写者同锁加令牌 CAS。loginqueue 与 dataloader 因额度未读。

## 1a. 设计要点速览（2026-11-26 汇总）

本节把这条线修出来的、不容易想到又决定数据安全的做法集中写一遍。每条写明要防的问题、怎么做、为什么不用别的做法；细节和取舍在「详见」的设计文档里，这里只给入口。

**审计流程本身**（§2、§6）：分波查找；每条先复核成立再修，修后再派独立评审；评审的必修当场改，「建议」也按负责人口径现在改，不留以后。换视角查找每轮都换角度（迟到消息、两个写者、重放、分区与租约、运维工具），要连续两轮没有新发现才停，否则按轮数上限停并写明。

### 1a.1 旧写者、迟到消息不能盖掉新状态

- **交接围栏用永久下限，不用带 TTL 的标记**（r2-lc#1/#2）。问题：标记过期后，迟到的旧代次消息会被当成新的。做法：`save_barrier.handoff_fence` 按代次各维度只记下限、只增不减，旧代次的消息无论多晚到都被拒。详见 [location-release-binding.md](location-release-binding.md)。
- **判死释放要证据，不靠「查不到」**（r2-sm#1~#3）。问题：负载表里查不到持有节点，曾被当成「已释放」，把活着的持有者的位置放掉。做法：释放前比写权行的三列（代次、持有实例、认领序号）与读到时一致，并且只复用调用者到达之后发出的那一轮注册表复核；任何一步不满足就不释放、位置保留。详见 [location-release-binding.md](location-release-binding.md)、[data-consistency-guarantee-map-20261020.md](data-consistency-guarantee-map-20261020.md)。
- **会话栅栏的键永不复用**。键是 gate 进程 UUID 加会话代次，一周兜底寿命挡不住别的连接；所有栅栏操作都是单键原子脚本，login 多副本安全。不用玩家 id 作键：同一玩家的新旧连接会撞在一起。详见 [client-request-ordering.md](client-request-ordering.md)、[gate-online-identity.md](gate-online-identity.md)。
- **存档世代闸：看不懂就让对方重试，不猜**（r2-ps#11）。认领时遇到未知行种，回可重试的 `SCHEMA_TOO_NEW`；退役行种判 `INVALID`；发布顺序固定为先 go/db、后 scene。不选「丢掉看不懂的行」：那就是静默丢数据。详见 [player-save-direct-commit.md](player-save-direct-commit.md)、[mixed-version-persist-field-protection.md](mixed-version-persist-field-protection.md)。

### 1a.2 异步投递：不丢、不重、出事看得见

- **排空证明只认三种结局**（r2-kc#1）：交接时每条接纳的记录要么已结清，要么已重放，要么已交还；说不清的就 HOLD（停下等人），不提交位点。不选「提交了位点就算处理过」：保留期会把没处理的记录删掉，位点照样往前走。详见 [kafka-bound-consumer-group.md](kafka-bound-consumer-group.md)。
- **组从没提交过的分区，接纳第一条之前先把它的 offset 提交成起点**（负责人 11-19 定）。这样记录之后被保留期删掉，下一位属主打开时会报「越过保留范围」并 HOLD，而不是从日志起点静默跳过。不在打开分区时就提交：那时这一代还没读到东西，会把起点钉错。详见同上。
- **死信写成功才提交**：坏消息写进 `<group>-dlq` 成功之后才提交原位点；写失败就留在原处。不选「跳过并提交」：原件就丢了。
- **结果未知一律挂起**：投递 RPC 超时、成功码却没带结果、对方回故障码，都可能已经写入，排空证明按未完成处理（`Hold`），不拿同步返回当终局；反过来，确定没写的（写者闸门冻结、事务已回滚）不 Hold。详见 [horizontal-scale-logical-db.md](horizontal-scale-logical-db.md) §3.3。
- **重投的载荷逐字节相同，判重键用业务请求号**：排行奖励的请求号就是 reward_id，过期时刻在封榜时写定，标题正文是常量，所以重投不会被当成「同号不同内容」；`mailadmin` 发带附件的邮件必须显式带 `-request-id` 和 `-expire-ms`，原样重跑同一条命令不会重复发附件。不选每次随机请求号：结果未知后重跑会重复发放。详见 [mail-system.md](mail-system.md)。

- **消费组:提交一直失败时退避、停止时先短重试提交、死信留出头的余量、打开分区时的丢失也按丢失报**(2026-11-26 评审建议项)。
  四条都是「不丢数据,但不处理会持续打库、让排空 HOLD、让分区停住、或只报 warning」。详见 `kafka-bound-consumer-group.md` §15。

- **按局入账的去重闸门一局一行、永不裁剪**（第 4 轮 r2-jh#3，未编译）：恩怨录与恩怨墙的战报行会被裁到最近 N 条、主键还带处理时刻的 owner_revision，当不了去重键；入账事务第一步插 `match_grudge_applied` / `guild_jianghu_grudge_applied`，撞主键就整笔不做。详见 [battle-jianghu-grudge-duel-bounty-v1.md](../planning/battle-jianghu-grudge-duel-bounty-v1.md) §9。
- **邮件判重收据清理不删**（第 4 轮 r2-craft#3，未编译）：判重按 (sender_kind, request_id) 存进 `mail_request_receipt`，邮件清理删信不删收据，删除模式下重投也不会补发第二封。详见 [mail-system.md](mail-system.md) §2.4.1。
- **入账进不了队就记待入账，不让一人挡住整局**（第 4 轮 r2-gw#5 / #6，未编译）：帮战结算里某人的未决指令满了、或他冻结中，只把他那一笔记进 `guild_war_credit_owed`、由循环用预发的同一个 op_id 补插；已删除的人什么都不写。详见 [guild-play-v2-implementation-plan.md](../planning/guild-play-v2-implementation-plan.md) §7、§8。

- **审计消费者的坏消息先写死信、再提交**(2026-11-26)。问题:解不出、主键为 0、超列宽的审计消息只记日志就提交越过,原件只在原 topic 保留期内取得到。
  做法:批处理自己写本组死信,写在一批的最前面,这样不管之后提交整批还是前缀,越过的坏消息都已在死信里;写不进就整批不提交、停下。
  不给 reader 模式的框架加死信:只有批处理知道哪条是坏的。详见 `kafka-bound-consumer-group.md` §15.6。

### 1a.3 人工终结与核账

- **人工终结只有一份共享判据**（`go/shared/assetop` 的 `JudgeManual`）：行必须静默够久才能人工终结，静默间隔取 max(30 分钟, 租约)，见证看租约、最后一次发送时刻（`last_send_ms`）与 `attempts`；两个 `assetopfix` 判「从未应用」时先在本机单调时钟上等观察窗口 max(1 分钟, 2×租约)、再读行与账本，跨窗口只比租约与发送时刻，条件写用第二次读到的见证（2026-11-26，未编译；设计记录 [data-consistency-guarantee-map-20261020.md](data-consistency-guarantee-map-20261020.md) §6.2 第 2 条补记）。guild、GM 回收都改调它，不各写一套。详见 [exploit_loss_prevention_zh.md](exploit_loss_prevention_zh.md)、[guild-phase2/05-economy.md](guild-phase2/05-economy.md)。
- **GM 回收的人工终结按账本判，且先登记后处置**：玩家侧明确拒绝的记 REJECTED 或 ABORTED，从没应用过的记 ABORTED，已应用或部分应用的拒绝人工终结，查不到的记 PARTIAL；`needs_review` 里的指令要人工处置时，先用 `RegisterRecallReviewHandled` 登记，再动手。详见 [exploit_loss_prevention_zh.md](exploit_loss_prevention_zh.md)。
- **角色名两阶段：先预留，建角提交后再绑定**。在役角色的名字不能被放掉；登记超过 30 分钟、没有活角色的预留名字由 `create_residual -target names` 收；判不了陈旧的建角 ref 标成保留，不占每轮扫描名额。详见 [guild-phase2/03-names.md](guild-phase2/03-names.md)、[horizontal-scale-logical-db.md](horizontal-scale-logical-db.md)。
- **修复工具用单独的修复身份，按工具实际执行的语句逐表授权**（负责人 11-19 定）：闸门行只读，墓碑只许插入，不给 DDL 和 GRANT。不选给维护身份开业务表写权限：能改闸门行就能解冻被冻结的库。详见 [mysql-backup-pitr-runbook.md](../ops/mysql-backup-pitr-runbook.md) §4.1a。

- **判陈旧写墓碑前的证据,复核后够用**(2026-11-26)。整体回档到 T 时,玩家片没有提交点就是「T 之后才提交」,写墓碑是正确结局;
  别的账号上的 ACTIVE ref 11-12 起已逐片查。剩下的单库回档三重交集不加代码,理由与被否决的「按分片最近写入时刻猜回档」见
  `horizontal-scale-logical-db.md`「标了保留的建角 ref」一段末尾。

### 1a.4 对局终局与冻结

- **终局先取证，并且有硬上限**：match 不可用时不在截止 + 60 秒就作废已打完的局，先向 battle 取证（`GetBattleTerminalDecision`）；证明不了也有硬上限，ABORT 最晚约在截止 + 14.2 分钟；scene 侧 FIGHTING 冻结续冻最多到期 + 15 分钟，锁的 TTL 覆盖这个上限。详见 [cross-zone-matchmaking.md](cross-zone-matchmaking.md)、[turn-battle-gap-closure.md](turn-battle-gap-closure.md)。
- **备战预扣的银两只留一条退费通道**（第 4 轮，未编译）：退费只由 scene 做，match 不发退费邮件；待退银两与道具预留共用同一次 SQL 终局复核，ABORT 或没有可裁决原件才退；先入账再清标记；别的局没结清时拒绝新备战。详见 [battle-jianghu-grudge-duel-phase1-implementation-plan.md](../planning/battle-jianghu-grudge-duel-phase1-implementation-plan.md) 末节、[battle-item-reservation.md](battle-item-reservation.md)。
- **帮战结算在行锁内复核快照**（第 4 轮，未编译）：开战只采信服务端推出的目标；结算按锁序点锁灵脉与追杀令，与事务外读到的快照不符就整笔重算（有界重试），不改 Kafka key；赏金与退款随结算进同一事务；追杀令到期原路退回。详见 [guild-play-v2-implementation-plan.md](../planning/guild-play-v2-implementation-plan.md) 末节。
- **预扣的钱随角色走，缺陷兜底要计数告警**（第 4 轮剩余与取舍，2026-11-30，未编译）：角色官方过户只清社交痕迹，普通战书待退银两与道具预留一样留给终局复核；「COMPLETE 已应用而标记还在」按已消耗清掉不退时计数并告警 `SceneJianghuDuelFeeConsumedAfterAppliedSettlement`，叫人核对补发。详见 [battle-jianghu-grudge-duel-phase1-implementation-plan.md](../planning/battle-jianghu-grudge-duel-phase1-implementation-plan.md) 问题 5、问题 6。

### 1a.5 资产与交易

- **强化带期望等级**：客户端带上看到的等级，服务器对不上就拒，重发不会多强化一次；临时格满了直接拒，战斗中也能取回。详见 [equipment-enhance-inlay.md](equipment-enhance-inlay.md)、[bag-rule-policy-layering.md](bag-rule-policy-layering.md)。
- **交易交付先买家后卖家，退回腿不受获取封禁**：退回腿带 `TX_AUCTION_RETURN`，scene 不按获取封禁拦；每条发放腿记下付出的是谁托管的资产（`escrow_owner_id`），按托管者判。详见 [jubaozhai-market.md](jubaozhai-market.md)、[player-inbox-service.md](player-inbox-service.md)。
- **资产通道入账前先做溢出预检**，溢出就拒，不写半截。详见 [guild-phase2/04-asset-channel.md](guild-phase2/04-asset-channel.md)。
- **奖励邮件的请求只由奖励行构造**（第 4 轮，未编译）：同一幂等键每次重发逐字节相同（`ExpireMs=0`、标题正文在结算时冻结进奖励行），未装配发件时带附件的奖励不落已领取。详见 [season-team-tournament-v1.md](../planning/season-team-tournament-v1.md) 第七节、[mail-system.md](mail-system.md)。
- **两名玩家之间的交换走 trade 托管合同，不在 scene 同一帧改两个人**（第 4 轮 r2-craft#1，未编译）：悬赏求书改成 trade 的 kind 7 求购单，揭榜与付款由合同按腿推进、各腿幂等，scene 旧揭榜整条退役。两边各自存盘只落一边时，银两或技能书就多一份。详见 [skill-book-wanted-order-trade-escrow.md](skill-book-wanted-order-trade-escrow.md)。
- **玩家存档里的集合有上界**（第 4 轮 r2-craft#2，未编译）：技能书书架 100 本，制书、开卷、揭榜送书三处在副作用之前判满。详见同上 §10。
- **寄售交付转人工时付款还在，就重试交付，不终结订单**（第 4 轮 r2-mall#1，未编译）：商城人工处置新增 RETRY_DELIVERY，RETURN_TO_SELLER 只认付款已撤销；trade 侧交付腿部分发放可以补发缺口、不走退款。详见 [jubaozhai-market.md](jubaozhai-market.md) §16.1。
- **只影响展示的计数也要原子取走再入账**（第 4 轮 r2-craft#4，未编译）：名匠口碑离线回账用一段 Lua 取走（HMGET + HDEL）再入账，入不了原样还回。详见 [craft-proxy-reputation-digest-and-hot-ranking.md](craft-proxy-reputation-digest-and-hot-ranking.md) §2.5。

### 1a.6 管理接口与可观测

- **网关区服写入用乐观并发**：表上加 `version` 列，写入必须带 `If-Match`（没带回 428，对不上回 412），错误体统一用 ProblemDetail。不选「后写覆盖前写」：两个运维同时改，前一个人的改动会被静默盖掉。详见 [zone-full-handling.md](zone-full-handling.md)。
- **存盘最终被拒在 scene 侧计数**：`scene_player_store_save_refused_total{result}`，包括 scene 发送前按传输上限拒掉、go/db 根本收不到的那一笔；告警 `ScenePlayerStoreSaveRefused`。只看 go/db 的计数会漏掉这一笔。
- **发号槽位回收比 ModRevision**：只删「还是我读到的那一版」的槽位，已被别人重新申领的不会被过期的回收删掉。
- **运维工具的危险操作缺省要证据**（第 4 轮 r2-ops#1，未编译）：`table-bundle rollback` 不加 `-force` 时两个目录必填，并按 `GET /admin/tables` 的生效包与 `-target-digest` 核对，永久表丢行检查缺省就跑。详见 [config-table-hot-reload.md](config-table-hot-reload.md) §9。
- **热关停的受保护名单含存盘**（第 4 轮 r2-ops#2，未编译）：go/db 把 `SavePlayer` 设为受保护方法，通配规则关不掉存盘。详见 [rpc-kill-switch.md](rpc-kill-switch.md) §8.1。
- **没接线的强一致模式启动即拒**（第 4 轮 r2-oa#1，未编译）：线性一致归属权威 `Mode=enforce` 缺实例租约续约与实例身份，开了只是看起来生效，改为启动即拒（fail-closed），shadow 不变。详见 [linearizable-owner-authority.md](linearizable-owner-authority.md) §7。
- **集群接线缺一段就整条功能不通，由部署契约钉住**（第 4 轮 r2-tn#3）：match 的 FriendRpc / ChatRpc / GuildRpc 直连 infra namespace 的 Service，三个服务的准入名单都加 match（MailRpc 同一写法，批 W）。详见 [battle-jianghu-grudge-duel-phase1-implementation-plan.md](../planning/battle-jianghu-grudge-duel-phase1-implementation-plan.md)「K8s 上的跨服务接线」。

- **「还有多少条」的 gauge 要配「多久没数成」**(2026-11-26)。gauge 一注册就是 0、数不成时停在旧值,单看它分不清没有积压和没数成。
  详见 `horizontal-scale-logical-db.md`「标了保留的建角 ref」一段的设计记录。
- **用 increase 表达「持续」时,统计窗口必须短于 for**(2026-11-26)。窗口比 for 长,一次瞬时失败也会响。详见 `kafka-bound-consumer-group.md` §15.5。
- **按业务键 upsert 而行号由应用发时,更新分支要带业务键条件**(2026-11-26,网关白名单)。问题:行号撞上别的业务键的行时,
  `ON DUPLICATE KEY UPDATE` 命中的是主键,不带条件就改掉了那一行;同一事务的回读能发现大多数情形,但本键已存在、值又相同时发现不了。
  做法:更新分支写成 `CASE WHEN 业务键相同 THEN 新值 ELSE 原值 END`,撞号时什么都不改,由回读发现本键没写进去、回滚重试。
  不用 `IF()`:MySQL、TiDB、H2 都认标准 CASE。不改成先查后写:那会重新引入唯一键上的死锁环。详见 `ZoneWhitelistRepository.UPSERT_SQL` 的注释。

- **一个错误码只表示一件事,客户端按码分支才可靠**(2026-11-26,EnterGame)。2005 曾同时表示「进场还在进行」「角色交易冻结」「进场池满」,
  客户端重发撞上后两种会白等 60 秒。做法:保留 2005 的契约原意,另两种各发新码;不把「进行中」挪到已有的 2007,因为那样改的是两版共享契约里写明的含义。
  详见 `client-request-ordering.md` §6.2。

## 2. 方法与范围

第一轮按子系统分区，每区一名查找员。本轮换成四种查法：

| 查法 | 内容 | 状态 |
|---|---|---|
| (a) 增量对抗评审 | 基线 `bf3c60632` 到 HEAD，加工作区里涉及存盘、加载、会话、资产的改动，逐个尝试推翻 | 第一波 4 路、第二波 6 路已完成（第二波有 4 路提前收尾，未读部分见 §6）；C++ 收件箱 / 号段引导 / trade / friend / 邮件清扫 1 路待做 |
| (b) 补覆盖 | 第一轮 §1 的未读段；各业务系统持久组件写入口是否绕过冻结闸或退出闸 | 待做 |
| (c) 复核 | 第一轮 §4 的 23 条未复核 low | 待做 |
| (d) 换视角连续查找 | 按资产追踪、按故障、按入口，连续两轮无新发现才停 | 待做 |

第一波四路的范围：

| 路 | 范围 |
|---|---|
| A1 | go/scene_manager 的 leave_release / leavescenelogic / enter_holder_release / enterscenelogic；go/player_locator 的 markoffline / leasemonitor / session_cas / session_reconciler / gate_session_index |
| A2 | C++ scene 的 release_fence.h、player_lifecycle 改动段、player_scene、scene_manager_response_handler；gate 的 scene_route_helper、scene_entry_dispatch、client_session_handler、client_request_lane、login_admission |
| A3 | go/db 的 saveoutbox（generation / replay / scripts）、kafka（save_outbox_note / route_ready_gate / key_ordered_consumer / task_result_notify）、barrierrestore 与 save_barrier_restore 工具、shared/placement/route_ready；顺带 retry_stranded、durable_enqueue 的主路径 |
| A4（data_service） | data_logic、routing、store/route_reads、route_reconcile、routetool、debug_fetch / debug_import / debugutil |

第二波六路的范围（基线 `8767c5027` 到 HEAD `c63b22dca`，加工作区；合服与 login 从 `bf3c60632` 起）：

| 路 | 范围 | 完成度 |
|---|---|---|
| persist-schema | 字段保护：台账与生成器、go/db 的 persist_schema / player_row_fence / key_ordered_consumer、barrierrestore 的 schema_gen、C++ 携带（工作区未跟踪文件）、debug_import 世代检查、告警 | 提前收尾 |
| battle-settlement | §2.4 三处修复：player_battle、bag_service、result_commit、settlement_outbox、battle_room_manager | 完整 |
| mystery-merchant | 神秘商人：C++ 系统与 handler、proto、scene_manager 的 mystery_merchant.go | 完整 |
| route-reconcile | data_service 路由自动对账 routereconcile（reconciler / cache）、配置接线、shared/placement | 提前收尾 |
| merge-zone | tools/merge_zone（merge_run、preflight、player_rows、unmerge 调用点）、guild merge_fence | 提前收尾，只读完主流程 |
| login | loginsession、sessionfence、账号目录四个写者、kill switch、deprecation | 提前收尾，loginqueue 与 dataloader 未读 |

- **只读约束**：每个代理的提示都写明不建、不改、不删文件，`git show` 不重定向，不跑构建和测试。两波结束后都检查了代理转录：没有 Edit 或 Write 调用，也没有重定向成文件（第二波唯一命中是 `2>&1`）。
- **第二波的两份输出**：周额度触线时，我给 4 路发了"立即收尾"消息。消息是另起一个续跑实例送达的，工作流里原来的实例照样跑完，所以这几路各有一份结构化结果、一份收尾报告，内容互有增减。本文取两份的并集，严重度不一致的地方逐条注明。
- **严重度口径**同第一轮。项目尚未上线，只在混版窗口出现的问题降一级并标注。

## 3. 发现（本审计均未做对抗复核；第一波有 6 条已由修复会话复核并落码，见 §5）

### 3.1 第一波：第一轮修复本身的缺陷

| 编号 | 问题 | 位置 | 触发时序 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|---|
| r2-gate#1 | **§2.1 的 R5 有缝**：LeaveGame 先于本次登录的 Bind 到达 gate 时，重置记下的是旧代次。之后到达的 Bind(gE) 不被过滤并清掉标记；session_ended 释放把 location 删掉后，gate 仍留着旧路由和 `ownerEpoch=E`。同一连接再次 EnterGame 时，gate 按旧路由把旧 epoch 补发到原节点 X，scene_manager 同时铸造 E+1 并落到 Y | 钩子 `cpp/nodes/gate/handler/rpc/client_session_handler.cpp:1144`；重置 `cpp/nodes/gate/handler/event/scene_route_helper.h:153`；判据 `:176`；补发 `:367`、`scene_entry_dispatch.cpp:359`；login 先 Bind 后复查 `go/login/internal/logic/clientplayerlogin/entergamelogic.go:791`、`:813` | ① EnterGame 已受理，Bind(gE) 还在 Kafka；客户端发 LeaveGame，gate 收包即重置，记下 g0。② 后台链已过 `:813` 复查，EnterScene 照常执行；Bind(gE) 到达，gE>g0，转发到 X 并清标记。③ LeaveScene 派发 session_ended，X 存盘、写 A1′、销毁，location 被删。④ 同一连接 EnterGame(gF)，gate 按旧路由带 E 补发到 X，scene_manager 铸 E+1 落到 Y。⑤ X 若先于铸造完成核对，会建出幽灵实体：gate 改绑到 Y 之前，客户端操作落在 X 上，随后被 CAS 拒掉（毫秒级丢失）；幽灵实体长期挂在 AOI 里。若铸造在前，X 回 3023，登录类型被这次补发消耗，Y 收到 0 型进场 | 默认路由模式可达，无开关。改包客户端可稳定复现；普通客户端需要在加载中点"返回"，并恰好落在 Bind 的 Kafka 消费延迟里 | 未登记；[location-release-binding.md](location-release-binding.md):153-158 声称这种情形已覆盖 | 很可能 |
| r2-db#1 | **§2.2 补投把发布失败也计次**：Lua 先把 attempts+1 再交出意图，Publish 失败不回退。go/db 到 Kafka 的生产持续不可用、且实体已销毁时，约 21 分钟后 attempts 到 8，意图进入 exhausted；Kafka 恢复后没有路径重置计数，玩家登录在父提交屏障处报 not committed，无法产生新版本 | `go/db/internal/saveoutbox/scripts.go:90-92`、`:76-79`；`replay.go:288-293`；MaxAttempts 缺省 8（`replay.go:75-77`）；登录卡点 `go/login/internal/logic/pkg/dataloader/parent_commit_barrier.go:42` | ① Kafka 生产不可用。② 期间场景节点崩溃或排空看门狗销毁实体（`player_lifecycle.cpp:3410-3423`），最后版本只剩 outbox 一份。③ 每拍先计数、后 publish_error，约 30s + 10…600s 退避，合计约 21 分钟到上限。④ 恢复后不再投，人工 HDEL 前该玩家无法登录 | 默认 dual 可达；需要"Kafka 故障 ≥ 约 21 分钟"和"实体已销毁"同时成立。数据不丢（仍在父快照和意图里），但故障后会大面积锁登录 | 部分登记：`db-write-fencing-mysql.md:1628-1631` 和告警 `deploy/k8s/db-task-retry-alerts.yaml:487-501` 写了 exhausted 要人工处理，但归因只写了消费侧 | 很可能 |
| r2-sm#3 | **LeaveScene 把"负载表里查不到持有节点"当作释放证据**：`scene_nodes:zone:{z}:load` 键丢失或被淘汰时，ZCARD=0、ZSCORE 为空、没有 death_at，会判 `owner_dead`。之后每次登出或断线清理都会按 any 模式立即删 location，下次进场铸造 E+1，持有节点未落盘的部分回档 | `go/scene_manager/internal/logic/leavescenelogic.go:314`；`enterscenelogic.go:1048-1068`；`reentry_barrier.go:149-152` | ① load 键丢失。② leader 下一拍 ZADD 补回之前，有玩家登出。③ 判 owner_dead，立即删 location。④ 进场铸造 E+1，持有节点未落盘的进度被拒 | 需要 load 键丢失；leader 每拍 ZADD，窗口约一拍。EnterScene 本来就用同一判据，这次修复把它扩到了每次登出都会走的路径 | 未登记（设计 §3.1 证据 2 只写"同判据"） | 很可能 |

### 3.2 第一波：其他新发现

| 编号 | 问题 | 位置 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|
| r2-sm#1 | forced 计数和 ERROR 日志在删除 Lua 的结果出来之前就记了。Lua 返回 -1（GET 之后有并发 EnterScene 改写）或 0（已被别的调用删掉）时没有真正删除，却照样计 forced，触发告警 `SceneManagerLeaveReleaseForced` 误报；released 同样多计 | `go/scene_manager/internal/logic/leavescenelogic.go:241-245`、`:260-268`；告警 `deploy/k8s/scene-manager-alerts.yaml:658` | 默认开启（`LeaveSceneHolderReleaseWaitSeconds` 缺省 600）；需要恰好并发，很少见。只影响观测 | 未登记 | 确定 |
| r2-sm#2 | 600s 等待计时用的是各 scene_manager 副本的墙钟。副本 A 写 first_ms，副本 B 时钟快 Δ 或 NTP 跳变，算出的等待时长就多 Δ，提前 forced；forced 只比对 location 原文，若持有节点仍在重试存盘，就按 §2.1 原路径回档 | `go/scene_manager/internal/logic/leave_release.go:178-192`；`leavescenelogic.go:324` | 默认配置可达，但要持有节点已卡住，且副本间有时钟偏差 | 未登记（设计 §3.2、§3.6 没写时钟偏差语义，AGENTS §11.3） | 确定；影响面小 |
| r2-db#2 | legacy 存活暂停只挡之后的补投。已经发到 Kafka 的旧补投副本 V1，在 dual→legacy 降级后会被 legacy 无条件写入，盖掉 V2 | `go/db/internal/saveoutbox/replay.go:173-182`；`generation.go:69-95`；§8.6 降级步骤 `db-write-fencing-mysql.md:1012-1014` 没要求积压清零 | **仅混版或降级窗口**；缺省 dual（`db.yaml:177`、`config.go:132`） | 未登记；是第一轮 go-db-pipeline#2 的新变种 | 很可能，窗口窄 |
| r2-db#3 | 在途重试戳只取较大值，且用本机时钟。某个 go/db 实例时钟超前 Δ 时，补投会推迟约 Δ+2 分钟且不计次，期间玩家被锁登录；C++ 写新版本时不清这个戳 | `go/db/internal/saveoutbox/scripts.go:134-143`、`:86-89`；`go/db/internal/kafka/save_outbox_note.go:73` | 默认 dual；需要时钟故障加原件丢失 | 未登记 | 代码路径确定，影响取决于偏差幅度 |
| r2-ds#1 | debug_import bundle 模式"目标≠导出来源"的身份闸对 TiDB 等于没有：取不到 `@@server_uuid` 就返回空串，空的一侧直接跳过比较；地址闸只认回环地址。把线上 TiDB port-forward 到 127.0.0.1 并混用配置时，`--dry-run=false` 会把线上两张玩家行 REPLACE 成导出时的旧状态，并把行内围栏抬高，之后在线 scene 的存盘全被判 stale_owner | `go/data_service/cmd/debugutil/connect.go:101-113`、`:153-171`；`cmd/debug_import/bundle_import.go:451-465`、`:381-390`；`go/db/internal/kafka/player_row_fence.go:160-161` | 运维误用才触发；`-dry-run` 缺省 true（`main.go:63`），还需混配 | 未登记；`docs/ops/online-debug-data-fetch.md:57`、`:88` 写"按 server_uuid 拒绝"，没提 TiDB 例外 | 存疑（TiDB 对该变量的实际行为未核实） |
| r2-ds#2 | bundle 导入重铸 epoch 只取 max(线上, 本地 owner)+1，不看本地两张表的行内围栏。本地 Redis 被 FLUSHALL 而 MySQL 和 Kafka 没清时，epoch 更大的残留 DBTask 会冲掉导入的数据，之后本地新登录的存盘被判 stale_owner | `go/data_service/cmd/debug_import/bundle_import.go:381`、`:487-493`（文件头 `:39-41` 的说法在此情形不成立）；`player_row_fence.go:157-173` | 只影响本地调试环境；需要 `-dry-run=false`、`-replace` 和"清了 Redis 没清 MySQL/Kafka" | 未登记 | 很可能 |

**附带观察（非数据问题）**：客户端可以直接发 Disconnect（消息号 58），它在 `IsClientMessageId` 白名单里，和 `cpp/nodes/gate/handler/rpc/login_admission.h` 注释里"gate 合成"的说法不符。影响只限本人掉线，§2.1 修复之后不会回档。

### 3.3 第二波：medium

| 编号 | 问题 | 位置 | 触发时序 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|---|
| r2-battle#1 | **§2.4 social-match-battle#2 修复缺陷：落库重试轮无条件重写全部成员的 pending。** 一轮里只要有一名成员没拿到确认，下一轮就对全部成员再 SET 一遍；已被 scene 应用并销账的成员，pending 复活，下次登录重复发奖 | 每轮遍历全部成员、不记成员级状态：`cpp/nodes/battle/logic/battle_room_manager.cpp:1475-1503`（成功判定 `:1482`，未发出按失败计 `:1501`）；整轮全成功才置 staged：`cpp/libs/services/battle/system/result_commit.h:118-126`；无条件 SET：`cpp/libs/services/battle/settlement/settlement_outbox.h:429-432`；销账删 pending 与锁：`settlement_outbox.h:461-468`，回调摘账本：`cpp/libs/services/scene/battle/system/player_battle.cpp:329-330`；离线暂存锁不在就不动：`player_battle.cpp:528-538`；登录钩子只看账本不看锁：`:2207`→`:2077`→`:1727` | ① 全球确认模式对局收尾，第 1 轮落库给 A、B 各 EVAL。② A 写成功；B 回 ERROR、空应答（连接中途断开）或命令未发出，整轮判失败，退避 1~30s。③ 退避期间 A 的 scene 读到 pending（reaper 在 deadline 后补读、A 重登的登录钩子或 RunLoginRechecks），应用、登记账本、落盘，销账 Lua 删 pending 与锁，账本条目被摘。④ 第 2 轮对全部成员无条件 SET，A 的 pending 复活，此时锁已不在、账本里也没有这一局。⑤ 结果发出并回执，派发给 A：A 离线或退出中时，离线暂存因锁不在什么都不做，pending 留下；或第 2 轮之后、回执之前节点停机，pending 同样留下。⑥ A 下次登录，登录钩子读到 pending、账本无记录，整笔再发一次（金币、掉落、任务进度翻倍）。A 在线时派发路径会丢弃并条件删除，能自愈 | 门控：只有确认模式（CreateBattle 带 `placement_operation_id`，`battle_room_manager.cpp:655`）会触发，该字段只由全球编队填写（`go/match/internal/logic/gather.go:338-341`），`GlobalMatch.Enabled` 缺省 false（`go/match/etc/match_service.yaml:6`）。开通后需"一轮部分失败"加"该成员在退避窗口内被应用并销账"；deadline 强制平局时 reaper 补读与重试大致同时，更容易撞上。加重变种：积压索引键类型被写坏时每轮都部分执行又判失败，落库无次数上限（r2-battle#4），可反复刷奖 | 未登记。第一轮 §2.4「修复」、`docs/design/cross-zone-matchmaking.md` §13.6 更正（:556-576）、`result_commit.h:64-67` 只论证了"回执后不改写" | 很可能。主会话抽查：落库循环与无条件 SET 属实；scene 侧离线暂存早已因同类缺陷改成"锁匹配才写"（`settlement_outbox.h:434-443` 的注释），battle 侧落库没有跟上 |
| r2-mz#1 | **合服 copy 模式删掉提交屏障、保留 owner_epoch，被拷的老玩家整批无法登录，且恢复工具拒收这批人** | 删键清单含 `player:{pid}:save_barrier`：`tools/merge_zone/player_rows.go:702-705`、`:725`；调用点：`tools/merge_zone/merge_run.go:493`（copy 合服）、`tools/merge_zone/unmerge.go:289`（copy 撤销）；owner_epoch 刻意不删：`tools/merge_zone/scene_hot_state.go:50`；登录卡点：`go/login/internal/logic/pkg/dataloader/parent_commit_barrier.go:110-111`（及 `:153-155`）；恢复工具拒收无落点记录者：`go/db/internal/barrierrestore/restore.go:430-438` | ① 以 `-player-rows-mode copy` 合服，P2~P6 通过。② 步骤 1 按列名逐字节拷两表行（带行内围栏），随后删父缓存、子缓存、资产证据与 `save_barrier`，owner_epoch 保留。③ 按 runbook 直接开服，全程没有重建屏障的步骤。④ 曾进过场景（owner_epoch≠0）的被拷玩家登录，`beginParentLoad` 报"历史玩家父快照与提交屏障缺失，需要停写恢复"。⑤ pending 只在 scene 存盘时写，进不了场就不会自愈。⑥ 按设计跑 `save_barrier_restore`：v1 要求显式落点记录，copy 合服者没有，被拒。copy 撤销对全部清单玩家同样删屏障 | 门控：`-player-rows-mode copy`。缺省 pin（不调 `invalidatePlayerCaches`），但 runbook §5.1 要求多 data Redis 集群部署只能用 copy。一用即必现，与故障无关。fail-closed，不丢资产 | 部分登记：`db-write-fencing-mysql.md:1562`、`shared-redis-split-by-purpose.md:136` 写了"合服 / 撤销必须删屏障、之后重建才能放流、当前无自动补种"；但合服 runbook 全文没有屏障重建步骤（grep 无结果），恢复工具拒收这批人也未登记 | 很可能。主会话抽查：删键清单、调用点、登录报错分支、runbook 无相关步骤均属实 |
| r2-ps#1 | **字段保护台账在 bootstrap 期把新增持久字段一律记为世代 1。** 上线后若台账仍是 bootstrap，滚动发布时旧 go/db 会把新列静默丢掉或读成旧值，C1 / C1b / C2 只比世代号，拦不住 | `tools/proto_generator/protogen/internal/persistschema/apply.go:43-46`；`proto/persist_schema_gen.txt:7`（state=bootstrap）、`:212`（mystery_merchant 已落在世代 1）；`go/db/internal/kafka/persist_schema.go:173`（C1）、`:186`（C1b）、`:195`（C2）；`key_ordered_consumer.go:515-519`；`player_row_fence.go:188`；`deploy/k8s/README.md:2396`（"最后由负责人改为 active"） | ① 版本 R2 新增顶层持久列 F（例如限购或幂等账本），生成器仍记世代 1。② 滚动发布，R1 go/db（不认识 F）与 R2 并存。③ R2 scene 存盘戳为 1，落在 R1 go/db：C1 不拦，`tx.Save` 只写认识的列，F 停在旧值，照常 ACK。④ 或冷加载落到 R1：只 SELECT 认识的列，C2 不拦，父快照缺 F。⑤ scene 加载后再存盘，F 被写成零值或旧值。F 若是限购或幂等账本，就会重复发放 | 仅混版窗口。项目未上线，首次上线整批起步不触发；上线后第一次带新持久列的滚动发布即可触发，前提是台账没切 active。没有任何机器门禁把台账状态与上线绑定，`docs/ops/release-checklist.md` 没有这一步 | 部分登记：`mixed-version-persist-field-protection.md:402`（§8.1 第 2 步）、`:606`（v0.4）写了发号规则；没写"同为世代 1 的两个二进制字段集合可以不同"，也没写上线前要切 active | 很可能。严重度两份输出不一致：结构化结果按"默认滚动发布可达的回档或丢资产，混版降一级"定 medium；收尾报告定 low |

### 3.4 第二波：low

| 编号 | 问题 | 位置 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|
| r2-battle#2 | §2.4 修复缺陷：落库进行到一半时停机或崩溃，同一局只有部分成员的 pending 落地，结果永不发出。A 拿到奖励，B 的消耗与 HP 不结算，评分与帮会历练都不计 | `cpp/nodes/battle/logic/battle_room_manager.cpp:1707`（AbortAllRooms 先停落库再清房）、`:1475`；`result_commit.h:127`（未 staged 不发）；`docs/design/cross-zone-matchmaking.md:569` | `GlobalMatch.Enabled` 门控；需一轮部分失败后在退避窗口内停机或崩溃 | 部分登记：:569 接受"奖励有、评分无"，没写同局成员不对称 | 确定 |
| r2-battle#3 | §2.4 cpp-economy#0 修复缺陷：号段预检只读 `Available()`，不触发续段。"所需新实例数 > 当前剩余 > 预取阈值、且没有下一段"时，结算一直延后，最终可能被下一局覆盖单槽 pending | `cpp/libs/services/scene/battle/system/player_battle.cpp:774`、`:1764`；`cpp/libs/modules/id_segment/guid_segment_client.cpp:155`、`:259`；`guid_segment_client.h:88`；`bin/etc/base_deploy_config.yaml:213` | 缺省 item 号段已启用；step 缩到下限 1000 时阈值为 100。现有掉落表每只怪最多 2 个掉落槽，几乎不可达，取决于配表。资产通道 `ApplyCredit` 预检同根因（`asset_op_system.cpp:675-693`，AssetOp 门控） | 未登记 | 很可能 |
| r2-battle#4 | 个人结算落库轮次没有上限：持续 ERROR（OOM、NOAUTH/ACL、键类型错）时房间永久滞留、结果永不发出、节点无法排空，并放大 r2-battle#1 | `result_commit.h:118-126`（失败只用于算退避）；`battle_room_manager.cpp:1420-1424`、`:1453-1455` | `GlobalMatch.Enabled` 门控 | 未登记（§13.6 只写"Redis 不可用时等恢复"）；违反 AGENTS §11.3 重试须有上限 | 确定（仅收尾报告） |
| r2-ps#2 | 字段保护修复缺陷：欠款守卫遇到"已有欠款带未知字段"返回 `kFeatureUnavailable`，收件箱执行器把非 kSuccess 一律当终态 REJECTED，GM 追缴永久丢失（守卫注释说"由新版节点来挂"，实际不会再投）。变种：将来 `reserved` 退役欠款字段后，残留字节永远是未知字段，同币种每次挂欠款都被拒 | `cpp/libs/modules/currency/system/currency_system.cpp:357-367`；`cpp/libs/services/scene/player/system/gm_sanction_inbox_executor.cpp:31-34`、`:124`；`player_inbox_system.cpp:880-883`；`go/player_inbox/internal/inbox/decide.go:68-69`；物品同源 `cpp/libs/modules/bag/item_store.cpp:325-328` | 收件箱消费缺省关（`bin/etc/game_config.yaml:35`）；变种 A 仅混版，变种 B 要将来退役字段。开收件箱或开始退役字段后应复评为 medium。代码是工作区未提交的字段保护第 3a 批半成品 | 未登记（设计 §4.4 `:243` 只写"GM 操作返回错误"；`:133` 称退役残留"无害"，与守卫判据矛盾） | 很可能 |
| r2-ps#3 | 引导关闭标记的"只关不开"只在单个进程内成立：标记丢失（备份恢复、主从切换、误删）后重启的 go/db 读到 Nil 判为开放，C0 失效，各 Pod 状态不一致且无告警 | `go/db/internal/kafka/persist_schema.go:48-50`、`:59-69`、`:74-85`、`:108-121`；`go/db/db.go:194-205`；`deploy/k8s/README.md:2396`；`deploy/k8s/persist-schema-alerts.yaml:95-105` | 仅混版窗口，需丢键加重启。世代 ≥2 后 C1b 能兜住 | 未登记；注释 `persist_schema.go:49` 与 README:2396"误删也不放宽"与重启后的行为相反 | 确定 |
| r2-ps#4 | C0 / C1b 进死信后，文档给出的恢复路径都走不通：重放必然再被拒；`save_barrier_restore` 因 `outbox_*` 字段或 zone 待补投索引残留而拒绝；单表死信时 `readPair` 拒绝。玩家被父提交屏障永久卡在登录，只能手改 Redis 与 SQL | `go/db/internal/kafka/key_ordered_consumer.go:2324-2333`；`persist_schema.go:169-171`；`go/db/internal/saveoutbox/scripts.go:63-67`；`go/db/internal/barrierrestore/restore.go:329-331`、`scripts.go:35-44`、`:52-56`；`parent_commit_barrier.go:42`；`deploy/k8s/README.md:2399-2402` | 需 C0 或 C1b 真的触发（误部署，或关闭引导期时仍残留未盖戳意图）；缺省未关闭引导期、世代为 1，不触发 | 部分登记：设计 `:346`、`:370`（L-G）给出的处置是重放或恢复工具，没写二者都不可用；同根因见第一轮 §4"DBTask 被永久拒绝后被登录预检锁死" | 很可能（仅结构化结果） |
| r2-ps#5 | 合堆守卫只改了一部分：`IsIndependentInstance` 已用于 3 处，但入包规划与装备预检仍只看 `has_equip`，头注释却声称三处共用。带未知字段的非装备实例入包时规划与提交分叉，Debug 下 `assert(false)`，Release 返回 `kInvalidTableData`，批次零改动 | 已改：`cpp/libs/modules/bag/item_store.cpp:182`、`:322`、`:416`；注释 `item_store.h:159-162`；未改：`bag_system.cpp:647-648`、`cpp/libs/services/scene/player/system/player_equip.cpp:442` | 仅混版窗口，且需有调用方把带实例数据的 ItemComp 交给 `AddItems`（未找到）。不丢资产 | 未登记 | 存疑（仅收尾报告；工作区半成品） |
| r2-mz#2 | runbook 称 copy 合服后源区库是"冷副本、可按备份口径归档"，但落点记录指向源区的玩家不拷行，源区库仍是他们的真源。照 runbook 归档后，这批人存盘无限延后、登录读失败 | `docs/ops/merge-zone-runbook.md:335`、`:1097-1098`；`tools/merge_zone/merge_run.go:472-476`；`placement_ops.go:137-140`；`docs/design/player-storage-placement.md:328`、`:332` | copy 模式加"源区玩家已有指向 src 的落点记录"（PinOnCreate 缺省 false，但设计终态是全部钉完）加运维下线源区库。人为动作，最高 low | 未登记（runbook §5.1 与设计 §10.2 矛盾） | 很可能（仅结构化结果） |
| r2-rr#1 | 路由对账 leader 内存里的未决行在换届时丢失：cvm 已越过这些行，新 leader 标记可信时不预热，增量扫不到，缓存一直缺键或错值，读方仍信任就绪标记，带非 home 落点的玩家会写错库 | `go/data_service/internal/routereconcile/reconciler.go:736-738`、`:1309-1321`、`:1224-1225`、`:1700-1706`、`:1797-1817`、`:984-986`；`cache.go:436-438` | 门控：`RouteStore.Mode=db_first`（缺省 redis，`data_service.yaml:185`）、`ArmReadyMarker=true`、读方开关打开，再加 noeviction 拒写与换届同时出现 | 未登记 | 代码路径确定，受害面推断（仅收尾报告） |
| r2-rr#2 | `ArmReadyMarker=false` 下 mapping Redis 身份变化后，追平起点只取 cvm−60s，不看随旧备份恢复的水位键；从旧备份恢复或提升落后副本时，中间这段变动的映射永不补回 | `reconciler.go:1679-1692`（对照 Arm=true 路径 `:1709` 用 min(标记水位, cvm)）；`store/route_reconcile.go:419` | 门控 `db_first` 且 Arm=false；需从旧备份恢复。P1 冻结窗口内无合服搬库，以缺键 fail-closed 为主 | 部分登记（文件头 `:42-43`） | 很可能 |
| r2-rr#3 | Arm=false 时，Redis 整体丢失后的全量追平一旦中断，就永久退化为只回看 60s：leader 同一拍用 SET NX 重建了水位键，抹掉了"水位键缺席即全量"这个唯一信号，cvm 也没归零；之后的追平只补最近一分钟，却照样记 catch_up completed 并置 VI | `reconciler.go:1188`、`:1528`、`:1571-1597`、`:1679-1692`、`:1409-1431`、`:709-719`、`:1293-1321`、`:616-627`；`cache.go:298-303`；`go/db/internal/kafka/placement_route.go:78`、`:184` | 门控 `db_first` 且 Arm=false；需 mapping Redis 整体丢数据，且分钟级全量追平被打断（换届、单批出错、令牌写失败）。Arm=true 不受影响 | 未登记（提案 `player-route-mapping-durability-proposal.md:302` 要求"预热完成再起 go/db"，退化后完成日志与全量一样，会误导运维） | 确定（仅结构化结果） |
| r2-rr#4 | 合走标记镜像只增、写入前不复读库：unmerge 先删库行、再按值 CAD 镜像，对账 leader 在两步之间读到旧行并 SET NX，会把刚删的 `merge:merged_into:{src}` 永久写回；之后回档 preflight 被拒，`reconcile-from-cache` 还会把过期标记写回库 | `reconciler.go:1059-1085`；`cache.go:488-551`；`tools/merge_zone/merged_into.go:251-287`；`go/data_service/internal/routetool/repair.go:30`、`:323`；`tools/scripts/k8s_zone_rollback.ps1:183-184` | 门控 `db_first` 且执行 unmerge；毫秒级窗口，命中即永久。fail-closed，不直接丢资产 | 未登记（围栏镜像删前会复读库 `reconciler.go:1968`，合走标记镜像没有） | 很可能（仅结构化结果） |
| r2-mm#1 | 神秘商人限购记录只保留当前一轮。运维调大出现间隔且新停留期盖过旧轮结束时，scene_manager 强制覆盖写新轮，已缓存旧轮的节点继续卖旧轮、新起节点采纳新轮，两轮同时在售；玩家两线往返，每次换轮整份清空记录，限购反复清零 | `cpp/libs/services/scene/player/system/mystery_merchant_rules.h:119-133`、`:143-149`、`:178-182`；`player_mystery_merchant.cpp:265-273`、`:581-585`、`:650`；`go/scene_manager/internal/logic/mystery_merchant.go:531-535`、`:542`、`:570`；`proto/common/component/player_mystery_merchant_comp.proto:14-15` | 缺省不触发（Override 缺省 0，`go/scene_manager/internal/config/config.go:455-456`）；需运维调大间隔加窗口内新起 scene 节点。付费购买，不复制资产 | 未登记（`docs/design/mystery-merchant.md:95-101`、`:165-166`；`mystery_merchant.go:291` 与 comp proto:14-15 断言不串轮） | 很可能 |

### 3.5 第二波附带观察

- **字段保护在缺省配置下 go/db 侧实际不生效**：两份生成产物都是世代 1（`go/shared/generated/persistschema/persistschema.go:9`、`cpp/generated/persist_schema/persist_schema_gen.h:12`），C1 / C1b / C2 走不到；C0 要等人工写引导关闭标记；C3 / C4 未落码，login 没有 `schema_gen` 的读者。
- **C++ 携带只在工作区**：`unknown_field_carry.h`、`player_persist_carry_comp.h`、`player_persist_marshal.h` 是未跟踪文件。只提交已跟踪文件会断构建；停在 HEAD 时第一轮 low「存盘不保留未知字段」仍成立。
- **路由对账 catch_up 收尾不查未决就置 VI**（`reconciler.go:742-744`），偏离规格 must-1（`spec_D1_batch1b2_2_3.md:94`）。
- **login 待查疑点**：`go/data_service/cmd/debugutil/bundle.go:399` 把 `account:{account}` 列为 bundle 条目，debug_import 可能不拿账号锁就整块写回账号目录，盖掉并发建出的角色。运维工具、缺省 dry-run，最高 low，建议与 r2-ds#1、r2-ds#2 一起查。
- **神秘商人字段号文档与代码不一致**：设计 §2、§9.1 写 `player_database.mystery_merchant = 21`，代码是 22（`proto/common/database/mysql_database_table.proto:184`）。文档问题。

### 3.6 第三波第一批（基线 `c63b22dca` 加 2026-10-19/20 工作区）

四路：资产杂项（assets-misc）、lifecycle 未读段（lifecycle-unread）、写入口与闸（write-entries-gates）、login 余项（login-rest）。行号是当时工作区的行号，之后主干又合入大量提交，引用前请按函数名重新定位。字段保护第 3a 批那一路两次撞额度失败，挪到第二批重跑。

**medium：**

| 编号 | 问题 | 位置 | 触发时序 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|---|
| r2-lc#1 | **交接标记的写入在旧连接上迟到，晚于新连接上的取证脚本。** 解冻后留下一份当前代际的有效 handoff 标记，下一次跨节点落点不存盘就过换手门，回档 | 写标记 `cpp/libs/services/scene/player/system/player_lifecycle.cpp` 的 `BeginTravelHandoff`（`kPublishMarkLua`，约 :5709-5732；*2026-12-07 补注：现为 `PublishAndEnterTravel` 发的 `kPublishMarkDirectLua`，前置条件改为冻结快照存盘明确提交*）；取证判 kUnchanged 后清 markEpoch、解冻、不登记撤回（约 :6055-6064、:6665）；`IsSceneChangeBusy` 只看待撤回表（约 :5014）；取证脚本只删当时已存在的标记（`player_lifecycle.h` 约 :802）；标记守卫只校验 owner、pending、两表 ACK，没有时效（`handoff_sql_barrier.h:30-80`）；存活探测 15s 无应答就摘连接，`redisAsyncFree` 正常 close，内核继续重传（`cpp/libs/engine/thread_context/redis_manager.cpp:402-423`、`:72-81`）；换手门见当前代际标记即放行（`go/scene_manager/internal/logic/enterscenelogic.go:891-898`） | ① 冻结存盘落地后，在连接 C1 上发 `kPublishMarkLua`（"E:t"）。② EVAL 到达 Redis 前网络分区，15–20s 后存活探测摘下 C1；SET 回调收到空应答，走 `kMarkWriteUnknown`，重挂 30s 看门狗；内核继续重传这条 EVAL。③ 分区恢复，重连得到 C2；看门狗到期，在 C2 上发取证脚本：标记还不存在，owner 仍是 E，判 kUnchanged，解冻，不登记撤回。④ C1 重传的 EVAL 到达，owner、pending、ACK 都还满足，SET handoff "E:t" EX 300。⑤ 300s 内玩家换图去别的节点：换手门放行并铸 E+1，Y 读到冻结时的父快照，X 的退出存盘被 CAS 拒绝，解冻后的进度全丢；或者玩家断线，LeaveScene 把这份标记当作释放证据立刻删 location，重开第一轮 §2.1 | 缺省配置可达，无开关；存活探测缺省开（`redis_manager.h:21-22`）。需要 scene 到 Redis 的网络分区持续 15–20s 以上、并在内核放弃重传前恢复，且分区开始时恰有一条标记写在途。Redis 进程卡住或主从切换不触发 | 未登记。`BeginTravelHandoff` 空应答分支的注释只考虑了标记已落地；`shared-redis-split-by-purpose.md:1698` 的同连接 FIFO 清单只在 Cluster 迁移语境下讨论；`cross-zone-scene-travel.md:546` 的 M13 只讲迟到的 A1 | 很可能 |
| r2-lc#2 | **按 owner_epoch 条件写的释放与凭证标记（A1′、改派、改派踢线前补写、会话结束凭证、A2′ 放弃补写）在旧连接上迟到，晚于同节点重载时的 A2′。** 新持有期间留下有效标记，后续时序同 r2-lc#1 | `SendConditionalMarkWrite`（`player_lifecycle.cpp` 约 :1125-1170，注释依赖同连接 FIFO、不重试）；A1′ `FinishExitAfterPersist`（约 :3332）；改派 :3852、:1633；会话结束凭证 :5502；A2′ 放弃补写 :1256、:1390；A2′ 载入前清继承标记 :2686-2689（*2026-12-07 补注：放弃补写已随 M7 退役；A2′ 自 10-23 起只读核对、继承标记由入场登记原子删，代码名 12-07 改为 FenceConfirm，见 r2-lc#3、r2-lc#6*）；`exit_release_mark.h:180-183`（只比 owner） | ① X 上退出存盘落地，在 C1 上发 A1′ "E:t1" 并销毁实体。② 分区，存活探测摘下 C1，回调计失败、不重试，内核继续重传。③ 分区恢复，玩家 30s 内短重连回同一节点，同节点不铸造，epoch 仍是 E。④ 在 C2 上发 A2′（无标记，返回 0），载入建实体。⑤ C1 的 A1′ 迟到落地，新持有期间出现当前代际标记。⑥ 之后换图或断线，同 r2-lc#1 的 ⑤ | 缺省可达：A1′ 缺省开（`player_lifecycle.cpp:969-972`，`SCENE_EXIT_RELEASE_MARK`），存活探测缺省开。比 r2-lc#1 多一个"同节点短重连"的前提 | 部分登记：`cross-zone-scene-travel.md:546`（M13）登记了身份冲突或分区下迟到的 A1，归为活性 P3，`:662` 写明收敛方案没做；同进程、身份正常、因存活探测摘连接后同节点重载的情形未登记，后果是回档而不只是活性 | 很可能 |
| r2-login#1 | **新号首次进场时 owner_epoch 已铸、首次存盘之前出任一故障，该角色此后永久无法登录，屏障恢复工具也拒收** | 登录卡点 `go/login/internal/logic/pkg/dataloader/parent_commit_barrier.go`（父键在、无 pending、owner≠0 拒绝，当时 :112，HEAD `c63b22dca` :101；父键不在时 :126 / :110）；铸 epoch 写 location `go/scene_manager/internal/logic/enterscenelogic.go:687`、`:771`，路由失败回滚 epoch 只进不退 `:801-811`、`owner_epoch.go:472`；gate 会话已断时直接丢弃 RoutePlayer `cpp/nodes/gate/handler/event/gate_event_handler.cpp:55-65`；新号注册分支不立即存盘 `player_lifecycle.cpp:4211-4219`，周期存盘 300s（`dirty_save_stats.h:13`）；恢复工具对没有 SQL 行的玩家拒绝 `go/db/internal/barrierrestore/restore.go:349` | ① 新号首次 EnterGame：owner=0、无 pending，冷读得到空行，发布父键骨架。② scene_manager 判无 location，铸 owner_epoch=1 并写 location。③ 首次存盘之前出任一故障，save_barrier 都不会被创建：(a) 推 RoutePlayer 到 Kafka 失败，回滚 location、epoch 再 +1；(b) 路由到达 gate 前客户端断线（包括 login 等 EnterScene 超过 5s 后推 kEnterSceneFailed、客户端收到即断开），gate 丢弃路由，scene 从未建实体；(c) 实体建好，但 scene 在首次周期存盘或退出存盘之前崩溃，或加载失败、进场被拒。④ 此后每次 EnterGame 都卡在预加载："历史父快照缺少提交屏障"或"历史玩家父快照与提交屏障缺失"。⑤ 屏障只能由 scene 存盘写出，进不了场就不会自愈；`save_barrier_restore` 对没有 SQL 行的玩家报"SQL 玩家行缺失" | 缺省配置可达，无开关；`NewPlayerSeed.Enabled` 开或关都触发。(a) 一次瞬时 Kafka 生产失败即可；(b) 开服高峰 EnterScene 长尾超过 5s 就会诱发；(c) 一次 scene 崩溃会影响该节点 300s 内首次进场的全部新号。fail-closed，新号本身没有进度可丢，但角色永久不可用 | 部分登记：`db-write-fencing-mysql.md:1556`"已铸造 owner 却无屏障仍明确拒绝"是有意规则，但没分析新号会经正常故障路径进入这个状态，也没给恢复办法；同一卡点与恢复工具缺口见 r2-mz#1 | 很可能 |

**low：**

| 编号 | 问题 | 位置 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|
| r2-mail#1 | `mailadmin` 不带 `-request-id` 时每次随机生成请求号。结果未知后原样重跑同一条命令会得到新键，带附件的个人邮件重复发放 | `go/mail/cmd/mailadmin/main.go:59`、`:116-128`、`:148`、`:182-184`；判重只认 (sender_kind, request_id) `go/mail/internal/data/repo.go:139-156` | 运维工具，要人为重试，且首发实际成功、应答丢失；缺省随机号放大了误用面。M2 的 Send 没有 Mode 闸，生产 admin 也能发带附件的个人邮件 | 部分登记：`main.go:2`、`mail-system.md:117`、`:133` 写了重试要用首次的 request-id，没登记"缺省随机号让原样重跑即重复发放" | 确定 |
| r2-mail#2 | rank 奖励把过期时间写死为封榜 +30 天，与 mail 个人邮件可配的 TTL 不联动。调小 `Mail.MaxPersonalMailTtlDays` 时奖励被判非法，按分钟级无上限重投，直到落进窗口；收件箱一直满到 +30 天时奖励永远投不出去，重投也没有上限 | `go/rank/internal/reward/worker.go:87`、`:95-107`；`go/rank/internal/data/rewards.go:53-57`；`go/mail/internal/data/repo.go:162-174`、`:231-236`；`go/mail/internal/data/policy.go:9`、`:29`；`go/mail/etc/mail.yaml:34` | 调小 TTL 需运维改配置（缺省 30 天恰好对齐）；收件箱满 30 天在缺省配置下可达；rank 发奖受部署门控，仓内没有 Freeze 调用方 | 已登记变种：[一致性核对](data-consistency-guarantee-map-20261020.md) §2.3 social-global#2 已登记"30 天固定过期、无终态"；新增的是"TTL 可配不联动"与"重投无上限违反 AGENTS §11.3" | 很可能 |

**写入口与闸的覆盖结论（write-entries-gates，没有发现绕过）：**

- 冻结闸不在客户端统一入口，由各业务系统入口自判 `PlayerFrozenComp`；它与 `PlayerTravelHandoffComp` 只在 `StartTravelHandoff` 一起挂、在同几处一起摘，没有只有其一的窗口。退出闸对客户端消息统一（`scene_handler.cpp:273` 只放行 ExitGame），其他入口各自判，再由退出收敛重存兜底：`HandlePlayerAsyncSaved` 比对落地内容与当前内存，不一致就重存，等 DBTask 回执期间再比对一次。
- 逐入口核对过：背包整理、装备 / 强化 / 镶嵌、宠物、属性、任务、神秘商人购买、GM 货币、回档桩、移动、技能（含相位定时器）、跨场景与跨 zone 传送；gRPC 资产通道（Decide 第 5 步判冻结 / 交接 / 退出 / epoch0 / 战斗）；Kafka 的战斗结算、收件箱通知、组队刷新；World tick 里的移动、buff、挂机、属性计算与同步（都 `entt::exclude<PlayerFrozenComp>`）；收件箱 Tick、战斗 reaper；邮件附件领取走资产通道，GM 处置走收件箱。
- `PrepareBattle` 不判退出，但只挂运行时 `InBattleComp` 和 Redis 锁、不写持久组件；`PlayerMissionSystem::OnCondition` 冻结时静默丢进度，但两个调用方都先拒冻结，当前不可达，属于将来新增调用方时的隐患。

### 3.7 第三波第二批（基线 HEAD `940ef9746` 加 2026-10-22 工作区）

六路：字段保护 C3 / C4（3b、第 4 批）、字段保护 C++ 携带（3a、3a′）、帮会与回档脚本、匹配排行与 go/db 余项、合服余项、路由读写余项。字段保护 C3 / C4 一路没有新发现。

**可达性更正（r2-match#1，medium）：staging / prod 部署强制开全球匹配。** `tools/scripts/k8s_deploy.ps1:7462-7467` 的 `Get-GlobalMatchDeploymentSettings` 在 Profile≠dev 且没给 `-MatchTiDBHost` 时直接报错，`:8440-8446` 渲染 ConfigMap 时用计算值覆盖成 `Enabled: true`；这项强制从 `e76f6f747`（2026-10-16）起就有，早于两轮审计。仓内 `go/match/etc/match_service.yaml:12` 的 `GlobalMatch.Enabled: false` 只对 dev 和本地生效。因此两轮按"`GlobalMatch.Enabled` 缺省关、开通前修"降级的条目，在上线配置下都是缺省可达：

- 第一轮 §2.5 social-match-battle#0（全球票据与 battle 实例 uuid 强绑定、节点替换后永久卡住）：当前代码仍未修（`go/match/internal/authority/store.go:908-921`、`global_match.go:360-373` 只重排 retry_at，没有到期出口）。
- r2-battle#1、r2-battle#4：已修（未编译）；按"默认可达的资产复制"口径，验证通过前应计 high。r2-battle#2（同局成员结算不对称）仍开着。
- 一致性核对 cross-service-assets#1 的全球确认模式变种。
- ~~要负责人二选一~~ **负责人 2026-10-23 拍板：首发就开全球匹配。** r2-battle#1/#4 的 Gemini 验证列为上线门禁；social-match-battle#0 与 r2-battle#2 改为上线阻塞。没选的另一条路是改 `k8s_deploy.ps1` 允许 staging / prod 关闭全球匹配，并把 Redis 兼容路径纳入上线审计。同日负责人确认：项目未上线，玩家数据可以完全清空，修复不需要考虑存量数据迁移。

**路由默认模式也变了（route-reconcile-rest 的更正）：** 全球配置强制 `db_first` + `ArmReadyMarker` + `ReadRequiresReady` + 对账开启（`go/data_service/internal/config/global_authority.go:27-29`、`data_service.yaml:212-240`），go/db 强制 `Placement.Required` 与 `RequireRouteReady`（`go/db/internal/config/config.go:732-737`），`k8s_deploy.ps1:741-745` 拒绝其他形态。所以 r2-rr#1、r2-rr#4 由"门控"变为缺省可达；r2-rr#2、r2-rr#3 与 §3.5「catch_up 置 VI」在全球服务里已不可达；第一轮 data-service#3 的前提（映射只在 Redis）已被 db_first 取代。r2-rr#1 的受害面：W1 发布失败时 login 拒绝建角、该 id 作废，孤儿行由 leader 下一次增量补发；剩下的只有工具写入（merge_zone、relocate、pin、backfill）后发布失败又没重跑的行，读方对这类行是 fail-closed（go/db 判 missing_required 进死信），不会写错库。

**medium：**

| 编号 | 问题 | 位置 | 触发时序 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|---|
| r2-guild#1 | **帮会历练开局成功（formation=4）后战斗不出结果，`guild_trial_launch` 与参与者 ACTIVE 占用永不解除。** 这批角色永久不能再参加历练、不能上架交易、删除或导入角色，全球匹配下还进不了任何匹配 | `go/guild/internal/logic/trial_launch.go:93`、`:100`（recoverOne 只认 BattleId==0 的取消或 formation=5）；`go/guild/internal/data/trial_launch_repo.go:195`、`:270`（解散时释放是空函数）、`:305`；`activity_repo.go:1756`（ExpireTrialBattle 只改对局行，不碰 launch）；`trial_match_guard.go:53`；`go/data_service/internal/store/account_role_asset_guard.go:159`；`go/match/internal/authority/entry_guard.go:208`、`store.go:812`（checkWork 要求 state<4，4 到 5 无迁移）；battle 停机作废 `cpp/nodes/battle/main.cpp:363`→`battle_room_manager.cpp:1884`，活动结果单发失败 `:2614` | ① 帮会确认开战，launch 进 state2，match 编队 Finish(true) 到 formation=4。② 战斗中 battle 节点收到 SIGTERM（Agones 删 Pod、驱逐、缩容）走 AbortAllRooms，注释写明"不结算、战斗作废"；或进程崩溃，或活动结果落库 / 单发失败。③ guild 等不到结果：巡检 3600s 后只把对局行改 EXPIRED；recoverOne 每 10s 发一次签名取消，match 回 formation=4，永远到不了 5。终结 launch 的路径只有结算、标毒、帮会已解散（都要结果事件）和 FinishCancelledTrialLaunch（要零 battle 墓碑或 formation=5），全部走不到。④ 名单里每个人被三处占用守卫永久拒绝；没有自动解除，仓内也没有人工释放工具 | 门控：资产通道开（默认历练行带物品奖励，通道关时建房即拒，`activity_trial.go:505`）。`guild.yaml:154` 本地与 K8s dev 档默认开，staging / prod 由 `k8s_deploy.ps1:8236` 改为 false，上线前按 08 §8.3 打开。打开后一局历练碰上 battle 停机或崩溃即触发，不需要误用 | 未登记。`docs/design/guild-phase2/06-activities.md:968` 的 R1（战斗中崩溃→巡检判 EXPIRED）写于 launch 占用引入之前，现已不成立；`account-role-authority.md:101`、`cross-zone-matchmaking.md:604` 都没分析 formation=4 之后永不出结果 | 很可能 |
| r2-match#1 | **staging / prod 强制开全球匹配，已登记的"全球匹配门控"条目在上线配置下缺省可达**（见本节开头） | `tools/scripts/k8s_deploy.ps1:7462-7467`、`:8440-8446`；`go/match/etc/match_service.yaml:9`、`:12`、`:138` | 按 K8s 流程部署 staging / prod 即生效 | 上线配置缺省可达 | 未登记为"上线配置强制开启"；两轮文档与一致性核对都写"缺省关" | 确定 |
| r2-rr#5 | **mapping Redis 一次重启或切主，go/db 就绪闸让全服存盘长时间停摆。** 重新挂标记要等全键空间 SCAN 走完；补投器不看就绪闸，同时放大 Kafka 积压，超过保留缓冲后，停摆早期下线玩家的最后存盘被 Kafka 裁掉，补投又已 exhausted，返场永久拒登 | `go/data_service/internal/routereconcile/reconciler.go:330-331`、`:702`、`:1873-1878`（挂标记要求一整轮在任务开始后才开始的 SCAN 扫完）、`:2060-2066`；`cache.go:50`、`:583`（每拍 2 页 × COUNT 1000）；`data_service.yaml:243`（拍间隔 1s）；`k8s_deploy.ps1:9055-9058`（K8s 上 mapping Redis 就是共享 Redis 单实例）、`:741-745`；`global_authority.go:27-29`；`go/db/internal/config/config.go:735-737`；`go/db/internal/kafka/route_ready_gate.go:9-11`、`:407-418`；`go/db/internal/saveoutbox/replay.go:165-185`（补投 Tick 不看就绪闸）、`:37-41`、`:74-77`；`scripts.go:78-100`；`parent_commit_barrier.go:49`；`deploy/k8s/db-task-retry-alerts.yaml:430-433`（retention.bytes 按"设计写入速率 × 2h"）；`deploy/k8s/data-service-route-alerts.yaml:242-258` | ① 共享 Redis 的 Pod 重启、升级、驱逐或切主。② 读方判身份不符，leader 撤就绪标记、排修补；全部 zone 的 go/db 同时关闸，不从 Kafka 取消息。③ 修补完后 tryArm 还要等一整轮新 SCAN 扫完全部键，停摆约"修补耗时 + 1~2 × 键数 / 2000 秒"。④ 停摆期间在线玩家照常存盘进 Kafka；补投器对每个未 ACK 的意图按退避重发两条整行任务，Kafka 写入放大约 6 倍，broker 确认后照常计次，约 21 分钟进 exhausted。⑤ 按放大后的速率，设计负载下约 20 分钟开始裁最旧的段。⑥ 停摆早期下线的玩家，最终版本和补投副本都在被裁段里；闸重开后读不到，意图已 exhausted，返场永远报 `parent SQL barrier not committed`，只能人工重置计次或按 SQL 版本做屏障恢复（回档） | 缺省配置可达，全球门禁三处禁止关闸，设计里"先关读方开关"的回退路径已被禁止。停摆期间所有返场玩家被拒登是必然的；⑤⑥ 是否丢版本取决于键数与负载，按每秒约 2000 键估，约 120 万键以上的共享 Redis 在设计负载下可达。数据仍在 outbox，默认结局是 fail-closed 拒登，不是静默回档 | 未登记。提案 `player-route-mapping-durability-proposal.md:302` 估 RTO 为"全量预热时长"并写"不丢盘"，没计入挂标记前要扫完全键空间；告警 GoDbRouteGateClosed 写"积压不丢"，与保留期说明矛盾；r2-db#1 的修复只考虑了发布失败 | 很可能（门槛为估算） |

**low：**

| 编号 | 问题 | 位置 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|
| r2-ps#6 | 欠款自动扣还（`AddCurrency`）对带未知字段的欠款不设守卫：旧版本按 owed−paid 扣、扣满即整条删除，新版本欠款字段（设计示例里的 interest）随之消失 | `cpp/libs/modules/currency/system/currency_system.cpp:170-197`；`player_currency_comp.h:24`、`:51`；`mixed-version-persist-field-protection.md:124`、`:244` | 仅混版窗口；欠款唯一来源是收件箱执行器，收件箱消费缺省关 | 未登记；§4.4 只守合并 | 很可能 |
| r2-ps#7 | 神秘商人换轮是逐字段清空（`clear_purchases` + `set_round_id`），没有 `Clear()`，新版本加的按轮作废字段会跨轮存活 | `mystery_merchant_rules.h:143-149`；`player_mystery_merchant.cpp:650`；对照 `asset_op_ledger.cpp:317-325` | 仅混版窗口，且要新版本给该组件加按轮作废的字段 | 未登记；设计 §4.2 L7 要求逻辑重置一律 `Clear()`，§4.4 只改了资产通道纪元重置 | 确定 |
| r2-ps#8 | `SanitizeSkillList` 加载时把职业技能等级压回当前表的 max_rank、把通用技能等级清零、删 rank 0 的职业技能，并落盘。金丝雀或回滚后已付费的修习等级永久丢失。运行期 `EffectiveRank` 本来就按 max_rank 夹住，存储层压回不是正确性需要 | `player_skill.cpp:375-403`、`:414-420`；`class_skill_rules.h:80-83` | 仅混版或回滚窗口，条件是新版本提高 max_rank（纯配置） | 已登记变种：第一轮 §4 第 1 条只修了"查不到表的技能"（`94dd15382`）；设计 §12 未核对行不含技能等级，`release-checklist.md` 没有持久值域门禁 | 确定 |
| r2-ps#9 | 3a′ 只修了 r2-ps#2 的变种 A：退役字段的残留字节仍被当作版本错位，字段退役后该玩家的 GM 处置域永久停在 `kVersionSkew`；物品侧同源，退役残留让相关物品永不合堆 | `currency_system.cpp:398-410`；`gm_sanction_inbox_executor.cpp:136-140`；`player_inbox_system.cpp:907-920`；`persistschema/render.go:11-33`（不产出退役字段号）；设计 `:133` | 收件箱消费缺省关，且要将来真的退役欠款字段；不是混版专属 | 已登记：r2-ps#2 变种 B，修复方向已要求区分退役残留，3a′ 没实现 | 很可能 |
| r2-ps#10 | 台账发号识别不了主干上的并发分配：两个改动各自拿到同一个 N+1，先发布一个后再合入另一个，同为世代 N+1 的两个二进制认识的字段集合不同 | `persistschema/apply.go:43-46`、`:91-93`；`ledger.go:62-68`、`:115-117`；`release-checklist.md:119` | 仅混版窗口，且在台账切 active 之后 | 已登记变种：与 r2-ps#1 同根，字段集合指纹门禁仍是待办；"主干并发发号"这一来源未登记 | 很可能 |
| r2-dcc#1 | `data_consistency_check` 的两条帮会检查会假通过：榜单孤儿检查扫的是映射 Redis（缺省 DB 0），公会榜实际在 guild Redis DB 2；guild 表读不到时按 info「not present」报，与"没有公会"无法区分 | `tools/data_consistency_check/main.go:119-121`、`:187`、`:338-342`、`:356-358`、`:387`；`go/guild/etc/guild.yaml:32-35` | 缺省参数即触发；只影响检测，不改数据 | 未登记；文件头称"读失败绝不折算成通过"，与 info 分支矛盾 | 确定 |

**附带观察（混版或回滚窗口，未单列）：** `Bag::InsertItemForRestore` 三条退路都放不下时会丢物品（`bag_system.cpp:1492-1499`），配置把占格改小再回滚时可能命中，属于设计 §12"未核对"行的一个具体删数据点；`ConvergeOverAllocation` 在新版本新增加点来源时会整池返还（R5）；设计 §8.3 与 §13 第 7 条要求发布单写明"没有扩展持久值域"，`release-checklist.md` 没有对应检查项。字段保护 C3 / C4 在缺省配置下（warn 模式、台账 bootstrap、世代 1）不改变存盘与登录语义，写方令牌在同节点重载、跨节点交接、复用实体、首存在途、首存被顶替、回包丢失六类情形下都判对；`schema_regressed` 字段与 restore 的 HDEL 在审计时仍是工作区半成品，冻结后增量审计要重新核对。

### 3.8 第四波：第一轮 §4 的 22 条 low 复核

按当前 HEAD（2026-10-22）逐条核对，两名 Sonnet 复核员。结论：**已修复 2 条、推翻 1 条、部分成立 3 条、仍成立 16 条**，全部维持 low；另补 2 条 low。

| 第一轮 §4 编号 | 条目 | 复核结论 | 要点 |
|---|---|---|---|
| 1 | `SanitizeSkillList` 按当前技能表永久删除技能 | 部分成立 | "查不到表的技能被删除"已由 `94dd15382` 修掉（保留、不生效）；按表压回 rank、清零、删 rank 0 仍在，另列为 r2-ps#8 |
| 2 | 父快照提交前不检查行大小，DBTask 被永久拒绝后锁死登录 | 成立 | C++ 提交前没有大小闸；go/db BlobGuard 判确定性拒绝并打终态。组件体量有界，几乎不可达 |
| 3 | 严格屏障取消 owner 缺键补种，Redis 丢数据后在线玩家被判废黜 | 部分成立 | 不再误销毁：缺键返回 error_reply，走封顶退避无限重试、实体被钉住（fail-closed）。`scene-owner-reentry-barrier.md` §6.2 与 `db-write-fencing-mysql.md:1058` 仍写补种，与代码相反；缺专用告警（另补 r2-low#1） |
| 4 | 存盘不保留未知字段 | 已修复 | 3a 已随 `c35e1133d` 入库；3a 有 Codex 通过记录（`PersistRoundTripTest.*` 等），3b、第 4 批没有 |
| 5 | `AddCurrency` 没有 uint64 溢出检查 | 成立 | 入参 int64，要回绕需余额接近 1.8e19，缺省玩法不可达 |
| 6 | `AttachDebt` 合并时让已过期的旧欠款复活 | 成立 | 另有冻结旧欠款被继承、审计字段被覆盖两个变种；收件箱消费缺省关 |
| 7 | 交易流水早于落盘发出 | 成立 | 今天没有消费者把流水当账本回放（BatchRecall 未实现），只造成对账噪音；接线前要补约束 |
| 8 | 账号 blob 有两个写者不走建角锁 | 推翻 | 账号角色目录已迁成全局 SQL 权威，login 只经 AccountDirectory 读写，前提已不存在 |
| 9 | 会话栅栏的 player 绑定随 TTL 过期，同一连接可绑第二个角色 | 成立 | TTL 6 分钟、没有续期；gate 也不挡 |
| 10 | 收件箱 Ack 以 Redis 落盘为依据 | 成立 | 已登记（`player-inbox-service.md:1125-1129`），并入一致性核对的 Redis 回退一族 |
| 11 | 已打完的战斗被全球匹配恢复误判为未建成，票据回队 | 成立 | QueryBattleCreation 没有 FINISHED 状态；按 r2-match#1，上线配置下缺省可达 |
| 12 | 评级来源停写后结果消费卡死 | 成立 | 停写后整个 match-results 消费者被堵；StopRankSource 目前无调用方。2026-11-06 已落码（未编译）：停写之后的新局评分照记、不进榜、计数，不再报错，见 `global-match-hierarchical-pools.md` §8 R5 |
| 13 | 合服 P3 只取一次积压快照 | 成立 | 另补 r2-low#2（P3 覆盖校验用 describe 时刻的 LAG） |
| 14 | `-skip-player-rows` 不校验落点 | 成立 | 三重人为声明，最高 low |
| 15 | 撤销时榜单 ZADD 导致分数回退 | 部分成立 | 按 runbook 撤销范围（dst 未开服）不可达；GM 改分或违规开服后撤销可达 |
| 16 | merge_zone 不识别 db_first | 已修复 | `-route-source` 必须显式选，并核对库与 Redis 成对；无 Codex 全包测试记录 |
| 17 | `kafka_offset_reset` 不检查回档切点 | 成立 | 已登记为运维禁令，回档 `-Apply` 当前不可执行 |
| 18 | 区服 PUT 整行覆盖，漏传字段会改成 OPEN | 成立 | 有意保留的整行语义，陷阱仍在 |
| 19 | 商城第二笔不同支付回执被拒且不生成退款 | 成立 | 缺省无支付渠道，接真实渠道前修 |
| 20 | FenceClock 在生产上退化为单调钟 | 成立 | 两个带单调读数的 Time 做差只用单调读数；单测用 `time.Date` 掩盖了 |
| 21 | reclaim 在 slots 键过期时绕过隔离期 | 成立 | 需失联超 4h、继任者恰好断开，概率极小 |
| 22 | login 毫秒水位前推量 2000ms 不满足契约 | 成立 | 缺省号段开启、不回退 snowflake，只在关号段时可达 |

**复核中补的 low：**

| 编号 | 问题 | 位置 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|
| r2-low#1 | 核心 Redis 丢 owner 键后，在线玩家存盘永久报错重试、实体被钉住，进度只在内存，节点排空时丢失；`missing owner` 错误回复和其他 Lua 错误混在同一行 ERROR，没有专用指标与告警；两份设计文档仍写"自动补种" | `cpp/libs/engine/infra/storage/redis_client/redis_client.h:131-139`、`:984-1025`、`:1073-1096`；`player_lifecycle.cpp:2096-2125`；`db-write-fencing-mysql.md:1058`、`:1549`；`scene-owner-reentry-barrier.md:108-131` | 需核心 Redis 数据丢失，属一致性核对 §2.2 的 Redis 回退一族 | 部分登记：行为是设计意图（`:1549`），后果与缺告警未登记 | 很可能 |
| r2-low#2 | 合服 P3 覆盖校验用 describe 时刻的 LAG，不比较 CURRENT-OFFSET 与新取的 latest；三次读之间有写入时会放行 | `tools/merge_zone/preflight.go:92-116`、`:307-321` | 要 P3 期间仍有生产者往 src 的 db_task 写，zone-down 前提下没有 | 未登记 | 很可能 |

### 3.9 第四波：换视角查找第 1 轮（2026-10-30，基线 HEAD `720179638` 加工作区）

三路：按资产追踪；按入口（客户端 handler、Kafka 消费者、周期任务）；按故障（两步之间崩溃、超时后实际成功、分区与租约、时钟、事务冲突重跑）。三路都避开了将被"映射直读 TiDB""玩家数据移出 Redis"重写的机制。去重依据是四份审计文档：第一轮、本文、一致性核对、全球经济评审；草稿目录里的已知清单文件跨天被清掉了，没用上。

结果：没有 high；新 medium 2 条，其中 r2-v1#1 由三路中的两路独立报出；low 3 条。按"连续两轮无新发现才停"，还要跑第 2 轮。

**medium：**

| 编号 | 问题 | 位置 | 触发时序 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|---|
| r2-kc#1 | **match / guild 的结果消费者遇到一次再均衡或暂时失败，就永久停止消费。** 由 `886dd2cee` 的维护排空框架 `BoundConsumerGroup` 引入 | `go/shared/kafkautil/group_lag.go` 的 `consumePartition`（约 :1133 起，出错后 :1200 `c.fail` 加 `StopFetching`，此后 :920 永久不取）；`Run` 只能跑一次，退出时 `group.Close`（约 :978）离组，再触发一次再均衡；`go/guild/internal/kafka/trial_result_consumer.go` :191-201、:418-440、:255-259；`go/match/internal/kafka/result_consumer.go` :113-132、:215-232；relay 恒非 nil（`go/shared/serverbase/interceptor.go:346`）；接线 `go/guild/guild.go:625`、`go/match/match_service.go:129-131`。`go/data_service/internal/kafka/consumer.go` 也用它，修复时一并核对 | ① 任一副本重启、扩缩容或滚动发布，引起消费组再均衡（kafka-go eager 协议，全组代次结束）。② 恰有消息在 handler 或提交中，返回"代次已失效"，该副本永久停止取消息。③ 它离组再触发再均衡，可连锁停掉其余副本。④ TiDB 抖动超过约 3s（match）或 5 分钟（guild）同样停。后果：帮会历练结算停摆，v1 局不写 `battle:activity_result`，巡检器无从兜底，参与者的 `guild_trial_launch_role` 不释放，进不了任何匹配；全球评分停更，排行与封榜奖励跟着停。位点没提交、重启后幂等重放，不丢；但 topic 只保留 7 天 | 缺省配置可达：staging / prod 强制全球匹配，match 走 RequireSQLCommit 的 Bound 路径；guild 消费者无条件启动。告警只有 guild 的 `GuildTrialResultOverdue`（30 分钟）能间接发现，match 评分没有 | 未登记；`group_lag_test` 没有"暂时失败""在途时再均衡"用例 | 很可能 |
| r2-v1#1 | **v1 全球局 scene reaper 到截止就解冻，早于收件箱结算应用。** 结算到达时消耗按当时持有量夹紧、HP/MP 按终值覆盖 | `cpp/libs/services/scene/battle/system/player_battle.cpp` reaper 判据 `effectiveDeadlineMs < nowMs` 无宽限、不分 v1（10-30 约 :2875 / :2954，拍间隔 30s）→ `ReleaseExpiredFightingFreeze` → `ClearBattleFreeze`；`HasCompleteBattleEffectInputs` 无 InBattleComp 时放行；消耗夹紧（约 :2208，`battle_inbox_consumption_shortfall`）；资产通道战斗闸只看 InBattleComp（`asset_op_system.cpp` 约 :1029-1037）；match 允许截止后 60s 内 COMPLETE（`go/match/internal/authority/completion.go:30-40`） | ① v1 局打满时限，强制平局必然晚于截止。② reaper 下一拍摘冻结与锁。③ 收件箱结算还在路上，资产通道的战斗闸已失效，玩家可经交易托管或帮会捐献把本局喝掉的药移走。④ 结算到达后按持有量扣消耗，照记 APPLIED。药白喝、可逐局刷；没有扣物品入口时只是解冻后的 HP/MP、宠物状态被终值改回 | 缺省只剩状态覆盖（low）；打开交易或帮会资产通道后是有界资产复制（medium） | 已登记变种：cross-service-assets#1 只写了旧路径丢奖；`cross-zone-matchmaking.md` :529、:731、:798-800 只给 match 加了宽限 | 很可能 |

**low：**

| 编号 | 问题 | 位置 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|
| r2-v1#2 | v1 收件箱路径遇货币或物品获取封禁就整笔延后，cpp-economy#1 的"只跳过被封币种"修复在生产上走不到（生产全是 v1 局）；解封后被封部分照发，与本地路径、资产通道的口径相反；延后期间票停在 state 3，玩家进不了全球匹配、角色也上不了架 | `player_battle.cpp` 的 `CanCreditWholeBattleCurrency`、`HasCompleteBattleEffectInputs`、`ApplyInboxSettlement`（kDefer）；本地路径 `kAssetBlocked && !fromInbox`；用例 `InboxGoldBlockDefersWholeSettlementAndRetryAppliesAllEffects` | 门控：单人封禁在生产只来自收件箱 GM 域，`player_inbox.yaml` 的 `EnqueueTypes` 现只有 BATTLE_SETTLEMENT；打开 GM 封禁类后为 medium | 部分登记：`docs/ops/player-inbox-runbook.md:471`（工作区草稿，"待负责人定"） | 确定 |
| r2-inbox#1 | 收件箱消费开关与 Battle 域耦合：照手册关入箱或关消费，所有全球局个人结算停在 PENDING，玩家票卡在 state 3；手册 §11 第 3 步的 VoidItem 对 Battle 域一律被拒，流程走不通 | `bin/etc/game_config.yaml:34-36`；`go/player_inbox/etc/player_inbox.yaml:122`；`tools/scripts/k8s_deploy.ps1:5417-5418`；`player_inbox_system.cpp` 的 `OnPlayerLanded`、`CheckApplyGate`；runbook :70、:73、:662-668 | 只在运维照手册操作时触发；仓库默认配置会被部署门禁拦 | 未登记 | 确定 |
| r2-equip#1 | `EnhanceEquip` 没有幂等键（`UpgradeSkill` 有 `expected_rank`）：gate→scene 超时回 1003（结局未知）后客户端重发，会再扣一次金币与材料、再掷一次，失败掉级时连掉两级 | `cpp/nodes/scene/handler/rpc/player/` 的装备强化 handler 与 `player_equip.cpp`；`docs/design/client-request-ordering.md:320` | 需玩家重发；只损玩家自己的资产 | 未登记 | 很可能 |

**附带观察：** 活跃度账本（`player_activity.cpp`）的领取记录永不清理，满 4096 条后该功能对这名玩家永久回 `kServiceUnavailable`，按日周期约 800 天；仓内 `game_config.yaml` 的 `consumer_enabled=false` 与 `player_inbox.yaml` 的 `EnqueueTypes` 组合，本地按这份配置起服时全球结算不会被应用（K8s 部署门禁会拒绝这种组合）。

### 3.10 第四波：换视角查找第 2 轮（2026-11-10，基线 HEAD `e0790ad40` 加工作区）

三路，即脚本 `D_ROUNDS[1]`：按资产追踪物品、装备、宠物；按故障查 Kafka 重投、乱序、再均衡、位点回退和两步之间崩溃；按入口查 Go 服务的 gRPC / HTTP 与 admin / GM 接口。查找重点是 10-31 之后的新路径：player_store 认领与写权行、`player:{id}:handoff_fence`、别名合服、player_inbox、BoundConsumerGroup、发号器、GM 回收与资产人工终结。

- 去重清单 97 条，取自本文 §3 各表、§5.0 末尾和一致性保证图 §2、§6.2，存在交接目录 `dsweep-round2-args.json`；三路原始返回存在同目录 `dsweep-round2-results/`。
- 起跑时工作区约 70 个文件有未提交改动，结束时约 300 个（其他会话并行在改）。代理按工作区读，读到在途改动都注明了。
- 脚本 `PRE` 的 HEAD、在途文件说明与本轮三个视角已按 11-09 的机制改写。

结果：没有 high，没有 medium；新 low 2 条，其中 r2-doc#1 只是注释与日志漂移。r2-trade#1 是行为问题，按"连续两轮无新发现才停"还要跑第 3 轮（交接 §4.2 的缺省上限是 3 轮）。

**low：**

| 编号 | 问题 | 位置 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|
| r2-trade#1 | 单玩家物品或货币获取封禁，让交易托管的交付腿和退回腿都记 REJECTED，合同整单转人工，人工退款又被已到账的腿挡住。买家被封某物品时，货款已到卖家，物品停在 trade 库。卖家被封自己托管的物品时，过期或撤单的退回腿也被当成「新增获得」拒掉，物品一直停在托管里。货币封禁同理 | 封禁判据对所有转入一律生效：`cpp/libs/services/scene/player/system/asset_op_system.cpp` 的 `ApplyCredit`（(a) 货币、(a′) 物品与完整实例，约 :1031-1062）；退回腿：`go/trade/internal/commerce/engine.go` 约 :616-628、:733-752；有腿没到账就转人工：约 :754-758；人工退款遇已到账的腿拒绝：`manual.go` 约 :352-364；设计说法：`docs/design/jubaozhai-market.md:142`（「GM 封禁 → 终局拒绝 → 退款 + 告警」） | 门控：单玩家封禁只经收件箱 GM 域下达。`go/player_inbox/etc/player_inbox.yaml:130` 缺省只开 BATTLE_SETTLEMENT，GM 封禁四类在 :122-126 的注释里，按上线顺序以后一次性填入；部署按 git 里这份 yaml 渲染。打开之后，被封玩家只要参与相关交易就触发，不需要故障。不丢、不复制，资产冻在托管里等人工 | 部分登记：`player-inbox-service.md:317` 只写了交付腿 REJECTED，没写整单转人工、钱货分离、退回腿也被拒；`jubaozhai-market.md:142` 与引擎行为不符 | 很可能。主会话抽查：判据、转人工、退款拒绝与 yaml 缺省都属实 |
| r2-doc#1 | 结果主题、资产流水与 guild 发号的注释和日志还按旧机制写。两个结果消费者的文件头说 battle 直发 `match-results`，实际唯一的生产者是 match 终局发件箱，只发 COMPLETE，ABORT 不进 topic。`recall_plan.go` 文件头与 `exploit_loss_prevention_zh.md:117` 仍说 scene 在提交前发流水，11-05 起提交闸门放行之后才发（同文 :157 已改）。guild `IdSegment.Enabled=false` 时日志写 snowflake-only，实际建帮全部失败 | `go/guild/internal/kafka/trial_result_consumer.go:5`、`:77`；`go/match/internal/kafka/result_consumer.go:27`、`:182`；`go/data_service/internal/logic/recall_plan.go:24`；`docs/design/exploit_loss_prevention_zh.md:117`；`go/guild/internal/svc/guild_id_minter.go:37` | 只影响阅读与排障，不改任何数据结局 | 未登记 | 确定 |

**排除与覆盖要点**（各路原文在 `dsweep-round2-results/*.json`，共排除约 70 项）：

- **物品**：查了号段客户端的迟到响应、发号器三份记录、MixGuid 与 MixID 双射、临时格取回、`ConsumeInventoryAndGrant`、资产通道收据与废黜后重放、player_store 整笔快照、GM 回收物品的口径，以及别名合服下的 guid 归属。没有找到重号、一物两处或数量不守恒。
- **Kafka 与崩溃**：逐个 topic 列了生产者、消费者、key 和幂等闸门（match-results、gate-cmd、scene-cmd、transaction_log、player_snapshot 等）。下面这些情形都被同事务收据、行锁或写权判定挡住：match 发件箱重投；位点回退后重放 7 天；BoundConsumerGroup 再均衡时有消息在途；流水消费者拿旧代次提交；player_store 回包丢失、旧请求晚到；判死释放与无资格撤销中途崩溃；发号器只写成一部分；收件箱已应用未确认；GM 回收冻结中途崩溃。AGENTS §7 第 2、3 条（`target_instance_id`、key 是业务实体 id）都满足。
- **Go 入口**：按「方法 → 调用方 → 写什么 → 幂等键 → 超时后实际已成功时的结果」核了 data_service、go/db、player_inbox、login、mail、rank、trade、guild、match 的全部入口，以及本仓 Java 网关的 admin 接口。不鉴权的写入口有 RegisterPlayerZone、ReservePlayerName、AllocateIdSegment，三个都不覆盖已有数据，恶意调用最多让建角失败。go/db 签名有 ±5 分钟的重放窗口，重放会被序号与代次判定挡住。
- **文档说法不准，不算数据问题**：
  - `horizontal-scale-logical-db.md:83` 写写者池「启动阶段」事务外纯读遇冻结放行，实际一直持续到本 boot 第一个写事务过闸门。数据侧推翻了：放弃与人工终结都要安静间隔和见证 CAS，读到旧数据只会更保守。
  - `player_bag_handler.cpp:273` 注释说临时格取回在战斗中拒绝，实际放行。
  - `QueryTransactionLog`、`ListPlayerSnapshots` 不要求运维口令。它们只读，属于隐私面。
- **新路径里本轮没读到的**（第 3 轮按视角补了一部分）：trade 的 `rmb.go` / `auction.go`；player_inbox 的 `store_consume.go` / `reconcile.go` / `shardowner`；C++ 交接段与 `handoff_sql_barrier.h`；别名合服的 `route_store.go` / `directory_shards.go`；发号器的 `etcd_store.go` 与 C++ `guid_segment_client.cpp`；assetop 的 `manual_evidence.go` / `abandon.go`。
- **只读核对**：三路转录里没有 Edit / Write 调用，`git show` 没有重定向，%TEMP% 里没有仓库文件副本。

### 3.11 第四波：换视角查找第 3 轮（2026-11-10，基线同 §3.10）

三路，即脚本 `D_ROUNDS[2]`：按资产追踪帮会资金与帮贡、邮件附件、任务 / 成就 / 活跃度奖励；按故障查时钟回拨与跳变、滚动升级混版；按入口查周期任务与多副本分工（Kafka 消费者第 2 轮已逐个过）。交接 §4.2 规定换视角查找缺省最多 3 轮，这是最后一轮。

- 去重清单 100 条：第 2 轮的 97 条，加 r2-trade#1、r2-doc#1 与三条文档类观察。存在交接目录 `dsweep-round3-args.json`；三路原始返回在 `dsweep-round3-results/`。
- 为省额度，本轮提示不再要求通读四份审计文档，改为读去重清单和 §5.0，报之前按关键词 grep。
- 审计期间工作区约 300 个文件有其他会话的在途改动（match 终局作废、assetop 重投分片、guild / mail、发布轨道等），代理按工作区读、注明未提交；半成品不作为缺陷报。

结果：没有 high；新 medium 1 条（r2-ps#11，仅混版窗口，已对抗复核），新 low 1 条（r2-doc#2，文档）。本轮仍有新发现，**因轮数上限停止**，换视角查找没有达到「连续两轮无新发现」。是否续跑由负责人定：若要续，r2-ps#11 修完后按 `D_ROUNDS[3]` 跑一轮（跨区与号段、网络分区与租约、运维 CLI）。

**medium（仅混版窗口）：**

| 编号 | 问题 | 位置 | 触发时序 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|---|
| r2-ps#11 | **scene 比 go/db 新时，认领不核对 go/db 认识的世代，照常抬代次；带新行种的存盘被旧 go/db 判成 INVALID，走不到 SCHEMA_TOO_NEW，玩家下线时不存盘就销毁，认领以来的进度（含资产）全丢** | 认领判定只比库里世代与 scene 世代、不比 go/db 的 `knownGen`：`go/db/internal/playerstore/decide.go` 的 `decideClaim`，调用处 `store.go` 的 LoadAndClaim；未知行种在判世代之前就回 INVALID：`store.go` 的 `validateSave`（按本二进制编译进来的 `PlayerStoreKind_name` 判），`decideSave` 的 TOO_NEW 走不到；C++ 只有 NO_OWNER、TOO_NEW、UNSPECIFIED 重试，其余按确定性拒绝并把发过的行种并入 uncertain：`player_store_client.cpp` 处理存盘回包的 switch；退出中被拒直接 `DestroyDeposedPlayer`：`player_lifecycle.cpp` 的 `HandlePlayerSaveRefused` → `DisposeRefusedSave`；默认发布先发 scene 后发 go/db：`tools/scripts/k8s_deploy.ps1` zone-up 主流程先 apply scene 清单（约 :14870-14880），再 `Apply-GoSvcManifests`（约 :14916），Agones 模式下不等 Fleet 就绪（约 :9954-9963）；Go 服务 tag 缺省跟随 NodeImage（约 :853-859）；设计反而写「不丢数据」：`mixed-version-persist-field-protection.md` §8.2、§8.3 go/db 行 | ① 版本 R2 新增持久字段并放进新行种 K（`player-save-direct-commit.md` §1.1「新加一行取下一个空闲号」），世代 N → N+1。② 按默认 `zone-up` 发布，zone z 的新 scene 先起来，服务它的 go/db 还是 R1。③ 玩家 P 登录到 R2 scene，认领落到 R1 go/db，判 CLAIMED，写权行抬到这个实例。④ 新 scene 拼装存盘时对每个持久组件都设存在位（`player_database_loader.cpp` 的 `mutable_xxx()->CopyFrom`），K 行投影出的字节非空；库里没有 K 行，认领播种的已确认内容是空串。所以每名玩家的第一笔存盘就带 K，被 `validateSave` 判 INVALID，K 并入 uncertain，之后每一笔都是 INVALID。go/db 新旧副本混跑时，回 TOO_NEW 的在途那笔在新副本上提交，下一笔带 K 落到旧副本，同样 INVALID。⑤ 玩家在 go/db 换完之前下线：退出存盘 INVALID，不存盘就销毁，认领以来的进度（含本地掉落、货币、消耗）全丢。窗口内新 scene 上几乎所有玩家都受影响。不出故障时，每人损失不超过窗口时长；db 迁移 Job 失败或滚动停住时，损失没有上限 | 仅混版窗口，没有开关。默认发布流程即可触发，任何一次带新行种的版本都会出现：<br>- 按 `release-checklist.md` 第⑦步用同一个 tag 跑 `zone-up`，scene 先于 go/db 换版本。<br>- staging / prod 的 `zone-up` 在 scene 已经 apply 之后，还要等 db 迁移 Job 完成才 apply db 工作负载（`k8s_deploy.ps1` 约 :12381-12402），db 再一次换一个副本、每个等 minReadySeconds 20。所以窗口必然出现。<br>- 迁移 Job 失败时，脚本在 scene 已发布之后才 throw（约 :12600），zone 会一直停在新 scene 加旧 go/db。<br>- go/db 注册进 etcd 的节点信息不带世代（`proto/common/base/common.proto` 的 NodeInfo），scene 在就绪节点里随机挑（`player_store_client.cpp` 的 `PickReadyPlayerStoreNode`）。<br>- 发布清单没有「先只升 go/db」的步骤；`release_preflight.ps1` 只查台账封存，不查线上 go/db 世代（§8.2「可选项（第 4 批）」未做）；文档里的发布顺序只是人工前提。<br>按 r2-ps#1 的先例，滚动发布里默认可达的丢资产本应 high，只在混版窗口出现，降一级定 medium；走的是缺省参数和官方发布清单，不属于「运维工具人为误用」，不按 low 封顶。项目未上线，首次上线整批起步不触发；上线后第一次带新行种的发布前必修 | 未登记。`player-save-direct-commit.md` §9 第 8 条只接受了「旧 scene 读新世代行被拒」这一可用性问题。§8.2「顺序如果被违反，C1 / C2 只会延后或失败，不会丢数据」、§8.3「go/db 回滚更低不丢数据」与 `deploy/k8s/README.md:2712` 同类说法，是旧 Redis 路径（有父快照兜底）的结论，在 player_store 路径上不成立；`deploy/k8s/player-store-alerts.yaml:73-83` 的 INVALID 告警说明写「是 scene 的 bug」，会把排查引偏 | **成立（2026-11-10 对抗复核：成立，medium）**。查找员原报 low（按「人为违反顺序」）；主会话补了默认发布先 scene 后 go/db 的证据。复核又补了迁移 Job 必然拉开窗口、迁移失败后无限期停留两条，并更正了 ④ 的先后与影响面：原文只算碰过 K 的玩家，实际窗口内几乎所有玩家都受影响。复核原文在 `dsweep-round3-results/verify-r2-ps11.json` |

**low：**

| 编号 | 问题 | 位置 | 可达性 | 已登记 | 自信度 |
|---|---|---|---|---|---|
| r2-doc#2 | 收件箱终态行已改为永久收据（`SweepTerminal` 是空操作），但同一份设计的 §9.1、状态表、判重推导，`loops.go` 头注释与 `player_inbox.yaml` 注释仍写「终态行 30 天后物理删除、清理循环逐行 DELETE」；设计 :48 的容量说明只算 GM 处置，漏了战斗结算域每局每人永久一行；`ReconcilePlayer` 单玩家读上限 5000 行，老玩家会被截断成部分核对。有人照 §9.1 把删除恢复回去，就会重新打开换主后同一 request_id 再次入箱的口子 | `go/player_inbox/internal/inbox/store_maintenance.go:16-23`；`loops.go:22-26`（另 :128-130、:177、:346-378 仍校验保留期、照常起空转的清理循环）；`docs/design/player-inbox-service.md:48`（已改）与 :491、:532、:831、:1247（未改）；`go/player_inbox/etc/player_inbox.yaml:131-133` | 只是文档与注释，没有资产后果：全仓没有删 `player_inbox_item` 的语句，判重先于签发时间窗，永久保留只会让判重更严 | 未登记（:48 记了改为永久收据，正文与注释没跟着改） | 确定。主会话抽查属实 |

**排除与覆盖要点**（各路原文在 `dsweep-round3-results/*.json`，共排除约 70 项）：

- **帮会、邮件与奖励**：逐类列了「产出点 → 落在哪个库或哪一行 → 幂等键 → 与玩家存档是否同一次提交 → 失败时谁兜底」。捐献、帮会商店、点灯 / 团圆、历练奖励、退帮与解散、邮件领取、rank 封榜奖励、C++ 任务与活跃度领奖、GM 回收，都由同事务 CAS、帮会行锁、SETTLED 闸门、已提交账本收据或同一份 player_store 快照保证恰好一次。assetopfix 人工终结与 180 天自动放弃推演过两种交错，都不会一物两得。成就没有领奖入口。
- **时钟**：列了「比较点 → 两边时钟各出自哪台机器 → 偏差或回拨时的后果」。owner_epoch 墙钟地板、handoff_fence（无时间字段）、save_seq、发号器时间下限、收件箱 seq 与签发窗、assetop 租约与安静间隔、match 全用 TiDB 钟、FIGHTING 续冻、再入屏障、LeaveScene（已改 Redis TIME）、guild 历练、限购周期键、神秘商人轮次、mail / rank 过期，偏差或回拨只造成延迟、拒绝或少扣。B1 同类（本机钟与 TiDB 钟混比）只在 trade 合同过期处找到一处，没有数据后果。
- **混版其余三条线**：收件箱遇未知类型停域、不记终态；match 终局协议遇未知字段一律拒；资产通道遇未知流号 Alert、未知币种 RETRY、未知字段保留。旧 scene 认领新世代行被 `decideClaim` 拒掉，方向安全，代价是金丝雀 zone 回退后或跨 zone 去 stable zone 会被挡住（可用性）。这与 `release-track-gray-canary.md:124`「不会出现一段有状态流程跨两个版本」的说法不符，只是文档问题。
- **周期任务与多副本**：列了「任务 → 谁在跑 → 改什么 → 换主或并发时靠什么互斥 → 和玩家在线写的先后」，覆盖 player_inbox 对账与清理、assetop 重投、放弃与日对账、guild 待入队物品、各服务清扫、rank 奖励投递、match 发件箱与按池撮合、data_service 回收派发与角色收尾、trade 合同推进、scene_manager 领导者任务与判死释放、player_locator 会话对账、C++ 定时存盘与只顺带推迟、身份不确认补存、收件箱 Tick、战斗 reaper、scene 归属核对。提交点都有行锁、版本、租约令牌或 CAS，换主重叠最多重复扫一次。
- **文档说法不准，不算数据问题**：`player_exit_intent.h` 注释仍说「MySQL 补齐由存盘意图补投承担」，引用的是已删的 saveoutbox。第 2 轮 `fault-kafka-crash.json` 排除项里「收件箱终态行保留 30 天」的说法也已过时，以 r2-doc#2 为准。
- **只读核对**：三路转录里没有 Edit / Write 调用，`git show` 没有重定向，%TEMP% 里没有仓库文件副本。其中一路的 grep 超时被工具转入后台，在会话的 tasks 目录生成过一个空输出文件，已停掉。

### 3.12 第四波：换视角查找第 4 轮（2026-11-26，跨区与号段、网络分区与租约、运维工具三路）

17 条：3 high（r2-gw#1、r2-gw#2、r2-tn#1）、6 medium、8 low，几乎都在 11-20 以后新加的玩法代码。发现表、修复设计与三份查找原文见[第 4 轮交接单](../handoff/data-overwrite-audit-r2-round4-handoff-20261126.md)。对抗复核撞 Fable 额度中断，没跑完。

修复状态（2026-11-26 晚；全部未生成、未编译、未测试）：

- **批 V（帮战追杀令与灵脉，r2-gw#1～#4）已落码**：开战入口只采信服务端推出的目标；结算在追杀令与灵脉行锁内复核，不符整笔重算；赏金与撕单退款进结算同一事务；到期原路退回；不用墙钟发号。修复代理核实了 r2-gw#3 的并发模型（结果 key 是 battle_id，guild 多副本同一消费组）。
- **批 W（锦标赛领奖与 match 发件接线，r2-tn#1、#2 与 r2-jh#2 的 match 侧）已落码**：未装配发件时带附件的奖励不落已领取；邮件请求只由奖励行构造（`ExpireMs=0`、文案在结算时冻结）；match 接上 `mail-producer-match`（运维预置的键）；match 不再发生死状退费邮件。
- **批 X（生死状普通战书银两，r2-jh#1 与 r2-jh#2 的 scene 侧）已落码**：不覆盖别局未结清标记；先入账再清标记；待退银两与道具预留共用一次 SQL 终局复核；退费不受获取封禁拦。
- 三批由 Opus 5.5 Max 子代理写（当晚 Fable 额度已用完），大部分代码已被别的会话的快照提交带进 main（`3eb57a09a`、`d77a458ee`、`76e2b59bb`）。逐批复核由「交接单里的代码改动清零与方案入档」会话做，复核过后才交 Gemini 生成、编译、测试；结论、改动文件与验证命令见交接单 §7。
- 其余 9 条（r2-jh#3、r2-craft#1～#4、r2-mall#1、r2-ops#1、r2-ops#2、r2-oa#1）与修复代理顺带发现的 5 条（r2-gw#5～#8、r2-tn#3，交接单 §7.4）由同一会话先复核再改；r2-craft#1 按负责人定的改走 go/trade 托管。
- 各编号的最终状态见 §5.0。

**复核结论（2026-11-27 收齐；写的人与复核的人分开，都是只读代码、未编译）**：
- 17 条查找结果复核后全部成立，没有「不成立」。几条的可达性有门控：r2-jh#2 要接上 match 的发件密钥才可达，r2-craft#3 只在 mail `Sweep.Mode=delete` 时可达，r2-mall#1、r2-oa#1 缺省不启用，r2-ops#2 要写通配规则才触发。
- 批 X：11-26 晚复核通过，没有要改的（交接单 §7.3 末条）。
- 批 V、批 W、修复时查出的 5 条：11-27 复核通过；批 W 顺手补了「锦标赛领奖遇邮箱满透传满箱提示」（交接单 §7.1、§7.2、§7.4 末条）。
- 其余 9 条：写的会话逐条复核（交接单 §6.1）；悬赏求书批 A 另由独立会话复核通过（求书设计稿 §11.1 末条），批 C、批 B 11-27 写完。
- 各批「剩余与取舍」「顺带发现」（r2 剩余单 §3.3）：11-27 修了 6 条（删角清帮战个人数据、EXPIRED 注释与客户端状态 6 文案、两处告警、生死状资格预检判旧局未结清、领奖邮箱满提示、寄售交付腿部分发放的 trade 出口）；11-30 逐条过完其余各条，多数已在所属设计稿写明取舍；补了两处回归用例（帮战开战入口的完整请求路径集成用例、`PrepareBattle` 把复核时刻传给 `CommitPrepareSilverFee` 的直接单测），按缺陷修了两处（角色过户不再清掉普通战书待退银两；待退银两按已消耗清掉不退时计数并告警），帮战补写一处取舍理由。
- 第 4 轮子代理在禁区文件里看到的账号注销缺口：删角不清帮战个人数据（11-27 修）、不清天墉生死状恩怨数据（11-30 修，[account-deletion.md](account-deletion.md) §6.2）。
- 交接单 §6.1 末条记的两处线索（官方订单 `CREATE_REFUND` 不等 trade kind-1 合同结局；`applyJianghuDuelResult` 查档案失败按 owner_revision=0 入账）按 r2 剩余单 §6 并进第 5 轮查找一起看。**2026-12-04 第 5 轮 `fresh-eyes-asset` 一路的结论：两条都成立，都已改（未编译、未运行；编号与级别见 §3.13：两条线索是 r2-mall#3、r2-jh#4，顺着查出的是 r2-mall#2、r2-guild#2、r2-gift#1）**：
  - 官方订单：商城删掉 `CREATE_REFUND`、`MARK_DELIVERED` 只核销偶数修订号的扣回人工单、新增官方订单的 `RETRY_DELIVERY`；trade 给官方合同放开人工 `refund`。顺着查出两条没登记过的：等退款的 `official_refund` 合同会因买家角色换主、删角被转人工并永久卡住现任主人的角色；已交付后角色换主再被渠道撤销同样卡角色。改成 `official_refund` 停靠不推进、前任主人的官方合同不算现任主人的挂起。见 [jubaozhai-market.md](jubaozhai-market.md) §15.7.2。
  - 生死状恩怨录：成局提交点把双方队长的归属修订号冻结进 `JianghuDuelBattleContext`，入账只认它，读与勾销用会话归属。见 [battle-jianghu-grudge-duel-bounty-v1.md](../planning/battle-jianghu-grudge-duel-bounty-v1.md) §9「代价与边界」。
  - 同一路另查出：帮徽买断同一枚徽记在途时再下一单会重复扣真实灵石（已改）；好友真实灵石赠礼生产未接线，接线前有四处必须先改（未改，硬前置）。见 [fair-monetization-v2-asset-seams.md](fair-monetization-v2-asset-seams.md)。结果原件 `docs/handoff/data-overwrite-audit-r2-round5-20261204/fresh-eyes-asset.json`。

### 3.13 第四波：换视角查找第 5 轮（2026-12-04，存盘链、加载链、跨服务资产三路自由视角，加六个旧核心机制的网络分区推演）

基线 `main` @ `067cc18fe`。四路各在一个窗口里查（Fable 5.2 Max，负责人 12-04 要求每路一个窗口）。任务说明、去重清单 133 条、四份结果原件与复核说明都在[第 5 轮结果目录](../handoff/data-overwrite-audit-r2-round5-20261204/README.md)。

8 条：**没有 high**，medium 3 条，low 5 条；新问题 5 条，已登记变种 3 条。12-07 独立复核时又查出 1 条 medium（r2-mall#4），补在表末；12-07 晚分区推演的三张尾巴卡与并回复核又查出 8 条 low（r2-lc#3～#6、r2-doc#3～#5、r2-conn#1），也补在表末；12-08 两张尾巴卡复核第二轮又查出 3 条 low（r2-lc#7、r2-ops#3、r2-ds#4），同样补在表末。3 条 medium 都在 11-26 以后新落的扣真实灵石代码和商城、trade 的交界上。加载链一路 0 条。

| 编号 | 级别 | 种类 | 发现 | 哪一路 |
|---|---|---|---|---|
| r2-mall#2 | medium（官方商城链路门控） | 新问题 | 官方订单合同（trade kind 1）因原归属身份核对不过转人工后没有任何出口：永久卡住现任主人的角色（不能出售、过户、删除），等退款的原款也退不出去。两个入口：等退款时买家角色换主或删角；已交付后角色换主、渠道再撤销付款 | 跨服务资产 |
| r2-guild#2 | medium（仓库随附配置可达） | 新问题 | 帮徽买断：同一枚徽记第一笔扣款还没有结局时可以再下一单，两笔都扣真实灵石、解锁位只置一次，第二笔没有退回路径 | 跨服务资产 |
| r2-gift#1 | medium（生产未接线，现在不可达） | 新问题 | 好友真实灵石赠礼：礼单号是线程局部计数器（重启归 1、多节点撞号）、扣灵石与投递没有先落盘、受赠方已拥有的退回会丢、退灵石返回值被丢弃；按现状接线即出现真实灵石等值物的复制或丢失 | 跨服务资产 |
| r2-mall#3 | low | 已登记变种（r2-mall#1；第 4 轮留的线索 1） | 商城给官方订单人工单留了两个不问 trade 的结论（`CREATE_REFUND` 直接建退款、无扣回待办时 `MARK_DELIVERED` 直接标已交付），与 trade 合同的人工动作之间没有互锁，两次方向相反的人工操作会退款加发货，或收了钱没发货 | 跨服务资产 |
| r2-jh#4 | low | 已登记变种（r2-jh#3 的登记残余；第 4 轮留的线索 2） | 生死状个人恩怨录入账用结果到达时刻的归属修订号，取自只在探测时刷新的网络画像行，查不到按 0 记进没人读的桶 | 跨服务资产 |
| r2-guild#3 | low | 新问题 | 帮徽买断扣款到账时帮会已解散：真实灵石已扣，解锁位无处可置，也没有记 orphan | 跨服务资产 |
| r2-ds#3 | low | 新问题 | 永久外观的选角目录副本丢了同步不自愈：改外观后同步失败再下线或进程退出，目录停在旧外观上；迟到的旧同步还能把新外观盖回去。存档本身不错；副本停着的旧外观日后进了删除名单时角色从选角列表消失、进不了游戏 | 存盘链 |
| r2-sm#4 | low | 已登记变种（handover-single-writer-v#1 一族） | 本区判死接管只看本副本的注册表镜像：领导者副本的镜像停住期间，失租后重新注册的活节点被判死，名下玩家被接走；只丢不盖，普通进度最多丢一个周期存盘间隔 | 分区推演 |
| r2-mall#4 | medium（官方商城链路门控） | 复核时查出（r2-mall#2 修复的同族） | 撤销又被撤回（偶数修订号）之后补发被拒、或受理时买家已换主的官方订单没有任何系统出口：交易转人工，人工 `refund` 只认修订号 0，`close-as-is` 只能核销回 MANUAL，商城的扣回人工单没有动作可结，有效付款只能线下退 | 独立复核·甲 |
| r2-lc#3 | low | 新问题（r2-lc#1 / #2 修复留下的不一致） | A2′ 载入前核对的应答分类还按 10-23 之前「先核归属再删」的旧脚本：确认脚本 `kConfirmFenceLua` 只回 0 / -1，分类却把契约外整数 1～4 判成通过（fail-open，今天不可达）；应答丢失仍驱动载入放弃时的补写（M7），前提已不成立、补写却是一次真实的 H→F 写；发送处用旧名别名，结果名、计数、注释与 runbook 都对不上实际脚本 | 分区推演尾巴「C++ 交接与释放粘合」 |
| r2-lc#4 | low | 新问题 | 判定表 B4 / B5 的恢复口 `ResumeTravelAfterRevocation` 结果未知（未连接、发不出、空应答、ERROR）时直接返回、不重挂看门狗：首次看门狗已到期时，一次丢包就让本可原地解冻的玩家冻满 70s、被不存盘销毁并踢线（只伤活性） | 同上 |
| r2-lc#5 | low | 并回复核时查出（推翻 C++ 尾巴卡一条排除项） | 交接中止 `AbortTravelHandoff` 的资格撤销结果未知时没有触发者重放：一次丢包或 Redis 闪断就让本可原地解冻的玩家冻满 70s、被不存盘销毁并踢线；拒存 / 存盘看门狗两支还会丢掉冻结前没落盘的进度 | 分区推演并回 |
| r2-lc#6 | low | 并回复核时查出（名实不符，r2-lc#3 同族） | A2′ 的代码名、结果名、计数与日志都叫 InheritClear / inherit_*，而它自 10-23 起只做只读核对——M7 就是这样被误导出来的；拒绝入场的公共函数还被建实体失败的三处共用，资格核对的拒绝计数混进无关的拒绝 | 分区推演并回 |
| r2-doc#3 | low | 新问题 | `enter-scene-zone-routing.md` 的「标记来源」表与下一段按已删除的代码描述交接标记（`kPublishMarkLua` 比两表 ACK、A2′ 放弃补写、旧名别名、`FinishExitOrAwaitDbTaskAck`），另三份文档也把发布写成比两表 ACK；并回时又在三份 Redis / 交接设计与本文 r2-lc#1 / #2 行补了同类注；12-08 尾巴卡第二轮补出两份 Redis 脚本清单（`redis-player-store-cluster.md` 的 10-22 盘点条、`shared-redis-split-by-purpose.md` 的存盘屏障脚本与三键 Lua 两行）也还按存盘直提之前的 Redis 存盘写，已加更正 | 分区推演尾巴「C++ 交接与释放粘合」 |
| r2-doc#4 | low | 新问题 | 发号器 10-30 迁到 etcd 之后，注释、启动告警、测试失败信息、部署脚本与设计文档还按全局库 `id_segment` 表的旧口径写，总体方案 §6.4 把种类数写成 17（实为 18）；行为不受影响（未登记 tag 一律拒，调用方 fail-closed） | 分区推演尾巴「Go 认领、发号与写者名册」 |
| r2-doc#5 | low | 新问题 | 写者名册耗尽设计两处写死本机 Java 仓盘符路径，违反 AGENTS §9「按 GitHub 地址定位」 | 同上 |
| r2-conn#1 | low | 新问题 | scene 入站握手只换绑 `RpcSession`、不关同一 gate 进程的旧入站连接：scene loop 卡顿 ≥15s 或 gate 出站高水位断链后，旧连接积压的请求排到新连接的请求之后执行，同一会话的设置值与移动被旧值覆盖（资产不受影响：幂等键与前置条件挡住重复执行） | 分区推演尾巴「连接与会话层」 |
| r2-lc#7 | low | 新问题（12-08 尾巴卡第二轮查出，推翻它自己 12-07 的两条排除） | 源端取证脚本 `kJudgeOutcomeLua` 把「资格原件已被别人取代」（目标节点已登记、源端漏收 EnterScene 应答）当 ERROR 回：源端到 scene_manager 单边不通时源端白冻到 70s 上限、刷三条 ERROR，再给已在目标节点上玩的客户端补一条进场失败 tip；契约注释、别名 `kLuaJudgeTravelOutcome`、应答分类与 runbook 还按 GO-2 原版描述（只伤活性与观测，不丢数据） | 分区推演尾巴「C++ 交接与释放粘合」 |
| r2-ops#3 | low | 新问题 | dev 清 etcd 会连发号器的三份预留记录一起删（`stress_round19.ps1` 原来删全部键，发号器手册写「压测前清空 etcd 没有问题」）：dev 档自动补记录从时间下限起步，计数器超前时钟时会把没清的库里留着的旧号再发一次，静默串档、污染压测结论；staging / prod 不自动补、记录缺失就拒绝发号，不受影响 | 分区推演尾巴「Go 认领、发号与写者名册」 |
| r2-ds#4 | low | 新问题（名实不符，r2-doc#4 同族） | data_service 的发号源接口沿用删表之前的名字 `IdSegmentStore`，缺发号器时 `MissingStores` 报 `id_segment`，拒绝启动的日志读起来像缺一张 MySQL 表 | 同上 |
| r2-lc#8 | low | 新问题（12-22 逐行复读查出，r2-lc#4 的修复没盖住） | 取证或恢复没有结果时只靠重挂的 30s 看门狗再试一次：首次核实晚于冻结后 40s 的，重挂那次到期已过 70s 上限，等于没有重试；恢复撞上还在途的撤销时直接返回，没人再来。本可原地解冻的玩家冻满上限、被不存盘销毁并踢线（冻结那一刻的状态已落盘，不丢数据） | 分区推演 |
| r2-lc#9 | low | 新问题（同上） | 交接已在中止（撤销候选已固定）时迟到的存盘落地，仍照常发布标记：撤销其实已执行、只是回包丢了时，发布回 -2 被当成别人接管，玩家被不存盘销毁，没有 tip、也不踢线，客户端挂在没有实体的节点上（那次存盘刚落地，不丢数据） | 分区推演 |

各路的结论：

- **存盘链**（`fresh-eyes-save.json`）：从 scene 组快照到 go/db 写 SQL 的主链读完，列 15 处接缝、深挖三处，得 r2-ds#3 一条，排除 20 处。没读完的段落（跨 zone 传送与交接的大段、计划排空的实现、审计发件箱转发器等）列在结果原件的 `unread`。
- **加载链**（`fresh-eyes-load.json`）：0 条，排除 57 处。三条没当缺陷报的观察里有一条要负责人定：同实例同代次重新认领之后，认领之前发出、当时没提交的存盘请求还能落地。要三个已登记的残余叠在一起才成立；两种关法里「存盘带 `claim_seq`」不采纳（认领不幂等，一次迟到的重复认领会让存活实体之后的存盘全被拒），「认领时把写权行的序号抬到本实例发过、还没确认的最大序号」可行，查找窗口建议现在先不做。分析写在 [player-save-direct-commit.md](player-save-direct-commit.md) §9 第 12 条。
- **跨服务资产**（`fresh-eyes-asset.json`）：6 条，第 4 轮留的两处线索都成立。排除 12 处。全城同乐耗材、激励视频、名匠代打分成、三项扩容便利、收件箱的存储与游标推进没有读。
- **分区推演**（`partition-core.json`）：六个机制（player_store 写权、`handoff_fence` 与 owner_epoch 铸造、发号器、写者名册、shardowner 与按片分工、muduo 半开连接）各按七种分区形态推了一遍，得 r2-sm#4 一条，排除 33 处。发号器、写者名册、按片分工、muduo 半开都没有发现数据问题。机制 2 的 C++ 粘合代码只抽读。（2026-12-07 补：「双人同帧转移」与「按片分工其余各类」两条尾巴核完，没有新问题，排除增至 35 处；C++ 粘合等其余尾巴提成三张任务卡，12-07 已启动（C++ 交接与释放粘合、Go 认领发号与写者名册、连接与会话层），查到就修，回报后由分区推演窗口并回。）（2026-12-07 晚补：三张尾巴卡都已回报并回。C++ 交接与释放粘合得 r2-lc#3、r2-lc#4、r2-doc#3，排除 13 处；Go 认领发号与写者名册得 r2-doc#4、r2-doc#5，排除 16 处；连接与会话层得 r2-conn#1，排除 12 处。并回复核又查出 r2-lc#5（C++ 尾巴卡一条排除项「交接中止结果未知保持冻结，只伤活性」不成立：没有人重放，冻结只会走到上限被不存盘销毁）与 r2-lc#6（A2′ 名实不符、拒绝计数混计），当场改了。排除合计 75 处（35 + 41 − 被推翻的 1）；机制 2 的 C++ 粘合代码已读全，`partition-core.json` 的 unread 只剩连接与会话层两处没逐行读的段落与运行证据。）（2026-12-08 补：r2-lc#5 的 1s 冻结扫描重放补了两条 ECS 级用例；连接与会话层那两处也逐行读完了（gate `client_session_handler.cpp` 其余约 800 行、battle `battle_client_edge.cpp` 其余段落、两份准入里涉及会话的部分与 `session_info_comp.h` 全文），没有数据问题，排除增至 79 处（含连接与会话层尾巴卡窗口同日补读新增的一条：半关闭之后不再派发请求）；顺手订正 `session_info_comp.h` 两处与代码不符的字段注释。`partition-core.json` 的 unread 只剩运行证据，与准入的限速算式、指标导出（只决定接不接连接，不碰会话、玩家、房间数据）。）（2026-12-09 补：C++ 交接与 Go 认领发号两张尾巴卡 12-08 按负责人「查出的问题现在修」又复核一轮，新增 r2-lc#7（取证脚本把「原件已被取代」当 ERROR，源端白冻 70s 并给已到目标节点的客户端补一条失败 tip；改成被取代支一个字节不写、只回读数，按 owner_epoch 判）、r2-ops#3（dev 清 etcd 连发号水位一起删、可能重号；改成清 etcd 时保留 `/id_issuer/`、`/id_registry/`）、r2-ds#4（发号源接口沿用删表前的名字），都当场改了；分区推演窗口并回复核同意：被取代支在任何写之前返回，恢复脚本要求原件仍是本次的 R、被取代时必回 0，没有新增的解冻时序。C++ 尾巴卡原先「别名不误导」一条排除被它自己推翻、并入 r2-lc#7，排除减为 78 处，findings 12 条。）（2026-12-22 补：换 Opus 5.6 Max 把这一路没编译过的改动逐行重读。三张尾巴卡写的 r2-lc#3、#4、#7、r2-conn#1、r2-ops#3、r2-ds#4 算第二人复核，没有必修；读到 r2-lc#4 的重试间隔赶不上冻结上限，查出 r2-lc#8，又查出 r2-lc#9，都当场改了（未编译、未运行）。准入的限速算式与指标导出也补读完，算式没有问题；gate 与 battle 找让位连接时会走过一长串正在关的记录，都改成碰到第一条太年轻的就停（[gate-connection-admission-control.md](gate-connection-admission-control.md)，不属数据覆盖）。findings 14 条，排除 78 处不变。）

查找窗口本来只报不修。负责人 12-04 在各窗口里直接要求「查出的问题不要等以后，现在修」「所有改动在 main 改」，所以 6 条当场改了代码（未生成、未编译、未运行），逐条状态见 §5.0。

**还没做完的（2026-12-04 12:30）**：

- r2-gift#1 没改代码，只把接线的硬前置写进了 [fair-monetization-v2-asset-seams.md](fair-monetization-v2-asset-seams.md) §2；改造另开了窗口，开工即被磁盘掉线挡住，一个文件没动。
- r2-guild#3 没改；r2-mall#2 留了两处残余（已交付后换主再被撤销的合同留在人工队列当墓碑、trade 侧没有核销结案动作；停靠在 `official_refund` 的合同名下被拒的发放指令不标业务已消费）。这三处并进复核窗口补。
  - **12-05 补（跨服务资产查找窗口，按负责人「不要等以后，现在修」；未生成、未编译、未运行、未复核）**：三处都改了。r2-mall#2 的两处残余：trade 新增人工动作 `close-as-is`（就地结案）与核销终局 `official_written_off`，停靠、就地结案的合同名下指令行在同一事务里标业务已消费（[jubaozhai-market.md](jubaozhai-market.md) §15.7.3）。落码时多查出一条并一起修了：付款被撤销、发放已用掉扣不回的合同原来也没有出口，而且买家仍是原主，他的角色从此不能出售、过户、删除。r2-guild#3：解散事务把本帮在途的徽记买断提前截止，已经扣到账的记 orphan、打 ERROR、人工补偿（[fair-monetization-v2-asset-seams.md](fair-monetization-v2-asset-seams.md) §1.4）。商城侧还缺一个「扣回人工单转退款」动作，记 Java TODO（§15.7.3「已知边界」）。
  - r2-gift#1 的改造窗口 12-05 已转达负责人的放行，接着做；做完与否看它自己在 `docs/PROGRESS.md` 的条目。
- r2-ds#3 的残余 1（进程死在存盘提交与目录确认之间，那个旧外观随后进了删除名单）原窗口要接着修：登录侧因外观在删除名单里隐藏角色或拒绝进游戏之前，先请 data_service 按存档投影一次再判断。
  - **12-05 已修**（存盘链窗口）：登录侧按删除名单挡人之前，先请 data_service 按存档投影、重读目录再判断（[role-appearance-directory-projection.md](role-appearance-directory-projection.md) §3.5）。12-07 复核同意，见下「独立复核（2026-12-07）」。用词：login 按外观拒绝的那份名单原称「下架名单」，和配表的「下架」（`enabled` 置 0，已持有的照常展示）撞名，12-07 起改称删除名单。
- r2-sm#4 同族的世界频道死节点改派，负责人已定要加同样的复核，还没写；另三条改派路径（均衡搬迁、`resolveScene` 死节点自愈、懒改派）判死凭什么还没核实。
  - **12-05～12-07 补（分区推演窗口，按负责人「不要等以后，现在修」与「文档里的残余也算留到以后」；未编译、未运行、未复核，代码已随 `680740dda`、`921f7e89c` 提交）**：核实了，把世界频道按「属主已死」处理的一共五处（init 改派、均衡搬迁的 `node_gone`、懒改派、`resolveScene` 死节点自愈、缩容排空的死属主收尾），判死都只凭「属主不在负载集、再入屏障已过」（init 另看本副本的镜像）；负载集只由领导者按自己的镜像写，镜像停住它跟着停住，不是独立证据。五处都在放行前补了同一道 etcd 线性一致复核，在册或读不到都不动（[cross-zone-scene-travel.md](cross-zone-scene-travel.md) §11.7）。它防的是同一 scene_id 两个节点各有一份活实体、排空中的频道 Redis 状态被删光，不动存档写权，所以不计入本轮发现。顺着又改了两处：读不到本 zone 注册表的副本不当领导者（每 2 秒只数条数探一次，连续 10 秒读不到让位并停止参选，读到再参选；§11.8）；`fullSync` 读注册表原来没有期限（etcd 客户端缺省等连接就绪，连不上时一直挂着，「失败后 3 秒重试」不发生），加了 2 秒期限，判死放行前的复核连续 10 分钟读不到时告警 `SceneManagerRegistryRecheckFailing`（§11.6「同批订正」）。§11.6～§11.8 的残余改写成只剩修不了的边界，各写明为什么修不了、由什么兜住。复核：结果目录 `review-brief.md` 的戊块（本区判死复核，只读）按 README 12-07 的更正改为复核已写的代码，范围要连同 §11.7、§11.8 与同批订正。Java 版记在 Java 仓 `PARITY.md` 第 5 轮一节第 7～9 条。
- **独立复核还没做**。写的人与复核的人分开：三张任务卡（官方订单合同与商城人工单；帮徽买断与生死状归属冻结；外观目录投影与本区判死复核，后一张只读）已提出，复核说明在结果目录的 `review-brief.md`，等负责人启动。
  - **12-07 做完**，见下「独立复核（2026-12-07）」。
- 第 5 轮有新发现，按「连续两轮没有新发现才停」还要跑第 6 轮。查完第 5 轮时本周 Fable 额度已用 59%（开跑前 5%），第 6 轮几时开等负责人定。
  - **12-07**：本周 Fable 额度已用完（12-10 20:00 UTC 重置）。第 6 轮与后段新代码的第二人复核几时开、用哪档模型，等负责人定。

**独立复核（2026-12-07）**：四块，三个窗口（丁、戊两块只读，合一个窗口），复核说明见结果目录 `review-brief.md` §5。本周 Fable 额度用完，负责人把复核窗口换成 Opus 5.5 Max，偏离 AGENTS §10.3，是负责人的决定。第 5 轮的改动已随 `680740dda`、`921f7e89c` 提交，复核以 `067cc18fe` 为基线看改动。

| 块 | 复核的发现 | 结论 | 必修 | 新查出 | 结果文件 |
|---|---|---|---|---|---|
| 甲：官方订单合同与商城人工单 | r2-mall#2、r2-mall#3 | 都成立，级别同意 | 6 处，复核窗口都改了。4 处是发现者修复里的文档与商城动作错误：就地结案后商城不会自动收敛；reissue 之后商城拒 `RETRY_DELIVERY`；偶数修订号那一格不会结成核销；限过之后的 `MARK_DELIVERED` 仍不问 trade，删掉。1 处是 `official_refund` 停靠态每小时复查一次、写量无上界，改成 Cancelled 终局。还有 1 处就是 r2-mall#4 | r2-mall#4（medium，已修） | `review-trade-mall.json` |
| 乙：帮徽买断与生死状归属冻结 | r2-guild#2、r2-jh#4、r2-guild#3 | 都成立，级别同意 | 1 处：r2-guild#3 的 12-05 修法只做到人工补偿，计数与 ERROR 日志在提交之后才发，告警没部署。改成同一事务记欠款、自动原额退回（事务发件箱），加告警组 `guild-asset.emblem-refund` | 一条不属数据覆盖（Go 错误值文案，见下） | `review-guild-match.json` |
| 丁：外观目录投影（只读） | r2-ds#3 | 成立，同意 low | 1 处：载入对账每次都在目录连接池上开一笔悲观事务，不受读名额约束。存盘链窗口改成先不加锁读，只有副本与存档不同才开写事务，复核窗口核过 | 无 | `review-appearance.json` |
| 戊：本区判死复核（只读） | r2-sm#4 | 成立，同意 low，不上调 | 0；建议 2 条、提示 1 条，分区推演窗口都改了 | 无 | `review-own-zone.json` |

- 甲块没改代码的四条提示：前三条是有意的边界，第四条 12-07 已补看。① 核销之后对原账号的追缴（封禁、拒付处置）是运营处置，留在手册，核销留痕有操作人、批准人与原因；② 有腿部分到账过的官方合同保持 fail-closed，不加出口；③ 旧的状态 8 官方合同不迁移，商城存储契约印记换成 v6，上线前清库；④ 发现者在 §16.1 那段的改动（人民币寄售交付改成可补发），复核窗口 12-07 逐行补看过，没有问题：只有补发的腿被拒才转人工，原腿被拒走退款，两条路不会同时出现。
- 甲块 12-07 另补两处：`close-as-is` 的白名单（修数工具、后台、交易服务入口三处）逐行看过，没有问题；[payment-recharge.md](payment-recharge.md) §8.2 第 9 条「充值 SKU 拒收待退款回执」定为不做。充值包落地后就是发货币的官方商品，发不出去照常转退款；拒收反而让交易合同已结案、商城订单落不下结论，钱收了、货没发、也不退。理由写在该文档，另加单测 `PaymentRevisionStoreTest` 固定这个决定。
- 丁块：设计文档 §5 的残余 2～5 收掉了，剩下的只有异步投影修不了的边界，各写明由谁兜住。`UpdateRoleAppearanceRequest` 4～6 号字段没有调用方，改成 `reserved`，要先跑协议生成。
- 戊块：世界频道同族的四条改派路径与第五处（缩容排空的死属主收尾）的复核都核过，实现正确；有意不接复核的判活点同意不接；§11.6、§11.7 的残余同意是修不了的边界。
- **Go 错误值文案**（乙块顺带查出，不属数据覆盖）：错误值会被拼进日志和跨服务的 gRPC 状态，负责人 12-07 定为一律用英文，面向玩家的文字只走 tip 码与本地化表。乙块复核窗口把英文守卫 `tools/scripts/check_log_text_english.py` 扩到 `errors.New`、`fmt.Errorf`、`status.Error/Errorf/New/Newf`，全仓报出 2675 条（`go/` 2068、`robot/` 447、`tools/` 160），按目录分八组窗口改（robot、match、shared、trade、data_service、db 与 guild、scene_manager / player_inbox / friend、小服务与 tools），乙块窗口协调，12-08 晚八组都已改完。守卫全仓通过：乙块窗口复跑过，12-09 主会话又跑了一次，exit 0。守卫后来又补查三种写法：自定义错误类型的 `Error()`、同包的格式化包装函数、赋给变量的函数。判定规则、改法和各模块术语表见 [go-error-text-english.md](go-error-text-english.md)。玩家可见的文字不改，例外清单没有新增。没编译，也没跑 Go 测试，命令在复核 JSON 的 `for_gemini` 里（robot 要先 `go mod vendor`）。AGENTS §2 已补上这条规定（12-08 核实）。flag 帮助和指标 Help 要不要也改成英文，原等负责人定，乙块建议保持现状；负责人 12-18 定为也改英文，12-19 flag 帮助、用法说明、指标 Help、Python 命令行帮助和 Java 指标说明都已改完，守卫全仓 0 条，未编译、未提交（[go-error-text-english.md](go-error-text-english.md) §13）。
- **还没有第二人复核的代码**（写的人与复核的人要分开）。都未编译、未运行；各窗口原建议用 Fable 5.2 Max 复核，AGENTS §10.3 现已把 Claude Code 的最高档改为 Opus 5.6 Max，第二人复核按 Opus 5.6 Max 开：
  1. 甲复核窗口的改动：r2-mall#4 与它的必修，包括 `official_refund` 终局、扣回回执 `REFUND_PENDING`、商城删 `MARK_DELIVERED`、存储契约 v6（[jubaozhai-market.md](jubaozhai-market.md) §15.7.4），以及 12-07 后加的 `PaymentRevisionStoreTest` 单测。
  2. 乙复核窗口的帮徽自动原额退回：`review-guild-match.json` 的 `own_new_code_unreviewed` 八项（[fair-monetization-v2-asset-seams.md](fair-monetization-v2-asset-seams.md) §1.4）。
  3. 存盘链窗口在 r2-ds#3 之外顺带修的几处（已随 `680740dda` 提交）：移交补写与交接冻结上限两处名实不符、审计发件箱转发器排头阻塞改「停放」、epoch 0 的注释与告警；以及 12-07 为 r2-ds#3 残余 5 加的前提单测（上线清档后不会有外观在删除名单里的存档）。丁块复核窗口自己改的一处也算这一组：`UpdateRoleAppearanceRequest` 4～6 号字段改成 `reserved`。存盘链窗口 12-10 又改准交接冻结上限的 10 处过期注释与文档（只改文字）。
  4. 分区推演窗口按戊块意见改的三处，与同批的 login 锁（PROGRESS 2026-12-07「`partition-core`（分区推演）后段」条）。12-07 晚三张尾巴卡与并回复核的改动也算这一组：r2-lc#3～#6、r2-conn#1 的代码与单测，r2-doc#3～#5 的注释与文档（PROGRESS 2026-12-07「`partition-core`（分区推演）并回三张尾巴卡」条与三张尾巴卡各自的条目）。12-08 两个尾巴卡窗口第二轮又查出并修了 r2-lc#7、r2-ops#3、r2-ds#4，也算这一组（PROGRESS 2026-12-09「`partition-core` 并回两张尾巴卡 12-08 第二轮」条）。**12-22 更新**：尾巴卡写的六条（r2-lc#3、#4、#7、r2-conn#1、r2-ops#3、r2-ds#4）已由分区推演窗口用 Opus 5.6 Max 逐行复核，没有必修。这一组还要第二人看的只剩分区推演窗口自己写的：戊块建议的三处与 login 锁、r2-lc#5、r2-lc#6 的改名、12-22 的 r2-lc#8、r2-lc#9，以及 gate 与 battle 找让位连接提前停的两处；文件与看点列在 `partition-core.json` coverage 末节。
  5. 加载链一支：「认领时抬存盘序号下限」两轮与第三轮复核时的订正、两条观察的修复、生产 TiDB 档存档库数锁 64（PROGRESS 2026-12-05、12-07 各条）。它开的「存盘直连 §9 第 8、9 条残余」窗口的改动也算这一组，包括 12-09 修完的第 8 条第三款：Redis 回退且时钟落后时，认领被拒的 scene 把写权行代次报进 `player:{id}:owner_epoch_store_observed`，scene_manager 铸造时越过它（PROGRESS 2026-12-09「Redis 回退且时钟落后时玩家进不了场」条，[player-save-direct-commit.md](player-save-direct-commit.md) §9 第 8 条第三款）。同一窗口 12-09 又补上「复用实体之前先认领」：换了客户端来复用本节点上的实体时，先以本次路由的代次认领一次，认领在途时提交的存盘压到认领有结论之后再发；被拒就不存盘、销毁实体；顺带把 `IsStaleGateInstance` 改为先看待入场条目。12-10 同一窗口复核时又改了结果未知的处置：原来认领 30 秒预算用完就按旧代次补存一笔，认领其实已经落地时这一笔会被拒，复用窗口里的进度全丢；现在实体在就按退避用同一代次一直重认领到有结论（`PlayerStoreClient::Options::claimOutcomeRequired`），只有库里的数据用不了时才补存一笔定去留（PROGRESS 2026-12-10「复用实体之前先认领——复核时查出……」条）。这一改闭合了存盘直连 §9 第 13 条与 [location-release-binding.md](location-release-binding.md) §17.9 第 7 条（PROGRESS 2026-12-09「复用实体之前先认领」条，[player-save-direct-commit.md](player-save-direct-commit.md) §9 第 13 条末「补全」）。12-11 起同一窗口又自己做了第三轮复核（写的人自己复核，不算第二人），查出七处，12-13 顺带查出备战与整队匹配的三处，都已改完，也算这一组：12-11 的改动随 `3ede93711`、12-13 的三处（托管收获简报在登录时封口、备战拒收没有可用客户端或正在离开的成员、整队有人被判出局时整队退出匹配）随 `7a42bd5f6` 由别的窗口提交入库，CI 只编了节点，`bag_test`、`cross_zone_test` 里的新单测没跑过；12-18 的两处（被丢弃实体压着的存盘作废、重新登录期间备战回故障码 1004）未提交、未编译（PROGRESS 2026-12-18「复用实体之前先认领的第三轮复核收尾」条，[player-save-direct-commit.md](player-save-direct-commit.md) §9 第 13 条「第三轮复核」）。12-22 加载链窗口在 Opus 5.6 Max 上把自己 12-07 写的「两条观察的修复」从头读了一遍（写的人自己复核，不算第二人）：补一处漏记的「写过落点」声明（登录回 18 之前撤销拿不出资格的持有，`go/scene_manager/internal/logic/unqualified_holder_revoke.go`），「被取代即退出」没查出缺陷，补 Go 断言两条、C++ 用例两条，都未编译（PROGRESS 2026-12-22「复核 12-05、12-07 加载链两处修复」条，[scene-enter-chain-residuals.md](scene-enter-chain-residuals.md) §15.8、§16.5）。
  6. 跨服务资产一支：好友赠礼改造（r2-gift#1）、帮会资产指令终结的提示、帮战预警与解散竞态、Battle 结算卡住注销。最后这项的复核窗口中途断了，好友赠礼窗口替它复核完，认为改动正确，又补修一处：作废结算还在路上时角色可以过户，过户后这条结算会一直重投；现在过户把它算作没处理完，要等它结清。补修的这处还没有第二人复核。Gemini 要先跑 proto 生成，再对开发库与测试库跑一次 `match -migrate`，否则 match 启动时拒绝接流。12-18「Fable 复核 12-07 帮会资产流与赠礼退款改动」窗口用 Fable 5.2 Max 复核完这一组 12-07 的改动，七项都有结论，当场修了四处：F1 赠礼换主后重投卡死；F2「玩家不存在」改按结局未知（映射还没接线，只改设计文档）；F3 送礼方采信「已过期」的门槛改为 7 天加 1 小时；F4 帮战结算两方的本周行都先锁（PROGRESS 2026-12-18「独立复核 12-07 在 Opus 5.5 上写的一批跨服务资产改动（七项）」条）。之后又修了两处：F5 场景服对追杀令本金退还也核「恰好一种货币、不带物品」；F6 灵石扣了但徽记没置上时不再给全帮推「帮徽已更换」，是否置上由终结事务直接带出（`FinalizedOp.EmblemRefundOwed`），推翻了跨服务资产窗口 12-18 的「不改」。12-22 又补 F7：买断扣款在途时帮会解散、扣款随后到账，灵石扣了、徽记没解锁，回包与提示原来照样说「已解锁并佩戴」；现在没解锁的原因随终结事务写进指令行，下单人看到「正在原额退回」（PROGRESS 2026-12-22「帮徽买断扣了灵石但徽记没解锁时」条）；跨服务资产窗口核过库侧，客户端与推送没读。12-18 起的新改动都还没有第二人复核：上面七处修复；「修 Battle 结算卡住账号注销」窗口补齐的入队、查排队状态、活动预检、帮战预检四处旧入口，与顺带修的两处（过户被在途的个人结算挡住时当场向收件箱确认；残局开局遇到上一局的票没放，回「战斗中 / 已在排队」）。跨服务资产窗口抽查过 F1、F3～F6 与过户那处，认为成立，不算完整复核。跨服务资产窗口 12-18 把删角作废赠礼到账改成先改条目、后记退款行（`go/player_inbox/internal/inbox/role_fence_purge.go`），12-22 由「Fable 复核 12-07 帮会资产流与赠礼退款改动」窗口在 Opus 5.6 Max 上独立复核：换序没问题；复核时把删「流行」提到最前（收尾次序「副本 → 流行 → 条目 → 退款发件行」）、订正几处讲锁序的注释、补一份不连库的用例（PROGRESS 2026-12-22「独立复核「删角作废赠礼到账，先改条目、后记退款发件行」」条，[player-inbox-service.md](player-inbox-service.md) §10）。同一文件随后又改成分批清，见本组末尾的注销分批。都未编译。「好友赠礼生产接线」窗口 12-21 接完生产：scene 签名直投收件箱、friend 核对好友与拉黑、按发行渠道拒收、客户端等结果推送（[fair-monetization-v2-asset-seams.md](fair-monetization-v2-asset-seams.md) §6）。「好友赠礼恰好一次改造」窗口随后核过，补了一处启动校验（收件箱只开赠礼到账、不开退款时拒启），跨服务资产窗口又核过这处校验；两次都在 Opus 5.5 上，不算第二人复核。负责人 12-21 要求渠道拒付的撤回链现在就做，同日写完：收件箱赠礼台账、运维撤回接口、撤回循环、scene 换下被撤外观并广播、说明信（同文 §7）；启动校验随之扩成有到账就必须同时开退款和撤回，跨服务资产窗口核过这处扩充，撤回链本身还没有别人读过。12-22 接线与撤回链的独立复核在 Opus 5.6 Max 上做完：主链没查出错，另查出八处当天改完（停机排空被入账卡住、一张批准能撤到没批过的礼单、scene 拒收退款或撤回没有告警等，PROGRESS 2026-12-22「独立复核好友赠礼两批改动」条，同文 §7.12）；同日另一条复核收尾补上区服发行开关（区服清单 `cosmeticGiftSendEnabled`，缺省关，策划 M-8 的另一半），并修客户端「已经成交却没说」（PROGRESS 2026-12-22「好友赠礼复核收尾」条，同文 §6.11）。12-21 的接线与撤回链至此有了第二人复核；复核时改的八处、区服开关与客户端那处还没有第二人复核，恰好一次窗口只抽查了八处里的两处。之后又有两条：「好友赠礼第二遍自查，改七处」把渠道与区服闸挪到查账之后（已成交的重发仍回成交）、赠礼价改由服务端随快照下发、自己买不到的也不能送（同文 §6.12），并说读过复核窗口改的 Go 台账、拒收计数与告警，没有问题；「好友赠礼从头通读」从头读过同文 §2、§6、§7 两边的代码，账没查出错（依据在同文 §7.13），补了收到礼物、灵石退回、礼物收回三封通知信，客户端把没有附件的个人邮件归到「系统」。这两条新写的代码还没有第二人复核；八处、区服开关与客户端那处它们读过，但都不是专门的复核，仍按没复核过算。跨服务资产窗口 12-22 又把注销清理改成分批（Opus 5.6 Max）：起因是上面那次换序复核看到的「收据极多的角色每轮超时、注销收不了尾」，查下来六个服务都一样；`go/shared/rolefence` 的清理函数多回「还有没有剩」，friend、mail、guild、trade、match、player_inbox 一批一个事务、清过的不重来，match 的作者删残局也分批（[account-deletion.md](account-deletion.md) §6.1，PROGRESS 2026-12-22「注销清理分批做」条）。「Fable 复核 12-07 帮会资产流与赠礼退款改动」窗口当天核过这批分批：框架和六个服务都对，只漏了帮主独自注销时整帮解散要删上千行帮会活动进度；它先改成一条语句删 500 行，随后改成平时写进度时顺手清旧期、解散改回逐行删（PROGRESS 2026-12-22「核对「注销清理分批做」」「帮会活动进度平时就清旧期」两条），后一改跨服务资产窗口核过，没问题。跨服务资产窗口随后又自己补了两处：离帮、让位、解散连同守旗槽位单独先提交一批；每帮待审申请的校验上限从 500 收到 200（PROGRESS 2026-12-22「注销清理补两处」条）。这两处还没有第二人复核。复核时注意：match 的 `role_fence_purge.go`、`tournament_purge.go` 与 trade 的 `seller_credit_sql.go` 同一天还叠着「读量要有上界」窗口补的注销漏删（卖家信用与评价、群仙问道赛各表、论剑榜首的名字，PROGRESS 2026-12-22「读量要有上界」条）；群仙问道赛那段（`purgeTournamentTx`）原设计不分批、在收尾一次做完，按开服五年估两百多条语句。主会话 12-22 读代码看到，它对库里开服以来的每一季都跑一遍，不论本人参没参加，语句数随开服年数一直涨，注销早晚又会收不了尾；跨服务资产窗口按代码重数过：每季都参加的角色约五到七年后、从没参加过的约八到十一年后超出一轮的时限（每条按 5 毫秒估，没有实测）。12-25 跨服务资产窗口按负责人「查出的问题现在修」改完（Opus 5.6 Max）：没参加过的季不再单独发语句，全部赛季号放进一条语句按主键点查，没加索引、没改表；他在队的赛季放进分批框架，从旧到新一批 33 季，清过就提交，清赛季的一批最多约 215 条语句、最后一批最多约 150 条；论剑宿敌同样的逐季查询一起改了；拆成两个事务后，决赛要是正好在中间落定，会把他的 MVP 名字抄回清过的赛季行，所以最后一批按他的编号再清一遍。新增三条用例：不连库的 `TestRoleFencePurgeStatementsDoNotGrowWithSeasonCount`（1 季与 1000 季发的语句数一样），真库的 `TestPurgeTiDBRemovedRoleClearsTournamentSeasonsInBatches`（36 季分两批清完）与 `TestPurgeTiDBFindsSeasonRowsByPrimaryKey`（执行计划要走主键，没走就成了扫全服的行）（[account-deletion.md](account-deletion.md) §6.1 末，PROGRESS 2026-12-25「注销清理发几条语句不再跟着赛季数涨」条）。Python 版同样逐季发语句，记在 `docs/notes/todo_zh.md`；Java 版只差「在队的赛季分批清」，记在 Java 仓 `PARITY.md`。12-25「Fable 复核 12-07 帮会资产流与赠礼退款改动」窗口做了第二人复核：改动成立（照代码重数，清赛季的一批 213 条、最后一批 146 条）；顺着查出三处当场改了：赛季中途注销的人结算时还会被写一行没人领的奖励、发助威礼和竞猜礼取行不加锁、交队长时拿名字空不空判断是否注销（PROGRESS 2026-12-25「复核注销清理那一条」条）。这三处由跨服务资产窗口复核成立，它在 [account-deletion.md](account-deletion.md) §6.2 补写了所依赖的前提：数据库连接固定用「读已提交」（PROGRESS 2026-12-25「第二人复核「赛季中途注销的人，结算不再给他发奖」」条）。复核中还查出：论剑战果、生死状恩怨、1V1 与 5V5 等评分入账（`ApplyRating`）和论剑名局汇总的后台合并都不看人是否已注销，一局没入账的旧战果在他注销后才重放，会重建他的评分与恩怨行、把他的名字写回对手的名单；生死状下战书与应战也不看。复核窗口同日改完：入账、下战书、应战都先按编号从小到大锁参战者的护栏行（`lockRoleFences`），注销的人一行不写、不上榜，对手照常记分但不写他的名字，下战书与应战遇到已注销的整笔拒绝；名局合并先清掉已注销代表的名字，删角收尾清名局名字那一步改成先锁最新的论剑赛季行、和合并同一个次序（同文 §6.2「迟到的战果」及续，PROGRESS 2026-12-25「人注销以后战果才入账的」条）。跨服务资产窗口复核这一批成立，当场把论剑入账逐行读写宿敌行改成各一条语句（5 对 5 一笔约 190 条降到约 90 条，成局读宿敌 50 条降到 1 条，PROGRESS 2026-12-25「第二人复核「人注销以后战果才入账的」」条）；这一改由复核窗口复核成立：写宿敌行的只有入账与删角收尾两处，都先锁护栏行，所以批量读不加锁也读不到旧值；成局读宿敌在全员护栏行锁住之后；三列 IN 按 TiDB 源码与 MySQL 文档走主键，补进了执行计划用例；Go 逻辑没再改（PROGRESS 2026-12-25「复核论剑宿敌行「一条语句读、一条语句写」」条）。这一串到此都有了第二人复核。都未编译、未运行。都未编译。协议 12-22 早上重新生成过一次，两个新接口 `EnqueueCosmeticGiftCredit`、`RevokeCosmeticGifts` 的 Go 与 C++ 桩和 F7 的推送种类 21 都已生成（主会话 12-22 核过）；之后 `player_appearance.proto`、`player_activity.proto` 又加了五个字段，另有几份 proto 改了注释，要再跑一次 `proto-gen-run`，生成后在 `robot` 跑 `go mod vendor`；`ServerText.xlsx` 新增的 201010～201016 七行要先导表，否则 scene 编不过。之后按同文 §6.9、§6.11、§6.12、§7.10、§7.12 末尾的步骤和 PROGRESS「注销清理分批做」条的五步跑，帮会再加 `go vet -tags integration ./...`。这些步骤里凡是手设数据库地址跑真库用例的，12-25 起一律改用 `python tools/scripts/go_real_db_tests.py`：先停本机开发环境（它占着 2379 端口），先跑 `go/player_inbox go/guild go/trade`，再不带模块名全跑一遍；没登记的跳过、一条都没跑到都判红。复核窗口 12-25 查出原来写的收件箱、帮会护栏、帮会经济流三组命令漏了夹具变量（PROGRESS 2026-12-25「把本窗口交付过的代码再审一遍」条第 5、6 项与交给 Gemini 的第 4 步）。输出里每条用例后面带用时，match 的这一串（问道赛清理、迟到的战果）按 PROGRESS 末尾跨服务资产窗口复核那条的命令跑，应有几行 pass 以那条为准；名字带 `InBatches` 的八条用例（12-25 加了问道赛那条，33 季一批超过 1 秒要交回来调小）和 `TestTiDBRoleFencePurgeDisbandsSoloGuild` 的用时要交回来（PROGRESS 2026-12-21「好友真实灵石赠礼接上生产」「复核「好友赠礼接上生产」一条」「好友赠礼渠道拒付撤回链」三条与 2026-12-22 各条）。
  7. 收件箱 12-25 再审：「Fable 复核 12-07 帮会资产流与赠礼退款改动」窗口把自己交付过的收件箱代码从头再审了一遍，当场改了四处（Opus 5.6 Max）：拉取只读还没处理的条目，索引加宽到五列，语句里用 `FORCE INDEX` 钉住；存档回退改成玩家换归属后头一次拉取时当场核对，存档比收件箱旧就报 `PlayerInboxCursorBehind`，由运维逐人补发，每小时一轮的定时对账连同两个配置项、五个指标、五条告警都删了；清空到期载荷时一次读库失败，不再让这个副本一直给不出停服排空证明，只有写失败才算；走不到的「归属号超前」判定连同它的指标标签删掉。存档回退现在怎么查，以 [player-inbox-service.md](player-inbox-service.md) §9.3 为准，索引见 §4.2、拉取见 §7.8，处置见 [player-inbox-runbook.md](../ops/player-inbox-runbook.md) §5、§10、§12（PROGRESS 2026-12-25「把本窗口交付过的代码再审一遍」条）。同一条里给 18 个告警补的「读的数停更了也报警」不属于数据覆盖与回退，不列进这份清单。都未生成、未编译、未运行，还没有第二人复核。
- 12-07 01:53 放仓库的固态盘第四次掉线，02:18 重启恢复。主会话重启后统一核对：服务端三个仓 `git fsck --full` 无错，四个仓的改动文件没有 0 字节、全零或 NUL。各窗口逐个比对后才写回，遇到重启后被别的窗口改过的文件都做了合并。

当天放仓库的那块固态盘掉线三次（08:04、08:43、10:02，都是重启才恢复）。恢复后核对过：仓库在 `main` @ `067cc18fe`，`git fsck --full` 无错误，四份结果文件与各窗口留在 C: 盘的副本逐字节一致。

## 4. 已排除（尝试推翻成功）



**第二波：**

- **§2.4 cpp-economy#0 预检到铸号之间被别的系统耗号**：从 `HasItemGuidsForDrops`（`player_battle.cpp:1764`）到 `AddItems`（`:877`）在 scene 单逻辑线程上同步执行，期间只有 AddCurrency（用 txlog 号段）、HP 与宠物回写、扣药，都不铸 item 号；收件箱、资产通道、商店、神秘商人插不进来。
- **`MaxNewInstancesFor` 上界不够**：主背包放不下时在 PlanEviction 就拒，早于铸号（`bag_system.cpp:665-689`）；不可堆叠按件计，多 config 求和，同 config 多行在 uint32 上饱和。
- **cpp-economy#1**：封禁判断在动账之前（`currency_system.cpp:135-150`）；解封后不补发是设计取舍。冻结期间 `PrepareBattle` 拒绝带 `PlayerFrozenComp` 的玩家（`player_battle.cpp:1187`），开不了下一局，不会覆盖 pending。
- **正常路径重复派发**：发件箱去重键 `{battle_id, player_id}`（`battle_room_manager.cpp:2190`），scene 侧账本判重，回执后 `DispatchStagedSettlement` 不再写 pending（`:2119-2125`）。
- **结算部分应用后崩溃重投**：账本与货币、背包、任务、宠物在同一次 Marshal（`player_database_loader.cpp:252-274`），同生共死。
- **神秘商人购买三步原子性与共享库存**：发物、扣钱、记名额同线程同步完成，三者同在 player_database 一行同次落盘；scene_manager 只写 Redis 读模型，没有跨服务扣减，不存在超卖或"扣了钱库存失败"。冻结闸（`IsCrossZoneFrozen`）与退出闸（`scene_handler.cpp:273`）都覆盖；时钟回拨与 Redis 键丢失都不会重置限购。
- **合服时玩家在线或有在途 DBTask**：P2~P6 在围栏之下检查场景节点、Kafka LAG、retry / processing / dead 队列、`player:save_pending` 64 桶、`lock:player`、`player:session`，任一不过即拒（`merge_run.go:279-292`、`preflight.go:832-924`）。先拷数据后改映射的顺序成立；copy 拷行对目标库已有行拒绝写入，撤销只删与源库逐字节相同的行。
- **login 账号目录写者不一致**：建角、入场自愈、外观修复、运维摘孤儿四个写者都先拿 `account_lock:create:{account}`，提交点用 Lua 核对令牌（`createplayerlogic.go:122`、`account_self_heal.go:43`、`player_class_backfill.go:114`、`admin/remove_players_from_accounts.go:100`）。**第一轮 §4「账号 blob 有两个写者不走建角锁」在当前代码里已不成立**，第三波 low 复核时据此关闭。
- **login kill switch 先产生副作用再拒绝**：拒绝点在 `resolveAccount`、账号锁和全部 Redis 写之前（`loginlogic.go:69-76`）。
- **login_session 新键跨账号继承**：带代次的连接只读 `{gate_instance_id}:{incarnation}` 键，不回落旧键（`loginsession.go:169-174`）；旧版 gate 兼容键属已登记的混版残余。
- **路由对账用旧映射盖新映射、双 leader**：leader 只写 Redis 副本，从不写库映射；发布按 rev set-if-newer（`shared/placement/route.go:350-359`）；库侧写全部带租约谓词。只按库补 Redis，不从 Redis 补库。
- **字段保护的 C1 延后造成旧盖新**：dual 下行内围栏判 writeOlder；C1b 不误拒合法存盘（两表盖同一戳、只升不降）；两表同 Kafka key 同分区；merge_zone 用 INSERT…SELECT 并校验两库列集合相等。`save_barrier_restore` 接受 `schema_gen` 后仍不会恢复旧屏障。

**第一波：**

- **data_service `LoadPlayerData` 同读**：指定字段时版本和字段在同一条 MGET 里读（`data_logic.go:144-166`）；已建索引时全量读在一段 Lua 里（`:186-212`）；SCAN 回退时版本变了就重读（`:362-366`）；一次 RPC 只解析一次 client。默认部署配了 DevRedis，`ClientForPlayer` 第一行直接返回（`router.go:495-498`），路由切换类问题今天走不到。
- **data-service#1 修复**：uint64 字段按整型解析，行值走 `json.Number`，`-player` 换号时一并改写匹配列，bundle 模式禁止 `-player`。修得对。
- **route_reconcile 的 leader 原语**（AdvanceReconcile / FreezeByLeader / ScanRoutesUpdatedSince）在仓库里没有调用方；unfreeze 与 leader 再冻结的竞态方向是 fail-closed，且未接线。freeze / unfreeze / rewarm 都是单步提交或原子 DEL，中途取消最多留下"冻结"。
- **go/db 世代门禁**：dual 只写标记、运行中不复查，Redis 丢键、首启、新建 zone 都不会让 dual 拒启或停机；legacy 拒启是有意的 fail-closed。
- **补投旧快照**：dual 行内围栏判 writeOlder 后只确认，不发布缓存、证据和 ACK；ACK 只升不降（`player_cache_publish.go:46`）。补投与在线新存盘并发时新版本赢。
- **终态误标**：MarkTerminal 要求 pending、outbox_version、任务版本三者相等，合法的当前版本标不上终态。
- **route_ready_gate**：缺省 `RequireRouteReady: false`；关闸时不取新消息，位点只按连续前缀提交。
- **barrierrestore**：只从 SQL 围栏取版本；Lua 原子校验父子缓存、证据、handoff 不存在、64 桶全空、屏障缺失或三字段相等、owner 未变且无 TTL；缺省 plan 只读，apply 要计划 SHA。不会用旧值盖新屏障。
- **task_result_notify**：只用于读回执的通知，写入是否提交只看屏障 ACK。
- **session_reconciler**：只改会话（整字节 CAS 转 DISCONNECTING，`session_reconciler.go:705`）和 gate 索引（字节守卫，SCARD==0 才 DEL），不碰 location、owner_epoch、handoff。
- **"持有者永不释放、只能等 600s"**：旧会话的清理与更新的会话不能并存（`session_cas.go:39-62`、`markofflinelogic.go:166-170`），不可达；代次 0 只在混版窗口。
- **C++ 收到释放时实体在加载、交接或退出中**：加载中和改派待确认判 `kSkipLocalHolder`（`player_lifecycle.cpp:5408`），交接中判 `kSkipHandoffInFlight`，退出中只合并原因；A1′ 只在落地后写，与 DestroyPlayer 在同一个函数里。
- **CAS 口径**：存盘 Lua 用 `owner ~= ARGV[2]` 严格相等（`redis_client.h:153`），与 `release_fence::Decide` 一致。
- **EnterScene / CreateScene 应答**：改成每次调用按值捕获 playerId 和关联号，回显值逐字段核对，实体重建后应答会被丢弃。
- **登录准入**：`loginSucceeded` 按会话代次核对，断线重连是新会话，没找到绕过方式。
- **dev yaml 的 `AllowUnsafeCrossNodeHandoff: true`**（`scene_manager_service.yaml:62`）会关掉整个修复；K8s ConfigMap 模板不写这个键，取代码缺省 false；已登记（事故报告 §7.2）。

## 5. 修复方向与最终状态

### 5.0 最终状态（2026-11-06 收口；以本表为准，下面「修复方向」原表保留作当时的建议与历史状态）

「已修」一律指已落码、**未编译、未测试**，待 Gemini 按 PROGRESS 对应条目的命令验证；没有一条有运行证据。「随迁移失效」指 10-30 映射直读 TiDB、10-31 玩家数据只存 TiDB 之后，问题所在的机制已删除（saveoutbox、go/db Kafka 补投、barrierrestore、routereconcile、login dataloader、Redis 存档与 pending 结算、改写式合服等），原问题不再可达。

| 编号 | 严重度 | 最终状态 | 依据 / 去向 |
|---|---|---|---|
| r2-gate#1 | low | 已修（10-19） | §5 原表；11-05 重判仍成立 |
| r2-db#1 / #2 / #3 | low | 随迁移失效 | go/db 补投与 saveoutbox 已删 |
| r2-sm#1 / #2 / #3 | low | 已修（10-19） | 11-05 重判仍成立 |
| r2-ds#1 | low | 已修（10-22） | 11-05 重判仍成立 |
| r2-ds#2 | low | 随迁移失效 | 本地两行围栏随存盘重构删除 |
| r2-battle#1 / #4 | medium / low | 随迁移失效 | 结算只走 match SQL + player_inbox，Redis pending 已删 |
| r2-battle#2 | low | 已修（「数据覆盖审计交接文档」会话） | 含独立评审 |
| r2-battle#3 | low | 已修（11-06） | PROGRESS「战斗结算两条」；评审 R7 修 2 处并补 4 条跟进 |
| r2-mz#1 / #2 | medium / low | 随迁移失效 | 合服改为别名合服（只写 `zone_merged_into`），copy 模式已删 |
| r2-ps#1 | medium | 随迁移失效（go/db 侧） | 台账门禁归混版本持久化会话（同 r2-ps#10） |
| r2-ps#2 / #5 / #8 / #9 | low | 已修 | #9 由混版本会话第 6 批 6c |
| r2-ps#3 / #4 | low | 随迁移失效 | 引导关闭标记与 outbox 恢复工具随 Redis 存档路径删除 |
| r2-ps#6 / #7 | low | 已修（11-05） | PROGRESS「C++ 货币与神秘商人三条小修」；评审 R1 无必修 |
| r2-ps#10 | low | 混版本持久化会话 | 生成器禁止换组 + 台账封存门禁 |
| r2-rr#1 ~ #4、r2-rr#5 | low；#5 medium | 随迁移失效 | 路由自动对账（routereconcile）与 saveoutbox 已删 |
| r2-mm#1 | low | 已修（11-05） | 改间隔不强制覆盖、轮次号单调、TTL ≥ 86400；评审 R4 无必修 |
| r2-lc#1 / #2 | medium | 已修（10-20～24） | 交接资格现为 `player:{id}:handoff_fence` |
| r2-login#1 | medium | 随迁移失效 | login dataloader 已删 |
| r2-guild#1 | medium | 已修（「数据覆盖审计交接文档」会话） | 含独立评审与人工释放 CLI |
| r2-match#1 | medium | 负责人 10-23 拍板 | 首发开全球匹配；相关 Redis 路径随迁移失效 |
| r2-mail#1 | low | 已修（11-05） | mailadmin 强制显式键；评审 R3 后又按 `TipVerdict` 统一结局口径 |
| r2-mail#2 | low | 已修（11-05～06） | 奖励写定过期、终态与告警；R3 修 2 处；过期前最后一投改为留 24h 可领 + 判重探询 |
| r2-dcc#1 | low | 已修（11-05） | 与原方向不同：guild 已改用 DB 0，不加参数；读不到报 `NOT CHECKED`。评审 R1 无必修 |
| r2-low#1 / #2 | low | 随迁移失效（代码部分） | 文档部分由第二轮过时文档清理改正 |
| r2-kc#1 | medium | 已修（11-06） | BoundConsumerGroup 跨代次存活；R5 修 1 处；告警改按分区位点停滞 |
| r2-v1#1 | medium | 已修 | 主路径「全球经济系统代码审核」会话；到期查 SQL 终局后有界续冻本会话（11-06，R7 评审） |
| r2-v1#2 | low | 已修（「全球经济系统代码审核」会话） | 跳过被封部分、其余 APPLIED、解封不补发 |
| r2-inbox#1 | low | 已收口（文档） | 收件箱手册写明关消费会停掉全球结算，处置步骤排除 Battle 域 |
| r2-equip#1 | low | 已修（11-06） | `expected_level` 乐观比较；R6 修 1 处并补 3 条跟进；幂等键由「重复请求去重处理」会话接 |
| r2-trade#1 | low | 已修（2026-11-12，批 T；11-20 独立评审修 1 处必修；未编译） | 退回腿带 `TX_AUCTION_RETURN`、scene 不判获取封禁；交付先买家、后卖家，买家那条被拒时整单自动退回，拍卖由出价退款；资产通道入账溢出改为在任何改动之前确定拒绝（§6「2026-11-12」）。11-20 评审：闸让交付阶段转人工的合同里卖家所得还压着，人工动作全被拒；已改为人工处置放过它、整单退回取代它、部分到账过的合同不许整单退回（§6「2026-11-20」）。同日可选项也做了：退回腿按托管者判（改绑后退给另一名角色照常过获取封禁，`escrow_owner_id`，要再跑一次 proto 生成）、整单退回改投当前一方、拍卖退款要求赢家一点没到货、货银对付定案。要先跑 proto 生成；Java 登记待做 |
| r2-ps#11 | medium（仅混版窗口） | 已修（2026-11-12，批 S，未编译；11-20 独立评审无必修） | 认领与未知行种都回可重试的 `SCHEMA_TOO_NEW`；zone-up 先发 go/db。§8.2「可选项（第 4 批）」没做（该节 11-12 定案不做），见 §6「2026-11-12」；评审可选 3 条 11-20 都已落码（退役行种回 INVALID、回滚清单、StatefulSet 滚动预算），见 §6「2026-11-20」；Java 不适用 |
| r2-doc#1 / #2 | low | 已修（2026-11-12，批 U，未编译；11-20 独立评审无必修） | 注释、日志文案与文档；`ReconcilePlayer` 改为翻页读完；收件箱空转的清理循环与两个配置项删除（Java 两项都登记待做）。评审发现收件箱设计等处还有清理循环的旧描述，负责人 11-20 定为现在改，已改完（文档与注释，见 PROGRESS 2026-11-20「数据覆写审计 r2 批 U 文档残留」）；其余 3 条可选（对账翻页只读判定列、流水机制与结果主题的说法）同日也已落码 |
| r2-craft#1 | medium | 已修（2026-11-27 三批代码写完，未编译、未运行，待 Gemini 验证） | 悬赏求书改走 go/trade 求购单（kind 7）：批 A trade 侧合同、批 C K8s 以 `-AssetOps on` 开通、批 B scene 旧揭榜整条退役 + 客户端切 trade；`skill-book-wanted-order-trade-escrow.md` §11 |
| r2-gw#1 | high | 已修（第 4 轮批 V，11-26；11-27 复核通过；11-30 补完整请求路径集成用例；未编译） | 开战入口只采信服务端推出的目标（`clientWarTargetHints`），追杀令接单资格收在 `BountyHuntable`，结算第 7 步锁内按本局事实再判；`guild-play-v2-implementation-plan.md` §1，用例 `go/guild/internal/logic/war_start_integration_test.go` |
| r2-gw#2 | high | 已修（批 V；同上） | 领赏、撕单退款与结单同一事务，到期原路退回，扣款失败置状态 6；同上 §2 |
| r2-gw#3 | medium | 已修（批 V；同上） | 结算按 leyline_id 升序点锁本区灵脉、比对快照，不符整笔重算（进程内至多 3 次）；同上 §3 |
| r2-gw#4 | low | 已修（批 V；同上） | 三处发号失败回 `ErrIDGenUnavailable`，不落墙钟；同上 §4 |
| r2-gw#5 | medium | 已修（第 4 轮修复时查出，11-27 落码并复核通过；未编译） | 入账进不了队记 `guild_war_credit_owed`、由循环用预发的 op_id 补插；同上 §7 |
| r2-gw#6 | medium | 已修（同上） | 结算与到期收尾按人过角色护栏：冻结的记待入账、已删除的不写；同上 §8 |
| r2-gw#7 | low | 已修（同上） | `guild_war_bounty` 加 `escrow_op_id` 索引，终态行保留 30 天后清理；同上 §9 |
| r2-gw#8 | low | 已修（同上） | 野外点选面板按 `BountyHuntable` 过滤，不露别帮「仅本帮可见」的单；同上 §10 |
| r2-tn#1 | high | 已修（批 W，11-26；11-27 复核通过；未编译） | 带附件的奖励拿到 `mail_id` 才落已领取，非 dev/test 档开着锦标赛而发件没装配启动即拒，match 接上 `mail-producer-match`；`season-team-tournament-v1.md` 第七节 |
| r2-tn#2 | medium | 已修（批 W；同上；复核时顺手补满箱提示透传，§7.7） | 邮件请求只由奖励行构造（`ExpireMs=0`、标题正文结算时冻结进行里），超长文案在配表构建时拒；同上 §7.3 |
| r2-tn#3 | 未定级（修复时查出） | 已修（「改名与内容安全第三轮」会话，部署契约钉住） | match 的 FriendRpc / ChatRpc / GuildRpc 进 K8s ConfigMap，三份准入名单加 match；`battle-jianghu-grudge-duel-phase1-implementation-plan.md`「K8s 上的跨服务接线」 |
| r2-jh#1 | medium | 已修（批 X，11-26 复核通过；11-27 资格预检判旧局未结清；11-30 过户不清待退标记、缺陷兜底计数告警；未编译） | 待退银两并入道具预留的 SQL 终局复核、别局未结清拒新备战、先入账再清标记；`battle-jianghu-grudge-duel-phase1-implementation-plan.md` 末节问题 1～6 |
| r2-jh#2 | medium（发件接线后可达） | 已修（批 W 的 match 侧 + 批 X 的 scene 侧） | 退费只留 scene 一条通道，match 删退费邮件与退费标记表；同上问题 3 |
| r2-jh#3 | low | 已修（11-26，§3.12 其余 9 条；未编译） | 一局一行、不裁剪的入账闸门 `match_grudge_applied` / `guild_jianghu_grudge_applied`；`battle-jianghu-grudge-duel-bounty-v1.md` §9 |
| r2-craft#2 | low | 已修（同上；两条新 tip，导表未跑） | 技能书书架上限 100 本，三处副作用前判；`skill-book-wanted-order-trade-escrow.md` §10 |
| r2-craft#3 | low（只在 `Sweep.Mode=delete` 时可达） | 已修（同上） | mail 判重收据 `mail_request_receipt`，清理不删；`mail-system.md` §2.4.1 |
| r2-craft#4 | low（只影响口碑展示） | 已修（同上） | 口碑离线回账用 Lua 原子取走再入账；`craft-proxy-reputation-digest-and-hot-ranking.md` §2.5 |
| r2-mall#1 | medium（门控，缺省不可达） | 已修（同上；11-27 补 trade 侧交付腿部分发放的出口） | 商城人工处置新增 RETRY_DELIVERY、RETURN_TO_SELLER 只认付款已撤销；trade `planPartial` 放开人民币寄售交付腿的缺口补发；`jubaozhai-market.md` §16.1 |
| r2-ops#1 | low | 已修（同上） | `table-bundle rollback` 不加 `-force` 时两目录必填并核对生效包；`config-table-hot-reload.md` §9 |
| r2-ops#2 | low | 已修（同上） | go/db 热关停把 `SavePlayer` 设为受保护方法；`rpc-kill-switch.md` §8.1 |
| r2-oa#1 | low（缺省不启用） | 已修（同上） | `Mode=enforce` 启动即拒，shadow 不变；`linearizable-owner-authority.md` §7 |
| r2-mall#2 | medium（门控，缺省不可达） | 已修（第 5 轮查找窗口当场改，12-04；两处残余 12-05 同一窗口补完）。12-07 独立复核成立、同意 medium，复核窗口按必修又改了五处（另一处是 r2-mall#4）；未编译、未运行，复核窗口改的还没有第二人复核 | `official_refund` 改成引擎不推进的停靠态，挂起全集加「前任主人的官方合同不算现任主人的挂起」，官方合同放开人工 `refund`（不加腿、不要求先改绑）；`jubaozhai-market.md` §15.7.2。12-05：人工动作 `close-as-is`（不发腿，按腿已有的结局结案；发放与付款对不上的结成核销终局 `official_written_off`，回执恒 MANUAL），停靠与就地结案的合同名下指令行标业务已消费；同上 §15.7.3。商城缺的「扣回人工单转退款」动作记 Java TODO。12-07 复核后：`official_refund` 不再停靠、每小时复查，改记 Cancelled 终局；`close-as-is` 的核销只剩「持有而付款已撤销」一种，商城用 `MARK_REVERSED` 结单；运维顺序同时更正；「扣回人工单转退款」不做成商城单方动作，改由 trade 在扣回回执里回 `REFUND_PENDING`、商城在回执事务里建退款待办（见 r2-mall#4）；同上 §15.7.4 |
| r2-mall#3 | low | 已修（同上）；12-07 复核成立、同意 low | 交付结局只由 trade 的合同定，商城只跟随：商城删 `CREATE_REFUND`，`MARK_DELIVERED` 只核销偶数修订号的扣回人工单，官方订单新增 `RETRY_DELIVERY`；同上，手册 `trade-commerce-quarantine-runbook.md` §4.2。12-07 复核后 `MARK_DELIVERED` 整个删掉（入口回 400）：限到偶数修订号之后它仍是不问 trade 的已交付结论 |
| r2-guild#2 | medium | 已修（同上）；12-07 复核成立、同意 medium，修法正确 | 预留事务在 guild 行锁之后查同帮同徽记的在途买断指令，有则回既有提示码 `kGuildAssetPending`；`fair-monetization-v2-asset-seams.md` §1。12-07 复核补了测试，钉住在途检查必须是普通读（加锁读会与终结的主键 CAS 反序成环），§1.2 补「代价与边界」 |
| r2-guild#3 | low | 已修（第 5 轮查找窗口，12-05）。12-07 复核成立、同意 low，按必修改成自动原额退回；未编译、未运行，复核窗口改的还没有第二人复核 | 解散事务把本帮在途的徽记买断截止提前（与未决捐献同一趟、按指令号升序），没扣的不再扣；已经扣到账的照常终结，记 `guild_asset_orphan_total{kind="emblem_unlock"}`、打 ERROR、人工补发灵石；同上 §1.4。12-07 复核后：已经扣到账的不再靠人工补，同一事务记欠款、自动原额退回（事务发件箱），告警组 `guild-asset.emblem-refund` 三条；同上 §1.4 |
| r2-gift#1 | medium（生产未接线，现在不可达） | 已改造（改造窗口 12-05 写完，12-07 补接线前置；生产仍未接线；未编译、未运行，还没有第二人复核）；它查出的「Battle 结算卡住注销」另一窗口 12-07 当天已改（未生成、未编译、未运行；[account-deletion.md](account-deletion.md) §6.2「已完赛、只等结算的一局」） | 礼单号用发号器永久 ID，扣灵石、周计数与待投递记录同一次存盘提交后才投递，结局未知不退款，退回走同一套；同上 §2。12-07：收件箱对已删角色答「角色已删除」，删角收尾保留去标识的收据，运维不许作废赠礼域；退款改由收件箱在确认「到账被拒」的同一事务里写发件行（事务发件箱），赠礼不挡注销；同上 §2.5，PROGRESS 2026-12-05、12-07 各条 |
| r2-jh#4 | low | 已修（第 5 轮查找窗口，12-04；proto 加了字段，要先跑协议生成）；12-07 复核成立、同意 low，补了英文错误文案与接线测试 | 成局提交点把双方队长的归属修订号冻结进 `JianghuDuelBattleContext`（字段 13、14），入账只认它，读与勾销用会话归属；`battle-jianghu-grudge-duel-bounty-v1.md` §9 |
| r2-ds#3 | low | 已修（同上；残余 1 12-05 补完）。12-07 复核成立、同意 low；必修 1 处由存盘链窗口改，复核窗口核过；未编译、未运行 | data_service 只投影存档里已提交的外观（请求带来的值只当触发）、写后复核；scene 的待同步条目不随实体销毁而删、载入时对一次账；`role-appearance-directory-projection.md`。12-05：登录侧按删除名单挡人之前先请 data_service 按存档投影、重读目录（§3.5）。12-07 复核后：投影先不加锁读，只有副本与存档不同才开写事务，读全在读名额内；写过之后失败回 `Aborted`，调用方据此升级重放；确定性失败不重试，重试日志节流；`UpdateRoleAppearanceRequest` 4～6 号字段改 `reserved`（要先跑协议生成） |
| r2-sm#4 | low | 已修；世界频道改派的同类复核与两处后续 12-05～12-07 同一窗口补完（未编译、未运行）。12-07 独立复核通过（`review-own-zone.json`，必修 0）；按复核建议补的三处改动 12-21 已在 CI 编译并跑过 Go 单测，**还没有第二人复核** | 本 zone 判死与整区下线在镜像、观察屏障、负载集、`death_at` 都放行之后再向 etcd 做线性一致读，还在册或读不到都不接管；`cross-zone-scene-travel.md` §11.6、`scene-owner-reentry-barrier.md` §3.5。12-05：世界频道按「属主已死」处理的五处放行前做同一道复核（§11.7）；读不到本 zone 注册表的副本不当领导者，连续 10 秒读不到让位（§11.8）。12-05～07：`fullSync` 读注册表加 2 秒期限，复核持续读不到告警 `SceneManagerRegistryRecheckFailing`，三节残余只留修不了的边界（§11.6「同批订正」）。12-07 复核之后：懒改派一个请求里同一属主只复核一次；被复核挡下的迁移计 `withheld`，不计失败；选主竞选结局不明与被 `Stop` 叫停时放锁（`go/shared/leader`，§11.8）；同批修了 login `pkg/locker` 的同类问题与登录账号锁的释放（`infra-reconnect-overview.md` §4.1 R8）。见 `docs/PROGRESS.md` 2026-12-07 后段条目 |
| r2-mall#4 | medium（门控，缺省不可达） | 已修（甲复核窗口，12-07；未编译、未运行，还没有第二人复核） | 付款有效、买家不持有、各腿都有结局的官方合同结 `official_refund`（Cancelled 终局），四个入口同一判据；扣回回执新增 `REFUND_PENDING`（只限偶数修订号），商城在同一事务里建退款待办、订单 8 → 5，之后这笔付款再被修订按退款待办处理；`jubaozhai-market.md` §15.7.4 |
| r2-lc#3 | low | 已修（分区推演尾巴卡「C++ 交接与释放粘合」，12-07；又按 r2-lc#6 全部改名；12-22 分区推演窗口用 Opus 5.6 Max 复核，没有必修；CI 已编译，C++ 单测还没跑过） | 分类只认确认脚本实际回的 0 / -1，契约外整数按应答错误有上限重发；删旧名别名与载入放弃补写（M7 退役）；`cross-zone-scene-travel.md`「2026-12-07 A2′ 结果码收口与 M7 退役」 |
| r2-lc#4 | low | 已修（同一尾巴卡，12-07；12-22 同上复核：候选固定、重放幂等都对，重试由谁驱动按 r2-lc#8 改了） | 恢复结果未知时保持冻结，重放已固定的同一候选，整数 0 不重发（12-22 起由 1s 冻结扫描重放，原为重挂 30s 看门狗）；`cross-zone-scene-travel.md`「2026-12-07 B4/B5 恢复结果未知重发」 |
| r2-lc#5 | low | 已修（分区推演窗口并回复核时查出并改，12-07；CI 已编译，C++ 单测还没跑过，还没有第二人复核） | 1s 冻结扫描按组件上固定的同一撤销候选重放 `kRevokeFenceLua`，回 0 记 `cancellationRefused` 停；`cross-zone-scene-travel.md`「2026-12-07 撤销结果未知重放」；12-08 补两条 ECS 级用例 `LifecycleCoroutineTest.TravelAbort*`（假 Redis 夹具：结果未知只由冻结扫描逐字节重放、回 1 原地解冻，回 0 停止重放） |
| r2-lc#6 | low | 已修（同上） | A2′ 相关代码、结果名、计数、日志与单测统一改为 FenceConfirm / fence_confirm_*；拒绝入场拆成通用的 `RefusePendingEntry` 与只给资格核对用的 `RefuseEntryOnFenceConfirm`；`cross-zone-scene-travel.md`「2026-12-07 A2′ 改名」（新旧名对照表）、runbook Changelog |
| r2-doc#3 | low | 已修（C++ 尾巴卡，12-07；并回时补了四份文档的同类注；12-08 尾巴卡第二轮又改了两份 Redis 脚本清单） | `enter-scene-zone-routing.md` 标记来源表按现行代码改写并加更正段；其余文档按日期加注、原文保留；`redis-player-store-cluster.md` 的 10-22 盘点条与 `shared-redis-split-by-purpose.md` 的存盘屏障脚本、三键 Lua 两行加 2026-12-08 更正 |
| r2-doc#4 | low | 已修（分区推演尾巴卡「Go 认领、发号与写者名册」，12-07；只改注释、文案、测试失败信息与文档，行为不变；未编译、未运行） | `player-data-tidb-scaling-plan.md` §6.4 改成 18 个种类，补「新增一个种类怎么登记」 |
| r2-doc#5 | low | 已修（同上） | `writer-roster-exhaustion-20261106.md` 两处改成 GitHub 地址 |
| r2-conn#1 | low | 已修（分区推演尾巴卡「连接与会话层」，12-07；12-22 分区推演窗口用 Opus 5.6 Max 复核，没有必修；CI 已编译，C++ 单测还没跑过） | scene 登记成功后关掉同一对端 uuid 的旧入站连接（`TakeOverInboundConnection`，先例 MQTT 3.1.1 [MQTT-3.1.4-2]）；`muduo-rpc-channel.md` §22；Java 仓 `PARITY.md` 已登记 |
| r2-lc#7 | low | 已修（C++ 尾巴卡第二轮，12-08；12-22 分区推演窗口用 Opus 5.6 Max 复核，没有必修；CI 已编译，C++ 单测还没跑过，Go 金样 12-21 在 CI 跑过） | 取证脚本在原件已被别人取代时在任何写之前回 {owner_epoch, location}，按 owner_epoch 判（已前进归「已放行」一族，同代被取代经恢复脚本必回 0、不解冻）；删别名 `kLuaJudgeTravelOutcome`、契约注释按实际脚本重写、应答只认 owner_epoch 为字符串；C++ 用例 `TravelOwnership.JudgeLeavesASupersededQualificationUntouched`、Go 子用例 `superseded_holder_returns_readings_without_any_write`；`cross-zone-scene-travel.md`「2026-12-08 取证脚本：原件已被取代只回读数」、runbook H1c 更正；Java 版不适用（交接是一笔 MySQL 交出事务，没有取证脚本） |
| r2-ops#3 | low | 已修（Go 尾巴卡第二轮，12-08；12-22 同上复核，没有必修；脚本还没实跑） | `stress_round19.ps1` 按键的字节序分四段删、跳开 `/id_issuer/` 与 `/id_registry/`，删完再列一遍核对；发号器手册 §1、`stress-testing.md` 第 6 条、AGENTS §6 摘要同步；`player-data-tidb-scaling-plan.md` §6.4「清环境时发号水位怎么处理」记了定的做法与三种没选的做法；Java 仓 `PARITY.md` 已登记待核 |
| r2-ds#4 | low | 已修（同上；只改名、行为不变；Go 单测 12-21 在 CI 跑过） | `IdSegmentStore` 改名 `IdSegmentSource`（与既有错误码 `ErrCodeIdSegmentSourceError` 一致），`MissingStores` 缺失名改为 `id_issuer`；单测期望清单同步；Java 仓 `PARITY.md` 同一节已登记 |
| r2-lc#8 | low | 已修（分区推演窗口，12-22；未编译、未运行，还没有第二人复核） | 没有结果就在交接组件上记下「还欠一次核实」（`verifyRetryReason`），由 1s 冻结扫描按同一候选重做，直到有结论或 70s 上限；计数 `verify_rearmed` 改名 `verify_deferred`；`static_assert` 钉住上限前至少来得及重做一次；`cross-zone-scene-travel.md`「2026-12-22 核实没有结果改由冻结扫描重做」，runbook B3b / F2 / F3 / H1a / H1c 期望同步 |
| r2-lc#9 | low | 已修（同上） | `BeginTravelHandoff` 见撤销候选已固定就返回，只等撤销确认后原地解冻；`cross-zone-scene-travel.md`「2026-12-22 已在中止的交接不再发布标记」 |

**本轮新增或转入、已修**（不在上表的编号体系里，详见 PROGRESS 同日条目）：cpp-economy#2 临时格满即拒并可取回；handover-single-writer-v#1 的 scene_manager 侧（判死释放比三列并复核注册表）；第一轮 §4 第 2（新路径：存盘最终被拒的计数、指标与告警）、5、7（下游：GM 回收计划、guild 与 GM 回收的人工终结改以已提交账本为证据）、9、18、19、20、21 条（各条修复说明写回第一轮文档 §4）；一致性保证图 §6.2 第 10 条（角色名「预留 → 绑定」）；多集群 PITR 后建角残留的核账与修复工具。

**2026-11-19 独立评审（11-12 残余收口六批与客户端；S / T / U 见上表与 §6「2026-11-20」）**：3 条必修已改，未编译。排空框架：组在分区上从没提交过时，收尾核对不再按组内位点结清交还与恢复票据（原来会给保留期丢掉的记录背书）。账号目录：核账工具收孤儿名字前先看 ref，有 ACTIVE 的 ref 就只报告（原来没有路由行时跳过这条证据，多集群恢复点错开时会删掉已提交角色的名字）。网关：压测种子改已有区服时版本加一。其余是据建议收的小改与文档，见 §6「2026-11-19」与 PROGRESS 2026-11-19 标题以「评审修正·」开头的六条。

**转出的三项（2026-11-26 核对：都已落码，未编译）**：
- match 不可用跨过截止 + 60s 会把已打完的局 ABORT（low）：「数据覆盖审计交接文档」会话的「到期 ABORT 前先问 battle」批，已随全球终局收尾批 B5 落码（PROGRESS 2026-11-11）；硬上限与 scene 侧 15 分钟续冻上限一起定，ABORT 最晚约在截止 + 14.2 分钟，`TerminalOutcomeExpected` 与到期判据收成同一个函数。
- 第一轮第 12 条评级来源停写后结果消费卡到 HOLD：「全服匹配方案讨论」会话的全服匹配第四批已落码（PROGRESS 2026-11-06），口径为评分照记、跳过投榜、不阻塞消费。
- match 个人结算首投积压的告警：「Match 发件箱积压时结算延迟」会话已落码（`deploy/k8s/match-outcome-outbox-alerts.yaml`）。

**原留到 2026-11-12 周额度重置之后的两件，11-10 都已做**（当时周额度只用了 2%，不必等）：
- 换视角查找第 2、3 轮：见 §3.10、§3.11。第 3 轮仍有新发现，按 3 轮上限停止，新增编号见上表末 4 行。
- Java 商城付款金额或币种与订单不符：另一会话已修（未编译），见 PROGRESS 2026-11-10「数据审计遗留·商城付款金额或币种不符」与「评审修正·商城付款金额或币种不符」。Java 独立仓同类问题已登记 `PARITY.md` 待做。

### 5.1 修复方向（当时的建议与状态，保留作历史；最终状态见 §5.0）

| 编号 | 修复方向 |
|---|---|
| r2-gate#1 | LeaveGame 回包成功时再执行一次 `ResetSceneRoute`，`loginGenerationAtReset` 取回包携带的 login 侧当前代次；或在 lane 里有在途或排队的 EnterGame 时延后钩子或拒绝这次 LeaveGame。**已修（2026-10-19，Claude，复核成立，未编译，待 Gemini）**：两种建议都没用。回包是客户端可见的 `LoginEmptyResponse`，带代次就要改客户端契约；只看 lane 盖不住 login 后台链，因为 EnterGame 的回包早于 Bind 发出。改为只改 gate：login 只在处理 EnterGame 时发 Bind，所以重置之后、本连接下一次 EnterGame 收包之前到达的 Bind / 路由一律丢弃（Bind 入口新增过滤）。之后按被离开的那条链认旧链：角色加代次，代次随丢弃抬高，另加「比会话已见过的更新登录旧」一条。残余：旧链的 Bind 与路由都晚于下一次 EnterGame 收包、又早于新登录任何事件时认不出。回归用例 `cpp/tests/routing_identity_test/routing_identity_test.cpp` `SceneRouteEntry.OldChainBindArrivingAfterLeaveGameIsDroppedAndNeverReplayed` 等 5 条；说明见 [location-release-binding.md](location-release-binding.md) §3.5「旧链的 Bind 晚于 LeaveGame 到达」与 §14。Java 版：不适用，结构上不可达（2026-10-19 只读核对 Java HEAD `0e4a613`，未改代码）。Java 的绑定只随同一会话 EnterGame 的 login 同步应答下发，gate 按会话串行调 login，LeaveGame 排在 EnterGame 应答之后，没有异步 Bind 或路由事件；超时的迟到应答由 Dubbo 丢弃。迟到的 scene 帧按 (节点, 链路代次, 玩家, epoch) 被丢弃，加载中离开会取消进场。Java 没有待做项，`PARITY.md` 不登记；推导见 [location-release-binding.md](location-release-binding.md) §14.4 |
| r2-db#1 | broker 确认之后才计数（失败回退计数），或发布失败时整拍暂停认领。**已修（2026-10-19，Claude，复核成立，未编译，待 Gemini）**：两种都做。认领不再计次，两条任务都经 broker 确认后才由 `confirmAttemptScript` 按版本加计数 CAS 计一次；发布失败不计，并让补投器暂停 `RetryAfter`；意图本身不合法仍计次。回归用例 `go/db/internal/saveoutbox/replay_r2_regression_test.go`；说明见 [db-write-fencing-mysql.md](db-write-fencing-mysql.md) 文末「2026-10-19 第二轮审计修复」。Java 版不适用：不经 Kafka / go/db 落库，没有补投器 |
| r2-sm#3 | LeaveScene 只认带 etcd 正面死亡证据的 `playerLocationOwnerDead`。**已修（2026-10-19，Claude，复核成立，未编译，待 Gemini）**：照此修。`judgeHolderRelease` 只用 `playerLocationOwnerDead`，真正下线的 zone 在 etcd 里已注销，照样立刻删；拿不准的落到 600s 上限。EnterScene 陈旧位置判定里的 `playerLocationOwnerGone` 不在本批，登记备查；**同日另批复核成立并已修（未编译、未测试，待 Gemini）**：改为先要 etcd 注册表里该 zone 已无任何节点的正面证据，合服后源区照常放行，见 [location-release-binding.md](location-release-binding.md) §14.5。回归用例 `go/scene_manager/internal/logic/leave_release_test.go` `TestLeaveScene_MissingLoadSetIsNotOwnerDead`、`TestLeaveScene_OwnerGoneFromRegistryDeletes`；说明见 [location-release-binding.md](location-release-binding.md) §3.1、§14。Java 版不适用：没有 scene_manager LeaveScene 释放判定 |
| r2-sm#1 | forced / released 指标与 ERROR 只在 `outcome==deleted` 之后记。**已修（2026-10-19，Claude，复核成立，未编译，待 Gemini）**：照此修。返回 0 / -1 时只打 INFO，不计判定、不打 forced ERROR；等待类照旧每次回拒都计。回归用例 `TestLeaveScene_ReleaseVerdictCountedOnlyWhenDeleted`（forced→superseded、released→already_gone）；说明见 [location-release-binding.md](location-release-binding.md) §3.2、§14。Java 版不适用 |
| r2-sm#2 | 等待计时改用 Redis 侧时间，例如带过期的计时键。**已修（2026-10-19，Claude，复核成立，未编译，待 Gemini）**：读值、比 scope、登记和求差合进一段 Lua（`luaNoteLeaveReleaseWait`），时钟取 Redis `TIME`，不再读任何副本的墙钟；键名、值格式与 TTL 不变。Redis 时钟回拨时钳 0，只会多等。回归用例 `TestLeaveScene_WaitTimerUsesRedisClockNotReplicaClock`、`TestNoteLeaveReleaseWait_UsesRedisClock`；说明见 [location-release-binding.md](location-release-binding.md) §3.6「时钟语义」、§14。Java 版不适用 |
| r2-db#2 | 降级步骤加"该 zone 的 topic 积压为 0"；或 legacy 收到带 (owner_epoch, save_seq) 的两表写时按冲突停机。**延后（2026-10-19）**：只在 dual→legacy 降级或混跑窗口出现。按 [db-write-fencing-mysql.md](db-write-fencing-mysql.md) 文末「上线状态」，项目尚未上线，没有可降级或混跑的旧部署，上线前不阻塞，本批不改代码。上线后若要降级，先按本行补 §8.6 的「topic 积压为 0」步骤。Java 版不适用 |
| r2-db#3 | 戳超过 now+窗口视为非法并截断；或改用 Redis TIME 打戳。**已修（2026-10-19，Claude，复核成立，未编译，待 Gemini）**：取前者。在途戳改为最后一次写入为准，认领时超过 now+`InflightWindow` 或格式不对的戳截掉，单个未来戳的推迟上限为两个窗口。没用 Redis TIME，理由是调度分数用 go/db 时钟，换钟只会把偏差转移到 Redis 与 go/db 之间。「C++ 写新版本不清戳」维持现状：戳按玩家表示有重试链在途，截断后影响有上界。回归用例与说明同 r2-db#1。Java 版不适用 |
| r2-ds#1 | 任一侧身份取不到时 fail-closed，除非显式加 flag；TiDB 改用可取到的集群身份，或要求目标库带本地环境标记。**已修（2026-10-22，Claude，复核成立，未编译，待 Gemini）**：取「本地标记」。每个写目标都要证明不是导出来源：两侧身份都取得到且不同 → 目标带本地标记（库为 `debug_import_local_target` 表，Redis 为 `debug_import:local_target`）→ 显式 `-allow-unverified-target-identity` 并逐个打 WARNING；都没有就拒绝，身份相同一律拒绝。TiDB 一律按身份未知（集群级身份未核实，不猜）；评审补严：Redis 的 run_id 只标识进程，HA 切主后会变，不再算证明；MySQL 按 zone 库 / 全局库角色配对比对；`player` / `playerdb` 旧模式同样要求标记。判定在 `go/data_service/cmd/debug_import/target_identity.go`，手册 `docs/ops/online-debug-data-fetch.md` §4、§7。Java 版：TiDB 闸已有等价，Redis 侧仍用 run_id，Java 待做，已登记 PARITY |
| r2-ds#2 | E 取 max(线上, 本地 owner, 本地两行围栏, 本地屏障令牌)+1；或本地行围栏大于 owner 时拒绝导入。**已修（2026-10-22，Claude，部分成立，未编译，待 Gemini）**：本地两行围栏已由 `7d9208237` 并进公式；本次补本地屏障令牌（pending / 两表 ACK / outbox_version），并在本地痕迹高于本地 owner 时拒绝导入（FLUSHALL 后 Kafka 残留 DBTask 的代次可能 ≥ max+1，单靠抬高 E 盖不住）。§3.5 疑点「debug_import 不拿账号锁整块写回 `account:{account}`」**不成立**：该键只在 debug_fetch 只读导出，导入只经 `directory.ImportRole` 与 login 建角同一个 `createRole` 事务（账号行 `FOR UPDATE`、只写本 player_id 一行）。Java 版不适用（owner_epoch 在 SQL 行里，无 Redis owner 与 write-behind） |
| r2-battle#1 | ResultCommit 按成员记落库结果，后续轮次只重写没确认的成员；落库脚本改成与 `kStorePendingSettlementIfLockMatchScript` 同一纪律，`battle:lock:{player}==battle_id` 才写，锁不在或属于别的局按"该成员已收尾"计成功（销账与删锁在同一条 Lua 里，销账之后的重写必然看到锁不在）。补单测：第 1 轮部分失败、期间对 A 销账，第 2 轮之后 A 的 pending 必须不存在。全球匹配开通前必修。**已修（2026-10-19 落码，10-22、10-23 两轮评审跟进；Claude，复核成立，未编译，待 Gemini）**：(1) 照做，`ResultCommit` 按成员记结论、重试只写没落定的成员；(2) **没有采用纯锁纪律**：锁 TTL=deadline+60s、续期 fire-and-forget，落库前可能合法缺席，「锁不在=已收尾」会静默丢合法结算。改用本局落库标记 `battle:settlement:staged:{battle_id}` 判重（标记与 pending 同一条 Lua 写下，销账脚本不碰它，已落定成员返回 2 不重写）；锁属别局返回 3 不写；10-23 评审补槽位守卫：锁不在而 `pending:id` 属于别的局时同样返回 3，防旧局覆盖新局。真 Redis 回归 `PendingSettlementContract.ConfirmedStagingRetryNeverRevivesAcknowledgedPending`、`ConfirmedStagingWithoutLockNeverOverwritesAnotherBattlesPending` 等。残余：低频阶段落定的局对在线成员需 cross-service-assets#1（另一会话修 player_battle.cpp 在线无组件分支）落地后才闭合。说明见 [cross-zone-matchmaking.md](cross-zone-matchmaking.md) §13.6。Java：确认模式落库本身待做，已并入 PARITY §2.4 行 |
| r2-mz#1 | 前向 copy 合服不删 `save_barrier`（两表逐字节拷贝、带行内围栏，原 pending / ACK 对 dst 行仍成立），只删父缓存、子缓存与资产证据；撤销保留删除，但 runbook §10.1 补"保持维护闸 → `save_barrier_restore` 重建 → 再开服"，并让恢复工具接受"无落点记录且 home==zone"的玩家；`-verify-merged` 断言 owner≠0 的清单玩家屏障存在且与两表 ACK 同版。首次 copy 合服前必修。**已修（2026-10-20，2026-10-22 评审跟进；Claude，复核成立，未编译，待 Gemini）**：照此修。前向 copy 改调 `invalidatePlayerCachesKeepBarrier`，撤销仍删；`save_barrier_restore` 新增只在 plan 生效、计入计划 SHA 的 `-allow-home-fallback`（同实例时写屏障的同一段 Lua 原子复核落点记录仍不存在）；runbook §5、§8 Step 5、§10.1 同步。评审跟进：10-22 起 login 冷加载会按 `savebarrier.Reconcile` 采纳 SQL（V2 / V7），`verify:save_barrier` 改为照它预判，分 info / warn / block 三档，`barrier_missing` 按行状态拆分（无 SQL 行即 r2-login#1、零围栏需 `-allow-legacy`），新增共享判定样例表 `go/shared/savebarrier/testdata/merge_copy_cold_load_cases.json` 由 merge_zone 与 login 两侧单测各跑一遍；保留屏障的真正价值改写为「目标库行比 ACK 旧时判 SQLBehind 拒绝，而不是被静默采纳」。残余：每个 auditor 30s 预算在 `runAuditMode`（D1 维护），大清单可能报 INFRA（fail-closed）。说明见 [db-write-fencing-mysql.md](db-write-fencing-mysql.md) 文末 2026-10-20 / 10-22 附注。Java 版不适用（无 Redis 父快照屏障，合服作业随 7.3 待做） |
| r2-ps#1 | 首次上线前把 `proto/persist_schema_gen.txt` 切到 `state=active`，写进 `docs/ops/release-checklist.md`；或让生成器在 bootstrap 状态下遇到新增字段时失败。纵深防御：在世代号之外再带持久字段集合指纹，世代相同、指纹不同时延后或失败。**已修（文档门禁，2026-10-20，Claude；与混版本会话商定只改文档）**：没有现在就切 `active`（切换时机由负责人在首次上线、关闭引导期之后决定，设计 §13 已拍板），也没有让生成器在 bootstrap 下失败（会阻断上线前的正常开发）。改为两道人工门禁：[release-checklist.md](../ops/release-checklist.md) 新增 §6.2「首次上线后：关闭持久 schema 引导期，台账切到 `active`」，§2.1 ⑦ 加发布前台账比对（有新增字段行而仍是 `bootstrap` 就停止发布）；[mixed-version-persist-field-protection.md](mixed-version-persist-field-protection.md) §8.1 追加第 6 条说明「同为世代 1 的两个二进制字段集合可以不同」。**机器门禁仍待办**（字段集合指纹，或发布预检比对线上与待发布台账）。只改文档，无需 Gemini 验证。Java 版不适用：Java 无 go/db 列写与世代台账（混版本设计 §11），PARITY 不登记。**严重度裁决（2026-10-24，主会话）：medium。** 后果是上线后滚动发布时静默丢新列、可能重复发放限购或幂等账本，按"默认可达的丢资产"口径本应 high，只在混版窗口出现降一级；现在由发布清单人工挡住，机器门禁未落地前不降为 low。同根因的"主干并发发号"另列 r2-ps#10 **机器门禁已落码(2026-11-05,未编译,待 Gemini 验证)**:发布前封存台账(`dev_tools.ps1 -Command persist-schema-seal` 追加 `sealed=` 行),生成器每次核对已封存世代的字段集合不变,引导期再加字段直接失败;发布预检 `release.persist_schema.sealed` 要求封存到最大世代。见 mixed-version-persist-field-protection.md §3.1「封存」;运行期指纹未做,理由见同文 §13 第 11 条。 |
| r2-battle#2 | 停机路径对没落完库的房间补发一轮落库并有界等待；或在 §13.6 明确接受同局成员不对称，并按 battle_id 给出对账或告警口径。**已修（2026-10-23，Claude，复核成立，未编译，待 Gemini；独立评审因周额度推迟）**：工作区并行 v1 终局接缝轨道（全球局只发 v1；match 单事务 COMPLETE + 发件箱；截止后 `abortTerminalTx` 原子 ABORT）已让「A 已领奖、B 永不结算」不可达；本批补优雅停机有界补提交：`AbortAllRooms` 对已冻结终局、未拿到 SQL 决定的房间续发 `CommitBattleOutcome`，`Node::SetShutdownDrainComplete` 有界等待，停止闸移到 `SetBeforeTeardown`，仍未落定的局打 `metric=battle_sql_outcome_unflushed_at_shutdown`；崩溃路径由 match 发件箱补完或截止后 ABORT。**前提**：并行 v1 轨道必须整批验收、整批提交，否则退回 HEAD 形态。残余：停机时还在打的局整局作废；battle 仍接受 protocol-0 全球 Create（match 已不发，未改）；停止闸移位与 v1 轨道验收探针口径冲突，待裁决。说明见 [cross-zone-matchmaking.md](cross-zone-matchmaking.md) §13.6「2026-10-23 修复」。Java 待做，已登记 PARITY。**2026-11-05~06 独立评审与修正（Claude，未编译，待 Gemini）**：两个视角评审 battle 侧没有必修项，确认「最终可靠发出 / 原子判作废」只有两种终态、停止闸后无副作用、排空有界；但发现终局协议里一条可达的永久卡死（Create 原件 `CreatedAtMs` 取 match 本机时钟、成局 `created_ms` 取 TiDB 时钟，本机慢于 TiDB 时原件落库后永远不可裁决），已在落库前用同一判据拦下。同批：终局提交先复读既有终局再判冲突、去掉跨主机结束时刻比较、到期作废按 battle_id 分车道随副本扩展、作废共用 `commitAbortTx` 并计数、可证明未建房的局提前作废；battle 侧补提交只在真正发出后推后、每拍有上限，补 C++ 回归覆盖提前作废依赖的四条行为；更正「battle 仍接受 protocol-0 Create」「停机编排无单测接缝」两条过时残余（前者 battle 已拒，后者已有接缝并补测）。截止作废前先问 battle、ReadyAfter 分片另批处理。详见 PROGRESS「2026-11-10 Claude：r2-battle#2 / r2-guild#1 独立评审与修正」。**收尾批 B5（2026-11-06~11，Claude，未编译，待 Gemini）**：截止 ABORT 前先向原 battle 取证，只有「没有房间」或「原进程已不在」（查询失败、TCP 拨号被当场拒绝、已同步镜像里不在册）才作废，否则等到硬上限（截止 + 宽限 + 10 分钟，看到房间还在再给 2 分钟）；match 可用时最晚约截止 + 14.2 分钟，早于 scene 续冻上限。「哪些局会有终局」收成一个判据 `autoTerminalOriginal`，scene 冻结到期查询共用；ReadyAfter 按 player_id 分片；过截止的非 v1 成局不再续租。评审与独立核验共 1 必修、11 建议修已处理。详见 PROGRESS「2026-11-11 Claude：go/match 全球局终局协议收尾批 B5 落码与第一轮评审修正」与「B5 第二轮评审修正」 |
| r2-battle#3 | 预检判出不足时调用号段客户端的续段入口（例如新增 `RequestTopUp(needed)`，没有下一段、没有在途或退避时立即取段）；资产通道 `ApplyCredit` 预检同改 |
| r2-battle#4 | 落库轮次设上限，到上限按"终局未知"保留房间并打告警指标或转人工；不要"放弃落库直接发结果"，那会退回原缺陷。**已修（2026-10-19 落码，10-22 评审改进；Claude，未编译，待 Gemini）**：快 24 轮（1→30s）后每 5 分钟低频重试，6 小时总跨度兜底（与 24h 落库标记 TTL 保持 4 倍余量，static_assert），用尽后保留房间、不发结果；滞留房间每 60s 报 `metric=battle_personal_settlement_staging_exhausted_rooms`（含 sql_unconfirmed / placeholder 两类），处置为排空三步（`mmorpg.io/drain` → 等其余房间结束 → 删 gs）。说明见 [cross-zone-matchmaking.md](cross-zone-matchmaking.md) §13.6「2026-10-22 修复」 |
| r2-ps#2 | 收件箱执行器在调用 `AttachDebt` 前先查同币种已有欠款是否带未知字段，带则 Deferred；或 `AttachDebt` 返回专用码、由 `FromTip` 映射成 kDefer。另需区分"新版本字段"与"已退役字段残留"，否则字段退役后守卫永久误拒 |
| r2-ps#3 | 把引导关闭事实持久化到不随 zone Redis 丢失的地方（etcd、zone 配置或 SQL 元数据表），任一来源为 closed 即 closed；告警加各 Pod 不一致规则；更正注释与 README:2396 |
| r2-ps#4 | 提供单玩家恢复工具：确认写方已下线后，按 task_id 豁免 C0 或丢弃该版本，并原子地把屏障 pending 回退到 SQL 已提交版本、清理 `outbox_*` 与该玩家的索引条目；关闭引导期前扫描待补投索引、重试队列与死信里的未盖戳任务；更正设计 :346、:370 |
| r2-ps#5 | `bag_system.cpp:647-648` 与 `player_equip.cpp:442` 改用 `IsIndependentInstance`，让头注释所说的"三处共用"成立 |
| r2-mz#2 | runbook §5.1、§11 改为：copy 模式下只有 `merge-zone-storage-audit -MergeAuditStorage <src>` 判可退役，源区库才能归档；合服结束时 `placed_skipped>0` 且有记录指向 src 时打印显式警告并写进清单 |
| r2-rr#1 | cvm 只推进到本轮最早未决行的 `updated_at_ms` 之前，或把未决 id 落库；换届后有未决记录时先复读再信任标记；增量出现未决时按策略撤标记 |
| r2-rr#2 | Arm=false 的追平起点改为 `satSub(min(水位键水位, cvm), lookback)`，或身份变化时一律从 0 全量 |
| r2-rr#3 | 检测到三键清空或水位键缺席的那一拍，先经 `AdvanceReconcile` 把 `cache_verified_ms` 写成 0，再 SET NX 水位键；或 Arm=false 下 VI 为空时暂不 SET NX，等全量追平完成再写。补用例：清空 → 追平中途换届或推送报错 → 下一拍起点仍为 0 |
| r2-rr#4 | `MirrorMergedInto` 对 SET NX 成功的键再复读一次库，库里已无此行就按刚写的完整值 CAD 撤掉；或由 leader 对"库里没有、值为本方案编码"的镜像做受控删除 |
| r2-mm#1 | 间隔不一致且旧轮仍在停留期内时，scene_manager 不强制覆盖，等旧轮结束再写新轮；或玩家记录按轮次保留最近 2~3 轮，`RecordPurchase` 不再整份清空。Java 版实现时一并规避 |
| r2-lc#1 / r2-lc#2 | 在存储侧用围栏令牌拒绝迟到的旧标记写，不依赖连接顺序或墙钟。**已修（2026-10-20～24，未编译、未测试，待 Gemini）**：围栏主体由其他会话随 `9d2784fbf` / `526d0895f` / `693781d90` 提交，做法是每玩家永久资格 `save_barrier.handoff_fence`（E\|S\|N\|A\|K\|T）。发布、A1′、A2′ 放弃补写、疏散改派、改派补写只消费缓存的原资格做 CAS；取证在同一原子步骤把资格撤成 R，恢复为新资格后才解冻；同节点重载按 prior 做 CAS 并原子清标记。本会话复核成立，在其上补了：会话结束凭证改为按观察到的原件做带围栏的 CAS（评审必修项，原先"一律拒发"会让 location 永不释放）；Go 与 C++ 回归，Go 按 Redis 实际执行顺序重放两种迟到序列，C++ 用两条真实连接、旧帧最后才发出；去掉代码与文档里"依赖同连接 FIFO"的说法。说明见 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) 文末写入口对照节、[location-release-binding.md](location-release-binding.md)、[shared-redis-split-by-purpose.md](shared-redis-split-by-purpose.md) §20.6。残余：Redis 自身回退丢掉已确认的资格写（归 zone Redis 回退防护）；围栏脚本 KEYS 跨 hash tag，上 Cluster 前要改形。Java 版不适用：Java 交接是一笔 MySQL 交出事务，没有这条标记链。持有节点在 location 记的 E 下从未登记成功、拿不出资格（`no_qualification`）的活性残余，2026-10-30 已按 [location-release-binding.md](location-release-binding.md) §17 落码收口（scene_manager 带围栏撤销，未编译、未测试，见 §17.9）。*2026-12-07 补注：①「围栏脚本 KEYS 跨 hash tag」一条已随玩家域上 Cluster 收掉——owner_epoch / handoff_fence / handoff / location 都是 `player:{<pid>}:…`（[redis-player-store-cluster.md](redis-player-store-cluster.md) §5.2）；② A2′ 放弃补写已随 M7 退役，A2′ 是只读的载入前资格核对（代码名 FenceConfirm，r2-lc#3、r2-lc#6）；③ 发布脚本现名 `kPublishMarkDirectLua`，前置条件改为冻结快照存盘明确提交（[player-save-direct-commit.md](player-save-direct-commit.md) §6）；④ 交接中止的撤销结果未知时由 1s 冻结扫描重放同一候选（r2-lc#5）。* |
| r2-login#1 | login 在"无 pending、owner≠0"时不信父键、走 SQL 核验；SQL 两行为空且父键是建角种子或缺失时，按"铸过 owner、从未存过盘"的新号放行。**已修（2026-10-23，「设计 zone Redis 回退时的存档防护」会话，未编译、未测试，待 Gemini）**：`go/login/internal/logic/pkg/dataloader/parent_commit_barrier.go` 新增快照字段 `unsavedNewPlayer`，历史缺口一律走 SQL 核验；SQL 有非零围栏时按 `savebarrier.Reconcile` 判定（同版本采纳 SQL，版本不同可重试拒绝，ACK 高于 SQL 时 fail-closed）。用例在 `parent_load_identity_test.go`。说明见 [zone-redis-regression-guard-20261022.md](zone-redis-regression-guard-20261022.md) §4.1。恢复工具对没有 SQL 行的玩家仍拒绝，登录侧放行后不再需要它 |
| r2-guild#1 | 给 formation=4 且确认无结果的局一条可证明的终局：match 在确认战斗已不存在时把编队迁到"已开局但作废"的终态并签进取消回执，guild 据此终结 launch；或 battle 停机作废时对带活动上下文的房间落一份作废结果。另补带审计的人工释放 CLI，更正 `06-activities.md` §6.21 的 R1 / R2。**归「数据覆盖审计交接文档」会话修**（与 social-match-battle#0、r2-battle#2 同一批文件），修复状态以该会话在本表的标注为准。**已修主路径（2026-10-23，Claude，复核成立，未编译，待 Gemini；独立评审因周额度推迟）**：formation 4→5 的可证明终局由并行 v1 终局接缝轨道的 `abortTerminalTx`（截止后原子 ABORT，原票置 4）与 `CancelActivity` 提供；本批把 guild 释放规则收成一处 `data.TrialCancelReceiptIsTerminal`（只认零 battle 取消墓碑，或 formation=5 且不是 COMPLETE，矛盾回执 fail-closed），recoverOne 与 `FinishCancelledTrialLaunch` 共用；battle 停机补提交见 r2-battle#2。按「只依据权威终态释放」不改：解散释放仍为空函数、`ExpireTrialBattle` 不碰 launch、`checkWork` 不放宽。**未做**：带审计的人工释放 CLI。`06-activities.md` §6.21 R1 / R2、`account-role-authority.md` 已更正。真 TiDB 回归 `TestTiDBTrialStartedBattleReleasesOnlyOnSignedSQLAbort`、`TestStartedActivityFormationTiDBCancelSignsAbortOnlyAfterDeadline` 等。前提同 r2-battle#2。Java 待做，已登记 PARITY。**2026-11-05~06 独立评审与修正（Claude，未编译，待 Gemini）**：评审必修：guild 恢复器把 Start 还在途中的 state=1 launch 当孤儿取消，合法历练随机失败、副本越多越多。改为 launch 行持久化下次检查时刻（SQL 时钟，首次不早于开局截止 + 30s，开局失败可提前）、单行 CAS 认领加指数退避抖动，多副本不重复查；同批修坏行卡住游标、解散帮会报错触发全局 Hold、作废写 LOSS 绕开状态闸门、作废后大厅不推 ACTIVITY_CHANGED。「带审计的人工释放 CLI」已做：`go/match/cmd/formationfix` 经新 RPC 在锁内复核后走共用作废入口，审计表 `match_manual_resolution` 同事务写，缺省关闭、缺省演练，手册 [match-formation-manual-abort-runbook.md](../ops/match-formation-manual-abort-runbook.md)；match 落 ABORT 后 guild 恢复器自动释放占用。详见 PROGRESS「2026-11-10 Claude：r2-battle#2 / r2-guild#1 独立评审与修正」。收尾批 B5（2026-11-11，未编译）：帮会取消写截止 ABORT 前同样要原 battle 的证据（一次 `CancelActivity` 只取一次证），硬上限之前没有证据就不作废，guild 恢复器按既有退避重放；见 PROGRESS「2026-11-11 Claude：go/match 全球局终局协议收尾批 B5 落码与第一轮评审修正」 |
| r2-match#1 | 负责人 2026-10-23 拍板首发开全球匹配（见 §3.7）。r2-battle#1/#4 的 Gemini 验证列为上线门禁，social-match-battle#0 与 r2-battle#2 列为上线阻塞，归「数据覆盖审计交接文档」会话 |
| r2-rr#5 | 数据侧与可用性侧分开修。**数据侧已修（2026-10-23，本会话，未编译、未测试，待 Gemini）**：saveoutbox 补投器经显式注入的只读接口 `RouteGate` 看本实例的就绪闸，闸关时整拍跳过，不认领、不发布、不计次，计 `db_save_outbox_total{result="route_not_ready"}`；本拍中途关上时剩下的玩家不再认领；闸重开后从原到期时刻接着补投。跨 zone 迁移读 home_zone 时，传输类错误不计次，键缺失与 WRONGTYPE 照常计次。评审修一轮补了追赶期收敛条件（重开后放大写入速率须低于消费能力）与退场说明（负责人 10-23 定映射改为直读 TiDB 后，`RouteGate` 接缝随就绪闸同批删除）。说明见 [db-write-fencing-mysql.md](db-write-fencing-mysql.md) 文末「2026-10-23 第二轮审计修复（r2-rr#5 数据侧）」。**可用性侧仍开**：对账 leader 重挂标记要扫完全键空间（`routereconcile/reconciler.go` 的 tryArm）、GoDbRouteGateClosed 与 RTO 说法，归 D1 映射持久化会话；映射直读 TiDB 后随就绪闸一起作废。后续任务入口：补投器按本实例消费积压暂停。Java 版不适用 |
| r2-mail#1 | 附件非空时强制要求显式 `-request-id` 与 `-expire-ms`，否则拒绝；或在结果未知时打印带这两个参数的完整重试命令 |
| r2-mail#2 | rank 发件时取 min(封榜 +30 天, now + mail 当前 TTL)；对 BoxFull 与"已超出可投窗口"设终态并计指标；mail 的 TTL 下调写进发布检查。与一致性核对 social-global#2 一起修 |
| r2-ps#6 | `AddCurrency` 遇到带更新版本字段的欠款时本版本不扣还、不删除（按冻结处理），打 WARN 与计数；或在设计 §4.4 登记"欠款自动扣还：暂无守卫"。混版本会话第 6 批的"按数量扣除守卫"可能已覆盖，以该会话 PROGRESS 为准 |
| r2-ps#7 | `RecordPurchase` 换轮改为 `record.Clear(); record.set_round_id(roundId);`，并在设计 §4.4"逻辑重置"一行补上 |
| r2-ps#8 | 加载时不改存储的 rank（运行期 `EffectiveRank` 已夹住），只打 WARN；设计 §12 补"技能等级 / 技能分类"一行，release-checklist 增加持久值域与 scene 回滚门禁。「核对 §12 未核对的持久值域删数据点」会话在处理同一族问题 |
| r2-ps#9 | **已修（混版本会话第 6 批 6c，未编译，需 Gemini 先跑 proto-gen-build / proto-gen-run）**：生成器把台账 retired 行输出成 `persist_schema::kRetiredFields`，`unknown_field_carry::CarriesNewerVersionFields` 只认非退役字段，合堆（`ItemStore::IsIndependentInstance`）与欠款合并（`CurrencySystem::DebtCarriesUnknownFields`）都改用它。PROGRESS 条目「2026-10-23 Claude：混版本持久字段保护第 6 批」 |
| r2-ps#10 | 补 r2-ps#1 的字段集合指纹门禁；release-checklist §2.1 ⑦ 增加"新增行的世代必须大于线上最大世代"；台账头注释与设计 §3.1 写明"台账冲突时丢弃本分支新增行，在合入后的主干上重新生成" **已修(2026-11-05,未编译,待 Gemini 验证)**:同一封存门禁覆盖这一来源,合并带进已封存世代的行让生成失败,提示丢弃本分支新增的台账行、在合入后的主干上重新生成。 |
| r2-dcc#1 | 新增 `-guild-redis-addr` / `-guild-redis-db`（缺省 DB 2），榜单检查改用这个句柄；guild 表读不到时报 fail 或 warn「NOT CHECKED」，不再报 info(2026-11-12 注:实现没有加这两个参数,guild 已改用 DB 0,读不到报 `NOT CHECKED`,以 §5.0 为准) |
| r2-low#1 | 更正 `scene-owner-reentry-barrier.md` §6.2 与 `db-write-fencing-mysql.md:1058`；把 `missing owner` 错误回复单独计数并配告警；写在线玩家受控恢复手册。并入 zone Redis 回退防护的统一设计 |
| r2-low#2 | P3 把 `row.current != high` 也记为问题；或把 describe 放到 get-offsets 之后再跑一次 |
| r2-kc#1 | handler 本身幂等，代次失效或暂时失败时只"不提交"，回到 `group.Next` 重新领分区；或在外层做有界退避后重建 owner。只有控制面真的调用了 StopFetching（维护排空）时，才把未知结局计为 HOLD。补"在途时再均衡后仍继续消费""SQL 抖动后恢复"两类用例；给 match 评分消费组加 lag 告警。核对 data_service 消费者是否同病。**2026-10-30 无人认领，由本审计续做会话在 5 小时额度窗口重置后修** |
| r2-v1#1 | v1 局 FIGHTING 冻结到期判据加宽限，至少盖住 match 终局宽限与收件箱投递；或只凭收件箱 APPLIED / SQL ABORT 的证据解冻。**已转交「全球经济系统代码审核」会话（2026-10-30 核实成立，C++ / Java 两版同改，修复代理 C-8 / D-11）**：判据改为截止 + 终局提交宽限（与 match 同值的 60s 具名常量）+ 收件箱投递余量 60s，PREPARING 不变；按锁重建与登录复查用同一判据，战斗锁 TTL 同步覆盖；冻结释放后仍夹紧时打专用指标；补"窗口内冻结保留、资产通道扣款得 RETRY"回归。"只凭证据解冻"要 match 新增向 scene 的 ABORT 通知，记为后续候选。修复记录见 `docs/handoff/global-economy-claude-review-20261022.md` 末尾 |
| r2-v1#2 | **要负责人定口径。** 建议与本地路径、资产通道统一：v1 收件箱路径对被封币种同样"跳过并记账"，整笔照常 APPLIED；同步改用例与 runbook :471 |
| r2-inbox#1 | 按域拆分消费开关；或在手册写明关消费会停掉全球结算，§11 第 3 步把 Battle 域排除 |
| r2-equip#1 | 强化请求带 `expected_level`（与 `UpgradeSkill` 的 `expected_rank` 同构）做乐观比较；改客户端可见 proto，客户端与协议生成交 Gemini |

## 6. 后续各波与收口

**2026-11-26 评审建议项收口(五批已落码,未编译、未测试)**:11-19 六条「评审修正·」下的「建议，没做」,排空框架与消费组、一致性核对工具、
账号目录、网关、背包与 gate 五批已改,文件、用例与验证命令见 `docs/PROGRESS.md` 2026-11-26「收 11-19 六条…」,设计记录见 §1a 新增的四行入口。
客户端(重发 EnterGame 收到 2005 的歧义等)、修复身份(dbmove 核对等)两批与 snowflake 旧前缀兼容层删除没做,
见 `docs/handoff/review-suggestions-remaining-handoff-20261126.md`。停下的原因是 Fable 周额度用完(当晚到 100%),会话切到 Opus 5.5 之后按 §10.3 不再改逻辑。
负责人当晚改定由 Claude(Opus 5.5)写,两个会话分工见交接单开头;下面「清点」的 4 条由修的一方在各条后面标状态。
客户端一批 11-26 晚已收口(未编译):EnterGame 的 2005 按含义拆开(交易冻结 2057、进场池满 2058,`client-request-ordering.md` §6.2)、
换角编排的真 TCP 用例、幂等键日志、临时格面板的状态行与焦点。

**2026-11-26 清点：早期各批记了「没做」、没人认领的项**（只读清点，代码未改；4 条都要改逻辑，按 AGENTS §10.3 由最高档模型改）：

对照 `git show ccf2840b2:docs/PROGRESS.md` 里本线 11-05～11-12 各条目的「没做 / 残余」，逐条核对了现行代码。已由后来批次收掉或已定案的不再列，包括：
- 建角 ref 占扫描名额、`over_role_cap` 计入退出码、删角收尾失败计数；
- B5 死端点连接、formationfix 翻页；
- 商城退款的「渠道不支持退款」回执与退款租约（在 go/payment）；
- 客户端跨连接自动重发（11-19 定案不做）；
- `session_ended` 的 proto 注释。

还开着的 4 条：
1. **（2026-11-26 晚已改，guild 的条件写 SQL 2026-11-27 补齐；均未编译）人工终结的见证只比租约与发送时刻，不比 attempts**：副本间时钟偏差超过 30 分钟时，可能把仍在投的行判成已静默（`go/shared/assetop/manual_evidence.go`）。出处：PROGRESS 2026-11-06「资产人工终结收口」的残余；11-12「账号目录、角色名与 GM 回收残余收口」里仍记着没做。
2. **data_service 的 Kafka 坏消息跳过并提交，原件不进死信**：有日志和告警，但原件丢了。排空框架已有 `<group>-dlq`，data_service 两个 worker 的解码分支还没接上。出处：PROGRESS 2026-11-12「排空框架与消费组残余收口」的残余。**状态（11-26 晚）**：已修，未编译。两个 worker 进批时给坏消息留原件，flush 第一步先写本组死信再落库、提交，写不进就整批不提交、消费者停下；快照的死信按 16MiB 原件定上限，重放工具同步放宽。设计记录 `kafka-bound-consumer-group.md` §15.6。
3. **建角核账判陈旧时，分不出「角色建成了、从没进过场、名字绑定也没做完」**：这种角色仍会被写墓碑。出处：PROGRESS 2026-11-06「评审修正·建角残留核账…」的残余。11-12 以后判陈旧加了「标保留」，还加了 `TestTiDBStaleCreateRefOfACommittedRoleIsNotTombstoned`，所以先复核是否仍成立，成立再修。**状态（11-26 晚）**：复核后不改代码。整体回档到 T 时玩家片没有提交点就是「T 之后才提交」，写墓碑是对的；只剩单库回档里「回档点落在路由行与提交点之间、激活与绑定都失败、从未进场」三件同时发生的交集，单库回档本来就要人工核账。分析与被否决的做法见 `horizontal-scale-logical-db.md`「标了保留的建角 ref」一段末尾。
4. **同一角色挂在别的账号上的建角 ref，只扫本账号片查不到**。出处同第 3 条。**状态（11-26 晚复核）**：11-12 已收，判陈旧找证据时按 `idx_account_role_ref_player` 逐片读这名角色在各账号片上的 ref，有 ACTIVE 即保留（`committedEvidence`）。

**2026-11-20 批次 S、T、U 的独立评审（以本段与 §5.0 为准；修正未编译、未测试，待 Gemini 按 PROGRESS 2026-11-20「数据覆写审计 r2 修复批次 S、T、U 的独立评审与修正」验证）：**

- **做了什么**：
  - 11-12 没派的每批一个独立评审，11-19 额度重置后补上。批 S、批 T 的 go/trade 部分、批 U 各一个只读评审代理；批 T 的 C++ 部分由评审会话自审。
  - 只查正确性、数据一致性与会编不过的地方。评审时三批已由 11-13 快照提交 `6914a1af8` 带进 HEAD，build/verification 里没有它们的运行记录。
- **批 S**：没有必修。可选 3 条：
  - 退役行种回 TOO_NEW，与 C++ 口径不一致（无实际影响）；
  - 发布清单 §4 回退没写「go/db 不能退到低于存档世代」；
  - staging / prod 等 db 滚完的超时可能偏短（fail-closed）。
- **批 T**：C++ 部分没有必修。go/trade 一条必修，已修：
  - 问题：先买家、后卖家的闸让交付阶段转人工的合同里，卖家所得还压着、没发出。人工补记结局对没发出的腿一律拒绝（redirect 除外），resume、reissue、refund、partial、void-auction 都做不了，合同出不了人工。两条既有真库用例因此必红。
  - 修法：
    - 人工处置按角色放过没发出的卖家所得；
    - 整单退回把它标被退回取代，否则合同停在 return 每轮空转；
    - 有发放腿部分到账过的合同不许整单退回，否则已交出的部分会再退一遍。这一处在闸之前的 return 阶段就有。
  - 另列可选 3 条与一项提交风险（`leg_tx_type.go` 依赖另一会话新增的 `official_reversal.go`）。
- **批 U**：没有必修。可选 4 条：
  - 收件箱设计等处还有清理循环的旧描述（负责人 11-20 定为现在改，已改，PROGRESS 2026-11-20「数据覆写审计 r2 批 U 文档残留」）；
  - `recall_plan.go` 与反刷手册写的是旧的流水机制；
  - match / guild 配置注释仍说 battle 直发 match-results；
  - 对账翻页每页读整行，老玩家可能超预算。
- 可选项逐条写在 PROGRESS 同名条目里。Java 待做在 Java 仓 `PARITY.md` 2026-11-12 条目补了一项。
- **可选项全部落码（同日，负责人「查出的问题现在修」）**：除批 U 第 1 条另起一条外，其余 9 条一并做了，见 PROGRESS 2026-11-20「数据覆写审计 r2 批 S、T、U 评审可选项全部落码」。未生成协议、未编译、未测试。
  - 主要的一条是退回腿按托管者判：`TradeCommerceLeg` 新增 `escrow_owner_id`，只有付回托管者本人才带 `TX_AUCTION_RETURN`，改绑后退给另一名角色照常过获取封禁。
  - 这一批另派了独立评审，3 条必修已修：撮合子单托管者改取母单扣出腿；文档注释的 gofmt 空行；整单退回改投合同上这一方现在的角色，不再发给已换主的原角色。
  - 混版设计 §8.2 的部署前世代预检照该节 11-12 的定案不做；评审没核到的「卡 TOO_NEW 时被改派到旧 scene」只在顺序被违反时可达，属于该节已登记接受的一类。

**2026-11-19 残余收口六批与客户端的独立评审（与上一段同一轮，日期按本机记；以本段与 §5.0 为准；修正未编译、未测试，待 Gemini 按 PROGRESS 2026-11-19 标题以「评审修正·」开头的六条验证）：**

- **做了什么**：
  - 每批一个独立评审代理。六批是：排空框架与消费组；发号器、一致性核对工具与 login；账号目录、角色名与 GM 回收；背包腾位与 gate 接线（含淘汰轴删除）；网关乐观并发；客户端。
  - 评审员当场修必修，主会话逐条复核，再据建议收了一批小改。
  - 「跨区传送文档与告警阈值定值」那批只改文档与告警注释，没有单独评审。S / T / U 见上一段。
- **必修 3 条，都已修**：
  - 排空框架：组在分区上从没提交过时，收尾核对会把保留期删掉、从没处理过的记录按组内位点结清，排空收据给丢数据背书。
    - 改法：交还时记下组在该分区有没有真实的已提交位点，没有就不结清、按预算 HOLD。
    - 设计稿 `kafka-bound-consumer-group.md` §6.2 同步。
  - 账号目录：核账工具收孤儿名字时，没有路由行就跳过 ACTIVE ref 这条证据，多集群恢复点错开时会不可逆删掉已提交角色的名字。
    - 改法：先看 ref。有 ACTIVE 的 ref 只报告；没有路由行却有 ref 报核不全，也只报告。
  - 网关：仓库自带的压测种子改已有区服时不加版本，按旧 ETag 的整行 PUT 照样通过、写回旧值。
    - 改法：ODKU 加 `version = version + 1`。
- **据建议收的**（不是必修，按负责人 11-12「现在修」收掉）：
  - login：Disconnect 请求体与会话头不一致时，不再整条拒绝，改为记 CRITICAL、照常按会话头收尾。原来一次性的断线通知被拒，玩家就永久停在 ONLINE。
  - 排空框架：收尾核对加按单调时钟的 45 秒整体上限（AGENTS §11.3）。
  - 账号目录：删名字缓存有自己的 300ms 上限，不再吃掉删角收尾的预算。
  - 客户端：
    - 重发之后被 gate 层确定拒绝，仍按结果不明收尾（强化重拉快照、购买进待重连、新建方案重拉面板）；
    - 取键接住所有异常；
    - EnterGame 重发前复位失败码。
  - 背包：出口清单补 `ExchangeInventoryExact`；scene 装腾位订阅方那一行加契约守卫；三处收件箱文档改正文。
  - 若干注释与设计文档改正（发号器水位 Ack 口径、写盘时机、C++ 槽位客户端已删等）。
- **交负责人定**：
  1. 维护身份在业务表上的写权限：**负责人 11-19 选了新增修复身份，已落码未编译**。两个修复工具改用 `MMORPG_SQL_REPAIR_PRINCIPAL`，授权由 `maintenance_drain.ps1 render-repair-role` 按工具语句逐表生成，闸门行只读、墓碑只能插入，维护身份不扩权。推荐方案见 PROGRESS 2026-11-19「维护身份在业务表上的写权限——最小权限推荐方案」，落码见同日「修复身份落码」。
  2. 排空框架同类旧洞（11-06 R5，不是本批）：组在分区上从没提交过时，重开落到 earliest 也可能静默越过被保留期删掉的已接纳记录。**负责人 11-19 定现在改，已落码未编译**：接纳第一条记录之前先用本代次把它的 offset 提交成起点，提交不成功不接纳；起点取这条记录的 offset 而不是打开时的日志起点，代次还没读到东西就结束时不钉住起点。设计稿 `kafka-bound-consumer-group.md` §3.1，PROGRESS 2026-11-19「排空框架首次接纳先提交起点」。
- **没做的建议**逐条写在各条 PROGRESS 的「建议，没做」里。其中三处因所在文件正被别的会话改着，留给它们：gate 三处接线的契约守卫、目录保留 ref 的 gauge 启动即导出 0、`holdRef` 不看影响行数。
- **额度**：六个评审代理合计约 313 万子代理 token，周额度从 7% 涨到 46%（含同期其他会话，包括并行评审 S / T / U 的会话）。
- **Java 版**：新增待做已补登进 Java 仓 `PARITY.md` 2026-11-12 一节（排空结清要求已有位点、收尾时间上限、孤儿名字先看 ref、删缓存短时限、改已有区服行要加版本），登录一条改成按会话头收尾。

**2026-11-12 修复批次 S、T、U 落码（以本段与 §5.0 为准；全部未编译、未测试，待 Gemini 按 PROGRESS 同日条目验证）：**

- **批 S，r2-ps#11（player_store 混版世代闸）**：
  - 认领：`decideClaim` 增加 scene 世代与本 go/db 认识的世代（`knownGen`）的比较，scene 新于 go/db 时回 `LOAD_AND_CLAIM_SCHEMA_TOO_NEW`、不抬代次。新 scene 拿不到旧 go/db 的写权，进场失败重试，不丢数据。
  - 存盘：`validateSave` 对本二进制不认识的正值行种回可重试的 `SCHEMA_TOO_NEW`；INVALID 只留给非正行种、写权行种与其余结构错误。这一条覆盖 go/db 新旧副本混跑。
  - 部署：`k8s_deploy.ps1` 的 zone-up 先发 go/db 与写者回收 CronJob，staging / prod 恒等 go/db 滚完再发 scene，dev 只在 `-WaitReady` 下等，口径与迁移 Job 门禁相同；其余 Go 服务仍在 scene 之后。金丝雀 zone-up 同样重发 go/db（只有 data-service、player-locator 保持 stable），所以也按这个顺序。
  - 单测、真库集成用例与两份部署契约用例都补了；文档改了 `player-save-direct-commit.md` §2～§4、`mixed-version-persist-field-protection.md` §8.2 / §8.3、`deploy/k8s/README.md` 与 `player-store-alerts.yaml` 的告警说明。
  - **没做**：§8.2「可选项（第 4 批）」，即 go/db 注册信息带世代、只发 scene（`zone-up -SkipGoSvc`）之前预检线上 go/db 世代。数据丢失已在源头堵住，这一项只让顺序被违反时提前失败、不出可用性事故；它原先依托的 go/db 能力心跳是 Redis 时代的机制，已不存在，要重新设计登记方式，归「混版本持久字段保护」那条线。
- **批 T，r2-trade#1（交易托管与获取封禁）**：
  - 退回不算获得：新交易类型 `TX_AUCTION_RETURN = 30`（`transaction_log.proto`，要先跑 proto 生成）。trade 按角色名给退回腿带它（`leg_tx_type.go`）；scene 的资产转入、`AddCurrency`、两种带交易类型的 `BagService::AddItems` 都经 `GainBlockService::CountsAsGain` 对它不判封禁，交易发放流的允许表加了它。
  - 交付先买家、后卖家（`delivery_order.go`）：卖家所得要等买家那条到账才发。买家那条终局没到账时，两条都是原腿、买家一点没到、卖家从没发出就整单自动退回，按撤单结案；否则转人工，卖家所得继续压着。拍卖的钱在出价合同里，拍品只退货，拍品结案后唤醒出价，出价按被超价同一条路退款（`settleHeldBid`、`finishedLotBid`）。
  - 定案：下单时不预检获取封禁。理由与代价写在 `delivery_order.go` 文件头与聚宝斋设计 §6.2 末。
  - 同批补（主会话转来的要求）：资产通道 `ApplyCredit` 在任何改动之前按补缴扣还后的净额判货币入账溢出，命中记 `REJECTED kAssetInvalidBundle`。原来溢出到发币那一步才判，物品已入包就成部分到账，一点没改又回 RETRY 无限重投。扣还计划从 `AddCurrency` 抽成一处（`PlanCredit`），预检 `CurrencySystem::CreditOverflows` 与入账共用。Java 已有等价预检。
  - 既有 5 个真库用例按「两条交付腿同时发出」写的断言改成先买家、后卖家；新增纯函数用例与 2 个真库用例（双方交易、拍卖）。
  - 文档：聚宝斋设计 §6.2 末、§15.7 第 3 类与 `bid_held` 循环说明，收件箱设计「交易退回不算获得」，收件箱手册 §2 第 6 步。
- **批 U，r2-doc#1 / #2 与几处说法不准**：注释、日志文案与文档按 §6「2026-11-10」批 U 的清单改完。两项可选也做了：
  - `ReconcilePlayer` 的 5000 行上限改成按主键 (domain, seq) 键集翻页读完、读不完回错误（`forEachPlayerItemsPage`）；
  - 收件箱空转的清理循环、`SweepTerminal`、`TerminalRetentionDays` / `SweepIntervalSeconds` 两个配置项与 `player_inbox_sweep_deleted_total` 指标一起删除（不是标成保留字段：游戏未上线，没有存量配置要兼容，go-zero 也忽略未知键）。
  - 手册与设计 §9.1 同步。
- **独立评审没派**：每批一个独立评审是主会话转来的要求，派之前周额度已用 81%，超过会话组约定的 80%，三个评审各约 7%。只做了本会话的自查，留到 2026-11-19 额度重置之后，或由负责人另定。
- **Java 版**（只登记，没写 Java 代码）：r2-trade#1 与收件箱单人对账翻页在 Java 仓 `PARITY.md` 登记待做（2026-11-12 条目）。Java 的交易引擎与全服获取封禁有同样的问题，`InboxAdminStore.reconcilePlayer` 也是一次至多读 5000 行。r2-ps#11 不适用：Java 版存档没有世代闸（`game-player-store` 没有对应的世代判定），按 Java 仓规矩不加行。批 U 其余是本仓自己的注释与文档。

**2026-11-10 换视角查找第 2、3 轮（以本段与 §5.0 为准）：**

- **做了什么**：
  - 按交接 §1 的做法跑了第 2 轮（§3.10）。第 2 轮有新发现，接着跑了第 3 轮（§3.11），这是交接 §4.2 规定的 3 轮上限。
  - 每轮 3 个只读查找代理。第 3 轮报出的 medium 由主会话补证据，再用 1 个对抗复核代理按脚本 `verify` 的单视角口径复核。
  - 脚本 `PRE` 已改到 11-09 的 HEAD 与新机制，第 2、3 轮的视角也按新代码路径改写了。各轮 args 与原始返回都在交接目录（`dsweep-round<N>-args.json`、`dsweep-round<N>-results/`）。
  - 起跑时周额度只用了 2%，所以没等 11-12 重置。
- **结论**：新增 4 个编号，都还没修：
  - r2-ps#11：medium，仅混版窗口，对抗复核成立；
  - r2-trade#1：low，门控在 GM 封禁处置；
  - r2-doc#1 / #2：low，文档。
  - 三轮都有新发现，因轮数上限停止。是否续跑由负责人定；要续的话，先修完 r2-ps#11，再按 `D_ROUNDS[3]` 跑一轮，即跨区与号段、网络分区与租约、运维 CLI。
- **修复批次（交负责人定；三批文件互不相交，可以并行）**：
  - **批 S，player_store 混版世代闸（r2-ps#11，上线后第一次带新行种的发布之前必修）**：
    - go/db `internal/playerstore`：`validateSave` 对本二进制不认识的正值行种改回可重试的 `SCHEMA_TOO_NEW`，INVALID 只留给 0、重复、写权行 kind 与空身份。只有这一条能覆盖 go/db 新旧副本混跑。
    - `decideClaim` 加一格：`binary_schema_gen > knownGen` 回 `LOAD_AND_CLAIM_SCHEMA_TOO_NEW`、不抬代次。新 scene 拿不到旧 go/db 的写权，玩家进场失败、重试即可，不丢数据。
    - 单测：判定表两格；未知行种加高世代回 TOO_NEW、不写库；补一条真库集成用例。
    - C++ 侧核对认领回 TOO_NEW 时按进场失败处理（与库里世代更高时同一个结局）。
    - 部署：`zone-up` 改成先 apply go/db、等滚动完成，再 apply scene；纵深做 §8.2 的第 4 批，即 go/db 节点信息带世代、发布预检核 go/db 世代 ≥ scene 世代。
    - 文档：改正 `mixed-version-persist-field-protection.md` §8.2 / §8.3、`player-save-direct-commit.md` §4 两张判定表、`deploy/k8s/README.md:2712`，以及 `player-store-alerts.yaml` 的 INVALID 告警说明。
    - Java：核对 Java 版 `PlayerStore` 有没有「旧服务按编译期枚举拒新行」的同类口子，只登记 `PARITY.md` 待做。
    - 协调：`k8s_deploy.ps1`、`player_lifecycle.cpp` 正被其他会话改（未提交），动之前先分好工。
  - **批 T，交易托管与获取封禁（r2-trade#1，打开 GM 封禁处置之前修）**：
    - 口径是「搬运不算获得」：交易把玩家自己托管的资产退回（seller_return、buyer_return、bid_return、人工 refund 腿），不受单玩家获取封禁约束，与临时格取回同一口径。
    - C++ `ApplyCredit` 按交易类型豁免 (a) / (a′)。先核对退回腿与交付腿是否共用交易类型；共用就新增类型，改 proto 按 AGENTS §4 走生成。
    - go/trade：交付先发 buyer_receive，APPLIED 之后才发 seller_receive；buyer_receive 被封禁拒绝时，自动退回买家货款和卖家物品，不转人工。下单前可以经 data_service `GetPlayerItemGainBlock` 预检，只降频，不替代提交点判定。`manual.go` 的退款规则随之调整。
    - 文档：`jubaozhai-market.md:142`、`player-inbox-service.md:317`，以及收件箱手册封禁处置一节，写明对在途交易的影响。
    - Java：登记待做。
    - 协调：「Turn battle gap closure handoff」会话正在改 `go/trade/internal/data/asset_op_repo.go` 的终结函数，trade commerce 也有在途改动，动之前先分好工。
  - **批 U，注释与文档（r2-doc#1、r2-doc#2，加 §3.10 / §3.11 里几处说法不准）**：
    - 两个结果消费者的文件头、`recall_plan.go` 文件头、`guild_id_minter.go` 的日志（按 AGENTS §2 写英文，说明建帮会失败）、`loops.go` 头注释、`player_bag_handler.cpp:273`、`player_exit_intent.h` 里引用 saveoutbox 的注释。
    - `exploit_loss_prevention_zh.md:117`；`player-inbox-service.md` §9.1 等四处与 `player_inbox.yaml` 注释，按 :48 的永久收据重写，容量说明补上战斗结算域；`horizontal-scale-logical-db.md:83`；`release-track-gray-canary.md:124`。
    - 可选：`TerminalRetention` / `SweepInterval` 删掉，或在 `Validate` 里标成保留字段；`ReconcilePlayer` 的 5000 行上限改为按 seq 分页，或在手册里写明会截断。
    - 协调：收件箱设计与手册正被别的会话改（未提交）。
- **额度**：7 个代理（查找 6、复核 1），约 413 万子代理 token；周额度从 2% 涨到约 50%（含同期其他会话）。证据见 §7。

**2026-11-12 残余收口（负责人 11-12：「以后修的不要等以后，现在修」「先不等压测，先按最标准的定」）：**

- 11-05～06 各批 PROGRESS 条目里记成「残余」的项和换视角查找新发现的 r2-ps#11、r2-trade#1、r2-doc#1/#2，都已在 main 落码，**未编译、未测试**。
  - S / T / U 三批由换视角查找会话做。
  - 其余分六批，PROGRESS 2026-11-12 标题以「数据审计遗留·」开头：排空框架与消费组、账号目录与角色名与 GM 回收、背包腾位与 gate 接线与欠款、网关乐观并发、发号器与一致性工具与 login、跨区传送文档与告警阈值定值。
  - 另一批是客户端：强化期望等级与幂等键、临时格取回、进场失败后换角。
- 复核后保留的已定取舍，写在各条 PROGRESS 的「残余」里：
  - 临时格「全部取回」全或无；
  - match 结果消费不开死信、保留位点并告警（负责人 11-06）；
  - 人工终结的见证不比 attempts；
  - 维护身份在业务表上的写权限：2026-11-19 负责人定为新增修复身份，已落码未编译（见本节「2026-11-19」段）。
- **独立评审**：这一轮各批落码时，周额度已过 80%（84%），按会话组约定没派。2026-11-19 额度重置后已补：S / T / U 见本节「2026-11-20」段，其余六批与客户端见「2026-11-19」段。
- Java 待做已登记在 Java 仓 `PARITY.md` 2026-11-12 一节。

**2026-11-06 收口（以 11-10 段、本段与 §5.0 为准；下面 11-05 及更早各段是当时的进度记录）：**

- **修复批次与 PROGRESS 条目**（标题都以「数据审计遗留·」开头，日期 2026-11-05～06；全部未编译、未测试）：
  - A：排空框架消费者遇再均衡或暂时失败不再永久停取（r2-kc#1）。评审 R5 修 1 处必修。C2 把告警改为按分区的已提交位点停滞判。
  - B：C++ 货币与神秘商人三条小修（第一轮第 5 条、r2-ps#6/#7）。评审 R1 无必修。
  - C：邮件运维工具与排行奖励终态（r2-mail#1/#2）。评审 R3 修 2 处必修。C2 补了「过期前最后一投」和 mailadmin 的结局口径。
  - D：神秘商人改间隔不串轮、判死释放比三列并复核注册表（r2-mm#1、handover-single-writer-v#1）。评审 R4 无必修。本会话补了判死释放的结果计数与日志分级。
  - E：会话栅栏绑定不随 TTL 丢、gate 拒客户端发的 Disconnect（第一轮第 9 条）。评审 R4 无必修。
  - F：强化带期望等级、临时格满即拒并可取回（r2-equip#1、cpp-economy#2）。评审 R6 修 1 处必修，并补了 Busy 文案、满包日志限频、取回后唤醒收件箱。
  - G：Java 网关区服写入与商城重复付款（第一轮第 18、19 条，本仓 `java/`）。评审 R3 无必修。
  - H、H2：过时文档与注释两轮，以及 r2-dcc#1。工具部分经评审 R1，无必修。
  - I：FenceClock 墙钟与 reclaim 重建（第一轮第 20、21 条）。评审 R1 无必修。本会话补了「先 fence 再撤 lease」，以及 etcd 手册 §7a「从快照恢复按发号安全事件处理」。
  - J：号段预检续段、FIGHTING 冻结到期查 SQL 终局后有界续冻（r2-battle#3、r2-v1#1 残余）。负责人授权下定了两条：NONE 只在有可裁决原件时按未知处理；锁 TTL 从开局起覆盖续冻上限。评审 R7 修 2 处必修，并补 4 条。
  - K1：多集群 PITR 后建角残留的核账与修复工具。K2：GM 回收计划与 guild assetopfix 改以已提交账本为证据。K3：资产人工终结收口，guild 改调共享判据，GM 回收人工终结查已提交账本，派发时写 `last_send_ms` 初值。评审 R2a 修 2 处必修，并补 4 条（后台判陈旧先看提交证据等）；评审 R2b 无必修，补了 needs_review 人工处置登记等 3 条防多扣。
  - N：角色名「预留 → 绑定」（一致性保证图 §6.2 第 10 条）。经评审 R2a。
  - TL：scene 存盘最终被拒的计数、指标与告警（第一轮 §4 第 2 条的新路径）。
- **跨会话协调结论**（都写进了对方会话的设计与 PROGRESS）：
  - 资产人工终结的判据由「服务器数据一致性问题」会话收成一份（`go/shared/assetop/manual_evidence.go` 的 `JudgeManual`），trade、guild 共用；GM 回收按自己的结局对表调用它。
  - 强化的 `client_request_id = 3` / `replayed = 6` 由「重复请求去重处理」会话接在 `expected_level` 之上：先查账，后比较等级。
  - match 的 `TerminalOutcomeExpected` 与到期判据将由「数据覆盖审计交接文档」会话收成同一个函数；它的「ABORT 前先问 battle」硬上限与 scene 侧 15 分钟续冻上限一起定。
  - 发件箱积压的 PromQL 告警由「Match 发件箱积压时结算延迟」会话落在 `deploy/k8s/match-outcome-outbox-alerts.yaml`，契约测试从 `player_battle.h` 读阈值常量。
- **额度**：11-06 收口时周额度已过 80%（83%），按会话组约定只做风险最高的事。换视角查找第 2 轮与 Java 商城付款金额不符，推到 2026-11-12 20:00 UTC 重置之后（§5.0 末尾）。

**2026-11-05 续做（已收口，见上；以下按当时写，部分已过时）：**

- **方向变化**：负责人 11-05 要求"都按最标准的做"，待拍板事项一律按标准做法定，不再逐条请示。10-31 玩家数据只存 TiDB、10-30 映射直读 TiDB 已落码（未编译）。11-05 按新代码把三份审计的全部条目重判了一遍，结论分四类：随迁移失效；已修且仍成立；原问题在新路径重现；仍开着。正文 §1、§3、§5 待按重判结果整体重写。
- **随迁移失效（机制已删）**：r2-db#1/#2/#3、r2-rr#1~#5、r2-ps#1（go/db 侧）、r2-ps#3/#4、r2-low#1/#2、r2-login#1、r2-battle#1/#4、r2-match#1、r2-mz#1/#2、r2-ds#2，第一轮 §2.2、第一轮 §4 第 3、10、13、14、15、17、22 条，go-db-pipeline#3/#4，data-service#0/#2/#3，login-session-route#2，ops-tools-java#0，Redis 回退一族，player-save#3，cross-service-assets#1/#3，social-global#1，social-match-battle#2。
- **已修且仍成立（均未编译）**：r2-gate#1、r2-sm#1/#2/#3、r2-lc#1/#2（交接资格现为 `player:{id}:handoff_fence`）、§17 no_qualification（no_qualification 会话 11-05 补了 TiDB 写权释放，传 E−1）、r2-ps#2/#5/#8/#9、r2-ds#1、第一轮 §2.1/§2.3、§2.5 三条、cpp-economy#0、第 6、11 条、cross-service-assets#2、social-global-v#1、handover-single-writer#1、ops-tools-java#1。
- **由其他会话认领并落码**：
  - N1 新问题（字段换组后首次载入永久丢字段）与 r2-ps#10：混合版本持久化会话，生成器禁止换组 + 台账封存门禁。见 `docs/handoff/mixed-version-persist-handoff-20261019.md` §17、§19，`mixed-version-persist-field-protection.md` §3.1「封存」「存储分组不得改」、§13 第 11 条。
  - r2-v1#1 主路径：全球经济审核会话，FIGHTING 冻结到期 = 截止 + 60s 终局宽限 + 60s 投递余量。
  - r2-v1#2 / cpp-economy#1（v1 遇封禁整笔延后，属原问题在新路径重现）：全球经济审核会话正在修，口径为跳过被封部分、其余 APPLIED、解封不补发。
  - 交易流水改为提交后才发（第一轮第 7 条根治）、trade 的 assetopfix 判据、scene 失租自保存盘（handover-single-writer-v#1 的 C++ 侧）：「服务器数据一致性问题」会话。
  - r2-battle#2 / r2-guild#1 的独立评审与人工释放 CLI：「数据覆盖审计交接文档」会话。
- **本会话在修（11-05 开工，未编译）**：r2-kc#1（排空框架消费者永久停，guild / match / data_service）；第一轮第 5 条 AddCurrency 溢出与 r2-ps#6/#7；r2-mail#1/#2；r2-mm#1；handover-single-writer-v#1 的 scene_manager 侧（判死释放比持有者与 claim_seq，并做 etcd 线性读复核）；第 9 条会话栅栏与 gate 拒客户端 Disconnect；r2-equip#1 与 cpp-economy#2（改客户端可见 proto，Java 版下一批）；第 18、19 条 Java 管理面；过时文档与 r2-dcc#1；第 20、21 条发号原语；多集群 PITR 后建角残留的核账与修复工具；GM 回收计划与 guild assetopfix 改以已提交账本为证据（判据放 `go/shared/assetop` 供 trade 共用）。
- **本会话排队（等 player_battle.cpp 的其他代理收尾）**：r2-battle#3 号段预检续段；r2-v1#1 残余窗口（到期先查 SQL 终局，已 COMPLETE 未应用就续冻，需新增 match 内部只读终局查询 RPC）。
- **新问题（11-05 重判）**：match 不可用跨过截止 + 60s 会把已打完的局 ABORT（low），已转全服匹配会话；第一轮第 12 条评级停写卡消费（潜伏），同转；第一轮 §4 第 2 条在新路径重现为"超限后永远存不进、退出时回到上次提交"，C++ 本地拒绝没有指标（low，待排）。

**2026-10-30 进度与未关条目盘点**（只读盘点，以当日工作区为准）：

- 换视角查找第 1 轮已跑（§3.9），有新发现，按规则还要跑第 2 轮。
- **已修或被覆盖**（均未编译、待 Gemini）：第一轮 §4 第 10、11 条；login-session-route#2（账号目录迁 TiDB）；cross-service-assets#2；social-global-v#1；r2-ps#5、#8、#9；Redis 回退一族（zone Redis 回退防护 G1–G5）；handover-single-writer#1（GO-3）；social-match-battle#0、r2-battle#1/#2/#4、r2-guild#1、r2-mz#1、r2-ds#1/#2、交易两条（§5）。
- **随方向重写作废或重评，现在不修**：映射直读 TiDB 会删除的 r2-rr#1、r2-rr#4、data-service#3；玩家数据移出 Redis 会重写的 r2-db#2、r2-ps#4、r2-low#1 代码部分、第一轮 §4 第 2 条、player-save#3、go-db-pipeline#3/#4、social-global#1、identity-routing-redis#2；r2-ps#3 只改注释与 README。
- **待补评审（上线阻塞）**：r2-battle#2 / r2-guild#1 的独立语义评审至今没人补，排在修复之前。评审要基于 10-29 之后的现状（`321f5e1ab` 又改了 battle 的 `main.cpp` 与 `battle_room_manager`）。
- **仍开着、无人认领的修复批次**（文件互不相交）：
  - 批 1，C++ 货币：第一轮第 6 条（AttachDebt 让过期欠款复活）、第 5 条（AddCurrency 溢出）、r2-ps#6。
  - 批 2，邮件与排行奖励：r2-mail#2 / social-global#2（奖励永久投不出）、r2-mail#1。
  - 批 3，神秘商人：r2-mm#1（按方案 A：旧轮停留期内不强制覆盖，不改持久 proto）、r2-ps#7、字段号文档。
  - 批 4，ID 发号原语：第 20 条 FenceClock、data-service#2、第 22、21 条，与 `docs/handoff/global-id-prelaunch-claude-20261028.md`（无人认领）合并做。
  - 批 5，登录与 gate：第 9 条会话栅栏 TTL、客户端可发 Disconnect（58）。
  - 批 6，文档与注释：r2-mz#2、r2-low#1 文档、r2-ps#3 注释、`jubaozhai-market.md:329`、`enterscenelogic.go` 两处注释。
  - 批 7，台账门禁：r2-ps#10（仅上线后有意义）。
  - 批 8，Java 管理面：第 18、19 条。
  - 批 9，合服与运维工具：ops-tools-java#0、r2-low#2 与第 13 条、r2-dcc#1、第 14、15、17 条。要等映射直读的 B3 收尾，它会改同目录。
  - 批 10，C++ 战斗结算：r2-battle#3。要等 `player_battle.cpp` 的在途会话（全球经济审核）收尾；cross-service-assets#1 恢复分支已作废，不再等它。
  - 新增：r2-kc#1（排空框架消费者永久停止），本会话认领；r2-inbox#1、r2-equip#1 并入批 6、批 5 一侧处理。
- **cross-service-assets#1**（2026-11-01 更正）：main 已把结算改成只走 match SQL + player_inbox（`65c69f4a9`），Redis 里没有 pending 可删，这条已消除。恢复分支 `claude/recover-battle-settlement-f39089db` 与整合分支 `codex/battle-settlement-integration` 不再合回；其中锁可靠性那部分按当前 main 重写，见 `turn-battle-gap-closure.md` §10（未编译，待 Gemini 验证）。截止竞态的 match 一侧已有 60s 宽限（`completion.go` 的 `terminalOutcomeGraceMs`），scene 一侧并入 r2-v1#1。
- **需要负责人拍板的**：
  1. TiDB 决策 §9.4 第 1 条存盘路径二选一（它决定上面"作废或重评"各条何时真正关闭），以及映射直读 TiDB 开工前的三项。
  2. data_service 字段 KV 族（GM 快照、回档）删除还是重建到 TiDB：决定 cross-service-assets#3、data-service#0。
  3. cpp-economy#2 临时格：新增"临时格→背包"RPC（改客户端可见 proto 与界面），还是溢出改发邮件。满 200 个按 FIFO 淘汰会真丢物品。
  4. 旧 Kafka 加 Redis pending 结算路径首发是否保留（本地模式、协议 0）。建议确认首发没有非 v1 对局后，随 §9.3 A 删除旧路径，不单独修 cross-service-assets#1 的旧路径部分。
  5. r2-battle#2 遗留：停止闸移位与 v1 验收探针口径冲突，改探针口径还是把闸移回。
  6. r2-v1#2 的封禁口径（建议与本地路径统一为"跳过被封币种、整笔照常应用"）。
  7. handover-single-writer-v#1：接受"失租只丢不盖"、只更正注释，还是让 C++ 失租时冻结并疏散。
  8. ~~cross-service-assets#1 恢复分支的合回时机~~（2026-11-01：不再合回，见上）。
  9. `global-id-prelaunch-claude-20261028.md` 由谁认领。

**2026-10-24 进度**：medium 的复核改由各修复会话按"先复核成立才修、修后独立评审"完成：r2-lc#1/#2、r2-rr#5 本会话修复与评审都判成立；r2-login#1 由 zone Redis 回退会话修；r2-guild#1、social-match-battle#0、r2-battle#2 由「数据覆盖审计交接文档」会话修；r2-match#1 已由负责人拍板；r2-ps#1 由主会话裁决为 medium（§5）。所以下面"对抗复核"一项只剩换视角查找新出的 high / medium。**剩下的只有换视角查找**：周额度 81% 时停下（会话组约定超过 80% 只做风险最高的事，这一轮给了改到一半的 r2-lc 续做），等 2026-10-29 20:00 UTC 重置后用下面的脚本跑，`args` 为 `{"dRound": 0, "seenTitles": [...]}`，已知问题清单在 PROGRESS 2026-10-24 条目所指的 §3、§5 里，跑完一轮看新发现再决定下一轮。

**2026-10-22 进度**：第三波 10 路与第一轮 22 条 low 复核已做完（§3.6–§3.8）。还剩两项，停在 5 小时窗口 89%（与约 10 个会话共用），等窗口重置后续跑：

- **换视角查找**：下面原表 (d) 的 5 轮视角（脚本 `D_ROUNDS`），每次运行一轮，连续两轮无新发现才停。
- **对抗复核**（每条两个视角：代码路径与时序；可达性、上游守卫与严重度裁决）：r2-lc#1、r2-lc#2、r2-login#1、r2-guild#1、r2-match#1、r2-rr#5，以及 r2-ps#1 的严重度裁决（medium 还是 low），再加换视角查找新出的 high / medium。r2-battle#1、r2-mz#1 已由修复会话按成立处理并落码（未编译），不再对原发现做对抗复核，修复本身留给冻结后增量审计。
- 续跑脚本：`docs/handoff/data-overwrite-audit-r2-20261019/audit-workflow-wave34.js`（已清理，见 `ccf2840b2`），按 `args` 选路（`wave3Keys` / `lowReview` / `dRound` + `seenTitles` / `verify`），单次最多 6 个代理。

**节奏**：第二波结束时周额度 93%，要到 **2026-10-24 22:00 UTC** 才重置。按会话组约定，周额度超过 80% 时只跑风险高的一波，第三、四波等重置后再跑；每波不超过 6 个代理，开跑前和每个代理返回后都查用量。

| 波 | 内容 |
|---|---|
| 三（补覆盖与余项增量） | (a) C++ 收件箱、`id_segment_bootstrap`、`asset_op_system`、trade `asset_op_repo` 与 engine、friend 清扫、邮件清扫与 `mailadmin`（原第二波计划，未跑）。(a) 第二波提前收尾留下的未读部分：merge_zone 的 `route_store.go`、`route_publish.go`、`fence.go`、`relocate_run.go`、`unmerge.go` 正文、帮会合服围栏、合服后 ID 撞号与号段续接、`data_consistency_check`；login 的 loginqueue、dataloader、`node_cache` / `watcher`、`entergamelogic.go` :420 之后；字段保护的生成器其余部分、C++ 运行期整体替换持久组件的路径、`bag_marshal`；路由对账的 W1 发布失败语义、`route_read` / `route_reads`、`RegisterHome` 等正文。(b) player_lifecycle 未读段（交接取证、改派待确认表、EnterScene 应答分派、`HandlePlayerAsyncSaved` 等）与 `redis_manager` 改动；各业务持久组件写入口 vs 冻结闸 / 退出闸；帮会逻辑正文与 `k8s_zone_rollback.ps1`；组队匹配、评分排行与 go/db 的 `durable_enqueue` / `retry_stranded` 余项 |
| 四（复核与换视角） | (c) 第一轮 §4 的 low 复核（SanitizeSkillList 两区重复报告算一条，共 22 条；login 第 1 条已由第二波证实不成立，见 §4）；(d) 换视角连续查找（资产追踪、按故障、按入口，连续两轮无新发现才停）；对抗复核 r2-battle#1、r2-mz#1、r2-ps#1 及新出现的 high / medium |

- **从第四波撤下**：原计划对 r2-gate#1、r2-db#1、r2-sm#3 三条修复缺陷的复核。这三条与 r2-sm#1、r2-sm#2、r2-db#3 已由两个修复会话各自复核并落码（见 §5，未编译），改为在代码冻结后的增量审计（第一轮 §8 第 5 步）里查。
- **避开在途文件**：上述两个修复会话正在改 scene_manager、gate、go/db saveoutbox；第三、四波在它们交付前不审这些文件。
- **续跑方法**：见交接文档 handoff/data-overwrite-audit-r2-20261019（原 `docs/handoff/data-overwrite-audit-r2-20261019/README.md`，已清理，见 `ccf2840b2`）。工作流脚本副本在同一目录（`audit-workflow.js`）。换账号或换会话后不能用 `resumeFromRunId`，要全新运行，`args` 的填法见交接文档 §5。
- **待办（不在本会话范围）**：Java 版（`luyuan-java/xuanming-server-mmo`）同类审计，按该仓库 `AGENTS.md` 执行。

## 7. 证据与额度

- 第一波 4 个代理约 137.9 万子代理 token。开跑前 5 小时窗口 75%、周额度 74%；结束时 5 小时窗口 93%、周额度 78%（含同时在跑的其他会话）。
- 第二波：工作流 `wf_12bc0724-9b9`，6 个代理（只查找），工作流计 225.6 万子代理 token；另有 5 个收尾续跑实例约 136 万（见 §2"第二波的两份输出"），合计约 362 万。开跑前 5 小时窗口 21%、周额度 86%；结束时 5 小时窗口 45%、周额度 93%（含其他会话）。
- **教训**：给工作流里正在跑的代理发消息，不会让它提前收尾，而是另起一个续跑实例并行跑，费用翻倍。以后要压缩规模，应在开跑前就限定代理数，或直接停掉整条工作流。
- 代理完整返回保存在本会话转录里（工作流结果见该 run 的 `journal.jsonl`）；中间结论同步记在会话组共享笔记 `audit-r2-progress.md`。
- **2026-11-10 换视角查找第 2、3 轮**：没开工作流，用 Agent 工具直接起代理，提示照脚本 `PRE` 与 `D_ROUNDS[1]`、`D_ROUNDS[2]` 拼，复核照脚本 `verify` 的单视角口径。
  - 第 2 轮 3 个查找代理，约 206 万子代理 token（78.3 万、67.6 万、60.2 万），每个跑 26～28 分钟；周额度 2% → 24%。
  - 第 3 轮 3 个查找代理，约 174.5 万（58.4 万、55.2 万、61.0 万），每个 30～36 分钟；周额度 24% → 44%。
  - r2-ps#11 复核 1 个代理，约 32.5 万。
  - 各数都含同期其他会话的消耗（工作区里有十来个会话在并行）。按这个账号的实测，只读查找代理约每个 7% 周额度，交接里旧账号「约 1%」的口径已不适用。
  - 原始返回都已落进交接目录 `dsweep-round2-results/`、`dsweep-round3-results/`；会话草稿目录跨天会被清空，不放那里。
  - 只读核对：7 份转录里都没有 Edit / Write 调用，`git show` 没有重定向，%TEMP% 里没有仓库文件副本。


### 2026-10-23 r2-lc#1/#2：迟到消息实际反证与修复状态

本轮在本机专用 Redis 上用两个真实连接及完整 RESP 帧屏障确定复现：原 publish/outcome 与 conditional/A2 两种交错均在撤标记确认后复活同 owner 的旧 `E:t`。原 7 场景已全部跑完，缺陷合同严格红；其余 owner 推进/串行/其它族反证保留。此结果证明 Redis 消息交错，不冒称已重现完整 Scene 资产回档。

当前源码修复采用 `save_barrier.handoff_fence` 永久 E/S/N/A/K/T 下限和资格转换，覆盖原 SQL 入场确认→Activate、新旧加载、复用实体、交接发布、撤销、退出/疏散/弃载补写、B4/B5 和离线屏障恢复。特别是旧加载的读 prior 本身迟到时，提交点仍核原入场 generation；只加 UUID 或 expected-prior CAS 不足以闭合。撤销不依赖 mark 已经存在，不以 TTL 解冻；丢回包只重放发送前固定候选，旧回调不修改新实体。

状态分类：**真实缺陷已复现；生产与回归正在按完整合同修复，修后当前源尚未运行验证**。旧文中“只有 mark TTL 残余”与“先解冻后 best-effort 撤销安全”的描述不再作为当前设计保证。准确状态转换、同 E 新 instance 的可用性限制和恢复停写前提以 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) 本轮专节为准。原红、历史 C++ 2632 与 Unity Guild 234 原件各自保留，均不能转换成此修复的通过证明。

**2026-10-20～24 续做会话的证据与额度**：第三波第一批 `wf_25afca3a-e49`（4 路完成，字段保护 3a 一路两次撞额度失败后拆成两路重跑）；第二批 `wf_04bdef4c-8c2`（6 路）；第一轮 low 复核 `wf_1a59a221-163`（2 个 Sonnet）；修复 `wf_175199ca-4fb`（rr5 实现）、`wf_9e7dd193-c2e`（rr5 评审与修一轮）、`wf_f5a8989d-6d9`（lc 实现与评审，修一轮撞额度中断）、`wf_6be36517-646`（lc 修一轮续做）。各代理返回在本会话转录的 `journal.jsonl`。代理转录都核对过：查找与评审代理没有 Edit / Write 调用，也没有把 `git show` 重定向成文件；修复代理只改了各自范围内的文件，外加会话草稿目录里的一个 Lua 比对脚本。额度：换了三个账号，按会话组约定周额度过 80% 时停下，换视角查找推迟。
