import { randomUUID } from "node:crypto";
import express from "express";
import request from "supertest";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  createPlatformStatePool,
  createPostgresPlatformStateStore,
  migratePlatformState,
  type PlatformStateStore,
  type PlatformStateTransaction,
} from "@octogee/core/platform-state";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { projectChannelName } from "@octogee/shared/types/identity";
import { installDocumentPresentation } from "./helpers/project-presentation.js";

const h = vi.hoisted(() => ({
  docs: new Map<string, Record<string, unknown>>(),
  postgres: null as PlatformStateStore | null,
  mmApi: vi.fn(),
  giteaApi: vi.fn(),
  access: { chat: false, git: "" },
  logger: { info: vi.fn(), warn: vi.fn(), error: vi.fn() },
}));

function enforceMembershipTransactionOrdering(tx: PlatformStateTransaction): PlatformStateTransaction {
  const { records, projects, channels, projectMembers, projectMembershipGrants } = tx.workspaces;
  let wrote = false;
  function assertReadable(): void {
    if (wrote) throw new Error("Membership transaction attempted a read after its first write");
  }
  return {
    ...tx,
    workspaces: {
      ...tx.workspaces,
      records: { ...records, get: (...args) => { assertReadable(); return records.get(...args); } },
      projects: {
        ...projects,
        get: (...args) => { assertReadable(); return projects.get(...args); },
        patch: (...args) => { wrote = true; return projects.patch(...args); },
      },
      channels: { ...channels, get: (...args) => { assertReadable(); return channels.get(...args); } },
      projectMembers: {
        ...projectMembers,
        get: (...args) => { assertReadable(); return projectMembers.get(...args); },
        put: (...args) => { wrote = true; return projectMembers.put(...args); },
        delete: (...args) => { wrote = true; return projectMembers.delete(...args); },
      },
      projectMembershipGrants: {
        get: (workspace, project, uid, lock) => {
          if (lock) wrote = true;
          else assertReadable();
          return projectMembershipGrants.get(workspace, project, uid, lock);
        },
        create: (...args) => { wrote = true; return projectMembershipGrants.create(...args); },
        delete: (...args) => { wrote = true; return projectMembershipGrants.delete(...args); },
      },
    },
  };
}

vi.mock("@octogee/core/http/security", () => ({
  strictRateLimit: (_req: unknown, _res: unknown, next: () => void) => next(),
}));
vi.mock("@octogee/core/http/logging", () => ({ logger: h.logger }));
vi.mock("@octogee/core/identity/user-accounts", () => ({ userAccounts: () => ({ get: async () => ({}) }) }));
vi.mock("@octogee/core/identity/platform-state-store", async () => {
  const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
  const fixture = createDocumentFixtureStore(h.docs, { serializeTransactions: true });
  const transaction: PlatformStateStore["transaction"] = (options, run) =>
    fixture.transaction(options, (tx) => run(enforceMembershipTransactionOrdering(tx)));
  return {
    platformStateStore: new Proxy(fixture, {
      get: (target, property, receiver) => {
        if (!h.postgres && property === "transaction") return transaction;
        return Reflect.get(h.postgres ?? target, property, receiver);
      },
    }),
  };
});
vi.mock("../lib/mattermost.js", () => ({ mmApi: (...args: unknown[]) => h.mmApi(...args) }));
vi.mock("@octogee/core/git-host/gitea-client", () => ({ giteaApi: (...args: unknown[]) => h.giteaApi(...args) }));

const { default: members } = await import("../routes/projects/members.js");
const { default: joinLeave } = await import("../routes/projects/join-leave.js");

const PROJECT = "workspaces/mira/projects/orbit";
const MEMBER = `${PROJECT}/members/teammate-1`;
const GRANT = "projectMembershipGrants/mira/orbit/teammate-1";
const PROJECT_URL = "/api/projects/mira/orbit";
const MEMBERS_URL = `${PROJECT_URL}/members`;

installDocumentPresentation((path) => ({
  get: async () => ({ data: () => h.docs.get(path) }),
  update: async (fields) => { h.docs.set(path, { ...h.docs.get(path), ...fields }); },
}));

function app(uid = "owner-1") {
  const server = express();
  server.use(express.json());
  server.use((req, _res, next) => { req.uid = uid; next(); });
  server.use("/api/projects", members, joinLeave);
  return server;
}

