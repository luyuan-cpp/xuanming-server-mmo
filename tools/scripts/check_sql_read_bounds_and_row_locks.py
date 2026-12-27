#!/usr/bin/env python3
r"""Go 服务里五类只在规模、并发或故障上来之后才出事的读写库写法。做法与逐处结论见
docs/design/horizontal-scale-logical-db.md §8.7「读量要有上界」「锁不存在的行等于没锁」「一条语句改一批行」「两个列的 OR 要拆开查」「失败的读不当成没有」。

为什么有这个脚本:五类写法编译能过、单机测试也能过。第一、四类等积压或人数上来才超时,第二、三类要两笔事务恰好同时到才写坏数据或者死锁,
第五类要等到某一次读写真的失败。规则光写在文档里,下一个写代码的人(多半是 AI)不会记得。本脚本不编译、不连库,只读 go/ 下非测试代码的文本。

规则一 聚合读要有上界:COUNT / SUM / MIN / MAX / SELECT DISTINCT 没有 LIMIT,又没有按一个实体的键等值取行,读的行数就随全服规模、积压或历史涨。
  放在玩家请求里会拖慢请求;放在周期指标里,积压越多读得越慢,把同一循环里的正事也拖停。DISTINCT 回的行再少,也要先把范围里的行都读一遍。
  改法:只看最该看的前 N 行(SELECT COUNT(*) FROM (SELECT 1 ... LIMIT n) t),或只问有没有(LIMIT 1);只想知道有哪几个值的,顺着索引一个值一个值往后跳
  (WHERE c > 上一个 ORDER BY c LIMIT 1,例子是 go/guild/internal/data/guild_repo.go 的 guildZones)。
规则二 先查再插要排得上队:同一个函数里先读一张表、查不到再往里插。两笔事务会都看到「没有」,然后各写各的。
  加了 FOR UPDATE 也一样:本仓的权威库连接都是读已提交,TiDB 在读已提交下不锁不存在的行。
  改法:先锁一行一定存在的(角色护栏、容量行、父行);或者用 lockRowTx(go/match/internal/authority/row_lock.go)先把行插上再锁;
  或者靠主键 / 唯一键只插不改,让后到的撞键。
规则三 别人也会锁的行,一条语句只锁一行:带 LIMIT 或按一串键改的 UPDATE / DELETE,一次写多行的 INSERT ... ON DUPLICATE KEY UPDATE,
  带 LIMIT(LIMIT 1 除外)或按一串键取的 SELECT ... FOR UPDATE,都是一次锁许多行,先锁哪一行不由我们定,写了 ORDER BY 也一样。
  别的事务要是逐行锁同一批行,两边各锁着一行等对方就是死锁(1213),整批白做。
  改法:先普通读出一批主键,再一行一笔事务地改;几行必须一起成功的,在一个事务里按主键升序逐行点锁再改;只是要看一眼的,不加锁。
规则四 「在 A 列或在 B 列」不写成 a=? OR b=?:一个人可能是攻方也可能是守方、是买方也可能是卖方,两边各有一条索引。写成一条 OR,
  一条索引只管得到其中一支;能不能把两条索引合起来用要看优化器和版本,没合上就按前面的公共条件(一季、一个区)整段读。
  改法:两边各查一次再合起来(UNION ALL 各带自己的 ORDER BY 与 LIMIT,或者两条语句);要加锁的读分成两条语句。
规则五 库、Redis、别的服务回的错误不许扔:x, _ := repo.Read(ctx, ...),或者 if x, err := repo.Read(ctx, ...); err == nil { ... } 后面没有 else。
  扔掉以后「没读到」和「没有」分不开:该拦的没拦,没写成的当成写成了,整块页面空着也没人报错。2026-12-24 查出的例子:
  读赛季行失败一次,这一季的来源片就绑到错的榜上、再也不改;帮战总览有四条语句一直发不出去,却只表现为没有数据。
  改法:把错误返回去;只影响展示、不该让整个请求失败的,记一条日志。

说得出理由可以留着的,登记在 JUDGED_AGGREGATES / JUDGED_INSERTS / JUDGED_BATCH_LOCKS / JUDGED_EITHER_COLUMN / JUDGED_DROPPED_ERRORS;
登记了、扫描时却对不上的也红,免得理由留在已经改掉的代码上。

查不到的:按实体键等值、但这个键名下行数没有上界的读(例如一名玩家的全部历史),以及要排序取前几条、却没有索引直接给出这个顺序的读;
读与插分在两个函数里的;没写 LIMIT 也没有一串键、按二级索引改多行或锁多行的;SQL 写在函数外的常量里(只影响规则二)、或整段由变量拼出来的;
OR 的几支里有一支比的是常量(例如 public_board=1),那不是按键取行,不算规则四;
规则五只认第一个参数是 ctx、又从名字看得出是存储或客户端的调用,不认:函数自己没有 error 返回值、在里面把错误吞掉的,
连赋值都没有的调用,赋给外面声明的 err 的。

谁跑:CI 每次提交(.github/workflows/sql-read-bounds-and-row-locks.yml);改了 Go 里 SQL 的人在本机先跑一次,几秒。
红了怎么办:先按上面的改法改;确实不用改的才登记,理由写清上界从哪来、靠哪一行真实存在的行(哪个唯一键)排队、或者为什么没有别人逐行锁这批行(撞上了由谁整笔重做)。
「量小」「不会同时」不算理由。

用法:python3 tools/scripts/check_sql_read_bounds_and_row_locks.py [--root <仓库根>]
退出码:0 = 干净;1 = 有违规;2 = 用法或环境错误。
"""
from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

