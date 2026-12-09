import express from "express";
import request from "supertest";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { registerMigrationRoutes, type MigrationHandlerDeps } from "../lib/fleet-http-migration/index.js";
import type { SurgeOpenClawProcessHandlerDeps } from "../lib/surge-openclaw-process-http.js";
import type { UserLifecycleAdapter } from "../lib/user-lifecycle.js";
import { gatewayScopedJobId, heldNativeSourceReconcileJobId, signFleetHttpRequest, sourceActivationReadinessJobId } from "../lib/fleet-signature.js";
import { SIGNATURE_HEADER } from "@octogee/shared/types/fleet-controller";
import { FLEET_KEY_PAIR } from "./fixtures/fleet-keys.js";

const GATEWAY_ID = "gw-a";

type RouteHandle = (...args: never[]) => unknown;

interface RouteLayer {
  route?: { path: string; methods: Record<string, boolean>; stack: Array<{ handle: RouteHandle; method?: string }> };
}

function untouchedAdapter(): UserLifecycleAdapter {
  return new Proxy({}, {
    get: (_target, prop) => {
      if (prop === "then") return undefined;
      return () => { throw new Error(`route table probe reached adapter.${String(prop)}`); };
    },
  }) as UserLifecycleAdapter;
}

function migrationApp(): express.Express {
  const app = express();
  app.use(express.json({
    verify: (req: express.Request & { rawBody?: string }, _res, buf) => {
      req.rawBody = buf.toString("utf8");
    },
  }));
  const log = vi.fn();
  const migrationDeps: MigrationHandlerDeps = {
    publicKey: FLEET_KEY_PAIR.publicKey,
    gatewayId: GATEWAY_ID,
    adapter: untouchedAdapter(),
    voiceMigration: vi.fn(async () => { throw new Error("route table probe reached voice migration"); }),
    log,
  };
  const processDeps: SurgeOpenClawProcessHandlerDeps = {
    publicKey: FLEET_KEY_PAIR.publicKey,
    gatewayId: GATEWAY_ID,
    configuredBuilder: () => false,
    log,
  };
  registerMigrationRoutes(app, migrationDeps, processDeps);
  return app;
}

function routeLayers(app: express.Express) {
  const router = (app as unknown as { router: { stack: RouteLayer[] } }).router;
  return router.stack.flatMap(layer => layer.route ? [layer.route] : []);
}

function describeChain(handles: RouteHandle[], limiter: RouteHandle): string {
  return handles.map(handle => handle === limiter ? "quota" : "handler").join(" > ");
}

const ROUTE_TABLE = [
  "POST /restore/:gatewayId quota > handler",
  "POST /held-native-source-reconcile/:gatewayId quota > handler",
  "POST /resume-restore/:gatewayId quota > handler",
  "POST /durable-rebuild-preflight/:gatewayId quota > handler",
  "POST /target-import-hold/:gatewayId quota > handler",
  "POST /migration-progress/:gatewayId quota > handler",
  "POST /resume/:gatewayId quota > handler",
  "POST /resume-fresh-target/:gatewayId quota > handler",
  "POST /scheduler/:gatewayId quota > handler",
  "POST /scheduler-ready/:gatewayId quota > handler",
  "POST /schedules/:gatewayId quota > handler",
  "POST /quiesce/:gatewayId quota > handler",
  "POST /flush/:gatewayId quota > handler",
  "POST /verify/:gatewayId quota > handler",
  "POST /export-paths/:gatewayId quota > handler",
  "POST /source-activation-ready/:gatewayId quota > handler",
  "POST /export-activation-manifest/:gatewayId quota > handler",
  "POST /prepare-import/:gatewayId quota > handler",
  "POST /activate-import/:gatewayId quota > handler",
  "POST /prepare-rsync-import/:gatewayId quota > handler",
  "POST /push-rsync-state/:gatewayId quota > handler",
  "POST /finish-rsync-import/:gatewayId quota > handler",
  "POST /abort-rsync-import/:gatewayId quota > handler",
  "POST /hold-surge-openclaw/:gatewayId quota > handler",
  "POST /resume-surge-openclaw/:gatewayId quota > handler",
  "POST /unreserve-surge-openclaw/:gatewayId quota > handler",
  "POST /complete-surge-handoff/:gatewayId quota > handler",
  "POST /unmount/:gatewayId quota > handler",
];

