# 路由与 Jev

代码：`internal/router`、`internal/policy`、`internal/jev`；网关中的调用点见 `internal/gateway/gate.go`。

## 1. 决策顺序（KTD7，能力下限见 §6）

1. Key → grant（状态、过期、端点）→ 规范化请求校验。
2. 显式模型（`provider/model`）：校验范围与能力，按该模型的 W 准入，永不替换为其他模型，不配 fallback，不调用 Jev。
3. `auto`：
   1. 可行性预检查：范围与能力过滤后的候选集非空，且至少一个候选单独放得进剩余预算；不通过直接拒绝，不调用 Jev。
   2. 策略给出期望档位：`fixed_cheap`、`fixed_strong`、`static`（配置的规则）、`jev`（分类后映射）。
   3. 能力下限：期望档位及以下没有可服务的模型（范围内且满足能力）时，生效档位提到范围内可服务模型的最低档位，追踪记录 `capability_floor`；否则生效档位等于期望档位。见 §6。
   4. 候选排序：生效档位内最便宜者优先，其次依次为更低档位；比生效档位更贵的模型永不加入（`cost_ceiling/above_desired_tier`）。`budget_policy=reject` 时只保留生效档位。
   5. fallback：从其余候选中按顺序挑成本不高于主模型者，最多 `policy.max_fallbacks` 个（默认 2）。
   6. 账本以生效档位为期望档位，按顺序选第一个放得下的候选；放不下时按预算不足拒绝，不再升档。
4. 错误优先级：权限 → 能力 → 预算。排除原因用“类别/子码”记录在追踪里（`permission/scope_limited`、`capability/tools`、`budget/insufficient`、`cost_ceiling/above_desired_tier` 等），控制台按原因分组展示。

输出上限：`max(16, min(客户端 max_tokens / max_completion_tokens, 策略默认))`，写回 Bifrost 会转发的每个字段（上游 OpenAI 适配器会把低于 16 的值抬到 16）。输出上限超过某模型的上限时该模型被排除。

## 2. 静态规则

`config/jev.example.yaml` 的 `router.static_rules` 按顺序匹配，命中即返回档位，否则用 `static_default_tier`（默认 cheap）：

