import { execFileSync } from "node:child_process";
import { promises as fs } from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";

const transport = vi.hoisted(() => ({ ssh: "" }));
vi.mock("node:child_process", async (importOriginal) => {
  const actual = await importOriginal<typeof import("node:child_process")>();
  return {
    ...actual,
    spawn: ((command: string, args: string[], options: Parameters<typeof actual.spawn>[2]) =>
      actual.spawn(command, args, { ...options, env: { ...options?.env, GIT_SSH_COMMAND: transport.ssh } })) as typeof actual.spawn,
  };
});
import { logger } from "@octogee/core/http/logging";
import { resolveProjectDir, resolveUserDir, syncCleanWorkspaceToRemote } from "@octogee/core/workspace/workspace-git";
import { syncSavedGiteaCheckout } from "../routes/workspace/save.js";

function git(cwd: string, args: string[]): string {
  return execFileSync("/usr/bin/git", args, { cwd, encoding: "utf8", env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null" } }).trim();
}

let root: string;
afterEach(async () => {
  vi.restoreAllMocks();
  await fs.rm(root, { recursive: true, force: true });
});

async function commitFile(repo: string, name: string, content: string) {
  await fs.writeFile(path.join(repo, name), content);
  git(repo, ["add", "."]);
  git(repo, ["-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", name]);
}

type Shape = "unrelated" | "shared-seed" | "shared-seed with no local commits";

async function staleCheckout(shape: Shape, receipt: string) {
  root = await fs.mkdtemp(path.join(os.tmpdir(), "save-repository-binding-"));
  const previous = path.join(root, "previous.git");
  const replacement = path.join(root, "replacement.git");
  git(root, ["init", "--bare", "--initial-branch=main", previous]);
  git(root, ["init", "--bare", "--initial-branch=main", replacement]);
  const seed = path.join(root, "seed");
  await fs.mkdir(seed);
  git(seed, ["init", "--initial-branch=main"]);
  await commitFile(seed, "README.md", "shared seed\n");
  git(seed, ["push", previous, "main"]);
  const repo = path.join(root, "customers", "alice", "projects", "orbit");
  const metadata = path.join(root, "git-metadata", "alice", "projects", "orbit.git");
  await fs.mkdir(path.dirname(repo), { recursive: true });
  git(root, ["clone", previous, repo]);
  if (shape !== "shared-seed with no local commits") await commitFile(repo, "previous-project.md", "previous project content\n");
  const previousCommit = git(repo, ["rev-parse", "HEAD"]);
  if (shape !== "unrelated") {
    await commitFile(seed, "new-project.md", "new project\n");
    git(seed, ["push", replacement, "main"]);
  } else {
    const fresh = path.join(root, "fresh");
    await fs.mkdir(fresh);
    git(fresh, ["init", "--initial-branch=main"]);
    await commitFile(fresh, "new-project.md", "new project\n");
    git(fresh, ["push", replacement, "main"]);
  }
  git(repo, ["remote", "set-url", "origin", "git@gitea:alice/orbit.git"]);
  await fs.mkdir(path.dirname(metadata), { recursive: true });
  await fs.rename(path.join(repo, ".git"), metadata);
  await fs.writeFile(`${metadata}.octogee-trusted-v3`, `octogee-customer-git-v3\n${receipt}\n`);
  await fs.writeFile(path.join(repo, ".git"), `gitdir: ${metadata}\n`);
  transport.ssh = path.join(root, "ssh");
  await fs.writeFile(transport.ssh, `#!/bin/sh\ncase "$2" in *receive-pack*) exec /usr/bin/git-receive-pack '${replacement}';; *) exec /usr/bin/git-upload-pack '${replacement}';; esac\n`);
  await fs.chmod(transport.ssh, 0o755);
  vi.stubEnv("CUSTOMERS_DIR", path.join(root, "customers"));
  return { repo, replacement, previousCommit, refs: git(replacement, ["for-each-ref"]) };
}

describe.each(["unrelated", "shared-seed", "shared-seed with no local commits"] as const)("a Canvas save after the project was recreated with a %s repository", (shape) => {
  it.each([
    ["bound to the earlier repository ID", "gitea:orbit@11", 11],
    ["with no recorded repository ID", "gitea:orbit", null],
  ] as const)("refuses to sync the checkout %s and keeps its local work", async (_case, receipt, recorded) => {
    const fixture = await staleCheckout(shape, receipt);
    const error = vi.spyOn(logger, "error");
    const syncClean = vi.fn(syncCleanWorkspaceToRemote);

    await expect(syncSavedGiteaCheckout(
      {
        slug: "alice", projectSlug: "orbit", provider: "gitea", org: "alice", repoName: "orbit",
        repository: { kind: "repository", id: 12 }, gcsPrefix: "customers/alice/projects/orbit",
      },
      { usersRoot: path.join(root, "customers"), resolveUserDir, resolveProjectDir, syncCleanWorkspaceToRemote: syncClean },
    )).resolves.toBe("sync-failed");

    await expect(syncClean.mock.results[0]?.value).resolves.toEqual({
      ok: false, error: { code: "REPOSITORY_MISMATCH", cwd: fixture.repo, expected: 12, recorded },
    });
    expect(error).toHaveBeenCalledWith(expect.stringContaining(`code=REPOSITORY_MISMATCH expected=12 recorded=${recorded}`));
    expect(git(fixture.replacement, ["for-each-ref"])).toBe(fixture.refs);
    if (shape !== "shared-seed with no local commits") {
      expect(() => git(fixture.replacement, ["cat-file", "-e", fixture.previousCommit])).toThrow();
    }
    expect(git(fixture.repo, ["rev-parse", "HEAD"])).toBe(fixture.previousCommit);
    expect(git(fixture.repo, ["status", "--porcelain"])).toBe("");
    await expect(fs.access(path.join(fixture.repo, "new-project.md"))).rejects.toThrow();
  });
});
