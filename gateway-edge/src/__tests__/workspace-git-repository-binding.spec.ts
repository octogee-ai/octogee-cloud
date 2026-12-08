import { execFileSync } from "node:child_process";
import { promises as fs } from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import express from "express";
import request from "supertest";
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
import { createWorkspaceGitRouter } from "../routes/workspace/git.js";

function git(cwd: string, args: string[]): string {
  return execFileSync("/usr/bin/git", args, { cwd, encoding: "utf8", env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null" } }).trim();
}

let root: string;
afterEach(async () => {
  vi.restoreAllMocks();
  vi.unstubAllEnvs();
  await fs.rm(root, { recursive: true, force: true });
});

async function commitFile(repo: string, name: string, content: string) {
  await fs.writeFile(path.join(repo, name), content);
  git(repo, ["add", "."]);
  git(repo, ["-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", name]);
}

type Shape = "unrelated" | "shared-seed" | "shared-seed ancestor";

async function staleCheckout(shape: Shape, receipt: string) {
  root = await fs.mkdtemp(path.join(os.tmpdir(), "edge-repository-binding-"));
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
  await commitFile(repo, "previous-project.md", "previous project content\n");
  const previousCommit = git(repo, ["rev-parse", "HEAD"]);
  if (shape === "unrelated") {
    const fresh = path.join(root, "fresh");
    await fs.mkdir(fresh);
    git(fresh, ["init", "--initial-branch=main"]);
    await commitFile(fresh, "new-project.md", "new project\n");
    git(fresh, ["push", replacement, "main"]);
  } else {
    if (shape === "shared-seed") await commitFile(seed, "new-project.md", "new project\n");
    git(seed, ["push", replacement, "main"]);
  }
  git(repo, ["remote", "set-url", "origin", "git@gitea:alice/orbit.git"]);
  await fs.mkdir(path.dirname(metadata), { recursive: true });
  await fs.rename(path.join(repo, ".git"), metadata);
  await fs.writeFile(`${metadata}.octogee-trusted-v3`, `octogee-customer-git-v3\n${receipt}\n`);
  await fs.writeFile(path.join(repo, ".git"), `gitdir: ${metadata}\n`);
  await fs.writeFile(path.join(repo, "previous-draft.md"), "unsaved previous work\n");
  transport.ssh = path.join(root, "ssh");
  await fs.writeFile(transport.ssh, `#!/bin/sh\ncase "$2" in *receive-pack*) exec /usr/bin/git-receive-pack '${replacement}';; *) exec /usr/bin/git-upload-pack '${replacement}';; esac\n`);
  await fs.chmod(transport.ssh, 0o755);
  vi.stubEnv("CUSTOMERS_DIR", path.join(root, "customers"));
  return { repo, replacement, previousCommit, refs: git(replacement, ["for-each-ref"]) };
}

function app() {
  const router = createWorkspaceGitRouter({
    authorize: async () => ({
      kind: "authorized",
      authorization: {
        gatewayId: "walter", uid: "uid-alice", slug: "alice", projectSlug: "orbit", githubToken: null,
        commitAuthor: { name: "Alice", email: "alice@example.com" }, repository: { kind: "repository", id: 12 },
      },
    }),
    localGatewayId: () => "walter",
  });
  return express().use(express.json()).use("/api/g/:gatewayId/workspace", router);
}

describe.each(["unrelated", "shared-seed", "shared-seed ancestor"] as const)(
  "workspace Git routes after the project was recreated with a %s repository",
  (shape) => {
    it.each([
      ["commit", "bound to the earlier repository ID", "gitea:orbit@11", 11],
      ["commit", "with no recorded repository ID", "gitea:orbit", null],
      ["push", "bound to the earlier repository ID", "gitea:orbit@11", 11],
      ["push", "with no recorded repository ID", "gitea:orbit", null],
    ] as const)("refuses to %s a checkout %s", async (operation, _case, receipt, recorded) => {
      const fixture = await staleCheckout(shape, receipt);
      const error = vi.spyOn(logger, "error");

      const response = await request(app()).post(`/api/g/walter/workspace/git/${operation}`)
        .set("authorization", "Bearer token").send({ slug: "alice", project: "orbit", message: "save" });

      expect(response.status).toBe(409);
      expect(response.body).toEqual({ error: "checkout belongs to another repository", code: "REPOSITORY_MISMATCH" });
      expect(error).toHaveBeenCalledWith(expect.stringContaining("checkout belongs to another repository"), expect.objectContaining({
        code: "REPOSITORY_MISMATCH", expectedRepositoryId: 12, recordedRepositoryId: recorded,
      }));
      expect(git(fixture.replacement, ["for-each-ref"])).toBe(fixture.refs);
      expect(() => git(fixture.replacement, ["cat-file", "-e", fixture.previousCommit])).toThrow();
      expect(git(fixture.repo, ["rev-parse", "HEAD"])).toBe(fixture.previousCommit);
      expect(git(fixture.repo, ["status", "--porcelain"])).toBe("?? previous-draft.md");
    });
  },
);
