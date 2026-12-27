"""Build or independently replay a TEST worker image on an isolated Linux VM."""
import argparse
import contextlib
import hashlib
import os
from pathlib import Path
import re
import shutil
import stat
import struct
import subprocess
import sys
import tempfile

if __name__ == "__main__":
    if not sys.flags.isolated or not sys.flags.dont_write_bytecode:
        sys.exit("Use isolated Python with -IB.")
    sys.path.insert(0, str(Path(__file__).resolve().parent))

import release_kit as kit
import stage_image
from worker import require


def regular(path):
    info = path.lstat()
    require(path.resolve(strict=True) == path and stat.S_ISREG(info.st_mode) and
            info.st_uid == os.getuid() and info.st_nlink == 1 and not info.st_mode & 0o022)
    return info.st_size


def copy_base(base, pin, output):
    """Authenticate the entire reviewed disk before parsing, mounting or writing."""
    size = regular(base)
    with base.open("rb") as source:
        require(hashlib.file_digest(source, "sha256").hexdigest() == pin)
        source.seek(0)
        with output.open("xb") as target:
            shutil.copyfileobj(source, target, 1 << 20)
            target.flush()
            os.fsync(target.fileno())
    require(regular(output) == size)
    with output.open("rb") as copied:
        require(hashlib.file_digest(copied, "sha256").hexdigest() == pin)


