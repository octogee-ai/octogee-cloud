import * as crypto from "node:crypto";
import { readFile } from "node:fs/promises";
import { request as httpsRequest } from "node:https";
import type { OutgoingHttpHeaders } from "node:http";
import express, { type NextFunction, type Request, type Response, type Router } from "express";

import { isWellFormedServiceAccountJwt } from "@octogee/core/http/security";
import {
  createOperatorKeyIdentityProvider,
  type IdentityProvider,
} from "@octogee/core/identity-provider";
import { K8S_SA_TOKEN_HEADER } from "@octogee/core/internal-fetch";
import {
  FundedBudgetConflictError,
  type ModelBrokerUsageLedger as PlatformUsageLedger,
} from "@octogee/core/model-broker-usage-ledger";
import type { FundedBudget, FundedBudgetUnlockStep } from "@octogee/core/model-broker/budget";
import type { OwnerModelBrokerGrant } from "@octogee/core/model-broker/limits";
import type { ModelBrokerRailRegistry } from "@octogee/core/model-broker/rails";

const DEFAULT_CONTROL_AUDIENCE = "octogee-api";
const DEFAULT_CONTROL_NAMESPACE = "octogee";
const DEFAULT_ALLOWED_SERVICE_ACCOUNTS = [
  "octogee-api",
  "octogee-glm-controller",
  "octogee-cron",
];
const DEFAULT_FUNDED_BUDGET_COLLECTION = "model_broker_funded_budgets";
const DEFAULT_FUNDED_BUDGET_RETENTION_MS = 180 * 24 * 60 * 60 * 1000;
const DEFAULT_TOKEN_REVIEW_CACHE_TTL_MS = 30_000;
const MAX_TOKEN_REVIEW_CACHE_ENTRIES = 1_000;
const IN_CLUSTER_IDENTITY_TOKEN_PATH = "/var/run/secrets/kubernetes-api/token";
const IN_CLUSTER_IDENTITY_CA_PATH = "/var/run/secrets/kubernetes-api/ca.crt";
const FALLBACK_SA_TOKEN_PATH = "/var/run/secrets/kubernetes.io/serviceaccount/token";
const FALLBACK_SA_CA_PATH = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt";

export type ControlServiceAccountReview =
  | { authenticated: false }
  | {
      authenticated: true;
      namespace: string;
      saName: string;
      audiences: readonly string[];
    };

export type ServiceAccountTokenReviewer = (token: string) => Promise<ControlServiceAccountReview>;

export interface ControlRoutesLogger {
  info(message: string, fields?: Record<string, unknown>): void;
  error(message: string, fields?: Record<string, unknown>): void;
}

export interface LlmBrokerControlRoutesDeps {
  readonly ledger: PlatformUsageLedger;
  readonly rails: ModelBrokerRailRegistry;
  readonly env: Readonly<Record<string, string | undefined>>;
  readonly now?: () => number;
  readonly onGrantChanged?: (ownerUid: string) => void;
  readonly logger?: ControlRoutesLogger;
  readonly reviewServiceAccountToken?: ServiceAccountTokenReviewer;
  readonly operatorIdentity?: IdentityProvider | null;
}

class BadRequestError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "BadRequestError";
  }
}

function timingSafeEqualString(a: string, b: string): boolean {
  const aBuf = Buffer.from(a, "utf8");
  const bBuf = Buffer.from(b, "utf8");
  if (aBuf.length !== bBuf.length) return false;
  return crypto.timingSafeEqual(aBuf, bBuf);
}

function bearerToken(req: Request): string | null {
  const auth = req.get("authorization");
  if (!auth) return null;
  const [scheme, ...rest] = auth.split(" ");
  if (scheme?.toLowerCase() !== "bearer") return null;
  const token = rest.join(" ").trim();
  return token.length > 0 ? token : null;
}

function parseUsername(username: unknown): { namespace: string; saName: string } | null {
  if (typeof username !== "string") return null;
  const parts = username.split(":");
  if (parts.length !== 4 || parts[0] !== "system" || parts[1] !== "serviceaccount") return null;
  if (!parts[2] || !parts[3]) return null;
  return { namespace: parts[2], saName: parts[3] };
}

