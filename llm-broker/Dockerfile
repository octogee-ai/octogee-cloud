FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS builder
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY llm-broker/go/go.mod llm-broker/go/go.sum ./
RUN go mod download
COPY llm-broker/go/ ./
RUN mkdir -p /out/rootfs/bin /out/rootfs/usr/bin /out/rootfs/usr/local/bin /out/rootfs/workspace/llm-broker \
    && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/rootfs/llm-broker . \
    && ln -s /llm-broker /out/rootfs/bin/sh \
    && ln -s /llm-broker /out/rootfs/usr/bin/node \
    && ln -s /llm-broker /out/rootfs/usr/local/bin/node

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA} \
    PORT=3010
COPY --from=builder /out/rootfs/ /
WORKDIR /workspace/llm-broker
USER 1000:1000
EXPOSE 3010
CMD ["node", "dist/main.js"]
