# shellcheck shell=bash
# Enter the isolated project environment.
#
#   source scripts/devenv/activate.sh
#
# Everything this project installs or caches lives under .devenv/ (gitignored):
# toolchains (node, go), npm global prefix + cache, Go module/build caches,
# uv caches, and an isolated HOME used by the spec-first wrapper. Nothing here
# writes to the user's global npm prefix, ~/go, ~/.npm, Homebrew, or conda.

_jev_this="${BASH_SOURCE[0]:-${(%):-%x}}"
_jev_root="$(cd "$(dirname "$_jev_this")/../.." && pwd)"
export JEV_ROOT="$_jev_root"
export JEV_DEVENV="$_jev_root/.devenv"
unset _jev_this _jev_root

# Toolchains first on PATH so they shadow anything global.
export PATH="$JEV_DEVENV/bin:$JEV_DEVENV/npm-prefix/bin:$JEV_DEVENV/node/bin:$JEV_DEVENV/go/bin:$JEV_DEVENV/gopath/bin:$PATH"

# Go: own GOROOT/GOPATH/caches/env file; never auto-download another toolchain.
export GOROOT="$JEV_DEVENV/go"
export GOPATH="$JEV_DEVENV/gopath"
export GOMODCACHE="$JEV_DEVENV/gopath/pkg/mod"
export GOCACHE="$JEV_DEVENV/gocache"
export GOENV="$JEV_DEVENV/go.env"
export GOTOOLCHAIN=local
export GOFLAGS="-modcacherw"

# npm: own global prefix, cache and userconfig.
export NPM_CONFIG_PREFIX="$JEV_DEVENV/npm-prefix"
export NPM_CONFIG_CACHE="$JEV_DEVENV/npm-cache"
export NPM_CONFIG_USERCONFIG="$JEV_DEVENV/npmrc"
export NPM_CONFIG_UPDATE_NOTIFIER=false
export NPM_CONFIG_FUND=false
export npm_config_prefix="$NPM_CONFIG_PREFIX"
export npm_config_cache="$NPM_CONFIG_CACHE"
export npm_config_userconfig="$NPM_CONFIG_USERCONFIG"

# uv / pip (only used if a Python component is ever added): keep inside .devenv.
export UV_CACHE_DIR="$JEV_DEVENV/uv-cache"
export UV_PYTHON_INSTALL_DIR="$JEV_DEVENV/uv-python"
export UV_TOOL_DIR="$JEV_DEVENV/uv-tools"
export UV_TOOL_BIN_DIR="$JEV_DEVENV/bin"
export PIP_REQUIRE_VIRTUALENV=1

# Next.js / misc telemetry off.
export NEXT_TELEMETRY_DISABLED=1
export DO_NOT_TRACK=1

export JEV_ENV_ACTIVE=1
