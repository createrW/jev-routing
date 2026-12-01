# 未验证项与已知限制

本文件逐项列出本地 MVP 中没有被真实环境证明的部分。mock 结果只证明工程行为，不代表回答质量或真实 provider 的计费准确性（R19、R22）。

## v0.4（BYOK 与评测强化）已验证范围 vs 仍待真实验证项

| 项目 | 当前验证状态 | 缺失输入 / 阻塞与复现方式 |
|---|---|---|
| **Anthropic 官方连接（`claude-sonnet-4-6` / `claude-opus-4-6`）** | **已通过受控真实账号联调与 `mockllm` 全路径验证**：实测完成 `claude-sonnet-4-6`（非流式+SSE）、`claude-opus-4-6`（含真实 Jev 复杂证明 `auto -> claude-opus-4-6`）、取消、订阅 cookie/OAuth 拦截、`cost_micros` 计费与账本零漂移（`drifts=0`）；**未在 210 题全量样本上重复调用真实付费大模型** | 受控单轮复现见 `docs/validation/real-external-verification.md`（配置 `config/real-verify.local.yaml` 后执行 `./scripts/dev/real-verify.sh`）；全量 210 题 C/D 层候选答复仍基于 `model_eval_profiles.json` 控制费用 |
| **自部署连接（`openai_chat_completions`）与公网部署** | **已对接外部真实 OpenAI 兼容自部署端点并完成联调**（`deepseek-v4-1-flash-261017` 非流式 + SSE + 真实 `jev` `auto` 选中），同时完成 AES-256-GCM 密文与掩码隔离、SSRF DNS 绑定测试及本地 Docker Compose 持久化；**未部署至公网多副本云主机** | `scripts/dev/real-verify.sh --target self-hosted` 可随时复验；云端限制（无法直连用户本机 `localhost`、6 家免费云均无免费永久持久化 SQLite）及最小适配见 `docs/research/2026-12-01-jev-and-routing-eval-research.md` |
| **真实 Jev（`jev-1.14.0`）外发分类精度与 2/3 号消融实测** | **已完成真实线上 `210` 题全量调用与四层消融实测**（实耗 `5,299 micro-USD`）：`test` 单标签准确率 `81.3%`（Macro-F1 `0.819`）、任务正确率 `88.1%`（较 `static` 提升 `+8.96%`），Ablation 3（低概率门槛 `0.6 -> 0`）实测 `+0.00% / +$0.007655 / +2.24% Strong`；Ablation 2 在默认阈值 `3` 下仍为 `+0.00%`（实测得分分布 `[0.000, 2.960]`） | 零成本可复现重放基准已固化至 `eval/datasets/jev_real_classifications_v1.json`（运行 `./bin/jevctl algo-eval -classifier real-replay -split test`）；若需触发 Ablation 2，需先在 `dev` 集把 `complexity_strong_threshold` 校准至 `~2.0` |
| **GitHub Actions Linux CI** | 已完成 `.github/workflows/ci.yml` 在 `ubuntu-latest` 上通过 Node 103 项单测、Linux `docker build --target test .`（`go vet` + `-race` + 集成）与 `docker-e2e.sh` 真实运行 | 本次最终验收前将随推送再次触发 `gh run watch` 验证 |

## 真实外部调用（没有凭证，未执行）

| 项目 | 现状 | 验证方式 |
|---|---|---|
| OpenAI 真实调用 | `config/models.yaml` 中 `openai/gpt-4o-mini` 模板由 `OPENAI_API_KEY` 开关控制；生成的 Bifrost 配置只引用环境变量，key 仅放行注册表中的模型。没有真实请求。 | 设置 `OPENAI_API_KEY` 后跑一次 chat，并核对 Bifrost 日志费用与账本费用。 |
| 模板单价 | `openai/gpt-4o-mini` 的单价（$0.15/$0.60 每 Mtok）取自公开价目表，未与当前官方价格核对。Anthropic 模板以注释形式保留，单价留空。 | 启用前按官方价目表核对并更新注册表。 |

## 底座（Bifrost）相关

