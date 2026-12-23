#pragma once

// 角色形象永久收藏衣柜（已拥有免费切换 / 形象卡买断解锁）与 1 小时免费试用（bit 位图存储）。
// 设计文档: docs/design/character-appearance-switch.md。
//
// 事实源:
//   - 当前永久形象: PlayerProfileComp.appearance_id(同时隐式视作已拥有,兼容旧存档零迁移)
//   - 永久已拥有位图: PlayerProfileComp.appearance_owned_bits(按 CharacterAppearance 主键 bit_index 存位)
//   - 试用位图与试用态: PlayerProfileComp.appearance_trial_used_bits / trial_appearance_id / trial_expires_at
//   - 幂等防重: ClientRequestLedgerComp(kSwitchAppearance = 7, kStartAppearanceTrial = 8),随同一次存盘提交
//   - 选角目录同步: 目录(account_role)里的外观是存档的派生副本,登录侧拿它展示选角列表、判断外观是否在删除名单里。
//       存盘提交后 OnSaveCommitted 异步调用 DataService.UpdateRoleAppearance,瞬时失败由 Tick 退避重试到确认为止,
//       实体销毁(下线、换节点)也不丢;确定性失败(参数非法、调用证明不符、scene 签不了名)不重试,
//       打 ERROR 结清。每次载入 OnPlayerLoaded 再拿已提交值对一次(只发一次;data_service 回 Aborted 才升级为重试到确认),
//       补进程退出丢掉的那一次。
//       data_service 只把它自己从存档读到的已提交外观写进目录,请求带的值只是触发,所以重发、迟到、乱序都无害
//       (docs/design/role-appearance-directory-projection.md)。
//   - 好友赠礼发件箱: PlayerProfileComp.cosmetic_gift_pending_deliveries(送礼方:灵石已扣、还没被收下的赠礼)。
//       记录和扣款同一帧写、随同一次存盘提交;提交之后才向受赠方的收件箱投递,对方收下才删。投递状态(在途、退避)
//       只在内存里,实体销毁即丢,下次载入按存档里还在的记录重投,收件箱按礼单号幂等。受赠方入账做不成时的退款
//       由收件箱在确认那一条的同一个事务里记下并投回送礼方,不经受赠方存档(docs/design/fair-monetization-v2-asset-seams.md §2.3)。
//
// 线程模型: 只在 scene EventLoop 线程调用;不新起线程、不持有裸指针成员。

#include <cstdint>
#include <functional>
#include <string>
#include <string_view>

#include "engine/core/type_define/type_define.h"
#include "entt/src/entt/entity/entity.hpp"
#include "player/system/player_inbox_registry.h"

class ActorAppearanceChangedS2C;
class AppearanceStateNotify;
class BattlePlayerSnapshot;
class BuyAppearanceSeriesBundleRequest;
class BuyAppearanceSeriesBundleResponse;
class CastCityCelebrationRequest;
class CastCityCelebrationResponse;
class CityCelebrationNotify;
class ClaimCityCelebrationGiftRequest;
class ClaimCityCelebrationGiftResponse;
class CosmeticGiftSendResultNotify;
class EquipPetCosmeticRequest;
class EquipPetCosmeticResponse;
class EquipShowcaseCosmeticRequest;
class EquipShowcaseCosmeticResponse;
class EquipSkillVfxRequest;
class EquipSkillVfxResponse;
class PetInstance;
class PlayerAllData;
class PlayerAppearanceInfo;
class SendCosmeticGiftRequest;
class SendCosmeticGiftResponse;
class StartAppearanceTrialRequest;
class StartAppearanceTrialResponse;
class SwitchAppearanceRequest;
class SwitchAppearanceResponse;

namespace player_inbox
{
	class CosmeticGiftCreditPayload;
}

namespace data_service
{
	class UpdateRoleAppearanceRequest;
	class UpdateRoleAppearanceResponse;
}

struct GrpcCallOutcome; // core/network/grpc_client_call.h

// 派生运行时组件(不入库、不序列化):记录最近一次已提交落盘的永久外观,用于 OnSaveCommitted 判变。
struct PlayerAppearanceCommittedComp
{
	std::string permanentAppearanceId;
};

class PlayerAppearanceSystem
{
public:
	// 启动与热更校验 AppearanceRule 与 CharacterAppearance(含 bit_index 映射完整性)。
	static bool ValidateTables();

	// 返回此刻应对外展示的生效外观 ID(有效试用期内返回 trial_appearance_id,否则返回永久 appearance_id)。
	static std::string EffectiveAppearanceId(entt::entity player, uint64_t nowUnixSec);

