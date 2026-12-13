import { afterEach, describe, expect, it, vi } from "vitest";
import type { Request, Response } from "express";
import { EventEmitter } from "node:events";
import fs from "node:fs/promises";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { Readable } from "node:stream";
import {
  createFinishRsyncImportHandler,
  createFlushHandler,
  createPrepareRsyncImportHandler,
  createPushRsyncStateHandler,
  createQuiesceHandler,
  inspectCleanWorkspaceAnchor,
  type MigrationHandlerDeps,
} from "../lib/fleet-http-migration/index.js";
import { gatewayScopedJobId, signFleetHttpRequest } from "../lib/fleet-signature.js";
import { brokeredGitHost } from "../lib/gitea-admin-broker-client.js";
import { SIGNATURE_HEADER } from "@octogee/shared/types/fleet-controller";
import type { UserLifecycleAdapter } from "../lib/user-lifecycle.js";
import { FLEET_KEY_PAIR } from "./fixtures/fleet-keys.js";

const spawnMock = vi.fn();
vi.mock("node:child_process", async (importOriginal) => ({
  ...await importOriginal<typeof import("node:child_process")>(),
  spawn: (...args: unknown[]) => spawnMock(...args),
}));

const tempRoots: string[] = [];
afterEach(async () => {
  spawnMock.mockReset();
  await Promise.all(tempRoots.splice(0).map((dir) => fs.rm(dir, { recursive: true, force: true }).catch(() => undefined)));
});

function mkFakeChild(opts: { exitCode?: number } = {}) {
  const child = new EventEmitter() as EventEmitter & {
    stdout: Readable;
    stderr: Readable;
    exitCode: number | null;
    signalCode: NodeJS.Signals | null;
    killed: boolean;
    kill: ReturnType<typeof vi.fn>;
  };
  child.stdout = Readable.from([]);
  child.stderr = Readable.from([]);
  child.exitCode = null;
  child.signalCode = null;
  child.killed = false;
  child.kill = vi.fn(() => {
    child.killed = true;
    child.signalCode = "SIGTERM";
    queueMicrotask(() => {
      child.emit("exit", null, "SIGTERM");
      child.emit("close", null, "SIGTERM");
    });
    return true;
  });
  if (opts.exitCode !== undefined) {
    queueMicrotask(() => {
      child.exitCode = opts.exitCode!;
      child.emit("exit", opts.exitCode, null);
      child.emit("close", opts.exitCode, null);
    });
  }
  return child;
}

function mkRequest(body: Record<string, unknown>, migrationId: string, gatewayId = "gw-test"): Request {
  const rawBody = JSON.stringify(body);
  const pathUrl = "/test";
  const signature = signFleetHttpRequest(FLEET_KEY_PAIR.privateKey, {
    method: "POST",
    path: pathUrl,
    jobId: gatewayScopedJobId(migrationId, gatewayId),
    rawBody,
  });
  return {
    method: "POST",
    originalUrl: pathUrl,
    path: pathUrl,
    params: { gatewayId },
    rawBody,
    header: (name: string) => name.toLowerCase() === SIGNATURE_HEADER.toLowerCase() ? signature : undefined,
    socket: { localAddress: "127.0.0.1" },
  } as unknown as Request;
}

function mkResponse() {
  let statusCode = 200;
  let body: unknown;
  const emitter = new EventEmitter();
  const res = Object.assign(emitter, {
    status(code: number) { statusCode = code; return res; },
    json(payload: unknown) { body = payload; return res; },
    writableEnded: false,
  }) as unknown as Response;
  return { res, getStatus: () => statusCode, getBody: () => body };
}

function mkAdapter(overrides: Partial<UserLifecycleAdapter> = {}): UserLifecycleAdapter {
  return {
    uidForSlug: vi.fn(async () => "uid-chris"),
    loadUserSnapshot: vi.fn(async () => null),
    quiesceUser: vi.fn(async () => ({ drained: true, runningCount: 0 })),
    resumeUser: vi.fn(async () => undefined),
    listExportPaths: vi.fn(async () => []),
    prepareImportDir: vi.fn(async () => os.tmpdir()),
    activateImportedUser: vi.fn(async () => ({ appliedFingerprint: "fp-1" })),
    removeUser: vi.fn(async () => ({ wasMounted: true })),
    verifyUser: vi.fn(async () => ({ ready: true, checks: {} })),
    readLocalUserPubKey: vi.fn(() => "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest chris"),
    gitHost: { registerKey: vi.fn(async () => undefined) },
    projectCheckoutScope: () => "workspace-only",
    isIsolatedGateway: () => false,
    ...overrides,
  } as unknown as UserLifecycleAdapter;
}

