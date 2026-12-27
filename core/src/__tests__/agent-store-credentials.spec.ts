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
  class Pool {
    on() {}
    async connect() { return { query, release() {} }; }
    query(sql: string, params?: unknown[]) { return query(sql, params); }
  }
  class Client {
    on() {}
    async connect() {}
    async end() {}
    query(sql: string, params?: unknown[]) { return query(sql, params); }
  }
  return { ...actual, default: { ...actual.default, Pool, Client } };
});

import {
  assertNoUserAgentStores, cleanupUncommittedSharedRebuildStores, createAgentStoreCredentialProvisioner,
  createAgentStoreCredentialRevoker, createAgentStoreOwnershipTransferer, createHeldReturnStoreCustodyVerifier,
  eraseUserAgentStores,
} from "../agent-store-credentials.js";

const DB = "agents";
const ADMIN_DSN = `postgresql://fixture:synthetic@localhost/${DB}`;
const roleFor = (kind: string, id: string) => `octogee_${kind}_${createHash("sha256").update(id).digest("hex").slice(0, 24)}`;
const slotRole = (gatewayId: string) => roleFor("shared", `${DB}:${gatewayId}`);
const legacyPoolRole = () => roleFor("shared", DB);
const builderRole = (uid: string) => roleFor("builder", `${DB}:${uid}`);
const loginRole = (gatewayId: string) => roleFor("gateway", `${DB}:${gatewayId}`);
const rows = (...values: Record<string, unknown>[]): Result => ({ rows: values, rowCount: values.length });
const on = (match: string | ((sql: string, params: unknown[]) => boolean), result: Result | ((params: unknown[]) => Result)) => {
  state.responders.unshift((sql, params) => {
    const matched = typeof match === "string" ? sql.includes(match) : match(sql, params);
    if (!matched) return undefined;
    return typeof result === "function" ? result(params) : result;
  });
};
const statements = () => state.calls.map(call => call.sql);
const lockKeys = () => state.calls.filter(call => call.sql.includes("pg_advisory_xact_lock")).map(call => call.params[0]);
const tryLockKeys = () => state.calls.filter(call => call.sql.includes("pg_try_advisory_xact_lock")).map(call => call.params[0]);
const current = async () => {};

beforeEach(() => {
  state.calls = [];
  state.responders = [];
  on("SELECT current_user, current_database()", rows({ current_user: "fixture_admin", current_database: DB }));
  on(sql => sql === "SELECT current_user", rows({ current_user: "fixture_admin" }));
  on("SELECT 1 FROM pg_roles WHERE rolname = $1", rows({}));
  on("SELECT rolconnlimit FROM pg_roles", rows({ rolconnlimit: -1 }));
});

