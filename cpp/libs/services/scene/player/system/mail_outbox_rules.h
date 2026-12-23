#pragma once

// 待寄邮件的纯规则(docs/design/battle-overflow-mail.md)。零 ECS 依赖,只读写 PlayerMailOutboxComp,单测直接盯。
//
// 数据在 PlayerMailOutboxComp(proto/common/component/player_mail_outbox_comp.proto),写入与寄送在
// PlayerMailOutboxSystem(player_mail_outbox.h)。这里只回答「一批物品分成几封、一条记录合不合法、
// 一次寄送算什么结果、下次什么时候再试」,不知道背包、实体、时钟与网络,也不发日志。

#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <iterator>
#include <limits>
#include <map>
#include <set>
#include <string>
#include <utility>
#include <vector>

#include "proto/common/base/currency_type.pb.h"
#include "proto/common/component/player_mail_outbox_comp.pb.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/mail_error_tip.pb.h"

namespace mail_outbox_rules
{
	// 待寄的来源(落盘存 uint32)。底层类型按枚举项个数选;kCount 恒为最后一项。
	enum class MailOutboxSource : uint8_t
	{
		kUnspecified,    // 0:只会出现在坏数据里
		kBattleOverflow, // 1:战斗结算两包都放不下,source_id = battle_id
		kCraftProxyFee,  // 2:跨节点/离线名匠代打净分成,source_id = buyer_client_request_id
		// 以下三种是好友赠礼的通知信(fair-monetization-v2-asset-seams.md §7.13):只有标题正文,source_id = gift_id
		kCosmeticGiftRevoked,  // 3:送礼方付款被渠道撤销,受赠方的礼物被收回
		kCosmeticGiftReceived, // 4:受赠方收到礼物
		kCosmeticGiftRefunded, // 5:礼物没送成,灵石退回送礼方

		kCount
	};

	inline constexpr const char* kMailOutboxSourceNames[] = {"unspecified", "battle_overflow", "craft_proxy_fee",
															 "cosmetic_gift_revoked", "cosmetic_gift_received",
															 "cosmetic_gift_refunded"};
	static_assert(std::size(kMailOutboxSourceNames) == static_cast<std::size_t>(MailOutboxSource::kCount),
				  "kMailOutboxSourceNames 与 MailOutboxSource 逐项对应");

	// 只进日志。本版本不认识的来源回 "unknown"。
	constexpr const char* MailOutboxSourceName(const uint32_t storedSource)
	{
		return storedSource < std::size(kMailOutboxSourceNames) ? kMailOutboxSourceNames[storedSource] : "unknown";
	}

	// 通知信:只有标题正文,带了附件反而不合法。
	constexpr bool IsNoticeSource(const uint32_t storedSource)
	{
		return storedSource == static_cast<uint32_t>(MailOutboxSource::kCosmeticGiftRevoked) ||
			   storedSource == static_cast<uint32_t>(MailOutboxSource::kCosmeticGiftReceived) ||
			   storedSource == static_cast<uint32_t>(MailOutboxSource::kCosmeticGiftRefunded);
	}

	// 一名玩家同时至多几条待寄。正常 0 条;邮件服务长期寄不出去(不可达、邮箱满)才会攒起来。
	// 攒满之后新的改投整笔不收,战斗结算回到「两包都放不下就整笔延后」,条目留在收件箱,不丢。
	inline constexpr std::size_t kMaxEntries = 32;
	// 通知信只在待寄不到这么多条时才收:它没有附件,少寄一封只少一句话,不能占满队列、挡住带物品和带钱的信。
	inline constexpr std::size_t kMaxEntriesForNotice = kMaxEntries / 2;
	// 一封邮件的附件上限,与 go/shared/mailgrant.Bundle 同值:超了邮件服务按附件无效拒收,这一封就永远寄不出去。
	inline constexpr std::size_t kMaxItemLinesPerMail = 16;
	inline constexpr uint64_t kMaxItemCountPerMail = 4096;
	inline constexpr std::size_t kMaxCurrencyLinesPerMail = 4;
	inline constexpr uint64_t kMaxCurrencyAmountPerMail = static_cast<uint64_t>(std::numeric_limits<int64_t>::max());

	// 一封邮件的物品:配置号 -> 数量。std::map 有序,写进 items 时天然按 config_id 升序。
	using MailItems = std::map<uint32_t, uint64_t>;
	// 一封邮件的货币:币种号 -> 数量。std::map 有序,写进 currencies 时天然按 currency_type 升序。
	using MailCurrencies = std::map<uint32_t, uint64_t>;

