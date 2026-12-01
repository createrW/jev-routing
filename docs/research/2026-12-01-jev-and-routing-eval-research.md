# Jev 决策原语、模型定价、公开评测基准与免费云托管可行性研究报告

- **查询日期**：2026-12-01
- **适用版本**：`jev-routing` 基线 commit `c95fde8`（分支 `feat/jev-gateway-mvp`）
- **核心结论**：
  1. Jev（`jev-1.14.0`）的 `confidence` 在固定类别数 $K$ 下是 `probabilities` 最大值的线性折叠，**并非独立证据**；分类概率只反映“输入属于某类”，**不等于廉价模型能答对的概率**，必须在本业务分布上做离线校准。
  2. Anthropic `claude-sonnet-4-6`（`$3/$15` per MTok）与 `claude-opus-4-6`（`$5/$25` per MTok）均支持 `1M` 上下文（beta / 扩展窗口），输出上限分别为 `64K`（初始/标准规格，部分发布支持至 `128K`）与 `128K`。
  3. 免费云托管平台普遍存在**冷启动休眠、临时磁盘清空、信用卡预授权/试用额度耗尽或区域抢占**等硬限制；且**免费托管 ≠ 免费模型推理**、**云网关无法直连用户本机 `localhost`**。在无稳定零成本长期持久化云方案的前提下，主力推荐**本地 Docker Compose**，云端仅建议采用“无状态/只读配置 + 对象存储快照同步”的最小适配路径。

---

## 1. Jev（TypeSafe System One）决策原语与机制分析

### 1.1 官方来源与适用范围

| 项目 | 说明 |
|---|---|
| 官方文档来源 | `https://docs.typesafe.ai/primitives/choice`、`https://docs.typesafe.ai/primitives/score`、`https://docs.typesafe.ai/confidence`、`https://docs.typesafe.ai/models`、`https://docs.typesafe.ai/api/system-one` |
| 查询日期 | `2026-12-01`（结合仓库内既有 `docs/research/2026-11-27-gateway-base-pov.md` 与 `internal/jev/` 实现核对） |
| 锁定版本 | `jev-1.14.0`（官方建议固定版本号，避免别名漂移） |
| 商业/使用许可 | 专有商业 API（需遵守 TypeSafe 服务条款与数据保留政策，未包含在开源仓库许可证内） |
| 适用范围 | 本项目 `auto` 分支路由前置意图分类（`task_type` + `complexity`），不用于生成对话文本 |

### 1.2 Choice / Score 机制、定价与技术限制

1. **Choice 原语（`docs.typesafe.ai/primitives/choice`）**：
   - 从预先定义的固定离散集合（最多 255 个选项）中选择唯一答案，返回 `choice`（所选标签）、`probabilities`（各选项概率分布）和 `confidence`（集中度指标）。
   - 本项目将其用于 `task_type` 6 分类：`chitchat`、`simple_qa`、`rewrite_summarize`、`extraction`、`coding`、`complex_reasoning`（见 `internal/jev/questions.go`）。
2. **Score 原语（`docs.typesafe.ai/primitives/score`）**：
   - 沿有序描述等级（如本项目的 `0–4` 级复杂度）打分，返回按等级下标加权的期望分值 $\text{score} = \sum_{i=0}^{4} i \cdot p_i$（可落在相邻整数之间，如 `1.48`）、完整 `probabilities` 与 `confidence`。
   - 本项目将其用于 `complexity`，当 `score >= 3`（`complexity_strong_threshold`）且未开启 `disable_complexity_upgrade` 时触发向 `strong` 档位升档。
3. **定价与配额上限（`docs.typesafe.ai/models`）**：
   - **输入单价**：`$0.042 / MTok`（在本项目配置中为 `42000` micro-USD/MTok）。
   - **输出单价**：**`$0`（免费）**，因为 Jev 不生成自然语言散文，仅输出结构化 JSON 决策结果。
   - **上下文限制**：单次请求上下文上限 **`64k` tokens**，状态与问题合计上限 **`32k` tokens**（本项目配置额外设 `max_state_chars: 4000` 截断最后一轮 user 消息）。
   - **传输特性**：纯 HTTP JSON `POST /v1/systemone`，无流式输出、无原生幂等键。

