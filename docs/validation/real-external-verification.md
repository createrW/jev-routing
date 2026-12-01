# 真实外部模型与 TypeSafe Jev 受控联调报告

本报告记录在用户明确授权（`authorize_real_spend: true`、`budget_usd: 0.50`）前提下，通过 [`scripts/dev/real-verify.sh`](../../scripts/dev/real-verify.sh) 对真实外部模型连接、SSE 流式响应及真实 TypeSafe Jev（`jev-1.14.0`）路由分流执行的端到端联调证据。

> **安全边界**：联调配置由用户私有填写于 gitignored 的 `config/real-verify.local.yaml`（`0600` 权限）；报告、日志与提交物仅记录脱敏连接 ID、模型 ID、请求 ID、token 用量、延迟与费用，绝不记录任何密钥、Bearer Token 或用户私有端点地址。

---

## 1. 受控闭环实测结果（扩展联调 · 总实耗 `8,972 / 500,000 micro-USD` ≈ `$0.008972`）

复现命令（隔离剥离宿主环境默认密钥）：

```bash
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/real-verify.sh
```

在隔离临时实例（`http://127.0.0.1:18980`，数据目录 `.devenv/run-real-verify`）共执行 `7` 笔受控请求，全部返回 `HTTP 200` 并完成终态结算（`settlement_state=settled`）：

| 序号 | 链路 / 连接目标 | 模型 (`served_model`) | 模式 | 路由来源 (`route_source`) | 输入 / 输出 Tokens | 延迟 / TTFT (ms) | Jev 路由详情 | 请求费用 (`cost_micros`) |
|---:|---|---|---:|---|---:|---:|---|---:|
| 1 | Anthropic 官方（`conn=...f98`） | `claude-sonnet-4-6` | 非流式 | `explicit` | 12 / 4 | 594 / 592 | - | `96µ$` |
| 2 | Anthropic 官方（`conn=...f98`） | `claude-sonnet-4-6` | SSE 流式 | `explicit` | 11 / 5 | 422 / 332 | - | `108µ$` |
| 3 | Anthropic 官方（`conn=...f98`） | `claude-opus-4-6` | 非流式 | `explicit` | 12 / 4 | 1402 / 1401 | - | `480µ$` |
| 4 | 自部署 OpenAI 兼容（`conn=...4a7`） | `deepseek-v4-1-flash-261017` | 非流式 | `explicit` | 35 / 12 | 1245 / 1244 | - | `60µ$` |
| 5 | 自部署 OpenAI 兼容（`conn=...4a7`） | `deepseek-v4-1-flash-261017` | SSE 流式 | `explicit` | 34 / 14 | 918 / 643 | - | `59µ$` |
| 6 | 真实 Jev `auto`（简单中文问答） | `deepseek-v4-1-flash-261017` | 非流式 | **`jev`** | 37 / 73 | 3790 / 3789 | `task_type=simple_qa (p=1.0, cx=0.56)`，`route_ms=150`，`routing_cost=25µ$`，`capability_floor: cheap→std`，`cost_ceiling` 排除 `opus` | `99µ$` |
| 7 | 真实 Jev `auto`（英文数学证明） | **`claude-opus-4-6`** | 非流式 | **`jev`** | 28 / 102 | 3554 / 3553 | `task_type=complex_reasoning (p=1.0, cx=1.62)`，`route_ms=82`，`routing_cost=25µ$`，直接映射 `desired_tier=strong` | `8070µ$` |

- **账本核对结果**：
  `./bin/jevctl ledger verify -db .devenv/run-real-verify/jev.db` 输出：
  `accounts=8 reservations=7 entries=22 drifts=0`
- **首轮用户手动实测参考**：用户首次执行 `./scripts/dev/real-verify.sh` 跑通三步非流式 + 简单问答 `auto -> deepseek-v4-1-flash-261017`（`accounts=8 reservations=3 entries=9 drifts=0`，总计实耗 `254µ$`）。

---

## 2. 真实 TypeSafe Jev（`jev-1.14.0`）210 题全量实测录制与重放基准

- 通过 `./bin/jevctl algo-eval -classifier real-live` 对 `eval/datasets/business_v1.jsonl`（150 条）与 `eval/datasets/ifeval_subset_v1.jsonl`（60 条）共 `210` 条唯一样本发起真实 `POST https://api.typesafe.ai/v1/systemone` 分类调用：
  - 全部 `210 / 210` 样本成功返回符合协议的 `200` JSON 响应（`0` 条超时或解析失败）；
  - 总输入消耗 `123,566 tokens`，总分类路由开销仅 **`5,299 micro-USD`（`~$0.0053`）**；
  - 真实 Jev HTTP 延迟分布：`p50 = 79.3 ms`，`p95 = 137.6 ms`，`max = 168.0 ms`；
  - 原始分类结果（仅含题目 SHA-256 键与 Jev 响应体，无私钥或私有配置）已固化至 [`eval/datasets/jev_real_classifications_v1.json`](../../eval/datasets/jev_real_classifications_v1.json)，任何环境可执行零外网重放：

```bash
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY \
  ./bin/jevctl algo-eval -classifier real-replay -split test -out eval/out/algo-real-test
```

真实分类准确率、6×6 混淆矩阵与三项单因素消融详细数据见 [`docs/validation/algorithm-and-ablation-eval.md`](algorithm-and-ablation-eval.md) 第 5 节。
