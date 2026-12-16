#!/usr/bin/env python3
"""Refresh the DingTalk weekly increment table from controlled Wanzhong reads.

The scheduled pipeline is intentionally sequential and fail-closed:

    read DingTalk -> read Wanzhong -> plan -> write L:S -> verify -> notify

Only L:S are written. A:K, especially H, are treated as human-owned. Wanzhong
is reached only through the existing OctoBus RunWanzhong capability, which owns
the runtime secret and enforces read-only subcommands.
"""
from __future__ import annotations

import argparse
import concurrent.futures
import datetime as dt
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile
import unicodedata
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from decimal import Decimal, InvalidOperation
from difflib import SequenceMatcher
from pathlib import Path
from typing import Any, Callable, Iterable
from zoneinfo import ZoneInfo

ROOT = Path(__file__).resolve().parents[2]
TZ_NAME = "Asia/Shanghai"
TZ = ZoneInfo(TZ_NAME)
DEFAULT_DWS = Path("/Users/shujianda/Desktop/OH-WorkSpace/tools/bin/dws")
DEFAULT_OCTOBUS_URL = "http://127.0.0.1:9001"
DEFAULT_CAPSET = "openclaw-systems"
DEFAULT_INSTANCE = "local-cli-toolbox-host"
DEFAULT_METHOD = "localcli.v1.LocalCliToolbox/RunWanzhong"
NODE_ID = "QG53mjyd80RMZQmZSz5mEA1gV6zbX04v"
SHEET_ID = "kgqie6hm"
GROUP_ID = "cid/4gQKmGubFKZzDTADlYOqw=="
MANAGER_OPEN_DINGTALK_IDS = (
    ("吴大俊", "DmVZgiP7IPSDt6yWp7lLtliPWvn7fIiPf4Q5"),
    ("安金彪", "DnHiPvPii0zhAEiiYoZiP6RCgglNzSyZPeMMC"),
    ("李晓东", "Deslqe5S7Zfm6128BH7Gaw1XjfQppkTiiZ"),
    ("郑珺", "Deslqe5S7ZfmDzl5Cp7iPNYJeY2OiiU6JA7"),
    ("程健", "Deslqe5S7Zfl2m1Rh5tHSq2l1UeLyk4wa"),
)
XIAOZHI_NAME = "小智同学"
XIAOZHI_OPEN_DINGTALK_ID = "Deslqe5S7Zfl3KlK5IKCSGAK32TJpR0XA"
XIAOZHI_VIEW_MANAGER = "安金彪"
NOTIFICATION_OPEN_DINGTALK_IDS = (
    *MANAGER_OPEN_DINGTALK_IDS,
    (XIAOZHI_NAME, XIAOZHI_OPEN_DINGTALK_ID),
)
NOTIFICATION_OPEN_DINGTALK_ID_CSV = ",".join(open_id for _, open_id in NOTIFICATION_OPEN_DINGTALK_IDS)
MANAGER_VIEW_NAMES = {name: f"{name}｜待办" for name, _ in MANAGER_OPEN_DINGTALK_IDS}
TABLE_URL = f"https://alidocs.dingtalk.com/i/nodes/{NODE_ID}?utm_scene=person_space"
DEFAULT_LEDGER_DIR = ROOT / ".tmp/openclaw-migration/increment-refresh"
DEFAULT_LOOKBACK_YEARS = 3
PAGE_SIZE = 100
MAX_PAGES = 50
SYSTEM_START_COLUMN = 11  # zero-based L
SYSTEM_COLUMNS = ("L", "M", "N", "O", "P", "Q", "R", "S")
NUMERIC_SYSTEM_COLUMNS = frozenset({"M", "N", "O"})
EXPECTED_HEADERS = [
    "project_id",
    "项目名称",
    "商品大类",
    "伙伴名称",
    "增量收入",
    "业绩归属销售",
    "组别",
    "风险和进展",
    "客户名称",
    "伙伴经理",
    "补充说明（选填）",
    "系统核对状态",
    "订单数",
    "订单实付合计",
    "金额差异",
    "订单号",
    "系统核对说明",
    "建议动作",
    "匹配依据",
]
REQUIRED_GREEN_FIELDS = {"D": "伙伴名称", "E": "增量收入", "H": "风险和进展", "I": "客户名称", "J": "伙伴经理"}
CANONICAL_STATES = {
    "已完成",
    "已下单-履约中",
    "已下单-待签",
    "已下单-待付",
    "已报备-未下单",
    "疑似关联-待确认",
    "仅有历史订单",
    "未查到本次订单",
}
INVALID_ORDER_STATUSES = {"close", "reject", "cancel", "cancelled", "canceled", "void"}
PRE_PAYMENT_STEPS = {"review", "sign", "pay", "audit", "approving", "approval"}
PAID_OR_LATER_STEPS = {
    "gen_license",
    "finish_license",
    "to_be_shipped",
    "confirm_acceptance",
    "service_delivery_finish",
    "confirm",
    "finish",
}
EXIT_OK = 0
EXIT_USAGE = 2
EXIT_SOURCE = 3
EXIT_TABLE = 4
EXIT_WRITE = 5
EXIT_VERIFY = 6
EXIT_NOTIFY = 7
EXIT_LEDGER = 8


class PipelineError(RuntimeError):
    exit_code = 1


class SourceError(PipelineError):
    exit_code = EXIT_SOURCE


class TableError(PipelineError):
    exit_code = EXIT_TABLE


class ViewValidationError(TableError):
    exit_code = EXIT_VERIFY


class WriteError(PipelineError):
    exit_code = EXIT_WRITE


class VerificationError(PipelineError):
    exit_code = EXIT_VERIFY


class NotificationError(PipelineError):
    exit_code = EXIT_NOTIFY


class LedgerError(PipelineError):
    exit_code = EXIT_LEDGER


def now_iso() -> str:
    return dt.datetime.now(TZ).isoformat(timespec="seconds")


def compact(value: Any, limit: int = 2000) -> str:
    text = "" if value is None else str(value)
    return re.sub(r"\s+", " ", text).strip()[:limit]


def norm(value: Any) -> str:
    text = unicodedata.normalize("NFKC", compact(value)).lower()
    return re.sub(r"[\s·•（）()【】\[\]《》<>「」,，.。:：;；'\"`_/\\|—–-]+", "", text)


PARTNER_NOISE = (
    "股份有限公司", "有限责任公司", "有限公司", "集团", "股份",
    "信息技术", "信息科技", "网络技术", "网络科技", "智能科技", "数字科技",
    "电子科技", "科技有限公司", "科技", "技术",
    "江苏", "南京", "苏州", "无锡", "常州", "安徽", "合肥", "浙江", "杭州",
    "山东", "青岛", "上海", "北京", "广东", "深圳", "武汉", "湖南", "湖北",
)


def entity_norm(value: Any) -> str:
    text = norm(value)
    for token in PARTNER_NOISE:
        text = text.replace(token, "")
    return text or norm(value)


def entity_match(left: Any, right: Any) -> float:
    a, b = entity_norm(left), entity_norm(right)
    if not a or not b:
        return 0.0
    if a == b:
        return 1.0
    shorter, longer = sorted((a, b), key=len)
    if len(shorter) >= 2 and shorter in longer:
        return 0.96
    return SequenceMatcher(None, a, b).ratio()


def _longest_common_prefix(left: str, right: str) -> str:
    size = min(len(left), len(right))
    index = 0
    while index < size and left[index] == right[index]:
        index += 1
    return left[:index]


def text_match(left: Any, right: Any) -> float:
    a = re.sub(r"[省市县区]", "", norm(left))
    b = re.sub(r"[省市县区]", "", norm(right))
    if not a or not b:
        return 0.0
    if a == b:
        return 1.0
    shorter, longer = sorted((a, b), key=len)
    if len(shorter) >= 2 and shorter in longer:
        return 0.95
    return SequenceMatcher(None, a, b).ratio()


def parse_money(value: Any) -> Decimal:
    text = compact(value).replace("¥", "").replace("￥", "").replace(",", "")
    text = re.sub(r"[^\d.\-]", "", text)
    if not text:
        return Decimal("0")
    try:
        return Decimal(text)
    except InvalidOperation:
        return Decimal("0")


