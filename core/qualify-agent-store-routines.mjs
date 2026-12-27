import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { randomUUID } from "node:crypto";
import { fileURLToPath, pathToFileURL } from "node:url";
import { createRequire } from "node:module";

const require = createRequire(new URL("./package.json", import.meta.url));
const pinFile = new URL("../gateway/openclaw-tarball/current.json", import.meta.url);
const catalogFile = new URL("./src/agent-store-routines.json", import.meta.url);
const stateFile = new URL("./src/builder-state-routines.json", import.meta.url);
const USAGE = [
  "Usage:",
  "  OCTOGEE_TEST_POSTGRES_DSN=<disposable database> node core/qualify-agent-store-routines.mjs <clean OpenClaw checkout at the pinned sourceSha>",
  "  node core/qualify-agent-store-routines.mjs --emit-ddl <clean OpenClaw checkout at the pinned sourceSha>   (prints the native DDL as JSON)",
  "  OCTOGEE_TEST_POSTGRES_DSN=<disposable database> node core/qualify-agent-store-routines.mjs --ddl=<native-ddl.json> --source-sha=<sha> [--write]",
].join("\n");

export const SCHEMA_PLACEHOLDER = "__SCHEMA__";

export function checkPinnedSource(pin, { head, dirty }) {
  if (head !== pin.sourceSha || dirty) throw new Error("OpenClaw must be clean at the exact pinned source SHA");
}

export function checkEmittedSource(pin, sourceSha) {
  if (sourceSha !== pin.sourceSha) throw new Error(`The native DDL came from ${sourceSha}, but current.json pins ${pin.sourceSha}`);
}

export function extractNativeDdl(checkout) {
  return JSON.parse(execFileSync(process.execPath, ["--import", "./scripts/tsx.mjs", "--input-type=module", "-e", `
  import { postgresSchemaMetadataSql, postgresSchemaSql } from "./src/infra/database-engine/postgres-schema.ts";
  import { stateEngineSchema } from "./src/state/openclaw-state-db-engine.ts";
  import { agentEngineSchema } from "./src/state/openclaw-agent-db-engine.ts";
  import { memoryVectorSearchSchema, memoryTextSearchSchema, memoryStandingIntentSearchSchema } from "./packages/memory-host-sdk/src/host/memory-search-schema.ts";
  const searchExtensions = {
    memoryText: memoryTextSearchSchema("trigram"),
    memoryStandingIntent: memoryStandingIntentSearchSchema,
    memoryVector: memoryVectorSearchSchema(1536),
  };
  const schemas = [agentEngineSchema, ...(agentEngineSchema.postgresMigrations ?? []).flatMap(step =>
    [step.fromSchema, step.schema].map(definition => ({ id: "agent", version: step.version, sqlite: "",
      search: agentEngineSchema.search, ...definition })))];
  // Include first-use tables as well as eager and version-additive tables.
  // The native emitter orders fragment dependencies.
  const tables = stateEngineSchema.postgresFragments.flatMap(({ tables }) =>
    tables.map(table => ({kind: "table", table})));
  process.stdout.write(JSON.stringify({ metadata: postgresSchemaMetadataSql,
    state: postgresSchemaSql(stateEngineSchema, ${JSON.stringify(SCHEMA_PLACEHOLDER)}, tables),
    agents: [...new Set(schemas.map(definition => postgresSchemaSql({ ...definition, searchExtensions }, ${JSON.stringify(SCHEMA_PLACEHOLDER)})))] }));
`], { cwd: checkout, encoding: "utf8", maxBuffer: 4 * 1024 * 1024 }));
}

// A Builder has a global state store in addition to its agent stores.
// Never admit an expression from one family using the other's catalog.
export async function qualifyStoreCatalogs(ddl, options) {
  if (typeof ddl.state !== "string" || !ddl.state.trim() || !ddl.agents?.length) {
    throw new Error("Expected pinned state and agent DDL");
  }
  const agent = await qualifyNativeDdl(ddl, options);
  const state = await qualifyNativeDdl({ metadata: ddl.metadata, agents: [ddl.state] }, options);
  if (!Object.keys(agent.expressions).length || !Object.keys(state.expressions).length) {
    throw new Error("Expected expressions in both pinned catalogs");
  }
  return { agent, state: { family: "state", ...state } };
}

function collect(target, entries) {
  for (const [key, fingerprint] of entries) {
    target[key] ??= [];
    if (!target[key].includes(fingerprint)) target[key].push(fingerprint);
  }
}

const sorted = table => Object.fromEntries(Object.entries(table).sort(([a], [b]) => a.localeCompare(b)));

