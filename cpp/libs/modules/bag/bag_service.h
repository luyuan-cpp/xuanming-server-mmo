#pragma once

#include <functional>
#include <string>
#include <vector>

#include "engine/core/type_define/type_define.h"

#include "bag_system.h"
#include "item_hold.h"
#include "proto/common/rollback/transaction_log.pb.h"

// Orchestration layer for bag operations.
//
// Handles cross-cutting concerns that do NOT belong in the Bag container:
//   - 物品获得封禁(全服 + 本人)            (GainBlockService::IsItemGainBlocked)
//   - Transaction logging                     (TransactionLogSystem)
//   - Anomaly detection                       (AnomalyDetector)
//
// 封禁的返回口径(四个入包入口一致):任一项被封禁 → 整批回 kAssetBlocked(27005「该资产当前被禁止获取」),
// 在容器做任何规划之前,一件不发、不记流水。它是确定性的业务拒绝,与背包满(kBagInsufficientBagSpace 等)是两回事:
// 调用方不得把它当成容量不足改投临时格,也不得当成可重试。存档还原(Bag::InsertItemForRestore / RestoreItems)
// 与同一所有者内部搬运(Bag::TakeInstance / PutInstance、MergeAndCompact)不经过本类的入包入口,不受封禁影响。
//
// 入包一律满即拒,从不为腾位销毁已有物品:临时格 2026-11-05 之前的先进先出会真丢东西(审计 cpp-economy#2),
// 淘汰这一轴 2026-11-12 整条删除。批量入包走 Bag::AddItems 的候选提交;CheckSpaceFor 是同一套规划的只读预测。
// 两包都满 = 新入账在任何副作用之前被拒,来源保留;玩家腾出位置后(下面的「腾位通知」)再试
// (docs/design/bag-rule-policy-layering.md §6.6)。
//
// Bag itself is a pure container (grid / slot / stack management only).
class BagService
{
public:
	// 安装「新铸实例初始化回调」(契约见 item_system.h 的 ItemInstanceInitializer;
	// scene 侧的安装方是 PlayerEquipSystem::InstallItemInitializer,装的是装备掷属性)。
	//
	// **进程级**,不是每线程一份:启动时装一次,此后只读。传空 function = 卸载(单测用)。
	// 刻意不做成 thread_local —— 安装点与入包点一旦不在同一线程,回调会静默为空,
	// 装备从此不掷属性且零报错。代价是它**不带同步**:只许在还没有任何入包流量时安装
	// (启动期 / 单测的 SetUp、TearDown),运行中换回调不在支持范围内。
	//
	// 装上之后,下面三个 AddItem / AddItems 入口新铸的**每一个不可叠加实例**,在进
	// ItemStore 之前各调它一次,条件是该实例 `!has_equip()` —— 带着装备数据来的既有实例
	// (邮件回流、穿脱搬运后再经这里入包的)绝不重掷;`count = N` 的批量每件各调一次。
	// 可叠加物品不调;还原(Bag::InsertItemForRestore)与搬运原语(Bag::TakeInstance /
	// PutInstance)根本不经过本类,自然也不调。
	// Bag 自己不持有这份全局状态:回调由本类在每次调用 Bag::AddItem 时作为参数传下去。
	static void SetItemInstanceInitializer(ItemInstanceInitializer initializer);

