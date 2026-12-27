"""TEST only. Validate a dedicated state volume and a versioned mTLS bundle."""

import argparse
import base64
from contextlib import ExitStack, contextmanager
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
import runpy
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
RUNTIME = Path("/usr/lib/openshell-worker/runtime/entry.py")
QUALIFIED_SHA256 = "cf996d9369cc5d11cb164524a115d4320c3785cdccd1a932014aece342c56678"
STATE = Path("/srv/openshell")
MOUNTINFO = Path("/proc/self/mountinfo")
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
    prefix = f"projects/{project}/secrets/openshell-test-{worker}-bootstrap-g"
    require(resource.startswith(prefix) and re.fullmatch("[1-9][0-9]*/versions/1", resource[len(prefix) :]))
    disk_id = attr("state-disk-id")
    zone = get("instance/zone").split("/")[-1]
    require(re.fullmatch("[1-9][0-9]{0,19}", disk_id) and re.fullmatch("us-central1-[abcf]", zone))
    return dict(**vm, address=str(address), resource=resource, projectNumber=number, stateDiskID=disk_id, zone=zone)


def payload(reply, vm):
    expected = vm["resource"].replace("/" + vm["project"] + "/", "/" + vm["projectNumber"] + "/", 1)
    require(reply["name"] in (expected, vm["resource"]))
    return json.loads(base64.b64decode(reply["payload"]["data"], validate=True))


def certificate(value, ca):
    value = value.replace("\r\n", "\n")
    cert = x509.load_pem_x509_certificate(value.encode("ascii"))
    # Do not validate one certificate and then hand a larger trust set to TLS.
    require(value.strip() == cert.public_bytes(serialization.Encoding.PEM).decode().strip())
    require(cert.extensions.get_extension_for_class(x509.BasicConstraints).value.ca == ca)
    require(cert.not_valid_before_utc <= datetime.now(timezone.utc) < cert.not_valid_after_utc)
    if ca:
        cert.verify_directly_issued_by(cert)
    return cert


def validate_sentinel(name, identifier):
    require(re.fullmatch("[a-z0-9]([a-z0-9-]{0,17}[a-z0-9])?", name))
    require(name != "default" and not re.fullmatch("ocw-[a-f0-9]{15}", name))
    require(re.fullmatch("[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}", identifier))


def validate(vm, disk, bundle):
    require(
        set(bundle)
        == {
            "project",
            "worker",
            "realm",
            "stateUUID",
            "stateDiskID",
            "address",
            "serverCA",
            "clientCA",
            "controllerSHA256",
            "sentinelName",
            "sentinelId",
            "serverCert",
            "serverKey",
        }
    )
    for key in ("project", "worker", "realm", "stateDiskID"):
        require(bundle[key] == disk[key] == vm[key])
    require(bundle["stateUUID"] == disk["stateUUID"] and bundle["address"] == vm["address"])
    require(re.fullmatch(r"[0-9a-f]{64}", bundle["controllerSHA256"]))
    validate_sentinel(bundle["sentinelName"], bundle["sentinelId"])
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
    # The runtime receives the entire field, even when the PEM loader
    # would stop after the first key. Allow one unencrypted PEM only.
    pem = bundle["serverKey"].replace("\r\n", "\n").strip()
    require(re.fullmatch(
        r"-----BEGIN ((?:RSA |EC |DSA )?PRIVATE KEY)-----\n[A-Za-z0-9+/=\n]+\n-----END \1-----", pem
    ))
    key = serialization.load_pem_private_key(pem.encode("ascii"), password=None)
    require(key.public_key() == server.public_key())
    chain = (ca, clients, server)
    return max(c.not_valid_before_utc for c in chain), min(c.not_valid_after_utc for c in chain)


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


