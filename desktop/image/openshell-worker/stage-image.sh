#!/bin/bash
# Apply to a clean, trusted, separately mounted Debian 13 GCE root filesystem.
# This prepares a non-serving candidate. Never publish it as a worker image.
set -euo pipefail
[[ $# -eq 1 && $EUID -eq 0 ]] || { echo "Expected a root-owned offline image mount." >&2; exit 1; }
root=$(realpath -e -- "$1")
[[ "$root" != / && "$root" != /usr && "$root" != /var ]] && mountpoint -q -- "$root" || exit 1
cd -- "$(dirname -- "$0")"
grep -Eq '^13([.]|$)' "$root/etc/debian_version"
test -d "$root/usr/lib/python3/dist-packages/cryptography"
test -x "$root/usr/bin/python3"
test ! -e "$root/usr/lib/openshell-worker"
# Refuse agent-ready bases, container engines and unreviewed OpenShell releases.
for file in "$root"/{usr/bin,usr/sbin,usr/local/bin}/{docker,dockerd,containerd,podman,openshell*,octo-*,openclaw*} \
    "$root"/{etc,var/lib}/octogee "$root"/home/* "$root"/etc/ssh/ssh_host_*; do
    [[ ! -e "$file" ]] || { echo "Unexpected image content." >&2; exit 1; }
done
if grep -Eq '^[^:]+:[^:]*:59243:' "$root"/etc/{passwd,group}; then
    echo "Worker UID/GID already assigned." >&2
    exit 1
fi
units="$root/etc/systemd/system"
install -d -m 0755 "$root/usr/lib/openshell-worker" "$root/srv/openshell" "$units/multi-user.target.wants"
install -m 0644 worker.py "$root/usr/lib/openshell-worker/"
install -m 0644 srv-openshell.mount openshell-worker.service "$units/"
for unit in ssh.service sshd.service ssh.socket sshd.socket serial-getty@.service \
    google-startup-scripts.service google-shutdown-scripts.service google-osconfig-agent.service \
    google-guest-agent.service google-guest-agent-manager.service \
    cloud-init.service cloud-init-main.service cloud-init-local.service cloud-config.service cloud-final.service; do
    ln -sfn /dev/null "$units/$unit"
done
ln -s ../openshell-worker.service "$units/multi-user.target.wants/openshell-worker.service"
echo "Staged TEST bootstrap only. Runtime unqualified. Do not promote."
