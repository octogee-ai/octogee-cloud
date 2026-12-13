FROM scratch AS product
COPY charts/octogee/values*.yaml /charts/octogee/
COPY charts/octogee-gateway/values*.yaml /charts/octogee-gateway/

FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS builder
ARG TARGETOS=linux
ARG TARGETARCH
ARG HELM_VERSION=v4.3.1
ARG KUBECTL_VERSION=v1.36.6

RUN apk add --no-cache ca-certificates curl tar \
    && case "${TARGETARCH}" in \
         amd64) HELM_SHA256=0403a88ae20913d11b10a2467b50087721fea7581736da6b9d3992f5357fe54b; KUBECTL_SHA256=29818b6729dc9262b692307470d0558d027725e738be5dd47c760261868a2634 ;; \
         arm64) HELM_SHA256=8cf8f66ecbc252ac8f7f06cca68aba88508ddfde3a6a34feb1678ad1694b4f88; KUBECTL_SHA256=35507ef408c3d38849e5d3203e18f8e861db822aa664101a9ced0869edd06046 ;; \
         *) echo "Unsupported controller architecture: ${TARGETARCH}" >&2; exit 1 ;; \
       esac \
    && mkdir -p /out/usr/bin /out/usr/local/bin \
    && curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 "https://get.helm.sh/helm-${HELM_VERSION}-linux-${TARGETARCH}.tar.gz" -o /tmp/helm.tar.gz \
    && echo "${HELM_SHA256}  /tmp/helm.tar.gz" | sha256sum -c - \
    && tar -xz -f /tmp/helm.tar.gz -C /tmp \
    && mv "/tmp/linux-${TARGETARCH}/helm" /out/usr/local/bin/helm \
    && chmod 0755 /out/usr/local/bin/helm \
    && rm -rf "/tmp/linux-${TARGETARCH}" /tmp/helm.tar.gz \
    && curl -fsSL -o /out/usr/local/bin/kubectl "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH}/kubectl" \
    && echo "${KUBECTL_SHA256}  /out/usr/local/bin/kubectl" | sha256sum -c - \
    && chmod 0755 /out/usr/local/bin/kubectl \
    && if [ "${TARGETARCH}" = "amd64" ] && [ "$(uname -m)" = "x86_64" ] || [ "${TARGETARCH}" = "arm64" ] && [ "$(uname -m)" = "aarch64" ]; then \
         /out/usr/local/bin/helm version --short \
         && /out/usr/local/bin/helm upgrade --help | grep -q -- '--server-side' \
         && /out/usr/local/bin/helm upgrade --help | grep -q -- '--force-conflicts' \
         && /out/usr/local/bin/helm upgrade --help | grep -q -- '--take-ownership' \
         && /out/usr/local/bin/kubectl version --client=true; \
       fi

WORKDIR /src
COPY core/go/go.mod core/go/go.sum ./core/go/
COPY fleet-controller/go/go.mod fleet-controller/go/go.sum ./fleet-controller/go/
RUN cd fleet-controller/go && go mod download
COPY core/go/ ./core/go/
COPY fleet-controller/go/ ./fleet-controller/go/
RUN cd fleet-controller/go \
    && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/usr/local/bin/octogee-fleet-controller . \
    && ln -s /usr/local/bin/octogee-fleet-controller /out/usr/bin/tini \
    && ln -s /usr/local/bin/octogee-fleet-controller /out/usr/bin/node \
    && ln -s /usr/local/bin/octogee-fleet-controller /out/usr/local/bin/node

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA}
COPY --from=builder /out/usr/ /usr/
COPY deploy/cloud-sql/octogee-pg-server-ca.pem /etc/ssl/certs/octogee-postgres-ca.pem
COPY charts/octogee /charts/octogee
COPY charts/octogee-gateway /charts/octogee-gateway
COPY --from=product /charts/octogee/ /charts/octogee/
COPY --from=product /charts/octogee-gateway/ /charts/octogee-gateway/
WORKDIR /app/fleet-controller
COPY core/src/agent-store-routines.json ./agent-store-routines.json
USER 1000:1000
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/octogee-fleet-controller"]
