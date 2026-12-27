export type { HeldSharedDatabaseBarrier, HeldSharedDatabaseBinding, HeldSharedDatabaseWriterScope } from "./held-return-database-barrier.js";
import { heldReturnDatabaseBarrier, heldSharedDatabaseBarrier, type CredentialLockSubjects, type HeldReturnDatabaseBarrier, type HeldSharedDatabaseBarrier } from "./held-return-database-barrier.js";
export type { HeldDatabaseWriterBinding, HeldDatabaseWriterScope } from "./held-return-database-barrier.js";
import { assertTrustedAgentStoreRoutines, assertTrustedAgentStoreViews } from "./agent-store-routines.js";
import { assertSameAgentStoreCell, effectiveAgentStoreShardId, type AgentStoreCellRegistry } from "./agent-store-cells.js";
import { createHash } from "node:crypto";
import pg, { type PoolClient } from "pg";
import { agentIdBelongsToSlug } from "@octogee/shared/types/agent-models";

export type AgentStoreAdminSource = string | AgentStoreCellRegistry;

function resolveCellAdminDsn(source: AgentStoreAdminSource, shardId?: string | null): string {
  return typeof source === "string" ? source : source.resolveAdminDsn(shardId);
}

function cacheByCell<T>(registry: AgentStoreCellRegistry, build: (shardId: string) => T): (shardId?: string | null) => T {
  const entries = new Map<string, T>();
  return (shardId?: string | null) => {
    const key = effectiveAgentStoreShardId(shardId);
    if (!registry.hasCell(key)) {
      throw new Error(`No PostgreSQL agent-store admin DSN configured for cell ${key}`);
    }
    let existing = entries.get(key);
    if (!existing) {
      existing = build(key);
      entries.set(key, existing);
    }
    return existing;
  };
}

const identifier = pg.escapeIdentifier;
const literal = pg.escapeLiteral;
const AGENT_STORE_SEARCH_PATH = "SET LOCAL search_path = pg_catalog";
const AGENT_STORE_LOCK = "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))";
const AGENT_STORE_TRY_LOCK = "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0)) AS acquired";
const SHARED_CATALOG_LOCK_KEY = "octogee-agent-store-credentials:shared-catalog";
// One login serves the whole gateway, including Native workers and the supervisor.
// A single KIND agent turn exhausted the old cap before reaching the model broker.
const PREVIOUS_GATEWAY_LOGIN_CONNECTION_LIMIT = 16;
const CONNECTIONS_PER_GATEWAY_POD = 40;
const AGENT_STORE_CREDENTIAL_LOCK_WAIT = "SET LOCAL lock_timeout = '60s'";
const AGENT_STORE_RELATION_LOCK_WAIT = "SET LOCAL lock_timeout = '2s'";
const AGENT_STORE_HANDOFF_STATEMENT_TIMEOUT = "SET LOCAL statement_timeout = '30s'";
const roleFor = (kind: string, id: string) => `octogee_${kind}_${createHash("sha256").update(id).digest("hex").slice(0, 24)}`;
const sharedSlotRoleFor = (scope: string, gatewayId: string) => roleFor("shared", `${scope}:${gatewayId}`);
const legacySharedPoolRoleFor = (scope: string) => roleFor("shared", scope);
const isSharedSlotRole = (rolname: string) => /^octogee_shared_[0-9a-f]{24}$/.test(rolname);

type Queryable = Pick<PoolClient, "query">;

async function resolveSharedOwnerRole(client: Queryable, scope: string, gatewayId: string): Promise<string> {
  const slotRole = sharedSlotRoleFor(scope, gatewayId);
  const legacyPoolRole = legacySharedPoolRoleFor(scope);
  const login = roleFor("gateway", `${scope}:${gatewayId}`);
  const memberships = await client.query<{ rolname: string }>(
    "SELECT parent.rolname FROM pg_auth_members m JOIN pg_roles parent ON parent.oid = m.roleid JOIN pg_roles member ON member.oid = m.member WHERE member.rolname = $1 AND parent.rolname IN ($2, $3)",
    [login, slotRole, legacyPoolRole],
  );
  const parents = new Set(memberships.rows.map(row => row.rolname));
  if (parents.has(legacyPoolRole) && !parents.has(slotRole)) return legacyPoolRole;
  return slotRole;
}

function credentialLockKeys({ gatewayIds, uids }: CredentialLockSubjects): string[] {
  const keys = [
    ...gatewayIds.map(gatewayId => `octogee-agent-store-credentials:gateway:${gatewayId}`),
    ...uids.map(uid => `octogee-agent-store-credentials:user:${uid}`),
  ];
  return [...new Set(keys)].sort();
}

async function lockCredentialSubjects(client: Queryable, subjects: CredentialLockSubjects): Promise<void> {
  for (const key of credentialLockKeys(subjects)) await client.query(AGENT_STORE_LOCK, [key]);
}

async function tryLockCredentialSubjects(client: Queryable, subjects: CredentialLockSubjects): Promise<boolean> {
  for (const key of credentialLockKeys(subjects)) {
    const lock = await client.query<{ acquired: boolean }>(AGENT_STORE_TRY_LOCK, [key]);
    if (lock.rows[0]?.acquired !== true) return false;
  }
  return true;
}

async function explicitDatabasePrivileges(client: Queryable, role: string): Promise<Set<string>> {
  const result = await client.query<{ privilege_type: string }>(`
    SELECT a.privilege_type
    FROM pg_database d CROSS JOIN LATERAL aclexplode(d.datacl) a
    JOIN pg_roles r ON r.oid = a.grantee
    WHERE d.datname = current_database() AND r.rolname = $1`, [role]);
  return new Set(result.rows.map(row => row.privilege_type));
}

async function grantDatabaseAccess(client: Queryable, database: string, owner: string): Promise<void> {
  const granted = await explicitDatabasePrivileges(client, owner);
  if (granted.has("CONNECT") && granted.has("CREATE")) return;
  await client.query(AGENT_STORE_LOCK, [SHARED_CATALOG_LOCK_KEY]);
  await client.query(`GRANT CONNECT, CREATE ON DATABASE ${identifier(database)} TO ${identifier(owner)}`);
}

async function revokeDatabaseCreate(client: Queryable, database: string, role: string): Promise<void> {
  if (!(await explicitDatabasePrivileges(client, role)).has("CREATE")) return;
  await client.query(AGENT_STORE_LOCK, [SHARED_CATALOG_LOCK_KEY]);
  await client.query(`REVOKE CREATE ON DATABASE ${identifier(database)} FROM ${identifier(role)}`);
}

async function adoptRole(client: Queryable, admin: string, role: string): Promise<void> {
  const held = await client.query(`
    SELECT 1 FROM pg_auth_members m
    JOIN pg_roles r ON r.oid = m.roleid JOIN pg_roles a ON a.oid = m.member
    WHERE r.rolname = $1 AND a.rolname = $2 AND m.inherit_option AND m.set_option`, [role, admin]);
  if (held.rowCount) return;
  await client.query(AGENT_STORE_LOCK, [SHARED_CATALOG_LOCK_KEY]);
  await client.query(`GRANT ${identifier(role)} TO ${identifier(admin)} WITH INHERIT TRUE, SET TRUE`);
}

async function configureGatewayLogin(client: Queryable, login: string, token: string, shared: boolean): Promise<void> {
  // This ALTER locks the PostgreSQL role tuple until COMMIT. Read the limit
  // only after the lock so a hold installed while we waited takes priority.
  await client.query(`ALTER ROLE ${identifier(login)} LOGIN PASSWORD ${literal(token)}`);
  const { rows: [role] } = await client.query<{ rolconnlimit: number }>("SELECT rolconnlimit FROM pg_roles WHERE rolname = $1", [login]);
  // Both Shared pods authenticate as the same login during replacement.
  const budget = shared ? 2 * CONNECTIONS_PER_GATEWAY_POD : CONNECTIONS_PER_GATEWAY_POD;
  const limit = role?.rolconnlimit;
  if (limit !== undefined && limit >= 0 && limit <= budget &&
      limit !== PREVIOUS_GATEWAY_LOGIN_CONNECTION_LIMIT &&
      !(shared && limit === CONNECTIONS_PER_GATEWAY_POD)) return;
  await client.query(`ALTER ROLE ${identifier(login)} CONNECTION LIMIT ${budget}`);
}

export interface AgentStoreGatewayIdentity {
  gatewayId: string;
  gatewayClass: "shared" | "isolated";
  token: string;
  agentStoreShardId?: string | null;
  user?: { uid: string; slug: string; agentStoreShardId?: string | null };
}

type SchemaRelation = { oid: string; relname: string; relkind: string; seqcache: string | null };

function lockSchemaRelation(schema: string, source: string, object: SchemaRelation, columns: string[], admittedViewOids: readonly string[]): string[] {
  const statements: string[] = [];
  if (object.relkind === "S") {
    const cache = String(object.seqcache);
    if (!/^\d+$/.test(cache) || BigInt(cache) <= 0n) throw new Error(`unsafe agent-store schema ${schema}: invalid sequence cache`);
    statements.push(`ALTER SEQUENCE ${identifier(schema)}.${identifier(object.relname)} CACHE ${cache}`);
  } else if (object.relkind === "r" || object.relkind === "p" || (object.relkind === "v" && admittedViewOids.includes(object.oid))) {
    statements.push(`LOCK TABLE ${identifier(schema)}.${identifier(object.relname)} IN ACCESS EXCLUSIVE MODE`);
  } else {
    throw new Error(`unsafe agent-store schema ${schema}: unsupported relation kind`);
  }
  const kind = object.relkind === "S" ? "SEQUENCE" : "TABLE";
  statements.push(`GRANT ALL ON ${kind} ${identifier(schema)}.${identifier(object.relname)} TO ${identifier(source)}`);
  if (kind === "TABLE" && columns.length) {
    statements.push(`GRANT SELECT (${columns.map(identifier).join(", ")}) ON ${identifier(schema)}.${identifier(object.relname)} TO ${identifier(source)}`);
  }
  return statements;
}

