"""Main orchestrator — coordinates the full export pipeline."""

from __future__ import annotations

import logging
from pathlib import Path
import sys

import argparse

from core.config_loader import ExporterConfig, LangConfig, load_config
from core.table_source import TableSourceError, read_all_tables
from core.file_utils import ensure_dirs, md5_copy, report_orphans
from core.foreign_key import ForeignKeyReport, validate_foreign_keys
from core.manifest import generate_manifest
from core.permanent_ids import PermanentIdsReport, record_permanent_ids, validate_permanent_ids
from core.primary_key import PrimaryKeyReport, validate_primary_keys
from core.generators.bit_index_gen import BitIndexStateError, generate_bit_indexes
from core.generators.comp_gen import generate_comp_headers
from core.generators.config_gen import generate_config_classes
from core.generators.constants_gen import generate_constants
from core.generators.enum_gen import (
    generate_operator_enums,
    generate_tip_enums,
    validate_tip_references,
)
from core.generators.json_gen import generate_json
from core.generators.localization_gen import (
    LocalizationError,
    generate_localization,
    validate_localization,
)
from core.generators.binary_gen import generate_binary, generate_client_binary
from core.generators.proto_gen import (
    ProtoCompileError,
    compile_proto_cpp,
    compile_proto_csharp,
    compile_proto_go,
    compile_proto_java,
    compile_proto_python,
    generate_proto_files,
)
from core.generators.schema_index_gen import SchemaIndexError, generate_schema_index
from core.generators.table_id_gen import generate_table_ids
from core.schema import TableSchema
from core.table_text_coverage import find_untranslated_cells

logger: logging.Logger = logging.getLogger(__name__)


class DeployError(RuntimeError):
    """至少一个部署目标未更新；调用方必须以失败退出。"""


class GeneratedOutputError(RuntimeError):
    """生成源目录与当前表集不一致；不得部署混合世代产物。"""


# ---------------------------------------------------------------------------
# Pipeline
# ---------------------------------------------------------------------------

def run(cfg: ExporterConfig) -> None:
    """Execute the full export pipeline."""
    logger.info("===== Data Table Exporter: START =====")
    _ensure_output_dirs(cfg)

    # Read schemas once — every generator receives this list.
    tables: list[TableSchema] = read_all_tables(cfg)
    logger.info("Read %d table schema(s)", len(tables))

    # 外键校验必须跑在所有生成之前:失配一律**产出不落盘**,
    # 否则一批带坏引用的表会先覆盖掉上一批好产物,再让人去查运行时的空指针。
    report: ForeignKeyReport = validate_foreign_keys(tables, cfg)
    for msg in report.warnings:
        logger.warning("FK: %s", msg)
    if not report.ok:
        for msg in report.errors:
            logger.error("FK: %s", msg)
        logger.error("Foreign-key validation failed: %d errors; export aborted and outputs were not written", len(report.errors))
        sys.exit(1)

    # 普通表里也可能直接存 Tip ID（状态许可矩阵就是实消费点）。旧轴重排后若
    # 这些数字没迁，编译仍会绿但运行时会返回 unknown。必须和 FK 一样在任何
    # 生成前 fail-closed。
    validate_tip_references(tables, cfg)

    # 主键重复从前是静默丢索引(FindById 只拿到其中一行、Count 少算、零报错)。
    # 现在:主键列写了 (cfg_multi) 才允许重复,否则整批不产出。
    pk: PrimaryKeyReport = validate_primary_keys(tables, cfg)
    if not pk.ok:
        for msg in pk.errors:
            logger.error("Primary key: %s", msg)
        logger.error("Primary-key validation failed: %d errors; export aborted and outputs were not written", len(pk.errors))
        sys.exit(1)

    # 声明了 (cfg_ids_permanent) 的表:台账里的行 id 不许从表里消失(core/permanent_ids.py 的说明)。
    # 与外键、主键同一位置,失败一律整批不产出;台账在生成阶段才追加。
    permanent: PermanentIdsReport = validate_permanent_ids(tables, cfg)
    if not permanent.ok:
        for msg in permanent.errors:
            logger.error("Permanent row ids: %s", msg)
        logger.error("Permanent row-id validation failed: %d errors; export aborted and outputs were not written",
                     len(permanent.errors))
        sys.exit(1)

    # 多语言源表校验同样必须在任何产物落盘前执行（永久 ID 台账、占位符一致性、合规禁词）。
    localization_data = validate_localization(cfg)

    # 客户端可见的表文字要在 TableText.xlsx 有译文。以前只有 CI 查,main 在 12-16~12-17 因此连红 7 次。
    if localization_data is not None:
        untranslated = find_untranslated_cells(cfg, tables, localization_data.table_entries)
        if untranslated:
            for msg in untranslated:
                logger.error("Table text: %s", msg)
            logger.error("Table text coverage failed: %d problems; export aborted and outputs were not written "
                         "(how to fix: header of tools/check_table_text_coverage.py)", len(untranslated))
            sys.exit(1)

    # Generate
    generate_json(cfg, tables)
    generate_proto_files(cfg, tables)
    generate_operator_enums(cfg)
    generate_tip_enums(cfg)
    compile_proto_cpp(cfg)
    compile_proto_go(cfg)
    compile_proto_java(cfg)
    compile_proto_csharp(cfg)
    compile_proto_python(cfg)
    generate_binary(cfg, tables)
    generate_client_binary(cfg, tables)
    generate_config_classes(cfg, tables)
    generate_comp_headers(cfg, tables)
    _validate_java_code_outputs(cfg, tables)
    generate_table_ids(cfg, tables)
    generate_constants(cfg, tables)
    generate_bit_indexes(cfg, tables)
    generate_localization(cfg, localization_data)
    record_permanent_ids(tables, cfg)

    # 批次清单必须在所有表数据产物写完之后生成——它记的是产物 sha256,早一步就对不上。
    generate_manifest(cfg, tables)

    # data/AGENTS.md 的配置表索引也由表与 schema 推出。以前要人另跑工具,忘了就让 main 的导表器 CI 红。
    generate_schema_index(cfg)

    # Deploy
    _deploy(cfg)
    logger.info("===== Data Table Exporter: DONE =====")


