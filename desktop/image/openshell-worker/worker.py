"""TEST only. Validate a dedicated state volume and a versioned mTLS bundle."""

import argparse
import base64
from datetime import datetime, timezone
import errno
import fcntl
import hashlib
import http.client
from ipaddress import ip_address, ip_network
import json
import os
from pathlib import Path
import re
import socket
import ssl
import stat
import sys
import time
import uuid

from cryptography import x509
from cryptography.hazmat.primitives import serialization
from cryptography.x509.oid import ExtendedKeyUsageOID

# No release gateway has qualified. Never take a binary or digest from metadata.
RUNTIME = Path("/usr/lib/openshell-worker/openshell-workspaces")
QUALIFIED_SHA256 = None
STATE = Path("/srv/openshell")
UID = 59243
API = "secretmanager.googleapis.com"


def require(condition):
    if not condition:
        raise ValueError("worker prerequisite failed")


def identity(project, worker, realm):
    require(re.fullmatch(r"[a-z][a-z0-9-]{0,24}-test", project))
    require(re.fullmatch(r"[a-z]([a-z0-9-]{0,18}[a-z0-9])?", worker))
    require(re.fullmatch(r"[a-z]([a-z0-9-]{0,61}[a-z0-9])?", realm))
    return dict(project=project, worker=worker, realm=realm)


def metadata(get):
    def attr(key):
        return get("instance/attributes/octogee-" + key)

    project = get("project/project-id")
    worker = attr("worker-id")
    vm = identity(project, worker, attr("worker-realm"))
    require(get("instance/name") == f"openshell-test-{worker}")
    require(
        get("instance/service-accounts/default/email")
        == f"os-test-{worker}@{project}.iam.gserviceaccount.com"
    )
    require(attr("worker-mode") == "workspace-only" and attr("state-device") == "openshell-state")
    address = ip_address(get("instance/network-interfaces/0/ip"))
    subnet = ip_network("10.128.0.0/20")
    require(subnet[2] <= address <= subnet[-3])
    number = get("project/numeric-project-id")
    require(re.fullmatch("[1-9][0-9]*", number))
    resource = attr("bootstrap-version")
    prefix = f"projects/{project}/secrets/openshell-test-{worker}-bootstrap/versions/"
    require(resource.startswith(prefix) and re.fullmatch("[1-9][0-9]*", resource[len(prefix) :]))
    return dict(**vm, address=str(address), resource=resource, projectNumber=number)


def payload(reply, vm):
    expected = vm["resource"].replace("/" + vm["project"] + "/", "/" + vm["projectNumber"] + "/", 1)
    require(reply["name"] in (expected, vm["resource"]))
    return json.loads(base64.b64decode(reply["payload"]["data"], validate=True))


def certificate(value, ca):
    cert = x509.load_pem_x509_certificate(value.encode("ascii"))
    # Do not validate one certificate and then hand a larger trust set to TLS.
    require(value.strip() == cert.public_bytes(serialization.Encoding.PEM).decode().strip())
    require(cert.extensions.get_extension_for_class(x509.BasicConstraints).value.ca == ca)
    require(cert.not_valid_before_utc <= datetime.now(timezone.utc) < cert.not_valid_after_utc)
    if ca:
        cert.verify_directly_issued_by(cert)
    return cert


def validate(vm, disk, bundle):
    require(
        set(bundle)
        == {
            "project",
            "worker",
            "realm",
            "stateUUID",
            "address",
            "serverCA",
            "clientCA",
            "controllerSHA256",
            "serverCert",
            "serverKey",
        }
    )
    for key in ("project", "worker", "realm"):
        require(bundle[key] == disk[key] == vm[key])
    require(bundle["stateUUID"] == disk["stateUUID"] and bundle["address"] == vm["address"])
    require(re.fullmatch(r"[0-9a-f]{64}", bundle["controllerSHA256"]))
    ca = certificate(bundle["serverCA"], True)
    clients = certificate(bundle["clientCA"], True)
    require(clients.public_key() != ca.public_key())
    server = certificate(bundle["serverCert"], False)
    require(server.public_key() not in (ca.public_key(), clients.public_key()))
    server.verify_directly_issued_by(ca)
    san = server.extensions.get_extension_for_class(x509.SubjectAlternativeName).value
    require(list(san) == [x509.IPAddress(ip_address(vm["address"]))])
    eku = server.extensions.get_extension_for_class(x509.ExtendedKeyUsage).value
    require(list(eku) == [ExtendedKeyUsageOID.SERVER_AUTH])
    key = serialization.load_pem_private_key(bundle["serverKey"].encode("ascii"), password=None)
    require(key.public_key() == server.public_key())


