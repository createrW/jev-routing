# shellcheck shell=bash
# scripts/dev/* 的公共部分：总是在项目隔离环境（.devenv）内运行。
set -euo pipefail

JEV_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=../devenv/activate.sh
source "$JEV_ROOT/scripts/devenv/activate.sh"

# Bifrost 的 SQLite 驱动需要 CGO；与上游发布构建一致使用静态 sqlite 标签。
export CGO_ENABLED=1
JEV_GO_TAGS="${JEV_GO_TAGS:-sqlite_static}"
JEV_BIN="$JEV_ROOT/bin"
JEV_RUN="$JEV_DEVENV/run"
mkdir -p "$JEV_BIN" "$JEV_RUN"

log() { printf '[%s] %s\n' "$(basename "$0")" "$*" >&2; }
