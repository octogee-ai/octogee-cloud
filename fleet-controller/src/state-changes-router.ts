import { randomUUID } from "node:crypto";
import type { Request, Response, Router } from "express";
import type {
  PlatformStateStore,
  Stored,
  WatchEvent,
  WatchRecords,
  WatchSubscription,
} from "@octogee/core/platform-state";

export const STATE_CHANGE_AGGREGATES = [
  "builders",
  "workspaces",
  "workspaceMembers",
  "workspaceProjects",
  "workspaceProjectMembers",
  "workspaceChannels",
  "agentIdentities",
] as const;

export type StateChangeAggregate = (typeof STATE_CHANGE_AGGREGATES)[number];

const SUPPORTED_AGGREGATES = new Set<string>(STATE_CHANGE_AGGREGATES);

const DEFAULT_LIMIT = 200;
const MAX_LIMIT = 500;
const DEFAULT_MAX_BUFFER_SIZE = 10_000;
const DEFAULT_PRIME_TIMEOUT_MS = 10_000;

export interface StateChangeItem {
  readonly aggregate: StateChangeAggregate;
  readonly key: string;
  readonly cursor: string;
  readonly deleted: boolean;
  readonly value: unknown;
}

export interface StateChangesResponse {
  readonly items: readonly StateChangeItem[];
  readonly nextCursor: string | null;
  readonly hasMore: boolean;
  readonly snapshotRequired?: true;
}

export interface StateChangeFeedOptions {
  readonly maxBufferSize?: number;
  readonly primeTimeoutMs?: number;
  readonly epochId?: string;
}

export interface StateChangeFeedQuery {
  readonly aggregates: readonly StateChangeAggregate[];
  readonly after?: string;
  readonly limit: number;
}

export interface StateChangeFeed {
  query(input: StateChangeFeedQuery): Promise<StateChangesResponse>;
  close(): Promise<void>;
}

interface LogEntry extends StateChangeItem {
  readonly seq: number;
}

interface AggregateWatcher {
  readonly aggregate: StateChangeAggregate;
  readonly records: Map<string, unknown>;
  primed: boolean;
  resyncedAtSeq: number;
  readonly ready: Promise<void>;
  readonly subscription: WatchSubscription;
}

type ParsedCursor =
  | { readonly kind: "change"; readonly epochId: string; readonly seq: number }
  | { readonly kind: "snapshot"; readonly epochId: string; readonly headSeq: number; readonly offset: number };

const CHANGE_CURSOR_RE = /^c:([A-Za-z0-9_-]+):(\d+)$/;
const SNAPSHOT_CURSOR_RE = /^s:([A-Za-z0-9_-]+):(\d+):(\d+)$/;

function formatChangeCursor(epochId: string, seq: number): string {
  return `c:${epochId}:${seq}`;
}

function formatSnapshotCursor(epochId: string, headSeq: number, offset: number): string {
  return `s:${epochId}:${headSeq}:${offset}`;
}

export function parseStateChangeCursor(raw: string): ParsedCursor | null {
  const changeMatch = CHANGE_CURSOR_RE.exec(raw);
  if (changeMatch) {
    const seq = Number(changeMatch[2]);
    if (!Number.isSafeInteger(seq) || seq < 0) return null;
    return { kind: "change", epochId: changeMatch[1], seq };
  }
  const snapshotMatch = SNAPSHOT_CURSOR_RE.exec(raw);
  if (snapshotMatch) {
    const headSeq = Number(snapshotMatch[2]);
    const offset = Number(snapshotMatch[3]);
    if (!Number.isSafeInteger(headSeq) || headSeq < 0 || !Number.isSafeInteger(offset) || offset < 0) {
      return null;
    }
    return { kind: "snapshot", epochId: snapshotMatch[1], headSeq, offset };
  }
  return null;
}

