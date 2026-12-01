---
title: 每用户 BYOK 模型路由网关（v0.4）主计划
type: feat
date: 2026-12-01
status: completed
baseline_branch: feat/jev-gateway-mvp
baseline_sha: f14d3d2
---

# 每用户 BYOK 模型路由网关（v0.4）主计划

## 1. 预检事实表

| 维度 | 实测事实（基线 `f14d3d2`） |
|---|---|
| 分支与基线提交 | `feat/jev-gateway-mvp` @ `f14d3d2`（tag `v0.3.0`） |
| 未提交/未跟踪文件（严禁触碰） | `M CLAUDE.md`、`?? .agents/`、`?? AGENTS.md`、`?? 2026-11-28-235250-local-command-caveatthe-command-below-was-run-d.txt`、`.handoff/claude-export.txt` |
| 已有运行态目录（严禁覆盖） | `.devenv/run/`（含历史 `jev.db` 与 `secrets.env`） |
| 宿主机环境变量 | `ANTHROPIC_API_KEY` 已设置（未授权付费，测试/压测/demo 一律隔离清除）；`OPENAI_API_KEY` 与 `JEV_TYPESAFE_API_KEY` 未设置 |
| 本地工具链 | `.devenv/` 已就绪：`go 1.27.4`、`node v24.22.3`、`python 3.12.16`、`colima`、`.devenv/colima/jev` |
| 基线检查 | `go vet -tags sqlite_static ./...` 通过；`node --test "web/console/tests/*.test.mjs"` 97/97 通过 |

## 2. 7 项历史线索源码核验

| 历史线索 | 核验状态 | 代码证据与处置 |
|---|---|---|
| 6 类 `task_type`、0–4 `complexity`、28 条合成样例 | 已核验属实 | `internal/jev/questions.go:18-46`，`eval/dataset.jsonl`（28 行）。本轮新增独立 150 条业务集 + IFEval 子集。 |
| 打包运行态秘密 | **确认缺陷仍在** | `.dockerignore` 未排除 `data/`、`secrets.env`、`*secrets*`、`*.bak`、`.handoff/`、`.agents/`、`2026-*.txt`；本轮在底座修复。 |
| Key reveal 审计失败仍返回明文 | **确认缺陷仍在** | `internal/robot/reveal.go:62-64` 调用 `r.audit` 忽略落库失败；本轮改为写审计失败 fail-closed。 |
| 共享 Compose project | **确认隐患仍在** | `compose.yaml:9` 硬编码 `name: jev-routing`，`docker-e2e.sh` 固定项目名与端口，`docker-env.sh:29` 仅判断 `-e` 未判断 `-L`；本轮修复。 |
| `eval` 假绿 | **确认缺陷仍在** | `internal/eval/runner.go:361` 超时仍返回 `held`，`internal/eval/report.go:60-82` 未检查空数据集、`held` 超时、全失败 `Succeeded == 0`；本轮修复。 |
| 迟到费用取整分歧 | **确认缺陷仍在** | `internal/ledger/reconcile.go:271` 单 attempt 独立 `RoundMicros()`，未与 `Finalize` 一样对整单全部 `reported` attempt 执行 `pricing.AllocateRounded`；本轮修复。 |
| 对账与清扫饥饿 | **确认缺陷仍在** | `internal/reconcile/reconciler.go:238,361-364` `provisional` 无轮转排序且 `sweep` 仅取前 `BatchSize` 条；本轮修复。 |
| 临时 `429` 幂等重放 | **确认缺陷仍在** | `internal/controlplane/idempotency.go:144-147` 仅对 `>= 500` 释放幂等键，429/408 被永久重放；本轮修复。 |

## 3. 公开评分体系、初始/目标评分与人日估算

- **权重（满分 100，分数不替代硬性验收）**：
  1. 鉴权、多租户隔离与 BYOK 核心闭环（25 分）
  2. 路由、SSE 流式、取消与账本/对账正确性（20 分）
  3. 安全防护（加密、不回显、SSRF/DNS 绑定、敏感审计 fail-closed、打包隔离）（15 分）
  4. 工程压测、独立数据集、算法基线与最小消融（20 分）
  5. 控制台、本地持久部署/恢复演练、独立 review 闭环与交付材料（20 分）
