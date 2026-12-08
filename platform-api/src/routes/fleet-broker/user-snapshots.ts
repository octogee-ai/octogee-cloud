import { isDeepStrictEqual } from "node:util";
import { readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import { readFreshRebuildRestoreSubject } from "./fresh-runtime-stores.js";
import type { RuntimeModelPolicy, RuntimeModelPoliciesReader } from "../../lib/product-model-access.js";
import { collectChannelBindings, CorruptStoredFieldError, defaultAgentMattermostSecret, loadSnapshot, snapshotDefaultAgentFields, storedTimeZone } from "@octogee/core/broker-user-snapshot";
import { mirroredState } from "@octogee/core/provisioning-mirror";
import { holdsServiceGitKeys, routeBudget, type LegacyProvisioning } from "../../lib/legacy-provisioning.js";
import { heldNativeReturnBlocksOwnerDestination, readUserRestoreAuthoritySnapshot } from "@octogee/core/fleet-state";
import { MalformedRecordError, type PlatformUserRecord, type GatewayRoot, type MattermostTokenSecret, type PlatformStateRepositories, type PlatformStateStore, type Stored } from "@octogee/core/platform-state";
import { streamAssignmentChanges } from "../fleet-assignment-watch.js";
import { Router, type Request, type Response } from "express";
import { logger } from "@octogee/core/http/logging";
import { parseAgentLook, type AgentLook } from "@octogee/shared/types/agent-look";
import { DEFAULT_AGENT_LOOK } from "@octogee/shared/types/agent-characters";
import { isValidProjectId, isValidUsername, projectAgentId } from "@octogee/shared/types/identity";
import { projectAgentConfigured } from "@octogee/shared/types/project";
import type { FleetBrokerAssignmentRosterEntry, FleetBrokerConfiguredUserBootstrap, FleetBrokerConfiguredUserDesk, FleetBrokerConfiguredUserProjectCredential, FleetBrokerProjectAgent, FleetBrokerUserRestoreAuthority, FleetBrokerUserSnapshot } from "@octogee/shared/types/fleet-broker";
import { collectStoredProjectAgentStates } from "@octogee/core/user-snapshot-mapping";
import { configuredUserCredentialBootstrapAllowed, projectGatewayMutableConfigForGateway } from "@octogee/core/gateway-live-release";
import { revisionIdFromGatewayPodName } from "../../lib/gateway-pod-revision.js";
import { FORBIDDEN, type GatewayBinding, boundGateway, configuredUserBootstrapRequest, findAssignedUidBySlug, gitKeyHolder, resolveAssignedUsersRevisionGate, respondInvalidRevision } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { readBrokeredDisklessConfigPreflight, readBrokeredIsolatedConfigPreflight, readBrokeredPlannedSharedConfigPreflight } from "./diskless-config-preflight.js";
import { readUserAccountDocument, stringAt, userCarriesAgentId } from "./shared.js";

const SNAPSHOT_SERVICE_READ_MS = 3_000;

async function servedThroughService(uid: string, legacyProvisioning: LegacyProvisioning, store: PlatformStateRepositories): Promise<boolean> {
  try {
    const chat = await legacyProvisioning.chat(uid, routeBudget(SNAPSHOT_SERVICE_READ_MS), { longPoll: false });
    if (!chat.ready) return false;
    return (await mirroredState(store, chat.value.resource, chat.value.chat)).state === "mirrored";
  } catch (err) {
    logger.error("user-snapshot: the provisioning service could not be read, so the gateway takes its own path for this mount", { err, uid });
    return false;
  }
}

async function snapshotProvisioning(
  uid: string,
  bound: GatewayBinding,
  gateway: GatewayRoot | undefined,
  deps: ResolvedFleetBrokerRouteDeps,
): Promise<{ gitKeyHolder?: string; provisionedBy?: "service" }> {
  const { legacyProvisioning } = deps;
  if (legacyProvisioning === null || !holdsServiceGitKeys(gateway)) return {};
  const holder = gitKeyHolder(bound);
  if (holder === null) {
    logger.warn("user-snapshot: the caller's token binds no pod, so the gateway takes its own path for this mount", { uid, gatewayId: bound.gatewayId });
    return {};
  }
  const service = await servedThroughService(uid, legacyProvisioning, deps.store);
  return service ? { gitKeyHolder: holder, provisionedBy: "service" } : { gitKeyHolder: holder };
}

async function readAssignmentRosterForGateway(
  store: PlatformStateRepositories,
  gatewayId: string,
): Promise<FleetBrokerAssignmentRosterEntry[] | null> {
  try {
    const assignments = await store.gateways.assignments.list(gatewayId);
    const users = await store.users.records.listByGateway(gatewayId);
    const restoring = new Set(users.filter(user => user.fences.restoreFence !== undefined).map(user => user.uid));
    return assignments.map(({ uid, state, epoch }) => ({
      uid, state, epoch, ...(restoring.has(uid) ? { restorePending: true } : {}),
    }));
  } catch (error) {
    if (error instanceof MalformedRecordError) return null;
    throw error;
  }
}

async function findUidBySlug(
  store: PlatformStateRepositories,
  gatewayId: string,
  podName: string | undefined,
  slug: string,
): Promise<string | null> {
  const assignedUid = await findAssignedUidBySlug(store, gatewayId, slug);
  if (assignedUid) return assignedUid;

  const gateway = (await store.gateways.roots.get(gatewayId)) ?? undefined;
  const uid = projectGatewayMutableConfigForGateway(gateway, gatewayId)?.ownerUid ?? null;
  if (
    typeof uid !== "string" ||
    !configuredUserCredentialBootstrapAllowed(gateway, {
      gatewayId,
      podName,
      slug,
      uid,
    })
  ) return null;

  const userRecord = await store.users.records.get(uid);
  return userRecord?.slug === slug ? uid : null;
}

async function readFreshSnapshotRestoreAuthority(store: PlatformStateStore, bound: GatewayBinding, uid: string, slug: string) {
  const authority = await readUserRestoreAuthoritySnapshot({ store }, { uid, slug, gatewayId: bound.gatewayId });
  if (authority?.freshRuntimeStores !== true) return undefined;
  return await readFreshRebuildRestoreSubject(store, bound, slug, authority) === uid ? authority : undefined;
}

function isReservedSharedSnapshot(gateway: GatewayRoot | null, user: Stored<PlatformUserRecord>, gatewayId: string): boolean {
  const fence = user.fences.restoreFence;
  return gateway?.gatewayClass === "shared" && user.gateway?.gatewayId !== gatewayId &&
    fence?.gatewayId === gatewayId && fence.freshRuntimeStores === true;
}

async function userSnapshotAdmission(
  store: PlatformStateStore,
  bound: GatewayBinding,
  uid: string,
): Promise<{
  userRecord: Stored<PlatformUserRecord>;
  gatewayData: GatewayRoot | undefined;
  freshRestoreAuthority?: FleetBrokerUserRestoreAuthority;
} | null> {
  const { gatewayId, podName } = bound;
  const [userRecord, gateway, runtime] = await Promise.all([
    store.users.records.get(uid),
    store.gateways.roots.get(gatewayId),
    store.fleetRegistry.get(gatewayId),
  ]);
  const gatewayData = gateway ?? undefined;
  if (!userRecord || await heldNativeReturnBlocksOwnerDestination(store, gatewayId, userRecord)) return null;
  if (readDurableRebuildCandidateHome(runtime)?.phase === "preparing" || isReservedSharedSnapshot(gateway, userRecord, gatewayId)) {
    const slug = userRecord.slug;
    const freshRestoreAuthority = slug ? await readFreshSnapshotRestoreAuthority(store, bound, uid, slug) : undefined;
    return freshRestoreAuthority ? { userRecord, gatewayData, freshRestoreAuthority } : null;
  }
  if (userRecord.gateway?.gatewayId === gatewayId) {
    return { userRecord, gatewayData };
  }
  const slug = userRecord.slug;
  if (
    !slug ||
    !configuredUserCredentialBootstrapAllowed(gatewayData, {
      gatewayId,
      podName,
      slug,
      uid,
    })
  ) {
    return null;
  }
  return { userRecord, gatewayData };
}

function installAssignmentWatchRoute(router: Router, store: PlatformStateStore): void {
  router.post("/assignment-watch", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const revisionId = typeof req.body?.revisionId === "string" ? req.body.revisionId : "";
    const gate = await resolveAssignedUsersRevisionGate(store, bound.gatewayId, revisionId);
    if (!gate.allowed) {
      respondInvalidRevision(res, bound.gatewayId, revisionId);
      return;
    }
    streamAssignmentChanges(req, res, store, bound.gatewayId, (message) => logger.error(message));
  });
}