| 规则 | 条件 | 档位 |
|---|---|---|
| tools | 请求带工具定义 | std |
| code | 关键词（如 ```` ``` ````、`func `、`def `、`select `、`报错`、`代码`） | std |
| long_prompt | 估算 prompt ≥ 6000 tokens | strong |
| reasoning | 关键词（如 `证明`、`推导`、`prove`、`step by step`） | strong |

## 3. Jev（KTD8）

- 接口：按 docs.typesafe.ai，`POST {base}/v1/systemone`，Bearer 鉴权，固定模型 `jev-1.14.0`。我们定义两个问题：`task_type`（choice：chitchat、simple_qa、rewrite_summarize、extraction、coding、complex_reasoning）与 `complexity`（score 0–4）。
- 映射：`jev.task_tier_map` 把任务类型映射到基础档位；`complexity ≥ complexity_strong_threshold`（默认 3）时升到 strong。映射表未经离线评测校准，追踪中带有说明。
- 门槛：`jev.probability_threshold`（默认 0.6）作用在 `probabilities[choice]` 上，而不是 confidence。**分类概率不等于“便宜模型能答对”的概率**，控制台的请求详情固定展示这一说明。
- 时限与失败：截止时间 800 ms，不重试；超时、限流、服务错误、畸形响应、越界答案、低于门槛都回退到静态规则（`route_source=static_fallback`，原因码如 `jev_timeout`、`jev_low_probability`）。回退结果同样经过范围、能力与预算过滤（AE8 已测）。
- 熔断与并发上限（U8 加固）：系统性失败连续达到 `jev.breaker.failure_threshold`（默认 5）后熔断打开，冷却（默认 30 秒）后只放行一次探测；同时进行的分类超过 `jev.max_concurrency` 时立即回退（不排队）。
- 外发控制：
  - `jev.mode=real` 必须同时有 `JEV_TYPESAFE_API_KEY` 与显式的 `jev.send_content=true`，缺一则禁用 Jev 并告警（auto 请求走静态规则）；启用时启动日志打印横幅。
  - 只发送最后一条 user 消息，截断到 `max_state_chars`（默认 4000 个字符）；带附件、超过上限 16 倍、或命中凭证特征（`sk-` 前缀、私钥头、AWS / GitHub / Slack token、JWT、`password=` 类赋值、长随机串）的请求不发送（`jev_skipped_sensitive`）。这是基于模式匹配的预过滤，不能识别所有敏感内容。
  - 非 dev 模式下 base URL 必须是 https 且主机在白名单内；不跟随重定向，不使用环境代理。
  - 追踪只记录是否外发与外发字符数，不记录内容；真实调用的费用记为平台承担的 `routing_cost`，不扣 grant 预算。
- mock：`jev.mode=mock`（默认）用关键词启发式分类，不访问网络；dev 模式下可用 `x-jev-mock-fault` 注入 `latency=…`、`timeout`、`status=…`、`malformed`、`out_of_range`、`low_probability`、`low_confidence`。

## 4. 策略覆盖与评测 grant

`x-jev-strategy` 只在 dev 模式（`JEV_DEV_MODE=1`）且 grant 带 `allow_strategy_override` 时生效。该标志只能通过 dev 模式下的评测申请获得（非 dev 模式控制面返回 400），经正常审批与签发。

## 5. 四策略对比（U15）

`scripts/dev/eval.sh` 以 dev 模式重启 jevgw，用 `eval/dataset.jsonl`（28 条合成请求）经完整网关运行四种策略，输出 `eval/out/report.md` 与 JSON。约束违规以独立观察为准：mockllm 按 `jev_request_id` 记录的实际收到的模型，对照 grant 范围、能力、fallback 价格与账本预留；对追踪的 KTD7 复核只作一致性检查。

2026-11-27 的一次运行（能力下限开启；**mock provider 结果，只证明工程行为，不代表回答质量**）：

| 策略 | 准入 / 拒绝 | fallback 请求 | 能力下限 | 总费用 | 与合成标签一致 | 约束违规 | 追踪不一致 |
|---|---|---|---|---|---|---|---|
| fixed_cheap | 28 / 0 | 0 | 2 | $0.001189 | 10/28 | 0 | 0 |
| fixed_strong | 28 / 0 | 1 | 0 | $0.052549 | 7/28 | 0 | 0 |
| static | 28 / 0 | 2 | 0 | $0.036070 | 22/28 | 0 | 0 |
| jev | 28 / 0 | 3 | 2 | $0.005600 | 24/28 | 0 | 0 |

解读：

- 能力下限：fixed_cheap 与 jev 各有 2 条需要工具调用的请求被判为 cheap，由能力下限提到 std-plus 后完成；实现能力下限之前这 4 条请求都被 400 `no_capable_model` 拒绝（当时两种策略都是 26 / 2，费用分别为 $0.000858 与 $0.005269）。升档使两种策略各多花 $0.000331。“与合成标签一致”按路由策略的原始期望档位计算，不受能力下限影响。
- fixed_strong 全部用最贵的模型；static 把长 prompt 路由到 strong，费用居中；jev（mock）把多数请求留在 cheap，费用低于 static 与 fixed_strong，高于 fixed_cheap。
- “与合成标签一致”有循环性：标签与 mock Jev、静态规则都基于相近的关键词直觉，不能说明真实 Jev 的分类质量。
- 4 条 Jev 故障样本都回退到静态规则，且仍满足全部约束。
- fallback 都发生在 provider 输出任何内容之前（注入的 503 / 500），且没有一次 fallback 比主模型更贵。

## 6. 能力下限（2026-11-27 实现，计划 `docs/plans/2026-11-27-002-feat-capability-floor-plan.md`）

起因：评测复现了 KTD7 的代价——jev 与 fixed_cheap 策略下，需要工具调用、但被判为 cheap 的请求被 400 `no_capable_model` 拒绝，因为 cheap 档没有支持工具的模型，而规则禁止升到期望档位之上。默认策略是 jev，所以默认配置下这类请求会失败。用户决定增加能力下限，代价是单个请求的费用可能高于 Jev 的判断。

现行规则（修订 KTD7 为“除能力下限外，永不升到期望档位之上”）：

- 触发：Key 范围内、期望档位及以下没有任何满足请求能力要求（工具、图片、JSON、流式、上下文窗口、输出上限）的模型，而更高档位有。期望档位及以下根本没有范围内的模型时同样触发。
- 结果：生效档位提到范围内可服务模型的最低档位，只升这一次；候选、fallback 与准入都以生效档位为准，更高档位仍被 `cost_ceiling/above_desired_tier` 排除。
- 预算：从不因预算触发。提高后的档位放不进剩余预算时按预算不足拒绝（402），不会继续升档。
- 范围：适用于所有 auto 策略（含 fixed_cheap 与 Jev 失败后的静态回退）；显式指定的模型不受影响。`budget_policy=reject` 下若更低档位有可服务的模型、只是被 reject 策略排除，不触发。
- 记录：请求追踪的 `desired_tier` 保留路由策略的原始档位；`candidates_json.capability_floor` 记录 `{from_tier, to_tier, capabilities}`，`capabilities` 是期望档位及以下被能力排除的原因码，为空表示期望档位及以下没有范围内的模型。控制台请求详情显示一行说明；触发时路由日志行末尾附带 `capability_floor=<from>-><to>(<原因码>)`，未触发的请求日志行格式不变。存在记录时，排除列表里的 `cost_ceiling/above_desired_tier` 指高于生效档位。
- 开关：`policy.capability_floor`，默认 `true`；设为 `false` 恢复“宁可拒绝也不升档”。

上线后的观察方法：按请求追踪中的 `capability_floor` 记录与请求费用（`cost_micros`）离线统计触发占比和多花的费用，例如在 SQLite 中筛选 `json_extract(candidates_json, '$.capability_floor') IS NOT NULL` 的请求；若多花的费用超出预期，可关闭开关。真实 Jev 分布下的触发频率未知，见 `docs/unverified.md`。
