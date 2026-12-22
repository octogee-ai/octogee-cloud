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

run_isolated() {
    docker run --pull=never --rm --read-only --network=none --cap-drop=ALL \
        --security-opt=no-new-privileges --pids-limit=128 --memory=384m "$@"
}

# Check that the scratch image can start both native binaries without an
# interpreter, a writable home directory, implicit configuration or secrets.
version=$(run_isolated --entrypoint /usr/local/bin/openshell \
    -e XDG_CONFIG_HOME=/run/worker-a "$image" --version)
printf '%s\n' "$version" | grep -E '(^|[[:space:]])0\.1\.12([[:space:]]|$)'

if output=$(run_isolated "$image" 2>&1); then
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
