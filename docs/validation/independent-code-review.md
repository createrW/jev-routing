# 独立只读 Code Review 报告（Worker D · Neon）

- **审查对象**：git 范围 `f14d3d2..75cb8e1`（分支 `feat/jev-gateway-mvp`）
- **审查执行方**：`Independent Security Reviewer` subagent（`Model: "flash"`，严格只读）
- **审查时间**：`2026-12-01`

---

### 一、确认存在的问题（按严重程度分级）

#### [High] 1. `ai_admin` 可通过 `/admin/principals/{id}/issue-token` 与 `revoke-token` 越权接管平台管理员等高权限账号（垂直提权与跨用户凭据盗用）
- **位置**：`internal/controlplane/server.go:167-168`、`internal/controlplane/roles.go:76-82, 130`、`internal/controlplane/tokens_admin.go:19-111, 119-231`
- **代码依据**：`server.go:167-168` 将两路由赋权给 `opsRoles`（含 `roleAIAdmin` 与 `roleAdmin`），`issuePrincipalToken` 仅校验 `principals.active == 1`，未校验目标人员角色；且 `revoke_previous: false` 时可在不吊销原主 token 下返回明文 `token`。
- **修复要求**：收紧或按目标角色隔离，严禁 `ai_admin` 对 `admin`/`developer`/`finance`/`executive`/`ai_admin` 签发或吊销 token（或将两路由直接收紧为仅 `roleAdmin`）。

#### [High] 2. `scripts/dev/real-verify.sh` 解析新建连接 ID 的 JSON 路径错误（必败）且 `--budget-usd` 预算门禁未实际生效
- **位置**：`scripts/dev/real-verify.sh:91-97, 118, 125-158`（对比 `internal/controlplane/connections.go:40`）
- **代码依据**：`createConnection` 返回 `{"connection": view}`，但脚本读取 `.id` 导致 `"undefined"`；未对参数做 JSON 安全序列化，也未根据 `--budget-usd` 对实耗费用设限校验。

#### [Medium] 3. `reconcile.syncTrace` 将 `usage_unknown` / 未定价预留的 `cost_micros` 覆写为 `0` 且不更新 `cost_unknown`
- **位置**：`internal/reconcile/reconciler.go:684-690`、`internal/ledger/reconcile.go:148-151`、`internal/byok/gateway.go:562-575, 918-930`、`web/console/format.js:18-23`
- **代码依据**：`syncTrace` 直接执行 `cost_micros = (SELECT settled_micros FROM reservations WHERE id = ?)` 且未维护 `cost_unknown`，会在 `usage_unknown` 或未定价临时结算后使 `cost_micros=0, cost_unknown=0`，前端误渲染为 `$0.00`。

#### [Medium] 4. `internal/bench/eng_bench.go` 的并发流式取消检查吞掉账本/数据库校验错误且未校验实际取消数（假绿风险）
- **位置**：`internal/bench/eng_bench.go:519-541, 558, 569-574, 592`
- **代码依据**：`heldAfter, _ = ...` 与 `if d, err := gw.VerifyDrifts(ctx); err == nil` 静默忽略错误，且 `Passed` 未校验 `CancelledCount == n`。

#### [Medium] 5. `scripts/dev/byok-demo.sh` 对 `trace.cost_unknown` 校验失败时仅打日志未失败退出
- **位置**：`scripts/dev/byok-demo.sh:219, 224-226`

#### [Medium] 6. 无部门角色（如 `finance`）及带 `?mine=1` 的管理角色无法查看本人 BYOK 请求追踪（Playground 报 403）
- **位置**：`internal/controlplane/roles.go:145-168`、`internal/controlplane/traces.go:138-145, 230-234`

#### [Low] 7. 其余细节与防御加固项
- `scripts/dev/backup-restore-drill.sh:9, 175-177`：注释声明校验 `0600` 权限但未实测权限位。
- `internal/byok/crypto.go:123-139`：5~8 字符短密钥掩码仅遮蔽 1~4 位，建议 `<= 8` 时统一 `"••••"`。
- `internal/app/app.go:193-195, 232-246`：`Reconciler` 仅传 `a.Plugin.Manager().Active`，建议一并检查 `a.Byok` 在途请求。
- `web/console/views/connections.js:334, 397`：自部署前端表单要求必填 key，而服务端允许无鉴权本地端点空 secret。

---

### 二、已核验通过项

1. **鉴权与多租户隔离**：无客户端 `owner_id`/`X-User-ID` 信任、`gateway_token_revocations` 先行检查、BYOK 连接及取消严格按 `principal_id` 隔离、`ambiguous_model` 强制 `<connection_id>/<model>`、attempt 级重查。
2. **密钥安全与 SSRF**：`JEV_BYOK_MASTER_KEY` / HKDF-SHA256、AES-256-GCM 每次随机 12B nonce + AAD 绑定、`internal/ssrf` IP 黑名单 + 禁止重定向 + 禁用代理 + 解析后直连字面量 IP、`grant.reveal` 写审计 fail-closed、`.dockerignore` 密文隔离。
3. **并发、SSE、账本与对账**：已输出/取消/状态不明绝不盲目重试、`ResolveAttempt` 整单 `AllocateRounded`、对账 FIFO 轮转 + 清扫游标扫尽、429/408 释放幂等键。
4. **控制台 DOM 与 SSE 取消**：纯 DOM 零 `innerHTML`、密码框提交/取消后清空、`AbortController` + `POST /requests/{id}/cancel` 双路径。
5. **评测防假绿与 CI**：`internal/eval` 拒绝空转与失真、`fixed_self_hosted` 标 `unknown`、多种子分轮独立报告 `p99`、`.github/workflows/ci.yml` 剥离外部真实 API key。

---

### 三、审查结论与总控闭环计划

- 审查结论：**需先修再集成**。
- 总控处置：已逐条核实上述全部 6 项 High/Medium 缺陷及第 7 项中安全相关加固项（`backup-restore-drill.sh` 权限校验、`MaskSecret` 短密钥掩码、`app.go` BYOK 在途协同与 `connections.js` 空密钥可选），并即刻在源码中修复、补充回归测试与重跑验证。