export function recordKeyForAggregate<A extends StateChangeAggregate>(
  aggregate: A,
  record: Stored<WatchRecords[A]>,
): string {
  switch (aggregate) {
    case "builders":
      return (record as WatchRecords["builders"]).uid;
    case "workspaces":
      return (record as WatchRecords["workspaces"]).slug;
    case "workspaceMembers": {
      const m = record as WatchRecords["workspaceMembers"];
      return `${m.workspaceSlug}/${m.uid}`;
    }
    case "workspaceProjects": {
      const p = record as WatchRecords["workspaceProjects"];
      return `${p.workspaceSlug}/${p.projectSlug}`;
    }
    case "workspaceProjectMembers": {
      const pm = record as WatchRecords["workspaceProjectMembers"];
      return `${pm.workspaceSlug}/${pm.projectSlug}/${pm.uid}`;
    }
    case "workspaceChannels": {
      const c = record as WatchRecords["workspaceChannels"];
      return c.scope.projectSlug === null
        ? `${c.scope.workspaceSlug}/${c.channelId}`
        : `${c.scope.workspaceSlug}/${c.scope.projectSlug}/${c.channelId}`;
    }
    case "agentIdentities":
      return (record as WatchRecords["agentIdentities"]).uid;
  }
}

function withTimeout<T>(promise: Promise<T>, timeoutMs: number, label: string): Promise<T> {
  if (timeoutMs <= 0) return promise;
  return new Promise<T>((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error(`${label} timed out after ${timeoutMs}ms`)), timeoutMs);
    timer.unref?.();
    promise.then(
      (value) => {
        clearTimeout(timer);
        resolve(value);
      },
      (error) => {
        clearTimeout(timer);
        reject(error);
      },
    );
  });
}

