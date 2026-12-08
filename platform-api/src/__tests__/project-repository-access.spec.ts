import express from "express";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { createPlatformStateApiRoutes } from "../routes/internal/platform-state-api.js";
import { dispatch } from "./in-process-http.js";

const request = {
  method: "GET",
  path: "/internal/platform/workspaces/alice/projects/demo/repository-access?ownerUid=u-bob",
} as const;

async function fixture(isProduct = true) {
  const store = createDocumentFixtureStore({
    "users/u-alice": { username: "alice", provisioning: { openclaw: { slug: "alice" } } },
    "users/u-bob": { username: "bob", provisioning: { openclaw: { slug: "bob" } } },
  });
  await store.workspaces.projects.put({
    workspaceSlug: "alice", projectSlug: "demo", ownerUid: "u-alice", ownerActive: true,
    giteaRepoName: "demo", giteaRepoId: 42, provisioningState: "active", provisioningError: null,
    pendingVisibility: null, visibility: "private", checkoutEnabled: true, status: "active",
    archived: false, archivedAt: null, commercialLifecycleStatus: "active",
    repoSource: null, agent: null, updatedAt: 100,
  });
  await store.workspaces.projects.patch("alice", "demo", { giteaRepoId: 42 });
  const app = express();
  app.use((req, _res, next) => {
    req.boundTenant = { kind: "platform", actor: isProduct ? "product-api" : "fleet-controller" };
    next();
  });
  app.use("/internal/platform", createPlatformStateApiRoutes({ store }));
  vi.stubEnv("GITEA_TOKEN", "test-platform-credential");
  const fetch = vi.fn<typeof globalThis.fetch>();
  vi.stubGlobal("fetch", fetch);
  return { store, app, fetch };
}

function nativeRepo(push: boolean, id = 42, name = "demo"): Response {
  return Response.json({ id, name, owner: { login: "alice" }, permissions: { admin: false, push, pull: true } });
}

afterEach(() => {
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
});

describe("project repository access", () => {
  it.each([["u-alice", "ws-alice", 17], ["u-bob", "ws-bob", 21]])(
    "uses the recorded owner %s for effective repository code permission",
    async (ownerUid, accountLogin, accountId) => {
      const { store, app, fetch } = await fixture();
      await store.workspaces.projects.patch("alice", "demo", { ownerUid });
      fetch.mockImplementation(async (input, init) => {
        expect(init?.method).toBe("GET");
        expect(new Headers(init?.headers).get("Sudo")).toBe(accountLogin);
        return new URL(String(input)).pathname.endsWith("/user")
          ? Response.json({ login: accountLogin, id: accountId })
          : nativeRepo(true);
      });
      expect(await dispatch(app, request)).toMatchObject({
        status: 200, body: { ownerUid, accountLogin, accountId, repositoryId: 42, repoOwner: "alice", repoName: "demo", canWrite: true },
      });
      expect(fetch).toHaveBeenCalledTimes(2);
    },
  );

  it("only permits the product API", async () => {
    const { app, fetch } = await fixture(false);
    expect((await dispatch(app, request)).status).toBe(403);
    expect(fetch).not.toHaveBeenCalled();
  });

  it("reports revoked code-write without inferring permissions", async () => {
    const { app, fetch } = await fixture();
    fetch.mockResolvedValueOnce(Response.json({ login: "ws-alice", id: 17 })).mockResolvedValueOnce(nativeRepo(false));
    expect(await dispatch(app, request)).toMatchObject({ status: 200, body: { canWrite: false } });
  });

  it("refuses a repo recreated at the same path", async () => {
    const { app, fetch } = await fixture();
    fetch.mockResolvedValueOnce(Response.json({ login: "ws-alice", id: 17 })).mockResolvedValueOnce(nativeRepo(true, 43));
    expect((await dispatch(app, request)).status).toBe(404);
  });

  it.each([{ ownerUid: "u-bob" }, { giteaRepoId: 43 }])("refuses a changed binding during the forge lookup (%j)", async (patch) => {
    const { store, app, fetch } = await fixture();
    fetch.mockResolvedValueOnce(Response.json({ login: "ws-alice", id: 17 })).mockImplementationOnce(async () => {
      await store.workspaces.projects.patch("alice", "demo", patch);
      return nativeRepo(true);
    });
    expect((await dispatch(app, request)).status).toBe(404);
    expect(fetch).toHaveBeenCalledTimes(2);
  });

  it("checks the current managed GitHub working copy by numeric ID", async () => {
    const { store, app, fetch } = await fixture();
    const id = "c".repeat(32);
    await store.workspaces.projects.patch("alice", "demo", {
      repoSource: { provider: "github", owner: "upstream", repo: "demo", workingCopy: {
        id, repositoryId: 91, baseBranch: "main", baseCommit: "d".repeat(40), ready: true,
      } },
    });
    fetch.mockResolvedValueOnce(Response.json({ login: "ws-alice", id: 17 }))
      .mockResolvedValueOnce(nativeRepo(true, 91, `github_checkpoint_${id}`));
    expect(await dispatch(app, request)).toMatchObject({ status: 200, body: { repositoryId: 91, canWrite: true } });
    expect(String(fetch.mock.calls[1]?.[0])).toContain(`/repos/alice/github_checkpoint_${id}`);
  });
});
