---
title: Role Portals, Daily Quota and Tiered Approval - Plan
type: feat
date: 2026-11-27
status: completed
artifact_contract: spec-unified-plan/v1
artifact_readiness: implementation-ready
product_contract_source: spec-plan-bootstrap
execution: code
---

# Role Portals, Daily Quota and Tiered Approval - Plan

## Goal Capsule

- **目标：** 企业里每个员工被分配进系统就能直接用 AI，不用申请；花费按人按天封顶（默认每天 $25），额度不够时按金额走分级审批，通过即生效、到期自动恢复。团队负责人、部门负责人、企业管理层、企业 AI 管理员、开发人员、财务各自有能完成本职工作的看板；路由内部细节（Jev）只有开发人员能看到。
- **推荐做法：** 每日额度做成账本里的“每人每天一个预算账户”，挂在现有的多账户原子准入路径上（KTD1）；Key 改为按人自动开通，员工可重复查看（KTD5、KTD6）；新增独立的分级审批引擎，最后一级通过时在同一事务内生效（KTD7、KTD8）；角色改名并把权限改为“按路由声明、默认拒绝”（KTD3）；开发者看板只汇总各组件的只读状态（KTD11）；问答机器人基于系统数据确定性回答（KTD12）。同时修复审计确认的并发与防御性问题（KTD15）。
- **权威顺序：** 用户本轮指示（2026-11-27）> 本计划 Product Contract > 已完成计划 `docs/plans/2026-11-27-001-feat-enterprise-llm-gateway-jev-routing-plan.md`、`docs/plans/2026-11-27-002-feat-capability-floor-plan.md` 中未被本计划修订的决策（先预留后结算、对账、能力下限、Docker 运行方式）。
- **决策焦点：** 每日额度的账户模型与日期归属（KTD1、KTD2）；提额如何生效与自动恢复（KTD4）；审批链如何解析与防止自批（KTD7）；可重复查看 Key 的安全补偿（KTD6）；需要重建被外键引用的表的迁移（KTD13）。
- **验证焦点：** 并发准入不超过当日额度；同一申请并发审批只生效一次；角色 × 接口矩阵与字段过滤由服务端测试证明；从 v0.2 数据库迁移不丢数据且外键完整；端到端闭环与 Docker 验收覆盖“自动发 Key → 调用 → 提额审批 → 生效 → 撤销”；路由评测零违规；问答意图评测达标。
- **最大风险或边界：** 数据库迁移要在关闭外键检查的事务里重建 `principals`、`grants`、`budget_accounts`；范围大（14 个单元），要靠严格的依赖顺序与每个单元自带的测试控制；不保存 prompt 与输出，按 session 查看对话不在本版。
- **停止条件：** 实现中若发现每日额度必须放宽账本不变量（`settled − excess + held ≤ limit`）、审批需要绕过同事务生效、或迁移无法在快照与外键校验下安全完成，停止并回到规划。
- **执行概况：** `execution: code`，Deep 深度，14 个实现单元（见 Unit Index）。基础单元（U1–U3）先做并提交到工作分支，之后的单元按依赖分批推进。
- **收尾归属：** `spec-work` 执行与收尾。用户长期授权：提交用 `zy` 身份；落地后自动推送 `main` 与新标签（本版 `v0.3.0`）；仓库保持私有。

---

## Product Contract

### Summary

把控制台从“员工逐个申请 Key、经理逐个审批”改为“按角色分工的企业 AI 门户”。员工被分配进系统时自动拿到 Key 和每天 $25 的额度，可以随时查看与复制 Key；额度不够时提交提额申请，由团队负责人、部门负责人、企业管理层按金额层层审批，通过后自动生效、到期自动恢复。管理者看团队与成员每天的用量并处理审批；企业 AI 管理员管理 Key 分配、处理异常请求，并由问答机器人分流员工的常见问题；开发人员有一个开发者看板，看路由细节和系统运行状况。

### Problem Frame

v0.2.1 的模型是“先申请、再审批、再领取”：每个员工都要申请 Key，部门经理逐个审批，Key 的明文只显示一次。对全员推广 AI 的企业，这带来四个问题：

- 摩擦与工作量：员工要先申请才能用，审批人的工作量与员工数成正比；经理只有一层，经理自己的申请没有人能批。
- 花费控制粒度不对：预算挂在每个 Key 上，没有“每人每天”的封顶，企业无法按人均、按天控制支出；临时需要更多额度时，只能再申请一个 Key。
- 信息暴露给不需要的人：Jev 分类、候选与排除原因对运维、经理都可见，既让非技术角色困惑，也是不必要的暴露。
- 运营与排障缺工具：员工遇到被拒、额度用完只能找人；开发人员看不到端口、并发、数据库、后台任务等运行状况，只能翻日志与数据库；管理者看不到团队按天的用量。

### Actors

- A1. 员工（`employee`）：企业里使用 AI 的人；属于某个部门，通常也属于某个团队。
- A2. 团队负责人（`team_lead`）：一级审批人，范围是本团队。
- A3. 部门负责人（`dept_head`）：二级审批人，范围是本部门。
- A4. 企业管理层（`executive`）：三级审批人，范围是全企业；不属于部门。
- A5. 企业 AI 管理员（`ai_admin`）：管理 Key 分配、处理异常请求与对账、运营问答机器人与转人工队列、查看审计。
- A6. 开发人员（`developer`）：维护本系统的人；看开发者看板与所有请求的路由细节。
- A7. 财务（`finance`）：看部门成本汇总。
- A8. 平台管理员（`admin`）：看到 AI 管理员、开发人员与财务的全部页面；不参与审批。
- A9. 系统：自动开通与回收 Key、问答机器人、对账器。

属于某个部门的人（A1–A3，以及被配置了部门的 A5–A8）同时是“AI 用户”：拥有 Key、每日额度与个人页面，可以提交自己的提额与新 Key 申请，这与他们的管理或运营角色并存。是否是 AI 用户只看有没有部门，与角色无关。

### Requirements

**角色与可见范围**

- R1. 系统有八种角色（A1–A8），每个角色登录后看到为它准备的看板；导航由服务端返回的能力集合决定。
- R2. AI 用户另有个人页面：我的 AI（Key、今日额度、近期用量）、我的申请、我的请求、智能助手。
- R3. Jev 路由细节（路由策略、路由原因、期望档位、Jev 分类、候选与排除原因、Jev 外发与路由费用）只对开发人员与平台管理员可见；其他角色看到的请求只有结果（是否放行、目标与实际模型、耗时、费用、结算状态、被拒原因的白话解释）。服务端按角色过滤字段，不依赖前端隐藏。
- R4. 数据范围：员工只看自己的；团队负责人看本团队；部门负责人看本部门；企业管理层、AI 管理员、开发人员、平台管理员看全部请求（只有后两者含路由细节）；财务只看部门汇总，看不到申请、Key 与单个请求。

**Key 与每日额度**

- R5. 人员出现在组织配置中且属于某个部门时，系统自动为其签发一个默认 Key，归属该人员与其部门；人员不需要任何操作。默认 Key 到期后自动换发新 Key。
- R6. Key 的所有者可以随时查看与复制自己的 Key，次数不限；每次查看都记审计，并受频率限制。其他人（包括 AI 管理员）看不到别人的 Key 明文。
- R7. AI 用户需要额外的 Key 时提交新 Key 申请（模型范围、有效期、用途），经审批通过后自动签发。
- R8. 每个 AI 用户每天有一份额度（默认 $25，可配置），按企业时区每天 0 点刷新；他名下所有 Key 共用这份额度；在途请求按最坏情况先冻结，结算后按实际费用计入。
- R9. 额度放不下请求时，优先降到更便宜的档位；仍放不下时拒绝，返回明确的错误码、当天已用与剩余额度和重置时间。
- R10. 人员从组织配置中移除、停用或不再属于任何部门时，其名下所有 Key 自动撤销，且不再自动换发。

**分级审批**

- R11. AI 用户额度不够时提交提额申请：每天增加的金额、持续天数（1–30）、理由。
- R12. 审批分三级：团队负责人（一级）、部门负责人（二级）、企业管理层（三级）。一个申请需要几级由金额决定（提额总额 = 每天增加额 × 天数），阈值可配置；新 Key 申请默认只需一级。
- R13. 逐级审批：上一级通过后才流转到下一级；任何一级驳回即结束，驳回必须填写原因。申请人不能审批自己的申请；某一级没有可用的审批人（缺失或就是申请人本人）时，这一级交给更高一级；三级都没有可用审批人时拒绝提交并说明原因。
- R14. 最后一级通过时自动生效：提额立即作用于当天额度，覆盖从通过当天起的申请天数，到期后自动恢复为默认额度；新 Key 自动签发。每一级的决定与生效结果都留审计。
- R15. 申请人可以看到每一级的进度，并可以撤回仍在审批中的申请。

**管理层看板**

- R16. 审批看板：列出轮到我审批的申请（申请人、团队、类型、金额、理由、该人员今天与近 7 天的用量、已经过的层级），可以通过或驳回；可以查看我处理过的历史。
- R17. 用量看板：团队负责人看本团队、部门负责人看本部门各团队、企业管理层看全部团队；按天展示每个团队的总用量与团队内每个人的用量（默认最近 14 天，最多 31 天），并给出额度使用率。

**企业 AI 管理员看板**

- R18. Key 分配：列出全部人员与他们的 Key（默认或申请所得）、状态、今天的额度使用；可以撤销单个 Key（默认 Key 被撤销后自动换发）、停用某人（撤销其全部 Key 且不自动换发）、重新开通（解除停用并签发默认 Key）。每个操作都要填写原因并留审计。
- R19. 异常请求：按类别统计与列出近 N 天的异常（额度用完、预算不足、模型不在范围、Key 已撤销或过期、限流、上游全部失败、由 fallback 完成、Jev 回退到静态规则、用量未知），每条附白话解释；用量未知的请求在对账页处理（沿用现有的接受与调整）。
- R20. 智能问答：AI 用户提问，机器人基于系统数据回答常见问题（今天的额度、某个请求为什么被拒、怎么提额、我的申请进度、怎么查看 Key、怎么申请新 Key、可用模型与价格、近期用量）；答不了或用户要求时生成转人工记录。AI 管理员看到问答统计、对话与转人工队列，并可以把记录标记为已转交。人工处理在另一个系统，本系统只保留转交记录。

**开发者看板**

