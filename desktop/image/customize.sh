#!/usr/bin/bash
set -euo pipefail

OMARCHY_VERSION="${OMARCHY_VERSION:?}"
IMAGE_NAME="${IMAGE_NAME:?}"
case "$OMARCHY_VERSION" in
  4.6.0)
    OMARCHY_PACKAGE_VERSION="4.6.0-1"
    ARCH_SNAPSHOT="2026/12/02"
    ;;
  *) echo "no package pin for Omarchy ISO $OMARCHY_VERSION" >&2; exit 1 ;;
esac
exec 3<&0 </dev/null
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NOVNC_VERSION="${NOVNC_VERSION:-1.7.0}"
NOVNC_SHA256="${NOVNC_SHA256:-b1003a11b6e6e8d8f7f5e5586daae7f8ca651d8aee0aa155ff9ac841c48f52c6}"
WEBSOCKIFY_VERSION="${WEBSOCKIFY_VERSION:-0.13.0}"
# Optional distro-agnostic NVIDIA OpenShell release tarball pin (no snapd required).
# Verified official NVIDIA OpenShell v0.1.13 release SHA-256 digests from
# https://github.com/ai-openshell/openshell/releases/tag/v0.1.13.
# Set OCTOGEE_INSTALL_OPENSHELL=1 to opt into installing the pinned v0.1.13 CLI and
# gateway daemon binaries automatically, or pass explicit OPENSHELL_SHA256 (and
# optionally OPENSHELL_GATEWAY_SHA256) overrides. Left disabled by default
# (OCTOGEE_INSTALL_OPENSHELL=0) so customize.sh never downloads unless opted in.
OPENSHELL_PINNED_VERSION="0.1.13"
OPENSHELL_PINNED_CLI_SHA256_X86_64="7ecfbee3b9f2014673ba5efe8ac3be9d702d1b030bdff99573bbf29148d9c26d"
OPENSHELL_PINNED_CLI_SHA256_AARCH64="9efb180e0dc7df990c52410b0ca0264b941aa258efbac960289778173d77bb29"
OPENSHELL_PINNED_GATEWAY_SHA256_X86_64="db42ffe84f9e8fd83232e6b83aea72d160522a4e10cffbe75425034e921af2e9"
OPENSHELL_PINNED_GATEWAY_SHA256_AARCH64="05caa64bc1880c2974aecc2b1f6202f46f5c21fa56b45bc32e1aaff12e0ac080"
OPENSHELL_PINNED_SANDBOX_SHA256_AARCH64="f8c484ec04a31e670bac1162ae9000891a7e23c0b9fff3ba293c2eb3c3dbd1d4"
OPENSHELL_PINNED_SANDBOX_SHA256_X86_64="188a7a124536f1424db254461b5e8da4a02502653468822a170e184b1de8d974"
OCTOGEE_INSTALL_OPENSHELL="${OCTOGEE_INSTALL_OPENSHELL:-0}"
OPENSHELL_VERSION="${OPENSHELL_VERSION:-${OPENSHELL_PINNED_VERSION}}"
OPENSHELL_ARCH="${OPENSHELL_ARCH:-x86_64}"
OPENSHELL_SHA256="${OPENSHELL_SHA256:-}"
OPENSHELL_RELEASE_BASE_URL="${OPENSHELL_RELEASE_BASE_URL:-https://github.com/ai-openshell/openshell/releases/download}"
OPENSHELL_TARBALL_URL="${OPENSHELL_TARBALL_URL:-${OPENSHELL_RELEASE_BASE_URL}/v${OPENSHELL_VERSION}/openshell-${OPENSHELL_ARCH}-unknown-linux-musl.tar.gz}"
OPENSHELL_GATEWAY_SHA256="${OPENSHELL_GATEWAY_SHA256:-}"
OPENSHELL_GATEWAY_TARBALL_URL="${OPENSHELL_GATEWAY_TARBALL_URL:-${OPENSHELL_RELEASE_BASE_URL}/v${OPENSHELL_VERSION}/openshell-gateway-${OPENSHELL_ARCH}-unknown-linux-gnu.tar.gz}"
OPENSHELL_INSTALL_DIR="${OPENSHELL_INSTALL_DIR:-/usr/local/bin}"

