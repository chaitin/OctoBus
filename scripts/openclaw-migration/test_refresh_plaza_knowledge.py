#!/usr/bin/env python3
"""Regression tests for refresh_plaza_knowledge.py using a local fake plaza SPA."""
from __future__ import annotations

import csv
import hashlib
import io
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import refresh_plaza_knowledge as rpk  # noqa: E402

KB_REL = rpk.DEFAULT_KB_REL
SKILL_REL = rpk.DEFAULT_SKILL_REL
PREFIX = "OH-WorkSpace"


def sha_file(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def write_json(path: Path, payload: object) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(payload, ensure_ascii=False, indent=2, sort_keys=True) + "\n", encoding="utf-8")


FIXTURE_SYNC = r'''#!/usr/bin/env python3
"""Minimal fake of sync_plaza.py for tests."""
import hashlib, json, os, re, shutil, sys, urllib.parse, urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
KB_ROOT = HERE.parent
HOST_ROOT = KB_ROOT.parents[1]
SKILL_ROOT = HOST_ROOT / "octobus/agent-compose/examples/agent-compose/openclaw-migration/skills/partner-material-knowledge"
REF = SKILL_ROOT / "references"
ATT_RE = re.compile(r"/attachments/plaza/[A-Za-z0-9_./-]+")

def sha(data): return hashlib.sha256(data).hexdigest()

def main():
    args = sys.argv[1:]
    offline = "--offline" in args
    base = "http://127.0.0.1:1"
    if "--base-url" in args:
        base = args[args.index("--base-url") + 1]
    html_path = HERE / "source/plaza.html"
    bundle_path = HERE / "source/plaza-bundle.js"
    if offline:
        bundle = bundle_path.read_bytes()
        script_url = "(offline cached bundle)"
        plaza_url = base.rstrip("/") + "/plaza"
        html = html_path.read_bytes() if html_path.is_file() else b"<html></html>"
    else:
        html = urllib.request.urlopen(base.rstrip("/") + "/plaza", timeout=10).read()
        m = re.search(rb'src="([^"]+\.js)"', html)
        script_path = m.group(1).decode() if m else "/assets/index.js"
        script_url = urllib.parse.urljoin(base.rstrip("/") + "/plaza/", script_path)
        bundle = urllib.request.urlopen(script_url, timeout=10).read()
        plaza_url = base.rstrip("/") + "/plaza"
    if os.environ.get("PLAZA_FIXTURE_FAIL"):
        print("fixture forced failure", file=sys.stderr)
        return 1
    html_path.parent.mkdir(parents=True, exist_ok=True)
    html_path.write_bytes(html)
    bundle_path.write_bytes(bundle)
    (HERE / "source/source-meta.json").write_text(json.dumps({
        "plazaUrl": plaza_url, "bundleUrl": script_url, "fetchedAt": "2026-12-21T00:00:00+08:00",
        "bundleSha256": sha(bundle),
    }, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    paths = sorted(set(m.group(0) for m in ATT_RE.finditer(bundle.decode("utf-8"))))
    raw_root = KB_ROOT / "01-原始材料"
    catalog, manifest, documents, sections = [], [], [], []
    for index, path in enumerate(paths, 1):
        record_id = f"doc-{index:02d}"
        url = base.rstrip("/") + path
        data = urllib.request.urlopen(url, timeout=10).read()
        rel = path.lstrip("/")
        target = raw_root / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(data)
        catalog.append({"id": record_id, "path": path, "url": url, "extension": "md", "title": f"资料{index}"})
        manifest.append({**catalog[-1], "localPath": str(target), "relativePath": str(target.relative_to(KB_ROOT)),
                         "sha256": sha(data), "bytes": len(data)})
        documents.append({**manifest[-1]})
        sections.append({"chunkId": f"{record_id}-md-0001", "id": record_id, "title": f"资料{index}", "sourceType": "markdown",
                         "evidenceLevel": "primary", "section": "正文", "citation": f"《资料{index}》§正文",
                         "text": data.decode("utf-8", "replace"), "sourcePath": str(target),
                         "relativePath": str(target.relative_to(KB_ROOT)), "derivedTextPath": ""})
    curated = sorted((KB_ROOT / "02-知识").glob("*.md"))
    for page in curated:
        data = page.read_text(encoding="utf-8")
        sections.append({"chunkId": f"curated-{page.stem}-0001", "id": f"curated-{page.stem}", "title": f"知识整理：{page.stem}",
                         "sourceType": "curated", "evidenceLevel": "distilled", "section": "摘要", "citation": f"《知识整理：{page.stem}》§摘要",
                         "text": data, "sourcePath": str(page), "relativePath": str(page.relative_to(KB_ROOT)), "derivedTextPath": ""})
    raw_root.mkdir(parents=True, exist_ok=True)
    (raw_root / "catalog.jsonl").write_text("".join(json.dumps(x, ensure_ascii=False) + "\n" for x in catalog), encoding="utf-8")
    (raw_root / "manifest.jsonl").write_text("".join(json.dumps(x, ensure_ascii=False) + "\n" for x in manifest), encoding="utf-8")
    (HERE / "sections.jsonl").write_text("".join(json.dumps(x, ensure_ascii=False) + "\n" for x in sections), encoding="utf-8")
    counts = {"attachments": len(catalog), "manifestFiles": len(manifest), "chunks": len(sections),
              "curatedPages": len(curated), "curatedChunks": len(curated), "markdown": len(manifest)}
    if os.environ.get("PLAZA_FIXTURE_BAD_COUNTS"):
        counts["chunks"] = len(sections) + 99
    index = {"schemaVersion": 1, "name": "fake-plaza", "sourceUrl": plaza_url, "bundleUrl": script_url,
             "generatedAt": "2026-12-21T00:00:01+08:00", "counts": counts, "documents": documents,
             "otherAttachments": [], "unavailableAttachments": [], "extractionIssues": [],
             "answerContract": {"modes": {"fact_lookup": ["结论", "依据", "继续看"]}}}
    (HERE / "index.json").write_text(json.dumps(index, ensure_ascii=False, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    REF.mkdir(parents=True, exist_ok=True)
    shutil.copy2(HERE / "index.json", REF / "index.json")
    shutil.copy2(HERE / "sections.jsonl", REF / "sections.jsonl")
    (REF / "knowledge").mkdir(parents=True, exist_ok=True)
    for page in curated:
        shutil.copy2(page, REF / "knowledge" / page.name)
    (REF / "pricing.json").write_text(json.dumps({"plan": "fake"}) + "\n", encoding="utf-8")
    (REF / "calculator-matrix.json").write_text(json.dumps({"rows": []}) + "\n", encoding="utf-8")
    (REF / "solutions.jsonl").write_text("{\"industry\":\"fake\"}\n", encoding="utf-8")
    claims = KB_ROOT / "06-治理/canonical-claims.jsonl"
    if claims.is_file():
        shutil.copy2(claims, REF / "canonical-claims.jsonl")
    def copy_optional(name):
        src = HERE / name
        if src.is_file():
            shutil.copy2(src, SKILL_ROOT / "scripts" / name)
    for name in ("search_knowledge.py", "quote_pricing.py", "compute_sizing.py"):
        (SKILL_ROOT / "scripts").mkdir(parents=True, exist_ok=True)
        copy_optional(name)
    def h(p): return sha(p.read_bytes()) if p.is_file() else ""
    runtime = {"skillRoot": str(SKILL_ROOT), "mirroredAt": "2026-12-21T00:00:02+08:00",
               "sourceIndex": str(HERE / "index.json"), "sourceSections": str(HERE / "sections.jsonl"),
               "indexSha256": h(REF / "index.json"), "sectionsSha256": h(REF / "sections.jsonl"),
               "pricingSha256": h(REF / "pricing.json"), "calculatorMatrixSha256": h(REF / "calculator-matrix.json"),
               "solutionsSha256": h(REF / "solutions.jsonl"), "canonicalClaimsSha256": h(REF / "canonical-claims.jsonl"),
               "canonicalClaims": 1, "knowledgePages": len(curated)}
    sync_meta = {k: runtime[k] for k in ("mirroredAt", "sourceIndex", "sourceSections", "indexSha256", "sectionsSha256",
                                         "pricingSha256", "calculatorMatrixSha256", "solutionsSha256",
                                         "canonicalClaimsSha256", "canonicalClaims", "knowledgePages")}
    (REF / "sync-meta.json").write_text(json.dumps(sync_meta, ensure_ascii=False, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    latest = {"ok": True, "generatedAt": index["generatedAt"], "sourceUrl": plaza_url,
              "catalog": str(raw_root / "catalog.jsonl"), "manifest": str(raw_root / "manifest.jsonl"),
              "index": str(HERE / "index.json"), "sections": str(HERE / "sections.jsonl"),
              "counts": counts, "changedFiles": [], "runtimeMirror": runtime}
    (HERE / "latest-sync.json").write_text(json.dumps(latest, ensure_ascii=False, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    print(json.dumps({"ok": True, "generatedAt": index["generatedAt"], "counts": counts}, ensure_ascii=False))
    return 0

if __name__ == "__main__":
    raise SystemExit(main())
'''

