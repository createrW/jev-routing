#!/usr/bin/env bash
# 真实外部联调验证脚本模板（默认严禁发起任何会产生真实费用的外部请求）。
#
# 安全门禁（必须同时满足才允许执行真实外部调用）：
#   1. 显式设置 JEV_AUTHORIZE_REAL_SPEND=1
#   2. 传入合法的 --max-tokens（默认 64，硬上限 256）与 --budget-usd（默认 0.10，硬上限 0.50）
#   3. 通过专用变量显式传入真实目标凭据（脚本始终先清除宿主机 ANTHROPIC_API_KEY / OPENAI_API_KEY / JEV_TYPESAFE_API_KEY，防止误扣费）：
#        - JEV_REAL_ANTHROPIC_KEY（测试 claude-sonnet-4-6 / claude-opus-4-6）
#        - JEV_REAL_SELF_HOSTED_URL 与 JEV_REAL_SELF_HOSTED_MODEL（测试真实自部署 OpenAI 兼容端点）
#        - JEV_REAL_JEV_KEY（配合 config 中 jev.mode=real + jev.send_content=true）
#
# 用法示例（未授权时只打印指引并安全退出）：
#   scripts/dev/real-verify.sh
#   JEV_AUTHORIZE_REAL_SPEND=1 scripts/dev/real-verify.sh --target anthropic --max-tokens 64 --budget-usd 0.05

# 始终清除宿主机通用环境变量，防止在未显式指定专用真实凭据时意外产生费用。
unset ANTHROPIC_API_KEY OPENAI_API_KEY JEV_TYPESAFE_API_KEY

set -euo pipefail

MAX_TOKENS=64
BUDGET_USD="0.10"
TARGET="all"
BASE="${JEV_REAL_BASE:-http://127.0.0.1:8080}"
REAL_VERIFY_DONE=0

usage() {
  cat >&2 <<'EOF'
用法：scripts/dev/real-verify.sh [--target all|anthropic|self-hosted|jev] [--max-tokens N] [--budget-usd AMOUNT] [--base URL]

安全保护：
  - 必须显式设置环境变量 JEV_AUTHORIZE_REAL_SPEND=1，否则直接安全退出。
  - --max-tokens 默认 64，允许范围 1..256。
  - --budget-usd 默认 0.10（USD），硬上限 0.50（USD）。
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --target)
      TARGET="${2:-}"
      shift 2
      ;;
    --max-tokens)
      MAX_TOKENS="${2:-}"
      shift 2
      ;;
    --budget-usd)
      BUDGET_USD="${2:-}"
      shift 2
      ;;
    --base)
      BASE="${2:-}"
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

cleanup() {
  if [[ -n "${TMP_DIR:-}" && -d "${TMP_DIR}" ]]; then
    rm -rf "${TMP_DIR}"
  fi
}
trap 'rc=$?; cleanup; [[ "${REAL_VERIFY_DONE}" == 1 ]] || exit $((rc == 0 ? 1 : rc))' EXIT

if [[ "${JEV_AUTHORIZE_REAL_SPEND:-0}" != "1" ]]; then
  echo "[real-verify] 未检测到 JEV_AUTHORIZE_REAL_SPEND=1：已拦截全部真实外部请求，安全退出。"
  echo "[real-verify] 校验参数预览：target=${TARGET}, max_tokens=${MAX_TOKENS}, budget_usd=\$${BUDGET_USD}"
  echo "[real-verify] 如需执行真实外部联调，请确认预算上限后显式运行："
  echo "  JEV_AUTHORIZE_REAL_SPEND=1 $0 --target ${TARGET} --max-tokens ${MAX_TOKENS} --budget-usd ${BUDGET_USD}"
  REAL_VERIFY_DONE=1
  exit 0
fi

# 校验 --max-tokens 与预算上限（纯正数且不超过硬上限）。
if ! [[ "${MAX_TOKENS}" =~ ^[0-9]+$ ]] || (( MAX_TOKENS < 1 || MAX_TOKENS > 256 )); then
  echo "[real-verify] FAIL: --max-tokens 必须是 1..256 的整数（当前：${MAX_TOKENS}）" >&2
  exit 2
fi

