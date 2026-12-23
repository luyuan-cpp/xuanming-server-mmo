# 客户端请求幂等键：场景服经济操作的去重账本（随存档落盘）

**Created:** 2026-11-05
**状态:** 服务端与客户端代码没有待写的部分（2026-11-19 核对）。
- 服务端：三处接入点是神秘商人购买、新建加点方案、强化，强化接在「数据覆写审计 R2 交接」会话交付的 `expected_level` 之上。2026-11-06 负责人定「改成存盘」，账本是玩家存档字段 25。代码随 `a8af9372d` 入库；2026-11-08 Codex 的 `build/verification/naming-audit-20261108/` 跑过 §8 的单测：`bag_test` 932 条通过、0 条失败、2 条跳过（跳过的与本功能无关；本功能新增的 40 条全是 OK），`cross_zone_test` 458 条通过。
- 2026-11-17 Gemini 在同一本账本上加了装备打造、材料自选两种请求（§4），规则写在 [equipment-eight-slot-implementation.md](equipment-eight-slot-implementation.md)。
- Unity 客户端：2026-11-12 按 §6 与交接文档落码并入库（客户端仓 `2978c807`）；2026-11-17 Codex 离线编译客户端全部运行时源码无错（`docs/PROGRESS.md` 同日「装备材料自选端到端」条）。
- robot：三个冒烟 2026-11-13 改完并入库（`6914a1af8`），同日 Codex 合并 main 后 robot 全包测试通过。三条冒烟还没在 dev 环境跑过（§8 第 6 步）。
- 遗留的三个「可选后续」2026-11-19 逐条定案为不做：给其余请求加幂等键（§1）、账本自动修复（§5.2）、跨连接自动重发（§6）。
- Java 版待做（§7）。

**任务来源:** 负责人 2026-11-05：「玩家经常做一些和经济相关的，比如使用道具，服务器响应没回来，它又对着原来道具使用一次……玩家真正意图是只使用一次」。同键换参数要拒绝（「防客户端 bug 把旧键用在新操作上 这个也要」），防重和幂等「这两个也要」。11-05 先定「不要存盘，也不要太复杂」；11-06 问「如果存盘的话怎么弄最标准，能搞成一个配置存不存盘吗」，看过 §5.3 的取舍后定「改成存盘」，不做开关。
**关联:** [client-rpc-callback.md](client-rpc-callback.md)（§2.2：结果未知时复用业务幂等键重发）、[client-request-ordering.md](client-request-ordering.md)（§4.8：`gate_call_seq` 不能当幂等键；§5.2 I5：gate → scene 超时回 1003、不重发）、[data-overwrite-rollback-audit-r2-20261019.md](data-overwrite-rollback-audit-r2-20261019.md)（r2-equip#1）、[equipment-enhance-inlay.md](equipment-enhance-inlay.md)、[mystery-merchant.md](mystery-merchant.md)、[ecs-component-access-rules.md](ecs-component-access-rules.md)、[player-save-direct-commit.md](player-save-direct-commit.md)（存盘分行）、帮会经济的同类先例 `go/guild/internal/logic/economy_logic.go` 的 `withClientRequest`。

## 0. 结论

- 服务端分不清「玩家真想做两次」和「回包没到又发了一次」，只有发起方知道两条请求是不是同一次操作。所以由**客户端给每次操作生成一个键**，所有重发都带这个键，服务端按 (玩家, 键) 去重。
- 场景服给每名玩家记最近 32 个键，**作为玩家存档的一个字段**（`player_database.client_request_ledger = 25`），和它保护的货币、背包、限购记录同一次存盘提交。不建表、不写新 SQL、不进 Redis。崩溃回档、下线重登、跨节点迁移之后，带原键的重发照样认得出来。
- 同键同参数：不再执行，回首次结果（推不出来的部分存在账本里，其余取当前状态），并标 `replayed = true`。重复的请求不会执行（防重），客户端也知道第一次成了（幂等）。
- 同键换了参数或换了接口：回 `kInvalidParameter`，不执行。这一条防的是客户端缺陷把旧键用在新操作上。
- 账本缺失或加载校验不过：带键的请求回 `kServiceUnavailable`，不执行（fail-closed）；不带键的照常。
- 键为 0 表示旧客户端，行为与加字段之前完全相同。
- 2026-11-17 起，这本账本的组件里还放着装备打造的水位 `forge_revision` 和材料自选的额度 `material_reward`（含玩家没领的余额）。它不再只是去重记录，任何时候都不能整体清空（§5.2）。

