---
title: Enterprise LLM Gateway with Jev Routing - Plan
type: feat
date: 2026-11-27
status: completed
artifact_contract: spec-unified-plan/v1
artifact_readiness: implementation-ready
product_contract_source: spec-plan-bootstrap
execution: code
deepened: 2026-11-27
---

# Enterprise LLM Gateway with Jev Routing - Plan

## Goal Capsule

- **目标**：工程师在本机走通一条闭环：申请 → 经理审批 → 机器人签发受限 Key → 调用模型（含 Jev 路由）→ 运维撤销/排障 → 管理层查看部门成本。每个请求的路由原因、目标模型、fallback、耗时和费用都能在控制台追到；并发下预算不超支；断连和 usage 未知时留有可审计的对账记录。
- **保持不变**：员工永远拿不到供应商主密钥；员工的对话内容不落盘；Bifrost 上游代码一行不改，固定在 `transports/v2.6.0` = commit `172617bb045c6f43d697843c115e64f0155ed143`。
- **推荐方案**：自建 wrapper 进程 `jevgw`，以 Go 依赖方式嵌入 Bifrost 的 HTTP server，加上我们的进程内插件和 `/jev` 控制面，业务与账本放独立 SQLite；Jev 作为类型化分类器接入，模型选择与约束过滤在我们的代码里完成（选型依据见 `docs/research/2026-11-27-gateway-base-pov.md`）。
- **评审焦点**：KTD3（钩子角色与咽喉点）、KTD5（准入定义与预留公式）、KTD6（attempt 级结算、终态矩阵与对账）、KTD7（路由决策顺序与禁止升级）、KTD8（Jev 语义与外发控制）、KTD21（规范化请求与控制头）。
- **验收方式**：先达成里程碑 L1（第一个闭环）：`scripts/dev/e2e.sh` 跑通申请 → 批准 → 领取 → 流式调用 → 撤销 → 调用被拒 → 部门成本，并以 `jevctl ledger verify` 零漂移收尾；随后的加固阶段补齐 AE1–AE12 的全部自动化测试、三个崩溃窗口与四策略对比报告（约束违规为 0）。U4 先产出 Bifrost 钩子语义表，后续单元以它为准；进程内集成测试使用真实 Bifrost 与 mock provider。
- **最大风险**：Bifrost 作为依赖时 wrapper 的构建与钩子语义目前只经过静态阅读。U4 的钩子探针是第一个验证点，U10、U17、U18 在探针结论记录之前不开工；若结论与计划矛盾，停下请示用户，只有用户批准后才允许按 POV 的反转条件做约 3 处范围受限的 in-tree 补丁，并记录为偏差。真实 Jev 与真实 provider 没有凭证，只做到接口与 mock，明确列为未验证。
- **停止条件**：U4 在 `.devenv` 内无法构建或启动；钩子探针推翻 KTD3（任何上游补丁都需用户先批准）；或任何步骤需要在 `.devenv` 之外安装软件。三种情况都停下并请示用户。
- **执行画像与收尾**：`spec-work` 按 Sequencing 执行：先完成 L1 闭环，再进入加固阶段；提交与推送需要用户另行授权；收尾由 `spec-code-review` 与 `spec-compound` 负责。

---

## Product Contract

### Summary

在 Bifrost 之上构建一个单机本地 MVP：复用其 provider 适配、虚拟 Key、日志、预算与控制台，新增申请/审批/机器人签发、可替换的 Jev 路由适配器、幂等的预留/结算账本与对账，以及展示路由原因、目标模型、fallback、耗时和费用的控制台。
真实 Jev 与真实 provider 只交付接口与配置模板，mock 结果只证明工程行为。

### Problem Frame

企业内部直接分发供应商主密钥会让凭证、用量和费用失控：没人知道谁用了哪个模型、花了多少钱，泄露后也无法单独撤销。
团队需要一个受限服务账号（机器人）按审批结果签发带有效期、模型范围和预算的 Key，并在每次调用时强制这些约束。
同时，很多请求不需要最强模型；借助外部决策模型 Jev 对输入分类，可以把简单请求路由到便宜模型，但不能因此绕过权限、预算和能力约束，也不能把分类置信度误当成廉价模型答对的概率。
现成网关 Bifrost 已经提供虚拟 Key、预算、日志和控制台，但缺少审批流程、预留式的并发预算准入、未知 usage 的对账，以及带约束的 Jev 路由。

### Actors

- A1. 工程师（申请人）：提交申请，领取 Key，用 OpenAI 兼容客户端调用模型。
- A2. 部门经理（审批人）：审批或拒绝本部门的申请，只读查看本部门请求的元数据。
- A3. 机器人：受限服务账号，程序化持有 Bifrost 管理凭证，负责签发、停用 Key。
- A4. 运维：撤销 Key、排查请求、处理对账项。
- A5. 管理层/财务：查看部门成本汇总。
- A6. Jev：外部决策 API（docs.typesafe.ai），只对输入做分类。
- A7. LLM provider：本地为 mock，真实 provider 只交付接口。

### Key Flows

- F1. 申请与审批
  - **Trigger:** 工程师提交模型范围、预算、有效期和理由。
  - **Actors:** A1, A2, A3
  - **Steps:** 申请进入待审批；同部门经理批准；机器人签发 Key（幂等）。
  - **Outcome:** grant 处于 active，工程师可一次性领取 Key。
  - **Covered by:** R2, R4, R5
- F2. 调用模型
  - **Trigger:** 工程师用 Key 调用 chat completions（`model` 为 `auto` 或显式模型）。
  - **Actors:** A1, A6, A7
  - **Steps:** 网关校验 Key 与请求；路由决策（Jev 或静态规则）；过滤候选；原子预留；转发；按 attempt 收集证据；统一结算。
  - **Outcome:** 返回模型输出；请求在控制台可追踪。
  - **Covered by:** R3, R8–R17
- F3. 撤销与排障
  - **Trigger:** 运维撤销 Key 或排查异常请求。
  - **Actors:** A4, A3
  - **Steps:** 撤销立即对新请求生效；机器人停用对应 VK；运维查看请求追踪与 Bifrost 日志。
  - **Outcome:** 被撤销的 Key 无法再调用；问题请求可定位。
  - **Covered by:** R3, R6, R18
- F4. 部门成本
  - **Trigger:** 管理层查看某段时间的成本。
  - **Actors:** A5
  - **Steps:** 按部门、模型、grant 汇总账本分录，区分已结算、临时结算、调整、超支与在途冻结。
  - **Outcome:** 看到部门成本及其中的估算部分。
  - **Covered by:** R7
- F5. 未知 usage 对账
  - **Trigger:** 断连、中途错误、超时或上游未返回 usage。
  - **Actors:** A4
  - **Steps:** 预留保持冻结并记录对账项；宽限期后临时结算；迟到的实际 usage 自动校正；运维接受或调整。
  - **Outcome:** 每笔不确定费用都有记录和处理结论。
  - **Covered by:** R15, R16

### Requirements

**凭证与生命周期**

- R1. 数据模型、API 与控制台明确区分三个概念：API Key 是凭证，模型 tokens 是用量，budget 是费用上限。
- R2. 员工永远拿不到供应商主密钥，只拿到机器人签发的受限 Key；该 Key 绑定已批准的模型范围、有效期和预算。
- R3. 过期、已撤销或越权（模型/端点超出范围）的 Key 在调用任何 provider 之前被拒绝。

**申请、审批与签发**

- R4. 工程师申请权限与额度，同部门经理批准或拒绝；重复审批不产生额外效果。
- R5. 批准后机器人幂等签发 Key：重试不会产生第二个凭证。
- R6. 运维可以撤销 Key，撤销对新请求立即生效；运维可以排查请求。
- R7. 管理层可以查看部门成本。

**路由与 Jev**

- R8. 依据当前 docs.typesafe.ai 文档实现可替换的 Jev 适配器，支持 mock、超时与错误注入。
- R9. 每个目标模型和每个 fallback 都满足权限、预算与能力约束。
- R10. 预算不足时不得默认升级到更贵的模型。
- R11. Jev 的意图置信度或概率不得被当作廉价模型答对的概率。
- R12. Jev 超时或出错时的回退路由不得绕过约束。

**预算、预留与结算**

- R13. 底座若有预留/结算则复用；Bifrost 没有，因此新增 request/attempt 标识与幂等账本。
- R14. 并发预算准入符合书面定义（见 KTD5）。
- R15. 重复结算不产生额外效果。
- R16. 断连不按“只收输入费用”处理，也不无条件释放全部预留；未知 usage 有记录和对账策略。

**流式**

- R17. 已经输出部分流之后，不得切换模型重复输出。

**控制台与追踪**

- R18. 控制台展示每个请求的路由原因、目标模型、fallback、耗时与费用，并能从前端追到对应请求（包括 Bifrost 自身日志）；排障依赖元数据，不依赖对话内容。

**评测**

- R19. 分别比较固定便宜模型、固定强模型、静态规则与 Jev 路由；mock 结果只证明工程行为，并明确标注不是质量评测。

**交付与约束**

- R20. 第一阶段跑通底座原有鉴权、mock provider、流式请求、usage 与控制台。
- R21. 交付可运行代码、迁移、测试、启动文档、设计取舍与贡献边界说明。
- R22. 缺少真实凭证时，mock 与真实调用接口都完成，未验证部分逐项列明。
- R23. 不新增 Java 控制面、Kafka 或多地域架构；所有安装与构建都在项目隔离环境 `.devenv` 内进行。
- R24. 选定底座并固定 commit，复用其控制台、provider 适配、虚拟 Key、日志与预算能力。

### Acceptance Examples

- AE1. 过期 Key
  - **Covers:** R3
  - **Given:** grant 处于 active，但 `expires_at` 已过。
  - **When:** 工程师调用 chat completions。
  - **Then:** 请求被拒绝（`key_expired`），不创建预留，mock provider 收到 0 次调用。
- AE2. 撤销优先于残留 VK
  - **Covers:** R3, R6
  - **Given:** grant 已撤销，但 Bifrost 中的 VK 停用调用暂时失败、仍为 active。
  - **When:** 用该 Key 调用。
  - **Then:** 网关按 grant 状态立即拒绝（`key_revoked`）。
- AE3. 越权模型
  - **Covers:** R3, R9
  - **Given:** grant 只覆盖 cheap 与 std 档模型。
  - **When:** 客户端显式请求 strong 模型；或请求 `auto` 且 Jev 建议 strong 档。
  - **Then:** 显式请求被拒绝（`model_not_permitted`）；`auto` 只在范围内选择（std），并记录原因。
- AE4. 重复审批
  - **Covers:** R4, R5
  - **Given:** 一个待审批申请。
  - **When:** 经理并发提交两次批准。
  - **Then:** 恰好存在一个 grant 和一个 Bifrost VK，两次调用返回同一结果。
- AE5. 并发准入
  - **Covers:** R14
  - **Given:** grant 余量为 10×W，每个请求的最坏成本为 W，且所有请求在准入判定完成前都不会结束。
  - **When:** 30 个请求并发到达。
  - **Then:** 恰好 10 个被准入，20 个返回 `budget_insufficient`；任何时刻已结算 + 冻结 ≤ 上限。
- AE6. 重复结算
  - **Covers:** R15
  - **Given:** 一个已结算的请求。
  - **When:** 结算路径再次执行（例如对账器与实时结算竞争）。
  - **Then:** 账本分录与余额都不变。
- AE7. 预算不足不升级
  - **Covers:** R9, R10
  - **Given:** Jev 建议 strong 档，但剩余预算只够 cheap 模型的最坏成本。
  - **When:** 发起 `auto` 请求。
  - **Then:** 能力满足时使用 cheap 模型并记录 `budget_downgrade`，否则返回 `budget_insufficient`；fallback 列表不含比主模型更贵的模型。
- AE8. Jev 超时回退
  - **Covers:** R12
  - **Given:** Jev mock 被设置为超时。
  - **When:** 发起 `auto` 请求。
  - **Then:** 使用静态规则路由，选中的模型和 fallback 同样满足权限、预算与能力；追踪显示 `route_source=static_fallback`、`reason=jev_timeout`。
- AE9. 流式断连
  - **Covers:** R16
  - **Given:** 一个流式请求已输出部分内容。
  - **When:** 客户端断开连接。
  - **Then:** 预留保持冻结，并生成记录已交付输出估算的对账项；宽限期后临时结算金额 ≥ 输入费用 + 已交付输出费用，剩余部分释放；对账项保持 open，供运维调整。
- AE10. 流式不切换
  - **Covers:** R17
  - **Given:** 一个带已批准 fallback 的流式请求。
  - **When:** 主模型在第一个内容 chunk 之后失败；或在第一个内容 chunk 之前失败。
  - **Then:** 前者不运行 fallback，客户端收到 SSE 错误帧；后者运行已批准的 fallback，且失败的主模型 attempt 不产生费用。
- AE11. 前端追踪
  - **Covers:** R18
  - **Given:** 任意已完成的请求。
  - **When:** 运维在控制台打开该请求。
  - **Then:** 看到路由来源与原因、Jev 原始答案（如有）、目标模型与实际服务模型、fallback 尝试、耗时、费用、预留/结算状态，以及跳转到 Bifrost 日志条目的链接。
- AE12. 四策略对比
  - **Covers:** R19
  - **Given:** 合成数据集与 mock provider。
  - **When:** 运行评测。
  - **Then:** 报告列出四种策略的费用、延迟、fallback、拒绝与约束违规指标，顶部声明结果来自 mock provider，只证明工程行为。

### Success Criteria

- 从干净的检出出发，按文档脚本在 `.devenv` 内即可启动并走完闭环。
- AE1–AE12 均有通过的自动化测试；AE11 的界面部分另有浏览器冒烟或手工走查记录。
- 评测运行中所有策略的约束违规均为 0；e2e 与评测结束时 `jevctl ledger verify` 报告零漂移。
- 未验证项清单完整（真实 Jev、真实 provider，以及实施期发生的偏差）。

### Scope Boundaries

#### Deferred for later

- SSO / RBAC / OIDC 等企业身份集成；本期用预置角色身份。
- 多节点 / 高可用 / Postgres；Bifrost OSS 本身不支持多节点预算一致性。
- 周期性预算重置（月度、季度），以及部门预算的周期化。
- 自动对接供应商账单导出进行对账；本期只提供对账接口与人工处理。
- Key 轮换的用户流程（Bifrost 有轮换接口，本期不暴露）。
- grant Key 访问 chat completions 以外的推理端点（responses、embeddings、images 等），以及 Bifrost 控制台 playground 等未计量的调用入口。
- 基于真实模型与标注数据的质量评测，以及路由映射表的离线校准。
- 缓存 token 折扣与分级计价的精确建模（本期账本按无折扣计价，偏保守）。
- 审批通知（邮件、IM）。

#### Outside this product's identity

- Java 控制面、Kafka、多地域架构。
- 自研网关核心或 fork 修改 Bifrost。

### Dependencies

- Bifrost `transports/v2.6.0`（Apache-2.0）及同 tag 的 `core v1.16.0`、`framework v1.13.0` 与插件模块，经 Go module proxy 获取。
- 隔离环境 `.devenv` 中的 Go 1.27.4（CGO，系统 clang）与 Node 24.22.3。
- Jev 公共 API（`https://api.typesafe.ai/v1/systemone`，模型 `jev-1.14.0`）；本地默认使用 mock。

### Sources

- `docs/research/2026-11-27-gateway-base-pov.md`：底座选型 POV 与经过复核的 Bifrost / Jev 事实。
- 用户在本会话中提出的原始需求与“所有步骤在隔离环境内进行”的约束。

---

## Planning Contract

### Key Technical Decisions

- KTD1. **集成形态：wrapper main 嵌入 Bifrost（compose / thin-glue）。**
  新建 Go module `jevrouting`。`cmd/jevgw` 复制上游 `transports/bifrost-http/main.go` 约 60 行胶水：`NewBifrostHTTPServer` → `Bootstrap` → `SyncLoadedPlugin` → 包装 `Server.Handler`（`/jev/` 前缀分流）→ `Start`。
  依赖固定在 `transports/v2 v2.6.0` 及其 `go.mod` 中 pin 的 `core`/`framework`/插件版本，并复制 `mcp-go` 的 replace（依赖模块的 replace 不会被继承）。
  权威归属：provider 适配、VK 校验、日志与 Bifrost 控制台仍由 Bifrost 负责（reuse）；审批、签发、路由、账本与追踪是新边界（new），两者之间只有插件与 admin 客户端两层薄胶水。
  外层包装只做前缀分流与 Host 头校验（KTD11）；`/jev` 子 mux 自身再用上游导出的 `handlers.ServerRootHandler`（配合 server 的 CORS 中间件与 Config）包一层，继承 panic 恢复、请求体上限、安全响应头与 base path 处理。Bifrost MCP 执行器在 Bootstrap 时已捕获未包装的根 handler，不经过 `/jev` 包装；计费拦截不依赖包装层，而依赖插件咽喉点（KTD3）。
  选它是因为零 fork，升级时只改版本号；同时比前置 sidecar 少一跳，员工也无法绕过。
  放弃的方案：fork + in-tree 补丁（仅在 U4 探针推翻 KTD3 且用户批准后，作为范围受限的兜底）；前置 sidecar（员工可直连 Bifrost 绕过账本，需要额外的网络隔离）；`.so` 动态插件（要求依赖版本完全一致，且拿不到数据库句柄）。
- KTD2. **业务数据与账本放独立 SQLite（`jev.db`），纯 SQL + 嵌入式迁移。**
  `internal/store` 使用 `database/sql` + `github.com/mattn/go-sqlite3`（Bifrost 已依赖，CGO 已具备）。
  连接参数通过 DSN 作用于池中每个连接：`journal_mode=WAL`、`synchronous=FULL`（账本是金钱数据，WAL 下的 NORMAL 可能在断电时丢失最近提交）、`foreign_keys=ON`、`busy_timeout`；写操作走单连接的写池（`_txlock=immediate`），报表、追踪与列表走只读池（`query_only`、deferred 事务）；启动时从新连接读回这些 pragma 自检。
  任何账本事务内不得发起网络调用（Jev、Bifrost admin、provider）；路由决策在准入事务开始前完成。
  busy_timeout 超时的处理按路径区分：准入 fail closed（503 `ledger_unavailable`）；结算、释放与记账失败时带退避重试，绝不改变已返回给客户端的响应，最终由清扫器兜底。
  迁移文件为 `internal/store/migrations/NNNN_*.sql`，由自带迁移器在整个运行期间持有写锁、按序执行；单个迁移失败时回滚其事务、版本表不变、进程不启动；已应用迁移的 checksum 不一致、数据库记录的版本比二进制新、或迁移文件缺失时，一律拒绝启动。迁移前的 `VACUUM INTO` 快照与 `jevctl backup` 属于 L1 之后的加固（L1 运行在开发库上）。
  金额统一用 micro-USD（int64），所有成本运算都是整数运算（见 KTD9）。
  选它是因为账本需要显式事务和约束（幂等键 UNIQUE、状态 CHECK、只追加触发器），而 Bifrost 的日志是约 5 秒一批的异步写入，不能当账本。
  放弃：写进 Bifrost 的 `config.db`（跨库事务没有收益，反而多出写锁竞争和升级耦合）；Postgres（超出本地 MVP）。
