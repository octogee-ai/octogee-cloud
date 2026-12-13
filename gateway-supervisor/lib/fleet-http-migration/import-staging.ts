import {
  assertSafeStagedSymlinks,
  readStagedRsyncInventory,
  STAGED_RSYNC_COPY_OPTIONS,
} from "../rsync-staged-symlinks.js";
import { projectCheckoutEnabled } from "@octogee/shared/types/project";
import { prepareMigrationStaging } from "../migration-staging.js";
import type { LogContext } from "@octogee/shared/server/service-logger";
import { findUnsafeUserGitMetadataEntry } from "@octogee/core/git-metadata";
import {
  CODEX_SNAPSHOT_EXCLUDE_ARG,
  CODEX_STORE_EXCLUDE_ARGS,
  CODEX_TEMP_EXCLUDE_ARGS,
  isCodexDatabase,
  omitRawCodexDatabases,
  omitStagedCodexTemporaryFiles,
} from "../codex-store-snapshot.js";
import * as fs from "node:fs/promises";
import * as os from "node:os";
import * as path from "node:path";
import {
  type MigrationConfigTransferMode,
  type MigrationTransferMode,
  type PrepareRsyncImportRequestBody,
  MIGRATION_TRANSFER_TIMEOUT_MS,
} from "@octogee/shared/types/fleet-controller";
import { parseAgentId } from "@octogee/shared/types/identity";
import {
  findUnreadableStore,
  listSqliteStores,
} from "../agent-store-carry.js";
import {
  findStagedAgentSnapshots,
  findStagedLiveAgentStores,
  isAgentSnapshotArtifact,
} from "../agent-store-snapshot.js";
import { MIGRATION_ACTIVATION_DIR } from "../migration-activation-manifest.js";
import { openClawConfigPath } from "../openclaw-config-path.js";
import {
  assertConfiguredUserPortableStatePlanOnDisk,
  configuredUserPortableStatePlan,
  configuredUserStatePlanAllowsEntry,
  isSafeConfiguredAgentId,
  type ConfiguredUserPortableStatePlan,
} from "../local-default-agent-wired.js";
import {
  isSafeDefaultAgentPortableStatePath,
  SAFE_DEFAULT_AGENT_PORTABLE_STATE_PATHS,
} from "../openclaw-config-users.js";
import {
  USER_SYSTEM_CONFIG_TRANSFER,
  type MigrationHandlerDeps,
  type MigrationImportMode,
  stagingIdentity,
  resolveOpenClawStateDir,
} from "./shared.js";
import { RSYNC_BIN, runSpawnChecked } from "./rsync-transport.js";
import type { RSyncImportSession } from "./import-sessions.js";

function trimTrailingSlash(value: string): string {
  let end = value.length;
  while (end > 0 && value.charCodeAt(end - 1) === 47) end -= 1;
  return value.slice(0, end);
}

const GIT_METADATA_DIR = "git-metadata";

async function retainCheckoutStaging(stageDir: string): Promise<void> {
  for (const entry of await fs.readdir(stageDir)) {
    if (entry !== "customers" && entry !== GIT_METADATA_DIR) await fs.rm(path.join(stageDir, entry), { recursive: true, force: true });
  }
}

function shouldPruneBaselineEntry(
  relative: string,
  mountMarker: string,
  stagedEntries: ReadonlySet<string>,
  preservedPrefixes: readonly string[],
): boolean {
  if (preservedPrefixes.some((prefix) => relative.startsWith(prefix))) return false;
  if (relative === mountMarker) return false;
  if (relative.endsWith("/") && mountMarker.startsWith(relative)) return false;
  return !stagedEntries.has(relative);
}