if ! node -e '
  const b = Number(process.argv[1]);
  if (!Number.isFinite(b) || b <= 0 || b > 0.50) process.exit(1);
' "${BUDGET_USD}"; then
  echo "[real-verify] FAIL: --budget-usd 必须是 (0, 0.50] 范围内的美元数值（当前：${BUDGET_USD}）" >&2
  exit 2
fi

case "${TARGET}" in
  all|anthropic|self-hosted|jev) ;;
  *)
    echo "[real-verify] FAIL: 不支持的 --target=${TARGET}" >&2
    exit 2
    ;;
esac

# 需要已启动并授权的网关 bearer token（JEV_REAL_PRINCIPAL_TOKEN）
if [[ -z "${JEV_REAL_PRINCIPAL_TOKEN:-}" ]]; then
  echo "[real-verify] 未提供 JEV_REAL_PRINCIPAL_TOKEN，跳过远程网关调用，安全退出。" >&2
  REAL_VERIFY_DONE=1
  exit 1
fi

umask 077
TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/jev-real-verify.XXXXXX")"
printf 'Authorization: Bearer %s\n' "${JEV_REAL_PRINCIPAL_TOKEN}" >"${TMP_DIR}/auth.hdr"

echo "[real-verify] 已授权真实联调（target=${TARGET}, max_tokens=${MAX_TOKENS}, budget_cap=\$${BUDGET_USD}）"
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

