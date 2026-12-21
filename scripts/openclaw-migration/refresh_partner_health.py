#!/usr/bin/env python3
"""Refresh mobile-partner-intel health data from the published weekly Partner Dashboard batch.

What this script owns
---------------------
- ``partner-health-data.csv`` (columns partner,team,pm,v23,v24,v25,v26,orders,custs)
  in the same unit/format consumed by ``mobile-partner-intel/scripts/partner_health.py``.
- ``partner-health-data.meta.json`` next to the CSV, carrying data date, batch id,
  source hashes and change evidence.

What this script deliberately does NOT do
-----------------------------------------
- It never rewrites ``partner-level-progress.csv``. The weekly Partner Dashboard
  batch has ``dt`` = 报备创建日期 (not 签约日期) and misses it for a large share of
  rows, so quarterly progress cannot be computed from it without guessing.
- It never edits ``partner_health.py`` or any runtime/permission configuration.
- It only consumes *published* batches: the STEP5 manifest, the combined
  DASHBOARD_INDEX manifest and a successful DWS delivery record must all agree.

The pipeline is fail-closed: any missing/conflicting hash, schema problem, stale
or regressed data date, or unexpected large drop leaves the previous CSV untouched.
"""
from __future__ import annotations

import argparse
import csv
import datetime as dt
import fcntl
import hashlib
import importlib.util
import io
import json
import os
import re
import shutil
import sys
import tempfile
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Iterable

TZ_NAME = "Asia/Shanghai"
DEFAULT_HOST_ROOT = Path("/Users/shujianda/Desktop/OH-WorkSpace")
DEFAULT_DASHBOARD_ROOT = Path("/Users/shujianda/Desktop/Partner Dashboard")
DEFAULT_CANONICAL_ROOT = Path("/Users/shujianda/Documents/伙伴签单考核数据/canonical")
DEFAULT_SKILL_REFS = (
    DEFAULT_HOST_ROOT
    / "octobus/agent-compose/examples/agent-compose/openclaw-migration"
    / "skills/mobile-partner-intel/references"
)
DEFAULT_STATE_ROOT = (
    DEFAULT_HOST_ROOT / "octobus/.tmp/openclaw-migration/partner-health"
)

HEALTH_CSV = "partner-health-data.csv"
LEVEL_CSV = "partner-level-progress.csv"
META_JSON = "partner-health-data.meta.json"
HEALTH_COLUMNS = ["partner", "team", "pm", "v23", "v24", "v25", "v26", "orders", "custs"]
UNKNOWN_PARTNER = "未识别伙伴"
UNKNOWN_TEAM = "-"
YEARS = (2023, 2024, 2025, 2026)
WAN = 10_000.0
STEP5_MANIFEST_RE = re.compile(r"^合作伙伴签单业绩看板_(\d{8})\.manifest\.json$")
COMBINED_MANIFEST_RE = re.compile(r"^华东区域销售组伙伴业务看板_(\d{8})\.manifest\.json$")

EXIT_OK = 0
EXIT_USAGE = 2
EXIT_SOURCE = 3
EXIT_LOCK = 4
EXIT_GUARD = 5
EXIT_WRITE = 6
EXIT_ROLLBACK = 7


class RefreshError(RuntimeError):
    """Structured failure carrying a stable exit code."""

    def __init__(self, code: int, message: str, *, detail: Any = None):
        super().__init__(message)
        self.code = code
        self.message = message
        self.detail = detail


def now_iso() -> str:
    return dt.datetime.now(dt.timezone(dt.timedelta(hours=8))).isoformat(timespec="seconds")


def run_id_now() -> str:
    return dt.datetime.now().strftime("%Y%m%dT%H%M%S%f") + f"-{os.getpid()}"


RUN_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.-]*$")


def _validate_run_id(run_id: str) -> str:
    if not run_id or not RUN_ID_RE.match(run_id) or ".." in run_id:
        raise RefreshError(EXIT_USAGE, f"invalid run id: {run_id!r}")
    return run_id


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for block in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def read_json(path: Path, *, code: int = EXIT_SOURCE) -> Any:
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError as exc:
        raise RefreshError(code, f"required file missing: {path}") from exc
    except (OSError, json.JSONDecodeError) as exc:
        raise RefreshError(code, f"cannot read JSON {path}: {exc}") from exc


def read_json_object(path: Path, *, code: int = EXIT_SOURCE) -> dict[str, Any]:
    payload = read_json(path, code=code)
    if not isinstance(payload, dict):
        raise RefreshError(code, f"JSON root must be an object: {path}")
    return payload


def _dict(value: Any) -> dict[str, Any]:
    return value if isinstance(value, dict) else {}


def atomic_write(path: Path, data: bytes, *, mode: int = 0o644) -> None:
    """Write bytes via temp file + fsync + os.replace in the destination directory."""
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


