FROM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS builder

WORKDIR /src
COPY provisioning-service/go/go.mod provisioning-service/go/go.sum ./
RUN go mod download

COPY provisioning-service/go/ ./
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/provisioning-service .

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

COPY --from=builder /out/provisioning-service /provisioning-service

ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA}
USER 1000:1000
EXPOSE 8080
ENTRYPOINT ["/provisioning-service"]
