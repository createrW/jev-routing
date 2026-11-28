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

- 本项目自身的代码与文档以 MIT 许可证发布，全文见仓库根目录的 `LICENSE`。下面几条说的是第三方部分，它们不在这份许可的范围内。
- 直接存放在仓库里的第三方文件只有 `.claude/` 目录（spec-first 生成的工作流文件，MIT）。它的版权声明与许可证文本收在仓库根目录的 `THIRD_PARTY_NOTICES.md` 里。
- Bifrost 使用 Apache License 2.0（许可证文件里的版权声明是 `Copyright 2025 H3 Labs Inc.`）。分发包含 Bifrost 的二进制（jevgw 嵌入了 Bifrost 代码；运行过 `scripts/dev/build-bifrost-ui.sh` 的构建还会嵌入构建出的 UI，默认构建与 Docker 镜像不含 UI）时，需要随附 Apache-2.0 许可证文本，保留上游的版权与归属声明。上游没有 NOTICE 文件；它的第三方归属写在其仓库根目录的 `THIRD_PARTY_NOTICES.md` 里，分发时一并附带。
- 其他 Go 依赖的许可证以各模块为准。v0.2.1 时按构建目标列出了 `jevgw` 链接的全部模块（`go list -deps`），逐个读了模块根目录下的许可证文件，按正文识别类型。macOS arm64 本机构建链接 228 个 Go 模块，与 `go version -m bin/jevgw` 列出的依赖一致；linux/arm64 构建（Docker 镜像验证过的平台）是 229 个，多一个 `github.com/prometheus/procfs`；linux/amd64 构建是 232 个，再多 `github.com/bytedance/sonic/loader`、`github.com/cloudwego/base64x` 与 `github.com/twitchyliquid64/golang-asm`。三个目标的结论相同：
  - 没有 GPL、LGPL 或 AGPL。
  - 3 个模块全部或部分使用 MPL-2.0：`github.com/hashicorp/go-version`、`github.com/philippgille/chromem-go`，以及 `github.com/cyphar/filepath-securejoin`（按文件分别适用 BSD-3-Clause 与 MPL-2.0，不是二选一）。三者在 `go.mod` 里都是间接依赖。
  - 其余模块是 Apache-2.0、MIT、BSD（两条款或三条款）或 ISC，个别模块的许可证文件里同时含有其中几种。例如 `mattn/go-sqlite3` 为 MIT，它内嵌的 SQLite 属于公有领域。
  - macOS 构建里有 12 个模块带有 NOTICE 文件，分发二进制时需要随附：`aws/aws-sdk-go-v2`、`aws/smithy-go`、`go-openapi` 的 `jsonpointer`、`jsonreference` 与 `runtime`、`prometheus` 的 `client_golang`、`client_model` 与 `common`、`skeema/knownhosts`、`go.yaml.in/yaml/v3`、`gopkg.in/yaml.v3`、`google.golang.org/grpc`。Linux 构建里有 13 个，多出来的是 `prometheus/procfs`，分发镜像时也要带上。
  - 这是按许可证正文的关键句做的一次扫描，不是法律意见，也没有核对各模块源文件头部的声明。Linux 的两份清单来自 `go list -deps`，没有在 Linux 上实际编译后再从二进制里核对。依赖升级后数字会变。
- Bifrost UI 的 npm 依赖以上游 `ui/package-lock.json` 为准，本项目没有扫描过它们的许可证。构建出的 UI 产物里只带了字体的 `OFL.txt`，其他 npm 依赖的许可证文本不会随产物一起分发。Docker 镜像不包含这份 UI。
- 本项目自身的代码不是从上游源码复制来的，与上游的衔接都通过它导出的包与接口完成；个别地方刻意与上游保持一致（例如模型数据表的字段名、关闭时释放资源的顺序、识别凭证的请求头），代码里各有注释说明。这一条没有做过逐行比对。对上游的事实性描述引用了固定 commit 中的文件位置，便于复核。
- 正式分发前需要生成完整的依赖许可证清单（本期未做，见 `docs/unverified.md`）。
