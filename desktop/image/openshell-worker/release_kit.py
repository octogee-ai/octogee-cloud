"""Offline TEST-only package comparison and route credential preparation."""
import argparse
import datetime as dt
import hashlib
from ipaddress import IPv4Address, IPv4Network
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile
import uuid

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import ExtendedKeyUsageOID as EKU, NameOID

HERE = Path(__file__).resolve().parent
if __name__ == "__main__":
    if not sys.flags.isolated or not sys.flags.dont_write_bytecode:
        sys.exit("Use isolated Python with -IB.")
    sys.path.insert(0, str(HERE))

import package_runtime
import runtime_entry
import stage_image
import worker


def encode(value):
    return (json.dumps(value, sort_keys=True, separators=(",", ":")) + "\n").encode()


def record(raw):
    def unique(pairs):
        result = dict(pairs)
        worker.require(len(result) == len(pairs))
        return result
    data = json.loads(raw, object_pairs_hook=unique)
    worker.require(isinstance(data, dict))
    return data


def material(runtime):
    worker.require(runtime.resolve(strict=True) == runtime)
    payload = runtime_entry.digest(runtime, os.getuid())
    entry = runtime / "entry.py"
    worker.require(stat.S_IMODE(entry.lstat().st_mode) == 0o644)
    expected = (HERE / "runtime_entry.py").read_bytes() + f"\nstart('{payload}')\n".encode()
    worker.require(entry.read_bytes() == expected)
    for module in ("worker_runtime.py", "workspace_runtime.py", "workspace_driver.py"):
        worker.require((runtime / module).read_bytes() == (HERE / "qualification" / module).read_bytes())
    worker.require(stat.S_IMODE((runtime / "openshell-gateway").lstat().st_mode) == 0o755)
    recipe = ("worker.py", "rollback.py", "openshell-worker.service", "srv-openshell.mount",
              "stage_image.py", "stage-image.sh", "package_runtime.py", "runtime-requirements.txt",
              "qualification/proto.sha256")
    return dict(entrySHA256=hashlib.sha256(expected).hexdigest(), payloadSHA256=payload,
                recipe={name: hashlib.sha256((HERE / name).read_bytes()).hexdigest() for name in recipe})


def compare(first, second):
    worker.require(not first.samefile(second))
    manifest = material(first)
    worker.require(material(second) == manifest)
    return manifest


def verify_release(runtime, expected):
    worker.require(hashlib.sha256(encode(material(runtime))).hexdigest() == expected)


def review_request(manifest, revision, toolchain):
    # The attested record binds these historical package inputs separately
    # from the Cloud merge that reproduced them.
    worker.require(re.fullmatch("[0-9a-f]{40}", revision))
    worker.require(re.fullmatch("[0-9a-f]{64}", toolchain))
    return encode(dict(scope="octogee/openshell/test/workspace-entry-review/v1",
                       sourceRevision=revision, packagingImageSHA256=toolchain,
                       gatewayArchiveSHA256=package_runtime.GATEWAY,
                       manifestSHA256=hashlib.sha256(encode(manifest)).hexdigest(),
                       manifest=manifest))


def evidence(path):
    # Read a bounded snapshot from a single descriptor. Only the trusted
    # verifier host supplies the root, separately from the downloaded bundle.
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        info = os.fstat(fd)
        worker.require(stat.S_ISREG(info.st_mode) and 0 < info.st_size <= (8 << 20))
        with os.fdopen(fd, "rb", closefd=False) as stream:
            content = stream.read(info.st_size + 1)
        worker.require(len(content) == info.st_size)
        return content
    finally:
        os.close(fd)


def verify_review(runtime, revision, toolchain, build, roots, bundle):
    verify_provenance(material(runtime), revision, toolchain, build, roots, bundle)


