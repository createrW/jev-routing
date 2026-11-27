---
title: Capability Floor for Auto Routing - Plan
type: feat
date: 2026-11-27
status: completed
artifact_contract: spec-unified-plan/v1
artifact_readiness: implementation-ready
product_contract_source: spec-plan-bootstrap
execution: code
---

# Capability Floor for Auto Routing - Plan

## Goal Capsule

- **目标：** 员工用 auto 路由发出需要某项能力（如工具调用）的请求时，只要 Key 的模型范围内有能服务它的模型，就得到回答而不是被拒绝；请求详情里能看到这次为何升档。
- **推荐做法：** 在 policy 包里、路由策略给出期望档位之后、生成候选之前加一步能力下限：期望档位及以下没有可服务的模型时，把生效档位提到范围内可服务模型的最低档位。候选生成与账本准入都用生效档位，原有排序与 fallback 规则不变；追踪保留路由策略的原始档位，并在 `candidates_json` 中记录下限。
- **权威顺序：** 用户的决定（“增加”，即 `docs/design/routing-and-jev.md` §6 的方案）> 本计划 Product Contract > 已完成计划 `docs/plans/2026-11-27-001-feat-enterprise-llm-gateway-jev-routing-plan.md` 中本计划未修订的决策（账本准入、终态矩阵、Jev 适配等）。
- **决策焦点：** 旧计划 KTD7 的修订边界（只在没有可服务模型时升档、只升到最低可服务档位、预算不足不再升）；生效档位与原始档位各自流向哪里（KTD9）；可关闭的开关。
- **验证焦点：** 策略层测试覆盖全部验收示例；网关测试证明账本拿到生效档位（不误标降档、`budget_policy=reject` 下能准入）；四策略评测零违规、零不一致；账本零漂移。
- **最大风险或边界：** 单个请求的费用可能高于 Jev 的判断；能力下限不得绕过权限与预算约束，显式指定的模型不受影响。
- **停止条件：** 实现中若发现能力下限需要放宽预算准入、修改账本不变量或替换显式模型，停止并回到规划。
- **执行概况：** `execution: code`，Standard 深度，5 个实现单元，策略层先写测试。
- **收尾归属：** `spec-work` 执行与收尾；提交已授权，推送未授权。

---

## Product Contract

### Summary

为 auto 路由增加能力下限：期望档位及以下没有满足请求能力要求的模型时，把期望档位提高到 Key 范围内满足能力的最低档位并记录原因；预算不足时仍不升级。

### Problem Frame

已完成计划的 KTD7 规定 auto 路由永不升到期望档位之上。评测复现了它的代价：jev 与 fixed_cheap 策略下，需要工具调用但被判为便宜档的请求返回 400 `no_capable_model`，因为便宜档没有支持工具的模型。默认策略是 jev，所以默认配置下这类请求失败，而 Key 的模型范围内本有能服务它的模型。（see origin: `docs/design/routing-and-jev.md` §6）

### Requirements

**能力下限行为**

- R1. auto 路由下，若 Key 范围内、期望档位及以下没有任何满足请求能力要求的模型，而更高档位有满足的模型，则把期望档位提高到满足能力的最低档位并照常准入。能力要求指现有能力检查的全部项：工具、图片、JSON、流式、上下文窗口与输出上限。
- R2. 期望档位或更低档位只要有满足能力的模型，行为与现在相同（降档优先，不升档）。
- R3. 能力下限不因预算触发：提高后的档位放不进剩余预算时按预算不足拒绝，不再继续升档。
- R4. 能力下限之后的候选与 fallback 仍遵守其余路由约束：全部在 Key 范围内、满足能力，fallback 成本不高于主模型。
- R5. 显式指定 provider/model 的请求不受影响。

**可观测与控制**

