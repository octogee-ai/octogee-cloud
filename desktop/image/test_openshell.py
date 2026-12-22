import hashlib
import io
import os
from pathlib import Path
import re
import stat
import subprocess
import tarfile
import tempfile
import unittest

HERE = Path(__file__).parent
CUSTOMIZE = HERE / 'customize.sh'
BUILD = HERE / 'build.sh'
PIPELINE = HERE / 'pipeline.sh'
SERVICE = HERE / 'rootfs/etc/systemd/system/octo-openshell-gateway.service'
WRAPPER = HERE / 'rootfs/usr/local/bin/octo-openshell-gateway'
POLICY = HERE / 'rootfs/etc/octogee/openshell-builder-policy.yaml'

PINNED_DRIVER_SHA256_X86_64 = 'ac78851c1913aebde0fa952266f8cdd77515b67941ed3abaa165e81fd4733efc'
PINNED_VERSION = '0.1.12'
PINNED_CLI_SHA256_X86_64 = 'c7a405a031cd2900d04a6489980a01653b6adac003b821dba0d5cc0e46240b5d'
PINNED_CLI_SHA256_AARCH64 = '8eb74835466f39ca82d053462441680704b858410eacc42a9d5d9b735ea9f6bd'
PINNED_GATEWAY_SHA256_X86_64 = '7bc66d05fce1f374f5d1b3a03b85ffb3feeb89a90c3caec60fed597b7577b6b5'

PINNED_SANDBOX_SHA256_X86_64 = '7e6c96f67a13edbbc6f2c7e15ba449301e8279757e22c9c0bc8c94735d3a994e'

MOCK_SHA256SUM = r'''#!/usr/bin/env python3
import hashlib
import json
import os
import pathlib
import sys

alias_map = json.loads(os.environ.get('SHA256_ALIAS_MAP', '{}'))
for raw in sys.stdin:
    line = raw.strip()
    if not line:
        continue
    expected, target = line.split(None, 1)
    if os.environ.get('SHA256_CALLS'):
        with open(os.environ['SHA256_CALLS'], 'a') as f:
            f.write(expected + '\n')
    actual = hashlib.sha256(pathlib.Path(target).read_bytes()).hexdigest()
    accepted = alias_map.get(expected, expected)
    if actual != accepted:
        print(f'{target}: FAILED', file=sys.stderr)
        sys.exit(1)
'''


def make_tarball(entries):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode='w:gz') as archive:
        for name, body in entries.items():
            info = tarfile.TarInfo(name)
            info.size = len(body)
            info.mode = 0o755
            archive.addfile(info, io.BytesIO(body))
    return buf.getvalue()


def extract_customize_openshell_config():
    text = CUSTOMIZE.read_text()
    start = text.index('OPENSHELL_PINNED_VERSION=')
    end = text.index('\nlog() {', start)
    return text[start:end]


def extract_customize_openshell_functions():
    text = CUSTOMIZE.read_text()
    start = text.index('install_openshell_tarball() {')
    end = text.index('\nlog "packages from the Arch Linux Archive snapshot', start)
    return text[start:end]


