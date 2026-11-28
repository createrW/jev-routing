# 架构与设计取舍

本文说明本地 MVP 的整体结构、一次请求与一次 Key 生命周期经过哪些组件，以及每个关键决策选了什么、放弃了什么、代价是什么。细节分别见：

- 角色、每日额度、分级审批、Key 的开通与查看、各角色看板、智能助手与开发者看板（v0.3）：`docs/design/roles-quota-approvals.md`
- 账本、结算与对账：`docs/design/ledger-and-reconciliation.md`
- 路由与 Jev：`docs/design/routing-and-jev.md`
- 威胁模型：`docs/design/threat-model.md`
- 与上游的边界：`docs/contribution-boundary.md`
- 未验证项：`docs/unverified.md`

## 1. 概念

| 概念 | 含义 | 在系统中的载体 |
|---|---|---|
| Key（凭证） | 调用推理接口的受限凭证 | Bifrost virtual key（VK），由机器人签发；jev.db 只存 VK id、前缀与 SHA-256 |
| tokens（用量） | provider 回报的输入 / 输出 token 数 | attempt 证据与 Bifrost 日志行 |
| 预算（花费上限） | 账户可产生的美元费用上限（micro-USD） | `budget_accounts`，按预留 / 结算记账；路径账户包括 Key 的授权账户、持有人当天的额度账户与部门账户 |
| 每日额度（v0.3） | 每人每天的花费上限，基础额度加覆盖当天的临时提额，按企业时区的日期 | 日账户 `quota:<人员>:<日期>`，在准入事务里按需创建；临时提额是覆盖记录 |
| grant | 一个 Key 的授权：模型范围、有效期、预算策略；v0.3 分为默认 Key 与申请所得的 Key | `grants` 表，与一个 VK 一一对应 |
| 审批申请（v0.3） | 临时提额或新 Key 的申请，按金额解析出逐级的步骤 | `approval_requests` 与 `approval_steps`，`internal/approval` |
| 机器人 | 受限服务账号，程序化持有 Bifrost admin 凭证 | `internal/robot`，经 admin REST 管理 VK 与 team |
| Jev | 外部意图分类器，只给出分类答案，不是网关 | `internal/jev`（real / mock），由路由器调用 |

## 2. 组件与进程

```
                    浏览器（控制台 /jev/）           API 客户端（OpenAI 兼容）
                           │                                  │
                           ▼                                  ▼
┌──────────────────────────── jevgw（单进程，127.0.0.1:8080）────────────────────────────┐
│ 最外层包装：Host 头白名单（防 DNS 重绑定） → /jev 前缀分流（严格同源）                    │
│                                                                                        │
│  /jev/api/v1 控制面（internal/controlplane）      嵌入的 Bifrost v2.6.0（固定 commit）   │
│   额度 / Key / 审批 / 用量 / 异常 / 问答 / 看板     ├─ /v1/chat/completions 推理         │
│   追踪 / 成本 / 对账（按角色与数据范围）            │                                    │
│   /jev/ 控制台静态文件（web/console）               ├─ /api/* admin API 与 Bifrost 控制台 │
│                                                    └─ 插件链：jev-gateway 位于最前       │
│  jev-gateway 插件（internal/gateway）                                                   │
│   Gate（HTTPTransportPreHook）：Key → grant → 规范化 → 路由 → 原子预留 → 改写请求体        │
│   Attempt Guard（PreLLMHook）：每次实际调用必须在已批准的路由内，并先登记 attempt          │
│   证据（PostLLMHook）+ 结算（PostHook / 流式兜底定时器 / 响应头钩子）                      │
│                                                                                        │
│  审批引擎（internal/approval）、白话解释（internal/explain）、智能助手（internal/support） │
│  开发者看板（internal/devstatus，只读汇总）                                               │
│  机器人（internal/robot）── 回环 HTTP（Basic）──► Bifrost admin REST（VK、team）          │
│  对账器（internal/reconcile）── 回环 HTTP ──► Bifrost 日志 API                           │
│  账本（internal/ledger）+ jev.db（SQLite，WAL，单写连接）                                 │
└────────────────────────────────────────────────────────────────────────────────────────┘
          │ provider 调用（Bifrost）                       │ 分类请求（仅 jev.mode=real）
          ▼                                                ▼
   mockllm（127.0.0.1:18080）/ 真实 provider            Jev（api.typesafe.ai）
```

