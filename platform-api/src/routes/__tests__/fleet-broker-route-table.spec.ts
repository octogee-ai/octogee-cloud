import express, { type RequestHandler, type Router } from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import type { BoundTenant } from "../../lib/sa-to-tenant.js";
import { RecordingDocuments } from "../../test-helpers/recording-documents.js";
import { createFleetBrokerRoutes } from "../fleet-broker/index.js";

vi.mock("../../middleware/broker-request-limit.js", () => ({
  brokerRequestLimit: (limit: number, scope = "gateway") =>
    Object.assign<RequestHandler, { requestLimit: string }>((_req, _res, next) => next(), {
      requestLimit: `brokerRequestLimit(${limit}, ${scope})`,
    }),
}));

interface RouteLayer {
  route?: { path: string; methods: Record<string, boolean>; stack: { handle: RequestHandler & { requestLimit?: string } }[] };
}

function routeTable(router: Router): string[] {
  return (router.stack as RouteLayer[]).flatMap((layer) => {
    if (!layer.route) return [`middleware ${layer.constructor.name}`];
    const { path, methods, stack } = layer.route;
    const chain = stack.map(({ handle }) => handle.requestLimit ?? "handler").join(" > ");
    return Object.keys(methods).map((method) => `${method.toUpperCase()} ${path} ${chain}`);
  });
}

function brokerApp(bound: BoundTenant | null) {
  const router = createFleetBrokerRoutes({ store: createDocumentFixtureStore(new RecordingDocuments({})), now: () => 5_000 });
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    if (bound) req.boundTenant = bound;
    next();
  });
  app.use("/internal/fleet", router);
  return { app, router };
}

const EXPECTED_ROUTES = [
  "POST /npm-registry-credentials handler",
  "POST /npm-cache-authorize brokerRequestLimit(6000, gateway) > handler",
  "POST /assignment-roster handler",
  "POST /assignment-watch handler",
  "POST /assigned-users handler",
  "POST /uid-for-slug handler",
  "POST /configured-builder-bootstrap handler",
  "POST /migration/target-import-permit handler",
  "POST /user-snapshot handler",
  "POST /reconcile-project-coach-membership handler",
  "POST /builder-identity handler",
  "POST /set-toolchain-status handler",
  "POST /runtime-reset-ack handler",
  "POST /set-provisioning-status handler",
  "POST /set-repo-url handler",
  "POST /provision-mattermost handler",
  "POST /set-mattermost-fields handler",
  "POST /set-agent-ids handler",
  "POST /project-agent-readiness handler",
  "POST /mounted handler",
  "POST /reconcile-error handler",
  "POST /clear-reconcile-error handler",
  "POST /provisioned handler",
  "POST /provisioning-readiness handler",
  "POST /git-key handler",
  "POST /git-key/release handler",
  "POST /system-config-status handler",
  "POST /prestop-flush handler",
  "POST /usage-event handler",
  "POST /blob/download-url handler",
  "POST /blob/upload-url handler",
  "POST /blob/manifest/read-url handler",
  "POST /blob/manifest/write-url handler",
  "POST /blob/project/upload-url handler",
  "POST /blob/materialization/manifest/read-url handler",
  "POST /blob/materialization/read-url handler",
  "POST /builder-runtime-state/download-url handler",
  "POST /builder-runtime-state/snapshot-urls handler",
  "POST /builder-runtime-state/prune handler",
  "POST /computer-home/checkpoint-url handler",
  "POST /computer-home/commit handler",
  "POST /computer-home/download-url handler",
  "POST /computer-home/prune handler",
  "POST /agent-anchors/report handler",
  "POST /agent-anchors/read handler",
  "POST /openclaw-boot/claim handler",
  "POST /openclaw-boot/doctor-current handler",
  "POST /openclaw-boot/doctor-complete handler",
  "POST /openclaw-boot/healthy handler",
  "POST /ephemeral-writer/claim handler",
  "POST /schedule-checkpoint handler",
  "POST /workspace-checkpoint handler",
  "POST /schedule-restore handler",
  "POST /vm-runtime handler",
  "POST /computer-egress handler",
  "POST /agent/chat-search handler",
  "POST /agent/chat-history handler",
  "POST /agent/web-search handler",
  "POST /agent/web-extract handler",
  "POST /agent/set-coach-identity brokerRequestLimit(240, gateway) > handler",
  "POST /blob/workspace/upload brokerRequestLimit(1800, gateway) > handler",
];

describe("fleet broker route table", () => {
  it("serves every gateway capability at its method, path and request limit, in registration order", () => {
    expect(routeTable(brokerApp(null).router)).toEqual(EXPECTED_ROUTES);
  });

  it.each<[string, BoundTenant | null, Record<string, unknown>, Record<string, string>]>([
    ["no binding", null, {}, {}],
    ["a user binding", { kind: "user", actor: "user-a" } as unknown as BoundTenant, {}, {}],
    [
      "another gateway's id in the body",
      { kind: "gateway", gatewayId: "gw-a", podName: "gw-a-0" } as BoundTenant,
      { gatewayId: "gw-b" },
      { "POST /blob/workspace/upload": '400 {"error":"invalid_workspace_blob"}' },
    ],
  ])("refuses every route for %s", async (_label, bound, body, validatedBeforeBinding) => {
    const { app, router } = brokerApp(bound);
    const refusals: string[] = [];
    for (const entry of routeTable(router)) {
      const [method, path] = entry.split(" ");
      const res = await request(app)[method.toLowerCase() as "post"](`/internal/fleet${path}`).send(body);
      refusals.push(`${method} ${path} ${res.status} ${JSON.stringify(res.body)}`);
    }
    expect(refusals).toEqual(EXPECTED_ROUTES.map((entry) => {
      const route = entry.split(" ").slice(0, 2).join(" ");
      return `${route} ${validatedBeforeBinding[route] ?? '403 {"error":"forbidden"}'}`;
    }));
  });
});