def layout(rows, size):
    """Accept only a reviewed GPT with an ESP followed by a Linux root."""
    esp, root = rows
    efi_type, start, sectors = esp.split()
    root_type, offset, length = root.split()
    require(efi_type == "c12a7328-f81f-11d2-ba4b-00a0c93ec93b")
    require(root_type in ("0fc63daf-8483-4772-8e79-3d69d8477de4", "4f68bce3-e8cd-4db1-96e7-fbcaf984b709"))
    first, count, root_start, root_count = map(int, (start, sectors, offset, length))
    require(size % 512 == 0 and first >= 34 and count > 0 and first + count <= root_start and
            root_count > 0 and root_start + root_count <= size // 512 - 33)
    return root_start * 512, root_count * 512


def check_disk(base, candidate, partition, expected=None):
    """Preserve every byte outside the ext4 root, including both GPT copies."""
    size = regular(base)
    require(regular(candidate) == size)
    offset, length = partition
    with base.open("rb") as original, candidate.open("rb") as output:
        digest = hashlib.file_digest(output, "sha256").hexdigest()
        require(expected is None or digest == expected)
        for start, end in ((0, offset), (offset + length, size)):
            original.seek(start)
            output.seek(start)
            while start < end:
                count = min(1 << 20, end - start)
                data = original.read(count)
                require(len(data) == count and data == output.read(count))
                start += count
    return digest


def require_clean(image, offset):
    # Never inspect a pre-replay snapshot or allow replay during staging.
    # https://www.kernel.org/doc/html/latest/filesystems/ext4/super.html
    with image.open("rb") as source:
        source.seek(offset + 1024)
        block = source.read(1024)
    require(len(block) == 1024)
    magic, state = struct.unpack_from("<HH", block, 0x38)
    compat, incompat, ro_compat = struct.unpack_from("<III", block, 0x5c)
    journal_inode, journal_device, orphan = struct.unpack_from("<III", block, 0xe0)
    require(magic == 0xef53 and state == 1 and compat & 4 and journal_inode and
            not (incompat & 0xc or ro_compat & 0x10000 or journal_device or orphan))


def debian_packages(version, rows):
    require(re.fullmatch(r"13[.][0-9]+", version))
    inventory = {}
    for row in rows:
        name, release, arch, status = row.split("\t")
        require(name and name not in inventory and release and arch in ("amd64", "all") and status == "installed")
        require(name not in {"cloud-init", "openssh-server", "google-guest-agent", "google-osconfig-agent",
                             "google-compute-engine", "docker.io", "docker-ce", "podman", "containerd", "containerd.io"})
        if name == "python3-cryptography":
            major = re.match(r"([0-9]+)[.]", release)
            require(major and int(major[1]) >= 42 and "~" not in release)
        inventory[name] = arch
    require(all(inventory.get(name) == "amd64" for name in (
        "systemd", "python3.13-minimal", "python3-cryptography", "linux-image-cloud-amd64",
        "shim-signed", "grub-efi-amd64-signed")))
    require("ca-certificates" in inventory)
    return hashlib.sha256(("\n".join(sorted(rows)) + "\n").encode("ascii")).hexdigest()


def inventory(root):
    version = root / "etc/debian_version"
    database = root / "var/lib/dpkg"
    require(regular(version) < 64 and regular(database / "status"))
    rows = run("dpkg-query", f"--admindir={database}", "--show",
               r"--showformat=${Package}\t${Version}\t${Architecture}\t${db:Status-Status}\n")
    release = version.read_text(encoding="ascii").strip()
    return release, debian_packages(release, rows.splitlines())


def tree_digest(root):
    """Compare logical contents across builds without depending on inode allocation or dates."""
    digest = hashlib.sha256()
    links = {}

    def visit(path):
        info = path.lstat()
        attrs = {key: os.getxattr(path, key, follow_symlinks=False).hex()
                 for key in os.listxattr(path, follow_symlinks=False)}
        name = str(path.relative_to(root))
        entry = dict(path=name, mode=info.st_mode, uid=info.st_uid, gid=info.st_gid, attrs=attrs)
        if stat.S_ISLNK(info.st_mode):
            entry["target"] = os.readlink(path)
        elif stat.S_ISREG(info.st_mode):
            with path.open("rb") as source:
                entry["sha256"] = hashlib.file_digest(source, "sha256").hexdigest()
        else:
            require(stat.S_ISDIR(info.st_mode))
        if not stat.S_ISDIR(info.st_mode) and info.st_nlink > 1:
            entry["link"] = links.setdefault((info.st_dev, info.st_ino), name)
            entry["count"] = info.st_nlink
        digest.update(kit.encode(entry))
        if stat.S_ISDIR(info.st_mode):
            for child in sorted(path.iterdir()):
                visit(child)

    visit(root)
    return digest.hexdigest()


def run(*command):
    # Freeze sysusers' locked shadow entry to the same UTC day on both hosts.
    return subprocess.run(command, check=True, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                          env={"PATH": "/usr/sbin:/usr/bin", "LC_ALL": "C",
                               "SOURCE_DATE_EPOCH": "1767225600"}).stdout.decode("ascii")


@contextlib.contextmanager
def mounted(image, partition, *, readonly):
    """Use only a new loop mapping of a private regular file in the disposable VM."""
    offset, length = partition
    require_clean(image, offset)
    options = f"loop,offset={offset},sizelimit={length},nodev,nosuid,noexec,"
    options += "ro,noload" if readonly else "rw"
    root = Path(tempfile.mkdtemp()).resolve()
    try:
        run("mount", "-i", "-t", "ext4", "-o", options, "--", image, root)
        try:
            identity = stage_image.image_mount(root)
            flags = os.statvfs(root).f_flag
            required = os.ST_NOEXEC | os.ST_NODEV | os.ST_NOSUID
            require(flags & required == required and bool(flags & os.ST_RDONLY) == readonly)
            yield root
            require(stage_image.image_mount(root) == identity)
        finally:
            run("umount", "-i", "--", root)
    finally:
        # Never recursively clean up a potentially still-mounted filesystem.
        root.rmdir()


def provision(root, runtime):
    stage_image.stage(root)
    for name in ("passwd", "shadow", "group", "gshadow"):
        path = root / "etc" / name
        require(regular(path) <= 1 << 20 and
                all(row.split(b":", 1)[0] != b"openshell-worker" for row in path.read_bytes().splitlines()))
    require(regular(root / "usr/sbin/nologin") and (root / "usr/sbin/nologin").stat().st_mode & 1)
    run("systemd-sysusers", f"--root={root}", "--inline",
        "g openshell-worker 59243",
        'u openshell-worker 59243:59243 "OpenShell worker" /nonexistent /usr/sbin/nologin')
    kit.verify_account(root)
    # Preserve reviewed permissions, never copy capabilities or ACLs from the build host.
    destination = root / stage_image.WORKER / "runtime"
    for parent, _, files in os.walk(runtime, followlinks=False):
        target = destination / Path(parent).relative_to(runtime)
        target.mkdir()
        target.chmod(0o755)
        for file in files:
            source = Path(parent) / file
            regular(source)
            with source.open("rb") as incoming, (target / file).open("xb") as output:
                shutil.copyfileobj(incoming, output)
                os.fchmod(output.fileno(), stat.S_IMODE(source.stat().st_mode))


def inspect(image, partition, review):
    with mounted(image, partition, readonly=True) as root:
        kit.verify_staged(root, *review)
        return tree_digest(root)


def assemble(args):
    """Replay always derives the reference from the separately trusted OS and runtime."""
    base, output, runtime = args.base, args.output, args.runtime
    require(output.parent.resolve(strict=True) == output.parent and output.name not in ("", ".", ".."))
    if args.command == "verify":
        require(output != args.image)
        regular(args.image)
    parent = output.parent.stat()
    require(parent.st_uid == 0 and not parent.st_mode & 0o077)
    review = (args.manifest_sha256, args.source_revision, args.packaging_image_sha256,
              args.cloud_build_sha, args.trusted_root, args.bundle)
    manifest = kit.material(runtime)
    require(hashlib.sha256(kit.encode(manifest)).hexdigest() == args.manifest_sha256)
    original, _ = kit.launcher_change(manifest, reverse=True)
    kit.verify_provenance(original, *review[1:])
    copy_base(base, args.base_sha256, output)
    table = run("partx", "--raw", "--noheadings", "--output", "TYPE,START,SECTORS", "--", output)
    partition = layout(table.splitlines(), regular(output))
    with mounted(output, partition, readonly=False) as root:
        version, packages = inventory(root)
        provision(root, runtime)
    tree = inspect(output, partition, review)
    digest = check_disk(base, output, partition)
    if args.command == "verify":
        digest = check_disk(base, args.image, partition, args.image_sha256)
        require(inspect(args.image, partition, review) == tree)
    return dict(scope="octogee/openshell/test/offline-image/v1", baseSHA256=args.base_sha256,
                imageSHA256=digest, rootTreeSHA256=tree, manifestSHA256=args.manifest_sha256,
                cloudBuildSHA=args.cloud_build_sha, debianVersion=version, packageListSHA256=packages)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for name in ("assemble", "verify"):
        command = commands.add_parser(name)
        command.add_argument("base", type=Path)
        command.add_argument("base_sha256")
        command.add_argument("runtime", type=Path)
        command.add_argument("output", type=Path, help="New reference disk, never an existing path")
        command.add_argument("manifest_sha256")
        command.add_argument("source_revision")
        command.add_argument("packaging_image_sha256")
        command.add_argument("cloud_build_sha")
        command.add_argument("trusted_root", type=Path)
        command.add_argument("bundle", type=Path)
        if name == "verify":
            command.add_argument("image", type=Path)
            command.add_argument("image_sha256")
    args = parser.parse_args()
    require(sys.platform == "linux" and os.getuid() == os.geteuid() == 0)
    require(os.getgid() == os.getegid() == 0)
    sys.stdout.buffer.write(kit.encode(assemble(args)))


if __name__ == "__main__":
    os.umask(0o077)
    try:
        main()
    except Exception as error:
        sys.exit(f"Offline disk refused ({type(error).__name__}). Quarantine incomplete outputs.")
