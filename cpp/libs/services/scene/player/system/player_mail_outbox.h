#pragma once

// 待寄邮件(docs/design/battle-overflow-mail.md):战斗结算两包都放不下时整批改投邮件。
//
// 写入(与结算同一帧,只在 scene loop 线程):
//   BagService::ConsumeInventoryAndGrant 两包都放不下时调 GrantOverflowRoute。战斗结算把它接到这里:
//   PrepareBattleOverflow 在任何副作用之前备好条目(分封、逐封取请求号、核待寄队列余量),
//   CommitPrepared 在发布背包候选的同一段里写进 PlayerMailOutboxComp。条目随这一次存档与扣消耗、入账一起提交。
//
// 寄送(Tick,每秒一次,每名玩家至多一封在途):
//   - 只寄「最近一次已提交的存档快照里已经有」的条目(RoleAdmissionSystem::IsSnapshotCommitted,与收件箱确认、资产通道的
//     落盘判定同一个依据):结算还没落盘就寄出,进程一崩结算会重做,邮件却已经发出,物品就多了一份。
//     有条目而还没有这样的快照(刚加载,或结算那一笔还没落定)时每 mail_outbox_rules::kResaveIntervalMs 请求一次存盘:
//     加载之后第一笔存盘哪怕没有脏行也会写(SavePlayerImpl),存档里带回来的条目因此很快可寄。
//   - 玩家此刻可改(player_mutability)才寄:删条目是存档改动;交接、退出中、没有归属围栏时由下一个持有者再寄。
//   - 离场(OnPlayerLeaving):退出存盘提交之后、实体销毁之前,还欠着的各寄一次,不等结果,条目照样留在存档里。他下次上线会再寄
//     一遍,拿回的是同一封。没有这一次的话,他成交后马上下线、再也不上线,宗师的代打分成就一直压在他的存档里。
//   - 以 battle 身份签 MailAdmin.SendPersonalMail(密钥 MAIL_PRODUCER_SECRET_BATTLE,只有 scene 与 mail 两端持有)。
//     请求由条目逐字段确定性重建、不带过期时刻(邮件按首次落库那一刻算有效期);邮件按 (sender_kind, request_id) 先判重,
//     同一条重寄只会拿回原邮件。
//   - 回了 mail_id 才删条目,并请求一次存盘。其余一律留着按退避重试(mail_outbox_rules::RetryDelayMs),
//     没有放弃:物品不能因为寄不出去而消失。删了还没落盘就崩,下一次加载重寄,邮件回原邮件,再删。
//
// 没配发件密钥的环境(没有部署 mail 的调试栈)不接改投:PrepareBattleOverflow 回 kServiceUnavailable,结算照旧整笔延后,
// 玩家从临时格取回腾位后直接入包。欠下一笔永远寄不出去的物品不如不欠。
//
// 线程模型:只在 scene loop 线程调用。寄送回调不持实体句柄,按 player_id 重新取实体。

#include <cstdint>
#include <functional>
#include <vector>

#include "entt/src/entt/entity/entity.hpp"
#include "localization/server_text_ids.h"
#include "mail_outbox_rules.h"

namespace prometheus_text
{
	class Writer;
}

namespace mailpb
{
	class SendMailRequest;
}

class PlayerMailOutboxSystem
{
public:
	static constexpr double kTickIntervalSec = 1.0;
	// 一封在途超过「调用期限(grpc_call_deadline::Get(MailNodeService))+ 2 秒」还没回,当作结果未知、按退避再寄
	// (GrpcDone 契约本该在期限内以失败完成,这只兜底)。迟到的回答若是寄到了照样删条目。
	static constexpr uint64_t kInFlightLostMarginMs = 2000;
	// 战斗结算改投的多语言标题与正文令牌(玩家可见，由客户端按当前语种实时渲染)。改它们只影响之后新建的条目。
	static_assert(localization::kServerMailBattleOverflowTitle == 201003u, "ServerText.xlsx ID mismatch");
	static_assert(localization::kServerMailBattleOverflowBody == 201004u, "ServerText.xlsx ID mismatch");
	static_assert(localization::kServerMailCraftProxyFeeTitle == 201005u, "ServerText.xlsx ID mismatch");
	static constexpr const char* kBattleOverflowTitle = "@@i18n:201003";
	static constexpr const char* kBattleOverflowBody = "@@i18n:201004";
	// 跨节点/离线名匠代打净分成邮件的多语言标题令牌。
	static constexpr const char* kCraftProxyFeeTitle = "@@i18n:201005";

