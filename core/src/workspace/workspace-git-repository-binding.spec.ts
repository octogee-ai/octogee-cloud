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
      actual.spawn(command, args, {
        ...options, env: { ...options?.env, GIT_SSH_COMMAND: transport.ssh },
      })) as typeof actual.spawn,
  };
});
const proof = vi.hoisted(() => ({ verify: vi.fn() }));
vi.mock("../internal-brokers/workspace-commit-proof-broker.js", () => ({
  verifyWorkspaceCommitProofViaBroker: proof.verify,
}));
vi.mock("./binary-diversion.js", () => ({
  divertWorktreeBinaries: async () => ({ diverted: [], failures: [], failedPaths: [] }),
}));
import express from "express";
import request from "supertest";
import {
  commitAndPushWorkspace,
  isTrustedGiteaUserCheckout,
  syncCleanWorkspaceToRemote,
} from "./workspace-git.js";
import workspaceCommitRouter from "../http-candidates/workspace-commit-router.js";
import { commitLocalProjectAsset } from "./project-blob-edit.js";
import { logger } from "../http/logging.js";

function git(cwd: string, args: string[]): string {
  return execFileSync("/usr/bin/git", args, {
    cwd, encoding: "utf8", env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null" },
  }).trim();
}

let root: string;
afterEach(async () => {
  vi.unstubAllEnvs();
  if (root) await fs.rm(root, { recursive: true, force: true });
});

type Replacement = "unrelated" | "shared-seed" | "ancestor" | "descendant";

async function commitFile(repo: string, name: string, content: string, message: string) {
  await fs.writeFile(path.join(repo, name), content);
  git(repo, ["add", "."]);
  git(repo, ["commit", "-m", message]);
}

async function bareRepository(name: string): Promise<string> {
  const bare = path.join(root, `${name}.git`);
  git(root, ["init", "--bare", "--initial-branch=main", bare]);
  return bare;
}

async function seedRepository(name: string): Promise<string> {
  const seed = path.join(root, name);
  await fs.mkdir(seed);
  git(seed, ["init", "--initial-branch=main"]);
  git(seed, ["config", "user.name", "Test"]);
  git(seed, ["config", "user.email", "test@example.com"]);
  return seed;
}

function serve(remote: string) {
  return fs.writeFile(
    transport.ssh,
    `#!/bin/sh\ncase "$2" in *receive-pack*) exec /usr/bin/git-receive-pack '${remote}';; *) exec /usr/bin/git-upload-pack '${remote}';; esac\n`,
  );
}

async function boundCheckout(receiptSource: string) {
  root = await fs.mkdtemp(path.join(os.tmpdir(), "repository-binding-"));
  const previous = await bareRepository("previous");
  const seed = await seedRepository("previous-seed");
  await commitFile(seed, "README.md", "shared seed\n", "seed");
  git(seed, ["push", previous, "main"]);
  const repo = path.join(root, "customers", "alice", "projects", "orbit");
  const metadata = path.join(root, "git-metadata", "alice", "projects", "orbit.git");
  await fs.mkdir(path.dirname(repo), { recursive: true });
  git(root, ["clone", previous, repo]);
  git(repo, ["config", "user.name", "Test"]);
  git(repo, ["config", "user.email", "test@example.com"]);
  await commitFile(repo, "previous-project.md", "previous project content\n", "previous project work");
  const previousCommit = git(repo, ["rev-parse", "HEAD"]);
  git(repo, ["remote", "set-url", "origin", "git@gitea:alice/orbit.git"]);
  await fs.mkdir(path.dirname(metadata), { recursive: true });
  await fs.rename(path.join(repo, ".git"), metadata);
  await fs.writeFile(`${metadata}.octogee-trusted-v3`, `octogee-customer-git-v3\n${receiptSource}\n`);
  await fs.writeFile(path.join(repo, ".git"), `gitdir: ${metadata}\n`);
  transport.ssh = path.join(root, "ssh");
  await serve(previous);
  await fs.chmod(transport.ssh, 0o755);
  vi.stubEnv("CUSTOMERS_DIR", path.join(root, "customers"));
  return { repo, seed, previous, previousCommit };
}

