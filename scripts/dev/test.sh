#!/usr/bin/env bash
# 在隔离环境内运行 go vet 与两遍测试：
#   1. go test -race：全部单元测试与并发测试（启动嵌入式 Bifrost 的集成测试在此遍跳过，
#      因为固定版本的上游存在与本项目无关的数据竞争，见 docs/unverified.md）；
#   2. go test（不带 -race）：全部测试，包括嵌入式 Bifrost 集成测试。
#   scripts/dev/test.sh                 # 全部包
#   scripts/dev/test.sh ./internal/...  # 指定包
#   JEV_GO_TAGS="sqlite_static failpoint" scripts/dev/test.sh ./internal/gateway/...
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
cd "$JEV_ROOT"

pkgs=("$@")
[[ ${#pkgs[@]} -eq 0 ]] && pkgs=(./...)
go vet -tags "$JEV_GO_TAGS" "${pkgs[@]}"
log "pass 1/2: go test -race"
go test -race -tags "$JEV_GO_TAGS" "${pkgs[@]}"
log "pass 2/2: go test (integration, no race detector)"
go test -tags "$JEV_GO_TAGS" "${pkgs[@]}"
log "console: node --test web/console/tests"
node --test "web/console/tests/*.test.mjs"