	// ── 腾位通知(2026-11-12,docs/design/bag-rule-policy-layering.md §6.6「腾位唤醒」)───────────────────────
	// 人物背包或临时格(新入账落的两个包)移走了东西之后通知一次。今天唯一的订阅方是 scene 的收件箱:
	// PlayerInboxSystem::OnBagSpaceFreed 把「执行器因两包都放不下而 DEFER」的那一次尝试提到下一个 Tick,不改任何判定。
	//
	// 本类是这件事的唯一出口:下面每个出包入口在**成功**之后各调一次 NotifySpaceFreed,玩法入口(使用、出售、丢弃、寄出、
	// 上架托管、存仓库……)只要经这些入口出包就自动唤醒,不各自去调收件箱:
	//   RemoveItem、RemoveItemsExact、RemoveItemsByGuid(整批销毁成功)、RemoveItemsClamped、ConsumeInventoryAndGrant 与
	//   ExchangeInventoryExact(真扣到了东西)、MergeAndCompact / SortByPlayerRequest(合堆退役了实例)、
	//   RetrieveFromTemporary(临时格搬走了实例)。以后加扩容 / 解锁格子的入口(今天 Bag::ExpandCapacity 没有生产调用方)
	//   同样要在成功之后调 NotifySpaceFreed。
	// 「腾出位置」只看这两个包里有没有东西被移走 —— 实例销毁或搬走(格子空出来),或可叠加的堆被扣掉一部分(同种物品又能并进去);
	// 不算净值:同一笔里又放进了东西(兑换的获得、取回进人物背包)照样通知,订阅方只是把下一次尝试提前,放不下就照常退避。
	// 仓库、装备栏、动态包不通知:入账不落在那里。失败、一件没动的调用不通知。
	// 本类之外把东西移出这两个包的入口(今天只有穿戴:PlayerEquipSystem::Equip 经 Bag::TakeInstance)在成功之后自己调
	// NotifySpaceFreed,与它在纯校验段问 CheckRemovableInstances 是同一条规矩(「物品数量预留」一段)。
	//
	// 订阅方在调用栈里同步执行,可能就在收件箱执行器的调用栈里(战斗结算经 ConsumeInventoryAndGrant 扣消耗):
	// 只许安排下一次尝试,不得改背包、不得重入本类、不得 yield。
	// 进程级,不是每线程一份,理由同 SetItemInstanceInitializer:启动时装一次(scene main 在 PlayerInboxSystem::Initialize
	// 之后装),此后只读;不带同步,只许在还没有背包流量时安装(启动期 / 单测的 SetUp、TearDown)。传 nullptr = 卸载。
	using SpaceFreedListener = void (*)(entt::entity playerEntity);
	static void SetSpaceFreedListener(SpaceFreedListener listener);
	// bag 是这名玩家的人物背包或临时格(按地址比:候选副本、别的玩家的包都不算)且装了订阅方时通知一次,否则什么都不做。
	// 实体无效、没有 PlayerBagsComp 时什么都不做,不补建组件。只在 scene loop 线程调用。
	static void NotifySpaceFreed(entt::entity playerEntity, const Bag &bag);

	// Orchestrated AddItem:
	//   frozen check → 获得封禁(全服 + 本人,kAssetBlocked) → Bag::AddItem → transaction log → anomaly detection
	static uint32_t AddItem(
		entt::entity playerEntity,
		Bag &bag,
		const InitItemParam &param);

    // 批量入包：冻结/获得封禁(全服 + 本人,任一项命中整批 kAssetBlocked)预检 → Bag::AddItems 候选提交 → 每项流水与异常检测。
    // 容器先完成最终空间规划和全部发号，任何拒绝都不修改原包、布局或回执，不发资产流水。
    // 发号允许烧掉尚未入包的 ID；这不是跨 Kafka 或持久化存储的事务。
    // correlationId / extra 继续关联获取流水（战斗掉落传 battle_id 与来源）。
	static uint32_t AddItems(
		entt::entity playerEntity,
		Bag &bag,
		const ItemCountMap &itemsToAdd,
		TransactionType txType = TX_SYSTEM_GRANT,
		uint64_t correlationId = 0,
		const std::string &extra = {});

    // 两包都放不下时这一整批的去处(ConsumeInventoryAndGrant 的 overflowRoute)。本类不知道去处是什么,只保证:
    //   - accept 在任何副作用之前调用,参数就是整批新增;回非 kSuccess = 接不住,整笔照旧拒绝、不调 commit。
    //     accept 可以取号、读状态,不得改玩家存档或背包。
    //   - commit 在 beforeCommit 成功之后、发布两包候选的同一段里调用,恰好一次,不得失败、不得 yield;
    //     accept 接住而之后的步骤失败(同源复核、封禁复核、beforeCommit)时不调用。
    //   - 改投的这一批不铸号、不进任何一个包,也不记获得流水与异常获得;它们在去处兑现时(邮件附件领取经资产通道入包)才记。
    struct GrantOverflowRoute
    {
        std::function<uint32_t(const ItemCountMap &items)> accept;
        std::function<void(const ItemCountMap &items)> commit;
    };