def format_money(value: Decimal) -> str:
    return f"{value.quantize(Decimal('0.01')):,.2f}"


def _is_blank_cell(value: Any) -> bool:
    return value is None or str(value).strip() == ""


def _normalize_numeric_cell(value: Any) -> str:
    text = unicodedata.normalize("NFKC", "" if value is None else str(value))
    return "".join(
        char
        for char in text
        if not char.isspace()
        and char != ","
        and unicodedata.category(char) != "Sc"
    )


def _parse_numeric_system_value(column: str, value: Any) -> int | Decimal | None:
    text = _normalize_numeric_cell(value)
    if not text or not re.fullmatch(r"[+-]?(?:\d+(?:\.\d*)?|\.\d+)", text):
        return None
    try:
        number = Decimal(text)
    except InvalidOperation:
        return None
    if not number.is_finite():
        return None
    if column == "M":
        if number != number.to_integral_value():
            return None
        return int(number)
    return number


def system_column_equal(column: str, expected: Any, actual: Any) -> bool:
    """Compare L:S cells, allowing documented numeric formatting differences."""
    if column not in NUMERIC_SYSTEM_COLUMNS:
        return expected == actual
    expected_blank = _is_blank_cell(expected)
    actual_blank = _is_blank_cell(actual)
    if expected_blank or actual_blank:
        return expected_blank and actual_blank
    expected_number = _parse_numeric_system_value(column, expected)
    actual_number = _parse_numeric_system_value(column, actual)
    if expected_number is None or actual_number is None:
        return expected == actual
    return expected_number == actual_number


def _verification_cell_text(value: Any) -> str:
    return "<blank>" if _is_blank_cell(value) else str(value)


def order_amount(order: dict[str, Any]) -> Decimal:
    for key in ("real_payment_price", "actual_price", "price"):
        if compact(order.get(key)):
            return parse_money(order.get(key))
    return Decimal("0")


def parse_created_at(value: Any) -> dt.datetime | None:
    text = compact(value)
    if not text:
        return None
    try:
        parsed = dt.datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        return None
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=TZ)
    return parsed.astimezone(TZ)


def order_created_key(order: dict[str, Any]) -> tuple[str, str]:
    return (compact(order.get("created_at")), compact(order.get("id")))


def is_invalid_order(order: dict[str, Any]) -> bool:
    return compact(order.get("status")).lower() in INVALID_ORDER_STATUSES


def order_is_paid_or_later(order: dict[str, Any]) -> bool:
    step = compact(order.get("current_step_id")).lower()
    return not is_invalid_order(order) and (step == "finish" or step in PAID_OR_LATER_STEPS)


def week_key(moment: dt.datetime | None = None) -> str:
    current = (moment or dt.datetime.now(TZ)).astimezone(TZ)
    iso = current.date().isocalendar()
    return f"{iso.year}-W{iso.week:02d}"


def notification_uuid(week: str, group_id: str = GROUP_ID, node_id: str = NODE_ID) -> str:
    raw = f"{week}|{group_id}|{node_id}|increment-refresh-v1"
    return hashlib.sha256(raw.encode("utf-8")).hexdigest()[:32]


def make_run_id(moment: dt.datetime | None = None) -> str:
    return (moment or dt.datetime.now(TZ)).astimezone(TZ).strftime("%Y%m%dT%H%M%S%f%z")