	// 把一批物品分成若干封,每封不超过附件上限:按 config_id 升序装填,这一封满了(种类到上限或件数到上限)就开下一封,
	// 同一种装不下就把余量拆到下一封。配置号或数量为 0 的项跳过(调用方的缺陷,不该出现)。空批次返回空。纯函数。
	inline std::vector<MailItems> SplitIntoMails(const MailItems& items)
	{
		std::vector<MailItems> mails;
		MailItems current;
		uint64_t currentTotal = 0;
		for (const auto& [configId, count] : items)
		{
			if (configId == 0 || count == 0)
			{
				continue;
			}
			uint64_t remaining = count;
			while (remaining > 0)
			{
				if (current.size() >= kMaxItemLinesPerMail || currentTotal >= kMaxItemCountPerMail)
				{
					mails.push_back(std::move(current));
					current = MailItems{};
					currentTotal = 0;
				}
				const uint64_t take = std::min(remaining, kMaxItemCountPerMail - currentTotal);
				current[configId] += take;
				currentTotal += take;
				remaining -= take;
			}
		}
		if (!current.empty())
		{
			mails.push_back(std::move(current));
		}
		return mails;
	}

	// 按号找一条;没有返回 nullptr。只读。
	inline const MailOutboxEntry* Find(const PlayerMailOutboxComp& outbox, const uint64_t requestId)
	{
		for (const auto& entry : outbox.entries())
		{
			if (entry.request_id() == requestId)
			{
				return &entry;
			}
		}
		return nullptr;
	}

	// 追加一条物品条目(收件人为本队列所属玩家)。余量、号与物品形状由调用方事先核过,这里不再判。
	inline void Append(PlayerMailOutboxComp& outbox, const uint64_t requestId, const MailOutboxSource source,
					   const uint64_t sourceId, const std::string& title, const std::string& body, const MailItems& items,
					   const uint64_t createdAtMs)
	{
		auto* entry = outbox.add_entries();
		entry->set_request_id(requestId);
		entry->set_source(static_cast<uint32_t>(source));
		entry->set_source_id(sourceId);
		entry->set_title(title);
		entry->set_body(body);
		for (const auto& [configId, count] : items)
		{
			auto* item = entry->add_items();
			item->set_config_id(configId);
			item->set_count(count);
		}
		entry->set_created_at_ms(createdAtMs);
	}

	// 追加一条带指定收件人与货币附件的条目(如跨节点/离线名匠代打净分成)。
	inline void AppendCurrency(PlayerMailOutboxComp& outbox, const uint64_t requestId, const MailOutboxSource source,
							   const uint64_t sourceId, const uint64_t recipientPlayerId, const std::string& title,
							   const std::string& body, const MailCurrencies& currencies, const uint64_t createdAtMs)
	{
		auto* entry = outbox.add_entries();
		entry->set_request_id(requestId);
		entry->set_source(static_cast<uint32_t>(source));
		entry->set_source_id(sourceId);
		entry->set_recipient_player_id(recipientPlayerId);
		entry->set_title(title);
		entry->set_body(body);
		for (const auto& [currencyType, amount] : currencies)
		{
			auto* currency = entry->add_currencies();
			currency->set_currency_type(currencyType);
			currency->set_amount(amount);
		}
		entry->set_created_at_ms(createdAtMs);
	}

	// 摘掉这个号的全部条目(坏数据里可能重复),返回摘掉了几条;其余条目的相对顺序不变。
	inline std::size_t Remove(PlayerMailOutboxComp& outbox, const uint64_t requestId)
	{
		std::size_t removed = 0;
		auto* entries = outbox.mutable_entries();
		for (int index = entries->size() - 1; index >= 0; --index)
		{
			if (entries->Get(index).request_id() == requestId)
			{
				entries->DeleteSubrange(index, 1);
				++removed;
			}
		}
		return removed;
	}

