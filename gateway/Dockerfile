ARG OPENCLAW_BASE_IMAGE=octogee-gateway-base
ARG RUNTIME_BASE_IMAGE=${OPENCLAW_BASE_IMAGE}
ARG GATEWAY_SYSTEM_IMAGE=${OPENCLAW_BASE_IMAGE}

FROM ${OPENCLAW_BASE_IMAGE} AS openclaw-base

FROM ${GATEWAY_SYSTEM_IMAGE} AS gateway-dependencies

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

USER root
WORKDIR /octogee

COPY --chown=node:node package.json pnpm-workspace.yaml pnpm-lock.yaml /octogee/
COPY --chown=node:node vendor/picomatch/ /octogee/vendor/picomatch/
COPY --chown=node:node shared/package.json /octogee/shared/
COPY --chown=node:node core/package.json /octogee/core/
COPY --chown=node:node gateway-supervisor/package.json /octogee/gateway-supervisor/
COPY --chown=node:node gateway/extensions/platform/octogee-access-tools/package.json /octogee/gateway/extensions/platform/octogee-access-tools/
COPY --chown=node:node gateway/extensions/platform/octogee-activity-tools/package.json /octogee/gateway/extensions/platform/octogee-activity-tools/
COPY --chown=node:node gateway/extensions/platform/octogee-broker-tools/package.json /octogee/gateway/extensions/platform/octogee-broker-tools/
COPY --chown=node:node gateway/extensions/platform/octogee-chat-tools/package.json /octogee/gateway/extensions/platform/octogee-chat-tools/
COPY --chown=node:node gateway/extensions/platform/octogee-status-tools/package.json /octogee/gateway/extensions/platform/octogee-status-tools/
COPY --chown=node:node gateway/extensions/platform/octogee-voice-tools/package.json /octogee/gateway/extensions/platform/octogee-voice-tools/
COPY --chown=node:node gateway/extensions/platform/octogee-web-tools/package.json /octogee/gateway/extensions/platform/octogee-web-tools/
COPY --chown=node:node gateway/extensions/platform/octogee-workspace-tools/package.json /octogee/gateway/extensions/platform/octogee-workspace-tools/

RUN pnpm install --frozen-lockfile \
    --filter @octogee/shared... \
    --filter @octogee/core... \
    --filter @octogee/gateway-supervisor... \
    --filter "./gateway/extensions/platform/*"

FROM ${GATEWAY_SYSTEM_IMAGE} AS gateway-production-dependencies

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

USER root
WORKDIR /octogee

COPY --chown=node:node package.json pnpm-workspace.yaml pnpm-lock.yaml /octogee/
COPY --chown=node:node vendor/picomatch/ /octogee/vendor/picomatch/
COPY --chown=node:node shared/package.json /octogee/shared/
COPY --chown=node:node core/package.json /octogee/core/
COPY --chown=node:node gateway-supervisor/package.json /octogee/gateway-supervisor/

RUN pnpm install --frozen-lockfile --prod \
    --filter @octogee/shared... \
    --filter @octogee/core... \
    --filter @octogee/gateway-supervisor... \
    && pnpm store prune \
    && mkdir -p /octogee/scripts \
    && mv /octogee/gateway-supervisor/node_modules /octogee/scripts/node_modules

FROM scratch AS product
COPY gateway/extensions/platform/ /gateway/extensions/
COPY templates/tiers/ /templates/tiers/

FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS octogee-supervisor-builder

ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY gateway-supervisor/go/go.mod gateway-supervisor/go/go.sum /src/
RUN go mod download
COPY gateway-supervisor/go/ /src/
# Match the native Kind check. Use false for a bundled provisioner rebuild.
ARG KIND_NATIVE_PROVISIONER=true
RUN case "$KIND_NATIVE_PROVISIONER" in \
      false) tags='' ;; \
      true) tags=kind_native_provisioner ;; \
      *) echo "Expected true or false for KIND_NATIVE_PROVISIONER" >&2; exit 2 ;; \
    esac && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -tags "$tags" -trimpath -ldflags="-s -w" -o /out/octogee-supervisor .

# The manual check compares this binary with the process at every new mount.
FROM scratch AS kind-native-binary
COPY --from=octogee-supervisor-builder /out/octogee-supervisor /octogee-supervisor

FROM ${GATEWAY_SYSTEM_IMAGE} AS gateway-build

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

USER root
WORKDIR /octogee
COPY --from=gateway-dependencies /octogee /octogee