def verify_provenance(manifest, revision, toolchain, build, roots, bundle):
    """Verify the reconstructed record against one reviewed Cloud main build."""
    worker.require(re.fullmatch("[0-9a-f]{40}", build))
    request = review_request(manifest, revision, toolchain)
    trust = evidence(roots)
    proof = evidence(bundle)
    worker.require(trust != proof)
    repo = "octogee-ai/octogee-cloud"
    identity = f"https://github.com/{repo}/.github/workflows/openshell-package.yml@refs/heads/main"
    with tempfile.TemporaryDirectory() as folder:
        root = Path(folder).resolve()
        subject, trusted, attestation = (root / name for name in ("request.json", "roots.jsonl", "bundle.jsonl"))
        subject.write_bytes(request)
        trusted.write_bytes(trust)
        attestation.write_bytes(proof)
        # gh verifies Sigstore provenance offline. No GitHub login or network
        # credentials are inherited. The build SHA is distinct from the source
        # revision of the historical workspace recipe inside the record.
        result = subprocess.run([
            "gh", "attestation", "verify", subject, "--repo", repo,
            "--cert-identity", identity, "--source-ref", "refs/heads/main",
            "--source-digest", build, "--predicate-type", "https://slsa.dev/provenance/v1",
            "--format=json",
            "--deny-self-hosted-runners", "--custom-trusted-root", trusted, "--bundle", attestation,
        ], cwd=root, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            timeout=45, env={"PATH": os.environ["PATH"], "HOME": str(root), "GH_HOST": "github.com",
                             "GH_NO_UPDATE_NOTIFIER": "1", "GH_PROMPT_DISABLED": "1"})
        worker.require(result.returncode == 0)
        # Offline name checks alone cannot detect repository recreation.
        # Use verified certificate fields, never workflow-authored predicates.
        verified = json.loads(result.stdout)
        worker.require(isinstance(verified, list))
        expected = dict(sourceRepositoryIdentifier="1449543405", sourceRepositoryOwnerIdentifier="268220204",
                        buildTrigger="push", buildSignerDigest=build)
        certificates = (item["verificationResult"]["signature"]["certificate"] for item in verified)
        worker.require(any(all(cert.get(k) == value for k, value in expected.items()) for cert in certificates))
    return request


def launcher_change(manifest, *, reverse=False):
    """Hash the exact proposed change, or undo it in memory during stage verification."""
    launcher = (HERE / "worker.py").read_bytes()
    worker.require(hashlib.sha256(launcher).hexdigest() == manifest["recipe"]["worker.py"])
    before = "QUALIFIED_SHA256 = None"
    after = f'QUALIFIED_SHA256 = "{manifest["entrySHA256"]}"'
    if reverse:
        before, after = after, before
    lines = launcher.splitlines(keepends=True)
    index, = (i for i, line in enumerate(lines) if line.startswith(b"QUALIFIED_SHA256"))
    ending = lines[index].removeprefix(before.encode())
    worker.require(ending in (b"\n", b"\r\n"))
    lines[index] = after.encode() + ending
    changed = b"".join(lines)
    recipe = manifest["recipe"] | {"worker.py": hashlib.sha256(changed).hexdigest()}
    return manifest | {"recipe": recipe}, f"-{before}{ending.decode()}+{after}{ending.decode()}"


def propose_pin(manifest, revision, toolchain, build, roots, bundle):
    """Produce review material only. The separately approved final digest stays external."""
    request = verify_provenance(manifest, revision, toolchain, build, roots, bundle)
    proposed, change = launcher_change(manifest)
    return dict(scope="octogee/openshell/test/pin-proposal/v1",
                cloudBuildSHA=build, requestSHA256=hashlib.sha256(request).hexdigest(),
                change=change, proposedManifest=proposed,
                proposedManifestSHA256=hashlib.sha256(encode(proposed)).hexdigest())


def verify_account(root):
    """Check the offline Debian identity without executing guest NSS or logging records."""
    name = b"openshell-worker"
    number = str(worker.UID).encode("ascii")

    def records(file, fields):
        flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
        with stage_image.descriptor(root / "etc" / file, flags, dir_fd=None) as fd:
            info = os.fstat(fd)
            worker.require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and
                           info.st_uid == os.geteuid() and not info.st_mode & 0o022)
            if file == "shadow":
                worker.require(not info.st_mode & 0o007 and
                               not (info.st_gid == worker.UID and info.st_mode & stat.S_IRGRP))
                if sys.platform == "linux":
                    worker.require("system.posix_acl_access" not in os.listxattr(fd))
            else:
                stage_image.require_worker_access(fd, read=True)
            with os.fdopen(fd, "rb", closefd=False) as stream:
                data = stream.read(1048577)
        worker.require(len(data) <= 1048576 and not re.search(rb"[\x00-\x09\x0b-\x1f\x7f]", data))
        rows = [line.split(b":") for line in data.split(b"\n") if line]
        worker.require(all(len(row) == fields and row[0] and b" " not in row[0] for row in rows))
        worker.require(sum(row[0] == name for row in rows) == 1)
        return rows

    def unrelated(value):
        if not value.isdigit() or len(value) > 10:
            return False
        identifier = int(value)
        # uid_t and gid_t reserve the all-ones value for an invalid ID.
        return identifier < 2**32 - 1 and identifier != worker.UID

    for row in records("passwd", 7):
        if row[0] == name:
            worker.require(row[1:4] == [b"x", number, number] and
                           row[5:] == [b"/nonexistent", b"/usr/sbin/nologin"])
        else:
            worker.require(all(unrelated(value) for value in row[2:4]))
    for group, password, gid, members in records("group", 4):
        if group == name:
            worker.require(password == b"x" and gid == number and not members)
        else:
            worker.require(unrelated(gid) and b" " not in members and name not in members.split(b","))
    for row in records("shadow", 9):
        if row[0] == name:
            worker.require(row[1].startswith((b"!", b"*")))
            # Blank fields are unset. Keep populated aging fields within
            # Debian amd64's signed long range and the reserved field empty.
            worker.require(not row[8])
            worker.require(all(not value or (value.isdigit() and len(value) <= 19 and int(value) < 2**63)
                               for value in row[2:8]))


