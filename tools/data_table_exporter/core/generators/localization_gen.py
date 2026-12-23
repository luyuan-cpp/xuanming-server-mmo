"""Localization exporter: UI text tables + Tip multi-language packs.

Reads authoritative localization spreadsheets under ``data/localization/``
(e.g. ``UiText.xlsx`` and optional ``TipText.xlsx``) plus ``data/tip/Tip.xlsx``,
enforces fail-closed validation gates, and emits:

1. ``generated/code/localization/proto/locale_pack.proto``
2. Compiled Python ``locale_pack_pb2.py`` and C# ``LocalePack.cs``
3. C# ``UiTextIds.cs`` (semantic ``public const uint`` IDs) and
   ``UiLanguageCatalog.cs`` (supported languages & lowercase ``.pb`` filenames)
4. Per-language deterministic proto3 binary packs:
   ``generated/client_localization/locale_<lang>.pb``
5. ``generated/client_localization/locale_manifest.json`` (SHA-256 + coverage)
6. Permanent ID ledger ``state/localization/uitext_ids.json``

Design: ``docs/design/localization-ui-text-system.md``.
"""

from __future__ import annotations

from dataclasses import dataclass, field
import hashlib
import importlib.util
import json
import logging
from pathlib import Path
import re
import subprocess
import sys
from xml.sax.saxutils import escape as xml_escape

from jinja2 import Environment, FileSystemLoader
import openpyxl

from core.config_loader import ExporterConfig, LocalizationConfig
from core.file_utils import ensure_dirs, list_xlsx, write_file, write_file_bytes
from core.generators.enum_gen import _assign_tip_ids, _load_tip_state, _read_tip_groups

logger = logging.getLogger(__name__)

LOCALE_PACK_FORMAT_VERSION = 2
LEDGER_SCHEMA_VERSION = 1

_RE_CONST_NAME = re.compile(r"^[A-Z][A-Z0-9_]*$")
_RE_LANG_CODE = re.compile(r"^[a-z]{2,8}(?:_[a-z0-9]{2,8})*$")
_RE_TABLE_NAME = re.compile(r"^[A-Z][A-Za-z0-9_]*$")
_RE_FIELD_NAME = re.compile(r"^[a-z][a-z0-9_]*$")

# C# 关键字及保留成员名，不能作为 UiTextIds 常量名。
_CSHARP_RESERVED = frozenset({
    "ABSTRACT", "AS", "BASE", "BOOL", "BREAK", "BYTE", "CASE", "CATCH", "CHAR",
    "CHECKED", "CLASS", "CONST", "CONTINUE", "DECIMAL", "DEFAULT", "DELEGATE",
    "DO", "DOUBLE", "ELSE", "ENUM", "EVENT", "EXPLICIT", "EXTERN", "FALSE",
    "FINALLY", "FIXED", "FLOAT", "FOR", "FOREACH", "GOTO", "IF", "IMPLICIT",
    "IN", "INT", "INTERFACE", "INTERNAL", "IS", "LOCK", "LONG", "NAMESPACE",
    "NEW", "NONE", "NULL", "OBJECT", "OPERATOR", "OUT", "OVERRIDE", "PARAMS",
    "PRIVATE", "PROTECTED", "PUBLIC", "READONLY", "REF", "RETURN", "SBYTE",
    "SEALED", "SHORT", "SIZEOF", "STACKALLOC", "STATIC", "STRING", "STRUCT",
    "SWITCH", "THIS", "THROW", "TRUE", "TRY", "TYPEOF", "UINT", "ULONG",
    "UNCHECKED", "UNSAFE", "USHORT", "USING", "VIRTUAL", "VOID", "VOLATILE",
    "WHILE",
})

# 应用商店 / 小游戏零拒审红线：严禁违规外链、捐赠、收款码、诱导点击广告词进入玩家文案。
_BANNED_COMPLIANCE_PHRASES: tuple[str, ...] = (
    "收款码",
    "个人收款",
    "微信转账",
    "支付宝转账",
    "爱发电",
    "afdian",
    "patreon",
    "ko-fi",
    "点广告支持作者",
    "看广告支持作者",
    "看广告打赏",
    "捐赠作者",
)

# 策划备注和内部技能代码不许进玩家文案(2026-12-11,改写过 96 条技能与卷宗说明之后加)。只收玩家文案里没有正当用法的词,
# 「流派」「克制」「数值」这类玩家也看得懂的不收。红了就改成玩家看得懂的效果描述,写法见
# docs/planning/skill-planning/skill-player-description-rewrite.md §3;参数是否待调记在 first-test-parameters.md §6。
_DESIGN_NOTE_PHRASES: tuple[str, ...] = (
    "首测参数",
    "待平衡",
    "率土",
    "不稀释",
    "上位替代",
    "白嫖",
    "cbt params",
    "cbt values",
    "pending balance",
)
# Skill.prototype_code 的写法:A34、SP01、SS302。S 加两位数不算,那是「S10 赛季」这类赛季标签。
_RE_INTERNAL_SKILL_CODE = re.compile(r"(?<![A-Za-z0-9])(?:[ABEGHOPT]\d{2}|SP\d{2}|SS\d{3,4})(?![A-Za-z0-9])")

# 译文格式(2026-12-18,清理客户端写死文案时加),占位符校验看不到这三类手误:单元格里打了字面的 \n(应在格内换行);
# 基准语种首尾的空格是留给代码拼数字或名字的,译文漏掉会拼成「3contribution」;非中日韩语种的译文里混进汉字或全角标点。
_CJK_SCRIPT_LANGUAGE_PREFIXES: tuple[str, ...] = ("zh", "ja", "ko")
_RE_CJK_CHARACTER = re.compile(r"[\u3000-\u303f\u3400-\u4dbf\u4e00-\u9fff\uff00-\uffef]")
# 译文以这些标点开头时本就紧贴前文(「7-day」「's」「.」),不必跟基准语种开头的空格。
_ATTACHED_LEADING_PUNCTUATION = frozenset(".,;:!?)]}…'\"%-")