async function replaceRepository(shape: Replacement, fixture: Awaited<ReturnType<typeof boundCheckout>>) {
  const replacement = await bareRepository("replacement");
  if (shape === "unrelated") {
    const seed = await seedRepository("replacement-seed");
    await commitFile(seed, "new-project.md", "new project\n", "new project");
    git(seed, ["push", replacement, "main"]);
  } else if (shape === "shared-seed") {
    await commitFile(fixture.seed, "new-project.md", "new project\n", "new project");
    git(fixture.seed, ["push", replacement, "main"]);
  } else if (shape === "ancestor") {
    git(fixture.seed, ["push", replacement, "main"]);
  } else {
    git(fixture.repo, ["push", replacement, "HEAD:refs/heads/main"]);
    const seed = path.join(root, "replacement-seed");
    git(root, ["clone", replacement, seed]);
    git(seed, ["config", "user.name", "Test"]);
    git(seed, ["config", "user.email", "test@example.com"]);
    await commitFile(seed, "new-project.md", "new project\n", "new project");
    git(seed, ["push", "origin", "main"]);
  }
  await serve(replacement);
  return { replacement, refs: git(replacement, ["for-each-ref"]) };
}

async function save(repo: string, repositoryId: number) {
  return commitAndPushWorkspace(repo, {
    message: "autosave", author: { name: "Octogee", email: "autosave@example.com" }, repository: { kind: "repository", id: repositoryId },
  });
}

describe.each(["unrelated", "shared-seed", "ancestor", "descendant"] as const)(
  "a checkout of an earlier repository with a %s replacement",
  (shape) => {
    it.each([
      ["bound to the earlier repository ID", "gitea:orbit@11", 11],
      ["with no recorded repository ID", "gitea:orbit", null],
    ] as const)("refuses to save a checkout %s into the replacement", async (_case, receipt, recorded) => {
      const fixture = await boundCheckout(receipt);
      const { replacement, refs } = await replaceRepository(shape, fixture);
      await fs.writeFile(path.join(fixture.repo, "previous-draft.md"), "unsaved previous work\n");

      expect(await save(fixture.repo, 12)).toEqual({
        ok: false, error: { code: "REPOSITORY_MISMATCH", cwd: fixture.repo, expected: 12, recorded },
      });
      expect(git(replacement, ["for-each-ref"])).toBe(refs);
      if (shape !== "descendant") {
        expect(() => git(replacement, ["cat-file", "-e", fixture.previousCommit])).toThrow();
      }
      expect(git(fixture.repo, ["rev-parse", "HEAD"])).toBe(fixture.previousCommit);
      expect(git(fixture.repo, ["status", "--porcelain"])).toBe("?? previous-draft.md");
    });

    it("refuses to fast-forward the checkout from the replacement", async () => {
      const fixture = await boundCheckout("gitea:orbit@11");
      git(fixture.repo, ["branch", "--set-upstream-to=origin/main"]);
      await replaceRepository(shape, fixture);

      expect(await syncCleanWorkspaceToRemote(fixture.repo, { repository: { kind: "repository", id: 12 } })).toEqual({
        ok: false, error: { code: "REPOSITORY_MISMATCH", cwd: fixture.repo, expected: 12, recorded: 11 },
      });
      expect(git(fixture.repo, ["rev-parse", "HEAD"])).toBe(fixture.previousCommit);
      await expect(fs.access(path.join(fixture.repo, "new-project.md"))).rejects.toThrow();
    });
  },
);

it("rebases and pushes ordinary divergence within the same repository ID", async () => {
  const fixture = await boundCheckout("gitea:orbit@11");
  await commitFile(fixture.seed, "remote-work.md", "remote work\n", "remote work");
  git(fixture.seed, ["push", fixture.previous, "main"]);

  const result = await save(fixture.repo, 11);

  expect(result).toMatchObject({ ok: true, result: { pushed: true } });
  const published = git(fixture.previous, ["ls-tree", "--name-only", "main"]).split("\n");
  expect(published).toEqual(expect.arrayContaining(["README.md", "previous-project.md", "remote-work.md"]));
});