describe("agent-store credential provisioning", () => {
  it("gives each Shared gateway its own slot owner role instead of one fleet-wide role", async () => {
    const provision = createAgentStoreCredentialProvisioner(ADMIN_DSN, `postgresql://gateway@localhost/${DB}`);
    await provision({ gatewayId: "shared-a", gatewayClass: "shared", token: "token-a" }, current);
    await provision({ gatewayId: "shared-b", gatewayClass: "shared", token: "token-b" }, current);

    expect(statements()).toContain(`ALTER ROLE "${loginRole("shared-a")}" SET role = '${slotRole("shared-a")}'`);
    expect(statements()).toContain(`ALTER ROLE "${loginRole("shared-b")}" SET role = '${slotRole("shared-b")}'`);
    expect(slotRole("shared-a")).not.toBe(slotRole("shared-b"));
    expect(statements().join("\n")).not.toContain(roleFor("shared", DB));
  });

  it("locks only the gateway and user it changes", async () => {
    const provision = createAgentStoreCredentialProvisioner(ADMIN_DSN, `postgresql://gateway@localhost/${DB}`);
    await provision({ gatewayId: "isolated-1", gatewayClass: "isolated", token: "token", user: { uid: "uid-1", slug: "alice" } }, current);

    expect(lockKeys().slice(0, 2)).toEqual([
      "octogee-agent-store-credentials:gateway:isolated-1",
      "octogee-agent-store-credentials:user:uid-1",
    ]);
    expect(statements().join("\n")).not.toContain("hashtextextended('octogee-agent-store-credentials', 0)");
  });

  it.each([-1, 16, 40, 100])("sets the shared gateway login budget when the previous limit is %i", async rolconnlimit => {
    const provision = createAgentStoreCredentialProvisioner(ADMIN_DSN, `postgresql://gateway@localhost/${DB}`);
    on("SELECT rolconnlimit FROM pg_roles", rows({ rolconnlimit }));
    await provision({ gatewayId: "shared-a", gatewayClass: "shared", token: "token" }, current);
    expect(statements()).toContain(`ALTER ROLE "${loginRole("shared-a")}" CONNECTION LIMIT 80`);
  });

  it.each(["shared", "isolated"] as const)("respects a hold installed while waiting for the %s login lock", async gatewayClass => {
    const provision = createAgentStoreCredentialProvisioner(ADMIN_DSN, `postgresql://gateway@localhost/${DB}`);
    let locked = false;
    on(`ALTER ROLE "${loginRole("gateway-a")}" LOGIN PASSWORD`, () => {
      locked = true;
      return rows();
    });
    on("SELECT rolconnlimit FROM pg_roles", () => rows({ rolconnlimit: locked ? 0 : 16 }));
    await provision({ gatewayId: "gateway-a", gatewayClass, token: "token" }, current);
    expect(locked).toBe(true);
    expect(statements().some(sql => sql.includes("CONNECTION LIMIT"))).toBe(false);
  });

  it.each([0, 3, 24, 64, 80])("leaves a shared login limit of %i intact", async rolconnlimit => {
    const provision = createAgentStoreCredentialProvisioner(ADMIN_DSN, `postgresql://gateway@localhost/${DB}`);
    on("SELECT rolconnlimit FROM pg_roles", rows({ rolconnlimit }));
    await provision({ gatewayId: "shared-a", gatewayClass: "shared", token: "token" }, current);
    expect(statements().some(sql => sql.includes("CONNECTION LIMIT"))).toBe(false);
  });

  it.each([-1, 16, 80])("keeps the single-pod budget for isolated logins previously at %i", async rolconnlimit => {
    const provision = createAgentStoreCredentialProvisioner(ADMIN_DSN, `postgresql://gateway@localhost/${DB}`);
    on("SELECT rolconnlimit FROM pg_roles", rows({ rolconnlimit }));
    await provision({ gatewayId: "isolated-1", gatewayClass: "isolated", token: "token" }, current);
    expect(statements()).toContain(`ALTER ROLE "${loginRole("isolated-1")}" CONNECTION LIMIT 40`);
  });

  it.each([0, 3, 24, 40])("preserves a held, custom or current gateway limit of %i", async rolconnlimit => {
    const provision = createAgentStoreCredentialProvisioner(ADMIN_DSN, `postgresql://gateway@localhost/${DB}`);
    on("SELECT rolconnlimit FROM pg_roles", rows({ rolconnlimit }));
    await provision({ gatewayId: "isolated-1", gatewayClass: "isolated", token: "token", user: { uid: "uid-1", slug: "alice" } }, current);
    expect(statements().some(sql => sql.includes("CONNECTION LIMIT"))).toBe(false);
  });

  it("grants database access only when missing, under the shared catalog lock", async () => {
    const provision = createAgentStoreCredentialProvisioner(ADMIN_DSN, `postgresql://gateway@localhost/${DB}`);
    await provision({ gatewayId: "shared-a", gatewayClass: "shared", token: "token" }, current);
    const grant = statements().indexOf(`GRANT CONNECT, CREATE ON DATABASE "${DB}" TO "${slotRole("shared-a")}"`);
    expect(grant).toBeGreaterThan(-1);
    expect(state.calls.slice(0, grant).at(-1)?.params).toEqual(["octogee-agent-store-credentials:shared-catalog"]);

    state.calls = [];
    on("FROM pg_database d CROSS JOIN LATERAL aclexplode(d.datacl)", rows({ privilege_type: "CONNECT" }, { privilege_type: "CREATE" }));
    on(sql => sql.includes("m.inherit_option AND m.set_option"), rows({}));
    await provision({ gatewayId: "shared-a", gatewayClass: "shared", token: "token" }, current);
    expect(statements().some(sql => sql.includes("ON DATABASE"))).toBe(false);
    expect(statements().some(sql => sql.startsWith(`GRANT "${slotRole("shared-a")}" TO "fixture_admin"`))).toBe(false);
    expect(lockKeys()).not.toContain("octogee-agent-store-credentials:shared-catalog");
  });

  it("preserves the legacy pool role on credential refresh for a pre-Wave-1 Shared gateway", async () => {
    const legacyLogin = loginRole("shared-legacy");
    on(
      (sql, params) => sql.includes("pg_auth_members") && params[0] === legacyLogin,
      rows({ rolname: legacyPoolRole() }),
    );
    const provision = createAgentStoreCredentialProvisioner(ADMIN_DSN, `postgresql://gateway@localhost/${DB}`);
    await provision({ gatewayId: "shared-legacy", gatewayClass: "shared", token: "token-legacy" }, current);

    expect(statements()).toContain(`GRANT "${legacyPoolRole()}" TO "${legacyLogin}"`);
    expect(statements()).toContain(`ALTER ROLE "${legacyLogin}" SET role = '${legacyPoolRole()}'`);
    expect(statements().join("\n")).not.toContain(slotRole("shared-legacy"));
    expect(statements().at(-1)).toBe("COMMIT");
  });

  it("strictly uses the per-slot role for Wave-1+ Shared gateways and rejects mixed legacy+slot memberships", async () => {
    const wave1Login = loginRole("shared-wave1");
    on(
      (sql, params) => sql.includes("pg_auth_members") && params[0] === wave1Login,
      rows({ rolname: slotRole("shared-wave1") }),
    );
    const provision = createAgentStoreCredentialProvisioner(ADMIN_DSN, `postgresql://gateway@localhost/${DB}`);
    await provision({ gatewayId: "shared-wave1", gatewayClass: "shared", token: "token-w1" }, current);
    expect(statements()).toContain(`ALTER ROLE "${wave1Login}" SET role = '${slotRole("shared-wave1")}'`);
    expect(statements().join("\n")).not.toContain(legacyPoolRole());

    state.calls = [];
    const mixedLogin = loginRole("shared-mixed");
    on(
      (sql, params) => sql.includes("pg_auth_members") && params[0] === mixedLogin,
      rows({ rolname: legacyPoolRole() }, { rolname: slotRole("shared-mixed") }),
    );
    await expect(provision({ gatewayId: "shared-mixed", gatewayClass: "shared", token: "token-mixed" }, current))
      .rejects.toThrow("Agent-store Gateway identity changed");
    expect(statements().at(-1)).toBe("ROLLBACK");
  });
});