@contextmanager
def directory(path, parent=None, *, traverse=False):
    # A service account needs search permission, not a listing of the root.
    flags = getattr(os, "O_PATH", os.O_RDONLY) if traverse else os.O_RDONLY
    fd = os.open(path, flags | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent)
    try:
        yield fd
    finally:
        os.close(fd)


def mount_id(fd):
    # Device numbers alone cannot distinguish bind mounts of the same disk.
    for line in Path(f"/proc/self/fdinfo/{fd}").read_bytes().splitlines():
        if line.startswith(b"mnt_id:"):
            return int(line.split()[1])
    raise ValueError("Missing Linux mount identity")


def check_uuid(root, state_uuid):
    require(str(uuid.UUID(state_uuid)) == state_uuid)
    device = (Path("/dev/disk/by-uuid") / state_uuid).stat()
    require(stat.S_ISBLK(device.st_mode) and device.st_rdev == os.fstat(root).st_dev)


def require_no_acl(fd):
    # Named entries can override the mode bits for UID 59243, and a
    # default ACL can affect permissions on newly created children.
    names = os.listxattr(fd)
    require(not {"system.posix_acl_access", "system.posix_acl_default"}.intersection(names))


def state_device(path, root, *, serving=False):
    device = Path("/dev/disk/by-id/google-openshell-state").stat()
    fs = os.fstat(root)
    require(stat.S_ISBLK(device.st_mode) and device.st_rdev == fs.st_dev)
    require(fs.st_uid == 0 and fs.st_mode & 0o022 == 0)
    require(fs.st_dev != os.stat("..", dir_fd=root, follow_symlinks=False).st_dev)
    # The service runs as UID:GID 59243:59243. Check its applicable search
    # permission before creating anything on a previously blank volume.
    require(fs.st_mode & (0o010 if fs.st_gid == UID else 0o001))
    # flistxattr cannot operate directly on a Linux O_PATH descriptor.
    require_no_acl(f"/proc/self/fd/{root}" if serving else root)
    mounts = [line.split() for line in MOUNTINFO.read_text().splitlines()]
    # mountinfo fields use octal escapes even for literal backslashes.
    mountpoint = re.sub(r"[ \t\n\\]", lambda m: "\\%03o" % ord(m[0]), str(path))
    anchors = [m for m in mounts if m[4] == mountpoint]
    children = [m for m in mounts if m[4].startswith(mountpoint + "/")]
    require(len(anchors) == 1)
    anchor = anchors[0]
    require(int(anchor[0]) == mount_id(root))
    require(anchor[2] == f"{os.major(fs.st_dev)}:{os.minor(fs.st_dev)}")
    # ProtectSystem=strict can make the anchor read-only. Only the service's
    # ReadWritePaths bind of this exact data directory may override it.
    check_mount(anchor, "/", writable=not children)
    if children:
        require(serving and len(children) == 1)
        child = children[0]
        require(child[4] == mountpoint + "/data" and child[1] == anchor[0] and child[2] == anchor[2])
        check_mount(child, "/data", writable=True)
        return int(child[0])
    return int(anchor[0])


def checked_child(root, fd, expected_mount):
    info = os.fstat(fd)
    require(info.st_dev == os.fstat(root).st_dev and mount_id(fd) == expected_mount)
    return info


PENDING = ".identity.pending"
MARKER = "identity.json"
DATA_INODE = "user.octogee.data-inode"


rollback_ops = runpy.run_path(str(Path(__file__).with_name("rollback.py")))


COMMIT = ".identity.commit"


def check_commit(root, private, expected):
    info = checked_child(root, private, expected)
    require(info.st_uid == 0 and stat.S_IMODE(info.st_mode) in (0o700, 0o2700))
    require_no_acl(private)


