import { createHash } from "node:crypto";
import { beforeEach, describe, expect, it, vi } from "vitest";

type Result = { rows: Record<string, unknown>[]; rowCount: number };
type Call = { sql: string; params: unknown[] };
type Responder = (sql: string, params: unknown[]) => Result | undefined;

const state = vi.hoisted(() => ({ calls: [] as Call[], responders: [] as Responder[] }));
vi.mock("pg", async importOriginal => {
  const actual = await importOriginal<typeof import("pg")>();
  const query = async (sql: string, params: unknown[] = []) => {
    state.calls.push({ sql, params });
    for (const respond of state.responders) {
      const result = respond(sql, params);
      if (result) return result;
    }
    return { rows: [], rowCount: 0 };
  };
  class Client {
    on() {}
    async connect() {}
    async end() {}
    query(sql: string, params?: unknown[]) { return query(sql, params); }
  }
  return { ...actual, default: { ...actual.default, Client } };
});

import { heldReturnDatabaseBarrier, heldSharedDatabaseBarrier } from "../held-return-database-barrier.js";

const DB = "agents";
const ADMIN_DSN = `postgresql://fixture:synthetic@localhost/${DB}`;
const roleFor = (kind: string, id: string) => `octogee_${kind}_${createHash("sha256").update(id).digest("hex").slice(0, 24)}`;
const rows = (...values: Record<string, unknown>[]): Result => ({ rows: values, rowCount: values.length });
const on = (match: string | ((sql: string, params: unknown[]) => boolean), result: Result | ((params: unknown[]) => Result)) => {
  state.responders.unshift((sql, params) => {
    const matched = typeof match === "string" ? sql.includes(match) : match(sql, params);
    if (!matched) return undefined;
    return typeof result === "function" ? result(params) : result;
  });
};
const current = async () => {};

beforeEach(() => {
  state.calls = [];
  state.responders = [];
});