describe("agent-store ownership transfer between slots", () => {
  const storeId = "6f9619ff-8b86-4d11-b42d-00c04fc964ff";
  const store = { schema: "agent_alice", agentId: "octogee-alice-coach", storeId };
  const ownedBy = (owner: string) => {
    on("SELECT r.rolname, r.rolcanlogin FROM pg_namespace n", rows({ rolname: owner, rolcanlogin: false }));
    on("SELECT r.rolname FROM pg_namespace n JOIN pg_roles r ON r.oid = n.nspowner WHERE n.nspname = $1", rows({ rolname: owner }));
    on("c.relname IN ('schema_meta', 'openclaw_schema_meta') AND c.relkind = 'r'", rows({ relname: "schema_meta" }, { relname: "openclaw_schema_meta" }));
    on(`SELECT agent_id FROM "${store.schema}".schema_meta`, rows({ agent_id: store.agentId }));
    on(`SELECT store, store_id FROM "${store.schema}".openclaw_schema_meta`, rows({ store: "agent", store_id: storeId }));
  };

  it("moves a user's stores from one Shared slot role to another", async () => {
    ownedBy(slotRole("shared-a"));
    const transfer = createAgentStoreOwnershipTransferer(ADMIN_DSN, async () => [store]);
    await transfer({ uid: "uid-alice", slug: "alice" }, { gatewayClass: "shared", gatewayId: "shared-b" }, current);

    expect(statements()).toContain(`GRANT "${slotRole("shared-a")}" TO "fixture_admin" WITH INHERIT TRUE, SET TRUE`);
    expect(statements().some(sql => sql.startsWith(`ALTER SCHEMA "${store.schema}" OWNER TO "${slotRole("shared-b")}"`))).toBe(true);
    expect(lockKeys().slice(0, 2)).toEqual([
      "octogee-agent-store-credentials:gateway:shared-b",
      "octogee-agent-store-credentials:user:uid-alice",
    ]);
    expect(statements().at(-1)).toBe("COMMIT");
  });

  it("skips adopting a source slot role the administrator already holds", async () => {
    ownedBy(slotRole("shared-a"));
    on((sql, params) => sql.includes("m.inherit_option AND m.set_option") && params[0] === slotRole("shared-a"), rows({}));
    const transfer = createAgentStoreOwnershipTransferer(ADMIN_DSN, async () => [store]);
    await transfer({ uid: "uid-alice", slug: "alice" }, { gatewayClass: "shared", gatewayId: "shared-b" }, current);

    expect(statements().some(sql => sql.startsWith(`GRANT "${slotRole("shared-a")}" TO`))).toBe(false);
    expect(statements().some(sql => sql.startsWith(`ALTER SCHEMA "${store.schema}" OWNER TO "${slotRole("shared-b")}"`))).toBe(true);
  });

  it("waits on the credential budget for the shared catalog lock and tightens to the relation budget only for store handoff", async () => {
    ownedBy(builderRole("uid-alice"));
    const transfer = createAgentStoreOwnershipTransferer(ADMIN_DSN, async () => [store]);
    await transfer({ uid: "uid-alice", slug: "alice" }, { gatewayClass: "shared", gatewayId: "shared-b" }, current);

    const catalogLock = state.calls.findIndex(call => call.params[0] === "octogee-agent-store-credentials:shared-catalog");
    const relationBudget = statements().indexOf("SET LOCAL lock_timeout = '2s'");
    const firstStoreRead = statements().findIndex(sql => sql.startsWith("SELECT r.rolname, r.rolcanlogin FROM pg_namespace n"));
    expect(statements().indexOf("SET LOCAL lock_timeout = '60s'")).toBeLessThan(catalogLock);
    expect(catalogLock).toBeGreaterThan(-1);
    expect(relationBudget).toBeGreaterThan(catalogLock);
    expect(relationBudget).toBeLessThan(firstStoreRead);
  });

  it("moves a user's stores from a Shared slot role to the user's isolated owner", async () => {
    ownedBy(slotRole("shared-a"));
    const transfer = createAgentStoreOwnershipTransferer(ADMIN_DSN, async () => [store]);
    await transfer({ uid: "uid-alice", slug: "alice" }, { gatewayClass: "isolated", gatewayId: "isolated-alice" }, current);

    expect(statements().some(sql => sql.startsWith(`ALTER SCHEMA "${store.schema}" OWNER TO "${builderRole("uid-alice")}"`))).toBe(true);
  });

  it("refuses a store owned by another user's isolated owner", async () => {
    ownedBy(builderRole("uid-mallory"));
    const transfer = createAgentStoreOwnershipTransferer(ADMIN_DSN, async () => [store]);
    await expect(transfer({ uid: "uid-alice", slug: "alice" }, { gatewayClass: "shared", gatewayId: "shared-b" }, current))
      .rejects.toThrow("Agent-store owner changed");
    expect(statements().at(-1)).toBe("ROLLBACK");
  });

  it("transfers to the legacy pool role for a pre-Wave-1 Shared gateway, recovering a schema owned by its slot role", async () => {
    ownedBy(slotRole("shared-legacy"));
    on(
      (sql, params) => sql.includes("pg_auth_members") && params[0] === loginRole("shared-legacy"),
      rows({ rolname: legacyPoolRole() }),
    );
    const transfer = createAgentStoreOwnershipTransferer(ADMIN_DSN, async () => [store]);
    await transfer({ uid: "uid-alice", slug: "alice" }, { gatewayClass: "shared", gatewayId: "shared-legacy" }, current);

    expect(statements()).toContain(`GRANT "${slotRole("shared-legacy")}" TO "fixture_admin" WITH INHERIT TRUE, SET TRUE`);
    expect(statements().some(sql => sql.startsWith(`ALTER SCHEMA "${store.schema}" OWNER TO "${legacyPoolRole()}"`))).toBe(true);
    expect(statements().at(-1)).toBe("COMMIT");
  });

  it("strictly transfers to the per-slot role for Wave-1+ and new Shared gateways", async () => {
    ownedBy(legacyPoolRole());
    on(
      (sql, params) => sql.includes("pg_auth_members") && params[0] === loginRole("shared-wave1"),
      rows({ rolname: slotRole("shared-wave1") }),
    );
    const transfer = createAgentStoreOwnershipTransferer(ADMIN_DSN, async () => [store]);
    await transfer({ uid: "uid-alice", slug: "alice" }, { gatewayClass: "shared", gatewayId: "shared-wave1" }, current);

    expect(statements()).toContain(`GRANT "${legacyPoolRole()}" TO "fixture_admin" WITH INHERIT TRUE, SET TRUE`);
    expect(statements().some(sql => sql.startsWith(`ALTER SCHEMA "${store.schema}" OWNER TO "${slotRole("shared-wave1")}"`))).toBe(true);
    expect(statements().at(-1)).toBe("COMMIT");
  });

  it("grants strictly read-only USAGE and SELECT without changing schema owner when grantReadOnly is true", async () => {
    ownedBy(slotRole("shared-old"));
    const transfer = createAgentStoreOwnershipTransferer(ADMIN_DSN, async () => [store]);
    await transfer({ uid: "uid-alice", slug: "alice" }, { gatewayClass: "shared", gatewayId: "shared-new", grantReadOnly: true }, current);

    expect(statements()).toContain(`GRANT "${slotRole("shared-old")}" TO "fixture_admin" WITH INHERIT TRUE, SET TRUE`);
    expect(statements()).toContain(
      `GRANT USAGE ON SCHEMA "${store.schema}" TO "${slotRole("shared-new")}";\n` +
      `GRANT SELECT ON ALL TABLES IN SCHEMA "${store.schema}" TO "${slotRole("shared-new")}"`,
    );
    expect(statements().some(sql => sql.includes("ALTER SCHEMA"))).toBe(false);
    expect(statements().at(-1)).toBe("COMMIT");
  });

  it("refuses grantReadOnly on a store owned by another user's isolated owner", async () => {
    ownedBy(builderRole("uid-mallory"));
    const transfer = createAgentStoreOwnershipTransferer(ADMIN_DSN, async () => [store]);
    await expect(transfer({ uid: "uid-alice", slug: "alice" }, { gatewayClass: "shared", gatewayId: "shared-new", grantReadOnly: true }, current))
      .rejects.toThrow("Agent-store owner changed");
    expect(statements().at(-1)).toBe("ROLLBACK");
  });

  it("revokes lingering read-only rebuild grants before verifying and transferring ownership", async () => {
    ownedBy(slotRole("shared-old"));
    on("a.privilege_type <> 'USAGE'", rows({ rolname: slotRole("shared-new") }));
    const transfer = createAgentStoreOwnershipTransferer(ADMIN_DSN, async () => [store]);
    await transfer({ uid: "uid-alice", slug: "alice" }, { gatewayClass: "isolated", gatewayId: "isolated-alice" }, current);

    const revokeSql =
      `REVOKE SELECT ON ALL TABLES IN SCHEMA "${store.schema}" FROM "${slotRole("shared-new")}";\n` +
      `REVOKE USAGE ON SCHEMA "${store.schema}" FROM "${slotRole("shared-new")}"`;
    const revokeIdx = statements().indexOf(revokeSql);
    const safetyCheckIdx = statements().findIndex(sql => sql.includes("SELECT 'schema grants' AS reason"));
    expect(revokeIdx).toBeGreaterThan(-1);
    expect(revokeIdx).toBeLessThan(safetyCheckIdx);
    expect(statements().at(-1)).toBe("COMMIT");
  });
});