- KTD3. **钩子角色：Gate 准入、Attempt Guard 守咽喉、PostLLMHook 只收证据、Finalize 统一结算。**
  同一个插件同时实现 `HTTPTransportPlugin` 与 `LLMPlugin`，placement 为 `pre_builtin`、order 0：前置钩子最先运行，后置钩子最后运行；所有需要出现在 Bifrost 日志里的信息都必须在 `HTTPTransportPreHook` 中写入 ctx。
  `HTTPTransportPreHook`（Gate，每请求一次，可短路）：识别 Key 对应的 grant；规范化请求与控制头（KTD21）；路由决策（KTD7、KTD8）；原子预留（KTD5）；重写请求体；写入 ctx dimensions、`AppendRoutingEngineLog` 与服务端 request id（KTD13）。
  `PreLLMHook`（Attempt Guard，每个 attempt）是所有 LLM 调用的咽喉点，fail closed：ctx 中找不到 Gate 创建的准入记录、请求类型不是 chat completion / chat stream、或本 attempt 的模型不在已批准链中，一律短路为 403 `route_not_approved` 并设置 `AllowFallbacks=&false`；通过时先持久化写入 attempt 行（含 `dispatched_at`），再放行。本期没有任何豁免，因此 Bifrost 控制台的 playground 等未经 Gate 的入口无法调用模型（列入 Deferred）。
  `PostLLMHook`（每个 attempt；流式时每个 chunk）只收集证据：attempt 结果、provider 回报的 usage（含 499 与中途错误上的 `ExtraFields.BilledUsage`）、首个内容 chunk 时间、已交付输出估算、终态标记（流式为 `StreamEndIndicator`）。它从不因错误释放或结算，因为非流式请求后面可能还有 fallback attempt；唯一例外是带 provider usage 的成功终态可以立即结算。
  `Finalize(request)` 是唯一的结算决策点，幂等，按 KTD6 的终态矩阵判定结果。调用方有三个：`HTTPTransportPostHook`（主路径，非流式在最终响应后、流式在 producer 循环结束后运行）；PostLLMHook 观察到流式终态后的短延迟定时器（`HTTPTransportPostHook` 的流式 completer 只在 100ms 的槽位内尽力运行）；清扫器（必需的兜底）。
  可靠性：后续插件在 PreHook 短路、方法/路径不匹配的 409、handler panic、completer 槽位竞争、进程崩溃，都会跳过 `HTTPTransportPostHook`，所以清扫器是设计的必需部分，不是可选的安全网。
  `HTTPTransportPostHook` 永不返回错误（返回错误会替换非流式响应或在 `[DONE]` 前注入 SSE 错误帧），账本异常只记日志并进入重试。
  响应头 `x-jev-*` 在 `HTTPTransportResponseHeadersHook` 中写入（`HTTPTransportPostHook` 无法修改流式响应头）。
  依据：`PreRequestHook` 的返回错误不阻断请求（上游 `core/schemas/plugin.go:418-432`）；governance 的拒绝不阻断 fallback 链（`plugins/governance/main.go:961-972`）；PostLLMHook 按 attempt 运行且不携带“最后一个 attempt”标记（`core/bifrost.go:5888`、`6058`）；钩子跳过与 completer 竞争见 `transports/bifrost-http/handlers/middlewares.go:1130-1360` 与 `handlers/inference.go:2347-2640`。U4 的钩子探针必须先实测确认这些语义。
  放弃：在 `PreRequestHook` 路由（无法拒绝）；在 `PreLLMHook` 预留（每个 attempt 都执行）；在 PostLLMHook 的错误上直接释放（会过早释放仍在 fallback 的请求）。
- KTD4. **员工凭证 = 每个 grant 一个 Bifrost VK，网关与 Bifrost 双重校验。**
  机器人为每个 grant 创建名为 `jev-grant-<grant_id>` 的 VK：`provider_configs.allowed_models` 设为批准的模型，`expires_at` 设为 grant 到期时间，`team_id` 设为部门对应的 team，`metadata` 写入 grant、申请与部门，`disable_content_logging=true`（KTD20）。
  VK 上的 Bifrost 预算是非权威的熔断器：设为 grant 上限的 2 倍加固定余量，永不低于账本上限，`reset_duration` 取不短于 grant 有效期的周期（如 `1Y`），避免周期重置让熔断失效；账本是唯一的预算权威。若 Bifrost 预算错误到达客户端，视为告警，追踪原因记为 `bifrost_budget_backstop`。
  我们只保存 VK id、`sha256(value)` 和前缀；明文由申请人通过控制面领取时实时向 Bifrost 读取（领取协议见 KTD12）。
  信任边界：领取一次只是申请人侧的流程控制；Bifrost admin 对 VK 的每次 GET 都返回明文，持有 admin 凭证者可以读取任何 Key。这一风险被接受，并写入威胁模型文档。
  同时开启 `enforce_auth_on_inference=true` 和 Bifrost 管理面的 admin 登录。网关先查 grant（状态、过期、范围、端点），Bifrost governance 再查 VK（停用、过期、模型）；任何一层拒绝即拒绝，不存在放宽。撤销时同时写 grant 状态并把 VK 设为 `is_active=false`；到期由 VK 的 `expires_at` 与网关共同保证。
  没有对应 grant 的 VK（例如在 Bifrost 控制台手工创建的）调用推理时一律被网关拒绝。
  放弃：由我们自发 Key 再映射到内部 VK（Bifrost 控制台看不到真实持有人，还多一层密钥管理）。
- KTD5. **并发预算准入的定义与预留公式。**
  定义：对每个预算账户 A（grant 账户，以及设了上限的部门账户），任何时刻都满足 `settled(A) − excess(A) + held(A) ≤ limit(A)`，其中 `excess` 只包含已记录的 overrun 与正向调整；该不变量由数据库 CHECK 约束兜底。请求 R 被准入，当且仅当在同一个串行化事务内，其路径上的每个账户都满足更严格的 `settled + held + W(R) ≤ limit`：准入不扣除 `excess`，已记录的 overrun 继续占用额度；准入时 `held += W(R)`。由于 `excess ≥ 0`，准入条件蕴含上述不变量。
  可测试的推论：N 个并发请求、每个成本 W、余量 H = limit − settled − held 时，恰好有 `min(N, ⌊H/W⌋)` 个被准入。
  准入事务内重新读取 grant 状态、`expires_at`（使用注入的账本时钟）与账户上限，在这里失败则返回 `key_revoked` / `key_expired`；事务外的预检查只是提前拒绝的优化。撤销是与准入串行化的写操作。
  预留额 W(R) = 已批准链中单个 attempt 的最大最坏成本（prompt 估算 × 输入单价 + 有效输出上限 × 输出单价），加上每个额外 fallback attempt 的输入成本估算，再加上每个非最后 attempt 的 `tail_allowance × 该模型输出单价`（该 attempt 若以结果不明结束，对其临时结算的输出部分以此为上限）。prompt 估算采用保守上界：UTF-8 字节数 / 2 + 每条消息常数 + tools JSON 字节数 / 2 + 每张图片的固定额度。
  账户范围：L1 只启用 grant 账户；部门上限（可选，默认不限）在 L1 之后启用，账本按多账户通用实现，部门始终作为快照写入 reservation 与分录，供成本报表使用。
  成本乘数在 Gate 中归一化（KTD21）：`n ≠ 1` 拒绝；`max_tokens` 与 `max_completion_tokens` 合并为一个有效输出上限 = min(客户端两个值, 策略默认值, 模型上限)，并写回 Bifrost 会转发的每个字段；所有可路由 provider 在生成配置中强制 `max_retries: 0`；生成配置中不启用 MCP client、agent 模式与语义缓存。
  实际结算超过预留只可能来自：prompt 被低估；失败 attempt 带有 provider 回报、超出其预留份额的 usage；迟到的实际 usage 高于临时结算。超出部分记为 overrun 照实入账、计入 `excess`、输出 `overrun_micros` 指标，并阻止后续准入直到重新有余量。
  资源上限：每请求状态容量满时，新请求以 503 fail closed（只影响新准入）；每个 grant 的在途请求上限属于 L1 之后的加固。
  实现：SQLite `BEGIN IMMEDIATE` 事务内读取 grant 与账户，按候选顺序选第一个放得下的模型，写入 reservation（含价格快照与部门快照）与 hold 分录，更新账户余额。
  放弃：Bifrost 自带预算（没有预留，准入只看“已结算 ≥ 上限”，计数在内存中、每 10 秒落盘，见上游 `plugins/governance/store.go:2254-2290`）；进程内锁 + 内存余额（崩溃即丢失）。
- KTD6. **attempt 级证据、终态矩阵与对账。**
  费用的单位是 attempt。每个 attempt 行有 `usage_state`：`reported`（provider 回报的 usage，按实际计费）、`none_definitive`（attempt 从未到达 provider，或在任何内容之前收到 provider 的错误响应，费用为 0）、`ambiguous`（请求已发出后发生超时、断连、中途错误、流结束却没有 usage，或 usage 带有 `Estimation` 标记）。
  终态矩阵（Finalize 的判定依据）：

  | 证据 | usage_state | 请求结果 |
  |---|---|---|
  | Attempt Guard 或 governance 短路、拨号失败等未发出请求 | none_definitive | 若所有 attempt 都是此类：`released` |
  | provider 在任何内容之前返回错误，且无 BilledUsage | none_definitive | 同上 |
  | provider 在错误上回报了 BilledUsage（无估算标记） | reported | 计入实际费用 |
  | 非流式成功带 usage；流式末帧带 usage | reported | `settled` |
  | 流式结束无 usage；499 断连；内容之后的中途错误；请求发出后超时；usage 带估算标记 | ambiguous | `usage_unknown` |

  请求的已结算金额 = 所有 reported attempt 的实际费用之和；存在 ambiguous attempt 时，请求进入 `usage_unknown`，只有 ambiguous 部分等待对账。请求在 Finalize 得出最终结果之前不做部分结算：整个预留保持冻结，reported attempt 的费用先记在 attempt 行上，最终结算时与 ambiguous 部分的临时结算一起入账，因此 `held` 始终等于所有未结 reservation 的 W 之和。
  幂等：每次状态迁移都是条件 UPDATE（`WHERE state IN (...)`）；分录幂等键为 `res:<id>:a<attempt_no>:<kind>[:<account>]`，请求级分录用 `res:<id>:<kind>[:<account>]`；重复结算或对账竞争时只有一次生效。
  对账：宽限期（默认 10 分钟，可配置）过后，对账器查询 Bifrost 日志；只有同时满足 request id 相等、日志行 `virtual_key_id` 等于该 grant 的 VK、metadata 中 `jev_request_id` 相等、时间落在该 attempt 窗口内的日志行才算证据，任何一项不符就忽略并在对账项上标注 `evidence_mismatch`。有 provider 回报的 usage 就按实际结算；否则临时结算 `provisional = min(hold, 输入成本 + 输出成本(已交付估算 + tail_allowance))`，其中 `tail_allowance = min(有效输出上限 − 已交付估算, 配置值，默认 512)`。临时结算后释放剩余预留，对账项保持 open，运维可接受或调整。
  迟到的 usage：临时结算之后才拿到 provider 回报的 usage（实时路径或之后的日志查询）时，系统写一条带符号的 `adjust` 分录（actor 为 `system:reconciler`，原因 `late_usage`），金额 = 实际 − 临时，reservation 转为 `reconciled`；先到的估算绝不吞掉后到的事实。
  清扫器：周期清扫的阈值 = max(provider 请求超时, 流空闲超时, 配置的最长流时长) + 宽限期，且 manager 中仍有活动心跳的请求不清扫。启动清扫不受该阈值约束：进程刚启动时 manager 为空、不可能存在心跳，因此所有 `held` 预留立即判定。两种清扫的判定规则相同：没有任何 attempt 行的转为 `released` 并打开复核项（原因 `swept_no_attempts`），对账器在宽限期后查 Bifrost 日志复核，查到调用证据就登记该 attempt、以 `late_usage` 调整补记实际费用并转为 `reconciled`，不重新冻结额度（重新冻结可能突破上限），查不到就关闭复核项；有 attempt 行的立即转为 `usage_unknown`，缺少已交付估算时对账项原因为 `crash_no_evidence`。临时结算仍要等宽限期；崩溃且无已交付估算时临时结算取整个 hold；`tail_allowance` 只在有已交付估算时使用。由于 attempt 行在真正发出请求之前写入，在两者之间崩溃也会按 `crash_no_evidence` 全额临时结算；这偏保守，由运维通过调整更正。
  这样既不是只收输入费用（包含已交付输出与尾部余量），也不是无条件释放全部预留（宽限期内全额冻结，之后按估算扣留，崩溃且无证据时取全额）。
  放弃：断连时直接扣满预留（有证据时过度扣费）；断连按 0 或只收输入（违反 R16）；请求级而非 attempt 级的计费（会把普通的 provider 500 当作未知 usage 收费）。
- KTD7. **路由决策顺序：先校验与可行性，再决策，禁止默认升级。**
  规范顺序（HTD 中的决策流程图是其图示）：Key → grant（状态、过期、端点）→ 规范化请求校验 → 显式模型请求则走显式分支，否则走 auto 分支。
  显式分支：校验权限与能力，按该模型的 W 准入，永不替换为其他模型（预算不足返回 402 `budget_insufficient`），默认不配 fallback，不调用 Jev。
  auto 分支：先做廉价的可行性预检查（范围与能力过滤后候选集非空，且至少一个候选放得进剩余预算），不通过则直接拒绝、不调用 Jev；通过后由策略（fixed、static、jev）给出期望档位；候选排序为期望档位内最便宜者优先，其次是严格更便宜的档位，比期望档位更贵的模型永不加入；账本在事务内按顺序选择第一个放得下的候选，选中非期望档位时记录 `budget_downgrade`；grant 的 `budget_policy`（`downgrade` 或 `reject`，默认 `downgrade`）为 `reject` 时只尝试期望档位。
  fallback：从剩余候选中挑成本不高于主模型、能力满足、权限允许的模型，最多 N 个（默认 2）；所有 fallback 都在 W 的覆盖范围内（KTD5）。
  错误优先级：权限 → 能力 → 预算。显式请求越权模型返回 403 `model_not_permitted`；没有任何能力满足的模型返回 400 `no_capable_model`；预算不足时追踪中写明是哪个账户放不下，402 响应体给出剩余额、冻结额与本次所需的 W（micro-USD），方便工程师判断。
  排除原因采用“类别/子码”两级：类别固定为 `permission`、`capability`、`budget`、`cost_ceiling` 四个，子码如 `permission/scope_limited`、`capability/context`、`capability/tools`、`capability/vision`、`budget/insufficient`；控制台按类别分组，评测校验器按类别比对。
- KTD8. **Jev 是分类器：我们定义问题、我们映射档位，概率不等于答对概率。**
  请求：`POST {base}/v1/systemone`，Bearer 鉴权，pin `jev-1.14.0`。`state` 只发送最后一条 user 消息，截断到可配置上限（默认 4000 字符）。问题有两个：`task_type`（choice：chitchat / simple_qa / rewrite_summarize / extraction / coding / complex_reasoning）和 `complexity`（score 0–4）。
  映射：配置表决定 `task_type → 基础档位`，`complexity ≥ 3` 时升到 strong；信任门槛作用在 `probabilities[choice]`（默认 0.6），不作用在 `confidence`；低于门槛走静态规则（`route_source=static_fallback`，`reason=jev_low_probability`）。
  追踪中把 Jev 结果标注为“对输入意图的分类概率，不代表廉价模型答对的概率”，映射表标注“未经离线评测校准”。
  失败处理：截止时间默认 800ms；超时、429、529、其他 4xx/5xx、响应结构不符、答案不在 criteria 内，一律走静态规则，并同样经过 KTD7 的过滤；不重试。L1 之后的加固再加入熔断器（连续 N 次失败后打开一段冷却期，半开时放行一次探测，打开期间直接走静态规则，`reason=jev_circuit_open`）与并发 Jev 调用数上限。
  外发控制：真实 Jev 必须同时满足 `JEV_TYPESAFE_API_KEY` 与显式配置 `jev.send_content=true`，启动时打印横幅，缺一则退化为 mock 或静态规则。外发前做确定性预过滤：命中密钥或凭证特征（如 `sk-` 前缀、私钥头、长随机串）、含图片或附件、超过大小上限的请求不发送，直接走静态规则（`reason=jev_skipped_sensitive`）。非 dev 模式下 base URL 必须是 https 且主机在白名单内（默认 `api.typesafe.ai`），禁止跟随重定向、禁止使用环境代理，Authorization 只发往该主机。追踪只记录 `jev_content_sent` 与外发字符数，适配器日志不输出 state。
  Jev 调用费用（输入 $0.042/Mtok）记入追踪的 `routing_cost`，不扣 grant 预算（属于平台开销，在成本报表中单列）。
  适配器接口可替换：`real` 按文档实现 HTTP 调用；`mock` 基于规则并支持故障注入（延迟、超时、指定状态码、畸形 JSON、低概率、越界答案）；故障注入请求头只在 dev 模式下生效（KTD11）。
  放弃：经 Bifrost 原生 typesafe provider 调用（可作为后续的另一种实现）；让 Jev 直接选模型（Jev 没有候选模型的概念）。
- KTD9. **计价唯一来源：模型注册表，并由它生成给 Bifrost 的 datasheet。**
  `config/models.yaml` 为每个可路由模型定义档位、单价、上下文窗口、最大输出和能力；单价以整数 micro-USD / Mtok 存储。`jevgw` 启动时据此生成 Bifrost 的 `pricing_url` 与 `model_parameters_url` 本地文件（`file://`），让 Bifrost 日志、governance 与我们的账本使用同一套价格，首启也不依赖外网。
  成本运算：每个请求或 attempt 的成本只算一次 `(in_tokens × p_in + out_tokens × p_out) / 1e6`，只取整一次（预留向上取整，实际费用四舍五入，临时结算向上取整）。reservation 保存准入时的价格快照，之后的结算、临时结算与对账都使用该快照，注册表变更不影响在途请求。
  启动时拒绝任何没有定价的可路由模型（Bifrost 对无定价模型按 0 计费，会让美元预算失效）。
  一致性：对账报告逐请求比较账本费用与 Bifrost 日志费用，容差为每请求 1 micro-USD 加浮点误差；超出容差时打开 `cost_mismatch` 对账项，绝不自动调整。缓存 token 折扣与分级计价不建模，因此账本费用 ≥ Bifrost 费用，这一偏差写入 `docs/unverified.md`。
  U4 必须先证明 Bifrost 对 mockllm custom provider 模型记录的费用等于注册表单价 × usage，并记录 datasheet 条目的键格式；这是 U10 的前置门槛（U6 只消费价格快照，不依赖 Bifrost 的计价）。
  实施期未知：datasheet 与 model-parameters 的 JSON 结构，需在固定版本读上游 `framework/modelcatalog/datasheet/types.go` 确认。若生成成本过高，退路是远程 datasheet 加 `datasheet_overrides` 声明 mock 模型（首启需联网），并记录为偏差。
