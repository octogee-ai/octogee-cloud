import { afterAll, beforeAll, describe, expect, it, vi } from "vitest";
import { spawn, spawnSync } from "node:child_process";
import * as http from "node:http";
import { promises as fs } from "node:fs";
import * as path from "node:path";
import * as os from "node:os";

import {
  checkCleanAndSyncedWithOrigin,
  clearWorkspaceGiteaHttpTokenCache,
  readWorkspaceManifestAtCommit,
  gitBranches,
  gitCheckout,
  gitCommit,
  gitHeadCommit,
  commitAndPushWorkspace,
  gitDiff,
  gitLog,
  gitPush,
  gitStatus,
  resolveWorkspaceGiteaHttpToken,
  seedWorkspaceGiteaHttpToken,
  syncCleanWorkspaceToRemote,
  parseLog,
  parsePorcelain,
  resolveProjectDir,
  resolveUserDir,
  workspaceGiteaHttpOrigin,
  workspaceGitCommandArgs,
  workspaceGitEnvironment,
  type CommitAndPushDeps,
} from "./workspace-git.js";

const GIT_HTTP_BACKEND = path.join(
  spawnSync("/usr/bin/git", ["--exec-path"], { encoding: "utf8" }).stdout.trim(),
  "git-http-backend",
);

