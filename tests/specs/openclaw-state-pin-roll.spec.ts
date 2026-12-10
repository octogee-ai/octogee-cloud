import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import path from "node:path";
import type PgModule from "pg";
import { describe, expect, it } from "vitest";

const previous = process.env.OCTOGEE_TEST_OPENCLAW_PREVIOUS_BIN;
const previousSha = process.env.OCTOGEE_TEST_OPENCLAW_PREVIOUS_SHA;
const binary = process.env.OCTOGEE_TEST_OPENCLAW_BIN;
const checkout = process.env.OCTOGEE_TEST_OPENCLAW_CHECKOUT;
const dsn = process.env.OCTOGEE_TEST_POSTGRES_DSN;
const repo = path.resolve(import.meta.dirname, "../..");
const sourceSha = JSON.parse(readFileSync(path.join(repo, "gateway/openclaw-tarball/current.json"), "utf8")).sourceSha as string;

export type PinRollMode = "two-tarball" | "checkout" | "disabled";

export interface StateStoreSnapshot {
  column: Array<{ data_type: string; is_nullable: string; column_default: string | null }>;
  seal: { version: number; ddl_hash: string };
  setup: Array<{
    workspace_key: string;
    workspace_path: string;
    version: number;
    bootstrap_seeded_at: string | number | null;
    setup_completed_at: string | number | null;
  }>;
}

export function resolvePinRollMode(env: {
  previous?: string;
  previousSha?: string;
  binary?: string;
  checkout?: string;
  dsn?: string;
}): PinRollMode {
  if (!env.dsn) return "disabled";
  if (env.previous && env.previousSha && env.binary) return "two-tarball";
  if (env.checkout) return "checkout";
  return "disabled";
}

export function assertPinRollStateTransitions(
  retained: StateStoreSnapshot,
  completed: StateStoreSnapshot,
  reopened: StateStoreSnapshot,
): void {
  expect(completed.column).toEqual([{ data_type: "bigint", is_nullable: "YES", column_default: null }]);
  expect(completed.setup).toEqual(retained.setup);
  expect(completed.seal.version).toBeGreaterThanOrEqual(retained.seal.version);
  const changedSchema = completed.seal.version !== retained.seal.version || retained.column.length === 0;
  expect(completed.seal.ddl_hash !== retained.seal.ddl_hash).toBe(changedSchema);
  expect(reopened).toEqual(completed);
}

async function loadPgClient(): Promise<typeof PgModule.Client> {
  try {
    return (await import("pg")).default.Client;
  } catch {
    const requireFromCore = createRequire(path.join(repo, "core/package.json"));
    return (requireFromCore("pg") as typeof PgModule).Client;
  }
}

async function inspectStateStore(
  client: InstanceType<typeof PgModule.Client>,
  likePrefix: string,
): Promise<StateStoreSnapshot> {
  const namespaces = await client.query<{ nspname: string }>(
    "SELECT nspname FROM pg_namespace WHERE nspname LIKE $1",
    [`${likePrefix}\\_state\\_%`],
  );
  expect(namespaces.rows).toHaveLength(1);
  const schemaName = namespaces.rows[0].nspname;
  const schema = client.escapeIdentifier(schemaName);
  const column = await client.query<{ data_type: string; is_nullable: string; column_default: string | null }>(
    "SELECT data_type, is_nullable, column_default FROM information_schema.columns WHERE table_schema = $1 AND table_name = 'workspace_setup_state' AND column_name = 'bootstrap_deferred'",
    [schemaName],
  );
  const seal = await client.query<{ version: number; ddl_hash: string }>(
    `SELECT version::integer AS version, ddl_hash FROM ${schema}.openclaw_schema_meta`,
  );
  const setup = await client.query<StateStoreSnapshot["setup"][number]>(
    `SELECT workspace_key, workspace_path, version, bootstrap_seeded_at, setup_completed_at FROM ${schema}.workspace_setup_state ORDER BY workspace_key`,
  );
  expect(seal.rows).toHaveLength(1);
  return { column: column.rows, seal: seal.rows[0], setup: setup.rows };
}

export interface StateMigrationFromSchema {
  postgres: string;
  postgresFragments?: unknown[];
  postgresWithoutOptionalColumn?: { table: string; column: string; sql: string };
  sqlite?: string;
}