export async function qualifyNativeDdl(nativeDdl, { client, escapeIdentifier, schema }) {
  const {
    agentStoreRoutineFingerprint,
    agentStoreRoutinesQuery,
    agentStoreTriggerFingerprint,
    agentStoreTriggersQuery,
    agentStoreExpressionFingerprint,
    agentStoreExpressionsQuery,
  } = await import("./dist/agent-store-routines.js");
  const routines = {}, triggers = {}, expressions = {};
  const bind = sql => sql.replaceAll(SCHEMA_PLACEHOLDER, schema);
  try {
    for (const agent of nativeDdl.agents) {
      await client.query("BEGIN");
      await client.query(`CREATE SCHEMA ${escapeIdentifier(schema)}`);
      await client.query(`SET LOCAL search_path = ${escapeIdentifier(schema)}`);
      await client.query(bind(nativeDdl.metadata));
      await client.query(bind(agent));
      await client.query("SET LOCAL search_path = pg_catalog");
      const { rows } = await client.query(agentStoreRoutinesQuery, [schema]);
      collect(routines, rows.map(row => [row.proname, agentStoreRoutineFingerprint(row, schema)]));
      const captured = await client.query(agentStoreTriggersQuery, [schema]);
      collect(triggers, captured.rows.map(row => [row.tgname, agentStoreTriggerFingerprint(row, schema)]));
      const executable = await client.query(agentStoreExpressionsQuery, [schema]);
      collect(expressions, executable.rows.map(row => [`${row.kind}:${row.relname}:${row.name}`, agentStoreExpressionFingerprint(row, schema)]));
      await client.query("ROLLBACK");
    }
  } finally {
    await client.query("ROLLBACK");
  }
  return { routines: sorted(routines), triggers: sorted(triggers), expressions: sorted(expressions) };
}

export function definitionsUnchanged(existing, next) {
  return ["routines", "triggers", "expressions"].every(table => JSON.stringify(existing[table]) === JSON.stringify(next[table]));
}

function options(argv) {
  const flags = Object.fromEntries(argv.filter(arg => arg.startsWith("--")).map(arg => {
    const [key, ...value] = arg.slice(2).split("=");
    return [key, value.length ? value.join("=") : true];
  }));
  return { flags, positional: argv.filter(arg => !arg.startsWith("--")) };
}

async function main(argv) {
  const { flags, positional } = options(argv);
  const [checkout] = positional;
  const schema = `octogee_qualify_${randomUUID().replaceAll("-", "")}`;
  const pin = JSON.parse(readFileSync(pinFile, "utf8"));
  const checkCheckout = () => {
    if (!checkout) throw new Error(USAGE);
    const git = (args) => execFileSync("/usr/bin/git", ["-C", checkout, ...args], { encoding: "utf8" }).trim();
    checkPinnedSource(pin, { head: git(["rev-parse", "HEAD"]), dirty: git(["status", "--porcelain"]) });
  };
  if (flags["emit-ddl"]) {
    checkCheckout();
    process.stdout.write(JSON.stringify(extractNativeDdl(checkout)));
    return;
  }
  const dsn = process.env.OCTOGEE_TEST_POSTGRES_DSN;
  if (!dsn) throw new Error(USAGE);
  let nativeDdl;
  if (typeof flags.ddl === "string") {
    if (typeof flags["source-sha"] !== "string") throw new Error(USAGE);
    checkEmittedSource(pin, flags["source-sha"]);
    nativeDdl = JSON.parse(readFileSync(flags.ddl, "utf8"));
  } else {
    checkCheckout();
    nativeDdl = extractNativeDdl(checkout);
  }
  const { default: pg } = await import(require.resolve("pg"));
  const client = new pg.Client({ connectionString: dsn });
  await client.connect();
  let next;
  try {
    next = await qualifyStoreCatalogs(nativeDdl, { client, escapeIdentifier: pg.escapeIdentifier, schema });
  } finally {
    await client.end();
  }
  for (const [file, definitions] of [[catalogFile, next.agent], [stateFile, next.state]]) {
    const catalog = { sourceSha: pin.sourceSha, ...definitions };
    const existing = JSON.parse(readFileSync(file, "utf8"));
    const unchanged = definitionsUnchanged(existing, definitions);
    const counts = `${Object.keys(definitions.routines).length} routines, ${Object.keys(definitions.triggers).length} triggers, ${Object.keys(definitions.expressions).length} expressions`;
    if (typeof flags.ddl !== "string" || flags.write === true) {
      writeFileSync(file, `${JSON.stringify(catalog, null, 2)}\n`);
    }
    console.log(`Qualified ${fileURLToPath(file)} (${counts}) from ${pin.sourceSha}, definitionsUnchanged=${unchanged}`);
    if (!unchanged) console.log("Commit the regenerated catalog and rebuild core/dist.");
  }
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  try {
    await main(process.argv.slice(2));
  } catch (error) {
    console.error(error instanceof Error ? error.message : error);
    process.exit(1);
  }
}
