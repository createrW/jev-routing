# 启动文档

有两种运行方式：用 Docker（第 0 节），或者用本机隔离环境（第 1 节起，目前只支持 macOS Apple Silicon）。改代码、跑测试和评测用后者。

## 0. 用 Docker 运行

```bash
docker compose up -d --build                # 构建镜像并启动；首次构建需要几分钟
docker compose exec jevgw jev-e2e           # 在容器内跑 L1 闭环（与 scripts/dev/e2e.sh 是同一个脚本）
docker compose exec jevgw jev-token alice   # 取某个人员的登录 token
docker compose logs -f jevgw                # 看日志
docker compose down                         # 停止；加 -v 同时删除数据卷
```

- 镜像是单容器：入口脚本（`docker/entrypoint.sh`）先在容器内的回环地址上启动 mock provider，再以网关进程替换自身。为什么不拆成两个容器见 `docs/design/architecture-and-tradeoffs.md` 的 D13。
- 状态全部在数据卷 `jev-data`（容器内 `/data`）：`jev.db`、Bifrost 数据目录、`secrets.env`（与 `up.sh` 用同一个脚本生成，权限 0600）。
- 端口只发布到宿主机的 `127.0.0.1`，默认 8080，用环境变量 `JEV_PORT` 改。容器以非 root 用户（uid 10001）运行。容器里的网关监听全部网卡，所以日志里有一条明文 HTTP 的警告，这是预期的；不要把发布地址改成对外的。
- 用自己的配置：把 `config/jev.example.yaml` 复制为 `config/jev.yaml`，再取消 `compose.yaml` 里那一行挂载的注释。接真实 provider 时设置 `OPENAI_API_KEY` 并把 `JEV_START_MOCKLLM` 设为 `0`。
- 运维命令在容器里运行，数据库路径是 `/data/jev.db`，例如 `docker compose exec jevgw jevctl ledger verify -db /data/jev.db`。
- 容器里不支持 dev 模式与评测（dev 模式只允许监听回环地址），镜像里也没有 Bifrost 自带的控制台。
- 停止时 compose 给网关 30 秒（`stop_grace_period`），与它自己的关闭预算一致，见 `docs/design/architecture-and-tradeoffs.md` 第 5 节。不用 compose、直接 `docker run` 时没有这个设置，Docker 默认只等 10 秒，需要自己加 `--stop-timeout 30`，同时用 `-p 127.0.0.1:8080:8080` 把端口只发布到回环地址。
- 入口脚本对配置文件的选择：设置了 `JEV_CONFIG` 就用它，文件不存在则报错退出；没有设置时用 `/app/config/jev.yaml`，这个位置没有文件才用镜像里的示例配置。挂载的源文件在宿主机上不存在时 Docker 会在挂载点建一个目录，入口脚本同样报错退出。
- Docker 路径的验收脚本是 `scripts/dev/docker-e2e.sh`。本机没有可用的 Docker 守护进程时，可以用 `scripts/devenv/docker-env.sh` 在 `.devenv/` 里起一个专用的 colima 实例。

## 1. 准备隔离环境

所有工具链都装在项目内的 `.devenv/`（已 gitignore），不会写入全局环境。

```bash
scripts/devenv/bootstrap.sh   # 下载并校验固定版本的 Node、Go 与 Python（Python 只供 spec-first 审查脚本使用），安装 spec-first
scripts/devenv/doctor.sh      # 检查所有工具都解析到 .devenv 内
```

之后的命令要么先 `source scripts/devenv/activate.sh`，要么用 `scripts/devenv/run.sh <命令>` 包裹。

## 2. 构建与测试

```bash
scripts/dev/build-bifrost-ui.sh   # 可选：在隔离环境内从固定 commit 构建 Bifrost 控制台并嵌入（需要联网）
scripts/dev/build.sh              # 构建 cmd/ 下的全部二进制到 bin/
scripts/dev/test.sh               # go vet + go test -race + 不带 race 的集成测试
```

首次构建需要联网下载 Go 模块（缓存位于 `.devenv/gopath`）。没有构建控制台时，jevgw 会输出警告，且 `/` 返回 404（嵌入目录中只有 `PLACEHOLDER.md`，没有占位页面）。
`test.sh` 分两遍：固定版本的上游在 `-race` 下有两处已知数据竞争（见 `docs/unverified.md`），因此嵌入式 Bifrost 的集成测试只在第二遍运行。

## 3. 启动本地 MVP

```bash
scripts/dev/up.sh     # 构建、生成 .devenv/run/secrets.env（0600）、启动 mockllm 与 jevgw，等待健康检查
scripts/dev/e2e.sh    # L1 闭环演示与门禁
scripts/dev/down.sh   # 停止（--purge 另外删除 jev.db、Bifrost app-dir 与日志）
```