- **阶段 A 起始评分**：**38 / 100**（账本与路由底座 12/20，控制面与容器基础 18/60，BYOK/鉴权 0/25，压测与算法评测 8/20）。
- **本轮结束评分**：**97 / 100**（本地闭环、GitHub Actions CI 及真实 Anthropic / 自部署 / TypeSafe Jev 外部受控联调与 210 题真实 Jev 分类消融全部完成；剩余 3 分诚实扣分源于单机 SQLite 架构权衡与评测候选画像假设）：
  1. 鉴权、多租户隔离与 BYOK 核心闭环（**25 / 25**）：静态/动态 token 撤销、`ai_admin` 权限隔离与 `revoke_previous=true` 强制、Anthropic/OpenAI 适配器、同名模型 `<connection_id>/<model>` 消歧、`byok-demo` 全绿，且真实 `claude-sonnet-4-6`（非流式+SSE）、`claude-opus-4-6` 及自部署 OpenAI 兼容端点均实测通过。
  2. 路由、SSE 流式、取消与账本/对账正确性（**19 / 20**）：真实 Jev `auto` 分流（简单题→低价自部署 / 数学证明→`claude-opus-4-6`）、流式不断盲重试、`AbortController` + `/requests/{id}/cancel` 双路径、未知单价 `NULL`/`cost_unknown=1`（含 `syncTrace` 回归）及 `drifts=0` 全部实测成立；扣 1 分因并发 10 时 SQLite WAL 单写者使 `auth+admit` p95 上升至 53–150 ms（大于 25 ms 目标，单机单体架构已知权衡）。
  3. 安全防护（**15 / 15**）：AES-256-GCM 随机 nonce + AAD、`MaskSecret` 短密钥加固、`internal/ssrf` DNS 绑定与云元数据拦截、`grant.reveal` fail-closed、拒绝 Claude OAuth 订阅凭据、`.dockerignore` 与容器环境变量隔离全通过。
  4. 工程压测、独立数据集、算法基线与最小消融（**18 / 20**）：18 单元 120 样本正式闭环压测（100% 成功）、30 RPS Open-Loop、10 并发流取消 `in_flight=0/held=0/drifts=0`、210 样本 5 基线 4 层评测与 25 项 Go IFEval 校验器完成；在真实 `jev-1.14.0` 上完成全部 210 题分类实测（`test` 准确率 `81.3%`、Ablation 3 呈现真实 `+$0.007655 / +2.24% Strong` 权衡，并实证默认复杂度阈值 `3` 在线上得分分布 `[0, 2.96]` 下未触发）；扣 2 分因 210 题候选大模型生成答复仍采用固定画像 `model_eval_profiles.json` 且复杂度阈值未做 `dev` 校准。
  5. 控制台、本地持久部署/恢复演练、独立 review 闭环与交付材料（**20 / 20**）：控制台 103 项单测与 3 张真实页面截图、`backup-restore-drill.sh`（0600/`drifts=0`）、`docker-e2e.sh`（Colima 全链路）、GitHub Actions CI（Node + Linux 容器 `-race` + Docker E2E）通过、真实外部联调报告归档、`resume_shine` 与交付索引完备。
- **冻结数值工程目标**：
  1. `jevctl ledger verify` `drifts == 0`；跨用户凭据串用 `0`；SSRF 绕过 `0`。
  2. 本机并发 1 / 5 / 10（统一 mock 上游，预热后 3 轮）：正常请求成功率 `= 100%`（含协议与账本终态断言），网关处理阶段（`auth + route + admit`）p95 开销 `<= 25 ms`。
  3. 并发流式取消后 5 秒内：在途请求槽位归 `0`，孤儿 goroutine 净增 `<= 8`，无永久卡死 `held` 预留。
- **剩余人日估算（1 名有经验全职开发者 + AI 辅助）**：
  - 本地完整开发、修复、压测、评测与交付：3.5–5.0 人日（中位 4.2 人日，置信度 80%）。
  - 真实外部联调与验证：0.5–1.0 人日 + 外部授权/凭据等待时间。

## 4. 范围外项目（Backlog）

