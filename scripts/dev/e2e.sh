#!/usr/bin/env bash
# L1 出口门禁：对 scripts/dev/up.sh 启动的真实进程跑通 v0.3 的业务闭环。
#   就绪检查 → alice 的默认 Key 自动开通 → 查看两次（两条审计）→ 调用（非流式 + 流式）→ 越权被拒 →
#   追踪（开发人员看得到路由细节，员工看不到）→ 今日额度减少 → 一级提额（erin）→ 两级提额（erin、bob）→
#   智能助手提问并转人工（olivia 看到）→ olivia 撤销默认 Key（旧 Key 被拒、新默认 Key 立即换发）→
#   部门成本 → jevctl ledger verify 零漂移
# token 与 Key 只写入 0600 的临时请求头文件（不出现在命令行或输出中）；脚本只打印 Key 前缀。
# 同一个数据库可以重复运行：开头撤回 alice 遗留的审批中申请；提额金额很小，同一天重复运行几十次也不会碰到每天的提额合计上限。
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
# macOS 自带的 bash 3.2 有个坑：设置了 EXIT trap 时，set -u 触发的“unbound variable”会让脚本以 0 退出，
# trap 里看到的 $? 也是 0。因此只在最后一步把完成标记置 1，trap 发现没完成就以非零退出，失败不会被当成通过。
E2E_DONE=0
trap 'rc=$?; rm -rf "$TMP"; [[ "$E2E_DONE" == 1 ]] || exit $((rc == 0 ? 1 : rc))' EXIT

# 只读取需要的 token，写成请求头文件。
token_header() {
  local who="$1" var line
  var="JEV_TOKEN_$(printf '%s' "$who" | tr '[:lower:]' '[:upper:]')"
  line="$(grep "^$var=" "$SECRETS" | head -n1)" || { log "no $var in $SECRETS"; exit 1; }
  printf 'Authorization: Bearer %s\n' "${line#*=}" >"$TMP/h-$who"
}
for who in alice erin bob devin olivia frank; do token_header "$who"; done