### 1.3 `confidence` 的数学本质与业务校准必要性

根据 `docs.typesafe.ai/confidence` 及本仓库 `internal/jev/mock.go` 对其定义的核对，对于包含 $K$ 个选项的 `choice` 问题，`confidence` 实质上由最大概率 $p_{\max} = \max_i p_i$ 经过如下线性变换折叠得到：

$$\text{confidence} = \frac{p_{\max} - \frac{1}{K}}{1 - \frac{1}{K}}$$

例如当 $K=3$ 时即 $\frac{3 p_{\max} - 1}{2}$；当 $K=6$（本项目的 `task_type`）时即 $\frac{6 p_{\max} - 1}{5}$。由此可得出两条关键工程结论：

1. **固定类别数下 `confidence` 是 `probabilities` 的确定性折叠，不是独立证据**：
   - 只要类别数 $K$ 固定，知道 `probabilities[choice]` 就能唯一算出 `confidence`，反之亦然。`confidence` 仅衡量概率分布的“尖锐/集中程度”，并未引入任何额外的特征、不确定性估计或分布外（OOD）检测信号。
   - 因此，同时对 `probabilities[choice]` 和 `confidence` 设置门槛是冗余的；本项目仅将 `probability_threshold`（默认 `0.6`）作用于 `probabilities[choice]`（对应 $K=6$ 时的 `confidence = 0.52`），并用 `low_confidence` 故障用例回归验证门槛不误卡在 `confidence` 上。
2. **分类概率必须经本业务离线校准**：
   - `probabilities[choice]` 表示“当前输入文本属于某意图类别的后验概率”，**绝不等于**“廉价模型能把这道题答对的概率”。
   - 同属 `simple_qa` 或 `rewrite_summarize`，遇到多约束格式指令（如 IFEval 严格 JSON + 禁用词 + 字数卡控）时，廉价小模型仍可能频繁失手；而某些结构模板化的 `coding` 查询，中档甚至低档模型就能稳定通过。
   - 必须基于带真实答案断言的独立业务集（见 `eval/datasets/business_v1.jsonl`）与指令遵循集（`eval/datasets/ifeval_subset_v1.jsonl`），以“任务正确率 × 含分类费用在内的总成本”为准绳，校准 `task_tier_map`、复杂度阈值与回退概率阈值。

---

## 2. Anthropic 官方模型规格与定价调研

| 模型 ID | 输入单价（per MTok） | 输出单价（per MTok） | Prompt Cache 读取 | 上下文窗口 | 最大输出 Tokens | 来源与查询日期 | 许可证/条款 |
|---|---|---|---|---|---|---|---|
| `claude-sonnet-4-6` | `$3.00`（`3,000,000` micro-USD） | `$15.00`（`15,000,000` micro-USD） | `$0.30` / MTok | `1M` context beta（部分平台已扩展为标准可用） | `64K` max output（标准文档规格；部分平台/更新支持至 `128K`） | Anthropic 官方模型与定价文档（`docs.anthropic.com` / `platform.claude.com`），查询于 `2026-12-01` | Anthropic 商业 API 服务条款 |
| `claude-opus-4-6` | `$5.00`（`5,000,000` micro-USD） | `$25.00`（`25,000,000` micro-USD） | `$0.50` / MTok | `1M` context beta | `128K` max output | Anthropic 官方模型与定价文档（`docs.anthropic.com` / `platform.claude.com`），查询于 `2026-12-01` | Anthropic 商业 API 服务条款 |

**工程适配注意事项**：
- 本仓库 `config/models.yaml` 中 Anthropic 模型模板目前以注释保留且单价留空（`docs/unverified.md`）；启用真实 Anthropic 路由前，须填入上述单价，并注意本网关账本当前**未对 Prompt Caching 折扣建模**（按标准输入/输出单价记账，参见 `docs/unverified.md`）。
- 本项目 `internal/mockllm` 已同步扩展 `/v1/messages`（含 Anthropic 非流式 JSON 与 `message_start` / `content_block_start` / `ping` / `content_block_delta` / `content_block_stop` / `message_delta` / `message_stop` SSE 事件流），用于在零外部费用条件下验证 Anthropic 协议路径、usage 回报及凭据隔离。

---

## 3. 公开数据集与路由评测基准调研

