import { randomUUID } from "node:crypto";
import type { ConditionStatus, UserProvisioning } from "@octogee/shared/types/provisioning-service";
import { createKeyedRetryQueue, type KeyedRetryQueue } from "./keyed-retry-queue.js";
import {
  operationAuditDocumentId,
  resumeOperationAuditAction,
  runWithOperationAuditIntent,
  type OperationAuditIntentInput,
} from "./operation-audit.js";
import { MalformedRecordError } from "./platform-state/errors.js";
import type { PlatformStateStore, WatchSubscription } from "./platform-state/store.js";
import {
  backoffDelayMs,
  compareResourceVersions,
  startProvisioningWatch,
  type DeleteProvisioningOutcome,
  type ProvisioningServiceClient,
} from "./provisioning-service-client.js";
import {
  chatAccountMismatch,
  mirrorUserProvisioning,
  userBeingErased,
  type ProvisioningMirrorOutcome,
  type UserAccountDocuments,
} from "./provisioning-mirror.js";
import { desiredUserProvisioningSpec, sameProvisioningSpec } from "./provisioning-spec.js";
import type { ProvisioningProjection } from "./provisionSteps.js";

export const PROVISIONING_SPEC_BACKFILL_KEY = "provisioning-service-spec-backfill";
export const PROVISIONING_SYNC_CONCURRENCY = 4;
export const PROVISIONING_SYNC_RETRY = { baseDelayMs: 5_000, maxDelayMs: 600_000 } as const;
export const PROVISIONING_SYNC_RESYNC_MS = 10 * 60_000;
const FLEET_CONTROLLER_ACTOR = "fleet-controller";
const NO_OBSERVED_SOURCE_REVISION = "0";

export type SpecWriteOutcome = "created" | "changed" | "unchanged" | "not-admitted" | "being-erased";

export interface ProvisioningReadiness {
  readonly status: ConditionStatus;
  readonly reason: string;
}

export interface ProvisioningSyncCounters {
  specWrites: Record<SpecWriteOutcome | "failed", number>;
  deletes: Record<"deleted" | "kept" | "unreadable" | "unnameable" | "failed", number>;
  mirrors: Record<ProvisioningMirrorOutcome | "failed", number>;
  watchFailures: number;
  watchConnected: boolean;
}

export interface ProvisioningSyncDeps {
  readonly store: PlatformStateStore;
  readonly client: ProvisioningServiceClient;
  readonly documents: UserAccountDocuments;
  readonly projection: ProvisioningProjection;
  readonly proxyUrl: string | null;
  readonly log: (message: string) => void;
  readonly now?: () => number;
  readonly random?: () => number;
  readonly watchTimeoutSeconds?: number;
  readonly retry?: { readonly baseDelayMs: number; readonly maxDelayMs: number };
  readonly resyncMs?: number;
}

export interface BackfillSummary {
  readonly users: number;
  readonly written: number;
  readonly unchanged: number;
  readonly failed: number;
}

export interface SpecWriteFailure {
  readonly uid: string;
  readonly reason: string;
  readonly attempts: number;
  readonly since: string;
}

export type MirrorRefusalOutcome = Extract<ProvisioningMirrorOutcome, "chat-id-mismatch" | "slug-mismatch">;

export interface MirrorRefusal {
  readonly uid: string;
  readonly outcome: MirrorRefusalOutcome;
  readonly reason: string;
  readonly since: string;
}

