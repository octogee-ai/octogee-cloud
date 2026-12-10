import * as fs from "node:fs/promises";
import * as os from "node:os";
import * as path from "node:path";
import { createHash } from "node:crypto";
import { describe, expect, it, vi } from "vitest";
import type { FleetBrokerAgentAnchors } from "@octogee/shared/types/fleet-broker";
import { agentStorePath } from "../lib/agent-anchor-record.js";
import { publishAnchor } from "../lib/postgres-anchor-file.js";
import { hasExactFreshRestoreMarker, prepareFreshRuntimeUserAgentAnchors } from "../lib/fresh-runtime-stores.js";

const authority = {
  uid: "uid-alice", slug: "alice", migrationId: "mig-switch", operationId: "switch",
  attemptId: "switch-1", assignmentEpoch: 2, gatewayId: "shared-0", fromGatewayId: "builder",
  claimStartedAt: 1_000, dispatchClaimStartedAt: 1_000, dispatchedAt: 1_010, phase: "dispatched", freshRuntimeStores: true,
} as const;
const agentId = "octogee-alice-coach";
const source = { storeId: "6b7e0f4c-5c0d-4f43-9a55-0b8f1f6f2a10", schema: "octogee_agent_6b7e0f4c5c0d4f43" };

async function fixture() {
  const stateDir = await fs.mkdtemp(path.join(os.tmpdir(), "octogee-fresh-store-test-"));
  const readAgentAnchors = vi.fn(async (): Promise<FleetBrokerAgentAnchors> => ({
    anchors: [], freshRuntimeStoreState: "staging", transcriptSources: [],
    sourceAnchorFingerprints: ["id:" + source.storeId, "schema:" + source.schema].map(value => createHash("sha256").update(value).digest("hex")),
  }));
  const input = {
    stateDir, authority, agentIds: [agentId], isolated: false,
    broker: { readAgentAnchors, reportAgentAnchors: vi.fn() },
  };
  return { stateDir, input, readAgentAnchors, cleanup: () => fs.rm(stateDir, { recursive: true, force: true }) };
}