async function readFirstAvailableFile(paths: readonly string[]): Promise<string | null> {
  for (const path of paths) {
    try {
      const text = (await readFile(path, "utf8")).trim();
      if (text.length > 0) return text;
    } catch {
      continue;
    }
  }
  return null;
}

function createInClusterServiceAccountReviewer(
  env: Readonly<Record<string, string | undefined>>,
  audience: string,
  now: () => number,
): ServiceAccountTokenReviewer {
  const cache = new Map<string, { review: Extract<ControlServiceAccountReview, { authenticated: true }>; at: number }>();

  return async (token) => {
    const hash = crypto.createHash("sha256").update(token, "utf8").digest("hex");
    const cached = cache.get(hash);
    const current = now();
    if (cached && current - cached.at < DEFAULT_TOKEN_REVIEW_CACHE_TTL_MS) {
      return cached.review;
    }

    const host = env.KUBERNETES_SERVICE_HOST;
    const port = env.KUBERNETES_SERVICE_PORT;
    if (!host || !port) {
      throw new Error("Kubernetes TokenReview environment is not configured");
    }
    const reviewerToken = await readFirstAvailableFile([
      env.K8S_REVIEWER_TOKEN_PATH ?? IN_CLUSTER_IDENTITY_TOKEN_PATH,
      FALLBACK_SA_TOKEN_PATH,
    ]);
    if (!reviewerToken) {
      throw new Error("Kubernetes reviewer token unavailable");
    }
    const ca = await readFirstAvailableFile([
      env.K8S_REVIEWER_CA_PATH ?? IN_CLUSTER_IDENTITY_CA_PATH,
      FALLBACK_SA_CA_PATH,
    ]);

    const body = JSON.stringify({
      apiVersion: "authentication.k8s.io/v1",
      kind: "TokenReview",
      spec: { token, audiences: [audience] },
    });

    const response = await new Promise<{ status: number; body: unknown }>((resolve, reject) => {
      const headers: OutgoingHttpHeaders = {
        authorization: `Bearer ${reviewerToken}`,
        "content-type": "application/json",
        "content-length": Buffer.byteLength(body).toString(),
      };
      const req = httpsRequest(
        {
          method: "POST",
          hostname: host,
          port,
          path: "/apis/authentication.k8s.io/v1/tokenreviews",
          headers,
          ...(ca ? { ca } : {}),
        },
        (res) => {
          const chunks: Buffer[] = [];
          res.on("data", (chunk: Buffer) => chunks.push(chunk));
          res.on("end", () => {
            const raw = Buffer.concat(chunks).toString("utf8");
            try {
              resolve({ status: res.statusCode ?? 0, body: JSON.parse(raw) });
            } catch {
              resolve({ status: res.statusCode ?? 0, body: raw });
            }
          });
        },
      );
      req.on("error", reject);
      req.end(body);
    });

    if (response.status < 200 || response.status >= 300) {
      throw new Error(`Kubernetes TokenReview failed with status ${response.status}`);
    }

    const status = response.body && typeof response.body === "object"
      ? (response.body as { status?: Record<string, unknown> }).status
      : undefined;
    if (!status || status.authenticated !== true) return { authenticated: false };
    const audiences = Array.isArray(status.audiences)
      ? status.audiences.filter((item): item is string => typeof item === "string")
      : [];
    const user = parseUsername((status.user as { username?: unknown } | undefined)?.username);
    if (!user) return { authenticated: false };

    const review: Extract<ControlServiceAccountReview, { authenticated: true }> = {
      authenticated: true,
      namespace: user.namespace,
      saName: user.saName,
      audiences,
    };
    if (cache.size >= MAX_TOKEN_REVIEW_CACHE_ENTRIES) {
      const oldest = cache.keys().next().value;
      if (oldest !== undefined) cache.delete(oldest);
    }
    cache.set(hash, { review, at: current });
    return review;
  };
}

function resolveOperatorIdentity(
  env: Readonly<Record<string, string | undefined>>,
  override: IdentityProvider | null | undefined,
  now: () => number,
): IdentityProvider | null {
  if (override !== undefined) return override;
  const publicKey = (env.LLM_BROKER_OPERATOR_PUBLIC_KEY ?? env.FLEET_OPERATOR_PUBLIC_KEY ?? "").trim();
  return publicKey ? createOperatorKeyIdentityProvider({ publicKey, now }) : null;
}

