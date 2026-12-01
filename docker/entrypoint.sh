#!/usr/bin/env bash
# 容器入口：准备数据目录与密钥，按需启动 mock provider，然后以网关进程替换自身。
#
# 状态全部在 $JEV_DATA_DIR（默认 /data，应当挂成卷）：jev.db、Bifrost 数据目录、secrets.env。
# 可用的环境变量：
#   JEV_CONFIG          运行时配置。没有设置时用 /app/config/jev.yaml；这个文件也不存在时用镜像里的示例配置。
#                       显式指定的路径不存在，或者默认路径存在却不是普通文件，都会报错退出，不会悄悄换成示例配置
#   JEV_MODELS          模型注册表；默认 /app/config/models.yaml
#   JEV_START_MOCKLLM   默认 1：在容器内的回环地址上启动 mock provider；接真实 provider 时设为 0
# 传给容器的其余参数原样追加给 jevgw（例如 -log-level debug）。
set -euo pipefail

DATA="${JEV_DATA_DIR:-/data}"
# 选配置。只有“既没指定、默认位置也没有文件”才用示例配置：
# 指定了却找不到，或者挂载源在宿主机上不存在（Docker 会在挂载点建一个目录），都应当让人立刻知道。
if [[ -n "${JEV_CONFIG:-}" ]]; then
  CONFIG="$JEV_CONFIG"
  [[ -f "$CONFIG" ]] || { echo "jev-entrypoint: JEV_CONFIG=$CONFIG is not a readable file" >&2; exit 1; }
elif [[ -e /app/config/jev.yaml ]]; then
  CONFIG=/app/config/jev.yaml
  [[ -f "$CONFIG" ]] || { echo "jev-entrypoint: $CONFIG exists but is not a file; if you bind-mounted config/jev.yaml, create it on the host first (cp config/jev.example.yaml config/jev.yaml)" >&2; exit 1; }
else
  CONFIG=/app/config/jev.example.yaml
fi
MODELS="${JEV_MODELS:-/app/config/models.yaml}"

umask 077
mkdir -p "$DATA/home" 2>/dev/null || true
[[ -w "$DATA" ]] || { echo "jev-entrypoint: $DATA is not writable by uid $(id -u); mount a volume that this user can write" >&2; exit 1; }

if [[ "${JEV_START_MOCKLLM:-1}" == 1 ]]; then
  # mock provider 不需要、也不应该拿到任何密钥：在读入 secrets.env 之前启动（与 scripts/dev/up.sh 的顺序一致），
  # 并且用清空的环境启动，这样经容器环境变量传进来的 provider 密钥也到不了它。
  # 留在回环地址上：上游的 SSRF 保护不允许 provider 地址落在私有网段，回环地址始终允许。
  # 这个地址必须与模型注册表里 mockllm 的 base_url 一致（internal/app 里有测试核对）。
  env -i PATH="$PATH" mockllm -addr 127.0.0.1:18080 &
fi

JEV_INCLUDE_BYOK_MASTER_KEY=1 /usr/local/lib/jev/ensure-secrets.sh "$DATA/secrets.env" /usr/local/bin/jevctl "$CONFIG"
set -a
# shellcheck disable=SC1091
. "$DATA/secrets.env"
set +a

# 上游会往 HOME 与 XDG 目录写文件：都指到数据卷里。
export HOME="$DATA/home" XDG_CONFIG_HOME="$DATA/home/.config" XDG_CACHE_HOME="$DATA/home/.cache" XDG_DATA_HOME="$DATA/home/.local/share"
mkdir -p "$XDG_CONFIG_HOME" "$XDG_CACHE_HOME" "$XDG_DATA_HOME"

# 容器里只能监听全部网卡才能被端口映射访问到；对外暴露的范围由发布端口时绑定的地址决定（见 compose.yaml）。
exec jevgw -app-dir "$DATA/bifrost" -db "$DATA/jev.db" -config "$CONFIG" -models "$MODELS" -host 0.0.0.0 -port 8080 "$@"
