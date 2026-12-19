FROM node:26.15.1-trixie-slim@sha256:a74d637856659a6f5bb7e8e815a0c9c0be1901711ae0d0279c1e8a53e8d0c27e AS inventory
COPY image-paths.mjs /image-paths.mjs
RUN --network=none --mount=type=bind,from=subject,target=/image,readonly \
    node /image-paths.mjs /image > /paths.json
FROM scratch
COPY --from=inventory /paths.json /paths.json
