import ipaddress
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

RUN = Path(__file__).parent / 'rootfs/usr/local/bin/octo-gateway-firewall'

MOCK_IPTABLES = r'''#!/usr/bin/env python3
import json
import os
import pathlib
import sys

state_path = pathlib.Path(os.environ['IPTABLES_STATE'])
log_path = pathlib.Path(os.environ['IPTABLES_CALLS'])

args = sys.argv[1:]
with log_path.open('a') as log:
    log.write(json.dumps(args) + '\n')

fail_on = os.environ.get('IPTABLES_FAIL_ON', '')
if fail_on and fail_on in args:
    sys.exit(int(os.environ.get('IPTABLES_FAIL_CODE', '24')))

if state_path.exists():
    state = json.loads(state_path.read_text())
else:
    state = {'chains': {}}

# Strip optional -w [seconds] wait flag
cleaned = []
i = 0
while i < len(args):
    if args[i] == '-w':
        i += 1
        if i < len(args) and args[i].isdigit():
            i += 1
        continue
    cleaned.append(args[i])
    i += 1

if not cleaned:
    sys.exit(2)

op = cleaned[0]
chain = cleaned[1]
rest = cleaned[2:]

if op == '-N':
    if chain in state['chains']:
        print(f'iptables: Chain already exists.', file=sys.stderr)
        sys.exit(1)
    state['chains'][chain] = []
    state_path.write_text(json.dumps(state))
    sys.exit(0)

if op == '-L':
    if chain not in state['chains']:
        print(f'iptables: No chain/target/match by that name.', file=sys.stderr)
        sys.exit(1)
    sys.exit(0)

if op == '-S':
    if chain not in state['chains']:
        print(f'iptables: No chain/target/match by that name.', file=sys.stderr)
        sys.exit(1)
    print(f'-N {chain}')
    for rule in state['chains'][chain]:
        # Match real Linux iptables -S canonicalization.
        formatted = []
        idx = 0
        while idx < len(rule):
            tok = rule[idx]
            if tok == '--ctstate' and idx + 1 < len(rule) and rule[idx + 1] == 'ESTABLISHED,RELATED':
                formatted.extend(['--ctstate', 'RELATED,ESTABLISHED'])
                idx += 2
                continue
            formatted.append(tok)
            if tok == 'REJECT' and (idx + 1 >= len(rule) or rule[idx + 1] != '--reject-with'):
                formatted.extend(['--reject-with', 'icmp-port-unreachable'])
            idx += 1
        print(f'-A {chain} ' + ' '.join(formatted))
    sys.exit(0)

if op == '-C':
    if chain not in state['chains']:
        sys.exit(1)
    sys.exit(0 if rest in state['chains'][chain] else 1)

if op == '-I':
    if chain not in state['chains']:
        sys.exit(1)
    if rest and rest[0].isdigit():
        pos = int(rest[0]) - 1
        rule = rest[1:]
    else:
        pos = 0
        rule = rest
    if pos < 0 or pos > len(state['chains'][chain]):
        print('iptables: Index of insertion too big.', file=sys.stderr)
        sys.exit(1)
    state['chains'][chain].insert(pos, rule)
    state_path.write_text(json.dumps(state))
    sys.exit(0)

if op == '-D':
    if chain not in state['chains']:
        sys.exit(1)
    if len(rest) == 1 and rest[0].isdigit():
        pos = int(rest[0]) - 1
        if pos < 0 or pos >= len(state['chains'][chain]):
            print('iptables: Index of deletion too big.', file=sys.stderr)
            sys.exit(1)
        state['chains'][chain].pop(pos)
        state_path.write_text(json.dumps(state))
        sys.exit(0)
    if rest not in state['chains'][chain]:
        print('iptables: Bad rule (does a matching rule exist in that chain?).', file=sys.stderr)
        sys.exit(1)
    state['chains'][chain].remove(rest)
    state_path.write_text(json.dumps(state))
    sys.exit(0)

if op == '-A':
    if chain not in state['chains']:
        sys.exit(1)
    state['chains'][chain].append(rest)
    state_path.write_text(json.dumps(state))
    sys.exit(0)

print(f'unsupported mock iptables op: {cleaned}', file=sys.stderr)
sys.exit(2)
'''

