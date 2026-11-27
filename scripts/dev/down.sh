#!/usr/bin/env bash
# 停止 scripts/dev/up.sh 启动的 jevgw 与 mockllm（SIGTERM，30 秒后仍未退出则 SIGKILL）。
# jevgw 自己保证关闭有上限：最多等在途请求 20 秒，之后再用几秒结算并关闭账本；30 秒留出了余量。
#
#   scripts/dev/down.sh           停止进程，保留运行时状态
#   scripts/dev/down.sh --purge   另外删除 jev.db、Bifrost app-dir 与日志（保留 secrets.env）
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"

stop() {
  local pidf="$JEV_RUN/$1.pid" pid
  [[ -f "$pidf" ]] || return 0
  pid="$(cat "$pidf")"
  # pid 文件可能在崩溃或重启后残留且 pid 已被无关进程复用；命令名不符时只清理 pid 文件，不发信号。
  local comm
  # up.sh 经子 shell 与 nohup 再 exec 成目标二进制：启动窗口内命令名可能短暂是 bash/sh/nohup，最多等 2 秒再判断。
  for _ in $(seq 1 20); do
    comm="$(ps -p "$pid" -o comm= 2>/dev/null || true)"
    comm="${comm##*/}"
    case "$comm" in bash | sh | nohup) sleep 0.1 ;; *) break ;; esac
  done
  if [[ -n "$comm" && "$comm" != "$1" ]]; then
    log "$1 pid file is stale (pid $pid is now '$comm'); not signalling it"
    rm -f "$pidf"
    return 0
  fi
  if kill -0 "$pid" 2>/dev/null; then
    kill -TERM "$pid"
    for _ in $(seq 1 60); do
      kill -0 "$pid" 2>/dev/null || break
      sleep 0.5
    done
    if kill -0 "$pid" 2>/dev/null; then
      log "$1 did not exit after SIGTERM; sending SIGKILL"
      kill -KILL "$pid"
    fi
    log "$1 stopped"
  fi
  rm -f "$pidf"
}

stop jevgw
stop mockllm

if [[ "${1:-}" == "--purge" ]]; then
  rm -rf "$JEV_RUN/bifrost" "$JEV_RUN"/jev.db "$JEV_RUN"/jev.db-wal "$JEV_RUN"/jev.db-shm "$JEV_RUN"/*.log
  log "runtime state removed (secrets.env kept)"
fi
