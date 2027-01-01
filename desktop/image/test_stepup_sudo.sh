#!/usr/bin/env bash
# Runs real sudo, PAM and the grant service from this image inside a disposable
# Arch Linux container, against an octogee-api step-up endpoint at
# http://host.docker.internal:$API_PORT. Prints one "step<TAB>result" line per
# observation; platform-api's TestLiveStepUpGrantAuthorizesSudo starts the
# endpoint, runs this and checks the lines. Mount desktop/image at /src.
set -euo pipefail
: "${API_PORT:?}" "${FRESH_USER_TOKEN:?}" "${STALE_USER_TOKEN:?}" "${OTHER_USER_TOKEN:?}" "${USER_UID:?}" "${GATEWAY_ID:?}"

ROOTFS=/src/rootfs
SOCKET=/run/octogee-stepup/grant.sock
GRANT=/run/octogee/sudo-grant.json
IDENTITY=/run/octogee/builder-identity.json

pacman -Syu --noconfirm --needed --disable-sandbox sudo python >/dev/null
useradd -m -u 1000 octo
useradd -r -M polkitd
install -m 0644 "$ROOTFS/etc/pam.d/sudo" /etc/pam.d/sudo
install -m 0440 "$ROOTFS/etc/sudoers.d/octo-desktop" /etc/sudoers.d/octo-desktop
install -m 0755 "$ROOTFS/usr/local/bin/octo-pam-stepup" /usr/local/bin/octo-pam-stepup
visudo -cf /etc/sudoers.d/octo-desktop >/dev/null

api_address="$(getent ahostsv4 host.docker.internal | awk 'NR == 1 { print $1 }')"
identity() {
  printf '{"octogeeApiUrl":"http://%s:%s","gatewayId":"%s","ownerUid":"%s"}\n' "$api_address" "$API_PORT" "$GATEWAY_ID" "$1"
}
install -d -m 0755 /run/octogee /run/octogee-stepup
identity "$USER_UID" > "$IDENTITY"
# What octo-stepup-grant.socket does: hand the service a listening socket as fd 3.
python3 - "$SOCKET" /usr/local/bin/octo-pam-stepup <<'ACTIVATE' &
import os, socket, sys
listener = socket.socket(socket.AF_UNIX)
listener.bind(sys.argv[1])
os.chmod(sys.argv[1], 0o666)
listener.listen(16)
if listener.fileno() != 3:
    os.dup2(listener.fileno(), 3)
os.set_inheritable(3, True)
os.environ.update(LISTEN_FDS="1", LISTEN_PID=str(os.getpid()))
os.execv(sys.argv[2], [sys.argv[2], "--serve-grant"])
ACTIVATE
for _ in $(seq 1 50); do [ -S "$SOCKET" ] && break; sleep 0.1; done

report() { printf '%s\t%s\n' "$1" "$2"; }
sudo_state() { if runuser -u octo -- sudo -n true >/dev/null 2>&1; then echo allowed; else echo refused; fi; }
# gateway-edge runs as octo, like every container on the VM.
ask() {
  runuser -u octo -- python3 -c '
import socket, sys
with socket.socket(socket.AF_UNIX) as conn:
    conn.settimeout(15)
    conn.connect(sys.argv[1])
    conn.sendall(sys.argv[2].encode() + b"\n")
    print(conn.makefile().readline().strip())
' "$SOCKET" "$1"
}
answer_kind() { python3 -c '
import json, sys
answer = json.loads(sys.argv[1])
print(answer.get("error") or ("granted" if answer.get("grantedUntil", 0) > 0 else "none"))
' "$1"; }

report before "$(sudo_state)"
report refusal-message "$(runuser -u octo -- sudo -n true 2>&1 | grep -c "needs the approval of this VM's user" || true)"

report stale-sign-in "$(answer_kind "$(ask "AUTHORIZE $STALE_USER_TOKEN")")"
report after-stale-sign-in "$(sudo_state)"

report other-user "$(answer_kind "$(ask "AUTHORIZE $OTHER_USER_TOKEN")")"
report after-other-user "$(sudo_state)"

report fresh-sign-in "$(answer_kind "$(ask "AUTHORIZE $FRESH_USER_TOKEN")")"
report after-fresh-sign-in "$(sudo_state)"
report sudo-runs-as "$(runuser -u octo -- sudo -n id -u 2>/dev/null || true)"
report polkit-check "$(runuser -u polkitd -- /usr/local/bin/octo-pam-stepup --polkit-check && echo allowed || echo refused)"
report status "$(answer_kind "$(ask STATUS)")"
report grant-file "$(stat -c '%U:%a' "$GRANT")"
report token-in-grant-file "$(grep -c -F "$FRESH_USER_TOKEN" "$GRANT" || true)"
report octo-reads-grant "$(runuser -u octo -- cat "$GRANT" >/dev/null 2>&1 && echo allowed || echo refused)"
report octo-writes-grant "$(runuser -u octo -- sh -c "echo '{}' > $GRANT" 2>/dev/null && echo allowed || echo refused)"

python3 - "$GRANT" <<'PY'
import json, sys, time
grant = json.load(open(sys.argv[1]))
grant["expiresAt"] = int(time.time()) - 1
json.dump(grant, open(sys.argv[1], "w"))
PY
report after-grant-ends "$(sudo_state)"
report polkit-check-after-grant-ends "$(runuser -u polkitd -- /usr/local/bin/octo-pam-stepup --polkit-check && echo allowed || echo refused)"

report second-sign-in "$(answer_kind "$(ask "AUTHORIZE $FRESH_USER_TOKEN")")"
report after-second-sign-in "$(sudo_state)"
identity someone-else > "$IDENTITY"
report after-vm-changes-user "$(sudo_state)"

identity "$USER_UID" > "$IDENTITY"
rm -f "$GRANT"
printf 'true\n' > /run/octogee/allow-passwordless-sudo
report passwordless "$(sudo_state)"