def run_localization_only(cfg: ExporterConfig) -> None:
    """只校验、生成并部署多语言文本产物（跳过普通 84 张业务表与服务代码生成）。"""
    logger.info("===== Data Table Exporter (Localization Only): START =====")
    localization_data = validate_localization(cfg)
    if localization_data is None:
        logger.warning("Localization export is disabled or source_dir missing; nothing to do.")
        return
    generate_localization(cfg, localization_data)
    if cfg.localization.deploy:
        logger.info("--- Deploying localization outputs ---")
        tasks = [
            (d["src"], d["dst"])
            for d in cfg.localization.deploy
            if Path(d["src"]).exists()
        ]
        _execute_deploy_tasks(tasks)
    logger.info("===== Data Table Exporter (Localization Only): DONE =====")


# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

def _ensure_output_dirs(cfg: ExporterConfig) -> None:
    dirs: list[Path] = [cfg.json_dir, cfg.binary_dir, cfg.client_binary_dir, cfg.proto_dir, cfg.proto_python_output_dir, cfg.state_dir]
    for lang in (cfg.cpp, cfg.go, cfg.java, cfg.csharp, cfg.python, cfg.ue):
        if lang.enabled:
            dirs.extend([
                lang.code_dir, lang.proto_output_dir,
                lang.constants_dir, lang.table_id_dir, lang.bit_index_dir,
            ])
    ensure_dirs(*[d for d in dirs if d and str(d)])


def _validate_java_code_outputs(cfg: ExporterConfig, tables: list[TableSchema]) -> None:
    """校验 Java 表管理器/组件源目录没有已下线表的陈旧类。

    部署闸门只能比较「源目录并集」与目标目录。如果生成源本身就残留
    旧文件，它会被误当成当前产物再次部署。这里用当前 TableSchema
    推导出直接由 config/comp generator 拥有的完整文件集。
    """
    if not cfg.java.enabled:
        return

    expected = {"TableLoader.java"}
    for table in tables:
        expected.add(f"{table.name}TableManager.java")
        if table.has_foreign_keys:
            expected.add(f"{table.name}TableForeignKeys.java")
        if table.scalar_comp_columns or table.repeated_comp_arrays:
            expected.add(f"{table.name}TableComp.java")

    existing = {
        path.name
        for path in cfg.java.code_dir.glob("*.java")
        if path.is_file()
    }
    unexpected = sorted(existing - expected)
    missing = sorted(expected - existing)
    if unexpected or missing:
        details: list[str] = []
        details.extend(f"陈旧: {name}" for name in unexpected)
        details.extend(f"缺失: {name}" for name in missing)
        raise GeneratedOutputError(
            "Java 表代码生成源目录与当前表集不一致；"
            "请审计并清理后重跑:\n  " + "\n  ".join(details)
        )


def _deploy(cfg: ExporterConfig) -> None:
    """Copy generated outputs to final destinations (MD5-checked)."""
    logger.info("--- Deploying outputs ---")
    tasks: list[tuple] = []

    if cfg.cpp.enabled:
        tasks.extend((d["src"], d["dst"]) for d in cfg.cpp.deploy)

    if cfg.go.enabled:
        if cfg.go.deploy:
            tasks.extend((d["src"], d["dst"]) for d in cfg.go.deploy)
        else:
            scan: Path = cfg.go.grpc_service_scan_dir
            base: Path = cfg.go.grpc_deploy_base
            if scan.exists() and scan.is_dir():
                for svc in scan.iterdir():
                    if svc.is_dir():
                        tasks.append((cfg.go.code_dir.parent, base / svc.name / "generated"))

    if cfg.java.enabled:
        tasks.extend((d["src"], d["dst"]) for d in cfg.java.deploy)

    if cfg.csharp.enabled:
        tasks.extend((d["src"], d["dst"]) for d in cfg.csharp.deploy)

    if cfg.python.enabled:
        tasks.extend((d["src"], d["dst"]) for d in cfg.python.deploy)

    if cfg.ue.enabled:
        tasks.extend((d["src"], d["dst"]) for d in cfg.ue.deploy)

    if cfg.localization.enabled and cfg.localization.deploy:
        tasks.extend(
            (d["src"], d["dst"])
            for d in cfg.localization.deploy
            if Path(d["src"]).exists()
        )

    _execute_deploy_tasks(tasks)