- R6. 被能力下限提升的请求在请求追踪中记录原期望档位、提升后的档位与触发的能力；控制面的请求详情返回这一记录，控制台请求详情展示它。
- R7. 运维可以通过配置关闭能力下限，恢复“宁可拒绝也不升档”的行为；默认开启。

**评测**

- R8. 能力下限开启时，四策略评测零违规、零不一致：校验器把有记录且合规的能力下限升档视为符合路由约束，报告按策略给出被能力下限提升的请求数。

### Acceptance Examples

- AE1. Key 范围为便宜档 cheap-mini（不支持工具）、标准档 std-plus 与强档 strong-pro（都支持工具）；策略把带工具的请求判为便宜档 → 目标为 std-plus，追踪记录从便宜档提升到标准档、触发能力为工具。
- AE2. 同上，但 Key 范围只有 cheap-mini → 仍返回 400 `no_capable_model`。
- AE3. 期望档位为标准档，标准档没有满足能力的模型而便宜档有 → 走便宜档（降档），不触发能力下限。
- AE4. 能力下限提升到标准档后，标准档模型的预留放不进剩余预算 → 按预算不足拒绝，不提升到强档。
- AE5. 配置关闭能力下限 → AE1 的请求返回 400 `no_capable_model`，与现在一致。
- AE6. 显式指定 cheap-mini 且请求带工具 → 400 `no_capable_model`，不替换为其他模型。
- AE7. Key 范围只有 std-plus 与 strong-pro（没有便宜档模型），策略把普通请求判为便宜档 → 目标为 std-plus，追踪记录从便宜档提升到标准档、触发能力为空。

### Success Criteria

- 默认配置下，评测数据集中需要工具调用的请求在 jev 与 fixed_cheap 策略下不再被拒绝，四策略评测零违规、零不一致。
- 账本零漂移，权限与预算约束没有被绕过。

### Scope Boundaries

- 不改变账本准入（严格的 settled + held + W ≤ limit）、`budget_policy` 语义与显式模型路径。
- 不因质量、延迟或 Jev 置信度升档；不调整 Jev 的档位映射。
- 不提供按部门或按 Key 粒度的开关。

### Key Decisions

- 增加能力下限，修订“永不升到期望档位之上”的规则（Governs R1、R3、R6）。(session-settled: user-approved — chosen over 保持原规则、宁可拒绝也不升档: 默认 jev 策略下需要工具调用的请求会被拒绝，而 Key 范围内本有能服务它的模型；代价是单个请求的费用可能高于 Jev 的判断)

### Dependencies

- 依赖已完成计划 `docs/plans/2026-11-27-001-feat-enterprise-llm-gateway-jev-routing-plan.md` 中的能力过滤、候选排序、账本准入与请求追踪；本计划只修订其 KTD7。

### Sources

- `docs/design/routing-and-jev.md` §1（决策顺序）与 §6（能力下限选项）。
- `internal/policy/policy.go`：`Prepare` 产出 `Capable`（权限允许且能力满足的模型）并做预算预检查；`Plan` 按期望档位排序、排除更高档位、生成 fallback。
- `internal/gateway/gate.go`：auto 分支依次调用 `Prepare`、路由策略、`Plan` 与账本准入；候选为空时由 `emptyPlanError` 给出 400 或 403。
- `internal/ledger/reservation.go`：准入按传入的期望档位计算 `Downgraded`，`budget_policy=reject` 时只接受该档位的候选。
- `internal/eval/validate.go`（`ktd7_no_upgrade`）与 `internal/eval/report.go`（期望档位与人工标注的一致率）。

---

## Planning Contract

### Key Technical Decisions