- R21. 开发者看板展示：服务与监听地址（网关端口、控制面与控制台路径、mock provider 与 Jev 的地址）、并发（全局在途、在途最多的 Key、每个 Key 的上限、Jev 并发与熔断状态）、服务器（版本、启动时间与运行时长、Go 版本、内存、goroutine 数）、数据库（文件与大小、日志模式、迁移版本、主要表的行数、待处理对账项）、后台任务（签发与撤销队列、自动开通、对账器最近一次运行）、模型注册表、配置开关、安全态势、最近一段时间的流量统计、最近一次路由评测与问答意图评测的结果。看板不展示任何密钥或 token。
- R22. 开发人员能看到所有请求的路由细节（R3）。

**延续与约束**

- R23. 系统仍然不保存 prompt 与输出原文；问答机器人只保存员工在问答框里输入的文字，并先去掉疑似密钥的内容。
- R24. 现有能力保持：先预留后结算的账本与零漂移校验、对账、部门成本与部门预算上限、能力下限、四策略路由评测、Docker 运行方式。

### Acceptance Examples

- AE1（R8、R9）：Alice 今天已用 $24.50，另有 $0.30 在途冻结。新请求被判为强档，强档冻结额 $0.80 放不下，降到标准档（冻结 $0.15）后放行。若标准档和便宜档也放不下，返回 402 `daily_quota_exhausted`，响应里有当天已用、剩余与重置时间（企业时区次日 00:00）。
- AE2（R11、R12、R14）：Alice 申请每天 +$20、持续 3 天（总额 $60，不超过一级阈值）。团队负责人 Erin 通过后立即生效：今天额度 $45，接下来两天也是 $45，第四天恢复 $25。
- AE3（R12、R13）：Alice 申请每天 +$50、持续 6 天（总额 $300）需要两级。Erin 通过后流转到部门负责人 Bob；Bob 驳回并填写原因，申请结束，Alice 在“我的申请”里看到驳回原因与两级的进度。
- AE4（R13）：团队负责人 Erin 自己申请一级额度：一级审批人只有她本人，交给部门负责人 Bob。部门负责人 Bob 自己的申请交给企业管理层 Grace。
- AE5（R13）：Erin 双击“通过”，或两个一级审批人同时操作同一申请：只记一次决定，另一次返回“申请状态已变化”。
- AE6（R5、R10）：新员工 Ivan 加入配置并重启后自动获得默认 Key；从配置中移除并重启后，他名下的 Key 全部撤销，之后的调用返回 403 `key_revoked`，也不会再被自动换发。
- AE7（R18）：AI 管理员停用 Alice：她的 Key 立即失效且不会自动换发；“重新开通”后系统为她签发新的默认 Key。AI 管理员只撤销 Alice 的默认 Key（不停用）时，系统自动为她换发一个新的默认 Key。
- AE8（R3、R4）：员工、团队负责人、AI 管理员打开同一个请求的详情，响应里没有路由原因、Jev 分类与候选；开发人员打开时这些都在。
- AE9（R20）：Alice 问“我刚才的请求为什么被拒了”，机器人找到她最近一次被拒的请求，回答“今天的额度已经用完（$25.00），北京时间 00:00 重置；需要更多额度可以提交提额申请”。她问一个机器人不懂的问题，机器人说明答不了并提供转人工；她点转人工后，AI 管理员的转人工队列里出现这条记录。
- AE10（R17）：团队负责人 Erin 打开用量看板，看到基础设施组过去 14 天每天的总用量，以及 Alice、Devin 每人每天的用量；看不到算法研究部的任何数据。

### Success Criteria

- 新员工不需要任何申请就能调用（AE6）。
- 花费按人按天封顶，并发准入下不超过当日额度（并发测试证明）。
- 审批按金额分级流转；自批、跨范围审批与并发重复审批都被拒绝（AE3–AE5）。
- 路由细节只对开发人员与平台管理员可见（服务端测试证明，AE8）。
- 每个角色的看板在真实运行的控制台上可用（端到端测试与 README 截图）。
- 生产四要素各有证据：评测（路由评测零违规、问答意图评测达标）；可观测（开发者看板、追踪带团队与额度日期、控制面请求 ID）；部署（Docker 验收通过、v0.2 数据库可迁移、就绪检查）；安全（权限默认拒绝、字段过滤、查看 Key 与问答限频、审计）。

### Scope Boundaries

- Deferred for later:
  - 按员工与 session 查看对话消息（需要保存内容、保留策略与授权，用户已明确本版不做）。
  - 审批超时自动上报、代理审批人、额度结转。
  - 与 HR 系统同步人员与配置热加载（本版用配置文件，改动需要重启）。
  - 对接外部人工客服系统、问答机器人接入大模型。
  - 指标端点（Prometheus、OpenTelemetry）、追踪与审计的保留策略、按模型或按 Key 的成本下钻。
- Outside this product's identity: 多地域部署、Java 控制面、Kafka（沿用初版约束）。

### Key Decisions

- 每日额度按人、跨 Key 共享，而不是按 Key 设预算：控制人均花费，申请额外的 Key 不增加额度。（Governs R7、R8）
- 提额是临时的，到期自动恢复为默认额度：防止例外变成常态。（Governs R11、R14）
- Key 可以重复查看（用户指示）：用“仅所有者、每次审计、频率限制、明文不落库”补偿“只显示一次”的安全性；被放弃的方案是保留“只显示一次”，它与用户要求的“查看复制”冲突。（Governs R6）

### Dependencies

- 现有账本的多账户原子准入（`internal/ledger/reservation.go`）与结算按 `accounts_json` 回写的机制。
- Bifrost 虚拟 Key 的预算支持按天重置（`reset_duration: 1d`，见 Bifrost framework 的 `configstore/budget_test.go`）。

### Sources

- 用户 2026-11-27 的指示（本轮对话）。
- 架构摸底与规范审计：`.spec-first/workflows/spec-plan/jev_routing/plan-2026-11-27-003/research/`（本地运行产物，不入库；关键结论已落到本计划的 Evidence & Limitations）。
- `docs/design/architecture-and-tradeoffs.md`、`docs/design/ledger-and-reconciliation.md`、`docs/design/routing-and-jev.md`、`docs/design/threat-model.md`、`docs/unverified.md`。

---

## Planning Contract

### Key Technical Decisions

- KTD1. **每日额度是账本里的“每人每天一个预算账户”。** 账户 id 为 `quota:<人员>:<YYYY-MM-DD>`，`owner_kind='quota'`，在准入事务里按需创建（`INSERT … ON CONFLICT DO NOTHING`），上限 = 基础额度 + 覆盖当天的有效提额。准入把它与授权账户、部门账户一起放进路径账户（`accounts_json`），沿用“候选按顺序找第一个放得下的”与结算按 `accounts_json` 回写，因此降档、冻结、结算、对账、零漂移校验都不需要新机制。架构取向：extend（账本已经拥有多账户原子准入）。被放弃的方案：在账本之外另建额度计数表并在准入前检查——它与结算、对账是两份真相，并发下会超支。
- KTD2. **额度日期按企业时区、以准入时刻归属。** 日期由账本时钟加配置的时区算出（默认 `Asia/Shanghai`，二进制内嵌时区数据以免容器缺少 tzdata）；跨午夜的请求、事后的临时结算与人工调整都计入准入当天的账户。用量看板与额度用同一个“天”。部门月度成本仍按 UTC 归属（现有行为），这一差异写进文档。
- KTD3. **角色改名，权限按路由声明、默认拒绝。** 新角色：`employee`、`team_lead`、`dept_head`、`executive`、`ai_admin`、`developer`、`finance`、`admin`；旧值迁移映射为 `engineer→employee`、`manager→dept_head`、`ops→ai_admin`。控制面注册每条路由时声明允许的角色集合，未声明的角色一律 403；处理函数里再做数据范围检查。新增“角色 × 路由”矩阵测试。`/me` 返回能力集合，控制台导航据此生成（不再在前端写死角色名）。
- KTD4. **提额以“覆盖记录”实现，到期自然恢复。** 审批通过时写一条覆盖记录（每天增加额、起止日期），并在同一事务里把当天已存在的日账户上限改为新值；以后各天的日账户在创建时按覆盖记录计算上限，到期后新账户不再包含它，所以“自动恢复”不需要定时任务。单人每天的有效增加额合计不超过配置上限（默认 $200），在提交与生效时都校验。
- KTD5. **Key 分为默认 Key 与申请所得的 Key，默认 Key 由开通程序保证“每人恰好一个”。** `grants` 增加 `kind`（`default`/`applied`）；数据库用部分唯一索引保证每人最多一个签发中或有效的默认 Key。开通程序（机器人的一部分）在启动时与每个清扫周期运行，为“有效、属于部门、未停用、没有存活默认 Key”的人员排入签发；人员停用、移除或失去部门时撤销其全部 Key。停用状态记在人员上，目录同步不覆盖它。默认 Key 与申请所得 Key 的授权账户都不设上限，每日额度是按人封顶的唯一手段，因此配置里不提供关闭每日额度的开关（避免误关后全员 Key 不限额）。每个 Key 的预算策略（`downgrade`/`reject`）含义不变：额度不足时是否降档。
- KTD6. **可重复查看 Key，以补偿措施代替“只显示一次”。** 查看接口只允许 Key 的所有者，每次实时从 Bifrost 读取并与库中哈希比对，每次写审计 `grant.reveal`，并按人限频（默认每分钟 10 次，超出返回 429 与 `Retry-After`）；明文不落库、不进幂等存储、响应带 `no-store`。领取状态机与“重置领取”接口删除。控制台登录令牌是不过期的静态令牌，因此“令牌泄漏等于 Key 泄漏”：本版显式接受这一残余风险，并加一项检测手段——“我的 AI”页面向所有者展示每个 Key 最近的查看记录（时间与次数），发现异常可以找 AI 管理员撤销；令牌过期与轮换留到后续版本，写进威胁模型与未验证清单。（directive，已在规划时复核：保留用户要求，见 Product Contract Key Decisions。）
- KTD7. **分级审批是一个新的领域边界（`internal/approval`）。** 申请（`approval_requests`）与步骤（`approval_steps`）两张表；提交时按金额阈值算出需要的层级，再按申请人的组织位置把每一级解析为一个审批范围（一级：申请人的团队；二级：申请人的部门；三级：全企业），排除申请人本人后无人可批的层级上移到更高一级，去重后得到步骤列表；三级都无人可批则拒绝提交。这样总能达到金额所需的最高层级或更高；申请人本身处于较高层级时，审批人数可能少于层级数（例如团队负责人的两级申请只需部门负责人一步）。决定时校验决定人的角色与范围匹配当前步骤且不是申请人；状态更新带“当前步骤”条件，并发或重复的决定只有一次生效，其余返回 409。架构取向：new（现有 `applications` 单级审批若扩展成多级，会把两种流程混在一个处理函数里；旧接口删除，旧数据保留为历史）。
- KTD8. **最后一级通过时在同一事务内生效。** 生效由类型对应的执行器完成：提额执行器写覆盖记录并更新当天日账户上限；新 Key 执行器复用 `robot.EnqueueIssue`（插入授权、授权账户、签发任务）。生效失败则整个决定回滚，申请仍停在最后一步，审批人可以重试；不存在“已通过但未生效”的中间态。新 Key 的 Bifrost 签发在事务提交后由机器人完成（与现状一致）。
- KTD9. **用量与异常从现有数据派生。** 每人每天的用量直接读日账户（已结算含临时结算与调整、冻结、上限）；团队与部门按日账户上记录的团队与部门快照聚合。异常请求从请求追踪按时间窗口与条件派生。白话解释由一个服务端的解释函数统一生成，供异常列表、请求详情与问答机器人共用，控制台只显示服务端给出的文字。
- KTD10. **请求追踪按角色过滤字段。** 控制面组装追踪视图时，非开发人员与非平台管理员拿到的视图不含路由策略、路由原因、期望档位、候选、Jev 分类、Jev 外发与路由费用；Bifrost 日志链接只给 AI 管理员、开发人员与平台管理员。过滤在服务端完成，测试逐角色断言字段集合。
- KTD11. **开发者看板只汇总只读状态快照。** 新包 `internal/devstatus` 是薄的汇总层：各组件各自提供只读的状态方法（网关在途、Jev 熔断与并发、机器人队列与最近运行、对账器最近一次报告、数据库统计、注册表与配置），汇总层只做组装、5 秒缓存与脱敏（路径显示为相对路径，凭据只显示“是否已配置”）。看板不触发任何写操作。
- KTD12. **问答机器人是确定性的意图规则加数据查询（`internal/support`）。** 意图按关键词规则识别（中文与英文），回答由查询当前人员的额度、最近的被拒请求、申请进度、Key 状态、模型注册表等数据生成；不调用大模型、不外发内容。会话与转人工记录入库，问题文字先按 Jev 外发过滤的密钥特征去敏并截断；按人限频。随二进制内嵌一份意图评测数据集，启动时计算准确率并在开发者看板展示，测试要求总体准确率不低于 90%，“转人工”意图零漏判。
- KTD13. **迁移支持“关闭外键检查”模式，0004 迁移重建被引用的表。** 迁移文件首行可声明 `-- jev:foreign-keys-off`；执行这类迁移时，在专用写连接上先关闭外键检查，再在单个事务里执行，提交前运行 `PRAGMA foreign_key_check` 必须为空，提交后恢复外键检查。0004 重建 `principals`（新角色、团队、停用字段）、`grants`（`application_id` 可空、`kind`、`approval_request_id`、`rotated_from`）、`budget_accounts`（新增 `quota` 类型与人员、日期、团队、部门列），并新增团队、覆盖记录、审批、问答相关的表与索引。迁移前快照沿用现有的 `VACUUM INTO`。v0.2 遗留的待审批申请在迁移中标为已取消，升级说明里写明需要重新提交。
- KTD14. **组织配置：部门下设团队，负责人由角色加归属决定。** 配置新增 `org.timezone`、`departments[].teams[]`、`principals[].team`、`quota`、`approvals`、`provisioning`、`support` 段。某团队的 `team_lead` 就是该团队的一级审批人（允许多个）；某部门的 `dept_head` 是二级审批人；`executive` 是三级审批人且不能属于部门（避免层级倒挂）。校验：团队必须属于人员所在部门、`team_lead` 必须有团队、阈值递增、金额与天数有上界。目录同步写入团队与人员，并对新增、移除、角色或归属变化写审计。
- KTD15. **本版修复审计确认的并发与防御性问题。** 包括：outbox 任务先认领再处理（修复撤销后重复审计的根因）；清扫顺序改为“到期 → 处理队列 → 漂移”；单实例文件锁（同一数据库只允许一个进程）；在途计数改为按 Key 计数且在调用 Jev 之前占位；预留额估算以整个请求体为上界；Jev 响应的数值与长度校验；部门预算不足时不向员工暴露部门数字；控制面重查询的并发上限与超时；控制面请求 ID 与访问日志；就绪检查与 429/503 的 `Retry-After`；配置上界与 NaN 校验；请求体尾随数据检查；数据库路径转义；对账调整金额上限与溢出检查；熔断器探测在 panic 时复位；对账器手动触发不再阻塞；前端请求超时、`//` 链接拦截与非法 hash 处理。清单与归属单元见 U2、U5、U6、U8、U9、U11 与 U13。