const READ_ONLY_REBUILD_GRANTEES = `
  WITH namespace AS (
    SELECT oid, nspowner, nspacl
    FROM pg_catalog.pg_namespace
    WHERE nspname = $1
  ),
  relations AS (
    SELECT oid, relkind, relacl
    FROM pg_catalog.pg_class
    WHERE relnamespace = (SELECT oid FROM namespace)
  ),
  acl_entries AS (
    SELECT a.grantee AS oid, true AS from_object,
      (a.privilege_type <> 'USAGE' OR a.is_grantable) AS bad
    FROM namespace n, LATERAL pg_catalog.aclexplode(n.nspacl) a
    WHERE n.nspacl IS NOT NULL
    UNION ALL
    SELECT a.grantee AS oid, true AS from_object,
      (c.relkind NOT IN ('r', 'p', 'v') OR a.privilege_type <> 'SELECT' OR a.is_grantable) AS bad
    FROM relations c, LATERAL pg_catalog.aclexplode(c.relacl) a
    WHERE c.relacl IS NOT NULL
    UNION ALL
    SELECT a.grantee AS oid, false AS from_object, true AS bad
    FROM relations c
    JOIN pg_catalog.pg_attribute col ON col.attrelid = c.oid,
    LATERAL pg_catalog.aclexplode(col.attacl) a
    WHERE col.attacl IS NOT NULL
  ),
  grantee_summary AS (
    SELECT oid
    FROM acl_entries
    GROUP BY oid
    HAVING bool_or(from_object) AND NOT bool_or(bad)
  )
  SELECT r.rolname
  FROM namespace n
  JOIN grantee_summary g ON g.oid <> n.nspowner
  JOIN pg_catalog.pg_roles r ON r.oid = g.oid
    AND NOT r.rolcanlogin AND r.rolname ~ '^octogee_(shared|builder)_[0-9a-f]{24}$'
  ORDER BY r.rolname`;

async function revokeReadOnlyRebuildGrants(client: Queryable, schema: string): Promise<void> {
  const grantees = await client.query<{ rolname: string }>(READ_ONLY_REBUILD_GRANTEES, [schema]);
  if (!grantees.rows.length) return;
  const revokes = grantees.rows.flatMap(({ rolname }) => [
    `REVOKE SELECT ON ALL TABLES IN SCHEMA ${identifier(schema)} FROM ${identifier(rolname)}`,
    `REVOKE USAGE ON SCHEMA ${identifier(schema)} FROM ${identifier(rolname)}`,
  ]);
  await client.query(revokes.join(";\n"));
}

async function transferSchemaOwnership(client: PoolClient, schema: string, owner: string, family: "agent" | "neutral"): Promise<void> {
  const objects = await client.query<SchemaRelation>("SELECT c.oid::text AS oid, c.relname, c.relkind, s.seqcache FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace LEFT JOIN pg_sequence s ON s.seqrelid = c.oid WHERE n.nspname = $1 AND c.relkind IN ('r','p','S','v','m','f') ORDER BY c.relkind = 'S'", [schema]);
  const functions = await client.query("SELECT p.oid::regprocedure::text AS signature, p.procost FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1 AND p.prokind = 'f' ORDER BY p.oid", [schema]);
  if (family === "agent") {
    const { rows: [{ rolname: source }] } = await client.query("SELECT r.rolname FROM pg_namespace n JOIN pg_roles r ON r.oid = n.nspowner WHERE n.nspname = $1", [schema]);
    await client.query(`GRANT ALL ON SCHEMA ${identifier(schema)} TO ${identifier(source)}`);
    const columns = await client.query<{ relname: string; attname: string }>("SELECT c.relname, a.attname FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND a.attnum > 0 AND NOT a.attisdropped ORDER BY c.relname, a.attnum", [schema]);
    const viewOids = objects.rows.filter(object => object.relkind === "v").map(object => object.oid);
    if (viewOids.length) await assertTrustedAgentStoreViews(client, schema, viewOids);
    const locks = objects.rows.flatMap(object => lockSchemaRelation(schema, source, object,
      columns.rows.filter(column => column.relname === object.relname).map(column => column.attname), viewOids));
    if (locks.length) await client.query(locks.join(";\n"));
    const functionLocks = functions.rows.map(({ signature, procost }) => {
      if (!Number.isFinite(procost) || procost <= 0) throw new Error(`unsafe agent-store schema ${schema}: invalid function cost`);
      return `ALTER FUNCTION ${signature} COST ${procost}`;
    });
    if (functionLocks.length) await client.query(functionLocks.join(";\n"));
    if (viewOids.length) await assertTrustedAgentStoreViews(client, schema, viewOids);
    await revokeReadOnlyRebuildGrants(client, schema);
    await assertSafeSchemaOwnershipTransfer(client, schema, viewOids);
    await assertTrustedAgentStoreRoutines(client, schema);
  }
  const changes = [`ALTER SCHEMA ${identifier(schema)} OWNER TO ${identifier(owner)}`];
  for (const object of objects.rows) {
    const tableKind = object.relkind === "v" ? "VIEW" : "TABLE";
    const kind = object.relkind === "S" ? "SEQUENCE" : tableKind;
    changes.push(`ALTER ${kind} ${identifier(schema)}.${identifier(object.relname)} OWNER TO ${identifier(owner)}`);
  }
  for (const { signature } of functions.rows) {
    changes.push(`REVOKE ALL ON FUNCTION ${signature} FROM PUBLIC`, `ALTER FUNCTION ${signature} OWNER TO ${identifier(owner)}`);
  }
  const configurations = await client.query("SELECT cfgname FROM pg_ts_config c JOIN pg_namespace n ON n.oid = c.cfgnamespace WHERE n.nspname = $1", [schema]);
  for (const { cfgname } of configurations.rows) changes.push(`ALTER TEXT SEARCH CONFIGURATION ${identifier(schema)}.${identifier(cfgname)} OWNER TO ${identifier(owner)}`);
  await client.query(changes.join(";\n"));
}

async function assertSafeSchemaOwnershipTransfer(client: Pick<PoolClient, "query">, schema: string, admittedViewOids: readonly string[] = []): Promise<void> {
  const unsafe = await client.query(`
    WITH namespace AS (SELECT oid, nspowner, nspacl FROM pg_catalog.pg_namespace WHERE nspname = $1),
    relations AS (SELECT c.* FROM pg_catalog.pg_class c JOIN namespace n ON n.oid = c.relnamespace)
    SELECT 'schema grants' AS reason FROM namespace n, LATERAL pg_catalog.aclexplode(n.nspacl) a WHERE a.grantee <> n.nspowner
    UNION ALL SELECT 'relation grants' FROM relations r, LATERAL pg_catalog.aclexplode(r.relacl) a WHERE a.grantee <> r.relowner
    UNION ALL SELECT 'column grants' FROM relations r JOIN pg_catalog.pg_attribute c ON c.attrelid = r.oid, LATERAL pg_catalog.aclexplode(c.attacl) a WHERE a.grantee <> r.relowner
    UNION ALL SELECT 'routine privileges' FROM pg_catalog.pg_proc p JOIN namespace n ON n.oid = p.pronamespace
      WHERE p.prosecdef OR p.prokind <> 'f' OR p.proowner <> n.nspowner
        OR EXISTS (SELECT 1 FROM pg_catalog.aclexplode(p.proacl) a WHERE a.grantee <> p.proowner AND (a.grantee <> 0 OR a.privilege_type <> 'EXECUTE' OR a.is_grantable))
    UNION ALL SELECT 'relation ownership or execution' FROM relations r JOIN namespace n ON n.oid = r.relnamespace
      WHERE r.relowner <> n.nspowner OR r.relrowsecurity OR r.relforcerowsecurity
        OR (r.relkind NOT IN ('r', 'S', 'i') AND NOT (
          r.relkind = 'v' AND r.oid = ANY($2::oid[])))
        OR EXISTS (SELECT 1 FROM pg_catalog.pg_inherits i WHERE i.inhrelid = r.oid OR i.inhparent = r.oid)
    UNION ALL SELECT 'rewrite rules' FROM pg_catalog.pg_rewrite w JOIN relations r ON r.oid = w.ev_class
      WHERE w.ev_class <> ALL($2::oid[])
    UNION ALL SELECT 'external trigger function' FROM pg_catalog.pg_trigger t JOIN relations r ON r.oid = t.tgrelid JOIN pg_catalog.pg_proc p ON p.oid = t.tgfoid
      WHERE NOT t.tgisinternal AND p.pronamespace <> r.relnamespace
    UNION ALL SELECT 'default grants' FROM pg_catalog.pg_default_acl d JOIN namespace n ON n.oid = d.defaclnamespace
    LIMIT 1`, [schema, admittedViewOids]);
  if (unsafe.rowCount) throw new Error(`unsafe agent-store schema ${schema}: ${unsafe.rows[0].reason}`);
}

export interface AgentStoreHandoffIdentity {
  agentId: string;
  storeId: string;
  schema: string;
}

async function assertAgentStoreIdentity(client: Queryable, store: AgentStoreHandoffIdentity): Promise<void> {
  const { schema } = store;
  const tables = await client.query("SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname IN ('schema_meta', 'openclaw_schema_meta') AND c.relkind = 'r'", [schema]);
  if (tables.rowCount !== 2) throw new Error(`Agent-store identity is missing in ${schema}`);
  await client.query(`LOCK TABLE ${identifier(schema)}.schema_meta, ${identifier(schema)}.openclaw_schema_meta IN ACCESS EXCLUSIVE MODE`);
  await client.query("SET LOCAL row_security = off");
  const types = await client.query("SELECT a.attname FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND ((c.relname = 'schema_meta' AND a.attname IN ('meta_key', 'role', 'agent_id')) OR (c.relname = 'openclaw_schema_meta' AND a.attname IN ('store', 'store_id'))) AND a.atttypid <> 'pg_catalog.text'::regtype", [schema]);
  if (types.rowCount) throw new Error(`unsafe agent-store schema ${schema}: untrusted metadata type`);
  const metadata = await client.query(`SELECT agent_id FROM ${identifier(schema)}.schema_meta WHERE meta_key = 'primary' AND role = 'agent'`);
  const engine = await client.query(`SELECT store, store_id FROM ${identifier(schema)}.openclaw_schema_meta`);
  if (metadata.rowCount !== 1 || metadata.rows[0].agent_id !== store.agentId || engine.rowCount !== 1 ||
      engine.rows[0].store !== 'agent' || engine.rows[0].store_id !== store.storeId) {
    throw new Error(`Agent-store identity changed in ${schema}`);
  }
}

