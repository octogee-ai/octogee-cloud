import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { isDeepStrictEqual } from "node:util";
import { PORTABLE_AGENT_RUNTIME_FIELDS } from "@octogee/shared/types/agent-import";
import { agentIdBelongsToSlug } from "@octogee/shared/types/agent-models";
import { runOpenClaw, type OpenClawCommand } from "./openclaw-cli.js";

type Config = Record<string, unknown>;
type Field = readonly string[];

const AGENT_FIELDS = [
  ...PORTABLE_AGENT_RUNTIME_FIELDS.map((key) => [key]),
  ["name"], ["persona"], ["identity", "name"], ["identity", "emoji"],
] as const;

export type ConfigProjectionOmission = { path: string; reason: "target_rejected" };
export type ConfigValidator = (config: Config) => Promise<readonly string[]>;

function record(value: unknown): Config | undefined {
  return value !== null && typeof value === "object" && !Array.isArray(value) ? value as Config : undefined;
}

function read(object: unknown, field: Field): unknown {
  return field.reduce<unknown>((value, key) => {
    const container = record(value);
    return container && Object.hasOwn(container, key) ? container[key] : undefined;
  }, object);
}

function write(object: Config, field: Field, value: unknown): void {
  const key = field[0]!;
  if (field.length === 1) {
    if (value === undefined) delete object[key];
    else object[key] = structuredClone(value);
    return;
  }
  const child = record(object[key]) ?? {};
  write(child, field.slice(1), value);
  if (Object.keys(child).length > 0) object[key] = child;
  else delete object[key];
}

function agentPath(config: Config, id: string): Field | undefined {
  const entries = record(read(config, ["agents", "entries"]));
  if (entries && Object.hasOwn(entries, id) && record(entries[id])) return ["agents", "entries", id];
  const list = read(config, ["agents", "list"]);
  if (!Array.isArray(list)) return undefined;
  const matching = list.flatMap((entry, index) => record(entry)?.id === id ? [index] : []);
  if (matching.length > 1) throw new Error("Durable config contains duplicate agent identity");
  if (matching.length === 1) return ["agents", "list", String(matching[0])];
  return undefined;
}

function defaultsPaths(): Field[] {
  return PORTABLE_AGENT_RUNTIME_FIELDS.filter((key) => key !== "verboseDefault").map((key) => ["agents", "defaults", key]);
}

function aliases(path: Field): string {
  return path.reduce((result, key, index) => {
    if (/^\d+$/.test(key)) return `${result}[${key}]`;
    return index ? `${result}.${key}` : key;
  }, "");
}

function formatProjectionPath(path: Field): string {
  return path.join(".");
}

interface ProjectionField {
  path: Field;
  reportPath: string;
  value: unknown;
}

function fieldsToProject(desired: Config, baseline: Config, agentIds: readonly string[], includeDefaults: boolean): ProjectionField[] {
  const defaults = includeDefaults ? defaultsPaths().map((path) => ({
    path, reportPath: formatProjectionPath(path), value: read(desired, path),
  })) : [];
  const agents = agentIds.flatMap((id) => {
    if (!/^[a-z0-9][a-z0-9-]*$/.test(id)) throw new Error("Invalid target agent identity");
    const source = agentPath(desired, id);
    const target = agentPath(baseline, id);
    if (!target) throw new Error("Config baseline is missing a required agent");
    if (!source) return [];
    return AGENT_FIELDS.map((field) => ({
      path: [...target, ...field],
      reportPath: formatProjectionPath(["agents", "entries", id, ...field]),
      value: readRosterField(desired, source, field),
    }));
  });
  return [...defaults, ...agents].filter((field) => field.value !== undefined &&
    !isDeepStrictEqual(field.value, readRosterField(baseline, field.path, [])));
}

function readRosterField(config: Config, path: Field, field: Field): unknown {
  if (path[1] !== "list") return read(config, [...path, ...field]);
  const list = read(config, ["agents", "list"]) as unknown[];
  return read(list[Number(path[2])], [...path.slice(3), ...field]);
}