- KTD1. **能力下限是 policy 包里位于 `Plan` 之前的独立一步（架构姿态：extend）。** 它以 `Prepare` 已算出的 `Capable` 集合为输入：期望档位及以下没有 `Capable` 模型时，生效档位取 `Capable` 中的最低档位并产生下限记录；否则生效档位等于期望档位、没有记录。`Plan` 的排序、`above_desired_tier` 排除与 fallback 规则不变，只是改以生效档位为输入。`Prepare`/`Plan` 是候选的唯一真相来源；放在路由策略层会让四个策略各自实现，写进 `Plan` 内部会把“永不升档”的排序与例外混在一起，也会改动 `Plan` 现有调用方。
- KTD2. **触发条件只看 `Capable`。** 仅当 `Capable` 中没有档位不高于期望档位的模型时触发。这同时覆盖两种情况：期望档位及以下的范围内模型都因能力被排除（AE1），以及期望档位及以下根本没有范围内模型（AE7）。`budget_policy=reject` 下若更低档位有 `Capable` 模型、只是被预算策略排除，不触发，沿用现有错误；那是预算策略的结果，不是缺少可服务的模型。
- KTD3. **只提升一次，预算不足不再升。** 生效档位已是 `Capable` 中的最低档位，`Plan` 只会生成该档位的候选，更高档位仍被 `above_desired_tier` 排除。这些候选放不进剩余预算时，由 `Prepare` 的预检查或账本准入按预算不足拒绝；账本准入仍是最终裁决。
- KTD4. **适用于所有 auto 策略，显式模型除外。** 包括 fixed_cheap、fixed_strong、static、jev 以及 Jev 失败后的静态回退；期望档位来源不影响这条路由层规则。fixed_cheap 作为评测基线的数字会随之变化，报告单列能力下限计数。
- KTD5. **配置开关 `policy.capability_floor`，默认开启。** 默认值放在 `internal/config/config.go` 的默认配置结构中（缺省该键即开启，显式 false 关闭），由 `internal/app/app.go` 接到 `policy.Settings`。`policy.Settings` 的零值表示关闭，因此现有直接构造 `Settings` 的测试行为不变，新测试显式开启；生产接线由经 `config/jev.example.yaml` 启动的评测运行测试守护（`internal/apptest` 读取该示例配置），漏接线时 fixed_cheap 的工具请求仍会被拒，测试失败。
- KTD6. **下限记录写进现有的 `candidates_json`，不加迁移。** 记录与 `budget_downgrade` 并列，键为 `capability_floor`，值为 `{from_tier, to_tier, capabilities}`，没有下限时为 null。`capabilities` 是期望档位及以下被能力排除的原因码去重集合，格式与同一对象中 `excluded[].reason` 相同（如 `capability/tools`）；为空表示期望档位及以下没有范围内的模型。控制面请求详情已原样返回 `candidates`，Go 代码无需改动；OpenAPI 的 TraceDetail.candidates 补充说明。`candidates_json` 已承载同类的路由解释（候选、排除、降档标记）；单独加列需要迁移，收益只是可按列查询，目前没有这样的消费者。
- KTD7. **评测校验识别能力下限。** `ktd7_no_upgrade` 改以生效档位为上限（有下限记录时为 `to_tier`，否则为 `desired_tier`）。新增不一致 `ktd7_capability_floor`：`from_tier` 必须等于 `desired_tier`，`to_tier` 必须高于 `from_tier`；需要工具的请求还要核对 `to_tier` 是范围内支持工具的模型中的最低档位，且 `from_tier` 及以下没有这样的模型。独立重算最低可服务档位只覆盖评测观测记录的能力需求（目前是工具）；图片、JSON、流式、上下文与输出上限的下限选择由 U1 的策略层测试覆盖。评测运行器从请求详情的 `candidates.capability_floor` 读取记录；报告按策略增加能力下限计数。检查名 `ktd7_*` 沿用旧计划 KTD7 的编号。
- KTD8. **修订关系（实现 Product Contract 的关键决定，Governs R1、R3、R6）。** 本计划把已完成计划的 KTD7 由“永不升到期望档位之上”修订为“除能力下限外，永不升到期望档位之上”。旧计划文本保持不变；现行规则以 `docs/design/routing-and-jev.md` 与 `docs/design/architecture-and-tradeoffs.md` 的更新为准。
- KTD9. **生效档位用于候选生成、空候选错误与账本准入；追踪的 `desired_tier` 保留路由策略的原始档位。** 账本准入按传入的期望档位计算 `Downgraded`，并在 `budget_policy=reject` 时只接受该档位的候选；若传入原始档位，被提升的请求会被误标为降档，reject 策略下还会准入失败。追踪保留原始档位，是因为评测报告用它计算与人工标注的一致率，衡量的是路由策略本身。路由日志行在触发时附带下限档位，避免 `desired=cheap target=std-plus` 被误读为升档违规。

