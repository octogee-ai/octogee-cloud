import { execFileSync } from "node:child_process";
import * as fs from "node:fs";
import * as path from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const paths = vi.hoisted(() => ({ root: `/tmp/octogee-project-repository-binding-${process.pid}-${Date.now()}` }));
const log = vi.hoisted(() => vi.fn());
vi.mock("../lib/config.js", () => ({
  log, dlog: vi.fn(), OPENCLAW_DIR: paths.root,
  CUSTOMERS_DIR: `${paths.root}/customers`, CUSTOMER_KEYS_DIR: `${paths.root}/keys`,
  AGENTS_DIR: `${paths.root}/agents`, GIT_API_URL: "http://gitea.test", GIT_SSH_HOST: "gitea",
}));
vi.mock("../lib/gitea-admin-broker-client.js", () => ({ brokeredGitHost: { repoExists: vi.fn(async () => true) } }));
const { cloneProjectRepo, externalizeUserGitDir, projectCheckoutMatchesSource } = await import("../lib/git.js");

const slug = "alice", project = "demo";
const dir = `${paths.root}/customers/${slug}/projects/${project}`;
const metadata = `${paths.root}/git-metadata/${slug}/projects/${project}.git`;
const receipt = `${metadata}.octogee-trusted-v3`;

function git(cwd: string, args: string[]): string {
  return execFileSync("git", args, { cwd, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"],
    env: { ...process.env, GIT_OPTIONAL_LOCKS: "0", GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1" },
  }).trim();
}

function commitFile(repo: string, name: string, content: string): void {
  fs.writeFileSync(path.join(repo, name), content);
  git(repo, ["add", "."]);
  git(repo, ["commit", "-m", name]);
}

function seedRepository(name: string): string {
  const seed = path.join(paths.root, name);
  fs.mkdirSync(seed, { recursive: true });
  git(seed, ["init", "-b", "main"]);
  git(seed, ["config", "user.name", "Test"]);
  git(seed, ["config", "user.email", "test@octogee.test"]);
  return seed;
}

function bareRepository(name: string): string {
  const bare = path.join(paths.root, `${name}.git`);
  fs.mkdirSync(bare, { recursive: true });
  git(bare, ["init", "--bare", "-b", "main"]);
  return bare;
}

let seed: string, previous: string;
beforeEach(() => {
  log.mockClear();
  vi.stubEnv("GATEWAY_EDGE_INTERNAL_URL", "");
  fs.rmSync(paths.root, { recursive: true, force: true });
  previous = bareRepository("previous");
  seed = seedRepository("seed");
  commitFile(seed, "README.md", "shared seed\n");
  git(seed, ["push", previous, "main"]);
  fs.mkdirSync(path.dirname(metadata), { recursive: true });
  fs.mkdirSync(path.dirname(dir), { recursive: true });
  git(paths.root, ["clone", "--separate-git-dir", metadata, previous, dir]);
  git(dir, ["config", "user.name", "Test"]);
  git(dir, ["config", "user.email", "test@octogee.test"]);
  commitFile(dir, "previous-project.md", "previous project content\n");
  fs.writeFileSync(path.join(dir, "previous-draft.md"), "unsaved previous work\n");
  git(dir, ["remote", "set-url", "origin", `git@gitea:${slug}/${project}.git`]);
  fs.writeFileSync(path.join(dir, ".git"), `gitdir: ${metadata}\n`);
  fs.mkdirSync(`${paths.root}/keys/${slug}`, { recursive: true });
  fs.writeFileSync(`${paths.root}/keys/${slug}/id_ed25519`, "isolated test key; no SSH execution");
});
afterEach(() => { vi.unstubAllEnvs(); fs.rmSync(paths.root, { recursive: true, force: true }); });

type Replacement = "unrelated" | "shared-seed" | "ancestor" | "descendant";

function replaceRepository(shape: Replacement): string {
  const replacement = bareRepository("replacement");
  if (shape === "unrelated") {
    const fresh = seedRepository("replacement-seed");
    commitFile(fresh, "new-project.md", "new project\n");
    git(fresh, ["push", replacement, "main"]);
  } else if (shape === "shared-seed") {
    commitFile(seed, "new-project.md", "new project\n");
    git(seed, ["push", replacement, "main"]);
  } else if (shape === "ancestor") {
    git(seed, ["push", replacement, "main"]);
  } else {
    git(dir, ["push", replacement, "HEAD:refs/heads/main"]);
    const fresh = path.join(paths.root, "replacement-seed");
    git(paths.root, ["clone", replacement, fresh]);
    git(fresh, ["config", "user.name", "Test"]);
    git(fresh, ["config", "user.email", "test@octogee.test"]);
    commitFile(fresh, "new-project.md", "new project\n");
    git(fresh, ["push", "origin", "main"]);
  }
  return replacement;
}

function prepare(remote: string, giteaRepoId: number) {
  return cloneProjectRepo(slug, project, project, {
    giteaRepoId,
    gitExec: (cwd, args) => {
      const localArgs = args[0] === "clone" ? ["clone", remote, ...args.slice(2)] : args;
      try { return git(cwd, localArgs); } catch { return null; }
    },
    prepareRepository: (worktree, _slug, deps) => {
      externalizeUserGitDir(worktree, { ...deps,
        fetchCanonical: (_dest, gitDir) => { git(gitDir, ["fetch", remote, "+refs/heads/*:refs/remotes/origin/*"]); },
      });
    },
  });
}

function setAsideCheckouts(): string[] {
  const root = path.join(paths.root, "git-worktree-quarantine", slug);
  return fs.existsSync(root) ? fs.readdirSync(root).map(name => path.join(root, name)) : [];
}

describe.each(["unrelated", "shared-seed", "ancestor", "descendant"] as const)("a %s replacement repository", shape => {
  it.each([
    ["bound to the earlier repository ID", "gitea:demo@11"],
    ["with no recorded repository ID", "gitea:demo"],
  ])("sets aside a checkout %s and prepares a fresh checkout of the replacement", async (_case, source) => {
    fs.writeFileSync(receipt, `octogee-customer-git-v3\n${source}\n`);
    const replacement = replaceRepository(shape);
    const refs = git(replacement, ["for-each-ref"]);

    await expect(prepare(replacement, 12)).resolves.toBe(true);

    expect(git(replacement, ["for-each-ref"])).toBe(refs);
    expect(git(dir, ["rev-parse", "HEAD"])).toBe(git(replacement, ["rev-parse", "main"]));
    expect(fs.existsSync(path.join(dir, "previous-draft.md"))).toBe(false);
    if (shape !== "descendant") expect(fs.existsSync(path.join(dir, "previous-project.md"))).toBe(false);
    expect(git(dir, ["status", "--porcelain"])).toBe("");
    expect(fs.readFileSync(receipt, "utf8")).toBe("octogee-customer-git-v3\ngitea:demo@12\n");
    expect(projectCheckoutMatchesSource(slug, project, project, null, 12)).toBe(true);
    const [setAside, ...others] = setAsideCheckouts();
    expect(others).toEqual([]);
    expect(fs.readFileSync(path.join(setAside, "previous-draft.md"), "utf8")).toBe("unsaved previous work\n");
    expect(log).toHaveBeenCalledWith(expect.stringContaining(
      `PROJECT_REPOSITORY_REPLACED ${slug}/${project}: checkout belongs to repository ${source === "gitea:demo" ? "unrecorded" : "11"}, project repository is 12`,
    ));
  });
});

it("keeps the checkout and its local work when the repository ID matches", async () => {
  fs.writeFileSync(receipt, "octogee-customer-git-v3\ngitea:demo@12\n");
  const head = git(dir, ["rev-parse", "HEAD"]);

  await expect(prepare(previous, 12)).resolves.toBe(true);

  expect(git(dir, ["rev-parse", "HEAD"])).toBe(head);
  expect(fs.readFileSync(path.join(dir, "previous-draft.md"), "utf8")).toBe("unsaved previous work\n");
  expect(setAsideCheckouts()).toEqual([]);
  expect(log).not.toHaveBeenCalledWith(expect.stringContaining("PROJECT_REPOSITORY_REPLACED"));
});

it("keeps an unbound checkout for a project with no recorded repository ID", async () => {
  fs.writeFileSync(receipt, "octogee-customer-git-v3\ngitea:demo\n");

  expect(projectCheckoutMatchesSource(slug, project, project, null, null)).toBe(true);
  expect(projectCheckoutMatchesSource(slug, project, project, null, 12)).toBe(false);
});

describe.each(["unrelated", "shared-seed"] as const)("a checkout whose Git metadata is missing, with a %s replacement", shape => {
  it("sets the worktree aside and prepares a fresh checkout instead of binding it to the project repository", async () => {
    fs.writeFileSync(receipt, "octogee-customer-git-v3\ngitea:demo@12\n");
    const replacement = replaceRepository(shape);
    const refs = git(replacement, ["for-each-ref"]);
    fs.rmSync(metadata, { recursive: true, force: true });

    await expect(prepare(replacement, 12)).resolves.toBe(true);

    expect(git(replacement, ["for-each-ref"])).toBe(refs);
    expect(git(dir, ["rev-parse", "HEAD"])).toBe(git(replacement, ["rev-parse", "main"]));
    expect(fs.existsSync(path.join(dir, "previous-project.md"))).toBe(false);
    expect(fs.existsSync(path.join(dir, "previous-draft.md"))).toBe(false);
    expect(git(dir, ["status", "--porcelain"])).toBe("");
    expect(fs.readFileSync(receipt, "utf8")).toBe("octogee-customer-git-v3\ngitea:demo@12\n");
    const [setAside, ...others] = setAsideCheckouts();
    expect(others).toEqual([]);
    expect(fs.readFileSync(path.join(setAside, "previous-draft.md"), "utf8")).toBe("unsaved previous work\n");
    expect(log).toHaveBeenCalledWith(expect.stringContaining(
      `PROJECT_REPOSITORY_REPLACED ${slug}/${project}: checkout metadata is missing, project repository is 12`,
    ));
  });
});