### High-Level Technical Design

以下图示表达方向，不是实现规格。

准入路径（KTD1、KTD2、KTD15）：

```mermaid
flowchart LR
  req[推理请求] --> key[按 Key 找到授权]
  key --> slot[按 Key 占用在途位]
  slot --> route[路由：Jev 或静态规则]
  route --> pre[预检查：路径账户中最小剩余额度]
  pre --> plan[策略：候选与降档]
  plan --> admit[账本准入事务]
  admit --> acc1[授权账户]
  admit --> acc2[部门账户（如有）]
  admit --> acc3[当日额度账户 quota:人员:日期]
  admit --> send[发往上游]
  send --> settle[结算：按 accounts_json 回写三个账户]
```

审批状态机（KTD7、KTD8）：

```mermaid
stateDiagram-v2
  [*] --> pending: 提交（解析出 1–3 个步骤）
  pending --> pending: 当前步骤通过且不是最后一步
  pending --> approved: 最后一步通过（同一事务内生效）
  pending --> rejected: 任一步驳回（必须填写原因）
  pending --> cancelled: 申请人撤回
  approved --> [*]
  rejected --> [*]
  cancelled --> [*]
```

默认 Key 的生命周期（KTD5）：

```mermaid
stateDiagram-v2
  [*] --> issuing: 开通程序发现“需要默认 Key”
  issuing --> active: 机器人在 Bifrost 签发成功
  active --> expired: 到期（随后开通程序换发新 Key）
  active --> revoked: AI 管理员撤销（未停用则换发）
  active --> revoked: 人员停用、移除或失去部门（不换发）
  issuing --> revoked: 同上
  expired --> [*]
  revoked --> [*]
```

审批链解析示例（KTD7）：

| 申请人 | 金额需要的层级 | 各级可用审批人（排除本人） | 实际步骤 |
|---|---|---|---|
| 员工 Alice（基础设施组） | 1 | 一级：Erin | 一级 |
| 员工 Alice | 2 | 一级：Erin；二级：Bob | 一级 → 二级 |
| 团队负责人 Erin | 1 | 一级：无（只有她本人）→ 二级：Bob | 二级 |
| 部门负责人 Bob | 2 | 一级：无 → 三级；二级：无 → 三级 | 三级 |
| 企业管理层 Grace | — | 不属于部门，不是 AI 用户，不能提交 | — |

### Interface Contracts

| 接口 / 模式 | 使用方 | 规范产物 | 契约要点 | 兼容性 | 验证 |
|---|---|---|---|---|---|
| 控制面 API / evolution | 控制台、`jevctl eval`、端到端脚本 | `api/openapi.yaml`（U8、U9、U10 各自更新本单元的路径） | 新增：`/me/quota`、`/me/usage`、`/me/keys`、`/approval-requests`（提交、列表、详情、通过、驳回、撤回）、`/usage/teams`、`/admin/keys`、`/admin/principals/{id}/suspend`、`/admin/principals/{id}/reprovision`、`/admin/anomalies`、`/support/ask`、`/support/threads`、`/support/threads/{id}/escalate`、`/admin/support`、`/admin/support/escalations/{id}/handoff`、`/dev/overview`。`/grants/{id}/reveal` 改为可重复，超频返回 429。每人审批中的申请数达到上限时提交返回 429 `too_many_pending`。`/requests` 与 `/requests/{id}` 按角色过滤字段。错误模型沿用 `{"error":{"code","message"}}` | breaking：删除 `/applications*`、`/grants/{id}/reset-reveal` 与 `GET /grants` 列表；仓库内的使用方（控制台、`jevctl eval`、脚本）在同一版本迁移，`CHANGELOG.md` 与 README 写明 | `internal/controlplane/openapi_test.go`（路由与文档一致）、角色 × 路由矩阵测试 |
| 推理 API 错误码 / evolution | 调用推理接口的客户端 | `docs/api/inference.md` | 新增 402 `daily_quota_exhausted`，响应含 `quota_day`、`limit_micros`、`used_micros`、`held_micros`、`remaining_micros`、`required_micros`、`reset_at`；部门预算不足仍是 402 `budget_insufficient`，但不再携带部门的上限与余额 | additive（新错误码）+ 行为变化（部门数字不再返回） | 网关单元与集成测试 |
| 运行时配置 / evolution | 部署者、`scripts/dev/up.sh`、Docker 入口 | `config/jev.example.yaml`、`internal/config/config.go` | 角色取值改名；新增 `org`、`departments[].teams`、`principals[].team`、`quota`、`approvals`、`provisioning`、`support` | breaking：旧角色名报错并提示新名字；示例配置与 Docker 镜像同步更新 | `internal/config/config_test.go`、`internal/app/packaging_test.go` |
| 数据库结构 / evolution | 本进程、`jevctl` | `internal/store/migrations/0004_role_portals.sql` | 见 KTD13 | 只前进；迁移前快照可用于回滚到 v0.2 二进制 | 迁移测试（从 v0.2 结构与样例数据迁移，检查映射与外键） |

### Assumptions

以下是规划时的推断，用户没有逐条确认；与用户的意图不符时按用户的纠正修改，影响范围在括号里。

- 企业时区默认 `Asia/Shanghai`，可配置（KTD2）。
- 审批阈值默认：提额总额 ≤ $100 一级，≤ $500 两级，其余三级；单人每天的有效增加额合计 ≤ $200，单次最长 30 天；新 Key 申请一级；每人最多 5 个审批中的申请（KTD7、KTD14）。
- “通过自动回档”理解为：最后一级通过后自动生效并留档，临时提额到期后自动恢复默认额度（KTD4、KTD8）。
- 默认 Key 有效期 365 天，到期自动换发；新 Key 申请的有效期 1–30 天（KTD5）。
- 企业管理层不属于部门，因此不是 AI 用户、没有个人 Key；AI 管理员、财务、平台管理员可以被配置部门，有部门时也是 AI 用户（KTD14）。
- 管理层的“看整个团队”理解为：团队负责人看本团队、部门负责人看本部门、企业管理层看全企业（R17）。
- 问答机器人用规则而不是大模型回答（KTD12）。

### Evidence & Limitations

