import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { logger } from "@octogee/core/http/logging";
import { persistSharedUserFiles, sharedPersistenceIdle } from "./project-persistence.js";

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

it("commits shared repos concurrently with deduplicated readUser calls and sets skipRemoteSyncWhenClean based on asset manifest entries", async () => {
  await mkdir(path.join(root, "alice", "projects", "assets", ".files"), { recursive: true });
  await writeFile(path.join(root, "alice", "projects", "assets", ".files", "manifest.json"), JSON.stringify({ "logo.png": { type: "blob" } }));
  const d = deps();
  d.readUser.mockImplementation(async (slug: string) => ({
    uid: `uid-${slug}`, slug, gatewayId: "shared-one", status: "complete" as const, checkpointEpoch: 3,
    projects: [
      { projectSlug: "demo", giteaRepoName: "demo", giteaRepoId: 42, provisioningState: "active" },
      { projectSlug: "assets", giteaRepoName: "assets", giteaRepoId: 43, provisioningState: "active" },
    ],
  }));
  let inFlight = 0;
  let maxInFlight = 0;
  let release!: () => void;
  const barrier = new Promise<void>(resolve => { release = resolve; });
  const skipFlags = new Map<string, boolean | undefined>();
  d.commit.mockImplementation(async (dir: string, options: { repository: { kind: string }; skipRemoteSyncWhenClean?: boolean }) => {
    const rel = path.relative(root, dir);
    skipFlags.set(rel, options.skipRemoteSyncWhenClean);
    inFlight++;
    maxInFlight = Math.max(maxInFlight, inFlight);
    if (inFlight === 3) release();
    await barrier;
    inFlight--;
    const hashChar = rel === "alice" ? "a" : rel.endsWith("demo") ? "b" : "c";
    return { ok: true as const, result: { committed: false, pushed: true, nothingToCommit: true, commit: hashChar.repeat(40) } };
  });

  await expect(persistSharedUserFiles({ root, slug: "alice" }, d as never)).resolves.toEqual({ projects: 2 });

  expect(maxInFlight).toBe(3);
  expect(d.readUser).toHaveBeenCalledTimes(2);
  expect(skipFlags.get("alice")).toBe(true);
  expect(skipFlags.get("alice/projects/demo")).toBe(true);
  expect(skipFlags.get("alice/projects/assets")).toBe(false);
  expect(d.recordCheckpoint).toHaveBeenCalledExactlyOnceWith({
    uid: "uid-alice", gatewayId: "shared-one", assignmentEpoch: 3,
    commits: { workspace: "a".repeat(40), demo: "b".repeat(40), assets: "c".repeat(40) },
  });
});

it("drains an existing autosave before final flush and defers a queued tick until serving again", async () => {
  const d = deps();
  const read = d.readUser.getMockImplementation()!;
  let state: "serving" | "quiescing" = "serving";
  d.readUser.mockImplementation(async slug => ({ ...await read(slug), checkpointState: state, projects: [] }));
  let markEntered!: () => void;
  let release!: () => void;
  const entered = new Promise<void>(resolve => { markEntered = resolve; });
  const finish = new Promise<void>(resolve => { release = resolve; });
  const commit = d.commit.getMockImplementation()!;
  d.commit.mockImplementationOnce(async (dir, opts) => {
    markEntered();
    await finish;
    return commit(dir, opts);
  });
  const save = (autosave?: true) => persistSharedUserFiles({ root, slug: "alice", autosave }, d as never);
  const existing = save(true);
  await entered;
  expect(sharedPersistenceIdle({ root, slug: "alice" })).toBe(false);
  expect(sharedPersistenceIdle({ root, slug: "bob" })).toBe(true);
  const final = save();
  const next = save(true);
  state = "quiescing";
  release();
  await expect(existing).resolves.toEqual({ projects: 0 });
  await expect(final).resolves.toEqual({ projects: 0 });
  await expect(next).resolves.toEqual({ projects: 0, deferred: true });
  expect(d.commit).toHaveBeenCalledTimes(2);
  expect(d.recordCheckpoint).toHaveBeenCalledTimes(2);
  state = "serving";
  await expect(save(true)).resolves.toEqual({ projects: 0 });
  expect(d.recordCheckpoint).toHaveBeenCalledTimes(3);
  expect(sharedPersistenceIdle({ root, slug: "alice" })).toBe(true);
});
