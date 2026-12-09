import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import unittest

REGISTRY = 'registry.example/operator'
PROVIDER_VERSION = 'projects/fixture/secrets/registry-pull/versions/3'

class FailureEvidenceTests(unittest.TestCase):
    def run_failure(self, started=True, running=True, upload_fails=False):
        functions = Path(__file__).with_name('pipeline.sh').read_text().split('mkdir -p "$WORK"', 1)[0]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'serial.log').write_text('installer failed')
            with socket.socket(socket.AF_UNIX) as monitor:
                monitor.bind(str(root / 'monitor.sock'))
                result = subprocess.run(['bash', '-c', functions + r'''
WORK="$EVIDENCE_WORK"
MONITOR="$WORK/monitor.sock"
guest_started="$TEST_STARTED"
qemu_running() { [[ "$TEST_RUNNING" == 1 ]]; }
socat() { read -r command path; [[ "$command" == screendump ]]; printf 'screen' > "$path"; }
gcloud() {
  printf '%s\n' "$*" >> "$WORK/uploads"
  [[ "$TEST_UPLOAD_FAILS" == 0 ]]
}
die 'installation timed out'
'''], env={**os.environ, 'OMARCHY_VERSION': 'fixture', 'OMARCHY_ISO_SHA256': 'fixture',
                       'IMAGE_NAME': 'candidate', 'IMAGE_BUCKET': 'gs://fixture', 'DISK_GB': '40',
                       'IMAGE_DEVICE': '/dev/disk/by-id/google-octogee-image',
                       'EVIDENCE_WORK': directory, 'TEST_STARTED': str(int(started)),
                       'TEST_RUNNING': str(int(running)), 'TEST_UPLOAD_FAILS': str(int(upload_fails))},
                    capture_output=True, text=True, timeout=10)
            uploads = (root / 'uploads').read_text() if (root / 'uploads').exists() else ''
            return result, uploads

    def test_install_timeout_captures_screen_and_serial_before_exiting(self):
        result, uploads = self.run_failure()
        self.assertEqual(result.returncode, 1)
        self.assertIn('ERROR: installation timed out', result.stdout)
        self.assertIn('gs://fixture/images/candidate.failed.screen.ppm', uploads)
        self.assertIn('gs://fixture/images/candidate.failed.serial.log', uploads)

    def test_failure_before_guest_start_does_not_upload_evidence(self):
        result, uploads = self.run_failure(started=False)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(uploads, '')

    def test_exited_guest_still_uploads_serial(self):
        result, uploads = self.run_failure(running=False)
        self.assertEqual(result.returncode, 1)
        self.assertNotIn('screen.ppm', uploads)
        self.assertIn('candidate.failed.serial.log', uploads)

    def test_upload_failure_is_logged_and_does_not_skip_other_evidence(self):
        result, uploads = self.run_failure(upload_fails=True)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout.count('could not upload failure evidence'), 2)
        self.assertIn('candidate.failed.serial.log', uploads)


