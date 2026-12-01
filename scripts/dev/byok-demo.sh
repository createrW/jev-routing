#!/usr/bin/env bash
# 3 分钟本地端到端 BYOK 演示脚本（使用独立运行时目录与独立端口，不修改 .devenv/run/）。
# 演示内容：
#   1. Alice 与 Carol 分别配置 BYOK 连接（含同名模型 shared-model 隔离、掩码不回显、未知单价不填 $0）
#   2. 显式选模（<connection_id>/<model>）与 auto 自动路由
#   3. SSE 流式调用与双路径取消请求
#   4. 查看各自请求记录、个人 BYOK 用量与 jevctl ledger verify 零漂移校验
#
# 用法：
#   scripts/dev/byok-demo.sh
#   JEV_PORT=18680 JEV_MOCK_PORT=18681 JEV_SKIP_BUILD=1 scripts/dev/byok-demo.sh

unset ANTHROPIC_API_KEY OPENAI_API_KEY JEV_TYPESAFE_API_KEY

source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
cd "$JEV_ROOT"

PORT="${JEV_PORT:-18680}"
MOCK_PORT="${JEV_MOCK_PORT:-18681}"
DEMO_RUN="${JEV_DEMO_RUN:-${JEV_DEVENV}/run-byok-demo}"
BASE="http://127.0.0.1:${PORT}"
MOCK_ADDR="127.0.0.1:${MOCK_PORT}"
DEMO_CFG="${DEMO_RUN}/jev.yaml"
SECRETS="${DEMO_RUN}/secrets.env"
BYOK_DEMO_DONE=0

umask 077
rm -rf "${DEMO_RUN}"
mkdir -p "${DEMO_RUN}/bifrost"
TMP="$(mktemp -d "${DEMO_RUN}/tmp.XXXXXX")"

stop_pid() {
  local pidf="$1"
  [[ -f "$pidf" ]] || return 0
  local pid
  pid="$(cat "$pidf" 2>/dev/null || true)"
  if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
    kill -TERM "$pid" 2>/dev/null || true
    for _ in $(seq 1 40); do
      kill -0 "$pid" 2>/dev/null || break
      sleep 0.25
    done
    if kill -0 "$pid" 2>/dev/null; then
      kill -KILL "$pid" 2>/dev/null || true
    fi
  fi
  rm -f "$pidf"
}

cleanup() {
  stop_pid "${DEMO_RUN}/jevgw.pid"
  stop_pid "${DEMO_RUN}/mockllm.pid"
  rm -rf "${TMP}"
}
trap 'rc=$?; cleanup; [[ "${BYOK_DEMO_DONE}" == 1 ]] || exit $((rc == 0 ? 1 : rc))' EXIT

fail() { log "FAIL: $*"; exit 1; }
step() { log "[$1] $2"; }

[[ "${JEV_SKIP_BUILD:-0}" == 1 ]] || "$JEV_ROOT/scripts/dev/build.sh"

# 准备隔离的运行时配置：放行回环 mockllm 作为自部署演练端点。
cp config/jev.example.yaml "${DEMO_CFG}"
if ! grep -q '^security:' "${DEMO_CFG}"; then
  cat >>"${DEMO_CFG}" <<'EOF'

security:
  allowed_private_cidrs:
    - 127.0.0.1/32
EOF
fi

# 生成隔离密钥文件（0600，绝不打印任何取值）。
JEV_INCLUDE_BYOK_MASTER_KEY=1 "$JEV_ROOT/scripts/dev/ensure-secrets.sh" "${SECRETS}" "$JEV_BIN/jevctl" "${DEMO_CFG}"

# 设置子进程隔离 HOME 与 XDG，避免读写宿主机主目录。
export HOME="${JEV_DEVENV}/home"
export XDG_CONFIG_HOME="${JEV_DEVENV}/home/.config"
export XDG_CACHE_HOME="${JEV_DEVENV}/home/.cache"
export XDG_DATA_HOME="${JEV_DEVENV}/home/.local/share"
mkdir -p "${XDG_CONFIG_HOME}" "${XDG_CACHE_HOME}" "${XDG_DATA_HOME}"

step 1/7 "启动独立的 mockllm（${MOCK_ADDR}）与 jevgw（${BASE}）"
nohup "$JEV_BIN/mockllm" -addr "${MOCK_ADDR}" >"${DEMO_RUN}/mockllm.log" 2>&1 &
echo $! >"${DEMO_RUN}/mockllm.pid"