export function createStateChangeFeed(
  store: Pick<PlatformStateStore, "watch">,
  log: (msg: string) => void,
  options: StateChangeFeedOptions = {},
): StateChangeFeed {
  const epochId = options.epochId ?? randomUUID().replace(/-/g, "").slice(0, 12);
  const maxBufferSize = Math.max(1, options.maxBufferSize ?? DEFAULT_MAX_BUFFER_SIZE);
  const primeTimeoutMs = options.primeTimeoutMs ?? DEFAULT_PRIME_TIMEOUT_MS;

  let headSeq = 0;
  let evictedThroughSeq = 0;
  const entries: LogEntry[] = [];
  const watchers = new Map<StateChangeAggregate, AggregateWatcher>();

  const trimBuffer = () => {
    const overflow = entries.length - maxBufferSize;
    if (overflow <= 0) return;
    const dropped = entries.splice(0, overflow);
    evictedThroughSeq = dropped[dropped.length - 1].seq;
  };

  const ensureWatcher = (aggregate: StateChangeAggregate): AggregateWatcher => {
    const existing = watchers.get(aggregate);
    if (existing) return existing;

    let resolveReady!: () => void;
    let rejectReady!: (error: unknown) => void;
    const ready = new Promise<void>((resolve, reject) => {
      resolveReady = resolve;
      rejectReady = reject;
    });

    const records = new Map<string, unknown>();
    let primed = false;
    let resyncedAtSeq = 0;

    const subscription = store.watch(
      { aggregate, filter: {} },
      {
        onEvent: (event: WatchEvent<StateChangeAggregate>) => {
          if (event.kind === "resync") {
            headSeq += 1;
            resyncedAtSeq = headSeq;
            return;
          }
          if (event.kind === "snapshot") {
            records.clear();
            for (const record of event.records) {
              const key = recordKeyForAggregate(aggregate, record as Stored<WatchRecords[typeof aggregate]>);
              records.set(key, record);
            }
            if (primed) {
              headSeq += 1;
              resyncedAtSeq = headSeq;
            } else {
              primed = true;
              resolveReady();
            }
            return;
          }
          for (const change of event.changes) {
            headSeq += 1;
            const seq = headSeq;
            const cursor = formatChangeCursor(epochId, seq);
            if (change.type === "removed" || change.record === null) {
              records.delete(change.key);
              entries.push({ aggregate, key: change.key, seq, cursor, deleted: true, value: null });
            } else {
              records.set(change.key, change.record);
              entries.push({ aggregate, key: change.key, seq, cursor, deleted: false, value: change.record });
            }
          }
          trimBuffer();
        },
        onError: (error) => {
          const message = error instanceof Error ? error.message : String(error);
          log(`[glm-controller] state-changes watch failed aggregate=${aggregate}: ${message}`);
          if (!primed) {
            watchers.delete(aggregate);
            rejectReady(error);
          }
        },
      },
    );

    const finalized: AggregateWatcher = {
      aggregate,
      records,
      ready,
      subscription,
      get primed() {
        return primed;
      },
      set primed(value: boolean) {
        primed = value;
      },
      get resyncedAtSeq() {
        return resyncedAtSeq;
      },
      set resyncedAtSeq(value: number) {
        resyncedAtSeq = value;
      },
    };
    watchers.set(aggregate, finalized);
    return finalized;
  };

  const collectSnapshot = (
    aggregates: readonly StateChangeAggregate[],
    snapshotHeadSeq: number,
  ): StateChangeItem[] => {
    const snapshotCursor = formatChangeCursor(epochId, snapshotHeadSeq);
    const items: StateChangeItem[] = [];
    for (const aggregate of aggregates) {
      const watcher = watchers.get(aggregate);
      if (!watcher) continue;
      const keys = [...watcher.records.keys()].sort((a, b) => a.localeCompare(b));
      for (const key of keys) {
        items.push({
          aggregate,
          key,
          cursor: snapshotCursor,
          deleted: false,
          value: watcher.records.get(key) ?? null,
        });
      }
    }
    return items;
  };

  const isCursorStale = (seq: number, active: readonly AggregateWatcher[]): boolean =>
    seq > headSeq || seq < evictedThroughSeq || active.some((watcher) => watcher.resyncedAtSeq > seq);

  const buildSnapshotPage = (
    aggregates: readonly StateChangeAggregate[],
    snapshotHeadSeq: number,
    offset: number,
    limit: number,
  ): StateChangesResponse => {
    const allItems = collectSnapshot(aggregates, snapshotHeadSeq);
    const page = allItems.slice(offset, offset + limit);
    const nextOffset = offset + page.length;
    const hasMore = nextOffset < allItems.length;
    return {
      items: page,
      nextCursor: hasMore
        ? formatSnapshotCursor(epochId, snapshotHeadSeq, nextOffset)
        : formatChangeCursor(epochId, snapshotHeadSeq),
      hasMore,
    };
  };

  const queryChangeLog = (
    aggregates: readonly StateChangeAggregate[],
    afterSeq: number,
    limit: number,
  ): StateChangesResponse => {
    const aggregateSet = new Set<StateChangeAggregate>(aggregates);
    const matching: StateChangeItem[] = [];
    for (const entry of entries) {
      if (entry.seq <= afterSeq || !aggregateSet.has(entry.aggregate)) continue;
      matching.push({
        aggregate: entry.aggregate,
        key: entry.key,
        cursor: entry.cursor,
        deleted: entry.deleted,
        value: entry.value,
      });
      if (matching.length > limit) break;
    }

    const hasMore = matching.length > limit;
    const page = hasMore ? matching.slice(0, limit) : matching;
    const nextCursor = hasMore ? page[page.length - 1].cursor : formatChangeCursor(epochId, headSeq);
    return { items: page, nextCursor, hasMore };
  };

  return {
    async query({ aggregates, after, limit }: StateChangeFeedQuery): Promise<StateChangesResponse> {
      const active = aggregates.map((aggregate) => ensureWatcher(aggregate));
      await withTimeout(
        Promise.all(active.map((watcher) => watcher.ready)),
        primeTimeoutMs,
        "state-changes watch prime",
      );

      if (after === undefined) {
        return buildSnapshotPage(aggregates, headSeq, 0, limit);
      }

      const parsed = parseStateChangeCursor(after);
      if (parsed === null) {
        throw Object.assign(new Error("invalid cursor format"), { status: 400, expose: true });
      }

      if (parsed.epochId !== epochId) {
        return { items: [], nextCursor: null, hasMore: false, snapshotRequired: true };
      }

      if (parsed.kind === "snapshot") {
        if (isCursorStale(parsed.headSeq, active)) {
          return { items: [], nextCursor: null, hasMore: false, snapshotRequired: true };
        }
        return buildSnapshotPage(aggregates, parsed.headSeq, parsed.offset, limit);
      }

      if (isCursorStale(parsed.seq, active)) {
        return { items: [], nextCursor: null, hasMore: false, snapshotRequired: true };
      }
      return queryChangeLog(aggregates, parsed.seq, limit);
    },

    async close(): Promise<void> {
      const list = [...watchers.values()];
      watchers.clear();
      await Promise.allSettled(list.map((watcher) => watcher.subscription.close()));
    },
  };
}

