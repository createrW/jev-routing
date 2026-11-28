#!/usr/bin/env bash
# 闭环演示：默认 Key 自动开通 → 查看 → 调用 → 追踪 → 今日额度 → 一级 / 两级提额审批 → 智能助手转人工 →
# 撤销与换发 → 部门成本 → 账本校验。与 L1 门禁 e2e.sh 是同一条流程（只打印 Key 前缀，从不打印 token 或明文）。
# 需要先运行 scripts/dev/up.sh。
exec "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/e2e.sh" "$@"