- 一个进程同时提供推理接口、Bifrost 控制台与 admin API、`/jev` 控制面与控制台。所有运行时状态在 `.devenv/run/`。
- 两个数据库：Bifrost 自己的 `config.db` / `logs.db`（VK、日志），以及我们的 `jev.db`（目录与团队、grant、outbox、账本与日账户、临时提额、审批、追踪、对账、问答、审计）。两者之间只通过 admin REST 与日志 API 交互，不跨库写。同一个 `jev.db` 只允许一个进程打开（文件锁）。

## 3. 两条主线

### 3.1 Key 的生命周期（v0.3）

1. 开通程序（机器人的一部分，启动时与每个清扫周期运行）发现某个有效、属于部门、未被停用的人员没有存活的默认 Key：同一事务内创建 grant（`kind=default`、`issuing`）、不设上限的授权账户与 `issue_vk` outbox 记录，并写审计。需要另一个 Key 时，员工提交新 Key 申请，最后一级审批通过时在同一事务里创建 `kind=applied` 的 grant。
2. 机器人先认领 outbox 任务再签发（失败则后台按退避重试）：确保部门 team → 按确定性名称 `jev-grant-<id>` 创建 VK（`allowed_models` 按 provider 分组、`expires_at`、按天重置的预算熔断值、metadata、`disable_content_logging=true`）→ 记录 VK id、哈希与前缀 → 以条件更新激活 grant。同名 409 时校验配置一致（或改为一致）后采用。
3. 所有者查看：实时从 Bifrost 读明文并核对哈希，每次写审计、按人限频；可以反复查看（v0.2 是“领取一次”）。
4. 调用：见 3.2。每个请求同时受持有人当天的额度约束。
5. AI 管理员撤销：事务内把 grant 标为 `revoked` 并写 `revoke_vk` outbox；新请求立即被 Gate 拒绝；VK 由 outbox 停用（并有漂移清扫兜底）。撤销的是默认 Key 时立即换发新的。停用某人会撤销其名下全部 Key 并停止自动开通。
6. 人员从配置里移除、失去部门或换部门时，回收程序撤销其名下全部 Key（换部门的人随后按新部门重新开通）；默认 Key 到期后下一轮换发。
7. 财务按部门查看成本；AI 管理员处理对账项与异常请求。

### 3.2 一次推理请求

1. Gate 生成服务端 `jev_request_id`（UUIDv7），覆盖 Bifrost 的 request id。
2. 识别 Key（SHA-256 → grant），校验状态、过期与端点；拒绝不允许的 `x-bf-*` / `x-jev-*` 头。
3. 规范化请求体（保留字段白名单、`n=1`、输出上限）。
4. 路由：显式模型走显式分支；`auto` 先做可行性预检查（范围、能力、预算），再由策略（fixed / static / jev）给出期望档位，按“期望档位内最便宜优先，再到更低档位”排序候选，fallback 不比主模型贵。
5. 账本在一个写事务内按顺序选第一个放得下的候选并冻结 W（`held`）：路径上的每个账户（Key 的授权账户、持有人当天的额度账户、配置了上限的部门账户）都要放得下；放不下返回 402（额度不够是 `daily_quota_exhausted`）。
6. 改写请求体（目标模型、fallback 链、输出上限、流式 usage），写追踪。
7. 每次实际调用前，Attempt Guard 校验该调用在已批准的链上并登记 attempt（不在链上或没有准入记录的一律 403，且禁止 fallback）。
8. PostLLMHook 收集证据（usage、已交付估算、错误分类）；请求结束时结算：按 attempt 终态矩阵得到 `settled` / `released` / `usage_unknown`。
9. 响应头带 `x-jev-request-id` 等；控制台与 API 按 request id 追踪。

