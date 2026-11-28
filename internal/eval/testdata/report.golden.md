# 路由策略对比报告

> **mock provider 结果，只证明工程行为，不代表回答质量。**

- 生成时间：2026-11-27T12:00:00Z
- 数据集：2 条合成请求 × 2 种策略
- 评测 grant：`g-eval`，模型范围：`mockllm/cheap-mini`、`mockllm/std-plus`、`mockllm/strong-pro`

## 汇总

| 策略 | 准入 / 拒绝 / 错误 | 成功 | fallback 请求 | 能力下限 | 总费用 | usage 未知 | 网关延迟 p50 / p95 | 客户端延迟 p50 / p95 | 与合成标签一致 | 约束违规 | 追踪不一致 |
|---|---|---|---|---|---|---|---|---|---|---|---|
| fixed_cheap | 1 / 1 / 0 | 1 | 0 | 1 | $0.000008 | 0 | 4 / 4 ms | 12 / 12 ms | 1/2（50%） | 0 | 0 |
| jev | 2 / 0 / 0 | 2 | 1 | 0 | $0.000098 | 0 | 20 / 20 ms | 30 / 30 ms | 2/2（100%） | 1 | 0 |

## 各策略明细

### fixed_cheap

- 实际服务模型分布：mockllm/cheap-mini ×1
- 路由来源：fixed ×1
- 拒绝原因：budget_insufficient ×1

### jev

- 实际服务模型分布：mockllm/cheap-mini ×2
- 路由来源：jev ×1，static_fallback ×1
- 拒绝原因：—

## 约束违规（独立观察）

| 策略 | 数据项 | 请求 | 规则 | 说明 |
|---|---|---|---|---|
| jev | tools | `r4` | capability | 需要工具调用的请求被发送到不支持工具的 mockllm/cheap-mini |

## 追踪一致性（次要检查）

无（0 条）。

## 说明

- 约束违规以独立观察为准：mockllm 按 jev_request_id 记录的实际收到的模型，对照 grant 范围、能力、fallback 价格与账本预留；对追踪的 KTD7 复核只作一致性检查（与路由器同源）。
- “与合成标签一致”比较的是期望档位与数据集的合成档位标签。static 规则与 Jev mock 使用同一类关键词启发式，标签也由人工按相近直觉给出，存在循环，不能说明真实 Jev 的分类质量。
- fixed_cheap / fixed_strong 的期望档位恒定，其一致率只反映数据集的档位分布。
- “能力下限”列是期望档位及以下没有可服务的模型、被提到范围内可服务的最低档位的请求数（policy.capability_floor），包含提升后又因预算被拒绝的请求；“与合成标签一致”仍按路由策略的原始期望档位计算，fixed_cheap 的费用包含这部分升档。
- 费用来自账本（模型注册表价格 × mockllm 回报的 usage）；mockllm 的 token 数是确定性的合成值。
- 延迟是本机回环上的工程延迟（网关测得的 latency_ms 与客户端测得的往返时间），不代表真实 provider。