def atomic_write_json(path: Path, payload: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile("w", encoding="utf-8", dir=path.parent, delete=False) as handle:
        json.dump(payload, handle, ensure_ascii=False, indent=2)
        handle.write("\n")
        temporary = Path(handle.name)
    temporary.replace(path)


def extract_json_output(text: str) -> Any:
    raw = (text or "").strip()
    if not raw:
        return {}
    try:
        return json.loads(raw)
    except json.JSONDecodeError:
        pass
    for marker in ("{", "["):
        index = raw.find(marker)
        if index >= 0:
            try:
                return json.loads(raw[index:])
            except json.JSONDecodeError:
                continue
    raise ValueError("command output did not contain JSON")


@dataclass
class TableSnapshot:
    rows: list[list[str]]
    read_at: str
    last_nonempty_row: int
    info: dict[str, Any] = field(default_factory=dict)

    @property
    def headers(self) -> list[str]:
        return self.rows[0][:19] if self.rows else []


def column_index(letters: str) -> int:
    value = 0
    for char in letters.upper():
        if not "A" <= char <= "Z":
            raise ValueError(f"invalid spreadsheet column: {letters}")
        value = value * 26 + ord(char) - ord("A") + 1
    return value


def range_covers_required_area(value: Any, last_nonempty_row: int) -> bool:
    match = re.fullmatch(r"([A-Za-z]+)(\d+):([A-Za-z]+)(\d+)", compact(value))
    if not match:
        return False
    start_col, start_row, end_col, end_row = match.groups()
    try:
        return (
            int(start_row) <= 1
            and int(end_row) >= max(1, int(last_nonempty_row))
            and column_index(start_col) <= column_index("A")
            and column_index(end_col) >= column_index("S")
        )
    except ValueError:
        return False


def validate_manager_views(payload: dict[str, Any], last_nonempty_row: int) -> dict[str, Any]:
    views = payload.get("filterViews") if isinstance(payload, dict) else None
    if not isinstance(views, list):
        raise ViewValidationError("DingTalk filter-view list returned no filterViews array")
    by_name: dict[str, list[dict[str, Any]]] = {}
    for view in views:
        if isinstance(view, dict) and compact(view.get("name")):
            by_name.setdefault(compact(view.get("name")), []).append(view)

    checked: list[dict[str, Any]] = []
    for manager, open_id in MANAGER_OPEN_DINGTALK_IDS:
        name = MANAGER_VIEW_NAMES[manager]
        matches = by_name.get(name) or []
        if not matches:
            raise ViewValidationError(f"required filter view is missing: {name}")
        if len(matches) > 1:
            raise ViewValidationError(f"required filter view is duplicated: {name}")
        view = matches[0]
        criteria = view.get("criteria")
        if not isinstance(criteria, dict) or set(str(key) for key in criteria) != {"9"}:
            raise ViewValidationError(f"filter view {name} must filter only column J (criterion key 9)")
        criterion = criteria.get("9", criteria.get(9))
        if not isinstance(criterion, dict):
            raise ViewValidationError(f"filter view {name} has no column J criterion")
        if compact(criterion.get("filterType")).lower() != "values":
            raise ViewValidationError(f"filter view {name} must use a values filter")
        visible = criterion.get("visibleValues")
        if visible != ["", manager]:
            raise ViewValidationError(
                f"filter view {name} visibleValues must be ['', {manager!r}], got {visible!r}"
            )
        if not range_covers_required_area(view.get("range"), last_nonempty_row):
            raise ViewValidationError(
                f"filter view {name} range {view.get('range')!r} does not cover A1:S{max(1, int(last_nonempty_row))}"
            )
        checked.append({
            "name": name,
            "id": compact(view.get("id")),
            "manager": manager,
            "openDingTalkId": open_id,
            "range": compact(view.get("range")),
            "criterion": "J(9)",
            "visibleValues": visible,
        })
    return {
        "ok": True,
        "required": len(MANAGER_OPEN_DINGTALK_IDS),
        "checkedLastNonEmptyRow": int(last_nonempty_row),
        "views": checked,
    }


class DingTalkSheetClient:
    def __init__(self, dws: Path = DEFAULT_DWS, timeout: int = 30):
        self.dws = Path(dws)
        self.timeout = max(5, int(timeout))

    def _run(self, args: list[str], error_cls: type[PipelineError], timeout: int | None = None) -> Any:
        command = [str(self.dws), *args, "--format", "json", "--timeout", str(timeout or self.timeout)]
        try:
            proc = subprocess.run(command, capture_output=True, text=True, timeout=(timeout or self.timeout) + 10)
        except (OSError, subprocess.TimeoutExpired) as exc:
            raise error_cls(f"DWS command failed: {type(exc).__name__}") from exc
        if proc.returncode != 0:
            detail = compact(proc.stderr or proc.stdout or f"exit {proc.returncode}", 500)
            raise error_cls(f"DWS command failed: {detail}")
        try:
            payload = extract_json_output(proc.stdout)
        except ValueError as exc:
            raise error_cls(str(exc)) from exc
        if isinstance(payload, dict) and payload.get("success") is False:
            raise error_cls(compact(payload.get("message") or payload.get("error") or "DWS returned failure", 500))
        return payload

    def read_snapshot(self) -> TableSnapshot:
        info = self._run(
            ["sheet", "info", "--node", NODE_ID, "--sheet-id", SHEET_ID],
            TableError,
        )
        last_row = int(info.get("lastNonEmptyRow") or (info.get("nonEmptyRange") or {}).get("lastRow") or 1)
        payload = self._run(
            [
                "sheet", "range", "read",
                "--node", NODE_ID,
                "--sheet-id", SHEET_ID,
                "--range", f"A1:S{max(1, last_row)}",
            ],
            TableError,
        )
        raw_rows = payload.get("displayValues") or payload.get("values") or []
        if not isinstance(raw_rows, list):
            raise TableError("DingTalk range read returned no row array")
        rows = []
        for raw in raw_rows:
            if not isinstance(raw, list):
                raise TableError("DingTalk range read returned a non-array row")
            values = ["" if value is None else str(value).strip() for value in raw[:19]]
            rows.append(values + [""] * (19 - len(values)))
        return TableSnapshot(rows=rows, read_at=now_iso(), last_nonempty_row=last_row, info=info)

    def list_filter_views(self) -> dict[str, Any]:
        payload = self._run(
            [
                "sheet", "filter-view", "list",
                "--node", NODE_ID,
                "--sheet-id", SHEET_ID,
            ],
            ViewValidationError,
        )
        return payload

    def update_rows(self, start_row: int, values: list[list[str]]) -> dict[str, Any]:
        end_row = start_row + len(values) - 1
        payload = self._run(
            [
                "sheet", "range", "update",
                "--node", NODE_ID,
                "--sheet-id", SHEET_ID,
                "--range", f"L{start_row}:S{end_row}",
                "--values", json.dumps(values, ensure_ascii=False, separators=(",", ":")),
                "--yes",
            ],
            WriteError,
        )
        return {
            "range": f"L{start_row}:S{end_row}",
            "rowCount": len(values),
            "success": payload.get("success", True),
            "logId": payload.get("logId") or "",
        }

    def send_group_message(self, title: str, text: str, uuid: str) -> dict[str, Any]:
        payload = self._run(
            [
                "chat", "message", "send",
                "--group", GROUP_ID,
                "--title", title,
                "--text", text,
                "--at-open-dingtalk-ids", NOTIFICATION_OPEN_DINGTALK_ID_CSV,
                "--uuid", uuid,
                "--yes",
            ],
            NotificationError,
        )
        result = payload.get("result") if isinstance(payload.get("result"), dict) else {}
        if payload.get("success") is not True and not result.get("openTaskId"):
            raise NotificationError("DingTalk send returned no success marker or openTaskId")
        return {
            "success": True,
            "openTaskId": compact(result.get("openTaskId") or payload.get("openTaskId"), 200),
            "logId": compact(payload.get("logId"), 200),
        }


class OctoBusWanzhongClient:
    def __init__(
        self,
        base_url: str = DEFAULT_OCTOBUS_URL,
        capset: str = DEFAULT_CAPSET,
        instance: str = DEFAULT_INSTANCE,
        method: str = DEFAULT_METHOD,
        timeout: int = 45,
    ):
        self.base_url = base_url.rstrip("/")
        self.capset = capset
        self.instance = instance
        self.method = method
        self.timeout = max(5, int(timeout))
        self.call_count = 0

    def _post(self, url: str, body: dict[str, Any], timeout: int | None = None) -> dict[str, Any]:
        raw_body = json.dumps(body, ensure_ascii=False).encode("utf-8")
        request = urllib.request.Request(
            url,
            data=raw_body,
            headers={"Accept": "application/json", "Content-Type": "application/json"},
            method="POST",
        )
        try:
            with urllib.request.urlopen(request, timeout=timeout or self.timeout) as response:
                text = response.read().decode("utf-8", "replace")
        except urllib.error.HTTPError as exc:
            detail = exc.read(500).decode("utf-8", "replace")
            raise SourceError(f"OctoBus HTTP {exc.code}: {compact(detail, 400)}") from exc
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            raise SourceError(f"OctoBus request failed: {type(exc).__name__}") from exc
        try:
            payload = json.loads(text)
        except json.JSONDecodeError as exc:
            raise SourceError("OctoBus returned non-JSON output") from exc
        if not isinstance(payload, dict):
            raise SourceError("OctoBus returned a non-object response")
        return payload

    def call(self, args: list[str], timeout: int | None = None) -> Any:
        self.call_count += 1
        url = f"{self.base_url}/capsets/{self.capset}/connect/{self.instance}/{self.method}"
        envelope = self._post(
            url,
            {"args": args, "timeoutMs": int((timeout or self.timeout) * 1000)},
            timeout=(timeout or self.timeout) + 10,
        )
        exit_code = envelope.get("exitCode")
        if (exit_code is not None and int(exit_code) != 0) or envelope.get("timedOut") or envelope.get("stderr"):
            detail = compact(envelope.get("stderr") or "RunWanzhong failed without stderr", 500)
            raise SourceError(detail)
        raw = envelope.get("stdout") or "[]"
        try:
            payload = json.loads(raw)
        except json.JSONDecodeError as exc:
            raise SourceError("RunWanzhong returned non-JSON stdout") from exc
        if not isinstance(payload, list):
            raise SourceError("RunWanzhong order/report result is not a list")
        return payload

    def fetch_year(self, kind: str, year: int, timeout: int | None = None) -> dict[str, Any]:
        rows: list[dict[str, Any]] = []
        seen_ids: set[str] = set()
        pages = 0
        for page_number in range(MAX_PAGES):
            args = ["--output", "json", kind, "list"]
            if kind == "order":
                args.extend(["--type", "purchase"])
            args.extend([
                "--from", f"{year}-01-01",
                "--to", f"{year}-12-31",
                "--skip", str(page_number * PAGE_SIZE),
                "--limit", str(PAGE_SIZE),
            ])
            page = self.call(args, timeout=timeout)
            pages += 1
            if len(page) > PAGE_SIZE:
                raise SourceError(f"{kind} {year} page {page_number} exceeded requested page size")
            for item in page:
                if not isinstance(item, dict):
                    raise SourceError(f"{kind} {year} returned a non-object row")
                item_id = compact(item.get("id"))
                if not item_id:
                    raise SourceError(f"{kind} {year} returned a row without id")
                if item_id in seen_ids:
                    continue
                seen_ids.add(item_id)
                annotated = dict(item)
                annotated["_sourceYear"] = year
                rows.append(annotated)
            if len(page) < PAGE_SIZE:
                return {"rows": rows, "pages": pages, "count": len(rows)}
        raise SourceError(f"{kind} {year} reached MAX_PAGES={MAX_PAGES}; refusing a truncated result")

    def fetch_reports_for_keyword(self, keyword: str, years: Iterable[int], timeout: int | None = None) -> dict[str, Any]:
        rows: list[dict[str, Any]] = []
        seen_ids: set[str] = set()
        years_list = list(years)
        pages = 0
        for page_number in range(MAX_PAGES):
            args = [
                "--output", "json", "report", "list",
                "--project", keyword,
                "--from", f"{min(years_list)}-01-01",
                "--to", f"{max(years_list)}-12-31",
                "--skip", str(page_number * PAGE_SIZE),
                "--limit", str(PAGE_SIZE),
            ]
            page = self.call(args, timeout=timeout)
            pages += 1
            if len(page) > PAGE_SIZE:
                raise SourceError(f"report search {keyword!r} exceeded requested page size")
            for item in page:
                if not isinstance(item, dict):
                    raise SourceError("report search returned a non-object row")
                item_id = compact(item.get("id"))
                if not item_id:
                    raise SourceError("report search returned a row without id")
                if item_id in seen_ids:
                    continue
                seen_ids.add(item_id)
                rows.append(dict(item))
            if len(page) < PAGE_SIZE:
                return {"rows": rows, "pages": pages, "count": len(rows)}
        raise SourceError(f"report search {keyword!r} reached MAX_PAGES={MAX_PAGES}")


@dataclass
class TableRow:
    row_number: int
    values: list[str]

    @property
    def project_id(self) -> str:
        return compact(self.values[0])

    @property
    def project(self) -> str:
        return compact(self.values[1])

    @property
    def partner(self) -> str:
        return compact(self.values[3])

    @property
    def revenue(self) -> Decimal:
        return parse_money(self.values[4])

    @property
    def risk(self) -> str:
        return compact(self.values[7])

    @property
    def customer(self) -> str:
        return compact(self.values[8])

    @property
    def manager(self) -> str:
        return compact(self.values[9])

    @property
    def system_values(self) -> list[str]:
        return self.values[SYSTEM_START_COLUMN:19]


@dataclass
class Candidate:
    row: TableRow
    score: float
    reasons: list[str]
    source: dict[str, Any]


@dataclass
class RowPlan:
    row: TableRow
    values: list[str]
    orders: list[dict[str, Any]] = field(default_factory=list)
    historical_orders: list[dict[str, Any]] = field(default_factory=list)
    reports: list[dict[str, Any]] = field(default_factory=list)
    weak_orders: list[dict[str, Any]] = field(default_factory=list)
    weak_reports: list[dict[str, Any]] = field(default_factory=list)
    state: str = "未查到本次订单"
    conflicts: list[str] = field(default_factory=list)
    secondary_of: int | None = None

    @property
    def changed(self) -> bool:
        return any(
            not system_column_equal(column, before, after)
            for column, before, after in zip(SYSTEM_COLUMNS, self.row.system_values, self.values)
        )

    @property
    def paid_evidence(self) -> bool:
        return any(order_is_paid_or_later(order) for order in self.orders)

    @property
    def active_order_evidence(self) -> bool:
        return bool(self.orders)


def validate_table(snapshot: TableSnapshot) -> list[TableRow]:
    if not snapshot.rows:
        raise TableError("DingTalk table is empty")
    headers = snapshot.headers
    if headers != EXPECTED_HEADERS:
        raise TableError(
            "unexpected A:S headers; refusing to write. "
            f"expected={EXPECTED_HEADERS!r} actual={headers!r}"
        )
    rows: list[TableRow] = []
    for index, values in enumerate(snapshot.rows[1:], start=2):
        row = TableRow(row_number=index, values=values)
        if not row.manager:
            continue
        if not any((row.project_id, row.project, row.partner, row.revenue, row.risk, row.customer)):
            continue
        rows.append(row)
    if not rows:
        raise TableError("no manager-owned data rows found in A:S")
    return rows


def duplicate_groups(rows: list[TableRow]) -> tuple[list[TableRow], dict[int, int]]:
    primary: list[TableRow] = []
    secondary: dict[int, int] = {}
    seen: dict[tuple[str, str, str], int] = {}
    for row in rows:
        partner, project, customer = norm(row.partner), norm(row.project), norm(row.customer)
        if partner and project and customer:
            key = (partner, project, customer)
            if key in seen:
                secondary[row.row_number] = seen[key]
                continue
            seen[key] = row.row_number
        primary.append(row)
    return primary, secondary


def report_partner(report: dict[str, Any]) -> str:
    return compact(report.get("channel_name") or report.get("partner_name") or report.get("partner"))


def report_project(report: dict[str, Any]) -> str:
    return compact(report.get("project_name") or report.get("project"))


def report_customer(report: dict[str, Any]) -> str:
    company = report.get("company")
    if isinstance(company, dict):
        return compact(company.get("name") or company.get("common_name"))
    return compact(report.get("company_name") or report.get("customer_name"))


def report_is_valid(report: dict[str, Any]) -> bool:
    status = compact(report.get("status")).lower()
    follow = compact(report.get("follow_status")).lower()
    return status in {"pass", "wait"} and follow not in {"invalid", "void", "lost_order"}


def build_candidate(row: TableRow, item: dict[str, Any], kind: str) -> Candidate:
    reasons: list[str] = []
    if kind == "order":
        embedded = item.get("report") if isinstance(item.get("report"), dict) else {}
        item_id = compact(embedded.get("id"))
        project_id = compact(embedded.get("project_id"))
        partner = compact(item.get("channel_name"))
        project = report_project(embedded)
        customer = report_customer(embedded)
    else:
        item_id = compact(item.get("id"))
        project_id = compact(item.get("project_id"))
        partner = report_partner(item)
        project = report_project(item)
        customer = report_customer(item)

    if row.project_id and row.project_id in {item_id, project_id}:
        return Candidate(row, 100.0, [f"{kind}:project-id"], item)

    partner_score = entity_match(row.partner, partner)
    project_score = text_match(row.project, project)
    customer_score = text_match(row.customer, customer)
    candidate_amount = order_amount(item) if kind == "order" else Decimal("0")
    if row.revenue > 0 and candidate_amount > 0:
        amount_gap = abs(candidate_amount - row.revenue) / row.revenue
    else:
        amount_gap = Decimal("999")
    amount_close = amount_gap <= Decimal("0.35")
    amount_near = amount_gap <= Decimal("0.60")
    has_candidate_customer = bool(norm(customer))
    project_customer_token = _longest_common_prefix(norm(row.project), norm(row.customer))
    project_token_boost = len(project_customer_token) >= 2 and project_customer_token in norm(project)
    if project_token_boost:
        project_score = max(project_score, 0.68)

    score = 0.0
    if partner_score >= 0.88:
        reasons.append(f"{kind}:partner")
        customer_conflict = has_candidate_customer and customer_score < 0.35 and not project_token_boost
        if project_score >= 0.82:
            if customer_conflict and not amount_close:
                score = 64.0
                reasons.append(f"{kind}:customer-conflict")
            else:
                score = 82 + min(8.0, customer_score * 8)
                reasons.append(f"{kind}:project")
        elif project_score >= 0.55:
            if project_token_boost:
                score = 70 + min(8.0, customer_score * 8)
            else:
                score = (70 if customer_score >= 0.55 or amount_close else 62) + min(8.0, customer_score * 8)
            reasons.append(f"{kind}:project-prefix")
        elif customer_score >= 0.82:
            score = (68 if amount_close else (63 if amount_near else 58)) + min(5.0, project_score * 10)
            reasons.append(f"{kind}:customer")
        elif project_score >= 0.35 or customer_score >= 0.55:
            score = (52 if amount_close else 48) + min(6.0, max(project_score, customer_score) * 6)
            reasons.append(f"{kind}:weak")
        else:
            score = 35.0
            reasons.append(f"{kind}:partner-only")
        if amount_close:
            reasons.append(f"{kind}:amount")
    elif not entity_norm(row.partner) and project_score >= 0.82 and customer_score >= 0.82:
        score = 76.0
        reasons.extend([f"{kind}:project", f"{kind}:customer"])
    elif project_score >= 0.90 and customer_score >= 0.90:
        score = 72.0
        reasons.extend([f"{kind}:project", f"{kind}:customer"])
    return Candidate(row, min(score, 100.0), reasons, item)


def assign_orders(rows: list[TableRow], orders: list[dict[str, Any]]) -> tuple[dict[int, list[dict[str, Any]]], dict[int, list[dict[str, Any]]]]:
    candidates: list[Candidate] = []
    valid_orders = [order for order in orders if not is_invalid_order(order)]
    for row in rows:
        for order in valid_orders:
            candidate = build_candidate(row, order, "order")
            if candidate.score >= 45:
                candidates.append(candidate)
    candidates.sort(
        key=lambda item: (
            -item.score,
            item.row.row_number,
            -len(compact(item.source.get("created_at"))),
            compact(item.source.get("id")),
        )
    )
    assigned_ids: set[str] = set()
    assigned: dict[int, list[dict[str, Any]]] = {row.row_number: [] for row in rows}
    weak: dict[int, list[dict[str, Any]]] = {row.row_number: [] for row in rows}
    for candidate in candidates:
        order_id = compact(candidate.source.get("id"))
        if candidate.score >= 68 and order_id not in assigned_ids:
            assigned[candidate.row.row_number].append(candidate.source)
            assigned_ids.add(order_id)
        elif candidate.score < 68:
            weak[candidate.row.row_number].append(candidate.source)

    # Once one order establishes a project for a row, sibling orders that share
    # the same report/project/customer identity must be merged even when each
    # individual amount differs from the row's target revenue.
    by_id = {compact(item.get("id")): item for item in valid_orders}
    for row in rows:
        seeds = list(assigned[row.row_number])
        if not seeds:
            continue
        report_keys = set()
        project_keys = set()
        for seed in seeds:
            embedded = seed.get("report") if isinstance(seed.get("report"), dict) else {}
            if compact(embedded.get("id")):
                report_keys.add(compact(embedded.get("id")))
            project_keys.add((
                entity_norm(seed.get("channel_name")),
                norm(report_project(embedded)),
                norm(report_customer(embedded)),
            ))
        for order_id, item in by_id.items():
            if order_id in assigned_ids:
                continue
            embedded = item.get("report") if isinstance(item.get("report"), dict) else {}
            report_key = compact(embedded.get("id"))
            project_key = (
                entity_norm(item.get("channel_name")),
                norm(report_project(embedded)),
                norm(report_customer(embedded)),
            )
            if (report_key and report_key in report_keys) or project_key in project_keys:
                assigned[row.row_number].append(item)
                assigned_ids.add(order_id)
        weak[row.row_number] = [
            item for item in weak[row.row_number] if compact(item.get("id")) not in assigned_ids
        ]
    return assigned, weak


def match_reports(rows: list[TableRow], reports: list[dict[str, Any]]) -> tuple[dict[int, list[dict[str, Any]]], dict[int, list[dict[str, Any]]]]:
    strong: dict[int, list[dict[str, Any]]] = {row.row_number: [] for row in rows}
    weak: dict[int, list[dict[str, Any]]] = {row.row_number: [] for row in rows}
    seen_by_row: dict[int, set[str]] = {row.row_number: set() for row in rows}
    for row in rows:
        for report in reports:
            report_id = compact(report.get("id"))
            if report_id in seen_by_row[row.row_number]:
                continue
            candidate = build_candidate(row, report, "report")
            if candidate.score >= 68:
                strong[row.row_number].append(report)
                seen_by_row[row.row_number].add(report_id)
            elif candidate.score >= 45:
                weak[row.row_number].append(report)
                seen_by_row[row.row_number].add(report_id)
    return strong, weak


def source_years(lookback_years: int, moment: dt.datetime | None = None) -> list[int]:
    current = (moment or dt.datetime.now(TZ)).astimezone(TZ).year
    return list(range(current - max(1, int(lookback_years)) + 1, current + 1))


def fetch_orders(client: OctoBusWanzhongClient, years: list[int], timeout: int) -> tuple[list[dict[str, Any]], dict[str, Any]]:
    results: dict[int, dict[str, Any]] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=min(3, len(years))) as pool:
        futures = {pool.submit(client.fetch_year, "order", year, timeout): year for year in years}
        for future in concurrent.futures.as_completed(futures):
            year = futures[future]
            try:
                results[year] = future.result()
            except Exception as exc:  # noqa: BLE001 - fail closed with source status.
                raise SourceError(f"Wanzhong order query failed for {year}: {type(exc).__name__}: {compact(exc, 300)}") from exc
    by_id: dict[str, dict[str, Any]] = {}
    for year in sorted(results):
        for row in results[year]["rows"]:
            by_id.setdefault(compact(row.get("id")), row)
    status = {
        "ok": True,
        "years": years,
        "calls": client.call_count,
        "pages": sum(item["pages"] for item in results.values()),
        "rows": sum(item["count"] for item in results.values()),
        "unique": len(by_id),
        "byYear": {str(year): {"pages": results[year]["pages"], "rows": results[year]["count"]} for year in sorted(results)},
    }
    return list(by_id.values()), status