class LocalizationError(RuntimeError):
    """多语言表校验或导出失败；一律 fail-closed，产出一个字节都不落盘。"""


@dataclass(frozen=True)
class UiTextEntry:
    id: int
    const_name: str
    module: str
    translations: dict[str, str]
    comment: str
    source_file: str
    source_row: int


@dataclass(frozen=True)
class TableTextRowEntry:
    table_name: str
    row_id: int
    field_name: str
    translations: dict[str, str]
    source_row: int


@dataclass
class LocalizationData:
    entries: list[UiTextEntry] = field(default_factory=list)
    tip_overlay: dict[str, dict[str, str]] = field(default_factory=dict)
    tip_extra_cols: dict[str, dict[str, str]] = field(default_factory=dict)
    table_entries: list[TableTextRowEntry] = field(default_factory=list)
    ledger_ids: dict[str, str] = field(default_factory=dict)
    ledger_path: Path = field(default_factory=Path)


# ---------------------------------------------------------------------------
# Public two-phase API (validate before write, generate during export)
# ---------------------------------------------------------------------------

def validate_localization(cfg: ExporterConfig) -> LocalizationData | None:
    """在任何产物落盘前完整校验多语言源表、永久台账、占位符与合规词。

    如果配置关闭或 ``source_dir`` 不存在（例如仅测普通业务表的隔离单测），返回 ``None``。
    """
    loc = cfg.localization
    if not loc.enabled:
        return None
    if not loc.source_dir or not loc.source_dir.exists():
        logger.info("Localization source_dir not found (%s); skipping localization export", loc.source_dir)
        return None

    _validate_language_config(loc)

    lang_codes = [item.code for item in loc.languages]
    default_lang = loc.default_language
    overlay_path = loc.tip_overlay_file.resolve() if loc.tip_overlay_file and str(loc.tip_overlay_file) not in ("", ".") else None
    table_overlay_path = (
        loc.table_overlay_file.resolve()
        if loc.table_overlay_file and str(loc.table_overlay_file) not in ("", ".")
        else None
    )
    excluded_paths = {p for p in (overlay_path, table_overlay_path) if p is not None}

    ui_workbooks = [
        p for p in list_xlsx(loc.source_dir)
        if p.resolve() not in excluded_paths
    ]
    if not ui_workbooks:
        raise LocalizationError(f"多语言源表目录不包含任何 UiText 工作簿: {loc.source_dir}")

    ledger_path = cfg.state_dir / "localization" / "uitext_ids.json"
    ledger_ids = _load_ledger(ledger_path)

    errors: list[str] = []
    entries: list[UiTextEntry] = []
    seen_ids: dict[int, str] = {}
    seen_names: dict[str, int] = {}

    for xlsx_path in ui_workbooks:
        file_entries = _read_ui_text_workbook(
            xlsx_path,
            lang_codes=lang_codes,
            default_lang=default_lang,
            begin_row=loc.data_begin_row,
            errors=errors,
        )
        for entry in file_entries:
            if entry.id in seen_ids:
                errors.append(
                    f"{entry.source_file} 第 {entry.source_row} 行: 重复 ID {entry.id}（与 {seen_ids[entry.id]} 冲突）"
                )
            else:
                seen_ids[entry.id] = f"{entry.const_name} ({entry.source_file}:{entry.source_row})"

            if entry.const_name in seen_names:
                errors.append(
                    f"{entry.source_file} 第 {entry.source_row} 行: 重复常量名 {entry.const_name}（与 ID {seen_names[entry.const_name]} 冲突）"
                )
            else:
                seen_names[entry.const_name] = entry.id

            entries.append(entry)

    # 校验永久 ID 台账：已登记 ID 不允许改绑其他 const_name，已登记 const_name 不允许改号。
    ledger_by_name: dict[str, str] = {v: k for k, v in ledger_ids.items()}
    for entry in entries:
        id_key = str(entry.id)
        if id_key in ledger_ids and ledger_ids[id_key] != entry.const_name:
            errors.append(
                f"{entry.source_file} 第 {entry.source_row} 行: 永久 ID {entry.id} 已在台账中绑定到 "
                f"'{ledger_ids[id_key]}'，禁止改绑为 '{entry.const_name}'（严禁复用旧 ID）"
            )
        if entry.const_name in ledger_by_name and ledger_by_name[entry.const_name] != id_key:
            errors.append(
                f"{entry.source_file} 第 {entry.source_row} 行: 常量 '{entry.const_name}' 已在台账中绑定到 "
                f"ID {ledger_by_name[entry.const_name]}，禁止改为 {entry.id}"
            )

    # 校验每行文案的占位符与合规词
    for entry in entries:
        base_text = entry.translations.get(default_lang, "")
        try:
            base_placeholders = parse_csharp_placeholders(base_text)
        except ValueError as exc:
            errors.append(
                f"{entry.source_file} 第 {entry.source_row} 行 ({entry.const_name}) 基准语种 {default_lang} 占位符语法错误: {exc}"
            )
            base_placeholders = set()

        base_location = f"{entry.source_file}:{entry.source_row} {entry.const_name}[{default_lang}]"
        _check_compliance_text(base_text, location=base_location, errors=errors)
        _check_text_format(base_text, base_text=None, code=default_lang, location=base_location, errors=errors)

        for code in lang_codes:
            if code == default_lang:
                continue
            trans = entry.translations.get(code, "")
            if not trans:
                continue
            trans_location = f"{entry.source_file}:{entry.source_row} {entry.const_name}[{code}]"
            _check_compliance_text(trans, location=trans_location, errors=errors)
            _check_text_format(trans, base_text=base_text, code=code, location=trans_location, errors=errors)
            try:
                trans_placeholders = parse_csharp_placeholders(trans)
            except ValueError as exc:
                errors.append(
                    f"{entry.source_file} 第 {entry.source_row} 行 ({entry.const_name}) 语种 {code} 占位符语法错误: {exc}"
                )
                continue
            if trans_placeholders != base_placeholders:
                errors.append(
                    f"{entry.source_file} 第 {entry.source_row} 行 ({entry.const_name}) 语种 {code} 占位符集合 "
                    f"{sorted(trans_placeholders)} 与基准语种 {default_lang} {sorted(base_placeholders)} 不一致"
                )

    # 读取并校验 TipText 译文覆盖表 + Tip.xlsx 可选外语列
    known_tip_names: set[str] | None = None
    tip_zh_by_name: dict[str, str] = {}
    tip_extra_cols: dict[str, dict[str, str]] = {}
    if cfg.tip_file and cfg.tip_file.is_file():
        groups = _read_tip_groups(cfg.tip_file)
        known_tip_names = set()
        for group in groups.values():
            for enum_name, zh_text in group["entries"]:
                known_tip_names.add(enum_name)
                if zh_text:
                    tip_zh_by_name[enum_name] = zh_text
                    tip_location = f"{cfg.tip_file.name} {enum_name}"
                    _check_compliance_text(zh_text, location=tip_location, errors=errors)
                    _check_text_format(zh_text, base_text=None, code=default_lang, location=tip_location, errors=errors)
        tip_extra_cols = _read_tip_xlsx_extra_languages(
            cfg.tip_file,
            lang_codes=[c for c in lang_codes if c != default_lang],
        )

    tip_overlay: dict[str, dict[str, str]] = {}
    if overlay_path is not None and overlay_path.is_file():
        tip_overlay = _read_tip_overlay_workbook(
            overlay_path,
            lang_codes=lang_codes,
            default_lang=default_lang,
            begin_row=loc.data_begin_row,
            known_tip_names=known_tip_names,
            tip_zh_by_name=tip_zh_by_name,
            errors=errors,
        )

    table_entries: list[TableTextRowEntry] = []
    if table_overlay_path is not None and table_overlay_path.is_file():
        table_entries = _read_table_overlay_workbook(
            table_overlay_path,
            lang_codes=lang_codes,
            default_lang=default_lang,
            begin_row=loc.data_begin_row,
            errors=errors,
        )

    if errors:
        raise LocalizationError("多语言源表校验失败，产出一个字节都不落盘:\n  " + "\n  ".join(errors))

    entries.sort(key=lambda e: e.id)
    table_entries.sort(key=lambda e: (e.table_name, e.row_id, e.field_name))
    logger.info(
        "Validated localization: %d UiText entries, %d Tip overlay entries, %d TableText entries, languages=%s",
        len(entries),
        len(tip_overlay),
        len(table_entries),
        lang_codes,
    )
    return LocalizationData(
        entries=entries,
        tip_overlay=tip_overlay,
        tip_extra_cols=tip_extra_cols,
        table_entries=table_entries,
        ledger_ids=ledger_ids,
        ledger_path=ledger_path,
    )


