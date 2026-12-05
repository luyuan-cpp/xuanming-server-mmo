# 数据覆写审计 r2·换视角查找第 5 轮（2026-12-04 开跑）

> 入口是 [r2 剩余工作交接单](../data-overwrite-audit-r2-remaining-handoff-20261127.md) §6。本目录存第 5 轮查找的任务说明、去重清单与四路原始结果。
> 审计正文：[data-overwrite-rollback-audit-r2-20261019.md](../../design/data-overwrite-rollback-audit-r2-20261019.md)。

## 1. 怎么跑的

- **基线**：2026-12-04，`main`，HEAD `067cc18fe`。工作区干净，只有三个子模块指针（`third_party/librdkafka`、`redis`、`sol2`）在途，不在审计范围。
- **模型**：Fable 5.2 Max（AGENTS §10.3）。开跑前用量：全部模型周额度 3%、Fable 周额度 5%（12-03 20:00 UTC 重置过）。
- **形式**：负责人 12-04 要求每路开一个窗口。四个窗口共用同一个检出，不开分支、不开 worktree；每个窗口只写自己那一路的结果文件。
  - 前几轮用 Workflow 脚本跑（`git show ccf2840b2:docs/handoff/data-overwrite-audit-r2-20261019/audit-workflow-wave34.js`）。这一轮把脚本里的 `PRE` 改写成 [brief.md](brief.md)，四路视角写在各窗口的派发提示里，抄在下面 §2。
  - 最先派的是四个后台子代理，负责人随即改口要窗口，子代理刚起步就停掉了，没有产出，也没留下文件。
- **只跑查找**。新出的 high / medium 另开窗口做对抗复核（写的人与复核的人分开），成立的再修。

## 2. 四路视角

| key（窗口名） | 视角 | 结果文件 |
|---|---|---|
| `fresh-eyes-save`（`r5-save`） | 自由视角：从 C++ 存盘快照组装到 go/db 写 SQL 的整条链，挑最可能出错的三个接缝深挖。链路：持久组件 → 快照组装、未知字段携带与盖戳 → `PlayerStoreClient` 发 Save、回执、重试与提交水位钩子 → go/db `playerstore` 判定表与 Save 事务 → 审计发件箱与资产流水 → 各触发点（定时、退出、交接、跨区传送、身份不确认补存、计划排空、关机） | `fresh-eyes-save.json` |
| `fresh-eyes-load`（`r5-load`） | 自由视角：从 login 加载、scene_manager 落点到 scene 建实体的整条链，挑最可能出错的三个接缝深挖。链路：login 排队与进场 → 账号与角色目录、落点解析（别名合服、角色护栏）→ EnterScene、owner_epoch、`handoff_fence`、重入屏障 → scene 准入、LoadAndClaim、投影与建实体 → gate 绑定与会话 → 顶号、重连、换场景节点、跨区传送、计划排空 | `fresh-eyes-load.json` |
| `fresh-eyes-asset`（`r5-asset`） | 自由视角：所有跨服务资产流转（交易托管合同、邮件、收件箱、帮会、锦标赛与生死状结算、商城、资产通道与人工终结、GM 回收、11-26 之后新落的发资产代码），挑最可能出错的三个接缝深挖。顺带核实两处线索：① 官方订单的 `CREATE_REFUND` 不等 trade kind-1 合同的结局；② `applyJianghuDuelResult` 查档案失败按 owner_revision=0 入账、取处理时刻的 owner_revision | `fresh-eyes-asset.json` |
| `partition-core`（`r5-partition`） | 按故障：对六个旧核心机制做网络分区推演（第 4 轮没重做）：player_store 写权、`handoff_fence` 与 owner_epoch 铸造、发号器、写者名册、shardowner 与按片分工、muduo 半开连接。逐个推演单边分区、对称分区再愈合、etcd 少数派与租约恢复、TiDB / Redis 一侧不可达、RPC 超时后实际成功、TCP 半开、时钟不同步；每种回答：有没有双写者、已确认的数据会不会丢或被旧载荷盖掉、同一个号会不会发两次、愈合后谁算数 | `partition-core.json` |

