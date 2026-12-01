#!/usr/bin/env bash
# 真实外部联调验证脚本（支持 YAML 配置文件与环境变量两种模式，默认严禁发起任何会产生真实费用的外部请求）。
#
# 安全门禁（必须同时满足才允许执行真实外部调用）：
#   1. YAML 中 authorize_real_spend: true（或环境变量 JEV_AUTHORIZE_REAL_SPEND=1）
#   2. max_tokens 在 1..256（默认 64），budget_usd 在 (0, 0.50]（默认 0.10 USD）
#   3. 始终清除宿主通用环境变量 ANTHROPIC_API_KEY / OPENAI_API_KEY / JEV_TYPESAFE_API_KEY，防止误扣费；
#      真实凭据仅由私有 YAML（config/real-verify.local.yaml）或专用变量（JEV_REAL_*）提供。
#
# 用法示例（先复制并填写私有 YAML：cp config/real-verify.example.yaml config/real-verify.local.yaml）：
#   scripts/dev/real-verify.sh                                        # 若存在 config/real-verify.local.yaml 自动读取；未授权仅干跑
#   scripts/dev/real-verify.sh --config config/real-verify.local.yaml # 显式指定 YAML 配置文件
#   JEV_AUTHORIZE_REAL_SPEND=1 scripts/dev/real-verify.sh --target anthropic --max-tokens 64 --budget-usd 0.05

unset ANTHROPIC_API_KEY OPENAI_API_KEY JEV_TYPESAFE_API_KEY

source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
cd "${JEV_ROOT}"

MAX_TOKENS=64
BUDGET_USD="0.10"
TARGET="all"
BASE="${JEV_REAL_BASE:-http://127.0.0.1:8080}"
CFG_FILE=""
REAL_VERIFY_DONE=0
RUN_DIR=""
TMP_DIR=""

usage() {
  cat >&2 <<'EOF'
用法：
  scripts/dev/real-verify.sh [--config PATH] [--target all|anthropic|self-hosted|jev] [--max-tokens N] [--budget-usd AMOUNT] [--base URL]

说明：
  - 若存在 config/real-verify.local.yaml 且未传入 JEV_AUTHORIZE_REAL_SPEND=1 与 --config，脚本默认自动读取该私有 YAML。
  - 若 YAML 中 authorize_real_spend: false 且未设置 JEV_AUTHORIZE_REAL_SPEND=1，仅作配置校验与预览，安全退出。
  - gateway.auto_start: true 时会自动在隔离目录 .devenv/run-real-verify 启动干净 jevgw，验收结束后自动停止并清理临时密钥。
EOF
}

CLI_HAS_TARGET=0
CLI_HAS_MAX_TOKENS=0
CLI_HAS_BUDGET=0
CLI_HAS_BASE=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --config)
      CFG_FILE="${2:-}"
      shift 2
      ;;
    --target)
      TARGET="${2:-}"
      CLI_HAS_TARGET=1
      shift 2
      ;;
    --max-tokens)
      MAX_TOKENS="${2:-}"
      CLI_HAS_MAX_TOKENS=1
      shift 2
      ;;
    --budget-usd)
      BUDGET_USD="${2:-}"
      CLI_HAS_BUDGET=1
      shift 2
      ;;
    --base)
      BASE="${2:-}"
      CLI_HAS_BASE=1
      shift 2
      ;;
    -h|--help)
      usage
      REAL_VERIFY_DONE=1
      exit 0
      ;;
    *)
      echo "未知参数：$1" >&2
      usage
      exit 2
      ;;
  esac
done

stop_pid() {
  local pidf="$1"
  [[ -f "${pidf}" ]] || return 0
  local pid
  pid="$(cat "${pidf}" 2>/dev/null || true)"
  if [[ -n "${pid}" ]] && kill -0 "${pid}" 2>/dev/null; then
    kill -TERM "${pid}" 2>/dev/null || true
    for _ in $(seq 1 40); do
      kill -0 "${pid}" 2>/dev/null || break
      sleep 0.25
    done
    if kill -0 "${pid}" 2>/dev/null; then
      kill -KILL "${pid}" 2>/dev/null || true
    fi
  fi
  rm -f "${pidf}"
}

