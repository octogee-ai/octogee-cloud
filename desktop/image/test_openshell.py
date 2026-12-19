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

PINNED_VERSION = '0.1.13'
PINNED_CLI_SHA256_X86_64 = '7ecfbee3b9f2014673ba5efe8ac3be9d702d1b030bdff99573bbf29148d9c26d'
PINNED_CLI_SHA256_AARCH64 = '9efb180e0dc7df990c52410b0ca0264b941aa258efbac960289778173d77bb29'
PINNED_GATEWAY_SHA256_X86_64 = 'db42ffe84f9e8fd83232e6b83aea72d160522a4e10cffbe75425034e921af2e9'

PINNED_SANDBOX_SHA256_X86_64 = '188a7a124536f1424db254461b5e8da4a02502653468822a170e184b1de8d974'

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
        cli_tgz = make_tarball({'openshell': b'#!/bin/sh\necho "openshell 0.1.13"\n'})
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

    def test_opt_in_install_uses_pinned_v0113_digests_on_x86_64(self):
        cli_tgz = make_tarball({'openshell': b'#!/bin/sh\necho "openshell 0.1.13"\n'})
        gw_tgz = make_tarball({'openshell-gateway': b'#!/bin/sh\necho "openshell-gateway 0.1.13"\n'})
        sandbox_tgz = make_tarball({'openshell-sandbox': b'#!/bin/sh\nexit 0\n'})
        result, calls, installed, systemctl_calls = self.run_installer(
            {'OCTOGEE_INSTALL_OPENSHELL': '1'},
            served_files={
                'openshell-sandbox-x86_64-unknown-linux-musl.tar.gz': sandbox_tgz,
                'openshell-x86_64-unknown-linux-musl.tar.gz': cli_tgz,
                'openshell-gateway-x86_64-unknown-linux-gnu.tar.gz': gw_tgz,
            },
            sha256_alias_map={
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
            ],
        )
        self.assertEqual(self.last_sha256_calls, [PINNED_CLI_SHA256_X86_64, PINNED_GATEWAY_SHA256_X86_64, PINNED_SANDBOX_SHA256_X86_64])
        self.assertEqual(installed, ['openshell', 'openshell-gateway', 'openshell-sandbox'])
        self.assertEqual(systemctl_calls, ['enable octo-openshell-gateway.service'])

    def test_opt_in_install_rejects_mismatched_tarball_against_real_pinned_v0113_digest(self):
        tampered = make_tarball({'openshell': b'#!/bin/sh\necho "not-v0.1.13"\n'})
        result, calls, installed, systemctl_calls = self.run_installer(
            {'OCTOGEE_INSTALL_OPENSHELL': '1'},
            served_files={'openshell-x86_64-unknown-linux-musl.tar.gz': tampered},
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(calls, [f'https://releases.example/v{PINNED_VERSION}/openshell-x86_64-unknown-linux-musl.tar.gz'])
        self.assertEqual(self.last_sha256_calls, [PINNED_CLI_SHA256_X86_64])
        self.assertEqual(installed, [])
        self.assertEqual(systemctl_calls, [])

    def test_opt_in_install_uses_pinned_v0113_digests_on_aarch64(self):
        digests = {
            'openshell': PINNED_CLI_SHA256_AARCH64,
            'openshell-gateway': '05caa64bc1880c2974aecc2b1f6202f46f5c21fa56b45bc32e1aaff12e0ac080',
            'openshell-sandbox': 'f8c484ec04a31e670bac1162ae9000891a7e23c0b9fff3ba293c2eb3c3dbd1d4',
        }
        files, aliases = {}, {}
        for name, digest in digests.items():
            libc = 'gnu' if name == 'openshell-gateway' else 'musl'
            archive = make_tarball({name: b'#!/bin/sh\nexit 0\n'})
            files[f'{name}-aarch64-unknown-linux-{libc}.tar.gz'] = archive
            aliases[digest] = hashlib.sha256(archive).hexdigest()
        result, calls, installed, systemctl_calls = self.run_installer(
            {'OCTOGEE_INSTALL_OPENSHELL': '1', 'OPENSHELL_ARCH': 'aarch64'},
            served_files=files, sha256_alias_map=aliases,
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(len(calls), 3)
        self.assertEqual(self.last_sha256_calls, list(digests.values()))
        self.assertEqual(installed, sorted(digests))
        self.assertEqual(systemctl_calls, ['enable octo-openshell-gateway.service'])

    def test_opt_in_install_honors_explicit_sha256_overrides(self):
        cli_tgz = make_tarball({'openshell': b'#!/bin/sh\necho "openshell custom"\n'})
        gw_tgz = make_tarball({'openshell-gateway': b'#!/bin/sh\necho "openshell-gateway custom"\n'})
        sandbox_tgz = make_tarball({'openshell-sandbox': b'#!/bin/sh\nexit 0\n'})
        cli_sha = hashlib.sha256(cli_tgz).hexdigest()
        gw_sha = hashlib.sha256(gw_tgz).hexdigest()
        result, calls, installed, systemctl_calls = self.run_installer(
            {
                'OCTOGEE_INSTALL_OPENSHELL': '1',
                'OPENSHELL_SHA256': cli_sha,
                'OPENSHELL_GATEWAY_SHA256': gw_sha,
            },
            sha256_alias_map={PINNED_SANDBOX_SHA256_X86_64: hashlib.sha256(sandbox_tgz).hexdigest()},
            served_files={
                'openshell-sandbox-x86_64-unknown-linux-musl.tar.gz': sandbox_tgz,
                'openshell-x86_64-unknown-linux-musl.tar.gz': cli_tgz,
                'openshell-gateway-x86_64-unknown-linux-gnu.tar.gz': gw_tgz,
            },
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.last_sha256_calls, [cli_sha, gw_sha, PINNED_SANDBOX_SHA256_X86_64])
        self.assertEqual(installed, ['openshell', 'openshell-gateway', 'openshell-sandbox'])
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
                capture_output=True, text=True, timeout=10,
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
                capture_output=True, text=True, timeout=10,
            )
            self.assertEqual(opt_in.returncode, 0, opt_in.stdout + opt_in.stderr)
            self.assertIn("OCTOGEE_INSTALL_OPENSHELL='1'", (root / 'calls').read_text())

            pipeline_text = PIPELINE.read_text()
            self.assertIn('openshell_guest_env+=" OCTOGEE_INSTALL_OPENSHELL=${OCTOGEE_INSTALL_OPENSHELL}"', pipeline_text)


if __name__ == '__main__':
    unittest.main()
