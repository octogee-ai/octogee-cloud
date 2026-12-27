import { execFileSync } from "node:child_process";
import { appendFileSync, existsSync, globSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, realpathSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { checkPinnedSchedulerMessages } from "./pinned-scheduler-messages.mjs";

const root = fileURLToPath(new URL("../../", import.meta.url));
function postgresSuites() {
  const specs = globSync("src/**/*.integration.spec.ts", { cwd: join(root, "core") })
    .map(file => file.replaceAll("\\", "/"))
    .sort();
  const { serial, schemas } = Object.groupBy(specs, file =>
    /^src\/(agent-store-|held-return-)/.test(file) || file.endsWith("/watch.integration.spec.ts") ? "serial" : "schemas");
  if (!serial?.length || !schemas?.length) throw new Error("Missing core PostgreSQL integration suites");
  return { serial, schemas };
}

function isValidNativeCheckout(checkout) {
  return existsSync(join(checkout, "package.json"))
    && existsSync(join(checkout, "node_modules"))
    && existsSync(join(checkout, "node_modules/.modules.yaml"));
}

function prepareNativeCheckout(directory, sourceSha, run, env) {
  const nativeCacheDir = process.env.OCTOGEE_CI_NATIVE_CACHE_DIR?.trim() || "";
  const cachedCheckout = nativeCacheDir ? join(nativeCacheDir, sourceSha) : "";
  if (cachedCheckout && isValidNativeCheckout(cachedCheckout)) {
    return cachedCheckout;
  }
  const staging = cachedCheckout ? join(nativeCacheDir, `.staging-${sourceSha}-${process.pid}`) : "";
  const checkout = staging || join(directory, "native");
  if (staging) {
    mkdirSync(nativeCacheDir, { recursive: true });
    rmSync(staging, { recursive: true, force: true });
  }
  try {
    run("git", ["init", "--quiet", checkout]);
    run("git", ["-C", checkout, "fetch", "--depth=1", "https://github.com/ceckert/openclaw.git", sourceSha], {
      env: { ...env, GIT_TERMINAL_PROMPT: "0", GIT_CONFIG_NOSYSTEM: "1", GIT_CONFIG_GLOBAL: "/dev/null" },
    });
    run("git", ["-C", checkout, "checkout", "--detach", sourceSha]);
    run("corepack", ["pnpm", "--filter", ".", "install", "--frozen-lockfile", "--ignore-scripts"], { cwd: checkout, env });
    if (staging) {
      if (!isValidNativeCheckout(staging)) {
        throw new Error("Prepared Native checkout is incomplete");
      }
      rmSync(cachedCheckout, { recursive: true, force: true });
      renameSync(staging, cachedCheckout);
      return cachedCheckout;
    }
    return checkout;
  } catch (error) {
    if (staging) rmSync(staging, { recursive: true, force: true });
    throw error;
  }
}

function runStatePinRollCheck({ bin, connection, directory, socket, checkout, env, run }) {
  const testsVitest = join(root, "tests/node_modules/vitest/vitest.mjs");
  const coreVitest = join(root, "core/node_modules/vitest/vitest.mjs");
  let createdRole = false;
  let createdDb = false;
  try {
    run(join(bin, "createdb"), ["-h", socket, "-U", "postgres", "-O", "octogee_ci_admin", "octogee_ci_pin_roll"]);
    createdDb = true;
    run(join(bin, "psql"), [...connection, "-d", "octogee_ci_pin_roll", "-c", "CREATE EXTENSION vector; CREATE EXTENSION unaccent; CREATE EXTENSION pg_trgm"]);
    run(join(bin, "psql"), [...connection, "-d", "octogee_ci_pin_roll", "-c", "CREATE ROLE octogee_ci_gateway LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS; GRANT CONNECT, CREATE ON DATABASE octogee_ci_pin_roll TO octogee_ci_gateway"]);
    createdRole = true;
    const gatewayDsn = new URL("postgresql://octogee_ci_gateway@localhost/octogee_ci_pin_roll");
    gatewayDsn.searchParams.set("host", socket);
    const pinRollEnv = {
      ...env,
      OCTOGEE_TEST_POSTGRES_DSN: gatewayDsn.href,
      OCTOGEE_TEST_OPENCLAW_CHECKOUT: checkout,
    };
    const pinRollConfig = join(directory, "pin-roll.vitest.mjs");
    writeFileSync(pinRollConfig, 'export default { test: { environment: "node", include: ["tests/specs/openclaw-state-pin-roll.spec.ts"] } };\n');
    const pinRollCommand = existsSync(testsVitest)
      ? { cwd: join(root, "tests"), args: [testsVitest, "run", "--root", join(root, "tests"), "specs/openclaw-state-pin-roll.spec.ts"] }
      : { cwd: join(root, "core"), args: [coreVitest, "run", "--config", pinRollConfig, "--root", root, "tests/specs/openclaw-state-pin-roll.spec.ts"] };
    run(process.execPath, pinRollCommand.args, { cwd: pinRollCommand.cwd, env: pinRollEnv });
  } finally {
    try {
      if (createdDb) {
        run(join(bin, "psql"), [...connection, "-d", "postgres", "-c", "DROP DATABASE IF EXISTS octogee_ci_pin_roll WITH (FORCE)"]);
      }
    } finally {
      if (createdRole) {
        run(join(bin, "psql"), [...connection, "-d", "postgres", "-c", "DROP ROLE IF EXISTS octogee_ci_gateway"]);
      }
    }
  }
}

function recordStepFailure(failures, label, fn) {
  try {
    fn();
  } catch (error) {
    failures.push(`${label}: ${error.message}`);
  }
}

function parseMode(only) {
  if (only === "all") return { runTs: true, runGoFleet: true, runGoOther: true };
  if (only === "ts") return { runTs: true, runGoFleet: false, runGoOther: false };
  if (only === "go") return { runTs: false, runGoFleet: true, runGoOther: true };
  if (only === "go-fleet") return { runTs: false, runGoFleet: true, runGoOther: false };
  if (only === "go-other") return { runTs: false, runGoFleet: false, runGoOther: true };
  throw new Error(`Unsupported core-postgres mode: ${only}`);
}

function runTsPostgresSuites({ failures, qualifier, nativeDdlPath, sourceSha, checkout, suites, data, directory, server, bin, connection, socket, env, run }) {
  run(process.execPath, [qualifier, `--ddl=${nativeDdlPath}`, `--source-sha=${sourceSha}`, "--write"], { env });
  recordStepFailure(failures, "Pinned scheduler messages", () => checkPinnedSchedulerMessages(root, checkout));
  recordStepFailure(failures, "Qualified Native catalog drift", () => run("git", ["diff", "--exit-code", "--", "core/src/agent-store-routines.json", "core/src/builder-state-routines.json"]));
  const integrate = (specs, workers) => recordStepFailure(failures, "PostgreSQL integration failed", () =>
    run("npm", ["test", "--", ...specs, `--maxWorkers=${workers}`], { cwd: join(root, "core"), env }));
  integrate(suites.serial, 1);
  appendFileSync(join(data, "postgresql.conf"), "\nmax_locks_per_transaction = 64\n");
  server("pg_ctl", ["-D", data, "-l", join(directory, "server.log"), "-m", "fast", "-w", "-t", "30", "restart"]);
  integrate(suites.schemas, 3);
  recordStepFailure(failures, "PostgreSQL state pin-roll failed", () => runStatePinRollCheck({ bin, connection, directory, socket, checkout, env, run }));
}

function runGoPostgresSuites({ failures, env, run, runGoFleet = true, runGoOther = true }) {
  if (runGoOther) {
    recordStepFailure(failures, "Go core PostgreSQL integration failed", () => run("go", ["test", "-race", "-timeout", "120s", "-count=1", "./..."], { cwd: join(root, "core/go"), env }));
  }
  if (runGoFleet) {
    // Go applies this limit to the entire package. The controller race suite simulates
    // hours of restart and recovery ticks against PostgreSQL, so independent tests run in parallel.
    recordStepFailure(failures, "Go fleet PostgreSQL integration failed", () => run("go", ["test", "-race", "-timeout", "300s", "-count=1", "-run", "^TestPostgres", "./internal/controller", "./internal/adminapi", "./internal/migration"], { cwd: join(root, "fleet-controller/go"), env: { ...env, OCTOGEE_TEST_RESET_HOST: new URL(env.OCTOGEE_TEST_POSTGRES_DSN).searchParams.get("host") } }));
  }
  if (runGoOther) {
    recordStepFailure(failures, "Go platform API PostgreSQL integration failed", () => run("go", ["test", "-race", "-timeout", "120s", "-count=1", "-run", "^TestPostgres", "./internal/...", "./cmd/octogee-api"], { cwd: join(root, "platform-api/go"), env }));
    recordStepFailure(failures, "Go gateway supervisor PostgreSQL integration failed", () => run("go", ["test", "-race", "-timeout", "120s", "-count=1", "-run", "^TestPostgres", "./internal/..."], { cwd: join(root, "gateway-supervisor/go"), env }));
    recordStepFailure(failures, "Go broker ledger integration failed", () => run("go", ["test", "-race", "-timeout", "60s", "-count=1", "-run", "^TestPostgresUsageLedgerContracts$", "./internal/pgstore"], { cwd: join(root, "llm-broker/go"), env }));
  }
}

function stopPrivateCluster({ started, data, directory, server }) {
  let stopped = false;
  try {
    if (started || existsSync(join(data, "postmaster.pid"))) server("pg_ctl", ["-D", data, "-m", "fast", "-w", "-t", "30", "stop"]);
    stopped = true;
  } finally {
    if (stopped) rmSync(directory, { recursive: true, force: true });
    else console.error(`PostgreSQL cleanup failed; retained private cluster at ${directory}`);
  }
}

export function runCorePostgresChecks({ only = "all" } = {}) {
  const { runTs, runGoFleet, runGoOther } = parseMode(only);
  const bin = "/usr/lib/postgresql/16/bin";
  const run = (command, args, options = {}) => execFileSync(command, args, { cwd: root, stdio: "inherit", ...options });
  const server = (command, args) => process.getuid?.() === 0
    ? run("/usr/sbin/runuser", ["-u", "postgres", "--", join(bin, command), ...args])
    : run(join(bin, command), args);
  const version = run(join(bin, "postgres"), ["--version"], { encoding: "utf8", stdio: "pipe" });
  if (!/^postgres \(PostgreSQL\) 16\./.test(version)) throw new Error("Core CI requires PostgreSQL 16");
  const suites = runTs ? postgresSuites() : { serial: [], schemas: [] };
  const directory = mkdtempSync(join(tmpdir(), "oc-pg-"));
  const data = join(directory, "data");
  const socket = join(directory, "socket");
  let started = false;
  try {
    mkdirSync(socket, { mode: 0o700 });
    if (process.getuid?.() === 0) run("chown", ["-R", "postgres:postgres", directory]);
    server("initdb", ["-D", data, "--username=postgres", "--auth-local=trust", "--auth-host=reject", "--encoding=UTF8", "--no-locale"]);
    appendFileSync(join(data, "postgresql.conf"), `\nlisten_addresses = ''\nunix_socket_directories = '${socket.replaceAll("'", "''")}'\nunix_socket_permissions = 0700\nfsync = off\nmax_locks_per_transaction = ${runTs ? 10 : 64}\n`);
    server("pg_ctl", ["-D", data, "-l", join(directory, "server.log"), "-w", "-t", "30", "start"]);
    started = true;
    const connection = ["-h", socket, "-U", "postgres", "-v", "ON_ERROR_STOP=1"];
    run(join(bin, "psql"), [...connection, "-d", "postgres", "-c", "CREATE ROLE octogee_ci_admin LOGIN NOSUPERUSER NOCREATEDB CREATEROLE NOREPLICATION NOBYPASSRLS"]);
    run(join(bin, "createdb"), ["-h", socket, "-U", "postgres", "-O", "octogee_ci_admin", "octogee_ci"]);
    run(join(bin, "psql"), [...connection, "-d", "octogee_ci", "-c", "CREATE EXTENSION vector; CREATE EXTENSION unaccent; CREATE EXTENSION pg_trgm"]);
    if (runGoFleet) {
      // The reset script evicts clients and removes schemas. Keep it off the shared test database.
      run(join(bin, "createdb"), ["-h", socket, "-U", "postgres", "-O", "octogee_ci_admin", "octogee_ci_reset"]);
      run(join(bin, "psql"), [...connection, "-d", "octogee_ci_reset", "-c", "CREATE EXTENSION vector; CREATE EXTENSION unaccent; CREATE EXTENSION pg_trgm"]);
    }
    const dsn = new URL("postgresql://octogee_ci_admin@localhost/octogee_ci");
    dsn.searchParams.set("host", socket);
    const env = { ...process.env, OCTOGEE_TEST_POSTGRES_DSN: dsn.href, PATH: [bin, process.env.PATH].filter(Boolean).join(":") };
    const preflight = run(join(bin, "psql"), [dsn.href, "-v", "ON_ERROR_STOP=1", "-At", "-c", `SELECT current_user = 'octogee_ci_admin'
      AND current_setting('server_version_num')::int BETWEEN 160000 AND 169999
      AND NOT rolsuper AND rolcreaterole AND NOT rolcreatedb AND NOT rolbypassrls
      AND (SELECT datdba FROM pg_database WHERE datname = current_database()) = oid
      AND (SELECT extversion FROM pg_extension WHERE extname = 'vector') = '0.8.7'
      FROM pg_roles WHERE rolname = current_user`], { env, encoding: "utf8", stdio: "pipe" });
    if (preflight.trim() !== "t") throw new Error("Core PostgreSQL CI requires a non-superuser CREATEROLE database owner and pgvector 0.8.7");
    const { sourceSha } = JSON.parse(readFileSync(join(root, "gateway/openclaw-tarball/current.json"), "utf8"));
    if (!/^[a-f0-9]{40}$/.test(sourceSha)) throw new Error("Invalid pinned Native source SHA");
    const checkout = prepareNativeCheckout(directory, sourceSha, run, env);
    const qualifier = join(root, "core/qualify-agent-store-routines.mjs");
    const nativeDdlPath = join(directory, "native-ddl.json");
    writeFileSync(nativeDdlPath, run(process.execPath, [qualifier, "--emit-ddl", checkout], {
      env, stdio: ["ignore", "pipe", "inherit"], maxBuffer: 8 * 1024 * 1024,
    }));
    env.OCTOGEE_TEST_NATIVE_AGENT_DDL = nativeDdlPath;
    const failures = [];
    if (runTs) runTsPostgresSuites({ failures, qualifier, nativeDdlPath, sourceSha, checkout, suites, data, directory, server, bin, connection, socket, env, run });
    if (runGoFleet || runGoOther) runGoPostgresSuites({ failures, env, run, runGoFleet, runGoOther });
    if (failures.length) throw new Error(failures.join("\n"));
  } finally {
    stopPrivateCluster({ started, data, directory, server });
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) {
  const onlyArg = process.argv.slice(2).find(arg => arg.startsWith("--only="));
  runCorePostgresChecks({ only: onlyArg ? onlyArg.slice("--only=".length) : "all" });
}