export async function copyStageToOpenClaw(
  stageDir: string,
  importDir: string,
  slug: string,
  options: { mode: MigrationTransferMode; baselineEntries?: readonly string[]; deferAgentState: boolean; stagedEntries: ReadonlySet<string>; preserveWorkspaceEntries?: boolean },
): Promise<void> {
  const { baselineEntries, deferAgentState, stagedEntries, preserveWorkspaceEntries } = options;
  // The live tree can also contain a pre-copy. Check its bytes independently of source-to-stage.
  const copyFlags = options.mode === "final" ? [...STAGED_RSYNC_COPY_OPTIONS, "--checksum"] : STAGED_RSYNC_COPY_OPTIONS;
  const mountMarker = path.join("customers", slug, ".system", ".mounted");
  const preservedPrefixes = preserveWorkspaceEntries ? [`customers/${slug}/`, `${GIT_METADATA_DIR}/${slug}/`] : [];
  if (baselineEntries) {
    for (const relative of baselineEntries) {
      if (shouldPruneBaselineEntry(relative, mountMarker, stagedEntries, preservedPrefixes)) {
        await fs.rm(path.join(importDir, relative), { recursive: true, force: true });
      }
    }
  }
  await runSpawnChecked(
    RSYNC_BIN,
    [...copyFlags, `--exclude=/${mountMarker}`, ...CODEX_STORE_EXCLUDE_ARGS, CODEX_SNAPSHOT_EXCLUDE_ARG, ...CODEX_TEMP_EXCLUDE_ARGS, ...(deferAgentState ? ["--exclude=/agents/"] : []), `${trimTrailingSlash(stageDir)}/`, `${trimTrailingSlash(importDir)}/`],
    { label: "rsync import copy", timeoutMs: MIGRATION_TRANSFER_TIMEOUT_MS },
  );
  if (baselineEntries || preserveWorkspaceEntries) return;
  for (const directory of ["customers", GIT_METADATA_DIR]) {
    const relative = path.join(directory, slug);
    if (!await hasRealStageAncestors(stageDir, path.join(relative, ".entry"))) continue;
    await runSpawnChecked(RSYNC_BIN, [
      ...copyFlags, ...(directory === "customers" ? ["--exclude=/.system/.mounted"] : []), "--delete", `${path.join(stageDir, relative)}/`, `${path.join(importDir, relative)}/`,
    ], { label: "rsync user state copy", timeoutMs: MIGRATION_TRANSFER_TIMEOUT_MS });
  }
}

async function hasRealStageAncestors(stageDir: string, relativePath: string): Promise<boolean> {
  const root = await fs.lstat(stageDir);
  if (!root.isDirectory() || root.isSymbolicLink()) {
    throw new Error("rsync stage root is not a real directory");
  }
  let parent = stageDir;
  for (const segment of relativePath.split("/").slice(0, -1)) {
    parent = path.join(parent, segment);
    try {
      const stat = await fs.lstat(parent);
      if (!stat.isDirectory() || stat.isSymbolicLink()) {
        throw new Error(`rsync staged path has a non-directory ancestor: ${relativePath}`);
      }
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code === "ENOENT") return false;
      throw error;
    }
  }
  return true;
}

async function omitSafeDefaultAgentStateFromStage(stageDir: string): Promise<string[]> {
  const omitted: string[] = [];
  for (const { relativePath } of SAFE_DEFAULT_AGENT_PORTABLE_STATE_PATHS) {
    if (!await hasRealStageAncestors(stageDir, relativePath)) continue;
    const absolutePath = path.join(stageDir, relativePath);
    let stat: Awaited<ReturnType<typeof fs.lstat>>;
    try {
      stat = await fs.lstat(absolutePath);
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code === "ENOENT") continue;
      throw error;
    }
    if (stat.isDirectory() && !stat.isSymbolicLink()) {
      await fs.rm(absolutePath, { recursive: true, force: true });
    } else {
      await fs.unlink(absolutePath);
    }
    omitted.push(relativePath);
  }
  if (!await hasRealStageAncestors(stageDir, "workspaces/.placeholder")) return omitted;
  try {
    await fs.rmdir(path.join(stageDir, "workspaces"));
  } catch (error) {
    const code = (error as NodeJS.ErrnoException).code;
    if (code !== "ENOENT" && code !== "ENOTEMPTY" && code !== "EEXIST") throw error;
  }
  return omitted;
}

