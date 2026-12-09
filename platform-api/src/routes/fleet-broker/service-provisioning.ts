import { chatReady, mirroredState, type MirroredState } from "@octogee/core/provisioning-mirror";
import {
  createProvisioningServiceClient,
  provisioningServiceConfigFromEnvironment,
  ProvisioningServiceError,
  type ProvisioningServiceClient,
} from "@octogee/core/provisioning-service-client";
import type {
  ChatOutputs,
  GitRepositoryRole,
  UserProvisioning,
  UserProvisioningConditionType,
} from "@octogee/shared/types/provisioning-service";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import { Router, type Response } from "express";
import { logger } from "@octogee/core/http/logging";
import { isValidUsername } from "@octogee/shared/types/identity";
import { boundGateway, requireAssignedUser } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { objectBody, runBrokered } from "./shared.js";

export const PROVISIONING_LONG_POLL_SECONDS = 15;
export const PROVISIONING_ROUTE_DEADLINE_MS = 30_000;
const RESERVED_AFTER_LONG_POLL_MS = 2_000;
const DEFAULT_RETRY_AFTER_SECONDS = 1;
const MAX_RETRY_AFTER_SECONDS = 300;
export const MIRROR_WAIT_BUDGET_MS = 10_000;

export type ProvisioningWait<T> =
  | { readonly ready: true; readonly value: T }
  | { readonly ready: false; readonly reason: string; readonly retryAfterSeconds: number; readonly refused?: true };

export type ProvisioningGitRepository = GitRepositoryRole | "system-config";

export interface RouteBudget {
  readonly signal: AbortSignal;
  remainingMs(): number;
}

export function routeBudget(totalMs = PROVISIONING_ROUTE_DEADLINE_MS, now: () => number = Date.now): RouteBudget {
  const end = now() + totalMs;
  return { signal: AbortSignal.timeout(totalMs), remainingMs: () => Math.max(0, end - now()) };
}

export interface ReadyChat {
  readonly slug: string;
  readonly chat: ChatOutputs;
  readonly resource: UserProvisioning;
}

export interface ProvisioningServiceReader {
  chat(uid: string, budget: RouteBudget, options?: { longPoll: boolean }): Promise<ProvisioningWait<ReadyChat>>;
  git(uid: string, repository: ProvisioningGitRepository | null, budget: RouteBudget): Promise<ProvisioningWait<void>>;
  agentChatToken(uid: string, budget: RouteBudget): Promise<ProvisioningWait<string>>;
}

export type ProvisioningServiceBridgeClient =
  Pick<ProvisioningServiceClient, "getProvisioning" | "getCredential">
  & Partial<Pick<ProvisioningServiceClient, "listProvisionings" | "watchProvisionings">>;

export interface ProvisioningServiceReaderDeps {
  readonly client: ProvisioningServiceBridgeClient;
  readonly now?: () => number;
  readonly longPollSeconds?: number;
}

export interface NotReadyAnswer {
  readonly route: string;
  readonly uid?: string;
  readonly slug?: string;
}

function clampSeconds(seconds: number): number {
  return Math.min(Math.max(Math.ceil(seconds), 1), MAX_RETRY_AFTER_SECONDS);
}

export function respondProvisioningPending(
  res: Response,
  answer: NotReadyAnswer,
  wait: { reason: string; retryAfterSeconds: number },
): void {
  logger.warn("provisioning service: answering not ready", { ...answer, reason: wait.reason, retryAfterSeconds: wait.retryAfterSeconds });
  res.set("Retry-After", String(wait.retryAfterSeconds)).status(503).json({ error: "provisioning_pending", reason: wait.reason });
}

export function respondProvisioningNotReady(
  res: Response,
  answer: NotReadyAnswer,
  wait: Extract<ProvisioningWait<unknown>, { ready: false }>,
): void {
  if (wait.refused !== true) {
    respondProvisioningPending(res, answer, wait);
    return;
  }
  logger.error("provisioning service: refusing the request, which no retry can finish", { ...answer, reason: wait.reason });
  res.status(422).json({ error: "provisioning_refused", reason: wait.reason });
}

function provisioningUnavailable(uid: string, error: unknown): ProvisioningWait<never> {
  if (error instanceof ProvisioningServiceError && error.code === "aborted") {
    logger.error("provisioning service: route deadline passed before response", { uid });
    return { ready: false, reason: "ProvisioningServiceTimeout", retryAfterSeconds: DEFAULT_RETRY_AFTER_SECONDS };
  }
  if (!(error instanceof ProvisioningServiceError) || !error.transient) throw error;
  logger.error("provisioning service: unavailable", { uid, err: error });
  return {
    ready: false,
    reason: "ProvisioningServiceUnavailable",
    retryAfterSeconds: error.retryAfterMs === null ? DEFAULT_RETRY_AFTER_SECONDS : clampSeconds(error.retryAfterMs / 1000),
  };
}

