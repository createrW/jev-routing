#!/usr/bin/env bash
# 在项目隔离环境中执行一条命令。
#   scripts/devenv/run.sh go test ./...
#   scripts/devenv/run.sh node --test 'web/console/tests/*.test.mjs'
set -euo pipefail
# shellcheck source=activate.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/activate.sh"
exec "$@"