	// 组装面板完整状态(永久/生效/试用/倒计时墙钟/规则价格/可用形象卡数/bit 位图/可选列表)。
	static void FillInfo(entt::entity player, uint64_t nowUnixSec, PlayerAppearanceInfo &info);

	// 切换永久形象:已拥有免费切换(不扣卡);未拥有时仅在 expect_free_switch=false 且 card_unlockable=1 时扣形象卡买断解锁。
	// 成功返回 kSuccess,带 client_request_id 幂等防重。
	static uint32_t SwitchAppearance(entt::entity player,
									 const SwitchAppearanceRequest &request,
									 uint64_t nowUnixSec,
									 SwitchAppearanceResponse &response);

	// 服务端内部权威授形入口(供排位/副本/活动解锁调用,不对外开放 RPC):
	// 仅在 appearance_owned_bits 置位并推送状态通知,不修改当前永久外观或进行中的试用;已拥有时幂等返回 kSuccess。
	static uint32_t GrantAppearance(entt::entity player,
									std::string_view appearanceId,
									uint64_t nowUnixSec,
									bool *alreadyOwned = nullptr);

	// 开启目标形象 1 小时免费试用(按 CharacterAppearance bit_index 记位,每形象每角色限 1 次,带幂等键)。
	static uint32_t StartTrial(entt::entity player,
							   const StartAppearanceTrialRequest &request,
							   uint64_t nowUnixSec,
							   StartAppearanceTrialResponse &response);

	// B4 激励视频槽位 3：授予指定未拥有角色 1 小时临时试穿（绝不置位永久拥有位图 appearance_owned_bits）。
	static uint32_t GrantAdTrial(entt::entity player,
								 std::string_view appearanceId,
								 uint64_t nowUnixSec,
								 bool dryRun = false);

	// 手动提前取消当前试用,立即还原永久形象。
	static uint32_t CancelTrial(entt::entity player, uint64_t nowUnixSec, PlayerAppearanceInfo &info);

	// 为指定灵宠实例穿戴或清除幻化外观(cosmetic_id=0 表示恢复原形;纯外观零数值,重复提交幂等收敛)。
	static uint32_t EquipPetCosmetic(entt::entity player,
									 const EquipPetCosmeticRequest &request,
									 uint64_t nowUnixSec,
									 EquipPetCosmeticResponse &response);

	// 为指定技能启用或清除技能特效外观(cosmetic_id=0 表示恢复默认;纯画面零数值,重复提交幂等收敛)。
	static uint32_t EquipSkillVfx(entt::entity player,
								  const EquipSkillVfxRequest &request,
								  uint64_t nowUnixSec,
								  EquipSkillVfxResponse &response);

	// Steam 式按缺口 8.5 折一键补齐收藏系列缺失角色（仅扣真实充值灵石，强制幂等键与缺失列表/报价防呆）。
	static uint32_t BuySeriesBundle(entt::entity player,
									const BuyAppearanceSeriesBundleRequest &request,
									uint64_t nowUnixSec,
									BuyAppearanceSeriesBundleResponse &response);

	// 批次 B2-1：穿戴/卸下排面装饰外观（阵纹/入场横幅/聊天气泡/分享卡底纹，耗 3417 排面装饰券或免费切换，纯视觉零数值）。
	static uint32_t EquipShowcaseCosmetic(entt::entity player,
										  const EquipShowcaseCosmeticRequest &request,
										  uint64_t nowUnixSec,
										  EquipShowcaseCosmeticResponse &response);

	// 服务端内部权威授予排面装饰外观（赠礼/手记/支持者包用，不自动穿戴，幂等置位）。
	static uint32_t GrantShowcaseCosmetic(entt::entity player,
										  uint32_t cosmeticId,
										  uint64_t nowUnixSec,
										  bool *alreadyOwned = nullptr);

	// 批次 B2-2：主城和平分线施放全城同乐社交气氛道具（3418 灵灯 / 3419 烟花 / 3420 仙茶席，同分线并发上限 5，持续 120s）。
	static uint32_t CastCityCelebration(entt::entity player,
										const CastCityCelebrationRequest &request,
										uint64_t nowUnixSec,
										CastCityCelebrationResponse &response);

	// 批次 B2-2：同分线 >= 10 级玩家领取全城同乐绑定银两（仅 CURRENCY_TYPE_BIND_GOLD=3，每场限 1 次，周封顶 3000）。
	static uint32_t ClaimCityCelebrationGift(entt::entity player,
											 const ClaimCityCelebrationGiftRequest &request,
											 uint64_t nowUnixSec,
											 ClaimCityCelebrationGiftResponse &response);

