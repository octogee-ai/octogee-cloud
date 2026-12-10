import type { ClientBase } from "pg";
import { expect, it, vi } from "vitest";
import { transferAgentTranscripts } from "./agent-transcripts.js";

const source = { agentId: "octogee-alice-coach", storeId: "one", schema: "original" };
const target = { ...source, storeId: "two", schema: "fresh" };

function fixture() {
  const query = vi.fn();
  const client = { query, escapeIdentifier: (name: string) => '"' + name + '"' } as unknown as ClientBase;
  return { query, client };
}

it("rejects peer agents and source reuse before touching the database", async () => {
  const { query, client } = fixture();
  for (const mismatch of [{ agentId: "octogee-bob-coach" }, { schema: source.schema }, { storeId: source.storeId }]) {
    await expect(transferAgentTranscripts(client, source, { ...target, ...mismatch })).rejects.toThrow("distinct stores");
  }
  expect(query).not.toHaveBeenCalled();
});

it("rejects a changed database owner or identity before inspecting history", async () => {
  const { query, client } = fixture();
  query.mockResolvedValueOnce({ rowCount: 1 }).mockResolvedValueOnce({ rowCount: 0 });
  await expect(transferAgentTranscripts(client, source, target)).rejects.toThrow("identity");
  expect(query).toHaveBeenCalledTimes(2);
});

it("checks USAGE privilege on source while still requiring ownership of target", async () => {
  const { query, client } = fixture();
  query.mockResolvedValueOnce({ rowCount: 1 }).mockResolvedValueOnce({ rowCount: 0 });
  await expect(transferAgentTranscripts(client, source, target)).rejects.toThrow("identity");
  expect(query).toHaveBeenCalledTimes(2);
  expect(query.mock.calls[0]?.[0]).toContain("has_schema_privilege(current_user, n.nspname, 'USAGE')");
  expect(query.mock.calls[0]?.[0]).not.toContain("n.nspowner = current_user::regrole");
  expect(query.mock.calls[1]?.[0]).toContain("n.nspowner = current_user::regrole");
});

it("checks retained session windows for foreign keys before any insert", async () => {
  const { query, client } = fixture();
  query.mockResolvedValueOnce({ rowCount: 1 }).mockResolvedValueOnce({ rowCount: 1 })
    .mockResolvedValueOnce({ rows: [] }).mockResolvedValueOnce({ rowCount: 1 });
  await expect(transferAgentTranscripts(client, source, target)).rejects.toThrow("foreign sessions");
  expect(query).toHaveBeenLastCalledWith(expect.stringContaining('"original".session_windows'), [source.agentId]);
  expect(query).toHaveBeenCalledTimes(4);
});
