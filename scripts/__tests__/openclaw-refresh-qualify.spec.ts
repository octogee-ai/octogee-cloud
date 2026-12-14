import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  BUILD_SERVICE_ACCOUNT, CONSOLE, PROJECT, REGION, REGISTRY, SOURCE_STAGING, archiveBuildInfo, imagesBundle, installerBundle, postgresBundle, publishedPinFor, resolvePinnedVersion, stageBundle,
  submitArgs, waitForBuilds, writeNativeDdl,
} from "../../gateway/openclaw-tarball/qualify.mjs";
import {
  SCHEMA_PLACEHOLDER, checkEmittedSource, checkPinnedSource, definitionsUnchanged, qualifyNativeDdl, qualifyStoreCatalogs,
} from "../../core/qualify-agent-store-routines.mjs";

const sha = (fill: string) => fill.repeat(40);
const scratch: string[] = [];
const temp = () => {
  const directory = mkdtempSync(join(tmpdir(), "refresh-qualify-"));
  scratch.push(directory);
  return directory;
};
afterEach(() => {
  for (const directory of scratch.splice(0)) rmSync(directory, { recursive: true, force: true });
});

describe("qualification bundles", () => {
  it("stages the packed pair where Dockerfile.base reads them and records the build identity", () => {
    const bundle = installerBundle({ root: "/packed/root.tgz", mattermost: "/packed/mm.tgz", sourceSha: sha("a"), version: "2026.12.1" });
    expect(bundle.config).toBe("gateway/openclaw-tarball/qualify/installer.cloudbuild.yaml");
    expect(bundle.substitutions).toEqual({ _SOURCE_SHA: sha("a"), _VERSION: "2026.12.1", _REGISTRY: REGISTRY });
    expect(bundle.copies).toEqual(expect.arrayContaining([
      { from: "/packed/root.tgz", to: "gateway/openclaw-tarball/openclaw-fork.tgz" },
      { from: "/packed/mm.tgz", to: "gateway/openclaw-tarball/openclaw-mattermost-fork.tgz" },
    ]));
    expect(bundle.copies.find(copy => copy.to === "gateway")?.exclude).toEqual(["node_modules", ".tgz"]);
  });

  it("omits local archive uploads when qualifying already-published installer objects", () => {
    const published = {
      openclawObject: "openclaw-fork-11111111.tgz", openclawSha256: "1".repeat(64),
      mattermostObject: "openclaw-mattermost-22222222.tgz", mattermostSha256: "2".repeat(64),
    };
    const bundle = installerBundle({ published, sourceSha: sha("a"), version: "2026.12.1" });
    expect(bundle.substitutions).toEqual({
      _SOURCE_SHA: sha("a"), _VERSION: "2026.12.1", _REGISTRY: REGISTRY,
      _OPENCLAW_OBJECT: published.openclawObject, _OPENCLAW_SHA256: published.openclawSha256,
      _MATTERMOST_OBJECT: published.mattermostObject, _MATTERMOST_SHA256: published.mattermostSha256,
    });
    expect(bundle.copies.some(copy => copy.to.endsWith(".tgz"))).toBe(false);
  });

  it("refuses an installer bundle without a full source SHA or a version", () => {
    expect(() => installerBundle({ root: "r", mattermost: "m", sourceSha: "abc", version: "1" })).toThrow("--source-sha must be a full 40-character SHA");
    expect(() => installerBundle({ root: "r", mattermost: "m", sourceSha: sha("a"), version: "" })).toThrow("version is required");
  });

  it("carries the pinned catalog, the pin, the pin-roll spec and the native DDL into the PostgreSQL bundle", () => {
    const bundle = postgresBundle({ root: "/packed/root.tgz", sourceSha: sha("a"), previousObject: "openclaw-fork-ff0f8c62.tgz#1794261747834210", previousSha: sha("e"), nativeDdl: "/scratch/native-ddl.json" });
    expect(bundle.substitutions).toEqual({
      _SOURCE_SHA: sha("a"), _PREVIOUS_OBJECT: "openclaw-fork-ff0f8c62.tgz#1794261747834210", _PREVIOUS_SHA: sha("e"),
      _ARTIFACTS: `${SOURCE_STAGING}/${sha("a").slice(0, 12)}/postgres-artifacts`,
    });
    const targets = bundle.copies.map(copy => copy.to);
    expect(targets).toEqual(expect.arrayContaining([
      "pnpm-workspace.yaml", "pnpm-lock.yaml", "core/src", "core/qualify-agent-store-routines.mjs", "tests/vitest.config.ts", "tests/test-setup", "tests/specs/openclaw-state-pin-roll.spec.ts",
      "shared/types", "shared/server",
      "gateway/openclaw-tarball/current.json", "gateway/openclaw.isolated.template.json", "native-ddl.json", "new-openclaw.tgz",
    ]));
    expect(bundle.copies.find(copy => copy.to === "new-openclaw.tgz")?.from).toBe("/packed/root.tgz");
  });

  it("omits uploading the new archive into the PostgreSQL bundle when qualifying from the published pin", () => {
    const published = { openclawObject: "openclaw-fork-11111111.tgz", openclawSha256: "1".repeat(64) };
    const bundle = postgresBundle({
      published, sourceSha: sha("a"), previousObject: "openclaw-fork-ff0f8c62.tgz#1794261747834210", previousSha: sha("e"), nativeDdl: "/scratch/native-ddl.json",
    });
    expect(bundle.substitutions).toMatchObject({ _NEW_OBJECT: published.openclawObject, _NEW_SHA256: published.openclawSha256 });
    expect(bundle.copies.some(copy => copy.to === "new-openclaw.tgz")).toBe(false);
  });

  it("validates the published pin file against --source-sha and resolves the pinned package version", () => {
    const dir = temp();
    const pinFile = join(dir, "current.json");
    const valid = {
      sourceSha: sha("a"),
      openclawObject: "openclaw-fork-11111111.tgz", openclawSha256: "1".repeat(64),
      mattermostObject: "openclaw-mattermost-22222222.tgz", mattermostSha256: "2".repeat(64),
    };
    writeFileSync(pinFile, JSON.stringify(valid));
    expect(publishedPinFor(sha("a"), pinFile)).toEqual(valid);
    expect(() => publishedPinFor(sha("b"), pinFile)).toThrow(`current.json pins ${sha("a")}, not --source-sha ${sha("b")}`);
    writeFileSync(pinFile, JSON.stringify({ ...valid, openclawSha256: "" }));
    expect(() => publishedPinFor(sha("a"), pinFile)).toThrow("current.json is missing openclawSha256");

    writeFileSync(join(dir, "package.json"), JSON.stringify({ version: "2026.12.4" }));
    expect(resolvePinnedVersion({ version: "2026.12.5", checkout: dir })).toBe("2026.12.5");
    expect(resolvePinnedVersion({ checkout: dir })).toBe("2026.12.4");
    expect(resolvePinnedVersion({})).toBe("");
  });

  it("refuses a previous pin that is not a generation-pinned object", () => {
    const options = { root: "r", sourceSha: sha("a"), previousSha: sha("e"), nativeDdl: "d" };
    expect(() => postgresBundle({ ...options, previousObject: "openclaw-fork-ff0f8c62.tgz" })).toThrow("<object name>#<generation>");
    expect(() => postgresBundle({ ...options, previousObject: "openclaw-fork-ff0f8c62.tgz#1", previousSha: "short" })).toThrow("--previous-sha");
  });

  it("emits the native DDL only from a clean checkout at the qualified source", () => {
    const directory = temp();
    const checkout = (head: string, dirty = "") => vi.fn((command: string, args: string[]) => {
      if (command === "git") return args.includes("rev-parse") ? `${head}\n` : dirty;
      return JSON.stringify({ metadata: "", agents: [`CREATE SCHEMA ${SCHEMA_PLACEHOLDER}`] });
    });
    const file = writeNativeDdl("/openclaw", sha("a"), directory, checkout(sha("a")));
    expect(JSON.parse(readFileSync(file, "utf8")).agents).toEqual([`CREATE SCHEMA ${SCHEMA_PLACEHOLDER}`]);
    expect(() => writeNativeDdl("/openclaw", sha("a"), directory, checkout(sha("b")))).toThrow(`must be clean at --source-sha ${sha("a")}; it is ${sha("b")}`);
    expect(() => writeNativeDdl("/openclaw", sha("a"), directory, checkout(sha("a"), " M src/file.ts"))).toThrow("with uncommitted changes");
  });

  it("builds the image bundle from the exact octogee-cloud commit with the pinned source", () => {
    const bundle = imagesBundle({ cloudSha: sha("c"), sourceSha: sha("a") });
    expect(bundle.archive).toBe(sha("c"));
    expect(bundle.substitutions).toEqual({ _CLOUD_SHA: sha("c"), _SOURCE_SHA: sha("a"), _REGISTRY: "us-central1-docker.pkg.dev/octogee/octogee" });
    expect(() => imagesBundle({ cloudSha: "dirty", sourceSha: sha("a") })).toThrow("octogee-cloud HEAD must be a full");
  });
});

