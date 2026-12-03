import { once } from "node:events";
import http from "node:http";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as Y from "yjs";
import * as syncProtocol from "y-protocols/sync";
import * as awarenessProtocol from "y-protocols/awareness";
import * as encoding from "lib0/encoding";
import * as decoding from "lib0/decoding";
import { WebSocket, WebSocketServer, type RawData } from "ws";
import {
  createWhiteboardCrdtServer,
  MSG_AWARENESS,
  MSG_SYNC,
  type WhiteboardCrdtServer,
  type WhiteboardCrdtServerOpts,
} from "./rooms.js";
import type { WhiteboardWsSession } from "./ticket-store.js";

const cleanups: Array<() => void> = [];

afterEach(() => {
  for (const cleanup of cleanups.splice(0)) {
    cleanup();
  }
});

interface ClientPeer {
  ws: WebSocket;
  doc: Y.Doc;
  awareness: awarenessProtocol.Awareness;
  waitFor(predicate: () => boolean, timeoutMs?: number): Promise<void>;
  close(): Promise<void>;
}

function rawToUint8Array(data: RawData): Uint8Array {
  if (Buffer.isBuffer(data)) {
    return new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
  }
  if (data instanceof ArrayBuffer) {
    return new Uint8Array(data);
  }
  return new Uint8Array(Buffer.concat(data));
}

async function createTestHarness(opts: WhiteboardCrdtServerOpts = {}) {
  const log = vi.fn();
  const crdt = createWhiteboardCrdtServer({ heartbeatMs: 0, ...opts, log });
  const httpServer = http.createServer();
  const wss = new WebSocketServer({ noServer: true });
  const sessionsByPath = new Map<string, WhiteboardWsSession>();

  httpServer.on("upgrade", (req, socket, head) => {
    const pathname = new URL(req.url ?? "/", "http://127.0.0.1").pathname;
    const session = sessionsByPath.get(pathname);
    if (!session) {
      socket.destroy();
      return;
    }
    wss.handleUpgrade(req, socket, head, (ws) => {
      crdt.attachSocket(ws, session);
    });
  });

  httpServer.listen(0, "127.0.0.1");
  await once(httpServer, "listening");
  const { port } = httpServer.address() as { port: number };
  const baseUrl = `ws://127.0.0.1:${port}`;

  cleanups.push(() => {
    crdt.close();
    wss.close();
    httpServer.close();
  });

  let nextId = 0;

  function openSocket(
    session: WhiteboardWsSession,
    wsOpts?: { autoPong?: boolean },
  ): WebSocket {
    const path = `/session-${++nextId}`;
    sessionsByPath.set(path, session);
    const ws = new WebSocket(`${baseUrl}${path}`, wsOpts);
    cleanups.push(() => ws.terminate());
    return ws;
  }

  async function connectRaw(
    session: WhiteboardWsSession,
    wsOpts?: { autoPong?: boolean },
  ): Promise<WebSocket> {
    const ws = openSocket(session, wsOpts);
    await once(ws, "open");
    return ws;
  }

  async function connectPeer(session: WhiteboardWsSession): Promise<ClientPeer> {
    const doc = new Y.Doc();
    const awareness = new awarenessProtocol.Awareness(doc);
    const checkInterval = awareness._checkInterval as { unref?: () => void } | undefined;
    checkInterval?.unref?.();
    const waiters = new Set<() => void>();
    const notify = () => {
      for (const wake of waiters) wake();
    };

    const ws = openSocket(session);

    ws.on("message", (raw) => {
      const decoder = decoding.createDecoder(rawToUint8Array(raw));
      const msgType = decoding.readVarUint(decoder);
      if (msgType === MSG_SYNC) {
        const encoder = encoding.createEncoder();
        encoding.writeVarUint(encoder, MSG_SYNC);
        syncProtocol.readSyncMessage(decoder, encoder, doc, "remote");
        if (encoding.length(encoder) > 1 && ws.readyState === WebSocket.OPEN) {
          ws.send(encoding.toUint8Array(encoder), { binary: true });
        }
      } else if (msgType === MSG_AWARENESS) {
        awarenessProtocol.applyAwarenessUpdate(
          awareness,
          decoding.readVarUint8Array(decoder),
          "remote",
        );
      }
      notify();
    });

    await once(ws, "open");

    doc.on("update", (update: Uint8Array, origin: unknown) => {
      if (origin === "remote" || ws.readyState !== WebSocket.OPEN) return;
      const encoder = encoding.createEncoder();
      encoding.writeVarUint(encoder, MSG_SYNC);
      syncProtocol.writeUpdate(encoder, update);
      ws.send(encoding.toUint8Array(encoder), { binary: true });
    });

    awareness.on(
      "update",
      (changes: { added: number[]; updated: number[]; removed: number[] }, origin: unknown) => {
        if (origin === "remote" || ws.readyState !== WebSocket.OPEN) return;
        const changed = [...changes.added, ...changes.updated, ...changes.removed];
        if (changed.length === 0) return;
        const encoder = encoding.createEncoder();
        encoding.writeVarUint(encoder, MSG_AWARENESS);
        encoding.writeVarUint8Array(
          encoder,
          awarenessProtocol.encodeAwarenessUpdate(awareness, changed),
        );
        ws.send(encoding.toUint8Array(encoder), { binary: true });
      },
    );

    const step1 = encoding.createEncoder();
    encoding.writeVarUint(step1, MSG_SYNC);
    syncProtocol.writeSyncStep1(step1, doc);
    ws.send(encoding.toUint8Array(step1), { binary: true });

    cleanups.push(() => {
      awareness.destroy();
      doc.destroy();
    });

    return {
      ws,
      doc,
      awareness,
      waitFor(predicate, timeoutMs = 2000) {
        if (predicate()) return Promise.resolve();
        return new Promise<void>((resolve, reject) => {
          const timer = setTimeout(() => {
            waiters.delete(check);
            reject(new Error("Timed out waiting for CRDT condition"));
          }, timeoutMs);
          const check = () => {
            if (!predicate()) return;
            clearTimeout(timer);
            waiters.delete(check);
            resolve();
          };
          waiters.add(check);
        });
      },
      async close() {
        if (ws.readyState === WebSocket.CLOSED) return;
        const closed = once(ws, "close");
        ws.close();
        await closed;
      },
    };
  }

  return { crdt, log, connectRaw, connectPeer };
}

