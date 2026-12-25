package authority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"match/internal/config"
	pb "proto/match"
	teampb "proto/team"
	"schemamigrate"
	"shared/authoritysql"
	"shared/dbplacement"
	"shared/rolefence"

	"github.com/go-sql-driver/mysql"
	"google.golang.org/protobuf/proto"
)

// Tables 是匹配、组队权威的唯一迁移清单；DDL 继续由正式 proto 描述生成。
func Tables() []proto.Message {
	return []proto.Message{
		&pb.MatchSpectatorRecord{}, &pb.MatchSpectatorIntentRecord{}, &pb.MatchSpectatorHeadRecord{},
		&pb.MatchNetworkProfileRecord{}, &pb.MatchAuthorityTicketRecord{},
		&pb.MatchChallengeInvitationRecord{}, &pb.MatchGlobalPolicyRecord{}, &pb.MatchJoinIntentRecord{},
		&pb.MatchDirectIntentRecord{}, &pb.MatchFormationRecord{}, &pb.MatchRatingRecord{},
		&pb.MatchRatingAppliedRecord{}, &pb.MatchRankSourceRecord{}, &pb.MatchRankOutboxRecord{},
		&pb.MatchRankRemovalRecord{}, // 删角后待摘榜(role_fence_purge.go 写,rank_publisher.go 投)
		&pb.MatchBattleCompletionRecord{}, &pb.MatchBattleSettlementSourceRecord{}, &pb.MatchRoleOccupancyRecord{},
		&pb.MatchManualResolutionRecord{},                                  // 人工处置审计(2026-11-05,manual_abort.go)
		&pb.MatchBattleReportRecord{}, &pb.MatchPlayerBattleReportRecord{}, // 战报回放(battle_report.go)
		&pb.MatchTrialChallengeCardRecord{},                                   // 试炼志 V3 好友约战帖(trial_challenge_card.go)
		&pb.MatchTrialUnderdogSolutionRecord{},                                // 以弱胜强 V1 试炼最低修为解法录(trial_underdog_solution.go)
		&pb.MatchRankedUnderdogBattleRecord{},                                 // 以弱胜强 V1 论剑以弱胜强神局榜(ranked_underdog.go)
		&pb.MatchSharedBattleReportRecord{},                                   // 小游戏分享直达 V1 通用战报分享帖(shared_battle_report.go)
		&pb.MatchTacticalPuzzleRecord{}, &pb.MatchTacticalPuzzleClearRecord{}, // 万象残局坊 V1(tactical_puzzle.go)
		&pb.MatchBattleScriptRecord{}, &pb.MatchBattleScriptReviewRecord{}, &pb.MatchBattleScriptLoadoutRecord{}, // 战斗剧本(battle_script.go)
		&pb.MatchRankedSeasonRecord{}, &pb.MatchRankedPlayerPrefsRecord{}, &pb.MatchRankedPlayerSeasonRecord{}, &pb.MatchRankedRewardRecord{}, &pb.MatchRankedBattleRecord{}, &pb.MatchRankedRivalryRecord{}, &pb.MatchRankedFeaturedBuildRecord{}, // 论剑排位(ranked.go)
		&pb.MatchRankedUnsettledRecord{}, &pb.MatchRankedAdmissionGateRecord{}, // 本季没了结的局与成局闸(ranked_rollover.go)
		&pb.MatchTournamentSeasonRecord{}, &pb.MatchTournamentSquadRecord{}, &pb.MatchTournamentMemberRecord{}, &pb.MatchTournamentInviteRecord{}, &pb.MatchTournamentMatchRecord{}, &pb.MatchTournamentMatchGameRecord{}, &pb.MatchTournamentCheerRecord{}, &pb.MatchTournamentRewardRecord{}, &pb.MatchTournamentPredictionRecord{}, // 全服赛季战队锦标赛(tournament.go)
		&pb.MatchTournamentTallyRecord{}, &pb.MatchTournamentGateRecord{}, &pb.MatchTournamentPredictorRecord{}, // 锦标赛分片计数、闸、神机问道榜(tournament_scale.go)
		// 江湖恩怨与天墉生死状一期(jianghu_duel.go / jianghu_grudge.go)。退费标记表 match_jianghu_refund 2026-11-26 删掉:
		// 普通战书银两只由 scene 退(数据覆写审计 r2 第 4 轮),match 不再发退费邮件;旧库里若还在是孤表,迁移器不删也不再核对。
		&pb.MatchJianghuDuelInvitationRecord{}, &pb.MatchJianghuDuelCooldownRecord{}, &pb.MatchGrudgeRelationRecord{}, &pb.MatchGrudgeLogRecord{},
		&pb.MatchGrudgeAppliedRecord{}, // 恩怨录入账闸门:一局一行、不裁剪(jianghu_grudge.go;数据覆写审计 r2 第 4 轮 r2-jh#3)
		&teampb.TeamAuthorityRecord{}, &teampb.TeamMembershipRecord{}, &teampb.TeamInviteIndexRecord{},
		&teampb.TeamActionReceiptRecord{}, &teampb.TeamLaunchRecord{},
		&teampb.TeamApplicationIndexRecord{}, &teampb.TeamLaunchRoleRecord{},
	}
}

