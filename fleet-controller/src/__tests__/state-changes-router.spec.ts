import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import type {
  PlatformStateError,
  PlatformStateStore,
  PlatformUserRecord,
  Revision,
  Stored,
  UserAgentIdentity,
  WatchAggregate,
  WatchCursor,
  WatchEvent,
  WatchListener,
  WatchRequest,
  WatchSubscription,
  WorkspaceChannel,
  WorkspaceProject,
  WorkspaceRecord,
} from "@octogee/core/platform-state";
import { addAdminStateChangesRoutes, createStateChangeFeed } from "../state-changes-router.js";

const REV = "rev-1" as Revision;
const CURSOR = "cursor-1" as WatchCursor;

function createControlledWatchStore() {
  const listeners = new Map<WatchAggregate, WatchListener<WatchAggregate>>();
  const closeSpies = new Map<WatchAggregate, ReturnType<typeof vi.fn>>();
  const waiters = new Map<WatchAggregate, Array<() => void>>();

  const watch = (<A extends WatchAggregate>(
    req: WatchRequest<A>,
    listener: WatchListener<A>,
  ): WatchSubscription => {
    listeners.set(req.aggregate, listener as WatchListener<WatchAggregate>);
    const pending = waiters.get(req.aggregate);
    if (pending) {
      waiters.delete(req.aggregate);
      for (const resolve of pending) resolve();
    }
    let resolveClosed!: () => void;
    const closed = new Promise<void>((resolve) => {
      resolveClosed = resolve;
    });
    const close = vi.fn(async () => {
      listeners.delete(req.aggregate);
      resolveClosed();
    });
    closeSpies.set(req.aggregate, close);
    return { closed, close };
  }) as PlatformStateStore["watch"];

  return {
    store: { watch },
    async waitAttached(...aggregates: WatchAggregate[]) {
      await Promise.all(
        aggregates.map((aggregate) => {
          if (listeners.has(aggregate)) return Promise.resolve();
          return new Promise<void>((resolve) => {
            const list = waiters.get(aggregate) ?? [];
            list.push(resolve);
            waiters.set(aggregate, list);
          });
        }),
      );
    },
    emit<A extends WatchAggregate>(aggregate: A, event: WatchEvent<A>) {
      const listener = listeners.get(aggregate);
      if (!listener) throw new Error(`no listener attached for ${aggregate}`);
      void (listener as WatchListener<A>).onEvent(event);
    },
    fail(aggregate: WatchAggregate, error: PlatformStateError) {
      const listener = listeners.get(aggregate);
      if (!listener) throw new Error(`no listener attached for ${aggregate}`);
      listener.onError(error);
    },
    attached: () => [...listeners.keys()],
    closeSpies,
  };
}

function builderRecord(uid: string, slug: string): Stored<PlatformUserRecord> {
  return {
    uid,
    slug,
    mattermostUserId: null,
    admitted: true,
    persona: null,
    workspaceId: slug,
    role: "user",
    createdAt: 100,
    updatedAt: 100,
    provisioning: { status: "complete" },
    gateway: null,
    openclaw: { status: "complete" },
    agents: { agentIds: [], activatedAgents: [] },
    accountLifecycle: null,
    activationLease: null,
    fences: {},
    home: {},
    revision: REV,
  };
}

function workspaceRecord(slug: string, ownerUid: string): Stored<WorkspaceRecord> {
  return {
    slug,
    id: slug,
    ownerUid,
    ownerActive: true,
    mattermostTeamId: `team-${slug}`,
    giteaOrgName: slug,
    giteaRepoName: `${slug}-workspace`,
    createdAt: 100,
    updatedAt: 100,
    revision: REV,
  };
}

function projectRecord(workspaceSlug: string, projectSlug: string, ownerUid: string): Stored<WorkspaceProject> {
  return {
    workspaceSlug,
    projectSlug,
    ownerUid,
    ownerActive: true,
    giteaRepoName: `${workspaceSlug}-${projectSlug}`,
    provisioningState: "ready",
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
    updatedAt: 100,
    revision: REV,
  };
}

function channelRecord(workspaceSlug: string, projectSlug: string | null, channelId: string): Stored<WorkspaceChannel> {
  return {
    scope: { workspaceSlug, projectSlug },
    channelId,
    kind: projectSlug === null ? "general" : "project",
    mattermostChannelId: `mm-${channelId}`,
    archivedAt: null,
    createdBy: "u1",
    createdAt: 100,
    revision: REV,
  };
}

function agentIdentityRecord(uid: string): Stored<UserAgentIdentity> {
  return {
    uid,
    mattermostUserId: `mm-bot-${uid}`,
    createdAt: 100,
    updatedAt: 100,
    revision: REV,
  };
}

