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
  siblingAccess: { chat: false, git: "" },
  team: { present: false, channel: "" as "" | "public" | "self-private" | "invited-private", roles: "team_user" },
  deleteTeam: vi.fn(),
  retiredOrbit: false,
  logger: { info: vi.fn(), warn: vi.fn(), error: vi.fn() },
}));

function enforceMembershipTransactionOrdering(tx: PlatformStateTransaction): PlatformStateTransaction {
  const { records, members, projects, channels, projectMembers, projectMembershipGrants, projectMembershipTeams } = tx.workspaces;
  let wrote = false;
  function assertReadable(): void {
    if (wrote) throw new Error("Membership transaction attempted a read after its first write");
  }
  return {
    ...tx,
    workspaces: {
      ...tx.workspaces,
      records: { ...records, get: (...args) => { assertReadable(); return records.get(...args); } },
      members: { ...members, listForUid: (...args) => { assertReadable(); return members.listForUid(...args); } },
      projects: {
        ...projects,
        get: (...args) => { assertReadable(); return projects.get(...args); },
        patch: (...args) => { wrote = true; return projects.patch(...args); },
      },
      channels: { ...channels, get: (...args) => { assertReadable(); return channels.get(...args); } },
      projectMembers: {
        ...projectMembers,
        get: (...args) => { assertReadable(); return projectMembers.get(...args); },
        listForUid: (...args) => { assertReadable(); return projectMembers.listForUid(...args); },
        put: (...args) => { wrote = true; return projectMembers.put(...args); },
        delete: (...args) => { wrote = true; return projectMembers.delete(...args); },
      },
      projectMembershipGrants: {
        get: (workspace, project, uid, lock) => {
          if (lock) wrote = true;
          else assertReadable();
          return projectMembershipGrants.get(workspace, project, uid, lock);
        },
        listForTeam: (...args) => { assertReadable(); return projectMembershipGrants.listForTeam(...args); },
        listForProject: (...args) => { assertReadable(); return projectMembershipGrants.listForProject(...args); },
        create: (...args) => { wrote = true; return projectMembershipGrants.create(...args); },
        delete: (...args) => { wrote = true; return projectMembershipGrants.delete(...args); },
      },
      projectMembershipTeams: {
        get: (teamId, chatUserId, lock) => {
          if (lock) wrote = true;
          else assertReadable();
          return projectMembershipTeams.get(teamId, chatUserId, lock);
        },
        create: (...args) => { wrote = true; return projectMembershipTeams.create(...args); },
        delete: (...args) => { wrote = true; return projectMembershipTeams.delete(...args); },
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
const { mountPlatformProjectRoutes } = await import("../routes/internal/platform-api/projects.js");
const { platformStateStore } = await import("@octogee/core/identity/platform-state-store");
const { deleteProjectPlatformState, removeProjectPlatformRecords } = await import("../lib/project-platform-state.js");
const { retiredChannelName } = await import("../lib/mattermost-channel-name.js");
const { setStoredChannelArchived } = await import("../lib/channel-lifecycle.js");

const PROJECT = "workspaces/mira/projects/orbit";
const MEMBER = `${PROJECT}/members/teammate-1`;
const GRANT = "projectMembershipGrants/mira/orbit/teammate-1";
const PROJECT_URL = "/api/projects/mira/orbit";
const MEMBERS_URL = `${PROJECT_URL}/members`;
const SIBLING_PROJECT = "workspaces/mira/projects/tide";
const INTERNAL_PROJECT_URL = "/internal/platform/workspaces/mira/projects/orbit";
const SIBLING_MEMBERS_URL = "/api/projects/mira/tide/members";
const TEAM_MEMBER = "/teams/team-1/members/mm-teammate";
const TEAM_RECORD = "projectMembershipTeams/team-1/mm-teammate";
const TEAM_CHANNELS = "/users/mm-teammate/teams/team-1/channels?include_deleted=true";

installDocumentPresentation((path) => ({
  get: async () => ({ data: () => h.docs.get(path) }),
  update: async (fields) => { h.docs.set(path, { ...h.docs.get(path), ...fields }); },
  set: async () => {},
}));

function app(uid = "owner-1") {
  const server = express();
  server.use(express.json());
  server.use((req, _res, next) => { req.uid = uid; next(); });
  server.use("/api/projects", members, joinLeave);
  return server;
}

function internalApp(retireAgent = vi.fn(async () => {})) {
  const server = express();
  const router = express.Router();
  mountPlatformProjectRoutes(router, {
    store: platformStateStore,
    retireProjectAgentForDeletion: retireAgent,
    retireStoredChannel: vi.fn(async () => {}),
    deleteProjectRepo: vi.fn(async () => {}),
    deleteProjectPlatformState: removeProjectPlatformRecords,
  });
  server.use("/internal/platform", router);
  return server;
}

function hostChannel(id: string, project: string) {
  const name = projectChannelName("mira", project, "general");
  const retired = project === "orbit" && h.retiredOrbit;
  return {
    id, name: retired ? retiredChannelName(name, 1_800_000_000_000) : name,
    team_id: "team-1", type: "P", delete_at: retired ? 1_800_000_000_100 : 0, creator_id: "owner-mm",
  };
}

beforeEach(() => {
  vi.stubEnv("PROJECT_HOME_ENABLED", "true");
  h.docs.clear();
  h.retiredOrbit = false;
  h.access.chat = false;
  h.access.git = "";
  h.siblingAccess.chat = false;
  h.siblingAccess.git = "";
  h.team.present = false;
  h.team.channel = "";
  h.team.roles = "team_user";
  h.deleteTeam.mockReset().mockImplementation(async () => {
    h.team.present = false;
    h.team.channel = "";
    h.access.chat = false;
    h.siblingAccess.chat = false;
    return {};
  });
  h.docs.set("workspaces/mira", { id: "mira", ownerUid: "owner-1", mattermost: { teamId: "team-1" }, gitea: { orgName: "mira" } });
  h.docs.set(PROJECT, {
    ownerUid: "owner-1", visibility: "private", provisioningState: "active", giteaRepoName: "orbit",
  });
  h.docs.set(`${PROJECT}/channels/general`, { kind: "general", mattermost: { channelId: "channel-1" } });
  h.docs.set(SIBLING_PROJECT, {
    ownerUid: "owner-1", visibility: "private", provisioningState: "active", giteaRepoName: "tide",
  });
  h.docs.set(`${SIBLING_PROJECT}/channels/general`, { kind: "general", mattermost: { channelId: "channel-2" } });
  h.docs.set("users/teammate-1", {
    username: "teammate-account", provisioning: { openclaw: { slug: "teammate" } },
    mattermost: { userId: "mm-teammate" },
  });
  h.mmApi.mockReset().mockImplementation(async (path: string, method = "GET") => {
    if (path === "/users/mm-teammate") return { id: "mm-teammate", delete_at: 0 };
    if (path === TEAM_MEMBER) {
      if (method === "DELETE") return h.deleteTeam();
      if (h.team.present) return { team_id: "team-1", user_id: "mm-teammate", roles: h.team.roles, delete_at: 0 };
      throw Object.assign(new Error("MM API 404"), { status: 404 });
    }
    if (path === "/teams/team-1/members" && method === "POST") {
      h.team.present = true;
      return { team_id: "team-1", user_id: "mm-teammate", roles: h.team.roles, delete_at: 0 };
    }
    if (path === TEAM_CHANNELS) {
      return [
        ...(h.access.chat ? [hostChannel("channel-1", "orbit")] : []),
        ...(h.siblingAccess.chat ? [hostChannel("channel-2", "tide")] : []),
        { id: "default", name: "town-square", type: "O", team_id: "team-1", delete_at: 0 },
        ...(h.team.channel
          ? [{
            id: "custom", name: "custom", type: h.team.channel === "public" ? "O" : "P", team_id: "team-1", delete_at: 0,
            creator_id: h.team.channel === "invited-private" ? "someone-else" : "mm-teammate",
          }]
          : []),
      ];
    }
    for (const [id, project, access] of [["channel-1", "orbit", h.access], ["channel-2", "tide", h.siblingAccess]] as const) {
      if (path === `/channels/${id}` && method === "GET") return hostChannel(id, project);
      if (path === `/channels/${id}` && method === "DELETE") return {};
      if (path === `/channels/${id}/members` && method === "POST") {
        if (!h.team.present) throw new Error("Mattermost team membership is required before channel membership");
        access.chat = true;
        return {};
      }
      if (path === `/channels/${id}/members/mm-teammate`) {
        if (method === "DELETE") {
          access.chat = false;
          return {};
        }
        if (access.chat) return { user_id: "mm-teammate" };
        throw Object.assign(new Error("MM API 404"), { status: 404 });
      }
    }
    throw new Error(`unexpected ${method} ${path}`);
  });
  h.giteaApi.mockReset().mockImplementation(async (_org: string, path: string, method = "GET") => {
    for (const [project, repoId, access] of [["orbit", 1234, h.access], ["tide", 5678, h.siblingAccess]] as const) {
      if (path === project) return { id: repoId, full_name: `mira/${project}` };
      if (path === `${project}/collaborators/ws-teammate/permission`) return { permission: access.git };
      if (path !== `${project}/collaborators/ws-teammate`) continue;
      if (method === "PUT") access.git = "write";
      if (method === "DELETE") access.git = "";
      if (method === "GET" && !access.git) throw new Error("Gitea API 404");
      return null;
    }
    throw new Error(`unexpected ${method} ${path}`);
  });
});

afterEach(() => vi.unstubAllEnvs());

const dsn = process.env.OCTOGEE_TEST_POSTGRES_DSN;

function addTeammate(membersUrl: string) {
  return request(app()).post(membersUrl).send({ slug: "teammate" });
}

function removeTeammate(membersUrl: string) {
  return request(app()).delete(`${membersUrl}/teammate-1`);
}

async function settleConcurrentChange(send: () => request.Test) {
  const result = await send();
  if (result.status === 200) return;
  expect([409, 500]).toContain(result.status);
  await send().expect(200);
}

async function withMembershipPostgres(
  run: (state: PlatformStateStore, finishMigration: () => Promise<unknown>) => Promise<void>,
  through?: number,
) {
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
    await migratePlatformState(pool, { schema, through });
    const fixture = createDocumentFixtureStore(h.docs);
    const { revision: _workspaceRevision, ...workspace } = (await fixture.workspaces.records.get("mira"))!;
    await state.workspaces.records.put(workspace);
    for (const projectSlug of ["orbit", "tide"]) {
      const { revision: _projectRevision, ...project } = (await fixture.workspaces.projects.get("mira", projectSlug))!;
      const { revision: _channelRevision, ...channel } = (await fixture.workspaces.channels.get({
        workspaceSlug: "mira", projectSlug,
      }, "general"))!;
      await state.workspaces.projects.put(project);
      await state.workspaces.channels.put(channel);
    }
    await state.users.records.admit("teammate-1", { slug: "teammate", persona: null, createdAt: 1, provisioningStartedAt: 1 });
    await state.users.records.patch("teammate-1", { mattermostUserId: "mm-teammate" });
    h.postgres = state;

    await run(state, () => migratePlatformState(pool, { schema }));
  } finally {
    h.postgres = null;
    await state.close();
    await pool.query(`DROP SCHEMA IF EXISTS "${schema}" CASCADE`);
    await pool.end();
  }
}

it.skipIf(!dsn)("retains unattributed Mattermost team membership when revoking a pre-migration grant in PostgreSQL", async () => {
  await withMembershipPostgres(async (state, finishMigration) => {
    await state.workspaces.projectMembershipGrants.create({
      id: randomUUID(), workspaceSlug: "mira", projectSlug: "orbit", uid: "teammate-1",
      teamId: "team-1", chatUserId: "mm-teammate", channelId: "channel-1",
      repo: "orbit", repoId: "1234", gitUsername: "ws-teammate", manageChat: true, manageGit: true,
    });
    await state.workspaces.projectMembers.put({
      workspaceSlug: "mira", projectSlug: "orbit", uid: "teammate-1", role: "member", joinedAt: 1,
    });
    h.team.present = true;
    h.access.chat = true;
    h.access.git = "read";

    await finishMigration();
    const teamAccess = () => state.workspaces.projectMembershipTeams.get("team-1", "mm-teammate");
    expect(await teamAccess()).toMatchObject({ manageTeam: false });
    await removeTeammate(MEMBERS_URL).expect(200);

    expect(h.team.present).toBe(true);
    expect(h.deleteTeam).not.toHaveBeenCalled();
    expect(h.access).toEqual({ chat: false, git: "" });
    expect(await teamAccess()).toBeNull();
  }, 31);
});

it.skipIf(!dsn)("serializes concurrent projects' team grants and revocations in PostgreSQL", async () => {
  await withMembershipPostgres(async (state) => {
    await Promise.all([
      settleConcurrentChange(() => addTeammate(MEMBERS_URL)),
      settleConcurrentChange(() => addTeammate(SIBLING_MEMBERS_URL)),
    ]);
    const teamAccess = () => state.workspaces.projectMembershipTeams.get("team-1", "mm-teammate");
    expect(await teamAccess()).toMatchObject({ manageTeam: true });
    expect(h.mmApi.mock.calls.filter(([path, method]) => path === "/teams/team-1/members" && method === "POST")).toHaveLength(1);
    expect(h.access).toEqual({ chat: true, git: "write" });
    expect(h.siblingAccess).toEqual({ chat: true, git: "write" });
    expect(await state.workspaces.projectMembershipGrants.listForProject("mira", "orbit")).toHaveLength(1);
    await expect(state.workspaces.projects.delete("mira", "orbit")).rejects.toThrow();

    await removeTeammate(MEMBERS_URL).expect(200);
    expect(h.deleteTeam).not.toHaveBeenCalled();
    expect(h.team.present).toBe(true);
    expect(h.siblingAccess).toEqual({ chat: true, git: "write" });
    expect(await state.workspaces.projectMembers.get("mira", "tide", "teammate-1")).toMatchObject({ role: "member" });

    await Promise.all([
      settleConcurrentChange(() => removeTeammate(SIBLING_MEMBERS_URL)),
      settleConcurrentChange(() => addTeammate(MEMBERS_URL)),
    ]);
    expect(await teamAccess()).toMatchObject({ manageTeam: true });
    expect(h.team.present).toBe(true);
    expect(h.access).toEqual({ chat: true, git: "write" });
    expect(h.siblingAccess).toEqual({ chat: false, git: "" });

    await addTeammate(SIBLING_MEMBERS_URL).expect(200);
    h.deleteTeam.mockClear();
    await Promise.all([
      settleConcurrentChange(() => removeTeammate(MEMBERS_URL)),
      settleConcurrentChange(() => removeTeammate(SIBLING_MEMBERS_URL)),
    ]);
    expect(h.deleteTeam).toHaveBeenCalledTimes(1);
    expect(h.team.present).toBe(false);
    expect(await teamAccess()).toBeNull();
    expect(await state.workspaces.projectMembershipGrants.listForTeam("team-1", "mm-teammate")).toEqual([]);
    expect(await state.workspaces.projectMembers.listForUid("teammate-1")).toEqual([]);
    expect(h.access).toEqual({ chat: false, git: "" });
    expect(h.siblingAccess).toEqual({ chat: false, git: "" });
  });
});

it.skipIf(!dsn)("fences in-flight admission before retiring a project in PostgreSQL", async () => {
  await withMembershipPostgres(async (state) => {
    const inspectedRepo = Promise.withResolvers<void>();
    const finishInspection = Promise.withResolvers<void>();
    const getRepo = h.giteaApi.getMockImplementation()!;
    h.giteaApi.mockImplementationOnce(async (...args) => {
      inspectedRepo.resolve();
      await finishInspection.promise;
      return getRepo(...args);
    });

    const admission = addTeammate(MEMBERS_URL).then((result) => result);
    await inspectedRepo.promise;
    const retireAgent = vi.fn(async () => {
      expect(await state.workspaces.projects.get("mira", "orbit")).toMatchObject({ pendingDeletion: true });
      finishInspection.resolve();
      expect((await admission).status).toBe(409);
      expect(await state.workspaces.projectMembershipGrants.listForProject("mira", "orbit")).toEqual([]);
    });

    try {
      await request(internalApp(retireAgent)).delete(INTERNAL_PROJECT_URL).expect(204);
    } finally {
      finishInspection.resolve();
      await admission;
    }
    expect(retireAgent).toHaveBeenCalledOnce();
    expect(h.team.present).toBe(false);
    expect(h.access).toEqual({ chat: false, git: "" });
    expect(await state.workspaces.projects.get("mira", "orbit")).toBeNull();
  });
});

describe("stock project teammate membership", () => {
  it("grants an existing teammate access to a private project by canonical platform slug", async () => {
    await request(app("teammate-1")).post(`${PROJECT_URL}/join`).expect(403);
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(200, { success: true });

    expect(h.mmApi).toHaveBeenCalledWith("/teams/team-1/members", "POST", { team_id: "team-1", user_id: "mm-teammate" }, undefined, expect.any(AbortSignal));
    expect(h.mmApi).toHaveBeenCalledWith("/channels/channel-1/members", "POST", { user_id: "mm-teammate" }, undefined, expect.any(AbortSignal));
    expect(h.giteaApi).toHaveBeenCalledWith("mira", "orbit/collaborators/ws-teammate", "PUT", { permission: "write" }, expect.any(AbortSignal));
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
      expect(h.team.present).toBe(false);
      expect(h.docs.has(TEAM_RECORD)).toBe(false);
      expect(h.docs.has(GRANT)).toBe(false);
      return;
    }
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(200, { success: true });
    const member = h.docs.get(MEMBER);
    await request(app()).post(MEMBERS_URL).send({ slug: "teammate" }).expect(200, { success: true, alreadyMember: true });
    expect(h.docs.get(MEMBER)).toEqual(member);
    expect(h.docs.get(PROJECT)).toMatchObject({ memberCount: 2 });
    expect(h.access).toEqual({ chat: true, git: "write" });
  });

  it("preserves an independent collaborator and existing chat membership", async () => {
    h.team.present = true;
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
    expect(h.access).toEqual({ chat: true, git: "write" });

    await revoke().expect(200, { success: true });
    expect(h.access).toEqual({ chat: false, git: "" });
    expect(h.docs.has(MEMBER)).toBe(false);
    expect(h.docs.has(GRANT)).toBe(false);
    expect(h.docs.get(PROJECT)).toMatchObject({ memberCount: 1 });
  });
});

describe("Mattermost team prerequisites", () => {
  it("deletes a workflow-created team membership when its final project grant is revoked", async () => {
    await addTeammate(MEMBERS_URL).expect(200);
    expect(h.team.present).toBe(true);
    expect(h.docs.get(TEAM_RECORD)).toMatchObject({ manageTeam: true });

    await request(app("teammate-1")).post(`${PROJECT_URL}/leave`).expect(200);
    expect(h.deleteTeam).toHaveBeenCalledTimes(1);
    expect(h.team.present).toBe(false);
    expect(h.docs.has(TEAM_RECORD)).toBe(false);
    expect(h.docs.has(GRANT)).toBe(false);
  });

  it("preserves team membership that already existed before the first project grant", async () => {
    h.team.present = true;
    await addTeammate(MEMBERS_URL).expect(200);
    expect(h.docs.get(TEAM_RECORD)).toMatchObject({ manageTeam: false });

    await removeTeammate(MEMBERS_URL).expect(200);
    expect(h.team.present).toBe(true);
    expect(h.deleteTeam).not.toHaveBeenCalled();
    expect(h.mmApi.mock.calls.some(([path, method]) => path === "/teams/team-1/members" && method === "POST")).toBe(false);
    expect(h.access).toEqual({ chat: false, git: "" });
  });

  it.each(["public", "self-private"] as const)(
    "removes a workflow-created team membership despite a %s channel accessed through the team",
    async (channel) => {
      await addTeammate(MEMBERS_URL).expect(200);
      h.team.channel = channel;

      await removeTeammate(MEMBERS_URL).expect(200);
      expect(h.deleteTeam).toHaveBeenCalledTimes(1);
      expect(h.team.present).toBe(false);
    },
  );

  it.each(["private channel", "team admin role", "workspace membership", "untracked project membership"])(
    "preserves workflow-created team membership if the teammate later acquires independent %s",
    async (independentAccess) => {
      await addTeammate(MEMBERS_URL).expect(200);
      switch (independentAccess) {
        case "private channel":
          h.team.channel = "invited-private";
          break;
        case "team admin role":
          h.team.roles = "team_admin team_user";
          break;
        case "workspace membership":
          h.docs.set("workspaces/mira/members/teammate-1", { id: "teammate-1", role: "member", canonicalState: "active" });
          break;
        case "untracked project membership":
          h.docs.set(`${SIBLING_PROJECT}/members/teammate-1`, { id: "teammate-1", role: "member" });
          break;
      }

      await removeTeammate(MEMBERS_URL).expect(200);
      expect(h.team.present).toBe(true);
      expect(h.deleteTeam).not.toHaveBeenCalled();
      expect(h.access).toEqual({ chat: false, git: "" });
      expect(h.docs.has(MEMBER)).toBe(false);
    },
  );

  it.each(["rejected", "applied"] as const)(
    "retains the grant for retry when the final team deletion was %s but did not confirm success",
    async (outcome) => {
      await addTeammate(MEMBERS_URL).expect(200);
      const remove = h.deleteTeam.getMockImplementation()!;
      h.deleteTeam.mockImplementationOnce(async () => {
        if (outcome === "applied") await remove();
        throw Object.assign(new Error("MM API 503"), { status: 503 });
      });

      await removeTeammate(MEMBERS_URL).expect(500);
      expect(h.team.present).toBe(outcome === "rejected");
      expect(h.access).toEqual({ chat: false, git: "" });
      expect(h.docs.has(MEMBER)).toBe(true);
      expect(h.docs.has(GRANT)).toBe(true);
      expect(h.docs.get(TEAM_RECORD)).toMatchObject({ manageTeam: true });

      await removeTeammate(MEMBERS_URL).expect(200);
      expect(h.deleteTeam).toHaveBeenCalledTimes(outcome === "rejected" ? 2 : 1);
      expect(h.team.present).toBe(false);
      expect(h.docs.has(TEAM_RECORD)).toBe(false);
      expect(h.docs.has(GRANT)).toBe(false);
      expect(h.docs.has(MEMBER)).toBe(false);
    },
  );
});


describe("project deletion paths", () => {
  it("revokes tracked access before a raw member deletion and still removes untracked records", async () => {
    const rawDelete = () => request(internalApp()).delete(`${INTERNAL_PROJECT_URL}/members/teammate-1`);
    h.docs.set(MEMBER, { id: "teammate-1", role: "member" });
    await rawDelete().expect(204);
    expect(h.docs.has(MEMBER)).toBe(false);
    expect(h.mmApi).not.toHaveBeenCalled();

    await addTeammate(MEMBERS_URL).expect(200);
    await rawDelete().expect(204);
    expect(h.team.present).toBe(false);
    expect(h.access).toEqual({ chat: false, git: "" });
    expect(h.docs.has(MEMBER)).toBe(false);
    expect(h.docs.has(GRANT)).toBe(false);
  });

  it("blocks additions and drains only the deleting project's grant before retiring hosts", async () => {
    await addTeammate(MEMBERS_URL).expect(200);
    await addTeammate(SIBLING_MEMBERS_URL).expect(200);
    const retireAgent = vi.fn(async () => {
      expect(h.docs.get(PROJECT)).toMatchObject({ pendingDeletion: true });
      expect(h.access).toEqual({ chat: false, git: "" });
      expect(h.siblingAccess).toEqual({ chat: true, git: "write" });
      await addTeammate(MEMBERS_URL).expect(409);
    });

    await request(internalApp(retireAgent)).delete(INTERNAL_PROJECT_URL).expect(204);
    expect(retireAgent).toHaveBeenCalledOnce();
    expect(h.docs.has(PROJECT)).toBe(false);
    expect(h.docs.has(GRANT)).toBe(false);
    expect(h.team.present).toBe(true);
  });

  it("drains a retired project channel via the public product deletion helper", async () => {
    await addTeammate(MEMBERS_URL).expect(200);
    h.retiredOrbit = true;

    await deleteProjectPlatformState("mira", "orbit", { ownerUid: "owner-1", repoProvider: "gitea" });
    expect(h.team.present).toBe(false);
    expect(h.docs.has(PROJECT)).toBe(false);
    expect(h.docs.has(GRANT)).toBe(false);
  });

  it("leaves grants intact when a project channel is archived independently", async () => {
    await addTeammate(MEMBERS_URL).expect(200);
    await setStoredChannelArchived(`${PROJECT}/channels/general`, true);
    expect(h.team.present).toBe(true);
    expect(h.docs.has(GRANT)).toBe(true);
    expect(h.docs.get(PROJECT)).not.toHaveProperty("pendingDeletion");
  });
});