DESIGN = 'docs/design/horizontal-scale-logical-db.md'

# (文件, SQL 片段) -> 为什么读的行数有上界,或者为什么不在要紧的路径上。
JUDGED_AGGREGATES: dict[tuple[str, str], str] = {
    ('go/data_service/internal/store/route_store.go', 'FROM player_route WHERE home_zone IN ('):
        '网关的角色上限检查用:只问设了上限、还开着创角的区,每区 10 秒一次,行数就是这道上限管着的角色数,只读索引',
    ('go/data_service/internal/store/schema.go', 'HAVING COUNT(*) > 1'): '迁移建唯一键之前核一遍重复值,人工触发',
    ('go/data_service/internal/store/snapshot_store.go', 'MAX(created_at) FROM player_snapshot WHERE zone_id = ?'):
        'GM 整区回档,人工触发,按审计片分批读',
    ('go/data_service/internal/store/snapshot_store.go', 'DISTINCT player_id FROM player_snapshot WHERE zone_id = ?'):
        '线上没有调用方,整区回档用的是上一条',
    ('go/data_service/internal/store/transaction_log_store.go', 'FROM transaction_log'):
        'GM 查流水,人工触发,读单独的审计库;要的就是真实总数,少了会把截断的结果当成全部',
    ('go/db/internal/logic/pkg/proto_sql/db.go', 'WHERE version = ? AND dirty = 0'): '迁移版本表,一个版本一行',
    ('go/friend/internal/data/recommend_repo.go', 'MIN(player_id), MAX(player_id) FROM friend'): 'player_id 是主键第一列,两端各读一行',
    ('go/mail/internal/data/repo.go', 'owner_player_id=0 AND guild_id=0 AND kind IN (0,2) AND expire_ms>?'):
        '有效的全服邮件至多 MaxActiveSystemMails 封,满了就拒发',
    ('go/match/internal/authority/outcome_outbox.go', 'MIN(archived_ms)'): '里层每一类只取前 outcomeOutboxBacklogRows 行',
    ('go/match/internal/authority/spectator.go', 'MAX(player_id),0) FROM match_spectator'): 'player_id 是主键,读一行',
    ('go/match/internal/authority/tournament_scale.go', 'is_third_place=1'): '一季淘汰赛至多 16 强,十几场对局',
    ('go/shared/dbguard/dbguard.go', 'MAX(LENGTH('): '列宽巡检工具,线上没有调用方',
    ('go/shared/dbguard/sweep.go', 'SELECT COUNT(*) FROM'): '同上',
}

_ACTOR = '先锁本人的角色护栏行,同一个人的写入排队'
_SEED = '单行表,先插再锁,锁住以后再比对'