log() { printf '%s %s\n' "$(date -u +%H:%M:%S) [customize]" "$*"; }

select_hyprbars_commit() {
  local version="${1%-*}"
  case "${version##*:}" in
    0.56.0|0.56.1|0.56.2) printf '%s\n' 7644cecdb947060682891a0db2a0cdc5c0b9e704 ;;
    0.57.0|0.57.1|0.57.2) printf '%s\n' 2e03a09a92ba8b0adcd2840a69d84ffc2174b886 ;;
    *) printf 'No Hyprbars pin for installed Hyprland %s\n' "$1" >&2; return 1 ;;
  esac
}

record_image_identity() {
  local installed
  installed="$(omarchy version)" || return 1
  [[ "$installed" == "$OMARCHY_PACKAGE_VERSION" ]] || { echo "installed Omarchy $installed does not match pinned package $OMARCHY_PACKAGE_VERSION" >&2; return 1; }
  printf 'OMARCHY_ISO_VERSION=%s\nOMARCHY_VERSION=%s\nIMAGE_NAME=%s\n' "$OMARCHY_VERSION" "$installed" "$IMAGE_NAME" > /etc/octogee-computer.env
}

enroll_boot_unlock_key() {
  local passphrase source device
  IFS= read -r passphrase <&3 || true
  [[ -n "$passphrase" ]] || { echo "customize.sh reads the installed root's LUKS passphrase on stdin" >&2; return 1; }
  source="$(findmnt -no SOURCE /)"
  device="$(lsblk -nsrpo NAME,FSTYPE "${source%%\[*}" | awk '$2 == "crypto_LUKS" { print $1; exit }')"
  [[ -n "$device" ]] || { echo "the Omarchy installer left / on ${source}, which is not a LUKS volume" >&2; return 1; }
  printf '%s' "$passphrase" | omarchy-setup-security-passwordless-login __enable always || return 1
  cryptsetup open --test-passphrase --key-file /crypto_keyfile.bin "$device" || { echo "the enrolled boot key does not open ${device}; keeping the install passphrase" >&2; return 1; }
  printf '%s' "$passphrase" | cryptsetup luksRemoveKey "$device" --key-file -
}

configure_omarchy_suspend_lock() {
  python3 - "$1" <<'PYTHON'
import os
from pathlib import Path
import stat
import sys
import tempfile

script = Path(sys.argv[1])
anchor = b"\n# omarchy:hidden=true\n"
guard = b'''
if [[ ${OCTO_COMPOSITOR:-} == hyprland && ${OCTO_DISPLAY:-} == drm &&
      -n ${HOME:-} && -f "$HOME/.local/state/omarchy/indicators/stay-awake" ]]; then
  printf '%s\\n' 'Omarchy suspend lock skipped for the managed stay-awake desktop'
  exit 0
fi
'''
original = script.read_bytes()
if original.count(anchor) != 1 or b"\nrequest_lock\nsync_clamshell\n" not in original:
    raise SystemExit(f"Unrecognized Omarchy suspend-lock hook at {script}")
if anchor + guard in original:
    sys.exit(0)

mode = stat.S_IMODE(script.stat().st_mode)
with tempfile.NamedTemporaryFile(dir=script.parent, prefix=".omarchy-sleep-lock-", delete=False) as staging:
    pending = Path(staging.name)
    try:
        staging.write(original.replace(anchor, anchor + guard, 1))
        staging.flush()
        os.fchmod(staging.fileno(), mode)
        os.replace(pending, script)
    finally:
        pending.unlink(missing_ok=True)
PYTHON
}

install_openshell_tarball() {
  local label="$1" url="$2" sha256="$3" binary_name="$4" install_dir="$5"
  [[ "$sha256" =~ ^[0-9a-f]{64}$ ]] || {
    echo "customize.sh: ${label} must be a 64-character lowercase hex SHA-256 digest (refusing unverified download)" >&2
    return 1
  }
  local tmp bin status=0
  tmp="$(mktemp -d)"
  if curl -fsSL "$url" -o "$tmp/release.tgz" \
    && printf '%s  %s\n' "$sha256" "$tmp/release.tgz" | sha256sum -c --quiet - \
    && mkdir -p "$tmp/extract" \
    && tar -xzf "$tmp/release.tgz" -C "$tmp/extract"; then
    bin="$(find "$tmp/extract" -type f -name "$binary_name" -print -quit)"
    if [[ -z "$bin" ]]; then
      echo "customize.sh: ${label} archive did not contain binary ${binary_name}" >&2
      status=1
    elif ! install -d -m 0755 "$install_dir" || ! install -m 0755 "$bin" "${install_dir}/${binary_name}"; then
      status=1
    fi
  else
    status=1
  fi
  rm -rf "$tmp"
  return "$status"
}

install_openshell() {
  case "$OCTOGEE_INSTALL_OPENSHELL" in
    0|1) ;;
    *)
      echo "customize.sh: invalid OCTOGEE_INSTALL_OPENSHELL: $OCTOGEE_INSTALL_OPENSHELL (expected 0 or 1)" >&2
      return 1
      ;;
  esac
  if [[ "$OCTOGEE_INSTALL_OPENSHELL" != 1 && -z "$OPENSHELL_SHA256" && -z "$OPENSHELL_GATEWAY_SHA256" ]]; then
    log "openshell ${OPENSHELL_VERSION} skipped (set OPENSHELL_SHA256 or OCTOGEE_INSTALL_OPENSHELL=1 to install verified release tarball)"
    return 0
  fi
  [[ "$OPENSHELL_VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z]+)*$ ]] || {
    echo "customize.sh: invalid OPENSHELL_VERSION: $OPENSHELL_VERSION" >&2
    return 1
  }
  [[ "$OPENSHELL_ARCH" =~ ^(x86_64|aarch64)$ ]] || {
    echo "customize.sh: unsupported OPENSHELL_ARCH: $OPENSHELL_ARCH" >&2
    return 1
  }
  local cli_sha256="$OPENSHELL_SHA256"
  local gw_sha256="$OPENSHELL_GATEWAY_SHA256" sandbox_sha256=""
  if [[ "$OCTOGEE_INSTALL_OPENSHELL" == 1 ]]; then
    if [[ "$OPENSHELL_VERSION" == "$OPENSHELL_PINNED_VERSION" ]]; then
      if [[ -z "$cli_sha256" ]]; then
        case "$OPENSHELL_ARCH" in
          x86_64) cli_sha256="$OPENSHELL_PINNED_CLI_SHA256_X86_64" ;;
          aarch64) cli_sha256="$OPENSHELL_PINNED_CLI_SHA256_AARCH64" ;;
        esac
      fi
      if [[ "$OPENSHELL_ARCH" == x86_64 ]]; then
        gw_sha256="${gw_sha256:-$OPENSHELL_PINNED_GATEWAY_SHA256_X86_64}"
        sandbox_sha256="$OPENSHELL_PINNED_SANDBOX_SHA256_X86_64"
      else
        gw_sha256="${gw_sha256:-$OPENSHELL_PINNED_GATEWAY_SHA256_AARCH64}"
        sandbox_sha256="$OPENSHELL_PINNED_SANDBOX_SHA256_AARCH64"
      fi
    elif [[ -z "$cli_sha256" && -z "$gw_sha256" ]]; then
      echo "customize.sh: no pinned OpenShell SHA-256 for version ${OPENSHELL_VERSION} (${OPENSHELL_ARCH}); pass explicit OPENSHELL_SHA256" >&2
      return 1
    fi
  fi
  if [[ -n "$cli_sha256" ]]; then
    log "openshell ${OPENSHELL_VERSION} (${OPENSHELL_ARCH} musl tarball)"
    install_openshell_tarball "OPENSHELL_SHA256" "$OPENSHELL_TARBALL_URL" "$cli_sha256" "openshell" "$OPENSHELL_INSTALL_DIR"
    "${OPENSHELL_INSTALL_DIR}/openshell" --version >/dev/null
  fi
  if [[ -n "$gw_sha256" ]]; then
    log "openshell-gateway ${OPENSHELL_VERSION} (${OPENSHELL_ARCH} tarball)"
    install_openshell_tarball "OPENSHELL_GATEWAY_SHA256" "$OPENSHELL_GATEWAY_TARBALL_URL" "$gw_sha256" "openshell-gateway" "$OPENSHELL_INSTALL_DIR"
  fi
  if [[ -n "$sandbox_sha256" ]]; then
    install_openshell_tarball "OPENSHELL_SANDBOX_SHA256" \
      "${OPENSHELL_RELEASE_BASE_URL}/v${OPENSHELL_VERSION}/openshell-sandbox-${OPENSHELL_ARCH}-unknown-linux-musl.tar.gz" \
      "$sandbox_sha256" "openshell-sandbox" "$OPENSHELL_INSTALL_DIR"
  fi
  if [[ "${BASE_ONLY:-0}" != 1 ]]; then
    systemctl enable octo-openshell-gateway.service
  fi
}

