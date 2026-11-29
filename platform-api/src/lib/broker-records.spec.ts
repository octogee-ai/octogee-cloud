import type { PlatformStateStore } from "@octogee/core/platform-state";
import { describe, expect, it, vi } from "vitest";
import { platformStateBrokerRecords } from "./broker-records.js";

const ADA = { uid: "u-ada", name: "ada", email: "ada@example.test", createdAt: 7, revision: "1" };

function store(): PlatformStateStore {
  return {
    users: {
      accounts: {
        get: vi.fn(async (uid: string) => (uid === ADA.uid ? ADA : null)),
        getMany: vi.fn(async (uids: readonly string[]) => new Map(uids.includes(ADA.uid) ? [[ADA.uid, ADA]] : [])),
        listAll: vi.fn(async () => [ADA]),
      },
    },
  } as unknown as PlatformStateStore;
}

describe("platform state broker records", () => {
  it("serves a platform user's account document from the platform state store", async () => {
    const records = platformStateBrokerRecords(store());

    await expect(records.userDocuments.account("u-ada")).resolves.toEqual({ username: "ada", email: "ada@example.test", createdAt: 7 });
    await expect(records.userDocuments.account("u-nobody")).resolves.toBeUndefined();
    expect(await records.userDocuments.accounts(["u-ada", "u-nobody"])).toEqual(
      new Map([["u-ada", { username: "ada", email: "ada@example.test", createdAt: 7 }]]),
    );
  });

  it("reads platform user accounts and leaves the product records unconfigured", async () => {
    const records = platformStateBrokerRecords(store());

    await expect(records.accounts.get("u-ada")).resolves.toMatchObject({ uid: "u-ada", username: "ada", email: "ada@example.test" });
    await expect(records.userDocuments.agent("u-ada")).resolves.toBeUndefined();
  });

  it("reads, syncs, and replaces agent identity from workspaces.agentIdentities when available", async () => {
    const stored = new Map<string, Record<string, unknown>>([
      ["u-ada", { uid: "u-ada", mattermostUserId: null, name: "Atlas", persona: "Helpful", emoji: "🤖", createdAt: 1, updatedAt: 2, revision: "1" }],
    ]);
    const agentIdentities = {
      get: vi.fn(async (uid: string) => (stored.get(uid) ?? null) as never),
      listAll: vi.fn(async () => [...stored.values()] as never),
      put: vi.fn(async (identity: Record<string, unknown>) => {
        stored.set(String(identity.uid), { ...identity, createdAt: 1, updatedAt: 3, revision: "2" });
      }),
      delete: vi.fn(async (uid: string) => {
        stored.delete(uid);
      }),
    };
    const records = platformStateBrokerRecords({
      ...store(),
      workspaces: { agentIdentities },
    });

    await expect(records.agentIdentity.read("u-ada")).resolves.toEqual({
      name: "Atlas",
      persona: "Helpful",
      emoji: "🤖",
    });
    await expect(records.agentIdentity.read("u-missing")).resolves.toEqual({
      name: null,
      persona: null,
      emoji: null,
    });
    await expect(records.agentIdentity.sync("u-ada", { name: "Nova", emoji: "✨" })).resolves.toEqual(["name", "emoji"]);
    await expect(records.agentIdentity.read("u-ada")).resolves.toEqual({
      name: "Nova",
      persona: "Helpful",
      emoji: "✨",
    });
    await records.agentIdentity.replaceText("u-ada", { name: "Orion", persona: null, emoji: "🧭" });
    await expect(records.agentIdentity.read("u-ada")).resolves.toEqual({
      name: "Orion",
      persona: null,
      emoji: "🧭",
    });
    await expect(records.userDocuments.agent("u-ada")).resolves.toMatchObject({ uid: "u-ada", name: "Orion" });
  });

  it("reads project recipes from workspaces.projects when available", async () => {
    const projects = {
      list: vi.fn(async () => [
        { projectSlug: "site", recipe: "astro-static" },
        { projectSlug: "app", recipe: { id: "vite-static", version: 1 } },
        { projectSlug: "plain", recipe: null },
        { projectSlug: "unset" },
      ] as never),
    };
    const records = platformStateBrokerRecords({
      ...store(),
      workspaces: { projects: projects as never },
    });

    await expect(records.userDocuments.projectRecipes("ada")).resolves.toEqual(
      new Map([
        ["site", "astro-static"],
        ["app", "vite-static"],
      ]),
    );
    expect(projects.list).toHaveBeenCalledWith("ada");
  });
});
