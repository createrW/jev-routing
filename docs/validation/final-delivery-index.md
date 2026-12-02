# Jev Routing v0.4 交付总索引（Final Delivery Index）

- **交付分支**：`feat/jev-gateway-mvp`（最终快进合并至 `main`）
- **交付范围**：面向少用户的 BYOK 模型路由网关（Bearer Token 鉴权、Anthropic 官方与 OpenAI 兼容自部署 BYOK、显式选模与 Jev 自动路由、SSE 流式与双路径主动取消、账本与对账零漂移、工程压测与四层算法/消融评测、本地与容器持久化及 GitHub CI）。

---

## 1. 一键复现与常用命令入口

| 用途 | 命令（统一剥离宿主外部真实 API Key） | 预期输出/产物 |
|---|---|---|
| 全量单测与集成测试（`go vet` + `-race` + 集成 + 控制台 103 项单测） | `env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/test.sh` | 零失败、零 skip 退出码 `0` |
| 构建发行二进制 | `env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/build.sh` | `./bin/{jevgw,jevctl,mockllm,jevbench}` |
| 3 分钟 BYOK 端到端演示 | `env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/byok-demo.sh` | 7 步全闭环 + 跨用户 404 + 取消 + `drifts=0` |
| 本地在线备份恢复演练 | `env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/backup-restore-drill.sh` | 0600 快照、新目录重启、掩码与轨迹可读、`drifts=0` |
| BYOK 闭环工程压测（并发 1/5/10、Open-Loop、取消回收） | `env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./bin/jevctl bench -target byok -rounds 3 -samples 40 -warmup 5 -concurrency 1,5,10 -rps 30 -rps-duration 4s -cancel-n 10 -ttft-ms 10 -stream-interval-ms 3 -out eval/out/bench-byok` | `eval/out/bench-byok/eng_report.{json,md}` + `stream_cancel_passed=true` |
| 四层算法评测与三项单因素消融（离线 Mock / 真实 Jev 重放） | `env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./bin/jevctl algo-eval -classifier real-replay -split test -out eval/out/algo-real-test`（可选 `-classifier mock`） | `eval/out/algo-real-test/algo_report.{json,md}`（基于真实 `jev-1.14.0` 210 题基准） |
| Docker Compose 本地持久化全链路验收 | `./scripts/devenv/docker-env.sh up && ./scripts/devenv/docker-env.sh run env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY JEV_COMPOSE_PROJECT=jev-byok-verify JEV_DOCKER_E2E_PORT=18880 ./scripts/dev/docker-e2e.sh` | 容器非 root 运行、重启持久、`drifts=0`、4s 优雅停机 |
| 真实外部模型与 Jev 受控联调模板（YAML 驱动，默认拦截消费） | `cp config/real-verify.example.yaml config/real-verify.local.yaml && chmod 600 config/real-verify.local.yaml && ./scripts/dev/real-verify.sh` | **外部真实验收已实测通过**（见 `docs/validation/real-external-verification.md`） |

---

## 2. 核心设计、研究与验证文档

