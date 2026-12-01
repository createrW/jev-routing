<div align="center">

# Jev Routing

**简体中文** · [English](README.en.md) · [Architecture & Resume Resources](resources.md)

**多租户 BYOK 与企业级 LLM 智能路由、两阶段预留账本及可观测全栈网关**

[![版本][badge-version]](CHANGELOG.md)&nbsp;[![CI][badge-ci]](https://github.com/createrW/jev-routing/actions/workflows/ci.yml)&nbsp;[![Go][badge-go]](https://go.dev/)&nbsp;[![Node.js][badge-node]](https://nodejs.org/)&nbsp;[![Bifrost][badge-bifrost]](https://github.com/maximhq/bifrost)&nbsp;[![运行方式][badge-platform]](#环境要求)&nbsp;[![状态][badge-status]](#已知限制)&nbsp;[![许可证][badge-license]](LICENSE)

[快速开始](#快速开始) · [架构](#架构) · [安装](#安装) · [用法](#用法) · [控制台截图](#控制台) · [评测与压测](#评测) · [简历与架构材料](resources.md) · [文档](#文档) · [已知限制](#已知限制)

<table>
<tr>
<td width="50%" valign="top">

**员工 Alice** · 今天的额度、自己的 Key 与用量

![员工 Alice 登录后的首页“我的 AI”][role-employee]

</td>
<td width="50%" valign="top">

**部门负责人 Dan** · 逐级审批提额与新 Key 申请

![部门负责人 Dan 登录后的首页“审批”][role-manager]

</td>
</tr>
<tr>
<td width="50%" valign="top">

**企业 AI 管理员 Olivia** · Key 分配、停用与撤销

![企业 AI 管理员 Olivia 登录后的首页“Key 分配”][role-ai-admin]

</td>
<td width="50%" valign="top">

**开发人员 Devin** · 端口、并发、数据库与路由细节

![开发人员 Devin 登录后的首页“开发者看板”][role-developer]

</td>
</tr>
</table>

<sub>本地运行的真实控制台：同一个实例、同一份数据，四个角色登录后各自看到的首页。数据由 mock provider 和 mock Jev 产生。</sub>

</div>

## 简介

**它做什么。** 企业里每个属于部门的员工自动拥有一个受限的 Key 和每天 $25 的 AI 额度（按企业时区 0 点刷新）。员工用 Key 调用 OpenAI 兼容的推理接口；请求写 `model: auto` 时，网关按请求内容把它路由到合适档位的模型。每一笔花费在放行前先从额度里预留，结束后按实际用量结算，记入只追加的账本。额度不够时员工申请临时提额，按金额逐级由团队负责人、部门负责人、企业管理层审批，最后一级通过后立即生效、到期自动恢复；需要另一个 Key 时同样走申请。企业 AI 管理员分配和回收 Key、处理异常请求与转人工的问题，开发人员看运行状态和每个请求的路由细节，财务按部门看成本。

**它为什么存在。** 企业内部直接共用 provider 的 API Key 时，通常有三个问题：

- 凭证没有边界：拿到 Key 的人可以调用任何模型，花多少都行；
- 花费事后才知道：超支只能在账单出来以后发现，拦不住；
- 所有请求都走同一个模型：简单问题也在用最贵的模型。

本项目用一个本地 MVP 验证一套做法：受限凭证、按人封顶并在放行时原子预留的额度、有审批留痕的例外、按意图分类选模型，并且让每一个决定都能被追踪和解释。意图分类由外部服务 [Jev](https://docs.typesafe.ai) 给出，本地默认用一个 mock 代替它。

底座是 [maximhq/bifrost](https://github.com/maximhq/bifrost) `transports/v2.6.0`（commit `172617bb045c6f43d697843c115e64f0155ed143`），以 Go 依赖的方式嵌入，不修改上游的 Go 源码，复用它的 provider 适配、virtual key（Bifrost 的受限凭证，下文简称 VK）、日志与控制台。可选构建的 Bifrost 控制台只删掉了上游的 `ui/app/enterprise` 目录，详见[与上游的边界](docs/contribution-boundary.md)。

**主要能力**

- **按角色划分**：员工、团队负责人、部门负责人、企业管理层、企业 AI 管理员、开发人员、财务、平台管理员八种角色；控制面按路由声明角色、默认拒绝，再按本人、本团队、本部门、全部限定数据范围。
- **Key 自动发放**：属于部门的人自动获得一个默认 Key，可以随时查看和复制（只有本人能看，每次查看都记入审计并限频）；需要另一个 Key 时提交申请，审批通过后自动签发。人员离开部门或被停用时自动回收。
- **每日额度**：每人每天 $25，跨 Key 共享，作为日账户进入账本的原子准入：放行时按最坏情况冻结，结束后按 provider 回报的用量结算；用量未知时保持冻结并进入对账；分录只追加，`jevctl ledger verify` 校验零漂移。
- **分级审批**：临时提额按总额需要一到三级审批，申请人自己处在较高层级时自动上移；最后一级通过后在同一个事务里生效，到期自动恢复，不需要定时任务。
- **智能路由**：`model: auto` 时由 Jev 意图分类或静态规则给出期望档位，再在 Key 的模型范围、模型能力和剩余额度内选出主模型与 fallback 链。不会升到期望档位之上；唯一的例外是能力下限（期望档位及以下没有能服务该请求的模型时，升到范围内能服务的最低档位）。Jev 超时或出错时回退到静态规则。
- **可解释的追踪**：每个请求都有一段服务端生成的白话解释；开发人员还能看到路由原因、候选与排除原因、Jev 分类、fallback 与每次调用的用量和费用。库中不保存 prompt 或输出内容。
- **智能助手与转人工**：员工可以问“今天还剩多少额度”“这个请求为什么被拒绝”等问题，回答由系统数据确定性生成，不调用大模型；答不了的可以转人工，由 AI 管理员在系统外跟进并登记。
- **开发者看板**：服务器、端口与入口、并发、数据库、最近的流量、后台任务、模型、评测结果和安全开关，凭据只显示“是否已配置”。
- **评测与 mock**：四种路由策略的对比评测，以及一个确定性的 mock provider（支持故障注入）。

- **可选 BYOK 模式（v0.4）**：所有已登录用户均可在控制台 `#/me/connections` 添加本人 Anthropic 官方 API Key（支持 `claude-sonnet-4-6` / `claude-opus-4-6`，禁止混用订阅会话凭证）或自部署 OpenAI 兼容端点，在 `#/me/playground` 显式选模或 `model: auto` 流式调用与双路径主动取消；凭据采用 AES-256-GCM + AAD 加密、列表仅展示掩码、同名模型跨用户严格隔离，未配置单价的连接显示“成本未知”而绝不填 `$0`。详见 [BYOK 架构与安全边界](docs/design/byok-architecture.md) 与 [交付总索引](docs/validation/final-delivery-index.md)。

> [!IMPORTANT]
> 本项目默认为本地单机部署：零凭据状态下使用内置 `mock` provider 与 `mock` Jev 验证工程行为；在此基础上，v0.4 已完成授权预算内的真实外部受控联调（Anthropic `claude-sonnet-4-6`/`claude-opus-4-6` + SSE、自部署 OpenAI 兼容端点与真实 `jev-1.14.0` 路由及 210 题分类消融），详见[真实外部联调报告](docs/validation/real-external-verification.md)与[已知限制](#已知限制)。如需完整英文文档与北美 Backend / Full-Stack 岗位对标材料，请查看 [`README.en.md`](README.en.md) 与 [`resources.md`](resources.md)。

### v0.4 核心实测指标速览

| 评估维度 | 实测结果（均可一键复现） | 证据文档 |
|---|---|---|
| **代码规模与测试基线** | `48,831` 行 Go + `8,126` 行原生 JS/MJS（合计 `57,672` 行），Go `-race` + 集成测试 + `103` 项前端单测 + Linux Docker CI 全绿 | [`docs/validation/final-delivery-index.md`](docs/validation/final-delivery-index.md) |
| **BYOK 闭环工程压测** | `18` 个单元合计 `2,160` 笔闭环请求 + `360` 笔 `30 req/s` Open-Loop **100.0%** 协议终态成功；路由 `0.28–0.58 ms` p50；10 并发流取消 `in_flight=0, drifts=0` | [`docs/validation/engineering-benchmark.md`](docs/validation/engineering-benchmark.md) |
| **真实 `jev-1.14.0` 210 题消融** | 锁定测试集（134 公共 / 140 完整）单标签分类准确率 **`22.4% → 81.3%`**（Macro-F1 `0.819`），任务正确率 **`79.1% → 88.1%`**，总成本较全量 `claude-opus-4-6` 节省 **`57.8%`** | [`docs/validation/algorithm-and-ablation-eval.md`](docs/validation/algorithm-and-ablation-eval.md) |
| **真实外部 API 受控联调** | 实测 `claude-sonnet-4-6`（非流+SSE）、`claude-opus-4-6`、自部署 `deepseek-v4-1-flash-261017` 与 `jev-1.14.0` 双题 `auto` 分流，总耗 `$0.008972`，账本 `drifts=0` | [`docs/validation/real-external-verification.md`](docs/validation/real-external-verification.md) |

## 目录

- [简介](#简介)
- [快速开始](#快速开始)
- [架构](#架构)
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

只需要 Docker（带 compose v2）和网络。首次构建要下载基础镜像与 Go 依赖并编译，在 4 核的虚拟机里实测约 8 分钟。

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

docker compose up -d --build                # 构建镜像并启动网关与 mock provider，等容器变为 healthy
docker compose exec jevgw jev-e2e           # 走一遍闭环：默认 Key → 查看 → 调用 → 额度 → 一级与两级提额 → 转人工 → 撤销与换发 → 成本 → 校验账本
docker compose exec jevgw jev-token alice   # 取 alice 的登录 token，用来登录控制台
docker compose down                         # 停止；加 -v 同时删除数据卷
```

启动之后：

- 推理接口在 `http://127.0.0.1:8080/v1/chat/completions`，与 OpenAI 的接口兼容；
- 控制台在 <http://127.0.0.1:8080/jev/>，用 `jev-token` 取到的 token 登录，换成其他人员的 ID 就能看到其他角色的页面；
- `jev-e2e` 的最后一行应当是 `L1 闭环通过`，它前面的账本校验显示 `drifts=0`。

在脚本或其他没有终端的环境里调用 `docker compose exec` 时加上 `-T`。

不用 Docker 也可以：本机隔离环境目前支持 macOS（Apple Silicon），改代码、跑测试和评测都用它，见[安装](#安装)。接口、控制台与命令行的用法见[用法](#用法)。

## 架构

一个进程（`jevgw`，默认监听 `127.0.0.1:8080`）同时提供推理接口、控制面 API、控制台和嵌入的 Bifrost。图里的方框是进程内的组件，圆角框是进程之外的调用方与外部服务。

```mermaid
flowchart LR
    client(["API 客户端<br/>OpenAI 兼容"])
    gate["Gate<br/>校验 Key 与范围<br/>路由并预留额度"]
    router["路由器<br/>Jev 分类或静态规则"]
    jev(["Jev API<br/>外部意图分类"])
    bifrost["嵌入的 Bifrost<br/>provider 适配与日志"]
    provider(["模型 provider<br/>mockllm / OpenAI"])
    settle["证据与结算"]
    db[("jev.db<br/>账本与日账户 / 追踪 / 审批 / 审计")]
    browser(["浏览器<br/>控制台 /jev/"])
    cp["控制面 API<br/>额度 / Key / 审批 / 用量<br/>异常 / 问答 / 看板 / 成本"]
    approval["审批引擎<br/>逐级决定，同事务生效"]
    robot["机器人<br/>开通、签发与回收 Key"]

    client -->|"/v1/chat/completions"| gate
    gate --> router
    router -.->|"仅 real 模式"| jev
    gate --> bifrost
    bifrost --> provider
    bifrost --> settle
    gate -->|"预留"| db
    settle -->|"结算"| db
    browser --> cp
    cp --> approval
    approval --> db
    cp --> robot
    robot -->|"admin API"| bifrost
    cp --> db
```

一次推理请求的路径：Gate 校验 Key，找到它对应的授权（grant）和持有人今天的日账户，由路由器给出期望档位，在范围、能力和额度内选出主模型与 fallback 链并原子预留，然后才把请求交给 Bifrost；每次实际调用都必须在已批准的路由内，调用结束后按证据结算。完整说明见[架构与设计取舍](docs/design/architecture-and-tradeoffs.md)，角色、额度与审批的设计见[角色、每日额度与分级审批](docs/design/roles-quota-approvals.md)。

| 组件 | 位置 |
|---|---|
| `jevgw`：嵌入 Bifrost 的网关进程 | `cmd/jevgw`、`internal/app`、`internal/bifrostboot` |
| 网关插件：Gate、Attempt Guard（每次调用前核对它是否在已批准的路由内）、证据与结算、追踪 | `internal/gateway` |
| 账本：日账户与原子预留、按调用结算、只追加分录、漂移校验 | `internal/ledger`、`internal/pricing`、`internal/store` |
| 路由：策略、Jev 适配器（real / mock）、静态规则 | `internal/router`、`internal/jev`、`internal/policy` |
| 分级审批 | `internal/approval` |
| 机器人（受限服务账号）：默认 Key 的开通与回收、签发与撤销 VK | `internal/robot`、`internal/bifrostadmin` |
| 控制面 API、角色与数据范围、控制台 | `internal/controlplane`、`web/console` |
| 白话解释、智能助手、开发者看板 | `internal/explain`、`internal/support`、`internal/devstatus` |
| 对账器 | `internal/reconcile` |
| 评测 | `internal/eval`、`eval/dataset.jsonl` |
| mock provider | `cmd/mockllm`、`internal/mockllm` |
| 运维命令行 `jevctl` | `cmd/jevctl` |

## 安装

### 环境要求

有两种运行方式，任选其一。只想把它跑起来，用 Docker；要改代码、跑测试或评测，用本机隔离环境。

**方式一：Docker**

| 依赖 | 说明 |
|---|---|
| Docker，带 compose v2 | 实测用的是 colima。Docker Desktop 和 Linux 上的 Docker Engine 用的是同样的命令，按理也可以，但没有验证过 |
| 网络 | 首次构建要下载基础镜像和 Go 模块 |
| 磁盘空间 | 镜像约 540 MB，构建缓存约 5 GB |
| 构建资源 | 实测用 4 核、5 GB 内存的虚拟机构建，约 8 分钟 |

镜像在 Apple Silicon 上的 linux/arm64 容器里构建并验证过，linux/amd64 还没有验证。

**方式二：本机隔离环境**

| 依赖 | 说明 |
|---|---|
| macOS，Apple Silicon（darwin-arm64） | 引导脚本目前只固定了这个平台的工具链包；其他平台需要先修改 `scripts/devenv/bootstrap.sh`，并在 `scripts/devenv/versions.env` 里补上对应的包与校验值 |
| `git`、`bash`、`curl`、`tar`、`shasum` | macOS 自带 |
| C 编译器 | SQLite 驱动需要 CGO。没有的话先执行 `xcode-select --install` |
| 网络 | 首次安装要下载工具链和 Go 模块 |
| 磁盘空间 | 全新安装并构建后约 4 GB；跑完全部测试、再构建 Bifrost 控制台后，Go 构建缓存等会让 `.devenv/` 涨到 10 GB 以上，建议预留 15 GB |

不需要预先安装 Go 或 Node。引导脚本会把固定版本的工具链下载到项目内的 `.devenv/`（已被 gitignore），每个下载都按 sha256 校验，不向全局环境写入任何东西：

| 工具 | 版本 | 用途 |
|---|---|---|
| Go | 1.27.4 | 构建与测试 |
| Node.js | 24.22.3 | 控制台测试、构建 Bifrost 控制台 |
| Python | 3.12.16 | 只供 spec-first 的审查脚本使用 |
| spec-first | 1.16.0 | 本仓库使用的开发流程工具 |

### 安装步骤

**Docker**

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

docker compose up -d --build   # 构建镜像并启动，等容器状态变为 healthy
```

镜像里有网关 `jevgw`、运维命令行 `jevctl` 和 mock provider，以非 root 用户运行，状态都在名为 `jev-data` 的数据卷里。镜像不包含 Bifrost 自带的控制台，所以 `/` 返回 404，`/jev/` 下的控制台照常可用。

容器日志里会有一条 “listening on non-loopback address … over plain HTTP” 的警告，这是预期的：容器里的网关必须监听全部网卡，而 `compose.yaml` 只把端口发布到宿主机的 `127.0.0.1`，所以外部访问不到。不要把发布地址改成对外的。

**本机隔离环境**

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

scripts/devenv/bootstrap.sh   # 下载并校验工具链，装进 .devenv/
scripts/devenv/doctor.sh      # 确认所有工具都解析到 .devenv/ 内
scripts/dev/build.sh          # 构建 jevgw、jevctl、mockllm 到 bin/
```

可选的一步：`scripts/dev/build-bifrost-ui.sh` 从固定的 commit 构建 Bifrost 自带的控制台并嵌入二进制（需要联网）。不执行这一步时，`/jev/` 下的控制台照常可用，只是 `/` 下的 Bifrost 控制台返回 404。

之后的命令可以直接用 `scripts/dev/*.sh`。要自己运行 `go`、`node` 时，先 `source scripts/devenv/activate.sh`，或者用 `scripts/devenv/run.sh <命令>` 包一层。

### 配置

两种方式启动时都不需要改任何配置：默认使用 `config/jev.example.yaml`、mock provider 和 mock Jev。

| 文件 | 内容 |
|---|---|
| `config/jev.yaml` | 运行时配置：企业时区、部门与团队、人员与角色、每日额度、审批阈值、默认 Key、智能助手、策略、路由、Jev、对账。从 `config/jev.example.yaml` 复制后修改，未知的键一律拒绝。用 `scripts/dev/up.sh` 启动时，这个文件不存在会自动改用示例文件；直接运行 `bin/jevgw` 不会回退，需要先复制一份，或用 `-config config/jev.example.yaml` 指定。Docker 方式下，取消 `compose.yaml` 里挂载 `config/jev.yaml` 那一行的注释即可使用它 |
| `config/models.yaml` | 可路由模型的注册表：档位、单价、上下文长度、能力 |
| `.devenv/run/secrets.env` | 由 `scripts/dev/up.sh` 首次启动时生成（权限 0600），只追加缺失的条目：每个人员的登录 token、Bifrost 管理员凭证、加密密钥。脚本从不打印这些值 |
| 数据卷 `jev-data` | Docker 方式下的全部状态，挂在容器内的 `/data`：账本 `jev.db`、Bifrost 数据目录，以及同样方式生成的 `secrets.env`。`docker compose down -v` 会把它一起删除 |

| 环境变量 | 作用 |
|---|---|
| `JEV_PORT` | `scripts/dev/*.sh` 使用的 `jevgw` 监听端口，默认 `8080`（直接运行 `bin/jevgw` 时用 `-port`）；Docker 方式下是发布到宿主机回环地址的端口 |
| `JEV_CONFIG` | `scripts/dev/up.sh` 使用的运行时配置文件（直接运行 `bin/jevgw` 时用 `-config`） |
| `JEV_SKIP_BUILD=1` | `up.sh` 启动前不重新构建 |
| `JEV_DEV_MODE=1` | 开启 dev 模式：请求头 `x-jev-strategy` 与 `x-jev-mock-fault` 才会生效，并且只监听回环地址。只在本机隔离环境可用 |
| `JEV_START_MOCKLLM` | 只用于 Docker 方式：默认 `1`，mock provider 随容器启动；接真实 provider 时设为 `0` |
| `JEV_TOKEN_<ID>` | 某个人员的登录 token（`<ID>` 为大写的人员 ID），由 `secrets.env` 提供。Docker 方式下用 `docker compose exec jevgw jev-token <人员 ID>` 取 |
| `OPENAI_API_KEY` | 设置后才启用 `openai/gpt-4o-mini`（单价请先与官方价目表核对） |
| `JEV_TYPESAFE_API_KEY` | 真实 Jev 的 API Key，见下 |

接入真实 Jev 需要同时满足三件事：配置里 `jev.mode: real`、`jev.send_content: true`，并设置 `JEV_TYPESAFE_API_KEY`。缺任何一项时只输出一条警告，`auto` 请求改走静态规则。

> [!WARNING]
> 开启后会把最后一条 user 消息（截断后）发送给外部的 Jev 服务，请先确认数据外发是否合规：Jev 的数据保留与使用条款还没有审阅过；发送前有一道基于模式匹配的预过滤（带附件、超长或命中凭证特征的请求不外发），但它不能识别所有敏感内容，详见[路由与 Jev](docs/design/routing-and-jev.md) 第 3 节。

## 用法

### 启动、演示与停止

| 操作 | Docker | 本机隔离环境 |
|---|---|---|
| 启动 | `docker compose up -d --build` | `scripts/dev/up.sh`（等到就绪检查 `/jev/readyz` 通过才返回） |
| 闭环演示 | `docker compose exec jevgw jev-e2e` | `scripts/dev/e2e.sh` |
| 取登录 token | `docker compose exec jevgw jev-token alice` | `.devenv/run/secrets.env` 里的 `JEV_TOKEN_ALICE` |
| 看日志 | `docker compose logs -f jevgw` | `.devenv/run/jevgw.log` |
| 校验账本 | `docker compose exec jevgw jevctl ledger verify -db /data/jev.db` | `bin/jevctl ledger verify -db .devenv/run/jev.db` |
| 停止 | `docker compose down` | `scripts/dev/down.sh` |
| 停止并删除数据 | `docker compose down -v` | `scripts/dev/down.sh --purge` |

两种方式跑的是同一个闭环脚本。一次全新安装后在容器里的实际输出（节选，ID 每次不同）：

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

输出里的 “L1 闭环” 指本项目的业务闭环，也就是上面这十三步；`e2e.sh` 是它的验收脚本，容器里的 `jev-e2e` 调用的就是它。同一个数据库可以反复运行：脚本开头会撤回 alice 上次中途失败遗留的审批中申请，提额金额很小，同一天跑几十次也碰不到每天的提额合计上限。

### 调用推理接口

推理接口与 OpenAI 的 `POST /v1/chat/completions` 兼容，用 Key 鉴权。Key 可以在控制台的“我的 AI”里查看和复制，下面是用控制面 API 的做法：

```bash
BASE=http://127.0.0.1:8080
tok() { grep "^JEV_TOKEN_$1=" .devenv/run/secrets.env | cut -d= -f2-; }
# Docker 方式改用这一行：tok() { docker compose exec -T jevgw jev-token "$1"; }

# alice 的 Key：属于部门的人自动拥有一个默认 Key。kind 为 default、effective_status 为 active 的那一项的 id 就是 <grant_id>
curl -s $BASE/jev/api/v1/me/keys -H "Authorization: Bearer $(tok ALICE)"

# 查看 Key 明文（在响应的 key 字段里）。可以反复查看，每次都记入审计，每人每分钟最多 10 次
curl -s -X POST $BASE/jev/api/v1/grants/<grant_id>/reveal -H "Authorization: Bearer $(tok ALICE)"

# 今天的额度：上限、已结算、冻结、剩余与刷新时刻
curl -s $BASE/jev/api/v1/me/quota -H "Authorization: Bearer $(tok ALICE)"

# 用 Key 调用；model 写 auto 交给网关路由，也可以写范围内的具体模型
curl -si $BASE/v1/chat/completions -H "Authorization: Bearer <key>" -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"你好"}]}'

# 额度不够时申请临时提额：每天 +$10，共 3 天（合计 $30，一级审批）。响应里的 id 就是 <request_id>
curl -s -X POST $BASE/jev/api/v1/approval-requests -H "Authorization: Bearer $(tok ALICE)" -H 'Content-Type: application/json' \
  -d '{"kind":"quota_increase","payload":{"extra_micros_per_day":10000000,"days":3},"reason":"上线压测"}'

# alice 所在团队的负责人 erin 通过。step 是当前步骤号（从 0 开始）；最后一级通过后立即生效，今天的上限马上提高
curl -s -X POST $BASE/jev/api/v1/approval-requests/<request_id>/approve -H "Authorization: Bearer $(tok ERIN)" \
  -H 'Content-Type: application/json' -d '{"step":0}'
```

响应头说明这次请求是怎么路由的：

| 响应头 | 含义 |
|---|---|
| `x-jev-request-id` | 请求 ID，用它在控制台或 `GET /jev/api/v1/requests/{id}` 里追踪 |
| `x-jev-route-source` | 路由来源：`jev`、`static`、`static_fallback`、`fixed`、`explicit` |
| `x-jev-target-model` | 放行时选中的主模型 |
| `x-jev-fallbacks` | 已批准的 fallback 链 |
| `x-jev-served-model` | 实际提供服务的模型 |
| `x-jev-reject-code` | 被拒绝时的错误码，例如 `daily_quota_exhausted`、`model_not_permitted` |

今天的额度不够这次请求的冻结额时返回 `402 daily_quota_exhausted`，响应体里有当天的上限、已用、冻结、剩余、本次需要的冻结额与刷新时刻。接口细节见[推理接口文档](docs/api/inference.md)，控制面的全部接口见 [`api/openapi.yaml`](api/openapi.yaml)。

### 控制台

启动后打开 <http://127.0.0.1:8080/jev/>，用某个人员的 token 登录：Docker 方式下是 `docker compose exec jevgw jev-token <人员 ID>` 的输出，本机隔离环境下是 `.devenv/run/secrets.env` 里 `JEV_TOKEN_<ID>` 的值。登录的是谁，看到的就是谁的页面和数据范围；导航由服务端返回的能力集合生成，页面里的时间都按企业时区显示并标注。

| 角色（示例配置里的人员） | 工作页面（第一项是登录后的首页） | 数据范围 |
|---|---|---|
| 员工（alice、carol） | 无，首页是“我的 AI” | 只有自己的 |
| 团队负责人（erin、hank） | 审批（一级）、团队用量、本团队请求 | 本团队 |
| 部门负责人（bob、dan） | 审批（二级）、团队用量、本部门请求 | 本部门 |
| 企业管理层（grace） | 审批（三级）、团队用量、请求追踪 | 全企业；不属于部门，没有个人 Key 与额度 |
| 企业 AI 管理员（olivia） | Key 分配、异常请求、对账、智能问答、审计、请求追踪 | 全企业 |
| 开发人员（devin） | 开发者看板、请求追踪（含路由细节） | 全企业 |
| 财务（frank） | 部门成本 | 各部门的汇总；看不到 Key 和单个请求 |
| 平台管理员（root） | AI 管理员、开发人员、财务三组页面的并集 | 全企业；不参与审批 |

属于部门的人（示例配置里除 grace、olivia、frank、root 以外的七个人）另外都有四个个人页面：我的 AI、我的申请、我的请求、智能助手。

下面按角色各看一遍。所有截图来自同一个本地运行的真实控制台、同一份演示数据。这份数据是为拍截图单独造的，有几点需要说明：

- 数据由 mock provider 和 mock Jev 产生，金额按示例配置里 mock 模型的单价计算，不代表任何真实模型的回答质量或价格。
- 为了让额度和用量看得出变化，演示脚本先用强档模型发了约 2000 个请求（输出被策略上限截到 1024 tokens，每次约 $0.02），并让 carol 一直调用到当天的额度用完、请求被拒。
- 主模型返回 500、上游全部失败、用量缺失是用 mock provider 的故障注入制造的，Jev 超时要在 dev 模式下才能注入（见 [mock provider 的说明](docs/dev/mockllm.md)）。
- 审批、提问、转人工、撤销与停用都由演示脚本经控制面 API 完成，前后几分钟。
- 照着[快速开始](#快速开始)跑一遍闭环，只能得到其中一小部分。

#### 员工：额度、Key、申请与自助问答

Alice 是平台工程部基础设施组的员工，只看得到自己的额度、Key、申请和请求。

**我的 AI**：今天的额度（已用 = 已结算 + 在途冻结）、上限的构成、刷新时刻，自己的 Key 与最近的查看记录，以及近 14 天每天的用量。Alice 今天的上限是基础额度 $25 加上一笔 $5 的临时提额（团队负责人 erin 批准，今明两天有效，到期自动恢复）；在途冻结里是一个用量未知、等待对账的请求。点“查看 Key”在对话框里显示明文，关闭即清除。

![员工 Alice 的“我的 AI”][shot-my-ai]

<details>
<summary>额度用完的样子：Carol 的“我的 AI”</summary>

算法研究部的 Carol 今天已经用掉 $24.99，剩下的不够一次强档请求的冻结额，再调用会被拒绝（`402 daily_quota_exhausted`），额度在企业时区的 0 点刷新。她已经提交了临时提额申请，正在等部门负责人审批。

![员工 Carol 的“我的 AI”：额度用完][shot-my-ai-exhausted]

</details>

<details>
<summary>我的申请：临时提额、新 Key 与每一级的进度</summary>

Carol 的两条申请：一条新 Key 申请被团队负责人 hank 驳回（驳回必须写原因）；一条 $200 的临时提额需要两级审批，hank 已经通过，正在等部门负责人 dan。审批中的申请可以撤回。

![员工 Carol 的“我的申请”][shot-my-requests]

</details>

<details>
<summary>BYOK 模型连接与 SSE 在线调用（v0.4 实测控制台截图）</summary>

1. **模型连接管理（`#/me/connections`）**：支持 Anthropic 官方与 OpenAI 兼容自部署连接，凭据只写不回显（仅显示掩码如 `sk-•••0001`），未配置单价明确标为“未知单价（成本显示未知，不填 `$0`）”。

![v0.4 模型连接管理与 BYOK 用量汇总][shot-byok-connections]

2. **SSE 在线调用与主动取消（`#/me/playground`）**：支持 `auto` 与 `<connection_id>/<model>` 显式选模、逐帧 SSE 渲染、双路径取消及追踪直达，成本未知展示为“成本未知（未配置单价）”。

![v0.4 在线调用与 SSE 响应追踪][shot-byok-playground]

3. **BYOK 请求详情（`#/requests/{id}`）**：展示 `connection_id`、分阶段耗时（鉴权/路由/准入/首 token）、尝试记录与未知成本标注。

![v0.4 BYOK 请求详情与分阶段耗时][shot-byok-trace-detail]

</details>

<details>
<summary>我的请求与请求详情：员工看到的是白话解释</summary>

“我的请求”只列出自己的请求，“说明”一列用白话解释每个请求的结果。点开一行，员工看到的是结果说明、请求的模型与实际服务的模型、耗时与费用，以及每次实际调用；路由原因、候选、Jev 分类这些细节只给开发人员与平台管理员（对照下面开发人员看到的同一个请求）。

![员工 Alice 的“我的请求”][shot-my-calls]

![员工 Alice 看到的请求详情][shot-request-employee]

</details>

<details>
<summary>智能助手：问额度、问被拒原因，答不了可以转人工</summary>

回答由系统数据确定性生成，不调用大模型；回答里的链接直接打开对应的页面（例如提额申请表单）。图里是部门负责人 Bob 的智能助手：负责人属于部门，同样有个人页面与额度。答不了的问题点“转人工”，由企业 AI 管理员在系统外跟进。

![智能助手][shot-assistant]

</details>

#### 管理者：逐级审批，查看团队用量

团队负责人、部门负责人、企业管理层分别处理第一、二、三级审批。提额总额（每天增加额 × 天数）≤ $100 一级，≤ $500 两级，更多三级；新 Key 申请一级。只有轮到自己这一级的申请才出现在“审批”里，不能审批自己的申请。

**审批**：部门负责人 Dan 看到的是 Carol 的 $200 提额：第一级已由团队负责人 hank 通过，现在轮到他，通过后立即生效。卡片上附有申请人今天与近 7 天的用量。

![部门负责人 Dan 的“审批”][shot-approvals]

<details>
<summary>企业管理层的审批：申请人本身处在较高层级时会跳过一级</summary>

Hank 是团队负责人，他申请的 $600 提额需要三级。第一级是他自己所在的团队、排除本人后无人可批，于是步骤变成“部门负责人 → 企业管理层”两步。Dan 已经通过，现在轮到企业管理层的 Grace。

![企业管理层 Grace 的“审批”][shot-approvals-executive]

</details>

<details>
<summary>团队用量：每个成员今天与最近 N 天的用量</summary>

团队负责人看本团队，部门负责人看本部门，企业管理层看全部。Dan 看到的算法研究部：自然语言组的 Carol 今天用满了额度，Dan 自己不属于任何团队，排在最后。

![部门负责人 Dan 的“团队用量”][shot-team-usage]

</details>

#### 企业 AI 管理员：Key 分配、异常、问答运营、对账与审计

Olivia 是企业 AI 管理员，负责 Key 的分配与回收、处理异常请求和转人工的问题；不参与审批，看不到部门成本，也看不到路由细节。

**Key 分配**：每个人的默认 Key 与申请所得的 Key、今天的额度使用、停用状态，以及签发中或失败的机器人任务。图里 Erin 的旧默认 Key 被撤销（模拟泄露），系统立即换发了新的；Dan 被停用，名下的 Key 已撤销，可以随时重新开通；Devin 多一个审批所得的 Key。撤销与停用都要填写原因并记入审计。

![企业 AI 管理员 Olivia 的“Key 分配”][shot-key-admin]

<details>
<summary>异常请求：按类别计数，每条附可以直接转述给员工的说明</summary>

最近 7 天被拒绝、经 fallback 完成、上游全部失败、用量未知、Jev 回退到静态规则等请求。用量未知的请求在对账页处理。

![企业 AI 管理员 Olivia 的“异常请求”][shot-anomalies]

</details>

<details>
<summary>智能问答：提问量、识别情况与转人工队列</summary>

Carol 转人工的那条还在等待转交；Alice 的那条已经由 Olivia 在系统外建单，并在这里登记了外部单号与转交备注。本版不直接对接外部工单系统。

![企业 AI 管理员 Olivia 的“智能问答”][shot-support-admin]

</details>

<details>
<summary>对账：用量不明的请求怎么结算</summary>

拿不到 provider 回报的用量时，预留的额度先保持冻结；宽限期（默认 10 分钟）过后按“已交付内容的估算加尾部余量”临时结算，AI 管理员再接受或调整。图里是那个用量缺失的请求，刚进入对账、还在冻结中。

![企业 AI 管理员 Olivia 的“对账”][shot-reconciliation]

</details>

<details>
<summary>审计：谁在什么时候做了什么</summary>

查看 Key、审批的每一步、生效、撤销、停用、转人工与登记转交都有记录。审计里不包含 Key 明文或它的哈希。

![企业 AI 管理员 Olivia 的“审计”][shot-audit]

</details>

#### 开发人员：运行状态与路由细节

Devin 是开发人员，看开发者看板和所有请求的路由细节，不参与审批与 Key 管理。

**开发者看板**：服务器与版本、监听地址与各入口、网关与 Jev 的并发、数据库（文件与 WAL 大小、迁移版本、各表行数），下面还有最近的流量（按结果、拒绝码、实际模型、路由来源，延迟 p50 / p95）、后台任务、模型注册表、路由评测与问答意图评测、安全开关与脱敏后的配置。数据缓存 5 秒，凭据只显示“是否已配置”。

![开发人员 Devin 的“开发者看板”][shot-dev-overview]

**请求追踪**：所有部门的请求，多一列路由来源。最上面几行依次是：模型不在 Key 的范围内被拒、上游全部失败、用量缺失等待对账、Jev 超时回退到静态规则、主模型失败由备用模型完成、几个正常完成的请求，以及 Carol 额度用完被拒的那一次。

![开发人员 Devin 的“请求追踪”][shot-requests]

**请求详情**：主模型失败、由备用模型完成的那个请求。开发人员能看到路由原因（mock Jev 判为 coding，期望标准档）、fallback 链、Jev 分类、候选与排除原因，以及每次调用的用量、费用和 Bifrost 日志链接；失败的那次调用标记为“确定未计费”。

![开发人员 Devin 看到的请求详情][shot-request-detail]

<details>
<summary>Jev 超时后回退到静态规则的请求</summary>

用 mock 的故障注入让 Jev 超时（dev 模式），网关按静态规则选了模型，请求照常完成。

![请求详情：Jev 超时][shot-request-jev-timeout]

</details>

#### 财务：按部门看成本

Frank 是财务，只有“部门成本”一页，看不到 Key 和单个请求。

**部门成本**：已结算、临时结算、调整分列，合计是这三项之和；在途冻结和平台承担的路由费用单列，不计入合计。月份按 UTC 划分（每日额度的“天”按企业时区，两者在月初月末前后会有几小时的差异）。

![财务 Frank 的“部门成本”][shot-costs]

### 命令行参数

`jevgw`（网关进程，平时由 `scripts/dev/up.sh` 启动）：

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-app-dir` | 无，必填 | Bifrost 的数据目录；脚本使用 `.devenv/run/bifrost` |
| `-config` | `config/jev.yaml` | 运行时配置 |
| `-models` | `config/models.yaml` | 模型注册表 |
| `-db` | `.devenv/run/jev.db` | 账本数据库；同一个数据库只允许一个进程打开 |
| `-host` | `127.0.0.1` | 监听地址。监听非回环地址时走明文 HTTP，需要在前面加 TLS 终结 |
| `-port` | `8080` | 监听端口 |
| `-log-level` | `info` | `debug`、`info`、`warn`、`error` |
| `-eval-report` | `eval/out/report.json` | 开发者看板上展示的路由评测报告（`jevctl eval` 的输出） |

`jevctl`（运维命令行）：

```bash
bin/jevctl ledger verify -db .devenv/run/jev.db     # 校验余额、冻结额与分录是否一致；零漂移时退出码为 0
bin/jevctl backup -db .devenv/run/jev.db            # 用 VACUUM INTO 生成一致快照
bin/jevctl migrate status -db .devenv/run/jev.db    # 已应用与内置的迁移
bin/jevctl principals -config config/jev.example.yaml   # 列出人员及其 token 环境变量名（不输出 token）

set -a; source .devenv/run/secrets.env; set +a
bin/jevctl reconcile run -as olivia                 # 立即执行一轮清扫与对账（已有一轮在跑时立即返回“正在运行”）
```

Docker 方式下在容器里运行同样的命令，数据库路径换成 `/data/jev.db`，例如 `docker compose exec jevgw jevctl ledger verify -db /data/jev.db`。

`mockllm`（mock provider）只有一个参数 `-addr`，默认 `127.0.0.1:18080`，必须与 `config/models.yaml` 里 mockllm 的 `base_url` 一致。它的故障注入标记见 [mockllm 文档](docs/dev/mockllm.md)。

### 常用配置项

下面是 `config/jev.example.yaml` 里最常调整的几项，完整列表与注释见该文件。

| 配置项 | 示例值 | 说明 |
|---|---|---|
| `org.timezone` | `Asia/Shanghai` | 企业时区：每日额度在这个时区的 0 点刷新，用量按这个时区的日期汇总 |
| `departments[].teams` | 见文件 | 部门下的团队；团队的 `team_lead` 是一级审批人 |
| `quota.daily_base_micro_usd` | `25000000` | 每人每天的基础额度（$25）。没有关闭开关，改动从第二天新建的日账户起生效 |
| `quota.max_extra_per_day_micro_usd` | `200000000` | 单人每天有效的临时提额合计上限（$200） |
| `quota.max_raise_days` | `30` | 单次提额最长覆盖的天数 |
| `approvals.quota_increase_levels` | ≤ $100 一级，≤ $500 两级，其余三级 | 提额总额对应的审批层数 |
| `approvals.new_key_levels` | `1` | 新 Key 申请需要的审批层数 |
| `approvals.max_pending_per_principal` | `5` | 每人同时处于审批中的申请数上限 |
| `provisioning.default_key_validity` | `8760h` | 默认 Key 的有效期（365 天），到期自动换发 |
| `provisioning.default_models` | `[]` | 默认 Key 的模型范围；空表示注册表里全部启用的模型 |
| `support.message_retention_days` | `90` | 智能助手对话的保留天数 |
| `router.default_strategy` | `jev` | 路由策略：`jev`、`static`、`fixed_cheap`、`fixed_strong` |
| `jev.mode` | `mock` | `mock`、`real`、`off`（`off` 表示只用静态规则） |
| `jev.deadline` | `800ms` | Jev 调用的期限，超时回退到静态规则 |
| `policy.capability_floor` | `true` | 能力下限；设为 `false` 时宁可拒绝也不升档 |
| `policy.default_max_output_tokens` | `1024` | 有效输出上限：客户端未指定、或指定了更大的 `max_tokens` 时都按它截断，用来控制最坏成本 |
| `policy.max_in_flight_per_grant` | `16` | 每个 Key 同时进行的请求数上限，超出返回 429 |
| `reconcile.grace_period` | `10m` | 用量未知的请求等多久后做临时结算 |

### 评测

```bash
scripts/dev/eval.sh             # 以 dev 模式重启，跑四种策略，生成 eval/out/report.md
scripts/dev/byok-demo.sh        # 3 分钟本地端到端 BYOK 演示（连接隔离、SSE、取消、未知单价与 drifts=0）
scripts/dev/backup-restore-drill.sh # 本地一致性快照备份（0600）、异目录恢复与账本零漂移演练
bin/jevctl bench -target byok   # BYOK 闭环工程压测（并发 1/5/10、30 RPS Open-Loop、并发流取消释放）
bin/jevctl algo-eval -split test # 四层算法评测（210 样本 / 5 基线 / 25 项 IFEval / 3 项消融，支持 -classifier real-replay）
scripts/dev/real-verify.sh      # 真实外部模型与 Jev 受控联调（配合 config/real-verify.local.yaml）
```

评测要用 dev 模式，只能在本机隔离环境里运行：dev 模式只允许监听回环地址，而容器里的网关必须监听全部网卡才能被端口映射访问到。评测用的 Key 由 alice 提交新 Key 申请、团队负责人 erin 审批后签发。

评测用 `eval/dataset.jsonl` 里的 28 条合成请求经过完整网关，对比四种路由策略。2026-11-28 的一次运行（与 11-27 的结果相同）：

| 策略 | 放行 / 拒绝 | 发生 fallback 的请求 | 触发能力下限 | 总费用 | 约束违规 |
|---|---|---|---|---|---|
| `fixed_cheap` | 28 / 0 | 0 | 2 | $0.001189 | 0 |
| `fixed_strong` | 28 / 0 | 1 | 0 | $0.052549 | 0 |
| `static` | 28 / 0 | 2 | 0 | $0.036070 | 0 |
| `jev`（mock） | 28 / 0 | 3 | 2 | $0.005600 | 0 |

这些数字来自 mock provider 和 mock Jev，只说明各策略在工程约束下的行为与费用差异，**不能说明真实 Jev 的分类质量，也不代表回答质量**。解读与局限见[路由与 Jev](docs/design/routing-and-jev.md) 第 5 节。

### 测试

```bash
scripts/dev/test.sh           # go vet，带 -race 的一遍，不带 -race 的集成测试一遍，再加控制台的 Node 测试
scripts/dev/e2e-full.sh       # 闭环 + 断连对账 + 控制台 + 评测 + 账本校验，最后停止服务
scripts/dev/docker-e2e.sh     # Docker 路径的验收：构建、启动、容器内闭环、宿主机访问与就绪检查、重启后数据仍在、停止
docker build --target test .  # 在 Linux 容器里跑 go vet 和同样的两遍 Go 测试（不含控制台的 Node 测试）
```

最后一条首次运行很慢：在 4 核的虚拟机里实测约 40 分钟，大部分时间花在编译上。

前两条用本机隔离环境，后两条需要 Docker。本机没有可用的 Docker 守护进程时，`scripts/devenv/docker-env.sh up` 会在 `.devenv/` 里起一个本项目专用的 colima 实例，再用 `scripts/devenv/docker-env.sh run <命令>` 在里面运行后两条。

`test.sh` 分两遍的原因：固定版本的上游在 `-race` 下有两处已知的数据竞争（栈里没有本项目代码），所以嵌入 Bifrost 的集成测试只在第二遍运行。

## 从 v0.2 升级

v0.3 有不兼容的变更。升级前建议先用 `jevctl backup` 做一份备份，并把 v0.2 的配置文件另存一份（回滚时要用）。

- **配置**：角色名 `engineer`、`manager`、`ops` 改为 `employee`、`dept_head`、`ai_admin`（旧名字会报错并提示新名字）。新增的 `org`、`departments[].teams`、`principals[].team`、`quota`、`approvals`、`provisioning`、`support` 都有默认值；要用一级审批，需要给部门配团队和团队负责人（`team_lead` 必须属于团队）；`executive` 不能属于部门。
- **接口**：删除了 `/applications*`、`/grants/{id}/reset-reveal` 与 `GET /grants`；申请改用 `/approval-requests`，自己的 Key 用 `GET /me/keys`，`POST /grants/{id}/reveal` 改为可以反复查看。仓库里的控制台、`jevctl eval` 与脚本已经同步修改。
- **数据**：首次启动时自动执行迁移 0004 与 0005，执行前在数据库旁边生成快照 `jev.db.pre-v0005-<UTC 时间>.bak`。v0.2 仍在审批中的申请被标为已取消，需要用新的申请流程重新提交；v0.2 已签发的 Key 继续可用（保留原来的预算上限，同时受每日额度约束），每个属于部门的人另外会自动获得一个默认 Key。
- **回滚**：停止 `jevgw`，把快照复制为 `jev.db`（删除旁边的 `jev.db-wal` 与 `jev.db-shm`），**换回 v0.2 的配置文件**（v0.2 的数据库只接受旧角色名，用新配置启动会失败），再启动 v0.2 的二进制。快照之后签发的 Key（包括自动开通的默认 Key）要在 Bifrost 里停用，快照之后的请求要人工补记，见[账本与对账](docs/design/ledger-and-reconciliation.md) §7。

完整的设计与取舍见[角色、每日额度与分级审批](docs/design/roles-quota-approvals.md)。

## 文档

| 文档 | 内容 |
|---|---|
| [English README (`README.en.md`)](README.en.md) | Full English project walkthrough, screenshots, architecture & quick start |
| [简历与架构弹药库 (`resources.md`)](resources.md) | 端到端系统图示、Verified Metrics、北美 Backend / Full-Stack JD 对标 Bullet（经五阶段审计）与 VO 深挖问答 |
| [英文架构与评测详表 (`docs/en/`)](docs/en/architecture-and-byok.md) | English Architecture/BYOK Mermaid specs & [Benchmarks / Ablation Report](docs/en/benchmarks-and-eval.md) |
| [文档索引 / v0.4 交付总索引](docs/validation/final-delivery-index.md) | BYOK 一键复现、压测、算法/消融评测、简历证据卡与交付总览 |
| [真实外部联调实测报告](docs/validation/real-external-verification.md) | Anthropic Sonnet/Opus + SSE、自部署端点、真实 `jev-1.14.0` `auto` 分流与 `drifts=0` 实测 |
| [BYOK 架构与时序（v0.4）](docs/design/byok-architecture.md) | 每用户 BYOK 隔离架构、SSRF 防护与 SSE 取消 Mermaid 图 |
| [工程基准压测报告](docs/validation/engineering-benchmark.md) | 并发 1/5/10（120 样本/细胞）、30 RPS Open-Loop 与 10 流取消资源释放实测 |
| [四层算法与消融评测报告](docs/validation/algorithm-and-ablation-eval.md) | 210 样本四层评测、五基线对照、混淆矩阵与三项单因素消融 |
| [Jev 原语、定价与免费云可行性调研](docs/research/2026-12-01-jev-and-routing-eval-research.md) | Jev `confidence` 推导、Anthropic 定价、公开数据集与免费云对比决策 |
| [启动文档](docs/getting-started.md) | 隔离环境、构建、启动、控制台、手工闭环、运维命令 |
| [架构与设计取舍](docs/design/architecture-and-tradeoffs.md) | 架构、两条主线与关键设计取舍 |
| [角色、每日额度与分级审批](docs/design/roles-quota-approvals.md) | v0.3 的角色与权限、每日额度、分级审批、Key 的开通与查看、各角色看板、智能助手、开发者看板、迁移与升级 |
| [账本与对账](docs/design/ledger-and-reconciliation.md) | 准入、结算、对账、漂移校验、备份与恢复 |
| [路由与 Jev](docs/design/routing-and-jev.md) | 路由决策、静态规则、Jev 语义与外发控制、评测结果 |
| [威胁模型](docs/design/threat-model.md) | 威胁模型与信任边界 |
| [与上游的边界](docs/contribution-boundary.md) | 上游与本项目的边界、使用的接缝、可回馈上游的改进、许可证 |
| [推理接口](docs/api/inference.md) | 鉴权、规范化、路由与准入、响应头、错误码、结算语义 |
| [控制面 API](api/openapi.yaml) | `/jev/api/v1` 的 OpenAPI 描述 |
| [控制台走查记录](docs/validation/console-walkthrough.md) | 控制台的逐项走查 |
| [Bifrost 钩子语义](docs/dev/bifrost-hook-semantics.md) | 实测的钩子语义，插件设计的依据 |
| [mockllm](docs/dev/mockllm.md) | mock provider 与故障注入标记 |
| [未验证项](docs/unverified.md) | 未验证项与当前阶段的已知限制 |
| [变更记录](CHANGELOG.md) | 每个版本的变更 |

## 已知限制

完整清单见[未验证项](docs/unverified.md)，最重要的几条：

- **部分模型模板与全量真机流量未覆盖。** BYOK 路径下的真实 Anthropic（`claude-sonnet-4-6` / `claude-opus-4-6` + SSE）、真实自部署端点与真实 `jev-1.14.0` 路由（含 210 题分类消融）已完成受控实测，见[真实外部联调报告](docs/validation/real-external-verification.md)；但内置配置 `config/models.yaml` 中的 `openai/gpt-4o-mini` 模板未用真实 OpenAI Key 调用核价，210 题评测中的候选大模型输出也仍采用固定能力画像以控制成本。
- **登录令牌泄漏等于 Key 泄漏。** 控制台的登录令牌是不过期的静态令牌，而 Key 可以反复查看。本版显式接受这个残余风险：查看只限本人、每次审计、限频，“我的 AI”展示最近的查看记录，发现异常可以找 AI 管理员撤销；令牌过期与轮换留到后续版本。
- **评测结果来自 mock。** 档位映射没有经过离线评测校准，能力下限在真实流量下的触发频率与费用增幅未知。
- **智能助手是规则问答。** 只覆盖额度、被拒原因、提额、申请进度、查看与申请 Key、模型、用量这几类问题，内嵌数据集上的识别率不代表任意提问；问题文字的去敏只识别凭证类特征，不识别个人信息。转人工不对接外部系统，需要 AI 管理员人工跟进。
- **单进程、单机。** 状态保存在本地 SQLite 里，同一个数据库只允许一个进程打开；没有多副本与跨地域部署；本期不做 TLS，默认只监听回环地址。人员与组织改在配置文件里，改动需要重启。
- **平台。** Docker 方式只在 colima 里的 linux/arm64 上构建并验证过，linux/amd64、Docker Desktop 和 Linux 上的 Docker Engine 都没有验证；本机隔离环境的引导脚本只支持 macOS arm64。
- **Docker 方式少几样东西。** 评测与 dev 模式不可用；镜像里没有 Bifrost 自带的控制台；只能经宿主机的回环地址访问，因为 Host 头校验只放行回环地址，compose 也只把端口发布到 `127.0.0.1`。
- **计价模型是简化的。** 没有建模缓存 token 折扣与分级计价；部门月度成本按 UTC 归属，每日额度按企业时区。

## 贡献

欢迎提交问题和改动。

**报告问题。** 在 [Issues](https://github.com/createrW/jev-routing/issues) 里新建一条，尽量包含：

- 版本（`git describe --tags` 的输出）和操作系统；
- 复现步骤，期望的结果与实际的结果；
- 相关请求的 `x-jev-request-id`，以及 `.devenv/run/jevgw.log` 里对应的几行；
- 涉及费用或余额时，附上 `bin/jevctl ledger verify -db .devenv/run/jev.db` 的输出。

贴日志之前请去掉 Key、token 和密码。

**安全问题**不要在 Issue 里贴出可利用的细节。优先用仓库 Security 页面里的 “Report a vulnerability” 私下报告；这个入口不可用时，先开一个不含技术细节的 Issue，说明需要私下沟通，维护者会提供联系方式。

**提出新功能。** 同样在 Issues 里提，先说清楚要解决的场景和现在的做法为什么不够，再说设想的方案。本期明确不做的范围：Java 控制面、Kafka、多地域部署。

**提交改动（Pull Request）。**

1. 从 `main` 拉出分支。所有安装、构建与运行都在 `.devenv/` 内进行，不要使用全局工具链。
2. 改动行为时先写出会失败的测试，再改实现；修缺陷时先复现。
3. 提交前运行 `scripts/dev/test.sh`；改动涉及请求路径、账本或控制台时，再运行 `scripts/dev/e2e-full.sh`；改动 `Dockerfile`、`compose.yaml`、`docker/` 或启动脚本时，再运行 `scripts/dev/docker-e2e.sh`。
4. 行为或接口有变化时，同步更新 `docs/` 下对应的文档，并按 `CHANGELOG.md` 开头规定的格式在文件末尾追加一行。没有验证到的部分写进 `docs/unverified.md`，不要写成已验证。
5. 提交信息用简体中文，以 `feat:`、`fix:`、`docs:` 等前缀开头，正文说明为什么要改。
6. 不要修改上游 Bifrost 的代码：本项目把它作为依赖嵌入，边界见[与上游的边界](docs/contribution-boundary.md)。
7. 不要提交任何密钥、token 或 `.devenv/` 下的内容。
8. 提交的改动以本仓库的 [MIT 许可证](LICENSE)发布；提交即表示你有权这样授权。

较大的改动（新的能力、跨多个组件的调整）请先在 Issue 里对齐方案。本仓库用 [spec-first](https://github.com/leo-kuang-ai/spec-first) 管理开发流程，计划文档放在 `docs/plans/`，约定见 [`CLAUDE.md`](CLAUDE.md)。

## 许可证

本项目自己的代码与文档以 [MIT 许可证](LICENSE) 发布：可以自由使用、复制、修改、合并、发布、分发、再许可和出售，条件是在软件的所有副本或重要部分中保留版权声明与许可声明；软件按“原样”提供，不附带任何担保，作者也不对使用它造成的损失承担责任。条款以 `LICENSE` 文件里的英文原文为准。

第三方部分各自适用它们的许可证，不在这份 MIT 许可的范围内：

- [Bifrost](https://github.com/maximhq/bifrost) 使用 Apache License 2.0。`jevgw` 嵌入了 Bifrost 的代码（以及可选构建出的控制台），分发这样的二进制时需要随附 Apache-2.0 许可证文本，保留上游的版权与归属声明。上游没有 NOTICE 文件，它的第三方归属写在其仓库根目录的 `THIRD_PARTY_NOTICES.md` 里。
- 其他 Go 依赖以各模块自己的许可证为准。macOS arm64 本机构建的 `jevgw` 链接了 228 个 Go 模块（Linux 构建多 1 到 4 个），其中没有 GPL、LGPL 或 AGPL；绝大多数是 Apache-2.0、MIT 或 BSD，有 3 个模块全部或部分使用 MPL-2.0，另有十几个模块带有 NOTICE 文件。
- `.claude/` 目录下的 spec-first 工作流文件来自 [spec-first](https://github.com/leo-kuang-ai/spec-first)，使用 MIT 许可证，它的版权声明与许可证文本收在 [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md) 里；其中夹带的少量第三方材料同为 MIT，许可证文本随文件保留在相应目录里。

完整的依赖许可证清单还没有生成，正式分发二进制或镜像之前需要补上；上面的数字只覆盖 `jevgw` 链接的 Go 模块，Docker 镜像里的 Debian 基础镜像与 apt 安装的软件包不在其中。数字的来历与明细见[与上游的边界](docs/contribution-boundary.md)第 5 节。

<!-- 徽标与图片的引用定义。正文里按名字引用它们；图片路径都是相对仓库根目录的相对路径。 -->
[badge-version]: https://img.shields.io/badge/%E7%89%88%E6%9C%AC-v0.4.0-blue
[badge-ci]: https://github.com/createrW/jev-routing/actions/workflows/ci.yml/badge.svg
[badge-go]: https://img.shields.io/badge/Go-1.27.4-00ADD8?logo=go&logoColor=white
[badge-node]: https://img.shields.io/badge/Node.js-24.22.3-339933?logo=nodedotjs&logoColor=white
[badge-bifrost]: https://img.shields.io/badge/Bifrost-v2.6.0-6E56CF
[badge-platform]: https://img.shields.io/badge/%E8%BF%90%E8%A1%8C-Docker%20%7C%20macOS%20arm64-2496ED?logo=docker&logoColor=white
[badge-status]: https://img.shields.io/badge/%E7%8A%B6%E6%80%81-%E5%B0%8F%E5%9E%8B%E7%94%9F%E4%BA%A7%E7%BA%A7%E5%B7%A5%E7%A8%8B-brightgreen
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
