# 威胁模型

范围：本地单机 MVP（`127.0.0.1`），一个 jevgw 进程嵌入固定版本的 Bifrost，外加 mockllm。部署到本机之外（多用户、公网、TLS）不在本期范围内，相关前提在 §6 列出。

## 1. 资产

| 资产 | 位置 | 保护方式 |
|---|---|---|
| provider 主密钥（如 OpenAI key） | 环境变量，Bifrost 配置只写引用 | 员工永远拿不到；VK 只能用注册表中的模型 |
| VK 明文 | Bifrost `config.db`（实测未见明文形态，配置 encryption key 后加密存储） | jev.db 只存 id、12 位前缀与 SHA-256；所有者查看时实时从 Bifrost 读取并与哈希比对，明文不落库、不进幂等存储（v0.3 起可反复查看，见 §3） |
| 预算与账本 | jev.db | 原子准入、条件状态迁移、只追加分录（触发器拒绝改写）、`jevctl ledger verify` |
| prompt 与输出内容 | 不落盘 | Bifrost `disable_content_logging=true`；追踪只存元数据 |
| Bifrost admin 凭证、encryption key | `.devenv/run/secrets.env`（0600），进程环境 | 随机生成；脚本不打印；机器人程序化持有 |
| principal token | 同上 | ≥ 32 字符随机值；jevgw 内存只存 SHA-256，恒定时间比较 |
| 审计 | jev.db `audit_log` | 只追加；不含 Key 明文、哈希、prompt 或 admin 凭证 |
| 智能助手的问题文字 | jev.db `support_messages` | 入库前按凭证特征去敏并截断到 500 字；只给本人与 AI 管理员看；按 `support.message_retention_days`（默认 90 天）清理 |
| 每日额度与审批记录 | jev.db 日账户、覆盖记录、`approval_requests` / `approval_steps` | 额度在原子准入里校验；审批状态带条件更新；生效与决定同事务；全部写审计 |

## 2. 参与者与信任边界

| 参与者 | 信任 | 能做什么 |
|---|---|---|
| 员工 / 团队负责人 / 部门负责人 / 企业管理层 / 企业 AI 管理员 / 开发人员 / 财务 / 平台管理员 | 按角色矩阵 | 见 `internal/controlplane/roles.go` 与 `docs/design/roles-quota-approvals.md`：路由声明角色、默认拒绝，再按本人 / 本团队 / 本部门 / 全部限定范围；三级审批（不能审批自己）；Key 分配、停用、对账与审计（AI 管理员、平台管理员）；开发者看板与路由细节（开发人员、平台管理员）；成本（财务、平台管理员） |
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
| Key 泄露 | VK 受模型范围、有效期与持有人每日额度约束，Bifrost 一侧另有按天重置的预算熔断；撤销立即生效（准入事务内重查），VK 经 outbox 停用并由漂移清扫兜底；撤销默认 Key 后立即换发新的；AI 管理员可以停用某人的全部 Key | 泄露期间在当天额度内的消费已经发生 |
| 反复查看扩大 Key 的暴露面（v0.3） | 只允许所有者；每次实时读取、与哈希比对、写审计 `grant.reveal`；每人每分钟最多 10 次（429 带 `Retry-After`，被限频的拒绝每人每分钟只记一条审计）；控制台在路由切换与登录失效时关闭所有对话框；响应 `no-store`；控制台只在对话框里显示，关闭即清空；“我的 AI”向所有者展示最近的查看时间与近 7 天的次数 | **登录令牌泄漏等于 Key 泄漏**：控制台令牌是不过期的静态令牌，拿到令牌的人可以取出该员工的 Key。本版显式接受这一残余风险，检测手段是查看记录与审计；令牌过期、轮换与 SSO 留到后续版本 |
| 绕过或超出每日额度 | 日账户进入原子准入，与授权账户、部门账户在同一事务里判断；默认 Key 与申请所得 Key 的授权账户不设上限，因此额度没有关闭开关；临时提额必须走审批，单人每天的增加额合计有上限（提交与生效各校验一次） | provider 回报超出预留时记为 excess，当天额度被占满后阻止后续准入，但这一笔已经发生 |
| 审批越权、自批与重复生效 | 路由层只允许三类审批人；决定时校验角色与范围匹配当前步骤、且不是申请人；状态更新带“当前步骤”条件，重复或并发的决定只有一次生效（其余 409）；最后一级通过与生效在同一事务 | 配置里的负责人就是审批人，配置错误（例如把员工配成 `team_lead`）会直接扩大审批权；没有代理审批与超时上报 |
| 越权读取他人数据 | 处理函数按数据范围过滤，看不到的一律 404；追踪的路由细节与 Bifrost 日志链接在服务端按角色裁剪（`traces_filter_test.go` 逐角色断言字段集合） | — |
| 智能助手输入里的个人信息（v0.3） | 只保存员工在问答框里输入的文字；入库前去掉疑似凭证并截断；只给本人与 AI 管理员看；保留期后自动删除；回答不调用大模型、不外发任何内容；每人每分钟最多提问 20 次 | 去敏只识别凭证类特征，不识别姓名、手机号等个人信息；员工自己输入的个人信息会在保留期内留在库里 |
| 开发者看板泄露部署信息（v0.3） | 只给开发人员与平台管理员；路径显示为相对路径，provider 地址只到 `scheme://host:port`，凭据只显示“是否已配置”；只读、缓存 5 秒、受重查询并发上限约束 | 看板展示监听地址、表行数与配置开关，开发人员这个角色本身需要被信任 |
| 资源耗尽 | 重查询（成本、用量、异常、审计、看板）共享并发上限（默认 4 个、10 秒超时，排不上 503 带 `Retry-After`）；每个 Key 的在途上限在调用 Jev 之前占位；查看 Key 与提问按人限频 | 认证失败只记日志、不限流 |
| 多个进程同时写同一个库 | 单实例文件锁：同一个数据库只允许一个 jevgw 进程打开 | — |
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
- 把 principal token 换成 SSO / OIDC，并为控制台引入有过期与轮换的会话管理与 CSRF 防护（v0.3 的 Key 可以反复查看，令牌的生命周期直接决定 Key 的暴露面）；
- 把 secrets 从环境变量换到密钥管理服务；
- 评估 Bifrost 控制台是否应对外暴露（建议只在内网或通过跳板访问）；
- 多实例时账本需要换成支持并发写入的数据库，并重新设计准入的串行化。