function mkDeps(overrides: Partial<MigrationHandlerDeps> = {}): MigrationHandlerDeps {
  return {
    publicKey: FLEET_KEY_PAIR.publicKey,
    gatewayId: "gw-test",
    adapter: mkAdapter(),
    log: vi.fn(),
    voiceMigration: vi.fn(async () => ({ activeCalls: 0 })),
    openMigrationTlsEndpoint: vi.fn(async () => ({
      port: 30873,
      certificatePem: "-----BEGIN CERTIFICATE-----\nZmFrZQ==\n-----END CERTIFICATE-----\n",
      close: vi.fn(async () => undefined),
    })),
    reserveLoopbackPort: vi.fn(async () => 30874),
    waitForRsyncReady: vi.fn(async () => undefined),
    ...overrides,
  };
}

async function execGit(cwd: string, args: string[]): Promise<string> {
  const { execFile } = await vi.importActual<typeof import("node:child_process")>("node:child_process");
  const { promisify } = await import("node:util");
  const run = promisify(execFile);
  const { stdout } = await run("git", ["-C", cwd, ...args], {
    env: {
      ...process.env,
      GIT_AUTHOR_NAME: "Test",
      GIT_AUTHOR_EMAIL: "test@example.com",
      GIT_COMMITTER_NAME: "Test",
      GIT_COMMITTER_EMAIL: "test@example.com",
    },
  });
  return stdout.trim();
}

async function initSyncedRepo(): Promise<{ root: string; remoteDir: string; workspaceDir: string; head: string }> {
  const root = await fs.mkdtemp(path.join(os.tmpdir(), "anchor-quiesce-"));
  tempRoots.push(root);
  const remoteDir = path.join(root, "remote.git");
  const workspaceDir = path.join(root, "workspace");
  await fs.mkdir(remoteDir, { recursive: true });
  await fs.mkdir(workspaceDir, { recursive: true });
  await execGit(remoteDir, ["init", "--bare", "-b", "main"]);
  await execGit(workspaceDir, ["init", "-b", "main"]);
  await execGit(workspaceDir, ["remote", "add", "origin", remoteDir]);
  await fs.writeFile(path.join(workspaceDir, "README.md"), "hello\n");
  await execGit(workspaceDir, ["add", "README.md"]);
  await execGit(workspaceDir, ["commit", "-m", "initial"]);
  await execGit(workspaceDir, ["push", "-u", "origin", "main"]);
  const head = await execGit(workspaceDir, ["rev-parse", "HEAD"]);
  return { root, remoteDir, workspaceDir, head };
}

