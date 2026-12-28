import { randomUUID } from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import type { AddressInfo } from "node:net";
import os from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { WebSocketServer } from "ws";
import { bootstrapWorkspaceIdentities } from "../bootstrap.js";

interface StoredProfile { id: string; uid: string; role: string | null }
type Request = Parameters<typeof bootstrapWorkspaceIdentities>[0]["request"];

const closers: Array<() => Promise<void> | void> = [];
afterEach(async () => {
  vi.restoreAllMocks();
  for (const close of closers.splice(0)) await close();
});

function fixture() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "workspace-bootstrap-"));
  closers.push(() => fs.rmSync(dir, { recursive: true, force: true }));
  const env: NodeJS.ProcessEnv = { OPENCLAW_DIR: dir, GATEWAY_ID: "b-alice", GATEWAY_CLASS: "isolated", OPENCLAW_CONTROL_IDENTITY: "per-user" };
  const profiles: StoredProfile[] = [];
  const signIn = vi.fn(async (uid: string) => {
    let profile = profiles.find(entry => entry.uid === uid);
    if (!profile) profiles.push(profile = { id: `native-${uid}`, uid, role: null });
    return { id: profile.id, role: profile.role };
  });
  const request = vi.fn(async (method: string, params: Record<string, unknown>, options: { scopes: string[] }) => {
    expect([method, options.scopes]).toEqual(["users.setRole", ["operator.admin"]]);
    profiles.find(entry => entry.id === params.profileId)!.role = params.role as string;
  });
  const claim = (ownerUid: string) => fs.writeFileSync(path.join(dir, "builder-claim.json"), JSON.stringify({
    schemaVersion: 1, gatewayId: env.GATEWAY_ID, ownerUid, builderSlug: ownerUid, leaseId: null, generation: null, claimedAt: 1, overlayAppliedAt: null,
  }));
  const boot = () => {
    fs.writeFileSync(path.join(dir, "workspace-identity-boot"), randomUUID());
    fs.rmSync(path.join(dir, "workspace-identity-ready"), { force: true });
  };
  const ready = () => fs.existsSync(path.join(dir, "workspace-identity-ready"))
    && fs.readFileSync(path.join(dir, "workspace-identity-ready"), "utf8") === fs.readFileSync(path.join(dir, "workspace-identity-boot"), "utf8");
  claim("alice");
  boot();
  const run = (overrides: NodeJS.ProcessEnv = {}) => bootstrapWorkspaceIdentities({ env: { ...env, ...overrides }, request: request as Request, signIn });
  return { env, dir, profiles, signIn, request: request as Request, setRole: request, claim, boot, ready, run };
}

async function nativeGateway(signIn: (uid: string) => Promise<{ id: string; role: string | null }>) {
  const server = http.createServer();
  const sockets = new WebSocketServer({ server });
  const calls: string[] = [];
  sockets.on("connection", (socket, connection) => {
    const user = String(connection.headers["x-octogee-user"]);
    socket.send(JSON.stringify({ type: "event", event: "connect.challenge", payload: { nonce: "n" } }));
    socket.on("message", async raw => {
      const { id, method } = JSON.parse(raw.toString()) as { id: string; method: string };
      calls.push(`${user} ${method}`);
      const payload = method === "connect" ? { type: "hello-ok" } : { profile: await signIn(user) };
      socket.send(JSON.stringify({ type: "res", id, ok: true, payload }));
    });
  });
  await new Promise<void>(resolve => server.listen(0, "127.0.0.1", resolve));
  closers.push(() => new Promise(resolve => {
    for (const client of sockets.clients) client.terminate();
    sockets.close(() => server.close(() => resolve()));
  }));
  return { url: `http://127.0.0.1:${(server.address() as AddressInfo).port}`, calls };
}

describe("workspace identity initialization", () => {
  it("signs in as each identity over the gateway's own socket and assigns its role", async () => {
    const f = fixture();
    vi.spyOn(os, "networkInterfaces").mockReturnValue({ eth0: [{ address: "10.8.0.4", family: "IPv4", internal: false } as os.NetworkInterfaceInfo] });
    const gateway = await nativeGateway(f.signIn);
    await bootstrapWorkspaceIdentities({ env: { ...f.env, OPENCLAW_GATEWAY_URL: gateway.url, API_PUBLIC_URL: "https://api.example.com" }, request: f.request });
    const identities = ["svc:gateway-edge", "svc:octogee-provisioner", "alice"];
    expect(gateway.calls).toEqual(identities.flatMap(uid => [`${uid} connect`, `${uid} users.self`]));
    expect(f.profiles.map(({ uid, role }) => [uid, role])).toEqual([[identities[0], "service"], [identities[1], "service"], [identities[2], "admin"]]);
    expect(f.ready()).toBe(true);
  });

  it("repairs changed roles on a later boot and leaves correct ones alone", async () => {
    const f = fixture();
    await f.run();
    f.profiles[1].role = "member";
    f.profiles[2].role = "custom";
    f.env.GATEWAY_ID = "b-alice-replacement";
    f.claim("alice");
    f.boot();
    expect(f.ready()).toBe(false);
    f.setRole.mockClear();
    await f.run();
    expect(f.profiles.map(profile => profile.role)).toEqual(["service", "service", "admin"]);
    expect(f.setRole).toHaveBeenCalledTimes(2);
    expect(f.ready()).toBe(true);
  });

  it("resumes after a crash between profile creation and role assignment", async () => {
    const f = fixture();
    f.signIn.mockImplementationOnce(async uid => {
      f.profiles.push({ id: "created-before-crash", uid, role: null });
      throw new Error("interrupted");
    });
    await expect(f.run()).rejects.toThrow("interrupted");
    expect(f.ready()).toBe(false);
    await f.run();
    expect(f.profiles[0]).toMatchObject({ id: "created-before-crash", role: "service" });
    expect(f.ready()).toBe(true);
  });

  it("stays unready when a role cannot be written or another boot begins", async () => {
    const f = fixture();
    f.setRole.mockRejectedValueOnce(new Error("role write refused"));
    await expect(f.run()).rejects.toThrow("role write refused");
    expect(f.ready()).toBe(false);
    f.setRole.mockImplementationOnce(async () => f.boot());
    await expect(f.run()).rejects.toThrow("boot changed");
    expect(f.ready()).toBe(false);
  });

  it("admits only the claimed owner, and never a second one", async () => {
    const f = fixture();
    await f.run();
    f.claim("bob");
    f.boot();
    await expect(f.run()).rejects.toThrow("does not match");
    fs.rmSync(path.join(f.dir, "builder-claim.json"));
    await expect(f.run({ GATEWAY_OWNER_UID: "mallory" })).rejects.toThrow("claimed owner");
    expect(f.profiles.map(profile => profile.uid)).not.toContain("bob");
    expect(f.ready()).toBe(false);
  });

  it("does nothing on a gateway without per-user identities", async () => {
    const f = fixture();
    await f.run({ GATEWAY_CLASS: "shared" });
    await f.run({ GATEWAY_CLASS: "operator" });
    await f.run({ OPENCLAW_CONTROL_IDENTITY: "shared-operator" });
    expect(f.signIn).not.toHaveBeenCalled();
    expect(f.ready()).toBe(false);
  });
});