## 4. 关键决策与取舍

| # | 决策 | 放弃的方案 | 代价 / 风险 |
|---|---|---|---|
| D1 | 底座选 Bifrost transports/v2.6.0（commit `172617bb`），以 Go 模块嵌入，不 fork | one-api（Go，渠道模型，但扩展点少、无请求级钩子）、LiteLLM（Python，功能多但进程外扩展与我们的 Go 账本组合成本高）、自研网关 | 与固定版本的内部语义耦合；钩子语义靠 U4 探针实测（`docs/dev/bifrost-hook-semantics.md`），升级底座需重跑探针 |
| D2 | 在进程内插件中做准入与结算（Gate + Attempt Guard 咽喉点） | 在 Bifrost 前面加反向代理 | 代理看不到 fallback 的每次 attempt，无法保证“每次实际调用都在批准路由内”；插件方案依赖钩子顺序与上下文传递的实测结论 |
| D3 | 自建账本（SQLite，单写连接，条件状态迁移 + 只追加分录） | 直接用 Bifrost governance 预算 | Bifrost 预算是事后累计，无法原子预留；我们保留 Bifrost 预算作为 2 倍熔断的第二道防线 |
| D4 | 预留 W = 整条已批准链的最坏成本；严格准入 `settled + held + W ≤ limit` | 按期望成本或只按主模型预留 | 接近上限时会拒绝实际花费放得下的请求（利用率换“绝不超支”）；超支只会来自 provider 回报超出上限的极端情况，并记为 excess、阻止后续准入 |
| D5 | attempt 级证据与终态矩阵；断连 / 超时 / usage 缺失进入 `usage_unknown`，宽限期后临时结算 | 断连按只收输入结算；或直接扣满预留 | 宽限期内预算保持冻结；临时结算是估算，需要对账项与人工处理入口 |
| D6 | auto 路由除能力下限外永不升到期望档位之上（KTD7，2026-11-27 修订） | 永不升档、宁可拒绝 | 期望档位及以下没有可服务的模型时只升到范围内可服务的最低档位，预算不足仍不升；代价是单个请求的费用可能高于 Jev 的判断，可用 `policy.capability_floor` 关闭（见 `routing-and-jev.md` §6） |
| D7 | Jev 只是分类器：我们定义问题与档位映射，门槛作用在 `probabilities[choice]` 上 | 让 Jev 直接选模型 | 映射表未经离线校准；mock 与静态规则同源，评测一致率有循环性 |
| D8 | 机器人经 admin REST 管理 VK，确定性命名 + outbox + 条件激活 | 直接写 Bifrost 的库 | 多一次网络往返；换来 Bifrost 内存中的治理状态同步刷新，以及崩溃后可重入 |
| D9 | 控制面用 bearer token（环境变量注入、内存只存哈希），控制台零构建、同源嵌入 | 会话 Cookie + 登录页；fork Bifrost 的 React UI | 没有 SSO；同源意味着控制台或 Bifrost UI 的 XSS 等同 admin 失陷，因此控制台严格 CSP、只用文本节点渲染 |
| D10 | 内容不落盘：Bifrost `disable_content_logging=true`，追踪只存元数据 | 保存 prompt 便于排障 | 排障只能看元数据；副作用：Bifrost 在内容隐藏行上会丢失 usage 的估算标记，对账器因此只采纳成功行的 usage |
| D11 | 单进程本地部署，SQLite | Postgres、多副本、Kafka、Java 控制面 | 不支持水平扩展与高可用（明确不在本期范围） |
| D12 | 嵌入式 Bifrost 的集成测试只在非 race 一遍运行 | 修补上游数据竞争 | 上游两处已知竞争（`docs/unverified.md`）；我们自己的并发逻辑用不依赖 Bifrost 的单元测试在 `-race` 下覆盖 |
| D13 | 容器镜像是单容器：入口脚本先在容器内的回环地址上启动 mock provider，再以网关进程替换自身；端口只发布到宿主机回环地址（2026-11-27） | 网关与 mock 各一个容器、经服务名互访；两个容器共享网络命名空间 | 上游的 SSRF 保护拒绝解析到私有网段的 provider 地址（Docker 网桥就是私有网段），除非为该 provider 打开 `allow_private_network`，我们不想为一个 mock 放宽它；共享命名空间在网关容器重启后会让 mock 失联。代价：一个容器里有两个进程（mock 只是开发用的替身，`JEV_START_MOCKLLM=0` 可以关掉）；容器内只能监听全部网卡，对外范围改由发布端口时绑定的地址决定；dev 模式要求监听回环地址，所以评测与 dev 模式在容器里不可用 |