async function readStagedSourceEntries(stageDir: string, slug: string): Promise<string[] | undefined> {
  const entries: unknown = await fs.readFile(path.join(path.dirname(stageDir), "source-entries.json"), "utf8")
    .then((value) => JSON.parse(value))
    .catch((error: NodeJS.ErrnoException) => {
      if (error.code === "ENOENT") return undefined;
      throw error;
    });
  if (entries === undefined) return undefined;
  if (!Array.isArray(entries) || entries.some(entry => typeof entry !== "string" ||
    (!entry.startsWith(`customers/${slug}/`) && !entry.startsWith(`${GIT_METADATA_DIR}/${slug}/`)) || entry.split("/").includes(".."))) {
    throw new Error("migration preparation contains unsafe source paths");
  }
  return entries;
}

export async function prepareRsyncImportDirectories(
  deps: MigrationHandlerDeps,
  body: PrepareRsyncImportRequestBody,
  mode: MigrationTransferMode,
  configTransferMode: MigrationConfigTransferMode,
): Promise<{ tmpDir: string; stageDir: string; importDir: string; baselineEntries: string[] | undefined }> {
  const importDir = mode === "keys"
    ? await deps.adapter.prepareKeyImportDir(body.slug)
    : await deps.adapter.prepareImportDir(body.slug, mode);
  if (mode !== "keys") deps.adapter.markUserMigratingIn?.(body.slug);
  const tmpDir = await fs.mkdtemp(path.join(os.tmpdir(), `migration-rsync-${body.migrationId}-`));
  try {
    const stageDir = mode === "keys"
      ? path.join(tmpDir, "stage")
      : await prepareMigrationStaging(os.tmpdir(), stagingIdentity(deps, body, configTransferMode));
    await fs.mkdir(stageDir, { recursive: true });
    if (mode !== "keys") await retainCheckoutStaging(stageDir);
    const baselineEntries = mode === "final" ? await readStagedSourceEntries(stageDir, body.slug) : undefined;
    return { tmpDir, stageDir, importDir, baselineEntries };
  } catch (error) {
    await fs.rm(tmpDir, { recursive: true, force: true });
    throw error;
  }
}

async function validateStagedGitMetadata(stageDir: string, slug: string): Promise<string | null> {
  const metadataPath = path.join(GIT_METADATA_DIR, slug);
  for (const relative of ["", GIT_METADATA_DIR, metadataPath]) {
    let stat: Awaited<ReturnType<typeof fs.lstat>>;
    try {
      stat = await fs.lstat(path.join(stageDir, relative));
    } catch (error) {
      if (relative && (error as NodeJS.ErrnoException).code === "ENOENT") return null;
      throw error;
    }
    if (!stat.isDirectory() || stat.isSymbolicLink()) {
      return `unsafe Git metadata: ${relative || "."} is not a real directory`;
    }
  }
  const unsafeEntry = findUnsafeUserGitMetadataEntry(path.join(stageDir, metadataPath));
  return unsafeEntry === null ? null : `unsafe Git metadata: ${path.join(metadataPath, unsafeEntry)}`;
}

async function discardPreCopyAgentSnapshots(
  stageDir: string,
  log: (message: string, fields?: LogContext) => void,
): Promise<void> {
  const snapshots = await findStagedAgentSnapshots(stageDir);
  if (snapshots.length === 0) return;
  for (const snapshot of snapshots) await fs.rm(path.dirname(snapshot.snapshotDir), { recursive: true, force: true });
  log(`[migration-rsync] discarded agent snapshots an older source carried in its pre-copy: ${snapshots.map((snapshot) => snapshot.agentId).join(", ")}`);
}