function provisioningNotFound(uid: string): ProvisioningWait<never> {
  logger.error("provisioning service: no provisioning resource exists for the user", { uid });
  return { ready: false, reason: "NotProvisioned", retryAfterSeconds: DEFAULT_RETRY_AFTER_SECONDS };
}

export function createProvisioningServiceReader(deps: ProvisioningServiceReaderDeps): ProvisioningServiceReader {
  const now = deps.now ?? Date.now;
  const longPollSeconds = deps.longPollSeconds ?? PROVISIONING_LONG_POLL_SECONDS;

  function notReady(reason: string, resource: UserProvisioning | null): Extract<ProvisioningWait<never>, { ready: false }> {
    const nextAttemptAt = resource?.status.work.nextAttemptAt;
    const due = nextAttemptAt ? Date.parse(nextAttemptAt) - now() : Number.NaN;
    return {
      ready: false,
      reason,
      retryAfterSeconds: Number.isFinite(due) && due > 0 ? clampSeconds(due / 1000) : DEFAULT_RETRY_AFTER_SECONDS,
    };
  }

  function longPollFor(budget: RouteBudget): number {
    return Math.min(longPollSeconds, Math.floor((budget.remainingMs() - RESERVED_AFTER_LONG_POLL_MS) / 1000));
  }

  async function relistCursorAndRecheck(
    uid: string,
    budget: RouteBudget,
  ): Promise<{ resource: UserProvisioning } | { cursor: string }> {
    const listed = await deps.client.listProvisionings!({ limit: 1 }, { signal: budget.signal });
    const found = await deps.client.getProvisioning(uid, { signal: budget.signal });
    return found !== null ? { resource: found } : { cursor: listed.resourceVersion };
  }

  async function watchProvisioningPage(
    cursor: string,
    timeoutSeconds: number,
  ): Promise<
    | { kind: "page"; page: Awaited<ReturnType<NonNullable<ProvisioningServiceBridgeClient["watchProvisionings"]>>> }
    | { kind: "expired" }
  > {
    try {
      const page = await deps.client.watchProvisionings!({ resourceVersion: cursor, timeoutSeconds });
      return { kind: "page", page };
    } catch (error) {
      if (error instanceof ProvisioningServiceError && error.status === 410) return { kind: "expired" };
      throw error;
    }
  }

  async function waitForMissingResource(uid: string, budget: RouteBudget): Promise<UserProvisioning | null> {
    if (!deps.client.listProvisionings || !deps.client.watchProvisionings) return null;
    const initial = await relistCursorAndRecheck(uid, budget);
    if ("resource" in initial) return initial.resource;
    let cursor = initial.cursor;
    let relistedOnExpired = false;
    while (!budget.signal.aborted) {
      const timeoutSeconds = longPollFor(budget);
      if (timeoutSeconds < 1) return null;
      const result = await watchProvisioningPage(cursor, timeoutSeconds);
      if (result.kind === "expired") {
        if (relistedOnExpired) return null;
        relistedOnExpired = true;
        const refreshed = await relistCursorAndRecheck(uid, budget);
        if ("resource" in refreshed) return refreshed.resource;
        cursor = refreshed.cursor;
        continue;
      }
      cursor = result.page.resourceVersion;
      const match = result.page.items.find((item) => item.uid === uid);
      if (match) return match;
      if (result.page.items.length === 0 && (result.page.deleted?.length ?? 0) === 0) return null;
    }
    return null;
  }

  async function current(
    uid: string,
    budget: RouteBudget,
    longPoll = true,
  ): Promise<{ resource: UserProvisioning } | { wait: ProvisioningWait<never> }> {
    const { signal } = budget;
    try {
      let resource = await deps.client.getProvisioning(uid, { signal });
      if (resource === null && longPoll && longPollFor(budget) >= 1) {
        resource = await waitForMissingResource(uid, budget);
      }
      const timeoutSeconds = longPoll ? longPollFor(budget) : 0;
      if (resource !== null && resource.status.observedGeneration < resource.generation && timeoutSeconds >= 1) {
        resource = await deps.client.getProvisioning(uid, { waitForGeneration: resource.generation, timeoutSeconds, signal });
      }
      if (resource === null) return { wait: provisioningNotFound(uid) };
      return { resource };
    } catch (error) {
      return { wait: provisioningUnavailable(uid, error) };
    }
  }

  function pending(uid: string, resource: UserProvisioning, type: UserProvisioningConditionType): ProvisioningWait<never> {
    if (resource.status.observedGeneration < resource.generation) return notReady("GenerationNotObserved", resource);
    const reason = resource.status.conditions.find((candidate) => candidate.type === type)?.reason ?? `${type}Unknown`;
    if (resource.status.work.state === "parked") {
      logger.error("provisioning service: user provisioning is parked", { uid, reason });
      return { ...notReady(reason, resource), refused: true };
    }
    return notReady(reason, resource);
  }

  function observed(resource: UserProvisioning, type: UserProvisioningConditionType): boolean {
    return resource.status.observedGeneration >= resource.generation &&
      resource.status.conditions.some((candidate) => candidate.type === type && candidate.status === "True");
  }

  function carries(resource: UserProvisioning, repository: ProvisioningGitRepository): boolean {
    return repository === "system-config"
      ? resource.spec.git.systemConfigRepository
      : resource.spec.git.repositories.includes(repository);
  }

  return {
    async chat(uid, budget, options) {
      const read = await current(uid, budget, options?.longPoll ?? true);
      if ("wait" in read) return read.wait;
      const chat = observed(read.resource, "ChatReady") ? chatReady(read.resource) : null;
      if (chat === null) return pending(uid, read.resource, "ChatReady");
      return { ready: true, value: { slug: read.resource.spec.slug, chat, resource: read.resource } };
    },

    async git(uid, repository, budget) {
      const read = await current(uid, budget);
      if ("wait" in read) return read.wait;
      if (repository !== null && !carries(read.resource, repository)) {
        logger.error("provisioning service: user spec carries no such repository", { uid, repository });
        return notReady("RepositoryNotInSpec", null);
      }
      if (!observed(read.resource, "GitReady")) return pending(uid, read.resource, "GitReady");
      return { ready: true, value: undefined };
    },

    async agentChatToken(uid, budget) {
      let credential: Awaited<ReturnType<ProvisioningServiceBridgeClient["getCredential"]>>;
      try {
        credential = await deps.client.getCredential(uid, "agent-chat-token", { signal: budget.signal });
      } catch (error) {
        if (error instanceof ProvisioningServiceError && error.status === 404) return provisioningNotFound(uid);
        return provisioningUnavailable(uid, error);
      }
      if (credential === null) {
        logger.error("provisioning service: user agent chat token is not issued", { uid });
        return { ready: false, reason: "CredentialsNotIssued", retryAfterSeconds: DEFAULT_RETRY_AFTER_SECONDS };
      }
      return { ready: true, value: credential.value };
    },
  };
}

