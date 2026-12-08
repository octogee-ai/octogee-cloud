import express from "express";
import { describe, expect, it, vi } from "vitest";
import type { AgentImportRecord, Stored } from "@octogee/core/platform-state";
import { dispatch } from "./in-process-http.js";
import { AGENT_IMPORT_REAP_BATCH, createAgentImportReaperRoutes } from "../routes/agent-import-reaper.js";

function record(overrides: Partial<AgentImportRecord> = {}): Stored<AgentImportRecord> {
  return {
    uid: "uid-jack",
    importId: "imp-1",
    kind: "import",
    slug: "jack",
    status: "complete",
    importCommit: "c".repeat(40),
    cleanupAt: 10,
    createdAt: 1,
    updatedAt: 2,
    record: {},
    revision: "r1",
    ...overrides,
  } as Stored<AgentImportRecord>;
}

function harness(expired: Stored<AgentImportRecord>[], opts: { useBlobsStore?: boolean } = {}) {
  const listExpired = vi.fn(async () => expired);
  const remove = vi.fn(async () => undefined);
  const deleteBlobs = vi.fn(async () => undefined);
  const deletePrefix = vi.fn(async () => undefined);
  const app = express();
  app.use("/reap", createAgentImportReaperRoutes({
    store: { jobs: { agentImports: { listExpired, delete: remove } } } as never,
    ...(opts.useBlobsStore ? { blobs: () => ({ deletePrefix }) } : { deleteBlobs }),
    requireBearer: (_req, _res, next) => next(),
    now: () => 1000,
  }));
  app.use(((error, _req, res, _next) => res.status(500).json({ error: error.message })) as express.ErrorRequestHandler);
  return { app, listExpired, remove, deleteBlobs, deletePrefix };
}

describe("agent import reaper", () => {
  it("deletes private staging and the record without touching committed imported blobs", async () => {
    const { app, listExpired, remove, deleteBlobs } = harness([record()]);

    const response = await dispatch(app, { method: "POST", path: "/reap" });

    expect(response.status).toBe(200);
    expect(response.body).toEqual({ cleaned: 1, more: false });
    expect(listExpired).toHaveBeenCalledWith(1000, AGENT_IMPORT_REAP_BATCH);
    expect(deleteBlobs.mock.calls).toEqual([["agent-imports/uid-jack/imp-1/"]]);
    expect(remove).toHaveBeenCalledWith("uid-jack", "imp-1");
  });

  it("defaults blob deletion to the configured blob store deletePrefix", async () => {
    const { app, deletePrefix, remove } = harness([record({ importId: "uncommitted", importCommit: null })], {
      useBlobsStore: true,
    });

    const response = await dispatch(app, { method: "POST", path: "/reap" });

    expect(response.status).toBe(200);
    expect(deletePrefix.mock.calls.flat()).toEqual([
      "agent-imports/uid-jack/uncommitted/",
      "customers/jack/agent-imports/uncommitted/",
    ]);
    expect(remove).toHaveBeenCalledWith("uid-jack", "uncommitted");
  });

  it("deletes user staging for an uncommitted or rolled back import", async () => {
    const { app, deleteBlobs } = harness([
      record({ importId: "uncommitted", importCommit: null }),
      record({ importId: "rolled", status: "rolled_back" }),
    ]);

    await dispatch(app, { method: "POST", path: "/reap" });

    expect(deleteBlobs.mock.calls.flat()).toEqual([
      "agent-imports/uid-jack/uncommitted/",
      "customers/jack/agent-imports/uncommitted/",
      "agent-imports/uid-jack/rolled/",
      "customers/jack/agent-imports/rolled/",
    ]);
  });

  it("expires authored export staging without deleting the same-named user prefix", async () => {
    const { app, deleteBlobs } = harness([record({ importId: "export-one", kind: "export", importCommit: null })]);

    await dispatch(app, { method: "POST", path: "/reap" });

    expect(deleteBlobs.mock.calls).toEqual([["agent-imports/uid-jack/export-one/"]]);
  });

  it("reports that more remain when a full batch was reaped", async () => {
    const batch = Array.from({ length: AGENT_IMPORT_REAP_BATCH }, (_, index) => record({ importId: `imp-${index}` }));
    const { app } = harness(batch);

    const response = await dispatch(app, { method: "POST", path: "/reap" });
    expect(response.body).toEqual({ cleaned: AGENT_IMPORT_REAP_BATCH, more: true });
  });

  it("fails loudly and deletes nothing for a record with an unsafe identity", async () => {
    const { app, remove, deleteBlobs } = harness([record({ importId: "../escape" })]);

    const response = await dispatch(app, { method: "POST", path: "/reap" });

    expect(response.status).toBe(500);
    expect((response.body as { error: string }).error).toMatch(/invalid expired agent import/);
    expect(deleteBlobs).not.toHaveBeenCalled();
    expect(remove).not.toHaveBeenCalled();
  });

  it("keeps the record when blob deletion fails so the next sweep retries", async () => {
    const { app, remove, deleteBlobs } = harness([record()]);
    deleteBlobs.mockRejectedValueOnce(new Error("storage down"));

    const response = await dispatch(app, { method: "POST", path: "/reap" });
    expect(response.status).toBe(500);
    expect(remove).not.toHaveBeenCalled();
  });
});