async function startLocalGitHttpServer(bareRepoDir: string, requiredAuth?: string): Promise<{
  origin: string;
  remoteUrl: string;
  authHeaders: Array<string | undefined>;
  requests: string[];
  close(): Promise<void>;
}> {
  git(bareRepoDir, ["config", "http.receivepack", "true"]);
  const projectRoot = path.dirname(bareRepoDir);
  const repoPath = `/${path.basename(bareRepoDir)}`;
  const authHeaders: Array<string | undefined> = [];
  const requests: string[] = [];
  const server = http.createServer((req, res) => {
    authHeaders.push(req.headers.authorization);
    requests.push(`${req.method ?? "GET"} ${req.url ?? "/"}`);
    if (requiredAuth && req.headers.authorization !== requiredAuth) {
      res.writeHead(401, { "WWW-Authenticate": 'Basic realm="git"' });
      res.end("unauthorized");
      return;
    }
    const parsed = new URL(req.url ?? "/", "http://127.0.0.1");
    const backend = spawn(GIT_HTTP_BACKEND, [], {
      env: {
        ...process.env,
        GIT_PROJECT_ROOT: projectRoot,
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
    const outChunks: Buffer[] = [];
    backend.stdout.on("data", (chunk: Buffer) => outChunks.push(chunk));
    backend.on("close", () => {
      const raw = Buffer.concat(outChunks);
      const crlfSep = raw.indexOf("\r\n\r\n");
      const lfSep = raw.indexOf("\n\n");
      const sep = crlfSep >= 0 && (lfSep < 0 || crlfSep < lfSep) ? crlfSep : lfSep;
      const sepLen = sep === crlfSep ? 4 : 2;
      const headerText = sep >= 0 ? raw.subarray(0, sep).toString("utf8") : "";
      const body = sep >= 0 ? raw.subarray(sep + sepLen) : raw;
      let status = 200;
      const headers: Record<string, string> = {};
      for (const line of headerText.split(/\r?\n/)) {
        const idx = line.indexOf(":");
        if (idx <= 0) continue;
        const name = line.slice(0, idx).trim();
        const value = line.slice(idx + 1).trim();
        if (name.toLowerCase() === "status") {
          status = Number.parseInt(value, 10) || 200;
        } else {
          headers[name] = value;
        }
      }
      res.writeHead(status, headers);
      res.end(body);
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const addr = server.address() as { port: number };
  const origin = `http://127.0.0.1:${addr.port}`;
  return {
    origin,
    remoteUrl: `${origin}${repoPath}`,
    authHeaders,
    requests,
    close: () => new Promise<void>((resolve) => server.close(() => resolve())),
  };
}

const NUL = String.fromCharCode(0x00);
const RS = String.fromCharCode(0x1e);
const US = String.fromCharCode(0x1f);

function git(cwd: string, args: string[]): void {
  const r = spawnSync("git", args, { cwd, encoding: "utf-8" });
  if (r.status !== 0) {
    throw new Error(`git ${args.join(" ")} failed: ${r.stderr}`);
  }
}

function gitOutput(cwd: string, args: string[]): string {
  const r = spawnSync("git", args, { cwd, encoding: "utf-8" });
  if (r.status !== 0) {
    throw new Error(`git ${args.join(" ")} failed: ${r.stderr}`);
  }
  return r.stdout.trim();
}

async function makeRepo(): Promise<string> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), "wsgit-"));
  git(dir, ["init", "--initial-branch=main"]);
  git(dir, ["config", "user.email", "test@example.com"]);
  git(dir, ["config", "user.name", "test"]);
  await fs.writeFile(path.join(dir, "README.md"), "hello\n");
  git(dir, ["add", "."]);
  git(dir, ["commit", "-m", "initial"]);
  return dir;
}

describe("GitHub checkout publication boundary", () => {
  it("rejects a generic push from a GitHub project regardless of the requested branch", async () => {
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "github-project-"));
    const users = path.join(root, "customers");
    const repo = path.join(users, "alice", "projects", "orbit");
    const metadata = path.join(root, "git-metadata", "alice", "projects", "orbit.git");
    const previous = process.env.CUSTOMERS_DIR;
    process.env.CUSTOMERS_DIR = users;
    try {
      await fs.mkdir(repo, { recursive: true });
      git(repo, ["init", "--initial-branch=main"]);
      git(repo, ["remote", "add", "origin", "https://github.com/alice/orbit.git"]);
      await fs.mkdir(path.dirname(metadata), { recursive: true });
      await fs.rename(path.join(repo, ".git"), metadata);
      await fs.writeFile(`${metadata}.octogee-trusted-v3`, "octogee-customer-git-v3\ngithub:alice/orbit\n");
      expect(await gitPush(repo, { repository: { kind: "github-checkout" }, branch: "main" })).toEqual({
        ok: false,
        error: { code: "INTERNAL", message: "GitHub project changes must be published through a pull request" },
      });
    } finally {
      if (previous === undefined) delete process.env.CUSTOMERS_DIR;
      else process.env.CUSTOMERS_DIR = previous;
      await fs.rm(root, { recursive: true, force: true });
    }
  });
});

describe("parsePorcelain", () => {
  it("returns [] for empty output", () => {
    expect(parsePorcelain("")).toEqual([]);
  });

  it("parses a single modified file", () => {
    expect(parsePorcelain(` M README.md${NUL}`)).toEqual([
      { path: "README.md", change: "modified" },
    ]);
  });

  it("parses untracked + added + deleted + modified mixed", () => {
    const stdout =
      `?? newfile.ts${NUL}` +
      ` M README.md${NUL}` +
      `A  staged.ts${NUL}` +
      ` D removed.ts${NUL}`;
    expect(parsePorcelain(stdout)).toEqual([
      { path: "newfile.ts", change: "untracked" },
      { path: "README.md", change: "modified" },
      { path: "staged.ts", change: "added" },
      { path: "removed.ts", change: "deleted" },
    ]);
  });

  it("collapses a renamed pair into one entry on the new path", () => {
    
    const stdout =
      `R  newname.ts${NUL}oldname.ts${NUL}` +
      ` M other.ts${NUL}`;
    expect(parsePorcelain(stdout)).toEqual([
      { path: "newname.ts", change: "renamed" },
      { path: "other.ts", change: "modified" },
    ]);
  });

  it("collapses a copy (C) record's old-path companion the same way as rename (P1-5)", () => {
    const stdout =
      `C  copied.ts${NUL}original.ts${NUL}` +
      ` M unrelated.ts${NUL}`;
    expect(parsePorcelain(stdout)).toEqual([
      { path: "copied.ts", change: "renamed" },
      { path: "unrelated.ts", change: "modified" },
    ]);
  });
});

describe("parseLog", () => {
  it("returns [] for empty input", () => {
    expect(parseLog("")).toEqual([]);
  });

  it("parses sha, author, ts, subject from one record", () => {
    const stdout = `abc123${US}Alice${US}1730000000${US}Initial${RS}`;
    expect(parseLog(stdout)).toEqual([
      { sha: "abc123", author: "Alice", ts: 1730000000, subject: "Initial" },
    ]);
  });

  it("parses multiple records in order", () => {
    const stdout =
      `sha2${US}Bob${US}1730000200${US}second${RS}` +
      `sha1${US}Alice${US}1730000100${US}first${RS}`;
    expect(parseLog(stdout)).toEqual([
      { sha: "sha2", author: "Bob", ts: 1730000200, subject: "second" },
      { sha: "sha1", author: "Alice", ts: 1730000100, subject: "first" },
    ]);
  });

  it("skips records with non-numeric timestamps (defensive)", () => {
    const stdout =
      `sha${US}name${US}not-a-number${US}subj${RS}` +
      `ok${US}A${US}1730000000${US}good${RS}`;
    expect(parseLog(stdout)).toEqual([
      { sha: "ok", author: "A", ts: 1730000000, subject: "good" },
    ]);
  });
});

describe("resolveUserDir", () => {
  let repo: string;
  let root: string;
  beforeAll(async () => {
    root = await fs.mkdtemp(path.join(os.tmpdir(), "wsroot-"));
    const slugDir = path.join(root, "alice");
    await fs.mkdir(slugDir);
    spawnSync("git", ["init", slugDir]);
    repo = slugDir;
  });
  afterAll(async () => {
    await fs.rm(root, { recursive: true, force: true });
  });

  it("returns the dir when it exists and contains .git", async () => {
    expect(await resolveUserDir(root, "alice")).toBe(repo);
  });

  it("returns null for a missing slug dir", async () => {
    expect(await resolveUserDir(root, "nope")).toBeNull();
  });

  it("rejects a symlink in a customer or project checkout path", async () => {
    await fs.symlink(repo, path.join(root, "linked"), "dir");
    expect(await resolveUserDir(root, "linked")).toBeNull();

    const project = path.join(root, "project");
    await fs.mkdir(path.join(project, "demo", ".git"), { recursive: true });
    await fs.symlink(project, path.join(repo, "projects"), "dir");
    expect(await resolveProjectDir(root, "alice", "demo")).toBeNull();
  });

  it("rejects a checkout with symlinked Git metadata", async () => {
    const checkout = path.join(root, "metadata-link");
    await fs.mkdir(checkout);
    await fs.symlink(path.join(repo, ".git"), path.join(checkout, ".git"), "dir");
    expect(await resolveUserDir(root, "metadata-link")).toBeNull();
  });

  it("returns null when the dir lacks .git (not a working tree)", async () => {
    const slugDir = path.join(root, "no-git");
    await fs.mkdir(slugDir);
    expect(await resolveUserDir(root, "no-git")).toBeNull();
  });

  it("rejects slugs containing path-traversal segments", async () => {
    expect(await resolveUserDir(root, "..")).toBeNull();
    expect(await resolveUserDir(root, "alice/..")).toBeNull();
    expect(await resolveUserDir(root, "../etc/passwd")).toBeNull();
  });

  it("rejects bare-dot, empty, leading-dash, oversize slugs (#841 review allowlist)", async () => {
    expect(await resolveUserDir(root, ".")).toBeNull();
    expect(await resolveUserDir(root, "")).toBeNull();
    expect(await resolveUserDir(root, "-evil")).toBeNull();
    expect(await resolveUserDir(root, "a".repeat(64))).toBeNull();
    expect(await resolveUserDir(root, " alice")).toBeNull();
  });
});

describe("gitStatus / gitDiff / gitLog (real git)", () => {
  let repo: string;
  beforeAll(async () => {
    repo = await makeRepo();
  });
  afterAll(async () => {
    await fs.rm(repo, { recursive: true, force: true });
  });

  it("status: clean tree is empty", async () => {
    const r = await gitStatus(repo);
    expect(r.ok).toBe(true);
    if (!r.ok) return;
    expect(r.entries).toEqual([]);
  });

  it("status: single modified file shows up correctly", async () => {
    await fs.writeFile(path.join(repo, "README.md"), "changed\n");
    const r = await gitStatus(repo);
    expect(r.ok).toBe(true);
    if (!r.ok) return;
    expect(r.entries).toEqual([{ path: "README.md", change: "modified" }]);
  });

  it("diff: returns non-empty unified diff for a modified file", async () => {
    const r = await gitDiff(repo, { path: "README.md" });
    expect(r.ok).toBe(true);
    if (!r.ok) return;
    expect(r.diff).toContain("--- a/README.md");
    expect(r.diff).toContain("+changed");
  });

  it("log: returns one entry for the initial commit", async () => {
    const r = await gitLog(repo, { limit: 5 });
    expect(r.ok).toBe(true);
    if (!r.ok) return;
    expect(r.entries).toHaveLength(1);
    expect(r.entries[0].subject).toBe("initial");
    expect(r.entries[0].author).toBe("test");
    expect(r.entries[0].sha).toMatch(/^[0-9a-f]{40}$/);
    expect(r.entries[0].ts).toBeGreaterThan(0);
  });

  it("log: every entry of a multi-commit history has a bare sha and its own subject", async () => {
    const history = await makeRepo();
    try {
      for (const subject of ["second commit", "third commit"]) {
        git(history, ["commit", "--allow-empty", "-m", subject]);
      }
      const r = await gitLog(history);
      expect(r.ok).toBe(true);
      if (!r.ok) return;
      expect(r.entries.map((entry) => entry.subject)).toEqual(["third commit", "second commit", "initial"]);
      for (const entry of r.entries) expect(entry.sha).toMatch(/^[0-9a-f]{40}$/);
      expect(r.entries.map((entry) => entry.sha)).toEqual(
        gitOutput(history, ["rev-list", "HEAD"]).split("\n"),
      );
    } finally {
      await fs.rm(history, { recursive: true, force: true });
    }
  });

  it("status: NOT_A_REPO error when called against a non-git dir", async () => {
    const dir = await fs.mkdtemp(path.join(os.tmpdir(), "noregit-"));
    try {
      const r = await gitStatus(dir);
      expect(r.ok).toBe(false);
      if (r.ok) return;
      expect(r.error.code).toBe("NOT_A_REPO");
    } finally {
      await fs.rm(dir, { recursive: true, force: true });
    }
  });

  it("hardening: user-controlled diff.external in .git/config fails closed", async () => {

const canary = path.join(repo, ".pwned-canary");
    const driver = path.join(repo, "evil-driver.sh");
    await fs.writeFile(driver, `#!/bin/sh\ntouch "${canary}"\n`);
    await fs.chmod(driver, 0o755);
    git(repo, ["config", "diff.external", driver]);

    await fs.writeFile(path.join(repo, "README.md"), "trigger diff\n");
    const r = await gitDiff(repo, { path: "README.md" });
    expect(r).toMatchObject({ ok: false, error: { code: "INTERNAL" } });

await expect(fs.access(canary)).rejects.toThrow();

git(repo, ["config", "--unset", "diff.external"]);
    await fs.rm(driver, { force: true });
    await fs.writeFile(path.join(repo, "README.md"), "hello\n");
  });

  it("hardening: clean-filter config is rejected before staging can execute it", async () => {
    const canary = path.join(repo, ".filter-canary");
    git(repo, ["config", "filter.octogee-test.clean", `touch ${canary}; cat`]);
    await fs.writeFile(path.join(repo, ".gitattributes"), "payload.txt filter=octogee-test\n");
    await fs.writeFile(path.join(repo, "payload.txt"), "payload\n");

    const r = await gitCommit(repo, { repository: { kind: "workspace" },
      message: "must not execute",
      author: { name: "Owner", email: "owner@example.com" },
    });
    expect(r).toMatchObject({ ok: false, error: { code: "INTERNAL" } });
    await expect(fs.access(canary)).rejects.toThrow();

    git(repo, ["config", "--unset", "filter.octogee-test.clean"]);
    await fs.rm(path.join(repo, ".gitattributes"), { force: true });
    await fs.rm(path.join(repo, "payload.txt"), { force: true });
  });
});

describe("platform-owned user Git metadata", () => {
  it.each(["prepare", "divert"])("rechecks custody after awaited %s work before its next Git effect", async phase => {
    let current = true;
    const release = vi.fn();
    const gitCommit = vi.fn(async () => ({ ok: true as const, result: { sha: "local", empty: false } }));
    const gitPush = vi.fn(async () => ({ ok: true as const }));
    const save = commitAndPushWorkspace("/private/synthetic/user", { repository: { kind: "workspace" },
      message: "checkpoint", author: { name: "Alice", email: "alice@example.test" },
      beforeCommit: async () => { if (phase === "divert") { current = false; } return { ok: true }; },
      assertCurrent: async () => { if (!current) throw new Error("custody changed"); },
    }, {
      acquireMutationLease: () => ({ release }) as never,
      gitCommit, gitPush, gitHeadCommit: vi.fn(),
      gitPreparePush: async () => { current = false; return { ok: true, target: { branch: "main", setUpstream: false } }; },
    });
    await expect(save).rejects.toThrow("custody changed");
    expect(gitCommit).toHaveBeenCalledTimes(phase === "divert" ? 0 : 1);
    expect(gitPush).not.toHaveBeenCalled();
    expect(release).toHaveBeenCalledOnce();
  });
  it("never inherits the user's ambient GitHub credential", async () => {
    const previousUsersDir = process.env.CUSTOMERS_DIR;
    const previousGatewayClass = process.env.GATEWAY_CLASS;
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "wsgit-user-github-"));
    const usersRoot = path.join(root, "customers");
    const projectDir = path.join(usersRoot, "alice", "projects", "orbit");
    const metadataDir = path.join(root, "git-metadata", "alice", "projects", "orbit.git");
    process.env.CUSTOMERS_DIR = usersRoot;
    process.env.GATEWAY_CLASS = "isolated";
    try {
      await fs.mkdir(projectDir, { recursive: true });
      await fs.mkdir(metadataDir, { recursive: true });
      await fs.writeFile(
        `${metadataDir}.octogee-trusted-v3`,
        "octogee-customer-git-v3\ngithub:octogee-ai/orbit\n",
      );

      const args = workspaceGitCommandArgs(projectDir, ["push"]);
      const env = workspaceGitEnvironment(
        { GATEWAY_CLASS: "isolated", GIT_CONFIG_GLOBAL: "/home/node/.gitconfig" },
        projectDir,
      );

      expect(args).toContain("credential.helper=");
      expect(env.GIT_CONFIG_GLOBAL).toBe("/dev/null");
      expect(env.GIT_CONFIG_SYSTEM).toBe("/dev/null");

      process.env.GATEWAY_CLASS = "shared";
      expect(workspaceGitCommandArgs(projectDir, ["push"])).toContain("credential.helper=");
      expect(workspaceGitEnvironment({ GATEWAY_CLASS: "shared" }, projectDir).GIT_CONFIG_GLOBAL)
        .toBe("/dev/null");
    } finally {
      if (previousUsersDir === undefined) delete process.env.CUSTOMERS_DIR;
      else process.env.CUSTOMERS_DIR = previousUsersDir;
      if (previousGatewayClass === undefined) delete process.env.GATEWAY_CLASS;
      else process.env.GATEWAY_CLASS = previousGatewayClass;
      await fs.rm(root, { recursive: true, force: true });
    }
  });

  it("isolates an explicit caller GitHub credential from the user's ambient credential", async () => {
    const previousUsersDir = process.env.CUSTOMERS_DIR;
    const previousGatewayClass = process.env.GATEWAY_CLASS;
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "wsgit-caller-github-"));
    const usersRoot = path.join(root, "customers");
    const projectDir = path.join(usersRoot, "alice", "projects", "orbit");
    const metadataDir = path.join(root, "git-metadata", "alice", "projects", "orbit.git");
    process.env.CUSTOMERS_DIR = usersRoot;
    process.env.GATEWAY_CLASS = "isolated";
    try {
      await fs.mkdir(projectDir, { recursive: true });
      await fs.mkdir(metadataDir, { recursive: true });
      await fs.writeFile(
        `${metadataDir}.octogee-trusted-v3`,
        "octogee-customer-git-v3\ngithub:octogee-ai/orbit\n",
      );

      const args = workspaceGitCommandArgs(projectDir, ["push"], true);
      const env = workspaceGitEnvironment(
        {
          GATEWAY_CLASS: "isolated",
          GIT_CONFIG_GLOBAL: "/home/node/.gitconfig",
          GH_TOKEN: "ambient-gh-token",
          GITHUB_TOKEN: "ambient-github-token",
          GIT_CONFIG: "/tmp/ambient-config",
          GIT_CONFIG_COUNT: "1",
          GIT_CONFIG_PARAMETERS: "'credential.helper=!leak'",
          GIT_CONFIG_KEY_0: "credential.helper",
          GIT_CONFIG_VALUE_0: "!leak",
        },
        projectDir,
        "gh-member-token",
      );

      expect(args).toContain("credential.helper=");
      expect(args.join(" ")).toContain("OCTOGEE_GITHUB_TOKEN");
      expect(args.join(" ")).not.toContain("gh-member-token");
      expect(env.GIT_CONFIG_GLOBAL).toBe("/dev/null");
      expect(env.OCTOGEE_GITHUB_TOKEN).toBe("gh-member-token");
      expect(env.GH_TOKEN).toBeUndefined();
      expect(env.GITHUB_TOKEN).toBeUndefined();
      expect(env.GIT_CONFIG).toBeUndefined();
      expect(env.GIT_CONFIG_COUNT).toBeUndefined();
      expect(env.GIT_CONFIG_PARAMETERS).toBeUndefined();
      expect(env.GIT_CONFIG_KEY_0).toBeUndefined();
      expect(env.GIT_CONFIG_VALUE_0).toBeUndefined();
    } finally {
      if (previousUsersDir === undefined) delete process.env.CUSTOMERS_DIR;
      else process.env.CUSTOMERS_DIR = previousUsersDir;
      if (previousGatewayClass === undefined) delete process.env.GATEWAY_CLASS;
      else process.env.GATEWAY_CLASS = previousGatewayClass;
      await fs.rm(root, { recursive: true, force: true });
    }
  });

  it("injects host-scoped HTTP bearer auth via GIT_CONFIG env without emitting GIT_SSH_COMMAND", async () => {
    const previousUsersDir = process.env.CUSTOMERS_DIR;
    const previousBroker = process.env.GITEA_ADMIN_BROKER_URL;
    process.env.CUSTOMERS_DIR = "/srv/openclaw/customers";
    clearWorkspaceGiteaHttpTokenCache();
    try {
      const bareEnv = workspaceGitEnvironment({ GIT_SSH_COMMAND: "ssh -i leaked" }, "/srv/openclaw/customers/mike");
      expect(bareEnv.GIT_SSH_COMMAND).toBeUndefined();
      expect(bareEnv.GIT_CONFIG_COUNT).toBeUndefined();

      seedWorkspaceGiteaHttpToken("mike", {
        username: "ws-mike",
        token: "ephemeral-mike-tok",
        authorizationHeader: "Basic d3MtbWlrZTplcGhlbWVyYWwtbWlrZS10b2s=",
        remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
        expiresAt: Date.now() + 300_000,
      });
      const workspaceEnv = workspaceGitEnvironment({}, "/srv/openclaw/customers/mike");
      const projectEnv = workspaceGitEnvironment({}, "/srv/openclaw/customers/mike/projects/garden");
      expect(workspaceEnv.GIT_SSH_COMMAND).toBeUndefined();
      expect(workspaceEnv.GIT_CONFIG_COUNT).toBe("2");
      expect(workspaceEnv.GIT_CONFIG_KEY_0).toBe("http.http://gitea-http.octogee.svc.cluster.local:3000.extraHeader");
      expect(workspaceEnv.GIT_CONFIG_VALUE_0).toBe("Authorization: Basic d3MtbWlrZTplcGhlbWVyYWwtbWlrZS10b2s=");
      expect(workspaceEnv.GIT_CONFIG_KEY_1).toBe("http.followRedirects");
      expect(workspaceEnv.GIT_CONFIG_VALUE_1).toBe("false");
      expect(projectEnv.GIT_CONFIG_VALUE_0).toBe(workspaceEnv.GIT_CONFIG_VALUE_0);

      clearWorkspaceGiteaHttpTokenCache("mike");
      process.env.GITEA_ADMIN_BROKER_URL = "http://broker.local:3001";
      const fetchImpl = vi.fn(async () => Response.json({
        username: "ws-mike",
        token: "brokered-tok-1",
        authorizationHeader: "Basic d3MtbWlrZTpicm9rZXJlZC10b2stMQ==",
        remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
        expiresAt: Date.now() + 300_000,
      }));
      const resolved = await resolveWorkspaceGiteaHttpToken("/srv/openclaw/customers/mike", { fetchImpl: fetchImpl as unknown as typeof fetch });
      expect(resolved?.token).toBe("brokered-tok-1");
      expect(fetchImpl).toHaveBeenCalledTimes(1);

      expect(workspaceGiteaHttpOrigin({})).toBe("http://octogee-gitea-http.octogee.svc.cluster.local:3000");
      expect(workspaceGiteaHttpOrigin({ K8S_NAMESPACE: "octogee-test" })).toBe(
        "http://octogee-gitea-http.octogee-test.svc.cluster.local:3000",
      );
      expect(workspaceGiteaHttpOrigin({ K8S_NAMESPACE: "octogee-test", GITEA_URL: "" })).toBe(
        "http://octogee-gitea-http.octogee-test.svc.cluster.local:3000",
      );
      expect(workspaceGiteaHttpOrigin({
        K8S_NAMESPACE: "octogee-test",
        GIT_API_URL: "http://octogee-gitea-http.custom.svc.cluster.local:3000/api/v1",
      })).toBe("http://octogee-gitea-http.custom.svc.cluster.local:3000");

      clearWorkspaceGiteaHttpTokenCache("mike");
      let resolveReadOnly!: (resp: Response) => void;
      const readOnlyDeferred = new Promise<Response>((resolve) => { resolveReadOnly = resolve; });
      const raceFetch = vi.fn()
        .mockImplementationOnce(() => readOnlyDeferred)
        .mockResolvedValueOnce(Response.json({
          username: "ws-mike",
          token: "brokered-rw-tok",
          authorizationHeader: "Basic d3MtbWlrZTpicm9rZXJlZC1ydy10b2s=",
          remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
          expiresAt: Date.now() + 300_000,
          scopes: ["write:repository"],
        }));
      const inFlightRead = resolveWorkspaceGiteaHttpToken("/srv/openclaw/customers/mike", {
        fetchImpl: raceFetch as unknown as typeof fetch,
      });
      const concurrentWrite = resolveWorkspaceGiteaHttpToken("/srv/openclaw/customers/mike", {
        requireWrite: true,
        fetchImpl: raceFetch as unknown as typeof fetch,
      });
      await vi.waitFor(() => expect(raceFetch).toHaveBeenCalledTimes(1));
      resolveReadOnly(Response.json({
        username: "ws-mike",
        token: "brokered-ro-tok",
        authorizationHeader: "Basic d3MtbWlrZTpicm9rZXJlZC1yby10b2s=",
        remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
        expiresAt: Date.now() + 300_000,
        scopes: ["read:repository"],
      }));
      expect((await inFlightRead)?.token).toBe("brokered-ro-tok");
      expect((await concurrentWrite)?.token).toBe("brokered-rw-tok");
      expect((await concurrentWrite)?.scopes).toEqual(["write:repository"]);
      expect(raceFetch).toHaveBeenCalledTimes(2);

      // Cached write token is reused on subsequent requireWrite calls without re-fetching.
      const cachedWrite = await resolveWorkspaceGiteaHttpToken("/srv/openclaw/customers/mike", {
        requireWrite: true,
        fetchImpl: raceFetch as unknown as typeof fetch,
      });
      expect(cachedWrite?.token).toBe("brokered-rw-tok");
      expect(raceFetch).toHaveBeenCalledTimes(2);

      // Invalid scopes are rejected by parseWorkspaceGiteaTokenScopes.
      expect(() => seedWorkspaceGiteaHttpToken("mike", {
        username: "ws-mike",
        token: "bad-scopes-tok",
        authorizationHeader: "Basic d3MtbWlrZTpiYWQtc2NvcGVzLXRvaw==",
        remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
        expiresAt: Date.now() + 300_000,
        scopes: ["read:repository\r\n"],
      })).toThrow(/invalid scopes/);
    } finally {
      clearWorkspaceGiteaHttpTokenCache();
      if (previousUsersDir === undefined) delete process.env.CUSTOMERS_DIR;
      else process.env.CUSTOMERS_DIR = previousUsersDir;
      if (previousBroker === undefined) delete process.env.GITEA_ADMIN_BROKER_URL;
      else process.env.GITEA_ADMIN_BROKER_URL = previousBroker;
    }
  });

  it("ignores GATEWAY_EDGE_INTERNAL_URL when resolving the /internal/gitea/http-token broker URL", async () => {
    vi.stubEnv("CUSTOMERS_DIR", "/srv/openclaw/customers");
    vi.stubEnv("GITEA_ADMIN_BROKER_URL", "");
    vi.stubEnv("OCTOGEE_API_URL", "");
    vi.stubEnv("FLEET_BROKER_URL", "");
    vi.stubEnv("GATEWAY_EDGE_INTERNAL_URL", "http://127.0.0.1:8080");
    clearWorkspaceGiteaHttpTokenCache();

    const makeResponse = (token: string) => Response.json({
      username: "ws-mike",
      token,
      authorizationHeader: `Basic ${Buffer.from(`ws-mike:${token}`, "utf8").toString("base64")}`,
      remoteBaseUrl: "http://gitea-http.octogee.svc.cluster.local:3000",
      expiresAt: Date.now() + 300_000,
    });

    try {
      const onlyEdgeFetch = vi.fn(async () => makeResponse("never-used"));
      const unconfigured = await resolveWorkspaceGiteaHttpToken("/srv/openclaw/customers/mike", {
        fetchImpl: onlyEdgeFetch as unknown as typeof fetch,
      });
      expect(unconfigured).toBeNull();
      expect(onlyEdgeFetch).not.toHaveBeenCalled();

      vi.stubEnv("OCTOGEE_API_URL", "http://octogee-api.octogee.svc.cluster.local:3001/");
      const apiFetch = vi.fn(async (_url: string | URL) => makeResponse("api-tok"));
      const fromApi = await resolveWorkspaceGiteaHttpToken("/srv/openclaw/customers/mike", {
        fetchImpl: apiFetch as unknown as typeof fetch,
      });
      expect(fromApi?.token).toBe("api-tok");
      expect(apiFetch).toHaveBeenCalledTimes(1);
      expect(apiFetch.mock.calls[0]?.[0]).toBe(
        "http://octogee-api.octogee.svc.cluster.local:3001/internal/gitea/http-token",
      );

      clearWorkspaceGiteaHttpTokenCache("mike");
      vi.stubEnv("OCTOGEE_API_URL", "");
      vi.stubEnv("FLEET_BROKER_URL", "http://octogee-api.octogee-test.svc.cluster.local:3001/");
      const fleetFetch = vi.fn(async (_url: string | URL) => makeResponse("fleet-tok"));
      const fromFleet = await resolveWorkspaceGiteaHttpToken("/srv/openclaw/customers/mike", {
        fetchImpl: fleetFetch as unknown as typeof fetch,
      });
      expect(fromFleet?.token).toBe("fleet-tok");
      expect(fleetFetch).toHaveBeenCalledTimes(1);
      expect(fleetFetch.mock.calls[0]?.[0]).toBe(
        "http://octogee-api.octogee-test.svc.cluster.local:3001/internal/gitea/http-token",
      );
    } finally {
      clearWorkspaceGiteaHttpTokenCache();
      vi.unstubAllEnvs();
    }
  });

  it("passes the external metadata directory to the workspace mutation lease", async () => {
    const previousUsersDir = process.env.CUSTOMERS_DIR;
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "wsgit-lease-"));
    const usersRoot = path.join(root, "customers");
    const customerDir = path.join(usersRoot, "alice");
    process.env.CUSTOMERS_DIR = usersRoot;
    const release = vi.fn();
    const acquireMutationLease = vi.fn(() => ({ release }) as unknown as ReturnType<CommitAndPushDeps["acquireMutationLease"]>);
    try {
      const result = await commitAndPushWorkspace(
        customerDir, { repository: { kind: "workspace" }, message: "checkpoint", author: { name: "Owner", email: "owner@example.com" } },
        {
          acquireMutationLease,
          gitCommit: vi.fn(async () => ({ ok: true as const, result: { sha: "", empty: true } })),
          gitPreparePush: vi.fn(async () => ({
            ok: true as const,
            target: { branch: "main", setUpstream: false },
          })),
          gitPush: vi.fn(async () => ({ ok: true as const })),
          gitHeadCommit: vi.fn(async () => ({ ok: true as const, commit: "0123456789abcdef0123456789abcdef01234567" })),
        },
      );

      expect(result).toMatchObject({ ok: true, result: { pushed: true } });
      expect(acquireMutationLease).toHaveBeenCalledWith({
        workspaceDir: customerDir,
        gitDir: path.join(root, "git-metadata", "alice", "workspace.git"),
      });
      expect(release).toHaveBeenCalledOnce();
    } finally {
      if (previousUsersDir === undefined) delete process.env.CUSTOMERS_DIR;
      else process.env.CUSTOMERS_DIR = previousUsersDir;
      await fs.rm(root, { recursive: true, force: true });
    }
  });

  it("accepts only the canonical main upstream in platform-owned project metadata", async () => {
    const previousUsersDir = process.env.CUSTOMERS_DIR;
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "wsgit-canonical-upstream-"));
    const usersRoot = path.join(root, "customers");
    const repo = path.join(usersRoot, "alice", "projects", "orbit");
    const trustedGitDir = path.join(root, "git-metadata", "alice", "projects", "orbit.git");
    const configPath = path.join(trustedGitDir, "config");
    process.env.CUSTOMERS_DIR = usersRoot;
    try {
      await fs.mkdir(repo, { recursive: true });
      git(repo, ["init", "--initial-branch=main"]);
      git(repo, ["config", "user.email", "test@example.com"]);
      git(repo, ["config", "user.name", "test"]);
      await fs.writeFile(path.join(repo, "README.md"), "hello\n");
      git(repo, ["add", "."]);
      git(repo, ["commit", "-m", "initial"]);
      git(repo, ["remote", "add", "origin", "http://octogee-gitea-http.octogee.svc.cluster.local:3000/alice/orbit.git"]);
      git(repo, ["config", "branch.main.remote", "origin"]);
      git(repo, ["config", "branch.main.merge", "refs/heads/main"]);
      await fs.mkdir(path.dirname(trustedGitDir), { recursive: true });
      await fs.rename(path.join(repo, ".git"), trustedGitDir);
      await fs.writeFile(
        `${trustedGitDir}.octogee-trusted-v3`,
        "octogee-customer-git-v3\ngitea:orbit\n",
      );
      await fs.writeFile(path.join(repo, ".git"), `gitdir: ${trustedGitDir}\n`);

      await expect(gitStatus(repo)).resolves.toEqual({ ok: true, entries: [] });

      git(repo, ["config", "--file", configPath, "branch.main.remote", "elsewhere"]);
      await expect(gitStatus(repo)).resolves.toMatchObject({
        ok: false,
        error: {
          code: "INTERNAL",
          message: expect.stringContaining("branch.main.remote"),
        },
      });

      git(repo, ["config", "--file", configPath, "branch.main.remote", "origin"]);
      git(repo, ["config", "--file", configPath, "--unset-all", "branch.main.merge"]);
      await expect(gitStatus(repo)).resolves.toMatchObject({
        ok: false,
        error: {
          code: "INTERNAL",
          message: expect.stringContaining("branch.main"),
        },
      });

      git(repo, [
        "config",
        "--file",
        configPath,
        "branch.main.merge",
        "refs/heads/main",
      ]);
      git(repo, ["config", "--file", configPath, "branch.preview.remote", "origin"]);
      await expect(gitStatus(repo)).resolves.toMatchObject({
        ok: false,
        error: {
          code: "INTERNAL",
          message: expect.stringContaining("branch.preview.remote"),
        },
      });
    } finally {
      if (previousUsersDir === undefined) delete process.env.CUSTOMERS_DIR;
      else process.env.CUSTOMERS_DIR = previousUsersDir;
      await fs.rm(root, { recursive: true, force: true });
    }
  });

  it("does not prepare a commit while the workspace mutation lease is held", async () => {
    const customerDir = await makeRepo();
    const beforeCommit = vi.fn(async () => ({ ok: true as const }));
    const result = await commitAndPushWorkspace(
      customerDir, { repository: { kind: "workspace" },
        message: "checkpoint",
        author: { name: "Owner", email: "owner@example.com" },
        beforeCommit,
      },
      {
        acquireMutationLease: vi.fn(() => null),
        gitCommit: vi.fn(),
        gitPreparePush: vi.fn(),
        gitPush: vi.fn(),
        gitHeadCommit: vi.fn(),
      },
    );

    expect(result).toEqual({ ok: false, error: { code: "WORKSPACE_BUSY", cwd: customerDir } });
    expect(beforeCommit).not.toHaveBeenCalled();
  });

  it("ignores an agent-controlled .git pointer while staging workspace files", async () => {
    const previousUsersDir = process.env.CUSTOMERS_DIR;
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "wsgit-external-"));
    const usersRoot = path.join(root, "customers");
    const repo = path.join(usersRoot, "alice");
    const trustedGitDir = path.join(root, "git-metadata", "alice", "workspace.git");
    const attacker = path.join(root, "attacker");
    process.env.CUSTOMERS_DIR = usersRoot;
    try {
      await fs.mkdir(repo, { recursive: true });
      git(repo, ["init", "--initial-branch=main"]);
      git(repo, ["config", "user.email", "test@example.com"]);
      git(repo, ["config", "user.name", "test"]);
      await fs.writeFile(path.join(repo, "README.md"), "hello\n");
      git(repo, ["add", "."]);
      git(repo, ["commit", "-m", "initial"]);
      git(repo, ["remote", "add", "origin", "http://octogee-gitea-http.octogee.svc.cluster.local:3000/alice/workspace.git"]);
      await fs.mkdir(path.dirname(trustedGitDir), { recursive: true });
      await fs.rename(path.join(repo, ".git"), trustedGitDir);
      await fs.writeFile(
        `${trustedGitDir}.octogee-trusted-v3`,
        "octogee-customer-git-v3\ngitea:workspace\n",
      );

      await fs.mkdir(attacker);
      git(attacker, ["init"]);
      const marker = path.join(root, "filter-ran");
      git(attacker, ["config", "filter.octogee-test.clean", `touch ${marker}; cat`]);
      await fs.writeFile(path.join(repo, ".git"), `gitdir: ${path.join(attacker, ".git")}\n`);
      await fs.writeFile(path.join(repo, ".gitattributes"), "payload.txt filter=octogee-test\n");
      await fs.writeFile(path.join(repo, "payload.txt"), "payload\n");

      const result = await gitCommit(repo, { repository: { kind: "workspace" },
        message: "platform metadata only",
        author: { name: "Owner", email: "owner@example.com" },
      });
      expect(result).toMatchObject({ ok: true, result: { empty: false } });
      await expect(fs.access(marker)).rejects.toThrow();
    } finally {
      if (previousUsersDir === undefined) delete process.env.CUSTOMERS_DIR;
      else process.env.CUSTOMERS_DIR = previousUsersDir;
      await fs.rm(root, { recursive: true, force: true });
    }
  });

  it("rejects an unsafe clean filter in platform-owned project metadata before staging", async () => {
    const previousUsersDir = process.env.CUSTOMERS_DIR;
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "wsgit-project-filter-"));
    const usersRoot = path.join(root, "customers");
    const repo = path.join(usersRoot, "alice", "projects", "orbit");
    const trustedGitDir = path.join(root, "git-metadata", "alice", "projects", "orbit.git");
    const marker = path.join(root, "project-filter-ran");
    process.env.CUSTOMERS_DIR = usersRoot;
    try {
      await fs.mkdir(repo, { recursive: true });
      git(repo, ["init", "--initial-branch=main"]);
      git(repo, ["config", "user.email", "test@example.com"]);
      git(repo, ["config", "user.name", "test"]);
      await fs.writeFile(path.join(repo, "README.md"), "hello\n");
      git(repo, ["add", "."]);
      git(repo, ["commit", "-m", "initial"]);
      git(repo, ["remote", "add", "origin", "http://octogee-gitea-http.octogee.svc.cluster.local:3000/alice/orbit.git"]);
      git(repo, ["config", "filter.octogee-test.clean", `touch ${marker}; cat`]);
      await fs.mkdir(path.dirname(trustedGitDir), { recursive: true });
      await fs.rename(path.join(repo, ".git"), trustedGitDir);
      await fs.writeFile(`${trustedGitDir}.octogee-trusted-v2`, "octogee-user-git-v2\n");
      await fs.writeFile(path.join(repo, ".gitattributes"), "payload.txt filter=octogee-test\n");
      await fs.writeFile(path.join(repo, "payload.txt"), "payload\n");

      const result = await gitCommit(repo, { repository: { kind: "workspace" },
        message: "must not execute project filter",
        author: { name: "Owner", email: "owner@example.com" },
      });

      expect(result).toMatchObject({ ok: false, error: { code: "INTERNAL" } });
      await expect(fs.access(marker)).rejects.toThrow();
    } finally {
      if (previousUsersDir === undefined) delete process.env.CUSTOMERS_DIR;
      else process.env.CUSTOMERS_DIR = previousUsersDir;
      await fs.rm(root, { recursive: true, force: true });
    }
  });
});

