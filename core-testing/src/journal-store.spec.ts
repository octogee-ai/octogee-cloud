import { describe, expect, it } from "vitest";
import {
  DeliveryIntentReplacedError,
  FenceMismatchError,
  MalformedRecordError,
  MissingRecordError,
  UnsupportedOperationError,
  WorkspaceStorageQuotaError,
  type ChatArtifactJob,
  type SharedPoolScalerState,
} from "@octogee/core/platform-state";
import { createDocumentFixtureStore } from "./journal-store.js";

describe("journal fixture store user records", () => {
  it("creates a user record and keeps its fields when created again", async () => {
    const store = createDocumentFixtureStore(new Map());
    await store.users.records.create({ uid: "ada", createdAt: 1_000 });
    await store.users.records.patch("ada", { slug: "ada" });
    await store.users.records.create({ uid: "ada", createdAt: 2_000 });

    expect(await store.users.records.get("ada")).toMatchObject({ uid: "ada", createdAt: 2_000, slug: "ada" });
  });

  it("stores and clears a role through patch", async () => {
    const store = createDocumentFixtureStore(new Map());
    await store.users.records.create({ uid: "ada", createdAt: 1_000 });

    await store.users.records.patch("ada", { role: "admin" });
    expect(await store.users.records.getRole("ada")).toBe("admin");

    await store.users.records.patch("ada", { role: { clear: true } });
    expect(await store.users.records.getRole("ada")).toBeNull();
  });

  it("replaces the activated agents of a user", async () => {
    const store = createDocumentFixtureStore(new Map());
    await store.users.records.create({ uid: "ada", createdAt: 1_000 });

    await store.users.records.setActivatedAgents("ada", ["coach", "builder"]);
    await store.users.records.setActivatedAgents("ada", ["coach"]);

    expect((await store.users.records.get("ada"))?.agents.activatedAgents).toEqual(["coach"]);
  });

  it("admits a user with its slug, persona and a resolved provisioning start, keeping an earlier creation time", async () => {
    const store = createDocumentFixtureStore(new Map());
    await store.users.records.create({ uid: "ada", createdAt: 1_000 });

    await store.users.records.admit("ada", {
      slug: "ada",
      persona: { vibe: "calm", timeZone: "UTC" },
      createdAt: { serverNow: true },
      provisioningStartedAt: { serverNow: true },
    });

    const record = await store.users.records.get("ada");
    expect(record).toMatchObject({ slug: "ada", admitted: true, persona: { vibe: "calm", timeZone: "UTC" }, createdAt: 1_000 });
    expect(record?.provisioning.status).toBe("in_progress");
    expect(typeof record?.provisioning.startedAt).toBe("number");
  });

  it("refuses to admit a user twice or under another slug", async () => {
    const store = createDocumentFixtureStore(new Map());
    const admission = { persona: null, createdAt: 1, provisioningStartedAt: 2 };
    await store.users.records.create({ uid: "ada", createdAt: 1 });
    await store.users.records.patch("ada", { slug: "ada" });

    await expect(store.users.records.admit("ada", { ...admission, slug: "eve" })).rejects.toThrow(FenceMismatchError);
    await store.users.records.admit("ada", { ...admission, slug: "ada" });
    await expect(store.users.records.admit("ada", { ...admission, slug: "ada" })).rejects.toThrow(FenceMismatchError);
  });

  it("lists only admitted users, ordered by uid", async () => {
    const store = createDocumentFixtureStore(new Map());
    const admission = { persona: null, createdAt: 1, provisioningStartedAt: 2 };
    for (const uid of ["eve", "bob", "ada"]) await store.users.records.create({ uid, createdAt: 1 });
    await store.users.records.admit("eve", { ...admission, slug: "eve" });
    await store.users.records.admit("ada", { ...admission, slug: "ada" });

    expect((await store.users.records.listAdmitted()).map((record) => record.uid)).toEqual(["ada", "eve"]);
  });
});

