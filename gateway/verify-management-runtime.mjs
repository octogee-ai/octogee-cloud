// Match the package root used by Fleet's in-pod recovery/management.cjs.
// Load the driver dependencies without opening a connection or reading config.
import assert from "node:assert/strict";
import { createRequire } from "node:module";

const localRequire = createRequire(process.argv[2] ?? "/octogee/scripts/package.json");
assert.equal(typeof localRequire("ws").WebSocket, "function", "missing ws.WebSocket");

const shared = async (name) => import(localRequire.resolve("@octogee/shared/types/" + name));
const wire = await shared("openclaw-wire-core");
const proxy = await shared("openclaw-proxy-identity");
const device = await shared("device-identity");
const protocol = await shared("openclaw-wire");
for (const [module, methods] of [
  [wire, ["startConnectChallengeTracker", "waitForWsOpen", "sendWsRequest"]],
  [proxy, ["isPerUserControlIdentity", "openClawProxyIdentityHeaders", "openClawProxyOrigin"]],
  [device, ["signConnectDevice"]],
]) {
  for (const name of methods) assert.equal(typeof module[name], "function", "missing " + name);
}
assert.ok(Number.isInteger(protocol.OPENCLAW_PROTOCOL_VERSION), "missing OpenClaw protocol version");
console.log("Fleet management dependencies loaded");
