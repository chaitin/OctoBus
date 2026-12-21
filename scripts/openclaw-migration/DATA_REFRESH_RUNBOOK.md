# 单找找数据周期刷新自动化 · 评估与运行手册

> 范围：Orca item 26（伙伴健康度 / 等级进度、百智办公知识库、静态规则三类数据）。
> 状态：束箭已批准仅先上线百智办公知识库；本手册记录最小权限生产接线、测试与回滚。健康度/等级进度保持未启用，等待外部数据补齐。
> 关联图：`/Users/shujianda/Documents/Obsidian Vault/东区伙伴工作/系统文件关联图.md`。

## 1. 结论摘要

| 数据 | 是否有真实周期源 | 本次结论 |
|---|---|---|
| 伙伴健康度（`partner-health-data.csv`） | **有**：Partner Dashboard STEP5 周度批次 + DASHBOARD_INDEX 拼接 manifest + DWS 发送成功记录 | 已实现 fail-closed 刷新链；真实校验发现 62 行「未识别伙伴」缺口（2023 年占 22.90% 金额），默认变更护栏拦截，**未覆盖生产 CSV** |
| 等级进度（`partner-level-progress.csv`） | **字段不足**：周度批次没有「签约日期」 | 停止自动覆盖；`dt` 是报备创建日期且缺失 658 行，不能当签约日期；已列出补齐路径 |
| 百智办公知识库 | **有**：资料广场 SPA（`/plaza` + `/assets/index-*.js` 指向的附件） | 已实现低流量检查 + staging + 原子发布 + 回滚 + 镜像校验；线上 bundle 已从 `index-Ck_j21CH.js` 变为 `index-BXtxk6d7.js`，dry-run 验证 62→65 附件、888→910 片段；保留现有紧凑镜像脚本；**仅知识库进入周期刷新** |
| 场景匹配规则（场景地图 / INFO-KG） | **已有月度周期同步** | `scenario-map-monthly-sync`（tzz，每月 1 日 05:30，`partner-scenario-publisher`）已存在，不重复建设 |
| 评分规则 / KPI 门槛 / 路由提示词 | **无权威周期源** | 属于代码/业务规则版本管理对象；不自动覆盖，改动走评审 + 版本记录 |

**权限与写入边界**：知识库自动刷新只绑定 `openclaw-scheduled-writes` 的 `RunPlazaKnowledgeSync`，仅 `tzz` 可调用；不增加健康度/等级进度 trigger，不写 `partner-health-data.csv`/`partner-level-progress.csv`，不扩大 `main`/`openclaw-systems` 权限。

## 2. 评估表（三类数据逐项）

