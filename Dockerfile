# syntax=docker/dockerfile:1
#
# Jev Routing 的容器镜像（两段构建）。日常用法见 compose.yaml：
#
#   docker compose up -d --build            构建并启动
#   docker build --target test .            在 Linux 上跑一遍 go vet 与两遍 Go 测试（可选）
#
# 基础镜像按内容摘要固定，升级时标签与摘要一起改。Go 版本必须与 go.mod 和
# scripts/devenv/versions.env 一致（internal/app 里有测试核对）。
ARG GO_IMAGE=golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34
ARG RUNTIME_IMAGE=debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

# ---- 构建：与 scripts/dev/build.sh 相同的标签与参数（SQLite 驱动需要 CGO） ----
FROM ${GO_IMAGE} AS build
WORKDIR /src
ENV CGO_ENABLED=1 GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG JEV_VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -tags sqlite_static -ldflags "-X main.version=${JEV_VERSION}" -o /out/ ./cmd/jevgw ./cmd/jevctl ./cmd/mockllm

# ---- 可选：在 Linux 上运行测试，与 scripts/dev/test.sh 的两遍一致（不含控制台的 Node 测试） ----
FROM build AS test
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go vet -tags sqlite_static ./... \
    && go test -race -tags sqlite_static ./... \
    && go test -tags sqlite_static ./...

# ---- 运行：网关、运维命令行与 mock provider，以非 root 用户运行，状态全部在 /data ----
FROM ${RUNTIME_IMAGE} AS runtime
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl jq tini \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --user-group --home-dir /data/home --shell /usr/sbin/nologin jev \
    && mkdir -p /data /app/config /usr/local/lib/jev \
    && chown jev:jev /data
COPY --from=build /out/jevgw /out/jevctl /out/mockllm /usr/local/bin/
COPY config/jev.example.yaml config/models.yaml /app/config/
COPY scripts/dev/ensure-secrets.sh scripts/dev/e2e.sh /usr/local/lib/jev/
COPY docker/entrypoint.sh /usr/local/bin/jev-entrypoint
COPY docker/jev-e2e docker/jev-token /usr/local/bin/
USER jev
WORKDIR /app
ENV JEV_DATA_DIR=/data
VOLUME /data
EXPOSE 8080
# 就绪检查：网关在服务、数据库可读、后台机器人（签发、自动开通、清扫）在运行；只看进程存活用 /jev/healthz。
HEALTHCHECK --interval=5s --timeout=3s --start-period=30s --retries=12 \
    CMD curl -fsS http://127.0.0.1:8080/jev/readyz || exit 1
# tini 作为 1 号进程：转发信号并回收子进程；网关自己负责有序关闭。
ENTRYPOINT ["tini", "--", "jev-entrypoint"]