beforeEach(() => {
  vi.stubEnv("PROJECT_HOME_ENABLED", "true");
  h.docs.clear();
  h.access.chat = false;
  h.access.git = "";
  h.docs.set("workspaces/mira", { id: "mira", ownerUid: "owner-1", mattermost: { teamId: "team-1" }, gitea: { orgName: "mira" } });
  h.docs.set(PROJECT, {
    ownerUid: "owner-1", visibility: "private", provisioningState: "active", giteaRepoName: "orbit",
  });
  h.docs.set(`${PROJECT}/channels/general`, { kind: "general", mattermost: { channelId: "channel-1" } });
  h.docs.set("users/teammate-1", {
    username: "teammate-account", provisioning: { openclaw: { slug: "teammate" } },
    mattermost: { userId: "mm-teammate" },
  });
  h.mmApi.mockReset().mockImplementation(async (path: string, method = "GET") => {
    if (path === "/users/mm-teammate") return { id: "mm-teammate", delete_at: 0 };
    if (path === "/teams/team-1/members/mm-teammate") throw Object.assign(new Error("MM API 404"), { status: 404 });
    if (path === "/teams/team-1/members" && method === "POST") return {};
    if (path === "/channels/channel-1" && method === "GET") {
      return { id: "channel-1", name: projectChannelName("mira", "orbit", "general"), team_id: "team-1", type: "P", delete_at: 0 };
    }
    if (path === "/channels/channel-1/members" && method === "POST") {
      h.access.chat = true;
      return {};
    }
    if (path === "/channels/channel-1/members/mm-teammate") {
      if (method === "DELETE") {
        h.access.chat = false;
        return {};
      }
      if (h.access.chat) return { user_id: "mm-teammate" };
      throw Object.assign(new Error("MM API 404"), { status: 404 });
    }
    throw new Error(`unexpected ${method} ${path}`);
  });
  h.giteaApi.mockReset().mockImplementation(async (_org: string, path: string, method = "GET") => {
    if (path === "orbit") return { id: 1234, full_name: "mira/orbit" };
    if (path === "orbit/collaborators/ws-teammate/permission") return { permission: h.access.git };
    if (path !== "orbit/collaborators/ws-teammate") throw new Error(`unexpected ${method} ${path}`);
    if (method === "PUT") h.access.git = "read";
    if (method === "DELETE") h.access.git = "";
    if (method === "GET" && !h.access.git) throw new Error("Gitea API 404");
    return null;
  });
});

afterEach(() => vi.unstubAllEnvs());

const dsn = process.env.OCTOGEE_TEST_POSTGRES_DSN;

it.skipIf(!dsn)("adds, retries and revokes membership through the real PostgreSQL repository", async () => {
  const url = new URL(dsn!);
  const schema = `project_grant_test_${randomUUID().replaceAll("-", "")}`;
  const pool = createPlatformStatePool({
    host: url.searchParams.get("host") ?? url.hostname,
    port: Number(url.port || 5432),
    database: decodeURIComponent(url.pathname.slice(1)),
    user: decodeURIComponent(url.username),
    password: decodeURIComponent(url.password),
    sslMode: "disable",
    poolMax: 2,
  }, { applicationName: "project-membership-route-test", logger: h.logger });
  const state = createPostgresPlatformStateStore({ pool, schema, logger: h.logger });
  try {
    await migratePlatformState(pool, { schema });
    const fixture = createDocumentFixtureStore(h.docs);
    const { revision: _workspaceRevision, ...workspace } = (await fixture.workspaces.records.get("mira"))!;
    const { revision: _projectRevision, ...project } = (await fixture.workspaces.projects.get("mira", "orbit"))!;
    const { revision: _channelRevision, ...channel } = (await fixture.workspaces.channels.get({
      workspaceSlug: "mira", projectSlug: "orbit",
    }, "general"))!;
    await state.workspaces.records.put(workspace);
    await state.workspaces.projects.put(project);
    await state.workspaces.channels.put(channel);
    await state.users.records.admit("teammate-1", { slug: "teammate", persona: null, createdAt: 1, provisioningStartedAt: 1 });
    await state.users.records.patch("teammate-1", { mattermostUserId: "mm-teammate" });
    h.postgres = state;

    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(200, { success: true });
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(200, { success: true, alreadyMember: true });
    expect(await state.workspaces.projectMembers.get("mira", "orbit", "teammate-1")).toMatchObject({ role: "member" });
    await request(app()).delete(`${MEMBERS_URL}/teammate-1`).expect(200, { success: true });
    expect(await state.workspaces.projectMembershipGrants.get("mira", "orbit", "teammate-1")).toBeNull();
    expect(h.access).toEqual({ chat: false, git: "" });
  } finally {
    h.postgres = null;
    await state.close();
    await pool.query(`DROP SCHEMA IF EXISTS "${schema}" CASCADE`);
    await pool.end();
  }
});

