import { defaultAgentMattermostSecret, storedRuntimeReset } from "@octogee/core/broker-user-snapshot";
import { noProvisioningProjection, type ProvisioningProjection } from "@octogee/core/provisionSteps";
import { mmUpdateFromChatOutputs } from "@octogee/core/provisioning-mirror";
import { respondProvisioningPending, routeBudget, type LegacyProvisioning, type ProvisioningWait } from "../../lib/legacy-provisioning.js";
import { FenceMismatchError, MissingRecordError, type PlatformStateRepositories, type PlatformStateStore } from "@octogee/core/platform-state";
import { completeProjectAgentReadiness } from "../../lib/project-agent-readiness-delivery.js";
import { parseProjectAgentReadinessReports } from "../../lib/project-agent-readiness.js";
import { Router } from "express";
import { logger } from "@octogee/core/http/logging";
import { parseAgentLook } from "@octogee/shared/types/agent-look";
import { DEFAULT_AGENT_LOOK, characterSvg } from "@octogee/shared/types/agent-characters";
import { workspaceDefaultAgentChannelName } from "@octogee/shared/types/identity";
import type { FleetBrokerProvisioningStatus } from "@octogee/shared/types/fleet-broker";
import { isDeveloperToolchainStatus } from "@octogee/shared/types/developer-toolchain";
import type { BrokerRecords } from "../../lib/broker-records.js";
import { requireAssignedSlug, requireAssignedUser } from "./auth.js";
import type { RenderAvatar, ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { builderSlug, mirroredChat, objectBody, readUserAccountDocument, recordBodyValue, runBrokered } from "./shared.js";

const RECONCILE_ERROR_REPORT_WINDOW_MS = 60_000;

type DefaultAgentPictureDecision = "apply" | "kept-picture" | "kept-chosen-look";

function defaultAgentPictureDecision(agent: Record<string, unknown> | undefined): DefaultAgentPictureDecision {
  if (agent?.avatar) return "kept-picture";
  if (agent?.look === undefined || agent.look === null) return "apply";
  const look = parseAgentLook(agent.look);
  return look?.style === DEFAULT_AGENT_LOOK.style && look.color === DEFAULT_AGENT_LOOK.color ? "apply" : "kept-chosen-look";
}

async function applyDefaultAgentLook(
  input: { uid: string; slug: string },
  deps: { renderAvatar: RenderAvatar; records: BrokerRecords },
): Promise<void> {
  try {
    const avatarPng = await deps.renderAvatar(Buffer.from(characterSvg(DEFAULT_AGENT_LOOK), "utf8"));
    await deps.records.agentIdentity.sync(input.uid, { avatarPng, look: DEFAULT_AGENT_LOOK }, { slug: input.slug });
  } catch (error) {
    logger.error("[fleet-broker] default agent look was not applied", { uid: input.uid, error });
    return;
  }
  logger.info("[fleet-broker] default agent picture", { uid: input.uid, decision: "applied" });
}

async function settleDefaultAgentPicture(
  input: { uid: string; slug: string },
  deps: { renderAvatar: RenderAvatar; records: BrokerRecords },
): Promise<void> {
  const decision = defaultAgentPictureDecision(await deps.records.userDocuments.agent(input.uid));
  if (decision === "apply") {
    await applyDefaultAgentLook(input, deps);
    return;
  }
  logger.info("[fleet-broker] default agent picture", { uid: input.uid, decision });
}

async function serviceMattermostUpdate(
  uid: string,
  legacyProvisioning: LegacyProvisioning,
  deps: { store: PlatformStateRepositories; provisioningProjection: ProvisioningProjection | undefined },
): Promise<ProvisioningWait<Record<string, unknown>>> {
  const budget = routeBudget();
  const wait = await legacyProvisioning.chat(uid, budget);
  if (!wait.ready) return wait;
  const { slug, chat } = wait.value;
  const stored = await (deps.provisioningProjection ?? noProvisioningProjection).storedMattermostNames(uid, slug);
  const platformToken = (await defaultAgentMattermostSecret(deps.store, uid))?.personalToken;
  const agentChatToken = platformToken ? { ready: true as const, value: platformToken } : await legacyProvisioning.agentChatToken(uid, budget);
  if (!agentChatToken.ready) return agentChatToken;
  const mmUpdate = mmUpdateFromChatOutputs({
    slug,
    chat,
    agentChannelName: stored.coachChannelName ?? workspaceDefaultAgentChannelName(slug),
    proxyUrl: process.env.API_PUBLIC_URL || "",
  });
  return { ready: true, value: { ...mmUpdate, _coachPersonalToken: agentChatToken.value } };
}

function isProvisioningStatus(value: unknown): value is Exclude<FleetBrokerProvisioningStatus, ""> {
  return value === "provisioning" || value === "complete";
}

function validAgentIds(value: unknown): string[] | null {
  if (!Array.isArray(value)) return null;
  const ids = value.filter((v): v is string => typeof v === "string" && v.length > 0);
  return ids.length === value.length ? ids : null;
}

function installToolchainStatusRoute(router: Router, store: PlatformStateStore): void {
  router.post("/set-toolchain-status", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const status = objectBody(req).status;
    if (!isDeveloperToolchainStatus(status)) {
      res.status(400).json({ error: "invalid_status" });
      return;
    }
    await runBrokered(res, async () => {
      await store.transaction({ label: "fleet-broker.set-toolchain-status" }, async (tx) => {
        const userRecord = await tx.users.records.get(assigned.uid);
        if (!userRecord) throw new MissingRecordError({ aggregate: "builder", key: assigned.uid });
        await tx.users.records.patch(assigned.uid, {
          openclaw: { toolchain: { ...userRecord.openclaw.toolchain, status, updatedAt: { serverNow: true } } },
        });
      });
      res.status(204).end();
    });
  });
}