def publish(root, marker, expected, data, uid):
    # Claim the mutable name, then verify the pinned inode before committing
    # from a private directory. Its fixed name permits recovery after a crash.
    os.mkdir(COMMIT, 0o700, dir_fd=root)
    with directory(COMMIT, root) as private:
        check_commit(root, private, expected)
        try:
            rollback_ops["move"](root, PENDING, private, "intent")
            try:
                require(os.path.samestat(marker, os.stat("intent", dir_fd=private, follow_symlinks=False)))
                current = checked_child(root, data, expected)
                require_no_acl(data)
                require(current.st_uid == uid and stat.S_IMODE(current.st_mode) == 0o700)
                require(not os.listdir(data))
                require(os.path.samestat(current, os.stat("data", dir_fd=root, follow_symlinks=False)))
                rollback_ops["move"](private, "intent", root, MARKER)
            except BaseException:
                if "intent" in os.listdir(private):
                    rollback_ops["move"](private, "intent", root, PENDING)
                raise
        finally:
            if not os.listdir(private):
                require(os.path.samestat(os.fstat(private), os.stat(COMMIT, dir_fd=root, follow_symlinks=False)))
                os.rmdir(COMMIT, dir_fd=root)


def undo_created(root, name, created, remove, marker):
    # Never follow or delete a substituted entry. rmdir refuses nonempty
    # data, preserving it for inspection even if another writer appeared.
    names = os.listdir(root)
    # A crash can leave either the public pending intent or its claimed
    # copy in COMMIT. Preserve the corresponding data in both cases.
    if COMMIT in names:
        return
    if name == PENDING and "data" in names:
        # Failed directory rollback must leave the binding for recovery.
        return
    if MARKER in names and os.path.samestat(marker, os.stat(MARKER, dir_fd=root, follow_symlinks=False)):
        # The exclusive rename committed even if interrupted before
        # ExitStack was disarmed. Preserve the published directory.
        return
    require(rollback_ops["discard"](root, name, created, remove))


def initialize(path, binding, uid):
    # Binding is a single-threaded bootstrap operation.
    previous = os.umask(0o077)
    try:
        bind_volume(path, binding, uid)
    finally:
        os.umask(previous)


