import { saveProjectAgentWorkspaces } from "@octogee/core/project-agent-workspaces";
import { constants } from "node:fs";
import { lstat, open } from "node:fs/promises";
import path from "node:path";
import { readProjectRestoreReady, readProjectRestoreState } from "@octogee/core/project-asset-state";
import { createBrokeredProjectBlobHydrator, prepareUserProjectAssets, verifyPinnedWorkspaceBlobs } from "@octogee/core/project-blob-materialization";
import { projectBlobHydrationClient } from "@octogee/core/workspace/project-blob-upload";
import { logger } from "@octogee/core/http/logging";
import { isValidProjectId, isValidUsername } from "@octogee/shared/types/identity";
import { checkCleanAndSyncedWithOrigin, commitAndPushWorkspace, isTrustedGiteaUserCheckout, readWorkspaceManifestAtCommit, resolveUserDir, resolveProjectDir, workspaceCommitIsRemoteHead } from "@octogee/core/workspace/workspace-git";
import type { WorkspaceGitError } from "@octogee/core/workspace/workspace-git";
import { divertWorktreeBinaries } from "@octogee/core/workspace/binary-diversion";
import { gatewayCredentialHeaders, internalFetch } from "@octogee/core/internal-fetch";
import type { FleetBrokerAssignmentRosterEntry, FleetBrokerUserSnapshot } from "@octogee/shared/types/fleet-broker";
import { isValidGatewayId } from "@octogee/shared/types/glm";
import type { WorkspaceBlobTarget } from "@octogee/core/workspace/workspace-blob";
import { PROJECT_AGENT_WORKSPACE_PARTS, giteaProjectCheckoutRepository, githubCheckpointBranch, projectCheckoutEnabled, type CheckoutRepository } from "@octogee/shared/types/project";
import { isDeepStrictEqual } from "node:util";

type PersistenceUser = Pick<FleetBrokerUserSnapshot, "uid" | "slug" | "gatewayId" | "status" | "projects" | "projectAgents"> & { checkpointEpoch: number; checkpointState?: FleetBrokerAssignmentRosterEntry["state"] };

interface ProjectPersistenceDeps {
  readUser: (slug: string) => Promise<PersistenceUser>;
  resolveProject: typeof resolveProjectDir;
  commit: typeof commitAndPushWorkspace;
  trustedGitea?: typeof isTrustedGiteaUserCheckout;
  divert: typeof divertWorktreeBinaries;
  prepare: (input: { root: string; slug: string; project: string }) => Promise<void>;
}
const defaults: ProjectPersistenceDeps = {
  readUser: readPersistenceUser,
  resolveProject: resolveProjectDir,
  prepare: async input => {
    const base = process.env.FLEET_BROKER_URL || process.env.OCTOGEE_API_URL;
    if (!base) throw new Error("project preparation requires its configured fleet broker");
    await prepareUserProjectAssets({ projects: path.join(input.root, input.slug, "projects"), slug: input.slug, project: input.project,
      hydrate: createBrokeredProjectBlobHydrator(projectBlobHydrationClient(base), input.root), requireRestoredCheckout: true,
      log: message => logger.warn(message) });
  },
  commit: commitAndPushWorkspace,
  divert: (dir, target) => divertWorktreeBinaries(dir, target, undefined, { retainLocalFiles: true }),
};

const persistenceTails = new Map<string, Promise<void>>();
const PERSISTENCE_QUEUE_WAIT_MS = 60_000;

// A quiesced Shared source may skip the explicit flush only once previously admitted saves have settled.
export function sharedPersistenceIdle(input: { root: string; slug: string }): boolean {
  return !persistenceTails.has(path.resolve(input.root, input.slug));
}

