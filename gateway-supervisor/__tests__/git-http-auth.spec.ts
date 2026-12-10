import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { execFileSync, spawn } from "node:child_process";
import { afterAll, afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const paths = vi.hoisted(() => ({ root: `/tmp/octogee-git-http-auth-${process.pid}` }));
const logged = vi.hoisted(() => ({ lines: [] as string[] }));
const mockIssueHttpToken = vi.hoisted(() => vi.fn(async (slug: string) => ({
  username: `ws-${slug}`,
  token: "ephemeral-secret-token-xyz",
  authorizationHeader: `Basic ${Buffer.from(`ws-${slug}:ephemeral-secret-token-xyz`, "utf8").toString("base64")}`,
  remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
  expiresAt: Date.now() + 300_000,
})));
const mockEnsureHttpTokenSync = vi.hoisted(() => vi.fn((slug: string) => ({
  username: `ws-${slug}`,
  token: "sync-secret-token-abc",
  authorizationHeader: `Basic ${Buffer.from(`ws-${slug}:sync-secret-token-abc`, "utf8").toString("base64")}`,
  remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
  expiresAt: Date.now() + 300_000,
})));
const mockRepoExists = vi.hoisted(() => vi.fn(async () => true));

vi.mock("../lib/config.js", () => ({
  log: (line: string) => logged.lines.push(line),
  dlog: () => {},
  GIT_API_URL: "http://gitea-http.octogee.svc.cluster.local:3000/api/v1",
  GIT_SSH_HOST: "gitea.invalid",
  OPENCLAW_DIR: paths.root,
  CUSTOMERS_DIR: `${paths.root}/customers`,
  CUSTOMER_KEYS_DIR: `${paths.root}/keys`,
  AGENTS_DIR: `${paths.root}/agents`,
}));

vi.mock("../lib/gitea-admin-broker-client.js", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/gitea-admin-broker-client.js")>();
  return {
    ...actual,
    brokeredGitHost: {
      ...actual.brokeredGitHost,
      repoExists: mockRepoExists,
      ensureRepo: vi.fn(async () => undefined),
      issueHttpToken: mockIssueHttpToken,
      ensureHttpTokenSync: mockEnsureHttpTokenSync,
    },
    ensureGiteaHttpToken: mockIssueHttpToken,
  };
});

const {
  clearAllCachedGiteaHttpTokens,
} = await import("../lib/gitea-admin-broker-client.js");
const {
  cloneProjectRepo,
  giteaHttpCredentialEnv,
  giteaHttpRemoteUrl,
  gitExec,
  pushInitialSkeleton,
  setRepoSshCommand,
} = await import("../lib/git.js");
const { readDurableSystemConfigHeadForSlug } = await import("../lib/system-config.js");

afterAll(() => fs.rmSync(paths.root, { recursive: true, force: true }));

beforeEach(() => {
  logged.lines.length = 0;
  mockIssueHttpToken.mockClear();
  mockEnsureHttpTokenSync.mockClear();
  clearAllCachedGiteaHttpTokens();
  mockRepoExists.mockResolvedValue(true);
  fs.rmSync(paths.root, { recursive: true, force: true });
  fs.mkdirSync(path.join(paths.root, "customers"), { recursive: true });
});

afterEach(() => {
  fs.rmSync(paths.root, { recursive: true, force: true });
});