	// 批次 B2-3：好友纯绑定外观/手记典藏真实灵石赠礼（强制 7 天好友无拉黑 + 每周 5 笔 + 报价防呆 + 仅扣真实灵石）。
	//
	// 两段（docs/design/fair-monetization-v2-asset-seams.md §2.5 第 1 条）：
	//   1. 本次请求：渠道合规闸、请求账本（重放直接回第一次的结果）、本地预检（标的、报价、周限额、发件箱余量、余额），
	//      然后向 friend 服务发 7 天好友 / 拉黑校验，回 kSuccess + pending = true —— 此时什么都没扣。
	//      校验期间同一请求号重发再回 pending；别的请求号回 kRateLimitExceeded。
	//   2. 校验结果回来（scene loop 线程）：作废的不理；不通过推失败结果；通过就把本地预检全部重做一遍，再落账，
	//      经 NotifyCosmeticGiftSendResult 推最终结果。推送丢了客户端拿同一个请求号重发，账本按第一次的结果回。
	// 落账恰好一次（同 §2.3）：取礼单号（发号器永久 ID）、扣灵石、周计数加一、往存档里写一条「待投递」记录、记请求账本，
	// 同一帧改完、随同一次存盘提交，不往外发任何东西。存盘提交之后（OnSaveCommitted）才向受赠方的收件箱投入账消息；
	// 收下就删记录，明确的终局拒绝才退灵石（与删记录同一次存盘），其余结局一律留着记录退避重投；载入时（OnPlayerLoaded）
	// 对存档里还在的记录重投。受赠方已经拥有由受赠方的执行器拒收、收件箱退款（送礼方这边看不到对方的衣柜）。
	static uint32_t SendCosmeticGift(entt::entity player,
									 const SendCosmeticGiftRequest &request,
									 uint64_t nowUnixSec,
									 SendCosmeticGiftResponse &response);

	// 批次 B2-3 PlayerInbox 执行器（登记在 player_inbox_registry.cpp kExecutors[7..9]）。执行器不发请求、不触发存盘：
	// 入账做不成（受赠方已经拥有、授予被确定性拒绝）时只回 kRejected（已拥有的原因码是 kCosmeticGiftTargetAlreadyOwned），
	// 收件箱确认这条为 REJECTED 的同一个事务里记下欠送礼方的退款，由它的退款循环投回送礼方，重投到对方收下为止。
	// 三种都给执行的这名玩家寄一封通知信（收到礼物 / 退款 / 收回，设计 §7.13），与改动同一帧写进他的待寄队列。
	static PlayerInboxExecResult ApplyCosmeticGiftCredit(entt::entity player, const std::string &payload);
	static PlayerInboxExecResult ApplyCosmeticGiftRefund(entt::entity player, const std::string &payload);
	static PlayerInboxExecResult ApplyCosmeticGiftRevoke(entt::entity player, const std::string &payload);

	// 服务端内部权威授予灵宠幻化权益(不自动穿戴,幂等置位并推送状态通知)。
	static uint32_t GrantPetCosmetic(entt::entity player,
									 uint32_t cosmeticId,
									 uint64_t nowUnixSec,
									 bool *alreadyOwned = nullptr);

	// 服务端内部权威授予技能特效权益(不自动启用,幂等置位并推送状态通知)。
	static uint32_t GrantSkillVfx(entt::entity player,
								  uint32_t cosmeticId,
								  uint64_t nowUnixSec,
								  bool *alreadyOwned = nullptr);

	// 解析灵宠实例当前有效的幻化外观(必须已拥有、已启用且物种适配;失效时自动回退 0 与空串)。
	static void ResolvePetCosmeticVisual(entt::entity player,
										 const PetInstance &pet,
										 uint32_t &outCosmeticId,
										 std::string &outArtKey);

	// 向玩家战斗快照写入已校验有效的技能特效覆盖映射(纯战斗画面表现零数值)。
	static void FillBattleSkillVfx(entt::entity player, BattlePlayerSnapshot &snapshot);

	// 生命周期钩子
	static void OnPlayerLoaded(entt::entity player, uint64_t nowUnixSec);
	static void OnSaveCommitted(Guid playerId, const PlayerAllData &committed, uint64_t nowMs);
	static void OnPlayerDestroyed(Guid playerId);

	// 1 秒节拍:扫描到期试用自动还原并广播,目录外观同步失败的退避重试,以及好友赠礼发件箱的在途超时与退避重投。
	static void Tick(uint64_t nowUnixSec, uint64_t nowMs);