def report_keywords(row: TableRow) -> list[str]:
    values = [row.project, row.customer]
    if row.project:
        stripped = re.sub(r"(采购项目|安全项目|项目|采购)$", "", row.project).strip()
        if stripped and stripped != row.project:
            values.append(stripped)
    output: list[str] = []
    for value in values:
        value = compact(value, 120)
        if len(norm(value)) >= 2 and value not in output:
            output.append(value)
    return output


def fetch_reports_for_rows(
    client: OctoBusWanzhongClient,
    rows: list[TableRow],
    years: list[int],
    timeout: int,
) -> tuple[dict[int, list[dict[str, Any]]], dict[int, list[dict[str, Any]]], dict[str, Any]]:
    keyword_rows: dict[str, list[dict[str, Any]]] = {}
    keyword_status: dict[str, dict[str, Any]] = {}
    all_reports: dict[str, dict[str, Any]] = {}
    calls_before = client.call_count

    def load_keywords(keywords: list[str]) -> None:
        pending = list(dict.fromkeys(keyword for keyword in keywords if keyword not in keyword_rows))
        if not pending:
            return
        with concurrent.futures.ThreadPoolExecutor(max_workers=min(5, len(pending))) as pool:
            futures = {pool.submit(client.fetch_reports_for_keyword, keyword, years, timeout): keyword for keyword in pending}
            for future in concurrent.futures.as_completed(futures):
                keyword = futures[future]
                try:
                    result = future.result()
                except Exception as exc:  # noqa: BLE001
                    raise SourceError(
                        f"Wanzhong report query failed for {keyword!r}: {type(exc).__name__}: {compact(exc, 300)}"
                    ) from exc
                keyword_rows[keyword] = result["rows"]
                keyword_status[keyword] = {"pages": result["pages"], "rows": result["count"]}
                for report in result["rows"]:
                    report_id = compact(report.get("id"))
                    if report_id:
                        all_reports.setdefault(report_id, report)

    primary_keywords = [keyword for row in rows for keyword in report_keywords(row)[:1]]
    load_keywords(primary_keywords)
    strong, weak = match_reports(rows, list(all_reports.values()))

    fallback_keywords: list[str] = []
    for row in rows:
        if strong[row.row_number]:
            continue
        fallback_keywords.extend(report_keywords(row)[1:])
    load_keywords(fallback_keywords)
    strong, weak = match_reports(rows, list(all_reports.values()))
    status = {
        "ok": True,
        "years": years,
        "calls": client.call_count - calls_before,
        "keywords": len(keyword_rows),
        "rows": sum(len(value) for value in keyword_rows.values()),
        "unique": len(all_reports),
        "byKeyword": keyword_status,
    }
    return strong, weak, status


