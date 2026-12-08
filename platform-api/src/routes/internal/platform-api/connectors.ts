import { randomUUID } from "node:crypto";
import type { Router } from "express";
import { getConnector } from "@octogee/core/connectors";
import { ConnectorTokenReadError, getFreshAccessTokenFromStore as defaultGetFreshAccessToken, readConnectorAccessToken } from "@octogee/core/connectors/connector-tokens";
import { githubListRepos } from "@octogee/core/git-host/github";
import { isValidUsername } from "@octogee/shared/types/identity";
import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import type {
  ConnectFlowKind,
  ConnectFlowOutcome,
  ConnectorIntegrationInput,
  PlatformStateRepositories,
} from "@octogee/core/platform-state";
import type { ConnectorCaptureMethod, IntegrationStatus } from "@octogee/shared/types/connectors";
import {
  asyncRoute,
  ERR_NOT_FOUND,
  hasTransactionSupport,
  isNonEmptyString,
  isNullableNumber,
  isNullableString,
  isPlainObject,
  isSafeUid,
  param,
  parseNullableTimeInput,
  type PlatformStateApiDeps,
} from "./shared.js";

const VALID_INTEGRATION_STATUSES: ReadonlySet<string> = new Set<IntegrationStatus>([
  "connected",
  "disconnected",
  "error",
  "pending",
]);
const VALID_CAPTURE_METHODS: ReadonlySet<string> = new Set<ConnectorCaptureMethod>([
  "oauth-web",
  "device",
  "pat",
  "fields",
  "local-pairing",
]);
const VALID_FLOW_KINDS: ReadonlySet<string> = new Set<ConnectFlowKind>([
  "oauth-web",
  "device",
  "local-pairing",
]);
const VALID_FLOW_OUTCOMES: ReadonlySet<string> = new Set<ConnectFlowOutcome>([
  "connected",
  "cancelled",
  "failed",
]);

function parseStringArray(raw: unknown): string[] | null {
  if (raw === undefined) return [];
  if (!Array.isArray(raw)) return null;
  return raw.every((item): item is string => typeof item === "string") ? raw : null;
}

function parseCaptureMethod(raw: unknown): ConnectorCaptureMethod | null | undefined {
  if (raw === undefined || raw === null) return null;
  return typeof raw === "string" && VALID_CAPTURE_METHODS.has(raw) ? (raw as ConnectorCaptureMethod) : undefined;
}

function parseConnectorPutInput(
  uid: string,
  connectorId: string,
  body: unknown,
): ConnectorIntegrationInput | null {
  if (!isPlainObject(body)) return null;
  if (typeof body.status !== "string" || !VALID_INTEGRATION_STATUSES.has(body.status)) return null;
  const scopes = parseStringArray(body.scopes);
  const captureMethod = parseCaptureMethod(body.captureMethod);
  const detail = body.detail ?? {};
  const accountLabel = body.accountLabel ?? null;
  const error = body.error ?? null;
  if (!scopes || captureMethod === undefined || !isPlainObject(detail) || !isNullableString(accountLabel) || !isNullableString(error)) {
    return null;
  }
  const connectedAt = parseNullableTimeInput(body.connectedAt, body.status === "connected" ? { serverNow: true } : null);
  const verifiedAt = parseNullableTimeInput(body.verifiedAt, null);
  if (connectedAt === undefined || verifiedAt === undefined) return null;

  return {
    uid,
    connectorId,
    status: body.status as IntegrationStatus,
    accountLabel,
    scopes,
    captureMethod,
    error,
    detail,
    connectedAt,
    verifiedAt,
    updatedAt: { serverNow: true },
  };
}

function parseCreateConnectFlow(uid: string, body: unknown, nowMs: number) {
  if (!isPlainObject(body) || !isNonEmptyString(body.connectorId)) return null;
  if (typeof body.kind !== "string" || !VALID_FLOW_KINDS.has(body.kind)) return null;
  if (typeof body.expireAt !== "number" || !Number.isFinite(body.expireAt)) return null;
  const requestedScopes = parseStringArray(body.requestedScopes);
  const codeVerifier = body.codeVerifier ?? null;
  const encryptedDeviceCode = body.encryptedDeviceCode ?? null;
  if (!requestedScopes || !isNullableString(codeVerifier) || !isNullableString(encryptedDeviceCode)) return null;
  const createdAt = typeof body.createdAt === "number" && Number.isFinite(body.createdAt) ? body.createdAt : nowMs;
  const flowId = isNonEmptyString(body.flowId) ? body.flowId.trim() : randomUUID();

  return {
    flowId,
    uid,
    connectorId: body.connectorId.trim(),
    kind: body.kind as ConnectFlowKind,
    requestedScopes,
    codeVerifier,
    encryptedDeviceCode,
    createdAt,
    expireAt: body.expireAt,
  };
}

function parsePatchConnectFlow(body: unknown): { consumedAt?: number | null; outcome?: ConnectFlowOutcome | null } | null {
  if (!isPlainObject(body)) return null;
  const patch: { consumedAt?: number | null; outcome?: ConnectFlowOutcome | null } = {};
  if ("consumedAt" in body) {
    if (!isNullableNumber(body.consumedAt)) return null;
    patch.consumedAt = body.consumedAt;
  }
  if ("outcome" in body) {
    if (body.outcome !== null && (typeof body.outcome !== "string" || !VALID_FLOW_OUTCOMES.has(body.outcome))) {
      return null;
    }
    patch.outcome = body.outcome as ConnectFlowOutcome | null;
  }
  return Object.keys(patch).length > 0 ? patch : null;
}

