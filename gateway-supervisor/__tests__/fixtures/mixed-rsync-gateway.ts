// Run the bundled migration handlers with a synthetic single-tenant broker,
// a local workspace and no OpenClaw process. Transport, signature verification,
// staging, activation manifests and anchor installation are the real adapters.
import express from "express";
import { once } from "node:events";
import { existsSync, writeFileSync } from "node:fs";
import path from "node:path";
import { reserveLoopbackPort } from "../../lib/migration-rsync-tls.js";
import { createPushRsyncStateHandler } from "../../lib/fleet-http-migration/source-export.js";
import {
  createAbortRsyncImportHandler, createFinishRsyncImportHandler, createPrepareRsyncImportHandler,
} from "../../lib/fleet-http-migration/target-import.js";
import { rsyncImportSessions, stopRsyncSession } from "../../lib/fleet-http-migration/import-sessions.js";
import type { MigrationHandlerDeps } from "../../lib/fleet-http-migration/shared.js";
import { exportActivationManifestWithSecret } from "../../lib/migration-activation-secrets.js";

export async function runGateway(root: string, gatewayId: string) {
  const pub = process.env.FIXTURE_PUBLIC_KEY;
  if (!pub || !["src", "dst"].includes(gatewayId) || !root || root !== process.env.OPENCLAW_DIR) throw Error("missing gateway fixture");
  const podUid = "pod-" + gatewayId;
  const anchors = JSON.parse(process.env.FIXTURE_ANCHORS!);
  const agent = "octogee-alice-coach";
  const custody = { migrationId: "mig-test", uid: "u1", gatewayId, podUid };
  const proof = (name: string) => writeFileSync(path.join(root, name), "alice", { flag: "wx" });
  const deps: MigrationHandlerDeps = {
    publicKey: pub, gatewayId, migrationRsyncPort: await reserveLoopbackPort(),
    log: () => {},
    liveRosterAgentIds: async () => new Set(),
    upgradeImportedAgents: async ({ assertCurrent }) => { await assertCurrent(); },
    adapter: {
      isIsolatedGateway: () => false,
      prepareImportDir: async () => root,
      prepareKeyImportDir: async () => root,
      sourceAssignedAgentAnchors: async () => anchors,
      sourceMigrationAgentAnchors: async () => anchors,
      sourceMigrationIdentityCustody: async () => ({ ...custody, epoch: 1 }),
      targetMigrationIdentityCustody: async () => ({
        custody, anchors,
        migration: { migrationId: custody.migrationId, sourceGatewayId: "src", sourceEpoch: 1, claimStartedAt: 100 },
      }),
      listExportPaths: async () => ["customers/alice", "customer-keys/alice", "git-metadata/alice", "agents/" + agent]
        .filter(rel => existsSync(path.join(root, rel))).map(rel => ({ cwd: root, path: rel })),
      exportOpenClawActivationManifest: async () => exportActivationManifestWithSecret(path.join(root, "openclaw.json"), root, "alice"),
      releaseAgent: async (slug: string, id: string) => {
        if (slug !== "alice" || id !== agent) throw Error("incorrect release");
        if (gatewayId === "src") writeFileSync(path.join(root, "detached"), "alice\n", { flag: "a" });
      },
      ensureGitHttpAuth: async () => {},
      projectCheckoutScope: () => "workspace-only",
      activateImportedUser: async (_slug: string, options: { beforeRuntimePublish: () => Promise<void> }) => {
        writeFileSync(path.join(root, "customers/alice/IDENTITY.md"), "runtime default");
        await options.beforeRuntimePublish();
        return { appliedFingerprint: "abcdefabcdef0123" };
      },
      onMounted: () => proof("published"),
    } as unknown as MigrationHandlerDeps["adapter"],
  };
  const app = express();
  app.disable("x-powered-by");
  app.use(express.text({ type: "*/*" }));
  app.use((req, _res, next) => { Object.assign(req, { rawBody: req.body }); next(); });
  app.post("/prepare-rsync-import/:gatewayId", createPrepareRsyncImportHandler(deps));
  app.post("/push-rsync-state/:gatewayId", createPushRsyncStateHandler(deps));
  app.post("/finish-rsync-import/:gatewayId", createFinishRsyncImportHandler(deps));
  app.post("/abort-rsync-import/:gatewayId", createAbortRsyncImportHandler(deps));
  const server = app.listen(0, "127.0.0.1");
  await once(server, "listening");
  const address = server.address();
  if (!address || typeof address === "string") throw Error("expected a TCP listener");
  process.stdout.write("READY " + address.port + "\n");
  process.stdin.resume();
  await once(process.stdin, "end");
  server.close();
  await Promise.all([...rsyncImportSessions.values()].map(session => stopRsyncSession(session)));
}