def json_bytes(value: Any, *, pretty: bool = True) -> bytes:
    if pretty:
        return (json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n").encode("utf-8")
    return (json.dumps(value, ensure_ascii=False, separators=(",", ":"), sort_keys=True) + "\n").encode("utf-8")


@dataclass
class PublishedBatch:
    data_date: str
    compact_date: str
    batch_id: str
    data_path: Path
    data_sha256: str
    output_path: Path
    output_sha256: str
    step5_manifest: Path
    step5_manifest_sha256: str
    combined_manifest: Path
    combined_manifest_sha256: str
    dws_record: Path
    dws_sha256: str
    delivery_record: Path | None = None
    delivery_sha256: str = ""
    canonical_path: Path | None = None
    canonical_sha256: str = ""

    def as_dict(self) -> dict[str, Any]:
        return {
            "dataDate": self.data_date,
            "batchId": self.batch_id,
            "data": str(self.data_path),
            "dataSha256": self.data_sha256,
            "output": str(self.output_path),
            "outputSha256": self.output_sha256,
            "step5Manifest": str(self.step5_manifest),
            "step5ManifestSha256": self.step5_manifest_sha256,
            "combinedManifest": str(self.combined_manifest),
            "combinedManifestSha256": self.combined_manifest_sha256,
            "dwsRecord": str(self.dws_record),
            "dwsSha256": self.dws_sha256,
            "deliveryRecord": str(self.delivery_record) if self.delivery_record else "",
            "deliverySha256": self.delivery_sha256,
            "canonicalData": str(self.canonical_path) if self.canonical_path else "",
            "canonicalSha256": self.canonical_sha256,
        }


def _iso_from_compact(compact: str) -> str:
    return f"{compact[:4]}-{compact[4:6]}-{compact[6:8]}"


def _validate_manifest_links(
    *,
    dashboard_root: Path,
    compact: str,
    data_date: str,
    data_sha: str,
    output_sha: str,
    step5_manifest_path: Path,
) -> tuple[Path, str, Path | None, str, Path, str]:
    """Validate combined manifest + DWS/delivery records for one published date."""
    index_dir = dashboard_root / "DASHBOARD_INDEX/output"
    combined_manifest = index_dir / f"华东区域销售组伙伴业务看板_{compact}.manifest.json"
    if not combined_manifest.is_file():
        raise RefreshError(EXIT_SOURCE, f"combined manifest missing: {combined_manifest}")
    combined_sha = sha256_file(combined_manifest)
    combined = read_json_object(combined_manifest)
    if str(combined.get("dataDate") or "") != data_date:
        raise RefreshError(
            EXIT_SOURCE,
            f"combined manifest dataDate mismatch: {combined.get('dataDate')!r} != {data_date}",
        )
    inventory = combined.get("sourceInventory") or []
    if not isinstance(inventory, list):
        raise RefreshError(EXIT_SOURCE, "combined manifest sourceInventory is not a list")
    d1 = next((item for item in inventory if isinstance(item, dict) and item.get("role") == "d1_canonical"), None)
    if not d1:
        raise RefreshError(EXIT_SOURCE, "combined manifest has no d1_canonical source entry")
    if str(d1.get("sha256") or "") != data_sha:
        raise RefreshError(
            EXIT_SOURCE,
            "combined manifest d1_canonical sha256 does not match STEP5 data_sha256",
        )
    order = combined.get("order") or []
    if not isinstance(order, list):
        raise RefreshError(EXIT_SOURCE, "combined manifest order is not a list")
    board1 = next((item for item in order if isinstance(item, dict) and item.get("id") == "board1"), None)
    if not board1:
        raise RefreshError(EXIT_SOURCE, "combined manifest has no board1 order entry")
    if str(board1.get("sourceSha256") or "") != output_sha:
        raise RefreshError(
            EXIT_SOURCE,
            "combined manifest board1 sourceSha256 does not match STEP5 output_sha256",
        )
    if str(board1.get("sourceManifest") or "") != str(step5_manifest_path):
        raise RefreshError(EXIT_SOURCE, "combined manifest board1 sourceManifest does not point at STEP5 manifest")
    combined_output = Path(str(combined.get("output") or ""))
    if not combined_output.is_file():
        raise RefreshError(EXIT_SOURCE, f"combined dashboard output missing: {combined_output}")
    expected_combined_sha = str(combined.get("outputSha256") or "")
    if sha256_file(combined_output) != expected_combined_sha:
        raise RefreshError(EXIT_SOURCE, "combined manifest outputSha256 does not match combined output HTML")

    mmdd = compact[4:8]
    dws_record = index_dir / f"伙伴运营看板-{mmdd}.dws.json"
    if not dws_record.is_file():
        raise RefreshError(EXIT_SOURCE, f"published delivery record missing: {dws_record}")
    dws = read_json_object(dws_record)
    if str(dws.get("status") or "") != "SUCCESS" or dws.get("dryRun") is True:
        raise RefreshError(EXIT_SOURCE, f"DWS delivery is not a successful live send: {dws_record}")
    if str(dws.get("sha256") or "") != str(combined.get("outputSha256") or ""):
        raise RefreshError(EXIT_SOURCE, "DWS delivery sha256 does not match combined manifest outputSha256")
    dws_sha = sha256_file(dws_record)

    delivery_record = index_dir / f"伙伴运营看板-{mmdd}.delivery.json"
    delivery_sha = ""
    if delivery_record.is_file():
        delivery = read_json_object(delivery_record)
        if str(delivery.get("sendDecision") or "") not in {"", "SEND_READY"}:
            raise RefreshError(EXIT_SOURCE, f"delivery record is not SEND_READY: {delivery_record}")
        if str(delivery.get("sha256") or "") != str(combined.get("outputSha256") or ""):
            raise RefreshError(EXIT_SOURCE, "delivery record sha256 does not match combined manifest outputSha256")
        delivery_sha = sha256_file(delivery_record)
    else:
        delivery_record = None
    return combined_manifest, combined_sha, delivery_record, delivery_sha, dws_record, dws_sha


def _find_batch_data(
    *,
    manifest_data_sha: str,
    data_date: str,
    dashboard_root: Path,
    canonical_root: Path | None,
) -> tuple[Path, str]:
    """Locate the exact processed JSON bytes referenced by a STEP5 manifest.

    Prefer the live processed JSON; if a newer unpublished batch has already
    replaced it, fall back to the canonical shelf snapshot with the same SHA-256.
    """
    processed = dashboard_root / "STEP5_PARTNER_PERSPECTIVE/data/processed/partner_dashboard_data.json"
    if processed.is_file() and sha256_file(processed) == manifest_data_sha:
        return processed, "processed"
    if canonical_root is None:
        raise RefreshError(EXIT_SOURCE, "processed data hash does not match manifest and no canonical snapshots available")
    candidates: list[Path] = []
    snapshots = canonical_root / "snapshots"
    if snapshots.is_dir():
        year, month, day = (int(part) for part in data_date.split("-"))
        prefix = f"{year}年{month}月{day}日_"
        candidates.extend(sorted(snapshots.glob(f"{prefix}*partner_dashboard_data.json"), reverse=True))
        candidates.extend(sorted((path for path in snapshots.glob("*partner_dashboard_data.json") if path not in candidates), reverse=True))
    current = canonical_root / "partner_dashboard_data.json"
    if current.is_file() and current not in candidates:
        candidates.insert(0, current)
    for candidate in candidates:
        if candidate.is_file() and sha256_file(candidate) == manifest_data_sha:
            return candidate, "canonical_snapshot"
    raise RefreshError(
        EXIT_SOURCE,
        "no processed or canonical snapshot file matches manifest data_sha256",
        detail={"manifestDataSha256": manifest_data_sha, "dataDate": data_date},
    )


def discover_published_batch(
    dashboard_root: Path,
    canonical_root: Path | None = None,
) -> tuple[PublishedBatch, dict[str, Any]]:
    """Return the newest fully published weekly batch plus diagnostics.

    A batch counts as published only when:
      * STEP5 manifest hashes match the output HTML and the data JSON;
      * the combined DASHBOARD_INDEX manifest references both hashes;
      * a live DWS delivery record for 伙伴运营看板-MMDD reports SUCCESS.
    If a newer batch exists in the warehouse but has not been delivered yet,
    the latest delivered batch is selected (its data is read from the canonical
    snapshot when the live processed JSON has already moved on).
    """
    step5_output = dashboard_root / "STEP5_PARTNER_PERSPECTIVE/output"
    if not step5_output.is_dir():
        raise RefreshError(EXIT_SOURCE, f"STEP5 output directory missing: {step5_output}")
    candidates: list[tuple[str, Path]] = []
    for path in sorted(step5_output.glob("合作伙伴签单业绩看板_*.manifest.json")):
        match = STEP5_MANIFEST_RE.match(path.name)
        if match:
            candidates.append((match.group(1), path))
    if not candidates:
        raise RefreshError(EXIT_SOURCE, f"no STEP5 dashboard manifest found under {step5_output}")
    candidates.sort(key=lambda item: item[0], reverse=True)

    rejected: list[dict[str, str]] = []
    unpublished: list[dict[str, str]] = []
    for compact, manifest_path in candidates:
        data_date = _iso_from_compact(compact)
        try:
            manifest = read_json_object(manifest_path)
            manifest_sha = sha256_file(manifest_path)
            data_sha = str(manifest.get("data_sha256") or "")
            output_sha = str(manifest.get("output_sha256") or "")
            if not data_sha or not output_sha:
                raise RefreshError(EXIT_SOURCE, "STEP5 manifest lacks data_sha256/output_sha256")
            output_path = Path(str(manifest.get("output") or ""))
            if not output_path.is_file():
                raise RefreshError(EXIT_SOURCE, f"STEP5 output HTML missing: {output_path}")
            if sha256_file(output_path) != output_sha:
                raise RefreshError(EXIT_SOURCE, "STEP5 output_sha256 does not match output HTML")
            data_path, data_origin = _find_batch_data(
                manifest_data_sha=data_sha,
                data_date=data_date,
                dashboard_root=dashboard_root,
                canonical_root=canonical_root,
            )
            try:
                row_count = int(manifest.get("row_count") or 0)
            except (TypeError, ValueError) as exc:
                raise RefreshError(EXIT_SOURCE, "STEP5 manifest row_count is not an integer") from exc
            if row_count <= 0:
                raise RefreshError(EXIT_SOURCE, "STEP5 manifest row_count must be positive")
            data = read_json_object(data_path)
            rows = data.get("rows")
            if not isinstance(rows, list) or not rows:
                raise RefreshError(EXIT_SOURCE, "STEP5 data has no rows")
            if row_count != len(rows):
                raise RefreshError(EXIT_SOURCE, f"STEP5 manifest row_count {row_count} != actual rows {len(rows)}")
            meta = data.get("meta") or {}
            if str(meta.get("dataDate") or "") not in {"", data_date}:
                raise RefreshError(
                    EXIT_SOURCE,
                    f"processed JSON meta.dataDate {meta.get('dataDate')!r} != manifest date {data_date}",
                )
            combined_manifest, combined_sha, delivery_record, delivery_sha, dws_record, dws_sha = (
                _validate_manifest_links(
                    dashboard_root=dashboard_root,
                    compact=compact,
                    data_date=data_date,
                    data_sha=data_sha,
                    output_sha=output_sha,
                    step5_manifest_path=manifest_path,
                )
            )
            canonical_path = data_path if data_origin != "processed" else None
            canonical_sha = data_sha if canonical_path else ""
            if canonical_path is None and canonical_root is not None:
                canonical_current = canonical_root / "partner_dashboard_data.json"
                if canonical_current.is_file() and sha256_file(canonical_current) == data_sha:
                    canonical_path = canonical_current
                    canonical_sha = data_sha
            batch_id = str(meta.get("shelfBatch") or "").strip() or f"{data_date} published batch"
            batch = PublishedBatch(
                data_date=data_date,
                compact_date=compact,
                batch_id=batch_id,
                data_path=data_path,
                data_sha256=data_sha,
                output_path=output_path,
                output_sha256=output_sha,
                step5_manifest=manifest_path,
                step5_manifest_sha256=manifest_sha,
                combined_manifest=combined_manifest,
                combined_manifest_sha256=combined_sha,
                dws_record=dws_record,
                dws_sha256=dws_sha,
                delivery_record=delivery_record,
                delivery_sha256=delivery_sha,
                canonical_path=canonical_path,
                canonical_sha256=canonical_sha,
            )
            diagnostics: dict[str, Any] = {
                "candidateDates": [item[0] for item in candidates],
                "newerUnpublished": unpublished,
                "rejectedCandidates": rejected,
                "dataOrigin": data_origin,
            }
            return batch, diagnostics
        except RefreshError as exc:
            message = exc.message
            if (
                "combined manifest missing" in message
                or "published delivery record missing" in message
                or "not a successful live send" in message
                or "no d1_canonical" in message
                or "no board1" in message
            ):
                unpublished.append({"date": data_date, "path": str(manifest_path), "reason": message})
            else:
                rejected.append({"date": data_date, "path": str(manifest_path), "error": message})
            continue
    detail = {"unpublished": unpublished, "rejected": rejected}
    reasons = [f"{item['date']}: {item['error']}" for item in rejected[:3]]
    reasons += [f"{item['date']}: {item['reason']}" for item in unpublished[:3]]
    suffix = f": {'; '.join(reasons)}" if reasons else ""
    raise RefreshError(
        EXIT_SOURCE,
        "no fully published STEP5 batch validated (manifest + combined index + successful DWS delivery)" + suffix,
        detail=detail,
    )


def load_batch_data(batch: PublishedBatch) -> dict[str, Any]:
    data = read_json_object(batch.data_path)
    rows = data.get("rows")
    if not isinstance(rows, list) or not rows:
        raise RefreshError(EXIT_SOURCE, "processed partner data contains no rows")
    meta = data.get("meta") or {}
    if not isinstance(meta, dict):
        raise RefreshError(EXIT_SOURCE, "processed partner data meta is not an object")
    for key in ("dataDate", "shelfBatch", "shelfUpdatedAt"):
        if not str(meta.get(key) or "").strip():
            raise RefreshError(EXIT_SOURCE, f"processed partner data meta missing {key}")
    if str(meta.get("dataDate")) != batch.data_date:
        raise RefreshError(EXIT_SOURCE, "processed data meta.dataDate does not match published batch")
    required = ("y", "amt", "p", "c", "g", "m", "lv", "pid")
    missing = {key: 0 for key in required}
    bad_year = 0
    bad_amount = 0
    for row in rows:
        if not isinstance(row, dict):
            raise RefreshError(EXIT_SOURCE, "processed partner data row is not an object")
        for key in required:
            if key not in row:
                missing[key] += 1
        year = str(row.get("y") or "")
        if year not in {str(item) for item in YEARS}:
            bad_year += 1
        try:
            float(row.get("amt"))
        except (TypeError, ValueError):
            bad_amount += 1
    for key, count in missing.items():
        if count:
            # ``pid`` and ``lv`` cannot be empty-key missing because they exist as keys,
            # but every required key must be present on every row.
            raise RefreshError(EXIT_SOURCE, f"processed partner data rows missing field {key!r}: {count}")
    if bad_year or bad_amount:
        raise RefreshError(
            EXIT_SOURCE,
            f"processed partner data has invalid rows: bad_year={bad_year} bad_amount={bad_amount}",
        )
    return data


@dataclass
class PartnerAggregate:
    years: dict[int, float] = field(default_factory=lambda: {year: 0.0 for year in YEARS})
    orders: int = 0
    order_keys: set[str] = field(default_factory=set)
    customers: set[str] = field(default_factory=set)
    teams: dict[str, int] = field(default_factory=dict)
    pms: dict[str, int] = field(default_factory=dict)


def aggregate_health(rows: Iterable[dict[str, Any]]) -> tuple[dict[str, PartnerAggregate], dict[str, Any]]:
    """Aggregate raw STEP5 rows into the legacy partner-health-data.csv schema."""
    rows = list(rows)
    aggregates: dict[str, PartnerAggregate] = {}
    excluded_unknown_rows = 0
    excluded_unknown_amount = 0.0
    excluded_unknown_by_year: dict[str, dict[str, float | int]] = {
        str(year): {"rows": 0, "amountYuan": 0.0} for year in YEARS
    }
    excluded_blank_rows = 0
    non_positive_rows = 0
    for index, row in enumerate(rows):
        name = str(row.get("p") or "").strip()
        try:
            amount = float(row.get("amt") or 0)
        except (TypeError, ValueError):
            non_positive_rows += 1
            continue
        if amount <= 0:
            non_positive_rows += 1
            continue
        if not name:
            excluded_blank_rows += 1
            continue
        if name == UNKNOWN_PARTNER:
            excluded_unknown_rows += 1
            excluded_unknown_amount += amount
            try:
                unknown_year = str(int(str(row.get("y") or "")))
            except ValueError:
                unknown_year = ""
            if unknown_year in excluded_unknown_by_year:
                bucket = excluded_unknown_by_year[unknown_year]
                bucket["rows"] = int(bucket["rows"]) + 1
                bucket["amountYuan"] = round(float(bucket["amountYuan"]) + amount, 2)
            continue
        item = aggregates.setdefault(name, PartnerAggregate())
        try:
            year = int(str(row.get("y") or ""))
        except ValueError:
            year = 0
        if year in YEARS:
            item.years[year] += amount
        item.orders += 1
        pid = str(row.get("pid") or "").strip()
        item.order_keys.add(pid if pid else f"row:{index}")
        customer = str(row.get("c") or "").strip()
        if customer:
            item.customers.add(customer)
        team = str(row.get("g") or "").strip()
        if team and team != UNKNOWN_TEAM:
            item.teams[team] = item.teams.get(team, 0) + 1
        pm = str(row.get("m") or "").strip()
        if pm:
            item.pms[pm] = item.pms.get(pm, 0) + 1
    stats = {
        "inputRows": len(rows),
        "partners": len(aggregates),
        "excludedUnknownRows": excluded_unknown_rows,
        "excludedUnknownAmountYuan": round(excluded_unknown_amount, 2),
        "excludedUnknownByYear": excluded_unknown_by_year,
        "excludedBlankPartnerRows": excluded_blank_rows,
        "nonPositiveAmountRows": non_positive_rows,
    }
    return aggregates, stats


def _most_common(counts: dict[str, int]) -> str:
    if not counts:
        return ""
    # deterministic: highest count, then lexicographically smallest name
    return min(counts.items(), key=lambda kv: (-kv[1], kv[0]))[0]


def build_health_records(aggregates: dict[str, PartnerAggregate]) -> list[dict[str, Any]]:
    records: list[dict[str, Any]] = []
    for name in sorted(aggregates):
        item = aggregates[name]
        records.append({
            "partner": name,
            "team": _most_common(item.teams),
            "pm": _most_common(item.pms),
            "v23": round(item.years[2023] / WAN, 2),
            "v24": round(item.years[2024] / WAN, 2),
            "v25": round(item.years[2025] / WAN, 2),
            "v26": round(item.years[2026] / WAN, 2),
            # Distinct project/order id counts; fallback per-row when pid is absent.
            "orders": len(item.order_keys),
            "custs": len(item.customers),
        })
    return records


def render_health_csv(records: list[dict[str, Any]]) -> bytes:
    buffer = io.StringIO(newline="")
    writer = csv.writer(buffer)
    writer.writerow(HEALTH_COLUMNS)
    for record in records:
        writer.writerow([record[column] for column in HEALTH_COLUMNS])
    return buffer.getvalue().encode("utf-8")


def read_health_csv(data: bytes) -> list[dict[str, str]]:
    text = data.decode("utf-8-sig")
    return list(csv.DictReader(io.StringIO(text)))


def row_totals(rows: Iterable[dict[str, Any]]) -> dict[str, float | int]:
    totals: dict[str, float | int] = {f"v{str(year)[2:]}": 0.0 for year in YEARS}
    totals["orders"] = 0
    totals["custs"] = 0
    for row in rows:
        for key in ("v23", "v24", "v25", "v26"):
            try:
                totals[key] = float(totals[key]) + float(row.get(key) or 0)
            except (TypeError, ValueError):
                continue
        try:
            totals["orders"] = int(totals["orders"]) + int(float(row.get("orders") or 0))
        except (TypeError, ValueError):
            pass
        try:
            totals["custs"] = int(totals["custs"]) + int(float(row.get("custs") or 0))
        except (TypeError, ValueError):
            pass
    totals["v23"] = round(float(totals["v23"]), 2)
    totals["v24"] = round(float(totals["v24"]), 2)
    totals["v25"] = round(float(totals["v25"]), 2)
    totals["v26"] = round(float(totals["v26"]), 2)
    return totals


def load_partner_health_grade(skill_scripts: Path | None) -> Callable[[dict[str, Any]], str] | None:
    """Load grade_of from the real consumer if present, so change evidence uses consumer logic."""
    if not skill_scripts:
        return None
    script = skill_scripts / "partner_health.py"
    if not script.is_file():
        return None
    try:
        spec = importlib.util.spec_from_file_location("_mobile_partner_health_consumer", script)
        if not spec or not spec.loader:
            return None
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        grade = getattr(module, "grade_of", None)
        return grade if callable(grade) else None
    except Exception:  # noqa: BLE001 - grade evidence is advisory, never blocks the refresh
        return None


def _grade_distribution(rows: Iterable[dict[str, Any]], grade_fn: Callable[[dict[str, Any]], str] | None) -> dict[str, int] | None:
    if grade_fn is None:
        return None
    counts: dict[str, int] = {}
    for row in rows:
        by_year: dict[int, float] = {}
        for year in YEARS:
            try:
                value = float(row.get(f"v{str(year)[2:]}") or 0)
            except (TypeError, ValueError):
                value = 0.0
            if value:
                by_year[year] = value
        orders = int(float(row.get("orders") or 0))
        custs = int(float(row.get("custs") or 0))
        payload = {
            "by_year": by_year,
            "orders": orders,
            "custs": set(range(custs)),
            "teams": {},
            "pms": {},
        }
        try:
            grade = grade_fn(payload)
        except Exception:  # noqa: BLE001
            grade = "?"
        counts[grade] = counts.get(grade, 0) + 1
    return dict(sorted(counts.items()))


def assess_level_progress(data: dict[str, Any]) -> dict[str, Any]:
    rows = data.get("rows") or []
    with_dt = sum(1 for row in rows if str(row.get("dt") or "").strip())
    missing_by_year: dict[str, dict[str, float | int]] = {}
    for year in YEARS:
        year_rows = [row for row in rows if str(row.get("y")) == str(year)]
        missing = [row for row in year_rows if not str(row.get("dt") or "").strip()]
        missing_by_year[str(year)] = {
            "rows": len(year_rows),
            "missingDtRows": len(missing),
            "missingDtAmountYuan": round(sum(float(row.get("amt") or 0) for row in missing), 2),
        }
    return {
        "status": "blocked_missing_field",
        "requiredField": "签约日期(day)",
        "missingFields": ["签约日期(day)"],
        "reason": (
            "The weekly STEP5 batch has no signing date. Its `dt` field is 报备创建日期 "
            "(per STEP5 DATA_DICTIONARY) and is blank for many rows, so it cannot be used "
            "to derive quarterly signing amounts without guessing."
        ),
        "evidence": {
            "rows": len(rows),
            "rowsWithDt": with_dt,
            "rowsMissingDt": len(rows) - with_dt,
            "missingDtAmountYuan": round(sum(float(row.get("amt") or 0) for row in rows if not str(row.get("dt") or "").strip()), 2),
            "missingByYear": missing_by_year,
            "levelValues": sorted({str(row.get("lv") or "") for row in rows if str(row.get("lv") or "")}),
        },
        "optionalPaths": [
            "Ask partner operations to add 签约日期 (or 确收日期) to the weekly 非直签产出明细表 export, then extend this pipeline to emit partner-level-progress.csv.",
            "Refresh 订单信息-CRM.csv and 订单信息-商城.csv exports on a schedule (currently last written 2026-05-09) and run the legacy aggregation.",
            "For 商城 orders only, query the read-only Wanzhong order API through query_order_flow.py; CRM orders still need a CRM export or API.",
        ],
        "untouched": True,
    }


def check_guards(
    *,
    old_rows: list[dict[str, Any]],
    new_rows: list[dict[str, Any]],
    previous_meta: dict[str, Any] | None,
    new_date: str,
    max_partner_drop_pct: float,
    max_amount_drop_pct: float,
    allow_large_change: bool,
) -> list[str]:
    failures: list[str] = []
    if previous_meta:
        prev_date = str(previous_meta.get("dataDate") or "")
        if prev_date and new_date < prev_date:
            failures.append(f"data date regression: {new_date} < {prev_date}")
    if not new_rows:
        failures.append("new health data has zero partners")
        return failures
    if not old_rows:
        return failures
    old_partners = {str(row.get("partner") or "") for row in old_rows}
    new_partners = {str(row.get("partner") or "") for row in new_rows}
    removed = sorted(old_partners - new_partners)
    drop_pct = (len(removed) / len(old_partners) * 100.0) if old_partners else 0.0
    if drop_pct > max_partner_drop_pct:
        failures.append(
            f"partner count drop {drop_pct:.2f}% exceeds {max_partner_drop_pct:.2f}% ({len(removed)} of {len(old_partners)} removed)"
        )
    old_totals = row_totals(old_rows)
    new_totals = row_totals(new_rows)
    for key in ("v23", "v24", "v25", "v26"):
        before = float(old_totals[key])
        after = float(new_totals[key])
        if before <= 0:
            continue
        change = (after - before) / before * 100.0
        if change < -max_amount_drop_pct:
            failures.append(
                f"{key} total drop {change:.2f}% exceeds {max_amount_drop_pct:.2f}% ({before:.2f} -> {after:.2f} 万元)"
            )
    return failures


def compute_change_evidence(
    *,
    batch: PublishedBatch,
    new_records: list[dict[str, Any]],
    old_rows: list[dict[str, Any]],
    old_meta: dict[str, Any] | None,
    new_csv_sha: str,
    old_csv_sha: str,
    grade_fn: Callable[[dict[str, Any]], str] | None,
) -> dict[str, Any]:
    old_partners = {str(row.get("partner") or "") for row in old_rows}
    new_partners = {str(row.get("partner") or "") for row in new_records}
    added = sorted(new_partners - old_partners)
    removed = sorted(old_partners - new_partners)
    old_totals = row_totals(old_rows)
    new_totals = row_totals(new_records)
    year_delta: dict[str, dict[str, float]] = {}
    for key in ("v23", "v24", "v25", "v26"):
        before = float(old_totals[key])
        after = float(new_totals[key])
        year_delta[key] = {
            "before": round(before, 2),
            "after": round(after, 2),
            "delta": round(after - before, 2),
            "pct": round((after - before) / before * 100.0, 2) if before else 0.0,
        }
    return {
        "dataDate": batch.data_date,
        "batchId": batch.batch_id,
        "previousDataDate": str(old_meta.get("dataDate")) if old_meta else "",
        "previousCsvSha256": old_csv_sha,
        "newCsvSha256": new_csv_sha,
        "partners": {
            "before": len(old_partners),
            "after": len(new_partners),
            "added": len(added),
            "removed": len(removed),
            "removedSample": removed[:20],
            "addedSample": added[:20],
        },
        "totals": year_delta,
        "orders": {"before": int(old_totals["orders"]), "after": int(new_totals["orders"])},
        "customers": {"before": int(old_totals["custs"]), "after": int(new_totals["custs"])},
        "grades": {
            "before": _grade_distribution(old_rows, grade_fn),
            "after": _grade_distribution(new_records, grade_fn),
        },
    }


@dataclass
class RefreshPaths:
    dashboard_root: Path
    skill_references: Path
    canonical_root: Path | None
    state_root: Path

    @property
    def health_csv(self) -> Path:
        return self.skill_references / HEALTH_CSV

    @property
    def level_csv(self) -> Path:
        return self.skill_references / LEVEL_CSV

    @property
    def meta_json(self) -> Path:
        return self.skill_references / META_JSON

    @property
    def skill_scripts(self) -> Path:
        return self.skill_references.parent / "scripts"


def evaluate(paths: RefreshPaths, *, allow_large_change: bool = False, max_partner_drop_pct: float = 10.0,
             max_amount_drop_pct: float = 10.0) -> dict[str, Any]:
    """Discover/validate source, build records and compare to current files without writing."""
    batch, diagnostics = discover_published_batch(paths.dashboard_root, paths.canonical_root)
    data = load_batch_data(batch)
    aggregates, stats = aggregate_health(data.get("rows") or [])
    records = build_health_records(aggregates)
    new_csv = render_health_csv(records)
    new_csv_sha = sha256_bytes(new_csv)
    old_csv = paths.health_csv.read_bytes() if paths.health_csv.is_file() else b""
    old_rows = read_health_csv(old_csv) if old_csv else []
    old_meta: dict[str, Any] | None = None
    if paths.meta_json.is_file():
        try:
            loaded = json.loads(paths.meta_json.read_text(encoding="utf-8"))
            old_meta = loaded if isinstance(loaded, dict) else None
        except (OSError, json.JSONDecodeError):
            old_meta = None
    guard_failures = check_guards(
        old_rows=old_rows,
        new_rows=records,
        previous_meta=old_meta,
        new_date=batch.data_date,
        max_partner_drop_pct=max_partner_drop_pct,
        max_amount_drop_pct=max_amount_drop_pct,
        allow_large_change=allow_large_change,
    )
    if stats.get("excludedUnknownRows"):
        unknown_by_year = ", ".join(
            f"{year}: {bucket['rows']} row(s) / {float(bucket['amountYuan']) / WAN:.2f} 万元"
            for year, bucket in stats["excludedUnknownByYear"].items()
            if bucket["rows"]
        )
        guard_failures = [
            f"{item} [upstream placeholder 未识别伙伴 excluded: {stats['excludedUnknownRows']} row(s), "
            f"{float(stats['excludedUnknownAmountYuan']) / WAN:.2f} 万元; {unknown_by_year}]"
            for item in guard_failures
        ]
    level_progress = assess_level_progress(data)
    grade_fn = load_partner_health_grade(paths.skill_scripts)
    change = compute_change_evidence(
        batch=batch,
        new_records=records,
        old_rows=old_rows,
        old_meta=old_meta,
        new_csv_sha=new_csv_sha,
        old_csv_sha=sha256_bytes(old_csv) if old_csv else "",
        grade_fn=grade_fn,
    )
    unchanged = bool(old_csv) and (new_csv_sha == sha256_bytes(old_csv))
    previous_batch = str(_dict((old_meta or {}).get("source")).get("dataSha256") or "")
    same_source = bool(previous_batch) and previous_batch == batch.data_sha256
    if not old_csv:
        status = "update_available"
    elif unchanged and same_source:
        status = "current"
    elif unchanged:
        status = "update_available"  # source batch changed but produced identical CSV
    else:
        status = "update_available"
    return {
        "ok": not guard_failures,
        "status": status,
        "dataDate": batch.data_date,
        "batchId": batch.batch_id,
        "source": batch.as_dict(),
        "diagnostics": diagnostics,
        "stats": stats,
        "rows": len(records),
        "totals": row_totals(records),
        "csvSha256": new_csv_sha,
        "previousCsvSha256": sha256_bytes(old_csv) if old_csv else "",
        "unchanged": unchanged,
        "newCsv": new_csv,
        "change": change,
        "guards": {
            "passed": not guard_failures,
            "failures": guard_failures,
            "allowLargeChange": allow_large_change,
            "maxPartnerDropPct": max_partner_drop_pct,
            "maxAmountDropPct": max_amount_drop_pct,
        },
        "levelProgress": level_progress,
    }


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
                raise RefreshError(EXIT_LOCK, f"could not acquire lock within {timeout_seconds}s: {lock_path}")
            time.sleep(0.05)


def _release_lock(handle: int) -> None:
    try:
        fcntl.flock(handle, fcntl.LOCK_UN)
    finally:
        os.close(handle)


def _prepare_run_backup(state_root: Path, run_id: str, backups: dict[str, bytes | None]) -> tuple[Path, dict[str, Any]]:
    """Persist rollback bytes before touching production files."""
    run_dir = state_root / "runs" / run_id
    backup_dir = run_dir / "backup"
    backup_dir.mkdir(parents=True, exist_ok=True)
    manifest: dict[str, Any] = {}
    for name, content in backups.items():
        if content is None:
            manifest[name] = {"existed": False}
            continue
        backup_name = f"{name}.bak"
        atomic_write(backup_dir / backup_name, content)
        manifest[name] = {
            "existed": True,
            "backup": backup_name,
            "sha256": sha256_bytes(content),
            "bytes": len(content),
        }
    atomic_write(run_dir / "before.json", json_bytes(manifest))
    return run_dir, manifest


def _restore_from_backup(paths: RefreshPaths, run_dir: Path, manifest: dict[str, Any]) -> None:
    backup_dir = run_dir / "backup"
    for name, entry in manifest.items():
        target = paths.skill_references / name
        if not isinstance(entry, dict) or not entry.get("existed"):
            try:
                target.unlink(missing_ok=True)
            except OSError as exc:
                raise RefreshError(EXIT_ROLLBACK, f"failed to remove {name}: {exc}") from exc
            continue
        backup = backup_dir / str(entry.get("backup") or f"{name}.bak")
        if not backup.is_file():
            raise RefreshError(EXIT_ROLLBACK, f"backup missing for {name}: {backup}")
        try:
            data = backup.read_bytes()
        except OSError as exc:
            raise RefreshError(EXIT_ROLLBACK, f"failed to read backup for {name}: {exc}") from exc
        expected = str(entry.get("sha256") or "")
        if expected and sha256_bytes(data) != expected:
            raise RefreshError(EXIT_ROLLBACK, f"backup hash mismatch for {name}")
        try:
            atomic_write(target, data)
        except OSError as exc:
            raise RefreshError(EXIT_ROLLBACK, f"failed to restore {name}: {exc}") from exc


def _finish_run_artifacts(state_root: Path, run_dir: Path, run_id: str, payload: dict[str, Any]) -> Path:
    atomic_write(run_dir / "summary.json", json_bytes(payload))
    latest = state_root / "latest.json"
    atomic_write(latest, json_bytes({"runId": run_id, **payload}))
    ledger = state_root / "ledger.jsonl"
    entry = {k: payload.get(k) for k in ("status", "dataDate", "batchId", "csvSha256", "changed", "error")}
    entry["runId"] = run_id
    entry["finishedAt"] = now_iso()
    fd = os.open(ledger, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
    try:
        os.write(fd, (json.dumps(entry, ensure_ascii=False, separators=(",", ":")) + "\n").encode("utf-8"))
    finally:
        os.close(fd)
    return run_dir


def apply_refresh(
    paths: RefreshPaths,
    *,
    dry_run: bool = False,
    allow_large_change: bool = False,
    max_partner_drop_pct: float = 10.0,
    max_amount_drop_pct: float = 10.0,
    lock_timeout: float = 60.0,
) -> dict[str, Any]:
    lock_handle = None if dry_run else _acquire_lock(paths.state_root / ".lock", exclusive=True, timeout_seconds=lock_timeout)
    started = time.monotonic()
    try:
        result = evaluate(
            paths,
            allow_large_change=allow_large_change,
            max_partner_drop_pct=max_partner_drop_pct,
            max_amount_drop_pct=max_amount_drop_pct,
        )
        new_csv: bytes = result.pop("newCsv")
        result["dryRun"] = dry_run
        result["changed"] = False
        result["durationMs"] = 0
        if result["guards"]["failures"] and not allow_large_change:
            result["ok"] = False
            result["status"] = "blocked"
            result["error"] = "; ".join(result["guards"]["failures"])
            result["durationMs"] = round((time.monotonic() - started) * 1000)
            return result
        if result["guards"]["failures"] and allow_large_change:
            result["guards"]["overridden"] = True
            result["ok"] = True

        existing_csv = paths.health_csv.read_bytes() if paths.health_csv.is_file() else None
        existing_meta = paths.meta_json.read_bytes() if paths.meta_json.is_file() else None
        if existing_csv == new_csv and existing_meta is not None:
            try:
                current_meta = json.loads(existing_meta.decode("utf-8"))
            except (UnicodeDecodeError, json.JSONDecodeError):
                current_meta = None
            if (
                isinstance(current_meta, dict)
                and str(_dict(current_meta.get("source")).get("dataSha256") or "") == result["source"]["dataSha256"]
                and str(_dict(current_meta.get("csv")).get("sha256") or "") == result["csvSha256"]
            ):
                result["status"] = "noop"
                result["changed"] = False
                result["durationMs"] = round((time.monotonic() - started) * 1000)
                return result
        meta = {
            "schema": "partner_health_data_meta/v1",
            "generatedAt": now_iso(),
            "dataDate": result["dataDate"],
            "batchId": result["batchId"],
            "source": result["source"],
            "csv": {
                "path": str(paths.health_csv),
                "sha256": result["csvSha256"],
                "rows": result["rows"],
                "unit": "wan_cny",
                "columns": HEALTH_COLUMNS,
                "ordersSemantics": "distinct project/order id (pid); per-row fallback when pid is empty",
            },
            "stats": result["stats"],
            "totals": result["totals"],
            "change": result["change"],
            "levelProgress": result["levelProgress"],
            "guards": result["guards"],
        }
        meta_bytes = json_bytes(meta)

        if dry_run:
            result["wouldChange"] = existing_csv != new_csv or existing_meta != meta_bytes
            result["durationMs"] = round((time.monotonic() - started) * 1000)
            return result

        if existing_csv == new_csv and existing_meta == meta_bytes:
            result["status"] = "noop"
            result["durationMs"] = round((time.monotonic() - started) * 1000)
            return result

        run_id = run_id_now()
        backups: dict[str, bytes | None] = {
            HEALTH_CSV: existing_csv,
            META_JSON: existing_meta,
        }
        try:
            run_dir, backup_manifest = _prepare_run_backup(paths.state_root, run_id, backups)
        except Exception as exc:  # noqa: BLE001 - no production bytes have been touched yet
            raise RefreshError(EXIT_WRITE, f"failed to prepare rollback backup: {type(exc).__name__}: {exc}") from exc

        try:
            if existing_csv != new_csv:
                atomic_write(paths.health_csv, new_csv)
            atomic_write(paths.meta_json, meta_bytes)
            if paths.health_csv.read_bytes() != new_csv:
                raise RefreshError(EXIT_WRITE, "post-write hash verification failed for partner-health-data.csv")
            if paths.meta_json.read_bytes() != meta_bytes:
                raise RefreshError(EXIT_WRITE, "post-write verification failed for partner-health-data.meta.json")
            result["status"] = "ok"
            result["changed"] = existing_csv != new_csv
            result["runId"] = run_id
            result["durationMs"] = round((time.monotonic() - started) * 1000)
            _finish_run_artifacts(paths.state_root, run_dir, run_id, result)
        except Exception as exc:  # noqa: BLE001 - restore production before surfacing failure
            try:
                _restore_from_backup(paths, run_dir, backup_manifest)
            except Exception as rollback_exc:  # noqa: BLE001
                raise RefreshError(
                    EXIT_ROLLBACK,
                    f"write failed ({type(exc).__name__}: {exc}); rollback also failed "
                    f"({type(rollback_exc).__name__}: {rollback_exc})",
                ) from exc
            message = exc.message if isinstance(exc, RefreshError) else f"{type(exc).__name__}: {exc}"
            raise RefreshError(EXIT_WRITE, f"write failed and was rolled back: {message}") from exc
        return result
    except RefreshError:
        raise
    finally:
        if lock_handle is not None:
            _release_lock(lock_handle)


def rollback(paths: RefreshPaths, run_id: str) -> dict[str, Any]:
    run_id = _validate_run_id(run_id)
    run_dir = paths.state_root / "runs" / run_id
    lock_handle = _acquire_lock(paths.state_root / ".lock", exclusive=True, timeout_seconds=60.0)
    try:
        before = read_json_object(run_dir / "before.json", code=EXIT_ROLLBACK)
        _restore_from_backup(paths, run_dir, before)
        restored: list[dict[str, Any]] = []
        for name in (HEALTH_CSV, META_JSON):
            entry = before.get(name) or {}
            target = paths.skill_references / name
            if not entry.get("existed"):
                restored.append({"file": name, "existed": False, "action": "removed"})
                continue
            expected = str(entry.get("sha256") or "")
            if expected and sha256_file(target) != expected:
                raise RefreshError(EXIT_ROLLBACK, f"post-rollback verification failed for {name}")
            restored.append({"file": name, "existed": True, "sha256": expected, "action": "restored"})
        payload = {"ok": True, "status": "rolled_back", "runId": run_id, "restored": restored, "at": now_iso()}
        atomic_write(run_dir / "rollback.json", json_bytes(payload))
        return payload
    finally:
        _release_lock(lock_handle)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)

    def add_paths(target: argparse.ArgumentParser) -> None:
        target.add_argument("--dashboard-root", default=os.environ.get("PARTNER_DASHBOARD_ROOT") or str(DEFAULT_DASHBOARD_ROOT))
        target.add_argument("--skill-references", default=os.environ.get("PARTNER_HEALTH_SKILL_REFS") or str(DEFAULT_SKILL_REFS))
        target.add_argument("--canonical-root", default=os.environ.get("PARTNER_CANONICAL_ROOT") or str(DEFAULT_CANONICAL_ROOT))
        target.add_argument("--state-root", default=os.environ.get("PARTNER_HEALTH_STATE_ROOT") or str(DEFAULT_STATE_ROOT))

    check = sub.add_parser("check", help="validate the latest published batch and show the diff without writing")
    add_paths(check)
    check.add_argument("--json", action="store_true")
    check.add_argument("--max-partner-drop-pct", type=float, default=10.0)
    check.add_argument("--max-amount-drop-pct", type=float, default=10.0)
    check.add_argument("--allow-large-change", action="store_true")

    refresh = sub.add_parser("refresh", help="refresh partner-health-data.csv from the latest published batch")
    add_paths(refresh)
    refresh.add_argument("--dry-run", action="store_true")
    refresh.add_argument("--json", action="store_true")
    refresh.add_argument("--max-partner-drop-pct", type=float, default=10.0)
    refresh.add_argument("--max-amount-drop-pct", type=float, default=10.0)
    refresh.add_argument("--allow-large-change", action="store_true")
    refresh.add_argument("--lock-timeout", type=float, default=60.0)

    roll = sub.add_parser("rollback", help="restore a previous run's CSV/meta from its backup")
    add_paths(roll)
    roll.add_argument("--run-id", required=True)
    roll.add_argument("--json", action="store_true")
    return parser


def _public_payload(result: dict[str, Any]) -> dict[str, Any]:
    return {key: value for key, value in result.items() if key != "newCsv"}


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    paths = RefreshPaths(
        dashboard_root=Path(args.dashboard_root).expanduser(),
        skill_references=Path(args.skill_references).expanduser(),
        canonical_root=Path(args.canonical_root).expanduser() if args.canonical_root else None,
        state_root=Path(args.state_root).expanduser(),
    )
    try:
        if args.command == "check":
            result = evaluate(
                paths,
                allow_large_change=args.allow_large_change,
                max_partner_drop_pct=args.max_partner_drop_pct,
                max_amount_drop_pct=args.max_amount_drop_pct,
            )
            result.pop("newCsv", None)
            result["dryRun"] = True
            result["changed"] = False
            code = EXIT_OK if result["ok"] else EXIT_GUARD
        elif args.command == "refresh":
            result = apply_refresh(
                paths,
                dry_run=args.dry_run,
                allow_large_change=args.allow_large_change,
                max_partner_drop_pct=args.max_partner_drop_pct,
                max_amount_drop_pct=args.max_amount_drop_pct,
                lock_timeout=args.lock_timeout,
            )
            code = EXIT_OK if result["ok"] else EXIT_GUARD
        elif args.command == "rollback":
            result = rollback(paths, args.run_id)
            code = EXIT_OK
        else:
            parser.error(f"unknown command: {args.command}")
            return EXIT_USAGE
    except RefreshError as exc:
        result = {"ok": False, "status": "failed", "error": exc.message, "code": exc.code}
        if exc.detail is not None:
            result["detail"] = exc.detail
        if args.json:
            print(json.dumps(result, ensure_ascii=False, indent=2))
        else:
            print(f"{result['status']}: {result['error']}", file=sys.stderr)
        return exc.code
    if args.json:
        print(json.dumps(_public_payload(result), ensure_ascii=False, indent=2))
    else:
        print(json.dumps(_public_payload(result), ensure_ascii=False))
    return code


if __name__ == "__main__":
    raise SystemExit(main())