| 项目 | 现状 |
|---|---|
| 上游数据竞争 | 在 `-race` 下运行嵌入式 Bifrost 时，固定版本的上游报告两处数据竞争，栈中都没有本项目代码：① `core/schemas.(*BifrostResponse).PopulateRoutingInfo`（流式响应路径）与 `plugins/governance.(*GovernancePlugin).postHookWorker` 中的 `CalculateCost` 并发读写同一响应；② 关闭时 `fasthttp.(*Server).ShutdownWithContext` 与上游 governance handler 把 `*fasthttp.RequestCtx` 作为 context 传给数据库查询后由 `database/sql` 监视 goroutine 读取的 `RequestCtx.Done()`。因此 `scripts/dev/test.sh` 的 `-race` 一遍跳过嵌入式 Bifrost 集成测试，由不带 `-race` 的第二遍运行；本项目自己的并发逻辑用不依赖 Bifrost 的单元测试在 `-race` 下覆盖。 |
| 启动不访问外网 | 生成的配置把 pricing 与 model-parameters 指向本地 `file://`，关闭 MCP library 与 live models 的周期同步；冒烟日志中没有对 `getbifrost.ai` 或任何 `https://` 地址的访问。没有在断网沙箱中运行，因此只是有限证据。 |
| Bifrost 控制台人工登录 | 已用 curl 证明 `/` 返回嵌入的 UI 页面、admin API 需要凭证、日志行带费用且不含内容；没有用浏览器人工登录控制台查看日志页面。 |
| 断连 attempt 的日志行 | 实测 PostLLMHook 收到的 `BilledUsage` 带估算标记（`Estimation != nil`）；Bifrost 日志行本身是否标注该 usage 为估算未验证。对账时以账本中的 attempt 证据为准。 |
| VK 的静态存储 | 在运行实例上检查：Bifrost `config.db` 中找不到明文形态的 VK（`sk-bf-<uuid>`），说明配置了 encryption key 后 VK 被加密存储；具体加密路径没有在上游源码中追踪。jev.db 只保存 VK id、前缀（12 个字符）与 SHA-256。 |
| 请求追踪中的 Bifrost 日志链接 | `bifrost_log_url` 指向 Bifrost admin API `/api/logs/{id}`（需要 admin 凭证，只对 AI 管理员、开发人员与平台管理员返回）；Bifrost 控制台中日志详情页的深链接格式未验证。 |

## 真实 Jev

| 项目 | 现状 |
|---|---|
| 真实 Jev 调用 | 已在用户授权下完成受控实测与 `210` 题全量数据集分类调用（`POST https://api.typesafe.ai/v1/systemone`，模型 `jev-1.14.0`，全部 200 响应并写入重放基准 `eval/datasets/jev_real_classifications_v1.json`）；默认阈值 `complexity_strong_threshold=3` 与 `task_tier_map` 尚未针对线上得分分布做重校准，且尚未经过高并发 429/限流连续压测。 |
| 数据处理条款 | 启用 `jev.mode=real` 且 `send_content=true` 会把最后一条 user 消息（截断）发给 Jev；Jev 的数据保留与使用条款没有审阅。 |
| 档位映射 | `task_tier_map` 与复杂度门槛未经离线评测校准；评测中的“与合成标签一致”与 mock 同源，有循环性。 |
| 外发标记 | 请求发出后的任何失败（超时、非 200、无效响应）都在追踪中记为已外发；连接被拒等可能尚未发出的失败也记为已外发（偏保守）。无效响应没有可靠 token 数，不记 routing_cost。 |

## 计价与对账

| 项目 | 现状 |
|---|---|
| 对账结果与真实 provider 账单是否一致 | 没有验证过。对账器只比对 Bifrost 日志与账本；AI 管理员在对账页接受或调整时填写的原因是自由文本，系统不核对它。mock provider 没有账单。 |
| 缓存 token 折扣与分级计价 | 未建模：账本按注册表单价 × usage 计费，账本费用 ≥ Bifrost 计算的费用；超过 1 micro-USD 时对账器打开 `cost_mismatch`，不自动调整。 |
| 断连时 Bifrost 日志的估算标记 | 内容日志关闭时 Bifrost 会清空 `token_usage` 载荷并由列重建，估算标记丢失，因此对账器只采纳 `status=success` 的匹配行；错误或取消行即使带 usage 也走临时结算（偏保守）。 |
| 恢复旧备份后的补记 | 备份时刻之后的请求需按 Bifrost 日志人工补记，备份之后签发的 VK 需在 Bifrost 控制台人工停用（`docs/design/ledger-and-reconciliation.md` §7），没有自动化。 |
| 部门上限 | 只约束部门账户创建之后准入的请求；历史花费不计入部门账户。 |
| 长期停留在 provisional 的积压 | 对账器每轮最多处理一批（默认 200 个预留），新的 usage_unknown 优先。没有日志证据而长期停留在 provisional 的预留超过一批时，排在后面的 provisional 预留的迟到 usage 检查会被推迟；扣费仍是有上界的估算，AI 管理员可在对账页接受。 |
| 成本检查的重试上限 | 日志迟迟不可见或缺少 cost 的 attempt 最多重试 10 轮对账后放弃；经迟到 usage 补记的 attempt 会被单独放入重试表比对。重试表与游标都在内存中，进程重启后从头重新检查。 |