### High-Level Technical Design

auto 分支的准入路径（能力下限部分）：

```mermaid
flowchart TD
  A[Prepare：Capable = 范围内且满足能力的模型] -->|没有范围内模型或都不满足能力| R1[按权限或能力拒绝，与现在一致]
  A -->|Capable 中最便宜者也放不进预算| R2[402 预算不足]
  A --> B[路由策略给出期望档位]
  B --> C{Capable 中有不高于期望档位的模型?}
  C -->|有| E1[生效档位 = 期望档位，无下限记录]
  C -->|没有| D{能力下限开启?}
  D -->|关闭| E1
  D -->|开启| E2[生效档位 = Capable 中的最低档位，产生下限记录]
  E1 --> P[Plan：生效档位优先、依次降档，高于生效档位的模型排除，fallback 成本不高于主模型]
  E2 --> P
  P -->|候选为空| R3[emptyPlanError，与现在一致]
  P --> L[账本准入：以生效档位判断降档与 reject 策略，放不进则 402，不再升档]
  L --> T[追踪：desired_tier 为原始档位，candidates_json.capability_floor 为下限记录]
```

### Interface Contracts

| Interface / mode | Consumers | Canonical artifact | Contract summary | Compatibility | Verification |
|---|---|---|---|---|---|
| 请求详情 `candidates.capability_floor`（evolution） | 控制台、评测运行器、运维脚本 | 写入方 `internal/gateway/trace.go`；说明在 `api/openapi.yaml` 的 TraceDetail.candidates | `{from_tier, to_tier, capabilities[]}` 或 null；`capabilities` 的元素是 `capability/<子码>` 原因码 | 加法；旧追踪行没有该键，读取方按 null 处理 | `internal/gateway/plugin_unit_test.go`、`web/console/tests/trace-view.test.mjs`、`internal/eval/runner_test.go` |
| 配置 `policy.capability_floor`（evolution） | 运维 | `internal/config/config.go`、`config/jev.example.yaml` | 布尔，缺省为 true | 加法；缺省值即新行为 | `internal/config/config_test.go` |
| 推理接口的拒绝条件（evolution） | 推理客户端 | `docs/api/inference.md` | 400 `no_capable_model` 只在范围内没有满足能力的模型、或开关关闭时返回；AE7 这类请求不再返回 403 `model_not_permitted` | 兼容的行为放宽（更少拒绝） | 网关测试与评测 |

### Assumptions

- 能力下限适用于 fixed_cheap 等所有 auto 策略（KTD4）。这是规划推断，用户只决定了“增加”这一方案。
- 开关默认开启（KTD5）。
- 期望档位及以下没有范围内模型时同样触发（KTD2、AE7）。依据是 §6 原文“期望档位及以下没有满足能力要求的模型”的字面含义；现状下这类请求返回 403，文案还误提 `budget_policy=reject`。
- “最低档位”按档位等级选择，与具体价格无关；当前 `config/models.yaml` 中档位与价格单调一致。

### Evidence & Limitations

- Product Contract 确认状态：`unconfirmed`。它由同一模型依据用户的“增加”决定与设计文档 §6 起草，用户未逐条确认 R-ID，也没有独立的人工批准。
- 最大的未证明风险：真实 Jev 的分类分布下，能力下限的触发频率与费用增幅未知；mock 评测只证明工程行为。

