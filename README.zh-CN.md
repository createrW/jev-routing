<div align="center">

# Jev Routing

[English](README.md) · **简体中文** · [架构全景与简历弹药库 (`resources.md`)](resources.md)

**企业级多租户 BYOK 与大模型智能路由网关：防资损两阶段预扣款账本、意图感知分层路由、双路径流式取消与全链路可观测底座**

[![版本][badge-version]](CHANGELOG.md)&nbsp;[![CI][badge-ci]](https://github.com/createrW/jev-routing/actions/workflows/ci.yml)&nbsp;[![Go][badge-go]](https://go.dev/)&nbsp;[![Node.js][badge-node]](https://nodejs.org/)&nbsp;[![Bifrost][badge-bifrost]](https://github.com/maximhq/bifrost)&nbsp;[![Race][badge-race]](#测试)&nbsp;[![Drifts][badge-drifts]](#评测)&nbsp;[![许可证][badge-license]](LICENSE)

[简介](#简介) · [快速开始](#快速开始) · [架构](#架构) · [安装](#安装) · [用法](#用法) · [控制台截图](#控制台) · [评测与压测](#评测) · [简历弹药库](resources.md) · [文档](#文档) · [已知限制](#已知限制)

<table>
<tr>
<td width="33%" valign="top">

**多租户 BYOK 连接管理（`#/me/connections`）**<br/>
密文只写不回显（掩码 `sk-•••0001`）、同模型跨租户隔离、未知单价显式标注。

![v0.4 模型连接管理与 BYOK 用量汇总][shot-byok-connections]

</td>
<td width="33%" valign="top">

**SSE 流式调用与双路径取消（`#/me/playground`）**<br/>
`auto` 智能分流 / 显式选模、逐帧 SSE 渲染、`AbortController` + `/cancel` 瞬时回收。

![v0.4 在线调用与 SSE 响应追踪][shot-byok-playground]

</td>
<td width="33%" valign="top">

**全链路分阶段耗时追踪（`#/requests/{id}`）**<br/>
透传 `UUIDv7`，精确量化 `auth` / `route` / `admit` / `ttft` 微秒耗时与分账状态。

![v0.4 BYOK 请求详情与分阶段耗时][shot-byok-trace-detail]

</td>
</tr>
</table>

<table>
<tr>
<td width="50%" valign="top">

**员工 Alice** · 个人日额度、受限 Key 与自助问答

![员工 Alice 登录后的首页“我的 AI”][role-employee]

</td>
<td width="50%" valign="top">

**部门负责人 Dan** · 逐级审批提额与新 Key 申请

![部门负责人 Dan 登录后的首页“审批”][role-manager]

</td>
</tr>
<tr>
<td width="50%" valign="top">

**企业 AI 管理员 Olivia** · Key 分配、停用、对账与审计

![企业 AI 管理员 Olivia 登录后的首页“Key 分配”][role-ai-admin]

</td>
<td width="50%" valign="top">

**开发人员 Devin** · 运行态并发、WAL 指标与路由决策链

![开发人员 Devin 登录后的首页“开发者看板”][role-developer]

</td>
</tr>
</table>

<sub>以上截图均采自本地真实运行的单一网关实例（`127.0.0.1:8080/jev/`），服务端按 RBAC 角色动态下发菜单与数据域视图；企业视角数据由确定性 `mockllm` 故障注入与演示脚本生成，BYOK 视图采自真实受控联调。</sub>

</div>

## 简介

### 1. 业务背景与企业大模型落地三大痛点

企业在将大语言模型接入内部研发、客服与办公链路时，直接裸用上游 Provider API Key 通常面临三类典型的架构失控问题：

1. **凭证越权与多租户串租风险**：共享 API Key 缺乏模型白名单、部门归属与单人并发限制；多用户接入自部署模型时，若以模型名作为全局键，极易造成同名模型串租或凭据越权读取。
2. **事后账单滞后与高并发超支资损**：传统的“请求放行 → 异步回调记账”模式在突发并发、SSE 长连接断流或进程 `kill -9` 崩溃场景下必然产生配额击穿，财务只能在月底对账单中发现异常超支。
3. **同质化高价算力浪费与粗粒度分流劣化**：所有请求无差别路由至旗舰推理模型，造成大量简单改写与基础问答的算力溢价；而单纯依赖字数/正则静态路由，又会导致复杂推理或工具调用请求误落弱模型而质量崩塌。

### 2. 解决方案定位与核心能力矩阵

**Jev Routing** 是一款面向上述痛点设计的**模块化单体 LLM 网关（Go `48,831` 行 + 零外部运行时依赖原生 ES Modules `8,126` 行，合计 `57,672` 行）**，以不侵入上游源码的插件接缝方式嵌入 [maximhq/bifrost](https://github.com/maximhq/bifrost) `transports/v2.6.0`（commit `172617bb045c6f43d697843c115e64f0155ed143`，详见[与上游的边界](docs/contribution-boundary.md)），在一个静态编译进程内同时交付**数据面推理代理、防资损两阶段账本、意图路由与 8 角色 RBAC 控制面**：

- **防资损两阶段预扣款账本与对账自愈**：推理放行前在同一事务内按最坏成本 $W$ 原子冻结 `Grant / 个人日账户 / 部门上限` 账户；上游完结后按真实用量实时多退少补；遇流式断连、超时或进程宕机则流转 `usage_unknown -> provisional -> reconciled` 状态机并由后台轮询自愈，`jevctl ledger verify` 强制断言全库 `drifts=0`。
- **多租户 BYOK 密文隔离与防重绑定 SSRF**：支持用户绑定个人 Anthropic 官方 Key（仅允许 `claude-sonnet-4-6` / `claude-opus-4-6`，主动拒绝订阅态 OAuth/Session 凭证如 `sk-ant-oat*`）及自部署 OpenAI 兼容端点；通过 `<connection_id>/<model>` 命名空间隔离同名模型，凭据经 **HKDF-SHA256 + AES-256-GCM + AAD** 绑定主体验签，出网经自研 `DialContext` 解析校验全量 IP 后直连字面量 IP，彻底阻断 `TTL=0` DNS 重绑定与 `169.254.169.254` 云元数据 SSRF。
- **意图感知分级路由与有界降级链路**：当请求声明 `model: auto` 时，经凭证脱敏前置过滤后调用外部 [TypeSafe Jev](https://docs.typesafe.ai)（`jev-1.14.0`）判别意图与复杂度，在并发信号量限流、连续失败半开熔断（`Guarded`）与 `800ms` 超时保护下，结合 `capability_floor` 能力下限守卫生成可解释的主备链（首字节发出或主动取消后严禁盲目重试，杜绝流式双花）。
- **双路径 SSE 主动取消与诚实未知定价**：浏览器 `AbortController.abort()` 断连与 `POST /jev/api/v1/requests/{id}/cancel` 联动毫秒级中断上游 Context 并释放并发槽位；未配置 Token 单价的自建模型显式落库 `pricing_known=0`、`cost_micros=NULL`、`cost_unknown=1`，界面如实标注“成本未知”，绝不伪造 `$0.00` 误导成本核算。
- **八角色 RBAC 与同事务多级审批**：按路由显式声明角色权限与数据域（本人 / 本团队 / 本部门 / 全企业），支持 $25/天基础额度按企业时区零点刷新、1–3 级逐级/跳级提额审批同事务生效、规则驱动零大模型成本的自助问答与转人工闭环。

> [!IMPORTANT]
> 本项目坚持**可复现验证与边界透明原则**：零外部凭据状态下即可通过内置确定性 `mockllm` 与 `mock` Jev 跑通全部工程不变量与高并发压测；同时在 `v0.4` 已在严格预算锁（`<= $0.50`）与 YAML 凭据开关下，完成了 Anthropic 官方模型（非流式 + SSE）、自部署端点及真实 TypeSafe Jev `jev-1.14.0` 全量 `210` 题基准与端到端分流实测（详见[真实外部联调报告](docs/validation/real-external-verification.md)与[已知限制](#已知限制)）。如需面向北美工程团队的英文主页，请切换至 [`README.md`](README.md)。

### v0.4 核心可量化指标总览

| 维度 | 核心实测数据（全部附源码级复现命令） | 证据报告 |
|---|---|---|
| **工程体量与研发质量门禁** | `48,831` 行 Go + `8,126` 行原生 JS/MJS（合计 `57,672` 行），`6` 版 SQLite WAL 迁移；`go vet` + `-race` + 集成测试 + `103/103` 前端单测 + GitHub Actions Linux 容器 E2E 全绿 | [`docs/validation/final-delivery-index.md`](docs/validation/final-delivery-index.md) |
| **全链路并发压测与取消回收** | `18` 单元 `2,160` 笔闭环请求 + `360` 笔 `30 req/s` 恒定到达率开环 **100.0%** 终态成功；路由决定 `0.28–0.58 ms` p50；`10` 并发 SSE 取消 `<5s` 释放（`in_flight=0`、goroutine `97→47`、滞留冻结 `0`、`drifts=0`） | [`docs/validation/engineering-benchmark.md`](docs/validation/engineering-benchmark.md) |
| **真实 `jev-1.14.0` 210 题消融** | 锁定 `test` 集（`134` 公共 / `140` 全集）单标签分类准确率 **`22.4% → 81.3%`**（`Macro-F1 0.819`，复杂推理召回 `95.7%`），任务正确率 **`79.1% → 88.1%`**，总成本较全量 `claude-opus-4-6` 节省 **`57.8%`**（较 `claude-sonnet-4-6` 节省 **`29.3%`**） | [`docs/validation/algorithm-and-ablation-eval.md`](docs/validation/algorithm-and-ablation-eval.md) |
| **受控真实外部 API 联调** | 实测 `claude-sonnet-4-6`（非流 + SSE）、`claude-opus-4-6`、自建 `deepseek-v4-1-flash-261017`（非流 + SSE）及真实 `jev-1.14.0` 双题 `auto` 分流（`simple_qa → deepseek`，`complex_reasoning → opus`），总耗 `$0.008972`，账本 `drifts=0` | [`docs/validation/real-external-verification.md`](docs/validation/real-external-verification.md) |

## 目录

- [简介](#简介)
- [快速开始](#快速开始)
- [架构](#架构)
  - [五层架构全景与状态机](#五层架构全景与状态机)
  - [关键技术深挖：高可用、防资损、安全与可观测](#关键技术深挖高可用防资损安全与可观测)
  - [压测瓶颈剖析与云原生演进路线](#压测瓶颈剖析与云原生演进路线)
- [安装](#安装)
  - [环境要求](#环境要求)
  - [安装步骤](#安装步骤)
  - [配置](#配置)
- [用法](#用法)
  - [启动、演示与停止](#启动演示与停止)
  - [调用推理接口](#调用推理接口)
  - [控制台](#控制台)：[员工](#员工额度key申请与自助问答) · [管理者](#管理者逐级审批查看团队用量) · [企业 AI 管理员](#企业-ai-管理员key-分配异常问答运营对账与审计) · [开发人员](#开发人员运行状态与路由细节) · [财务](#财务按部门看成本)
  - [命令行参数](#命令行参数)
  - [常用配置项](#常用配置项)
  - [评测](#评测)
  - [测试](#测试)
- [从 v0.2 升级](#从-v02-升级)
- [文档](#文档)
- [已知限制](#已知限制)
- [贡献](#贡献)
- [许可证](#许可证)

## 快速开始

只需要安装带 Compose v2 的 Docker 即可在 1 分钟内拉起完整网关与 mock 上游并验证全链路闭环（首次构建需拉取基础镜像与 Go 依赖，4 核环境约 8 分钟）：

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

docker compose up -d --build                # 构建 Digest 锁定镜像并等待 /jev/readyz 就绪
docker compose exec jevgw jev-e2e           # 运行 13 步 L1 闭环验收并校验证据 drifts=0
docker compose exec jevgw jev-token alice   # 获取员工 alice 的控制台登录 Bearer Token
docker compose down                         # 停止服务（加 -v 同时清理 /data 持久卷）
```

就绪后即可访问：

- **OpenAI 兼容推理入口**：`http://127.0.0.1:8080/v1/chat/completions`（支持 `model: "auto"` 与 `<connection_id>/<model>`）
- **Web 控制台**：<http://127.0.0.1:8080/jev/>（输入 `jev-token <人员ID>` 即可体验对应 RBAC 视角）
- **核心验收标志**：`jev-e2e` 末行打印 `L1 闭环通过`，且 `jevctl ledger verify` 输出 `drifts=0`。

> 无 TTY 的自动化脚本中使用 `docker compose exec -T`。若需在本地修改源码、运行 `-race` 测试、压测与算法消融，请参考[本机隔离环境安装](#安装步骤)。

## 架构

### 五层架构全景与状态机

`jevgw` 单进程默认仅绑定 `127.0.0.1:8080`，通过五层清晰职责边界协同运作，避免早期微服务拆分带来的分布式事务复杂性，同时把所有外部依赖收敛在可替换接口后面：

```mermaid
flowchart TB
    Client(["外部调用方<br/>OpenAI SDK / curl / BYOK Playground"])
    Browser(["Web 浏览器<br/>/jev/ 控制台 (零构建 ESM)"])

    subgraph L1["1. 接入防护与同源守卫层"]
        HostGuard["Host 头白名单 · 严格 CSP · 禁用隐式 CORS · 限流检查"]
    end

    subgraph L2["2. 控制面与多租户治理层 (/jev/api/v1)"]
        Auth["Bearer SHA-256 鉴权 & 撤销表核验"]
        CP["8 角色 RBAC 路由 · 1-3 级同事务审批 · 密钥查看审计 (Fail-Closed)"]
        BYOKAdmin["BYOK 连接 CRUD · 短密钥安全掩码 · 双路径 /cancel 注册表"]
    end

    subgraph L3["3. 智能路由与高可用流量治理层"]
        Gate["Inference Gate & Attempt Guard (Hook 接缝)"]
        Router["Router 策略引擎 + capability_floor 能力下限守卫"]
        Guard["Jev Guarded：并发信号量 · 半开熔断 · 800ms 超时退化静态规则"]
        Filter["外发凭证预过滤与消息截断"]
    end

    subgraph L4["4. 引擎适配与安全出网层"]
        Crypto["HKDF-SHA256 + AES-256-GCM (AAD: principal|conn|kind)"]
        Bifrost["嵌入上游 Bifrost v2.6.0 (适配器与日志，源码零修改)"]
        SSRF["防重绑定 SSRF DialContext (解析检查全 IP → 直连字面量 IP)"]
    end

    subgraph L5["5. 防资损双平面状态与自愈底座 (SQLite WAL)"]
        Ledger[("jev.db 单写锁强一致账本<br/>日额度账户 · 预留冻结 · 只追加分录 · Trace")]
        Reconciler["异步对账机与宕机重启清扫 Sweep · 并发安全 Robot"]
    end

    JevAPI(["TypeSafe Jev 分类服务 (jev-1.14.0)"])
    Anthropic(["Anthropic /v1/messages (Sonnet / Opus)"])
    SelfHosted(["自部署 OpenAI 兼容端点 / mockllm"])

    Client -->|"/v1/chat/completions"| HostGuard
    Browser -->|"/jev/ & /jev/api/v1"| HostGuard
    HostGuard --> Auth
    Auth --> CP & BYOKAdmin & Gate
    Gate --> Router --> Filter --> Guard -.->|"仅 jev.mode=real"| JevAPI
    Gate <-->|"BEGIN IMMEDIATE 冻结最坏花费 W"| Ledger
    BYOKAdmin & CP <--> Ledger
    Gate --> Crypto & Bifrost --> SSRF
    SSRF -->|"仅校验后公网 HTTPS"| Anthropic
    SSRF -->|"Private CIDR 白名单"| SelfHosted
    Reconciler <-->|"usage_unknown → provisional → reconciled"| Ledger
```

为彻底杜绝“流式断连 / 并发抢占 / 进程崩盘”下的配额击穿与账目漂移，网关在 `internal/ledger` 与 `internal/reconcile` 中实现了严格的**两阶段预扣款与延迟对账状态机**：

```mermaid
stateDiagram-v2
    [*] --> held: 原子准入冻结最坏花费 W（记录 pricing_known 标记）
    held --> settled: 全部有效 Attempt 均返回精确用量（按整单 AllocateRounded 多退少补）
    held --> released: 准入后未真正发起上游请求，或首字节前全部失败（零花费全额解冻）
    held --> usage_unknown: SSE 客户端/服务端主动取消、流中断流或上游缺失 Usage
    held --> usage_unknown: 网关崩溃重启 Sweep 发现存在已发出但未完结的 Attempt
    held --> released: 网关崩溃重启 Sweep 确认零 Attempt 发出
    usage_unknown --> settled: 宽限期（默认 10 分钟）内补回完整真实用量
    usage_unknown --> provisional: 宽限期满仍缺失用量（按已交付文本估算 + 尾部余量临时结算；未定价保留 NULL）
    provisional --> settled: 事后人工对账或迟到账单回填真实用量，整单重算并记入调整分录
    provisional --> reconciled: 管理员在对账页确认结案
```

#### 核心代码模块导航

| 模块 | 职责与边界 | 源码路径 |
|---|---|---|
| **网关进程与生命周期** | 进程装配、Host 守卫、`SIGINT/SIGTERM` 有界排空、打包不变量契约测试 | `cmd/jevgw`, `internal/app`, `internal/bifrostboot` |
| **多租户 BYOK 与双路径取消** | HKDF+AES-GCM 加密、`user_connections` CRUD、并发槽位与 `/cancel` 中断、Anthropic/OpenAI 适配 | `internal/byok`, `internal/store/migrations/0006_*.sql` |
| **安全出网防线** | 禁用重定向与隐式代理、全 IP 检查后直连字面量 IP 防 DNS Rebinding SSRF | `internal/ssrf` |
| **Bifrost Hook 与推理 Gate** | Gate 鉴权准入、Attempt Guard（逐次校验允许路由表）、Stage Timing 微秒打点、结算钩子 | `internal/gateway` |
| **防资损账本与定价精度** | `BEGIN IMMEDIATE` 原子预留、`AllocateRounded` 最大余数确定性分摊、只追加分录、漂移校验 | `internal/ledger`, `internal/pricing`, `internal/store` |
| **意图路由与降级熔断** | `jev.Guarded` 半开熔断与限流、`TypeSafe Jev` HTTP 适配器、凭证预脱敏、能力下限保护 | `internal/router`, `internal/jev`, `internal/policy` |
| **RBAC 控制面与零构建前端** | 8 角色接口隔离、1-3 级审批引擎、规则问答、对账清扫、Key 机器人与无构建 ESM 控制台 | `internal/controlplane`, `internal/approval`, `internal/reconcile`, `internal/robot`, `web/console` |
| **压测、评测与运维 CLI** | 闭环/开环/取消压测器、25 项 Go 原生 IFEval 校验器、真实 Jev 重放、在线快照与账本核验 | `internal/bench`, `internal/eval`, `cmd/jevctl`, `cmd/mockllm` |

---

### 关键技术深挖：高可用、防资损、安全与可观测

1. **防资损两阶段预扣款与确定性精度对账（`internal/ledger` + `internal/reconcile`）**
   - **原子准入（Atomic Worst-Case Admission）**：每次推理执行前，按策略 `max_output_tokens` 截断上限算出最坏支出 $W$，在单个 SQLite `BEGIN IMMEDIATE` 事务内同步校验并冻结 `grant`、`个人日额度账户` 与 `部门上限`（`settled + held + W <= limit`），不通过直接返回 `402 daily_quota_exhausted`。
   - **最大余数确定性尾差分摊（`AllocateRounded`）**：同一笔请求存在主备多次 `Attempt` 时，针对皮美元（pico-USD）换算微美元（micro-USD）的舍入误差，对整单已上报用量统一执行确定性最大余数分摊，消除逐条取整带来的 `±1 µ$` 漂移或伪造超支，并通过 `jevctl ledger verify` 遍历历史分录核对零漂移。
   - **未知单价防污染原则**：无定价的自部署 BYOK 模型严格保留 `pricing_known=0`、`attempts.cost_micros=NULL` 与 `request_traces.cost_unknown=1`，即使经过 `provisional` 临时结算流程也不得将其覆盖为 `$0`。
2. **高可用流量治理与防双花降级策略（`internal/jev` + `internal/byok`）**
   - **多层保护壳（`jev.Guarded`）**：外部意图分类请求受并发信号量、连续错误半开熔断器（`closed -> open -> half_open`，区分连接级故障与单请求异常）及 `800ms` 硬超时保护；触发限流、熔断或凭证命中预过滤规则时，零重试直接降级静态路由规则并照常放行推理。
   - **首字节禁重试（Stream-Safe Fallback）**：在向客户端写出第一个 SSE 有效字节或触发用户主动取消后，网关自动封锁 fallback 重试通道，防止上游重复扣费并保证端到端可取消语义。
3. **多租户纵深防御体系（`internal/ssrf` + `internal/byok` + `internal/controlplane`）**
   - **密文 AAD 与防降级隔离**：主密钥通过 HKDF 派生，每条 BYOK 凭据使用 `AES-256-GCM` 并以 `principal_id|connection_id|kind` 作为 AAD 密文绑定；严禁 Anthropic 连接提交消费级订阅 token（`sk-ant-oat*` / `sessionKey` / Cookie）；跨用户查询、更新或推理连接一律返回 `404`。
   - **字面量 IP 直连防 DNS 重绑定**：`internal/ssrf` 在连接注册期与实际拨号期双重验证域名解析的所有 A/AAAA 记录，屏蔽云元数据网段（`169.254.0.0/16`）与未加白的私有/回环 CIDR，并由自定义 `DialContext` 直接拨号验证后的字面量 IP 地址，消除校验后解析切换（TOCTOU）风险。
   - **敏感审计 Fail-Closed**：密钥明文查看接口（`/grants/{id}/reveal`）受频控保护且强制执行审计先写/同事务落库，审计写入失败则接口拒绝返回明文。
4. **全链路可观测性与供应链交付规范**
   - 每个请求由服务端签发 `UUIDv7` 作为 `x-jev-request-id`，记录细粒度毫秒级阶段耗时（`auth` / `route` / `admit` / `ttft` / `total`）并回传 `x-jev-*` 诊断响应头；前端控制台禁止内联脚本与 `innerHTML`，并通过服务端字段白名单控制开发人员（看候选/排除/日志）与普通员工（看白话结果）的数据可见性隔离。

---

### 压测瓶颈剖析与云原生演进路线

在单机 10 核环境下执行 `./bin/jevctl bench -target byok` 的端到端压测结果显示：网关自身无状态计算极为轻量——意图路由决策（`route_ms`）在并发 1 / 5 / 10 下始终稳定在 **`0.20–0.58 ms` p50**；Open-Loop `30.0 req/s` 恒定到达率下三策略均实现 **100% 协议完成（零丢包、零卡死）**。同时压测也诚实暴露了单机存储上限：当并发上升至 5–10 且跨连接并行落账时，**单进程 SQLite WAL 写入串行化与 AEAD 解密**使 `auth`/`admit` p95 尾延迟上升至 **`15–150 ms`**。

若需从单机版横向扩展为可面向多团队公共服务的云原生双平面架构（无需在当前单体中强引入 Kafka 或重型微服务），仓库内已沉淀完备的免费云平台模板配置与迁移校验脚本（见 [`config/cloud/README.md`](config/cloud/README.md)）：

- **边缘与前端控制面（Cloudflare Workers / Pages + R2 + Drizzle + BetterAuth）**：利用边缘节点承接静态 UI、TLS 终结与会话态认证，R2 承接长周期归档导出。
- **分布式数据账本与状态层（Supabase PostgreSQL + Upstash Redis）**：将 SQLite 全局单写锁平滑下沉为 Postgres **用户/部门级行锁（`SELECT ... FOR UPDATE`）**与只追加流水表，彻底消除跨租户写锁竞争，Upstash Redis 承接跨实例滑动窗口限流与熔断态共享。

---

## 安装

### 环境要求

支持 **Docker Compose（零本机编译器部署）** 与 **macOS Apple Silicon 本机隔离环境（开发/压测/源码修改）** 两种路径：

**方式一：Docker**

| 依赖 | 说明 |
|---|---|
| Docker（带 Compose v2） | 已在 macOS Colima（`linux/arm64`）与 GitHub Actions `ubuntu-latest`（`linux/amd64`）完整验证；镜像使用 `@sha256` 摘要锁定且以 `UID 10001` 非 root 用户运行 |
| 网络 | 首次构建需拉取基础镜像和 Go 模块依赖 |
| 磁盘与算力 | 运行时镜像约 `540 MB`（Debian `bookworm-slim`），构建缓存约 `5 GB`；4 核环境首次构建约 `8` 分钟 |

**方式二：本机隔离环境（推荐用于二开与跑测）**

| 依赖 | 说明 |
|---|---|
| macOS Apple Silicon（`darwin-arm64`） | 引导脚本锁定 SHA-256 校验包，不污染全局环境（其他平台需先扩展 `scripts/devenv/versions.env` 与 `bootstrap.sh`） |
| 基础系统工具与 C 编译器 | 需具备 `curl`、`tar`、`shasum` 及 Xcode Command Line Tools（SQLite CGO 驱动需要：`xcode-select --install`） |
| 磁盘空间 | 全量构建约 `4 GB`；完整测试及可选 UI 构建缓存约需预留 `15 GB` |

隔离工具链统一锁定安装在项目内 `.devenv/` 目录（已被 `.gitignore` 忽略）：

| 工具 | 锁定版本 | 用途 |
|---|---|---|
| Go | `1.27.4`（`-tags sqlite_static`） | 网关编译、`-race` 与集成测试 |
| Node.js | `24.22.3` | 控制台 103 项单测与可选上游 UI 构建 |
| Python | `3.12.16` | 文档校验与 spec-first 审查脚本 |
| spec-first | `1.16.0` | 工程计划与规范工作流 |

### 安装步骤

**Docker 方式**

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

docker compose up -d --build   # 构建并等待 /jev/readyz 健康检查通过
```

容器内默认通过 `tini` 作为 1 号进程转发信号，保证退出时触发至多 `20s + 5s` 优雅排空并在非 `0` 码前完成账本收尾。容器日志中出现 “listening on non-loopback address … over plain HTTP” 属于预期行为：`compose.yaml` 已将端口严格收敛在宿主机回环地址 `127.0.0.1:8080`（受 `packaging_test.go` 单测护栏守护）。

**本机隔离环境**

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

scripts/devenv/bootstrap.sh   # 下载并 SHA-256 校验安装全部工具链至 .devenv/
scripts/devenv/doctor.sh      # 校验 PATH 解析严格命中 .devenv/
scripts/dev/build.sh          # 编译 ./bin/{jevgw,jevctl,mockllm,jevbench}
```

可选增强：`scripts/dev/build-bifrost-ui.sh` 可从上游固定 commit 构建嵌入 `/` 根路径的原生 Bifrost UI；不运行此脚本不影响 `/jev/` 主控制台正常工作。日常在终端手敲 `go`/`node` 前可执行 `source scripts/devenv/activate.sh` 或使用 `scripts/devenv/run.sh <cmd>` 包装。

### 配置

默认零修改即以 `config/jev.example.yaml` + `mockllm` + `mock` Jev 运行。完整配置体系与密钥隔离模板如下：

| 路径 / 卷 | 作用与安全约束 |
|---|---|
| `config/jev.yaml` | 主运行配置（时区、组织架构、每日额度、审批阈值、路由与 Jev 参数），由 `config/jev.example.yaml` 复制，强校验拒绝未知键 |
| `config/models.yaml` | 全局可用模型注册表（档位、输入/输出单价、上下文窗口、多模态/工具能力标记） |
| `config/real-verify.example.yaml` | YAML 驱动受控外部真机联调模板；本地复制为 `config/real-verify.local.yaml`（`0600`，已被 gitignore），默认 `authorize_real_spend: false` 锁定防误刷 |
| `config/cloud/*.example.yaml` | 云原生升级平台（Cloudflare / Supabase / Upstash / BetterAuth / Resend / AI Gateway）每平台 YAML 凭证模板，详见 [`config/cloud/README.md`](config/cloud/README.md) |
| `.devenv/run/secrets.env` / `/data` | `up.sh` 或容器启动时自动生成（`0600` 权限，脚本永不回显明文），保存人员静态登录 Token、Bifrost 管理凭证与加密主密钥 |

| 核心环境变量 | 说明 |
|---|---|
| `JEV_PORT` / `JEV_CONFIG` | 指定网关监听端口（默认 `8080`）与配置文件路径（默认 `config/jev.yaml`） |
| `JEV_DEV_MODE=1` | 仅本机隔离环境有效且强制回环监听：启用 `x-jev-strategy` 与 `x-jev-mock-fault` 故障注入压测头 |
| `JEV_SKIP_BUILD=1` / `JEV_START_MOCKLLM=0` | `up.sh` 跳过重编译 / 容器接真实外部上游时禁用内置 `mockllm` 伴随启动 |
| `JEV_TOKEN_<ID>` | 对应人员的静态 Bearer Token；容器内可通过 `docker compose exec jevgw jev-token <id>` 获取 |
| `OPENAI_API_KEY` / `JEV_TYPESAFE_API_KEY` | 分别用于激活示例中的 `openai/gpt-4o-mini` 或真实 TypeSafe Jev 分类服务（强烈建议使用 `config/real-verify.local.yaml` 受控预算模式） |

启用真实外部 Jev 分类需同时满足：`jev.mode: real`、`jev.send_content: true` 与有效 `JEV_TYPESAFE_API_KEY`（缺任一项时降级输出一条告警并使用静态规则）。

> [!WARNING]
> 开启真实 Jev 分类会将请求中**最后一条用户消息（截断后）**外发至外部服务；请先完成内部数据合规审阅。网关虽内置基于规则与正则的前置拦截器（含附件、超长文本或疑似 API Key / 私钥 / JWT 特征直接跳过外发），但不能穷举识别全部 PII 个人隐私信息，详见[路由与 Jev 设计](docs/design/routing-and-jev.md)第 3 节。

## 用法

### 启动、演示与停止

| 运维动作 | Docker 方式 | 本机隔离环境 |
|---|---|---|
| 启动并等待健康就绪 | `docker compose up -d --build` | `scripts/dev/up.sh`（轮询 `/jev/readyz` 通过后返回） |
| 13 步 L1 闭环演练 | `docker compose exec jevgw jev-e2e` | `scripts/dev/e2e.sh` |
| 获取个人 Token | `docker compose exec jevgw jev-token alice` | 读取 `.devenv/run/secrets.env` 中的 `JEV_TOKEN_ALICE` |
| 实时日志查看 | `docker compose logs -f jevgw` | `.devenv/run/jevgw.log` |
| 账本零漂移校验 | `docker compose exec jevgw jevctl ledger verify -db /data/jev.db` | `./bin/jevctl ledger verify -db .devenv/run/jev.db` |
| 停机 / 清空状态 | `docker compose down`（加 `-v` 删卷） | `scripts/dev/down.sh`（加 `--purge` 清理目录） |

一次全新实例跑完 13 步闭环 `jev-e2e` 的实测输出示例（ID 随运行时生成）：

```text
[e2e.sh] [1/13] 就绪检查 /jev/readyz（刚启动时后台机器人跑完第一轮之前是 503，最多等 30 秒）
[e2e.sh] [2/13] 等待 alice 的默认 Key 自动开通
[e2e.sh]     default key grant 01a22151-…
[e2e.sh] [3/13] alice 查看 Key 两次；olivia 在审计中看到两条查看记录
[e2e.sh]     key prefix sk-bf-fbc53b…
[e2e.sh]     审计中有 2 条查看记录
[e2e.sh] [4/13] 非流式调用 model=auto
[e2e.sh]     request 01a22151-… → jev / target mockllm/cheap-mini / served mockllm/cheap-mini
[e2e.sh] [5/13] 流式调用 model=auto
[e2e.sh]     request 01a22151-… → jev / target mockllm/strong-pro / served mockllm/strong-pro
[e2e.sh] [6/13] 越权与无效 Key 被拒
[e2e.sh] [7/13] 按 x-jev-request-id 追踪：开发人员看得到路由细节，员工只看到白话解释
[e2e.sh]     01a22151-…: source=jev reason=jev_task_type=rewrite_summarize target=mockllm/cheap-mini served=mockllm/cheap-mini attempts=1 latency=13ms cost=8µ$
[e2e.sh]     alice 看到：正常完成
[e2e.sh] [8/13] alice 今天的额度按结算金额减少
[e2e.sh]     今日已结算 713µ$ / 上限 25000000µ$，剩余 24999287µ$
[e2e.sh] [9/13] 一级提额：每天 +$1 × 1 天（≤ $100 只需团队负责人 erin）
[e2e.sh] [10/13] 两级提额：每天 +$4 × 30 天（合计 $120，需要 erin 与 bob）
[e2e.sh]     今日上限 25000000 → 26000000 → 30000000 µ$
[e2e.sh] [11/13] 智能助手：alice 问额度、要求转人工；olivia 在问答运营看到
[e2e.sh]     转人工 01a22151-… 已进入队列（待转交 1）
[e2e.sh] [12/13] olivia 撤销 alice 的默认 Key：旧 Key 立即被拒，新默认 Key 立即换发
[e2e.sh]     新默认 Key 01a22151-…
[e2e.sh] [13/13] frank（财务）查看部门成本；jevctl ledger verify
    platform: total=713µ$ admitted=2 rejected=2 in_flight_held=0µ$
    research: total=0µ$ admitted=0 rejected=0 in_flight_held=0µ$
accounts=9 reservations=2 entries=12 drifts=0
[e2e.sh] L1 闭环通过：默认 Key 01a22151-… → 01a22151-…，本次结算 713µ$
```

### 调用推理接口

OpenAI 兼容接口（`POST /v1/chat/completions`）可直接使用标准 SDK 或 `curl` 调用，同时通过控制面 `/jev/api/v1` 管理 Key 查看、日额度与审批流：

```bash
BASE=http://127.0.0.1:8080
tok() { grep "^JEV_TOKEN_$1=" .devenv/run/secrets.env | cut -d= -f2-; }
# Docker 环境下改为：tok() { docker compose exec -T jevgw jev-token "$1"; }

# 1. 查询个人默认 Key（取 kind=default 且 active 的 id 作为 <grant_id>）
curl -s $BASE/jev/api/v1/me/keys -H "Authorization: Bearer $(tok ALICE)"

# 2. 查看明文 Key（强制记入审计且限频 10 次/分钟）
curl -s -X POST $BASE/jev/api/v1/grants/<grant_id>/reveal -H "Authorization: Bearer $(tok ALICE)"

# 3. 发起 model=auto 智能路由推理请求（也可传入范围内指定模型或 BYOK <connection_id>/<model>）
curl -si $BASE/v1/chat/completions -H "Authorization: Bearer <key>" -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"用一句话解释 Raft 领导选举"}]}'

# 4. 发起临时提额申请（每天 +$10 × 3 天，合计 $30 触发一级审批）并由团队负责人 erin 批准
curl -s -X POST $BASE/jev/api/v1/approval-requests -H "Authorization: Bearer $(tok ALICE)" -H 'Content-Type: application/json' \
  -d '{"kind":"quota_increase","payload":{"extra_micros_per_day":10000000,"days":3},"reason":"上线压测"}'
curl -s -X POST $BASE/jev/api/v1/approval-requests/<request_id>/approve -H "Authorization: Bearer $(tok ERIN)" \
  -H 'Content-Type: application/json' -d '{"step":0}'
```

每个推理响应均携带标准透传可观测头，拒绝请求则返回明确错误码（如日额度不足返回 `402 daily_quota_exhausted` 并附当前上限、已用、在途冻结及零点刷新时刻）：

| 响应头 | 含义说明 |
|---|---|
| `x-jev-request-id` | 网关生成的全局 `UUIDv7` 唯一请求 ID，供全链路详情查询与排障 |
| `x-jev-route-source` | 决策来源：`jev`、`static`、`static_fallback`、`fixed`、`explicit` |
| `x-jev-target-model` | 放行准入时选中的主目标模型 |
| `x-jev-fallbacks` | 准入事务批准的可用备选 Fallback 模型链 |
| `x-jev-served-model` | 最终实际返回有效响应的上游模型 |
| `x-jev-reject-code` | 准入拒绝错误码（如 `daily_quota_exhausted`、`model_not_permitted`） |

接口契约详表见[推理接口规范](docs/api/inference.md)与 [`api/openapi.yaml`](api/openapi.yaml)。

### 控制台

浏览器访问 <http://127.0.0.1:8080/jev/> 并使用任一身份 Token 登录，前端动态渲染服务端返回的权限菜单与企业时区时间：

| 角色（示例配置账号） | 专属工作台视图 | 严格服务端数据域 |
|---|---|---|
| **员工**（`alice`、`carol`） | 个人视图（首页“我的 AI”） | 仅本人配额、Key、申请与个人白话追踪 |
| **团队负责人**（`erin`、`hank`） | 一级审批、团队用量、本团队请求 | 本团队下属数据 + 个人页 |
| **部门负责人**（`bob`、`dan`） | 二级审批、团队用量、本部门请求 | 本部门下属数据 + 个人页 |
| **企业管理层**（`grace`） | 三级审批、团队用量、全量请求追踪 | 全企业汇总（无个人 Key 与额度） |
| **企业 AI 管理员**（`olivia`） | Key 分配、异常请求、对账、问答运营、审计、请求追踪 | 全企业运行态势与风险操作审计（不可批额度、不看部门账本明细） |
| **开发人员**（`devin`） | 开发者看板、全量请求追踪（含路由推理/候选/排除细节） | 全企业底层诊断信息 |
| **财务**（`frank`） | 部门成本 | 仅各部门月度核算（不可看明文 Key 与单条调用内容） |
| **平台管理员**（`root`） | AI 管理员 + 开发人员 + 财务视图并集 | 全企业平台视角（不越权参与业务审批） |

#### 员工：额度、Key、申请与自助问答

Alice 作为平台工程部员工，只能查看个人日额度（已结算 + 在途冻结 = 已用）、最近查看记录及 14 天用量折线；明文 Key 在弹窗关闭后立即销毁不留存。

![员工 Alice 的“我的 AI”][shot-my-ai]

<details>
<summary>展开查看：额度触顶拦截（Carol）、多级申请进度、BYOK 全套面板与智能自助问答截图</summary>

1. **额度耗尽与准入拦截（`402 daily_quota_exhausted`）**：Carol 当日消耗 `$24.99` 后已不足以预留强档请求的最坏花费 $W$，请求在 Gate 层直接被拦截并展示正在等待二级的提额申请。

![员工 Carol 的“我的 AI”：额度用完][shot-my-ai-exhausted]

2. **我的申请（提额与新 Key 多级进度 + 随时撤回）**：

![员工 Carol 的“我的申请”][shot-my-requests]

3. **v0.4 多租户 BYOK 实战面板**：分别演示凭据只写掩码与未知单价标识（`#/me/connections`）、SSE 实时流渲染与取消（`#/me/playground`）以及分阶段毫秒耗时分解（`#/requests/{id}`）：

![v0.4 模型连接管理与 BYOK 用量汇总][shot-byok-connections]
![v0.4 在线调用与 SSE 响应追踪][shot-byok-playground]
![v0.4 BYOK 请求详情与分阶段耗时][shot-byok-trace-detail]

4. **员工视角请求白话追踪 vs 零大模型成本规则问答助手**：员工详情不透出模型路由决策树与排除理由，信息分层恰当；智能助手根据账本与规则直出带动作链接的精确答复，不能解答时一键转人工队列。

![员工 Alice 的“我的请求”][shot-my-calls]
![员工 Alice 看到的请求详情][shot-request-employee]
![智能助手][shot-assistant]

</details>

#### 管理者：逐级审批，查看团队用量

提额总额（每日增量 × 天数）`≤ $100` 触发一级审批，`≤ $500` 二级，`> $500` 三级；当申请人本人就是团队/部门负责人时，引擎自动向上跳过自身所在层（禁止自批）并在最终一级批准同事务内立即提高当日配额，无需等待定时任务。

![部门负责人 Dan 的“审批”][shot-approvals]

<details>
<summary>展开查看：高管跳级审批与部门/团队用量分布</summary>

![企业管理层 Grace 的“审批”][shot-approvals-executive]
![部门负责人 Dan 的“团队用量”][shot-team-usage]

</details>

#### 企业 AI 管理员：Key 分配、异常、问答运营、对账与审计

Olivia 管理人员离职停用回收、泄露秒级撤销重发默认 Key、异常故障统计、人机转交队列、`usage_unknown` 账本核销以及敏感行为审计溯源（审计记录中绝不落盘 Key 明文或哈希）。

![企业 AI 管理员 Olivia 的“Key 分配”][shot-key-admin]

<details>
<summary>展开查看：异常请求分类、问答运营队列、账本对账结案与不可篡改审计流水</summary>

![企业 AI 管理员 Olivia 的“异常请求”][shot-anomalies]
![企业 AI 管理员 Olivia 的“智能问答”][shot-support-admin]
![企业 AI 管理员 Olivia 的“对账”][shot-reconciliation]
![企业 AI 管理员 Olivia 的“审计”][shot-audit]

</details>

#### 开发人员：运行状态与路由细节

Devin 看板聚焦进程健康与性能排障：实时并发槽位、Jev 熔断器与限流态、SQLite DB/WAL 尺寸、近态错误码与延迟 `p50/p95`、脱敏后生效配置，以及逐请求完整的 **Jev 分类 → 候选排除原因 → Fallback 切换 → Bifrost 日志直链**。

![开发人员 Devin 的“开发者看板”][shot-dev-overview]
![开发人员 Devin 的“请求追踪”][shot-requests]
![开发人员 Devin 看到的请求详情][shot-request-detail]

<details>
<summary>展开查看：Jev 分类超时触发无损回退静态规则的全链路证据</summary>

![请求详情：Jev 超时][shot-request-jev-timeout]

</details>

#### 财务：按部门看成本

Frank 视图严格汇总“已结算 + 临时结算 + 调整”成本；在途冻结额与平台路由服务本身耗费单独分列，保证财务对账口径绝对清晰。

![财务 Frank 的“部门成本”][shot-costs]

### 命令行参数

`jevgw` 主进程核心启动参数：

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-app-dir` | 无（必填） | Bifrost 内部状态目录（本地脚本使用 `.devenv/run/bifrost`） |
| `-config` / `-models` | `config/jev.yaml` / `config/models.yaml` | 主运行配置与可路由模型注册表 |
| `-db` | `.devenv/run/jev.db` | SQLite WAL 账本文件路径（单写锁机制要求独占打开） |
| `-host` / `-port` | `127.0.0.1` / `8080` | 监听地址（若需监听非回环地址请在前方部署 TLS 终结网关） |
| `-log-level` | `info` | 日志级别（`debug` / `info` / `warn` / `error`） |
| `-eval-report` | `eval/out/report.json` | 注入开发者看板展示的最新路由评测结果 |

`jevctl` 运维管理工具链常用指令：

```bash
./bin/jevctl ledger verify -db .devenv/run/jev.db          # 校验日账户、在途预留与只追加分录零漂移（drifts=0 退出 0）
./bin/jevctl backup -db .devenv/run/jev.db                 # 执行一致在线快照（SQLite VACUUM INTO，权限自动锁定 0600）
./bin/jevctl migrate status -db .devenv/run/jev.db         # 检查 0001-0006 内置数据库迁移执行状态
./bin/jevctl principals -config config/jev.example.yaml    # 列出全部系统身份与对应 Token 环境变量名（不泄露密钥）
./bin/jevctl real-verify-config -check config/real-verify.local.yaml  # 离线预检真实外部联调 YAML 预算锁与凭据完整性

set -a; source .devenv/run/secrets.env; set +a
./bin/jevctl reconcile run -as olivia                      # 手动触发一轮强制对账与清扫
```

`mockllm` 默认监听 `127.0.0.1:18080`（可通过 `-addr` 调整，需与 `config/models.yaml` 一致），故障注入标记详见 [mockllm 文档](docs/dev/mockllm.md)。

### 常用配置项

摘要展示 `config/jev.example.yaml` 中的高频调优策略项：

| 配置键 | 示例值 | 策略含义 |
|---|---|---|
| `org.timezone` | `Asia/Shanghai` | 企业业务时区：每日基础额度按此零点刷新 |
| `quota.daily_base_micro_usd` | `25000000` | 单人基础每日额度（`$25`，次日新日账户生效） |
| `quota.max_extra_per_day_micro_usd` / `max_raise_days` | `200000000` / `30` | 单日提额叠加封顶 `$200` / 最长连续 30 天 |
| `approvals.quota_increase_levels` | `<=100` 1级, `<=500` 2级, 其余3级 | 分层提额审批规则（另有 `new_key_levels: 1`） |
| `provisioning.default_key_validity` | `8760h` | 默认受限 Key 有效期（365 天到期自动平滑换发） |
| `router.default_strategy` / `jev.mode` | `jev` / `mock` | 路由主策略与分类器模式（`mock` / `real` / `off`） |
| `jev.deadline` | `800ms` | Jev 外发超时期限，超时或熔断时自动降级静态规则 |
| `policy.capability_floor` | `true` | 能力下限守卫：期望档位无满足多模态/工具能力模型时自动升至可服务最低档 |
| `policy.default_max_output_tokens` | `1024` | 有效最坏输出截断上限，直接封控最坏预留冻结额 $W$ |
| `policy.max_in_flight_per_grant` | `16` | 单 Key 最大在途并发，超限立即返回 `429` |
| `reconcile.grace_period` | `10m` | `usage_unknown` 宽限期，到期由对账机执行 `provisional` 临时结算 |

### 评测

以下命令统一遵循剥离宿主真实 API Key 的隔离规范（仅受控联调入口读取本地锁定的 YAML 配置）：

```bash
# 1. 四层路由策略对比评测（输出至 eval/out/report.md）
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/eval.sh

# 2. 3 分钟 BYOK 全闭环端到端实测（隔离 404 + SSE + 双路径取消 + 未知单价 + drifts=0）
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/byok-demo.sh

# 3. 本地一致性在线快照（0600）+ 异目录冷启动恢复 + 零漂移校验演练
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/backup-restore-drill.sh

# 4. BYOK 高并发工程压测（并发 1/5/10、30 req/s Open-Loop、10 路流式并发取消释放）
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY \
  ./bin/jevctl bench -target byok -rounds 3 -samples 40 -warmup 5 \
  -concurrency 1,5,10 -rps 30 -rps-duration 4s -cancel-n 10 \
  -ttft-ms 10 -stream-interval-ms 3 -out eval/out/bench-byok

# 5. 零成本离线重放真实 TypeSafe Jev (jev-1.14.0) 210 题四层消融（支持 -classifier mock|real-replay|real-live）
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY \
  ./bin/jevctl algo-eval -classifier real-replay -split test -out eval/out/algo-real-test

# 6. 受控预算锁真实外部 API 联调（需配置 config/real-verify.local.yaml 并将 authorize_real_spend 设为 true）
./scripts/dev/real-verify.sh
```

完整 18 单元压测宽表、6×6 意图混淆矩阵、25 项零自判 Go 原生 IFEval 规则校验证据与三项单因素消融数据，请直阅 [`docs/validation/engineering-benchmark.md`](docs/validation/engineering-benchmark.md) 与 [`docs/validation/algorithm-and-ablation-eval.md`](docs/validation/algorithm-and-ablation-eval.md)。

### 测试

```bash
# 全量本机质检门禁：go vet + go test -race + 非 -race 全集成套件 + 103 项前端单测
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/test.sh

# 完整生命周期验收：L1 闭环 + 断连对账 + 控制台走查 + 四策略评测 + 零漂移校验
env -u ANTHROPIC_API_KEY -u OPENAI_API_KEY -u JEV_TYPESAFE_API_KEY ./scripts/dev/e2e-full.sh

# Docker 路径全链路验收：构建非 root 镜像 + 持久卷重启校验 + 优雅停机时间校验
./scripts/dev/docker-e2e.sh

# 在与 GitHub Actions 一致的纯 Linux 容器内执行 Go 静态检查与双遍测试
docker build --target test .
```

> 说明：`test.sh` 将 `-race` 单元测试与集成测试拆分为两遍运行，原因是锁定版本的上游 Bifrost 依赖在 `-race` 下存在两处上游原生数据竞争（调用栈完全不含本仓代码）。

## 从 v0.2 升级

v0.3 起存在配置字段与接口兼容性变更；升级前务必通过 `jevctl backup` 备份并另存原配置文件以备快速回滚：

- **配置与角色**：`engineer`/`manager`/`ops` 已更名为 `employee`/`dept_head`/`ai_admin`；一级审批依赖 `departments[].teams` 下的 `team_lead`，`executive` 禁止归属部门。
- **API 变更**：移除 `/applications*`、`/grants/{id}/reset-reveal` 与 `GET /grants`；统一迁移至 `/approval-requests`、`GET /me/keys` 及反复可查且强制审计的 `POST /grants/{id}/reveal`。
- **数据迁移与安全回滚**：首次启动自动执行迁移前会同目录生成 `jev.db.pre-v0005-<UTC>.bak` 快照。如需回滚，停机后恢复该快照为 `jev.db`（同步清理 `-wal`/`-shm` 伴随文件），换回 v0.2 配置文件启动即可，快照之后新签发 Key 需在 Bifrost 侧停用。详尽步骤见[账本与对账 §7](docs/design/ledger-and-reconciliation.md)。

## 文档

| 类别 | 文档入口 | 核心内容 |
|---|---|---|
| **英文主主页 & 简历材料** | [`README.md`](README.md) · [`resources.md`](resources.md) | 面向北美工程师的英文主门面、端到端简历项目剖析、JD 对标 Bullet 与 VO 深挖 |
| **英文架构与评测报告** | [`docs/en/architecture-and-byok.md`](docs/en/architecture-and-byok.md) · [`docs/en/benchmarks-and-eval.md`](docs/en/benchmarks-and-eval.md) | English BYOK Architecture Specs & Benchmark / Real-Jev Ablation Summary |
| **v0.4 交付总索引** | [`docs/validation/final-delivery-index.md`](docs/validation/final-delivery-index.md) | 全部模块导航、一键复现脚本与审计清单 |
| **真实外部联调实录** | [`docs/validation/real-external-verification.md`](docs/validation/real-external-verification.md) | Anthropic Sonnet/Opus + SSE、自建模型与真实 `jev-1.14.0` 全链路 `$0.008972` 实测凭证 |
| **BYOK 架构与技术权衡** | [`docs/design/byok-architecture.md`](docs/design/byok-architecture.md) · [`docs/design/architecture-and-tradeoffs.md`](docs/design/architecture-and-tradeoffs.md) | BYOK 密文隔离、双路径取消时序、`D1`–`D13` 架构决策取舍 |
| **压测与算法消融详表** | [`docs/validation/engineering-benchmark.md`](docs/validation/engineering-benchmark.md) · [`docs/validation/algorithm-and-ablation-eval.md`](docs/validation/algorithm-and-ablation-eval.md) | 闭环 18 单元、30 RPS Open-Loop、10 并发流取消与真实 Jev `210` 题四层评测 |
| **云原生双平面配置** | [`config/cloud/README.md`](config/cloud/README.md) | Cloudflare + Supabase Postgres + Upstash + BetterAuth + Resend 每平台 YAML 准备包 |
| **账本、路由、角色与安全模型** | [`docs/design/ledger-and-reconciliation.md`](docs/design/ledger-and-reconciliation.md) · [`docs/design/routing-and-jev.md`](docs/design/routing-and-jev.md) · [`docs/design/roles-quota-approvals.md`](docs/design/roles-quota-approvals.md) · [`docs/design/threat-model.md`](docs/design/threat-model.md) | 核心子系统设计白皮书与信任边界分析 |
| **接口契约与未验证披露** | [`docs/api/inference.md`](docs/api/inference.md) · [`api/openapi.yaml`](api/openapi.yaml) · [`docs/unverified.md`](docs/unverified.md) · [`CHANGELOG.md`](CHANGELOG.md) | 推理/控制面完整契约及全部当前能力边界说明 |

## 已知限制

所有待验证范围及工程边界均毫无保留披露于 [`docs/unverified.md`](docs/unverified.md)，核心边界如下：

- **210 题算法评测的候选模型回答模拟**：v0.4 已完成全部 `210` 题针对真实 `jev-1.14.0` 的在线意图分类与耗时采集（[`eval/datasets/jev_real_classifications_v1.json`](eval/datasets/jev_real_classifications_v1.json)），并在 `real-verify.sh` 中端到端实测了 Anthropic 与自建模型真实生成；但在 210 题批量成本对比矩阵中，候选大模型输出仍使用固定 `model_eval_profiles.json` 画像配合 25 项 Go 原生 IFEval 检验器，以确保零随机性与低成本复现。此外，真实 Jev 加权复杂度分值分布在 `[0.000, 2.960]`，导致默认 `complexity_strong_threshold: 3` 在未校准调参前从未在消融 2 触发；内置 `openai/gpt-4o-mini` 模板未用真实 OpenAI Key 核价。
- **单进程单机 WAL 写锁上限**：所有持久化运行态集中于单节点 SQLite WAL；并发 10 时跨连接写账本会导致 `auth`/`admit` p95 尾延迟攀升至 `15–150 ms`（当前版本定位为模块化单体与小团队私有化部署；多节点集群化需按 [`config/cloud/README.md`](config/cloud/README.md) 迁往 Postgres 行锁实现）。
- **静态认证令牌边界**：内置控制面采用不过期静态 Bearer Token（明文查看严格审计限频且可随时经 `ai_admin` 吊销生效）；面向公网 SaaS 部署时需在前置网关接入 TLS 终结与 BetterAuth / OIDC 短期会话。
- **平台覆盖差异**：容器交付物已在 macOS Colima (`linux/arm64`) 与 GitHub Actions (`ubuntu-latest` `linux/amd64`) 验证通过；本机 `.devenv/` 引导脚本仅针对 macOS Apple Silicon (`darwin-arm64`)。
- **计费精度与助手范围**：尚未建模 Prompt Caching 缓存折扣及分级阶梯单价；月度部门财务汇总按 UTC 归属（日常配额刷新按企业时区），导致月初边界存在跨时区小时级归属差；智能问答采用无大模型损耗的确定性规则匹配，仅涵盖配额/申请/排障等核心高频意图。

## 贡献

欢迎通过 Issue 与 Pull Request 参与改进；请遵守以下工程交付门禁（本仓基于 [spec-first](https://github.com/leo-kuang-ai/spec-first) 开展规格驱动研发，详规见 [`CLAUDE.md`](CLAUDE.md)）：

1. 修改代码逻辑前先编写可复现失败的测试用例；
2. 从 `main` 拉取分支并全部使用 `.devenv/` 工具链完成提交前全量检验（`./scripts/dev/test.sh`），涉及容器或运行脚本改动时补充 `./scripts/dev/docker-e2e.sh`；
3. 严禁修改嵌入的 `Bifrost` 上游源码（边界见[与上游的边界](docs/contribution-boundary.md)），严禁提交任何明文凭据或 `.devenv/` 运行目录；
4. 安全漏洞请通过仓库 Security 页面 “Report a vulnerability” 通道私密上报，勿在公开 Issue 披露可利用细节；
5. 本期明确边界外范围（Non-Goals）：Java 控制面重写、引入 Kafka 消息总线、多地域强一致跨洲复制。

## 许可证

- **本仓代码与文档**：基于 [MIT 许可证](LICENSE) 开源发布。
- **嵌入式第三方组件**：底层适配引擎 [maximhq/bifrost](https://github.com/maximhq/bifrost) 遵循 Apache License 2.0；workflow 工具来自 MIT 授权的 [spec-first](https://github.com/leo-kuang-ai/spec-first)。完整归属与声明见 [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md) 及[与上游的边界 §5](docs/contribution-boundary.md)。

[badge-version]: https://img.shields.io/badge/%E7%89%88%E6%9C%AC-v0.4.0-blue
[badge-ci]: https://github.com/createrW/jev-routing/actions/workflows/ci.yml/badge.svg
[badge-go]: https://img.shields.io/badge/Go-1.27.4-00ADD8?logo=go&logoColor=white
[badge-node]: https://img.shields.io/badge/Node.js-24.22.3-339933?logo=nodedotjs&logoColor=white
[badge-bifrost]: https://img.shields.io/badge/Bifrost-v2.6.0-6E56CF
[badge-race]: https://img.shields.io/badge/go%20test-race%20clean-success
[badge-drifts]: https://img.shields.io/badge/Ledger-drifts%3D0-brightgreen
[badge-license]: https://img.shields.io/badge/%E8%AE%B8%E5%8F%AF%E8%AF%81-MIT-green

[role-employee]: docs/img/role-employee.png "员工 Alice 登录后的首页：我的 AI"
[role-manager]: docs/img/role-manager.png "部门负责人 Dan 登录后的首页：审批"
[role-ai-admin]: docs/img/role-ai-admin.png "企业 AI 管理员 Olivia 登录后的首页：Key 分配"
[role-developer]: docs/img/role-developer.png "开发人员 Devin 登录后的首页：开发者看板"
[shot-my-ai]: docs/img/console-my-ai.png "员工的“我的 AI”：今天的额度、上限构成、刷新时刻、Key 与查看记录、近 14 天用量"
[shot-my-ai-exhausted]: docs/img/console-my-ai-exhausted.png "额度用完的员工：今天已用 $24.99 / 上限 $25.00"
[shot-my-requests]: docs/img/console-my-requests.png "员工的“我的申请”：被驳回的新 Key 申请与等待第二级的提额申请"
[shot-my-calls]: docs/img/console-my-calls.png "员工的“我的请求”：每个请求的结果与白话说明"
[shot-request-employee]: docs/img/console-request-employee.png "员工看到的请求详情：结果说明、模型、耗时、费用与每次调用，没有路由细节"
[shot-assistant]: docs/img/console-assistant.png "智能助手：问今天的额度，回答带动作链接"
[shot-approvals]: docs/img/console-approvals.png "部门负责人的“审批”：第一级已通过、轮到第二级的提额申请"
[shot-approvals-executive]: docs/img/console-approvals-executive.png "企业管理层的“审批”：跳过申请人所在的一级后的三级申请"
[shot-team-usage]: docs/img/console-team-usage.png "部门负责人的“团队用量”：本部门每个成员今天与近 14 天的用量"
[shot-key-admin]: docs/img/console-key-admin.png "企业 AI 管理员的“Key 分配”：每个人的 Key、今天的额度使用、停用与重新开通"
[shot-anomalies]: docs/img/console-anomalies.png "企业 AI 管理员的“异常请求”：按类别计数与白话说明"
[shot-support-admin]: docs/img/console-support-admin.png "企业 AI 管理员的“智能问答”：提问量、按意图统计与转人工队列"
[shot-reconciliation]: docs/img/console-reconciliation.png "企业 AI 管理员的“对账”：用量缺失的请求进入对账"
[shot-audit]: docs/img/console-audit.png "企业 AI 管理员的“审计”：查看 Key、审批、撤销、停用与转人工的记录"
[shot-dev-overview]: docs/img/console-dev-overview.png "开发人员的“开发者看板”：服务器、端口与入口、并发、数据库"
[shot-requests]: docs/img/console-requests.png "开发人员的“请求追踪”：路由来源、目标与实际模型、决策与说明"
[shot-request-detail]: docs/img/console-request-detail.png "开发人员看到的请求详情：路由原因、fallback 链、Jev 分类、候选与排除原因、每次调用"
[shot-request-jev-timeout]: docs/img/console-request-jev-timeout.png "请求详情：Jev 超时后回退到静态规则"
[shot-costs]: docs/img/console-costs.png "财务的“部门成本”：已结算、临时结算、调整与合计"
[shot-byok-connections]: docs/img/byok-connections.png "v0.4 模型连接管理与 BYOK 用量汇总"
[shot-byok-playground]: docs/img/byok-playground.png "v0.4 在线 SSE 调用与未知成本展示"
[shot-byok-trace-detail]: docs/img/byok-trace-detail.png "v0.4 BYOK 请求详情与分阶段耗时"