## 控制台与运维

| 项目 | 现状 |
|---|---|
| 浏览器覆盖 | 用本机 Chrome（无头）完成了固定清单走查（`docs/validation/console-walkthrough.md`）；没有测试屏幕阅读器的实际朗读、Safari、Firefox 与触屏。 |
| Bifrost 管理面操作 | 在 Bifrost OSS 中不可归因；break-glass 使用只能人工登记。 |
| 信号处理并存 | wrapper 与上游 `Start` 同时订阅 SIGINT/SIGTERM：已用真实进程验证 SIGINT 后正常退出、账本零漂移，`down.sh` 的 SIGTERM 在多次运行中正常退出；没有在高并发长流下压测关闭顺序。draining 的 503 只覆盖仍打开的连接上到达的请求，新连接在上游关闭监听后直接被拒绝。 |
| 关闭有上限，但卡住的请求会跳过上游清理 | 上游 Bifrost 的 `Start()` 收到信号后调用不带期限的 `Server.Shutdown()`。`jevgw` 现在自己保证关闭有上限：收到信号后持续断开“从未承载过请求”的连接（浏览器预连接、连接池预拨号留下的空连接），这种情况下进程约 0.3 秒正常退出，上游清理完整执行；如果某个请求卡住（例如流式请求卡在 provider 上），最多等 20 秒，然后在 5 秒内结算在途请求（来不及的留给下次启动的清扫）、关闭账本并退出，退出码非零，此时上游自己的清理（日志落盘等）被跳过。再次发送信号会立即走这条兜底路径。空连接、卡住的流、再次发信号、端口被占用这四种情况都有真实进程测试（`internal/app/shutdown_test.go`）。已知的取舍与没有验证的部分：(1) 第一个请求的请求头还没收全的连接也按“未使用”处理，关闭阶段会被断开（该请求尚未开始处理，没有副作用）；(2) 信号恰好落在上游注册信号处理之前的极短窗口里时，上游收不到信号，进程会等满 20 秒后走兜底路径；(3) 进程管理器的强杀期限短于约 26 秒时兜底路径来不及走完（`scripts/dev/down.sh` 为 30 秒）；(4) 没有在高并发长流下压测关闭。 |
| 依赖许可证清单 | 没有生成完整的第三方许可证清单。v0.2.1 时只对 `jevgw` 链接的 Go 模块做过一次按许可证正文的扫描（macOS arm64、linux/arm64、linux/amd64 三个构建目标，结果见 `docs/contribution-boundary.md` §5）；Linux 的模块清单没有从实际编译出的二进制里核对，Bifrost UI 的 npm 依赖没有扫描，各模块源文件头部的声明也没有核对。Docker 镜像里的 Debian 基础镜像、apt 安装的软件包（ca-certificates、curl、jq、tini）以及二进制用到的 C 库都不在这次扫描的范围内。 |
| 额度或预算不足导致的降档没有写明原因 | 请求详情会显示“已降到低于期望的档位（原因见排除列表）”，但因额度或预算不够而跳过的模型仍列在“可行候选”里，排除列表里没有对应的一条；要对照候选的冻结额与当天的剩余额度才能看出原因（只有开发人员与平台管理员看得到候选）。 |
| 后台任务的就绪等待 | 机器人与对账器在存活检查（`/jev/healthz`）通过后才启动；就绪等待失败时后台任务不会启动，只打印错误日志，需要重启进程。这时就绪检查 `/jev/readyz` 一直返回 503，容器会变为 unhealthy；但 Docker 的重启策略只在进程退出时生效，不会因为 unhealthy 自动重启。 |
| 幂等键的崩溃窗口 | 处理中超过 2 分钟仍未回写的记录视为中断，同一 key 可以重做；提交审批申请若在提交后、回写前崩溃，重做会多出一条审批中的申请（每人最多 5 条，申请人可以撤回）。 |