def generate_localization(cfg: ExporterConfig, data: LocalizationData | None) -> None:
    """生成多语言 proto、C# 常量/语种清单、按语种拆分的 `.pb` 包与 manifest。"""
    if data is None or not cfg.localization.enabled:
        return

    loc = cfg.localization
    ensure_dirs(
        loc.proto_dir,
        loc.proto_python_output_dir,
        loc.csharp_code_dir,
        loc.client_binary_dir,
        data.ledger_path.parent,
    )

    env = Environment(loader=FileSystemLoader(str(cfg.template_dir), encoding="utf-8"))

    # 1. 生成并编译 locale_pack.proto → Python pb2 + C# LocalePack.cs
    proto_path = loc.proto_dir / "locale_pack.proto"
    proto_tpl = env.get_template("locale_pack.proto.j2")
    proto_content = proto_tpl.render(csharp_namespace=f"{loc.csharp_namespace}.Generated")
    write_file(proto_path, proto_content)

    _compile_locale_proto(cfg, proto_path, loc.proto_python_output_dir, "python_out")
    _compile_locale_proto(cfg, proto_path, loc.csharp_code_dir, "csharp_out")

    # 2. 生成 C# UiTextIds.cs、UiLanguageCatalog.cs 与 TableLocalizationApplier.cs
    _generate_csharp_ui_text_ids(env, loc, data.entries)
    _generate_csharp_language_catalog(env, loc)
    _generate_csharp_table_applier(env, loc, data.table_entries)
    # 2b. 生成服务端（Go / C++ / Java）ServerTextIds 常量与多语言令牌编码器
    _generate_server_text_ids(env, loc, data.entries)

    # 3. 汇总 Tip.xlsx 活动码表（依赖 generate_tip_enums 已更新 tip_enum_ids.json）
    tip_entries = _collect_tip_entries(cfg, loc, data)

    # 4. 为每种语种序列化确定性二进制 locale_<lang>.pb + 计算覆盖率 manifest
    pb_mod = _import_locale_pack_pb2(loc.proto_python_output_dir)
    default_lang = loc.default_language
    manifest_languages: list[dict] = []

    for lang_spec in loc.languages:
        code = lang_spec.code
        pack = pb_mod.LocalePack()
        pack.language_code = code
        pack.format_version = LOCALE_PACK_FORMAT_VERSION

        ui_translated = 0
        ui_untranslated_sample: list[int] = []
        for entry in data.entries:
            raw_text = entry.translations.get(code, "")
            if raw_text:
                text = raw_text
                ui_translated += 1
            else:
                text = entry.translations.get(default_lang, "")
                if len(ui_untranslated_sample) < 30:
                    ui_untranslated_sample.append(entry.id)
            item = pack.ui_texts.add()
            item.id = entry.id
            item.text = text

        tip_translated = 0
        for tip_id, tip_langs in tip_entries:
            raw_tip = tip_langs.get(code, "")
            if raw_tip:
                text = raw_tip
                tip_translated += 1
            else:
                text = tip_langs.get(default_lang, "")
            item = pack.tip_texts.add()
            item.id = tip_id
            item.text = text

        table_translated = 0
        for tbl_entry in data.table_entries:
            raw_tbl = tbl_entry.translations.get(code, "")
            if raw_tbl:
                text = raw_tbl
                table_translated += 1
            else:
                text = tbl_entry.translations.get(default_lang, "")
            item = pack.table_texts.add()
            item.table_name = tbl_entry.table_name
            item.row_id = tbl_entry.row_id
            item.field_name = tbl_entry.field_name
            item.text = text

        binary_name = f"locale_{code}.pb"
        binary_path = loc.client_binary_dir / binary_name
        payload = pack.SerializeToString(deterministic=True)
        write_file_bytes(binary_path, payload)

        manifest_languages.append({
            "code": code,
            "display_name": lang_spec.display_name,
            "binary_file": binary_name,
            "bytes": len(payload),
            "sha256": hashlib.sha256(payload).hexdigest(),
            "ui_total": len(data.entries),
            "ui_translated": ui_translated,
            "ui_fallback_count": len(data.entries) - ui_translated,
            "tip_total": len(tip_entries),
            "tip_translated": tip_translated,
            "tip_fallback_count": len(tip_entries) - tip_translated,
            "table_total": len(data.table_entries),
            "table_translated": table_translated,
            "table_fallback_count": len(data.table_entries) - table_translated,
            "ui_untranslated_sample": ui_untranslated_sample,
        })
        logger.info(
            "Generated localization pack %s (%d bytes; ui=%d/%d, tip=%d/%d, table=%d/%d translated)",
            binary_name,
            len(payload),
            ui_translated,
            len(data.entries),
            tip_translated,
            len(tip_entries),
            table_translated,
            len(data.table_entries),
        )

    manifest = {
        "format_version": LOCALE_PACK_FORMAT_VERSION,
        "default_language": default_lang,
        "languages": manifest_languages,
    }
    write_file(
        loc.client_binary_dir / "locale_manifest.json",
        json.dumps(manifest, indent=2, ensure_ascii=False) + "\n",
    )

    # 5. 更新永久 ID 台账（只增不减）
    updated_ledger = dict(data.ledger_ids)
    for entry in data.entries:
        updated_ledger[str(entry.id)] = entry.const_name
    _save_ledger(data.ledger_path, updated_ledger)


