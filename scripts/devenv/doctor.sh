#!/usr/bin/env bash
# 检查隔离环境：每个工具都必须解析到 .devenv/ 内。
set -uo pipefail
# shellcheck source=activate.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/activate.sh"

fail=0
check() { # 参数：标签 路径或值
  local label="$1" value="$2"
  if [[ -z "$value" ]]; then
    printf '  %-14s MISSING\n' "$label"; return; fi
  case "$value" in
    "$JEV_DEVENV"/*) printf '  %-14s ok   %s\n' "$label" "${value#"$JEV_ROOT"/}" ;;
    *) printf '  %-14s LEAK %s\n' "$label" "$value"; fail=1 ;;
  esac
}

echo "isolated env: $JEV_DEVENV"
check node "$(command -v node || true)"
check npm "$(command -v npm || true)"
check go "$(command -v go || true)"
check spec-first "$(command -v spec-first || true)"
check python3 "$(command -v python3 || true)"
check npm-prefix "$(npm config get prefix 2>/dev/null)"
check npm-cache "$(npm config get cache 2>/dev/null)"
if command -v go >/dev/null 2>&1; then
  check GOROOT "$(go env GOROOT)"
  check GOPATH "$(go env GOPATH)"
  check GOMODCACHE "$(go env GOMODCACHE)"
  check GOCACHE "$(go env GOCACHE)"
  echo "  versions: $(node --version) / $(go version | awk '{print $3}') / python $(python3 -c 'import sys; print(".".join(map(str, sys.version_info[:3])))' 2>/dev/null || echo missing)"
fi
exit $fail