COPY --chown=node:node shared/tsconfig.json /octogee/shared/
COPY --chown=node:node shared/types/ /octogee/shared/types/
COPY --chown=node:node shared/server/ /octogee/shared/server/
COPY --chown=node:node core/tsconfig.json /octogee/core/
COPY --chown=node:node core/src/ /octogee/core/src/
RUN pnpm --filter @octogee/shared build \
    && pnpm --filter @octogee/core build

RUN cp -a /octogee/gateway-supervisor /octogee/scripts
WORKDIR /octogee/scripts

COPY --chown=node:node gateway-supervisor/entrypoints/ /octogee/scripts/entrypoints/
COPY --chown=node:node gateway-supervisor/libexec/ /octogee/scripts/libexec/
COPY --chown=node:node gateway-supervisor/secret-resolver.mjs /octogee/scripts/
COPY --chown=node:node gateway-supervisor/publish-gateway-token.mjs /octogee/scripts/
COPY --chown=node:node gateway-supervisor/tsconfig.json /octogee/scripts/
COPY --chown=node:node gateway-supervisor/lib/ /octogee/scripts/lib/
COPY --chown=node:node gateway-supervisor/src/ /octogee/scripts/src/
RUN printf '%s\n' \
      'import { spawn } from "node:child_process";' \
      'const child = spawn("/usr/local/bin/octogee-vm-gateway-agent", process.argv.slice(2), { stdio: "inherit" });' \
      'for (const sig of ["SIGTERM", "SIGINT"] as const) {' \
      '  process.on(sig, () => { child.kill(sig); });' \
      '}' \
      'child.on("error", (err: Error) => { console.error(err); process.exit(1); });' \
      'child.on("exit", (code: number | null, signal: NodeJS.Signals | null) => {' \
      '  if (signal) { process.kill(process.pid, signal); return; }' \
      '  process.exit(code ?? 1);' \
      '});' \
      > /octogee/scripts/entrypoints/vm-gateway-agent.ts \
    && chown node:node /octogee/scripts/entrypoints/vm-gateway-agent.ts
COPY --chown=node:node gateway-supervisor/ops/verify-native-modules.mjs /octogee/scripts/ops/
COPY --chown=node:node gateway-supervisor/ops/migrate-user-stores.ts \
      gateway-supervisor/ops/write-image-agent-schema-descriptor.ts /octogee/scripts/ops/
RUN /octogee/scripts/node_modules/.bin/esbuild /octogee/scripts/secret-resolver.mjs \
      --bundle --platform=node --format=esm \
      --outfile=/tmp/octogee-secret-resolver.mjs \
    && cp /tmp/octogee-secret-resolver.mjs /octogee/scripts/secret-resolver.mjs \
    && rm /tmp/octogee-secret-resolver.mjs

RUN /octogee/scripts/node_modules/.bin/esbuild /octogee/scripts/entrypoints/source-transfer-stage.ts \
      --bundle --platform=node --format=esm --packages=external \
      --outfile=/octogee/scripts/source-transfer-stage.mjs
RUN /octogee/scripts/node_modules/.bin/esbuild \
      /octogee/scripts/entrypoints/supervise-runner.ts \
      /octogee/scripts/entrypoints/openclaw-subscriptions.ts \
      /octogee/scripts/entrypoints/provisioner.ts \
      /octogee/scripts/entrypoints/byosub-syncback-runner.ts \
      /octogee/scripts/entrypoints/runner-metrics-exporter.ts \
      --bundle --platform=node --format=esm --packages=external \
      --outdir=/octogee/scripts/shared-runners --out-extension:.js=.mjs
RUN /octogee/scripts/node_modules/.bin/esbuild \
      /octogee/scripts/entrypoints/gateway-boot.ts \
      /octogee/scripts/entrypoints/shared-maintenance-startup.ts \
      /octogee/scripts/entrypoints/prestop-flush.ts \
      /octogee/scripts/entrypoints/user-identity.ts \
      /octogee/scripts/entrypoints/clean-user-project-placeholders.ts \
      /octogee/scripts/entrypoints/claim-ephemeral-writer.ts \
      /octogee/scripts/entrypoints/recover-restarted-gateway-container-locks.ts \
      /octogee/scripts/entrypoints/system-config-restore.ts \
      /octogee/scripts/entrypoints/configured-user-bootstrap.ts \
      /octogee/scripts/entrypoints/isolated-runtime-state-restore.ts \
      /octogee/scripts/entrypoints/agent-anchor-restore.ts \
      /octogee/scripts/entrypoints/pre-boot-config.ts \
      /octogee/scripts/entrypoints/ensure-configured-agent-runtime-dirs.ts \
      /octogee/scripts/entrypoints/user-claim.ts \
      /octogee/scripts/entrypoints/github-cli-auth-hydrate.ts \
      /octogee/scripts/entrypoints/surge-openclaw-supervisor.ts \
      /octogee/scripts/entrypoints/prepare-openclaw-sqlite-journals.ts \
      /octogee/scripts/entrypoints/openclaw-boot-sentinel.ts \
      /octogee/scripts/entrypoints/isolated-toolchain-hydrator.ts \
      /octogee/scripts/entrypoints/system-config-watch.ts \
      --bundle --platform=node --format=esm --packages=external \
      --outdir=/octogee/scripts/bundled-entrypoints --out-extension:.js=.mjs

