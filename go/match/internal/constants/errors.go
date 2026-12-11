package constants

import "shared/generated/pb/table"

// match 服务业务错误码,经 JoinQueueResponse.error_code 与 TipInfoMessage.id
// 返回客户端。
//
// # 2026-09-02 修:这些码原本全部撞号
//
// 本文件以前从 1 开始手写(ErrInBattle=1、ErrAlreadyQueued=2、
// ErrChallengeSelf=20 ……),而 TipInfoMessage.id 是**全仓唯一一条数轴**,
// 客户端拿 id 去查文案:1..19 是 common 段、20..51 是 login 段。
// 于是「你正在战斗中」在客户端被查成 common 段的 kSuccess、
// 「不能挑战自己」被查成 login 段的某个登录错误 —— 全都不是本意。
//
// guild / friend 早先发现过同类问题,当时的修法是手写一个「私有段」约定
// (guild 200-219 / friend 220-239)。那只是**约定**:它拦不住新来的服务,
// 本文件就是证据 —— 没人告诉过 match 有这条轴。
//
// 现在改成机制:段由 data/tip/Tip.xlsx 的组头行声明
// (`//match_error base=16000 width=1000`),发号器按段分配并在生成期自检
// (段不重叠、码不越界、名字不重名),段表与中文文案表都是生成产物。
//
// 加一个新码 = 往 Tip.xlsx 的 //match_error 组里加一行(名字 + 中文),
// 重跑导表器,然后在下面加一行引用。不要再手写数字。
const (
	// ---- 排队 ----

	// ErrInBattle:battle:lock:{player_id} 存在,玩家已有在途战斗
	// (咨询性检查;权威判定在 scene 的 InBattleComp,见设计文档 §6)。
	ErrInBattle = uint32(table.MatchError_kMatchInBattle)
	// ErrAlreadyQueued:已有排队 ticket,不允许重复入队。
	ErrAlreadyQueued = uint32(table.MatchError_kMatchAlreadyQueued)
	// ErrModeNotOpen:该匹配模式一期未开放(5v5/3v3)或不接受直接入队(切磋);
	// 也用于 PVE_TEAM 请求的 team_size 超过副本人数上限(复用原因见 pve-team-size-matching.md §3.1)。
	ErrModeNotOpen = uint32(table.MatchError_kMatchModeNotOpen)
	// ErrTeamSizeNotConfigured:PVE 组队的 battle_config_id 在 PlayMode 表里没有开放的 PVE_TEAM 行。
	ErrTeamSizeNotConfigured = uint32(table.MatchError_kMatchTeamSizeNotConfigured)
	// ErrInternal:Redis / 发号器 / 匹配权威库等内部错误。表里标为 fault(2026-10-24 D8),计入服务端故障。
	ErrInternal = uint32(table.MatchError_kMatchInternal)
	// ErrTicketMismatch:CancelQueue 携带的 ticket 与当前记录不符。
	ErrTicketMismatch = uint32(table.MatchError_kMatchTicketMismatch)
	// ErrCancelTooLate:ticket 已进入 MATCHED 及之后状态,取消太迟。
	ErrCancelTooLate = uint32(table.MatchError_kMatchCancelTooLate)
	// ErrNotInScene:player:{id}:location 缺失,玩家不在任何场景。没有位置的
	// 玩家 gather 必败(no_location),入队前提前拒绝(设计决策 D6)。
	ErrNotInScene = uint32(table.MatchError_kMatchNotInScene)
	// ErrProbeRequired:全球匹配入队缺少有效地域探测(未探测、计划不符或已过期),客户端应重新探测后用同一 request_id 重试。
	ErrProbeRequired = uint32(table.MatchError_kMatchProbeRequired)
	// ErrNoRegionWithinLatency:探测有效,但没有任何机房在硬延迟以内(docs/design/global-match-hierarchical-pools.md §9)。
	ErrNoRegionWithinLatency = uint32(table.MatchError_kMatchNoRegionWithinLatency)

	// ---- 场景发起 PK(切磋) ----

	// ErrChallengeSelf:不能挑战自己。
	ErrChallengeSelf = uint32(table.MatchError_kMatchChallengeSelf)
	// ErrChallengeTargetOffline:被挑战者不在线。
	ErrChallengeTargetOffline = uint32(table.MatchError_kMatchChallengeTargetOffline)
	// ErrChallengeTargetBusy:被挑战者已在战斗中(battle:lock 存在)。
	ErrChallengeTargetBusy = uint32(table.MatchError_kMatchChallengeTargetBusy)
	// ErrChallengeSelfBusy:发起者/应战者自己已在战斗中。
	ErrChallengeSelfBusy = uint32(table.MatchError_kMatchChallengeSelfBusy)
	// ErrChallengePending:同一目标已挂着一个待应答挑战,后来者拒绝。
	ErrChallengePending = uint32(table.MatchError_kMatchChallengePending)
	// ErrChallengeExpired:挑战记录不存在或已过期。
	ErrChallengeExpired = uint32(table.MatchError_kMatchChallengeExpired)
	// ErrChallengeNotTarget:应答者不是该挑战的被挑战者。
	ErrChallengeNotTarget = uint32(table.MatchError_kMatchChallengeNotTarget)

	// ---- 观战(二期,设计文档 §10) ----
	// 一名玩家同一时刻只保留一条 battle 直连(客户端单条链路,battle 房间
	// directConnByPlayer 按 player_id 单槽),观战与参战不能并存;
	// 排队 / 战斗中 / 观战三态互斥(设计决策 D11)。

	// ErrSpectateWhileQueued:持有 match ticket(排队/开局中)不能观战。
	ErrSpectateWhileQueued = uint32(table.MatchError_kMatchSpectateWhileQueued)
	// ErrSpectateWhileInBattle:battle:lock 存在,战斗中不能观战。
	ErrSpectateWhileInBattle = uint32(table.MatchError_kMatchSpectateWhileInBattle)
	// ErrAlreadyWatching:并发 WatchBattle 冲突(观战标记原子抢占失败);
	// 换场由服务端自动清退旧场,客户端无需先 StopWatchBattle。
	ErrAlreadyWatching = uint32(table.MatchError_kMatchAlreadyWatching)
	// ErrNoWatchableBattle:随机观战当前没有可观战的活跃战斗。
	ErrNoWatchableBattle = uint32(table.MatchError_kMatchNoWatchableBattle)
	// ErrBattleNotWatchable:指定战斗不存在/已结束,或 battle 节点拒绝接入观众。
	ErrBattleNotWatchable = uint32(table.MatchError_kMatchBattleNotWatchable)
	// ErrSpectateOffline:观战者会话不在线。观众尚无直连时,落点分配
	// (NotifyBattleAssigned)要经 gate 回落下发(turn-based §22 D68 大厅公告),
	// 不在线就没有可路由的会话;观战首帧由直连握手快照下发(D69),不依赖大厅会话。
	ErrSpectateOffline = uint32(table.MatchError_kMatchSpectateOffline)
	// ErrSpectateFull:该场直连观众席位已满。battle → match 与 match → 客户端共用这一个码
	// (容量满是规则拒绝,不算故障);随机观战遇到满员也不换场,客户端换一场须用新的 request_id。
	ErrSpectateFull = uint32(table.MatchError_kMatchSpectateFull)
	// ErrSpectateTicketInvalid:观战订阅凭证无效或已过期(battle-spectate-tiered-fanout.md §15.2、§15.5)。
	// match 只签发凭证,这个码由 gate 在 SubscribeSpectate 验签失败时回客户端;写在这里是让 match 段的全量护栏
	// (errors_test.go)也覆盖它。
	ErrSpectateTicketInvalid = uint32(table.MatchError_kMatchSpectateTicketInvalid)
	// ErrBattleReportNotFound:取战报回放时,这一局不在本人的战报列表里(不存在、已被挤出或不是参战者),
	// 或者这一局没存回放正文。几种情况统一回这一个码,不暴露别人的对局是否存在(battle-report-replay.md BR-9)。
	ErrBattleReportNotFound = uint32(table.MatchError_kMatchBattleReportNotFound)

	// 战斗剧本(docs/design/battle-script.md §7)。都是业务拒绝,库故障一律回 ErrInternal。
	// ErrBattleScriptInvalid:提交的剧本过不了校验,具体位置在 SubmitBattleScriptResponse.invalid_detail。
	ErrBattleScriptInvalid = uint32(table.MatchError_kMatchBattleScriptInvalid)
	// ErrBattleScriptNotFound:剧本不存在、已删除,或不是本人的(不区分,不暴露别人的剧本是否存在)。
	ErrBattleScriptNotFound = uint32(table.MatchError_kMatchBattleScriptNotFound)
	// ErrBattleScriptLimitReached:本人的剧本份数已达上限。
	ErrBattleScriptLimitReached = uint32(table.MatchError_kMatchBattleScriptLimitReached)
	// ErrBattleScriptRevisionConflict:expected_revision 与当前版本不一致(别处改过或删过),刷新后再改。
	ErrBattleScriptRevisionConflict = uint32(table.MatchError_kMatchBattleScriptRevisionConflict)
	// ErrBattleScriptNotApproved:选用的玩家剧本从未通过审核。
	ErrBattleScriptNotApproved = uint32(table.MatchError_kMatchBattleScriptNotApproved)
	// ErrBattleScriptTooLarge:剧本序列化后超过单份上限(gate 对客户端消息的 1KB 包长上限决定)。
	ErrBattleScriptTooLarge = uint32(table.MatchError_kMatchBattleScriptTooLarge)
	// ErrBattleScriptLoadoutInvalid:选用条目不合法(未知模式 / 副本、官方剧本不存在或不适用于玩家方)。
	ErrBattleScriptLoadoutInvalid = uint32(table.MatchError_kMatchBattleScriptLoadoutInvalid)
	// ErrBattleScriptLoadoutFull:本人的选用条目已达上限。
	ErrBattleScriptLoadoutFull = uint32(table.MatchError_kMatchBattleScriptLoadoutFull)

	// ---- 论剑排位首发 V1(docs/design/ranked-play-season-ui-candidate.md) ----
	// ErrRankedSeasonSettling:旧季换季排空与封榜结算中,暂不接受新排位报名或预设改动。
	ErrRankedSeasonSettling = uint32(table.MatchError_kMatchRankedSeasonSettling)
	// ErrRankedPresetInvalid:所选排位预设、搭配或展示权益非法(非表内合法预设或未拥有该权益)。
	ErrRankedPresetInvalid = uint32(table.MatchError_kMatchRankedPresetInvalid)
	// ErrRankedRuleVersionMismatch:客户端携带的排位规则版本与当前生效版本不一致,须刷新大厅。
	ErrRankedRuleVersionMismatch = uint32(table.MatchError_kMatchRankedRuleVersionMismatch)

	// ---- 全服赛季战队锦标赛《群仙问道赛》V1(docs/design/season-team-tournament-v1.md) ----
	ErrTournamentNotOpen           = uint32(table.MatchError_kMatchTournamentNotOpen)
	ErrTournamentStageClosed       = uint32(table.MatchError_kMatchTournamentStageClosed)
	ErrTournamentSquadNameInvalid  = uint32(table.MatchError_kMatchTournamentSquadNameInvalid)
	ErrTournamentAlreadyInSquad    = uint32(table.MatchError_kMatchTournamentAlreadyInSquad)
	ErrTournamentSquadNotFound     = uint32(table.MatchError_kMatchTournamentSquadNotFound)
	ErrTournamentNotCaptain        = uint32(table.MatchError_kMatchTournamentNotCaptain)
	ErrTournamentSquadFull         = uint32(table.MatchError_kMatchTournamentSquadFull)
	ErrTournamentSquadLocked       = uint32(table.MatchError_kMatchTournamentSquadLocked)
	ErrTournamentInviteNotFound    = uint32(table.MatchError_kMatchTournamentInviteNotFound)
	ErrTournamentMemberNotEnough   = uint32(table.MatchError_kMatchTournamentMemberNotEnough)
	ErrTournamentLineupInvalid     = uint32(table.MatchError_kMatchTournamentLineupInvalid)
	ErrTournamentQualifierLimit    = uint32(table.MatchError_kMatchTournamentQualifierLimit)
	ErrTournamentMatchNotReady     = uint32(table.MatchError_kMatchTournamentMatchNotReady)
	ErrTournamentAlreadyCheered    = uint32(table.MatchError_kMatchTournamentAlreadyCheered)
	ErrTournamentRewardUnavailable = uint32(table.MatchError_kMatchTournamentRewardUnavailable)
	// ErrTournamentLevelTooLow:建队或接受邀请时,已落盘的角色等级低于 TournamentRule.min_level
	// (服务端校验,2026-12-11 补;docs/planning/season-team-tournament-v1.md 第八节)。
	ErrTournamentLevelTooLow = uint32(table.MatchError_kMatchTournamentLevelTooLow)

	// ---- 全服赛季战队锦标赛《群仙问道赛》V2(docs/planning/season-team-tournament-v2.md) ----
	ErrTournamentSpectateCheerCooldown = uint32(table.MatchError_kMatchTournamentSpectateCheerCooldown)
	ErrTournamentSpectateCheerInvalid  = uint32(table.MatchError_kMatchTournamentSpectateCheerInvalid)

	// ---- 全服赛季战队锦标赛《群仙问道赛》V3(docs/design/season-team-tournament-v3.md) ----
	ErrTournamentEmblemInvalid           = uint32(table.MatchError_kMatchTournamentEmblemInvalid)
	ErrTournamentPredictionClosed        = uint32(table.MatchError_kMatchTournamentPredictionClosed)
	ErrTournamentPredictionTargetInvalid = uint32(table.MatchError_kMatchTournamentPredictionTargetInvalid)
	ErrTournamentWarmupUnavailable       = uint32(table.MatchError_kMatchTournamentWarmupUnavailable)

	// ---- 万象残局坊 V1（UGC 回合解谜工坊，docs/planning/tactical-puzzle-workshop-v1.md）----
	ErrPuzzleNotFound               = uint32(table.MatchError_kMatchPuzzleNotFound)
	ErrPuzzleNotOwner               = uint32(table.MatchError_kMatchPuzzleNotOwner)
	ErrPuzzleLimitReached           = uint32(table.MatchError_kMatchPuzzleLimitReached)
	ErrPuzzleSpecInvalid            = uint32(table.MatchError_kMatchPuzzleSpecInvalid)
	ErrPuzzleTextRejected           = uint32(table.MatchError_kMatchPuzzleTextRejected)
	ErrPuzzleNotPublished           = uint32(table.MatchError_kMatchPuzzleNotPublished)
	ErrPuzzleCannotLikeOwn          = uint32(table.MatchError_kMatchPuzzleCannotLikeOwn)
	ErrPuzzleClearRequiredToLike    = uint32(table.MatchError_kMatchPuzzleClearRequiredToLike)
	ErrPuzzleSolutionReplayNotFound = uint32(table.MatchError_kMatchPuzzleSolutionReplayNotFound)

	// ---- 局外人观战交流模式 V1（docs/planning/battle-spectate-chat-v1.md）----
	ErrSpectateChatDisabled         = uint32(table.MatchError_kMatchSpectateChatDisabled)
	ErrSpectateChatEnded            = uint32(table.MatchError_kMatchSpectateChatEnded)
	ErrSpectateChatCooldown         = uint32(table.MatchError_kMatchSpectateChatCooldown)
	ErrSpectateChatRoomBusy         = uint32(table.MatchError_kMatchSpectateChatRoomBusy)
	ErrSpectateChatContentRejected  = uint32(table.MatchError_kMatchSpectateChatContentRejected)
	ErrSpectateChatCheckUnavailable = uint32(table.MatchError_kMatchSpectateChatCheckUnavailable)
)
