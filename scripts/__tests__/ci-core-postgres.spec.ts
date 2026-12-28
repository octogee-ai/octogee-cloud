import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, dirname, join } from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const { exec } = vi.hoisted(() => ({ exec: vi.fn() }));
vi.mock("node:child_process", () => ({ execFileSync: exec }));
import { runCorePostgresChecks } from "../ci/core-postgres.mjs";

let directory: string;
let drift = false;
let integrationFails = false;
let roleValid = true;
let preparationFails = false;
let startedConfiguration = "";
let restartedConfiguration = "";
let pinRollFails = false;
const calls: { command: string; args: string[]; cwd?: string; env?: NodeJS.ProcessEnv }[] = [];
let abortedSource = "`Cron migration already ${row.status}`";

function writeSchedulerSources(checkout: string): void {
  mkdirSync(join(checkout, "src/cron/store"), { recursive: true });
  writeFileSync(join(checkout, "src/cron/migration-scope.ts"), 'throw new Error("Cron migration requires an exact nonempty agentIds scope");\n');
  writeFileSync(join(checkout, "src/cron/store/migration.kernel.ts"), `throw new Error(${abortedSource});\nconst next = phase === "retire" ? "retired" : "aborted";\n`);
}

beforeEach(() => {
  vi.spyOn(process, "getuid").mockReturnValue(501);
  vi.stubEnv("OCTOGEE_TEST_POSTGRES_DSN", "postgresql://ambient-must-not-be-used/example");
  calls.length = 0;
  directory = "";
  drift = integrationFails = pinRollFails = false;
  roleValid = true;
  preparationFails = false;
  startedConfiguration = "";
  restartedConfiguration = "";
  abortedSource = "`Cron migration already ${row.status}`";
  exec.mockReset().mockImplementation((command: string, args: string[], options: { cwd?: string; env?: NodeJS.ProcessEnv }) => {
    calls.push({ command: basename(command), args, cwd: options.cwd, env: options.env });
    if (command === "corepack" && options.cwd) writeSchedulerSources(options.cwd);
    if (basename(command) === "postgres") return "postgres (PostgreSQL) 16.15\n";
    if (basename(command) === "initdb") {
      const data = args[args.indexOf("-D") + 1];
      directory = dirname(data);
      mkdirSync(data);
      writeFileSync(join(data, "postgresql.conf"), "");
    }
    if (basename(command) === "pg_ctl" && args.includes("start")) startedConfiguration = readFileSync(join(args[args.indexOf("-D") + 1], "postgresql.conf"), "utf8");
    if (basename(command) === "pg_ctl" && args.includes("restart")) restartedConfiguration = readFileSync(join(args[args.indexOf("-D") + 1], "postgresql.conf"), "utf8");
    if (basename(command) === "psql" && args.includes("-At")) return roleValid ? "t\n" : "f\n";
    if (basename(command) === "git" && args.includes("diff") && drift) throw new Error("catalog drift");
    if (command === "corepack" && preparationFails) throw new Error("frozen dependency preparation failed");
    if (command === "npm" && args[0] === "test" && integrationFails) throw new Error("integration failed");
    if (args.some((arg) => arg.includes("openclaw-state-pin-roll.spec.ts")) && pinRollFails) {
      throw new Error("pin-roll failed");
    }
    return "";
  });
});
afterEach(() => {
  if (directory) rmSync(directory, { recursive: true, force: true });
  vi.restoreAllMocks();
  vi.unstubAllEnvs();
});