- KTD10. **Mock provider：自研 OpenAI 兼容服务 `mockllm`，注册为 Bifrost custom provider。**
  支持非流式与 SSE 流式（逐 token delta，末帧带 usage）；usage 按确定性公式计算；通过 prompt 中的标记控制故障：`[[mock:status=N]]`、`[[mock:midstream_error_after=N]]`、`[[mock:ttft_ms=N]]`、`[[mock:no_usage]]`、`[[mock:hang]]`、`[[mock:tokens=N]]`，标记可带 `@模型名` 后缀、只对该模型生效（例如 `[[mock:status=500@cheap-mini]]`），用于构造“主模型失败、fallback 成功”；服务端记录每个请求是否观察到客户端取消。
  提供三个模型：`cheap-mini`（16k 上下文，无 tools/vision）、`std-plus`（64k，tools）、`strong-pro`（128k，tools + vision）。
  选它是因为 Bifrost 的 mocker 插件流式只返回单个 chunk，无法模拟部分流、中途错误和断连；custom provider 则走真实的 provider 适配路径。
- KTD11. **控制面、鉴权与 dev 模式边界。**
  wrapper 进程按 `/jev/` 前缀分流（避开 Bifrost UI 的 GET 通配路由），`/jev` 子 mux 经 `ServerRootHandler` 包装（KTD1）；`/jev` 只接受同源请求（不允许通配 CORS）。Host 头校验（只接受 127.0.0.1、localhost 与配置的主机名）放在最外层包装上，覆盖 Bifrost UI、admin API 与 `/jev`，挡住 DNS 重绑定。
  principals 来自 `config/jev.yaml`（id、角色、部门），角色为 engineer / manager / ops / finance / admin；bearer token 不进仓库也不进 `jev.yaml`：`up.sh` 在 `.devenv/run/secrets.env` 中为每个 principal 生成至少 128 位的随机 token（`JEV_TOKEN_<PRINCIPAL_ID>`），jevgw 启动时从环境读取并只在内存中保留哈希，比较使用恒定时间；机器人是内部服务身份，不对外登录。
  `dev_mode` 是单一布尔开关，只来自环境变量；只有 dev 模式下 `x-jev-strategy`、`x-jev-mock-fault` 与评测 grant 的 `allow_strategy_override` 才生效，非 dev 模式下 Gate 以 400 `invalid_request` 拒绝携带任何 `x-jev-*` 请求头的请求（dev 模式下除这两个之外的 `x-jev-*` 请求头同样拒绝）；dev 模式强制监听回环地址，启动时打印横幅；非 dev 模式下配置中出现这些开发能力则启动失败；非 dev 模式以非回环地址监听时启动日志打印明文 HTTP 警告（本期不做 TLS），只绑定具体地址时该地址自动加入 Host 与 Origin 白名单。
  重复提交的防护：L1 依靠 `UNIQUE(application_id)`、条件状态迁移与控制台提交时禁用按钮；通用的 `Idempotency-Key` 存储属于 L1 之后的加固——按 principal + 路由 + key 存储并带请求指纹，同一 key 携带不同内容返回 422，处理中的重复请求返回已存储或处理中的结果，领取 Key 的路由不进入幂等存储（KTD12）。
  Bifrost admin 凭证：机器人程序化持有，来自 `.devenv/run/secrets.env`（文件权限 0600），脚本不打印，会话 token 不写日志；admin 密码与 Bifrost `encryption_key` 分别随机生成。运维排障默认使用 `/jev` 控制台；登录 Bifrost 控制台属于超级管理员操作（break-glass），其操作在 Bifrost OSS 中不可归因，需在 audit 中人工登记，并写入威胁模型。
  jevgw 每次启动自检安全关键的 Bifrost 配置（`enforce_auth_on_inference`、`disable_content_logging`、`allow_direct_keys`、`allow_per_request_content_storage_override`、`allow_per_request_raw_override`），与期望值不符时记录 ERROR，非 dev 模式下拒绝启动。
- KTD12. **机器人签发：确定性命名、outbox、漂移清扫与领取协议。**
  审批事务内同时创建 grant（`issuing`，`UNIQUE(application_id)`）与 `issue_vk` outbox 记录。签发器先同步尝试一次，失败后在后台按退避重试：确保部门 team 存在 → 创建 VK → 记录 vk_id、哈希与前缀 → 以条件更新 `WHERE status='issuing'` 激活 grant；条件更新失败（例如期间已被撤销）时，签发器停用自己创建的 VK。每一步都写审计。
  同名 409 时按名称查询；只有当已有 VK 的配置（allowed_models、expires_at、team、预算熔断值）与 grant 一致，或经 PUT 改为一致后才采用；无法一致则拒绝采用并写审计。
  撤销事务原子地写入 grant 状态变更与 `revoke_vk` outbox 记录；撤销立即对新请求生效（准入事务内重查），outbox 负责把 VK 设为 `is_active=false`。vk_id 为空时按确定性名称解析。
  漂移清扫器定期检查：已撤销或已过期但 VK 仍为 active 的 grant；active 却缺少 VK 的 grant。前者补发停用，后者告警。到期清扫器把过期 grant 标为 `expired`（网关本来就按时间实时拒绝）。
  领取协议：先以条件更新占位（`revealing`，带占位超时）→ 向 Bifrost 读取明文 → 提交为 `revealed`；读取失败或未返回明文时回滚占位，允许申请人重试；占位超时自动回滚；运维可执行带审计的“重置领取”。领取响应带 `Cache-Control: no-store`，不进入幂等存储，控制面日志不记录响应体。领取要求申请人仍为有效 principal 且 grant 处于 active。
  机器人通过回环 HTTP 调用 Bifrost admin REST（会话登录），不直接写 Bifrost 的库，以保证 Bifrost 的内存治理状态同步刷新。
- KTD13. **请求追踪与关联。**
  Gate 为每个请求生成服务端 `jev_request_id`（UUIDv7），并用它覆盖 Bifrost 的 request id（ctx 的 request-id 键）；客户端提供的 `x-request-id` 与 `x-bf-parent-request-id` 一律不被信任（KTD21）。U4 的钩子探针必须确认覆盖生效：同一个客户端 id 发两个请求，Bifrost 日志行 id 不同。若无法覆盖，退路是拒绝携带 `x-request-id` 的 grant Key 请求。
  `request_traces` 在准入时写入决策（策略、Jev 原始答案、候选与排除原因、目标、fallback、预留额、价格与部门快照），结束时补充 attempts、实际服务模型、耗时、费用与结算状态；不存储 prompt 或输出原文，只存长度与 token 估算。
  同时写入 Bifrost：ctx dimensions（`jev_request_id`、`route_source`、`grant_id`、`department`）与 `AppendRoutingEngineLog("jev-router", …)`，在 Bifrost 日志详情中直接可见。
  响应头在 `HTTPTransportResponseHeadersHook` 中写入，包括 Gate 自己的拒绝：`x-jev-request-id`、`x-jev-route-source`、`x-jev-target-model`（计划的主模型）、`x-jev-served-model`（fallback 后实际服务的模型）、`x-jev-fallbacks`。
  控制台请求详情为 ops 与 admin 提供 Bifrost 日志深链 `/workspace/logs?selected_log=<bifrost_request_id>`，其他角色只看到不可点击的 id。
- KTD14. **控制台：零构建静态 SPA，嵌入 `jevgw`。**
  原生 ES modules + hash 路由 + 一个 fetch 封装，没有 npm 依赖；`web/console` 经 `go:embed` 挂在 `/jev/`；界面为中文。
  控制台与 Bifrost 控制台同源（127.0.0.1:8080），控制台的 XSS 等同 Bifrost admin 失陷，因此：所有来自 API 的字符串（申请理由、错误信息、Jev 答案、模型名）一律用 `textContent` 渲染，禁止 `innerHTML`、`insertAdjacentHTML`、`document.write` 与 `eval`；CSP 至少为 `default-src 'self'; script-src 'self'; frame-ancestors 'none'`，禁止内联脚本，另加 `X-Content-Type-Options: nosniff` 与 `Referrer-Policy: no-referrer`；principal token 只放 sessionStorage 或内存；自由文本有长度上限。
  放弃：fork Bifrost 的 React UI 增加页面（导航硬编码在 `navItems.tsx`，需要长期维护 fork）；独立的 Vite 应用（多一套构建链，MVP 收益低）。
- KTD15. **Bifrost UI 在隔离环境内从固定 commit 构建并嵌入。**
  `scripts/dev/build-bifrost-ui.sh` 在 `.devenv/build/bifrost` 克隆上游，校验 commit 为 `172617bb045c6f43d697843c115e64f0155ed143`，执行 `npm ci && npm run build`，把产物复制到 `internal/bifrostui/ui/`（gitignored，保留占位文件以便未构建时也能编译）。绝不运行上游的 `make`（其 `USE_NODE` 会执行 `nvm install`）。
  如果 Node 24.22.3 构建失败，就在 `scripts/devenv/versions.env` 中加入 Node 26 LTS（同样校验 sha256、隔离安装），并记录为偏差。
- KTD16. **评测：四策略端到端对比，只证明工程行为。**
  `jevctl eval` 用合成数据集 `eval/dataset.jsonl`（带合成档位标签），经完整网关运行 fixed_cheap、fixed_strong、static、jev 四种策略。策略通过请求头 `x-jev-strategy` 指定，只在 dev 模式下、且评测 grant 带 `allow_strategy_override` 时生效（KTD11）。
  报告包含：准入/拒绝、fallback 次数、总费用、延迟分布、模型分布、约束违规、与合成标签的一致率（注明与 mock Jev 同源，存在循环）。约束违规以独立观察为准：用 mockllm 按 `jev_request_id`（由 Gate 经 Bifrost 额外请求头转发给 provider，见 U2）记录的实际收到的模型，对照 grant 的批准范围与账本预留计算，应为 0；按 KTD7 重新校验追踪只作次要的一致性检查（它与路由器同源，单独使用必然为 0）。报告顶部固定声明“mock provider 结果，只证明工程行为，不代表回答质量”。
- KTD17. **端点范围：grant Key 只允许 `POST /v1/chat/completions`。**
  Gate 对 grant Key 访问其他推理端点返回 403 `endpoint_not_permitted`；真正的保证来自 Attempt Guard 咽喉点（KTD3）：任何没有 Gate 准入记录的 LLM 调用都被拒绝，因此 WebSocket、Agent Gateway、SDK 兼容路由、异步任务等入口无法绕过账本。U17 用实际路由表逐一断言。
- KTD18. **进程与端口。**
  `jevgw` 监听 `127.0.0.1:8080`（Bifrost UI `/`、推理 `/v1/*`、控制面 `/jev/*`）；`mockllm` 监听 `127.0.0.1:18080`。Bifrost app-dir 固定为 `.devenv/run/bifrost`，`jev.db` 位于 `.devenv/run/jev.db`。启动、停止与演示脚本一律经 `scripts/devenv/run.sh` 执行。
- KTD19. **真实调用接口：配置模板 + 环境变量开关。**
  `config/models.yaml` 与生成的 Bifrost 配置为真实 provider（OpenAI、Anthropic）预留条目，key 只来自环境变量，未设置时不加载；真实 Jev 按 KTD8 的双开关开启。
  没有凭证期间，这些路径只有单元测试（httptest 按文档样例构造），并在 `docs/unverified.md` 中列为未验证。
- KTD20. **员工对话内容不落盘。**
  生成的 Bifrost 配置设置 `client.disable_content_logging=true`，每个 grant VK 也显式写 `disable_content_logging=true`（防止全局设置被改回）；同时固定 `allow_per_request_content_storage_override=false` 并关闭原始请求/响应存储。Bifrost 日志仍保留 tokens、费用、状态、耗时等元数据，足以支撑 R18 与对账。
  `jev.db` 中的 `request_traces`、`audit_log` 与对账项一律不存 prompt 或输出原文，只存长度、哈希与 token 估算。
  本期不提供内容留存开关：安全配置自检把 `disable_content_logging=true` 作为期望值，非 dev 模式下自检不通过即拒绝启动。如需排障留存，作为后续变更单独评审。
- KTD21. **规范化请求与控制头（deny by default）。**
  Gate 把请求解析为白名单内的规范形式：只保留 OpenAI chat completions 已知字段，丢弃客户端的 `fallbacks` 与 provider 专属参数；改变成本或路由的参数要么在 W 内有界（KTD5），要么返回 400 `invalid_request`；请求体缺失或以流式 BodySource 到达（大请求体）时 fail closed。
  凭证：同一请求出现多个不同的凭证值（`x-bf-vk`、Authorization、`x-api-key` 等）返回 401 `invalid_api_key`。
  控制头：grant Key 请求只允许 `x-bf-vk` 一个 `x-bf-*` 头；携带其他任何 `x-bf-*` 头（如 `x-bf-dim-*`、`x-bf-eh-*`、`x-bf-direct-key`、`x-bf-api-key`、`x-bf-parent-request-id`、内容存储类头）返回 400 `invalid_request`。由于插件只能设置头、不能删除头（上游 `handlers/middlewares.go:1549-1577`），拒绝比剥离更可靠。`x-jev-*` 请求头的规则见 KTD11：非 dev 模式一律拒绝，dev 模式只放行 `x-jev-strategy` 与 `x-jev-mock-fault`。
  生成配置固定 `allow_direct_keys=false`、`allow_per_request_raw_override=false`、`allow_per_request_content_storage_override=false`，由 U4 的配置测试断言。
- KTD22. **审计与账本只追加。**
  `ledger_entries` 与 `audit_log` 只追加：SQLite 触发器在 UPDATE/DELETE 时报错，更正只能写新分录。
  每个敏感动作都写一行审计：申请、批准、拒绝、签发各步骤、撤销、领取（含失败）、重置领取、对账接受与调整、启动自检失败、dev 模式开启。字段为 `actor_kind`（`principal`、`robot` 或 `system`）与 `actor_id`、action、对象类型与 id、结果、前后状态、reason、`jev_request_id`（如有）、时间；只有 `actor_kind=principal` 时 `actor_id` 才引用 principals。审计行与对应状态变更在同一事务中写入；审计中严禁出现 Key 明文或其哈希、prompt、Bifrost admin 凭证。
  `adjust` 分录必须带非空的 actor（`actor_kind` + `actor_id`）、`reason` 与 `reconciliation_item_id`；系统调整（如 `system:reconciler` 的 `late_usage`）使用 `actor_kind=system`；人工调整者不能是该 grant 的申请人。
  从配置中移除的 principal 标为 inactive，永不删除，以保证审计与账本外键有效。
  `jevctl ledger verify` 在运行时校验：账户余额等于分录之和；`held` 等于所有未结 reservation 的 W 之和；任何漂移都报告非零。
- KTD23. **Bifrost 配置归属、重启语义与进程生命周期。**
  配置归属矩阵：jevgw 每次启动重新生成并拥有 providers、client（含安全开关）、plugins、pricing_config 与 datasheet 文件，这些段使用 `source_of_truth=config.json`；机器人经 REST 拥有 governance 的 virtual_keys、teams 与预算，这些段绝不出现在生成的 `config.json` 中（否则 config.json 模式会删除机器人创建的 VK）。生成过程确定且幂等，有 golden 测试。
  启动顺序：迁移 `jev.db` → 生成 Bifrost 配置 → Bootstrap → `SyncLoadedPlugin` 注册插件 → 安全配置自检 → 只涉及账本的启动清扫（held 预留按 KTD6 的启动规则、过期 grant）→ Start；监听器就绪后（以健康检查判定）再启动依赖 Bifrost admin REST 的后台任务：机器人 outbox、漂移清扫与对账器，它们各自先完整运行一次，再进入周期运行。
  关闭顺序：wrapper 自己也订阅 SIGINT/SIGTERM（与上游 Start 的信号处理并存），收到信号即进入 draining（新请求 503）→ Start 返回（上游 Start 关闭 Bifrost client）→ 在上限时间内等待在途请求 Finalize → 停止后台任务 → 最后关闭 store。未能 Finalize 的请求留给下次启动的清扫器。两套信号处理能否这样并存，由 U19 实测确认。

### High-Level Technical Design

组件拓扑：

```mermaid
flowchart TB
  subgraph Clients
    SDK[OpenAI 兼容客户端 / Key = grant VK]
    UI[控制台 /jev/]
    BUI[Bifrost 控制台 / break-glass]
  end
  subgraph jevgw["jevgw 进程 127.0.0.1:8080"]
    WRAP[外层包装 前缀分流与 Host 校验]
    ROOT[ServerRootHandler 包装的 /jev 子 mux]
    CP[控制面 /jev/api/v1]
    ROBOT[机器人 签发 撤销 漂移清扫]
    REC[对账器与清扫器]
    subgraph Bifrost["Bifrost v2.6.0 server（未修改）"]
      INF[推理 /v1/chat/completions]
      GATE[Gate HTTPTransportPreHook]
      GUARD[Attempt Guard PreLLMHook]
      EVID[证据 PostLLMHook]
      GOV[governance 插件]
      LOG[logging 插件 无内容]
      ADMIN[admin REST /api/*]
    end
    ROUTER[路由器 Jev / 静态 / 固定]
    LEDGER[账本 Finalize]
  end
  JEVDB[(jev.db)]
  BDB[(config.db / logs.db)]
  JEV[Jev API 或 mock]
  MOCK[mockllm 127.0.0.1:18080]
  SDK --> WRAP --> INF --> GATE
  UI --> WRAP --> ROOT --> CP
  BUI --> WRAP
  GATE --> ROUTER --> JEV
  GATE --> LEDGER --> JEVDB
  GATE --> GUARD --> GOV --> MOCK
  MOCK --> EVID --> LEDGER
  GOV --> LOG --> BDB
  CP --> JEVDB
  CP --> ROBOT --> ADMIN --> BDB
  REC --> LEDGER
  REC --> ADMIN
```

路由决策（KTD7 的规范顺序）：