async function validateStoreSourceOwner(
  client: PoolClient,
  userOwner: string,
  owner: string,
  store: AgentStoreHandoffIdentity,
): Promise<string> {
  const { rows: [current] } = await client.query<{ rolname: string; rolcanlogin: boolean }>(
    "SELECT r.rolname, r.rolcanlogin FROM pg_namespace n JOIN pg_roles r ON r.oid = n.nspowner WHERE n.nspname = $1",
    [store.schema],
  );
  const source = current?.rolname;
  if (!source || (source !== owner && source !== userOwner && (current.rolcanlogin || !isSharedSlotRole(source)))) {
    throw new Error(`Agent-store owner changed in ${store.schema}`);
  }
  await assertAgentStoreIdentity(client, store);
  return source;
}

export interface SharedStoreProof {
  uid: string;
  slug: string;
  gatewayId: string;
  agentStoreShardId?: string;
  stores: readonly AgentStoreHandoffIdentity[];
}

export async function verifySharedStoreCustody(
  registry: AgentStoreAdminSource, proof: SharedStoreProof, commit: () => Promise<boolean>,
): Promise<boolean> {
  const { uid, slug, gatewayId, stores } = proof;
  const connectionString = resolveCellAdminDsn(registry, proof.agentStoreShardId);
  const scope = decodeURIComponent(new URL(connectionString).pathname.slice(1));
  if (!scope || !uid || !gatewayId || !stores.length || stores.some(row => !agentIdBelongsToSlug(row.agentId, slug))) {
    throw new Error("Shared agent-store proof is incomplete");
  }
  const client = new pg.Client({ connectionString, connectionTimeoutMillis: 10_000 });
  await client.connect();
  try {
    await client.query("BEGIN");
    await client.query(AGENT_STORE_SEARCH_PATH);
    await client.query(AGENT_STORE_RELATION_LOCK_WAIT);
    await client.query(AGENT_STORE_HANDOFF_STATEMENT_TIMEOUT);
    await lockCredentialSubjects(client, { gatewayIds: [gatewayId], uids: [uid] });
    const owner = sharedSlotRoleFor(scope, gatewayId);
    const login = roleFor("gateway", `${scope}:${gatewayId}`);
    const membership = await client.query(`
      SELECT 1 FROM pg_auth_members m JOIN pg_roles parent ON parent.oid = m.roleid
      JOIN pg_roles child ON child.oid = m.member
      WHERE parent.rolname = $1 AND NOT parent.rolcanlogin AND child.rolname = $2 AND child.rolcanlogin
        AND NOT EXISTS (SELECT FROM pg_auth_members other WHERE other.roleid = parent.oid
          AND other.member NOT IN (child.oid, (SELECT oid FROM pg_roles WHERE rolname = current_user)))`, [owner, login]);
    if (!membership.rowCount) throw new Error("Shared agent-store slot ownership is ambiguous");
    for (const row of [...stores].sort((a, b) => a.schema.localeCompare(b.schema))) {
      await assertAgentStoreIdentity(client, row);
      const result = await client.query(`
        SELECT 1 FROM pg_namespace n JOIN pg_roles r ON r.oid = n.nspowner
        WHERE n.nspname = $1 AND r.rolname = $2
          AND NOT EXISTS (SELECT FROM aclexplode(n.nspacl) a WHERE a.grantee <> r.oid AND a.privilege_type = 'CREATE')
          AND NOT EXISTS (SELECT FROM pg_class c WHERE c.relnamespace = n.oid AND
            (c.relowner <> r.oid OR EXISTS (SELECT FROM aclexplode(c.relacl) a
              WHERE a.grantee <> r.oid AND a.privilege_type <> 'SELECT')))
          AND NOT EXISTS (SELECT FROM pg_class c JOIN pg_attribute col ON col.attrelid = c.oid
            CROSS JOIN LATERAL aclexplode(col.attacl) a WHERE c.relnamespace = n.oid
              AND a.grantee <> r.oid AND a.privilege_type <> 'SELECT')`, [row.schema, owner]);
      if (!result.rowCount) throw new Error("Shared agent-store writer changed");
    }
    return await commit();
  } finally {
    await client.end();
  }
}

async function transferStores(client: PoolClient, admin: string, userOwner: string, owner: string, stores: readonly AgentStoreHandoffIdentity[]): Promise<void> {
  for (const store of [...stores].sort((left, right) => left.schema.localeCompare(right.schema))) {
    const source = await validateStoreSourceOwner(client, userOwner, owner, store);
    if (source === owner) continue;
    if (source !== userOwner) await adoptRole(client, admin, source);
    await transferSchemaOwnership(client, store.schema, owner, "agent");
  }
}

async function grantReadOnlyStores(client: PoolClient, admin: string, userOwner: string, owner: string, stores: readonly AgentStoreHandoffIdentity[]): Promise<void> {
  for (const store of [...stores].sort((left, right) => left.schema.localeCompare(right.schema))) {
    const source = await validateStoreSourceOwner(client, userOwner, owner, store);
    if (source === owner) continue;
    if (source !== userOwner) await adoptRole(client, admin, source);
    await client.query([
      `GRANT USAGE ON SCHEMA ${identifier(store.schema)} TO ${identifier(owner)}`,
      `GRANT SELECT ON ALL TABLES IN SCHEMA ${identifier(store.schema)} TO ${identifier(owner)}`,
    ].join(";\n"));
  }
}

async function claimNeutralStores(client: PoolClient, neutral: string, owner: string): Promise<void> {
  const schemas = await client.query("SELECT n.nspname FROM pg_namespace n JOIN pg_roles r ON r.oid = n.nspowner WHERE r.rolname = $1", [neutral]);
  for (const { nspname } of schemas.rows) await transferSchemaOwnership(client, nspname, owner, "neutral");
}

async function isolateSharedRole(client: PoolClient, sharedRole: string): Promise<void> {
  const memberships = await client.query("SELECT parent.rolname FROM pg_auth_members m JOIN pg_roles parent ON parent.oid = m.roleid JOIN pg_roles member ON member.oid = m.member WHERE member.rolname = $1", [sharedRole]);
  for (const { rolname } of memberships.rows) await client.query(`REVOKE ${identifier(rolname)} FROM ${identifier(sharedRole)}`);
}

async function ensureRole(client: PoolClient, name: string): Promise<void> {
  const existing = await client.query("SELECT 1 FROM pg_roles WHERE rolname = $1", [name]);
  if (!existing.rowCount) await client.query(`CREATE ROLE ${identifier(name)} NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE`);
}

async function grantGatewayOwner(client: PoolClient, login: string, owner: string, unclaimedRole: string, claimed: boolean): Promise<void> {
  const memberships = await client.query("SELECT parent.rolname FROM pg_auth_members m JOIN pg_roles parent ON parent.oid = m.roleid JOIN pg_roles member ON member.oid = m.member WHERE member.rolname = $1", [login]);
  for (const row of memberships.rows) {
    if (row.rolname !== owner && !(claimed && row.rolname === unclaimedRole)) throw new Error("Agent-store Gateway identity changed; issue credentials for a new Gateway ID");
  }
  if (claimed && memberships.rows.some(row => row.rolname === unclaimedRole)) {
    await client.query(`GRANT ${identifier(owner)} TO ${identifier(unclaimedRole)}`);
    await client.query(`REVOKE ${identifier(unclaimedRole)} FROM ${identifier(login)}`);
  }
  await client.query(`GRANT ${identifier(owner)} TO ${identifier(login)}`);
}

function resolveProvisioningShardId(identity: AgentStoreGatewayIdentity): string {
  if (!identity.user) {
    return effectiveAgentStoreShardId(identity.agentStoreShardId);
  }
  const fallbackShardId = identity.gatewayClass === "isolated" ? identity.user.agentStoreShardId : undefined;
  return assertSameAgentStoreCell({
    uid: identity.user.uid,
    userShardId: identity.user.agentStoreShardId,
    targetGatewayId: identity.gatewayId,
    targetShardId: identity.agentStoreShardId ?? fallbackShardId,
  });
}

function assertGatewayIdentityCell(identity: AgentStoreGatewayIdentity): void {
  if (!identity.user || (identity.user.agentStoreShardId === undefined && identity.agentStoreShardId === undefined)) return;
  resolveProvisioningShardId(identity);
}

function resolveTransferShardId(
  user: { uid: string; agentStoreShardId?: string | null },
  target: AgentStoreOwnershipTarget,
): string {
  const fallbackShardId = target.gatewayClass === "isolated" ? user.agentStoreShardId : undefined;
  return assertSameAgentStoreCell({
    uid: user.uid,
    userShardId: user.agentStoreShardId,
    targetGatewayId: target.gatewayId,
    targetShardId: target.agentStoreShardId ?? fallbackShardId,
  });
}

function assertTransferIdentityCell(
  user: { uid: string; agentStoreShardId?: string | null },
  target: AgentStoreOwnershipTarget,
): void {
  if (user.agentStoreShardId === undefined && target.agentStoreShardId === undefined) return;
  resolveTransferShardId(user, target);
}

function createSingleCellCredentialProvisioner(adminDsn: string, clientDsn: string) {
  const clientUrl = new URL(clientDsn);
  const adminUrl = new URL(adminDsn);
  if (clientUrl.pathname !== adminUrl.pathname || !clientUrl.pathname.slice(1)) {
    throw new Error("Agent-store administration and Gateway URLs must select the same database");
  }
  const scope = decodeURIComponent(clientUrl.pathname.slice(1));
  const pool = new pg.Pool({ connectionString: adminDsn, max: 2, connectionTimeoutMillis: 10_000, allowExitOnIdle: true });
  pool.on("error", error => console.error("Agent-store credential connection failed", error.message));
  const provision = async (identity: AgentStoreGatewayIdentity, assertCurrent: () => Promise<void>): Promise<string> => {
    if (!identity.gatewayId || !identity.token || (identity.user && (!identity.user.uid || !identity.user.slug))) {
      throw new Error("Agent-store credentials require a complete Gateway identity");
    }
    assertGatewayIdentityCell(identity);
    const login = roleFor("gateway", `${scope}:${identity.gatewayId}`);
    const unclaimedRole = roleFor("unclaimed", `${scope}:${identity.gatewayId}`);
    const sharedOwner = !identity.user && identity.gatewayClass === "shared";
    let owner = unclaimedRole;
    if (identity.user) owner = roleFor("builder", `${scope}:${identity.user.uid}`);
    const subjects = { gatewayIds: [identity.gatewayId], uids: identity.user ? [identity.user.uid] : [] };
    const client = await pool.connect();
    try {
      await client.query("BEGIN");
      await client.query(AGENT_STORE_SEARCH_PATH);
      await lockCredentialSubjects(client, subjects);
      await assertCurrent();
      if (sharedOwner) owner = await resolveSharedOwnerRole(client, scope, identity.gatewayId);
      const { rows: [{ current_user: admin, current_database: database }] } = await client.query("SELECT current_user, current_database()");
      await ensureRole(client, owner);
      await ensureRole(client, login);
      await adoptRole(client, admin, owner);
      if (sharedOwner) await isolateSharedRole(client, owner);
      await grantDatabaseAccess(client, database, owner);
      await grantGatewayOwner(client, login, owner, unclaimedRole, Boolean(identity.user));
      await configureGatewayLogin(client, login, identity.token, sharedOwner);
      await client.query(`ALTER ROLE ${identifier(login)} SET role = ${literal(owner)}`);
      if (identity.user) {
        await claimNeutralStores(client, unclaimedRole, owner);
      }
      await assertCurrent();
      await client.query("COMMIT");
      const url = new URL(clientUrl);
      url.username = login;
      url.password = identity.token;
      return url.toString();
    } catch (error) {
      await client.query("ROLLBACK");
      throw error;
    } finally { client.release(); }
  };
  return Object.assign(provision, { close: () => pool.end() });
}

