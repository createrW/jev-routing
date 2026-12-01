# 每用户 BYOK 模型路由网关架构设计（v0.4）

本文档说明 Jev Routing v0.4 的 BYOK（Bring Your Own Key）多租户隔离架构、端到端请求流转时序以及账本预留与对账状态机。

## 1. 核心隔离与安全边界

1. **身份与凭据隔离**：
   - 每个 `principal` 通过各自独立的 Bearer Token 鉴权访问控制面（`/jev/api/v1/*`）与推理接口（`/v1/chat/completions`），服务端内存中仅保存 Token 的 SHA-256 哈希，支持撤销与动态签发轮换。
   - 用户通过控制台 `#/me/connections` 提交的第三方 API Key 只通过密码框写入，服务端以 AEAD 加密并绑定 AAD（`principal_id + connection_id + kind`）持久化至 `user_connections` 表；接口与列表仅返回 `secret_masked` 掩码，永不回显明文。
2. **同名模型与多租户隔离**：
   - 不同用户配置同名模型（例如同为 `shared-model`）时，以 `<connection_id>/<model>` 唯一标识；查询、编辑、启停及在线调用均严格按 `principal_id` 作用域过滤，跨用户访问返回 `404`。
   - BYOK 内部绑定 grant（`kind='byok'`）使用用户自有上游凭据，不扣减企业共享每日额度或部门预算，仅受自身连接状态与账本状态机约束。
3. **出站 SSRF 防护与外发控制**：
   - 自部署连接（第一版仅支持 `openai_chat_completions`）与官方端点在入库与出站阶段均校验协议与目标地址，默认阻断私有网段与回环地址（仅允许管理员在 `security.allowed_private_cidrs` 显式放行的受控网段），云元数据地址（`169.254.0.0/16` 等）永久禁止，并在建连阶段绑定已校验 IP 防止 DNS 重绑定。
   - Jev 路由器在 `jev.mode=real` 时仅在满足授权与敏感内容预过滤条件下外发最后一条 `user` 消息；未配置单价的连接在账本中标记 `cost_unknown=1`（`pricing_known=0`），记录 token 用量且费用显示为“成本未知”，绝不填 `$0`。

## 2. 系统组件与 BYOK 隔离边界

```mermaid
flowchart LR
  User["用户浏览器（控制台 #/me/connections 与 #/me/playground）"]
  Client["API 客户端（Bearer Token / OpenAI SDK）"]

  subgraph GW["jevgw 单进程网关（127.0.0.1:8080）"]
    HostGuard["Host 头白名单与同源 CSP 包装层"]
    CP["控制面 /jev/api/v1（连接管理 / 用量 / 追踪 / 主动取消）"]
    Console["静态控制台 web/console（零构建纯文本 DOM）"]
    Gate["Gate 与 Attempt Guard 插件（鉴权 / 路由 / 预留 / 结算）"]
    BYOK["BYOK 引擎（AEAD 加解密 / 按连接隔离路由）"]
    JevClient["Jev 意图路由器（mock 规则 / real 分类外发）"]
    SSRF["SSRF 校验与 DNS 绑定出站传输"]
    Ledger["SQLite 单写账本（jev.db WAL + user_connections）"]
    Reconciler["后台对账器与启动清扫器"]
  end

  Anthropic["Anthropic 官方 API（anthropic_messages）"]
  SelfHosted["自部署推理端点（openai_chat_completions）"]
  JevAPI["TypeSafe Jev 分类服务（仅 real 模式）"]

  User -->|"同源 HTTPS 或回环 HTTP"| HostGuard
  Client -->|"POST /v1/chat/completions"| HostGuard
  HostGuard --> Console
  HostGuard --> CP
  HostGuard --> Gate
  CP -->|"加密写入与掩码读取"| Ledger
  Gate -->|"校验 Token 与查询连接"| BYOK
  BYOK -->|"读取密文凭据"| Ledger
  Gate -->|"auto 路由分类"| JevClient
  JevClient -->|"jev.mode=real 且通过预过滤"| JevAPI
  Gate -->|"原子写事务预留与结算"| Ledger
  Gate -->|"转发上游请求"| SSRF
  SSRF -->|"仅允许安全公网端点"| Anthropic
  SSRF -->|"校验白名单后放行"| SelfHosted
  Reconciler -->|"巡检未知 usage 与对账"| Ledger
```

