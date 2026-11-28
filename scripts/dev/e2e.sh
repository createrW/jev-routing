#!/usr/bin/env bash
# L1 出口门禁：对 scripts/dev/up.sh 启动的真实进程跑通业务闭环。
#   申请 → 批准（机器人签发受限 VK）→ 领取 → 调用（非流式 + 流式）→ 越权被拒 → 追踪 → 撤销 → 被拒 →
#   部门成本 → jevctl ledger verify 零漂移
# token 与 Key 只写入 0600 的临时请求头文件（不出现在命令行或输出中）；脚本只打印 Key 前缀。
#
# 容器内没有 .devenv：镜像里的 jev-e2e 以 JEV_E2E_STANDALONE=1 调用本脚本，并给出
# JEV_BIN（jevctl 所在目录）与 JEV_RUN（secrets.env 与 jev.db 所在目录）。
if [[ -n "${JEV_E2E_STANDALONE:-}" ]]; then
  set -euo pipefail
  : "${JEV_BIN:?JEV_BIN is required in standalone mode}" "${JEV_RUN:?JEV_RUN is required in standalone mode}"
  log() { printf '[%s] %s\n' "$(basename "$0")" "$*" >&2; }
  START_HINT="start the gateway first"
else
  source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
  cd "$JEV_ROOT"
  START_HINT="run scripts/dev/up.sh first"
fi

PORT="${JEV_PORT:-8080}"
BASE="http://127.0.0.1:$PORT"
SECRETS="$JEV_RUN/secrets.env"
[[ -f "$SECRETS" ]] || { log "missing $SECRETS; $START_HINT"; exit 1; }
curl -fsS --noproxy '*' "$BASE/jev/healthz" >/dev/null 2>&1 || { log "jevgw is not reachable at $BASE; $START_HINT"; exit 1; }

umask 077
TMP="$(mktemp -d "$JEV_RUN/e2e.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

# 只读取需要的 token，写成请求头文件。
token_header() {
  local who="$1" var line
  var="JEV_TOKEN_$(printf '%s' "$who" | tr '[:lower:]' '[:upper:]')"
  line="$(grep "^$var=" "$SECRETS" | head -n1)" || { log "no $var in $SECRETS"; exit 1; }
  printf 'Authorization: Bearer %s\n' "${line#*=}" >"$TMP/h-$who"
}
for who in alice bob olivia frank; do token_header "$who"; done

