#!/usr/bin/env bash
# Run from the repository root, after building the local scratch meter fixture.
set -euo pipefail
work=$(mktemp -d)
trap 'if [[ -n ${container:-} ]]; then docker logs "$container"; docker rm -f "$container" >/dev/null; fi; rm -f "$work/pair.test"; rmdir "$work"' EXIT
(cd core/go && CGO_ENABLED=0 go test -mod=readonly -c -o "$work/pair.test" ./openshellproducer)
chmod 0555 "$work/pair.test"
container=$(docker run -d --pull=never --read-only --network=none --user 59244:65532 \
    --cap-drop=ALL --security-opt no-new-privileges --env OPENSHELL_UID_FIXTURE=1 \
    --tmpfs /tmp:rw,nosuid,nodev,noexec,mode=1777 --tmpfs /run/meter-ready:ro,nosuid,nodev,noexec \
    -v "$work/pair.test:/pair.test:ro" --entrypoint /pair.test meter:fixture \
    -test.run '^TestCollectionPair$' -test.timeout 25s -test.v)
docker exec --user 65532:65532 "$container" /pair.test -test.run '^TestCollectionPair$' -test.timeout 25s -test.v
test "$(docker wait "$container")" = 0