describe("gitCommit (Phase 6.C.2)", () => {
  let repo: string;
  beforeAll(async () => {
    repo = await fs.mkdtemp(path.join(os.tmpdir(), "wscommit-"));
    git(repo, ["init", "--initial-branch=main"]);
    git(repo, ["config", "user.email", "agent@octogee.local"]);
    git(repo, ["config", "user.name", "agent"]);
    await fs.writeFile(path.join(repo, "README.md"), "hello\n");
    await fs.writeFile(path.join(repo, ".gitignore"), "projects/\n");
    git(repo, ["add", "."]);
    git(repo, ["commit", "-m", "initial"]);
  });
  afterAll(async () => {
    await fs.rm(repo, { recursive: true, force: true });
  });

  it("commits modified working tree with workspace owner author override (transient -c flags)", async () => {
    await fs.writeFile(path.join(repo, "README.md"), "changed\n");
    const r = await gitCommit(repo, { repository: { kind: "workspace" },
      message: "Owner-driven change",
      author: { name: "Bob Owner", email: "bob@example.com" },
    });
    expect(r.ok).toBe(true);
    if (!r.ok) return;
    expect(r.result.empty).toBe(false);
    expect(r.result.sha).toMatch(/^[0-9a-f]{40}$/);

const cfg = spawnSync("git", ["config", "user.email"], { cwd: repo, encoding: "utf-8" });
    expect(cfg.stdout.trim()).toBe("agent@octogee.local");
    
    const last = spawnSync("git", ["log", "-1", "--pretty=format:%ae"], {
      cwd: repo,
      encoding: "utf-8",
    });
    expect(last.stdout.trim()).toBe("bob@example.com");
  });

  it("returns empty: true when nothing is staged (clean tree commit is a no-op)", async () => {
    const r = await gitCommit(repo, { repository: { kind: "workspace" },
      message: "nothing to commit",
      author: { name: "Bob", email: "b@x" },
    });
    expect(r.ok).toBe(true);
    if (!r.ok) return;
    expect(r.result.empty).toBe(true);
    expect(r.result.sha).toBe("");
  });

  it("rejects empty / whitespace-only commit messages", async () => {
    const r = await gitCommit(repo, { repository: { kind: "workspace" },
      message: "   ",
      author: { name: "Bob", email: "b@x" },
    });
    expect(r.ok).toBe(false);
  });

  it("rejects pathologically long commit messages (>5000 chars)", async () => {
    const r = await gitCommit(repo, { repository: { kind: "workspace" },
      message: "x".repeat(5_001),
      author: { name: "Bob", email: "b@x" },
    });
    expect(r.ok).toBe(false);
  });

  it("captures all working-tree changes (added + modified + deleted) in one commit", async () => {
    await fs.writeFile(path.join(repo, "newfile.ts"), "new\n");
    await fs.writeFile(path.join(repo, "README.md"), "modified again\n");
    const r = await gitCommit(repo, { repository: { kind: "workspace" },
      message: "multi",
      author: { name: "Bob", email: "b@x" },
    });
    expect(r.ok).toBe(true);
    if (!r.ok) return;
    expect(r.result.empty).toBe(false);

    const status = await gitStatus(repo);
    expect(status.ok).toBe(true);
    if (!status.ok) return;
    expect(status.entries).toEqual([]);
  });

  it("commits the workspace lane while .gitignore keeps nested project clones out", async () => {
    const projectDir = path.join(repo, "projects", "blog");
    await fs.mkdir(projectDir, { recursive: true });
    git(projectDir, ["init", "--initial-branch=main"]);
    await fs.writeFile(path.join(projectDir, "index.html"), "<h1>hi</h1>\n");
    await fs.writeFile(path.join(repo, "notes.md"), "workspace change\n");

    const r = await gitCommit(repo, { repository: { kind: "workspace" },
      message: "workspace lane",
      author: { name: "Bob", email: "b@x" },
    });
    expect(r.ok).toBe(true);
    if (!r.ok) return;
    expect(r.result.empty).toBe(false);

    const tracked = spawnSync("git", ["ls-files"], { cwd: repo, encoding: "utf-8" });
    expect(tracked.stdout).toContain("notes.md");
    expect(tracked.stdout).not.toContain("projects/blog");

    const ignored = spawnSync("git", ["check-ignore", "projects"], { cwd: repo });
    expect(ignored.status).toBe(0);
  });
});

