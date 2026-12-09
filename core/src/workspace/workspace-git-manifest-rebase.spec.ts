import { execFileSync } from "node:child_process";
import { promises as fs } from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";

const transport = vi.hoisted(() => ({ remote: "", remoteUrl: "" }));
vi.mock("node:child_process", async (importOriginal) => {
  const actual = await importOriginal<typeof import("node:child_process")>();
  return {
    ...actual,
    spawn: ((command: string, args: string[], options: Parameters<typeof actual.spawn>[2]) => {
      if (command !== "/usr/bin/git" || !transport.remote || !transport.remoteUrl) {
        return actual.spawn(command, args, options);
      }
      const mapped = [
        "-c", `url.${transport.remote}.insteadOf=${transport.remoteUrl}`,
        ...args.map((arg) => arg === "protocol.file.allow=never" ? "protocol.file.allow=always" : arg),
      ];
      return actual.spawn(command, mapped, options);
    }) as typeof actual.spawn,
  };
});
import { commitAndPushWorkspace, gitPreparePush } from "./workspace-git.js";

function git(cwd: string, args: string[]): string {
  return execFileSync("/usr/bin/git", args, {
    cwd, encoding: "utf8", env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null" },
  }).trim();
}

const sha = "a".repeat(64);
function manifest(uploadedAt: string) {
  return { "avatar.png": {
    type: "blob", gcsPath: `customers/alice/projects/orbit/.objects/${sha}`,
    sha256: sha, size: 7384, mimeType: "image/png", uploadedAt,
  } };
}
const remoteManifest = manifest("2026-10-12T20:07:21.744Z");
const localManifest = manifest("2026-10-12T23:01:51.876Z");
let root: string;
afterEach(async () => {
  vi.unstubAllEnvs();
  if (root) await fs.rm(root, { recursive: true, force: true });
});

async function fixture(local: unknown, extraConflict = false, localContext = true) {
  root = await fs.mkdtemp(path.join(os.tmpdir(), "manifest-rebase-"));
  const remote = path.join(root, "remote.git");
  const seed = path.join(root, "seed");
  const repo = path.join(root, "customers", "alice", "projects", "orbit");
  const metadata = path.join(root, "git-metadata", "alice", "projects", "orbit.git");
  await fs.mkdir(seed);
  git(root, ["init", "--bare", "--initial-branch=main", remote]);
  git(seed, ["init", "--initial-branch=main"]);
  git(seed, ["config", "user.name", "Test"]);
  git(seed, ["config", "user.email", "test@example.com"]);
  await fs.writeFile(path.join(seed, "README.md"), "base\n");
  git(seed, ["add", "."]);
  git(seed, ["commit", "-m", "base"]);
  git(seed, ["remote", "add", "origin", remote]);
  git(seed, ["push", "-u", "origin", "main"]);
  await fs.mkdir(path.dirname(repo), { recursive: true });
  git(root, ["clone", remote, repo]);
  git(repo, ["config", "user.name", "Test"]);
  git(repo, ["config", "user.email", "test@example.com"]);
  await fs.mkdir(path.join(seed, ".files"));
  await fs.mkdir(path.join(repo, ".files"));
  await fs.writeFile(path.join(seed, ".files/manifest.json"), JSON.stringify(remoteManifest));
  await fs.writeFile(path.join(repo, ".files/manifest.json"), JSON.stringify(local));
  if (localContext) await fs.writeFile(path.join(repo, "local-context.md"), "retained local context\n");
  if (extraConflict) {
    await fs.writeFile(path.join(seed, "README.md"), "remote authored content\n");
    await fs.writeFile(path.join(repo, "README.md"), "local authored content\n");
  }
  git(seed, ["add", "."]);
  git(seed, ["commit", "-m", "published asset"]);
  await fs.writeFile(path.join(seed, "remote-proof.md"), "remote proof\n");
  git(seed, ["add", "."]);
  git(seed, ["commit", "-m", "remote proof"]);
  git(seed, ["push", "origin", "main"]);
  git(repo, ["add", "."]);
  git(repo, ["commit", "-m", "local duplicate upload"]);
  const localHead = git(repo, ["rev-parse", "HEAD"]);
  const remoteHead = git(remote, ["rev-parse", "main"]);
  const giteaOrigin = "http://gitea-http.octogee.svc.cluster.local:3000";
  const giteaUrl = `${giteaOrigin}/alice/orbit.git`;
  git(repo, ["remote", "set-url", "origin", giteaUrl]);
  await fs.mkdir(path.dirname(metadata), { recursive: true });
  await fs.rename(path.join(repo, ".git"), metadata);
  await fs.writeFile(`${metadata}.octogee-trusted-v3`, "octogee-customer-git-v3\ngitea:orbit\n");
  await fs.writeFile(path.join(repo, ".git"), `gitdir: ${metadata}\n`);
  transport.remote = remote;
  transport.remoteUrl = giteaUrl;
  vi.stubEnv("GITEA_URL", giteaOrigin);
  vi.stubEnv("CUSTOMERS_DIR", path.join(root, "customers"));
  return { repo, remote, localHead, remoteHead };
}