## 1. 问题

- 客户端到 gate 是 TCP，gate 到 scene 的 RPC 不会自己重发；gate 等 12s 没回包就给客户端回 1003「结果未知」（`client-request-ordering.md` §5.2 I5）。第二条请求只可能来自客户端：玩家又点了一次，或者客户端按 `OutcomeUnknown` 重发。
- 信封里的 `ClientRequest.id` 按连接自增、每次发送换号、重连后从 1 重数；gate 的 `gate_call_seq` 按调用编号。两者都不代表「同一次操作」，不能当幂等键（`client-request-ordering.md` §4.8、`client-rpc-callback.md` 附录 A）。
- 场景服里会扣资源的客户端请求逐个核过。2026-11-05 初核；2026-11-19 按当前代码重核，范围是 scene 里全部 `CurrencySystem::DeductCurrency` 调用点和全部会改状态的客户端 RPC：

| 接口 | 扣什么 | 重复的第二条会怎样 | 结论 |
|---|---|---|---|
| `EnhanceEquip` | 金币、材料，掷骰 | 掷骰失败且不掉级时等级不变，同一个 `expected_level` 仍被受理：再扣一次、再掷一次 | 接入 |
| `BuyMysteryMerchantGoods` | 货币；发物；记限购 | 限购没满就再买一份 | 接入 |
| `CreateAttributeScheme` | 金币 | 方案数没到上限就再建一个、再扣一次 | 接入 |
| `RetrieveTemporaryItems` | 不扣（临时格搬回背包） | 物品已不在临时格，`kBagTemporaryItemNotFound`，两个包都不动 | 不接入（R2 那批新增，按设计天然防重） |
| `InlayGem` | 宝石 1 颗 | 孔已占用，拒绝 | 不接入：前置状态挡住 |
| `RemoveGem` | 免费 | 孔已空，拒绝 | 不接入 |
| `EquipItem` / `UnequipItem` | 不扣 | 物品已不在原处，拒绝 | 不接入 |
| `ResetAttributePoints` / `ResetPetPoints` | 金币 | 已没有可洗的点，`kAttributeNothingToChange` / `kPetNothingToChange` | 不接入 |
| `RenamePet` | 金币 | 同名不收钱，`kPetNothingToChange` | 不接入 |
| `UpgradeSkill`（人物与宝宝） | 金币 | `expected_rank` 对不上，整笔拒绝 | 不接入 |
| `AllocateAttributePoints` / `AllocatePetPoints` | 不扣 | 传的是目标值，重放结果不变 | 不接入 |
| `ClaimMissionReward` | 发奖 | 领过之后不再可领，拒绝 | 不接入 |
| `ClaimActivityVitalityReward` | 发奖 | 自带持久 `request_id` 账本（`player_activity.cpp`） | 已有 |
| `CommitEquipmentCraft`（11-13 之后新增） | 材料；造物或装词条 | 键必须非 0。同键回首次结果；回执被挤出账本后，凭 `forge_revision` 水位回 UNKNOWN，不重做 | 已接入：种类 4 |
| `ClaimEquipmentMaterialReward`（11-13 之后新增） | 领取额度；发料 | 同上，水位是 `material_reward.revision` | 已接入：种类 5 |
| `BuyPet`（11-13 之后新增） | 金币 | 请求带服务端给的购买序号。重发同一序号回上一笔的结果，更旧的序号拒绝（`PetSystem::BuyPet`，记在宝宝存档里） | 不接入：自带序号 |
| `SavePetEntries`（11-13 之后新增） | 条目点 | 自带 `request_id` 与 `state_version`，同一请求号回上一次的结果 | 不接入：自带 |
| `RenameAttributeScheme` / `SwitchAttributeScheme` / `SortBag` / `AcceptMission` / `TravelToZone` | 不扣 | 没有可重复扣的东西 | 不接入 |

「不接入」的几个靠前置状态做到了防重，但重复的那条拿到的是一个拒绝，不是首次结果。**2026-11-19 定案：不给它们加幂等键。** scene TCP 路径同一连接先进先出，首次的回包总先到；结果不明时客户端对这些操作不重发、只重拉快照，那个拒绝不会被当成首次的结果。以后新加的请求如果会扣资源、又没有前置状态挡住重复，必须带 `client_request_id`，按 §3.4 接入。