function allowedServiceAccountsFromEnv(env: Readonly<Record<string, string | undefined>>): ReadonlySet<string> {
  const configured = (env.LLM_BROKER_CONTROL_ALLOWED_SAS ?? "")
    .split(",")
    .map((item) => item.trim())
    .filter((item) => item.length > 0);
  return new Set(configured.length > 0 ? configured : DEFAULT_ALLOWED_SERVICE_ACCOUNTS);
}

function createControlAuthMiddleware(deps: LlmBrokerControlRoutesDeps, now: () => number) {
  const audience = deps.env.LLM_BROKER_CONTROL_TOKEN_AUDIENCE?.trim()
    || deps.env.TENANT_BINDING_AUDIENCE?.trim()
    || DEFAULT_CONTROL_AUDIENCE;
  const expectedNamespace = deps.env.K8S_NAMESPACE?.trim() || DEFAULT_CONTROL_NAMESPACE;
  const allowedSas = allowedServiceAccountsFromEnv(deps.env);
  const reviewer = deps.reviewServiceAccountToken
    ?? createInClusterServiceAccountReviewer(deps.env, audience, now);
  const operatorIdentity = resolveOperatorIdentity(deps.env, deps.operatorIdentity, now);
  const staticBearer = deps.env.LLM_BROKER_CONTROL_BEARER_TOKEN?.trim() || "";

  return async (req: Request, res: Response, next: NextFunction): Promise<void> => {
    const saToken = req.get(K8S_SA_TOKEN_HEADER)?.trim();
    if (saToken) {
      if (!isWellFormedServiceAccountJwt(saToken)) {
        res.status(401).json({ error: "malformed service account token" });
        return;
      }
      let review: ControlServiceAccountReview;
      try {
        review = await reviewer(saToken);
      } catch (err) {
        deps.logger?.error("llm-broker control TokenReview failed", { err });
        res.status(503).json({ error: "control authentication unavailable" });
        return;
      }
      if (!review.authenticated || !review.audiences.includes(audience)) {
        res.status(401).json({ error: "invalid service account token" });
        return;
      }
      if (review.namespace !== expectedNamespace || !allowedSas.has(review.saName)) {
        res.status(403).json({ error: "service account is not authorized for control API" });
        return;
      }
      next();
      return;
    }

    const bearer = bearerToken(req);
    if (bearer) {
      if (staticBearer && timingSafeEqualString(bearer, staticBearer)) {
        next();
        return;
      }
      if (operatorIdentity) {
        try {
          const identity = await operatorIdentity.verifyBearer(bearer);
          if (identity.operator) {
            next();
            return;
          }
          res.status(403).json({ error: "operator identity required" });
          return;
        } catch {
          res.status(401).json({ error: "invalid operator bearer token" });
          return;
        }
      }
      res.status(401).json({ error: "invalid control bearer token" });
      return;
    }

    res.status(401).json({ error: "control authentication required" });
  };
}

function asPlainObject(value: unknown, field: string): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new BadRequestError(`${field} must be an object`);
  }
  return value as Record<string, unknown>;
}

function requireNonEmptyString(value: unknown, field: string): string {
  if (typeof value !== "string" || value.trim().length === 0) {
    throw new BadRequestError(`${field} must be a non-empty string`);
  }
  return value.trim();
}

function optionalNonNegativeNumber(value: unknown, field: string): number | null {
  if (value === undefined || value === null) return null;
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0) {
    throw new BadRequestError(`${field} must be null or a finite number >= 0`);
  }
  return value;
}

function requireNonNegativeNumber(value: unknown, field: string): number {
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0) {
    throw new BadRequestError(`${field} must be a finite number >= 0`);
  }
  return value;
}

function requireNonNegativeSafeInteger(value: unknown, field: string): number {
  if (typeof value !== "number" || !Number.isSafeInteger(value) || value < 0) {
    throw new BadRequestError(`${field} must be a non-negative integer`);
  }
  return value;
}

