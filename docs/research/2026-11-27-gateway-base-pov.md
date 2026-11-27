# 底座选型 POV：企业 LLM 凭证/预算与 Jev 智能路由平台

- 日期：2026-11-27
- 产出 workflow：`spec-pov`（外部采用裁决，Tier 2：单向但有界）
- 证据来源：授权 workflow `wf_ae294cae-48e`（7 个 scout + 7 个独立 skeptic，73 条 load-bearing claim：55 confirmed / 18 partially_confirmed / 0 refuted）
- 证据新鲜度：Bifrost/LiteLLM 为 2026-11 的 release tag；one-api 为 2025-02-21 的最后一次提交；Jev 文档于 2026-11-27 抓取。
- 原始笔记：`.devenv/research/pov-scratch/*.md`（隔离环境内，gitignored，仅作 advisory；本文件只保留经 skeptic 复核的结论与引用）

## 结论

**Adopt — 采用 maximhq/bifrost 作为主底座，固定 `transports/v2.6.0` = commit `172617bb045c6f43d697843c115e64f0155ed143`（2026-11-18）。**

接入形态：我们自己的 Go module（wrapper main）以依赖方式导入 `github.com/maximhq/bifrost/transports/v2 v2.6.0`（及同 tag 的 `core v1.16.0`、`framework v1.13.0`、plugins），进程内注册我们的插件和管理路由；**不 fork、不改上游源码**。UI 从同一 commit 的 `ui/` 构建后由我们的 main 嵌入。

### 采用条件（yes, if …）

1. **wrapper main 可行**：复制 `transports/go.mod:247` 的 `replace github.com/mark3labs/mcp-go => github.com/maximhq/mcp-go …`；自带 `embed.FS` 的 UI 目录；绝不设置 `BifrostContextKeyIsEnterprise`（否则 OSS governance 被跳过，`server/plugins.go:~262-282`）。兜底：上游 `server/plugins.go` + `lib/config.go` 约 3 处的 in-tree 注册补丁。
2. **自建账本**：Bifrost 无预留、计数器在内存每 10s 落盘、未知 usage 计 0，所以准入/结算/对账以我们的持久化幂等账本为准，Bifrost VK budget 只做第二道粗防线。
3. **拦截位置正确**：`PreRequestHook` 只负责路由（不能拒绝请求）；准入拒绝放在 `HTTPTransportPreHook` 或 `PreLLMHook` 短路，并设置 `AllowFallbacks=&false`。
4. **身份/审批/审计自建**：OSS 只有单 admin 凭证，审计事件不落库。
5. **隔离构建**：只用 `scripts/devenv/run.sh` 显式命令（`npm ci && npm run build`，`CGO_ENABLED=1 GOWORK=off go build -tags sqlite_static`），绝不运行 `make build/dev/install-*`（会 `nvm install`/`go install air`）；`-app-dir` 指向 `.devenv/` 内；离线首启需 `pricing_url` 与 `model_parameters_url` 都为 `file://`。

## 问题定框

- 主体：外部采用 / 有界候选集；意图：Adopt（net-new）。
- 冻结候选集：(A) Bifrost（用户默认优先）(B) one-api (C) LiteLLM (D) 不用底座自研 (E) 否定框架。
- 可逆性：Tier 2 — 底座选择影响数据模型与扩展方式，但 MVP 规模下迁移有界；许可证结论以仓库内 LICENSE 原文为准。

## 证据

### 项目侧（已核实）

- 无 incumbent：仓库仅有 `scripts/devenv/*`、spec-first 生成的 `.claude/` 运行时、`CLAUDE.md`、`CHANGELOG.md`；无 `go.mod`/`package.json`/`pyproject.toml`。
- 无既有决策：`docs/solutions/`、`docs/adr/` 不存在。
- 接入点：隔离环境固定 Go 1.27.4（`scripts/devenv/versions.env`）= Bifrost `transports/go.mod:3` 的 `go 1.27.4`；Node 24.22.3 满足 Vite 8 的 `^20.19.0 || >=22.12.0`（上游 `.nvmrc` 写 26，未验证 24 能否构建 UI → 计划中列为首个验证点）。
- 约束：无 Java 控制面、无 Kafka、无多地域；环境中无 Postgres/Redis/Rust/Python 工具链。

### 外部侧：Bifrost（commit 172617bb，路径相对上游仓库根）