describe("heldSharedDatabaseBarrier", () => {
  const operator = { name: "fixture_admin", oid: "10" };

  it("scopes the owner role per shared gateway slot and allows any non-empty owner count", async () => {
    const gatewayId = "shared-a";
    const ownerRole = roleFor("shared", `${DB}:${gatewayId}`);
    const loginRole = roleFor("gateway", `${DB}:${gatewayId}`);
    on("SELECT s.oid::text AS \"roleOid\"", params => {
      if (params[0] === loginRole && params[1] === ownerRole) {
        return rows({ roleOid: "100", ownerOid: "200", databaseOid: "300", limit: 16 });
      }
      return rows();
    });
    on("SELECT nspname AS name,oid::text FROM pg_namespace", rows(
      { name: "agent_alice", oid: "401" },
      { name: "agent_bob", oid: "402" },
      { name: "state_shared_a", oid: "403" },
    ));
    on("FROM pg_roles r WHERE r.rolcanlogin", rows({ oid: "10", name: "fixture_admin", administrator: true }));
    on("SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datid=$1", rows({ busy: false }));

    const acquireLocks = vi.fn(async () => {});
    const barrier = heldSharedDatabaseBarrier(ADMIN_DSN, roleFor, acquireLocks);
    const binding = await barrier.inspect({
      gatewayId,
      owners: [
        { uid: "uid-alice", schemas: ["agent_alice"] },
        { uid: "uid-bob", schemas: ["agent_bob"] },
      ],
      gatewayStateSchema: "state_shared_a",
      trustedOperators: [operator],
    }, current);

    expect(binding.writers).toHaveLength(1);
    expect(binding.writers[0]!.ownerOid).toBe("200");
    expect(binding.writers[0]!.previousLimit).toBe(16);
    expect(acquireLocks).toHaveBeenCalledWith(expect.anything(), { gatewayIds: ["shared-a"], uids: ["uid-alice", "uid-bob"] });
  });

  it("inspects an emptyPeer using that peer's own slot role and holds both logins", async () => {
    const gatewayId = "shared-a";
    const peerId = "shared-b";
    on("SELECT s.oid::text AS \"roleOid\"", params => {
      if (params[0] === roleFor("gateway", `${DB}:${gatewayId}`) && params[1] === roleFor("shared", `${DB}:${gatewayId}`)) {
        return rows({ roleOid: "100", ownerOid: "200", databaseOid: "300", limit: 16 });
      }
      if (params[0] === roleFor("gateway", `${DB}:${peerId}`) && params[1] === roleFor("shared", `${DB}:${peerId}`)) {
        return rows({ roleOid: "101", ownerOid: "201", databaseOid: "300", limit: 16 });
      }
      return rows();
    });
    on("SELECT nspname AS name,oid::text FROM pg_namespace", params => {
      if (params[0] === "200") {
        return rows({ name: "agent_alice", oid: "401" }, { name: "state_shared_a", oid: "402" });
      }
      return rows();
    });
    on("FROM pg_roles r WHERE r.rolcanlogin", rows({ oid: "10", name: "fixture_admin", administrator: true }));
    on("SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datid=$1", rows({ busy: false }));

    const acquireLocks = vi.fn(async () => {});
    const barrier = heldSharedDatabaseBarrier(ADMIN_DSN, roleFor, acquireLocks);
    const scope = {
      gatewayId,
      emptyPeer: { gatewayId: peerId, assertPlacementExcluded: current },
      owners: [{ uid: "uid-alice", schemas: ["agent_alice"] }],
      gatewayStateSchema: "state_shared_a",
      trustedOperators: [operator],
    };
    const binding = await barrier.inspect(scope, current);
    expect(binding.writers).toHaveLength(2);
    expect(binding.writers[0]!.ownerOid).toBe("200");
    expect(binding.writers[1]!.ownerOid).toBe("201");
    expect(binding.writers[1]!.schemas).toEqual([]);
    expect(acquireLocks).toHaveBeenCalledWith(expect.anything(), { gatewayIds: ["shared-a", "shared-b"], uids: ["uid-alice"] });

    await barrier.hold(scope, binding, current);
    const alters = state.calls.filter(c => c.sql.startsWith("ALTER ROLE")).map(c => c.sql);
    expect(alters).toContain(`ALTER ROLE "${roleFor("gateway", `${DB}:${gatewayId}`)}" CONNECTION LIMIT 0`);
    expect(alters).toContain(`ALTER ROLE "${roleFor("gateway", `${DB}:${peerId}`)}" CONNECTION LIMIT 0`);
  });

  it("rejects empty owners list or duplicate uids", async () => {
    const barrier = heldSharedDatabaseBarrier(ADMIN_DSN, roleFor, async () => {});
    await expect(barrier.inspect({
      gatewayId: "shared-a",
      owners: [],
      gatewayStateSchema: "state_shared_a",
      trustedOperators: [operator],
    }, current)).rejects.toThrow();

    await expect(barrier.inspect({
      gatewayId: "shared-a",
      owners: [
        { uid: "uid-alice", schemas: ["agent_a1"] },
        { uid: "uid-alice", schemas: ["agent_a2"] },
      ],
      gatewayStateSchema: "state_shared_a",
      trustedOperators: [operator],
    }, current)).rejects.toThrow();
  });
});

describe("heldReturnDatabaseBarrier", () => {
  it("acquires per-subject advisory locks for the gateway and user", async () => {
    const gatewayId = "isolated-1";
    const uid = "uid-alice";
    on("SELECT s.oid::text AS \"roleOid\"", rows({ roleOid: "100", ownerOid: "200", databaseOid: "300", limit: 16 }));
    on("SELECT nspname AS name,oid::text FROM pg_namespace", rows({ name: "agent_alice", oid: "401" }));
    on("FROM pg_roles r WHERE r.rolcanlogin", rows({ oid: "10", name: "fixture_admin", administrator: true }));

    const acquireLocks = vi.fn(async () => {});
    const barrier = heldReturnDatabaseBarrier(ADMIN_DSN, roleFor, acquireLocks);
    await barrier.inspect({
      uid,
      sourceGatewayId: gatewayId,
      schemas: ["agent_alice"],
      trustedOperators: [{ name: "fixture_admin", oid: "10" }],
    }, current);

    expect(acquireLocks).toHaveBeenCalledWith(expect.anything(), { gatewayIds: ["isolated-1"], uids: ["uid-alice"] });
  });
});
