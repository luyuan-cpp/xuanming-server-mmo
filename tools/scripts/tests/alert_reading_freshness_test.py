"""告警直接读的 gauge 停更了,有没有人知道(docs/design/alert-reading-freshness.md)。

有些 gauge 由后台循环每隔一阵查一次库算出来,常常只有当选的那个副本在算。循环停了、没有副本当选、或每次查库都失败时,它停在旧值或 0 上,
直接读它的告警从此不响,看上去一切正常。2026-12-25 一次查出收件箱、资产日对账、支付、帮会、聊天、匹配、场景管理都这样漏着,
所以每条告警直接读的 gauge 都要在这里答得出「它停更了谁会知道」。

红了怎么办:新告警读了一个没登记的 gauge。先看它是谁写的:
  - 规则拿 time() 去减它(值本身是时刻),停更之后自己会变老 —— 不用登记,也不会走到这里;
  - 抓取时现算、状态一变就写、或启动时写死的,进程抓得到它就是新的 —— 加进 LIVE;
  - 后台循环定期算的 —— 用 go/shared/gaugefresh 登记期限、算成功记时刻,读数名写进 REFRESHED;
  - 已经有规则专门看着那个循环或那次读取的 —— 规则名写进 WATCHED。

只读文本,不访问集群。
"""

import os
import re
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]

# 抓取时现算、状态一变就写、启动时写死的。
LIVE = re.compile(
    r"(redis|etcd|mysql|kube|node|process|hikaricp|go_sql|mmorpg_sql_pool)_.+"  # 导出器与客户端库
    r"|(cpp_node|battle|gate|scene_ownership|scene_player_inbox)_.+"  # C++ 节点在抓取时从内存现拼
    r"|gateway_zones_(open|accepting_new_players)|gateway_zone_health_snapshot_age_seconds"  # 网关在抓取时现算
    r"|writer_(frozen_seconds|grants_missing)|safego_panic_total|noderegistry_registered"
    r"|data_service_kafka_consumer_up|db_audit_outbox_relay_enabled|table_bundle_needs_restart"
    r"|login_queue_dispatcher_is_leader|player_locator_reconcile_is_leader"
    r"|scene_manager_(leader_candidacy_suspended|node_view_holding)"
    r"|(gauge_refresh|match_retention|data_service_audit_retention)_max_age_seconds|safego_loop_interval_seconds"  # 起循环时写死
)

# 后台循环定期算的,停更由 GaugeReadingStale 报:gauge → go/shared/gaugefresh 的读数名。
REFRESHED = {
    "assetop_pending_rows": "*.asset_op_audit",
    "assetop_pending_class_oldest_age_seconds": "*.asset_op_audit",
    "chat_world_platform_recheck_lag_seconds": "chat.platform_recheck_lag",
    "guild_trial_owed_rows": "guild.trial_owed_rows",
    "guild_trial_result_overdue": "guild.trial_result_overdue",
    "guild_war_credit_owed_rows": "guild.war_credit_owed_rows",
    "guild_asset_emblem_refund_owed_rows": "guild.asset_emblem_refund_owed_rows",
    "match_global_deadline_abort_overdue_formations": "match.global_deadline_abort_overdue",
    "match_global_expired_stranded_formations": "match.global_expired_stranded_formations",
    "match_outcome_outbox_oldest_pending_age_seconds": "match.outcome_outbox_backlog",
    "match_ranked_season_overdue_seconds": "match.ranked_season_overdue",
    "payment_mall_oldest_pending_seconds": "payment.mall_oldest_pending",
    "payment_finalize_oldest_pending_seconds": "payment.finalize_oldest_pending",
    "player_inbox_delivered_unacked_oldest_seconds": "player_inbox.scan_gauges",
    "player_inbox_delivered_unacked_stale": "player_inbox.scan_gauges",
    "player_inbox_max_delivery_count": "player_inbox.scan_gauges",
    "player_inbox_notify_backlog": "player_inbox.scan_gauges",
    "player_inbox_oldest_open_age_seconds": "player_inbox.scan_gauges",
    "scene_manager_agones_counter_drift": "scene_manager.agones_counter_drift",
    "scene_manager_scene_teardown_oldest_pending_seconds": "scene_manager.scene_teardown_oldest_pending",
}