许可证与商业边界
- 单一 Apache-2.0 LICENSE（`LICENSE`，Copyright 2025 H3 Labs Inc.）；`THIRD_PARTY_NOTICES.md` 仅列未修改的 MPL-2.0 依赖与 MIT 派生的 migrator。
- enterprise 代码在独立私有仓库，通过 `ui/app/enterprise` 软链与 Go hook 字段注入；OSS 只有 `ui/app/_fallbacks/enterprise` 占位；无 license-key 校验。
- OSS：VK、层级预算、限流、team/customer、CEL 路由规则、复杂度/模型路由器、MCP 网关、日志、Prometheus、OTel。Enterprise：RBAC/用户、SSO/SCIM、business unit、审计日志存储与 UI、guardrails、集群、adaptive LB、日志导出、vault、virtual MCP（`docs/docs.json` Enterprise tab；`ui/components/navigation/navItems.tsx` 的 `enterpriseOnly` 标记）。

扩展与构建
- 插件接口：`core/schemas/plugin.go`（`LLMPlugin{PreRequestHook, PreLLMHook, PostLLMHook}`、`HTTPTransportPlugin{PreAuthHook, PreHook, PostHook, ResponseHeadersHook, StreamChunkHook}`、`ObservabilityPlugin`）。
- `PreRequestHook` 每请求一次、可 `SetProvider/SetModel/SetFallbacks`，返回错误不阻断（`core/schemas/plugin.go:418-432`，调用点 `core/bifrost.go:6151-6157`）。
- `PreLLMHook/PostLLMHook` 每次 attempt 运行（`core/bifrost.go` 的 fallback 循环 6212-6262 → `tryRequest` → `RunLLMPreHooks`）；attempt 序号在 ctx `BifrostContextKeyFallbackIndex`。
- server 包可导入（`transports/bifrost-http/server`，无 `internal/`）；`SyncLoadedPlugin`（`server.go:2589`）；插件不能注册路由（无 route-provider 接口）→ wrapper main 自行在 `Router`/`Server.Handler` 上挂路由并自带鉴权。
- .so 动态插件需要动态 CGO 构建 + 完全一致的依赖版本（`docs/plugins/writing-go-plugin.mdx`），WASM 已废弃无 loader → 不采用。
- 构建：CGO（`mattn/go-sqlite3`）、`//go:embed all:ui`（`transports/bifrost-http/main.go:74`），UI 需先 `npm run build`（`ui/package.json:9-10`）。

治理（VK/预算）
- VK 原生 `expires_at`、`is_active`、多预算（唯一 `reset_duration`）、限流、per-provider `allowed_models`（空=全拒、`["*"]`=全允许）、VK→team→customer 全层级生效（`framework/configstore/tables/virtualkey.go`、`plugins/governance/store.go:2032-2072`）。
- 拒绝码：未知 VK 401 `access_not_found`；停用/过期 403 `access_blocked`；模型/provider 403；预算 402 `budget_exceeded`；限流 429（`plugins/governance/main.go:~985-1040`）。
- `enforce_auth_on_inference` 默认 false，需显式开启才强制 VK（`server/plugins.go:294`）。
- 预算准入：`CurrentUsage+baseline >= limit`，不估算本次成本、无预留（`plugins/governance/store.go:2254-2290`）；结算在 PostLLMHook 异步 goroutine；内存为准、10s 落盘（`plugins/governance/tracker.go:97`）；计费去重 key `nonce:requestID:fallbackIndex:attempt` 存进程内 map（`tracker.go:292-305`）。
- governance 拒绝不设置 `AllowFallbacks`，fallback 会继续尝试并在每个 attempt 重新校验（`main.go:961-972`）。
- 管理 API：`/api/governance/virtual-keys` CRUD、`/{id}/rotate`；VK 值由服务端生成（REST 不可自定义；`config.json` 可声明）；同名 409 是唯一幂等手段；单 admin 凭证（`clientconfig.go:2993`）；审计事件不落库（`framework/configstore/auditchange.go`）。

流式与断连
- 一旦真实内容转发给客户端即不再 fallback（`core/streamfallback_test.go:2027` `TestStreamErrorAfterContentDoesNotFallBack`）；中途错误以 SSE error 帧返回、HTTP 200、无 `[DONE]`。
- 断连：取消向上游传播，经 post-hook 得到 499 `request_cancelled`；仅当已累计 usage 时附带 `BilledUsage`（usage 通常在最后一帧，中途断连常为 0）；`core/streamusage` 可用 tokenizer 估算 prompt + 已收到文本。
- 正常结束但上游未给 usage：仅 Warn，计 0（`core/providers/openai/openai.go:783-790`）。