describe("anchor-only fast quiesce", () => {
  it("attests clean workspace anchor when HEAD matches remote HEAD and working tree is clean", async () => {
    const { workspaceDir, head } = await initSyncedRepo();
    await expect(inspectCleanWorkspaceAnchor(workspaceDir)).resolves.toEqual({
      commit: head,
      remoteCommit: head,
      clean: true,
      projectCommits: {},
    });
  });

  it("returns null on modified, untracked, or unpushed workspace state", async () => {
    const { workspaceDir } = await initSyncedRepo();

    await fs.writeFile(path.join(workspaceDir, "README.md"), "modified\n");
    await expect(inspectCleanWorkspaceAnchor(workspaceDir)).resolves.toBeNull();
    await execGit(workspaceDir, ["checkout", "--", "README.md"]);

    await fs.writeFile(path.join(workspaceDir, "untracked.txt"), "new\n");
    await expect(inspectCleanWorkspaceAnchor(workspaceDir)).resolves.toBeNull();
    await fs.rm(path.join(workspaceDir, "untracked.txt"));

    await fs.writeFile(path.join(workspaceDir, "README.md"), "local commit\n");
    await execGit(workspaceDir, ["add", "README.md"]);
    await execGit(workspaceDir, ["commit", "-m", "unpushed"]);
    await expect(inspectCleanWorkspaceAnchor(workspaceDir)).resolves.toBeNull();
  });

  it("returns null when a nested project repo under projects/ is dirty or unpushed", async () => {
    const { root, workspaceDir } = await initSyncedRepo();
    await fs.writeFile(path.join(workspaceDir, ".gitignore"), "projects/\n");
    await execGit(workspaceDir, ["add", ".gitignore"]);
    await execGit(workspaceDir, ["commit", "-m", "ignore projects"]);
    await execGit(workspaceDir, ["push", "origin", "main"]);

    const projectRemote = path.join(root, "proj.git");
    const projectDir = path.join(workspaceDir, "projects", "demo");
    await fs.mkdir(projectRemote, { recursive: true });
    await fs.mkdir(projectDir, { recursive: true });
    await execGit(projectRemote, ["init", "--bare", "-b", "main"]);
    await execGit(projectDir, ["init", "-b", "main"]);
    await execGit(projectDir, ["remote", "add", "origin", projectRemote]);
    await fs.writeFile(path.join(projectDir, "app.ts"), "export const x = 1;\n");
    await execGit(projectDir, ["add", "app.ts"]);
    await execGit(projectDir, ["commit", "-m", "init proj"]);
    await execGit(projectDir, ["push", "-u", "origin", "main"]);

    await expect(inspectCleanWorkspaceAnchor(workspaceDir)).resolves.toMatchObject({ clean: true });

    await fs.writeFile(path.join(projectDir, "dirty.ts"), "export const y = 2;\n");
    await expect(inspectCleanWorkspaceAnchor(workspaceDir)).resolves.toBeNull();
  });

  it("attests cleanWorkspaceAnchor on quiesce and skips flushLocalState on clean anchor-only flush", async () => {
    const anchor = { commit: "f".repeat(40), remoteCommit: "f".repeat(40), clean: true as const };
    const flushLocalState = vi.fn(async () => ({ ok: true, durationMs: 50, steps: [] }));
    const inspect = vi.fn(async () => anchor);
    const deps = mkDeps({
      inspectCleanWorkspaceAnchor: inspect,
      flushLocalState,
    });

    const quiesceBody = { migrationId: "fast-q-1", slug: "chris" };
    const qRes = mkResponse();
    await createQuiesceHandler(deps)(mkRequest(quiesceBody, "fast-q-1"), qRes.res, vi.fn());
    expect(qRes.getStatus()).toBe(200);
    expect(qRes.getBody()).toMatchObject({ drained: true, cleanWorkspaceAnchor: anchor });

    const flushBody = { migrationId: "fast-q-1", slug: "chris", reason: "migration-final", anchorOnly: true, expectedWorkspaceCommit: anchor.commit };
    const idle = vi.fn(async () => true);
    const fRes = mkResponse();
    await createFlushHandler(deps, idle)(mkRequest(flushBody, "fast-q-1"), fRes.res, vi.fn());
    expect(idle).toHaveBeenCalledExactlyOnceWith("chris");
    expect(fRes.getStatus()).toBe(200);
    expect(fRes.getBody()).toMatchObject({ ok: true, anchorOnly: true, workspaceAnchorCommit: anchor.commit });
    expect(flushLocalState).not.toHaveBeenCalled();

    inspect.mockResolvedValueOnce(null);
    const dirtyRes = mkResponse();
    await createFlushHandler(deps, idle)(mkRequest(flushBody, "fast-q-1"), dirtyRes.res, vi.fn());
    expect(dirtyRes.getStatus()).toBe(200);
    expect(dirtyRes.getBody()).toMatchObject({ ok: true, anchorOnly: false });
    expect(flushLocalState).toHaveBeenCalledTimes(1);

    idle.mockResolvedValueOnce(false);
    const busyRes = mkResponse();
    await createFlushHandler(deps, idle)(mkRequest(flushBody, "fast-q-1"), busyRes.res, vi.fn());
    expect(busyRes.getBody()).toMatchObject({ ok: true, anchorOnly: false });
    expect(flushLocalState).toHaveBeenCalledTimes(2);
  });

  it("omits workspace and git-metadata from rsync push on clean anchor-only final transfer and falls back when dirty", async () => {
    const stateRoot = await fs.mkdtemp(path.join(os.tmpdir(), "anchor-push-"));
    tempRoots.push(stateRoot);
    await fs.mkdir(path.join(stateRoot, "customers/chris"), { recursive: true });
    await fs.mkdir(path.join(stateRoot, "git-metadata/chris"), { recursive: true });
    await fs.mkdir(path.join(stateRoot, "agents/octogee-chris-coach"), { recursive: true });
    const anchor = { commit: "a".repeat(40), remoteCommit: "a".repeat(40), clean: true as const };
    const inspect = vi.fn(async () => anchor);
    const deps = mkDeps({
      adapter: mkAdapter({
        isIsolatedGateway: undefined,
        listExportPaths: vi.fn(async () => [
          { cwd: stateRoot, path: "customers/chris" },
          { cwd: stateRoot, path: "git-metadata/chris" },
          { cwd: stateRoot, path: "agents/octogee-chris-coach" },
        ]),
      }),
      inspectCleanWorkspaceAnchor: inspect,
    });

    const body = {
      migrationId: "fast-push-1",
      slug: "chris",
      mode: "final",
      rpcPhase: "push-rsync-state",
      targetHost: "10.0.0.2",
      targetPort: 30873,
      targetCertificatePem: "-----BEGIN CERTIFICATE-----\nZmFrZQ==\n-----END CERTIFICATE-----\n",
      transferUser: "migration",
      transferKey: "k".repeat(32),
      anchorOnly: true,
      workspaceAnchorCommit: anchor.commit,
    };

    spawnMock.mockImplementation(() => mkFakeChild({ exitCode: 0 }));
    const fastRes = mkResponse();
    await createPushRsyncStateHandler(deps)(mkRequest(body, "fast-push-1"), fastRes.res, vi.fn());
    expect(fastRes.getStatus()).toBe(200);
    expect(fastRes.getBody()).toMatchObject({ imported: true, anchorOnly: true, workspaceAnchorCommit: anchor.commit });
    const fastRsyncArgs = spawnMock.mock.calls.at(-1)![1] as string[];
    expect(fastRsyncArgs.some((arg) => arg.includes("agents/octogee-chris-coach"))).toBe(true);
    expect(fastRsyncArgs.some((arg) => arg.includes("customers/chris"))).toBe(false);
    expect(fastRsyncArgs.some((arg) => arg.includes("git-metadata/chris"))).toBe(false);

    inspect.mockResolvedValueOnce(null);
    const dirtyRes = mkResponse();
    await createPushRsyncStateHandler(deps)(mkRequest(body, "fast-push-1"), dirtyRes.res, vi.fn());
    expect(dirtyRes.getStatus()).toBe(200);
    expect(dirtyRes.getBody()).toMatchObject({ imported: true, anchorOnly: false });
    const dirtyRsyncArgs = spawnMock.mock.calls.at(-1)![1] as string[];
    expect(dirtyRsyncArgs.some((arg) => arg.includes("customers/chris"))).toBe(true);
    expect(dirtyRsyncArgs.some((arg) => arg.includes("git-metadata/chris"))).toBe(true);
  });

  it("preserves pre-synced workspace on anchor-only finish and rejects with 409 on anchor mismatch", async () => {
    const importDir = await fs.mkdtemp(path.join(os.tmpdir(), "anchor-finish-"));
    tempRoots.push(importDir);
    await fs.mkdir(path.join(importDir, "customers/chris"), { recursive: true });
    await fs.writeFile(path.join(importDir, "customers/chris/README.md"), "pre-synced\n");
    const anchorCommit = "9".repeat(40);
    const verifyTargetWorkspaceAnchor = vi.fn(async () => true);
    const deps = mkDeps({
      adapter: mkAdapter({ isIsolatedGateway: undefined, prepareImportDir: vi.fn(async () => importDir) }),
      verifyTargetWorkspaceAnchor,
    });

    const migrationId = "anchor-finish-1";
    spawnMock.mockReturnValueOnce(mkFakeChild());
    const prepBody = { migrationId, slug: "chris", mode: "final", rpcPhase: "prepare-rsync-import", transferUser: "migration", transferKey: "b".repeat(64) };
    const prepRes = mkResponse();
    await createPrepareRsyncImportHandler(deps)(mkRequest(prepBody, migrationId), prepRes.res, vi.fn());
    expect(prepRes.getStatus()).toBe(200);

    spawnMock.mockImplementation(() => mkFakeChild({ exitCode: 0 }));
    const finishBody = { migrationId, slug: "chris", mode: "final", rpcPhase: "finish-rsync-import", anchorOnly: true, workspaceAnchorCommit: anchorCommit };
    const okRes = mkResponse();
    await createFinishRsyncImportHandler(deps)(mkRequest(finishBody, migrationId), okRes.res, vi.fn());
    expect(okRes.getStatus()).toBe(200);
    expect(verifyTargetWorkspaceAnchor).toHaveBeenCalledWith("chris", importDir, anchorCommit, {});
    expect(await fs.readFile(path.join(importDir, "customers/chris/README.md"), "utf8")).toBe("pre-synced\n");

    const mismatchId = "anchor-finish-2";
    verifyTargetWorkspaceAnchor.mockResolvedValueOnce(false);
    spawnMock.mockReturnValueOnce(mkFakeChild());
    const prep2 = { migrationId: mismatchId, slug: "chris", mode: "final", rpcPhase: "prepare-rsync-import", transferUser: "migration", transferKey: "b".repeat(64) };
    await createPrepareRsyncImportHandler(deps)(mkRequest(prep2, mismatchId), mkResponse().res, vi.fn());
    const fin2 = { migrationId: mismatchId, slug: "chris", mode: "final", rpcPhase: "finish-rsync-import", anchorOnly: true, workspaceAnchorCommit: anchorCommit };
    const failRes = mkResponse();
    await createFinishRsyncImportHandler(deps)(mkRequest(fin2, mismatchId), failRes.res, vi.fn());
    expect(failRes.getStatus()).toBe(409);
    expect(failRes.getBody()).toMatchObject({ error: "workspace anchor mismatch" });
  });

  it("returns null on unsynced .blobs/ or gitignored workspace artifacts while allowing .system/", async () => {
    const { workspaceDir: workspace } = await initSyncedRepo();
    await fs.writeFile(path.join(workspace, ".gitignore"), ".system/\n.blobs/\nprojects/\n*.local\n");
    await execGit(workspace, ["add", ".gitignore"]);
    await execGit(workspace, ["commit", "-m", "gitignore"]);
    await execGit(workspace, ["push", "origin", "main"]);

    await fs.mkdir(path.join(workspace, ".system"), { recursive: true });
    await fs.writeFile(path.join(workspace, ".system/state.json"), "{}\n");
    const withSystemOnly = await inspectCleanWorkspaceAnchor(workspace);
    expect(withSystemOnly).not.toBeNull();

    await fs.mkdir(path.join(workspace, ".blobs"), { recursive: true });
    await fs.writeFile(path.join(workspace, ".blobs/photo.png"), "binary-blob");
    expect(await inspectCleanWorkspaceAnchor(workspace)).toBeNull();
    await fs.rm(path.join(workspace, ".blobs/photo.png"));

    await fs.writeFile(path.join(workspace, "scratch.local"), "ignored-user-artifact\n");
    expect(await inspectCleanWorkspaceAnchor(workspace)).toBeNull();
    await fs.rm(path.join(workspace, "scratch.local"));

    expect(await inspectCleanWorkspaceAnchor(workspace)).not.toBeNull();
  });

  it("verifies target projects/* commits and directory set on anchor-only finish, rejecting stale or missing projects with 409", async () => {
    const { workspaceDir: workspace, head: wsCommit } = await initSyncedRepo();
    const { workspaceDir: projRepo, remoteDir: projRemote, head: projCommitV1 } = await initSyncedRepo();
    await fs.writeFile(path.join(workspace, ".gitignore"), "projects/\n");
    await execGit(workspace, ["add", ".gitignore"]);
    await execGit(workspace, ["commit", "-m", "ignore projects"]);
    await execGit(workspace, ["push", "origin", "main"]);
    const syncedWsCommit = await execGit(workspace, ["rev-parse", "HEAD"]);
    expect(syncedWsCommit).not.toBe(wsCommit);

    await fs.mkdir(path.join(workspace, "projects"), { recursive: true });
    await execGit(path.join(workspace, "projects"), ["clone", projRemote, "app"]);
    const importDir = await fs.mkdtemp(path.join(os.tmpdir(), "anchor-target-proj-"));
    tempRoots.push(importDir);
    await fs.mkdir(path.join(importDir, "customers"), { recursive: true });
    await fs.cp(workspace, path.join(importDir, "customers/chris"), { recursive: true });

    await fs.writeFile(path.join(projRepo, "README.md"), "project v2\n");
    await execGit(projRepo, ["add", "README.md"]);
    await execGit(projRepo, ["commit", "-m", "v2"]);
    await execGit(projRepo, ["push", "origin", "main"]);
    await execGit(path.join(workspace, "projects/app"), ["pull", "--ff-only", "origin", "main"]);
    const projCommitV2 = await execGit(path.join(workspace, "projects/app"), ["rev-parse", "HEAD"]);
    expect(projCommitV2).not.toBe(projCommitV1);

    const sourceAnchor = await inspectCleanWorkspaceAnchor(workspace);
    expect(sourceAnchor).toEqual({
      commit: syncedWsCommit,
      remoteCommit: syncedWsCommit,
      clean: true,
      projectCommits: { app: projCommitV2 },
    });

    const deps = mkDeps({
      adapter: mkAdapter({ isIsolatedGateway: undefined, prepareImportDir: vi.fn(async () => importDir) }),
    });

    const staleId = "anchor-proj-stale";
    spawnMock.mockReturnValueOnce(mkFakeChild());
    await createPrepareRsyncImportHandler(deps)(
      mkRequest({ migrationId: staleId, slug: "chris", mode: "final", rpcPhase: "prepare-rsync-import", transferUser: "migration", transferKey: "b".repeat(64) }, staleId),
      mkResponse().res,
      vi.fn(),
    );
    const staleRes = mkResponse();
    await createFinishRsyncImportHandler(deps)(
      mkRequest({
        migrationId: staleId,
        slug: "chris",
        mode: "final",
        rpcPhase: "finish-rsync-import",
        anchorOnly: true,
        workspaceAnchorCommit: syncedWsCommit,
        workspaceAnchorProjectCommits: { app: projCommitV2 },
      }, staleId),
      staleRes.res,
      vi.fn(),
    );
    expect(staleRes.getStatus()).toBe(409);
    expect(staleRes.getBody()).toMatchObject({ error: "workspace anchor mismatch" });

    await execGit(path.join(importDir, "customers/chris/projects/app"), ["pull", "--ff-only", "origin", "main"]);
    const okId = "anchor-proj-ok";
    spawnMock.mockReturnValueOnce(mkFakeChild());
    await createPrepareRsyncImportHandler(deps)(
      mkRequest({ migrationId: okId, slug: "chris", mode: "final", rpcPhase: "prepare-rsync-import", transferUser: "migration", transferKey: "b".repeat(64) }, okId),
      mkResponse().res,
      vi.fn(),
    );
    spawnMock.mockImplementation(() => mkFakeChild({ exitCode: 0 }));
    const okRes = mkResponse();
    await createFinishRsyncImportHandler(deps)(
      mkRequest({
        migrationId: okId,
        slug: "chris",
        mode: "final",
        rpcPhase: "finish-rsync-import",
        anchorOnly: true,
        workspaceAnchorCommit: syncedWsCommit,
        workspaceAnchorProjectCommits: { app: projCommitV2 },
      }, okId),
      okRes.res,
      vi.fn(),
    );
    expect(okRes.getStatus()).toBe(200);

    const extraId = "anchor-proj-extra";
    spawnMock.mockReturnValueOnce(mkFakeChild());
    await createPrepareRsyncImportHandler(deps)(
      mkRequest({ migrationId: extraId, slug: "chris", mode: "final", rpcPhase: "prepare-rsync-import", transferUser: "migration", transferKey: "b".repeat(64) }, extraId),
      mkResponse().res,
      vi.fn(),
    );
    const extraRes = mkResponse();
    await createFinishRsyncImportHandler(deps)(
      mkRequest({
        migrationId: extraId,
        slug: "chris",
        mode: "final",
        rpcPhase: "finish-rsync-import",
        anchorOnly: true,
        workspaceAnchorCommit: syncedWsCommit,
        workspaceAnchorProjectCommits: {},
      }, extraId),
      extraRes.res,
      vi.fn(),
    );
    expect(extraRes.getStatus()).toBe(409);
    expect(extraRes.getBody()).toMatchObject({ error: "workspace anchor mismatch" });
  });

  it("authenticates HTTP ls-remote with Gitea HTTP token and fails closed on 401", async () => {
    const { workspaceDir, remoteDir, head } = await initSyncedRepo();
    const { spawn: realSpawn, execFileSync } = await vi.importActual<typeof import("node:child_process")>("node:child_process");
    const backendPath = path.join(execFileSync("git", ["--exec-path"], { encoding: "utf8" }).trim(), "git-http-backend");
    const expectedAuth = `Basic ${Buffer.from("ws-chris:tok-anchor-1", "utf8").toString("base64")}`;
    const authHeaders: Array<string | undefined> = [];
    const server = http.createServer((req, res) => {
      authHeaders.push(req.headers.authorization);
      if (req.headers.authorization !== expectedAuth) {
        res.writeHead(401, { "WWW-Authenticate": 'Basic realm="git"' });
        res.end("unauthorized");
        return;
      }
      const parsed = new URL(req.url ?? "/", "http://127.0.0.1");
      const backend = realSpawn(backendPath, [], {
        env: {
          ...process.env,
          GIT_PROJECT_ROOT: path.dirname(remoteDir),
          GIT_HTTP_EXPORT_ALL: "1",
          PATH_INFO: parsed.pathname,
          QUERY_STRING: parsed.search.slice(1),
          REQUEST_METHOD: req.method ?? "GET",
          CONTENT_TYPE: req.headers["content-type"] ?? "",
          CONTENT_LENGTH: req.headers["content-length"] ?? "",
          REMOTE_USER: "ws-chris",
        },
        stdio: ["pipe", "pipe", "pipe"],
      });
      req.pipe(backend.stdin);
      const chunks: Buffer[] = [];
      backend.stdout.on("data", (chunk: Buffer) => chunks.push(chunk));
      backend.on("close", () => {
        const raw = Buffer.concat(chunks);
        const sep = raw.indexOf("\r\n\r\n");
        const headerText = sep >= 0 ? raw.subarray(0, sep).toString("utf8") : "";
        const body = sep >= 0 ? raw.subarray(sep + 4) : raw;
        const headers: Record<string, string> = {};
        let status = 200;
        for (const line of headerText.split(/\r?\n/)) {
          const idx = line.indexOf(":");
          if (idx <= 0) continue;
          const name = line.slice(0, idx).trim();
          const value = line.slice(idx + 1).trim();
          if (name.toLowerCase() === "status") status = Number.parseInt(value, 10) || 200;
          else headers[name] = value;
        }
        res.writeHead(status, headers);
        res.end(body);
      });
    });
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    const port = (server.address() as { port: number }).port;
    const origin = `http://127.0.0.1:${port}`;
    try {
      await execGit(workspaceDir, ["remote", "set-url", "origin", `${origin}/${path.basename(remoteDir)}`]);
      await expect(inspectCleanWorkspaceAnchor(workspaceDir)).resolves.toBeNull();
      await expect(inspectCleanWorkspaceAnchor(workspaceDir, {
        giteaToken: {
          username: "ws-chris",
          token: "tok-anchor-1",
          authorizationHeader: expectedAuth,
          remoteBaseUrl: origin,
          expiresAt: Date.now() + 300_000,
        },
      })).resolves.toEqual({
        commit: head,
        remoteCommit: head,
        clean: true,
        projectCommits: {},
      });
      expect(authHeaders).toContain(undefined);
      expect(authHeaders).toContain(expectedAuth);

      // Stale cached HTTP token receives 401 -> workspace-anchor retries once with forceRefresh: true.
      const staleAuth = `Basic ${Buffer.from("ws-chris:tok-anchor-stale", "utf8").toString("base64")}`;
      const ensureSpy = vi.spyOn(brokeredGitHost, "ensureHttpToken").mockImplementation(
        async (_slug: string, opts?: { forceRefresh?: boolean }) => ({
          username: "ws-chris",
          token: opts?.forceRefresh ? "tok-anchor-1" : "tok-anchor-stale",
          authorizationHeader: opts?.forceRefresh ? expectedAuth : staleAuth,
          remoteBaseUrl: origin,
          expiresAt: Date.now() + 300_000,
        }),
      );
      try {
        authHeaders.length = 0;
        await expect(inspectCleanWorkspaceAnchor(workspaceDir, { slug: "chris" })).resolves.toEqual({
          commit: head,
          remoteCommit: head,
          clean: true,
          projectCommits: {},
        });
        expect(ensureSpy).toHaveBeenCalledWith("chris", undefined);
        expect(ensureSpy).toHaveBeenCalledWith("chris", { forceRefresh: true });
        expect(authHeaders).toEqual([staleAuth, expectedAuth]);
      } finally {
        ensureSpy.mockRestore();
      }
    } finally {
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  });
});