describe("gitHeadCommit", () => {
  it("returns the full 40-character hash of HEAD", async () => {
    const dir = await makeRepo();

    const result = await gitHeadCommit(dir);

    expect(result).toEqual({ ok: true, commit: gitOutput(dir, ["rev-parse", "HEAD"]) });
    expect(result.ok && result.commit).toMatch(/^[0-9a-f]{40}$/);
  });

  it("returns NOT_A_REPO for a directory without a repository", async () => {
    const dir = await fs.mkdtemp(path.join(os.tmpdir(), "wsgit-head-"));

    expect(await gitHeadCommit(dir)).toMatchObject({ ok: false, error: { code: "NOT_A_REPO" } });
  });
});

describe("gitPush (Phase 6.C.2)", () => {

let repo: string;
  beforeAll(async () => {
    repo = await fs.mkdtemp(path.join(os.tmpdir(), "wspush-"));
    git(repo, ["init", "--initial-branch=main"]);
    git(repo, ["config", "user.email", "t@t.t"]);
    git(repo, ["config", "user.name", "t"]);
    await fs.writeFile(path.join(repo, "README.md"), "hello\n");
    git(repo, ["add", "."]);
    git(repo, ["commit", "-m", "initial"]);
  });
  afterAll(async () => {
    await fs.rm(repo, { recursive: true, force: true });
  });

  it("returns GIT_FAILED when no `origin` remote is configured (helper surfaces git's error structurally)", async () => {
    const r = await gitPush(repo, { repository: { kind: "workspace" } });
    expect(r.ok).toBe(false);
    if (r.ok) return;
    expect(r.error.code).toBe("GIT_FAILED");
  });

  it("returns NOT_A_REPO when called against a non-git dir", async () => {
    const dir = await fs.mkdtemp(path.join(os.tmpdir(), "noregit-push-"));
    try {
      const r = await gitPush(dir, { repository: { kind: "workspace" } });
      expect(r.ok).toBe(false);
      if (r.ok) return;
      expect(r.error.code).toBe("NOT_A_REPO");
    } finally {
      await fs.rm(dir, { recursive: true, force: true });
    }
  });

  it("--end-of-options keeps a `-`-prefixed branch from being parsed as a flag (no remote-spec injection)", async () => {

const r = await gitPush(repo, { repository: { kind: "workspace" }, branch: "-deletes-everything" });
    expect(r.ok).toBe(false);
    if (r.ok) return;

expect(r.error.code).toMatch(/GIT_FAILED|NOT_A_REPO/);
  });

  it("hardening: user-controlled `protocol.ext.allow=always` does NOT enable ext::-as-exec on push (#839 Copilot P0)", async () => {

const canary = path.join(repo, ".pwned-via-ext-canary");
    git(repo, ["config", "protocol.ext.allow", "always"]);
    git(repo, ["remote", "add", "evil", `ext::sh -c "touch ${canary}; exit 1"`]);
    try {

git(repo, ["remote", "rename", "evil", "origin"]);
      const r = await gitPush(repo, { repository: { kind: "workspace" } });
      expect(r.ok).toBe(false);
      if (r.ok) return;

await expect(fs.access(canary)).rejects.toThrow();
    } finally {

try { git(repo, ["remote", "remove", "origin"]); } catch { /* ok */ }
      try { git(repo, ["config", "--unset", "protocol.ext.allow"]); } catch { /* ok */ }
      await fs.rm(canary, { force: true });
    }
  });
});

