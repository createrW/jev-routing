#!/usr/bin/env bash
# 准备运行时密钥文件：只追加缺失的条目，已有的值从不改动，也从不打印任何取值。
#
#   ensure-secrets.sh <密钥文件> <jevctl 路径> <运行时配置>
#
# 文件权限固定为 0600，内容是 KEY=VALUE：Bifrost 管理员用户名与密码、加密密钥，
# 以及配置里每个人员的登录 token（JEV_TOKEN_<人员 ID 大写>）。
# scripts/dev/up.sh 与容器入口脚本（docker/entrypoint.sh）共用这一份逻辑。
set -euo pipefail
[[ $# -eq 3 ]] || { echo "usage: ensure-secrets.sh <secrets-file> <jevctl> <config>" >&2; exit 2; }
secrets="$1" jevctl="$2" config="$3"

rand_hex() { od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; }
add_secret() { grep -q "^$1=" "$secrets" || printf '%s=%s\n' "$1" "$2" >>"$secrets"; }

umask 077
touch "$secrets"
chmod 600 "$secrets"
add_secret JEV_BIFROST_ADMIN_USER jev-admin
add_secret JEV_BIFROST_ADMIN_PASSWORD "$(rand_hex)"
add_secret JEV_BIFROST_ENCRYPTION_KEY "$(rand_hex)"
if [[ "${JEV_INCLUDE_BYOK_MASTER_KEY:-0}" == "1" ]]; then
  add_secret JEV_BYOK_MASTER_KEY "$(rand_hex)"
fi
principals="$("$jevctl" principals -config "$config")"
while IFS=$'\t' read -r _id _role _dept envname; do
  [[ -n "$envname" ]] && add_secret "$envname" "$(rand_hex)"
done <<<"$principals"
