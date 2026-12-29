import os
import json
import subprocess
import tempfile
import unittest
from pathlib import Path


MOCK_GCLOUD = '''#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
with open(os.environ['BUILD_CALLS'], 'a') as log: log.write(json.dumps(args) + '\\n')
if args[:3] == ['compute', 'instances', 'describe']: sys.exit(1)
if args[:3] == ['compute', 'images', 'create'] and os.environ.get('BUILD_CASE') == 'register-failed':
    print('image create failed', file=sys.stderr); sys.exit(1)
if args[:3] == ['compute', 'instances', 'create'] and os.environ.get('BUILD_CASE') == 'zone-exhausted' and 'us-central1-a' in args:
    print('code: ZONE_RESOURCE_POOL_EXHAUSTED', file=sys.stderr); sys.exit(1)
if args[:3] == ['compute', 'instances', 'create'] and os.environ.get('BUILD_CASE') == 'create-failed':
    print('quota exceeded', file=sys.stderr); sys.exit(1)
if 'ssh' in args and os.environ.get('BUILD_CASE') == 'pipeline-died':
    if 'tail -n +1 ' in args[-1]: print('12:00:00 [customize] packages')
    if 'tail -n +2 ' in args[-1]: print("  [guest] fatal: unable to access 'https://source.example/tool/': The requested URL returned error: 503")
    if 'kill -0' in args[-1]: print('dead')
elif 'ssh' in args and 'tail -n' in args[-1]: print('PIPELINE_DONE')
if 'ssh' in args and 'cat ~/image-build/omarchy-version' in args[-1]: print('4.6.0-1')
'''
DEFAULT_REGISTRY = 'ghcr.io/octogee-ai/octogee-cloud'
REGISTRY = 'registry.example/operator'


