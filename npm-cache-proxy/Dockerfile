ARG NODE_BASE_IMAGE=octogee-node-base
FROM ${NODE_BASE_IMAGE} AS platform-npm

# Build context: platform/.
FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072 AS builder
RUN rm -rf /usr/local/lib/node_modules/npm
COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
WORKDIR /npm-cache-proxy
COPY core/package.json /core/package.json
COPY core/dist /core/dist
COPY shared/package.json /shared/package.json
COPY shared/dist /shared/dist
COPY npm-cache-proxy/.npmrc npm-cache-proxy/package.json npm-cache-proxy/package-lock.json ./
COPY npm-cache-proxy/vendor/picomatch/ ./vendor/picomatch/
RUN npm ci --ignore-scripts
COPY scripts/ops/sync-local-file-deps.mjs /scripts/ops/sync-local-file-deps.mjs
COPY npm-cache-proxy/tsconfig.json ./
COPY npm-cache-proxy/src/ ./src/
RUN npm run build

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072
ARG OS_PACKAGE_REFRESH=2026-12-07
RUN test -n "$OS_PACKAGE_REFRESH" && apt-get update && apt-get upgrade -y \
    && rm -rf /var/lib/apt/lists/* /usr/local/lib/node_modules/npm
COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
WORKDIR /npm-cache-proxy
COPY core/package.json /core/package.json
COPY core/dist /core/dist
COPY shared/package.json /shared/package.json
COPY shared/dist /shared/dist
COPY npm-cache-proxy/.npmrc npm-cache-proxy/package.json npm-cache-proxy/package-lock.json ./
COPY npm-cache-proxy/vendor/picomatch/ ./vendor/picomatch/
RUN npm ci --omit=dev --ignore-scripts && npm cache clean --force
COPY --from=builder /npm-cache-proxy/dist ./dist

ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA}

USER node
EXPOSE 3005
ENV PORT=3005
CMD ["node", "dist/main.js"]
