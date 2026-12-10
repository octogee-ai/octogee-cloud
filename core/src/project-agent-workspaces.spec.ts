import { execFileSync, spawn } from "node:child_process";
import * as fs from "node:fs/promises";
import http from "node:http";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { projectAgentRepoTransport, projectAgentWorkspace, restoreProjectAgentWorkspaces, saveProjectAgentWorkspaces } from "./project-agent-workspaces.js";
import { clearWorkspaceGiteaHttpTokenCache, seedWorkspaceGiteaHttpToken } from "./workspace/workspace-git.js";

const roots: string[] = [];
afterEach(async () => {
  clearWorkspaceGiteaHttpTokenCache();
  await Promise.all(roots.splice(0).map(root => fs.rm(root, { recursive: true, force: true })));
});

async function fixture() {
  const root = await fs.mkdtemp(path.join(await fs.realpath(tmpdir()), "project-agents-test-"));
  roots.push(root);
  const remote = path.join(root, "project_coaches.git");
  execFileSync("/usr/bin/git", ["init", "--bare", "--initial-branch=main", remote]);
  const customerDir = path.join(root, "customers", "alice");
  const workspace = projectAgentWorkspace(customerDir, "orbit");
  await fs.mkdir(path.join(workspace, "memory"), { recursive: true });
  await fs.writeFile(path.join(workspace, "AGENTS.md"), "original instructions");
  await fs.writeFile(path.join(workspace, "IDENTITY.md"), "original persona");
  return { remote, customerDir, workspace, transport: { remote, ssh: "" }, slug: "alice", projects: ["orbit"] };
}

function tree(remote: string): string {
  return execFileSync("/usr/bin/git", ["--git-dir", remote, "ls-tree", "-r", "--name-only", "main"], { encoding: "utf8" });
}

it("builds Wave 2 HTTP Git transport with host-scoped bearer credentials and zero SSH keys", () => {
  vi.stubEnv("GITEA_URL", "http://octogee-gitea-http.octogee-test.svc.cluster.local:3000");
  try {
    const authHeader = `Basic ${Buffer.from("ws-alice:tok-123", "utf8").toString("base64")}`;
    const transport = projectAgentRepoTransport(
      { customerDir: "/home/node/.openclaw/customers/alice", slug: "alice" },
      {
        authorizationHeader: authHeader,
        remoteBaseUrl: "http://octogee-gitea-http.octogee-test.svc.cluster.local:3000",
      },
    );
    expect(transport.remote).toBe("http://octogee-gitea-http.octogee-test.svc.cluster.local:3000/alice/project_coaches.git");
    expect(transport.ssh).toBeUndefined();
    expect(transport.env).toEqual({
      GIT_CONFIG_COUNT: "2",
      GIT_CONFIG_KEY_0: "http.http://octogee-gitea-http.octogee-test.svc.cluster.local:3000.extraHeader",
      GIT_CONFIG_VALUE_0: `Authorization: ${authHeader}`,
      GIT_CONFIG_KEY_1: "http.followRedirects",
      GIT_CONFIG_VALUE_1: "false",
    });
  } finally {
    vi.unstubAllEnvs();
  }
});