export function createAgentStoreCredentialProvisioner(
  cells: AgentStoreCellRegistry,
): (identity: AgentStoreGatewayIdentity, assertCurrent: () => Promise<void>) => Promise<string>;
export function createAgentStoreCredentialProvisioner(
  adminDsn: string,
  clientDsn: string,
): ReturnType<typeof createSingleCellCredentialProvisioner>;
export function createAgentStoreCredentialProvisioner(
  adminOrCells: AgentStoreAdminSource,
  clientDsn?: string,
) {
  if (typeof adminOrCells === "string") {
    if (!clientDsn) throw new Error("Agent-store credential provisioning requires a Gateway client URL");
    return createSingleCellCredentialProvisioner(adminOrCells, clientDsn);
  }
  const byCell = cacheByCell(adminOrCells, shardId =>
    createSingleCellCredentialProvisioner(adminOrCells.resolveAdminDsn(shardId), adminOrCells.resolveClientDsn(shardId)),
  );
  return async (identity: AgentStoreGatewayIdentity, assertCurrent: () => Promise<void>): Promise<string> => {
    const shardId = resolveProvisioningShardId(identity);
    return byCell(shardId)(
      {
        ...identity,
        agentStoreShardId: shardId,
        ...(identity.user ? { user: { ...identity.user, agentStoreShardId: shardId } } : {}),
      },
      assertCurrent,
    );
  };
}

const HELD_RETURN_STORE_CUSTODY = `
WITH RECURSIVE roles AS (
  SELECT source.oid AS source, target.oid AS target, owner.oid AS owner,
    shared.oid AS shared, source.rolcanlogin AND NOT source.rolsuper
      AND CASE WHEN $6::boolean THEN target.oid IS NULL OR NOT target.rolcanlogin ELSE target.rolcanlogin END AS valid
  FROM pg_roles source LEFT JOIN pg_roles target ON target.rolname = $2
  CROSS JOIN pg_roles owner LEFT JOIN pg_roles shared ON shared.rolname = $4
  WHERE source.rolname = $1 AND owner.rolname = $3
), target_chain(oid, can_usage, can_set) AS (
  SELECT target, true, true FROM roles WHERE target IS NOT NULL
  UNION
  SELECT m.roleid, c.can_usage AND m.inherit_option, c.can_set AND m.set_option
  FROM pg_catalog.pg_auth_members m
  JOIN target_chain c ON c.oid = m.member
  WHERE (c.can_usage AND m.inherit_option) OR (c.can_set AND m.set_option)
), target_role_oids AS (
  SELECT oid FROM target_chain
  UNION
  SELECT shared FROM roles WHERE shared IS NOT NULL
), target_roles AS (
  SELECT r.oid, r.rolsuper, r.rolcreaterole
  FROM pg_roles r
  JOIN target_role_oids t ON t.oid = r.oid
), stores AS (
  SELECT n.oid, n.nspowner
  FROM pg_namespace n WHERE n.nspname = ANY($5::text[])
), relations AS (
  SELECT c.oid, c.relkind
  FROM pg_class c JOIN stores n ON n.oid = c.relnamespace
), target_activity AS (
  SELECT activity.pid
  FROM pg_stat_activity activity JOIN roles ON activity.usesysid = roles.target OR activity.usesysid = roles.shared
  WHERE activity.datname = current_database()
)
SELECT
  (SELECT count(*)::integer FROM stores) AS found,
  EXISTS (
    SELECT FROM roles
    WHERE valid AND pg_has_role(source, owner, 'USAGE') AND pg_has_role(source, owner, 'SET')
      AND NOT EXISTS (SELECT FROM stores WHERE nspowner <> roles.owner)
  ) AS source_owns,
  EXISTS (
    SELECT FROM target_roles r, roles
    WHERE r.rolsuper OR r.rolcreaterole OR r.oid = roles.owner
      OR EXISTS (SELECT FROM stores n WHERE has_schema_privilege(r.oid, n.oid, 'USAGE,CREATE'))
      OR EXISTS (
        SELECT FROM relations c
        WHERE CASE
          WHEN c.relkind = 'S' THEN has_sequence_privilege(r.oid, c.oid, 'USAGE,UPDATE')
          WHEN c.relkind IN ('r', 'p', 'v', 'f', 'm') THEN
            has_table_privilege(r.oid, c.oid, 'INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER')
            OR has_any_column_privilege(r.oid, c.oid, 'INSERT,UPDATE')
          ELSE false
        END
      )
      OR EXISTS (
        SELECT FROM stores n JOIN pg_proc p ON p.pronamespace = n.oid
        WHERE p.prosecdef AND has_function_privilege(r.oid, p.oid, 'EXECUTE')
      )
  ) AS target_grants,
  EXISTS (
    SELECT FROM pg_locks locks JOIN relations c ON locks.relation = c.oid
    WHERE locks.database = (SELECT oid FROM pg_database WHERE datname = current_database())
      AND (locks.pid IS NULL OR locks.pid IN (SELECT pid FROM target_activity))
  ) AS target_locks,
  EXISTS (SELECT FROM pg_stat_activity JOIN roles ON pg_stat_activity.usesysid = roles.target) AS target_sessions
`;

function createSingleCellHeldReturnStoreCustodyVerifier(adminDsn: string, options?: {
  serializeCredentialChanges?: boolean;
  targetState?: "retired";
}) {
  const retired = options?.targetState === "retired";
  const serialize = retired || options?.serializeCredentialChanges === true;
  const scope = decodeURIComponent(new URL(adminDsn).pathname.slice(1));
  if (!scope) throw new Error("Held Native return store verification requires a database");
  const pool = new pg.Pool({ connectionString: adminDsn, max: 1, connectionTimeoutMillis: 10_000, statement_timeout: 5_000, allowExitOnIdle: true });
  pool.on("error", error => console.error("Held Native return store connection failed", error.message));
  return async (input: { uid: string; sourceGatewayId: string; targetGatewayId: string; schemas: string[]; agentStoreShardId?: string | null }): Promise<void> => {
    const { uid, sourceGatewayId, targetGatewayId, schemas } = input;
    if (!uid || !sourceGatewayId || !targetGatewayId || sourceGatewayId === targetGatewayId ||
        !schemas.length || new Set(schemas).size !== schemas.length || schemas.some(schema => !schema)) {
      throw new Error("Held Native return store identity is incomplete");
    }
    const inputs = [
      roleFor("gateway", `${scope}:${sourceGatewayId}`), roleFor("gateway", `${scope}:${targetGatewayId}`),
      roleFor("builder", `${scope}:${uid}`), sharedSlotRoleFor(scope, targetGatewayId), schemas, retired,
    ];
    const subjects = { gatewayIds: [sourceGatewayId, targetGatewayId], uids: [uid] };
    const { rows: [result] } = await readHeldReturnStoreCustody(pool, inputs, serialize, subjects);
    if (!result || result.found !== schemas.length || !result.source_owns || result.target_grants || result.target_locks ||
        retired && result.target_sessions) {
      throw new Error("Held Native return agent-store source custody or destination exclusion is unavailable");
    }
  };
}

export function createHeldReturnStoreCustodyVerifier(adminOrCells: AgentStoreAdminSource, options?: {
  serializeCredentialChanges?: boolean;
  targetState?: "retired";
}) {
  if (typeof adminOrCells === "string") {
    return createSingleCellHeldReturnStoreCustodyVerifier(adminOrCells, options);
  }
  const byCell = cacheByCell(adminOrCells, shardId =>
    createSingleCellHeldReturnStoreCustodyVerifier(adminOrCells.resolveAdminDsn(shardId), options),
  );
  return (input: { uid: string; sourceGatewayId: string; targetGatewayId: string; schemas: string[]; agentStoreShardId?: string | null }): Promise<void> =>
    byCell(input.agentStoreShardId)(input);
}

type HeldStoreCustody = { found: number; source_owns: boolean; target_grants: boolean; target_locks: boolean; target_sessions: boolean };

async function readHeldReturnStoreCustody(
  pool: pg.Pool,
  input: (string | string[] | boolean)[],
  serialize: boolean,
  subjects: CredentialLockSubjects,
) {
  if (!serialize) return pool.query<HeldStoreCustody>(HELD_RETURN_STORE_CUSTODY, input);
  const client = await pool.connect();
  try {
    await client.query("BEGIN READ ONLY");
    await client.query(AGENT_STORE_SEARCH_PATH);
    if (!await tryLockCredentialSubjects(client, subjects)) {
      throw new Error("Agent-store ownership is changing during old target exclusion");
    }
    const result = await client.query<HeldStoreCustody>(HELD_RETURN_STORE_CUSTODY, input);
    await client.query("COMMIT");
    return result;
  } catch (error) { await client.query("ROLLBACK"); throw error; }
  finally { client.release(); }
}

