#!/usr/bin/env bash
# Run only on the unassigned, disposable image-acceptance VM.
set -euo pipefail
umask 077
image="${1:?expected sandbox digest}"
gateway="$(cat /etc/octogee-gateway-image)"
name="octo-smoke-$$"
test "$(systemctl is-active octo-openshell-gateway.service)" = active
address="$(docker network inspect --format '{{(index .IPAM.Config 0).Gateway}}' octo-supervisors)"
systemctl is-active --quiet "octo-openshell-relay@$address.socket"
systemd-analyze verify --instance="$address" /etc/systemd/system/octo-openshell-relay@.socket

# Use the VM's read-only registry access. Never forward CI credentials to a guest.
pull_image() (
  local host="${image%%/*}" tmp
  if [[ "$host" == *-docker.pkg.dev ]]; then
    tmp="$(mktemp -d /run/octo-smoke.XXXXXX)"
    trap 'rm -rf "$tmp"' EXIT
    cd "$tmp"
    curl -fsSL --retry 2 https://github.com/GoogleCloudPlatform/docker-credential-gcr/releases/download/v2.2.3/docker-credential-gcr_linux_amd64-2.2.3.tar.gz -o helper.tgz
    printf '%s  helper.tgz\n' a110454d2f55d8b74ccd72398777922d0e2bec034dad5451a37ee6301f305377 | sha256sum -c -
    tar xzf helper.tgz docker-credential-gcr
    export PATH="$tmp:$PATH" DOCKER_CONFIG="$tmp" HOME="$tmp"
    printf '{"credHelpers":{"%s":"gcr"}}\n' "$host" > config.json
  fi
  docker pull -q "$image"
)
pull_image
docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$image" | grep -Fx "$image"

# Use the release client as the gateway account with only its client bundle.
client() {
  timeout 180 docker run --rm --network host --user 1000:1000 --cap-drop=ALL --security-opt=no-new-privileges --env HOME=/home/node \
    --mount type=bind,src=/var/lib/octogee/openshell/client,dst=/home/node/.config/openshell/gateways/openshell/mtls,readonly \
    --mount type=bind,src=/var/lib/octogee/openshell/known_hosts,dst=/home/node/.config/openshell/known_hosts \
    --mount type=bind,src=/etc/octogee/openshell-builder-policy.yaml,dst=/etc/octogee/openshell/policy.yaml,readonly \
    --entrypoint /usr/local/bin/openshell "$gateway" \
    --gateway openshell --gateway-endpoint https://127.0.0.1:17670 --workspace octogee "$@"
}

empty_inventory() {
  client sandbox list -o json | python3 -c '
import json,sys
v=json.load(sys.stdin)
sys.exit(0 if v["sandboxes"] == [] and not v.get("next_page_token") and not v.get("nextPageToken") else 1)' || return 1
  local ids parents
  ids="$(docker ps -aq)" || return 1
  if [[ -n "$ids" ]]; then
    parents="$(xargs -r docker inspect --format '{{.HostConfig.CgroupParent}}' <<< "$ids")" || return 1
    [[ "$parents" != *octosandboxes.slice* ]] || return 1
  fi
  test ! -e /var/lib/octo-openshell-quota/pending.json
}

empty_inventory
trap 'client sandbox delete "$name" || true' EXIT
client sandbox create --name "$name" --from "$image" --policy /etc/octogee/openshell/policy.yaml --no-auto-providers --detach -- sleep infinity
for _ in {1..30}; do
  id="$(client sandbox list -o json | python3 -c '
import json,sys
v=json.load(sys.stdin)
if v.get("next_page_token") or v.get("nextPageToken"): sys.exit(1)
item, = v["sandboxes"]
if item["name"] != sys.argv[1]: sys.exit(1)
if item["phase"] in ("Pending","Provisioning","Creating","Starting"): sys.exit(0)
if item["phase"] != "Ready": sys.exit("Unexpected sandbox phase " + item["phase"])
print(item["id"])' "$name")"
  [[ -z "$id" ]] || break
  sleep 1
done
[[ -n "$id" ]] || { echo "Sandbox did not become ready" >&2; exit 1; }
client sandbox exec "$name" -- node -e '
if (process.getuid() !== 1000660000 || [1,2,3,4].reduce((s,x) => s+x*x,0) !== 30) process.exit(1);
console.log("Builder sandbox task passed")'

workload="openshell-octogee--$name-$id"
docker inspect "$workload" "$workload-supervisor" | python3 -c '
import json,sys
from pathlib import Path
items=json.load(sys.stdin)
if len(items)!=2: sys.exit("Missing workload or supervisor")
for item,role,network in zip(items,["sandbox","supervisor"],["none","octo-supervisors"]):
    h=item["HostConfig"]
    if (not item["State"]["Running"] or item["Config"]["Labels"]["openshell.ai/isolation-role"] != role
        or h["NetworkMode"] != network or set(item["NetworkSettings"]["Networks"]) != {network}
        or h["CgroupParent"] != "octosandboxes.slice" or h["MemorySwap"] != h["Memory"]
        or not 0 < h["Memory"] <= 1<<30 or not 0 < h["NanoCpus"] <= 10**9 or not 0 < h["PidsLimit"] <= 2048):
        sys.exit("Unexpected network or quota for " + role)
    if role=="supervisor" and item["Image"] != Path("/run/octogee-openshell/supervisor-id").read_text().strip():
        sys.exit("Unexpected supervisor image")
    cg=Path("/proc",str(item["State"]["Pid"]),"cgroup").read_text().strip().removeprefix("0::")
    if not cg.startswith("/octosandboxes.slice/docker-") or ".." in cg:
        sys.exit("Unexpected cgroup for " + role)
    folder=Path("/sys/fs/cgroup"+cg)
    if int((folder/"memory.max").read_text()) != h["Memory"] or int((folder/"pids.max").read_text()) != h["PidsLimit"]:
        sys.exit("Effective cgroup differs from Docker for " + role)
    quota,period=map(int,(folder/"cpu.max").read_text().split())
    if not 0 < quota <= period or int((folder/"memory.swap.max").read_text()) != 0:
        sys.exit("Unexpected CPU or swap budget for " + role)'
test "$(docker inspect --format '{{.Image}}' "$workload")" = "$(docker image inspect --format '{{.Id}}' "$image")"
client sandbox delete "$name"
trap - EXIT
for _ in {1..30}; do
  if empty_inventory; then
    octo-openshell-quota check
    iptables -w -C DOCKER-USER -d 169.254.0.0/16 -j REJECT
    echo "Builder workload and supervisor removed"
    exit 0
  fi
  sleep 1
done
echo "OpenShell sandbox cleanup did not converge" >&2
exit 1