```mermaid
flowchart TB
  A[请求到达 Gate] --> B{Key 对应有效 grant 且端点允许}
  B -->|否| R1[401 或 403]
  B -->|是| C{规范化请求与控制头通过}
  C -->|否| R2[400 或 401]
  C -->|是| D{显式模型}
  D -->|是| E{权限与能力满足}
  E -->|否| R3[403 或 400]
  E -->|是| F{该模型 W 放得下}
  F -->|否| R4[402 budget_insufficient]
  F -->|是| OK[准入并重写请求体 无 fallback]
  D -->|否 auto| G{可行性预检查: 候选非空且至少一个放得下}
  G -->|否| R5[400 或 402 不调用 Jev]
  G -->|是| H{策略}
  H -->|fixed 或 static| T[期望档位]
  H -->|jev| J{熔断关闭 且 内容可外发}
  J -->|否| S[静态规则]
  J -->|是| K{Jev 在截止时间内返回有效答案 且 概率达到门槛}
  K -->|否| S
  K -->|是| T
  S --> T
  T --> L[候选排序: 期望档位最便宜者优先 其次更便宜档位]
  L --> M{事务内按序准入}
  M -->|都放不下| R4
  M -->|选中| N[生成不更贵的 fallback 链并重写请求体]
```

一次 `auto` 流式请求：

```mermaid
sequenceDiagram
  participant C as 客户端
  participant G as Gate(HTTPTransportPreHook)
  participant R as 路由器
  participant J as Jev/mock
  participant L as 账本
  participant B as Bifrost core
  participant A as AttemptGuard(PreLLMHook)
  participant E as 证据(PostLLMHook)
  participant P as mockllm
  C->>G: POST /v1/chat/completions (Key, model=auto, stream)
  G->>G: Key → grant；规范化请求；覆盖 request id
  G->>R: 请求特征与可行性
  R->>J: systemone(task_type, complexity)，800ms 截止
  J-->>R: 答案、超时或熔断
  R-->>G: 期望档位 + 来源 + 原因
  G->>L: Admit(按序候选, W) 单事务，重查 grant
  L-->>G: 选中模型或 budget_insufficient
  G->>B: 重写后的请求体
  B->>A: attempt 0：校验准入记录与模型，持久化 attempt 行
  B->>P: 流式调用
  P-->>B: delta chunks … 末帧 usage
  B->>E: 每 chunk 记录证据；末帧 usage
  E->>L: 成功且有 usage 时立即结算
  B-->>C: SSE chunks + [DONE]（或错误帧）
  B->>L: HTTPTransportPostHook → Finalize（幂等）
```

reservation 状态机：

```mermaid
stateDiagram-v2
  [*] --> held: Admit
  held --> settled: 不存在 ambiguous attempt 且至少一个 attempt 有 provider usage none_definitive 的 attempt 费用为 0
  held --> released: 所有 attempt 均为 none_definitive 或调用前中止 或清扫时没有 attempt 行
  held --> usage_unknown: 存在 ambiguous attempt 或清扫时有 attempt 行
  released --> reconciled: 宽限期后复核查到调用证据 登记 attempt 并调整补记 仅限清扫做出的释放
  usage_unknown --> settled: 宽限期后对账查到匹配的实际 usage
  usage_unknown --> provisional: 宽限期后按估算临时结算
  provisional --> reconciled: 迟到的实际 usage 自动校正 或 运维接受与调整
  settled --> reconciled: 运维调整
  settled --> [*]
  released --> [*]
  reconciled --> [*]
```

申请与 grant 生命周期：

```mermaid
stateDiagram-v2
  [*] --> pending: 工程师提交
  pending --> rejected: 经理拒绝
  pending --> approved: 经理批准
  approved --> issuing: 同一事务创建 grant 与 issue_vk outbox
  issuing --> active: 条件激活 VK 已创建或已采用
  issuing --> revoked: 签发中被撤销 VK 随即停用
  active --> revoked: 运维或 admin 撤销 同一事务写 revoke_vk outbox
  active --> expired: 到期 网关实时拒绝 清扫器标记
  rejected --> [*]
  revoked --> [*]
  expired --> [*]
```

### Interface Contracts

| Interface / mode | Consumers | Canonical artifact | Contract summary | Compatibility | Verification |
|---|---|---|---|---|---|
| 控制面 REST `/jev/api/v1`（greenfield） | 控制台（U14）、`jevctl`（U15）、e2e（U16）、运维 curl | `api/openapi.yaml`，U13 创建并负责 | JSON over HTTP；principal bearer token；错误体 `{"error":{"code","message"}}`；POST 支持带指纹的 `Idempotency-Key`；跨部门或不存在的资源统一 404 | `v1` 前缀；MVP 期间只做增量变更 | U13 的路由覆盖测试用 `yaml.v3` 结构化解析并比对已注册路由；完整 OpenAPI 校验为 `parser_unavailable`（原因：依赖集中无 OpenAPI 校验器；负责人 U13；解除条件：需要时引入校验库） |
| 推理扩展（greenfield） | OpenAI 兼容客户端、评测 | `docs/api/inference.md`，U10 负责 | `model` 为 `auto` 或 `provider/model`；网关错误码（见 U10、U17）；响应头 `x-jev-*`（U18）；规范化与控制头规则（KTD21）；SSE 错误帧语义继承 Bifrost | 在 Bifrost API 上做增量扩展 | U10、U17、U18 集成测试 |
| Bifrost 钩子语义表（greenfield，设计输入） | U10、U12、U17、U18、U19 | `docs/dev/bifrost-hook-semantics.md`，U4 负责 | 各钩子在非流式成功、带 fallback 的非流式失败、流式成功、中途错误、断连、后续插件短路时的调用顺序与可读字段 | 随 Bifrost 版本升级重新探测 | U4 钩子探针测试 |
| Jev 适配器（greenfield，内部） | 路由器（U9） | `internal/jev/jev.go`，U8 负责 | `Classify(ctx, input) → result`；类型化错误（超时、限流、过载、无效响应、熔断打开、内容不可外发） | 内部接口 | U8 用文档样例 fixture 的 httptest |
| mockllm 协议（greenfield，测试契约） | U4、U10、U15–U19 的测试与演示 | `docs/dev/mockllm.md`，U2 负责 | OpenAI chat completions 子集 + 故障标记 + 取消观测 | 仅用于测试 | U2 单元测试 |
| 运行时配置（greenfield） | `jevgw`、`jevctl` | `config/models.yaml` 与 `config/jev.example.yaml`，U3 创建与负责；principals 与角色矩阵的语义由 U13 负责 | YAML，启动时严格校验，拒绝未知键 | 增量 | U3、U13 配置校验测试 |
| 数据库 schema（greenfield） | 全部内部模块 | `internal/store/migrations/*.sql`，U5 负责 | SQLite schema、CHECK、只追加触发器 | 只前进的迁移 | U5 迁移测试 |

### Assumptions

本次范围确认已按用户授权跳过，以下推断未经用户逐项确认，均可被推翻。

- A-1. 单级审批：只有同部门经理可以审批，经理不能审批自己的申请，ops 与 admin 不参与审批（职责分离）。影响 U13；若需要多级审批则失效。
- A-2. grant 预算为一次性总额，不做周期重置；部门预算上限可选，默认不限。影响 U5、U6、U13；若要求月度预算则失效。
- A-3. auto 请求在预算不足时默认降级到更便宜的合格模型并记录原因，可按 grant 的 `budget_policy` 改为直接拒绝；显式指定模型的请求永不替换（KTD7）。若业务方要求一律拒绝则改默认值。
- A-4. 未知 usage 的宽限期 10 分钟、`tail_allowance` 512 token（KTD6）。若财务给出其他口径则调整配置。
- A-5. Key 明文只允许申请人领取一次，之后需撤销并重新申请或由运维重置领取；这只是申请人侧的流程控制，Bifrost 管理员仍可读取（KTD4、KTD12）。
- A-6. 控制面默认只监听 127.0.0.1（`-host` 可改；非回环地址只打印明文 HTTP 警告，见 KTD11），使用 `up.sh` 生成的随机 token（KTD11）。多用户部署前失效。
- A-7. grant Key 只能访问 chat completions（KTD17）。
- A-8. 显式指定模型的请求默认不配 fallback（KTD7）。
- A-9. Jev 默认使用 mock；真实 Jev 需要双开关并接受 prompt 外发（KTD8），且 Jev 的数据保留与 DPA 条款需人工确认。
- A-10. 撤销不打断已准入的在途请求，它们照常结算。
- A-11. 运维登录 Bifrost 控制台属于 break-glass 超级管理员操作（KTD11）。
- A-12. Bifrost 控制台的 playground 等未经 Gate 的入口无法调用模型（KTD3）。

### Evidence & Limitations

- Bifrost 的全部接口事实来自 `docs/research/2026-11-27-gateway-base-pov.md`：针对 commit `172617bb` 的静态源码阅读，经独立 skeptic 复核；深化阶段又由安全、数据完整性与架构三个视角对照上游源码复查（`handlers/middlewares.go`、`handlers/inference.go`、`lib/ctx.go`、`core/bifrost.go`、`core/schemas/plugin.go`、`plugins/governance/main.go`）。没有人构建或运行过上游代码，因此 wrapper 启动、请求体重写、ctx 传递、request id 覆盖、各钩子在流式与断连时的调用时机，都由 U4 的钩子探针首先实测，结论记录在 `docs/dev/bifrost-hook-semantics.md`（影响 KTD1、KTD3、KTD6、KTD13、KTD21）。
- Jev 文档于 2026-11-27 通过 WebFetch 抓取，页面经过摘要处理，JSON 样例保真度较高。拿到真实 key 后，需用原始 HTTP 再核对一次请求与响应结构（影响 KTD8、U8）。
- 2026-11-27 已在隔离环境中用 `go list -m` 核实：module proxy 上 `transports/v2 v2.6.0` 的 Origin hash 为 `172617bb045c6f43d697843c115e64f0155ed143`，其依赖的 `core v1.16.0`（`890fe26c`）与 `framework v1.13.0` 均可解析；这与上游以 `GOWORK=off` 构建发布版的方式一致（影响 KTD1、U1）。
- `.devenv/research/` 中的原始笔记已 gitignore，仅作 advisory；计划中的结论都以 POV 文档与上游路径为准。
- 项目为 greenfield，没有本地模式可循；所有实现模式取自上游 Bifrost 的源码与示例（`examples/plugins/*`、`core/streamfallback_test.go`）。

### Open Questions

均为 deferred（不阻断实施），由对应单元在实施期确认并记录结果：

- datasheet 与 model-parameters 的 JSON 结构，以及 custom provider 模型在 datasheet 中的键格式（U3、U4；退路见 KTD9）。
- `config.json` 中各段的确切键名与 `source_of_truth` 的分段行为（U4；KTD23）。
- 插件能否覆盖 ctx 中的 request id，以及哪些由请求头派生的 ctx 值在 `HTTPTransportPreHook` 之前已设置（U4；KTD13、KTD21 的退路已定）。
- 判定“请求已到达 provider”的具体证据来源（U4 探针，U17 依此实现终态矩阵）。
- Node 24.22.3 能否构建 Bifrost UI（U4；退路见 KTD15）。
- 机器人调用 admin-only 接口时会话登录与 Basic 认证哪一个被接受（U11）。
- Bifrost 的 `encryption_key` 能否让 `config.db` 中的 VK 不以明文落盘（U4；不可用则记录为偏差）。
- Bifrost 日志 API 能返回与过滤哪些字段（id、`virtual_key_id`、metadata、时间窗），以及 fallback attempt 的日志行如何对应到主请求（U4 探针；U12 的证据匹配依赖它，若缺字段则对应 attempt 一律走临时结算并记录偏差）。
- 开启 Bifrost dashboard 鉴权后，带 VK 的推理请求是否仍被放行（U4 探针）。
- wrapper 自己订阅信号进入 draining，能否与上游 Start 的信号处理并存（U19）。

### Sequencing

- 阶段 A，底座跑通与语义探针（R20）：U1 → U2 → U3 → U4。U4 记录钩子语义表之前，U10、U17、U18 不开工。
- 阶段 B，里程碑 L1（第一个闭环）：U5 → U6；U7；U8 → U9；U10 → U17 → U18；U11；U13 的 L1 端点；U16 的 L1 脚本。每个单元在 Approach 中标明哪些部分属于 L1、哪些属于加固。
- **L1 出口门槛**：`scripts/dev/up.sh` 启动本地栈后，`scripts/dev/e2e.sh` 跑通申请 → 批准 → 领取 → 流式调用（mock Jev 或静态规则路由）→ 追踪可见 → 撤销 → 调用被拒 → 部门成本显示该笔费用，最后 `jevctl ledger verify` 零漂移。门槛只要求各单元的 L1 部分完成（测试场景中标记“加固阶段”的不在其内）；门槛未过，不进入加固阶段。
- L1 已知限制：L1 没有周期清扫器（U12、U19 在加固阶段交付）；若某个请求的 Finalize 被跳过，其预留会停留在 held，`ledger verify` 不会报漂移。L1 的验证记录中注明这一限制。
- 阶段 C，L1 之后的加固：U12（对账器）与 U17 的崩溃窗口测试；U19（生命周期）；U13 的其余端点（对账、审计、成本下钻、通用幂等存储）；U14（控制台）；U15（评测与 jevctl 其余子命令）；U8 的熔断与并发上限；U5 的迁移快照与备份；每 grant 在途上限与部门上限强制；最后由 U16 完成交付文档并跑完整 e2e。

```mermaid
flowchart TB
  U1 --> U2 --> U4
  U1 --> U3 --> U4
  U1 --> U5 --> U6
  U3 --> U7
  U1 --> U8 --> U9
  U7 --> U9
  U4 --> U10
  U6 --> U10
  U9 --> U10
  U10 --> U17
  U17 --> U18
  U4 --> U11
  U5 --> U11
  U11 --> U13L1[U13 L1 端点与装配]
  U18 --> U13L1
  U13L1 --> U16L1[U16 L1 脚本]
  U16L1 --> L1{{L1 出口门槛: up + e2e + ledger verify}}
  U17 --> L1
  L1 --> U12
  U12 --> U19
  L1 --> U13H[U13 其余端点]
  U12 --> U13H
  U13H --> U14
  U13H --> U15
  L1 --> U19
  U14 --> U16F[U16 交付文档与完整 e2e]
  U15 --> U16F
  U19 --> U16F
```

### Considered and Not Built

- Redis、Postgres、Kafka：单节点 SQLite 已满足本地 MVP 的一致性需求，且用户明确排除 Kafka。证据变化条件：出现多节点部署需求。
- 客户端推理请求的幂等重放：需求只要求结算不重复生效，KTD6 已覆盖重复扣费；重放完整响应需要存储输出，与 KTD20 冲突。
- Jev 重试：800ms 截止时间内重试收益很低，失败直接走静态规则，熔断器负责持续故障。
- 类似 LiteLLM 的流式续写（主模型中途失败后由另一模型接着写）：违背 R17 的意图，并引入重复输出的风险。
- 内存账户缓存：MVP 规模下 SQLite 读取足够快；缓存会引入与撤销、结算之间的一致性问题。
- 剥离客户端的 `x-bf-*` 控制头：插件接口只能设置不能删除请求头，改为直接拒绝（KTD21）。
- 已交付输出估算的周期性落盘：改为崩溃无证据时取整个 hold（KTD6），避免每个 chunk 的写放大。

---

## Output Structure

```text
.
├── go.mod / go.sum
├── api/openapi.yaml
├── cmd/
│   ├── jevgw/            # wrapper main：Bifrost + 插件 + /jev 控制面 + 后台任务
│   ├── mockllm/          # OpenAI 兼容 mock provider
│   └── jevctl/           # CLI：评测、账本校验、备份、迁移状态、对账触发
├── config/
│   ├── models.yaml       # 模型注册表：档位、单价、上下文、能力
│   └── jev.example.yaml  # 部门、principals（不含 token）、策略、Jev、宽限期
├── internal/
│   ├── bifrostboot/      # 生成 Bifrost 配置与 datasheet，启动、挂载与安全自检
│   ├── bifrostui/        # 嵌入的 Bifrost UI 产物（gitignored，含占位）
│   ├── bifrostadmin/     # Bifrost admin REST 回环客户端
│   ├── config/           # 运行时配置加载与严格校验
│   ├── models/           # 模型注册表
│   ├── pricing/          # token 估算、最坏成本、实际成本（整数运算）
│   ├── store/            # SQLite、迁移器、仓储、审计
│   │   └── migrations/
│   ├── ledger/           # 账户、预留、分录、状态机、校验
│   ├── policy/           # 候选过滤、降级、fallback
│   ├── jev/              # Classifier 接口、HTTP 实现、mock、熔断
│   ├── router/           # 策略：jev、static、fixed
│   ├── gateway/          # Bifrost 插件：Gate、Attempt Guard、证据、Finalize、追踪
│   ├── robot/            # 签发、撤销、漂移与到期清扫、领取
│   ├── reconcile/        # 未知 usage 对账、过期预留清扫
│   ├── lifecycle/        # 启动与关闭编排
│   ├── controlplane/     # /jev/api/v1、鉴权、幂等、追踪、成本、审计查询
│   ├── mockllm/          # mock provider 实现
│   ├── eval/             # 评测运行器、校验器、报告
│   └── testutil/         # 进程内栈：临时 app-dir、mockllm、jevgw、failpoint
├── web/console/          # 零构建 SPA（嵌入到 /jev/）
├── eval/dataset.jsonl
├── scripts/dev/          # build-bifrost-ui、build、test、up、down、demo、e2e、eval
├── test/e2e/             # 驱动运行中栈的端到端测试（build tag e2e）
└── docs/                 # 启动、设计取舍、威胁模型、贡献边界、API、钩子语义、未验证项
```

---

## Implementation Units

