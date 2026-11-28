<div align="center">

# Jev Routing

**可以在本机跑起来的企业 LLM 网关 MVP：受限 Key 的申请与审批、先预留后结算的预算账本、按意图分类的智能路由**

[![版本][badge-version]](CHANGELOG.md)&nbsp;[![Go][badge-go]](https://go.dev/)&nbsp;[![Node.js][badge-node]](https://nodejs.org/)&nbsp;[![Bifrost][badge-bifrost]](https://github.com/maximhq/bifrost)&nbsp;[![运行方式][badge-platform]](#环境要求)&nbsp;[![状态][badge-status]](#已知限制)&nbsp;[![许可证][badge-license]](LICENSE)

[快速开始](#快速开始) · [安装](#安装) · [用法](#用法) · [控制台截图](#控制台) · [文档](#文档) · [已知限制](#已知限制) · [贡献](#贡献)

<table>
<tr>
<td width="50%" valign="top">

**工程师 Alice** · 申请 Key，查看自己的 Key 与用量

![工程师 Alice 登录后的首页“我的 Key”][role-engineer]

</td>
<td width="50%" valign="top">

**部门经理 Bob** · 审批本部门的申请

![部门经理 Bob 登录后的首页“待审批”][role-manager]

</td>
</tr>
<tr>
<td width="50%" valign="top">

**运维 Olivia** · 追踪每个请求，对账，撤销 Key

![运维 Olivia 登录后的首页“请求追踪”][role-ops]

</td>
<td width="50%" valign="top">

**财务 Frank** · 按部门查看成本

![财务 Frank 登录后的首页“部门成本”][role-finance]

</td>
</tr>
</table>

<sub>本地运行的真实控制台：同一个实例、同一份数据，四个角色登录后各自看到的首页。数据由 mock provider 和 mock Jev 产生。</sub>

</div>

## 简介

**它做什么。** 工程师申请一个 Key，部门经理审批，机器人签发一个受限的 Key（只能用指定的模型、有预算上限、有有效期）。工程师用这个 Key 调用 OpenAI 兼容的推理接口；请求写 `model: auto` 时，网关按请求内容把它路由到合适档位的模型。每一笔花费在放行前先从预算里预留，结束后按实际用量结算，记入只追加的账本。运维按请求 ID 追踪每个请求为什么这样路由、花了多少钱，也可以随时撤销 Key；财务按部门看成本。

**它为什么存在。** 企业内部直接共用 provider 的 API Key 时，通常有三个问题：

- 凭证没有边界：拿到 Key 的人可以调用任何模型，花多少都行；
- 花费事后才知道：超支只能在账单出来以后发现，拦不住；
- 所有请求都走同一个模型：简单问题也在用最贵的模型。

本项目用一个本地 MVP 验证一套做法：受限凭证、放行时原子预留预算、按意图分类选模型，并且让每一个决定都能被追踪和解释。意图分类由外部服务 [Jev](https://docs.typesafe.ai) 给出，本地默认用一个 mock 代替它。

底座是 [maximhq/bifrost](https://github.com/maximhq/bifrost) `transports/v2.6.0`（commit `172617bb045c6f43d697843c115e64f0155ed143`），以 Go 依赖的方式嵌入，不修改上游的 Go 源码，复用它的 provider 适配、virtual key（Bifrost 的受限凭证，下文简称 VK）、日志与控制台。可选构建的 Bifrost 控制台只删掉了上游的 `ui/app/enterprise` 目录，详见[与上游的边界](docs/contribution-boundary.md)。

**主要能力**

- **受限 Key 的生命周期**：申请 → 审批 → 签发 → 领取（明文只显示一次）→ 撤销或到期。每个 Key 绑定模型范围、预算上限和有效期。
- **预算账本**：放行时按最坏情况冻结预算，结束后按 provider 回报的用量结算；用量未知时保持冻结并进入对账；分录只追加，`jevctl ledger verify` 校验零漂移。
- **智能路由**：`model: auto` 时由 Jev 意图分类或静态规则给出期望档位，再在 Key 的模型范围、模型能力和剩余预算内选出主模型与 fallback 链。不会升到期望档位之上；唯一的例外是能力下限（期望档位及以下没有能服务该请求的模型时，升到范围内能服务的最低档位）。Jev 超时或出错时回退到静态规则。
- **可解释的追踪**：每个请求都能查到路由原因、候选与排除原因、目标模型与实际模型、fallback、每次调用的用量、耗时与费用。库中不保存 prompt 或输出内容。
- **按角色划分的控制台与控制面 API**：工程师、部门经理、运维、财务、管理员各看各的页面。
- **评测与 mock**：四种路由策略的对比评测，以及一个确定性的 mock provider（支持故障注入）。

> [!IMPORTANT]
> 这是本地 MVP。默认配置使用 mock provider 和 mock Jev，**得到的结果只证明工程行为（路由、预留、结算、追踪、故障处理），不代表任何回答质量**。真实 Jev 与真实 provider 没有用真实凭证验证过，详见[已知限制](#已知限制)。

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
  - [控制台](#控制台)：[工程师](#工程师申请-key查看自己的-key-与用量) · [部门经理](#部门经理审批本部门的申请) · [运维](#运维追踪请求对账管理-key) · [财务](#财务按部门看成本)
  - [命令行参数](#命令行参数)
  - [常用配置项](#常用配置项)
  - [评测](#评测)
  - [测试](#测试)
- [文档](#文档)
- [已知限制](#已知限制)
- [贡献](#贡献)
- [许可证](#许可证)

## 快速开始

只需要 Docker（带 compose v2）和网络。首次构建要下载基础镜像与 Go 依赖并编译，在 4 核的虚拟机里实测约 8 分钟。

```bash
git clone https://github.com/createrW/jev-routing.git
cd jev-routing

docker compose up -d --build                # 构建镜像并启动网关与 mock provider
docker compose exec jevgw jev-e2e           # 走一遍闭环：申请 → 审批 → 签发 → 调用 → 追踪 → 撤销 → 看成本 → 校验账本
docker compose exec jevgw jev-token alice   # 取 alice 的登录 token，用来登录控制台
docker compose down                         # 停止；加 -v 同时删除数据卷
```

启动之后：

- 推理接口在 `http://127.0.0.1:8080/v1/chat/completions`，与 OpenAI 的接口兼容；
- 控制台在 <http://127.0.0.1:8080/jev/>，用 `jev-token` 取到的 token 登录；
- `jev-e2e` 的最后一行应当是 `L1 闭环通过`，它前面的账本校验显示 `drifts=0`。

在脚本或其他没有终端的环境里调用 `docker compose exec` 时加上 `-T`。

不用 Docker 也可以：本机隔离环境目前支持 macOS（Apple Silicon），改代码、跑测试和评测都用它，见[安装](#安装)。接口、控制台与命令行的用法见[用法](#用法)。

## 架构

一个进程（`jevgw`，默认监听 `127.0.0.1:8080`）同时提供推理接口、控制面 API、控制台和嵌入的 Bifrost。图里的方框是进程内的组件，圆角框是进程之外的调用方与外部服务。

```mermaid
flowchart LR
    client(["API 客户端<br/>OpenAI 兼容"])
    gate["Gate<br/>校验 Key 与范围<br/>路由并预留预算"]
    router["路由器<br/>Jev 分类或静态规则"]
    jev(["Jev API<br/>外部意图分类"])
    bifrost["嵌入的 Bifrost<br/>provider 适配与日志"]
    provider(["模型 provider<br/>mockllm / OpenAI"])
    settle["证据与结算"]
    db[("jev.db<br/>账本 / 追踪 / 审计")]
    browser(["浏览器<br/>控制台 /jev/"])
    cp["控制面 API<br/>申请 / 审批 / 领取 / 撤销<br/>追踪 / 成本 / 对账"]
    robot["机器人<br/>签发与撤销 Key"]

    client -->|"/v1/chat/completions"| gate
    gate --> router
    router -.->|"仅 real 模式"| jev
    gate --> bifrost
    bifrost --> provider
    bifrost --> settle
    gate -->|"预留"| db
    settle -->|"结算"| db
    browser --> cp
    cp --> robot
    robot -->|"admin API"| bifrost
    cp --> db
```

一次推理请求的路径：Gate 校验 Key，找到它对应的授权（grant），由路由器给出期望档位，在范围、能力、预算内选出主模型与 fallback 链并原子预留预算，然后才把请求交给 Bifrost；每次实际调用都必须在已批准的路由内，调用结束后按证据结算。完整说明见[架构与设计取舍](docs/design/architecture-and-tradeoffs.md)。

| 组件 | 位置 |
|---|---|
| `jevgw`：嵌入 Bifrost 的网关进程 | `cmd/jevgw`、`internal/app`、`internal/bifrostboot` |
| 网关插件：Gate、Attempt Guard（每次调用前核对它是否在已批准的路由内）、证据与结算、追踪 | `internal/gateway` |
| 账本：原子预留、按调用结算、只追加分录、漂移校验 | `internal/ledger`、`internal/pricing`、`internal/store` |
| 路由：策略、Jev 适配器（real / mock）、静态规则 | `internal/router`、`internal/jev`、`internal/policy` |
| 机器人（受限服务账号）与 Bifrost admin 客户端 | `internal/robot`、`internal/bifrostadmin` |
| 控制面 API 与控制台 | `internal/controlplane`、`web/console` |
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
| `config/jev.yaml` | 运行时配置：部门、人员与角色、策略、路由、Jev、对账。从 `config/jev.example.yaml` 复制后修改，未知的键一律拒绝。用 `scripts/dev/up.sh` 启动时，这个文件不存在会自动改用示例文件；直接运行 `bin/jevgw` 不会回退，需要先复制一份，或用 `-config config/jev.example.yaml` 指定。Docker 方式下，取消 `compose.yaml` 里挂载 `config/jev.yaml` 那一行的注释即可使用它 |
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
| 启动 | `docker compose up -d --build` | `scripts/dev/up.sh` |
| 闭环演示 | `docker compose exec jevgw jev-e2e` | `scripts/dev/e2e.sh` |
| 取登录 token | `docker compose exec jevgw jev-token alice` | `.devenv/run/secrets.env` 里的 `JEV_TOKEN_ALICE` |
| 看日志 | `docker compose logs -f jevgw` | `.devenv/run/jevgw.log` |
| 校验账本 | `docker compose exec jevgw jevctl ledger verify -db /data/jev.db` | `bin/jevctl ledger verify -db .devenv/run/jev.db` |
| 停止 | `docker compose down` | `scripts/dev/down.sh` |
| 停止并删除数据 | `docker compose down -v` | `scripts/dev/down.sh --purge` |

两种方式跑的是同一个闭环脚本，依次完成申请、审批、签发、领取、调用、追踪、撤销、看成本、校验账本。一次全新安装后的实际输出（节选，ID 每次不同）：

```text
[e2e.sh] [1/10] alice 申请 mockllm/cheap-mini + mockllm/std-plus，预算 $2，有效期 1 天
[e2e.sh] [2/10] bob（同部门经理）批准；机器人经 Bifrost admin REST 签发受限 VK
[e2e.sh] [3/10] alice 领取 Key（仅一次）
[e2e.sh]     key prefix sk-bf-2cde13…
[e2e.sh] [4/10] 非流式调用 model=auto
[e2e.sh]     request 01a21f63-… → jev / target mockllm/cheap-mini / served mockllm/cheap-mini
[e2e.sh] [5/10] 流式调用 model=auto
[e2e.sh]     request 01a21f63-… → jev / target mockllm/std-plus / served mockllm/std-plus
[e2e.sh] [6/10] 越权与无效 Key 被拒
[e2e.sh] [7/10] 按 x-jev-request-id 追踪（等待结算）
[e2e.sh]     01a21f63-…: source=jev reason=jev_task_type=rewrite_summarize target=mockllm/cheap-mini served=mockllm/cheap-mini attempts=1 latency=8ms cost=8µ$
[e2e.sh] [8/10] olivia（运维）撤销；同一个 Key 立即被拒
[e2e.sh] [9/10] frank（财务）查看部门成本
    platform: total=117µ$ admitted=2 rejected=2 in_flight_held=0µ$
[e2e.sh] [10/10] jevctl ledger verify
accounts=1 reservations=2 entries=6 drifts=0
[e2e.sh] L1 闭环通过：grant 01a21f63-…，本次结算 117µ$
```

输出里的 “L1 闭环” 指本项目的第一个业务闭环，也就是上面这十步；`e2e.sh` 是它的验收脚本，容器里的 `jev-e2e` 调用的就是它。

### 调用推理接口

推理接口与 OpenAI 的 `POST /v1/chat/completions` 兼容，用领取到的 Key 鉴权。Key 通过控制台或控制面 API 获得，下面是用 API 的做法：

```bash
BASE=http://127.0.0.1:8080
tok() { grep "^JEV_TOKEN_$1=" .devenv/run/secrets.env | cut -d= -f2-; }
# Docker 方式改用这一行：tok() { docker compose exec -T jevgw jev-token "$1"; }

# alice（工程师）申请：模型范围、预算（micro-USD）、有效期（秒）、理由。响应里的 id 就是 <application_id>
curl -s -X POST $BASE/jev/api/v1/applications -H "Authorization: Bearer $(tok ALICE)" -H 'Content-Type: application/json' \
  -d '{"models":["mockllm/cheap-mini","mockllm/std-plus"],"budget_micros":2000000,"validity_seconds":86400,"reason":"内部问答"}'

# bob（同部门的经理）批准，机器人随即签发受限 Key。响应里的 grant.id 就是 <grant_id>
curl -s -X POST $BASE/jev/api/v1/applications/<application_id>/approve -H "Authorization: Bearer $(tok BOB)" -d '{}'

# 签发是异步的：先看授权的状态，status 变成 active 之后才能领取（通常不到一秒）
curl -s $BASE/jev/api/v1/grants/<grant_id> -H "Authorization: Bearer $(tok ALICE)"

# alice 领取 Key：明文只返回这一次，在响应的 key 字段里
curl -s -X POST $BASE/jev/api/v1/grants/<grant_id>/reveal -H "Authorization: Bearer $(tok ALICE)"

# 用 Key 调用；model 写 auto 交给网关路由，也可以写范围内的具体模型
curl -si $BASE/v1/chat/completions -H "Authorization: Bearer <key>" -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"你好"}]}'
```

响应头说明这次请求是怎么路由的：

| 响应头 | 含义 |
|---|---|
| `x-jev-request-id` | 请求 ID，用它在控制台或 `GET /jev/api/v1/requests/{id}` 里追踪 |
| `x-jev-route-source` | 路由来源：`jev`、`static`、`static_fallback`、`fixed`、`explicit` |
| `x-jev-target-model` | 放行时选中的主模型 |
| `x-jev-fallbacks` | 已批准的 fallback 链 |
| `x-jev-served-model` | 实际提供服务的模型 |
| `x-jev-reject-code` | 被拒绝时的错误码，例如 `model_not_permitted` |

接口细节见[推理接口文档](docs/api/inference.md)，控制面的全部接口见 [`api/openapi.yaml`](api/openapi.yaml)。

### 控制台

启动后打开 <http://127.0.0.1:8080/jev/>，用某个人员的 token 登录：Docker 方式下是 `docker compose exec jevgw jev-token <人员 ID>` 的输出，本机隔离环境下是 `.devenv/run/secrets.env` 里 `JEV_TOKEN_<ID>` 的值。登录的是谁，看到的就是谁的页面和数据范围：

| 角色（示例配置里的人员） | 页面（第一项是登录后的首页） | 数据范围 |
|---|---|---|
| 工程师（alice、carol） | 我的 Key、我的申请、我的请求 | 只有自己的 |
| 部门经理（bob、dan） | 待审批、本部门请求、我的申请、我的 Key | 本部门的；“我的申请”“我的 Key”两页列出的也是本部门全部成员的 |
| 运维（olivia） | 请求追踪、对账、Key 管理、审计 | 全部部门 |
| 财务（frank） | 部门成本 | 各部门的汇总；看不到申请、Key 和单个请求 |
| 管理员（root） | 请求追踪、对账、Key 管理、审计、部门成本 | 全部部门；不参与审批，也不能申请 |

下面按角色各看一遍。所有截图来自同一个本地运行的真实控制台、同一份演示数据：平台工程部的工程师 Alice 和算法研究部的工程师 Carol 提交申请、领取 Key 并发出请求，两个部门的经理 Bob 和 Dan 负责审批（Bob 另外提交了一条自己的申请），前后十几分钟。

这份数据是为拍截图单独造的，有几点需要说明：

- 数据由 mock provider 和 mock Jev 产生，金额按示例配置里 mock 模型的单价计算，不代表任何真实模型的回答质量或价格。
- 主模型返回 503 和 Jev 超时是用 mock 的故障注入制造的（Jev 超时要在 dev 模式下才能注入）；连接中途断开是客户端读到一半主动断开的。
- 有两个 Key 的状态在页面上不容易复现：Carol 那个已过期的 Key，申请时有效期只有 25 秒（控制台的申请表单里最短是 1 天，所以这一条是直接调用控制面 API 提交的）；她那个预算见底的 Key，上限是 $0.10，请求里还带了 mock 的 `[[mock:tokens=N]]` 标记，让 provider 每次多输出一些内容（见 [mock provider 的说明](docs/dev/mockllm.md)），几次调用就花掉了大半。
- 照着[快速开始](#快速开始)跑一遍闭环，只能得到其中一小部分：一条申请、一个 Key 和几个请求。

#### 工程师：申请 Key，查看自己的 Key 与用量

Alice 是平台工程部的工程师，只看得到自己的申请、自己的 Key 和自己发出的请求。

**我的 Key**：每个 Key 的模型范围、预算余额与上限、有效期。图里是三个处在不同状态的 Key：已批准但还没领取的（明文只在领取时显示一次，之后只显示前缀）、被运维撤销的（带着撤销原因）、已领取正在使用的。

![工程师 Alice 的“我的 Key”][shot-keys]

<details>
<summary>我的申请：提交申请，查看审批结果</summary>

表单里选择模型范围、预算上限、有效期，以及预算不足时是降档还是拒绝。下面的申请记录里有待审批、已批准、已拒绝三种状态，被拒绝的那条带着经理填写的原因。

![工程师 Alice 的“我的申请”][shot-applications]

</details>

“我的请求”和运维的“请求追踪”是同一张表，只是只列出自己的请求。

#### 部门经理：审批本部门的申请

Bob 是平台工程部的经理。Alice 提交的申请出现在他的“待审批”里；算法研究部的申请他看不到，也不能审批。

**待审批**：批准后机器人随即签发受限 Key，拒绝必须填写原因。图里第一行是 Alice 的申请，可以批准或拒绝；第二行是 Bob 自己提交的，经理不能审批自己的申请，要由同部门的另一位经理处理。示例配置里每个部门只有一位经理，所以这一条会一直停在待审批。

![部门经理 Bob 的“待审批”][shot-approvals]

<details>
<summary>本部门请求：部门里所有人的请求</summary>

同一张请求表，范围是本部门：这里全是 Alice 的请求，没有算法研究部 Carol 的。可以对比下面运维看到的列表。

![部门经理 Bob 的“本部门请求”][shot-dept-requests]

</details>

#### 运维：追踪请求，对账，管理 Key

Olivia 是运维，能看到所有部门的请求和 Key，不参与审批，也看不到部门成本。

**请求追踪**：每个请求的路由来源、目标模型与实际模型、是否放行、耗时与费用。图里是最近的 9 个请求，两个部门的都有：

- 第 1 行：Jev 超时，回退到静态规则；
- 第 3 行：主模型失败，由 fallback 模型完成，所以目标模型与实际模型不同；
- 第 4、6、8 行：被拒绝的请求，原因分别是预算不足、Key 已被撤销、请求的模型不在 Key 的范围内；
- 第 7 行：连接中途断开，用量未知，预留的预算保持冻结；
- 第 2 行和第 5 行看上去是普通的标准档请求，点开详情才看得出来：前者被 mock Jev 判为强档，但这个 Key 剩下的预算不够强档的冻结额，降到了标准档；后者是被能力下限提上来的，见下一张图。

![运维 Olivia 的“请求追踪”][shot-requests]

**请求详情**：点开任意一行，可以看到这个请求为什么这样路由。下面是上图第 5 行的详情：这个请求带工具调用，mock Jev 把它判为便宜档，但便宜档的模型不支持工具调用，于是能力下限把它提到了标准档。页面列出了路由原因、Jev 分类、候选与排除原因，以及每次调用的用量与费用。

![请求详情：能力下限][shot-detail]

<details>
<summary>另一个请求的详情：主模型返回 503 后由 fallback 模型完成</summary>

请求追踪里第 3 行的详情。失败的那次调用标记为“确定未计费”，费用只算在成功的那次调用上。

![请求详情：fallback][shot-fallback]

</details>

<details>
<summary>对账：用量不明的请求怎么结算</summary>

连接中途断开时拿不到 provider 回报的用量，预留的预算先保持冻结；宽限期（默认 10 分钟）过后按“已交付内容的估算加尾部余量”临时结算，运维再接受或调整。图里的四条从上到下是：刚断开、预算还冻结着的一条（请求追踪里的第 7 行）；已经临时结算、等待处理的一条；运维下调了 $0.001 的一条；运维接受了估算金额的一条。下调和接受时填写的原因是演示用的文字：mock provider 没有账单，这里没有同任何真实账单核对过。

![运维 Olivia 的“对账”][shot-reconciliation]

</details>

<details>
<summary>Key 管理：所有人的 Key，撤销与重置领取</summary>

运维看到的是所有人的 Key，表里的“模型范围”一列换成了“申请人”。可以撤销任何一个有效的 Key（原因必填，立即生效），也可以重置领取，让弄丢明文的申请人再领取一次同一个 Key。图里的六个 Key 当中，有一个已过期，一个已被撤销，一个还没有被申请人领取。

![运维 Olivia 的“Key 管理”][shot-key-admin]

</details>

<details>
<summary>审计：谁在什么时候做了什么</summary>

图里是最近的 11 条记录：撤销 Key 及其原因、对账的接受与调整、Key 到期、领取与签发。被拒绝的动作也会记下来，第 2 行就是一次重复领取被拒绝。更早的申请与审批记录在列表下方，没有截进来。第 5、6 行的原因里提到的“provider 账单”是演示时填写的文字。审计里不包含 Key 明文或它的哈希。

![运维 Olivia 的“审计”][shot-audit]

</details>

#### 财务：按部门看成本

Frank 是财务，只有“部门成本”一页，看不到申请、Key 和单个请求。

**部门成本**：已结算、临时结算、调整分列，合计是这三项之和；在途冻结和平台承担的路由费用单列，不计入合计。图里平台工程部有一笔 -$0.001 的调整，就是对账页上运维下调的那一条；算法研究部有 $0.004143 的在途冻结，来自那个刚断开的请求。路由费用一列是 0，因为 mock Jev 不产生路由费用。

![财务 Frank 的“部门成本”][shot-costs]

管理员（root）看到的是运维与财务两组页面的并集，同样不参与审批。

### 命令行参数

`jevgw`（网关进程，平时由 `scripts/dev/up.sh` 启动）：

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-app-dir` | 无，必填 | Bifrost 的数据目录；脚本使用 `.devenv/run/bifrost` |
| `-config` | `config/jev.yaml` | 运行时配置 |
| `-models` | `config/models.yaml` | 模型注册表 |
| `-db` | `.devenv/run/jev.db` | 账本数据库 |
| `-host` | `127.0.0.1` | 监听地址。监听非回环地址时走明文 HTTP，需要在前面加 TLS 终结 |
| `-port` | `8080` | 监听端口 |
| `-log-level` | `info` | `debug`、`info`、`warn`、`error` |

`jevctl`（运维命令行）：

```bash
bin/jevctl ledger verify -db .devenv/run/jev.db     # 校验余额、冻结额与分录是否一致；零漂移时退出码为 0
bin/jevctl backup -db .devenv/run/jev.db            # 用 VACUUM INTO 生成一致快照
bin/jevctl migrate status -db .devenv/run/jev.db    # 已应用与内置的迁移
bin/jevctl principals -config config/jev.example.yaml   # 列出人员及其 token 环境变量名（不输出 token）

set -a; source .devenv/run/secrets.env; set +a
bin/jevctl reconcile run -as olivia                 # 立即执行一轮清扫与对账
```

Docker 方式下在容器里运行同样的命令，数据库路径换成 `/data/jev.db`，例如 `docker compose exec jevgw jevctl ledger verify -db /data/jev.db`。

`mockllm`（mock provider）只有一个参数 `-addr`，默认 `127.0.0.1:18080`，必须与 `config/models.yaml` 里 mockllm 的 `base_url` 一致。它的故障注入标记见 [mockllm 文档](docs/dev/mockllm.md)。

### 常用配置项

下面是 `config/jev.example.yaml` 里最常调整的几项，完整列表与注释见该文件。

| 配置项 | 示例值 | 说明 |
|---|---|---|
| `router.default_strategy` | `jev` | 路由策略：`jev`、`static`、`fixed_cheap`、`fixed_strong` |
| `router.static_rules` | 见文件 | 静态规则，按顺序匹配，命中即决定档位 |
| `jev.mode` | `mock` | `mock`、`real`、`off`（`off` 表示只用静态规则） |
| `jev.deadline` | `800ms` | Jev 调用的期限，超时回退到静态规则 |
| `jev.probability_threshold` | `0.6` | 分类概率低于它时回退到静态规则 |
| `policy.capability_floor` | `true` | 能力下限；设为 `false` 时宁可拒绝也不升档 |
| `policy.max_fallbacks` | `2` | 每个 `auto` 请求最多的 fallback 数 |
| `policy.default_budget_policy` | `downgrade` | 预算不足时降档；`reject` 表示只尝试期望档位 |
| `policy.max_grant_budget_micro_usd` | `50000000` | 单个授权的预算上限（$50） |
| `policy.max_grant_validity` | `720h` | 单个授权的有效期上限（30 天） |
| `policy.max_in_flight_per_grant` | `16` | 每个 Key 同时进行的请求数上限，超出返回 429 |
| `reconcile.grace_period` | `10m` | 用量未知的请求等多久后做临时结算 |

### 评测

```bash
scripts/dev/eval.sh    # 以 dev 模式重启，跑四种策略，生成 eval/out/report.md，最后停止服务
```

评测要用 dev 模式，只能在本机隔离环境里运行：dev 模式只允许监听回环地址，而容器里的网关必须监听全部网卡才能被端口映射访问到。

评测用 `eval/dataset.jsonl` 里的 28 条合成请求经过完整网关，对比四种路由策略。2026-11-27 的一次运行：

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
scripts/dev/docker-e2e.sh     # Docker 路径的验收：构建、启动、容器内闭环、宿主机访问、重启后数据仍在、停止
docker build --target test .  # 在 Linux 容器里跑 go vet 和同样的两遍 Go 测试（不含控制台的 Node 测试）
```

最后一条首次运行很慢：在 4 核的虚拟机里实测约 40 分钟，大部分时间花在编译上。

前两条用本机隔离环境，后两条需要 Docker。本机没有可用的 Docker 守护进程时，`scripts/devenv/docker-env.sh up` 会在 `.devenv/` 里起一个本项目专用的 colima 实例，再用 `scripts/devenv/docker-env.sh run <命令>` 在里面运行后两条。

`test.sh` 分两遍的原因：固定版本的上游在 `-race` 下有两处已知的数据竞争（栈里没有本项目代码），所以嵌入 Bifrost 的集成测试只在第二遍运行。

## 文档

| 文档 | 内容 |
|---|---|
| [启动文档](docs/getting-started.md) | 隔离环境、构建、启动、控制台、手工闭环、运维命令 |
| [架构与设计取舍](docs/design/architecture-and-tradeoffs.md) | 架构、两条主线与关键设计取舍 |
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

- **真实外部调用没有验证过。** 没有 Jev 和 provider 的真实凭证：Jev 适配器只按公开文档实现并用文档样例做了解析测试；OpenAI 模板的单价没有与当前官方价目表核对。
- **评测结果来自 mock。** 档位映射没有经过离线评测校准，能力下限在真实流量下的触发频率与费用增幅未知。
- **单进程、单机。** 状态保存在本地 SQLite 里，没有多副本与跨地域部署；本期不做 TLS，默认只监听回环地址。
- **平台。** Docker 方式只在 colima 里的 linux/arm64 上构建并验证过，linux/amd64、Docker Desktop 和 Linux 上的 Docker Engine 都没有验证；本机隔离环境的引导脚本只支持 macOS arm64。
- **Docker 方式少几样东西。** 评测与 dev 模式不可用；镜像里没有 Bifrost 自带的控制台；只能经宿主机的回环地址访问，因为 Host 头校验只放行回环地址，compose 也只把端口发布到 `127.0.0.1`。
- **关闭时的取舍。** 收到停止信号时如果有请求卡住，最多等 20 秒，之后先结算、关闭账本再以非零码退出，此时上游自己的清理会被跳过。
- **计价模型是简化的。** 没有建模缓存 token 折扣与分级计价。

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

[badge-version]: https://img.shields.io/badge/%E7%89%88%E6%9C%AC-v0.2.1-blue
[badge-go]: https://img.shields.io/badge/Go-1.27.4-00ADD8?logo=go&logoColor=white
[badge-node]: https://img.shields.io/badge/Node.js-24.22.3-339933?logo=nodedotjs&logoColor=white
[badge-bifrost]: https://img.shields.io/badge/Bifrost-v2.6.0-6E56CF
[badge-platform]: https://img.shields.io/badge/%E8%BF%90%E8%A1%8C-Docker%20%7C%20macOS%20arm64-2496ED?logo=docker&logoColor=white
[badge-status]: https://img.shields.io/badge/%E7%8A%B6%E6%80%81-%E6%9C%AC%E5%9C%B0%20MVP-orange
[badge-license]: https://img.shields.io/badge/%E8%AE%B8%E5%8F%AF%E8%AF%81-MIT-green

[role-engineer]: docs/img/role-engineer.png "工程师 Alice 登录后的首页：我的 Key"
[role-manager]: docs/img/role-manager.png "部门经理 Bob 登录后的首页：待审批"
[role-ops]: docs/img/role-ops.png "运维 Olivia 登录后的首页：请求追踪"
[role-finance]: docs/img/role-finance.png "财务 Frank 登录后的首页：部门成本"
[shot-keys]: docs/img/console-keys.png "工程师的“我的 Key”：模型范围、预算余额与上限、有效期"
[shot-applications]: docs/img/console-applications.png "工程师的“我的申请”：申请表单与申请记录"
[shot-approvals]: docs/img/console-approvals.png "部门经理的“待审批”：审批本部门的 Key 申请"
[shot-dept-requests]: docs/img/console-dept-requests.png "部门经理的“本部门请求”：本部门所有人的请求"
[shot-requests]: docs/img/console-requests.png "运维的“请求追踪”：路由来源、目标模型与实际模型、是否放行、耗时与费用"
[shot-detail]: docs/img/console-request-detail.png "请求详情：路由原因、能力下限、Jev 分类、候选与排除原因、每次调用的用量与费用"
[shot-fallback]: docs/img/console-request-fallback.png "请求详情：主模型返回 503 后由 fallback 模型完成"
[shot-reconciliation]: docs/img/console-reconciliation.png "运维的“对账”：用量不明的请求先冻结、再临时结算，由运维接受或调整"
[shot-key-admin]: docs/img/console-key-admin.png "运维的“Key 管理”：全部 Key，可撤销与重置领取"
[shot-audit]: docs/img/console-audit.png "运维的“审计”：签发、领取、到期、撤销与对账处理的记录"
[shot-costs]: docs/img/console-costs.png "财务的“部门成本”：已结算、临时结算、调整与合计"