function createSingleCellCredentialRevoker(adminDsn: string) {
  const scope = decodeURIComponent(new URL(adminDsn).pathname.slice(1));
  if (!scope) throw new Error("Agent-store credential retirement requires a database");
  const pool = new pg.Pool({ connectionString: adminDsn, max: 2, connectionTimeoutMillis: 10_000, allowExitOnIdle: true });
  pool.on("error", error => console.error("Agent-store credential retirement connection failed", error.message));
  return async (gatewayId: string, assertCurrent: () => Promise<void>, _options?: { agentStoreShardId?: string | null }): Promise<void> => {
    if (!gatewayId) throw new Error("Agent-store credential retirement requires a Gateway identity");
    const login = roleFor("gateway", `${scope}:${gatewayId}`);
    const slotRole = sharedSlotRoleFor(scope, gatewayId);
    const unclaimedRole = roleFor("unclaimed", `${scope}:${gatewayId}`);
    const client = await pool.connect();
    try {
      await client.query("BEGIN");
      await client.query(AGENT_STORE_SEARCH_PATH);
      await lockCredentialSubjects(client, { gatewayIds: [gatewayId], uids: [] });
      await assertCurrent();
      const role = await client.query("SELECT oid FROM pg_roles WHERE rolname = $1", [login]);
      if (role.rowCount) {
        await terminateGatewaySessions(client, gatewayId, login, role.rows[0].oid);
        await client.query(`ALTER ROLE ${identifier(login)} NOLOGIN`);
      }
      await revokeDatabaseCreate(client, scope, slotRole);
      await revokeDatabaseCreate(client, scope, unclaimedRole);
      await assertCurrent();
      await client.query("COMMIT");
    } catch (error) {
      await client.query("ROLLBACK");
      throw error;
    } finally { client.release(); }
  };
}

export function createAgentStoreCredentialRevoker(adminOrCells: AgentStoreAdminSource) {
  if (typeof adminOrCells === "string") {
    return createSingleCellCredentialRevoker(adminOrCells);
  }
  const byCell = cacheByCell(adminOrCells, shardId =>
    createSingleCellCredentialRevoker(adminOrCells.resolveAdminDsn(shardId)),
  );
  return (gatewayId: string, assertCurrent: () => Promise<void>, options?: { agentStoreShardId?: string | null }): Promise<void> =>
    byCell(options?.agentStoreShardId)(gatewayId, assertCurrent, options);
}

const GATEWAY_SESSION_DRAIN_TIMEOUT_MS = 5_000;
const OTHER_SESSIONS_OF_ROLE = "FROM pg_stat_activity WHERE usesysid = $1 AND pid <> pg_backend_pid()";

async function roleHasOtherSessions(client: PoolClient, roleOid: number): Promise<boolean> {
  await client.query("SELECT pg_stat_clear_snapshot()");
  return (await client.query(`SELECT 1 ${OTHER_SESSIONS_OF_ROLE} LIMIT 1`, [roleOid])).rowCount === 1;
}

async function terminateGatewaySessions(client: PoolClient, gatewayId: string, login: string, roleOid: number): Promise<void> {
  if (await roleHasOtherSessions(client, roleOid)) {
    await client.query(`GRANT ${identifier(login)} TO CURRENT_USER WITH SET TRUE`);
    await client.query(`SET LOCAL ROLE ${identifier(login)}`);
    await client.query(`SELECT pg_terminate_backend(pid) ${OTHER_SESSIONS_OF_ROLE}`, [roleOid]);
    await client.query("RESET ROLE");
    await client.query(`REVOKE ${identifier(login)} FROM CURRENT_USER`);
  }
  const deadline = Date.now() + GATEWAY_SESSION_DRAIN_TIMEOUT_MS;
  while (await roleHasOtherSessions(client, roleOid)) {
    if (Date.now() >= deadline) throw new Error(`Agent-store Gateway ${gatewayId} still has database sessions`);
    await client.query("SELECT pg_sleep(0.1)");
  }
}

function createSingleCellCredentialRetirementVerifier(adminDsn: string) {
  const scope = decodeURIComponent(new URL(adminDsn).pathname.slice(1));
  if (!scope) throw new Error("Agent-store retirement verification requires a database");
  const pool = new pg.Pool({ connectionString: adminDsn, max: 2, connectionTimeoutMillis: 10_000, query_timeout: 5_000, allowExitOnIdle: true });
  pool.on("error", error => console.error("Agent-store retirement verification connection failed", error.message));
  return async (gatewayId: string, assertCurrent: () => Promise<void>, _options?: { agentStoreShardId?: string | null }): Promise<boolean> => {
    if (!gatewayId) throw new Error("Agent-store retirement verification requires a Gateway identity");
    const login = roleFor("gateway", `${scope}:${gatewayId}`), client = await pool.connect();
    try {
      await client.query("BEGIN READ ONLY");
      await client.query(AGENT_STORE_SEARCH_PATH);
      await client.query("SET LOCAL statement_timeout = '5000ms'");
      if (!await tryLockCredentialSubjects(client, { gatewayIds: [gatewayId], uids: [] })) {
        await client.query("ROLLBACK");
        return false;
      }
      await assertCurrent();
      const role = await client.query("SELECT oid, rolcanlogin FROM pg_roles WHERE rolname = $1", [login]);
      const sessions = await client.query("SELECT 1 FROM pg_stat_activity WHERE usename = $1 OR usesysid = $2 LIMIT 1", [login, role.rows[0]?.oid ?? null]);
      await assertCurrent();
      await client.query("COMMIT");
      return !role.rows.some(row => row.rolcanlogin) && sessions.rowCount === 0;
    } catch (error) { await client.query("ROLLBACK"); throw error; }
    finally { client.release(); }
  };
}

export function createAgentStoreCredentialRetirementVerifier(adminOrCells: AgentStoreAdminSource) {
  if (typeof adminOrCells === "string") {
    return createSingleCellCredentialRetirementVerifier(adminOrCells);
  }
  const byCell = cacheByCell(adminOrCells, shardId =>
    createSingleCellCredentialRetirementVerifier(adminOrCells.resolveAdminDsn(shardId)),
  );
  return (gatewayId: string, assertCurrent: () => Promise<void>, options?: { agentStoreShardId?: string | null }): Promise<boolean> =>
    byCell(options?.agentStoreShardId)(gatewayId, assertCurrent, options);
}

export interface AgentStoreOwnershipTarget {
  gatewayClass: "shared" | "isolated";
  gatewayId: string;
  agentStoreShardId?: string | null;
  grantReadOnly?: true;
}

function createSingleCellOwnershipTransferer(
  adminDsn: string,
  readStores: (user: { uid: string; slug: string }) => Promise<readonly AgentStoreHandoffIdentity[]>,
) {
  const scope = decodeURIComponent(new URL(adminDsn).pathname.slice(1));
  if (!scope) throw new Error("Agent-store ownership transfer requires a database");
  const pool = new pg.Pool({ connectionString: adminDsn, max: 2, connectionTimeoutMillis: 10_000, allowExitOnIdle: true });
  pool.on("error", error => console.error("Agent-store ownership connection failed", error.message));
  return async (
    user: { uid: string; slug: string; agentStoreShardId?: string | null },
    target: AgentStoreOwnershipTarget,
    assertCurrent?: () => Promise<void>,
  ): Promise<void> => {
    if (!user.uid || !user.slug) throw new Error("Agent-store ownership transfer requires a complete user identity");
    if (!target.gatewayId) throw new Error("Agent-store ownership transfer requires the target Gateway identity");
    assertTransferIdentityCell(user, target);
    const userOwner = roleFor("builder", `${scope}:${user.uid}`);
    const sharedOwner = target.gatewayClass === "shared";
    const client = await pool.connect();
    try {
      await client.query("BEGIN");
      await client.query(AGENT_STORE_SEARCH_PATH);
      await client.query(AGENT_STORE_CREDENTIAL_LOCK_WAIT);
      await lockCredentialSubjects(client, { gatewayIds: [target.gatewayId], uids: [user.uid] });
      await assertCurrent?.();
      const stores = await readStores(user);
      if (new Set(stores.map(store => store.schema)).size !== stores.length ||
          new Set(stores.map(store => store.storeId)).size !== stores.length ||
          new Set(stores.map(store => store.agentId)).size !== stores.length ||
          stores.some(store => !agentIdBelongsToSlug(store.agentId, user.slug) ||
            !/^[a-z_][a-z0-9_]{0,62}$/.test(store.schema) ||
            !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(store.storeId))) {
        throw new Error("Agent-store handoff inventory is invalid or ambiguous");
      }
      const owner = sharedOwner ? await resolveSharedOwnerRole(client, scope, target.gatewayId) : userOwner;
      const { rows: [{ current_user: admin }] } = await client.query("SELECT current_user");
      await ensureRole(client, userOwner);
      await adoptRole(client, admin, userOwner);
      if (sharedOwner) {
        await ensureRole(client, owner);
        await adoptRole(client, admin, owner);
        await isolateSharedRole(client, owner);
      }
      if (stores.length) await grantDatabaseAccess(client, scope, owner);
      await client.query(AGENT_STORE_RELATION_LOCK_WAIT);
      await client.query(AGENT_STORE_HANDOFF_STATEMENT_TIMEOUT);
      if (target.grantReadOnly) {
        await grantReadOnlyStores(client, admin, userOwner, owner, stores);
      } else {
        await transferStores(client, admin, userOwner, owner, stores);
      }
      await assertCurrent?.();
      await client.query("COMMIT");
    } catch (error) {
      await client.query("ROLLBACK");
      throw error;
    } finally { client.release(); }
  };
}

export function createAgentStoreOwnershipTransferer(
  adminOrCells: AgentStoreAdminSource,
  readStores: (user: { uid: string; slug: string }) => Promise<readonly AgentStoreHandoffIdentity[]>,
) {
  if (typeof adminOrCells === "string") {
    return createSingleCellOwnershipTransferer(adminOrCells, readStores);
  }
  const byCell = cacheByCell(adminOrCells, shardId =>
    createSingleCellOwnershipTransferer(adminOrCells.resolveAdminDsn(shardId), readStores),
  );
  return async (
    user: { uid: string; slug: string; agentStoreShardId?: string | null },
    target: AgentStoreOwnershipTarget,
    assertCurrent?: () => Promise<void>,
  ): Promise<void> => {
    const shardId = resolveTransferShardId(user, target);
    return byCell(shardId)(
      { ...user, agentStoreShardId: shardId },
      { ...target, agentStoreShardId: shardId },
      assertCurrent,
    );
  };
}

