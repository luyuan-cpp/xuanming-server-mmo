package logic

// 本包所有后台 goroutine / 循环的**点位名**。
//
// 为什么集中在一个文件:这些字符串会直接变成 Prometheus label
// safego_panic_total{point="..."},必须是**代码里写死的常量**,不能拼进
// zone_id / scene_id 之类运行期值(仓库 CLAUDE.md §9)。集中放置也让
// "本服务到底有哪些后台链路" 一眼可数 —— 裸 `go func(...)` 最大的问题不是
// panic 会打死进程,而是打死之后你看不出是哪条链路炸的。
//
// 命名约定:`scene_manager.<链路名>`,与服务名对齐,便于跨服务聚合告警。
const (
	// SafePointLoadReporter 是 etcd list-watch 主循环(节点发现 + 负载刷新 +
	// 死节点收尾 + 周期 rebalance)。它停摆等于 SceneManager 失去全部感知。
	SafePointLoadReporter = "scene_manager.load_reporter"

	// SafePointInstanceLifecycle 是空闲副本自动销毁循环。
	SafePointInstanceLifecycle = "scene_manager.instance_lifecycle"

	// SafePointWorldAutoscale 是大世界频道按人数自动扩缩容循环。
	SafePointWorldAutoscale = "scene_manager.world_autoscale"

	// SafePointWorldChannelDirectory 是分线目录(线号 + 各线人数 / 状态)的周期发布循环。
	// 它停摆的表现是客户端的线路列表在一个目录 TTL 后变成「暂不可用」,切线本身不受影响。
	SafePointWorldChannelDirectory = "scene_manager.world_channel_directory"

	// SafePointMysteryMerchant 是神秘商人的周期调度循环(每轮挑线、掷货架)。
	// 它停摆的表现是「到点了商人不出现」,已经排好的那一轮不受影响。
	SafePointMysteryMerchant = "scene_manager.mystery_merchant"

	// SafePointSceneMemberReconcile 是成员集合与 location 的周期对账。
	// 它停摆的表现是崩溃留下的残留成员摘不掉:实例不销毁、选线躲着它。
	SafePointSceneMemberReconcile = "scene_manager.scene_member_reconcile"

	// SafePointAgonesReconcile 是 Agones rooms 名额条目与 Redis 名额记录的周期对账(agones_reconcile.go)。
	SafePointAgonesReconcile = "scene_manager.agones_reconcile"

	// SafePointAgonesGoneRegistration 是撤销已不存在的 GameServer 的场景节点登记的周期循环(agones_gone_registration.go)。
	SafePointAgonesGoneRegistration = "scene_manager.agones_gone_registration"

	// SafePointSceneTeardownSweep 是拆除任务的周期扫描(scene_teardown_job.go)。
	// 它停摆的表现是认领方没做完的副作用一直没人补:节点上留着没有映射的实体,Agones 名额不还。
	SafePointSceneTeardownSweep = "scene_manager.scene_teardown_sweep"

	// SafePointReleasePlayer 是跨节点交接时对老节点的异步 ReleasePlayer
	// (含重试链)。它是**每次调用起一条**的短命 goroutine,不是常驻循环。
	SafePointReleasePlayer = "scene_manager.release_player"

	// SafePointDrainMigration 是排空中 scene 节点的频道迁移协程(node_drain.go):每个 (zone, node) 至多一条,
	// 节点名下没有世界频道、不再排空或本副本不再是领导者时退出。它停摆的表现是排空节点上的玩家等到自疏散时刻
	// 才被搬走,而且落到同图别的频道而不是原频道。
	SafePointDrainMigration = "scene_manager.drain_migration"
)