### Sequencing

U1（策略层与配置）是其余单元的前提；U2（网关与追踪）依赖 U1；U3（控制台）与 U4（评测）依赖 U2，可并行；U5（文档）最后。

### Implementation Scope Boundaries

- 不新增路由策略，不修改 Jev 适配器、账本、对账与 `PlanExplicit`。
- 考虑过但不做：为下限记录单独加追踪列与迁移。`candidates_json` 已足够（KTD6）；出现需要按列查询下限的消费者时再加。
- Deferred to Follow-Up Work：开关关闭且期望档位及以下没有范围内模型时，`emptyPlanError` 返回的 403 文案提到 `budget_policy=reject`，与实际策略无关。本计划不修，记入设计文档 §7 反馈（U5）。

---

## Implementation Units

### U1. Capability floor step in policy

**Goal:** policy 包能根据期望档位给出生效档位与下限记录，开关来自配置并可关闭。

**Requirements:** R1、R2、R3、R4、R5、R7；KTD1、KTD2、KTD3、KTD5、KTD6。

**Dependencies:** 无。

**Files:**
- `internal/policy/policy.go`
- `internal/policy/policy_test.go`
- `internal/config/config.go`
- `internal/config/config_test.go`
- `config/jev.example.yaml`
- `internal/app/app.go`

**Approach:**
1. `config.Policy` 增加 `capability_floor`，默认配置结构中为 true；示例配置写明该键与中文说明。
2. `policy.Settings` 增加开关字段，由 `internal/app/app.go` 接线。
3. `Prepared` 增加下限一步：输入期望档位，输出生效档位与下限记录（KTD1、KTD2，记录内容见 KTD6）。开关关闭、`Prepare` 已拒绝或未触发时，生效档位等于期望档位、没有记录。
4. 计算触发能力需要知道被能力排除的模型的档位；`Prepare` 现有的排除记录只有模型 id，在 `Prepared` 内部保留这些档位，不改排除记录的 JSON 形状。
5. `Plan` 与 `PlanExplicit` 不变。

**Execution note:** 先为全部验收示例写失败的策略层测试，再实现。

**Patterns to follow:** `internal/policy/policy_test.go` 中现有的候选排序、降档与 `budget_policy=reject` 测试；`internal/config/config.go` 中 `default_budget_policy` 的默认值与校验写法。

**Test scenarios:**
- Covers AE1. 范围含 cheap-mini、std-plus、strong-pro，期望便宜档、请求带工具 → 生效档位为标准档，记录为便宜档到标准档、能力为 `capability/tools`；以生效档位调用 `Plan` 后首个候选为 std-plus，strong-pro 记为 `above_desired_tier`。
- Covers AE2. 范围只有 cheap-mini、请求带工具 → `Prepare` 以能力不足拒绝，下限一步不产生记录。
- Covers AE3. 期望标准档，标准档没有满足能力的模型而便宜档有 → 不触发，生效档位为标准档，`Plan` 选便宜档模型。
- Covers AE5. 开关关闭、条件同 AE1 → 生效档位为便宜档、没有记录，`Plan` 候选为空。
- Covers AE7. 范围只有 std-plus 与 strong-pro、期望便宜档、普通请求 → 生效档位为标准档，触发能力为空。
- 期望强档时永不触发（没有更高档位）。
- `budget_policy=reject`、期望便宜档、便宜档没有 `Capable` 模型而标准档有 → 生效标准档，`Plan` 候选只含标准档。
- `budget_policy=reject`、期望标准档、标准档没有 `Capable` 模型而便宜档有 → 不触发（KTD2），`Plan` 候选为空，排除记录含 `budget_policy_reject`。
- 下限后的 fallback：用合成模型表让标准档有两个支持工具的模型，fallback 只取成本不高于主模型者，且不含便宜档不支持工具的模型。
- 长 prompt 超出便宜档上下文窗口时触发下限，触发能力为 `capability/context`。
- 配置：缺省该键时为 true；显式 false 时关闭；非布尔值被拒绝。