仓库目前没有「使用道具」的客户端协议（`bag_system.h:345` 只留了接入口的注释）。以后加的时候必须带 `client_request_id`，按 §3.4 接入。

## 2. 契约

### 2.1 客户端

1. 玩家每发起一次操作，生成一个非 0 的随机 64 位数作键。要用密码学或高质量随机源，不能用自增号，否则重装或换设备后会撞号。
2. 这次操作拿到**明确结果**之前，所有重发都带同一个键，其余字段原样不变。明确结果指成功，或带 tip 的拒绝。重发包括：超时、断线重连、gate 回 1003，以及回包没到时玩家又点了同一个按钮、点的还是同一个对象。
3. 拿到明确结果之后才换新键。之后再点就是新的一次操作。
4. 收到 `replayed = true`，按「首次那一次已经成功」处理：套用回包里的快照，不提示失败。
5. 同一个键收到 `kInvalidParameter`，说明客户端有缺陷：要么把旧键用在了新操作上，要么请求参数本身不合法（服务端在查键之前就拒了）。两种都按缺陷记日志，日志里两种都写上、不断言是哪一种（2026-11-26；之前写死「key reused」，参数不合法时会误导排查）。
   - 没有给「键复用」单独发一个码：服务端约 35 处调用点各自把 `kMismatch` 映射成 `kInvalidParameter`，两版服务端都要改、客户端 8 处调用点跟着改，换来的只是日志更准；业务处理两种情况本来就一样（按拒绝收尾）。
6. 服务端记录随存档走，重连之后、甚至换了节点之后带原键重发都是安全的，前提是这个键还在账本里：没有被同一玩家之后 32 次以上带键的操作挤出去（§2.2 第 7 条）。客户端只在同一条连接上自动重发，重连之后重拉快照给玩家看，原因见 §6。

### 2.2 服务端

| 业界规则 | 本实现 |
|---|---|
| 1. 键由发起方生成 | 客户端生成 `client_request_id`，服务端不发号；信封 id、`gate_call_seq` 不算 |
| 2. 按用户隔离 | 账本是玩家存档的字段，范围是 (玩家, 键) |
| 3. 存参数指纹，同键换参数拒绝 | 指纹 = 请求清掉键之后做确定性序列化，取 SHA-256 的前 16 字节；同时比较接口种类；不同就回 `kInvalidParameter`，不执行 |
| 4. 存首次结果 | 记录里存从当前状态推不出来的部分：强化的成败与等级、新建的方案号；背包、货架、面板取当前状态；应答标 `replayed` |
| 5. 同键并发不并行执行 | scene 单线程，同一玩家的请求逐条同步执行，首次执行完之前重发不可能开始，所以不需要「处理中」状态。接入点改成等下游再回包（`RpcDoneCallback::Adopt`）之前，必须先补上这个状态。入口的「先读组队权威再派发」（2026-12-18，[team-system.md](./team-system.md) §F.2 末）不在此列：等的是 handler 开始之前的那次读，handler 自己仍然同步做完；首次还在等读时来了重发，两条各自读完再逐条执行，后执行的按重放作答 |
| 6. 去重记录与效果一起提交 | 同一次同步调用里先生效、后记键，中间不让出 EventLoop；账本与货币、背包同在 `player_database`，同一次存盘提交（不变量 I3） |
| 7. 有保留期 | 每名玩家最近 32 条，满了淘汰 seq 最小的；客户端用随机 64 位键，保留期内不会重复 |
| 防重 | 同键同参数的重发不执行 |
| 幂等 | 重发拿到首次结果，并标 `replayed` |

## 3. 实现

### 3.1 存储

- 协议：`proto/common/component/client_request_ledger_comp.proto`。
  - `ClientRequestRecord { key, kind, fingerprint, seq, 首次结果 }`。首次结果按种类各用各的字段：强化是 `enhance_success`、`enhance_level`；新建方案是 `created_scheme_id`；装备打造是 `equipment_item_id`、`forge_revision`；材料自选是 `material_reward_revision`、`crafting_material_count`、`enhancement_stone_count`。
  - `ClientRequestLedgerComp { records, next_seq, forge_revision, material_reward }`。后两项是 2026-11-17 装备功能加的：打造的水位，以及材料自选的额度（当日已得、没领的余额、领取水位）。它们放在这里，是为了和回执同一次校验、同一次存盘。