describe("Cloud Build submission", () => {
  it("submits the staged directory as the CI build service account with every substitution and a source-keyed staging prefix", () => {
    const bundle = installerBundle({ root: "r", mattermost: "m", sourceSha: sha("a"), version: "2026.12.1" });
    const args = submitArgs(bundle, "/staged", { async: true });
    expect(args).toEqual([
      "builds", "submit", `--project=${PROJECT}`, `--region=${REGION}`, `--service-account=${BUILD_SERVICE_ACCOUNT}`,
      "--config=/staged/gateway/openclaw-tarball/qualify/installer.cloudbuild.yaml", `--substitutions=_SOURCE_SHA=${sha("a")},_VERSION=2026.12.1,_REGISTRY=${REGISTRY}`, `--gcs-source-staging-dir=${SOURCE_STAGING}/${sha("a").slice(0, 12)}/installer`,
      "--format=value(id)", "--async", "/staged",
    ]);
    expect(submitArgs(bundle, "/staged")).not.toContain("--async");
  });

  it("stages copies, skips excluded files and refuses a bundle whose config is missing", () => {
    const source = temp();
    mkdirSync(join(source, "gateway/node_modules"), { recursive: true });
    writeFileSync(join(source, "gateway/keep.sh"), "keep");
    writeFileSync(join(source, "gateway/node_modules/skip.js"), "skip");
    writeFileSync(join(source, "gateway/stale.tgz"), "skip");
    const directory = temp();
    const bundle = { config: "gateway/keep.sh", copies: [{ from: join(source, "gateway"), to: "gateway", exclude: ["node_modules", ".tgz"] }] };
    stageBundle(bundle, directory, vi.fn());
    expect(readFileSync(join(directory, "gateway/keep.sh"), "utf8")).toBe("keep");
    expect(existsSync(join(directory, "gateway/node_modules"))).toBe(false);
    expect(existsSync(join(directory, "gateway/stale.tgz"))).toBe(false);
    expect(() => stageBundle({ config: "missing.yaml", copies: [] }, temp(), vi.fn())).toThrow("has no missing.yaml");
    expect(() => stageBundle({ config: "x", copies: [{ from: join(source, "absent"), to: "absent" }] }, temp(), vi.fn())).toThrow("Bundle input is missing");
  });

  it("reads the build commit and version out of a packed archive", () => {
    const run = vi.fn((command: string, args: string[]) => (args.at(-1) === "package/dist/build-info.json" ? JSON.stringify({ commit: sha("a") }) : JSON.stringify({ version: "2026.12.1" })));
    expect(archiveBuildInfo("/packed/root.tgz", run)).toEqual({ commit: sha("a"), version: "2026.12.1" });
    expect(run).toHaveBeenCalledWith("tar", ["-xOf", "/packed/root.tgz", "package/dist/build-info.json"]);
    expect(() => archiveBuildInfo("/packed/bad.tgz", () => JSON.stringify({ commit: "short", version: "1" }))).toThrow("no build-info commit");
  });

  it("waits for every build and fails on the first that does not succeed, naming its console page", async () => {
    const statuses: Record<string, string[]> = { one: ["QUEUED", "WORKING", "SUCCESS"], two: ["WORKING", "FAILURE"] };
    const run = vi.fn((command: string, args: string[]) => `${statuses[args[2]].length > 1 ? statuses[args[2]].shift() : statuses[args[2]][0]}\thttps://logs/${args[2]}`);
    const sleep = vi.fn(async () => {});
    await expect(waitForBuilds(["one", "two"], run, { sleep, interval: 1 })).rejects.toThrow(`Cloud Build two ended FAILURE: ${CONSOLE}/two`);
    expect(sleep).toHaveBeenCalled();
    expect(run.mock.calls.every(([command, args]) => command === "gcloud" && args.includes(`--project=${PROJECT}`) && args.includes(`--region=${REGION}`))).toBe(true);
  });

  it("returns the terminal status and log of each successful build", async () => {
    const run = vi.fn(() => "SUCCESS\thttps://logs/one");
    await expect(waitForBuilds(["one"], run, { interval: 1 })).resolves.toEqual({ one: { id: "one", status: "SUCCESS", logUrl: "https://logs/one", console: `${CONSOLE}/one` } });
  });
});

