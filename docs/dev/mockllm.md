# mockllm：确定性的 OpenAI 兼容 mock provider

`mockllm` 以 Bifrost custom provider（`base_provider_type: openai`）的身份接入，走 Bifrost 真实的 OpenAI 适配路径。它只用来证明工程行为（路由、预留、结算、追踪、故障处理），不代表任何回答质量。

```bash
scripts/devenv/run.sh go run ./cmd/mockllm -addr 127.0.0.1:18080
```

## 模型

| 模型 | 默认 completion token 数 |
|---|---|
| `cheap-mini` | 16 |
| `std-plus` | 24 |
| `strong-pro` | 32 |

上下文窗口、能力和单价由 `config/models.yaml` 定义，路由器据此过滤候选；mockllm 本身不校验上下文长度。

## 端点

| 方法与路径 | 说明 |
|---|---|
| `POST /v1/chat/completions` | 支持非流式与 SSE 流式 |
| `GET /v1/models` | 模型列表 |
| `GET /healthz` | 健康检查 |
| `GET /_mock/stats` | 按模型统计的调用次数（仅测试用） |
| `GET /_mock/requests?jev_request_id=<id>` | 按关联 id 查询调用记录：实际收到的模型、token 数、结果、是否观察到取消（仅测试用） |
| `POST /_mock/reset` | 清空统计与记录 |

关联 id 来自请求头 `x-jev-request-id`，由 Gate 经 Bifrost 的额外请求头转发。同一个请求的多个 fallback attempt 共用一个关联 id，记录按 `seq` 升序返回。记录中不保存 prompt 或输出原文。

## usage 公式

```text
prompt_tokens     = ceil(文本字节数 / 4) + 3 × 消息数 + 765 × 图片数
completion_tokens = 实际发出的 content token 数
```

文本字节数包括：字符串 content、`text` 片段、assistant `tool_calls` 的函数名与参数、其他未知片段的原始 JSON、请求 `tools` 数组的原始 JSON。故障标记本身也计入文本字节数。

completion token 数取 `[[mock:tokens=N]]` 或模型默认值，再受请求中 `max_tokens` 与 `max_completion_tokens` 的较小者限制；被限制时 `finish_reason` 为 `length`。

## 流式格式

与 OpenAI 一致：role delta → 每个 token 一个 content delta → `finish_reason` 帧（空 delta）→ 请求带 `stream_options.include_usage` 时发出 `choices: []` 的 usage 帧 → `data: [DONE]`。Bifrost 对流式请求总是设置 `include_usage=true`（上游 `core/providers/openai/openai.go`）。

## 故障标记

标记写在最后一条 user 消息中，可以组合使用。未知标记或非法取值返回 400，以便尽早发现测试笔误。

任何标记都可以加 `@模型名` 限定，只对该模型生效，例如 `[[mock:status=500@std-plus]]` 让主模型 std-plus 在内容前失败、fallback 模型正常返回（用于 AE10）。

| 标记 | 行为 |
|---|---|
| `[[mock:status=N]]` | 在写出任何响应体字节之前返回状态码 N（400–599）的 JSON 错误 |
| `[[mock:midstream_error_after=N]]` | 流式：发出 N 个 content delta 后发送 `data: {"error":...}` 事件并结束，不发 `[DONE]`；非流式：返回 500 |
| `[[mock:ttft_ms=N]]` | 写出首个字节前等待 N 毫秒 |
| `[[mock:no_usage]]` | 响应不携带 usage（流式不发 usage 帧，非流式省略 `usage` 字段） |
| `[[mock:hang]]` | 流式：发完 content delta 后挂起；非流式：不写出任何字节；直到客户端断开（记录 `cancel_observed=true`）或服务关闭 |
| `[[mock:tokens=N]]` | 精确指定 completion token 数（仍受 max tokens 限制）；与 `hang` 组合可控制挂起前已交付的 token 数 |

## 记录中的 `outcome`

`in_flight`、`completed`、`error_status`、`midstream_error`、`cancelled`（观察到客户端断开）、`server_closed`、`bad_request`、`model_not_found`。