log "packages from the Arch Linux Archive snapshot ${ARCH_SNAPSHOT}"
package_config="$HERE/pacman-build.conf"
cat > "$package_config" <<PACMAN
[options]
Architecture = auto
ParallelDownloads = 5
SigLevel = Required DatabaseOptional

[core]
CacheServer = https://geo.mirror.pkgbuild.com/\$repo/os/\$arch
Server = https://archive.archlinux.org/repos/${ARCH_SNAPSHOT}/\$repo/os/\$arch

[extra]
CacheServer = https://geo.mirror.pkgbuild.com/\$repo/os/\$arch
Server = https://archive.archlinux.org/repos/${ARCH_SNAPSHOT}/\$repo/os/\$arch

[multilib]
CacheServer = https://geo.mirror.pkgbuild.com/\$repo/os/\$arch
Server = https://archive.archlinux.org/repos/${ARCH_SNAPSHOT}/\$repo/os/\$arch
PACMAN
OMARCHY_ALLOW_DIRECT_PACMAN=1 pacman --config "$package_config" -Sy --noconfirm --needed \
  at-spi2-core wayvnc x11vnc grim wtype wl-clipboard slurp jq python python-pip python-websocket-client bc \
  meson ninja wayland wayland-protocols libxkbcommon git \
  chromium xorg-xwayland noto-fonts noto-fonts-emoji ttf-jetbrains-mono zram-generator >/tmp/pacman.log 2>&1 \
  || { tail -30 /tmp/pacman.log; exit 1; }