| 类别 | 是否存在真实周期源 | 源路径 / 接口 | 更新节奏（证据） | 所需字段是否齐全 | 风险 | 结论 |
|---|---|---|---|---|---|---|
| 伙伴健康度 | 是（已发布批次） | `~/Desktop/Partner Dashboard/STEP5_PARTNER_PERSPECTIVE/data/processed/partner_dashboard_data.json`；`.../output/合作伙伴签单业绩看板_YYYYMMDD.manifest.json`；`DASHBOARD_INDEX/output/华东区域销售组伙伴业务看板_YYYYMMDD.manifest.json`；`DASHBOARD_INDEX/output/伙伴运营看板-MMDD.dws.json`；canonical：`~/Documents/伙伴签单考核数据/canonical/` | 已有 8 个 STEP5 批次（20261103/1106/1110/1117/1124/1201/1208/1218）；拼接页 + DWS `SUCCESS` 从 20261110 起共 6 个已发布批次，约每周一批；实际发送时间不固定（6 条 `SUCCESS` 记录 `sentAt` 从 11-18 08:03 到 12-18 17:39，含同日两批与周五批），因此刷新按“最新完整已发布批次”幂等检查，不假定固定发送时刻 | 基本齐全：`p/g/m/y/amt/pid/c` 可推导 partner/team/pm/v23–v26/orders/custs；**62 行 `未识别伙伴`**（13.35M 元，其中 2023 年 60 行 / 13.23M 元，占 2023 金额 22.90%） | 未识别伙伴会拉低 2023 已知伙伴金额；新旧源口径差异（partner 拆分、orders 去重）会改变 S–G 档位 | 已实现刷新链 + 变更护栏；真实运行默认 `blocked`，需业务决定是否接受缺口或先补伙伴匹配 |
| 等级进度 | 否（字段不足） | 同上（STEP5 周度批次） | 同上 | **缺 `签约日期`**；`dt` 是「报备创建日期」，2959 行中 658 行缺失（2026 年 285/991 行，26.36M 元 / 25.25%）；`lv` 为 `认证/镇星/揽月/逐日/注册`，与消费端 `X级` 文案不同 | 用 `dt` 会把约 1/4 金额放错季度且口径错误 | 不自动覆盖 `partner-level-progress.csv`；给出 3 条补齐路径（见 §3.3） |
| 百智办公知识库 | 是 | SPA：`http://ai-server.pengzhi-xu.devbox.in.chaitin.net/plaza`（脚本默认 base URL 与 `03-检索/source/source-meta.json` 一致）；附件 `/attachments/plaza/**`、`/attachments/packages/**`；索引构建脚本 `03-检索/sync_plaza.py` | 上次本地同步 2026-11-30（cached bundle `index-Ck_j21CH.js`）；线上当前 bundle 已是 `index-BXtxk6d7.js`（2026-12-21 校验） | 是（65 附件；31 可检索 md/pdf；6 个 PDF 上游返回非 PDF，按不可用记录） | 全量拉取约 44s / 72MB；`sync_plaza.py` 无锁、直接写生产、镜像用 `shutil.copy2` 非原子；bundle 正则解析对 SPA 改版敏感 | 已实现“先查 bundle 再决定是否全量”的低流量检查 + staging 原子发布；束箭已批准，仅知识库按日自动刷新，保留紧凑镜像脚本 |
| 场景匹配规则 | 是（已有月度同步） | `~/Desktop/OH-WorkSpace/octobus/scripts/openclaw-migration/scenario_map_workflow.py` → `sync_scenario_map.py` + `sync_info_kg.py`；宿主服务 `~/Desktop/OH-WorkSpace/octobus/services/partner__scenario-publisher`；tzz trigger `scenario-map-monthly-sync`（cron `30 5 1 * *`，Asia/Shanghai） | 每月 1 日 05:30；镜像双落盘校验 `mirrorsOk`；最近同步 2026-12-01 18:11（skill 与 Obsidian `index.json` 哈希一致） | 是 | 与本次刷新链并存时只需保证不同时写同一文件；不改其权限 | 不重复建设；保持现有 tzz 月度同步 |
| 评分规则 | 否 | `skills/mobile-partner-intel/references/partner-scoring.md`（v3，2026-11-08）；`fit-rules.json`（`fit-v2-2026Q4`，effective 2026-11-08）；`partner_fit.py`（带 `version/effectiveDate`） | 业务复核驱动（文档写明每季度复核一次）；无系统周期源 | 是（人工维护） | 自动覆盖会绕过业务评审、破坏历史 `fitVersion` | 代码/规则版本管理对象；不自动覆盖 |
| KPI 门槛 | 否 | 合作等级门槛：`partner_bundle.py::LEVEL_THRESHOLDS`（10 万/50 万/200 万）；销售组目标：`~/Documents/Obsidian Vault/东区伙伴工作/业绩考核/销售组业绩考核/26年销售组考核目标.md`（2026-11-08 维护）；`STEP6_SALES_GROUP_KPI` 仅消费目标 | 人工维护；STEP6 每次刷新读取目标，没有自动改写目标的链路 | 是（人工维护） | 目标/门槛被自动改写会导致完成率与升级进度失真 | 代码/规则版本管理对象；不自动覆盖 |
| 路由提示词 | 否 | `services/openclaw__integration/src/dingtalk-turn-prompt.md`、`agent-compose.yml`、`request-router.js`、各 `SKILL.md` | Git / 人工评审 | 是 | 非权威文档自动覆盖会破坏首屏契约与权限边界 | 代码/配置版本管理对象；不自动覆盖 |

## 3. 伙伴健康度 / 等级进度

### 3.1 源与可复现证据

已发布批次判定（脚本内强制）：