# (文件, 函数, 表) -> 查不到的时候靠什么排队。
JUDGED_INSERTS: dict[tuple[str, str, str], str] = {
    ('go/chat/internal/authority/platform_recheck.go', 'claimPlatformRecheck', 'chat_platform_recheck_claim'):
        '主键带第几次尝试,INSERT IGNORE 没插进去就是别的副本先认领了',
    ('go/chat/internal/authority/retract_report.go', 'checkAndRecordRepeatSpam', 'chat_repeat_event'):
        '近似计数,不排队是定下来的取舍:至多多放过同时在途的几条(actor_verify.go 文件头)',
    ('go/chat/internal/authority/retract_report.go', 'checkAndRecordPrivateTarget', 'chat_private_daily_target'):
        '近似计数,同上;同一个目标靠主键只记一次',
    ('go/chat/internal/authority/store.go', 'ensurePolicy', 'chat_policy'): _SEED,
    ('go/chat/internal/authority/store.go', 'Send', 'chat_send_authority'):
        '同一请求号靠主键裁决,后到的撞键后读先到的那条;每秒条数是近似限流(actor_verify.go 文件头)',
    ('go/data_service/cmd/debug_import/main.go', 'overwrite', 'player_store'): '本机调试导入;写权行不存在就报错,不往下插',
    ('go/data_service/internal/store/account_channel_identity.go', 'UpsertChannelIdentity', '{AccountChannelIdentityTableName}'):
        '要写时先锁账号行;锁外那次读只用来在没变化时省掉写,值每次都以这次登录拿到的为准',
    ('go/data_service/internal/store/account_tradable_quota.go', 'SyncAccountStage1Tradable', '{AccountRoleTradableQuotaTableName}'):
        '先锁账号行',
    ('go/friend/internal/data/friend_repo.go', 'CreateRequest', 'friend_request'): '先锁双方的好友容量行,缺行就回事务外补上再重来',
    ('go/guild/internal/data/guild_rename_repo.go', 'holdGuildName', 'guild_name_hold'):
        '旧名唯一;放得出这个名字的只有正占着它的帮,那个帮的帮会行已经锁着',
    ('go/guild/internal/data/jianghu_grudge_repo.go', 'RecordJianghuDuelResult', 'guild_jianghu_grudge_applied'):
        '只插不改,同一局后到的撞主键整笔回滚',
    ('go/guild/internal/data/trial_launch_repo.go', 'PrepareTrialLaunch', 'guild_trial_launch_role'): '先锁帮会行和全员的角色护栏行',
    ('go/guild/internal/data/trial_lobby_sql.go', 'createSQL', 'guild_trial_lobby'): '先锁帮会行和全员的角色护栏行',
    ('go/guild/internal/data/trial_lobby_sql.go', 'createSQL', 'guild_trial_lobby_slot'): '同上',
    ('go/guild/internal/data/war_repo.go', 'PostBounty', '{guildWarBountyTable}'): '先锁被追杀的人的帮战状态行,没有就先插上',
    ('go/guild/internal/data/war_repo.go', 'SettleWarBattle', '{guildWarBattleTable}'): '只插不改,同一局后到的撞主键整笔回滚',
    ('go/guild/internal/data/war_repo.go', 'IssueFeud', '{guildWarFeudTable}'): '先按帮会号升序锁两帮的帮会行',
    ('go/login/cmd/password_admin/main.go', 'writeCredential', 'user_accounts'): '运维工具;新建只插不改,后到的撞主键报错',
    ('go/mail/internal/data/campaign.go', 'createCampaign', 'mail_campaign'): '发件请求号和活动号各有唯一键,后到的撞键后读先到的那条',
    ('go/mail/internal/data/campaign.go', 'Import', 'mail_campaign_shard'): '先锁活动行',
    ('go/mail/internal/data/inbox.go', 'materialize', 'mail_state'): '调用方先锁本人的邮箱行',
    ('go/mail/internal/data/repo.go', 'Send', 'mail_message'): '个人邮件先锁收件人的邮箱行;全服和帮会邮件靠发件请求号的唯一键',
    ('go/mail/internal/data/repo.go', 'Send', 'mail_state'): '只给个人邮件插,收件人的邮箱行已经锁着',
    ('go/match/internal/authority/battle_script.go', 'submitBattleScriptOnce', 'match_battle_script'): _ACTOR,
    ('go/match/internal/authority/battle_script.go', 'setBattleScriptLoadoutOnce', 'match_battle_script_loadout'): _ACTOR,
    ('go/match/internal/authority/challenge.go', 'CreateOpenChallengeWithRules', 'match_challenge_invitation'): _ACTOR,
    ('go/match/internal/authority/challenge.go', 'createChallengeOnce', 'match_challenge_invitation'): '先锁双方的角色护栏行',
    ('go/match/internal/authority/challenge.go', 'decideChallengeOnce', 'match_direct_intent'): '先锁双方的角色护栏行,再锁战帖行',
    ('go/match/internal/authority/jianghu_duel.go', 'createJianghuDuelInviteOnce', 'match_jianghu_duel_cooldown'): '先锁双方的角色护栏行',
    ('go/match/internal/authority/join_prepare.go', 'prepareJoinOnce', 'match_join_intent'): _ACTOR,
    ('go/match/internal/authority/policy.go', 'EnsureGlobalPolicy', 'match_global_policy'): _SEED,
    ('go/match/internal/authority/ranked.go', 'ensureActiveSeasonTx', 'match_ranked_season'):
        '只在空表时插第一季,后到的撞主键后读先到的那条',
    ('go/match/internal/authority/ranked.go', 'ApplyRankedRating', 'match_ranked_player_season'): '先锁本人的评分行,没有就先插上',
    ('go/match/internal/authority/ranked_rollover.go', 'rolloverOpenNextSeason', 'match_ranked_season'): '先锁旧赛季行,新赛季行只插不改',
    ('go/match/internal/authority/ranked_rollover.go', 'rolloverKeyStandings', 'match_ranked_player_season'):
        '不是补行:用多行 upsert 成批改刚锁住的那些行',
    ('go/match/internal/authority/ranked_rollover.go', 'rolloverGrantHonors', 'match_ranked_player_season'): '同上',
    ('go/match/internal/authority/ranked_underdog.go', 'recordRankedUnderdogBattleTx', 'match_ranked_underdog_battle'): '先锁这一季的赛季行',
    ('go/match/internal/authority/shared_battle_report.go', 'createBattleShareCardTx', 'match_shared_battle_report'): _ACTOR,
    ('go/match/internal/authority/store.go', 'cancelIntentOnce', 'match_join_intent'): _ACTOR,
    ('go/match/internal/authority/tactical_puzzle.go', 'SaveTacticalPuzzleDraft', 'match_tactical_puzzle'): _ACTOR,
    ('go/match/internal/authority/tactical_puzzle.go', 'recordTacticalPuzzleBattleCompletionTx', 'match_tactical_puzzle_clear'): '先锁残局行',
    ('go/match/internal/authority/tournament.go', 'ensureTournamentSeasonTx', 'match_tournament_season'):
        '只在空表时插第一季,后到的撞主键后读先到的那条',
    ('go/match/internal/authority/tournament.go', 'CreateTournamentSquad', 'match_tournament_member'):
        '主键是(赛季, 玩家),只插不改,同一个人后到的撞键整笔回滚',
    ('go/match/internal/authority/tournament.go', 'InviteTournamentMember', 'match_tournament_invite'):
        '先锁双方的角色护栏行,同一个人收到的邀请排队数',
    ('go/match/internal/authority/tournament.go', 'RespondTournamentInvite', 'match_tournament_member'): _ACTOR,
    ('go/match/internal/authority/tournament.go', 'PrepareTournamentMatch', 'match_tournament_match'): '先锁一条配对闸和本队的战队行',
    ('go/match/internal/authority/tournament.go', 'PrepareTournamentWarmup', 'match_tournament_match'): '先锁一条配对闸和本队的战队行',
    ('go/match/internal/authority/tournament.go', 'transitionToKnockout', 'match_tournament_match'): '先锁赛季行和全部配对闸',
    ('go/match/internal/authority/tournament.go', 'openNextTournamentSeason', 'match_tournament_season'):
        '先锁当前赛季行,下一季的行只插不改',
    ('go/match/internal/authority/tournament.go', 'PredictTournamentMatch', 'match_tournament_prediction'): '先锁本人那条观赛闸',
    ('go/match/internal/authority/tournament_scale.go', 'settleTournamentPredictionBatch', 'match_tournament_predictor'):
        '不是补行:用多行 upsert 成批改刚锁住的那些行',
    ('go/match/internal/authority/trial_challenge_card.go', 'createTrialChallengeCardTx', 'match_trial_challenge_card'): _ACTOR,
    ('go/match/internal/team/sql_mutate.go', 'commitDecision', 'team_invite_index'): '被邀请人的护栏行已经锁着,同一个人收到的邀请排队',
    ('go/rank/internal/data/remove.go', 'Remove', 'rank_mutation'): '先锁榜行',
    ('go/rank/internal/data/repo.go', 'Submit', 'rank_input_receipt'): '先锁本片的片行;片行还没有时先锁榜行再查一遍',
    ('go/rank/internal/data/repo.go', 'Freeze', 'rank_settlement'): '先锁榜行',
    ('go/shared/authoritysql/catalog.go', 'EnsureCatalogSchema', 'route_meta'): '单行表,只插不改,撞主键就是别人已经建好',
    ('go/shared/ownerauthority/ownerauthority.go', 'beginTransitionOnce', 'owner_record'):
        '没有行时只插不改,撞主键由外层整笔重来,按先到的那条判',
    ('go/shared/ownerauthority/ownerauthority.go', 'renewInstanceLeaseOnce', 'owner_instance_lease'): '同上',
}