export function provisioningServiceFromEnvironment(env: NodeJS.ProcessEnv): ProvisioningServiceReader | null {
  const config = provisioningServiceConfigFromEnvironment(env);
  if (config === null) return null;
  return createProvisioningServiceReader({
    client: createProvisioningServiceClient({ ...config, retry: { attempts: 1, baseDelayMs: 0, maxDelayMs: 0 } }),
  });
}

const MIRROR_REFUSAL_REASONS: Readonly<Record<Exclude<MirroredState["state"], "mirrored" | "pending">, string>> = {
  "user-missing": "UserMissing",
  "slug-mismatch": "SlugMismatch",
  "being-erased": "UserBeingErased",
  "chat-id-mismatch": "ChatAccountMismatch",
};

async function waitForMirroredState(
  store: PlatformStateStore,
  resource: UserProvisioning,
  chat: ChatOutputs,
  budget: RouteBudget,
  maxWaitMs = MIRROR_WAIT_BUDGET_MS,
): Promise<MirroredState> {
  const initial = await mirroredState(store, resource, chat);
  if (initial.state !== "pending") return initial;
  const waitMs = Math.min(budget.remainingMs(), maxWaitMs);
  if (waitMs <= 0 || budget.signal.aborted) return initial;
  let watchFn: PlatformStateStore["watch"] | undefined;
  try {
    watchFn = typeof store.watch === "function" ? store.watch.bind(store) : undefined;
  } catch {
    return initial;
  }
  if (!watchFn) return initial;

  return new Promise<MirroredState>((resolve) => {
    const subscriptions: Array<{ close(): Promise<void> }> = [];
    let settled = false;
    let checking = false;
    let recheck = false;

    const finish = (state: MirroredState): void => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      budget.signal.removeEventListener("abort", onAbort);
      for (const sub of subscriptions) void sub.close().catch(() => undefined);
      resolve(state);
    };

    const onAbort = () => finish({ state: "pending" });

    const triggerCheck = (): void => {
      if (settled) return;
      if (checking) {
        recheck = true;
        return;
      }
      checking = true;
      void (async () => {
        try {
          do {
            recheck = false;
            const current = await mirroredState(store, resource, chat);
            if (current.state !== "pending") {
              finish(current);
              return;
            }
          } while (recheck && !settled);
        } catch (err) {
          logger.warn("provisioning mirror watch recheck failed", { uid: resource.uid, err });
        } finally {
          checking = false;
        }
      })();
    };

    const timer = setTimeout(() => finish({ state: "pending" }), waitMs);
    budget.signal.addEventListener("abort", onAbort, { once: true });

    const listener = {
      onEvent: () => triggerCheck(),
      onError: () => undefined,
    };

    const watchRequests = [
      { aggregate: "builders" as const, filter: { uid: resource.uid } },
      { aggregate: "workspaces" as const, filter: { ownerUid: resource.uid } },
      { aggregate: "workspaceMembers" as const, filter: { workspaceSlug: resource.spec.slug, uid: resource.uid } },
      { aggregate: "workspaceChannels" as const, filter: { workspaceSlug: resource.spec.slug } },
      { aggregate: "agentIdentities" as const, filter: { uid: resource.uid } },
    ];
    for (const req of watchRequests) {
      try {
        subscriptions.push(watchFn(req as never, listener as never));
      } catch {
        continue;
      }
    }
    if (subscriptions.length === 0) {
      finish({ state: "pending" });
      return;
    }
    triggerCheck();
  });
}