| 名称 | 仓库/来源 | 查询日期 | 版本/形态 | 许可证 | 适用范围与局限性 |
|---|---|---|---|---|---|
| **Google IFEval** | `google-research/instruction_following_eval`（亦见 Hugging Face `google/IFEval`） | `2026-12-01` | 约 500 条英文可验证指令遵循样本，25 类确定性校验指令 | **Apache-2.0** | 极适合做**无外部裁判、零 LLM-as-a-judge 循环**的客观格式与约束合规率评测（词数、禁用词、严格 JSON、列表条数、大小写、标点、书名号、P.S. 等）；局限是只测指令格式遵循，不测语义事实正确性。 |
| **RouterBench** | `withmartian/routerbench`（Martian × UC Berkeley） | `2026-12-01` | 覆盖 MMLU、GSM8K、MBPP、MT-Bench 等多任务的多模型路由离线响应与成本-质量矩阵 | **Apache-2.0（数据集）+ MIT（代码）** | 提供“成本-质量帕累托前沿（AIQ/CPT）”与标准化多基线对比方法论；局限是其题型分布与模型池为学术通用基准，不能替代具体企业/业务场景（如工具调用、中文客服抽取、严格 JSON）的真实流量分布。 |
| **RouteLLM** | `lm-sys/RouteLLM`（LMSYS Org） | `2026-12-01` | 开源路由框架与评测套件（支持矩阵分解、相似度加权、BERT 分类器等强弱模型路由） | **Apache-2.0** | 提供强弱二元路由曲线（如 PGR / APGR 与阈值扫参）工程范式；局限是主要面向强/弱两档模型切换，未原生建模三档能力下限（`capability_floor`）、预留冻结上限（`W`）和企业每日额度降档。 |

**在本项目中的落地原则**：
- 本项目不直接把整套重型 Python 基准塞入 Go 仓库，而是借鉴 IFEval 约束格式自建了 60 条中英双语混合的 `eval/datasets/ifeval_subset_v1.jsonl`（标注 `source: "ifeval_inspired_curated"`）及 Go 原生零依赖确定性校验器 `internal/eval/ifeval.go`，避免出现“用 Jev 或 mock 规则给自己打分”的循环评测。
- 业务评测集 `eval/datasets/business_v1.jsonl`（150 条，标注 `source: "ai_assisted_curated"`，`dev=50` / `test=100`）全部附带客观答案断言与独立标注的 `complexity_gold`（0–4）及多标签 `acceptable_labels`。

---

## 4. 免费云托管平台可行性调研矩阵

调研日期：`2026-12-01`。目标部署对象为 `jev-routing`（Go + CGO `sqlite_static` 单二进制 + 嵌入式 SQLite `jev.db` / `config.db`，支持 SSE 流式转发与长连接）。

