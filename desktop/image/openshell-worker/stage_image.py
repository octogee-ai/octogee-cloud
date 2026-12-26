"""Stage only the non-serving TEST bootstrap on an isolated offline Linux mount."""

from contextlib import ExitStack, contextmanager
from fnmatch import fnmatchcase
import fcntl
import os
from pathlib import Path
import re
import runpy
import secrets
import signal
import stat
import sys


ops = runpy.run_path(str(Path(__file__).with_name("rollback.py")))
discard = ops["discard"]
MOUNTINFO = Path("/proc/self/mountinfo")
UNITS = "etc/systemd/system"
WANTS = UNITS + "/multi-user.target.wants"
WORKER = "usr/lib/openshell-worker"
MASKS = (
    "ssh.service", "sshd.service", "ssh.socket", "sshd.socket", "serial-getty@.service",
    "google-startup-scripts.service", "google-shutdown-scripts.service", "google-osconfig-agent.service",
    "google-guest-agent.service", "google-guest-agent-manager.service",
    "cloud-init.service", "cloud-init-main.service", "cloud-init-local.service", "cloud-config.service",
    "cloud-final.service",
)
FILES = {
    WORKER: ("worker.py", "rollback.py"),
    UNITS: ("srv-openshell.mount", "openshell-worker.service"),
}


def require(condition):
    if not condition:
        raise ValueError("Unsafe or unexpected offline image content")


@contextmanager
def descriptor(name, flags, *, dir_fd):
    fd = os.open(name, flags, 0o600, dir_fd=dir_fd)
    try:
        yield fd
    finally:
        os.close(fd)


class DescriptorPins(ExitStack):
    """Own descriptors until all operations that need their inodes finish."""

    def pin(self, name, flags, *, dir_fd):
        return self.enter_context(descriptor(name, flags, dir_fd=dir_fd))


def require_worker_access(fd, *, read=False):
    # systemd runs with UID and GID 59243. An owner execute bit on a
    # root-owned file does not imply the service can execute it.
    info = os.fstat(fd)
    require(info.st_uid == os.geteuid() and not info.st_mode & 0o022)
    if read:
        require(info.st_mode & (stat.S_IRGRP if info.st_gid == 59243 else stat.S_IROTH))
    else:
        require(info.st_mode & (stat.S_IXGRP if info.st_gid == 59243 else stat.S_IXOTH))
    if sys.platform == "linux":
        # Named ACL entries override the group/other mode bits.
        require("system.posix_acl_access" not in os.listxattr(fd))
        require("system.posix_acl_default" not in os.listxattr(fd))


def mount_id(fd):
    # st_dev alone cannot distinguish bind mounts on the same filesystem.
    for line in Path(f"/proc/self/fdinfo/{fd}").read_bytes().splitlines():
        if line.startswith(b"mnt_id:"):
            return int(line.split()[1])
    raise ValueError("Missing Linux mount identity")


def image_mount(root):
    require(root.is_absolute() and root not in (Path("/"), Path("/usr"), Path("/var")))
    require(root.resolve(strict=True) == root)
    records = [line.split() for line in MOUNTINFO.read_bytes().splitlines()]
    anchor = []
    name = os.fsencode(root)
    for record in records:
        require(len(record) >= 10)
        path = re.sub(rb"\\([0-7]{3})", lambda m: bytes([int(m[1], 8)]), record[4])
        require(not path.startswith(name + b"/"))
        if path == name:
            anchor.append(record)
    require(len(anchor) == 1 and anchor[0][3] == b"/")
    require(sum(row[2] == anchor[0][2] for row in records) == 1)
    return int(anchor[0][0])


def stage(root):
    interrupted = False

    def cancel(*_):
        nonlocal interrupted
        interrupted = True

    with ExitStack() as stack:
        for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
            stack.callback(signal.signal, sig, signal.signal(sig, cancel))
        install(root, lambda: interrupted)


