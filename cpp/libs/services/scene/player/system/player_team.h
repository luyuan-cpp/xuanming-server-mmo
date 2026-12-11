#pragma once

// 组队场景跟随与队友 AOI(设计文档 docs/design/team-system.md §F)。
//
// 职责:scene消费全球Team SQL权威快照，不把Redis成员索引或Kafka事件当授权。
// 每次查询携SQL已确认的原RoleAdmissionIdentity和scene HMAC；回复签名绑定原请求，
// 回调再次校验原入场世代，并按(membership_epoch,version)拒绝倒序。
// 无队保留epoch墓碑；Redis只用于咨询性的位置和战斗锁，不修复或覆盖SQL成员关系。
// Kafka PlayerTeamRefreshEvent只通知重新查询，不携带权威数据。
//
// 语义(v1.1,2026-10-09 起;v1 是"入队不拉人、只换图不归位"):
//   - 只在同 zone 内跟随(DV-6,2026-11-10 修订):同节点、跨节点都跟(跨节点由 SceneManager 换场景,
//     离线托管的队员走托管落点,team-follow-server-trail.md §3.7);跨 zone 只记日志指标。
//   - 非队长进场 -> 查队长位置并请求 SceneManager 把自己切过去;
//     队长进场 -> 对本节点上其他成员逐个"刷新并跟随",不再扇出(防循环)。
//   - 入队即跟随(J-12 修订,team-system.md 文末「组队跟随 v1.1」V.2):组队服务的刷新信号只发给 TeamId 变了的人
//     (新加入者 / 被移出者),收到后除了刷新 TeamId,非队长还会走一遍跟随。
//   - 归队:队员与队长已在同一个场景实例时 ——
//       声明了跟随的队员(TeamFollowC2S{follow=true},新客户端):交给 TeamFollowSystem 由服务器驱动走位,
//         站在队长走过的路上、离队长固定路程(docs/design/team-follow-server-trail.md);能走过去就走,
//         看不见队长或离得太远就直接放进槽位;
//       没声明的队员(旧客户端):若两人互相不在对方视野里、或相距超过 kTeamRegroupDistance,
//         把队员瞬移到队长脚下(MovementSystem::TeleportWithinScene),"排成一列跟着走"由客户端自己做。
//   - 战斗中(IsInBattle 或 battle:lock 存在)一律不跟随,冻结解除后由 PlayerBattleSystem 回调补一次。
//
// 线程模型:所有方法都必须在 scene 节点 loop 线程调用;hiredis 回调同样在 loop 线程执行。
// 每次异步完成都核对原实体句柄和 player_id，
// 实体已销毁或槽位被复用时丢弃,绝不让另一个玩家去跟随。

#include <cstdint>
#include <string>

#include "entt/src/entt/entity/entity.hpp"

class PlayerTeamRefreshEvent;

// 队员离队长超过这个水平距离(服务器坐标单位)就瞬移归队。
// 5 人纵队最长 12(4 个槽位 x 间距 3),取 24 留足余量:队形内的正常落后不触发瞬移;
// 同时小于 kMaxViewRadius(50),保证"不触发瞬移"的队员一定在队长的可见半径内。
// 2026-11-19 随间距放大(1.4 → 3)、视野放大(10 → 50)从 8 调到 24。
constexpr double kTeamRegroupDistance = 24.0;

class PlayerTeamSystem
{
public:
	// ---- 纯函数(无 I/O、无 ECS,头文件内联,供 cpp/tests/aoi_test 直接单测)----

	// 是否把一次读到的成员关系写进 TeamId 组件。
	//   没有组件:应用。
	//   有组件:  只有 incomingEpoch 严格大于当前 epoch 才应用;相等或更小视为重复/乱序,忽略。
	static bool ShouldApplyMembership(uint64_t currentEpoch, bool hasComponent, uint64_t incomingEpoch)
	{
		if (!hasComponent)
		{
			return true;
		}
		return incomingEpoch > currentEpoch;
	}

	// 队员与队长已在同一个场景实例时,要不要把队员瞬移到队长脚下。
	//   互相不可见:必须瞬移。客户端要看得见队长才能跟着走;空间可见性要等任一方下一次位移重判
	//               (AoiSystem::Update)才建立,瞬移则让队员在下一个模拟步按新位置立即重新进视野。
	//   互相可见:  只有离得比队形还远才瞬移,队形内的落后由客户端自己走回来。
	// mutuallyVisible 由调用方给出;任一方还没被 AoiSystem::Update 评估过(没有 Hex)时按"可见"传入,
	// 理由见 RegroupToLeader。
	static bool ShouldRegroup(double horizontalDistance, bool mutuallyVisible)
	{
		return !mutuallyVisible || horizontalDistance > kTeamRegroupDistance;
	}