class OpenShellInstallerHookTests(unittest.TestCase):
    def run_installer(self, env_overrides=None, served_files=None, sha256_alias_map=None):
        config = extract_customize_openshell_config()
        functions = extract_customize_openshell_functions()
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            bin_dir = root / 'mock-bin'
            bin_dir.mkdir()
            install_dir = root / 'install'
            served_dir = root / 'served'
            served_dir.mkdir()
            for name, payload in (served_files or {}).items():
                (served_dir / name).write_bytes(payload)

            curl = bin_dir / 'curl'
            curl.write_text(
                '#!/usr/bin/env python3\n'
                'import os, shutil, sys\n'
                'args = sys.argv[1:]\n'
                'url = next(a for a in args if a.startswith("https://"))\n'
                'with open(os.environ["CURL_CALLS"], "a") as f: f.write(url + "\\n")\n'
                'src = os.path.join(os.environ["SERVED_DIR"], url.rsplit("/", 1)[1])\n'
                'if not os.path.exists(src): sys.exit(22)\n'
                'shutil.copyfile(src, args[args.index("-o") + 1])\n'
            )
            curl.chmod(0o755)

            sha256sum = bin_dir / 'sha256sum'
            sha256sum.write_text(MOCK_SHA256SUM)
            sha256sum.chmod(0o755)

            systemctl = bin_dir / 'systemctl'
            systemctl.write_text('#!/bin/bash\nprintf "%s\\n" "$*" >> "$SYSTEMCTL_CALLS"\n')
            systemctl.chmod(0o755)

            script = (
                'set -euo pipefail\n'
                'log() { printf "%s\\n" "$*"; }\n'
                'OPENSHELL_RELEASE_BASE_URL="${OPENSHELL_RELEASE_BASE_URL:-https://releases.example}"\n'
                'OPENSHELL_INSTALL_DIR="${OPENSHELL_INSTALL_DIR:-' + str(install_dir) + '}"\n'
                + config
                + '\n'
                + functions
                + '\ninstall_openshell\n'
            )
            env = {
                **os.environ,
                'PATH': f'{bin_dir}:{os.environ["PATH"]}',
                'CURL_CALLS': str(root / 'curl-calls'),
                'SHA256_CALLS': str(root / 'sha256-calls'),
                'SYSTEMCTL_CALLS': str(root / 'systemctl-calls'),
                'SERVED_DIR': str(served_dir),
            }
            if sha256_alias_map:
                import json
                env['SHA256_ALIAS_MAP'] = json.dumps(sha256_alias_map)
            for key in (
                'BASE_ONLY',
                'OCTOGEE_INSTALL_OPENSHELL',
                'OPENSHELL_VERSION',
                'OPENSHELL_ARCH',
                'OPENSHELL_SHA256',
                'OPENSHELL_GATEWAY_SHA256',
                'OPENSHELL_TARBALL_URL',
                'OPENSHELL_GATEWAY_TARBALL_URL',
            ):
                env.pop(key, None)
            if env_overrides:
                env.update(env_overrides)
            result = subprocess.run(['bash', '-c', script], env=env, capture_output=True, text=True, timeout=10)
            calls = (root / 'curl-calls').read_text().splitlines() if (root / 'curl-calls').exists() else []
            sha256_calls = (root / 'sha256-calls').read_text().splitlines() if (root / 'sha256-calls').exists() else []
            systemctl_calls = (root / 'systemctl-calls').read_text().splitlines() if (root / 'systemctl-calls').exists() else []
            installed = sorted(p.name for p in install_dir.iterdir()) if install_dir.exists() else []
            self.last_sha256_calls = sha256_calls
            return result, calls, installed, systemctl_calls

    def test_skips_when_sha256_pin_is_unset_without_downloading(self):
        result, calls, installed, systemctl_calls = self.run_installer()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('skipped (set OPENSHELL_SHA256', result.stdout)
        self.assertEqual(calls, [])
        self.assertEqual(installed, [])
        self.assertEqual(systemctl_calls, [])

    def test_refuses_non_hex_or_placeholder_sha256_before_downloading(self):
        for bad in ('TODO', 'REPLACE_ME', 'A' * 64, '0' * 63, 'g' * 64):
            with self.subTest(sha256=bad):
                result, calls, installed, systemctl_calls = self.run_installer({'OPENSHELL_SHA256': bad})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('64-character lowercase hex SHA-256', result.stderr)
                self.assertEqual(calls, [])
                self.assertEqual(installed, [])
                self.assertEqual(systemctl_calls, [])

    def test_refuses_tampered_tarball_without_installing(self):
        good = make_tarball({'openshell': b'#!/bin/sh\necho "openshell 0.1.11"\n'})
        tampered = make_tarball({'openshell': b'#!/bin/sh\necho "evil"\n'})
        result, calls, installed, systemctl_calls = self.run_installer(
            {'OPENSHELL_SHA256': hashlib.sha256(good).hexdigest()},
            served_files={'openshell-x86_64-unknown-linux-musl.tar.gz': tampered},
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(len(calls), 1)
        self.assertEqual(installed, [])
        self.assertEqual(systemctl_calls, [])

    def test_verifies_and_installs_pinned_openshell_and_gateway_tarballs(self):
        cli_tgz = make_tarball({'openshell-0.1.11/openshell': b'#!/bin/sh\necho "openshell 0.1.11"\n'})
        gw_tgz = make_tarball({'openshell-gateway': b'#!/bin/sh\necho "openshell-gateway 0.1.11"\n'})
        result, calls, installed, systemctl_calls = self.run_installer(
            {
                'OPENSHELL_SHA256': hashlib.sha256(cli_tgz).hexdigest(),
                'OPENSHELL_GATEWAY_SHA256': hashlib.sha256(gw_tgz).hexdigest(),
            },
            served_files={
                'openshell-x86_64-unknown-linux-musl.tar.gz': cli_tgz,
                'openshell-gateway-x86_64-unknown-linux-gnu.tar.gz': gw_tgz,
            },
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(len(calls), 2)
        self.assertEqual(installed, ['openshell', 'openshell-gateway'])
        self.assertEqual(systemctl_calls, ['enable octo-openshell-gateway.service'])

    def test_base_only_defers_enabling_openshell_service_until_preload_seal(self):
        cli_tgz = make_tarball({'openshell': b'#!/bin/sh\necho "openshell 0.1.12"\n'})
        result, calls, installed, systemctl_calls = self.run_installer(
            {
                'BASE_ONLY': '1',
                'OPENSHELL_SHA256': hashlib.sha256(cli_tgz).hexdigest(),
            },
            served_files={'openshell-x86_64-unknown-linux-musl.tar.gz': cli_tgz},
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(len(calls), 1)
        self.assertEqual(installed, ['openshell'])
        self.assertEqual(systemctl_calls, [])

    def test_opt_in_install_uses_pinned_v0112_digests_on_x86_64(self):
        cli_tgz = make_tarball({'openshell': b'#!/bin/sh\necho "openshell 0.1.12"\n'})
        gw_tgz = make_tarball({'openshell-gateway': b'#!/bin/sh\necho "openshell-gateway 0.1.12"\n'})
        driver_tgz = make_tarball({'openshell-driver-docker': b'#!/bin/sh\nexit 0\n'})
        sandbox_tgz = make_tarball({'openshell-sandbox': b'#!/bin/sh\nexit 0\n'})
        result, calls, installed, systemctl_calls = self.run_installer(
            {'OCTOGEE_INSTALL_OPENSHELL': '1'},
            served_files={
                'openshell-driver-docker-x86_64-unknown-linux-gnu.tar.gz': driver_tgz,
                'openshell-sandbox-x86_64-unknown-linux-musl.tar.gz': sandbox_tgz,
                'openshell-x86_64-unknown-linux-musl.tar.gz': cli_tgz,
                'openshell-gateway-x86_64-unknown-linux-gnu.tar.gz': gw_tgz,
            },
            sha256_alias_map={
                PINNED_DRIVER_SHA256_X86_64: hashlib.sha256(driver_tgz).hexdigest(),
                PINNED_SANDBOX_SHA256_X86_64: hashlib.sha256(sandbox_tgz).hexdigest(),
                PINNED_CLI_SHA256_X86_64: hashlib.sha256(cli_tgz).hexdigest(),
                PINNED_GATEWAY_SHA256_X86_64: hashlib.sha256(gw_tgz).hexdigest(),
            },
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(
            calls,
            [
                f'https://releases.example/v{PINNED_VERSION}/openshell-x86_64-unknown-linux-musl.tar.gz',
                f'https://releases.example/v{PINNED_VERSION}/openshell-gateway-x86_64-unknown-linux-gnu.tar.gz',
                f'https://releases.example/v{PINNED_VERSION}/openshell-sandbox-x86_64-unknown-linux-musl.tar.gz',
                f'https://releases.example/v{PINNED_VERSION}/openshell-driver-docker-x86_64-unknown-linux-gnu.tar.gz',
            ],
        )
        self.assertEqual(self.last_sha256_calls, [PINNED_CLI_SHA256_X86_64, PINNED_GATEWAY_SHA256_X86_64, PINNED_SANDBOX_SHA256_X86_64, PINNED_DRIVER_SHA256_X86_64])
        self.assertEqual(installed, ['openshell', 'openshell-driver-docker', 'openshell-gateway', 'openshell-sandbox'])
        self.assertEqual(systemctl_calls, ['enable octo-openshell-gateway.service'])

    def test_opt_in_install_rejects_mismatched_tarball_against_real_pinned_v0112_digest(self):
        tampered = make_tarball({'openshell': b'#!/bin/sh\necho "not-v0.1.12"\n'})
        result, calls, installed, systemctl_calls = self.run_installer(
            {'OCTOGEE_INSTALL_OPENSHELL': '1'},
            served_files={'openshell-x86_64-unknown-linux-musl.tar.gz': tampered},
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(calls, [f'https://releases.example/v{PINNED_VERSION}/openshell-x86_64-unknown-linux-musl.tar.gz'])
        self.assertEqual(self.last_sha256_calls, [PINNED_CLI_SHA256_X86_64])
        self.assertEqual(installed, [])
        self.assertEqual(systemctl_calls, [])

    def test_opt_in_install_uses_pinned_v0112_digests_on_aarch64(self):
        digests = {
            'openshell': PINNED_CLI_SHA256_AARCH64,
            'openshell-gateway': 'bff0f1361bcf15a30f87785aff6ae8882ed9a087662b0a57edb7fd008fdc1599',
            'openshell-sandbox': '07843e91676a078374b538fea167e7b2617215a7fb13426b10b3329718d43314',
            'openshell-driver-docker': '4e9e7d5cf543296038d632f5d9b785417246a631b7d93c766fc61215632632de',
        }
        files, aliases = {}, {}
        for name, digest in digests.items():
            libc = 'gnu' if name in ('openshell-gateway', 'openshell-driver-docker') else 'musl'
            archive = make_tarball({name: b'#!/bin/sh\nexit 0\n'})
            files[f'{name}-aarch64-unknown-linux-{libc}.tar.gz'] = archive
            aliases[digest] = hashlib.sha256(archive).hexdigest()
        result, calls, installed, systemctl_calls = self.run_installer(
            {'OCTOGEE_INSTALL_OPENSHELL': '1', 'OPENSHELL_ARCH': 'aarch64'},
            served_files=files, sha256_alias_map=aliases,
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(len(calls), 4)
        self.assertEqual(self.last_sha256_calls, list(digests.values()))
        self.assertEqual(installed, sorted(digests))
        self.assertEqual(systemctl_calls, ['enable octo-openshell-gateway.service'])

    def test_opt_in_install_honors_explicit_sha256_overrides(self):
        cli_tgz = make_tarball({'openshell': b'#!/bin/sh\necho "openshell custom"\n'})
        gw_tgz = make_tarball({'openshell-gateway': b'#!/bin/sh\necho "openshell-gateway custom"\n'})
        driver_tgz = make_tarball({'openshell-driver-docker': b'#!/bin/sh\nexit 0\n'})
        sandbox_tgz = make_tarball({'openshell-sandbox': b'#!/bin/sh\nexit 0\n'})
        cli_sha = hashlib.sha256(cli_tgz).hexdigest()
        gw_sha = hashlib.sha256(gw_tgz).hexdigest()
        result, calls, installed, systemctl_calls = self.run_installer(
            {
                'OCTOGEE_INSTALL_OPENSHELL': '1',
                'OPENSHELL_SHA256': cli_sha,
                'OPENSHELL_GATEWAY_SHA256': gw_sha,
            },
            sha256_alias_map={PINNED_DRIVER_SHA256_X86_64: hashlib.sha256(driver_tgz).hexdigest(),
                PINNED_SANDBOX_SHA256_X86_64: hashlib.sha256(sandbox_tgz).hexdigest()},
            served_files={
                'openshell-driver-docker-x86_64-unknown-linux-gnu.tar.gz': driver_tgz,
                'openshell-sandbox-x86_64-unknown-linux-musl.tar.gz': sandbox_tgz,
                'openshell-x86_64-unknown-linux-musl.tar.gz': cli_tgz,
                'openshell-gateway-x86_64-unknown-linux-gnu.tar.gz': gw_tgz,
            },
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.last_sha256_calls, [cli_sha, gw_sha, PINNED_SANDBOX_SHA256_X86_64, PINNED_DRIVER_SHA256_X86_64])
        self.assertEqual(installed, ['openshell', 'openshell-driver-docker', 'openshell-gateway', 'openshell-sandbox'])
        self.assertEqual(systemctl_calls, ['enable octo-openshell-gateway.service'])

    def test_opt_in_install_refuses_unpinned_version_without_explicit_sha256(self):
        result, calls, installed, systemctl_calls = self.run_installer(
            {'OCTOGEE_INSTALL_OPENSHELL': '1', 'OPENSHELL_VERSION': '0.1.99'},
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('no pinned OpenShell SHA-256 for version 0.1.99', result.stderr)
        self.assertEqual(calls, [])
        self.assertEqual(installed, [])
        self.assertEqual(systemctl_calls, [])

    def test_rejects_invalid_opt_in_flag_before_downloading(self):
        for bad in ('yes', 'true', '2'):
            with self.subTest(flag=bad):
                result, calls, installed, systemctl_calls = self.run_installer({'OCTOGEE_INSTALL_OPENSHELL': bad})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('invalid OCTOGEE_INSTALL_OPENSHELL', result.stderr)
                self.assertEqual(calls, [])
                self.assertEqual(installed, [])
                self.assertEqual(systemctl_calls, [])


class OpenShellSystemdAndWrapperTests(unittest.TestCase):
    def test_systemd_unit_is_opt_in_loopback_ordered_and_isolated_from_home(self):
        unit = SERVICE.read_text()
        self.assertIn('After=network-online.target docker.service', unit)
        self.assertIn('Before=octo-gateway-agent.service', unit)
        self.assertIn('WantedBy=multi-user.target docker.service', unit)
        self.assertIn('OPENSHELL_GATEWAY_HOST=127.0.0.1', unit)
        self.assertIn('OPENSHELL_BIND_ADDRESS=127.0.0.1', unit)
        self.assertIn('StateDirectory=octogee/openshell', unit)
        self.assertIn('OPENSHELL_STATE_DIR=/var/lib/octogee/openshell', unit)
        self.assertIn('ProtectHome=true', unit)
        self.assertIn('ExecStartPre=/usr/local/bin/octo-gateway-firewall', unit)
        self.assertIn('ExecStart=/usr/local/bin/octo-openshell-gateway', unit)
        self.assertNotIn('/home/octo', unit)
        self.assertTrue(os.access(WRAPPER, os.X_OK))

        # Disabled/opt-in unless OpenShell is installed: never unconditionally enabled
        # outside install_openshell(), and install_openshell runs after rootfs overlay copy.
        customize_text = CUSTOMIZE.read_text()
        self.assertLess(
            customize_text.index('cp -R --no-preserve=all "$HERE/rootfs/." /'),
            customize_text.rindex('\ninstall_openshell\n'),
        )
        outside_install = customize_text.split('install_openshell() {', 1)[0] + customize_text.split('\nlog "packages from the Arch Linux Archive snapshot', 1)[1]
        for line in outside_install.splitlines():
            if 'systemctl enable' in line:
                self.assertNotIn('octo-openshell-gateway.service', line)

    def test_quota_executable_mode_is_restored_after_overlay_copy(self):
        # The image copy discards the helper's execute bits. Exercise the
        # actual chmod arguments against a non-executable fixture.
        helper = '/usr/local/bin/octo-openshell-quota'
        customize = CUSTOMIZE.read_text()
        after_copy = customize.split('cp -R --no-preserve=all "$HERE/rootfs/." /', 1)[1]
        permissions = after_copy.split('\ninstall_openshell\n', 1)[0]
        commands = [line.split() for line in permissions.splitlines()
                    if line.startswith('chmod ') and helper in line.split()]
        self.assertEqual(len(commands), 1)
        with tempfile.TemporaryDirectory() as directory:
            fixture = Path(directory) / Path(helper).name
            fixture.write_text('#!/bin/sh\nexit 0\n')
            fixture.chmod(0o644)
            subprocess.run([*commands[0][:2], str(fixture)], check=True)
            self.assertEqual(stat.S_IMODE(fixture.stat().st_mode), 0o755)
            subprocess.run([str(fixture)], check=True)

    def test_quota_admission(self):
        subprocess.run(['go', 'test', '.'], cwd=HERE / 'openshell-quota', check=True,
                       env={**os.environ, 'GOWORK': 'off'}, timeout=180)

    def test_private_docker_socket_and_shared_container_budget(self):
        socket = (SERVICE.parent / 'octo-openshell-quota.socket').read_text()
        path = '/run/octo-openshell-quota/docker.sock'
        self.assertIn('ListenStream=' + path, socket)
        self.assertIn('SocketMode=0600', socket)
        self.assertIn('DirectoryMode=0700', socket)
        self.assertIn('Requires=octosandboxes.slice', socket)
        self.assertIn('Requires=octo-openshell-quota.socket', (SERVICE.parent / 'octo-openshell-quota.service').read_text())
        for key in ['Requires', 'After', 'PartOf']:
            self.assertIn(f'{key}=octo-openshell-quota.service', SERVICE.read_text())
        self.assertIn(f'socket_path = "{path}"', (POLICY.parent / 'openshell-gateway.toml').read_text())
        budget = (SERVICE.parent / 'octosandboxes.slice').read_text()
        for setting in ['CPUQuota=200%', 'MemoryMax=4G', 'MemorySwapMax=0', 'TasksMax=4096']:
            self.assertIn(setting, budget)
        self.assertIn('octo-openshell-quota check', (HERE / 'test.sh').read_text())

    def test_only_supervisor_gets_private_bridge_to_loopback(self):
        config = (POLICY.parent / 'openshell-gateway.toml').read_text()
        self.assertIn('compute_driver = "docker"', config)
        self.assertIn('supervisor_network_mode = "bridge"', config)
        self.assertIn('grpc_endpoint = "https://host.openshell.internal:17671"', config)
        socket = SERVICE.with_name('octo-openshell-relay@.socket').read_text()
        self.assertIn('BindToDevice=br-octo-sup', socket)
        self.assertIn('ListenStream=%i:17671', socket)
        self.assertIn('Service=octo-openshell-relay.service', socket)
        relay = SERVICE.with_name('octo-openshell-relay.service').read_text()
        self.assertIn('127.0.0.1:17670', relay)
        self.assertIn('DynamicUser=yes', relay)
        for key, image in [('sandbox_runtime_image', 'sandbox'), ('supervisor_image', 'supervisor')]:
            self.assertRegex(config, rf'(?m)^{key} = "quay\.io/ai-openshell/{image}@sha256:[a-f0-9]{{64}}"$')
        self.assertIn('test -x /usr/local/bin/openshell-driver-docker', WRAPPER.read_text())

    def test_bridge_prunes_stale_ufw_rules_and_updates_docker_section(self):
        bridge = HERE / 'rootfs/usr/local/bin/octo-openshell-bridge'
        image_digest = 'sha256:' + 'a' * 64
        sup_image = f'quay.io/ai-openshell/supervisor@{image_digest}'
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            bin_dir = root / 'bin'
            bin_dir.mkdir()
            run_dir = root / 'run'
            run_dir.mkdir()
            config = root / 'openshell-gateway.toml'
            config.write_text(
                '[openshell]\nversion = 2\n\n'
                '[openshell.drivers.docker]\n'
                'socket_path = "/run/octo-openshell-quota/docker.sock"\n'
                f'supervisor_image = "{sup_image}"\n'
                'host_gateway_ip = "172.18.0.1"\n\n'
                '[openshell.trailing]\n'
                'keep = true\n'
            )
            ufw_log = root / 'ufw.log'
            ufw = bin_dir / 'ufw'
            ufw.write_text(
                '#!/usr/bin/env python3\n'
                'import os, sys\n'
                'args = sys.argv[1:]\n'
                'with open(os.environ["UFW_LOG"], "a") as f: f.write(" ".join(args) + "\\n")\n'
                'if args == ["status", "numbered"]:\n'
                '    print("Status: active\\n\\n     To                         Action      From\\n     --                         ------      ----")\n'
                '    print("[ 1] 3001/tcp                   ALLOW IN    10.117.0.0/17")\n'
                '    print("[ 2] 172.18.0.1 17671/tcp on br-octo-sup ALLOW IN    172.18.0.0/16")\n'
                '    print("[ 3] 172.19.0.1 17671/tcp on br-octo-sup ALLOW IN    172.19.0.0/16")\n'
                '    print("[ 4] 172.19.0.1 17671/tcp on br-octo-sup ALLOW IN    172.19.0.0/16")\n'
            )
            ufw.chmod(0o755)
            docker = bin_dir / 'docker'
            docker.write_text(
                '#!/usr/bin/env python3\n'
                'import json, sys\n'
                'args = sys.argv[1:]\n'
                'if args[:2] == ["network", "inspect"]:\n'
                '    print(json.dumps([{"Name":"octo-supervisors","Driver":"bridge","EnableIPv6":False,'
                '"Labels":{"octogee.role":"supervisor"},'
                '"Options":{"com.docker.network.bridge.name":"br-octo-sup","com.docker.network.bridge.enable_icc":"false"},'
                '"IPAM":{"Config":[{"Subnet":"172.19.0.0/16","Gateway":"172.19.0.1"}]}}]))\n'
                'elif args[:2] == ["image", "inspect"]:\n'
                f'    if "--format" in args: print("{image_digest}")\n'
                'else:\n'
                '    sys.exit(2)\n'
            )
            docker.chmod(0o755)
            for name in ('systemctl', 'octo-gateway-firewall'):
                stub = bin_dir / name
                stub.write_text('#!/bin/sh\nexit 0\n')
                stub.chmod(0o755)
            script = (
                bridge.read_text()
                .replace('run=/run/octogee-openshell', f'run={run_dir}')
                .replace('config=/etc/octogee/openshell-gateway.toml', f'config={config}')
                .replace('/usr/local/bin/octo-gateway-firewall', str(bin_dir / 'octo-gateway-firewall'))
            )
            res = subprocess.run(
                ['bash', '-c', script],
                env={**os.environ, 'PATH': f'{bin_dir}:{os.environ["PATH"]}', 'UFW_LOG': str(ufw_log)},
                capture_output=True, text=True, timeout=10,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            import tomllib
            parsed = tomllib.loads((run_dir / 'driver.toml').read_text())
            self.assertEqual(parsed['openshell']['drivers']['docker']['host_gateway_ip'], '172.19.0.1')
            self.assertNotIn('host_gateway_ip', parsed['openshell']['trailing'])
            calls = ufw_log.read_text().splitlines()
            self.assertIn('allow in on br-octo-sup from 172.19.0.0/16 to 172.19.0.1 port 17671 proto tcp', calls)
            deletes = [c for c in calls if c.startswith('--force delete ')]
            self.assertEqual(deletes, ['--force delete 4', '--force delete 2'])

    def test_wrapper_enforces_loopback_state_dir_landlock_and_policy(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            lsm = root / 'lsm'
            lsm.write_text('lockdown,capability,landlock,yama,bpf\n')
            policy = root / 'policy.yaml'
            policy.write_text('version: 1\n')
            state = root / 'var-lib-openshell'
            runtime = root / 'run-openshell'
            gw_bin = root / 'openshell-gateway'
            gw_bin.write_text('#!/bin/sh\nprintf "ARGS=%s\\nHOME=%s\\n" "$*" "$HOME"\n')
            gw_bin.chmod(0o755)

            base_env = {
                **os.environ,
                'OPENSHELL_STATE_DIR': str(state),
                'XDG_RUNTIME_DIR': str(runtime),
                'OPENSHELL_GATEWAY_HOST': '127.0.0.1',
                'OPENSHELL_GATEWAY_PORT': '17670',
                'OPENSHELL_POLICY_PATH': str(policy),
                'OCTO_SECURITY_LSM_FILE': str(lsm),
                'OPENSHELL_GATEWAY_BIN': str(gw_bin),
                'OPENSHELL_BIN': str(root / 'missing-openshell'),
                'OPENSHELL_GATEWAY_CONFIG': str(root / 'missing-config.toml'),
            }

            ok = subprocess.run(['bash', str(WRAPPER)], env=base_env, capture_output=True, text=True)
            self.assertEqual(ok.returncode, 0, ok.stderr)
            self.assertIn('--bind-address 127.0.0.1 --port 17670', ok.stdout)
            self.assertNotIn('--policy', ok.stdout)
            self.assertIn(f'HOME={state}', ok.stdout)
            self.assertEqual(stat.S_IMODE(state.stat().st_mode), 0o700)

            cli = root / 'openshell'
            cli.write_text("""#!/bin/sh
set -eu
echo "$*" >> "$HOME/calls"
case "$*" in
  *"workspace list") exit 0 ;;
  *"workspace get octogee") test -f "$HOME/exists" ;;
  *"workspace create --name octogee") touch "$HOME/exists" ;;
  *) exit 2 ;;
esac
""")
            cli.chmod(0o755)
            for command in ('ensure-workspace', 'ensure-workspace', 'check'):
                result = subprocess.run(['bash', str(WRAPPER), command], env={**base_env, 'OPENSHELL_BIN': str(cli)}, capture_output=True, text=True, timeout=5)
                self.assertEqual(result.returncode, 0, result.stderr)
            calls = (state / 'calls').read_text()
            self.assertEqual(calls.count('workspace create'), 1)
            self.assertTrue(all(c.startswith('--gateway openshell --gateway-endpoint https://127.0.0.1:17670 ') for c in calls.splitlines()))

            for bad_host in ('0.0.0.0', '10.0.0.5', '::'):
                with self.subTest(bad_host=bad_host):
                    res = subprocess.run(['bash', str(WRAPPER)], env={**base_env, 'OPENSHELL_GATEWAY_HOST': bad_host}, capture_output=True, text=True)
                    self.assertNotEqual(res.returncode, 0)
                    self.assertIn('refusing non-loopback bind host', res.stderr)

            for bad_state in ('/home/octo/openshell', '/home'):
                with self.subTest(bad_state=bad_state):
                    res = subprocess.run(['bash', str(WRAPPER)], env={**base_env, 'OPENSHELL_STATE_DIR': bad_state}, capture_output=True, text=True)
                    self.assertNotEqual(res.returncode, 0)
                    self.assertIn('refusing state directory inside agent-writable /home', res.stderr)

            lsm.write_text('lockdown,capability,yama\n')
            no_landlock = subprocess.run(['bash', str(WRAPPER)], env=base_env, capture_output=True, text=True)
            self.assertNotEqual(no_landlock.returncode, 0)
            self.assertIn('Landlock LSM is not active', no_landlock.stderr)


class OpenShellBuilderPolicyTests(unittest.TestCase):
    def test_operator_policy_enforces_all_four_openshell_layers(self):
        self.assertEqual(stat.S_IMODE(POLICY.stat().st_mode), 0o644)
        text = POLICY.read_text()
        lines = [line for line in text.splitlines() if not line.lstrip().startswith('#')]
        body = '\n'.join(lines)

        self.assertIn('version: 1', body)
        self.assertIn('compatibility: hard_requirement', body)
        self.assertIn('run_as_user: sandbox', body)
        self.assertIn('run_as_group: sandbox', body)

        # Read-write strictly confined to /sandbox, /tmp, and /dev/null
        rw_match = re.search(r'read_write:\n((?:    - .+\n)+)', body)
        self.assertIsNotNone(rw_match)
        rw_paths = [m.strip().strip('"') for m in re.findall(r'    - (.+)', rw_match.group(1))]
        self.assertEqual(rw_paths, ['/sandbox', '/tmp', '/dev/null'])

        # Every endpoint enforces L7 rules on HTTPS 443 and never allows metadata, private IPs, or host admin ports
        hosts = re.findall(r'^\s+- host:\s*(\S+)', body, re.MULTILINE)
        ports = [int(p) for p in re.findall(r'^\s+port:\s*(\d+)', body, re.MULTILINE)]
        enforcements = re.findall(r'^\s+enforcement:\s*(\S+)', body, re.MULTILINE)
        methods = re.findall(r'method:\s*([A-Z]+)', body)
        binaries = re.findall(r'^\s+- path:\s*"([^"]+)"', body, re.MULTILINE)

        self.assertGreaterEqual(len(hosts), 5)
        self.assertEqual(len(hosts), len(ports))
        self.assertEqual(len(hosts), len(enforcements))
        self.assertTrue(all(e == 'enforce' for e in enforcements))
        self.assertTrue(all(p == 443 for p in ports))
        self.assertTrue(all(m in {'GET', 'HEAD'} for m in methods))
        self.assertGreater(len(methods), 0)
        self.assertGreater(len(binaries), 0)

        for forbidden_host in ('169.254.', 'metadata', '10.', '172.16.', '192.168.', '100.64.', '34.118.', '127.0.0.1', 'localhost'):
            for host in hosts:
                self.assertNotIn(forbidden_host, host)
        for forbidden_bin in ('/bin/sh', '/bin/bash', '/usr/bin/curl', '/usr/bin/wget'):
            self.assertNotIn(forbidden_bin, binaries)

    def test_build_script_validates_and_forwards_optional_openshell_pin(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            gcloud = root / 'gcloud'
            gcloud.write_text(
                '#!/usr/bin/env python3\n'
                'import json, os, sys\n'
                'args = sys.argv[1:]\n'
                'with open(os.environ["BUILD_CALLS"], "a") as f: f.write(json.dumps(args) + "\\n")\n'
                'if args[:3] == ["compute", "instances", "describe"]: sys.exit(1)\n'
                'if "ssh" in args and "tail -n" in args[-1]: print("PIPELINE_DONE")\n'
                'if "ssh" in args and "omarchy-version" in args[-1]: print("4.6.0-1")\n'
            )
            gcloud.chmod(0o755)
            key = root / 'key'
            key.touch()
            (root / 'key.pub').write_text('ssh-ed25519 fixture')
            base_env = {
                **os.environ,
                'PATH': f'{root}:{os.environ["PATH"]}',
                'OCTOGEE_GCE_SSH_KEY': str(key),
                'BUILD_CALLS': str(root / 'calls'),
                'OCTOGEE_IMAGE_RUN_ID': 'manual',
                'OCTOGEE_DESKTOP_REGISTRY': 'registry.example/operator',
                'OCTOGEE_DESKTOP_GATEWAY_IMAGE': 'registry.example/operator/octogee-gateway-builder@sha256:' + 'a' * 64,
                'OCTOGEE_DESKTOP_EDGE_IMAGE': 'registry.example/operator/gateway-edge@sha256:' + 'b' * 64,
            }
            bad = subprocess.run(
                ['bash', str(BUILD), '--project', 'fixture'],
                env={**base_env, 'OPENSHELL_SHA256': 'not-a-valid-sha256'},
                capture_output=True, text=True, timeout=10,
            )
            self.assertEqual(bad.returncode, 2)
            self.assertIn('invalid OPENSHELL_SHA256', bad.stderr)
            self.assertFalse((root / 'calls').exists())

            pin = 'c' * 64
            good = subprocess.run(
                ['bash', str(BUILD), '--project', 'fixture'],
                env={**base_env, 'OPENSHELL_VERSION': PINNED_VERSION, 'OPENSHELL_SHA256': pin},
                capture_output=True, text=True, timeout=180,
            )
            self.assertEqual(good.returncode, 0, good.stdout + good.stderr)
            calls_text = (root / 'calls').read_text()
            self.assertIn(f"OPENSHELL_VERSION='{PINNED_VERSION}'", calls_text)
            self.assertIn(f"OPENSHELL_SHA256='{pin}'", calls_text)

            (root / 'calls').unlink()
            bad_opt_in = subprocess.run(
                ['bash', str(BUILD), '--project', 'fixture'],
                env={**base_env, 'OCTOGEE_INSTALL_OPENSHELL': 'yes'},
                capture_output=True, text=True, timeout=10,
            )
            self.assertEqual(bad_opt_in.returncode, 2)
            self.assertIn('invalid OCTOGEE_INSTALL_OPENSHELL', bad_opt_in.stderr)
            self.assertFalse((root / 'calls').exists())

            opt_in = subprocess.run(
                ['bash', str(BUILD), '--project', 'fixture'],
                env={**base_env, 'OCTOGEE_INSTALL_OPENSHELL': '1'},
                capture_output=True, text=True, timeout=180,
            )
            self.assertEqual(opt_in.returncode, 0, opt_in.stdout + opt_in.stderr)
            self.assertIn("OCTOGEE_INSTALL_OPENSHELL='1'", (root / 'calls').read_text())

            pipeline_text = PIPELINE.read_text()
            self.assertIn('openshell_guest_env+=" OCTOGEE_INSTALL_OPENSHELL=${OCTOGEE_INSTALL_OPENSHELL}"', pipeline_text)

    def test_record_image_identity_records_openshell_version_only_when_installed(self):
        text = CUSTOMIZE.read_text()
        match = re.search(r'^record_image_identity\(\) \{[\s\S]*?^\}', text, re.MULTILINE)
        self.assertIsNotNone(match)
        fn = match.group(0)

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env_file = root / 'octogee-computer.env'
            install_dir = root / 'bin'
            install_dir.mkdir()
            script = (
                fn.replace('/etc/octogee-computer.env', str(env_file))
                + '\nomarchy() { printf "%s\\n" "4.6.0-1"; }\n'
                + 'record_image_identity\n'
            )
            base_env = {
                **os.environ,
                'OMARCHY_VERSION': '4.6.0',
                'OMARCHY_PACKAGE_VERSION': '4.6.0-1',
                'IMAGE_NAME': 'octogee-computer-candidate',
                'OPENSHELL_VERSION': PINNED_VERSION,
                'OPENSHELL_INSTALL_DIR': str(install_dir),
            }
            absent = subprocess.run(['bash', '-c', script], env=base_env, capture_output=True, text=True, timeout=10)
            self.assertEqual(absent.returncode, 0, absent.stderr)
            self.assertEqual(
                env_file.read_text(),
                'OMARCHY_ISO_VERSION=4.6.0\nOMARCHY_VERSION=4.6.0-1\nIMAGE_NAME=octogee-computer-candidate\n',
            )

            openshell_bin = install_dir / 'openshell'
            openshell_bin.write_text('#!/bin/sh\necho "openshell 0.1.12"\n')
            openshell_bin.chmod(0o755)
            present = subprocess.run(['bash', '-c', script], env=base_env, capture_output=True, text=True, timeout=10)
            self.assertEqual(present.returncode, 0, present.stderr)
            self.assertEqual(
                env_file.read_text(),
                f'OMARCHY_ISO_VERSION=4.6.0\nOMARCHY_VERSION=4.6.0-1\nIMAGE_NAME=octogee-computer-candidate\nOPENSHELL_VERSION={PINNED_VERSION}\n',
            )

    def test_opt_out_zero_matches_unset_and_preload_seal_preserves_openshell_version(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            gcloud = root / 'gcloud'
            gcloud.write_text(
                '#!/usr/bin/env python3\n'
                'import json, os, sys\n'
                'args = sys.argv[1:]\n'
                'with open(os.environ["BUILD_CALLS"], "a") as f: f.write(json.dumps(args) + "\\n")\n'
                'if args[:3] == ["compute", "instances", "describe"]: sys.exit(1)\n'
                'if args[:3] == ["compute", "images", "describe"]: sys.exit(1)\n'
                'if "ssh" in args and "tail -n" in args[-1]: print("PIPELINE_DONE")\n'
                'if "ssh" in args and "omarchy-version" in args[-1]: print("4.6.0-1")\n'
                'if "ssh" in args and "omarchy version" in args[-1]: print("4.6.0-1")\n'
                'if args[:2] == ["auth", "print-access-token"]: print("tok")\n'
            )
            gcloud.chmod(0o755)
            key = root / 'key'
            key.touch()
            (root / 'key.pub').write_text('ssh-ed25519 fixture')
            base_env = {
                **os.environ,
                'PATH': f'{root}:{os.environ["PATH"]}',
                'OCTOGEE_GCE_SSH_KEY': str(key),
                'OCTOGEE_IMAGE_RUN_ID': 'manual',
                'OCTOGEE_DESKTOP_REGISTRY': 'registry.example/operator',
                'OCTOGEE_DESKTOP_GATEWAY_IMAGE': 'registry.example/operator/octogee-gateway-builder@sha256:' + 'a' * 64,
                'OCTOGEE_DESKTOP_EDGE_IMAGE': 'registry.example/operator/gateway-edge@sha256:' + 'b' * 64,
            }
            for k in ('OCTOGEE_INSTALL_OPENSHELL', 'OPENSHELL_VERSION', 'OPENSHELL_SHA256', 'OPENSHELL_GATEWAY_SHA256'):
                base_env.pop(k, None)

            def run_for_base_name(extra_env):
                calls_file = root / 'calls'
                if calls_file.exists():
                    calls_file.unlink()
                res = subprocess.run(
                    ['bash', str(BUILD), '--base-cache', '--project', 'fixture'],
                    env={**base_env, 'BUILD_CALLS': str(calls_file), **extra_env},
                    capture_output=True, text=True, timeout=180,
                )
                self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
                calls = calls_file.read_text()
                m = re.search(r'octogee-computer-base-[a-f0-9]{24}', calls)
                self.assertIsNotNone(m, calls)
                return m.group(0), calls

            unset_base, unset_calls = run_for_base_name({})
            zero_base, zero_calls = run_for_base_name({'OCTOGEE_INSTALL_OPENSHELL': '0'})
            one_base, one_calls = run_for_base_name({'OCTOGEE_INSTALL_OPENSHELL': '1'})
            self.assertEqual(zero_base, unset_base)
            self.assertNotIn('OCTOGEE_INSTALL_OPENSHELL', zero_calls)
            self.assertNotEqual(one_base, unset_base)
            self.assertIn("OCTOGEE_INSTALL_OPENSHELL='1'", one_calls)

        # Exercise the SEAL block's /etc/octogee-computer.env preservation logic directly.
        build_text = BUILD.read_text()
        seal_match = re.search(r"<<'SEAL'\n([\s\S]*?)\nSEAL", build_text)
        self.assertIsNotNone(seal_match)
        seal_body = seal_match.group(1)
        env_block_match = re.search(
            r'(openshell_version=""[\s\S]*?> /etc/octogee-computer\.env)',
            seal_body,
        )
        self.assertIsNotNone(env_block_match)
        env_block = env_block_match.group(1)

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fake_bin = root / 'usr-local-bin'
            fake_bin.mkdir()
            env_file = root / 'octogee-computer.env'
            img_file = root / 'octogee-computer-image'
            systemctl = root / 'systemctl'
            systemctl.write_text('#!/bin/sh\necho "$*" >> "$SYSTEMCTL_LOG"\n')
            systemctl.chmod(0o755)
            snippet = (
                'set -euo pipefail\n'
                + env_block
                .replace('/usr/local/bin', str(fake_bin))
                .replace('/etc/octogee-computer.env', str(env_file))
                .replace('/etc/octogee-computer-image', str(img_file))
            )
            common_env = {
                **os.environ,
                'PATH': f'{root}:{os.environ["PATH"]}',
                'SYSTEMCTL_LOG': str(root / 'systemctl.log'),
                'IMAGE_NAME': 'octogee-computer-final',
                'OMARCHY_VERSION': '4.6.0',
                'INSTALLED_OMARCHY': '4.6.0-1',
            }

            # Case 1: existing OPENSHELL_VERSION in env file is preserved when binary exists.
            openshell_bin = fake_bin / 'openshell'
            openshell_bin.write_text('#!/bin/sh\necho "openshell 0.1.99"\n')
            openshell_bin.chmod(0o755)
            env_file.write_text(f'OMARCHY_ISO_VERSION=4.6.0\nOMARCHY_VERSION=4.6.0-1\nIMAGE_NAME=base\nOPENSHELL_VERSION={PINNED_VERSION}\n')
            res1 = subprocess.run(['bash', '-c', snippet], env=common_env, capture_output=True, text=True, timeout=10)
            self.assertEqual(res1.returncode, 0, res1.stderr)
            self.assertEqual(
                env_file.read_text(),
                f'OMARCHY_ISO_VERSION=4.6.0\nOMARCHY_VERSION=4.6.0-1\nIMAGE_NAME=octogee-computer-final\nOPENSHELL_VERSION={PINNED_VERSION}\n',
            )

            # Case 2: fallback detects version from /usr/local/bin/openshell --version when env file lacked it.
            env_file.write_text('OMARCHY_ISO_VERSION=4.6.0\nOMARCHY_VERSION=4.6.0-1\nIMAGE_NAME=base\n')
            res2 = subprocess.run(['bash', '-c', snippet], env=common_env, capture_output=True, text=True, timeout=10)
            self.assertEqual(res2.returncode, 0, res2.stderr)
            self.assertEqual(
                env_file.read_text(),
                'OMARCHY_ISO_VERSION=4.6.0\nOMARCHY_VERSION=4.6.0-1\nIMAGE_NAME=octogee-computer-final\nOPENSHELL_VERSION=0.1.99\n',
            )

            # Case 3: without OpenShell binaries, OPENSHELL_VERSION is omitted.
            openshell_bin.unlink()
            env_file.write_text('OMARCHY_ISO_VERSION=4.6.0\nOMARCHY_VERSION=4.6.0-1\nIMAGE_NAME=base\n')
            res3 = subprocess.run(['bash', '-c', snippet], env=common_env, capture_output=True, text=True, timeout=10)
            self.assertEqual(res3.returncode, 0, res3.stderr)
            self.assertEqual(
                env_file.read_text(),
                'OMARCHY_ISO_VERSION=4.6.0\nOMARCHY_VERSION=4.6.0-1\nIMAGE_NAME=octogee-computer-final\n',
            )


if __name__ == '__main__':
    unittest.main()
