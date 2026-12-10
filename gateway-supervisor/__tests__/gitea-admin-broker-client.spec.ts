import { spawn } from "node:child_process";
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";

import { internalFetch } from "../lib/internal-fetch.js";
import {
  brokeredGitHost as broker,
  clearAllCachedGiteaHttpTokens,
  clearCachedGiteaHttpToken,
  ensureGiteaHttpToken,
  ensureGiteaHttpTokenSync,
  getCachedGiteaHttpToken,
  giteaHttpTokenIsReadOnly,
  parseGiteaHttpToken,
} from "../lib/gitea-admin-broker-client.js";

vi.mock("../lib/internal-fetch.js", () => ({ internalFetch: vi.fn() }));

const mockFetch = vi.mocked(internalFetch);
const DEFAULT_BASE = "http://127.0.0.1:3001";

function reply(status: number, body: unknown = {}): Response {
  const noBody = status === 204;
  return new Response(noBody ? null : JSON.stringify(body), { status });
}

function lastCall(): { url: string; method: string; body: unknown } {
  const [url, init] = mockFetch.mock.calls.at(-1)!;
  return {
    url: String(url),
    method: (init?.method ?? "GET") as string,
    body: init?.body ? JSON.parse(init.body as string) : undefined,
  };
}

describe("brokeredGitHost → Gitea admin broker (HTTP short-lived bearer auth)", () => {
  beforeEach(() => {
    delete process.env.GATEWAY_EDGE_INTERNAL_URL;
    delete process.env.GITEA_ADMIN_BROKER_URL;
    mockFetch.mockReset();
    clearAllCachedGiteaHttpTokens();
  });
  afterEach(() => {
    delete process.env.GATEWAY_EDGE_INTERNAL_URL;
    delete process.env.GITEA_ADMIN_BROKER_URL;
    clearAllCachedGiteaHttpTokens();
  });

  it("issueHttpToken POSTs slug to /internal/gitea/http-token and caches in memory until near expiry", async () => {
    const now = 1_700_000_000_000;
    mockFetch.mockResolvedValueOnce(reply(200, {
      username: "ws-acme",
      token: "short-tok-1",
      authorizationHeader: "Basic d3MtYWNtZTpzaG9ydC10b2stMQ==",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: now + 300_000,
    }));

    const first = await ensureGiteaHttpToken("acme", { now });
    expect(first.token).toBe("short-tok-1");
    expect(lastCall()).toMatchObject({
      url: `${DEFAULT_BASE}/internal/gitea/http-token`,
      method: "POST",
      body: { slug: "acme" },
    });
    expect(getCachedGiteaHttpToken("acme", now + 10_000)?.token).toBe("short-tok-1");

    const cached = await ensureGiteaHttpToken("acme", { now: now + 60_000 });
    expect(cached.token).toBe("short-tok-1");
    expect(mockFetch).toHaveBeenCalledTimes(1);

    mockFetch.mockResolvedValueOnce(reply(200, {
      username: "ws-acme",
      token: "short-tok-2",
      authorizationHeader: "Basic d3MtYWNtZTpzaG9ydC10b2stMg==",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: now + 600_000,
    }));
    const refreshed = await ensureGiteaHttpToken("acme", { now: now + 280_000 });
    expect(refreshed.token).toBe("short-tok-2");
    expect(mockFetch).toHaveBeenCalledTimes(2);
  });

  it("fails loud when /internal/gitea/http-token returns non-2xx", async () => {
    mockFetch.mockResolvedValueOnce(reply(403, { error: "slug is not assigned to this gateway" }));
    await expect(broker.issueHttpToken("acme")).rejects.toThrow(/403/);
  });

  it("makes zero HTTP calls on retired SSH key methods (registerKey, listKeys, releaseKey)", async () => {
    await broker.registerKey("acme", "ssh-ed25519 AAA");
    expect(await broker.listKeys("acme")).toEqual([]);
    await broker.releaseKey("acme", "ssh-ed25519 AAA");
    expect(mockFetch).not.toHaveBeenCalled();
  });

  it("ensureOwner POSTs slug", async () => {
    mockFetch.mockResolvedValueOnce(reply(204));
    await broker.ensureOwner("acme");
    expect(lastCall()).toMatchObject({
      url: `${DEFAULT_BASE}/internal/gitea/ensure-org`,
      method: "POST",
      body: { slug: "acme" },
    });
  });

  it("ensureRepo workspace, system-config, project, and project-coaches POST to expected routes", async () => {
    mockFetch.mockResolvedValue(reply(204));
    await broker.ensureRepo("acme", { kind: "workspace" });
    expect(lastCall()).toMatchObject({ url: `${DEFAULT_BASE}/internal/gitea/ensure-workspace-repo`, body: { slug: "acme" } });
    await broker.ensureRepo("acme", { kind: "system-config" });
    expect(lastCall()).toMatchObject({ url: `${DEFAULT_BASE}/internal/gitea/ensure-system-config-repo`, body: { slug: "acme" } });
    await broker.ensureRepo("acme", { kind: "project", projectSlug: "mygame" });
    expect(lastCall()).toMatchObject({ url: `${DEFAULT_BASE}/internal/gitea/ensure-project-repo`, body: { slug: "acme", projectName: "mygame" } });
    await broker.ensureRepo("acme", { kind: "project-coaches" });
    expect(lastCall()).toMatchObject({ url: `${DEFAULT_BASE}/internal/gitea/ensure-project-coach-repo`, body: { slug: "acme" } });
  });

  it("repoExists GETs and archiveRepo POSTs, honoring GITEA_ADMIN_BROKER_URL over GATEWAY_EDGE_INTERNAL_URL", async () => {
    process.env.GATEWAY_EDGE_INTERNAL_URL = "http://localhost:9999";
    process.env.GITEA_ADMIN_BROKER_URL = "http://octogee-api.shared-test.svc.cluster.local:3001";
    mockFetch.mockResolvedValueOnce(reply(200, { exists: true }));
    expect(await broker.repoExists({ owner: "acme", repo: "workspace" })).toBe(true);
    expect(lastCall().url).toBe("http://octogee-api.shared-test.svc.cluster.local:3001/internal/gitea/repo-exists?org=acme&repo=workspace");

    mockFetch.mockResolvedValueOnce(reply(204));
    await broker.archiveRepo({ owner: "acme", repo: "workspace" });
    expect(lastCall().url).toBe("http://octogee-api.shared-test.svc.cluster.local:3001/internal/gitea/archive-repo");
  });

  it("rejects CRLF/control chars in authorizationHeader and non-origin remoteBaseUrl in parseGiteaHttpToken", () => {
    const valid = {
      username: "ws-acme",
      token: "tok-1",
      authorizationHeader: "Basic d3MtYWNtZTp0b2stMQ==",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: Date.now() + 60_000,
    };
    expect(parseGiteaHttpToken(valid).remoteBaseUrl).toBe("http://gitea-http.octogee.svc.cluster.local:3000");

    expect(() => parseGiteaHttpToken({
      ...valid,
      authorizationHeader: "Basic d3MtYWNtZTp0b2stMQ==\r\nX-Injected: evil",
    })).toThrow(/forbidden characters/);
    expect(() => parseGiteaHttpToken({
      ...valid,
      authorizationHeader: "Basic d3MtYWNtZTp0b2stMQ==\n[core]",
    })).toThrow(/forbidden characters/);
    expect(() => parseGiteaHttpToken({
      ...valid,
      remoteBaseUrl: "http://gitea.test/path/not-origin",
    })).toThrow(/origin-only/);
    expect(() => parseGiteaHttpToken({
      ...valid,
      remoteBaseUrl: "http://user:pass@gitea.test",
    })).toThrow(/origin-only/);
    expect(() => parseGiteaHttpToken({
      ...valid,
      remoteBaseUrl: "file:///etc/passwd",
    })).toThrow(/origin-only/);
  });

  it("does not re-cache an in-flight token after clearCachedGiteaHttpToken runs on unmount", async () => {
    let resolveFetch!: (resp: Response) => void;
    mockFetch.mockImplementationOnce(() => new Promise<Response>((resolve) => {
      resolveFetch = resolve;
    }));

    const pending = ensureGiteaHttpToken("acme", { now: 1_700_000_000_000 });
    clearCachedGiteaHttpToken("acme");
    resolveFetch(reply(200, {
      username: "ws-acme",
      token: "stale-after-unmount",
      authorizationHeader: "Basic d3MtYWNtZTpzdGFsZQ==",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: 1_700_000_300_000,
    }));

    await pending;
    expect(getCachedGiteaHttpToken("acme", 1_700_000_001_000)).toBeNull();
  });

  it("synchronously refreshes and caches a token from the broker when the cache is cold or expired", async () => {
    const brokerScript = `
      import * as http from "node:http";
      let count = 0;
      const server = http.createServer((req, res) => {
        const chunks = [];
        req.on("data", (c) => chunks.push(c));
        req.on("end", () => {
          count += 1;
          const body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
          const tok = "sync-tok-" + count;
          res.writeHead(200, { "content-type": "application/json" });
          res.end(JSON.stringify({
            username: "ws-" + body.slug,
            token: tok,
            authorizationHeader: "Basic " + Buffer.from("ws-" + body.slug + ":" + tok, "utf8").toString("base64"),
            remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
            expiresAt: Date.now() + 300000,
          }));
        });
      });
      server.listen(0, "127.0.0.1", () => {
        process.stdout.write(String(server.address().port) + "\\n");
      });
    `;
    const child = spawn(process.execPath, ["--input-type=module", "-e", brokerScript], {
      stdio: ["ignore", "pipe", "pipe"],
    });
    const port = await new Promise<number>((resolve, reject) => {
      let out = "";
      child.stdout.on("data", (chunk: Buffer) => {
        out += chunk.toString("utf8");
        if (out.includes("\n")) resolve(Number(out.trim()));
      });
      child.once("error", reject);
      child.once("exit", (code) => reject(new Error(`broker exited early: ${String(code)}`)));
    });
    try {
      process.env.GITEA_ADMIN_BROKER_URL = `http://127.0.0.1:${port}`;
      const first = ensureGiteaHttpTokenSync("acme");
      expect(first?.token).toBe("sync-tok-1");
      expect(getCachedGiteaHttpToken("acme")?.token).toBe("sync-tok-1");

      const cached = ensureGiteaHttpTokenSync("acme");
      expect(cached?.token).toBe("sync-tok-1");

      const refreshed = ensureGiteaHttpTokenSync("acme", { forceRefresh: true });
      expect(refreshed?.token).toBe("sync-tok-2");
    } finally {
      child.kill("SIGTERM");
    }
  });

  it("refreshes a cached read-only standby token when requireWrite is requested (async and sync)", async () => {
    const now = 1_700_000_000_000;
    mockFetch
      .mockResolvedValueOnce(reply(200, {
        username: "ws-acme",
        token: "standby-ro-tok",
        authorizationHeader: "Basic d3MtYWNtZTpzdGFuZGJ5LXJvLXRvaw==",
        remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
        expiresAt: now + 300_000,
        scopes: ["read:repository"],
      }))
      .mockResolvedValueOnce(reply(200, {
        username: "ws-acme",
        token: "serving-rw-tok",
        authorizationHeader: "Basic d3MtYWNtZTpzZXJ2aW5nLXJ3LXRvaw==",
        remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
        expiresAt: now + 300_000,
        scopes: ["write:repository"],
      }));

    const ro = await ensureGiteaHttpToken("acme", { now });
    expect(giteaHttpTokenIsReadOnly(ro)).toBe(true);
    expect(ro.scopes).toEqual(["read:repository"]);

    const stillCached = await ensureGiteaHttpToken("acme", { now: now + 10_000 });
    expect(stillCached.token).toBe("standby-ro-tok");
    expect(mockFetch).toHaveBeenCalledTimes(1);

    const upgraded = await ensureGiteaHttpToken("acme", { now: now + 10_000, requireWrite: true });
    expect(upgraded.token).toBe("serving-rw-tok");
    expect(giteaHttpTokenIsReadOnly(upgraded)).toBe(false);
    expect(mockFetch).toHaveBeenCalledTimes(2);

    const cachedRw = await ensureGiteaHttpToken("acme", { now: now + 20_000, requireWrite: true });
    expect(cachedRw.token).toBe("serving-rw-tok");
    expect(mockFetch).toHaveBeenCalledTimes(2);

    expect(() => parseGiteaHttpToken({
      username: "ws-acme",
      token: "tok",
      authorizationHeader: "Basic d3MtYWNtZTp0b2s=",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: now + 60_000,
      scopes: ["read:repository\r\n"],
    })).toThrow(/invalid scopes/);
  });

  it("re-fetches for requireWrite when an in-flight request resolves to a read-only token", async () => {
    const now = 1_700_000_000_000;
    let resolveReadOnly!: (resp: Response) => void;
    const readOnlyDeferred = new Promise<Response>((resolve) => { resolveReadOnly = resolve; });
    mockFetch
      .mockImplementationOnce(() => readOnlyDeferred)
      .mockResolvedValueOnce(reply(200, {
        username: "ws-acme",
        token: "serving-rw-after-race",
        authorizationHeader: "Basic d3MtYWNtZTpzZXJ2aW5nLXJ3LWFmdGVyLXJhY2U=",
        remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
        expiresAt: now + 300_000,
        scopes: ["write:repository"],
      }));

    const inFlightRead = ensureGiteaHttpToken("acme", { now });
    const concurrentWrite = ensureGiteaHttpToken("acme", { now, requireWrite: true });
    await vi.waitFor(() => expect(mockFetch).toHaveBeenCalledTimes(1));

    resolveReadOnly(reply(200, {
      username: "ws-acme",
      token: "standby-ro-during-race",
      authorizationHeader: "Basic d3MtYWNtZTpzdGFuZGJ5LXJvLWR1cmluZy1yYWNl",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: now + 300_000,
      scopes: ["read:repository"],
    }));

    expect((await inFlightRead).token).toBe("standby-ro-during-race");
    expect((await concurrentWrite).token).toBe("serving-rw-after-race");
    expect(giteaHttpTokenIsReadOnly(await concurrentWrite)).toBe(false);
    expect(mockFetch).toHaveBeenCalledTimes(2);
  });

  it("synchronously refreshes a cached read-only standby token when requireWrite is requested", async () => {
    const brokerScript = `
      import * as http from "node:http";
      let count = 0;
      const server = http.createServer((req, res) => {
        const chunks = [];
        req.on("data", (c) => chunks.push(c));
        req.on("end", () => {
          count += 1;
          const body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
          const scopes = count === 1 ? ["read:repository"] : ["write:repository"];
          const tok = count === 1 ? "sync-ro-tok" : "sync-rw-tok";
          res.writeHead(200, { "content-type": "application/json" });
          res.end(JSON.stringify({
            username: "ws-" + body.slug,
            token: tok,
            authorizationHeader: "Basic " + Buffer.from("ws-" + body.slug + ":" + tok, "utf8").toString("base64"),
            remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
            expiresAt: Date.now() + 300000,
            scopes,
          }));
        });
      });
      server.listen(0, "127.0.0.1", () => {
        process.stdout.write(String(server.address().port) + "\\n");
      });
    `;
    const child = spawn(process.execPath, ["--input-type=module", "-e", brokerScript], {
      stdio: ["ignore", "pipe", "pipe"],
    });
    const port = await new Promise<number>((resolve, reject) => {
      let out = "";
      child.stdout.on("data", (chunk: Buffer) => {
        out += chunk.toString("utf8");
        if (out.includes("\n")) resolve(Number(out.trim()));
      });
      child.once("error", reject);
      child.once("exit", (code) => reject(new Error(`broker exited early: ${String(code)}`)));
    });
    try {
      process.env.GITEA_ADMIN_BROKER_URL = `http://127.0.0.1:${port}`;
      const ro = ensureGiteaHttpTokenSync("acme");
      expect(ro?.token).toBe("sync-ro-tok");
      expect(giteaHttpTokenIsReadOnly(ro)).toBe(true);

      const stillRo = ensureGiteaHttpTokenSync("acme");
      expect(stillRo?.token).toBe("sync-ro-tok");

      const upgraded = ensureGiteaHttpTokenSync("acme", { requireWrite: true });
      expect(upgraded?.token).toBe("sync-rw-tok");
      expect(giteaHttpTokenIsReadOnly(upgraded)).toBe(false);
    } finally {
      child.kill("SIGTERM");
    }
  });
});
