# 威胁模型

范围：本地单机 MVP（`127.0.0.1`），一个 jevgw 进程嵌入固定版本的 Bifrost，外加 mockllm。部署到本机之外（多用户、公网、TLS）不在本期范围内，相关前提在 §6 列出。

## 1. 资产

| 资产 | 位置 | 保护方式 |
|---|---|---|
| provider 主密钥（如 OpenAI key） | 环境变量，Bifrost 配置只写引用 | 员工永远拿不到；VK 只能用注册表中的模型 |
| VK 明文 | Bifrost `config.db`（实测未见明文形态，配置 encryption key 后加密存储） | jev.db 只存 id、12 位前缀与 SHA-256；明文只在领取时实时读取并展示一次 |
| 预算与账本 | jev.db | 原子准入、条件状态迁移、只追加分录（触发器拒绝改写）、`jevctl ledger verify` |
| prompt 与输出内容 | 不落盘 | Bifrost `disable_content_logging=true`；追踪只存元数据 |
| Bifrost admin 凭证、encryption key | `.devenv/run/secrets.env`（0600），进程环境 | 随机生成；脚本不打印；机器人程序化持有 |
| principal token | 同上 | ≥ 32 字符随机值；jevgw 内存只存 SHA-256，恒定时间比较 |
| 审计 | jev.db `audit_log` | 只追加；不含 Key 明文、哈希、prompt 或 admin 凭证 |

## 2. 参与者与信任边界

| 参与者 | 信任 | 能做什么 |
|---|---|---|
| 工程师 / 经理 / 运维 / 财务 / 管理员 | 按角色矩阵 | 见 `internal/controlplane/roles.go`：申请、同部门审批（不能审批自己）、撤销与对账（ops / admin）、成本（finance / admin） |
| 机器人 | 内部服务身份，不对外登录 | 经 admin REST 管理 VK 与 team |
| Bifrost 管理员（break-glass） | 完全信任 | 能读取所有 VK、改动治理配置，操作在 Bifrost OSS 中不可归因，需人工登记审计 |
| 持有某个 VK 的调用方 | 不信任 | 只能在该 grant 的范围、预算、有效期内调用 chat completions |
| 本机浏览器中的任意网页 | 不信任 | 可能尝试 DNS 重绑定、跨站请求 |
| Jev 服务商 | 部分信任 | `jev.mode=real` 时接收最后一条 user 消息的截断文本 |
| provider | 部分信任 | 接收完整请求内容（这是调用本身的前提） |

信任边界：进程边界（jevgw ↔ mockllm / provider / Jev）、回环网络、同源（`/jev` 控制台与 Bifrost 控制台、admin API 共用 `127.0.0.1:8080`）。

## 3. 威胁与缓解

| 威胁 | 缓解 | 残余风险 |
|---|---|---|
| 绕过账本直接调用模型 | Gate 只放行 `POST /v1/chat/completions`；Attempt Guard 拒绝任何没有准入记录、或不在批准链上的 LLM 调用（并禁止 fallback）；`allow_direct_keys=false`；除 `x-bf-vk` 外的 `x-bf-*` 头一律 400 | 依赖固定版本的钩子顺序（U4 实测）；升级底座需重跑探针 |
| 超支 | 原子准入（W 为最坏成本）；fallback 不比主模型贵；Bifrost 预算熔断值 2 × 上限 + $1 作第二道防线；每 grant 在途上限 | provider 回报超出 W 时记为 excess 并阻止后续准入，但该笔已经发生 |
| Key 泄露 | VK 受模型范围、有效期与预算熔断约束；撤销立即生效（准入事务内重查），VK 经 outbox 停用并由漂移清扫兜底；领取只展示一次 | 泄露期间在范围内的消费需对账处理 |
| 控制面越权 | 集中角色矩阵；跨部门或不存在的资源统一 404；非经理在查找资源之前就 403；审批人不能是申请人；调整者不能是申请人 | 没有 SSO；token 泄露等同该身份 |
| DNS 重绑定 | 最外层 Host 头白名单覆盖 Bifrost UI、admin API 与 `/jev` | — |
| 跨站请求 | 控制面用 bearer token（非 Cookie），`/jev` 额外要求严格同源（含预检） | Bifrost 控制台自身的会话与 CSRF 防护属于上游 |
| 控制台 XSS | 所有 API 字符串只作为文本节点渲染；禁止 `innerHTML` 等（静态扫描测试）；CSP `default-src 'self'; script-src 'self'; frame-ancestors 'none'`；token 只放 sessionStorage | 与 Bifrost 控制台同源：上游 UI 若有 XSS 等同 admin 失陷（接受的残余风险） |
| 伪造请求 id 与链路 | 服务端生成 `jev_request_id` 并覆盖 Bifrost request id；`baggage` 头置空；客户端 `x-request-id` 不被信任 | — |
| 内容泄露到日志或库 | 内容日志关闭；追踪只存元数据；实测 9 个秘密值在日志与 jev.db 中零出现、prompt 不在任何库中 | Bifrost 日志行仍保留 token 数与费用（设计如此） |
| 向 Jev 外发敏感内容 | 必须同时有 API key 与 `send_content=true`；只发最后一条 user 消息并截断；带附件、超大或命中凭证特征的不发送；https + 主机白名单；不跟随重定向、不用环境代理 | 模式匹配无法识别所有敏感信息；启用即意味着信任 Jev 的数据处理条款（未审阅，见 `docs/unverified.md`） |
| dev 能力被滥用 | dev 模式只来自环境变量并强制回环监听；非 dev 模式下任何 `x-jev-*` 头 400，评测申请 400 | — |
| 崩溃导致漏记 | attempt 在发出前持久化；启动清扫与对账器按 KTD6 处理；崩溃且无证据时按整个预留临时结算 | 偏保守，需运维调整 |
| 供应链 | Bifrost 固定 commit 与 go.sum；控制台零依赖；Bifrost UI 在隔离环境内从固定 commit 构建 | 上游已知数据竞争（`docs/unverified.md`） |

## 4. Bifrost 管理员（break-glass）

Bifrost 控制台与 admin API 使用 `secrets.env` 中的 admin 凭证。该身份可以读取所有 VK 明文、修改或删除 VK、改动 provider 配置；在 Bifrost OSS 中这些操作不可归因。约定：

- 日常排障使用 `/jev` 控制台；只有在控制台无法解决时才登录 Bifrost 控制台。
- 每次使用都在审计中人工登记（目前没有专用接口，需记录在运维工单中）。
- 漂移清扫会把已撤销或已过期 grant 的 VK 重新停用；不会自动恢复被管理员停用的 active grant 的 VK，只告警并写审计。

## 5. 运行时安全自检

jevgw 每次启动检查 Bifrost 的安全关键配置（`enforce_auth_on_inference`、`disable_content_logging`、`allow_direct_keys`、`allow_per_request_content_storage_override`、`allow_per_request_raw_override`），与期望不符时非 dev 模式拒绝启动。

## 6. 部署到本机之外的前提（本期不做）

- 在 jevgw 前终止 TLS，并把对外主机名加入 Host 白名单。当前以非回环地址启动时 jevgw 只打印明文 HTTP 警告、不阻止启动；只绑定具体地址时该地址自动加入 Host 与 Origin 白名单；
- 把 principal token 换成 SSO / OIDC，并为控制台引入会话管理与 CSRF 防护；
- 把 secrets 从环境变量换到密钥管理服务；
- 评估 Bifrost 控制台是否应对外暴露（建议只在内网或通过跳板访问）；
- 多实例时账本需要换成支持并发写入的数据库，并重新设计准入的串行化。