	// ── 测试注入接缝(生产代码不调用;置空即恢复默认生产实现) ──
	// 赠礼前社交校验的判定。available = false:校验没做成(调用失败、friend 回了错误码),回服务不可用。
	struct GiftSocialVerdict
	{
		bool available{false};
		bool hasBlock{false};
		bool friendsFor7Days{false};
	};
	// 目录外观同步一次调用的结局,与 gRPC 完成回调同一约定(grpc_client_call.h 的 GrpcDone):outcome.code 与
	// grpc::StatusCode 同值;reply 只在 outcome.ok() 时非空,只在回调期间有效。
	using DirectorySyncDone = std::function<void(const GrpcCallOutcome &outcome, const data_service::UpdateRoleAppearanceResponse *reply)>;
	// 回 true = 发出去了,之后 done 在 scene loop 线程恰好调用一次;回 false = 没发出去(按瞬时失败处理),done 不会被调用。
	using DirectorySyncTransport = std::function<bool(const data_service::UpdateRoleAppearanceRequest &request, DirectorySyncDone done)>;
	using AppearanceBroadcastSender = std::function<void(entt::entity player, const ActorAppearanceChangedS2C &msg)>;
	using StateNotifySender = std::function<void(entt::entity player, const AppearanceStateNotify &notify)>;
	using SaveRequester = std::function<void(entt::entity player, const char *reason)>;
	using CelebrationBroadcastSender = std::function<void(uint64_t sceneId, const CityCelebrationNotify &notify)>;
	// 社交校验注入点(生产实现 cosmetic_gift_remote::CheckSocial)。返回 true = 已发出:done 之后在 scene loop 线程恰好调用一次,
	// 从不在注入点的调用栈内调用;返回 false = 没发出去,done 不会被调用(调用方回服务不可用)。不要捕获实体或组件。
	using GiftSocialCheckDone = std::function<void(GiftSocialVerdict verdict)>;
	using GiftSocialChecker = std::function<bool(Guid senderId, Guid targetId, GiftSocialCheckDone done)>;
	// 赠礼最终结果的推送(生产实现:经 SceneAppearanceClientPlayer.NotifyCosmeticGiftSendResult 推给送礼方客户端)。
	using GiftSendResultSender = std::function<void(entt::entity player, const CosmeticGiftSendResultNotify &notify)>;

	// 一次赠礼入账投递的结局,由投递注入点经 GiftDispatchDone 回报。
	// 两种终局拒绝都要求对方收件箱**证明它没有、也不会再有这张礼单的收据**;说不清的一律回 kOutcomeUnknown ——
	// 结局未知时这边不退款、不删记录,只重投。接线时怎样把收件箱的答复映射成这四种,见设计文档 §2.3「结局映射」。
	enum class GiftDispatchOutcome : uint8_t
	{
		kAccepted,             // 对方收件箱已收下:新建,或同一礼单号的重复投递
		kRejectedTargetGone,   // 终局拒绝:对方角色不存在,永远投不进
		kRejectedIssueExpired, // 终局拒绝:这一次签发已过收件箱的签发时间窗,且收件箱没有这张礼单的收据
		kOutcomeUnknown,       // 其余一切:超时、发不出去、对方收件箱满、服务不可用、任何说不清的错误
	};
	// 每次投递必须恰好回调一次,可以在注入点返回之前当场回调;只在 scene loop 线程回调。
	// 回调迟迟不来时 Tick 按结局未知处理并重投,此后迟到的那一次回调不作数。
	using GiftDispatchDone = std::function<void(GiftDispatchOutcome outcome)>;
	// 投递注入点(生产实现 cosmetic_gift_remote::DispatchCredit)。幂等键是礼单号(payload.gift_id);issuedAtMs 是这一次签发的时刻,
	// 和礼单号一起随存档落盘,重投时两者与载荷都原样带回(收件箱把签发时刻和载荷一起算进内容摘要,变了会被判冲突)。
	// 调用时这条记录已经随存档提交;注入点不要捕获实体或组件,结局只经 done 回报。
	using GiftCreditDispatcher = std::function<void(Guid targetPlayerId, const player_inbox::CosmeticGiftCreditPayload &payload, uint64_t issuedAtMs, GiftDispatchDone done)>;

	struct TestHooks
	{
		DirectorySyncTransport directorySync;
		AppearanceBroadcastSender broadcast;
		StateNotifySender notify;
		SaveRequester save;
		CelebrationBroadcastSender celebrationBroadcast;
		GiftSocialChecker giftSocialCheck;
		GiftCreditDispatcher giftCreditDispatch;
		GiftSendResultSender giftSendResult;
		uint32_t overrideSceneConfigId{0};
		uint64_t overrideSceneId{0};
	};
	static void SetTestHooks(TestHooks hooks);
	static void ResetTestState();
};