| U-ID | Title | Key files | Depends on |
|---|---|---|---|
| U1 | Project scaffold and isolated build tooling | `go.mod`, `scripts/dev/` | — |
| U2 | Mock LLM provider | `internal/mockllm/`, `cmd/mockllm/` | U1 |
| U3 | Model registry, pricing and runtime config | `config/`, `internal/config/`, `internal/models/`, `internal/pricing/` | U1 |
| U4 | Walking skeleton and hook probe | `cmd/jevgw/`, `internal/bifrostboot/`, `internal/testutil/`, `docs/dev/bifrost-hook-semantics.md` | U1, U2, U3 |
| U5 | Store, migrations and audit | `internal/store/` | U1 |
| U6 | Reservation ledger | `internal/ledger/`, `cmd/jevctl/`（`ledger verify`） | U5 |
| U7 | Routing policy engine | `internal/policy/` | U3 |
| U8 | Jev adapter | `internal/jev/` | U1 |
| U9 | Router strategies | `internal/router/` | U7, U8 |
| U10 | Gate and admission | `internal/gateway/gate.go`, `internal/gateway/request.go`, `internal/gateway/trace.go` | U4, U6, U9 |
| U11 | Bifrost admin client and robot | `internal/bifrostadmin/`, `internal/robot/` | U4, U5 |
| U12 | Reconciler | `internal/reconcile/` | U17 |
| U13 | Control-plane API | `internal/controlplane/`, `api/openapi.yaml`, `cmd/jevgw/main.go`（L1 装配） | U11, U18（对账与审计端点另需 U12） |
| U14 | Console | `web/console/` | U13 |
| U15 | Evaluation harness and jevctl | `internal/eval/`, `cmd/jevctl/` | U13, U17 |
| U16 | Dev stack scripts and delivery docs | `scripts/dev/`, `test/e2e/`, `docs/` | L1 脚本：U11、U13 L1 端点、U18；交付文档与完整 e2e：U14、U15、U19 |
| U17 | Attempt guard, evidence and settlement | `internal/gateway/attempt.go`, `internal/gateway/finalize.go` | U6, U10 |
| U18 | Trace, correlation and response headers | `internal/gateway/trace.go`, `internal/gateway/headers.go` | U17 |
| U19 | Process lifecycle and recovery | `internal/lifecycle/`, `cmd/jevgw/` | U11, U12, U17 |

### U1. Project scaffold and isolated build tooling

**Goal:** 建立 Go module 与目录骨架，固定 Bifrost 依赖可解析，所有构建与测试脚本只在 `.devenv` 内运行。

**Requirements:** R21, R23, R24

**Dependencies:** 无

**Files:**
- 创建：`go.mod`、`go.sum`、`cmd/jevgw/main.go`（占位）、`scripts/dev/lib.sh`、`scripts/dev/build.sh`、`scripts/dev/test.sh`、`README.md`（骨架）、`docs/getting-started.md`（骨架）
- 修改：`.gitignore`（加入 `bin/`、`internal/bifrostui/ui/*` 例外占位、`eval/out/`）

**Approach:**
- module 名为 `jevrouting`；按上游 `transports/go.mod` 的版本 require `github.com/maximhq/bifrost/transports/v2 v2.6.0`、`core v1.16.0`、`framework v1.13.0` 及插件模块，复制 `mcp-go` 的 replace（KTD1）。
- 脚本统一 source `scripts/devenv/activate.sh`，设置 `CGO_ENABLED=1` 与 `-tags sqlite_static`，产物输出到 `bin/`；脚本开头检查 `JEV_ENV_ACTIVE`，未激活则自行激活，绝不调用全局工具。
- 依赖下载走隔离的 `GOMODCACHE`；首次需要网络。

**Execution note:** 这一单元主要是打包和配置，用构建冒烟证明，不写单元测试。

**Test expectation:** none -- 纯脚手架，由构建冒烟与隔离检查验证。

**Verification:**
- `scripts/dev/build.sh` 产出 `bin/jevgw`（占位）且 `go vet ./...` 通过。
- `scripts/devenv/doctor.sh` 无 LEAK；`go env GOMODCACHE` 指向 `.devenv`。
- 模块解析成功即证明 module proxy 上有固定版本；失败则按停止条件请示。

### U2. Mock LLM provider

**Goal:** 提供确定性的 OpenAI 兼容 mock provider，支持流式、usage、故障标记与取消观测（KTD10）。

**Requirements:** R20, R22；为 AE5、AE9、AE10 的测试提供能力

**Dependencies:** U1

**Files:**
- 创建：`cmd/mockllm/main.go`、`internal/mockllm/server.go`、`internal/mockllm/markers.go`、`internal/mockllm/usage.go`、`docs/dev/mockllm.md`
- 测试：`internal/mockllm/server_test.go`

**Approach:**
- 端点：`POST /v1/chat/completions`（流式与非流式）、`GET /v1/models`，以及仅供测试读取的统计接口：每个模型的调用次数，以及按请求的记录（关联 id、实际收到的模型、是否观察到取消）。
- 关联 id 由请求头 `x-jev-request-id` 携带：Gate 通过 Bifrost ctx 的额外请求头（`BifrostContextKeyExtraHeaders`）让 Bifrost 把它转发给 provider；U4 探针确认该请求头能穿过 Bifrost 到达 mockllm。
- usage 公式：prompt = ceil(UTF-8 字节 / 4) + 每条消息 3；completion = 生成的 token 数（默认按模型固定长度，`[[mock:tokens=N]]` 可覆盖）。
- 流式：先发 role delta，再逐 token 发 content delta；请求带 `stream_options.include_usage` 时，末帧携带 finish_reason 与 usage，最后发 `[DONE]`。
- 故障标记从最后一条 user 消息中解析；带 `@模型名` 后缀的标记只对该模型生效。

**Patterns to follow:** 上游 `core/streamfallback_test.go` 中 httptest SSE 处理器的写法。

**Test scenarios:**
- 非流式请求返回内容与 usage，数值符合公式。
- 流式请求依次发出 role delta、N 个 content delta、带 usage 的末帧和 `[DONE]`。
- `[[mock:status=500]]`：在任何 SSE 字节之前返回 500 JSON 错误。
- `[[mock:status=500@std-plus]]`：只有请求 `std-plus` 时返回 500，同一 prompt 请求其他模型正常返回。
- `[[mock:midstream_error_after=3]]`：发出 3 个 delta 后发送错误事件，不发 `[DONE]`。
- `[[mock:no_usage]]`：流式末帧不带 usage。
- `[[mock:ttft_ms=1500]]`：首字节延迟约 1.5 秒。
- `[[mock:hang]]`：持续不结束，直到客户端断开；统计接口显示观察到取消。
- 未知模型返回 404；`[[mock:tokens=N]]` 精确控制 completion token 数。
- 带 `x-jev-request-id` 的请求在统计接口中有对应的按请求记录（实际收到的模型、是否观察到取消）。

**Verification:** 单元测试通过；对运行中的 `mockllm` 用 curl 能看到 SSE 输出。

### U3. Model registry, pricing and runtime config

**Goal:** 定义可路由模型的唯一注册表与运行时配置，提供整数化的 token 估算与成本计算，并生成给 Bifrost 的 datasheet（KTD9）。

**Requirements:** R9（能力数据）, R14（W 计算）, R24

**Dependencies:** U1

**Files:**
- 创建：`config/models.yaml`、`config/jev.example.yaml`、`internal/config/config.go`、`internal/models/registry.go`、`internal/pricing/estimate.go`、`internal/pricing/cost.go`、`internal/bifrostboot/datasheet.go`
- 测试：`internal/config/config_test.go`、`internal/models/registry_test.go`、`internal/pricing/pricing_test.go`、`internal/bifrostboot/datasheet_test.go`（golden 文件位于 `internal/bifrostboot/testdata/`）

**Approach:**
- 每个模型条目：`id`（`provider/model`）、`tier`（取值固定为 `cheap`、`std`、`strong`，全计划统一使用这三个拼写）、`input_micro_usd_per_mtok`、`output_micro_usd_per_mtok`（整数）、`context_window`、`max_output_tokens`、`supports`（stream、tools、vision、json）、`enabled_when`（环境变量开关，KTD19）。
- 运行时配置覆盖：部门（含可选上限）、principals（id、角色、部门，不含 token）、策略（默认有效输出上限、fallback 数 N、预算与有效期上限、`budget_policy` 默认值）、Jev（模式、截止时间、门槛、映射表、熔断参数、外发开关、主机白名单）、对账（宽限期、tail_allowance、清扫阈值参数）。未知键一律拒绝。
- 估算器实现 KTD5 的保守上界（含每张图片的固定额度）；成本函数按 KTD9 只取整一次。
- datasheet 生成在实施期先读上游 `framework/modelcatalog/datasheet/types.go` 确认结构；若不可行，按 KTD9 的退路处理并记录偏差。
- 启动校验：任何可路由模型缺少定价都报错退出。

**Execution note:** 估算、成本与配置校验先写测试。

**Test scenarios:**
- 注册表加载成功；缺少单价、档位非法、id 重复、上下文窗口小于最大输出时报告具体错误。
- 运行时配置：未知键、principal 引用不存在的部门、角色非法时启动失败；示例配置中不存在任何 token 字段。
- 对英文、中文、代码、tools JSON 与带图片的样本，估算值 ≥ mockllm 公式算出的实际 prompt token。
- 最坏成本：给定 prompt 估算与有效输出上限，结果等于手算值并向上取整到 micro-USD；$0.042/Mtok 这类小单价不会被截断为 0。
- 实际成本：给定 usage，结果与手算值一致，且全程只取整一次。
- 由注册表生成的 datasheet 与 golden 文件一致；被环境变量关闭的真实模型不出现在生成结果中。

**Verification:** 测试通过；生成的 datasheet 能被 U4 中的 Bifrost 加载并计出相同费用（由 U4 证明）。

### U4. Walking skeleton and hook probe

**Goal:** `jevgw` 在进程内启动固定版本的 Bifrost，并用钩子探针实测 KTD3、KTD6、KTD13、KTD21 依赖的上游语义，结论写成语义表。完成后即达成第一阶段：底座鉴权、mock provider、流式、usage 与控制台。

**Requirements:** R20, R23, R24

**Dependencies:** U1, U2, U3

**Files:**
- 创建：`cmd/jevgw/main.go`、`internal/bifrostboot/config.go`、`internal/bifrostboot/boot.go`、`internal/bifrostboot/selfcheck.go`、`internal/bifrostui/embed.go`、`internal/bifrostui/ui/PLACEHOLDER.md`、`scripts/dev/build-bifrost-ui.sh`、`internal/testutil/stack.go`、`internal/testutil/probe_plugin.go`、`docs/dev/bifrost-hook-semantics.md`
- 测试：`internal/bifrostboot/boot_test.go`、`internal/bifrostboot/probe_test.go`、`internal/bifrostboot/config_test.go`

**Approach:**
- 配置生成遵循 KTD23 的归属矩阵：providers 中加入 `mockllm`（custom provider，`base_provider_type: openai`，`base_url` 取自配置）；所有可路由 provider `max_retries: 0`；`enforce_auth_on_inference`、`disable_content_logging`、`allow_direct_keys=false` 等安全开关按 KTD11、KTD20、KTD21 固定；不启用 MCP client、agent 模式与语义缓存；启用 logging（sqlite logstore 位于 app-dir）；`auth_config` 的 admin 用户名和密码与 `encryption_key` 取自环境变量引用；`pricing_config` 指向 U3 生成的文件；app-dir 必须显式传入（KTD18）。
- 启动序列遵循 KTD1；`/jev` 子 mux 经 `ServerRootHandler` 包装；未构建 UI 时使用占位并输出警告；启动后执行安全配置自检（KTD11）。
- `testutil.Stack` 负责创建临时 app-dir、启动 httptest 形式的 mockllm、启动 jevgw，提供 admin 会话客户端、failpoint 钩子与重启能力，供后续单元的集成测试复用。
- 探针插件（仅测试）在每个钩子记录调用顺序与可读字段，用于产出语义表。

**Execution note:** 先写一个失败的集成测试（启动 + 一次 chat）。它是 KTD1 的第一个证明；若 wrapper 启动失败，或钩子探针的结论推翻 KTD3，都触发停止条件：停下请示用户，任何上游补丁都要先经用户批准。只有探针结论是 U10、U17、U18 的门槛；U4 的其余检查（CORS、413、panic 恢复、配置字节稳定等）可以与 U5–U9 并行完成。

**Patterns to follow:** 上游 `transports/bifrost-http/main.go`（启动胶水）、`examples/plugins/llm-only`、`examples/plugins/http-transport-only`（插件形态）。

**Test scenarios:**
- 只使用生成的 datasheet、不访问外网即可启动成功。
- 经 admin 会话创建 VK 后，非流式 chat 到 mockllm 返回内容与 usage；流式 chat 返回 delta 与带 usage 的末帧。
- 按 request id 查询 Bifrost 日志，日志行的 cost 等于注册表单价 × mock usage；记录 datasheet 条目的键格式（KTD9 的门槛）。
- 发送一条包含唯一标记字符串的请求：`logs.db` 与 `/api/logs` 响应中都搜不到该字符串，但 tokens 与 cost 仍在（KTD20）。
- 生成的配置断言安全开关、`max_retries: 0` 与禁用项；连续启动两次，配置字节不变、插件顺序不变，机器人创建的 VK 与 team 不被删除（KTD23）。
- 钩子探针：被重写的请求体（model、fallbacks、max_tokens、stream_options）就是 mockllm 收到的内容；在 `HTTPTransportPreHook` 写入 ctx 的值在 PreLLMHook 与 PostLLMHook 中可见；Gate 能覆盖 request id（同一客户端 id 的两个请求在日志中 id 不同）；记录非流式成功、带 fallback 的非流式最终失败、流式成功、中途错误、客户端断开、后续插件在 PreHook 短路这六种情况下所有钩子的调用顺序；PostLLMHook 能读到 `StreamEndIndicator` 与 `BilledUsage`；`pre_builtin`、order 0 使前置钩子最先、后置钩子最后；流式响应头可经 `HTTPTransportResponseHeadersHook` 修改；记录判定“请求已到达 provider”的证据来源。
- 不带 VK 的请求返回 401 `virtual_key_required`；VK 未允许的模型返回 403；开启 dashboard admin 鉴权后，带 VK 的推理请求仍被放行。
- 日志 API 探针：记录 `/api/logs` 能返回与过滤的字段（id、`virtual_key_id`、metadata、时间窗），以及 fallback attempt 的日志行如何对应到主请求，写入语义表供 U12 使用。
- 管理面探针：admin GET 返回 VK 明文（领取协议依赖它）；Gate 经 ctx 额外请求头设置的 `x-jev-request-id` 能到达 mockllm。
- `/jev/healthz` 由包装层响应，Bifrost UI 仍在 `/` 提供服务；`/jev` handler 中的 panic 返回 500 且进程存活；超大的 `/jev` POST 返回 413；跨源预检请求被拒绝。

**Verification:**
- 集成测试与探针测试通过；`docs/dev/bifrost-hook-semantics.md` 已写出六种场景的调用顺序表与字段表，并标注与 KTD3 一致或不一致。
- 手工：启动 `mockllm` 与 `jevgw`，用 admin 凭证登录 `http://127.0.0.1:8080`，看到带费用、无内容的日志。

### U5. Store, migrations and audit

**Goal:** 建立 `jev.db`、迁移器、基础仓储与只追加的审计/账本约束（KTD2、KTD22）。

**Requirements:** R21（迁移）, R1, R13

**Dependencies:** U1

**Files:**
- 创建：`internal/store/db.go`、`internal/store/migrate.go`、`internal/store/backup.go`、`internal/store/migrations/0001_init.sql`、`internal/store/repos.go`、`internal/store/audit.go`
- 测试：`internal/store/migrate_test.go`、`internal/store/store_test.go`、`internal/store/audit_test.go`

**Approach:**
- 表：`departments`、`principals`（由配置同步，移除时标为 inactive）、`applications`、`approvals`、`grants`（含 `budget_policy`、领取状态与占位超时）、`outbox`（`issue_vk`、`revoke_vk`）、`budget_accounts`（含 `excess_micros`）、`reservations`（含价格快照、部门快照）、`ledger_entries`、`attempts`（含 `usage_state`、`dispatched_at`）、`request_traces`、`reconciliation_items`、`idempotency_keys`（含请求指纹）、`audit_log`（`actor_kind` + `actor_id`，见 KTD22）、`jev_schema_migrations`。L1 之后新增表时用新的迁移文件，不修改已应用的迁移。
- 约束：`grants.application_id` 与 `approvals.application_id` UNIQUE；`ledger_entries.idem_key` UNIQUE；状态列用 CHECK 限定取值；`budget_accounts` 上 `held_micros >= 0`、`settled_micros >= 0`，以及有上限时 `settled − excess + held ≤ limit`；`ledger_entries` 与 `audit_log` 的 UPDATE/DELETE 由触发器报错。
- 写池与只读池分离；DSN 携带全部 pragma；启动自检读回 pragma。
- 迁移器按 KTD2：整段持有写锁、失败回滚、拒绝更新版本与缺失文件（L1）；迁移前 `VACUUM INTO` 快照与备份恢复属于加固阶段。
- 字段命名直接区分凭证（key 前缀、哈希）、用量（tokens）与费用（micro-USD）（R1）。

**Test scenarios:**
- 新库依次应用全部迁移；再次运行不做任何事；（加固阶段）应用前生成了快照文件。
- 修改已应用迁移文件后启动报 checksum 不一致；数据库记录的版本比二进制新时拒绝启动；第二条语句失败的迁移回滚后 schema 与版本表不变。
- 非法状态值被 CHECK 拒绝；同一申请的第二个 grant 被 UNIQUE 拒绝；重复幂等键被拒绝；外键生效；违反账户不变量的更新被 CHECK 拒绝。
- 对 `ledger_entries` 与 `audit_log` 的 UPDATE 与 DELETE 都报错。
- 从池中新取的读写连接都读到期望的 pragma（`synchronous=FULL`、`foreign_keys=ON`、WAL）。
- 审计写入与业务状态变更在同一事务：业务事务回滚时审计行也不存在；`actor_kind=system` 的审计行不要求引用 principals。
- （加固阶段）备份后恢复到新文件，数据一致。

**Verification:** 测试通过。

### U6. Reservation ledger

**Goal:** 实现并发安全、幂等、attempt 级的预留/结算账本，覆盖 KTD5 的准入定义与 KTD6 的状态机。

**Requirements:** R13, R14, R15, R16

**Dependencies:** U5

**Files:**
- 创建：`internal/ledger/ledger.go`、`internal/ledger/accounts.go`、`internal/ledger/reservation.go`、`internal/ledger/attempts.go`、`internal/ledger/verify.go`、`internal/ledger/errors.go`、`cmd/jevctl/main.go`（只含 `ledger verify` 子命令，U15 再扩展）
- 测试：`internal/ledger/ledger_test.go`、`internal/ledger/concurrency_test.go`、`internal/ledger/property_test.go`

**Approach:**
- 操作：确保账户存在；准入（按候选顺序，事务内重查 grant 状态与过期）；登记 attempt；记录 attempt 证据；Finalize 所需的结算、释放、标记未知、临时结算、迟到 usage 校正；调整（要求 actor、reason、对账项 id，调整者不能是申请人）；余额查询；漂移校验（KTD22）。
- 全部写操作在 `BEGIN IMMEDIATE` 事务内完成，事务内不做网络调用；状态迁移用条件 UPDATE；分录幂等键遵循 KTD6；审计行在同一事务写入；时钟可注入。
- 价格快照写在 reservation 上，后续计算一律使用快照。
- 漂移校验与清扫的判定逻辑以库函数形式交付，供 L1 的 `jevctl ledger verify`、U12 与 U17 的测试直接调用。
- L1 范围：准入、attempt 登记与证据、按实际结算、全部 none_definitive 时释放、标记 usage 未知、漂移校验。加固阶段：临时结算、迟到 usage 校正、人工调整、部门账户上限。

