#!/usr/bin/env bash
# Docker 路径的验收。使用独立的 compose 项目、数据卷与端口，不影响正在运行的 jev-routing。
#
#   构建镜像并启动 → 等待健康（就绪检查）→ 容器内业务闭环（jev-e2e）→ 从宿主机访问健康、就绪、控制台与控制面
#   → 运行身份、密钥文件权限、mock provider 拿不到密钥、端口只发布到回环地址
#   → 配置文件找不到时拒绝启动 → 重启后密钥与账本仍在
#   → 握着一条空连接停止，应在几秒内正常退出 → 清理容器、网络与数据卷（镜像保留，下次构建更快）
#
# 需要可用的 Docker 与 compose v2，以及宿主机上的 curl。没有现成的 Docker 时可以用本项目专用的环境：
#   scripts/devenv/docker-env.sh up
#   scripts/devenv/docker-env.sh run scripts/dev/docker-e2e.sh
#
#   JEV_DOCKER_E2E_PORT=18580   发布到宿主机回环地址的端口
#   JEV_DOCKER_E2E_KEEP=1       结束后不清理，便于排查
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"
PROJECT="${JEV_COMPOSE_PROJECT:-jev-routing-e2e-$$}"
export JEV_PORT="${JEV_DOCKER_E2E_PORT:-18580}"
# 用单独的镜像标签，不覆盖日常使用的 jev-routing:dev。
export JEV_VERSION="${JEV_VERSION:-e2e}"
BASE="http://127.0.0.1:$JEV_PORT"

log() { printf '[%s] %s\n' "$(basename "$0")" "$*" >&2; }
fail() {
  log "FAIL: $*"
  log "---- last container log lines ----"
  dc logs --no-color --tail 30 jevgw >&2 2>/dev/null || true
  exit 1
}
dc() { docker compose -p "$PROJECT" "$@"; }
inside() { dc exec -T jevgw "$@"; }
cleanup() {
  if [[ "${JEV_DOCKER_E2E_KEEP:-0}" == 1 ]]; then
    log "keeping project $PROJECT (remove it with: docker compose -p $PROJECT down -v)"
    return
  fi
  dc down -v --remove-orphans >/dev/null 2>&1 || true
}
container() { dc ps -a -q jevgw; }
wait_healthy() {
  local status=""
  for _ in $(seq 1 120); do
    status="$(docker inspect -f '{{.State.Health.Status}}' "$(container)" 2>/dev/null || true)"
    [[ "$status" == healthy ]] && return 0
    [[ "$(docker inspect -f '{{.State.Status}}' "$(container)" 2>/dev/null || true)" == exited ]] && fail "the container exited while starting"
    sleep 1
  done
  fail "the container did not become healthy (status: ${status:-unknown})"
}

docker compose version >/dev/null 2>&1 || { log "docker compose is not available; see the header of this script"; exit 1; }
dc down -v --remove-orphans >/dev/null 2>&1 || true
# macOS 自带的 bash 3.2 有个坑：设置了 EXIT trap 时，set -u 触发的“unbound variable”会让脚本以 0 退出，
# trap 里看到的 $? 也是 0。因此只在最后一步把完成标记置 1，trap 发现没完成就以非零退出，失败不会被当成通过。
DOCKER_E2E_DONE=0
finish() {
  local rc="$1"
  cleanup
  [[ "$DOCKER_E2E_DONE" == 1 ]] || exit $((rc == 0 ? 1 : rc))
}
trap 'finish $?' EXIT

log "[1/8] 构建镜像并启动（compose 项目 ${PROJECT}，端口 ${JEV_PORT}）"
dc up -d --build
wait_healthy

log "[2/8] 容器内业务闭环（与 scripts/dev/e2e.sh 是同一个脚本）"
inside jev-e2e || fail "the closed loop failed inside the container"

log "[3/8] 从宿主机访问：健康与就绪检查、控制台、控制面 API、Host 头校验"
curl -fsS --noproxy '*' "$BASE/jev/healthz" >/dev/null || fail "healthz is not reachable from the host"
curl -fsS --noproxy '*' "$BASE/jev/readyz" >/dev/null || fail "readyz is not ready from the host"
headers="$(curl -sS --noproxy '*' -o /dev/null -D - "$BASE/jev/")"
grep -q '^HTTP/[0-9.]* 200' <<<"$headers" || fail "the console did not return 200"
grep -qi '^content-security-policy:' <<<"$headers" || fail "the console response has no Content-Security-Policy header"
umask 077
hdr="$(mktemp "${TMPDIR:-/tmp}/jev-docker-e2e.XXXXXX")"
trap 'rc=$?; rm -f "$hdr"; finish "$rc"' EXIT
# token 只写进 0600 的临时请求头文件，不出现在命令行与输出里。
printf 'Authorization: Bearer %s\n' "$(inside jev-token alice)" >"$hdr"
me="$(curl -sS --noproxy '*' -H @"$hdr" "$BASE/jev/api/v1/me")"
grep -q '"id":"alice"' <<<"$me" || fail "the control-plane API did not accept alice's token"
code="$(curl -sS --noproxy '*' -o /dev/null -w '%{http_code}' -H 'Host: other.example' "$BASE/jev/healthz")"
[[ "$code" == 403 ]] || fail "a foreign Host header must be rejected with 403, got $code"