export interface StateSchemaLike {
  sqlite?: string;
  postgres: string;
  postgresFragments?: unknown[];
  version: number;
  postgresMigrations?: Array<{ version: number; fromSchema: StateMigrationFromSchema }>;
  [key: string]: unknown;
}

export function buildPredecessorStateSchema(
  stateSchema: StateSchemaLike,
  stripLegacyBootstrapDeferred: (sql: string) => string,
): Record<string, unknown> {
  const migration = stateSchema.postgresMigrations?.find((item) => item.version === 40);
  if (!migration) throw new Error("Missing state schema v40 migration");
  const { postgresWithoutOptionalColumn, ...restFromSchema } = migration.fromSchema;
  return {
    ...stateSchema,
    ...restFromSchema,
    sqlite: typeof restFromSchema.sqlite === "string" ? stripLegacyBootstrapDeferred(restFromSchema.sqlite) : "",
    postgres: postgresWithoutOptionalColumn?.sql ?? stripLegacyBootstrapDeferred(migration.fromSchema.postgres),
    version: 39,
    postgresMigrations: [],
  };
}

function buildCheckoutQualificationScript(step: "seed" | "admit"): string {
  return `
    import path from "node:path";
    import { openNodeSqliteDatabase } from "./src/infra/node-sqlite.ts";
    import { publishSqliteDatabaseSchemaChange } from "./src/infra/sqlite-database-admission.ts";
    import { admitSqliteSchema } from "./src/infra/sqlite-schema-facts.ts";
    import { withEngineStoreAdmission } from "./src/infra/database-engine/admission-scope.ts";
    import { openEngineStore, readEngineAnchor } from "./src/infra/database-engine/open.ts";
    import { stateEngineSchema } from "./src/state/openclaw-state-db-engine.ts";
    import { withLegacyWorkspaceBootstrapDeferred } from "./src/state/openclaw-state-db-schema-v40-lazy-additions.ts";

    const [anchorDir, connection, schemaPrefix] = process.argv.slice(1);
    const anchor = openNodeSqliteDatabase(path.join(anchorDir, "anchor.sqlite"));
    const open = (schema) =>
      openEngineStore({
        anchor,
        schema,
        input: { connection, schemaPrefix },
        openSqlite() {
          throw new Error("Unexpected SQLite fallback during PostgreSQL state pin-roll");
        },
        prepareAnchor() {},
        inspectSqlite() {
          admitSqliteSchema(anchor);
          return { hasExistingData: false, hasEngineAnchor: Boolean(readEngineAnchor(anchor)) };
        },
      });
    try {
      withEngineStoreAdmission(() => {
        if (${JSON.stringify(step)} === "seed") {
          const migration = stateEngineSchema.postgresMigrations?.find((item) => item.version === 40);
          if (!migration) throw new Error("Missing state schema v40 migration");
          const { postgresWithoutOptionalColumn, ...restFromSchema } = migration.fromSchema;
          const predecessor = {
            ...stateEngineSchema,
            ...restFromSchema,
            sqlite: "",
            postgres: postgresWithoutOptionalColumn?.sql ?? withLegacyWorkspaceBootstrapDeferred(migration.fromSchema.postgres),
            version: 39,
            postgresMigrations: [],
          };
          const db = open(predecessor);
          try {
            db.runTransaction(() => {
              db.exec(\`INSERT INTO schema_meta (meta_key, role, schema_version, created_at, updated_at)
                VALUES ('primary', 'global', 39, 1, 1);
                INSERT INTO workspace_setup_state (workspace_key, workspace_path, version, bootstrap_seeded_at, setup_completed_at)
                VALUES ('agent:retained:main', '/tmp/workspace-retained', 1, 1700000000000, 1700000000500);\`);
            });
          } finally {
            db.close();
          }
          return;
        }
        publishSqliteDatabaseSchemaChange(anchor);
        const db = open(stateEngineSchema);
        try {
          db.prepare("SELECT workspace_key, bootstrap_deferred FROM workspace_setup_state").all();
        } finally {
          db.close();
        }
      });
    } finally {
      anchor.close();
    }
  `;
}

const mode = resolvePinRollMode({ previous, previousSha, binary, checkout, dsn });

