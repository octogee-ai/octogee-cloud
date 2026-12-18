import { describe, it, expect, vi } from "vitest";
import type { FleetBrokerUserSnapshot } from "@octogee/shared/types/fleet-broker";
import {
  installUserEntitlements,
  staticUserEntitlements,
  userEntitlements,
  type ContextFilePolicy,
  type UserPolicy,
} from "@octogee/shared/types/user-entitlements";
import {
  byotSnapshotProjection,
  readByotSnapshotProjection,
  deriveSlug,
  mapUserDocToSnapshot,
  mapWorkspaceChannelDoc,
  mapProjectChannelDoc,
  mapProjectAgentState,
  collectStoredProjectAgentStates,
  collectArchivedAgentProjectIds,
  readAgentModelSelections,
  snapshotConfigFingerprint,
} from "./user-snapshot-mapping.js";
import { projectRestoreFromRecord, snapshotBaseFields } from "./broker-user-snapshot.js";
import type { WorkspaceProject } from "./platform-state/workspaces.js";
import type { PlatformUserRecord } from "./platform-state/users.js";
import { MalformedRecordError } from "./platform-state/errors.js";
import type { Revision } from "./platform-state/store.js";
import type { ModelCredentialRecord } from "./platform-state/users.js";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";

describe("deriveSlug", () => {
  it("prefers provisioning.openclaw.slug, falls back to username", () => {
    expect(deriveSlug("u", { provisioning: { openclaw: { slug: "fromOC" } }, username: "fromName" })).toBe("fromOC");
    expect(deriveSlug("u", { username: "fromName" })).toBe("fromName");
  });
  it("throws (identifiable message) when neither is set — orchestrator must not proceed", () => {
    expect(() => deriveSlug("u9", { tier: "pro" })).toThrow(
      /\[load:u9\] cannot derive slug/,
    );
  });
});

describe("mapUserDocToSnapshot — users/{uid} doc → UserSnapshot", () => {
  const ch: never[] = [];

  it("leaves BYOT off until the stored credential projection fills it in", () => {
    expect(mapUserDocToSnapshot("u", { username: "a", byotActive: true }, ch).byotActive).toBe(false);
  });

  it("ownerName fallback: displayName → username → slug", () => {
    expect(mapUserDocToSnapshot("u", { username: "acme", displayName: "Acme" }, ch).ownerName).toBe("Acme");
    expect(mapUserDocToSnapshot("u", { username: "acme" }, ch).ownerName).toBe("acme");
    expect(mapUserDocToSnapshot("u", { provisioning: { openclaw: { slug: "sluggy" } } }, ch).ownerName).toBe("sluggy");
  });

  it("defaults: gatewayId '', status '', agentIds [], repoUrl '', mattermostUserId null", () => {
    const s = mapUserDocToSnapshot("u", { username: "a" }, ch);
    expect(s.gatewayId).toBe("");
    expect(s.status).toBe("");
    expect(s.agentIds).toEqual([]);
    expect(s.repoUrl).toBe("");
    expect(s.mattermostUserId).toBeNull();
  });


  it("passes channels through unchanged and throws on no-slug", () => {
    const channels = [{ scope: "workspace" as const, kind: "general", channelId: "C1" }];
    expect(mapUserDocToSnapshot("u", { username: "a" }, channels).channels).toBe(channels);
    expect(() => mapUserDocToSnapshot("u2", {}, ch)).toThrow(/cannot derive slug/);
  });

  it("carries plan inputs only inside the bag and leaves an account without any with an empty one", () => {
    const snap = mapUserDocToSnapshot(
      "u",
      { username: "a", tier: "pro", selectedTier: "personal", subscription: { tier: "personal" } },
      ch,
    );
    for (const key of ["tier", "selectedTier", "subscription", "builderSubscription", "trialGrant", "signupOfferConvertedAt"]) {
      expect(key in snap).toBe(false);
    }
    expect(mapUserDocToSnapshot("u", { username: "a" }, ch).planInputs).toEqual({});
  });
});