## 容器镜像（Docker）

| 项目 | 现状 |
|---|---|
| 平台 | 镜像只在 Apple Silicon 上的 linux/arm64 容器里构建并验证过（colima 0.10.3，Docker 29.5.2，4 核、5 GB 内存的虚拟机）。Dockerfile 用的基础镜像同时提供 linux/amd64，但没有在 amd64 上构建或运行过。 |
| Linux 上的测试 | `docker build --target test .` 在 linux/arm64 上通过了一次（2026-11-27）：`go vet`、带 `-race` 的一遍、不带的一遍，包含真实进程的关闭与崩溃用例，共约 40 分钟。这是本项目第一次在 Linux 上构建和测试；控制台的 Node 测试没有在 Linux 上跑过，测试在容器里以 root 身份运行。 |
| 没有验证的 Docker 环境 | Docker Desktop、Linux 上的 Docker Engine、Podman 都没有试过；验收用的是 `.devenv/` 里专用的 colima 实例。 |
| 可复现性 | 两个基础镜像按内容摘要固定；运行镜像里用 apt 安装的 `ca-certificates`、`curl`、`jq`、`tini` 没有固定版本，构建时拿到的是当时仓库里的版本。 |
| 镜像没有发布 | 没有推送到任何镜像仓库，使用前需要本地构建（首次约 8 分钟）。 |
| 容器里不支持的功能 | dev 模式与评测不可用：dev 模式只允许监听回环地址，而容器里的网关必须监听全部网卡。Bifrost 自带的控制台没有构建进镜像，`/` 返回 404。 |
| 访问范围 | 只能经宿主机的回环地址访问：Host 头校验只放行 `127.0.0.1`、`localhost`、`::1`，compose 也只把端口发布到 `127.0.0.1`。经其他主机名或局域网地址访问会得到 403，目前没有配置项可以放开。 |
| 容器里的强制关闭路径 | 握着空连接停止（正常路径）在容器里验证过。请求卡住时 20 秒后强制结算再退出的路径只在 Linux 上以进程级测试验证过（`docker build --target test .`），没有在 tini 与 compose 的 30 秒期限下实测；直接 `docker run` 时默认的 10 秒期限不够，需要 `--stop-timeout 30`。 |
| 回环发布依赖 compose 那一行 | 容器里的网关监听全部网卡，对外范围只靠 `compose.yaml` 里 `127.0.0.1:` 这个发布地址（有测试核对这一行，验收脚本也核对实际发布的地址）。同一个 Docker 网络里的其他容器可以直接连到它，此时只剩 bearer token 这一道防线；compose 默认给本项目单独建一个网络，里面只有这一个容器。 |
| 单容器里的 mock provider | mock provider 与网关在同一个容器里，由入口脚本启动，没有人看护：它异常退出后不会被重启，要重启容器。接真实 provider 时用 `JEV_START_MOCKLLM=0` 关掉它。 |
| 闭环脚本的两种 JSON 实现 | `scripts/dev/e2e.sh` 在本机用 node、在容器里用 jq 读取 JSON 字段。两种实现都跑通了完整闭环，但没有逐字段对比它们在异常输入下的差异。 |

## 当前阶段的已知限制

| 限制 | 影响 |
|---|---|
| 成本下钻（按模型、按 grant）未实现 | 只有部门汇总；按 grant 的余额在 Key 详情中可见。 |
| overrun_micros 指标未单独输出 | 计划写明输出 overrun_micros 指标；本期没有指标端点，超支只记入账本的 excess，并经部门成本接口的 `excess_micros` 展示。 |
| 能力下限的实际触发频率与费用增幅未知 | 能力下限已实现（`docs/design/routing-and-jev.md` §6），但只在 mock 评测中观察过；真实 Jev 分类分布下有多少请求被提升、多花多少费用未知。需要 Jev 凭证后做离线评测，或上线后按追踪中的 `capability_floor` 统计。评测校验只对工具类需求独立核对“最低可服务档位”，其他能力依赖策略层单元测试。 |
| principal token 由环境变量传入 | jevgw 进程环境中有 token 明文（同一用户的其他进程在部分系统上可读取进程环境）；内存中只保留哈希。token 没有有效期，泄露后的轮换方式是修改 `secrets.env` 中对应的值并重启 jevgw。只适用于单机回环部署。v0.3 起 Key 可以反复查看，拿到某人的 token 就能取出其 Key（令牌泄漏等于 Key 泄漏，显式接受的残余风险，检测手段是“我的 AI”里的查看记录与审计）。 |

