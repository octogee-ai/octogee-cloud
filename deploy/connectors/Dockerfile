FROM node:26.15.0-bookworm-slim@sha256:4a5807762790d6e489c993634938788d597859e636be4c5219f4f3690119ba2f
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