describe("channel-doc shaping (workspaces/{slug} producer → UserSnapshot.channels consumer)", () => {
  it("workspace channel: requires mattermost.channelId; kind defaults to 'general'", () => {
    expect(mapWorkspaceChannelDoc({ kind: "files", mattermost: { channelId: "C1" } })).toEqual({
      scope: "workspace",
      kind: "files",
      channelId: "C1",
    });
    expect(mapWorkspaceChannelDoc({ mattermost: { channelId: "C2" } })).toEqual({
      scope: "workspace",
      kind: "general",
      channelId: "C2",
    });
    expect(mapWorkspaceChannelDoc({ kind: "files" })).toBeNull(); 
  });

  it("project channel: requires mattermost.channelId; carries projectId; kind defaults to 'default'", () => {
    expect(mapProjectChannelDoc("p1", { mattermost: { channelId: "C3" } })).toEqual({
      scope: "project",
      projectId: "p1",
      kind: "default",
      channelId: "C3",
    });
    expect(mapProjectChannelDoc("p1", { kind: "x" })).toBeNull();
  });
});

function credential(overrides: Partial<ModelCredentialRecord> = {}): ModelCredentialRecord {
  return {
    uid: "acme",
    active: true,
    provider: "anthropic",
    mode: "api_key",
    status: "active",
    reasonCode: "ok",
    secretName: "byok-acme-anthropic",
    fingerprint: "sk-ant...1234",
    keyHash: "hash",
    baseUrl: null,
    model: null,
    addedAt: 1,
    lastUsedAt: null,
    ...overrides,
  };
}

describe("byotSnapshotProjection — stored model credential → snapshot BYOT fields", () => {
  it("projects an active credential's provider, base URL and model into the mount snapshot", () => {
    expect(byotSnapshotProjection(credential({ provider: "openai", baseUrl: "https://x", model: "gpt-4o" }), {})).toEqual({
      byotActive: true,
      systemConfig: { byot: { provider: "openai", baseUrl: "https://x", model: "gpt-4o" } },
    });
  });

  it("treats an inactive credential as no BYOT at all", () => {
    expect(byotSnapshotProjection(credential({ active: false, status: "missing" }), {})).toEqual({ byotActive: false });
  });

  it("reports no BYOT and no system config when the user has no credential", () => {
    expect(byotSnapshotProjection(null, {})).toEqual({ byotActive: false });
  });

  it("reads the credential and picks from the platform store", async () => {
    const get = vi.fn(async () => ({ ...credential({ provider: "openai-codex", mode: "oauth" }), revision: "1" as Revision }));
    const list = vi.fn(async () => []);

    await expect(readByotSnapshotProjection({
      modelCredentials: { get, put: vi.fn(), delete: vi.fn() },
      agentModels: { list, put: vi.fn(), delete: vi.fn() },
    }, "acme")).resolves.toEqual({ byotActive: true, systemConfig: { byot: { provider: "openai-codex" } } });
    expect(get).toHaveBeenCalledWith("acme");
  });
});

