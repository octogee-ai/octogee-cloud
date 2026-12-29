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
OMARCHY_VERSION="4.6.0"
BUCKET=""
BUILDER="octogee-computer-image-builder"
KEEP_BUILDER=0
CANDIDATE=0
USE_BASE_CACHE=0
REQUESTED_IMAGE_NAME=""
SERVICE_ACCOUNT=""
FAMILY="octogee-computer"
IMAGE_DISK_GB=40
IMAGE_DEVICE_NAME="octogee-image"

iso_sha256_for() {
  case "$1" in
    4.6.0) echo "84fcde71310d0e121099653788a5e36f7d46658fcbfbb94fa7fbf4462f1b1c55" ;;
    *) echo "" ;;
  esac
}

usage() {
  cat <<EOF
usage: $0 --project <gcp-project> [--zone $ZONE] [--fallback-zones <zone,zone>] [--omarchy-version $OMARCHY_VERSION]
          [--bucket gs://...] [--builder-name $BUILDER] [--keep-builder] [--candidate] [--image-name <name>] [--service-account <email>]
       OCTOGEE_GCE_SSH_KEY=<ed25519 key> (default ~/.ssh/octogee_gce_ed25519, created if absent)
       OCTOGEE_DESKTOP_REGISTRY=<host/repository> (default $DESKTOP_DEFAULT_REGISTRY)
       OCTOGEE_DESKTOP_REGISTRY_SECRET=projects/<project>/secrets/<secret>/versions/<version> (optional; a private registry outside Google)
       OCTOGEE_DESKTOP_GATEWAY_IMAGE=<registry>/octogee-gateway-builder@sha256:<digest>
       OCTOGEE_DESKTOP_EDGE_IMAGE=<registry>/gateway-edge@sha256:<digest>

Builds the Octogee VM image (Omarchy + the desktop session + Docker) from
the pinned Omarchy ISO with an unattended install inside a nested-virt GCE
builder VM onto a persistent disk attached to the builder, and registers that
disk as a GCE image in family "$FAMILY". --candidate leaves the image outside
the family for acceptance testing before publication. Prints the image name on
success.
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --project) PROJECT="$2"; shift 2 ;;
    --zone) ZONE="$2"; shift 2 ;;
    --fallback-zones) FALLBACK_ZONES="$2"; shift 2 ;;
    --omarchy-version) OMARCHY_VERSION="$2"; shift 2 ;;
    --bucket) BUCKET="$2"; shift 2 ;;
    --builder-name) BUILDER="$2"; shift 2 ;;
    --keep-builder) KEEP_BUILDER=1; shift ;;
    --candidate) CANDIDATE=1; shift ;;
    --base-cache) USE_BASE_CACHE=1; shift ;;
    --no-base-cache) USE_BASE_CACHE=0; shift ;;
    --image-name) REQUESTED_IMAGE_NAME="$2"; shift 2 ;;
    --service-account) SERVICE_ACCOUNT="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done
