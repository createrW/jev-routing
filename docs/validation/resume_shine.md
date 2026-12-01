# 简历亮点与证据卡（Jev Routing v0.4 · BYOK 模型路由网关）

> 严格声明：本文件所有指标均对应本仓库当前可执行命令与实测报告；涉及真实云厂商 API（Anthropic 官方、`JEV_TYPESAFE_API_KEY`）与公网部署的效果一律标注**“待测”**，绝不使用 mock 数据充当真实线上生成质量。

---

## 核心亮点条目（可直接用于简历与面试深挖）

1. **高可靠 BYOK 多租户模型网关与流式全双工控制（Go + fasthttp + SQLite WAL）**
   - **背景与做法**：在模块化单体内实现每用户 Bearer Token 鉴权 + 撤销表核验与按连接 ID（`<connection_id>/<model>`）多租户隔离，支持 Anthropic Messages 与 OpenAI Chat Completions 双协议适配；加密存储用户密钥（AES-256-GCM + `principal_id|connection_id|kind` AAD 绑定 + `JEV_BYOK_MASTER_KEY` / HKDF-SHA256 派生），前端/列表仅返回掩码且拦截 Claude 订阅 cookie/session 凭据混用。
   - **防滥用与故障边界**：自研 `internal/ssrf`（静态禁用非公网 + `DialContext` 解析全 IP 校验并直连字面量 IP 防 DNS 重绑定 + 禁用重定向与代理）；SSE 流式响应在输出首字节或触发取消后严格标记 `Retryable=false`，并联动 `AbortController.abort()` + `POST /jev/api/v1/requests/{id}/cancel` 双路径中止上游。
   - **实测证据**：在本地 BYOK 闭环压测（`./bin/jevctl bench -target byok`）`18` 个单元合计 `2,160` 条闭环请求与 `30 req/s`（`120` 条）Open-Loop 压测中实现 **100.0% 协议终态成功**；`router` 路由决策仅引入 **0.28–0.58 ms p50** 开销，10 并发流式同步取消后 5 秒内 `in_flight=0`、账本卡死 `held=0`、`jevctl ledger verify` **`drifts=0`**。
   - **复现与证据**：[`docs/validation/engineering-benchmark.md`](engineering-benchmark.md)、[`scripts/dev/byok-demo.sh`](../../scripts/dev/byok-demo.sh)、[`internal/ssrf/ssrf_test.go`](../../internal/ssrf/ssrf_test.go)。

2. **强一致财务级预留/结算账本与自愈对账引擎**
   - **背景与做法**：重构请求级原子冻结与 attempt 级分账，覆盖“崩溃无日志→StartupSweep”、“宽限期临时结算→Provisional”、“迟到 usage 整单按 `AllocateRounded` 重算防止取整分歧”，显式支持未配置单价模型（`pricing_known=0`、`attempts.cost_micros=NULL`、`request_traces.cost_unknown=1`），并在对账同步、`byok-demo` 与控制台全链路禁止将未知成本显示为 `$0`。
   - **安全与高并发修复**：修复 `grant.reveal` 写审计失败未阻断、`ai_admin` 越权操作高权限账号 token（限制仅 `roleAdmin` 或非特权目标强制 `revoke_previous=true`）、临时 `429/408` 错误缓存幂等键、以及批处理游标与 `provisional` FIFO 轮转防对账饥饿。
   - **实测证据**：`backup-restore-drill.sh` 在线一致性快照（`0600`）跨目录恢复与 `docker-e2e.sh` 重启验收均保持账本 **`drifts=0`**；Go `-race` 与非竞态集成测试全绿。
   - **复现与证据**：[`internal/ledger/reconcile_test.go`](../../internal/ledger/reconcile_test.go)、[`internal/reconcile/reconciler_test.go`](../../internal/reconcile/reconciler_test.go)、[`scripts/dev/backup-restore-drill.sh`](../../scripts/dev/backup-restore-drill.sh)。

3. **四层可复现路由评测体系与 25 项 Go 原生 IFEval 确定性校验器**
   - **背景与做法**：调研 TypeSafe Jev `confidence` 原语后指出固定 $K$ 下其为最大概率线性折叠且分类概率不等价于模型能力；构建隔离纯函数业务校验器 + 原生 Go 实现 **25 类 IFEval 格式约束规则**，在 `210` 条中英混合数据集（含 `204` 条同池公平子集、`dev=70` / `test=140` 切分）对比 `fixed_self_hosted`、`fixed_sonnet`、`fixed_opus`、`static` 与 `jev` 五大基线，同时将 `$0.042/MTok` Jev 调用费计入成本、自部署未知单价保持 `unknown`。
   - **实测证据（离线 mock/画像评测，`test` 锁定集 134 条）**：`jev`（MockClassifier）相比 `static` 规则将任务正确率从 `79.1%` 提升至 **`83.6%`**（JSON 合规率 `85.7% -> 100.0%`、IFEval `67.5% -> 75.0%`），总费用较全量 `claude-sonnet-4-6`（`94.0%` / `\$0.1171`）降低 **`58.8%`**（`\$0.0482`），较 `claude-opus-4-6`（`98.5%` / `\$0.1962`）降低 **`75.4%`**；如实披露 3 项单因素消融中第 2/3 项在离线启发式下呈 `+0.00%` 并附注入回归测试验证开关生效。
   - **复现与证据**：[`docs/validation/algorithm-and-ablation-eval.md`](algorithm-and-ablation-eval.md)、[`internal/eval/ifeval.go`](../../internal/eval/ifeval.go)、[`docs/research/2026-12-01-jev-and-routing-eval-research.md`](../research/2026-12-01-jev-and-routing-eval-research.md)。

---

## 面试常见问题与诚实口径（严防夸大）

| 面试追问 | 诚实回答口径 | 当前状态 |
|---|---|---|
| “真实调用过 Claude Sonnet/Opus 4.6 或真实 Jev API 吗？” | **待测**：未在未授权前提下消耗真实付费 API；均以 `mockllm` / `MockClassifier` 完成协议、取消、账本与回退验证，已备好预算上限锁定的 `scripts/dev/real-verify.sh` 等待凭据联调。 | **待测** |
| “为什么不用微服务或免费云部署演示？” | 调研 6 家免费云后发现无免费无休眠持久化 SQLite 方案，且云网关无法直连用户本机 `localhost`；因此选择单进程 SQLite WAL 保障强一致账本，本地 Docker Compose 为主力路径，同时给出基于 R2/Bucket 快照同步的最小云适配方案。 | 已调研并交付本地容器化 |
| “单机 SQLite 在高并发下写瓶颈如何应对？” | 工程压测实测并发 10 时单写者锁使 `auth`/`admit` 尾延迟升至 `15–150 ms`（`route` 仅 `0.28–0.58 ms`）；当前阶段面向少量团队用户足够且换取了零外部依赖与财务零漂移，后续可通过读写分离或迁移至 PostgreSQL 扩展。 | **已实测定位瓶颈** |