describe("mapProjectAgentState", () => {
  it("maps a project agent with its minted secret", () => {
    expect(
      mapProjectAgentState(
        "orbit",
        { agent: { activationId: "activation-1", status: "provisioning" } },
        { mattermostUserId: "bot-1", personalToken: "pat-1" },
      ),
    ).toEqual({ projectId: "orbit", enabled: true, mmUserId: "bot-1", token: "pat-1", activationId: "activation-1", status: "provisioning" });
  });

  it("maps an unminted agent with null credentials", () => {
    expect(mapProjectAgentState("orbit", { agent: {} }, null)).toEqual({
      projectId: "orbit",
      enabled: true,
      mmUserId: null,
      token: null, activationId: null, status: null,
    });
  });

  it.each(["commercial", "project-status"])("projects an archived project's agent as retire-pending instead of runnable: %s", archive => {
    expect(
      mapProjectAgentState(
        "orbit",
        {
          agent: {},
          ...(archive === "commercial" ? { commercialLifecycle: { status: "archived" } } : { status: "archived" }),
        },
        { mattermostUserId: "bot-1", personalToken: "pat-1" },
      ),
    ).toEqual({
      projectId: "orbit",
      enabled: false,
      mmUserId: "bot-1",
      token: "pat-1", activationId: null, status: null,
    });
  });

  it("keeps an archived entry while a secret lingers (retire pending)", () => {
    expect(
      mapProjectAgentState("orbit", { agent: {}, commercialLifecycle: { status: "archived" } }, { mattermostUserId: "bot-1", personalToken: "pat-1" }),
    ).toEqual({ projectId: "orbit", enabled: false, mmUserId: "bot-1", token: "pat-1", activationId: null, status: null });
  });

  it("returns null when the project has no agent state at all (snapshot stays lean)", () => {
    expect(mapProjectAgentState("orbit", {}, null)).toBeNull();
    expect(mapProjectAgentState("orbit", { agent: {}, commercialLifecycle: { status: "archived" } }, null)).toBeNull();
  });

  it("treats a malformed agent shape and empty credentials as absent", () => {
    expect(mapProjectAgentState("orbit", { agent: "yes" }, null)).toBeNull();
    expect(
      mapProjectAgentState("orbit", { agent: {} }, { mattermostUserId: "", personalToken: "" }),
    ).toEqual({ projectId: "orbit", enabled: true, mmUserId: null, token: null, activationId: null, status: null });
  });
});

function projectAgentFixture(
  projects: Array<{ id: string; data: Record<string, unknown> }>,
  secrets: Record<string, Record<string, unknown>>,
) {
  return createDocumentFixtureStore({
    ...Object.fromEntries(projects.map((project) => [`workspaces/alice/projects/${project.id}`, { ownerUid: "uid-1", ...project.data }])),
    ...Object.fromEntries(Object.entries(secrets).map(([secretId, row]) => [`users/uid-1/secrets/${secretId}`, row])),
  });
}