- 账本：`internal/ledger/reservation.go:37-136` 的 `Admit` 在一个 `BEGIN IMMEDIATE` 事务里对路径账户逐个判断 `settled + held + W ≤ limit` 并写 hold 分录；`budget_accounts.limit_micros` 可为空表示不限（`internal/store/migrations/0001_init.sql:98-110`）。这是 KTD1 能复用多账户准入的依据。
- 网关预检查只读授权账户余额（`internal/gateway/gate.go:118-123`），因此 KTD1 需要把预检查改为路径账户中的最小剩余额度（U5）。
- 迁移在单个 `BEGIN IMMEDIATE` 事务里执行，连接固定开启外键（`internal/store/migrate.go:75-78`、`internal/store/db.go:97`）；`principals.role` 与 `budget_accounts.owner_kind` 是列级 CHECK，`grants.application_id` 为 `NOT NULL UNIQUE`。这是 KTD13 的依据；仓库里没有重建表的先例，U1 必须用迁移测试证明。
- 撤销后重复审计的根因：`internal/robot/robot.go:199-288` 的 outbox 处理没有认领步骤，`RevokeNow` 与后台循环可同时处理同一任务，而 `deactivate`（`internal/robot/revoker.go:52-82`）先读后写且不持锁（KTD15、U6）。
- 在途计数在全局锁下线性扫描（`internal/gateway/manager.go:135-155`）；Jev 调用发生在每 Key 并发上限与账本准入之前（`internal/gateway/gate.go:141-147`）（KTD15、U5）。
- 人员只在启动时从配置同步（`internal/app/app.go:113`、`internal/store/repos.go:37-81`），停用人员的 Key 现在不会被撤销（KTD5、U6）。
- Bifrost 虚拟 Key 预算支持 `1d` 重置（Bifrost framework `configstore/budget_test.go:40`），用于给默认 Key 设置按天的熔断值（U6）。
- 审计结论共 58 条成立（无 P1），本计划修复其中的并发与防御性问题，其余记入 `docs/unverified.md`（见 Implementation Scope Boundaries）。审计由同一个模型完成，没有人工复核。

### Sequencing

1. U1（迁移框架与 0004）→ U2（组织配置与目录同步）→ U3（角色与权限框架）：共享基础，按顺序完成并提交到工作分支。
2. U4（每日额度账本）与 U6（Key 生命周期）可以并行；U13（其余加固）与它们文件不重叠，也可以并行。
3. U5（网关）依赖 U4；U7（审批引擎）依赖 U4 与 U6。
4. U8（控制面接口）依赖 U3、U4、U6、U7；U9（开发者看板）依赖 U3、U5、U6、U8；U10（问答机器人）依赖 U8 的查询与 U4、U7。
5. U11（控制台）依赖 U8–U10；U12（脚本、评测与部署）依赖 U6、U8–U11。
6. OpenAPI 由注册路由的单元各自更新：U8 更新它注册的路径，U9 更新 `/dev/overview`，U10 更新 `/support/*` 与 `/admin/support/*`；每个单元结束时 OpenAPI 覆盖测试都应通过。
7. U14（文档与截图）最后。

### Implementation Scope Boundaries

- 本版修复的审计问题见 KTD15；以下审计问题记录在 `docs/unverified.md`，本版不处理：幂等记录租约没有持有者标识（用户此前已接受留到后续版本）；`reconcile.max_stream_duration` 没有被强制执行；mock provider 在示例配置里无条件启用；Host 白名单不可配置、放在 TLS 终结点之后不可用；追踪、审计与幂等记录没有保留策略；迁移只前进（有快照，没有自动回滚命令）；漂移清扫逐个 Key 串行调用 Bifrost；控制台登录令牌没有过期；认证失败只记录日志、不限流；Jev 外发过滤不识别个人信息。
- 离职回收依赖修改配置并重启（本版没有热加载），从移出配置到 Key 被撤销之间有窗口；紧急情况下 AI 管理员的“停用”立即生效。AI 管理员可以停用任何人员（包括其他管理角色）的 AI 使用权，本版不设额外限制，只记审计。
- considered and not built：为问答机器人接入大模型（不需要外发内容即可回答这些问题，且确定性回答可以评测；需要开放式回答时再考虑）；按天的定时任务刷新额度（KTD1 的按需创建与 KTD4 的覆盖记录已覆盖刷新与恢复，定时任务只会多一个失败点）。

### Deferred to Implementation

- `grants` 重建时 `reveal_state` 等领取列保留还是删除，按迁移测试与使用方确定（删除接口后它们不再被读取）。
- 每个默认 Key 的 Bifrost 熔断值的具体倍数（方向：按天重置，金额为“基础额度 + 单日增加额上限”的 3 倍再加固定余量，保证日界不对齐时不误触发）。
- 开发者看板各项统计的具体 SQL 与缓存失效细节。
- 问答意图规则的具体关键词表（以评测数据集驱动）。

---

## Implementation Units

### Unit Index

| U-ID | 标题 | 主要文件 | 依赖 |
|---|---|---|---|
| U1 | 迁移框架与 0004 迁移 | `internal/store/migrate.go`、`internal/store/migrations/0004_role_portals.sql` | — |
| U2 | 组织配置与目录同步 | `internal/config/config.go`、`internal/store/repos.go`、`config/jev.example.yaml`、`internal/app/app.go` | U1 |
| U3 | 角色与权限框架 | `internal/controlplane/roles.go`、`internal/controlplane/server.go`、`internal/controlplane/traces.go` | U2 |
| U4 | 每日额度账本 | `internal/ledger/quota.go`、`internal/ledger/reservation.go`、`internal/ledger/accounts.go` | U1、U2 |
| U5 | 网关准入改造 | `internal/gateway/gate.go`、`internal/gateway/manager.go`、`internal/gateway/errors.go`、`internal/jev/jev.go` | U4 |
| U6 | Key 生命周期与自动开通 | `internal/robot/provision.go`、`internal/robot/reveal.go`、`internal/robot/robot.go` | U1、U2 |
| U7 | 分级审批引擎 | `internal/approval/` | U4、U6 |
| U8 | 控制面接口 | `internal/controlplane/*.go`、`api/openapi.yaml` | U3、U4、U6、U7 |
| U9 | 开发者看板 | `internal/devstatus/`、各组件的状态方法 | U3、U5、U6、U8 |
| U10 | 问答机器人与转人工 | `internal/support/`、`internal/explain/` | U4、U7、U8 |
| U11 | 控制台 | `web/console/` | U8、U9、U10 |
| U12 | 脚本、评测与部署 | `scripts/dev/*.sh`、`internal/eval/runner.go`、`cmd/jevctl/main.go`、`compose.yaml` | U6、U8、U9、U10、U11 |
| U13 | 其余加固 | `internal/config/`、`internal/controlplane/server.go`、`internal/store/db.go`、`internal/jev/guard.go`、`internal/reconcile/` | U1 |
| U14 | 文档与截图 | `README.md`、`docs/`、`docs/img/`、`CHANGELOG.md` | U1–U13 |

### U1. 迁移框架与 0004 迁移

- **Goal:** 让迁移可以安全地重建被外键引用的表，并落下本版需要的全部结构。
- **Requirements:** R5、R8、R11–R15、R18–R20、R23；KTD1、KTD5、KTD7、KTD13。
- **Dependencies:** 无。
- **Files:**
  - `internal/store/migrate.go`（修改）、`internal/store/migrate_test.go`（修改）
  - `internal/store/migrations/0004_role_portals.sql`（新增）
  - `internal/store/migrate_v02_test.go`（新增：从 v0.2 结构迁移）
  - `internal/store/testdata/`（新增：v0.2 样例数据脚本）
- **Approach:**
  1. 迁移文件首行声明 `-- jev:foreign-keys-off` 时，整批待执行迁移改在专用写连接上执行：先从写池取出唯一的连接（`db.Conn`），在这个连接上关闭外键检查 → `BEGIN IMMEDIATE` → 执行 → `PRAGMA foreign_key_check` 有任何结果即回滚并报错 → 提交 → 恢复外键检查（无论成败都恢复）→ 归还连接。不能直接对连接池开事务，否则 PRAGMA 可能落在别的连接上，或因单连接被占用而死锁。没有该声明的迁移保持现有行为。
  2. 0004 的内容（KTD13）：新建 `teams`；重建 `principals`（新角色 CHECK、`team_id`、`ai_suspended`、`suspended_at`、`suspended_by`、`suspended_reason`，旧角色按 KTD3 映射）；重建 `grants`（`application_id` 可空、`kind`、`approval_request_id`、`rotated_from`，以及“申请所得的 Key 必须有来源”的 CHECK；旧数据 `kind='applied'`）；部分唯一索引“每人最多一个签发中或有效的默认 Key”；重建 `budget_accounts`（`owner_kind` 增加 `quota`，新增 `principal_id`、`quota_day`、`team_id`、`department_id`，以及 quota 账户必须带人员与日期的 CHECK，按日期与人员、日期与团队建索引）；`reservations` 增加 `principal_id`、`team_id`、`quota_day`；`request_traces` 增加 `team_id` 与 `(principal_id, received_at)` 索引；`outbox` 增加 `claim_token`、`claimed_at`；新建 `quota_overrides`、`approval_requests`、`approval_steps`、`support_threads`、`support_messages`、`support_escalations`；v0.2 遗留的 `pending` 申请标为 `cancelled`。
  3. 重建顺序：先删除查询被重建表的触发器（`audit_log_principal_actor`、`ledger_entries_principal_actor` 查询 `principals`），再“建新表 → 拷贝 → 删除旧表 → 新表改名”，最后按原定义重建这两个触发器以及被重建表自身的索引；否则改名时 SQLite 会因触发器引用的表不存在而报错（评审者在 SQLite 3.51 上复现过）。重建后在测试里核对 `sqlite_master` 中的触发器与索引齐全。
- **Patterns to follow:** `internal/store/migrate.go` 的校验与 checksum 机制；`internal/store/ops.go:92-121` 的迁移前快照。
- **Test scenarios:**
  - 空库从 0001 迁移到 0004 成功，`PRAGMA foreign_key_check` 为空，`jev_schema_migrations` 记录 4 条。
  - 用 0001–0003 建库并写入 v0.2 样例数据（五种旧角色、已签发与已撤销的授权、有分录的账户、待审批与已批准的申请）后迁移：角色按映射改名；授权 `kind='applied'` 且其余列不变；账户余额与分录不变，`ledger verify` 零漂移；待审批申请变为 `cancelled`；外键检查为空。
  - 迁移中途失败（例如注入一条违反 CHECK 的旧数据）时整批回滚，数据库保持 v0.2 结构，外键检查恢复开启。
  - 部分唯一索引拒绝为同一人员插入第二个存活的默认 Key；已撤销或过期的默认 Key 不受限制。
  - quota 账户缺少人员或日期时插入失败；`grant` 与 `department` 账户行为不变。
  - 重建后 `ledger_entries`、`audit_log` 的只追加触发器仍然生效（UPDATE、DELETE 被拒绝）；以 `actor_kind='principal'` 写入不存在的人员仍被拒绝。
