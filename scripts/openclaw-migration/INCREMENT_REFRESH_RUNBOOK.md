# 华东商城签单确收增量表刷新 Runbook

## Contract

- DingTalk node: `QG53mjyd80RMZQmZSz5mEA1gV6zbX04v`
- Sheet ID: `kgqie6hm`
- Group: `共享AI员工-东区一组` / `cid/4gQKmGubFKZzDTADlYOqw==`
- Mentions: the five manager `openDingTalkId` values plus 小智同学 via `--at-open-dingtalk-ids`; never use `--at-all`.
- 小智同学 maps to `安金彪｜待办` and can act only for 安金彪.
- Manager views: `姓名｜待办`, criterion J (0-based 9) = `["", manager]`, range must cover A1:S through the current non-empty row.
- View checks are read-only and idempotent; missing/wrong views or a failed list call block notification. No document permissions are changed.
- Schedule target: every Tuesday 09:45 Asia/Shanghai, first run 2026-12-15.
- Pipeline: `refresh -> write L:S -> verify -> validate manager views -> notify`.
- Green/human fields are D/E/H/I/J. Never modify A:K. H is never written.
- Only blue system fields L:S are generated.
- Any source, write, or verification failure exits non-zero before group notification.
- A notification already recorded as `sent` for the same ISO week is skipped.
- The script does not create the Orca automation. The coordinator owns that step.

Wanzhong is read only through the existing OctoBus capability
`localcli.v1.LocalCliToolbox/RunWanzhong`. The local-cli instance injects the
runtime `WANZHONG_TOKEN`/`WANZHONG_API_TOKEN` into the subprocess; this script
never reads, prints, or persists either token and never calls the Wanzhong HTTP
API directly. The current live probe returned 2026 orders and reports normally.

## Commands

Run from the repository root:

```bash
cd /Users/shujianda/Desktop/OH-WorkSpace/octobus
```

Focused tests:

```bash
python3 scripts/openclaw-migration/test_refresh_increment_table.py
```

Dry-run against current live DingTalk and Wanzhong data (never writes/sends):

```bash
python3 scripts/openclaw-migration/refresh_increment_table.py dry-run --json
```

Apply refresh, write L:S, and verify (never sends):

```bash
python3 scripts/openclaw-migration/refresh_increment_table.py apply --json
```

Full Tuesday pipeline, including a single idempotent group notification:

```bash
python3 scripts/openclaw-migration/refresh_increment_table.py notify --json
```

The automation entry point should be the `notify` command above. Do not run
`apply` and `notify` as two independent scheduled jobs; `notify` already
re-runs the complete refresh/write/verify sequence before sending.

## Exit codes

| Code | Meaning |
| ---: | --- |
| 0 | Success, no-change success, dry-run success, or duplicate-week notify skip |
| 1 | Unexpected internal failure |
| 2 | Invalid CLI usage |
| 3 | Wanzhong/OctoBus source failure; no write and no send |
| 4 | DingTalk read/header/table validation failure; no write and no send |
| 5 | DingTalk L:S write failure; no send |
| 6 | Post-write or manager-view pre-notification verification failure; no send |
| 7 | Group notification failure; table may already be written |
| 8 | Audit ledger write failure |

A non-zero exit must not be converted to success by the scheduler. For code 7,
the same weekly notification UUID is reused on retry, so DWS can suppress a
duplicate if the first request reached DingTalk.

## Audit artifacts

Root: `.tmp/openclaw-migration/increment-refresh/`

- `latest.json`: latest run summary.
- `ledger.jsonl`: append-only run ledger.
- `runs/<run-id>/pre.json`: pre-write A:S snapshot plus processed row numbers.
- `runs/<run-id>/diff.json`: exact L:S before/after and changed columns.
- `runs/<run-id>/planned.json`: canonical states, planned L:S, conflicts, message preview.
- `runs/<run-id>/post.json`: post-write A:S snapshot for apply/notify.
- `runs/<run-id>/ledger.json`: source status, row counts, write result, table/view verification, notification result.
- `week-state/<YYYY-Www>.json`: weekly notification state and idempotency UUID.

Snapshots and ledgers contain business data but no runtime tokens.

## Verification and failure behavior

`apply` and `notify` re-read the sheet after writing and require:

1. every A:K cell is byte-for-byte unchanged;
2. every processed row's L:S matches the planned value semantically:
   - M, N, and O compare numerically after stripping thousands separators,
     currency symbols, and whitespace; M is parsed as an integer, N/O as
     `Decimal`, and blank matches only blank;
   - L, P, Q, R, and S compare as exact strings;
3. unprocessed rows' L:S are unchanged;
4. row count did not change.

Numeric formatting such as planned `-200.00` and DingTalk readback `-200` is
equivalent. A real numeric mismatch still raises exit 6 and leaves notification
`skipped_fail_closed`. Verification failures identify the row, column, expected
value, and actual value.

For `notify`, the five `姓名｜待办` views are read again immediately before a
send. Each must exist exactly once, filter only criterion key `9` with a values
filter containing `["", manager]`, and cover at least A1:S through the current
last non-empty row. Any mismatch raises exit 6 and leaves notification
`skipped_fail_closed`.

The notification step is unreachable unless all checks pass. Wanzhong pagination
must end with a short page; a max-page ceiling, HTTP error, non-JSON response,
non-zero CLI exit, or stderr all fail the run rather than becoming a zero-order
state.

## Stop procedure

1. Disable or delete the Orca automation that invokes `notify`.
2. Do not stop shared `dws`, OctoBus, or the Wanzhong capability; other work uses them.
3. Confirm no run is active by checking the newest `ledger.jsonl` record.
4. Run `dry-run` to inspect the next plan without mutation.

If an automation was already replaced, leave only one enabled Tuesday task.

## Rollback procedure

The pre snapshot is the rollback source. The helper writes only L:S and verifies
the restore; it never touches A:K.

```bash
cd /Users/shujianda/Desktop/OH-WorkSpace/octobus
RUN_DIR=".tmp/openclaw-migration/increment-refresh/runs/<run-id>" \
python3 - <<'PY'
import os
import sys
from pathlib import Path
sys.path.insert(0, "scripts/openclaw-migration")
from refresh_increment_table import DingTalkSheetClient, restore_pre_snapshot
restore_pre_snapshot(Path(os.environ["RUN_DIR"]), DingTalkSheetClient())
PY
```

If a group message was already sent, rollback cannot recall it. Stop the
automation, restore the table if needed, and have the coordinator publish a
short correction in the same group.

## Current live dry-run evidence

Validated 2026-12-09 Asia/Shanghai:

- Run: `20261209T133549131466+0800`
- Result: success, five views validated, no write, no send.
- Dynamic sheet data rows: 54 manager-owned rows (56 non-empty business rows observed, including the merged duplicate/section layout).
- Wanzhong orders: 858 unique rows across 2024-2026.
- Wanzhong report lookups: 266 unique rows across 35 targeted keywords.
- Current orders merged into plans: 48.
- H/L conflict findings: 12 across 10 rows.
- Artifacts: `.tmp/openclaw-migration/increment-refresh/runs/20261209T133549131466+0800/`