function installRuntimeResetAckRoute(router: Router, store: PlatformStateStore): void {
  router.post("/runtime-reset-ack", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const body = objectBody(req);
    const operationId = typeof body.operationId === "string" ? body.operationId : "";
    const generation = body.generation;
    if (!operationId || !Number.isSafeInteger(generation) || (generation as number) < 0) {
      res.status(400).json({ error: "invalid_runtime_reset_ack" });
      return;
    }
    await runBrokered(res, async () => {
      const result = await store.transaction({ label: "fleet-broker.runtime-reset-ack" }, async (tx) => {
        const [userRecord, assignment] = await Promise.all([
          tx.users.records.get(assigned.uid),
          tx.gateways.assignments.get(assigned.bound.gatewayId, assigned.uid),
        ]);
        if (userRecord?.gateway?.gatewayId !== assigned.bound.gatewayId) {
          return "conflict" as const;
        }
        const marker = storedRuntimeReset(userRecord);
        if (!marker) return "missing" as const;
        if (marker.status === "acknowledged") return "missing" as const;
        const exact = [
          marker.uid === assigned.uid,
          marker.slug === userRecord.slug,
          marker.targetGatewayId === assigned.bound.gatewayId,
          marker.operationId === operationId,
          marker.generation === generation,
          assignment?.gatewayId === assigned.bound.gatewayId,
          assignment?.epoch === marker.generation,
          assignment?.source === "repair",
          assignment?.updatedByOperationId === marker.operationId,
        ].every(Boolean);
        if (!exact) return "conflict" as const;
        await tx.users.records.setFence(assigned.uid, "runtimeReset", {
          ...marker,
          status: "acknowledged",
          acknowledgedAt: { serverNow: true },
        });
        return "acked" as const;
      });
      if (result === "conflict") {
        res.status(409).json({ error: "runtime_reset_fence_changed" });
        return;
      }
      res.status(204).end();
    });
  });
}

function installProjectAgentReadinessRoute(router: Router, { store }: Pick<ResolvedFleetBrokerRouteDeps, "store">): void {
  router.post("/project-agent-readiness", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const projects = parseProjectAgentReadinessReports(objectBody(req).projects);
    if (!projects) {
      res.status(400).json({ error: "invalid_project_agent_readiness" });
      return;
    }
    await runBrokered(res, async () => {
      const accepted = await completeProjectAgentReadiness(store, {
        uid: assigned.uid,
        gatewayId: assigned.bound.gatewayId,
        slug: builderSlug(assigned.userRecord),
        projects,
      });
      if (!accepted) {
        res.status(409).json({ error: "stale_project_agent_readiness" });
        return;
      }
      res.status(204).end();
    });
  });

}

