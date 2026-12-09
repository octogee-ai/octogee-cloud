ARG NODE_BASE_IMAGE=octogee-node-base

FROM scratch AS overlay
COPY fleet-controller/src/main.ts /src/main.ts

FROM scratch AS product
COPY charts/octogee/values*.yaml /charts/octogee/
COPY charts/octogee-gateway/values*.yaml /charts/octogee-gateway/

FROM ${NODE_BASE_IMAGE} AS platform-npm

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072 AS builder
RUN rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/pnpm /usr/local/bin/pnpm /usr/local/bin/pnpx
COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
COPY --from=platform-npm /usr/local/lib/node_modules/pnpm /usr/local/lib/node_modules/pnpm
RUN ln -sfn ../lib/node_modules/pnpm/pnpm /usr/local/bin/pnpm \
    && ln -sfn ../lib/node_modules/pnpm/pnpx /usr/local/bin/pnpx
WORKDIR /app

COPY package.json pnpm-workspace.yaml pnpm-lock.yaml ./
COPY vendor/picomatch/ ./vendor/picomatch/
COPY shared/package.json ./shared/
COPY core/package.json ./core/
COPY core-testing/package.json ./core-testing/
COPY fleet-controller/package.json ./fleet-controller/
RUN pnpm install --frozen-lockfile --ignore-scripts --filter @octogee/fleet-controller...

COPY shared/tsconfig.json ./shared/
COPY shared/types/ ./shared/types/
COPY shared/server/ ./shared/server/
COPY core/tsconfig.json ./core/
COPY core/src/ ./core/src/
COPY fleet-controller/tsconfig.json ./fleet-controller/
COPY fleet-controller/src ./fleet-controller/src
COPY --from=overlay / ./fleet-controller/

RUN pnpm --filter @octogee/shared build \
    && pnpm --filter @octogee/core build \
    && pnpm --filter @octogee/fleet-controller build

FROM node:26.13.0-slim@sha256:5adad64f9a1fca2d51972caa65983634c8a774eb300d72b20f7f2a0f60368072
ARG OS_PACKAGE_REFRESH=2026-12-07
RUN test -n "$OS_PACKAGE_REFRESH" && apt-get update && apt-get upgrade -y \
    && rm -rf /var/lib/apt/lists/* /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/pnpm /usr/local/bin/pnpm /usr/local/bin/pnpx
COPY --from=platform-npm /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
COPY --from=platform-npm /usr/local/lib/node_modules/pnpm /usr/local/lib/node_modules/pnpm
RUN ln -sfn ../lib/node_modules/pnpm/pnpm /usr/local/bin/pnpm \
    && ln -sfn ../lib/node_modules/pnpm/pnpx /usr/local/bin/pnpx
COPY deploy/cloud-sql/octogee-pg-server-ca.pem /etc/ssl/certs/octogee-postgres-ca.pem

ARG HELM_VERSION=v4.3.1
ARG KUBECTL_VERSION=v1.36.6

RUN apt-get update \
  && apt-get install -y --no-install-recommends ca-certificates curl tini \
  && rm -rf /var/lib/apt/lists/* \
  && case "$(dpkg --print-architecture)" in \
       amd64) HELM_SHA256=0403a88ae20913d11b10a2467b50087721fea7581736da6b9d3992f5357fe54b; KUBECTL_SHA256=29818b6729dc9262b692307470d0558d027725e738be5dd47c760261868a2634 ;; \
       arm64) HELM_SHA256=8cf8f66ecbc252ac8f7f06cca68aba88508ddfde3a6a34feb1678ad1694b4f88; KUBECTL_SHA256=35507ef408c3d38849e5d3203e18f8e861db822aa664101a9ced0869edd06046 ;; \
       *) echo "Unsupported controller architecture" >&2; exit 1 ;; \
     esac \
  && echo "Installing helm ${HELM_VERSION}" \
  && curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 "https://get.helm.sh/helm-${HELM_VERSION}-linux-$(dpkg --print-architecture).tar.gz" \
       --output /tmp/helm.tar.gz \
  && echo "${HELM_SHA256}  /tmp/helm.tar.gz" | sha256sum -c - \
  && tar -xz -f /tmp/helm.tar.gz -C /tmp \
  && mv "/tmp/linux-$(dpkg --print-architecture)/helm" /usr/local/bin/helm \
  && rm -rf "/tmp/linux-$(dpkg --print-architecture)" /tmp/helm.tar.gz \
  && echo "Installing kubectl ${KUBECTL_VERSION}" \
  && curl -fsSL -o /usr/local/bin/kubectl \
       "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/$(dpkg --print-architecture)/kubectl" \
  && echo "${KUBECTL_SHA256}  /usr/local/bin/kubectl" | sha256sum -c - \
  && chmod +x /usr/local/bin/kubectl \
  && helm version --short \
  && helm upgrade --help | grep -q -- '--server-side' \
  && helm upgrade --help | grep -q -- '--force-conflicts' \
  && helm upgrade --help | grep -q -- '--take-ownership' \
  && kubectl version --client=true

WORKDIR /app
COPY package.json pnpm-workspace.yaml pnpm-lock.yaml ./
COPY vendor/picomatch/ ./vendor/picomatch/
COPY shared/package.json ./shared/
COPY core/package.json ./core/
COPY fleet-controller/package.json ./fleet-controller/
RUN pnpm install --frozen-lockfile --prod --ignore-scripts --filter @octogee/fleet-controller... && pnpm store prune

COPY --from=builder /app/shared/dist ./shared/dist
COPY --from=builder /app/core/dist ./core/dist
COPY --from=builder /app/fleet-controller/dist ./fleet-controller/dist
WORKDIR /app/fleet-controller
COPY --from=overlay / ./

COPY charts/octogee         /charts/octogee
COPY charts/octogee-gateway /charts/octogee-gateway
COPY --from=product charts/octogee/values*.yaml         /charts/octogee/
COPY --from=product charts/octogee-gateway/values*.yaml /charts/octogee-gateway/

USER 1000:1000
ENTRYPOINT ["/usr/bin/tini", "--", "node", "dist/fleet-controller/src/main.js"]