describe("routine catalog source checks", () => {
  const pin = { sourceSha: sha("a") };
  it("accepts only a clean checkout at the pinned source", () => {
    expect(() => checkPinnedSource(pin, { head: sha("a"), dirty: "" })).not.toThrow();
    expect(() => checkPinnedSource(pin, { head: sha("b"), dirty: "" })).toThrow("exact pinned source SHA");
    expect(() => checkPinnedSource(pin, { head: sha("a"), dirty: " M file" })).toThrow("exact pinned source SHA");
  });

  it("accepts emitted DDL only from the pinned source", () => {
    expect(() => checkEmittedSource(pin, sha("a"))).not.toThrow();
    expect(() => checkEmittedSource(pin, sha("b"))).toThrow(`came from ${sha("b")}, but current.json pins ${sha("a")}`);
  });

  it("binds the emitted DDL to the live qualification schema before running it", async () => {
    const queries: string[] = [];
    const client = { query: vi.fn(async (sql: string) => { queries.push(sql); return { rows: [] }; }) };
    const nativeDdl = { metadata: `CREATE TABLE ${SCHEMA_PLACEHOLDER}.meta ()`, agents: [`CREATE FUNCTION ${SCHEMA_PLACEHOLDER}.f() RETURNS void`] };
    const result = await qualifyNativeDdl(nativeDdl, { client, escapeIdentifier: (name: string) => `"${name}"`, schema: "qual_live" });
    expect(queries).toContain("CREATE TABLE qual_live.meta ()");
    expect(queries).toContain("CREATE FUNCTION qual_live.f() RETURNS void");
    expect(queries.some(sql => sql.includes(SCHEMA_PLACEHOLDER))).toBe(false);
    expect(result).toEqual({ routines: {}, triggers: {}, expressions: {} });
  });

  it("keeps first-use state constraints out of the agent catalog", async () => {
    let family = "";
    const client = { query: async (sql: string) => {
      if (sql === "agent" || sql === "state") family = sql;
      const rows = sql.includes("pg_get_constraintdef")
        ? [{ kind: "constraint", relname: family, name: "pkey", definition: "PRIMARY KEY (id)" }]
        : [];
      return { rows };
    } };
    const options = { client, escapeIdentifier: JSON.stringify, schema: "qual_live" };
    const ddl = { metadata: "metadata", agents: ["agent"] };
    await expect(qualifyStoreCatalogs(ddl, options)).rejects.toThrow("state and agent DDL");
    const { agent, state } = await qualifyStoreCatalogs({ ...ddl, state: "state" }, options);
    expect(Object.keys(agent.expressions)).toEqual(["constraint:agent:pkey"]);
    expect(Object.keys(state.expressions)).toEqual(["constraint:state:pkey"]);
    expect(state.family).toBe("state");
    expect(agent).not.toHaveProperty("family");
  });

  it("reports unchanged definitions regardless of the recorded source", () => {
    const tables = { routines: { a: ["1"] }, triggers: {}, expressions: { "x:y:z": ["2"] } };
    expect(definitionsUnchanged({ sourceSha: sha("a"), ...tables }, tables)).toBe(true);
    expect(definitionsUnchanged({ sourceSha: sha("a"), ...tables }, { ...tables, routines: { a: ["3"] } })).toBe(false);
  });
});
