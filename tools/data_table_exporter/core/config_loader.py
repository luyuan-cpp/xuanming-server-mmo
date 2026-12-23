"""Configuration loader.

Reads ``exporter_config.yaml`` and resolves all paths relative to the config
file's directory so that every other module receives absolute ``Path`` objects.
"""

from __future__ import annotations

import logging
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import yaml

logger = logging.getLogger(__name__)


@dataclass
class LangConfig:
    """Per-language generation settings."""
    enabled: bool = False
    code_dir: Path = field(default_factory=Path)
    proto_output_dir: Path = field(default_factory=Path)
    proto_import_path: str = ""
    constants_dir: Path = field(default_factory=Path)
    table_id_dir: Path = field(default_factory=Path)
    bit_index_dir: Path = field(default_factory=Path)
    package: str = ""
    deploy: list[dict[str, Path]] = field(default_factory=list)
    grpc_service_scan_dir: Path = field(default_factory=Path)
    grpc_deploy_base: Path = field(default_factory=Path)


@dataclass
class LocalizationLanguageConfig:
    """Single UI localization language entry."""
    code: str = ""
    display_name: str = ""


@dataclass
class LocalizationConfig:
    """Localization export settings (UI + Server + Tip + Table translations -> per-language .pb)."""
    enabled: bool = False
    source_dir: Path = field(default_factory=Path)
    tip_overlay_file: Path = field(default_factory=Path)
    table_overlay_file: Path = field(default_factory=Path)
    data_begin_row: int = 3
    default_language: str = "zh_cn"
    languages: list[LocalizationLanguageConfig] = field(default_factory=list)
    proto_dir: Path = field(default_factory=Path)
    proto_python_output_dir: Path = field(default_factory=Path)
    csharp_code_dir: Path = field(default_factory=Path)
    csharp_namespace: str = "MmorpgClient.Localization"
    go_server_code_dir: Path = field(default_factory=Path)
    cpp_server_code_dir: Path = field(default_factory=Path)
    java_server_code_dir: Path = field(default_factory=Path)
    client_binary_dir: Path = field(default_factory=Path)
    deploy: list[dict[str, Path]] = field(default_factory=list)


@dataclass
class ExporterConfig:
    """Typed representation of *exporter_config.yaml*."""

    # Excel
    data_dir: Path = field(default_factory=Path)
    operator_file: Path = field(default_factory=Path)
    tip_file: Path = field(default_factory=Path)
    data_begin_row: int = 7
    metadata_rows: dict[str, int] = field(default_factory=dict)
    server_owner_types: list[str] = field(default_factory=lambda: ["server", "common"])
    client_owner_types: list[str] = field(default_factory=lambda: ["client", "common"])
    # 权威 schema 目录。某张表在这里有 <sheet>_table.proto 就走 schema-first,
    # 没有就退回读 xlsx 第 2~5 行的旧路。缺省 <data_dir>/schema。
    schema_dir: Path = field(default_factory=Path)

    # Output
    generated_dir: Path = field(default_factory=Path)
    json_dir: Path = field(default_factory=Path)
    binary_dir: Path = field(default_factory=Path)
    client_binary_dir: Path = field(default_factory=Path)
    proto_dir: Path = field(default_factory=Path)
    proto_python_output_dir: Path = field(default_factory=Path)
    state_dir: Path = field(default_factory=Path)
    # 导表收尾重写其中的配置表索引块;None 不重写(沙盒导表与测试的配置里没有这一项,保持对仓库只读)。
    schema_index_file: Path | None = None

    # Protoc
    protoc_command: str = "protoc"
    protoc_extra_includes: list[Path] = field(default_factory=list)

    # Languages
    cpp: LangConfig = field(default_factory=LangConfig)
    go: LangConfig = field(default_factory=LangConfig)
    java: LangConfig = field(default_factory=LangConfig)
    # 客户端与脚本侧。加一门语言只要:这里加一个字段 + yaml 加一节 +
    # type_mapping 加映射 + templates 加模板 + config_gen 加一个 _gen_all_<lang>。
    csharp: LangConfig = field(default_factory=LangConfig)
    python: LangConfig = field(default_factory=LangConfig)
    # UE(Unreal):USTRUCT + 自建 Snapshot 管理器 + FJsonObjectConverter 读 JSON,
    # 不引 protobuf、不依赖编辑器。见 templates/ue_*.j2 的说明。
    ue: LangConfig = field(default_factory=LangConfig)

    # Misc
    localization: LocalizationConfig = field(default_factory=LocalizationConfig)
    constant_tables: list[str] = field(default_factory=list)
    template_dir: Path = field(default_factory=Path)
    config_root: Path = field(default_factory=Path)

    # 位序状态从空初始化的开关。**只能由命令行 --bitindex-bootstrap 打开**,
    # 刻意不放进 yaml:配置文件里一旦写上就等于永久关掉了位序状态的 fail-closed 保护
    # (见 core/generators/bit_index_gen.py 的红线说明)。
    bit_index_bootstrap: bool = False

    # tip 码轴状态从空初始化的开关。和位序状态一样，只允许命令行显式打开；
    # state 是客户端可见 ID 的连续性契约，文件漏检出时不能静默重新发号。
    tip_axis_bootstrap: bool = False


def _resolve(base: Path, raw: Any) -> Path:
    if raw is None:
        return Path()
    return (base / str(raw)).resolve()