function mountConnectorRoutes(router: Router, deps: PlatformStateApiDeps): void {
  const { store } = deps;

  router.get("/users/:uid/connectors", asyncRoute(async (req, res) => {
    const items = await store.users.connectorIntegrations.list(param(req, "uid"));
    res.json({ items });
  }));

  router.get("/users/:uid/connectors/:connectorId", asyncRoute(async (req, res) => {
    const record = await store.users.connectorIntegrations.get(param(req, "uid"), param(req, "connectorId"));
    if (!record) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(record);
  }));

  router.put("/users/:uid/connectors/:connectorId", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const connectorId = param(req, "connectorId");
    const input = parseConnectorPutInput(uid, connectorId, req.body);
    if (!input) {
      res.status(400).json({ error: "invalid_connector_input" });
      return;
    }
    await store.users.connectorIntegrations.put(input);
    const saved = await store.users.connectorIntegrations.get(uid, connectorId);
    res.json(saved);
  }));

  router.delete("/users/:uid/connectors/:connectorId", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const connectorId = param(req, "connectorId");
    await store.secrets.delete(uid, connectorId);
    await store.users.connectorIntegrations.put({
      uid,
      connectorId,
      status: "disconnected",
      accountLabel: null,
      scopes: [],
      captureMethod: null,
      error: null,
      detail: {},
      connectedAt: null,
      verifiedAt: null,
      updatedAt: { serverNow: true },
    });
    res.status(204).end();
  }));

  router.post("/users/:uid/connectors/:connectorId/fresh-token", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const connectorId = param(req, "connectorId");
    const def = getConnector(connectorId);
    if (!def) {
      res.status(404).json({ error: "unknown_connector" });
      return;
    }
    if (!hasTransactionSupport(store)) {
      res.status(501).json({ error: "transactions_unsupported" });
      return;
    }
    const getFreshToken = deps.getFreshAccessToken ?? defaultGetFreshAccessToken;
    const fresh = await getFreshToken(store, uid, def);
    if (!fresh.ok) {
      res.status(fresh.reason === "reauth_required" ? 409 : 404).json({ error: fresh.reason });
      return;
    }
    const [integration, secret] = await Promise.all([
      store.users.connectorIntegrations.get(uid, connectorId),
      store.secrets.get(uid, connectorId),
    ]);
    const expiresAtRaw = secret?.kind === "connector" ? secret.detail.expiresAt : undefined;
    const expiresAt = typeof expiresAtRaw === "number" && Number.isFinite(expiresAtRaw) ? expiresAtRaw : null;
    res.set("Cache-Control", "no-store");
    res.json({
      accessToken: fresh.accessToken,
      expiresAt,
      scopes: integration?.scopes ?? [],
    });
  }));
}

function mountConnectFlowRoutes(router: Router, store: PlatformStateRepositories, now: () => number): void {
  router.post("/users/:uid/connect-flows", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    const flow = parseCreateConnectFlow(uid, req.body, now());
    if (!flow) {
      res.status(400).json({ error: "invalid_connect_flow" });
      return;
    }
    await store.users.connectFlows.create(flow);
    const created = await store.users.connectFlows.get(flow.flowId);
    res.status(201).json(created ?? { ...flow, consumedAt: null, outcome: null });
  }));

  router.get("/connect-flows/:flowId", asyncRoute(async (req, res) => {
    const flow = await store.users.connectFlows.get(param(req, "flowId"));
    if (!flow) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(flow);
  }));

  router.patch("/connect-flows/:flowId", asyncRoute(async (req, res) => {
    const flowId = param(req, "flowId");
    const progress = parsePatchConnectFlow(req.body);
    if (!progress) {
      res.status(400).json({ error: "invalid_connect_flow_patch" });
      return;
    }
    await store.users.connectFlows.update(flowId, progress);
    const updated = await store.users.connectFlows.get(flowId);
    if (!updated) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(updated);
  }));
}

async function listGithubReposForOwner(uid: string, builderSlug: string) {
  const token = await readConnectorAccessToken(uid, "github", { kind: "owner-runtime", builderSlug });
  return token ? githubListRepos(token) : null;
}

function mountGithubRepositoryRead(router: Router, deps: PlatformStateApiDeps): void {
  router.get("/users/:uid/github-repos", asyncRoute(async (req, res) => {
    const uid = param(req, "uid");
    if (!isSafeUid(uid)) {
      res.status(400).json({ error: "invalid_uid" });
      return;
    }
    const user = await deps.store.users.records.get(uid);
    if (!user || !isValidUsername(user.slug) || !accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle })) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    try {
      const result = await (deps.listGithubReposForOwner ?? listGithubReposForOwner)(uid, user.slug);
      if (!result) {
        res.status(422).json({ error: "github_not_connected" });
        return;
      }
      res.set("Cache-Control", "private, no-store").json(result);
    } catch (error) {
      if (error instanceof ConnectorTokenReadError && error.errorCode === "reauth_required") {
        res.status(422).json({ error: "github_reauth_required" });
        return;
      }
      throw error;
    }
  }));
}

export function mountPlatformConnectorRoutes(router: Router, deps: PlatformStateApiDeps): void {
  mountConnectorRoutes(router, deps);
  mountGithubRepositoryRead(router, deps);
  mountConnectFlowRoutes(router, deps.store, deps.now ?? Date.now);
}
