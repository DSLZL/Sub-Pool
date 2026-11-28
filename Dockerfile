# syntax=docker/dockerfile:1
#
# 两种用法：
#   本地 / 自建：docker build .
#     默认目标 runtime，在镜像内编译 Go 并构建前端，和原来完全一样。
#   CI 发布：--target release --build-context package=dist/sub-pool-linux-<arch>
#     直接装入 CI 已编译并冒烟测试过的 Linux 包，不在镜像里重复编译和构建。
# 两个目标共用 runtime-base，运行环境（系统证书、环境变量、用户、健康检查）只有一份定义。

FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm AS backend-build
WORKDIR /src/backend
ENV GOTOOLCHAIN=local
COPY backend/go.mod backend/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    expected="$(awk '$1 == "toolchain" { print $2 }' go.mod)" && \
    actual="$(go env GOVERSION)" && \
    printf 'Go toolchain %s (go.mod %s)\n' "$actual" "${expected:-missing}" && \
    test "$actual" = "$expected" && \
    go mod download
COPY backend/ ./
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/sub-pool ./cmd/sub-pool

FROM oven/bun:1.4.4 AS bun
FROM node:26-bookworm-slim AS frontend-build
WORKDIR /src
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
COPY package.json bun.lock ./
COPY contracts/package.json contracts/package.json
COPY web/package.json web/package.json
RUN --mount=type=cache,target=/root/.bun/install/cache bun install --frozen-lockfile
COPY contracts/ contracts/
COPY web/ web/
ENV NEXT_TELEMETRY_DISABLED=1
RUN cd web && bun run build

# ---------------------------------------------------------------- 共用运行环境
FROM node:26-bookworm-slim AS runtime-base
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
ENV NODE_ENV=production NEXT_TELEMETRY_DISABLED=1 SUB_POOL_HOST=0.0.0.0 SUB_POOL_PORT=3000
EXPOSE 3000
HEALTHCHECK --interval=15s --timeout=5s --start-period=30s --retries=5 \
    CMD ["node", "-e", "fetch('http://127.0.0.1:3000/health',{signal:AbortSignal.timeout(4000)}).then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))"]
CMD ["node", "start.mjs"]

# ---------------------------------------------------------------- CI 发布：装入已打好的包
# package 构建上下文 = 解压后的 dist/sub-pool-linux-<arch>，目录结构与下面 runtime 阶段产出的一致。
FROM runtime-base AS release
COPY --from=package --chown=node:node sub-pool ./sub-pool
COPY --from=package --chown=node:node frontend/ ./frontend/
COPY --from=package --chown=node:node start.mjs ./start.mjs
USER node

# ---------------------------------------------------------------- 默认：镜像内完整构建（放在最后，docker build . 默认用它）
FROM runtime-base AS runtime
COPY --from=backend-build --chown=node:node /out/sub-pool ./sub-pool
COPY --from=frontend-build --chown=node:node /src/web/.next/standalone/ ./frontend/
COPY --from=frontend-build --chown=node:node /src/web/.next/static/ ./frontend/web/.next/static/
COPY --chown=node:node start.mjs ./start.mjs
USER node