async function waitUntil(predicate: () => boolean, timeoutMs = 2000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (!predicate()) {
    if (Date.now() > deadline) {
      throw new Error("Timed out waiting for condition");
    }
    await new Promise((resolve) => setTimeout(resolve, 15));
  }
}

describe("createWhiteboardCrdtServer", () => {
  it("synchronizes Yjs updates between peers in the same room and isolates different rooms", async () => {
    const harness = await createTestHarness();
    const roomA: WhiteboardWsSession = {
      workspaceSlug: "acme",
      projectSlug: "board-1",
      uid: "u1",
      writable: true,
    };
    const roomB: WhiteboardWsSession = {
      workspaceSlug: "acme",
      projectSlug: "board-2",
      uid: "u3",
      writable: true,
    };

    const peer1 = await harness.connectPeer(roomA);
    const peer2 = await harness.connectPeer({ ...roomA, uid: "u2" });
    const otherRoomPeer = await harness.connectPeer(roomB);

    peer1.doc.getMap("shapes").set("s1", { x: 10, y: 20 });
    await peer2.waitFor(() => peer2.doc.getMap("shapes").get("s1") !== undefined);
    expect(peer2.doc.getMap("shapes").get("s1")).toEqual({ x: 10, y: 20 });
    expect(otherRoomPeer.doc.getMap("shapes").get("s1")).toBeUndefined();

    const lateJoiner = await harness.connectPeer({ ...roomA, uid: "u4" });
    await lateJoiner.waitFor(() => lateJoiner.doc.getMap("shapes").get("s1") !== undefined);
    expect(lateJoiner.doc.getMap("shapes").get("s1")).toEqual({ x: 10, y: 20 });
    expect(harness.crdt.roomCount()).toBe(2);
    expect(harness.crdt.connectionCount("acme/board-1")).toBe(3);
  });

  it("allows read-only viewers to sync initial and live state while ignoring their writes", async () => {
    const harness = await createTestHarness();
    const writer = await harness.connectPeer({
      workspaceSlug: "acme",
      projectSlug: "archived-board",
      uid: "owner",
      writable: true,
    });
    writer.doc.getMap("shapes").set("existing", "from-writer");

    await waitUntil(() => harness.crdt.connectionCount("acme/archived-board") === 1);
    await new Promise((resolve) => setTimeout(resolve, 30));

    const viewer = await harness.connectPeer({
      workspaceSlug: "acme",
      projectSlug: "archived-board",
      uid: "viewer",
      writable: false,
    });
    await viewer.waitFor(() => viewer.doc.getMap("shapes").get("existing") === "from-writer");

    viewer.doc.getMap("shapes").set("illegal", "should-not-sync");
    const syncStep2Encoder = encoding.createEncoder();
    encoding.writeVarUint(syncStep2Encoder, MSG_SYNC);
    syncProtocol.writeSyncStep2(syncStep2Encoder, viewer.doc);
    viewer.ws.send(encoding.toUint8Array(syncStep2Encoder), { binary: true });

    writer.doc.getMap("shapes").set("second", "still-receives");
    await viewer.waitFor(() => viewer.doc.getMap("shapes").get("second") === "still-receives");

    expect(writer.doc.getMap("shapes").get("illegal")).toBeUndefined();
    expect(viewer.ws.readyState).toBe(WebSocket.OPEN);
  });

  it("propagates awareness states and removes them when a peer disconnects", async () => {
    const harness = await createTestHarness();
    const session = {
      workspaceSlug: "acme",
      projectSlug: "presence",
      uid: "u1",
      writable: true,
    };

    const peer1 = await harness.connectPeer(session);
    peer1.awareness.setLocalState({ user: "Alice", cursor: { x: 5, y: 8 } });
    await new Promise((resolve) => setTimeout(resolve, 30));

    const peer2 = await harness.connectPeer({ ...session, uid: "u2" });
    await peer2.waitFor(() => peer2.awareness.getStates().get(peer1.doc.clientID)?.user === "Alice");

    await peer1.close();
    await peer2.waitFor(() => !peer2.awareness.getStates().has(peer1.doc.clientID));
    expect(peer2.awareness.getStates().has(peer1.doc.clientID)).toBe(false);
  });

  it("closes sockets sending malformed frames with code 1008 without disrupting peers", async () => {
    const harness = await createTestHarness();
    const session = {
      workspaceSlug: "acme",
      projectSlug: "malformed",
      uid: "good",
      writable: true,
    };
    const healthy = await harness.connectPeer(session);

    const badPayloads: Array<Buffer | string> = [
      Buffer.alloc(0),
      Buffer.from([99, 1, 2, 3]),
      Buffer.from([MSG_SYNC, syncProtocol.messageYjsUpdate, 3, 255, 255, 255]),
      "plain-text-frame",
    ];

    for (const payload of badPayloads) {
      const rogue = await harness.connectRaw({ ...session, uid: "rogue" });
      const closed = once(rogue, "close");
      rogue.send(payload);
      const [code] = (await closed) as [number, Buffer];
      expect(code).toBe(1008);
    }

    expect(harness.log).toHaveBeenCalled();
    expect(healthy.ws.readyState).toBe(WebSocket.OPEN);
    healthy.doc.getMap("shapes").set("after", true);
    const secondHealthy = await harness.connectPeer({ ...session, uid: "good-2" });
    await secondHealthy.waitFor(() => secondHealthy.doc.getMap("shapes").get("after") === true);
  });

  it("evicts idle rooms after idleEvictMs and cancels eviction when a peer reconnects", async () => {
    const harness = await createTestHarness({ idleEvictMs: 80 });
    const session = {
      workspaceSlug: "acme",
      projectSlug: "ephemeral",
      uid: "u1",
      writable: true,
    };

    const first = await harness.connectPeer(session);
    first.doc.getMap("shapes").set("k", "v1");
    await new Promise((resolve) => setTimeout(resolve, 25));
    await first.close();
    await waitUntil(() => harness.crdt.connectionCount("acme/ephemeral") === 0);

    const rejoined = await harness.connectPeer({ ...session, uid: "u2" });
    await rejoined.waitFor(() => rejoined.doc.getMap("shapes").get("k") === "v1");
    await new Promise((resolve) => setTimeout(resolve, 100));
    expect(harness.crdt.roomCount()).toBe(1);

    await rejoined.close();
    await waitUntil(() => harness.crdt.roomCount() === 0, 1000);
    expect(harness.crdt.roomCount()).toBe(0);
  });

  it("terminates unresponsive sockets via heartbeat and cleans up on close()", async () => {
    const harness = await createTestHarness({ heartbeatMs: 40, idleEvictMs: 5000 });
    const session = {
      workspaceSlug: "acme",
      projectSlug: "heartbeat",
      uid: "u1",
      writable: true,
    };

    const silent = await harness.connectRaw(session, { autoPong: false });
    const responsive = await harness.connectPeer({ ...session, uid: "u2" });
    expect(harness.crdt.connectionCount("acme/heartbeat")).toBe(2);

    await waitUntil(() => silent.readyState === WebSocket.CLOSED, 1000);
    expect(responsive.ws.readyState).toBe(WebSocket.OPEN);
    expect(harness.crdt.connectionCount("acme/heartbeat")).toBe(1);

    const serverSide: WhiteboardCrdtServer = harness.crdt;
    serverSide.close();
    await waitUntil(() => responsive.ws.readyState === WebSocket.CLOSED, 1000);
    expect(serverSide.roomCount()).toBe(0);
  });
});