cleanup() {
  if [[ -n "${RUN_DIR}" ]]; then
    stop_pid "${RUN_DIR}/jevgw.pid"
  fi
  if [[ -n "${TMP_DIR}" && -d "${TMP_DIR}" ]]; then
    rm -rf "${TMP_DIR}"
  fi
}
trap 'rc=$?; cleanup; [[ "${REAL_VERIFY_DONE}" == 1 ]] || exit $((rc == 0 ? 1 : rc))' EXIT

# 未指定 --config 且未走纯环境变量授权，并且存在私有配置时，优先使用 config/real-verify.local.yaml。
if [[ -z "${CFG_FILE}" && "${JEV_AUTHORIZE_REAL_SPEND:-0}" != "1" && -z "${JEV_REAL_PRINCIPAL_TOKEN:-}" && -f "config/real-verify.local.yaml" ]]; then
  CFG_FILE="config/real-verify.local.yaml"
elif [[ -z "${CFG_FILE}" && -n "${JEV_REAL_VERIFY_CONFIG:-}" ]]; then
  CFG_FILE="${JEV_REAL_VERIFY_CONFIG}"
elif [[ -z "${CFG_FILE}" && -f "config/real-verify.local.yaml" && -z "${JEV_REAL_ANTHROPIC_KEY:-}" && -z "${JEV_REAL_SELF_HOSTED_URL:-}" && -z "${JEV_REAL_JEV_KEY:-}" ]]; then
  CFG_FILE="config/real-verify.local.yaml"
fi

umask 077
TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/jev-real-verify.XXXXXX")"

AUTH_SPEND="${JEV_AUTHORIZE_REAL_SPEND:-0}"
GATEWAY_AUTO_START=0
GATEWAY_PORT=18980
JEV_TOKEN="${JEV_REAL_PRINCIPAL_TOKEN:-}"

ANTH_EN=0
ANTH_KEY="${JEV_REAL_ANTHROPIC_KEY:-}"
ANTH_BASE="https://api.anthropic.com"
ANTH_MODELS_JSON='["claude-sonnet-4-6"]'
ANTH_MODEL="claude-sonnet-4-6"

SH_EN=0
SH_BASE="${JEV_REAL_SELF_HOSTED_URL:-}"
SH_MODEL="${JEV_REAL_SELF_HOSTED_MODEL:-}"
SH_KEY="${JEV_REAL_SELF_HOSTED_KEY:-}"
SH_TIER="std"
SH_PRICING_KNOWN="false"
SH_IN_PRICE="0"
SH_OUT_PRICE="0"

JEV_EN=0
JEV_KEY="${JEV_REAL_JEV_KEY:-}"

if [[ -n "${JEV_REAL_ANTHROPIC_KEY:-}" ]]; then ANTH_EN=1; fi
if [[ -n "${JEV_REAL_SELF_HOSTED_URL:-}" && -n "${JEV_REAL_SELF_HOSTED_MODEL:-}" ]]; then SH_EN=1; fi
if [[ -n "${JEV_REAL_JEV_KEY:-}" ]]; then JEV_EN=1; fi