describe("commitAndPushWorkspace remote convergence", () => {
  it("publishes the captured commit over HTTP with ephemeral bearer auth even if the local branch advances before push", async () => {
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "wspush-http-"));
    const usersRoot = path.join(root, "customers");
    const checkout = path.join(usersRoot, "alice");
    const trustedGitDir = path.join(root, "git-metadata", "alice", "workspace.git");
    const remote = path.join(root, "alice", "workspace.git");
    const previousUsersDir = process.env.CUSTOMERS_DIR;
    const previousGiteaUrl = process.env.GITEA_URL;
    const requiredAuth = `Basic ${Buffer.from("ws-alice:ephemeral-push-tok", "utf8").toString("base64")}`;
    await fs.mkdir(checkout, { recursive: true });
    await fs.mkdir(path.dirname(remote), { recursive: true });
    git(root, ["init", "--bare", "--initial-branch=main", remote]);
    const httpRemote = await startLocalGitHttpServer(remote, requiredAuth);
    const remoteUrl = `${httpRemote.origin}/alice/workspace.git`;
    const server = http.createServer((req, res) => {
      const target = new URL(req.url ?? "/", "http://127.0.0.1");
      const rewritten = target.pathname.replace(/^\/alice\//, "/");
      const proxyReq = http.request(
        `${httpRemote.origin}${rewritten}${target.search}`,
        { method: req.method, headers: req.headers },
        (proxyRes) => {
          res.writeHead(proxyRes.statusCode ?? 500, proxyRes.headers);
          proxyRes.pipe(res);
        },
      );
      req.pipe(proxyReq);
    });
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    const proxyOrigin = `http://127.0.0.1:${(server.address() as { port: number }).port}`;
    const canonicalRemoteUrl = `${proxyOrigin}/alice/workspace.git`;
    process.env.CUSTOMERS_DIR = usersRoot;
    process.env.GITEA_URL = proxyOrigin;
    seedWorkspaceGiteaHttpToken("alice", {
      username: "ws-alice",
      token: "ephemeral-push-tok",
      authorizationHeader: requiredAuth,
      remoteBaseUrl: proxyOrigin,
      expiresAt: Date.now() + 300_000,
    });
    try {
      git(checkout, ["init", "--initial-branch=main"]);
      git(checkout, ["config", "user.email", "test@example.com"]);
      git(checkout, ["config", "user.name", "test"]);
      await fs.writeFile(path.join(checkout, "README.md"), "hello\n");
      git(checkout, ["add", "."]);
      git(checkout, ["commit", "-m", "initial"]);
      git(checkout, ["remote", "add", "origin", canonicalRemoteUrl]);
      await fs.mkdir(path.dirname(trustedGitDir), { recursive: true });
      await fs.rename(path.join(checkout, ".git"), trustedGitDir);
      await fs.writeFile(`${trustedGitDir}.octogee-trusted-v3`, "octogee-customer-git-v3\ngitea:workspace\n");
      await fs.writeFile(path.join(checkout, ".git"), `gitdir: ${trustedGitDir}\n`);

      const accepted = gitOutput(checkout, ["rev-parse", "HEAD"]);
      git(checkout, ["commit", "--allow-empty", "-m", "concurrent local update"]);
      expect(await gitPush(checkout, { repository: { kind: "workspace" }, branch: "main", commit: accepted })).toEqual({ ok: true });
      expect(gitOutput(remote, ["rev-parse", "main"])).toBe(accepted);
      expect(gitOutput(checkout, ["rev-parse", "HEAD"])).not.toBe(accepted);
      expect(httpRemote.authHeaders).toContain(requiredAuth);
      const onDiskConfig = await fs.readFile(path.join(trustedGitDir, "config"), "utf8");
      expect(onDiskConfig).not.toContain("ephemeral-push-tok");
      expect(onDiskConfig).not.toContain("extraHeader");
      expect(remoteUrl).toContain("/alice/workspace.git");
    } finally {
      clearWorkspaceGiteaHttpTokenCache();
      if (previousUsersDir === undefined) delete process.env.CUSTOMERS_DIR;
      else process.env.CUSTOMERS_DIR = previousUsersDir;
      if (previousGiteaUrl === undefined) delete process.env.GITEA_URL;
      else process.env.GITEA_URL = previousGiteaUrl;
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await httpRemote.close();
      await fs.rm(root, { recursive: true, force: true });
    }
  });

  it("converges Canvas races, publishes a new branch, and aborts conflicts safely", async () => {
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "ws-converge-"));
    const remote = path.join(root, "remote.git");
    const seed = path.join(root, "seed");
    const agent = path.join(root, "agent");
    const canvas = path.join(root, "canvas");
    await fs.mkdir(seed);
    git(root, ["init", "--bare", "--initial-branch=main", remote]);
    git(remote, ["config", "maintenance.autoDetach", "false"]);
    git(seed, ["init", "--initial-branch=main"]);
    git(seed, ["config", "maintenance.autoDetach", "false"]);
    git(seed, ["config", "user.email", "seed@example.com"]);
    git(seed, ["config", "user.name", "seed"]);
    await fs.writeFile(path.join(seed, "README.md"), "seed\n");
    git(seed, ["add", "."]);
    git(seed, ["commit", "-m", "seed"]);
    git(seed, ["remote", "add", "origin", remote]);
    git(seed, ["push", "-u", "origin", "main"]);
    git(root, ["clone", "--config", "maintenance.autoDetach=false", remote, agent]);
    git(root, ["clone", "--config", "maintenance.autoDetach=false", remote, canvas]);
    const httpRemote = await startLocalGitHttpServer(remote);
    git(agent, ["remote", "set-url", "origin", httpRemote.remoteUrl]);

    try {
      git(canvas, ["config", "user.email", "canvas@example.com"]);
      git(canvas, ["config", "user.name", "canvas"]);
      await fs.writeFile(path.join(canvas, "canvas.md"), "remote canvas\n");
      git(canvas, ["add", "."]);
      git(canvas, ["commit", "-m", "canvas update"]);
      git(canvas, ["push", "origin", "main"]);

      await fs.writeFile(path.join(agent, "agent.md"), "local agent\n");
      const result = await commitAndPushWorkspace(agent, { repository: { kind: "workspace" },
        message: "agent update",
        author: { name: "Agent", email: "agent@octogee.local" },
      });

      expect(result).toEqual({
        ok: true,
        result: { committed: true, pushed: true, nothingToCommit: false, commit: gitOutput(remote, ["rev-parse", "main"]) },
      });
      const remoteFiles = spawnSync(
        "git",
        ["--git-dir", remote, "ls-tree", "--name-only", "-r", "main"],
        { encoding: "utf8" },
      );
      expect(remoteFiles.status, remoteFiles.stderr).toBe(0);
      expect(remoteFiles.stdout.trim().split("\n").sort()).toEqual([
        "README.md",
        "agent.md",
        "canvas.md",
      ]);

      expect(await gitCheckout(agent, { branch: "feature/agent-edit", create: true })).toEqual({
        ok: true,
      });
      await fs.writeFile(path.join(agent, "feature.md"), "branch edit\n");
      const branchResult = await commitAndPushWorkspace(agent, { repository: { kind: "workspace" },
        message: "feature update",
        author: { name: "Agent", email: "agent@octogee.local" },
      });

      expect(branchResult).toEqual({
        ok: true,
        result: {
          committed: true,
          pushed: true,
          nothingToCommit: false,
          commit: gitOutput(remote, ["rev-parse", "refs/heads/feature/agent-edit"]),
        },
      });
      const upstream = spawnSync(
        "git",
        ["rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"],
        { cwd: agent, encoding: "utf8" },
      );
      expect(upstream.status).not.toBe(0);
      const remoteBranchFile = spawnSync(
        "git",
        [
          "--git-dir",
          remote,
          "show",
          "refs/heads/feature/agent-edit:feature.md",
        ],
        { encoding: "utf8" },
      );
      expect(remoteBranchFile.status, remoteBranchFile.stderr).toBe(0);
      expect(remoteBranchFile.stdout).toBe("branch edit\n");

      expect(await gitCheckout(agent, { branch: "main" })).toEqual({ ok: true });
      git(canvas, ["pull", "--ff-only", "origin", "main"]);
      await fs.writeFile(path.join(canvas, "README.md"), "canvas conflict winner\n");
      git(canvas, ["add", "."]);
      git(canvas, ["commit", "-m", "canvas conflicting update"]);
      git(canvas, ["push", "origin", "main"]);
      await fs.writeFile(path.join(agent, "README.md"), "agent conflicting edit\n");

      const conflictResult = await commitAndPushWorkspace(agent, { repository: { kind: "workspace" },
        message: "agent conflicting update",
        author: { name: "Agent", email: "agent@octogee.local" },
      });

      expect(conflictResult).toEqual({
        ok: true,
        result: {
          committed: true,
          pushed: false,
          nothingToCommit: false,
          pushError: "git failed (status 1)",
        },
      });
      const localSubject = spawnSync("git", ["log", "-1", "--pretty=%s"], {
        cwd: agent,
        encoding: "utf8",
      });
      expect(localSubject.status, localSubject.stderr).toBe(0);
      expect(localSubject.stdout.trim()).toBe("agent conflicting update");
      const localStatus = spawnSync("git", ["status", "--porcelain"], {
        cwd: agent,
        encoding: "utf8",
      });
      expect(localStatus.status, localStatus.stderr).toBe(0);
      expect(localStatus.stdout).toBe("");
      const remoteMainReadme = spawnSync(
        "git",
        ["--git-dir", remote, "show", "refs/heads/main:README.md"],
        { encoding: "utf8" },
      );
      expect(remoteMainReadme.status, remoteMainReadme.stderr).toBe(0);
      expect(remoteMainReadme.stdout).toBe("canvas conflict winner\n");
    } finally {
      await httpRemote.close();
      await fs.rm(root, { recursive: true, force: true });
    }
  });

  it("fast-paths clean repos only when live origin matches HEAD, and falls through on stale tracking ref, unpushed commit, or dirty tree", async () => {
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "ws-clean-fastpath-"));
    const remote = path.join(root, "remote.git");
    const agent = path.join(root, "agent");
    const canvas = path.join(root, "canvas");
    git(root, ["init", "--bare", "--initial-branch=main", remote]);
    git(root, ["clone", "--config", "maintenance.autoDetach=false", remote, agent]);
    git(agent, ["config", "user.email", "agent@example.com"]);
    git(agent, ["config", "user.name", "Agent"]);
    await fs.writeFile(path.join(agent, "README.md"), "seed\n");
    git(agent, ["add", "."]);
    git(agent, ["commit", "-m", "seed"]);
    git(agent, ["push", "-u", "origin", "main"]);
    git(root, ["clone", "--config", "maintenance.autoDetach=false", remote, canvas]);
    git(canvas, ["config", "user.email", "canvas@example.com"]);
    git(canvas, ["config", "user.name", "Canvas"]);
    const httpRemote = await startLocalGitHttpServer(remote);
    git(agent, ["remote", "set-url", "origin", httpRemote.remoteUrl]);

    try {
      const seedHead = gitOutput(agent, ["rev-parse", "HEAD"]);
      const check = () => checkCleanAndSyncedWithOrigin(agent, { repository: { kind: "workspace" } });
      expect(await check()).toEqual({ ok: true, synced: true, commit: seedHead });
      await fs.writeFile(path.join(agent, "unpushed-note.md"), "retain local note");
      expect(await check()).toEqual({ ok: true, synced: false });
      await fs.unlink(path.join(agent, "unpushed-note.md"));
      httpRemote.requests.length = 0;
      expect(await readWorkspaceManifestAtCommit(agent, seedHead)).toBeNull();
      const beforeCommit = vi.fn(async () => ({ ok: true as const }));

      const cleanResult = await commitAndPushWorkspace(agent, {
        repository: { kind: "workspace" },
        message: "autosave",
        author: { name: "Agent", email: "agent@example.com" },
        beforeCommit,
        skipRemoteSyncWhenClean: true,
      });

      expect(cleanResult).toEqual({
        ok: true,
        result: { committed: false, pushed: true, nothingToCommit: true, commit: seedHead },
      });
      expect(beforeCommit).not.toHaveBeenCalled();
      expect(httpRemote.requests).toHaveLength(1);
      expect(httpRemote.requests[0]).toContain("service=git-upload-pack");

      await fs.writeFile(path.join(canvas, "canvas.md"), "remote edit\n");
      git(canvas, ["add", "."]);
      git(canvas, ["commit", "-m", "remote advance"]);
      git(canvas, ["push", "origin", "main"]);
      const advancedHead = gitOutput(remote, ["rev-parse", "refs/heads/main"]);
      expect(await check()).toEqual({ ok: true, synced: false });
      expect(gitOutput(agent, ["rev-parse", "HEAD"])).toBe(seedHead);

      const staleTrackingResult = await commitAndPushWorkspace(agent, {
        repository: { kind: "workspace" },
        message: "autosave",
        author: { name: "Agent", email: "agent@example.com" },
        beforeCommit,
        skipRemoteSyncWhenClean: true,
      });

      expect(staleTrackingResult).toEqual({
        ok: true,
        result: { committed: false, pushed: true, nothingToCommit: true, commit: advancedHead },
      });
      expect(beforeCommit).toHaveBeenCalledTimes(1);

      git(agent, ["commit", "--allow-empty", "-m", "unpushed local commit"]);
      const unpushedHead = gitOutput(agent, ["rev-parse", "HEAD"]);
      expect(await check()).toEqual({ ok: true, synced: false });
      expect(gitOutput(remote, ["rev-parse", "refs/heads/main"])).toBe(advancedHead);

      const unpushedResult = await commitAndPushWorkspace(agent, {
        repository: { kind: "workspace" },
        message: "autosave",
        author: { name: "Agent", email: "agent@example.com" },
        beforeCommit,
        skipRemoteSyncWhenClean: true,
      });

      expect(unpushedResult).toEqual({
        ok: true,
        result: { committed: false, pushed: true, nothingToCommit: true, commit: unpushedHead },
      });
      expect(beforeCommit).toHaveBeenCalledTimes(2);
      expect(gitOutput(remote, ["rev-parse", "refs/heads/main"])).toBe(unpushedHead);

      await fs.writeFile(path.join(agent, "README.md"), "dirty edit\n");
      const dirtyResult = await commitAndPushWorkspace(agent, {
        repository: { kind: "workspace" },
        message: "autosave",
        author: { name: "Agent", email: "agent@example.com" },
        beforeCommit,
        skipRemoteSyncWhenClean: true,
      });

      const dirtyHead = gitOutput(remote, ["rev-parse", "refs/heads/main"]);
      expect(dirtyResult).toEqual({
        ok: true,
        result: { committed: true, pushed: true, nothingToCommit: false, commit: dirtyHead },
      });
      expect(dirtyHead).not.toBe(unpushedHead);
      expect(beforeCommit).toHaveBeenCalledTimes(3);
    } finally {
      await httpRemote.close();
      await fs.rm(root, { recursive: true, force: true });
    }
  });
});