export async function validateStagedRsyncImport(
  session: RSyncImportSession,
  slug: string,
  mode: MigrationTransferMode,
  configTransferMode: MigrationConfigTransferMode,
  log: (message: string, fields?: LogContext) => void,
): Promise<string | ReadonlySet<string>> {
  const unsafeGitMetadata = await validateStagedGitMetadata(session.stageDir, slug);
  if (unsafeGitMetadata !== null) return unsafeGitMetadata;
  if (mode !== "keys") {
    const omitted = await omitSafeDefaultAgentStateFromStage(session.stageDir);
    if (omitted.length > 0) {
      log(`[migration-rsync] omitted system fallback state from staged import: ${omitted.join(",")}`);
    }
  }
  const { entries, symlinks } = await readStagedRsyncInventory(session.stageDir);
  const configuredUserStateDir = resolveOpenClawStateDir();
  const configuredUserStatePlan = configTransferMode === USER_SYSTEM_CONFIG_TRANSFER
    ? configuredUserPortableStatePlan(openClawConfigPath(), configuredUserStateDir)
    : undefined;
  const violation = findPathTraversalViolation(entries, slug, mode, [], configuredUserStatePlan);
  if (violation !== null) return violation;
  const removedTemporaryDirs = await omitStagedCodexTemporaryFiles(session.stageDir, log);
  const retainedLinks = symlinks.filter(relative => !removedTemporaryDirs.has(relative.split("/").slice(0, 5).join("/")));
  await assertSafeStagedSymlinks(session.stageDir, session.importDir, slug, retainedLinks);
  const liveStores = await findStagedLiveAgentStores(session.stageDir);
  if (liveStores.length > 0) {
    return `carried live agent database files instead of snapshots: ${liveStores.join(", ")}`;
  }
  if (mode === "pre") await discardPreCopyAgentSnapshots(session.stageDir, log);
  await omitRawCodexDatabases(session.stageDir, log);
  const staged = (await listSqliteStores(session.stageDir)).filter((store) => !isAgentSnapshotArtifact(store) &&
    !isCodexDatabase(path.relative(session.stageDir, store).split(path.sep).join("/")));
  const unreadable = await findUnreadableStore({ storePaths: staged, relativeTo: session.stageDir });
  if (unreadable) {
    return `carried agent store ${unreadable.path} does not open: ${unreadable.message}`;
  }
  if (configuredUserStatePlan) {
    if (path.resolve(configuredUserStateDir) !== path.resolve(session.importDir)) {
      throw new Error("configured user state root does not match the import root");
    }
    assertConfiguredUserPortableStatePlanOnDisk(session.stageDir, configuredUserStatePlan);
    assertConfiguredUserPortableStatePlanOnDisk(session.importDir, configuredUserStatePlan);
  }
  return new Set(entries.filter(entry => entry.startsWith(`customers/${slug}/`) || entry.startsWith(`${GIT_METADATA_DIR}/${slug}/`)));
}

export async function removeObsoletePreparedProjects(deps: MigrationHandlerDeps, session: RSyncImportSession, slug: string): Promise<void> {
  if (!session.baselineEntries) return;
  const projectsDir = path.join(session.importDir, "customers", slug, "projects");
  const entries = await fs.readdir(projectsDir, { withFileTypes: true }).catch((error: NodeJS.ErrnoException) => {
    if (error.code === "ENOENT") return [];
    throw error;
  });
  if (entries.length === 0) return;
  const uid = await deps.adapter.uidForSlug(slug);
  if (!uid) throw new Error("prepared user no longer has an owner");
  const snapshot = await deps.adapter.loadUserSnapshot(uid, { refresh: true });
  if (!snapshot || snapshot.slug !== slug) throw new Error("prepared user ownership changed");
  const desired = new Set((snapshot.projects ?? []).filter(project => projectCheckoutEnabled(project.checkoutEnabled) &&
    (project.provisioningState === undefined || project.provisioningState === "active")).map(project => project.projectSlug));
  for (const entry of entries) {
    if (desired.has(entry.name)) continue;
    const relative = path.join("customers", slug, "projects", entry.name);
    const sourcePresent = await fs.lstat(path.join(session.stageDir, relative)).then(() => true).catch((error: NodeJS.ErrnoException) => {
      if (error.code === "ENOENT") return false;
      throw error;
    });
    if (sourcePresent) continue;
    await fs.rm(path.join(session.importDir, relative), { recursive: true, force: true });
    await fs.rm(path.join(session.importDir, GIT_METADATA_DIR, slug, "projects", `${entry.name}.git`), { recursive: true, force: true });
  }
}

