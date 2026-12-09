import os
from pathlib import Path
import subprocess
import tempfile
import unittest

RUN = Path(__file__).parent / 'rootfs/usr/local/bin/octo-gateway-firewall'


class FirewallTests(unittest.TestCase):
    def test_enforces_default_deny_allows_gateway_ports_from_metadata_cidr_and_enables_ufw(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            ufw = root / 'ufw'
            ufw.write_text('#!/bin/bash\nprintf "%s\\n" "$*" >> "$RECORD"\n')
            ufw.chmod(0o755)
            curl = root / 'curl'
            curl.write_text('#!/bin/bash\nprintf "10.200.0.0/16"\n')
            curl.chmod(0o755)
            record = root / 'calls'
            result = subprocess.run(
                ['bash', str(RUN)],
                env={**os.environ, 'PATH': f'{root}:{os.environ["PATH"]}', 'RECORD': str(record)},
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(
                record.read_text().splitlines(),
                [
                    'default deny incoming',
                    *[f'allow proto tcp from 10.200.0.0/16 to any port {port}' for port in (3001, 3003, 30873)],
                    '--force enable',
                ],
            )

    def test_falls_back_to_default_cidr_only_when_metadata_is_unset(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            ufw = root / 'ufw'
            ufw.write_text('#!/bin/bash\nprintf "%s\\n" "$*" >> "$RECORD"\n')
            ufw.chmod(0o755)
            curl = root / 'curl'
            curl.write_text('#!/bin/bash\nexit 22\n')
            curl.chmod(0o755)
            record = root / 'calls'
            result = subprocess.run(
                ['bash', str(RUN)],
                env={**os.environ, 'PATH': f'{root}:{os.environ["PATH"]}', 'RECORD': str(record)},
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(
                record.read_text().splitlines(),
                [
                    'default deny incoming',
                    *[f'allow proto tcp from 10.117.0.0/17 to any port {port}' for port in (3001, 3003, 30873)],
                    '--force enable',
                ],
            )

    def test_rejects_invalid_cluster_pod_cidr(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            ufw = root / 'ufw'
            ufw.write_text('#!/bin/bash\nexit 0\n')
            ufw.chmod(0o755)
            for bad in ('any; rm -rf /', '999.0.0.1/24', '999.999.999.999/32', '256.0.0.1/16', '0.0.0.0/0', '10.0.0.0/7', '10.0.0.1/33'):
                with self.subTest(cidr=bad):
                    result = subprocess.run(
                        ['bash', str(RUN)],
                        env={**os.environ, 'PATH': f'{root}:{os.environ["PATH"]}', 'OCTO_CLUSTER_POD_CIDR': bad},
                        capture_output=True,
                        text=True,
                    )
                    self.assertNotEqual(result.returncode, 0, f'expected failure for {bad}')

    def test_stops_when_firewall_rule_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            mock = root / 'ufw'
            mock.write_text('#!/bin/bash\nexit 23\n')
            mock.chmod(0o755)
            curl = root / 'curl'
            curl.write_text('#!/bin/bash\nexit 22\n')
            curl.chmod(0o755)
            result = subprocess.run(
                ['bash', str(RUN)],
                env={**os.environ, 'PATH': f'{root}:{os.environ["PATH"]}'},
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 23, result.stderr)


if __name__ == '__main__':
    unittest.main()