log "Omarchy migrations"
octo_uid="$(id -u octo)"
loginctl enable-linger octo
systemctl start "user@${octo_uid}.service"
runtime_dir="$(loginctl show-user octo --property=RuntimePath --value)"
for _ in $(seq 1 30); do [[ -S "${runtime_dir}/bus" ]] && break; sleep 1; done
[[ -S "${runtime_dir}/bus" ]] || { echo "octo's user session bus never appeared at ${runtime_dir}/bus; migrations that reach systemctl --user would abort" >&2; exit 1; }
install -m 0440 /dev/stdin /etc/sudoers.d/zz-octo-build <<< 'Defaults:octo !authenticate'
visudo -cf /etc/sudoers.d/zz-octo-build >/dev/null
sudo -H -u octo env "XDG_RUNTIME_DIR=${runtime_dir}" "DBUS_SESSION_BUS_ADDRESS=unix:path=${runtime_dir}/bus" bash -lc 'omarchy migrate'

log "wlrctl"
bash "$HERE/desktop-rootfs/usr/share/omarchy/octo-desktop/fetch-wlrctl.sh" /tmp/wlrctl
meson setup /tmp/wlrctl/build /tmp/wlrctl -Dman-pages=disabled --buildtype=release >/dev/null
ninja -C /tmp/wlrctl/build >/dev/null
install -m 0755 /tmp/wlrctl/build/wlrctl /usr/local/bin/wlrctl
bash "$HERE/desktop-rootfs/usr/share/omarchy/octo-desktop/build-seat-input.sh" \
  /tmp/wlrctl/protocol/virtual-keyboard-unstable-v1.xml /usr/local/bin/octo-seat-input