def _execute_deploy_tasks(tasks: list[tuple[Path, Path]]) -> None:
    ok, fail = 0, 0
    # 同一个 dst 可能有多个 src(Java 的代码树与 proto 产物树就部署到同一个包目录),
    # 陈旧判定必须按 dst 归并全部 src 后再做,否则会把另一对的产物全报成陈旧。
    srcs_by_dst: dict[Path, list[Path]] = {}
    for src, dst in tasks:
        try:
            md5_copy(src, dst)
            ok += 1
            srcs_by_dst.setdefault(Path(dst), []).append(Path(src))
        except Exception as exc:
            logger.error("Deploy failed %s -> %s: %s", src, dst, exc)
            fail += 1
    logger.info("Deploy: %d OK, %d failed", ok, fail)

    if fail:
        raise DeployError(f"{fail} 个部署任务失败（{ok} 个成功），拒绝报告导表完成")

    orphans: list[Path] = []
    for dst, srcs in srcs_by_dst.items():
        orphans.extend(report_orphans(srcs, dst))

    # 陈旧产物:md5_copy 只覆盖不删除,布局一变旧文件就永久残留(详见 file_utils.report_orphans)。
    # 目标树可能合法混着手写或并行工作，所以不自动删；但也不能只告警后报 DONE，
    # 否则消费工程会继续编译旧类。审计并删除报告的生成文件后重跑。
    if orphans:
        logger.error(
            "Found %d suspected stale outputs (absent from the source tree but still present in the destination tree); refusing to report export completion. Delete them after confirming they are unused; register handwritten files in _DEPLOY_KEEP in core/file_utils.py:",
            len(orphans),
        )
        for path in orphans:
            logger.error("  Stale output? %s", path)
        raise DeployError(f"发现 {len(orphans)} 个陈旧部署产物，拒绝混合世代输出")


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------

def _parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        prog="data_table_exporter",
        description="Excel config table exporter.",
    )
    parser.add_argument(
        "config", nargs="?", default=None,
        help="path to the config file; defaults to exporter_config.yaml when omitted",
    )
    parser.add_argument(
        "--bitindex-bootstrap", action="store_true",
        help="allow initializing from empty when the bit-index state file is missing; "
             "**use only after confirming the table has never been released**: bit positions index "
             "existing player bitmaps, and reassigning them misaligns every existing player's bitmap",
    )
    parser.add_argument(
        "--tip-axis-bootstrap", action="store_true",
        help="allow initializing from empty when the tip code axis state is missing; "
             "use only after confirming the code axis has never been released, since misuse reassigns client-visible IDs",
    )
    parser.add_argument(
        "--localization-only", action="store_true",
        help="only validate, generate and deploy the localized UI text and Tip language packs; "
             "skip the regular config table export",
    )
    return parser.parse_args(argv)


def main() -> None:
    logging.basicConfig(
        level=logging.INFO,
        format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
    )
    args: argparse.Namespace = _parse_args()
    cfg: ExporterConfig = load_config(args.config)
    cfg.bit_index_bootstrap = args.bitindex_bootstrap
    cfg.tip_axis_bootstrap = args.tip_axis_bootstrap
    try:
        if args.localization_only:
            run_localization_only(cfg)
        else:
            run(cfg)
    except TableSourceError as exc:
        logger.error("Table-source validation failed; export aborted: %s", exc)
        sys.exit(1)
    except BitIndexStateError as exc:
        # 位序状态不可用是"必须人工处理"的错,给一句能照着做的话,不要甩一整屏 traceback。
        logger.error("Bit-index state validation failed; export aborted: %s", exc)
        sys.exit(1)
    except ProtoCompileError as exc:
        logger.error("Proto compilation failed; export aborted: %s", exc)
        sys.exit(1)
    except DeployError as exc:
        logger.error("Deployment failed; export aborted: %s", exc)
        sys.exit(1)
    except GeneratedOutputError as exc:
        logger.error("Generated-output validation failed; export aborted: %s", exc)
        sys.exit(1)
    except LocalizationError as exc:
        logger.error("Localization validation/export failed; export aborted: %s", exc)
        sys.exit(1)
    except SchemaIndexError as exc:
        logger.error("Schema index update failed; export aborted before deployment: %s", exc)
        sys.exit(1)


if __name__ == "__main__":
    main()
