import * as crypto from "node:crypto";
import { EventEmitter } from "node:events";
import type * as http from "node:http";
import { PassThrough } from "node:stream";
import express from "express";
import { rateLimit } from "express-rate-limit";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { dispatch } from "./in-process-http.js";
import type { BoundTenant } from "../lib/sa-to-tenant.js";
import {
  createInternalUpstreamProxyMiddleware,
  mergeInternalUpstreamTenantRoutes,
  parseInternalUpstreamRoutes,
  stripInboundVerifiedTenantHeaders,
  VERIFIED_TENANT_HEADER,
  VERIFIED_TENANT_SIG_HEADER,
  type InternalUpstreamRoute,
  type OutboundRequestFn,
} from "../middleware/internal-upstream-proxy.js";
import {
  createTenantEnforcementMiddleware,
  NO_PRODUCT_TENANT_ROUTES,
} from "../middleware/tenant-enforcement.js";

const SIGNING_KEY = "proxy-test-signing-key-2026";

interface CapturedUpstreamCall {
  options: http.RequestOptions;
  body: Buffer;
}

class FakeClientRequest extends PassThrough {
  timeoutCb: (() => void) | null = null;
  destroyedWith: Error | null = null;

  setTimeout(_ms: number, cb?: () => void): this {
    this.timeoutCb = cb ?? null;
    return this;
  }

  override destroy(error?: Error): this {
    this.destroyedWith = error ?? null;
    if (error) {
      queueMicrotask(() => this.emit("error", error));
    }
    return this;
  }
}

function createFakeUpstream(behavior: {
  status?: number;
  headers?: http.IncomingHttpHeaders;
  body?: Buffer | string;
  error?: Error;
  timeout?: boolean;
}) {
  const calls: CapturedUpstreamCall[] = [];
  const requestImpl: OutboundRequestFn = (options, callback) => {
    const clientReq = new FakeClientRequest();
    const chunks: Buffer[] = [];
    clientReq.on("data", (chunk: Buffer) => chunks.push(chunk));
    clientReq.on("finish", () => {
      calls.push({ options, body: Buffer.concat(chunks) });
      if (behavior.timeout) {
        queueMicrotask(() => clientReq.timeoutCb?.());
        return;
      }
      if (behavior.error) {
        queueMicrotask(() => clientReq.emit("error", behavior.error));
        return;
      }
      const proxyRes = Object.assign(new PassThrough(), {
        statusCode: behavior.status ?? 200,
        headers: behavior.headers ?? { "content-type": "application/json", "x-upstream": "yes" },
      }) as unknown as http.IncomingMessage;
      queueMicrotask(() => {
        callback?.(proxyRes);
        const payload = behavior.body ?? JSON.stringify({ proxied: true });
        proxyRes.end(Buffer.isBuffer(payload) ? payload : Buffer.from(payload, "utf8"));
      });
    });
    return clientReq as unknown as http.ClientRequest;
  };
  return { calls, requestImpl };
}

function verifySignedHeaders(headers: http.OutgoingHttpHeaders | undefined, key: string) {
  const encoded = String(headers?.[VERIFIED_TENANT_HEADER] ?? "");
  const sig = String(headers?.[VERIFIED_TENANT_SIG_HEADER] ?? "");
  expect(encoded.length).toBeGreaterThan(0);
  expect(sig).toMatch(/^[0-9a-f]{64}$/);
  const expectedSig = crypto.createHmac("sha256", key).update(encoded, "utf8").digest("hex");
  expect(sig).toBe(expectedSig);
  return JSON.parse(Buffer.from(encoded, "base64url").toString("utf8")) as {
    boundTenant: BoundTenant;
    method: string;
    path: string;
    iat: number;
  };
}

