from importlib.machinery import SourceFileLoader
from importlib.util import module_from_spec, spec_from_loader
import os
from pathlib import Path
import stat
import subprocess
import tempfile
import unittest

BIN = Path(__file__).with_name('rootfs') / 'usr/local/bin'
AGENT = BIN / 'octo-gateway-agent'
BINDING = {'gateway-id': 'gw-1', 'gateway-image': 'registry.example/operator/gateway@sha256:' + 'a' * 64,
           'octogee-api-url': 'https://api.example'}

# Instance attributes are files. Each metadata wait applies the next change, so a
# test scripts what the operator does while the VM waits in warm standby.
STUBS = r'''set -euo pipefail
STATE_ROOT="$TEST_ROOT/state"
attr() { cat "$TEST_ROOT/attributes/$1" 2>/dev/null || true; }
answered_attr() { [ ! -e "$TEST_ROOT/unreachable" ] || return 1; attr "$1"; }
meta_etag() { echo etag; }
ensure_image() { :; }
wait_for_metadata_change() {
  { cat "$RUN_OCTOGEE_DIR/allow-passwordless-sudo" 2>/dev/null || echo absent; } >> "$TEST_ROOT/observed"
  local step
  step="$(find "$TEST_ROOT/steps" -type f | sort | head -n 1)"
  [ -n "$step" ] || { echo "standby never ended" >&2; exit 3; }
  bash "$step"
  rm "$step"
}
'''


def stepup():
    loader = SourceFileLoader('octo_pam_stepup', str(BIN / 'octo-pam-stepup'))
    module = module_from_spec(spec_from_loader(loader.name, loader))
    loader.exec_module(module)
    return module


class AcceptanceSudoTests(unittest.TestCase):
    def standby(self, attributes, steps, owner_mode=None, inspect=lambda mode: None):
        source = AGENT.read_text()
        functions = 'RUN_OCTOGEE_DIR=' + source.split('\nRUN_OCTOGEE_DIR=', 1)[1].split('\n# Metadata is re-read', 1)[0]
        loop = 'waiting=0' + source.split('\nwaiting=0', 1)[1].split('\nregistry_credentials=', 1)[0]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            run = root / 'state/run-octogee'
            for path in (root / 'attributes', root / 'steps', run):
                path.mkdir(parents=True)
            for key, value in attributes.items():
                (root / 'attributes' / key).write_text(value)
            for index, step in enumerate(steps):
                (root / 'steps' / f'{index:02d}').write_text(f'cd "{root}"\n{step}\n')
            mode = run / 'allow-passwordless-sudo'
            if owner_mode is not None:
                mode.write_text(owner_mode)
            script = STUBS + functions + '\nRUN_OCTOGEE_DIR="$STATE_ROOT/run-octogee"\n' + loop
            result = subprocess.run(['bash', '-c', script], env={**os.environ, 'TEST_ROOT': str(root)},
                                    capture_output=True, text=True, timeout=10)
            inspect(mode)
            observed = (root / 'observed').read_text().split() if (root / 'observed').exists() else []
            return result, observed, mode.read_text() if mode.exists() else None, stepup().is_passwordless_enabled(mode_file=str(mode))

    def bind(self):
        return '\n'.join(f'printf %s "{value}" > attributes/{key}' for key, value in BINDING.items())

    def test_standby_refuses_sudo_until_the_operator_sets_the_attribute(self):
        result, observed, mode, passwordless = self.standby({}, ['printf true > attributes/acceptance-passwordless-sudo', self.bind()])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(observed, ['absent', 'true'])
        self.assertIsNone(mode)
        self.assertFalse(passwordless)

    def test_grant_is_readable_by_the_step_up_verifier_and_closed_to_other_writers(self):
        def inspect(mode):
            self.assertEqual(stat.S_IMODE(mode.stat().st_mode), 0o644)
            self.assertTrue(stepup().is_passwordless_enabled(mode_file=str(mode)))
        result, _, _, _ = self.standby({'acceptance-passwordless-sudo': 'true'}, ['exit 0'], inspect=inspect)
        self.assertEqual(result.returncode, 3, result.stderr)

    def test_other_attribute_values_grant_nothing(self):
        for value in ('false', 'TRUE', '1', ''):
            with self.subTest(value=value):
                _, observed, mode, _ = self.standby({'acceptance-passwordless-sudo': value}, [self.bind()])
                self.assertEqual(observed, ['absent'])
                self.assertIsNone(mode)

    def test_removing_the_attribute_revokes_the_grant(self):
        _, observed, _, _ = self.standby({'acceptance-passwordless-sudo': 'true'},
                                         ['rm attributes/acceptance-passwordless-sudo', self.bind()])
        self.assertEqual(observed, ['true', 'absent'])

    def test_unreachable_metadata_keeps_the_current_decision(self):
        _, observed, _, _ = self.standby({'acceptance-passwordless-sudo': 'true'},
                                         ['touch unreachable', 'rm unreachable attributes/acceptance-passwordless-sudo; touch unreachable', self.bind() + '\nrm unreachable'])
        self.assertEqual(observed, ['true', 'true', 'true'])

    def test_gateway_binding_ends_the_grant_before_the_agent_starts(self):
        result, observed, mode, passwordless = self.standby({'acceptance-passwordless-sudo': 'true'}, [self.bind()])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(observed, ['true'])
        self.assertIsNone(mode)
        self.assertFalse(passwordless)

    def test_bound_vm_ignores_the_attribute_and_keeps_the_mode_its_agent_set(self):
        for owner_mode in ('true\n', 'false\n'):
            with self.subTest(owner_mode=owner_mode):
                result, observed, mode, _ = self.standby({**BINDING, 'acceptance-passwordless-sudo': 'true'}, [], owner_mode=owner_mode)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(observed, [])
                self.assertEqual(mode, owner_mode)

    def test_standby_never_removes_a_mode_it_did_not_grant(self):
        _, observed, mode, _ = self.standby({}, [self.bind()], owner_mode='true\n')
        self.assertEqual(observed, ['true'])
        self.assertEqual(mode, 'true\n')


if __name__ == '__main__':
    unittest.main()