describe("collectStoredProjectAgentStates: project agents", () => {
  it("collects live and retire-pending agents, skipping untouched projects", async () => {
    const store = projectAgentFixture(
      [
        { id: "orbit", data: { agent: {} } },
        { id: "plain", data: {} },
        { id: "old", data: { agent: {}, commercialLifecycle: { status: "archived" } } },
      ],
      {
        "projectAgentMattermost-orbit": { mmUserId: "bot-1", personalToken: "pat-1" },
        "projectAgentMattermost-old": { mmUserId: "bot-2", personalToken: "pat-2" },
      },
    );

    const states = await collectStoredProjectAgentStates(store, "uid-1", "alice");

    expect(states).toEqual([
      { projectId: "orbit", enabled: true, mmUserId: "bot-1", token: "pat-1", activationId: null, status: null },
      { projectId: "old", enabled: false, mmUserId: "bot-2", token: "pat-2", activationId: null, status: null },
    ]);
  });

  it("accepts partial project identities without quarantining the bot", async () => {
    const store = projectAgentFixture([
      { id: "dispatch", data: { agent: { status: "ready", activationId: "act-1", identity: { name: "Octo", persona: "Dispatch helper" } } } },
      { id: "avataronly", data: { agent: { status: "ready", activationId: "act-2", identity: {} } } },
    ], {
      "projectAgentMattermost-dispatch": { mmUserId: "bot-dispatch", personalToken: "pat-dispatch" },
      "projectAgentMattermost-avataronly": { mmUserId: "bot-avatar", personalToken: "pat-avatar" },
    });

    const states = await collectStoredProjectAgentStates(store, "uid-1", "alice");
    expect(states).toEqual([
      { projectId: "dispatch", enabled: true, mmUserId: "bot-dispatch", token: "pat-dispatch", status: "ready", activationId: "act-1", identity: { name: "Octo", emoji: "", persona: "Dispatch helper" } },
      { projectId: "avataronly", enabled: true, mmUserId: "bot-avatar", token: "pat-avatar", status: "ready", activationId: "act-2" },
    ]);
  });

  it("quarantines a malformed identity without blocking healthy projects or retiring its bot", async () => {
    const error = vi.spyOn(console, "error").mockImplementation(() => {});
    const store = projectAgentFixture([
      { id: "broken", data: { agent: { identity: { name: "   ", emoji: 7 }, kickoff: { status: "pending" } } } },
      { id: "healthy", data: { agent: { identity: { name: "Chip", emoji: "⛳", persona: "Caddie" } } } },
    ], {
      "projectAgentMattermost-broken": { mmUserId: "bot-broken", personalToken: "pat-broken" },
      "projectAgentMattermost-healthy": { mmUserId: "bot-healthy", personalToken: "pat-healthy" },
    });
    try {
      const states = await collectStoredProjectAgentStates(store, "uid-1", "alice");
      expect(states).toHaveLength(2);
      expect(states[0]).toEqual({ projectId: "broken", enabled: true, mmUserId: "bot-broken", token: "pat-broken", status: "error", activationId: null });
      expect(states[1]).toMatchObject({ projectId: "healthy", identity: { name: "Chip", emoji: "⛳", persona: "Caddie" } });
      expect(JSON.parse(String(error.mock.calls[0][0]))).toMatchObject({ severity: "ERROR", message: "Project agent identity rejected", projectId: "broken", error: "Invalid project agent identity" });
    } finally { error.mockRestore(); }
  });

  it("drops fully-settled archived agents (no secret left)", async () => {
    const store = projectAgentFixture([{ id: "old", data: { agent: {}, commercialLifecycle: { status: "archived" } } }], {});

    expect(await collectStoredProjectAgentStates(store, "uid-1", "alice")).toEqual([]);
  });

  it("fails closed on a malformed project agent secret", async () => {
    const store = projectAgentFixture([{ id: "orbit", data: { agent: {} } }], {
      "projectAgentMattermost-orbit": { mmUserId: 7, personalToken: "pat-1" },
    });

    await expect(collectStoredProjectAgentStates(store, "uid-1", "alice")).rejects.toBeInstanceOf(MalformedRecordError);
  });
});

describe("collectArchivedAgentProjectIds", () => {
  it("names the owner's archived projects that have an agent, whatever their bot credential", async () => {
    const store = createDocumentFixtureStore({
      "workspaces/alice/projects/live": { ownerUid: "uid-1", agent: {}, status: "building" },
      "workspaces/alice/projects/paused": { ownerUid: "uid-1", agent: {}, status: "building", commercialLifecycle: { status: "archived" } },
      "workspaces/alice/projects/shelved": { ownerUid: "uid-1", agent: {}, status: "archived" },
      "workspaces/alice/projects/plain": { ownerUid: "uid-1", status: "archived" },
      "workspaces/alice/projects/shared": { ownerUid: "uid-2", agent: {}, status: "archived" },
    });

    expect((await collectArchivedAgentProjectIds(store, "uid-1", "alice")).sort()).toEqual(["paused", "shelved"]);
  });
});

describe("collectStoredProjectAgentStates", () => {
  it("maps project records from the store the same way as project documents", async () => {
    const store = createDocumentFixtureStore({
      "workspaces/alice/projects/orbit": { ownerUid: "uid-1", agent: { activationId: "a1", status: "ready" }, status: "building", repoSource: { provider: "github", repo: "acme/orbit" } },
      "workspaces/alice/projects/plain": { ownerUid: "uid-1", status: "building" },
      "workspaces/alice/projects/old": { ownerUid: "uid-1", agent: {}, status: "building", commercialLifecycle: { status: "archived" } },
      "users/uid-1/secrets/projectAgentMattermost-orbit": { mmUserId: "bot-1", personalToken: "pat-1" },
      "users/uid-1/secrets/projectAgentMattermost-old": { mmUserId: "bot-2", personalToken: "pat-2" },
      "users/uid-1/secrets/projectAgentMattermost-gone": { mmUserId: "bot-3", personalToken: "pat-3" },
    });

    const states = await collectStoredProjectAgentStates(store, "uid-1", "alice");

    expect(states).toEqual(expect.arrayContaining([
      expect.objectContaining({ projectId: "orbit", enabled: true, mmUserId: "bot-1", token: "pat-1", activationId: "a1", status: "ready" }),
      expect.objectContaining({ projectId: "old", enabled: false, mmUserId: "bot-2" }),
      expect.objectContaining({ projectId: "gone", enabled: false, mmUserId: "bot-3" }),
    ]));
    expect(states).toHaveLength(3);
    expect(states.find((state) => state.projectId === "plain")).toBeUndefined();
  });
});

