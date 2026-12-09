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
COPY core-testing/package.json ./core-testing/
COPY gateway-edge/package.json ./gateway-edge/
RUN pnpm install --frozen-lockfile --ignore-scripts --filter @octogee/gateway-edge...

COPY shared/tsconfig.json ./shared/
COPY shared/types/ ./shared/types/
COPY shared/server/ ./shared/server/
COPY core/tsconfig.json ./core/
COPY core/src/ ./core/src/
COPY gateway-edge/tsconfig.json ./gateway-edge/
COPY gateway-edge/src/ ./gateway-edge/src/
RUN pnpm --filter @octogee/shared build \
    && pnpm --filter @octogee/core build \
    && pnpm --filter @octogee/gateway-edge build

FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS gitleaks-builder
ARG GITLEAKS_VERSION=8.30.1
RUN GODEBUG=http2client=0 CGO_ENABLED=0 go install \
      -ldflags="-X github.com/zricethezav/gitleaks/v8/version.Version=${GITLEAKS_VERSION} -X github.com/zricethezav/gitleaks/v8/version.DefaultMsg=${GITLEAKS_VERSION}" \
      github.com/zricethezav/gitleaks/v8@v${GITLEAKS_VERSION} \
    && test "$(/go/bin/gitleaks version)" = "${GITLEAKS_VERSION}"

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072
ARG OS_PACKAGE_REFRESH=2026-12-07
RUN test -n "$OS_PACKAGE_REFRESH" && apt-get update && apt-get upgrade -y \
    && rm -rf /var/lib/apt/lists/* /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/pnpm /usr/local/bin/pnpm /usr/local/bin/pnpx
COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
COPY --from=platform-npm /usr/local/lib/node_modules/pnpm /usr/local/lib/node_modules/pnpm
RUN ln -sfn ../lib/node_modules/pnpm/pnpm /usr/local/bin/pnpm \
    && ln -sfn ../lib/node_modules/pnpm/pnpx /usr/local/bin/pnpx
COPY deploy/cloud-sql/octogee-pg-server-ca.pem /etc/ssl/certs/octogee-postgres-ca.pem
WORKDIR /workspace
RUN apt-get update && apt-get install -y --no-install-recommends \
    git \
    openssh-client \
    curl \
    ca-certificates \
    tini \
    && rm -rf /var/lib/apt/lists/*
COPY --from=gitleaks-builder /go/bin/gitleaks /usr/local/bin/gitleaks
COPY package.json pnpm-workspace.yaml pnpm-lock.yaml ./
COPY vendor/picomatch/ ./vendor/picomatch/
COPY shared/package.json ./shared/
COPY core/package.json ./core/
COPY gateway-edge/package.json ./gateway-edge/
RUN pnpm install --frozen-lockfile --prod --ignore-scripts --filter @octogee/gateway-edge... && pnpm store prune
COPY --from=builder /workspace/shared/dist ./shared/dist
COPY --from=builder /workspace/core/dist ./core/dist
COPY --from=builder /workspace/gateway-edge/dist ./gateway-edge/dist
WORKDIR /workspace/gateway-edge
COPY gateway-edge/agent-import-gitleaks.toml ./agent-import-gitleaks.toml
USER node
EXPOSE 3001
ENV PORT=3001
ENTRYPOINT ["/usr/bin/tini", "--", "docker-entrypoint.sh"]
CMD ["node", "dist/gateway-edge/src/main.js"]
