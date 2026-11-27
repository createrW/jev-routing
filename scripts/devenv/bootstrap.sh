#!/usr/bin/env bash
# Create / refresh the isolated project environment under .devenv/.
#
#   scripts/devenv/bootstrap.sh            # node + go + spec-first
#   scripts/devenv/bootstrap.sh node go    # selected components
#
# Downloads are sha256-verified against scripts/devenv/versions.env.
# Idempotent: an already-installed component with the right version is skipped.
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

fetch_verified() { # url sha256 dest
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
  tar -xzf "$tgz" -C "$DEVENV"   # archive root is go/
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
  # Wrapper: spec-first writes ~/.spec-first/.developer and other user-level
  # files; give it an isolated HOME inside .devenv so the real ~ stays untouched.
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
[[ ${#components[@]} -eq 0 ]] && components=(node go spec-first)
for c in "${components[@]}"; do
  case "$c" in
    node) install_node ;;
    go) install_go ;;
    spec-first) install_node; install_spec_first ;;
    *) echo "unknown component: $c" >&2; exit 2 ;;
  esac
done

"$HERE/doctor.sh"