EXPECTED_DOCKER_USER_RULES = [
    ['-m', 'conntrack', '--ctstate', 'ESTABLISHED,RELATED', '-j', 'RETURN'],
    ['-d', '169.254.0.0/16', '-j', 'REJECT'],
    ['-o', 'docker0', '-j', 'RETURN'],
    ['-o', 'br-+', '-j', 'RETURN'],
    ['-d', '10.0.0.0/8', '-j', 'REJECT'],
    ['-d', '172.16.0.0/12', '-j', 'REJECT'],
    ['-d', '192.168.0.0/16', '-j', 'REJECT'],
    ['-d', '100.64.0.0/10', '-j', 'REJECT'],
    ['-d', '34.118.224.0/20', '-j', 'REJECT'],
    ['-j', 'RETURN'],
]


def evaluate_docker_user(rules, dst_ip, out_iface, ctstate='NEW'):
    ip = ipaddress.IPv4Address(dst_ip)
    for rule in rules:
        matched = True
        idx = 0
        target = None
        while idx < len(rule):
            token = rule[idx]
            if token == '-m':
                idx += 2
                continue
            if token == '--ctstate':
                states = set(rule[idx + 1].split(','))
                if ctstate not in states:
                    matched = False
                    break
                idx += 2
                continue
            if token == '-d':
                if ip not in ipaddress.IPv4Network(rule[idx + 1], strict=False):
                    matched = False
                    break
                idx += 2
                continue
            if token == '-o':
                pattern = rule[idx + 1]
                if pattern.endswith('+'):
                    if not out_iface.startswith(pattern[:-1]):
                        matched = False
                        break
                elif out_iface != pattern:
                    matched = False
                    break
                idx += 2
                continue
            if token == '-j':
                target = rule[idx + 1]
                idx += 2
                continue
            raise AssertionError(f'unhandled token {token} in {rule}')
        if matched and target is not None:
            return target
    return 'RETURN'


