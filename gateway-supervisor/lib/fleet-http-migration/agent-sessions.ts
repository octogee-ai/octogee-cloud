import { DatabaseSync } from "node:sqlite";
import { readPostgresAgentAnchor, queryAgentStore } from "@octogee/core/agent-postgres";
import * as fs from "node:fs/promises";
import * as path from "node:path";

export interface SessionsJson {
  sessions: AgentSessionEntry[];
}

export interface AgentSessionEntry {
  key?: string;
  sessionId?: string;
  status?: "running" | "done" | "failed" | "killed" | "timeout";
}

export async function readAgentSessions(
  stateDir: string,
  agentId: string,
): Promise<SessionsJson["sessions"]> {
  return readAgentSessionsAtPath(
    path.join(stateDir, "agents", agentId, "sessions", "sessions.json"),
  );
}

export async function readAgentSessionsAtPath(
  sessionsPath: string,
): Promise<SessionsJson["sessions"]> {
  const storePath = sessionsPath.endsWith(".sqlite")
    ? sessionsPath
    : path.join(path.dirname(path.dirname(sessionsPath)), "agent", "openclaw-agent.sqlite");
  try {
    await fs.stat(storePath);
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === "ENOENT") return [];
    throw err;
  }
  const anchor = readPostgresAgentAnchor(storePath);
  if (anchor) {
    return queryAgentStore<AgentSessionEntry & Record<string, unknown>>(anchor,
      'SELECT session_key AS key, current_session_id AS "sessionId", status FROM $schema.session_nodes');
  }
  const db = new DatabaseSync(storePath, { readOnly: true });
  try {
    return db.prepare("SELECT session_key AS key, current_session_id AS sessionId, status FROM session_nodes")
      .all() as AgentSessionEntry[];
  } finally {
    db.close();
  }
}