function allowedMigrationPrefixes(slug: string, mode: MigrationImportMode): string[] {
  const durablePrefixes = [
    `customers/${slug}/`,
    `git-metadata/${slug}/`,
    `${MIGRATION_ACTIVATION_DIR}/${slug}/`,
  ];
  if (mode === "keys") return [`customer-keys/${slug}/`];
  if (mode === "pre" || mode === "final") return durablePrefixes;
  return [...durablePrefixes, `customer-keys/${slug}/`];
}

function agentStateEntryAllowed(input: {
  raw: string;
  entry: string;
  slug: string;
  mode: MigrationImportMode;
  configuredAgentIds: readonly string[];
  configuredUserStatePlan: ConfiguredUserPortableStatePlan | undefined;
}): boolean {
  if (input.mode === "keys") return false;
  return input.configuredUserStatePlan
    ? !isSafeDefaultAgentPortableStatePath(input.entry) &&
      configuredUserStatePlanAllowsEntry(input.raw, input.configuredUserStatePlan)
    : isOwnedAgentStatePath(input.raw, input.entry, input.slug, input.configuredAgentIds);
}

export function findPathTraversalViolation(
  entries: readonly string[],
  slug: string,
  mode: MigrationImportMode = "default",
  configuredAgentIds: readonly string[] = [],
  configuredUserStatePlan?: ConfiguredUserPortableStatePlan,
): string | null {
  const allowedPrefixes = allowedMigrationPrefixes(slug, mode);
  const stateTransfer = mode === "pre" || mode === "final";
  for (const raw of entries) {
    const entry = raw.endsWith("/") ? raw.slice(0, -1) : raw;
    if (entry.startsWith("/")) {
      return `absolute path in tarball: ${raw}`;
    }
    if (entry.split("/").includes("..")) {
      return `path traversal '..' in tarball: ${raw}`;
    }
    const allowed =
      agentStateEntryAllowed({ raw, entry, slug, mode, configuredAgentIds, configuredUserStatePlan }) ||
      allowedPrefixes.some((p) => matchesAllowedMigrationPath(raw, entry, p)) ||
      (stateTransfer && raw === "customer-keys/");
    if (!allowed) {
      const allowlist = allowedPrefixes.map((prefix) => prefix.replace(/\/$/u, "")).join(", ");
      return `path '${raw}' is outside the per-slug allowlist (${allowlist})`;
    }
  }
  return null;
}

function isOwnedAgentStatePath(
  raw: string,
  entry: string,
  slug: string,
  configuredAgentIds: readonly string[],
): boolean {
  const configured = new Set(configuredAgentIds.filter(isSafeConfiguredAgentId));
  const segments = entry.split("/");
  if (segments[0] === "agents") {
    if (segments.length === 1) return raw.endsWith("/");
    if (configured.has(segments[1]!)) return true;
    const parsed = parseAgentId(segments[1]!);
    return parsed.kind !== "unknown" && parsed.username === slug;
  }
  if (segments[0] !== "memory") return false;
  if (segments.length === 1) return raw.endsWith("/");
  if (segments.length !== 2) return false;
  const suffix = [".sqlite-wal", ".sqlite-shm", ".sqlite"].find((candidate) =>
    segments[1]!.endsWith(candidate),
  );
  if (!suffix) return false;
  const agentId = segments[1]!.slice(0, -suffix.length);
  if (configured.has(agentId)) return true;
  const parsed = parseAgentId(agentId);
  return parsed.kind !== "unknown" && parsed.username === slug;
}

function matchesAllowedMigrationPath(raw: string, entry: string, allowedPrefix: string): boolean {
  const isDirectoryPrefix = allowedPrefix.endsWith("/");
  const exactPrefix = isDirectoryPrefix ? allowedPrefix.slice(0, -1) : allowedPrefix;
  return (
    entry === exactPrefix ||
    entry.startsWith(allowedPrefix) ||
    (raw.endsWith("/") && exactPrefix.startsWith(`${entry}/`))
  );
}