class CandidateBuildTests(unittest.TestCase):
    def write_gcloud(self, root):
        gcloud = root / 'gcloud'
        gcloud.write_text(MOCK_GCLOUD)
        gcloud.chmod(0o755)

    def run_build(self, root, extra_args, case='success', run_id='manual', registry=REGISTRY, image_registry=None, version_ref=None):
        key = root / 'key'
        key.touch()
        (root / "key.pub").write_text("ssh-ed25519 fixture")
        image_registry = image_registry or registry or DEFAULT_REGISTRY
        env = {**os.environ, 'PATH': f'{root}:{os.environ["PATH"]}', 'OCTOGEE_GCE_SSH_KEY': str(key), 'BUILD_CALLS': str(root / 'calls'), 'OCTOGEE_IMAGE_RUN_ID': run_id, 'BUILD_CASE': case,
               'OCTOGEE_DESKTOP_EDGE_IMAGE': f'{image_registry}/gateway-edge@sha256:' + 'b' * 64, 'OCTOGEE_DESKTOP_GATEWAY_IMAGE': f'{image_registry}/octogee-gateway-builder@sha256:' + 'a' * 64}
        env.pop('OCTOGEE_DESKTOP_REGISTRY', None)
        env.pop('OCTOGEE_DESKTOP_REGISTRY_SECRET', None)
        if registry is not None:
            env['OCTOGEE_DESKTOP_REGISTRY'] = registry
        if version_ref is not None:
            env['OCTOGEE_DESKTOP_REGISTRY_SECRET'] = version_ref
        return subprocess.run(['bash', str(Path(__file__).with_name('build.sh')), '--project', 'fixture', *extra_args],
            env=env, capture_output=True, text=True, timeout=10)

    def calls(self, root):
        path = root / 'calls'
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def pipeline_command(self, root):
        return next(args for args in self.calls(root) if 'ssh' in args and 'pipeline.sh' in args[-1])[-1]

    def test_default_registry_is_the_public_release_registry(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            result = self.run_build(root, [], registry=None)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            pipeline = self.pipeline_command(root)
            self.assertIn(f"OCTOGEE_DESKTOP_REGISTRY='{DEFAULT_REGISTRY}'", pipeline)
            self.assertIn(f"OCTOGEE_DESKTOP_GATEWAY_IMAGE='{DEFAULT_REGISTRY}/octogee-gateway-builder@sha256:" + 'a' * 64 + "'", pipeline)

    def test_registry_secret_reaches_the_pipeline_by_reference(self):
        version_ref = 'projects/fixture/secrets/registry-pull/versions/3'
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            result = self.run_build(root, [], version_ref=version_ref)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn(f"OCTOGEE_DESKTOP_REGISTRY_SECRET='{version_ref}'", self.pipeline_command(root))
            self.assertFalse(any('secrets' in args and 'access' in args for args in self.calls(root)))
            self.assertEqual(self.builder_scopes(root), 'storage-rw,logging-write,cloud-platform')

    def test_builder_without_a_registry_secret_keeps_storage_and_logging_scopes(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            result = self.run_build(root, [])
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual(self.builder_scopes(root), 'storage-rw,logging-write')

    def builder_scopes(self, root):
        create = next(args for args in self.calls(root) if args[:3] == ['compute', 'instances', 'create'] and '--enable-nested-virtualization' in args)
        return create[create.index('--scopes') + 1]

    def test_malformed_registry_secret_is_refused_before_any_cloud_call(self):
        for registry, version_ref, message in [
            (REGISTRY, 'registry-pull', 'invalid OCTOGEE_DESKTOP_REGISTRY_SECRET'),
            ('us-central1-docker.pkg.dev/example/images', 'projects/fixture/secrets/registry-pull/versions/3', "uses the VM's Google identity"),
        ]:
            with self.subTest(registry), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                self.write_gcloud(root)
                result = self.run_build(root, [], registry=registry, version_ref=version_ref)
                self.assertEqual(result.returncode, 2)
                self.assertIn(message, result.stderr)
                self.assertEqual(self.calls(root), [])

    def test_default_registry_refuses_images_from_any_other_registry(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            result = self.run_build(root, [], registry=None, image_registry=REGISTRY)
            self.assertEqual(result.returncode, 2)
            self.assertIn(f'Builder gateway image {REGISTRY}/octogee-gateway-builder@sha256:{"a" * 64} is not in the configured registry {DEFAULT_REGISTRY} (OCTOGEE_DESKTOP_REGISTRY)', result.stderr)
            self.assertEqual(self.calls(root), [])

    def test_configured_registry_accepts_only_its_own_digest_pinned_images(self):
        refused = {
            'other registry': 'registry.example/other',
            'longer repository name': REGISTRY + '-other',
            'nested repository': REGISTRY + '/nested',
            'parent repository': 'registry.example',
        }
        for label, image_registry in refused.items():
            with self.subTest(label), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                self.write_gcloud(root)
                result = self.run_build(root, [], image_registry=image_registry)
                self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
                self.assertIn(f'Builder gateway image {image_registry}/octogee-gateway-builder@sha256:{"a" * 64} is not in the configured registry {REGISTRY} (OCTOGEE_DESKTOP_REGISTRY)', result.stderr)
                self.assertEqual(self.calls(root), [])
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            result = self.run_build(root, [])
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn(f"OCTOGEE_DESKTOP_REGISTRY='{REGISTRY}'", self.pipeline_command(root))

    def test_tag_addressed_images_are_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            key = root / 'key'
            key.touch()
            result = subprocess.run(['bash', str(Path(__file__).with_name('build.sh')), '--project', 'fixture'],
                env={**os.environ, 'PATH': f'{root}:{os.environ["PATH"]}', 'OCTOGEE_GCE_SSH_KEY': str(key), 'BUILD_CALLS': str(root / 'calls'),
                     'OCTOGEE_DESKTOP_REGISTRY': REGISTRY, 'OCTOGEE_DESKTOP_GATEWAY_IMAGE': f'{REGISTRY}/octogee-gateway-builder:latest',
                     'OCTOGEE_DESKTOP_EDGE_IMAGE': f'{REGISTRY}/gateway-edge@sha256:' + 'b' * 64}, capture_output=True, text=True, timeout=10)
            self.assertEqual(result.returncode, 2)
            self.assertIn('is not an immutable digest-pinned image', result.stderr)
            self.assertEqual(self.calls(root), [])

    def test_malformed_registry_is_refused(self):
        for registry in ['https://registry.example/operator', 'registry.example', 'Registry.Example/operator', 'registry.example/operator/', "registry.example/op'erator"]:
            with self.subTest(registry), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                self.write_gcloud(root)
                result = self.run_build(root, [], registry=registry, image_registry=REGISTRY)
                self.assertEqual(result.returncode, 2)
                self.assertIn('invalid OCTOGEE_DESKTOP_REGISTRY', result.stderr)
                self.assertEqual(self.calls(root), [])

    def test_exhausted_zone_falls_back_and_addresses_the_builder_there(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            result = self.run_build(root, ['--zone', 'us-central1-a', '--fallback-zones', 'us-central1-b,us-central1-c'], case='zone-exhausted')
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertIn('zone us-central1-a has no capacity', result.stderr)
            calls = [json.loads(line) for line in (root / 'calls').read_text().splitlines()]
            creates = [args for args in calls if args[:3] == ['compute', 'instances', 'create']]
            self.assertEqual([args[args.index('--zone') + 1] for args in creates], ['us-central1-a', 'us-central1-b'])
            scp = next(args for args in calls if args[:2] == ['compute', 'scp'])
            self.assertEqual(scp[scp.index('--zone') + 1], 'us-central1-b')

    def test_non_capacity_create_failure_does_not_fall_back(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            result = self.run_build(root, ['--zone', 'us-central1-a', '--fallback-zones', 'us-central1-b'], case='create-failed')
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('quota exceeded', result.stderr)
            calls = [json.loads(line) for line in (root / 'calls').read_text().splitlines()]
            self.assertEqual(len([args for args in calls if args[:3] == ['compute', 'instances', 'create']]), 1)

    def test_candidate_does_not_advance_family(self):
        for candidate in [False, True]:
            with self.subTest(candidate=candidate), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                self.write_gcloud(root)
                result = self.run_build(root, ['--candidate'] if candidate else [], run_id='123-1' if candidate else 'manual')
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                calls = [json.loads(line) for line in (root / 'calls').read_text().splitlines()]
                registration = next(args for args in calls if args[:3] == ['compute', 'images', 'create'])
                self.assertEqual('--family' in registration, not candidate)
                builder = next(args for args in calls if args[:3] == ['compute', 'instances', 'create'])
                self.assertEqual('--max-run-duration=2h' in builder, candidate)
                self.assertEqual('--instance-termination-action=DELETE' in builder, candidate)

    def test_image_is_created_from_the_stopped_builders_attached_disk_in_its_zone(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            result = self.run_build(root, ['--zone', 'us-central1-a', '--fallback-zones', 'us-central1-b', '--builder-name', 'builder-x', '--image-name', 'image-x'], case='zone-exhausted')
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            calls = [json.loads(line) for line in (root / 'calls').read_text().splitlines()]
            builder = [args for args in calls if args[:3] == ['compute', 'instances', 'create']][-1]
            self.assertIn('name=builder-x-image,device-name=octogee-image,size=40GB,type=pd-ssd,auto-delete=yes', builder[builder.index('--create-disk') + 1])
            pipeline = next(args for args in calls if 'ssh' in args and 'pipeline.sh' in args[-1])[-1]
            self.assertIn("IMAGE_DEVICE='/dev/disk/by-id/google-octogee-image'", pipeline)
            self.assertIn("DISK_GB='40'", pipeline)
            self.assertIn(f"OCTOGEE_DESKTOP_GATEWAY_IMAGE='{REGISTRY}/octogee-gateway-builder@sha256:" + "a" * 64 + "'", pipeline)
            stop = calls.index(['compute', 'instances', 'stop', 'builder-x', '--zone', 'us-central1-b', '--project', 'fixture', '--quiet'])
            registration = next(i for i, args in enumerate(calls) if args[:3] == ['compute', 'images', 'create'])
            self.assertLess(stop, registration)
            image = calls[registration]
            self.assertEqual(image[image.index('--source-disk') + 1], 'builder-x-image')
            self.assertEqual(image[image.index('--source-disk-zone') + 1], 'us-central1-b')
            self.assertIn('omarchy=4-6-0-1', image[image.index('--labels') + 1])
            self.assertIn('omarchy-iso=4-6-0', image[image.index('--labels') + 1])
            self.assertIn('home-admission=retained-v1', image[image.index('--labels') + 1].split(','))
            self.assertIn('home-restore=gated-v1', image[image.index('--labels') + 1].split(','))
            self.assertNotIn('--source-uri', image)
            delete = calls.index(['compute', 'instances', 'delete', 'builder-x', '--zone', 'us-central1-b', '--project', 'fixture', '--quiet', '--async'])
            self.assertGreater(delete, registration)

    def test_dead_pipeline_prints_the_lines_it_wrote_before_dying(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            result = self.run_build(root, ['--builder-name', 'builder-x'], case='pipeline-died')
            self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
            self.assertIn('[customize] packages', result.stdout)
            self.assertIn("[guest] fatal: unable to access 'https://source.example/tool/': The requested URL returned error: 503", result.stdout)
            self.assertIn('pipeline exited without PIPELINE_DONE', result.stderr)
            self.assertEqual(self.calls(root)[-1][:4], ['compute', 'instances', 'delete', 'builder-x'])

    def test_failed_registration_still_deletes_the_builder_and_its_image_disk(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.write_gcloud(root)
            result = self.run_build(root, ['--builder-name', 'builder-x'], case='register-failed')
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('image create failed', result.stderr)
            calls = [json.loads(line) for line in (root / 'calls').read_text().splitlines()]
            self.assertEqual(calls[-1][:4], ['compute', 'instances', 'delete', 'builder-x'])

    def test_base_cache_preload_installs_complete_stepup_verification_config(self):
        import io
        import tarfile

        stepup_members = {
            'etc/sudoers.d/octo-desktop',
            'etc/pam.d/sudo',
            'etc/pam.d/polkit-1',
            'etc/polkit-1/rules.d/49-octogee-builder.rules',
            'etc/systemd/system/octo-stepup-grant.socket',
            'etc/systemd/system/octo-stepup-grant.service',
            'usr/local/bin/octo-pam-stepup',
        }
        mock_gcloud = '''#!/usr/bin/env python3
import base64, json, os, sys
args = sys.argv[1:]
stdin_data = b''
if 'ssh' in args:
    cmd = args[-1]
    if 'tar -C /usr/share/octogee-image-stage/stepup -xf -' in cmd:
        stdin_data = sys.stdin.buffer.read()
        with open(os.environ['STEPUP_TAR'], 'wb') as out:
            out.write(stdin_data)
    elif 'bash -s' in cmd:
        stdin_data = sys.stdin.buffer.read()
        with open(os.environ['SEAL_SCRIPT'], 'wb') as out:
            out.write(stdin_data)
with open(os.environ['BUILD_CALLS'], 'a') as log:
    log.write(json.dumps(args) + '\\n')
if args[:3] == ['compute', 'images', 'describe']:
    # Return READY with the exact computed fingerprint so build.sh reuses a pre-change base image.
    fp = os.environ['EXPECTED_FP']
    print(f'READY\\t{fp[:32]}\\t{fp[32:]}')
elif 'ssh' in args and 'omarchy version' in args[-1]:
    print('4.6.0-1')
elif args[:3] == ['auth', 'print-access-token']:
    print('fake-token')
'''
        image_dir = Path(__file__).parent
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            gcloud = root / 'gcloud'
            gcloud.write_text(mock_gcloud, encoding='utf-8')
            gcloud.chmod(0o755)
            key = root / 'key'
            key.touch()
            (root / 'key.pub').write_text('ssh-ed25519 fixture', encoding='utf-8')

            # Compute the exact base fingerprint matching build.sh's payload so --base-cache hits READY.
            payload = root / 'payload'
            payload.mkdir()
            import shutil
            for name in ('pipeline.sh', 'customize.sh', 'registry.sh'):
                shutil.copy2(image_dir / name, payload / name)
            shutil.copytree(image_dir / 'cidata', payload / 'cidata')
            shutil.copytree(image_dir / 'rootfs', payload / 'rootfs')
            shutil.copytree(image_dir.parent / 'rootfs', payload / 'desktop-rootfs')
            subprocess.run(
                ['go', 'build', '-trimpath', '-buildvcs=false', '-o', str(payload / 'rootfs/usr/local/bin/octo-openshell-quota'), '.'],
                cwd=image_dir / 'openshell-quota',
                env={**os.environ, 'CGO_ENABLED': '0', 'GOOS': 'linux', 'GOARCH': 'amd64', 'GOWORK': 'off'},
                check=True,
                timeout=30,
            )
            fp = subprocess.check_output(
                ['python3', str(image_dir / 'base-fingerprint.py'), str(payload), '4.6.0',
                 '84fcde71310d0e121099653788a5e36f7d46658fcbfbb94fa7fbf4462f1b1c55', '40'],
                text=True,
            ).strip()

            stepup_tar = root / 'stepup.tar'
            seal_script = root / 'seal.sh'
            env = {
                **os.environ,
                'PATH': f'{root}:{os.environ["PATH"]}',
                'OCTOGEE_GCE_SSH_KEY': str(key),
                'BUILD_CALLS': str(root / 'calls'),
                'STEPUP_TAR': str(stepup_tar),
                'SEAL_SCRIPT': str(seal_script),
                'EXPECTED_FP': fp,
                'OCTOGEE_DESKTOP_REGISTRY': REGISTRY,
                'OCTOGEE_DESKTOP_GATEWAY_IMAGE': f'{REGISTRY}/octogee-gateway-builder@sha256:' + 'a' * 64,
                'OCTOGEE_DESKTOP_EDGE_IMAGE': f'{REGISTRY}/gateway-edge@sha256:' + 'b' * 64,
            }
            result = subprocess.run(
                ['bash', str(image_dir / 'build.sh'), '--project', 'fixture', '--base-cache', '--builder-name', 'builder-x'],
                env=env,
                capture_output=True,
                text=True,
                timeout=30,
            )
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertTrue(stepup_tar.exists(), 'preload must upload step-up verification tar before SEAL')
            with tarfile.open(fileobj=io.BytesIO(stepup_tar.read_bytes()), mode='r:*') as tf:
                members = {m.name.lstrip('./') for m in tf.getmembers() if m.isfile()}
            self.assertTrue(stepup_members.issubset(members), f'missing step-up members: {stepup_members - members}')

            seal = seal_script.read_text(encoding='utf-8')
            for expected in sorted(stepup_members):
                self.assertIn(expected, seal)
            self.assertIn('chmod 0755 /usr/local/bin/octo-pam-stepup', seal)
            self.assertIn('systemctl daemon-reload', seal)
            self.assertLess(seal.index('systemctl daemon-reload'), seal.index('systemctl enable '))
            self.assertIn('octo-stepup-grant.socket', seal)


if __name__ == '__main__':
    unittest.main()