const configPreflightReaders = {
  plannedSharedConfigPreflight: readBrokeredPlannedSharedConfigPreflight,
  isolatedConfigPreflight: readBrokeredIsolatedConfigPreflight,
  disklessConfigPreflight: readBrokeredDisklessConfigPreflight,
};

async function bindSnapshotToRestoreDestination(
  store: PlatformStateStore, bound: GatewayBinding, snapshot: FleetBrokerUserSnapshot, expected?: FleetBrokerUserRestoreAuthority,
): Promise<FleetBrokerUserSnapshot | null> {
  if (!expected) return snapshot;
  if (!snapshot.runtimeMutationFenced || !isDeepStrictEqual(snapshot.restoreAuthority, expected) ||
      !isDeepStrictEqual(await readFreshSnapshotRestoreAuthority(store, bound, snapshot.uid, snapshot.slug), expected)) return null;
  return { ...snapshot, gatewayId: bound.gatewayId };
}

function installUserSnapshotRoute(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  const { records, store } = deps;
  router.post("/user-snapshot", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const preflight = Object.entries(configPreflightReaders).find(([scope]) => req.body?.[scope] !== undefined)?.[1];
    if (preflight) return preflight(store, bound, req, res);
    const uid = typeof req.body?.uid === "string" ? req.body.uid : "";
    if (!uid) {
      res.status(400).json({ error: "uid_required" });
      return;
    }
    const admission = await userSnapshotAdmission(store, bound, uid);
    if (!admission) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const { userRecord, gatewayData, freshRestoreAuthority } = admission;
    if (!userRecord.slug) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    const policies = await hostedRuntimePolicies(deps.readRuntimePolicies, [uid], bound.gatewayId, res);
    if (policies === null) return;
    const snapshot = await loadSnapshot(
      deps,
      userRecord,
      await readUserAccountDocument(records, uid),
      {
        gatewayId: bound.gatewayId,
        modelDials: {
          freeTierModelRef: (await deps.resolveHouseModel()).ref,
          userAgentDefault: await deps.resolveUserAgentDefault(),
        },
        gatewayData,
      },
    );
    if (!snapshot) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    const provisioning = await snapshotProvisioning(uid, bound, gatewayData, deps);
    const scopedSnapshot = await bindSnapshotToRestoreDestination(store, bound, snapshot, freshRestoreAuthority);
    if (!scopedSnapshot) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    res.json({ user: { ...scopedSnapshot, ...policies?.get(uid), ...provisioning } });
  });
}