## 5. 运行时边界与关闭顺序

- 启动（KTD23）：迁移 `jev.db`（有待应用迁移时先做 `VACUUM INTO` 快照）→ 同步目录与部门预算账户 → 生成 Bifrost 配置 → Bootstrap → 注册插件 → 安全配置自检 → 只访问数据库的启动清扫（过期 grant、held 预留）→ 监听；就绪后启动机器人（outbox、到期与漂移清扫）与对账器。
- 关闭（U19）：收到 SIGINT/SIGTERM 立即 draining（新推理请求 503 `gateway_draining`）并停止后台任务，同时持续断开从未承载过请求的连接 → 上游停止 HTTP 服务并关闭 Bifrost client → 在 10 秒内按已收集的证据结算剩余请求 → 最后关闭 store。来不及结算的由下次启动的清扫器处理。
- 关闭的上限：上游在 20 秒内没有停完（例如某个请求卡住），或者再次收到信号，就不再等它：在 5 秒内结算在途请求（来不及的留给下次启动的清扫器）、关闭 store，以非零码退出，上游自己的清理被跳过。20 + 5 秒必须小于进程管理器的强杀期限（`scripts/dev/down.sh` 为 30 秒，有测试核对这两个数字）。
- 崩溃（U17）：已用真实进程 `kill -9` 验证：重启后启动清扫把流式中断的请求转为 `usage_unknown`（`crash_no_evidence`），宽限期后按整个预留临时结算，账本零漂移。

## 6. 范围外（本期不做）

Java 控制面、Kafka、多区域、SSO、TLS 终止、真实 provider 与真实 Jev 的联调（没有凭证，见 `docs/unverified.md`）。v0.3 的每日额度用按天新建的日账户实现，不是周期性地重置预算。v0.3 本版不做的见 `docs/design/roles-quota-approvals.md` §11。

## 7. 反馈（feedback）：遗留问题与待验证项

来源：2026-11-27 收尾阶段的代码审查、计划复核与最终验证。逐项细节以 `docs/unverified.md` 为准，这里按类别汇总，供设计迭代时逐条处理。

**需要凭证才能验证（负责人：用户，解除条件：提供凭证）**

- 真实 Jev：适配器按 docs.typesafe.ai 实现，只用文档样例做过解析测试，从未发起真实请求；字段、错误格式与限流以真实服务为准，数据保留与使用条款没有审阅。
- 真实 provider（`openai/gpt-4o-mini`）：单价没有核对，没有联调。

**与设计不一致或尚未实现**

- `overrun_micros` 指标没有单独输出：计划 KTD5 写明输出该指标，本期没有指标端点，超支只记入账本的 excess，并经部门成本接口的 `excess_micros` 展示。
- 能力下限（D6）：2026-11-27 已实现（`docs/plans/2026-11-27-002-feat-capability-floor-plan.md`），规则见 `routing-and-jev.md` §6。遗留：真实 Jev 分布下的触发频率与多花的费用未知；评测校验只对工具类需求独立核对“最低可服务档位”。
- 能力下限关闭且期望档位及以下没有范围内的模型时，网关返回 403 `model_not_permitted`，错误信息却提到 `budget_policy=reject`，与实际策略无关（开启时这类请求被能力下限服务，不受影响）。