- **Verification:** 迁移测试全部通过；在 v0.2 的本地数据库副本上启动新二进制能完成迁移与启动（U12 的端到端脚本覆盖）。

### U2. 组织配置与目录同步

- **Goal:** 配置能表达部门、团队、各级负责人、企业时区与额度、审批、开通策略，并把组织结构同步进数据库。
- **Requirements:** R1、R5、R10、R12、R13；KTD2、KTD3、KTD14、KTD15（单实例锁）。
- **Dependencies:** U1。
- **Files:**
  - `internal/config/config.go`、`internal/config/config_test.go`
  - `config/jev.example.yaml`
  - `internal/store/repos.go`、`internal/store/store_test.go`
  - `internal/store/lock.go`（新增：单实例文件锁）、`internal/store/lock_test.go`（新增）
  - `internal/app/app.go`
  - `internal/testutil/`、`internal/apptest/`（示例组织与人员）
- **Approach:**
  1. 新的角色常量与校验（KTD3、KTD14）；旧角色名给出“请改为 …”的错误提示。
  2. 新配置段的默认值与校验：时区可被 `time.LoadLocation` 解析；基础额度、增加额上限、天数、阈值为正且有上界，阈值严格递增且最后一档不设上限；开通的默认 Key 有效期为正；模型列表里的每个模型存在于注册表；问答消息保留天数为正。配置里没有关闭每日额度的开关（KTD5）。
  3. 示例组织：平台工程部（基础设施组：员工 alice、团队负责人 erin、开发人员 devin；部门负责人 bob）与算法研究部（自然语言组：员工 carol、团队负责人 hank；部门负责人 dan）；企业管理层 grace；AI 管理员 olivia、财务 frank、平台管理员 root 不属于部门。
  4. 目录同步写入团队与人员（含团队归属），不覆盖人员的停用状态；新增、移除、角色或归属变化各写一条审计（actor `system:directory`）。
  5. `store.Open` 之前在数据库同目录取独占文件锁（非阻塞，失败即以明确的错误退出），保证同一数据库只有一个进程（修复启动清扫误结算另一个进程在途请求的问题）。
  6. `jevctl principals` 输出新的人员清单，`scripts/dev/ensure-secrets.sh` 因此为新人员生成 token（脚本本身不需要改动，U12 验证）。
- **Patterns to follow:** `internal/config/config.go:226-381` 的累积式校验；`internal/store/repos.go:37-106` 的同步与停用。
- **Test scenarios:**
  - 示例配置通过校验；每条校验规则各有一个失败用例（未知角色、旧角色名、团队不属于人员所在部门、`team_lead` 没有团队、`executive` 带部门、阈值不递增、时区无法解析、金额为负或超出上界、NaN）。
  - 同步：新增团队与人员写入并记审计；人员从配置中移除后 `active=0` 并记审计；角色或团队变化记审计；已停用（`ai_suspended=1`）的人员同步后仍是停用。
  - 文件锁：同一数据库路径第二次加锁失败并返回明确错误；第一把锁释放后可以再次加锁；数据库路径含空格时正常工作。
- **Verification:** 配置与同步测试通过；`scripts/dev/up.sh` 用新示例配置能启动（U12 覆盖）。

### U3. 角色与权限框架

- **Goal:** 控制面的权限默认拒绝、按路由声明，并能按角色过滤追踪字段。
- **Requirements:** R1、R3、R4、R22；KTD3、KTD10。
- **Dependencies:** U2。
- **Files:**
  - `internal/controlplane/roles.go`、`internal/controlplane/server.go`、`internal/controlplane/auth.go`、`internal/controlplane/traces.go`、`internal/controlplane/applications.go`（`/me`）
  - `internal/controlplane/authz_matrix_test.go`（新增）、`internal/controlplane/traces_filter_test.go`（新增）
- **Approach:**
  1. 角色到能力的映射集中在 `roles.go`：个人页面（AI 用户）、审批（三级管理者）、团队用量、Key 管理、异常处理、问答运营、开发者看板、路由细节、成本、审计。
  2. 路由注册改为 `route(method, path, allowedRoles, handler)`；认证之后、处理函数之前检查角色，未声明即 403。范围检查（本人、本团队、本部门）仍在处理函数里。
  3. 追踪视图组装时按 KTD10 过滤；`/me` 返回角色、能力集合、所属部门与团队的名字、企业时区。
  4. 矩阵测试遍历全部角色与全部已注册路由，断言 403 与非 403 和声明一致，并断言没有路由漏掉声明。
- **Patterns to follow:** `internal/controlplane/roles.go:24-67` 的集中式规则；`internal/controlplane/openapi_test.go` 用 `Routes()` 遍历路由的写法。
- **Test scenarios:**
  - 矩阵：八种角色 × 全部路由，403 与声明一致；新增路由不声明角色时测试失败。
  - 字段过滤：同一条追踪分别以员工、团队负责人、部门负责人、企业管理层、AI 管理员、开发人员、平台管理员读取，前五者没有路由与 Jev 字段，后两者有；Bifrost 日志链接只出现在 AI 管理员、开发人员、平台管理员的视图里。
  - 范围：员工读别人的追踪返回 404；团队负责人读其他团队成员的追踪返回 404；财务读追踪返回 403。
  - `/me`：AI 用户与非 AI 用户的能力集合不同；企业管理层没有个人页面能力。
- **Verification:** 矩阵与过滤测试通过；现有控制面测试按新角色更新后通过。

### U4. 每日额度账本

- **Goal:** 准入同时受当日额度约束，提额能即时生效并到期自动恢复，用量可以按人按天查询。
- **Requirements:** R8、R9、R14、R17；KTD1、KTD2、KTD4、KTD9。
- **Dependencies:** U1、U2。
- **Files:**
  - `internal/ledger/quota.go`（新增）、`internal/ledger/quota_test.go`（新增）
  - `internal/ledger/reservation.go`、`internal/ledger/accounts.go`、`internal/ledger/ledger.go`
  - `internal/ledger/concurrency_test.go`（扩展）、`internal/ledger/verify.go`（如需）
- **Approach:**
  1. 账本持有额度配置（基础额度、时区、单日增加额上限）。准入事务里读授权所属人员；人员属于部门时计算当天日期，按需创建日账户（上限 = 基础额度 + 覆盖当天的有效提额合计），并把它加入路径账户；预留行写入人员、团队、额度日期快照。授权所属人员没有部门（只可能来自 v0.2 遗留数据）时拒绝准入并说明原因，而不是放行一个不受额度约束的请求。
  2. 只读的“路径余额”：返回授权账户、部门账户与当天日账户（不存在时按应有上限计算）中剩余额度最小的一个及其账户类型，供网关预检查。
  3. 在调用方事务里应用提额：写覆盖记录（请求 id 唯一），若当天日账户已存在则把上限改为重新计算的值；生效前再次校验单日增加额合计上限。
  4. 用量查询：某人某段日期的每日用量（已结算、冻结、上限）；某些团队某段日期的每日汇总与成员明细（按日账户上的团队快照）；没有日账户的日子按 0 用量与应有上限填充。
  5. 授权账户允许“不设上限”（默认 Key 与申请所得的 Key 都用它，KTD5）。
- **Execution note:** 先写并发测试与跨午夜测试，再改准入。
- **Patterns to follow:** `internal/ledger/reservation.go:37-136`（`Admit`）、`internal/ledger/accounts.go:136-176`（上限变更与钳制）、`internal/ledger/concurrency_test.go`。
- **Test scenarios:**
  - 当日第一次准入创建日账户，上限为基础额度；同一天的第二次准入复用同一账户。
  - AE1：已用 $24.50、冻结 $0.30 时，强档候选放不下、标准档放得下，准入选标准档并标记降档；都放不下时返回额度不足错误，错误里能识别出是当日额度账户。
  - 并发：50 个协程对同一人员同时准入，冻结额合计不超过当日上限；之后全部结算，日账户余额与分录之和一致，`Verify` 零漂移。
  - 跨午夜：23:59:59 准入、次日 00:00:05 结算，费用计入前一天的账户；次日的新请求使用新账户与完整额度。
  - 提额：今天已有日账户时，应用提额后上限立即变为基础额度加增加额；覆盖 3 天的提额让接下来两天新建的账户也包含它，第四天新建的账户不包含（AE2）；同一请求重复应用只生效一次。
  - 单日增加额合计超过上限时应用失败且不写任何行。
  - 时区：同一 UTC 时刻在 `Asia/Shanghai` 与 `UTC` 配置下落入不同日期。
  - 授权所属人员没有部门时准入被拒绝，且不写任何行。
  - 用量查询：两个团队、三个成员、14 天的数据按团队与成员正确汇总，没有数据的日子为 0。
- **Verification:** 账本测试（含 `-race`）通过；`jevctl ledger verify` 对端到端数据零漂移。

### U5. 网关准入改造

- **Goal:** 网关的预检查、拒绝与并发控制配合每日额度，并修复准入路径上的并发与防御性问题。
- **Requirements:** R3（追踪快照）、R8、R9；KTD1、KTD10、KTD15。
- **Dependencies:** U4。
- **Files:**
  - `internal/gateway/gate.go`、`internal/gateway/manager.go`、`internal/gateway/errors.go`、`internal/gateway/trace.go`、`internal/gateway/request.go`
  - `internal/jev/jev.go`、`internal/jev/http.go`
  - `internal/gateway/plugin_unit_test.go`、`internal/gateway/settlement_integration_test.go`、`internal/gateway/manager_test.go`（扩展或新增）、`internal/jev/jev_test.go`
- **Approach:**
  1. 预检查改用 U4 的路径余额；拒绝码按耗尽的账户类型区分：当日额度 → 402 `daily_quota_exhausted`（含用量与重置时间）；授权账户 → `budget_insufficient`（含该 Key 的数字）；部门账户 → `budget_insufficient` 且只说明“部门预算不足”，不带部门数字。
  2. 在途管理器维护按 Key 的计数（加入、结算完成、移除、清扫时增减），加入是 O(1)；按 Key 的在途位在调用 Jev 之前占用，拒绝路径释放；提供只读的在途统计（总数、容量、在途最多的若干 Key）给 U9。
  3. 追踪记录团队快照与额度日期。
  4. 预留额估算以整个请求体字节数为上界，避免透传字段让冻结额低于真实上限。
  5. Jev 响应校验：概率与置信度限制在 [0,1]，用量非负且有上界，模型名与映射字段截断到固定长度后再写入追踪；不合法的响应按“响应无效”回退静态规则。
