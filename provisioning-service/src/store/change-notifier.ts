import { randomInt } from "node:crypto";
import pg from "pg";
import type { Logger } from "../logger.js";
import type { Database } from "./database.js";

export const POLL_INTERVAL_MS = 2_000;
const CONNECTED_FALLBACK_INTERVAL_MS = 10_000;
const MAX_TRACKED_UID_EPOCHS = 4_096;
const RECONNECT_BASE_DELAY_MS = 500;
const RECONNECT_MAX_DELAY_MS = 30_000;
const RECONNECT_ERROR_THRESHOLD = 3;
const LISTEN_KEEP_ALIVE_INITIAL_DELAY_MS = 30_000;
const LISTEN_CONNECTION_TIMEOUT_MS = 5_000;

export type ClientFactory = (config: pg.ClientConfig) => pg.Client;

interface Waiter {
  readonly uid: string | undefined;
  readonly wake: () => void;
}

export class ChangeNotifier {
  private readonly waiters = new Set<Waiter>();
  private readonly uidEpochs = new Map<string, number>();
  private sequence = 0;
  private globalWakeSequence = 0;
  private client: pg.Client | null = null;
  private pendingClient: pg.Client | null = null;
  private starting: Promise<void> | null = null;
  private stopped = false;
  private reconnectTimer: NodeJS.Timeout | null = null;
  private consecutiveFailures = 0;

  constructor(
    private readonly db: Database,
    private readonly log: Logger,
    private readonly createClient: ClientFactory = (config) => new pg.Client(config),
  ) {}

  get epoch(): number {
    return this.sequence;
  }

  epochFor(uid: string): number {
    return Math.max(this.globalWakeSequence, this.uidEpochs.get(uid) ?? 0);
  }

  start(): Promise<void> {
    if (this.stopped || this.client !== null) return Promise.resolve();
    if (this.starting !== null) return this.starting;
    this.starting = this.connect().finally(() => {
      this.starting = null;
    });
    return this.starting;
  }

  private async connect(): Promise<void> {
    if (this.stopped || this.client !== null) return;
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    const client = this.createClient({
      ...this.db.connection,
      application_name: "provisioning-service-listen",
      keepAlive: true,
      keepAliveInitialDelayMillis: LISTEN_KEEP_ALIVE_INITIAL_DELAY_MS,
      connectionTimeoutMillis: LISTEN_CONNECTION_TIMEOUT_MS,
    });
    this.pendingClient = client;
    client.on("notification", (msg) => this.wakeAll(msg.payload || undefined));
    client.on("error", (error) => this.handleDisconnect(client, error));
    client.on("end", () => this.handleDisconnect(client));
    try {
      await client.connect();
      if (this.stopped) {
        await client.end().catch(() => undefined);
        return;
      }
      await client.query("LISTEN provisioning_service_changes");
      if (this.stopped) {
        await client.end().catch(() => undefined);
        return;
      }
      this.client = client;
      this.consecutiveFailures = 0;
      this.wakeAll();
    } catch (error) {
      await client.end().catch(() => undefined);
      throw error;
    } finally {
      if (this.pendingClient === client) this.pendingClient = null;
    }
  }

  private handleDisconnect(client: pg.Client, error?: Error): void {
    if (this.client !== client) return;
    this.client = null;
    client.end().catch(() => undefined);
    if (this.stopped) return;
    this.log.warn(
      "change listener connection lost; waiters fall back to polling",
      error ? { error: error.message } : undefined,
    );
    this.scheduleReconnect();
  }

  private nextReconnectDelayMs(): number {
    const ceiling = Math.min(RECONNECT_MAX_DELAY_MS, RECONNECT_BASE_DELAY_MS * 2 ** Math.min(this.consecutiveFailures, 10));
    const floor = Math.floor(ceiling / 2);
    return floor + randomInt(ceiling - floor + 1);
  }

  private scheduleReconnect(): void {
    if (this.stopped || this.reconnectTimer !== null) return;
    const delayMs = this.nextReconnectDelayMs();
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      if (this.stopped) return;
      this.start().catch((error: unknown) => {
        if (this.stopped) return;
        this.consecutiveFailures += 1;
        const fields = {
          attempt: this.consecutiveFailures,
          error: error instanceof Error ? error.message : String(error),
        };
        if (this.consecutiveFailures >= RECONNECT_ERROR_THRESHOLD) {
          this.log.error("change listener reconnect failed", fields);
        } else {
          this.log.warn("change listener reconnect failed", fields);
        }
        this.scheduleReconnect();
      });
    }, delayMs);
  }

  wakeAll(uid?: string): void {
    this.sequence += 1;
    if (uid) {
      if (this.uidEpochs.size >= MAX_TRACKED_UID_EPOCHS) {
        this.globalWakeSequence = this.sequence;
        this.uidEpochs.clear();
      }
      this.uidEpochs.set(uid, this.sequence);
      for (const waiter of [...this.waiters]) {
        if (waiter.uid === undefined || waiter.uid === uid) waiter.wake();
      }
      return;
    }
    this.globalWakeSequence = this.sequence;
    for (const waiter of [...this.waiters]) waiter.wake();
  }

  waitSince(sinceEpoch: number, timeoutMs: number, signal?: AbortSignal, uid?: string): Promise<void> {
    if (timeoutMs <= 0 || signal?.aborted) return Promise.resolve();
    const current = uid === undefined ? this.sequence : this.epochFor(uid);
    if (current > sinceEpoch) return Promise.resolve();
    return new Promise((resolve) => {
      const done = () => {
        clearTimeout(timer);
        this.waiters.delete(entry);
        signal?.removeEventListener("abort", done);
        resolve();
      };
      const entry: Waiter = { uid, wake: done };
      const cap = this.client !== null ? CONNECTED_FALLBACK_INTERVAL_MS : POLL_INTERVAL_MS;
      const timer = setTimeout(done, Math.max(0, Math.min(timeoutMs, cap)));
      this.waiters.add(entry);
      signal?.addEventListener("abort", done, { once: true });
    });
  }

  wait(timeoutMs: number, signal?: AbortSignal): Promise<void> {
    return this.waitSince(this.sequence, timeoutMs, signal);
  }

  async stop(): Promise<void> {
    this.stopped = true;
    if (this.reconnectTimer) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    this.wakeAll();
    const client = this.client;
    const pendingClient = this.pendingClient;
    this.client = null;
    this.pendingClient = null;
    if (client) await client.end().catch(() => undefined);
    if (pendingClient && pendingClient !== client) await pendingClient.end().catch(() => undefined);
    await this.starting?.catch(() => undefined);
  }
}