## 3. 请求鉴权、路由、账本预留与 SSE 取消全流程

```mermaid
sequenceDiagram
  autonumber
  actor U as 用户（Playground / 客户端）
  participant G as Gate 与路由器
  participant J as Jev 路由器
  participant L as SQLite 账本
  participant S as SSRF 校验与加密器
  participant Up as 上游模型（Anthropic / 自部署）
  participant CP as 控制面 /requests/{id}/cancel

  U->>G: POST /v1/chat/completions（Bearer Token + model=auto 或 connection_id/model + stream=true）
  G->>G: 生成服务端 jev_request_id，校验 Token 哈希与撤销状态
  alt 显式指定 connection_id/model
    G->>L: 校验连接归属 principal_id 且 status=active
  else auto 自动路由
    G->>J: 评估最后一条 user 消息（mock 或 real）
    J-->>G: 返回任务类型、复杂度与期望档位（失败回退静态规则）
    G->>L: 筛选本人已启用且 allow_auto=1 的连接候选
  end
  G->>L: 原子预留（写入 reservations=held，记录 pricing_known）
  G->>S: 解密选中连接的 api_key 并校验目标主机与解析 IP
  S->>Up: 发起上游推理请求（带关联 ctx）
  G-->>U: 立即返回响应头 X-Jev-Request-Id 与 SSE 流
  loop 逐帧接收 SSE
    Up-->>G: SSE chunk（delta content）
    G-->>U: 转发 data: {...}
  end
  alt 用户点击“取消请求”
    U--xG: AbortController.abort() 中断 HTTP 响应流
    U->>CP: POST /jev/api/v1/requests/{id}/cancel
    CP->>G: 触发请求级 cancel() 取消上游 ctx
    G--xUp: 立即关闭上游连接，释放并发槽位
    G->>L: 按已收到的证据结算或标记 usage_unknown
  else 正常结束
    Up-->>G: 返回终帧 usage 与 data: [DONE]
    G->>L: 结算（known 则算费，pricing_known=0 则标 cost_unknown=1）
  end
  U->>CP: GET /jev/api/v1/requests/{id} 查询明细与分阶段耗时
```

## 4. 预留与对账状态机

```mermaid
stateDiagram-v2
  [*] --> held: 准入事务预留成功（recording W 与 pricing_known）
  held --> settled: 全部有效 attempt 回报 usage（无 ambiguous）
  held --> released: 准入前拦截或上游输出前失败（确定未计费）
  held --> usage_unknown: 客户端取消、断连、超时、流中途出错或流结束缺 usage
  held --> released: 启动清扫发现无任何 attempt 记录（开立复核项）
  held --> usage_unknown: 启动清扫发现已有 attempt 但缺证据（crash_no_evidence）
  usage_unknown --> settled: 对账宽限期内补齐确定 usage
  usage_unknown --> provisional: 超过宽限期仍缺 usage（按已交付估算与尾部余量临时结算）
  provisional --> reconciled: 迟到 usage 到账自动调整或运维人工接受/调整
  released --> reconciled: 复核发现遗漏成功调用并补记调整
  settled --> [*]: 终态（若 pricing_known=0 则保持 cost_unknown=1）
  reconciled --> [*]: 终态（零漂移可由 jevctl ledger verify 验证）
```

> 说明：当连接未配置单价（`pricing_known=0`）时，上述状态流转照常完成，`attempts.pricing_known=0` 与 `request_traces.cost_unknown=1` 保证控制台与汇总接口将其明确展示为“成本未知（未配置单价）”，不写入伪造的 `$0` 成本。