	// 一条记录是不是一封邮件服务肯收的信:
	//   - 物品与货币不能同时为空,只有通知信(IsNoticeSource)反过来必须都为空;
	//     物品至多 16 种、按 config_id 严格升序、数量非 0、合计不超过 4096 件;
	//   - 货币至多 4 种、币种合法、按 currency_type 严格升序、数量在 1..INT64_MAX 内;
	//   - 标题非空。空串 = 合法;否则是第一处问题的原因(只进日志)。
	inline std::string ValidateEntry(const MailOutboxEntry& entry)
	{
		if (entry.request_id() == 0)
		{
			return "zero_request_id";
		}
		if (entry.source() == static_cast<uint32_t>(MailOutboxSource::kUnspecified))
		{
			return "unspecified_source";
		}
		if (entry.title().empty())
		{
			return "empty_title";
		}
		const bool hasAttachment = entry.items_size() != 0 || entry.currencies_size() != 0;
		if (IsNoticeSource(entry.source()))
		{
			return hasAttachment ? "notice_with_attachment" : std::string{};
		}
		if (static_cast<std::size_t>(entry.items_size()) > kMaxItemLinesPerMail || !hasAttachment)
		{
			return "bad_item_line_count";
		}
		if (static_cast<std::size_t>(entry.currencies_size()) > kMaxCurrencyLinesPerMail)
		{
			return "bad_currency_line_count";
		}
		uint32_t previous = 0;
		uint64_t total = 0;
		for (const auto& item : entry.items())
		{
			if (item.config_id() == 0 || item.count() == 0)
			{
				return "zero_config_or_count";
			}
			if (item.config_id() <= previous)
			{
				return "items_not_ascending";
			}
			if (item.count() > kMaxItemCountPerMail - total)
			{
				return "too_many_items";
			}
			previous = item.config_id();
			total += item.count();
		}
		bool hasPrevCurrency = false;
		uint32_t prevCurrency = 0;
		for (const auto& currency : entry.currencies())
		{
			if (!common::base::CurrencyType_IsValid(static_cast<int>(currency.currency_type())))
			{
				return "unknown_currency_type";
			}
			if (currency.amount() == 0 || currency.amount() > kMaxCurrencyAmountPerMail)
			{
				return "bad_currency_amount";
			}
			if (hasPrevCurrency && currency.currency_type() <= prevCurrency)
			{
				return "currencies_not_ascending";
			}
			hasPrevCurrency = true;
			prevCurrency = currency.currency_type();
		}
		return {};
	}

	// 加载时的卫生检查:空串 = 合法;否则是第一处问题的原因(只进日志)。
	// 不合法的记录照样原样携带、照样尝试寄送,不在加载时改写:删掉它等于把欠玩家的物品抹掉,而它是不是坏数据要人看。
	// 本版本不认识的来源不算问题。
	inline std::string Validate(const PlayerMailOutboxComp& outbox)
	{
		if (static_cast<std::size_t>(outbox.entries_size()) > kMaxEntries)
		{
			return "too_many_entries";
		}
		std::set<uint64_t> seen;
		for (const auto& entry : outbox.entries())
		{
			if (const auto problem = ValidateEntry(entry); !problem.empty())
			{
				return problem;
			}
			if (!seen.insert(entry.request_id()).second)
			{
				return "duplicate_request_id";
			}
		}
		return {};
	}

	// 一次寄送的结果。底层类型按枚举项个数选;kCount 恒为最后一项。
	enum class SendVerdict : uint8_t
	{
		kDelivered,    // 邮件回了 mail_id(含判重回原邮件):可以删条目
		kRejected,     // 邮件明确拒收:邮箱满(等玩家删信),或附件无效 / 请求冲突 / 参数错(要人处理)
		kUnknown,      // 结果未知:没拿到回包、邮件回故障码或本版本不认识的码、成功却没有 mail_id。邮件可能已经写了
		kTerminalDrop, // 终态不可投递(收件人角色已删除):审计后删条目,避免永久阻塞发件玩家出箱

		kCount
	};

	// callOk:传输层拿到了回包;tipId:回包 error_message.id;mailId:回包 mail_id。
	// 只有拒收码表里列出的业务拒绝算明确拒收;收件人已删角为终态放弃;故障码与码表外的码一律按结果未知。纯函数。
	constexpr SendVerdict ClassifySend(const bool callOk, const uint32_t tipId, const uint64_t mailId)
	{
		if (!callOk)
		{
			return SendVerdict::kUnknown;
		}
		if (tipId == 0 || tipId == static_cast<uint32_t>(kSuccess))
		{
			return mailId != 0 ? SendVerdict::kDelivered : SendVerdict::kUnknown;
		}
		switch (tipId)
		{
		case static_cast<uint32_t>(kMailRecipientDeleted):
			return SendVerdict::kTerminalDrop;
		case static_cast<uint32_t>(kMailRecipientBoxFull):
		case static_cast<uint32_t>(kMailAttachmentInvalid):
		case static_cast<uint32_t>(kMailRequestConflict):
		case static_cast<uint32_t>(kInvalidParameter):
			return SendVerdict::kRejected;
		default:
			return SendVerdict::kUnknown;
		}
	}