**Verification:** 策略层与配置测试在 `-race` 下通过；`Plan` 与 `PlanExplicit` 的既有测试不变。

### U2. Gateway effective tier and trace record

**Goal:** 网关用生效档位生成候选并准入，把下限记录写进请求追踪。

**Requirements:** R1、R3、R5、R6；KTD4、KTD6、KTD9。

**Dependencies:** U1。

**Files:**
- `internal/gateway/gate.go`
- `internal/gateway/trace.go`
- `internal/gateway/plugin_unit_test.go`
- `api/openapi.yaml`

**Approach:**
1. auto 分支在路由策略之后、`Plan` 之前执行下限一步；以生效档位调用 `Plan` 与 `emptyPlanError`，并作为期望档位传给账本准入（KTD9）。
2. 追踪快照携带下限记录，`candidates_json` 增加 `capability_floor` 键（KTD6）；`desired_tier` 仍写路由策略的原始档位。
3. 路由日志行在触发时附带原档位、下限档位与触发能力。
4. OpenAPI 的 TraceDetail.candidates 说明补充 `capability_floor` 的形状与 null 语义。

**Patterns to follow:** `plugin_unit_test.go` 中 `TestGateAdmitsAndRewritesBody` 与 `TestGateRejectionsWriteNoReservation` 的 Gate 准入写法与 `request_traces` 查询；`budget_downgrade` 在 `candidates_json` 中的写法。

**Test scenarios:**
- Covers AE1. 开启下限、fixed_cheap 策略、带工具的 auto 请求经 Gate 准入：预留落在 std-plus；`candidates_json.capability_floor` 为便宜档到标准档、能力为 `capability/tools`；`desired_tier` 为便宜档；`budget_downgrade` 为 false。
- 同 AE1，但 grant 为 `budget_policy=reject` → 仍在 std-plus 准入（证明账本拿到的是生效档位）。
- Covers AE4. 剩余预算放不进 std-plus 的预留 → 402 `budget_insufficient`，没有预留；追踪记录下限与拒绝，候选中没有 strong-pro。
- Covers AE6. 显式 cheap-mini 带工具 → 400 `no_capable_model`，`capability_floor` 为 null。
- 未触发下限的请求：`capability_floor` 为 null。
- 关闭下限（`Settings` 零值）、条件同 AE1 → 400 `no_capable_model`，与现在一致。

**Verification:** 网关测试通过；`internal/controlplane/openapi_test.go` 通过；相关测试的账本零漂移。

### U3. Console request detail shows the capability floor

**Goal:** 控制台请求详情在路由原因处说明能力下限。

**Requirements:** R6。

**Dependencies:** U2。

**Files:**
- `web/console/views/request-detail.js`
- `web/console/tests/trace-view.test.mjs`

**Approach:**
1. 当 `candidates.capability_floor` 非空时，在路由原因后追加一行中文说明，例如“能力下限：便宜档及以下没有满足要求的模型（不支持工具调用），已提高到标准档”；已准入与被拒绝的请求都显示（被拒绝的请求接在拒绝码之后）。
2. 能力名直接把原因码交给 `web/console/format.js` 的 `exclusionReason`，多个能力用“、”连接；档位名用 `label`；触发能力为空时说明“期望档位及以下没有 Key 范围内的模型”。
3. 存在下限记录时，排除列表中 `above_desired_tier` 一组的标题改为相对下限档位的说法（例如“高于能力下限档位（不再升档）”），避免与“已提高”并列出现“禁止升级”；没有下限记录的请求保持原文案，`format.js` 的映射不变。
4. 只用文本节点渲染，遵守控制台 CSP 与安全渲染约定；加载、错误与权限状态沿用现有视图。

