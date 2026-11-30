import http from "node:http";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createGatewayRouter } from "./router.js";
import { createGatewayRouterServer, gatewayTargetOrigin } from "./server.js";

const servers: http.Server[] = [];
const directories: string[] = [];

function listen(server: http.Server): Promise<number> {
  servers.push(server);
  return new Promise((resolve) => {
    server.listen(0, "127.0.0.1", () => resolve((server.address() as AddressInfo).port));
  });
}

function echoUpstream(name: string, seen: string[]): http.Server {
  return http.createServer((req, res) => {
    seen.push(`${name} ${req.url}`);
    res.writeHead(200, { "content-type": "text/plain" });
    res.end(`${name}:${req.url}`);
  });
}

afterEach(async () => {
  await Promise.all(servers.splice(0).map((server) => new Promise<void>((resolve) => server.close(() => resolve()))));
  for (const directory of directories.splice(0)) rmSync(directory, { recursive: true, force: true });
});

describe("gatewayTargetOrigin", () => {
  it("sends a gateway listed in the VM routes to its VM and every other gateway to its own edge Service", () => {
    const origin = gatewayTargetOrigin({
      namespace: "octogee",
      edgePort: 3001,
      resolveVmOrigin: (gatewayId) => (gatewayId === "b-vm" ? "http://10.8.0.4:3001" : undefined),
    });

    expect(origin("api", "b-vm")).toBe("http://10.8.0.4:3001");
    expect(origin("api", "walter")).toBe("http://gateway-edge-walter.octogee.svc.cluster.local:3001");
  });
});

describe("gateway affinity through the public /g/<gatewayId>/ prefix", () => {
  it("reaches only the selected gateway's pod, on the internal /api/g/<gatewayId>/ route", async () => {
    const seen: string[] = [];
    const pods = {
      walter: await listen(echoUpstream("walter", seen)),
      jesse: await listen(echoUpstream("jesse", seen)),
    };
    const router = createGatewayRouter({
      namespace: "octogee",
      log: () => undefined,
      targetOriginForGateway: (_surface, serviceId) => `http://127.0.0.1:${pods[serviceId as keyof typeof pods]}`,
    });
    const routerPort = await listen(router);

    const walter = await fetch(`http://127.0.0.1:${routerPort}/g/walter/openclaw/assets/app.js?build=1`);
    const jesse = await fetch(`http://127.0.0.1:${routerPort}/g/jesse/mm/api/v4/users/me`);

    expect(await walter.text()).toBe("walter:/api/g/walter/openclaw/assets/app.js?build=1");
    expect(await jesse.text()).toBe("jesse:/api/g/jesse/mm/api/v4/users/me");
    expect(seen).toEqual([
      "walter /api/g/walter/openclaw/assets/app.js?build=1",
      "jesse /api/g/jesse/mm/api/v4/users/me",
    ]);
  });

  it("routes a VM-hosted gateway named in GATEWAY_VM_ROUTES_FILE to its VM's edge", async () => {
    const seen: string[] = [];
    const vmEdgePort = await listen(echoUpstream("vm", seen));
    const directory = mkdtempSync(join(tmpdir(), "gateway-router-vm-routes-"));
    directories.push(directory);
    const routesFile = join(directory, "routes.json");
    writeFileSync(routesFile, JSON.stringify({ "b-vm": "127.0.0.1" }));
    const info = vi.fn();
    const router = createGatewayRouterServer({
      env: { K8S_NAMESPACE: "octogee", GATEWAY_VM_ROUTES_FILE: routesFile },
      log: () => undefined,
      warn: () => undefined,
      info,
      edgePort: vmEdgePort,
    });
    const routerPort = await listen(router);

    const res = await fetch(`http://127.0.0.1:${routerPort}/g/b-vm/chat?x=1`);

    expect(res.status).toBe(200);
    expect(await res.text()).toBe("vm:/api/g/b-vm/chat?x=1");
    expect(info).toHaveBeenCalledWith("[gateway-router] vm routes loaded", { count: 1 });
  });

  it("answers its own health check without dialing a gateway", async () => {
    const router = createGatewayRouterServer({
      env: { K8S_NAMESPACE: "octogee" },
      log: () => undefined,
      warn: () => undefined,
      info: () => undefined,
    });
    const routerPort = await listen(router);

    const res = await fetch(`http://127.0.0.1:${routerPort}/health`);

    expect(res.status).toBe(200);
    expect(await res.json()).toEqual({ status: "ok", service: "gateway-router" });
  });
});