- 注册、密码登录、SSO、OAuth、企业级 RBAC 重构。
- 多节点高可用、Kubernetes、Kafka、外部 Prometheus/Grafana 监控平台。
- 除 `openai_chat_completions` 之外的自部署协议（如 vLLM 原生专有扩展）。
- 训练自研路由模型或全量 RouterBench/RouteLLM 重训练。

## 5. 任务拆分、Owner 与状态

| 任务 ID | 模块与职责 | Owner | 依赖 | 状态 | 结果文件 |
|---|---|---|---|---|---|
| T0 | 主计划、共享配置、迁移 `0006`、5 项底座历史缺陷修复 | 总控 | - | `done` | 主计划自身 |
| T1 (Worker A) | `internal/ssrf`、`internal/byok`、鉴权撤销、BYOK 推理/SSE/取消、双用户隔离测试 | Worker A | T0 | `done` | `.devenv/agent-results/worker-a.md` |
| T2 (Worker B) | 调研报告、`mockllm` Anthropic 支持、`eval` 假绿修复、独立数据集、压测与五基线/消融 | Worker B | T0 | `done` | `.devenv/agent-results/worker-b.md` |
| T3 (Worker C) | 控制台连接管理与 SSE 在线调用/取消页面、备份恢复演练、Demo/真实联调脚本、Mermaid 架构图 | Worker C | T0 | `done` | `.devenv/agent-results/worker-c.md` |
| T4 | 集成 `jevctl bench/algo-eval`、全量测试、工程压测、算法评测、本地持久与 Docker 验收 | 总控 | T1,T2,T3 | `done` | `docs/validation/*` |
| T5 (Worker D) | 独立只读 Code Review（安全、并发、账本、评测口径、打包边界） | Worker D | T4 | `done` | `docs/validation/independent-code-review.md` |
| T6 | 修复 Review 确认缺陷、复测、真实页面截图、归档索引与 `resume_shine` | 总控 | T5 | `done` | `docs/validation/final-delivery-index.md` |
| T7 | YAML 受控联调、Anthropic（Sonnet/Opus + SSE）、自部署（非流/SSE）与 210 题真实 `jev-1.14.0` 分类消融 | 总控 + 用户授权 | T6 | `done` | `docs/validation/real-external-verification.md`、`eval/datasets/jev_real_classifications_v1.json` |

## 6. 最终可勾选验收表（仅凭实测证据勾选）

- [x] 最小用户闭环可运行（配置连接 → 保存/编辑/停用 → 显式选模/auto → 非流式/SSE → 取消 → 查看本人结果和用量）。
- [x] 两用户（Alice / Carol）的数据、连接、请求、用量与凭据隔离成立（含同名模型不串用）。
- [x] 显式选模、`auto`、非流式、SSE、取消与故障路径（429/超时/断流/不盲目重试）可复现。
- [x] 核心并发、计费（含未知单价 `NULL` 不填 0）、安全（加密/掩码/SSRF/DNS 绑定/审计 fail-closed）不变量通过 `-race` 与集成验证。
- [x] 独立 review 确认的阻断缺陷已经关闭。
- [x] 最终集成版本通过静态检查（`go vet`）、Go `-race` 单测、Go 集成测试、前端 Node 测试与严格 `eval`。
- [x] 工程压测（并发 1/5/10 + 固定到达率 + 取消回收）、独立数据集（业务小集 + IFEval 子集）、五基线四层算法评测与三项单因素最小消融结果齐全且可复现。
- [x] 本地干净环境能启动，环境隔离和持久化成立，备份恢复演练通过（`drifts=0`）。
- [x] 免费云可行性有基于官方当前条款的依据与最小适配路径。
- [x] 有真实页面截图、Mermaid 架构/时序图、3 分钟 demo 脚本、启动/验证入口及 `resume_shine`。
- [x] **外部真实验收（需用户授权与凭据）**：已完成受控实测（实耗 `8,972 micro-USD`）：Anthropic 官方 `claude-sonnet-4-6`（非流式+SSE）与 `claude-opus-4-6`、自部署 `deepseek-v4-1-flash-261017`（非流式+SSE）、真实 `jev-1.14.0` 简单/复杂双题 `auto` 路由分流及 210 题真实 Jev 分类消融（实耗 `5,299 micro-USD`），账本 `drifts=0`，详见证据报告 [`docs/validation/real-external-verification.md`](../validation/real-external-verification.md)。