[[ -n "$PROJECT" ]] || { usage >&2; exit 2; }
REGISTRY="$(desktop_registry)" || exit 2
REGISTRY_SECRET="$(desktop_registry_secret "$REGISTRY")" || exit 2
BUILDER_SCOPES="storage-rw,logging-write"
[[ -z "$REGISTRY_SECRET" ]] || BUILDER_SCOPES+=",cloud-platform"
GATEWAY_IMAGE="${OCTOGEE_DESKTOP_GATEWAY_IMAGE:?immutable Builder gateway image is required}"
desktop_registry_image octogee-gateway-builder "Builder gateway" "$GATEWAY_IMAGE" "$REGISTRY" || exit 2
EDGE_IMAGE="${OCTOGEE_DESKTOP_EDGE_IMAGE:?immutable gateway-edge image is required}"
desktop_registry_image gateway-edge "gateway-edge" "$EDGE_IMAGE" "$REGISTRY" || exit 2
ISO_SHA256="$(iso_sha256_for "$OMARCHY_VERSION")"
[[ -n "$ISO_SHA256" ]] || { echo "no pinned checksum for Omarchy $OMARCHY_VERSION; add it to iso_sha256_for" >&2; exit 2; }
BUCKET="${BUCKET:-gs://${PROJECT}-octogee-computer-images}"
IMAGE_DISK="${BUILDER}-image"
SOURCE_SHA="$(git -C "$HERE" rev-parse HEAD 2>/dev/null || echo unknown)"
IMAGE_NAME="${REQUESTED_IMAGE_NAME:-octogee-computer-${OMARCHY_VERSION//./-}-$(date -u +%Y%m%d-%H%M)}"
[[ "$IMAGE_NAME" =~ ^[a-z][a-z0-9-]{0,62}$ ]] || { echo "invalid image name" >&2; exit 2; }
image_labels="omarchy-iso=${OMARCHY_VERSION//./-},source=${SOURCE_SHA},purpose=octogee-computer,home-admission=retained-v1,home-restore=gated-v1"
if [[ -n "${OCTOGEE_IMAGE_FINGERPRINT:-}" ]]; then
  [[ "$OCTOGEE_IMAGE_FINGERPRINT" =~ ^[a-f0-9]{64}$ ]] || { echo "invalid image fingerprint" >&2; exit 2; }
  image_labels+=",input-a=${OCTOGEE_IMAGE_FINGERPRINT:0:32},input-b=${OCTOGEE_IMAGE_FINGERPRINT:32:32}"
fi
openshell_env_args=""
if [[ -n "${OCTOGEE_INSTALL_OPENSHELL:-}" ]]; then
  [[ "$OCTOGEE_INSTALL_OPENSHELL" =~ ^[01]$ ]] || { echo "invalid OCTOGEE_INSTALL_OPENSHELL (expected 0 or 1)" >&2; exit 2; }
