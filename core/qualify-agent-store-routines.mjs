import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { randomUUID } from "node:crypto";
import { fileURLToPath, pathToFileURL } from "node:url";
import { createRequire } from "node:module";
import { agentStoreRoutineFingerprint, agentStoreRoutinesQuery, agentStoreTriggerFingerprint, agentStoreTriggersQuery, agentStoreExpressionFingerprint, agentStoreExpressionsQuery } from "./dist/agent-store-routines.js";

const require = createRequire(new URL("./package.json", import.meta.url));
const pinFile = new URL("../gateway/openclaw-tarball/current.json", import.meta.url);
const catalogFile = new URL("./src/agent-store-routines.json", import.meta.url);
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
  process.stdout.write(JSON.stringify({ metadata: postgresSchemaMetadataSql,
    agents: [...new Set(schemas.map(definition => postgresSchemaSql({ ...definition, searchExtensions }, ${JSON.stringify(SCHEMA_PLACEHOLDER)})))] }));
`], { cwd: checkout, encoding: "utf8", maxBuffer: 4 * 1024 * 1024 }));
}

function collect(target, entries) {
  for (const [key, fingerprint] of entries) {
    target[key] ??= [];
    if (!target[key].includes(fingerprint)) target[key].push(fingerprint);
  }
}

const sorted = table => Object.fromEntries(Object.entries(table).sort(([a], [b]) => a.localeCompare(b)));

export async function qualifyNativeDdl(nativeDdl, { client, escapeIdentifier, schema }) {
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
    next = await qualifyNativeDdl(nativeDdl, { client, escapeIdentifier: pg.escapeIdentifier, schema });
  } finally {
    await client.end();
  }
  const catalog = { sourceSha: pin.sourceSha, ...next };
  const existing = JSON.parse(readFileSync(catalogFile, "utf8"));
  const unchanged = definitionsUnchanged(existing, next);
  const counts = `${Object.keys(next.routines).length} routines, ${Object.keys(next.triggers).length} triggers, ${Object.keys(next.expressions).length} expressions`;
  if (typeof flags.ddl !== "string" || flags.write === true) {
    writeFileSync(catalogFile, `${JSON.stringify(catalog, null, 2)}\n`);
    console.log(`Qualified ${counts} from ${pin.sourceSha} into ${fileURLToPath(catalogFile)}; definitionsUnchanged=${unchanged}`);
  } else {
    console.log(`Qualified ${counts} from ${pin.sourceSha}; definitionsUnchanged=${unchanged}`);
  }
  if (!unchanged) console.log(`Routine definitions changed; commit the regenerated catalog and rebuild core/dist.`);
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  try {
    await main(process.argv.slice(2));
  } catch (error) {
    console.error(error instanceof Error ? error.message : error);
    process.exit(1);
  }
}