if [[ -n "${CFG_FILE}" ]]; then
  [[ -f "${CFG_FILE}" ]] || { echo "[real-verify] FAIL: 找不到配置文件 ${CFG_FILE}" >&2; exit 2; }
  [[ -x "${JEV_BIN}/jevctl" ]] || "${JEV_ROOT}/scripts/dev/build.sh"
  CFG_JSON="${TMP_DIR}/rv.json"
  OVERLAY_JEV="${TMP_DIR}/jev.overlay.yaml"
  "${JEV_BIN}/jevctl" real-verify-config -file "${CFG_FILE}" -out-json "${CFG_JSON}" -base-jev config/jev.example.yaml -out-jev "${OVERLAY_JEV}"

  eval "$(node -e '
    const c = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"));
    const sh = (k, v) => `${k}=${JSON.stringify(String(v ?? ""))}`;
    const lines = [
      sh("CFG_AUTH", c.authorize_real_spend ? "1" : "0"),
      sh("CFG_BUDGET", c.budget_usd),
      sh("CFG_MAX_TOKENS", c.max_tokens),
      sh("CFG_TARGET", c.target),
      sh("CFG_AUTO_START", c.gateway?.auto_start ? "1" : "0"),
      sh("CFG_PORT", c.gateway?.port || 18980),
      sh("CFG_BASE", c.gateway?.base_url || ""),
      sh("CFG_TOKEN", c.gateway?.principal_token || ""),
      sh("ANTH_EN", c.anthropic?.enabled ? "1" : "0"),
      sh("ANTH_KEY", c.anthropic?.api_key || ""),
      sh("ANTH_BASE", c.anthropic?.base_url || "https://api.anthropic.com"),
      sh("ANTH_MODELS_JSON", JSON.stringify(c.anthropic?.models || ["claude-sonnet-4-6"])),
      sh("ANTH_MODEL", c.anthropic?.test_model || "claude-sonnet-4-6"),
      sh("SH_EN", c.self_hosted?.enabled ? "1" : "0"),
      sh("SH_BASE", c.self_hosted?.base_url || ""),
      sh("SH_MODEL", c.self_hosted?.model || ""),
      sh("SH_KEY", c.self_hosted?.api_key || ""),
      sh("SH_TIER", c.self_hosted?.tier || "std"),
      sh("SH_PRICING_KNOWN", c.self_hosted?.pricing_known ? "true" : "false"),
      sh("SH_IN_PRICE", c.self_hosted?.input_micro_usd_per_mtok || 0),
      sh("SH_OUT_PRICE", c.self_hosted?.output_micro_usd_per_mtok || 0),
      sh("JEV_EN", c.jev?.enabled ? "1" : "0"),
      sh("JEV_KEY", c.jev?.api_key || "")
    ];
    process.stdout.write(lines.join("\n") + "\n");
  ' "${CFG_JSON}")"

  if [[ "${CFG_AUTH}" == "1" ]]; then AUTH_SPEND="1"; fi
  if [[ "${CLI_HAS_TARGET}" == "0" ]]; then TARGET="${CFG_TARGET}"; fi
  if [[ "${CLI_HAS_MAX_TOKENS}" == "0" ]]; then MAX_TOKENS="${CFG_MAX_TOKENS}"; fi
  if [[ "${CLI_HAS_BUDGET}" == "0" ]]; then BUDGET_USD="${CFG_BUDGET}"; fi
  GATEWAY_AUTO_START="${CFG_AUTO_START}"
  GATEWAY_PORT="${CFG_PORT}"
  if [[ "${CLI_HAS_BASE}" == "0" && -n "${CFG_BASE}" ]]; then BASE="${CFG_BASE}"; fi
  if [[ -z "${JEV_TOKEN}" && -n "${CFG_TOKEN}" ]]; then JEV_TOKEN="${CFG_TOKEN}"; fi
fi

if [[ "${AUTH_SPEND}" != "1" ]]; then
  echo "[real-verify] 未授权实际消费（authorize_real_spend != true 且 JEV_AUTHORIZE_REAL_SPEND != 1）：已拦截全部真实外部请求，安全退出。"
  echo "[real-verify] 当前配置预览：config=${CFG_FILE:-env} target=${TARGET} max_tokens=${MAX_TOKENS} budget_usd=\$${BUDGET_USD} auto_start=${GATEWAY_AUTO_START}"
  echo "[real-verify]     启用开关状态：anthropic=${ANTH_EN} self_hosted=${SH_EN} jev=${JEV_EN}"
  echo "[real-verify] 如需执行真实外部联调："
  echo "  1) 编辑 ${CFG_FILE:-config/real-verify.local.yaml}，填入对应凭据并将 authorize_real_spend 设为 true"
  echo "  2) 再次运行：$0${CFG_FILE:+ --config ${CFG_FILE}}"
  REAL_VERIFY_DONE=1
  exit 0
fi

if ! [[ "${MAX_TOKENS}" =~ ^[0-9]+$ ]] || (( MAX_TOKENS < 1 || MAX_TOKENS > 256 )); then
  echo "[real-verify] FAIL: max_tokens 必须是 1..256 的整数（当前：${MAX_TOKENS}）" >&2
  exit 2
fi

if ! node -e 'const b = Number(process.argv[1]); if (!Number.isFinite(b) || b <= 0 || b > 0.50) process.exit(1);' "${BUDGET_USD}"; then
  echo "[real-verify] FAIL: budget_usd 必须是 (0, 0.50] 范围内的美元数值（当前：${BUDGET_USD}）" >&2
  exit 2
fi