describe("collectStoredProjectAgentStates: orphaned secrets (deleted projects)", () => {
  it("emits a retire-pending state for a projectAgentMattermost-* secret whose project doc is gone", async () => {
    const store = projectAgentFixture([], {
      "projectAgentMattermost-ghost": { mmUserId: "bot-ghost", personalToken: "pat-ghost" },
      coachMattermost: { personalToken: "default-agent-pat" },
    });

    const states = await collectStoredProjectAgentStates(store, "uid-1", "alice");

    expect(states).toEqual([
      { projectId: "ghost", enabled: false, mmUserId: "bot-ghost", token: "pat-ghost", activationId: null, status: null },
    ]);
  });
});

describe("agent-model selections ride the snapshot regardless of byot state", () => {
  const AGENT_MODELS = {
    "octogee-acme-coach": {
      primary: "platform-openrouter/z-ai/glm-5.2",
      fallbacks: ["anthropic/claude-haiku-4-5"],
    },
  };

  it("projects agentModels alongside an active credential", () => {
    expect(byotSnapshotProjection(credential(), AGENT_MODELS).systemConfig)
      .toEqual({ byot: { provider: "anthropic" }, agentModels: AGENT_MODELS });
  });

  it("projects agentModels even when no credential is active (platform user picks)", () => {
    expect(byotSnapshotProjection(null, AGENT_MODELS).systemConfig).toEqual({ agentModels: AGENT_MODELS });
    expect(byotSnapshotProjection(credential({ active: false }), AGENT_MODELS).systemConfig).toEqual({ agentModels: AGENT_MODELS });
  });

  it("reads a user's agent model picks from the platform store", async () => {
    const list = vi.fn(async () => [
      { uid: "acme", agentId: "octogee-acme-coach", primary: "platform-openrouter/z-ai/glm-5.2", fallbacks: ["anthropic/claude-haiku-4-5"], updatedAt: 1, revision: "1" as Revision },
    ]);

    await expect(readAgentModelSelections({ agentModels: { list, put: vi.fn(), delete: vi.fn() } }, "acme")).resolves.toEqual(AGENT_MODELS);
    expect(list).toHaveBeenCalledWith("acme");
  });
});