if [[ "${TARGET}" == "all" || "${TARGET}" == "anthropic" ]]; then
  if [[ -z "${JEV_REAL_ANTHROPIC_KEY:-}" ]]; then
    echo "[real-verify] 跳过 Anthropic 验证：未设置 JEV_REAL_ANTHROPIC_KEY"
  else
    echo "[real-verify] 验证 Anthropic BYOK 连接（claude-sonnet-4-6，max_tokens=${MAX_TOKENS}）..."
    PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({name:"real-verify-anthropic",kind:"anthropic",protocol:"anthropic_messages",api_key:process.argv[1],models:["claude-sonnet-4-6"],model_tiers:{"claude-sonnet-4-6":"std"},allow_auto:false}))' "${JEV_REAL_ANTHROPIC_KEY}")"
    code="$(curl -sS --noproxy '*' -o "${TMP_DIR}/conn.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${PAYLOAD}" \
      "${BASE}/jev/api/v1/me/connections")"
    [[ "${code}" == 200 || "${code}" == 201 ]] || { echo "[real-verify] FAIL: 创建 Anthropic 连接失败 HTTP ${code}" >&2; exit 1; }
    CONN_ID="$(node -e 'const d=JSON.parse(require("fs").readFileSync(0,"utf8")); const id=d.connection?.id||d.id; if(!id) process.exit(1); console.log(id);' <"${TMP_DIR}/conn.json")"
    CHAT_PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({model:process.argv[1]+"/claude-sonnet-4-6",max_tokens:Number(process.argv[2]),stream:false,messages:[{role:"user",content:"Reply with OK only."}]}))' "${CONN_ID}" "${MAX_TOKENS}")"
    code="$(curl -sS --noproxy '*' -D "${TMP_DIR}/anth.hdr" -o "${TMP_DIR}/chat.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${CHAT_PAYLOAD}" \
      "${BASE}/v1/chat/completions")"
    [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: Anthropic 推理失败 HTTP ${code}" >&2; exit 1; }
    ANTH_REQ_ID="$(grep -i '^x-jev-request-id:' "${TMP_DIR}/anth.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    check_budget "${ANTH_REQ_ID}"
    echo "[real-verify] Anthropic 推理通过（conn=${CONN_ID}）"
  fi
fi

if [[ "${TARGET}" == "all" || "${TARGET}" == "self-hosted" ]]; then
  if [[ -z "${JEV_REAL_SELF_HOSTED_URL:-}" || -z "${JEV_REAL_SELF_HOSTED_MODEL:-}" ]]; then
    echo "[real-verify] 跳过自部署验证：未设置 JEV_REAL_SELF_HOSTED_URL 或 JEV_REAL_SELF_HOSTED_MODEL"
  else
    echo "[real-verify] 验证自部署端点（${JEV_REAL_SELF_HOSTED_MODEL}，max_tokens=${MAX_TOKENS}）..."
    SH_KEY="${JEV_REAL_SELF_HOSTED_KEY:-}"
    PAYLOAD="$(node -e 'const m=process.argv[3]; process.stdout.write(JSON.stringify({name:"real-verify-self",kind:"self_hosted",protocol:"openai_chat_completions",base_url:process.argv[1],api_key:process.argv[2],models:[m],model_tiers:{[m]:"std"},supports:{stream:true,tools:false,vision:false,json:false},context_window:32768,max_output_tokens:Number(process.argv[4]),pricing_known:false,allow_auto:false}))' "${JEV_REAL_SELF_HOSTED_URL}" "${SH_KEY}" "${JEV_REAL_SELF_HOSTED_MODEL}" "${MAX_TOKENS}")"
    code="$(curl -sS --noproxy '*' -o "${TMP_DIR}/sh.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${PAYLOAD}" \
      "${BASE}/jev/api/v1/me/connections")"
    [[ "${code}" == 200 || "${code}" == 201 ]] || { echo "[real-verify] FAIL: 创建自部署连接失败 HTTP ${code}" >&2; exit 1; }
    SH_ID="$(node -e 'const d=JSON.parse(require("fs").readFileSync(0,"utf8")); const id=d.connection?.id||d.id; if(!id) process.exit(1); console.log(id);' <"${TMP_DIR}/sh.json")"
    CHAT_PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({model:process.argv[1]+"/"+process.argv[2],max_tokens:Number(process.argv[3]),stream:false,messages:[{role:"user",content:"Reply with OK only."}]}))' "${SH_ID}" "${JEV_REAL_SELF_HOSTED_MODEL}" "${MAX_TOKENS}")"
    code="$(curl -sS --noproxy '*' -D "${TMP_DIR}/sh.hdr" -o "${TMP_DIR}/sh-chat.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${CHAT_PAYLOAD}" \
      "${BASE}/v1/chat/completions")"
    [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: 自部署推理失败 HTTP ${code}" >&2; exit 1; }
    SH_REQ_ID="$(grep -i '^x-jev-request-id:' "${TMP_DIR}/sh.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    check_budget "${SH_REQ_ID}"
    echo "[real-verify] 自部署端点验证通过（conn=${SH_ID}）"
  fi
fi

if [[ "${TARGET}" == "all" || "${TARGET}" == "jev" ]]; then
  if [[ -z "${JEV_REAL_JEV_KEY:-}" ]]; then
    echo "[real-verify] 跳过真实 Jev 验证：未设置 JEV_REAL_JEV_KEY（且服务端需启用 jev.mode=real 与 jev.send_content=true）"
  else
    echo "[real-verify] 发起受控 auto 请求检验真实 Jev 分类外发（max_tokens=${MAX_TOKENS}）..."
    CHAT_PAYLOAD="$(node -e 'process.stdout.write(JSON.stringify({model:"auto",max_tokens:Number(process.argv[1]),stream:false,messages:[{role:"user",content:"请用一句话解释什么是快速排序"}]}))' "${MAX_TOKENS}")"
    code="$(curl -sS --noproxy '*' -D "${TMP_DIR}/jev.hdr" -o "${TMP_DIR}/jev-chat.json" -w '%{http_code}' -X POST \
      -H @"${TMP_DIR}/auth.hdr" -H 'Content-Type: application/json' \
      --data "${CHAT_PAYLOAD}" \
      "${BASE}/v1/chat/completions")"
    [[ "${code}" == 200 ]] || { echo "[real-verify] FAIL: auto 推理失败 HTTP ${code}" >&2; exit 1; }
    JEV_REQ_ID="$(grep -i '^x-jev-request-id:' "${TMP_DIR}/jev.hdr" | head -n1 | cut -d' ' -f2- | tr -d '\r' || true)"
    check_budget "${JEV_REQ_ID}"
    echo "[real-verify] 真实 Jev 路由验证响应头：$(grep -i '^x-jev-' "${TMP_DIR}/jev.hdr" | tr '\r\n' ' ')"
  fi
fi

REAL_VERIFY_DONE=1
echo "[real-verify] 完成。"
