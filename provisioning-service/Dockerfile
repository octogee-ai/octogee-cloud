ARG NODE_BASE_IMAGE=octogee-node-base
FROM ${NODE_BASE_IMAGE} AS platform-npm

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072 AS builder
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
COPY provisioning-service/package.json ./provisioning-service/
RUN pnpm install --frozen-lockfile --ignore-scripts --filter @octogee/provisioning-service...

COPY shared/tsconfig.json ./shared/
COPY shared/types/ ./shared/types/
COPY shared/server/ ./shared/server/
COPY core/tsconfig.json ./core/
COPY core/src/ ./core/src/
COPY provisioning-service/tsconfig.json ./provisioning-service/
COPY provisioning-service/src ./provisioning-service/src
RUN pnpm --filter @octogee/shared build \
    && pnpm --filter @octogee/core build \
    && pnpm --filter @octogee/provisioning-service build

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072
ARG OS_PACKAGE_REFRESH=2026-12-07
RUN test -n "$OS_PACKAGE_REFRESH" && apt-get update && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends tini \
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
COPY provisioning-service/package.json ./provisioning-service/
RUN pnpm install --frozen-lockfile --prod --ignore-scripts --filter @octogee/provisioning-service... && pnpm store prune

COPY --from=builder /workspace/shared/dist ./shared/dist
COPY --from=builder /workspace/core/dist ./core/dist
COPY --from=builder /workspace/provisioning-service/dist ./provisioning-service/dist
WORKDIR /workspace/provisioning-service

ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA} \
    NODE_ENV=production
USER 1000:1000
EXPOSE 8080
ENTRYPOINT ["/usr/bin/tini", "--", "node", "dist/src/main.js"]
