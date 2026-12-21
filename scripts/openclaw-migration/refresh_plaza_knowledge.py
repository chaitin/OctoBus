#!/usr/bin/env python3
"""Scheduled, idempotent, transactional refresh for the 百智办公资料广场 knowledge base.

The existing host script ``单找找可发送材料/百智办公资料广场/03-检索/sync_plaza.py``
is the source of truth for bundle discovery, attachment download, PDF extraction
and index building. This wrapper adds the operational guarantees it lacks:

* cheap low-traffic preflight: fetch only the SPA HTML + JS bundle and skip the
  full attachment download when the bundle hash did not change;
* idempotency: an unchanged, internally consistent snapshot is a no-op;
* concurrency safety: an exclusive file lock serialises refreshes;
* fail-closed staging: a changed snapshot is built and validated in a private
  staging tree before any production file is touched;
* atomic, reversible promotion: every changed production file is backed up to a
  run directory first and restored automatically if promotion or verification fails;
* mirror integrity: detects and repairs stale ``sync-meta.json`` hashes without
  re-downloading attachments.

No credentials are read, printed or written by this script.
"""
from __future__ import annotations

import argparse
import datetime as dt
import fcntl
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Iterable

TZ_NAME = "Asia/Shanghai"
DEFAULT_HOST_ROOT = Path("/Users/shujianda/Desktop/OH-WorkSpace")
DEFAULT_KB_REL = Path("单找找可发送材料/百智办公资料广场")
DEFAULT_SKILL_REL = Path(
    "octobus/agent-compose/examples/agent-compose/openclaw-migration/skills/partner-material-knowledge"
)
DEFAULT_BASE_URL = "http://ai-server.pengzhi-xu.devbox.in.chaitin.net"
DEFAULT_STATE_ROOT = DEFAULT_HOST_ROOT / "octobus/.tmp/openclaw-migration/plaza-refresh"

SCRIPT_SRC_RE = re.compile(r"<script[^>]+src=[\"']([^\"']+\.js)[\"']", re.I)
TEXT_SUFFIXES = {".json", ".jsonl", ".md", ".txt", ".py", ".html", ".yml", ".yaml", ".csv"}
SKIP_PARTS = {"__pycache__", ".DS_Store", "node_modules"}
MIRROR_SCRIPTS = ("search_knowledge.py", "quote_pricing.py", "compute_sizing.py")
RUN_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.-]*$")
# Local drift that can be repaired from the already-valid source snapshot
# without re-downloading attachments. Anything else forces a staged full sync.
REPAIRABLE_LOCAL_ISSUE_CODES = {
    "missing_syncMeta",
    "sync_meta_unreadable",
    "sync_meta_indexSha256",
    "sync_meta_sectionsSha256",
    "sync_meta_pricingSha256",
    "sync_meta_calculatorMatrixSha256",
    "sync_meta_solutionsSha256",
    "sync_meta_canonicalClaimsSha256",
    "sync_meta_canonicalClaims",
    "sync_meta_knowledgePages",
    "latest_indexSha256",
    "latest_sectionsSha256",
    "latest_pricingSha256",
    "latest_calculatorMatrixSha256",
    "latest_solutionsSha256",
    "latest_canonicalClaimsSha256",
    "mirror_index_drift",
    "mirror_sections_drift",
    "mirror_pricing_drift",
    "mirror_calculator_matrix_drift",
    "mirror_solutions_drift",
    "mirror_canonical_claims_drift",
    "mirror_knowledge_drift",
    "mirror_knowledge_extra",
}
SEARCH_SMOKE_QUERIES = (
    ("百智办公支持哪些客户端和手机系统", "canonical_claims"),
    ("百智办公 报价", "results"),
    ("教育行业怎么推", "results"),
)

EXIT_OK = 0
EXIT_USAGE = 2
EXIT_SOURCE = 3
EXIT_STATE = 4
EXIT_PROMOTE = 5
EXIT_LOCK = 6
EXIT_ROLLBACK = 7


class RefreshError(RuntimeError):
    def __init__(self, code: int, message: str, *, detail: Any = None):
        super().__init__(message)
        self.code = code
        self.message = message
        self.detail = detail


def now_iso() -> str:
    return dt.datetime.now(dt.timezone(dt.timedelta(hours=8))).isoformat(timespec="seconds")


def run_id_now() -> str:
    return dt.datetime.now().strftime("%Y%m%dT%H%M%S%f") + f"-{os.getpid()}"


def _validate_run_id(run_id: str) -> str:
    if not run_id or not RUN_ID_RE.match(run_id) or ".." in run_id:
        raise RefreshError(EXIT_USAGE, f"invalid run id: {run_id!r}")
    return run_id


