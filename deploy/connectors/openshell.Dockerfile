# Hardened NVIDIA OpenShell sandbox image for Octogee Cloud.
# Meets OpenClaw's custom OpenShell image contract:
# /bin/sh, sleep, python3, GNU stat (-c), readlink (-f), find, mkdir/mv/rm/rmdir,
# plus Node.js 26, git, jq, ripgrep, procps, and a dedicated non-root `sandbox`
# user owning /sandbox/*.
FROM node:26.15.1-trixie-slim@sha256:a74d637856659a6f5bb7e8e815a0c9c0be1901711ae0d0279c1e8a53e8d0c27e

ARG BUILD_SHA=unknown

LABEL org.opencontainers.image.source="https://github.com/octogee-ai/octogee-cloud" \
      org.opencontainers.image.revision="${BUILD_SHA}" \
      org.opencontainers.image.title="octogee-openshell-sandbox" \
      org.opencontainers.image.description="Hardened NVIDIA OpenShell sandbox runtime image for Octogee Cloud"

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    coreutils \
    findutils \
    git \
    jq \
    procps \
    python3 \
    ripgrep \
  && rm -rf /var/lib/apt/lists/* \
  && git config --system core.hooksPath /dev/null

RUN groupadd -g 1000660000 sandbox && \
    useradd -m -u 1000660000 -g sandbox -s /bin/sh sandbox && \
    install -d -o sandbox -g sandbox -m 0755 /sandbox /sandbox/workspace /sandbox/agent

COPY verify-openshell-sandbox.sh /tmp/verify-openshell-sandbox.sh
RUN bash /tmp/verify-openshell-sandbox.sh && rm -f /tmp/verify-openshell-sandbox.sh

USER sandbox
WORKDIR /sandbox
CMD ["sleep", "infinity"]
