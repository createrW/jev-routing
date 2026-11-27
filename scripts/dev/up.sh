#!/usr/bin/env bash
# 在隔离环境内启动本地 MVP：mockllm + jevgw（嵌入 Bifrost）。所有运行时状态位于 .devenv/run/。
#
#   scripts/dev/up.sh            构建并启动（已在运行时拒绝重复启动）
#   JEV_SKIP_BUILD=1 ...         跳过构建
#   JEV_PORT=8080 ...            jevgw 端口（默认 8080）
#   JEV_CONFIG=path ...          运行时配置（默认 config/jev.yaml，不存在时用 config/jev.example.yaml）
#   JEV_DEV_MODE=1 ...           开启 dev 模式（x-jev-strategy / x-jev-mock-fault 生效，只监听回环）
#
# .devenv/run/secrets.env（0600）只追加缺失的条目：Bifrost admin 用户名与密码、encryption key、
# 每个 principal 的 JEV_TOKEN_<ID>。脚本从不打印这些值。
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"
cd "$JEV_ROOT"

PORT="${JEV_PORT:-8080}"
# mockllm 的地址必须与 config/models.yaml 中 mockllm 的 base_url 一致。
MOCK_ADDR="127.0.0.1:18080"
CONFIG="${JEV_CONFIG:-}"
if [[ -z "$CONFIG" ]]; then
  if [[ -f config/jev.yaml ]]; then CONFIG=config/jev.yaml; else CONFIG=config/jev.example.yaml; fi
fi
SECRETS="$JEV_RUN/secrets.env"

running() { [[ -f "$1" ]] && kill -0 "$(cat "$1")" 2>/dev/null; }
# 预检查用：pid 文件可能残留且 pid 已被无关进程复用，只有命令名与 pid 文件名相符才算已在运行。
# 启动后的等待循环仍用 running：刚启动的进程可能还没 exec 成目标二进制。
running_as() {
  running "$1" || return 1
  local comm
  comm="$(ps -p "$(cat "$1")" -o comm= 2>/dev/null || true)"
  [[ "${comm##*/}" == "$(basename "$1" .pid)" ]]
}

if running_as "$JEV_RUN/jevgw.pid"; then
  log "jevgw is already running (pid $(cat "$JEV_RUN/jevgw.pid")); run scripts/dev/down.sh first"
  exit 1
fi

[[ "${JEV_SKIP_BUILD:-0}" == 1 ]] || "$JEV_ROOT/scripts/dev/build.sh"

rand_hex() { od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; }

umask 077
touch "$SECRETS"
chmod 600 "$SECRETS"
add_secret() { grep -q "^$1=" "$SECRETS" || printf '%s=%s\n' "$1" "$2" >>"$SECRETS"; }
add_secret JEV_BIFROST_ADMIN_USER jev-admin
add_secret JEV_BIFROST_ADMIN_PASSWORD "$(rand_hex)"
add_secret JEV_BIFROST_ENCRYPTION_KEY "$(rand_hex)"
principals="$("$JEV_BIN/jevctl" principals -config "$CONFIG")"
while IFS=$'\t' read -r _id _role _dept envname; do
  [[ -n "$envname" ]] && add_secret "$envname" "$(rand_hex)"
done <<<"$principals"

# 子进程的 HOME 与 XDG 目录指向隔离环境，避免上游写入用户主目录。
export HOME="$JEV_DEVENV/home" XDG_CONFIG_HOME="$JEV_DEVENV/home/.config" XDG_CACHE_HOME="$JEV_DEVENV/home/.cache" XDG_DATA_HOME="$JEV_DEVENV/home/.local/share"
mkdir -p "$XDG_CONFIG_HOME" "$XDG_CACHE_HOME" "$XDG_DATA_HOME"

if ! running_as "$JEV_RUN/mockllm.pid"; then
  log "starting mockllm on $MOCK_ADDR"
  nohup "$JEV_BIN/mockllm" -addr "$MOCK_ADDR" >>"$JEV_RUN/mockllm.log" 2>&1 &
  echo $! >"$JEV_RUN/mockllm.pid"
fi

log "starting jevgw on 127.0.0.1:$PORT (config: $CONFIG)"
(
  set -a
  # shellcheck disable=SC1090
  source "$SECRETS"
  set +a
  exec nohup "$JEV_BIN/jevgw" -app-dir "$JEV_RUN/bifrost" -db "$JEV_RUN/jev.db" -config "$CONFIG" -port "$PORT" >>"$JEV_RUN/jevgw.log" 2>&1
) &
echo $! >"$JEV_RUN/jevgw.pid"

for _ in $(seq 1 120); do
  if curl -fsS --noproxy '*' "http://127.0.0.1:$PORT/jev/healthz" >/dev/null 2>&1; then
    log "jevgw ready: http://127.0.0.1:$PORT"
    log "  推理接口:      POST http://127.0.0.1:$PORT/v1/chat/completions（Key 经申请、审批、领取获得）"
    log "  控制面 API:    http://127.0.0.1:$PORT/jev/api/v1/（token 为 $SECRETS 中的 JEV_TOKEN_<ID>）"
    log "  Bifrost 控制台: http://127.0.0.1:$PORT/（break-glass，admin 凭证见 ${SECRETS}）"
    log "  日志:          $JEV_RUN/jevgw.log、$JEV_RUN/mockllm.log"
    log "  闭环演示:      scripts/dev/e2e.sh；停止: scripts/dev/down.sh"
    exit 0
  fi
  if ! running "$JEV_RUN/jevgw.pid"; then
    log "jevgw exited during startup; last log lines:"
    tail -n 30 "$JEV_RUN/jevgw.log" >&2
    exit 1
  fi
  sleep 0.5
done
log "jevgw did not become healthy within 60s; see $JEV_RUN/jevgw.log"
exit 1
