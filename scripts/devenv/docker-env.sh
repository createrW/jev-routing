#!/usr/bin/env bash
# 本项目专用的 Docker 环境：一个独立的 colima 实例，状态全部放在 .devenv/ 下
# （虚拟机在 .devenv/colima，下载缓存与 Docker 命令行配置在 .devenv/home），
# 不使用也不修改本机其他的 colima 实例与 Docker 配置。
#
#   scripts/devenv/docker-env.sh up          启动（首次会下载虚拟机镜像）
#   scripts/devenv/docker-env.sh run <命令>  在这个环境里运行命令，例如 run docker compose up -d --build
#   scripts/devenv/docker-env.sh status
#   scripts/devenv/docker-env.sh down        停止虚拟机，保留数据
#   scripts/devenv/docker-env.sh delete      删除虚拟机及其全部数据
#
# 需要本机已安装 colima 与 docker 命令行；已经有可用的 Docker 守护进程时不需要这个脚本，直接用 docker 即可。
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
PROFILE="${JEV_DOCKER_PROFILE:-jev}"
real_home="$HOME"
# lima 的下载缓存与 docker 命令行配置按 HOME 找：指到隔离环境里。
export HOME="$ROOT/.devenv/home"
export DOCKER_CONFIG="$HOME/.docker"
# 虚拟机目录单独放在更短的路径下：unix 套接字路径有长度上限（macOS 为 104 字节），
# 放在 $HOME/.colima 里在较深的项目路径下会超限。
export COLIMA_HOME="$ROOT/.devenv/colima"
mkdir -p "$HOME" "$DOCKER_CONFIG/cli-plugins" "$COLIMA_HOME"
sock="$COLIMA_HOME/$PROFILE/docker.sock"

# compose 与 buildx 是 docker 命令行的插件，按配置目录查找。隔离的配置目录里没有它们：
# 链接到本机已经安装的同一批程序（只读使用，不改动主目录里的配置）。
for plugin in docker-compose docker-buildx; do
  [[ -e "$DOCKER_CONFIG/cli-plugins/$plugin" || -L "$DOCKER_CONFIG/cli-plugins/$plugin" ]] && continue
  for dir in "$real_home/.docker/cli-plugins" /opt/homebrew/lib/docker/cli-plugins /usr/local/lib/docker/cli-plugins /usr/libexec/docker/cli-plugins; do
    if [[ -x "$dir/$plugin" ]]; then
      ln -s "$dir/$plugin" "$DOCKER_CONFIG/cli-plugins/$plugin"
      break
    fi
  done
done

case "${1:-}" in
  up)
    colima start --profile "$PROFILE" --runtime docker --vm-type vz \
      --cpu "${JEV_DOCKER_CPUS:-4}" --memory "${JEV_DOCKER_MEMORY_GB:-5}" --disk "${JEV_DOCKER_DISK_GB:-30}" --activate=false
    ;;
  run)
    shift
    [[ -S "$sock" ]] || { echo "docker-env: $sock not found; run '$0 up' first" >&2; exit 1; }
    DOCKER_HOST="unix://$sock" exec "$@"
    ;;
  status) colima status --profile "$PROFILE" ;;
  down) colima stop --profile "$PROFILE" ;;
  delete) colima delete --profile "$PROFILE" --force ;;
  *) sed -n '2,12p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
