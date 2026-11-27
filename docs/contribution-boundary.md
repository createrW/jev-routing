# 贡献边界

## 1. 上游部分（固定版本，未修改）

| 组件 | 版本 | 用法 |
|---|---|---|
| maximhq/bifrost transports | `transports/v2.6.0`（commit `172617bb045c6f43d697843c115e64f0155ed143`） | Go 模块依赖：HTTP 服务、插件机制、governance、日志、provider 适配器 |
| maximhq/bifrost core / framework / plugins | core v1.16.0、framework v1.13.0 等（见 `go.mod`） | 同上（传递依赖） |
| Bifrost 控制台 UI | 同一 commit 的 `ui/` | `scripts/dev/build-bifrost-ui.sh` 在隔离环境内构建后嵌入（删除了 `ui/app/enterprise` 目录，其余不改） |

我们没有 fork 或修改上游源码；所有改动都通过上游公开的扩展点完成。

## 2. 我们的代码

| 范围 | 位置 |
|---|---|
| 进程装配与生命周期 | `cmd/jevgw`、`internal/app` |
| 嵌入 Bifrost 与配置生成 | `internal/bifrostboot`、`internal/bifrostui` |
| 网关插件（Gate、Attempt Guard、证据、结算、追踪、响应头） | `internal/gateway` |
| 账本与计价 | `internal/ledger`、`internal/pricing`、`internal/store`（迁移、审计） |
| 路由与 Jev | `internal/router`、`internal/policy`、`internal/jev`、`internal/models` |
| 机器人与 admin 客户端 | `internal/robot`、`internal/bifrostadmin` |
| 对账 | `internal/reconcile` |
| 控制面与控制台 | `internal/controlplane`、`web/console`、`api/openapi.yaml` |
| mock provider | `cmd/mockllm`、`internal/mockllm` |
| 评测与运维命令行 | `internal/eval`、`cmd/jevctl`、`eval/dataset.jsonl` |
| 配置、脚本与文档 | `config/`、`scripts/`、`docs/` |

## 3. 使用的上游接缝

- 进程内嵌入：`server.NewBifrostHTTPServer`、`Bootstrap`、`SyncLoadedPlugin`、`handlers.ServerRootHandler`。
- 插件钩子：`HTTPTransportPreHook`、`PreLLMHook`、`PostLLMHook`、`HTTPTransportPostHook`、`HTTPTransportResponseHeadersHook`；上下文键（request id、fallback 序号、额外请求头、dimensions、流结束标记）。
- `config.json`（`source_of_truth: config.json`，不含 governance 段，使机器人创建的 VK 跨重启保留）与本地 datasheet（`file://`）。
- admin REST：`/api/governance/teams`、`/api/governance/virtual-keys`（Basic 认证）。
- 日志 API：`/api/logs?request_id=…`、`parent_request_id=…`。

## 4. 可回馈上游的候选改进

| 改进 | 动机 |
|---|---|
| 可预留的预算钩子（准入时原子预留、结算时按 attempt 结清） | governance 预算是事后累计，无法防止并发超支 |
| 插件注册路由的接口 | 目前 `/jev` 只能靠包装根 handler 分流 |
| 持久化的计费幂等（request / attempt 级） | 重复结算防护目前只能放在插件之外 |
| 插件可删除请求头 | 现在只能设置不能删除，只好拒绝携带控制头的请求 |
| 内容隐藏的日志行保留 usage 的估算标记 | 否则对账无法区分 provider 回报与估算 |
| 两处数据竞争修复 | 见 `docs/unverified.md`（流式 `PopulateRoutingInfo` 与 governance `postHookWorker`；关闭时 fasthttp `RequestCtx.Done`） |
| OpenAI 适配器把 `max_completion_tokens < 16` 抬到 16 的行为文档化或可配置 | 影响输出上限与预留计算 |

## 5. 许可证与署名

- Bifrost 使用 Apache License 2.0。分发包含 Bifrost 的二进制（jevgw 嵌入了 Bifrost 代码与构建出的 UI）时，需要随附 Apache-2.0 许可证文本，保留上游的版权与归属声明；上游若提供 NOTICE 文件，需一并附带。
- 其他 Go 依赖的许可证以 `go.mod` 中的模块为准（例如 `mattn/go-sqlite3` 为 MIT，它内嵌的 SQLite 属于公有领域）；Bifrost UI 的 npm 依赖以上游 `ui/package-lock.json` 为准。
- 本项目自身的代码没有引入上游源码片段；对上游的事实性描述引用了固定 commit 中的文件位置，便于复核。
- 正式分发前需要生成依赖许可证清单（本期未做，见 `docs/unverified.md`）。