export function installSnapshotRoutes(
  router: Router,
  deps: ResolvedFleetBrokerRouteDeps,
): void {
  const { records, store } = deps;

  router.post("/assignment-roster", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const podRevisionId = typeof req.body?.revisionId === "string" ? req.body.revisionId : "";
    const authenticatedRevisionId = revisionIdFromGatewayPodName(
      bound.gatewayId,
      bound.podName,
    );
    if (!authenticatedRevisionId || authenticatedRevisionId !== podRevisionId) {
      respondInvalidRevision(res, bound.gatewayId, podRevisionId);
      return;
    }
    const gate = await resolveAssignedUsersRevisionGate(
      store,
      bound.gatewayId,
      podRevisionId,
      { requireDurableRoot: true },
    );
    if (!gate.allowed) {
      respondInvalidRevision(res, bound.gatewayId, podRevisionId);
      return;
    }
    const assignments = await readAssignmentRosterForGateway(store, bound.gatewayId);
    if (!assignments) {
      logger.error("fleet broker rejected invalid assignment roster", {
        gatewayId: bound.gatewayId,
      });
      res.status(502).json({ error: "invalid_assignment_roster", gatewayId: bound.gatewayId });
      return;
    }
    res.json({ assignments });
  });

  installAssignmentWatchRoute(router, store);

  router.post("/assigned-users", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const completeOnly = req.body?.completeOnly === true;
    // The pod self-reports its revision ({gw}-r{n}). It's scoped to the bound
    // (bare) tenant by the KSA, but we still validate the requested revision
    // belongs to this gateway and is an active revision (defense-in-depth against
    // same-gateway revision spoofing). Empty is legal only on a pre-backfill pod.
    const podRevisionId = typeof req.body?.revisionId === "string" ? req.body.revisionId : "";
    const gate = await resolveAssignedUsersRevisionGate(store, bound.gatewayId, podRevisionId);
    if (!gate.allowed) {
      respondInvalidRevision(res, bound.gatewayId, podRevisionId);
      return;
    }
    const userRecords = await store.users.records.listByGateway(
      bound.gatewayId,
      completeOnly ? { openclawStatus: "complete" } : {},
    );
    const modelDials = {
      freeTierModelRef: (await deps.resolveHouseModel()).ref,
      userAgentDefault: await deps.resolveUserAgentDefault(),
    };
    const gatewayData = (await store.gateways.roots.get(bound.gatewayId)) ?? undefined;
    const uids = userRecords.filter((userRecord) => userRecord.slug).map((userRecord) => userRecord.uid);
    const policies = await hostedRuntimePolicies(deps.readRuntimePolicies, uids, bound.gatewayId, res);
    if (policies === null) return;
    const accounts = await records.userDocuments.accounts(uids);
    const users: FleetBrokerUserSnapshot[] = [];
    for (const userRecord of userRecords) {
      if (!userRecord.slug) continue;
      let account = accounts.get(userRecord.uid);
      if (account === undefined) {
        logger.warn("[fleet-broker] assigned user account document missing; falling back to empty account metadata", {
          uid: userRecord.uid,
          gatewayId: bound.gatewayId,
        });
        account = {};
      }
      const snapshot = await loadSnapshot(deps, userRecord, account, {
        gatewayId: bound.gatewayId,
        modelDials,
        gatewayData,
      });
      if (snapshot) users.push({ ...snapshot, ...policies?.get(userRecord.uid) });
    }
    res.json({ users });
  });

  router.post("/uid-for-slug", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const slug = typeof req.body?.slug === "string" ? req.body.slug : "";
    if (!isValidUsername(slug)) {
      res.status(400).json({ error: "invalid_slug" });
      return;
    }
    const uid = await findUidBySlug(store, bound.gatewayId, bound.podName, slug);
    if (!uid) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    res.json({ uid });
  });

  router.post("/configured-builder-bootstrap", async (req, res) => {
    await handleConfiguredUserBootstrap(deps, req, res);
  });

  router.post("/migration/target-import-permit", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const slug = req.body?.slug;
    if (typeof slug !== "string" || !isValidUsername(slug)) {
      res.status(400).json({ error: "invalid_slug" }); return;
    }
    const held = await store.transaction({ readOnly: true, label: "fleet-broker.target-import-hold" }, async tx => {
      const owner = await tx.users.records.findBySlug(slug);
      return owner ? heldNativeReturnBlocksOwnerDestination(tx, bound.gatewayId, owner) : false;
    });
    if (held) { res.status(409).json({ error: "held_native_return_target_excluded" }); return; }
    res.status(204).end();
  });

  installUserSnapshotRoute(router, deps);

  router.post("/reconcile-project-coach-membership", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const uid = typeof req.body?.uid === "string" ? req.body.uid : "";
    if (!uid) {
      res.status(400).json({ error: "uid_required" });
      return;
    }
    const userRecord = await store.users.records.get(uid);
    if (userRecord?.gateway?.gatewayId !== bound.gatewayId) {
      const slug = userRecord?.slug;
      if (slug && await readFreshRebuildRestoreSubject(store, bound, slug) === uid) {
        res.status(204).end();
        return;
      }
      res.status(403).json(FORBIDDEN);
      return;
    }
    const slug = userRecord.slug;
    if (!slug) {
      res.status(404).json({ error: "not_found" });
      return;
    }
    const [collectedChannels, defaultAgentSecret, projectAgents] = await Promise.all([
      collectChannelBindings(store, slug),
      defaultAgentMattermostSecret(store, uid),
      collectStoredProjectAgentStates(store, uid, slug),
    ]);
    const defaultAgent = snapshotDefaultAgentFields(defaultAgentSecret);
    const agentByProject = new Map(projectAgents.map((agent) => [agent.projectId, agent]));
    const { pendingProjectIds } = await deps.reconcileDefaultAgentProjectMembership({
      defaultAgentMmUserId: defaultAgent.coachMmUserId,
      projects: collectedChannels.projectMemberships.map(({ projectId, channelIds }) => {
        const agent = agentByProject.get(projectId);
        return {
          projectId,
          projectAgentConfigured: projectAgentConfigured(agent),
          projectAgentMmUserId: agent?.mmUserId ?? null,
          channelIds,
        };
      }),
    });
    if (pendingProjectIds.length > 0) {
      logger.warn("[fleet-broker] project agents pending mint; agent mounted without them", {
        gatewayId: bound.gatewayId,
        slug,
        pendingProjectIds,
      });
    }
    res.json({ pendingProjectAgents: pendingProjectIds });
  });
}