# api <principal> <method> <path> [json]：响应体写入 $TMP/body，输出 HTTP 状态码。
api() {
  local args=(-sS --noproxy '*' -o "$TMP/body" -w '%{http_code}' -X "$2" -H @"$TMP/h-$1")
  if [[ $# -ge 4 ]]; then args+=(-H 'Content-Type: application/json' --data "$4"); fi
  curl "${args[@]}" "$BASE/jev/api/v1$3"
}

# chat <json>：用查看到的 Key 调用推理接口；响应头写入 $TMP/headers。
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

# default_key <principal>：输出该人员当前有效的默认 Key 的 grant id（没有时返回非零）。
default_key() {
  local i=0 kind
  [[ "$(api "$1" GET /me/keys)" == 200 ]] || return 1
  while kind="$(jget "items.$i.kind")"; do
    if [[ "$kind" == default && "$(jget "items.$i.effective_status")" == active ]]; then
      jget "items.$i.id"
      return 0
    fi
    i=$((i + 1))
  done
  return 1
}

# quota_field <field>：alice 今天额度里的一个字段（micro-USD）。
quota_field() {
  [[ "$(api alice GET /me/quota)" == 200 ]] || fail "read alice's quota"
  jget "quota.$1"
}

step 1/13 "就绪检查 /jev/readyz（刚启动时后台机器人跑完第一轮之前是 503，最多等 30 秒）"
for _ in $(seq 1 60); do
  code=$(curl -sS --noproxy '*' -o "$TMP/body" -w '%{http_code}' "$BASE/jev/readyz")
  [[ "$code" == 200 ]] && break
  sleep 0.5
done
expect "$code" 200 "readiness ($(jget checks 2>/dev/null || echo -))"

# 撤回上一次中途失败遗留的审批中申请（每人同时审批中的申请有上限）。
code=$(api alice GET "/approval-requests?view=mine&status=pending")
expect "$code" 200 "list alice's pending requests"
leftover=""
i=0
while id="$(jget "items.$i.id")"; do leftover="$leftover $id"; i=$((i + 1)); done
for id in $leftover; do
  code=$(api alice POST "/approval-requests/$id/cancel")
  log "    撤回遗留申请 ${id}（HTTP ${code}）"
done

step 2/13 "等待 alice 的默认 Key 自动开通"
GRANT=""
for _ in $(seq 1 60); do
  GRANT="$(default_key alice)" && break
  GRANT=""
  sleep 0.5
done
[[ -n "$GRANT" ]] || fail "alice has no active default key"
log "    default key grant $GRANT"

step 3/13 "alice 查看 Key 两次；olivia 在审计中看到两条查看记录"
code=$(api alice POST "/grants/$GRANT/reveal")
expect "$code" 200 "reveal"
KEY="$(jget key)"
printf 'Authorization: Bearer %s\n' "$KEY" >"$TMP/h-key"
log "    key prefix $(jget key_prefix)…"
code=$(api alice POST "/grants/$GRANT/reveal")
expect "$code" 200 "second reveal"
[[ "$(jget key)" == "$KEY" ]] || fail "the second reveal returned a different key"
: >"$TMP/body"
unset KEY
code=$(api olivia GET "/audit?object_type=grant&object_id=$GRANT")
expect "$code" 200 "audit"
reveals=0
i=0
while action="$(jget "items.$i.action")"; do
  [[ "$action" == grant.reveal ]] && reveals=$((reveals + 1))
  i=$((i + 1))
done
(( reveals >= 2 )) || fail "expected at least 2 grant.reveal audit entries, got $reveals"
log "    审计中有 $reveals 条查看记录"

settled_before="$(quota_field settled_micros)"

step 4/13 "非流式调用 model=auto"
code=$(chat '{"model":"auto","messages":[{"role":"user","content":"你好，帮我总结一下今天的站会"}]}')
expect "$code" 200 "non-stream chat"
REQ1="$(header x-jev-request-id)"
log "    request $REQ1 → $(header x-jev-route-source) / target $(header x-jev-target-model) / served $(header x-jev-served-model)"

step 5/13 "流式调用 model=auto"
code=$(chat '{"model":"auto","stream":true,"messages":[{"role":"user","content":"请逐步推导等比数列求和公式"}]}')
expect "$code" 200 "stream chat"
grep -q 'data: \[DONE\]' "$TMP/body" || fail "stream did not end with [DONE]"
REQ2="$(header x-jev-request-id)"
log "    request $REQ2 → $(header x-jev-route-source) / target $(header x-jev-target-model) / served $(header x-jev-served-model)"

step 6/13 "越权与无效 Key 被拒"
code=$(chat '{"model":"mockllm/not-a-model","messages":[{"role":"user","content":"hi"}]}')
expect "$code" 403 "model outside the key"
[[ "$(jget error.code)" == model_not_permitted ]] || fail "expected model_not_permitted, got $(jget error.code)"
printf 'Authorization: Bearer sk-bf-not-a-real-key\n' >"$TMP/h-bad"
code=$(curl -sS --noproxy '*' -o "$TMP/body" -w '%{http_code}' -H @"$TMP/h-bad" -H 'Content-Type: application/json' \
  --data '{"model":"auto","messages":[{"role":"user","content":"hi"}]}' "$BASE/v1/chat/completions")
expect "$code" 401 "unknown key"

step 7/13 "按 x-jev-request-id 追踪：开发人员看得到路由细节，员工只看到白话解释"
total=0
for req in "$REQ1" "$REQ2"; do
  state=""
  for _ in $(seq 1 40); do
    code=$(api devin GET "/requests/$req")
    if [[ "$code" == 200 ]]; then
      state="$(jget trace.settlement_state 2>/dev/null || true)"
      [[ "$state" == settled ]] && break
    fi
    sleep 0.25
  done
  [[ "$state" == settled ]] || fail "request $req not settled (state ${state:-none})"
  src="$(jget trace.route_source)" || fail "developer cannot see route_source of $req"
  cost="$(jget trace.cost_micros)"
  total=$((total + cost))
  log "    $req: source=$src reason=$(jget trace.route_reason 2>/dev/null || echo -) target=$(jget trace.target_model) served=$(jget trace.served_model) attempts=$(jget trace.attempts_count) latency=$(jget trace.latency_ms)ms cost=${cost}µ\$"
  code=$(api alice GET "/requests/$req")
  expect "$code" 200 "employee trace"
  if jget trace.route_source >/dev/null 2>&1 || jget candidates >/dev/null 2>&1; then fail "employee can see routing details of $req"; fi
  log "    alice 看到：$(jget trace.explanation.title)"
done

step 8/13 "alice 今天的额度按结算金额减少"
settled_after="$(quota_field settled_micros)"
(( settled_after - settled_before >= total && total > 0 )) || fail "quota settled moved by $((settled_after - settled_before)), expected at least $total"
limit0="$(jget quota.limit_micros)"
log "    今日已结算 ${settled_after}µ\$ / 上限 ${limit0}µ\$，剩余 $(jget quota.remaining_micros)µ\$"

step 9/13 "一级提额：每天 +\$1 × 1 天（≤ \$100 只需团队负责人 erin）"
code=$(api alice POST /approval-requests '{"kind":"quota_increase","payload":{"extra_micros_per_day":1000000,"days":1},"reason":"e2e：临时评测"}')
expect "$code" 201 "submit a one-level raise"
AR1="$(jget id)"
[[ "$(jget total_steps)" == 1 ]] || fail "a \$1 raise should need 1 level, got $(jget total_steps)"
# step 是页面上看到的步骤号（从 0 开始）；与当前步骤不一致时返回 409。
code=$(api erin POST "/approval-requests/$AR1/approve" '{"comment":"同意","step":0}')
expect "$code" 200 "erin approves"
[[ "$(jget status)" == approved ]] || fail "one-level raise not approved (status $(jget status))"
limit1="$(quota_field limit_micros)"
(( limit1 == limit0 + 1000000 )) || fail "limit $limit1, expected $((limit0 + 1000000))"

step 10/13 "两级提额：每天 +\$4 × 30 天（合计 \$120，需要 erin 与 bob）"
code=$(api alice POST /approval-requests '{"kind":"quota_increase","payload":{"extra_micros_per_day":4000000,"days":30},"reason":"e2e：季度项目"}')
expect "$code" 201 "submit a two-level raise"
AR2="$(jget id)"
[[ "$(jget total_steps)" == 2 ]] || fail "a \$120 raise should need 2 levels, got $(jget total_steps)"
code=$(api bob POST "/approval-requests/$AR2/approve" '{"step":0}')
[[ "$code" == 409 || "$code" == 404 ]] || fail "the department head decided before the team lead (HTTP $code)"
code=$(api erin POST "/approval-requests/$AR2/approve" '{"step":0}')
expect "$code" 200 "erin approves the first level"
[[ "$(jget status)" == pending && "$(jget current_step)" == 1 ]] || fail "after the first level: status $(jget status), step $(jget current_step)"
code=$(api bob POST "/approval-requests/$AR2/approve" '{"step":1}')
expect "$code" 200 "bob approves the second level"
[[ "$(jget status)" == approved ]] || fail "two-level raise not approved (status $(jget status))"
limit2="$(quota_field limit_micros)"
(( limit2 == limit1 + 4000000 )) || fail "limit $limit2, expected $((limit1 + 4000000))"
log "    今日上限 ${limit0} → ${limit1} → ${limit2} µ\$"

step 11/13 "智能助手：alice 问额度、要求转人工；olivia 在问答运营看到"
code=$(api alice POST /support/ask '{"question":"我今天还剩多少额度？"}')
expect "$code" 200 "ask"
[[ "$(jget intent)" == quota_today && "$(jget answered)" == true ]] || fail "quota question: intent $(jget intent), answered $(jget answered)"
THREAD="$(jget thread_id)"
code=$(api alice POST /support/ask "{\"thread_id\":\"$THREAD\",\"question\":\"我要转人工\"}")
expect "$code" 200 "ask for a human"
[[ "$(jget intent)" == handoff ]] || fail "handoff question classified as $(jget intent)"
code=$(api alice POST "/support/threads/$THREAD/escalate" '{"note":"e2e：需要人工跟进"}')
expect "$code" 200 "escalate"
ESC="$(jget id)"
code=$(api olivia GET /admin/support)
expect "$code" 200 "support admin"
found=""
i=0
while id="$(jget "escalations.$i.id")"; do
  [[ "$id" == "$ESC" ]] && found=1
  i=$((i + 1))
done
[[ -n "$found" ]] || fail "olivia cannot see escalation $ESC"
log "    转人工 $ESC 已进入队列（待转交 $(jget pending_escalations)）"

step 12/13 "olivia 撤销 alice 的默认 Key：旧 Key 立即被拒，新默认 Key 立即换发"
code=$(api olivia POST "/grants/$GRANT/revoke" '{"reason":"e2e：模拟泄露后撤销"}')
expect "$code" 200 "revoke"
NEW="$(jget replacement.0)" || fail "no replacement default key was issued"
code=$(chat '{"model":"auto","messages":[{"role":"user","content":"还能用吗"}]}')
expect "$code" 403 "revoked key"
[[ "$(jget error.code)" == key_revoked ]] || fail "expected key_revoked, got $(jget error.code)"
current=""
for _ in $(seq 1 40); do
  current="$(default_key alice)" && [[ "$current" == "$NEW" ]] && break
  sleep 0.25
done
[[ "$current" == "$NEW" && "$NEW" != "$GRANT" ]] || fail "replacement $NEW is not alice's active default key (got ${current:-none})"
log "    新默认 Key $NEW"

step 13/13 "frank（财务）查看部门成本；jevctl ledger verify"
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
"$JEV_BIN/jevctl" ledger verify -db "$JEV_RUN/jev.db" || fail "ledger drift detected"

E2E_DONE=1
log "L1 闭环通过：默认 Key ${GRANT} → ${NEW}，本次结算 ${total}µ\$"