type CandidateSchemaRow = {
  nspname: string;
  oid: string;
  rolname: string;
  has_schema_meta_table: boolean;
  bad_meta_type: boolean;
};

const SHARED_SCHEMA_META_BATCH_SIZE = 200;

const ERASURE_CANDIDATES_WITH_METADATA_SQL = `
  WITH candidates AS (
    SELECT n.oid, n.nspname, r.rolname
    FROM pg_catalog.pg_namespace n
    JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner
    WHERE r.rolname = $1
      OR (r.rolname ~ '^octogee_shared_[0-9a-f]{24}$' AND NOT r.rolcanlogin)
      OR ((r.rolname LIKE 'octogee_gateway_%' OR r.rolname LIKE 'octogee_unclaimed_%')
        AND r.oid IN (SELECT m.member FROM pg_catalog.pg_auth_members m JOIN pg_catalog.pg_roles parent ON parent.oid = m.roleid WHERE parent.rolname = $1))
  ),
  meta_classes AS (
    SELECT c.relnamespace,
      bool_or(c.relname = 'schema_meta' AND c.relkind = 'r') AS has_schema_meta_table,
      bool_or(EXISTS (
        SELECT 1 FROM pg_catalog.pg_attribute a
        WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
          AND ((c.relname = 'schema_meta' AND a.attname IN ('meta_key', 'role', 'agent_id'))
            OR (c.relname = 'openclaw_schema_meta' AND a.attname IN ('store', 'store_id')))
          AND a.atttypid <> 'pg_catalog.text'::regtype
      )) AS bad_meta_type
    FROM pg_catalog.pg_class c
    JOIN candidates cand ON cand.oid = c.relnamespace
    WHERE c.relname IN ('schema_meta', 'openclaw_schema_meta')
    GROUP BY c.relnamespace
  )
  SELECT cand.nspname, cand.oid::text AS oid, cand.rolname,
    coalesce(mc.has_schema_meta_table, false) AS has_schema_meta_table,
    coalesce(mc.bad_meta_type, false) AS bad_meta_type
  FROM candidates cand
  LEFT JOIN meta_classes mc ON mc.relnamespace = cand.oid
  ORDER BY cand.nspname`;

async function findMatchingSharedAgentSchemas(
  client: pg.Client,
  schemas: readonly string[],
  slug: string,
): Promise<Set<string>> {
  const matched = new Set<string>();
  const coachId = `octogee-${slug}-coach`;
  const projPrefix = `octogee-${slug}-proj-`;
  for (let i = 0; i < schemas.length; i += SHARED_SCHEMA_META_BATCH_SIZE) {
    const batch = schemas.slice(i, i + SHARED_SCHEMA_META_BATCH_SIZE);
    const sql = batch
      .map(
        (schema) =>
          `SELECT ${literal(schema)} AS nspname, agent_id FROM ${identifier(schema)}.schema_meta WHERE meta_key = 'primary' AND role = 'agent' AND (agent_id = $1 OR starts_with(agent_id, $2))`,
      )
      .join(" UNION ALL ");
    const result = await client.query<{ nspname: string; agent_id: string }>(sql, [coachId, projPrefix]);
    for (const row of result.rows) {
      if (agentIdBelongsToSlug(row.agent_id, slug)) matched.add(row.nspname);
    }
  }
  return matched;
}

async function assertNoUserAgentStoresInDatabase(
  adminDsn: string,
  user: { uid: string; slug: string },
): Promise<void> {
  const scope = decodeURIComponent(new URL(adminDsn).pathname.slice(1));
  const owner = roleFor("builder", `${scope}:${user.uid}`);
  const client = new pg.Client({ connectionString: adminDsn, connectionTimeoutMillis: 10_000 });
  await client.connect();
  try {
    await client.query("SET search_path = pg_catalog");
    const namespaces = await client.query<CandidateSchemaRow>(ERASURE_CANDIDATES_WITH_METADATA_SQL, [owner]);
    const sharedSchemas: string[] = [];
    for (const row of namespaces.rows) {
      if (!isSharedSlotRole(row.rolname)) {
        throw new Error(`PostgreSQL agent stores remain for user ${user.slug}; explicit database erasure is required before account deletion can complete`);
      }
      if (!row.has_schema_meta_table) continue;
      if (row.bad_meta_type) {
        throw new Error(`Agent-store erasure metadata type changed: ${row.nspname}`);
      }
      sharedSchemas.push(row.nspname);
    }
    if (sharedSchemas.length > 0) {
      const matched = await findMatchingSharedAgentSchemas(client, sharedSchemas, user.slug);
      if (matched.size > 0) {
        throw new Error(`PostgreSQL agent stores remain for user ${user.slug}; explicit database erasure is required before account deletion can complete`);
      }
    }
  } finally { await client.end(); }
}

export async function assertNoUserAgentStores(
  adminOrCells: AgentStoreAdminSource,
  user: { uid: string; slug: string; agentStoreShardId?: string | null },
): Promise<void> {
  if (!user.uid || !user.slug) throw new Error("Agent-store verification requires a complete user identity");
  if (typeof adminOrCells === "string") {
    await assertNoUserAgentStoresInDatabase(adminOrCells, user);
    return;
  }
  const primaryShardId = effectiveAgentStoreShardId(user.agentStoreShardId);
  const orderedDsns = [
    adminOrCells.resolveAdminDsn(primaryShardId),
    ...adminOrCells
      .allAdminDsns()
      .filter((entry) => entry.shardId !== primaryShardId)
      .map((entry) => entry.adminDsn),
  ];
  for (const adminDsn of orderedDsns) {
    await assertNoUserAgentStoresInDatabase(adminDsn, user);
  }
}

type AgentStoreErasureIdentity =
  | { family: "agent"; role: "agent"; storeId: string; agentId: string }
  | { family: "state"; role: "global"; storeId: string; agentId: null };

export type AgentStoreErasureTarget = AgentStoreErasureIdentity & {
  namespace: string;
  namespaceOid: string;
  owner: string;
};

export class AgentStoreErasureRetainedLoginError extends Error {
  override readonly name: string = "AgentStoreErasureRetainedLoginError";
}

export interface AgentStoreErasureCustody {
  assertCurrent(): Promise<void>;
  assertWritersStopped(targets: readonly AgentStoreErasureTarget[]): Promise<readonly string[]>;
  bindTargets(targets: readonly AgentStoreErasureTarget[]): Promise<readonly AgentStoreErasureTarget[]>;
}

async function assertAgentErasureMetadataTypes(client: pg.Client, namespace: string): Promise<void> {
  const unsafeTypes = await client.query(`
    SELECT 1 FROM pg_catalog.pg_attribute a JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
    JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = $1 AND a.attnum > 0 AND NOT a.attisdropped
      AND ((c.relname = 'schema_meta' AND a.attname IN ('meta_key', 'role', 'agent_id'))
        OR (c.relname = 'openclaw_schema_meta' AND a.attname IN ('store', 'store_id')))
      AND a.atttypid <> 'pg_catalog.text'::regtype`, [namespace]);
  if (unsafeTypes.rowCount) throw new Error(`Agent-store erasure metadata type changed: ${namespace}`);
}

async function agentStoreErasureIdentity(client: pg.Client, namespace: string): Promise<AgentStoreErasureIdentity> {
  const metadataTables = await client.query(`
    SELECT c.relname FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = $1 AND c.relkind = 'r' AND NOT c.relrowsecurity AND NOT c.relforcerowsecurity
      AND c.relname IN ('schema_meta', 'openclaw_schema_meta')`, [namespace]);
  if (metadataTables.rowCount !== 2) throw new Error(`Agent-store erasure metadata is unavailable: ${namespace}`);
  await assertAgentErasureMetadataTypes(client, namespace);
  const identity = await client.query(`SELECT store, store_id FROM ${identifier(namespace)}.openclaw_schema_meta`);
  const agent = await client.query(`SELECT role, agent_id FROM ${identifier(namespace)}.schema_meta WHERE meta_key = 'primary'`);
  const store = identity.rows[0], primary = agent.rows[0];
  if (identity.rowCount !== 1 || typeof store.store_id !== "string" ||
      !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/u.test(store.store_id) ||
      agent.rowCount !== 1) {
    throw new Error(`Agent-store erasure identity is unavailable: ${namespace}`);
  }
  if (store.store === "agent" && primary.role === "agent" && typeof primary.agent_id === "string") {
    return { family: "agent", role: "agent", storeId: store.store_id, agentId: primary.agent_id };
  }
  if (store.store === "state" && primary.role === "global" && primary.agent_id === null) {
    return { family: "state", role: "global", storeId: store.store_id, agentId: null };
  }
  throw new Error(`Agent-store erasure identity is unavailable: ${namespace}`);
}

function erasureIdentityBelongsToUser(identity: AgentStoreErasureIdentity, slug: string, sharedOwner: boolean): boolean {
  if (identity.family === "agent") {
    return identity.role === "agent" && (agentIdBelongsToSlug(identity.agentId, slug) ||
      (!sharedOwner && identity.agentId === "octogee-unmatched-route"));
  }
  return !sharedOwner && identity.family === "state" && identity.role === "global" && identity.agentId === null;
}

async function discoverAgentStoreErasureTargets(client: pg.Client, user: { uid: string; slug: string }, owner: string): Promise<AgentStoreErasureTarget[]> {
  const candidates = await client.query<CandidateSchemaRow>(ERASURE_CANDIDATES_WITH_METADATA_SQL, [owner]);
  const sharedSchemas: string[] = [];
  for (const row of candidates.rows) {
    if (!isSharedSlotRole(row.rolname) || !row.has_schema_meta_table) continue;
    if (row.bad_meta_type) throw new Error(`Agent-store erasure metadata type changed: ${row.nspname}`);
    sharedSchemas.push(row.nspname);
  }
  const matchedShared = sharedSchemas.length
    ? await findMatchingSharedAgentSchemas(client, sharedSchemas, user.slug)
    : new Set<string>();
  const targets: AgentStoreErasureTarget[] = [];
  for (const row of candidates.rows) {
    const sharedOwner = isSharedSlotRole(row.rolname);
    if (sharedOwner && !matchedShared.has(row.nspname)) continue;
    const identity = await agentStoreErasureIdentity(client, row.nspname);
    if (!erasureIdentityBelongsToUser(identity, user.slug, sharedOwner)) {
      throw new Error(`Agent-store erasure found foreign user data: ${row.nspname}`);
    }
    targets.push({ namespace: row.nspname, namespaceOid: row.oid, owner: row.rolname, ...identity });
  }
  return targets;
}

