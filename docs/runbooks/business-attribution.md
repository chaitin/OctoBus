# 业绩归属待确认订单 Dry-run Runbook

本 runbook 对应 `octobus attribution` 第一期实现。它只做确定性校验、路由、消息草稿、回复状态机、催办草稿和束箭确认包生成；**不接收真实钉钉消息、不发送真实群消息、不私聊王珺梅、不写万众或钉钉业务数据**。

## 1. 当前边界与现有入口

改这个流程前，先读原始工作区中的
`scripts/openclaw-migration/系统文件关联图.md`。当前上游 checkout 不包含该迁移目录，因此本实现没有复制或绕过其中的桥接代码。

现有入口及本实现的接入位置：

| 能力 | 现有入口 | 第一期接法 |
|---|---|---|
| 王珺梅私聊固定消息 | `services/openclaw__integration/src/dingtalk.js` 的 Stream callback、`extractDingTalkText`、`privateAllowFrom` | 由窄入站适配器只转发精确匹配的固定消息；核心再次校验发送人、私聊和原文 |
| 紧随其后的明细图 | 当前桥接只提取 text/richText，图片消息因为没有文本会在 `if (!text) return` 处被丢弃 | **现有缺口**；需要桥接增加“固定触发消息后仅接受下一张图片”的短 TTL 状态和受控图片下载/OCR |
| 群消息读取 | 同一 `dingtalk.js` 的 Stream callback、可信群白名单、`msgId`/`conversationId`/引用消息字段 | 只把可信群文本 callback 交给 `IngestGroupReply`；多活跃批次必须带 `quotedMessageId` |
| DWS 发送 | 同一 `dingtalk.js` 的 `runDws(... "chat", "message", "send", "--group", ...)` | 第一期 `DisabledExternalAdapter`，只生成 `Sendable` 草稿，不调用 DWS |
| 伙伴固定负责人 | `/内部数据/伙伴名全称.csv`、`sync_name_masters.py`、`name-master-index.json` | 作为精确全称主数据输入；核心只做 exact match，不用模糊/裸序号猜测 |
| 最近跟进人 | 日报/听记沟通索引、CRM 跟进记录 | 仅在伙伴固定负责人不可用时作为兜底输入 |
| 万众订单建议销售 | `services/local__cli-toolbox` 只读白名单、`query_order_flow.py` / 万众只读 API | 作为带来源和证据的建议销售输入；第一期 CLI 从 fixture 导入，不自行调用生产接口 |

### 最小可行图片接入方案

1. 只对授权的王珺梅私聊开启一个内存 pending 状态，不扫描会话历史或其他截图。
2. 收到完全匹配的固定消息时，记录 `triggerMessageId`、会话、发送者、会话序号和时间，并 arm 一个短 TTL（建议 ≤ 60 秒）。
3. 只接受同一会话、同一发送者、`imageSequence == triggerSequence + 1` 的下一张图片；其他图片立即丢弃并使 pending 失效。
4. 通过现有钉钉 Stream 授权链路下载该图片到临时私有目录，调用受控 OCR；OCR 返回每个字段的置信度和未知字段。
5. OCR 缺号、重号、字段空白、未知字段或低于阈值时 fail closed，不生成批次。
6. 用现有只读万众订单查询补 `suggested_sales`、`suggestion_source`、`suggestion_evidence`，然后调用核心 `ImportBatch`。
7. 外部图片下载、OCR、订单补全和 DWS 发送都应作为窄适配器注入；默认适配器必须保持 disabled。

## 2. 数据与安全约定

- 内部唯一键：`batch_id|region|原图序号`，不是裸序号。
- 展示和最终文本始终按王珺梅原图序号排序。
- 伙伴匹配只接受全称精确匹配；`其他/未知/待定/无/未分配` 不算负责人。
- 固定负责人优先；固定负责人不可用时才取最近跟进人；仍不唯一则进入待认领。
- 待认领行 @ 程健和吴大俊，只接受认领人回复“序号+由我确认”。
- “同意”只确认回复人本人负责的行。`小智同学` 精确映射为 `安金彪`。
- 例外回复只覆盖明确序号，未列出的本人负责行仍按已发建议确认；比例必须是 100%，并同时写入签单和确收分配。
- 每批次最多准备一次催办。催办后仍缺时生成束箭确认包，包内保留经理回复原文、回复人、时间、逐项结果、冲突和缺失。
- 束箭用个人账号回复王珺梅由人工完成。系统只记录束箭确认并生成最终文本，不代发。
- 状态文件包含内部名称和回复文本，默认写入 `.state/business-attribution.json`，目录权限 0700、文件权限 0600。
- 不接收、不记录 token、webhook secret、cookie；fixture 中只使用假的 DingTalk ID。