_RERUN = '两批撞上时输的一方整笔重做'
_HELD = '这些行在同一笔事务里前面已经锁住了'

# (文件, SQL 片段) -> 为什么没有别的事务逐行锁同一批行,或者撞上了由谁整笔重做。
JUDGED_BATCH_LOCKS: dict[tuple[str, str], str] = {
    ('go/data_service/internal/store/account_role_admission_store.go', 'FROM account_role_trade_holder WHERE listing_id=? ORDER BY'):
        '持有者行只在角色行锁下插入、改排空,调用方都已锁着角色行',
    ('go/data_service/internal/store/account_role_initial_store.go', 'INSERT INTO player_store'):
        '同一名角色的几行初始行,角色行提交之前没有别人写它们;补行的工具先锁闸门行',
    ('go/data_service/internal/store/snapshot_store.go', 'DELETE FROM player_snapshot'): '快照只插不改,没有别的语句锁它的行',
    ('go/data_service/internal/store/transaction_log_store.go', 'DELETE FROM transaction_log'): '流水只插不改,没有别的语句锁它的行',
    ('go/mail/internal/data/inbox.go', 'UPDATE mail_state SET deleted_ms=?'):
        '先锁他的邮箱行;过期清扫不锁邮箱行,但只碰过了保留期的邮件,这里改的都没过期',
    ('go/mail/internal/data/sweep.go', 'DELETE FROM mail_state'): '先锁邮件行;玩家的事务在一封邮件里只锁自己那一行,不会和这里互等',
    ('go/match/internal/authority/battle_script.go', 'DELETE FROM match_battle_script_review'):
        '审核流水只插不改;两个副本删到同一页时,输的一方下一轮再删',
    ('go/match/internal/authority/challenge.go', 'DELETE FROM match_challenge_invitation WHERE challenger_player_id=?'):
        '先锁发起人的角色护栏行;别的事务一笔只碰一张战书,会删到同几张的只有应战人的删角清理,撞上时输的一方重做',
    ('go/match/internal/authority/challenge.go', 'DELETE FROM match_jianghu_duel_invitation WHERE challenger_captain_id=?'): '同上',
    ('go/match/internal/authority/jianghu_duel.go', 'DELETE FROM match_jianghu_duel_cooldown WHERE challenger_player_id=?'):
        '先锁发起人的角色护栏行,他下战书和他的删角清理都在那里排队;成局后扣回次数不锁护栏行,只改 target_player_id=0 那一行,这里不删它',
    ('go/match/internal/authority/completion_payload_purge.go', 'UPDATE match_formation SET create_request'):
        '都是已经了结的局,别的事务一笔只锁一局;同一局只归一个副本清',
    ('go/match/internal/authority/completion_payload_purge.go', 'UPDATE match_battle_completion SET'): '同上',
    ('go/match/internal/authority/ranked.go', 'DELETE FROM match_ranked_battle WHERE player_id=?'):
        '先锁本人的评分行;会撞上的只有删角清理,输的一方重做',
    ('go/match/internal/authority/ranked.go', 'FROM match_ranked_unsettled WHERE battle_id>?'):
        '先锁最新赛季行,同一时刻只有一笔合并;评分入账一笔只碰自己那一局',
    ('go/match/internal/authority/ranked.go', 'FROM match_ranked_featured_build WHERE (season_id,build_key_high,build_key_low) IN('):
        '同上;换季收尾释放战报时,那一季的局都已并完',
    ('go/match/internal/authority/ranked.go', 'DELETE FROM match_ranked_unsettled WHERE battle_id IN('): _HELD,
    ('go/match/internal/authority/ranked.go', 'INSERT INTO match_ranked_featured_build'):
        _HELD + ';第一次出现的只有合并会插,同一时刻只有一笔合并',
    ('go/match/internal/authority/ranked.go', 'INSERT INTO match_ranked_rivalry'):
        '先锁参战者的角色护栏行;改这些行的只有战果入账和删角清理,都要先锁其中一人的护栏行',
    ('go/match/internal/authority/ranked_rollover.go', 'INSERT INTO match_ranked_admission_gate'): '先锁赛季行;成局一笔只锁自己那一条闸',
    ('go/match/internal/authority/ranked_rollover.go', 'INSERT INTO match_ranked_player_season(season_id,player_id,standing_key)'): _HELD,
    ('go/match/internal/authority/ranked_rollover.go', 'INSERT INTO match_ranked_player_season(season_id,player_id,final_rank'): _HELD,
    ('go/match/internal/authority/ranked_rollover.go', 'UPDATE match_ranked_featured_build SET featured_battle_id=0'): _HELD,
    ('go/match/internal/authority/ranked_rollover.go', 'FROM match_ranked_player_season WHERE season_id=? AND player_id>?'):
        '先锁赛季行;走到这一步时那一季的局都已入账,没有别的事务再锁其中两行',
    ('go/match/internal/authority/ranked_rollover.go', 'FROM match_ranked_player_season WHERE season_id=? AND standing_key>=?'): '同上',
    ('go/match/internal/authority/ranked_rollover.go', 'FROM match_ranked_featured_build WHERE season_id=? AND build_key_high>=?'):
        '先锁赛季行;走到这一步时那一季的局都已并完,没有人再写这些行',
    ('go/match/internal/authority/request_receipt_purge.go', 'SELECT actor_id,request_high,request_low FROM team_launch'):
        '都是已关单的整队,前台不再动;两个副本只在分工换手那一刻撞得上,输的一方下一轮重做',
    ('go/match/internal/authority/request_receipt_purge.go', 'DELETE FROM {spec} {table}'):
        '都是过期的终态收据,玩家的请求一笔只碰自己那一条;和删角清理撞上时,输的一方重做',
    ('go/match/internal/authority/request_receipt_purge.go', 'DELETE FROM match_direct_intent WHERE'):
        '所属的整队行在同一笔事务里前面已经锁住,都已关单',
    ('go/match/internal/authority/request_receipt_purge.go', 'DELETE FROM team_launch_role WHERE'): '同上',
    ('go/match/internal/authority/request_receipt_purge.go', 'DELETE FROM team_launch WHERE'): _HELD,
    ('go/match/internal/authority/spectator.go', 'DELETE FROM match_spectator_intent WHERE (player_id,request_high,request_low)'):
        '都已关闭、也不是他最新的一次;观战的事务只碰最新那一条,和删角清理撞上时,输的一方重做',
    ('go/match/internal/authority/tournament.go', 'qualifier_played>=? ORDER BY standings_key ASC, squad_id ASC LIMIT 16'):
        '先锁赛季行和全部配对闸,海选还有对局就绪或在打就不做',
    ('go/match/internal/authority/tournament_purge.go', 'UPDATE match_tournament_member SET role=CASE'):
        '先锁赛季行和这支队的行;要改同一支队两名成员的事务都先锁这支队',
    ('go/match/internal/authority/tournament_scale.go', 'INSERT INTO match_tournament_gate'):
        '先锁赛季行,一季每种只做一次;别的事务一笔只锁自己那一条闸',
    ('go/match/internal/authority/tournament_scale.go', 'UPDATE match_tournament_squad SET state=?,registered_ms=?'): _HELD,
    ('go/match/internal/authority/tournament_scale.go', 'UPDATE match_tournament_squad SET state=?,updated_ms=?'): _HELD,
    ('go/match/internal/authority/tournament_scale.go', 'UPDATE match_tournament_squad SET state=?,seed_rank='): _HELD,
    ('go/match/internal/authority/tournament_scale.go', 'UPDATE match_tournament_invite SET state=4 WHERE squad_id IN('):
        '应邀入队的事务会把他手里的几张一起改;撞上时输的一方整笔重做',
    ('go/match/internal/authority/tournament_scale.go', 'UPDATE match_tournament_prediction SET result_state=?'): _HELD,
    ('go/match/internal/authority/tournament_scale.go', 'INSERT INTO match_tournament_predictor'): _HELD,
    ('go/match/internal/authority/tournament_scale.go', 'SELECT player_id,squad_id FROM match_tournament_cheer'):
        '先锁赛季行;结算开工以后不再收助威,会撞上的只有删角收尾,它一笔只锁那个人自己的一行',
    ('go/match/internal/authority/tournament_scale.go', 'UPDATE match_tournament_cheer SET rewarded=1'): _HELD,
    ('go/match/internal/authority/tournament_scale.go', 'SELECT player_id,hit_count FROM match_tournament_predictor'):
        '先锁赛季行;走到这一步时各场竞猜都已结算完,会撞上的只有删角收尾,它一笔只锁那个人自己的一行',
    ('go/match/internal/authority/tournament_scale.go', 'SELECT squad_id,member_count FROM match_tournament_squad'):
        '先锁赛季行;报名截止以后没有别的事务改草稿队,海选配对只锁已报名的队',
    ('go/match/internal/authority/tournament_scale.go', 'SELECT squad_id,qualifier_played FROM match_tournament_squad'):
        '先锁赛季行;进了淘汰赛就没人再来海选配对,热身配对不锁战队行',
    ('go/match/internal/authority/tournament_scale.go', 'SELECT player_id,predicted_squad_id FROM match_tournament_prediction'):
        '竞猜者自己的事务只锁他在这一场的一行;' + _RERUN,
    ('go/match/internal/authority/tournament_scale.go', 'SELECT player_id,hit_count,total_points,last_hit_ms FROM match_tournament_predictor'):
        '竞猜者自己的事务只锁他自己的一行;' + _RERUN,
    ('go/match/internal/authority/tournament_scale.go', 'UPDATE match_tournament_match'):
        '先锁赛季行;进了淘汰赛就没人再来配对(那一步锁过全部配对闸),别的事务至多锁其中一场',
    ('go/player_inbox/internal/inbox/role_fence_purge.go', 'UPDATE {itemTable} SET payload'):
        '他的条目都已终结、本人是墓碑,别的写入先锁他的护栏副本、看到墓碑就拒绝;只会和下一条撞上,输的一方下一轮重做',
    ('go/player_inbox/internal/inbox/store_maintenance.go', 'UPDATE {itemTable} SET payload'):
        '只改终态行;会撞上的只有删角收尾,两边写的都是清空载荷,输的一方下一轮重做(role_fence_purge.go 的 RolePurge)',
    ('go/rank/internal/data/scores.go', 'FROM rank_score WHERE board_id=? AND generation=? AND entity_id IN ('):
        '同榜不同片的两批会锁到同一批实体;' + _RERUN + '(repo.go 的 tx)',
    ('go/rank/internal/data/scores.go', 'INSERT INTO rank_score'): _HELD,
    ('go/shared/dbguard/sweep.go', 'DELETE FROM'): '线上没有调用方',
    ('go/trade/internal/commerce/listing_limit.go', 'SELECT commerce_id FROM trade_commerce WHERE seller_player_id=?'): _ACTOR,
    ('go/trade/internal/commerce/role_authority.go', 'SELECT commerce_id,kind,status,buyer_player_id,workflow_proto FROM trade_commerce'):
        '先锁这名角色的护栏行,动他合同的事务都要先锁同一行',
    ('go/trade/internal/commerce/wanted_skill_book.go', 'SELECT commerce_id FROM trade_commerce WHERE buyer_player_id=?'): _ACTOR,
    ('go/trade/internal/commerce/seller_credit_sql.go', 'UPDATE trade_seller_review'):
        '评价写入之后只有这一种改法,没有别的语句锁它的行;同一名买家的两次先锁他的角色护栏行排队',
}

