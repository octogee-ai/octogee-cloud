ARG NODE_BASE_IMAGE=octogee-node-base
FROM ${NODE_BASE_IMAGE} AS platform-npm

FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS go-builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /go-src
COPY core/go/go.mod core/go/go.sum ./core/go/
COPY platform-api/go/go.mod platform-api/go/go.sum ./platform-api/go/
RUN cd platform-api/go && go mod download
COPY core/go/ ./core/go/
COPY platform-api/go/ ./platform-api/go/
WORKDIR /go-src/platform-api/go
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/octogee-api ./cmd/octogee-api

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072 AS builder
RUN rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/pnpm /usr/local/bin/pnpm /usr/local/bin/pnpx
COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
WORKDIR /workspace/platform-api
RUN apt-get update && apt-get install -y --no-install-recommends python3 make g++ && rm -rf /var/lib/apt/lists/*
COPY platform-api/package.json ./package.json
RUN set -eu; \
    OBS_VERSION="$(node -e 'process.stdout.write(JSON.parse(require("node:fs").readFileSync("package.json","utf8")).dependencies["obsidian-headless"])')"; \
    mkdir -p /tmp/obsidian \
    && npm install --prefix /tmp/obsidian --no-save --omit=dev --ignore-scripts --no-audit --no-fund "obsidian-headless@${OBS_VERSION}"
RUN --network=none set -eu; \
    SQLITE_DIR="$(node -e 'const { createRequire } = require("node:module"); const path = require("node:path"); const obsReq = createRequire("/tmp/obsidian/node_modules/obsidian-headless/package.json"); process.stdout.write(path.dirname(obsReq.resolve("better-sqlite3/package.json")));')"; \
    cd "$SQLITE_DIR" \
    && node /usr/local/lib/node_modules/npm/node_modules/node-gyp/bin/node-gyp.js rebuild --release --nodedir=/usr/local --jobs=2 \
    && cp build/Release/better_sqlite3.node /tmp/better_sqlite3.node

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072
ARG OS_PACKAGE_REFRESH=2026-12-07
RUN test -n "$OS_PACKAGE_REFRESH" && apt-get update && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/* /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/pnpm /usr/local/bin/pnpm /usr/local/bin/pnpx /usr/local/bin/npm /usr/local/bin/npx

WORKDIR /workspace/platform-api
COPY --from=builder /tmp/obsidian/node_modules ./node_modules
COPY --from=builder /tmp/better_sqlite3.node /tmp/better_sqlite3.node
RUN --network=none set -eu; \
    SQLITE_DIR="$(node -e 'const { createRequire } = require("node:module"); const path = require("node:path"); const obsReq = createRequire("/workspace/platform-api/node_modules/obsidian-headless/package.json"); process.stdout.write(path.dirname(obsReq.resolve("better-sqlite3/package.json")));')"; \
    mkdir -p "$SQLITE_DIR/build/Release" \
    && cp /tmp/better_sqlite3.node "$SQLITE_DIR/build/Release/better_sqlite3.node" \
    && rm /tmp/better_sqlite3.node \
    && node -e "const { createRequire } = require('node:module'); const obsReq = createRequire('/workspace/platform-api/node_modules/obsidian-headless/package.json'); const Database = obsReq('better-sqlite3'); const db = new Database(':memory:'); db.close()"
COPY --from=go-builder /out/octogee-api /usr/local/bin/octogee-api
COPY platform-api/project-home/ ./project-home/
RUN --network=none test -r node_modules/obsidian-headless/cli.js && test -r project-home/index.html

ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA}

USER node
EXPOSE 3001
ENV PORT=3001
CMD ["/usr/local/bin/octogee-api"]
