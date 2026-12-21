#!/usr/bin/env python3
"""Regression tests for refresh_partner_health.py (stdlib unittest, no network)."""
from __future__ import annotations

import csv
import hashlib
import io
import json
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import refresh_partner_health as rph  # noqa: E402


def sha(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def write_json(path: Path, payload: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(payload, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


def write_health_csv(path: Path, rows: list[list[object]]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("w", encoding="utf-8", newline="") as handle:
        writer = csv.writer(handle)
        writer.writerow(rph.HEALTH_COLUMNS)
        writer.writerows(rows)


DEFAULT_ROWS = [
    {"y": "2023", "pid": "p-1", "n": "项目1", "g": "安徽组", "s": "销售甲", "amt": 1_500_000.0, "dt": "2023-05-01", "p": "甲公司", "c": "客户一", "m": "李晓东", "lv": "镇星", "prod": ["x"]},
    {"y": "2023", "pid": "p-1", "n": "项目1", "g": "通信组", "s": "销售乙", "amt": 500_000.0, "dt": "2023-05-02", "p": "甲公司", "c": "客户一", "m": "李晓东", "lv": "镇星", "prod": ["x"]},
    {"y": "2024", "pid": "p-2", "n": "项目2", "g": "安徽组", "s": "销售甲", "amt": 2_000_000.0, "dt": "", "p": "甲公司", "c": "客户二", "m": "李晓东", "lv": "镇星", "prod": ["x"]},
    {"y": "2025", "pid": "p-3", "n": "项目3", "g": "安徽组", "s": "销售甲", "amt": 3_000_000.0, "dt": "2025-08-01", "p": "甲公司", "c": "客户二", "m": "吴大俊", "lv": "揽月", "prod": ["x"]},
    {"y": "2026", "pid": "p-4", "n": "项目4", "g": "通信组", "s": "销售乙", "amt": 4_000_000.0, "dt": "2026-01-10", "p": "乙公司", "c": "客户三", "m": "郑珺", "lv": "认证", "prod": ["x"]},
    {"y": "2023", "pid": "p-5", "n": "项目5", "g": "安徽组", "s": "销售甲", "amt": 900_000.0, "dt": "", "p": "未识别伙伴", "c": "未记录客户", "m": "其他", "lv": "注册", "prod": ["x"]},
    {"y": "2026", "pid": "p-6", "n": "项目6", "g": "-", "s": "", "amt": 0.0, "dt": "", "p": "甲公司", "c": "客户一", "m": "", "lv": "注册", "prod": ["x"]},
]


def build_fixture(root: Path, *, data_date: str = "2026-12-18", rows: list[dict] | None = None,
                  published: bool = True, dws_status: str = "SUCCESS") -> dict:
    compact = data_date.replace("-", "")
    mmdd = compact[4:8]
    dashboard = root / "Partner Dashboard"
    step5_out = dashboard / "STEP5_PARTNER_PERSPECTIVE/output"
    step5_data = dashboard / "STEP5_PARTNER_PERSPECTIVE/data/processed/partner_dashboard_data.json"
    step5_out.mkdir(parents=True, exist_ok=True)
    step5_data.parent.mkdir(parents=True, exist_ok=True)
    row_list = DEFAULT_ROWS if rows is None else rows
    data = {
        "meta": {
            "title": "华东战区合作伙伴签单业绩看板",
            "generatedAt": f"{data_date} 17:19",
            "dataDate": data_date,
            "shelfBatch": f"{int(data_date[:4])}年{int(data_date[5:7])}月{int(data_date[8:10])}日",
            "shelfUpdatedAt": f"{data_date}T17:19:00+08:00",
            "rowCount": len(row_list),
        },
        "quality": {},
        "rows": row_list,
        "shelf": {},
    }
    write_json(step5_data, data)
    data_sha = sha(step5_data)
    output_html = step5_out / f"合作伙伴签单业绩看板_{compact}.html"
    output_html.write_text("<html>board1</html>\n", encoding="utf-8")
    output_sha = sha(output_html)
    manifest = step5_out / f"合作伙伴签单业绩看板_{compact}.manifest.json"
    write_json(manifest, {
        "output": str(output_html),
        "output_size_bytes": output_html.stat().st_size,
        "output_sha256": output_sha,
        "data_sha256": data_sha,
        "row_count": len(row_list),
    })

    combined_html = dashboard / f"华东区域销售组伙伴业务看板_{compact}.html"
    combined_html.write_text("<html>combined</html>\n", encoding="utf-8")
    combined_sha = sha(combined_html)
    index_dir = dashboard / "DASHBOARD_INDEX/output"
    combined_manifest = index_dir / f"华东区域销售组伙伴业务看板_{compact}.manifest.json"
    write_json(combined_manifest, {
        "schema": "partner_dashboard_combined/v1",
        "dataDate": data_date,
        "output": str(combined_html),
        "outputSha256": combined_sha,
        "sourceInventory": [
            {"role": "d1_canonical", "path": str(step5_data), "sha256": data_sha},
        ],
        "order": [
            {"position": 1, "id": "board1", "source": str(output_html),
             "sourceManifest": str(manifest), "sourceSha256": output_sha},
        ],
    })
    delivery = index_dir / f"伙伴运营看板-{mmdd}.delivery.json"
    write_json(delivery, {"schema": "partner_operations_distribution/v1", "dataDate": data_date,
                          "sha256": combined_sha, "sendDecision": "SEND_READY"})
    dws = index_dir / f"伙伴运营看板-{mmdd}.dws.json"
    dws_payload = {"schema": "partner_operations_dws_delivery/v1", "dryRun": False,
                   "sha256": combined_sha, "status": dws_status}
    write_json(dws, dws_payload)
    if not published:
        dws.unlink()

    canonical = root / "伙伴签单考核数据/canonical"
    canonical.mkdir(parents=True, exist_ok=True)
    write_json(canonical / "partner_dashboard_data.json", data)
    snapshots = canonical / "snapshots"
    snapshots.mkdir(exist_ok=True)
    write_json(snapshots / f"{int(data_date[:4])}年{int(data_date[5:7])}月{int(data_date[8:10])}日_20261218_171900_partner_dashboard_data.json", data)

    refs = root / "octobus/skills/mobile-partner-intel/references"
    refs.mkdir(parents=True, exist_ok=True)
    write_health_csv(refs / rph.HEALTH_CSV, [
        ["甲公司", "安徽组", "李晓东", 100.0, 100.0, 100.0, 100.0, 4, 2],
        ["乙公司", "通信组", "郑珺", 0.0, 0.0, 0.0, 50.0, 1, 1],
    ])
    level_csv = refs / rph.LEVEL_CSV
    level_csv.write_text("partner,level,quarter,amount\r\n甲公司,镇星级合作伙伴,2026Q1,100.0\r\n", encoding="utf-8")
    scripts = refs.parent / "scripts"
    scripts.mkdir(parents=True, exist_ok=True)
    (scripts / "partner_health.py").write_text(
        "def grade_of(d):\n"
        "    return 'S' if d['by_year'].get(2023, 0) >= 100 else 'C'\n",
        encoding="utf-8",
    )
    paths = rph.RefreshPaths(
        dashboard_root=dashboard,
        skill_references=refs,
        canonical_root=canonical,
        state_root=root / "state",
    )
    return {
        "root": root, "dashboard": dashboard, "canonical": canonical, "refs": refs,
        "scripts": scripts, "paths": paths, "data": data, "data_sha": data_sha,
        "output_sha": output_sha, "combined_sha": combined_sha,
        "manifest": manifest, "combined_manifest": combined_manifest,
        "dws": dws, "delivery": delivery, "level_csv": level_csv,
    }


class RefreshPartnerHealthTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="partner-health-test-")
        self.root = Path(self._tmp.name)
        self.fx = build_fixture(self.root)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def test_happy_path_builds_compatible_csv_meta_and_never_writes_level_progress(self) -> None:
        level_before = self.fx["level_csv"].read_bytes()
        result = rph.apply_refresh(self.fx["paths"])
        self.assertTrue(result["ok"])
        self.assertEqual(result["status"], "ok")
        self.assertTrue(result["changed"])
        csv_bytes = (self.fx["refs"] / rph.HEALTH_CSV).read_bytes()
        rows = list(csv.DictReader(io.StringIO(csv_bytes.decode("utf-8"))))
        self.assertEqual([row["partner"] for row in rows], ["乙公司", "甲公司"])
        jia = next(row for row in rows if row["partner"] == "甲公司")
        self.assertEqual(jia["team"], "安徽组")
        self.assertEqual(jia["pm"], "李晓东")
        self.assertEqual(jia["v23"], "200.0")   # 1.5M + 0.5M rows summed, 万元; split pid deduped for orders
        self.assertEqual(jia["v24"], "200.0")
        self.assertEqual(jia["v25"], "300.0")
        self.assertEqual(jia["v26"], "0.0")
        self.assertEqual(jia["orders"], "3")    # p-1 (split rows), p-2, p-3
        self.assertEqual(jia["custs"], "2")
        yi = next(row for row in rows if row["partner"] == "乙公司")
        self.assertEqual(yi["v26"], "400.0")
        self.assertEqual(yi["orders"], "1")
        self.assertEqual(yi["custs"], "1")
        self.assertNotIn("未识别伙伴", csv_bytes.decode("utf-8"))
        stat = result["stats"]
        self.assertEqual(stat["excludedUnknownRows"], 1)
        self.assertEqual(stat["nonPositiveAmountRows"], 1)
        meta = json.loads((self.fx["refs"] / rph.META_JSON).read_text(encoding="utf-8"))
        self.assertEqual(meta["dataDate"], "2026-12-18")
        self.assertEqual(meta["batchId"], "2026年12月18日")
        self.assertEqual(meta["csv"]["sha256"], result["csvSha256"])
        self.assertEqual(meta["source"]["dataSha256"], self.fx["data_sha"])
        self.assertEqual(meta["levelProgress"]["status"], "blocked_missing_field")
        self.assertEqual(meta["levelProgress"]["requiredField"], "签约日期(day)")
        self.assertEqual(self.fx["level_csv"].read_bytes(), level_before)
        # grade evidence comes from the real consumer module when present
        self.assertEqual(result["change"]["grades"]["after"], {"C": 1, "S": 1})
        self.assertEqual(result["change"]["grades"]["before"], {"C": 1, "S": 1})

    def test_second_run_is_idempotent_noop_without_touching_files(self) -> None:
        first = rph.apply_refresh(self.fx["paths"])
        self.assertEqual(first["status"], "ok")
        csv_path = self.fx["refs"] / rph.HEALTH_CSV
        meta_path = self.fx["refs"] / rph.META_JSON
        before = (sha(csv_path), csv_path.stat().st_mtime_ns, sha(meta_path), meta_path.stat().st_mtime_ns)
        time.sleep(0.01)
        second = rph.apply_refresh(self.fx["paths"])
        self.assertTrue(second["ok"])
        self.assertEqual(second["status"], "noop")
        self.assertFalse(second["changed"])
        after = (sha(csv_path), csv_path.stat().st_mtime_ns, sha(meta_path), meta_path.stat().st_mtime_ns)
        self.assertEqual(before, after)

    def test_current_batch_reports_current_in_check(self) -> None:
        rph.apply_refresh(self.fx["paths"])
        result = rph.evaluate(self.fx["paths"])
        self.assertTrue(result["ok"])
        self.assertEqual(result["status"], "current")
        self.assertTrue(result["unchanged"])

    def test_missing_source_leaves_old_csv_untouched(self) -> None:
        old = (self.fx["refs"] / rph.HEALTH_CSV).read_bytes()
        self.fx["manifest"].unlink()
        with self.assertRaises(rph.RefreshError) as caught:
            rph.apply_refresh(self.fx["paths"])
        self.assertEqual(caught.exception.code, rph.EXIT_SOURCE)
        self.assertEqual((self.fx["refs"] / rph.HEALTH_CSV).read_bytes(), old)

    def test_data_hash_mismatch_fails_closed(self) -> None:
        old = (self.fx["refs"] / rph.HEALTH_CSV).read_bytes()
        manifest = json.loads(self.fx["manifest"].read_text(encoding="utf-8"))
        manifest["data_sha256"] = "0" * 64
        write_json(self.fx["manifest"], manifest)
        with self.assertRaises(rph.RefreshError) as caught:
            rph.apply_refresh(self.fx["paths"])
        self.assertEqual(caught.exception.code, rph.EXIT_SOURCE)
        self.assertEqual((self.fx["refs"] / rph.HEALTH_CSV).read_bytes(), old)

    def test_malformed_manifest_json_fails_closed_without_writing(self) -> None:
        old = (self.fx["refs"] / rph.HEALTH_CSV).read_bytes()
        self.fx["manifest"].write_text("[]\n", encoding="utf-8")
        with self.assertRaises(rph.RefreshError) as caught:
            rph.apply_refresh(self.fx["paths"])
        self.assertEqual(caught.exception.code, rph.EXIT_SOURCE)
        self.assertEqual((self.fx["refs"] / rph.HEALTH_CSV).read_bytes(), old)

    def test_dws_hash_mismatch_fails_closed(self) -> None:
        old = (self.fx["refs"] / rph.HEALTH_CSV).read_bytes()
        dws = json.loads(self.fx["dws"].read_text(encoding="utf-8"))
        dws["sha256"] = "0" * 64
        self.fx["dws"].write_text(json.dumps(dws), encoding="utf-8")
        with self.assertRaises(rph.RefreshError) as caught:
            rph.apply_refresh(self.fx["paths"])
        self.assertEqual(caught.exception.code, rph.EXIT_SOURCE)
        self.assertEqual((self.fx["refs"] / rph.HEALTH_CSV).read_bytes(), old)

    def test_missing_schema_field_is_rejected(self) -> None:
        data_path = self.fx["paths"].dashboard_root / "STEP5_PARTNER_PERSPECTIVE/data/processed/partner_dashboard_data.json"
        data = json.loads(data_path.read_text(encoding="utf-8"))
        del data["rows"][0]["g"]
        write_json(data_path, data)
        # re-point hashes so only the schema check can reject the batch
        manifest = json.loads(self.fx["manifest"].read_text(encoding="utf-8"))
        manifest["data_sha256"] = sha(data_path)
        write_json(self.fx["manifest"], manifest)
        combined = json.loads(self.fx["combined_manifest"].read_text(encoding="utf-8"))
        combined["sourceInventory"][0]["sha256"] = sha(data_path)
        write_json(self.fx["combined_manifest"], combined)
        with self.assertRaises(rph.RefreshError) as caught:
            rph.apply_refresh(self.fx["paths"])
        self.assertEqual(caught.exception.code, rph.EXIT_SOURCE)
        self.assertIn("missing field", caught.exception.message)

    def test_row_count_mismatch_is_rejected(self) -> None:
        manifest = json.loads(self.fx["manifest"].read_text(encoding="utf-8"))
        manifest["row_count"] = 999
        write_json(self.fx["manifest"], manifest)
        with self.assertRaises(rph.RefreshError) as caught:
            rph.apply_refresh(self.fx["paths"])
        self.assertEqual(caught.exception.code, rph.EXIT_SOURCE)
        self.assertIn("row_count", caught.exception.message)

    def test_change_guard_blocks_large_amount_drop_unless_allowed(self) -> None:
        rows = [
            {"y": "2023", "pid": "p-1", "n": "项目1", "g": "安徽组", "s": "销售甲", "amt": 100_000.0,
             "dt": "2023-05-01", "p": "甲公司", "c": "客户一", "m": "李晓东", "lv": "镇星", "prod": ["x"]},
        ]
        fx = build_fixture(self.root / "drop", rows=rows)
        old = (fx["refs"] / rph.HEALTH_CSV).read_bytes()
        result = rph.apply_refresh(fx["paths"])
        self.assertFalse(result["ok"])
        self.assertEqual(result["status"], "blocked")
        self.assertEqual((fx["refs"] / rph.HEALTH_CSV).read_bytes(), old)
        allowed = rph.apply_refresh(fx["paths"], allow_large_change=True)
        self.assertTrue(allowed["ok"])
        self.assertEqual(allowed["status"], "ok")
        self.assertTrue(allowed["guards"]["overridden"])

    def test_date_regression_is_blocked(self) -> None:
        self.fx["refs"].mkdir(parents=True, exist_ok=True)
        write_json(self.fx["refs"] / rph.META_JSON, {
            "schema": "partner_health_data_meta/v1", "dataDate": "2027-01-01",
            "source": {"dataSha256": "old"},
        })
        old = (self.fx["refs"] / rph.HEALTH_CSV).read_bytes()
        result = rph.apply_refresh(self.fx["paths"])
        self.assertFalse(result["ok"])
        self.assertEqual(result["status"], "blocked")
        self.assertTrue(any("regression" in item for item in result["guards"]["failures"]))
        self.assertEqual((self.fx["refs"] / rph.HEALTH_CSV).read_bytes(), old)

    def test_newer_unpublished_batch_falls_back_to_published_snapshot(self) -> None:
        # Publish 2026-12-18 normally via the fixture, then move the live processed
        # JSON to a newer 2026-12-25 batch without a DWS delivery record.
        newer_rows = json.loads(json.dumps(DEFAULT_ROWS))
        newer_rows.append({"y": "2026", "pid": "p-9", "n": "项目9", "g": "安徽组", "s": "销售甲",
                           "amt": 1_000_000.0, "dt": "2026-12-20", "p": "丙公司", "c": "客户九",
                           "m": "安金彪", "lv": "认证", "prod": ["x"]})
        newer_dir = self.fx["dashboard"] / "STEP5_PARTNER_PERSPECTIVE"
        newer_data = newer_dir / "data/processed/partner_dashboard_data.json"
        write_json(newer_data, {"meta": {"dataDate": "2026-12-25", "shelfBatch": "2026年12月25日",
                                          "shelfUpdatedAt": "2026-12-25T17:19:00+08:00"},
                                 "rows": newer_rows})
        newer_out = newer_dir / "output/合作伙伴签单业绩看板_20261225.html"
        newer_out.parent.mkdir(parents=True, exist_ok=True)
        newer_out.write_text("<html>newer</html>\n", encoding="utf-8")
        write_json(newer_dir / "output/合作伙伴签单业绩看板_20261225.manifest.json", {
            "output": str(newer_out), "output_sha256": sha(newer_out),
            "data_sha256": sha(newer_data), "row_count": len(newer_rows),
        })
        result = rph.evaluate(self.fx["paths"])
        self.assertEqual(result["dataDate"], "2026-12-18")
        self.assertEqual(result["diagnostics"]["dataOrigin"], "canonical_snapshot")
        self.assertEqual(len(result["diagnostics"]["newerUnpublished"]), 1)

    def test_rollback_restores_previous_csv_and_meta_state(self) -> None:
        meta_path = self.fx["refs"] / rph.META_JSON
        self.assertFalse(meta_path.exists())
        old_csv = (self.fx["refs"] / rph.HEALTH_CSV).read_bytes()
        first = rph.apply_refresh(self.fx["paths"])
        run_id = first["runId"]
        self.assertTrue((self.fx["refs"] / rph.META_JSON).exists())
        restored = rph.rollback(self.fx["paths"], run_id)
        self.assertTrue(restored["ok"])
        self.assertEqual((self.fx["refs"] / rph.HEALTH_CSV).read_bytes(), old_csv)
        self.assertFalse(meta_path.exists())
        self.assertTrue((self.fx["paths"].state_root / "runs" / run_id / "rollback.json").is_file())

    def test_write_failure_rolls_back_and_preserves_old_csv(self) -> None:
        old_csv = (self.fx["refs"] / rph.HEALTH_CSV).read_bytes()
        real_atomic = rph.atomic_write
        failed = {"done": False}

        def flaky(path: Path, data: bytes, *, mode: int = 0o644) -> None:
            if path.name == rph.HEALTH_CSV and not failed["done"]:
                failed["done"] = True
                raise OSError("disk full")
            real_atomic(path, data, mode=mode)

        with patch.object(rph, "atomic_write", side_effect=flaky):
            with self.assertRaises(rph.RefreshError) as caught:
                rph.apply_refresh(self.fx["paths"])
        self.assertEqual(caught.exception.code, rph.EXIT_WRITE)
        self.assertEqual((self.fx["refs"] / rph.HEALTH_CSV).read_bytes(), old_csv)
        self.assertFalse((self.fx["refs"] / rph.META_JSON).exists())
        run_dirs = list((self.fx["paths"].state_root / "runs").glob("*"))
        self.assertEqual(len(run_dirs), 1)
        before = json.loads((run_dirs[0] / "before.json").read_text(encoding="utf-8"))
        self.assertEqual(before[rph.HEALTH_CSV]["sha256"], hashlib.sha256(old_csv).hexdigest())
        self.assertTrue((run_dirs[0] / "backup" / f"{rph.HEALTH_CSV}.bak").is_file())

    def test_rollback_rejects_traversal_run_ids(self) -> None:
        with self.assertRaises(rph.RefreshError) as caught:
            rph.rollback(self.fx["paths"], "../escape")
        self.assertEqual(caught.exception.code, rph.EXIT_USAGE)

    def test_concurrent_refreshes_are_serialized_and_corruption_free(self) -> None:
        # Make the first writer hold the lock long enough for the second to queue.
        script = str(HERE / "refresh_partner_health.py")
        args = [
            sys.executable, script, "refresh", "--json",
            "--dashboard-root", str(self.fx["dashboard"]),
            "--skill-references", str(self.fx["refs"]),
            "--canonical-root", str(self.fx["canonical"]),
            "--state-root", str(self.fx["paths"].state_root),
            "--lock-timeout", "10",
        ]
        first = subprocess.Popen(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        second = subprocess.Popen(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        out1, err1 = first.communicate(timeout=30)
        out2, err2 = second.communicate(timeout=30)
        self.assertEqual(first.returncode, 0, err1 + out1)
        self.assertEqual(second.returncode, 0, err2 + out2)
        statuses = sorted([json.loads(out1)["status"], json.loads(out2)["status"]])
        self.assertEqual(statuses, ["noop", "ok"])
        rows = list(csv.DictReader(io.StringIO((self.fx["refs"] / rph.HEALTH_CSV).read_text(encoding="utf-8"))))
        self.assertEqual(len(rows), 2)
        meta = json.loads((self.fx["refs"] / rph.META_JSON).read_text(encoding="utf-8"))
        self.assertEqual(meta["csv"]["sha256"], sha(self.fx["refs"] / rph.HEALTH_CSV))

    def test_cli_check_reports_update_available_without_writing(self) -> None:
        args = [
            sys.executable, str(HERE / "refresh_partner_health.py"), "check", "--json",
            "--dashboard-root", str(self.fx["dashboard"]),
            "--skill-references", str(self.fx["refs"]),
            "--canonical-root", str(self.fx["canonical"]),
            "--state-root", str(self.fx["paths"].state_root),
        ]
        proc = subprocess.run(args, capture_output=True, text=True, timeout=30)
        self.assertEqual(proc.returncode, rph.EXIT_OK, proc.stderr)
        payload = json.loads(proc.stdout)
        self.assertTrue(payload["ok"])
        self.assertEqual(payload["status"], "update_available")
        self.assertNotIn("newCsv", payload)
        self.assertFalse((self.fx["paths"].state_root / "latest.json").exists())

    def test_cli_check_returns_guard_code_for_large_drop(self) -> None:
        drop_fx = build_fixture(self.root / "cli-drop", rows=[
            {"y": "2023", "pid": "p-1", "n": "项目1", "g": "安徽组", "s": "销售甲", "amt": 100_000.0,
             "dt": "2023-05-01", "p": "甲公司", "c": "客户一", "m": "李晓东", "lv": "镇星", "prod": ["x"]},
        ])
        args = [
            sys.executable, str(HERE / "refresh_partner_health.py"), "check", "--json",
            "--dashboard-root", str(drop_fx["dashboard"]),
            "--skill-references", str(drop_fx["refs"]),
            "--canonical-root", str(drop_fx["canonical"]),
            "--state-root", str(drop_fx["paths"].state_root),
        ]
        proc = subprocess.run(args, capture_output=True, text=True, timeout=30)
        self.assertEqual(proc.returncode, rph.EXIT_GUARD, proc.stderr)
        payload = json.loads(proc.stdout)
        self.assertFalse(payload["ok"])
        self.assertFalse(payload["guards"]["passed"])

    def test_dry_run_reports_would_change_without_writing(self) -> None:
        csv_path = self.fx["refs"] / rph.HEALTH_CSV
        old = csv_path.read_bytes()
        result = rph.apply_refresh(self.fx["paths"], dry_run=True, allow_large_change=True)
        self.assertTrue(result["ok"])
        self.assertTrue(result["dryRun"])
        self.assertTrue(result["wouldChange"])
        self.assertEqual(csv_path.read_bytes(), old)
        self.assertFalse((self.fx["refs"] / rph.META_JSON).exists())


if __name__ == "__main__":
    unittest.main(verbosity=2)
