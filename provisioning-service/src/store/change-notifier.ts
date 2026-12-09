import pg from "pg";
import type { Logger } from "../logger.js";
import type { Database } from "./database.js";

export const POLL_INTERVAL_MS = 2_000;
const CONNECTED_FALLBACK_INTERVAL_MS = 10_000;
const MAX_TRACKED_UID_EPOCHS = 4_096;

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
  private stopped = false;
  private reconnectTimer: NodeJS.Timeout | null = null;

  constructor(private readonly db: Database, private readonly log: Logger) {}

  get epoch(): number {
    return this.sequence;
  }

  epochFor(uid: string): number {
    return Math.max(this.globalWakeSequence, this.uidEpochs.get(uid) ?? 0);
  }

  async start(): Promise<void> {
    const client = new pg.Client({ ...this.db.connection, application_name: "provisioning-service-listen" });
    client.on("notification", (msg) => this.wakeAll(msg.payload || undefined));
    client.on("error", (error) => {
      this.log.error("change listener connection failed; waiters fall back to polling", { error: error.message });
      this.client = null;
      client.end().catch(() => undefined);
      this.scheduleReconnect();
    });
    await client.connect();
    await client.query("LISTEN provisioning_service_changes");
    this.client = client;
    this.wakeAll();
  }

  private scheduleReconnect(): void {
    if (this.stopped || this.reconnectTimer) return;
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      this.start().catch((error: unknown) => {
        this.log.error("change listener reconnect failed", { error: error instanceof Error ? error.message : String(error) });
        this.scheduleReconnect();
      });
    }, POLL_INTERVAL_MS);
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
    if (this.reconnectTimer) clearTimeout(this.reconnectTimer);
    this.wakeAll();
    const client = this.client;
    this.client = null;
    if (client) await client.end();
  }
}