# (文件, SQL 片段) -> 为什么不会整段读。
JUDGED_EITHER_COLUMN: dict[tuple[str, str], str] = {
    ('go/data_service/internal/store/transaction_log_store.go', '(from_player = ? OR to_player = ?)'): 'GM 查流水,人工触发,读单独的审计库',
    ('go/trade/internal/commerce/seller_credit_sql.go', 'recent WHERE counted_for_score=1'): '里层按卖家只取最近若干条,外层在这几条里再筛',
}

_EACH_COMMAND = '一批命令一次发出,紧接着逐条看各自的错误'

# (文件, 代码片段) -> 为什么这个错误可以不管。
JUDGED_DROPPED_ERRORS: dict[tuple[str, str], str] = {
    ('go/login/internal/logic/pkg/loginqueue/queue.go', 'q.rdb.HMGet(ctx, metaKey(zoneID, queueID)'):
        '票已经签好,读不到不让这次取走作废:占位保持原来的时限,少记一次等待时长',
    ('go/login/internal/logic/pkg/loginqueue/queue.go', 'pipe.Exec(ctx)'): _EACH_COMMAND,
    ('go/match/internal/logic/gather.go', 'svcCtx.Authority.Unknown(ctx, f)'): '只是提前标成结局未知;没标上,工作租约到期后恢复循环照样接手',
    ('go/match/internal/logic/global_match.go', 'store.RecordBattleAdopted(ctx, f, q.TargetInstanceId'): '没记成就不结案,恢复循环按原局再问一次',
    ('go/match/internal/logic/global_match.go', 'store.Finish(ctx, f, true)'): '没结成的局还在,恢复循环按原局再问一次',
    ('go/match/internal/logic/start_guild_war_battle.go', 'l.svcCtx.Authority.Ticket(l.ctx, pid)'):
        '开战已经失败,这里只为说清是谁还在战斗里;读不到就按内部错误回',
    ('go/match/internal/spectatechat/hub.go', 'h.redis.'): '战斗已经结束,只是提前关掉观战聊天;没写成的键按原来的存活时间过期',
    ('go/payment/internal/core/service.go', 's.store.Intent(ctx, intent.OrderHi, intent.OrderLo)'):
        '款已经记完账;重读不到就回记账前那一份,客户端再查一次就是新的',
    ('go/player_locator/internal/logic/gate_session_index.go', 'rdb.Pipelined('): _EACH_COMMAND,
    ('go/player_locator/internal/logic/hosted_resume.go', 'svcCtx.PlayerRedis.Pipelined('): _EACH_COMMAND,
    ('go/player_locator/internal/logic/leasemonitor.go', 'rdb.Pipelined('): _EACH_COMMAND,
    ('go/player_locator/internal/logic/slot_shard.go', 's.rdb.Pipelined('): _EACH_COMMAND,
    ('go/table_sync/cmd/table-sync/main.go', 's.etcd.Revoke('): '退出时提前撤租约,撤不掉的到期自己失效',
    ('go/trade/internal/commerce/engine.go', 'e.Repo.ByRequest(ctx, r.RequestKey)'):
        '插入已经失败,这里只查是不是同一请求先插成了;读不到就回插入的那个错误',
    ('go/trade/internal/commerce/mall.go', 'm.Engine.Repo.ByRequest(ctx, key)'):
        '只为省一次发号;读不到就往下插,请求号的唯一键挡住重复,撞上了在 engine.go 里再查',
}

