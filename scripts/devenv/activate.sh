# shellcheck shell=bash
# 进入项目隔离环境。
#
#   source scripts/devenv/activate.sh
#
# 本项目安装或缓存的一切都位于 .devenv/（已 gitignore）：工具链（node、go、python）、
# npm 全局前缀与缓存、Go 模块与构建缓存、uv 缓存，以及 spec-first 包装脚本使用的隔离 HOME。
# 这里不会写入用户的全局 npm 前缀、~/go、~/.npm、Homebrew 或 conda。

_jev_this="${BASH_SOURCE[0]:-${(%):-%x}}"
_jev_root="$(cd "$(dirname "$_jev_this")/../.." && pwd)"
export JEV_ROOT="$_jev_root"
export JEV_DEVENV="$_jev_root/.devenv"
unset _jev_this _jev_root

# 工具链放在 PATH 最前面，遮蔽全局安装的同名命令。
export PATH="$JEV_DEVENV/bin:$JEV_DEVENV/npm-prefix/bin:$JEV_DEVENV/node/bin:$JEV_DEVENV/go/bin:$JEV_DEVENV/gopath/bin:$JEV_DEVENV/tools/python/bin:$PATH"

# Go：独立的 GOROOT、GOPATH、缓存与 env 文件；不自动下载其他工具链。
export GOROOT="$JEV_DEVENV/go"
export GOPATH="$JEV_DEVENV/gopath"
export GOMODCACHE="$JEV_DEVENV/gopath/pkg/mod"
export GOCACHE="$JEV_DEVENV/gocache"
export GOENV="$JEV_DEVENV/go.env"
export GOTOOLCHAIN=local
export GOFLAGS="-modcacherw"

# npm：独立的全局前缀、缓存与 userconfig。
export NPM_CONFIG_PREFIX="$JEV_DEVENV/npm-prefix"
export NPM_CONFIG_CACHE="$JEV_DEVENV/npm-cache"
export NPM_CONFIG_USERCONFIG="$JEV_DEVENV/npmrc"
export NPM_CONFIG_UPDATE_NOTIFIER=false
export NPM_CONFIG_FUND=false
export npm_config_prefix="$NPM_CONFIG_PREFIX"
export npm_config_cache="$NPM_CONFIG_CACHE"
export npm_config_userconfig="$NPM_CONFIG_USERCONFIG"

# uv / pip：缓存与安装目录都留在 .devenv 内（目前只有隔离的 Python 供 spec-first 审查脚本使用）。
export UV_CACHE_DIR="$JEV_DEVENV/uv-cache"
export UV_PYTHON_INSTALL_DIR="$JEV_DEVENV/uv-python"
export UV_TOOL_DIR="$JEV_DEVENV/uv-tools"
export UV_TOOL_BIN_DIR="$JEV_DEVENV/bin"
export PIP_REQUIRE_VIRTUALENV=1

# 关闭 Next.js 等工具的遥测。
export NEXT_TELEMETRY_DISABLED=1
export DO_NOT_TRACK=1

export JEV_ENV_ACTIVE=1
