#!/usr/bin/env bash
# 在隔离环境内从固定 commit 构建 Bifrost 控制台，并复制到 internal/bifrostui/ui/（KTD15）。
# 绝不运行上游 make（其 USE_NODE 会执行 nvm install、写入 $HOME）。
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"

BIFROST_REPO="${BIFROST_REPO:-https://github.com/maximhq/bifrost.git}"
BIFROST_COMMIT="172617bb045c6f43d697843c115e64f0155ed143"
SRC="$JEV_DEVENV/build/bifrost"
DEST="$JEV_ROOT/internal/bifrostui/ui"

if [[ ! -d "$SRC/.git" ]]; then
  log "cloning $BIFROST_REPO into $SRC"
  mkdir -p "$(dirname "$SRC")"
  git clone --filter=blob:none --no-checkout "$BIFROST_REPO" "$SRC"
fi
git -C "$SRC" fetch --quiet origin "$BIFROST_COMMIT" 2>/dev/null || true
git -C "$SRC" checkout --quiet --detach "$BIFROST_COMMIT"
head="$(git -C "$SRC" rev-parse HEAD)"
if [[ "$head" != "$BIFROST_COMMIT" ]]; then
  log "commit mismatch: got $head, want $BIFROST_COMMIT"
  exit 1
fi
log "bifrost source at $head; node $(node -v), npm $(npm -v)"

cd "$SRC"
# 依赖的安装脚本可能写入 $HOME 或 XDG 缓存，统一指向隔离环境。
export HOME="$JEV_DEVENV/home" XDG_CACHE_HOME="$JEV_DEVENV/home/.cache" XDG_CONFIG_HOME="$JEV_DEVENV/home/.config"
mkdir -p "$XDG_CACHE_HOME" "$XDG_CONFIG_HOME"
# 与上游 cleanup-enterprise 一致：OSS 构建不包含 enterprise 目录。
rm -rf ui/app/enterprise ui/.next
(cd ui && npm ci --no-audit --no-fund && npm run build)

out="$SRC/transports/bifrost-http/ui"
if [[ ! -f "$out/index.html" ]]; then
  log "build output missing: $out/index.html"
  exit 1
fi
find "$DEST" -mindepth 1 ! -name PLACEHOLDER.md -exec rm -rf {} +
cp -R "$out"/. "$DEST"/
log "copied UI build into $DEST ($(find "$DEST" -type f | wc -l | tr -d ' ') files)"