def state_for_plan(row: TableRow, orders: list[dict[str, Any]], historical: list[dict[str, Any]], reports: list[dict[str, Any]]) -> str:
    current_year = dt.datetime.now(TZ).year
    active = [order for order in orders if order.get("_sourceYear") == current_year and not is_invalid_order(order)]
    history = [order for order in historical if order.get("_sourceYear") != current_year and not is_invalid_order(order)]
    valid_reports = [report for report in reports if report_is_valid(report)]
    if active:
        if all(compact(order.get("status")).lower() == "pass" and compact(order.get("current_step_id")).lower() == "finish" for order in active):
            return "已完成"
        steps = {compact(order.get("current_step_id")).lower() for order in active}
        if steps & PAID_OR_LATER_STEPS:
            return "已下单-履约中"
        if "pay" in steps:
            return "已下单-待付"
        return "已下单-待签"
    if history:
        return "仅有历史订单"
    if valid_reports:
        return "已报备-未下单"
    if orders or reports:
        return "疑似关联-待确认"
    return "未查到本次订单"


def conflict_list(row: TableRow, state: str, orders: list[dict[str, Any]]) -> list[str]:
    risk = row.risk
    conflicts: list[str] = []
    completed_order = state == "已完成"
    paid_order = any(order_is_paid_or_later(order) for order in orders if order.get("_sourceYear") == dt.datetime.now(TZ).year)
    active_unpaid = bool(orders) and not paid_order
    risk_completed = "已确收" in risk or "完成" in risk
    recognition = any(token in risk for token in ("可确收", "争取确收", "已确收"))
    non_recognized = not any(token in risk for token in ("可确收", "争取确收", "已确收"))

    if completed_order and "已确收" not in risk:
        conflicts.append("已完成 vs 非已确收")
    if risk_completed and not completed_order:
        conflicts.append("H已确收/完成 vs 系统非已完成")
    if paid_order and non_recognized:
        conflicts.append("已付款/履约 vs H非可确收/争取确收/已确收")
    if active_unpaid and any(token in risk for token in ("可确收", "争取确收")):
        conflicts.append("未付款 vs H可确收/争取确收")
    if state in {"仅有历史订单", "未查到本次订单", "已报备-未下单", "疑似关联-待确认"} and (risk_completed or recognition):
        conflicts.append("无本次付款/完成证据 vs H已确收/可确收")
    return list(dict.fromkeys(conflicts))


