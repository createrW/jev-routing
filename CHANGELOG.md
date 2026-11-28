# Changelog

- 记录格式：`- v版本号 YYYY-MM-DD HH:MM:SS 作者: 变更摘要 [(user-visible)]`
- 说明：
  - `v版本号` 使用本次变更对应的发布版本
  - 日期时间必须使用 `YYYY-MM-DD HH:MM:SS`
  - `作者` 填写提交人或变更责任人
  - `变更摘要` 使用中文，简明说明本次改动
  - 用户可感知的变更在末尾追加 `(user-visible)`

- v1.16.0 2026-11-27 01:10:35 zy: 使用 spec-first 初始化项目
- v0.1.0 2026-11-27 05:52:16 zy (Claude Code): 建立项目隔离环境 .devenv，所有安装、构建与运行都在其中进行
- v0.1.0 2026-11-27 05:52:16 zy (Claude Code): 嵌入 Bifrost transports/v2.6.0（commit 172617bb）作为底座，生成确定的安全配置并实测钩子语义
- v0.1.0 2026-11-27 05:52:16 zy (Claude Code): 新增申请、审批、机器人签发受限 Key、一次性领取、撤销与部门成本的业务闭环 (user-visible)
- v0.1.0 2026-11-27 05:52:16 zy (Claude Code): 新增原子预留与 attempt 级结算账本、对账器（临时结算、迟到 usage、费用一致性）与 jevctl ledger verify (user-visible)
- v0.1.0 2026-11-27 05:52:16 zy (Claude Code): 新增 fixed / static / Jev 路由与 Jev 适配器（real / mock、熔断、并发上限、外发控制），永不升到期望档位之上 (user-visible)
- v0.1.0 2026-11-27 05:52:16 zy (Claude Code): 新增控制面 API（/jev/api/v1，含通用 Idempotency-Key）与零构建控制台 /jev/ (user-visible)
- v0.1.0 2026-11-27 05:52:16 zy (Claude Code): 新增部门预算上限与每 Key 在途上限、draining 与有序关闭、崩溃后启动清扫 (user-visible)
- v0.1.0 2026-11-27 05:52:16 zy (Claude Code): 新增四策略评测、jevctl backup / migrate status / reconcile run 与 dev 脚本（up、down、e2e、demo、eval、e2e-full） (user-visible)
- v0.1.0 2026-11-27 05:52:16 zy (Claude Code): 新增启动文档、设计取舍、账本与路由设计、威胁模型、贡献边界、API 文档与未验证项清单
- v0.1.0 2026-11-27 06:29:28 zy (Claude Code): 修复独立代码审查确认的问题：冻结中的对账项不可接受且审计与调整同事务、幂等键回写与崩溃接管、流式 fallback 的兜底结算、对账批次与成本检查游标、熔断器半开探测、Jev 外发标记、领取拒绝审计、漂移清扫分页、非回环监听、控制台登录与领取对话框、评测校验与 dev 脚本 (user-visible)
- v0.1.0 2026-11-27 11:56:49 zy (Claude Code): 隔离环境加入固定版本、sha256 校验的 Python（仅供 spec-first 审查脚本使用），scripts/devenv 注释改为中文
- v0.1.0 2026-11-27 11:56:49 zy (Claude Code): 修复正式代码审查确认的问题：model 字符串长度上限、Key 哈希统一为 store.KeyHash、finalize 失败后退避重试与心跳过期后由清扫器接管、已结算或已释放预留经人工调整后转为 reconciled、控制台焦点环对比度、列表加载乱序与重载后焦点保持 (user-visible)
- v0.1.0 2026-11-27 12:39:35 zy (Claude Code): 新增能力下限：auto 路由下期望档位及以下没有可服务的模型时，升到 Key 范围内可服务的最低档位，预算不足仍不升档；请求追踪、控制台与评测报告记录升档原因，可用 policy.capability_floor 关闭 (user-visible)
- v0.1.0 2026-11-27 13:52:44 zy (Claude Code): 修复集成测试偶发的 10 分钟超时：嵌入网关的关闭受调用方期限约束，不再被未发送请求的空连接卡死；记录生产模式关闭可能被空连接卡住的已知限制
- v0.1.1 2026-11-27 14:32:30 zy (Claude Code): 控制台请求详情在“高于能力下限档位”分组里恢复显示每个模型的排除详情 (user-visible)
- v0.1.1 2026-11-27 15:07:31 zy (Claude Code): jevgw 的关闭有了上限：收到信号后断开从未发送请求的空连接；在途请求最多等 20 秒，之后在 5 秒内结算、关闭账本并以非零码退出；再次发送信号立即走这条兜底路径；down.sh 的强杀等待改为 30 秒 (user-visible)
- v0.1.2 2026-11-27 16:20:44 zy (Claude Code): 重写 README：项目简介、目录、快速开始、安装（环境要求与配置）、用法（示例输出、控制台截图、命令行参数、常用配置项）、贡献指南与许可证说明；新增架构图与 docs/img 下的控制台截图，排版参考了 10 个同类高星项目 (user-visible)
- v0.2.0 2026-11-27 17:54:48 zy (Claude Code): 新增 Docker 运行方式：Dockerfile、compose.yaml 与容器入口脚本；docker compose up 即可启动，容器内 jev-e2e 跑同一个闭环脚本，jev-token 取登录 token；README 的快速开始与环境要求改为 Docker 为主，本机隔离环境保留给开发、测试与评测 (user-visible)
