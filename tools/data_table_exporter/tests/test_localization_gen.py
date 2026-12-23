"""多语言导表器（localization_gen）单元测试。

采用标准库 ``unittest.TestCase`` 编写，兼容 ``python -m unittest`` 与 ``pytest`` 双运行器，
使用真实 ``openpyxl`` 工作簿与仓库自带 ``protoc`` 验证完整校验、代码生成、确定性 ``.pb`` 与永久 ID 台账。
"""

from __future__ import annotations

import json
from pathlib import Path
import sys
import tempfile
import unittest

import openpyxl

_PKG_ROOT = Path(__file__).resolve().parent.parent
if str(_PKG_ROOT) not in sys.path:
    sys.path.insert(0, str(_PKG_ROOT))

from core.config_loader import (  # noqa: E402
    ExporterConfig,
    LocalizationConfig,
    LocalizationLanguageConfig,
)
from core.generators.localization_gen import (  # noqa: E402
    LocalizationError,
    _import_locale_pack_pb2,
    generate_localization,
    parse_csharp_placeholders,
    validate_localization,
)


def _repo_protoc() -> str:
    repo_root = Path(__file__).resolve().parents[3]
    cand = repo_root / "third_party" / "protobuf" / "install_vs2026_dbg" / "bin" / "protoc.exe"
    return str(cand) if cand.exists() else "protoc"


def _write_ui_xlsx(path: Path, rows: list[list], headers: list[str] | None = None) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    wb = openpyxl.Workbook()
    ws = wb.active
    ws.title = "UiText"
    ws.append(headers or ["id", "const_name", "module", "zh_cn", "en", "comment"])
    ws.append(["ID", "常量名", "模块", "中文", "英文", "备注"])
    for row in rows:
        ws.append(row)
    wb.save(path)
    return path


def _write_tip_overlay_xlsx(path: Path, rows: list[list]) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    wb = openpyxl.Workbook()
    ws = wb.active
    ws.title = "TipText"
    ws.append(["tip_name", "en", "comment"])
    ws.append(["Tip枚举名", "英文译文", "备注"])
    for row in rows:
        ws.append(row)
    wb.save(path)
    return path


def _write_minimal_tip_xlsx(path: Path) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    wb = openpyxl.Workbook()
    ws = wb.active
    ws.title = "Tip"
    ws.append(["name", "commen", "fault"])
    ws.append(["string", "string", "bool"])
    ws.append([None, None, None])
    ws.append(["common", "design", "server"])
    for _ in range(13):
        ws.append([None, None, None])
    ws.append(["//common_error base=1000 width=1000", None, None])
    ws.append(["Success", "成功", None])
    ws.append(["InvalidParameter", "参数无效", None])
    ws.append(["RateLimitExceeded", "发送太频繁了", None])
    wb.save(path)
    return path


def _make_cfg(tmp_dir: Path, *, with_tip: bool = False) -> ExporterConfig:
    out = tmp_dir / "generated"
    loc_dir = tmp_dir / "data" / "localization"
    tip_file = _write_minimal_tip_xlsx(tmp_dir / "data" / "tip" / "Tip.xlsx") if with_tip else Path()
    cfg = ExporterConfig(
        data_dir=tmp_dir / "data",
        schema_dir=tmp_dir / "data" / "schema",
        tip_file=tip_file,
        generated_dir=out,
        json_dir=out / "tables",
        binary_dir=out / "tables",
        proto_dir=out / "code" / "proto",
        proto_python_output_dir=out / "code" / "proto" / "python",
        state_dir=tmp_dir / "state",
        protoc_command=_repo_protoc(),
        template_dir=_PKG_ROOT / "templates",
        config_root=tmp_dir,
        tip_axis_bootstrap=True,
        localization=LocalizationConfig(
            enabled=True,
            source_dir=loc_dir,
            tip_overlay_file=loc_dir / "TipText.xlsx",
            data_begin_row=3,
            default_language="zh_cn",
            languages=[
                LocalizationLanguageConfig(code="zh_cn", display_name="简体中文"),
                LocalizationLanguageConfig(code="en", display_name="English"),
            ],
            proto_dir=out / "code" / "localization" / "proto",
            proto_python_output_dir=out / "code" / "localization" / "python",
            csharp_code_dir=out / "code" / "localization" / "csharp",
            csharp_namespace="MmorpgClient.Localization",
            client_binary_dir=out / "client_localization",
        ),
    )
    return cfg