FIXTURE_SEARCH = r'''#!/usr/bin/env python3
"""Minimal fake search_knowledge.py for smoke tests."""
import json, sys
query = sys.argv[1] if len(sys.argv) > 1 else ""
route = "fact_lookup"
if "报价" in query: route = "pricing_quote"
elif "怎么推" in query or "教育" in query: route = "solution_match"
payload = {"status": "ok", "query": query, "route": route,
           "results": [{"citation": "《资料1》§正文", "snippet": "ok"}],
           "answerContract": {"firstScreen": ["结论", "依据", "继续看"], "modes": {"fact_lookup": ["结论", "依据", "继续看"]}},
           "canonicalClaims": [{"id": "CC-003A", "status": "canonical"}] if "客户端" in query else []}
print(json.dumps(payload, ensure_ascii=False))
'''


class _FileHandler(BaseHTTPRequestHandler):
    root: Path

    def do_GET(self) -> None:  # noqa: N802
        path = self.path.split("?", 1)[0]
        if path == "/plaza":
            target = self.root / "plaza.html"
        elif path.startswith("/assets/") or path.startswith("/attachments/"):
            target = self.root / path.lstrip("/")
        else:
            self.send_error(404)
            return
        if not target.is_file():
            self.send_error(404)
            return
        data = target.read_bytes()
        self.send_response(200)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args, **kwargs) -> None:  # noqa: D401
        return