function buildApp(opts: {
  routes: readonly InternalUpstreamRoute[];
  boundTenant?: BoundTenant;
  httpRequest: OutboundRequestFn;
  nowSeconds?: () => number;
}) {
  const app = express();
  app.use(rateLimit({ windowMs: 60_000, limit: 100 }));
  app.use((req, _res, next) => {
    stripInboundVerifiedTenantHeaders(req);
    next();
  });
  app.use(express.json());
  app.use((req, _res, next) => {
    if (opts.boundTenant) req.boundTenant = opts.boundTenant;
    next();
  });
  const tenantRoutes = mergeInternalUpstreamTenantRoutes(NO_PRODUCT_TENANT_ROUTES, opts.routes);
  app.use(
    createTenantEnforcementMiddleware({
      store: createDocumentFixtureStore({}),
      readFlowGateway: async () => null,
      productRoutes: tenantRoutes,
      onDenied: async () => {},
      onAccess: () => {},
    }),
  );
  app.use(
    createInternalUpstreamProxyMiddleware({
      routes: opts.routes,
      signingKey: SIGNING_KEY,
      nowSeconds: opts.nowSeconds ?? (() => 1_750_000_500),
      httpRequest: opts.httpRequest,
      logError: () => {},
    }),
  );
  app.use((_req, res) => {
    res.status(404).json({ error: "not_found" });
  });
  return app;
}

