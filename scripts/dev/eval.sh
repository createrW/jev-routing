#!/usr/bin/env bash
# 四策略对比评测（U15、KTD16）：以 dev 模式重启 jevgw，经完整网关运行 eval/dataset.jsonl，
# 生成 eval/out/report.md、report.json 与 observations.json，最后 jevctl ledger verify 并停止服务。
# 结果只证明工程行为（mock provider），不代表回答质量。
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
cd "$JEV_ROOT"

"$JEV_ROOT/scripts/dev/down.sh"
JEV_DEV_MODE=1 "$JEV_ROOT/scripts/dev/up.sh"
trap '"$JEV_ROOT/scripts/dev/down.sh"' EXIT

status=0
(
  set -a
  # shellcheck disable=SC1091
  source "$JEV_RUN/secrets.env"
  set +a
  "$JEV_BIN/jevctl" eval -dataset eval/dataset.jsonl -out eval/out "$@"
) || status=$?

log "jevctl ledger verify"
"$JEV_BIN/jevctl" ledger verify -db "$JEV_RUN/jev.db" || status=1
if [[ $status -ne 0 ]]; then
  log "evaluation finished with failures (exit $status); see eval/out/report.md"
  exit "$status"
fi
log "report: eval/out/report.md（服务已停止；需要时重新运行 scripts/dev/up.sh）"