case "${TARGET}" in
  all|anthropic|self-hosted|jev) ;;
  *)
    echo "[real-verify] FAIL: 不支持的 target=${TARGET}" >&2
    exit 2
    ;;
esac

if [[ "${GATEWAY_AUTO_START}" == "1" ]]; then
  [[ -x "${JEV_BIN}/jevgw" && -x "${JEV_BIN}/jevctl" ]] || "${JEV_ROOT}/scripts/dev/build.sh"
  RUN_DIR="${JEV_DEVENV}/run-real-verify"
  rm -rf "${RUN_DIR}"
  mkdir -p "${RUN_DIR}/bifrost"
  JEV_YAML_TO_USE="${TMP_DIR}/jev.overlay.yaml"
  [[ -f "${JEV_YAML_TO_USE}" ]] || JEV_YAML_TO_USE="config/jev.example.yaml"
  cp "${JEV_YAML_TO_USE}" "${RUN_DIR}/jev.yaml"
  chmod 600 "${RUN_DIR}/jev.yaml"

  JEV_INCLUDE_BYOK_MASTER_KEY=1 "${JEV_ROOT}/scripts/dev/ensure-secrets.sh" "${RUN_DIR}/secrets.env" "${JEV_BIN}/jevctl" "${RUN_DIR}/jev.yaml"
  BASE="http://127.0.0.1:${GATEWAY_PORT}"
  if [[ -z "${JEV_TOKEN}" ]]; then
    JEV_TOKEN="$(grep '^JEV_TOKEN_ALICE=' "${RUN_DIR}/secrets.env" | head -n1 | cut -d= -f2-)"
  fi

  export HOME="${JEV_DEVENV}/home" XDG_CONFIG_HOME="${JEV_DEVENV}/home/.config" XDG_CACHE_HOME="${JEV_DEVENV}/home/.cache" XDG_DATA_HOME="${JEV_DEVENV}/home/.local/share"
  mkdir -p "${XDG_CONFIG_HOME}" "${XDG_CACHE_HOME}" "${XDG_DATA_HOME}"

  echo "[real-verify] 启动隔离真实联调网关 ${BASE}（目录：.devenv/run-real-verify，jev_real=${JEV_EN}）..."
  (
    set -a
    # shellcheck disable=SC1090
    source "${RUN_DIR}/secrets.env"
    set +a
    if [[ "${JEV_EN}" == "1" && -n "${JEV_KEY}" ]]; then
      export JEV_TYPESAFE_API_KEY="${JEV_KEY}"
    fi
    exec nohup "${JEV_BIN}/jevgw" -app-dir "${RUN_DIR}/bifrost" -db "${RUN_DIR}/jev.db" \
      -config "${RUN_DIR}/jev.yaml" -models config/models.yaml -port "${GATEWAY_PORT}" >"${RUN_DIR}/jevgw.log" 2>&1
  ) &
  echo $! >"${RUN_DIR}/jevgw.pid"

  code="000"
  for _ in $(seq 1 120); do
    code="$(curl -sS --noproxy '*' -o /dev/null -w '%{http_code}' "${BASE}/jev/readyz" 2>/dev/null || echo '000')"
    [[ "${code}" == 200 ]] && break
    if ! kill -0 "$(cat "${RUN_DIR}/jevgw.pid")" 2>/dev/null; then
      tail -n 30 "${RUN_DIR}/jevgw.log" >&2 || true
      echo "[real-verify] FAIL: jevgw 启动意外退出" >&2
      exit 1
    fi
    sleep 0.5
  done
  [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: jevgw 60s 内未就绪（HTTP ${code}）" >&2; exit 1; }
elif [[ -z "${JEV_TOKEN}" ]]; then
  echo "[real-verify] FAIL: auto_start=false 时必须提供 gateway.principal_token 或环境变量 JEV_REAL_PRINCIPAL_TOKEN" >&2
  exit 2
fi

printf 'Authorization: Bearer %s\n' "${JEV_TOKEN}" >"${TMP_DIR}/auth.hdr"
BASE="${BASE%/}"

echo "[real-verify] 已授权真实联调（target=${TARGET}, base=${BASE}, max_tokens=${MAX_TOKENS}, budget_cap=\$${BUDGET_USD}）"
BUDGET_MICROS="$(node -e 'console.log(Math.round(Number(process.argv[1]) * 1e6))' "${BUDGET_USD}")"
SPENT_MICROS=0

check_budget() {
  local req_id="$1"
  [[ -n "${req_id}" ]] || return 0
  local code trace_cost
  code="$(curl -sS --noproxy '*' -o "${TMP_DIR}/trace.json" -w '%{http_code}' -H @"${TMP_DIR}/auth.hdr" "${BASE}/jev/api/v1/requests/${req_id}")"
  [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: 查询请求追踪 ${req_id} 失败 HTTP ${code}" >&2; exit 1; }
  trace_cost="$(node -e 'const d = JSON.parse(require("fs").readFileSync(0,"utf8")); console.log(d.trace?.cost_micros ?? 0)' <"${TMP_DIR}/trace.json")"
  SPENT_MICROS=$((SPENT_MICROS + trace_cost))
  if (( SPENT_MICROS > BUDGET_MICROS )); then
    echo "[real-verify] FAIL: 累计实耗 ${SPENT_MICROS} micro-USD 超出预算上限 ${BUDGET_MICROS} micro-USD" >&2
    exit 1
  fi
  echo "[real-verify]     追踪核对：req=${req_id} 本次=${trace_cost}µ$ 累计=${SPENT_MICROS}/${BUDGET_MICROS}µ$"
}

AUTO_ALLOWED=false
if [[ "${JEV_EN}" == "1" && ( "${TARGET}" == "all" || "${TARGET}" == "jev" ) ]]; then
  AUTO_ALLOWED=true
fi

if [[ "${TARGET}" == "all" || "${TARGET}" == "anthropic" ]]; then
  if [[ "${ANTH_EN}" != "1" || -z "${ANTH_KEY}" ]]; then
    echo "[real-verify] 跳过 Anthropic 验证：未启用或未配置 api_key"
  else
    echo "[real-verify] [Anthropic] 创建连接并验证 ${ANTH_MODEL}（max_tokens=${MAX_TOKENS}）..."
    PAYLOAD="$(node -e '
      const models = JSON.parse(process.argv[3]);
      const tiers = {};
      for (const m of models) tiers[m] = m.includes("opus") ? "strong" : "std";
      process.stdout.write(JSON.stringify({
        name: "real-verify-anthropic-" + Date.now(),
        kind: "anthropic",
        protocol: "anthropic_messages",
        base_url: process.argv[1],
        api_key: process.argv[2],
        models,
        model_tiers: tiers,
        allow_auto: process.argv[4] === "true"
      }));
    ' "${ANTH_BASE}" "${ANTH_KEY}" "${ANTH_MODELS_JSON}" "${AUTO_ALLOWED}")"
    printf '%s' "${PAYLOAD}" >"${TMP_DIR}/anth-conn-req.json"
    code="$(curl -sS --noproxy '*' -o "${TMP_DIR}/conn.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data-binary @"${TMP_DIR}/anth-conn-req.json" \
      "${BASE}/jev/api/v1/me/connections")"
    [[ "${code}" == 200 || "${code}" == 201 ]] || { echo "[real-verify] FAIL: 创建 Anthropic 连接失败 HTTP ${code} $(cat "${TMP_DIR}/conn.json")" >&2; exit 1; }
    CONN_ID="$(node -e 'const d=JSON.parse(require("fs").readFileSync(0,"utf8")); const id=d.connection?.id||d.id; if(!id) process.exit(1); console.log(id);' <"${TMP_DIR}/conn.json")"
    CHAT_PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({model:process.argv[1]+"/"+process.argv[2],max_tokens:Number(process.argv[3]),stream:false,messages:[{role:"user",content:"Reply with OK only."}]}))' "${CONN_ID}" "${ANTH_MODEL}" "${MAX_TOKENS}")"
    code="$(curl -sS --noproxy '*' -D "${TMP_DIR}/anth.hdr" -o "${TMP_DIR}/chat.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${CHAT_PAYLOAD}" \
      "${BASE}/v1/chat/completions")"
    [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: Anthropic 推理失败 HTTP ${code} $(cat "${TMP_DIR}/chat.json")" >&2; exit 1; }
    ANTH_REQ_ID="$(grep -i '^x-jev-request-id:' "${TMP_DIR}/anth.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    check_budget "${ANTH_REQ_ID}"
    echo "[real-verify] [Anthropic] 推理通过（conn=${CONN_ID} model=${ANTH_MODEL}）"

    SSE_MAX_TOKENS=$(( MAX_TOKENS < 32 ? MAX_TOKENS : 32 ))
    SSE_PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({model:process.argv[1]+"/"+process.argv[2],max_tokens:Number(process.argv[3]),stream:true,messages:[{role:"user",content:"Reply with OK."}]}))' "${CONN_ID}" "${ANTH_MODEL}" "${SSE_MAX_TOKENS}")"
    code="$(curl -sS --noproxy '*' -D "${TMP_DIR}/anth-sse.hdr" -o "${TMP_DIR}/anth-sse.txt" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${SSE_PAYLOAD}" \
      "${BASE}/v1/chat/completions")"
    [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: Anthropic SSE 流式失败 HTTP ${code} $(cat "${TMP_DIR}/anth-sse.txt")" >&2; exit 1; }
    grep -q 'data: ' "${TMP_DIR}/anth-sse.txt" || { echo "[real-verify] FAIL: Anthropic SSE 响应缺少 data 帧" >&2; exit 1; }
    grep -q '\[DONE\]' "${TMP_DIR}/anth-sse.txt" || { echo "[real-verify] FAIL: Anthropic SSE 响应缺少 [DONE] 结束标志" >&2; exit 1; }
    ANTH_SSE_REQ_ID="$(grep -i '^x-jev-request-id:' "${TMP_DIR}/anth-sse.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    check_budget "${ANTH_SSE_REQ_ID}"
    echo "[real-verify] [Anthropic] SSE 流式验证通过（model=${ANTH_MODEL}）"

    EXTRA_MODELS="$(node -e 'JSON.parse(process.argv[1]).filter(m => m !== process.argv[2]).forEach(m => console.log(m))' "${ANTH_MODELS_JSON}" "${ANTH_MODEL}")"
    while IFS= read -r EXTRA_MODEL; do
      [[ -z "${EXTRA_MODEL}" ]] && continue
      echo "[real-verify] [Anthropic] 核对已配置其余模型 ${EXTRA_MODEL}（max_tokens=${SSE_MAX_TOKENS}）..."
      EXTRA_PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({model:process.argv[1]+"/"+process.argv[2],max_tokens:Number(process.argv[3]),stream:false,messages:[{role:"user",content:"Reply with OK only."}]}))' "${CONN_ID}" "${EXTRA_MODEL}" "${SSE_MAX_TOKENS}")"
      code="$(curl -sS --noproxy '*' -D "${TMP_DIR}/anth-extra.hdr" -o "${TMP_DIR}/anth-extra.json" -w '%{http_code}' -X POST \
        -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
        --data "${EXTRA_PAYLOAD}" \
        "${BASE}/v1/chat/completions")"
      EXTRA_REQ_ID="$(grep -i '^x-jev-request-id:' "${TMP_DIR}/anth-extra.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
      if [[ "${code}" == 200 ]]; then
        [[ -n "${EXTRA_REQ_ID}" ]] && check_budget "${EXTRA_REQ_ID}"
        echo "[real-verify] [Anthropic] 其余已配置模型验证通过（conn=${CONN_ID} model=${EXTRA_MODEL}）"
      elif [[ "${code}" == 400 || "${code}" == 403 || "${code}" == 404 ]]; then
        [[ -n "${EXTRA_REQ_ID}" ]] && check_budget "${EXTRA_REQ_ID}"
        echo "[real-verify] [Anthropic] 注意：模型 ${EXTRA_MODEL} 返回 HTTP ${code}（当前账号可能未开通或不可用，继续其余检查）"
      else
        echo "[real-verify] FAIL: Anthropic 模型 ${EXTRA_MODEL} 检查返回异常 HTTP ${code} $(cat "${TMP_DIR}/anth-extra.json")" >&2
        exit 1
      fi
    done <<< "${EXTRA_MODELS}"
  fi
