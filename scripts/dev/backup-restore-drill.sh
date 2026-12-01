#!/usr/bin/env bash
# 本地持久化与备份恢复演练脚本（完全在独立临时目录运行，不触碰 .devenv/run/）。
# 演练流程：
#   1. 在源临时目录与端口启动 mockllm + jevgw
#   2. 写入 Alice 与 Carol 两位用户的 BYOK 连接并各自完成推理请求
#   3. 在线调用 jevctl backup 生成一致性快照并校验 0600 权限
#   4. 优雅停止源 jevgw
#   5. 将快照恢复到全新空目录，并在独立新端口重启 jevgw
#   6. 校验两用户的连接掩码存在、历史请求可读，且 jevctl ledger verify 输出 drifts=0
#
# 用法：
#   scripts/dev/backup-restore-drill.sh
#   JEV_SKIP_BUILD=1 scripts/dev/backup-restore-drill.sh

unset ANTHROPIC_API_KEY OPENAI_API_KEY JEV_TYPESAFE_API_KEY

source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
cd "$JEV_ROOT"

PORT_SRC="${JEV_DRILL_PORT_SRC:-18780}"
PORT_DST="${JEV_DRILL_PORT_DST:-18782}"
MOCK_PORT="${JEV_DRILL_MOCK_PORT:-18781}"
BASE_SRC="http://127.0.0.1:${PORT_SRC}"
BASE_DST="http://127.0.0.1:${PORT_DST}"
MOCK_ADDR="127.0.0.1:${MOCK_PORT}"

umask 077
DRILL_ROOT="$(mktemp -d "${JEV_DEVENV}/run-backup-drill.XXXXXX")"
SRC_DIR="${DRILL_ROOT}/src"
DST_DIR="${DRILL_ROOT}/restored"
BACKUP_FILE="${DRILL_ROOT}/backups/jev-snapshot.db"
DRILL_CFG="${DRILL_ROOT}/jev.yaml"
SECRETS="${DRILL_ROOT}/secrets.env"
mkdir -p "${SRC_DIR}/bifrost" "${DST_DIR}/bifrost" "${DRILL_ROOT}/backups"

DRILL_DONE=0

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
  stop_pid "${SRC_DIR}/jevgw.pid"
  stop_pid "${DST_DIR}/jevgw.pid"
  stop_pid "${DRILL_ROOT}/mockllm.pid"
  if [[ "${JEV_KEEP_DRILL_DIR:-0}" != 1 ]]; then
    rm -rf "${DRILL_ROOT}"
  fi
}
trap 'rc=$?; cleanup; [[ "${DRILL_DONE}" == 1 ]] || exit $((rc == 0 ? 1 : rc))' EXIT

fail() { log "FAIL: $*"; exit 1; }
step() { log "[$1] $2"; }

[[ "${JEV_SKIP_BUILD:-0}" == 1 ]] || "$JEV_ROOT/scripts/dev/build.sh"

cp config/jev.example.yaml "${DRILL_CFG}"
if ! grep -q '^security:' "${DRILL_CFG}"; then
  cat >>"${DRILL_CFG}" <<'EOF'

security:
  allowed_private_cidrs:
    - 127.0.0.1/32
EOF
fi

JEV_INCLUDE_BYOK_MASTER_KEY=1 "$JEV_ROOT/scripts/dev/ensure-secrets.sh" "${SECRETS}" "$JEV_BIN/jevctl" "${DRILL_CFG}"

export HOME="${JEV_DEVENV}/home"
export XDG_CONFIG_HOME="${JEV_DEVENV}/home/.config"
export XDG_CACHE_HOME="${JEV_DEVENV}/home/.cache"
export XDG_DATA_HOME="${JEV_DEVENV}/home/.local/share"
mkdir -p "${XDG_CONFIG_HOME}" "${XDG_CACHE_HOME}" "${XDG_DATA_HOME}"

wait_ready() {
  local base="$1" pidf="$2" logf="$3" code="000"
  for _ in $(seq 1 120); do
    code="$(curl -sS --noproxy '*' -o "${DRILL_ROOT}/ready" -w '%{http_code}' "${base}/jev/readyz" 2>/dev/null || echo '000')"
    [[ "${code}" == 200 ]] && return 0
    if ! kill -0 "$(cat "${pidf}")" 2>/dev/null; then
      tail -n 30 "${logf}" >&2 || true
      fail "jevgw exited unexpectedly"
    fi
    sleep 0.5
  done
  fail "jevgw at ${base} not ready within 60s (last HTTP ${code})"
}

