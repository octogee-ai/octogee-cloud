import { afterEach, beforeEach, describe, expect, it } from "vitest";
import {
  DeliveryIntentReplacedError,
  WorkspaceStorageQuotaError,
  type ChatArtifactJob,
} from "../../index.js";
import { createHarness, dsn, type PlatformStateHarness } from "./fixtures/harness.js";

const NOW = 1_762_500_000_000;

describe.skipIf(!dsn)("PostgreSQL platform-api promotions (migration 29)", { timeout: 30_000 }, () => {
  let harness: PlatformStateHarness;

  beforeEach(async () => {
    harness = await createHarness();
  });

  afterEach(async () => {
    await harness.dispose();
  });

  it("round-trips workspace project and channel metadata and user appearance columns", async () => {
    await harness.store.users.records.create({ uid: "u1", createdAt: NOW });
    await harness.store.users.records.patch("u1", { displayName: "Ada", avatarObjectPath: "avatars/u1.jpg" });
    expect(await harness.store.users.records.get("u1")).toMatchObject({
      displayName: "Ada",
      avatarObjectPath: "avatars/u1.jpg",
    });
    await harness.store.users.records.patch("u1", { displayName: { clear: true }, avatarObjectPath: null });
    const cleared = await harness.store.users.records.get("u1");
    expect(cleared?.displayName).toBeUndefined();
    expect(cleared?.avatarObjectPath).toBeUndefined();

    await harness.store.workspaces.records.put({
      slug: "acme",
      id: "acme",
      ownerUid: "u1",
      ownerActive: true,
      mattermostTeamId: "team-acme",
      giteaOrgName: "acme",
      giteaRepoName: "acme-workspace",
      createdAt: NOW,
      updatedAt: NOW,
    });
    await harness.store.workspaces.projects.put({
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
      memberCount: 2,
      pendingDeletion: false,
      updatedAt: NOW,
    });
    expect(await harness.store.workspaces.projects.get("acme", "site")).toMatchObject({
      canvasFile: "HOME.md",
      recipe: { id: "vite" },
      previewSettings: { port: 5173 },
      memberCount: 2,
      pendingDeletion: false,
    });
    await harness.store.workspaces.projects.patch("acme", "site", {
      canvasFile: "README.md",
      recipe: "astro-static",
      memberCount: 5,
      pendingDeletion: true,
    });
    expect(await harness.store.workspaces.projects.get("acme", "site")).toMatchObject({
      canvasFile: "README.md",
      recipe: "astro-static",
      memberCount: 5,
      pendingDeletion: true,
    });

    const scope = { workspaceSlug: "acme", projectSlug: "site" };
    await harness.store.workspaces.channels.put({
      scope,
      channelId: "general",
      kind: "general",
      mattermostChannelId: "mm-ch-1",
      purpose: "Project updates",
      archivedAt: null,
      createdBy: "u1",
      createdAt: NOW,
    });
    expect(await harness.store.workspaces.channels.get(scope, "general")).toMatchObject({ purpose: "Project updates" });
    await harness.store.workspaces.channels.patch(scope, "general", { purpose: "New purpose" });
    expect(await harness.store.workspaces.channels.get(scope, "general")).toMatchObject({ purpose: "New purpose" });
  });

  it("persists chat artifact jobs, claimable lease queries, and atomic transactions", async () => {
    const job: ChatArtifactJob = {
      schemaVersion: 1,
      artifactId: "b".repeat(64),
      ownerUid: "u1",
      workspaceSlug: "acme",
      workspaceOwnerUid: "u1",
      request: {
        mattermostFileId: "f".repeat(26),
        channelId: "c".repeat(26),
        sourcePostId: "p".repeat(26),
        runRootPostId: "r".repeat(26),
        filename: "spec.pdf",
        mediaType: "application/pdf",
        byteLength: 2048,
      },
      status: "queued",
      attempt: 0,
      createdAt: "2026-07-13T12:00:00.000Z",
      updatedAt: "2026-07-13T12:00:00.000Z",
    };

    expect(await harness.store.chatArtifacts.createIfAbsent(job)).toEqual(job);
    expect(await harness.store.chatArtifacts.findClaimable("2026-07-13T12:00:01.000Z", 5)).toEqual([job.artifactId]);

    const claimed = await harness.store.chatArtifacts.transact(job.artifactId, (current) => ({
      ...current!,
      status: "processing",
      attempt: 1,
      lease: { workerId: "worker-1", tokenHash: "c".repeat(64), expiresAt: "2026-07-13T12:05:00.000Z" },
    }));
    expect(claimed.status).toBe("processing");
    expect(await harness.store.chatArtifacts.findClaimable("2026-07-13T12:04:59.000Z", 5)).toEqual([]);
    expect(await harness.store.chatArtifacts.findClaimable("2026-07-13T12:05:00.000Z", 5)).toEqual([job.artifactId]);
    expect(await harness.store.chatArtifacts.createIfAbsent({ ...job, status: "failed" })).toMatchObject({ status: "processing" });
    const foreign = { ...job, artifactId: "c".repeat(64), ownerUid: "u2" };
    await harness.store.chatArtifacts.createIfAbsent(foreign);
    await harness.store.jobs.deletions.create({
      deletionId: "delete-u1", uid: "u1", slug: "acme", version: 1, requestedAt: 1, eraseAfter: 2,
      status: "hibernating", cleanupContext: { chatArtifactIds: [job.artifactId] },
    });
    await harness.store.users.records.create({ uid: "u2", createdAt: NOW });
    await expect(harness.store.users.records.patch("u2", { slug: "acme" })).rejects.toThrow();
    await expect(harness.store.workspaces.records.put({
      slug: "acme", id: "acme", ownerUid: "u2", ownerActive: true,
      mattermostTeamId: null, giteaOrgName: null, giteaRepoName: null, createdAt: NOW, updatedAt: NOW,
    })).rejects.toThrow();
    expect(await harness.store.chatArtifacts.listForOwner("u1")).toEqual([claimed]);
    await expect(harness.store.chatArtifacts.findClaimable("2026-07-13T12:10:00.000Z", 5)).resolves.toEqual([foreign.artifactId]);
    await expect(harness.store.chatArtifacts.transact(job.artifactId, current => ({
      ...current!, attempt: 2,
    }))).rejects.toThrow("artifact job is not claimable");
    await harness.store.chatArtifacts.deleteForOwner("u1");
    await expect(harness.store.chatArtifacts.get(job.artifactId)).resolves.toBeNull();
    await expect(harness.store.chatArtifacts.createIfAbsent({ ...job, ownerUid: "u2" })).rejects.toThrow();
    await expect(harness.store.chatArtifacts.get(foreign.artifactId)).resolves.toEqual(foreign);
  });

  it("enforces workspace storage accounting reservations, rollbacks, and releases", async () => {
    const first = await harness.store.storageAccounting.reserve({
      slug: "acme",
      path: "a.bin",
      newSize: 700,
      manifestBytes: 0,
      manifestPathBytes: 0,
      limitBytes: 1_000,
    });
    await expect(harness.store.storageAccounting.reserve({
      slug: "acme",
      path: "a.bin",
      newSize: 100,
      manifestBytes: 700,
      manifestPathBytes: 700,
      limitBytes: 1_000,
    })).rejects.toThrow("already has a pending write");
    await harness.store.storageAccounting.finalize(first);

    await expect(harness.store.storageAccounting.reserve({
      slug: "acme",
      path: "b.bin",
      newSize: 400,
      manifestBytes: 700,
      manifestPathBytes: 0,
      limitBytes: 1_000,
    })).rejects.toBeInstanceOf(WorkspaceStorageQuotaError);

    const second = await harness.store.storageAccounting.reserve({
      slug: "acme",
      path: "b.bin",
      newSize: 300,
      manifestBytes: 700,
      manifestPathBytes: 0,
      limitBytes: 1_000,
    });
    await harness.store.storageAccounting.rollback(second);
    await harness.store.storageAccounting.release({ slug: "acme", path: "a.bin", removedBytes: 700 });

    const third = await harness.store.storageAccounting.reserve({
      slug: "acme",
      path: "c.bin",
      newSize: 950,
      manifestBytes: 0,
      manifestPathBytes: 0,
      limitBytes: 1_000,
    });
    expect(third.previousSize).toBe(0);
    await harness.store.storageAccounting.finalize(third);
  });

  it("reclaims stale pending workspace storage reservations and restores the committed quota delta", async () => {
    const committed = await harness.store.storageAccounting.reserve({
      slug: "stale-ws",
      path: "docs/a.md",
      newSize: 200,
      manifestBytes: 0,
      manifestPathBytes: 0,
      limitBytes: 1_000,
    });
    await harness.store.storageAccounting.finalize(committed);

    const crashed = await harness.store.storageAccounting.reserve({
      slug: "stale-ws",
      path: "docs/a.md",
      newSize: 900,
      manifestBytes: 200,
      manifestPathBytes: 200,
      limitBytes: 1_000,
    });

    await harness.pool.query(
      `UPDATE ${harness.schema}.workspace_storage_accounting_entries
       SET reserved_at = $1::bigint
       WHERE workspace_slug = 'stale-ws' AND path = 'docs/a.md'`,
      [Date.now() - 20 * 60 * 1000],
    );

    const reclaimed = await harness.store.storageAccounting.reserve({
      slug: "stale-ws",
      path: "docs/a.md",
      newSize: 300,
      manifestBytes: 200,
      manifestPathBytes: 200,
      limitBytes: 1_000,
    });
    expect(reclaimed.previousSize).toBe(200);
    await expect(harness.store.storageAccounting.finalize(crashed)).rejects.toThrow("lost before commit");

    await harness.store.storageAccounting.rollback(reclaimed);
    const { rows } = await harness.pool.query(
      `SELECT used_bytes FROM ${harness.schema}.workspace_storage_accounting WHERE workspace_slug = 'stale-ws'`,
    );
    expect(Number(rows[0]?.used_bytes)).toBe(200);
  });

  it("tracks project agent delivery intents with revision fencing and handoff generations", async () => {
    const target = { workspaceId: "acme", projectSlug: "site" };
    const opened = await harness.store.projectAgentDeliveryIntents.openIntent(target, "handoff", { startedAt: NOW });
    expect(opened).toMatchObject({ created: true, startedAt: NOW, postAttempted: false });

    const concurrent = await harness.store.projectAgentDeliveryIntents.openIntent(target, "handoff", { startedAt: NOW + 10 });
    expect(concurrent.created).toBe(false);

    await opened.update({ postAttempted: true, recoveryBefore: "p-1" });
    await expect(concurrent.update({ postAttempted: true })).rejects.toBeInstanceOf(DeliveryIntentReplacedError);

    await opened.update({ recoveryBefore: null });
    expect(await harness.store.projectAgentDeliveryIntents.readIntent(target, "handoff")).toEqual({
      startedAt: NOW,
      postAttempted: true,
      recoveryBefore: undefined,
    });

    const identity = { name: "Chip", emoji: "C", persona: "Calm" };
    await harness.store.projectAgentDeliveryIntents.writeHandoff(target, { message: "v2", identity, generation: 2 });
    await harness.store.projectAgentDeliveryIntents.writeHandoff(target, { message: "v1", identity, generation: 1 });
    expect(await harness.store.projectAgentDeliveryIntents.readHandoff(target)).toEqual({
      message: "v2",
      identity,
      generation: 2,
    });
  });

  it("deletes control sessions by attachmentId without removing other attachments", async () => {
    await harness.store.access.controlSessions.put({
      sessionHash: "s-att-1a",
      uid: "u1",
      gatewayId: "g1",
      createdAt: NOW,
      expiresAt: NOW + 10_000,
      attachmentId: "att-1",
      grant: {},
    });
    await harness.store.access.controlSessions.put({
      sessionHash: "s-att-1b",
      uid: "u1",
      gatewayId: "g1",
      createdAt: NOW,
      expiresAt: NOW + 10_000,
      attachmentId: "att-1",
      grant: {},
    });
    await harness.store.access.controlSessions.put({
      sessionHash: "s-att-2",
      uid: "u1",
      gatewayId: "g1",
      createdAt: NOW,
      expiresAt: NOW + 10_000,
      attachmentId: "att-2",
      grant: {},
    });

    await harness.store.access.controlSessions.deleteByAttachmentId("att-1");
    expect(await harness.store.access.controlSessions.get("s-att-1a")).toBeNull();
    expect(await harness.store.access.controlSessions.get("s-att-1b")).toBeNull();
    expect(await harness.store.access.controlSessions.get("s-att-2")).not.toBeNull();
  });
});