it("trusts a canonical checkout bound to a repository ID", async () => {
  const fixture = await boundCheckout("gitea:orbit@11");

  expect(isTrustedGiteaUserCheckout(fixture.repo, "orbit")).toBe(true);
});

it.each(["gitea:orbit@0", "gitea:orbit@011", "gitea:orbit@1x", "gitea:orbit@"])(
  "treats the malformed receipt %s as untrusted",
  async (receipt) => {
    const fixture = await boundCheckout(receipt);

    expect(isTrustedGiteaUserCheckout(fixture.repo, "orbit")).toBe(false);
    expect(await save(fixture.repo, 11)).toMatchObject({ ok: false });
    expect(git(fixture.repo, ["rev-parse", "HEAD"])).toBe(fixture.previousCommit);
  },
);

describe.each(["unrelated", "shared-seed"] as const)(
  "writers of a checkout not yet prepared again after its project was recreated with a %s repository",
  (shape) => {
    const receipts = [
      ["bound to the earlier repository ID", "gitea:orbit@11", 11],
      ["with no recorded repository ID", "gitea:orbit", null],
    ] as const;

    async function staleCheckout(receipt: string) {
      const fixture = await boundCheckout(receipt);
      const { replacement, refs } = await replaceRepository(shape, fixture);
      await fs.writeFile(path.join(fixture.repo, "previous-draft.md"), "unsaved previous work\n");
      return { ...fixture, replacement, refs };
    }

    function expectNothingReachedReplacement(fixture: Awaited<ReturnType<typeof staleCheckout>>) {
      expect(git(fixture.replacement, ["for-each-ref"])).toBe(fixture.refs);
      expect(() => git(fixture.replacement, ["cat-file", "-e", fixture.previousCommit])).toThrow();
      expect(git(fixture.replacement, ["ls-tree", "-r", "--name-only", "main"])).not.toMatch(/previous-(project|draft)\.md/u);
      expect(git(fixture.repo, ["rev-parse", "HEAD"])).toBe(fixture.previousCommit);
      expect(git(fixture.repo, ["status", "--porcelain"])).toBe("?? previous-draft.md");
    }

    it.each(receipts)("the agent commit route refuses a checkout %s", async (_case, receipt, recorded) => {
      const fixture = await staleCheckout(receipt);
      git(path.join(root, "customers", "alice"), ["init", "--initial-branch=main"]);
      proof.verify.mockResolvedValue({ kind: "repository", id: 12 });
      const error = vi.spyOn(logger, "error");
      const app = express().use(express.json()).use("/internal/workspace", workspaceCommitRouter);

      const response = await request(app).post("/internal/workspace/commit")
        .send({ agentId: "octogee-alice-proj-orbit", slug: "alice", project: "orbit", message: "agent save" });

      expect(response.status).toBe(409);
      expect(response.body).toMatchObject({ code: "REPOSITORY_MISMATCH" });
      expect(error).toHaveBeenCalledWith(expect.stringContaining(`expected=12 recorded=${recorded}`));
      expectNothingReachedReplacement(fixture);
    });

    it.each(receipts)("a project asset edit refuses a checkout %s", async (_case, receipt) => {
      const fixture = await staleCheckout(receipt);
      const upload = vi.fn(async () => ({
        gcsPath: `customers/alice/projects/orbit/.objects/${"a".repeat(64)}`, sha256: "a".repeat(64), size: 5,
      }));
      const divert = vi.fn(async () => ({ diverted: [], failures: [], failedPaths: [] }));

      await expect(commitLocalProjectAsset({
        target: {
          slug: "alice", projectSlug: "orbit", provider: "gitea", org: "alice", repoName: "orbit",
          repository: { kind: "repository", id: 12 }, gcsPrefix: "customers/alice/projects/orbit",
        },
        dir: fixture.repo, name: "logo.bin", contents: Buffer.from("asset"), upload, divert,
      })).rejects.toThrow("project asset commit failed: REPOSITORY_MISMATCH");

      expect(upload).not.toHaveBeenCalled();
      expect(divert).not.toHaveBeenCalled();
      await expect(fs.access(path.join(fixture.repo, "logo.bin"))).rejects.toThrow();
      expectNothingReachedReplacement(fixture);
    });
  },
);