def plan_row(
    row: TableRow,
    orders: list[dict[str, Any]],
    historical: list[dict[str, Any]],
    reports: list[dict[str, Any]],
    weak_orders: list[dict[str, Any]],
    weak_reports: list[dict[str, Any]],
) -> RowPlan:
    state = state_for_plan(row, orders, historical, reports)
    if state == "未查到本次订单" and (weak_orders or weak_reports):
        state = "疑似关联-待确认"
    current_year = dt.datetime.now(TZ).year
    active = [order for order in orders if order.get("_sourceYear") == current_year and not is_invalid_order(order)]
    history = [order for order in historical if order.get("_sourceYear") != current_year and not is_invalid_order(order)]
    amount = sum((order_amount(order) for order in active), Decimal("0"))
    order_ids = [compact(order.get("id")) for order in sorted(active, key=order_created_key, reverse=True)]
    order_ids = list(dict.fromkeys(order_ids))
    difference = row.revenue - amount if active else Decimal("0")
    conflicts = conflict_list(row, state, active)

    valid_reports = [report for report in reports if report_is_valid(report)]
    report_refs = [
        f"{compact(report.get('status'))}/{compact(report.get('follow_status')) or '-'}"
        for report in valid_reports
    ]
    basis: list[str] = []
    if any(row.project_id and row.project_id in {compact(order.get("id")), compact((order.get("report") or {}).get("id")), compact((order.get("report") or {}).get("project_id"))} for order in active):
        basis.append("项目ID")
    if active:
        basis.append("伙伴+项目/客户")
    if valid_reports:
        basis.append("有效报备")
    if history:
        basis.append("历史订单")
    if not basis and (weak_orders or weak_reports):
        basis.append("弱关联")

    if state == "已完成":
        note = f"截至{dt.datetime.now(TZ).date().isoformat()}：{len(active)}笔订单均已完成，实付合计{format_money(amount)}元。"
        action = "核对H是否应更新为已确收"
    elif state == "已下单-履约中":
        note = f"截至{dt.datetime.now(TZ).date().isoformat()}：{len(active)}笔订单已进入履约阶段，实付合计{format_money(amount)}元。"
        action = "跟进行交付/授权/验收"
    elif state == "已下单-待付":
        note = f"截至{dt.datetime.now(TZ).date().isoformat()}：{len(active)}笔订单已创建，当前待付款，金额合计{format_money(amount)}元。"
        action = "催付款并跟进后续履约"
    elif state == "已下单-待签":
        note = f"截至{dt.datetime.now(TZ).date().isoformat()}：{len(active)}笔订单已创建，当前待签/审核，金额合计{format_money(amount)}元。"
        action = "推动签署并跟踪付款"
    elif state == "已报备-未下单":
        note = f"截至{dt.datetime.now(TZ).date().isoformat()}：已有有效报备（{'、'.join(report_refs)}），未查到订单。"
        action = "推动签约下单"
    elif state == "仅有历史订单":
        historical_amount = sum((order_amount(order) for order in history), Decimal("0"))
        note = f"本年度未查到订单；历史订单{len(history)}笔，合计{format_money(historical_amount)}元，不计入本期。"
        action = "确认本年度新增计划，勿重复计入历史订单"
    elif state == "疑似关联-待确认":
        note = "仅找到弱关联订单/报备，项目归属或产品范围无法确认，未计入订单数量与金额。"
        action = "确认项目归属后再按订单核对"
    else:
        note = "本年度及历史查询窗口内未找到匹配订单或有效报备。"
        action = "确认项目名称、伙伴和客户后重试"
    if conflicts:
        note += " H/L冲突：" + "；".join(conflicts) + "。"
        action = "先核对H与系统订单/报备证据，按实际证据修正A:K"

    system_values = [
        state,
        str(len(active)) if active else "0",
        format_money(amount) if active else "",
        format_money(difference) if active else "",
        "；".join(order_ids),
        note,
        action,
        "+".join(basis),
    ]
    return RowPlan(
        row=row,
        values=system_values,
        orders=active,
        historical_orders=history,
        reports=reports,
        weak_orders=weak_orders,
        weak_reports=weak_reports,
        state=state,
        conflicts=conflicts,
    )


def apply_secondary_plan(primary: RowPlan, row: TableRow) -> RowPlan:
    values = list(primary.values)
    values[1] = "0"
    values[2] = ""
    values[3] = ""
    values[4] = ""
    values[5] = f"与第{primary.row.row_number}行同一项目，已合并核对；订单不重复计入。"
    values[6] = "无需重复处理"
    values[7] = "去重合并"
    return RowPlan(
        row=row,
        values=values,
        state=primary.state,
        conflicts=[],
        secondary_of=primary.row.row_number,
    )


def build_plans(
    rows: list[TableRow],
    primary_rows: list[TableRow],
    secondary: dict[int, int],
    orders: list[dict[str, Any]],
    reports: list[dict[str, Any]],
) -> list[RowPlan]:
    assigned, weak_orders = assign_orders(primary_rows, orders)
    strong_reports, weak_reports = match_reports(primary_rows, reports)
    plans: dict[int, RowPlan] = {}
    for row in primary_rows:
        row_orders = assigned[row.row_number]
        historical = [order for order in row_orders if order.get("_sourceYear") != dt.datetime.now(TZ).year]
        current = [order for order in row_orders if order.get("_sourceYear") == dt.datetime.now(TZ).year]
        plans[row.row_number] = plan_row(
            row,
            current,
            historical,
            strong_reports[row.row_number],
            weak_orders[row.row_number],
            weak_reports[row.row_number],
        )
    output: list[RowPlan] = []
    for row in rows:
        if row.row_number in plans:
            output.append(plans[row.row_number])
        else:
            primary_row_number = secondary[row.row_number]
            output.append(apply_secondary_plan(plans[primary_row_number], row))
    return output


def rows_as_json(rows: list[list[str]]) -> list[list[str]]:
    return [[compact(value, 4000) for value in row[:19]] for row in rows]


def table_row_map(snapshot: TableSnapshot) -> dict[int, list[str]]:
    return {index: values for index, values in enumerate(snapshot.rows, start=1)}


def build_diff(pre: TableSnapshot, plans: list[RowPlan]) -> list[dict[str, Any]]:
    diff: list[dict[str, Any]] = []
    for plan in plans:
        if not plan.changed:
            continue
        columns = [
            SYSTEM_COLUMNS[index]
            for index, (before, after) in enumerate(zip(plan.row.system_values, plan.values))
            if not system_column_equal(SYSTEM_COLUMNS[index], before, after)
        ]
        diff.append({
            "row": plan.row.row_number,
            "columns": columns,
            "before": {SYSTEM_COLUMNS[index]: plan.row.system_values[index] for index in range(8)},
            "after": {SYSTEM_COLUMNS[index]: plan.values[index] for index in range(8)},
            "state": plan.state,
            "conflicts": plan.conflicts,
            "secondaryOf": plan.secondary_of,
        })
    return diff


def write_ranges(plans: list[RowPlan]) -> list[tuple[int, list[list[str]]]]:
    plan_by_row = {plan.row.row_number: plan for plan in plans}
    changed_rows = sorted(plan.row.row_number for plan in plans if plan.changed)
    ranges: list[tuple[int, list[list[str]]]] = []
    index = 0
    while index < len(changed_rows):
        start = changed_rows[index]
        end = start
        index += 1
        while index < len(changed_rows) and changed_rows[index] == end + 1:
            end = changed_rows[index]
            index += 1
        values: list[list[str]] = []
        for row_number in range(start, end + 1):
            plan = plan_by_row.get(row_number)
            if plan is None:
                raise WriteError(f"refusing to write across unprocessed row {row_number}")
            values.append(plan.values)
        ranges.append((start, values))
    return ranges