# ---------------------------------------------------------------------------
# Placeholder & compliance validation helpers
# ---------------------------------------------------------------------------

def parse_csharp_placeholders(text: str) -> set[int]:
    """解析 C# ``string.Format`` 占位符索引集合，遇到非法花括号抛 ValueError。

    合法示例: ``{0}``、``{1:N0}``、``{0,-8:yyyy-MM-dd}``、转义字面量 ``{{`` / ``}}``。
    """
    indices: set[int] = set()
    i = 0
    n = len(text)
    while i < n:
        ch = text[i]
        if ch == "{":
            if i + 1 < n and text[i + 1] == "{":
                i += 2
                continue
            close = text.find("}", i + 1)
            if close == -1:
                raise ValueError(f"未闭合的 '{{'（位置 {i}）: {text!r}")
            body = text[i + 1 : close]
            if not body:
                raise ValueError(f"空占位符 '{{}}'（位置 {i}）: {text!r}")
            if "{" in body:
                raise ValueError(f"嵌套或未转义的 '{{'（位置 {i}）: {text!r}")
            # 拆出索引段（逗号对齐或冒号格式前）
            head = body.split(":", 1)[0].split(",", 1)[0]
            if not head.isdigit():
                raise ValueError(f"占位符索引必须为非负整数 '{{{body}}}'（位置 {i}）: {text!r}")
            indices.add(int(head))
            i = close + 1
        elif ch == "}":
            if i + 1 < n and text[i + 1] == "}":
                i += 2
                continue
            raise ValueError(f"未匹配的 '}}'（位置 {i}）: {text!r}")
        else:
            i += 1
    return indices


def _check_compliance_text(text: str, *, location: str, errors: list[str]) -> None:
    lowered = text.lower()
    for phrase in _BANNED_COMPLIANCE_PHRASES:
        if phrase in lowered:
            errors.append(f"{location}: 命中商店审核红线禁用词 '{phrase}'")
    for phrase in _DESIGN_NOTE_PHRASES:
        if phrase in lowered:
            errors.append(f"{location}: player text contains the design note '{phrase}'; describe the effect instead")
    skill_code = _RE_INTERNAL_SKILL_CODE.search(text)
    if skill_code:
        errors.append(f"{location}: player text contains the internal skill code '{skill_code.group()}'; use the skill name")