## 3. 本目录的文件

- [brief.md](brief.md)：四路共用的任务说明（只读约束、机制现状索引、不复审范围、已定案行为、严重度、方法、输出格式）。
- `dsweep-round5-args.json`：去重清单 133 条 = 第 3 轮 104 条 + 第 4 轮 17 条 + 修复时查出的 5 条 + 11-19 / 11-20 评审修正 7 条。
- `<key>.json`：各路原始结果（`findings` / `excluded` / `unread` / `coverage`），由各窗口自己写。
- [review-brief.md](review-brief.md)：独立复核的共用说明与四块的范围；`review-<key>.json` 是各块的复核结果。
- `dsweep-round6-args.json`：第 6 轮用的去重清单 141 条 = 上面 133 条 + 第 5 轮的 8 条。

## 4. 结果

2026-12-04 四路都回来了。8 条：没有 high，medium 3 条，low 5 条。发现表、各路结论与没做完的事写在 r2 文档 §3.13，逐条状态在它的 §5.0。

| 路 | 发现 | 编号 | 查找窗口当场改了没有 |
|---|---|---|---|
| `fresh-eyes-save` | 1 条 low | r2-ds#3 | 改了；残余 1 待做 |
| `fresh-eyes-load` | 0 条（排除 57 处） | — | 没有要改的；一项加固留给负责人定 |
| `fresh-eyes-asset` | 6 条：medium 3、low 3 | r2-mall#2、r2-guild#2、r2-gift#1；r2-mall#3、r2-jh#4、r2-guild#3 | 4 条改了；r2-gift#1 只写了设计；r2-guild#3 没改。**12-05 补**：r2-guild#3 与 r2-mall#2 的两处残余已改（未编译），r2-gift#1 的改造窗口接着做；复核说明甲、乙两块的「遗留项」已改成复核项 |
| `partition-core` | 1 条 low（已登记变种） | r2-sm#4 | 改了；世界频道改派的同类复核待做 |

- 查找窗口本来只报不修。负责人当天在各窗口里直接要求查出的问题现在修、都在 `main` 上，所以改了代码。全部未生成、未编译、未运行。
- **独立复核还没做**。复核说明是 [review-brief.md](review-brief.md)，分甲（官方订单合同与商城人工单）、乙（帮徽买断与生死状归属冻结）、丁（外观目录投影，只读）、戊（本区判死复核，只读）四块，主会话提了三张任务卡（丁、戊合一张），等负责人启动。结果写成本目录的 `review-<key>.json`。
- 用量：查完第 5 轮时本周 Fable 额度 59%、全部模型 30%（开跑前 5% 与 3%），12-10 20:00 UTC 重置。
- 当天放仓库的固态盘掉线三次（08:04、08:43、10:02）。恢复后核对过：`main` @ `067cc18fe`、`git fsck --full` 无错误、四份结果文件与各窗口留在 C: 盘的副本逐字节一致。

## 5. 跑第 6 轮时

- 规则是连续两轮没有新发现才停。第 5 轮有新发现，就照第 4 轮的路子修完，再跑第 6 轮。
- 沿用 [brief.md](brief.md)：改 §1 的基线，§4「不复审」补上第 5 轮的修复，去重清单用 `dsweep-round6-args.json`（复核再查出新问题先追加进去）。
- 旧脚本的 `D_ROUNDS` 五组视角到第 5 轮已经用完，第 6 轮的视角开跑时另定。候选：各路结果原件 `unread` 里没读完的段落；11-26 以后新落的发资产代码全量（全城同乐耗材、激励视频、名匠代打分成、月卡与旅行卡、神秘商人、三项扩容便利）；收件箱的投递、确认与游标推进；过户与删角对各服务挂起全集的逐项对照；两套人工工具之间的互锁（第 5 轮的 r2-mall#3 就是这一类）。
- 第 5 轮四个窗口加主会话用掉本周 Fable 额度约 54 个点。第 6 轮开跑前先看额度、向负责人说明用量。