function splitAggregateParts(raw: unknown): string[] {
  if (Array.isArray(raw)) {
    return raw.flatMap((entry) => (typeof entry === "string" ? entry.split(",") : []));
  }
  return typeof raw === "string" ? raw.split(",") : [];
}

function parseAggregatesQuery(raw: unknown): { ok: true; aggregates: StateChangeAggregate[] } | { ok: false; message: string } {
  const parts = splitAggregateParts(raw);
  const aggregates: StateChangeAggregate[] = [];
  const seen = new Set<string>();
  for (const part of parts) {
    const trimmed = part.trim();
    if (trimmed === "") continue;
    if (!SUPPORTED_AGGREGATES.has(trimmed)) {
      return {
        ok: false,
        message: `unsupported aggregate "${trimmed}"; supported: ${STATE_CHANGE_AGGREGATES.join(", ")}`,
      };
    }
    if (!seen.has(trimmed)) {
      seen.add(trimmed);
      aggregates.push(trimmed as StateChangeAggregate);
    }
  }
  if (aggregates.length === 0) {
    return {
      ok: false,
      message: `aggregates query parameter is required; supported: ${STATE_CHANGE_AGGREGATES.join(", ")}`,
    };
  }
  return { ok: true, aggregates };
}

function parseLimitQuery(raw: unknown): { ok: true; limit: number } | { ok: false; message: string } {
  if (raw === undefined || raw === "") return { ok: true, limit: DEFAULT_LIMIT };
  if (typeof raw !== "string" || !/^\d+$/.test(raw.trim())) {
    return { ok: false, message: `limit must be an integer between 1 and ${MAX_LIMIT}` };
  }
  const value = Number(raw.trim());
  if (!Number.isSafeInteger(value) || value < 1 || value > MAX_LIMIT) {
    return { ok: false, message: `limit must be an integer between 1 and ${MAX_LIMIT}` };
  }
  return { ok: true, limit: value };
}

export function addAdminStateChangesRoutes(
  router: Router,
  deps: {
    readonly store: Pick<PlatformStateStore, "watch">;
    readonly log: (msg: string) => void;
    readonly feed?: StateChangeFeed;
    readonly options?: StateChangeFeedOptions;
  },
): StateChangeFeed {
  const feed = deps.feed ?? createStateChangeFeed(deps.store, deps.log, deps.options);

  router.get("/state-changes", async (req: Request, res: Response, next) => {
    try {
      const parsedAggregates = parseAggregatesQuery(req.query.aggregates);
      if (!parsedAggregates.ok) {
        res.status(400).json({ error: "invalid_aggregates", message: parsedAggregates.message });
        return;
      }

      const parsedLimit = parseLimitQuery(req.query.limit);
      if (!parsedLimit.ok) {
        res.status(400).json({ error: "invalid_limit", message: parsedLimit.message });
        return;
      }

      const rawAfter = req.query.after;
      if (rawAfter !== undefined && typeof rawAfter !== "string") {
        res.status(400).json({ error: "invalid_cursor", message: "after must be a single cursor string" });
        return;
      }
      const after = typeof rawAfter === "string" && rawAfter.trim() !== "" ? rawAfter.trim() : undefined;
      if (after !== undefined && parseStateChangeCursor(after) === null) {
        res.status(400).json({ error: "invalid_cursor", message: "invalid after cursor format" });
        return;
      }

      const result = await feed.query({
        aggregates: parsedAggregates.aggregates,
        after,
        limit: parsedLimit.limit,
      });
      res.status(200).json(result);
    } catch (error) {
      next(error);
    }
  });

  return feed;
}