describe("journal fixture store shared pool scaler state", () => {
  const REPLACEMENT = { sourceGatewayId: "shared-0", targetGatewayId: "shared-1", updatedAt: 1_000 };
  const state = (overrides: Partial<SharedPoolScalerState> = {}): SharedPoolScalerState => ({
    schemaVersion: 1, actionSequence: 4, lastActionAt: 1_000, replacements: [REPLACEMENT], lastAction: { decision: "drain" }, updatedAt: 1_000, ...overrides,
  });
  const scaler = (store = createDocumentFixtureStore(new Map())) => store.controllerState.sharedPoolScaler;
  const failure = (promise: Promise<unknown>) => promise.then(() => undefined, (error: unknown) => error);

  it("puts the first state only when absent, then replaces it only under a matching sequence", async () => {
    const repository = scaler();
    await repository.put(state({ actionSequence: 0 }), "absent");
    expect(await failure(repository.put(state(), "absent"))).toMatchObject({ constructor: FenceMismatchError, fence: "absent" });

    await repository.put({ schemaVersion: 1, actionSequence: 1, lastActionAt: 1_000, replacements: [] }, { actionSequence: 0 });
    const replaced = await repository.get();
    expect(replaced).toMatchObject({ actionSequence: 1, replacements: [] });
    expect(replaced).not.toHaveProperty("updatedAt");
    expect(await failure(repository.put(state(), { actionSequence: 0 }))).toMatchObject({
      constructor: FenceMismatchError, fence: "actionSequence", expected: 0, actual: 1,
    });
  });

  it("refuses to put over missing state without the absent fence, or to store state the parser rejects", async () => {
    const repository = scaler();
    expect(await failure(repository.put(state(), { actionSequence: 0 }))).toBeInstanceOf(MissingRecordError);
    expect(await failure(repository.put(state({ replacements: [REPLACEMENT, REPLACEMENT] }), "absent"))).toBeInstanceOf(MalformedRecordError);
    expect(await failure(repository.put(state({ actionSequence: -1 }), "absent"))).toBeInstanceOf(MalformedRecordError);
    expect(await repository.get()).toBeNull();
  });

  it("patches under the sequence fence, clears optional fields and refuses invalid or missing state", async () => {
    const repository = scaler();
    expect(await failure(repository.patch({ actionSequence: 1 }))).toBeInstanceOf(MissingRecordError);
    await repository.put(state(), "absent");

    await repository.patch({ replacements: [], actionSequence: 5, lastActionAt: 1_001 }, { actionSequence: 4 });
    await repository.patch({ lastAction: { clear: true }, updatedAt: { clear: true } });
    const patched = await repository.get();
    expect(patched).toMatchObject({ replacements: [], actionSequence: 5, lastActionAt: 1_001 });
    expect(patched).not.toHaveProperty("lastAction");

    expect(await failure(repository.patch({ actionSequence: 6 }, { actionSequence: 4 }))).toBeInstanceOf(FenceMismatchError);
    expect(await failure(repository.patch({ lastActionAt: { clear: true } }))).toBeInstanceOf(MalformedRecordError);
    expect((await repository.get())?.actionSequence).toBe(5);
  });

  it("advances the sequence exactly once per transaction when transactions run in turn", async () => {
    const store = createDocumentFixtureStore(new Map(), { serializeTransactions: true });
    await scaler(store).put(state(), "absent");
    const advance = () => store.transaction({ label: "scale" }, async (tx) => {
      const current = await tx.controllerState.sharedPoolScaler.get();
      await tx.controllerState.sharedPoolScaler.patch({ actionSequence: current!.actionSequence + 1 }, { actionSequence: current!.actionSequence });
    });

    await Promise.all([advance(), advance()]);
    expect((await scaler(store).get())?.actionSequence).toBe(6);
  });
});

describe("journal fixture store operations", () => {
  it("gives operations enqueued in separate transactions distinct ids", async () => {
    const store = createDocumentFixtureStore(new Map());
    const draft = { kind: "add-gateway", status: "pending", input: {}, createdAt: 1, createdBy: "test", updatedAt: 1 } as never;
    const enqueue = () => store.transaction({ label: "enqueue" }, (tx) => tx.journal.operations.enqueue(draft));

    const ids = [await enqueue(), await enqueue()];
    expect(new Set(ids).size).toBe(2);
    expect(await store.journal.operations.getMany(ids)).toHaveProperty("size", 2);
  });
});

