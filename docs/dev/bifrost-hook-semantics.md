# Bifrost 钩子语义表（U4 实测）

- 底座版本：`transports/v2.6.0`（commit `172617bb`）、`core v1.16.0`、`framework v1.13.0`、`plugins/governance v1.12.3`、`plugins/logging v1.12.3`。
- 证据来源：`internal/bifrostboot/probe_test.go`（`TestHookProbe`）、`internal/bifrostboot/boot_test.go`。运行 `scripts/devenv/run.sh go test -tags sqlite_static -run 'TestHookProbe' -v ./internal/bifrostboot/`，输出中的 `OBSERVED` 行是本表的原始记录。
- 探针插件：`internal/testutil/probe_plugin.go`，同时实现 `HTTPTransportPlugin` 与 `LLMPlugin`，placement 为 `pre_builtin`、order 0。
- 结论：**探针没有推翻 KTD3**，U10、U17、U18 可以开工。第 3 节列出由实测得出的细化。

## 1. 调用顺序

`#n` 表示 fallback 序号（0 是主 attempt）。`http_pre_auth` 在 `http_pre` 之前运行，下表省略。

| 场景 | 本插件观察到的钩子顺序 |
|---|---|
| 非流式成功 | `http_pre → pre_request → pre_llm#0 → post_llm#0 → http_post → resp_headers` |
| 非流式、带 fallback、最终失败 | `http_pre → pre_request → pre_llm#0 → post_llm#0 → pre_llm#1 → post_llm#1 → http_post → resp_headers` |
| 流式成功 | `http_pre → pre_request → pre_llm#0 →` 每个 chunk 一次 `post_llm#0`；`resp_headers` 在首帧写出前；每帧写出前一次 `stream_chunk`；最后一个 `post_llm#0` 带 `StreamEnd` 与 usage；流结束后（`[DONE]` 之前）`http_post` |
| 流式中途错误 | 同上直到出错；最后一个 `post_llm#0` 为错误（502 `server_error`）且 `StreamEnd`；随后 `http_post`；**不尝试 fallback** |
| 客户端断开（流式） | 最后一个 `post_llm#0` 为 499 `request_cancelled`、`StreamEnd`、带 `BilledUsage`（Bifrost 本地估算，`Estimation != nil`）；`http_post` 在流 teardown 中运行 |
| 后续插件在 PreHook 短路 | `http_pre → resp_headers`：本插件的 `http_post` 与全部 LLM 钩子都不运行 |
| 本插件在 PreHook 短路 | `http_pre → resp_headers`：不运行 `http_post`；响应头仍可设置 |
| 本插件在 PreLLMHook 短路（`AllowFallbacks=false`） | `http_pre → pre_request → pre_llm#0 → post_llm#0(403) → http_post → resp_headers`：provider 未收到请求，不尝试 fallback |
| governance 拒绝（VK 不允许该模型） | `http_pre → pre_request → pre_llm#0 → post_llm#0(403 model_blocked) → http_post → resp_headers` |

流式时，PostLLMHook（provider 读取 goroutine）与 StreamChunkHook/写出（handler goroutine）并发运行，二者的相对顺序在不同运行之间会变化；可以依赖的只有：`resp_headers` 在首帧写出之前、最后一个 PostLLMHook 带 `StreamEnd`、`http_post` 最后运行。

## 2. 能力与字段

