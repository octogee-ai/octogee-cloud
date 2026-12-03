import * as Y from "yjs";
import * as syncProtocol from "y-protocols/sync";
import * as awarenessProtocol from "y-protocols/awareness";
import * as encoding from "lib0/encoding";
import * as decoding from "lib0/decoding";
import { WebSocket, type RawData } from "ws";
import type { WhiteboardWsSession } from "./ticket-store.js";

export const MSG_SYNC = 0;
export const MSG_AWARENESS = 1;

const DEFAULT_IDLE_EVICT_MS = 300_000;
const DEFAULT_HEARTBEAT_MS = 30_000;

export interface WhiteboardCrdtServerOpts {
  idleEvictMs?: number;
  heartbeatMs?: number;
  log?: (msg: string, meta?: Record<string, unknown>) => void;
}

export interface WhiteboardCrdtServer {
  attachSocket(ws: WebSocket, session: WhiteboardWsSession): void;
  close(): void;
  roomCount(): number;
  connectionCount(roomKey: string): number;
}

interface WhiteboardRoom {
  doc: Y.Doc;
  awareness: awarenessProtocol.Awareness;
  conns: Map<WebSocket, Set<number>>;
  evictTimer: NodeJS.Timeout | null;
}

interface AwarenessChanges {
  added: number[];
  updated: number[];
  removed: number[];
}

interface ServerState {
  rooms: Map<string, WhiteboardRoom>;
  aliveSockets: Set<WebSocket>;
  idleEvictMs: number;
  log?: (msg: string, meta?: Record<string, unknown>) => void;
  closed: boolean;
}

function toUint8Array(data: RawData): Uint8Array {
  if (Buffer.isBuffer(data)) {
    return new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
  }
  if (data instanceof ArrayBuffer) {
    return new Uint8Array(data);
  }
  if (Array.isArray(data)) {
    const combined = Buffer.concat(data);
    return new Uint8Array(combined.buffer, combined.byteOffset, combined.byteLength);
  }
  throw new Error("Unsupported WebSocket payload");
}

function sendBinary(ws: WebSocket, payload: Uint8Array): void {
  if (ws.readyState !== WebSocket.OPEN) return;
  ws.send(payload, { binary: true });
}

function broadcastExcept(
  conns: ReadonlyMap<WebSocket, Set<number>>,
  payload: Uint8Array,
  exclude: WebSocket | null,
): void {
  for (const conn of conns.keys()) {
    if (conn !== exclude) {
      sendBinary(conn, payload);
    }
  }
}

function sendInitialRoomState(ws: WebSocket, room: WhiteboardRoom): void {
  const syncEncoder = encoding.createEncoder();
  encoding.writeVarUint(syncEncoder, MSG_SYNC);
  syncProtocol.writeSyncStep1(syncEncoder, room.doc);
  sendBinary(ws, encoding.toUint8Array(syncEncoder));

  const awarenessClients = Array.from(room.awareness.getStates().keys());
  if (awarenessClients.length === 0) return;

  const awarenessEncoder = encoding.createEncoder();
  encoding.writeVarUint(awarenessEncoder, MSG_AWARENESS);
  encoding.writeVarUint8Array(
    awarenessEncoder,
    awarenessProtocol.encodeAwarenessUpdate(room.awareness, awarenessClients),
  );
  sendBinary(ws, encoding.toUint8Array(awarenessEncoder));
}

function handleSyncFrame(
  decoder: decoding.Decoder,
  ws: WebSocket,
  room: WhiteboardRoom,
  writable: boolean,
): void {
  const encoder = encoding.createEncoder();
  encoding.writeVarUint(encoder, MSG_SYNC);

  if (!writable) {
    const syncType = decoding.readVarUint(decoder);
    if (syncType === syncProtocol.messageYjsSyncStep1) {
      syncProtocol.readSyncStep1(decoder, encoder, room.doc);
      if (encoding.length(encoder) > 1) {
        sendBinary(ws, encoding.toUint8Array(encoder));
      }
      return;
    }
    if (
      syncType === syncProtocol.messageYjsSyncStep2 ||
      syncType === syncProtocol.messageYjsUpdate
    ) {
      return;
    }
    throw new Error(`Unknown sync message type: ${syncType}`);
  }

  syncProtocol.readSyncMessage(decoder, encoder, room.doc, ws, (error) => {
    throw error;
  });
  if (encoding.length(encoder) > 1) {
    sendBinary(ws, encoding.toUint8Array(encoder));
  }
}

