import express from "express";
import request from "supertest";
import { describe, expect, it, vi } from "vitest";
import {
  AlreadyExistsError,
  DuplicateRecordError,
  type PlatformStateStore,
  type PlatformUserRecord,
  type Revision,
  type Stored,
  type UserAccountRecord,
} from "@octogee/core/platform-state";
import { createJournalFixtureStore, fixtureDocumentsAt } from "@octogee/core-testing/journal-store";
import { addAdminAccountRoutes } from "../admin-account-router.js";

const REV = "rev-1" as Revision;

function createAccountFixtureStore() {
  const docs = new Map<string, Record<string, unknown>>();
  const documents = fixtureDocumentsAt(docs);
  const accountsByUid = new Map<string, Stored<UserAccountRecord>>();

  const base = createJournalFixtureStore(
    {
      get: (id) => documents.get(`glmOperations/${id}`),
      set: (id, data) => documents.set(`glmOperations/${id}`, data),
    },
    { documents },
  );

  const accountsRepo: PlatformStateStore["users"]["accounts"] = {
    get: async (uid) => accountsByUid.get(uid) ?? null,
    getMany: async (uids) =>
      new Map(uids.flatMap((uid) => (accountsByUid.has(uid) ? [[uid, accountsByUid.get(uid)!] as const] : []))),
    listAll: async () => [...accountsByUid.values()],
    create: async (account) => {
      if (accountsByUid.has(account.uid)) {
        throw new AlreadyExistsError({ aggregate: "user-account", key: account.uid });
      }
      for (const existing of accountsByUid.values()) {
        if (existing.name === account.name) {
          throw new DuplicateRecordError("user-account", "name", account.name, [existing.uid]);
        }
        if (account.email !== "" && existing.email === account.email) {
          throw new DuplicateRecordError("user-account", "email", account.email, [existing.uid]);
        }
      }
      const createdAt = typeof account.createdAt === "number" ? account.createdAt : 1_700_000_000_000;
      accountsByUid.set(account.uid, {
        uid: account.uid,
        name: account.name,
        email: account.email,
        createdAt,
        revision: REV,
      });
    },
  };

  const wrapUsers = (users: PlatformStateStore["users"]): PlatformStateStore["users"] => ({
    ...users,
    accounts: accountsRepo,
  });

  const store = {
    ...base,
    users: wrapUsers(base.users),
    transaction: async <T>(
      options: Parameters<PlatformStateStore["transaction"]>[0],
      body: (tx: Parameters<Parameters<PlatformStateStore["transaction"]>[1]>[0]) => Promise<T>,
    ): Promise<T> =>
      base.transaction(options, (tx) =>
        body({
          ...tx,
          users: wrapUsers(tx.users),
        }),
      ),
  } as PlatformStateStore;

  return { store, accountsByUid, documents };
}

function makeApp(store: PlatformStateStore, now = () => 1_700_000_001_000) {
  const app = express();
  app.use(express.json());
  const router = express.Router();
  router.use((req, _res, next) => {
    req.uid = "operator:cli";
    req.isAdmin = true;
    next();
  });
  const metadata = addAdminAccountRoutes(router, {
    store,
    now,
    log: vi.fn(),
  });
  app.use("/api/admin", router);
  return { app, metadata };
}