(
  set -a
  # shellcheck disable=SC1090
  source "${SECRETS}"
  set +a
  exec nohup "$JEV_BIN/jevgw" -app-dir "${DEMO_RUN}/bifrost" -db "${DEMO_RUN}/jev.db" \
    -config "${DEMO_CFG}" -models config/models.yaml -port "${PORT}" >"${DEMO_RUN}/jevgw.log" 2>&1
) &
echo $! >"${DEMO_RUN}/jevgw.pid"

code="000"
for _ in $(seq 1 120); do
  code="$(curl -sS --noproxy '*' -o "${TMP}/ready" -w '%{http_code}' "${BASE}/jev/readyz" 2>/dev/null || echo '000')"
  [[ "${code}" == 200 ]] && break
  if ! kill -0 "$(cat "${DEMO_RUN}/jevgw.pid")" 2>/dev/null; then
    tail -n 40 "${DEMO_RUN}/jevgw.log" >&2 || true
    fail "jevgw exited unexpectedly during startup"
  fi
  sleep 0.5
done
[[ "${code}" == 200 ]] || fail "jevgw did not become ready within 60s (last HTTP ${code})"

token_header() {
  local who="$1" var line
  var="JEV_TOKEN_$(printf '%s' "${who}" | tr '[:lower:]' '[:upper:]')"
  line="$(grep "^${var}=" "${SECRETS}" | head -n1)" || fail "missing ${var} in ${SECRETS}"
  printf 'Authorization: Bearer %s\n' "${line#*=}" >"${TMP}/h-${who}"
}
token_header alice
token_header carol