- 存档字段：`player_database.client_request_ledger = 25 [(OptionPersistGroup) = 7]`，放 WALLET 组。带键的操作都会改货币，这一行本来就要写，不会让存盘多写一行。投影成行是按描述符通用做的（`player_store_projection.cpp`），不用另外登记；混版本台账由 proto 生成器发世代号。
- 组件类别是「持久数据」（`ecs-component-access-rules.md`）：
  - 唯一创建点是 `PlayerDatabaseMessageFieldsUnmarshal`：无条件挂上，原样拷入，不在加载时整理。然后跑 `client_request_ledger::Validate`，不过就挂运行时标签 `ClientRequestLedgerInvalidComp`。标签照 `PlayerInboxLedgerInvalidComp`：不阻断登录、不改写原数据。加载时不清空、不修复，原因与判坏之后的处置见 §5.2。
  - `PlayerDatabaseMessageFieldsMarshal` 用 `FindPersistedComp` 取它，缺了就整份拒存，位置在 currency 那一对 `CopyFrom` / `SaveToProto` 之外。
  - 接入点只 `try_get`，任何路径都不懒建。
- 不用为它额外触发存盘：效果和记录在同一份快照里，哪一次存盘都是一起存，要丢也一起丢。

### 3.2 账本（`cpp/libs/services/scene/player/system/client_request_ledger.{h,cpp}`）

- 对 proto 的纯函数，放在 `namespace client_request_ledger`，照 `asset_op_ledger` 的写法：
  - `Check(ledger, key, kind, fingerprint, result)` 返回 `kNew`、`kReplay` 或 `kMismatch`。
  - `Remember(...)`：先淘汰到不足 32 条（按 seq，不按下标），再追加，seq 取 `next_seq`，旧存档的 `next_seq = 0` 按 1 处理。
  - `Validate(ledger)`：条数超过 256，键为 0 或重复，指纹不是 16 字节，seq 为 0、重复或不小于 `next_seq`，任一条成立都判坏。2026-11-17 起还校验装备那两部分：材料额度要自洽（当日已得不超上限、是每场份数的整数倍、游戏日对齐）；打造和领取的回执里，水位不为 0、不超过账本当前水位、互不重复。**不校验种类**：新版本写进来的种类原样携带，同一个键再来时按「种类不同」拒绝。256 这个上限比容量宽，将来下调容量时旧存档不会被判坏。
- `ClientRequestKind` 的值随存档落盘，**不可重排、不可复用**，删掉的种类留空号：1 强化、2 神秘商人购买、3 新建加点方案、4 装备打造与首次装词条、5 材料自选领取、6 挂机月卡开通（2026-11-19），0 不合法。最后一项是 `kCount`，名字表用 `static_assert` 对齐。
- 指纹算法随存档落盘，是契约，不能改：清键之后做确定性序列化（`SetSerializationDeterministic`），再取 SHA-256 的前 16 字节。序列化写法照 `service_call_auth::Digest`。请求以后加字段会自动算进指纹。

### 3.3 接入层（`namespace client_request_dedup`）

- `Check`：
  - 键为 0 时答 `kNew`。
  - 挂着失效标签，或组件不在（加载不变量被破坏），答 `kUnavailable`，并打 `metric=client_request_unavailable` 日志（`reason=ledger_invalid` / `ledger_missing`）。
  - 其余情况交给纯函数。命中打 `metric=client_request_replay`，冲突打 `metric=client_request_mismatch`。日志里有 player_id，它不当指标 label。
- `Remember`：键为 0 时什么都不做。组件不在或已判坏时打 ERROR、不写；正常走不到，因为 `Check` 已经按 `kUnavailable` 拦下了。

### 3.4 接入顺序（每个接入点相同）

1. 取 `key = request.client_request_id()`。为 0 时跳过第 2、4 步。
2. **在一切依赖状态的校验之前** `Check`。这些校验包括战斗中、冻结、余额、物品在不在、轮次对不对、乐观比较。首次已经成功，状态已经变了，重放要是先过这些校验，会被拒掉，客户端就以为第一次也失败了（帮会同理，见 `withClientRequest` 第 1 道）。
   - `kReplay`：按首次结果加当前状态组应答，标 `replayed`，直接返回。
   - `kMismatch`：回 `kInvalidParameter`，直接返回。
   - `kUnavailable`：回 `kServiceUnavailable`，直接返回。