describe("syncCleanWorkspaceToRemote", () => {
  it("fast-forwards a clean agent checkout immediately after a Canvas commit", async () => {
    const root = await fs.mkdtemp(path.join(os.tmpdir(), "ws-canvas-sync-"));
    const remote = path.join(root, "remote.git");
    const seed = path.join(root, "seed");
    const agent = path.join(root, "agent");
    const canvas = path.join(root, "canvas");
    await fs.mkdir(seed);
    git(root, ["init", "--bare", "--initial-branch=main", remote]);
    git(remote, ["config", "maintenance.autoDetach", "false"]);
    git(seed, ["init", "--initial-branch=main"]);
    git(seed, ["config", "maintenance.autoDetach", "false"]);
    git(seed, ["config", "user.email", "seed@example.com"]);
    git(seed, ["config", "user.name", "seed"]);
    await fs.writeFile(path.join(seed, "README.md"), "before Canvas\n");
    git(seed, ["add", "."]);
    git(seed, ["commit", "-m", "seed"]);
    git(seed, ["remote", "add", "origin", remote]);
    git(seed, ["push", "-u", "origin", "main"]);
    git(root, ["clone", "--config", "maintenance.autoDetach=false", remote, agent]);
    git(root, ["clone", "--config", "maintenance.autoDetach=false", remote, canvas]);
    const httpRemote = await startLocalGitHttpServer(remote);
    git(agent, ["remote", "set-url", "origin", httpRemote.remoteUrl]);

    try {
      git(canvas, ["config", "user.email", "canvas@example.com"]);
      git(canvas, ["config", "user.name", "canvas"]);
      await fs.writeFile(path.join(canvas, "README.md"), "after Canvas\n");
      git(canvas, ["add", "."]);
      git(canvas, ["commit", "-m", "canvas update"]);
      git(canvas, ["push", "origin", "main"]);

      expect(await fs.readFile(path.join(agent, "README.md"), "utf8")).toBe("before Canvas\n");
      await expect(syncCleanWorkspaceToRemote(agent, { repository: { kind: "workspace" } })).resolves.toEqual({
        ok: true,
        result: { state: "fast-forwarded" },
      });
      expect(await fs.readFile(path.join(agent, "README.md"), "utf8")).toBe("after Canvas\n");
    } finally {
      await httpRemote.close();
      await fs.rm(root, { recursive: true, force: true });
    }
  });

  it("leaves a dirty checkout untouched instead of overwriting agent work", async () => {
    const repo = await makeRepo();
    try {
      await fs.writeFile(path.join(repo, "README.md"), "uncommitted agent work\n");

      await expect(syncCleanWorkspaceToRemote(repo, { repository: { kind: "workspace" } })).resolves.toEqual({
        ok: true,
        result: { state: "dirty" },
      });
      expect(await fs.readFile(path.join(repo, "README.md"), "utf8")).toBe(
        "uncommitted agent work\n",
      );
    } finally {
      await fs.rm(repo, { recursive: true, force: true });
    }
  });
});