    // 同步整笔：主包按实际持有扣消耗，再把全批新增放主包或全批转临时格。先在store/layout候选中
    // 完成全部空间、发号、初始化与禁发检查；任何失败不改玩家包、不记流水。允许烧掉未提交的ID。
    // 获得封禁(全服 + 本人)在扣消耗与建候选之前判,任一项命中整笔回 kAssetBlocked;临时格兜底只用于
    // 主包放不下,封禁不会走到它。提交前(beforeCommit 之前)再复核一次。
    // 临时格也放不下(满了就拒,不挤掉旧物,2026-11-05 起):
    //   - 调用方给了 overflowRoute(战斗结算:改投邮件,docs/design/battle-overflow-mail.md)→ 先问 accept 能不能接住这一整批,
    //     能接就照常扣消耗、跑 beforeCommit、发布两包候选(全批新增不进任何一个包),并在发布的同一段里调 commit;
    //     接不住就与没给 route 一样整笔拒绝,回 accept 给的码。
    //   - 没给 route,或 accept 接不住 → 整笔回容器的「放不下」码(accept 接不住时回它的码),两个包、消耗与 beforeCommit
    //     都没动;调用方(战斗结算)按延后处理,玩家从临时格取回腾位后下一次重试即应用。
    // beforeCommit只给同帧外层的另一份零失败后置效果（当前为货币）：失败必须零副作用；不得yield、
    // 抛异常或修改背包。它返回成功之后，只做不抛出的两层swap及流水发布，不再有业务失败分支。
    // 策略只在本同步调用内借用原只读对象；返回时不保留任何连接、实体或策略引用。
    // 物品数量预留(下面「物品数量预留」一段):「实际持有」= 可计数总量 - 别的预留;consumeFromHoldId 指的那一份预留
    // 不算在内,也就是说这一笔消耗可以动用它(战斗结算传 battle_id,扣的正是备战时为这一局占住的道具)。0 = 不动用任何预留。
    // 本函数不释放那份预留:调用方在本函数返回成功之后、同一帧里调 ReleaseHold(结算没有物品时不经过这里,释放点只能在调用方)。
    // consumeTxType 是消耗那一侧的流水类型:缺省记成普通的道具销毁;有专门流水类型的玩法(角色改名 TX_ROLE_RENAME)传自己的。
    static uint32_t ConsumeInventoryAndGrant(entt::entity playerEntity,
        const ItemCountMap& consumed, const ItemCountMap& gained, uint64_t correlationId,
        const std::string& extra, const std::function<uint32_t()>& beforeCommit = {},
        uint64_t consumeFromHoldId = 0, const GrantOverflowRoute* overflowRoute = nullptr,
        TransactionType consumeTxType = TX_ITEM_DESTROY);

    struct InstanceReplacement {
        BagType bagType{kInventory};
        ItemComp expected;
        ItemComp replacement;
        bool allowConfigChange{false};
    };
    // 纯预览：在副本上模拟严格扣料后检查新增空间，不发号、不初始化、不写审计。
    static uint32_t CheckInventoryExchangeSpace(entt::entity playerEntity, const ItemCountMap& consumed,
                                                const ItemCountMap& gained, bool tradableOnly = false,
                                                bool gainedBound = false);
    // 同步严格兑换：材料必须扣足，新增只进人物背包，满包不转临时格。
    // 实例修改只允许人物包/装备包内同身份、同模板、同数量的内容替换，不改变布局。
    // 全部操作先在候选上完成并复核同源；beforeCommit可原子发布预构造的外部账本，
    // 失败必须零副作用，成功后不得yield或重入。其后只有不失败的包发布、审计和通知。
    // written只在成功时写入；失败不扣材料、不修改实例、不记获得/销毁流水。
    static uint32_t ExchangeInventoryExact(entt::entity playerEntity, const ItemCountMap& consumed,
        const std::vector<InitItemParam>& gained, const std::vector<InstanceReplacement>& replacements,
        uint64_t correlationId, const std::string& extra, std::vector<GuidVector>& written,
        const std::function<uint32_t(const std::vector<GuidVector>&)>& beforeCommit,
        bool tradableOnly = false, bool* consumedBoundOut = nullptr,
        bool bindOutputsIfConsumedBound = false);

    // ── 物品数量预留(docs/design/battle-item-reservation.md)──────────────────────────────────
    // 一份预留 = 「人物背包里这几种物品各有这么多已被某件事占住」,数据在持久组件 PlayerItemHoldComp,规则在 item_hold.h。
    // 只约束**这名玩家的人物背包**里可按配置号计数的单位(ItemStore::IsCountableByConfig,与 GetTotalItemCount、
    // 战斗快照、结算扣消耗同一口径);仓库、装备栏、临时格、动态包不受影响。
    //
    // 执行点只有本类:RemoveItem / RemoveItemsClamped / RemoveItemsExact / RemoveItemsByGuid 一律不拿走被预留占住的数量
    // (前两种按「可出包数量」夹紧或拒绝,后两种整批拒绝、一件不扣);唯一能动用某份预留的是
    // ConsumeInventoryAndGrant(consumeFromHoldId = 那份预留的号)。整理、取回临时格、入包不改数量,不受影响。
    // 本类之外把实例移出人物背包的入口只有穿戴(PlayerEquipSystem::Equip,经 Bag::TakeInstance),它在纯校验段问
    // CheckRemovableInstances、成功后调 NotifySpaceFreed;以后新加的移出入口(存仓库、丢弃、出售)优先走本类的出包入口,
    // 真要用容器原语就同样先问、成功后通知,不得绕开。
    // 这**不是**「局中挡一切背包写」的战斗闸(D48 红线照旧:战斗闸只放在玩法入口层):预留只管数量,不看 InBattleComp;
    // 战斗结算扣的正是它自己那份预留,不会被自己拦住。
    //
    // 读缺失的口径(与 GainBlockService 读 PlayerItemGainBlockComp 是同一类例外,docs/design/ecs-component-access-rules.md):
    // 实体无效、bag 不是这名玩家的人物背包、或玩家身上没有 PlayerItemHoldComp,一律按「没有预留」回答、不补建。
    // 理由:本类接受没有玩家上下文的容器级调用;缺组件的实体存盘被整份拒绝,资产通道与收件箱只在落盘后终结,
    // 拿出去的东西成不了盘上事实。写入口 PlaceHold 缺组件即拒绝。
    //
    // 线程模型同本类其余入口:只在 scene loop 线程调用。