	// 一封备好的待寄邮件(还没写进存档)。
	struct PreparedMail
	{
		uint64_t requestId{0};
		mail_outbox_rules::MailItems items;
	};
	using PreparedMails = std::vector<PreparedMail>;

	// 一封备好的名匠代打净银两分成待寄邮件(还没写进存档)。
	struct PreparedProxyFeeMail
	{
		uint64_t requestId{0};
		uint64_t recipientPlayerId{0};
		uint64_t sourceId{0};
		uint64_t netGold{0};
		std::string title;
		std::string body;
	};

	// 一封备好的通知信(只有标题正文,还没写进存档)。
	struct PreparedNotice
	{
		uint64_t requestId{0};
		mail_outbox_rules::MailOutboxSource source{mail_outbox_rules::MailOutboxSource::kUnspecified};
		uint64_t sourceId{0};
		std::string title;
		std::string body;
	};
	// 备通知信的结论。底层类型按枚举项个数选;kCount 恒为最后一项。
	enum class NoticePrepare : uint8_t
	{
		kReady, // 备好了:信里说的那笔改动生效后 CommitPreparedNotice
		kSkip,  // 寄不了(没配发件密钥、缺持久组件、待寄太多),已打日志:改动照做,这一封不寄
		kDefer, // 请求号暂取不到:整笔改动暂缓到下一拍(号段很快补上),什么都没改

		kCount
	};

	// 本进程发不发得出邮件:配了 battle 发件密钥(至少 32 字节)。只读环境,不发请求。
	static bool IsSenderConfigured();

	// 战斗结算两包都放不下时,在任何副作用之前备好待寄条目:分封、逐封取请求号(发号器 txlog 段)、核待寄队列余量。
	// 返回 kSuccess 时 out 是备好的条目;否则 out 为空,回:
	//   kInvalidParameter   —— 空批次或 battleId 为 0;
	//   kServiceUnavailable —— 没配发件密钥(不接改投);玩家身上缺 PlayerMailOutboxComp(加载不变量被破坏,ERROR);
	//                          或请求号暂取不到(号段暂缺,WARN);
	//   kBagInsufficientBagSpace  —— 待寄队列放不下这几封(邮件长期寄不出去,WARN)。
	// 只取号,不改存档;取了号而这一笔最终没提交,号作废即可(发号器的号不要求连续)。
	static uint32_t PrepareBattleOverflow(entt::entity player, uint64_t battleId, const mail_outbox_rules::MailItems& items,
										  PreparedMails& out);
	// 把备好的条目写进存档,与结算的其余效果同一帧。不会失败:组件与余量已在 PrepareBattleOverflow 里核过。
	static void CommitPrepared(entt::entity player, uint64_t battleId, const PreparedMails& prepared, uint64_t nowMs);

	// 跨节点/离线名匠代打:在扣减买家资产前备好 95% 净银两的待寄邮件条目(只取号与核容量,不改存档)。
	static uint32_t PrepareProxyFeePayout(entt::entity buyer, uint64_t masterPlayerId, uint64_t netGold,
										  uint64_t clientRequestId, const std::string& buyerName,
										  PreparedProxyFeeMail& out);
	// 与买家扣款/扣料/防重账本同帧落入买家 WALLET 持久组的 PlayerMailOutboxComp。
	static void CommitPreparedProxyFee(entt::entity buyer, const PreparedProxyFeeMail& prepared, uint64_t nowMs);

	// 备一封写给这名玩家自己的通知信,必须排在信里说的那笔改动之前:只取请求号、核余量,不改存档。结论见 NoticePrepare。
	// source 只能是通知类来源(mail_outbox_rules::IsNoticeSource);title、body 是多语言令牌(localization::Encode)。
	static NoticePrepare PrepareNotice(entt::entity recipient, mail_outbox_rules::MailOutboxSource source,
									   uint64_t sourceId, std::string title, std::string body, PreparedNotice& out);
	// 与那笔改动同一帧写进他的待寄队列,随同一次存档提交。prepared.requestId 为 0(没备)时什么都不做。
	static void CommitPreparedNotice(entt::entity recipient, const PreparedNotice& prepared, uint64_t nowMs);

	// 定时器入口(kTickIntervalSec):对每名有可寄条目的玩家至多发一封。
	static void Tick();
	// 同 Tick,时刻由调用方给(单测用显式时刻驱动)。
	static void TickAt(uint64_t nowMs);
	// 离场收尾:退出存盘已收敛、实体随后销毁(PlayerLifecycleSystem::FinishExitAfterPersist 一行调用)。把已提交的快照里还有的条目
	// 各寄一次;在途的那一封不重复寄。只发请求,不改存档、不等回包:没寄到的由下一个持有者按常规节奏接着寄。
	static void OnPlayerLeaving(entt::entity player);

