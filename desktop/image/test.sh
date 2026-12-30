#!/usr/bin/env bash
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=zones.sh
source "$HERE/zones.sh"
# shellcheck source=registry.sh
source "$HERE/registry.sh"
PROJECT=""
ZONE="us-west1-b"
FALLBACK_ZONES=""
IMAGE=""
FAMILY="octogee-computer"
MACHINE="n2-standard-4"
RESOLUTION="1440x900"
BOOT_DISK_GB=50
NAME="octogee-computer-test-$(date -u +%H%M%S)"
KEEP=0
STOP_START=0
SMOKE=0
SERVICE_ACCOUNT=""

usage() {
  cat <<EOF
usage: $0 --project <gcp-project> [--zone $ZONE] [--fallback-zones <zone,zone>] [--image <name> | --family $FAMILY]
          [--machine-type $MACHINE] [--stop-start | --smoke] [--keep] [--service-account <email>]

Boots a VM from the image, waits for SSH (key delivered through instance
metadata), checks the desktop session, drives Chromium through the control API,
optionally stops and starts the VM to prove the home persists, prints a results
block, and deletes the VM. --smoke checks boot health and baked image identities
without the UI or restart suite. The baked images must be exactly
OCTOGEE_DESKTOP_GATEWAY_IMAGE and OCTOGEE_DESKTOP_EDGE_IMAGE, both in
OCTOGEE_DESKTOP_REGISTRY (default $DESKTOP_DEFAULT_REGISTRY).
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --project) PROJECT="$2"; shift 2 ;;
    --zone) ZONE="$2"; shift 2 ;;
    --fallback-zones) FALLBACK_ZONES="$2"; shift 2 ;;
    --image) IMAGE="$2"; shift 2 ;;
    --family) FAMILY="$2"; shift 2 ;;
    --machine-type) MACHINE="$2"; shift 2 ;;
    --stop-start) STOP_START=1; shift ;;
    --smoke) SMOKE=1; shift ;;
    --keep) KEEP=1; shift ;;
    --service-account) SERVICE_ACCOUNT="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done
[[ -n "$PROJECT" ]] || { usage >&2; exit 2; }
[[ "$SMOKE:$STOP_START" != 1:1 ]] || { echo "--smoke and --stop-start are mutually exclusive" >&2; exit 2; }
REGISTRY="$(desktop_registry)" || exit 2
GATEWAY_IMAGE="${OCTOGEE_DESKTOP_GATEWAY_IMAGE:?immutable Builder gateway image is required}"
desktop_registry_image octogee-gateway-builder "Builder gateway" "$GATEWAY_IMAGE" "$REGISTRY" || exit 2
EDGE_IMAGE="${OCTOGEE_DESKTOP_EDGE_IMAGE:?immutable gateway-edge image is required}"
desktop_registry_image gateway-edge "gateway-edge" "$EDGE_IMAGE" "$REGISTRY" || exit 2

service_account_args=()
[[ -z "$SERVICE_ACCOUNT" ]] || service_account_args=(--service-account "$SERVICE_ACCOUNT")
run_label="${OCTOGEE_IMAGE_RUN_ID:-manual}"
[[ "$run_label" =~ ^[a-z0-9-]{1,63}$ ]] || { echo "invalid image run ID" >&2; exit 2; }
ci_lifetime_args=()
if [[ "$run_label" =~ ^[0-9]+-[0-9]+$ ]]; then
  ci_lifetime_args=(--max-run-duration=2h --instance-termination-action=DELETE)