rm -rf /tmp/wlrctl

log "novnc ${NOVNC_VERSION} + websockify ${WEBSOCKIFY_VERSION}"
curl -fsSL "https://github.com/novnc/noVNC/archive/refs/tags/v${NOVNC_VERSION}.tar.gz" -o /tmp/novnc.tgz
printf '%s  %s\n' "$NOVNC_SHA256" /tmp/novnc.tgz | sha256sum -c --quiet -
rm -rf /opt/novnc && mkdir -p /opt/novnc
tar -xzf /tmp/novnc.tgz -C /opt/novnc --strip-components=1
rm -f /tmp/novnc.tgz
pip install --quiet --break-system-packages --no-cache-dir "websockify==${WEBSOCKIFY_VERSION}"

log "desktop session files"
configure_omarchy_suspend_lock /usr/bin/omarchy-system-sleep-lock
cp -R --no-preserve=all "$HERE/desktop-rootfs/." /
cp -R --no-preserve=all "$HERE/rootfs/." /
chown -R root:root /usr/local/bin/octo-shims /usr/share/omarchy/octo-desktop /etc/systemd/system/octo-*.service /etc/systemd/system/octo-*.timer /etc/systemd/logind.conf.d/octo-desktop.conf /etc/modules-load.d/octo-desktop.conf /etc/sudoers.d/octo-desktop /etc/octogee /usr/local/bin/octo-desktop-* /usr/local/bin/octo-metadata-ssh-keys /usr/local/bin/octo-openshell-gateway
chmod 0755 /usr/local/bin/octo-desktop-* /usr/local/bin/octo-shims/* /usr/local/bin/octo-metadata-ssh-keys /usr/local/bin/octo-gateway-agent /usr/local/bin/octo-gateway-firewall /usr/local/bin/octo-openshell-gateway /usr/local/bin/octo-grow-root /usr/local/bin/octo-home-disk /usr/local/bin/octo-home-migrate /usr/local/bin/octo-home-recovery /usr/local/bin/octo-scratch-storage /usr/local/bin/octo-limine-enroll /usr/local/bin/octo-desktop-tool-storage /usr/local/bin/docker-credential-octogee
chmod 0644 /etc/octogee/openshell-builder-policy.yaml
install -d -o root -g root -m 0700 /var/lib/octogee/openshell
chmod 0440 /etc/sudoers.d/octo-desktop
rm -f /etc/sudoers.d/zz-octo-nopasswd /etc/sudoers.d/zz-octo-build
visudo -cf /etc/sudoers.d/octo-desktop >/dev/null

install_openshell

log "SSH authentication"
usermod --password '!' root
usermod --password '!' octo
sshd -t
systemctl reload sshd.service

log "first-run tips that do not apply to a managed VM"
for tip in welcome wifi; do
  printf '#!/bin/bash\n' > "/usr/share/omarchy/install/user/first-run/${tip}.sh"
done

hyprland_version="$(pacman -Q hyprland | cut -d' ' -f2)"
hyprbars_commit="${HYPRBARS_COMMIT:-$(select_hyprbars_commit "$hyprland_version")}"
log "hyprbars ${hyprbars_commit} for Hyprland ${hyprland_version}"
rm -rf /tmp/hyprland-plugins
git -C /tmp init -q hyprland-plugins
git -C /tmp/hyprland-plugins remote add origin https://github.com/hyprwm/hyprland-plugins
git -C /tmp/hyprland-plugins fetch -q --depth 1 origin "$hyprbars_commit"
git -C /tmp/hyprland-plugins checkout -q --detach FETCH_HEAD
[[ "$(git -C /tmp/hyprland-plugins rev-parse HEAD)" == "$hyprbars_commit" ]] || { echo "hyprland-plugins checkout is not ${hyprbars_commit}" >&2; exit 1; }
make -C /tmp/hyprland-plugins/hyprbars >/tmp/hyprbars.log 2>&1 || { tail -30 /tmp/hyprbars.log; exit 1; }
install -m 0644 /tmp/hyprland-plugins/hyprbars/hyprbars.so /usr/share/omarchy/octo-desktop/hyprbars.so
printf 'hyprbars=%s\nhyprland=%s\n' "$hyprbars_commit" "$hyprland_version" > /usr/share/omarchy/octo-desktop/hyprbars.built-for
rm -rf /tmp/hyprland-plugins /tmp/hyprbars.log

log "Familiar theme background"
quattro="$(find /usr/share/omarchy/themes/tokyo-night/backgrounds -maxdepth 1 -name '*-quattro.*' | head -n1)"
[[ -n "$quattro" ]] || { echo "Omarchy ${OMARCHY_VERSION} ships no *-quattro.* wallpaper in /usr/share/omarchy/themes/tokyo-night/backgrounds" >&2; exit 1; }
install -D -m 0644 "$quattro" "/usr/share/omarchy/octo-desktop/theme/backgrounds/${quattro##*/}"

