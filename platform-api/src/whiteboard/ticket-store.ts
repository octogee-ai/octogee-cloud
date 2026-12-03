import { randomUUID } from "node:crypto";

export const WHITEBOARD_WS_PREFIX = "/api/workspace/whiteboard/ws/";
const DEFAULT_TICKET_TTL_MS = 30_000;
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export interface WhiteboardWsSession {
  workspaceSlug: string;
  projectSlug: string;
  uid: string;
  writable: boolean;
}

export interface IssuedWhiteboardTicket {
  ticket: string;
  expiresAt: number;
}

export interface WhiteboardTicketStore {
  issue(session: WhiteboardWsSession): IssuedWhiteboardTicket;
  redeem(ticket: string): WhiteboardWsSession | null;
}

export interface WhiteboardTicketStoreOpts {
  now?: () => number;
  ttlMs?: number;
}

interface StoredTicket {
  session: WhiteboardWsSession;
  expiresAt: number;
}

function sweepExpired(entries: Map<string, StoredTicket>, currentTime: number): void {
  for (const [key, value] of entries) {
    if (value.expiresAt <= currentTime) {
      entries.delete(key);
    }
  }
}

export function createWhiteboardTicketStore(
  opts: WhiteboardTicketStoreOpts = {},
): WhiteboardTicketStore {
  const now = opts.now ?? Date.now;
  const ttlMs = opts.ttlMs ?? DEFAULT_TICKET_TTL_MS;
  const entries = new Map<string, StoredTicket>();

  return {
    issue(session) {
      const currentTime = now();
      sweepExpired(entries, currentTime);
      const ticket = randomUUID();
      const expiresAt = currentTime + ttlMs;
      entries.set(ticket, { session, expiresAt });
      return { ticket, expiresAt };
    },
    redeem(ticket) {
      const entry = entries.get(ticket);
      if (!entry) return null;
      entries.delete(ticket);
      if (entry.expiresAt <= now()) return null;
      return entry.session;
    },
  };
}

export function extractWhiteboardTicket(pathname: string): string | null {
  if (!pathname.startsWith(WHITEBOARD_WS_PREFIX)) return null;
  const candidate = pathname.slice(WHITEBOARD_WS_PREFIX.length);
  return UUID_RE.test(candidate) ? candidate : null;
}