_TOKEN = re.compile(r'//[^\n]*|/\*.*?\*/|`[^`]*`|"(?:\\.|[^"\\\n])*"|\'(?:\\.|[^\'\\\n])*\'|[A-Za-z_]\w*|\S', re.DOTALL)
_AGGREGATE = re.compile(r'\b(?:COUNT|SUM|MIN|MAX)\s*\(|\bSELECT\s+DISTINCT\b', re.IGNORECASE)
_READ = re.compile(r'\W*(?:(?:SELECT|WITH)\b.*\bFROM\b|FROM\b)', re.IGNORECASE)
_BOUNDED = re.compile(r'\bLIMIT\b|\bINFORMATION_SCHEMA\b|\bid\s*=\s*1\b', re.IGNORECASE)
# 按一个(或传进来的一批)实体取行。下面这些名字像 ID,一个值名下却是全服或整季的行,不算。
_ENTITY_KEY = re.compile(r'(?<![\w.])(?:\w+\.)?(\w*_id|id|\w+_key|account|name|digest)\s*(?:=\s*\?|IN\s*\(\s*(?:\?|\{))', re.IGNORECASE)
_SHARED_KEY = re.compile(r'^(?:\w*season_id|zone_id|market_id|shard_id|activity_id|dungeon_id|\w*config_id|day_key|week_key|period_key)$')
_TABLE = re.compile(r'\b(?:FROM|JOIN)\s+(\{?\w+\}?)', re.IGNORECASE)
_INSERT = re.compile(r'\bINSERT\s+(?:IGNORE\s+)?INTO\s+(\{?\w+\}?)', re.IGNORECASE)
_MAY_LOCK_MANY = re.compile(r'\bLIMIT\b|\bFOR\s+UPDATE\b|\bIN\s*\(|\bON\s+DUPLICATE\b', re.IGNORECASE)
_OR = re.compile(r'\bOR\b', re.IGNORECASE)
_BATCH_LOCK = re.compile(r'\W*(?:(?:UPDATE|DELETE)\b.*(?:\bLIMIT\b|(?:\bid|_id|\))\s*IN\s*\(\s*[?{])'
                         r'|INSERT\b.*\bVALUES\s*\{.*\bON\s+DUPLICATE\s+KEY\b'
                         r'|SELECT\b(?!.*\bLIMIT\s+1\b).*(?:\bLIMIT\b|\bIN\s*\(\s*[?{]).*\bFOR\s+UPDATE\b)', re.IGNORECASE)