start_gateway() {
  local dir="$1" port="$2"
  (
    set -a
    # shellcheck disable=SC1090
    source "${SECRETS}"
    set +a
    exec nohup "$JEV_BIN/jevgw" -app-dir "${dir}/bifrost" -db "${dir}/jev.db" \
      -config "${DRILL_CFG}" -models config/models.yaml -port "${port}" >"${dir}/jevgw.log" 2>&1
  ) &
  echo $! >"${dir}/jevgw.pid"
}

token_header() {
  local who="$1" var line
  var="JEV_TOKEN_$(printf '%s' "${who}" | tr '[:lower:]' '[:upper:]')"
  line="$(grep "^${var}=" "${SECRETS}" | head -n1)" || fail "missing ${var}"
  printf 'Authorization: Bearer %s\n' "${line#*=}" >"${DRILL_ROOT}/h-${who}"
}
token_header alice
token_header carol

api() {
  local base="$1" who="$2" method="$3" path="$4"
  local args=(-sS --noproxy '*' -o "${DRILL_ROOT}/body" -w '%{http_code}' -X "${method}" -H @"${DRILL_ROOT}/h-${who}")
  if [[ $# -ge 5 ]]; then
    args+=(-H 'Content-Type: application/json' --data "$5")
  fi
  curl "${args[@]}" "${base}/jev/api/v1${path}"
}

jget() {
  node -e '
    let v = JSON.parse(require("fs").readFileSync(0, "utf8"));
    for (const k of process.argv[1].split(".")) { if (k !== "") v = v == null ? undefined : v[k]; }
    if (v === undefined || v === null) process.exit(3);
    console.log(typeof v === "object" ? JSON.stringify(v) : String(v));
  ' "$1" <"${DRILL_ROOT}/body"
}

step 1/6 "在源临时目录启动 mockllm 与 jevgw（${BASE_SRC}）"
nohup "$JEV_BIN/mockllm" -addr "${MOCK_ADDR}" >"${DRILL_ROOT}/mockllm.log" 2>&1 &
echo $! >"${DRILL_ROOT}/mockllm.pid"
start_gateway "${SRC_DIR}" "${PORT_SRC}"
wait_ready "${BASE_SRC}" "${SRC_DIR}/jevgw.pid" "${SRC_DIR}/jevgw.log"

step 2/6 "写入 Alice 与 Carol 的 BYOK 连接并发起推理请求"
code="$(api "${BASE_SRC}" alice POST /me/connections "{\"name\":\"drill-alice\",\"kind\":\"self_hosted\",\"protocol\":\"openai_chat_completions\",\"base_url\":\"http://${MOCK_ADDR}/v1\",\"api_key\":\"sk-drill-alice-9999\",\"models\":[\"std-plus\"],\"model_tiers\":{\"std-plus\":\"std\"},\"supports\":{\"stream\":true,\"tools\":true,\"vision\":false,\"json\":true},\"context_window\":32768,\"max_output_tokens\":4096,\"pricing_known\":true,\"input_micro_usd_per_mtok\":100000,\"output_micro_usd_per_mtok\":400000,\"allow_auto\":true}")"
[[ "${code}" == 200 || "${code}" == 201 ]] || fail "alice create connection failed: HTTP ${code} $(cat "${DRILL_ROOT}/body")"
ALICE_CONN="$(jget connection.id)"
ALICE_MASK="$(jget connection.secret_masked)"

code="$(api "${BASE_SRC}" carol POST /me/connections "{\"name\":\"drill-carol\",\"kind\":\"self_hosted\",\"protocol\":\"openai_chat_completions\",\"base_url\":\"http://${MOCK_ADDR}/v1\",\"api_key\":\"sk-drill-carol-8888\",\"models\":[\"std-plus\"],\"model_tiers\":{\"std-plus\":\"strong\"},\"supports\":{\"stream\":true,\"tools\":false,\"vision\":false,\"json\":true},\"context_window\":32768,\"max_output_tokens\":4096,\"pricing_known\":false,\"allow_auto\":true}")"
[[ "${code}" == 200 || "${code}" == 201 ]] || fail "carol create connection failed: HTTP ${code} $(cat "${DRILL_ROOT}/body")"
CAROL_CONN="$(jget connection.id)"
CAROL_MASK="$(jget connection.secret_masked)"

code="$(curl -sS --noproxy '*' -D "${DRILL_ROOT}/hdr-a" -o "${DRILL_ROOT}/body" -w '%{http_code}' -H @"${DRILL_ROOT}/h-alice" \
  -H 'Content-Type: application/json' \
  --data "{\"model\":\"${ALICE_CONN}/std-plus\",\"stream\":false,\"messages\":[{\"role\":\"user\",\"content\":\"backup drill alice\"}]}" \
  "${BASE_SRC}/v1/chat/completions")"
[[ "${code}" == 200 ]] || fail "alice chat failed: HTTP ${code} $(cat "${DRILL_ROOT}/body")"
REQ_ALICE="$(grep -i '^x-jev-request-id:' "${DRILL_ROOT}/hdr-a" | head -n1 | cut -d' ' -f2- | tr -d '\r')"

code="$(curl -sS --noproxy '*' -D "${DRILL_ROOT}/hdr-c" -o "${DRILL_ROOT}/body" -w '%{http_code}' -H @"${DRILL_ROOT}/h-carol" \
  -H 'Content-Type: application/json' \
  --data "{\"model\":\"${CAROL_CONN}/std-plus\",\"stream\":false,\"messages\":[{\"role\":\"user\",\"content\":\"backup drill carol\"}]}" \
  "${BASE_SRC}/v1/chat/completions")"
[[ "${code}" == 200 ]] || fail "carol chat failed: HTTP ${code} $(cat "${DRILL_ROOT}/body")"
REQ_CAROL="$(grep -i '^x-jev-request-id:' "${DRILL_ROOT}/hdr-c" | head -n1 | cut -d' ' -f2- | tr -d '\r')"

step 3/6 "执行在线备份 jevctl backup"
SNAP_PATH="$("$JEV_BIN/jevctl" backup -db "${SRC_DIR}/jev.db" -out "${BACKUP_FILE}")"
[[ -f "${SNAP_PATH}" ]] || fail "backup snapshot missing: ${SNAP_PATH}"
SNAP_PERM="$(stat -f %Lp "${SNAP_PATH}" 2>/dev/null || stat -c %a "${SNAP_PATH}")"
[[ "${SNAP_PERM}" == 600 ]] || fail "backup snapshot must be 0600, got ${SNAP_PERM}"
log "    快照已生成：${SNAP_PATH}（perm=${SNAP_PERM}）"

step 4/6 "停止源 jevgw 进程"
stop_pid "${SRC_DIR}/jevgw.pid"

step 5/6 "将快照恢复到全新空目录 ${DST_DIR} 并于新端口 ${PORT_DST} 重启"
cp "${BACKUP_FILE}" "${DST_DIR}/jev.db"
chmod 600 "${DST_DIR}/jev.db"
rm -f "${DST_DIR}/jev.db-wal" "${DST_DIR}/jev.db-shm"
start_gateway "${DST_DIR}" "${PORT_DST}"
wait_ready "${BASE_DST}" "${DST_DIR}/jevgw.pid" "${DST_DIR}/jevgw.log"

step 6/6 "校验恢复后的连接掩码、历史请求可读性与零漂移账本"
code="$(api "${BASE_DST}" alice GET /me/connections)"
[[ "${code}" == 200 ]] || fail "restored alice connections failed: HTTP ${code}"
grep -q "${ALICE_MASK}" "${DRILL_ROOT}/body" || fail "alice masked secret ${ALICE_MASK} missing after restore"
grep -q 'sk-drill-alice-9999' "${DRILL_ROOT}/body" && fail "plaintext secret leaked after restore"

code="$(api "${BASE_DST}" carol GET /me/connections)"
[[ "${code}" == 200 ]] || fail "restored carol connections failed: HTTP ${code}"
grep -q "${CAROL_MASK}" "${DRILL_ROOT}/body" || fail "carol masked secret ${CAROL_MASK} missing after restore"

code="$(api "${BASE_DST}" alice GET "/requests/${REQ_ALICE}")"
[[ "${code}" == 200 ]] || fail "restored alice trace ${REQ_ALICE} unreadable: HTTP ${code}"

code="$(api "${BASE_DST}" carol GET "/requests/${REQ_CAROL}")"
[[ "${code}" == 200 ]] || fail "restored carol trace ${REQ_CAROL} unreadable: HTTP ${code}"

VERIFY_OUT="$("$JEV_BIN/jevctl" ledger verify -db "${DST_DIR}/jev.db")"
log "    ${VERIFY_OUT}"
echo "${VERIFY_OUT}" | grep -q 'drifts=0' || fail "restored ledger verify reported non-zero drifts: ${VERIFY_OUT}"

DRILL_DONE=1
log "备份恢复演练通过（连接掩码、历史请求与账本 drifts=0 全部验证成立）！"
