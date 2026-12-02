import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { durableScheduleApprovalHash, durableWorkspaceApprovalHash } from "@octogee/core/durable-user-rebuild";
import { createDurableRebuildPreflightVerifier } from "../durable-rebuild-preflight.js";
import type { DurableRebuildPreflightScope } from "../admin-durable-rebuild.js";

const now = 20_000;
const service = "builder-source";
const target = "builder-target";
const configRevision = "a".repeat(40);
const commit = "b".repeat(40);
const uid = "alice-uid";
const slug = "alice";
const agentId = "octogee-alice-coach";
const workspace = { workspace: commit };
const snapshot = {
  version: 1 as const, operationId: "source-checkpoint", agentIds: [agentId],
  jobs: [{ id: "portable", agentId, enabled: true, declarationKey: `octogee:coach-monitor:${agentId}` }, { id: "requester-bound", agentId }],
  scratch: [], retainedJobIds: ["held-at-source"],
};
const scope: DurableRebuildPreflightScope = {
  uid, userSlug: slug, fromGatewayId: service, toGatewayId: target,
  sourceSha: "c".repeat(40), manifestDigest: `sha256:${"d".repeat(64)}`,
  expectedSourceEpoch: 7, sourceInstanceId: "100", targetInstanceId: "101",
  targetRelease: { release: 1, openclawSourceSha: "e".repeat(40), payloadHash: "f".repeat(64) },
};

function fixture(checkpointEpoch = 7) {
  const source = { gatewayId: service, assignmentEpoch: checkpointEpoch, observedAt: now - 100 };
  const store = createDocumentFixtureStore({
    [`users/${uid}`]: {
      username: slug, provisioning: { status: "complete", openclaw: { slug, status: "complete", gatewayId: service } },
      workspaceCheckpoint: { ...source, commits: workspace },
      scheduleCheckpoint: { ...source, snapshot },
    },
    [`glmGateways/${service}`]: {
      docKind: "runtime", gatewayId: service, release: 1, lifecycle: "serving", runtime: "gce-vm",
      vm: { instanceId: "100", status: "RUNNING" },
      heartbeat: { status: "ready", lastHeartbeatAt: now - 100, mountedCustomers: [slug],
        configStatus: { state: "clean", acceptedCommit: configRevision } },
    },
    [`workspaces/${slug}/channels/coach`]: {
      workspaceSlug: slug, projectSlug: null, channelSlug: "coach", kind: "coach-dm",
      mattermost: { channelId: "c".repeat(26) },
    },
  });
  const requestTarget = vi.fn(async () => ({ configRevision, skippedSettings: [] }));
  const verify = createDurableRebuildPreflightVerifier({
    store, privateKey: "fake", resolveGatewayUrl: async () => "http://target", log: vi.fn(), now: () => now, requestTarget,
  });
  return { verify, requestTarget };
}

describe("operator durable rebuild preflight", () => {
  it("checks the target natively, records canonical checkpoint hashes and reports held schedules", async () => {
    const { verify, requestTarget } = fixture();
    const result = await verify(scope);
    expect(requestTarget).toHaveBeenCalledWith(expect.objectContaining({
      gatewayId: target, uid, slug, expectedSystemConfigCommit: configRevision,
      targetOpenClawSourceSha: scope.targetRelease.openclawSourceSha,
      isolatedCandidate: { fromGatewayId: scope.fromGatewayId, sourceAssignmentEpoch: scope.expectedSourceEpoch,
        targetInstanceId: scope.targetInstanceId, targetRelease: scope.targetRelease },
    }));
    expect(result).toMatchObject({
      configRevision,
      workspaceCheckpoint: durableWorkspaceApprovalHash(workspace),
      scheduleCheckpoint: durableScheduleApprovalHash(snapshot),
    });
    expect(result?.heldSchedules.map(entry => entry.id)).toEqual(["held-at-source", "requester-bound"]);
  });

  it("withholds preflight when checkpoint evidence belongs to an earlier assignment", async () => {
    const { verify, requestTarget } = fixture(6);
    expect(await verify(scope)).toBeNull();
    expect(requestTarget).not.toHaveBeenCalled();
  });

  it("withholds preflight when the destination has no signed native proof", async () => {
    const { verify, requestTarget } = fixture();
    requestTarget.mockRejectedValueOnce(new Error("HTTP 404"));
    expect(await verify(scope)).toBeNull();
  });
});