	// ---- 场景生命周期入口 ----

	// 玩家进入任意场景之后调用(登录、重连、跨节点加载、同节点换场景)。
	// 调用点:PlayerLifecycleSystem::EnterScene 第 3 步之后、s2s EnterScene 守护段。
	// 不放在 HandleEnterScene 里:它的"已在目标场景"幂等早退会让同场景重连漏刷新(§F.2)。
	// 刷新 TeamId;非队长则检查跟随队长,队长则对本节点其他成员逐个刷新并跟随。
	static void OnEnteredScene(entt::entity player);

	// PlayerTeamRefreshEvent(team 服务经 Kafka scene-cmd 发来的信号,只发给 TeamId 变了的人)。
	// 本节点找不到该玩家实体就丢弃;找到则刷新 TeamId,并让非队长跟随队长(入队即跟随,J-12 修订)。
	// 不扇出:建队者 / 新队长自己收到信号时不会去拉别人。
	static void OnRefreshEvent(const PlayerTeamRefreshEvent& event);

	// PlayerBattleSystem 在确实摘掉 InBattleComp 之后回调:补一次战斗中被跳过的跟随检查。
	static void OnBattleFreezeCleared(entt::entity player);

	// 客户端 TeamFollowC2S:follow=true 声明跟随(归队)并走一遍刷新与跟随检查,
	// follow=false 暂离(立刻停止服务器驱动)。调用点:player_movement_handler.cpp TeamFollow。
	static void OnClientFollowRequest(entt::entity player, bool follow);

	// 离线托管开始(开通了挂机的玩家下线,角色留在世界里):由服务器开启跟随,不等客户端声明(用户 2026-11-06 要求)。
	// 已确认不在队伍里(TeamId 墓碑为 0)什么都不做;跨节点托管落点刚建出、尚未拉回首次组队快照(缺 TeamId)或已在队里时,
	// 均挂上跟随意图,避免跨节点到达后 Probe 先于 ReadMembership 回包导致丢意图;已确认自己是队长时不发冗余读。
	// 下线前点过「暂离」的,托管期间照样跟;重连后客户端按自己当前的选择重新声明(team-follow-server-trail.md §5)。
	// 调用点:AfkHostingSystem::ApplyProbeResult(第一次确认挂机月卡有效,含托管落点到了新节点之后重建的那次)。
	static void OnOfflineHostingStarted(entt::entity player);

	// 离线托管期间的兜底:在队伍里(或跨节点到达后尚未同步到首次组队快照)、想跟却没接在队长身后且非已确认队长时,
	// 替他重新走一遍刷新与跟随检查 —— 相当于在线客户端没被驱动时每隔几秒重新声明一次跟随(team-follow-server-trail.md §3.7)。
	// 已接在队长身后、已确认不在队伍里、已确认是队长、没有跟随意图的什么都不做,不发读(判据见 NeedsFollowRecheck)。
	// 调用点:PlayerLifecycleSystem::ExpireConnectionLostHolds,每名托管角色每 connection_lost_hold::kHostedFollowRecheckPeriod
	// 一次(按玩家号错开到不同的秒)。
	static void OnOfflineHostingHeartbeat(entt::entity player);

	// 只读:这名玩家有跟随意图、没接在队长身后,且不是已确认无队或已确认队长 —— 值得再走一遍跟随检查。不看会话与战斗
	// (战斗、交接、换图在途由跟随链自己的守卫挡)。OnOfflineHostingHeartbeat 的判据,单测直接验。
	static bool NeedsFollowRecheck(entt::entity player);

	// 队长离开本节点(交接、退出)导致队形解散之后,队长的去留有了结论:对原随从重新走一遍跟随检查
	// (TeamFollowSystem::TakeFollowersWithSettledLeader,team-follow-server-trail.md §3.7)。队长去了本 zone 的别的节点,
	// 在线的随从发普通换场景、离线托管的发托管落点,都经 18 起服务器发起的同 zone 交接跟过去。
	// 调用点:World::Update,紧跟 TeamFollowSystem::Update 之后。没有在等的随从时零开销。
	static void FollowAfterLeaderSettled();