class FirstBootUnlockTests(unittest.TestCase):
    INSTALLER_BOOT = 'BdsDxe: starting Boot0001 "UEFI QEMU DVD-ROM QM00001 " from PciRoot(0x0)/Pci(0x1F,0x2)/Sata(0x0,0xFFFF,0x0)\n'
    DISK_BOOT = 'BdsDxe: starting Boot0004 "Limine" from HD(1,GPT,D9E8A8FC-6940-45D5-B439-899217C0E0DD,0x800,0x400000)/\\EFI\\limine\\limine_x64.efi\n'

    def wait(self, phases, disk_boot_poll=0, typing_fails=False):
        functions = Path(__file__).with_name('pipeline.sh').read_text().split('mkdir -p "$WORK"', 1)[0]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'luks_passphrase').write_text('4071')
            (root / 'phases').write_text('\n'.join(phases) + '\n')
            (root / 'serial.log').write_text(self.INSTALLER_BOOT)
            (root / 'disk-boot').write_text(self.DISK_BOOT)
            result = subprocess.run(['bash', '-c', functions + r"""
WORK="$EVIDENCE_WORK"
MONITOR="$WORK/monitor.sock"
guest_started=0
echo 0 > "$WORK/poll"
guest_ssh() {
  local poll phase
  poll=$(( $(cat "$WORK/poll") + 1 ))
  echo "$poll" > "$WORK/poll"
  if [[ "$poll" == "$TEST_DISK_BOOT_POLL" ]]; then cat "$WORK/disk-boot" >> "$WORK/serial.log"; fi
  phase="$(sed -n "${poll}p" "$WORK/phases")"
  [[ "$phase" != - ]] && echo "$phase"
}
qemu_running() { true; }
sleep() { :; }
socat() { [[ "$TEST_TYPING_FAILS" == 0 ]] || return 1; printf '%s %s\n' "$(cat "$WORK/poll")" "$(cat)" >> "$WORK/keys"; }
wait_installed_guest 3600
"""], env={**os.environ, 'OMARCHY_VERSION': 'fixture', 'OMARCHY_ISO_SHA256': 'fixture',
                       'IMAGE_NAME': 'candidate', 'IMAGE_BUCKET': 'gs://fixture', 'DISK_GB': '40',
                       'IMAGE_DEVICE': '/dev/disk/by-id/google-octogee-image', 'EVIDENCE_WORK': directory,
                       'TEST_DISK_BOOT_POLL': str(disk_boot_poll), 'TEST_TYPING_FAILS': str(int(typing_fails))},
                capture_output=True, text=True, timeout=10)
            keys = (root / 'keys').read_text().splitlines() if (root / 'keys').exists() else []
            return result, keys

    def test_passphrase_is_typed_at_the_console_once_firmware_starts_the_installed_disk_until_ssh_answers(self):
        result, keys = self.wait(['-', '-', '-', '-', '-', '-', '-', 'installed'], disk_boot_poll=3)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        typed = ['sendkey 4', 'sendkey 0', 'sendkey 7', 'sendkey 1', 'sendkey ret']
        self.assertEqual(keys, [f'4 {key}' for key in typed] + [f'7 {key}' for key in typed])
        self.assertIn("typing its root's LUKS passphrase", result.stdout)

    def test_nothing_is_typed_while_only_the_installer_has_booted(self):
        result, keys = self.wait(['-', 'live', '-', '-', 'live', '-', 'installed'])
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(keys, [])

    def test_unreachable_console_is_logged_and_the_wait_continues(self):
        result, keys = self.wait(['-', '-', '-', 'installed'], disk_boot_poll=1, typing_fails=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('could not type the LUKS passphrase at the guest console', result.stdout)


class ImageDiskTests(unittest.TestCase):
    def prepare(self, device_bytes, block_device=True):
        functions = Path(__file__).with_name('pipeline.sh').read_text().split('mkdir -p "$WORK"', 1)[0]
        with tempfile.TemporaryDirectory() as directory:
            result = subprocess.run(['bash', '-c', functions + r'''
guest_started=0
sudo() {
  printf '%s\n' "$*" >> "$EVIDENCE_WORK/sudo"
  case "$1" in blockdev) echo "$TEST_DEVICE_BYTES" ;; esac
}
readlink() { echo /dev/sdb; }
is_block_device() { [[ "$TEST_BLOCK" == 1 ]]; }
prepare_image_disk
echo "DISK=$DISK"
'''], env={**os.environ, 'OMARCHY_VERSION': 'fixture', 'OMARCHY_ISO_SHA256': 'fixture',
                       'IMAGE_NAME': 'candidate', 'IMAGE_BUCKET': 'gs://fixture', 'DISK_GB': '40',
                       'IMAGE_DEVICE': '/dev/disk/by-id/google-octogee-image', 'EVIDENCE_WORK': directory,
                       'TEST_DEVICE_BYTES': str(device_bytes), 'TEST_BLOCK': str(int(block_device))},
                capture_output=True, text=True, timeout=10)
            sudo = (Path(directory) / 'sudo').read_text() if (Path(directory) / 'sudo').exists() else ''
            return result, sudo

    def test_attached_disk_of_the_image_size_becomes_the_install_target(self):
        result, sudo = self.prepare(40 * 1024 ** 3)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('DISK=/dev/sdb', result.stdout)
        self.assertIn('chown', sudo)

    def test_missing_image_disk_fails_before_install(self):
        result, sudo = self.prepare(40 * 1024 ** 3, block_device=False)
        self.assertEqual(result.returncode, 1)
        self.assertIn('ERROR: image disk /dev/disk/by-id/google-octogee-image is not attached', result.stdout)
        self.assertNotIn('chown', sudo)

    def test_image_disk_of_another_size_fails_before_install(self):
        result, sudo = self.prepare(150 * 1024 ** 3)
        self.assertEqual(result.returncode, 1)
        self.assertIn('ERROR: image disk /dev/sdb is 161061273600 bytes; expected 40 GiB', result.stdout)
        self.assertNotIn('chown', sudo)


class GatewayPreloadTests(unittest.TestCase):
    def preload(self, fail=False, customize=False, scratch_fail=False, registry=REGISTRY, image_registry=None, version_ref=None):
        image_registry = image_registry or registry
        environment = {key: value for key, value in os.environ.items() if key != 'OCTOGEE_DESKTOP_REGISTRY_SECRET'}
        if version_ref is not None:
            environment['OCTOGEE_DESKTOP_REGISTRY_SECRET'] = version_ref
        functions = Path(__file__).with_name('pipeline.sh').read_text().split('mkdir -p "$WORK"', 1)[0]
        with tempfile.TemporaryDirectory() as directory:
            (Path(directory) / 'luks_passphrase').write_text('4071')
            result = subprocess.run(['bash', '-c', functions + r'''
WORK="$EVIDENCE_WORK"
PAYLOAD="$TEST_PAYLOAD"
guest_started=0
gcloud() { printf '%s' fixture-access-token; }
guest_ssh() {
  printf '%s\n' "$*" >> "$WORK/commands"
  if [[ "$*" == *--initialize-factory* ]]; then cat > "$WORK/scratch-script"; [[ "$TEST_SCRATCH_FAIL" == 0 ]] || return 17; touch "$WORK/scratch-bounded"; fi
  if [[ "$*" == *systemctl\ start\ docker.service* && ! -f "$WORK/scratch-bounded" ]]; then return 1; fi
  if [[ "$*" == *systemctl\ start\ docker.service* && -f "$WORK/home-required" ]]; then
    return 1
  fi
  if [[ "$*" == *bash\ /tmp/customize/customize.sh* ]]; then
    cat > "$WORK/customize-input"
    touch "$WORK/home-required"
  fi
  if [[ "$*" == */root/.docker/config.json* ]]; then cat > "$WORK/docker-config"; fi
  if [[ "$*" == */etc/octogee-registry-credentials* ]]; then cat > "$WORK/providers"; fi
  if [[ "$*" == *docker\ pull* ]]; then
    cat > "$WORK/pull-input"
    [[ "$TEST_FAIL" == 0 ]] || return 37
  fi
}
tar() { :; }
guest_scp() { :; }
if [[ "$TEST_CUSTOMIZE" == 1 ]]; then customize_guest; else preload_gateway_image; fi
echo PRELOAD_DONE
'''], env={**environment, 'OMARCHY_VERSION': 'fixture', 'OMARCHY_ISO_SHA256': 'fixture',
                    'IMAGE_NAME': 'candidate', 'IMAGE_BUCKET': 'gs://fixture', 'DISK_GB': '40',
                    'IMAGE_DEVICE': '/dev/fixture', 'EVIDENCE_WORK': directory, 'TEST_PAYLOAD': str(Path(__file__).resolve().parent),
                    'OCTOGEE_DESKTOP_REGISTRY': registry,
                    'OCTOGEE_DESKTOP_EDGE_IMAGE': f'{image_registry}/gateway-edge@sha256:' + 'b' * 64,
                    'OCTOGEE_DESKTOP_GATEWAY_IMAGE': f'{image_registry}/octogee-gateway-builder@sha256:' + 'a' * 64,
                    'TEST_SCRATCH_FAIL': str(int(scratch_fail)), 'TEST_FAIL': str(int(fail)), 'TEST_CUSTOMIZE': str(int(customize))}, capture_output=True, text=True, timeout=10)
            commands = (Path(directory) / 'commands').read_text() if (Path(directory) / 'commands').exists() else ''
            token = (Path(directory) / 'pull-input').read_text() if (Path(directory) / 'pull-input').exists() else ''
            config = (Path(directory) / 'docker-config').read_text() if (Path(directory) / 'docker-config').exists() else ''
            self.providers = (Path(directory) / 'providers').read_text() if (Path(directory) / 'providers').exists() else ''
            self.customize_input = (Path(directory) / 'customize-input').read_text() if (Path(directory) / 'customize-input').exists() else None
            return result, commands, token, config

    def test_preloads_the_digest_through_the_credential_helper_without_a_stored_login(self):
        result, commands, token, config = self.preload()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('PRELOAD_DONE', result.stdout)
        self.assertIn('systemctl start docker.service', commands)
        self.assertLess(commands.index('install -D -m 0755 /dev/stdin /usr/local/bin/docker-credential-octogee'), commands.index('docker pull'))
        self.assertLess(commands.index('install -D -m 0644 /dev/stdin /root/.docker/config.json'), commands.index('docker pull'))
        self.assertEqual(config, '{}\n')
        self.assertIn('export OCTOGEE_REGISTRY_TOKEN="$(cat)";', commands)
        self.assertIn('octogee-gateway-builder@sha256:' + 'a' * 64, commands)
        self.assertIn(f'docker pull --quiet {REGISTRY}/gateway-edge@sha256:' + 'b' * 64, commands)
        self.assertIn('/etc/octogee-gateway-edge-image', commands)
        self.assertIn('docker image inspect', commands)
        self.assertIn('/etc/octogee-gateway-image', commands)
        self.assertNotIn('docker login', commands)
        self.assertNotIn('docker logout', commands)
        self.assertEqual(token, 'fixture-access-token')
        self.assertNotIn('fixture-access-token', commands + result.stdout + result.stderr)

    def test_factory_preloads_before_customization_requires_an_owner_home_disk(self):
        result, commands, token, _ = self.preload(customize=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('PRELOAD_DONE', result.stdout)
        self.assertIn('bash /tmp/customize/customize.sh', commands)
        self.assertIn(f'docker pull --quiet {REGISTRY}/gateway-edge@sha256:' + 'b' * 64, commands)
        self.assertIn('/etc/octogee-gateway-edge-image', commands)
        self.assertIn('docker image inspect', commands)
        self.assertEqual(token, 'fixture-access-token')

    def test_customization_receives_the_installed_roots_luks_passphrase_on_stdin(self):
        result, _, _, _ = self.preload(customize=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.customize_input, '4071')

    def test_google_registry_routes_its_host_to_the_credential_helper(self):
        result, commands, token, config = self.preload(registry='us-central1-docker.pkg.dev/example/images')
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(config, '{"credHelpers": {"us-central1-docker.pkg.dev": "octogee"}}\n')
        self.assertLess(commands.index('install -D -m 0644 /dev/stdin /root/.docker/config.json'), commands.index('docker pull'))
        self.assertEqual(token, 'fixture-access-token')

    def test_unconfigured_registry_records_an_anonymous_provider(self):
        result, commands, _, config = self.preload()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(config, '{}\n')
        self.assertEqual(self.providers, 'registry.example anonymous\n')
        self.assertLess(commands.index('install -D -m 0644 /dev/stdin /etc/octogee-registry-credentials'), commands.index('docker pull'))

    def test_google_registry_records_the_google_identity_provider(self):
        result, _, _, _ = self.preload(registry='us-central1-docker.pkg.dev/example/images')
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.providers, 'us-central1-docker.pkg.dev google-identity\n')

    def test_secret_ref_registry_preloads_through_the_helper_with_the_scoped_secret(self):
        result, commands, token, config = self.preload(registry='registry.example:5000/operator', version_ref=PROVIDER_VERSION)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(config, '{"credHelpers": {"registry.example:5000": "octogee"}}\n')
        self.assertEqual(self.providers, f'registry.example:5000 secret-ref {PROVIDER_VERSION}\n')
        self.assertLess(commands.index('install -D -m 0644 /dev/stdin /etc/octogee-registry-credentials'), commands.index('docker pull'))
        self.assertIn('docker pull --quiet registry.example:5000/operator/gateway-edge@sha256:' + 'b' * 64, commands)
        self.assertEqual(token, 'fixture-access-token')
        self.assertNotIn('fixture-access-token', commands + result.stdout + result.stderr)

    def test_malformed_secret_ref_stops_the_preload_before_the_guest_changes(self):
        result, commands, token, _ = self.preload(version_ref='registry-pull')
        self.assertEqual(result.returncode, 1)
        self.assertIn('invalid OCTOGEE_DESKTOP_REGISTRY_SECRET', result.stderr)
        self.assertEqual(commands, '')
        self.assertEqual(token, '')

    def test_preload_refuses_an_image_outside_the_configured_registry(self):
        result, commands, token, _ = self.preload(image_registry='registry.example/other')
        self.assertEqual(result.returncode, 1)
        self.assertIn(f'Builder gateway image registry.example/other/octogee-gateway-builder@sha256:{"a" * 64} is not in the configured registry {REGISTRY}', result.stderr)
        self.assertIn('invalid immutable Builder gateway image', result.stdout)
        self.assertEqual(commands, '')
        self.assertEqual(token, '')

    def test_unbounded_scratch_blocks_docker_and_preload(self):
        result, commands, token, _ = self.preload(scratch_fail=True)
        self.assertEqual(result.returncode, 1)
        self.assertNotIn('systemctl start docker.service', commands)
        self.assertEqual(token, '')
        self.assertIn('could not bound disposable scratch', result.stdout)

    def test_failed_preload_stops_the_image_pipeline(self):
        result, _, _, _ = self.preload(fail=True)
        self.assertEqual(result.returncode, 1)
        self.assertNotIn('PRELOAD_DONE', result.stdout)
        self.assertIn('gateway preload failed', result.stdout)


if __name__ == '__main__':
    unittest.main()
