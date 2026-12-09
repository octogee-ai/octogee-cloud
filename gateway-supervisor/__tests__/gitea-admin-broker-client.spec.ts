import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";

import { internalFetch } from "../lib/internal-fetch.js";
import {
  brokeredGitHost as broker,
  clearAllCachedGiteaHttpTokens,
  ensureGiteaHttpToken,
  getCachedGiteaHttpToken,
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
});