describe("journal fixture store transactions", () => {
  const operation = (id: string) =>
    ({ id, kind: "add-gateway", status: "pending", input: {}, createdAt: 1, createdBy: "test", updatedAt: 1 }) as never;

  it("refuses a read after a write in one transaction, as PostgreSQL does, and commits nothing", async () => {
    const store = createDocumentFixtureStore(new Map());

    const attempt = store.transaction({ label: "write-then-read" }, async (tx) => {
      await tx.journal.operations.put(operation("op-1"));
      return tx.journal.operations.get("op-1");
    });

    await expect(attempt).rejects.toThrow(UnsupportedOperationError);
    await expect(attempt).rejects.toMatchObject({
      reason: "read-after-write",
      operation: "journal.operations.get",
      message: "postgresql platform state store cannot run journal.operations.get: read-after-write",
    });
    expect(await store.journal.operations.get("op-1")).toBeNull();
  });

  it("allows reads before writes, writes after writes, and a locking read after a write", async () => {
    const store = createDocumentFixtureStore(new Map());

    await store.transaction({ label: "reads-then-writes" }, async (tx) => {
      expect(await tx.journal.operations.get("op-1")).toBeNull();
      await tx.journal.operations.put(operation("op-1"));
      await tx.journal.operations.put(operation("op-2"));
      await tx.workspaces.projectMembershipTeams.get("team", "chat-user", "update");
    });

    expect(await store.journal.operations.getMany(["op-1", "op-2"])).toHaveProperty("size", 2);
  });

  it("refuses an operation that reads before it writes once the transaction has written", async () => {
    const store = createDocumentFixtureStore(new Map());

    const attempt = store.transaction({ label: "write-then-open-intent" }, async (tx) => {
      await tx.journal.operations.put(operation("op-1"));
      await tx.projectAgentDeliveryIntents.openIntent({ workspaceId: "acme", projectSlug: "site" }, "kickoff", { startedAt: 1 });
    });

    await expect(attempt).rejects.toMatchObject({ reason: "read-after-write", operation: "projectAgentDeliveryIntents.openIntent" });
  });
});