function sameErasureTarget(left: AgentStoreErasureTarget, right: AgentStoreErasureTarget): boolean {
  return left.namespace === right.namespace && left.namespaceOid === right.namespaceOid && left.owner === right.owner &&
    left.family === right.family && left.role === right.role && left.storeId === right.storeId && left.agentId === right.agentId;
}

async function assertAgentStoreErasureDependencies(client: pg.Client, target: AgentStoreErasureTarget): Promise<void> {
  const dependencies = await client.query(`
    WITH RECURSIVE removed(classid, objid, objsubid) AS (
      SELECT 'pg_catalog.pg_namespace'::regclass::oid, $1::oid, 0
      UNION
      SELECT d.classid, d.objid, d.objsubid FROM pg_catalog.pg_depend d JOIN removed r
        ON d.refclassid = r.classid AND d.refobjid = r.objid AND (r.objsubid = 0 OR d.refobjsubid = r.objsubid)
    )
    SELECT i.type, i.identity FROM removed r
    CROSS JOIN LATERAL pg_catalog.pg_identify_object(r.classid, r.objid, r.objsubid) i
    LEFT JOIN pg_catalog.pg_namespace owned_namespace ON owned_namespace.oid = CASE
      WHEN r.classid = 'pg_catalog.pg_trigger'::regclass THEN
        (SELECT c.relnamespace FROM pg_catalog.pg_trigger t JOIN pg_catalog.pg_class c ON c.oid = t.tgrelid WHERE t.oid = r.objid)
      WHEN r.classid = 'pg_catalog.pg_attrdef'::regclass THEN
        (SELECT c.relnamespace FROM pg_catalog.pg_attrdef a JOIN pg_catalog.pg_class c ON c.oid = a.adrelid WHERE a.oid = r.objid)
      WHEN r.classid = 'pg_catalog.pg_rewrite'::regclass THEN
        (SELECT c.relnamespace FROM pg_catalog.pg_rewrite w JOIN pg_catalog.pg_class c ON c.oid = w.ev_class WHERE w.oid = r.objid)
      WHEN r.classid = 'pg_catalog.pg_constraint'::regclass THEN
        (SELECT c.connamespace FROM pg_catalog.pg_constraint c WHERE c.oid = r.objid)
    END
    WHERE EXISTS (SELECT 1 FROM pg_catalog.pg_shdepend d WHERE d.dbid = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
      AND d.classid = r.classid AND d.objid = r.objid AND d.deptype = 'o'
      AND d.refobjid <> (SELECT nspowner FROM pg_catalog.pg_namespace WHERE oid = $1::oid))
    OR (NOT (r.classid = 'pg_catalog.pg_namespace'::regclass AND r.objid = $1::oid)
      AND (COALESCE(i.schema, owned_namespace.nspname) IS DISTINCT FROM $2)
      AND NOT (r.classid = 'pg_catalog.pg_class'::regclass AND EXISTS (
        SELECT 1 FROM pg_catalog.pg_class t JOIN pg_catalog.pg_class b ON b.reltoastrelid = t.oid
        WHERE b.relnamespace = $1::oid AND (t.oid = r.objid OR r.objid IN (
          SELECT indexrelid FROM pg_catalog.pg_index WHERE indrelid = t.oid)))))
    LIMIT 1`, [target.namespaceOid, target.namespace]);
  if (dependencies.rowCount) throw new Error(`Agent-store erasure has an external or foreign-owned dependency: ${target.namespace}`);
}

export async function eraseUserAgentStores(
  adminOrCells: AgentStoreAdminSource,
  user: { uid: string; slug: string; agentStoreShardId?: string | null },
  custody: AgentStoreErasureCustody,
): Promise<void> {
  if (!user.uid || !user.slug) throw new Error("Agent-store erasure requires a complete user identity");
  const adminDsn = resolveCellAdminDsn(adminOrCells, user.agentStoreShardId);
  const scope = decodeURIComponent(new URL(adminDsn).pathname.slice(1));
  if (!scope) throw new Error("Agent-store erasure requires a database");
  const owner = roleFor("builder", `${scope}:${user.uid}`);
  const client = new pg.Client({ connectionString: adminDsn, connectionTimeoutMillis: 10_000 });
  await client.connect();
  try {
    await client.query("BEGIN");
    await client.query(AGENT_STORE_SEARCH_PATH);
    await client.query("SET LOCAL row_security = off");
    await lockCredentialSubjects(client, { gatewayIds: [], uids: [user.uid] });
    await custody.assertCurrent();
    const discovered = await discoverAgentStoreErasureTargets(client, user, owner);
    const activeOwnerLogins = () => client.query(`WITH RECURSIVE members(oid) AS (
      SELECT oid FROM pg_catalog.pg_roles WHERE rolname = $1
      UNION SELECT m.member FROM pg_catalog.pg_auth_members m JOIN members parent ON parent.oid = m.roleid
      WHERE m.member <> (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = current_user))
      SELECT r.rolname FROM members m JOIN pg_catalog.pg_roles r ON r.oid = m.oid WHERE r.rolcanlogin ORDER BY r.rolname`, [owner]);
    const assertStopped = async (targets: readonly AgentStoreErasureTarget[], gateways: readonly string[]) => {
      if (!targets.some(target => !isSharedSlotRole(target.owner))) return;
      const logins = await activeOwnerLogins();
      const stoppedLogins = new Set(gateways.map(id => roleFor("gateway", `${scope}:${id}`)));
      const retained = logins.rows.map(row => row.rolname as string).filter(name => !stoppedLogins.has(name));
      if (retained.length) throw new AgentStoreErasureRetainedLoginError(`Agent-store erasure retains a user Gateway login without proved runtime retirement: ${retained.join(", ")}`);
    };
    let stoppedGateways = discovered.length ? await custody.assertWritersStopped(discovered) : [];
    if (discovered.length) await assertStopped(discovered, stoppedGateways);
    const bound = await custody.bindTargets(discovered);
    if (discovered.some(target => !bound.some(existing => sameErasureTarget(existing, target)))) {
      throw new Error("Agent-store erasure target changed after deletion admission");
    }
    if (bound.length && !discovered.length) stoppedGateways = await custody.assertWritersStopped(bound);
    if (bound.length) await assertStopped(bound, stoppedGateways);
    for (const target of bound) {
      if (!erasureIdentityBelongsToUser(target, user.slug, isSharedSlotRole(target.owner))) throw new Error("Agent-store erasure target changed");
      await dropBoundAgentStore(client, target, discovered, async () => {
        await assertStopped(bound, stoppedGateways);
        await custody.assertCurrent();
      });
    }
    if (bound.length) await assertStopped(bound, await custody.assertWritersStopped(bound));
    const remainingLogins = await activeOwnerLogins();
    if (!remainingLogins.rowCount) {
      await revokeDatabaseCreate(client, scope, owner);
    }
    await custody.assertCurrent();
    await client.query("COMMIT");
  } catch (error) {
    await client.query("ROLLBACK");
    throw error;
  } finally { await client.end(); }
}

async function erasureNamespaceExists(client: pg.Client, target: AgentStoreErasureTarget): Promise<boolean> {
  const namespace = await client.query(`SELECT n.nspname, n.oid::text AS oid, r.rolname FROM pg_catalog.pg_namespace n
    JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner WHERE n.oid = $1::oid OR n.nspname = $2`, [target.namespaceOid, target.namespace]);
  if (namespace.rowCount === 0) return false;
  const row = namespace.rows[0];
  if (namespace.rowCount !== 1 || row.nspname !== target.namespace || row.oid !== target.namespaceOid || row.rolname !== target.owner) {
    throw new Error("Agent-store erasure target changed before cleanup");
  }
  return true;
}

async function dropBoundAgentStore(client: pg.Client, target: AgentStoreErasureTarget, discovered: readonly AgentStoreErasureTarget[], assertCurrent: () => Promise<void>): Promise<void> {
  if (!await erasureNamespaceExists(client, target)) return;
  if (!discovered.some(current => sameErasureTarget(current, target))) throw new Error("Agent-store erasure target ownership changed");
  const relations = await client.query(`SELECT relname FROM pg_catalog.pg_class WHERE relnamespace = $1::oid AND relkind IN ('r', 'p') ORDER BY oid`, [target.namespaceOid]);
  for (const relation of relations.rows) {
    await client.query(`LOCK TABLE ${identifier(target.namespace)}.${identifier(relation.relname)} IN ACCESS EXCLUSIVE MODE`);
  }
  const identity = await agentStoreErasureIdentity(client, target.namespace);
  if (!sameErasureTarget(target, { ...target, ...identity })) throw new Error("Agent-store erasure target identity changed");
  const views = target.family === "agent" ? (await client.query<{ oid: string; relname: string }>(`
    SELECT oid::text AS oid, relname FROM pg_catalog.pg_class
    WHERE relnamespace = $1::oid AND relkind = 'v' ORDER BY oid`, [target.namespaceOid])).rows : [];
  const viewOids = views.map(view => view.oid);
  if (viewOids.length) {
    await assertTrustedAgentStoreViews(client, target.namespace, viewOids);
    for (const view of views) {
      await client.query(`LOCK TABLE ${identifier(target.namespace)}.${identifier(view.relname)} IN ACCESS EXCLUSIVE MODE`);
    }
    await assertTrustedAgentStoreViews(client, target.namespace, viewOids);
  }
  await revokeReadOnlyRebuildGrants(client, target.namespace);
  await assertSafeSchemaOwnershipTransfer(client, target.namespace, viewOids);
  await assertAgentStoreErasureDependencies(client, target);
  await assertCurrent();
  if (!await erasureNamespaceExists(client, target)) throw new Error("Agent-store erasure target changed while locking");
  await dropAgentStoreObjectsRestricted(client, target, relations.rows.map(row => row.relname), views.map(view => view.relname));
}

