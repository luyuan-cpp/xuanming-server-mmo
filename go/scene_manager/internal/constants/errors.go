package constants

// Scene manager business error codes returned in gRPC response fields.
//
// 别处有手抄副本,改名或改值要同步(号不复用):
//   - C++ cpp/libs/services/scene/player/system/player_lifecycle.h 的 kSmErr*:交接与改派按码判定;
//   - login go/login/internal/logic/clientplayerlogin/enter_scene_retry.go 的 15 / 17 / 18 / 19:入场链遇到这四个
//     「可重试的瞬时拒绝」时限时等待、重发同一个请求,它的单测直接读本文件逐个核对。
//     新增一个「上游退避重试」的码时,要判断它该不该进 login 的重发集合;不加的后果是玩家照旧收 3023。
const (
	ErrNoAvailableNode   uint32 = 1
	ErrSceneLookupFailed uint32 = 2
	ErrUpdateLocation    uint32 = 3
	ErrInvalidNodeID     uint32 = 4
	ErrInvalidGateID     uint32 = 5
	ErrEncodeEvent       uint32 = 6
	ErrKafkaRoute        uint32 = 7 // 推路由 / 重定向失败,或铸造的 owner_epoch 没确认落盘(WAITAOF,zone-redis-regression-guard-20261022.md §4.3.2);两者走同一套单调回滚,可重试
	ErrRedis             uint32 = 8
	ErrDuplicateScene    uint32 = 9
	ErrInvalidSceneType  uint32 = 10
	ErrNoSceneConfId     uint32 = 11
	// ErrNoNodeForPurpose: no scene node with a matching scene_node_type is
	// registered in the target zone. Returned when StrictNodeTypeSeparation is
	// enabled and the caller requests a world/instance scene but the zone's
	// node pool has no node able to host that purpose.
	ErrNoNodeForPurpose uint32 = 12
	// ErrSourceSceneGone: a CreateScene request specified source_scene_id > 0
	// but that source scene no longer exists (already destroyed by the
	// lifecycle manager / DestroyScene RPC). Refusing here prevents creating
	// an "orphan mirror" whose source-derived map / NPC / spawn data will
	// never resolve. Caller should pick a fresh source or fall back to a
	// non-mirror create.
	ErrSourceSceneGone uint32 = 13
	// ErrUnsafeCrossNodeHandoff: 历史码。跨节点交接 / 已有位置的跨区重定向曾经
	// 因为没有落盘屏障而一律拒绝;落盘标记 + owner_epoch 两道门落地后,同类拒绝
	// 改走 ErrHandoffPending(可重试)。保留编号只为不复用(客户端 / 日志检索
	// 里可能还有它),EnterScene 不再发出。
	ErrUnsafeCrossNodeHandoff uint32 = 14
	// ErrEnterSceneInProgress: 相同 request_id 的首个请求仍在执行，尚未产生
	// 可安全重放的完整成功响应。调用方应稍后用同一 request_id 重试。
	ErrEnterSceneInProgress uint32 = 15
	// ErrEnterSceneIdempotencyConflict: 同一玩家复用了 request_id，但请求内容
	// 与首个请求不同。不得重放旧路由/redirect，也不得覆盖正在执行的 owner。
	ErrEnterSceneIdempotencyConflict uint32 = 16
	// ErrSceneReentryBarrier: 场景当前映射的节点刚被判死,但再入屏障(见
	// reentry_barrier.go)还没走完 —— 老节点可能仍在冲突关停的有界疏散
	// 里 SavePlayer。此刻改派会让它的最后一笔进度被写权行拒掉而丢失
	// (迟到写覆盖不了新档,由 TiDB 写权行兜底),所以本次请求
	// **一个字节都不改**地拒绝,由上游带着同样的 scene_conf_id 退避重试。
	// 这是可重试的瞬时拒绝,不是故障。
	ErrSceneReentryBarrier uint32 = 17
	// ErrHandoffPending: 玩家已有位置记录且需要换到别的节点 / zone,但源 scene 还
	// 没有写出「已落盘」标记(player:<id>:handoff 的 epoch != 当前 owner_epoch)。
	// 源节点可能仍在 SavePlayer,此刻放行就是新节点读到旧快照。与
	// ErrSceneReentryBarrier 同款语义:**一个字节都不改**地拒绝,上游退避重试,
	// 源 scene 落地并写标记后自然放行。见 cross-zone-scene-travel.md CZ-4。
	ErrHandoffPending uint32 = 18
	// ErrOwnerEpochConflict: 本次 EnterScene 铸出 epoch N 之后、写 location 之前,
	// 有并发的 EnterScene 抢先铸了 N+1,Lua CAS 拒绝了本次写入。本次没有发出任何
	// 路由,玩家归属仍由后到者决定;上游重试即可。可重试,不是故障。
	ErrOwnerEpochConflict uint32 = 19
	// ErrHomeZoneUnavailable: data_service 的 GetPlayerHomeZone 超时 / 不可用,
	// 查不到玩家的归属 zone。归属 zone 决定存盘落哪个库,未知时**不得**静默落进程
	// zone 库(cross-zone-scene-travel.md §6 不变量 2),所以拒绝并让上游重试。
	// 「映射里确实没有这个玩家」在首次落点 / 同 zone 换图上不走这个码(按 gate zone 处理);
	// 在跨 zone 传送的两条腿上走这个码 —— gate zone 不能代表归属(logic/home_zone.go
	// 的 homeZoneUnmappedPolicy)。那种拒绝重试不会好,要先回填映射。
	ErrHomeZoneUnavailable uint32 = 20
	// 21 已删除,号不复用:曾是 ErrHomeZoneMerging(归属 zone 处于合服围栏内)。
	// 别名合服不再有围栏(docs/design/player-data-tidb-scaling-plan.md §7.1);C++ 侧手抄的 kSmErrHomeZoneMerging 同批删除。
	// 22 / 23 / 24 只由「玩家主动选线」的预检发出(EnterSceneRequest.client_channel_pick=true 且
	// 目标是本 zone 的大世界分线,见 logic/channel_pick.go、world-channel-switch.md §4.4)。
	// 三个都是业务拒绝、不是故障:预检纯只读,拒绝时 location / owner_epoch / 人数一个字节都不改。
	// 不带 client_channel_pick 的请求(自动选线、队伍跟随、镜像、疏散、登录、跨节点交接的重发)
	// 永远拿不到它们。与本文件其它码一样是 scene_manager 私有数轴,不是 tip 码;C++ 的
	// PlayerLifecycleSystem::SceneChangeRejectionTip 把三个分别翻成 kSceneChannelUnavailable / kEnterSceneSceneFull /
	// kSceneChannelSwitchCooldown,玩家看得到真实原因(其余码仍是 kEnterSceneFailed)。
	//
	// ErrChannelUnavailable: 玩家选的线不可进入 —— 正在回收(已摘出选线集合、等人走空)、
	// 玩家主动切线被配置关闭(ChannelSwitch.Disabled),或请求带的 scene_conf_id 与这条线所属的
	// 地图对不上(对不上的值会被死节点改派拿去建场景,不能信)。重试同一条线不会好,换一条线。
	ErrChannelUnavailable uint32 = 22
	// ErrChannelFull: 玩家选的线人数已到每线上限(Config.ChannelMaxPlayers)。软上限:只拦主动选线,
	// 预检与人数预占不在同一原子步骤里,并发下可能超出几个人。
	ErrChannelFull uint32 = 23
	// ErrChannelSwitchCooldown: 距上一次主动切线还没过冷却(player:{id}:channel_switch_cooldown 仍在)。
	// 被它拒绝不会刷新冷却,等键过期后重试即可。
	ErrChannelSwitchCooldown uint32 = 24
	// ErrPlacementSessionSuperseded: 落点会话身份已被更新的登录取代(docs/design/scene-enter-chain-residuals.md §5.2):
	// 请求的 (session_id, login_generation) 比 location 记的身份旧(stale),或代次相等而会话不同(conflict,违反 G2)。
	// 一个字节都没改;陈旧请求方不应以同一会话重试 —— 它所属的会话已被更新的登录取代。
	// **只许在任何落点写之前返回**:唯一出处是 EnterScene 读完 location / epoch 之后、任何预占 / 补种 / 写入 / 路由
	// 之前的 decidePlacementIdentity。C++ player_lifecycle.h 手抄为 kSmErrPlacementSessionSuperseded 并列入
	// SmRejectedBeforeAnyPlacementWrite,依赖的正是这一点;在别处返回它之前先改那边的白名单。
	// 与本文件其它码一样是 scene_manager 私有数轴,不是 tip 码。
	ErrPlacementSessionSuperseded uint32 = 25
)