1. STEP5 manifest：`data_sha256` = 当前/快照 JSON 实际 SHA-256，`output_sha256` = 输出 HTML 实际 SHA-256，`row_count` 与 rows 一致；
2. `DASHBOARD_INDEX/output/华东区域销售组伙伴业务看板_YYYYMMDD.manifest.json`：`dataDate` 一致、`d1_canonical.sha256` 一致、`board1.sourceSha256` 一致、`outputSha256` 与实际拼接 HTML 一致；
3. `伙伴运营看板-MMDD.dws.json`：`status=SUCCESS`、`dryRun=false`、`sha256` 一致；`delivery.json` 若存在则 `sendDecision=SEND_READY` 且哈希一致；
4. `canonical/partner_dashboard_data.json` 或 `canonical/snapshots/` 中同哈希快照（处理“新批次已进货但尚未发送”的中间态）。

2026-12-18 实测：`data_sha256=fc095092…`、`output_sha256=0854e5de…`、拼接 `4cb6f39e…`、DWS `2026-12-18T17:39:21+08:00 SUCCESS`，canonical 与 processed JSON 哈希一致。

### 3.2 旧 CSV vs 最新批次（真实数据对比）

| 指标 | 旧 `partner-health-data.csv`（源看板 v5.2 落盘 2026-10-09，嵌入数据最新月份 2026-09） | STEP5 2026-12-18 批次（按旧格式，单位万元） | 变化 |
|---|---:|---:|---:|
| 伙伴数（不含未识别桶） | 617 | 636 | +19（+68 新 / -49 旧；旧值含 24 个逗号合并名，新源已拆分） |
| v23 合计 | 5781.82 | 4515.16 | **-21.91%**（触发护栏） |
| v24 合计 | 7031.11 | 6789.51 | -3.44% |
| v25 合计 | 7969.37 | 8406.98 | +5.49% |
| v26 合计 | 6203.91 | 10437.27 | +68.24% |
| orders / custs 合计 | 2442 / 1504 | 2821 / 1684 | orders 改为按 `pid` 去重（71 个重复 pid、73 条拆分/双记行）；旧口径为原始行数 |
| 档位分布 S/A/B/C/D/E/F/G | 25/65/43/67/99/59/40/219 | 25/97/67/62/115/47/34/189 | 2026 年进度 + 2023 缺口共同影响 |

未识别伙伴缺口：62 行 / 1335.37 万元；分年：2023 年 60 行 / 1323.45 万元（22.90%）、2024 年 1 行 / 5.57 万元、2025 年 1 行 / 6.36 万元。若不排除该桶，2023 合计为 5838.60 万元（+0.98%），但会产生一个假「伙伴」行，污染 `--list` / `--dist` / 子串匹配。

### 3.3 等级进度为什么停止自动覆盖

- `partner-level-progress.csv` 需要：`partner, level, quarter, amount`，其中 `quarter` 必须来自**签约日期**（或同一业务口径的确收日期）。
- 周度 STEP5 批次只有 `dt`：STEP5 `DATA_DICTIONARY.md` 明确定义 `H` 列为「创建日期 / 报备创建日期」，并写明「报备创建日期不等于签单日期，因此看板不制作月度签单趋势」；实测 `dt` 缺失 658/2959 行（2026：285/991 行，26.36M 元）。
- `lv` 为 `认证/镇星/揽月/逐日/注册`，消费端 `partner_bundle._level_short` 期待 `认证级/镇星级/揽月级/逐日级` 子串，补齐时需同时做映射。
- **可选补齐路径**：
  1. （首选）请伙伴运营在周度《非直签产出明细表》增加 `签约日期`（或确认可用的 `确收日期`）列并回补历史；本刷新链即可扩展生成等级进度 CSV。
  2. 恢复 `内部数据/订单信息-CRM.csv` 与 `订单信息-商城.csv` 的周期导出（当前最后写入 2026-05-09，已过期 7 个月），沿用旧聚合逻辑。
  3. 商城订单可经只读万众 API（`query_order_flow.py`，有 `createdAt`）补齐；CRM 订单仍需 CRM 导出或接口。
- 在任何补齐发生前，`refresh_partner_health.py` 在 meta 中记录 `levelProgress.status=blocked_missing_field`，并保证 `partner-level-progress.csv` 字节不变（单测覆盖）。

## 4. 百智办公知识库