3. 走原流程。
4. 原流程**返回成功之后、组应答之前** `Remember`。应答组不出来（快照建不出来）也照样记，因为操作已经生效了。

检查放在能看到整个请求的那一层：神秘商人的 `PlayerMysteryMerchantSystem::Buy` 本来就接收整个请求，放在系统里；强化和新建方案的系统函数只拿到拆开的参数，放在 handler 里。

### 3.5 只记成功

业务拒绝没有副作用，不记，同一个键重发会重新判定。提交段里本来就转人工处理的异常分支也不记：神秘商人的 `[UNPAID_GRANT]`，强化的 `[ENHANCE_PARTIAL]` 和 `[INSTANCE_LOST]`。这些分支返回错误码，客户端按明确结果处理，会换键；只有那条回包又恰好丢了，重发才会按新的一次操作判。这和没有去重时的行为一样，也受限购等前置约束。

### 3.6 体积

一条记录约 40 字节（键 9、种类 2、指纹 18、seq 约 3、结果约 4，另加字段头）；装备打造的回执多一个物品号和一个水位，约 55 字节。每名玩家最多 32 条，五种请求共用这 32 条，所以 WALLET 行最多多约 2KB。只有执行过带键请求的玩家才有记录。

## 4. 接入清单

| 接入点 | 位置 | 首次结果 | 状态 |
|---|---|---|---|
| 神秘商人购买 | `PlayerMysteryMerchantSystem::Buy`：入口在 `valid(player)` 之后查账；成交后 `Remember`；成功组应答抽成 `FillSuccessReply`，供首次与重放共用 | 无（货架与背包取当前） | 2026-11-08 单测通过；robot 冒烟未跑 |
| 新建加点方案 | `SceneAttributeClientPlayerHandler::CreateAttributeScheme` | `created_scheme_id` | 2026-11-08 单测通过；robot 冒烟未跑 |
| 强化 | `SceneBagClientPlayerHandler::EnhanceEquip`：先查键，命中就重放；没命中才进 `PlayerEquipSystem::Enhance`（里面有 `expected_level` 乐观比较）。指纹含 `item_id` 与 `expected_level` | `enhance_success`、`enhance_level` | 2026-11-08 单测通过；robot 冒烟未跑 |
| 装备打造 / 首次装词条（种类 4） | `PlayerEquipmentV1System::Commit`。键必须非 0。同键换参数回 REJECTED；账本不可用回 UNKNOWN；回执被挤出后，请求里的 `expected_forge_revision` 对不上账本水位，回 UNKNOWN，不重做 | `equipment_item_id`、`forge_revision` | 2026-11-17 Gemini 落码；规则与验证状态见装备设计稿「第三批」 |
| 材料自选领取（种类 5） | `PlayerEquipmentMaterialRewardSystem::Claim`。同上，水位是 `material_reward.revision` | 领取水位、两种材料各领了多少 | 2026-11-17 Gemini 落码；见装备设计稿「第四批」 |
| 挂机月卡开通（种类 6） | `AfkPassSystem::Buy`（`afk_pass.cpp`）。键必须非 0；查账排在规则表、报价、冻结、叠加上限、余额之前；扣灵石、写到期、记键在同一次同步调用里。指纹含报价（币种、价格） | 无（月卡状态取当前，[挂机月卡](afk-monthly-card.md) §4.1） | 2026-11-19 落码，未编译 |

后两种与前三种有两处不同，都写在装备设计稿里：它们先在账本的副本上记账、校验通过再换入，和背包改动同一次提交；它们的应答带 `outcome` 与 `durable`，客户端把整份请求存在本地，重启后带原键重发。

协议字段：

- `BuyMysteryMerchantGoodsRequest.client_request_id = 8`，`BuyMysteryMerchantGoodsResponse.replayed = 4`。
- `CreateAttributeSchemeRequest.client_request_id = 2`，`CreateAttributeSchemeResponse.replayed = 4`。
- `EnhanceEquipRequest.client_request_id = 3`（2 是 R2 会话的 `expected_level`），`EnhanceEquipResponse.replayed = 6`。

项目未上线，新加的字段不涉及存量兼容。

强化同时有两道保护，各管一段：
- 幂等键：管「同一次操作的重发」。
- `expected_level`：管「客户端手里的等级过期了」，以及被挤出账本的旧键。

## 5. 已知窗口与取舍

### 5.1 改成存盘之后关掉的窗口