async function save(repo: string) {
  return commitAndPushWorkspace(repo, { repository: { kind: "unrecorded-project" },
    message: "autosave", author: { name: "Octogee", email: "autosave@example.com" },
  });
}

it.each(["main", "draft"])("refuses to prepare the project branch %s against an unrelated Git history", async (branch) => {
  const { repo, localHead } = await fixture(localManifest);
  const replacement = path.join(root, "replacement.git");
  const seed = path.join(root, "replacement-seed");
  await fs.mkdir(seed);
  git(root, ["init", "--bare", "--initial-branch=main", replacement]);
  git(seed, ["init", "--initial-branch=main"]);
  git(seed, ["config", "user.name", "Test"]);
  git(seed, ["config", "user.email", "test@example.com"]);
  await fs.writeFile(path.join(seed, "new-project.txt"), "new project\n");
  git(seed, ["add", "."]);
  git(seed, ["commit", "-m", "new project"]);
  git(seed, ["push", replacement, "main"]);
  const newHead = git(replacement, ["rev-parse", "main"]);
  await fs.writeFile(transport.ssh, `#!/bin/sh\nexec /usr/bin/git-upload-pack '${replacement}'\n`);

  if (branch === "draft") git(repo, ["switch", "-c", branch]);
  const decision = await gitPreparePush(repo, { repository: { kind: "unrecorded-project" }, author: { name: "Test", email: "test@example.com" } });
  expect(decision).toEqual({
    ok: false, error: { code: "INTERNAL", message: "project checkout and remote branch have no shared Git history" },
  });
  expect(git(repo, ["rev-parse", "HEAD"])).toBe(localHead);
  expect(git(replacement, ["rev-parse", "main"])).toBe(newHead);
});

it("allows a new project branch when its history still belongs to the remote project", async () => {
  const { repo, remote, localHead, remoteHead } = await fixture(localManifest);
  git(repo, ["switch", "-c", "draft"]);

  expect(await gitPreparePush(repo, { repository: { kind: "unrecorded-project" }, author: { name: "Test", email: "test@example.com" } })).toEqual({
    ok: true, target: { branch: "draft", setUpstream: false },
  });
  expect(git(repo, ["rev-parse", "HEAD"])).toBe(localHead);
  expect(git(remote, ["rev-parse", "main"])).toBe(remoteHead);
});

it("allows a new project branch when the remote repository has no history yet", async () => {
  const { repo, localHead } = await fixture(localManifest);
  const empty = path.join(root, "empty.git");
  git(root, ["init", "--bare", "--initial-branch=main", empty]);
  await fs.writeFile(transport.ssh, `#!/bin/sh\nexec /usr/bin/git-upload-pack '${empty}'\n`);
  git(repo, ["switch", "-c", "draft"]);

  expect(await gitPreparePush(repo, { repository: { kind: "unrecorded-project" }, author: { name: "Test", email: "test@example.com" } })).toEqual({
    ok: true, target: { branch: "draft", setUpstream: false },
  });
  expect(git(repo, ["rev-parse", "HEAD"])).toBe(localHead);
});

describe("immutable asset upload timestamp rebase", () => {
  it("keeps the published timestamp and both sides' nonconflicting context", async () => {
    const { repo, remote, localHead } = await fixture(localManifest);
    const saved = await save(repo);
    expect(saved).toEqual({
      ok: true, result: { committed: false, pushed: true, nothingToCommit: true, commit: git(remote, ["rev-parse", "main"]) },
    });
    expect(JSON.parse(git(remote, ["show", "main:.files/manifest.json"]))).toEqual(remoteManifest);
    expect(git(remote, ["show", "main:local-context.md"])).toBe("retained local context");
    expect(git(remote, ["show", "main:remote-proof.md"])).toBe("remote proof");
    expect(git(repo, ["cat-file", "-t", localHead])).toBe("commit");
    expect(git(repo, ["status", "--porcelain"])).toBe("");
  });

  it("skips only the redundant replay when the manifest is the entire local change", async () => {
    const { repo, remote, localHead, remoteHead } = await fixture(localManifest, false, false);
    expect(await save(repo)).toEqual({
      ok: true, result: { committed: false, pushed: true, nothingToCommit: true, commit: remoteHead },
    });
    expect(git(repo, ["rev-parse", "HEAD"])).toBe(remoteHead);
    expect(git(remote, ["rev-parse", "main"])).toBe(remoteHead);
    expect(JSON.parse(git(remote, ["show", "main:.files/manifest.json"]))).toEqual(remoteManifest);
    expect(git(repo, ["cat-file", "-t", localHead])).toBe("commit");
    expect(git(repo, ["status", "--porcelain"])).toBe("");
  });

  it.each([
    ["changed asset identity", { "avatar.png": { ...localManifest["avatar.png"], size: 7385 } }, false],
    ["invalid timestamp", manifest("not-a-timestamp"), false],
    ["unknown schema field", { "avatar.png": { ...localManifest["avatar.png"], future: true } }, false],
    ["authored content conflict", localManifest, true],
  ])("aborts and retains local work for %s", async (_name, local, conflict) => {
    const { repo, remote, localHead, remoteHead } = await fixture(local, conflict);
    expect(await save(repo)).toMatchObject({ ok: true, result: { pushed: false, pushError: "git failed (status 1)" } });
    expect(git(repo, ["rev-parse", "HEAD"])).toBe(localHead);
    expect(git(remote, ["rev-parse", "main"])).toBe(remoteHead);
    expect(JSON.parse(await fs.readFile(path.join(repo, ".files/manifest.json"), "utf8"))).toEqual(local);
    expect(await fs.readFile(path.join(repo, "local-context.md"), "utf8")).toBe("retained local context\n");
    expect(git(repo, ["status", "--porcelain"])).toBe("");
  });
});