function parseBindingRecord(value: unknown, field: string): Readonly<Record<string, string | number>> {
  const raw = asPlainObject(value, field);
  const out: Record<string, string | number> = {};
  for (const [key, item] of Object.entries(raw)) {
    if (typeof item === "string") {
      out[key] = item;
    } else if (typeof item === "number" && Number.isFinite(item)) {
      out[key] = item;
    } else {
      throw new BadRequestError(`${field}.${key} must be a string or finite number`);
    }
  }
  return out;
}

function parseUnlockSchedule(value: unknown): ReadonlyArray<FundedBudgetUnlockStep> | undefined {
  if (value === undefined) return undefined;
  if (!Array.isArray(value)) {
    throw new BadRequestError("fundedBudget.unlockSchedule must be an array");
  }
  return value.map((item, index) => {
    const raw = asPlainObject(item, `fundedBudget.unlockSchedule[${index}]`);
    return {
      atMs: requireNonNegativeSafeInteger(raw.atMs, `fundedBudget.unlockSchedule[${index}].atMs`),
      capUsd: requireNonNegativeNumber(raw.capUsd, `fundedBudget.unlockSchedule[${index}].capUsd`),
    };
  });
}

function parseFundedBudget(value: unknown, ownerUid: string): FundedBudget | null {
  if (value === undefined || value === null) return null;
  const raw = asPlainObject(value, "fundedBudget");
  if (raw.ownerUid !== undefined && raw.ownerUid !== ownerUid) {
    throw new BadRequestError("fundedBudget.ownerUid must match the route owner uid");
  }
  const ledgerKey = requireNonEmptyString(raw.ledgerKey, "fundedBudget.ledgerKey");
  const ledgerCollection = raw.ledgerCollection === undefined
    ? DEFAULT_FUNDED_BUDGET_COLLECTION
    : requireNonEmptyString(raw.ledgerCollection, "fundedBudget.ledgerCollection");
  const ledgerBinding = parseBindingRecord(raw.ledgerBinding, "fundedBudget.ledgerBinding");
  const ledgerRetentionMs = raw.ledgerRetentionMs === undefined
    ? DEFAULT_FUNDED_BUDGET_RETENTION_MS
    : requireNonNegativeSafeInteger(raw.ledgerRetentionMs, "fundedBudget.ledgerRetentionMs");
  const expiresAtMs = requireNonNegativeSafeInteger(raw.expiresAtMs, "fundedBudget.expiresAtMs");
  const capUsd = requireNonNegativeNumber(raw.capUsd, "fundedBudget.capUsd");
  const hardCapUsd = requireNonNegativeNumber(raw.hardCapUsd, "fundedBudget.hardCapUsd");
  const nextCapIncreaseAtMs = raw.nextCapIncreaseAtMs === undefined || raw.nextCapIncreaseAtMs === null
    ? null
    : requireNonNegativeSafeInteger(raw.nextCapIncreaseAtMs, "fundedBudget.nextCapIncreaseAtMs");
  const unlockSchedule = parseUnlockSchedule(raw.unlockSchedule);
  const logFields = raw.logFields === undefined
    ? {}
    : parseBindingRecord(raw.logFields, "fundedBudget.logFields");

  return {
    ownerUid,
    ledgerCollection,
    ledgerKey,
    ledgerBinding,
    ledgerRetentionMs,
    expiresAtMs,
    capUsd,
    hardCapUsd,
    nextCapIncreaseAtMs,
    ...(unlockSchedule !== undefined ? { unlockSchedule } : {}),
    logFields,
  };
}

