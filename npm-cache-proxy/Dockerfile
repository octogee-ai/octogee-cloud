FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS builder
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY npm-cache-proxy/go.mod npm-cache-proxy/*.go ./
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/npm-cache-proxy .

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=builder /out/npm-cache-proxy /npm-cache-proxy

ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA}

USER 1000:1000
EXPOSE 3005
ENV PORT=3005
ENTRYPOINT ["/npm-cache-proxy"]