def check_mount(mount, root, writable):
    # The VFS mount and the underlying ext4 superblock can go read-only independently.
    fs = mount.index("-") + 1
    require(mount[3] == root and mount[fs] == "ext4")
    flags = set(mount[5].split(","))
    super_flags = set(mount[fs + 2].split(","))
    require({"nodev", "nosuid", "noexec"} <= flags)
    require("rw" in super_flags and "ro" not in super_flags)
    require(("rw" in flags) != ("ro" in flags))
    if writable:
        require("rw" in flags)


def state_device(path, state_uuid, *, serving=False):
    require(str(uuid.UUID(state_uuid)) == state_uuid)
    device = Path("/dev/disk/by-id/google-openshell-state").stat()
    fs = path.stat()
    require(stat.S_ISBLK(device.st_mode) and device.st_rdev == fs.st_dev)
    require((Path("/dev/disk/by-uuid") / state_uuid).stat().st_rdev == fs.st_dev)
    require(fs.st_uid == 0 and fs.st_mode & 0o022 == 0 and fs.st_dev != path.parent.stat().st_dev)
    mounts = [line.split() for line in Path("/proc/self/mountinfo").read_text().splitlines()]
    anchors = [m for m in mounts if m[4] == str(path)]
    children = [m for m in mounts if m[4].startswith(str(path) + "/")]
    require(len(anchors) == 1)
    anchor = anchors[0]
    # ProtectSystem=strict can make the anchor read-only. Only the service's
    # ReadWritePaths bind of this exact data directory may override it.
    check_mount(anchor, "/", writable=not children)
    if children:
        require(serving and len(children) == 1)
        child = children[0]
        require(child[4] == str(path / "data") and child[1] == anchor[0] and child[2] == anchor[2])
        check_mount(child, "/data", writable=True)


def initialize(path, binding, uid):
    # Only a separately formatted, operator-mounted ext4 volume. Never erase,
    # repair or adopt existing state, including an interrupted initialization.
    for entry in path.iterdir():
        require(entry.name == "lost+found" and stat.S_ISDIR(entry.lstat().st_mode))
        require(not any(entry.iterdir()))
    data = path / "data"
    data.mkdir(mode=0o700)
    os.chown(data, uid, -1)
    with (path / "identity.json").open("x") as f:
        json.dump(binding, f)
        os.fchmod(f.fileno(), 0o444)
        f.flush()
        os.fsync(f.fileno())


def request(conn, path, headers, gce=False):
    try:
        conn.request("GET", path, headers=headers)
        response = conn.getresponse()
        if response.status in (403, 408, 429) or response.status >= 500:
            raise ConnectionError("temporarily unavailable")
        require(response.status == 200 and (not gce or response.getheader("Metadata-Flavor") == "Google"))
        length = response.getheader("Content-Length")
        if length is not None:
            require(re.fullmatch(r"[0-9]{1,6}", length) and 0 < int(length) <= 131072)
            require(response.getheader("Transfer-Encoding") is None)
        try:
            data = response.read(131073)
        except http.client.IncompleteRead:
            raise ConnectionError("incomplete response") from None
        if length is not None and len(data) < int(length):
            raise ConnectionError("incomplete response")
        require(0 < len(data) <= 131072)
        return data.decode()
    finally:
        conn.close()


def gce(path):
    return request(
        http.client.HTTPConnection("169.254.169.254", timeout=3),
        "/computeMetadata/v1/" + path,
        {"Metadata-Flavor": "Google"},
        True,
    )