**Patterns to follow:** `request-detail.js` 中“已降到低于期望的档位”的写法；`trace-view.test.mjs` 的 fakedom 断言。

**Test scenarios:**
- 带工具类下限记录的已准入请求 → 渲染出能力下限说明，档位与能力为中文标签。
- 含两个能力（工具与图片）的下限记录 → 两个能力名用“、”连接。
- 触发能力为空的下限记录 → 渲染“期望档位及以下没有 Key 范围内的模型”的说明。
- Covers AE4. 带下限记录、被预算拒绝的请求 → 拒绝码之后出现能力下限说明。
- 带下限记录时排除列表不出现“禁止升级”；没有下限记录时 `above_desired_tier` 一组仍是原文案。
- 没有下限记录或旧追踪（没有该键）→ 不出现能力下限说明。
- `no-unsafe-dom` 静态扫描仍通过。

**Verification:** 控制台测试全部通过。浏览器中的实际呈现不在本单元验证范围内，结论限于 fakedom 层面。

### U4. Evaluation runner, validator and report

**Goal:** 评测读取下限记录，校验把合规的能力下限视为符合路由约束，报告给出下限计数。

**Requirements:** R7、R8；KTD7。

**Dependencies:** U2。

**Files:**
- `internal/eval/runner.go`
- `internal/eval/runner_test.go`
- `internal/eval/validate.go`
- `internal/eval/validate_test.go`
- `internal/eval/report.go`
- `internal/eval/report_test.go`
- `internal/eval/testdata/report.golden.md`

**Approach:**
1. 运行器从请求详情的 `candidates.capability_floor` 读取记录，放进评测的追踪结构。
2. 校验按 KTD7 修改 `ktd7_no_upgrade` 的上限，并新增 `ktd7_capability_floor`。
3. 报告按策略统计被能力下限提升的请求数并在表格中展示，golden 同步更新。
4. 运行测试改为断言新行为；另用 `apptest` 的 `ConfigPatch` 启动一套关闭下限的栈，只发 fixed_cheap 的工具请求，断言旧行为（AE5 的端到端证明）。

**Patterns to follow:** `validate.go` 现有的 `ktd7_*` 检查与中文说明；`report_test.go` 的 golden 比较；`apptest.Options.ConfigPatch` 的现有用法。

**Test scenarios:**
- 带合规下限记录、目标为标准档的观测 → 无违规、无不一致。
- 目标档位高于 `to_tier` → `ktd7_no_upgrade`。
- `from_tier` 与 `desired_tier` 不同 → `ktd7_capability_floor`。
- 需要工具的请求，`to_tier` 不是范围内支持工具的最低档位，或 `from_tier` 及以下有支持工具的模型 → `ktd7_capability_floor`。
- 报告的能力下限计数与观测一致，golden 匹配。
- 进程内全栈、默认配置：`fixed_cheap/tools-01` 返回 200，实际模型为 std-plus，追踪带便宜档到标准档的下限记录；四策略零违规、零不一致。
- Covers AE5. 关闭下限的栈：`fixed_cheap/tools-01` 返回 400 `no_capable_model`。

**Verification:** 评测包测试通过；`scripts/dev/e2e-full.sh` 在默认配置下零违规、零不一致，fixed_cheap 与 jev 不再拒绝工具请求。

### U5. Documentation and changelog

**Goal:** 现行规则与已知限制在文档中一致。

**Requirements:** R1–R8；KTD8。

**Dependencies:** U1–U4。

**Files:**
- `docs/design/routing-and-jev.md`
- `docs/design/architecture-and-tradeoffs.md`
- `docs/design/ledger-and-reconciliation.md`
- `docs/unverified.md`
- `docs/api/inference.md`
- `CHANGELOG.md`

