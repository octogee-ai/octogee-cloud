import base64
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOTFS = Path(__file__).parent / 'rootfs'
HELPER = ROOTFS / 'usr/local/bin/docker-credential-octogee'
AGENT = ROOTFS / 'usr/local/bin/octo-gateway-agent'
REGISTRY_SCRIPT = Path(__file__).with_name('registry.sh')
IMAGE = 'us-central1-docker.pkg.dev/example/images/octogee-gateway-builder@sha256:' + 'a' * 64
PRIVATE_HOST = 'registry.example:5000'
DOCKER_HUB_KEYS = ['https://index.docker.io/v1/', 'docker.io', 'index.docker.io', 'registry-1.docker.io']
CREDENTIAL_CASES = [
    ('robot:pass\r\n', 'robot', 'pass'),
    ('robot:pass\r', 'robot', 'pass'),
    ('robot:pass\n\r\n', 'robot', 'pass'),
    ('ro\tbot:pa\u0001ss\u001f', 'ro\tbot', 'pa\u0001ss\u001f'),
    ('robot:line\nbreak\u007f"\\é', 'robot', 'line\nbreak\u007f"\\é'),
]
PROVIDER_VERSION = 'projects/fixture/secrets/registry-pull/versions/3'
PROVIDER_VERSION_URL = f'https://secretmanager.googleapis.com/v1/{PROVIDER_VERSION}:access'
MOCK_CURL = '''#!/usr/bin/env python3
import json, os, sys
headers = sys.stdin.read()
with open(os.environ['CURL_CALLS'], 'a') as log: log.write(json.dumps({'args': sys.argv[1:], 'stdin': headers}) + '\\n')
sys.stdout.write(os.environ.get('CURL_BODY', '') + '\\n' + os.environ['CURL_STATUS'])
'''


def registry_function(function, registry, version_ref=None):
    env = {key: value for key, value in os.environ.items() if key != 'OCTOGEE_DESKTOP_REGISTRY_SECRET'}
    if version_ref is not None:
        env['OCTOGEE_DESKTOP_REGISTRY_SECRET'] = version_ref
    script = f'set -eu; source "$1"; ref="$(desktop_registry_secret "$2")"; {function} "$2" "$ref"'
    return subprocess.run(['bash', '-c', script, 'render', str(REGISTRY_SCRIPT), registry], capture_output=True, text=True, env=env)


def render_docker_config(registry, version_ref=None):
    return registry_function('desktop_docker_config', registry, version_ref)


def version_payload(credential):
    return json.dumps({'name': PROVIDER_VERSION, 'payload': {'data': base64.b64encode(credential.encode()).decode(), 'dataCrc32c': '1'}})


def helper(action, token=None, server='us-central1-docker.pkg.dev', config=None, curl_status='200', curl_body=None):
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        curl = root / 'curl'
        curl.write_text(MOCK_CURL)
        curl.chmod(0o755)
        config_file = root / 'registry-credentials'
        if config is not None:
            config_file.write_text(config)
        env = {key: value for key, value in os.environ.items() if key != 'OCTOGEE_REGISTRY_TOKEN'}
        env.update({'PATH': f'{root}:{os.environ["PATH"]}', 'CURL_CALLS': str(root / 'calls'), 'CURL_STATUS': curl_status,
                    'CURL_BODY': curl_body if curl_body is not None else version_payload('robot$pull:s3cret:"with\\slash\n'),
                    'OCTOGEE_REGISTRY_CREDENTIALS_FILE': str(config_file)})
        if token is not None:
            env['OCTOGEE_REGISTRY_TOKEN'] = token
        result = subprocess.run(['bash', str(HELPER), action], input=server + '\n', env=env, capture_output=True, text=True)
        calls = (root / 'calls').read_text().splitlines() if (root / 'calls').exists() else []
        result.curl_calls = [json.loads(line) for line in calls]
        return result