def bind_volume(path, binding, uid):
    # Pin the mounted directory before checking it. No subsequent operation
    # may resolve the mount path again, even if the volume is detached.
    with directory(path) as root, ExitStack() as pins, ExitStack() as rollback:
        fcntl.flock(root, fcntl.LOCK_EX | fcntl.LOCK_NB)
        expected = state_device(path, root)
        check_uuid(root, binding["stateUUID"])
        names = set(os.listdir(root))
        require(names <= {"lost+found", PENDING, "data", COMMIT})
        source_dir, intent = root, PENDING
        if COMMIT in names:
            private = pins.enter_context(directory(COMMIT, root))
            check_commit(root, private, expected)
            contents = os.listdir(private)
            if "data" not in names:
                require(PENDING in names and contents in ([], ["data"]))
            elif contents:
                require(contents == ["intent"] and PENDING not in names)
                source_dir, intent = private, "intent"
        require("data" not in names or PENDING in names or source_dir != root)
        if "lost+found" in names:
            with directory("lost+found", root) as recovered:
                checked_child(root, recovered, expected)
                require(not os.listdir(recovered))

        # Sync a complete immutable intent before creating data. After
        # process death, only this exact binding can resume preparation.
        raw = json.dumps(binding, sort_keys=True).encode()
        require(len(raw) <= 4096)
        if PENDING in names or source_dir != root:
            require(stat.S_ISREG(os.stat(intent, dir_fd=source_dir, follow_symlinks=False).st_mode))
            fd = os.open(intent, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=source_dir)
            pins.callback(os.close, fd)
            with os.fdopen(fd, "rb", closefd=False) as f:
                marker = checked_child(root, fd, expected)
                require(stat.S_ISREG(marker.st_mode) and marker.st_uid == 0 and marker.st_nlink == 1)
                require(stat.S_IMODE(marker.st_mode) == 0o444)
                require_no_acl(fd)
                require(f.read(4097) == raw)
                os.fsync(fd)
            if COMMIT in names and "data" in names:
                if source_dir != root:
                    rollback_ops["move"](private, intent, root, PENDING)
                require(os.path.samestat(os.fstat(private), os.stat(COMMIT, dir_fd=root, follow_symlinks=False)))
                os.rmdir(COMMIT, dir_fd=root)
        else:
            # Linux drops an unlinked intent on process death, even mid-write.
            # Darwin offline tests use an exclusive scratch name instead.
            with ExitStack() as scratch:
                if sys.platform == "darwin":
                    source = ".intent-" + os.urandom(16).hex()
                    fd = os.open(source, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600, dir_fd=root)
                    scratch.callback(os.unlink, source, dir_fd=root)
                else:
                    fd = os.open(".", os.O_TMPFILE | os.O_WRONLY, 0o600, dir_fd=root)
                    source = f"/proc/self/fd/{fd}"
                pins.callback(os.close, fd)
                f = scratch.enter_context(os.fdopen(fd, "w", closefd=False))
                marker = checked_child(root, fd, expected)
                require_no_acl(fd)
                json.dump(binding, f, sort_keys=True)
                f.flush()
                os.fchmod(fd, 0o444)
                os.fsync(fd)
                os.link(source, PENDING, src_dir_fd=root, dst_dir_fd=root, follow_symlinks=True)
                rollback.callback(undo_created, root, PENDING, marker, os.unlink, marker)
        os.fsync(root)
        try:
            previous_inode = os.getxattr(fd, DATA_INODE)
        except OSError as exc:
            if exc.errno != errno.ENODATA:
                raise
            previous_inode = None
        if "data" not in names:
            require(previous_inode is None)
            # Keep a crash-recoverable, root-only staging directory. Pin
            # the child before exposing it at the public name.
            if COMMIT not in names:
                os.mkdir(COMMIT, 0o700, dir_fd=root)
                private = pins.enter_context(directory(COMMIT, root))
                check_commit(root, private, expected)
                contents = []
            if not contents:
                os.mkdir("data", 0o700, dir_fd=private)
            staged = pins.enter_context(directory("data", private))
            check_commit(root, staged, expected)
            require(not os.listdir(staged))
            created = os.fstat(staged)
            rollback_ops["move"](private, "data", root, "data")
            # A resumed intent may acquire a durable inode pin even if
            # fsync fails. Keep its matching directory through retries.
            if PENDING not in names:
                rollback.callback(undo_created, root, "data", created, os.rmdir, marker)
            require(os.path.samestat(os.fstat(private), os.stat(COMMIT, dir_fd=root, follow_symlinks=False)))
            os.rmdir(COMMIT, dir_fd=root)
        data = pins.enter_context(directory("data", root))
        info = checked_child(root, data, expected)
        require_no_acl(data)
        require(info.st_uid in (0, uid) and not os.listdir(data))
        inode = str(info.st_ino).encode("ascii")
        require(previous_inode is None or previous_inode == inode)
        if "data" in names:
            # An interrupted mkdir on a setgid volume inherits this bit
            # before the binder has a chance to normalize permissions.
            if info.st_uid == 0 and stat.S_IMODE(info.st_mode) == 0o2700:
                os.fchmod(data, 0o700)
            else:
                require(stat.S_IMODE(info.st_mode) == 0o700)
        else:
            require(os.path.samestat(info, created))
            os.fchmod(data, 0o700)
        if "data" not in names or info.st_uid != uid:
            os.fchown(data, uid, -1)
        os.fsync(data)
        require(not os.listdir(data))
        os.fsync(root)
        require(os.path.samestat(info, os.stat("data", dir_fd=root, follow_symlinks=False)))
        require(os.path.samestat(marker, os.stat(PENDING, dir_fd=root, follow_symlinks=False)))
        # Once a pin may exist, retain both entries for recovery. Unlinking
        # either first creates a crash window with an unusable binding.
        rollback.pop_all()
        try:
            os.setxattr(fd, DATA_INODE, inode, os.XATTR_CREATE)
        except FileExistsError:
            require(os.getxattr(fd, DATA_INODE) == inode)
        os.fsync(fd)
        publish(root, marker, expected, data, uid)
        require(os.path.samestat(info, os.stat("data", dir_fd=root, follow_symlinks=False)))
        os.fsync(root)


