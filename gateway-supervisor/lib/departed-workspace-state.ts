import * as fs from "node:fs/promises";
import * as path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { readPostgresAgentAnchor, writeAgentStore } from "@octogee/core/agent-postgres";
import { isValidUsername } from "@octogee/shared/types/identity";
import type { OpenClawCommand } from "./openclaw-cli.js";
import { localStateStorePath } from "./openclaw-state-store.js";

type Rows = Array<Record<string, unknown>>;
type StateQuery = (sql: string, values: readonly string[]) => Promise<Rows>;

export interface DepartedWorkspaceCleanupRpc {
  clearDepartedWorkspace?: (params: {
    workspacePath: string;
    slug: string;
  }) => Promise<{ cleared: string[] } | string[]>;
  request?: (method: string, params: Record<string, unknown>) => Promise<unknown>;
}

export interface ClearDepartedWorkspaceStateInput {
  root: string;
  slug: string;
  log: (message: string) => void;
  rpc?: DepartedWorkspaceCleanupRpc;
  runOpenClaw?: OpenClawCommand;
  env?: NodeJS.ProcessEnv;
}

const UNSUPPORTED_RPC_RE = /\b(?:METHOD_NOT_FOUND|unknown method|not implemented|unsupported)\b/iu;
const UNSUPPORTED_CLI_RE = /\b(?:unknown command|unrecognized command|not a valid command)\b/iu;

function withinWorkspace(root: string, candidate: unknown): candidate is string {
  if (typeof candidate !== "string") return false;
  const resolved = path.resolve(candidate);
  return resolved === root || resolved.startsWith(`${root}${path.sep}`);
}

async function assertWorkspaceRemoved(workspace: string): Promise<void> {
  try {
    await fs.lstat(workspace);
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return;
    throw error;
  }
  throw new Error(`departed workspace is still present: ${workspace}`);
}

function normalizeClearedPaths(workspace: string, payload: unknown): string[] {
  let raw: unknown;
  if (Array.isArray(payload)) {
    raw = payload;
  } else if (payload !== null && typeof payload === "object" && "cleared" in payload) {
    raw = (payload as { cleared: unknown }).cleared;
  }
  if (!Array.isArray(raw) || raw.some((item) => !withinWorkspace(workspace, item))) {
    throw new Error("departed workspace cleanup returned invalid paths");
  }
  return [...new Set((raw as string[]).map((item) => path.resolve(item)))].sort();
}

async function tryClearViaRpc(
  rpc: DepartedWorkspaceCleanupRpc,
  workspace: string,
  slug: string,
): Promise<string[] | null> {
  try {
    let payload: unknown;
    if (rpc.clearDepartedWorkspace) {
      payload = await rpc.clearDepartedWorkspace({ workspacePath: workspace, slug });
    } else if (rpc.request) {
      payload = await rpc.request("workspace.clearDepartedState", { workspacePath: workspace, slug });
    } else {
      return null;
    }
    return normalizeClearedPaths(workspace, payload);
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    const code = (error as { code?: unknown } | null)?.code;
    if (UNSUPPORTED_RPC_RE.test(message) || code === "METHOD_NOT_FOUND") {
      return null;
    }
    throw error;
  }
}

async function tryClearViaCli(
  runOpenClaw: OpenClawCommand,
  root: string,
  workspace: string,
  env?: NodeJS.ProcessEnv,
): Promise<string[] | null> {
  const result = await runOpenClaw(
    ["workspace", "clear-departed", "--path", workspace, "--json"],
    { env: { ...process.env, ...env, OPENCLAW_STATE_DIR: root } },
  );
  if (result.code !== 0) {
    const diagnostic = `${result.stderr ?? ""}\n${result.stdout}`;
    if (UNSUPPORTED_CLI_RE.test(diagnostic)) return null;
    throw new Error(`openclaw workspace clear-departed failed (code=${result.code})`);
  }
  const trimmed = result.stdout.trim();
  if (!trimmed) return [];
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    throw new Error("openclaw workspace clear-departed returned invalid JSON");
  }
  return normalizeClearedPaths(workspace, parsed);
}

async function deleteWorkspaceStateUnder(workspace: string, query: StateQuery): Promise<string[]> {
  const setup = (await query("SELECT workspace_key, workspace_path FROM $schema.workspace_setup_state", []))
    .filter(row => typeof row.workspace_key === "string" && withinWorkspace(workspace, row.workspace_path));
  const aliases = (await query("SELECT alias_key, alias_path, workspace_path FROM $schema.workspace_path_aliases", []))
    .filter(row => typeof row.alias_key === "string" && (withinWorkspace(workspace, row.alias_path) || withinWorkspace(workspace, row.workspace_path)));
  for (const row of aliases) await query("DELETE FROM $schema.workspace_path_aliases WHERE alias_key = $1", [row.alias_key as string]);
  for (const row of setup) {
    await query("DELETE FROM $schema.workspace_generated_bootstrap_hashes WHERE workspace_key = $1", [row.workspace_key as string]);
    await query("DELETE FROM $schema.workspace_setup_state WHERE workspace_key = $1", [row.workspace_key as string]);
  }
  return setup.map(row => path.resolve(row.workspace_path as string)).sort();
}

async function withSqliteState<T>(file: string, use: (query: StateQuery) => Promise<T>): Promise<T> {
  const database = new DatabaseSync(file);
  try {
    database.exec("PRAGMA busy_timeout = 5000");
    database.exec("BEGIN IMMEDIATE");
    try {
      const result = await use(async (sql, values) => {
        const statement = database.prepare(sql.replaceAll("$schema.", "").replace(/\$(\d+)/gu, "?$1"));
        if (/^\s*SELECT/iu.test(sql)) return statement.all(...values) as Rows;
        statement.run(...values);
        return [];
      });
      database.exec("COMMIT");
      return result;
    } catch (error) {
      database.exec("ROLLBACK");
      throw error;
    }
  } finally {
    database.close();
  }
}

async function stateStoreExists(file: string): Promise<boolean> {
  try {
    await fs.lstat(file);
    return true;
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return false;
    throw error;
  }
}

async function clearDepartedWorkspaceStateOffline(root: string, workspace: string): Promise<string[]> {
  const stateFile = localStateStorePath(root);
  if (!(await stateStoreExists(stateFile))) return [];
  const anchor = readPostgresAgentAnchor(stateFile);
  return anchor
    ? writeAgentStore(anchor, (client, schema) => deleteWorkspaceStateUnder(workspace, async (sql, values) =>
      (await client.query(sql.replaceAll("$schema", schema), [...values])).rows))
    : withSqliteState(stateFile, query => deleteWorkspaceStateUnder(workspace, query));
}

export async function clearDepartedWorkspaceState(input: ClearDepartedWorkspaceStateInput): Promise<string[]> {
  if (!isValidUsername(input.slug)) throw new Error("Invalid user slug");
  const workspace = path.resolve(input.root, "customers", input.slug);
  await assertWorkspaceRemoved(workspace);

  let cleared: string[] | null = null;
  if (input.rpc) {
    cleared = await tryClearViaRpc(input.rpc, workspace, input.slug);
  }
  if (cleared === null && input.runOpenClaw) {
    cleared = await tryClearViaCli(input.runOpenClaw, input.root, workspace, input.env);
  }
  if (cleared === null) {
    cleared = await clearDepartedWorkspaceStateOffline(input.root, workspace);
  }

  if (cleared.length > 0) {
    input.log(`[remove:${input.slug}] cleared ${cleared.length} departed workspace attestation(s): ${cleared.join(", ")}`);
  }
  return cleared;
}
