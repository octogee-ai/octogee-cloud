import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createStartupReadinessHandler, probeSurgeReadiness } from "../lib/fleet-provisioner.js";
import { createSurgeOpenClawProcessGate } from "../lib/surge-openclaw-process-gate.js";
import { createSurgeReadinessGate, isProjectedTokenFresh, parseJwtExpiryMs } from "../lib/surge-readiness.js";

const roots: string[] = [];

afterEach(() => {
  for (const root of roots.splice(0)) fs.rmSync(root, { recursive: true, force: true });
});

describe("surge readiness gate", () => {
  it("starts closed, opens durably, and is idempotent", async () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-surge-ready-"));
    roots.push(root);
    const gate = createSurgeReadinessGate(root);

    await expect(gate.released()).resolves.toBe(false);
    await Promise.all([
      gate.release({ targetPodUid: "pod-123" }),
      gate.release({ targetPodUid: "pod-123" }),
    ]);

    await expect(createSurgeReadinessGate(root).released()).resolves.toBe(true);
    expect(JSON.parse(fs.readFileSync(path.join(root, ".surge-handoff-ready.json"), "utf8")))
      .toEqual({ targetPodUid: "pod-123" });
  });

  it("does not trust a readiness marker written by another pod", async () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-surge-ready-"));
    roots.push(root);
    await fs.promises.writeFile(
      path.join(root, ".surge-handoff-ready.json"),
      JSON.stringify({ targetPodUid: "pod-old" }),
    );

    await expect(createSurgeReadinessGate(root, "pod-new").released()).resolves.toBe(false);
    await expect(createSurgeReadinessGate(root, "pod-old").released()).resolves.toBe(true);
  });

  it("keeps a new VM activation held when its home contains an earlier gateway's readiness", async () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-surge-ready-"));
    roots.push(root);
    const previous = "octogee-gateway-previous-vm-4242";
    const next = "octogee-gateway-next-vm-4242";
    const gate = createSurgeOpenClawProcessGate(root);
    await createSurgeReadinessGate(root, previous).release({ targetPodUid: previous });
    await gate.ensure({ podUid: previous, readinessReleased: true });
    const readiness = createSurgeReadinessGate(root, next);
    expect(await readiness.released()).toBe(false);
    await gate.ensure({ podUid: next, readinessReleased: await readiness.released() });
    await expect(gate.hydrateTarget({ podUid: next, targetPodUid: next, slug: "builder", migrationId: "new-activation" }))
      .resolves.toMatchObject({ role: "target", mode: "held" });
  });
});

function makeJwt(payload: Record<string, unknown>): string {
  const header = Buffer.from(JSON.stringify({ alg: "RS256", typ: "JWT" })).toString("base64url");
  const body = Buffer.from(JSON.stringify(payload)).toString("base64url");
  return `${header}.${body}.sig`;
}

describe("projected token freshness readiness gate", () => {
  it("parses JWT exp and rejects missing, malformed, expired, and near-expiry tokens", async () => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-token-fresh-"));
    roots.push(root);
    const tokenPath = path.join(root, "token");
    const nowMs = 1_700_000_000_000;

    expect(parseJwtExpiryMs(makeJwt({ exp: 1_700_000_600 }))).toBe(1_700_000_600_000);
    expect(parseJwtExpiryMs("not-a-jwt")).toBeNull();

    await expect(isProjectedTokenFresh(tokenPath, nowMs)).resolves.toBe(false);

    fs.writeFileSync(tokenPath, makeJwt({ exp: Math.floor(nowMs / 1000) + 120 }));
    await expect(isProjectedTokenFresh(tokenPath, nowMs)).resolves.toBe(true);

    fs.writeFileSync(tokenPath, makeJwt({ exp: Math.floor(nowMs / 1000) + 15 }));
    await expect(isProjectedTokenFresh(tokenPath, nowMs)).resolves.toBe(false);

    fs.writeFileSync(tokenPath, makeJwt({ exp: Math.floor(nowMs / 1000) - 60 }));
    await expect(isProjectedTokenFresh(tokenPath, nowMs)).resolves.toBe(false);

    fs.writeFileSync(tokenPath, "corrupt");
    await expect(isProjectedTokenFresh(tokenPath, nowMs)).resolves.toBe(false);
  });

  it("holds /surge-ready and /startup-ready closed while the projected token is stale", async () => {
    const stale = await probeSurgeReadiness({
      runtimeStatus: "ready",
      handoffReleased: true,
      probeHealthz: async () => true,
      projectedTokenFresh: false,
    });
    expect(stale.ready).toBe(false);
    expect(stale.projectedTokenFresh).toBe(false);

    const fresh = await probeSurgeReadiness({
      runtimeStatus: "ready",
      handoffReleased: true,
      probeHealthz: async () => true,
      projectedTokenFresh: true,
    });
    expect(fresh.ready).toBe(true);
    expect(fresh.projectedTokenFresh).toBe(true);

    let tokenFresh = false;
    const handler = createStartupReadinessHandler({
      readiness: {
        runtime: { status: "starting", activeProvisioning: 0 } as never,
        probeHealthz: async () => false,
        brokerProfilesSettled: () => true,
        dashboardBridgeReady: () => true,
        projectedTokenFresh: async () => tokenFresh,
      },
      prelaunchState: async () => "held",
      log: vi.fn(),
    });

    const send = () => {
      const result: { status?: number; body?: unknown } = {};
      const res = {
        status(code: number) {
          result.status = code;
          return res;
        },
        json(body: unknown) {
          result.body = body;
          return res;
        },
      };
      return { res, result };
    };

    const first = send();
    await handler({} as never, first.res as never, vi.fn());
    expect(first.result.status).toBe(503);
    expect(first.result.body).toMatchObject({ ready: false, projectedTokenFresh: false, prelaunchState: "held" });

    tokenFresh = true;
    const second = send();
    await handler({} as never, second.res as never, vi.fn());
    expect(second.result.status).toBe(200);
    expect(second.result.body).toMatchObject({ ready: true, projectedTokenFresh: true, prelaunchState: "held" });
  });
});