describe("held return store custody", () => {
  it("excludes the destination slot role and try-locks only the move's subjects", async () => {
    on("pg_try_advisory_xact_lock", rows({ acquired: true }));
    on("WITH RECURSIVE roles AS", rows({ found: 1, source_owns: true, target_grants: false, target_locks: false, target_sessions: false }));
    const verify = createHeldReturnStoreCustodyVerifier(ADMIN_DSN, { serializeCredentialChanges: true });
    await verify({ uid: "uid-alice", sourceGatewayId: "isolated-alice", targetGatewayId: "shared-t", schemas: ["agent_alice"] });

    const custody = state.calls.find(call => call.sql.includes("WITH RECURSIVE roles AS"))!;
    expect(custody.params.slice(0, 4)).toEqual([loginRole("isolated-alice"), loginRole("shared-t"), builderRole("uid-alice"), slotRole("shared-t")]);
    expect(custody.sql).toContain("LEFT JOIN pg_roles shared ON shared.rolname = $4");
    expect(tryLockKeys()).toEqual([
      "octogee-agent-store-credentials:gateway:isolated-alice",
      "octogee-agent-store-credentials:gateway:shared-t",
      "octogee-agent-store-credentials:user:uid-alice",
    ]);
  });
});

describe("agent-store credential retirement", () => {
  it("revokes database CREATE from the retired gateway's own slot role", async () => {
    on("SELECT oid FROM pg_roles WHERE rolname = $1", rows({ oid: 42 }));
    on((sql, params) => sql.includes("aclexplode(d.datacl)") && params[0] === slotRole("shared-a"), rows({ privilege_type: "CONNECT" }, { privilege_type: "CREATE" }));
    const revoke = createAgentStoreCredentialRevoker(ADMIN_DSN);
    await revoke("shared-a", current);

    expect(statements()).toContain(`REVOKE CREATE ON DATABASE "${DB}" FROM "${slotRole("shared-a")}"`);
    expect(lockKeys()).toEqual(["octogee-agent-store-credentials:gateway:shared-a", "octogee-agent-store-credentials:shared-catalog"]);
  });

  it("never revokes database CREATE from the legacy shared pool role when retiring a legacy Shared gateway", async () => {
    on("SELECT oid FROM pg_roles WHERE rolname = $1", rows({ oid: 42 }));
    on((sql, params) => sql.includes("aclexplode(d.datacl)") && params[0] === legacyPoolRole(), rows({ privilege_type: "CONNECT" }, { privilege_type: "CREATE" }));
    const revoke = createAgentStoreCredentialRevoker(ADMIN_DSN);
    await revoke("shared-legacy", current);

    expect(statements()).toContain(`ALTER ROLE "${loginRole("shared-legacy")}" NOLOGIN`);
    expect(statements().join("\n")).not.toContain(legacyPoolRole());
    expect(statements().some(sql => sql.includes("REVOKE CREATE ON DATABASE"))).toBe(false);
    expect(statements().at(-1)).toBe("COMMIT");
  });
});