    // 按数量出包的预检结论。底层类型按枚举项个数选;kCount 恒为最后一项。
    // 优先级:确定不足 > 版本错位 > 被预留占住 > 够。
    enum class RemovalVerdict : uint8_t
    {
        kEnough,       // 每一项都够,而且不碰任何预留
        kHeld,         // 不算预留时够,扣掉别的预留就不够:暂时状态,预留释放之后可重试(资产通道回 RETRY)
        kVersionSkew,  // 同 ItemStore::QuantityVerdict::kVersionSkew:可重试
        kInsufficient, // 同 ItemStore::QuantityVerdict::kInsufficient:确定不足

        kCount
    };

    // 这名玩家在 bag 里 configId 被预留占住的数量(除 exceptHoldId 那一份)。bag 不是他的人物背包时恒为 0。只读。
    [[nodiscard]] static uint64_t HeldCount(entt::entity playerEntity, const Bag &bag, uint32_t configId,
                                            uint64_t exceptHoldId = 0);
    // 可出包数量 = bag.GetTotalItemCount(configId) - HeldCount(...),不足为 0。只读。
    [[nodiscard]] static uint64_t RemovableCount(entt::entity playerEntity, const Bag &bag, uint32_t configId,
                                                 uint64_t exceptHoldId = 0);
    // 同上，仅计未绑定（可交易）可出包数量。只读。
    [[nodiscard]] static uint64_t RemovableTradableCount(entt::entity playerEntity, const Bag &bag, uint32_t configId,
                                                         uint64_t exceptHoldId = 0);
    // 按数量出包的静默预检(不打日志),出包调用方用它代替 Bag::CheckQuantities。需求为 0 的项视为满足。只读。
    [[nodiscard]] static RemovalVerdict CheckRemovable(entt::entity playerEntity, const Bag &bag,
                                                       const ItemCountMap &quantities);
    // 按实例出包(RemoveItemsByGuid、穿戴)的预留预检:这批实例里可计数的单位按配置号求和,超过可出包数量即 kHeld,否则 kEnough。
    // 不在包里、重复、不可叠加之类的问题不在这里判(Bag::ReserveForBatchRemove 判)。只读(bag 非 const 只因按 guid 取实例)。
    [[nodiscard]] static RemovalVerdict CheckRemovableInstances(entt::entity playerEntity, Bag &bag,
                                                                const std::vector<Guid> &guids);
    // 建一份预留:lines 里每一项都不得超过人物背包此刻的可出包数量。不改背包,只改 PlayerItemHoldComp。
    // 返回:
    //   * kSuccess
    //   * kServiceUnavailable   —— 玩家身上缺 PlayerItemHoldComp 或 PlayerBagsComp(加载不变量被破坏,打 ERROR)
    //   * kBagInsufficientItems —— 至少一项超过可出包数量(调用方算清单时没扣掉别的预留,或期间被拿走了)
    //   * kInvalidParameter     —— 实体无效、号为 0、种类不合法、清单为空 / 含 0、这个号已有预留、或已有 item_hold::kMaxHolds 份
    // 任何非 kSuccess 都一字不改。createdAtMs / reviewAfterMs 由调用方给(UTC 毫秒),本类不读时钟。
    static uint32_t PlaceHold(entt::entity playerEntity, uint64_t holdId, item_hold::ItemHoldKind kind,
                              const item_hold::HoldLines &lines, uint64_t createdAtMs, uint64_t reviewAfterMs);
    // 释放一份预留,返回它原先在不在。幂等;实体无效、没有组件、号为 0 都回 false。
    static bool ReleaseHold(entt::entity playerEntity, uint64_t holdId);