def _safe_production_path(host_root: Path, relative: str) -> Path:
    rel = Path(relative)
    if not relative or rel.is_absolute() or ".." in rel.parts:
        raise RefreshError(EXIT_ROLLBACK, f"unsafe rollback path: {relative!r}")
    root = host_root.resolve()
    target = (root / rel).resolve()
    allowed = (root / DEFAULT_KB_REL, root / DEFAULT_SKILL_REL)
    if not any(target == base or base in target.parents for base in allowed):
        raise RefreshError(EXIT_ROLLBACK, f"rollback path escapes knowledge roots: {relative!r}")
    return target


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for block in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def json_bytes(value: Any, *, pretty: bool = True) -> bytes:
    if pretty:
        return (json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n").encode("utf-8")
    return (json.dumps(value, ensure_ascii=False, separators=(",", ":"), sort_keys=True) + "\n").encode("utf-8")


def read_json(path: Path, *, code: int = EXIT_STATE) -> Any:
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError as exc:
        raise RefreshError(code, f"required file missing: {path}") from exc
    except (OSError, json.JSONDecodeError) as exc:
        raise RefreshError(code, f"cannot read JSON {path}: {exc}") from exc


def atomic_write(path: Path, data: bytes, *, mode: int = 0o644) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, temporary = tempfile.mkstemp(prefix=f".{path.name}.", dir=path.parent)
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(data)
            handle.flush()
            os.fsync(handle.fileno())
        os.chmod(temporary, mode)
        os.replace(temporary, path)
        try:
            directory_fd = os.open(path.parent, os.O_RDONLY)
            try:
                os.fsync(directory_fd)
            finally:
                os.close(directory_fd)
        except OSError:
            pass
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


def _skip_relative(relative: Path) -> bool:
    if any(part in SKIP_PARTS for part in relative.parts):
        return True
    name = relative.name
    return name.endswith(".part") or ".bak-" in name or name.endswith(".pyc") or name.endswith(".pyo")


def _copy_tree_filtered(source: Path, target: Path) -> None:
    def ignore(directory: str, names: list[str]) -> set[str]:
        ignored: set[str] = set()
        for name in names:
            relative = Path(name)
            if name in SKIP_PARTS or name.endswith((".part", ".pyc", ".pyo")) or ".bak-" in name:
                ignored.add(name)
        return ignored

    shutil.copytree(source, target, copy_function=shutil.copy2, ignore=ignore, dirs_exist_ok=True)


def fetch_bytes(url: str, timeout: float) -> tuple[bytes, dict[str, str]]:
    request = urllib.request.Request(url, headers={"User-Agent": "openclaw-plaza-refresh/1.0"})
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return response.read(), dict(response.headers.items())
    except urllib.error.HTTPError as exc:
        raise RefreshError(EXIT_SOURCE, f"HTTP {exc.code} for {url}") from exc
    except urllib.error.URLError as exc:
        raise RefreshError(EXIT_SOURCE, f"network error for {url}: {exc.reason}") from exc
    except TimeoutError as exc:
        raise RefreshError(EXIT_SOURCE, f"timeout for {url}") from exc


def fetch_upstream(base_url: str, *, html_timeout: float = 20.0, bundle_timeout: float = 90.0) -> dict[str, Any]:
    """Fetch only the SPA shell and its JS bundle (cheap change detector)."""
    plaza_url = f"{base_url.rstrip('/')}/plaza"
    html, _ = fetch_bytes(plaza_url, html_timeout)
    html_text = html.decode("utf-8", "replace")
    matches = SCRIPT_SRC_RE.findall(html_text)
    script_path = next((item for item in matches if "index-" in item), matches[0] if matches else "")
    if not script_path:
        raise RefreshError(EXIT_SOURCE, "plaza HTML does not reference a JavaScript bundle")
    bundle_url = urllib.parse.urljoin(plaza_url + "/", script_path)
    bundle, _ = fetch_bytes(bundle_url, bundle_timeout)
    return {
        "plazaUrl": plaza_url,
        "bundleUrl": bundle_url,
        "htmlBytes": len(html),
        "bundleBytes": len(bundle),
        "bundleSha256": sha256_bytes(bundle),
    }


# ---------------------------------------------------------------------------
# Local snapshot inspection
# ---------------------------------------------------------------------------


def _load_jsonl(path: Path) -> list[Any]:
    records: list[Any] = []
    for line in path.read_text(encoding="utf-8").splitlines():
        if line.strip():
            records.append(json.loads(line))
    return records


def _expected_sync_hashes(kb_root: Path, skill_root: Path) -> dict[str, Any]:
    references = skill_root / "references"
    knowledge = references / "knowledge"
    claims = references / "canonical-claims.jsonl"
    return {
        "indexSha256": sha256_file(kb_root / "03-检索/index.json") if (kb_root / "03-检索/index.json").is_file() else "",
        "sectionsSha256": sha256_file(kb_root / "03-检索/sections.jsonl") if (kb_root / "03-检索/sections.jsonl").is_file() else "",
        "pricingSha256": sha256_file(references / "pricing.json") if (references / "pricing.json").is_file() else "",
        "calculatorMatrixSha256": sha256_file(references / "calculator-matrix.json") if (references / "calculator-matrix.json").is_file() else "",
        "solutionsSha256": sha256_file(references / "solutions.jsonl") if (references / "solutions.jsonl").is_file() else "",
        "canonicalClaimsSha256": sha256_file(claims) if claims.is_file() else "",
        "canonicalClaims": len([line for line in claims.read_text(encoding="utf-8").splitlines() if line.strip()]) if claims.is_file() else 0,
        "knowledgePages": len(list(knowledge.glob("*.md"))) if knowledge.is_dir() else 0,
    }


def verify_local_state(kb_root: Path, skill_root: Path) -> dict[str, Any]:
    """Inspect source index + mirror + metadata without writing anything."""
    issues: list[dict[str, str]] = []
    references = skill_root / "references"
    index_path = kb_root / "03-检索/index.json"
    sections_path = kb_root / "03-检索/sections.jsonl"
    sync_meta_path = references / "sync-meta.json"
    latest_path = kb_root / "03-检索/latest-sync.json"
    source_meta_path = kb_root / "03-检索/source/source-meta.json"

    def issue(code: str, detail: str) -> None:
        issues.append({"code": code, "detail": detail})

    index: dict[str, Any] = {}
    sections_raw: list[Any] = []
    sections: list[dict[str, Any]] = []
    sync_meta: dict[str, Any] = {}
    latest: dict[str, Any] = {}
    source_meta: dict[str, Any] = {}

    for label, path, target in (
        ("index", index_path, "index"),
        ("sections", sections_path, "sections"),
        ("syncMeta", sync_meta_path, "syncMeta"),
        ("latestSync", latest_path, "latest"),
        ("sourceMeta", source_meta_path, "sourceMeta"),
    ):
        if not path.is_file():
            issue(f"missing_{label}", str(path))
    if index_path.is_file():
        try:
            loaded_index = json.loads(index_path.read_text(encoding="utf-8"))
            if not isinstance(loaded_index, dict):
                issue("index_not_object", "index.json must contain a JSON object")
            else:
                index = loaded_index
        except (OSError, json.JSONDecodeError) as exc:
            issue("index_unreadable", str(exc))
    if sections_path.is_file():
        try:
            sections_raw = _load_jsonl(sections_path)
            sections = [item for item in sections_raw if isinstance(item, dict)]
            if len(sections) != len(sections_raw):
                issue("sections_not_objects", "sections.jsonl contains a non-object record")
        except (OSError, json.JSONDecodeError) as exc:
            issue("sections_unreadable", str(exc))
    for label, path, target_name in (
        ("sync_meta", sync_meta_path, "sync_meta"),
        ("latest", latest_path, "latest"),
        ("source_meta", source_meta_path, "source_meta"),
    ):
        if not path.is_file():
            continue
        try:
            loaded = json.loads(path.read_text(encoding="utf-8"))
            if not isinstance(loaded, dict):
                issue(f"{label}_not_object", f"{path.name} must contain a JSON object")
            elif target_name == "sync_meta":
                sync_meta = loaded
            elif target_name == "latest":
                latest = loaded
            else:
                source_meta = loaded
        except (OSError, json.JSONDecodeError) as exc:
            issue(f"{label}_unreadable", str(exc))

    if index_path.is_file():
        counts = index.get("counts") or {}
        if not isinstance(counts, dict):
            issue("index_counts", "index.counts is not an object")
            counts = {}
        if not isinstance(index.get("documents"), list):
            issue("index_documents", "index.documents is not a list")
        else:
            if int(counts.get("manifestFiles") or -1) != len(index["documents"]):
                issue(
                    "index_manifest_count",
                    f"counts.manifestFiles={counts.get('manifestFiles')} != documents={len(index['documents'])}",
                )
            for document in index["documents"]:
                if not isinstance(document, dict):
                    issue("index_document_not_object", "index.documents contains a non-object entry")
                    continue
                relative = str(document.get("relativePath") or "")
                local_path = Path(kb_root / relative) if relative else Path(str(document.get("localPath") or ""))
                if not relative and not str(document.get("localPath") or ""):
                    issue("missing_document", f"document has no relativePath/localPath: {document.get('id')}")
                    continue
                if not local_path.is_file():
                    issue("missing_document", f"document file missing: {local_path}")
                    continue
                expected = str(document.get("sha256") or "")
                if expected and sha256_file(local_path) != expected:
                    issue("document_hash_mismatch", str(local_path))
        if int(counts.get("chunks") or -1) != len(sections):
            issue("chunk_count_mismatch", f"counts.chunks={counts.get('chunks')} != sections={len(sections)}")

    for record in sections:
        if not record.get("citation"):
            issue("section_citation_missing", str(record.get("chunkId") or ""))
        source_path = str(record.get("sourcePath") or "")
        if source_path and not source_path.startswith(("http://", "https://")):
            if not Path(source_path).exists() and not record.get("relativePath"):
                issue("section_source_missing", source_path)
        if record.get("evidenceLevel") == "primary":
            relative = str(record.get("relativePath") or "")
            if not relative or not (kb_root / relative).is_file():
                issue("primary_source_missing", str(record.get("chunkId") or ""))

    cached_bundle_path = kb_root / "03-检索/source/plaza-bundle.js"
    if source_meta_path.is_file() and not cached_bundle_path.is_file():
        issue("missing_cached_bundle", f"cached bundle missing: {cached_bundle_path}")
    if source_meta and cached_bundle_path.is_file():
        cached_sha = sha256_file(cached_bundle_path)
        recorded = str(source_meta.get("bundleSha256") or "")
        if recorded and recorded != cached_sha:
            issue("bundle_hash_mismatch", f"source-meta.bundleSha256={recorded} != cached bundle {cached_sha}")

    expected = _expected_sync_hashes(kb_root, skill_root)
    actual_hashes = {
        "indexSha256": expected["indexSha256"],
        "sectionsSha256": expected["sectionsSha256"],
        "pricingSha256": expected["pricingSha256"],
        "calculatorMatrixSha256": expected["calculatorMatrixSha256"],
        "solutionsSha256": expected["solutionsSha256"],
        "canonicalClaimsSha256": expected["canonicalClaimsSha256"],
    }
    for field in ("indexSha256", "sectionsSha256", "pricingSha256", "calculatorMatrixSha256", "solutionsSha256", "canonicalClaimsSha256"):
        recorded = str(sync_meta.get(field) or "")
        if recorded != actual_hashes[field] or not recorded:
            issue(
                f"sync_meta_{field}",
                f"sync-meta.{field}={recorded or '<empty>'} != actual {actual_hashes[field] or '<empty>'}",
            )
    if int(sync_meta.get("knowledgePages") or -1) != int(expected["knowledgePages"]):
        issue("sync_meta_knowledgePages", f"sync-meta.knowledgePages={sync_meta.get('knowledgePages')} != actual {expected['knowledgePages']}")
    if int(sync_meta.get("canonicalClaims") or -1) != int(expected["canonicalClaims"]):
        issue("sync_meta_canonicalClaims", f"sync-meta.canonicalClaims={sync_meta.get('canonicalClaims')} != actual {expected['canonicalClaims']}")

    runtime = (latest.get("runtimeMirror") or {}) if isinstance(latest, dict) else {}
    for field in ("indexSha256", "sectionsSha256", "pricingSha256", "calculatorMatrixSha256", "solutionsSha256", "canonicalClaimsSha256"):
        recorded = str(runtime.get(field) or "")
        if recorded != actual_hashes[field] or not recorded:
            issue(
                f"latest_{field}",
                f"latest-sync.runtimeMirror.{field}={recorded or '<empty>'} != actual {actual_hashes[field] or '<empty>'}",
            )
    if isinstance(latest, dict) and latest.get("ok") is not True:
        issue("latest_not_ok", f"latest-sync.ok={latest.get('ok')!r}")

    mirror_index = references / "index.json"
    mirror_sections = references / "sections.jsonl"
    mirror_index_equal = mirror_index.is_file() and index_path.is_file() and sha256_file(mirror_index) == sha256_file(index_path)
    mirror_sections_equal = mirror_sections.is_file() and sections_path.is_file() and sha256_file(mirror_sections) == sha256_file(sections_path)
    if not mirror_index_equal:
        issue("mirror_index_drift", "skill references/index.json differs from 03-检索/index.json")
    if not mirror_sections_equal:
        issue("mirror_sections_drift", "skill references/sections.jsonl differs from 03-检索/sections.jsonl")

    for source_name, mirror_name, code in (
        ("pricing.json", "pricing.json", "mirror_pricing_drift"),
        ("calculator-matrix.json", "calculator-matrix.json", "mirror_calculator_matrix_drift"),
        ("solutions.jsonl", "solutions.jsonl", "mirror_solutions_drift"),
    ):
        source_file = kb_root / "03-检索" / source_name
        mirror_file = references / mirror_name
        if source_file.is_file() and (not mirror_file.is_file() or sha256_file(source_file) != sha256_file(mirror_file)):
            issue(code, f"skill references/{mirror_name} differs from 03-检索/{source_name}")
    source_claims_file = kb_root / "06-治理/canonical-claims.jsonl"
    mirror_claims_file = references / "canonical-claims.jsonl"
    if source_claims_file.is_file() and (
        not mirror_claims_file.is_file() or sha256_file(source_claims_file) != sha256_file(mirror_claims_file)
    ):
        issue("mirror_canonical_claims_drift", "skill references/canonical-claims.jsonl differs from 06-治理/canonical-claims.jsonl")

    knowledge_dir = references / "knowledge"
    source_knowledge = kb_root / "02-知识"
    if source_knowledge.is_dir():
        for source_page in sorted(source_knowledge.glob("*.md")):
            mirror_page = knowledge_dir / source_page.name
            if not mirror_page.is_file() or sha256_file(mirror_page) != sha256_file(source_page):
                issue("mirror_knowledge_drift", source_page.name)
        if knowledge_dir.is_dir():
            for mirror_page in sorted(knowledge_dir.glob("*.md")):
                if not (source_knowledge / mirror_page.name).is_file():
                    issue("mirror_knowledge_extra", mirror_page.name)

    script_drift: list[str] = []
    for name in MIRROR_SCRIPTS:
        source_script = kb_root / "03-检索" / name
        mirror_script = skill_root / "scripts" / name
        if source_script.is_file() and mirror_script.is_file() and sha256_file(source_script) != sha256_file(mirror_script):
            script_drift.append(name)

    return {
        "consistent": not issues,
        "issues": issues,
        "hashes": actual_hashes,
        "syncMeta": {
            "mirroredAt": sync_meta.get("mirroredAt") or "",
            "indexSha256": sync_meta.get("indexSha256") or "",
            "sectionsSha256": sync_meta.get("sectionsSha256") or "",
        },
        "counts": index.get("counts") or {},
        "bundle": {
            "cachedSha256": sha256_file(kb_root / "03-检索/source/plaza-bundle.js") if (kb_root / "03-检索/source/plaza-bundle.js").is_file() else "",
            "recordedSha256": source_meta.get("bundleSha256") or "",
        },
        "mirror": {
            "indexEqual": mirror_index_equal,
            "sectionsEqual": mirror_sections_equal,
        },
        "scriptDrift": script_drift,
    }


# ---------------------------------------------------------------------------
# Planning and transactional promotion
# ---------------------------------------------------------------------------


@dataclass
class PlannedFile:
    data: bytes
    mode: int = 0o644
    action: str = "updated"
    after_sha256: str = ""

    def __post_init__(self) -> None:
        if not self.after_sha256:
            self.after_sha256 = sha256_bytes(self.data)


@dataclass
class RefreshPaths:
    host_root: Path
    state_root: Path
    base_url: str

    @property
    def kb_root(self) -> Path:
        return self.host_root / DEFAULT_KB_REL

    @property
    def skill_root(self) -> Path:
        return self.host_root / DEFAULT_SKILL_REL

    @property
    def sync_script(self) -> Path:
        return self.kb_root / "03-检索/sync_plaza.py"


def _plan_from_staging(paths: RefreshPaths, stage_host: Path) -> tuple[dict[str, PlannedFile], list[str]]:
    planned: dict[str, PlannedFile] = {}
    deleted: list[str] = []
    for rel_dir in (DEFAULT_KB_REL, DEFAULT_SKILL_REL):
        stage_dir = stage_host / rel_dir
        prod_dir = paths.host_root / rel_dir
        if not stage_dir.is_dir():
            continue
        for staged in sorted(stage_dir.rglob("*")):
            if not staged.is_file():
                continue
            relative = staged.relative_to(stage_host)
            if _skip_relative(relative):
                continue
            destination = paths.host_root / relative
            data = staged.read_bytes()
            mode = staged.stat().st_mode & 0o777
            if not destination.is_file():
                planned[str(relative)] = PlannedFile(data, mode, "added")
            elif sha256_file(destination) != sha256_bytes(data):
                planned[str(relative)] = PlannedFile(data, mode, "updated")
    # Mirror knowledge pages are a true mirror: pages removed from 02-知识 must disappear.
    stage_knowledge = stage_host / DEFAULT_SKILL_REL / "references/knowledge"
    prod_knowledge = paths.skill_root / "references/knowledge"
    if stage_knowledge.is_dir() and prod_knowledge.is_dir():
        stage_names = {path.name for path in stage_knowledge.glob("*.md")}
        for existing in sorted(prod_knowledge.glob("*.md")):
            if existing.name not in stage_names:
                deleted.append(str(existing.relative_to(paths.host_root)))
    return planned, deleted


def _normalize_stage_paths(stage_host: Path, host_root: Path) -> int:
    """Rewrite staging absolute paths to production paths in text artifacts."""
    stage_text = str(stage_host.resolve())
    prod_text = str(host_root.resolve())
    replacements = {(stage_text).encode("utf-8"): prod_text.encode("utf-8")}
    raw_stage = str(stage_host)
    if raw_stage != stage_text:
        replacements[raw_stage.encode("utf-8")] = prod_text.encode("utf-8")
    rewritten = 0
    for rel_dir in (DEFAULT_KB_REL, DEFAULT_SKILL_REL):
        root = stage_host / rel_dir
        if not root.is_dir():
            continue
        for path in root.rglob("*"):
            if not path.is_file() or path.suffix.lower() not in TEXT_SUFFIXES:
                continue
            data = path.read_bytes()
            updated = data
            for old, new in replacements.items():
                if old in updated:
                    updated = updated.replace(old, new)
            if updated != data:
                path.write_bytes(updated)
                rewritten += 1
    return rewritten


def _mirror_metadata(
    kb_root: Path,
    skill_root: Path,
    *,
    path_kb_root: Path | None = None,
    path_skill_root: Path | None = None,
    mirrored_at: str | None = None,
    include_scripts: bool = False,
) -> tuple[dict[str, bytes], dict[str, bytes]]:
    """Build fresh sync-meta.json and latest-sync.json bytes for a snapshot.

    ``kb_root`` / ``skill_root`` are the directories whose bytes are hashed;
    ``path_kb_root`` / ``path_skill_root`` are the absolute paths recorded in
    metadata (staging hashes staged bytes but records production paths).
    """
    path_kb_root = path_kb_root or kb_root
    path_skill_root = path_skill_root or skill_root
    references = skill_root / "references"
    expected = _expected_sync_hashes(kb_root, skill_root)
    sync_meta_path = references / "sync-meta.json"
    existing_meta: dict[str, Any] = {}
    if sync_meta_path.is_file():
        try:
            existing_meta = json.loads(sync_meta_path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            existing_meta = {}
    sync_meta = {
        "mirroredAt": mirrored_at or existing_meta.get("mirroredAt") or now_iso(),
        "sourceIndex": str(path_kb_root / "03-检索/index.json"),
        "sourceSections": str(path_kb_root / "03-检索/sections.jsonl"),
        **expected,
    }
    latest_path = kb_root / "03-检索/latest-sync.json"
    latest: dict[str, Any] = {}
    if latest_path.is_file():
        try:
            latest = json.loads(latest_path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            latest = {}
    runtime = {
        "skillRoot": str(path_skill_root),
        "mirroredAt": sync_meta["mirroredAt"],
        "sourceIndex": str(path_kb_root / "03-检索/index.json"),
        "sourceSections": str(path_kb_root / "03-检索/sections.jsonl"),
        **{key: expected[key] for key in (
            "indexSha256", "sectionsSha256", "canonicalClaimsSha256", "canonicalClaims",
            "knowledgePages", "pricingSha256", "calculatorMatrixSha256", "solutionsSha256",
        )},
    }
    latest["runtimeMirror"] = runtime
    for key in ("catalog", "manifest", "index", "sections"):
        value = str(latest.get(key) or "")
        if value:
            suffix = Path(value).name
            if key == "catalog":
                latest[key] = str(path_kb_root / "01-原始材料" / suffix)
            elif key == "manifest":
                latest[key] = str(path_kb_root / "01-原始材料" / suffix)
            elif key == "index":
                latest[key] = str(path_kb_root / "03-检索" / suffix)
            elif key == "sections":
                latest[key] = str(path_kb_root / "03-检索" / suffix)
    # Optional script sync is only used by the full-sync staging pass; the
    # production mirror preserves whatever formatting compaction is present.
    if include_scripts:
        for name in MIRROR_SCRIPTS:
            source_script = kb_root / "03-检索" / name
            dest_script = skill_root / "scripts" / name
            if source_script.is_file():
                dest_script.parent.mkdir(parents=True, exist_ok=True)
                atomic_write(dest_script, source_script.read_bytes(), mode=source_script.stat().st_mode & 0o777)
    return {"references/sync-meta.json": json_bytes(sync_meta)}, {"03-检索/latest-sync.json": json_bytes(latest)}


def _apply_metadata_to_stage(stage_host: Path, host_root: Path, *, include_scripts: bool = False) -> None:
    stage_kb = stage_host / DEFAULT_KB_REL
    stage_skill = stage_host / DEFAULT_SKILL_REL
    prod_host = host_root.resolve()
    sync_meta_updates, latest_updates = _mirror_metadata(
        stage_kb,
        stage_skill,
        path_kb_root=prod_host / DEFAULT_KB_REL,
        path_skill_root=prod_host / DEFAULT_SKILL_REL,
        mirrored_at=None,
        include_scripts=include_scripts,
    )
    for rel, data in sync_meta_updates.items():
        atomic_write(stage_skill / "references" / Path(rel).name, data)
    for rel, data in latest_updates.items():
        atomic_write(stage_kb / "03-检索" / Path(rel).name, data)


def _run_search_smoke(skill_root: Path) -> list[dict[str, Any]]:
    script = skill_root / "scripts/search_knowledge.py"
    if not script.is_file():
        return [{"query": "*", "ok": False, "error": f"missing script {script}"}]
    env = dict(os.environ)
    env.pop("OPENCLAW_CACHE_DIR", None)
    results: list[dict[str, Any]] = []
    for query, expectation in SEARCH_SMOKE_QUERIES:
        proc = subprocess.run(
            [sys.executable, str(script), query, "--json", "--limit", "3"],
            capture_output=True, text=True, timeout=60, env=env, check=False,
        )
        ok = proc.returncode == 0
        payload: dict[str, Any] = {}
        if ok:
            try:
                payload = json.loads(proc.stdout)
            except json.JSONDecodeError:
                ok = False
        if ok and payload.get("status") != "ok":
            ok = False
        if ok and expectation == "canonical_claims" and not payload.get("canonicalClaims"):
            ok = False
        if ok and expectation == "results" and not payload.get("results"):
            ok = False
        results.append({
            "query": query,
            "ok": ok,
            "status": payload.get("status") or ("error" if not ok else "ok"),
            "route": payload.get("route") or "",
            "error": (proc.stderr or "").strip()[:300],
        })
    return results


def _restore_existing_mirror_scripts(stage_skill: Path, prod_skill_root: Path) -> None:
    """Keep installed compact mirror scripts unchanged in the staged tree.

    ``sync_plaza.py`` copies the larger ``03-检索`` source copies into the
    mirror during a full sync. Preserve an already-installed mirror script
    byte-for-byte; a missing mirror script still receives the source copy.
    """
    for name in MIRROR_SCRIPTS:
        source = prod_skill_root / "scripts" / name
        if source.is_file():
            destination = stage_skill / "scripts" / name
            atomic_write(destination, source.read_bytes(), mode=source.stat().st_mode & 0o777)


def _build_stage_sync(paths: RefreshPaths, *, offline: bool, timeout: float) -> Path:
    """Run the existing sync_plaza.py inside a private staging tree."""
    state_tmp = paths.state_root / "tmp"
    state_tmp.mkdir(parents=True, exist_ok=True)
    stage = Path(tempfile.mkdtemp(prefix="plaza-stage-", dir=state_tmp))
    stage_host = stage / "OH-WorkSpace"
    stage_kb = stage_host / DEFAULT_KB_REL
    stage_skill = stage_host / DEFAULT_SKILL_REL
    if not paths.sync_script.is_file():
        raise RefreshError(EXIT_STATE, f"sync_plaza.py not found: {paths.sync_script}")
    _copy_tree_filtered(paths.kb_root, stage_kb)
    _copy_tree_filtered(paths.skill_root, stage_skill)
    if not stage_kb.joinpath("03-检索/sync_plaza.py").is_file():
        raise RefreshError(EXIT_STATE, "staged sync_plaza.py missing")
    extractor = stage_kb / "03-检索/bin/pdfkit-extract"
    if extractor.is_file():
        extractor.chmod(extractor.stat().st_mode | 0o111)
    command = [
        sys.executable,
        str(stage_kb / "03-检索/sync_plaza.py"),
        "--json",
        "--base-url",
        paths.base_url,
    ]
    if offline:
        command.append("--offline")
    try:
        proc = subprocess.run(command, capture_output=True, text=True, timeout=timeout, check=False)
    except subprocess.TimeoutExpired as exc:
        raise RefreshError(EXIT_PROMOTE, f"staged sync_plaza.py timed out after {timeout}s") from exc
    if proc.returncode != 0:
        tail = (proc.stderr or proc.stdout or "").strip()[-600:]
        raise RefreshError(EXIT_PROMOTE, f"staged sync_plaza.py failed with exit {proc.returncode}: {tail}")
    try:
        payload = json.loads(proc.stdout)
    except json.JSONDecodeError as exc:
        raise RefreshError(EXIT_PROMOTE, f"staged sync_plaza.py returned non-JSON output: {exc}") from exc
    if payload.get("ok") is not True:
        raise RefreshError(EXIT_PROMOTE, f"staged sync_plaza.py reported failure: {payload.get('error') or payload}")
    if not (stage_kb / "03-检索/index.json").is_file() or not (stage_kb / "03-检索/sections.jsonl").is_file():
        raise RefreshError(EXIT_PROMOTE, "staged sync produced no index/sections")
    _normalize_stage_paths(stage_host, paths.host_root)
    _restore_existing_mirror_scripts(stage_skill, paths.skill_root)
    _apply_metadata_to_stage(stage_host, paths.host_root, include_scripts=False)
    return stage_host


def _repair_plan(paths: RefreshPaths) -> tuple[dict[str, PlannedFile], list[str]]:
    """Plan a metadata/mirror-only repair from existing valid source files."""
    kb_root = paths.kb_root
    skill_root = paths.skill_root
    references = skill_root / "references"
    planned: dict[str, PlannedFile] = {}

    def plan_copy(source: Path, destination: Path) -> None:
        if not source.is_file():
            return
        data = source.read_bytes()
        mode = source.stat().st_mode & 0o777
        if not destination.is_file():
            planned[str(destination.relative_to(paths.host_root))] = PlannedFile(data, mode, "added")
        elif sha256_file(destination) != sha256_bytes(data):
            planned[str(destination.relative_to(paths.host_root))] = PlannedFile(data, mode, "updated")

    for name in ("index.json", "sections.jsonl"):
        plan_copy(kb_root / "03-检索" / name, references / name)
    for name in ("pricing.json", "calculator-matrix.json", "solutions.jsonl"):
        plan_copy(kb_root / "03-检索" / name, references / name)
    plan_copy(kb_root / "06-治理/canonical-claims.jsonl", references / "canonical-claims.jsonl")
    for source_page in sorted((kb_root / "02-知识").glob("*.md")):
        plan_copy(source_page, references / "knowledge" / source_page.name)

    existing_meta = {}
    if (references / "sync-meta.json").is_file():
        try:
            existing_meta = json.loads((references / "sync-meta.json").read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            existing_meta = {}
    mirrored_at = str(existing_meta.get("mirroredAt") or "") or now_iso()
    # Build metadata against the *source* snapshot (mirror files may still be stale).
    expected = _expected_sync_hashes(kb_root, skill_root)
    # If planned copies change mirror files, hashes must be computed from planned bytes.
    for rel, item in planned.items():
        suffix = Path(rel).name
        if rel.startswith(str(DEFAULT_SKILL_REL / "references")):
            if suffix == "pricing.json":
                expected["pricingSha256"] = item.after_sha256
            elif suffix == "calculator-matrix.json":
                expected["calculatorMatrixSha256"] = item.after_sha256
            elif suffix == "solutions.jsonl":
                expected["solutionsSha256"] = item.after_sha256
            elif suffix == "canonical-claims.jsonl":
                expected["canonicalClaimsSha256"] = item.after_sha256
                expected["canonicalClaims"] = len([line for line in item.data.decode("utf-8").splitlines() if line.strip()])
            elif rel.endswith("references/knowledge/" + suffix):
                pass
    # Knowledge page count after planned copies equals source page count.
    if (kb_root / "02-知识").is_dir():
        expected["knowledgePages"] = len(list((kb_root / "02-知识").glob("*.md")))

    sync_meta = {
        "mirroredAt": mirrored_at,
        "sourceIndex": str(kb_root / "03-检索/index.json"),
        "sourceSections": str(kb_root / "03-检索/sections.jsonl"),
        **expected,
    }
    sync_meta_rel = str((references / "sync-meta.json").relative_to(paths.host_root))
    planned[sync_meta_rel] = PlannedFile(json_bytes(sync_meta), 0o644, "updated")
    planned[sync_meta_rel].action = "updated" if (references / "sync-meta.json").is_file() else "added"

    latest_path = kb_root / "03-检索/latest-sync.json"
    latest: dict[str, Any] = {}
    if latest_path.is_file():
        try:
            latest = json.loads(latest_path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError):
            latest = {}
    latest["runtimeMirror"] = {
        "skillRoot": str(skill_root),
        "mirroredAt": mirrored_at,
        "sourceIndex": str(kb_root / "03-检索/index.json"),
        "sourceSections": str(kb_root / "03-检索/sections.jsonl"),
        **{key: expected[key] for key in (
            "indexSha256", "sectionsSha256", "canonicalClaimsSha256", "canonicalClaims",
            "knowledgePages", "pricingSha256", "calculatorMatrixSha256", "solutionsSha256",
        )},
    }
    latest_rel = str(latest_path.relative_to(paths.host_root))
    planned[latest_rel] = PlannedFile(
        json_bytes(latest), 0o644, "updated" if latest_path.is_file() else "added"
    )
    # Drop unchanged entries so plan/diff stays minimal.
    minimal: dict[str, PlannedFile] = {}
    for rel, item in planned.items():
        dest = paths.host_root / rel
        if dest.is_file() and sha256_file(dest) == item.after_sha256:
            continue
        minimal[rel] = item

    # Mirror knowledge is exact: pages removed from 02-知识 must disappear too.
    # Only prune when the source directory exists so a partial local delete
    # cannot wipe the mirror.
    deleted: list[str] = []
    source_knowledge = kb_root / "02-知识"
    prod_knowledge = references / "knowledge"
    if source_knowledge.is_dir() and prod_knowledge.is_dir():
        source_pages = {page.name for page in source_knowledge.glob("*.md")}
        for page in sorted(prod_knowledge.glob("*.md")):
            if page.name not in source_pages:
                deleted.append(str(page.relative_to(paths.host_root)))
    return minimal, deleted


def _source_core_valid(paths: RefreshPaths) -> tuple[bool, list[str]]:
    """Check that source index/sections are self-consistent (mirror hash metadata ignored)."""
    reasons: list[str] = []
    index_path = paths.kb_root / "03-检索/index.json"
    sections_path = paths.kb_root / "03-检索/sections.jsonl"
    if not index_path.is_file() or not sections_path.is_file():
        return False, ["index.json or sections.jsonl missing"]
    try:
        index = json.loads(index_path.read_text(encoding="utf-8"))
        sections = _load_jsonl(sections_path)
    except (OSError, json.JSONDecodeError) as exc:
        return False, [f"source index unreadable: {exc}"]
    if not isinstance(index, dict):
        return False, ["index.json is not an object"]
    if not isinstance(sections, list) or any(not isinstance(item, dict) for item in sections):
        return False, ["sections.jsonl is not a list of objects"]
    counts = index.get("counts") or {}
    if not isinstance(counts, dict):
        return False, ["index.counts is not an object"]
    if int(counts.get("chunks") or -1) != len(sections):
        reasons.append(f"counts.chunks={counts.get('chunks')} != sections={len(sections)}")
    documents = index.get("documents")
    if not isinstance(documents, list):
        reasons.append("documents is not a list")
    else:
        if int(counts.get("manifestFiles") or -1) != len(documents):
            reasons.append("counts.manifestFiles != documents length")
        for document in documents:
            if not isinstance(document, dict):
                reasons.append("documents contains a non-object entry")
                continue
            local = str(document.get("localPath") or "")
            if not local or not Path(local).is_file():
                reasons.append(f"missing document {local}")
                continue
            expected = str(document.get("sha256") or "")
            if expected and sha256_file(Path(local)) != expected:
                reasons.append(f"document hash mismatch {local}")
    for record in sections:
        if not record.get("citation"):
            reasons.append(f"missing citation {record.get('chunkId')}")
            break
    return not reasons, reasons


def _order_plan_items(plan: dict[str, PlannedFile]) -> list[str]:
    def key(rel: str) -> tuple[int, str]:
        name = Path(rel).name
        if name == "sync-meta.json":
            return (9, rel)
        if name == "latest-sync.json":
            return (8, rel)
        if rel.startswith(str(DEFAULT_SKILL_REL)):
            return (7, rel)
        if name in {"catalog.jsonl", "manifest.jsonl"}:
            return (2, rel)
        if name in {"index.json", "sections.jsonl"}:
            return (3, rel)
        if name in {"00-索引.md", "04-变更记录.md", "sync-errors.json", "source-meta.json", "plaza.html", "plaza-bundle.js"}:
            return (4, rel)
        if "/text/" in rel:
            return (1, rel)
        return (0, rel)

    return sorted(plan, key=key)


def _promote(
    paths: RefreshPaths,
    plan: dict[str, PlannedFile],
    deleted: list[str],
    *,
    run_id: str,
    summary: dict[str, Any],
) -> dict[str, Any]:
    """Backup, atomically apply, verify; roll back on any error."""
    run_dir = paths.state_root / "runs" / run_id
    backup_dir = run_dir / "backup"
    backup_dir.mkdir(parents=True, exist_ok=True)
    entries: list[dict[str, Any]] = []
    for rel in [*_order_plan_items(plan), *sorted(deleted)]:
        destination = paths.host_root / rel
        entry: dict[str, Any] = {
            "path": rel,
            "action": "deleted" if rel in deleted else plan[rel].action,
            "afterSha256": "" if rel in deleted else plan[rel].after_sha256,
            "beforeSha256": "",
            "existed": destination.is_file(),
        }
        if destination.is_file():
            data = destination.read_bytes()
            entry["beforeSha256"] = sha256_bytes(data)
            entry["beforeMode"] = destination.stat().st_mode & 0o777
            backup_path = backup_dir / rel
            backup_path.parent.mkdir(parents=True, exist_ok=True)
            atomic_write(backup_path, data)
        entries.append(entry)
    atomic_write(run_dir / "plan.json", json_bytes({"runId": run_id, "entries": entries, "summary": summary}))
    before = {"runId": run_id, "entries": entries}
    atomic_write(run_dir / "before.json", json_bytes(before))

    def restore(entries_to_restore: Iterable[dict[str, Any]]) -> None:
        for entry in entries_to_restore:
            destination = paths.host_root / entry["path"]
            if not entry["existed"]:
                destination.unlink(missing_ok=True)
                continue
            backup_path = backup_dir / entry["path"]
            if not backup_path.is_file():
                raise RefreshError(EXIT_ROLLBACK, f"backup missing during restore: {entry['path']}")
            atomic_write(destination, backup_path.read_bytes(), mode=int(entry.get("beforeMode") or 0o644))

    applied: list[dict[str, Any]] = []
    try:
        for entry in entries:
            destination = paths.host_root / entry["path"]
            if entry["action"] == "deleted":
                destination.unlink(missing_ok=True)
            else:
                item = plan[entry["path"]]
                destination.parent.mkdir(parents=True, exist_ok=True)
                atomic_write(destination, item.data, mode=item.mode)
                if sha256_file(destination) != item.after_sha256:
                    raise RefreshError(EXIT_PROMOTE, f"post-write hash mismatch: {entry['path']}")
            applied.append(entry)
    except Exception as exc:  # noqa: BLE001 - must restore before surfacing failure
        try:
            restore(reversed(applied))
        except Exception as rollback_exc:  # noqa: BLE001
            raise RefreshError(
                EXIT_ROLLBACK,
                f"promotion failed ({exc}); rollback also failed ({rollback_exc})",
            ) from exc
        if isinstance(exc, RefreshError):
            raise
        raise RefreshError(EXIT_PROMOTE, f"promotion failed and was rolled back: {type(exc).__name__}: {exc}") from exc

    state = verify_local_state(paths.kb_root, paths.skill_root)
    if not state["consistent"]:
        try:
            restore(entries)
        except Exception as rollback_exc:  # noqa: BLE001
            raise RefreshError(EXIT_ROLLBACK, f"post-promotion verification failed and rollback failed: {rollback_exc}")
        raise RefreshError(
            EXIT_PROMOTE,
            "post-promotion verification failed; production files were restored",
            detail={"issues": state["issues"][:20]},
        )
    summary = {
        "ok": True,
        **summary,
        "runId": run_id,
        "changed": bool(entries),
        "changedFiles": len(entries),
        "files": [{"path": entry["path"], "action": entry["action"], "afterSha256": entry["afterSha256"]} for entry in entries],
        "mirror": state["mirror"],
        "mirrorConsistent": True,
        "scriptDrift": state["scriptDrift"],
        "verifiedAt": now_iso(),
    }
    atomic_write(run_dir / "summary.json", json_bytes(summary))
    atomic_write(paths.state_root / "latest.json", json_bytes(summary))
    ledger = paths.state_root / "ledger.jsonl"
    ledger.parent.mkdir(parents=True, exist_ok=True)
    record = {
        "runId": run_id,
        "status": summary.get("status"),
        "changedFiles": len(entries),
        "upstreamBundleSha256": summary.get("upstreamBundleSha256", ""),
        "finishedAt": now_iso(),
    }
    fd = os.open(ledger, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
    try:
        os.write(fd, (json.dumps(record, ensure_ascii=False, separators=(",", ":")) + "\n").encode("utf-8"))
    finally:
        os.close(fd)
    return summary


def _acquire_lock(lock_path: Path, *, exclusive: bool, timeout_seconds: float) -> int:
    lock_path.parent.mkdir(parents=True, exist_ok=True)
    handle = os.open(lock_path, os.O_RDWR | os.O_CREAT, 0o600)
    flags = fcntl.LOCK_EX if exclusive else fcntl.LOCK_SH
    deadline = time.monotonic() + max(0.1, timeout_seconds)
    while True:
        try:
            fcntl.flock(handle, flags | fcntl.LOCK_NB)
            return handle
        except BlockingIOError:
            if time.monotonic() >= deadline:
                os.close(handle)
                raise RefreshError(EXIT_LOCK, f"could not acquire refresh lock within {timeout_seconds}s")
            time.sleep(0.05)


def _release_lock(handle: int) -> None:
    try:
        fcntl.flock(handle, fcntl.LOCK_UN)
    finally:
        os.close(handle)


def _sync_impl(
    paths: RefreshPaths,
    *,
    dry_run: bool,
    offline: bool,
    sync_timeout: float,
    lock_timeout: float,
    html_timeout: float = 20.0,
    bundle_timeout: float = 90.0,
) -> dict[str, Any]:
    started = time.monotonic()
    lock_handle = None if dry_run else _acquire_lock(paths.state_root / ".lock", exclusive=True, timeout_seconds=lock_timeout)
    try:
        local = verify_local_state(paths.kb_root, paths.skill_root)
        upstream: dict[str, Any] = {}
        if offline:
            bundle_file = paths.kb_root / "03-检索/source/plaza-bundle.js"
            if not bundle_file.is_file():
                raise RefreshError(EXIT_SOURCE, "offline mode requires cached source/plaza-bundle.js")
            upstream = {
                "plazaUrl": f"{paths.base_url.rstrip('/')}/plaza",
                "bundleUrl": "(offline cached bundle)",
                "bundleBytes": bundle_file.stat().st_size,
                "bundleSha256": sha256_file(bundle_file),
                "offline": True,
            }
        else:
            upstream = fetch_upstream(paths.base_url, html_timeout=html_timeout, bundle_timeout=bundle_timeout)
        cached_bundle = str(local["bundle"]["cachedSha256"] or "")
        upstream_changed = bool(cached_bundle) and cached_bundle != upstream["bundleSha256"]
        if not cached_bundle:
            upstream_changed = True
        result: dict[str, Any] = {
            "ok": True,
            "dryRun": dry_run,
            "offline": offline,
            "upstreamBundleUrl": upstream["bundleUrl"],
            "upstreamBundleSha256": upstream["bundleSha256"],
            "cachedBundleSha256": cached_bundle,
            "upstreamChanged": upstream_changed,
            "localBefore": {
                "consistent": local["consistent"],
                "issues": local["issues"],
                "counts": local["counts"],
                "scriptDrift": local["scriptDrift"],
            },
        }
        if not upstream_changed and local["consistent"]:
            result.update({
                "status": "noop",
                "changed": False,
                "mirrorConsistent": True,
                "changedFiles": 0,
                "durationMs": round((time.monotonic() - started) * 1000),
            })
            if not dry_run:
                paths.state_root.mkdir(parents=True, exist_ok=True)
                atomic_write(paths.state_root / "latest.json", json_bytes(result))
            return result

        # Unchanged upstream + only metadata/mirror drift: repair without re-download.
        if not upstream_changed and not local["consistent"]:
            core_valid, core_reasons = _source_core_valid(paths)
            repairable = all(
                str(item.get("code") or "") in REPAIRABLE_LOCAL_ISSUE_CODES
                for item in local["issues"]
            )
            if core_valid and repairable:
                repair_plan, repair_deleted = _repair_plan(paths)
                if not repair_plan and not repair_deleted:
                    raise RefreshError(
                        EXIT_STATE,
                        "local snapshot is inconsistent but produced no safe repair plan",
                        detail={"issues": local["issues"]},
                    )
                if dry_run:
                    result.update({
                        "status": "repair_available",
                        "changed": False,
                        "wouldChange": True,
                        "mirrorConsistent": False,
                        "changedFiles": len(repair_plan) + len(repair_deleted),
                        "files": [{"path": rel, "action": item.action} for rel, item in sorted(repair_plan.items())]
                                 + [{"path": rel, "action": "deleted"} for rel in repair_deleted],
                        "durationMs": round((time.monotonic() - started) * 1000),
                    })
                    return result
                summary = _promote(
                    paths, repair_plan, repair_deleted,
                    run_id=run_id_now(),
                    summary={
                        "status": "repaired",
                        "dryRun": False,
                        "offline": offline,
                        "upstreamBundleUrl": upstream["bundleUrl"],
                        "upstreamBundleSha256": upstream["bundleSha256"],
                        "upstreamChanged": False,
                        "repairedLocalMetadata": True,
                        "beforeIssues": local["issues"],
                    },
                )
                summary["durationMs"] = round((time.monotonic() - started) * 1000)
                return summary
            result["coreValid"] = core_valid
            if not core_valid:
                result["coreReasons"] = core_reasons
            result["nonRepairableIssues"] = [
                item for item in local["issues"]
                if str(item.get("code") or "") not in REPAIRABLE_LOCAL_ISSUE_CODES
            ]

        # Full sync in staging (bundle changed or source data invalid).
        stage_host = _build_stage_sync(paths, offline=offline, timeout=sync_timeout)
        try:
            stage_kb = stage_host / DEFAULT_KB_REL
            stage_skill = stage_host / DEFAULT_SKILL_REL
            stage_state = verify_local_state(stage_kb, stage_skill)
            smoke = _run_search_smoke(stage_skill)
            if not stage_state["consistent"]:
                raise RefreshError(
                    EXIT_PROMOTE,
                    "staged snapshot failed consistency verification",
                    detail={"issues": stage_state["issues"][:20]},
                )
            if not all(item["ok"] for item in smoke):
                raise RefreshError(
                    EXIT_PROMOTE,
                    "staged mirror failed search smoke tests",
                    detail={"smoke": smoke},
                )
            plan, deleted = _plan_from_staging(paths, stage_host)
            stage_counts = stage_state["counts"]
            would_change = bool(plan or deleted)
            result.update({
                "status": "ok",
                "changed": (not dry_run) and would_change,
                "wouldChange": would_change,
                "mirrorConsistent": True,
                "changedFiles": len(plan) + len(deleted),
                "countsBefore": local["counts"],
                "countsAfter": stage_counts,
                "searchSmoke": smoke,
                "files": [{"path": rel, "action": item.action} for rel, item in sorted(plan.items())]
                         + [{"path": rel, "action": "deleted"} for rel in deleted],
            })
            if dry_run:
                result["status"] = "update_available"
                result["durationMs"] = round((time.monotonic() - started) * 1000)
                return result
            summary = _promote(
                paths, plan, deleted,
                run_id=run_id_now(),
                summary={
                    "status": "ok",
                    "dryRun": False,
                    "offline": offline,
                    "upstreamBundleUrl": upstream["bundleUrl"],
                    "upstreamBundleSha256": upstream["bundleSha256"],
                    "upstreamChanged": upstream_changed,
                    "countsBefore": local["counts"],
                    "countsAfter": stage_counts,
                    "searchSmoke": smoke,
                },
            )
            summary["durationMs"] = round((time.monotonic() - started) * 1000)
            return summary
        finally:
            shutil.rmtree(stage_host.parent, ignore_errors=True)
    finally:
        if lock_handle is not None:
            _release_lock(lock_handle)


def rollback(paths: RefreshPaths, run_id: str) -> dict[str, Any]:
    run_id = _validate_run_id(run_id)
    run_dir = paths.state_root / "runs" / run_id
    lock_handle = _acquire_lock(paths.state_root / ".lock", exclusive=True, timeout_seconds=60.0)
    try:
        before = read_json(run_dir / "before.json", code=EXIT_ROLLBACK)
        entries = before.get("entries") or []
        backup_dir = run_dir / "backup"
        restored = []
        for entry in reversed(entries):
            rel = str(entry.get("path") or "")
            destination = _safe_production_path(paths.host_root, rel)
            if not entry.get("existed"):
                destination.unlink(missing_ok=True)
                restored.append({"path": rel, "action": "removed"})
                continue
            backup_path = backup_dir / rel
            if not backup_path.is_file():
                raise RefreshError(EXIT_ROLLBACK, f"backup missing: {rel}")
            data = backup_path.read_bytes()
            expected = str(entry.get("beforeSha256") or "")
            if expected and sha256_bytes(data) != expected:
                raise RefreshError(EXIT_ROLLBACK, f"backup hash mismatch: {rel}")
            atomic_write(destination, data, mode=int(entry.get("beforeMode") or 0o644))
            if expected and sha256_file(destination) != expected:
                raise RefreshError(EXIT_ROLLBACK, f"post-rollback hash mismatch: {rel}")
            restored.append({"path": rel, "action": "restored", "sha256": expected})
        payload = {"ok": True, "status": "rolled_back", "runId": run_id, "restored": restored, "at": now_iso()}
        atomic_write(run_dir / "rollback.json", json_bytes(payload))
        return payload
    finally:
        _release_lock(lock_handle)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)

    def add_common(target: argparse.ArgumentParser) -> None:
        target.add_argument("--host-root", default=os.environ.get("OPENCLAW_HOST_ROOT") or str(DEFAULT_HOST_ROOT))
        target.add_argument("--state-root", default=os.environ.get("PLAZA_REFRESH_STATE_ROOT") or str(DEFAULT_STATE_ROOT))
        target.add_argument("--base-url", default=os.environ.get("PLAZA_BASE_URL") or DEFAULT_BASE_URL)
        target.add_argument("--json", action="store_true")

    verify = sub.add_parser("verify", help="check local snapshot/mirror consistency (read-only)")
    add_common(verify)
    verify.add_argument("--offline", action="store_true", help="skip live bundle hash fetch")
    verify.add_argument("--require-current", action="store_true", help="fail when live bundle differs from cached bundle")
    verify.add_argument("--html-timeout", type=float, default=20.0)
    verify.add_argument("--bundle-timeout", type=float, default=90.0)

    sync = sub.add_parser("sync", help="refresh the knowledge base from the plaza SPA")
    add_common(sync)
    sync.add_argument("--dry-run", action="store_true")
    sync.add_argument("--offline", action="store_true")
    sync.add_argument("--sync-timeout", type=float, default=900.0)
    sync.add_argument("--lock-timeout", type=float, default=900.0)
    sync.add_argument("--html-timeout", type=float, default=20.0)
    sync.add_argument("--bundle-timeout", type=float, default=90.0)

    roll = sub.add_parser("rollback", help="restore a previous sync run from its backup")
    add_common(roll)
    roll.add_argument("--run-id", required=True)
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    paths = RefreshPaths(
        host_root=Path(args.host_root).expanduser(),
        state_root=Path(args.state_root).expanduser(),
        base_url=args.base_url,
    )
    try:
        if args.command == "verify":
            local = verify_local_state(paths.kb_root, paths.skill_root)
            upstream_info: dict[str, Any] = {}
            upstream_ok = True
            if not args.offline:
                try:
                    upstream = fetch_upstream(paths.base_url, html_timeout=args.html_timeout, bundle_timeout=args.bundle_timeout)
                    cached = local["bundle"]["cachedSha256"]
                    upstream_info = {**upstream, "cachedSha256": cached, "upstreamChanged": cached != upstream["bundleSha256"]}
                except RefreshError as exc:
                    upstream_ok = False
                    upstream_info = {"error": exc.message}
            result = {
                "ok": bool(local["consistent"]) and upstream_ok,
                "status": "consistent" if local["consistent"] else "inconsistent",
                "consistent": local["consistent"],
                "issues": local["issues"],
                "counts": local["counts"],
                "syncMeta": local["syncMeta"],
                "bundle": local["bundle"],
                "mirror": local["mirror"],
                "scriptDrift": local["scriptDrift"],
                "upstream": upstream_info,
            }
            if args.json:
                print(json.dumps(result, ensure_ascii=False, indent=2))
            else:
                print(json.dumps(result, ensure_ascii=False))
            if not upstream_ok:
                return EXIT_SOURCE
            if not local["consistent"]:
                return EXIT_STATE
            if args.require_current and upstream_info.get("upstreamChanged") is True:
                return EXIT_STATE
            return EXIT_OK
        if args.command == "sync":
            # fetch_upstream defaults are applied in _sync_impl; pass timeouts via wrapper attrs
            result = _sync_impl(
                paths,
                dry_run=args.dry_run,
                offline=args.offline,
                sync_timeout=args.sync_timeout,
                lock_timeout=args.lock_timeout,
                html_timeout=args.html_timeout,
                bundle_timeout=args.bundle_timeout,
            )
            if args.json:
                print(json.dumps(result, ensure_ascii=False, indent=2))
            else:
                print(json.dumps(result, ensure_ascii=False))
            return EXIT_OK if result.get("ok") else EXIT_PROMOTE
        if args.command == "rollback":
            result = rollback(paths, args.run_id)
            print(json.dumps(result, ensure_ascii=False, indent=2) if args.json else json.dumps(result, ensure_ascii=False))
            return EXIT_OK
    except RefreshError as exc:
        payload = {"ok": False, "status": "failed", "error": exc.message, "code": exc.code}
        if exc.detail is not None:
            payload["detail"] = exc.detail
        if getattr(args, "json", False):
            print(json.dumps(payload, ensure_ascii=False, indent=2))
        else:
            print(f"failed: {exc.message}", file=sys.stderr)
        return exc.code
    parser.error(f"unknown command: {args.command}")
    return EXIT_USAGE


if __name__ == "__main__":
    raise SystemExit(main())