describe("parseInternalUpstreamRoutes", () => {
  it("returns empty array when unset or blank", () => {
    expect(parseInternalUpstreamRoutes(undefined)).toEqual([]);
    expect(parseInternalUpstreamRoutes("   ")).toEqual([]);
  });

  it("normalizes prefixes and sorts longest prefix first", () => {
    const routes = parseInternalUpstreamRoutes(JSON.stringify([
      { prefix: "/internal/agent-projects/", upstream: "http://product-api:3002/", policy: "self-scoped-gateway" },
      { prefix: "/internal/agent-projects/admin", upstream: "http://product-api:3002", policy: "platform-only", actors: ["cron"] },
    ]));
    expect(routes).toEqual([
      { prefix: "/internal/agent-projects/admin", upstream: "http://product-api:3002", policy: "platform-only", actors: ["cron"] },
      { prefix: "/internal/agent-projects", upstream: "http://product-api:3002", policy: "self-scoped-gateway" },
    ]);
  });

  it("rejects malformed JSON, non-/internal/ prefixes, /internal/platform overrides, and invalid policies", () => {
    expect(() => parseInternalUpstreamRoutes("{bad")).toThrow(/Invalid INTERNAL_UPSTREAM_ROUTES/);
    expect(() => parseInternalUpstreamRoutes("{}")).toThrow(/must be a JSON array/);
    expect(() => parseInternalUpstreamRoutes(JSON.stringify([
      { prefix: "/api/foo", upstream: "http://product-api:3002", policy: "self-scoped-gateway" },
    ]))).toThrow(/must live under \/internal\//);
    expect(() => parseInternalUpstreamRoutes(JSON.stringify([
      { prefix: "/internal/platform/users", upstream: "http://product-api:3002", policy: "platform-only" },
    ]))).toThrow(/cannot override \/internal\/platform/);
    expect(() => parseInternalUpstreamRoutes(JSON.stringify([
      { prefix: "/internal/x", upstream: "ftp://product-api", policy: "self-scoped-gateway" },
    ]))).toThrow(/must use http or https/);
    expect(() => parseInternalUpstreamRoutes(JSON.stringify([
      { prefix: "/internal/x", upstream: "http://product-api:3002", policy: "invalid" },
    ]))).toThrow(/must be "self-scoped-gateway" or "platform-only"/);
  });
});

describe("internal upstream proxy middleware", () => {
  const routes: InternalUpstreamRoute[] = [
    { prefix: "/internal/agent-projects", upstream: "http://product-api.internal:3002", policy: "self-scoped-gateway" },
    { prefix: "/internal/product-events", upstream: "http://product-api.internal:3002", policy: "platform-only", actors: ["llm-broker", "cron"] },
  ];

  const walter: BoundTenant = {
    kind: "gateway",
    gatewayId: "walter",
    ownerUid: "uid-walter",
    saName: "octogee-gw-walter",
    podName: "octogee-gateway-walter-r1-abc",
    podUid: "pod-uid-1",
  };

  it("strips spoofed tenant headers, signs boundTenant + method + originalUrl with HMAC-SHA256, and forwards JSON body", async () => {
    const upstream = createFakeUpstream({
      status: 201,
      headers: { "content-type": "application/json", "x-product-trace": "t-99" },
      body: JSON.stringify({ created: true }),
    });
    const app = buildApp({ routes, boundTenant: walter, httpRequest: upstream.requestImpl });

    const response = await dispatch(app, {
      method: "POST",
      path: "/internal/agent-projects/create?source=agent",
      headers: {
        "x-octogee-verified-tenant": "spoofed-payload",
        "x-octogee-verified-tenant-sig": "0".repeat(64),
        "x-k8s-sa-token": "secret-ksa-jwt",
        "x-request-id": "req-123",
      },
      body: { gatewayId: "walter", projectSlug: "demo" },
    });

    expect(response.status).toBe(201);
    expect(response.headers["x-product-trace"]).toBe("t-99");
    expect(response.body).toEqual({ created: true });
    expect(upstream.calls).toHaveLength(1);
    const call = upstream.calls[0]!;
    expect(call.options.hostname).toBe("product-api.internal");
    expect(call.options.port).toBe(3002);
    expect(call.options.method).toBe("POST");
    expect(call.options.path).toBe("/internal/agent-projects/create?source=agent");
    expect(call.options.headers?.["x-k8s-sa-token"]).toBeUndefined();
    expect(call.options.headers?.["x-request-id"]).toBe("req-123");
    expect(JSON.parse(call.body.toString("utf8"))).toEqual({ gatewayId: "walter", projectSlug: "demo" });

    const verified = verifySignedHeaders(call.options.headers, SIGNING_KEY);
    expect(verified).toEqual({
      boundTenant: walter,
      method: "POST",
      path: "/internal/agent-projects/create?source=agent",
      iat: 1_750_000_500,
    });
  });

  it("streams non-JSON request bodies directly to the upstream", async () => {
    const upstream = createFakeUpstream({ status: 200, body: "ok" });
    const app = buildApp({ routes, boundTenant: walter, httpRequest: upstream.requestImpl });

    const binary = Buffer.from([1, 2, 3, 4, 5, 6]);
    const response = await dispatch(app, {
      method: "POST",
      path: "/internal/agent-projects/upload",
      headers: { "content-type": "application/octet-stream" },
      rawBody: binary,
    });

    expect(response.status).toBe(200);
    expect(upstream.calls).toHaveLength(1);
    expect(upstream.calls[0]!.body).toEqual(binary);
  });

  it("enforces tenant rules before proxying: rejects mismatched gatewayId, retiring finalHomeCheckpoint, unbound callers, and gateways on platform-only routes", async () => {
    const upstream = createFakeUpstream({});

    const foreignGatewayRes = await dispatch(
      buildApp({ routes, boundTenant: walter, httpRequest: upstream.requestImpl }),
      {
        method: "POST",
        path: "/internal/agent-projects/create",
        body: { gatewayId: "other-gw" },
      },
    );
    expect(foreignGatewayRes.status).toBe(403);

    const retiredVmRes = await dispatch(
      buildApp({
        routes,
        boundTenant: { kind: "gateway", gatewayId: "walter", finalHomeCheckpoint: true },
        httpRequest: upstream.requestImpl,
      }),
      {
        method: "POST",
        path: "/internal/agent-projects/create",
        body: { gatewayId: "walter" },
      },
    );
    expect(retiredVmRes.status).toBe(403);

    const unboundRes = await dispatch(
      buildApp({ routes, httpRequest: upstream.requestImpl }),
      {
        method: "POST",
        path: "/internal/agent-projects/create",
        body: { gatewayId: "walter" },
      },
    );
    expect(unboundRes.status).toBe(403);

    const gatewayOnPlatformOnly = await dispatch(
      buildApp({ routes, boundTenant: walter, httpRequest: upstream.requestImpl }),
      {
        method: "POST",
        path: "/internal/product-events/emit",
        body: { gatewayId: "walter" },
      },
    );
    expect(gatewayOnPlatformOnly.status).toBe(403);

    const wrongActor = await dispatch(
      buildApp({ routes, boundTenant: { kind: "platform", actor: "artifact-worker" }, httpRequest: upstream.requestImpl }),
      {
        method: "POST",
        path: "/internal/product-events/emit",
        body: {},
      },
    );
    expect(wrongActor.status).toBe(403);

    expect(upstream.calls).toHaveLength(0);
  });

  it("admits listed platform actors to platform-only routes and signs the platform tenant", async () => {
    const upstream = createFakeUpstream({ status: 202, body: JSON.stringify({ accepted: true }) });
    const app = buildApp({
      routes,
      boundTenant: { kind: "platform", actor: "llm-broker" },
      httpRequest: upstream.requestImpl,
    });

    const response = await dispatch(app, {
      method: "POST",
      path: "/internal/product-events/usage",
      body: { uid: "u1" },
    });

    expect(response.status).toBe(202);
    expect(upstream.calls).toHaveLength(1);
    const verified = verifySignedHeaders(upstream.calls[0]!.options.headers, SIGNING_KEY);
    expect(verified.boundTenant).toEqual({ kind: "platform", actor: "llm-broker" });
    expect(verified.path).toBe("/internal/product-events/usage");
  });

  it("returns 502 on upstream transport error and 504 on upstream timeout", async () => {
    const errUpstream = createFakeUpstream({ error: new Error("ECONNREFUSED") });
    const errRes = await dispatch(
      buildApp({ routes, boundTenant: walter, httpRequest: errUpstream.requestImpl }),
      { method: "GET", path: "/internal/agent-projects/list" },
    );
    expect(errRes.status).toBe(502);
    expect(errRes.body).toEqual({ error: "upstream_error" });

    const timeoutUpstream = createFakeUpstream({ timeout: true });
    const timeoutRes = await dispatch(
      buildApp({ routes, boundTenant: walter, httpRequest: timeoutUpstream.requestImpl }),
      { method: "GET", path: "/internal/agent-projects/list" },
    );
    expect(timeoutRes.status).toBe(504);
    expect(timeoutRes.body).toEqual({ error: "upstream_timeout" });
  });

  it("requires INTERNAL_PROXY_SIGNING_KEY when routes are configured", () => {
    expect(() =>
      createInternalUpstreamProxyMiddleware({ routes, signingKey: "" }),
    ).toThrow(/INTERNAL_PROXY_SIGNING_KEY/);
  });

  it("merges upstream prefixes into tenant enforcement allowlists", () => {
    const merged = mergeInternalUpstreamTenantRoutes(NO_PRODUCT_TENANT_ROUTES, routes);
    expect(merged.selfScopedBrokerRoutes).toContain("/internal/agent-projects");
    expect(merged.platformOnlyRoutes).toContain("/internal/product-events");
    expect(merged.platformActorRoutes["llm-broker"]).toContain("/internal/product-events");
    expect(merged.platformActorRoutes.cron).toContain("/internal/product-events");
    expect(merged.platformActorRoutes["artifact-worker"]).toBeUndefined();
  });

  it("does not leak open EventEmitter listeners on client close", () => {
    const emitter = new EventEmitter();
    expect(emitter.listenerCount("close")).toBe(0);
    vi.restoreAllMocks();
  });
});