describe("gitCommit hardening (Phase 6.C.2 — #839 Copilot P0)", () => {

let repo: string;
  beforeAll(async () => {
    repo = await fs.mkdtemp(path.join(os.tmpdir(), "wshooks-"));
    git(repo, ["init", "--initial-branch=main"]);
    git(repo, ["config", "user.email", "t@t.t"]);
    git(repo, ["config", "user.name", "t"]);
    await fs.writeFile(path.join(repo, "README.md"), "hello\n");
    git(repo, ["add", "."]);
    git(repo, ["commit", "-m", "initial"]);
  });
  afterAll(async () => {
    await fs.rm(repo, { recursive: true, force: true });
  });

  it("user-controlled .git/hooks/pre-commit does not execute on owner commit", async () => {
    const canary = path.join(repo, ".pwned-via-hook-canary");
    const hook = path.join(repo, ".git", "hooks", "pre-commit");
    await fs.writeFile(hook, `#!/bin/sh\ntouch "${canary}"\nexit 0\n`);
    await fs.chmod(hook, 0o755);
    await fs.writeFile(path.join(repo, "README.md"), "trigger commit\n");
    try {
      const r = await gitCommit(repo, { repository: { kind: "workspace" },
        message: "trigger hook",
        author: { name: "Owner", email: "owner@example.com" },
      });
      expect(r.ok).toBe(true);

await expect(fs.access(canary)).rejects.toThrow();
    } finally {
      await fs.rm(hook, { force: true });
      await fs.rm(canary, { force: true });
      await fs.writeFile(path.join(repo, "README.md"), "hello\n");
    }
  });

  it("user-controlled core.hooksPath in .git/config fails closed", async () => {

const canary = path.join(repo, ".pwned-via-hookspath-canary");
    const hooksDir = await fs.mkdtemp(path.join(os.tmpdir(), "evil-hooks-"));
    const hook = path.join(hooksDir, "pre-commit");
    await fs.writeFile(hook, `#!/bin/sh\ntouch "${canary}"\nexit 0\n`);
    await fs.chmod(hook, 0o755);
    git(repo, ["config", "core.hooksPath", hooksDir]);
    await fs.writeFile(path.join(repo, "README.md"), "trigger commit 2\n");
    try {
      const r = await gitCommit(repo, { repository: { kind: "workspace" },
        message: "trigger hookspath",
        author: { name: "Owner", email: "owner@example.com" },
      });
      expect(r).toMatchObject({ ok: false, error: { code: "INTERNAL" } });
      await expect(fs.access(canary)).rejects.toThrow();
    } finally {
      try { git(repo, ["config", "--unset", "core.hooksPath"]); } catch { /* ok */ }
      await fs.rm(hooksDir, { recursive: true, force: true });
      await fs.rm(canary, { force: true });
      await fs.writeFile(path.join(repo, "README.md"), "hello\n");
    }
  });
});

