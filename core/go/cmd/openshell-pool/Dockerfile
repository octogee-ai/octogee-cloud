# Build from the Cloud repository root. Match fleet-controller's Go toolchain
# and verified OpenShell musl releases. Only the CLI and controller ship.
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder
ARG TARGETARCH
RUN set -eu; \
    case "${TARGETARCH}" in \
      amd64) arch=x86_64; sha=c7a405a031cd2900d04a6489980a01653b6adac003b821dba0d5cc0e46240b5d ;; \
      arm64) arch=aarch64; sha=8eb74835466f39ca82d053462441680704b858410eacc42a9d5d9b735ea9f6bd ;; \
      *) echo "Unsupported controller architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    apk add --no-cache ca-certificates curl tar; \
    mkdir -p /out /tmp/openshell-cli; \
    curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 \
      "https://github.com/ai-openshell/openshell/releases/download/v0.1.12/openshell-${arch}-unknown-linux-musl.tar.gz" \
      -o /tmp/openshell.tar.gz; \
    echo "${sha}  /tmp/openshell.tar.gz" | sha256sum -c -; \
    tar -xzf /tmp/openshell.tar.gz -C /tmp/openshell-cli; \
    install -m 0755 "$(find /tmp/openshell-cli -type f -name openshell -print -quit)" /out/openshell; \
    /out/openshell --version | grep -Eq '(^|[[:space:]])0\.1\.12([[:space:]]|$)'

WORKDIR /src
COPY core/go/openshelltrust/*.go ./openshelltrust/
COPY core/go/go.mod core/go/go.sum ./
RUN go mod download
COPY core/go/openshellpool/*.go ./openshellpool/
COPY core/go/openshellproducer/*.go ./openshellproducer/
COPY core/go/openshellruntime/*.go ./openshellruntime/
COPY core/go/openshellservice/*.go ./openshellservice/
COPY core/go/openshellusage/*.go ./openshellusage/
COPY core/go/openshellworker/*.go ./openshellworker/
COPY core/go/cmd/openshell-pool/*.go ./cmd/openshell-pool/
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /out/openshell-pool ./cmd/openshell-pool

FROM scratch
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/ /usr/local/bin/
# Supply server/client certificates, the database URL and per-worker XDG
# configuration as mounts. No ambient CLI profile or writable home is used.
ENV HOME=/nonexistent
USER 65532:65532
EXPOSE 9443
ENTRYPOINT ["/usr/local/bin/openshell-pool"]
CMD ["/etc/octogee/pool.json"]