- **Patterns to follow:** `internal/gateway/gate.go` 现有的拒绝与追踪写法；`internal/gateway/errors.go` 的错误码定义。
- **Test scenarios:**
  - 当日额度耗尽时返回 402 `daily_quota_exhausted`，响应字段齐全，追踪记为拒绝且拒绝码正确。
  - 当日额度只够便宜档时，策略的排除列表里出现预算类排除，追踪显示降档原因。
  - 部门预算耗尽时 402 响应不含部门的上限、余额与冻结额。
  - 同一 Key 已有 16 个在途请求时，第 17 个在调用 Jev 之前就被 429 拒绝（Jev 调用计数不增加）。
  - 在途计数在正常完成、失败、客户端断开、清扫回收后都回到 0（并发测试，`-race`）。
  - 请求体带有大段 `response_format` 时，冻结额不低于按整个请求体估算的值。
  - Jev 返回概率 1.7、负的用量、超长模型名时，被判为无效响应并回退静态规则，追踪里的字段被截断。
- **Verification:** 网关与 Jev 测试（含 `-race`）通过；端到端脚本的推理调用与拒绝用例通过。

### U6. Key 生命周期与自动开通

- **Goal:** Key 按人自动开通、自动换发与回收，员工可以重复查看，机器人的后台处理不会重复执行同一任务。
- **Requirements:** R5、R6、R10、R18；KTD5、KTD6、KTD15。
- **Dependencies:** U1、U2（U4 提供“不设上限”的授权账户，可并行开发后集成）。
- **Files:**
  - `internal/robot/provision.go`（新增）、`internal/robot/provision_test.go`（新增）
  - `internal/robot/reveal.go`、`internal/robot/revoker.go`、`internal/robot/issuer.go`、`internal/robot/robot.go`、`internal/robot/sweeper.go`
  - `internal/ratelimit/`（新增：按人的令牌桶）及其测试
  - `internal/robot/robot_test.go`、`internal/robot/integration_test.go`
- **Approach:**
  1. 开通：选出“有效、属于部门、未停用、没有存活默认 Key”的人员，每轮最多 50 个，在一个写事务里为每人插入默认 Key 授权（有效期取配置）、不设上限的授权账户与签发任务，并写审计 `provision.default_key`；部分唯一索引兜底并发。启动时（只写数据库、不调 Bifrost）与每个清扫周期运行。
  2. 回收：人员停用、移除或失去部门时撤销其全部签发中与有效的 Key（actor `system:directory`，原因写明），启动时与每个清扫周期运行，幂等。
  3. AI 管理员操作：停用（置人员停用并撤销全部 Key）、重新开通（解除停用，立即排入默认 Key 签发）、撤销单个 Key（未停用时默认 Key 会被下一轮开通换发）。每个操作写审计并带原因。
  4. 查看 Key：仅所有者；实时读取并核对哈希；每次写审计；按人限频（KTD6）。删除领取状态机与重置领取。提供每个 Key 最近的查看记录（时间与近 7 天次数），供“我的 AI”页面展示。
  5. 默认 Key 的 Bifrost 预算熔断改为按天重置（见 Deferred to Implementation 的倍数方向）；申请所得的 Key 同样按天熔断。
  6. outbox：处理前用条件更新认领（写入认领令牌与时间，超过租约的认领可被接管），完成与重试只更新自己认领的行；`deactivate` 与 `issue` 一样持有按 Key 的锁。清扫顺序改为“到期 → 处理队列 → 漂移”，漂移清扫跳过仍有待处理撤销任务的 Key。签发路径的“到期前未签发”分支检查影响行数、排入撤销任务并按名字查找可能已创建的虚拟 Key。按 Key 的锁在使用后回收；`Build` 失败时关闭已启动的组件。
- **Patterns to follow:** `internal/robot/robot.go:122-140`（`EnqueueIssue`）、`internal/robot/issuer.go:21-100`、`internal/robot/sweeper.go:23-63`。
- **Test scenarios:**
  - 启动时为三个 AI 用户各排入一个默认 Key，机器人处理后都变为有效；重复运行开通不新增 Key。
  - 两个开通程序同时运行（并发测试）只产生一个默认 Key。
  - AE6：人员从配置中移除后，回收撤销其全部 Key 并写审计；之后开通不再为他签发。
  - AE7：停用后不换发；重新开通后签发新的默认 Key；只撤销默认 Key（未停用）时下一轮开通换发。
  - 默认 Key 到期后被标为过期，下一轮开通换发新 Key。
  - 查看：所有者连续查看两次都拿到同一明文且有两条 `grant.reveal` 审计；非所有者（包括 AI 管理员）返回 404；超过频率返回 429 并带 `Retry-After`；Bifrost 不可用返回 502 且写失败审计。
  - outbox：后台循环与 `RevokeNow` 同时处理同一撤销任务时，`robot.revoke.vk_deactivated` 审计只有一条；认领过期的任务可以被接管。
  - 到期与漂移：同一轮清扫中正常到期的 Key 只产生到期与撤销审计，不产生漂移审计。
- **Verification:** 机器人测试（含 `-race` 与集成测试）通过；端到端脚本中“自动发 Key → 查看 → 撤销后换发”通过。

### U7. 分级审批引擎

- **Goal:** 提额与新 Key 申请按金额逐级审批，最后一级通过即生效。
- **Requirements:** R7、R11–R16；KTD4、KTD7、KTD8。
- **Dependencies:** U4（提额执行器）、U6（新 Key 执行器复用签发）。
- **Files:**
  - `internal/approval/approval.go`、`internal/approval/chain.go`、`internal/approval/apply.go`（新增）
  - `internal/approval/approval_test.go`、`internal/approval/chain_test.go`、`internal/approval/concurrency_test.go`（新增）
- **Approach:**
  1. 提交：按白名单校验类型对应的载荷（提额：每天增加额、天数、理由；新 Key：模型、有效期天数、预算策略、用途；策略覆盖只在 dev 模式下接受，非 dev 模式带该字段返回 400）；计算金额与需要的层级；按 KTD7 解析步骤；校验每人审批中的申请数上限；写申请、步骤与审计 `approval.submit`。
  2. 决定：在一个写事务里读申请与当前步骤，校验状态、步骤序号（调用方可传入期望步骤）、决定人角色与范围、不是申请人；记录步骤决定；驳回必须带原因并结束；通过且是最后一步时调用执行器生效，再置为已通过并记录结果；否则推进到下一步。每一步写审计。条件更新失败返回冲突。
  3. 撤回：仅申请人，仅审批中的申请。
  4. 查询：申请人自己的申请（含步骤进度）；审批人的待办（当前步骤的层级与范围匹配、申请人不是自己）与历史。
  5. 执行器接口：提额执行器调用 U4 的提额应用；新 Key 执行器调用 `robot.EnqueueIssue`（`kind='applied'`，`approval_request_id`），事务提交后由调用方触发即时签发。
- **Patterns to follow:** `internal/controlplane/applications.go:293-380` 的事务内状态检查与条件更新；`internal/store` 的审计写法。
- **Test scenarios:**
  - 链路解析覆盖 High-Level Technical Design 中的表格：员工一级、员工两级、团队负责人一级上移到二级、部门负责人上移到三级；团队没有负责人时一级上移；三级都没有可用审批人时拒绝提交。
  - AE2：一级通过后立即生效，额度查询看到新上限；AE3：两级流程中二级驳回，申请结束且记录原因；驳回不带原因返回 400。
  - AE5：同一申请的两个并发通过只有一次生效，另一个返回冲突；双击（同一人重复提交同一决定）同样只生效一次。
  - 跨范围：其他团队的团队负责人决定返回 404；员工、AI 管理员、平台管理员决定返回 403；申请人决定自己的申请返回 403。
  - 生效失败（注入执行器错误）时申请保持在最后一步，没有覆盖记录，也没有新授权。
  - 新 Key 申请通过后产生 `kind='applied'` 的授权与签发任务，授权引用该申请。
  - 撤回：审批中的申请撤回成功，已通过的申请撤回返回冲突；他人撤回返回 404。
  - 审批中的申请数达到上限时新的提交返回 429，错误码 `too_many_pending`。
- **Verification:** 审批包测试（含 `-race`）通过；端到端脚本中“提额一级、两级审批”通过。

### U8. 控制面接口

- **Goal:** 为各角色的看板提供接口，删除旧的申请接口，并补齐控制面的可观测与资源保护。
- **Requirements:** R2–R4、R6、R7、R11、R15–R19、R21；KTD3、KTD9、KTD10、KTD15。
- **Dependencies:** U3、U4、U6、U7。
- **Files:**
  - `internal/controlplane/me.go`、`internal/controlplane/approvals.go`、`internal/controlplane/usage.go`、`internal/controlplane/admin.go`、`internal/controlplane/anomalies.go`（新增）
  - `internal/controlplane/server.go`、`internal/controlplane/grants.go`、`internal/controlplane/traces.go`、`internal/controlplane/applications.go`（删除旧接口）
  - `api/openapi.yaml`
  - `internal/controlplane/controlplane_test.go`、`internal/controlplane/approvals_test.go`、`internal/controlplane/usage_test.go`、`internal/controlplane/admin_test.go`、`internal/controlplane/anomalies_test.go`
- **Approach:**
  1. 个人：今日额度、近 N 天用量（N 默认 14，最多 31）、我的 Key（含最近的查看记录）、查看 Key、提交与撤回申请、我的申请。
  2. 管理：审批待办、历史、详情、通过、驳回；团队用量（范围按角色）。
  3. AI 管理员：Key 分配总览（人员、Key、今日用量、停用状态、签发中与失败的任务）、停用、重新开通、撤销单个 Key（沿用 `/grants/{id}/revoke`）；异常请求（按类别计数与最近列表，附 KTD9 的白话解释）。
  4. 追踪接口按 KTD10 过滤；请求详情附白话解释。
  5. 重查询（成本、用量、异常、审计、开发者看板）共享一个并发上限（默认 4）与超时（默认 10 秒），饱和时返回 503 与 `Retry-After`。
  6. 每个控制面请求带请求 ID：传入的 `X-Request-Id` 只在匹配 `^[A-Za-z0-9._-]{1,64}$` 时沿用，否则重新生成；写入响应头与访问日志，5xx 的日志带同一 ID。
  7. OpenAPI 同步本单元新增、修改与删除的路径与错误码（`/dev/overview` 与问答接口由 U9、U10 各自补充）。