async function startProjectAgentHttpFixture(writeAuth: string) {
  const root = await fs.mkdtemp(path.join(await fs.realpath(tmpdir()), "project-agents-http-"));
  roots.push(root);
  const bareRoot = path.join(root, "gitea");
  const bareRepo = path.join(bareRoot, "alice", "project_coaches.git");
  await fs.mkdir(path.dirname(bareRepo), { recursive: true });
  execFileSync("/usr/bin/git", ["init", "--bare", "--initial-branch=main", bareRepo]);
  execFileSync("/usr/bin/git", ["--git-dir", bareRepo, "config", "http.receivepack", "true"]);

  const seenAuth: Array<string | undefined> = [];
  const backendPath = path.join(execFileSync("/usr/bin/git", ["--exec-path"], { encoding: "utf8" }).trim(), "git-http-backend");
  const gitServer = http.createServer((req, res) => {
    seenAuth.push(req.headers.authorization);
    if (req.headers.authorization !== writeAuth) {
      res.writeHead(401, { "WWW-Authenticate": 'Basic realm="git"' });
      res.end("unauthorized");
      return;
    }
    const parsed = new URL(req.url ?? "/", "http://127.0.0.1");
    const backend = spawn(backendPath, [], {
      env: {
        ...process.env,
        GIT_PROJECT_ROOT: bareRoot,
        GIT_HTTP_EXPORT_ALL: "1",
        PATH_INFO: parsed.pathname,
        QUERY_STRING: parsed.search.slice(1),
        REQUEST_METHOD: req.method ?? "GET",
        CONTENT_TYPE: req.headers["content-type"] ?? "",
        CONTENT_LENGTH: req.headers["content-length"] ?? "",
        REMOTE_USER: "ws-alice",
      },
      stdio: ["pipe", "pipe", "pipe"],
    });
    req.pipe(backend.stdin);
    const chunks: Buffer[] = [];
    backend.stdout.on("data", (chunk: Buffer) => chunks.push(chunk));
    backend.on("close", () => {
      const raw = Buffer.concat(chunks);
      const sep = raw.indexOf("\r\n\r\n");
      const headerText = sep >= 0 ? raw.subarray(0, sep).toString("utf8") : "";
      const body = sep >= 0 ? raw.subarray(sep + 4) : raw;
      const headers: Record<string, string> = {};
      let status = 200;
      for (const line of headerText.split(/\r?\n/)) {
        const idx = line.indexOf(":");
        if (idx <= 0) continue;
        const name = line.slice(0, idx).trim();
        const value = line.slice(idx + 1).trim();
        if (name.toLowerCase() === "status") status = Number.parseInt(value, 10) || 200;
        else headers[name] = value;
      }
      res.writeHead(status, headers);
      res.end(body);
    });
  });

  await new Promise<void>((resolve) => gitServer.listen(0, "127.0.0.1", resolve));
  const gitPort = (gitServer.address() as { port: number }).port;
  const gitOrigin = `http://127.0.0.1:${gitPort}`;

  let brokerCalls = 0;
  const brokerServer = http.createServer((req, res) => {
    if (req.method === "POST" && req.url === "/internal/gitea/http-token") {
      brokerCalls += 1;
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({
        username: "ws-alice",
        token: "write-tok",
        authorizationHeader: writeAuth,
        remoteBaseUrl: gitOrigin,
        expiresAt: Date.now() + 300_000,
        scopes: ["write:repository"],
      }));
      return;
    }
    res.writeHead(404);
    res.end();
  });
  await new Promise<void>((resolve) => brokerServer.listen(0, "127.0.0.1", resolve));
  const brokerPort = (brokerServer.address() as { port: number }).port;

  return {
    root,
    bareRepo,
    gitOrigin,
    brokerUrl: `http://127.0.0.1:${brokerPort}`,
    seenAuth,
    brokerCalls: () => brokerCalls,
    close: async () => {
      await new Promise<void>((resolve) => brokerServer.close(() => resolve()));
      await new Promise<void>((resolve) => gitServer.close(() => resolve()));
    },
  };
}

it("fetches project agent repo over Wave 2 HTTP Git auth without SSH keys and refreshes on 401", async () => {
  const staleAuth = `Basic ${Buffer.from("ws-alice:stale-tok", "utf8").toString("base64")}`;
  const freshAuth = `Basic ${Buffer.from("ws-alice:write-tok", "utf8").toString("base64")}`;
  const httpFixture = await startProjectAgentHttpFixture(freshAuth);
  const customerDir = path.join(httpFixture.root, "customers", "alice");
  await fs.mkdir(customerDir, { recursive: true });

  vi.stubEnv("GITEA_URL", httpFixture.gitOrigin);
  vi.stubEnv("GATEWAY_EDGE_INTERNAL_URL", "http://127.0.0.1:1");
  vi.stubEnv("OCTOGEE_API_URL", httpFixture.brokerUrl);
  seedWorkspaceGiteaHttpToken("alice", {
    username: "ws-alice",
    token: "stale-tok",
    authorizationHeader: staleAuth,
    remoteBaseUrl: httpFixture.gitOrigin,
    expiresAt: Date.now() + 300_000,
    scopes: ["read:repository"],
  });

  try {
    await restoreProjectAgentWorkspaces({ customerDir, slug: "alice", projects: ["orbit"] });
    expect(httpFixture.brokerCalls()).toBe(1);
    expect(httpFixture.seenAuth).toEqual([staleAuth, freshAuth]);
  } finally {
    vi.unstubAllEnvs();
    await httpFixture.close();
  }
});

