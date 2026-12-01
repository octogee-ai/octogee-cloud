import { mkdir, mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { logger } from "@octogee/core/http/logging";
import { persistSharedUserFiles } from "./project-persistence.js";

let root: string;
beforeEach(async () => {
  root = await mkdtemp(path.join(tmpdir(), "shared-binding-"));
  await mkdir(path.join(root, "alice", "projects", "demo"), { recursive: true });
});
afterEach(async () => { vi.restoreAllMocks(); await rm(root, { recursive: true, force: true }); });

function deps() {
  return {
    readUser: vi.fn(async (slug: string) => ({ uid: `uid-${slug}`, slug, gatewayId: "shared-one", status: "complete" as const,
      checkpointEpoch: 3, projects: [{ projectSlug: "demo", giteaRepoName: "demo", giteaRepoId: 42, provisioningState: "active" }] })),
    resolveUser: vi.fn(async (usersRoot: string, slug: string): Promise<string | null> => path.join(usersRoot, slug)),
    resolveProject: vi.fn(async (usersRoot: string, slug: string, project: string): Promise<string | null> =>
      path.join(usersRoot, slug, "projects", project)),
    trustedGitea: vi.fn(() => true),
    divert: vi.fn(async () => ({ failures: [], failedPaths: [], diverted: [] })),
    commit: vi.fn(async (_dir: string, _options: { repository: { kind: string } }) =>
      ({ ok: true as const, result: { committed: true, pushed: true, nothingToCommit: false, commit: "a".repeat(40) } })),
    recordCheckpoint: vi.fn(async () => undefined),
  };
}

it("saves each shared project checkout against its repository ID and the workspace as the workspace repository", async () => {
  const d = deps();

  await expect(persistSharedUserFiles({ root, slug: "alice" }, d as never)).resolves.toEqual({ projects: 1 });

  expect(d.commit.mock.calls.map(([dir, options]) => [path.relative(root, dir), options.repository])).toEqual([
    ["alice", { kind: "workspace" }],
    ["alice/projects/demo", { kind: "repository", id: 42 }],
  ]);
});

it("reports a shared project checkout of another repository and records no checkpoint", async () => {
  const d = deps();
  const reported = vi.spyOn(logger, "error").mockImplementation(() => undefined);
  d.commit.mockImplementation(async (dir: string, options: { repository: { kind: string } }) => options.repository.kind === "workspace"
    ? { ok: true as const, result: { committed: true, pushed: true, nothingToCommit: false, commit: "a".repeat(40) } }
    : { ok: false as const, error: { code: "REPOSITORY_MISMATCH" as const, cwd: dir, expected: 42, recorded: 41 } } as never);

  await expect(persistSharedUserFiles({ root, slug: "alice" }, d as never)).rejects.toThrow("Shared checkpoint failed: REPOSITORY_MISMATCH");

  expect(reported).toHaveBeenCalledWith("Project checkout belongs to another repository; it was not saved", {
    code: "REPOSITORY_MISMATCH", slug: "alice", project: "demo", expectedRepositoryId: 42, recordedRepositoryId: 41,
  });
  expect(d.recordCheckpoint).not.toHaveBeenCalled();
});