def verify_post_snapshot(pre: TableSnapshot, post: TableSnapshot, plans: list[RowPlan]) -> dict[str, Any]:
    pre_rows = table_row_map(pre)
    post_rows = table_row_map(post)
    errors: list[str] = []
    for row_number, before in pre_rows.items():
        after = post_rows.get(row_number)
        if after is None:
            errors.append(f"row {row_number}: missing after write")
            continue
        if before[:11] != after[:11]:
            errors.append(f"row {row_number}: A:K changed")
    if len(post_rows) != len(pre_rows):
        errors.append(f"row count changed: pre={len(pre_rows)} post={len(post_rows)}")
    plan_by_row = {plan.row.row_number: plan for plan in plans}
    for row_number, before in pre_rows.items():
        after = post_rows.get(row_number, [""] * 19)
        plan = plan_by_row.get(row_number)
        expected_system = plan.values if plan else before[SYSTEM_START_COLUMN:19]
        actual_system = after[SYSTEM_START_COLUMN:19]
        for index, column in enumerate(SYSTEM_COLUMNS):
            expected = expected_system[index] if index < len(expected_system) else ""
            actual = actual_system[index] if index < len(actual_system) else ""
            if not system_column_equal(column, expected, actual):
                errors.append(
                    f"row {row_number} {column}: expected {_verification_cell_text(expected)}, "
                    f"actual {_verification_cell_text(actual)}"
                )
    if errors:
        raise VerificationError("; ".join(errors[:12]))
    return {
        "ok": True,
        "checkedRows": len(pre_rows),
        "humanColumnsUnchanged": "A:K",
        "systemColumnsVerified": "L:S",
    }


def notification_message(week: str, plans: list[RowPlan], diff: list[dict[str, Any]]) -> str:
    managers = [name for name, _ in MANAGER_OPEN_DINGTALK_IDS]
    manager_views = "、".join(f"“{MANAGER_VIEW_NAMES[name]}”" for name in managers)
    changed = len(diff)
    data_rows = len(plans)
    conflicts = [conflict for plan in plans for conflict in plan.conflicts]
    order_count = sum(len(plan.orders) for plan in plans)
    lines = [
        f"**华东商城签单确收增量｜{week}**  ",
        f"[查看增量表]({TABLE_URL})  ",
        f"系统核对完成：有效业务行{data_rows}条，更新{changed}行，匹配订单{order_count}笔，H/L冲突{len(conflicts)}条。  ",
        "绿色必填：D伙伴名称、E增量收入、H风险和进展、I客户名称、J伙伴经理；请仅在有变化时编辑A:K。  ",
        "蓝色L:S为单找找自动生成，请勿手改。  ",
        f"个人待办视图：每位经理首次打开后请选择自己的“姓名｜待办”视图；之后钉钉会保留个人选择。  ",
        f"可用视图：{manager_views}。  ",
        f"{XIAOZHI_NAME}等同{XIAOZHI_VIEW_MANAGER}：请使用“{MANAGER_VIEW_NAMES[XIAOZHI_VIEW_MANAGER]}”，仅能代表{XIAOZHI_VIEW_MANAGER}操作。  ",
        "无变化请在本群回复：@单找找 无变化  ",
        " ".join(f"@{name}" for name, _ in NOTIFICATION_OPEN_DINGTALK_IDS),
    ]
    return "\n".join(lines).strip()


def load_week_state(path: Path) -> dict[str, Any]:
    try:
        payload = json.loads(path.read_text(encoding="utf-8"))
        return payload if isinstance(payload, dict) else {}
    except (OSError, json.JSONDecodeError):
        return {}


def week_already_sent(ledger_dir: Path, week: str) -> bool:
    state = load_week_state(ledger_dir / "week-state" / f"{week}.json")
    if compact(state.get("notificationStatus")) == "sent":
        return True
    ledger_path = ledger_dir / "ledger.jsonl"
    if not ledger_path.exists():
        return False
    try:
        with ledger_path.open(encoding="utf-8") as handle:
            for line in handle:
                try:
                    record = json.loads(line)
                except json.JSONDecodeError:
                    continue
                if record.get("week") == week and (record.get("notification") or {}).get("status") == "sent":
                    return True
    except OSError:
        return False
    return False


def snapshot_payload(snapshot: TableSnapshot, processed_rows: list[int]) -> dict[str, Any]:
    return {
        "capturedAt": snapshot.read_at,
        "nodeId": NODE_ID,
        "sheetId": SHEET_ID,
        "headers": snapshot.headers,
        "lastNonEmptyRow": snapshot.last_nonempty_row,
        "processedRows": processed_rows,
        "rows": rows_as_json(snapshot.rows),
    }


def restore_pre_snapshot(run_dir: Path, client: DingTalkSheetClient) -> None:
    """Restore only L:S from a saved pre snapshot; A:K are never written."""
    payload = json.loads((run_dir / "pre.json").read_text(encoding="utf-8"))
    rows = payload.get("rows") or []
    processed = {int(value) for value in payload.get("processedRows") or []}
    for row_number in sorted(processed):
        if row_number < 2 or row_number > len(rows):
            continue
        values = (rows[row_number - 1] + [""] * 19)[11:19]
        client.update_rows(row_number, [values])
    current = client.read_snapshot()
    for row_number in sorted(processed):
        values = (rows[row_number - 1] + [""] * 19)[11:19]
        actual = current.rows[row_number - 1][11:19]
        if actual != values:
            raise VerificationError(f"rollback verification failed at row {row_number}")


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("dry-run", "apply", "notify"))
    parser.add_argument("--dws", type=Path, default=Path(os.environ.get("DWS_PATH", DEFAULT_DWS)))
    parser.add_argument("--octobus-url", default=os.environ.get("OCTOBUS_URL", DEFAULT_OCTOBUS_URL))
    parser.add_argument("--capset", default=os.environ.get("OCTOBUS_CAPSET", DEFAULT_CAPSET))
    parser.add_argument("--instance", default=os.environ.get("WANZHONG_INSTANCE", DEFAULT_INSTANCE))
    parser.add_argument("--ledger-dir", type=Path, default=DEFAULT_LEDGER_DIR)
    parser.add_argument("--lookback-years", type=int, default=DEFAULT_LOOKBACK_YEARS)
    parser.add_argument("--timeout", type=int, default=45)
    parser.add_argument("--json", action="store_true", help="print the final ledger object")
    return parser.parse_args(argv)