# api <principal> <method> <path> [json]：响应体写入 $TMP/body，输出 HTTP 状态码。
api() {
  local args=(-sS --noproxy '*' -o "$TMP/body" -w '%{http_code}' -X "$2" -H @"$TMP/h-$1")
  if [[ $# -ge 4 ]]; then args+=(-H 'Content-Type: application/json' --data "$4"); fi
  curl "${args[@]}" "$BASE/jev/api/v1$3"
}

# chat <json>：用领取到的 Key 调用推理接口；响应头写入 $TMP/headers。
chat() {
  curl -sS --noproxy '*' -D "$TMP/headers" -o "$TMP/body" -w '%{http_code}' -H @"$TMP/h-key" \
    -H 'Content-Type: application/json' --data "$1" "$BASE/v1/chat/completions"
}

# jget <path>：从 $TMP/body 读取 JSON 字段（点分路径，数字段是数组下标）；字段不存在或为 null 时返回非零。
# 本机隔离环境里用 node；没有 node 的环境（例如容器）用 jq。两种实现对本脚本用到的字段结果一致。
if command -v node >/dev/null 2>&1; then
  jget() {
    node -e '
      let v = JSON.parse(require("fs").readFileSync(0, "utf8"));
      for (const k of process.argv[1].split(".")) { if (k !== "") v = v == null ? undefined : v[k]; }
      if (v === undefined || v === null) process.exit(3);
      console.log(typeof v === "object" ? JSON.stringify(v) : String(v));
    ' "$1" <"$TMP/body"
  }
else
  jget() {
    [[ -s "$TMP/body" ]] || return 3 # 空响应体：jq 不输出也不报错，这里与 node 版一样当作取不到
    jq -r --arg p "$1" '
      (try getpath($p | split(".") | map(select(. != "") | if test("^[0-9]+$") then tonumber else . end)) catch null) as $v
      | if $v == null then ("" | halt_error(3))
        elif ($v | type) == "object" or ($v | type) == "array" then ($v | tojson)
        else ($v | tostring) end
    ' <"$TMP/body" 2>/dev/null
  }
fi

header() { grep -i "^$1:" "$TMP/headers" | head -n1 | cut -d' ' -f2- | tr -d '\r'; }

fail() { log "FAIL: $*"; exit 1; }
expect() { [[ "$1" == "$2" ]] || fail "$3: expected HTTP $2, got $1 ($(jget error.code 2>/dev/null || echo '-'))"; }
step() { log "[$1] $2"; }

step 1/10 "alice 申请 mockllm/cheap-mini + mockllm/std-plus，预算 \$2，有效期 1 天"
code=$(api alice POST /applications '{"models":["mockllm/cheap-mini","mockllm/std-plus"],"budget_micros":2000000,"validity_seconds":86400,"reason":"e2e：接入团队内部问答机器人"}')
expect "$code" 201 "create application"
APP="$(jget id)"

step 2/10 "bob（同部门经理）批准；机器人经 Bifrost admin REST 签发受限 VK"
code=$(api bob POST "/applications/$APP/approve" '{"comment":"同意"}')
expect "$code" 200 "approve"
GRANT="$(jget grant.id)"
status="$(jget grant.status)"
for _ in $(seq 1 40); do
  [[ "$status" == active ]] && break
  sleep 0.5
  code=$(api alice GET "/grants/$GRANT")
  status="$(jget status)"
done
[[ "$status" == active ]] || fail "grant $GRANT did not become active (status $status)"
log "    grant $GRANT active"

step 3/10 "alice 领取 Key（仅一次）"
code=$(api alice POST "/grants/$GRANT/reveal")
expect "$code" 200 "reveal"
KEY="$(jget key)"
printf 'Authorization: Bearer %s\n' "$KEY" >"$TMP/h-key"
log "    key prefix $(jget key_prefix)…"
code=$(api alice POST "/grants/$GRANT/reveal")
expect "$code" 410 "second reveal"
: >"$TMP/body"
unset KEY

step 4/10 "非流式调用 model=auto"
code=$(chat '{"model":"auto","messages":[{"role":"user","content":"你好，帮我总结一下今天的站会"}]}')
expect "$code" 200 "non-stream chat"
REQ1="$(header x-jev-request-id)"
log "    request $REQ1 → $(header x-jev-route-source) / target $(header x-jev-target-model) / served $(header x-jev-served-model)"

step 5/10 "流式调用 model=auto"
code=$(chat '{"model":"auto","stream":true,"messages":[{"role":"user","content":"请逐步推导等比数列求和公式"}]}')
expect "$code" 200 "stream chat"
grep -q 'data: \[DONE\]' "$TMP/body" || fail "stream did not end with [DONE]"
REQ2="$(header x-jev-request-id)"
log "    request $REQ2 → $(header x-jev-route-source) / target $(header x-jev-target-model) / served $(header x-jev-served-model)"

step 6/10 "越权与无效 Key 被拒"
code=$(chat '{"model":"mockllm/strong-pro","messages":[{"role":"user","content":"hi"}]}')
expect "$code" 403 "model outside the grant"
[[ "$(jget error.code)" == model_not_permitted ]] || fail "expected model_not_permitted, got $(jget error.code)"
printf 'Authorization: Bearer sk-bf-not-a-real-key\n' >"$TMP/h-bad"
code=$(curl -sS --noproxy '*' -o "$TMP/body" -w '%{http_code}' -H @"$TMP/h-bad" -H 'Content-Type: application/json' \
  --data '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' "$BASE/v1/chat/completions")
expect "$code" 401 "unknown key"

step 7/10 "按 x-jev-request-id 追踪（等待结算）"
total=0
for req in "$REQ1" "$REQ2"; do
  state=""
  for _ in $(seq 1 40); do
    code=$(api alice GET "/requests/$req")
    if [[ "$code" == 200 ]]; then
      state="$(jget trace.settlement_state 2>/dev/null || true)"
      [[ "$state" == settled ]] && break
    fi
    sleep 0.25
  done
  [[ "$state" == settled ]] || fail "request $req not settled (state ${state:-none})"
  cost="$(jget trace.cost_micros)"
  total=$((total + cost))
  log "    $req: source=$(jget trace.route_source) reason=$(jget trace.route_reason 2>/dev/null || echo -) target=$(jget trace.target_model) served=$(jget trace.served_model) attempts=$(jget trace.attempts_count) latency=$(jget trace.latency_ms)ms cost=${cost}µ\$"
done

step 8/10 "olivia（运维）撤销；同一个 Key 立即被拒"
code=$(api olivia POST "/grants/$GRANT/revoke" '{"reason":"e2e：项目结束"}')
expect "$code" 200 "revoke"
code=$(chat '{"model":"auto","messages":[{"role":"user","content":"还能用吗"}]}')
expect "$code" 403 "revoked key"
[[ "$(jget error.code)" == key_revoked ]] || fail "expected key_revoked, got $(jget error.code)"

step 9/10 "frank（财务）查看部门成本"
code=$(api frank GET /costs/departments)
expect "$code" 200 "department costs"
platform_total=""
i=0
while dept="$(jget "departments.$i.department_id")"; do
  printf '    %s: total=%sµ$ admitted=%s rejected=%s in_flight_held=%sµ$\n' "$dept" "$(jget "departments.$i.total_micros")" \
    "$(jget "departments.$i.requests_admitted")" "$(jget "departments.$i.requests_rejected")" "$(jget "departments.$i.in_flight_held_micros")"
  [[ "$dept" == platform ]] && platform_total="$(jget "departments.$i.total_micros")"
  i=$((i + 1))
done
[[ -n "$platform_total" ]] || fail "department costs do not include the platform department"
(( platform_total >= total && total > 0 )) || fail "platform total $platform_total does not cover this run's settled cost $total"

step 10/10 "jevctl ledger verify"
"$JEV_BIN/jevctl" ledger verify -db "$JEV_RUN/jev.db" || fail "ledger drift detected"

log "L1 闭环通过：grant ${GRANT}，本次结算 ${total}µ\$"