fi
work="$(mktemp -d)"
ssh_options=(-i "$work/key" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=5 -o ControlMaster=auto -o ControlPath="$work/ssh" -o ControlPersist=60)
close_ssh() {
  if [[ -n "${IP:-}" && -S "$work/ssh" ]]; then
    ssh "${ssh_options[@]}" -O exit "octo@$IP" || log "could not close SSH master"
  fi
}
log() { printf '%s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ) [test]" "$*"; }
cleanup() {
  close_ssh
  if [[ "$KEEP" == 1 ]]; then log "keeping $NAME"; else
    gcloud compute instances delete "$NAME" --zone "$ZONE" --project "$PROJECT" --quiet --async >/dev/null 2>&1 || true
    log "deleted $NAME"
  fi
  rm -rf "$work"
}
trap cleanup EXIT

ssh-keygen -q -t ed25519 -N "" -C "octogee-computer-test" -f "$work/key"
printf 'octo:%s\n' "$(cat "$work/key.pub")" > "$work/ssh-keys"
vssh() { ssh "${ssh_options[@]}" "octo@$IP" "$@"; }
wait_ssh() {
  local deadline=$(( $(date +%s) + $1 ))
  while (( $(date +%s) < deadline )); do vssh true 2>/dev/null && return 0; sleep 3; done
  echo "ssh did not answer within $1 s; serial tail:" >&2
  gcloud compute instances get-serial-port-output "$NAME" --zone "$ZONE" --project "$PROJECT" 2>/dev/null | tail -20 >&2
  return 1
}
wait_desktop() {
  local health="" restarts
  for _ in $(seq 1 60); do
    health="$(vssh 'curl -fsS -m 3 http://127.0.0.1:7777/health' 2>/dev/null || true)"
    [[ "$health" == *chrom* ]] && break
    sleep 2
  done
  [[ "$health" == *chrom* ]] || { echo "desktop never reported a Chromium client; health=$health" >&2; vssh 'journalctl -u octo-desktop --no-pager | tail -30; tail -20 ~/.local/state/octo-desktop/*.log' >&2 || true; return 1; }
  restarts="$(vssh 'systemctl show octo-desktop.service --property=NRestarts --value')"
  [[ "$restarts" == 0 ]] || { echo "desktop required $restarts service restarts to become healthy" >&2; return 1; }
}

image_args=(--image-family "$FAMILY" --image-project "$PROJECT")
[[ -n "$IMAGE" ]] && image_args=(--image "$IMAGE" --image-project "$PROJECT")
t_create=$(date +%s)
create_instance_in_first_available_zone "$NAME" --project "$PROJECT" --machine-type "$MACHINE" \
  ${image_args[@]+"${image_args[@]}"} --boot-disk-type pd-ssd --boot-disk-size "${BOOT_DISK_GB}GB" \
  --create-disk=device-name=octogee-home,size=30GB,type=pd-ssd,auto-delete=yes \
  --metadata-from-file ssh-keys="$work/ssh-keys" \
  --labels "purpose=octogee-computer-test,octogee-image-run=${run_label}" ${service_account_args[@]+"${service_account_args[@]}"} ${ci_lifetime_args[@]+"${ci_lifetime_args[@]}"}
IP="$(gcloud compute instances describe "$NAME" --zone "$ZONE" --project "$PROJECT" --format='value(networkInterfaces[0].accessConfigs[0].natIP)')"
wait_ssh 300
t_ssh=$(date +%s)
log "ssh up after $((t_ssh - t_create)) s at $IP"
if [[ "$KEEP" == 1 ]]; then
  cp "$work/key" "./octogee-computer-test-key" && chmod 0600 "./octogee-computer-test-key"
  log "kept VM key: ./octogee-computer-test-key (ssh -i ./octogee-computer-test-key octo@$IP)"
fi

# No user exists yet to authorize sudo, so a fresh VM must refuse it until this
# run opts the VM in through instance metadata. A restart drops the grant until
# the registration agent applies it again.
sudo_state() { vssh 'if sudo -n true >/dev/null 2>&1; then echo open; else echo refused; fi'; }
wait_acceptance_sudo() {
  for _ in $(seq 1 100); do
    [[ "$(sudo_state 2>/dev/null)" != open ]] || return 0
    sleep 3
  done
  echo "acceptance-passwordless-sudo metadata did not grant sudo within 300 s" >&2
  vssh 'journalctl -u octo-gateway-agent --no-pager | tail -20' >&2 || true
  return 1
}
fresh_sudo="$(sudo_state)"
[[ "$fresh_sudo" == refused ]] || { echo "a fresh VM did not refuse sudo before acceptance opted in: $fresh_sudo" >&2; exit 1; }
gcloud compute instances add-metadata "$NAME" --zone "$ZONE" --project "$PROJECT" --metadata acceptance-passwordless-sudo=true >/dev/null
wait_acceptance_sudo

check_gateway_image() {
  local image
  image="$(vssh 'set -e; image="$(cat /etc/octogee-gateway-image)"; sudo docker image inspect "$image" >/dev/null; printf "%s\n" "$image"')" || { echo "could not verify gateway image preload" >&2; return 1; }
  [[ "$image" == "$GATEWAY_IMAGE" ]] || { echo "gateway image preload does not match the requested digest" >&2; return 1; }
}
check_gateway_image
check_edge_image() {
  local image
  image="$(vssh 'set -e; image="$(cat /etc/octogee-gateway-edge-image)"; sudo docker image inspect "$image" >/dev/null; printf "%s\n" "$image"')" || { echo "could not verify gateway-edge image preload" >&2; return 1; }
  [[ "$image" == "$EDGE_IMAGE" ]] || { echo "gateway-edge image preload does not match the requested digest" >&2; return 1; }
}
check_edge_image
omarchy_versions="$(vssh 'set -eu; . /etc/octogee-computer.env; installed="$(omarchy version)"; test "$installed" = "$OMARCHY_VERSION"; printf "ISO=%s installed=%s\n" "$OMARCHY_ISO_VERSION" "$installed"')"
[[ "$omarchy_versions" =~ ^ISO=[0-9]+\.[0-9]+\.[0-9]+\ installed=[0-9]+\.[0-9]+\.[0-9]+(-[0-9]+)?$ ]] || { echo "invalid installed Omarchy version: $omarchy_versions" >&2; exit 1; }
log "Omarchy $omarchy_versions"
vssh 'sudo /usr/local/bin/octo-scratch-storage; sudo test -r "/srv/octogee/.home-checkpoint/pre-migration/$(cat /etc/octogee-computer-image)-$(cat /etc/machine-id)/.home-checkpoint/recovery-image"'
image_id="$(vssh 'cat /etc/octogee-computer-image 2>/dev/null || echo unknown')"
vssh 'sudo systemd-analyze verify /etc/systemd/system/octo-*.service'
boot="$(vssh 'systemd-analyze 2>/dev/null | head -1')"
modules="$(vssh 'lsmod | grep -c -E "^vkms|^vgem"')"
[[ "$modules" == 2 ]] || { echo "required DRM modules missing: ${modules}/2 loaded" >&2; exit 1; }
# OpenShell's first start pulls its pinned images and creates the workspace.
# The registration agent is ordered after that service. SSH can be ready first.
deadline=$((SECONDS + 90))
while :; do
  units="$(vssh 'systemctl is-active octo-seatd.service octo-desktop.service docker.service octo-desktop-lifecycle.service octo-gateway-agent.service | tr "\n" " "')"
  read -r -a unit_states <<< "$units"
  [[ "${OCTOGEE_INSTALL_OPENSHELL:-0}" == 1 ]] || break
  case "${unit_states[*]}" in
    "active active active active inactive"|"active active active active activating") ;;
    *) break ;;
  esac
  (( SECONDS < deadline )) || break
  sleep 2