describe("journal fixture store platform-api promotions", () => {
  it("stores and patches workspace project and channel metadata and user appearance fields", async () => {
    const store = createDocumentFixtureStore(new Map());
    await store.users.records.create({ uid: "u1", createdAt: 100 });
    await store.users.records.patch("u1", { displayName: "Ada Lovelace", avatarObjectPath: "avatars/u1.jpg" });
    expect(await store.users.records.get("u1")).toMatchObject({
      displayName: "Ada Lovelace",
      avatarObjectPath: "avatars/u1.jpg",
    });

    await store.workspaces.projects.put({
      workspaceSlug: "acme",
      projectSlug: "site",
      ownerUid: "u1",
      ownerActive: true,
      giteaRepoName: "acme-site",
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: true,
      status: "active",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: null,
      repoSource: null,
      agent: null,
      canvasFile: "HOME.md",
      recipe: { id: "vite" },
      previewSettings: { port: 5173 },
      memberCount: 3,
      pendingDeletion: false,
      updatedAt: 100,
    });
    expect(await store.workspaces.projects.get("acme", "site")).toMatchObject({
      canvasFile: "HOME.md",
      recipe: { id: "vite" },
      previewSettings: { port: 5173 },
      memberCount: 3,
      pendingDeletion: false,
    });
    await store.workspaces.projects.patch("acme", "site", {
      canvasFile: "DOCS.md",
      memberCount: 4,
      pendingDeletion: true,
    });
    expect(await store.workspaces.projects.get("acme", "site")).toMatchObject({
      canvasFile: "DOCS.md",
      memberCount: 4,
      pendingDeletion: true,
    });

    const scope = { workspaceSlug: "acme", projectSlug: "site" };
    await store.workspaces.channels.put({
      scope,
      channelId: "general",
      kind: "general",
      mattermostChannelId: "mm-ch-1",
      purpose: "Project discussion",
      archivedAt: null,
      createdBy: "u1",
      createdAt: 100,
    });
    expect(await store.workspaces.channels.get(scope, "general")).toMatchObject({ purpose: "Project discussion" });
    await store.workspaces.channels.patch(scope, "general", { purpose: "Updated purpose" });
    expect(await store.workspaces.channels.get(scope, "general")).toMatchObject({ purpose: "Updated purpose" });
  });

  it("manages chat artifact jobs, claimable queries, and atomic transactions", async () => {
    const store = createDocumentFixtureStore(new Map());
    const baseJob: ChatArtifactJob = {
      schemaVersion: 1,
      artifactId: "a".repeat(64),
      ownerUid: "u1",
      workspaceSlug: "acme",
      workspaceOwnerUid: "u1",
      request: {
        mattermostFileId: "f".repeat(26),
        channelId: "c".repeat(26),
        sourcePostId: "p".repeat(26),
        runRootPostId: "r".repeat(26),
        filename: "report.pdf",
        mediaType: "application/pdf",
        byteLength: 1024,
      },
      status: "queued",
      attempt: 0,
      createdAt: "2026-07-13T12:00:00.000Z",
      updatedAt: "2026-07-13T12:00:00.000Z",
    };

    const created = await store.chatArtifacts.createIfAbsent(baseJob);
    expect(created).toEqual(baseJob);
    expect(await store.chatArtifacts.findClaimable("2026-07-13T12:00:01.000Z", 10)).toEqual([baseJob.artifactId]);

    const leased = await store.chatArtifacts.transact(baseJob.artifactId, (current) => ({
      ...current!,
      status: "processing",
      attempt: 1,
      lease: { workerId: "w-1", tokenHash: "h".repeat(64), expiresAt: "2026-07-13T12:05:00.000Z" },
    }));
    expect(leased.status).toBe("processing");
    expect(await store.chatArtifacts.findClaimable("2026-07-13T12:04:59.000Z", 10)).toEqual([]);
    expect(await store.chatArtifacts.findClaimable("2026-07-13T12:05:00.000Z", 10)).toEqual([baseJob.artifactId]);

    const repeat = await store.chatArtifacts.createIfAbsent({ ...baseJob, status: "failed" });
    expect(repeat.status).toBe("processing");
  });

  it("accounts for workspace storage reservations, quota limits, rollbacks, and releases", async () => {
    const store = createDocumentFixtureStore(new Map());
    const reservation = await store.storageAccounting.reserve({
      slug: "acme",
      path: "docs/a.png",
      newSize: 600,
      manifestBytes: 0,
      manifestPathBytes: 0,
      limitBytes: 1_000,
    });
    await expect(store.storageAccounting.reserve({
      slug: "acme",
      path: "docs/a.png",
      newSize: 100,
      manifestBytes: 600,
      manifestPathBytes: 600,
      limitBytes: 1_000,
    })).rejects.toThrow("already has a pending write");

    await store.storageAccounting.finalize(reservation);
    await expect(store.storageAccounting.reserve({
      slug: "acme",
      path: "docs/b.png",
      newSize: 500,
      manifestBytes: 600,
      manifestPathBytes: 0,
      limitBytes: 1_000,
    })).rejects.toBeInstanceOf(WorkspaceStorageQuotaError);

    const second = await store.storageAccounting.reserve({
      slug: "acme",
      path: "docs/b.png",
      newSize: 400,
      manifestBytes: 600,
      manifestPathBytes: 0,
      limitBytes: 1_000,
    });
    await store.storageAccounting.rollback(second);
    await store.storageAccounting.release({ slug: "acme", path: "docs/a.png", removedBytes: 600 });

    const fresh = await store.storageAccounting.reserve({
      slug: "acme",
      path: "docs/c.png",
      newSize: 900,
      manifestBytes: 0,
      manifestPathBytes: 0,
      limitBytes: 1_000,
    });
    expect(fresh.previousSize).toBe(0);
  });

  it("manages project agent delivery intents, optimistic fencing, and handoff generations", async () => {
    const store = createDocumentFixtureStore(new Map());
    const target = { workspaceId: "acme", projectSlug: "site" };
    expect(store.projectAgentDeliveryIntents.recordsIntents).toBe(true);

    const opened = await store.projectAgentDeliveryIntents.openIntent(target, "kickoff", { startedAt: 1_000 });
    expect(opened).toMatchObject({ created: true, startedAt: 1_000, postAttempted: false });

    const secondHandle = await store.projectAgentDeliveryIntents.openIntent(target, "kickoff", { startedAt: 2_000 });
    expect(secondHandle).toMatchObject({ created: false, startedAt: 1_000, postAttempted: false });

    await opened.update({ postAttempted: true, recoveryBefore: "cursor-1" });
    expect(await store.projectAgentDeliveryIntents.readIntent(target, "kickoff")).toEqual({
      startedAt: 1_000,
      postAttempted: true,
      recoveryBefore: "cursor-1",
    });
    await expect(secondHandle.update({ postAttempted: true })).rejects.toBeInstanceOf(DeliveryIntentReplacedError);

    await opened.update({ recoveryBefore: null });
    expect(await store.projectAgentDeliveryIntents.readIntent(target, "kickoff")).toEqual({
      startedAt: 1_000,
      postAttempted: true,
      recoveryBefore: undefined,
    });

    const identity = { name: "Chip", emoji: "C", persona: "Helpful" };
    await store.projectAgentDeliveryIntents.writeHandoff(target, { message: "v2", identity, generation: 2 });
    await store.projectAgentDeliveryIntents.writeHandoff(target, { message: "v1", identity, generation: 1 });
    expect(await store.projectAgentDeliveryIntents.readHandoff(target)).toEqual({
      message: "v2",
      identity,
      generation: 2,
    });
  });

  it("deletes control sessions matching a revoked attachmentId", async () => {
    const store = createDocumentFixtureStore(new Map());
    await store.access.controlSessions.put({
      sessionHash: "s1",
      uid: "u1",
      gatewayId: "g1",
      createdAt: 100,
      expiresAt: 1_000,
      attachmentId: "att-1",
      grant: {},
    });
    await store.access.controlSessions.put({
      sessionHash: "s2",
      uid: "u1",
      gatewayId: "g1",
      createdAt: 100,
      expiresAt: 1_000,
      attachmentId: "att-2",
      grant: {},
    });

    await store.access.controlSessions.deleteByAttachmentId("att-1");
    expect(await store.access.controlSessions.get("s1")).toBeNull();
    expect(await store.access.controlSessions.get("s2")).not.toBeNull();
  });

  it("round-trips workspace project recipes as string, object, or null", async () => {
    const store = createDocumentFixtureStore(new Map());
    await store.workspaces.projects.put({
      workspaceSlug: "acme",
      projectSlug: "site",
      ownerUid: "u1",
      ownerActive: true,
      giteaRepoName: "acme-site",
      provisioningState: "active",
      provisioningError: null,
      pendingVisibility: null,
      visibility: "private",
      checkoutEnabled: true,
      status: "active",
      archived: false,
      archivedAt: null,
      commercialLifecycleStatus: null,
      repoSource: null,
      agent: null,
      recipe: "astro-static",
      updatedAt: 100,
    });
    expect((await store.workspaces.projects.get("acme", "site"))?.recipe).toBe("astro-static");

    await store.workspaces.projects.patch("acme", "site", { recipe: { id: "vite-static", version: 2 } });
    expect((await store.workspaces.projects.get("acme", "site"))?.recipe).toEqual({ id: "vite-static", version: 2 });

    await store.workspaces.projects.patch("acme", "site", { recipe: null });
    expect((await store.workspaces.projects.get("acme", "site"))?.recipe).toBeNull();
  });
});