fi
if [[ -n "${OPENSHELL_VERSION:-}" ]]; then
  [[ "$OPENSHELL_VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z]+)*$ ]] || { echo "invalid OPENSHELL_VERSION" >&2; exit 2; }
fi
if [[ -n "${OPENSHELL_SHA256:-}" ]]; then
  [[ "$OPENSHELL_SHA256" =~ ^[0-9a-f]{64}$ ]] || { echo "invalid OPENSHELL_SHA256 (expected 64 lowercase hex chars)" >&2; exit 2; }
fi
if [[ -n "${OPENSHELL_GATEWAY_SHA256:-}" ]]; then
  [[ "$OPENSHELL_GATEWAY_SHA256" =~ ^[0-9a-f]{64}$ ]] || { echo "invalid OPENSHELL_GATEWAY_SHA256 (expected 64 lowercase hex chars)" >&2; exit 2; }
fi
if [[ "${OCTOGEE_INSTALL_OPENSHELL:-0}" == 1 || -n "${OPENSHELL_SHA256:-}" || -n "${OPENSHELL_GATEWAY_SHA256:-}" ]]; then
  if [[ -n "${OCTOGEE_INSTALL_OPENSHELL:-}" ]]; then
    openshell_env_args+=" OCTOGEE_INSTALL_OPENSHELL='$OCTOGEE_INSTALL_OPENSHELL'"
  fi
  if [[ -n "${OPENSHELL_VERSION:-}" ]]; then
    openshell_env_args+=" OPENSHELL_VERSION='$OPENSHELL_VERSION'"
  fi
  if [[ -n "${OPENSHELL_SHA256:-}" ]]; then
    openshell_env_args+=" OPENSHELL_SHA256='$OPENSHELL_SHA256'"
  fi
  if [[ -n "${OPENSHELL_GATEWAY_SHA256:-}" ]]; then
    openshell_env_args+=" OPENSHELL_GATEWAY_SHA256='$OPENSHELL_GATEWAY_SHA256'"
  fi
fi
service_account_args=()
[[ -z "$SERVICE_ACCOUNT" ]] || service_account_args=(--service-account "$SERVICE_ACCOUNT")
run_label="${OCTOGEE_IMAGE_RUN_ID:-manual}"
[[ "$run_label" =~ ^[a-z0-9-]{1,63}$ ]] || { echo "invalid image run ID" >&2; exit 2; }
ci_lifetime_args=()
if [[ "$run_label" =~ ^[0-9]+-[0-9]+$ ]]; then
  ci_lifetime_args=(--max-run-duration=2h --instance-termination-action=DELETE)
fi

SSH_KEY="${OCTOGEE_GCE_SSH_KEY:-$HOME/.ssh/octogee_gce_ed25519}"
[[ -f "$SSH_KEY" ]] || ssh-keygen -q -t ed25519 -N "" -C "octogee-gce" -f "$SSH_KEY"

log() { printf '%s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ) [build]" "$*"; }
gssh() { gcloud compute ssh "imagebuilder@$BUILDER" --zone "$ZONE" --project "$PROJECT" --quiet --ssh-key-file "$SSH_KEY" --command "$1" 2>/dev/null; }

ACTIVE_BUILDER=""
cleanup() {
  local target="${ACTIVE_BUILDER:-$BUILDER}"
  if [[ -z "$target" ]]; then
    return 0
  fi
  if [[ "$KEEP_BUILDER" == 1 ]]; then
    log "keeping builder $target"
  else
    gcloud compute instances delete "$target" --zone "$ZONE" --project "$PROJECT" --quiet --async >/dev/null 2>&1 || true
    log "builder deleted: $target"
  fi
}

compute_base_fingerprint() {
  python3 "$HERE/base-fingerprint.py" "$1" "$OMARCHY_VERSION" "$ISO_SHA256" "$IMAGE_DISK_GB"
}

base_image_ready() {
  local name="$1" fp="$2" info status base_a base_b
  info="$(gcloud compute images describe "$name" --project "$PROJECT" \
    --format='value(status,labels.base-a,labels.base-b)' 2>/dev/null || true)"
  IFS=$'\t' read -r status base_a base_b <<< "$info"
  [[ "$status" == READY && "${base_a}${base_b}" == "$fp" ]]
}

run_nested_build() {
  local target_image="$1" base_only="$2" extra_labels="$3" register_family="$4"
  local builder_name="$BUILDER"
  if [[ "$base_only" == 1 ]]; then
    builder_name="${BUILDER:0:57}-base"
  fi
  local disk_name="${builder_name}-image"
  local orig_builder="$BUILDER"
  BUILDER="$builder_name"
  ACTIVE_BUILDER="$builder_name"

  log "builder ${BUILDER} (base_only=${base_only}) for ${target_image}"
  if ! gcloud compute instances describe "$BUILDER" --zone "$ZONE" --project "$PROJECT" >/dev/null 2>&1; then
    create_instance_in_first_available_zone "$BUILDER" --project "$PROJECT" \
      --machine-type n2-standard-8 --enable-nested-virtualization \
      --image-family debian-12 --image-project debian-cloud \
      --boot-disk-size 150GB --boot-disk-type pd-ssd \
      --create-disk "name=${disk_name},device-name=${IMAGE_DEVICE_NAME},size=${IMAGE_DISK_GB}GB,type=pd-ssd,auto-delete=yes" \
      --scopes "$BUILDER_SCOPES" \
      --labels "purpose=octogee-computer-image-build,octogee-image-run=${run_label}" \
      --metadata enable-oslogin=false --metadata-from-file "ssh-keys=$payload/ssh-keys" ${service_account_args[@]+"${service_account_args[@]}"} ${ci_lifetime_args[@]+"${ci_lifetime_args[@]}"}
  else
    gcloud compute instances start "$BUILDER" --zone "$ZONE" --project "$PROJECT" --quiet
  fi
  for _ in $(seq 1 30); do gssh true && break; sleep 6; done
  gssh true || { echo "builder never answered ssh" >&2; exit 1; }

  gcloud compute scp --zone "$ZONE" --project "$PROJECT" --quiet --ssh-key-file "$SSH_KEY" "$payload.tgz" "imagebuilder@$BUILDER:~/image-payload.tgz" 2>/dev/null
  gssh "rm -rf ~/image-payload && mkdir -p ~/image-payload && tar -C ~/image-payload -xzf ~/image-payload.tgz && chmod +x ~/image-payload/*.sh"
  gssh "rm -f ~/pipeline.log; nohup env BASE_ONLY='$base_only' OCTOGEE_DESKTOP_REGISTRY='$REGISTRY' OCTOGEE_DESKTOP_REGISTRY_SECRET='$REGISTRY_SECRET' OCTOGEE_DESKTOP_GATEWAY_IMAGE='$GATEWAY_IMAGE' OCTOGEE_DESKTOP_EDGE_IMAGE='$EDGE_IMAGE' OMARCHY_VERSION='$OMARCHY_VERSION' OMARCHY_ISO_SHA256='$ISO_SHA256' IMAGE_NAME='$target_image' IMAGE_BUCKET='$BUCKET' IMAGE_DEVICE='/dev/disk/by-id/google-${IMAGE_DEVICE_NAME}' DISK_GB='$IMAGE_DISK_GB'${openshell_env_args} ~/image-payload/pipeline.sh >~/pipeline.log 2>&1 </dev/null & echo \$! > ~/pipeline.pid; echo started"

  log "pipeline running on ${BUILDER}; log follows"
  local seen=0 out="" liveness=""
  relay_pipeline_log() {
    out="$(gssh "tail -n +$((seen + 1)) ~/pipeline.log" || true)"
    [[ -n "$out" ]] || return 0
    printf '%s\n' "$out" | sed 's/^/  /'
    seen=$((seen + $(printf '%s\n' "$out" | wc -l)))
  }
  while :; do
    relay_pipeline_log
    if printf '%s' "$out" | grep -q "PIPELINE_DONE"; then break; fi
    liveness="$(gssh "if kill -0 \$(cat ~/pipeline.pid) 2>/dev/null; then echo alive; elif grep -q PIPELINE_DONE ~/pipeline.log; then echo done; else echo dead; fi" || true)"
    case "$liveness" in
      alive) ;;
      done) relay_pipeline_log; break ;;
      dead)
        relay_pipeline_log
        echo "pipeline exited without PIPELINE_DONE; see ~/pipeline.log on $BUILDER (use --keep-builder to inspect)" >&2
        exit 1
        ;;
      *) log "builder ssh unavailable; retrying" ;;
    esac
    sleep 20
  done

  installed_omarchy="$(gssh 'cat ~/image-build/omarchy-version')"
  [[ "${installed_omarchy%-*}" == "$OMARCHY_VERSION" && "$installed_omarchy" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9]+)?$ ]] || { echo "unexpected installed Omarchy version: $installed_omarchy" >&2; exit 1; }
  log "installed Omarchy ${installed_omarchy} from ISO ${OMARCHY_VERSION}"
  local labels="${extra_labels},omarchy=${installed_omarchy//./-}"
  local family_args=()
  if [[ "$register_family" == 1 ]]; then family_args=(--family "$FAMILY"); fi
  log "stopping builder to release ${disk_name}"
  gcloud compute instances stop "$BUILDER" --zone "$ZONE" --project "$PROJECT" --quiet
  log "registering image ${target_image}"
  if [[ "$base_only" == 1 ]]; then
    if ! gcloud compute images create "$target_image" --project "$PROJECT" \
      --source-disk "$disk_name" --source-disk-zone "$ZONE" \
      --guest-os-features UEFI_COMPATIBLE,VIRTIO_SCSI_MULTIQUEUE \
      --labels "$labels" \
      --format='value(name,status,diskSizeGb)'; then
      base_image_ready "$target_image" "$BASE_FINGERPRINT" || exit 1
    fi
    if [[ "$KEEP_BUILDER" == 0 ]]; then
      gcloud compute instances delete "$BUILDER" --zone "$ZONE" --project "$PROJECT" --quiet >/dev/null 2>&1 || true
      ACTIVE_BUILDER=""
    fi
  else
    gcloud compute images create "$target_image" --project "$PROJECT" \
      --source-disk "$disk_name" --source-disk-zone "$ZONE" \
      ${family_args[@]+"${family_args[@]}"} \
      --guest-os-features UEFI_COMPATIBLE,VIRTIO_SCSI_MULTIQUEUE \
      --labels "$labels" \
      --format='value(name,status,diskSizeGb)'
  fi
  BUILDER="$orig_builder"
}