function handleAwarenessFrame(
  decoder: decoding.Decoder,
  ws: WebSocket,
  room: WhiteboardRoom,
): void {
  const update = decoding.readVarUint8Array(decoder);
  awarenessProtocol.applyAwarenessUpdate(room.awareness, update, ws);
}

function handleBinaryMessage(
  frame: { data: RawData; isBinary: boolean },
  ws: WebSocket,
  room: WhiteboardRoom,
  writable: boolean,
): void {
  if (!frame.isBinary) {
    throw new Error("Binary frame required");
  }
  const bytes = toUint8Array(frame.data);
  if (bytes.byteLength === 0) {
    throw new Error("Empty frame");
  }
  const decoder = decoding.createDecoder(bytes);
  const messageType = decoding.readVarUint(decoder);
  if (messageType === MSG_SYNC) {
    handleSyncFrame(decoder, ws, room, writable);
    return;
  }
  if (messageType === MSG_AWARENESS) {
    handleAwarenessFrame(decoder, ws, room);
    return;
  }
  throw new Error(`Unknown message type: ${messageType}`);
}

function updateControlledClients(
  controlled: Set<number>,
  changes: AwarenessChanges,
): void {
  for (const id of changes.added) controlled.add(id);
  for (const id of changes.updated) controlled.add(id);
  for (const id of changes.removed) controlled.delete(id);
}

function createRoom(): WhiteboardRoom {
  const doc = new Y.Doc();
  const awareness = new awarenessProtocol.Awareness(doc);
  awareness.setLocalState(null);
  const checkInterval = awareness._checkInterval as { unref?: () => void } | undefined;
  checkInterval?.unref?.();

  const room: WhiteboardRoom = {
    doc,
    awareness,
    conns: new Map(),
    evictTimer: null,
  };

  doc.on("update", (update: Uint8Array, origin: unknown) => {
    const encoder = encoding.createEncoder();
    encoding.writeVarUint(encoder, MSG_SYNC);
    syncProtocol.writeUpdate(encoder, update);
    const sender = origin instanceof WebSocket ? origin : null;
    broadcastExcept(room.conns, encoding.toUint8Array(encoder), sender);
  });

  awareness.on("update", (changes: AwarenessChanges, origin: unknown) => {
    const sender = origin instanceof WebSocket ? origin : null;
    if (sender) {
      const controlled = room.conns.get(sender);
      if (controlled) {
        updateControlledClients(controlled, changes);
      }
    }
    const changed = [...changes.added, ...changes.updated, ...changes.removed];
    if (changed.length === 0) return;

    const encoder = encoding.createEncoder();
    encoding.writeVarUint(encoder, MSG_AWARENESS);
    encoding.writeVarUint8Array(
      encoder,
      awarenessProtocol.encodeAwarenessUpdate(awareness, changed),
    );
    broadcastExcept(room.conns, encoding.toUint8Array(encoder), sender);
  });

  return room;
}

function destroyRoom(room: WhiteboardRoom): void {
  if (room.evictTimer) {
    clearTimeout(room.evictTimer);
    room.evictTimer = null;
  }
  room.awareness.destroy();
  room.doc.destroy();
}

function getOrCreateRoom(rooms: Map<string, WhiteboardRoom>, roomKey: string): WhiteboardRoom {
  const existing = rooms.get(roomKey);
  if (existing) return existing;
  const created = createRoom();
  rooms.set(roomKey, created);
  return created;
}

function scheduleEviction(state: ServerState, roomKey: string, room: WhiteboardRoom): void {
  if (room.evictTimer) {
    clearTimeout(room.evictTimer);
  }
  room.evictTimer = setTimeout(() => {
    if (room.conns.size > 0) return;
    if (state.rooms.get(roomKey) !== room) return;
    state.rooms.delete(roomKey);
    destroyRoom(room);
  }, state.idleEvictMs);
  room.evictTimer.unref();
}