class CredentialHelperTests(unittest.TestCase):
    def test_artifact_registry_config_is_byte_identical_to_the_retained_images_config(self):
        result = render_docker_config('us-central1-docker.pkg.dev/example/images')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, '{"credHelpers": {"us-central1-docker.pkg.dev": "octogee"}}\n')
        self.assertEqual(HELPER.name, 'docker-credential-' + json.loads(result.stdout)['credHelpers']['us-central1-docker.pkg.dev'])
        self.assertTrue(os.access(HELPER, os.X_OK))

    def test_other_google_registry_hosts_route_to_the_shipped_helper(self):
        for registry, host in [('europe-west1-docker.pkg.dev/example/images', 'europe-west1-docker.pkg.dev'),
                               ('gcr.io/example', 'gcr.io'), ('eu.gcr.io/example', 'eu.gcr.io')]:
            with self.subTest(registry):
                result = render_docker_config(registry)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, '{"credHelpers": {"%s": "octogee"}}\n' % host)

    def test_other_registry_hosts_get_no_credential_helper(self):
        for registry in ['ghcr.io/example/images', 'registry.example:5000/operator', 'docker.pkg.dev.example/images', 'evilgcr.io/example']:
            with self.subTest(registry):
                result = render_docker_config(registry)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, '{}\n')

    def test_a_secret_ref_routes_only_its_own_host_to_the_shipped_helper(self):
        result = render_docker_config('registry.example:5000/operator', PROVIDER_VERSION)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, '{"credHelpers": {"registry.example:5000": "octogee"}}\n')

    def test_a_docker_hub_secret_ref_routes_the_hub_server_url_to_the_helper(self):
        for registry in ['docker.io/operator', 'index.docker.io/operator', 'registry-1.docker.io/operator']:
            with self.subTest(registry):
                result = render_docker_config(registry, PROVIDER_VERSION)
                self.assertEqual(result.returncode, 0, result.stderr)
                helpers = json.loads(result.stdout)['credHelpers']
                self.assertEqual(helpers, {key: 'octogee' for key in DOCKER_HUB_KEYS})
                providers = registry_function('desktop_registry_credentials', registry, PROVIDER_VERSION)
                self.assertEqual(providers.returncode, 0, providers.stderr)
                self.assertEqual(providers.stdout, f'docker.io secret-ref {PROVIDER_VERSION}\n')
                pulled_host = registry.split('/')[0]
                cli_key = 'https://index.docker.io/v1/' if pulled_host in ('docker.io', 'index.docker.io') else pulled_host
                self.assertEqual(helpers.get(cli_key), 'octogee')
                answer = helper('get', token='fixture-token', server=cli_key, config=providers.stdout)
                self.assertEqual(answer.returncode, 0, answer.stderr)
                self.assertEqual(json.loads(answer.stdout)['Username'], 'robot$pull')

    def test_credential_providers_name_each_registry_host(self):
        for registry, version_ref, line in [
            ('registry.example:5000/operator', PROVIDER_VERSION, f'registry.example:5000 secret-ref {PROVIDER_VERSION}\n'),
            ('us-central1-docker.pkg.dev/example/images', None, 'us-central1-docker.pkg.dev google-identity\n'),
            ('ghcr.io/example/images', None, 'ghcr.io anonymous\n'),
        ]:
            with self.subTest(registry):
                result = registry_function('desktop_registry_credentials', registry, version_ref)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, line)

    def test_a_malformed_secret_ref_is_refused(self):
        for version_ref in ['registry-pull', 'projects/fixture/secrets/registry-pull', f'{PROVIDER_VERSION}/extra', 'projects/fixture/secrets/a b/versions/1']:
            with self.subTest(version_ref):
                result = render_docker_config('registry.example/operator', version_ref)
                self.assertEqual(result.returncode, 2)
                self.assertIn('invalid OCTOGEE_DESKTOP_REGISTRY_SECRET', result.stderr)
                self.assertEqual(result.stdout, '')

    def test_a_secret_ref_for_a_google_registry_is_refused(self):
        result = render_docker_config('us-central1-docker.pkg.dev/example/images', PROVIDER_VERSION)
        self.assertEqual(result.returncode, 2)
        self.assertIn("us-central1-docker.pkg.dev uses the VM's Google identity", result.stderr)

    def test_the_image_overlay_ships_no_static_docker_config(self):
        self.assertFalse((ROOTFS / 'root/.docker/config.json').exists())

    def test_get_answers_with_the_token_handed_to_the_pull(self):
        result = helper('get', token='fixture"quoted\\slashed')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), {'ServerURL': 'us-central1-docker.pkg.dev', 'Username': 'oauth2accesstoken', 'Secret': 'fixture"quoted\\slashed'})

    def test_get_without_a_token_fails_instead_of_pulling_anonymously(self):
        for token in (None, ''):
            result = helper('get', token=token)
            self.assertEqual(result.returncode, 1, result.stdout)
            self.assertEqual(result.stdout, '')
            self.assertIn('OCTOGEE_REGISTRY_TOKEN is not set for us-central1-docker.pkg.dev', result.stderr)
            self.assertNotIn('credentials not found', result.stderr)

    def test_get_answers_a_secret_ref_host_with_its_secret_manager_credential(self):
        result = helper('get', token='fixture-token', server=PRIVATE_HOST, config=f'{PRIVATE_HOST} secret-ref {PROVIDER_VERSION}\n')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), {'ServerURL': PRIVATE_HOST, 'Username': 'robot$pull', 'Secret': 's3cret:"with\\slash'})
        self.assertEqual(len(result.curl_calls), 1)
        call = result.curl_calls[0]
        self.assertEqual(call['args'][-1], PROVIDER_VERSION_URL)
        self.assertIn('@-', call['args'])
        self.assertEqual(call['stdin'], 'Authorization: Bearer fixture-token\n')
        self.assertNotIn('fixture-token', ' '.join(call['args']))
        self.assertNotIn('s3cret', result.stderr)

    def test_get_offers_a_secret_ref_credential_to_no_other_host(self):
        config = f'{PRIVATE_HOST} secret-ref {PROVIDER_VERSION}\n'
        for server in ['registry.example', 'registry.example:5001', 'other.example', 'evil.registry.example:5000']:
            with self.subTest(server):
                result = helper('get', token='fixture-token', server=server, config=config)
                self.assertEqual(result.returncode, 1, result.stdout)
                self.assertEqual(result.stdout, '')
                self.assertIn(f'{server} pulls anonymously', result.stderr)
                self.assertEqual(result.curl_calls, [])

    def test_get_answers_every_docker_hub_alias_with_the_hub_credential(self):
        for entry in ['docker.io', 'index.docker.io', 'registry-1.docker.io']:
            for server in ['https://index.docker.io/v1/', 'index.docker.io', 'registry-1.docker.io', 'docker.io']:
                with self.subTest(entry=entry, server=server):
                    result = helper('get', token='fixture-token', server=server, config=f'{entry} secret-ref {PROVIDER_VERSION}\n')
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(json.loads(result.stdout), {'ServerURL': server, 'Username': 'robot$pull', 'Secret': 's3cret:"with\\slash'})

    def test_get_keeps_a_docker_hub_credential_from_look_alike_hosts(self):
        for server in ['docker.io.example', 'mirror.docker.io', 'https://index.docker.io.example/v1/', PRIVATE_HOST]:
            with self.subTest(server):
                result = helper('get', token='fixture-token', server=server, config=f'docker.io secret-ref {PROVIDER_VERSION}\n')
                self.assertEqual(result.returncode, 1, result.stdout)
                self.assertEqual(result.stdout, '')
                self.assertEqual(result.curl_calls, [])

    def test_get_keeps_the_vm_identity_for_google_hosts_beside_a_secret_ref(self):
        result = helper('get', token='fixture-token', config=f'{PRIVATE_HOST} secret-ref {PROVIDER_VERSION}\n')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), {'ServerURL': 'us-central1-docker.pkg.dev', 'Username': 'oauth2accesstoken', 'Secret': 'fixture-token'})
        self.assertEqual(result.curl_calls, [])

    def test_get_accepts_a_server_url_with_a_scheme(self):
        result = helper('get', token='fixture-token', server=f'https://{PRIVATE_HOST}', config=f'{PRIVATE_HOST} secret-ref {PROVIDER_VERSION}\n')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)['Username'], 'robot$pull')

    def test_get_fails_clearly_when_the_secret_is_missing(self):
        result = helper('get', token='fixture-token', server=PRIVATE_HOST, config=f'{PRIVATE_HOST} secret-ref {PROVIDER_VERSION}\n',
                        curl_status='404', curl_body='{"error": {"code": 404, "status": "NOT_FOUND"}}')
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, '')
        self.assertIn(f'registry credential secret {PROVIDER_VERSION} for {PRIVATE_HOST} was not found', result.stderr)

    def test_get_fails_when_secret_manager_refuses_the_vm(self):
        result = helper('get', token='fixture-token', server=PRIVATE_HOST, config=f'{PRIVATE_HOST} secret-ref {PROVIDER_VERSION}\n',
                        curl_status='403', curl_body='{"error": {"code": 403}}')
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, '')
        self.assertIn(f'Secret Manager answered HTTP 403 for {PROVIDER_VERSION} ({PRIVATE_HOST})', result.stderr)

    def test_get_emits_valid_json_for_line_endings_and_control_characters(self):
        for credential, username, password in CREDENTIAL_CASES:
            with self.subTest(credential=credential):
                result = helper('get', token='fixture-token', server=PRIVATE_HOST, config=f'{PRIVATE_HOST} secret-ref {PROVIDER_VERSION}\n',
                                curl_body=version_payload(credential))
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(json.loads(result.stdout), {'ServerURL': PRIVATE_HOST, 'Username': username, 'Secret': password})

    def test_get_refuses_a_secret_without_a_username_and_password(self):
        for credential in ['token-only', ':hunter2', 'robot:']:
            with self.subTest(credential):
                result = helper('get', token='fixture-token', server=PRIVATE_HOST, config=f'{PRIVATE_HOST} secret-ref {PROVIDER_VERSION}\n',
                                curl_body=version_payload(credential))
                self.assertEqual(result.returncode, 1)
                self.assertEqual(result.stdout, '')
                self.assertIn(f'secret {PROVIDER_VERSION} for {PRIVATE_HOST} must hold username:password', result.stderr)
                self.assertNotIn(credential.strip(':'), result.stderr)

    def test_get_refuses_a_secret_ref_without_a_token(self):
        result = helper('get', server=PRIVATE_HOST, config=f'{PRIVATE_HOST} secret-ref {PROVIDER_VERSION}\n')
        self.assertEqual(result.returncode, 1)
        self.assertIn(f'OCTOGEE_REGISTRY_TOKEN is not set for {PRIVATE_HOST}', result.stderr)
        self.assertEqual(result.curl_calls, [])

    def test_get_refuses_malformed_provider_entries(self):
        for config, message in [
            (f'{PRIVATE_HOST} vault {PROVIDER_VERSION}\n', f"unknown provider 'vault' for {PRIVATE_HOST}"),
            (f'{PRIVATE_HOST} secret-ref not-a-secret\n', f'malformed secret-ref for {PRIVATE_HOST}'),
            (f'{PRIVATE_HOST} google-identity\n', f'google-identity applies only to Google registries, not {PRIVATE_HOST}'),
        ]:
            with self.subTest(config):
                result = helper('get', token='fixture-token', server=PRIVATE_HOST, config=config)
                self.assertEqual(result.returncode, 1)
                self.assertEqual(result.stdout, '')
                self.assertIn(message, result.stderr)
                self.assertEqual(result.curl_calls, [])

    def test_refuses_to_store_or_erase_credentials(self):
        for action in ('store', 'erase'):
            result = helper(action, token='fixture')
            self.assertEqual(result.returncode, 1, action)
            self.assertIn(f'refuses to {action}', result.stderr)

    def test_rejects_unknown_actions(self):
        result = helper('list', token='fixture')
        self.assertEqual(result.returncode, 1)
        self.assertIn("unsupported action 'list'", result.stderr)


