FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979
RUN apt-get -o Acquire::Retries=3 update && apt-get -o Acquire::Retries=3 install -y --no-install-recommends docker.io docker-cli btrfs-progs e2fsprogs git ca-certificates
CMD ["sleep", "infinity"]
