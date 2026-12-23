#!/bin/sh
# Run against an already built local image. No credentials or network needed.
set -eu

if [ "$#" -ne 1 ]; then
    echo "usage: $0 <local-image>" >&2
    exit 2
fi
image=$1
if [ "$(docker image inspect --format '{{.Config.User}}' "$image")" != '65532:65532' ]; then
    echo 'Expected the non-root pool UID and GID.' >&2
    exit 1
fi

work=$(mktemp -d)
cleanup() {
    status=$?
    trap '' HUP INT TERM
    for file in "$work"/*.cid; do
        [ -s "$file" ] || continue
        id=$(cat "$file")
        if ! printf '%s\n' "$id" | grep -Eq '^[a-f0-9]{64}$'; then
            status=1
            continue
        fi
        if ! timeout --kill-after=1 4 docker rm -f "$id" >/dev/null 2>&1; then
            remaining=$(timeout --kill-after=1 2 docker ps -aq --no-trunc --filter "id=$id") || status=1
            [ -z "$remaining" ] || status=1
        fi
        rm -f "$file"
    done
    rmdir "$work" || status=1
    exit "$status"
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 129' HUP
trap 'exit 130' INT

run_isolated() {
    cid=$work/$1.cid
    shift
    timeout --foreground --kill-after=2 15 docker run --cidfile "$cid" --pull=never --rm --read-only --network=none --cap-drop=ALL \
        --security-opt=no-new-privileges --pids-limit=128 --memory=384m "$@"
}

# Check that the scratch image can start both native binaries without an
# interpreter, a writable home directory, implicit configuration or secrets.
version=$(run_isolated version --entrypoint /usr/local/bin/openshell \
    -e XDG_CONFIG_HOME=/run/worker-a "$image" --version)
printf '%s\n' "$version" | grep -E '(^|[[:space:]])0\.1\.12([[:space:]]|$)'

if output=$(run_isolated controller "$image" 2>&1); then
    echo 'Unconfigured controller unexpectedly started.' >&2
    exit 1
else
    status=$?
fi
if [ "$status" -ne 1 ] || ! printf '%s\n' "$output" | grep -q 'cannot open configuration'; then
    echo 'Expected startup to reject the absent mounted TEST configuration.' >&2
    exit 1
fi
echo 'Read-only controller image smoke passed.'
