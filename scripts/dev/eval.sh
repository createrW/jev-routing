#!/usr/bin/env bash
# 四策略对比评测（U15、KTD16）：以 dev 模式重启 jevgw，经完整网关运行 eval/dataset.jsonl，
# 生成 eval/out/report.md、report.json 与 observations.json，最后 jevctl ledger verify 并停止服务。
# 结果只证明工程行为（mock provider），不代表回答质量。
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
cd "$JEV_ROOT"

"$JEV_ROOT/scripts/dev/down.sh"
JEV_DEV_MODE=1 "$JEV_ROOT/scripts/dev/up.sh"
# macOS 自带的 bash 3.2 有个坑：设置了 EXIT trap 时，set -u 触发的“unbound variable”会让脚本以 0 退出，
# trap 里看到的 $? 也是 0。因此只在最后一步把完成标记置 1，trap 发现没完成就以非零退出，失败不会被当成通过。
EVAL_DONE=0
trap 'rc=$?; "$JEV_ROOT/scripts/dev/down.sh"; [[ "$EVAL_DONE" == 1 ]] || exit $((rc == 0 ? 1 : rc))' EXIT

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
EVAL_DONE=1
log "report: eval/out/report.md（服务已停止；需要时重新运行 scripts/dev/up.sh）"