def retry(operation):
    # First boot can precede route setup and Secret Manager IAM propagation.
    # Allow just over seven minutes of backoff, with each request time-limited.
    delays = (1, 2, 4, 8, 16) + (30,) * 13
    for attempt in range(len(delays) + 1):
        try:
            return operation(attempt)
        except ssl.SSLError:
            raise
        except OSError as exc:
            transient = isinstance(exc, (TimeoutError, ConnectionError)) or exc.errno in (
                errno.ENETUNREACH,
                errno.ENETDOWN,
                errno.EHOSTUNREACH,
                errno.EADDRNOTAVAIL,
            )
            if not transient or attempt == len(delays):
                raise
            time.sleep(delays[attempt])


def fetch(vm):
    # Connect to a restricted VIP directly, preserving the API hostname for
    # TLS and HTTP. No redirects, proxy environment or public DNS fallback.
    def access(attempt):
        token = json.loads(gce("instance/service-accounts/default/token"))
        require(token["token_type"] == "Bearer" and token["access_token"])
        tls = ssl.create_default_context()
        conn = http.client.HTTPSConnection(API, context=tls, timeout=4)
        with socket.create_connection((f"199.36.153.{4 + attempt % 4}", 443), timeout=4) as tcp:
            conn.sock = tls.wrap_socket(tcp, server_hostname=API)
            value = request(
                conn,
                "/v1/" + vm["resource"] + ":access",
                {"Authorization": "Bearer " + token["access_token"]},
            )
        return payload(json.loads(value), vm)

    return retry(access)


def serve():
    require(QUALIFIED_SHA256)
    with RUNTIME.open("rb") as runtime:
        require(hashlib.file_digest(runtime, "sha256").hexdigest() == QUALIFIED_SHA256)
    require(os.getuid() == UID)
    vm = retry(lambda _: metadata(gce))
    marker = STATE / "identity.json"
    require(
        marker.lstat().st_uid == 0
        and stat.S_ISREG(marker.lstat().st_mode)
        and marker.stat().st_mode & 0o222 == 0
    )
    disk = json.loads(marker.read_text())
    state_device(STATE, disk["stateUUID"], serving=True)
    data = STATE / "data"
    require(
        stat.S_ISDIR(data.lstat().st_mode)
        and data.stat().st_uid == UID
        and data.stat().st_dev == STATE.stat().st_dev
        and data.stat().st_mode & 0o077 == 0
    )
    require(all(vm[k] == disk[k] for k in ("project", "worker", "realm")))
    bundle = fetch(vm)
    validate(vm, disk, bundle)
    require(vm == retry(lambda _: metadata(gce)))
    # The volume may have gone read-only during a prolonged IAM retry.
    state_device(STATE, disk["stateUUID"], serving=True)
    # Runtime interface reserved for a reviewed, allowlisted upstream build.
    # Keep credentials out of argv, inherited environment and persistent files.
    fd = os.memfd_create("bootstrap", os.MFD_ALLOW_SEALING)
    raw = json.dumps(bundle).encode()
    require(os.write(fd, raw) == len(raw))
    fcntl.fcntl(
        fd,
        fcntl.F_ADD_SEALS,
        fcntl.F_SEAL_WRITE | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_SEAL,
    )
    os.lseek(fd, 0, os.SEEK_SET)
    os.set_inheritable(fd, True)
    os.execve(
        RUNTIME,
        [str(RUNTIME), "--bootstrap-fd", str(fd), "--listen", vm["address"] + ":17670", "--state", str(data)],
        {},
    )


def main():
    if sys.argv[1:] == ["serve"]:
        serve()
        return
    parser = argparse.ArgumentParser()
    parser.add_argument("action", choices=["bind-state"])
    for name in ("project", "worker", "realm", "uuid"):
        parser.add_argument("--" + name, required=True)
    args = parser.parse_args()
    require(os.getuid() == 0)
    binding = identity(args.project, args.worker, args.realm)
    state_device(STATE, args.uuid)
    initialize(STATE, dict(**binding, stateUUID=args.uuid), UID)


if __name__ == "__main__":
    try:
        main()
    except Exception:
        # Exceptions can contain metadata, token or PEM input. Never log them.
        sys.exit("OpenShell TEST worker prerequisites failed. Listener disabled.")
