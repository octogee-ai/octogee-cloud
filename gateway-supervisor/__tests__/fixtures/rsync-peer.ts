// Linux-only peer for the Go transfer contract tests. Exercise the bundled
// provisioner's real TLS endpoint, daemon launch and source argument builder.
import { execFileSync } from "node:child_process";
import { writeFile } from "node:fs/promises";
import path from "node:path";
import { once } from "node:events";
import { reserveLoopbackPort, rsyncTlsConnectProgram } from "../../lib/migration-rsync-tls.js";
import { sourceTransferRsyncArgs } from "../../lib/source-transfer-rsync.js";
import { startRsyncTransport, stopRsyncDaemon, writeRsyncDaemonConfig } from "../../lib/fleet-http-migration/rsync-transport.js";

async function run() {
  const [, , operation, tmpDir, root, port] = process.argv;
  const host = "127.0.0.1";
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