class GatewayAgentImagePullTests(unittest.TestCase):
    def ensure_image(self, cached=False, token_fails=False, free_kib=20 * 1024 * 1024, unused_kib=0, prune_failures=0, attempts=1):
        body = AGENT.read_text().split('ensure_image() {', 1)[1].split('\nwaiting=0', 1)[0]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'state').mkdir()
            docker = root / 'docker'
            docker.write_text('#!/bin/bash\nprintf "%s\\t%s\\n" "$*" "${OCTOGEE_REGISTRY_TOKEN:-}" >> "$RECORD"\n'
                              'if [[ "$1 $2" == "image inspect" && "$TEST_CACHED" == 0 ]]; then exit 1; fi\n'
                              'if [[ "$1 $2" == "image prune" ]]; then\n'
                              '  if (( $(grep -c "^image prune" "$RECORD") <= TEST_PRUNE_FAILURES )); then exit 1; fi\n'
                              '  echo $(( $(cat "$TEST_FREE_KIB") + $(cat "$TEST_UNUSED_KIB") )) > "$TEST_FREE_KIB"; echo 0 > "$TEST_UNUSED_KIB"\n'
                              'fi\nexit 0\n')
            docker.chmod(0o755)
            df = root / 'df'
            df.write_text('#!/bin/bash\nprintf "Filesystem 1024-blocks Used Available Capacity Mounted\\nfixture 0 0 %s 0%% /\\n" "$(cat "$TEST_FREE_KIB")"\n')
            (root / 'free').write_text(str(free_kib))
            (root / 'unused').write_text(str(unused_kib))
            df.chmod(0o755)
            script = ('set -euo pipefail\nSTATE_ROOT="$TEST_STATE_ROOT"\n'
                      'meta() { [[ "$TEST_TOKEN_FAILS" == 0 ]] || return 7; printf \'{"access_token":"fixture-token"}\'; }\n'
                      'ensure_image() {' + body + '\nfor ((n = 1; n < TEST_ATTEMPTS; n++)); do ensure_image "$TEST_IMAGE" || true; done\n'
                      'ensure_image "$TEST_IMAGE" && echo ENSURED\n')
            result = subprocess.run(['bash', '-c', script], env={
                **os.environ, 'PATH': f'{root}:{os.environ["PATH"]}', 'RECORD': str(root / 'calls'),
                'TEST_STATE_ROOT': str(root / 'state'), 'TEST_IMAGE': IMAGE,
                'TEST_CACHED': str(int(cached)), 'TEST_TOKEN_FAILS': str(int(token_fails)), 'TEST_FREE_KIB': str(root / 'free'),
                'TEST_UNUSED_KIB': str(root / 'unused'), 'TEST_PRUNE_FAILURES': str(prune_failures), 'TEST_ATTEMPTS': str(attempts)}, capture_output=True, text=True, timeout=10)
            calls = [line.split('\t') for line in (root / 'calls').read_text().splitlines()] if (root / 'calls').exists() else []
            cache = (root / 'state/gateway-image-cache').read_text() if (root / 'state/gateway-image-cache').exists() else ''
            return result, calls, cache

    def test_pulls_with_the_instance_token_through_the_helper_without_logging_in(self):
        result, calls, cache = self.ensure_image()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('ENSURED', result.stdout)
        self.assertEqual([args for args, _ in calls], [f'image inspect {IMAGE}', f'pull -q {IMAGE}'])
        self.assertEqual(dict(calls)[f'pull -q {IMAGE}'], 'fixture-token')
        self.assertNotIn('fixture-token', result.stdout + result.stderr + ''.join(args for args, _ in calls))
        self.assertEqual(cache, IMAGE + '\n')

    def test_cached_image_needs_no_token(self):
        result, calls, _ = self.ensure_image(cached=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, [[f'image inspect {IMAGE}', '']])

    def test_unavailable_instance_token_fails_the_pull(self):
        result, calls, cache = self.ensure_image(token_fails=True)
        self.assertEqual(result.returncode, 1)
        self.assertNotIn('ENSURED', result.stdout)
        self.assertEqual([args for args, _ in calls], [f'image inspect {IMAGE}'])
        self.assertEqual(cache, '')

    def test_low_boot_space_refuses_a_new_image_without_affecting_cached_images(self):
        result, calls, cache = self.ensure_image(free_kib=1024 * 1024)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('boot disk', result.stderr)
        self.assertFalse([args for args, _ in calls if args.startswith('pull')])
        self.assertEqual(cache, '')
        cached, calls, _ = self.ensure_image(cached=True, free_kib=0)
        self.assertEqual(cached.returncode, 0, cached.stderr)
        self.assertEqual(calls, [[f'image inspect {IMAGE}', '']])

    def test_unused_images_make_room_for_a_new_image(self):
        for failures, attempts in [(0, 1), (1, 2)]:
            with self.subTest(prune_failures=failures):
                result, calls, cache = self.ensure_image(free_kib=1024 * 1024, unused_kib=30 * 1024 * 1024, prune_failures=failures, attempts=attempts)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual([args for args, _ in calls if args.startswith('pull')], [f'pull -q {IMAGE}'])
                self.assertEqual(cache, IMAGE + '\n')

    def test_a_disk_that_stays_full_is_cleaned_only_once(self):
        result, calls, _ = self.ensure_image(free_kib=1024 * 1024, unused_kib=1024 * 1024, attempts=5)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stderr.count('boot disk needs at least 16 GiB free'), 5)
        self.assertEqual([args for args, _ in calls if 'inspect' not in args], ['image prune -af'])

    def test_enough_room_keeps_unused_images(self):
        _, calls, _ = self.ensure_image(unused_kib=30 * 1024 * 1024)
        self.assertFalse([args for args, _ in calls if 'prune' in args])


if __name__ == '__main__':
    unittest.main()