describe("private GitHub working branch checkpoints", () => {
  it("keeps generated files out of the managed checkpoint while saving authored changes", async () => {
    root = await fs.mkdtemp(path.join(os.tmpdir(), "github-checkpoint-"));
    const id = "1".repeat(32);
    const branch = `octogee-${id}`;
    const remoteName = `github_checkpoint_${id}`;
    const remote = path.join(root, "checkpoint.git");
    const users = path.join(root, "customers");
    const repo = path.join(users, "alice", "projects", "orbit");
    const metadata = path.join(root, "git-metadata", "alice", "projects", "orbit.git");
    await fs.mkdir(repo, { recursive: true });
    git(root, ["init", "--bare", `--initial-branch=${branch}`, remote]);
    git(repo, ["init", `--initial-branch=${branch}`]);
    git(repo, ["config", "user.name", "Test"]);
    git(repo, ["config", "user.email", "tester@example.com"]);
    await fs.writeFile(path.join(repo, "README.md"), "base\n");
    git(repo, ["add", "README.md"]);
    git(repo, ["commit", "-m", "base"]);
    git(repo, ["remote", "add", "origin", remote]);
    git(repo, ["push", "-u", "origin", branch]);
    const base = git(repo, ["rev-parse", "HEAD"]);
    const giteaOrigin = "http://gitea-http.octogee.svc.cluster.local:3000";
    const giteaUrl = `${giteaOrigin}/alice/${remoteName}.git`;
    git(repo, ["remote", "set-url", "origin", giteaUrl]);
    await fs.mkdir(path.dirname(metadata), { recursive: true });
    await fs.rename(path.join(repo, ".git"), metadata);
    await fs.writeFile(`${metadata}.octogee-trusted-v3`, `octogee-customer-git-v3\ngitea:${remoteName}\n`);
    await fs.writeFile(path.join(repo, ".git"), `gitdir: ${metadata}\n`);
    transport.remote = remote;
    transport.remoteUrl = giteaUrl;
    vi.stubEnv("CUSTOMERS_DIR", users);
    vi.stubEnv("GITEA_URL", giteaOrigin);
    await fs.mkdir(path.join(repo, ".files"));
    await fs.writeFile(path.join(repo, ".files/manifest.json"), "{}\n");
    await fs.mkdir(path.join(repo, ".octogee"));
    await fs.writeFile(path.join(repo, ".octogee/avatar.svg"), "<svg/>\n");
    git(repo, ["add", ".files/manifest.json", ".octogee/avatar.svg"]);

    expect(await save(repo)).toMatchObject({ ok: true, result: { committed: false, pushed: true } });
    expect(git(remote, ["rev-parse", branch])).toBe(base);

    await fs.writeFile(path.join(repo, "README.md"), "intentional edit\n");
    expect(await save(repo)).toMatchObject({ ok: true, result: { committed: true, pushed: true } });
    git(root, ["clone", remote, "restored"]);
    expect(git(path.join(root, "restored"), ["branch", "--show-current"])).toBe(branch);
    expect(await fs.readFile(path.join(root, "restored", "README.md"), "utf8")).toBe("intentional edit\n");
    await expect(fs.access(path.join(root, "restored", ".files/manifest.json"))).rejects.toThrow();
    await expect(fs.access(path.join(root, "restored", ".octogee/avatar.svg"))).rejects.toThrow();
    expect(await fs.readFile(path.join(repo, ".octogee/avatar.svg"), "utf8")).toBe("<svg/>\n");
    expect(git(remote, ["for-each-ref", "--format=%(refname)"])).toBe(`refs/heads/${branch}`);
  });
});
