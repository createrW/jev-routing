# jevrouting

企业 LLM API 凭证、预算与 Jev 智能路由平台的本地 MVP。

- 底座：[maximhq/bifrost](https://github.com/maximhq/bifrost) `transports/v2.6.0`（commit `172617bb045c6f43d697843c115e64f0155ed143`），以 Go 依赖方式嵌入，不修改上游。
- 计划：`docs/plans/2026-11-27-001-feat-enterprise-llm-gateway-jev-routing-plan.md`
- 选型依据：`docs/research/2026-11-27-gateway-base-pov.md`

所有安装、构建与运行都在项目隔离环境 `.devenv/` 内进行。

## 快速开始

```bash
scripts/devenv/bootstrap.sh   # 一次性：准备隔离的 Go / Node / Python 工具链
scripts/dev/up.sh             # 构建并启动 mockllm + jevgw（http://127.0.0.1:8080）
scripts/dev/e2e.sh            # 闭环：申请 → 审批 → 机器人签发受限 Key → 调用 → 追踪 → 撤销 → 部门成本 → 账本校验
scripts/dev/down.sh           # 停止
scripts/dev/test.sh           # 全部测试（Go 两遍 + 控制台 Node 测试）
scripts/dev/eval.sh           # 四策略对比评测 → eval/out/report.md（mock 结果只证明工程行为）
scripts/dev/e2e-full.sh       # 完整端到端：闭环 + 断连对账 + 控制台 + 评测 + 账本校验
```

控制台：启动后打开 http://127.0.0.1:8080/jev/ ，用 `.devenv/run/secrets.env` 中某个 `JEV_TOKEN_<ID>` 的值登录。

详见 [启动文档](docs/getting-started.md)。

## 文档

| 文档 | 内容 |
|---|---|
| `docs/getting-started.md` | 隔离环境、构建、启动、控制台、手工闭环、运维命令 |
| `docs/design/architecture-and-tradeoffs.md` | 架构、两条主线与关键设计取舍 |
| `docs/design/ledger-and-reconciliation.md` | 准入、结算、对账、漂移校验、备份与恢复 |
| `docs/design/routing-and-jev.md` | 路由决策、静态规则、Jev 语义与外发控制、四策略评测结果、待决事项 |
| `docs/design/threat-model.md` | 威胁模型与信任边界 |
| `docs/contribution-boundary.md` | 上游与我们的边界、使用的接缝、可回馈上游的改进、许可证 |
| `docs/api/inference.md` | 推理接口：鉴权、规范化、路由与准入、响应头、错误码、结算语义 |
| `api/openapi.yaml` | 控制面 API（/jev/api/v1） |
| `docs/validation/console-walkthrough.md` | 控制台走查记录 |
| `docs/dev/bifrost-hook-semantics.md` | 实测的 Bifrost 钩子语义（插件设计的依据） |
| `docs/dev/mockllm.md` | mock provider 与故障注入标记 |
| `docs/unverified.md` | 未验证项与当前阶段的已知限制 |

## 组件

| 组件 | 位置 |
|---|---|
| jevgw（嵌入 Bifrost 的网关进程） | `cmd/jevgw`、`internal/app`、`internal/bifrostboot` |
| 网关插件：Gate、Attempt Guard、证据与结算、追踪 | `internal/gateway` |
| 账本：原子预留、attempt 级结算、只追加分录、漂移校验 | `internal/ledger`、`internal/pricing`、`internal/store` |
| 路由：策略、Jev 适配器（real / mock）、静态规则 | `internal/router`、`internal/jev`、`internal/policy` |
| 机器人（受限服务账号）与 Bifrost admin 客户端 | `internal/robot`、`internal/bifrostadmin` |
| 控制面 API 与控制台 | `internal/controlplane`、`web/console` |
| 对账器 | `internal/reconcile` |
| 评测 | `internal/eval`、`eval/dataset.jsonl` |
| mock provider | `cmd/mockllm`、`internal/mockllm` |
| 运维命令行 | `cmd/jevctl` |
