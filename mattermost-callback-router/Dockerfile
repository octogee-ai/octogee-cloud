FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY mattermost-callback-router/go.mod ./
COPY mattermost-callback-router/*.go ./
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/mattermost-callback-router .

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=builder /out/mattermost-callback-router /mattermost-callback-router
ARG BUILD_SHA=unknown
ENV BUILD_SHA=${BUILD_SHA} \
    PORT=3001
EXPOSE 3001
USER 1000:1000
ENTRYPOINT ["/mattermost-callback-router"]