def _check_text_format(text: str, *, base_text: str | None, code: str, location: str, errors: list[str]) -> None:
    """译文格式校验;base_text 为 None 表示 text 本身就是基准语种文案。"""
    if "\\n" in text:
        errors.append(f"{location}: text contains a literal '\\n'; put the line break inside the cell instead")
    if base_text is None:
        return
    if not code.startswith(_CJK_SCRIPT_LANGUAGE_PREFIXES):
        cjk = _RE_CJK_CHARACTER.search(text)
        if cjk:
            errors.append(f"{location}: translation contains the CJK character '{cjk.group()}'; translate it and use ASCII punctuation")
    if base_text[:1].isspace() and not text[:1].isspace() and text[:1] not in _ATTACHED_LEADING_PUNCTUATION:
        errors.append(f"{location}: base text starts with a space for joining, but the translation does not")
    if base_text[-1:].isspace() and not text[-1:].isspace():
        errors.append(f"{location}: base text ends with a space for joining, but the translation does not")


# ---------------------------------------------------------------------------
# Workbook readers
# ---------------------------------------------------------------------------

def _validate_language_config(loc: LocalizationConfig) -> None:
    if not loc.languages:
        raise LocalizationError("exporter_config.yaml 缺少 localization.languages 配置")
    seen: set[str] = set()
    for lang in loc.languages:
        if not _RE_LANG_CODE.match(lang.code):
            raise LocalizationError(f"非法语种代码 '{lang.code}'（要求小写字母/下划线，如 zh_cn、en）")
        if lang.code in seen:
            raise LocalizationError(f"localization.languages 存在重复语种代码 '{lang.code}'")
        seen.add(lang.code)
        if not lang.display_name.strip():
            raise LocalizationError(f"语种 '{lang.code}' 缺少 display_name")
    if loc.default_language not in seen:
        raise LocalizationError(
            f"default_language '{loc.default_language}' 不在 localization.languages ({sorted(seen)}) 中"
        )


def _cell_str(value) -> str:
    if value is None:
        return ""
    return str(value)


def _read_ui_text_workbook(
    file_path: Path,
    *,
    lang_codes: list[str],
    default_lang: str,
    begin_row: int,
    errors: list[str],
) -> list[UiTextEntry]:
    wb = openpyxl.load_workbook(file_path, read_only=True, data_only=True)
    try:
        ws = wb.active
        header_row = next(ws.iter_rows(min_row=1, max_row=1, values_only=True), None)
        if not header_row:
            errors.append(f"{file_path.name}: 缺少第 1 行表头")
            return []

        col_map: dict[str, int] = {}
        for idx, raw in enumerate(header_row):
            name = _cell_str(raw).strip().lower()
            if name and name not in col_map:
                col_map[name] = idx

        required = ("id", "const_name", "module", default_lang)
        missing = [c for c in required if c not in col_map]
        if missing:
            errors.append(f"{file_path.name}: 缺少必需列 {missing}（现有列: {sorted(col_map)}）")
            return []

        entries: list[UiTextEntry] = []
        id_col = col_map["id"]
        name_col = col_map["const_name"]
        mod_col = col_map["module"]
        comment_col = col_map.get("comment")

        for row_num, row in enumerate(ws.iter_rows(min_row=begin_row, values_only=True), start=begin_row):
            if not row or all(v is None or str(v).strip() == "" for v in row):
                continue

            raw_id = row[id_col] if id_col < len(row) else None
            raw_name = _cell_str(row[name_col] if name_col < len(row) else None).strip()
            raw_mod = _cell_str(row[mod_col] if mod_col < len(row) else None).strip() or "Common"
            raw_comment = _cell_str(row[comment_col] if comment_col is not None and comment_col < len(row) else None).strip()

            try:
                if raw_id is None or isinstance(raw_id, bool):
                    raise ValueError("空值")
                if isinstance(raw_id, float) and not raw_id.is_integer():
                    raise ValueError(f"非整数 {raw_id}")
                entry_id = int(raw_id)
                if entry_id <= 0 or entry_id > 0xFFFFFFFF:
                    raise ValueError(f"超出 uint32 正整数范围 {entry_id}")
            except (TypeError, ValueError) as exc:
                errors.append(f"{file_path.name} 第 {row_num} 行: 非法 id={raw_id!r} ({exc})")
                continue

            if not raw_name or not _RE_CONST_NAME.match(raw_name):
                errors.append(
                    f"{file_path.name} 第 {row_num} 行 (id={entry_id}): 非法 const_name={raw_name!r}（要求全大写下划线标识符）"
                )
                continue
            if raw_name in _CSHARP_RESERVED:
                errors.append(
                    f"{file_path.name} 第 {row_num} 行 (id={entry_id}): const_name '{raw_name}' 与 C# 关键字或保留名冲突"
                )
                continue

            translations: dict[str, str] = {}
            for code in lang_codes:
                ci = col_map.get(code)
                val = _cell_str(row[ci] if ci is not None and ci < len(row) else None)
                # 保留文案内部有效换行/尾空格，仅把纯 None 视为空串；若全为空白且基准语种则报错。
                translations[code] = val

            if not translations.get(default_lang, "").strip():
                errors.append(
                    f"{file_path.name} 第 {row_num} 行 ({raw_name}): 基准语种 '{default_lang}' 文案不能为空"
                )
                continue

            entries.append(
                UiTextEntry(
                    id=entry_id,
                    const_name=raw_name,
                    module=raw_mod,
                    translations=translations,
                    comment=raw_comment,
                    source_file=file_path.name,
                    source_row=row_num,
                )
            )
        return entries
    finally:
        wb.close()