    // 两包都放不下而整批被拒时 metric=bag_grant_overflow_rejected 的 WARN 节拍:首次打一条,之后每连续这么多次再打一条,
    // 其余 DEBUG,都不带调用栈(玩家能造出来、能维持很久的状态,不是故障)。连续次数挂在玩家实体上,整批发放成功即归 0。
    // 取 8:唯一调用方是战斗结算,经收件箱按 1s→60s 退避重试,封顶后两次拒绝最多隔约 60 秒,两条 WARN 最多相隔约 8 分钟,
    // 每个卡住的在线玩家每小时 7~9 行;仓库的 scene 日志查询与告警按 [10m] 窗口写(推导同
    // player_inbox_rules::kStuckWarnEveryFailures),还卡着的玩家在任意 10 分钟窗口里都查得到一行。
    // 按次数而不按时间:确定、可测,不依赖时钟。
    static constexpr uint32_t kGrantOverflowWarnEveryRejections = 8;
    // consecutiveRejections 为 1(首次)或 kGrantOverflowWarnEveryRejections 的正整数倍时为真。纯函数。
    static constexpr bool IsGrantOverflowWarnDue(uint32_t consecutiveRejections)
    {
        return consecutiveRejections == 1 ||
               (consecutiveRejections != 0 && consecutiveRejections % kGrantOverflowWarnEveryRejections == 0);
    }
    // 只读:这名玩家此刻连续几次「两包都放不下而整批被拒」(下一笔整批发放成功后归 0,实体重建后从 0 数起)。
    // 不创建组件,不改变任何发放结果。战斗结算执行器用调用前后的差判断这一次是不是两包都放不下(给收件箱的 DEFER 原因,
    // 供 PlayerInboxSystem::OnBagSpaceFreed 定向唤醒);其余是单测与排障用。
    static uint32_t ConsecutiveGrantOverflowRejections(entt::entity playerEntity);

	// 上面这个按数量入包的重载,一次调用最多新铸多少个实例身份(item guid)。
	// 调用方在不可重复的副作用之前,拿它与 tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available()
	// 比较,预检号段余量。号段发不出号时 AddItems 会整批拒绝,而失败已经晚了。
	//   * 口径:每个 config 按 ItemStore::StacksNeededFor(count, max_stack_size) 计。能并进已有的
	//     未满堆只会更少,所以这是上界,只会偏严。
	//   * Bag::AddItems 先做空间规划,放不下时一个号都不铸。所以「主背包放不下 → 整批转投临时格」
	//     这种两段式发放,合计最多也只铸这么多,一份余量就够。
	//   * 查不到配置行、max_stack_size 为 0、数量为 0 的项按 0 计:这类批次会因参数或配置错误整批被拒,
	//     一个号都不铸,与号段余量无关。
	//   * 只读配置表,不读写任何玩家或号段状态。
	[[nodiscard]] static uint64_t MaxNewInstancesFor(const ItemCountMap &itemsToAdd);

	// 系统发放的奖励(任务、活跃)展开成绑定入包的批次,交给下面这个 AddItems:只供自用,不进流通。按配置号升序。
	[[nodiscard]] static std::vector<InitItemParam> BoundItems(const ItemCountMap &items);

	// Orchestrated batch AddItems carrying full ItemComp per piece
	//   (mail attachments mixing equipment + stackable items): preserves
	//   each piece's preassigned guid / attributes.
    //   先逐项禁发(全服 + 本人)/身份预检，再统一候选提交，最后按输入顺序记每项流水；原子性口径同上。
	//
	//   ⚠ 信任边界(docs/design/equipment-attributes.md §8):入参里已带 equip 段的实例**原样入库**
	//   —— has_equip() 即视为「已初始化」,不重掷,也**不校验**它的随机属性(条数、同档是否重复、
	//   attr_id 是否属于该装备的属性池;消费侧只把每条的数值夹到表上限)。容器层不认识属性,
	//   这道校验不该长在这里。本重载今天没有生产调用方(只有单测);接上任何「外来的 equip 段」
	//   之前(邮件附件、寄售 / 交易回流、Go 侧携带实例),调用方必须先在玩法层把实例校验 / 规范化,
	//   否则这里就是属性注入口(一件帽子带 50 条「所有属性」,每条都按上限计)。
	//   二期起同一段里还有强化等级与已镶宝石,同样原样入库、不校验(消费侧的夹取 / 现查口径见
	//   docs/design/equipment-enhance-inlay.md §4.3)。
	static uint32_t AddItems(
		entt::entity playerEntity,
		Bag &bag,
		const std::vector<InitItemParam> &itemsToAdd,
		TransactionType txType = TX_SYSTEM_GRANT,
		uint64_t correlationId = 0,
		const std::string &extra = {});

	// Orchestrated RemoveItem:
	//   capture item info → 预留检查 → Bag::RemoveItem → transaction log
	// 人物背包里的可计数实例:拿走之后这一配置号的总量不得低于被预留占住的数量,否则回 kBagInsufficientItems、一件不动。
	static uint32_t RemoveItem(
		entt::entity playerEntity,
		Bag &bag,
		Guid guid);