export function installProvisioningRoutes(
  router: Router,
  deps: ResolvedFleetBrokerRouteDeps,
): void {
  const { records, store, provisionMattermost, markProvisioningComplete, onUserProvisioned, now } = deps;
  // A pod re-reports the same mount failure every reconcile cycle, and each write
  // to gateways/{id} costs the fleet a Firestore snapshot event. Repeats inside
  // the window are acknowledged without a write; anything new lands immediately.
  const reportedReconcileErrors = new Map<string, { report: string; at: number }>();
  installToolchainStatusRoute(router, store);
  installRuntimeResetAckRoute(router, store);

  router.post("/set-provisioning-status", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const status = objectBody(req).status;
    if (!isProvisioningStatus(status)) {
      res.status(400).json({ error: "invalid_status" });
      return;
    }
    await runBrokered(res, async () => {
      await store.users.records.patch(assigned.uid, {
        openclaw: { status },
        provisioning: { status: status === "complete" ? "complete" : "in_progress" },
      });
      res.status(204).end();
    });
  });

  router.post("/set-repo-url", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const repoUrl = objectBody(req).repoUrl;
    if (typeof repoUrl !== "string" || repoUrl.length === 0 || repoUrl.length > 2048) {
      res.status(400).json({ error: "invalid_repo_url" });
      return;
    }
    await runBrokered(res, async () => {
      await store.users.records.patch(assigned.uid, {
        provisioning: { gitRepoUrl: repoUrl, gitCreatedAt: { serverNow: true } },
      });
      res.status(204).end();
    });
  });

  router.post("/provision-mattermost", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const { legacyProvisioning } = deps;
    if (legacyProvisioning) {
      await runBrokered(res, async () => {
        const answer = await serviceMattermostUpdate(assigned.uid, legacyProvisioning, deps);
        if (!answer.ready) {
          respondProvisioningPending(res, { route: "provision-mattermost", uid: assigned.uid }, answer);
          return;
        }
        res.json({ mmUpdate: answer.value });
      });
      return;
    }
    await runBrokered(res, async () => {
      const mmUpdate = await provisionMattermost({
        uid: assigned.uid,
        userData: await readUserAccountDocument(records, assigned.uid),
      });
      res.json({ mmUpdate });
    });
  });

  router.post("/set-mattermost-fields", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const mmUpdate = recordBodyValue(objectBody(req).mmUpdate);
    if (!mmUpdate) {
      res.status(400).json({ error: "invalid_mm_update" });
      return;
    }
    const { legacyProvisioning } = deps;
    if (legacyProvisioning) {
      await runBrokered(res, async () => {
        const answer = await mirroredChat(assigned.uid, legacyProvisioning, store);
        if (!answer.ready) {
          respondProvisioningPending(res, { route: "set-mattermost-fields", uid: assigned.uid }, answer);
          return;
        }
        res.status(204).end();
      });
      return;
    }
    await runBrokered(res, async () => {
      const userData = await readUserAccountDocument(records, assigned.uid);
      await markProvisioningComplete({
        uid: assigned.uid,
        userData,
        mmUpdate,
      });
      const { slug } = assigned.userRecord;
      if (slug) await applyDefaultAgentLook({ uid: assigned.uid, slug }, deps);
      res.status(204).end();
    });
  });

  router.post("/set-agent-ids", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const agentIds = validAgentIds(objectBody(req).agentIds);
    if (!agentIds) {
      res.status(400).json({ error: "invalid_agent_ids" });
      return;
    }
    await runBrokered(res, async () => {
      if (agentIds.length > 0) {
        await store.users.records.addAgents(assigned.uid, agentIds);
      }
      res.status(204).end();
    });
  });

  installProjectAgentReadinessRoute(router, deps);

  router.post("/mounted", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const mounted = objectBody(req).mounted;
    if (typeof mounted !== "boolean") {
      res.status(400).json({ error: "invalid_mounted" });
      return;
    }
    await runBrokered(res, async () => {
      await store.users.records.patch(assigned.uid, { openclaw: { mounted } });
      res.status(204).end();
    });
  });

  router.post("/reconcile-error", async (req, res) => {
    const assigned = await requireAssignedSlug(store, req, res);
    if (!assigned) return;
    const message = objectBody(req).message;
    if (typeof message !== "string" || message.length === 0) {
      res.status(400).json({ error: "invalid_message" });
      return;
    }
    const { gatewayId } = assigned.bound;
    const truncated = message.slice(0, 2000);
    const report = `${assigned.slug}\0${truncated}`;
    const at = now();
    const reported = reportedReconcileErrors.get(gatewayId);
    if (
      reported &&
      reported.report === report &&
      at - reported.at < RECONCILE_ERROR_REPORT_WINDOW_MS
    ) {
      res.status(204).end();
      return;
    }
    await runBrokered(res, async () => {
      await store.gateways.roots.patch(gatewayId, {
        lastError: { slug: assigned.slug, message: truncated, at: { serverNow: true } },
      });
      reportedReconcileErrors.set(gatewayId, { report, at });
      res.status(204).end();
    });
  });

  router.post("/clear-reconcile-error", async (req, res) => {
    const assigned = await requireAssignedSlug(store, req, res);
    if (!assigned) return;
    await runBrokered(res, async () => {
      try {
        await store.gateways.roots.patch(assigned.bound.gatewayId, { lastError: null }, { lastErrorSlug: assigned.slug });
      } catch (error) {
        if (!(error instanceof FenceMismatchError) && !(error instanceof MissingRecordError)) throw error;
      }
      reportedReconcileErrors.delete(assigned.bound.gatewayId);
      res.status(204).end();
    });
  });

  router.post("/provisioned", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const first = objectBody(req).first;
    if (typeof first !== "boolean") {
      res.status(400).json({ error: "invalid_first" });
      return;
    }
    await runBrokered(res, async () => {
      const { slug } = assigned.userRecord;
      if (deps.legacyProvisioning && slug) await settleDefaultAgentPicture({ uid: assigned.uid, slug }, deps);
      await onUserProvisioned({
        uid: assigned.uid,
        slug: assigned.userRecord.slug,
        mattermostUserId: assigned.userRecord.mattermostUserId,
        first,
      });
      res.status(204).end();
    });
  });
}
