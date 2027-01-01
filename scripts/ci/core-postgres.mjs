import { execFileSync, spawn } from "node:child_process";
import { appendFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, realpathSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { checkPinnedSchedulerMessages } from "./pinned-scheduler-messages.mjs";

const root = fileURLToPath(new URL("../../", import.meta.url));

function isValidNativeCheckout(checkout) {
  return existsSync(join(checkout, "package.json"))
    && existsSync(join(checkout, "node_modules"))
    && existsSync(join(checkout, "node_modules/.modules.yaml"));
}

function prepareNativeCheckout(directory, run, env) {
  const { sourceSha } = JSON.parse(readFileSync(join(root, "gateway/openclaw-tarball/current.json"), "utf8"));
  if (!/^[a-f0-9]{40}$/.test(sourceSha)) throw new Error("Invalid pinned Native source SHA");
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

function emitNativeDdl(directory, checkout, run, env) {
  const file = join(directory, "native-ddl.json");
  writeFileSync(file, run("go", ["run", "./cmd/qualify-store-catalog", "emit-ddl", checkout], {
    cwd: join(root, "fleet-controller/go"), env, stdio: ["ignore", "pipe", "inherit"], maxBuffer: 8 * 1024 * 1024,
  }));
  return file;
}

function runStatePinRollCheck({ bin, connection, socket, checkout, env, run }) {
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
    run("go", ["test", "-timeout", "300s", "-count=1", "-run", "^TestNativeState", "./internal/runtimerestore"], {
      cwd: join(root, "gateway-supervisor/go"),
      env: { ...env, OCTOGEE_TEST_POSTGRES_DSN: gatewayDsn.href, OCTOGEE_TEST_OPENCLAW_CHECKOUT: checkout },
    });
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

// log_lock_waits names a holder only by process ID, and by the time a step fails the holder is gone.
const lockHolders = String.raw`DO $$
DECLARE wait text;
BEGIN
  FOR wait IN
    SELECT format('lock wait: process %s has waited %s s for process %s (%s, %s, transaction open for %s s), whose last query is: %s',
      waiter.pid, round(extract(epoch FROM clock_timestamp() - waiting.since)), blocker.pid, holder.datname, holder.state,
      round(extract(epoch FROM clock_timestamp() - holder.xact_start)), holder.query)
    FROM pg_stat_activity waiter
    JOIN (SELECT pid, min(waitstart) AS since FROM pg_locks WHERE NOT granted GROUP BY pid) waiting USING (pid)
    CROSS JOIN LATERAL unnest(pg_blocking_pids(waiter.pid)) AS blocker(pid)
    LEFT JOIN pg_stat_activity holder ON holder.pid = blocker.pid
  LOOP
    RAISE LOG '%', wait;
  END LOOP;
END $$
\watch 5
`;

function watchLockHolders({ bin, connection, directory }) {
  const file = join(directory, "lock-holders.sql");
  writeFileSync(file, lockHolders);
  const watch = spawn(join(bin, "psql"), [...connection, "-d", "postgres", "-X", "-f", file], {
    stdio: "ignore", env: { ...process.env, PGOPTIONS: "-c log_error_verbosity=terse -c log_min_error_statement=panic" },
  });
  watch.on("error", error => console.error(`Lock holders were not recorded: ${error.message}`));
  watch.unref();
  return watch;
}

const lockEvent = /(?:LOG|ERROR): {2}(?:process \d+ .*(?:Lock on|deadlock)|lock wait:|deadlock detected|canceling statement due to lock timeout)/;

function lockLines(log) {
  let related = false;
  return log.replace(/\n\t[ \t]*/g, " ").split("\n").filter(line => {
    if (!/\] (?:DETAIL|HINT|CONTEXT|STATEMENT): /.test(line)) related = lockEvent.test(line);
    return related;
  }).slice(-200).map(line => line
    .replace(/\b(password\b\s*=?\s*)[^]*/i, "$1[redacted]")
    .replace(/postgres(?:ql)?:\/\/\S+|SCRAM-SHA-256\S+/gi, "[redacted]")
    .slice(0, 600));
}

function recordStepFailure({ failures, log }, label, fn) {
  const { length } = readFileSync(log);
  try {
    fn();
  } catch (error) {
    failures.push(`${label}: ${error.message}`);
    const lines = lockLines(readFileSync(log).subarray(length).subarray(-4 * 1024 * 1024).toString("utf8"));
    if (lines.length) console.error([`${label}. PostgreSQL lock waits:`, ...lines].join("\n"));
  }
}

// Split only top-level names. The complement includes bare TestPostgres and
// future tests with numeric, lowercase or non-ASCII suffixes.
const controllerFilters = new Map([
  ["go-fleet-controller-a-f", ["-run", "^TestPostgres[A-F]"]],
  ["go-fleet-controller-g-r", ["-run", "^TestPostgres[G-R]"]],
  ["go-fleet-controller-rest", ["-run", "^TestPostgres($|[^A-R])"]],
]);

function parseMode(only) {
  if (only === "all" || only === "go") return { runGoFleetController: true, runGoFleetOther: true, runGoOther: true };
  if (only === "go-fleet") return { runGoFleetController: true, runGoFleetOther: true, runGoOther: false };
  if (only === "go-fleet-controller" || controllerFilters.has(only)) {
    return { runGoFleetController: true, runGoFleetOther: false, runGoOther: false, filter: controllerFilters.get(only) };
  }
  if (only === "go-fleet-other") return { runGoFleetController: false, runGoFleetOther: true, runGoOther: false };
  if (only === "go-other") return { runGoFleetController: false, runGoFleetOther: false, runGoOther: true };
  throw new Error(`Unsupported core-postgres mode: ${only}`);
}

function runGoPostgresSuites({ failures, log, bin, connection, socket, checkout, env, run, runGoFleetController, runGoFleetOther, runGoOther, filter = ["-run", "^TestPostgres"] }) {
  const step = (label, fn) => recordStepFailure({ failures, log }, label, fn);
  if (runGoOther) {
    step("Go core PostgreSQL integration failed", () => run("go", ["test", "-race", "-timeout", "120s", "-count=1", "./..."], { cwd: join(root, "core/go"), env }));
  }
  if (runGoFleetOther) {
    step("Pinned scheduler messages", () => checkPinnedSchedulerMessages(root, checkout));
  }
  if (runGoFleetController || runGoFleetOther) {
    // Go applies this limit to the entire package. The controller race suite simulates
    // hours of restart and recovery ticks against PostgreSQL, so independent tests run in parallel.
    const packages = [
      ...(runGoFleetController ? ["./internal/controller"] : []),
      ...(runGoFleetOther ? ["./internal/adminapi", "./internal/migration", "./cmd/qualify-store-catalog"] : []),
    ];
    const fleetEnv = runGoFleetController
      ? { ...env, OCTOGEE_TEST_RESET_HOST: new URL(env.OCTOGEE_TEST_POSTGRES_DSN).searchParams.get("host") }
      : env;
    step("Go fleet PostgreSQL integration failed", () => run("go", ["test", "-race", "-timeout", "600s", "-count=1", ...filter, ...packages], { cwd: join(root, "fleet-controller/go"), env: fleetEnv }));
  }
  if (runGoFleetOther) {
    step("PostgreSQL state pin-roll failed", () => runStatePinRollCheck({ bin, connection, socket, checkout, env, run }));
  }
  if (runGoOther) {
    step("Go platform API PostgreSQL integration failed", () => run("go", ["test", "-race", "-timeout", "120s", "-count=1", "-run", "^TestPostgres", "./internal/...", "./cmd/octogee-api"], { cwd: join(root, "platform-api/go"), env }));
    step("Go gateway supervisor PostgreSQL integration failed", () => run("go", ["test", "-race", "-timeout", "120s", "-count=1", "-run", "^TestPostgres", "./internal/..."], { cwd: join(root, "gateway-supervisor/go"), env }));
    step("Go broker ledger integration failed", () => run("go", ["test", "-race", "-timeout", "60s", "-count=1", "-run", "^TestPostgres", "./internal/pgstore"], { cwd: join(root, "llm-broker/go"), env }));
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

function cacheNativeCheckout(run) {
  if (!process.env.OCTOGEE_CI_NATIVE_CACHE_DIR?.trim()) throw new Error("native-checkout needs OCTOGEE_CI_NATIVE_CACHE_DIR");
  prepareNativeCheckout("", run, process.env);
}

export function runCorePostgresChecks({ only = "all" } = {}) {
  const run = (command, args, options = {}) => execFileSync(command, args, { cwd: root, stdio: "inherit", ...options });
  if (only === "native-checkout") return cacheNativeCheckout(run);
  const mode = parseMode(only);
  const { runGoFleetController, runGoFleetOther } = mode;
  const needsNative = runGoFleetController || runGoFleetOther;
  const bin = "/usr/lib/postgresql/16/bin";
  const server = (command, args) => process.getuid?.() === 0
    ? run("/usr/sbin/runuser", ["-u", "postgres", "--", join(bin, command), ...args])
    : run(join(bin, command), args);
  const version = run(join(bin, "postgres"), ["--version"], { encoding: "utf8", stdio: "pipe" });
  if (!/^postgres \(PostgreSQL\) 16\./.test(version)) throw new Error("Core CI requires PostgreSQL 16");
  const directory = mkdtempSync(join(tmpdir(), "oc-pg-"));
  const data = join(directory, "data");
  const socket = join(directory, "socket");
  const log = join(directory, "server.log");
  let started = false;
  let watch;
  try {
    mkdirSync(socket, { mode: 0o700 });
    if (process.getuid?.() === 0) run("chown", ["-R", "postgres:postgres", directory]);
    server("initdb", ["-D", data, "--username=postgres", "--auth-local=trust", "--auth-host=reject", "--encoding=UTF8", "--no-locale"]);
    appendFileSync(join(data, "postgresql.conf"), `\nlisten_addresses = ''\nunix_socket_directories = '${socket.replaceAll("'", "''")}'\nunix_socket_permissions = 0700\nfsync = off\nmax_locks_per_transaction = 64\nlog_lock_waits = on\n`);
    server("pg_ctl", ["-D", data, "-l", log, "-w", "-t", "30", "start"]);
    started = true;
    const connection = ["-h", socket, "-U", "postgres", "-v", "ON_ERROR_STOP=1"];
    run(join(bin, "psql"), [...connection, "-d", "postgres", "-c", "CREATE ROLE octogee_ci_admin LOGIN NOSUPERUSER NOCREATEDB CREATEROLE NOREPLICATION NOBYPASSRLS"]);
    run(join(bin, "createdb"), ["-h", socket, "-U", "postgres", "-O", "octogee_ci_admin", "octogee_ci"]);
    run(join(bin, "psql"), [...connection, "-d", "octogee_ci", "-c", "CREATE EXTENSION vector; CREATE EXTENSION unaccent; CREATE EXTENSION pg_trgm"]);
    if (runGoFleetController) {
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
    const checkout = needsNative ? prepareNativeCheckout(directory, run, env) : "";
    if (needsNative) env.OCTOGEE_TEST_NATIVE_AGENT_DDL = emitNativeDdl(directory, checkout, run, env);
    const failures = [];
    watch = watchLockHolders({ bin, connection, directory });
    runGoPostgresSuites({ failures, log, bin, connection, socket, checkout, env, run, ...mode });
    if (failures.length) throw new Error(failures.join("\n"));
  } finally {
    watch?.kill();
    stopPrivateCluster({ started, data, directory, server });
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) {
  const onlyArg = process.argv.slice(2).find(arg => arg.startsWith("--only="));
  runCorePostgresChecks({ only: onlyArg ? onlyArg.slice("--only=".length) : "all" });
}