def read_identity(root, data):
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    fd = os.open(MARKER, flags, dir_fd=root)
    with os.fdopen(fd, "rb") as marker:
        info = checked_child(root, fd, mount_id(root))
        require(stat.S_ISREG(info.st_mode) and info.st_uid == 0 and not info.st_mode & 0o222)
        require(info.st_nlink == 1 and info.st_size <= 4096)
        require_no_acl(fd)
        require(os.getxattr(fd, DATA_INODE) == str(os.fstat(data).st_ino).encode("ascii"))
        return json.load(marker)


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
        except OSError as exc:
            if isinstance(exc, ssl.SSLError) and not isinstance(exc, ssl.SSLEOFError):
                raise
            transient = isinstance(exc, (TimeoutError, ConnectionError, ssl.SSLEOFError)) or exc.errno in (
                errno.ENETUNREACH,
                errno.ENETDOWN,
                errno.EHOSTUNREACH,
                errno.EADDRNOTAVAIL,
            )
            if not transient or attempt == len(delays):
                raise
            time.sleep(delays[attempt])


def google_get(host, path):
    # Connect to a restricted VIP directly, preserving the API hostname for
    # TLS and HTTP. No redirects, proxy environment or public DNS fallback.
    def access(attempt):
        token = json.loads(gce("instance/service-accounts/default/token"))
        require(token["token_type"] == "Bearer" and token["access_token"])
        tls = ssl.create_default_context()
        tls.minimum_version = ssl.TLSVersion.TLSv1_2
        conn = http.client.HTTPSConnection(host, context=tls, timeout=4)
        with socket.create_connection((f"199.36.153.{4 + attempt % 4}", 443), timeout=4) as tcp:
            conn.sock = tls.wrap_socket(tcp, server_hostname=host)
            value = request(
                conn,
                path,
                {"Authorization": "Bearer " + token["access_token"]},
            )
        return json.loads(value)

    return retry(access)


def fetch(vm):
    return payload(google_get(API, "/v1/" + vm["resource"] + ":access"), vm)


def check_attachment(vm):
    # A clone can copy both the UUID and the marker. Compare the live GCE
    # identity and sole attachment before opening data and after IAM retries.
    zone = f"/projects/{vm['project']}/zones/{vm['zone']}"
    instance = "openshell-test-" + vm["worker"]
    disk = google_get("compute.googleapis.com", f"/compute/v1{zone}/disks/{instance}-state?fields=id,users")
    require(disk["id"] == vm["stateDiskID"] and len(disk["users"]) == 1)
    require(disk["users"][0].endswith(f"{zone}/instances/{instance}"))
    actual = google_get("compute.googleapis.com", f"/compute/v1{zone}/instances/{instance}?fields=id,disks")
    require(actual["id"] == retry(lambda _: gce("instance/id")))
    state = [d for d in actual["disks"] if not d["boot"]]
    require(len(state) == 1 and state[0]["deviceName"] == "openshell-state")
    require(state[0]["source"].endswith(f"{zone}/disks/{instance}-state") and state[0]["mode"] == "READ_WRITE")


@contextmanager
def qualified_entry():
    require(QUALIFIED_SHA256)
    with RUNTIME.open("rb") as runtime:
        require(runtime.fileno() > 2)
        require(hashlib.file_digest(runtime, "sha256").hexdigest() == QUALIFIED_SHA256)
        runtime.seek(0)
        yield runtime


def serve():
    with qualified_entry() as runtime:
        bootstrap(runtime)


