import type { IncomingMessage } from "node:http";
import type { Duplex } from "node:stream";
import { WebSocketServer } from "ws";
import { publicAppOriginsFromEnv } from "@octogee/core/public-app-origins";
import { isAllowedLocalhostOrigin } from "@octogee/shared/types/dev-origins";
import {
  extractWhiteboardTicket,
  WHITEBOARD_WS_PREFIX,
  type WhiteboardTicketStore,
} from "./ticket-store.js";
import type { WhiteboardCrdtServer } from "./rooms.js";

const DEFAULT_MAX_PAYLOAD_BYTES = 1024 * 1024;

export interface WhiteboardUpgradeHandlerDeps {
  tickets: WhiteboardTicketStore;
  server: WhiteboardCrdtServer;
  allowedOrigins?: readonly string[];
  maxPayloadBytes?: number;
  log?: (msg: string, meta?: Record<string, unknown>) => void;
}

export type WhiteboardUpgradeHandler = (
  req: IncomingMessage,
  socket: Duplex,
  head: Buffer,
) => boolean;

interface UpgradeState {
  allowedOrigins: ReadonlySet<string>;
  wss: WebSocketServer;
  tickets: WhiteboardTicketStore;
  server: WhiteboardCrdtServer;
  log?: (msg: string, meta?: Record<string, unknown>) => void;
}

function rejectUpgrade(socket: Duplex, status: 401 | 403): void {
  const reason = status === 403 ? "Forbidden" : "Unauthorized";
  socket.write(`HTTP/1.1 ${status} ${reason}\r\nConnection: close\r\n\r\n`);
  socket.destroy();
}

function isOriginAllowed(origin: string | undefined, allowed: ReadonlySet<string>): boolean {
  if (!origin) return true;
  return allowed.has(origin) || isAllowedLocalhostOrigin(origin);
}

function handleUpgradeRequest(
  state: UpgradeState,
  req: IncomingMessage,
  socket: Duplex,
  head: Buffer,
): boolean {
  const pathname = new URL(req.url ?? "/", "https://whiteboard.local").pathname;
  if (!pathname.startsWith(WHITEBOARD_WS_PREFIX)) {
    return false;
  }

  const origin = req.headers.origin;
  if (!isOriginAllowed(origin, state.allowedOrigins)) {
    state.log?.("whiteboard upgrade rejected: origin", { origin, pathname });
    rejectUpgrade(socket, 403);
    return true;
  }

  const ticket = extractWhiteboardTicket(pathname);
  const session = ticket ? state.tickets.redeem(ticket) : null;
  if (!session) {
    state.log?.("whiteboard upgrade rejected: ticket", { pathname });
    rejectUpgrade(socket, 401);
    return true;
  }

  state.wss.handleUpgrade(req, socket, head, (ws) => {
    state.server.attachSocket(ws, session);
  });
  return true;
}

export function createWhiteboardUpgradeHandler(
  deps: WhiteboardUpgradeHandlerDeps,
): WhiteboardUpgradeHandler {
  const state: UpgradeState = {
    allowedOrigins: new Set(deps.allowedOrigins ?? publicAppOriginsFromEnv()),
    wss: new WebSocketServer({
      noServer: true,
      maxPayload: deps.maxPayloadBytes ?? DEFAULT_MAX_PAYLOAD_BYTES,
    }),
    tickets: deps.tickets,
    server: deps.server,
    log: deps.log,
  };

  return (req, socket, head) => handleUpgradeRequest(state, req, socket, head);
}
