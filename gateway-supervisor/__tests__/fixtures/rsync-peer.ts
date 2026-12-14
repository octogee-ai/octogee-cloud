// Linux-only peer for the Go transfer contract tests. Exercise the bundled
// provisioner's real TLS endpoint, daemon launch and source argument builder.
import { execFileSync } from "node:child_process";
import { readFile, writeFile } from "node:fs/promises";
import path from "node:path";
import { once } from "node:events";
import { reserveLoopbackPort, rsyncTlsConnectProgram } from "../../lib/migration-rsync-tls.js";
import { sourceTransferRsyncArgs } from "../../lib/source-transfer-rsync.js";
import { startRsyncTransport, stopRsyncDaemon, writeRsyncDaemonConfig } from "../../lib/fleet-http-migration/rsync-transport.js";

async function run() {
  const [, , operation, tmpDir, root, port] = process.argv;
  if (operation === "gateway") {
    const { runGateway } = await import("./mixed-rsync-gateway.js");
    return runGateway(root, tmpDir);
  }
  const host = "127.0.0.1";
  if (operation === "capture-identity" || operation === "restore-identity") {
    const { captureTargetWorkspaceIdentities, restoreTargetWorkspaceIdentities } = await import("../../lib/migration-activation-manifest.js");
    const custody = { migrationId: "mig-test", uid: "u1", gatewayId: "shared-a", podUid: "pod1" };
    const agents = ["octogee-alice-coach", "octogee-alice-proj-app1-coach"];
    const privateWorkspaces = new Set([agents[1]!]);
    const file = path.join(tmpDir, "witness.json");
    if (operation === "capture-identity") {
      const value = await captureTargetWorkspaceIdentities("alice", agents, root, custody, privateWorkspaces);
      await writeFile(file, JSON.stringify(value));
    } else {
      await restoreTargetWorkspaceIdentities(JSON.parse(await readFile(file, "utf8")), "alice", agents, root, {
        custody, privateWorkspaces, assertCurrent: async () => {},
      });
    }
    return;
  }
  if (operation === "patch-manifest") {
    const { readActivationManifest, applyOpenClawActivationManifest } = await import("../../lib/migration-activation-manifest.js");
    const { materializeActivationManifestSecret } = await import("../../lib/migration-activation-secrets.js");
    const { manifest } = await materializeActivationManifestSecret(tmpDir, await readActivationManifest(root, "alice"));
    const current = JSON.parse(await readFile(path.join(tmpDir, "current.json"), "utf8"));
    let patch: unknown;
    const rpc = {
      configGet: async () => ({ hash: "fixture", config: current }),
      configPatch: async (value: unknown) => { patch = value; return {}; },
    } as unknown as Parameters<typeof applyOpenClawActivationManifest>[1]["rpc"];
    const result = await applyOpenClawActivationManifest(manifest, { rpc, gatewayClass: "shared", log: () => {} });
    await writeFile(path.join(tmpDir, "expected.json"), JSON.stringify({ patch, result }));
    return;
  }
  if (operation === "verify-manifest") {
    const { readActivationManifest } = await import("../../lib/migration-activation-manifest.js");
    const value = await readActivationManifest(root, "alice");
    if (value.sourceWorkspaceIdentities?.migrationId !== "mig-test") throw new Error("missing source capture");
    return;
  }
  if (operation === "export-anchor") {
    const { exportAgentStoreSnapshots } = await import("../../lib/agent-store-snapshot.js");
    const id = "octogee-alice-coach";
    const { exportCodexStoreSnapshots } = await import("../../lib/codex-store-snapshot.js");
    await exportCodexStoreSnapshots({ sources: [{ cwd: root, path: "agents/" + id }], exportRoot: tmpDir });
    await exportAgentStoreSnapshots({
      sources: [{ cwd: root, path: "agents/" + id }], exportRoot: tmpDir,
      detachAgents: async (ids) => {
        if (ids.length !== 1 || ids[0] !== id) throw new Error("unexpected fixture roster");
      },
    });
    return;
  }
  if (operation === "prepare-anchor") {
    const { prepareAgentStoreSnapshots } = await import("../../lib/agent-store-snapshot.js");
    const result = await prepareAgentStoreSnapshots({ stageDir: tmpDir, importDir: root, migrationId: "mig-test" });
    const { prepareCodexStoreSnapshots, installCodexStoreSnapshots } = await import("../../lib/codex-store-snapshot.js");
    const prepared = await prepareCodexStoreSnapshots(tmpDir);
    await installCodexStoreSnapshots({ prepared, importDir: root, procRoot: "/proc" });
    if (result.stores.length !== 1 || result.stores[0].agentId !== "octogee-alice-coach") {
      throw new Error("unexpected received fixture roster");
    }
    return;
  }
  if (operation === "send") {
    const passwordFile = path.join(tmpDir, "fixture.pass");
    await writeFile(passwordFile, "fixture\n", { mode: 0o600 });
    const args = sourceTransferRsyncArgs([{ cwd: root, path: "customers/alice" }], passwordFile, "rsync://fixture@127.0.0.1/state/", "final");
    const certificatePath = path.join(tmpDir, "target.crt");
    execFileSync("/usr/bin/rsync", args, { env: { ...process.env, RSYNC_CONNECT_PROG: rsyncTlsConnectProgram({ certificatePath, host, port: Number(port) }) }, timeout: 10000 });
    return;
  }
  const publicPort = await reserveLoopbackPort();
  const { configPath } = await writeRsyncDaemonConfig({ dir: tmpDir, stageDir: root, transferUser: "fixture", transferKey: "fixture" });
  const { child, transport } = await startRsyncTransport({
    deps: {} as Parameters<typeof startRsyncTransport>[0]["deps"], publicPort, tmpDir, configPath, sourcePodIp: host, log: () => {},
  });
  try {
    console.log(JSON.stringify({ port: publicPort, cert: transport.certificatePem }));
    process.stdin.resume();
    await once(process.stdin, "end");
  } finally {
    await transport.close();
    await stopRsyncDaemon(child);
  }
}

run().catch(error => { console.error(error); process.exitCode = 1; });