### 4.1 `sync_plaza.py` 行为与写入范围（已核实）

- 入口：`/Users/shujianda/Desktop/OH-WorkSpace/单找找可发送材料/百智办公资料广场/03-检索/sync_plaza.py`；base URL 默认 `http://ai-server.pengzhi-xu.devbox.in.chaitin.net`（`PLAZA_BASE_URL` 可覆盖）。
- 流程：取 `/plaza` HTML → 找 `<script src="...index-*.js">` → 下载 bundle → 正则提取 `/attachments/(plaza|packages)/...` 与记录元数据 → 下载 md/pdf（校验 PDF 头/Markdown 非 HTML）→ PDFKit 抽取文本 → 生成 chunks → 写索引/mirror/入口索引/变更记录。
- 写入范围（全部为本地文件，不写凭据）：
  - `百智办公资料广场/01-原始材料/{catalog.jsonl,manifest.jsonl,plaza/**,packages/**}`（新增/变更原件；变更时在原件旁生成 `.bak-时间戳`）
  - `百智办公资料广场/03-检索/{index.json,sections.jsonl,latest-sync.json,sync-errors.json,text/**,source/{plaza.html,plaza-bundle.js,source-meta.json}}`
  - `百智办公资料广场/{00-索引.md,04-变更记录.md}`
  - 镜像：`octobus/agent-compose/examples/agent-compose/openclaw-migration/skills/partner-material-knowledge/{references/{index.json,sections.jsonl,sync-meta.json,knowledge/*.md,pricing.json,calculator-matrix.json,solutions.jsonl,canonical-claims.jsonl},scripts/{search_knowledge.py,quote_pricing.py,compute_sizing.py}}`
- 可重复性：`--offline` 可用缓存 bundle 重建；在线全量约 44s（本次实测）；每次全量会更新 `generatedAt` / `downloadedAt` / `mirroredAt`，所以重复运行并非字节幂等。本次包装器在 bundle 哈希未变且本地一致时直接 no-op，保证周期运行幂等；全量同步完成后恢复生产已安装的紧凑镜像脚本，缺失时才使用源脚本。
- 失败边界：原脚本无锁；先写原件再写索引，硬错误可能留下部分新原件；镜像用 `shutil.copy2`（非原子）。本次由 staging + 原子发布 + 回滚补齐。

### 4.2 哈希不一致根因（已定位，不是数据损坏）

- 现象：`skills/partner-material-knowledge/references/sync-meta.json` 的 `mirroredAt=2026-11-30T16:42:25+08:00`、`indexSha256=27e6f364…`；实际 `03-检索/index.json`（及镜像）为 `b5a69cf7…`；`sections.jsonl`（`3582d62f…`）与其余哈希全部一致。
- 证据：`octobus/.tmp/openclaw-migration/backups/mobile-answer-format-20261219/outside/index.json` 哈希正是 `27e6f364…`；与当前 `index.json` 逐字段 diff 仅 `answerContract`（首屏 `结论/依据/继续看`、modes、rule 文案）变化。
- 结论：2026-12-19 23:51 更新 `03-检索/index.json` 与 `search_knowledge.py` 并手工覆盖镜像 `index.json`，但未重跑 `sync_plaza.py`，导致 `sync-meta.json` 与 `latest-sync.json.runtimeMirror.indexSha256` 停留在旧值。
- 修复方式：包装器 `sync --offline`（bundle 未变）走 `repair_available`，只原子重写 `sync-meta.json` 与 `latest-sync.json`（本次实测 2 个文件），不重下附件。包装器还校验 mirror 的 `pricing.json` / `calculator-matrix.json` / `solutions.jsonl` / `canonical-claims.jsonl` 是否与源文件一致，并仅在源 `02-知识/` 存在时清理多余的 mirror 知识页。
- 另：镜像 `scripts/{search_knowledge,quote_pricing,compute_sizing}.py` 当前比 `03-检索/` 同名源文件更紧凑（仅格式/空行差异，语义一致，`test_partner_material_knowledge.py` 对源与镜像均通过）。`verify` 将其列为 `scriptDrift` 警告；包装器在全量同步 staging 完成后恢复生产已有紧凑脚本，字节不变，缺失时才回退源脚本。

### 4.3 上线前 staging 真实校验（2026-12-21）

