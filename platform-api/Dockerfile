ARG NODE_BASE_IMAGE=octogee-node-base
FROM ${NODE_BASE_IMAGE} AS platform-npm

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
RUN --network=none cd platform-api/node_modules/better-sqlite3 \
    && node /usr/local/lib/node_modules/npm/node_modules/node-gyp/bin/node-gyp.js rebuild --release --nodedir=/usr/local --jobs=2 \
    && cp build/Release/better_sqlite3.node /tmp/better_sqlite3.node

COPY shared/tsconfig.json ./shared/
COPY shared/types/ ./shared/types/
COPY shared/server/ ./shared/server/
COPY core/tsconfig.json ./core/
COPY core/src/ ./core/src/
COPY platform-api/tsconfig.json ./platform-api/
COPY platform-api/src/ ./platform-api/src/

RUN pnpm --filter @octogee/shared build \
    && pnpm --filter @octogee/core build \
    && pnpm --filter @octogee/platform-api build

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072
ARG OS_PACKAGE_REFRESH=2026-12-07
RUN test -n "$OS_PACKAGE_REFRESH" && apt-get update && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/* /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/pnpm /usr/local/bin/pnpm /usr/local/bin/pnpx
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
COPY --from=builder /workspace/platform-api/dist ./platform-api/dist
COPY --from=builder /tmp/better_sqlite3.node /tmp/better_sqlite3.node

WORKDIR /workspace/platform-api
RUN --network=none mkdir -p node_modules/better-sqlite3/build/Release \
    && cp /tmp/better_sqlite3.node node_modules/better-sqlite3/build/Release/better_sqlite3.node \
    && rm /tmp/better_sqlite3.node \
    && node -e "const Database = require('better-sqlite3'); const db = new Database(':memory:'); db.close()"

ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA}

USER node
EXPOSE 3001
ENV PORT=3001
CMD ["node", "dist/octogee-api/src/main.js"]
