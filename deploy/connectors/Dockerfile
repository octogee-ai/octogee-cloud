FROM node:24.22.1-bookworm-slim@sha256:be8204d4bd327363357f532187b752ff62759c31bedf98e9e18fc08c9cbd605c
WORKDIR /opt/octogee
# Keep the OpenClaw plugin SDK and both channel packages on the same release.
ARG VERSION=2026.12.10
RUN npm install --ignore-scripts --no-audit --no-fund --no-package-lock \
    "openclaw@$VERSION" "@openclaw/slack@$VERSION" "@openclaw/msteams@$VERSION" \
    && npm cache clean --force
# Run only OpenClaw's own lifecycle before making the runtime read-only.
RUN npm rebuild openclaw && node node_modules/openclaw/openclaw.mjs --version
ENV HOME=/state OPENCLAW_STATE_DIR=/state/.openclaw OPENCLAW_CONFIG_PATH=/etc/octogee.json
USER node
ENTRYPOINT ["node", "/opt/octogee/node_modules/openclaw/openclaw.mjs"]
CMD ["gateway", "run"]