def verify_staged(root, expected, revision, toolchain, build, roots, bundle):
    """Compare the offline worker files to the approved pinned recipe and original review."""
    install = root / stage_image.WORKER
    runtime = install / "runtime"
    # Never import modules or run binaries from the image. The caller
    # requires a quiescent, read-only mount without nested mounts.
    dirs = [root, root / "usr", root / "usr/lib", install, runtime, root / "etc",
            root / "etc/systemd", root / stage_image.UNITS, root / stage_image.WANTS]
    for path in dirs:
        with stage_image.descriptor(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=None) as fd:
            stage_image.require_worker_access(fd)
    worker.require(set(os.listdir(install)) == {*stage_image.FILES[stage_image.WORKER], "runtime"})
    manifest = material(runtime)
    worker.require(hashlib.sha256(encode(manifest)).hexdigest() == expected)

    # The main build attestation covers the unpinned recipe. Reconstruct only
    # that line, keeping every other byte of the final recipe in scope.
    original, _ = launcher_change(manifest, reverse=True)
    verify_provenance(original, revision, toolchain, build, roots, bundle)
    verify_account(root)

    for folder, names in stage_image.FILES.items():
        for name in names:
            path = root / folder / name
            flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
            with stage_image.descriptor(path, flags, dir_fd=None) as fd:
                info = os.fstat(fd)
                worker.require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and stat.S_IMODE(info.st_mode) == 0o644)
                stage_image.require_worker_access(fd, read=True)
                with os.fdopen(fd, "rb", closefd=False) as stream:
                    worker.require(hashlib.file_digest(stream, "sha256").hexdigest() == manifest["recipe"][name])
    for unit in stage_image.MASKS:
        worker.require(os.readlink(root / stage_image.UNITS / unit) == "/dev/null")
    worker.require(os.readlink(root / stage_image.WANTS / "openshell-worker.service") == "../openshell-worker.service")


def validate_inputs(spec):
    worker.require(set(spec) == {"project", "worker", "realm", "stateUUID", "stateDiskID", "address",
                                 "sentinelName", "sentinelId", "generation"})
    worker.require(type(spec["generation"]) is int and 0 < spec["generation"] <= 999999999)
    worker.require(all(isinstance(v, str) for k, v in spec.items() if k != "generation"))
    worker.identity(spec["project"], spec["worker"], spec["realm"])
    worker.validate_sentinel(spec["sentinelName"], spec["sentinelId"])
    worker.require(str(uuid.UUID(spec["stateUUID"])) == spec["stateUUID"])
    worker.require(re.fullmatch("[1-9][0-9]{0,19}", spec["stateDiskID"]))
    subnet = IPv4Network("10.128.0.0/20")
    worker.require(subnet[2] <= IPv4Address(spec["address"]) <= subnet[-3])