| 能力 | 实测结论 |
|---|---|
| PreHook 改写请求体 | 生效。改写后的 `model`、`fallbacks`、`max_tokens` 原样到达 provider（mockllm 记录可见）。 |
| 输出上限下限 | OpenAI 适配器会把小于 16 的 `max_completion_tokens` 抬到 16（上游 `core/providers/openai/chat.go:66`，`MinMaxCompletionTokens = 16`）：请求 `max_tokens: 7`，provider 收到上限 16。 |
| `stream_options.include_usage` | 流式请求由 Bifrost 自动设置（上游 `core/providers/openai/openai.go:1344`），客户端不必传。 |
| ctx 桥接 | PreHook 写入的值在 PreRequestHook、PreLLMHook、PostLLMHook 中可见；PreLLMHook 写入的值在 `HTTPTransportPostHook` 中**不可见**（传输层钩子与 LLM 钩子使用两个不同的 BifrostContext）。 |
| 覆盖 request id | PreHook 中 `SetValue(BifrostContextKeyRequestID, id)` 生效：LLM 钩子与 Bifrost 日志行都用覆盖后的 id；同一客户端 `x-request-id` 的两个请求得到不同的日志 id，客户端提供的 id 不出现在日志中。响应头 `x-request-id`、`x-bifrost-request-id` 仍是 tracer 在插件运行前取得的原值。 |
| fallback 日志行 | 主 attempt 行：`id` = request id，`fallback_index` 0；fallback 行：`id` 为新 uuid，`parent_request_id` = 主 request id，`fallback_index` = 序号。 |
| 转发给 provider 的请求头 | PreLLMHook 中 `SetValue(BifrostContextKeyExtraHeaders, map[string][]string{...})` → provider 收到 `x-jev-request-id`；跨 fallback 保留（两个 attempt 在 mockllm 中关联 id 相同）。 |
| dimensions | PreLLMHook 中写入 `BifrostContextKeyDimensions` → 出现在日志行 `metadata` 中（fallback 行也有）。 |
| routing engine 日志 | PreHook 与 PreLLMHook 中的 `AppendRoutingEngineLog` 都会写入日志行；列表接口 `/api/logs` 不返回 `routing_engine_logs`，单条接口 `/api/logs/{id}`（控制台日志详情）返回。 |
| `StreamEndIndicator` | 最后一个 PostLLMHook 为 true（成功、中途错误、断连都如此），中间 chunk 为 false。 |
| usage | 非流式：PostLLMHook 的 `resp.ChatResponse.Usage`；流式：最后一个 chunk。 |
| `BilledUsage` | 断连：存在且为 Bifrost 估算（`Estimation != nil`）；provider 在内容前返回 500：不存在；内容之后的中途错误：不存在。 |
| 部分输出后的 fallback | 中途错误时即使配置了 fallback 也不会尝试（R17 由上游保证）。 |
| 插件顺序 | `[jev-probe prompts logging governance routing compat model-catalog-resolver]`；本插件的 PreLLMHook 先于 governance 运行，PostLLMHook 后于 governance 运行（能看到 governance 的 403）。重启后顺序不变。 |
| 无 VK | 401，`type: virtual_key_required`。 |
| VK 未允许该模型 | 403，`type: model_blocked`（governance 的 PreLLMHook，在本插件之后运行）。 |
| 响应头 | `HTTPTransportResponseHeadersHook` 可以为非流式响应、流式响应和本插件的短路响应设置头；短路响应的 `Content-Type` 必须自己设置。 |
| PreLLMHook 短路的客户端响应 | 状态码即短路错误的 `StatusCode`；body 为 `{"type":..., "status_code":..., "error":{"type","code","message"}, "extra_fields":{...}}`。 |
| 判定“请求已到达 provider” | provider 返回的错误：mockllm 有记录，错误 `type` 为 `server_error` 等；本插件或 governance 短路：mockllm 无记录，错误 `type` 为短路设置的值（`route_not_approved`、`model_blocked`）。Attempt Guard 在 PreLLMHook 放行前写入 attempt 行（`dispatched_at`），因此“attempt 行存在且 PostLLMHook 错误不是短路类型”即视为已发出。 |
| 成本（KTD9 门槛） | 日志行 `cost` = 注册表单价 × mockllm usage（std-plus：10×$1/Mtok + 18×$4/Mtok = $0.000082）。datasheet 条目键为 `"mockllm/std-plus"`，Bifrost 查价键为 `小写(std-plus|mockllm|chat)`。 |
| 内容不落盘（KTD20） | 请求中的唯一字符串在 `logs.db`、`config.db`（含 WAL）与 `/api/logs` 中都搜不到；tokens 与 cost 保留；日志行 `content_hidden: true`。 |
| admin GET VK | `GET /api/governance/virtual-keys/{id}` 返回明文 `value`（领取协议依赖它）。 |
| 重启（KTD23） | 生成的 `config.json` 字节不变；机器人经 REST 创建的 team 与 VK 保留，且 VK 仍可用于推理；安全自检通过。 |
| `/jev` 挂载 | `/jev/healthz` 由包装层响应；Bifrost UI 仍在 `/`；`/jev/*` 不落入 UI 的通配路由；handler panic 返回 500 且进程存活；超过 1 MiB 的 POST 返回 413；跨源请求与预检（包括 localhost 其他端口）返回 403；非法 Host 头返回 403。 |