log "[4/8] 运行身份、密钥文件权限、mock provider 的环境、发布地址"
[[ "$(inside id -u)" == 10001 ]] || fail "the gateway must not run as root"
[[ "$(docker inspect -f '{{.HostConfig.RestartPolicy.Name}}' "$(container)")" == unless-stopped ]] || fail "the restart policy must be unless-stopped"
[[ "$(inside stat -c %a /data/secrets.env)" == 600 ]] || fail "secrets.env must be 0600"
# 数一数某个进程的环境里有多少条密钥：网关应当有，mock provider 应当一条都没有。
probe='for p in /proc/[0-9]*; do
  if [[ "$(cat "$p/comm" 2>/dev/null)" == "$1" ]]; then
    tr "\0" "\n" <"$p/environ" | grep -cE "^(JEV_TOKEN_|JEV_BIFROST_|JEV_BYOK_MASTER_KEY=|OPENAI_API_KEY=|JEV_TYPESAFE_API_KEY=)" || true
    exit 0
  fi
done
echo missing'
gw_secrets="$(inside bash -c "$probe" _ jevgw)"
mock_secrets="$(inside bash -c "$probe" _ mockllm)"
[[ "$gw_secrets" =~ ^[1-9][0-9]*$ ]] || fail "could not read the gateway's environment (got '$gw_secrets'); the probe is not working"
[[ "$mock_secrets" == 0 ]] || fail "the mock provider's environment holds $mock_secrets secret(s)"
published="$(docker port "$(container)" 8080/tcp)"
[[ "$published" == "127.0.0.1:$JEV_PORT" ]] || fail "port 8080 must be published on 127.0.0.1 only, got: $published"

log "[5/8] 配置文件找不到时拒绝启动，而不是悄悄改用示例配置"
image="$(docker inspect -f '{{.Config.Image}}' "$(container)")"
if out="$(docker run --rm -e JEV_CONFIG=/nonexistent/jev.yaml "$image" 2>&1)"; then fail "the container started although JEV_CONFIG points to a missing file"; fi
grep -q 'is not a readable file' <<<"$out" || fail "missing JEV_CONFIG was not reported: $out"
# 挂载源不存在时 Docker 会在挂载点建一个目录：这里用 tmpfs 在同一位置造出一个目录。
if out="$(docker run --rm --tmpfs /app/config/jev.yaml "$image" 2>&1)"; then fail "the container started although /app/config/jev.yaml is a directory"; fi
grep -q 'exists but is not a file' <<<"$out" || fail "a directory at the config path was not reported: $out"

log "[6/8] 重启后密钥与账本仍在"
before="$(inside sha256sum /data/secrets.env | cut -d' ' -f1)"
dc restart jevgw >/dev/null
wait_healthy
[[ "$(inside sha256sum /data/secrets.env | cut -d' ' -f1)" == "$before" ]] || fail "secrets.env changed across a restart"
verify="$(inside jevctl ledger verify -db /data/jev.db)" || fail "ledger drift after a restart"
log "    $verify"
grep -q 'drifts=0' <<<"$verify" || fail "ledger drift after a restart"
grep -Eq 'reservations=[1-9]' <<<"$verify" || fail "the ledger lost its reservations across a restart"

log "[7/8] 握着一条从未发送请求的连接停止：应在几秒内正常退出"
dc exec -d jevgw bash -c 'exec 3<>/dev/tcp/127.0.0.1/8080; sleep 120'
sleep 1
cid="$(container)"
start="$(date +%s)"
dc stop jevgw >/dev/null
took=$(($(date +%s) - start))
exit_code="$(docker inspect -f '{{.State.ExitCode}}' "$cid")"
logs="$(docker logs "$cid" 2>&1 | tail -n 200)"
log "    stopped in ${took}s, exit code $exit_code"
[[ "$exit_code" == 0 ]] || fail "the gateway exited with code $exit_code"
[[ "$took" -le 10 ]] || fail "stopping took ${took}s"
grep -q 'that never sent a request' <<<"$logs" || fail "the gateway did not report closing the idle connection, so this step did not exercise it"
grep -q 'cleanup completed' <<<"$logs" || fail "the upstream cleanup did not complete"
grep -q 'shutdown forced' <<<"$logs" && fail "the forced shutdown path ran; expected the normal path"

log "[8/8] 清理"
DOCKER_E2E_DONE=1
log "Docker 路径验收通过"