describe("fresh runtime Native store preparation", () => {
  it.each([true, false])("rejects a legacy broker before publishing stores (isolated=%s)", async isolated => {
    const f = await fixture();
    try {
      f.readAgentAnchors.mockResolvedValueOnce({ ...await f.readAgentAnchors(), transcriptSources: undefined });
      await expect(prepareFreshRuntimeUserAgentAnchors({ ...f.input, isolated })).rejects.toThrow("transcript-aware");
      expect(f.input.broker.reportAgentAnchors).not.toHaveBeenCalled();
    } finally { await f.cleanup(); }
  });

  it("refuses transcript sources outside the active agent roster or frozen inventory", async () => {
    const f = await fixture();
    try {
      const observed = await f.readAgentAnchors();
      for (const invalid of [{ ...source, agentId: "octogee-bob-coach" }, { ...source, agentId, schema: "other" }]) {
        f.readAgentAnchors.mockResolvedValueOnce({ ...observed, transcriptSources: [invalid] });
        await expect(prepareFreshRuntimeUserAgentAnchors(f.input)).rejects.toThrow("Transcript source inventory");
      }
      expect(f.input.broker.reportAgentAnchors).not.toHaveBeenCalled();
    } finally { await f.cleanup(); }
  });

  it("refuses an existing local store before requesting any target anchor authority", async () => {
    const f = await fixture();
    try {
      await publishAnchor(agentStorePath(f.stateDir, agentId), source);
      await expect(prepareFreshRuntimeUserAgentAnchors(f.input)).rejects.toThrow("existing local agent store");
      expect(f.readAgentAnchors).not.toHaveBeenCalled();
    } finally { await f.cleanup(); }
  });

  it("does not mistake a retained rebuild marker for a later same-build transfer", async () => {
    const f = await fixture();
    const scope = { stateDir: f.stateDir, uid: authority.uid, slug: authority.slug,
      migrationId: authority.migrationId, assignmentEpoch: authority.assignmentEpoch };
    try {
      await prepareFreshRuntimeUserAgentAnchors(f.input);
      await expect(hasExactFreshRestoreMarker(scope)).resolves.toBe(true);
      await expect(hasExactFreshRestoreMarker({ ...scope, migrationId: "later-live-handoff" })).resolves.toBe(false);
      await expect(hasExactFreshRestoreMarker({ ...scope, assignmentEpoch: 3 })).resolves.toBe(false);
      await expect(hasExactFreshRestoreMarker({ ...scope, uid: "another-owner" })).resolves.toBe(false);
    } finally { await f.cleanup(); }
  });

  it("refuses to reopen an anchor matching the archived source while retrying a staged restore", async () => {
    const f = await fixture();
    try {
      await prepareFreshRuntimeUserAgentAnchors(f.input);
      await publishAnchor(agentStorePath(f.stateDir, agentId), source);
      await expect(prepareFreshRuntimeUserAgentAnchors(f.input)).rejects.toThrow("source agent store");
      expect(f.input.broker.reportAgentAnchors).not.toHaveBeenCalled();
    } finally { await f.cleanup(); }
  });

  it("refuses bound retry when local anchor files were evicted (local empty while broker reports bound)", async () => {
    const f = await fixture();
    const boundAnchor = {
      agentId,
      storeId: "11111111-2222-4333-8444-555555555555",
      schema: "octogee_agent_50d13ddce8e741fb",
    };
    try {
      await prepareFreshRuntimeUserAgentAnchors(f.input);
      f.readAgentAnchors.mockResolvedValueOnce({
        ...await f.readAgentAnchors(),
        freshRuntimeStoreState: "bound",
        anchors: [boundAnchor],
      });
      await expect(prepareFreshRuntimeUserAgentAnchors(f.input)).rejects.toThrow("Fresh runtime store roster or custody changed");
    } finally { await f.cleanup(); }
  });

  it("accepts bound retry regardless of broker anchor array ordering when local anchors match", async () => {
    const f = await fixture();
    const projectAgent = "octogee-alice-proj-app-coach";
    const boundCoach = {
      agentId,
      storeId: "11111111-2222-4333-8444-555555555555",
      schema: "octogee_agent_1111111122224333",
    };
    const boundProject = {
      agentId: projectAgent,
      storeId: "22222222-3333-4444-8555-666666666666",
      schema: "octogee_agent_2222222233334444",
    };
    try {
      await prepareFreshRuntimeUserAgentAnchors({ ...f.input, agentIds: [agentId, projectAgent] });
      await publishAnchor(agentStorePath(f.stateDir, agentId), boundCoach);
      await publishAnchor(agentStorePath(f.stateDir, projectAgent), boundProject);
      f.readAgentAnchors.mockResolvedValueOnce({
        ...await f.readAgentAnchors(),
        freshRuntimeStoreState: "bound",
        anchors: [boundProject, boundCoach],
      });
      // Passes assertBrokerStoreCustody (reaches PG verification, which fails without live PG instead of custody mismatch).
      await expect(prepareFreshRuntimeUserAgentAnchors({ ...f.input, agentIds: [agentId, projectAgent] }))
        .rejects.not.toThrow("Fresh runtime store roster or custody changed");
    } finally { await f.cleanup(); }
  });
});


describe("same Pod former tenant store eligibility", () => {
  it("retains a tenant's store release refusal for the same pod only", async () => {
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "shared-reentry-"));
    try {
      const { assertSharedFreshRuntimeEligibility, recordReleasedSharedRuntimeTenant } = await import("../lib/fresh-runtime-stores.js");
      await expect(assertSharedFreshRuntimeEligibility(root, "pod-one", "alice")).resolves.toBeUndefined();
      await recordReleasedSharedRuntimeTenant(root, "pod-one", "alice");
      await expect(assertSharedFreshRuntimeEligibility(root, "pod-one", "alice")).rejects.toThrow("released");
      await expect(assertSharedFreshRuntimeEligibility(root, "pod-two", "alice")).resolves.toBeUndefined();
      await expect(assertSharedFreshRuntimeEligibility(root, "pod-one", "bob")).resolves.toBeUndefined();
    } finally {
      await fs.rm(root, { recursive: true, force: true });
    }
  });
});