class LocalizationGenTests(unittest.TestCase):
    def test_parse_csharp_placeholders_valid_and_invalid(self) -> None:
        self.assertEqual(parse_csharp_placeholders("纯文本"), set())
        self.assertEqual(parse_csharp_placeholders("玩家{0}对{1}造成{2:N0}点伤害"), {0, 1, 2})
        self.assertEqual(parse_csharp_placeholders("字面量 {{0}} 与占位 {1,-8}"), {1})
        with self.assertRaises(ValueError):
            parse_csharp_placeholders("未闭合 {0")
        with self.assertRaises(ValueError):
            parse_csharp_placeholders("多余右括号 0}")
        with self.assertRaises(ValueError):
            parse_csharp_placeholders("非数字索引 {name}")
        with self.assertRaises(ValueError):
            parse_csharp_placeholders("空占位 {}")

    def test_end_to_end_export_deterministic_packs_manifest_and_tip_overlay(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg(root, with_tip=True)
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [
                    [100001, "COMMON_CONFIRM", "Common", "确定", "Confirm", "确认"],
                    [100002, "COMMON_GREET_FMT", "Common", "你好，{0}！", "Hello, {0}!", "问候"],
                    [100003, "COMMON_UNTRANSLATED", "Common", "暂未翻译项", "", "缺失英文回退中文"],
                ],
            )
            _write_tip_overlay_xlsx(
                cfg.localization.tip_overlay_file,
                [
                    ["Success", "Success", "成功"],
                    ["InvalidParameter", "Invalid parameter.", "参数错误"],
                ],
            )

            data = validate_localization(cfg)
            self.assertIsNotNone(data)
            generate_localization(cfg, data)

            # C# 产物检查
            ui_ids_cs = (cfg.localization.csharp_code_dir / "UiTextIds.cs").read_text(encoding="utf-8")
            self.assertIn("public const uint COMMON_CONFIRM = 100001u;", ui_ids_cs)
            self.assertIn("public const uint COMMON_GREET_FMT = 100002u;", ui_ids_cs)
            self.assertTrue((cfg.localization.csharp_code_dir / "UiLanguageCatalog.cs").is_file())
            self.assertTrue((cfg.localization.csharp_code_dir / "LocalePack.cs").is_file())

            # 二进制语种包反序列化核验
            pb_mod = _import_locale_pack_pb2(cfg.localization.proto_python_output_dir)
            zh_bytes = (cfg.localization.client_binary_dir / "locale_zh_cn.pb").read_bytes()
            en_bytes = (cfg.localization.client_binary_dir / "locale_en.pb").read_bytes()

            zh_pack = pb_mod.LocalePack()
            zh_pack.ParseFromString(zh_bytes)
            en_pack = pb_mod.LocalePack()
            en_pack.ParseFromString(en_bytes)

            zh_ui = {item.id: item.text for item in zh_pack.ui_texts}
            en_ui = {item.id: item.text for item in en_pack.ui_texts}
            self.assertEqual(zh_ui[100001], "确定")
            self.assertEqual(en_ui[100001], "Confirm")
            self.assertEqual(en_ui[100003], "暂未翻译项")  # 缺译自动回退基准语种

            zh_tips = {item.id: item.text for item in zh_pack.tip_texts}
            en_tips = {item.id: item.text for item in en_pack.tip_texts}
            self.assertEqual(len(zh_tips), 3)
            self.assertEqual(zh_tips[1000], "成功")
            self.assertEqual(en_tips[1000], "Success")
            self.assertEqual(en_tips[1001], "Invalid parameter.")
            self.assertEqual(en_tips[1002], "发送太频繁了")  # 未覆盖的 Tip 回退中文

            # manifest 覆盖率核验
            manifest = json.loads((cfg.localization.client_binary_dir / "locale_manifest.json").read_text(encoding="utf-8"))
            en_meta = next(x for x in manifest["languages"] if x["code"] == "en")
            self.assertEqual(en_meta["ui_total"], 3)
            self.assertEqual(en_meta["ui_translated"], 2)
            self.assertEqual(en_meta["ui_fallback_count"], 1)
            self.assertEqual(en_meta["ui_untranslated_sample"], [100003])
            self.assertEqual(en_meta["tip_total"], 3)
            self.assertEqual(en_meta["tip_translated"], 2)

            # 永久 ID 台账落盘且重跑完全确定性
            ledger_path = cfg.state_dir / "localization" / "uitext_ids.json"
            ledger = json.loads(ledger_path.read_text(encoding="utf-8"))
            self.assertEqual(ledger["ids"]["100001"], "COMMON_CONFIRM")

            data2 = validate_localization(cfg)
            generate_localization(cfg, data2)
            self.assertEqual((cfg.localization.client_binary_dir / "locale_zh_cn.pb").read_bytes(), zh_bytes)
            self.assertEqual((cfg.localization.client_binary_dir / "locale_en.pb").read_bytes(), en_bytes)

    def test_rejects_duplicate_id_and_writes_nothing(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td))
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [
                    [100001, "A_ONE", "Common", "一", "One", ""],
                    [100001, "A_TWO", "Common", "二", "Two", ""],
                ],
            )
            with self.assertRaisesRegex(LocalizationError, "重复 ID 100001"):
                validate_localization(cfg)
            self.assertFalse(cfg.localization.client_binary_dir.exists())

    def test_rejects_duplicate_const_name(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td))
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [
                    [100001, "SAME_NAME", "Common", "一", "One", ""],
                    [100002, "SAME_NAME", "Common", "二", "Two", ""],
                ],
            )
            with self.assertRaisesRegex(LocalizationError, "重复常量名 SAME_NAME"):
                validate_localization(cfg)

    def test_rejects_csharp_reserved_keyword_and_bad_identifier(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td))
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [
                    [100001, "CLASS", "Common", "类", "Class", ""],
                    [100002, "badName", "Common", "错名", "Bad", ""],
                ],
            )
            with self.assertRaisesRegex(LocalizationError, "关键字或保留名"):
                validate_localization(cfg)

    def test_rejects_permanent_id_rebinding(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td))
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [[100001, "ORIGINAL_NAME", "Common", "原词", "Original", ""]],
            )
            data = validate_localization(cfg)
            generate_localization(cfg, data)

            # 尝试把 100001 复用给新常量名：必须 fail-closed 拦下
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [[100001, "REUSED_NAME", "Common", "新词", "Reused", ""]],
            )
            with self.assertRaisesRegex(LocalizationError, "严禁复用旧 ID"):
                validate_localization(cfg)

    def test_rejects_placeholder_mismatch_between_languages(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td))
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [[100001, "RANGE_FMT", "Common", "需 {0}–{1} 字", "Must be {0} chars", ""]],
            )
            with self.assertRaisesRegex(LocalizationError, "占位符集合"):
                validate_localization(cfg)

    def test_rejects_empty_default_language(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td))
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [[100001, "EMPTY_ZH", "Common", "   ", "English Only", ""]],
            )
            with self.assertRaisesRegex(LocalizationError, "基准语种 'zh_cn' 文案不能为空"):
                validate_localization(cfg)

    def test_rejects_store_compliance_banned_phrases(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td))
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [[100001, "BAD_DONATE", "Common", "扫码关注爱发电", "Support via Patreon", ""]],
            )
            with self.assertRaisesRegex(LocalizationError, "商店审核红线禁用词"):
                validate_localization(cfg)

    def test_rejects_design_notes_and_internal_skill_codes_in_player_text(self) -> None:
        for zh, en, reported in (
            ("群体治疗；首测参数，待平衡。", "Heals allies.", "design note '首测参数'"),
            ("群体治疗。", "Heals allies; CBT params.", "design note 'cbt params'"),
            ("携带驱散技（A34）打断蓄力。", "Bring a Dispel skill.", "internal skill code 'A34'"),
            ("第二赛季技能。", "Season skill (SS302).", "internal skill code 'SS302'"),
        ):
            with self.subTest(zh=zh, en=en), tempfile.TemporaryDirectory() as td:
                cfg = _make_cfg(Path(td))
                _write_ui_xlsx(
                    cfg.localization.source_dir / "UiText.xlsx",
                    [[100001, "SKILL_HINT", "Common", zh, en, ""]],
                )
                with self.assertRaisesRegex(LocalizationError, reported):
                    validate_localization(cfg)

    def test_season_labels_and_levels_are_not_mistaken_for_skill_codes(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td))
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [[100001, "SEASON_HINT", "Common", "S10 赛季，30 级开放，伤害 +15%。", "Season S10, Lv.30, DMG +15%.", ""]],
            )
            self.assertIsNotNone(validate_localization(cfg))

    def test_tip_base_text_is_checked_too(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td), with_tip=True)
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [[100001, "COMMON_OK", "Common", "确定", "OK", ""]],
            )
            workbook = openpyxl.load_workbook(cfg.tip_file)
            workbook.active.append(["SkillNotReady", "技能冷却中（首测参数）", None])
            workbook.save(cfg.tip_file)
            with self.assertRaisesRegex(LocalizationError, "Tip.xlsx SkillNotReady: player text contains the design note"):
                validate_localization(cfg)

    def test_rejects_text_format_slips(self) -> None:
        for zh, en, reported in (
            ("第一行\\n第二行", "Line 1\nLine 2", r"\[zh_cn\]: text contains a literal '\\n'"),
            ("确定", "OK（confirm）", "CJK character '（'"),
            ("确定", "确定", "CJK character '确'"),
            (" 笔捐献结算中", "contribution(s) settling", "starts with a space for joining"),
            ("你 ", "You", "ends with a space for joining"),
        ):
            with self.subTest(zh=zh, en=en), tempfile.TemporaryDirectory() as td:
                cfg = _make_cfg(Path(td))
                _write_ui_xlsx(
                    cfg.localization.source_dir / "UiText.xlsx",
                    [[100001, "JOINED_TEXT", "Common", zh, en, ""]],
                )
                with self.assertRaisesRegex(LocalizationError, reported):
                    validate_localization(cfg)

    def test_text_format_allows_english_spacing_typography_and_attached_punctuation(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td))
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [
                    [100001, "REJECTED_PREFIX", "Common", "已驳回：", "Rejected: ", ""],
                    [100002, "RECOVERY_DAYS", "Common", " 天安全恢复期", "-day safe recovery window", ""],
                    [100003, "SYNCING", "Common", "同步中……", "Syncing—please wait…", ""],
                    [100004, "TWO_LINES", "Common", "第一行\n第二行", "Line 1\nLine 2", ""],
                ],
            )
            self.assertIsNotNone(validate_localization(cfg))

    def test_tip_overlay_translation_is_format_checked_too(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td), with_tip=True)
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [[100001, "COMMON_OK", "Common", "确定", "OK", ""]],
            )
            _write_tip_overlay_xlsx(
                cfg.localization.tip_overlay_file,
                [["RateLimitExceeded", "Too fast，slow down", ""]],
            )
            with self.assertRaisesRegex(LocalizationError, r"RateLimitExceeded\[en\]: translation contains the CJK character '，'"):
                validate_localization(cfg)

    def test_rejects_unknown_tip_name_in_overlay(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            cfg = _make_cfg(Path(td), with_tip=True)
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [[100001, "COMMON_OK", "Common", "确定", "OK", ""]],
            )
            _write_tip_overlay_xlsx(
                cfg.localization.tip_overlay_file,
                [["NonExistentTipCode", "Does not exist", ""]],
            )
            with self.assertRaisesRegex(LocalizationError, "在 Tip.xlsx 中不存在"):
                validate_localization(cfg)

    def test_table_text_and_server_text_ids_generation(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg(root, with_tip=False)
            cfg.localization.table_overlay_file = cfg.localization.source_dir / "TableText.xlsx"
            cfg.localization.go_server_code_dir = cfg.generated_dir / "code" / "localization" / "go"
            cfg.localization.cpp_server_code_dir = cfg.generated_dir / "code" / "localization" / "cpp"
            cfg.localization.java_server_code_dir = cfg.generated_dir / "code" / "localization" / "java"

            _write_ui_xlsx(
                cfg.localization.source_dir / "ServerText.xlsx",
                [
                    [200001, "SERVER_NOTICE_TEST", "Server", "系统公告：{0}", "System Notice: {0}", "测试公告"],
                ],
            )
            wb_tbl = openpyxl.Workbook()
            ws_tbl = wb_tbl.active
            ws_tbl.title = "TableText"
            ws_tbl.append(["table_name", "row_id", "field_name", "zh_cn", "en", "comment"])
            ws_tbl.append(["表名", "主键", "字段", "中文", "英文", "备注"])
            ws_tbl.append(["Pet", 6, "name", "绛铃", "Crimson Bell", ""])
            ws_tbl.append(["Item", 101, "description", "测试道具描述", "", ""])
            wb_tbl.save(cfg.localization.table_overlay_file)

            data = validate_localization(cfg)
            self.assertIsNotNone(data)
            generate_localization(cfg, data)

            applier_cs = (cfg.localization.csharp_code_dir / "TableLocalizationApplier.cs").read_text(encoding="utf-8")
            self.assertIn("PetTableManager.Instance.FindAll()", applier_cs)
            self.assertIn("row.Name = v_name;", applier_cs)
            self.assertIn("ItemTableManager.Instance.FindAll()", applier_cs)
            self.assertIn("row.Description = v_description;", applier_cs)

            go_code = (cfg.localization.go_server_code_dir / "server_text_ids.go").read_text(encoding="utf-8")
            cpp_code = (cfg.localization.cpp_server_code_dir / "server_text_ids.h").read_text(encoding="utf-8")
            java_code = (cfg.localization.java_server_code_dir / "ServerTextIds.java").read_text(encoding="utf-8")
            self.assertIn("ServerNoticeTest uint32 = 200001", go_code)
            self.assertIn("kServerNoticeTest = 200001u", cpp_code)
            self.assertIn("SERVER_NOTICE_TEST = 200001", java_code)

            manifest = json.loads((cfg.localization.client_binary_dir / "locale_manifest.json").read_text(encoding="utf-8"))
            en_meta = next(x for x in manifest["languages"] if x["code"] == "en")
            self.assertEqual(en_meta["table_total"], 2)
            self.assertEqual(en_meta["table_translated"], 1)
            self.assertEqual(en_meta["table_fallback_count"], 1)

    def test_table_text_rejects_duplicate_cell_and_banned_phrase(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cfg = _make_cfg(root, with_tip=False)
            cfg.localization.table_overlay_file = cfg.localization.source_dir / "TableText.xlsx"
            _write_ui_xlsx(
                cfg.localization.source_dir / "UiText.xlsx",
                [[100001, "COMMON_OK", "Common", "确定", "OK", ""]],
            )
            wb_tbl = openpyxl.Workbook()
            ws_tbl = wb_tbl.active
            ws_tbl.append(["table_name", "row_id", "field_name", "zh_cn", "en", "comment"])
            ws_tbl.append(["表名", "主键", "字段", "中文", "英文", "备注"])
            ws_tbl.append(["Pet", 6, "name", "绛铃", "Crimson Bell", ""])
            ws_tbl.append(["Pet", 6, "name", "重复行", "Dup", ""])
            wb_tbl.save(cfg.localization.table_overlay_file)

            with self.assertRaisesRegex(LocalizationError, "重复表单元格"):
                validate_localization(cfg)


if __name__ == "__main__":
    unittest.main()