const PROBE_BODY = { migrationId: "mig-route-table", slug: "chris", targetPodUid: "pod-1", receivingPodUid: "pod-1" };

function routePath(entry: string, gatewayId: string): string {
  return entry.split(" ")[1]!.replace(":gatewayId", gatewayId);
}

describe("migration route table", () => {
  beforeEach(() => {
    vi.stubEnv("POD_UID", "pod-1");
  });

  afterEach(() => {
    vi.unstubAllEnvs();
  });

  it("registers every migration route with its method, path and chain in order", () => {
    const routes = routeLayers(migrationApp());
    const limiter = routes[0]!.stack[0]!.handle;
    expect(routes.map(route => `${Object.keys(route.methods).map(method => method.toUpperCase()).join(",")} ${route.path} ${describeChain(route.stack.map(layer => layer.handle), limiter)}`))
      .toEqual(ROUTE_TABLE);
  });

  it("shares one request quota across the routes and one restore handler across both restore paths", () => {
    const routes = routeLayers(migrationApp());
    const limiter = routes[0]!.stack[0]!.handle;
    expect(routes.every(route => route.stack[0]!.handle === limiter)).toBe(true);
    const handler = (path: string) => routes.find(route => route.path === path)!.stack.at(-1)!.handle;
    expect(handler("/resume-restore/:gatewayId")).toBe(handler("/restore/:gatewayId"));
    const others = routes.filter(route => !route.path.startsWith("/restore/") && !route.path.startsWith("/resume-restore/"));
    expect(new Set(others.map(route => route.stack.at(-1)!.handle)).size).toBe(others.length);
  });

  it("answers an unsigned request on every route before it reads the path gateway", async () => {
    const app = migrationApp();
    for (const entry of ROUTE_TABLE) {
      const response = await request(app).post(routePath(entry, "gw-other")).send(PROBE_BODY);
      expect([entry, response.status, response.body]).toEqual([entry, 401, { error: "invalid signature" }]);
    }
  });

  it("refuses a request signed in the route's scope but addressed to another gateway", async () => {
    const app = migrationApp();
    const rawBody = JSON.stringify(PROBE_BODY);
    const scopes: Record<string, (migrationId: string, gatewayId: string) => string> = {
      "/held-native-source-reconcile/:gatewayId": heldNativeSourceReconcileJobId,
      "/source-activation-ready/:gatewayId": sourceActivationReadinessJobId,
      "/resume-fresh-target/:gatewayId": (id, gatewayId) => gatewayScopedJobId(`resume-fresh-target/${id}`, gatewayId),
      "/durable-rebuild-preflight/:gatewayId": (id, gatewayId) => gatewayScopedJobId(`durable-rebuild-preflight/${id}`, gatewayId),
    };
    for (const entry of ROUTE_TABLE) {
      const scope = scopes[entry.split(" ")[1]!] ?? gatewayScopedJobId;
      const reqPath = routePath(entry, "gw-other");
      const response = await request(app).post(reqPath)
        .set("content-type", "application/json")
        .set(SIGNATURE_HEADER, signFleetHttpRequest(FLEET_KEY_PAIR.privateKey, {
          method: "POST",
          path: reqPath,
          jobId: scope(PROBE_BODY.migrationId, GATEWAY_ID),
          rawBody,
        }))
        .send(rawBody);
      expect([entry, response.status, response.body]).toEqual([entry, 400, { error: "path gatewayId does not match this gateway" }]);
    }
  });

  it("refuses a request signed for the ordinary migration scope on the separately scoped routes", async () => {
    const app = migrationApp();
    const rawBody = JSON.stringify(PROBE_BODY);
    for (const path of ["/held-native-source-reconcile", "/source-activation-ready", "/durable-rebuild-preflight", "/resume-fresh-target"]) {
      const reqPath = `${path}/${GATEWAY_ID}`;
      const signature = signFleetHttpRequest(FLEET_KEY_PAIR.privateKey, {
        method: "POST",
        path: reqPath,
        jobId: gatewayScopedJobId(PROBE_BODY.migrationId, GATEWAY_ID),
        rawBody,
      });
      const response = await request(app).post(reqPath)
        .set("content-type", "application/json").set(SIGNATURE_HEADER, signature).send(rawBody);
      expect([path, response.status, response.body]).toEqual([path, 401, { error: "invalid signature" }]);
    }
  });
});