describe("agent-store erasure across Shared slots", () => {
  it("ignores another user's agent store held by a Shared slot role", async () => {
    on("WITH candidates AS", rows({ nspname: "agent_bob", oid: "1001", rolname: slotRole("shared-a"), has_schema_meta_table: true, bad_meta_type: false }));
    on(`FROM "agent_bob".schema_meta`, rows());
    await expect(assertNoUserAgentStores(ADMIN_DSN, { uid: "uid-alice", slug: "alice" })).resolves.toBeUndefined();

    on(`FROM "agent_bob".schema_meta`, rows({ nspname: "agent_bob", agent_id: "octogee-alice-coach" }));
    await expect(assertNoUserAgentStores(ADMIN_DSN, { uid: "uid-alice", slug: "alice" })).rejects.toThrow("PostgreSQL agent stores remain");
  });

  it("revokes database CREATE from the erased user's owner once no live login uses it", async () => {
    on((sql, params) => sql.includes("aclexplode(d.datacl)") && params[0] === builderRole("uid-alice"), rows({ privilege_type: "CREATE" }));
    const custody = { assertCurrent: current, assertWritersStopped: async () => [], bindTargets: async () => [] };
    await eraseUserAgentStores(ADMIN_DSN, { uid: "uid-alice", slug: "alice" }, custody);
    expect(statements()).toContain(`REVOKE CREATE ON DATABASE "${DB}" FROM "${builderRole("uid-alice")}"`);
    expect(lockKeys()).toEqual(["octogee-agent-store-credentials:user:uid-alice", "octogee-agent-store-credentials:shared-catalog"]);

    state.calls = [];
    on("WITH RECURSIVE members(oid)", rows({ rolname: loginRole("isolated-alice") }));
    await eraseUserAgentStores(ADMIN_DSN, { uid: "uid-alice", slug: "alice" }, custody);
    expect(statements().some(sql => sql.includes("ON DATABASE"))).toBe(false);
  });
});