class FakePlaza:
    def __init__(self, root: Path):
        self.root = root
        self.host_root = root / "OH-WorkSpace"
        self.kb = self.host_root / KB_REL
        self.skill = self.host_root / SKILL_REL
        self.state = root / "state"
        self.served = root / "served"
        self._build_template()
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), _FileHandler)
        _FileHandler.root = self.served
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.base_url = f"http://127.0.0.1:{self.server.server_address[1]}"
        self.publish("v1", ["alpha"])
        self.initial_sync()

    def _build_template(self) -> None:
        kb = self.kb
        (kb / "02-知识").mkdir(parents=True, exist_ok=True)
        (kb / "02-知识/知识A.md").write_text("# 知识A\n\n正文内容。\n", encoding="utf-8")
        (kb / "06-治理").mkdir(parents=True, exist_ok=True)
        (kb / "06-治理/canonical-claims.jsonl").write_text('{"id":"CC-003A","status":"canonical"}\n', encoding="utf-8")
        (kb / "03-检索/source").mkdir(parents=True, exist_ok=True)
        (kb / "03-检索/text").mkdir(parents=True, exist_ok=True)
        (kb / "03-检索/sync_plaza.py").write_text(FIXTURE_SYNC, encoding="utf-8")
        (kb / "03-检索/bin").mkdir(parents=True, exist_ok=True)
        (kb / "03-检索/bin/pdfkit-extract").write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        (kb / "00-索引.md").write_text("# 索引\n", encoding="utf-8")
        (kb / "04-变更记录.md").write_text("# 变更\n", encoding="utf-8")
        scripts = self.skill / "scripts"
        scripts.mkdir(parents=True, exist_ok=True)
        (scripts / "search_knowledge.py").write_text(FIXTURE_SEARCH, encoding="utf-8")
        (scripts / "quote_pricing.py").write_text("print('{}')\n", encoding="utf-8")
        (scripts / "compute_sizing.py").write_text("print('{}')\n", encoding="utf-8")
        (kb / "03-检索/quote_pricing.py").write_text("print('{}')\n", encoding="utf-8")
        (kb / "03-检索/compute_sizing.py").write_text("print('{}')\n", encoding="utf-8")
        (self.skill / "SKILL.md").write_text("# skill\n", encoding="utf-8")

    def publish(self, version: str, docs: list[str]) -> str:
        served = self.served
        assets = served / "assets"
        assets.mkdir(parents=True, exist_ok=True)
        script_name = f"index-{version}.js"
        body_lines = ["const banner = 'fake plaza';", f"const version = '{version}';"]
        for index, name in enumerate(docs, 1):
            att = f"/attachments/plaza/{name}/doc.md"
            target = served / att.lstrip("/")
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(f"# 资料{index}\n\nversion={version};name={name}\n", encoding="utf-8")
            body_lines.append(f"{{id:`doc-{index:02d}`,attachment:`{att}`}}")
        bundle = "\n".join(body_lines).encode("utf-8")
        (assets / script_name).write_bytes(bundle)
        (served / "plaza.html").write_text(
            f'<!doctype html><html><head><script type="module" src="/assets/{script_name}"></script></head></html>\n',
            encoding="utf-8",
        )
        self.bundle_sha = hashlib.sha256(bundle).hexdigest()
        return self.bundle_sha

    def initial_sync(self) -> None:
        env = dict(os.environ)
        proc = subprocess.run(
            [sys.executable, str(self.kb / "03-检索/sync_plaza.py"), "--json", "--base-url", self.base_url],
            capture_output=True, text=True, env=env, timeout=30, check=False,
        )
        assert proc.returncode == 0, proc.stderr + proc.stdout

    @property
    def paths(self) -> rpk.RefreshPaths:
        return rpk.RefreshPaths(host_root=self.host_root, state_root=self.state, base_url=self.base_url)

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()

    def snapshot(self) -> dict[str, str]:
        result: dict[str, str] = {}
        for base in (self.kb, self.skill):
            for path in sorted(base.rglob("*")):
                if path.is_file() and not rpk._skip_relative(path.relative_to(self.host_root)):
                    result[str(path.relative_to(self.host_root))] = sha_file(path)
        return result


class PlazaRefreshTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="plaza-refresh-test-")
        self.root = Path(self._tmp.name)
        self.plaza = FakePlaza(self.root)
        self.paths = self.plaza.paths

    def tearDown(self) -> None:
        self.plaza.close()
        self._tmp.cleanup()

    def test_verify_consistent_and_detects_stale_metadata(self) -> None:
        state = rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)
        self.assertTrue(state["consistent"], state["issues"])
        meta_path = self.paths.skill_root / "references/sync-meta.json"
        meta = json.loads(meta_path.read_text(encoding="utf-8"))
        meta["indexSha256"] = "0" * 64
        write_json(meta_path, meta)
        stale = rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)
        self.assertFalse(stale["consistent"])
        self.assertTrue(any(item["code"] == "sync_meta_indexSha256" for item in stale["issues"]))

    def test_cli_verify_json_and_script_drift_is_advisory(self) -> None:
        drift = self.paths.skill_root / "scripts/quote_pricing.py"
        drift.write_text("# formatting only\n" + drift.read_text(encoding="utf-8"), encoding="utf-8")
        state = rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)
        self.assertTrue(state["consistent"], state["issues"])
        self.assertIn("quote_pricing.py", state["scriptDrift"])
        proc = subprocess.run(
            [sys.executable, str(HERE / "refresh_plaza_knowledge.py"), "verify", "--json",
             "--host-root", str(self.plaza.host_root), "--state-root", str(self.plaza.state),
             "--base-url", self.plaza.base_url],
            capture_output=True, text=True, timeout=60,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        payload = json.loads(proc.stdout)
        self.assertTrue(payload["consistent"])
        self.assertFalse(payload["upstream"]["upstreamChanged"])

    def test_sync_noop_when_bundle_unchanged(self) -> None:
        before = self.plaza.snapshot()
        result = rpk._sync_impl(self.paths, dry_run=False, offline=False, sync_timeout=60, lock_timeout=30)
        self.assertTrue(result["ok"])
        self.assertEqual(result["status"], "noop")
        self.assertFalse(result["changed"])
        self.assertEqual(self.plaza.snapshot(), before)
        self.assertTrue((self.paths.state_root / "latest.json").is_file())

    def test_sync_repairs_stale_metadata_without_download_and_rolls_back(self) -> None:
        meta_path = self.paths.skill_root / "references/sync-meta.json"
        latest_path = self.paths.kb_root / "03-检索/latest-sync.json"
        meta = json.loads(meta_path.read_text(encoding="utf-8"))
        meta["indexSha256"] = "0" * 64
        write_json(meta_path, meta)
        latest = json.loads(latest_path.read_text(encoding="utf-8"))
        latest["runtimeMirror"]["indexSha256"] = "0" * 64
        write_json(latest_path, latest)
        before = self.plaza.snapshot()
        self.assertFalse(rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)["consistent"])
        repaired = rpk._sync_impl(self.paths, dry_run=False, offline=False, sync_timeout=60, lock_timeout=30)
        self.assertEqual(repaired["status"], "repaired")
        self.assertTrue(repaired["changed"])
        self.assertEqual(repaired["changedFiles"], 2)
        after = self.plaza.snapshot()
        self.assertNotEqual(before, after)
        self.assertTrue(rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)["consistent"])
        rolled = rpk.rollback(self.paths, repaired["runId"])
        self.assertTrue(rolled["ok"])
        self.assertEqual(self.plaza.snapshot(), before)

    def test_new_bundle_dry_run_then_apply_normalizes_paths_and_is_idempotent(self) -> None:
        before = self.plaza.snapshot()
        self.plaza.publish("v2", ["alpha", "beta"])
        dry = rpk._sync_impl(self.paths, dry_run=True, offline=False, sync_timeout=60, lock_timeout=30)
        self.assertEqual(dry["status"], "update_available")
        self.assertTrue(dry["upstreamChanged"])
        self.assertFalse(dry["changed"])
        self.assertTrue(dry["wouldChange"])
        self.assertEqual(dry["countsAfter"]["attachments"], 2)
        self.assertEqual(self.plaza.snapshot(), before, "dry-run must not modify production")

        result = rpk._sync_impl(self.paths, dry_run=False, offline=False, sync_timeout=60, lock_timeout=30)
        self.assertEqual(result["status"], "ok")
        self.assertTrue(result["changed"])
        self.assertTrue(result["mirrorConsistent"])
        self.assertGreaterEqual(result["changedFiles"], 5)
        state = rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)
        self.assertTrue(state["consistent"], state["issues"])
        index = json.loads((self.paths.kb_root / "03-检索/index.json").read_text(encoding="utf-8"))
        self.assertEqual(index["counts"]["attachments"], 2)
        sections = [json.loads(line) for line in (self.paths.kb_root / "03-检索/sections.jsonl").read_text(encoding="utf-8").splitlines() if line]
        self.assertEqual(len(sections), index["counts"]["chunks"])
        # staging paths must never leak into promoted artifacts
        for base in (self.paths.kb_root, self.paths.skill_root):
            for path in base.rglob("*"):
                if path.is_file() and path.suffix in rpk.TEXT_SUFFIXES:
                    text = path.read_text(encoding="utf-8", errors="ignore")
                    self.assertNotIn("plaza-stage-", text, str(path))
                    self.assertNotIn(str(self.plaza.state), text, str(path))
        # second run is a no-op
        after_first = self.plaza.snapshot()
        second = rpk._sync_impl(self.paths, dry_run=False, offline=False, sync_timeout=60, lock_timeout=30)
        self.assertEqual(second["status"], "noop")
        self.assertEqual(self.plaza.snapshot(), after_first)

    def test_full_sync_preserves_existing_compact_mirror_scripts(self) -> None:
        source_scripts = {
            "search_knowledge.py": FIXTURE_SEARCH,
            "quote_pricing.py": "print('{}')\n",
            "compute_sizing.py": "print('{}')\n",
        }
        compact_hashes = {}
        for name, source in source_scripts.items():
            (self.paths.kb_root / "03-检索" / name).write_text(source, encoding="utf-8")
            # The installed mirror uses a compact formatting variant of the source.
            mirror = self.paths.skill_root / "scripts" / name
            mirror.write_text("# compact mirror formatting\n" + source, encoding="utf-8")
            compact_hashes[name] = sha_file(mirror)

        before = rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)
        self.assertTrue(before["consistent"], before["issues"])
        self.assertEqual(set(before["scriptDrift"]), set(rpk.MIRROR_SCRIPTS))

        self.plaza.publish("v2", ["alpha", "beta"])
        result = rpk._sync_impl(self.paths, dry_run=False, offline=False, sync_timeout=60, lock_timeout=30)
        self.assertEqual(result["status"], "ok")
        self.assertTrue(result["changed"])
        self.assertTrue(result["mirrorConsistent"])

        for name, digest in compact_hashes.items():
            mirror = self.paths.skill_root / "scripts" / name
            self.assertEqual(sha_file(mirror), digest, f"{name} was overwritten during full sync")
        after = rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)
        self.assertTrue(after["consistent"], after["issues"])
        self.assertEqual(set(after["scriptDrift"]), set(rpk.MIRROR_SCRIPTS))

    def test_staging_failure_does_not_touch_production(self) -> None:
        self.plaza.publish("v2", ["alpha", "beta"])
        before = self.plaza.snapshot()
        with patch.dict(os.environ, {"PLAZA_FIXTURE_FAIL": "1"}):
            with self.assertRaises(rpk.RefreshError) as caught:
                rpk._sync_impl(self.paths, dry_run=False, offline=False, sync_timeout=60, lock_timeout=30)
        self.assertEqual(caught.exception.code, rpk.EXIT_PROMOTE)
        self.assertEqual(self.plaza.snapshot(), before)

    def test_invalid_staged_snapshot_is_not_promoted(self) -> None:
        self.plaza.publish("v2", ["alpha", "beta"])
        before = self.plaza.snapshot()
        with patch.dict(os.environ, {"PLAZA_FIXTURE_BAD_COUNTS": "1"}):
            with self.assertRaises(rpk.RefreshError) as caught:
                rpk._sync_impl(self.paths, dry_run=False, offline=False, sync_timeout=60, lock_timeout=30)
        self.assertEqual(caught.exception.code, rpk.EXIT_PROMOTE)
        self.assertIn("consistency", caught.exception.message)
        self.assertEqual(self.plaza.snapshot(), before)

    def test_promotion_failure_rolls_back_to_previous_state(self) -> None:
        self.plaza.publish("v2", ["alpha", "beta"])
        before = self.plaza.snapshot()
        real_atomic = rpk.atomic_write
        counter = {"n": 0}

        def flaky(path: Path, data: bytes, *, mode: int = 0o644) -> None:
            in_prod = self.plaza.host_root in path.parents and self.plaza.state not in path.parents
            if in_prod:
                counter["n"] += 1
                if counter["n"] == 4:
                    raise OSError("injected write failure")
            real_atomic(path, data, mode=mode)

        with patch.object(rpk, "atomic_write", side_effect=flaky):
            with self.assertRaises(rpk.RefreshError) as caught:
                rpk._sync_impl(self.paths, dry_run=False, offline=False, sync_timeout=60, lock_timeout=30)
        self.assertEqual(caught.exception.code, rpk.EXIT_PROMOTE)
        after = self.plaza.snapshot()
        # every promoted file is restored; run-directory files are outside the snapshot
        self.assertEqual(after, before)
        self.assertTrue(rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)["consistent"])

    def test_rollback_restores_full_previous_snapshot(self) -> None:
        before = self.plaza.snapshot()
        self.plaza.publish("v2", ["alpha", "beta"])
        result = rpk._sync_impl(self.paths, dry_run=False, offline=False, sync_timeout=60, lock_timeout=30)
        self.assertTrue(result["ok"])
        self.assertNotEqual(self.plaza.snapshot(), before)
        rolled = rpk.rollback(self.paths, result["runId"])
        self.assertTrue(rolled["ok"])
        self.assertEqual(self.plaza.snapshot(), before)
        self.assertTrue(rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)["consistent"])

    def test_non_repairable_bundle_hash_mismatch_forces_full_sync(self) -> None:
        meta_path = self.paths.kb_root / "03-检索/source/source-meta.json"
        meta = json.loads(meta_path.read_text(encoding="utf-8"))
        meta["bundleSha256"] = "0" * 64
        write_json(meta_path, meta)
        state = rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)
        self.assertFalse(state["consistent"])
        self.assertIn("bundle_hash_mismatch", {item["code"] for item in state["issues"]})
        repaired = rpk._sync_impl(self.paths, dry_run=False, offline=True, sync_timeout=60, lock_timeout=30)
        self.assertEqual(repaired["status"], "ok")
        self.assertTrue(rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)["consistent"])

    def test_repair_prunes_stale_mirror_knowledge_page(self) -> None:
        stale = self.paths.skill_root / "references/knowledge/旧页面.md"
        stale.write_text("# stale\n", encoding="utf-8")
        state = rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)
        self.assertIn("mirror_knowledge_extra", {item["code"] for item in state["issues"]})
        repaired = rpk._sync_impl(self.paths, dry_run=False, offline=True, sync_timeout=60, lock_timeout=30)
        self.assertEqual(repaired["status"], "repaired")
        self.assertFalse(stale.exists())
        self.assertTrue(rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)["consistent"])

    def test_repair_copies_source_pricing_when_mirror_drifted(self) -> None:
        source = self.paths.kb_root / "03-检索/pricing.json"
        mirror = self.paths.skill_root / "references/pricing.json"
        source.write_bytes(mirror.read_bytes())
        mirror.write_text('{"plan": "drifted"}\n', encoding="utf-8")
        state = rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)
        self.assertIn("mirror_pricing_drift", {item["code"] for item in state["issues"]})
        repaired = rpk._sync_impl(self.paths, dry_run=False, offline=True, sync_timeout=60, lock_timeout=30)
        self.assertEqual(repaired["status"], "repaired")
        self.assertEqual(sha_file(mirror), sha_file(source))
        self.assertTrue(rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)["consistent"])

    def test_rollback_rejects_traversal_run_ids(self) -> None:
        with self.assertRaises(rpk.RefreshError) as caught:
            rpk.rollback(self.paths, "../escape")
        self.assertEqual(caught.exception.code, rpk.EXIT_USAGE)

    def test_malformed_local_index_fails_closed_and_rebuilds_in_staging(self) -> None:
        index_path = self.paths.kb_root / "03-检索/index.json"
        index_path.write_text("[]\n", encoding="utf-8")
        state = rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)
        self.assertFalse(state["consistent"])
        self.assertIn("index_not_object", {item["code"] for item in state["issues"]})
        after_corruption = self.plaza.snapshot()
        dry = rpk._sync_impl(self.paths, dry_run=True, offline=True, sync_timeout=60, lock_timeout=30)
        self.assertEqual(dry["status"], "update_available")
        self.assertTrue(dry["wouldChange"])
        self.assertEqual(self.plaza.snapshot(), after_corruption)
        self.assertEqual(index_path.read_text(encoding="utf-8"), "[]\n")

    def test_concurrent_sync_processes_serialize(self) -> None:
        self.plaza.publish("v2", ["alpha", "beta"])
        args = [
            sys.executable, str(HERE / "refresh_plaza_knowledge.py"), "sync", "--json",
            "--host-root", str(self.plaza.host_root), "--state-root", str(self.plaza.state),
            "--base-url", self.plaza.base_url, "--sync-timeout", "60", "--lock-timeout", "60",
        ]
        first = subprocess.Popen(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        second = subprocess.Popen(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        out1, err1 = first.communicate(timeout=90)
        out2, err2 = second.communicate(timeout=90)
        self.assertEqual(first.returncode, 0, err1 + out1)
        self.assertEqual(second.returncode, 0, err2 + out2)
        statuses = sorted(json.loads(out)["status"] for out in (out1, out2))
        self.assertEqual(statuses, ["noop", "ok"])
        self.assertTrue(rpk.verify_local_state(self.paths.kb_root, self.paths.skill_root)["consistent"])

    def test_upstream_failure_returns_source_error_without_writes(self) -> None:
        before = self.plaza.snapshot()
        # grab a definitely-closed port
        sock = socket.socket()
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
        sock.close()
        proc = subprocess.run(
            [sys.executable, str(HERE / "refresh_plaza_knowledge.py"), "sync", "--json",
             "--host-root", str(self.plaza.host_root), "--state-root", str(self.plaza.state),
             "--base-url", f"http://127.0.0.1:{port}", "--html-timeout", "2", "--bundle-timeout", "2",
             "--lock-timeout", "10"],
            capture_output=True, text=True, timeout=30,
        )
        self.assertEqual(proc.returncode, rpk.EXIT_SOURCE, proc.stderr + proc.stdout)
        payload = json.loads(proc.stdout)
        self.assertFalse(payload["ok"])
        self.assertEqual(self.plaza.snapshot(), before)

    def test_verify_require_current_detects_upstream_change(self) -> None:
        self.plaza.publish("v2", ["alpha"])
        proc = subprocess.run(
            [sys.executable, str(HERE / "refresh_plaza_knowledge.py"), "verify", "--json", "--require-current",
             "--host-root", str(self.plaza.host_root), "--state-root", str(self.plaza.state),
             "--base-url", self.plaza.base_url],
            capture_output=True, text=True, timeout=60,
        )
        self.assertEqual(proc.returncode, rpk.EXIT_STATE, proc.stderr + proc.stdout)
        payload = json.loads(proc.stdout)
        self.assertTrue(payload["upstream"]["upstreamChanged"])
        self.assertTrue(payload["consistent"])


if __name__ == "__main__":
    unittest.main(verbosity=2)
