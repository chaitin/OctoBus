# 业绩归属待确认订单 Dry-run Runbook

本 runbook 对应 `octobus attribution` 当前实现。它支持导入授权的王珺梅私聊原始 DingTalk callback、严格校验固定消息后的下一张图片、官方图片下载、Apple Vision/命令式 OCR、表格字段校验，以及后续的负责人路由、消息草稿、回复状态机、催办和束箭确认包。**仍然不发送真实群消息、不私聊王珺梅、不写万众或钉钉业务数据**。

## 1. 当前边界与现有入口

改这个流程前，先读原始工作区中的
`scripts/openclaw-migration/系统文件关联图.md`。当前上游 checkout 不包含该迁移目录，因此本实现没有复制或绕过其中的桥接代码。

现有入口及本实现的接入位置：

| 能力 | 现有入口 | 第一期接法 |
|---|---|---|
| 王珺梅私聊固定消息 | `services/openclaw__integration/src/dingtalk.js` 的 Stream callback、`extractDingTalkText`、`privateAllowFrom` | 由窄入站适配器只转发精确匹配的固定消息；核心再次校验发送人、私聊和原文 |
| 紧随其后的明细图 | 现有桥接 callback 中的 `msgtype=picture` 与 `pictureDownloadCode/downloadCode` | `octobus attribution ingest --dingtalk-raw` 接入；短 TTL、下一事件相邻性和 sender/conversation 白名单在核心内校验 |
| 图片下载 | DingTalk 官方 `oauth2/accessToken` + `robot/messageFiles/download` | `DingTalkImageDownloader` 下载到 0700 私有目录并记录 SHA256，不在状态中保存 token 或 download code |
| OCR | Apple Vision 或外部 OCR 命令 | 内置 `scripts/business-attribution/apple_vision_ocr.swift`；也可通过 profile 的 `ocr_command` 注入其他引擎；表格头/序号/字段/置信度不完整时 fail closed |
| 群消息读取 | 同一 `dingtalk.js` 的 Stream callback、可信群白名单、`msgId`/`conversationId`/引用消息字段 | 只把可信群文本 callback 交给 `IngestGroupReply`；多活跃批次必须带 `quotedMessageId` |
| DWS 发送 | 同一 `dingtalk.js` 的 `runDws(... "chat", "message", "send", "--group", ...)` | 第一期 `DisabledExternalAdapter`，只生成 `Sendable` 草稿，不调用 DWS |
| 伙伴固定负责人 | `/内部数据/伙伴名全称.csv`、`sync_name_masters.py`、`name-master-index.json` | 作为精确全称主数据输入；核心只做 exact match，不用模糊/裸序号猜测 |
| 最近跟进人 | 日报/听记沟通索引、CRM 跟进记录 | 仅在伙伴固定负责人不可用时作为兜底输入 |
| 万众订单建议销售 | `services/local__cli-toolbox` 只读白名单、`query_order_flow.py` / 万众只读 API | 作为带来源和证据的建议销售输入；第一期 CLI 从 fixture 导入，不自行调用生产接口 |

### 私聊图片与 OCR 接入流程

1. 现有授权桥接把原始 callback JSON 交给 `octobus attribution ingest --dingtalk-raw FILE`；核心只接受 `conversationType=1`、授权 sender ID、王珺梅姓名和授权私聊会话。
2. 精确匹配固定消息后，ingress state 记录 trigger message、会话、sender、事件序号和短 TTL，不读取会话历史。
3. 下一个同一会话/同一 sender 的事件必须正好是图片且序号连续；任何文字、其他截图、错误 sender 或超时事件都会使 pending 失效。
4. `DingTalkImageDownloader` 使用官方 access token API 和 robot message file API 下载图片，限制大小、验证图片 magic、保存到私有目录并计算 SHA256。
5. OCR 命令返回带文本框坐标、文本和置信度的 JSON。内置 Apple Vision 脚本在本机可用；其他 OCR 引擎按同一 JSON 协议接入。
6. `ExtractTable` 要求明确出现 `序号/区域/项目/伙伴` 表头，逐行校验序号、完整字段、置信度和未知表头；缺号、重号、标题/工具栏识别异常都 fail closed。
7. 生产建议销售由 `SalesSuggestionResolver` 接入现有万众只读查询；测试 profile 中的静态规则只用于 dry-run，不会自动写入业务数据。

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

## 4. 私聊图片与 OCR 调试命令

准备一个私聊 OCR profile：

`internal/businessattribution/testdata/ingress-profile.json`

并准备授权的原始 DingTalk callback。调试时可用本地图片替代真实下载：

```bash
export APP_STATE=.state/business-attribution.json
export INGRESS_STATE=.state/business-attribution-ingress.json
export NOW=2026-12-09T01:00:00Z

go run ./cmd/octobus attribution --state "$APP_STATE" --now "$NOW" \
  ingest \
  --profile internal/businessattribution/testdata/ingress-profile.json \
  --ingress-state "$INGRESS_STATE" \
  --event internal/businessattribution/testdata/private-trigger-event.json

go run ./cmd/octobus attribution --state "$APP_STATE" --now "$NOW" \
  ingest \
  --profile internal/businessattribution/testdata/ingress-profile.json \
  --ingress-state "$INGRESS_STATE" \
  --event internal/businessattribution/testdata/private-image-event.json \
  --image internal/businessattribution/testdata/ocr-table.png
```

真实 DingTalk 图片下载模式：

```bash
export DINGTALK_CLIENT_ID=...
export DINGTALK_CLIENT_SECRET=...
export DINGTALK_ROBOT_CODE=...
export NOW=2026-12-09T01:00:00Z

go run ./cmd/octobus attribution --state "$APP_STATE" --now "$NOW" \
  ingest \
  --profile internal/businessattribution/testdata/ingress-profile.json \
  --ingress-state "$INGRESS_STATE" \
  --dingtalk-raw internal/businessattribution/testdata/dingtalk-private-trigger-raw.json

go run ./cmd/octobus attribution --state "$APP_STATE" --now "$NOW" \
  ingest \
  --profile internal/businessattribution/testdata/ingress-profile.json \
  --ingress-state "$INGRESS_STATE" \
  --dingtalk-raw internal/businessattribution/testdata/dingtalk-private-image-raw.json
```

不要把 client secret、access token 或 download code 写入 profile、state、日志或审计。真实图片下载只接受 HTTPS；`--image` 仅用于本地调试和测试。

## 5. 业务闭环 Dry-run 命令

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

## 6. 审计与状态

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

## 7. 验证

```bash
go test ./internal/businessattribution -cover
go test ./cmd/octobus
go vet ./internal/businessattribution ./cmd/octobus
gofmt -l internal/businessattribution cmd/octobus/main.go
```

当前不会自动建立 DingTalk Stream 长连接；真实 bridge 把授权 callback 交给 `ingest` 命令即可。外部 DWS 发送、群消息发送、私聊发送和万众写入仍保持禁用，需在明确批准后单独接入。