def _build_lang(base: Path, raw: dict) -> LangConfig:
    deploy_list = []
    for item in raw.get("deploy", []):
        deploy_list.append({
            "src": _resolve(base, item.get("src")),
            "dst": _resolve(base, item.get("dst")),
        })
    return LangConfig(
        enabled=raw.get("enabled", False),
        code_dir=_resolve(base, raw.get("code_dir")),
        proto_output_dir=_resolve(base, raw.get("proto_output_dir")),
        proto_import_path=raw.get("proto_import_path", ""),
        constants_dir=_resolve(base, raw.get("constants_dir")),
        table_id_dir=_resolve(base, raw.get("table_id_dir")),
        bit_index_dir=_resolve(base, raw.get("bit_index_dir")),
        package=raw.get("package", ""),
        deploy=deploy_list,
        grpc_service_scan_dir=_resolve(base, raw.get("grpc_service_scan_dir")),
        grpc_deploy_base=_resolve(base, raw.get("grpc_deploy_base")),
    )


def _build_localization(base: Path, raw: dict) -> LocalizationConfig:
    if not raw:
        return LocalizationConfig()
    langs = [
        LocalizationLanguageConfig(
            code=str(item.get("code", "")).strip().lower(),
            display_name=str(item.get("display_name", "")).strip(),
        )
        for item in raw.get("languages", [])
        if isinstance(item, dict)
    ]
    deploy_list = [
        {
            "src": _resolve(base, item.get("src")),
            "dst": _resolve(base, item.get("dst")),
        }
        for item in raw.get("deploy", [])
        if isinstance(item, dict)
    ]
    return LocalizationConfig(
        enabled=bool(raw.get("enabled", False)),
        source_dir=_resolve(base, raw.get("source_dir")),
        tip_overlay_file=_resolve(base, raw.get("tip_overlay_file")),
        table_overlay_file=_resolve(base, raw.get("table_overlay_file")),
        data_begin_row=int(raw.get("data_begin_row", 3)),
        default_language=str(raw.get("default_language", "zh_cn")).strip().lower(),
        languages=langs,
        proto_dir=_resolve(base, raw.get("proto_dir")),
        proto_python_output_dir=_resolve(base, raw.get("proto_python_output_dir")),
        csharp_code_dir=_resolve(base, raw.get("csharp_code_dir")),
        csharp_namespace=str(raw.get("csharp_namespace", "MmorpgClient.Localization")).strip(),
        go_server_code_dir=_resolve(base, raw.get("go_server_code_dir")),
        cpp_server_code_dir=_resolve(base, raw.get("cpp_server_code_dir")),
        java_server_code_dir=_resolve(base, raw.get("java_server_code_dir")),
        client_binary_dir=_resolve(base, raw.get("client_binary_dir")),
        deploy=deploy_list,
    )


def load_config(config_path: str | Path | None = None) -> ExporterConfig:
    """Load and resolve the YAML configuration file."""
    if config_path is None:
        config_path = Path(__file__).resolve().parent.parent / "exporter_config.yaml"
    config_path = Path(config_path).resolve()
    base = config_path.parent

    with open(config_path, "r", encoding="utf-8") as f:
        raw = yaml.safe_load(f)

    excel = raw.get("excel", {})
    output = raw.get("output", {})
    protoc = raw.get("protoc", {})
    langs = raw.get("languages", {})

    cfg = ExporterConfig(
        data_dir=_resolve(base, excel.get("data_dir")),
        operator_file=_resolve(base, excel.get("operator_file")),
        tip_file=_resolve(base, excel.get("tip_file")),
        data_begin_row=excel.get("data_begin_row", 7),
        metadata_rows=excel.get("metadata_rows", {}),
        server_owner_types=excel.get("server_owner_types", ["server", "common"]),
        client_owner_types=excel.get("client_owner_types", ["client", "common"]),
        schema_dir=_resolve(base, excel.get("schema_dir"))
        if excel.get("schema_dir")
        else _resolve(base, excel.get("data_dir")) / "schema",

        generated_dir=_resolve(base, output.get("generated_dir")),
        json_dir=_resolve(base, output.get("json_dir")),
        binary_dir=_resolve(base, output.get("binary_dir", output.get("json_dir", ""))),
        client_binary_dir=_resolve(base, output.get("client_binary_dir")),
        proto_dir=_resolve(base, output.get("proto_dir")),
        proto_python_output_dir=_resolve(base, output.get("proto_python_output_dir", "../../generated/code/proto/python")),
        state_dir=_resolve(base, output.get("state_dir")),
        schema_index_file=_resolve(base, output["schema_index_file"]) if output.get("schema_index_file") else None,

        protoc_command=protoc.get("command", "protoc"),
        protoc_extra_includes=[_resolve(base, p) for p in protoc.get("extra_includes", [])],

        cpp=_build_lang(base, langs.get("cpp", {})),
        go=_build_lang(base, langs.get("go", {})),
        java=_build_lang(base, langs.get("java", {})),
        csharp=_build_lang(base, langs.get("csharp", {})),
        python=_build_lang(base, langs.get("python", {})),
        ue=_build_lang(base, langs.get("ue", {})),

        localization=_build_localization(base, raw.get("localization", {})),
        constant_tables=raw.get("constant_tables", []),
        template_dir=(base / "templates").resolve(),
        config_root=base,
    )
    logger.info("Config loaded from %s", config_path)
    return cfg