run_preload_from_base() {
  local base_image="$1"
  ACTIVE_BUILDER="$BUILDER"
  printf 'octo:%s\n' "$(cat "$SSH_KEY.pub")" > "$payload/preload-ssh-keys"
  log "preloading ${IMAGE_NAME} directly from cached base image ${base_image}"
  create_instance_in_first_available_zone "$BUILDER" --project "$PROJECT" \
    --machine-type n2-standard-8 \
    --image "$base_image" --image-project "$PROJECT" \
    --boot-disk-size "${IMAGE_DISK_GB}GB" --boot-disk-type pd-ssd \
    --scopes storage-rw,logging-write \
    --labels "purpose=octogee-computer-image-build,octogee-image-run=${run_label}" \
    --metadata "enable-oslogin=false,block-project-ssh-keys=true" \
    --metadata-from-file "ssh-keys=$payload/preload-ssh-keys" \
    ${service_account_args[@]+"${service_account_args[@]}"} ${ci_lifetime_args[@]+"${ci_lifetime_args[@]}"}

  local pssh_ctl="$payload/pssh.sock"
  pssh() {
    gcloud compute ssh "octo@$BUILDER" --zone "$ZONE" --project "$PROJECT" --quiet --ssh-key-file "$SSH_KEY" \
      --ssh-flag="-o ControlMaster=auto" --ssh-flag="-o ControlPath=$pssh_ctl" --ssh-flag="-o ControlPersist=60" \
      --command "$1" 2>/dev/null
  }

  local deadline=$(( $(date +%s) + 300 ))
  while (( $(date +%s) < deadline )); do
    pssh true && break
    sleep 3
  done
  pssh true || { echo "preload VM never answered ssh" >&2; exit 1; }
  log "preload VM ready; pulling gateway and edge images"

  pssh 'sudo -n systemctl stop octo-metadata-ssh-keys.timer octo-metadata-ssh-keys.service >/dev/null 2>&1 || true'
  pssh 'sudo -n systemctl start docker.service'
  desktop_docker_config "$REGISTRY" "$REGISTRY_SECRET" | pssh 'sudo -n install -D -m 0644 /dev/stdin /root/.docker/config.json'
  desktop_registry_credentials "$REGISTRY" "$REGISTRY_SECRET" | pssh "sudo -n install -D -m 0644 /dev/stdin $DESKTOP_REGISTRY_CREDENTIALS_FILE"
  local registry_token
  registry_token="$(gcloud auth print-access-token)"
  if ! pssh "sudo -n sh -c 'set -eu; export OCTOGEE_REGISTRY_TOKEN=\"\$(cat)\"; docker pull --quiet $GATEWAY_IMAGE >/dev/null & p1=\$!; docker pull --quiet $EDGE_IMAGE >/dev/null & p2=\$!; wait \"\$p1\"; wait \"\$p2\"; docker image inspect $GATEWAY_IMAGE $EDGE_IMAGE >/dev/null; printf \"%s\\n\" $GATEWAY_IMAGE > /etc/octogee-gateway-image; printf \"%s\\n\" $EDGE_IMAGE > /etc/octogee-gateway-edge-image'" <<< "$registry_token"; then
    echo "preload VM failed to pull gateway/edge images" >&2
    exit 1
  fi

  installed_omarchy="$(pssh 'omarchy version')"
  [[ "${installed_omarchy%-*}" == "$OMARCHY_VERSION" && "$installed_omarchy" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9]+)?$ ]] || { echo "unexpected installed Omarchy version: $installed_omarchy" >&2; exit 1; }
  image_labels+=",omarchy=${installed_omarchy//./-}"

  log "installing step-up verification configuration into preload staging"
  COPYFILE_DISABLE=1 tar -C "$payload/rootfs" -cf - \
    etc/sudoers.d/octo-desktop \
    etc/pam.d/sudo \
    etc/pam.d/polkit-1 \
    etc/polkit-1/rules.d/49-octogee-builder.rules \
    etc/systemd/system/octo-stepup-grant.socket \
    etc/systemd/system/octo-stepup-grant.service \
    usr/local/bin/octo-pam-stepup \
    | pssh 'sudo -n sh -c "install -d -m 0755 /usr/share/octogee-image-stage/stepup && tar -C /usr/share/octogee-image-stage/stepup -xf - --no-same-owner"'

  log "enabling runtime units, recording identity, and sealing preload VM"
  pssh "sudo -n env IMAGE_NAME='$IMAGE_NAME' OMARCHY_VERSION='$OMARCHY_VERSION' INSTALLED_OMARCHY='$installed_omarchy' bash -s" <<'SEAL'