**Execution note:** 先写测试；并发与性质测试必须在 `-race` 下运行。

**Test scenarios:**
- Covers AE5. 余量 10W 时 30 个 goroutine 各申请 W：恰好 10 个成功、20 个返回预算不足；每次操作后都满足账户不变量。
- 候选 [strong W=5, cheap W=1]、余量 3：选中 cheap 并标记为降级；`budget_policy=reject` 时只尝试期望档位。
- 没有候选放得下：返回预算不足，且不写入任何行。
- （加固阶段）部门账户上限同样生效：grant 有余量但部门没有时拒绝；部门上限为 NULL 时从不阻塞。
- 在预检查与准入之间撤销 grant：准入事务返回 `key_revoked`，不存在 reservation 行。
- Covers AE6. 同一 reservation 结算两次：第二次无副作用、余额不变；实时结算与临时结算竞争时恰好一个生效。
- 混合链：失败的主模型 attempt 带 provider 回报的 BilledUsage，fallback 成功：结算金额 = 两者实际费用之和，分录按 attempt 区分幂等键。
- 所有 attempt 均为 none_definitive：全额释放，不生成对账项。
- 实际费用低于预留时释放剩余部分；高于预留时记录 overrun、计入 excess，后续准入在无余量时被阻止。
- （加固阶段）临时结算后到达迟到的实际 usage：写入系统 adjust，最终账本合计等于实际费用，状态为 reconciled。
- （加固阶段）运维调整缺少 reason，或调整者是申请人：被拒绝；同一幂等键重复调整只生效一次。
- 准入后在调用前中止：全额释放。
- 准入与结算之间修改注册表价格：结算金额仍按快照计算。
- 性质测试：L1 随机交错准入、attempt 证据、部分 usage、overrun 与重复结算；加固阶段再加入调整与迟到 usage；之后漂移校验报告零漂移。

**Verification:** `go test -race ./internal/ledger/...` 通过。

### U7. Routing policy engine

**Goal:** 用纯函数实现 KTD7 的规范决策顺序：可行性预检查、按序候选、fallback 与排除原因，对任何期望档位来源一视同仁。

**Requirements:** R9, R10, R12

**Dependencies:** U3

**Files:**
- 创建：`internal/policy/policy.go`、`internal/policy/requirements.go`、`internal/policy/reasons.go`
- 测试：`internal/policy/policy_test.go`

**Approach:**
- 输入为 Gate 产出的规范化请求特征（prompt 估算、有效输出上限、是否需要 tools / vision / JSON、是否流式）与 grant 的范围、`budget_policy`、剩余预算快照。
- 输出：可行性结论、按序候选（每个带 W）、每个候选对应的 fallback 链、被排除候选及原因、显式模型请求的判定结果。
- 并列时先按价格、再按 id 排序，保证确定性；错误优先级为权限 → 能力 → 预算。

**Execution note:** 先写表驱动测试。

**Test scenarios:**
- grant 范围为 [cheap, std]、期望 strong：strong 因权限被排除，候选为 [std, cheap]，原因 `permission/scope_limited`。
- prompt 约 30k token：cheap（16k 上下文）因 `capability/context` 被排除；请求带 tools：cheap 因 `capability/tools` 被排除。
- Covers AE7. 期望 strong、预算只够 cheap：候选顺序为 [strong, std, cheap]；为 cheap 生成的 fallback 链不含比 cheap 更贵的模型。
- fallback 从不包含比主模型更贵的模型，数量不超过 N；显式模型请求默认没有 fallback。
- 显式请求越权模型：`model_not_permitted`；显式模型放不下预算：结论为预算不足，不替换。
- 可行性预检查：候选集为空或没有任何候选放得下时直接给出拒绝结论（不需要路由策略）。
- 没有能力满足的模型：`no_capable_model`；请求的有效输出上限超过所有模型上限时同样返回该错误。
- 同时违反权限与能力时报告权限错误。
- W 的计算包含额外 fallback attempt 的输入成本。

**Verification:** 测试通过。

### U8. Jev adapter

**Goal:** 提供可替换的 `Classifier`：按文档实现的 HTTP 版本、带故障注入的 mock 版本，以及熔断、并发上限与外发控制（KTD8）。

**Requirements:** R8, R11, R12, R22

**Dependencies:** U1

**Files:**
- 创建：`internal/jev/jev.go`、`internal/jev/http.go`、`internal/jev/mock.go`、`internal/jev/questions.go`、`internal/jev/breaker.go`、`internal/jev/egress.go`、`internal/jev/testdata/`（文档样例 JSON）
- 测试：`internal/jev/http_test.go`、`internal/jev/mock_test.go`、`internal/jev/breaker_test.go`、`internal/jev/egress_test.go`

**Approach:**
- HTTP 版本：`POST {base}/v1/systemone`，Bearer 鉴权，pin 模型版本，请求体包含 `model`、`state` 与 `questions`（choice 的 criteria 为 map，score 的 criteria 为数组）；解析 `answers` 与 `usage`；错误映射为类型化错误（超时、限流 429、过载 529、上下文超限 400、鉴权 401、校验 422、其他）。
- state 只取最后一条 user 消息，并截断到配置上限；system、tool 消息与附件一律不发送；敏感预过滤命中时返回“内容不可外发”。
- 出口控制：非 dev 模式要求 https 与主机白名单，HTTP 客户端禁用重定向与环境代理。
- 熔断器与并发上限包在适配器外层，对路由器表现为类型化错误（加固阶段）。
- mock 版本基于关键词规则给出确定答案；故障模式包括延迟、超时、指定状态码、畸形 JSON、低概率、越界答案。
- L1 范围：HTTP 版本（不发起真实调用）、mock、截止时间、类型化错误、外发控制。加固阶段：熔断器与并发上限。

**Test scenarios:**
- HTTP 请求体与请求头完全符合文档（用 httptest 捕获后断言）。
- 用文档样例 fixture 解析 choice 答案（choice、confidence、probabilities）与 score 答案（score、confidence、probabilities、legend），并记录 usage 与响应中的 `model`。
- 400（`max_tokens_exceeded`）、401、413、422（detail 列表）、429、529、500 分别映射为对应的类型化错误。
- ctx 截止时间到达时，在截止时间加一个小误差内返回超时错误。
- 畸形 JSON、缺少答案、choice 不在 criteria 内：返回无效响应错误。
- state 截断与“只发最后一条 user 消息”的规则生效；命中密钥特征的 prompt 不出现在 httptest 捕获的请求体中。
- 服务端重定向到其他主机时客户端不跟随，Bearer 不外泄；非 https 或不在白名单的 base URL 在非 dev 模式下拒绝。
- （加固阶段）连续 N 次失败后熔断打开，打开期间直接返回熔断错误且不发请求；冷却后半开放行一次探测；超过并发上限的调用立即返回限流错误。
- mock 的每种故障模式都产生对应结果；无故障时规则分类是确定的。

**Verification:** 测试通过；真实调用在没有凭证时不执行，并记录在 `docs/unverified.md`。

### U9. Router strategies

**Goal:** 为 jev、static、fixed_cheap、fixed_strong 四种策略产出路由决策（期望档位、来源、原因），Jev 不可用时回退到静态规则。

**Requirements:** R8, R11, R12, R19

**Dependencies:** U7, U8

**Files:**
- 创建：`internal/router/router.go`、`internal/router/static.go`、`internal/router/jevmap.go`、`internal/router/decision.go`
- 测试：`internal/router/router_test.go`

**Approach:**
- 路由器只在 auto 分支、且可行性预检查通过后被调用（KTD7）；显式模型请求不经过路由器。
- jev 策略：调用 Classifier，按 KTD8 的映射表和概率门槛得出期望档位；所有失败、熔断与“内容不可外发”都转为静态规则并记录原因。
- static 策略：确定性规则，按顺序判断：请求带 tools 或代码特征 → std；prompt 很长或含分析/证明类关键词 → strong；其余 → cheap。规则可配置。
- 决策记录包含原始 Jev 答案、“意图概率 ≠ 答对概率”的标注、`jev_content_sent` 与路由费用。

**Test scenarios:**
- `task_type=simple_qa`、p=0.9、`complexity=1` → cheap；coding → std；complex_reasoning 或 `complexity ≥ 3` → strong。
- p < 0.6 → `static_fallback`，原因 `jev_low_probability`；confidence 很低但概率高于门槛时仍信任（门槛只看概率）。
- Covers AE8. Jev 超时 → `static_fallback`，原因 `jev_timeout`，得到的候选经过同一套策略过滤（通过 U7 断言）。
- Jev 返回 429、529、无效响应、熔断打开或内容不可外发时，分别以对应原因码回退到静态规则。
- 静态规则：带 tools → std；长 prompt → strong；含关键词时按规则；默认 cheap。
- fixed_strong 在预算不足时也只会降级（由账本完成），绝不选比 strong 更贵的模型。

**Verification:** 测试通过。

### U10. Gate and admission

**Goal:** 实现 `HTTPTransportPreHook` 中的 Gate：grant 校验、规范化请求与控制头、路由与原子准入、请求体重写、拒绝时释放（KTD3、KTD4、KTD5、KTD21）。

**Requirements:** R3, R9, R10, R12, R14

**Dependencies:** U4, U6, U9

**Files:**
- 创建：`internal/gateway/plugin.go`、`internal/gateway/gate.go`、`internal/gateway/request.go`、`internal/gateway/manager.go`、`internal/gateway/errors.go`、`internal/gateway/trace.go`（准入时的决策快照写入；完成时字段由 U18 补充）、`docs/api/inference.md`
- 测试：`internal/gateway/gate_test.go`（使用 fake store）、`internal/gateway/gate_integration_test.go`（真实 Bifrost + mockllm，经 `internal/testutil`）

**Approach:**
- Key 提取规则与 Bifrost 一致，取 sha256 后查 grant；任何没有对应 grant 的 Key、或同一请求出现多个不同凭证值时返回 401 `invalid_api_key`。
- 规范化与控制头遵循 KTD21；路由决策遵循 KTD7 的规范顺序；准入遵循 KTD5（事务内重查 grant）。
- 准入成功后重写请求体（model、fallbacks、有效输出上限写入所有相关字段、`stream_options.include_usage: true`），覆盖 request id，写 ctx dimensions 与路由日志。
- 网关错误码：401 `invalid_api_key`、403 `key_revoked`、403 `key_expired`、403 `model_not_permitted`、403 `endpoint_not_permitted`、400 `no_capable_model`、400 `invalid_request`、402 `budget_insufficient`（响应体带剩余额、冻结额与所需 W）、503 `ledger_unavailable`（数据库异常或每请求状态容量已满时 fail closed）。错误体为 OpenAI 风格。
- 每请求状态保存在以 `jev_request_id` 为键的 manager 中（有容量上限与 TTL，带心跳供清扫器判断）；ctx 里只放 id，不放流内容（遵守上游 AGENTS.md 的规则）。
- 本单元的测试只断言准入、拒绝与预留的创建/释放；结算与 Finalize 的断言归 U17，完成时的追踪字段与响应头归 U18。

**Execution note:** U4 的钩子语义表记录之前不开工；先为 AE1、AE5 写失败的集成测试，跑在真实的进程内 Bifrost 上。

**Test scenarios:**
- Covers AE1. grant 已过期：返回 403 `key_expired`，没有 reservation 行，mockllm 收到 0 次调用。
- Covers AE2. grant 已撤销但 Bifrost VK 仍为 active：被网关拒绝。
- Covers AE3. 显式请求越权模型返回 403 `model_not_permitted`；`auto` 且 Jev mock 建议 strong、范围为 cheap/std 时使用 std。
- 直接在 Bifrost 中创建、没有 grant 的 VK：返回 401 `invalid_api_key`；同时携带两个不同凭证头：401。
- grant Key 访问 chat completions 以外的端点：返回 403 `endpoint_not_permitted`。
- Covers AE5. 30 个并发流式请求，每个带 `[[mock:ttft_ms]]` 使其在全部准入判定完成前不结束，余量只够 10 个：10 个被准入，20 个返回 402；准入阶段账本不变量成立；mockllm 恰好收到 10 次调用（全部结算后的不变量由 U17 断言）。
- Covers AE7. 预算偏低：降级到 cheap，准入快照记录 `budget_downgrade`；显式请求 strong 且预算不足时返回 402，不替换；402 响应体给出剩余额、冻结额与所需 W。
- 每请求状态容量已满时新请求返回 503，已准入的请求不受影响。
- Covers AE8. Jev mock 超时：走静态规则，准入快照中 `route_source=static_fallback`、`reason=jev_timeout`。
- 规范化：`n=2` 返回 400；`max_tokens` 与 `max_completion_tokens` 同时出现时取较小值并写回所有字段（mockllm 收到的请求体可证明）；伪造的 `x-bf-dim-grant_id`、`x-bf-parent-request-id`、`x-bf-direct-key`、`x-bf-eh-*` 返回 400；超大请求体 fail closed；客户端的 `fallbacks` 被丢弃。
- 非 dev 模式下携带任何 `x-jev-*` 请求头（包括 `x-jev-strategy`、`x-jev-mock-fault`）的请求返回 400，且不影响路由；dev 模式下只有这两个请求头生效，其他 `x-jev-*` 请求头仍返回 400。
- 可行性预检查失败的 auto 请求不调用 Jev（Jev mock 调用计数为 0）。
- 被拒绝的请求不产生 provider 调用；Gate 在准入成功后自身出错（例如请求体重写失败）时，显式调用 U6 的释放函数释放预留（准入后被 Bifrost 拒绝的情况由 U17 经 Finalize 断言）。

**Verification:** `go test -race ./internal/gateway/...` 中的 Gate 测试通过；以上集成场景在真实 Bifrost 上通过。

### U11. Bifrost admin client and robot

**Goal:** 通过 Bifrost admin REST 实现幂等签发、撤销 outbox、漂移与到期清扫，以及领取协议（KTD4、KTD12）。

**Requirements:** R2, R3, R4, R5, R6

**Dependencies:** U4, U5

**Files:**
- 创建：`internal/bifrostadmin/client.go`、`internal/robot/issuer.go`、`internal/robot/revoker.go`、`internal/robot/sweeper.go`、`internal/robot/reveal.go`
- 测试：`internal/bifrostadmin/client_test.go`（httptest 假 Bifrost）、`internal/robot/robot_test.go`、`internal/robot/integration_test.go`（真实 Bifrost）

**Approach:**
- admin 客户端：会话登录（过期时透明重登）、确保 team 存在、按名称创建/获取/更新 VK、设置 `is_active`；具体可用的鉴权方式在实施期以真实 Bifrost 验证。
- 签发器与撤销器都从 outbox 取任务，每一步可重入；采用同名 VK 前校验配置一致（KTD12）。
- 漂移清扫与到期清扫周期运行；监听器就绪后先完整运行一次（KTD23、U19）。L1 范围：签发（含 409 时校验配置后采用）、撤销 outbox、领取；漂移清扫与重置领取属于加固阶段。
- 领取协议按 KTD12；明文实时从 Bifrost 读取，不落我们的库。

**Test scenarios:**
- Covers AE4. 同一申请并发两次批准并签发：恰好一个 grant 行，Bifrost 中按名称查询也只有一个 VK。
- 在“VK 已创建、数据库未更新”处注入失败后重试：校验配置一致后采用已有 VK，grant 以同一个 vk_id 激活；已有同名 VK 配置不一致且无法修正时拒绝采用并写审计。
- Bifrost 不可用：grant 停留在 issuing，outbox 按退避重试，Bifrost 恢复后签发成功。
- VK 字段：按 provider 分组的 `allowed_models` 等于 grant 范围；`expires_at`、预算熔断值（2 倍 + 余量）、`team_id`、metadata、`disable_content_logging=true` 都正确。
- 撤销：grant 立即变为 revoked；在撤销提交后、VK 停用前注入崩溃，重启后 outbox 完成停用；签发中被撤销时条件激活失败，已创建的 VK 被停用。
- 漂移清扫：手工把已撤销 grant 的 VK 改回 active，清扫器将其再次停用；active grant 缺少 VK 时产生告警。
- 到期清扫把过期 grant 标为 expired，重复运行无副作用。
- 领取：两个并发领取只有一个成功；Bifrost 读取失败后占位回滚、申请人可重试；领取后 `audit_log`（加固阶段另含 `idempotency_keys`）中搜不到明文或 `sk-bf-` 前缀；申请人已 inactive 或 grant 非 active 时拒绝。
- 签发、撤销、领取、重置领取都有审计记录。

**Verification:** 单元测试与真实 Bifrost 集成测试通过。

### U12. Reconciler

**Goal:** 按 KTD6 处理 `usage_unknown`、迟到 usage、过期的 held 预留与成本不一致，并支持运维调整。

**Requirements:** R15, R16

**Dependencies:** U17

**Files:**
- 创建：`internal/reconcile/reconciler.go`、`internal/reconcile/bifrostlogs.go`、`internal/reconcile/sweeper.go`
- 测试：`internal/reconcile/reconciler_test.go`、`internal/reconcile/sweeper_test.go`

**Approach:**
- 周期运行（间隔可配置），也可由 `jevctl reconcile run` 触发；监听器就绪后先完整运行一次（KTD23）。
- 通过 Bifrost 日志 API 查询证据，只采纳满足 KTD6 匹配不变量的日志行；只在宽限期之后查询（日志约有 5 秒延迟）。日志 API 可用的字段以 U4 探针结论为准；缺少某个匹配字段时，对应 attempt 一律走临时结算并记录偏差。
- U17 的崩溃窗口测试在本单元完成后与本单元一起运行（它们需要清扫与对账）。
- 清扫阈值与心跳规则按 KTD6；成本一致性检查按 KTD9 的容差，超出时打开 `cost_mismatch` 对账项。
- 使用 fake 时钟与 fake 日志客户端测试。