- **Patterns to follow:** `internal/controlplane/costs.go` 的查询与参数校验；`internal/controlplane/server.go` 的错误写法。
- **Test scenarios:**
  - 每个新接口的成功、参数越界（天数 0 或 32、金额为负、理由为空或超长）、无权限、跨范围用例。
  - 团队负责人的团队用量只包含本团队；部门负责人包含本部门所有团队；企业管理层包含全部团队（AE10）。
  - Key 分配总览包含签发失败的任务；停用与重新开通写审计并反映在总览里。
  - 异常列表：构造额度耗尽、模型不在范围、上游全部失败、由 fallback 完成、Jev 回退静态规则、用量未知各一条，计数与解释正确。
  - 重查询并发上限：第 5 个并发请求在上限饱和时返回 503 与 `Retry-After`。
  - 每个响应都有 `X-Request-Id`；合法的传入 ID 被沿用，含控制字符或超过 64 个字符的传入 ID 被替换。
  - 旧接口 `/applications` 返回 404；OpenAPI 覆盖测试通过。
- **Verification:** 控制面测试通过；OpenAPI 覆盖测试通过。

### U9. 开发者看板

- **Goal:** 开发人员在一个页面上看到系统的运行状况与评测结果，且不泄露任何凭据。
- **Requirements:** R21；KTD11、KTD15（就绪检查）。
- **Dependencies:** U3（路由角色声明）、U5、U6（状态方法）、U8（重查询并发上限）。
- **Files:**
  - `internal/devstatus/devstatus.go`、`internal/devstatus/devstatus_test.go`（新增）
  - 状态方法：`internal/gateway/manager.go`、`internal/jev/guard.go`、`internal/robot/robot.go`、`internal/reconcile/reconciler.go`、`internal/store/stats.go`（新增）
  - `internal/controlplane/dev.go`（新增）
  - `internal/bifrostboot/boot.go`（就绪检查与 `Retry-After`）
  - `cmd/jevgw/main.go`（构建信息、评测报告路径参数）
- **Approach:**
  1. 各组件提供只读快照：网关在途统计；Jev 适配器模式、地址主机名、并发占用、熔断状态与最近失败；机器人最近一次循环与清扫时间、各类待处理任务数与最旧任务的等待时长、开通与回收的最近结果；对账器最近一次运行时间与报告摘要；数据库文件大小、日志模式、页数、迁移版本与主要表的行数。
  2. 汇总层组装上述快照与构建信息、监听地址、运行时内存与 goroutine、注册表、配置开关、安全态势（dev 模式、监听是否回环、TLS、Host 白名单、CSP、已加载与缺失的 token 数、Bifrost 管理凭据与加密密钥“是否已配置”），以及最近 60 分钟与 24 小时的流量统计（按结果、拒绝码、实际模型、路由来源计数，延迟 p50 与 p95）。结果缓存 5 秒。
  3. 评测：读取配置的路由评测报告（默认 `eval/out/report.json`，不存在时显示“未运行”并保留免责声明）。问答意图评测通过汇总层提供的可注册只读状态接口读取：U10 在启动时注册结果，未注册时该分区显示“未运行”。本单元在 OpenAPI 中补充 `/dev/overview`。
  4. 新增 `/jev/readyz`：数据库可读、机器人循环最近在运行、对账器已启动时返回 200，否则 503；`/jev/healthz` 保持存活检查。网关的 429 与 503 响应带 `Retry-After`。
- **Patterns to follow:** `internal/controlplane/costs.go` 的只读查询；`internal/bifrostboot/boot.go` 的健康检查注册。
- **Test scenarios:**
  - 看板响应包含全部分区，字段类型正确。
  - 用已知的 token、Bifrost 管理密码、加密密钥运行时，看板响应的任何字段都不包含这些值；数据库路径显示为相对路径。
  - 5 秒内的重复请求命中缓存（只采集一次）。
  - 评测报告不存在时显示“未运行”；报告存在时显示生成时间、数据量与各策略的违规数；问答意图评测未注册时显示“未运行”。
  - `/jev/readyz` 在机器人循环停止后返回 503；网关 429 响应带 `Retry-After`。
  - 非开发人员与非平台管理员访问看板返回 403（与 U3 的矩阵一致）。
- **Verification:** 看板与就绪检查测试通过；截图时看板展示真实运行数据（U14）。

### U10. 问答机器人与转人工

- **Goal:** 员工的常见问题由机器人基于系统数据回答，答不了的转成转人工记录，AI 管理员能看到并处理。
- **Requirements:** R19（解释共用）、R20、R23；KTD9、KTD12。
- **Dependencies:** U4、U7、U8。
- **Files:**
  - `internal/explain/explain.go`、`internal/explain/explain_test.go`（新增：拒绝码、结算状态与异常类别的白话解释）
  - `internal/support/intent.go`、`internal/support/answer.go`、`internal/support/store.go`、`internal/support/redact.go`（新增）
  - `internal/support/testdata/intents.jsonl`（新增：意图评测数据集，随二进制内嵌）
  - `internal/support/intent_test.go`、`internal/support/answer_test.go`、`internal/support/redact_test.go`（新增）
  - `internal/controlplane/support.go`（新增）及其测试
- **Approach:**
  1. 意图：问候、今日额度、为什么被拒、怎么提额、申请进度、查看 Key、新 Key、可用模型、近期用量、转人工、未知。规则按关键词与优先级匹配，问题里出现请求 ID 时优先用它。
  2. 回答：查询当前人员的数据生成文字与可点击的去处（例如“提交提额申请”），数字按企业时区与美元格式；“为什么被拒”用 `internal/explain` 的解释。
  3. 存储：会话、消息（问题与回答）、转人工记录；问题文字先去敏（复用 Jev 外发过滤的密钥特征）并截断到 500 字；按人限频（默认每分钟 20 次）。
  4. 转人工：用户要求或机器人答不了时提供；生成记录（状态“待转交”），AI 管理员可标记“已转交”并填写外部系统的编号；本系统不调用外部系统。
  5. 启动时用内嵌数据集计算意图准确率，并通过 U9 的可注册状态接口登记；在 OpenAPI 中补充本单元的路径。
  6. 保留：问答消息按配置天数（默认 90 天）在清扫周期里删除；问答框旁提示不要输入个人信息与业务敏感内容；去敏只识别密钥类特征，这一局限写进威胁模型与未验证清单。
- **Patterns to follow:** `internal/jev/egress.go` 的敏感特征；`internal/eval/dataset.go` 的数据集校验写法。
- **Test scenarios:**
  - 意图评测：数据集（约 60 条，中英文）总体准确率不低于 90%；“转人工”意图零漏判。
  - AE9：最近一次被拒是额度耗尽时回答包含已用、上限与重置时间；问题里带请求 ID 时针对该请求回答；不是本人的请求 ID 时回答“找不到这个请求”而不泄露他人信息。
  - 今日额度回答的数字与 `/me/quota` 一致；申请进度回答列出各级状态。
  - 去敏：问题里含 `sk-` 开头的 Key 或长随机串时，存储的文字被替换；超过 500 字被截断。
  - 限频：一分钟内第 21 个问题返回 429。
  - 转人工：机器人答不了时，同一条回答里就提供转人工；生成记录、AI 管理员标记已转交并记审计；员工看不到别人的会话。
  - 保留：超过保留天数的问答消息在清扫后被删除，未超期的保留。
- **Verification:** 问答、解释与控制面问答接口的测试通过（端到端覆盖在 U12 补充）。

### U11. 控制台

- **Goal:** 每个角色登录后看到为它准备的页面，AI 用户另有个人页面。
- **Requirements:** R1–R4、R6、R11、R15–R21；KTD3、KTD9、KTD10。
- **Dependencies:** U8、U9、U10。
- **Files:**
  - `web/console/app.js`、`web/console/api.js`、`web/console/dom.js`、`web/console/format.js`、`web/console/styles.css`
  - 新增视图：`web/console/views/my-ai.js`、`my-requests-apply.js`（我的申请）、`approvals.js`（重写）、`team-usage.js`、`admin-keys.js`、`anomalies.js`、`support.js`、`support-admin.js`、`dev-overview.js`
  - 修改视图：`requests.js`、`request-detail.js`、`costs.js`、`reconciliation.js`、`audit.js`；删除 `keys.js`、`applications.js`
  - 测试：`web/console/tests/*.test.mjs`（新增各视图的测试，更新现有测试）
- **Approach:**
  1. 导航由 `/me` 的能力集合生成：个人（我的 AI、我的申请、我的请求、智能助手）+ 角色分组（审批、团队用量；Key 分配、异常请求、对账、智能问答、审计；开发者看板、请求追踪；部门成本）。首页取角色分组的第一项，AI 用户没有角色分组时取“我的 AI”。
  2. 状态矩阵：每个视图覆盖加载中、空、错误（可重试）、无权限、成功；提交类操作在请求进行中禁用按钮，重复点击只发一次请求，返回 409 时提示“状态已变化”并刷新。
  3. 我的 AI：Key 以前缀显示，“查看并复制”弹出对话框显示明文（关闭后清空），超频提示等待时间，并列出最近的查看记录；今日额度进度条带数字与重置时间（企业时区）；近 14 天用量用条形图加可读表格。
  4. 审批与我的申请：显示步骤进度（每一级的状态与决定人），驳回必须填写原因。
  5. 团队用量：团队 × 日期的表格与成员明细，可切换天数。
  6. 开发者看板：分区卡片与表格，刷新按钮；请求详情对开发人员显示路由分区，其他角色不显示（服务端已过滤，前端按字段是否存在渲染）。
  7. 时间统一按企业时区显示并标注时区；状态徽标不换行；前端请求加超时（默认 15 秒），`SAFE_URL` 拦截 `//` 与 `/\` 开头的地址，非法 hash 显示“页面不存在”。
- **Patterns to follow:** `web/console/views/common.js` 的页面骨架与状态；`web/console/tests/fakedom.mjs` 与现有视图测试；`no-unsafe-dom` 约束。
- **Test scenarios:**
  - 每种角色登录后的导航项与首页正确（八种角色 + AI 用户组合）。
  - 我的 AI：查看 Key 成功显示明文并可复制、关闭后清空；429 时显示等待时间；额度数字与进度一致。
  - 审批：通过与驳回的对话框、驳回空原因被拦截、重复点击只发一次请求、409 提示并刷新。
  - 团队用量、异常请求、Key 分配、问答管理、开发者看板各自的加载、空、错误、成功状态。
  - 请求详情：带路由字段时显示路由分区，不带时不显示。
  - 安全：`no-unsafe-dom` 测试覆盖全部新视图；`SAFE_URL` 拒绝 `//evil.example` 与 `/\evil.example`；非法 `%` hash 不抛错。
- **Verification:** 控制台测试通过；本地运行时逐角色截图检查（U14）。

### U12. 脚本、评测与部署

