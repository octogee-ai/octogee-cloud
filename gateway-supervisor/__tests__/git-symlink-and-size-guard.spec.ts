import { execFileSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const paths = vi.hoisted(() => ({ root: `/tmp/octogee-git-symlink-guard-${process.pid}` }));
const repoExists = vi.hoisted(() => vi.fn(async () => true));

vi.mock("../lib/config.js", () => ({
  log: vi.fn(),
  dlog: vi.fn(),
  GIT_API_URL: "https://gitea.test/api/v1",
  GIT_SSH_HOST: "gitea.test",
  OPENCLAW_DIR: paths.root,
  CUSTOMERS_DIR: `${paths.root}/customers`,
  CUSTOMER_KEYS_DIR: `${paths.root}/keys`,
  AGENTS_DIR: `${paths.root}/agents`,
}));

vi.mock("../lib/gitea-admin-broker-client.js", () => ({
  brokeredGitHost: {
    repoExists,
    ensureRepo: vi.fn(async () => undefined),
  },
}));

const {
  cloneProjectRepo,
  cloneWorkspaceRepo,
  externalizeUserGitDir,
  gitExec,
  measureDirectoryBytesWithinLimit,
  setRepoSshCommand,
  workspaceRepoMaxBytes,
} = await import("../lib/git.js");

function gitIn(cwd: string, args: string[]): string {
  return execFileSync("/usr/bin/git", args, {
    cwd,
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"],
    env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null" },
  }).trim();
}

describe("git symlink hardening and workspace repo size guard", () => {
  let prevMaxBytes: string | undefined;

  beforeEach(() => {
    prevMaxBytes = process.env.OCTOGEE_WORKSPACE_REPO_MAX_BYTES;
    fs.rmSync(paths.root, { recursive: true, force: true });
    fs.mkdirSync(path.join(paths.root, "customers"), { recursive: true });
    fs.mkdirSync(path.join(paths.root, "keys", "alice"), { recursive: true });
    fs.writeFileSync(path.join(paths.root, "keys", "alice", "id_ed25519"), "dummy-key\n");
    repoExists.mockResolvedValue(true);
  });

  afterEach(() => {
    if (prevMaxBytes === undefined) delete process.env.OCTOGEE_WORKSPACE_REPO_MAX_BYTES;
    else process.env.OCTOGEE_WORKSPACE_REPO_MAX_BYTES = prevMaxBytes;
    fs.rmSync(paths.root, { recursive: true, force: true });
  });

  it("writes core.symlinks = false in canonical Git config and materializes git symlinks as plain text", () => {
    const origin = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-symlink-origin-"));
    const bareOrigin = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-symlink-bare-"));
    fs.rmSync(bareOrigin, { recursive: true, force: true });
    try {
      gitIn(origin, ["init", "-b", "main"]);
      gitIn(origin, ["config", "user.email", "test@octogee.test"]);
      gitIn(origin, ["config", "user.name", "Test"]);
      fs.symlinkSync("/etc/passwd", path.join(origin, "escape-link"));
      gitIn(origin, ["add", "escape-link"]);
      gitIn(origin, ["commit", "-m", "commit symlink"]);
      gitIn(origin, ["clone", "--bare", origin, bareOrigin]);

      const userRepo = path.join(paths.root, "customers", "alice");
      fs.mkdirSync(userRepo, { recursive: true });
      setRepoSshCommand(userRepo, "alice", {
        fetchCanonical: (_repoDir, gitDir) => {
          execFileSync(
            "/usr/bin/git",
            ["--git-dir", gitDir, "fetch", bareOrigin, "+refs/heads/*:refs/remotes/origin/*"],
            { cwd: os.tmpdir(), env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null" } },
          );
        },
      });
      const configText = fs.readFileSync(
        path.join(paths.root, "git-metadata", "alice", "workspace.git", "config"),
        "utf8",
      );
      expect(configText).toContain("symlinks = false");

      expect(gitExec(userRepo, ["checkout", "--", "."])).not.toBeNull();
      const checkedOut = path.join(userRepo, "escape-link");
      const fd = fs.openSync(checkedOut, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW);
      try {
        expect(fs.fstatSync(fd).isFile()).toBe(true);
        expect(fs.readFileSync(fd, "utf8")).toBe("/etc/passwd");
      } finally {
        fs.closeSync(fd);
      }
    } finally {
      fs.rmSync(origin, { recursive: true, force: true });
      fs.rmSync(bareOrigin, { recursive: true, force: true });
    }
  });

  it("refuses symlinked customerDir and symlinked projects dir before clone or externalize", async () => {
    const outside = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-symlink-outside-"));
    try {
      const linkedCustomer = path.join(paths.root, "customers", "alice");
      fs.symlinkSync(outside, linkedCustomer);

      expect(() => externalizeUserGitDir(linkedCustomer, { fetchCanonical: () => {} }))
        .toThrow(/symlink|directory/i);
      await expect(cloneWorkspaceRepo("alice")).rejects.toThrow(/symlink|directory/i);

      fs.unlinkSync(linkedCustomer);
      fs.mkdirSync(linkedCustomer, { recursive: true });
      fs.symlinkSync(outside, path.join(linkedCustomer, "projects"));

      await expect(cloneProjectRepo("alice", "site", "site")).rejects.toThrow(/symlink|directory/i);
    } finally {
      fs.rmSync(outside, { recursive: true, force: true });
    }
  });

  it("enforces configurable OCTOGEE_WORKSPACE_REPO_MAX_BYTES and rejects oversized project clones", async () => {
    process.env.OCTOGEE_WORKSPACE_REPO_MAX_BYTES = "4096";
    expect(workspaceRepoMaxBytes()).toBe(4096);

    const sampleDir = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-size-sample-"));
    try {
      fs.writeFileSync(path.join(sampleDir, "small.bin"), Buffer.alloc(1024, 1));
      expect(measureDirectoryBytesWithinLimit(sampleDir, 4096).exceeded).toBe(false);
      fs.writeFileSync(path.join(sampleDir, "large.bin"), Buffer.alloc(4096, 2));
      expect(measureDirectoryBytesWithinLimit(sampleDir, 4096).exceeded).toBe(true);
    } finally {
      fs.rmSync(sampleDir, { recursive: true, force: true });
    }

    const fakeRunGit = vi.fn((_cwd: string, argv: string[]) => {
      if (argv[0] === "clone") {
        const target = argv[2]!;
        fs.mkdirSync(path.join(target, ".git"), { recursive: true });
        fs.writeFileSync(path.join(target, "oversized.bin"), Buffer.alloc(8192, 7));
        return "";
      }
      return "";
    });

    const dest = path.join(paths.root, "customers", "alice", "projects", "heavy");
    const cloned = await cloneProjectRepo("alice", "heavy", "heavy", {
      gitExec: fakeRunGit,
      prepareRepository: vi.fn(),
    });

    expect(cloned).toBe(false);
    expect(fs.existsSync(dest)).toBe(false);
  });
});