describe("PUT /api/admin/users/:uid/account", () => {
  it("idempotently upserts user account, user record, and resolved entitlements", async () => {
    const { store, accountsByUid } = createAccountFixtureStore();
    let clock = 1_700_000_001_000;
    const { app, metadata } = makeApp(store, () => clock);

    const payload = {
      slug: "alice",
      email: "Alice@Example.Invalid",
      displayName: "Alice Builder",
      agentName: "Scout",
      sizingKey: "m",
      entitlements: { toolAccess: true, maxProjects: 10 },
      planInputs: { tier: "pro" },
      role: "user",
    };

    const first = await request(app).put("/api/admin/users/u1/account").send(payload).expect(200);
    expect(first.body).toEqual({
      uid: "u1",
      slug: "alice",
      email: "alice@example.invalid",
      displayName: "Alice Builder",
      agentName: "Scout",
      role: "user",
      sizingKey: "m",
      entitlements: { toolAccess: true, maxProjects: 10 },
      planInputs: { tier: "pro" },
      created: true,
      updatedAt: 1_700_000_001_000,
    });

    const record: Stored<PlatformUserRecord> | null = await store.users.records.get("u1");
    expect(record?.slug).toBe("alice");
    expect(accountsByUid.get("u1")).toMatchObject({
      uid: "u1",
      name: "alice",
      email: "alice@example.invalid",
    });

    clock += 5_000;
    const replay = await request(app).put("/api/admin/users/u1/account").send(payload).expect(200);
    expect(replay.body.created).toBe(false);
    expect(replay.body.slug).toBe("alice");

    clock += 5_000;
    const updated = await request(app)
      .put("/api/admin/users/u1/account")
      .send({
        displayName: "Alice B.",
        sizingKey: "l",
        entitlements: { toolAccess: true, maxProjects: 25 },
      })
      .expect(200);
    expect(updated.body).toMatchObject({
      uid: "u1",
      slug: "alice",
      email: "alice@example.invalid",
      displayName: "Alice B.",
      agentName: "Scout",
      sizingKey: "l",
      entitlements: { toolAccess: true, maxProjects: 25 },
      planInputs: { tier: "pro" },
      created: false,
    });

    const fetched = await request(app).get("/api/admin/users/u1/account").expect(200);
    expect(fetched.body).toMatchObject({
      uid: "u1",
      slug: "alice",
      displayName: "Alice B.",
      sizingKey: "l",
      entitlements: { toolAccess: true, maxProjects: 25 },
    });

    const policyMap = await metadata.asPolicyInputsSource().list();
    expect(policyMap.get("u1")).toMatchObject({
      tier: "pro",
      sizingKey: "l",
      displayName: "Alice B.",
      agentName: "Scout",
      entitlements: { toolAccess: true, maxProjects: 25 },
    });
  });

  it("admits a reserved workspace under its existing user identity exactly once", async () => {
    const { store, documents } = createAccountFixtureStore();
    const { app } = makeApp(store);
    documents.set("workspaces/alice", { id: "alice", ownerUid: "u1" });
    await store.users.records.create({ uid: "u1", createdAt: 100 });
    const payload = { admit: true, slug: "alice", persona: { vibe: "curious" } };
    const put = () => request(app).put("/api/admin/users/u1/account").send(payload);

    expect((await put().expect(200)).body).toMatchObject({ uid: "u1", admitted: true });
    const record = await store.users.records.get("u1");
    expect(record).toMatchObject({ admitted: true, slug: "alice", createdAt: 100,
      persona: { vibe: "curious" }, provisioning: { status: "in_progress" } });

    expect((await put().expect(200)).body.admitted).toBe(true);
    expect(await store.users.records.get("u1")).toEqual(record);
  });

  it("requires the same workspace owner and user slug before explicit admission", async () => {
    const { store, documents } = createAccountFixtureStore();
    const { app } = makeApp(store);
    const put = (body: object) => request(app).put("/api/admin/users/u1/account").send(body);

    await put({ admit: true }).expect(400);
    await put({ admit: "true", slug: "alice" }).expect(400);
    await put({ admit: true, slug: "alice" }).expect(409);
    documents.set("workspaces/alice", { id: "alice", ownerUid: "u2" });
    await put({ admit: true, slug: "alice" }).expect(409);
    expect(await store.users.records.get("u1")).toBeNull();

    documents.set("workspaces/alice", { id: "alice", ownerUid: "u1" });
    await store.users.records.admit("u1", { slug: "othername", persona: null,
      createdAt: 100, provisioningStartedAt: 100 });
    await put({ admit: true, slug: "alice" }).expect(409);
    expect((await store.users.records.get("u1"))?.slug).toBe("othername");
  });

  it("rejects invalid payloads with 400 and returns 404 on unknown GET", async () => {
    const { store } = createAccountFixtureStore();
    const { app } = makeApp(store);

    await request(app).get("/api/admin/users/missing/account").expect(404);
    await request(app).put("/api/admin/users/u1/account").send({}).expect(400);
    await request(app).put("/api/admin/users/u1/account").send({ slug: "BAD SLUG!" }).expect(400);
    await request(app).put("/api/admin/users/u1/account").send({ email: "not-an-email" }).expect(400);
    await request(app).put("/api/admin/users/u1/account").send({ role: "superuser" }).expect(400);
    await request(app).put("/api/admin/users/u1/account").send({ entitlements: "bad" }).expect(400);
  });

  it("returns 409 conflict when slug or email is already claimed by another user", async () => {
    const { store } = createAccountFixtureStore();
    const { app } = makeApp(store);

    await request(app)
      .put("/api/admin/users/u1/account")
      .send({ slug: "alice", email: "alice@example.invalid" })
      .expect(200);

    const conflictEmail = await request(app)
      .put("/api/admin/users/u2/account")
      .send({ slug: "bob", email: "alice@example.invalid" })
      .expect(409);
    expect(conflictEmail.body).toMatchObject({ error: "conflict", field: "email" });

    const conflictSlug = await request(app)
      .put("/api/admin/users/u3/account")
      .send({ slug: "alice", email: "carol@example.invalid" })
      .expect(409);
    expect(conflictSlug.body).toMatchObject({ error: "conflict", field: "name" });
  });
});