function detachSocket(
  state: ServerState,
  roomKey: string,
  room: WhiteboardRoom,
  ws: WebSocket,
): void {
  const controlled = room.conns.get(ws);
  if (!controlled) return;
  room.conns.delete(ws);
  state.aliveSockets.delete(ws);

  if (controlled.size > 0) {
    awarenessProtocol.removeAwarenessStates(room.awareness, Array.from(controlled), null);
  }
  if (room.conns.size === 0 && !state.closed) {
    scheduleEviction(state, roomKey, room);
  }
}

function attachRoomSocket(
  state: ServerState,
  ws: WebSocket,
  session: WhiteboardWsSession,
): void {
  if (state.closed) {
    ws.close(1001, "server closed");
    return;
  }
  const roomKey = `${session.workspaceSlug}/${session.projectSlug}`;
  const room = getOrCreateRoom(state.rooms, roomKey);
  if (room.evictTimer) {
    clearTimeout(room.evictTimer);
    room.evictTimer = null;
  }

  room.conns.set(ws, new Set());
  state.aliveSockets.add(ws);

  ws.on("pong", () => {
    state.aliveSockets.add(ws);
  });

  ws.on("message", (data, isBinary) => {
    try {
      handleBinaryMessage({ data, isBinary }, ws, room, session.writable);
    } catch (error) {
      state.log?.("whiteboard malformed frame", {
        room: roomKey,
        uid: session.uid,
        error: error instanceof Error ? error.message : String(error),
      });
      ws.close(1008, "malformed whiteboard frame");
    }
  });

  ws.on("close", () => detachSocket(state, roomKey, room, ws));
  ws.on("error", (error) => {
    state.log?.("whiteboard socket error", {
      room: roomKey,
      uid: session.uid,
      error: error instanceof Error ? error.message : String(error),
    });
    detachSocket(state, roomKey, room, ws);
  });

  sendInitialRoomState(ws, room);
}

function closeServer(state: ServerState, heartbeatTimer: NodeJS.Timeout | null): void {
  state.closed = true;
  if (heartbeatTimer) {
    clearInterval(heartbeatTimer);
  }
  for (const room of state.rooms.values()) {
    const sockets = Array.from(room.conns.keys());
    room.conns.clear();
    for (const ws of sockets) {
      state.aliveSockets.delete(ws);
      ws.close(1001, "server closed");
    }
    destroyRoom(room);
  }
  state.rooms.clear();
  state.aliveSockets.clear();
}

function runHeartbeat(
  rooms: ReadonlyMap<string, WhiteboardRoom>,
  aliveSockets: Set<WebSocket>,
): void {
  for (const room of rooms.values()) {
    for (const ws of Array.from(room.conns.keys())) {
      if (!aliveSockets.has(ws)) {
        ws.terminate();
        continue;
      }
      aliveSockets.delete(ws);
      if (ws.readyState === WebSocket.OPEN) {
        ws.ping();
      }
    }
  }
}

export function createWhiteboardCrdtServer(
  opts: WhiteboardCrdtServerOpts = {},
): WhiteboardCrdtServer {
  const state: ServerState = {
    rooms: new Map(),
    aliveSockets: new Set(),
    idleEvictMs: opts.idleEvictMs ?? DEFAULT_IDLE_EVICT_MS,
    log: opts.log,
    closed: false,
  };
  const heartbeatMs = opts.heartbeatMs ?? DEFAULT_HEARTBEAT_MS;
  const heartbeatTimer = heartbeatMs > 0
    ? setInterval(() => runHeartbeat(state.rooms, state.aliveSockets), heartbeatMs)
    : null;
  heartbeatTimer?.unref();

  return {
    attachSocket: (ws, session) => attachRoomSocket(state, ws, session),
    close: () => closeServer(state, heartbeatTimer),
    roomCount: () => state.rooms.size,
    connectionCount: (roomKey) => state.rooms.get(roomKey)?.conns.size ?? 0,
  };
}