class FirewallTests(unittest.TestCase):
    def setup_mocks(self, root, *, curl_script='#!/bin/bash\nexit 22\n', ufw_script=None, initial_chains=None):
        ufw = root / 'ufw'
        ufw.write_text(ufw_script or '#!/bin/bash\nprintf "%s\\n" "$*" >> "$RECORD"\n')
        ufw.chmod(0o755)
        curl = root / 'curl'
        curl.write_text(curl_script)
        curl.chmod(0o755)
        iptables = root / 'iptables'
        iptables.write_text(MOCK_IPTABLES)
        iptables.chmod(0o755)
        state = root / 'iptables-state.json'
        if initial_chains is not None:
            state.write_text(json.dumps({'chains': initial_chains}))
        return {
            **os.environ,
            'PATH': f'{root}:{os.environ["PATH"]}',
            'RECORD': str(root / 'calls'),
            'IPTABLES_STATE': str(state),
            'IPTABLES_CALLS': str(root / 'iptables-calls.jsonl'),
        }

    def read_docker_user(self, root):
        state = json.loads((root / 'iptables-state.json').read_text())
        return state['chains']['DOCKER-USER']

    def read_iptables_calls(self, root):
        path = root / 'iptables-calls.jsonl'
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def test_enforces_default_deny_allows_gateway_ports_from_metadata_cidr_and_enables_ufw(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env = self.setup_mocks(
                root,
                curl_script='#!/bin/bash\nprintf "10.200.0.0/16"\n',
                initial_chains={'DOCKER-USER': [['-j', 'RETURN']]},
            )
            result = subprocess.run(['bash', str(RUN)], env=env, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(
                (root / 'calls').read_text().splitlines(),
                [
                    'status verbose',
                    'default deny incoming',
                    *[f'allow proto tcp from 10.200.0.0/16 to any port {port}' for port in (3001, 3003, 30873)],
                    '--force enable',
                ],
            )
            self.assertEqual(self.read_docker_user(root), EXPECTED_DOCKER_USER_RULES)

    def test_falls_back_to_default_cidr_only_when_metadata_is_unset(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env = self.setup_mocks(root, initial_chains={'DOCKER-USER': [['-j', 'RETURN']]})
            result = subprocess.run(['bash', str(RUN)], env=env, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(
                (root / 'calls').read_text().splitlines(),
                [
                    'status verbose',
                    'default deny incoming',
                    *[f'allow proto tcp from 10.117.0.0/17 to any port {port}' for port in (3001, 3003, 30873)],
                    '--force enable',
                ],
            )
            self.assertEqual(self.read_docker_user(root), EXPECTED_DOCKER_USER_RULES)

    def test_repeated_boot_skips_ufw_reload_only_for_matching_live_rules(self):
        status = """Status: active
Default: deny (incoming), allow (outgoing), deny (routed)
3001/tcp     ALLOW IN    10.117.0.0/17
3003/tcp     ALLOW IN    10.117.0.0/17
30873/tcp    ALLOW IN    10.117.0.0/17
"""
        for label, output in [
            ('ready', status),
            ('inactive', status.replace('Status: active', 'Status: inactive')),
            ('wrong-default', status.replace('deny (incoming)', 'allow (incoming)')),
            ('wrong-cidr', status.replace('10.117', '10.118')),
            ('missing-port', status.replace('30873/tcp', '30873/udp')),
            ('unrecognized', ''),
        ]:
            with self.subTest(label=label), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                script = '#!/bin/bash\necho "$*" >> "$RECORD"\nif [[ "$*" == "status verbose" ]]; then echo "$STATUS"; fi\n'
                env = self.setup_mocks(root, ufw_script=script, initial_chains={})
                result = subprocess.run(['bash', str(RUN)], env={**env, 'STATUS': output}, capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                calls = (root / 'calls').read_text().splitlines()
                if label == 'ready':
                    self.assertEqual(calls, ['status verbose'])
                else:
                    self.assertIn('--force enable', calls)
                self.assertEqual(self.read_docker_user(root), EXPECTED_DOCKER_USER_RULES)

    def test_rejects_invalid_cluster_pod_cidr(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env = self.setup_mocks(root, ufw_script='#!/bin/bash\nexit 0\n')
            for bad in ('any; rm -rf /', '999.0.0.1/24', '999.999.999.999/32', '256.0.0.1/16', '0.0.0.0/0', '10.0.0.0/7', '10.0.0.1/33'):
                with self.subTest(cidr=bad):
                    result = subprocess.run(
                        ['bash', str(RUN)],
                        env={**env, 'OCTO_CLUSTER_POD_CIDR': bad},
                        capture_output=True,
                        text=True,
                    )
                    self.assertNotEqual(result.returncode, 0, f'expected failure for {bad}')

    def test_stops_when_firewall_rule_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env = self.setup_mocks(root, ufw_script='#!/bin/bash\nexit 23\n')
            result = subprocess.run(['bash', str(RUN)], env=env, capture_output=True, text=True)
            self.assertEqual(result.returncode, 23, result.stderr)

    def test_creates_docker_user_chain_when_absent_and_is_idempotent_on_rerun(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env = self.setup_mocks(root, initial_chains={})
            first = subprocess.run(['bash', str(RUN)], env=env, capture_output=True, text=True)
            self.assertEqual(first.returncode, 0, first.stderr)
            self.assertEqual(self.read_docker_user(root), EXPECTED_DOCKER_USER_RULES)

            (root / 'iptables-calls.jsonl').unlink()
            second = subprocess.run(['bash', str(RUN)], env=env, capture_output=True, text=True)
            self.assertEqual(second.returncode, 0, second.stderr)
            self.assertEqual(self.read_docker_user(root), EXPECTED_DOCKER_USER_RULES)
            rerun_calls = self.read_iptables_calls(root)
            self.assertFalse(any(op in call for call in rerun_calls for op in ('-I', '-A', '-D')), rerun_calls)

    def test_repairs_out_of_order_and_premature_return_rules_while_preserving_custom_rules(self):
        cases = [
            (
                'bridge-return-before-metadata-deny',
                [
                    ['-o', 'docker0', '-j', 'RETURN'],
                    ['-d', '169.254.0.0/16', '-j', 'REJECT'],
                    ['-j', 'RETURN'],
                ],
                EXPECTED_DOCKER_USER_RULES,
            ),
            (
                'premature-return-and-reversed-rules',
                [
                    ['-j', 'RETURN'],
                    ['-d', '34.118.224.0/20', '-j', 'REJECT'],
                    ['-d', '10.0.0.0/8', '-j', 'REJECT'],
                    ['-o', 'br-+', '-j', 'RETURN'],
                    ['-d', '169.254.0.0/16', '-j', 'REJECT'],
                    ['-m', 'conntrack', '--ctstate', 'ESTABLISHED,RELATED', '-j', 'RETURN'],
                ],
                EXPECTED_DOCKER_USER_RULES,
            ),
            (
                'preserves-custom-admin-rule-after-managed-prefix',
                [
                    ['-j', 'RETURN'],
                    ['-d', '169.254.0.0/16', '-j', 'REJECT'],
                    ['-s', '203.0.113.5/32', '-j', 'DROP'],
                ],
                [*EXPECTED_DOCKER_USER_RULES[:-1], ['-s', '203.0.113.5/32', '-j', 'DROP'], ['-j', 'RETURN']],
            ),
        ]
        for label, initial, expected in cases:
            with self.subTest(label=label), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                env = self.setup_mocks(root, initial_chains={'DOCKER-USER': initial})
                first = subprocess.run(['bash', str(RUN)], env=env, capture_output=True, text=True)
                self.assertEqual(first.returncode, 0, first.stderr)
                self.assertEqual(self.read_docker_user(root), expected)

                (root / 'iptables-calls.jsonl').unlink()
                second = subprocess.run(['bash', str(RUN)], env=env, capture_output=True, text=True)
                self.assertEqual(second.returncode, 0, second.stderr)
                self.assertEqual(self.read_docker_user(root), expected)
                rerun_calls = self.read_iptables_calls(root)
                self.assertFalse(any(op in call for call in rerun_calls for op in ('-I', '-A', '-D')), rerun_calls)

    def test_restores_deleted_metadata_rule_in_exact_precedence_order(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            partial = [rule for rule in EXPECTED_DOCKER_USER_RULES if rule != ['-d', '169.254.0.0/16', '-j', 'REJECT']]
            env = self.setup_mocks(root, initial_chains={'DOCKER-USER': partial})
            result = subprocess.run(['bash', str(RUN)], env=env, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(self.read_docker_user(root), EXPECTED_DOCKER_USER_RULES)

    def test_stops_when_iptables_fails(self):
        for fail_op in ('-S', '-I'):
            with self.subTest(fail_op=fail_op), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                env = self.setup_mocks(root, initial_chains={'DOCKER-USER': [['-j', 'RETURN']]})
                env['IPTABLES_FAIL_ON'] = fail_op
                env['IPTABLES_FAIL_CODE'] = '27'
                result = subprocess.run(['bash', str(RUN)], env=env, capture_output=True, text=True)
                self.assertEqual(result.returncode, 27, result.stderr)

    def test_docker_user_blocks_metadata_private_cgnat_gke_while_preserving_bridge_and_return_traffic(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env = self.setup_mocks(root, initial_chains={'DOCKER-USER': [['-j', 'RETURN']]})
            result = subprocess.run(['bash', str(RUN)], env=env, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            rules = self.read_docker_user(root)

            # Denied destinations from container egress (including GCE metadata even on bridge output)
            for dst_ip, out_iface in [
                ('169.254.169.254', 'ens4'),
                ('169.254.0.1', 'ens4'),
                ('169.254.169.254', 'docker0'),
                ('169.254.169.254', 'br-1234567890ab'),
                ('10.0.0.1', 'ens4'),
                ('10.117.0.5', 'ens4'),
                ('172.16.0.10', 'ens4'),
                ('172.31.255.254', 'ens4'),
                ('192.168.1.1', 'ens4'),
                ('100.64.0.10', 'ens4'),
                ('100.127.255.254', 'ens4'),
                ('34.118.224.1', 'ens4'),
                ('34.118.239.254', 'ens4'),
            ]:
                with self.subTest(blocked=(dst_ip, out_iface)):
                    self.assertEqual(evaluate_docker_user(rules, dst_ip, out_iface, ctstate='NEW'), 'REJECT')

            # Allowed traffic: ESTABLISHED/RELATED return traffic, Docker bridge container-to-container, and public egress
            for dst_ip, out_iface, ctstate in [
                ('172.17.0.2', 'docker0', 'ESTABLISHED'),
                ('172.18.0.5', 'br-abcdef012345', 'RELATED'),
                ('172.17.0.3', 'docker0', 'NEW'),
                ('172.20.0.4', 'br-abcdef012345', 'NEW'),
                ('10.200.0.5', 'br-openshell0', 'NEW'),
                ('1.1.1.1', 'ens4', 'NEW'),
                ('140.82.121.6', 'ens4', 'NEW'),
                ('34.118.240.1', 'ens4', 'NEW'),
            ]:
                with self.subTest(allowed=(dst_ip, out_iface, ctstate)):
                    self.assertEqual(evaluate_docker_user(rules, dst_ip, out_iface, ctstate=ctstate), 'RETURN')


if __name__ == '__main__':
    unittest.main()