RUN /octogee/scripts/node_modules/.bin/tsc -p tsconfig.json --noEmit \
    || { echo "Type-check failed — fix errors before deploying" >&2; exit 1; }

COPY --chown=node:node gateway/extensions/platform/ /octogee/extensions/
COPY --chown=node:node --from=product gateway/extensions/ /octogee/extensions/
COPY --chown=node:node gateway/build-extensions.mjs \
      gateway/extension-manifest.mjs \
      gateway/verify-extension-bundles.mjs \
      /octogee/gateway/
RUN OCTOGEE_EXTENSION_NODE_PATH=/octogee/gateway/extensions/platform/octogee-access-tools/node_modules \
    node /octogee/gateway/build-extensions.mjs \
      /octogee/extensions \
      /octogee/scripts/node_modules/.bin/esbuild

COPY gateway/bundled-extensions/octogee-identity-tools/ /octogee/bundled-extensions/octogee-identity-tools/
RUN /octogee/scripts/node_modules/.bin/esbuild /octogee/bundled-extensions/octogee-identity-tools/index.ts \
      --bundle --platform=node --format=esm --target=node24 --packages=external \
      --alias:@octogee/core=/octogee/core/dist --alias:@octogee/shared=/octogee/shared/dist \
      --outfile=/octogee/bundled-extensions/octogee-identity-tools/index.js \
    && rm /octogee/bundled-extensions/octogee-identity-tools/index.ts

RUN --mount=type=bind,from=openclaw-base,source=/usr/local/lib/node_modules/openclaw,target=/usr/local/lib/node_modules/openclaw,readonly \
    node /octogee/gateway/verify-extension-bundles.mjs /octogee/extensions /usr/local/lib/node_modules/openclaw

FROM gateway-build AS gateway-payload

RUN rm -rf /octogee/node_modules \
    /octogee/scripts/node_modules \
    /octogee/core/node_modules \
    /octogee/core/src \
    /octogee/core/tsconfig.json \
    /octogee/core/.tsbuildinfo \
    /octogee/shared/node_modules \
    /octogee/shared/types \
    /octogee/shared/server \
    /octogee/shared/tsconfig.json \
    /octogee/shared/.tsbuildinfo \
    /octogee/gateway-supervisor \
    /octogee/gateway/extensions

FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS vm-gateway-agent-builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64