describe("Internal Git HTTP short-lived bearer auth (zero SSH key churn, zero tokens on disk)", () => {
  it("formats cluster-internal HTTP remotes and writes no credentials or SSH commands into canonical .git/config", () => {
    expect(giteaHttpRemoteUrl("alice", "workspace")).toBe(
      "http://gitea-http.octogee.svc.cluster.local:3000/alice/workspace.git",
    );

    const bare = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-http-bare-"));
    fs.rmSync(bare, { recursive: true, force: true });
    execFileSync("/usr/bin/git", ["init", "--bare", "--initial-branch=main", bare]);
    try {
      const repoDir = path.join(paths.root, "customers", "alice");
      fs.mkdirSync(repoDir, { recursive: true });
      setRepoSshCommand(repoDir, "alice", {
        fetchCanonical: (_dir, gitDir) => {
          execFileSync("/usr/bin/git", ["--git-dir", gitDir, "fetch", bare, "+refs/heads/*:refs/remotes/origin/*"]);
        },
      });
      const configText = fs.readFileSync(
        path.join(paths.root, "git-metadata", "alice", "workspace.git", "config"),
        "utf8",
      );
      expect(configText).toContain("url = http://gitea-http.octogee.svc.cluster.local:3000/alice/workspace.git");
      expect(configText).toContain("symlinks = false");
      expect(configText).not.toContain("git@");
      expect(configText).not.toContain("ephemeral-secret-token");
      expect(configText).not.toContain("extraHeader");
      expect(configText).not.toContain("Authorization");
      expect(configText).not.toContain("sshCommand");
    } finally {
      fs.rmSync(bare, { recursive: true, force: true });
    }
  });

  it("injects host-scoped http.<origin>.extraHeader and disables redirects solely through GIT_CONFIG env vars", () => {
    const env = giteaHttpCredentialEnv({
      username: "ws-alice",
      token: "ephemeral-secret-token-xyz",
      authorizationHeader: "Basic d3MtYWxpY2U6ZXBoZW1lcmFsLXNlY3JldC10b2tlbi14eXo=",
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: Date.now() + 60_000,
    });
    expect(env).toEqual({
      GIT_CONFIG_COUNT: "2",
      GIT_CONFIG_KEY_0: "http.http://gitea-http.octogee.svc.cluster.local:3000.extraHeader",
      GIT_CONFIG_VALUE_0: "Authorization: Basic d3MtYWxpY2U6ZXBoZW1lcmFsLXNlY3JldC10b2tlbi14eXo=",
      GIT_CONFIG_KEY_1: "http.followRedirects",
      GIT_CONFIG_VALUE_1: "false",
    });
  });

  it("clones Gitea project repos over internal HTTP without any SSH key files on disk", async () => {
    expect(fs.existsSync(path.join(paths.root, "keys"))).toBe(false);
    const clonedUrls: string[] = [];
    const fakeRunGit = vi.fn((_cwd: string, argv: string[]) => {
      if (argv[0] === "clone") {
        clonedUrls.push(argv[1]!);
        fs.mkdirSync(path.join(argv[2]!, ".git"), { recursive: true });
        return "";
      }
      return "";
    });

    const ok = await cloneProjectRepo("alice", "demo", "demo", {
      gitExec: fakeRunGit,
      prepareRepository: vi.fn(),
    });

    expect(ok).toBe(true);
    expect(mockIssueHttpToken).toHaveBeenCalledWith("alice");
    expect(clonedUrls).toEqual(["http://gitea-http.octogee.svc.cluster.local:3000/alice/demo.git"]);
    expect(fs.existsSync(path.join(paths.root, "keys"))).toBe(false);
  });

  it("redacts Basic and Bearer credentials from gitExec failure logs", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-git-redact-"));
    try {
      gitExec(tmp, ["ls-remote", "http://example.invalid/repo", "Basic d3MtYWxpY2U6c2VjcmV0", "Bearer tok_secret_123"]);
      const joined = logged.lines.join("\n");
      expect(joined).not.toContain("d3MtYWxpY2U6c2VjcmV0");
      expect(joined).not.toContain("tok_secret_123");
      expect(joined).toContain("Basic ***");
      expect(joined).toContain("Bearer ***");
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("switches a project checkout to Gitea without any SSH key on disk and passes a fresh HTTP token", async () => {
    const dest = path.join(paths.root, "customers", "alice", "projects", "demo");
    fs.mkdirSync(dest, { recursive: true });
    execFileSync("/usr/bin/git", ["init", "-b", "main", dest]);
    execFileSync("/usr/bin/git", ["-C", dest, "remote", "add", "origin", "https://github.com/octogee-ai/old.git"]);
    expect(fs.existsSync(path.join(paths.root, "keys"))).toBe(false);

    const observedTokens: Array<string | undefined> = [];
    const prepareTokens: Array<string | undefined> = [];
    const fakeRunGit = vi.fn((_cwd: string, argv: string[], _k?: string, _gh?: string | null, giteaToken?: { token: string } | null) => {
      if (argv[0] === "clone") {
        observedTokens.push(giteaToken?.token);
        fs.mkdirSync(path.join(argv[2]!, ".git"), { recursive: true });
        return "";
      }
      return "";
    });

    const bare = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-switch-bare-"));
    fs.rmSync(bare, { recursive: true, force: true });
    execFileSync("/usr/bin/git", ["init", "--bare", "--initial-branch=main", bare]);
    try {
      const ok = await cloneProjectRepo("alice", "demo", "demo", {
        gitExec: fakeRunGit,
        prepareRepository: (repoDir, slug, deps) => {
          prepareTokens.push(deps?.giteaToken?.token);
          setRepoSshCommand(repoDir, slug, {
            ...deps,
            fetchCanonical: (_dir, gitDir) => {
              execFileSync("/usr/bin/git", ["--git-dir", gitDir, "fetch", bare, "+refs/heads/*:refs/remotes/origin/*"]);
            },
          });
        },
      });

      expect(ok).toBe(true);
      expect(mockIssueHttpToken).toHaveBeenCalledWith("alice");
      expect(observedTokens).toEqual(["ephemeral-secret-token-xyz"]);
      expect(prepareTokens).toEqual(["ephemeral-secret-token-xyz"]);
      expect(fs.existsSync(path.join(paths.root, "keys"))).toBe(false);
    } finally {
      fs.rmSync(bare, { recursive: true, force: true });
    }
  });

  it("refreshes a Gitea project checkout with a cold token cache and zero SSH keys on disk", async () => {
    const dest = path.join(paths.root, "customers", "alice", "projects", "demo");
    const bare = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-refresh-bare-"));
    fs.rmSync(bare, { recursive: true, force: true });
    execFileSync("/usr/bin/git", ["init", "--bare", "--initial-branch=main", bare]);
    try {
      fs.mkdirSync(dest, { recursive: true });
      setRepoSshCommand(dest, "alice", {
        giteaRepoName: "demo",
        fetchCanonical: (_dir, gitDir) => {
          execFileSync("/usr/bin/git", ["--git-dir", gitDir, "fetch", bare, "+refs/heads/*:refs/remotes/origin/*"]);
        },
      });
      clearAllCachedGiteaHttpTokens();
      mockIssueHttpToken.mockClear();

      const fetchTokens: Array<string | undefined> = [];
      const fakeRunGit = vi.fn((_cwd: string, argv: string[], _k?: string, _gh?: string | null, giteaToken?: { token: string } | null) => {
        if (argv[0] === "fetch") {
          fetchTokens.push(giteaToken?.token);
          return "";
        }
        if (argv[0] === "for-each-ref") return "";
        return "";
      });

      const ok = await cloneProjectRepo("alice", "demo", "demo", {
        refreshRemote: true,
        gitExec: fakeRunGit,
      });

      expect(ok).toBe(true);
      expect(mockIssueHttpToken).toHaveBeenCalledWith("alice");
      expect(fetchTokens).toEqual(["ephemeral-secret-token-xyz"]);
      expect(fs.existsSync(path.join(paths.root, "keys"))).toBe(false);
    } finally {
      fs.rmSync(bare, { recursive: true, force: true });
    }
  });

  it("triggers synchronous on-demand HTTP token refresh for cold sync system-config and workspace network commands", () => {
    clearAllCachedGiteaHttpTokens();
    mockEnsureHttpTokenSync.mockClear();
    const sha = "a".repeat(40);
    const customGit = vi.fn((_cwd: string, _argv: string[]) => `${sha}\trefs/heads/main`);

    expect(readDurableSystemConfigHeadForSlug("alice", { openclawDir: paths.root, gitExec: customGit })).toBe(sha);
    expect(customGit).toHaveBeenCalledWith(
      paths.root,
      ["ls-remote", "http://gitea-http.octogee.svc.cluster.local:3000/alice/system_config.git", "refs/heads/main"],
      "",
    );

    const previousGiteaUrl = process.env.GITEA_URL;
    process.env.GITEA_URL = "http://127.0.0.1:1";
    const bare = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-cold-sync-bare-"));
    fs.rmSync(bare, { recursive: true, force: true });
    execFileSync("/usr/bin/git", ["init", "--bare", "--initial-branch=main", bare]);
    try {
      gitExec(paths.root, ["ls-remote", "http://127.0.0.1:1/alice/system_config.git", "refs/heads/main"]);
      expect(mockEnsureHttpTokenSync).toHaveBeenCalledWith("alice");

      mockEnsureHttpTokenSync.mockClear();
      const trustedRepo = path.join(paths.root, "customers", "alice");
      fs.mkdirSync(trustedRepo, { recursive: true });
      setRepoSshCommand(trustedRepo, "alice", {
        fetchCanonical: (_dir, gitDir) => {
          execFileSync("/usr/bin/git", ["--git-dir", gitDir, "fetch", bare, "+refs/heads/*:refs/remotes/origin/*"]);
        },
      });
      clearAllCachedGiteaHttpTokens();
      mockEnsureHttpTokenSync.mockClear();
      gitExec(trustedRepo, ["ls-remote", "origin", "refs/heads/main"]);
      expect(mockEnsureHttpTokenSync).toHaveBeenCalledWith("alice");
    } finally {
      if (previousGiteaUrl === undefined) delete process.env.GITEA_URL;
      else process.env.GITEA_URL = previousGiteaUrl;
      fs.rmSync(bare, { recursive: true, force: true });
    }
  });

  async function startChildGitHttpServer(bareRoot: string, expectedAuth: string, logPath: string): Promise<{ origin: string; close: () => Promise<void> }> {
    const backendPath = path.join(execFileSync("/usr/bin/git", ["--exec-path"], { encoding: "utf8" }).trim(), "git-http-backend");
    const serverScript = `
      import http from "node:http";
      import fs from "node:fs";
      import { spawn } from "node:child_process";
      const bareRoot = process.env.TEST_BARE_ROOT;
      const expectedAuth = process.env.TEST_EXPECTED_AUTH;
      const backendPath = process.env.TEST_BACKEND_PATH;
      const logPath = process.env.TEST_LOG_PATH;
      const server = http.createServer((req, res) => {
        fs.appendFileSync(logPath, JSON.stringify(req.headers.authorization ?? null) + "\\n");
        if (req.headers.authorization !== expectedAuth) {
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
        const chunks = [];
        backend.stdout.on("data", (chunk) => chunks.push(chunk));
        backend.on("close", () => {
          const raw = Buffer.concat(chunks);
          const sep = raw.indexOf("\\r\\n\\r\\n");
          const headerText = sep >= 0 ? raw.subarray(0, sep).toString("utf8") : "";
          const body = sep >= 0 ? raw.subarray(sep + 4) : raw;
          const headers = {};
          let status = 200;
          for (const line of headerText.split(/\\r?\\n/)) {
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
      server.listen(0, "127.0.0.1", () => {
        process.stdout.write(String(server.address().port) + "\\n");
      });
    `;
    const child = spawn(process.execPath, ["--input-type=module", "-e", serverScript], {
      env: {
        ...process.env,
        TEST_BARE_ROOT: bareRoot,
        TEST_EXPECTED_AUTH: expectedAuth,
        TEST_BACKEND_PATH: backendPath,
        TEST_LOG_PATH: logPath,
      },
      stdio: ["ignore", "pipe", "pipe"],
    });
    const port = await new Promise<number>((resolve, reject) => {
      let buf = "";
      child.stdout.on("data", (chunk: Buffer) => {
        buf += chunk.toString("utf8");
        const nl = buf.indexOf("\n");
        if (nl >= 0) resolve(Number.parseInt(buf.slice(0, nl), 10));
      });
      child.once("error", reject);
      child.once("exit", (code) => reject(new Error(`child git http server exited early (${code})`)));
    });
    return {
      origin: `http://127.0.0.1:${port}`,
      close: async () => {
        child.kill("SIGTERM");
        await new Promise<void>((resolve) => child.once("exit", () => resolve()));
      },
    };
  }

  it("retries failed gitExec network commands once with a force-refreshed HTTP token", async () => {
    const staleAuth = `Basic ${Buffer.from("ws-alice:stale-tok", "utf8").toString("base64")}`;
    const freshAuth = `Basic ${Buffer.from("ws-alice:fresh-tok", "utf8").toString("base64")}`;
    const bareRoot = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-git-retry-root-"));
    const logPath = path.join(bareRoot, "auth.log");
    const bare = path.join(bareRoot, "alice", "workspace.git");
    fs.mkdirSync(path.dirname(bare), { recursive: true });
    execFileSync("/usr/bin/git", ["init", "--bare", "--initial-branch=main", bare]);

    const server = await startChildGitHttpServer(bareRoot, freshAuth, logPath);
    const prevGiteaUrl = process.env.GITEA_URL;
    process.env.GITEA_URL = server.origin;
    mockEnsureHttpTokenSync.mockImplementation((slug: string, opts?: { forceRefresh?: boolean }) => ({
      username: `ws-${slug}`,
      token: opts?.forceRefresh ? "fresh-tok" : "stale-tok",
      authorizationHeader: opts?.forceRefresh ? freshAuth : staleAuth,
      remoteBaseUrl: server.origin,
      expiresAt: Date.now() + 300_000,
    }));

    try {
      const output = gitExec(paths.root, ["ls-remote", `${server.origin}/alice/workspace.git`, "refs/heads/main"]);
      expect(output).toBe("");
      const seenAuth = fs.readFileSync(logPath, "utf8").trim().split("\n").map((line) => JSON.parse(line));
      expect(seenAuth).toEqual([staleAuth, freshAuth]);
      expect(mockEnsureHttpTokenSync).toHaveBeenCalledWith("alice", { forceRefresh: true, requireWrite: false });
    } finally {
      if (prevGiteaUrl === undefined) delete process.env.GITEA_URL;
      else process.env.GITEA_URL = prevGiteaUrl;
      await server.close();
      fs.rmSync(bareRoot, { recursive: true, force: true });
    }
  });

  it("pushInitialSkeleton requests a write-scoped HTTP token via ensureHttpTokenSync and retries on expired push auth", async () => {
    const staleAuth = `Basic ${Buffer.from("ws-alice:stale-rw", "utf8").toString("base64")}`;
    const freshAuth = `Basic ${Buffer.from("ws-alice:fresh-rw", "utf8").toString("base64")}`;
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-skeleton-retry-"));
    const logPath = path.join(root, "auth.log");
    const bareRoot = path.join(root, "bare");
    const bare = path.join(bareRoot, "alice", "workspace.git");
    const workDir = path.join(root, "work");
    fs.mkdirSync(path.dirname(bare), { recursive: true });
    fs.mkdirSync(workDir, { recursive: true });
    execFileSync("/usr/bin/git", ["init", "--bare", "--initial-branch=main", bare]);
    execFileSync("/usr/bin/git", ["--git-dir", bare, "config", "http.receivepack", "true"]);
    execFileSync("/usr/bin/git", ["init", "-b", "main", workDir]);
    execFileSync("/usr/bin/git", ["-C", workDir, "config", "user.email", "alice@octogee.com"]);
    execFileSync("/usr/bin/git", ["-C", workDir, "config", "user.name", "Octo (alice)"]);
    fs.writeFileSync(path.join(workDir, "SOUL.md"), "# Soul\n");

    const server = await startChildGitHttpServer(bareRoot, freshAuth, logPath);
    execFileSync("/usr/bin/git", ["-C", workDir, "remote", "add", "origin", `${server.origin}/alice/workspace.git`]);
    mockEnsureHttpTokenSync.mockImplementation((slug: string, opts?: { forceRefresh?: boolean }) => ({
      username: `ws-${slug}`,
      token: opts?.forceRefresh ? "fresh-rw" : "stale-rw",
      authorizationHeader: opts?.forceRefresh ? freshAuth : staleAuth,
      remoteBaseUrl: server.origin,
      expiresAt: Date.now() + 300_000,
      scopes: ["write:repository"],
    }));

    try {
      pushInitialSkeleton(workDir, "alice");
      expect(mockEnsureHttpTokenSync).toHaveBeenCalledWith("alice", { requireWrite: true });
      expect(mockEnsureHttpTokenSync).toHaveBeenCalledWith("alice", { forceRefresh: true, requireWrite: true });
      const seenAuth = fs.readFileSync(logPath, "utf8").trim().split("\n").map((line) => JSON.parse(line));
      expect(seenAuth).toContain(staleAuth);
      expect(seenAuth).toContain(freshAuth);
      expect(execFileSync("/usr/bin/git", ["--git-dir", bare, "rev-parse", "--verify", "refs/heads/main"], { encoding: "utf8" }).trim()).toMatch(/^[0-9a-f]{40}$/);
    } finally {
      await server.close();
      fs.rmSync(root, { recursive: true, force: true });
    }
  });
});
