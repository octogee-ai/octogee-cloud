import http from "node:http";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import { verifyAgentControlRouterRequest } from "@octogee/shared/server/agent-control-signatures";
import { createMattermostCallbackRouterServer } from "./server.js";
import { signingKey, verificationKey } from "./test-setup/signature-keys.js";

const servers: http.Server[] = [];
const directories: string[] = [];
const quiet = () => undefined;

function listen(server: http.Server): Promise<number> {
  servers.push(server);
  return new Promise((resolve) => {
    server.listen(0, "127.0.0.1", () => resolve((server.address() as AddressInfo).port));
  });
}

function verifyingUpstream(name: string, seen: string[]): http.Server {
  return http.createServer(async (req, res) => {
    const chunks: Buffer[] = [];
    for await (const chunk of req) chunks.push(Buffer.from(chunk));
    const verified = verifyAgentControlRouterRequest(Buffer.concat(chunks), {
      gatewayId: String(req.headers["x-octogee-agent-control-gateway"]),
      timestamp: String(req.headers["x-octogee-agent-control-timestamp"]),
      signature: String(req.headers["x-octogee-agent-control-signature"]),
    }, verificationKey, Number(req.headers["x-octogee-agent-control-timestamp"]));
    seen.push(`${name} ${req.url} ${verified ? "verified" : "unverified"}`);
    res.end(name);
  });
}

afterEach(async () => {
  await Promise.all(servers.splice(0).map((server) => new Promise<void>((resolve) => server.close(() => resolve()))));
  for (const directory of directories.splice(0)) rmSync(directory, { recursive: true, force: true });
});

describe("Mattermost callback router server", () => {
  it("refuses to start without AGENT_CONTROL_ROUTER_KEY", () => {
    expect(() => createMattermostCallbackRouterServer({
      env: { K8S_NAMESPACE: "octogee" },
      log: quiet,
      warn: quiet,
      info: quiet,
    })).toThrow();
  });

  it("signs with AGENT_CONTROL_ROUTER_KEY and sends a gateway named in GATEWAY_VM_ROUTES_FILE to its VM's edge", async () => {
    const seen: string[] = [];
    const vmEdgePort = await listen(verifyingUpstream("vm", seen));
    const sharedPort = await listen(verifyingUpstream("shared", seen));
    const directory = mkdtempSync(join(tmpdir(), "mattermost-callback-router-vm-routes-"));
    directories.push(directory);
    const routesFile = join(directory, "routes.json");
    writeFileSync(routesFile, JSON.stringify({ "b-vm": "127.0.0.1" }));
    const router = createMattermostCallbackRouterServer({
      env: { K8S_NAMESPACE: "octogee", AGENT_CONTROL_ROUTER_KEY: signingKey, GATEWAY_VM_ROUTES_FILE: routesFile },
      edgePort: vmEdgePort,
      targetOrigin: () => `http://127.0.0.1:${sharedPort}`,
      log: quiet,
      warn: quiet,
      info: quiet,
    });
    const routerPort = await listen(router);

    const send = (gatewayId: string) => fetch(
      `http://127.0.0.1:${routerPort}/internal/openclaw/mattermost/${gatewayId}/mattermost/interactions/default`,
      { method: "POST", body: '{"context":{"action":"approve"}}' },
    ).then((response) => response.text());

    expect(await send("b-vm")).toBe("vm");
    expect(await send("walter")).toBe("shared");
    expect(seen).toEqual([
      "vm /api/g/b-vm/internal/openclaw/mattermost/interactions/default verified",
      "shared /api/g/walter/internal/openclaw/mattermost/interactions/default verified",
    ]);
  });

  it("answers /health without contacting a gateway", async () => {
    const router = createMattermostCallbackRouterServer({
      env: { K8S_NAMESPACE: "octogee", AGENT_CONTROL_ROUTER_KEY: signingKey },
      targetOrigin: () => {
        throw new Error("health contacted a gateway");
      },
      log: quiet,
      warn: quiet,
      info: quiet,
    });
    const routerPort = await listen(router);

    const response = await fetch(`http://127.0.0.1:${routerPort}/health`);

    expect(response.status).toBe(200);
    expect(await response.json()).toEqual({ status: "ok" });
  });
});