	// Orchestrated 按数量扣除(config_id → count),**按实际持有夹紧**:
	//   frozen check → Bag::RemoveItemsClamped → 逐条回执落 TX_ITEM_DESTROY。
	//
	// 用在"账已经在别处记好、这里只负责把数量落到背包"的场景 —— 今天唯一的
	// 生产调用方是战斗结算的道具消耗:引擎在快照副本上记的账本可能比玩家此刻
	// 真实持有的多(中途丢了/被扣了),契约是"不足按 0 处理并记日志,防刷"
	// (docs/design/turn-based-battle-server.md §5.3),所以不能用全或无的语义。
	//
	// correlationId / extra 落进流水(战斗传 battle_id 与来源 JSON),否则事后
	// 查不出这瓶药是哪一场战斗喝掉的,反刷追溯链断在这里。
	// drainedOut(可为 nullptr)按 config_id 升序、同 config 内槽位号升序
	// 给出被扣的 (guid, config, 数量),同槽位按实例序打破平局;
	// 调用方把它的总量与请求量一比,就知道夹紧了多少、要不要告警。
	//
	// 人物背包里「实际持有」按可出包数量算(RemovableCount:扣掉被预留占住的数量),预留的那部分不扣。
	//
	// 返回:跨 zone 冻结期返回 kInvalidParameter(一件不扣);其余恒 kSuccess。
	static uint32_t RemoveItemsClamped(
		entt::entity playerEntity,
		Bag &bag,
		const ItemCountMap &itemsToRemove,
		std::vector<DrainedInstance> *drainedOut = nullptr,
		uint64_t correlationId = 0,
		const std::string &extra = {});

	// Orchestrated 按数量扣除(config_id → count),**全或无**:
	//   参数检查 → frozen check → Bag::RemoveItems → 逐条回执落销毁流水(类型由调用方给)。
	//
	// 与上面的 RemoveItemsClamped 是一对,语义相反,不要互相替代。那条是"账已经在别处
	// 记好、不足按 0 处理"(战斗结算);这条是"玩家此刻要付出这么多,付不起就什么都别动":
	// 任何一种持有量不够就一件不扣,返回 kBagInsufficientItems。装备强化扣材料、宝石镶嵌
	// 扣宝石走这条(docs/design/equipment-enhance-inlay.md §4.1)—— 材料只扣到一半的强化
	// 没有正确的含义,不是白送就是白扣。
	//
	// 调用方必须知道的约束:
	//   * itemsToRemove 为空,或任一条目 count == 0 -> 打 ERROR,返回 kInvalidParameter,
	//     一件不扣、不落流水。这是编程错误:0 数量的条目没有可扣的东西,却会进预检与流水,
	//     所以在入口判掉;调用方自己跳过不需要扣的项。
	//     这一步排在冻结闸之前:写错的调用不该因为玩家恰好在过图,就只留下一条"冻结"的
	//     WARN 而看不出是调用方的错。
	//   * 跨 zone 冻结期返回 kInvalidParameter(一件不扣),理由同 RemoveItem。
	//   * **不判战斗**(D48 红线):局中拦一切背包写的闸只许放在玩法入口层(scene 是
	//     PlayerEquipSystem 的写入口),不许下沉到这里。
    //   * 被扣光的实例与槽位立即成对释放，其余实例不挪位；调用方不得跨写持有实例指针。
	//   * 常规的"不够"请调用方先用静默的 BagService::CheckRemovable 预检(它在 Bag::CheckQuantities 之上
	//     再扣掉被预留占住的数量),并按四个结论分支:kEnough;kHeld 是被未结算的战斗占住(可重试,不得当终态);
	//     kVersionSkew 是版本错位(只有算上带更新版本字段的单位才够,可重试,不得当终态);kInsufficient 是确定不足。
	//     本函数内部的不足分支会打 ERROR 与调用栈 —— 那是给"预检过了却还是不够"这种不该发生的情形留的,
	//     不该被玩家随手点出来。
	//   * 计数与扣除只认 ItemStore::IsCountableByConfig 的单位:带本版本不认识字段的堆不计、不扣
	//     (混版本设计 §4.4 第 6 批),预检与提交是同一口径。
	//   * 按 config 抽数量**不看是不是装备**(不查表,也不看 has_equip()):调用方必须保证
	//     被扣的 config 不是装备。否则被抽成 0 的可能是一件带属性的装备实例(甚至就是正在
	//     被强化的那一件),它会立即退役。
	//   * 逐条流水按 config_id 升序、同 config 内槽位号升序,同槽位按实例序。
	//     按数量扣除不保证是玩家点的那一堆。
	//
	// txType 进流水,**刻意没有默认值**:加这条入口就是因为"销毁的原因"要在流水里分得开
	// (强化传 TX_EQUIP_ENHANCE、镶嵌传 TX_EQUIP_INLAY),默认成 TX_ITEM_DESTROY 等于白加。
	// correlationId / extra 同 RemoveItemsClamped(强化 / 镶嵌传装备的 item guid 与来源 JSON)。
	// 一条回执(一个被抽到的实例)落一条流水,理由同 RemoveItemsClamped。
	//
	// 返回:
	//   * 空表 / 含 0 数量的条目    -> kInvalidParameter(一件不扣)
	//   * 跨 zone 冻结期            -> kInvalidParameter(一件不扣)
	//   * 任何一种持有量不够        -> kBagInsufficientItems(一件不扣)
	//   * 扣掉预留之后不够          -> kBagInsufficientItems(一件不扣,打 ERROR:调用方应先用 CheckRemovable 预检)
	//   * 其余                      -> kSuccess(每种恰好扣掉请求的数量)
	static uint32_t RemoveItemsExact(
		entt::entity playerEntity,
		Bag &bag,
		const ItemCountMap &itemsToRemove,
		TransactionType txType,
		uint64_t correlationId = 0,
		const std::string &extra = {},
		bool tradableOnly = false,
		bool *consumedBoundOut = nullptr);