api() {
  local who="$1" method="$2" path="$3"
  local args=(-sS --noproxy '*' -o "${TMP}/body" -w '%{http_code}' -X "${method}" -H @"${TMP}/h-${who}")
  if [[ $# -ge 4 ]]; then
    args+=(-H 'Content-Type: application/json' --data "$4")
  fi
  curl "${args[@]}" "${BASE}/jev/api/v1${path}"
}

jget() {
  node -e '
    let v = JSON.parse(require("fs").readFileSync(0, "utf8"));
    for (const k of process.argv[1].split(".")) { if (k !== "") v = v == null ? undefined : v[k]; }
    if (v === undefined || v === null) process.exit(3);
    console.log(typeof v === "object" ? JSON.stringify(v) : String(v));
  ' "$1" <"${TMP}/body"
}

header() { grep -i "^$1:" "${TMP}/headers" | head -n1 | cut -d' ' -f2- | tr -d '\r'; }

step 2/7 "Alice 与 Carol 分别创建 BYOK 连接（含同名模型与未知单价连接）"
ALICE_DEMO_SECRET="sk-demo-alice-secret-0001"
CAROL_DEMO_SECRET="sk-demo-carol-secret-0002"
ALICE_ANTH_SECRET="sk-ant-demo-alice-0003"

code="$(api alice POST /me/connections "{\"name\":\"alice-self-std\",\"kind\":\"self_hosted\",\"protocol\":\"openai_chat_completions\",\"base_url\":\"http://${MOCK_ADDR}/v1\",\"api_key\":\"${ALICE_DEMO_SECRET}\",\"models\":[\"std-plus\"],\"model_tiers\":{\"std-plus\":\"std\"},\"supports\":{\"stream\":true,\"tools\":true,\"vision\":false,\"json\":true},\"context_window\":32768,\"max_output_tokens\":4096,\"pricing_known\":false,\"allow_auto\":true}")"
[[ "${code}" == 200 || "${code}" == 201 ]] || fail "create alice self-hosted unknown-price connection: HTTP ${code} $(cat "${TMP}/body")"
ALICE_CONN_STD="$(jget connection.id)"
grep -q "${ALICE_DEMO_SECRET}" "${TMP}/body" && fail "response leaked plaintext alice secret"
log "    Alice 未知单价连接 ${ALICE_CONN_STD} 掩码=$(jget connection.secret_masked)"

code="$(api alice POST /me/connections "{\"name\":\"alice-self-cheap\",\"kind\":\"self_hosted\",\"protocol\":\"openai_chat_completions\",\"base_url\":\"http://${MOCK_ADDR}/v1\",\"api_key\":\"${ALICE_DEMO_SECRET}\",\"models\":[\"cheap-mini\"],\"model_tiers\":{\"cheap-mini\":\"cheap\"},\"supports\":{\"stream\":true,\"tools\":false,\"vision\":false,\"json\":true},\"context_window\":16384,\"max_output_tokens\":2048,\"pricing_known\":true,\"input_micro_usd_per_mtok\":100000,\"output_micro_usd_per_mtok\":400000,\"allow_auto\":true}")"
[[ "${code}" == 200 || "${code}" == 201 ]] || fail "create alice cheap priced connection: HTTP ${code} $(cat "${TMP}/body")"
ALICE_CONN_CHEAP="$(jget connection.id)"

code="$(api alice POST /me/connections "{\"name\":\"alice-anthropic\",\"kind\":\"anthropic\",\"protocol\":\"anthropic_messages\",\"api_key\":\"${ALICE_ANTH_SECRET}\",\"models\":[\"claude-sonnet-4-6\",\"claude-opus-4-6\"],\"model_tiers\":{\"claude-sonnet-4-6\":\"std\",\"claude-opus-4-6\":\"strong\"},\"allow_auto\":false}")"
[[ "${code}" == 200 || "${code}" == 201 ]] || fail "create alice anthropic connection: HTTP ${code} $(cat "${TMP}/body")"
grep -q "${ALICE_ANTH_SECRET}" "${TMP}/body" && fail "response leaked plaintext anthropic secret"

code="$(api carol POST /me/connections "{\"name\":\"carol-self-strong\",\"kind\":\"self_hosted\",\"protocol\":\"openai_chat_completions\",\"base_url\":\"http://${MOCK_ADDR}/v1\",\"api_key\":\"${CAROL_DEMO_SECRET}\",\"models\":[\"std-plus\"],\"model_tiers\":{\"std-plus\":\"strong\"},\"supports\":{\"stream\":true,\"tools\":true,\"vision\":true,\"json\":true},\"context_window\":65536,\"max_output_tokens\":4096,\"pricing_known\":false,\"allow_auto\":true}")"
[[ "${code}" == 200 || "${code}" == 201 ]] || fail "create carol connection: HTTP ${code} $(cat "${TMP}/body")"
CAROL_CONN="$(jget connection.id)"

# 跨用户隔离：Carol 访问 Alice 连接必须被拒绝（404）
code="$(api carol PATCH "/me/connections/${ALICE_CONN_STD}" '{"name":"hijack"}')"
[[ "${code}" == 404 ]] || fail "expected 404 when Carol patches Alice connection, got HTTP ${code}"
log "    同名模型隔离成立：Alice(${ALICE_CONN_STD}) vs Carol(${CAROL_CONN})，跨用户 PATCH 返回 HTTP ${code}"

step 3/7 "显式选模调用（${ALICE_CONN_STD}/std-plus）与 auto 路由调用"
code="$(curl -sS --noproxy '*' -D "${TMP}/headers" -o "${TMP}/body" -w '%{http_code}' -H @"${TMP}/h-alice" \
  -H 'Content-Type: application/json' \
  --data "{\"model\":\"${ALICE_CONN_STD}/std-plus\",\"stream\":false,\"messages\":[{\"role\":\"user\",\"content\":\"请用一句话说明 BYOK 隔离\"}]}" \
  "${BASE}/v1/chat/completions")"
[[ "${code}" == 200 ]] || fail "explicit BYOK chat failed: HTTP ${code} $(cat "${TMP}/body")"
REQ_EXPLICIT="$(header x-jev-request-id)"
[[ -n "${REQ_EXPLICIT}" ]] || fail "missing X-Jev-Request-Id header"
log "    显式选模请求 ${REQ_EXPLICIT} 完成（served=$(header x-jev-served-model)）"

code="$(curl -sS --noproxy '*' -D "${TMP}/headers" -o "${TMP}/body" -w '%{http_code}' -H @"${TMP}/h-alice" \
  -H 'Content-Type: application/json' \
  --data '{"model":"auto","stream":false,"messages":[{"role":"user","content":"你好"}]}' \
  "${BASE}/v1/chat/completions")"
[[ "${code}" == 200 ]] || fail "auto BYOK chat failed: HTTP ${code} $(cat "${TMP}/body")"
REQ_AUTO="$(header x-jev-request-id)"
log "    auto 路由请求 ${REQ_AUTO} 完成（source=$(header x-jev-route-source) served=$(header x-jev-served-model)）"

step 4/7 "SSE 流式调用"
code="$(curl -sS --noproxy '*' -D "${TMP}/headers" -o "${TMP}/body" -w '%{http_code}' -H @"${TMP}/h-alice" \
  -H 'Content-Type: application/json' \
  --data "{\"model\":\"${ALICE_CONN_CHEAP}/cheap-mini\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"请流式输出三行摘要\"}]}" \
  "${BASE}/v1/chat/completions")"
[[ "${code}" == 200 ]] || fail "SSE chat failed: HTTP ${code} $(cat "${TMP}/body")"
grep -q 'data: \[DONE\]' "${TMP}/body" || fail "SSE stream did not end with [DONE]"
REQ_SSE="$(header x-jev-request-id)"
log "    SSE 流式请求 ${REQ_SSE} 完成（含 [DONE]）"

step 5/7 "演示主动取消请求（POST /requests/{id}/cancel）"
curl -sS --noproxy '*' -N -D "${TMP}/cancel-headers" -o "${TMP}/cancel-body" -H @"${TMP}/h-alice" \
  -H 'Content-Type: application/json' \
  --data "{\"model\":\"${ALICE_CONN_STD}/std-plus\",\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"[slow] 请持续输出直到取消\"}]}" \
  "${BASE}/v1/chat/completions" >/dev/null 2>&1 &
CURL_PID=$!

REQ_CANCEL=""
for _ in $(seq 1 40); do
  if [[ -f "${TMP}/cancel-headers" ]]; then
    REQ_CANCEL="$(grep -i '^x-jev-request-id:' "${TMP}/cancel-headers" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    [[ -n "${REQ_CANCEL}" ]] && break
  fi
  sleep 0.1
done
[[ -n "${REQ_CANCEL}" ]] || fail "did not receive X-Jev-Request-Id before cancel"
code="$(api alice POST "/requests/${REQ_CANCEL}/cancel")"
[[ "${code}" == 200 || "${code}" == 202 || "${code}" == 409 ]] || fail "cancel request failed: HTTP ${code} $(cat "${TMP}/body")"
kill -TERM "${CURL_PID}" 2>/dev/null || true
wait "${CURL_PID}" 2>/dev/null || true
log "    取消请求 ${REQ_CANCEL} 已触发（cancel HTTP ${code}）"

step 6/7 "验证个人结果隔离与 BYOK 用量汇总（未知成本不填 \$0）"
code="$(api alice GET "/requests/${REQ_EXPLICIT}")"
[[ "${code}" == 200 ]] || fail "alice fetch explicit trace failed: HTTP ${code}"
CU_FLAG="$(jget trace.cost_unknown)"
[[ "${CU_FLAG}" == true || "${CU_FLAG}" == 1 ]] || fail "expected trace.cost_unknown=true for unpriced connection, got ${CU_FLAG}"
node -e '
  const d = JSON.parse(require("fs").readFileSync(0, "utf8"));
  if (d.trace.cost_micros !== null && d.trace.cost_micros !== undefined) process.exit(1);
' <"${TMP}/body" || fail "unpriced trace.cost_micros must be null rather than 0"

code="$(api carol GET "/requests/${REQ_EXPLICIT}")"
[[ "${code}" == 404 ]] || fail "expected 404 when Carol reads Alice's trace, got HTTP ${code}"

code="$(api alice GET /me/byok-usage)"
[[ "${code}" == 200 ]] || fail "get alice byok usage failed: HTTP ${code}"
UNKNOWN_REQS="$(jget summary.unknown_cost_requests)"
[[ "${UNKNOWN_REQS}" =~ ^[1-9][0-9]*$ ]] || fail "expected summary.unknown_cost_requests >= 1, got ${UNKNOWN_REQS}"
log "    Alice BYOK 用量汇总（unknown_cost_requests=${UNKNOWN_REQS}）：$(cat "${TMP}/body")"

step 7/7 "运行 jevctl ledger verify 校验账本零漂移"
VERIFY_OUT="$("$JEV_BIN/jevctl" ledger verify -db "${DEMO_RUN}/jev.db")"
log "    ${VERIFY_OUT}"
echo "${VERIFY_OUT}" | grep -q 'drifts=0' || fail "ledger verify reported non-zero drifts: ${VERIFY_OUT}"

BYOK_DEMO_DONE=1
log "BYOK 端到端演示全部通过！"
