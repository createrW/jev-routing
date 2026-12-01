#!/usr/bin/env bash
# 云端升级分平台配置文件初始化与脱敏就绪检查脚本。
#
# 用法：
#   ./scripts/dev/check-cloud-configs.sh --init   # 自动复制生成 0600 权限的 *.local.yaml 并生成本地随机加密密钥
#   ./scripts/dev/check-cloud-configs.sh          # 脱敏检查各平台配置完成度与本地 CLI 登录状态（绝不输出任何密钥）

source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
cd "${JEV_ROOT}"

INIT_MODE=0
CHECK_CLOUD_DONE=0
trap 'rc=$?; [[ "${CHECK_CLOUD_DONE}" == 1 ]] || exit $((rc == 0 ? 1 : rc))' EXIT

while [[ $# -gt 0 ]]; do
  case "$1" in
    --init)
      INIT_MODE=1
      shift
      ;;
    -h|--help)
      echo "用法: $0 [--init]" >&2
      CHECK_CLOUD_DONE=1
      exit 0
      ;;
    *)
      echo "[cloud-check] 未知参数：$1" >&2
      exit 2
      ;;
  esac
done

CLOUD_DIR="${JEV_ROOT}/config/cloud"
PLATFORMS=(cloudflare supabase upstash auth resend ai-gateway)

if [[ "${INIT_MODE}" == 1 ]]; then
  umask 077
  for name in "${PLATFORMS[@]}"; do
    ex="${CLOUD_DIR}/${name}.example.yaml"
    loc="${CLOUD_DIR}/${name}.local.yaml"
    [[ -f "${ex}" ]] || { echo "[cloud-check] FAIL: 缺少模板 ${ex}" >&2; exit 1; }
    if [[ ! -f "${loc}" ]]; then
      cp "${ex}" "${loc}"
      chmod 600 "${loc}"
      echo "[cloud-check] 已创建私有配置（0600）：config/cloud/${name}.local.yaml"
    else
      chmod 600 "${loc}"
    fi
  done

  python3 - "${CLOUD_DIR}" <<'PY'
import os, re, secrets, base64, sys

cloud_dir = sys.argv[1]

def fill_if_empty(path, key, new_val):
    text = open(path, "r", encoding="utf-8").read()
    pat = re.compile(rf'^({re.escape(key)}:\s*)""(\s*(?:#.*)?)$', re.M)
    new_text, count = pat.subn(lambda m: f'{m.group(1)}"{new_val}"{m.group(2)}', text, count=1)
    if count > 0:
        with open(path, "w", encoding="utf-8") as f:
            f.write(new_text)
        os.chmod(path, 0o600)
        return True
    return False

auth_secret = base64.b64encode(secrets.token_bytes(32)).decode("ascii")
if fill_if_empty(os.path.join(cloud_dir, "auth.local.yaml"), "better_auth_secret", auth_secret):
    print("[cloud-check] 已自动生成随机 32 字节密钥 -> config/cloud/auth.local.yaml (better_auth_secret)")

master_key = secrets.token_hex(32)
if fill_if_empty(os.path.join(cloud_dir, "ai-gateway.local.yaml"), "byok_master_key", master_key):
    print("[cloud-check] 已自动生成随机 64 位 Hex 主密钥 -> config/cloud/ai-gateway.local.yaml (byok_master_key)")
PY
fi

echo "[cloud-check] 检查本地私有云配置与 CLI 登录状态（全程脱敏，不回显密钥）..."

REAL_HOME="${JEV_REAL_HOME:-${HOME}}"
WRANGLER_AUTH=0
for cfg in \
  "${REAL_HOME}/Library/Preferences/.wrangler/config/default.toml" \
  "${REAL_HOME}/.config/.wrangler/config/default.toml" \
  "${REAL_HOME}/.wrangler/config/default.toml"; do
  if [[ -f "${cfg}" ]]; then
    WRANGLER_AUTH=1
    break
  fi
done
if [[ -n "${CLOUDFLARE_API_TOKEN:-}" ]]; then WRANGLER_AUTH=1; fi

SUPABASE_CLI_AUTH=0
if [[ -f "${REAL_HOME}/.supabase/access-token" || -n "${SUPABASE_ACCESS_TOKEN:-}" ]]; then
  SUPABASE_CLI_AUTH=1
fi

if [[ "${WRANGLER_AUTH}" == 1 ]]; then
  echo "[cloud-check] CLI[wrangler]: READY（已检测到本地 Cloudflare CLI OAuth 或 Token）"
else
  echo "[cloud-check] CLI[wrangler]: TODO（请执行 npx wrangler@latest login 进行浏览器授权）"
fi
if [[ "${SUPABASE_CLI_AUTH}" == 1 ]]; then
  echo "[cloud-check] CLI[supabase]: READY（已检测到本地 Supabase CLI 凭据）"
else
  echo "[cloud-check] CLI[supabase]: OPTIONAL_TODO（管理端可选执行 npx supabase@latest login）"
fi

python3 - "${CLOUD_DIR}" <<'PY'
import os, re, stat, sys

cloud_dir = sys.argv[1]

def parse_flat_and_one_level_yaml(path):
    """零依赖读取简单两级 YAML 的非空状态（仅返回是否非空与布尔值，绝不传出明文）。"""
    state = {}
    section = ""
    for raw in open(path, "r", encoding="utf-8"):
        no_comment = re.sub(r'\s+#.*$', '', raw.rstrip("\r\n"))
        if not no_comment.strip() or no_comment.lstrip().startswith("#"):
            continue
        indent = len(no_comment) - len(no_comment.lstrip(" "))
        stripped = no_comment.strip()
        if ":" not in stripped:
            continue
        k, v = stripped.split(":", 1)
        k = k.strip()
        v = v.strip()
        if indent == 0:
            if v == "":
                section = k
            else:
                section = ""
                state[k] = clean_scalar(v)
        elif section:
            state[f"{section}.{k}"] = clean_scalar(v)
    return state

def clean_scalar(v):
    if (v.startswith('"') and v.endswith('"')) or (v.startswith("'") and v.endswith("'")):
        return v[1:-1].strip()
    return v.strip()

specs = [
    ("cloudflare", True, ["account_id"]),
    ("supabase", True, ["project_ref", "session_pooler_url", "transaction_pooler_url"]),
    ("upstash", True, ["rest_url", "rest_token", "redis_tls_url"]),
    ("auth", True, ["better_auth_secret", "github_oauth.client_id", "github_oauth.client_secret"]),
    ("resend", False, ["api_key"]),
    ("ai-gateway", True, ["byok_master_key", "jev.api_key"]),
]

for name, required, keys in specs:
    path = os.path.join(cloud_dir, f"{name}.local.yaml")
    if not os.path.exists(path):
        print(f"[cloud-check] {name:10s}: MISSING（请先运行 $0 --init）")
        continue
    mode = stat.S_IMODE(os.stat(path).st_mode)
    perm_note = "0600" if mode == 0o600 else f"WARN_PERM_{oct(mode)}"
    st = parse_flat_and_one_level_yaml(path)
    if name == "resend" and st.get("enabled", "false").lower() != "true":
        print(f"[cloud-check] {name:10s}: OPTIONAL_DISABLED（perm={perm_note}，默认关闭不阻塞上线）")
        continue
    missing = [k for k in keys if not st.get(k)]
    if not missing:
        print(f"[cloud-check] {name:10s}: READY（perm={perm_note}，必填字段齐备）")
    else:
        print(f"[cloud-check] {name:10s}: TODO（perm={perm_note}，待填写：{', '.join(missing)}）")
PY

CHECK_CLOUD_DONE=1
