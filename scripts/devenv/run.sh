#!/usr/bin/env bash
# Run one command inside the isolated project environment.
#   scripts/devenv/run.sh go test ./...
#   scripts/devenv/run.sh npm --prefix console run build
set -euo pipefail
# shellcheck source=activate.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/activate.sh"
exec "$@"