11-05 的内存版在三种情况下会把同一个键当成新操作：玩家下线重登，跨节点迁移，scene 进程重启或崩溃。崩溃时还有一个更隐蔽的窗口：首次效果已经随上一次存盘落库，键却丢了。改成存盘之后，记录和效果同生同死：

- 正常存盘：两者一起写进库。
- 崩溃回档：两者一起退回到上一次存盘的时刻。如果首次效果没落库，重发再执行一次是对的；如果落库了，记录也在，重发会被识别为重放。

### 5.2 仍然存在的窗口

- **被挤出账本**：一名玩家在一次操作结果未知期间，又成功执行了 32 次以上带键的操作（五种请求合计），最早那个键会被淘汰。强化、神秘商人购买、新建方案的重发会被按新操作判，退化成没有去重时的行为，不会凭空多发东西；强化另有 `expected_level` 兜着。装备打造和材料领取另有水位，被挤出后回 UNKNOWN，不会重做。
- **提交段的异常分支**（§3.5）：本来就转人工处理，不记键。
- **账本判坏**：这名玩家带键的强化、神秘商人购买、新建方案一律回 `kServiceUnavailable`、不执行；装备打造和材料领取回 UNKNOWN、不执行。其余玩法和登录不受影响，直到修复。
  - 信号：加载时打一条 ERROR `[ClientRequest] metric=client_request_ledger_invalid source=loader`，带 `player_id` 与 `reason=`；之后每次带键请求打一条 WARN `metric=client_request_unavailable reason=ledger_invalid`。Loki ruler 接线之前，值班固定查询（与收件箱同一个流选择器，见 `deploy/k8s/player-inbox-alerts.yaml` 文件头）：`count_over_time({job="cpp_nodes", service="scene"} |= "[ClientRequest]" |= "metric=client_request_ledger_invalid" [10m]) > 0`。
  - `reason=ledger_missing` 不是数据问题：持久组件没挂上，是加载代码的缺陷，修代码，不动存档。
  - 处置（2026-11-19 定案，取代 11-13 那一版）：
    - **任何时候都不许整体清空。** 原因有三条。账本里每条记录都是一次已经生效的操作（只记成功，§3.5），清空之后带旧键的重发会再执行一次。组件里还有 `forge_revision`、`material_reward.revision` 两条水位和玩家没领的材料余额，清空会让过期的打造、领取请求重新可执行，还会抹掉没领的额度。客户端把打造和材料领取的请求存在本地，隔天重启仍会带原键重发。11-13 那一版允许「玩家离线、且客户端只在同一条连接上重发」时清空，这两个前提 11-17 起都不成立，那段已删。
    - **判坏之后保持不可用，不做自动修复，也不预先做通用修复工具。** 账本只由本功能和装备打造、材料自选的代码写入，判坏只可能来自缺陷。坏成什么样取决于那个缺陷，事先写好的通用规则对不上。有的坏法根本说不清原请求是什么，这时回「服务不可用 / 结果未知」才是实话。11-13 那一版列过一套逐条修法，其中「指纹坏了就改成全零，按换了参数拒绝」对装备两种请求是错的：它们把「换了参数」回成 REJECTED，意思是这次没有动资产，而首次其实已经成功。那套修法已删。
    - 修复顺序：先把原账本留存进工单，定位并修掉缺陷，再按这一次的坏法写定向修复。定向修复守四条：键不为 0 的记录一条不删；`next_seq`、`forge_revision`、`material_reward.revision` 只升不降；没领的余额和当日已得不凭空增减，改动要对得上战斗结算记录；修完必须能过 `Validate`。
    - 项目上线前出现判坏：修掉缺陷后清库，不写数据修复。
  - 这一点和收件箱账本一致：那边同样禁止清空（`player-inbox-runbook.md` §10.4）。

### 5.3 为什么不做成开关（负责人 2026-11-06 定）

开关能做：启动时读一个配置项，关掉时这个字段写空、加载时忽略。两个方向切换都安全，账本只起保护作用，切换不会改坏任何数据。不做的理由：
- 去重是正确性功能，正确性不该取决于配置。
- 两种模式都得测、都得讲清楚。
- 关掉只省约 1KB，却把 §5.1 的窗口放了回来。
- 项目没上线，也不需要上线用的急停开关。

### 5.4 客户端缺陷导致的同参数复用

