import * as fs from "node:fs/promises";
import * as os from "node:os";
import * as path from "node:path";
import { describe, expect, it, vi } from "vitest";
import { createSurgeOpenClawProcessGate } from "../../gateway-supervisor/lib/surge-openclaw-process-gate.js";
import { createHoldSurgeOpenClawHandler } from "../../gateway-supervisor/lib/surge-openclaw-process-http.js";
import { gatewayScopedJobId, signFleetHttpRequest } from "../../gateway-supervisor/lib/fleet-signature.js";
import { FLEET_KEY_PAIR } from "../../gateway-supervisor/__tests__/fixtures/fleet-keys.js";
import { SIGNATURE_HEADER } from "../../shared/types/fleet-controller.js";

const TARGET_POD_UID = "target-uid";
const MIGRATION_ID = "surge-default-target-uid";

function callHoldHandler(
  gate: ReturnType<typeof createSurgeOpenClawProcessGate>,
  body: Record<string, unknown>,
) {
  const processGate = {
    status: async () => (await gate.read())!,
    hydrate: async (r: { migrationId: string; slug: string; targetPodUid: string }) =>
      gate.hydrateTarget({ ...r, podUid: TARGET_POD_UID }),
    hold: async (r: { migrationId: string; slug: string; targetPodUid: string }) =>
      gate.hold({ ...r, podUid: TARGET_POD_UID }),
    resume: async (r: { migrationId: string; slug: string; targetPodUid: string }) =>
      gate.resumeSource({ ...r, podUid: TARGET_POD_UID }),
    unreserve: async (r: { migrationId: string; slug: string; targetPodUid: string }) =>
      gate.unreserveTarget({ ...r, podUid: TARGET_POD_UID }),
    finalizeTargetCancellation: async (r: { migrationId: string; slug: string; targetPodUid: string }) =>
      gate.finalizeTargetCancellation({ ...r, podUid: TARGET_POD_UID }),
  };
  const handler = createHoldSurgeOpenClawHandler({
    publicKey: FLEET_KEY_PAIR.publicKey,
    gatewayId: "default",
    configuredBuilder: () => true,
    processGate,
  });
  const rawBody = JSON.stringify(body);
  const holdPath = "/hold-surge-openclaw/default";
  const signature = signFleetHttpRequest(FLEET_KEY_PAIR.privateKey, {
    method: "POST",
    path: holdPath,
    jobId: gatewayScopedJobId(String(body.migrationId), "default"),
    rawBody,
  });
  let status = 200;
  let result: Record<string, unknown> = {};
  const res = {
    status(code: number) { status = code; return this; },
    json(value: Record<string, unknown>) { result = value; },
  };
  return Promise.resolve(
    handler(
      {
        method: "POST",
        originalUrl: holdPath,
        rawBody,
        params: { gatewayId: "default" },
        header: (name: string) => name.toLowerCase() === SIGNATURE_HEADER.toLowerCase() ? signature : undefined,
      } as never,
      res as never,
      vi.fn(),
    ),
  ).then(() => ({ status, result }));
}

describe("real process-gate terminal target recovery", () => {
  it("preserves terminal target proof after target cancellation and refuses re-holding the released migration", async () => {
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "surge-terminal-target-"));
    try {
      const gate = createSurgeOpenClawProcessGate(root);
      await gate.ensure({ podUid: TARGET_POD_UID, readinessReleased: false });
      const request = { podUid: TARGET_POD_UID, migrationId: MIGRATION_ID, slug: "alice", targetPodUid: TARGET_POD_UID };
      await gate.hold(request);
      await gate.markHeld(request);
      const cancelling = await gate.hold(request);
      expect(cancelling.phase).toBe("cancelling");
      await gate.finalizeTargetCancellation(request);
      expect(await gate.read()).toMatchObject({
        role: "normal",
        mode: "held",
        phase: "held",
        terminalTarget: { migrationId: MIGRATION_ID, slug: "alice", targetPodUid: TARGET_POD_UID },
      });
      await expect(gate.hold(request)).rejects.toThrow("target migration already released");
    } finally {
      await fs.rm(root, { recursive: true, force: true });
    }
  });
});

describe("real target reservation inspection during forward retry", () => {
  it.each([false, true])("preserves the target reservation across retries and supervisor restart (completionStarted=%s)", async (completionStarted) => {
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "surge-inspect-target-"));
    vi.stubEnv("POD_UID", TARGET_POD_UID);
    try {
      let gate = createSurgeOpenClawProcessGate(root);
      const request = { podUid: TARGET_POD_UID, migrationId: MIGRATION_ID, slug: "alice", targetPodUid: TARGET_POD_UID };
      await gate.ensure({ podUid: TARGET_POD_UID, readinessReleased: false });
      await gate.hold(request);
      await gate.markHeld(request);
      if (completionStarted) {
        await gate.claimTargetCompletion(request);
        await gate.reholdTarget(request);
        await gate.markHeld(request);
      }

      for (let attempt = 0; attempt < 2; attempt++) {
        const inspect = await callHoldHandler(gate, {
          migrationId: MIGRATION_ID,
          slug: "alice",
          targetPodUid: TARGET_POD_UID,
          receivingPodUid: TARGET_POD_UID,
          inspectTarget: true,
        });
        expect(inspect.status).toBe(200);
        expect(inspect.result.completionStarted).toBe(completionStarted);
        expect(await gate.read()).toMatchObject({ role: "target", mode: "held", phase: "held", completionStarted });
        gate = createSurgeOpenClawProcessGate(root);
        await gate.ensure({ podUid: TARGET_POD_UID, readinessReleased: false });
      }
    } finally {
      vi.unstubAllEnvs();
      await fs.rm(root, { recursive: true, force: true });
    }
  });
});
