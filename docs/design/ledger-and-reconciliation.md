# 账本、结算与对账

代码：`internal/ledger`、`internal/pricing`、`internal/reconcile`、`internal/store`；网关侧的证据与结算触发见 `internal/gateway`。

## 1. 数据模型

| 表 | 作用 | 约束 |
|---|---|---|
| `budget_accounts` | grant 账户（`grant:<id>`）与可选的部门账户（`dept:<id>`）：`limit`、`held`、`settled`、`excess` | CHECK：`settled − excess + held ≤ limit` |
| `reservations` | 每个准入请求一行（id = `jev_request_id`），保存价格快照、批准的链、部门快照、W 与状态 | 条件状态迁移 |
| `attempts` | 每次实际调用一行（发出前登记），终态 `reported` / `none_definitive` / `ambiguous` | 主键 `(reservation_id, attempt_no)` |
| `ledger_entries` | 只追加的分录：`hold`、`release`、`settle`、`overrun`、`provisional`、`adjust` | `idem_key` 唯一；UPDATE / DELETE 由触发器拒绝；`adjust` 必须带 reason 与对账项 |
| `reconciliation_items` | `usage_unknown`、`cost_mismatch`、`evidence_mismatch` | open → resolved（accepted / adjusted / late_usage / settled） |

金额单位：账户与分录用整数 micro-USD；计算过程用 Pico（1e-12 美元）精确累加，预留向上取整，实际费用每个请求只四舍五入一次，临时结算按 attempt 向上取整。

## 2. 准入（KTD5）

- W 覆盖整条已批准链的最坏成本（最贵 attempt 的输入加输出上限，加上其余 attempt 的输入与有限的尾部输出）。账本会按价格快照重新计算下限，拒绝低于下限的 W。
- 准入条件对路径上每个有上限的账户成立：`settled + held + W ≤ limit`。不扣回 excess，因此一旦记录了超支，就阻止后续准入，直到重新有余量。
- 候选按顺序尝试，第一个放得下的被选中；选中非期望档位时追踪中 `budget_downgrade=true`。这里的期望档位是网关传给账本的生效档位：触发能力下限时为下限档位（`routing-and-jev.md` §6），所以被能力下限提升的请求不会被标为降档。
- 部门上限（可选）：配置 `departments[].budget_limit_micro_usd` 后启动时创建或更新部门账户；它只约束创建之后准入的请求。新上限低于已用额度时按已用额度钳制并告警。
- 每个 grant 的在途请求数受 `policy.max_in_flight_per_grant` 限制（默认 16），超出返回 429 且不预留。
- 并发：所有写事务经单一写连接以 `BEGIN IMMEDIATE` 串行执行，准入结果等价于某个串行顺序（AE5：30 个并发请求恰好准入 10 个，provider 恰好收到 10 次调用）。

## 3. 结算（KTD6 终态矩阵）

| attempt 证据 | usage_state |
|---|---|
| Attempt Guard / governance 拦截、发出前失败、内容之前 provider 返回错误且无计费 | `none_definitive` |
| 成功并带 usage；错误上带非估算的 BilledUsage | `reported` |
| 断连（499）、请求发出后超时、内容之后的中途错误、流结束无 usage、usage 带估算标记 | `ambiguous` |

- 全部 `none_definitive` → `released`（释放 W，费用 0）。
- 无 `ambiguous` 且有 `reported` → `settled`：释放 W，写各 attempt 的 `settle`，实际合计超过 W 时写 `overrun`（excess）。
- 存在 `ambiguous` → `usage_unknown`：W 保持冻结，每个 ambiguous attempt 打开一个对账项；reported 的费用先记在 attempt 行上。
- 幂等：只有处于 `held` 的预留会被结算；分录幂等键 `res:<id>:a<n>:settle:<账户>` 等保证重复触发（post hook、流式兜底定时器、响应头钩子、关闭时的 Drain）只生效一次。

## 4. 对账（U12）

对账器周期运行（`reconcile.sweep_interval`，也可 `POST /jev/api/v1/reconciliation/run` 或 `jevctl reconcile run` 手动触发）：

