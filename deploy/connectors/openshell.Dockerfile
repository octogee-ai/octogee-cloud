# Custom NVIDIA OpenShell sandbox image for Octogee Cloud connectors.
# Meets OpenClaw's custom OpenShell image contract:
# /bin/sh, sleep, python3, GNU stat (-c), readlink (-f), find, mkdir/mv/rm/rmdir,
# plus Node.js 24 and a dedicated non-root `sandbox` user owning /sandbox/*.
FROM node:24-bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    coreutils \
    findutils \
    python3 \
  && rm -rf /var/lib/apt/lists/*

RUN groupadd -g 1000660000 sandbox && \
    useradd -m -u 1000660000 -g sandbox -s /bin/sh sandbox && \
    install -d -o sandbox -g sandbox -m 0755 /sandbox /sandbox/workspace /sandbox/agent

USER sandbox
WORKDIR /sandbox
CMD ["sleep", "infinity"]
