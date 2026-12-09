import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { execFileSync } from "node:child_process";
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
    },
    ensureGiteaHttpToken: mockIssueHttpToken,
  };
});

const {
  cloneProjectRepo,
  giteaHttpCredentialEnv,
  giteaHttpRemoteUrl,
  gitExec,
  setRepoSshCommand,
} = await import("../lib/git.js");

afterAll(() => fs.rmSync(paths.root, { recursive: true, force: true }));

beforeEach(() => {
  logged.lines.length = 0;
  mockIssueHttpToken.mockClear();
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
});
