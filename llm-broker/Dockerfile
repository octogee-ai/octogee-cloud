ARG NODE_BASE_IMAGE=octogee-node-base
FROM ${NODE_BASE_IMAGE} AS platform-npm

# Build context: platform/.
FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072 AS builder
RUN rm -rf /usr/local/lib/node_modules/npm
COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
WORKDIR /llm-broker
COPY core/package.json /core/package.json
COPY core/dist /core/dist
COPY shared/package.json /shared/package.json
COPY shared/dist /shared/dist
COPY core-testing/package.json /core-testing/package.json
COPY core-testing/dist /core-testing/dist
COPY llm-broker/.npmrc llm-broker/package.json llm-broker/package-lock.json ./
COPY llm-broker/vendor/picomatch/ ./vendor/picomatch/
RUN npm ci --ignore-scripts
COPY scripts/ops/sync-local-file-deps.mjs /scripts/ops/sync-local-file-deps.mjs
COPY llm-broker/tsconfig.json ./
COPY llm-broker/src/ ./src/
RUN npm run build

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072
ARG OS_PACKAGE_REFRESH=2026-12-07
RUN test -n "$OS_PACKAGE_REFRESH" && apt-get update && apt-get upgrade -y \
    && rm -rf /var/lib/apt/lists/* /usr/local/lib/node_modules/npm
COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
WORKDIR /llm-broker
COPY core/package.json /core/package.json
COPY core/dist /core/dist
COPY shared/package.json /shared/package.json
COPY shared/dist /shared/dist
COPY llm-broker/.npmrc llm-broker/package.json llm-broker/package-lock.json ./
COPY llm-broker/vendor/picomatch/ ./vendor/picomatch/
RUN npm ci --omit=dev --ignore-scripts && npm cache clean --force
COPY --from=builder /llm-broker/dist ./dist

ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA}

USER node
EXPOSE 3010
ENV PORT=3010
CMD ["node", "dist/main.js"]