| 类别 | 文档路径 | 关键内容 |
|---|---|---|
| 中英文项目主页与简历弹药库 | [`README.md`](../../README.md) / [`README.zh-CN.md`](../../README.zh-CN.md) / [`resources.md`](../../resources.md) | 英文主门面（北美行业规范）+ 简体中文工程版（国内大厂 AI Infra 规范）+ 简历 Bullet 与 VO 深挖问答 |
| 英文架构与评测报告 | [`docs/en/architecture-and-byok.md`](../en/architecture-and-byok.md) / [`docs/en/benchmarks-and-eval.md`](../en/benchmarks-and-eval.md) | English BYOK Architecture (3 Mermaid diagrams) & Benchmark / Real-Jev Ablation Report |
| 主计划与验收表 | [`docs/plans/2026-12-01-004-feat-byok-model-routing-plan.md`](../plans/2026-12-01-004-feat-byok-model-routing-plan.md) | 预检事实、7 项历史线索源码核验、起止评分（38→97/100）、全部验收勾选与归档证据 |
| 真实外部联调报告 | [`docs/validation/real-external-verification.md`](real-external-verification.md) | Anthropic Sonnet/Opus + SSE、自部署 `deepseek-v4-1-flash-261017`、真实 `jev-1.14.0` 双题 `auto` 与 `drifts=0` 实测 |
| BYOK 架构与时序 | [`docs/design/byok-architecture.md`](../design/byok-architecture.md) | 系统边界、Mermaid 流程图/时序图/状态机、SSE 取消与未知成本链路 |
| 专题调研 | [`docs/research/2026-12-01-jev-and-routing-eval-research.md`](../research/2026-12-01-jev-and-routing-eval-research.md) | Jev `confidence` 数学证明、Anthropic 定价规格、公开数据集调研、6 家免费云平台限制与最小适配路径 |
| 工程压测报告 | [`docs/validation/engineering-benchmark.md`](engineering-benchmark.md) | 并发 1/5/10（120 正式样本/细胞）、30 RPS Open-Loop、10 并发流取消 `in_flight=0/held=0/drifts=0` |
| 算法与消融报告 | [`docs/validation/algorithm-and-ablation-eval.md`](algorithm-and-ablation-eval.md) | A/B/C/D 四层评测、Mock vs 真实 `jev-1.14.0`（`test` 81.3% Acc）、5 基线对照与三项单因素消融实测 |
| 独立只读 Review | [`docs/validation/independent-code-review.md`](independent-code-review.md) | 2 项 High 与 4 项 Medium 问题定位、修复回归与复测闭环 |
| 真实页面截图 | [`docs/img/byok-connections.png`](../img/byok-connections.png) / [`docs/img/byok-playground.png`](../img/byok-playground.png) / [`docs/img/byok-trace-detail.png`](../img/byok-trace-detail.png) | 浏览器实测截图（掩码显示、未知单价不填 `$0`、SSE 流式与分阶段耗时） |
| 简历证据卡片 | [`docs/validation/resume_shine.md`](resume_shine.md) | 基于真实仓库实测数字的 STAR/XYZZ 证据条目与反夸大自检 |
| 未验证与已知限制 | [`docs/unverified.md`](../unverified.md) | 明确区分本机可复现成果与仍待外部凭据/平台实测项 |

---

## 3. 核心源码模块索引

| 模块 | 职责说明 |
|---|---|
| `internal/store/migrations/0006_byok_connections.sql` | BYOK 连接表 `user_connections`、静态/动态 token 撤销表、`grants` 支持 `kind='byok'` 与可空 `department_id`、`cost_unknown`/`stage_timings_json` 字段 |
| `internal/ssrf/ssrf.go` | URL 静态校验、禁用代理与 HTTP 重定向、`DialContext` DNS 解析后全 IP 检查并直连校验后字面量 IP（防 DNS 重绑定与元数据 SSRF） |
| `internal/byok/{crypto,service,request,tracker,adapters,gateway}.go` | AEAD + HKDF 加密与短密钥掩码、连接 CRUD、请求规范化、并发槽位与取消注册、Anthropic/OpenAI 适配（拒绝订阅 cookie/session、流式中断不盲目重试）、`byok.Gateway` |
| `internal/controlplane/{auth,connections,tokens_admin,cancel,traces,me,admin}.go` | Bearer token 鉴权与撤销核验、BYOK 管理与用量聚合、`ai_admin` token 权限防提权隔离、请求详情范围与本人自查、主动取消联动 |
| `internal/reconcile/reconciler.go` & `internal/ledger/reconcile.go` | 分批扫尽游标、provisional FIFO 轮转、迟到多 attempt `AllocateRounded` 重算、`syncTrace` 未知成本不填 `$0` 保护 |
| `internal/bench/{cli,byok_gw,loopback_gw,eng_bench,algo_eval}.go` | `jevctl bench` / `jevctl algo-eval` 统一驱动、`builtin_byok` 压测、四层评测、五基线对照与三项单因素消融 |
| `web/console/views/{connections,playground}.js` & `web/console/tests/byok-views.test.mjs` | 模型连接、SSE 在线调用、双路径取消及 103 项纯前端自动化测试 |
| `.github/workflows/ci.yml` | GitHub Actions 自动验证（Node 控制台单测 + `docker build --target test` Linux 测试 + `docker-e2e.sh`） |