export function storedAgentLook(agent: Record<string, unknown> | undefined): AgentLook {
  if (agent?.look === undefined || agent?.look === null) return DEFAULT_AGENT_LOOK;
  const look = parseAgentLook(agent.look);
  if (!look) throw new CorruptStoredFieldError(`agents/{uid}.look is not a drawable look: ${JSON.stringify(agent.look)}`);
  return look;
}

export function configuredUserDesk(
  user: Record<string, unknown> | undefined,
  agent: Record<string, unknown> | undefined,
): FleetBrokerConfiguredUserDesk {
  return {
    builderName: stringAt(user, "displayName") || stringAt(user, "username"),
    agentName: stringAt(agent, "name"),
    look: storedAgentLook(agent),
    timeZone: storedTimeZone(user),
  };
}

function configuredUserBootstrapPayload(input: {
  uid: string;
  slug: string;
  userRecord: PlatformUserRecord | null;
  user: Record<string, unknown> | undefined;
  defaultAgent: MattermostTokenSecret | null;
  agent: Record<string, unknown> | undefined;
  projectCredentials: FleetBrokerConfiguredUserProjectCredential[];
}): FleetBrokerConfiguredUserBootstrap | null {
  const { uid, slug, userRecord, user, defaultAgent, agent, projectCredentials } = input;
  const agentId = `octogee-${slug}-coach`;
  if (!userRecord || userRecord.slug !== slug) return null;
  if (!userCarriesAgentId(userRecord, agentId)) return null;
  if (!defaultAgent || defaultAgent.personalToken.length === 0) return null;
  return {
    uid,
    slug,
    agentId,
    accountId: `${slug}-coach`,
    coachToken: defaultAgent.personalToken,
    projectCredentials,
    desk: configuredUserDesk(user, agent),
  };
}