日志与控制台
- 日志每个 attempt 一行：`id`、`parent_request_id`、`fallback_index`、`virtual_key_id`、`team_id`、`status`（含 `cancelled`）、tokens、`cost`、`latency`、`metadata`、`routing_engine_logs`（`framework/logstore/tables.go:357-497`）；异步批量写（约 5s，`framework/logstore/config.go:28-32`）→ 不能当账本。
- 插件可在 `PreRequestHook` 写 ctx `BifrostContextKeyDimensions`（`x-bf-dim-*`）与 `AppendRoutingEngineLog`，在 Bifrost 自己的日志详情中展示，无需 fork UI。
- 深链：`/workspace/logs?selected_log=<id>`（`ui/app/workspace/logs/page.tsx:131`）；`/api/logs/rankings/by-dimension?dimension=virtual_key` 可直接得到按 VK 的成本排名。
- 价格表来自远程 datasheet，无内置副本；离线空库首启需要 `pricing_url` 与 `model_parameters_url` 都是 `file://`；无定价的模型计 0（自定义模型用 datasheet `is_custom` 覆盖）。

Mock
- `plugins/mocker` 不是网关内置插件，流式只模拟单个 chunk；确定性的流式/usage/错误/超时测试应使用自定义 openai 类型 provider + 本地 mock server（loopback 总是允许，`docs/providers/custom-providers.mdx`）。

### 外部侧：Jev（docs.typesafe.ai，2026-11-27 抓取）

- Jev 是 TypeSafe 的 System One 类型化决策模型，不是路由器：`POST https://api.typesafe.ai/v1/systemone`，Bearer 鉴权，请求 `{model, state, questions{<id>: {type: choice|score|noul|box, instructions, criteria}}}`，响应 `{model, answers, usage{input_tokens, output_tokens}}`（`/api/system-one.md`）。
- 无模型目录、无候选模型列表、无预算/成本/延迟字段、无解释文本（`/concepts/system-one.md`）。
- “Confidence measures how concentrated the answer's probabilities are, which is different from the probability that the selected answer is correct.”（`/confidence.md`）；路由建议对 `probabilities[choice]` 设阈值（`/patterns/probability-routing.md`）。
- 错误：400（含 `max_tokens_exceeded`）/401/413/415/422/429/529；429/529 建议指数退避（`/api/errors.md`）；无幂等键、无流式；上下文 64k/请求、32k/问题；定价 $0.042/Mtok 输入、输出免费（`/models.md`）；pin `jev-1.14.0`，别名会漂移。
- 无 Go SDK → Go 侧用原生 HTTP。

## 备选方案

| 方案 | 处置 | 依据 |
|---|---|---|
| (A) Bifrost | **Adopt** | 见上 |
| (B) one-api | **Reject** | 自 2025-02-21 起无提交、`go 1.20`、仅 5 个测试文件；额度先检查后扣减、无 WHERE 保护，可并发透支（`model/token.go:217`）；配额 >100× 预扣的用户完全跳过预扣（`relay/controller/helper.go:82-87`）；无插件机制，路由/能力过滤需改 `Distribute()` 与重试循环；日志无路由原因/attempt 链；README 附加署名条款（LICENSE 之外）。 |
| (C) LiteLLM | **Reject（本 MVP）** | 有真实预留（Rust engine 原子 INCRBYFLOAT），但：需编译型 Rust 扩展 + Postgres/Prisma + Redis（跨 worker 原子性），均不在隔离环境工具链内；审计日志、`/spend/report`、team admin、key regenerate 等受 `premium_user` 门控（MIT 文件内约 57 处）；预留只针对请求模型，`pre_call_hook` 改写与 fallback 不重新预留（`user_api_key_auth.py:4340`）；成本未知时整笔预留释放为 0（`budget_reservation.py:392-396`）→ 仍需自建账本。 |
| (D) 自研 | **Reject** | 放弃 Apache-2.0 下现成的 provider 适配、VK、日志、控制台，与“复用”要求冲突。 |
| (E) 否定框架 | **Reject** | 用户明确要求选择底座，框架成立。 |

## 反转触发条件

- wrapper main 在 v2.6.0 上无法构建/启动（module proxy 版本不一致、路由冲突等）且 in-tree 补丁也不可行。
- 需求升级到多节点下的精确预算（Bifrost OSS 明确不支持多节点 Postgres）→ 重新评估 LiteLLM+Redis 或 Bifrost enterprise。
- 升级 Bifrost 时插件接口发生不兼容变化 → 继续 pin 并隔离适配层。

## Provenance

- worker_dispatch_authorization: authorized（用户开启 Ultracode 多 agent 编排并调用 `/workflow-authoring`）
- capability_probe: attempted · worker_dispatch_capability: available · worker_context_isolation: isolated · worker_model_override: unsupported（仅 effort 可调）· worker_bounded_parallelism: supported
- worker_dispatch_outcome: `wf_ae294cae-48e` 完成，14 个 agent 0 失败。
- 所有结论均为静态阅读源码/文档；scout 与 skeptic 都没有构建或运行任何上游代码。构建可行性（Node 24 构建 UI、wrapper main 启动）列为实施阶段的首个验证点。