describe("required core PostgreSQL CI", () => {
  it("fails when the pinned OpenClaw scheduler no longer produces a message the schedule observer reads", () => {
    abortedSource = "`Cron migration is ${row.status}`";
    expect(() => runCorePostgresChecks()).toThrow(/Pinned scheduler messages: The pinned OpenClaw scheduler no longer produces/u);
    expect(calls.some(call => call.command === "npm")).toBe(true);
  });

  it("starts and cleans the root-owned fixture when PATH excludes system administration binaries", () => {
    vi.spyOn(process, "getuid").mockReturnValue(0);
    const execute = exec.getMockImplementation()!;
    exec.mockImplementation((command: string, args: string[], options: { env?: NodeJS.ProcessEnv }) => {
      if (command === "runuser") throw Object.assign(new Error("spawnSync runuser ENOENT"), { code: "ENOENT" });
      return command === "/usr/sbin/runuser" ? execute(args[3], args.slice(4), options) : execute(command, args, options);
    });

    runCorePostgresChecks();

    const launches = exec.mock.calls.filter(([command]) => command.endsWith("runuser"));
    expect(launches).toHaveLength(4);
    for (const [command, args] of launches) {
      expect(command).toBe("/usr/sbin/runuser");
      expect(args.slice(0, 3)).toEqual(["-u", "postgres", "--"]);
    }
    expect(launches.map(([, args]) => basename(args[3]))).toEqual(["initdb", "pg_ctl", "pg_ctl", "pg_ctl"]);
    expect(launches[2]![1]).toContain("restart");
    expect(launches.at(-1)![1]).toContain("stop");
    expect(calls.some(call => call.command === "npm" && call.args[0] === "test")).toBe(true);
    expect(existsSync(directory)).toBe(false);
  });

  it("uses an isolated non-superuser owner and runs every required PG suite after pinned catalog qualification", () => {
    runCorePostgresChecks();
    const extraction = calls.findIndex(call => call.args.includes("--emit-ddl"));
    const qualifier = calls.findIndex(call => call.args.includes("--write"));
    const checkout = calls.findIndex(call => call.command === "git" && call.args.includes("checkout"));
    const dependencies = calls.findIndex(call => call.command === "corepack");
    expect(checkout).toBeGreaterThan(-1);
    const fetched = calls.find(call => call.command === "git" && call.args.includes("fetch"))!;
    expect(calls[checkout].args).toEqual(["-C", join(directory, "native"), "checkout", "--detach", fetched.args.at(-1)]);
    expect(calls[dependencies].args).toEqual(["pnpm", "--filter", ".", "install", "--frozen-lockfile", "--ignore-scripts"]);
    expect(dependencies).toBeGreaterThan(checkout);
    expect(extraction).toBeGreaterThan(dependencies);
    expect(calls[extraction].args.slice(1)).toEqual(["--emit-ddl", join(directory, "native")]);
    expect(qualifier).toBeGreaterThan(extraction);
    const diff = calls.findIndex(call => call.command === "git" && call.args.includes("diff"));
    const integration = calls.findIndex(call => call.command === "npm" && call.args[0] === "test");
    const nativeDdlPath = join(directory, "native-ddl.json");
    expect(calls[qualifier].args.slice(1)).toEqual([
      `--ddl=${nativeDdlPath}`, `--source-sha=${fetched.args.at(-1)}`, "--write",
    ]);
    expect(calls[integration].env!.OCTOGEE_TEST_NATIVE_AGENT_DDL).toBe(nativeDdlPath);
    expect(diff).toBeGreaterThan(qualifier);
    expect(integration).toBeGreaterThan(diff);
    const source = new URL("../../core/src/", import.meta.url);
    const specs = readdirSync(source, { recursive: true })
      .filter(file => file.endsWith(".integration.spec.ts"))
      .map(file => "src/" + file.replaceAll("\\", "/"))
      .sort();
    expect(specs.length).toBeGreaterThanOrEqual(46);
    expect(specs).toEqual(expect.arrayContaining([
      "src/agent-store-handoff.integration.spec.ts",
      "src/held-return-database-barrier.integration.spec.ts",
      "src/platform-state/postgres/__tests__/migrate.integration.spec.ts",
    ]));
    const runs = calls.filter(call => call.command === "npm" && call.args[0] === "test");
    expect(runs.map(run => run.args.at(-1))).toEqual(["--maxWorkers=1", "--maxWorkers=3"]);
    expect(runs[0].args).toContain("src/held-return-database-barrier.integration.spec.ts");
    expect(runs[0].args).toContain("src/agent-store-postgres.integration.spec.ts");
    expect(runs.flatMap(run => run.args.slice(2, -1)).sort()).toEqual(specs);
    expect(runs[1].env).toEqual(runs[0].env);
    const dsn = new URL(calls[integration].env!.OCTOGEE_TEST_POSTGRES_DSN!);
    expect(dsn.username).toBe("octogee_ci_admin");
    const fleet = calls.filter(call => call.command === "go" && call.args.includes("./internal/controller"));
    expect(fleet).toHaveLength(1);
    expect(fleet[0]!.env!.OCTOGEE_TEST_RESET_HOST).toBe(join(directory, "socket"));
    expect(calls.some(call => call.command === "createdb" && call.args.includes("octogee_ci_reset"))).toBe(true);
    expect(fleet[0]!.args).toEqual([
      "test", "-race", "-timeout", "600s", "-count=1", "-run", "^TestPostgres",
      "./internal/controller", "./internal/adminapi", "./internal/migration",
    ]);
    const platform = calls.filter(call => call.command === "go" && call.cwd?.endsWith("platform-api/go"));
    expect(platform).toHaveLength(1);
    expect(platform[0]!.args).toEqual(expect.arrayContaining(["^TestPostgres", "./internal/...", "./cmd/octogee-api"]));
    expect(platform[0]!.env!.OCTOGEE_TEST_POSTGRES_DSN).toBe(dsn.href);
    expect(fleet[0]!.env!.OCTOGEE_TEST_POSTGRES_DSN).toBe(dsn.href);
    const supervisor = calls.filter(call => call.command === "go" && call.cwd?.endsWith("gateway-supervisor/go"));
    expect(supervisor).toHaveLength(1);
    expect(supervisor[0]!.args).toEqual(expect.arrayContaining(["-run", "^TestPostgres", "./internal/..."]));
    expect(supervisor[0]!.env!.OCTOGEE_TEST_POSTGRES_DSN).toBe(dsn.href);
    expect(dsn.searchParams.get("host")).toBe(join(directory, "socket"));
    expect(startedConfiguration).toMatch(/^max_locks_per_transaction = 10$/m);
    expect(calls[integration].env!.PATH!.split(":")[0]).toBe("/usr/lib/postgresql/16/bin");
    expect(calls.find(call => call.command === "psql" && call.args.some(arg => arg.includes("CREATE ROLE")))?.args.join(" ")).toContain("NOSUPERUSER NOCREATEDB CREATEROLE");
    expect(calls.at(-1)?.args).toContain("stop");
    expect(existsSync(directory)).toBe(false);
  });

  it("stops its database and refuses qualification when frozen Native preparation fails", () => {
    preparationFails = true;
    expect(() => runCorePostgresChecks()).toThrow("frozen dependency preparation failed");
    expect(calls.some(call => call.args.some(arg => arg.endsWith("qualify-agent-store-routines.mjs")))).toBe(false);
    expect(calls.some(call => call.command === "npm")).toBe(false);
    expect(calls.at(-1)?.args).toContain("stop");
    expect(existsSync(directory)).toBe(false);
  });

  it("fails a wrong-role preflight before qualification or tests and stops its private server", () => {
    roleValid = false;
    expect(() => runCorePostgresChecks()).toThrow(/non-superuser/);
    expect(calls.some(call => call.command === "npm")).toBe(false);
    expect(calls.some(call => call.args.some(arg => arg.endsWith("qualify-agent-store-routines.mjs")))).toBe(false);
    expect(calls.at(-1)?.args).toContain("stop");
    expect(existsSync(directory)).toBe(false);
  });

  it("preserves catalog drift as failure while still running integration, including its own failure", () => {
    drift = integrationFails = true;
    expect(() => runCorePostgresChecks()).toThrow(/catalog drift[\s\S]*integration failed/);
    expect(calls.some(call => call.command === "npm")).toBe(true);
    expect(calls.some(call => call.command === "git" && call.args.includes("restore"))).toBe(false);
    expect(calls.at(-1)?.args).toContain("stop");
    expect(existsSync(directory)).toBe(false);
  });

  it("reuses a cached pinned OpenClaw checkout when OCTOGEE_CI_NATIVE_CACHE_DIR already holds it", () => {
    const cacheDir = mkdtempSync(join(tmpdir(), "oc-native-cache-"));
    try {
      const { sourceSha } = JSON.parse(readFileSync(new URL("../../gateway/openclaw-tarball/current.json", import.meta.url), "utf8"));
      const cached = join(cacheDir, sourceSha);
      mkdirSync(join(cached, "node_modules"), { recursive: true });
      writeFileSync(join(cached, "package.json"), "{}");
      writeFileSync(join(cached, "node_modules/.modules.yaml"), "hoistedDependencies: {}\n");
      writeSchedulerSources(cached);
      vi.stubEnv("OCTOGEE_CI_NATIVE_CACHE_DIR", cacheDir);

      runCorePostgresChecks();

      expect(calls.some(call => call.command === "git" && call.args.includes("fetch"))).toBe(false);
      expect(calls.some(call => call.command === "corepack")).toBe(false);
      const extraction = calls.find(call => call.args.includes("--emit-ddl"));
      expect(extraction?.args.slice(1)).toEqual(["--emit-ddl", cached]);
    } finally {
      rmSync(cacheDir, { recursive: true, force: true });
    }
  });

  it("populates OCTOGEE_CI_NATIVE_CACHE_DIR atomically with intact pnpm symlinks and cleans staging on failure", () => {
    const cacheDir = mkdtempSync(join(tmpdir(), "oc-native-cache-miss-"));
    try {
      const { sourceSha } = JSON.parse(readFileSync(new URL("../../gateway/openclaw-tarball/current.json", import.meta.url), "utf8"));
      vi.stubEnv("OCTOGEE_CI_NATIVE_CACHE_DIR", cacheDir);
      const baseImpl = exec.getMockImplementation()!;
      exec.mockImplementation((command: string, args: string[], options: { cwd?: string; env?: NodeJS.ProcessEnv }) => {
        const result = baseImpl(command, args, options);
        if (command === "corepack" && options.cwd) {
          mkdirSync(join(options.cwd, "node_modules/.pnpm/pkg@1/node_modules/pkg"), { recursive: true });
          writeFileSync(join(options.cwd, "node_modules/.pnpm/pkg@1/node_modules/pkg/index.js"), "export default 1;\n");
          symlinkSync(".pnpm/pkg@1/node_modules/pkg", join(options.cwd, "node_modules/pkg"));
          writeFileSync(join(options.cwd, "node_modules/.modules.yaml"), "hoistedDependencies: {}\n");
          writeFileSync(join(options.cwd, "package.json"), "{}");
        }
        return result;
      });

      runCorePostgresChecks();
      const cached = join(cacheDir, sourceSha);
      expect(existsSync(join(cached, "package.json"))).toBe(true);
      expect(existsSync(join(cached, "node_modules/pkg/index.js"))).toBe(true);

      rmSync(cached, { recursive: true, force: true });
      preparationFails = true;
      expect(() => runCorePostgresChecks()).toThrow("frozen dependency preparation failed");
      expect(readdirSync(cacheDir)).toEqual([]);

      preparationFails = false;
      exec.mockImplementation(baseImpl);
      expect(() => runCorePostgresChecks()).toThrow("Prepared Native checkout is incomplete");
      expect(readdirSync(cacheDir)).toEqual([]);
    } finally {
      rmSync(cacheDir, { recursive: true, force: true });
    }
  });

  it("isolates state pin-roll onto octogee_ci_pin_roll with raised lock capacity and cleans up even on failure", () => {
    runCorePostgresChecks();

    const octogeeCiGrants = calls.filter(
      (call) =>
        call.command === "psql" &&
        call.args.includes("octogee_ci") &&
        call.args.some((arg) => arg.includes("octogee_ci_gateway")),
    );
    expect(octogeeCiGrants).toEqual([]);

    const integrationIndex = calls.findIndex((call) => call.command === "npm" && call.args[0] === "test");
    const restartIndex = calls.findIndex((call) => call.command === "pg_ctl" && call.args.includes("restart"));
    const pinRollDbIndex = calls.findIndex(
      (call) => call.command === "createdb" && call.args.includes("octogee_ci_pin_roll"),
    );
    const pinRollRunIndex = calls.findIndex((call) =>
      call.args.some((arg) => arg.includes("openclaw-state-pin-roll.spec.ts")),
    );
    const dropDbIndex = calls.findIndex(
      (call) => call.command === "psql" && call.args.some((arg) => arg.includes("DROP DATABASE IF EXISTS octogee_ci_pin_roll")),
    );
    const dropRoleIndex = calls.findIndex(
      (call) => call.command === "psql" && call.args.some((arg) => arg.includes("DROP ROLE IF EXISTS octogee_ci_gateway")),
    );

    expect(startedConfiguration).toMatch(/^max_locks_per_transaction = 10$/m);
    expect(restartedConfiguration).toMatch(/^max_locks_per_transaction = 64$/m);
    expect(restartIndex).toBeGreaterThan(integrationIndex);
    const schemaIndex = calls.findIndex(call => call.args.includes("src/platform-state/postgres/__tests__/migrate.integration.spec.ts"));
    expect(schemaIndex).toBeGreaterThan(restartIndex);
    expect(pinRollDbIndex).toBeGreaterThan(schemaIndex);
    expect(pinRollRunIndex).toBeGreaterThan(pinRollDbIndex);
    expect(dropDbIndex).toBeGreaterThan(pinRollRunIndex);
    expect(dropRoleIndex).toBeGreaterThan(dropDbIndex);

    const pinRollDsn = new URL(calls[pinRollRunIndex].env!.OCTOGEE_TEST_POSTGRES_DSN!);
    expect(pinRollDsn.username).toBe("octogee_ci_gateway");
    expect(pinRollDsn.pathname).toBe("/octogee_ci_pin_roll");

    calls.length = 0;
    pinRollFails = true;
    expect(() => runCorePostgresChecks()).toThrow(/pin-roll failed/);
    expect(calls.some((call) => call.args.some((arg) => arg.includes("DROP DATABASE IF EXISTS octogee_ci_pin_roll")))).toBe(true);
    expect(calls.some((call) => call.args.some((arg) => arg.includes("DROP ROLE IF EXISTS octogee_ci_gateway")))).toBe(true);
  });

  it("allows parallel CI jobs to split TypeScript and Go PostgreSQL suites without skipping either", () => {
    runCorePostgresChecks({ only: "ts" });
    expect(calls.some(call => call.command === "npm" && call.args[0] === "test")).toBe(true);
    expect(calls.some(call => call.command === "go")).toBe(false);

    calls.length = 0;
    runCorePostgresChecks({ only: "go" });
    expect(calls.some(call => call.command === "npm" && call.args[0] === "test")).toBe(false);
    expect(calls.some(call => call.args.includes("--write"))).toBe(false);
    expect(calls.some(call => call.args.includes("--emit-ddl"))).toBe(true);
    expect(calls.filter(call => call.command === "go")).toHaveLength(5);
    expect(startedConfiguration).toMatch(/^max_locks_per_transaction = 64$/m);
  });
});