log "boot: unlock key, limine timeout, machine identity, services"
enroll_boot_unlock_key
rm -f /etc/limine-entry-tool.d/resume.conf
limine-update >/tmp/limine-update.log 2>&1 || { tail -20 /tmp/limine-update.log; exit 1; }
rm -f /tmp/limine-update.log
sed -i -E 's/^#?timeout:.*/timeout: 0/' /boot/limine.conf
grep -q '^timeout: 0' /boot/limine.conf || printf 'timeout: 0\n' >> /boot/limine.conf
systemctl unmask NetworkManager-wait-online.service
if [[ "${BASE_ONLY:-0}" == 1 ]]; then
  install -d /usr/share/octogee-image-stage/systemd
  for dropin in docker.service.d/10-octogee-home.conf sshd.service.d/10-octogee-home-authorization.conf user@1000.service.d/10-octogee-home.conf; do
    install -d "/usr/share/octogee-image-stage/systemd/$(dirname "$dropin")"
    mv "/etc/systemd/system/$dropin" "/usr/share/octogee-image-stage/systemd/$dropin"
  done
  install -d /etc/systemd/system/sshd.service.d
  cat > /etc/systemd/system/sshd.service.d/10-octogee-preload-keys.conf <<'DROPIN'
[Unit]
After=network-online.target
Wants=network-online.target

[Service]
ExecStartPre=/usr/local/bin/octo-metadata-ssh-keys
DROPIN
  systemctl enable octo-metadata-ssh-keys.timer sshd.service NetworkManager.service NetworkManager-wait-online.service docker.service
else
  systemctl enable octo-grow-root.service octo-limine-enroll.service octo-home-disk.service octo-home-migrate.service octo-seatd.service octo-desktop.service octo-desktop-lifecycle.service octo-metadata-ssh-keys.timer octo-gateway-agent.service sshd.service NetworkManager.service NetworkManager-wait-online.service docker.service
fi
systemctl disable --now greetd.service
systemctl mask greetd.service
systemctl disable --now cups.service cups.path avahi-daemon.service bluetooth.service >/dev/null 2>&1 || true

log "desktop tool storage outside the Builder home"
/usr/local/bin/octo-desktop-tool-storage

log "identity reset + cleanup"
printf '%s\n' "$IMAGE_NAME" > /etc/octogee-computer-image
record_image_identity
: > /etc/machine-id
rm -f /var/lib/dbus/machine-id
rm -f /etc/ssh/ssh_host_*
pacman -Scc --noconfirm >/dev/null 2>&1 || true
rm -rf /var/log/journal/* /home/octo/.cache/hyprland /home/octo/.local/state/octo-desktop /home/octo/.local/state/omarchy/notifications /tmp/pacman.log
log "done: $(cat /etc/octogee-computer-image)"