def install(root, interrupted):
    def check():
        if interrupted():
            raise InterruptedError("staging canceled")

    expected = image_mount(root)
    # On failure undo only entries created by this invocation, in reverse
    # order, while their verified parent descriptors are still open.
    with DescriptorPins() as handles, ExitStack() as rollback:
        # All image paths below are recipe constants. Pin every component
        # and never follow an image link, including at the final write.
        dirs = {}

        published = []
        def track(base, name, info, remove):
            rollback.callback(discard, base, name, info, remove, reserved, f"entry-{len(published)}")
            published.append((base, name, info))

        def verify_directory(path, fd, created=False):
            info = os.fstat(fd)
            require(mount_id(fd) == expected and info.st_uid == os.geteuid() and not info.st_mode & 0o022)
            if created:
                os.fchmod(fd, 0o755)
            if not path or path in ("usr", "srv", "srv/openshell", "usr/bin", "usr/lib", WORKER) or path.startswith("usr/lib/python3"):
                require_worker_access(fd)
            if path.startswith("usr/lib/python3"):
                require_worker_access(fd, read=True)

        def directory(path, create=False):
            """Borrow a directory pinned by handles until rollback finishes."""
            if path in dirs:
                return dirs[path]
            if path:
                parent, _, name = path.rpartition("/")
                base = directory(parent, create)
                if base is None:
                    return None
            else:
                base, name = None, root
            flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
            created = False
            try:
                fd = handles.pin(name, flags, dir_fd=base)
            except FileNotFoundError:
                if not path:
                    raise
                if not create:
                    return None
                check()
                os.mkdir(name, 0o700, dir_fd=reserved)
                try:
                    fd = handles.pin(name, flags, dir_fd=reserved)
                    pinned = os.fstat(fd)
                    ops["move"](reserved, name, base, name)
                except BaseException:
                    os.rmdir(name, dir_fd=reserved)
                    raise
                track(base, name, pinned, os.rmdir)
                require(os.path.samestat(pinned, os.stat(name, dir_fd=base, follow_symlinks=False)))
                created = True
            verify_directory(path, fd, created)
            dirs[path] = fd
            return fd

        def entries(path):
            fd = directory(path)
            return os.listdir(fd) if fd is not None else []

        def check_file(path, name, executable=False, module=False):
            base = directory(path)
            require(base is not None)
            info = os.stat(name, dir_fd=base, follow_symlinks=False)
            require(stat.S_ISREG(info.st_mode))
            flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
            with descriptor(name, flags, dir_fd=base) as fd:
                require(mount_id(fd) == expected and stat.S_ISREG(os.fstat(fd).st_mode))
                if module:
                    require_worker_access(fd, read=True)
                    require(os.fstat(fd).st_size > 0)
                elif executable:
                    require_worker_access(fd)
                    require(os.fstat(fd).st_size > 0)
                else:
                    limit = 1 << 20
                    require(os.fstat(fd).st_size <= limit)
                    with os.fdopen(fd, "rb", closefd=False) as f:
                        content = f.read(limit + 1)
                    require(len(content) <= limit)
                    return content

        # Hold the verified root through the last rollback callback.
        root_fd = directory("")
        fcntl.flock(root_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)

        def check_runtime():
            require(re.match(rb"^13([.]|\n|$)", check_file("etc", "debian_version")))
            for name in ("passwd", "group"):
                for line in check_file("etc", name).splitlines():
                    # A primary GID in passwd can exist without a group entry.
                    ids = line.split(b":")[2:4 if name == "passwd" else 3]
                    require(all(value.lstrip(b"0") != b"59243" for value in ids))
            for module in ("usr/lib/python3.13/encodings", "usr/lib/python3/dist-packages/cryptography",
                           "usr/lib/python3/dist-packages/cryptography/x509"):
                check_file(module, "__init__.py", module=True)
            check_file("usr/lib/python3.13", "ssl.py", module=True)
            native = "usr/lib/python3.13/lib-dynload"
            extensions = [name for name in entries(native) if fnmatchcase(name, "_ssl.cpython-313-*.so")]
            require(extensions == ["_ssl.cpython-313-x86_64-linux-gnu.so"])
            check_file(native, extensions[0], module=True)
            check_file("usr/lib/python3/dist-packages/cryptography/hazmat/bindings", "_rust.abi3.so", module=True)
            binaries = directory("usr/bin")
            require(binaries is not None)
            python = "python3"
            if stat.S_ISLNK(os.stat(python, dir_fd=binaries, follow_symlinks=False).st_mode):
                python = os.readlink(python, dir_fd=binaries)
                require(python == "python3.13")
            check_file("usr/bin", python, executable=True)

        check_runtime()
        # Directory entries include dangling links. Validate every output
        # parent and refuse pre-existing leaves before making any changes.
        def check_forbidden():
            forbidden = ("docker", "dockerd", "containerd", "podman", "openshell*", "octo-*", "openclaw*")
            for path in ("usr/bin", "usr/sbin", "usr/local/bin"):
                require(not any(fnmatchcase(name, pattern) for name in entries(path) for pattern in forbidden))
            for path in ("etc", "var/lib"):
                require("octogee" not in entries(path))
            require(not entries("home"))
            require(not any(name.startswith("ssh_host_") for name in entries("etc/ssh")))

        check_forbidden()
        require("openshell-worker" not in entries("usr/lib"))
        require(not entries("srv/openshell"))
        def check_alias(path, unit):
            # Walk link targets from the pinned root. Absolute paths
            # refer to the image. Never follow an intermediate directory
            # link into the host or trust a non-unit intermediate name.
            for _ in range(40):
                base = directory(path)
                if base is None:
                    return
                try:
                    info = os.stat(unit, dir_fd=base, follow_symlinks=False)
                except FileNotFoundError:
                    return
                if not stat.S_ISLNK(info.st_mode):
                    return
                target = os.readlink(unit, dir_fd=base)
                normalized = os.path.normpath(os.path.join("/", path, target)).lstrip("/")
                path, _, unit = normalized.rpartition("/")
                require(unit and unit not in FILES[UNITS])
                if normalized == "dev/null":
                    return
            raise ValueError("unit alias chain too deep")

        def check_units():
            # Explicit instances take precedence over a masked template.
            for path in (UNITS, "usr/lib/systemd/system", "usr/local/lib/systemd/system",
                         "etc/systemd/system.attached", "run/systemd/system.attached",
                         "run/systemd/system", "run/systemd/transient", "etc/systemd/system.control",
                         "run/systemd/system.control", "run/systemd/generator.early",
                         "run/systemd/generator", "run/systemd/generator.late"):
                names = set(entries(path))
                # Aliases have independent drop-in directories. Refuse
                # the final link to either staged unit, including chains.
                for unit in names:
                    if not unit.endswith((".service", ".mount")):
                        continue
                    check_alias(path, unit)
                if path in ("etc/systemd/system.control", "run/systemd/system.control",
                            "run/systemd/transient", "run/systemd/generator.early"):
                    require(names.isdisjoint(MASKS + FILES[UNITS]))
                require(names.isdisjoint({"openshell-worker.service.d", "srv-openshell.mount.d",
                                          "openshell-.service.d", "srv-.mount.d", "service.d", "mount.d"}))
                require(not any(fnmatchcase(name, "serial-getty@?*.service") or
                                fnmatchcase(name, "serial-getty@?*.service.d") for name in names))

        check_units()
        existing = set(entries(UNITS))
        # Refuse even the Debian sshd alias. No conditional rename can
        # atomically replace only the alias we inspected.
        require(existing.isdisjoint(MASKS + FILES[UNITS]))
        require("openshell-worker.service" not in entries(WANTS))

        inputs = {(path, name): Path(__file__).with_name(name).read_bytes()
                  for path, names in FILES.items() for name in names}
        require(all(inputs.values()))
        # Reserve rollback space and the open directory before publication.
        # The image is one filesystem, so every entry can be moved here.
        check()
        reserved, finish = handles.enter_context(ops["workspace"](root_fd))
        require(mount_id(reserved) == expected)
        for path in (WORKER, "srv/openshell", WANTS):
            check()
            directory(path, create=True)
        outputs = {}
        for (path, name), data in inputs.items():
            check()
            flags = os.O_RDWR | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW
            # The original descriptor pins the inode even under EMFILE.
            fd = handles.pin(name, flags, dir_fd=dirs[path])
            outputs[fd] = data
            track(dirs[path], name, os.fstat(fd), os.unlink)
            pending = memoryview(data)
            while pending:
                check()
                written = os.write(fd, pending)
                require(written > 0)
                pending = pending[written:]
            os.fchmod(fd, 0o644)
            os.fsync(fd)

        # Pin the links independently of their private names so all
        # scratch cleanup finishes while rollback is still armed.
        check()
        with DescriptorPins() as cleanup:
            base = root_fd
            scratch = ".openshell-" + secrets.token_hex(16)
            os.mkdir(scratch, 0o700, dir_fd=reserved)
            try:
                flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
                private = cleanup.pin(scratch, flags, dir_fd=reserved)
                scratch_info = os.fstat(private)
                ops["move"](reserved, scratch, base, scratch)
            except BaseException:
                os.rmdir(scratch, dir_fd=reserved)
                raise
            cleanup.callback(
                lambda: require(discard(base, scratch, scratch_info, os.rmdir, reserved, "scratch"))
            )
            require(mount_id(private) == expected)

            def unlink_private(name):
                try:
                    os.unlink(name, dir_fd=private)
                except OSError:
                    # Retry while the scratch descriptor is pinned. Even
                    # a transient failure must abort publication.
                    os.unlink(name, dir_fd=private)
                    raise

            def link(path, name, target):
                check()
                os.symlink(target, name, dir_fd=private)
                cleanup.callback(unlink_private, name)
                flags = os.O_SYMLINK if sys.platform == "darwin" else os.O_PATH | os.O_NOFOLLOW
                pin = handles.pin(name, flags, dir_fd=private)
                info = os.fstat(pin)
                require(stat.S_ISLNK(info.st_mode) and os.readlink(name, dir_fd=private) == target)
                check()
                os.link(name, name, src_dir_fd=private, dst_dir_fd=dirs[path], follow_symlinks=False)
                track(dirs[path], name, info, os.unlink)
                check()
                require(os.path.samestat(info, os.stat(name, dir_fd=dirs[path], follow_symlinks=False)))

            for unit in MASKS:
                link(UNITS, unit, "/dev/null")
            link(WANTS, "openshell-worker.service", "../openshell-worker.service")
            check()
        # Pins alone cannot prove the paths are still boot-visible.
        check_units()
        check_forbidden()
        check_runtime()
        require(image_mount(root) == expected)
        for path, fd in dirs.items():
            parent, _, name = path.rpartition("/")
            verify_directory(path, fd)
            visible = os.stat(name or root, dir_fd=dirs[parent] if path else None, follow_symlinks=False)
            require(os.path.samestat(os.fstat(fd), visible))
        for base, name, info in published:
            require(os.path.samestat(info, os.stat(name, dir_fd=base, follow_symlinks=False)))
        check()
        for fd, data in outputs.items():
            info = os.fstat(fd)
            require_worker_access(fd, read=True)
            require(stat.S_IMODE(info.st_mode) == 0o644 and info.st_nlink == 1)
            require(os.pread(fd, len(data) + 1, 0) == data)
        check()
        # Removal is the commit boundary. On failure the directory is
        # still pinned and writable by the armed rollback callbacks.
        finish(check)
        rollback.pop_all()


if __name__ == "__main__":
    if len(sys.argv) != 2 or os.geteuid() != 0:
        sys.exit("Expected a root-owned offline image mount.")
    try:
        stage(Path(sys.argv[1]))
    except (ValueError, OSError) as error:
        sys.exit(f"Image staging refused: {error}")
    print("Staged TEST bootstrap only. Runtime unqualified. Do not promote.")
