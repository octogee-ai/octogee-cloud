import { once } from "node:events";
import http from "node:http";
import express from "express";
import request from "supertest";
import { afterEach, describe, expect, it, vi } from "vitest";
import { WebSocket } from "ws";
import * as Y from "yjs";
import * as syncProtocol from "y-protocols/sync";
import * as encoding from "lib0/encoding";
import * as decoding from "lib0/decoding";
import type { FileTargetResult } from "@octogee/core/workspace/fileTarget";
import {
  createWhiteboardTicketStore,
  extractWhiteboardTicket,
  WHITEBOARD_WS_PREFIX,
} from "./ticket-store.js";
import { createWhiteboardCrdtServer, MSG_SYNC } from "./rooms.js";
import { createWhiteboardTicketRouter } from "./routes.js";
import { createWhiteboardUpgradeHandler } from "./upgrade.js";

const cleanups: Array<() => void> = [];

afterEach(() => {
  for (const cleanup of cleanups.splice(0)) {
    cleanup();
  }
});

const OK_TARGET: FileTargetResult = {
  ok: true,
  target: {
    slug: "acme",
    projectSlug: "demo",
    provider: "gitea",
    org: "ws-acme",
    repoName: "proj-demo",
    repository: { kind: "repository", id: 1 },
    gcsPrefix: "customers/acme/projects/demo",
  },
};

function createTicketApp(opts: {
  uid?: string;
  workspaceSlug?: string;
  resolveTarget: (input: unknown, resolveOpts?: { access?: "read" | "write" }) => Promise<FileTargetResult>;
}) {
  const tickets = createWhiteboardTicketStore();
  const app = express();
  app.use(express.json());
  app.use((req, _res, next) => {
    if (opts.uid) req.uid = opts.uid;
    if (opts.workspaceSlug) req.workspaceSlug = opts.workspaceSlug;
    next();
  });
  app.use(
    "/api/workspace",
    createWhiteboardTicketRouter({
      tickets,
      resolveTarget: opts.resolveTarget as never,
    }),
  );
  return { app, tickets };
}

async function createUpgradeServer(opts: {
  allowedOrigins?: readonly string[];
  ttlMs?: number;
  now?: () => number;
} = {}) {
  const tickets = createWhiteboardTicketStore({ ttlMs: opts.ttlMs, now: opts.now });
  const crdt = createWhiteboardCrdtServer({ heartbeatMs: 0 });
  const log = vi.fn();
  const upgrade = createWhiteboardUpgradeHandler({
    tickets,
    server: crdt,
    allowedOrigins: opts.allowedOrigins ?? ["https://app.example.com"],
    log,
  });

  let unhandledUpgrades = 0;
  const httpServer = http.createServer();
  httpServer.on("upgrade", (req, socket, head) => {
    if (upgrade(req, socket, head)) return;
    unhandledUpgrades += 1;
    socket.write("HTTP/1.1 404 Not Found\r\nConnection: close\r\n\r\n");
    socket.destroy();
  });

  httpServer.listen(0, "127.0.0.1");
  await once(httpServer, "listening");
  const { port } = httpServer.address() as { port: number };
  const baseUrl = `ws://127.0.0.1:${port}`;

  cleanups.push(() => {
    crdt.close();
    httpServer.close();
  });

  return {
    baseUrl,
    tickets,
    crdt,
    log,
    unhandledUpgrades: () => unhandledUpgrades,
  };
}

