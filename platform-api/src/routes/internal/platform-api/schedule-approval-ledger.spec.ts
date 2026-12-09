import express from "express";
import { describe, expect, it } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { PlatformStateRepositories } from "@octogee/core/platform-state";
import { dispatch } from "../../../__tests__/in-process-http.js";
import type { BoundTenant } from "../../../lib/sa-to-tenant.js";
import { createPlatformStateApiRoutes } from "../platform-state-api.js";
import { computeVmApprovalParamsHash, verifyAndConsumeVmApprovalGrant } from "./schedule-approval-ledger.js";

const OWNER_MM_ID = "o".repeat(26);
const OTHER_MM_ID = "m".repeat(26);
const COACH_CHANNEL_ID = "c".repeat(26);
const OTHER_CHANNEL_ID = "x".repeat(26);
const POD_UID = "12345678-1234-1234-1234-123456789abc";
const NEW_POD_UID = "87654321-1234-1234-1234-123456789abc";
const PRODUCT_ACTOR: BoundTenant = { kind: "platform", actor: "product-api", email: "product-api@octogee.iam" } as BoundTenant;

async function buildStore(overrides: Record<string, Record<string, unknown>> = {}): Promise<PlatformStateRepositories> {
  const store = createDocumentFixtureStore({
    "users/owner-uid": {
      mattermost: { userId: OWNER_MM_ID },
      provisioning: {
        openclaw: {
          gatewayId: "gw-alpha",
          slug: "alex",
          agentIds: ["octogee-alex-coach"],
        },
      },
    },
    "workspaces/alex": {
      id: "alex",
      ownerUid: "owner-uid",
      ownerActive: true,
    },
    "gateways/gw-alpha": {
      gatewayId: "gw-alpha",
      createdAt: 1,
      createdBy: "test",
      updatedAt: 1,
      updatedBy: "test",
      latestRelease: 1,
      desiredStatus: "running",
      desiredRelease: 1,
      liveRelease: 1,
      configSchemaVersion: 1,
      profile: "isolated",
      gatewayClass: "isolated",
      imageProfile: "isolated",
      sizingTier: null,
      gcpProject: null,
      gatewayContainerSecurityContext: null,
      serviceAccountName: null,
      serviceAccount: null,
      builderAccess: { controlUiEnabled: true },
      ownerUid: "owner-uid",
      builderSlug: "alex",
      modelBrokerLimits: null,
      preemption: null,
    },
    "glmGateways/gw-alpha": {
      docKind: "runtime",
      gatewayId: "gw-alpha",
      release: 1,
      lifecycle: "running",
      runtime: "gce-vm",
      vm: { status: "RUNNING", instanceId: "12345" },
    },
    ...overrides,
  });
  await store.workspaces.channels.put({
    scope: { workspaceSlug: "alex", projectSlug: null },
    channelId: "coach-dm",
    kind: "coach-dm",
    mattermostChannelId: COACH_CHANNEL_ID,
    createdBy: "owner-uid",
    createdAt: 1,
    archivedAt: null,
  });
  return store;
}

function appWith(store: PlatformStateRepositories, now: () => number = () => 1_700_000_000_000) {
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    req.boundTenant = PRODUCT_ACTOR;
    next();
  });
  app.use("/internal/platform", createPlatformStateApiRoutes({ store, now }));
  return app;
}