客户端把旧键用在一次**参数完全相同**的新操作上，服务端分辨不出来，会按重放处理：这一次什么都不做，回 `replayed`。比如对同一件装备再强化一次，`expected_level` 又恰好没变。这正是第 3 条规则「每次操作一个新键」要防的事，只能靠客户端遵守契约。

## 6. 客户端（Unity）

2026-11-06 负责人授权出细则交 Gemini 实施，细则见 交接文档（原 `docs/handoff/client-request-idempotency-unity-20261106.md`，已清理，见 `ccf2840b2`），那份文档写明了改哪些文件、哪几行、用例和验证命令。规则摘要：

- 三个调用点原本就有单飞：回包没到时再点不发第二个包。这一条保留；不为第二次点击生成新键。
- 每次点击（本地检查都过了之后）生成一个新键，写进请求。生成方法与帮会经济共用一个实现（`ClientRequestKeys.TryCreate`，照 `GuildClient.EconomyRequestId`）。
- 结果不明（`rpc timeout` 或信封 1003）、连接没变、还没重发过时：原样重发一次（同一个键、其余字段不变）。重发也不明，就走各调用点现有的「结果未知」收尾。
- 断线、连接换了：不重发，重拉快照，让玩家看过结果再决定。**2026-11-19 定案：强化、神秘商人购买、新建方案不做跨连接、跨 App 重启的自动重发**，原因有三条：
  - 这三种操作的结果在重拉的快照里都看得见（等级与金币、货架已购数与背包、方案列表）。玩家不会被误导，也不会被重复扣费。
  - 自动重发会在玩家没有再次确认的情况下，隔了很久执行一笔旧操作。强化有 `expected_level` 挡着，购买有轮次号挡着，新建方案没有任何前置状态挡着：隔天重启就会凭一个旧请求再扣一次金币。
  - 装备打造和材料领取做了跨重启恢复，是因为它们的请求里带水位（`expected_forge_revision`、`expected_revision`），过期的请求服务端认得出来，回 UNKNOWN 而不是执行。这三种请求没有这样的水位。
- `replayed = true` 按成功处理：它就是首次的结果，玩家之前没看到过。
- 强化请求同时要填 `expected_level`（`equipment-enhance-inlay.md` §6.1），否则强化过一次的装备会一直被拒。

## 7. Java 版（AGENTS §12）

改的是客户端可见协议，Java 版要对齐：`game-proto` 同步这几个字段，Java scene 的神秘商人购买、新建加点方案、强化按同一顺序接入。账本放进 Java 的玩家状态，和货币同一次围栏写。状态：**Java 待做**，登记在 Java 仓 `PARITY.md`。

## 8. 验证（交 Gemini）

1. 前提：R2 会话那一批在 `data/tip/Tip.xlsx` 新加的码（`EquipEnhanceLevelChanged` 和三个临时格的码）要先导表，强化用例用到 `kEquipEnhanceLevelChanged`。导表按 `AGENTS.md` §4 第 4 条。
2. 协议：在仓库根执行 `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run -ConfigPath tools/proto_generator/protogen/etc/proto_gen.no-unity.yaml`。客户端未授权，所以用 no-unity 配置。生成之后核对以下几处：
   - `cpp/generated/proto/proto.vcxproj` 里有新的 `client_request_ledger_comp.pb.cc`。生成器会维护这个工程，不要手改。
   - `proto/persist_schema_gen.txt` 登记了字段 25 和新消息的字段。
3. 编译：按 `AGENTS.md` §10.1，`msbuild game.sln /m:1 /p:Configuration=Debug /p:Platform=x64`。改了 scene 库，测试工程链接的是预编好的 `scene.lib`，要先编库再编测试。
4. 单测：
   - `bag_test.exe --gtest_filter=ClientRequestLedgerTest.*:ClientRequestDedupTest.*:ClientRequestAttributeSchemeTest.*:PlayerMysteryMerchantTest.*:PlayerEquipTest.Enhance*:PersistRoundTripTest.*:PlayerFeaturePersistenceTest.MarshalRefusesWhenAnyPersistedComponentIsMissing`。
   - 强化的 4 条新用例：`EnhanceResendWithTheSameClientKey*`（2 条）、`EnhanceWithAClientKeyReusedForAnotherOperationIsRefused`、`EnhanceRefusedForGoldDoesNotRememberTheClientKey`。