## 3. 与 KTD3 的一致性与细化

| KTD3 的角色 | 结论 |
|---|---|
| Gate 在 `HTTPTransportPreHook` | 一致：可改写请求体、覆盖 request id、写 routing 日志；短路后 `resp_headers` 仍运行，可写 `x-jev-*`。 |
| Attempt Guard 在 `PreLLMHook` | 一致：每个 attempt 运行一次，先于 governance；短路且 `AllowFallbacks=false` 时不再尝试 fallback，provider 不被调用。 |
| PostLLMHook 只收证据 | 一致：按 attempt、按 chunk 运行，可读到 `StreamEnd`、usage、`BilledUsage` 及其估算标记。 |
| `HTTPTransportPostHook` 主路径 + 定时器 + 清扫器 | 一致：后续插件短路时被跳过；流式在流结束后运行；断连时在 teardown 中运行。清扫器仍是必需的兜底。 |
| 响应头在 `ResponseHeadersHook` | 一致。 |

实测得出的细化（实施时遵循，不改变验收标准）：

1. 钩子之间的状态必须放在插件自己的按 request id 索引的存储中（两个 ctx），不能依赖 ctx 从 LLM 钩子传回传输层钩子。
2. 有效输出上限取 `max(16, min(客户端两个值, 策略默认值, 模型上限))` 并写回请求体，使 W 覆盖 provider 实际可能生成的 token 数（KTD5 的细化）。
3. 转发 `x-jev-request-id` 与写 dimensions 放在 Attempt Guard（PreLLMHook）中做，跨 fallback 保留。
4. Gate 在 `ResponseHeadersHook` 中把 `x-request-id`、`x-bifrost-request-id` 改写为 `jev_request_id`，避免客户端拿到与日志不一致的 id。
5. 断连 attempt 的 `BilledUsage` 带估算标记，按 KTD6 归为 `ambiguous`；可作为“已交付输出估算”的参考证据。
6. routing 日志在控制台的日志详情中可见；对账器读取日志时用单条接口或 `metadata` 中的 `jev_request_id`。

## 4. 给 U12（对账器）的日志 API 说明

- 主 attempt：`GET /api/logs?request_id=<jev_request_id>`；fallback attempt：`GET /api/logs?parent_request_id=<jev_request_id>`；也可用 `metadata_jev_request_id=<id>`、`virtual_key_ids=<vk_id>`、`start_time`/`end_time`（RFC3339Nano）过滤，`limit` 上限 1000，按时间排序时建议 `order=asc` 并给出 `end_time`。
- 字段：`id`、`parent_request_id`、`fallback_index`、`provider`、`model`、`status`（`processing`/`success`/`error`）、`cost`（美元浮点）、`token_usage.prompt_tokens`/`completion_tokens`、`virtual_key_id`、`metadata.jev_request_id`、`content_hidden`。
- 日志异步批量写入（实测约 5 秒）；`status=processing` 表示尚未完成。
- 未验证：断连 attempt 的日志行是否标注 usage 为估算（见 `docs/unverified.md`）。