def check_private_data(root, data, expected):
    info = checked_child(root, data, expected)
    require(info.st_uid == UID and stat.S_IMODE(info.st_mode) == 0o700)
    require_no_acl(data)


def bootstrap(runtime):
    require(os.getuid() == UID)
    vm = retry(lambda _: metadata(gce))
    check_attachment(vm)
    with directory(STATE, traverse=True) as root:
        expected = state_device(STATE, root, serving=True)
        with directory("data", root) as data:
            disk = read_identity(root, data)
            check_uuid(root, disk["stateUUID"])
            require(all(vm[k] == disk[k] for k in ("project", "worker", "realm", "stateDiskID")))
            check_private_data(root, data, expected)
            bundle = fetch(vm)
            validate(vm, disk, bundle)
            require(vm == retry(lambda _: metadata(gce)))
            check_attachment(vm)
            # The volume may have gone read-only during a prolonged IAM retry.
            require(state_device(STATE, root, serving=True) == expected)
            check_uuid(root, disk["stateUUID"])
            check_private_data(root, data, expected)
            runtime.seek(0)
            require(hashlib.file_digest(runtime, "sha256").hexdigest() == QUALIFIED_SHA256)
            validate(vm, disk, bundle)
            launch(runtime.fileno(), vm, bundle, data)


def launch(runtime_fd, vm, bundle, data):
    # Execute the verified entry descriptor with isolated Python. Do not
    # resolve the script by its original name after the final digest check.
    # Keep credentials out of argv, inherited environment and persistent files.
    fd = os.memfd_create("bootstrap", os.MFD_ALLOW_SEALING)
    try:
        raw = json.dumps(bundle).encode()
        with memoryview(raw) as view:
            written = 0
            while written < len(view):
                try:
                    count = os.write(fd, view[written:])
                except InterruptedError:
                    continue
                require(0 < count <= len(view) - written)
                written += count
        fcntl.fcntl(
            fd,
            fcntl.F_ADD_SEALS,
            fcntl.F_SEAL_WRITE | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_SEAL,
        )
        os.lseek(fd, 0, os.SEEK_SET)
        os.set_inheritable(fd, True)
        os.set_inheritable(data, True)
        os.set_inheritable(runtime_fd, True)
        os.execve(
            "/usr/bin/python3",
            [
                "/usr/bin/python3", "-IBS", f"/proc/self/fd/{runtime_fd}",
                "--bootstrap-fd", str(fd), "--listen", vm["address"] + ":17670",
                "--state", f"/proc/self/fd/{data}",
            ],
            {},
        )
    except BaseException:
        os.close(fd)
        raise


def main():
    if sys.argv[1:] == ["serve"]:
        serve()
        return
    if sys.argv[1:2] == ["initialize"]:
        require(os.getuid() == os.geteuid() == UID and os.getgid() == os.getegid() == UID)
        with qualified_entry() as runtime:
            fd = runtime.fileno()
            os.set_inheritable(fd, True)
            os.execve("/usr/bin/python3", ["/usr/bin/python3", "-IBS", f"/proc/self/fd/{fd}", *sys.argv[1:]], {})
        return
    parser = argparse.ArgumentParser()
    parser.add_argument("action", choices=["bind-state"])
    for name in ("project", "worker", "realm", "uuid", "disk-id"):
        parser.add_argument("--" + name, required=True)
    args = parser.parse_args()
    require(os.getuid() == 0)
    binding = identity(args.project, args.worker, args.realm)
    require(re.fullmatch("[1-9][0-9]{0,19}", args.disk_id))
    initialize(STATE, dict(**binding, stateUUID=args.uuid, stateDiskID=args.disk_id), UID)


if __name__ == "__main__":
    try:
        main()
    except Exception:
        # Exceptions can contain metadata, token or PEM input. Never log them.
        sys.exit("OpenShell TEST worker prerequisites failed. Listener disabled.")