- 运行时状态全部位于 `.devenv/run/`：`jev.db`、`bifrost/`（Bifrost app-dir）、`secrets.env`、日志与 pid 文件。
- 运行时配置默认读 `config/jev.yaml`，不存在时用 `config/jev.example.yaml`；模型与价格在 `config/models.yaml`。
- `secrets.env` 只追加缺失的条目：Bifrost admin 用户名与密码、encryption key、每个 principal 的 `JEV_TOKEN_<ID>`。脚本从不打印这些值；需要 token 时自己从文件中读取。
- dev 模式：`JEV_DEV_MODE=1 scripts/dev/up.sh`。只有 dev 模式下 `x-jev-strategy` 与 `x-jev-mock-fault` 请求头生效，并且强制监听回环地址。
- 真实 OpenAI：在启动前设置 `OPENAI_API_KEY`，`openai/gpt-4o-mini` 才会启用（单价需先核对，见 `docs/unverified.md`）。
- 真实 Jev：把配置中的 `jev.mode` 改为 `real`，设置 `JEV_TYPESAFE_API_KEY`，并同时设置 `jev.send_content: true`（示例配置默认为 `false`）。二者缺一不可，否则只输出一条 Warn，auto 请求静默走静态规则（`route_source=static_fallback`）。开启后会把最后一条 user 消息（截断后）发送给外部 Jev 服务，请先确认数据外发合规。

## 4. 手工走一遍闭环

```bash
BASE=http://127.0.0.1:8080
tok() { grep "^JEV_TOKEN_$1=" .devenv/run/secrets.env | cut -d= -f2-; }

# alice（工程师）申请
curl -s -X POST $BASE/jev/api/v1/applications -H "Authorization: Bearer $(tok ALICE)" -H 'Content-Type: application/json' \
  -d '{"models":["mockllm/cheap-mini","mockllm/std-plus"],"budget_micros":2000000,"validity_seconds":86400,"reason":"内部问答"}'

# bob（同部门经理）批准：机器人立即签发受限 VK
curl -s -X POST $BASE/jev/api/v1/applications/<application_id>/approve -H "Authorization: Bearer $(tok BOB)" -d '{}'

# alice 领取 Key（只能一次）
curl -s -X POST $BASE/jev/api/v1/grants/<grant_id>/reveal -H "Authorization: Bearer $(tok ALICE)"

# 调用；响应头 x-jev-request-id 用于追踪
curl -si $BASE/v1/chat/completions -H "Authorization: Bearer <key>" -H 'Content-Type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"你好"}]}'
curl -s $BASE/jev/api/v1/requests/<x-jev-request-id> -H "Authorization: Bearer $(tok ALICE)"

# olivia（运维）撤销；frank（财务）看部门成本
curl -s -X POST $BASE/jev/api/v1/grants/<grant_id>/revoke -H "Authorization: Bearer $(tok OLIVIA)" -d '{"reason":"项目结束"}'
curl -s $BASE/jev/api/v1/costs/departments -H "Authorization: Bearer $(tok FRANK)"

# 账本零漂移校验
bin/jevctl ledger verify -db .devenv/run/jev.db
```

接口细节：推理接口见 `docs/api/inference.md`，控制面见 `api/openapi.yaml`。

## 5. 控制台

打开 http://127.0.0.1:8080/jev/ ，输入某个 principal 的 token（`.devenv/run/secrets.env` 中 `JEV_TOKEN_<ID>` 的值）。登录的是谁，看到的就是谁的页面和数据范围：

| 角色 | 页面（第一项是登录后的首页） | 数据范围 |
|---|---|---|
| 工程师（alice、carol） | 我的 Key、我的申请、我的请求 | 只有自己的 |
| 部门经理（bob、dan） | 待审批、本部门请求、我的申请、我的 Key | 本部门的；“我的申请”“我的 Key”两页列出的也是本部门全部成员的 |
| 运维（olivia） | 请求追踪、对账、Key 管理、审计 | 全部部门 |
| 财务（frank） | 部门成本 | 各部门的汇总；看不到申请、Key 和单个请求 |
| 管理员（root） | 请求追踪、对账、Key 管理、审计、部门成本 | 全部部门；不参与审批，也不能申请 |

每个角色的页面截图见 [README 的“控制台”一节](../README.md#控制台)。

请求详情展示路由来源与原因、Jev 分类与免责说明、候选与排除原因、目标与实际模型、fallback、attempts、耗时、费用与结算状态。

## 6. 评测与完整端到端

```bash
scripts/dev/eval.sh       # 以 dev 模式重启，运行四种策略，生成 eval/out/report.md，最后停止服务
scripts/dev/e2e-full.sh   # 闭环 + 断连对账 + 控制台 + 评测 + 账本校验，最后停止服务
```

评测报告顶部固定声明：mock provider 结果，只证明工程行为，不代表回答质量。

## 7. 运维命令

```bash
bin/jevctl ledger verify -db .devenv/run/jev.db     # 零漂移时退出码 0
bin/jevctl backup -db .devenv/run/jev.db            # VACUUM INTO 一致快照，默认写到 .devenv/run/backups/
bin/jevctl migrate status -db .devenv/run/jev.db    # 已应用与内置的迁移
set -a; source .devenv/run/secrets.env; set +a
bin/jevctl reconcile run -as olivia                 # 立即执行一轮清扫与对账
```

恢复备份的步骤与注意事项见 `docs/design/ledger-and-reconciliation.md` §7。