| 平台 | 免费额度与形态 | 流式 (SSE) 支持 | 持久化存储能力 | 核心硬限制与风险 | 对本项目的适用性结论 |
|---|---|---|---|---|---|
| **Hugging Face Spaces (Docker SDK)** | 免费 CPU Basic（2 vCPU / 16GB RAM） | **支持**（端口 `7860` 反向代理支持 SSE 流式响应） | 免费层无持久盘；`/data` 与容器盘均为**临时盘**，48 小时无访问休眠或容器重启即清空；持久化存储需付费（约 `$5/月` 起）或自行同步 Bucket/Dataset | 免费层重启即丢 SQLite 账本与 VK；反代有空闲超时；`Dockerfile` 需非 root UID `1000` 适配 | **不可直接作为免费持久化生产托管**；仅可作为配合外部对象存储快照同步的只读/演示入口 |
| **Render** | Free Web Service（750 小时/月）；Free Postgres（30 天过期） | 支持，但长连接在反代与冷启动下不稳定 | 免费 Web Service 无持久化本地磁盘；Free Postgres **30 天后到期删除** | **15 分钟无流量自动休眠**，下次请求冷启动延迟 `30–60s`，高概率导致网关健康检查与流式首包超时 | **不适合**（冷启动与无免费持久盘均破坏网关可用性与账本连续性） |
| **Railway** | 一次性试用额度（Trial）+ 极低月度小额补贴（约 `$1/月`） | 支持 | 支持持久化 Volume，但按容量与流量**持续计费** | 已无真正意义上的长期免费常驻后端额度，试用或微额补贴在持续运行下迅速耗尽 | **不满足零成本长期运行** |
| **Fly.io** | **已取消永久免费层**，全面转为按秒计费（Pay-as-you-go） | 支持（MicroVM，适合低延迟流式） | Fly Volumes（按 GB/月计费，停机仍计存储费） | 必须绑定信用卡，从第一分钟开始计费 | **不满足零成本要求** |
| **Koyeb** | 极受限的免费沙盒/无状态容器层 | 支持 HTTP/SSE | 免费层无原生持久化块存储，需外接第三方数据库（如 Neon/Upstash，同样受限于容量与休眠） | 账号通常要求**绑定信用卡或约 `$29` 预授权校验**防滥用；不适合本地 SQLite 架构 | **不适合**（无持久化本地盘且存在绑卡门槛） |
| **Oracle Cloud Always Free (OCI)** | ARM Ampere VM（常见配额 2–4 OCPU / 12–24GB RAM，视时期调整）+ 微型 AMD VM | **支持**（完整独立 Linux VM，可自由运行 Docker Compose） | 提供最高 **200 GB 免费持久化块存储（Block Volume）** | **1. 必须信用卡验证且账号风控严格；2. 热门区域长期“Out of Capacity”抢占不到 ARM 实例；3. 长期低利用率空闲实例存在被回收风险** | **唯一具备完整持久化 VM 条件的“免费”方案，但受制于区域抢占与账号审核，稳定性无 SLA 保障** |

### 4.1 免费云可行性的两条本质边界

1. **免费托管 ≠ 免费模型推理**：
   - 即使将 `jevgw` 免费托管在云端，网关本身不产生算力推理能力。所有经过网关的真实推理请求仍会产生 Anthropic（`$3/$15` 或 `$5/$25` per MTok）、OpenAI 及 Jev（`$0.042/MTok`）的真实账单，或需要用户通过 BYOK（自带密钥）承担上游推理成本。
2. **云网关无法直连用户本机 `localhost`**：
   - 将 `jevgw` 部署在公网云端后，云端容器内的 `127.0.0.1` 指向云容器自身，**无法访问用户本地电脑上运行的 `ollama`、`vLLM`、`LM Studio` 或本地 `mockllm`**。
   - 若要让云端网关调用用户本地模型，用户必须额外部署公网穿透隧道（如 Cloudflare Tunnel / FRP / ngrok 并配置 TLS），而本仓库安全策略默认阻断私有网段与回环出站（防 SSRF），因此本地模型最自然的部署形态仍是网关与本地模型同机运行。

### 4.2 最小云适配路径与主力部署建议

综合上述调研，**目前不存在“零信用卡门槛、不休眠、可长期持久化 SQLite、且无区域抢占风险”的纯零成本云托管方案**。因此建议采取双轨架构：

1. **主力方案：本地 Docker Compose（生产级零成本、完整持久化）**
   - 直接使用仓库根目录的 [`compose.yaml`](../../compose.yaml) 在本机或自有主机运行，SQLite 数据卷（`/data`）本地持久化，`127.0.0.1` 回环绑定天然契合企业内网/本机 BYOK 与本地模型，支持任意长度 SSE 流式转发与零漂移关机结算。
2. **最小云适配路径（若确需轻量演示或临时远程接入）**：
   - **目标环境**：Hugging Face Spaces（Docker SDK，端口 `7860`）或已成功开通的 OCI Always Free VM。
   - **配置剥离**：将 `config/jev.yaml` 与 `config/models.yaml` 作为**只读镜像配置**，全部 token 与上游凭证改为环境变量或运行时 BYOK 注入（绝不写入镜像）。
   - **状态同步（面向无持久盘免费层）**：利用 `jevctl backup`（`VACUUM INTO` 一致性快照）在启动时从 S3 兼容对象存储（如 Cloudflare R2 免费层 10GB）或 Hugging Face Bucket/Dataset 拉取最近快照，运行中定时及收到 `SIGTERM` 优雅退出时上传快照。
   - **架构边界声明**：由于 SQLite 为单机单写者模型（`store.Store` 持单连接写池与文件锁），该最小云适配路径**仅限单实例运行**，不可直接开启多副本水平扩展。
