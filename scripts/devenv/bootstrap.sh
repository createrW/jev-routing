#!/usr/bin/env bash
# 在 .devenv/ 下创建或刷新项目隔离环境。
#
#   scripts/devenv/bootstrap.sh            # node + go + python + spec-first
#   scripts/devenv/bootstrap.sh node go    # 只安装指定组件
#
# 所有下载都按 scripts/devenv/versions.env 中的 sha256 校验。
# 幂等：已安装且版本正确的组件会跳过。
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
DEVENV="$ROOT/.devenv"
# shellcheck source=versions.env
source "$HERE/versions.env"

if [[ "$(uname -s)" != "Darwin" || "$(uname -m)" != "arm64" ]]; then
  echo "bootstrap.sh currently pins darwin-arm64 archives; add your platform to versions.env" >&2
  exit 2
fi

mkdir -p "$DEVENV"/{bin,downloads,gopath,gocache,npm-prefix,npm-cache,home,research,tmp}
touch "$DEVENV/npmrc" "$DEVENV/go.env"

fetch_verified() { # 参数：url sha256 目标路径
  local url="$1" sha="$2" dest="$3"
  if [[ -f "$dest" ]] && echo "$sha  $dest" | shasum -a 256 -c - >/dev/null 2>&1; then
    return 0
  fi
  echo "  downloading $url"
  curl -fL --retry 3 -o "$dest.part" "$url"
  echo "$sha  $dest.part" | shasum -a 256 -c - >/dev/null || {
    echo "sha256 mismatch for $url" >&2; rm -f "$dest.part"; exit 1; }
  mv "$dest.part" "$dest"
}

install_node() {
  if [[ -x "$DEVENV/node/bin/node" ]] && [[ "$("$DEVENV/node/bin/node" --version)" == "v$NODE_VERSION" ]]; then
    echo "node v$NODE_VERSION already installed"; return; fi
  echo "installing node v$NODE_VERSION"
  local tgz="$DEVENV/downloads/$NODE_DIST.tar.gz"
  fetch_verified "$NODE_URL" "$NODE_SHA256" "$tgz"
  rm -rf "$DEVENV/node" "$DEVENV/$NODE_DIST"
  tar -xzf "$tgz" -C "$DEVENV"
  mv "$DEVENV/$NODE_DIST" "$DEVENV/node"
}

install_go() {
  if [[ -x "$DEVENV/go/bin/go" ]] && "$DEVENV/go/bin/go" version | grep -q "go$GO_VERSION "; then
    echo "go $GO_VERSION already installed"; return; fi
  echo "installing go $GO_VERSION"
  local tgz="$DEVENV/downloads/go$GO_VERSION.darwin-arm64.tar.gz"
  fetch_verified "$GO_URL" "$GO_SHA256" "$tgz"
  rm -rf "$DEVENV/go"
  tar -xzf "$tgz" -C "$DEVENV"   # 压缩包根目录是 go/
}

install_python() {
  local py="$DEVENV/tools/python/bin/python3"
  if [[ -x "$py" ]] && [[ "$("$py" -c 'import sys; print(".".join(map(str, sys.version_info[:3])))')" == "$PYTHON_VERSION" ]]; then
    echo "python $PYTHON_VERSION already installed"; return; fi
  echo "installing python $PYTHON_VERSION"
  local tgz="$DEVENV/downloads/cpython-$PYTHON_VERSION+$PYTHON_BUILD-aarch64-apple-darwin-install_only.tar.gz"
  fetch_verified "$PYTHON_URL" "$PYTHON_SHA256" "$tgz"
  rm -rf "$DEVENV/tools/python"
  mkdir -p "$DEVENV/tools"
  tar -xzf "$tgz" -C "$DEVENV/tools"   # 压缩包根目录是 python/
}

install_spec_first() {
  # shellcheck source=activate.sh
  source "$HERE/activate.sh"
  local installed=""
  if [[ -f "$NPM_CONFIG_PREFIX/lib/node_modules/spec-first/package.json" ]]; then
    installed="$(node -p "require('$NPM_CONFIG_PREFIX/lib/node_modules/spec-first/package.json').version")"
  fi
  if [[ "$installed" != "$SPEC_FIRST_VERSION" ]]; then
    echo "installing spec-first@$SPEC_FIRST_VERSION into $NPM_CONFIG_PREFIX"
    local got
    got="$(npm view "spec-first@$SPEC_FIRST_VERSION" dist.integrity)"
    [[ "$got" == "$SPEC_FIRST_INTEGRITY" ]] || { echo "spec-first integrity mismatch: $got" >&2; exit 1; }
    npm install -g --ignore-scripts "spec-first@$SPEC_FIRST_VERSION"
  else
    echo "spec-first@$SPEC_FIRST_VERSION already installed"
  fi
  # 包装脚本：spec-first 会写 ~/.spec-first/.developer 等用户级文件，
  # 这里给它一个 .devenv 内的隔离 HOME，真实的 ~ 保持不变。
  cat > "$DEVENV/bin/spec-first" <<'WRAP'
#!/usr/bin/env bash
set -euo pipefail
DEVENV="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export HOME="$DEVENV/home"
exec "$DEVENV/node/bin/node" "$DEVENV/npm-prefix/lib/node_modules/spec-first/bin/spec-first.js" "$@"
WRAP
  chmod +x "$DEVENV/bin/spec-first"
}

components=("$@")
[[ ${#components[@]} -eq 0 ]] && components=(node go python spec-first)
for c in "${components[@]}"; do
  case "$c" in
    node) install_node ;;
    go) install_go ;;
    python) install_python ;;
    spec-first) install_node; install_spec_first ;;
    *) echo "unknown component: $c" >&2; exit 2 ;;
  esac
done

"$HERE/doctor.sh"