_KEY_CONDITION = re.compile(r'[()]|\b(?:OR|WHERE|ON|HAVING|ORDER|GROUP|LIMIT|UNION)\b|(\w+)\s*(?:=\s*\?|IN\s*(?=\(\s*(?:\?|\{)))', re.IGNORECASE)
_LOCK_ROW_CALL = re.compile(r'\blockRowTx\(\s*ctx,\s*tx,\s*$')
# 一行赋值:最后一个返回值写成 _ 或 err,右边是存储或客户端的方法,第一个参数是 ctx。
_STORE_CALL = re.compile(r'^(\t*)(?:\} else )?(?:if )?(?:[\w.]+, )*(_|\w*[eE]rr|e) :?= (?:\w+\.)*\w*(?:[Rr]epo|[Ss]tore|[Aa]uthority|DB|db|[Tt]x|[Cc]onn'
                         r'|[Rr]edis|[Pp]ipe|[Ee]tcd|[Cc]lient)\.\w+\(\s*(?:\w+\.)?\w*[cC]tx\b[^\n]*', re.MULTILINE)


def statements(source: str):
    """源码里每条 SQL:(所在的顶层函数, 起始位置, 文本)。用 + 接起来的字面量算一条,夹在中间的标识符写成 {名字};函数外的常量,函数名为空。"""
    tokens = [(m.group(0), m.start()) for m in _TOKEN.finditer(source) if not m.group(0).startswith(('//', '/*'))]
    function, i = '', 0
    while i < len(tokens):
        text, start = tokens[i]
        if source[start - 1:start] in ('', '\n') and text in ('func', 'const', 'var', 'type'):
            function = ''
            if text == 'func':
                j = i + 1
                if tokens[j][0] == '(':
                    while tokens[j][0] != ')':
                        j += 1
                    j += 1
                function = tokens[j][0]
        if text[0] not in '`"':
            i += 1
            continue
        parts, j, depth = [text[1:-1]], i + 1, 0
        while j < len(tokens):
            token, previous = tokens[j][0], tokens[j - 1][0]
            if token in ('(', '[', '{'):
                if depth == 0 and (token == '{' or previous[0] in '`"'):
                    break  # if x == "" { 的代码块,不是接着拼的字符串
                depth += 1
            elif token in (')', ']', '}'):
                if depth == 0:
                    break
                depth -= 1
            elif depth == 0 and token not in ('+', '.') and previous not in ('+', '.'):
                break
            if token[0] in '`"':
                parts.append(token[1:-1])
            elif re.match(r'[A-Za-z_]', token):
                parts.append('{' + token + '}')
            j += 1
        yield function, start, re.sub(r'\s+', ' ', ' '.join(parts).replace('`', ''))
        i = max(j, i + 1)


def unbounded(sql: str) -> bool:
    """这条是不是读的行数没有上界的聚合读。"""
    if not _AGGREGATE.search(sql) or not _READ.match(sql) or _BOUNDED.search(sql):
        return False
    return all(_SHARED_KEY.match(key.lower()) for key in _ENTITY_KEY.findall(sql))