fi

if [[ "${TARGET}" == "all" || "${TARGET}" == "self-hosted" ]]; then
  if [[ "${SH_EN}" != "1" || -z "${SH_BASE}" || -z "${SH_MODEL}" ]]; then
    echo "[real-verify] 跳过自部署验证：未启用或未配置 base_url / model"
  else
    echo "[real-verify] [Self-Hosted] 创建连接并验证 ${SH_MODEL}（max_tokens=${MAX_TOKENS}）..."
    PAYLOAD="$(node -e '
      const m = process.argv[3];
      const pricingKnown = process.argv[5] === "true";
      const obj = {
        name: "real-verify-self-" + Date.now(),
        kind: "self_hosted",
        protocol: "openai_chat_completions",
        base_url: process.argv[1],
        api_key: process.argv[2],
        models: [m],
        model_tiers: { [m]: process.argv[4] },
        supports: { stream: true, tools: false, vision: false, json: false },
        context_window: 32768,
        max_output_tokens: Number(process.argv[8]),
        pricing_known: pricingKnown,
        allow_auto: process.argv[9] === "true"
      };
      if (pricingKnown) {
        obj.input_micro_usd_per_mtok = Number(process.argv[6]);
        obj.output_micro_usd_per_mtok = Number(process.argv[7]);
      }
      process.stdout.write(JSON.stringify(obj));
    ' "${SH_BASE}" "${SH_KEY}" "${SH_MODEL}" "${SH_TIER}" "${SH_PRICING_KNOWN}" "${SH_IN_PRICE}" "${SH_OUT_PRICE}" "${MAX_TOKENS}" "${AUTO_ALLOWED}")"
    printf '%s' "${PAYLOAD}" >"${TMP_DIR}/sh-conn-req.json"
    code="$(curl -sS --noproxy '*' -o "${TMP_DIR}/sh.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data-binary @"${TMP_DIR}/sh-conn-req.json" \
      "${BASE}/jev/api/v1/me/connections")"
    [[ "${code}" == 200 || "${code}" == 201 ]] || { echo "[real-verify] FAIL: 创建自部署连接失败 HTTP ${code} $(cat "${TMP_DIR}/sh.json")" >&2; exit 1; }
    SH_ID="$(node -e 'const d=JSON.parse(require("fs").readFileSync(0,"utf8")); const id=d.connection?.id||d.id; if(!id) process.exit(1); console.log(id);' <"${TMP_DIR}/sh.json")"
    CHAT_PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({model:process.argv[1]+"/"+process.argv[2],max_tokens:Number(process.argv[3]),stream:false,messages:[{role:"user",content:"Reply with OK only."}]}))' "${SH_ID}" "${SH_MODEL}" "${MAX_TOKENS}")"
    code="$(curl -sS --noproxy '*' -D "${TMP_DIR}/sh.hdr" -o "${TMP_DIR}/sh-chat.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${CHAT_PAYLOAD}" \
      "${BASE}/v1/chat/completions")"
    [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: 自部署推理失败 HTTP ${code} $(cat "${TMP_DIR}/sh-chat.json")" >&2; exit 1; }
    SH_REQ_ID="$(grep -i '^x-jev-request-id:' "${TMP_DIR}/sh.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    check_budget "${SH_REQ_ID}"
    echo "[real-verify] [Self-Hosted] 端点验证通过（conn=${SH_ID} model=${SH_MODEL}）"

    SSE_MAX_TOKENS=$(( MAX_TOKENS < 32 ? MAX_TOKENS : 32 ))
    SH_SSE_PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({model:process.argv[1]+"/"+process.argv[2],max_tokens:Number(process.argv[3]),stream:true,messages:[{role:"user",content:"Reply with OK."}]}))' "${SH_ID}" "${SH_MODEL}" "${SSE_MAX_TOKENS}")"
    code="$(curl -sS --noproxy '*' -D "${TMP_DIR}/sh-sse.hdr" -o "${TMP_DIR}/sh-sse.txt" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${SH_SSE_PAYLOAD}" \
      "${BASE}/v1/chat/completions")"
    [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: 自部署 SSE 流式失败 HTTP ${code} $(cat "${TMP_DIR}/sh-sse.txt")" >&2; exit 1; }
    grep -q 'data: ' "${TMP_DIR}/sh-sse.txt" || { echo "[real-verify] FAIL: 自部署 SSE 响应缺少 data 帧" >&2; exit 1; }
    SH_SSE_REQ_ID="$(grep -i '^x-jev-request-id:' "${TMP_DIR}/sh-sse.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    check_budget "${SH_SSE_REQ_ID}"
    echo "[real-verify] [Self-Hosted] SSE 流式验证通过（model=${SH_MODEL}）"
  fi
fi

if [[ "${TARGET}" == "all" || "${TARGET}" == "jev" ]]; then
  if [[ "${JEV_EN}" != "1" || -z "${JEV_KEY}" ]]; then
    echo "[real-verify] 跳过真实 Jev 验证：未启用或未设置 jev.api_key"
  else
    echo "[real-verify] [Jev] 发起受控 auto 请求检验真实 TypeSafe Jev 分类外发（max_tokens=${MAX_TOKENS}）..."
    CHAT_PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({model:"auto",max_tokens:Number(process.argv[1]),stream:false,messages:[{role:"user",content:"请用一句话解释什么是快速排序"}]}))' "${MAX_TOKENS}")"
    code="$(curl -sS --noproxy '*' -D "${TMP_DIR}/jev.hdr" -o "${TMP_DIR}/jev-chat.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${CHAT_PAYLOAD}" \
      "${BASE}/v1/chat/completions")"
    [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: auto 推理失败 HTTP ${code} $(cat "${TMP_DIR}/jev-chat.json")" >&2; exit 1; }
    JEV_REQ_ID="$(grep -i '^x-jev-request-id:' "${TMP_DIR}/jev.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    ROUTE_SRC="$(grep -i '^x-jev-route-source:' "${TMP_DIR}/jev.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    echo "[real-verify] [Jev] 响应头：source=${ROUTE_SRC} served=$(grep -i '^x-jev-served-model:' "${TMP_DIR}/jev.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    if [[ "${ROUTE_SRC}" != "jev" ]]; then
      echo "[real-verify] FAIL: 期望 x-jev-route-source=jev，实际为 ${ROUTE_SRC}（可能 Jev Key 无效、网络超时回退了 static_fallback 或网关未加载 real 配置）" >&2
      exit 1
    fi
    check_budget "${JEV_REQ_ID}"

    CX_MAX_TOKENS=$(( MAX_TOKENS < 128 ? MAX_TOKENS : 128 ))
    echo "[real-verify] [Jev] 发起复杂推理 auto 请求检验真实高阶路由分流（max_tokens=${CX_MAX_TOKENS}）..."
    CX_PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({model:"auto",max_tokens:Number(process.argv[1]),stream:false,messages:[{role:"user",content:"Prove by contradiction that sqrt(2) is irrational in 3 concise sentences."}]}))' "${CX_MAX_TOKENS}")"
    code="$(curl -sS --noproxy '*' -D "${TMP_DIR}/jev-cx.hdr" -o "${TMP_DIR}/jev-cx.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${CX_PAYLOAD}" \
      "${BASE}/v1/chat/completions")"
    [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: 复杂推理 auto 请求失败 HTTP ${code} $(cat "${TMP_DIR}/jev-cx.json")" >&2; exit 1; }
    CX_REQ_ID="$(grep -i '^x-jev-request-id:' "${TMP_DIR}/jev-cx.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    CX_ROUTE_SRC="$(grep -i '^x-jev-route-source:' "${TMP_DIR}/jev-cx.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    CX_SERVED="$(grep -i '^x-jev-served-model:' "${TMP_DIR}/jev-cx.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    echo "[real-verify] [Jev] 响应头(复杂推理)：source=${CX_ROUTE_SRC} served=${CX_SERVED}"
    if [[ "${CX_ROUTE_SRC}" != "jev" ]]; then
      echo "[real-verify] FAIL: 复杂推理期望 x-jev-route-source=jev，实际为 ${CX_ROUTE_SRC}" >&2
      exit 1
    fi
    check_budget "${CX_REQ_ID}"
  fi
fi

if [[ -n "${RUN_DIR}" && -f "${RUN_DIR}/jev.db" ]]; then
  VERIFY_OUT="$("${JEV_BIN}/jevctl" ledger verify -db "${RUN_DIR}/jev.db")"
  echo "[real-verify] 账本校验：${VERIFY_OUT}"
  echo "${VERIFY_OUT}" | grep -q 'drifts=0' || { echo "[real-verify] FAIL: 账本校验出现非零漂移：${VERIFY_OUT}" >&2; exit 1; }
fi

REAL_VERIFY_DONE=1
echo "[real-verify] 全部已启用真实联调项验证通过（总计消耗 ${SPENT_MICROS}/${BUDGET_MICROS} micro-USD）！"