set -euo pipefail
rm -f /etc/systemd/system/sshd.service.d/10-octogee-preload-keys.conf
for dropin in docker.service.d/10-octogee-home.conf sshd.service.d/10-octogee-home-authorization.conf user@1000.service.d/10-octogee-home.conf; do
  install -d "/etc/systemd/system/$(dirname "$dropin")"
  mv "/usr/share/octogee-image-stage/systemd/$dropin" "/etc/systemd/system/$dropin"
done
for stepup_file in \
  etc/sudoers.d/octo-desktop \
  etc/pam.d/sudo \
  etc/pam.d/polkit-1 \
  etc/polkit-1/rules.d/49-octogee-builder.rules \
  etc/systemd/system/octo-stepup-grant.socket \
  etc/systemd/system/octo-stepup-grant.service \
  usr/local/bin/octo-pam-stepup; do
  if [ -f "/usr/share/octogee-image-stage/stepup/$stepup_file" ]; then
    install -d "/$(dirname "$stepup_file")"
    mv "/usr/share/octogee-image-stage/stepup/$stepup_file" "/$stepup_file"
  fi
done
if [ -f /etc/sudoers.d/octo-desktop ]; then
  chown root:root /etc/sudoers.d/octo-desktop
  chmod 0440 /etc/sudoers.d/octo-desktop
  visudo -cf /etc/sudoers.d/octo-desktop >/dev/null
