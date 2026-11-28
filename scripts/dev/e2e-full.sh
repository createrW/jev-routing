#!/usr/bin/env bash
# 完整 e2e：以 dev 模式和较短的对账宽限期、清扫周期启动，依次运行
#   1) L1 闭环（e2e.sh）；
#   2) 断连后的未知 usage → 宽限期后临时结算（对账；用 carol 的默认 Key，不影响 alice 的额度）；
#   3) 控制台关键页面与资源可访问、带严格 CSP；
#   4) 四策略评测（违规必须为 0）；
#   5) jevctl ledger verify 零漂移。
# 结束时停止服务。token 与 Key 只写入 0600 的临时请求头文件。
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
cd "$JEV_ROOT"

PORT="${JEV_PORT:-8080}"
BASE="http://127.0.0.1:$PORT"
CFG="$JEV_RUN/jev.e2e-full.yaml"
base_cfg=config/jev.example.yaml
[[ -f config/jev.yaml ]] && base_cfg=config/jev.yaml
sed -e 's/grace_period: 10m/grace_period: 3s/' -e 's/sweep_interval: 1m/sweep_interval: 1s/' "$base_cfg" >"$CFG"

"$JEV_ROOT/scripts/dev/down.sh"
JEV_DEV_MODE=1 JEV_CONFIG="$CFG" "$JEV_ROOT/scripts/dev/up.sh"
# macOS 自带的 bash 3.2 有个坑：设置了 EXIT trap 时，set -u 触发的“unbound variable”会让脚本以 0 退出，
# trap 里看到的 $? 也是 0。因此只在最后一步把完成标记置 1，trap 发现没完成就以非零退出，失败不会被当成通过。
FULL_DONE=0
trap 'rc=$?; "$JEV_ROOT/scripts/dev/down.sh"; [[ "$FULL_DONE" == 1 ]] || exit $((rc == 0 ? 1 : rc))' EXIT

fail() { log "FAIL: $*"; exit 1; }

log "== 1/5 L1 闭环"
"$JEV_ROOT/scripts/dev/e2e.sh" || fail "L1 loop"

umask 077
TMP="$(mktemp -d "$JEV_RUN/e2e-full.XXXXXX")"
trap 'rc=$?; rm -rf "$TMP"; "$JEV_ROOT/scripts/dev/down.sh"; [[ "$FULL_DONE" == 1 ]] || exit $((rc == 0 ? 1 : rc))' EXIT
hdr() { printf 'Authorization: Bearer %s\n' "$(grep "^$1=" "$JEV_RUN/secrets.env" | cut -d= -f2-)" >"$TMP/h-$2"; }
hdr JEV_TOKEN_CAROL carol
api() {
  local args=(-sS --noproxy '*' -o "$TMP/body" -w '%{http_code}' -X "$2" -H @"$TMP/h-$1")
  if [[ $# -ge 4 ]]; then args+=(-H 'Content-Type: application/json' --data "$4"); fi
  curl "${args[@]}" "$BASE/jev/api/v1$3"
}
jget() {
  node -e 'let v=JSON.parse(require("fs").readFileSync(0,"utf8"));for(const k of process.argv[1].split(".")){if(k!=="")v=v==null?undefined:v[k]}if(v===undefined||v===null)process.exit(3);console.log(typeof v==="object"?JSON.stringify(v):String(v))' "$1" <"$TMP/body"
}

log "== 2/5 断连后的对账"
GRANT=""
for _ in $(seq 1 60); do
  if [[ "$(api carol GET /me/keys)" == 200 ]]; then
    i=0
    while kind="$(jget "items.$i.kind")"; do
      if [[ "$kind" == default && "$(jget "items.$i.effective_status")" == active ]]; then GRANT="$(jget "items.$i.id")"; break; fi
      i=$((i + 1))
    done
  fi
  [[ -n "$GRANT" ]] && break
  sleep 0.5
done
[[ -n "$GRANT" ]] || fail "carol has no active default key"
[[ "$(api carol POST "/grants/$GRANT/reveal")" == 200 ]] || fail "reveal"
printf 'Authorization: Bearer %s\n' "$(jget key)" >"$TMP/h-key"
: >"$TMP/body"
curl -sS --noproxy '*' -N --max-time 2 -D "$TMP/hdr" -o /dev/null -H @"$TMP/h-key" -H 'Content-Type: application/json' \
  --data '{"model":"mockllm/cheap-mini","stream":true,"messages":[{"role":"user","content":"[[mock:tokens=8]][[mock:hang]] e2e-full 断连"}]}' \
  "$BASE/v1/chat/completions" 2>/dev/null || true
REQ="$(grep -i '^x-jev-request-id:' "$TMP/hdr" | head -n1 | cut -d' ' -f2 | tr -d '\r')"
[[ -n "$REQ" ]] || fail "no request id for the disconnected stream"
state=""
for _ in $(seq 1 60); do
  if [[ "$(api carol GET "/requests/$REQ")" == 200 ]]; then
    state="$(jget reservation.state 2>/dev/null || true)"
    [[ "$state" == provisional ]] && break
  fi
  sleep 0.5
done
[[ "$state" == provisional ]] || fail "disconnected request $REQ not provisionally settled (state ${state:-none})"
charged="$(jget reservation.settled_micros)"
reserve="$(jget reservation.reserve_micros)"
(( charged > 0 && charged <= reserve )) || fail "provisional charge $charged outside (0, $reserve]"
log "    $REQ: usage 未知 → 临时结算 ${charged}µ\$（预留 ${reserve}µ\$）"

log "== 3/5 控制台"
code=$(curl -sS --noproxy '*' -D "$TMP/chdr" -o "$TMP/index.html" -w '%{http_code}' "$BASE/jev/")
[[ "$code" == 200 ]] || fail "console index HTTP $code"
grep -qi "^content-security-policy:.*script-src 'self'" "$TMP/chdr" || fail "console CSP missing"
grep -q '/jev/assets/app.js' "$TMP/index.html" || fail "console index does not load app.js"
for asset in app.js styles.css views/my-ai.js views/my-requests.js views/approvals.js views/team-usage.js views/admin-keys.js \
  views/anomalies.js views/support.js views/support-admin.js views/dev-overview.js views/request-detail.js views/reconciliation.js; do
  code=$(curl -sS --noproxy '*' -o /dev/null -w '%{http_code}' "$BASE/jev/assets/$asset")
  [[ "$code" == 200 ]] || fail "console asset $asset HTTP $code"
done
log "    /jev/ 与静态资源可访问，CSP 正确"

log "== 4/5 四策略评测"
(
  set -a
  # shellcheck disable=SC1091
  source "$JEV_RUN/secrets.env"
  set +a
  "$JEV_BIN/jevctl" eval -base "$BASE" -dataset eval/dataset.jsonl -out eval/out
) || fail "evaluation reported violations, trace inconsistencies or was not valid evidence (see eval/out/report.md)"

log "== 5/5 jevctl ledger verify"
"$JEV_BIN/jevctl" ledger verify -db "$JEV_RUN/jev.db" || fail "ledger drift"
FULL_DONE=1
log "完整 e2e 通过"