1. **周期清扫**：`held` 超过阈值 `max(provider 超时, 流空闲超时, 最长流时长) + 宽限期` 且 manager 中没有心跳的预留，按启动清扫的规则判定。
2. **宽限期后的未知 usage**（默认 10 分钟）：查询 Bifrost 日志。只采纳同时满足以下条件的行：request id（主 attempt 为 `jev_request_id`，fallback 为 `parent_request_id` 加序号）、`virtual_key_id` 等于该 grant 的 VK、`metadata.jev_request_id` 相等、模型相同、时间在 attempt 窗口内。不满足的行记录 `evidence_mismatch` 并忽略。
3. 只有 `status=success` 且带 usage 的匹配行算 provider 回报的 usage（内容日志关闭时 Bifrost 会丢失估算标记，错误或取消行的 usage 可能是估算）。找到则按实际结算（`usage_unknown → settled`）或写迟到调整（`provisional → reconciled`）。
4. 找不到则**临时结算**（`usage_unknown → provisional`）：reported 部分按实际；每个 ambiguous attempt 计 `min(剩余预留, 输入 + 输出(已交付估算 + tail))`，`tail = min(有效输出上限 − 已交付估算, tail_allowance)`；没有已交付估算（崩溃）时取整个剩余预留。剩余预留释放，对账项保持 open。
5. **迟到 usage**：临时结算之后才查到实际 usage 时，写带符号的 `adjust`（`late_usage`，actor `system:reconciler`），金额 = 实际 − 临时；正向调整超出上限的部分记为 excess。
6. **成本一致性**：逐 attempt 比较账本费用与 Bifrost 日志费用，差额超过 1 micro-USD 时打开 `cost_mismatch`，绝不自动调整。
7. **人工处理**（企业 AI 管理员 / 平台管理员）：接受，或调整（带符号金额、原因必填、引用对账项，单次调整金额有上限、相加溢出时拒绝）；Key 的持有人不能调整自己的费用；调整后不得为负。v0.3 起调整记在请求准入当天的额度账户上。

这样既不是“只收输入”（包含已交付输出与尾部余量），也不是“无条件释放”（宽限期内全额冻结，之后按估算扣留，崩溃且无证据时取全额）。

## 5. 启动清扫（KTD23）

进程刚启动时 manager 为空，所有 `held` 预留都来自上一个进程，在监听之前立即判定：

- 没有任何 attempt 行 → `released`，并打开复核项（`swept_no_attempts`）；宽限期后查 Bifrost 日志，发现成功调用则补记 attempt 并按实际以 `adjust` 计费（`released → reconciled`），否则接受释放。
- 有 attempt 行 → `usage_unknown`，缺少证据的 attempt 原因为 `crash_no_evidence`，宽限期后按整个预留临时结算（偏保守，由运维调整更正）。

同一阶段还会把已过有效期的 grant 标为 `expired` 并排入停用 VK 的 outbox。

## 6. 漂移校验

`jevctl ledger verify`（零漂移时退出码 0）在一个只读快照内检查：

1. 每个账户的 held / settled / excess 等于其分录增量之和；
2. 每个账户的 held 等于所有未结预留（`held`、`usage_unknown`）在该账户上的 W 之和；
3. 每个账户满足 `settled − excess + held ≤ limit`；
4. `settled` 预留的 settle 分录之和等于其 settled_micros 与 reported attempt 的费用之和，overrun 等于超出部分；`provisional` / `reconciled` 的计费分录之和等于 settled_micros；`held` / `released` / `usage_unknown` 没有任何计费分录。

## 7. 备份与恢复

- **在线备份**：`bin/jevctl backup -db .devenv/run/jev.db [-out PATH]` 以只读连接执行 `VACUUM INTO`，得到一致快照（jevgw 运行中也可以执行），文件权限 0600，并对快照做 `integrity_check`。默认写到 `.devenv/run/backups/jev-<UTC 时间>.db`。
- **迁移前快照**：已有数据的库在应用新迁移之前自动生成 `<db>.pre-v<NNNN>-<UTC 时间>.bak`。
- **恢复步骤**：
  1. `scripts/dev/down.sh` 停止 jevgw；
  2. 保留当前文件以备取证，然后用备份替换 `.devenv/run/jev.db`，并删除旧的 `jev.db-wal` 与 `jev.db-shm`；
  3. `bin/jevctl migrate status` 确认 schema 版本，`bin/jevctl ledger verify` 确认零漂移；
  4. `scripts/dev/up.sh` 启动（启动清扫会处理备份时刻仍在途的预留）。
- **恢复后的人工补记**：备份时刻之后发生的请求不在恢复后的账本中，而 Bifrost 日志仍有记录。需要按时间范围与 VK 查询 Bifrost 日志，对照缺失的请求逐笔补记（经对账调整）；备份之后签发的 VK 仍存在于 Bifrost 中但 jev.db 里没有对应 grant，需要在 Bifrost 控制台（break-glass）停用名为 `jev-grant-<id>` 的这些 VK，并在审计中登记。这一流程没有自动化。