def either_column(sql: str) -> bool:
    """这条是不是「按 A 列或按 B 列」取行:同一层里用 OR 连起来的几支都按参数等值取行,却没有一列是每支都有的。"""
    levels: list[list[set[str]]] = [[set()]]  # 每层括号一项;一项里每支 OR 一个集合,放这一支按参数等值的列
    found = False

    def close_level() -> set[str]:
        nonlocal found
        branches = levels.pop()
        common = set.intersection(*branches)
        found = found or (len(branches) > 1 and all(branches) and not common)
        return common  # 每支都有的列,对外层来说一定等值

    for match in _KEY_CONDITION.finditer(sql):
        token = match.group(0).upper()
        if match.group(1):
            levels[-1][-1].add(match.group(1).lower())
        elif token == '(':
            levels.append([set()])
        elif token == ')':
            if len(levels) > 1:
                common = close_level()
                levels[-1][-1] |= common
        elif token == 'OR':
            levels[-1].append(set())
        else:  # 换子句了,前面的条件到此为止
            close_level()
            levels.append([set()])
    while levels:
        close_level()
    return found


def read_then_insert(source: str):
    """同一个函数里先读、后插同一张表的 (函数, 表, 读的位置)。先插再读的不算:行已经在了;lockRowTx 的两条语句就是先插再锁,也不算。"""
    read: dict[tuple[str, str], int] = {}
    inserted: set[tuple[str, str]] = set()
    for function, start, sql in statements(source):
        if not function:
            continue
        if _READ.match(sql) and not _LOCK_ROW_CALL.search(source[max(0, start - 60):start]):
            for table in _TABLE.findall(sql):
                read.setdefault((function, table), start)
        for table in _INSERT.findall(sql):
            key = (function, table)
            if key in read and key not in inserted:
                yield function, table, read[key]
            inserted.add(key)


def dropped_errors(source: str):
    """把存储或客户端回的错误扔掉的地方:(位置, 那一行)。写成 _ 的都算;if x, err := ...; err == nil { 只在后面没有 else 时算。"""
    for match in _STORE_CALL.finditer(source):
        indent, name, line = match.group(1), match.group(2), match.group(0)
        if name != '_':
            if not re.search(rf':= .*; {name} == nil\b.*\{{$', line):
                continue
            closing = re.compile(rf'^{indent}\}}.*', re.MULTILINE).search(source, match.end())
            if closing and 'else' in closing.group(0):
                continue
        yield match.start(), line.strip()


def check(root: Path, aggregates: dict[tuple[str, str], str], inserts: dict[tuple[str, str, str], str], batches: dict[tuple[str, str], str],
          either_columns: dict[tuple[str, str], str], dropped: dict[tuple[str, str], str]) -> list[str]:
    """返回全部问题(英文,一条一行);空表 = 干净。"""
    problems: list[str] = []
    seen: set[tuple[str, ...]] = set()
    for path in sorted((root / 'go').rglob('*.go')):
        relative = path.relative_to(root)
        # storetest、sqltest 这类目录是测试用的库
        if {'vendor', 'generated'} & set(relative.parts) or any(part.endswith('test') for part in relative.parts[:-1]) \
                or path.name.endswith(('_test.go', '.pb.go')):
            continue
        source, name = path.read_text(encoding='utf-8'), relative.as_posix()
        found = [(start, line, dropped, 'the error is thrown away, so a failed call looks the same as "nothing there"')
                 for start, line in dropped_errors(source)]
        for marker, violates, registered, complaint in (
                (_AGGREGATE, unbounded, aggregates, 'aggregate read without an upper bound'),
                (_MAY_LOCK_MANY, _BATCH_LOCK.match, batches, 'one statement locks many rows in an order nobody chose'),
                (_OR, either_column, either_columns, 'rows looked up by either of two columns; one index serves only one side of the OR')):
            if marker.search(source):
                found += [(start, sql, registered, complaint) for _, start, sql in statements(source) if violates(sql)]
        for start, text, registered, complaint in found:
            judged = [key for key in registered if key[0] == name and key[1] in text]
            seen.update(judged)
            if not judged:
                line = source.count('\n', 0, start) + 1
                problems.append(f'{name}:{line}: {complaint}: {text.strip()[:200]}')
        if 'INSERT' in source:
            for function, table, start in read_then_insert(source):
                key = (name, function, table)
                seen.add(key)
                if key not in inserts:
                    line = source.count('\n', 0, start) + 1
                    problems.append(f'{name}:{line}: {function} reads {table} and then inserts into it; two transactions can both find '
                                    'no row, and FOR UPDATE does not lock a missing row under READ COMMITTED')
    for key in [*aggregates, *inserts, *batches, *either_columns, *dropped]:
        if key not in seen:
            problems.append(f'stale registration, nothing matches it any more: {key}')
    return problems


def main() -> int:
    parser = argparse.ArgumentParser(description='Check Go code for unbounded aggregate reads, check-then-insert without a queue, '
                                                 'statements that lock many rows, lookups by either of two columns, and store errors thrown away.')
    parser.add_argument('--root', type=Path, default=Path(__file__).resolve().parents[2], help='repository root')
    root = parser.parse_args().root
    if not (root / 'go').is_dir():
        print(f'no go/ directory under {root}', file=sys.stderr)
        return 2
    problems = check(root, JUDGED_AGGREGATES, JUDGED_INSERTS, JUDGED_BATCH_LOCKS, JUDGED_EITHER_COLUMN, JUDGED_DROPPED_ERRORS)
    for problem in problems:
        print(problem)
    if problems:
        print(f'{len(problems)} problem(s). How to fix: see the header of this script and {DESIGN} section 8.7.')
        return 1
    print(f'OK: {len(JUDGED_AGGREGATES)} judged aggregate reads, {len(JUDGED_INSERTS)} judged check-then-insert functions, '
          f'{len(JUDGED_BATCH_LOCKS)} judged many-row locks, {len(JUDGED_EITHER_COLUMN)} judged either-column lookups, '
          f'{len(JUDGED_DROPPED_ERRORS)} judged dropped errors.')
    return 0


if __name__ == '__main__':
    sys.exit(main())
