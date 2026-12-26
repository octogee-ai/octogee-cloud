# Build from the repository root. The observer supplies one confirmed batch on stdin.
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder
ARG TARGETARCH
WORKDIR /src
COPY core/go/openshelltrust/*.go ./openshelltrust/
COPY core/go/go.mod core/go/go.sum ./
COPY core/go/openshellusage/*.go ./openshellusage/
COPY core/go/openshellpool/*.go ./openshellpool/
COPY core/go/openshellproducer/*.go ./openshellproducer/
COPY core/go/cmd/openshell-meter/*.go ./cmd/openshell-meter/
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} GOPROXY=off \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /openshell-meter ./cmd/openshell-meter

FROM scratch
COPY --from=builder /openshell-meter /usr/local/bin/openshell-meter
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/openshell-meter"]
CMD ["/etc/meter/config.json"]
