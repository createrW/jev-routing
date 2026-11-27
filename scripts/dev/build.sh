#!/usr/bin/env bash
# 在隔离环境内构建 cmd/ 下的全部二进制到 bin/。
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
cd "$JEV_ROOT"

VERSION="${JEV_VERSION:-dev}"
for dir in cmd/*/; do
  cmd="$(basename "$dir")"
  log "building $cmd"
  go build -trimpath -tags "$JEV_GO_TAGS" -ldflags "-X main.version=$VERSION" -o "$JEV_BIN/$cmd" "./cmd/$cmd"
done
log "binaries in $JEV_BIN"