// CheckCandidateIndexes 核对撮合与维护扫描依赖的普通索引。既有表缺索引时迁移器只给计划 / 警告，
// 扫描不能带着全表排序接流，所以启动与迁移后都核一遍。
// 机房投影表 match_ticket_region / team_launch_region 已随按池撮合退役（2026-11-05）；旧库里若还在是孤表，不再核对。
// match_spectator_intent 的索引给已关闭意图的 7 天保留期清理用(PurgeClosedSpectatorIntents 按 (created_ms, 主键) 翻页):
// 缺了它每轮清理都是全表扫描加排序,3 秒预算内跑不完,清理永远不前进(观战第二轮评审 R2-GO 一般-4)。
// match_battle_script_review 的索引同理,给审核流水的保留期清理用(PurgeExpiredBattleScriptReviews 按 (reviewed_ms, 主键) 翻页)。
// 请求收据的保留期清理(PurgeExpiredRequestReceipts,request_receipt_purge.go)同理,四张表各一条:team_action_receipt 与 match_join_intent 的
// (created_ms, 主键)、match_direct_intent 的 (kind, created_ms, 主键其余列)、team_launch 的 (state, enqueued_ms, 主键)。
func (s *Store) CheckCandidateIndexes(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT table_name,index_name,column_name FROM information_schema.statistics
		WHERE table_schema=DATABASE() AND table_name IN ('match_authority_ticket','match_battle_settlement_source','match_challenge_invitation','match_direct_intent','match_formation','match_join_intent','match_ranked_battle','match_ranked_featured_build','match_ranked_player_season','match_ranked_rivalry','team_authority','team_invite_index','team_application_index','team_action_receipt','team_launch','team_launch_role','match_spectator','match_spectator_intent','match_battle_script_review','match_grudge_relation','match_tournament_match')
		ORDER BY table_name,index_name,seq_in_index`)
	if err != nil {
		return err
	}
	indexes := map[string][]string{}
	for rows.Next() {
		var table, index, column string
		if err = rows.Scan(&table, &index, &column); err != nil {
			rows.Close()
			return err
		}
		key := table + "/" + index
		indexes[key] = append(indexes[key], column)
	}
	readErr := rows.Err()
	closeErr := rows.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	for table, required := range map[string][]string{
		// 带 pool_region 的是按首选机房读页的(机房段、子池段,docs/design/global-match-hierarchical-pools.md §5.2.1);team_launch 同理。
		// 票表的 formation_id 与 (state,mode,team_id,…) 两条没有读者,2026-11-12 已从 proto 删掉(§6),这里不再要求。
		"match_authority_ticket":      {"state,enqueued_ms,player_id", "state,mode,config_id,team_size,team_id,enqueued_ms,player_id", "state,mode,config_id,team_size,team_id,pool_region,enqueued_ms,player_id"},
		"match_challenge_invitation":  {"target_player_id,state,expires_ms,challenge_id", "challenger_player_id,state,expires_ms,challenge_id"},
		"match_direct_intent":         {"exit_prepared,cancelled,battle_id,kind,owner_id,request_high,request_low", "kind,created_ms,owner_id,request_high,request_low"},
		"match_formation":             {"state,retry_at_ms"},
		"match_join_intent":           {"state,player_id,request_high,request_low", "created_ms,player_id,request_high,request_low"},
		"match_ranked_battle":         {"player_id,settled_at_ms,battle_id"},
		"match_ranked_featured_build": {"season_id,high_tier_wins,wins,featured_rating_centi", "featured_battle_id", "featured_player_id"},
		"match_ranked_player_season":  {"season_id,standing_key,player_id"},               // 换季按名次分批发荣誉(ranked_rollover.go);缺了每一批都要把整季排一遍序
		"match_ranked_rivalry":        {"season_id,player_id,decided_battles,updated_ms"}, // 大厅宿敌榜(loadTopRivals)
		"match_spectator":             {"state,player_id", "updated_ms,player_id"},
		"match_spectator_intent":      {"state,created_ms,player_id,request_high,request_low"},
		"match_battle_script_review":  {"reviewed_ms,script_id,revision"},
		"match_grudge_relation":       {"peer_player_id"}, // 删角收尾找别人恩怨录里指向他的镜像行(purgeJianghuGrudgesTx);缺了就在清理事务里全表扫描
		"match_tournament_match":      {"mvp_player_id"},  // 删角收尾找他拿过 MVP 的对局(purgeTournamentTx);缺了就在清理事务里全表扫描
		"team_action_receipt":         {"created_ms,actor_id,request_high,request_low"},
		"team_authority":              {"state,idle_expires_ms,team_id"},
		"team_invite_index":           {"invitee_id,expires_ms,team_id"},
		"team_application_index":      {"applicant_id,expires_ms,team_id"},
		"team_launch":                 {"state,enqueued_ms,actor_id,request_high,request_low", "team_id,state,enqueued_ms,actor_id,request_high,request_low", "state,mode,config_id,target_size,enqueued_ms,actor_id,request_high,request_low", "state,mode,config_id,target_size,pool_region,enqueued_ms,actor_id,request_high,request_low"},
		"team_launch_role":            {"player_id,state,actor_id,request_high,request_low"},

		// 过户的挂起判定按玩家找在途的个人结算(RoleFencePending,2026-12-07);缺了就在冻结事务里全表扫描。
		"match_battle_settlement_source": {"player_id,dispatch_state,battle_id"},
	} {
		for _, columns := range required {
			found := false
			for key, actual := range indexes {
				if strings.HasPrefix(key, table+"/") && strings.Join(actual, ",") == columns {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("%s is missing candidate index (%s), run the migration plan before accepting traffic", table, columns)
			}
		}
	}
	return nil
}

type schemaRunner func(context.Context, *sql.DB, schemamigrate.Options) (schemamigrate.Report, error)

// schemaOptions 是本库的表清单与分区声明。迁移和启动核对必须用同一份,否则迁移建出来的库自己的核对不认。
func schemaOptions(database string) schemamigrate.Options {
	return schemamigrate.Options{Database: database, Tables: Tables(), HashPartitions: hashPartitions()}
}

// requireCurrentSchema 只读核对已迁移 schema，缺表、漂移或人工项都不能由常驻账号补建。
func requireCurrentSchema(ctx context.Context, db *sql.DB, database string, plan schemaRunner) error {
	report, err := plan(ctx, db, schemaOptions(database))
	if err != nil {
		return fmt.Errorf("verify global match authority schema: %w", err)
	}
	if !report.Clean() {
		return errors.New("global match authority schema not ready, run match -f <config> -migrate with the migration account; manual items must be reviewed first, refusing traffic")
	}
	// Report.Clean() 只看 Statements 与 Manual,缺索引落在 Warnings 里,所以单独判。
	return missingIndexError(report)
}

// missingIndexError 把缺 proto 声明的普通索引从告警升级成阻断;没有缺索引时返回 nil。
//
// schemamigrate 对已存在的表不补建普通索引,只记一条 Warning,不进 Clean() 也不进 ExitCode。
// CheckCandidateIndexes 的手写清单只覆盖撮合与保留期清理那几条;其余表上声明的索引(结算重试、占用、赛事、残局坊等)
// 原先没人核,缺了只是整表扫描、零报错。全仓口径(friend / guild / mail / rank / trade / payment / player_inbox 相同;
// match 2026-12-18 补齐):缺索引即拒启,-migrate 以 4 退出。判断按报告项的结构化类别,不匹配告警文案。
// 补救不指向 -migrate:它同样不补建索引。
func missingIndexError(report schemamigrate.Report) error {
	missing := schemamigrate.Messages(report.MissingIndexes())
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("global match authority schema is missing %d plain indexes declared in proto"+
		" (schemamigrate does not create them on existing tables; using the table and index names listed here, run "+
		"`ALTER TABLE <table> ADD INDEX <index> (<columns...>);` by hand, or drop and recreate the database during development): %s",
		len(missing), strings.Join(missing, "; "))
}

// Migrate 只执行显式 schema 迁移，不读取探测密钥或装配节点、消费者、匹配循环。
// 返回报告及错误原样交给 schemamigrate.ExitCode；改列只接受本次 CLI 的显式授权。
func Migrate(ctx context.Context, c config.GlobalMatchConf, allowModify bool) (schemamigrate.Report, error) {
	permission, err := authoritysql.LoadSchemaPermission(os.Getenv)
	if err != nil {
		return schemamigrate.Report{}, err
	}
	// 搬库期间(state=MOVING)拒绝 DDL;库搬走之后连当前集群。
	options, err := dbplacement.ForMigration(ctx, c.DbPlacement, c.Database)
	if err != nil {
		return schemamigrate.Report{}, err
	}
	db, err := openAuthorityDatabaseWithPermission(ctx, c, permission, options...)
	if err != nil {
		return schemamigrate.Report{}, err
	}
	defer db.Close()
	migration := schemaOptions(c.Database)
	migration.AllowModifyColumn = allowModify
	report, err := schemamigrate.UpThen(ctx, db, migration, func() error {
		// 闸门跟着逻辑库走:匹配库自带一份。角色护栏副本同样每个参与者的库一张。
		if err := authoritysql.EnsureCatalogSchema(ctx, db, c.Database); err != nil {
			return err
		}
		if err := rolefence.EnsureSchema(ctx, db); err != nil {
			return err
		}
		return placeHotTables(ctx, db, c.Database)
	})
	// 普通索引的历史漂移不由迁移器擅自改写；Job也不能将其误报为已可接流。
	if err == nil && len(report.Manual) == 0 {
		// 与常驻启动同一个判据:不升级的话迁移 Job 绿着结束,随后起来的 Pod 又被 requireCurrentSchema 拦下。
		if indexErr := missingIndexError(report); indexErr != nil {
			report.Manual = append(report.Manual, indexErr.Error())
		}
		if indexErr := (&Store{DB: db}).CheckCandidateIndexes(ctx); indexErr != nil {
			report.Manual = append(report.Manual, fmt.Sprintf("candidate indexes still need manual review after migration: %v", indexErr))
		}
	}
	return report, err
}

// openAuthorityDatabase 共用原强读池，迁移与常驻形态只在 schema 写权限上分离。
func openAuthorityDatabase(ctx context.Context, c config.GlobalMatchConf) (*sql.DB, error) {
	writer, err := authoritysql.LoadWriterConfig(os.Getenv)
	if err != nil {
		return nil, err
	}
	return openAuthorityDatabaseWithPermission(ctx, c, authoritysql.Writer(writer))
}

func openAuthorityDatabaseWithPermission(ctx context.Context, c config.GlobalMatchConf, permission authoritysql.Permission, options ...authoritysql.OpenOption) (*sql.DB, error) {
	if c.Host == "" || c.User == "" || c.Database != "mmorpg_match" {
		return nil, errors.New("global match database config invalid")
	}
	backend, err := authoritysql.ParseBackend(c.Backend)
	if err != nil {
		return nil, err
	}
	mc := mysql.NewConfig()
	mc.User, mc.Passwd = c.User, os.Getenv(c.PasswordEnv)
	mc.Net, mc.Addr, mc.DBName = "tcp", c.Host, c.Database
	mc.ParseTime = true
	// 避免临时 PREPARE/CLOSE 在本机 Docker 转发链路逐次停顿约 40ms，耗尽队列扫描预算。
	// 使用驱动的 utf8mb4 参数转义，仍保持单语句和原有写者闸门。
	mc.InterpolateParams = true
	mc.Timeout, mc.ReadTimeout, mc.WriteTimeout = 3*time.Second, 3*time.Second, 3*time.Second
	mc.Params = map[string]string{"charset": "utf8mb4", "sql_mode": "'STRICT_TRANS_TABLES'", "transaction_isolation": "'READ-COMMITTED'"}
	if backend == authoritysql.BackendTiDB {
		for k, v := range map[string]string{"tidb_txn_mode": "'pessimistic'", "tidb_read_staleness": "0", "tidb_low_resolution_tso": "OFF", "tidb_replica_read": "'leader'", "tidb_read_consistency": "'strict'", "tidb_snapshot": "''"} {
			mc.Params[k] = v
		}
	}
	db, err := authoritysql.Open(ctx, mc.FormatDSN(), c.Database, backend, 16, permission, options...)
	if err != nil {
		return nil, err
	}
	db.SetMaxIdleConns(4)
	return db, nil
}