def issue(subject, address):
    # A fresh root per role and generation. The signing keys never leave memory.
    authority = ec.generate_private_key(ec.SECP256R1())
    private = ec.generate_private_key(ec.SECP256R1())
    now = dt.datetime.now(dt.timezone.utc)
    issuer = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, subject + "-root")])

    def template(name, key, ca):
        return (x509.CertificateBuilder().subject_name(name).issuer_name(issuer)
                .public_key(key.public_key()).serial_number(x509.random_serial_number())
                .not_valid_before(now - dt.timedelta(minutes=1)).not_valid_after(now + dt.timedelta(days=30))
                .add_extension(x509.BasicConstraints(ca=ca, path_length=0 if ca else None), True)
                .add_extension(x509.KeyUsage(not ca, False, False, False, False, ca, ca, False, False), True)
                .add_extension(x509.SubjectKeyIdentifier.from_public_key(key.public_key()), False)
                .add_extension(x509.AuthorityKeyIdentifier.from_issuer_public_key(authority.public_key()), False))

    ca = template(issuer, authority, True).sign(authority, hashes.SHA256())
    leaf = template(x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, subject)]), private, False)
    if address:
        leaf = leaf.add_extension(x509.SubjectAlternativeName([x509.IPAddress(IPv4Address(address))]), False)
    leaf = leaf.add_extension(x509.ExtendedKeyUsage([EKU.SERVER_AUTH if address else EKU.CLIENT_AUTH]), False)
    return ca, leaf.sign(authority, hashes.SHA256()), private


def route(spec, pin):
    name = spec["worker"]
    admin = dict(secretName=f"openshell-admin-{name}-g{spec['generation']}", adminSHA256=pin,
                 adminSubject="openshell-pool-" + name, adminRole="operator", identityProvider="mtls",
                 sentinelName=spec["sentinelName"], sentinelId=spec["sentinelId"])
    return {"routeAuth": {name: admin}}


def private(path, directory=False):
    worker.require(path.resolve(strict=True) == path)
    info = path.lstat()
    worker.require(info.st_uid == os.geteuid())
    if directory:
        worker.require(stat.S_ISDIR(info.st_mode) and stat.S_IMODE(info.st_mode) == 0o700)
    else:
        worker.require(stat.S_ISREG(info.st_mode) and stat.S_IMODE(info.st_mode) == 0o600)
        worker.require(info.st_nlink == 1 and 0 < info.st_size <= 65536)
    if sys.platform == "linux":
        worker.require_no_acl(path)


def check(spec, folder):
    validate_inputs(spec)
    private(folder, True)
    private(folder / "admin", True)
    worker.require(set(os.listdir(folder)) == {"admin", "bootstrap.json", "route.json"})
    worker.require(set(os.listdir(folder / "admin")) == {"ca.crt", "admin-ca.crt", "tls.crt", "tls.key"})

    def read(name):
        path = folder / name
        private(path)
        return path.read_bytes()

    bundle = record(read("bootstrap.json"))
    worker.validate(spec, spec, bundle)
    for field in ("sentinelName", "sentinelId"):
        worker.require(bundle[field] == spec[field])
    worker.require(read("admin/ca.crt") == bundle["serverCA"].encode())
    worker.require(read("admin/admin-ca.crt") == bundle["clientCA"].encode())
    issuer = worker.certificate(bundle["clientCA"], True)
    leaf = worker.certificate(read("admin/tls.crt").decode(), False)
    leaf.verify_directly_issued_by(issuer)
    worker.require(list(leaf.extensions.get_extension_for_class(x509.ExtendedKeyUsage).value) == [EKU.CLIENT_AUTH])
    worker.require(leaf.subject == x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "openshell-pool-" + spec["worker"])]))
    raw_key = read("admin/tls.key")
    key = serialization.load_pem_private_key(raw_key, password=None)
    worker.require(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8,
                                     serialization.NoEncryption()) == raw_key)
    worker.require(key.public_key() == leaf.public_key())
    for field in ("serverCA", "clientCA", "serverCert"):
        worker.require(leaf.public_key() != worker.certificate(bundle[field], field != "serverCert").public_key())
    pin = leaf.fingerprint(hashes.SHA256()).hex()
    worker.require(pin == bundle["controllerSHA256"] and record(read("route.json")) == route(spec, pin))
    return pin