**Test scenarios:**
- Covers AE9. 超过宽限期且 Bifrost 中没有匹配的 usage：临时结算 = min(预留, 输入 + 输出(已交付 + tail))，剩余部分释放，对账项保持 open。
- Bifrost 日志中有匹配的 provider usage：按实际结算，而不是临时结算。
- 预先植入一行 request id 相同但 VK 或 `jev_request_id` 不同、usage 很小的日志行：被忽略，临时结算金额不变，对账项标注 `evidence_mismatch`。
- 仍在宽限期内：不做任何处理，预留完整保留；manager 中仍有心跳的长流不被清扫。
- 超阈值、无 attempt 行的 held 预留：全额释放并打开复核项（宽限期后的复核见下一条）；有 attempt 但无已交付估算：临时结算取整个 hold，原因 `crash_no_evidence`。
- 清扫释放的预留（没有 attempt 行），宽限期后复核时在 Bifrost 日志中查到匹配的调用证据：登记该 attempt，以 `late_usage` 调整补记实际费用，预留转为 `reconciled`；查不到则关闭复核项，预留保持 `released`。
- 临时结算之后查到实际 usage：写入 `late_usage` 系统调整，最终合计等于实际费用。
- 多个对账器并发运行，或与实时结算竞争：恰好一次状态迁移生效（AE6）。
- 账本费用与 Bifrost 日志费用差值超过容差：打开 `cost_mismatch` 对账项，不自动调整。

**Verification:** 测试通过。

### U13. Control-plane API

**Goal:** 提供 `/jev/api/v1`：鉴权与集中角色矩阵、带指纹的幂等、申请审批、grant 管理、追踪、成本报表、对账与审计查询接口。

**Requirements:** R1, R4, R5, R6, R7, R15, R18

**Dependencies:** U11, U18（对账与审计端点另需 U12）

**Files:**
- 创建：`internal/controlplane/server.go`、`internal/controlplane/auth.go`、`internal/controlplane/roles.go`、`internal/controlplane/idempotency.go`、`internal/controlplane/applications.go`、`internal/controlplane/grants.go`、`internal/controlplane/traces.go`、`internal/controlplane/costs.go`、`internal/controlplane/reconciliation.go`、`internal/controlplane/audit.go`、`api/openapi.yaml`
- 修改：`cmd/jevgw/main.go`（L1 装配）
- 测试：`internal/controlplane/*_test.go`、`internal/controlplane/openapi_test.go`

**Approach:**
- L1 端点：`me`、`models`、`applications`（创建、列表、详情、approve、reject，reject 必填原因）、`grants`（列表、详情、reveal、revoke）、`requests`（列表、详情）、`costs/departments`（汇总）、`healthz`。加固阶段端点：`grants/{id}/reset-reveal`、成本下钻（按模型/grant）、`reconciliation`（列表、resolve）、`audit`（ops/admin 只读）、通用 Idempotency-Key 存储。
- 列表约定：`requests`、`reconciliation`、`audit` 支持按时间范围、grant、状态与 request id 筛选，使用游标分页（默认每页 50）；`costs` 默认期间为当月（UTC）。
- L1 装配：在 `cmd/jevgw/main.go` 中用真实网关插件（U10、U17、U18）替换 U4 的探针插件，在 `/jev` 子 mux 上挂载控制面，从环境读取各 principal 的 token，打开并迁移 `jev.db`，启动同步签发与监听器就绪后的最小机器人循环。U19 之后把这段装配重构为 `internal/lifecycle` 的有序生命周期（KTD23）。
- 角色矩阵集中定义：审批仅限同部门经理（ops 与 admin 不参与审批）；撤销与重置领取仅 ops/admin；追踪按三级过滤（申请人本人、本部门经理只读元数据、ops/admin 全部）；finance 只访问聚合成本；`bifrost_log_url` 仅对 ops/admin 返回；跨部门或不存在的资源统一 404。
- 预算与有效期上限来自运行时配置的策略段。
- 成本报表：从 `ledger_entries` 求和，按请求的 `admitted_at`（UTC）归属期间；调整归属原请求的期间并单列为 adjusted（同时给出 `posted_at`）；部门取准入时的快照；分为已结算、临时结算、调整、超支、在途冻结（单列且不计入合计）、`routing_cost`（平台单列）；报表读只读池的一致快照。
- 鉴权：token 哈希比较使用恒定时间；Host 头校验与同源策略按 KTD11。

**Test scenarios:**
- Covers AE4. 并发批准两次：都返回 200 且是同一个 grant；拒绝之后再批准返回 409；（加固阶段）同一 Idempotency-Key 携带不同内容返回 422。
- 自己审批自己的申请返回 403；工程师、ops、admin 审批返回 403；其他部门经理审批返回 404（跨部门资源统一 404）；拒绝时缺少原因返回 400。
- 列表筛选与游标分页：按 request id 精确找到请求；翻页不重复、不遗漏。
- 申请校验：未知模型、预算 ≤ 0、预算或有效期超过策略上限都返回 400；申请理由超过长度上限返回 400。
- reveal 只允许申请人；第二次 reveal 返回 410；reveal 响应带 `Cache-Control: no-store`。
- 运维可以撤销，工程师与经理不可以；撤销后该 Key 的调用被网关拒绝（集成）。
- 追踪：工程师只能看到自己的请求；经理只能看到本部门请求的元数据；运维能看到全部；finance 访问请求级追踪返回 403；只有 ops/admin 的详情包含 `bifrost_log_url`；详情包含路由来源、Jev 答案、候选与排除原因、目标与实际服务模型、fallback、attempts、耗时、费用与结算状态。
- 成本：各分类合计等于账本分录之和；只有 finance 与 admin 可访问；时间过滤生效；（加固阶段）一个跨越期间边界、在边界之后才临时结算的请求归属准入期间。
- （加固阶段）对账调整：缺少 reason 返回 400；使用同一 Idempotency-Key 重放时只生效一次。
- 缺少或无效 token 返回 401；Host 头不在白名单返回 421 或 403；角色矩阵用表驱动测试覆盖。
- 路由覆盖：每个已注册路由都在 `api/openapi.yaml` 中，反之亦然。

**Verification:** 测试通过。

### U14. Console

**Goal:** 在 `/jev/` 提供零构建 SPA，覆盖各角色的完整流程（KTD14）。

**Requirements:** R1, R4, R6, R7, R18

**Dependencies:** U13

**Files:**
- 创建：`web/console/index.html`、`web/console/app.js`、`web/console/api.js`、`web/console/format.js`、`web/console/views/login.js`、`web/console/views/applications.js`、`web/console/views/approvals.js`、`web/console/views/keys.js`、`web/console/views/requests.js`、`web/console/views/request-detail.js`、`web/console/views/costs.js`、`web/console/views/reconciliation.js`、`web/console/views/audit.js`、`web/console/styles.css`、`web/embed.go`、`internal/controlplane/console.go`、`docs/validation/console-walkthrough.md`（走查清单与结果）
- 测试：`web/console/tests/format.test.mjs`、`web/console/tests/trace-view.test.mjs`、`web/console/tests/keys-view.test.mjs`、`web/console/tests/reconciliation-view.test.mjs`、`web/console/tests/no-unsafe-dom.test.mjs`、`web/console/tests/contrast.test.mjs`、`internal/controlplane/console_test.go`

**Approach:**
- 组件边界：项目没有现成的设计系统，每个视图一个模块，共享 `api.js`（鉴权、错误归一化、Idempotency-Key）与 `format.js`（金额、tokens、耗时、状态文案）；视图逻辑拆成“数据 → 视图模型”的纯函数，便于不依赖浏览器测试。
- 状态矩阵：每个视图都有加载中、空、错误（带重试）、无权限（403 文案）、成功五种状态；提交时禁用按钮并为每次提交生成新的 Idempotency-Key，避免重复提交；追踪列表支持手动刷新，不做自动轮询；领取 Key 后立即展示一次、不缓存。
- 可访问性：语义化表格（`th` 带 scope）、表单控件有 label、状态消息使用 aria-live 区域、路由切换后焦点移到页面 h1、可见的焦点样式、文本对比度 ≥ 4.5:1。
- 响应式：720px 以下单列布局，宽表格放进可横向滚动的容器。
- 安全渲染与 CSP 按 KTD14；token 只放 sessionStorage；任何请求返回 401 时清空 token 并回到登录视图。
- 文案严格区分“Key（凭证）”“tokens（用量）”“预算上限/费用（USD）”（R1）；请求详情展示 Jev 免责说明；只有 ops/admin 能看到“打开 Bifrost 日志”链接。
- 角色导航与首页：engineer 看到“我的申请”“我的 Key”，首页为我的 Key；manager 看到“待审批”（含已处理历史筛选）与“本部门请求”，首页为待审批；ops 看到“请求追踪”“对账”“Key 管理”“审计”，首页为请求追踪；finance 只看到“部门成本”；admin 看到全部，但不显示审批操作（A-1）。
- 拒绝流程：经理拒绝时必须填写原因；申请人在“我的申请”中看到拒绝状态与原因。
- Key 视图按 grant 状态决定界面：`issuing` 显示“签发中”与手动刷新按钮（不轮询）；`active` 显示“领取”，ops/admin 另有“撤销”；`revealing` 显示“领取处理中”；`revealed` 禁用领取并提示“已领取，如需重置请联系运维”；`revoked` 与 `expired` 只读显示状态与原因。工程师的 Key 视图同时显示剩余额、冻结额与已结算额。
- 领取交互：在对话框中一次性展示明文，附复制按钮与“关闭后不可再看”的提示；超时或出错时提示可重试；返回 410 时提示联系运维重置领取；领取请求不带 Idempotency-Key。撤销需要确认对话框并填写原因。
- 对账视图：列表显示对账项类型（`crash_no_evidence`、`evidence_mismatch`、`cost_mismatch`、未知 usage 等）、原因、临时结算额与预留额、“估算”标记；详情提供“接受”或“调整”，调整以 USD 输入、由 `format.js` 换算为 micro-USD，原因必填，提交前的确认步骤显示差额；对 400（缺少原因）与 403（调整者是申请人）给出行内提示。
- 列表视图使用 U13 的筛选与游标分页约定。

**Test scenarios:**
- 格式化：micro-USD 转为美元字符串，tokens、耗时、状态文案正确；usage 未知、临时结算、超支与在途冻结有明确标签。
- 追踪视图模型：由追踪 JSON 生成路由原因文本、fallback 链、attempt 列表（含 usage_state）、Jev 答案与免责说明；被排除的候选按原因分组。
- 静态扫描：`web/console` 源码中不出现 `innerHTML`、`outerHTML`、`insertAdjacentHTML`、`document.write`、`eval(`、`new Function(`、`localStorage`。
- 含 `<script>` 与 `onerror` 的申请理由在视图模型中保持为纯文本（由渲染辅助函数只生成文本节点断言）。
- Key 视图模型：每个 grant 状态对应正确的可用操作与提示文案；410 映射到“联系运维重置”的提示。
- 对账视图模型：各对账项类型的标签正确；USD 到 micro-USD 的换算与差额计算正确；400 与 403 映射到对应的行内提示。
- 样式中的文字与背景颜色组合对比度均 ≥ 4.5:1（静态计算断言）。
- `/jev/` 返回 `index.html`，Content-Type、CSP、`X-Content-Type-Options`、`Referrer-Policy` 头正确；静态资源可访问；未登录时 API 返回 401，控制台显示登录视图。
- 浏览器冒烟（在 U16 执行）：以经理身份批准申请；以工程师身份领取 Key；以运维身份打开请求详情并点击 Bifrost 日志深链。

**Verification:**
- 用 `.devenv` 中的 Node 运行 `node --test web/console/tests` 通过；`go test ./internal/controlplane/...` 通过。
- 无论浏览器自动化是否可用，都按固定清单走查并把结果写入 `docs/validation/console-walkthrough.md`：每个角色的首页；批准与拒绝（含原因）；领取（含 410 提示）；撤销确认；成本中估算与已结算的标签；对账接受与调整；401 与 403 状态；仅用键盘完成批准与领取；路由切换后的焦点位置；720px 下的布局。若浏览器自动化不可用，界面部分的结论限于该手工走查。

### U15. Evaluation harness and jevctl

**Goal:** 生成四策略对比报告（KTD16），并提供运维 CLI：账本校验、备份、迁移状态与对账触发。

**Requirements:** R19, R21

**Dependencies:** U13, U17

**Files:**
- 创建：`internal/eval/dataset.go`、`internal/eval/runner.go`、`internal/eval/validate.go`、`internal/eval/report.go`、`eval/dataset.jsonl`
- 修改：`cmd/jevctl/main.go`（U6 已建，本单元增加子命令）
- 测试：`internal/eval/report_test.go`、`internal/eval/validate_test.go`、`internal/eval/runner_test.go`、`cmd/jevctl/main_test.go`

**Approach:**
- 运行器使用评测 grant 的 Key，经完整网关发送数据集，用 `x-jev-strategy` 指定策略（dev 模式），再通过控制面 API 拉取追踪，并从 mockllm 的测试统计接口读取每个 `jev_request_id` 实际收到的模型。
- 约束违规的主判定是独立观察（KTD16）：mockllm 实际收到的模型必须在 grant 范围内、能力满足、不比该请求的主模型贵，且该请求在账本中有预留；按 KTD7 重新判定追踪只作次要的一致性检查。
- 报告同时输出 JSON 与 Markdown，顶部带固定的免责声明。
- `jevctl` 子命令：`eval`、`ledger verify`、`backup`、`migrate status`、`reconcile run`。

**Test scenarios:**
- 由 fixture 追踪生成的报告与 golden Markdown 一致，且包含免责声明。
- 校验器能识别人工构造的违规：mockllm 记录中出现越权模型、比主模型更贵的 fallback、没有预留的请求；追踪与 mockllm 记录不一致时报告不一致。
- 数据集加载器拒绝缺字段或档位标签非法的行。
- 在进程内栈上用小数据集运行，生成四个策略小节，违规数为 0（集成）。
- `ledger verify` 在一致的数据库上报告零漂移；人为插入漂移（绕过仓储直接写库的测试数据）时报告非零并退出码非 0。
- `backup` 生成的文件可以被打开并通过 `ledger verify`。

**Verification:** `scripts/dev/eval.sh` 生成 `eval/out/report.md`，包含四个策略、违规为 0、带免责声明，结束时 `jevctl ledger verify` 零漂移。

### U16. Dev stack scripts and delivery docs

**Goal:** 提供一条命令启动本地栈、演示闭环与端到端测试，并完成启动文档、设计取舍、威胁模型、贡献边界、API 与未验证项文档。

**Requirements:** R20, R21, R22, R23, R24

**Dependencies:** L1 脚本：U11、U13 L1 端点、U18；交付文档与完整 e2e：U14、U15、U19

**Files:**
- 创建：`scripts/dev/up.sh`、`scripts/dev/down.sh`、`scripts/dev/demo.sh`、`scripts/dev/e2e.sh`、`scripts/dev/eval.sh`、`test/e2e/e2e_test.go`、`docs/design/architecture-and-tradeoffs.md`、`docs/design/ledger-and-reconciliation.md`、`docs/design/routing-and-jev.md`、`docs/design/threat-model.md`、`docs/contribution-boundary.md`、`docs/unverified.md`、`docs/validation/`（冒烟与走查记录）
- 修改：`README.md`、`docs/getting-started.md`、`CHANGELOG.md`

**Approach:**
- 分两次交付：L1 阶段先交付 `up.sh`、`down.sh`、`demo.sh`、`e2e.sh` 与 e2e 测试，作为 L1 出口门槛；交付文档与完整 e2e 在加固阶段最后完成。
- `up.sh`：首次运行时生成 `.devenv/run/secrets.env`（Bifrost admin 凭证、`encryption_key`、各 principal 的随机 token，权限 0600），构建（必要时先构建 Bifrost UI），后台启动 mockllm 与 jevgw，等待健康检查后打印地址（不打印凭证）；`down.sh` 停止进程。
- `demo.sh` 用 curl 依次执行：申请 → 批准 → 领取 → 流式调用 → 查看追踪 → 撤销 → 调用被拒 → 查看部门成本。
- `docs/design/threat-model.md` 写明信任边界：Bifrost 管理员可读取所有 VK 且操作不可归因；同源控制台的 XSS 风险与缓解，以及同源的 Bifrost UI 自身若有 XSS 属于接受的残余风险；Host 头校验覆盖全部路径；Jev 外发的前提与基于模式匹配的预过滤的局限；dev 模式边界；部署到本机之外时需要 TLS 终止（本期不做）。
- `docs/contribution-boundary.md` 说明：上游部分（固定版本、未修改）、我们的代码、使用的公开集成接缝、可回馈上游的候选改进（可预留的预算钩子、插件注册路由的接口、持久化的计费幂等、可删除请求头的插件接口），以及 Apache-2.0 的署名与 NOTICE 义务。
- `docs/design/ledger-and-reconciliation.md` 写明备份与恢复流程，以及恢复旧的 `jev.db` 后需要从 Bifrost 日志人工补记差额。
- `docs/unverified.md` 逐项列出：真实 Jev 调用与其数据保留条款、真实 provider 调用、缓存与分级计价未建模、Bifrost 管理面操作不可归因，以及实施期发生的偏差（例如 Node 26、datasheet 退路、encryption_key 不可用）。

**Test scenarios:**
- e2e（L1 出口门槛）：对运行中的二进制，经 HTTP 走完闭环：申请 → 批准 → 领取 → 流式调用 → 追踪可见 → 撤销 → 调用被拒 → 部门成本显示该笔费用；最后 `jevctl ledger verify` 零漂移。
- `demo.sh` 退出码为 0，输出中不包含任何 token 或凭证。
- 完整 e2e（加固阶段最后）：在 L1 闭环之上加入断连后对账、控制台关键页面可访问、评测运行，结尾 `jevctl ledger verify` 零漂移。

**Verification:** L1 阶段在干净的 `.devenv/run` 下 `scripts/dev/e2e.sh` 退出码为 0；加固阶段结束时完整 e2e 通过，文档中的命令与实际行为一致。

### U17. Attempt guard, evidence and settlement

**Goal:** 实现 Attempt Guard 咽喉点、PostLLMHook 证据收集与唯一的 Finalize 结算路径（KTD3、KTD6、KTD17）。

**Requirements:** R9, R13, R15, R16, R17

**Dependencies:** U6, U10

**Files:**
- 创建：`internal/gateway/attempt.go`、`internal/gateway/evidence.go`、`internal/gateway/finalize.go`
- 测试：`internal/gateway/attempt_test.go`、`internal/gateway/finalize_test.go`、`internal/gateway/settlement_integration_test.go`、`internal/gateway/crash_integration_test.go`、`internal/gateway/routes_integration_test.go`

**Approach:**
- Attempt Guard 按 KTD3 fail closed，通过时先持久化 attempt 行再放行。
- 证据收集只记录、不结算（带 provider usage 的成功终态除外）；判定“请求已到达 provider”的证据来源以 U4 语义表为准。
- Finalize 按 KTD6 的终态矩阵判定，幂等；由 `HTTPTransportPostHook`、流式终态后的短延迟定时器与清扫器调用；`HTTPTransportPostHook` 永不返回错误；结算写入失败时带退避重试，不影响已返回给客户端的响应。
- 本单元的测试断言 attempt 行与账本状态；追踪中的原因字段（`route_not_approved`、`bifrost_denied` 等）由 U18 断言。
- 崩溃测试使用 `internal/testutil` 的 failpoint 与重启能力；failpoint 只在带 `failpoint` 构建标签的测试构建中编译，发布构建不包含。
- L1 范围：Attempt Guard、证据收集、成功结算、全部 none_definitive 时释放、断连与无 usage 进入 `usage_unknown`。加固阶段：崩溃窗口测试（需要 U12 的清扫与对账，在 U12 完成后与 U12 一起运行）、咽喉点路由枚举测试、结算写入失败重试。

