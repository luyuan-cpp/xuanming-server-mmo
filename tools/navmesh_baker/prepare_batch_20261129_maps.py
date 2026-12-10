#!/usr/bin/env python3
"""校验并烘焙 2026-11-29 批次双节正式地图（2 八景岛 / 11 轩辕坟二层 / 12 荷风水榭 / 13 玄潮泽 / 14 听竹里 / 15 云隐仙府 / 16 宫观阶台 / 22 轩辕坟三层 / 23 北海沙滩 / 24 无名小镇 / 8000 / 8200 / 19000）的服务端严格导航（MSET + FMASK + SHA256）。"""
from __future__ import annotations

import argparse
import base64
import hashlib
import json
from pathlib import Path
import shutil
import subprocess

ROOT = Path(__file__).resolve().parents[2]
NAV_FIELDS = (
    "worldRect",
    "effectiveWorldRect",
    "imageRect",
    "cellSize",
    "walkmaskColumns",
    "walkmaskRows",
    "spawnWorld",
)

BATCH_SPECS = [
    {"key": "island", "sceneId": 2, "revision": "bajing-continuous-20261127-v001", "hasAlpha": False, "cs": 0.25},
    {"key": "xuanyuan-tomb-f1", "sceneId": 10, "revision": "xuanyuan-tomb-f1-hd4x-20261202-v001", "hasAlpha": True, "cs": 0.125},
    {"key": "xuanyuan-tomb-f2", "sceneId": 11, "revision": "xuanyuan-tomb-f2-hd4x-20261202-v002", "hasAlpha": False, "cs": 0.125},
    {"key": "hefeng-water-pavilion", "sceneId": 12, "revision": "hefeng-water-pavilion-20261128-v002", "hasAlpha": False, "cs": 0.125},
    {"key": "xuanchao-marsh", "sceneId": 13, "revision": "xuanchao-marsh-20261128-v001", "hasAlpha": False, "cs": 0.25},
    {"key": "tingzhu-village", "sceneId": 14, "revision": "tingzhu-village-20261128-v001", "hasAlpha": True, "cs": 0.125},
    {"key": "yunyin-estate", "sceneId": 15, "revision": "yunyin-estate-20261128-v001", "hasAlpha": True, "cs": 0.125},
    {"key": "palace-gallery", "sceneId": 16, "revision": "palace-gallery-hd4-20261202-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "xuanyuan-tomb-f3", "sceneId": 22, "revision": "xuanyuan-tomb-f3-hd4x-20261202-v004", "hasAlpha": True, "cs": 0.125},
    {"key": "beihai-beach", "sceneId": 23, "revision": "beihai-beach-hd4x-20261202-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "wuming-town", "sceneId": 24, "revision": "wuming-town-1to1-20261204", "hasAlpha": False, "cs": 0.125},
    {"key": "map08000", "sceneId": 8000, "revision": "pc08000-taiji-hd4x-20261202", "hasAlpha": False, "cs": 0.125},
    {"key": "map08200", "sceneId": 8200, "revision": "pc08200-hd4x-20261202", "hasAlpha": True, "cs": 0.0625},
    {"key": "map19000", "sceneId": 19000, "revision": "pc19000-hd4x-20261202-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "village", "sceneId": 3, "revision": "yuexi-hd8x-20261128-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "taoliu-forest", "sceneId": 25, "revision": "taoliu-forest-hd4x-20261202", "hasAlpha": False, "cs": 0.125},
    {"key": "map01007", "sceneId": 1007, "revision": "pc01007-hd8x-2048-20261202", "hasAlpha": False, "cs": 0.125},
    {"key": "map09000", "sceneId": 9000, "revision": "pc09000-shoreline-v006-runtime2048-20261204", "hasAlpha": False, "cs": 0.5},
    {"key": "map15000", "sceneId": 15000, "revision": "pc15000-spring-393-7680x9192-20261202", "hasAlpha": True, "cs": 0.125, "appearances": ("spring",)},
    {"key": "map23007", "sceneId": 23007, "revision": "pc23007-hd4x-v003-495-492", "hasAlpha": False, "cs": 0.0625},
    {"key": "yunqi-island", "sceneId": 26, "revision": "yunqi-island-hd8x-20261127", "hasAlpha": False, "cs": 0.125},
    {"key": "main", "sceneId": 1, "revision": "rebuild-20261204-hd4x-pure-q", "hasAlpha": False, "cs": 0.125},
    {"key": "map02000", "sceneId": 2000, "revision": "map09-02000-1to1-20261204", "hasAlpha": False, "cs": 0.125},
    {"key": "map04000", "sceneId": 4000, "revision": "pc04000-hd4x-20261202-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "map06000", "sceneId": 6000, "revision": "pc06000-lindi-hd4x-nearfix-20261205", "hasAlpha": False, "cs": 0.125},
    {"key": "map11005", "sceneId": 11005, "revision": "pc11005-full-density-20261204-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "map24000", "sceneId": 24000, "revision": "festival24000hd4xnf1s499m496", "hasAlpha": False, "cs": 0.0625},
    {"key": "taixuan-temple", "sceneId": 27, "revision": "taixuan-temple-dual-20261127-v001", "hasAlpha": True, "cs": 0.125},
    {"key": "map60000", "sceneId": 60000, "revision": "pc60000-double-halls-hd4x-close-detail-20261204", "hasAlpha": False, "cs": 0.0625},
    {"key": "map23000", "sceneId": 23000, "revision": "pc23000-hd-20261202-v003", "hasAlpha": False, "cs": 0.125},
    {"key": "map11000", "sceneId": 11000, "revision": "map03-festivals-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "wulong-cavern", "sceneId": 28, "revision": "map20-wulong-hd-20261202-v003", "hasAlpha": False, "cs": 0.0625},
    {"key": "map01000", "sceneId": 1000, "revision": "pc01000-lowland-near-detail-v2-20261204", "hasAlpha": False, "cs": 0.0625},
    {"key": "map50001", "sceneId": 50001, "revision": "pc50001-spring-hd4x-20261204-v004", "hasAlpha": False, "cs": 0.125, "appearances": ("spring",)},
    {"key": "fenghuang-mountain", "sceneId": 29, "revision": "map04-fenghuang-hd8000-20261128", "hasAlpha": False, "cs": 0.125},
    {"key": "map40140", "sceneId": 40140, "revision": "pc40140-hd4x-20261202", "hasAlpha": False, "cs": 0.125},
    {"key": "map14-courtyard", "sceneId": 30, "revision": "pc08000-map14-courtyard-hd-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "dieyun-pass", "sceneId": 31, "revision": "dieyun-pass-hd4x-20261203", "hasAlpha": True, "cs": 0.125},
    {"key": "luting-ferry", "sceneId": 32, "revision": "luting-ferry-v003-20261204", "hasAlpha": False, "cs": 0.125},
    {"key": "chitao-market", "sceneId": 33, "revision": "chitao-market-hd4x-20261204", "hasAlpha": True, "cs": 0.125},
    {"key": "map03000", "sceneId": 3000, "revision": "pc03000-festivals-hd8-20261205-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "map07000", "sceneId": 7000, "revision": "pc07000-hd4x-20261202", "hasAlpha": False, "cs": 0.125},
    {"key": "map07001", "sceneId": 7001, "revision": "pc07001-festivals-20261123-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "map08001", "sceneId": 8001, "revision": "pc08001-hd4x-20261124-v001", "hasAlpha": True, "cs": 0.125},
    {"key": "map33009", "sceneId": 33009, "revision": "pc33009-festivals-20261123-v001", "hasAlpha": True, "cs": 0.125},
    {"key": "map41081", "sceneId": 41081, "revision": "pc41081-festivals-20261123-v001", "hasAlpha": False, "cs": 0.125},
    {"key": "waterfall-town", "sceneId": 34, "revision": "pc01000-map01-native-20261204", "hasAlpha": False, "cs": 0.125},
    {"key": "windmoon-garden", "sceneId": 35, "revision": "pc07000-spring-255-20261203-v001", "hasAlpha": False, "cs": 0.0625, "appearances": ("spring",)},
]


def require(condition, message):
    if not condition:
        raise ValueError(message)


def sha_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha_file(path: Path) -> str:
    return sha_bytes(path.read_bytes())


def read_json(path: Path) -> dict:
    return json.loads(path.read_bytes().decode("utf-8-sig"))


def csv(values) -> str:
    return ",".join(str(v) for v in values)


def vec(point: dict) -> list[float]:
    return [point[axis] for axis in ("x", "y", "z")]


def rect(value: dict) -> list[float]:
    return [value[field] for field in ("x", "y", "width", "height")]


def check_client_source(client: Path, spec: dict, appearance: str):
    key, scene_id, revision, has_alpha = spec["key"], spec["sceneId"], spec["revision"], spec["hasAlpha"]
    resources = client / "Assets/Resources"
    catalog = read_json(resources / "World/QdaoMaps20261102/catalog.json")
    entry = next((m for m in catalog["maps"] if m["sceneId"] == scene_id and m["key"] == key), None)
    require(entry is not None and entry["revision"] == revision, f"Client {key} scene {scene_id} revision mismatch")
    require(entry.get("clientOnly") is False, f"Client {key} catalog entry must have clientOnly=false")
    ap = next((a for a in entry["appearances"] if a["id"] == appearance), None)
    require(ap is not None, f"Missing client appearance {key}/{appearance}")
    folder = (resources / ap["resourceRoot"]).resolve()
    require(folder.is_relative_to(resources.resolve()), "Client asset path escapes Assets/Resources")
    source = read_json(folder / "source.json")
    require(
        source["schemaVersion"] == 2
        and source["key"] == key
        and source["sceneId"] == scene_id
        and source["revision"] == revision
        and source["appearance"] == appearance
        and source["resourceRoot"] == ap["resourceRoot"]
        and source["layoutSha256"] == ap["layoutSha256"]
        and bool(source.get("hasAlpha", False)) is has_alpha
        and source.get("clientOnly") is False
        and source.get("authoritativeServerRegistered") is True,
        f"Client source identity mismatch: {key}/{appearance}",
    )
    for name, field in (("layout.png", "layoutSha256"), ("walkmask.txt", "walkmaskSha256"), ("navigation.json", "navigationSha256")):
        require(sha_file(folder / name) == source[field], f"Client digest mismatch: {key}/{appearance}/{name}")
    plan = (client / source["navigationPlanPath"]).resolve()
    require(plan.is_relative_to(client.resolve()) and sha_file(plan) == source["navigationPlanSha256"], f"Navigation plan digest mismatch: {key}")
    packed = base64.b64decode((folder / "walkmask.txt").read_bytes().strip(), validate=True)
    total = source["walkmaskColumns"] * source["walkmaskRows"]
    require(
        sha_bytes(packed) == source["walkmaskPackedSha256"]
        and len(packed) == (total + 7) // 8
        and (total % 8 == 0 or not (packed[-1] & ((1 << (8 - total % 8)) - 1))),
        f"Client packed walkmask mismatch: {key}",
    )
    nav = read_json(folder / "navigation.json")
    nav_plan_sha = nav.get("navigationPlanSha256") or nav.get("planSha256")
    require(
        all(nav["source"][f] == source[f] for f in NAV_FIELDS)
        and nav_plan_sha == source["navigationPlanSha256"]
        and nav["stats"]["maskSha256"] == source["walkmaskPackedSha256"]
        and sum(b.bit_count() for b in packed) == nav["stats"]["walkableCells"],
        f"Client navigation review mismatch: {key}",
    )
    return folder, source, nav


def install_one(client: Path, baker: Path, spec: dict, repo: Path = ROOT) -> dict:
    key, scene_id, revision, cell_cs = spec["key"], spec["sceneId"], spec["revision"], spec["cs"]
    appearances = spec.get("appearances", ("spring", "mid-autumn"))
    nav_rel = Path(f"data/scene_nav_bin/current_maps/{key}/{revision}/scene.bin")
    spring_folder, spring_src, spring_nav = check_client_source(client, spec, "spring")
    autumn_folder = None
    if "mid-autumn" in appearances:
        autumn_folder, autumn_src, _ = check_client_source(client, spec, "mid-autumn")
        for field in (*NAV_FIELDS, "walkmaskSha256", "walkmaskPackedSha256", "navigationSha256", "navigationPlanSha256"):
            require(spring_src[field] == autumn_src[field], f"Festival navigation mismatch ({key}): {field}")

    destination = repo / nav_rel.parent
    destination.mkdir(parents=True, exist_ok=True)
    for name in ("source.json", "walkmask.txt", "navigation.json"):
        shutil.copy2(spring_folder / name, destination / name)

    scene_bin = destination / nav_rel.name
    columns, rows = spring_src["walkmaskColumns"], spring_src["walkmaskRows"]
    world = rect(spring_src["worldRect"])
    effective = rect(spring_src["effectiveWorldRect"])
    spawn = vec(spring_src["spawnWorld"])
    stats = spring_nav["stats"]
    command = [
        str(baker),
        "--mask-base64", str(destination / "walkmask.txt"),
        "--mask-grid", csv([columns, rows, spring_src["cellSize"], *world]),
        "--effective-rect", csv(effective),
        "--cs", str(cell_cs),
        "--min-region-area", "0",
        "--probe", csv(spawn),
    ]
    for name, record in stats["landmarks"].items():
        if name != "spawn":
            command.extend(["--probe", csv(vec(record["world"]))])
    command.extend(["--out", str(scene_bin)])

    result = subprocess.run(command, capture_output=True, text=True, encoding="utf-8", timeout=300)
    output = result.stdout + result.stderr
    require(result.returncode == 0, f"navmesh_baker failed for {key} ({result.returncode}):\n{output}")
    expected_cells = f"mask cells checked={columns * rows} mismatches=0"
    expected_conn = (
        f"mask connectivity components={stats['componentCount']} "
        f"reachable_cells={stats['walkableCells']} cross_component_bridges=0"
    )
    require(expected_cells in output and expected_conn in output, f"Baker contract check missing for {key}:\n{output}")

    nav_sha = sha_file(scene_bin)
    mask_sha = sha_file(destination / "scene.bin.mask")
    (destination / "scene.bin.sha256").write_bytes(f"{nav_sha}\n{mask_sha}\n".encode("ascii"))

    receipt = {
        "schemaVersion": 1,
        "key": key,
        "sceneId": scene_id,
        "revision": revision,
        "navPath": nav_rel.as_posix(),
        "springSourceSha256": sha_file(spring_folder / "source.json"),
        "midAutumnSourceSha256": sha_file(autumn_folder / "source.json") if autumn_folder else None,
        "walkmaskPackedSha256": spring_src["walkmaskPackedSha256"],
        "navSha256": nav_sha,
        "maskSha256": mask_sha,
        "navBytes": scene_bin.stat().st_size,
        "maskBytes": (destination / "scene.bin.mask").stat().st_size,
        "bakeCellSize": cell_cs,
        "walkmaskColumns": columns,
        "walkmaskRows": rows,
        "walkableCells": stats["walkableCells"],
        "componentCount": stats["componentCount"],
        "probedLandmarks": len(stats["landmarks"]),
        "spawnUnity": spring_src["spawnWorld"],
        "spawnServer": {"x": spawn[2], "y": spawn[0], "z": spawn[1]},
        "bakerSummary": [line for line in output.splitlines() if line.strip()],
    }
    (destination / "import-receipt.json").write_text(
        json.dumps(receipt, ensure_ascii=False, indent=2) + "\n", encoding="utf-8", newline="\n"
    )
    return receipt


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--client-root", type=Path, default=ROOT.parent / "mmorpg-client")
    parser.add_argument("--baker", type=Path, default=ROOT / "tools/navmesh_baker/build/Release/navmesh_baker.exe")
    parser.add_argument("--only", nargs="*", help="Optional map keys to bake")
    args = parser.parse_args()
    receipts = []
    for spec in BATCH_SPECS:
        if args.only and spec["key"] not in args.only:
            continue
        r = install_one(args.client_root.resolve(), args.baker.resolve(), spec, ROOT)
        receipts.append({k: v for k, v in r.items() if k != "bakerSummary"})
        print(
            f"Baked {spec['key']} (scene {spec['sceneId']}): navBytes={r['navBytes']} maskBytes={r['maskBytes']} "
            f"navSha={r['navSha256'][:12]} maskSha={r['maskSha256'][:12]} landmarks={r['probedLandmarks']}",
            flush=True,
        )
    print(json.dumps(receipts, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