describe("wire-resolved entitlements on snapshots and fingerprints", () => {
  const HOUSE_ONLY_POLICY: UserPolicy = {
    modelAccess: "house_only",
    spendWeekUsd: 1,
    spendWindowUsd: 1,
    toolAccess: false,
    houseFallback: true,
  };
  const CUSTOM_CONTEXT_POLICY: ContextFilePolicy = {
    templateKey: "compact",
    removedFiles: ["BOOTSTRAP.md"],
  };

  function wireSnapshot(overrides: Partial<FleetBrokerUserSnapshot> = {}): FleetBrokerUserSnapshot {
    return {
      uid: "u1",
      slug: "alice",
      contextTemplateKey: "default",
      planInputs: {},
      gatewayId: "gw-1",
      status: "complete",
      agentIds: [],
      repoUrl: "",
      mattermostUserId: null,
      customerMmUserId: null,
      channels: [],
      projects: [],
      ownerName: "Alice",
      email: "alice@example.com",
      displayName: "Alice",
      lastName: "",
      photoURL: "",
      persona: null,
      coachToken: "pat",
      coachMmUserId: "mm-coach",
      ...overrides,
    };
  }

  it("stamps resolvedPolicy and contextFilePolicy in snapshotBaseFields and mapUserDocToSnapshot", () => {
    const previous = userEntitlements();
    installUserEntitlements({
      ...staticUserEntitlements,
      pickInputs: (source) => ({ tier: source.tier }),
      policy: () => HOUSE_ONLY_POLICY,
      contextFilePolicy: () => CUSTOM_CONTEXT_POLICY,
    });
    try {
      const mapped = mapUserDocToSnapshot("u1", { username: "alice", tier: "starter" }, []);
      expect(mapped.resolvedPolicy).toEqual(HOUSE_ONLY_POLICY);
      expect(mapped.contextFilePolicy).toEqual(CUSTOM_CONTEXT_POLICY);

      const userRecord = {
        uid: "u1",
        slug: "alice",
        role: "member",
        gateway: { gatewayId: "gw-1", gatewayClass: "shared", assignmentEpoch: 1 },
        openclaw: { status: "complete", greeting: null },
        agents: { agentIds: [] },
        provisioning: { gitRepoUrl: "" },
        mattermostUserId: null,
        persona: null,
        fences: {},
        accountLifecycle: null,
      } as unknown as PlatformUserRecord;

      const base = snapshotBaseFields(userRecord, { username: "alice", tier: "starter" }, "alice");
      expect(base.resolvedPolicy).toEqual(HOUSE_ONLY_POLICY);
      expect(base.contextFilePolicy).toEqual(CUSTOM_CONTEXT_POLICY);
    } finally {
      installUserEntitlements(previous);
    }
  });

  it("snapshotConfigFingerprint hashes wire-supplied resolvedPolicy and contextFilePolicy under staticUserEntitlements", () => {
    const previous = userEntitlements();
    installUserEntitlements(staticUserEntitlements);
    try {
      const base = snapshotConfigFingerprint(wireSnapshot());
      const withPolicy = snapshotConfigFingerprint(wireSnapshot({ resolvedPolicy: HOUSE_ONLY_POLICY }));
      const withContextPolicy = snapshotConfigFingerprint(wireSnapshot({ contextFilePolicy: CUSTOM_CONTEXT_POLICY }));

      expect(withPolicy).not.toBe(base);
      expect(withContextPolicy).not.toBe(base);
      expect(withPolicy).not.toBe(withContextPolicy);
    } finally {
      installUserEntitlements(previous);
    }
  });
});

describe("projectRestoreFromRecord", () => {
  const project: WorkspaceProject = {
    workspaceSlug: "alice", projectSlug: "camp", ownerUid: "u-alice", ownerActive: true,
    giteaRepoName: "camp", giteaRepoId: 42, provisioningState: "active", provisioningError: null,
    pendingVisibility: null, visibility: "private", checkoutEnabled: null, status: "building",
    archived: false, archivedAt: null, commercialLifecycleStatus: "active", repoSource: null, agent: null, updatedAt: 1,
  };

  it("binds a project checkout to the project's repository ID", () => {
    expect(projectRestoreFromRecord(project, undefined)).toMatchObject({ giteaRepoName: "camp", giteaRepoId: 42 });
  });

  it("leaves a checkpoint checkout unbound because it lives in a different repository", () => {
    const workingCopyId = "0123456789abcdef0123456789abcdef";
    const restore = projectRestoreFromRecord({
      ...project,
      repoSource: {
        provider: "github", owner: "octo", repo: "app",
        workingCopy: { id: workingCopyId, repositoryId: 7, baseBranch: "main", baseCommit: "a".repeat(40), ready: true },
      },
    }, undefined);

    expect(restore.giteaRepoName).toBe(`github_checkpoint_${workingCopyId}`);
    expect(restore).not.toHaveProperty("giteaRepoId");
  });
});