**Execution note:** 先为 AE9、AE10 与“全部 attempt 失败即释放”写失败的集成测试，并以 U4 语义表为准设计证据判定。

**Test scenarios:**
- Covers AE10. 主模型带限定标记 `[[mock:status=500@<主模型>]]`（内容前失败）：fallback attempt 返回结果，attempt 表中有 2 行，主模型 attempt 为 none_definitive 且费用为 0；主模型带 `[[mock:midstream_error_after=3]]`：客户端收到 SSE 错误帧，只有 1 个 attempt，不运行 fallback，请求进入 `usage_unknown`。
- Covers AE5（结算部分）. U10 的 30 并发场景全部结束并 Finalize 后，账本不变量依然成立，`ledger verify` 零漂移。
- 主模型在请求发出后超时（结果不明）、fallback 成功：结算金额不超过 W（W 已包含非最后 attempt 的 tail_allowance 份额）。
- Covers AE9. 慢速流式请求读到 2 个 delta 后客户端断开：reservation 变为 `usage_unknown`，对账项中的已交付估算 > 0，预留仍冻结；mockllm 统计显示是否观察到取消（记录为事实）。
- 非流式成功：reservation 结算为注册表单价 × mock usage，与 Bifrost 日志费用的差在 KTD9 容差内。
- 带 `[[mock:no_usage]]` 的流式请求正常结束：进入 `usage_unknown`，而不是按 0 结算。
- 所有 attempt 都在内容前失败：全额释放，不生成对账项。
- Bifrost governance 在准入后拒绝（VK 在 Bifrost 中被停用但 grant 仍 active）：attempt 为 none_definitive，预留被释放且余额不变（追踪原因 `bifrost_denied` 由 U18 断言）。
- Attempt Guard：在 Bifrost 中配置一条路由规则制造批准集合之外的 fallback，结果被短路且禁止后续 fallback，attempt 行记录短路原因（追踪字段由 U18 断言）。
- （加固阶段）咽喉点：枚举运行中的路由表，对每个接受 VK 的路由用 grant Key 调用，断言要么经过 Gate，要么被拒绝且 mockllm 无调用。
- （加固阶段）结算写入失败（注入 SQLITE_BUSY）：客户端仍收到成功响应，预留保持 held 并在重试后结算，期间输出高优先级告警日志。
- （加固阶段，与 U12 一起运行）崩溃窗口（failpoint + 重启进程内栈，使用 fake 时钟推进宽限期）：准入提交后、调用 provider 前崩溃 → 启动清扫判定为 `released`；流式中途崩溃 → 启动清扫立即转为 `usage_unknown`，宽限期后按 `crash_no_evidence` 临时结算整个 hold；收到 usage 后、结算提交前崩溃 → 启动清扫与对账后状态正确且无重复分录。

**Verification:** L1：非“加固阶段”标记的集成场景在真实 Bifrost 上通过，每个场景后 `jevctl ledger verify` 零漂移。加固：崩溃窗口（与 U12 一起）、路由枚举与写入失败重试测试通过。

### U18. Trace, correlation and response headers

**Goal:** 实现请求追踪写入、与 Bifrost 日志的关联，以及 `x-jev-*` 响应头（KTD13）。

**Requirements:** R18

**Dependencies:** U17

**Files:**
- 修改：`internal/gateway/trace.go`（U10 创建）
- 创建：`internal/gateway/headers.go`
- 测试：`internal/gateway/trace_test.go`、`internal/gateway/trace_integration_test.go`

**Approach:**
- 准入时的决策快照由 U10 写入；本单元在 Finalize 时补充 attempts、实际服务模型、耗时、费用、结算状态与原因字段（如 `route_not_approved`、`bifrost_denied`）；不存储 prompt 或输出原文。
- 记录 Bifrost request id 与每个 attempt 的 fallback request id；ctx dimensions 与 `AppendRoutingEngineLog` 在 Gate 中写入（U10 负责写入时机，本单元负责内容格式与断言）。
- 响应头在 `HTTPTransportResponseHeadersHook` 中由每请求状态写入。
- 本单元承接 U17 中与追踪字段相关的断言。

**Test scenarios:**
- 流式、非流式与 Gate 短路拒绝的响应都带 `x-jev-request-id`；fallback 服务的请求中 `x-jev-served-model` 与 `x-jev-target-model` 不同。
- Bifrost 日志 metadata 中有 `jev_request_id`、`route_source`、`grant_id`、`department`，routing engine log 中有路由原因。
- Covers AE11（API 层）. 追踪记录包含路由来源与原因、Jev 原始答案、候选与排除原因、目标与实际服务模型、fallback attempts、耗时、费用、预留与结算状态，以及可拼出 Bifrost 深链的 request id。
- 追踪与审计中搜不到请求里的唯一标记字符串（只有长度与估算）。
- Attempt Guard 短路的请求在追踪中记录 `route_not_approved`；Bifrost 在准入后拒绝的请求记录 `bifrost_denied`；fallback 请求的 attempts 在追踪中完整可见。

**Verification:** 测试通过。

### U19. Process lifecycle and recovery

**Goal:** 按 KTD23 编排启动与关闭，确保崩溃与重启后的恢复路径可用。

**Requirements:** R16, R20, R21

**Dependencies:** U11, U12, U17

**Files:**
- 创建：`internal/lifecycle/lifecycle.go`
- 修改：`cmd/jevgw/main.go`
- 测试：`internal/lifecycle/lifecycle_test.go`、`internal/lifecycle/restart_integration_test.go`

**Approach:**
- 启动顺序与关闭顺序按 KTD23；draining 期间新请求返回 503；在途请求等待 Finalize 有上限时间，超时的留给下次启动的清扫器。
- Start 之前只做账本类启动清扫（KTD6 的启动规则、过期 grant）；监听器就绪后再启动机器人 outbox、漂移清扫与对账器，各自先完整运行一次。
- wrapper 自己订阅 SIGINT/SIGTERM 进入 draining，与上游 Start 的信号处理并存；实测确认两者的先后与行为。

**Test scenarios:**
- 流式请求进行中杀掉进程再启动（fake 时钟）：启动清扫立即把该预留推进到 `usage_unknown`（原因 `crash_no_evidence`），推进宽限期后对账器按规则临时结算；最终 `ledger verify` 零漂移。
- 启动时有积压的 `issue_vk` 与 `revoke_vk` outbox 记录：监听器就绪后被处理，Start 之前不尝试访问 Bifrost admin REST。
- 连续重启两次：没有重复的 team 或 VK，插件顺序稳定，生成配置字节不变。
- 优雅关闭：draining 期间新请求返回 503；在途请求在上限时间内完成 Finalize；store 最后关闭（关闭后不再有写入）。
- 启动时安全自检失败（例如人为把 `enforce_auth_on_inference` 改为 false）：非 dev 模式拒绝启动，dev 模式记录 ERROR 并继续。

**Verification:** 测试通过。

---

## System-Wide Impact

- 客户端（in-scope）：OpenAI 兼容客户端把 `base_url` 设为 `http://127.0.0.1:8080/v1`，Key 为 grant VK，`model` 为 `auto` 或显式模型；不得携带 `x-bf-*` 控制头（`x-bf-vk` 除外）与 `n ≠ 1`；新增响应头与网关错误码。
- 服务端（in-scope）：`jevgw`（嵌入 Bifrost）与 `mockllm` 两个进程；所有 LLM 调用经过 Attempt Guard 咽喉点。
- API 契约（in-scope）：新增 `/jev/api/v1`；推理接口做增量扩展；Bifrost 钩子语义表作为内部契约。
- 数据（in-scope）：新增 `jev.db`（只追加的账本与审计、迁移前快照）；Bifrost 的 `config.db` 与 `logs.db` 仍归 Bifrost 所有，我们只经 admin REST 写入，日志不含对话内容。
- 运维（in-scope）：启动/停止/演示脚本、`.devenv/run/secrets.env`、端口 8080 与 18080、`jevctl ledger verify` 与 `backup`、关键告警日志（overrun、结算写入失败、Bifrost 预算熔断、漂移）。监控面板 out-of-scope：Bifrost 自带 `/metrics`，本期不搭建 Prometheus。
- 失败传播（in-scope）：任一层拒绝即拒绝；准入阶段数据库故障 fail closed；结算阶段故障不影响已返回的响应，由重试与清扫器兜底；Bifrost admin 不可用时撤销仍立即生效（grant 状态），签发与停用经 outbox 重试。
- 验证（in-scope）：带 CGO 的 Go 测试（含 failpoint 崩溃测试）、Node 内置测试、e2e、评测。
- 安全与隐私（in-scope）：对话内容不落盘（KTD20）；Jev 外发需双开关与预过滤；Bifrost 管理员可读取 VK 且不可归因；同源控制台按 KTD14 防 XSS；dev 能力只在 dev 模式生效。
- Agent/工具面（out-of-scope）：不启用 Bifrost 的 MCP client 与 agent 模式。

---

## Risks & Dependencies

| 风险 | 可能性 / 影响 | 缓解 |
|---|---|---|
| wrapper 构建失败（replace、CGO；module proxy 版本已核实可解析） | 低 / 高 | U4 最先执行；失败即停止并请示用户，in-tree 补丁只在用户批准后使用 |
| 钩子语义与静态阅读不符（请求体重写、ctx 传递、request id 覆盖、断连时的钩子） | 中 / 高 | U4 钩子探针先实测并写语义表；U10 之后的单元以语义表为准；清扫器为必需兜底；推翻 KTD3 时停止并请示用户 |
| 闭环迟迟跑不通，问题集中暴露在后期 | 中 / 高 | 里程碑 L1 在加固之前跑通闭环并作为出口门槛（Sequencing） |
| 客户端伪造 request id 污染对账证据 | 中 / 高 | Gate 覆盖 request id；对账证据四项匹配不变量；拒绝 `x-bf-parent-request-id`（KTD6、KTD13、KTD21） |
| 员工对话内容落入 Bifrost 日志 | 高（默认行为）/ 高 | 全局与每个 VK 关闭内容日志，关闭逐请求覆盖，测试断言（KTD20） |
| 同源控制台 XSS 导致 Bifrost admin 失陷 | 低 / 高 | 只用 textContent、严格 CSP、静态扫描测试、token 只放 sessionStorage（KTD14） |
| Bifrost 管理面操作不可归因 | — / 中 | admin 凭证只由机器人程序化持有；运维登录为 break-glass 并人工登记；启动安全自检（KTD11） |
| Node 24 构建 Bifrost UI 失败 | 中 / 低 | 在隔离环境中加入 Node 26 LTS（KTD15） |
| datasheet 结构复杂或键格式不匹配导致 Bifrost 记 0 费用 | 中 / 中 | U4 先证明费用一致；退路为远程 datasheet + overrides（KTD9） |
| SQLite 并发写入争用或断电丢提交 | 低 / 中 | 单连接写池 + 只读池、`synchronous=FULL`、事务内无网络调用（KTD2） |
| prompt 低估或失败 attempt 带 usage 导致 overrun | 低 / 中 | 保守估算、成本乘数归一化、overrun 指标与 excess 记录（KTD5） |
| Jev API 漂移（文档为摘要抓取） | 中 / 中 | pin `jev-1.14.0`；fixture 测试；真实调用列为未验证 |
| 员工 prompt 外发给 Jev | 中 / 高 | 默认 mock；双开关；敏感预过滤；主机白名单与禁止重定向（KTD8） |
| 无定价模型按 0 计费，绕过美元预算 | 低 / 高 | 启动时拒绝无定价的可路由模型（KTD9） |
| 恢复旧的 `jev.db` 导致预算回退 | 低 / 高 | 迁移前快照、`jevctl backup`、恢复流程要求从 Bifrost 日志补记差额（KTD2、U16） |

---

## Verification Contract

所有命令都在隔离环境内运行（脚本自行 source `scripts/devenv/activate.sh`，或用 `scripts/devenv/run.sh` 包裹）。

| 命令 | 覆盖范围 | 证明内容 | 盲区 |
|---|---|---|---|
| `scripts/dev/test.sh`（`go vet ./...` 与 `go test -race ./...`；崩溃测试另以 `-tags failpoint` 运行） | 单元测试 + 进程内集成测试（真实 Bifrost + mockllm）+ failpoint 崩溃测试 | AE1–AE10、钩子语义探针、账本不变量与性质测试、签发幂等与撤销 outbox、对账与证据匹配、三个崩溃窗口、迁移失败与备份恢复 | 真实 provider 与 Jev；多主机部署；界面渲染 |
| L1 出口门槛：`scripts/dev/up.sh` + `scripts/dev/e2e.sh` | 运行中的二进制 | 第一个闭环端到端可用，`jevctl ledger verify` 零漂移 | 加固项（对账、崩溃、控制台、评测） |
| `scripts/devenv/run.sh node --test web/console/tests` | 控制台纯函数与静态扫描 | 视图模型、格式化、无不安全 DOM API | 真实浏览器渲染与可访问性 |
| `scripts/dev/build-bifrost-ui.sh` 与 `scripts/dev/build.sh` | 构建 | 二进制与嵌入的 UI 可构建 | 运行时行为 |
| `scripts/dev/e2e.sh` | 运行中的二进制 | 经 HTTP 的完整闭环，含撤销与成本（AE4，以及 AE11 的 API 部分），结尾 `jevctl ledger verify` 零漂移 | 浏览器；真实凭证 |
| `scripts/dev/eval.sh` | 评测 | AE12 报告、零违规，结尾 `jevctl ledger verify` 零漂移 | 回答质量 |
| 浏览器冒烟（条件执行：若能在 `.devenv` 内安装浏览器自动化则执行，否则手工走查） | 控制台流程 | AE11 的界面部分 | 未执行时只能声明 API 层面已验证 |
| `scripts/devenv/doctor.sh` | 环境隔离 | 没有工具或缓存泄漏到全局 | — |

- **Product Contract 确认状态：** `unconfirmed`。它由当前用户需求引导生成，同一个模型起草了合同与计划，属于相关性限制，不代表独立的人工批准。
- **最大的未证明风险：** wrapper 方式下 Bifrost 钩子的真实语义（U4 探针，随后 U10、U17）。
- **必需的证明意图：**
  - 钩子语义探针与语义表：required（U4）。
  - 账本不变量、并发准入与性质测试：required（U6、U10）。
  - 过期、撤销、越权拒绝，以及准入事务内的撤销串行化：required（U6、U10）。
  - 审批与签发幂等、撤销 outbox 与漂移清扫：required（U11、U13）。
  - Jev 超时与熔断不绕过约束：required（U8、U9、U10）。
  - 流式不切换模型与 attempt 级计费：required（U17）。
  - 断连对账、证据匹配不变量与迟到 usage：required（U12、U17）。
  - 三个崩溃窗口的恢复：required（U17、U19）。
  - 迁移失败回滚与备份恢复：required（U5、U15）。
  - 咽喉点覆盖全部接受 VK 的路由：required（U17）。
  - 对话内容不落盘：required（U4、U18）。
  - 控制台可追踪：API 层 required（U18、U13），浏览器层 optional（未执行时限定结论）。
  - 真实 Jev 与真实 provider：deferred，负责人为用户，解除条件为提供凭证。
- **合同测试搜索：** 仓库为 greenfield，没有既有的合同测试断言这些文件；`.claude/**` 下由 spec-first 生成的运行时文件不在本计划的修改范围内。

---

## Definition of Done

- 里程碑 L1 的出口门槛已在加固开始前通过并留有记录（`docs/validation/`）。
- 每个单元的 Verification 都已达成，`scripts/dev/test.sh`、`scripts/dev/e2e.sh`、`scripts/dev/eval.sh` 都通过，`jevctl ledger verify` 零漂移，`scripts/devenv/doctor.sh` 无泄漏。
- AE1–AE12 都能映射到实际通过的测试或记录在案的走查；任何 required 证明意图都没有被遗漏。
- `docs/dev/bifrost-hook-semantics.md` 已记录，且与 KTD3 一致（或已按停止条件处理偏差）。
- 启动文档、设计取舍、威胁模型、贡献边界、API 文档与未验证项清单都已完成，且与实际行为一致。
- 上游 Bifrost 未被修改（除非用户已批准范围受限的补丁，并作为偏差记录在 `docs/unverified.md` 与 `docs/contribution-boundary.md`），依赖版本与 commit 记录在文档中。
- 仓库中没有密钥（`secrets.env` 位于 gitignored 的 `.devenv/run/`）；日志与审计中没有 Key 明文或对话内容。
- 放弃方案留下的实验性代码已全部删除，diff 中没有死代码。
- `CHANGELOG.md` 已更新。

| U-ID | 完成标志 |
|---|---|
| U1 | 构建冒烟通过；doctor 无泄漏 |
| U2 | mock 单元测试全部通过 |
| U3 | 配置、估算、成本与 datasheet 测试通过 |
| U4 | 进程内 Bifrost 集成测试与钩子探针通过；语义表已写 |
| U5 | L1：迁移、约束与触发器测试通过；加固：迁移快照与备份恢复测试通过 |
| U6 | L1：准入、结算、释放、漂移校验与 L1 性质测试在 `-race` 下通过；加固：临时结算、迟到 usage、调整与部门上限测试通过 |
| U7 | 策略表驱动测试通过 |
| U8 | L1：Jev HTTP、mock 与外发测试通过；加固：熔断与并发上限测试通过 |
| U9 | 路由策略测试通过 |
| U10 | Gate 单元与集成场景全部通过 |
| U11 | L1：签发、撤销 outbox 与领取测试及集成测试通过；加固：漂移清扫与重置领取测试通过 |
| U12 | 对账与清扫测试通过 |
| U13 | L1：L1 端点、L1 装配与路由覆盖测试通过；加固：对账、审计、成本下钻与幂等存储测试通过 |
| U14 | 控制台测试通过；浏览器冒烟或走查已记录 |
| U15 | 评测报告生成且违规为 0；jevctl 子命令测试通过 |
| U16 | L1：up、demo 与 L1 e2e 通过；加固：完整 e2e 通过且文档完成 |
| U17 | L1：Attempt Guard、证据与 Finalize 测试通过；加固：崩溃窗口（与 U12）、路由枚举与写入失败重试测试通过 |
| U18 | 追踪与响应头测试通过 |
| U19 | 生命周期与重启测试通过 |
