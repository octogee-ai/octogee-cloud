FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS go-builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
WORKDIR /src
COPY core/go/go.mod core/go/go.sum ./core/go/
COPY gateway-supervisor/go/go.mod gateway-supervisor/go/go.sum ./gateway-supervisor/go/
COPY gateway-edge/go/go.mod gateway-edge/go/go.sum ./gateway-edge/go/
RUN cd gateway-edge/go && go mod download
COPY core/go/turncap/ ./core/go/turncap/
COPY gateway-supervisor/go/modelconfig/ ./gateway-supervisor/go/modelconfig/
COPY gateway-supervisor/go/workspacegit/ ./gateway-supervisor/go/workspacegit/
COPY gateway-supervisor/go/configinvariants/ ./gateway-supervisor/go/configinvariants/
COPY gateway-supervisor/go/workspacelease/ ./gateway-supervisor/go/workspacelease/
COPY gateway-supervisor/go/builderidentity/ ./gateway-supervisor/go/builderidentity/
COPY gateway-supervisor/go/workspaceidentity/ ./gateway-supervisor/go/workspaceidentity/
COPY gateway-supervisor/go/fleethttpauth/ ./gateway-supervisor/go/fleethttpauth/
COPY gateway-supervisor/go/internal/ ./gateway-supervisor/go/internal/
COPY gateway-edge/go/ ./gateway-edge/go/
RUN cd gateway-edge/go \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/octogee-gateway-edge ./cmd/gateway-edge

FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS gitleaks-builder
ARG GITLEAKS_VERSION=8.30.1
RUN GODEBUG=http2client=0 CGO_ENABLED=0 go install \
      -ldflags="-X github.com/zricethezav/gitleaks/v8/version.Version=${GITLEAKS_VERSION} -X github.com/zricethezav/gitleaks/v8/version.DefaultMsg=${GITLEAKS_VERSION}" \
      github.com/zricethezav/gitleaks/v8@v${GITLEAKS_VERSION} \
    && test "$(/go/bin/gitleaks version)" = "${GITLEAKS_VERSION}"

FROM debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c
ARG OS_PACKAGE_REFRESH=2026-12-30
ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA}
RUN test -n "$OS_PACKAGE_REFRESH" && apt-get update && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends \
      git \
      openssh-client \
      curl \
      ca-certificates \
      tini \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 998 edge \
    && useradd -u 999 -g 998 -m -s /usr/sbin/nologin edge \
    && groupadd -g 1000 node \
    && useradd -u 1000 -g 1000 -m -s /usr/sbin/nologin node
COPY deploy/cloud-sql/octogee-pg-server-ca.pem /etc/ssl/certs/octogee-postgres-ca.pem
COPY --from=gitleaks-builder /go/bin/gitleaks /usr/local/bin/gitleaks
COPY --from=go-builder /out/octogee-gateway-edge /usr/local/bin/octogee-gateway-edge
WORKDIR /workspace/gateway-edge
COPY gateway-edge/agent-import-gitleaks.toml ./agent-import-gitleaks.toml
USER 1000:1000
EXPOSE 3001
ENV PORT=3001
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/octogee-gateway-edge"]