## v0.3 新能力的验证边界

| 项目 | 现状 |
|---|---|
| 验证方式 | 每日额度、分级审批、默认 Key 的开通与回收、查看 Key、智能助手、开发者看板都只在 mock provider 与 mock Jev 下验证：单元与集成测试、角色 × 路由矩阵测试、`scripts/dev/e2e-full.sh`（13 步闭环、断连对账、控制台、评测、零漂移）、`scripts/dev/docker-e2e.sh`（项目专用的 colima，linux/arm64）。没有在真实 provider 与真实流量下运行过。 |
| 跨午夜与时区 | 跨午夜的请求计入准入当天、临时提额到期自动恢复，都用测试里的假时钟验证，没有在运行中的实例上实际跨过企业时区的 0 点。部门月度成本按 UTC 归属，每日额度按企业时区，两者在月初月末前后有几小时的差异。修改基础额度只影响之后新建的日账户（当天已有的账户保持原上限）。 |
| 智能助手 | 规则识别 11 类意图；内嵌数据集 62 条，识别率 98.4%（61/62），“转人工”零漏判。数据集与规则同源，不代表对任意提问的识别率。问题去敏只识别凭证类特征，不识别个人信息；清理按小时运行。转人工不对接任何外部工单或客服系统，需要 AI 管理员人工跟进后登记。 |
| 开发者看板 | 数据来自进程内的只读统计，缓存 5 秒；没有在高负载下观察过它的开销。goroutine 数在截图实例上刚启动 16 秒时是 1073，运行几分钟后是 1071，没有随时间增长；推测主要是嵌入的 Bifrost 为 provider 预先创建的 worker，没有逐一核对。 |
| 默认 Key 在 Bifrost 一侧的熔断 | 按天重置，金额是 3 ×（基础额度 + 单日增加额上限）加固定余量，用单元测试核对了配置；没有实际触发过这个熔断。主要的封顶靠账本的原子准入。 |
| 审批 | 没有超时上报与代理审批人；配置里的负责人就是审批人，配置错误会直接扩大审批权。一个团队可以有多个团队负责人，任一人决定即可。 |
| 组织与人员变更 | 改在配置文件里，需要重启 jevgw（没有热加载）；从移出配置到其 Key 被撤销之间有窗口，紧急情况用 AI 管理员的“停用”（立即生效）。AI 管理员可以停用任何人员（包括其他管理角色），本版只记审计、不设额外限制。 |
| v0.2 留下的配置项 | `policy.max_grant_budget_micro_usd`、`policy.max_grant_validity` 与 `policy.default_budget_policy` 只做校验、不再生效：v0.3 的 Key 不设预算上限，新 Key 申请的有效期固定为 1–30 天，默认 Key 的有效期见 `provisioning.default_key_validity`，降档策略见 `provisioning.default_budget_policy`。配置解码是严格模式，删掉这些字段会让旧配置无法启动，所以暂时保留；写错值仍会在启动时报错。 |
| 本版记录但没有处理的审计问题 | 幂等记录的租约没有持有者标识；`reconcile.max_stream_duration` 没有被强制执行；示例配置无条件启用 mock provider；Host 白名单不可配置，放在 TLS 终结点之后不可用；追踪、审计与幂等记录没有保留策略；迁移只前进（有迁移前快照，没有自动回滚命令）；漂移清扫逐个 Key 串行调用 Bifrost；认证失败只记录日志、不限流；Jev 外发过滤不识别个人信息。 |
| 收尾评审提出、留到后续版本的问题 | 以下三条超出了本次评审的独立验证预算或置信度不足，没有核实也没有修改：`docs/api/inference.md` 没有写 403 `no_daily_quota` 与 429 / 503 的 `Retry-After`；团队范围的用量统计（`internal/ledger/quota.go`）与其他范围的去重口径可能不一致；智能助手消息旁的时间没有标注时区。迁移快照生成后不做完整性检查，也没有用 v0.2 二进制实际演练过回滚。 |
