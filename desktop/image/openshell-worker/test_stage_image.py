import errno
import os
from pathlib import Path
import signal
import stat
import tempfile
import unittest
from unittest import mock

import stage_image


def live_descriptors():
    """Snapshot actual open files, including unlinked inodes still pinned."""
    result = {}
    for fd in map(int, os.listdir("/dev/fd")):
        try:
            info = os.fstat(fd)
        except OSError as error:
            # listdir can include its own now-closed directory descriptor.
            if error.errno != errno.EBADF:
                raise
        else:
            result[fd] = (info.st_dev, info.st_ino)
    return result


class OfflineImage(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name).resolve()
        self.root = self.base / "image root"
        self.units = self.root / "etc/systemd/system"
        self.wants = self.units / "multi-user.target.wants"
        self.worker = self.root / "usr/lib/openshell-worker"
        self.outside = self.base / "outside"
        self.outside.mkdir()
        (self.outside / "sentinel").write_text("untouched")
        self.wants.mkdir(parents=True)
        for directory in ("usr/lib/python3/dist-packages/cryptography", "usr/bin", "etc/ssh", "srv"):
            (self.root / directory).mkdir(parents=True)
        for name, value in (("debian_version", "13.1"), ("passwd", "root:x:0:0::/root:/bin/sh"), ("group", "root:x:0:")):
            (self.root / "etc" / name).write_text(value + "\n")
        for module in ("python3.13/lib-dynload/_ssl.cpython-313-x86_64-linux-gnu.so", "python3.13/encodings/__init__.py", "python3.13/ssl.py",
                       "python3/dist-packages/cryptography/hazmat/bindings/_rust.abi3.so",
                       "python3/dist-packages/cryptography/__init__.py", "python3/dist-packages/cryptography/x509/__init__.py"):
            path = self.root / "usr/lib" / module
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text("# fixture")
            path.chmod(0o644)
        python = self.root / "usr/bin/python3.13"
        python.write_bytes(b"fixture")
        python.chmod(0o755)
        for directory in (self.root, *self.root.rglob("*")):
            if directory.is_dir():
                directory.chmod(0o755)
        (self.root / "usr/bin/python3").symlink_to(python.name)

        # Only the Linux kernel mount inventory is simulated. All file
        # creation, lookup and symlink operations use the host filesystem.
        self.table = self.base / "mountinfo"
        self.mount = str(self.root).replace(" ", r"\040")
        self.record = f"55 1 8:1 / {self.mount} rw - ext4 /dev/disk rw\n"
        self.table.write_text(self.record)
        self.enterContext(mock.patch.object(stage_image, "MOUNTINFO", self.table))
        self.mounted = self.enterContext(mock.patch.object(stage_image, "mount_id", return_value=55))

    def snapshot(self):
        result = {}
        for path in (self.root, *self.root.rglob("*")):
            st = path.lstat()
            content = None
            if stat.S_ISLNK(st.st_mode):
                content = os.readlink(path)
            elif stat.S_ISREG(st.st_mode):
                # The sparse group fixture is 1 GiB. Never read it in full.
                with path.open("rb") as stream:
                    content = stream.read(65536)
            result[path] = (st.st_dev, st.st_ino, st.st_mode, st.st_uid, st.st_gid, st.st_nlink,
                            None if stat.S_ISDIR(st.st_mode) else (st.st_size, st.st_mtime_ns), content)
        return result

    def reject(self):
        before = self.snapshot()
        with self.assertRaises((ValueError, OSError)):
            stage_image.stage(self.root)
        self.assertEqual(self.snapshot(), before)
        self.assertEqual([p.name for p in self.outside.iterdir()], ["sentinel"])
        self.assertEqual((self.outside / "sentinel").read_text(), "untouched")

    def test_rejects_serial_console_instances(self):
        for parent in (self.units, self.root / "usr/lib/systemd/system", self.root / "run/systemd/system"):
            parent.mkdir(parents=True, exist_ok=True)
            instance = parent / "serial-getty@ttyS0.service"
            instance.touch()
            self.reject()
            instance.unlink()
            dropin = parent / "serial-getty@ttyS0.service.d"
            dropin.mkdir()
            self.reject()
            dropin.rmdir()

    def test_rejects_overrides(self):
        for parent in (self.units, self.root / "usr/lib/systemd/system",
                       self.root / "etc/systemd/system.attached", self.root / "run/systemd/system.attached"):
            for name in ("openshell-worker.service.d", "srv-openshell.mount.d", "openshell-.service.d"):
                target = parent / name / "override.conf"
                target.parent.mkdir(parents=True)
                target.write_text("[Service]\nUser=root\n")
                self.reject()
                target.unlink()
                target.parent.rmdir()

    def test_staging_is_exclusive(self):
        original = os.listdir
        called = False

        def overlap(fd):
            nonlocal called
            if not called:
                called = True
                with self.assertRaises(BlockingIOError):
                    stage_image.install(self.root, lambda: False)
            return original(fd)

        with mock.patch.object(os, "listdir", overlap):
            stage_image.stage(self.root)
        self.assertTrue(called)
        self.assertTrue((self.root / "srv/openshell").is_dir())
        self.assertTrue((self.worker / "worker.py").is_file())

    def test_control_units_cannot_replace_masks_or_worker(self):
        for folder in ("etc/systemd/system.control", "run/systemd/transient"):
            parent = self.root / folder
            parent.mkdir(parents=True)
            for unit in ("openshell-worker.service", "srv-openshell.mount", "ssh.service"):
                (parent / unit).touch()
                self.reject()
                (parent / unit).unlink()

    def test_alias_through_nonunit(self):
        (self.units / "alternate.service").symlink_to("redirect")
        (self.units / "redirect").symlink_to("openshell-worker.service")
        self.reject()

    def test_native_bindings(self):
        ssl = next((self.root / "usr/lib/python3.13/lib-dynload").iterdir())
        other = ssl.with_name(ssl.name.replace("x86_64", "aarch64"))
        ssl.rename(other)
        self.reject()
        other.rename(ssl)
        rust = self.root / "usr/lib/python3/dist-packages/cryptography/hazmat/bindings/_rust.abi3.so"
        rust.chmod(0o600)
        self.reject()
        rust.unlink()
        self.reject()

    def test_late_host_key(self):
        key = self.root / "etc/ssh/ssh_host_ed25519_key"
        link = os.link
        def publish(source, name, **kwargs):
            link(source, name, **kwargs)
            key.touch()
        with mock.patch.object(os, "link", publish), self.assertRaises(ValueError):
            stage_image.stage(self.root)
        self.assertTrue(key.exists())
        self.assertFalse(self.worker.exists())

    def test_late_python_mode(self):
        link = os.link
        python = self.root / "usr/bin/python3.13"
        expected = self.snapshot()
        mode = list(expected[python])
        mode[2] = stat.S_IFREG | 0o700
        expected[python] = tuple(mode)

        def publish(source, name, **kwargs):
            link(source, name, **kwargs)
            python.chmod(0o700)

        with mock.patch.object(os, "link", publish), self.assertRaises(ValueError):
            stage_image.stage(self.root)
        self.assertEqual(self.snapshot(), expected)

    def test_reader_setup_failure_releases_input_descriptor(self):
        before = live_descriptors()
        with mock.patch.object(os, "fdopen", side_effect=OSError("reader setup failed")):
            with self.assertRaisesRegex(OSError, "reader setup failed"):
                stage_image.stage(self.root)
        self.assertEqual(live_descriptors(), before)

    def test_cancel_at_rollback_commit(self):
        before = live_descriptors()
        inspect, unlink = os.stat, os.unlink
        fired = False
        removed = set()

        def interrupt(name, *args, **kwargs):
            nonlocal fired
            result = inspect(name, *args, **kwargs)
            if str(name).startswith(".rollback-") and not fired:
                fired = True
                signal.raise_signal(signal.SIGTERM)
            return result

        def verify_pin(name, *, dir_fd):
            if fired:
                info = inspect(name, dir_fd=dir_fd, follow_symlinks=False)
                self.assertIn((info.st_dev, info.st_ino), live_descriptors().values())
                removed.add(stat.S_IFMT(info.st_mode))
            unlink(name, dir_fd=dir_fd)

        with mock.patch.object(os, "stat", interrupt), mock.patch.object(os, "unlink", verify_pin):
            self.reject()
        self.assertTrue(fired)
        self.assertEqual(removed, {stat.S_IFREG, stat.S_IFLNK})
        self.assertEqual(live_descriptors(), before)

    def test_native_ssl_and_bounded_metadata(self):
        native = self.root / "usr/lib/python3.13/lib-dynload"
        native.chmod(0o700)
        self.reject()
        native.chmod(0o755)
        with (self.root / "etc/group").open("ab") as group:
            group.truncate(1 << 30)
        self.reject()
        (self.root / "etc/group").write_text("root:x:0:")
        next(native.iterdir()).unlink()
        self.reject()

    def test_substituted_output_survives_rollback(self):
        replacement = self.base / "replacement"
        replacement.write_text("keep")
        target = self.units / "srv-openshell.mount"

        def replace(*args, **kwargs):
            replacement.replace(target)
            raise OSError("late failure")

        with mock.patch.object(os, "symlink", side_effect=replace), self.assertRaises(OSError):
            stage_image.stage(self.root)
        self.assertEqual(target.read_text(), "keep")
        self.assertFalse(self.worker.exists())

    def test_cancel_before_first_mutation(self):
        with mock.patch.object(os, "mkdir") as mkdir, self.assertRaises(InterruptedError):
            stage_image.install(self.root, lambda: True)
        mkdir.assert_not_called()

    def test_cancel_staging(self):
        link = os.symlink

        def interrupt(*args, **kwargs):
            link(*args, **kwargs)
            signal.raise_signal(signal.SIGTERM)

        with mock.patch.object(os, "symlink", interrupt):
            self.reject()
        stage_image.stage(self.root)

    def test_import_requires_directory_listing(self):
        (self.root / "usr/lib/python3.13").chmod(0o711)
        self.reject()

    def test_rejects_empty_interpreter(self):
        (self.root / "usr/bin/python3.13").write_bytes(b"")
        self.reject()

    def test_stages_only_bootstrap_on_clean_image(self):
        self.wants.rmdir()
        before = live_descriptors()
        mask = os.umask(0o077)
        try:
            stage_image.stage(self.root)
        finally:
            os.umask(mask)
        self.assertEqual(live_descriptors(), before)
        for directory in (self.worker, self.wants, self.root / "srv/openshell"):
            self.assertEqual(stat.S_IMODE(directory.stat().st_mode), 0o755)
        self.assertEqual(sorted(p.name for p in self.worker.iterdir()), ["rollback.py", "worker.py"])
        for path in (self.worker / "worker.py", self.units / "openshell-worker.service", self.units / "srv-openshell.mount"):
            self.assertTrue(stat.S_ISREG(path.lstat().st_mode))
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o644)
            self.assertGreater(path.stat().st_size, 0)
        self.assertTrue((self.root / "srv/openshell").is_dir())
        self.assertEqual(os.readlink(self.units / "ssh.service"), "/dev/null")
        unit = (self.units / "openshell-worker.service").read_text()
        self.assertIn("IPAddressDeny=any", unit)
        self.assertIn("127.0.0.1/32", next(line for line in unit.splitlines() if line.startswith("IPAddressAllow=")).split("=", 1)[1].split())
        self.assertEqual(os.readlink(self.wants / "openshell-worker.service"), "../openshell-worker.service")
        with self.assertRaises((ValueError, OSError)):
            stage_image.stage(self.root)

    def test_rejects_nested_and_aliased_mounts_before_writing(self):
        for entry in (
            "",
            self.record.replace(" / ", " /subtree "),
            self.record + f"56 55 8:1 /bind {self.mount}/etc/systemd rw - ext4 /dev/disk rw\n",
            self.record + f"56 55 8:2 / {self.mount}/unrelated rw - ext4 /dev/other rw\n",
            self.record + "56 1 8:1 / / rw - ext4 /dev/disk rw\n",
        ):
            with self.subTest(entry=entry):
                self.table.write_text(entry)
                self.reject()

    def test_refuses_mount_changed_after_inventory(self):
        # Simulate a bind appearing below an otherwise valid image.
        target = self.wants.stat()
        self.mounted.side_effect = lambda fd: 82 if os.path.samestat(os.fstat(fd), target) else 55
        self.reject()

    def test_refuses_existing_hard_link(self):
        os.link(self.outside / "sentinel", self.units / "openshell-worker.service")
        self.reject()

    def test_rejects_absolute_and_escaping_parents_before_writing(self):
        for path in (self.root / "srv", self.wants, self.units, self.root / "usr/lib", self.root / "etc"):
            original = path.with_suffix(".original")
            path.rename(original)
            for target in (self.outside, os.path.relpath(self.outside, path.parent)):
                with self.subTest(path=path, target=target):
                    path.symlink_to(target)
                    self.reject()
                    path.unlink()
            original.rename(path)

    def test_rejects_preexisting_mask_and_output_links_before_writing(self):
        for path in (
            self.units / "openshell-worker.service", self.units / "srv-openshell.mount",
            self.units / "ssh.service", self.units / "cloud-final.service",
            self.wants / "openshell-worker.service", self.worker, self.root / "srv/openshell",
        ):
            for target in (self.outside, self.outside / "sentinel", self.outside / "missing"):
                with self.subTest(path=path, target=target):
                    path.symlink_to(target)
                    self.reject()
                    self.assertEqual(os.readlink(path), str(target))
                    path.unlink()

    def test_dangling_forbidden_content_and_existing_identity(self):
        for name in ("usr/bin/docker", "usr/local/bin/openclaw", "usr/sbin/openshell-dev",
                     "etc/octogee", "var/lib/octogee", "home/.leftover", "etc/ssh/ssh_host_rsa_key"):
            with self.subTest(name=name):
                path = self.root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.symlink_to("missing")
                self.reject()
                path.unlink()
        for name in ("passwd", "group"):
            with self.subTest(name=name):
                path = self.root / "etc" / name
                original = path.read_text()
                record = "assigned:x:59243:45678:Fixture:/srv/fixture:/usr/sbin/nologin" if name == "passwd" else "assigned:x:59243:"
                path.write_text(original + record + "\n")
                self.reject()
                path.write_text(original)

    def test_rejects_redirected_base_checks(self):
        for name in ("etc/debian_version", "etc/passwd", "usr/bin/python3", "usr/lib/python3/dist-packages/cryptography"):
            with self.subTest(name=name):
                path = self.root / name
                moved = self.base / path.name
                path.rename(moved)
                path.symlink_to(moved)
                self.reject()
                path.unlink()
                moved.rename(path)

    def test_refuses_other_users_primary_worker_group(self):
        with (self.root / "etc/passwd").open("a") as users:
            users.write("existing:x:1001:059243::/home/existing:/bin/bash\n")
        self.reject()

    def test_rejects_empty_cryptography_and_unreadable_stdlib(self):
        module = self.root / "usr/lib/python3.13/ssl.py"
        module.chmod(0o600)
        self.reject()
        module.chmod(0o644)
        package = self.root / "usr/lib/python3/dist-packages/cryptography"
        package.rename(self.base / "saved")
        package.mkdir(mode=0o755)
        self.reject()

    def test_worker_must_be_able_to_execute_python(self):
        (self.root / "usr/bin/python3.13").chmod(0o750)
        self.reject()

    def test_worker_must_be_able_to_traverse_runtime_paths(self):
        for name in ("usr", "usr/bin", "usr/lib", "usr/lib/python3.13", "usr/lib/python3/dist-packages/cryptography", "srv"):
            with self.subTest(name=name):
                directory = self.root / name
                directory.chmod(0o750)
                self.reject()
                directory.chmod(0o755)

    def test_refuses_preexisting_sshd_aliases(self):
        alias = self.units / "sshd.service"
        for target in ("ssh.service", "/tmp/ssh.service", "/usr/lib/systemd/system/../system/ssh.service"):
            alias.symlink_to(target)
            self.reject()
            self.assertEqual(os.readlink(alias), target)
            alias.unlink()
        vendor = self.root / "usr/lib/systemd/system/ssh.service"
        vendor.parent.mkdir(parents=True)
        vendor.write_text("untouched")
        alias.symlink_to("/usr/lib/systemd/system/ssh.service")
        self.reject()
        self.assertEqual(vendor.read_text(), "untouched")
        self.assertEqual(os.readlink(alias), "/usr/lib/systemd/system/ssh.service")

    def test_missing_late_input_never_mutates_image(self):
        source = self.base / "recipe"
        source.mkdir()
        for name in ("worker.py", "rollback.py", "srv-openshell.mount"):
            (source / name).write_bytes(b"sample")
        with mock.patch.object(stage_image, "__file__", str(source / "stage_image.py")), \
             mock.patch.object(os, "mkdir", wraps=os.mkdir) as mkdir:
            self.reject()
            mkdir.assert_not_called()

    def test_partial_file_write_unwinds_new_tree(self):
        self.wants.rmdir()
        self.units.rmdir()
        self.units.parent.rmdir()
        before = live_descriptors()
        write = os.write
        def partial(fd, data):
            write(fd, data[:2])
            raise OSError("disk full during write")
        with mock.patch.object(os, "write", side_effect=partial) as broken:
            self.reject()
            self.assertTrue(broken.called)
        self.assertEqual(live_descriptors(), before)
        stage_image.stage(self.root)

    def test_late_alias_is_never_replaced(self):
        publish = os.link
        alias = self.units / "sshd.service"

        def insert(source, name, **kwargs):
            if name == alias.name:
                alias.symlink_to("concurrent")
            publish(source, name, **kwargs)

        with mock.patch.object(os, "link", insert), self.assertRaises(FileExistsError):
            stage_image.stage(self.root)
        self.assertEqual(os.readlink(alias), "concurrent")
        self.assertFalse(self.worker.exists())

    def test_rollback_preserves_substituted_mask(self):
        publish = os.link
        target = self.units / "ssh.service"

        def substitute(source, name, **kwargs):
            publish(source, name, **kwargs)
            if name == target.name:
                target.unlink()
                target.symlink_to("concurrent")
                signal.raise_signal(signal.SIGTERM)

        with mock.patch.object(os, "link", substitute), self.assertRaises((ValueError, InterruptedError)):
            stage_image.stage(self.root)
        self.assertEqual(os.readlink(target), "concurrent")
        self.assertFalse(self.worker.exists())

    def test_final_check_detects_earlier_mask_change(self):
        publish = os.link
        target = self.units / "ssh.service"

        def replace(source, name, **kwargs):
            publish(source, name, **kwargs)
            if name == "sshd.service":
                target.unlink()
                target.symlink_to("other")

        with mock.patch.object(os, "link", replace), self.assertRaises(ValueError):
            stage_image.stage(self.root)
        self.assertEqual(os.readlink(target), "other")
        self.assertFalse(self.worker.exists())

    def test_worker_alias_with_drop_in(self):
        alias = self.units / "alternate.service"
        alias.symlink_to("/etc/systemd/system/openshell-worker.service")
        override = self.units / "alternate.service.d"
        override.mkdir()
        (override / "override.conf").write_text("[Service]\nUser=root\n")
        self.reject()

    def test_late_directory_mode(self):
        link = os.link
        for mode in (0o777, 0o700):
            def mutate(source, name, **kwargs):
                link(source, name, **kwargs)
                if name == "sshd.service":
                    self.worker.chmod(mode)
            with mock.patch.object(os, "link", mutate):
                self.reject()

    def test_in_place_publication_change(self):
        publish = os.link
        for change in (lambda p: p.write_bytes(b""), lambda p: p.chmod(0o666)):
            def mutate(source, name, **kwargs):
                publish(source, name, **kwargs)
                if name == "sshd.service":
                    change(self.worker / "worker.py")

            with mock.patch.object(os, "link", mutate):
                self.reject()

    def test_private_cleanup_failure_unwinds_outputs(self):
        before = set(self.root.rglob("*"))
        unlink = os.unlink
        failed = False

        def fail(name, **kwargs):
            nonlocal failed
            if name == "sshd.service" and not failed:
                failed = True
                raise OSError("private cleanup failed")
            unlink(name, **kwargs)

        with mock.patch.object(os, "unlink", fail), self.assertRaises(OSError):
            stage_image.stage(self.root)
        self.assertFalse(self.worker.exists())
        self.assertEqual(list(self.units.iterdir()), [self.wants])
        self.assertFalse(list(self.wants.iterdir()))

        self.assertTrue(failed)
        self.assertEqual(set(self.root.rglob("*")), before)

    def test_restore_conflict_still_removes_other_outputs(self):
        ops = stage_image.discard.__globals__
        move = ops["move"]
        target = self.units / "sshd.service"

        def substitute(base, name, dest, private):
            if name == target.name:
                target.unlink()
                target.write_text("first replacement")
            move(base, name, dest, private)
            if name == target.name:
                target.write_text("later replacement")

        link = os.link
        def fail(source, name, **kwargs):
            if name == "ssh.socket":
                raise OSError("stop")
            link(source, name, **kwargs)
        with mock.patch.dict(ops, move=substitute), mock.patch.object(os,"link",fail), self.assertRaises(OSError):
            stage_image.stage(self.root)
        self.assertEqual(target.read_text(), "later replacement")
        self.assertFalse(self.worker.exists())
        self.assertEqual(set(self.units.iterdir()), {self.wants, target})
        saved, = self.root.glob(".rollback-*/*")
        self.assertEqual(saved.read_text(), "first replacement")

    def test_reserved_cleanup_before_commit(self):
        remove = os.rmdir
        failed = False
        def fail(name, **kwargs):
            nonlocal failed
            if str(name).startswith(".rollback-") and not failed:
                failed = True
                raise OSError("temporary cleanup error")
            remove(name, **kwargs)
        with mock.patch.object(os,"rmdir",fail):
            self.reject()
        self.assertTrue(failed)
        stage_image.stage(self.root)

    def test_late_override(self):
        link = os.link
        override = self.units / "openshell-worker.service.d"
        def replace(source, name, **kwargs):
            link(source, name, **kwargs)
            if name == "ssh.service":
                override.mkdir()
                (override / "override.conf").write_text("[Service]\nUser=root\n")
        with mock.patch.object(os,"link",replace), self.assertRaises(ValueError):
            stage_image.stage(self.root)
        self.assertTrue(override.is_dir())
        self.assertFalse(self.worker.exists())

    def test_last_instant_rollback_replacement(self):
        ops = stage_image.discard.__globals__
        move = ops["move"]
        mount = self.units / "srv-openshell.mount"

        def substitute(base, name, dest, target):
            if name == mount.name:
                mount.unlink()
                mount.write_text("keep")
            move(base, name, dest, target)

        with mock.patch.dict(ops, move=substitute), mock.patch.object(os, "symlink", side_effect=OSError), self.assertRaises(OSError):
            stage_image.stage(self.root)
        self.assertEqual(mount.read_text(), "keep")

    def test_allocation_failure_throughout_rollback(self):
        mkdir = os.mkdir
        full = False

        def allocate(*args, **kwargs):
            if full:
                raise OSError(errno.ENOSPC, "no inodes")
            return mkdir(*args, **kwargs)

        def exhaust(*args, **kwargs):
            nonlocal full
            full = True
            raise OSError(errno.ENOSPC, "no space")

        with mock.patch.object(os, "mkdir", allocate), mock.patch.object(os, "symlink", exhaust):
            self.reject()
        self.assertTrue(full)
        stage_image.stage(self.root)

    def test_real_descriptor_limit(self):
        import resource

        limits = resource.getrlimit(resource.RLIMIT_NOFILE)
        write = os.write
        def limit(fd, data):
            resource.setrlimit(resource.RLIMIT_NOFILE, (fd + 1, limits[1]))
            return write(fd, data)
        before = set(self.root.rglob("*"))
        try:
            with mock.patch.object(os, "write", limit), self.assertRaises(OSError) as failure:
                stage_image.stage(self.root)
        finally:
            resource.setrlimit(resource.RLIMIT_NOFILE, limits)
        self.assertEqual(failure.exception.errno, errno.EMFILE)
        self.assertEqual(set(self.root.rglob("*")), before)

    def test_replaced_directory_is_never_chmodded_or_removed(self):
        mkdir = os.mkdir
        def replace(name, *args, **kwargs):
            mkdir(name, *args, **kwargs)
            if name == self.worker.name:
                if self.worker.exists():
                    self.worker.rename(self.base / "original")
                mkdir(self.worker, 0o700)

        with mock.patch.object(os, "mkdir", replace), self.assertRaises((OSError, ValueError)):
            stage_image.stage(self.root)
        self.assertEqual(stat.S_IMODE(self.worker.stat().st_mode), 0o700)
        self.assertEqual(list(self.worker.iterdir()), [])

    def test_pinned_units_no_longer_boot_visible(self):
        link = os.link
        def replace(source, name, **kwargs):
            link(source, name, **kwargs)
            if name == "ssh.service":
                self.units.rename(self.base / "old")
                self.units.mkdir()
        with mock.patch.object(os, "link", replace), self.assertRaises(ValueError):
            stage_image.stage(self.root)
        self.assertFalse(self.worker.exists())
        self.assertEqual(list(self.units.iterdir()), [])
        self.assertEqual(list((self.base / "old").iterdir()), [self.base / "old" / self.wants.name])

    def test_descriptor_exhaustion_unwinds_output(self):
        with mock.patch.object(os, "dup", side_effect=OSError(errno.EMFILE, "full")), \
             mock.patch.object(os, "write", side_effect=OSError(errno.EMFILE, "full")) as write:
            self.reject()
            write.assert_called_once()

    def test_replaced_scratch_directory_is_never_removed(self):
        publish = os.link
        swapped = []

        def swap(source, name, **kwargs):
            publish(source, name, **kwargs)
            if name == "sshd.service":
                scratch, = self.root.glob(".openshell-*")
                scratch.rename(self.base / "original-scratch")
                scratch.mkdir(mode=0o700)
                swapped.append((scratch, scratch.stat()))

        with mock.patch.object(os, "link", swap), self.assertRaises(ValueError):
            stage_image.stage(self.root)
        self.assertEqual(len(swapped), 1)
        scratch, replacement = swapped[0]
        self.assertTrue(scratch.is_dir())
        self.assertTrue(os.path.samestat(replacement, scratch.stat()))
        self.assertEqual(list((self.base / "original-scratch").iterdir()), [])
        self.assertFalse(self.worker.exists())
        self.assertEqual(list(self.units.iterdir()), [self.wants])
        self.assertFalse(list(self.wants.iterdir()))
        scratch.rmdir()
        stage_image.stage(self.root)
        self.assertEqual(list(self.root.glob(".openshell-*")), [])
