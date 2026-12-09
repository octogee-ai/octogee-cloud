import { createHash } from "node:crypto";
import * as fs from "node:fs/promises";
import * as os from "node:os";
import * as path from "node:path";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { checkpointColdTranscripts, publishTranscriptArchives } from "../lib/transcript-checkpoint.js";

const { query, read, anchor } = vi.hoisted(() => ({
  query: vi.fn(), read: vi.fn(),
  anchor: { agentId: "octogee-alice-coach", storeId: "source", schema: "alice" },
}));
vi.mock("@octogee/core/agent-postgres", () => ({
  queryAgentStore: read,
  writeAgentStore: (_anchor: unknown, work: (db: unknown, schema: string) => Promise<void>) => work({ query }, "alice"),
}));
vi.mock("../lib/agent-anchor-record.js", () => ({
  readLocalAgentAnchors: async () => [anchor], verifyAgentAnchorInPostgres: async () => undefined,
}));

const bytes = Buffer.from("test transcript");
const hash = createHash("sha256").update(bytes).digest("hex");
const archive = { archive_sha256: hash, archive_name: "test.jsonl.reset.2026-01-01" };
const cold = { ...archive, session_id: "test", archive_bytes: String(bytes.length), archive_name: hash + ".jsonl.zst" };
let root: string;
let dir: string;

beforeEach(async () => {
  root = await fs.mkdtemp(path.join(os.tmpdir(), "transcript-test-"));
  dir = path.join(root, "agents", anchor.agentId, "sessions");
  await fs.mkdir(path.join(dir, "cold"), { recursive: true });
  const config = path.join(root, "config.json");
  await fs.writeFile(config, JSON.stringify({ agents: { entries: { [anchor.agentId]: {} } } }));
  vi.stubEnv("OPENCLAW_CONFIG_PATH", config);
  read.mockReset();
  query.mockReset();
});

afterEach(async () => {
  vi.unstubAllEnvs();
  await fs.rm(root, { recursive: true, force: true });
});

it("embeds a verified cold file and leaves the source readable", async () => {
  const file = path.join(dir, "cold", cold.archive_name);
  await fs.writeFile(file, bytes);
  query.mockResolvedValueOnce({ rows: [cold] }).mockResolvedValueOnce({ rows: [] });
  await checkpointColdTranscripts(root, "alice", "shared-durable-rebuild");
  expect(query).toHaveBeenLastCalledWith(expect.stringContaining("storage = 'sqlite'"), [bytes, cold.session_id]);
  expect(await fs.readFile(file)).toEqual(bytes);
});

it("rejects a changed cold file size before embedding any bytes", async () => {
  await fs.writeFile(path.join(dir, "cold", cold.archive_name), "short");
  query.mockResolvedValueOnce({ rows: [cold] }).mockResolvedValueOnce({ rows: [] });
  await expect(checkpointColdTranscripts(root, "alice", "shared-durable-rebuild")).rejects.toThrow("size");
  expect(query).toHaveBeenCalledTimes(2);
});

it("refuses a corrupt cold chunk before replacing any file reference", async () => {
  await fs.writeFile(path.join(dir, "cold", cold.archive_name), Buffer.alloc(bytes.length));
  query.mockResolvedValueOnce({ rows: [cold] }).mockResolvedValueOnce({ rows: [{ ...cold, chunk_index: 0 }] });
  await expect(checkpointColdTranscripts(root, "alice", "builder-durable-rebuild")).rejects.toThrow("checksum");
  expect(query).toHaveBeenCalledTimes(2);
});

it("rejects unsafe paths and incorrect checksums before publishing archives", async () => {
  read.mockResolvedValueOnce([{ ...archive, archive_name: "../" + archive.archive_name }]);
  await expect(publishTranscriptArchives(root, anchor)).rejects.toThrow("name");
  read.mockResolvedValueOnce([archive]).mockResolvedValueOnce([{ archive_blob: Buffer.alloc(0) }]);
  await expect(publishTranscriptArchives(root, anchor)).rejects.toThrow("checksum");
  await fs.symlink(path.join(root, "config.json"), path.join(dir, archive.archive_name));
  read.mockResolvedValueOnce([archive]);
  await expect(publishTranscriptArchives(root, anchor)).rejects.toThrow("symlink");
});

it("accepts an identical retry and refuses to overwrite a conflicting archive", async () => {
  const file = path.join(dir, archive.archive_name);
  read.mockImplementation(async (_anchor, sql: string) => sql.includes("archive_blob") ? [{ archive_blob: bytes }] : [archive]);
  await publishTranscriptArchives(root, anchor);
  await publishTranscriptArchives(root, anchor);
  expect(await fs.readFile(file)).toEqual(bytes);
  await fs.writeFile(file, "other");
  await expect(publishTranscriptArchives(root, anchor)).rejects.toThrow("differs");
  expect(await fs.readFile(file, "utf8")).toBe("other");
});