function configuredUserProjectCredentials(
  slug: string,
  projectAgents: readonly FleetBrokerProjectAgent[],
): FleetBrokerConfiguredUserProjectCredential[] {
  const credentials: FleetBrokerConfiguredUserProjectCredential[] = [];
  for (const project of projectAgents) {
    if (
      !project.enabled ||
      !isValidProjectId(project.projectId) ||
      typeof project.token !== "string" ||
      project.token.length === 0
    ) continue;
    credentials.push({
      projectId: project.projectId,
      agentId: projectAgentId(slug, project.projectId),
      accountId: `${slug}-proj-${project.projectId}`,
      token: project.token,
    });
  }
  return credentials.sort((a, b) => a.projectId.localeCompare(b.projectId));
}

async function handleConfiguredUserBootstrap(
  { records, store }: Pick<ResolvedFleetBrokerRouteDeps, "records" | "store">,
  req: Request,
  res: Response,
): Promise<void> {
  const bound = boundGateway(req, res);
  if (!bound) return;
  const request = configuredUserBootstrapRequest(bound.gatewayId, bound.podName, req.body);
  if (!request) {
    res.status(403).json(FORBIDDEN);
    return;
  }

  const [root, runtime] = await Promise.all([store.gateways.roots.get(bound.gatewayId), store.fleetRegistry.get(bound.gatewayId)]);
  if (readDurableRebuildCandidateHome(runtime)?.phase === "preparing") {
    res.status(404).json({ error: "configured_builder_bootstrap_unavailable" });
    return;
  }
  const gateway = root ?? undefined;
  const uid = projectGatewayMutableConfigForGateway(gateway, bound.gatewayId)?.ownerUid ?? null;
  if (
    typeof uid !== "string" ||
    !configuredUserCredentialBootstrapAllowed(gateway, {
      gatewayId: bound.gatewayId,
      podName: bound.podName,
      slug: request.slug,
      uid,
    })
  ) {
    res.status(403).json(FORBIDDEN);
    return;
  }

  const [userRecord, user, defaultAgent, agent, projectAgents] = await Promise.all([
    store.users.records.get(uid),
    records.userDocuments.account(uid),
    defaultAgentMattermostSecret(store, uid),
    records.userDocuments.agent(uid),
    collectStoredProjectAgentStates(store, uid, request.slug),
  ]);
  let bootstrap: FleetBrokerConfiguredUserBootstrap | null;
  try {
    bootstrap = configuredUserBootstrapPayload({
      uid,
      slug: request.slug,
      userRecord,
      user,
      defaultAgent,
      agent,
      projectCredentials: configuredUserProjectCredentials(request.slug, projectAgents),
    });
  } catch (error) {
    if (!(error instanceof CorruptStoredFieldError)) throw error;
    logger.error("[fleet-broker] configured user bootstrap refused: corrupt stored identity", { uid, slug: request.slug, error: error.message });
    res.status(500).json({ error: "corrupt_stored_identity", detail: error.message });
    return;
  }
  if (!bootstrap) {
    res.status(404).json({ error: "configured_builder_bootstrap_unavailable" });
    return;
  }
  res.json({ bootstrap });
}

async function hostedRuntimePolicies(
  reader: RuntimeModelPoliciesReader | undefined,
  uids: readonly string[],
  gatewayId: string,
  res: Response,
): Promise<ReadonlyMap<string, RuntimeModelPolicy> | undefined | null> {
  if (!reader) return undefined;
  try {
    const policies = await reader(uids);
    if (!uids.every((uid) => policies.has(uid))) throw new Error("Runtime policy missing for an assigned user");
    return policies;
  } catch (error) {
    logger.warn("Hosted gateway runtime model policy unavailable", {
      gatewayId, owners: uids.length, error: error instanceof Error ? error.message : String(error),
    });
    res.status(503).json({ error: "runtime_model_policy_unavailable" });
    return null;
  }
}
