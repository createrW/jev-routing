# 推理接口（OpenAI 兼容）

jevgw 在嵌入的 Bifrost 推理接口上做增量扩展：Gate（`HTTPTransportPreHook`）在请求进入 Bifrost 之前完成 Key 识别、规范化、路由与原子准入；Attempt Guard（`PreLLMHook`）保证每次实际调用都在已批准的路由内；结算在请求结束后按 attempt 证据完成。控制面 API 见 `api/openapi.yaml`。

## 端点

| 方法与路径 | 说明 |
|---|---|
| `POST /v1/chat/completions` | 唯一开放给 grant Key 的推理端点。其他推理端点（`/v1/responses`、embeddings、图像、音频等）一律 403 `endpoint_not_permitted`。 |

## 鉴权

- 使用自己的 Key（`sk-bf-…`，在控制台“我的 AI”或 `POST /jev/api/v1/grants/{id}/reveal` 查看）：`Authorization: Bearer <key>`，或 `x-bf-vk: <key>`。两个头同时出现且值不同返回 401。
- 属于部门的人自动拥有一个默认 Key；另外的 Key 经审批后签发。每个 Key 都受持有人当天的额度约束（见“路由与准入”）。
- 网关按 Key 的 SHA-256 找到 grant；未知 Key 401 `invalid_api_key`，已撤销 403 `key_revoked`（持有人被停用时其名下的 Key 都已撤销），已过期 403 `key_expired`。撤销与过期在准入事务内重查，立即生效。
- Bifrost 的 VK 治理（allowed_models、is_active、到期、预算熔断）作为第二道防线保留。

## 请求

```json
{
  "model": "auto",
  "messages": [{"role": "user", "content": "你好"}],
  "stream": true,
  "max_tokens": 512
}
```

- `model`：
  - `auto`：由路由策略选择档位（默认策略来自配置 `router.default_strategy`：`jev`、`static`、`fixed_cheap`、`fixed_strong`），再在 grant 的模型范围内按策略选模型。
  - `provider/model`（例如 `mockllm/std-plus`）：显式指定。必须在 grant 范围内，否则 403 `model_not_permitted`；显式请求不附加 fallback。
- 保留的字段：`messages`、`stream`、`temperature`、`top_p`、`stop`、`presence_penalty`、`frequency_penalty`、`logit_bias`、`logprobs`、`top_logprobs`、`user`、`tools`、`tool_choice`、`parallel_tool_calls`、`response_format`、`seed`、`reasoning_effort`、`max_tokens`、`max_completion_tokens`、`n`（只能为 1）、`service_tier`（只能为 `auto` 或 `default`）。其余字段（包括客户端自带的 `fallbacks`、`metadata`）被丢弃。
- 拒绝的字段（400 `invalid_request`）：`modalities`、`audio`、`prediction`、`web_search_options`、`functions`、`function_call`；`n ≠ 1`；音频输入。
- 输出上限：有效上限 = max(16, min(客户端 `max_tokens` / `max_completion_tokens`, 策略默认 `policy.default_max_output_tokens`))，写回 Bifrost 会转发的每个字段。也就是说，客户端指定的值大于策略默认值时同样按策略默认值截断（控制最坏成本）。上游 OpenAI 适配器会把低于 16 的值抬到 16，因此 16 是下限。输出上限超过某个模型的上限时，该模型被排除。
- 流式请求总是带 `stream_options.include_usage=true`，用于按实际 usage 结算。

## 控制头（deny by default）

- `x-bf-*`：只允许 `x-bf-vk`，其他任何 `x-bf-*` 头（`x-bf-dim-*`、`x-bf-eh-*`、`x-bf-direct-key` 等）返回 400。
- `x-jev-*`：非 dev 模式一律 400。dev 模式（环境变量 `JEV_DEV_MODE=1`）只放行：
  - `x-jev-strategy: jev | static | fixed_cheap | fixed_strong`：只对 `allow_strategy_override` 的评测 grant 生效。
  - `x-jev-mock-fault`：向 Jev mock 注入故障（`latency=…`、`timeout`、`status=…`、`malformed`、`out_of_range`、`low_probability`、`low_confidence`）。
- 客户端的 `x-request-id` 不被信任；服务端为每个请求生成 `jev_request_id`（UUIDv7）。

## 路由与准入

1. 可行性：按权限（grant 范围）→ 能力（工具、视觉、上下文、输出上限）→ 预算的顺序过滤候选；错误优先级同此顺序。
2. 档位：`auto` 时由策略给出期望档位。Jev 的阈值作用在 `probabilities[choice]` 上，不是 P(便宜模型答对)；Jev 超时或出错回退到静态规则（`route_source=static_fallback`），回退结果同样受权限、能力与预算约束。
3. 能力下限：期望档位及以下没有可服务的模型（范围内且满足能力）时，生效档位提到范围内可服务模型的最低档位；否则生效档位等于期望档位。可用 `policy.capability_floor: false` 关闭。
4. 选模型：生效档位内最便宜的模型优先，其次是更低档位（`budget_policy=downgrade` 时）。**预算不足时绝不升级到更贵的模型**；`budget_policy=reject` 只尝试生效档位。
5. fallback：至多 `policy.max_fallbacks` 个，每个都不比主模型贵，并且同样满足权限、能力与预算。
6. 准入：对路径上的每个账户按“settled + held + W ≤ limit”原子预留，W 是主模型与 fallback 链的最坏成本（输入估算 + 输出上限 + 尾部余量；输入估算以整个请求体为上界）。路径账户是 Key 的授权账户、持有人当天的额度账户（`quota:<人员>:<日期>`，按企业时区的日期，上限 = 基础额度 + 覆盖当天的临时提额）以及配置了上限的部门账户。v0.3 的 Key 授权账户不设上限，按人封顶靠当天的额度账户。并发请求的准入结果等价于某个串行顺序。
7. 一旦向客户端输出了任何内容，就不再切换模型（中途出错不 fallback）。

