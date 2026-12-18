// Mounted alongside the target image's supervisor. Exercise its implementation, not the checkout.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { generateKeyPairSync } from 'node:crypto';
import { writeFile } from 'node:fs/promises';
import { setTimeout as delay } from 'node:timers/promises';
import { SIGNATURE_HEADER } from '@octogee/shared/types/fleet-controller';
import { gatewayScopedJobId, signFleetRequest } from '@octogee/core/fleet-signature';

const [nativeSourceSha] = process.argv.slice(2);
assert.match(nativeSourceSha, /^[a-f0-9]{40}$/);
const { POD_UID: podUid, OPENCLAW_DIR: stateDir } = process.env;
assert.ok(podUid && stateDir);
const gatewayId = 'shared-bridge-probe';
const uid = 'synthetic-user';
const slug = 'alice';
const migrationId = 'bridge-probe';
const port = 13003;
const key = generateKeyPairSync('ed25519', {
  publicKeyEncoding: { type: 'spki', format: 'pem' }, privateKeyEncoding: { type: 'pkcs8', format: 'pem' },
});
await writeFile(stateDir + '/openclaw.json', JSON.stringify({
  agents: { entries: { [`octogee-${slug}-coach`]: { workspace: `${stateDir}/customers/${slug}` } } },
}) + '\n', { flag: 'wx' });

const child = spawn('/usr/local/bin/octogee-supervisor', ['provisioner'], {
  env: {
    ...process.env,
    GATEWAY_ID: gatewayId,
    GATEWAY_CLASS: 'shared',
    FLEET_CONTROLLER_PORT: String(port),
    FLEET_CONTROLLER_PUBLIC_KEY: key.publicKey,
    BUILD_SHA: nativeSourceSha,
  },
  stdio: 'inherit',
});

async function probe(scope, signed = true) {
  const raw = JSON.stringify({ gatewayId, uid, slug, migrationId, ...scope });
  const headers = { 'content-type': 'application/json' };
  if (signed) headers[SIGNATURE_HEADER] = signFleetRequest(key.privateKey,
    gatewayScopedJobId('durable-rebuild-preflight/' + migrationId, gatewayId), raw);
  const response = await fetch(`http://127.0.0.1:${port}/durable-rebuild-preflight/${gatewayId}`, {
    method: 'POST', headers, body: raw, signal: AbortSignal.timeout(10_000),
  });
  return { status: response.status, body: await response.json() };
}

async function waitReady() {
  for (let i = 0; i < 60; i++) {
    if (child.exitCode !== null) throw new Error(`supervisor exited prematurely: ${child.exitCode}`);
    try {
      const { status } = await probe({ sharedSource: { sourcePodUid: podUid, sourceOpenClawSourceSha: nativeSourceSha } }, false);
      if (status === 401) return;
    } catch {}
    await delay(100);
  }
  throw new Error('supervisor provisioner did not become ready');
}

try {
  await waitReady();
  const source = { sharedSource: { sourcePodUid: podUid, sourceOpenClawSourceSha: nativeSourceSha } };
  assert.equal((await probe(source, false)).status, 401);
  assert.deepEqual(await probe(source), {
    status: 200, body: { sourcePodUid: podUid, sourceOpenClawSourceSha: nativeSourceSha, durableExclusionReceipts: true },
  });
  assert.equal((await probe({ sharedSource: { ...source.sharedSource, sourcePodUid: 'replacement-pod' } })).status, 409);
  const target = { sharedEligibility: { targetPodUid: podUid }, targetOpenClawSourceSha: nativeSourceSha };
  assert.equal((await probe(target)).status, 409);
  await writeFile(stateDir + '/openclaw.json', '{"agents":{"entries":{}}}\n');
  assert.deepEqual(await probe(target), {
    status: 200, body: { targetPodUid: podUid, targetOpenClawSourceSha: nativeSourceSha, eligible: true },
  });
  assert.equal((await probe(source)).status, 409);
  process.stdout.write('Cold supervisor proved signed exact-pod source and target capability\n');
} finally {
  child.kill('SIGTERM');
}