describe("cleanupUncommittedSharedRebuildStores", () => {
  const sourceSchema = "octogee_agent_source1111111111";
  const stagedSchema = "octogee_agent_staged2222222222";
  const otherTenantSchema = "octogee_agent_bob3333333333333";
  const stagedStoreId = "11111111-2222-4333-8444-555555555555";

  it("drops uncommitted old-target schemas for the user, skips other tenants, and revokes old-target read-only grants on source schemas", async () => {
    const oldTargetRole = slotRole("shared-broken");
    const sourceRole = slotRole("shared-source");
    on("SELECT current_user", rows({ current_user: "fixture_admin" }));
    on("SELECT n.nspname, n.oid::text AS oid FROM pg_catalog.pg_namespace n", rows(
      { nspname: otherTenantSchema, oid: "1001" },
      { nspname: stagedSchema, oid: "1002" },
    ));
    on("c.relname = 'schema_meta' AND c.relkind = 'r'", rows({}));
    on(`SELECT agent_id FROM "${otherTenantSchema}".schema_meta`, rows({ agent_id: "octogee-bob-coach" }));
    on(`SELECT agent_id FROM "${stagedSchema}".schema_meta`, rows({ agent_id: "octogee-alice-coach" }));
    on(`SELECT c.relname FROM pg_catalog.pg_class c`, rows({ relname: "schema_meta" }, { relname: "openclaw_schema_meta" }));
    on(`SELECT store, store_id FROM "${stagedSchema}".openclaw_schema_meta`, rows({ store: "agent", store_id: stagedStoreId }));
    on(`SELECT role, agent_id FROM "${stagedSchema}".schema_meta`, rows({ role: "agent", agent_id: "octogee-alice-coach" }));
    on((sql, params) => sql.includes("WHERE n.oid = $1::oid OR n.nspname = $2") && params[1] === stagedSchema,
      rows({ nspname: stagedSchema, oid: "1002", rolname: oldTargetRole }));
    on((sql, params) => sql.includes("WHERE n.nspname = $1") && sql.includes("SELECT r.rolname") && params[0] === sourceSchema,
      rows({ rolname: sourceRole }));
    on((sql, params) => sql.includes("a.privilege_type <> 'USAGE'") && params[0] === sourceSchema,
      rows({ rolname: oldTargetRole }));

    const assertCurrent = vi.fn(async () => undefined);
    const result = await cleanupUncommittedSharedRebuildStores(ADMIN_DSN, {
      uid: "uid-alice",
      slug: "alice",
      oldTargetGatewayId: "shared-broken",
      sourceSchemas: [sourceSchema],
      assertCurrent,
    });

    expect(result).toEqual({
      droppedSchemas: [stagedSchema],
      revokedSourceSchemas: [sourceSchema],
    });
    expect(assertCurrent).toHaveBeenCalledTimes(3);
    expect(statements()).toContain(`DROP SCHEMA "${stagedSchema}" RESTRICT`);
    expect(statements()).not.toContain(`DROP SCHEMA "${otherTenantSchema}" RESTRICT`);
    expect(statements()).not.toContain(`DROP SCHEMA "${sourceSchema}" RESTRICT`);
    expect(statements()).toContain(
      `REVOKE SELECT ON ALL TABLES IN SCHEMA "${sourceSchema}" FROM "${oldTargetRole}";\n` +
      `REVOKE USAGE ON SCHEMA "${sourceSchema}" FROM "${oldTargetRole}"`,
    );
    expect(statements().at(-1)).toBe("COMMIT");
  });

  it("refuses and rolls back if any source schema is owned by the old target role", async () => {
    on("SELECT current_user", rows({ current_user: "fixture_admin" }));
    on("SELECT n.nspname, n.oid::text AS oid FROM pg_catalog.pg_namespace n", rows(
      { nspname: sourceSchema, oid: "2001" },
    ));

    await expect(cleanupUncommittedSharedRebuildStores(ADMIN_DSN, {
      uid: "uid-alice",
      slug: "alice",
      oldTargetGatewayId: "shared-broken",
      sourceSchemas: [sourceSchema],
      assertCurrent: current,
    })).rejects.toThrow(/source schema.*owned by old target role/i);
    expect(statements().some(sql => sql.includes("DROP SCHEMA"))).toBe(false);
    expect(statements().at(-1)).toBe("ROLLBACK");
  });

  it("refuses and rolls back before dropping target schemas when requireSourceSchemasPresent is true and a source schema is missing", async () => {
    on("SELECT current_user", rows({ current_user: "fixture_admin" }));
    on((sql, params) => sql.includes("WHERE n.nspname = $1") && sql.includes("SELECT r.rolname") && params[0] === sourceSchema,
      rows());

    await expect(cleanupUncommittedSharedRebuildStores(ADMIN_DSN, {
      uid: "uid-alice",
      slug: "alice",
      oldTargetGatewayId: "shared-broken",
      sourceSchemas: [sourceSchema],
      requireSourceSchemasPresent: true,
      assertCurrent: current,
    })).rejects.toThrow(/source schema.*missing/i);
    expect(statements().some(sql => sql.includes("DROP SCHEMA"))).toBe(false);
    expect(statements().at(-1)).toBe("ROLLBACK");
  });
});