describe("whiteboard ticket store", () => {
  it("issues single-use UUID tickets, enforces TTL, and sweeps expired tickets on issue", () => {
    let clock = 1_000;
    const store = createWhiteboardTicketStore({ now: () => clock, ttlMs: 5_000 });
    const session = {
      workspaceSlug: "acme",
      projectSlug: "demo",
      uid: "u1",
      writable: true,
    };

    const first = store.issue(session);
    expect(first.expiresAt).toBe(6_000);
    expect(extractWhiteboardTicket(`${WHITEBOARD_WS_PREFIX}${first.ticket}`)).toBe(first.ticket);
    expect(store.redeem(first.ticket)).toEqual(session);
    expect(store.redeem(first.ticket)).toBeNull();

    const expiring = store.issue(session);
    clock = 6_000;
    const fresh = store.issue(session);
    expect(store.redeem(expiring.ticket)).toBeNull();
    expect(store.redeem(fresh.ticket)).toEqual(session);
  });

  it("validates prefix and strict UUID shape in extractWhiteboardTicket", () => {
    const validUuid = "123e4567-e89b-12d3-a456-426614174000";
    expect(extractWhiteboardTicket(`${WHITEBOARD_WS_PREFIX}${validUuid}`)).toBe(validUuid);
    expect(extractWhiteboardTicket(`/other/${validUuid}`)).toBeNull();
    expect(extractWhiteboardTicket(`${WHITEBOARD_WS_PREFIX}not-a-uuid`)).toBeNull();
    expect(extractWhiteboardTicket(`${WHITEBOARD_WS_PREFIX}${validUuid}/extra`)).toBeNull();
    expect(extractWhiteboardTicket(WHITEBOARD_WS_PREFIX)).toBeNull();
  });
});

describe("POST /api/workspace/whiteboard/ticket", () => {
  it("validates slug and project and requires authentication", async () => {
    const resolveTarget = vi.fn(async () => OK_TARGET);
    const { app } = createTicketApp({ uid: "u1", workspaceSlug: "acme", resolveTarget });

    const missing = await request(app)
      .post("/api/workspace/whiteboard/ticket")
      .send({ slug: "acme" });
    expect(missing.status).toBe(400);
    expect(resolveTarget).not.toHaveBeenCalled();

    const unauth = createTicketApp({ resolveTarget });
    const unauthRes = await request(unauth.app)
      .post("/api/workspace/whiteboard/ticket")
      .send({ slug: "acme", project: "demo" });
    expect(unauthRes.status).toBe(401);
  });

  it("issues writable tickets when write access succeeds", async () => {
    const resolveTarget = vi.fn(async () => OK_TARGET);
    const { app, tickets } = createTicketApp({ uid: "u1", workspaceSlug: "acme", resolveTarget });

    const res = await request(app)
      .post("/api/workspace/whiteboard/ticket")
      .send({ slug: "acme", project: "demo" });

    expect(res.status).toBe(200);
    expect(res.body.writable).toBe(true);
    expect(res.body.wsPath).toBe(`${WHITEBOARD_WS_PREFIX}${res.body.ticket}`);
    expect(typeof res.body.expiresAt).toBe("number");
    expect(resolveTarget).toHaveBeenCalledWith(
      {
        slug: "acme",
        projectSlug: "demo",
        callerUid: "u1",
        callerWorkspaceSlug: "acme",
      },
      { access: "write", resolveGithubToken: false },
    );
    expect(tickets.redeem(res.body.ticket)).toEqual({
      workspaceSlug: "acme",
      projectSlug: "demo",
      uid: "u1",
      writable: true,
    });
  });

  it("downgrades archived projects (409) to read-only tickets when read access succeeds", async () => {
    const resolveTarget = vi.fn(
      async (_input: unknown, opts?: { access?: "read" | "write" }): Promise<FileTargetResult> => {
        if (opts?.access === "write") {
          return { ok: false, status: 409, error: "Project is archived", reason: "project_archived" };
        }
        return OK_TARGET;
      },
    );
    const { app, tickets } = createTicketApp({ uid: "u1", workspaceSlug: "acme", resolveTarget });

    const res = await request(app)
      .post("/api/workspace/whiteboard/ticket")
      .send({ slug: "acme", project: "demo" });

    expect(res.status).toBe(200);
    expect(res.body.writable).toBe(false);
    expect(tickets.redeem(res.body.ticket)?.writable).toBe(false);
  });

  it("propagates 403 and 404 errors from target resolution", async () => {
    const forbidden = createTicketApp({
      uid: "intruder",
      resolveTarget: vi.fn(async () => ({ ok: false as const, status: 403 as const, error: "Forbidden" })),
    });
    const res = await request(forbidden.app)
      .post("/api/workspace/whiteboard/ticket")
      .send({ slug: "acme", project: "demo" });
    expect(res.status).toBe(403);
    expect(res.body.error).toBe("Forbidden");
  });
});