# 后台循环定期算的,停更由专门的规则报:gauge → 规则名。
WATCHED = {
    "assetop_owned_shards": "AssetOpRedeliveryLoopStalled",
    "assetop_pending_oldest_age_seconds": "AssetOpRedeliveryLoopStalled",
    "assetop_wake_subscribed_shards": "AssetOpRedeliveryLoopStalled",
    "content_guard_lexicon_version": "ContentGuardLexiconLoadFailing",
    "data_service_account_deletion_overdue": "DataServiceAccountDirectoryBacklogCountStale",
    "data_service_account_role_ref_held": "DataServiceAccountDirectoryBacklogCountStale",
    "data_service_kafka_consumer_commit_stall_seconds": "DataServiceAuditLagProbeBlind",
    "data_service_kafka_consumer_lag_max_partition_messages": "DataServiceAuditLagProbeBlind",
    "data_service_kafka_consumer_lag_messages": "DataServiceAuditLagProbeBlind",
    "data_service_kafka_consumer_retention_gap_messages": "DataServiceAuditLagProbeBlind",
    "db_audit_outbox_oldest_pending_age_seconds": "AuditOutboxRelayStoreFailing",
    "db_audit_outbox_relay_owned_units": "AuditOutboxRelayLoopStalled",
    "db_audit_outbox_relay_units": "AuditOutboxRelayLoopStalled",
    "db_placement_version": "DbPlacementSyncFailing",
    "gateway_zone_health_unpublished_zones": "GatewayZoneHealthStale",
    "guild_trial_result_consumer_commit_stall_seconds": "GuildTrialResultLagProbeBlind",
    "guild_trial_result_consumer_retention_gap_messages": "GuildTrialResultLagProbeBlind",
    "login_queue_capacity": "LoginQueueDispatcherNotExactlyOne",
    "login_queue_configured_capacity": "LoginQueueDispatcherNotExactlyOne",
    "match_pool_owned": "MatchBackgroundLoopStalled",
    "match_result_consumer_commit_stall_seconds": "MatchResultLagProbeBlind",
    "match_result_consumer_retention_gap_messages": "MatchResultLagProbeBlind",
    "player_inbox_payload_clear_owned_shards": "PlayerInboxLoopStalled",
    "player_locator_gate_index_ready": "PlayerLocatorReconcilerStalled",
    "player_locator_reconcile_dead_gate_members": "PlayerLocatorReconcilerStalled",
    "player_locator_reconcile_legacy_writers": "PlayerLocatorReconcilerStalled",
    "player_locator_reconcile_live_view_holding": "PlayerLocatorReconcilerStalled",
    "player_locator_slot_shard_segments": "PlayerLocatorReconcilerStalled",
    "rank_reward_due_delay_seconds": "RankRewardScanFailing",
    "scene_manager_dead_node_reconcile_pending": "SceneManagerLoadRefreshStalled",
    "scene_manager_node_load_score": "SceneManagerLoadRefreshStalled",
    "scene_manager_node_player_count": "SceneManagerLoadRefreshStalled",
    "scene_manager_nodes_by_role": "SceneManagerLoadRefreshStalled",
    "scene_manager_rebalance_pending": "SceneManagerLoadRefreshStalled",
    "table_bundle_info": "TableSyncStale",
}

PROMQL_WORDS = set(
    "abs absent absent_over_time avg avg_over_time bottomk by ceil changes clamp clamp_max clamp_min count count_over_time count_values "
    "delta deriv floor group group_left group_right histogram_quantile idelta ignoring increase irate label_replace last_over_time ln max "
    "max_over_time min min_over_time offset on or and unless predict_linear present_over_time quantile quantile_over_time rate resets round "
    "scalar sgn sort sort_desc stddev sum sum_over_time time timestamp topk vector without bool inf nan".split()
)


def alert_rules():
    """deploy/k8s 下全部 PrometheusRule 里的告警规则(按日志判的 LogQL 规则不算)。"""
    for path in sorted((ROOT / "deploy/k8s").rglob("*alerts*.yaml")):
        for doc in yaml.safe_load_all(path.read_text(encoding="utf-8")):
            if not doc or doc.get("kind") != "PrometheusRule":
                continue
            for group in doc["spec"]["groups"]:
                for rule in group["rules"]:
                    if "alert" in rule and "|=" not in str(rule["expr"]) and "| json" not in str(rule["expr"]):
                        yield rule


def gauges_read_directly(expr):
    """式子里直接拿值来比的指标。被 rate / increase 等包住的计数、被 time() 减的时刻不算。"""
    expr = re.sub(r"#.*", "", expr)
    skip = set(re.findall(r"\b(?:rate|irate|increase|delta|deriv|changes|resets)\(\s*([a-zA-Z_:][\w:]*)", expr))
    skip |= set(re.findall(r"time\(\)\s*-\s*(?:(?:max|min)\s*(?:by\s*\([^)]*\)\s*)?\(\s*)?([a-zA-Z_:][\w:]*)", expr))
    body = re.sub(r"\{[^}]*\}|\[[^\]]*\]", " ", expr)
    body = re.sub(r"\b(?:by|without|on|ignoring|group_left|group_right)\s*\([^)]*\)", " ", body)
    names = set(re.findall(r"\b[a-zA-Z_:][\w:]*\b", body))
    return {name for name in names - skip - PROMQL_WORDS if not re.fullmatch(r"\d+[smhdw]", name)}


def go_sources():
    """go/ 下的手写代码(不含单测、生成的 go/proto 与 gaugefresh 包自己)。"""
    for folder, subfolders, names in os.walk(ROOT / "go"):
        subfolders[:] = [name for name in subfolders if name not in ("proto", "vendor", "gaugefresh")]
        for name in names:
            if name.endswith(".go") and not name.endswith("_test.go"):
                yield (Path(folder) / name).read_text(encoding="utf-8")


class AlertReadingFreshnessTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.rules = list(alert_rules())
        cls.alert_names = {rule["alert"] for rule in cls.rules}
        cls.read_by = {}
        for rule in cls.rules:
            for gauge in gauges_read_directly(str(rule["expr"])):
                cls.read_by.setdefault(gauge, set()).add(rule["alert"])
        cls.go = [text for text in go_sources() if re.search(r"\.(Expect|Refreshed)\(|gaugefresh\.Reading", text)]
        # 读数名 → 代码里的常量名。资产日对账按服务拼名字,存在 Metrics 的字段里。
        cls.readings = {}
        for text in cls.go:
            for constant, name in re.findall(r"\b(\w+)\s+gaugefresh\.Reading\s*=\s*\"([^\"]+)\"", text):
                cls.readings[name] = constant
            for field, suffix in re.findall(r"\b(\w+):\s*gaugefresh\.Reading\(service \+ \"([^\"]+)\"\)", text):
                cls.readings["*" + suffix] = field

    def test_every_gauge_read_by_an_alert_says_who_notices_when_it_stops_updating(self):
        self.assertGreater(len(self.read_by), 100, "夹具前提:读得到全部告警规则")
        for gauge, alerts in sorted(self.read_by.items()):
            answers = [bool(LIVE.fullmatch(gauge)), gauge in REFRESHED, gauge in WATCHED]
            self.assertEqual(
                sum(answers), 1, f"{gauge}(被 {', '.join(sorted(alerts))} 直接读)要在 LIVE / REFRESHED / WATCHED 里恰好登记一次,怎么选见文件头"
            )
        self.assertEqual(set(), (set(REFRESHED) | set(WATCHED)) - set(self.read_by), "登记了却没有告警在读:规则删了就一起删")

    def test_the_watching_side_exists(self):
        self.assertEqual(set(), set(WATCHED.values()) - self.alert_names, "看着停更的规则不存在")
        self.assertEqual(set(self.readings), set(REFRESHED.values()), "代码里登记的读数与 REFRESHED 对不上")

    def test_every_reading_is_expected_and_refreshed(self):
        # 只登记不记时刻,告警一直响;只记时刻不登记,没有期限可比,规则没有这条序列,永远不响。
        code = "\n".join(self.go)
        for name, constant in sorted(self.readings.items()):
            with self.subTest(reading=name):
                self.assertRegex(code, rf"\b{constant}\.Expect\(", f"{name} 没有登记期限")
                # payment 把读数放进结构体、由字段记时刻。
                through_field = any(
                    re.search(rf"\b{constant}\b[,}}]", text) and ".reading.Refreshed(" in text for text in self.go
                )
                self.assertTrue(re.search(rf"\b{constant}\.Refreshed\(", code) or through_field, f"{name} 没有在算成功之后记时刻")

    def generic_rule(self, alert, source, *metrics):
        text = (ROOT / source).read_text(encoding="utf-8")
        for metric in metrics:
            self.assertIn(f'Name: "{metric}"', text, "指标改名之后告警静默失效")
        return next(rule for rule in self.rules if rule["alert"] == alert)

    def test_generic_loop_rule_derives_its_threshold_from_the_interval(self):
        rule = self.generic_rule(
            "GoBackgroundLoopStalled", "go/shared/safego/safego.go", "safego_loop_last_round_unix", "safego_loop_interval_seconds"
        )
        self.assertEqual(
            "time() - safego_loop_last_round_unix > 3 * safego_loop_interval_seconds + 1800",
            " ".join(rule["expr"].split()),
            "按副本、按循环逐条判:聚合会让照常推进的副本盖住停住的那个",
        )

    def test_generic_rule_compares_the_newest_refresh_with_the_registered_limit(self):
        rule = self.generic_rule(
            "GaugeReadingStale", "go/shared/gaugefresh/gaugefresh.go", "gauge_refresh_last_success_unixtime", "gauge_refresh_max_age_seconds"
        )
        self.assertEqual(
            "time() - max by (namespace, reading) (gauge_refresh_last_success_unixtime) > on (namespace, reading) "
            "max by (namespace, reading) (gauge_refresh_max_age_seconds)",
            " ".join(rule["expr"].split()),
            "取最大值:没当选的副本一直报 0,逐副本判会一直响",
        )
        self.assertEqual("15m", rule["for"], "盖住起来之后的第一次刷新;改短要先核对首轮最迟的循环")

    def test_handbook_lists_every_reading(self):
        handbook = (ROOT / "docs/design/alert-reading-freshness.md").read_text(encoding="utf-8")
        for name in sorted(self.readings):
            self.assertIn(name.lstrip("*."), handbook, "告警描述让人去手册的「读数一览」里查,新读数要补进去")


if __name__ == "__main__":
    unittest.main()