async function waitForPreviousPersistence(previous: Promise<void>): Promise<void> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    await Promise.race([
      previous,
      new Promise<never>((_resolve, reject) => {
        timer = setTimeout(() => reject(new Error("project persistence queue timeout; local work retained")), PERSISTENCE_QUEUE_WAIT_MS);
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

export async function persistUserProjects(input: { root: string; slug: string }, deps: ProjectPersistenceDeps = defaults): Promise<{ projects: number }> {
  return serializePersistence(input, () => persistProjectsOnce(input, deps));
}

async function serializePersistence(input: { root: string; slug: string }, save: () => Promise<{ projects: number }>): Promise<{ projects: number }> {
  if (!isValidUsername(input.slug)) throw new Error("invalid project owner");
  const key = path.resolve(input.root, input.slug);
  const previous = persistenceTails.get(key);
  let release!: () => void;
  const completion = new Promise<void>(resolve => { release = resolve; });
  const tail = previous ? previous.then(() => completion) : completion;
  persistenceTails.set(key, tail);
  try {
    if (previous) await waitForPreviousPersistence(previous);
    return await save();
  } finally {
    release();
    void tail.then(() => { if (persistenceTails.get(key) === tail) persistenceTails.delete(key); });
  }
}

interface SharedPersistenceDeps {
  readUser: (slug: string) => Promise<PersistenceUser>;
  resolveUser: typeof resolveUserDir;
  resolveProject: typeof resolveProjectDir;
  commit: typeof commitAndPushWorkspace;
  divert: (dir: string, target: WorkspaceBlobTarget, options?: { excludePaths: string[] }) => ReturnType<typeof divertWorktreeBinaries>;
  trustedGitea: typeof isTrustedGiteaUserCheckout;
  recordCheckpoint: (input: { uid: string; gatewayId: string; assignmentEpoch: number; commits: Record<string, string> }) => Promise<void | boolean>;
}

async function readPersistenceUser(slug: string): Promise<PersistenceUser> {
  const gatewayId = process.env.GATEWAY_ID;
  const base = (process.env.FLEET_BROKER_URL || process.env.OCTOGEE_API_URL)?.replace(/\/$/u, "");
  if (!isValidGatewayId(gatewayId) || !base) throw new Error("Project persistence requires its gateway and fleet broker");
  const headers = { "content-type": "application/json", ...await gatewayCredentialHeaders() };
  const post = async (route: string, body: object) => {
    const response = await internalFetch(`${base}/internal/fleet/${route}`, {
      method: "POST", headers,
      body: JSON.stringify({ gatewayId, ...body }),
    });
    if (!response.ok) throw new Error(`Project checkpoint admission failed: HTTP ${response.status}`);
    return response.json();
  };
  const { uid } = await post("uid-for-slug", { slug }) as { uid?: unknown };
  if (typeof uid !== "string" || !uid) throw new Error("Project checkpoint owner is unavailable");
  const [{ user }, { assignments }] = await Promise.all([
    post("user-snapshot", { uid }) as Promise<{ user?: FleetBrokerUserSnapshot }>,
    post("assignment-roster", { revisionId: gatewayId }) as Promise<{ assignments?: FleetBrokerAssignmentRosterEntry[] }>,
  ]);
  assertPersistenceUser(user, { uid, slug, gatewayId });
  const assignment = checkpointAssignment(assignments, uid);
  return { ...user, checkpointEpoch: assignment.epoch, checkpointState: assignment.state };
}

function assertPersistenceUser(user: FleetBrokerUserSnapshot | undefined, expected: { uid: string; slug: string; gatewayId: string }): asserts user is FleetBrokerUserSnapshot {
  if (!user || user.uid !== expected.uid || user.slug !== expected.slug || user.gatewayId !== expected.gatewayId ||
      user.status !== "complete" || !Array.isArray(user.projects)) {
    throw new Error("Project checkpoint owner is no longer assigned and ready here");
  }
}

function checkpointAssignment(assignments: FleetBrokerAssignmentRosterEntry[] | undefined, uid: string): FleetBrokerAssignmentRosterEntry {
  const owned = assignments?.filter(row => row.uid === uid);
  if (!owned || owned.length !== 1 || !["serving", "quiescing"].includes(owned[0].state) ||
      !Number.isSafeInteger(owned[0].epoch) || owned[0].epoch < 0) {
    throw new Error("Project checkpoint canonical assignment is unavailable");
  }
  return owned[0];
}

async function recordWorkspaceCheckpoint(input: {
  uid: string; gatewayId: string; assignmentEpoch: number; commits: Record<string, string>;
}): Promise<void> {
  const base = (process.env.FLEET_BROKER_URL || process.env.OCTOGEE_API_URL)?.replace(/\/$/u, "");
  if (!base) throw new Error("Workspace checkpoint requires its fleet broker");
  const response = await internalFetch(`${base}/internal/fleet/workspace-checkpoint`, {
    method: "POST", headers: { "content-type": "application/json", ...await gatewayCredentialHeaders() },
    body: JSON.stringify({ ...input, observedAt: Date.now() }),
  });
  if (!response.ok) throw new Error(`Workspace checkpoint was not acknowledged: HTTP ${response.status}`);
}

async function publishWorkspaceCheckpoint(input: Parameters<typeof recordWorkspaceCheckpoint>[0]): Promise<boolean> {
  try {
    await recordWorkspaceCheckpoint(input);
    return true;
  } catch (error) {
    if (process.env.GATEWAY_EPHEMERAL_HOME === "true") throw error;
    logger.warn("Git revisions were saved but the Fleet checkpoint was not acknowledged", { error: String(error) });
    return false;
  }
}

const sharedDefaults: SharedPersistenceDeps = {
  readUser: readPersistenceUser, resolveUser: resolveUserDir, resolveProject: resolveProjectDir,
  commit: commitAndPushWorkspace, trustedGitea: isTrustedGiteaUserCheckout, recordCheckpoint: publishWorkspaceCheckpoint,
  divert: (dir, target, options) => divertWorktreeBinaries(dir, target, undefined, { retainLocalFiles: target.projectSlug !== null, ...options }),
};

interface ProjectRepository {
  repo: string;
  checkout: CheckoutRepository;
}

function projectRepository(project: PersistenceUser["projects"][number], repo: string): ProjectRepository {
  if (project.giteaRepoId !== undefined) return { repo, checkout: giteaProjectCheckoutRepository(project.giteaRepoId) };
  return { repo, checkout: githubCheckpointBranch(repo) ? { kind: "project-checkpoint" } : { kind: "unrecorded-project" } };
}

function sameProjectRepository(current: ProjectRepository | undefined, expected: ProjectRepository): boolean {
  return current?.repo === expected.repo && isDeepStrictEqual(current.checkout, expected.checkout);
}

function reportRepositoryMismatch(slug: string, project: string, error: WorkspaceGitError): void {
  if (error.code !== "REPOSITORY_MISMATCH") return;
  logger.error("Project checkout belongs to another repository; it was not saved", {
    code: error.code, slug, project, expectedRepositoryId: error.expected, recordedRepositoryId: error.recorded,
  });
}

function sharedGiteaProjects(user: PersistenceUser): Map<string, ProjectRepository> {
  const projects = new Map<string, ProjectRepository>();
  for (const project of user.projects) {
    if (project.checkoutEnabled === false || (project.repoSource?.provider === "github" && !project.repoSource.workingCopy?.ready) ||
        (project.provisioningState !== undefined && project.provisioningState !== "active")) continue;
    if (!isValidProjectId(project.projectSlug) || !project.giteaRepoName ||
        (!isValidProjectId(project.giteaRepoName) && !githubCheckpointBranch(project.giteaRepoName)) || projects.has(project.projectSlug)) {
      throw new Error("Shared checkpoint project source is invalid");
    }
    projects.set(project.projectSlug, projectRepository(project, project.giteaRepoName));
  }
  return projects;
}

async function assertCheckpointDirectory(input: { root: string; slug: string }, project: string | null): Promise<void> {
  const user = path.join(input.root, input.slug);
  const directories = [input.root, user, ...(project ? [path.join(user, "projects"), path.join(user, "projects", project)] : [])];
  for (const directory of directories) {
    if (!(await lstat(directory)).isDirectory()) throw new Error("Project checkpoint directory is not confined");
  }
}

function githubAgentProjects(user: PersistenceUser): string[] {
  return (user.projectAgents ?? []).filter(agent =>
    agent.githubBacked && agent.enabled && agent.status !== "error" && agent.token,
  ).map(agent => agent.projectId).sort();
}

async function saveGithubProjectAgents(input: { root: string; slug: string }, user: PersistenceUser, readUser: SharedPersistenceDeps["readUser"]): Promise<void> {
  const projects = githubAgentProjects(user);
  await saveProjectAgentWorkspaces({ customerDir: path.join(input.root, input.slug), slug: input.slug, projects, checkpointEpoch: user.checkpointEpoch, assertCurrent: async () => {
    const current = await readUser(input.slug);
    if (current.uid !== user.uid || current.gatewayId !== user.gatewayId || current.checkpointEpoch !== user.checkpointEpoch ||
        JSON.stringify(githubAgentProjects(current)) !== JSON.stringify(projects)) {
      throw new Error("Project agent checkpoint authority changed");
    }
  } });
}

const SHARED_PERSISTENCE_CONCURRENCY = 5;

interface SharedCheckpointRecord {
  uid: string;
  gatewayId: string;
  assignmentEpoch: number;
  commits: Record<string, string>;
}

interface CachedSharedCheckpoint {
  checkpoint: SharedCheckpointRecord;
  recordCheckpoint: SharedPersistenceDeps["recordCheckpoint"];
  dirId: string;
}

const lastAcknowledgedSharedCheckpoints = new Map<string, CachedSharedCheckpoint>();

function matchesCachedSharedCheckpoint(
  cached: CachedSharedCheckpoint | undefined,
  checkpoint: SharedCheckpointRecord,
  recordCheckpoint: SharedPersistenceDeps["recordCheckpoint"],
  dirId: string,
): boolean {
  return cached !== undefined &&
    cached.recordCheckpoint === recordCheckpoint &&
    cached.dirId === dirId &&
    isDeepStrictEqual(cached.checkpoint, checkpoint);
}

function recordAcknowledgedSharedCheckpoint(
  key: string,
  acknowledged: void | boolean,
  entry: CachedSharedCheckpoint,
): void {
  if (acknowledged === false) {
    lastAcknowledgedSharedCheckpoints.delete(key);
    return;
  }
  if (lastAcknowledgedSharedCheckpoints.size >= 4096) lastAcknowledgedSharedCheckpoints.clear();
  lastAcknowledgedSharedCheckpoints.set(key, entry);
}

async function hasProjectAssetManifestEntries(dir: string): Promise<boolean> {
  const manifestPath = path.join(dir, ".files", "manifest.json");
  let handle;
  try {
    handle = await open(manifestPath, constants.O_RDONLY | constants.O_NOFOLLOW);
    const parsed = JSON.parse(await handle.readFile("utf8")) as unknown;
    return !parsed || typeof parsed !== "object" || Array.isArray(parsed) || Object.keys(parsed).length > 0;
  } catch (error) {
    const code = (error as NodeJS.ErrnoException).code;
    return code !== "ENOENT" && code !== "ENOTDIR";
  } finally {
    await handle?.close();
  }
}

async function mapWithConcurrency<T, R>(
  items: readonly T[],
  concurrency: number,
  worker: (item: T) => Promise<R>,
): Promise<R[]> {
  const results = new Array<R>(items.length);
  let next = 0;
  let failed = false;
  let firstError: unknown;
  const run = async () => {
    while (!failed && next < items.length) {
      const index = next++;
      try {
        results[index] = await worker(items[index]);
      } catch (error) {
        if (!failed) {
          failed = true;
          firstError = error;
        }
        return;
      }
    }
  };
  await Promise.all(Array.from({ length: Math.min(concurrency, items.length) }, () => run()));
  if (failed) throw firstError;
  return results;
}

function invalidateStaleSharedCheckpoint(
  key: string,
  user: PersistenceUser,
  recordCheckpoint: SharedPersistenceDeps["recordCheckpoint"],
): void {
  const cached = lastAcknowledgedSharedCheckpoints.get(key);
  if (!cached) return;
  if (
    cached.recordCheckpoint !== recordCheckpoint ||
    cached.checkpoint.uid !== user.uid ||
    cached.checkpoint.gatewayId !== user.gatewayId ||
    cached.checkpoint.assignmentEpoch !== user.checkpointEpoch
  ) {
    lastAcknowledgedSharedCheckpoints.delete(key);
  }
}

function canShortCircuitSharedAutosave(params: {
  autosave?: true;
  key: string;
  user: PersistenceUser;
  allCleanNoOp: boolean;
  entry: CachedSharedCheckpoint;
}): boolean {
  return params.autosave === true &&
    githubAgentProjects(params.user).length === 0 &&
    params.allCleanNoOp &&
    matchesCachedSharedCheckpoint(
      lastAcknowledgedSharedCheckpoints.get(params.key),
      params.entry.checkpoint,
      params.entry.recordCheckpoint,
      params.entry.dirId,
    );
}

async function assertSharedCheckpointAuthority(
  slug: string,
  user: PersistenceUser,
  targets: ReadonlyArray<{ project: string | null; repository: ProjectRepository }>,
  readUser: SharedPersistenceDeps["readUser"],
): Promise<void> {
  const current = await readUser(slug);
  if (current.uid !== user.uid || current.gatewayId !== user.gatewayId || current.checkpointEpoch !== user.checkpointEpoch) {
    throw new Error("Shared checkpoint authority changed");
  }
  const currentProjects = sharedGiteaProjects(current);
  for (const { project, repository } of targets) {
    if (project !== null && !sameProjectRepository(currentProjects.get(project), repository)) {
      throw new Error("Shared checkpoint authority changed");
    }
  }
}

export async function persistSharedUserFiles(
  input: { root: string; slug: string; autosave?: true }, deps: SharedPersistenceDeps = sharedDefaults,
): Promise<{ projects: number; deferred?: true }> {
  return serializePersistence(input, async () => {
    const key = path.resolve(input.root, input.slug);
    try {
      const user = await deps.readUser(input.slug);
      invalidateStaleSharedCheckpoint(key, user, deps.recordCheckpoint);
      // Check *inside* the queue. A tick selected while serving can run after the final migration flush.
      // Explicit flushes must still save and acknowledge a quiescing assignment.
      if (input.autosave && user.checkpointState !== "serving") return { projects: 0, deferred: true as const };
      await saveGithubProjectAgents(input, user, deps.readUser);
      const projects = sharedGiteaProjects(user);
      const workspace: ProjectRepository = { repo: "workspace", checkout: { kind: "workspace" } };
      const entries: Array<[string | null, ProjectRepository]> = [[null, workspace], ...projects];
      const targets = await Promise.all(entries.map(async ([project, repository]) => {
        await assertCheckpointDirectory(input, project);
        const dir = project === null ? await deps.resolveUser(input.root, input.slug) : await deps.resolveProject(input.root, input.slug, project);
        if (!dir || !deps.trustedGitea(dir, repository.repo)) throw new Error("Shared checkpoint canonical Gitea checkout is unavailable");
        const skipRemoteSyncWhenClean = project === null || Boolean(githubCheckpointBranch(repository.repo)) || !await hasProjectAssetManifestEntries(dir);
        return { project, repository, dir, skipRemoteSyncWhenClean };
      }));
      const savedTargets = await mapWithConcurrency(targets, SHARED_PERSISTENCE_CONCURRENCY, async ({ project, repository, dir, skipRemoteSyncWhenClean }) => {
        const { repo } = repository;
        const assertCurrent = async () => {
          await assertCheckpointDirectory(input, project);
          const current = await deps.readUser(input.slug);
          if (current.uid !== user.uid || current.gatewayId !== user.gatewayId || current.checkpointEpoch !== user.checkpointEpoch ||
              (project !== null && !sameProjectRepository(sharedGiteaProjects(current).get(project), repository))) {
            throw new Error("Shared checkpoint authority changed");
          }
        };
        const saved = await deps.commit(dir, {
          message: "autosave: workspace changes", author: { name: "Octogee autosave", email: `${input.slug}@octogee.com` },
          assertCurrent,
          repository: repository.checkout,
          skipRemoteSyncWhenClean,
          beforeCommit: async () => {
            if (githubCheckpointBranch(repo)) return { ok: true };
            await assertCurrent();
            const excludePaths = project === null ? ["projects", PROJECT_AGENT_WORKSPACE_PARTS.join("/")] : [];
            const gcsPrefix = project ? `customers/${input.slug}/projects/${project}` : `customers/${input.slug}`;
            const result = await deps.divert(dir, { slug: input.slug, projectSlug: project, gcsPrefix }, { excludePaths });
            return result.failures.length ? { ok: false, error: { code: "BLOB_DIVERSION_FAILED", cwd: dir, paths: result.failedPaths } }
              : { ok: true, excludePaths: [...excludePaths, ...result.diverted.map(blob => blob.path)] };
          },
        });
        if (!saved.ok) {
          if (project !== null) reportRepositoryMismatch(input.slug, project, saved.error);
          throw new Error(`Shared checkpoint failed: ${saved.error.code}`);
        }
        if (!saved.result.pushed || !saved.result.commit) throw new Error(`Workspace checkpoint remote push unconfirmed: ${saved.result.pushError || repo}`);
        return {
          repo,
          commit: saved.result.commit,
          cleanNoOp: saved.result.committed === false && saved.result.nothingToCommit === true,
        };
      });
      await Promise.all(targets.map(({ project }) => assertCheckpointDirectory(input, project)));
      const checkpoint: SharedCheckpointRecord = {
        uid: user.uid,
        gatewayId: user.gatewayId,
        assignmentEpoch: user.checkpointEpoch,
        commits: Object.fromEntries(savedTargets.map(({ repo, commit }) => [repo, commit])),
      };
      const userStat = await lstat(key);
      const entry: CachedSharedCheckpoint = {
        checkpoint,
        recordCheckpoint: deps.recordCheckpoint,
        dirId: `${userStat.dev}:${userStat.ino}`,
      };
      if (canShortCircuitSharedAutosave({
        autosave: input.autosave,
        key,
        user,
        allCleanNoOp: savedTargets.every(target => target.cleanNoOp),
        entry,
      })) {
        return { projects: projects.size };
      }
      await assertSharedCheckpointAuthority(input.slug, user, targets, deps.readUser);
      const acknowledged = await deps.recordCheckpoint(checkpoint);
      recordAcknowledgedSharedCheckpoint(key, acknowledged, entry);
      return { projects: projects.size };
    } catch (error) {
      lastAcknowledgedSharedCheckpoints.delete(key);
      throw error;
    }
  });
}

interface BuilderWorkspaceCheckpointDeps extends ProjectPersistenceDeps {
  resolveUser: typeof resolveUserDir;
  readWorkspaceCommit: (directory: string) => Promise<string | null>;
  verifyProjectHead: typeof workspaceCommitIsRemoteHead;
  verifyPinnedBlobs: (input: { directory: string; commit: string; slug: string; project?: string }) => Promise<void>;
  recordCheckpoint: SharedPersistenceDeps["recordCheckpoint"];
}

const builderCheckpointDefaults: BuilderWorkspaceCheckpointDeps = {
  ...defaults,
  resolveUser: resolveUserDir,
  async readWorkspaceCommit(directory) {
    if (!isTrustedGiteaUserCheckout(directory, "workspace")) return null;
    const check = await checkCleanAndSyncedWithOrigin(directory, { repository: { kind: "workspace" } });
    return check.ok && check.synced ? check.commit : null;
  },
  verifyProjectHead: workspaceCommitIsRemoteHead,
  async verifyPinnedBlobs({ directory, commit, slug, project }) {
    const manifestContents = await readWorkspaceManifestAtCommit(directory, commit);
    if (manifestContents === null) return;
    const base = process.env.FLEET_BROKER_URL || process.env.OCTOGEE_API_URL;
    if (!base) throw new Error("Workspace checkpoint requires its fleet broker");
    await verifyPinnedWorkspaceBlobs(projectBlobHydrationClient(base), { slug, project, manifestContents });
  },
  recordCheckpoint: recordWorkspaceCheckpoint,
};

export async function observeBuilderWorkspaceCheckpoint(
  input: { root: string; slug: string }, deps: BuilderWorkspaceCheckpointDeps = builderCheckpointDefaults,
): Promise<{ projects: number }> {
  return saveBuilderProjectsWithCheckpoint(input, deps, false);
}

export async function persistBuilderWorkspaceCheckpoint(
  input: { root: string; slug: string }, deps: BuilderWorkspaceCheckpointDeps = builderCheckpointDefaults,
): Promise<{ projects: number }> {
  return saveBuilderProjectsWithCheckpoint(input, deps, true);
}

async function saveBuilderProjectsWithCheckpoint(
  input: { root: string; slug: string }, deps: BuilderWorkspaceCheckpointDeps, requireWorkspaceCheckpoint: boolean,
): Promise<{ projects: number }> {
  return serializePersistence(input, async () => {
    const commits: Record<string, string> = Object.create(null);
    let invalidProjectCheckpoint = false;
    const projectCheckouts: { repository: string; directory: string; commit: string; project: string }[] = [];
    return persistProjectsOnce(input, deps, {
      recordProject(repository, commit, directory, project) {
        if (!commit || repository === "workspace" || Object.hasOwn(commits, repository)) {
          invalidProjectCheckpoint = true;
          return;
        }
        commits[repository] = commit;
        projectCheckouts.push({ repository, directory, commit, project });
      },
      async finish(user, projects) {
        try {
          await publish(user, projects);
        } catch (error) {
          if (requireWorkspaceCheckpoint) throw error;
          logger.warn("Builder workspace checkpoint unavailable after project save", { error: String(error) });
        }
      },
    });

    async function publish(user: PersistenceUser, projects: Map<string, ProjectRepository>): Promise<void> {
      if (invalidProjectCheckpoint) throw new Error("Project checkpoint lacks a unique confirmed remote revision");
      await assertCheckpointDirectory(input, null);
      const directory = await deps.resolveUser(input.root, input.slug);
      const workspace = directory && await deps.readWorkspaceCommit(directory);
      if (!directory || !workspace) throw new Error("Workspace has pending changes or its canonical remote revision could not be confirmed");
      if (requireWorkspaceCheckpoint) {
        await deps.verifyPinnedBlobs({ directory, commit: workspace, slug: input.slug });
        for (const { directory: projectDirectory, commit, project } of projectCheckouts) {
          await deps.verifyPinnedBlobs({ directory: projectDirectory, commit, project, slug: input.slug });
        }
      }
      const current = await deps.readUser(input.slug);
      if (current.uid !== user.uid || current.slug !== user.slug || current.gatewayId !== user.gatewayId ||
          current.checkpointEpoch !== user.checkpointEpoch || !isDeepStrictEqual(userProjectCheckouts(current), projects)) {
        throw new Error("Workspace checkpoint authority changed");
      }
      if (requireWorkspaceCheckpoint) {
        if (await deps.readWorkspaceCommit(directory) !== workspace) throw new Error("Workspace changed during checkpoint verification");
        await mapWithConcurrency(projectCheckouts, SHARED_PERSISTENCE_CONCURRENCY, async ({ repository, directory: projectDirectory, commit }) => {
          if (!await deps.verifyProjectHead(projectDirectory, repository, commit)) {
            throw new Error("Project changed during checkpoint verification");
          }
        });
      }
      await deps.recordCheckpoint({
        uid: user.uid, gatewayId: user.gatewayId, assignmentEpoch: user.checkpointEpoch, commits: { workspace, ...commits },
      });
    }
  });
}

interface ProjectCheckpoint {
  recordProject(repository: string, commit: string | undefined, directory: string, project: string): void;
  finish(user: PersistenceUser, projects: Map<string, ProjectRepository>): Promise<void>;
}

async function persistProjectsOnce(
  input: { root: string; slug: string }, deps: ProjectPersistenceDeps, checkpointReport?: ProjectCheckpoint,
): Promise<{ projects: number }> {
  const user = await deps.readUser(input.slug);
  if (user.slug !== input.slug) throw new Error("Project persistence owner differs");
  await saveGithubProjectAgents(input, user, deps.readUser);
  const projects = userProjectCheckouts(user);
  for (const [project, repository] of projects) {
    const source = repository.repo;
    const assertCurrent = async () => {
      await assertCheckpointDirectory(input, project);
      const current = await deps.readUser(input.slug);
      if (current.uid !== user.uid || current.slug !== user.slug || current.gatewayId !== user.gatewayId ||
          current.checkpointEpoch !== user.checkpointEpoch || !sameProjectRepository(userProjectCheckouts(current).get(project), repository)) {
        throw new Error("Project persistence authority changed");
      }
    };
    await assertCurrent();
    const dir = await deps.resolveProject(input.root, input.slug, project);
    if (!dir) throw new Error(`project repository unavailable: ${project}`);
    const checkpoint = Boolean(githubCheckpointBranch(source));
    if (!checkpoint) await prepareChangedProjectAssets({ ...input, project }, dir, deps);
    const saved = await deps.commit(dir, {
      message: "autosave: project changes",
      author: { name: "Octogee autosave", email: `${input.slug}@octogee.com` },
      assertCurrent,
      repository: repository.checkout,
      beforeCommit: async () => {
        await assertCurrent();
        if (checkpoint) {
          if (!isTrustedGiteaUserCheckout(dir, source)) throw new Error("Canonical private project checkout is unavailable");
          return { ok: true };
        }
        const result = await deps.divert(dir, { slug: input.slug, projectSlug: project, gcsPrefix: `customers/${input.slug}/projects/${project}` });
        return result.failures.length
          ? { ok: false, error: { code: "BLOB_DIVERSION_FAILED", cwd: dir, paths: result.failedPaths } }
          : { ok: true, excludePaths: result.diverted.map(blob => blob.path) };
      },
    });
    if (!saved.ok) {
      reportRepositoryMismatch(input.slug, project, saved.error);
      throw new Error(`project ${project}: ${saved.error.code}`);
    }
    if (!saved.result.pushed) throw new Error(`project ${project}: ${saved.result.pushError || "remote push unconfirmed"}`);
    await assertCurrent();
    if (!checkpoint) await prepareChangedProjectAssets({ ...input, project }, dir, deps);
    if (checkpointReport) {
      const trusted = (deps.trustedGitea ?? isTrustedGiteaUserCheckout)(dir, source);
      checkpointReport.recordProject(source, trusted ? saved.result.commit : undefined, dir, project);
    }
  }
  await checkpointReport?.finish(user, projects);
  return { projects: projects.size };
}

function userProjectCheckouts(user: PersistenceUser): Map<string, ProjectRepository> {
  const projects = new Map<string, ProjectRepository>();
  for (const project of user.projects) {
    if (!projectCheckoutEnabled(project.checkoutEnabled) ||
        project.provisioningState !== undefined && project.provisioningState !== "active") continue;
    if (!isValidProjectId(project.projectSlug) || projects.has(project.projectSlug)) throw new Error("User project checkout source is invalid");
    if (project.repoSource?.provider === "github" && !project.repoSource.workingCopy?.ready) continue;
    if (!project.giteaRepoName) throw new Error("User project checkout repository is missing");
    projects.set(project.projectSlug, projectRepository(project, project.giteaRepoName));
  }
  return projects;
}

async function prepareChangedProjectAssets(input: { root: string; slug: string; project: string }, dir: string, deps: ProjectPersistenceDeps): Promise<void> {
  const state = await readProjectRestoreState(dir, input.slug, input.project);
  if (state === "unrestored") throw new Error(`project restore is incomplete: ${input.project}`);
  if (state === "manifest-changed") {
    await deps.prepare(input);
    if (!await readProjectRestoreReady(dir, input.slug, input.project)) throw new Error(`project restore is incomplete: ${input.project}`);
  }
}