- `verify --json`：本地仅 2 个问题（`sync_meta_indexSha256`、`latest_indexSha256`）；mirror index/sections 一致；`scriptDrift` 3 个；线上 bundle `b731cedee627…`（`index-BXtxk6d7.js`）≠ 缓存 `b6fcd8ce61f0…`（`index-Ck_j21CH.js`）。
- `sync --dry-run --json`（staging，生产哈希前后一致）：
  - 附件 62 → 65（新增 1 份 PDF `guoyue-baizhi-security-training-2026/baizhi-security-workspace-agent-training.pdf`，1.6MB；另新增 1 个 `.pptx`、1 个 `.html` 进 `otherAttachments`）；
  - 可检索文件 30 → 31；片段 888 → 910；PDF 页数 517 → 537；不可用 6 个（上游返回非 PDF，保持记录不阻断）；
  - 计划变更 18 个文件（16 更新 + 2 新增）；staging 镜像 3 条 smoke 查询（客户端/报价/教育方案）全部通过；
  - 未发现 staging 路径泄漏到生成物。
- 热池：`sandbox-pool.config.json.skillPaths` 共 8 个路径，包含 `partner-material-knowledge` 与 `mobile-partner-intel`；按 `sandbox_pool_manager.tree_digest()` 计算的当前摘要 `5cff9b7e281b…` 与 `.tmp/openclaw-migration/sandbox-pool.json` 的 `agents.main.skillDigest` 完全一致，`skillsChanged=false`，确认当前镜像可被热池加载。生产同步后摘要随镜像变化，执行 `sandbox_pool_manager.py --once --json` 并确认 `sandbox-pool.json.agents.main.skillDigest` 与新 `tree_digest(skillPaths)` 一致。

## 5. 静态规则核实结论

- **场景地图 / INFO-KG**：已有 tzz 月度同步 `scenario-map-monthly-sync`（cron `30 5 1 * *`，Asia/Shanghai）→ 固定宿主服务 `~/Desktop/OH-WorkSpace/octobus/services/partner__scenario-publisher` → `~/Desktop/OH-WorkSpace/octobus/scripts/openclaw-migration/scenario_map_workflow.py`（`sync_scenario_map.py` + `sync_info_kg.py`）→ skill 与 Obsidian 双落盘，`mirrorsOk` 校验哈希一致。**不要重复建设**。
- **评分规则**：`partner-scoring.md` v3（2026-11-08）+ `fit-rules.json`（`fit-v2-2026Q4`）+ `partner_fit.py`；修改需业务复核并保留 `fitVersion`。无周期源，不自动覆盖。
- **KPI 门槛**：合作等级 10/50/200 万在 `partner_bundle.py::LEVEL_THRESHOLDS` 中；销售组目标在 Obsidian `26年销售组考核目标.md`（2026-11-08 人工维护，STEP6 只读消费）。无周期源，不自动覆盖。
- **路由提示词**：`dingtalk-turn-prompt.md`、`agent-compose.yml`、`request-router.js`、各 `SKILL.md` 均为 Git 代码/配置版本管理对象，不自动覆盖。

## 6. 本次实现清单

| 文件 | 作用 |
|---|---|
| `scripts/openclaw-migration/refresh_partner_health.py` | 从最新**已发布**周度批次生成 `partner-health-data.csv` + `partner-health-data.meta.json`；校验 manifest/组合 manifest/DWS/canonical 哈希；变更护栏；文件锁；原子写；备份/回滚；`partner-level-progress.csv` 永不动 |
| `scripts/openclaw-migration/test_refresh_partner_health.py` | 19 项单测：源缺失、哈希不符、schema/row_count、畸形 manifest JSON、无新批次幂等、并发、写失败回滚与备份先落盘、大变更护栏、未发布新批次回退快照、带等级进度只读、run-id 路径穿越拒绝等 |
| `scripts/openclaw-migration/refresh_plaza_knowledge.py` | 资料广场低流量预检（只拉 HTML+bundle）、本地/镜像一致性校验、`sync-meta` 修复、staging 全量同步、路径归一、保留已有紧凑镜像脚本、smoke 校验、原子发布、失败回滚、`rollback` |
| `scripts/openclaw-migration/test_refresh_plaza_knowledge.py` | 18 项单测（本地假 SPA + HTTP server）：一致、stale meta 检测/修复、mirror 定价/知识页漂移修复、bundle 哈希异常强制全量、畸形本地索引 fail-closed、新 bundle dry-run/发布/幂等、紧凑镜像脚本保留、staging 失败、坏快照、发布失败回滚、并发、源不可达、run-id 路径穿越拒绝等 |
| `services/partner__data-refresh/` + `services/bin/partner-data-refresh.js` | 新的受控宿主服务包（仅 2 个窄 RPC：`RunPartnerHealthRefresh` / `RunPlazaKnowledgeSync`；请求只有 `dryRun`；固定脚本、固定路径），并在 `services/package.json` 与 `services/bin/octobus-tentacles.js` 注册；未改 capset/调度配置 |

