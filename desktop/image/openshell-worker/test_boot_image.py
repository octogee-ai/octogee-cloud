"""Offline boot disk tests. No mounts or root privileges required."""
from argparse import Namespace
import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

import boot_image


class BootDisk(unittest.TestCase):
    def setUp(self):
        self.work = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.base = self.work / "debian.raw"
        self.image = self.work / "candidate.raw"
        self.base.write_bytes(b"efi" + b"root" + b"gpt")
        self.pin = hashlib.sha256(self.base.read_bytes()).hexdigest()

    def test_copy_only_after_authentication_never_replace_an_output(self):
        with self.assertRaises(ValueError):
            boot_image.copy_base(self.base, "0"*64, self.image)
        self.assertFalse(self.image.exists())
        boot_image.copy_base(self.base, self.pin, self.image)
        self.assertEqual(self.image.read_bytes(), self.base.read_bytes())
        self.image.write_bytes(b"preserve")
        with self.assertRaises(FileExistsError):
            boot_image.copy_base(self.base, self.pin, self.image)
        self.assertEqual(self.image.read_bytes(), b"preserve")
        alias = self.work / "alias"
        alias.symlink_to(self.base)
        with self.assertRaises((ValueError, OSError)):
            boot_image.copy_base(alias, self.pin, self.work / "unused")

    def test_verification_never_creates_its_own_candidate(self):
        args = Namespace(command="verify", base=self.base, output=self.image, runtime=self.work, image=self.image)
        with self.assertRaises(ValueError):
            boot_image.assemble(args)
        self.assertFalse(self.image.exists())

    @unittest.skipUnless(sys.platform == "linux" and shutil.which("mkfs.ext4"), "Linux e2fsprogs")
    def test_real_clean_ext4_root_is_accepted_at_its_own_offset(self):
        with self.image.open("xb") as disk:
            disk.truncate(33 << 20)
        subprocess.run(["mkfs.ext4", "-q", "-E", "offset=1048576", self.image, "32M"], check=True)
        boot_image.require_clean(self.image, 1 << 20)
        with self.assertRaises(ValueError):
            boot_image.require_clean(self.image, 0)

    def test_preserve_bootloader_and_partition_table(self):
        for contents in (b"efinew!gpt", b"BADnew!gpt", b"efinew!BAD", b"efinew!gp", b"efinew!gpt!"):
            self.image.write_bytes(contents)
            expected = hashlib.sha256(contents).hexdigest()
            with self.subTest(disk=contents):
                if contents == b"efinew!gpt":
                    self.assertEqual(boot_image.check_disk(self.base, self.image, (3, 4), expected), expected)
                else:
                    with self.assertRaises(ValueError):
                        boot_image.check_disk(self.base, self.image, (3, 4), expected)
        self.image.write_bytes(b"efinew!gpt")
        with self.assertRaises(ValueError):
            boot_image.check_disk(self.base, self.image, (3, 4), self.pin)

    def test_dedicated_gpt_layout(self):
        esp = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b 2048 262144"
        root = "0fc63daf-8483-4772-8e79-3d69d8477de4 264192 1832927"
        self.assertEqual(boot_image.layout([esp, root], 1 << 30), (264192*512, 1832927*512))
        for rows in ([esp], [root, root], [esp, root, root], [esp, root.replace("264192", "264191")],
                     [esp, root.replace("1832927", "1832961")], [esp, root.replace("1832927", "0")]):
            with self.subTest(table=rows), self.assertRaises(ValueError):
                boot_image.layout(rows, 1 << 30)

    @unittest.skipUnless(sys.platform == "linux", "Linux image attributes")
    def test_independent_replay_covers_host_policy_links_and_capabilities(self):
        tree = self.work / "reference"
        units = tree / "etc/systemd/system"
        units.mkdir(parents=True)
        (units / "ssh.service").symlink_to("/dev/null")
        payload = tree / "initrd"
        payload.write_bytes(b"trusted kernel input")
        payload.chmod(0o644)
        (tree / "copy").write_bytes(payload.read_bytes())
        (tree / "copy").chmod(0o644)
        expected = boot_image.tree_digest(tree)
        for change in ("kernel", "mode", "override", "mask", "hardlink", "xattr", "fifo"):
            copy = self.work / change
            shutil.copytree(tree, copy, symlinks=True)
            target = copy / "initrd"
            os.utime(target, (0, 0))
            self.assertEqual(boot_image.tree_digest(copy), expected)
            with self.subTest(change=change):
                if change == "kernel":
                    target.write_bytes(b"different kernel input")
                elif change == "mode":
                    target.chmod(0o4644)
                elif change == "override":
                    (copy / "etc/systemd/system/service.d").mkdir()
                elif change == "mask":
                    mask = copy / "etc/systemd/system/ssh.service"
                    mask.unlink()
                    mask.symlink_to("/etc/passwd")
                elif change == "hardlink":
                    (copy / "copy").unlink()
                    os.link(target, copy / "copy")
                elif change == "xattr":
                    os.setxattr(target, "user.marker", b"changed")
                else:
                    os.mkfifo(copy / "pipe")
                    with self.assertRaises(ValueError):
                        boot_image.tree_digest(copy)
                    continue
                self.assertNotEqual(boot_image.tree_digest(copy), expected)

    def test_never_mount_a_root_requiring_recovery(self):
        # Linux ext4 superblock. Even an otherwise clean volume can have
        # pending journal/orphan recovery that ro,noload would skip.
        block = bytearray(1024)
        block[0x38:0x3c] = bytes.fromhex("53 ef 01 00")
        block[0x5c] = 4
        block[0xe0] = 8
        disk = bytes(2048)
        self.image.write_bytes(disk + block)
        boot_image.require_clean(self.image, 1024)
        for offset, value in ((0x38, 0), (0x3a, 0), (0x3a, 3), (0x60, 4), (0x60, 8),
                              (0x66, 1), (0xe4, 1), (0xe8, 2), (0xe0, 0)):
            invalid = block.copy()
            invalid[offset] = value
            self.image.write_bytes(disk + invalid)
            with self.subTest(field=offset), self.assertRaises(ValueError):
                boot_image.require_clean(self.image, 1024)

    def test_require_debian_13_amd64_with_boot_packages(self):
        packages = ["systemd", "python3.13-minimal", "python3-cryptography", "shim-signed",
                    "grub-efi-amd64-signed", "linux-image-cloud-amd64", "ca-certificates"]
        rows = [f"{name}\t43.0\tamd64\tinstalled" for name in packages]
        expected = boot_image.debian_packages("13.8", rows)
        self.assertEqual(expected, boot_image.debian_packages("13.8", rows[::-1]))
        self.assertNotEqual(expected, boot_image.debian_packages("13.8", rows + ["apt\t1\tamd64\tinstalled"]))
        for version, inventory in [("12.2", rows), ("13.8", rows[1:]), ("13.8", rows + [rows[0]]),
                                   ("13.8", [row.replace("amd64\t", "arm64\t") for row in rows]),
                                   ("13.8", [row.replace("43.0", "41.0.7-1") for row in rows]),
                                   ("13.8", rows + ["google-guest-agent\t1\tamd64\tinstalled"]),
                                   ("13.8", [row.replace("installed", "unpacked") for row in rows])]:
            with self.subTest(version=version, inventory=inventory), self.assertRaises(ValueError):
                boot_image.debian_packages(version, inventory)