	// 一次寄送的回包要点。callOk:传输层拿到了回包。
	struct SendOutcome
	{
		bool callOk{false};
		uint32_t tipId{0};
		uint64_t mailId{0};
		// mail 以 gRPC UNAUTHENTICATED 拒了签名(判据见 mail_outbox_rules::IsSignatureRejected):邮件没写,按拒收的节奏
		// 退避、留着条目,每次失败都打 ERROR mail_outbox_stuck。与 tipId 无关,在 OnSendDone 里先于 ClassifySend 判。
		bool signatureRejected{false};
	};
	using SendDone = std::function<void(SendOutcome)>;
	// 发一封的结果。只有 kSent 之后 done 会被调用(在 loop 线程上恰好一次,从不在本次调用栈内同步调用);
	// 其余都没发出去,done 不会被调用。底层类型按枚举项个数选;kCount 恒为最后一项。
	enum class SendStart : uint8_t
	{
		kSent,
		kNoSendableNode, // 没有能发的 mail 节点(注册表里没有,或通道全在 TRANSIENT_FAILURE):多是短暂不可达
		kNoSecret,       // 没配 MAIL_PRODUCER_SECRET_BATTLE(条目是别的环境带来的):部署问题,要人处理
		kInvalidEntry,   // 条目形状不合法(加载时已打过 mail_outbox_invalid):邮件不会收,要人处理
		kSignFailed,     // 签名失败:要人处理

		kCount
	};

	// 由条目逐字段确定性地建出发给邮件的请求(不签名):sender_kind = 5(battle)、收件人 = playerId、物品按条目原序
	// (config_id 升序)、不带过期时刻(邮件按首次落库那一刻算有效期)。同一条目每次建出的字节相同,邮件据此判重。
	// 条目形状不合法(mail_outbox_rules::ValidateEntry 不过)返回 false、不改 request。
	static bool BuildSendRequest(uint64_t playerId, const MailOutboxEntry& entry, mailpb::SendMailRequest& request);

	// 寄送完成(生产与单测同一入口)。attempt 是发出这一次时记下的尝试号:同一条目判丢失后重寄,两次的请求号相同,
	// 只有尝试号能分出哪一次是当前在途的。回了 mail_id 就删条目(不论是不是当前那一次:迟到的「寄到了」照样算数);
	// 其余只处理当前在途的那一次,按 mail_outbox_rules::ClassifySend 记一次失败并退避。实体已不在或换了人时什么都不做。
	static void OnSendDone(uint64_t playerId, uint64_t requestId, uint64_t attempt, SendOutcome outcome, uint64_t nowMs);

	// 本系统对外部世界的全部依赖。生产用缺省实现;单测经 SetDependenciesForTest 替换其中几项。
	struct Dependencies
	{
		// 发不发得出邮件(IsSenderConfigured 的实现)。生产:读发件密钥环境变量。
		std::function<bool()> senderConfigured;
		// 发一封。生产:签名后经 SendableGrpcNodes 挑一个能发的 mail 节点调 MailAdmin.SendPersonalMail。
		std::function<SendStart(uint64_t playerId, const MailOutboxEntry& entry, SendDone done)> send;
		// 这一条是否已在最近一次已提交的存档快照里(可以寄)。生产:PlayerLastPersistedSnapshotComp + IsSnapshotCommitted。
		std::function<bool(entt::entity player, uint64_t requestId)> isDurable;
		// 请求尽快存一次盘。生产:PlayerLifecycleSystem::RequestKeyProgressSave。reason 只进日志。
		std::function<void(entt::entity player, const char* reason)> requestSave;
		// 现在(UTC 毫秒):Tick 与寄送回调都从它取。生产:TimeSystem::NowMillisecondsUTC。
		std::function<uint64_t()> nowMs;
	};
	// 换掉依赖:没填的成员用生产实现补齐,传 {} 即全部恢复生产实现。生产代码不调用。
	static void SetDependenciesForTest(Dependencies dependencies);

	// 重试不会自己好的寄送失败按原因导出为 scene_mail_outbox_stuck_total{reason}(2026-11-27 起,原来只有
	// metric=mail_outbox_stuck 日志;reason ∈ no_secret / invalid_entry / sign_failed / signature_rejected / mail_rejected,
	// 每项以 0 起步)。每一次失败的尝试都计,不跟日志限频。告警 SceneMailOutboxStuck 在 deploy/k8s/battle-settlement-alerts.yaml。
	static void WriteMetrics(prometheus_text::Writer& writer);
	// scene 启动时调一次;重复登记只打一行 ERROR。
	static void RegisterMetrics();
};