5. 回归：`bag_test.exe` 全量；`cross_zone_test.exe` 全量（它的手搭玩家补了新组件）。
6. 冒烟：三个冒烟场景（强化、神秘商人、新建方案）2026-11-13 已按交接文档（原 `docs/handoff/client-request-idempotency-unity-20261106.md`，已清理，见 `ccf2840b2`） §8 改完：每个都加了「同一个键原样重发一次」，神秘商人另加了「重登后带原键重发」。2026-11-13 Codex 合并 main 之后 robot 全包测试通过，本批新加的 6 个纯函数用例在这个包里；当时的日志放在系统临时目录，仓库里没有留原件。三条冒烟还没在 dev 环境里跑，命令见 `docs/PROGRESS.md` 2026-11-13 条目。项目未上线，跑之前清空玩家数据：新建方案那一步要求账号还没开满方案。强化冒烟里镜像的表值 2026-11-19 对过：11-17 装备改版对物品表和强化表只追加了行，1101、强化石、三种宝石、前 12 级强化和孔位表都没变。
7. 通过标准：全绿；三个冒烟的退出码都是 0。失败时保留第一个失败用例名和断言原文，不改断言、不连续重试。

## 9. 变更记录

- 2026-11-05：初稿，只放内存。落码神秘商人购买、新建加点方案；强化待接。
- 2026-11-06：
  - 强化接入（`client_request_id = 3`、`replayed = 6`），接在 R2 会话的 `expected_level = 2` 之上。
  - 工程登记：场景库加账本两个文件，bag_test 加 `client_request_ledger_test.cpp`。Linux 的 `cpp/libs/services/scene/CMakeLists.txt` 由 R2 会话补了一行。这个文件由 `build_linux.sh` 第 2 步按 `.vcxproj` 重新生成，`scene.vcxproj` 的条目已挪到同一位置，重新生成不会产生差异。
  - 负责人授权出 Unity 细则交 Gemini（`docs/handoff/client-request-idempotency-unity-20261106.md`）。
  - 负责人定「改成存盘」：账本改为 `player_database` 字段 25（WALLET 组），组件改为持久数据，指纹改为 SHA-256 前 16 字节，淘汰改按显式 seq，加载校验与失效标签照收件箱账本。不做开关（§5.3）。
  - 夹具同步：满套持久组件的手搭玩家（`bag_test.cpp`、`cross_zone_test.cpp`、两个 `EmplaceIfAbsent` 补齐函数）都挂上新组件；「缺组件整份拒存」清单与存盘往返用例都覆盖到它。
  - `player_database_1` 由「玩家数据存储策略优化」会话同期删除，与本改动互不影响；它会把字段 25 补进 `player-save-direct-commit.md` §1.1 的钱包行。
- 2026-11-13：
  - robot 三个冒烟场景按交接 §8 补上同键重发，神秘商人另补重登后重发（§8 第 6 步）。未编译、未运行。
  - §5.2 改正：原文说「玩家离线时清空这个字段是安全的」，这个说法过宽。清空会丢掉全部去重记录，带旧键的重发会再执行一次，只在两个条件同时满足时才不出事（玩家离线；客户端只在同一条连接上重发）。修复改为默认逐条修、不删合法的键。§2.1 第 6 条补上保留期前提；§6 的跨连接恢复补上它对 §5.2 的约束。
  - §4 的状态列按 2026-11-08 的单测结果更新。
- 2026-11-17（Gemini，记在这里是为了让本文与代码一致）：账本加了装备打造（种类 4）、材料自选领取（种类 5），组件多了 `forge_revision` 与 `material_reward`，`Validate` 多了对应的校验。规则在 `equipment-eight-slot-implementation.md`。
- 2026-11-19：
  - 按当前代码重核全部扣资源的客户端请求（§1 的表）：11-13 之后新增的五个都有各自的防重，没有漏接的。
  - 三个「可选后续」定案为不做，各自的原因写在原处：其余请求不加幂等键（§1）；账本判坏不做自动修复、不预做修复工具（§5.2）；前三种请求不做跨连接自动重发（§6）。
  - §5.2 再次改正：账本组件 11-17 起带水位和没领的余额，客户端也会跨重启重发打造与领取的请求，所以整体清空一律禁止；11-13 那套逐条修法里有一条对装备两种请求是错的，整套删掉，改成定向修复的四条原则。
  - §3.1、§3.2、§3.6、§4 对齐账本的现状。本次只改文档，没有改代码。