## 3. Fixture

今天 6 单调试 fixture：

`internal/businessattribution/testdata/today-six.json`

预期负责人和展示顺序：

```text
1 渗透检查（江苏嘉玖信息科技有限公司）→ 孙奇          @程健
2 无锋AI测试（浙江众成科技有限公司）→ 程弯            @郑珺
3 AI无锋测试（浙江海瑞网络科技有限公司）→ 程弯        @郑珺
4 正源同信自用洞鉴项目（杭州正源同信科技有限公司）→ 田苗苗  @郑珺
5 无锋AI测试（杭州智顺科技有限公司）→ 王玉哲          @郑珺
6 智顺百智办公测试（杭州智顺科技有限公司）→ 王玉哲    @郑珺
```

fixture 里的建议销售来源明确标为 `wanzhong_order_readonly_fixture`，只用于调试；生产规则和主数据不得写死在这 6 条示例中。

## 4. Dry-run 命令

```bash
export STATE=.state/business-attribution.json
export NOW=2026-12-09T09:00:00+08:00

go run ./cmd/octobus attribution --state "$STATE" --now "$NOW" \
  import --input internal/businessattribution/testdata/today-six.json

go run ./cmd/octobus attribution --state "$STATE" --now "$NOW" \
  generate --batch wang-jiumei-2026-12-09

go run ./cmd/octobus attribution --state "$STATE" --now "$NOW" \
  reply \
  --message-id sample-reply-cheng \
  --conversation fixture-group-attribution \
  --sender-id fixture-user-cheng-jian \
  --sender 程健 \
  --text 同意 \
  --quote wang-jiumei-2026-12-09-group-v1

go run ./cmd/octobus attribution --state "$STATE" --now "$NOW" \
  remind --batch wang-jiumei-2026-12-09

go run ./cmd/octobus attribution --state "$STATE" --now "$NOW" \
  package --batch wang-jiumei-2026-12-09
```

`reply` 在只有一个活跃批次时可以不传 `--quote`；存在多个活跃批次时裸“同意”会返回 `ambiguous_batch`，必须引用对应的单找找批次消息。

完整流程全部确认后：

```bash
go run ./cmd/octobus attribution --state "$STATE" \
  package --batch wang-jiumei-2026-12-09

go run ./cmd/octobus attribution --state "$STATE" \
  confirm-shujian \
  --batch wang-jiumei-2026-12-09 \
  --actor 束箭 \
  --message-id sample-shu-confirm \
  --text 确认
```

系统只输出 `final_text`，不会发送。

## 5. 审计与状态

`show --batch ID` 输出结构化批次状态，包含：

- 原私聊消息、图片引用和会话序号
- OCR engine、逐行原文、置信度、未知字段
- 伙伴主数据精确匹配证据
- 建议销售来源和证据
- 群消息所有版本及是否具备可发送 @ ID
- 经理回复原文、回复人、时间、命中序号和冲突
- 唯一一次催办草稿
- 束箭确认包、缺失、冲突、最终文本和完整 audit 事件

```bash
go run ./cmd/octobus attribution --state "$STATE" \
  show --batch wang-jiumei-2026-12-09
```

## 6. 验证

```bash
go test ./internal/businessattribution -cover
go test ./cmd/octobus
go vet ./internal/businessattribution ./cmd/octobus
gofmt -l internal/businessattribution cmd/octobus/main.go
```

第一期没有启用任何外部写路径，因此不运行真实 dingtalk/DWS/万众联调。待图片引用和 OCR 适配器接入后，再按现有 OctoBus 服务 import / capset 流程做受控集成测试。