def _read_tip_xlsx_extra_languages(tip_file: Path, *, lang_codes: list[str]) -> dict[str, dict[str, str]]:
    """兼容在 Tip.xlsx 第 1 行直接追加的外语列（如 en、zh_tw）。"""
    if not lang_codes or not tip_file.is_file():
        return {}
    wb = openpyxl.load_workbook(tip_file, read_only=True, data_only=True)
    try:
        ws = wb.active
        header = next(ws.iter_rows(min_row=1, max_row=1, values_only=True), None)
        if not header:
            return {}
        col_map: dict[str, int] = {}
        for idx, raw in enumerate(header):
            key = _cell_str(raw).strip().lower()
            if key in lang_codes and key not in col_map:
                col_map[key] = idx
        if not col_map:
            return {}

        result: dict[str, dict[str, str]] = {}
        for row in ws.iter_rows(min_row=18, values_only=True):
            if not row:
                continue
            name = _cell_str(row[0]).strip()
            if not name or name.startswith("//"):
                continue
            langs: dict[str, str] = {}
            for code, ci in col_map.items():
                val = _cell_str(row[ci] if ci < len(row) else None)
                if val.strip():
                    langs[code] = val
            if langs:
                result[name] = langs
        return result
    finally:
        wb.close()


def _read_tip_overlay_workbook(
    file_path: Path,
    *,
    lang_codes: list[str],
    default_lang: str,
    begin_row: int,
    known_tip_names: set[str] | None,
    tip_zh_by_name: dict[str, str],
    errors: list[str],
) -> dict[str, dict[str, str]]:
    wb = openpyxl.load_workbook(file_path, read_only=True, data_only=True)
    try:
        ws = wb.active
        header = next(ws.iter_rows(min_row=1, max_row=1, values_only=True), None)
        if not header:
            errors.append(f"{file_path.name}: 缺少第 1 行表头")
            return {}

        col_map: dict[str, int] = {}
        for idx, raw in enumerate(header):
            key = _cell_str(raw).strip().lower()
            if key and key not in col_map:
                col_map[key] = idx

        if "tip_name" not in col_map:
            errors.append(f"{file_path.name}: 缺少必需列 'tip_name'")
            return {}

        name_col = col_map["tip_name"]
        overlay: dict[str, dict[str, str]] = {}

        for row_num, row in enumerate(ws.iter_rows(min_row=begin_row, values_only=True), start=begin_row):
            if not row or all(v is None or str(v).strip() == "" for v in row):
                continue
            tip_name = _cell_str(row[name_col] if name_col < len(row) else None).strip()
            if not tip_name:
                continue
            if tip_name in overlay:
                errors.append(f"{file_path.name} 第 {row_num} 行: 重复 tip_name '{tip_name}'")
                continue
            if known_tip_names is not None and tip_name not in known_tip_names:
                errors.append(
                    f"{file_path.name} 第 {row_num} 行: tip_name '{tip_name}' 在 Tip.xlsx 中不存在"
                )
                continue

            base_text = tip_zh_by_name.get(tip_name, "")
            base_placeholders = parse_csharp_placeholders(base_text) if base_text else set()

            langs: dict[str, str] = {}
            for code in lang_codes:
                ci = col_map.get(code)
                if ci is None or ci >= len(row):
                    continue
                val = _cell_str(row[ci])
                if not val.strip():
                    continue
                val_location = f"{file_path.name}:{row_num} {tip_name}[{code}]"
                _check_compliance_text(val, location=val_location, errors=errors)
                _check_text_format(
                    val,
                    base_text=None if code == default_lang else base_text,
                    code=code,
                    location=val_location,
                    errors=errors,
                )
                try:
                    ph = parse_csharp_placeholders(val)
                except ValueError as exc:
                    errors.append(
                        f"{file_path.name} 第 {row_num} 行 ({tip_name}) 语种 {code} 占位符语法错误: {exc}"
                    )
                    continue
                if base_text and ph != base_placeholders:
                    errors.append(
                        f"{file_path.name} 第 {row_num} 行 ({tip_name}) 语种 {code} 占位符 {sorted(ph)} "
                        f"与 Tip.xlsx 中文 {sorted(base_placeholders)} 不一致"
                    )
                    continue
                langs[code] = val

            overlay[tip_name] = langs
        return overlay
    finally:
        wb.close()


