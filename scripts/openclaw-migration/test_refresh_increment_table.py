#!/usr/bin/env python3
from __future__ import annotations

import argparse
import copy
import datetime as dt
import json
import sys
import tempfile
import unittest
from decimal import Decimal
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import refresh_increment_table as tired  # noqa: E402


HEADERS = [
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


def table_row(
    *,
    project_id: str = "",
    project: str = "项目",
    partner: str = "江苏策腾智能科技有限公司",
    revenue: str = "¥10,000",
    risk: str = "可签单",
    customer: str = "客户",
    manager: str = "程健",
    system: list[str] | None = None,
) -> list[str]:
    values = [""] * 19
    values[0] = project_id
    values[1] = project
    values[2] = "安全产品"
    values[3] = partner
    values[4] = revenue
    values[5] = "销售"
    values[6] = "江苏非金"
    values[7] = risk
    values[8] = customer
    values[9] = manager
    values[10] = ""
    values[11:19] = system or ["", "", "", "", "", "", "", ""]
    return values


def manager_views_payload(last_row: int = 58) -> dict:
    return {
        "success": True,
        "filterViews": [
            {
                "id": f"view-{index}",
                "name": tired.MANAGER_VIEW_NAMES[manager],
                "range": f"A1:S{max(200, last_row)}",
                "criteria": {
                    "9": {
                        "filterType": "values",
                        "visibleValues": ["", manager],
                    }
                },
            }
            for index, (manager, _) in enumerate(tired.MANAGER_OPEN_DINGTALK_IDS, start=1)
        ],
    }


def snapshot(rows: list[list[str]]) -> tired.TableSnapshot:
    return tired.TableSnapshot(
        rows=[HEADERS, *copy.deepcopy(rows)],
        read_at="2026-12-09T10:00:00+08:00",
        last_nonempty_row=len(rows) + 1,
        info={},
    )


def order(
    order_id: str,
    *,
    year: int,
    partner: str = "江苏策腾智能科技有限公司",
    project: str = "光谷国际自由贸易产业基地一期配套综保里工程总承包（EPC）",
    customer: str = "武汉光谷交通投资集团有限公司",
    amount: str = "10000",
    status: str = "wait",
    step: str = "sign",
    report_id: str = "report-1",
    created_at: str | None = None,
) -> dict:
    return {
        "id": order_id,
        "channel_name": partner,
        "report": {
            "id": report_id,
            "project_name": project,
            "company_name": customer,
        },
        "price": amount,
        "actual_price": amount,
        "real_payment_price": amount,
        "status": status,
        "current_step_id": step,
        "created_at": created_at or f"{year}-12-09T10:00:00+08:00",
        "finished_at": f"{year}-12-10T10:00:00+08:00" if step == "finish" else None,
        "_sourceYear": year,
    }


class CoreRegressionTests(unittest.TestCase):
    def test_partner_project_prefix_candidate_is_strong(self):
        row = tired.TableRow(2, table_row(project="光谷国际等保", partner="策腾", customer="光谷国际"))
        candidate = tired.build_candidate(
            row,
            order("o1", year=2026),
            "order",
        )
        self.assertGreaterEqual(candidate.score, 68)

    def test_customer_only_match_is_not_counted_as_strong(self):
        row = tired.TableRow(2, table_row(project="省医药网闸项目", partner="江苏乾元通", customer="省医药"))
        candidate = tired.build_candidate(
            row,
            order(
                "o1",
                year=2026,
                partner="江苏乾元通信息科技有限公司",
                project="网页防篡改采购",
                customer="安徽省医药设计院",
                amount="1930",
            ),
            "order",
        )
        self.assertLess(candidate.score, 68)
        self.assertGreaterEqual(candidate.score, 45)

    def test_same_report_sibling_orders_merge_despite_amount_gap(self):
        row = tired.TableRow(2, table_row(project="太仓信息港", partner="江苏嘉玖", customer="太仓信息港", revenue="¥80,000"))
        seed = order(
            "seed",
            year=2026,
            partner="江苏嘉玖信息科技有限公司",
            project="安全防护项目",
            customer="太仓市信息港发展有限公司",
            amount="57604.8",
            status="pass",
            step="finish",
        )
        sibling = order(
            "sibling",
            year=2026,
            partner="江苏嘉玖信息科技有限公司",
            project="安全防护项目",
            customer="太仓市信息港发展有限公司",
            amount="16680",
            status="wait",
            step="confirm_acceptance",
        )
        assigned, _ = tired.assign_orders([row], [seed, sibling])
        self.assertEqual({item["id"] for item in assigned[2]}, {"seed", "sibling"})

    def test_order_assignment_deduplicates_id_and_excludes_cancelled(self):
        row = tired.TableRow(2, table_row(project="光谷国际等保", partner="策腾", customer="光谷国际"))
        rows = [row]
        orders = [
            order("same", year=2026, amount="100"),
            order("same", year=2026, amount="100"),
            order("closed", year=2026, amount="200", status="close"),
        ]
        assigned, _ = tired.assign_orders(rows, orders)
        self.assertEqual([item["id"] for item in assigned[2]], ["same"])

    def test_multiple_orders_merge_without_double_count(self):
        current = dt.datetime.now(tired.TZ).year
        row = tired.TableRow(2, table_row(project="光谷国际等保", partner="策腾", customer="光谷国际", revenue="¥170,000"))
        orders = [
            order("o1", year=current, amount="58464"),
            order("o2", year=current, amount="15680"),
            order("o3", year=current, amount="23052"),
            order("o4", year=current, amount="34295"),
            dict(order("o1", year=current, amount="58464")),
        ]
        unique = {item["id"]: item for item in orders}
        plans = tired.build_plans([row], [row], {}, list(unique.values()), [])
        self.assertEqual(plans[0].state, "已下单-待签")
        self.assertEqual(plans[0].values[1], "4")
        self.assertEqual(plans[0].values[2], "131,491.00")
        self.assertEqual(plans[0].values[4].count("o1"), 1)

    def test_all_required_states_can_be_derived(self):
        current = dt.datetime.now(tired.TZ).year
        cases = [
            ("已完成", [order("o", year=current, status="pass", step="finish")], []),
            ("已下单-履约中", [order("o", year=current, step="to_be_shipped")], []),
            ("已下单-待签", [order("o", year=current, step="sign")], []),
            ("已下单-待付", [order("o", year=current, step="pay")], []),
            (
                "已报备-未下单",
                [],
                [{
                    "id": "r",
                    "channel_name": "江苏策腾智能科技有限公司",
                    "project_name": "光谷国际自由贸易产业基地一期配套综保里工程总承包（EPC）",
                    "company": {"name": "武汉光谷交通投资集团有限公司"},
                    "status": "pass",
                    "follow_status": "following",
                }],
            ),
            ("疑似关联-待确认", [order("o", year=current)], []),
            ("仅有历史订单", [], []),
            ("未查到本次订单", [], []),
        ]
        row = tired.TableRow(2, table_row(project="光谷国际等保", partner="策腾", customer="光谷国际"))
        for expected, orders, reports in cases:
            if expected == "疑似关联-待确认":
                # Keep one weak scored item instead of a strong direct candidate.
                weak = order(
                    "weak",
                    year=current,
                    partner="江苏策腾智能科技有限公司",
                    project="完全不同项目",
                    customer="光谷国际",
                    amount="1",
                )
                weak["report"]["id"] = ""
                plans = tired.build_plans([row], [row], {}, [weak], [])
            elif expected == "仅有历史订单":
                old = order("old", year=current - 1)
                plans = tired.build_plans([row], [row], {}, [old], [])
            else:
                plans = tired.build_plans([row], [row], {}, orders, reports)
            self.assertEqual(plans[0].state, expected, expected)

    def test_valid_report_only_state(self):
        row = tired.TableRow(2, table_row(project="海普瑞安全项目", partner="常州智元", customer="海普瑞"))
        report = {
            "id": "r1",
            "channel_name": "智元（常州）数字科技有限公司",
            "project_name": "海普瑞安全项目",
            "company": {"name": "海普瑞（常州）洁净系统科技有限公司"},
            "status": "pass",
            "follow_status": "following",
        }
        plans = tired.build_plans([row], [row], {}, [], [report])
        self.assertEqual(plans[0].state, "已报备-未下单")

    def test_duplicate_table_rows_are_merged_without_double_count(self):
        current = dt.datetime.now(tired.TZ).year
        first = tired.TableRow(2, table_row(project="同一项目", partner="同一伙伴", customer="同一客户"))
        second = tired.TableRow(3, table_row(project="同一项目", partner="同一伙伴", customer="同一客户"))
        primary, secondary = tired.duplicate_groups([first, second])
        self.assertEqual([item.row_number for item in primary], [2])
        self.assertEqual(secondary, {3: 2})
        plans = tired.build_plans([first, second], primary, secondary, [order("o", year=current, partner="同一伙伴", project="同一项目", customer="同一客户")], [])
        self.assertEqual(sum(int(plan.values[1] or 0) for plan in plans), 1)
        self.assertEqual(plans[1].values[1], "0")
        self.assertEqual(plans[1].values[5], "与第2行同一项目，已合并核对；订单不重复计入。")

    def test_conflicts_cover_completed_paid_unpaid_and_missing_evidence(self):
        current = dt.datetime.now(tired.TZ).year
        completed = tired.TableRow(2, table_row(risk="可确收"))
        paid = tired.TableRow(3, table_row(risk="可签单"))
        unpaid = tired.TableRow(4, table_row(risk="可确收"))
        missing = tired.TableRow(5, table_row(risk="已确收"))
        plans = tired.build_plans(
            [completed, paid, unpaid, missing],
            [completed, paid, unpaid, missing],
            {},
            [
                order("done", year=current, status="pass", step="finish", report_id="r2", project="项目", customer="客户"),
                order("paid", year=current, step="to_be_shipped", report_id="r3", project="项目", customer="客户"),
            ],
            [],
        )
        # The repeated project/customer names mean one order is assigned once; assert conflict
        # behavior directly through the pure conflict helper as well.
        completed_conflicts = tired.conflict_list(completed, "已完成", [order("done", year=current, status="pass", step="finish")])
        paid_conflicts = tired.conflict_list(paid, "已下单-履约中", [order("paid", year=current, step="to_be_shipped")])
        unpaid_conflicts = tired.conflict_list(unpaid, "已下单-待签", [order("wait", year=current, step="sign")])
        missing_conflicts = tired.conflict_list(missing, "仅有历史订单", [])
        self.assertIn("已完成 vs 非已确收", completed_conflicts)
        self.assertIn("已付款/履约 vs H非可确收/争取确收/已确收", paid_conflicts)
        self.assertIn("未付款 vs H可确收/争取确收", unpaid_conflicts)
        self.assertIn("无本次付款/完成证据 vs H已确收/可确收", missing_conflicts)
        self.assertEqual(len(plans), 4)

    def test_diff_and_write_plan_only_touch_l_to_s(self):
        current = dt.datetime.now(tired.TZ).year
        row = tired.TableRow(2, table_row(project="光谷国际等保", partner="策腾", customer="光谷国际"))
        plans = tired.build_plans([row], [row], {}, [order("o", year=current)], [])
        diff = tired.build_diff(snapshot([row.values]), plans)
        self.assertTrue(diff)
        self.assertTrue(set(diff[0]["columns"]).issubset(set(tired.SYSTEM_COLUMNS)))
        ranges = tired.write_ranges(plans)
        self.assertEqual(ranges[0][0], 2)
        self.assertEqual(len(ranges[0][1][0]), 8)

    def test_write_ranges_do_not_cross_unprocessed_rows(self):
        current = dt.datetime.now(tired.TZ).year
        row2 = tired.TableRow(2, table_row(project="项目2", customer="客户2"))
        row4 = tired.TableRow(4, table_row(project="项目4", customer="客户4"))
        plans = tired.build_plans([row2, row4], [row2, row4], {}, [order("o", year=current, project="项目2", customer="客户2")], [])
        ranges = tired.write_ranges(plans)
        self.assertEqual([start for start, _ in ranges], [2, 4])

    def test_verification_rejects_human_column_changes(self):
        for index, column in enumerate("ABCDEFGHIJK"):
            with self.subTest(column=column):
                row = tired.TableRow(2, table_row())
                pre = snapshot([row.values])
                changed = copy.deepcopy(row.values)
                changed[index] = "被改动"
                post = snapshot([changed])
                plan = tired.RowPlan(row=row, values=row.system_values)
                with self.assertRaisesRegex(tired.VerificationError, "A:K changed"):
                    tired.verify_post_snapshot(pre, post, [plan])

    def test_verification_accepts_only_planned_system_changes(self):
        row = tired.TableRow(2, table_row())
        pre = snapshot([row.values])
        values = copy.deepcopy(row.values)
        values[11:19] = ["未查到本次订单", "0", "", "", "", "说明", "动作", "无"]
        post = snapshot([values])
        plan = tired.RowPlan(row=row, values=values[11:19])
        result = tired.verify_post_snapshot(pre, post, [plan])
        self.assertTrue(result["ok"])

    def test_numeric_formatting_equivalent_readback_passes_for_20261215_case(self):
        rows = [table_row(project=f"项目{index}") for index in range(21)]
        target = table_row(
            system=["已完成", "1", "100.00", "-199.00", "o1", "说明", "动作", "依据"]
        )
        rows.append(target)
        pre = snapshot(rows)
        planned_values = copy.deepcopy(target[11:19])
        planned_values[3] = "-200.00"
        post_rows = copy.deepcopy(rows)
        post_rows[-1][14] = "-200"
        plan = tired.RowPlan(tired.TableRow(23, target), planned_values)

        result = tired.verify_post_snapshot(pre, snapshot(post_rows), [plan])

        self.assertTrue(result["ok"])

    def test_numeric_formatting_variants_pass_for_m_n_and_o(self):
        row = tired.TableRow(
            2,
            table_row(
                system=["已完成", "1", "100.00", "-1.00", "o1", "说明", "动作", "依据"]
            ),
        )
        planned_values = [
            "已完成",
            "1 000",
            "￥12,345.60",
            "$-1,000.00",
            "o1",
            "说明",
            "动作",
            "依据",
        ]
        post_values = copy.deepcopy(row.values)
        post_values[12] = "1000"
        post_values[13] = "12,345.6"
        post_values[14] = "-1000"

        result = tired.verify_post_snapshot(
            snapshot([row.values]),
            snapshot([post_values]),
            [tired.RowPlan(row, planned_values)],
        )

        self.assertTrue(result["ok"])
        self.assertTrue(tired.system_column_equal("M", "1,000", "1000"))
        self.assertTrue(tired.system_column_equal("N", "￥12,345.60", "12345.6"))
        self.assertTrue(tired.system_column_equal("O", "$ -1,000.00", "-1000"))
        self.assertTrue(tired.system_column_equal("N", "", "   "))
        self.assertFalse(tired.system_column_equal("N", "", "0.00"))
        self.assertFalse(tired.system_column_equal("N", "100.00", "not-a-number"))

    def test_real_numeric_mismatch_still_raises_with_diagnostic(self):
        row = tired.TableRow(
            2,
            table_row(
                system=["已完成", "1", "100.00", "-200.00", "o1", "说明", "动作", "依据"]
            ),
        )
        post_values = copy.deepcopy(row.values)
        post_values[14] = "-199.00"

        with self.assertRaisesRegex(
            tired.VerificationError,
            r"row 2 O: expected -200\.00, actual -199\.00",
        ):
            tired.verify_post_snapshot(
                snapshot([row.values]),
                snapshot([post_values]),
                [tired.RowPlan(row, row.system_values)],
            )

    def test_non_numeric_system_columns_require_exact_match(self):
        for column in ("L", "P", "Q", "R", "S"):
            with self.subTest(column=column):
                row = tired.TableRow(
                    2,
                    table_row(
                        system=["已完成", "1", "100.00", "0.00", "o1", "说明", "动作", "依据"]
                    ),
                )
                index = tired.SYSTEM_COLUMNS.index(column)
                planned_values = copy.deepcopy(row.system_values)
                planned_values[index] = "expected"
                post_values = copy.deepcopy(row.values)
                post_values[tired.SYSTEM_START_COLUMN + index] = "actual"

                with self.assertRaisesRegex(
                    tired.VerificationError,
                    rf"row 2 {column}: expected expected, actual actual",
                ):
                    tired.verify_post_snapshot(
                        snapshot([row.values]),
                        snapshot([post_values]),
                        [tired.RowPlan(row, planned_values)],
                    )

    def test_semantically_equal_numeric_values_are_unchanged_without_diff(self):
        row = tired.TableRow(
            2,
            table_row(
                system=["已完成", "1,000", "￥12,345.60", "-200.00", "o1", "说明", "动作", "依据"]
            ),
        )
        semantically_equal = ["已完成", "1000", "12345.6", "-200", "o1", "说明", "动作", "依据"]
        plan = tired.RowPlan(row, semantically_equal)

        self.assertFalse(plan.changed)
        self.assertEqual(tired.build_diff(snapshot([row.values]), [plan]), [])

        changed_values = copy.deepcopy(semantically_equal)
        changed_values[4] = "o2"
        diff = tired.build_diff(snapshot([row.values]), [tired.RowPlan(row, changed_values)])
        self.assertEqual(diff[0]["columns"], ["P"])

    def test_query_failure_does_not_become_zero_orders(self):
        class Broken(tired.OctoBusWanzhongClient):
            def fetch_year(self, kind, year, timeout=None):
                raise tired.SourceError("upstream unavailable")

        with self.assertRaises(tired.SourceError):
            tired.fetch_orders(Broken(timeout=1), [2026], 1)

    def test_pagination_overflow_fails_closed(self):
        client = tired.OctoBusWanzhongClient(timeout=1)
        full_page = [{"id": str(index)} for index in range(tired.PAGE_SIZE)]
        with patch.object(client, "call", return_value=full_page):
            with patch.object(tired, "MAX_PAGES", 2):
                with self.assertRaises(tired.SourceError):
                    client.fetch_year("order", 2026, timeout=1)

    def test_manager_view_validation_accepts_exact_contract(self):
        result = tired.validate_manager_views(manager_views_payload(58), 58)
        self.assertTrue(result["ok"])
        self.assertEqual(result["required"], 5)
        self.assertEqual(result["checkedLastNonEmptyRow"], 58)
        self.assertTrue(all(view["criterion"] == "J(9)" for view in result["views"]))

        client = tired.DingTalkSheetClient(Path("/tmp/dws"))
        captured: dict[str, list[str]] = {}

        def fake_run(args, error_cls, timeout=None):
            captured["args"] = args
            return manager_views_payload(58)

        with patch.object(client, "_run", side_effect=fake_run):
            client.list_filter_views()
        self.assertEqual(captured["args"][:3], ["sheet", "filter-view", "list"])
        self.assertIn("--node", captured["args"])
        self.assertIn(tired.NODE_ID, captured["args"])
        self.assertIn("--sheet-id", captured["args"])
        self.assertIn(tired.SHEET_ID, captured["args"])

    def test_manager_view_validation_rejects_missing_wrong_criteria_and_short_range(self):
        with self.assertRaisesRegex(tired.ViewValidationError, "missing"):
            tired.validate_manager_views({"filterViews": []}, 58)

        wrong = manager_views_payload(58)
        wrong["filterViews"][0]["criteria"]["9"]["visibleValues"] = ["吴大俊"]
        with self.assertRaisesRegex(tired.ViewValidationError, "visibleValues"):
            tired.validate_manager_views(wrong, 58)

        wrong_column = manager_views_payload(58)
        wrong_column["filterViews"][0]["criteria"] = {
            "8": {"filterType": "values", "visibleValues": ["", "吴大俊"]}
        }
        with self.assertRaisesRegex(tired.ViewValidationError, "column J"):
            tired.validate_manager_views(wrong_column, 58)

        short = manager_views_payload(58)
        short["filterViews"][0]["range"] = "A1:S57"
        with self.assertRaisesRegex(tired.ViewValidationError, "does not cover"):
            tired.validate_manager_views(short, 58)

    def test_notification_uuid_is_stable_for_week(self):
        self.assertEqual(tired.notification_uuid("2026-W51"), tired.notification_uuid("2026-W51"))
        self.assertNotEqual(tired.notification_uuid("2026-W51"), tired.notification_uuid("2026-W52"))

    def test_message_links_table_and_mentions_all_managers(self):
        plans = [
            tired.RowPlan(tired.TableRow(2, table_row(manager=name)), [""] * 8)
            for name in ("程健", "吴大俊", "李晓东", "郑珺", "安金彪")
        ]
        message = tired.notification_message("2026-W51", plans, [])
        self.assertIn(tired.TABLE_URL, message)
        self.assertIn("@单找找 无变化", message)
        self.assertIn("蓝色L:S", message)
        for name in ("程健", "吴大俊", "李晓东", "郑珺", "安金彪"):
            self.assertIn("@" + name, message)
        self.assertIn("首次打开后请选择自己的“姓名｜待办”视图", message)
        self.assertIn("钉钉会保留个人选择", message)
        self.assertIn("小智同学等同安金彪", message)
        self.assertIn("“安金彪｜待办”", message)
        self.assertIn("仅能代表安金彪操作", message)
        self.assertIn("@小智同学", message)

        client = tired.DingTalkSheetClient(Path("/tmp/dws"))
        captured: dict[str, list[str]] = {}

        def fake_run(args, error_cls, timeout=None):
            captured["args"] = args
            return {"success": True, "result": {"openTaskId": "task-1"}}

        with patch.object(client, "_run", side_effect=fake_run):
            client.send_group_message("标题", message, "uuid-1")
        args = captured["args"]
        self.assertNotIn("--at-all", args)
        self.assertIn("--at-open-dingtalk-ids", args)
        mention_ids = args[args.index("--at-open-dingtalk-ids") + 1]
        self.assertEqual(
            mention_ids,
            "DmVZgiP7IPSDt6yWp7lLtliPWvn7fIiPf4Q5,"
            "DnHiPvPii0zhAEiiYoZiP6RCgglNzSyZPeMMC,"
            "Deslqe5S7Zfm6128BH7Gaw1XjfQppkTiiZ,"
            "Deslqe5S7ZfmDzl5Cp7iPNYJeY2OiiU6JA7,"
            "Deslqe5S7Zfl2m1Rh5tHSq2l1UeLyk4wa,"
            "Deslqe5S7Zfl3KlK5IKCSGAK32TJpR0XA",
        )
        self.assertEqual(len(mention_ids.split(",")), 6)


class FakeSheet:
    def __init__(self, rows: list[list[str]]):
        self.rows = [HEADERS, *copy.deepcopy(rows)]
        self.write_calls: list[tuple[int, list[list[str]]]] = []
        self.send_calls: list[tuple[str, str, str]] = []

    def read_snapshot(self) -> tired.TableSnapshot:
        return tired.TableSnapshot([copy.deepcopy(row) for row in self.rows], tired.now_iso(), len(self.rows), {})

    def list_filter_views(self) -> dict:
        return manager_views_payload(len(self.rows))

    def update_rows(self, start_row: int, values: list[list[str]]) -> dict:
        self.write_calls.append((start_row, copy.deepcopy(values)))
        for offset, value in enumerate(values):
            row_number = start_row + offset
            while len(self.rows) < row_number:
                self.rows.append([""] * 19)
            self.rows[row_number - 1][11:19] = value
        return {"range": f"L{start_row}:S{start_row + len(values) - 1}", "rowCount": len(values), "success": True}

    def send_group_message(self, title: str, text: str, uuid: str) -> dict:
        self.send_calls.append((title, text, uuid))
        return {"success": True, "openTaskId": "task-1"}


class FakeSource:
    call_count = 0

    def __init__(self, base_url="", capset="", instance="", timeout=1):
        self.orders_by_year: dict[int, list[dict]] = {}
        self.reports: list[dict] = []
        self.fail_orders = False

    def fetch_year(self, kind, year, timeout=None):
        if self.fail_orders:
            raise tired.SourceError("upstream unavailable")
        rows = self.orders_by_year.get(year, [])
        return {"rows": copy.deepcopy(rows), "pages": 1, "count": len(rows)}

    def fetch_reports_for_keyword(self, keyword, years, timeout=None):
        rows = [copy.deepcopy(report) for report in self.reports if keyword in (report.get("project_name") or "")]
        return {"rows": rows, "pages": 1, "count": len(rows)}


def make_args(mode: str, ledger_dir: Path) -> argparse.Namespace:
    return argparse.Namespace(
        mode=mode,
        dws=Path("/tmp/dws"),
        octobus_url="http://example.invalid",
        capset="openclaw-systems",
        instance="local-cli-toolbox-host",
        ledger_dir=ledger_dir,
        lookback_years=3,
        timeout=1,
        json=True,
    )


class PipelineTests(unittest.TestCase):
    def test_dry_run_never_writes_or_notifies(self):
        current = dt.datetime.now(tired.TZ).year
        sheet = FakeSheet([table_row(project="光谷国际等保", partner="策腾", customer="光谷国际")])
        source = FakeSource()
        source.orders_by_year[current] = [order("o", year=current)]
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(tired, "DingTalkSheetClient", return_value=sheet), \
             patch.object(tired, "OctoBusWanzhongClient", return_value=source):
            exit_code, ledger = tired.execute(make_args("dry-run", Path(tmp)))
        self.assertEqual(exit_code, 0)
        self.assertEqual(sheet.write_calls, [])
        self.assertEqual(sheet.send_calls, [])
        self.assertEqual(ledger["write"]["status"], "skipped_dry_run")
        self.assertEqual(ledger["viewValidation"]["status"], "success")
        self.assertEqual(ledger["notification"]["status"], "skipped_dry_run")

    def test_apply_writes_and_verifies_l_to_s(self):
        current = dt.datetime.now(tired.TZ).year
        original = table_row(project="光谷国际等保", partner="策腾", customer="光谷国际")
        sheet = FakeSheet([original])
        source = FakeSource()
        source.orders_by_year[current] = [order("o", year=current)]
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(tired, "DingTalkSheetClient", return_value=sheet), \
             patch.object(tired, "OctoBusWanzhongClient", return_value=source):
            exit_code, ledger = tired.execute(make_args("apply", Path(tmp)))
        self.assertEqual(exit_code, 0)
        self.assertEqual(len(sheet.write_calls), 1)
        self.assertEqual(sheet.rows[1][:11], original[:11])
        self.assertEqual(ledger["verification"]["status"], "success")
        self.assertEqual(sheet.send_calls, [])

    def test_numeric_verification_mismatch_exits_6_and_skips_notification(self):
        current = dt.datetime.now(tired.TZ).year

        class MismatchSheet(FakeSheet):
            def update_rows(self, start_row: int, values: list[list[str]]) -> dict:
                result = super().update_rows(start_row, values)
                self.rows[start_row - 1][14] = "1.00"
                return result

        sheet = MismatchSheet([table_row(project="光谷国际等保", partner="策腾", customer="光谷国际")])
        source = FakeSource()
        source.orders_by_year[current] = [order("o", year=current)]
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(tired, "DingTalkSheetClient", return_value=sheet), \
             patch.object(tired, "OctoBusWanzhongClient", return_value=source):
            exit_code, ledger = tired.execute(make_args("notify", Path(tmp)))
        self.assertEqual(exit_code, tired.EXIT_VERIFY)
        self.assertEqual(sheet.send_calls, [])
        self.assertEqual(ledger["notification"]["status"], "skipped_fail_closed")
        self.assertIn("row 2 O: expected 0.00, actual 1.00", ledger["error"])

    def test_source_failure_is_fail_closed_without_write_or_send(self):
        sheet = FakeSheet([table_row(project="光谷国际等保", partner="策腾", customer="光谷国际")])
        source = FakeSource()
        source.fail_orders = True
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(tired, "DingTalkSheetClient", return_value=sheet), \
             patch.object(tired, "OctoBusWanzhongClient", return_value=source):
            exit_code, ledger = tired.execute(make_args("notify", Path(tmp)))
        self.assertEqual(exit_code, tired.EXIT_SOURCE)
        self.assertEqual(sheet.write_calls, [])
        self.assertEqual(sheet.send_calls, [])
        self.assertEqual(ledger["notification"]["status"], "skipped_fail_closed")

    def test_notify_sends_after_write_and_verify(self):
        current = dt.datetime.now(tired.TZ).year
        sheet = FakeSheet([table_row(project="光谷国际等保", partner="策腾", customer="光谷国际")])
        source = FakeSource()
        source.orders_by_year[current] = [order("o", year=current)]
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(tired, "DingTalkSheetClient", return_value=sheet), \
             patch.object(tired, "OctoBusWanzhongClient", return_value=source):
            exit_code, ledger = tired.execute(make_args("notify", Path(tmp)))
        self.assertEqual(exit_code, 0)
        self.assertEqual(len(sheet.write_calls), 1)
        self.assertEqual(len(sheet.send_calls), 1)
        self.assertEqual(ledger["notification"]["status"], "sent")
        self.assertEqual(sheet.send_calls[0][2], tired.notification_uuid(tired.week_key()))

    def test_missing_manager_view_fails_before_send(self):
        current = dt.datetime.now(tired.TZ).year

        class MissingViewSheet(FakeSheet):
            def list_filter_views(self):
                return {"filterViews": []}

        sheet = MissingViewSheet([table_row(project="光谷国际等保", partner="策腾", customer="光谷国际")])
        source = FakeSource()
        source.orders_by_year[current] = [order("o", year=current)]
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(tired, "DingTalkSheetClient", return_value=sheet), \
             patch.object(tired, "OctoBusWanzhongClient", return_value=source):
            exit_code, ledger = tired.execute(make_args("notify", Path(tmp)))
        self.assertEqual(exit_code, tired.EXIT_VERIFY)
        self.assertEqual(len(sheet.write_calls), 1)
        self.assertEqual(sheet.send_calls, [])
        self.assertEqual(ledger["viewValidation"]["status"], "failed")
        self.assertEqual(ledger["notification"]["status"], "skipped_fail_closed")

    def test_notification_failure_is_audited_as_unknown(self):
        current = dt.datetime.now(tired.TZ).year

        class FailedSendSheet(FakeSheet):
            def send_group_message(self, title, text, uuid):
                self.send_calls.append((title, text, uuid))
                raise tired.NotificationError("send acknowledgement unavailable")

        sheet = FailedSendSheet([table_row(project="光谷国际等保", partner="策腾", customer="光谷国际")])
        source = FakeSource()
        source.orders_by_year[current] = [order("o", year=current)]
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(tired, "DingTalkSheetClient", return_value=sheet), \
             patch.object(tired, "OctoBusWanzhongClient", return_value=source):
            exit_code, ledger = tired.execute(make_args("notify", Path(tmp)))
        self.assertEqual(exit_code, tired.EXIT_NOTIFY)
        self.assertEqual(len(sheet.send_calls), 1)
        self.assertEqual(ledger["notification"]["status"], "unknown")

    def test_repeated_notify_same_week_does_not_send_twice(self):
        current = dt.datetime.now(tired.TZ).year
        sheet = FakeSheet([table_row(project="光谷国际等保", partner="策腾", customer="光谷国际")])
        source = FakeSource()
        source.orders_by_year[current] = [order("o", year=current)]
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(tired, "DingTalkSheetClient", return_value=sheet), \
             patch.object(tired, "OctoBusWanzhongClient", return_value=source):
            first_code, _ = tired.execute(make_args("notify", Path(tmp)))
            second_code, second = tired.execute(make_args("notify", Path(tmp)))
        self.assertEqual(first_code, 0)
        self.assertEqual(second_code, 0)
        self.assertEqual(len(sheet.send_calls), 1)
        self.assertEqual(second["notification"]["status"], "skipped_duplicate_week")

    def test_restore_pre_snapshot_writes_only_l_to_s(self):
        row = table_row(system=["已完成", "1", "10.00", "0.00", "id", "说明", "动作", "依据"])
        with tempfile.TemporaryDirectory() as tmp:
            run_dir = Path(tmp) / "runs" / "r1"
            run_dir.mkdir(parents=True)
            payload = tired.snapshot_payload(snapshot([row]), [2])
            tired.atomic_write_json(run_dir / "pre.json", payload)
            changed = copy.deepcopy(row)
            changed[7] = "H"
            changed[11] = "已下单-待签"
            sheet = FakeSheet([changed])
            tired.restore_pre_snapshot(run_dir, sheet)
            self.assertEqual(sheet.rows[1][7], "H")
            self.assertEqual(sheet.rows[1][11], "已完成")


if __name__ == "__main__":
    unittest.main(verbosity=2)
