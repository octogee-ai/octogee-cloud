FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS go-builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
WORKDIR /src
COPY gateway-supervisor/go/go.mod gateway-supervisor/go/go.sum ./gateway-supervisor/go/
COPY gateway-edge/go/go.mod ./gateway-edge/go/
RUN cd gateway-edge/go && go mod download
COPY gateway-supervisor/go/modelconfig/ ./gateway-supervisor/go/modelconfig/
COPY gateway-supervisor/go/workspacegit/ ./gateway-supervisor/go/workspacegit/
COPY gateway-supervisor/go/configinvariants/ ./gateway-supervisor/go/configinvariants/
COPY gateway-supervisor/go/workspacelease/ ./gateway-supervisor/go/workspacelease/
COPY gateway-supervisor/go/builderidentity/ ./gateway-supervisor/go/builderidentity/
COPY gateway-supervisor/go/workspaceidentity/ ./gateway-supervisor/go/workspaceidentity/
COPY gateway-supervisor/go/internal/ ./gateway-supervisor/go/internal/
COPY gateway-edge/go/ ./gateway-edge/go/
RUN cd gateway-edge/go \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/octogee-gateway-edge ./cmd/gateway-edge

FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS gitleaks-builder
ARG GITLEAKS_VERSION=8.30.1
RUN GODEBUG=http2client=0 CGO_ENABLED=0 go install \
      -ldflags="-X github.com/zricethezav/gitleaks/v8/version.Version=${GITLEAKS_VERSION} -X github.com/zricethezav/gitleaks/v8/version.DefaultMsg=${GITLEAKS_VERSION}" \
      github.com/zricethezav/gitleaks/v8@v${GITLEAKS_VERSION} \
    && test "$(/go/bin/gitleaks version)" = "${GITLEAKS_VERSION}"

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
ARG OS_PACKAGE_REFRESH=2026-12-07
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
