#!/usr/bin/env bash
# 闭环演示：申请 → 批准 → 领取 → 调用 → 追踪 → 撤销 → 被拒 → 部门成本 → 账本校验。
# 与 L1 门禁 e2e.sh 是同一条流程（只打印 Key 前缀，从不打印 token 或明文）。需要先运行 scripts/dev/up.sh。
exec "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/e2e.sh" "$@"