async function dropAgentStoreObjectsRestricted(client: pg.Client, target: AgentStoreErasureTarget, tables: readonly string[], views: readonly string[]): Promise<void> {
  const qualified = (name: string) => `${identifier(target.namespace)}.${identifier(name)}`;
  if (views.length) await client.query(`DROP VIEW ${views.map(qualified).join(", ")} RESTRICT`);
  if (tables.length) await client.query(`DROP TABLE ${tables.map(qualified).join(", ")} RESTRICT`);
  const functions = await client.query("SELECT p.oid::regprocedure::text AS signature FROM pg_catalog.pg_proc p WHERE p.pronamespace = $1::oid AND p.prokind = 'f' ORDER BY p.oid", [target.namespaceOid]);
  if (functions.rowCount) await client.query(`DROP FUNCTION ${functions.rows.map(row => row.signature).join(", ")} RESTRICT`);
  const sequences = await client.query("SELECT relname FROM pg_catalog.pg_class WHERE relnamespace = $1::oid AND relkind = 'S' ORDER BY oid", [target.namespaceOid]);
  if (sequences.rowCount) await client.query(`DROP SEQUENCE ${sequences.rows.map(row => qualified(row.relname)).join(", ")} RESTRICT`);
  const configurations = await client.query("SELECT cfgname FROM pg_catalog.pg_ts_config WHERE cfgnamespace = $1::oid ORDER BY oid", [target.namespaceOid]);
  for (const row of configurations.rows) await client.query(`DROP TEXT SEARCH CONFIGURATION ${qualified(row.cfgname)} RESTRICT`);
  await client.query(`DROP SCHEMA ${identifier(target.namespace)} RESTRICT`);
}

export interface UncommittedSharedRebuildStoreCleanupScope {
  uid: string;
  slug: string;
  oldTargetGatewayId: string;
  agentStoreShardId?: string | null;
  sourceSchemas: readonly string[];
  requireSourceSchemasPresent?: boolean;
  assertCurrent: () => Promise<void>;
}

export interface UncommittedSharedRebuildStoreCleanupResult {
  droppedSchemas: string[];
  revokedSourceSchemas: string[];
}

const SAFE_PG_SCHEMA_NAME_RE = /^[a-z_][a-z0-9_]{0,62}$/;

async function discoverUncommittedOldTargetSchemas(
  client: pg.Client,
  slug: string,
  oldTargetRole: string,
  sourceSchemaSet: ReadonlySet<string>,
): Promise<AgentStoreErasureTarget[]> {
  const candidates = await client.query<{ nspname: string; oid: string }>(
    `SELECT n.nspname, n.oid::text AS oid FROM pg_catalog.pg_namespace n
      JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner
      WHERE r.rolname = $1 ORDER BY n.nspname`,
    [oldTargetRole],
  );
  const targets: AgentStoreErasureTarget[] = [];
  for (const row of candidates.rows) {
    if (sourceSchemaSet.has(row.nspname)) {
      throw new Error(`Refusing uncommitted rebuild cleanup: source schema ${row.nspname} is owned by old target role`);
    }
    const agentTable = await client.query(
      `SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = $1 AND c.relname = 'schema_meta' AND c.relkind = 'r'`,
      [row.nspname],
    );
    if (!agentTable.rowCount) continue;
    await assertAgentErasureMetadataTypes(client, row.nspname);
    const metadata = await client.query<{ agent_id: string }>(
      `SELECT agent_id FROM ${identifier(row.nspname)}.schema_meta WHERE meta_key = 'primary' AND role = 'agent'`,
    );
    if (!metadata.rows.some(entry => agentIdBelongsToSlug(entry.agent_id, slug))) continue;
    const identity = await agentStoreErasureIdentity(client, row.nspname);
    if (!erasureIdentityBelongsToUser(identity, slug, true)) {
      throw new Error(`Uncommitted rebuild cleanup found foreign user data: ${row.nspname}`);
    }
    targets.push({ namespace: row.nspname, namespaceOid: row.oid, owner: oldTargetRole, ...identity });
  }
  return targets;
}

async function revokeOldTargetRebuildGrantsOnSourceSchemas(
  client: pg.Client,
  admin: string,
  oldTargetRole: string,
  sourceSchemas: readonly string[],
): Promise<string[]> {
  const revoked: string[] = [];
  for (const schema of sourceSchemas) {
    const ownerRow = await client.query<{ rolname: string }>(
      `SELECT r.rolname FROM pg_catalog.pg_namespace n JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner WHERE n.nspname = $1`,
      [schema],
    );
    if (!ownerRow.rowCount) continue;
    const sourceOwner = ownerRow.rows[0]!.rolname;
    if (sourceOwner === oldTargetRole) {
      throw new Error(`Refusing uncommitted rebuild cleanup: source schema ${schema} is owned by old target role`);
    }
    const grantees = await client.query<{ rolname: string }>(READ_ONLY_REBUILD_GRANTEES, [schema]);
    if (!grantees.rows.some(row => row.rolname === oldTargetRole)) continue;
    if (sourceOwner !== admin) await adoptRole(client, admin, sourceOwner);
    await client.query([
      `REVOKE SELECT ON ALL TABLES IN SCHEMA ${identifier(schema)} FROM ${identifier(oldTargetRole)}`,
      `REVOKE USAGE ON SCHEMA ${identifier(schema)} FROM ${identifier(oldTargetRole)}`,
    ].join(";\n"));
    revoked.push(schema);
  }
  return revoked;
}

export async function cleanupUncommittedSharedRebuildStores(
  adminOrCells: AgentStoreAdminSource,
  scope: UncommittedSharedRebuildStoreCleanupScope,
): Promise<UncommittedSharedRebuildStoreCleanupResult> {
  if (!scope.uid || !scope.slug || !scope.oldTargetGatewayId) {
    throw new Error("Uncommitted Shared rebuild store cleanup requires uid, slug, and oldTargetGatewayId");
  }
  const sourceSchemas = [...new Set(scope.sourceSchemas)].sort();
  if (sourceSchemas.some(schema => !SAFE_PG_SCHEMA_NAME_RE.test(schema))) {
    throw new Error("Uncommitted Shared rebuild store cleanup received an invalid source schema name");
  }
  const sourceSchemaSet = new Set(sourceSchemas);
  const adminDsn = resolveCellAdminDsn(adminOrCells, scope.agentStoreShardId);
  const dbScope = decodeURIComponent(new URL(adminDsn).pathname.slice(1));
  if (!dbScope) throw new Error("Uncommitted Shared rebuild store cleanup requires a database");
  const oldTargetRole = sharedSlotRoleFor(dbScope, scope.oldTargetGatewayId);
  const client = new pg.Client({ connectionString: adminDsn, connectionTimeoutMillis: 10_000 });
  await client.connect();
  try {
    await client.query("BEGIN");
    await client.query(AGENT_STORE_SEARCH_PATH);
    await client.query("SET LOCAL row_security = off");
    await lockCredentialSubjects(client, { gatewayIds: [scope.oldTargetGatewayId], uids: [scope.uid] });
    await scope.assertCurrent();
    const { rows: [{ current_user: admin }] } = await client.query<{ current_user: string }>("SELECT current_user");
    if (scope.requireSourceSchemasPresent) {
      for (const schema of sourceSchemas) {
        const ownerRow = await client.query<{ rolname: string }>(
          `SELECT r.rolname FROM pg_catalog.pg_namespace n JOIN pg_catalog.pg_roles r ON r.oid = n.nspowner WHERE n.nspname = $1`,
          [schema],
        );
        if (!ownerRow.rowCount) {
          throw new Error(`Refusing uncommitted rebuild cleanup: source schema ${schema} is missing`);
        }
        if (ownerRow.rows[0]!.rolname === oldTargetRole) {
          throw new Error(`Refusing uncommitted rebuild cleanup: source schema ${schema} is owned by old target role`);
        }
      }
    }
    const discovered = await discoverUncommittedOldTargetSchemas(client, scope.slug, oldTargetRole, sourceSchemaSet);
    const droppedSchemas: string[] = [];
    if (discovered.length > 0) {
      await adoptRole(client, admin, oldTargetRole);
      for (const target of discovered) {
        await dropBoundAgentStore(client, target, discovered, scope.assertCurrent);
        droppedSchemas.push(target.namespace);
      }
    }
    const revokedSourceSchemas = await revokeOldTargetRebuildGrantsOnSourceSchemas(client, admin, oldTargetRole, sourceSchemas);
    await scope.assertCurrent();
    await client.query("COMMIT");
    return { droppedSchemas, revokedSourceSchemas };
  } catch (error) {
    await client.query("ROLLBACK");
    throw error;
  } finally {
    await client.end();
  }
}

export function createHeldReturnDatabaseBarrier(adminOrCells: AgentStoreAdminSource): HeldReturnDatabaseBarrier {
  if (typeof adminOrCells === "string") {
    return heldReturnDatabaseBarrier(adminOrCells, roleFor, lockCredentialSubjects);
  }
  const byCell = cacheByCell(adminOrCells, shardId =>
    heldReturnDatabaseBarrier(adminOrCells.resolveAdminDsn(shardId), roleFor, lockCredentialSubjects),
  );
  return {
    inspect: (scope, current) => byCell(scope.agentStoreShardId).inspect(scope, current),
    hold: (scope, binding, current) => byCell(scope.agentStoreShardId).hold(scope, binding, current),
    verify: (scope, binding, current) => byCell(scope.agentStoreShardId).verify(scope, binding, current),
    drainIdle: (scope, binding, current) => byCell(scope.agentStoreShardId).drainIdle(scope, binding, current),
    restore: (scope, binding, current) => byCell(scope.agentStoreShardId).restore(scope, binding, current),
  };
}

export function createHeldSharedDatabaseBarrier(adminOrCells: AgentStoreAdminSource): HeldSharedDatabaseBarrier {
  if (typeof adminOrCells === "string") {
    return heldSharedDatabaseBarrier(adminOrCells, roleFor, lockCredentialSubjects);
  }
  const byCell = cacheByCell(adminOrCells, shardId =>
    heldSharedDatabaseBarrier(adminOrCells.resolveAdminDsn(shardId), roleFor, lockCredentialSubjects),
  );
  return {
    inspect: (scope, current) => byCell(scope.agentStoreShardId).inspect(scope, current),
    hold: (scope, expected, current) => byCell(scope.agentStoreShardId).hold(scope, expected, current),
    drainIdle: (scope, expected, current) => byCell(scope.agentStoreShardId).drainIdle(scope, expected, current),
    restore: (scope, expected, current) => byCell(scope.agentStoreShardId).restore(scope, expected, current),
    runWhileHeld: (scope, expected, current, work) => byCell(scope.agentStoreShardId).runWhileHeld(scope, expected, current, work),
  };
}
