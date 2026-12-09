import { execFile, spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { once } from "node:events";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { promisify } from "node:util";
import pg from "pg";
import { expect, it, vi } from "vitest";

const binary = process.env.OCTOGEE_TEST_OPENCLAW_BIN;
const dsn = process.env.OCTOGEE_TEST_POSTGRES_DSN;
const agents = ["octogee-fixture-coach", "octogee-fixture-proj-cart-coach", "octogee-fixture-proj-billing-coach"];
const templateUrl = new URL("../../gateway/openclaw.isolated.template.json", import.meta.url);

async function freePort() {
  const listener = createServer();
  listener.listen(0, "127.0.0.1");
  await once(listener, "listening");
  const address = listener.address();
  await new Promise<void>((resolve, reject) => listener.close(error => error ? reject(error) : resolve()));
  if (!address || typeof address === "string") throw new Error("Expected a TCP port");
  return address.port;
}

it.skipIf(!binary || !dsn)("recalls only the calling Builder agent's earlier conversation and note after restart", async () => {
  const template = JSON.parse(await readFile(templateUrl, "utf8"));
  const port = await freePort();
  const token = randomUUID();
  const prefix = "recall" + randomUUID().slice(0, 8);
  const home = await mkdtemp(path.join(tmpdir(), "builder-memory-"));
  const configPath = path.join(home, "openclaw.json");
  const env = {
    ...process.env, HOME: home, OPENCLAW_HOME: home, OPENCLAW_STATE_DIR: home,
    OPENCLAW_CONFIG_PATH: configPath, OPENCLAW_AGENT_STORE_DSN: dsn,
    OPENCLAW_OFFLINE: "1", OPENCLAW_NO_RESPAWN: "1", OPENCLAW_GATEWAY_TOKEN: token,
  };
  const cli = (...args: string[]) => promisify(execFile)(binary!, args, { env, timeout: 120_000 });
  const workspace = (id: string) => path.join(home, "workspaces", id);
  const config = {
    database: { ...template.database, postgres: { ...template.database.postgres, schemaPrefix: prefix } },
    agents: {
      ownership: "explicit", defaults: { systemAgent: { agentId: agents[0] } },
      entries: Object.fromEntries(agents.map(id => [id, { workspace: workspace(id) }])),
    },
    session: template.session, tools: { profile: template.tools.profile, sessions: template.tools.sessions,
      alsoAllow: template.tools.alsoAllow.filter((tool: string) => tool.startsWith("memory_")) },
    memory: { search: { ...template.memory.search, provider: "none" } },
    gateway: { mode: "local", bind: "loopback", port, auth: { mode: "token", token } },
    plugins: { allow: ["memory-core"], entries: { "memory-core": { config: { dreaming: { enabled: false } } } } },
  };
  const origin = `http://127.0.0.1:${port}`;
  async function invoke(agentId: string, tool: string, args: Record<string, string>) {
    const response = await fetch(origin + "/tools/invoke", {
      method: "POST", headers: { authorization: `Bearer ${token}`, "content-type": "application/json" },
      body: JSON.stringify({ tool, sessionKey: `agent:${agentId}:main`, args }),
      signal: AbortSignal.timeout(60_000),
    });
    const body = await response.json();
    expect(response.ok, JSON.stringify(body)).toBe(true);
    return body.result.details;
  }
  async function withGateway(work: () => Promise<void>) {
    const child = spawn(binary!, ["gateway", "run"], { env, stdio: ["ignore", "ignore", "pipe"] });
    let stderr = "";
    child.stderr.on("data", data => { stderr = (stderr + String(data)).slice(-4000); });
    const closed = once(child, "close");
    try {
      await vi.waitFor(async () => {
        expect(child.exitCode, stderr).toBeNull();
        expect((await fetch(origin + "/readyz", { signal: AbortSignal.timeout(2000) })).ok).toBe(true);
      }, { timeout: 90_000, interval: 500 });
      await work();
    } finally {
      child.kill("SIGTERM");
      const force = setTimeout(() => child.kill("SIGKILL"), 15_000);
      try { await closed; } finally { clearTimeout(force); }
    }
  }
  const client = new pg.Client({ connectionString: dsn });
  await client.connect();
  try {
    await writeFile(configPath, JSON.stringify(config), { mode: 0o600 });
    for (const id of agents) {
      await mkdir(workspace(id), { recursive: true });
      await writeFile(path.join(workspace(id), "MEMORY.md"), `Builddecision owned by ${id}.`);
    }
    await withGateway(async () => {
      for (const agentId of agents) {
        const key = `agent:${agentId}:mattermost:channel:earlier`;
        await cli("gateway", "call", "sessions.create", "--params", JSON.stringify({ key, agentId }));
        await cli("gateway", "call", "chat.inject", "--params", JSON.stringify({
          sessionKey: key, agentId, message: `Testreceipt owned by ${agentId}.`,
        }));
      }
    });
    for (const id of agents) await cli("memory", "index", "--agent", id, "--force");
    await withGateway(async () => {
      for (const agentId of agents) {
        for (const [corpus, query] of [["memory", "Builddecision"], ["sessions", "Testreceipt"]]) {
          const result = await invoke(agentId, "memory_search", { corpus, query });
          const snippets = result.results.map((hit: { snippet: string }) => hit.snippet).join("\n");
          expect(snippets).toContain(`owned by ${agentId}.`);
          for (const peer of agents.filter(id => id !== agentId)) expect(snippets).not.toContain(`owned by ${peer}.`);
        }
        for (const owner of agents) {
          const history = await invoke(agentId, "sessions_history", { sessionKey: `agent:${owner}:mattermost:channel:earlier` });
          if (owner === agentId) expect(JSON.stringify(history.messages)).toContain(`owned by ${agentId}.`);
          else expect(history.status).toBe("forbidden");
        }
      }
    });
  } finally {
    try {
      const schemas = await client.query<{ nspname: string }>(
        "SELECT nspname FROM pg_namespace WHERE left(nspname, length($1) + 1) = $1 || '_'", [prefix]);
      for (const { nspname } of schemas.rows) {
        // eslint-disable-next-line sonarjs/sql-queries -- pg quotes the catalog identifier selected by this fixture's random prefix.
        await client.query(`DROP SCHEMA ${client.escapeIdentifier(nspname)} CASCADE`);
      }
    } finally {
      await client.end();
      await rm(home, { recursive: true, force: true });
    }
  }
}, 360_000);