describe("OpenClaw state pin-roll mode selection and seal transition contract", () => {
  it("selects two-tarball mode when both binaries are present, checkout mode in PG16 CI, and disabled without a DSN", () => {
    expect(resolvePinRollMode({})).toBe("disabled");
    expect(resolvePinRollMode({ checkout: "/tmp/openclaw" })).toBe("disabled");
    expect(resolvePinRollMode({ dsn: "postgresql://gateway@localhost/ci", checkout: "/tmp/openclaw" })).toBe("checkout");
    expect(
      resolvePinRollMode({
        dsn: "postgresql://gateway@localhost/ci",
        checkout: "/tmp/openclaw",
        previous: "/tmp/prev/openclaw",
        previousSha: "1".repeat(40),
        binary: "/tmp/new/openclaw",
      }),
    ).toBe("two-tarball");
  });

  it("requires bootstrap_deferred completion, preserved setup rows, and stable second-write seal", () => {
    const retained: StateStoreSnapshot = {
      column: [],
      seal: { version: 39, ddl_hash: "hash-v39" },
      setup: [{ workspace_key: "agent:retained:main", workspace_path: "/tmp/w", version: 1, bootstrap_seeded_at: 1, setup_completed_at: 2 }],
    };
    const completed: StateStoreSnapshot = {
      column: [{ data_type: "bigint", is_nullable: "YES", column_default: null }],
      seal: { version: 40, ddl_hash: "hash-v40" },
      setup: [...retained.setup],
    };
    assertPinRollStateTransitions(retained, completed, { ...completed });
  });

  it("builds a v39 predecessor schema when migration.fromSchema omits sqlite and exposes postgresWithoutOptionalColumn", () => {
    const predecessor = buildPredecessorStateSchema(
      {
        sqlite: "CREATE TABLE workspace_setup_state (\n  bootstrap_deferred INTEGER,\n  workspace_key TEXT\n);",
        postgres: 'CREATE TABLE workspace_setup_state (\n  "bootstrap_deferred" bigint,\n  workspace_key text\n);',
        postgresFragments: [{ name: "frag" }],
        version: 42,
        postgresMigrations: [
          {
            version: 40,
            fromSchema: {
              postgres: 'CREATE TABLE workspace_setup_state (\n  "bootstrap_deferred" bigint,\n  workspace_key text\n);',
              postgresFragments: [{ name: "frag" }],
              postgresWithoutOptionalColumn: {
                table: "workspace_setup_state",
                column: "bootstrap_deferred",
                sql: "CREATE TABLE workspace_setup_state (\n  workspace_key text\n);",
              },
            },
          },
        ],
      },
      (sql) => sql.replace('  "bootstrap_deferred" bigint,\n', ""),
    );
    expect(predecessor.sqlite).toBe("");
    expect(predecessor.version).toBe(39);
    expect(predecessor.postgres).toBe("CREATE TABLE workspace_setup_state (\n  workspace_key text\n);");
    expect(predecessor).not.toHaveProperty("postgresWithoutOptionalColumn");
    expect(predecessor.postgresMigrations).toEqual([]);
  });
});