	// Orchestrated 按 guid 全或无扣出(聚宝斋 P2 托管):
	//   frozen check → Bag::ReserveForBatchRemove(纯预检)→ 逐个 Bag::RemoveItem
	//   (**销毁实例**)→ 逐条落流水。
	//
	// **与 RemoveItemsClamped 语义相反,不要复用它。** 那条是按 config 夹紧、恒成功
	// (战斗结算消耗);这条是按 guid 全或无,少一件就整批拒。托管的是玩家挂出去卖的
	// 那一件具体装备,夹紧等于凭空少卖一件。
	//
	// **扣出必须销毁实例,不能留 size=0 的僵尸堆。** 托管之后权威转到交易库的快照上
	// (docs/design/jubaozhai-market.md §6.1 第 1 条),玩家 blob 里若还留着同 guid 的
	// 空壳,整理时会把它回收、跨 zone 快照会把它带走,而交易库里那份仍然存在 ——
	// 同一个 item_uuid 两处都在,过户回来就是复制。所以走 Bag::RemoveItem(销毁 +
	// 释放槽位),不走 Drain 那条"只扣数量、留着实例"的路。
	//
	// **只支持 `max_stack_size == 1` 的不可叠加物品**(由 ReserveForBatchRemove 把关):
	// 可叠加物品的预设 guid 在合堆时会被重新铸造,发回来对不上。
	//
	// **不拦战斗**(D48 红线):局中拦一切背包写的闸只许放在资产 RPC 入口层。下沉到
	// 这里,战斗结算自己的扣物就会被自己拦住,结算永久卡死。
	//
	// txType 进流水(托管扣出传 TX_AUCTION_SELL),correlationId 传 listing_id。
	// removedOut(可为 nullptr)按入参顺序给出销毁前抓拍的 (guid, config, size)。
	//
	// mutated(可为 nullptr)说明 RemoveItemsByGuid 这次失败时，
	// 包到底动过没有。函数开头一律先置 false。预检拒与冻结拒都是一件不扣
	// (mutated 保持 false,调用方按 RETRY / REJECTED 记账,不记资产变更);
	// commit 段中途失败则已有实例被销毁并落了流水,置 true —— 调用方**必须**按
	// APPLIED + partial 记账转人工补偿,不许当成零改动重投(04-asset-channel.md
	// §4.33:已改动却不记账 = 重复发放或永久少发)。
	//
	// 返回:
	//   * 跨 zone 冻结期            -> kAssetFrozen(RETRY 类,一件不扣,mutated=false)
	//   * 会动到被预留占住的数量    -> kAssetInBattle(RETRY 类,一件不扣,mutated=false):这些物品还押在一局未结算的
	//                                 战斗里(CheckRemovableInstances),结算或作废之后才放得出来
	//   * 预检不过                  -> kAssetInvalidBundle(REJECTED 类,一件不扣,mutated=false)
	//   * commit 段中途失败         -> Bag 层原始错误码(kBagDeleteItemFindGuid 等),
	//                                 **批次已半截且无回滚**,mutated=true;预检已排除
	//                                 全部数据可触发的原因,走到这里即两层状态不自洽的
	//                                 编程错误,函数会打 ERROR。不要把它当"一件不扣"。
	//   * 其余                      -> kSuccess
	static uint32_t RemoveItemsByGuid(
		entt::entity playerEntity,
		Bag &bag,
		const std::vector<Guid> &guids,
		TransactionType txType = TX_AUCTION_SELL,
		uint64_t correlationId = 0,
		std::vector<DestroyedInstance> *removedOut = nullptr,
		bool *mutated = nullptr);

