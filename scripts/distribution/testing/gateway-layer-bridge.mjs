// Mounted alongside the target image's supervisor. Exercise its implementation, not the checkout.
import assert from 'node:assert/strict';
import { generateKeyPairSync } from 'node:crypto';
import { once } from 'node:events';
import { writeFile } from 'node:fs/promises';
import express from 'express';
import { SIGNATURE_HEADER } from '@octogee/shared/types/fleet-controller';
import { registerMigrationRoutes } from './lib/fleet-http-migration/index.ts';
import { gatewayScopedJobId, signFleetRequest } from './lib/fleet-signature.ts';

const [nativeSourceSha] = process.argv.slice(2);
assert.match(nativeSourceSha, /^[a-f0-9]{40}$/);
const { POD_UID: podUid, OPENCLAW_DIR: stateDir } = process.env;
assert.ok(podUid && stateDir);
await writeFile(stateDir + '/openclaw.json', '{"agents":{"entries":{}}}\n', { flag: 'wx' });
const gatewayId = 'shared-bridge-probe';
const uid = 'synthetic-user';
const slug = 'alice';
const migrationId = 'bridge-probe';
const key = generateKeyPairSync('ed25519', {
  publicKeyEncoding: { type: 'spki', format: 'pem' }, privateKeyEncoding: { type: 'pkcs8', format: 'pem' },
});
const app = express();
app.use(express.json({ verify: (req, _res, raw) => { req.rawBody = raw.toString(); } }));
let mounted = [slug];
registerMigrationRoutes(app, {
  gatewayId, publicKey: key.publicKey, getMountedUsers: () => mounted, log: () => {},
  adapter: { isIsolatedGateway: () => false, removeImportedUserBySlug: async () => assert.fail('Preflight attempted to remove a tenant') },
}, {});
const server = app.listen(0, '127.0.0.1');
await once(server, 'listening');

async function probe(scope, signed = true) {
  const raw = JSON.stringify({ gatewayId, uid, slug, migrationId, ...scope });
  const headers = { 'content-type': 'application/json' };
  if (signed) headers[SIGNATURE_HEADER] = signFleetRequest(key.privateKey,
    gatewayScopedJobId('durable-rebuild-preflight/' + migrationId, gatewayId), raw);
  const response = await fetch(`http://127.0.0.1:${server.address().port}/durable-rebuild-preflight/${gatewayId}`, {
    method: 'POST', headers, body: raw, signal: AbortSignal.timeout(10_000),
  });
  return { status: response.status, body: await response.json() };
}

try {
  const source = { sharedSource: { sourcePodUid: podUid, sourceOpenClawSourceSha: nativeSourceSha } };
  assert.equal((await probe(source, false)).status, 401);
  assert.deepEqual(await probe(source), {
    status: 200, body: { sourcePodUid: podUid, sourceOpenClawSourceSha: nativeSourceSha, durableExclusionReceipts: true },
  });
  assert.equal((await probe({ sharedSource: { ...source.sharedSource, sourcePodUid: 'replacement-pod' } })).status, 409);
  const target = { sharedEligibility: { targetPodUid: podUid }, targetOpenClawSourceSha: nativeSourceSha };
  assert.equal((await probe(target)).status, 409);
  mounted = [];
  assert.deepEqual(await probe(target), {
    status: 200, body: { targetPodUid: podUid, targetOpenClawSourceSha: nativeSourceSha, eligible: true },
  });
  assert.equal((await probe(source)).status, 409);
  process.stdout.write('Cold supervisor proved signed exact-pod source and target capability\n');
} finally {
  server.close();
}