export async function mirroredChat(
  uid: string,
  provisioningService: ProvisioningServiceReader,
  store: PlatformStateStore,
  budget: RouteBudget = routeBudget(),
  mirrorWaitMs = MIRROR_WAIT_BUDGET_MS,
): Promise<ProvisioningWait<void>> {
  const wait = await provisioningService.chat(uid, budget);
  if (!wait.ready) return wait;
  const mirrored = await waitForMirroredState(store, wait.value.resource, wait.value.chat, budget, mirrorWaitMs);
  if (mirrored.state === "mirrored") return { ready: true, value: undefined };
  if (mirrored.state === "pending") return { ready: false, reason: "WaitingForMirror", retryAfterSeconds: DEFAULT_RETRY_AFTER_SECONDS };
  const refused = mirrored as Extract<MirroredState, { detail: string }>;
  const reason = MIRROR_REFUSAL_REASONS[refused.state];
  logger.error("provisioning service: the mirror refuses this user, so its mount cannot finish", { uid, reason, detail: refused.detail });
  return { ready: false, reason, retryAfterSeconds: DEFAULT_RETRY_AFTER_SECONDS, refused: true };
}

async function serviceProvisioningReadiness(
  uid: string,
  provisioningService: ProvisioningServiceReader,
  store: PlatformStateStore,
  mirrorWaitMs = MIRROR_WAIT_BUDGET_MS,
): Promise<ProvisioningWait<void>> {
  const budget = routeBudget();
  const chat = await mirroredChat(uid, provisioningService, store, budget, mirrorWaitMs);
  if (!chat.ready) return chat;
  return provisioningService.git(uid, null, budget);
}

export function serviceRouteConfigured<T>(res: Response, route: string, dependency: T | null): dependency is T {
  if (dependency !== null) return true;
  logger.error("gateway provisioning route called while the platform is not configured with the provisioning service", { route });
  res.status(409).json({ error: "provisioning_service_not_configured" });
  return false;
}

export function installServiceProvisioningRoutes(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  const { store } = deps;

  router.post("/provisioning-readiness", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const { provisioningService } = deps;
    if (!serviceRouteConfigured(res, "provisioning-readiness", provisioningService)) return;
    await runBrokered(res, async () => {
      const answer = await serviceProvisioningReadiness(assigned.uid, provisioningService, store, deps.mirrorWaitMs);
      if (!answer.ready) {
        respondProvisioningNotReady(res, { route: "provisioning-readiness", uid: assigned.uid }, answer);
        return;
      }
      res.status(204).end();
    });
  });

  router.post("/git-key", async (req, res) => {
    const assigned = await requireAssignedUser(store, req, res);
    if (!assigned) return;
    const { provisioningService } = deps;
    if (!serviceRouteConfigured(res, "git-key", provisioningService)) return;
    res.status(204).end();
  });

  router.post("/git-key/release", async (req, res) => {
    const bound = boundGateway(req, res);
    if (!bound) return;
    const { slug } = objectBody(req);
    if (!isValidUsername(slug)) {
      res.status(400).json({ error: "invalid_slug" });
      return;
    }
    const { provisioningService } = deps;
    if (!serviceRouteConfigured(res, "git-key/release", provisioningService)) return;
    res.status(204).end();
  });
}