function writeRosterField(config: Config, path: Field, value: unknown): void {
  if (path[1] !== "list") return write(config, path, value);
  const list = read(config, ["agents", "list"]) as Config[];
  write(list[Number(path[2])]!, path.slice(3), value);
}

export async function projectDurableConfig(
  desired: Config,
  baseline: Config,
  agentIds: readonly string[],
  validate: ConfigValidator,
  includeDefaults = true,
): Promise<{ config: Config; skipped: ConfigProjectionOmission[] }> {
  if ((await validate(baseline)).length) throw new Error("Target native validation rejected the config baseline");
  let fields = fieldsToProject(desired, baseline, agentIds, includeDefaults);
  const skipped: ConfigProjectionOmission[] = [];
  while (fields.length) {
    const candidate = structuredClone(baseline);
    for (const field of fields) writeRosterField(candidate, field.path, field.value);
    const issues = await validate(candidate);
    if (!issues.length) return { config: candidate, skipped };
    const rejected = new Set(issues.map((issue) =>
      fields.find((field) => formatProjectionPath(field.path) === issue || aliases(field.path) === issue)));
    if (rejected.has(undefined)) throw new Error("Target native validation returned an unattributed config issue");
    fields = fields.filter((field) => {
      if (!rejected.has(field)) return true;
      skipped.push({ path: field.reportPath, reason: "target_rejected" });
      return false;
    });
  }
  return { config: structuredClone(baseline), skipped };
}

export function mergeProjectedConfigEdits(
  desired: Config,
  projected: Config,
  edited: Config,
  agentIds: readonly string[],
): Config {
  const result = structuredClone(desired);
  for (const field of defaultsPaths()) {
    const value = read(edited, field);
    if (!isDeepStrictEqual(value, read(projected, field))) write(result, field, value);
  }
  for (const id of agentIds) {
    const livePath = agentPath(edited, id);
    const previousPath = agentPath(projected, id);
    if (!livePath || !previousPath) continue;
    const desiredPath = agentPath(result, id);
    for (const field of AGENT_FIELDS) {
      const value = readRosterField(edited, livePath, field);
      if (isDeepStrictEqual(value, readRosterField(projected, previousPath, field))) continue;
      if (!desiredPath && value === undefined) continue;
      writeRosterField(result, [...(desiredPath ?? ["agents", "entries", id]), ...field], value);
    }
  }
  return result;
}

function privateConfigCandidate(openclawDir: string, config: Config) {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-durable-config-"));
  const cleanup = () => fs.rmSync(home, { recursive: true, force: true });
  try {
    const state = path.join(home, ".openclaw");
    fs.mkdirSync(state, { mode: 0o700 });
    for (const runtimeDir of ["extensions", "npm"]) {
      fs.symlinkSync(fs.realpathSync(path.join(openclawDir, runtimeDir)), path.join(state, runtimeDir), "dir");
    }
    const configPath = path.join(state, "openclaw.json");
    fs.writeFileSync(configPath, JSON.stringify(config), { mode: 0o600 });
    return { cleanup, configPath, env: {
      ...process.env,
      HOME: home,
      OPENCLAW_HOME: home,
      OPENCLAW_OFFLINE: "1",
      OPENCLAW_STATE_DIR: state,
      OPENCLAW_CONFIG_PATH: configPath,
    } };
  } catch (error) {
    cleanup();
    throw error;
  }
}

