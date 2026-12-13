import { describe, expect, it, vi } from "vitest";
import { gatewayRoot } from "@octogee/core-testing/admin-dry-run-app";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { installDefaultUserEntitlements } from "@octogee/shared/types/user-entitlements";
import { collectChannelBindings, loadSnapshot } from "./broker-user-snapshot.js";
import type { WorkspaceChannel } from "./platform-state/workspaces.js";

installDefaultUserEntitlements();

const GATEWAY_ID = "shared-blue";

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => {
    resolve = res;
  });
  return { promise, resolve };
}

function flushMicrotasks(): Promise<void> {
  return new Promise((resolve) => {
    setTimeout(resolve, 0);
  });
}

describe("collectChannelBindings", () => {
  it("loads per-project channels concurrently with bounded concurrency while preserving project order", async () => {
    const projectSlugs = Array.from({ length: 10 }, (_, i) => `p${String(i + 1).padStart(2, "0")}`);
    const seed: Record<string, Record<string, unknown>> = {
      "workspaces/alice/channels/general": { kind: "general", mattermost: { channelId: "ws-general" } },
    };
    for (const projectSlug of projectSlugs) {
      seed[`workspaces/alice/projects/${projectSlug}`] = { ownerUid: "uid-alice" };
      seed[`workspaces/alice/projects/${projectSlug}/channels/general`] = {
        kind: "general",
        mattermost: { channelId: `ch-${projectSlug}` },
      };
    }
    const store = createDocumentFixtureStore(seed);
    const originalList = store.workspaces.channels.list.bind(store.workspaces.channels);

    const gates = new Map<string, ReturnType<typeof deferred<WorkspaceChannel[]>>>();
    const started: string[] = [];
    let inFlight = 0;
    let maxInFlight = 0;

    store.workspaces.channels.list = async (scope) => {
      const result = await originalList(scope);
      if (scope.projectSlug === null) return result;
      const gate = deferred<WorkspaceChannel[]>();
      gates.set(scope.projectSlug, gate);
      started.push(scope.projectSlug);
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      try {
        return await gate.promise.then(() => result);
      } finally {
        inFlight -= 1;
      }
    };

    const collectedPromise = collectChannelBindings(store, "alice");
    await flushMicrotasks();

    expect(started).toHaveLength(8);
    expect(maxInFlight).toBe(8);

    for (const projectSlug of [...started].reverse()) {
      gates.get(projectSlug)!.resolve([]);
    }
    await flushMicrotasks();

    expect(started).toHaveLength(10);
    for (const projectSlug of projectSlugs.slice(8)) {
      gates.get(projectSlug)!.resolve([]);
    }

    const collected = await collectedPromise;
    expect(maxInFlight).toBe(8);
    expect(collected.bindings).toEqual([
      { scope: "workspace", kind: "general", channelId: "ws-general" },
      ...projectSlugs.map((projectId) => ({
        scope: "project" as const,
        projectId,
        kind: "general",
        channelId: `ch-${projectId}`,
      })),
    ]);
    expect(collected.projectMemberships).toEqual(
      projectSlugs.map((projectId) => ({ projectId, channelIds: [`ch-${projectId}`] })),
    );
  });

  it("supports both default project listing and preloaded projects", async () => {
    const store = createDocumentFixtureStore({
      "workspaces/alice/channels/general": { kind: "general", mattermost: { channelId: "ws-general" } },
      "workspaces/alice/projects/orbit": { ownerUid: "uid-alice" },
      "workspaces/alice/projects/orbit/channels/general": { kind: "general", mattermost: { channelId: "ch-orbit" } },
    });
    const listProjectsSpy = vi.spyOn(store.workspaces.projects, "list");

    const fromStore = await collectChannelBindings(store, "alice");
    expect(listProjectsSpy).toHaveBeenCalledTimes(1);

    const preloaded = await store.workspaces.projects.list("alice");
    listProjectsSpy.mockClear();

    const fromPreloaded = await collectChannelBindings(store, "alice", preloaded);
    expect(listProjectsSpy).not.toHaveBeenCalled();
    expect(fromPreloaded).toEqual(fromStore);
  });
});