- **Goal:** 开发脚本、评测与 Docker 验收覆盖新的业务闭环，部署配置随之更新。
- **Requirements:** R5–R9、R11–R14、R18、R20、R24。
- **Dependencies:** U6、U8、U9（就绪检查）、U10（问答步骤）、U11（控制台冒烟）。
- **Files:**
  - `scripts/dev/e2e.sh`、`scripts/dev/e2e-full.sh`、`scripts/dev/docker-e2e.sh`、`scripts/dev/demo.sh`
  - `internal/eval/runner.go`、`internal/eval/runner_test.go`、`cmd/jevctl/main.go`
  - `compose.yaml`、`Dockerfile`、`docker/entrypoint.sh`、`docker/jev-token`
  - `internal/app/packaging_test.go`、`internal/app/e2e_test.go`
- **Approach:**
  1. 闭环脚本改为：等待 alice 的默认 Key 变为有效 → 查看两次（两条审计）→ 调用 → 今日额度减少 → 提交一级提额 → erin 通过 → 额度上限提高 → 提交两级提额 → erin、bob 依次通过 → 开发人员能看到路由细节而员工不能 → 提问并转人工、olivia 看到记录 → olivia 撤销 alice 的默认 Key → 旧 Key 被拒、新默认 Key 自动换发 → 财务成本 → 账本零漂移。
  2. 评测运行器改为由 alice 提交带策略覆盖的新 Key 申请、erin 审批后使用；默认审批人参数改为 erin。
  3. Docker：二进制内嵌时区数据；compose 增加 `restart: unless-stopped`；健康检查改用 `/jev/readyz`；容器内 `jev-token` 适配新人员。打包测试同步更新。
- **Patterns to follow:** 现有 `scripts/dev/e2e.sh` 的步骤与断言写法；`internal/app/packaging_test.go`。
- **Test scenarios:**
  - `scripts/dev/e2e.sh` 全部步骤通过（本机与容器内是同一个脚本）。
  - `scripts/dev/e2e-full.sh`：闭环、断连对账、控制台冒烟、四策略评测零违规、账本零漂移。
  - `scripts/dev/docker-e2e.sh`：现有 8 步加上就绪检查与新闭环。
  - 打包测试：Dockerfile 与本机工具链一致、compose 的回环发布与停止期限、健康检查路径。
- **Verification:** 三个脚本在本机与项目专用的 colima 里通过。

### U13. 其余加固

- **Goal:** 修复审计确认、但不属于以上单元的防御性与并发问题。
- **Requirements:** R24（不破坏现有能力）；KTD15。
- **Dependencies:** U1（只依赖迁移后的结构；可与 U4、U6 并行）。
- **Files:**
  - `internal/config/config.go`（上界与 NaN）
  - `internal/controlplane/server.go`（请求体尾随数据检查）、`internal/controlplane/reconciliation.go`（调整金额上限与溢出）、`internal/controlplane/costs.go`（`rows.Err()`，并检查全部查询）
  - `internal/store/db.go`（数据库路径转义）、`internal/bifrostboot/datasheet.go`（`file://` 地址转义）
  - `internal/jev/guard.go`（探测在 panic 时复位）
  - `internal/reconcile/reconciler.go`（手动触发在已有运行时立即返回“正在运行”，不再阻塞）
  - `internal/eval/runner.go`（没有请求 ID 的评测请求计为错误而不是拒绝）
  - 对应的测试文件
- **Approach:** 每一项先写一个能复现问题的测试，再修。
- **Test scenarios:**
  - 配置里的浮点阈值为 NaN、整数超出上界时校验失败。
  - 请求体 `{"a":1}}` 与 `[1]]` 被拒绝。
  - 调整金额超过上限或相加溢出时返回 400，不写分录。
  - 查询中途出错时成本接口返回 500 而不是截断的 200。
  - 数据库路径含 `?`、`#`、`%` 时能正常打开。
  - 分类器在半开探测时 panic 后，熔断器回到可探测状态。
  - 对账器运行中再手动触发立即返回“正在运行”。
  - 评测请求没有拿到请求 ID 时计入错误数，不计入拒绝。
- **Verification:** 各项测试通过；`scripts/dev/test.sh` 通过。

### U14. 文档与截图

- **Goal:** 文档与 README 反映新的角色与流程，截图按角色重拍。
- **Requirements:** 全部；Success Criteria。
- **Dependencies:** U1–U13。
- **Files:**
  - `docs/design/roles-quota-approvals.md`（新增：角色与权限矩阵、每日额度、审批、开通、问答、开发者看板、安全）
  - `README.md`、`docs/getting-started.md`、`docs/api/inference.md`、`docs/design/threat-model.md`、`docs/design/architecture-and-tradeoffs.md`、`docs/unverified.md`、`CHANGELOG.md`
  - `docs/img/*.png`（重拍）
- **Approach:**
  1. 设计文档写清 KTD1–KTD15 的取舍与边界；威胁模型补充可重复查看 Key（“令牌泄漏等于 Key 泄漏”的残余风险与查看记录这一检测手段）、问答输入（个人信息与保留期）、开发者看板的风险与缓解。
  2. README：角色表（八种角色与数据范围）、快速开始说明自动发 Key、控制台一节按角色重排并重拍截图（首屏至少包含员工、管理者、AI 管理员、开发人员），API 变化与升级说明（旧接口删除、v0.2 待审批申请被取消、迁移前快照的位置与回滚方法）。
  3. 未验证清单：Implementation Scope Boundaries 里记录的问题，以及本版新增能力的验证边界（只在 mock 下验证、单进程、问答规则的覆盖范围）。
  4. CHANGELOG 追加 v0.3.0；README 版本徽标同步。
- **Test expectation:** none -- 文档与截图；由 README 检查脚本（链接、锚点、图片、徽标版本）与截图检查覆盖。
- **Verification:** README 检查脚本通过；截图来自同一个本地实例、同一份演示数据，图中没有密钥、token 或本机路径。

---

## System-Wide Impact

- 控制台（client）：in-scope，全部页面按角色重排（U11）。
- 控制面与网关（service/backend）：in-scope（U3–U10、U13）。
- API 与配置契约：in-scope，breaking，见 Interface Contracts；仓库内使用方同版迁移。
- 数据：in-scope，0004 迁移重建三张表并新增七张表（U1）；迁移前快照可回滚。
- 运维与部署：in-scope，Docker、compose、就绪检查、单实例锁（U2、U9、U12）。
- 验证与测试：in-scope，新增迁移、并发、矩阵、意图评测测试（各单元）。
- 工具与代理面：in-scope，`jevctl eval` 与 `jevctl principals` 适配（U12）。
- 隐私：问答输入入库（去敏、截断、只给本人与 AI 管理员看）；不保存 prompt 与输出（R23）。

## Risks & Dependencies

| 风险 | 影响 | 缓解 |
|---|---|---|
| 0004 重建表时丢数据或破坏外键 | 账本与审计不可信 | 迁移前快照；外键检查为空才提交；v0.2 样例数据迁移测试；`ledger verify` 零漂移 |
| 每日额度在并发与跨午夜时算错 | 超支或误拒 | 额度账户进入原子准入路径；并发与跨午夜测试；端到端零漂移 |
| 审批并发与越权 | 重复生效或越权生效 | 条件更新、同事务生效、矩阵测试、并发测试 |
| 可重复查看 Key 扩大泄露面；静态登录令牌泄漏等于 Key 泄漏 | Key 被反复取出并转移 | 仅所有者、限频、审计、明文不落库；所有者能看到最近的查看记录；AI 管理员可撤销与停用；令牌过期与轮换留到后续版本（显式接受的残余风险） |
| 角色改名的影响面大（测试、脚本、文档） | 遗漏导致行为不一致 | 矩阵测试与全量测试；端到端与 Docker 验收；文档检查 |
| 范围大导致落地变慢 | 用户等待 | 按依赖分批、每批自带测试并提交到工作分支；问答机器人与开发者看板相对独立，必要时可单独推迟一个小版本（需要告知用户） |
| Bifrost 按天重置的熔断与企业日界不对齐 | 误触发熔断 | 熔断值取每日上限的 3 倍并加余量 |

## Verification Contract

- **Product Contract 确认：** 部分确认。R1–R24 来自用户 2026-11-27 的指示；Assumptions 中的默认值与理解是规划推断，未经用户逐条确认。规划、实现与评审由同一个模型完成，没有独立的人工复核。
- **最大未证明风险：** 0004 迁移在真实的旧数据库上的表现，以及每日额度在并发与跨午夜下的正确性。
- **命令：**
  - `scripts/dev/test.sh`：`go vet`、`go test -race`、集成测试、控制台测试。
  - `scripts/dev/e2e-full.sh`：新的闭环、断连对账、控制台冒烟、四策略评测（零违规）、账本零漂移。
  - `scripts/devenv/docker-env.sh run scripts/dev/docker-e2e.sh`：Docker 路径验收。
  - README 检查（链接、锚点、渲染、截图、许可证）与提交历史的密钥扫描。
- **相关的契约测试：** `internal/controlplane/openapi_test.go`（路由与文档）、`internal/app/packaging_test.go`（Docker、compose、入口脚本）、`web/console/tests/no-unsafe-dom.test.mjs` 与 `contrast.test.mjs`、`internal/eval/report_test.go`（黄金文件）、`internal/config/config_test.go`、新增的迁移、矩阵与意图评测测试。
- **证明意图：**
  - required：迁移测试（v0.2 样例数据）；额度并发与跨午夜测试；审批并发与链路解析测试；角色 × 路由矩阵与字段过滤测试；开通幂等与回收测试；Key 查看限频与审计测试；开发者看板不含凭据的测试；意图评测达标；三个脚本通过。
  - optional：在 v0.2 的真实本地数据库副本上升级启动（U12 视条件执行）。
  - deferred：多进程部署与真实 provider、真实 Jev 下的行为（没有凭证，记录在 `docs/unverified.md`）。
- **各类命令的盲区：** 单元与集成测试不覆盖真实 provider 与真实 Jev；端到端脚本只在单进程、回环地址下运行；截图检查不等于屏幕阅读器与多浏览器验证；意图评测只说明规则在数据集上的表现，不代表真实提问的分布。

## Definition of Done

- U1–U14 的 Verification 全部满足，测试与三个脚本通过，证明意图逐条对应到实际结果或明确的未验证说明。
- 控制面没有未声明角色的路由；旧接口与旧视图已删除，没有遗留的死代码或实验代码。
- README、设计文档、未验证清单、CHANGELOG 与 OpenAPI 同步；截图按角色重拍且来自同一份演示数据。
- 版本 `v0.3.0` 落地：提交、快进 `main`、打标签并推送；仓库保持私有。
