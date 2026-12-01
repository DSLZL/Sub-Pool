# syntax=docker/dockerfile:1
#
# 两种用法：
#   本地 / 自建：docker build .
#     默认目标 runtime，在镜像内编译 Go 并构建前端。
#   CI 发布：--target release --build-context package=dist/sub-pool-linux-<arch>
#     直接装入 CI 已编译并冒烟测试过的 Linux 包，不在镜像里重复编译和构建。
#
# 体积（linux/amd64，未压缩）：原来约 475MB，现在约 190MB。
#   - 运行层从 node:26-bookworm-slim（Debian 85MB + Node/npm/yarn 179MB）
#     换成 distroless/cc（约 30MB，自带 glibc、libstdc++、CA 证书、tzdata），
#     只放入 strip 过的 node 可执行文件（150MB → 117MB）和它额外需要的 libatomic。
#   - 前端 standalone 删掉运行时用不到的依赖（72MB → 41MB），见 FRONTEND_PRUNE。
#   - 不再需要 apt-get 安装 ca-certificates。
# 运行镜像里没有 shell 和包管理器；需要进容器排查时，把 RUNTIME_IMAGE 换成
# gcr.io/distroless/cc-debian12:debug-nonroot（带 busybox）临时构建。

ARG RUNTIME_IMAGE=gcr.io/distroless/cc-debian12:nonroot
ARG NODE_IMAGE=node:26-bookworm-slim
# 运行时不会加载的前端依赖：
#   sharp/@img      next/image 的图片处理库，本项目未使用 next/image
#   typescript      只在构建期使用
#   amphtml-validator、@vercel/og  AMP 和 OG 图片生成，本项目未使用
ARG FRONTEND_PRUNE="node_modules/@img node_modules/sharp node_modules/typescript node_modules/next/dist/compiled/amphtml-validator node_modules/next/dist/compiled/@vercel/og"

# ---------------------------------------------------------------- Go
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

# ---------------------------------------------------------------- 前端
FROM oven/bun:1.4.4 AS bun
FROM ${NODE_IMAGE} AS frontend-build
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

# 本地构建：standalone + static 组装成与发布包相同的 frontend/ 目录，再删掉运行时用不到的依赖
FROM ${NODE_IMAGE} AS frontend-local
ARG FRONTEND_PRUNE
COPY --from=frontend-build /src/web/.next/standalone/ /out/
COPY --from=frontend-build /src/web/.next/static/ /out/web/.next/static/
RUN cd /out && rm -rf $FRONTEND_PRUNE && test -f web/server.js

# CI 发布：包里的 frontend/ 已经组装好，同样删掉运行时用不到的依赖
FROM ${NODE_IMAGE} AS frontend-release
ARG FRONTEND_PRUNE
COPY --from=package frontend/ /out/
RUN cd /out && rm -rf $FRONTEND_PRUNE && test -f web/server.js

# ---------------------------------------------------------------- Node 运行时
# 只取 node 可执行文件（不带 npm、corepack、yarn、头文件），strip 掉调试符号。
# node 额外依赖 libatomic.so.1，distroless/cc 不带，按当前架构的真实路径一起复制。
FROM ${RUNTIME_IMAGE} AS runtime-os
FROM ${NODE_IMAGE} AS node-runtime
RUN apt-get update && apt-get install -y --no-install-recommends binutils \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /out/usr/local/bin \
    && strip --strip-all -o /out/usr/local/bin/node /usr/local/bin/node \
    && lib="$(readlink -f "$(ldconfig -p | awk '$1 == "libatomic.so.1" { print $NF; exit }')")" \
    && test -f "$lib" \
    && mkdir -p "/out$(dirname "$lib")" \
    && cp "$lib" "/out$(dirname "$lib")/libatomic.so.1" \
    && /out/usr/local/bin/node -e "process.exit(0)"

# 容器升级可能沿用旧镜像的 USER node。为 UID/GID 1000 保留这个名称。
COPY --from=runtime-os /etc/passwd /etc/group /tmp/runtime-etc/
RUN mkdir -p /out/etc \
    && awk -F: '$1 != "node" { print } END { print "node:x:1000:1000:Node.js:/tmp:/sbin/nologin" }' /tmp/runtime-etc/passwd > /out/etc/passwd \
    && awk -F: '$1 != "node" { print } END { print "node:x:1000:" }' /tmp/runtime-etc/group > /out/etc/group

# 兼容升级时保留的旧 Node 镜像入口。
COPY --chmod=0755 <<'ENTRYPOINT' /out/usr/local/bin/docker-entrypoint.sh
#!/usr/local/bin/node
const { accessSync, constants, statSync } = require("node:fs");
const { delimiter, resolve } = require("node:path");
const args = process.argv.slice(2);
const [command] = args;

if (command && !command.startsWith("-")) {
  const candidates = command.includes("/")
    ? [resolve(command)]
    : (process.env.PATH ?? "").split(delimiter).map(directory => resolve(directory, command));
  for (const executable of candidates) {
    try {
      if (!statSync(executable).isFile()) continue;
      accessSync(executable, constants.X_OK);
    } catch {
      continue;
    }
    process.execve(executable, args);
  }
}
process.execve(process.execPath, ["node", ...args]);
ENTRYPOINT

# ---------------------------------------------------------------- 共用运行环境
FROM runtime-os AS runtime-base
COPY --from=node-runtime /out/ /
WORKDIR /app
ENV NODE_ENV=production NEXT_TELEMETRY_DISABLED=1 SUB_POOL_HOST=0.0.0.0 SUB_POOL_PORT=3000 HOME=/tmp
EXPOSE 3000
HEALTHCHECK --interval=15s --timeout=5s --start-period=30s --retries=5 \
    CMD ["node", "-e", "fetch('http://127.0.0.1:3000/health',{signal:AbortSignal.timeout(4000)}).then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))"]
ENTRYPOINT []
CMD ["node", "start.mjs"]

# ---------------------------------------------------------------- CI 发布：装入已打好的包
# package 构建上下文 = 解压后的 dist/sub-pool-linux-<arch>，目录结构与下面 runtime 目标一致。
FROM runtime-base AS release
COPY --from=package --chown=1000:1000 sub-pool ./sub-pool
COPY --from=frontend-release --chown=1000:1000 /out/ ./frontend/
COPY --from=package --chown=1000:1000 start.mjs ./start.mjs
USER 1000:1000

# ---------------------------------------------------------------- 默认：镜像内完整构建（放在最后，docker build . 默认用它）
FROM runtime-base AS runtime
COPY --from=backend-build --chown=1000:1000 /out/sub-pool ./sub-pool
COPY --from=frontend-local --chown=1000:1000 /out/ ./frontend/
COPY --chown=1000:1000 start.mjs ./start.mjs
USER 1000:1000