function makeApp(store: Pick<PlatformStateStore, "watch">, options?: { maxBufferSize?: number; epochId?: string }) {
  const app = express();
  const router = express.Router();
  const feed = addAdminStateChangesRoutes(router, {
    store,
    log: vi.fn(),
    options,
  });
  app.use("/api/admin", router);
  return { app, feed };
}

describe("GET /api/admin/state-changes", () => {
  it("validates aggregates, limit, and cursor query parameters", async () => {
    const controlled = createControlledWatchStore();
    const { app } = makeApp(controlled.store);

    const missing = await request(app).get("/api/admin/state-changes").expect(400);
    expect(missing.body.error).toBe("invalid_aggregates");

    const badAgg = await request(app)
      .get("/api/admin/state-changes?aggregates=builders,unknownAggregate")
      .expect(400);
    expect(badAgg.body.error).toBe("invalid_aggregates");

    const badLimitZero = await request(app)
      .get("/api/admin/state-changes?aggregates=builders&limit=0")
      .expect(400);
    expect(badLimitZero.body.error).toBe("invalid_limit");

    const badLimitMax = await request(app)
      .get("/api/admin/state-changes?aggregates=builders&limit=501")
      .expect(400);
    expect(badLimitMax.body.error).toBe("invalid_limit");

    const badCursor = await request(app)
      .get("/api/admin/state-changes?aggregates=builders&after=not-a-cursor")
      .expect(400);
    expect(badCursor.body.error).toBe("invalid_cursor");

    expect(controlled.attached()).toEqual([]);
  });

  it("paginates initial snapshots across supported aggregates and transitions seamlessly to incremental changes", async () => {
    const controlled = createControlledWatchStore();
    const { app, feed } = makeApp(controlled.store, { epochId: "ep1" });

    const page1Promise = request(app)
      .get("/api/admin/state-changes?aggregates=builders,workspaces,workspaceProjects,workspaceChannels,agentIdentities&limit=2")
      .expect(200)
      .then((res) => res);

    await controlled.waitAttached(
      "builders",
      "workspaces",
      "workspaceProjects",
      "workspaceChannels",
      "agentIdentities",
    );
    controlled.emit("builders", {
      kind: "snapshot",
      records: [builderRecord("u2", "bob"), builderRecord("u1", "alice")],
      cursor: CURSOR,
    });
    controlled.emit("workspaces", {
      kind: "snapshot",
      records: [workspaceRecord("alice", "u1")],
      cursor: CURSOR,
    });
    controlled.emit("workspaceProjects", {
      kind: "snapshot",
      records: [projectRecord("alice", "web", "u1")],
      cursor: CURSOR,
    });
    controlled.emit("workspaceChannels", {
      kind: "snapshot",
      records: [channelRecord("alice", null, "general"), channelRecord("alice", "web", "main")],
      cursor: CURSOR,
    });
    controlled.emit("agentIdentities", {
      kind: "snapshot",
      records: [agentIdentityRecord("u1")],
      cursor: CURSOR,
    });

    const page1 = await page1Promise;
    expect(page1.body.hasMore).toBe(true);
    expect(page1.body.items.map((item: { aggregate: string; key: string }) => `${item.aggregate}:${item.key}`)).toEqual([
      "builders:u1",
      "builders:u2",
    ]);

    const page2 = await request(app)
      .get(`/api/admin/state-changes?aggregates=builders,workspaces,workspaceProjects,workspaceChannels,agentIdentities&after=${encodeURIComponent(page1.body.nextCursor)}&limit=3`)
      .expect(200);
    expect(page2.body.hasMore).toBe(true);
    expect(page2.body.items.map((item: { aggregate: string; key: string }) => `${item.aggregate}:${item.key}`)).toEqual([
      "workspaces:alice",
      "workspaceProjects:alice/web",
      "workspaceChannels:alice/general",
    ]);

    const page3 = await request(app)
      .get(`/api/admin/state-changes?aggregates=builders,workspaces,workspaceProjects,workspaceChannels,agentIdentities&after=${encodeURIComponent(page2.body.nextCursor)}&limit=5`)
      .expect(200);
    expect(page3.body.hasMore).toBe(false);
    expect(page3.body.items.map((item: { aggregate: string; key: string }) => `${item.aggregate}:${item.key}`)).toEqual([
      "workspaceChannels:alice/web/main",
      "agentIdentities:u1",
    ]);
    expect(page3.body.nextCursor).toBe("c:ep1:0");

    controlled.emit("builders", {
      kind: "changes",
      changes: [
        { type: "modified", key: "u1", record: { ...builderRecord("u1", "alice"), updatedAt: 200 } },
        { type: "removed", key: "u2", record: null },
      ],
      cursor: CURSOR,
    });
    controlled.emit("workspaces", {
      kind: "changes",
      changes: [{ type: "added", key: "carol", record: workspaceRecord("carol", "u3") }],
      cursor: CURSOR,
    });

    const inc1 = await request(app)
      .get(`/api/admin/state-changes?aggregates=builders,workspaces&after=${encodeURIComponent(page3.body.nextCursor)}&limit=2`)
      .expect(200);
    expect(inc1.body.hasMore).toBe(true);
    expect(inc1.body.items).toEqual([
      expect.objectContaining({ aggregate: "builders", key: "u1", cursor: "c:ep1:1", deleted: false }),
      expect.objectContaining({ aggregate: "builders", key: "u2", cursor: "c:ep1:2", deleted: true, value: null }),
    ]);
    expect(inc1.body.nextCursor).toBe("c:ep1:2");

    const inc2 = await request(app)
      .get(`/api/admin/state-changes?aggregates=builders,workspaces&after=${encodeURIComponent(inc1.body.nextCursor)}&limit=10`)
      .expect(200);
    expect(inc2.body.hasMore).toBe(false);
    expect(inc2.body.items).toEqual([
      expect.objectContaining({ aggregate: "workspaces", key: "carol", cursor: "c:ep1:3", deleted: false }),
    ]);
    expect(inc2.body.nextCursor).toBe("c:ep1:3");

    const idle = await request(app)
      .get(`/api/admin/state-changes?aggregates=builders,workspaces&after=${encodeURIComponent(inc2.body.nextCursor)}&limit=10`)
      .expect(200);
    expect(idle.body).toEqual({ items: [], nextCursor: "c:ep1:3", hasMore: false });

    await feed.close();
  });

  it("signals snapshotRequired on unknown epoch, buffer eviction, or backend watch resync", async () => {
    const controlled = createControlledWatchStore();
    const { app, feed } = makeApp(controlled.store, { maxBufferSize: 2, epochId: "ep2" });

    const initPromise = request(app)
      .get("/api/admin/state-changes?aggregates=builders")
      .expect(200)
      .then((res) => res);
    await controlled.waitAttached("builders");
    controlled.emit("builders", { kind: "snapshot", records: [], cursor: CURSOR });
    const init = await initPromise;
    expect(init.body.nextCursor).toBe("c:ep2:0");

    const wrongEpoch = await request(app)
      .get("/api/admin/state-changes?aggregates=builders&after=c:other-epoch:0")
      .expect(200);
    expect(wrongEpoch.body).toEqual({
      items: [],
      nextCursor: null,
      hasMore: false,
      snapshotRequired: true,
    });

    controlled.emit("builders", {
      kind: "changes",
      changes: [
        { type: "added", key: "u1", record: builderRecord("u1", "a") },
        { type: "added", key: "u2", record: builderRecord("u2", "b") },
        { type: "added", key: "u3", record: builderRecord("u3", "c") },
      ],
      cursor: CURSOR,
    });

    const evicted = await request(app)
      .get("/api/admin/state-changes?aggregates=builders&after=c:ep2:0")
      .expect(200);
    expect(evicted.body).toEqual({
      items: [],
      nextCursor: null,
      hasMore: false,
      snapshotRequired: true,
    });

    const current = await request(app)
      .get("/api/admin/state-changes?aggregates=builders&after=c:ep2:1")
      .expect(200);
    expect(current.body.snapshotRequired).toBeUndefined();
    expect(current.body.items.map((item: { key: string }) => item.key)).toEqual(["u2", "u3"]);
    expect(current.body.nextCursor).toBe("c:ep2:3");

    controlled.emit("builders", { kind: "resync", reason: "cursor-expired" });
    const afterResync = await request(app)
      .get(`/api/admin/state-changes?aggregates=builders&after=${encodeURIComponent(current.body.nextCursor)}`)
      .expect(200);
    expect(afterResync.body).toEqual({
      items: [],
      nextCursor: null,
      hasMore: false,
      snapshotRequired: true,
    });

    await feed.close();
  });

  it("closes underlying watch subscriptions when feed.close() is called", async () => {
    const controlled = createControlledWatchStore();
    const feed = createStateChangeFeed(controlled.store, vi.fn(), { epochId: "ep3" });
    const q = feed.query({ aggregates: ["builders"], limit: 10 });
    await Promise.resolve();
    controlled.emit("builders", { kind: "snapshot", records: [], cursor: CURSOR });
    await q;
    await feed.close();
    expect(controlled.closeSpies.get("builders")).toHaveBeenCalledTimes(1);
  });
});