describe("stock project teammate membership", () => {
  it("grants an existing teammate access to a private project by canonical platform slug", async () => {
    await request(app("teammate-1")).post(`${PROJECT_URL}/join`).expect(403);
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(200, { success: true });

    expect(h.mmApi).toHaveBeenCalledWith("/teams/team-1/members", "POST", { team_id: "team-1", user_id: "mm-teammate" }, undefined, expect.any(AbortSignal));
    expect(h.mmApi).toHaveBeenCalledWith("/channels/channel-1/members", "POST", { user_id: "mm-teammate" }, undefined, expect.any(AbortSignal));
    expect(h.giteaApi).toHaveBeenCalledWith("mira", "orbit/collaborators/ws-teammate", "PUT", { permission: "read" }, expect.any(AbortSignal));
    expect(h.docs.get(MEMBER)).toMatchObject({ role: "member", joinedAt: expect.any(Number) });
    expect(h.docs.get(PROJECT)).toMatchObject({ memberCount: 2, visibility: "private" });
  });

  it("protects the stock mutation behind the feature flag and project owner", async () => {
    await request(app("teammate-1")).post(MEMBERS_URL).send({ slug: "teammate" }).expect(403);
    vi.stubEnv("PROJECT_HOME_ENABLED", "false");
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(404);

    expect(h.docs.has(MEMBER)).toBe(false);
    expect(h.giteaApi).not.toHaveBeenCalled();
    expect(h.mmApi).not.toHaveBeenCalled();
  });

  it("rejects invalid and unavailable teammates before changing access", async () => {
    await request(app()).post(MEMBERS_URL).send({ slug: "../teammate" }).expect(400);
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate-account" }).expect(404);
    h.docs.set("users/teammate-1", { username: "teammate" });
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(422);

    expect(h.mmApi).not.toHaveBeenCalled();
    expect(h.giteaApi).not.toHaveBeenCalled();
  });

  it("requires an active project and an active chat account", async () => {
    h.docs.set(PROJECT, { ...h.docs.get(PROJECT), provisioningState: "provisioning" });
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(409);
    expect(h.mmApi).not.toHaveBeenCalled();

    h.docs.set(PROJECT, { ...h.docs.get(PROJECT), provisioningState: "active" });
    h.mmApi.mockResolvedValueOnce({ id: "mm-teammate", delete_at: 1000 });
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(422);
    expect(h.mmApi.mock.calls.map(([path]) => path)).toEqual(["/users/mm-teammate"]);
    expect(h.giteaApi).not.toHaveBeenCalled();
    expect(h.docs.has(MEMBER)).toBe(false);
  });

  it.each(["retry", "delete"])("can %s durable partial project access after an interrupted add", async (recovery) => {
    h.giteaApi.mockImplementationOnce(async () => ({ id: 1234, full_name: "mira/orbit" }))
      .mockRejectedValueOnce(new Error("Gitea API 404"))
      .mockResolvedValueOnce({ id: 1234, full_name: "mira/orbit" })
      .mockRejectedValueOnce(new Error("Gitea API 404"))
      .mockRejectedValueOnce(new Error("Gitea API 503"));
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(500, {
      error: "Could not finish adding the teammate. Retry with the same slug or contact your operator to revoke partial access.",
    });
    expect(h.access).toEqual({ chat: true, git: "" });
    expect(h.docs.has(MEMBER)).toBe(false);
    expect(h.docs.get(GRANT)).toMatchObject({ manageChat: true, manageGit: true });

    if (recovery === "delete") {
      await request(app()).delete(`${MEMBERS_URL}/teammate-1`).expect(200, { success: true });
      expect(h.access).toEqual({ chat: false, git: "" });
      expect(h.docs.has(GRANT)).toBe(false);
      return;
    }
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(200, { success: true });
    const member = h.docs.get(MEMBER);
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(200, { success: true, alreadyMember: true });
    expect(h.docs.get(MEMBER)).toEqual(member);
    expect(h.docs.get(PROJECT)).toMatchObject({ memberCount: 2 });
    expect(h.access).toEqual({ chat: true, git: "read" });
  });

  it("preserves an independent collaborator and existing chat membership", async () => {
    h.access.chat = true;
    h.access.git = "write";

    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(200);
    expect(h.docs.get(GRANT)).toMatchObject({ manageChat: false, manageGit: false });
    vi.stubEnv("PROJECT_HOME_ENABLED", "false");
    await request(app()).delete(`${MEMBERS_URL}/teammate-1`).expect(200, { success: true });

    expect(h.access).toEqual({ chat: true, git: "write" });
    expect(h.docs.has(MEMBER)).toBe(false);
    expect(h.giteaApi.mock.calls.map((call) => call[2])).not.toContain("PUT");
    expect(h.giteaApi.mock.calls.map((call) => call[2])).not.toContain("DELETE");
  });

  it.each(["delete", "leave"])("keeps membership retryable until repo revocation succeeds on %s", async (mode) => {
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(200);
    const revoke = () => mode === "delete"
      ? request(app()).delete(`${MEMBERS_URL}/teammate-1`)
      : request(app("teammate-1")).post(`${PROJECT_URL}/leave`);
    h.giteaApi.mockRejectedValueOnce(new Error("Gitea API 503"));

    await revoke().expect(500);
    expect(h.docs.has(MEMBER)).toBe(true);
    expect(h.access).toEqual({ chat: true, git: "read" });

    await revoke().expect(200, { success: true });
    expect(h.access).toEqual({ chat: false, git: "" });
    expect(h.docs.has(MEMBER)).toBe(false);
    expect(h.docs.has(GRANT)).toBe(false);
    expect(h.docs.get(PROJECT)).toMatchObject({ memberCount: 1 });
  });
});