function nativeValidationIssues(code: number | null, stdout: string): string[] {
  let report: Config | undefined;
  try {
    report = record(JSON.parse(stdout));
  } catch {
    throw new Error("Target native config validation produced no structured report");
  }
  if (code === 0 && report?.valid === true) return [];
  if (code === 1 && report?.valid === false && Array.isArray(report.issues) && report.issues.length > 0) {
    const paths = report.issues.flatMap((issue: unknown) => {
      const value = record(issue);
      if (typeof value?.path !== "string" || !value.path) return [undefined];
      const unknownKeys = typeof value.message === "string" &&
        /^Unrecognized keys?: ("[A-Za-z][A-Za-z0-9]*"(?:, "[A-Za-z][A-Za-z0-9]*")*)$/.exec(value.message);
      if (!unknownKeys) return [value.path];
      return Array.from(unknownKeys[1]!.matchAll(/"([A-Za-z][A-Za-z0-9]*)"/g), (match) => {
        const key = match[1]!;
        return value.path === key || (value.path as string).endsWith(`.${key}`) ? value.path as string : `${value.path}.${key}`;
      });
    });
    if (paths.every((value): value is string => typeof value === "string")) return paths;
  }
  throw new Error("Target native config validation was inconclusive");
}

export async function validatePrivateConfigCandidate(
  openclawDir: string,
  config: Config,
  run: OpenClawCommand = runOpenClaw,
): Promise<string[]> {
  const { env, cleanup } = privateConfigCandidate(openclawDir, config);
  try {
    const response = await run(["config", "validate", "--json"], { env, timeoutMs: 30_000 });
    return nativeValidationIssues(response.code, response.stdout);
  } finally { cleanup(); }
}

export function assertPrivateRuntimeConfig(openclawDir: string, config: Config): void {
  const { env, cleanup } = privateConfigCandidate(openclawDir, config);
  try {
    const result = spawnSync("/usr/local/bin/openclaw", ["config", "validate", "--json"], {
      env, encoding: "utf8", timeout: 15_000, maxBuffer: 2 * 1024 * 1024, cwd: env.OPENCLAW_STATE_DIR,
    });
    if (result.error || nativeValidationIssues(result.status, result.stdout).length > 0) {
      throw new Error("Native rejected the edited runtime config");
    }
  } finally { cleanup(); }
}

export function projectedPreferencePatch(
  baseline: Config,
  projected: Config,
  agentIds: readonly string[],
  includeDefaults: boolean,
): object {
  const patch: Config = {};
  const fields = fieldsToProject(projected, baseline, agentIds, includeDefaults);
  for (const field of fields) {
    if (field.path[1] === "list") {
      write(patch, ["agents", "list"], read(projected, ["agents", "list"]));
    } else {
      write(patch, field.path, field.value);
    }
  }
  return patch;
}

export function preferencesSnapshot(config: Config, agentIds: readonly string[]): Config {
  const roster: Config = { agents: { entries: Object.fromEntries(agentIds.map((id) => [id, {}])) } };
  for (const field of fieldsToProject(config, roster, agentIds, true)) write(roster, field.path, field.value);
  return roster;
}

export async function materializePrivateConfigCandidate(
  openclawDir: string,
  baseline: Config,
  mount: { patch: object; replacePaths: string[] },
  run: OpenClawCommand = runOpenClaw,
): Promise<Config> {
  const { configPath, env, cleanup } = privateConfigCandidate(openclawDir, baseline);
  try {
    const args = ["config", "patch", "--stdin", "--allow-size-drop", ...mount.replacePaths.flatMap(path => ["--replace-path", path])];
    const result = await run(args, { env, stdin: JSON.stringify(mount.patch), timeoutMs: 30_000 });
    if (result.code !== 0) throw new Error("Target native could not materialize the managed config baseline");
    const materialized = record(JSON.parse(fs.readFileSync(configPath, "utf8")));
    if (!materialized) throw new Error("Target managed config baseline is incomplete");
    return materialized;
  } finally { cleanup(); }
}

export function preserveEffectiveAgentPreferences(current: unknown, managed: unknown, slug: string): unknown {
  const baseline = record(current);
  const agent = record(managed);
  if (!baseline || typeof agent?.id !== "string" || !agentIdBelongsToSlug(agent.id, slug)) return managed;
  const prior = agentPath(baseline, agent.id);
  if (!prior) return managed;
  const next = structuredClone(agent);
  for (const path of AGENT_FIELDS) write(next, path, readRosterField(baseline, prior, path));
  return next;
}
