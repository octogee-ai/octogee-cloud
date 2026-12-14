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
COPY --from=platform-npm /usr/local/lib/node_modules/pnpm /usr/local/lib/node_modules/pnpm
RUN ln -sfn ../lib/node_modules/pnpm/pnpm /usr/local/bin/pnpm \
    && ln -sfn ../lib/node_modules/pnpm/pnpx /usr/local/bin/pnpx
WORKDIR /workspace
RUN apt-get update && apt-get install -y --no-install-recommends python3 make g++ && rm -rf /var/lib/apt/lists/*

COPY package.json pnpm-workspace.yaml pnpm-lock.yaml ./
COPY vendor/picomatch/ ./vendor/picomatch/
COPY shared/package.json ./shared/
COPY core/package.json ./core/
COPY core-testing/package.json ./core-testing/
COPY platform-api/package.json ./platform-api/
RUN pnpm install --frozen-lockfile --ignore-scripts --filter @octogee/platform-api...
RUN --network=none set -eu; \
    SQLITE_DIR="$(node -e 'const { createRequire } = require("node:module"); const path = require("node:path"); const apiReq = createRequire("/workspace/platform-api/package.json"); const obsReq = createRequire(apiReq.resolve("obsidian-headless/package.json")); process.stdout.write(path.dirname(obsReq.resolve("better-sqlite3/package.json")));')"; \
    cd "$SQLITE_DIR" \
    && node /usr/local/lib/node_modules/npm/node_modules/node-gyp/bin/node-gyp.js rebuild --release --nodedir=/usr/local --jobs=2 \
    && cp build/Release/better_sqlite3.node /tmp/better_sqlite3.node

COPY shared/tsconfig.json ./shared/
COPY shared/types/ ./shared/types/
COPY shared/server/ ./shared/server/
COPY core/tsconfig.json ./core/
COPY core/src/ ./core/src/
RUN pnpm --filter @octogee/shared build \
    && pnpm --filter @octogee/core build
COPY platform-api/project-seeds.mjs ./platform-api/project-seeds.mjs
RUN --network=none node platform-api/project-seeds.mjs > /tmp/project-seeds.json

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072 AS adapter-libs
RUN rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/pnpm /usr/local/bin/pnpm /usr/local/bin/pnpx
COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
COPY --from=platform-npm /usr/local/lib/node_modules/pnpm /usr/local/lib/node_modules/pnpm
RUN ln -sfn ../lib/node_modules/pnpm/pnpm /usr/local/bin/pnpm \
    && ln -sfn ../lib/node_modules/pnpm/pnpx /usr/local/bin/pnpx
WORKDIR /workspace

COPY package.json pnpm-workspace.yaml pnpm-lock.yaml ./
COPY vendor/picomatch/ ./vendor/picomatch/
COPY shared/package.json ./shared/
COPY core/package.json ./core/
COPY platform-api/package.json ./platform-api/
RUN pnpm install --frozen-lockfile --prod --ignore-scripts --filter @octogee/platform-api... && pnpm store prune

COPY --from=builder /workspace/shared/dist ./shared/dist
COPY --from=builder /workspace/core/dist ./core/dist
COPY --from=builder /tmp/better_sqlite3.node /tmp/better_sqlite3.node

WORKDIR /workspace/platform-api
RUN --network=none set -eu; \
    SQLITE_DIR="$(node -e 'const { createRequire } = require("node:module"); const path = require("node:path"); const apiReq = createRequire("/workspace/platform-api/package.json"); const obsReq = createRequire(apiReq.resolve("obsidian-headless/package.json")); process.stdout.write(path.dirname(obsReq.resolve("better-sqlite3/package.json")));')"; \
    mkdir -p "$SQLITE_DIR/build/Release" \
    && cp /tmp/better_sqlite3.node "$SQLITE_DIR/build/Release/better_sqlite3.node" \
    && rm /tmp/better_sqlite3.node \
    && node -e "const { createRequire } = require('node:module'); const apiReq = createRequire('/workspace/platform-api/package.json'); const obsReq = createRequire(apiReq.resolve('obsidian-headless/package.json')); const Database = obsReq('better-sqlite3'); const db = new Database(':memory:'); db.close()"

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072
ARG OS_PACKAGE_REFRESH=2026-12-07
RUN test -n "$OS_PACKAGE_REFRESH" && apt-get update && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/* /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/pnpm /usr/local/bin/pnpm /usr/local/bin/pnpx /usr/local/bin/npm /usr/local/bin/npx

COPY --from=adapter-libs /workspace/ /workspace/
COPY --from=go-builder /out/octogee-api /usr/local/bin/octogee-api
WORKDIR /workspace/platform-api
COPY platform-api/src/project-home/ ./project-home/
COPY --from=builder /tmp/project-seeds.json ./project-seeds.json
ENV OCTOGEE_PROJECT_SEED_CATALOG=/workspace/platform-api/project-seeds.json
RUN --network=none node --input-type=module -e 'import {getConnector} from "@octogee/core/connectors"; if(!getConnector("github")) process.exit(1)' \
    && test -r node_modules/obsidian-headless/cli.js && test -r project-home/index.html

ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA}

USER node
EXPOSE 3001
ENV PORT=3001
CMD ["/usr/local/bin/octogee-api"]