fi
for pam_file in \
  /etc/pam.d/sudo \
  /etc/pam.d/polkit-1 \
  /etc/polkit-1/rules.d/49-octogee-builder.rules \
  /etc/systemd/system/octo-stepup-grant.socket \
  /etc/systemd/system/octo-stepup-grant.service; do
  if [ -f "$pam_file" ]; then
    chown root:root "$pam_file"
    chmod 0644 "$pam_file"
  fi
done
if [ -f /usr/local/bin/octo-pam-stepup ]; then
  chown root:root /usr/local/bin/octo-pam-stepup
  chmod 0755 /usr/local/bin/octo-pam-stepup
fi
rm -rf /usr/share/octogee-image-stage
systemctl daemon-reload
systemctl enable octo-grow-root.service octo-limine-enroll.service octo-home-disk.service octo-home-migrate.service octo-seatd.service octo-desktop.service octo-desktop-lifecycle.service octo-gateway-agent.service octo-stepup-grant.socket
openshell_version=""
if [ -x /usr/local/bin/openshell ] || [ -x /usr/local/bin/openshell-gateway ]; then
  systemctl enable octo-openshell-gateway.service
  if [ -f /etc/octogee-computer.env ]; then
    openshell_version="$(sed -n 's/^OPENSHELL_VERSION=//p' /etc/octogee-computer.env | head -n1)"
  fi
  if [ -z "$openshell_version" ] && [ -x /usr/local/bin/openshell ]; then
    openshell_version="$(/usr/local/bin/openshell --version 2>/dev/null | grep -oE '[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z]+)*' | head -n1 || true)"
  fi