	// ---- AOI ----

	// 玩家 TeamId 变化后修正队友 AOI 优先级(§F.4)。遍历 player 当前格及邻格的全部实体,
	// 两个方向分别修正:同队 -> 升到 kTeammate;不同队且条目是 kTeammate -> 降回 kNormal。
	// 某一侧条目不存在就什么都不做(下次进入视野时 DetermineAoiPriority 按当前 TeamId 判定)。
	// 实现在 player_team_aoi.cpp:它只依赖 ECS + InterestSystem + GridSystem,
	// 单独成一个编译单元,aoi_test 链接它时不会被连带拉进 Redis/gRPC/战斗依赖。
	static void RefreshTeammateAoi(entt::entity player);

private:
	friend class PlayerTeamFollowScope;
	friend class PlayerTeamFollowTestAccess;
	// 刷新之后要不要继续跟随:
	//   kRefreshOnly           只刷新 TeamId(目前没有调用方,保留给"只对账不动人"的场合)
	//   kFollowLeader          刷新 + 非队长跟随队长(组队服务事件、冻结解除补检查、队长扇出的成员侧)
	//   kFollowLeaderAndFanout 刷新 + 非队长跟随队长 / 队长扇出本节点成员(玩家自己进场)
	enum class FollowMode : uint8_t
	{
		kRefreshOnly = 0,
		kFollowLeader = 1,
		kFollowLeaderAndFanout = 2,
	};

	// 刷新并跟随(不扇出)。
	static void RefreshAndFollow(entt::entity player);

	// 查询签名的原入场世代SQL快照，核回执/代次/排序后ApplyMembership并按mode继续。
	// 读没读成(挑不到能发的 team 节点、调用失败、组队服务带内回 retry)时按退避再读,见 ScheduleMembershipRetry。
	static void RefreshMembership(entt::entity player, FollowMode mode);

	// 组队读的有界重试状态(docs/design/team-system.md §F.2 末「读没读成」)。纯运行时组件,不存盘,
	// 随实体销毁、定时器一并取消。定义与退避表在 player_team.cpp。
	struct MembershipRetryComp;
	// 发出序号为 readSeq 的那次读没读成:排一次重试;已排着的只把 mode 抬到更强的那一种。次数用尽就放弃,等下一个触发。
	static void ScheduleMembershipRetry(entt::entity player, uint64_t playerId, FollowMode mode, uint64_t readSeq,
										const std::string& reason);
	// 发出序号为 readSeq 的那次读成了:比它早发出的读失败时排下的重试到此作废(这次读看到的权威不会比它们旧)。
	static void SettleMembershipRetry(entt::entity player, uint64_t readSeq);

	// 把读到的成员关系写进 TeamId 组件(按 epoch 去乱序),tid 变化时修正队友 AOI。
	// 事件驱动路径,不在 per-tick 上(AGENTS §7 #5)。
	static void ApplyMembership(entt::entity player, uint64_t teamId, uint64_t epoch);

	// 非队长跟随队长:战斗 / 交接在途 / 换图在途 / battle:lock / zone 守卫全部通过之后,
	// 队长在别的场景(本节点或本 zone 的别的节点) -> 请求 SceneManager 切过去(在线带 gate,离线托管发托管落点,
	// 其余离线的不切);已在同一场景 -> RegroupToLeader。
	static void CheckFollowLeader(entt::entity player, uint64_t leaderId);

	// 同一场景实例内的归队:声明了跟随的交给 TeamFollowSystem::TryAttach(服务器驱动走位);
	// 否则按 ShouldRegroup 判定,需要时把 player 瞬移到队长脚下。
	// 只由 CheckFollowLeader 在全部守卫通过后调用;队长实体不在本节点 / 不在同一场景 / 归属交接在途时不动。
	static void RegroupToLeader(entt::entity player, uint64_t leaderId);

	// 单测通过 PlayerTeamFollowTestAccess 设定最近一次组队权威快照里的队长身份标记与默认主城配置号。
	static void SetLeadershipSnapshotForTest(entt::entity player, bool isLeader);
	static void SetDefaultMainCityForTest(uint32_t sceneConfigId);
	// 单测:这名玩家的组队读重试已排过几次(0 = 没有在排)。
	static uint32_t MembershipRetriesForTest(entt::entity player);
};