def prepare(spec, output):
    validate_inputs(spec)
    private(output.parent, True)
    if os.path.lexists(output):
        raise FileExistsError(output)
    server, cert, key = issue("openshell-worker-" + spec["worker"], spec["address"])
    admin, client, secret = issue("openshell-pool-" + spec["worker"], None)
    pin = client.fingerprint(hashes.SHA256()).hex()

    def pem(certificate):
        return certificate.public_bytes(serialization.Encoding.PEM)

    def pkcs8(k):
        return k.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption())

    binding = {k: v for k, v in spec.items() if k != "generation"}
    bundle = dict(**binding, serverCA=pem(server).decode(), serverCert=pem(cert).decode(),
                  serverKey=pkcs8(key).decode(), clientCA=pem(admin).decode(), controllerSHA256=pin)
    # Publish a complete private generation only, never replace an existing one.
    with tempfile.TemporaryDirectory(dir=output.parent) as temp:
        candidate = Path(temp) / "kit"
        candidate.mkdir(mode=0o700)
        (candidate / "admin").mkdir(mode=0o700)
        for name, value in (("bootstrap.json", encode(bundle)), ("route.json", encode(route(spec, pin))),
                            ("admin/ca.crt", pem(server)), ("admin/admin-ca.crt", pem(admin)),
                            ("admin/tls.crt", pem(client)), ("admin/tls.key", pkcs8(secret))):
            with open(candidate / name, "xb", opener=private_opener) as file:
                file.write(value)
        worker.require(check(spec, candidate) == pin)
        with worker.directory(temp) as source, worker.directory(output.parent) as parent:
            worker.rollback_ops["move"](source, "kit", parent, output.name)


def private_opener(path, flags):
    return os.open(path, flags, 0o600)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for op in ("compare", "verify", "request-review", "verify-review", "propose-pin", "verify-stage", "prepare", "check"):
        command = commands.add_parser(op)
        if op in ("compare", "request-review", "propose-pin"):
            command.add_argument("first", type=Path)
            command.add_argument("second", type=Path)
        elif op == "verify-stage":
            command.add_argument("root", type=Path)
            command.add_argument("manifest_sha256")
        elif op in ("verify", "verify-review"):
            command.add_argument("runtime", type=Path)
            if op == "verify":
                command.add_argument("manifest_sha256")
        else:
            command.add_argument("binding", type=Path)
            command.add_argument("directory", type=Path)
            if op == "check":
                command.add_argument("admin_sha256")
        if op in ("request-review", "verify-review", "verify-stage", "propose-pin"):
            command.add_argument("source_revision")
            command.add_argument("packaging_image_sha256")
        if op in ("verify-review", "verify-stage", "propose-pin"):
            command.add_argument("cloud_build_sha")
            command.add_argument("trusted_root", type=Path)
            command.add_argument("bundle", type=Path)
    args = parser.parse_args()
    if args.command in ("compare", "request-review", "propose-pin"):
        manifest = compare(args.first.absolute(), args.second.absolute())
        if args.command == "compare":
            sys.stdout.buffer.write(encode(manifest))
        elif args.command == "propose-pin":
            proposal = propose_pin(manifest, args.source_revision, args.packaging_image_sha256,
                                   args.cloud_build_sha, args.trusted_root, args.bundle)
            sys.stdout.buffer.write(encode(proposal))
        else:
            sys.stdout.buffer.write(review_request(manifest, args.source_revision, args.packaging_image_sha256))
        return
    if args.command == "verify-review":
        verify_review(args.runtime.absolute(), args.source_revision, args.packaging_image_sha256,
                      args.cloud_build_sha, args.trusted_root, args.bundle)
        print("GitHub build provenance verified. Review the launcher pin separately.")
        return
    if args.command == "verify-stage":
        worker.require(sys.platform == "linux" and os.getuid() == os.geteuid() == 0)
        mount = stage_image.image_mount(args.root)
        worker.require(os.statvfs(args.root).f_flag & os.ST_RDONLY)
        verify_staged(args.root, args.manifest_sha256, args.source_revision, args.packaging_image_sha256,
                      args.cloud_build_sha, args.trusted_root, args.bundle)
        worker.require(stage_image.image_mount(args.root) == mount)
        print("Worker files match the signed package and pinned manifest. Boot and host policy remain unverified.")
        return
    if args.command == "verify":
        verify_release(args.runtime.absolute(), args.manifest_sha256)
        print("Manifest digest matches. Reviewer approval has not been checked.")
        return
    spec = record(args.binding.read_bytes())
    directory = args.directory.absolute()
    if args.command == "prepare":
        prepare(spec, directory)
    pin = check(spec, directory)
    if args.command == "check":
        worker.require(pin == args.admin_sha256)
    print("Candidate admin SHA-256", pin)


if __name__ == "__main__":
    os.umask(0o077)
    try:
        main()
    except Exception:
        sys.exit("Offline candidate rejected. Review the inputs and quarantine any incomplete output.")