def _read_table_overlay_workbook(
    file_path: Path,
    *,
    lang_codes: list[str],
    default_lang: str,
    begin_row: int,
    errors: list[str],
) -> list[TableTextRowEntry]:
    """读取业务配置表多语言覆盖表 TableText.xlsx（列：table_name | row_id | field_name | zh_cn | en | comment）。"""
    wb = openpyxl.load_workbook(file_path, read_only=True, data_only=True)
    try:
        ws = wb.active
        header = next(ws.iter_rows(min_row=1, max_row=1, values_only=True), None)
        if not header:
            errors.append(f"{file_path.name}: 缺少第 1 行表头")
            return []

        col_map: dict[str, int] = {}
        for idx, raw in enumerate(header):
            key = _cell_str(raw).strip().lower()
            if key and key not in col_map:
                col_map[key] = idx

        required = ("table_name", "row_id", "field_name", default_lang)
        missing = [c for c in required if c not in col_map]
        if missing:
            errors.append(f"{file_path.name}: 缺少必需列 {missing}（现有列: {sorted(col_map)}）")
            return []

        tbl_col = col_map["table_name"]
        id_col = col_map["row_id"]
        fld_col = col_map["field_name"]

        result: list[TableTextRowEntry] = []
        seen_keys: dict[tuple[str, int, str], int] = {}

        for row_num, row in enumerate(ws.iter_rows(min_row=begin_row, values_only=True), start=begin_row):
            if not row or all(v is None or str(v).strip() == "" for v in row):
                continue

            table_name = _cell_str(row[tbl_col] if tbl_col < len(row) else None).strip()
            raw_id = row[id_col] if id_col < len(row) else None
            field_name = _cell_str(row[fld_col] if fld_col < len(row) else None).strip()

            if not table_name or not _RE_TABLE_NAME.match(table_name):
                errors.append(f"{file_path.name} 第 {row_num} 行: 非法 table_name={table_name!r}（要求 PascalCase 表名，如 Item）")
                continue
            try:
                if raw_id is None or isinstance(raw_id, bool):
                    raise ValueError("空值")
                if isinstance(raw_id, float) and not raw_id.is_integer():
                    raise ValueError(f"非整数 {raw_id}")
                row_id = int(raw_id)
                if row_id < 0 or row_id > 0xFFFFFFFF:
                    raise ValueError(f"超出 uint32 范围 {row_id}")
            except (TypeError, ValueError) as exc:
                errors.append(f"{file_path.name} 第 {row_num} 行: 非法 row_id={raw_id!r} ({exc})")
                continue
            if not field_name or not _RE_FIELD_NAME.match(field_name):
                errors.append(f"{file_path.name} 第 {row_num} 行: 非法 field_name={field_name!r}（要求 snake_case 列名）")
                continue

            key = (table_name, row_id, field_name)
            if key in seen_keys:
                errors.append(
                    f"{file_path.name} 第 {row_num} 行: 重复表单元格 {table_name}[{row_id}].{field_name}（与第 {seen_keys[key]} 行冲突）"
                )
                continue
            seen_keys[key] = row_num

            translations: dict[str, str] = {}
            for code in lang_codes:
                ci = col_map.get(code)
                translations[code] = _cell_str(row[ci] if ci is not None and ci < len(row) else None)

            base_text = translations.get(default_lang, "")
            if not base_text.strip():
                errors.append(
                    f"{file_path.name} 第 {row_num} 行 ({table_name}[{row_id}].{field_name}): 基准语种 '{default_lang}' 文案不能为空"
                )
                continue

            cell = f"{file_path.name}:{row_num} {table_name}[{row_id}].{field_name}"
            _check_compliance_text(base_text, location=f"{cell}[{default_lang}]", errors=errors)
            _check_text_format(base_text, base_text=None, code=default_lang, location=f"{cell}[{default_lang}]", errors=errors)
            for code in lang_codes:
                if code == default_lang:
                    continue
                trans = translations.get(code, "")
                if not trans:
                    continue
                _check_compliance_text(trans, location=f"{cell}[{code}]", errors=errors)
                _check_text_format(trans, base_text=base_text, code=code, location=f"{cell}[{code}]", errors=errors)

            result.append(
                TableTextRowEntry(
                    table_name=table_name,
                    row_id=row_id,
                    field_name=field_name,
                    translations=translations,
                    source_row=row_num,
                )
            )
        return result
    finally:
        wb.close()


# ---------------------------------------------------------------------------
# Code & binary emission helpers
# ---------------------------------------------------------------------------

def _compile_locale_proto(cfg: ExporterConfig, proto_path: Path, output_dir: Path, out_flag: str) -> None:
    ensure_dirs(output_dir)
    cmd = [
        cfg.protoc_command,
        f"--proto_path={proto_path.parent.resolve()}",
        f"--{out_flag}={output_dir.resolve()}",
        proto_path.name,
    ]
    try:
        subprocess.run(cmd, check=True, capture_output=True, text=True, cwd=str(proto_path.parent))
    except subprocess.CalledProcessError as exc:
        detail = (exc.stderr or exc.stdout or str(exc)).strip()
        raise LocalizationError(f"protoc 编译 {proto_path.name} ({out_flag}) 失败: {detail}") from exc
    except OSError as exc:
        raise LocalizationError(f"无法启动 protoc ({cfg.protoc_command}): {exc}") from exc


def _import_locale_pack_pb2(pb2_dir: Path):
    existing = sys.modules.get("locale_pack_pb2")
    if existing is not None and hasattr(existing, "LocalePack"):
        return existing
    pb2_file = pb2_dir.resolve() / "locale_pack_pb2.py"
    spec = importlib.util.spec_from_file_location("locale_pack_pb2", pb2_file)
    if spec is None or spec.loader is None:
        raise LocalizationError(f"无法加载已编译的 locale_pack_pb2.py: {pb2_file}")
    mod = importlib.util.module_from_spec(spec)
    sys.modules["locale_pack_pb2"] = mod
    spec.loader.exec_module(mod)
    return mod


def _generate_csharp_ui_text_ids(env: Environment, loc: LocalizationConfig, entries: list[UiTextEntry]) -> None:
    grouped: dict[str, list[dict]] = {}
    for entry in entries:
        zh = entry.translations.get(loc.default_language, "").replace("\r", "").replace("\n", " ")
        grouped.setdefault(entry.module, []).append({
            "id": entry.id,
            "const_name": entry.const_name,
            "xml_summary": xml_escape(zh),
        })

    ordered_groups = sorted(grouped.items(), key=lambda kv: min(x["id"] for x in kv[1]))
    tpl = env.get_template("csharp_ui_text_ids.cs.j2")
    content = tpl.render(namespace=loc.csharp_namespace, grouped_entries=ordered_groups)
    write_file(loc.csharp_code_dir / "UiTextIds.cs", content)


def _lang_code_to_pascal(code: str) -> str:
    return "".join(part.capitalize() for part in code.split("_") if part)