## 响应头

| 头 | 含义 |
|---|---|
| `x-jev-request-id` | 服务端请求 id；同时覆盖 `x-request-id` 与 `x-bifrost-request-id`。在控制面 `GET /jev/api/v1/requests/{id}` 中按它追踪。 |
| `x-jev-route-source` | `jev`、`static`、`static_fallback`、`fixed`、`explicit` |
| `x-jev-target-model` | 准入时选中的主模型 |
| `x-jev-fallbacks` | 已批准的 fallback 链（逗号分隔） |
| `x-jev-served-model` | 实际服务的模型（非流式为最终 attempt；流式为当前 attempt） |
| `x-jev-reject-code` | 拒绝时的错误码 |

## 错误

网关自己的拒绝使用 OpenAI 风格的错误体，`type` 按状态码取 `authentication_error`（401）、`permission_error`（403）、`rate_limit_error`（429）、`server_error`（5xx）或 `invalid_request_error`（其余）：

```json
{"error": {"message": "...", "type": "invalid_request_error", "code": "daily_quota_exhausted", "param": null,
           "quota_day": "2026-11-28", "limit_micros": 25000000, "used_micros": 24994215, "held_micros": 0,
           "remaining_micros": 5785, "required_micros": 20675, "reset_at": "2026-11-28T16:00:00Z"}}
```

| HTTP | code | 场景 |
|---|---|---|
| 400 | `invalid_request` | 请求体不合法、禁用字段、`n ≠ 1`、不允许的控制头、请求体为空 |
| 400 | `no_capable_model` | 显式模型不满足能力；或 auto 请求在 Key 范围内没有任何满足能力的模型；或能力下限关闭（`policy.capability_floor: false`）且期望档位及以下没有可服务的模型；或 reject 策略下生效档位存在能力排除 |
| 401 | `invalid_api_key` | 缺少 Key、未知 Key、凭证冲突 |
| 402 | `daily_quota_exhausted` | 持有人今天的额度不够任何可行候选的预留；响应体附带 `quota_day`、`limit_micros`、`used_micros`（已结算）、`held_micros`、`remaining_micros`、`required_micros` 与 `reset_at`（企业时区的下一个 0 点）。可以等刷新，或申请临时提额 |
| 402 | `budget_insufficient` | Key 自己的预算上限（v0.2 留下的申请所得 Key）或部门预算不足。Key 的情况附带 `scope: "key"` 与这个 Key 的上限、剩余、冻结、所需；部门的情况只附带 `scope: "department"` 与所需金额，不向员工暴露部门的上限与余额 |
| 403 | `key_revoked` / `key_expired` | grant 已撤销 / 已过期 |
| 403 | `model_not_permitted` | 请求的模型不在 grant 范围内；或范围内没有可行模型（reject 策略下生效档位没有范围内模型，或能力下限关闭时期望档位及以下没有范围内模型） |
| 403 | `endpoint_not_permitted` | 非 chat completions 端点 |
| 403 | `route_not_approved` | Attempt Guard 拦截了不在已批准路由内的调用（不触发 fallback） |
| 429 | `rate_limited` | 该 Key 同时进行的请求数达到 `policy.max_in_flight_per_grant`（默认 16）；不做预留。在途计数在调用 Jev 之前就占位 |
| 503 | `ledger_unavailable` | 账本暂不可用或网关在途请求达到上限 |
| 503 | `gateway_draining` | 网关正在关闭（收到 SIGINT/SIGTERM 之后）；不做预留，可稍后重试 |
| 500 | `internal_error` | 内部错误 |

Bifrost 自身返回的错误（例如 provider 错误、治理拒绝）保持 Bifrost 的错误格式；流式请求中途的错误按 Bifrost 的 SSE 错误帧语义返回。

## 结算语义

- 每个 attempt 的证据：`reported`（provider 报告 usage）、`none_definitive`（确定没有计费，例如发出前被拒）、`ambiguous`（断连、超时、中途出错、usage 缺失或为估算）。
- 全部为 `reported` 或 `none_definitive` 时按实际 usage 结算（只取整一次），预留的剩余部分释放；实际费用超过预留时记录超支（overrun），并阻止后续准入直到重新有余量。
- 存在 `ambiguous` 时预留保持冻结（`usage_unknown`），由对账处理；**断连不按“只算输入”结算，也不无条件释放预留**。
- 重复的结算触发（post hook、流式定时器、响应头钩子）只生效一次；账本分录带 request 与 attempt 维度的幂等键。