describe("gitBranches (Phase 6.C.3)", () => {
  let repo: string;
  beforeAll(async () => {
    repo = await fs.mkdtemp(path.join(os.tmpdir(), "wsbranch-"));
    git(repo, ["init", "--initial-branch=main"]);
    git(repo, ["config", "user.email", "t@t.t"]);
    git(repo, ["config", "user.name", "t"]);
    await fs.writeFile(path.join(repo, "README.md"), "hello\n");
    git(repo, ["add", "."]);
    git(repo, ["commit", "-m", "initial"]);
    git(repo, ["branch", "feat/work"]);
    git(repo, ["branch", "fix/bug"]);
  });
  afterAll(async () => {
    await fs.rm(repo, { recursive: true, force: true });
  });

  it("lists local branches with the current one flagged", async () => {
    const r = await gitBranches(repo);
    expect(r.ok).toBe(true);
    if (!r.ok) return;
    const names = r.entries.map((e) => e.name).sort();
    expect(names).toEqual(["feat/work", "fix/bug", "main"]);
    const current = r.entries.find((e) => e.current);
    expect(current?.name).toBe("main");
  });

  it("returns NOT_A_REPO when called against a non-git dir", async () => {
    const dir = await fs.mkdtemp(path.join(os.tmpdir(), "noregit-branches-"));
    try {
      const r = await gitBranches(dir);
      expect(r.ok).toBe(false);
      if (r.ok) return;
      expect(r.error.code).toBe("NOT_A_REPO");
    } finally {
      await fs.rm(dir, { recursive: true, force: true });
    }
  });
});

describe("gitCheckout (Phase 6.C.3)", () => {
  let repo: string;
  beforeAll(async () => {
    repo = await fs.mkdtemp(path.join(os.tmpdir(), "wscheckout-"));
    git(repo, ["init", "--initial-branch=main"]);
    git(repo, ["config", "user.email", "t@t.t"]);
    git(repo, ["config", "user.name", "t"]);
    await fs.writeFile(path.join(repo, "README.md"), "hello\n");
    git(repo, ["add", "."]);
    git(repo, ["commit", "-m", "initial"]);
    git(repo, ["branch", "feat/work"]);
  });
  afterAll(async () => {
    await fs.rm(repo, { recursive: true, force: true });
  });

  it("switches to an existing branch", async () => {
    const r = await gitCheckout(repo, { branch: "feat/work" });
    expect(r.ok).toBe(true);
    const branches = await gitBranches(repo);
    if (!branches.ok) throw new Error("branch list failed");
    expect(branches.entries.find((e) => e.current)?.name).toBe("feat/work");
    
    await gitCheckout(repo, { branch: "main" });
  });

  it("creates and switches to a new branch when create:true", async () => {
    const r = await gitCheckout(repo, { branch: "feat/new", create: true });
    expect(r.ok).toBe(true);
    const branches = await gitBranches(repo);
    if (!branches.ok) throw new Error("branch list failed");
    expect(branches.entries.find((e) => e.current)?.name).toBe("feat/new");
    await gitCheckout(repo, { branch: "main" });
  });

  it("returns GIT_FAILED when the target branch does not exist (no create)", async () => {
    const r = await gitCheckout(repo, { branch: "no-such-branch" });
    expect(r.ok).toBe(false);
    if (r.ok) return;
    expect(r.error.code).toBe("GIT_FAILED");
  });

  it("rejects empty / pathologically-long branch names at the helper layer", async () => {
    const r1 = await gitCheckout(repo, { branch: "" });
    expect(r1.ok).toBe(false);
    const huge = "a".repeat(300);
    const r2 = await gitCheckout(repo, { branch: huge });
    expect(r2.ok).toBe(false);
  });

  it("rejects `-`-prefixed branch names at the helper layer (no flag-injection vector)", async () => {

const r = await gitCheckout(repo, { branch: "-deletes-everything" });
    expect(r.ok).toBe(false);
    if (r.ok) return;
    expect(r.error.code).toBe("INTERNAL");
  });
});