def _generate_csharp_language_catalog(env: Environment, loc: LocalizationConfig) -> None:
    langs = [
        {
            "code": item.code,
            "const_name": _lang_code_to_pascal(item.code),
            "display_name_escaped": item.display_name.replace("\\", "\\\\").replace('"', '\\"'),
            "binary_file_name": f"locale_{item.code}.pb",
        }
        for item in loc.languages
    ]
    tpl = env.get_template("csharp_ui_language_catalog.cs.j2")
    content = tpl.render(
        namespace=loc.csharp_namespace,
        default_language=loc.default_language,
        languages=langs,
    )
    write_file(loc.csharp_code_dir / "UiLanguageCatalog.cs", content)


def _snake_to_pascal(name: str) -> str:
    return "".join(part.capitalize() for part in name.split("_") if part)


def _generate_csharp_table_applier(
    env: Environment,
    loc: LocalizationConfig,
    table_entries: list[TableTextRowEntry],
) -> None:
    fields_by_table: dict[str, set[str]] = {}
    for entry in table_entries:
        fields_by_table.setdefault(entry.table_name, set()).add(entry.field_name)

    tables_ctx = [
        {
            "table_name": table_name,
            "manager_class": f"{table_name}TableManager",
            "fields": [
                {"field_name": f, "csharp_prop": _snake_to_pascal(f)}
                for f in sorted(fields)
            ],
        }
        for table_name, fields in sorted(fields_by_table.items())
    ]
    tpl = env.get_template("csharp_table_localization_applier.cs.j2")
    content = tpl.render(namespace=loc.csharp_namespace, tables=tables_ctx)
    write_file(loc.csharp_code_dir / "TableLocalizationApplier.cs", content)


def _generate_server_text_ids(
    env: Environment,
    loc: LocalizationConfig,
    entries: list[UiTextEntry],
) -> None:
    server_entries = [
        e for e in entries
        if e.module.lower() == "server" or e.const_name.startswith("SERVER_")
    ]
    ctx_entries = []
    for entry in server_entries:
        pascal = _snake_to_pascal(entry.const_name.lower())
        zh = entry.translations.get(loc.default_language, "").replace("\r", "").replace("\n", " ").replace("*/", "* /")
        ctx_entries.append({
            "id": entry.id,
            "go_const": pascal,
            "cpp_const": f"k{pascal}",
            "java_const": entry.const_name,
            "comment_line": zh,
        })

    if loc.go_server_code_dir and str(loc.go_server_code_dir) not in ("", "."):
        ensure_dirs(loc.go_server_code_dir)
        tpl = env.get_template("go_server_text_ids.go.j2")
        write_file(loc.go_server_code_dir / "server_text_ids.go", tpl.render(entries=ctx_entries))

    if loc.cpp_server_code_dir and str(loc.cpp_server_code_dir) not in ("", "."):
        ensure_dirs(loc.cpp_server_code_dir)
        tpl = env.get_template("cpp_server_text_ids.h.j2")
        write_file(loc.cpp_server_code_dir / "server_text_ids.h", tpl.render(entries=ctx_entries))

    if loc.java_server_code_dir and str(loc.java_server_code_dir) not in ("", "."):
        ensure_dirs(loc.java_server_code_dir)
        tpl = env.get_template("java_server_text_ids.java.j2")
        write_file(loc.java_server_code_dir / "ServerTextIds.java", tpl.render(entries=ctx_entries))


def _collect_tip_entries(
    cfg: ExporterConfig,
    loc: LocalizationConfig,
    data: LocalizationData,
) -> list[tuple[int, dict[str, str]]]:
    if not cfg.tip_file or not cfg.tip_file.is_file():
        return []
    id_file = cfg.state_dir / "mapping" / "tip_enum_ids" / "tip_enum_ids.json"
    if not id_file.is_file() and not cfg.tip_axis_bootstrap:
        return []

    state = _load_tip_state(id_file, bootstrap=cfg.tip_axis_bootstrap)
    groups = _read_tip_groups(cfg.tip_file)
    _assign_tip_ids(groups, state)
    default_lang = loc.default_language

    by_id: dict[int, dict[str, str]] = {}
    for group in groups.values():
        group_ids = group.get("ids", {})
        for enum_name, zh_text in group["entries"]:
            code = group_ids.get(enum_name)
            if code is None:
                continue
            langs: dict[str, str] = {}
            if zh_text:
                langs[default_lang] = zh_text
            for lc, txt in data.tip_extra_cols.get(enum_name, {}).items():
                langs[lc] = txt
            for lc, txt in data.tip_overlay.get(enum_name, {}).items():
                langs[lc] = txt
            if langs:
                by_id[int(code)] = langs

    return sorted(by_id.items(), key=lambda kv: kv[0])


# ---------------------------------------------------------------------------
# Permanent ID ledger persistence
# ---------------------------------------------------------------------------

def _load_ledger(path: Path) -> dict[str, str]:
    if not path.is_file():
        return {}
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except Exception as exc:
        raise LocalizationError(f"无法读取多语言永久 ID 台账 {path}: {exc}") from exc
    if not isinstance(raw, dict) or not isinstance(raw.get("ids"), dict):
        raise LocalizationError(f"多语言永久 ID 台账格式损坏: {path}")
    return {str(k): str(v) for k, v in raw["ids"].items()}


def _save_ledger(path: Path, ids: dict[str, str]) -> None:
    sorted_ids = {k: ids[k] for k in sorted(ids, key=lambda x: int(x))}
    payload = {
        "schema_version": LEDGER_SCHEMA_VERSION,
        "ids": sorted_ids,
    }
    write_file(path, json.dumps(payload, indent=2, ensure_ascii=False) + "\n")