WORKDIR /src/vm-gateway-agent
COPY vm-gateway-agent/go.mod ./
COPY vm-gateway-agent/*.go ./
RUN mkdir -p /out \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/octogee-vm-gateway-agent .

FROM ${RUNTIME_BASE_IMAGE} AS gateway-runtime

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

USER root

COPY --link --from=gateway-production-dependencies --chown=1000:1000 /octogee/node_modules /octogee/node_modules
COPY --link --from=gateway-production-dependencies --chown=1000:1000 /octogee/scripts/node_modules /octogee/scripts/node_modules
COPY --link --from=gateway-production-dependencies --chown=1000:1000 /octogee/core/node_modules /octogee/core/node_modules
COPY --link --from=gateway-production-dependencies --chown=1000:1000 /octogee/shared/node_modules /octogee/shared/node_modules
COPY --from=gateway-payload --chown=node:node /octogee/core /octogee/core
COPY --from=gateway-payload --chown=node:node /octogee/scripts /octogee/scripts
COPY --from=gateway-payload --chown=node:node /octogee/shared /octogee/shared
COPY --from=gateway-payload --chown=node:node /octogee/extensions /octogee/extensions
COPY --from=vm-gateway-agent-builder /out/octogee-vm-gateway-agent /usr/local/bin/octogee-vm-gateway-agent
COPY --from=gateway-payload --chown=root:root /octogee/bundled-extensions/octogee-identity-tools /usr/local/lib/node_modules/openclaw/dist/extensions/octogee-identity-tools
COPY --from=octogee-supervisor-builder /out/octogee-supervisor /usr/local/bin/octogee-supervisor
COPY deploy/cloud-sql/octogee-pg-server-ca.pem /etc/ssl/certs/octogee-postgres-ca.pem
RUN chmod 755 /usr/local/bin/octogee-supervisor \
    && printf '#!/bin/sh\nexec /usr/local/bin/octogee-supervisor secret-resolver "$@"\n' > /octogee/scripts/secret-resolver.mjs \
    && chown node:node /octogee/scripts/secret-resolver.mjs \
    && chown root:root /octogee/scripts \
    && chmod 755 /octogee/scripts \
    && chmod 500 /octogee/scripts/secret-resolver.mjs
RUN node /octogee/scripts/ops/verify-native-modules.mjs
RUN /octogee/scripts/node_modules/.bin/tsx /octogee/scripts/ops/write-image-agent-schema-descriptor.ts \
    && rm /octogee/scripts/ops/write-image-agent-schema-descriptor.ts

# Workspace templates are runtime data and bypass the build stage.
COPY --chown=node:node templates/claws/ /octogee/templates/claws/
COPY --chown=node:node templates/github-workflow/ /octogee/templates/github-workflow/
COPY --chown=node:node templates/shared/ /octogee/templates/shared/
COPY --chown=node:node templates/tiers/ /octogee/templates/tiers/
COPY --chown=node:node --from=product templates/ /octogee/templates/

# ── Computer-use skills ────────────────────────────────────────────────────
COPY gateway/hobby-skills /opt/octogee/skills/computer-x11
COPY gateway/cua-skills /tmp/cua-skills
COPY gateway/install-cua-skills.mjs /tmp/install-cua-skills.mjs
RUN node /tmp/install-cua-skills.mjs "$(npm root -g)/openclaw" /tmp/cua-skills /opt/octogee/skills/computer \
    && rm -rf /tmp/cua-skills /tmp/install-cua-skills.mjs

# ── Entrypoint + config templates ──────────────────────────────────────────
COPY --chown=node:node gateway/openclaw.template.json /octogee/gateway/openclaw.template.json
COPY --chown=node:node gateway/openclaw.isolated.template.json /octogee/gateway/openclaw.isolated.template.json
COPY --chown=node:node gateway/workflow-tools.mjs /octogee/gateway/workflow-tools.mjs
COPY --chown=node:node gateway/apply-gateway-class-policy.mjs /octogee/gateway/apply-gateway-class-policy.mjs
COPY --chown=node:node gateway/quarantine-user-cron-jobs.mjs /octogee/gateway/quarantine-user-cron-jobs.mjs
COPY --chmod=755 gateway/shared-auxiliary-runner.sh /octogee/gateway/shared-auxiliary-runner.sh
COPY --chmod=755 gateway/bundled-entrypoint-runner.sh /octogee/gateway/bundled-entrypoint-runner.sh
COPY gateway/entrypoint.sh /usr/local/bin/entrypoint.sh
COPY gateway/gateway-class-dual-read.sh /usr/local/libexec/gateway-class-dual-read.sh
COPY gateway/desktop-node.sh /usr/local/bin/octogee-desktop-node
COPY gateway/hobby-desktop.sh /usr/local/bin/octogee-hobby-desktop
COPY gateway/hobby-session.sh /usr/local/bin/octogee-hobby-session
COPY desktop/rootfs/usr/local/bin/octo-desktop-browser /usr/local/bin/octo-desktop-browser
COPY desktop/rootfs/usr/local/bin/octo-desktop-control /usr/local/bin/octo-desktop-control
COPY desktop/rootfs/usr/share/omarchy/octo-desktop/desk /usr/share/omarchy/octo-desktop/desk
COPY desktop/image/rootfs/etc/chromium/policies/managed/octogee-desk.json /etc/chromium/policies/managed/octogee-desk.json
COPY gateway/hobby-desktop/rc.xml gateway/hobby-desktop/menu.xml gateway/hobby-desktop/tint2rc /usr/share/octogee/hobby-desktop/
COPY gateway/hobby-desktop/theme /usr/share/themes/Octogee
COPY gateway/hobby-desktop/applications /usr/share/applications
COPY gateway/hobby-desktop/icons/hicolor /usr/share/icons/hicolor
COPY gateway/octogee /usr/local/bin/octogee
COPY gateway/octo-desk /usr/local/bin/octo-desk
COPY --chmod=755 gateway/octo-project /usr/local/bin/octo-project
COPY gateway/octo-desktop-style /usr/local/bin/octo-desktop-style
COPY gateway/isolated-toolchain-wrapper.sh /usr/local/libexec/octogee-isolated-toolchain
COPY gateway/verify-openclaw-runtime-deps.sh /usr/local/bin/verify-openclaw-runtime-deps
COPY gateway/verify-runtime-image.sh /usr/local/bin/verify-runtime-image
COPY gateway/verify-config-templates.mjs /usr/local/libexec/verify-config-templates.mjs
COPY gateway/extension-manifest.mjs /usr/local/libexec/extension-manifest.mjs
COPY gateway/verify-extension-bundles.mjs /usr/local/libexec/verify-extension-bundles.mjs
ARG OPENCLAW_RUNTIME_PLUGINS=mattermost,parallel-plugin,codex
ARG ENABLE_BUILDER_TOOLCHAIN_WRAPPER=false
RUN chmod 755 /usr/local/bin/octogee-hobby-desktop /usr/local/bin/octogee-hobby-session /usr/local/bin/octo-desktop-browser /usr/local/bin/octo-desktop-control /usr/local/bin/entrypoint.sh /usr/local/bin/octogee-desktop-node /usr/local/bin/octogee /usr/local/bin/octo-desk /usr/local/bin/octo-desktop-style /usr/local/bin/verify-openclaw-runtime-deps /usr/local/bin/verify-runtime-image /usr/local/libexec/octogee-isolated-toolchain \
    && /usr/local/bin/verify-openclaw-runtime-deps "$OPENCLAW_RUNTIME_PLUGINS" \
    && case "$ENABLE_BUILDER_TOOLCHAIN_WRAPPER" in \
      false) \
        test -x /usr/local/bin/claude \
        && test -x /usr/local/bin/codex \
        && test -x /usr/bin/chromium \
        && test -x /usr/bin/gtk-launch \
        && test -x /usr/bin/tint2 \
        && test -x /usr/bin/sakura \
        && test -x /usr/bin/mousepad \
        && test -f /usr/share/themes/Octogee/openbox-3/themerc \
        && python3 -c 'import xml.etree.ElementTree as tree; tree.parse("/usr/share/octogee/hobby-desktop/rc.xml"); tree.parse("/usr/share/octogee/hobby-desktop/menu.xml")' \
        && grep -qxF 'Exec=/usr/local/bin/octo-desktop-browser --new-window %U' /usr/share/applications/chromium.desktop \
        ;; \
      true) \
        rm -f /usr/local/bin/claude /usr/local/bin/codex /usr/bin/chromium \
        && ln -s /usr/local/libexec/octogee-isolated-toolchain /usr/local/bin/claude \
        && ln -s /usr/local/libexec/octogee-isolated-toolchain /usr/local/bin/codex \
        && ln -s /usr/local/libexec/octogee-isolated-toolchain /usr/bin/chromium \
        ;; \
      *) \
        echo "ENABLE_BUILDER_TOOLCHAIN_WRAPPER must be true or false" >&2 \
        && exit 2 \
        ;; \
    esac

# ── Runtime image gate ──────────────────────────────────────────────────────
ARG IMAGE_PROFILE=gateway
RUN /usr/local/bin/verify-runtime-image "$IMAGE_PROFILE" \
    && cd /octogee/scripts \
    && node --input-type=module -e 'import { beginWorkspaceIdentityBoot } from "@octogee/core/openclaw-workspace-bootstrap"; beginWorkspaceIdentityBoot({ GATEWAY_CLASS: "shared" });'

COPY gateway/.bashrc /etc/skel/.bashrc
COPY gateway/.bashrc /home/node/.bashrc
RUN chown node:node /home/node/.bashrc \
    && install -d -o node -g node /home/node/.cache

# Restore working directory + non-root user
WORKDIR /home/node
USER node
RUN --mount=type=bind,source=gateway/verify-management-runtime.mjs,target=/tmp/verify-management-runtime.mjs,readonly \
    node /tmp/verify-management-runtime.mjs
RUN node /usr/local/libexec/verify-config-templates.mjs /octogee/gateway /octogee/extensions /opt/openclaw-runtime-deps/npm

ENV OCTOGEE_TEMPLATES_DIR=/octogee/templates
ENV PATH=/work/cache/toolchains/active/bin:${PATH}

# Suppress Node.js deprecation warnings (punycode etc.) from third-party deps
ENV NODE_OPTIONS=--no-deprecation
ENV OPENCLAW_OFFLINE=1
ENV CLAUDE_BIN=/usr/local/bin/claude

# Build SHA — injected by Cloud Build via --build-arg
ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA}

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