describe.skipIf(process.platform !== "linux")("private project agent repository", () => {
  it("saves and restores project agent workspaces over Wave 2 HTTP Git auth without SSH keys and refreshes on 401", async () => {
    const staleAuth = `Basic ${Buffer.from("ws-alice:stale-tok", "utf8").toString("base64")}`;
    const writeAuth = `Basic ${Buffer.from("ws-alice:write-tok", "utf8").toString("base64")}`;
    const httpFixture = await startProjectAgentHttpFixture(writeAuth);
    const customerDir = path.join(httpFixture.root, "customers", "alice");
    const workspace = projectAgentWorkspace(customerDir, "orbit");
    await fs.mkdir(workspace, { recursive: true });
    await fs.writeFile(path.join(workspace, "AGENTS.md"), "http instructions");
    await fs.writeFile(path.join(workspace, "IDENTITY.md"), "http persona");

    vi.stubEnv("GITEA_URL", httpFixture.gitOrigin);
    vi.stubEnv("GITEA_ADMIN_BROKER_URL", httpFixture.brokerUrl);
    seedWorkspaceGiteaHttpToken("alice", {
      username: "ws-alice",
      token: "stale-tok",
      authorizationHeader: staleAuth,
      remoteBaseUrl: httpFixture.gitOrigin,
      expiresAt: Date.now() + 300_000,
      scopes: ["write:repository"],
    });

    try {
      await saveProjectAgentWorkspaces({ customerDir, slug: "alice", projects: ["orbit"] });
      expect(httpFixture.brokerCalls()).toBe(1);
      expect(httpFixture.seenAuth).toContain(staleAuth);
      expect(httpFixture.seenAuth).toContain(writeAuth);
      expect(tree(httpFixture.bareRepo)).toBe("orbit/AGENTS.md\norbit/IDENTITY.md\n");

      await fs.rm(workspace, { recursive: true, force: true });
      await restoreProjectAgentWorkspaces({ customerDir, slug: "alice", projects: ["orbit"] });
      expect(await fs.readFile(path.join(workspace, "AGENTS.md"), "utf8")).toBe("http instructions");
      expect(await fs.readFile(path.join(workspace, "IDENTITY.md"), "utf8")).toBe("http persona");
    } finally {
      vi.unstubAllEnvs();
      await httpFixture.close();
    }
  });
  it("restores a cold workspace with its exact persona and memory and preserves retained edits", async () => {
    const f = await fixture();
    await fs.writeFile(path.join(f.workspace, "memory", "2026-11-06.md"), "daily note");
    await fs.writeFile(path.join(f.workspace, ".env"), "secret");
    const checkout = path.join(f.customerDir, "projects", "orbit");
    await fs.mkdir(checkout, { recursive: true });
    await fs.writeFile(path.join(checkout, "AGENTS.md"), "GitHub project instructions");

    await saveProjectAgentWorkspaces(f, f.transport);
    expect(tree(f.remote)).toBe("orbit/AGENTS.md\norbit/IDENTITY.md\norbit/memory/2026-11-06.md\n");
    await fs.rm(f.workspace, { recursive: true });
    await restoreProjectAgentWorkspaces(f, f.transport);
    expect(await fs.readFile(path.join(f.workspace, "IDENTITY.md"), "utf8")).toBe("original persona");
    expect(await fs.readFile(path.join(f.workspace, "memory", "2026-11-06.md"), "utf8")).toBe("daily note");
    expect(await fs.readFile(path.join(checkout, "AGENTS.md"), "utf8")).toBe("GitHub project instructions");
    await fs.writeFile(path.join(f.workspace, "AGENTS.md"), "unsaved local edit");
    await restoreProjectAgentWorkspaces(f, f.transport);
    expect(await fs.readFile(path.join(f.workspace, "AGENTS.md"), "utf8")).toBe("unsaved local edit");
  });

  it("finishes an interrupted restore and leaves a complete retained workspace alone", async () => {
    const f = await fixture();
    await fs.writeFile(path.join(f.workspace, "SOUL.md"), "saved soul");
    await fs.writeFile(path.join(f.workspace, "BOOTSTRAP.md"), "initial bootstrap");
    await fs.writeFile(path.join(f.workspace, "memory", "2026-11-06.md"), "daily note");
    await saveProjectAgentWorkspaces(f, f.transport);
    await fs.rm(f.workspace, { recursive: true });
    await fs.mkdir(f.workspace, { recursive: true });
    await fs.writeFile(path.join(f.workspace, "AGENTS.md"), "retained local instructions");
    await restoreProjectAgentWorkspaces(f, f.transport);
    expect(await fs.readFile(path.join(f.workspace, "AGENTS.md"), "utf8")).toBe("retained local instructions");
    expect(await fs.readFile(path.join(f.workspace, "SOUL.md"), "utf8")).toBe("saved soul");
    expect(await fs.readFile(path.join(f.workspace, "memory", "2026-11-06.md"), "utf8")).toBe("daily note");
    await fs.unlink(path.join(f.workspace, "BOOTSTRAP.md"));
    await restoreProjectAgentWorkspaces(f, f.transport);
    await expect(fs.stat(path.join(f.workspace, "BOOTSTRAP.md"))).rejects.toMatchObject({ code: "ENOENT" });
  });

  it("skips the remote on clean ticks and rejects a changed assignment before publishing a new snapshot", async () => {
    const f = await fixture();
    await saveProjectAgentWorkspaces(f, f.transport);
    await saveProjectAgentWorkspaces(f, { remote: "/unreachable", ssh: "" });
    await fs.writeFile(path.join(f.workspace, "SOUL.md"), "new persona notes");
    let calls = 0;
    await expect(saveProjectAgentWorkspaces({ ...f, assertCurrent: async () => {
      if (++calls === 2) throw new Error("assignment changed");
    } }, f.transport)).rejects.toThrow("assignment changed");
    expect(tree(f.remote)).not.toContain("SOUL.md");
  });

  it("rejects a linked workspace parent and leaves other files outside the private repository", async () => {
    const f = await fixture();
    const other = path.join(path.dirname(path.dirname(f.customerDir)), "other");
    const system = path.join(f.customerDir, ".system");
    await fs.rename(system, other);
    await fs.symlink(other, system);
    await expect(saveProjectAgentWorkspaces(f, f.transport)).rejects.toThrow();
    expect(await fs.readFile(path.join(other, "project-coaches", "orbit", "IDENTITY.md"), "utf8")).toBe("original persona");
  });
});
