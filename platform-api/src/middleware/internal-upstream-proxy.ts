import * as crypto from "node:crypto";
import * as http from "node:http";
import * as https from "node:https";
import type { NextFunction, Request, RequestHandler, Response } from "express";
import { logger } from "@octogee/core/http/logging";
import { PLATFORM_ACTORS, type BoundTenant, type PlatformActor } from "../lib/sa-to-tenant.js";
import { normalizeTenantPolicyPath } from "../lib/tenant-route-policy.js";
import type { ProductTenantRoutes } from "./tenant-enforcement.js";

export const VERIFIED_TENANT_HEADER = "x-octogee-verified-tenant";
export const VERIFIED_TENANT_SIG_HEADER = "x-octogee-verified-tenant-sig";

export type InternalUpstreamRoutePolicy = "self-scoped-gateway" | "platform-only";

export interface InternalUpstreamRoute {
  readonly prefix: string;
  readonly upstream: string;
  readonly policy: InternalUpstreamRoutePolicy;
  readonly actors?: readonly PlatformActor[];
}

export interface VerifiedTenantPayload {
  boundTenant: BoundTenant;
  method: string;
  path: string;
  iat: number;
}

export interface SignVerifiedTenantInput {
  boundTenant: BoundTenant;
  method: string;
  path: string;
  iat?: number;
}

export interface VerifiedTenantHeaders {
  [VERIFIED_TENANT_HEADER]: string;
  [VERIFIED_TENANT_SIG_HEADER]: string;
}

export type OutboundRequestFn = (
  options: http.RequestOptions,
  callback?: (res: http.IncomingMessage) => void,
) => http.ClientRequest;

export interface InternalUpstreamProxyOptions {
  routes: readonly InternalUpstreamRoute[];
  signingKey: string;
  timeoutMs?: number;
  nowSeconds?: () => number;
  httpRequest?: OutboundRequestFn;
  httpsRequest?: OutboundRequestFn;
  logError?: (message: string, meta?: Record<string, unknown>) => void;
}

const DEFAULT_TIMEOUT_MS = 30_000;
const PLATFORM_ACTOR_SET: ReadonlySet<string> = new Set(PLATFORM_ACTORS);
const HOP_BY_HOP_HEADERS = new Set([
  "connection",
  "keep-alive",
  "proxy-authenticate",
  "proxy-authorization",
  "te",
  "trailers",
  "transfer-encoding",
  "upgrade",
]);

function stripTrailingSlashes(value: string): string {
  let end = value.length;
  while (end > 0 && value.charCodeAt(end - 1) === 47) {
    end -= 1;
  }
  return value.slice(0, end);
}

function resolveUpstreamPort(upstreamUrl: URL): number {
  if (upstreamUrl.port) {
    return Number(upstreamUrl.port);
  }
  return upstreamUrl.protocol === "https:" ? 443 : 80;
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

export function signVerifiedTenantHeaders(
  input: SignVerifiedTenantInput,
  signingKey: string,
): VerifiedTenantHeaders {
  if (!signingKey) {
    throw new Error("INTERNAL_PROXY_SIGNING_KEY is required to sign verified tenant headers");
  }
  const payload: VerifiedTenantPayload = {
    boundTenant: input.boundTenant,
    method: input.method.toUpperCase(),
    path: input.path,
    iat: input.iat ?? Math.floor(Date.now() / 1000),
  };
  const encoded = Buffer.from(JSON.stringify(payload), "utf8").toString("base64url");
  const signature = crypto
    .createHmac("sha256", signingKey)
    .update(encoded, "utf8")
    .digest("hex");
  return {
    [VERIFIED_TENANT_HEADER]: encoded,
    [VERIFIED_TENANT_SIG_HEADER]: signature,
  };
}

function validatePrefix(raw: unknown, index: number): string {
  if (typeof raw !== "string" || raw.trim().length === 0) {
    throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].prefix must be a non-empty string`);
  }
  const trimmed = raw.trim();
  if (trimmed.includes("?") || trimmed.includes("#") || trimmed.includes("..")) {
    throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].prefix contains disallowed characters: ${trimmed}`);
  }
  const normalized = normalizeTenantPolicyPath(trimmed);
  if (!normalized.startsWith("/internal/") || normalized.length <= "/internal/".length) {
    throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].prefix must live under /internal/: ${trimmed}`);
  }
  if (normalized === "/internal/platform" || normalized.startsWith("/internal/platform/")) {
    throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].prefix cannot override /internal/platform: ${trimmed}`);
  }
  return normalized;
}