### 退出码

- `refresh_partner_health.py`：0 成功/noop；2 用法；3 源缺失/哈希或 schema 失败；4 锁/状态；5 变更护栏拦截；6 写入失败（旧文件保留）；7 回滚失败。
- `refresh_plaza_knowledge.py`：0 成功/noop/repaired；2 用法；3 上游不可达；4 本地不一致（verify）或 `--require-current` 发现上游已变；5 staging/发布/校验失败（生产已回滚）；6 锁超时；7 回滚失败。

### 服务权限边界（部署时）

- 新服务只可绑定 capset `openclaw-scheduled-writes` 且只授予 `tzz`；**不得**加入 `openclaw-systems`，main/单找找不得获得。
- 请求仅允许 `{"dryRun": true|false}`；无任何路径、脚本、命令、参数透传。配置只允许 `pythonPath` 与 `timeoutMs`。
- item 26 的生产最小接线：
  - 只部署 `plaza-knowledge-daily-check`：cron `40 4 * * *`（Asia/Shanghai），仅 `tzz`；调用 `partner.data_refresh.v1.PartnerDataRefresh/RunPlazaKnowledgeSync`（`{"dryRun":false}`）；无上游变化时包装器自动 no-op；
  - `openclaw-scheduled-writes` 对 `partner-data-refresh-host` 使用 `add-instance --no-all-methods`，再只 `select-method` 知识库方法；`RunPartnerHealthRefresh` 保持未绑定、不可触发；
  - 不新增健康度/等级进度 trigger。

## 7. 测试与验证记录

已在本分支/本机执行：

```bash
python3 scripts/openclaw-migration/test_refresh_partner_health.py     # 19 tests OK
python3 scripts/openclaw-migration/test_refresh_plaza_knowledge.py    # 18 tests OK
cd services && node scripts/run-tests.mjs --service-dir partner__data-refresh --coverage --coverage-threshold=80
# 7 tests OK；98.50% lines / 86.27% branches / 81.82% functions
cd services && PATH="$HOME/Desktop/OH-WorkSpace/octobus/.tools/bin:$PATH" npm run validate
# service package naming checks passed
cd services/partner__data-refresh && PATH="$HOME/Desktop/OH-WorkSpace/octobus/.tools/bin:$PATH" npm run validate
# service package is valid, 2 unary methods
```

真实数据（只读/临时目录，未写生产）：

```bash
python3 scripts/openclaw-migration/refresh_partner_health.py check --json
# -> dataDate=2026-12-18, 636 partners; exit 5（2023 已知伙伴金额 -21.91%，因 62 行/1335.37 万元未识别伙伴）
python3 scripts/openclaw-migration/refresh_partner_health.py refresh --dry-run --allow-large-change --json
# -> wouldChange=true, 生产 CSV/等级进度 CSV 哈希前后不变
python3 scripts/openclaw-migration/refresh_plaza_knowledge.py verify --json
# -> exit 4，仅 sync_meta/latest_indexSha256 不一致；线上 bundle 已变化
STATE=$(mktemp -d) ; python3 scripts/openclaw-migration/refresh_plaza_knowledge.py sync --dry-run --json --state-root "$STATE"
# -> update_available，wouldChange=true，62→65 附件 / 888→910 片段；生产文件前后哈希不变
STATE=$(mktemp -d) ; python3 scripts/openclaw-migration/refresh_plaza_knowledge.py sync --offline --dry-run --json --state-root "$STATE"
# -> repair_available，仅 sync-meta.json + latest-sync.json 2 个文件
python3 scripts/openclaw-migration/test_partner_material_knowledge.py  # passed（生产现状）
python3 scripts/openclaw-migration/test_scenario_map_workflow.py      # passed（静态规则现状）
```