	// 只有邮箱满是玩家删信就能自己好的拒收;其余拒收(附件无效、请求冲突、参数错)重试不会变,要人看。只决定日志级别。
	constexpr bool NeedsManualFollowUp(const uint32_t tipId)
	{
		return tipId == static_cast<uint32_t>(kMailAttachmentInvalid) ||
			   tipId == static_cast<uint32_t>(kMailRequestConflict) || tipId == static_cast<uint32_t>(kInvalidParameter);
	}

	// mail 的 MailAdmin 对验签不过的请求回 gRPC UNAUTHENTICATED(go/mail/internal/server/server.go 的 caller)。
	// 成因只有两种,重试都不会自己变好,要人处理:两边 MAIL_PRODUCER_SECRET_BATTLE 不同;或两边时钟相差超过 5 分钟
	// (go/shared/serviceauth 的签名时间窗口)。验签在业务之前,邮件没有写:与 ClassifySend 的「结果未知」不同,
	// 这里按拒收重试不会重复。值 16 与 grpc::StatusCode::UNAUTHENTICATED 同值(与 grpc_client_call.h 同一约定)。
	inline constexpr uint32_t kGrpcStatusUnauthenticated = 16;
	constexpr bool IsSignatureRejected(const uint32_t grpcStatusCode)
	{
		return grpcStatusCode == kGrpcStatusUnauthenticated;
	}

	// 寄送失败之后多久再试:按连续失败次数(含本次,>= 1)翻倍,最多翻 8 次再封顶。没有放弃:物品不能因为寄不出去而消失。
	//   结果未知(含没发出去):1 秒起,封顶 60 秒 —— 多是邮件短暂不可达,恢复要快;
	//   明确拒收:30 秒起,封顶 5 分钟 —— 邮箱满要等玩家删信,删完最多再等 5 分钟。
	inline constexpr uint64_t kUnknownRetryBaseMs = 1000;
	inline constexpr uint64_t kUnknownRetryCeilingMs = 60ULL * 1000ULL;
	inline constexpr uint64_t kRejectedRetryBaseMs = 30ULL * 1000ULL;
	inline constexpr uint64_t kRejectedRetryCeilingMs = 5ULL * 60ULL * 1000ULL;

	constexpr uint64_t RetryDelayMs(const bool rejected, const uint32_t failStreak)
	{
		const uint64_t base = rejected ? kRejectedRetryBaseMs : kUnknownRetryBaseMs;
		const uint64_t ceiling = rejected ? kRejectedRetryCeilingMs : kUnknownRetryCeilingMs;
		const uint32_t doublings = failStreak == 0 ? 0 : std::min<uint32_t>(failStreak - 1, 8);
		return std::min(base << doublings, ceiling);
	}

	// 有条目而还没有一条出现在已提交的存档快照里时,隔多久请求一次存盘(与 player_inbox_rules::kResaveIntervalMs 同值:
	// 等落盘期间补请求存盘的间隔)。不每拍都压:存盘路径故障时不变成重试风暴。
	inline constexpr uint64_t kResaveIntervalMs = 5000;

	// 失败日志的节拍:连续失败的第 1 次,之后每 8 次一行(同 player_inbox_rules::kStuckWarnEveryFailures 的取法)。
	// 用在按「结果未知」节奏重试的失败上(没发出去、邮件不可达、结果未知):重试封顶 60 秒,封顶后约 8 分钟一行,
	// 落在 [10m] 日志窗口之内。邮箱满的 WARN 也用它(封顶 5 分钟,约 40 分钟一行;它等玩家删信,没有值班查询盯着)。
	// 要人处理的拒收(NeedsManualFollowUp)不用这个节拍,每次失败都打:按拒收节奏封顶后 40 分钟才一行,
	// 值班查询 metric=mail_outbox_stuck 的 [10m] 窗口里大多数时候会是空的。
	inline constexpr uint32_t kFailureLogEvery = 8;
	constexpr bool IsFailureLogDue(const uint32_t failStreak)
	{
		return failStreak == 1 || (failStreak != 0 && failStreak % kFailureLogEvery == 0);
	}
} // namespace mail_outbox_rules