def execute(args: argparse.Namespace) -> tuple[int, dict[str, Any]]:
    started = dt.datetime.now(TZ)
    run_id = make_run_id(started)
    week = week_key(started)
    run_dir = args.ledger_dir / "runs" / run_id
    run_dir.mkdir(parents=True, exist_ok=True)
    ledger: dict[str, Any] = {
        "schemaVersion": 1,
        "runId": run_id,
        "week": week,
        "mode": args.mode,
        "startedAt": started.isoformat(timespec="seconds"),
        "finishedAt": "",
        "status": "running",
        "table": {"nodeId": NODE_ID, "sheetId": SHEET_ID, "url": TABLE_URL, "group": GROUP_ID},
        "sourceStatus": {},
        "rowCounts": {},
        "write": {"status": "not_started"},
        "verification": {"status": "not_started"},
        "viewValidation": {"status": "not_started"},
        "notification": {"status": "not_started", "uuid": notification_uuid(week)},
        "conflicts": [],
        "artifacts": {},
        "error": "",
    }
    exit_code = EXIT_OK
    try:
        sheet = DingTalkSheetClient(args.dws, timeout=args.timeout)
        source = OctoBusWanzhongClient(
            args.octobus_url,
            capset=args.capset,
            instance=args.instance,
            timeout=args.timeout,
        )
        years = source_years(args.lookback_years, started)
        pre = sheet.read_snapshot()
        rows = validate_table(pre)
        primary_rows, secondary = duplicate_groups(rows)
        processed_rows = [row.row_number for row in rows]
        atomic_write_json(run_dir / "pre.json", snapshot_payload(pre, processed_rows))
        ledger["artifacts"]["pre"] = "pre.json"

        orders, order_status = fetch_orders(source, years, args.timeout)
        # Report lookups are only needed where global order matching did not find a
        # strong candidate. This avoids broad, expensive keyword searches such as
        # "waf采购" when the order source already resolves the row.
        preliminary_orders, _ = assign_orders(primary_rows, orders)
        report_candidate_rows = [row for row in primary_rows if not preliminary_orders[row.row_number]]
        reports, weak_reports, report_status = fetch_reports_for_rows(
            source, report_candidate_rows, years, args.timeout
        )
        # The weak report map is recomputed below after all fallback keywords are loaded.
        reports_flat = [report for values in reports.values() for report in values]
        plans = build_plans(rows, primary_rows, secondary, orders, reports_flat)
        diff = build_diff(pre, plans)
        conflicts = [
            {
                "row": plan.row.row_number,
                "manager": plan.row.manager,
                "risk": plan.row.risk,
                "state": plan.state,
                "types": plan.conflicts,
            }
            for plan in plans
            if plan.conflicts
        ]
        ledger["sourceStatus"] = {"orders": order_status, "reports": report_status}
        ledger["rowCounts"] = {
            "sheetRows": max(0, len(pre.rows) - 1),
            "dataRows": len(rows),
            "primaryRows": len(primary_rows),
            "mergedDuplicateRows": len(secondary),
            "changedRows": len(diff),
            "unchangedRows": len(plans) - len(diff),
            "matchedCurrentOrders": sum(len(plan.orders) for plan in plans),
            "historicalOrders": sum(len(plan.historical_orders) for plan in plans),
        }
        ledger["conflicts"] = conflicts
        atomic_write_json(run_dir / "planned.json", {
            "plans": [
                {
                    "row": plan.row.row_number,
                    "manager": plan.row.manager,
                    "state": plan.state,
                    "values": dict(zip(SYSTEM_COLUMNS, plan.values)),
                    "conflicts": plan.conflicts,
                    "secondaryOf": plan.secondary_of,
                }
                for plan in plans
            ],
            "messagePreview": notification_message(week, plans, diff),
        })
        atomic_write_json(run_dir / "diff.json", {"changes": diff})
        ledger["artifacts"].update({"planned": "planned.json", "diff": "diff.json"})

        if args.mode == "dry-run":
            try:
                view_payload = sheet.list_filter_views()
                view_validation = validate_manager_views(view_payload, pre.last_nonempty_row)
            except ViewValidationError as exc:
                ledger["viewValidation"] = {
                    "status": "failed",
                    "error": compact(exc, 500),
                }
                raise
            ledger["viewValidation"] = {"status": "success", **view_validation}
            ledger["write"] = {"status": "skipped_dry_run"}
            ledger["verification"] = {"status": "skipped_dry_run"}
            ledger["notification"] = {"status": "skipped_dry_run", "uuid": notification_uuid(week)}
            ledger["status"] = "success"
        else:
            ranges = write_ranges(plans)
            if ranges:
                writes = [sheet.update_rows(start, values) for start, values in ranges]
                ledger["write"] = {
                    "status": "success",
                    "changedRows": len(diff),
                    "ranges": writes,
                }
            else:
                ledger["write"] = {"status": "no_change", "changedRows": 0, "ranges": []}
            ledger["artifacts"]["writeResult"] = "ledger.write"
            post = sheet.read_snapshot()
            atomic_write_json(run_dir / "post.json", snapshot_payload(post, processed_rows))
            ledger["artifacts"]["post"] = "post.json"
            verification = verify_post_snapshot(pre, post, plans)
            ledger["verification"] = {"status": "success", **verification}
            if args.mode != "notify":
                ledger["viewValidation"] = {"status": "skipped_apply"}
            if args.mode == "notify":
                if week_already_sent(args.ledger_dir, week):
                    ledger["viewValidation"] = {"status": "skipped_duplicate_week"}
                    ledger["notification"] = {
                        "status": "skipped_duplicate_week",
                        "uuid": notification_uuid(week),
                    }
                else:
                    try:
                        view_payload = sheet.list_filter_views()
                        view_validation = validate_manager_views(view_payload, pre.last_nonempty_row)
                    except ViewValidationError as exc:
                        ledger["viewValidation"] = {
                            "status": "failed",
                            "error": compact(exc, 500),
                        }
                        raise
                    ledger["viewValidation"] = {"status": "success", **view_validation}
                    message = notification_message(week, plans, diff)
                    week_state_dir = args.ledger_dir / "week-state"
                    week_state_dir.mkdir(parents=True, exist_ok=True)
                    atomic_write_json(
                        week_state_dir / f"{week}.json",
                        {
                            "week": week,
                            "notificationStatus": "attempted",
                            "uuid": notification_uuid(week),
                            "runId": run_id,
                            "updatedAt": now_iso(),
                        },
                    )
                    ledger["notification"] = {
                        "status": "attempted",
                        "uuid": notification_uuid(week),
                    }
                    try:
                        sent = sheet.send_group_message(
                            "华东商城签单确收增量",
                            message,
                            notification_uuid(week),
                        )
                    except NotificationError as exc:
                        ledger["notification"] = {
                            "status": "unknown",
                            "uuid": notification_uuid(week),
                            "error": compact(exc, 300),
                        }
                        atomic_write_json(
                            week_state_dir / f"{week}.json",
                            {
                                "week": week,
                                "notificationStatus": "unknown",
                                "uuid": notification_uuid(week),
                                "runId": run_id,
                                "updatedAt": now_iso(),
                                "error": compact(exc, 300),
                            },
                        )
                        raise
                    else:
                        ledger["notification"] = {
                            "status": "sent",
                            "uuid": notification_uuid(week),
                            **sent,
                        }
                        atomic_write_json(
                            week_state_dir / f"{week}.json",
                            {
                                "week": week,
                                "notificationStatus": "sent",
                                "uuid": notification_uuid(week),
                                "runId": run_id,
                                "openTaskId": sent.get("openTaskId", ""),
                                "updatedAt": now_iso(),
                            },
                        )
            ledger["status"] = "success"
    except PipelineError as exc:
        exit_code = exc.exit_code
        ledger["status"] = "failed"
        ledger["error"] = compact(exc, 1000)
        if args.mode == "notify" and ledger.get("notification", {}).get("status") == "not_started":
            ledger["notification"] = {
                "status": "skipped_fail_closed",
                "uuid": notification_uuid(week),
                "reason": compact(exc, 300),
            }
    except Exception as exc:  # noqa: BLE001 - every failure must be audited.
        exit_code = 1
        ledger["status"] = "failed"
        ledger["error"] = f"{type(exc).__name__}: {compact(exc, 900)}"
        if args.mode == "notify" and ledger.get("notification", {}).get("status") == "not_started":
            ledger["notification"] = {
                "status": "skipped_fail_closed",
                "uuid": notification_uuid(week),
                "reason": compact(exc, 300),
            }
    finally:
        ledger["finishedAt"] = now_iso()
        try:
            atomic_write_json(run_dir / "ledger.json", ledger)
            atomic_write_json(args.ledger_dir / "latest.json", ledger)
            with (args.ledger_dir / "ledger.jsonl").open("a", encoding="utf-8") as handle:
                handle.write(json.dumps(ledger, ensure_ascii=False, separators=(",", ":")) + "\n")
        except Exception as exc:  # noqa: BLE001
            print(f"ledger write failed: {type(exc).__name__}: {exc}", file=sys.stderr)
            return EXIT_LEDGER, ledger
    return exit_code, ledger


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)
    exit_code, ledger = execute(args)
    if args.json:
        print(json.dumps(ledger, ensure_ascii=False, indent=2))
    elif exit_code == EXIT_OK:
        print(
            f"{ledger['mode']}: {ledger['status']} week={ledger['week']} "
            f"rows={ledger.get('rowCounts', {}).get('dataRows', 0)} "
            f"changed={ledger.get('rowCounts', {}).get('changedRows', 0)} "
            f"write={ledger.get('write', {}).get('status')} "
            f"verify={ledger.get('verification', {}).get('status')} "
            f"notify={ledger.get('notification', {}).get('status')}"
        )
    else:
        print(f"increment refresh failed ({exit_code}): {ledger.get('error', 'unknown error')}", file=sys.stderr)
    return exit_code


if __name__ == "__main__":
    raise SystemExit(main())