describe.skipIf(mode !== "two-tarball")("OpenClaw pin roll over retained PostgreSQL state", () => {
  it("completes state the oldest retained pin created once, keeping its setup rows", async () => {
    const home = mkdtempSync(path.join(tmpdir(), "octogee-pin-roll-"));
    const state = path.join(home, ".openclaw");
    mkdirSync(state);
    const file = path.join(state, "openclaw.json");
    const { database } = JSON.parse(readFileSync(path.join(repo, "gateway/openclaw.isolated.template.json"), "utf8"));
    const prefix = `pin_roll_${path.basename(home).slice(-6).toLowerCase()}`;
    const likePrefix = prefix.replaceAll("_", "\\_");
    database.postgres.schemaPrefix = prefix;
    writeFileSync(file, JSON.stringify({ database }));
    const env = {
      ...process.env,
      HOME: home,
      OPENCLAW_HOME: home,
      OPENCLAW_STATE_DIR: state,
      OPENCLAW_CONFIG_PATH: file,
      OPENCLAW_OFFLINE: "1",
      OPENCLAW_NO_RESPAWN: "1",
      OPENCLAW_AGENT_STORE_DSN: dsn,
    };
    const openclaw = (bin: string, args: string[]) => {
      const result = spawnSync(bin, args, { env, encoding: "utf8", timeout: 120_000, maxBuffer: 4 * 1024 * 1024 });
      expect(result.error, result.stderr).toBeUndefined();
      expect(result.status, `${result.stdout}\n${result.stderr}`).toBe(0);
      expect(`${result.stdout}\n${result.stderr}`).not.toMatch(/schema drift/u);
      return result.stdout;
    };
    const writeAgent = (bin: string, agentId: string) => {
      const patch = path.join(home, `${agentId}.json`);
      writeFileSync(patch, JSON.stringify({ agents: { entries: { [agentId]: { name: agentId, workspace: path.join(state, `workspace-${agentId}`) } } } }));
      openclaw(bin, ["config", "patch", "--file", patch, "--replace-path", `agents.entries.${agentId}`]);
    };
    const PgClient = await loadPgClient();
    const client = new PgClient({ connectionString: dsn });
    await client.connect();
    try {
      expect((await client.query("SELECT rolsuper FROM pg_roles WHERE rolname = current_user")).rows).toEqual([{ rolsuper: false }]);
      expect(previousSha).not.toBe(sourceSha);
      expect(openclaw(previous!, ["--version"])).toContain(`(${previousSha!.slice(0, 7)})`);
      expect(openclaw(binary!, ["--version"])).toContain(`(${sourceSha.slice(0, 7)})`);
      openclaw(previous!, ["setup", "--baseline"]);
      writeAgent(previous!, "retained");
      const retained = await inspectStateStore(client, likePrefix);
      expect(retained.setup).not.toHaveLength(0);
      writeAgent(binary!, "octogee-unmatched-route");
      const completed = await inspectStateStore(client, likePrefix);
      writeAgent(binary!, "second-start");
      const reopened = await inspectStateStore(client, likePrefix);
      assertPinRollStateTransitions(retained, completed, reopened);
    } finally {
      const created = await client.query<{ nspname: string }>("SELECT nspname FROM pg_namespace WHERE nspname LIKE $1", [`${likePrefix}\\_%`]);
      for (const { nspname } of created.rows) await client.query(`DROP SCHEMA ${client.escapeIdentifier(nspname)} CASCADE`);
      await client.end();
      rmSync(home, { recursive: true, force: true });
    }
  }, 300_000);
});

describe.skipIf(mode !== "checkout")("OpenClaw checkout PostgreSQL state admission and seal stability", () => {
  it("admits a pre-bootstrap_deferred state store under a CONNECT, CREATE role with stable second-admission seal", async () => {
    const anchorDir = mkdtempSync(path.join(tmpdir(), "octogee-pin-roll-ci-"));
    const prefix = `pin_roll_${path.basename(anchorDir).slice(-6).toLowerCase()}`;
    const likePrefix = prefix.replaceAll("_", "\\_");
    const runCheckoutStep = (step: "seed" | "admit") => {
      const result = spawnSync(
        process.execPath,
        ["--import", "./scripts/tsx.mjs", "--input-type=module", "-e", buildCheckoutQualificationScript(step), anchorDir, dsn!, prefix],
        { cwd: checkout!, env: process.env, encoding: "utf8", timeout: 120_000, maxBuffer: 4 * 1024 * 1024 },
      );
      expect(result.error, result.stderr).toBeUndefined();
      expect(result.status, `${result.stdout}\n${result.stderr}`).toBe(0);
      expect(`${result.stdout}\n${result.stderr}`).not.toMatch(/schema drift/u);
    };
    const PgClient = await loadPgClient();
    const client = new PgClient({ connectionString: dsn });
    await client.connect();
    try {
      expect(
        (await client.query("SELECT rolsuper, rolcreaterole, rolcreatedb, rolbypassrls FROM pg_roles WHERE rolname = current_user")).rows,
      ).toEqual([{ rolsuper: false, rolcreaterole: false, rolcreatedb: false, rolbypassrls: false }]);
      runCheckoutStep("seed");
      const retained = await inspectStateStore(client, likePrefix);
      expect(retained.column).toEqual([]);
      expect(retained.setup).toHaveLength(1);
      runCheckoutStep("admit");
      const completed = await inspectStateStore(client, likePrefix);
      runCheckoutStep("admit");
      const reopened = await inspectStateStore(client, likePrefix);
      assertPinRollStateTransitions(retained, completed, reopened);
    } finally {
      const created = await client.query<{ nspname: string }>("SELECT nspname FROM pg_namespace WHERE nspname LIKE $1", [`${likePrefix}\\_%`]);
      for (const { nspname } of created.rows) await client.query(`DROP SCHEMA ${client.escapeIdentifier(nspname)} CASCADE`);
      await client.end();
      rmSync(anchorDir, { recursive: true, force: true });
    }
  }, 180_000);
});