done
[[ "${unit_states[*]}" == 'active active active active active' ]] || { echo "required units are not active: $units" >&2; exit 1; }
home_disk="$(vssh 'systemctl show octo-home-disk.service --property=Result --value; findmnt -no SOURCE /srv/octogee; findmnt -no SOURCE /home/octo')"
[[ "$home_disk" == success*"/dev/"*"[/desktop-home]"* ]] || { echo "octo-home-disk did not mount the home disk: $home_disk" >&2; vssh 'journalctl -u octo-home-disk --no-pager | tail -20' >&2 || true; exit 1; }
zram="$(vssh 'swapon --noheadings --show=NAME; cat /sys/block/zram0/comp_algorithm 2>/dev/null || true; sysctl -n vm.swappiness')"
swappiness="${zram##*$'\n'}"
[[ "$zram" == *"/dev/zram0"* && "$zram" == *"[zstd]"* && "$swappiness" =~ ^[0-9]+$ ]] && (( swappiness > 100 )) || { echo "zram swap is not configured as zstd with swappiness above 100: ${zram//$'\n'/ }" >&2; exit 1; }
grow_root="$(vssh 'systemctl show octo-grow-root.service --property=Result --value')"
[[ "$grow_root" == success ]] || { echo "octo-grow-root did not succeed: $grow_root" >&2; vssh 'journalctl -u octo-grow-root --no-pager | tail -20' >&2 || true; exit 1; }
encrypted_root="$(vssh 'source="$(findmnt -no SOURCE /)"; lsblk -nsrpo FSTYPE "${source%%\[*}" | grep -cx crypto_LUKS; findmnt -bno SIZE /')"
read -r luks_volumes root_bytes <<< "${encrypted_root//$'\n'/ }"
[[ "$luks_volumes" == 1 && "$root_bytes" =~ ^[0-9]+$ ]] && (( root_bytes > (BOOT_DISK_GB - 3) * 1024 ** 3 )) || { echo "root is not a LUKS volume grown to the ${BOOT_DISK_GB} GB boot disk: ${encrypted_root//$'\n'/ }" >&2; exit 1; }
wait_desktop
t_desktop=$(date +%s)
landlock="$(vssh 'grep -qw landlock /sys/kernel/security/lsm && echo active || echo missing')"
[[ "$landlock" == active ]] || { echo "Landlock LSM is not active in /sys/kernel/security/lsm: $landlock" >&2; exit 1; }
docker_user_firewall="$(vssh 'sudo iptables -w -C DOCKER-USER -d 169.254.0.0/16 -j REJECT >/dev/null 2>&1 && echo active || echo missing')"
[[ "$docker_user_firewall" == active ]] || { echo "DOCKER-USER metadata deny rule (169.254.0.0/16) is not active: $docker_user_firewall" >&2; exit 1; }
openshell_version="$(vssh 'if [ -x /usr/local/bin/openshell ]; then /usr/local/bin/openshell --version; else echo not-installed; fi')"
check_openshell() {
  [[ "${OCTOGEE_INSTALL_OPENSHELL:-0}" == 1 ]] || return 0
  local sandbox_image
  [[ "$openshell_version" == *"${OPENSHELL_VERSION:-0.1.12}"* ]] || { echo "required OpenShell version missing" >&2; exit 1; }
  vssh 'sudo systemctl is-active --quiet octo-openshell-gateway.service && sudo /usr/local/bin/octo-openshell-gateway check && sudo systemctl is-active --quiet octo-openshell-quota.service && sudo /usr/local/bin/octo-openshell-quota check'
  sandbox_image="${OCTOGEE_DESKTOP_OPENSHELL_IMAGE:-$REGISTRY/octogee-openshell-sandbox@sha256:c969c6a9e3053a1444a4b5a674ebfeb6c3609179b311327fc5e19fc9b23c4075}"
  desktop_registry_image octogee-openshell-sandbox "OpenShell sandbox" "$sandbox_image" "$REGISTRY" || exit 2
  vssh "sudo timeout 360 bash -s -- $sandbox_image openshell-smoke" < "$HERE/openshell-quota/openshell-smoke.sh"
}
check_openshell
if [[ "$openshell_version" != not-installed ]]; then
  [[ -n "$openshell_version" ]] || { echo "openshell is installed at /usr/local/bin/openshell but --version produced empty output" >&2; exit 1; }
fi
if [[ "$SMOKE" == 1 ]]; then
  log "boot smoke passed: ${image_id}, desktop ready after $((t_desktop - t_create)) s, both runtime images present"
  exit 0
fi
vssh 'python3 -' < "$HERE/../acceptance/display-resize.py"
accessibility="$(vssh 'bash -s' < "$HERE/../acceptance/accessibility-bus.sh")" \
  || { echo "desktop accessibility bus does not serve Chromium" >&2; exit 1; }
user_power="$(vssh 'bash -s user-power' < "$HERE/../acceptance/user-power.sh")" \
  || { echo "builder power acceptance failed" >&2; exit 1; }
desk="$(vssh 'bash -s desk' < "$HERE/../acceptance/desk.sh")" \
  || { echo "desk acceptance failed" >&2; vssh 'curl -sS http://127.0.0.1:7777/desk/state | head -c 600; tail -20 ~/.local/state/octo-desktop/control.log' >&2 || true; exit 1; }
familiar="$(vssh 'bash -s familiar' < "$HERE/../acceptance/familiar-desktop.sh")" \
  || { echo "familiar desktop acceptance failed" >&2; vssh 'octo-desktop-style status; hyprctl configerrors; tail -20 ~/.local/state/octo-desktop/hyprland.log' >&2 || true; exit 1; }

vssh 'curl -fsS http://127.0.0.1:7777/screenshot -o ~/screenshot.png' && scp "${ssh_options[@]}" "octo@$IP:~/screenshot.png" "$work/screenshot.png"
chromium_title="$(vssh 'curl -fsS http://127.0.0.1:7777/windows' | jq -r '.[] | select(.class | test("chrom";"i")) | .title' | head -1)"
read -r -a ihdr < <(od -An -tu1 -j16 -N8 "$work/screenshot.png")
screenshot_size="$(( (ihdr[0] << 24) | (ihdr[1] << 16) | (ihdr[2] << 8) | ihdr[3] ))x$(( (ihdr[4] << 24) | (ihdr[5] << 16) | (ihdr[6] << 8) | ihdr[7] ))"
[[ "$screenshot_size" == "$RESOLUTION" ]] || { echo "screenshot is ${screenshot_size}, expected ${RESOLUTION}" >&2; exit 1; }

persist=skipped
if [[ "$STOP_START" == 1 ]]; then
  vssh "echo persist-$(date +%s) > ~/persist-marker"
  marker="$(vssh 'cat ~/persist-marker')"
  close_ssh
  gcloud compute instances stop "$NAME" --zone "$ZONE" --project "$PROJECT" --quiet >/dev/null
  t_start=$(date +%s)
  start_instance_with_capacity_retry "$NAME" --zone "$ZONE" --project "$PROJECT" --quiet >/dev/null
  IP="$(gcloud compute instances describe "$NAME" --zone "$ZONE" --project "$PROJECT" --format='value(networkInterfaces[0].accessConfigs[0].natIP)')"
  wait_ssh 300
  t_back=$(date +%s)
  wait_acceptance_sudo
  check_gateway_image
  check_edge_image
  wait_desktop
  if [[ "${OCTOGEE_INSTALL_OPENSHELL:-0}" == 1 ]]; then
    vssh 'timeout 90 bash -c "until systemctl is-active --quiet octo-openshell-gateway.service; do sleep 2; done"'
    check_openshell
  fi
  vssh 'python3 -' < "$HERE/../acceptance/display-resize.py"
  after="$(vssh 'cat ~/persist-marker 2>/dev/null; if test -f ~/.config/octogee-chromium/Default/Cookies; then echo profile-present; fi')"
  if [[ "$after" == *"$marker"* && "$after" == *profile-present* ]]; then persist="yes ($((t_back - t_start)) s start to ssh)"; else persist="NO: $after"; fi
fi

cat <<RESULT

## Image test $(date -u +%Y-%m-%dT%H:%MZ): ${image_id} on ${MACHINE}

| Metric | Value |
| --- | --- |
| Zone | ${ZONE} |
| Create to SSH | $((t_ssh - t_create)) s |
| Create to desktop healthy (Chromium mapped) | $((t_desktop - t_create)) s |
| Guest boot (systemd-analyze) | ${boot} |
| vkms + vgem loaded | ${modules}/2 |
| Units (seatd, desktop, docker, lifecycle, gateway agent) | ${units} |
| Root filesystem growth (octo-grow-root) | ${grow_root} |
| Root volume | LUKS, $((root_bytes / 1024 ** 3)) GiB of a ${BOOT_DISK_GB} GB boot disk |
| zram swap | /dev/zram0, zstd, swappiness ${swappiness} |
| Landlock LSM | ${landlock} |
| DOCKER-USER metadata deny | ${docker_user_firewall} |
| OpenShell CLI | ${openshell_version} |
| Desktop service restarts needed | 0 |
| Chromium window (the Desk app window) | "${chromium_title}" |
| Accessibility bus | ${accessibility} |
| Desk | ${desk} |
| Familiar desktop | ${familiar} |
| Builder power (sudo, polkit, boot entry after regen, tips, updates) | ${user_power} |
| Resize + screenshot + XWayland geometry | 800x600, 1024x768, restored 1440x900 |
| Screenshot size | ${screenshot_size} (expected ${RESOLUTION}) |
| Home survives stop/start | ${persist} |
| Screenshot | ${work}/screenshot.png (deleted with the workdir unless --keep) |
RESULT
if [[ "$KEEP" == 1 ]]; then
  cp "$work/screenshot.png" "./octogee-computer-test-screenshot.png"
  cat <<KEEP
Kept $NAME at $IP. Screenshot: ./octogee-computer-test-screenshot.png. Key: ./octogee-computer-test-key

Take over the desktop:
  ssh -i ./octogee-computer-test-key -o StrictHostKeyChecking=no -N -L 6080:127.0.0.1:6080 octo@$IP
  open http://localhost:6080/vnc.html?autoconnect=true

Delete when done:
  gcloud compute instances delete $NAME --zone $ZONE --project $PROJECT --quiet
KEEP
fi
[[ -n "$chromium_title" ]]
[[ "$STOP_START" == 0 || "$persist" == yes* ]]