**对账与计费**

- 没有日志证据、长期停留在 provisional 的预留超过一批（默认 200 个）时，排在后面的迟到 usage 检查会被推迟；扣费仍是有上界的估算，运维可在对账页接受。
- 成本检查对日志迟迟不可见的 attempt 最多重试 10 轮；重试表与游标都在内存中，重启后从头检查。
- 缓存 token 折扣与分级计价没有建模：账本费用不低于 Bifrost 费用，差额超过 1 µ$ 时打开 `cost_mismatch`，不自动调整。
- 内容日志关闭后 Bifrost 会丢失 usage 的估算标记，对账器只采纳成功行的 usage，断连与错误行一律走临时结算（偏保守）。

**路由与 Jev**

- 外发标记偏保守：请求发出后的任何失败都记为已外发，连接被拒等可能尚未发出的失败也一样；无效响应没有可靠的 token 数，不记 routing_cost。
- `task_tier_map` 与复杂度门槛没有经过离线校准；评测中的“与合成标签一致”与 mock 同源，有循环性。

**运维与安全**

- 就绪等待失败时，机器人与对账器不会启动，也不重试，需要重启进程。
- 生产模式的关闭（2026-11-27 修复）：上游 `Start()` 里的 `Server.Shutdown()` 不带期限，空连接或卡住的请求都会让它一直等。现在收到信号后持续断开从未承载过请求的连接，并设 20 秒兜底：到期仍未停就先结算并关闭账本再以非零码退出。兜底路径会跳过上游自己的清理，细节与未验证的部分见 `docs/unverified.md`。
- 幂等键：处理中超过 2 分钟仍未回写的记录视为中断，同一 key 可以接管重做；提交审批申请若在提交后、回写前崩溃，重做会多出一条审批中的申请。
- principal token 没有有效期，泄露后的轮换方式是修改 `secrets.env` 并重启；以非回环地址监听时只打印明文 HTTP 警告，不做 TLS。v0.3 起 Key 可以反复查看，令牌泄漏等于 Key 泄漏（显式接受的残余风险，见威胁模型）。

**v0.3 新增（2026-11-28）**

- 智能助手是规则问答，内嵌数据集上的识别率（98.4%）与规则同源；问题去敏只识别凭证类特征，不识别个人信息；转人工不对接外部系统。
- 部门月度成本按 UTC 归属，每日额度按企业时区，两者在月初月末前后有几小时的差异；修改基础额度从第二天新建的日账户起生效。
- `policy.max_grant_budget_micro_usd`、`policy.max_grant_validity` 与 `policy.default_budget_policy` 是 v0.2 的配置，v0.3 只做校验、不再生效（新 Key 申请的有效期固定为 1–30 天，降档策略改由 `provisioning.default_budget_policy` 决定）。
- 人员与组织改在配置文件里，改动需要重启；从移出配置到 Key 被撤销之间有窗口，紧急情况用 AI 管理员的“停用”。
- 审批没有超时上报与代理审批人；AI 管理员可以停用任何人员，只记审计。
- Bifrost 管理面与员工推理入口共用同一个监听器，admin 登录没有失败限速；只在单机回环部署下可接受，对外部署前需要独立的管理端口或来源限制。

**计划文档的已知残余（第 3 轮复核的 P2；计划已标记 completed，不再改写）**

- KTD12 与 KTD23 写的是“经回环地址调用”，实现按实际绑定的地址回连（只绑定具体地址时用该地址）。
- KTD3 的“带 usage 的成功终态立即结算”例外，应限定为此前没有 ambiguous attempt；实现中所有结算都经同一个幂等 Finalize，按终态矩阵判定。
- U4 执行说明与 KTD9 对准入单元开工门槛的表述不一致（历史排期问题，不影响现有实现）。