fi
printf '%s\n' "$IMAGE_NAME" > /etc/octogee-computer-image
{
  printf 'OMARCHY_ISO_VERSION=%s\nOMARCHY_VERSION=%s\nIMAGE_NAME=%s\n' "$OMARCHY_VERSION" "$INSTALLED_OMARCHY" "$IMAGE_NAME"
  if [ -n "$openshell_version" ]; then
    printf 'OPENSHELL_VERSION=%s\n' "$openshell_version"
  fi
} > /etc/octogee-computer.env
systemctl stop docker.service docker.socket >/dev/null 2>&1 || true
rm -f /home/octo/.ssh/authorized_keys /root/.ssh/authorized_keys
: > /etc/machine-id
rm -f /var/lib/dbus/machine-id /etc/ssh/ssh_host_*
rm -rf /var/log/journal/* /home/octo/.cache/hyprland /home/octo/.local/state/octo-desktop
sync
SEAL

  if [[ -S "$pssh_ctl" ]]; then
    ssh -S "$pssh_ctl" -O exit "octo@$BUILDER" >/dev/null 2>&1 || true
  fi
  log "stopping preload VM to release boot disk ${BUILDER}"
  gcloud compute instances stop "$BUILDER" --zone "$ZONE" --project "$PROJECT" --quiet
  local family_args=()
  if [[ "$CANDIDATE" == 0 ]]; then family_args=(--family "$FAMILY"); fi
  log "registering image ${IMAGE_NAME}"
  gcloud compute images create "$IMAGE_NAME" --project "$PROJECT" \
    --source-disk "$BUILDER" --source-disk-zone "$ZONE" \
    ${family_args[@]+"${family_args[@]}"} \
    --guest-os-features UEFI_COMPATIBLE,VIRTIO_SCSI_MULTIQUEUE \
    --labels "$image_labels" \
    --format='value(name,status,diskSizeGb)'
}

log "image ${IMAGE_NAME} (omarchy ${OMARCHY_VERSION}, source ${SOURCE_SHA}) via ${IMAGE_DISK}"
if ! gcloud -q storage ls "$BUCKET" >/dev/null 2>&1; then
  gcloud -q storage buckets create "$BUCKET" --project "$PROJECT" --location "${ZONE%-*}" --uniform-bucket-level-access >/dev/null
  log "created ${BUCKET}"
fi

payload="$(mktemp -d)"
trap 'rm -rf "$payload"' EXIT
cp "$HERE/pipeline.sh" "$HERE/customize.sh" "$HERE/registry.sh" "$payload/"
cp -R "$HERE/cidata" "$HERE/rootfs" "$payload/"
cp -R "$HERE/../rootfs" "$payload/desktop-rootfs"
# An opted-in build cannot reuse a base created without the pinned binaries.
if [[ -n "$openshell_env_args" ]]; then
  printf '%s\n' "$openshell_env_args" > "$payload/openshell-build-inputs"
fi
(cd "$HERE/openshell-quota" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOWORK=off \
  go build -trimpath -buildvcs=false -o "$payload/rootfs/usr/local/bin/octo-openshell-quota" .)
BASE_FINGERPRINT="$(compute_base_fingerprint "$payload")"
BASE_IMAGE_NAME="octogee-computer-base-${BASE_FINGERPRINT:0:24}"
COPYFILE_DISABLE=1 tar -C "$payload" -czf "$payload.tgz" .

printf 'imagebuilder:%s\n' "$(cat "$SSH_KEY.pub")" > "$payload/ssh-keys"
trap 'cleanup; rm -rf "$payload" "$payload.tgz"' EXIT

if [[ "$USE_BASE_CACHE" == 1 ]]; then
  if base_image_ready "$BASE_IMAGE_NAME" "$BASE_FINGERPRINT"; then
    log "reusing cached base image ${BASE_IMAGE_NAME}"
  else
    log "cached base image ${BASE_IMAGE_NAME} not found; building base OS image first"
    base_labels="omarchy-iso=${OMARCHY_VERSION//./-},source=${SOURCE_SHA},purpose=octogee-computer-base,base-a=${BASE_FINGERPRINT:0:32},base-b=${BASE_FINGERPRINT:32:32}"
    run_nested_build "$BASE_IMAGE_NAME" 1 "$base_labels" 0
  fi
  run_preload_from_base "$BASE_IMAGE_NAME"
else
  run_nested_build "$IMAGE_NAME" 0 "$image_labels" "$((1 - CANDIDATE))"
fi
log "IMAGE ${IMAGE_NAME}"
printf '%s\n' "$IMAGE_NAME"