**Approach:**
- `routing-and-jev.md`：§1 决策顺序加入能力下限一步；§6 改为已实现的规则与开关，并写明上线后的观察方法：按请求追踪中的 `capability_floor` 记录与请求费用离线统计触发占比和额外费用，据此决定是否关闭开关。
- `architecture-and-tradeoffs.md`：D6 改为“除能力下限外永不升档”；§7 反馈中能力下限一项标为已实现，并加入 403 文案问题。
- `ledger-and-reconciliation.md`：说明 `budget_downgrade` 相对生效档位计算。
- `unverified.md`：删除“能力下限未实现”，补充真实 Jev 分布下的触发频率与费用增幅未知。
- `inference.md`：更新 `no_capable_model` 与 `model_not_permitted` 的返回条件。
- `CHANGELOG.md`：增加一条用户可感知的变更。

**Test expectation:** none -- 纯文档改动，正确性由 U1–U4 的测试与评测支撑。

**Verification:** 文档描述与 U1–U4 的实际行为一致。

---

## Verification Contract

| Command | Covers | Proves | Blind spot |
|---|---|---|---|
| `scripts/dev/test.sh` | 全部单元测试（`-race`）、嵌入 Bifrost 的集成测试（非 race 一轮）与控制台测试；其中断言改动文件的契约测试包括 `internal/config/config_test.go`、`internal/controlplane/openapi_test.go`、`internal/eval/report_test.go`、`internal/eval/runner_test.go`、`internal/app/e2e_test.go`、`web/console/tests/trace-view.test.mjs`、`web/console/tests/no-unsafe-dom.test.mjs` | R1–R8 的单元与集成行为、配置默认值、接口说明 | 真实 Jev 分类分布；浏览器实际渲染；评测校验对非工具能力的下限选择没有独立重算（KTD7） |
| `scripts/dev/e2e-full.sh` | 运行中的二进制：闭环、断连对账、控制台、四策略评测、账本校验 | 默认配置下评测零违规零不一致、工具请求不再被拒、账本零漂移 | 真实 provider 与真实 Jev |
| `scripts/devenv/run.sh gofmt -l cmd internal` | 格式 | 无未格式化文件 | 语义 |
| `scripts/devenv/doctor.sh` | 隔离环境 | 工具链都解析到 `.devenv` 内 | 无 |

- **必需的证明意图：**
  - 触发与不触发的边界（R1、R2）：required（U1）。
  - 预算不足不再升档（R3）：required（U1、U2）。
  - fallback 约束（R4）：required（U1）。
  - 显式模型不受影响（R5）：required（U1、U2）。
  - 账本拿到生效档位（KTD9）：required（U2）。
  - 追踪与请求详情中的记录（R6）：required（U2、U4）；控制台展示：required（U3，fakedom 层面）。
  - 开关关闭恢复原行为（R7）：required（U1、U2、U4）。
  - 评测零违规零不一致（R8）：required（U4、`e2e-full.sh`）。
- **真实 Jev 分布下的触发频率与费用增幅：** deferred，负责人为用户，解除条件为提供 Jev 凭证后做离线评测。

---

## Definition of Done

- U1–U5 的测试场景都有对应的通过测试；`scripts/dev/test.sh` 与 `scripts/dev/e2e-full.sh` 通过，评测零违规、零不一致，`jevctl ledger verify` 零漂移，`scripts/devenv/doctor.sh` 无泄漏。
- 默认配置下 fixed_cheap 与 jev 策略不再拒绝评测中的工具请求；关闭开关时行为与修订前一致。
- 文档与 CHANGELOG 已更新且与实际行为一致；没有遗留的实验性代码或死代码。

| U-ID | 完成标志 |
|---|---|
| U1 | 策略层与配置测试覆盖全部验收示例并通过，生产接线完成 |
| U2 | 网关测试通过，账本以生效档位准入，OpenAPI 说明同步 |
| U3 | 控制台测试通过，说明文字只经文本节点渲染 |
| U4 | 评测包测试与 golden 通过，完整评测零违规零不一致 |
| U5 | 文档与 CHANGELOG 与实现一致 |