热池摘要：`tree_digest(skillPaths)` == `sandbox-pool.json.agents.main.skillDigest` == `5cff9b7e281b63dcd3db808df77d7fdff653167d595a982c0bbf28281ebb2d10`。

## 8. 知识库最小生产部署步骤（item 26 已批准）

1. 先备份生产工作区中本次会触及的 `start.sh`、`verify.py`、`agent-compose.yml`、`系统文件关联图.md`、同源 Obsidian 镜像、runtime 配置、知识库元数据/镜像与热池状态；记录 `partner-health-data.csv`、`partner-level-progress.csv` 哈希作为未写入证据。禁止清理或覆盖其它未提交/未跟踪文件。
2. 合并 PR #574 后，把已审阅的刷新脚本、测试和 `services/partner__data-refresh/` 落位到生产工作区。执行 `octobus service import partner-data-refresh "$ROOT_DIR/services/partner__data-refresh"`，并创建/更新 `partner-data-refresh-host`；runtime 配置只允许 `pythonPath`、`timeoutMs`，secret 为 `{}`。
3. 只绑定知识库方法：先 `capset remove-instance openclaw-scheduled-writes partner-data-refresh-host || true`，再 `capset add-instance openclaw-scheduled-writes partner-data-refresh-host --no-all-methods`，最后 `capset select-method openclaw-scheduled-writes partner-data-refresh-host partner.data_refresh.v1.PartnerDataRefresh/RunPlazaKnowledgeSync`。禁止给该实例使用默认“全方法”绑定，禁止加入 `openclaw-systems`；核对 `RunPartnerHealthRefresh` 不在 capset 方法内。
4. 在 `agent-compose.yml` 的 `tzz.scheduler.triggers` 增加且只增加 `plaza-knowledge-daily-check`（cron `40 4 * * *`，Asia/Shanghai，`sandbox_policy: new`，固定提示词调用上述知识库方法并传入 `{"dryRun":false}`，失败不编造成功、不发群消息）；不得增加健康度/等级进度 trigger。同步更新 `start.sh`、`verify.py` 与系统文件关联图。
5. 运行一次 `refresh_plaza_knowledge.py sync --json` 完成生产发布：staging 通过后原子替换，恢复并保留已有紧凑镜像脚本；确认 `verify --json` 返回 0、`sync-meta.json`/`latest-sync.json`/mirror 哈希与源一致、`test_partner_material_knowledge.py` 通过、`test_scenario_map_workflow.py` 通过。
6. 执行 `sandbox_pool_manager.py --once --json`，确认 `sandbox-pool.json.agents.main.skillDigest` 与新 `tree_digest(skillPaths)` 一致，并做一次只读检索 smoke；记录无群消息发送、两个伙伴 CSV 哈希未变、`main`/`openclaw-systems` 未获得知识库或健康度写能力。最后运行相关 `verify.py` 检查并回读服务、实例、capset、trigger 与热池证据。

## 9. 回滚

- 知识库数据：`refresh_plaza_knowledge.py rollback --run-id <runId> --json`（按 run 目录中的 `before.json` 原子恢复全部变更文件并逐文件校验 SHA-256）。
- 服务/调度：从 `agent-compose.yml` 移除 `plaza-knowledge-daily-check` 并应用配置；从 `openclaw-scheduled-writes` 移除 `partner-data-refresh-host`，必要时停用/删除该实例；不要改动其它 tzz 定时写服务。
- 配置回滚：按部署前备份恢复 `start.sh`、`verify.py`、系统文件关联图、runtime 配置和 Obsidian 镜像副本；不得覆盖期间产生的其它无关改动。
- 热池：恢复镜像后运行 `sandbox_pool_manager.py --once --json`，确认 `skillDigest` 回到回滚后的 `tree_digest(skillPaths)`。
- 伙伴健康度/等级进度：本次未启用、未写入；不执行任何覆盖或回滚。

## 10. 未决项（外部依赖）