function parseControlGrantPayload(
  body: unknown,
  ownerUid: string,
  rails: ModelBrokerRailRegistry,
): OwnerModelBrokerGrant {
  const raw = asPlainObject(body, "grant");
  const rail = requireNonEmptyString(raw.rail, "rail");
  if (!rails.railIds.includes(rail)) {
    throw new BadRequestError(`unsupported rail: ${JSON.stringify(rail)}`);
  }

  const rawLimits = raw.limits === undefined ? {} : asPlainObject(raw.limits, "limits");
  const limits = {
    spendWindowUsd: optionalNonNegativeNumber(rawLimits.spendWindowUsd, "limits.spendWindowUsd"),
    spendWeekUsd: optionalNonNegativeNumber(rawLimits.spendWeekUsd, "limits.spendWeekUsd"),
    requestsPerMinute: optionalNonNegativeNumber(rawLimits.requestsPerMinute, "limits.requestsPerMinute"),
  };

  const rawPolicy = raw.policy === undefined ? {} : asPlainObject(raw.policy, "policy");
  for (const field of ["freeTier", "houseOnly", "houseFallback"] as const) {
    if (rawPolicy[field] !== undefined && typeof rawPolicy[field] !== "boolean") {
      throw new BadRequestError(`policy.${field} must be a boolean`);
    }
  }
  const policy = {
    freeTier: rawPolicy.freeTier === true || rawPolicy.houseOnly === true,
    houseFallback: rawPolicy.houseFallback !== false,
  };

  let priceMultiplier: number | undefined;
  if (raw.priceMultiplier !== undefined) {
    if (typeof raw.priceMultiplier !== "number" || !Number.isFinite(raw.priceMultiplier) || raw.priceMultiplier < 1) {
      throw new BadRequestError("priceMultiplier must be a finite number >= 1");
    }
    priceMultiplier = raw.priceMultiplier;
  }

  let webPriceMultiplier: number | null | undefined;
  if (raw.webPriceMultiplier !== undefined) {
    if (raw.webPriceMultiplier === null) {
      webPriceMultiplier = null;
    } else if (
      typeof raw.webPriceMultiplier !== "number" ||
      !Number.isFinite(raw.webPriceMultiplier) ||
      raw.webPriceMultiplier < 1
    ) {
      throw new BadRequestError("webPriceMultiplier must be null or a finite number >= 1");
    } else {
      webPriceMultiplier = raw.webPriceMultiplier;
    }
  }

  const fundedBudget = parseFundedBudget(raw.fundedBudget, ownerUid);
  if (rail === "funded_budget" && !fundedBudget) {
    throw new BadRequestError("fundedBudget is required when rail is funded_budget");
  }

  return {
    rail,
    limits,
    policy,
    fundedBudget,
    ...(priceMultiplier !== undefined ? { priceMultiplier } : {}),
    ...(webPriceMultiplier !== undefined ? { webPriceMultiplier } : {}),
  };
}

function parseQueryInteger(raw: unknown, field: string, min: number, max?: number): number | undefined {
  if (raw === undefined) return undefined;
  if (typeof raw !== "string" || !/^\d+$/.test(raw)) {
    throw new BadRequestError(`${field} must be a non-negative integer`);
  }
  const value = Number(raw);
  if (!Number.isSafeInteger(value) || value < min || (max !== undefined && value > max)) {
    throw new BadRequestError(
      max === undefined ? `${field} must be >= ${min}` : `${field} must be between ${min} and ${max}`,
    );
  }
  return value;
}

function routeParam(req: Request, name: string): string {
  const value = req.params[name];
  if (typeof value !== "string" || value.trim().length === 0) {
    throw new BadRequestError(`missing route parameter ${name}`);
  }
  return value.trim();
}