function validateUpstream(raw: unknown, index: number): string {
  if (typeof raw !== "string" || raw.trim().length === 0) {
    throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].upstream must be a non-empty URL`);
  }
  let parsed: URL;
  try {
    parsed = new URL(raw.trim());
  } catch {
    throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].upstream is not a valid URL: ${raw}`);
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].upstream must use http or https: ${raw}`);
  }
  if (parsed.search || parsed.hash) {
    throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].upstream must not include query or hash: ${raw}`);
  }
  return stripTrailingSlashes(parsed.toString());
}

function validatePolicy(raw: unknown, index: number): InternalUpstreamRoutePolicy {
  if (raw === "self-scoped-gateway" || raw === "platform-only") {
    return raw;
  }
  throw new Error(
    `INTERNAL_UPSTREAM_ROUTES[${index}].policy must be "self-scoped-gateway" or "platform-only"`,
  );
}

function validateActors(raw: unknown, policy: InternalUpstreamRoutePolicy, index: number): readonly PlatformActor[] | undefined {
  if (raw === undefined) return undefined;
  if (policy !== "platform-only") {
    throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].actors is only valid for platform-only routes`);
  }
  if (!Array.isArray(raw) || raw.length === 0) {
    throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].actors must be a non-empty array of platform actors`);
  }
  const actors: PlatformActor[] = [];
  for (const item of raw) {
    if (typeof item !== "string" || !PLATFORM_ACTOR_SET.has(item)) {
      throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}].actors contains unknown actor: ${String(item)}`);
    }
    actors.push(item as PlatformActor);
  }
  return actors;
}

export function parseInternalUpstreamRoutes(raw: string | undefined): readonly InternalUpstreamRoute[] {
  if (!raw || raw.trim().length === 0) return [];
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch (err) {
    throw new Error(`Invalid INTERNAL_UPSTREAM_ROUTES JSON: ${err instanceof Error ? err.message : String(err)}`);
  }
  if (!Array.isArray(parsed)) {
    throw new Error("INTERNAL_UPSTREAM_ROUTES must be a JSON array");
  }
  const routes: InternalUpstreamRoute[] = parsed.map((entry, index) => {
    if (!isPlainObject(entry)) {
      throw new Error(`INTERNAL_UPSTREAM_ROUTES[${index}] must be an object`);
    }
    const prefix = validatePrefix(entry.prefix, index);
    const upstream = validateUpstream(entry.upstream, index);
    const policy = validatePolicy(entry.policy, index);
    const actors = validateActors(entry.actors, policy, index);
    return {
      prefix,
      upstream,
      policy,
      ...(actors ? { actors } : {}),
    };
  });
  return routes.sort((a, b) => b.prefix.length - a.prefix.length);
}

export function mergeInternalUpstreamTenantRoutes(
  base: ProductTenantRoutes,
  routes: readonly InternalUpstreamRoute[],
): ProductTenantRoutes {
  if (routes.length === 0) return base;
  const selfScoped = new Set(base.selfScopedBrokerRoutes);
  const platformOnly = new Set(base.platformOnlyRoutes);
  const actorRoutes: Partial<Record<PlatformActor, Set<string>>> = {};
  for (const actor of PLATFORM_ACTORS) {
    const existing = base.platformActorRoutes[actor];
    if (existing && existing.length > 0) {
      actorRoutes[actor] = new Set(existing);
    }
  }
  for (const route of routes) {
    if (route.policy === "self-scoped-gateway") {
      selfScoped.add(route.prefix);
    } else {
      platformOnly.add(route.prefix);
      const allowedActors = route.actors ?? PLATFORM_ACTORS;
      for (const actor of allowedActors) {
        actorRoutes[actor] ??= new Set();
        actorRoutes[actor]!.add(route.prefix);
      }
    }
  }
  const mergedActorRoutes: Partial<Record<PlatformActor, readonly string[]>> = {};
  for (const actor of PLATFORM_ACTORS) {
    const entries = actorRoutes[actor];
    if (entries && entries.size > 0) {
      mergedActorRoutes[actor] = [...entries];
    }
  }
  return {
    platformActorRoutes: mergedActorRoutes,
    userTargetedRoutes: base.userTargetedRoutes,
    platformOnlyRoutes: [...platformOnly],
    tenantBoundApiRoutes: base.tenantBoundApiRoutes,
    selfScopedBrokerRoutes: [...selfScoped],
  };
}

export function matchInternalUpstreamRoute(
  path: string,
  routes: readonly InternalUpstreamRoute[],
): InternalUpstreamRoute | null {
  const normalized = normalizeTenantPolicyPath(path);
  for (const route of routes) {
    if (normalized === route.prefix || normalized.startsWith(`${route.prefix}/`)) {
      return route;
    }
  }
  return null;
}

export function stripInboundVerifiedTenantHeaders(req: Request): void {
  for (const key of Object.keys(req.headers)) {
    if (key.toLowerCase().startsWith(VERIFIED_TENANT_HEADER)) {
      delete req.headers[key];
    }
  }
}

function buildOutboundHeaders(
  req: Request,
  upstreamUrl: URL,
  signedHeaders: VerifiedTenantHeaders,
  serializedBody: Buffer | null,
): http.OutgoingHttpHeaders {
  const headers: http.OutgoingHttpHeaders = {};
  for (const [rawKey, value] of Object.entries(req.headers)) {
    if (value === undefined) continue;
    const key = rawKey.toLowerCase();
    if (HOP_BY_HOP_HEADERS.has(key)) continue;
    if (key === "host") continue;
    if (key === "x-k8s-sa-token") continue;
    if (key.startsWith(VERIFIED_TENANT_HEADER)) continue;
    headers[key] = value;
  }
  headers.host = upstreamUrl.host;
  if (serializedBody !== null) {
    headers["content-length"] = String(serializedBody.byteLength);
  }
  headers[VERIFIED_TENANT_HEADER] = signedHeaders[VERIFIED_TENANT_HEADER];
  headers[VERIFIED_TENANT_SIG_HEADER] = signedHeaders[VERIFIED_TENANT_SIG_HEADER];
  return headers;
}

function serializeParsedBody(req: Request): Buffer | null {
  const parsedFlag = (req as Request & { _body?: boolean })._body;
  if (!parsedFlag && !(req.readableEnded && req.body !== undefined)) {
    return null;
  }
  if (Buffer.isBuffer(req.body)) {
    return req.body;
  }
  if (typeof req.body === "string") {
    return Buffer.from(req.body, "utf8");
  }
  if (req.body === undefined) {
    return Buffer.alloc(0);
  }
  const contentType = req.get("content-type")?.toLowerCase() ?? "";
  if (contentType.includes("application/x-www-form-urlencoded") && isPlainObject(req.body)) {
    const params = new URLSearchParams();
    for (const [k, v] of Object.entries(req.body)) {
      if (v !== undefined && v !== null) {
        params.append(k, String(v));
      }
    }
    return Buffer.from(params.toString(), "utf8");
  }
  return Buffer.from(JSON.stringify(req.body), "utf8");
}

function hasRequestBody(req: Request): boolean {
  const method = req.method.toUpperCase();
  if (method !== "GET" && method !== "HEAD") return true;
  return Boolean(req.headers["content-length"] || req.headers["transfer-encoding"]);
}

function copyResponseHeaders(proxyRes: http.IncomingMessage, res: Response): void {
  for (const [rawKey, value] of Object.entries(proxyRes.headers)) {
    if (value === undefined) continue;
    if (HOP_BY_HOP_HEADERS.has(rawKey.toLowerCase())) continue;
    res.setHeader(rawKey, value);
  }
}

function isRouteAuthorized(route: InternalUpstreamRoute, bound: BoundTenant | undefined): boolean {
  if (!bound) return false;
  if (route.policy === "platform-only") {
    if (bound.kind !== "platform") return false;
    if (route.actors && !route.actors.includes(bound.actor)) return false;
    return true;
  }
  return bound.kind === "gateway";
}

export function createInternalUpstreamProxyMiddleware(
  opts: InternalUpstreamProxyOptions,
): RequestHandler {
  const routes = [...opts.routes].sort((a, b) => b.prefix.length - a.prefix.length);
  if (routes.length > 0 && !opts.signingKey.trim()) {
    throw new Error("INTERNAL_PROXY_SIGNING_KEY is required when INTERNAL_UPSTREAM_ROUTES is configured");
  }
  const timeoutMs = opts.timeoutMs ?? DEFAULT_TIMEOUT_MS;
  const nowSeconds = opts.nowSeconds ?? (() => Math.floor(Date.now() / 1000));
  const httpRequest = opts.httpRequest ?? http.request;
  const httpsRequest = opts.httpsRequest ?? https.request;
  const logError = opts.logError ?? ((msg: string, meta?: Record<string, unknown>) => logger.error(msg, meta ?? {}));

  return (req: Request, res: Response, next: NextFunction): void => {
    stripInboundVerifiedTenantHeaders(req);
    const route = matchInternalUpstreamRoute(req.path, routes);
    if (!route) {
      next();
      return;
    }

    const bound = req.boundTenant;
    if (!isRouteAuthorized(route, bound)) {
      res.status(403).json({
        error: "forbidden: caller is not admitted to internal upstream route",
        code: "tenant-enforcement",
      });
      return;
    }

    const upstreamUrl = new URL(route.upstream);
    const basePath = upstreamUrl.pathname === "/" ? "" : stripTrailingSlashes(upstreamUrl.pathname);
    const targetPath = `${basePath}${req.originalUrl}`;
    const signedHeaders = signVerifiedTenantHeaders(
      {
        boundTenant: bound!,
        method: req.method,
        path: targetPath,
        iat: nowSeconds(),
      },
      opts.signingKey,
    );

    const serializedBody = serializeParsedBody(req);
    const outboundHeaders = buildOutboundHeaders(req, upstreamUrl, signedHeaders, serializedBody);
    const requestFn = upstreamUrl.protocol === "https:" ? httpsRequest : httpRequest;

    let timedOut = false;
    let settled = false;
    const proxyReq = requestFn(
      {
        protocol: upstreamUrl.protocol,
        hostname: upstreamUrl.hostname,
        port: resolveUpstreamPort(upstreamUrl),
        method: req.method,
        path: targetPath,
        headers: outboundHeaders,
      },
      (proxyRes) => {
        if (settled) {
          proxyRes.resume();
          return;
        }
        settled = true;
        copyResponseHeaders(proxyRes, res);
        res.status(proxyRes.statusCode ?? 502);
        proxyRes.on("error", (err) => {
          logError("[internal-upstream-proxy] upstream response stream failed", {
            prefix: route.prefix,
            upstream: route.upstream,
            error: err.message,
          });
          if (!res.headersSent) {
            res.status(502).json({ error: "upstream_error" });
          } else {
            res.destroy(err);
          }
        });
        proxyRes.pipe(res);
      },
    );

    proxyReq.setTimeout(timeoutMs, () => {
      timedOut = true;
      proxyReq.destroy(new Error("upstream_timeout"));
    });

    proxyReq.on("error", (err) => {
      if (settled) return;
      settled = true;
      const status = timedOut ? 504 : 502;
      const code = timedOut ? "upstream_timeout" : "upstream_error";
      logError("[internal-upstream-proxy] upstream request failed", {
        prefix: route.prefix,
        upstream: route.upstream,
        status,
        error: err.message,
      });
      if (!res.headersSent) {
        res.status(status).json({ error: code });
      } else {
        res.destroy(err);
      }
    });

    res.on("close", () => {
      if (!res.writableFinished) {
        proxyReq.destroy();
      }
    });

    if (serializedBody !== null) {
      proxyReq.end(serializedBody);
    } else if (req.readableEnded || !hasRequestBody(req)) {
      proxyReq.end();
    } else {
      req.pipe(proxyReq);
    }
  };
}