1. **健康度 2023 伙伴缺口**：需业务决定“补齐伙伴匹配 / 接受未识别缺口发布 / 继续沿用旧 CSV”；当前默认 fail-closed，`RunPartnerHealthRefresh` 保持未绑定、不自动覆盖。
2. **等级进度签约日期**：需伙伴运营在周度产出表增加 `签约日期`（或恢复 CRM/商城导出）；否则 `partner-level-progress.csv` 保持手工。
3. **健康度/等级 trigger**：在伙伴匹配与签约日期补齐并另行评审前，不新增 trigger；即使 service 包内保留健康度方法，也不得绑定到任何 capset 或授予 main/openclaw-systems。
4. **紧凑镜像脚本**：本次包装器明确保留已有紧凑版本；若后续要让 `sync_plaza.py` 自身避免格式漂移，需要单独评审，不能由周期刷新顺手覆盖。

## 11. 本次生产上线回读（2026-12-21）

- 生产备份：`/Users/shujianda/Desktop/OH-WorkSpace/octobus/.tmp/openclaw-migration/backups/item26-knowledge-20261221-165022/`（含定向回滚清单与上线前后状态）。
- 知识库发布：`refresh_plaza_knowledge.py sync --json` 成功，runId `20261221T165455700726-23880`；上游 bundle `b731cedee627…`；附件 62→65、可检索文件 30→31、片段 888→910、PDF 页 517→537，`changedFiles=15`、`mirrorConsistent=true`，3 条 staging smoke 全部通过；`verify --json` 返回 0、`issues=[]`。
- 紧凑镜像脚本在发布前后字节不变（`search_knowledge.py`/`quote_pricing.py`/`compute_sizing.py`）；`scriptDrift` 仅作为格式警告保留。
- 生产源/镜像哈希一致：`index.json` `e6d497bc78c673f9a231344d162d0f31a017001ba299ca1d12cba6c86c4c9c42`，`sections.jsonl` `dd5c6446b7a00e7c42d04688fa7b07097b758ce078b199f8ece6ee9f5a55bad4`；`sync-meta.json` 与 `latest-sync.json` 已同步修复。
- 未触碰数据：`partner-health-data.csv` SHA-256 `3100fb486c06591b63535d0930cb1870b0b2fb27ac57166f99bc5aa4199a6b27`，`partner-level-progress.csv` SHA-256 `1f2046c5965d226cfef51304967309cd1be6fc9111d1f7060711ed5b0dd5d2be`，前后一致。
- 控制面：`partner-data-refresh` service 包 SHA-256 `493bf154a608f6dc30daaad5035e75e857d96576fc8d05a42bfc25990c859201`；`partner-data-refresh-host` 为 `on-demand`，配置仅 `pythonPath`/`timeoutMs`；`openclaw-scheduled-writes` 中该实例 `IncludeAllMethods=false`，唯一方法为 `partner.data_refresh.v1.PartnerDataRefresh/RunPlazaKnowledgeSync`；`RunPartnerHealthRefresh` 未绑定，`openclaw-systems` 无该实例。
- 调度：仅 `tzz` 新增 `plaza-knowledge-daily-check`（`40 4 * * *`，Asia/Shanghai，`sandbox_policy: new`），提示词固定调用知识库方法；无健康度/等级进度 trigger。
- 只读验证：capset 知识库方法 `{"dryRun":true}` 返回 `status=noop`、`mirrorConsistent=true`；热池 `tree_digest(skillPaths)`=`2fb6103b421f8f7f2b282fce8bf147f30e5a6c1bb0a0a6ad38fa64b303c7cbe7` 与 `sandbox-pool.json` 一致，新主/热备均健康；在主热沙箱执行真实 `search_knowledge.py` smoke，退出码 0、`status=ok`、返回 3 条 canonical claims。未发送任何群消息或通知。
- 测试：`test_refresh_partner_health.py` 19 项、`test_refresh_plaza_knowledge.py` 18 项、service `npm test` 7 项、service/package `npm run validate` 通过；定向 `verify.py` 22/22 通过。全量 `verify.py` 103/105，通过项含调度/权限/知识库/热池；仅两项与本次无关的历史失败：QCC key health `healthy=0/18`、生产工作区业务代码预算 `22573` 行高于基线目标 `14710` 行。