describe("platform schedule and VM approval ledger routes", () => {
  describe("schedule ledger register / verify / revoke", () => {
    const channelJob = {
      gatewayId: "gw-alpha",
      agentId: "octogee-alex-coach",
      ownerUid: "owner-uid",
      accountId: "alex-coach",
      routeKind: "channel" as const,
      routeId: COACH_CHANNEL_ID,
      jobId: "weekday-brief",
    };

    it("fails closed for unregistered jobIds and authorizes after owner registration", async () => {
      const app = appWith(await buildStore());

      const unregistered = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/schedules/verify",
        body: channelJob,
      });
      expect(unregistered.status).toBe(200);
      expect(unregistered.body).toEqual({ authorized: false, reason: "schedule_not_registered" });

      const registered = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/schedules/register",
        body: channelJob,
      });
      expect(registered.status).toBe(200);
      expect(registered.body).toEqual({
        registered: true,
        gatewayId: "gw-alpha",
        agentId: "octogee-alex-coach",
        jobId: "weekday-brief",
        ownerUid: "owner-uid",
      });

      const verified = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/schedules/verify",
        body: channelJob,
      });
      expect(verified.status).toBe(200);
      expect(verified.body).toEqual({
        authorized: true,
        gatewayId: "gw-alpha",
        agentId: "octogee-alex-coach",
        slug: "alex",
        ownerUid: "owner-uid",
        ownerMattermostUserId: OWNER_MM_ID,
        coachChannelId: COACH_CHANNEL_ID,
      });
    });

    it("rejects mismatched route/ledger claims and denies after revocation", async () => {
      const app = appWith(await buildStore());
      await dispatch(app, {
        method: "POST",
        path: "/internal/platform/schedules/register",
        body: channelJob,
      });

      const routeDrift = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/schedules/verify",
        body: { ...channelJob, routeKind: "user", routeId: OWNER_MM_ID },
      });
      expect(routeDrift.status).toBe(200);
      expect(routeDrift.body).toEqual({ authorized: false, reason: "schedule_ledger_mismatch" });

      const revoked = await dispatch(app, {
        method: "DELETE",
        path: "/internal/platform/schedules/gw-alpha/octogee-alex-coach/weekday-brief",
      });
      expect(revoked.status).toBe(204);

      const afterRevoke = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/schedules/verify",
        body: channelJob,
      });
      expect(afterRevoke.status).toBe(200);
      expect(afterRevoke.body).toEqual({ authorized: false, reason: "schedule_not_registered" });
    });

    it("authorizes registered direct owner DM routes and rejects off-route or foreign claims", async () => {
      const app = appWith(await buildStore());
      const dmJob = { ...channelJob, routeKind: "user" as const, routeId: OWNER_MM_ID, jobId: "morning-brief" };
      expect((await dispatch(app, { method: "POST", path: "/internal/platform/schedules/register", body: dmJob })).body)
        .toMatchObject({ registered: true });
      expect((await dispatch(app, { method: "POST", path: "/internal/platform/schedules/verify", body: dmJob })).body)
        .toMatchObject({ authorized: true, ownerUid: "owner-uid" });

      const offRoute = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/schedules/verify",
        body: { ...channelJob, routeId: OTHER_CHANNEL_ID },
      });
      expect(offRoute.body).toEqual({ authorized: false, reason: "route_not_owner_scoped" });

      const wrongGateway = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/schedules/verify",
        body: { ...dmJob, gatewayId: "gw-other" },
      });
      expect(wrongGateway.body).toEqual({ authorized: false, reason: "owner_not_assigned" });

      const nonOwnerLegacy = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/schedules/verify",
        body: {
          gatewayId: "gw-alpha",
          agentId: "octogee-alex-coach",
          ownerUid: "owner-uid",
          accountId: "alex-coach",
          routeKind: "channel",
          routeId: COACH_CHANNEL_ID,
          requesterSenderId: OTHER_MM_ID,
        },
      });
      expect(nonOwnerLegacy.body).toEqual({ authorized: false, reason: "requester_not_owner" });
    });

    it("rejects malformed payloads lacking both jobId and requesterSenderId", async () => {
      const res = await dispatch(appWith(await buildStore()), {
        method: "POST",
        path: "/internal/platform/schedules/verify",
        body: {
          gatewayId: "gw-alpha",
          agentId: "octogee-alex-coach",
          ownerUid: "owner-uid",
          accountId: "alex-coach",
          routeKind: "user",
          routeId: OWNER_MM_ID,
        },
      });
      expect(res.status).toBe(400);
    });
  });

  describe("VM approval reviewer verification and single-use approval grants", () => {
    const basePayload = {
      gatewayId: "gw-alpha",
      agentId: "octogee-alex-coach",
      expectedOwnerUid: "owner-uid",
      expectedComputerInstanceId: "gce-vm:12345",
      expectedAgentAccountId: "alex-coach",
      expectedOwnerMattermostUserId: OWNER_MM_ID,
    };

    it("authorizes the gateway owner by userId or exact Mattermost channel identity", async () => {
      const app = appWith(await buildStore());
      const byUid = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/approvals/verify-vm-reviewer",
        body: { ...basePayload, reviewer: { userId: "owner-uid" } },
      });
      expect(byUid.status).toBe(200);
      expect(byUid.body).toMatchObject({ authorized: true, computerInstanceId: "gce-vm:12345" });

      const byChannel = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/approvals/verify-vm-reviewer",
        body: {
          ...basePayload,
          reviewer: {
            channel: { channel: "mattermost", accountId: "alex-coach", senderId: OWNER_MM_ID },
          },
        },
      });
      expect(byChannel.status).toBe(200);
      expect(byChannel.body).toMatchObject({ authorized: true });
    });

    it("records owner-approved single-use VM grants and rejects replay, expiry, wrong tool, and non-owner reviewers", async () => {
      let currentTime = 1_700_000_000_000;
      const store = await buildStore();
      const app = appWith(store, () => currentTime);

      const nonOwnerRecord = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/approvals/vm",
        body: {
          ...basePayload,
          approvalId: "vm-grant-nonowner",
          toolName: "computer",
          reviewer: { userId: "member-uid" },
        },
      });
      expect(nonOwnerRecord.status).toBe(200);
      expect(nonOwnerRecord.body).toEqual({ recorded: false, reason: "reviewer_not_owner" });

      const recorded = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/approvals/vm",
        body: {
          ...basePayload,
          approvalId: "vm-grant-00000001",
          toolName: "computer",
          ttlMs: 60_000,
          reviewer: { userId: "owner-uid" },
        },
      });
      expect(recorded.status).toBe(201);
      expect(recorded.body).toMatchObject({ recorded: true, approvalId: "vm-grant-00000001" });

      const duplicate = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/approvals/vm",
        body: {
          ...basePayload,
          approvalId: "vm-grant-00000001",
          toolName: "computer",
          ttlMs: 60_000,
          reviewer: { userId: "owner-uid" },
        },
      });
      expect(duplicate.status).toBe(409);
      expect(duplicate.body).toEqual({ recorded: false, reason: "approval_already_exists" });

      const wrongTool = await verifyAndConsumeVmApprovalGrant(store, {
        ...basePayload,
        approvalId: "vm-grant-00000001",
        toolName: "browser",
      }, currentTime);
      expect(wrongTool).toEqual({ authorized: false, reason: "approval_scope_mismatch" });

      const firstUse = await verifyAndConsumeVmApprovalGrant(store, {
        ...basePayload,
        approvalId: "vm-grant-00000001",
        toolName: "computer",
      }, currentTime);
      expect(firstUse).toMatchObject({ authorized: true, computerInstanceId: "gce-vm:12345" });

      const replay = await verifyAndConsumeVmApprovalGrant(store, {
        ...basePayload,
        approvalId: "vm-grant-00000001",
        toolName: "computer",
      }, currentTime);
      expect(replay).toEqual({ authorized: false, reason: "approval_already_used" });

      const tooShort = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/approvals/vm",
        body: {
          ...basePayload,
          approvalId: "short-id",
          toolName: "computer",
          reviewer: { userId: "owner-uid" },
        },
      });
      expect(tooShort.status).toBe(400);

      const expectedParamsHash = computeVmApprovalParamsHash({ action: "click", x: 10, approvalId: "ignored" });
      const boundGrant = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/approvals/vm",
        body: {
          ...basePayload,
          toolName: "computer",
          requesterSenderId: OTHER_MM_ID,
          paramsHash: expectedParamsHash,
          reviewer: { userId: "owner-uid" },
        },
      });
      expect(boundGrant.status).toBe(201);
      const generatedId = (boundGrant.body as { approvalId: string }).approvalId;
      expect(generatedId.length).toBeGreaterThanOrEqual(32);

      expect(await verifyAndConsumeVmApprovalGrant(store, {
        ...basePayload,
        approvalId: generatedId,
        toolName: "computer",
        requesterSenderId: "z".repeat(26),
        paramsHash: expectedParamsHash,
      }, currentTime)).toEqual({ authorized: false, reason: "approval_scope_mismatch" });

      expect(await verifyAndConsumeVmApprovalGrant(store, {
        ...basePayload,
        approvalId: generatedId,
        toolName: "computer",
        requesterSenderId: OTHER_MM_ID,
        paramsHash: computeVmApprovalParamsHash({ action: "click", x: 99 }),
      }, currentTime)).toEqual({ authorized: false, reason: "approval_scope_mismatch" });

      expect(await verifyAndConsumeVmApprovalGrant(store, {
        ...basePayload,
        approvalId: generatedId,
        toolName: "computer",
        requesterSenderId: OTHER_MM_ID,
        paramsHash: computeVmApprovalParamsHash({ x: 10, action: "click" }),
      }, currentTime)).toMatchObject({ authorized: true, computerInstanceId: "gce-vm:12345" });

      expect(await verifyAndConsumeVmApprovalGrant(store, {
        ...basePayload,
        approvalId: generatedId,
        toolName: "computer",
        requesterSenderId: OTHER_MM_ID,
        paramsHash: expectedParamsHash,
      }, currentTime)).toEqual({ authorized: false, reason: "approval_already_used" });

      await dispatch(app, {
        method: "POST",
        path: "/internal/platform/approvals/vm",
        body: {
          ...basePayload,
          approvalId: "vm-grant-expiring",
          toolName: "nodes",
          ttlMs: 5_000,
          reviewer: { userId: "owner-uid" },
        },
      });
      currentTime += 10_000;
      const expired = await verifyAndConsumeVmApprovalGrant(store, {
        ...basePayload,
        approvalId: "vm-grant-expiring",
        toolName: "nodes",
      }, currentTime);
      expect(expired).toEqual({ authorized: false, reason: "approval_expired" });
    });

    it("rejects non-owner reviewers and detects VM/pod instance replacement", async () => {
      const app = appWith(await buildStore());
      const nonOwnerChannel = await dispatch(app, {
        method: "POST",
        path: "/internal/platform/approvals/verify-vm-reviewer",
        body: {
          ...basePayload,
          reviewer: {
            channel: { channel: "mattermost", accountId: "alex-coach", senderId: OTHER_MM_ID },
          },
        },
      });
      expect(nonOwnerChannel.status).toBe(200);
      expect(nonOwnerChannel.body).toEqual({ authorized: false, reason: "reviewer_not_owner" });

      const clusterStore = await buildStore({
        "glmGateways/gw-alpha": {
          docKind: "runtime",
          gatewayId: "gw-alpha",
          release: 1,
          lifecycle: "running",
          runtime: "cluster",
          kubernetes: { status: "ready", totalPods: 1, readyPods: 1, pods: [{ uid: NEW_POD_UID }] },
        },
      });
      const replacedPod = await dispatch(appWith(clusterStore), {
        method: "POST",
        path: "/internal/platform/approvals/verify-vm-reviewer",
        body: {
          ...basePayload,
          expectedComputerInstanceId: `cluster:${POD_UID}`,
          podUid: NEW_POD_UID,
          reviewer: { userId: "owner-uid" },
        },
      });
      expect(replacedPod.status).toBe(200);
      expect(replacedPod.body).toEqual({ authorized: false, reason: "vm_instance_changed" });
    });
  });
});