	// Orchestrated MergeAndCompact (背包整理):
	//   frozen check → Bag::MergeAndCompact → transaction log per retired instance
	//
	// **生产代码整理背包一律走这个入口,不要直接调 Bag::MergeAndCompact。**
	// 整理会退役一批 item_uuid(被合并空的堆),而
	// item_uuid 正是 transaction_log 做外挂回收关联的键 —— 直接调纯容器那层,
	// 这些实例就无声消失了,追溯链在整理这一步断掉。
	//
	// **policy 刻意没有默认值。** "开背包要不要自动重排"是一条会和"跨服还原
	// 保持原位"直接冲突的产品取舍,拆分前从来没人做过这个取舍(只有重排一种
	// 行为)。现在把它变成调用点必须填的参数 —— 你没法在不表态的情况下整理背包:
	//   * 自动触发(开背包、入包后顺手整理)-> kMergeOnly,绝不挪位置
	//   * 玩家显式点"整理"                  -> kMergeAndReorder
	//
	// changedOut(可为 nullptr)透传 Bag::MergeAndCompact 的返回值:
	// 背包是否真的动过(已最优时会早退,返回 false)。
	static uint32_t MergeAndCompact(
		entt::entity playerEntity,
		Bag &bag,
		CompactPolicy policy,
		bool *changedOut = nullptr);

	// 玩家点击"整理"。
	//
	// **2026-08-27 拍板:整理是玩家的显式动作,不是开背包的副作用。**
	// 所以这是目前唯一会重排位置的入口 —— 背包 UI 上那个"整理"按钮接到这里。
	//
	// 自动触发的路径(开背包、入包后顺手收拾)应当走
	// MergeAndCompact(..., CompactPolicy::kMergeOnly):只合并堆叠、回收空实例,
	// 一格不挪。这样跨服回来"东西还在你离开时摆的地方"才成立。
	//
	// 以后若要做成"打开背包自动整理"的玩家设置,不需要改这两层中的任何一层:
	// 读设置,然后决定调这个还是调 kMergeOnly 那个。CompactPolicy 就是为这一天
	// 留的口子。
	static uint32_t SortByPlayerRequest(
		entt::entity playerEntity,
		Bag &bag,
		bool *changedOut = nullptr);

	// 玩家把临时格里的东西取回人物背包(docs/design/bag-rule-policy-layering.md §6.6):
	//   frozen check → Bag::MoveInstancesTo(临时格 → 人物背包,两包候选、全或无)→ 整堆并入的原 guid 落流水
	//
	// 这是同一玩家名下两个包之间的搬运,不是获得也不是消耗:
	//   * 不过获得封禁闸、不计异常获得、不写获得流水 —— 东西本来就是这名玩家的,进临时格那一次已经过闸、记过流水;
	//   * 不铸号、不掷属性:实例原样搬(装备的 guid 与 equip 段不变),可叠加的先并进人物背包的未满堆,余量保留原 guid;
	//   * 只有「整堆都并进别的堆」的原 guid 退役,按整理的口径落一条数量 0 的 LogItemDestroy(数量没有消失,
	//     只是这个 item_uuid 的追溯链到此为止),extra 标明来源 —— 与 MergeAndCompact 同一形状。
	// **不判战斗**(D48 红线:局中闸只放入口层)。玩法入口 PlayerBagSystem::RetrieveTemporary 对取回也刻意放行战斗中:
	// 人物背包只进不出,而整笔延后的那一局要靠取回腾位才补得上(那里有完整理由)。
	//
	// guids 按给定顺序处理:非空、互不重复、都在临时格里(由 Bag::MoveInstancesTo 把关)。
	// 成功后按临时格调一次 NotifySpaceFreed(「腾位通知」):临时格空出了格子,两包都放不下而延后的入账可以再试。
	// 返回:
	//   * 跨 zone 冻结期 / 玩家没有 PlayerBagsComp / 任一包两层不一致 -> kInvalidParameter(两包不动)
	//   * 其余原样透传 Bag::MoveInstancesTo:kBagAddItemBagFull = 人物背包放不下这一批(两包不动);
	//     kBagDeleteItemFindGuid = 有一件不在临时格;等等
	static uint32_t RetrieveFromTemporary(
		entt::entity playerEntity,
		const std::vector<Guid> &guids);

private:
	// 为同步整笔交易复制候选 store/layout 与借用准入策略;供 ConsumeInventoryAndGrant /
	// CheckInventoryExchangeSpace / ExchangeInventoryExact 共用。
	static bool CloneBagForTransaction(const Bag &source, Bag &candidate);
};