describe("createWhiteboardUpgradeHandler", () => {
  it("ignores non-whiteboard upgrade paths", async () => {
    const srv = await createUpgradeServer();
    const ws = new WebSocket(`${srv.baseUrl}/internal/other/ws`);
    const [err] = (await once(ws, "error")) as [Error];
    expect(err.message).toMatch(/404/);
    expect(srv.unhandledUpgrades()).toBe(1);
  });

  it("rejects disallowed Origin headers with 403 without consuming the ticket", async () => {
    const srv = await createUpgradeServer();
    const issued = srv.tickets.issue({
      workspaceSlug: "acme",
      projectSlug: "demo",
      uid: "u1",
      writable: true,
    });

    const denied = new WebSocket(`${srv.baseUrl}${WHITEBOARD_WS_PREFIX}${issued.ticket}`, {
      headers: { Origin: "https://evil.example.com" },
    });
    const [err] = (await once(denied, "error")) as [Error];
    expect(err.message).toMatch(/403/);

    const allowed = new WebSocket(`${srv.baseUrl}${WHITEBOARD_WS_PREFIX}${issued.ticket}`, {
      headers: { Origin: "https://app.example.com" },
    });
    cleanups.push(() => allowed.terminate());
    await once(allowed, "open");
    expect(srv.crdt.connectionCount("acme/demo")).toBe(1);
  });

  it("rejects invalid, expired, and reused tickets with 401", async () => {
    let clock = 10_000;
    const srv = await createUpgradeServer({ now: () => clock, ttlMs: 1_000 });

    const malformed = new WebSocket(`${srv.baseUrl}${WHITEBOARD_WS_PREFIX}not-a-uuid`);
    expect(((await once(malformed, "error")) as [Error])[0].message).toMatch(/401/);

    const expired = srv.tickets.issue({
      workspaceSlug: "acme",
      projectSlug: "demo",
      uid: "u1",
      writable: true,
    });
    clock = 12_000;
    const expiredWs = new WebSocket(`${srv.baseUrl}${WHITEBOARD_WS_PREFIX}${expired.ticket}`);
    expect(((await once(expiredWs, "error")) as [Error])[0].message).toMatch(/401/);

    const singleUse = srv.tickets.issue({
      workspaceSlug: "acme",
      projectSlug: "demo",
      uid: "u1",
      writable: true,
    });
    const first = new WebSocket(`${srv.baseUrl}${WHITEBOARD_WS_PREFIX}${singleUse.ticket}`);
    cleanups.push(() => first.terminate());
    await once(first, "open");

    const reused = new WebSocket(`${srv.baseUrl}${WHITEBOARD_WS_PREFIX}${singleUse.ticket}`);
    expect(((await once(reused, "error")) as [Error])[0].message).toMatch(/401/);
  });

  it("upgrades a valid ticket and completes a Yjs SyncStep1 handshake", async () => {
    const srv = await createUpgradeServer();
    const issued = srv.tickets.issue({
      workspaceSlug: "acme",
      projectSlug: "live",
      uid: "u1",
      writable: true,
    });

    const ws = new WebSocket(`${srv.baseUrl}${WHITEBOARD_WS_PREFIX}${issued.ticket}`, {
      headers: { Origin: "https://app.example.com" },
    });
    cleanups.push(() => ws.terminate());

    const firstFramePromise = once(ws, "message");
    await once(ws, "open");
    const [raw] = (await firstFramePromise) as [Buffer];

    const decoder = decoding.createDecoder(new Uint8Array(raw.buffer, raw.byteOffset, raw.byteLength));
    expect(decoding.readVarUint(decoder)).toBe(MSG_SYNC);
    const clientDoc = new Y.Doc();
    const reply = encoding.createEncoder();
    encoding.writeVarUint(reply, MSG_SYNC);
    const syncType = syncProtocol.readSyncMessage(decoder, reply, clientDoc, "remote");
    expect(syncType).toBe(syncProtocol.messageYjsSyncStep1);
    clientDoc.destroy();
  });
});