export function createLlmBrokerControlRouter(deps: LlmBrokerControlRoutesDeps): Router {
  const router = express.Router();
  const now = deps.now ?? Date.now;
  const auth = createControlAuthMiddleware(deps, now);
  const jsonBody = express.json({ limit: "1mb" });

  const ownersRouter = express.Router();
  ownersRouter.use(auth, jsonBody);

  ownersRouter.put("/:uid/grant", async (req, res, next) => {
    try {
      const uid = routeParam(req, "uid");
      const grant = parseControlGrantPayload(req.body, uid, deps.rails);
      const stored = await deps.ledger.putOwnerGrant(uid, grant, now());
      deps.onGrantChanged?.(uid);
      res.status(200).json(stored);
    } catch (err) {
      next(err);
    }
  });

  ownersRouter.get("/:uid/grant", async (req, res, next) => {
    try {
      const uid = routeParam(req, "uid");
      const stored = await deps.ledger.getOwnerGrant(uid);
      if (!stored) {
        res.status(404).json({ error: "owner grant not found" });
        return;
      }
      res.status(200).json(stored);
    } catch (err) {
      next(err);
    }
  });

  ownersRouter.delete("/:uid/grant", async (req, res, next) => {
    try {
      const uid = routeParam(req, "uid");
      await deps.ledger.deleteOwnerGrant(uid);
      deps.onGrantChanged?.(uid);
      res.status(204).end();
    } catch (err) {
      next(err);
    }
  });

  ownersRouter.get("/:uid/balance", async (req, res, next) => {
    try {
      const uid = routeParam(req, "uid");
      const balanceUsd = await deps.ledger.readBalance(uid);
      res.status(200).json({ ownerUid: uid, balanceUsd });
    } catch (err) {
      next(err);
    }
  });

  ownersRouter.post("/:uid/balance/adjust", async (req, res, next) => {
    try {
      const uid = routeParam(req, "uid");
      const body = asPlainObject(req.body, "body");
      const idempotencyKey = requireNonEmptyString(body.idempotencyKey, "idempotencyKey");
      if (typeof body.deltaUsd !== "number" || !Number.isFinite(body.deltaUsd)) {
        throw new BadRequestError("deltaUsd must be a finite number");
      }
      const result = await deps.ledger.adjustBalance({
        idempotencyKey,
        ownerUid: uid,
        deltaUsd: body.deltaUsd,
        nowMs: now(),
      });
      res.status(200).json(result);
    } catch (err) {
      next(err);
    }
  });

  ownersRouter.put("/:uid/funded-budgets/:ledgerKey", async (req, res, next) => {
    try {
      const uid = routeParam(req, "uid");
      const ledgerKey = routeParam(req, "ledgerKey");
      const body = asPlainObject(req.body, "body");
      const rawBinding = body.binding ?? body.ledgerBinding;
      const binding = parseBindingRecord(rawBinding, "binding");
      const expiresAtMs = requireNonNegativeSafeInteger(body.expiresAtMs, "expiresAtMs");
      const stored = await deps.ledger.upsertFundedBudget({
        ledgerKey,
        ownerUid: uid,
        binding,
        expiresAtMs,
        nowMs: now(),
      });
      res.status(200).json(stored);
    } catch (err) {
      next(err);
    }
  });

  ownersRouter.get("/:uid/funded-budgets/:ledgerKey", async (req, res, next) => {
    try {
      const uid = routeParam(req, "uid");
      const ledgerKey = routeParam(req, "ledgerKey");
      const stored = await deps.ledger.readFundedBudgetLedger(ledgerKey);
      if (!stored || stored.ownerUid !== uid) {
        res.status(404).json({ error: "funded budget ledger not found" });
        return;
      }
      res.status(200).json(stored);
    } catch (err) {
      next(err);
    }
  });

  ownersRouter.get("/:uid/usage/summary", async (req, res, next) => {
    try {
      const uid = routeParam(req, "uid");
      const summary = await deps.ledger.readOwnerUsageSummary(uid, now());
      res.status(200).json(summary);
    } catch (err) {
      next(err);
    }
  });

  const usageRouter = express.Router();
  usageRouter.use(auth);

  usageRouter.get("/events", async (req, res, next) => {
    try {
      const afterSeq = parseQueryInteger(req.query.afterSeq, "afterSeq", 0);
      const limit = parseQueryInteger(req.query.limit, "limit", 1, 1_000);
      const result = await deps.ledger.listUsageEvents({ afterSeq, limit });
      res.status(200).json(result);
    } catch (err) {
      next(err);
    }
  });

  const handleControlError = (err: unknown, _req: Request, res: Response, _next: NextFunction): void => {
    if (res.headersSent) return;
    if (err instanceof BadRequestError) {
      res.status(400).json({ error: err.message });
      return;
    }
    if (err instanceof FundedBudgetConflictError) {
      res.status(409).json({ error: err.message });
      return;
    }
    if (
      err &&
      typeof err === "object" &&
      "type" in err &&
      (err as { type?: unknown }).type === "entity.parse.failed"
    ) {
      res.status(400).json({ error: "invalid JSON body" });
      return;
    }
    deps.logger?.error("llm-broker control route error", { err });
    res.status(503).json({ error: "control plane storage unavailable" });
  };

  ownersRouter.use(handleControlError);
  usageRouter.use(handleControlError);

  router.use("/owners", ownersRouter);
  router.use("/usage", usageRouter);

  return router;
}