export interface ProvisioningSync {
  readonly counters: ProvisioningSyncCounters;
  readiness(uid: string): ProvisioningReadiness | null;
  observed(uid: string): UserProvisioning | undefined;
  markDirty(uid: string): void;
  deleteProvisioning(uid: string): Promise<DeleteProvisioningOutcome>;
  specFailures(): readonly SpecWriteFailure[];
  mirrorRefusals(): readonly MirrorRefusal[];
  resync(): Promise<void>;
  writeSpec(uid: string): Promise<SpecWriteOutcome>;
  backfill(): Promise<BackfillSummary>;
  snapshotLoaded(): Promise<void>;
  start(): () => void;
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

class UnreadableUserError extends Error {
  constructor(readonly uid: string, readonly cause: unknown) {
    super(`the user record of ${uid} could not be read: ${errorMessage(cause)}`);
    this.name = "UnreadableUserError";
  }
}

class BackfillStoppedError extends Error {
  constructor() {
    super("provisioning sync stopped before backfill completed");
    this.name = "BackfillStoppedError";
  }
}

function createDeferred(): { readonly promise: Promise<void>; readonly resolve: () => void } {
  let resolve: () => void = () => undefined;
  const promise = new Promise<void>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

function newer(candidate: UserProvisioning, current: UserProvisioning | undefined): boolean {
  return current === undefined || compareResourceVersions(candidate.resourceVersion, current.resourceVersion) >= 0;
}

function emptyCounters(): ProvisioningSyncCounters {
  return {
    specWrites: { created: 0, changed: 0, unchanged: 0, "not-admitted": 0, "being-erased": 0, failed: 0 },
    deletes: { deleted: 0, kept: 0, unreadable: 0, unnameable: 0, failed: 0 },
    mirrors: {
      written: 0,
      unchanged: 0,
      "chat-not-ready": 0,
      "credentials-not-issued": 0,
      "agent-not-ready": 0,
      "chat-id-mismatch": 0,
      "being-erased": 0,
      "user-missing": 0,
      "slug-mismatch": 0,
      failed: 0,
    },
    watchFailures: 0,
    watchConnected: false,
  };
}

const BACKFILL_INTENT: OperationAuditIntentInput = {
  actor: FLEET_CONTROLLER_ACTOR,
  forced: false,
  what: "write provisioning specs for admitted users",
  why: "the provisioning service's first start with this fleet controller",
  target: { users: "admitted" },
  preActionStatus: {},
  mutation: { kind: "provisioning-spec-backfill" },
  idempotencyKey: PROVISIONING_SPEC_BACKFILL_KEY,
};

export async function runJournaledBackfill<T>(
  store: PlatformStateStore,
  run: () => Promise<T>,
  now: () => number = Date.now,
  leaveInProgressOnError?: (error: unknown) => boolean,
): Promise<{ journaled: boolean; result: T }> {
  const auditId = operationAuditDocumentId(PROVISIONING_SPEC_BACKFILL_KEY);
  const existing = await store.journal.audits.get(auditId);
  if (existing !== null && existing.status !== "recorded" && existing.status !== "in-progress") {
    return { journaled: false, result: await run() };
  }
  if (existing?.status === "in-progress" && typeof existing.actionClaimId === "string") {
    const result = await resumeOperationAuditAction(store, {
      auditId,
      expectedClaimId: existing.actionClaimId,
      recoveryClaimId: randomUUID(),
      externalIdempotencyKey: auditId,
      staleAfterMs: 1,
      now,
      leaveInProgressOnError,
    }, run);
    return { journaled: true, result };
  }
  const result = await runWithOperationAuditIntent(
    store,
    { ...BACKFILL_INTENT, now },
    { claimId: randomUUID(), now, leaveInProgressOnError },
    run,
  );
  return { journaled: true, result };
}

async function refusalReason(store: PlatformStateStore, resource: UserProvisioning, outcome: MirrorRefusalOutcome): Promise<string> {
  if (outcome === "slug-mismatch") return `its spec names slug ${resource.spec.slug}, which the user record does not carry`;
  const user = await store.users.records.get(resource.uid);
  const chat = resource.status.outputs.chat;
  const mismatch = user === null || chat === undefined ? null : await chatAccountMismatch(store, user, chat);
  return mismatch ?? `a chat account the platform holds differs from the provisioning service's chat user ${chat?.userId}`;
}

async function deleteKeepingNewer(
  cache: Map<string, UserProvisioning>,
  uid: string,
  remove: () => Promise<DeleteProvisioningOutcome>,
  canMutateCache: () => boolean = () => true,
): Promise<DeleteProvisioningOutcome> {
  const deleted = cache.get(uid);
  const outcome = await remove();
  if (canMutateCache() && cache.get(uid) === deleted) cache.delete(uid);
  return outcome;
}

interface DeleterInput {
  readonly deps: ProvisioningSyncDeps;
  readonly cache: Map<string, UserProvisioning>;
  readonly counters: ProvisioningSyncCounters;
  readonly specs: KeyedRetryQueue;
  readonly now: () => number;
  readonly retryDelayMs: (attempts: number) => number;
  readonly getGeneration: () => number;
}

function createProvisioningDeleter({ deps, cache, counters, specs, now, retryDelayMs, getGeneration }: DeleterInput) {
  async function currentUser(uid: string) {
    try {
      return await deps.store.users.records.get(uid);
    } catch (error) {
      throw new UnreadableUserError(uid, error);
    }
  }

  async function deleteResource(uid: string): Promise<void> {
    const generation = getGeneration();
    const user = await currentUser(uid);
    if (generation !== getGeneration()) return;
    if (user !== null) {
      counters.deletes.kept += 1;
      deps.log(`[provisioning] kept the provisioning of ${uid}: its user record exists`);
      if (user.admitted && !userBeingErased(user)) specs.enqueue(uid);
      return;
    }
    const sourceRevision = cache.get(uid)?.sourceRevision ?? NO_OBSERVED_SOURCE_REVISION;
    const outcome = await deleteKeepingNewer(
      cache,
      uid,
      () => deps.client.deleteProvisioning(uid, sourceRevision),
      () => generation === getGeneration(),
    );
    if (generation !== getGeneration()) return;
    if (outcome === "unnameable") {
      counters.deletes.unnameable += 1;
      deps.log(`[provisioning] ⚠ the provisioning service cannot name ${uid}, so it holds no provisioning of it to delete`);
      return;
    }
    counters.deletes.deleted += 1;
    deps.log(`[provisioning] deleted the provisioning of ${uid}, whose user record is gone`);
  }

  const deletes: KeyedRetryQueue = createKeyedRetryQueue({
    concurrency: PROVISIONING_SYNC_CONCURRENCY,
    now,
    retryDelayMs,
    process: deleteResource,
    onError: (uid, error, attempts) => {
      if (error instanceof UnreadableUserError) {
        counters.deletes.unreadable += 1;
        deps.log(`[provisioning] ❌ not deleting the provisioning of ${uid} (check ${attempts}): ${error.message}; re-checking later`);
        return;
      }
      counters.deletes.failed += 1;
      deps.log(`[provisioning] ⚠ could not delete the provisioning of ${uid} (attempt ${attempts}): ${errorMessage(error)}; retrying`);
    },
  });

  async function readableUsers(uids: readonly string[]): Promise<ReadonlyMap<string, unknown>> {
    let remaining = uids;
    for (;;) {
      try {
        return await deps.store.users.records.getMany(remaining);
      } catch (error) {
        const key = error instanceof MalformedRecordError ? error.record.key : undefined;
        if (key === undefined || !remaining.includes(key)) throw error;
        remaining = remaining.filter((uid) => uid !== key);
      }
    }
  }

  async function deleteOrphans(): Promise<void> {
    const generation = getGeneration();
    const uids = [...cache.keys()];
    let users: ReadonlyMap<string, unknown>;
    try {
      users = await readableUsers(uids);
    } catch (error) {
      if (generation !== getGeneration()) return;
      deps.log(`[provisioning] ⚠ could not read the user records behind ${uids.length} provisionings: ${errorMessage(error)}; checking each one`);
      users = new Map();
    }
    if (generation !== getGeneration()) return;
    for (const uid of uids) if (!users.has(uid)) deletes.enqueue(uid);
  }

  return { deletes, deleteOrphans };
}

export async function markCloudTeardown(
  store: Pick<PlatformStateStore, "transaction">,
  uid: string,
): Promise<"marked" | "absent"> {
  return store.transaction({ label: "user-cloud-teardown.mark" }, async (transaction) => {
    const user = await transaction.users.records.get(uid);
    if (user === null) return "absent";
    await transaction.users.records.patch(uid, { accountLifecycle: { ...user.accountLifecycle, status: "erasing" } });
    return "marked";
  });
}

async function deleteBetweenSpecWrites(
  deps: Pick<ProvisioningSyncDeps, "store" | "client">,
  specs: KeyedRetryQueue,
  cache: Map<string, UserProvisioning>,
  uid: string,
): Promise<DeleteProvisioningOutcome> {
  return specs.exclusive(uid, async () => {
    const user = await deps.store.users.records.get(uid);
    const sourceRevision = user?.revision ?? cache.get(uid)?.sourceRevision ?? NO_OBSERVED_SOURCE_REVISION;
    return deleteKeepingNewer(cache, uid, () => deps.client.deleteProvisioning(uid, sourceRevision));
  });
}

const MIRROR_NOTICES: Partial<Record<ProvisioningMirrorOutcome, (uid: string) => string>> = {
  written: (uid) => `[provisioning] mirrored chat and git results of ${uid}`,
  "credentials-not-issued": (uid) => `[provisioning] not mirroring ${uid} yet: its chat credentials are not issued`,
  "being-erased": (uid) => `[provisioning] not mirroring ${uid}: the user is being erased`,
  "agent-not-ready": (uid) => `[provisioning] not mirroring ${uid} yet: its spec enables the default agent, which has no chat account`,
};

async function readDesiredProvisioningSpec(
  deps: Pick<ProvisioningSyncDeps, "documents" | "store">,
  uid: string,
  cache: ReadonlyMap<string, UserProvisioning>,
) {
  const [data, identity] = await Promise.all([
    deps.documents.account(uid),
    deps.store.workspaces.agentIdentities.get(uid),
  ]);
  if (data === undefined) throw new Error(`admitted user ${uid} has no account document`);
  const seen = cache.get(uid);
  const recordedBotUserId = identity?.mattermostUserId ?? undefined;
  const alreadyProvisioned = seen?.status.outputs.chat?.agentBotUserId === recordedBotUserId
    && seen?.spec.chat.defaultAgent.existingBotUserId === undefined;
  return desiredUserProvisioningSpec(uid, data, alreadyProvisioned ? undefined : recordedBotUserId);
}

function subscribeUserWatches(
  deps: Pick<ProvisioningSyncDeps, "store" | "log">,
  cache: ReadonlyMap<string, UserProvisioning>,
  queues: { readonly specs: KeyedRetryQueue; readonly deletes: KeyedRetryQueue },
  isCurrent: () => boolean,
): WatchSubscription[] {
  const needsSpec = (uid: string, slug: string | null) => {
    const seen = cache.get(uid);
    return seen === undefined || seen.spec.slug !== slug;
  };
  const onError = (error: unknown) => {
    if (isCurrent()) deps.log(`[provisioning] ⚠ user watch error: ${errorMessage(error)}`);
  };
  return [
    deps.store.watch({ aggregate: "builders", filter: {} }, {
      onEvent: (event) => {
        if (!isCurrent() || event.kind !== "changes") return;
        for (const { type, key, record } of event.changes) {
          if (type === "removed") queues.deletes.enqueue(key);
          else if (record !== null && record.admitted && needsSpec(record.uid, record.slug)) queues.specs.enqueue(record.uid);
        }
      },
      onError,
    }),
    deps.store.watch({ aggregate: "assignments", filter: {} }, {
      onEvent: (event) => {
        if (!isCurrent() || event.kind !== "changes") return;
        for (const { type, record } of event.changes) {
          if (type === "added" && record !== null && cache.get(record.uid) === undefined) queues.specs.enqueue(record.uid);
        }
      },
      onError,
    }),
  ];
}

function startProvisioningSyncWatch(
  deps: Pick<ProvisioningSyncDeps, "client" | "log" | "watchTimeoutSeconds">,
  state: {
    readonly cache: Map<string, UserProvisioning>;
    readonly counters: ProvisioningSyncCounters;
    readonly specs: KeyedRetryQueue;
    readonly mirrors: KeyedRetryQueue;
    readonly deletes: KeyedRetryQueue;
    readonly remember: (resource: UserProvisioning) => void;
    readonly forget: (uid: string, resourceVersion: string) => void;
    readonly onSnapshotReady: () => void;
    readonly deleteOrphans: () => Promise<void>;
    readonly random: () => number;
    readonly isCurrent: () => boolean;
  },
) {
  return startProvisioningWatch(deps.client, {
    onSnapshot: async (items) => {
      if (!state.isCurrent()) return;
      state.cache.clear();
      for (const item of items) state.remember(item);
      state.counters.watchConnected = true;
      state.onSnapshotReady();
      state.specs.open();
      state.mirrors.open();
      state.deletes.open();
      for (const item of items) state.mirrors.enqueue(item.uid);
      await state.deleteOrphans();
    },
    onChanges: async (changes) => {
      if (!state.isCurrent()) return;
      state.counters.watchConnected = true;
      for (const change of changes) {
        if (change.kind === "deleted") {
          state.forget(change.uid, change.resourceVersion);
          continue;
        }
        state.remember(change.resource);
        state.mirrors.enqueue(change.resource.uid);
      }
    },
    onError: (error, consecutive) => {
      if (!state.isCurrent()) return;
      state.counters.watchFailures += 1;
      state.counters.watchConnected = false;
      deps.log(`[provisioning] ⚠ provisioning service watch failed (${consecutive} in a row): ${errorMessage(error)}; retrying with backoff`);
    },
  }, { ...(deps.watchTimeoutSeconds === undefined ? {} : { timeoutSeconds: deps.watchTimeoutSeconds }), random: state.random });
}

function createMirrorQueue(input: {
  readonly deps: ProvisioningSyncDeps;
  readonly cache: ReadonlyMap<string, UserProvisioning>;
  readonly counters: ProvisioningSyncCounters;
  readonly now: () => number;
  readonly retryDelayMs: (attempts: number) => number;
  readonly getGeneration: () => number;
}) {
  const { deps, cache, counters, now, retryDelayMs, getGeneration } = input;
  const refusals = new Map<string, MirrorRefusal>();

  async function recordMirror(resource: UserProvisioning, outcome: ProvisioningMirrorOutcome, generation: number): Promise<void> {
    const uid = resource.uid;
    counters.mirrors[outcome] += 1;
    const notice = MIRROR_NOTICES[outcome];
    if (notice !== undefined) deps.log(notice(uid));
    if (outcome === "chat-id-mismatch" || outcome === "slug-mismatch") {
      const reason = await refusalReason(deps.store, resource, outcome);
      if (generation !== getGeneration()) return;
      refusals.set(uid, { uid, outcome, reason, since: refusals.get(uid)?.since ?? new Date(now()).toISOString() });
      deps.log(`[provisioning] ❌ not mirroring ${uid}: ${reason}`);
    } else if (outcome !== "chat-not-ready") refusals.delete(uid);
  }

  const mirrors: KeyedRetryQueue = createKeyedRetryQueue({
    concurrency: PROVISIONING_SYNC_CONCURRENCY,
    now,
    retryDelayMs,
    process: async (uid) => {
      const generation = getGeneration();
      const resource = cache.get(uid);
      if (resource === undefined) refusals.delete(uid);
      else {
        const outcome = await mirrorUserProvisioning(deps, resource);
        if (generation !== getGeneration()) return;
        await recordMirror(resource, outcome, generation);
      }
    },
    onError: (uid, error, attempts) => {
      counters.mirrors.failed += 1;
      deps.log(`[provisioning] ⚠ could not mirror ${uid} (attempt ${attempts}): ${errorMessage(error)}; retrying`);
    },
  });

  return { mirrors, refusals };
}

export function createProvisioningSync(deps: ProvisioningSyncDeps): ProvisioningSync {
  const now = deps.now ?? Date.now;
  const random = deps.random ?? Math.random;
  const retry = deps.retry ?? PROVISIONING_SYNC_RETRY;
  const retryDelayMs = (attempts: number) => backoffDelayMs(attempts, retry, random);
  const cache = new Map<string, UserProvisioning>();
  const counters = emptyCounters();
  let activeGeneration = 0;
  let stopCurrent: (() => void) | null = null;
  let snapshotGate = createDeferred();

  function remember(resource: UserProvisioning): void {
    if (newer(resource, cache.get(resource.uid))) cache.set(resource.uid, resource);
  }

  function forget(uid: string, resourceVersion: string): void {
    const seen = cache.get(uid);
    if (seen === undefined || compareResourceVersions(seen.resourceVersion, resourceVersion) > 0) return;
    cache.delete(uid);
    specs.enqueue(uid);
  }

  async function writeSpec(uid: string): Promise<SpecWriteOutcome> {
    const generation = activeGeneration;
    const user = await deps.store.users.records.get(uid);
    if (generation !== activeGeneration || user === null || !user.admitted || !user.slug) return "not-admitted";
    if (userBeingErased(user)) return "being-erased";
    const spec = await readDesiredProvisioningSpec(deps, uid, cache);
    if (generation !== activeGeneration) return "unchanged";
    const seen = cache.get(uid);
    if (seen !== undefined && sameProvisioningSpec(seen.spec, spec)) return "unchanged";
    const written = await deps.client.putProvisioning(uid, spec, { sourceRevision: user.revision });
    if (generation !== activeGeneration) return written.outcome;
    remember(written.resource);
    if (written.outcome !== "unchanged") {
      deps.log(`[provisioning] ${written.outcome} the spec of ${uid} at generation ${written.resource.generation}`);
    }
    return written.outcome;
  }

  const lastWrite = new Map<string, SpecWriteOutcome | "failed">();
  const failures = new Map<string, SpecWriteFailure>();
  const specs: KeyedRetryQueue = createKeyedRetryQueue({
    concurrency: PROVISIONING_SYNC_CONCURRENCY,
    now,
    retryDelayMs,
    process: async (uid) => {
      const generation = activeGeneration;
      const outcome = await writeSpec(uid);
      if (generation !== activeGeneration) return;
      counters.specWrites[outcome] += 1;
      lastWrite.set(uid, outcome);
      failures.delete(uid);
    },
    onError: (uid, error, attempts) => {
      counters.specWrites.failed += 1;
      lastWrite.set(uid, "failed");
      failures.set(uid, { uid, reason: errorMessage(error), attempts, since: failures.get(uid)?.since ?? new Date(now()).toISOString() });
      deps.log(`[provisioning] ⚠ could not write the spec of ${uid} (attempt ${attempts}): ${errorMessage(error)}; retrying`);
    },
  });

  const getGeneration = () => activeGeneration;
  const { mirrors, refusals } = createMirrorQueue({ deps, cache, counters, now, retryDelayMs, getGeneration });
  const { deletes, deleteOrphans } = createProvisioningDeleter({ deps, cache, counters, specs, now, retryDelayMs, getGeneration });

  async function runBackfill(termSnapshot: Promise<void>, isCurrent?: () => boolean): Promise<BackfillSummary> {
    await termSnapshot;
    if (isCurrent && !isCurrent()) throw new BackfillStoppedError();
    const admitted = await deps.store.users.records.listAdmitted();
    if (isCurrent && !isCurrent()) throw new BackfillStoppedError();
    const uids = admitted.map((user) => user.uid);
    for (const uid of uids) {
      lastWrite.delete(uid);
      specs.enqueue(uid);
    }
    await specs.attempted(uids);
    if (isCurrent && !isCurrent()) throw new BackfillStoppedError();
    const outcomes = uids.map((uid) => lastWrite.get(uid));
    return {
      users: uids.length,
      written: outcomes.filter((outcome) => outcome === "created" || outcome === "changed").length,
      unchanged: outcomes.filter((outcome) => outcome === "unchanged").length,
      failed: outcomes.filter((outcome) => outcome === "failed").length,
    };
  }

  function backfill(): Promise<BackfillSummary> {
    return runBackfill(snapshotGate.promise);
  }

  async function resync(): Promise<void> {
    const generation = activeGeneration;
    await snapshotGate.promise;
    if (generation !== activeGeneration) return;
    for (const user of await deps.store.users.records.listAdmitted()) {
      if (generation !== activeGeneration) return;
      specs.enqueue(user.uid);
    }
    for (const uid of refusals.keys()) mirrors.enqueue(uid);
    await deleteOrphans();
  }

  return {
    counters,
    readiness(uid) {
      const ready = cache.get(uid)?.status.conditions.find((condition) => condition.type === "Ready");
      return ready === undefined ? null : { status: ready.status, reason: ready.reason };
    },
    observed: (uid) => cache.get(uid),
    markDirty: (uid) => specs.enqueue(uid),
    deleteProvisioning: (uid) => deleteBetweenSpecWrites(deps, specs, cache, uid),
    specFailures: () => [...failures.values()],
    mirrorRefusals: () => [...refusals.values()].filter((refusal) => cache.has(refusal.uid)),
    resync,
    writeSpec,
    backfill,
    snapshotLoaded: () => snapshotGate.promise,
    start() {
      stopCurrent?.();
      const generation = ++activeGeneration;
      const termGate = createDeferred();
      snapshotGate = termGate;
      specs.reset();
      mirrors.reset();
      deletes.reset();
      const isCurrent = () => generation === activeGeneration;
      const watch = startProvisioningSyncWatch(deps, {
        cache,
        counters,
        specs,
        mirrors,
        deletes,
        remember,
        forget,
        onSnapshotReady: termGate.resolve,
        deleteOrphans,
        random,
        isCurrent,
      });
      const subscriptions = subscribeUserWatches(deps, cache, { specs, deletes }, isCurrent);
      void runJournaledBackfill(
        deps.store,
        () => runBackfill(termGate.promise, isCurrent),
        now,
        (error) => error instanceof BackfillStoppedError,
      ).then(
        ({ journaled, result }) => {
          if (!isCurrent()) return;
          deps.log(
            `[provisioning] spec backfill finished${journaled ? " and journaled" : ""}: ${result.users} admitted users, ${result.written} written, ${result.unchanged} unchanged, ${result.failed} failed and retrying`,
          );
        },
        (error: unknown) => {
          if (!isCurrent()) return;
          deps.log(`[provisioning] ❌ spec backfill failed: ${errorMessage(error)}; the next start resumes it`);
        },
      );
      const resyncTimer = setInterval(() => {
        if (!isCurrent()) return;
        resync().catch((error: unknown) => {
          if (isCurrent()) deps.log(`[provisioning] ⚠ periodic resync failed: ${errorMessage(error)}; the next one retries`);
        });
      }, deps.resyncMs ?? PROVISIONING_SYNC_RESYNC_MS);
      resyncTimer.unref?.();
      let stopped = false;
      const stop = () => {
        if (stopped) return;
        stopped = true;
        if (stopCurrent === stop) stopCurrent = null;
        if (activeGeneration === generation) activeGeneration += 1;
        clearInterval(resyncTimer);
        watch.stop();
        specs.stop();
        mirrors.stop();
        deletes.stop();
        cache.clear();
        failures.clear();
        refusals.clear();
        lastWrite.clear();
        counters.watchConnected = false;
        termGate.resolve();
        snapshotGate = createDeferred();
        for (const subscription of subscriptions) void subscription.close();
      };
      stopCurrent = stop;
      return stop;
    },
  };
}
