from contextlib import ExitStack
import errno
import os
from pathlib import Path
import stat
import tempfile
import unittest
from unittest import mock

import rollback


class Rollback(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.base = os.open(self.root, os.O_RDONLY | os.O_DIRECTORY)
        self.addCleanup(os.close, self.base)
        self.target = self.root / "candidate"
        self.target.write_text("created")
        self.expected = self.target.stat()

    def discard(self):
        return rollback.discard(self.base, self.target.name, self.expected, os.unlink)

    @mock.patch.object(os, "chmod", side_effect=NotImplementedError)
    def test_restrictive_umask_during_cleanup(self, _chmod):
        previous = os.umask(0o777)
        try:
            with rollback.workspace(self.base) as (private, _):
                self.assertEqual(stat.S_IMODE(os.fstat(private).st_mode), 0o700)
            self.assertTrue(self.discard())
        finally:
            observed = os.umask(previous)
        self.assertEqual(observed, 0o777)
        self.assertEqual(list(self.root.iterdir()), [])

    def test_unmasked_workspace_repairs_restrictive_umask_without_mutating_umask(self):
        for mask in (0o177, 0o477, 0o777):
            with self.subTest(mask=oct(mask)):
                target = self.root / f"candidate-{mask:o}"
                target.write_text("created")
                expected = target.stat()
                previous = os.umask(mask)
                try:
                    with mock.patch.object(os, "umask", side_effect=AssertionError("umask mutated")):
                        with rollback.workspace(self.base, adjust_mask=False) as (private, _):
                            self.assertEqual(stat.S_IMODE(os.fstat(private).st_mode), 0o700)
                            self.assertTrue(
                                rollback.discard(self.base, target.name, expected, os.unlink, private)
                            )
                finally:
                    observed = os.umask(previous)
                self.assertEqual(observed, mask)
                self.assertFalse(target.exists())
                self.assertFalse(list(self.root.glob(".rollback-*")))

    def test_unmasked_workspace_rejects_group_or_world_accessible_substitution(self):
        mkdir = os.mkdir
        for bad_mode in (0o755, 0o055):
            with self.subTest(bad_mode=oct(bad_mode)):
                def substitute(name, mode, *, dir_fd):
                    mkdir(name, 0o700, dir_fd=dir_fd)
                    os.chmod(name, bad_mode, dir_fd=dir_fd)

                with (
                    mock.patch.object(os, "mkdir", side_effect=substitute),
                    self.assertRaises(PermissionError),
                ):
                    with rollback.workspace(self.base, adjust_mask=False):
                        self.fail("non-private workspace should be rejected")
                retained = list(self.root.glob(".rollback-*"))
                self.assertEqual(len(retained), 1)
                self.assertEqual(stat.S_IMODE(retained[0].stat().st_mode), bad_mode)
                retained[0].rmdir()

    def test_failed_workspace_restores_umask(self):
        previous = os.umask(0o717)
        try:
            with mock.patch.object(os, "mkdir", side_effect=FileExistsError), self.assertRaises(FileExistsError):
                self.discard()
        finally:
            observed = os.umask(previous)
        self.assertEqual(observed, 0o717)
        self.assertEqual(self.target.read_text(), "created")

    def substitute(self):
        self.target.rename(self.root / "original")
        self.target.write_text("first replacement")

    def test_known_replacement_never_claimed(self):
        self.substitute()
        with mock.patch.object(rollback, "move") as move:
            self.assertFalse(self.discard())
            move.assert_not_called()
        self.assertEqual(self.target.read_text(), "first replacement")
        self.assertFalse(list(self.root.glob(".rollback-*")))

    def test_io_error_during_restoration_keeps_cause_and_recovery_path(self):
        move = rollback.move
        failure = OSError(errno.EIO, "restore failed")

        def race(base, name, destination, entry):
            if base != self.base:
                raise failure
            self.substitute()
            move(base, name, destination, entry)

        with mock.patch.object(rollback, "move", race), self.assertRaises(OSError) as caught:
            self.discard()
        self.assertEqual(caught.exception.errno, errno.EIO)
        self.assertIs(caught.exception.__cause__, failure)
        self.assertEqual((self.root / caught.exception.filename).read_text(), "first replacement")

    def test_replacement_during_restoration_reports_recovery_path(self):
        move = rollback.move

        def race(base, name, destination, entry):
            if base == self.base:
                self.substitute()
            else:
                self.target.write_text("second replacement")
            move(base, name, destination, entry)

        with mock.patch.object(rollback, "move", race), self.assertRaises(FileExistsError) as caught:
            self.discard()
        self.assertEqual(self.target.read_text(), "second replacement")
        self.assertEqual((self.root / "original").read_text(), "created")
        retained, = self.root.glob(".rollback-*/*")
        self.assertEqual(retained.read_text(), "first replacement")
        self.assertEqual(caught.exception.filename, str(retained.relative_to(self.root)))
        self.assertIn(caught.exception.filename, str(caught.exception))

    def test_shared_workspace_preserves_restore_conflict_when_second_callback_raises_oserror(self):
        move = rollback.move

        def race(base, name, destination, entry):
            if base == self.base:
                self.substitute()
            else:
                self.target.write_text("second replacement")
            move(base, name, destination, entry)

        def fail_second():
            raise OSError(errno.EIO, "second cleanup failed")

        def provision():
            with rollback.workspace(self.base, adjust_mask=False) as (private, _):
                with ExitStack() as stack:
                    # Discard runs first. The next failure must retain its conflict.
                    stack.callback(fail_second)
                    stack.callback(
                        rollback.discard,
                        self.base,
                        self.target.name,
                        self.expected,
                        os.unlink,
                        private,
                        "first",
                    )
                    raise RuntimeError("provisioning failed")

        with mock.patch.object(rollback, "move", race), self.assertRaises(OSError) as caught:
            provision()
        self.assertEqual(caught.exception.errno, errno.EIO)
        conflict = caught.exception.__context__
        self.assertIsInstance(conflict, rollback.RestoreConflict)
        retained, = self.root.glob(".rollback-*/*")
        self.assertEqual(retained.read_text(), "first replacement")
        self.assertEqual(conflict.filename, str(retained.relative_to(self.root)))