describe("loadSnapshot", () => {
  it("queries workspaces.projects.list once per user and loads project channels concurrently in project order", async () => {
    const projectSlugs = ["alpha", "beta", "gamma", "delta"];
    const seed: Record<string, Record<string, unknown>> = {
      "users/uid-alice": {
        username: "alice",
        provisioning: {
          openclaw: {
            gatewayId: GATEWAY_ID,
            slug: "alice",
            status: "complete",
            agentIds: ["octogee-alice-coach"],
          },
        },
      },
      [`gateways/${GATEWAY_ID}`]: gatewayRoot(GATEWAY_ID, { liveRelease: 1 }),
      "workspaces/alice/channels/general": { kind: "general", mattermost: { channelId: "ws-general" } },
      "workspaces/alice/projects/alpha": { ownerUid: "uid-alice", giteaRepoName: "alice-alpha" },
      "workspaces/alice/projects/alpha/channels/general": { kind: "general", mattermost: { channelId: "ch-alpha" } },
      "workspaces/alice/projects/beta": {
        ownerUid: "uid-alice",
        giteaRepoName: "alice-beta",
        agent: { status: "ready" },
      },
      "workspaces/alice/projects/beta/channels/general": { kind: "general", mattermost: { channelId: "ch-beta" } },
      "workspaces/alice/projects/gamma": {
        ownerUid: "uid-alice",
        giteaRepoName: "alice-gamma",
        status: "archived",
        agent: { status: "ready" },
      },
      "workspaces/alice/projects/gamma/channels/general": { kind: "general", mattermost: { channelId: "ch-gamma" } },
      "workspaces/alice/projects/delta": { ownerUid: "uid-alice", giteaRepoName: "alice-delta" },
      "workspaces/alice/projects/delta/channels/general": { kind: "general", mattermost: { channelId: "ch-delta" } },
    };
    const store = createDocumentFixtureStore(seed);
    const listProjectsSpy = vi.spyOn(store.workspaces.projects, "list");

    const originalChannelsList = store.workspaces.channels.list.bind(store.workspaces.channels);
    const gates = new Map<string, ReturnType<typeof deferred<void>>>();
    const started: string[] = [];
    let inFlight = 0;
    let maxInFlight = 0;

    store.workspaces.channels.list = async (scope) => {
      const result = await originalChannelsList(scope);
      if (scope.projectSlug === null) return result;
      const gate = deferred<void>();
      gates.set(scope.projectSlug, gate);
      started.push(scope.projectSlug);
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      try {
        await gate.promise;
        return result;
      } finally {
        inFlight -= 1;
      }
    };

    const userRecord = await store.users.records.get("uid-alice");
    const gatewayData = await store.gateways.roots.get(GATEWAY_ID);
    expect(userRecord).not.toBeNull();
    expect(gatewayData).not.toBeNull();

    const snapshotPromise = loadSnapshot(
      {
        store,
        records: {
          userDocuments: {
            agent: async () => ({ name: "Alice Coach" }),
            projectRecipes: async () => new Map([["alpha", "static-site"]]),
          },
        },
      },
      userRecord!,
      { username: "alice", displayName: "Alice" },
      {
        gatewayId: GATEWAY_ID,
        gatewayData: gatewayData!,
        modelDials: {
          freeTierModelRef: "house/default",
          userAgentDefault: { primary: "house/default", fallbacks: [] },
        },
      },
    );

    await flushMicrotasks();

    expect(listProjectsSpy).toHaveBeenCalledTimes(1);
    expect(listProjectsSpy).toHaveBeenCalledWith("alice");
    expect(started).toHaveLength(projectSlugs.length);
    expect(maxInFlight).toBe(projectSlugs.length);

    for (const slug of [...started].reverse()) {
      gates.get(slug)!.resolve();
    }

    const snapshot = await snapshotPromise;
    expect(snapshot).not.toBeNull();
    expect(snapshot!.channels).toEqual([
      { scope: "workspace", kind: "general", channelId: "ws-general" },
      ...projectSlugs.map((projectId) => ({
        scope: "project" as const,
        projectId,
        kind: "general",
        channelId: `ch-${projectId}`,
      })),
    ]);
    expect(snapshot!.projects.map((p) => p.projectSlug)).toEqual(projectSlugs);
    expect(snapshot!.projects[0]?.recipe).toBe("static-site");
    expect(snapshot!.archivedProjectIds).toEqual(["gamma"]);
  });
});
