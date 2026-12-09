import { BackendFailureError, isPlatformStateError } from "../errors.js";
import { CHANGE_CHANNEL, ChangeNotifications } from "./notifications.js";
import { SqlParameters } from "./sql.js";
import { withReadSnapshot } from "./transaction.js";
export const DEFAULT_WATCH_TIMING = {
    pollIntervalMs: 2_000,
    initialRetryDelayMs: 250,
    maxRetryDelayMs: 30_000,
};
const CHANNEL_NAME = /^[a-z_][a-z0-9_]*$/i;
export class PostgresListenMultiplexer {
    context;
    timing;
    client = null;
    connecting = null;
    reconnectTimer = null;
    reconnectDelayMs;
    closed = false;
    released = new WeakSet();
    channels = new Map();
    listenedChannels = new Set();
    constructor(context, timing) {
        this.context = context;
        this.timing = timing;
        this.reconnectDelayMs = timing.initialReconnectDelayMs;
    }
    subscribe(aggregate, wake, channel = CHANGE_CHANNEL) {
        if (!CHANNEL_NAME.test(channel)) {
            throw new Error(`Invalid PostgreSQL LISTEN channel: ${channel}`);
        }
        let channelMap = this.channels.get(channel);
        const isNewChannel = channelMap === undefined;
        if (channelMap === undefined) {
            channelMap = new Map();
            this.channels.set(channel, channelMap);
        }
        const wakes = channelMap.get(aggregate) ?? new Set();
        wakes.add(wake);
        channelMap.set(aggregate, wakes);
        if (isNewChannel && this.client !== null && !this.listenedChannels.has(channel)) {
            void this.listenChannel(this.client, channel);
        }
        else {
            this.ensureConnected();
        }
        return () => {
            wakes.delete(wake);
            if (wakes.size === 0)
                channelMap.delete(aggregate);
            if (channelMap.size === 0) {
                this.channels.delete(channel);
                if (this.client !== null && this.listenedChannels.delete(channel) && this.channels.size > 0) {
                    void this.client.query(`UNLISTEN ${channel}`).catch(() => undefined);
                }
            }
            if (this.channels.size === 0)
                this.disconnect();
        };
    }
    async close() {
        this.closed = true;
        this.channels.clear();
        this.listenedChannels.clear();
        await this.connecting;
        this.disconnect();
    }
    ensureConnected() {
        if (this.closed || this.client !== null || this.connecting !== null || this.reconnectTimer !== null)
            return;
        this.connecting = this.connect().finally(() => {
            this.connecting = null;
        });
    }
    release(client, reason) {
        if (this.released.has(client))
            return;
        this.released.add(client);
        client.release(reason);
    }
    async listenChannel(client, channel) {
        try {
            await client.query(`LISTEN ${channel}`);
            if (this.client !== client)
                return;
            if (this.closed || !this.channels.has(channel)) {
                await client.query(`UNLISTEN ${channel}`).catch(() => undefined);
                return;
            }
            this.listenedChannels.add(channel);
            this.wakeChannel(channel);
        }
        catch (error) {
            this.drop(client, error instanceof Error ? error : new Error(String(error)));
        }
    }
    async connect() {
        let client;
        try {
            client = await this.context.pool.connect();
            const connected = client;
            connected.on("notification", (message) => this.onNotification(message));
            connected.on("error", (error) => this.drop(connected, error));
            connected.on("end", () => this.drop(connected, new Error("change notification connection ended")));
            const initialChannels = [...this.channels.keys()];
            for (const channel of initialChannels) {
                await connected.query(`LISTEN ${channel}`);
            }
            if (this.closed || this.channels.size === 0) {
                this.release(connected, true);
                return;
            }
            this.client = connected;
            this.listenedChannels.clear();
            for (const channel of initialChannels)
                this.listenedChannels.add(channel);
            for (const channel of this.channels.keys()) {
                if (!this.listenedChannels.has(channel)) {
                    await connected.query(`LISTEN ${channel}`);
                    this.listenedChannels.add(channel);
                }
            }
            this.reconnectDelayMs = this.timing.initialReconnectDelayMs;
            this.wakeAll();
        }
        catch (error) {
            if (client !== undefined)
                this.release(client, error instanceof Error ? error : true);
            this.context.logger.warn("platform state change notifications unavailable; watchers poll until they return", { error });
            this.scheduleReconnect();
        }
    }
    onNotification(message) {
        const channelMap = this.channels.get(message.channel);
        if (channelMap === undefined)
            return;
        const wakes = message.payload === undefined ? undefined : channelMap.get(message.payload);
        for (const wake of wakes ?? [])
            wake();
    }
    wakeChannel(channel) {
        const channelMap = this.channels.get(channel);
        if (channelMap === undefined)
            return;
        for (const wakes of channelMap.values()) {
            for (const wake of wakes)
                wake();
        }
    }
    wakeAll() {
        for (const channelMap of this.channels.values()) {
            for (const wakes of channelMap.values()) {
                for (const wake of wakes)
                    wake();
            }
        }
    }
    drop(client, error) {
        if (this.client !== client)
            return;
        this.client = null;
        this.listenedChannels.clear();
        this.release(client, error);
        this.context.logger.warn("platform state change notification connection lost; watchers poll until it returns", { error });
        this.wakeAll();
        this.scheduleReconnect();
    }
    scheduleReconnect() {
        if (this.closed || this.channels.size === 0 || this.reconnectTimer !== null)
            return;
        const delay = this.reconnectDelayMs;
        this.reconnectDelayMs = Math.min(delay * 2, this.timing.maxReconnectDelayMs);
        this.reconnectTimer = setTimeout(() => {
            this.reconnectTimer = null;
            this.ensureConnected();
        }, delay);
    }
    disconnect() {
        if (this.reconnectTimer !== null)
            clearTimeout(this.reconnectTimer);
        this.reconnectTimer = null;
        this.listenedChannels.clear();
        const client = this.client;
        this.client = null;
        if (client !== null)
            this.release(client, true);
    }
}
const poolMultiplexers = new WeakMap();
function notificationTimingFrom(notifications, watchTiming) {
    const candidate = notifications?.timing;
    if (candidate !== undefined &&
        typeof candidate.initialReconnectDelayMs === "number" &&
        typeof candidate.maxReconnectDelayMs === "number") {
        return {
            initialReconnectDelayMs: candidate.initialReconnectDelayMs,
            maxReconnectDelayMs: candidate.maxReconnectDelayMs,
        };
    }
    return {
        initialReconnectDelayMs: watchTiming.initialRetryDelayMs,
        maxReconnectDelayMs: watchTiming.maxRetryDelayMs,
    };
}
function subscribeToPoolMultiplexer(options, aggregate, wake) {
    if (options.multiplexer !== undefined) {
        return options.multiplexer.subscribe(aggregate, wake, options.channel);
    }
    if (options.notifications !== undefined && !(options.notifications instanceof ChangeNotifications)) {
        return options.notifications.subscribe(aggregate, wake, options.channel);
    }
    const pool = options.context.pool;
    let entry = poolMultiplexers.get(pool);
    if (entry === undefined) {
        entry = {
            multiplexer: new PostgresListenMultiplexer(options.context, notificationTimingFrom(options.notifications, options.timing)),
            refs: 0,
        };
        poolMultiplexers.set(pool, entry);
    }
    entry.refs += 1;
    const activeEntry = entry;
    const unsubscribe = activeEntry.multiplexer.subscribe(aggregate, wake, options.channel);
    let released = false;
    return () => {
        if (released)
            return;
        released = true;
        unsubscribe();
        activeEntry.refs -= 1;
        if (activeEntry.refs === 0 && poolMultiplexers.get(pool) === activeEntry) {
            poolMultiplexers.delete(pool);
        }
    };
}
const XID8_TEXT = /^\d{1,20}$/;
const XID8_MAX = 2n ** 64n - 1n;
const HORIZON = "SELECT pg_snapshot_xmin(pg_current_snapshot()) AS horizon";
class ListenerFailure {
    cause;
    constructor(cause) {
        this.cause = cause;
    }
}
class PostgresWatch {
    source;
    listener;
    options;
    closed;
    resolveClosed;
    rejectClosed;
    stopping = false;
    known = new Map();
    cursor = null;
    resumeFrom;
    snapshotDelivered = false;
    pendingResync = null;
    notified = false;
    wake = null;
    retryDelayMs;
    unsubscribe;
    constructor(source, listener, options) {
        this.source = source;
        this.listener = listener;
        this.options = options;
        this.resumeFrom = options.resumeFrom;
        this.retryDelayMs = options.timing.initialRetryDelayMs;
        this.closed = new Promise((resolve, reject) => {
            this.resolveClosed = resolve;
            this.rejectClosed = reject;
        });
        this.unsubscribe = subscribeToPoolMultiplexer(options, source.aggregate, () => this.notify());
        void this.run();
    }
    close() {
        this.stopping = true;
        this.notify();
        return this.closed;
    }
    notify() {
        const wake = this.wake;
        this.wake = null;
        if (wake === null)
            this.notified = true;
        else
            wake();
    }
    sleep(ms) {
        if (this.notified || this.stopping) {
            this.notified = false;
            return Promise.resolve();
        }
        return new Promise((resolve) => {
            const timer = setTimeout(() => {
                this.wake = null;
                resolve();
            }, ms);
            this.wake = () => {
                clearTimeout(timer);
                resolve();
            };
        });
    }
    async step() {
        try {
            if (this.cursor === null)
                await this.snapshot();
            else
                await this.poll();
            this.retryDelayMs = this.options.timing.initialRetryDelayMs;
            return this.cursor === null ? null : this.options.timing.pollIntervalMs;
        }
        catch (error) {
            if (error instanceof ListenerFailure)
                throw error;
            if (this.stopping)
                return null;
            await this.report(new BackendFailureError("postgresql", this.source.operation, { cause: error }));
            if (this.snapshotDelivered) {
                this.pendingResync = "backend-restart";
                this.cursor = null;
            }
            const delay = this.retryDelayMs;
            this.retryDelayMs = Math.min(delay * 2, this.options.timing.maxRetryDelayMs);
            return delay;
        }
    }
    async run() {
        let failure = null;
        try {
            while (!this.stopping) {
                const delay = await this.step();
                if (delay !== null)
                    await this.sleep(delay);
            }
        }
        catch (error) {
            failure = { error: error instanceof ListenerFailure ? error.cause : error };
        }
        finally {
            this.stopping = true;
            this.wake = null;
            this.unsubscribe();
            this.options.onSettled();
            if (failure === null)
                this.resolveClosed();
            else
                this.rejectClosed(failure.error);
        }
    }
    async deliver(event) {
        if (this.stopping)
            return;
        try {
            await this.listener.onEvent(event);
        }
        catch (error) {
            throw new ListenerFailure(error);
        }
    }
    async report(error) {
        if (this.stopping)
            return;
        try {
            this.listener.onError(error);
        }
        catch (listenerError) {
            throw new ListenerFailure(listenerError);
        }
    }
    async decodeRows(rows) {
        const records = new Map();
        for (const row of rows) {
            try {
                records.set(this.source.keyOf(row), this.source.decode(row));
            }
            catch (error) {
                if (!isPlatformStateError(error))
                    throw error;
                await this.report(error);
            }
        }
        return records;
    }
    async resumeCheck(query, resumeFrom) {
        if (resumeFrom === undefined)
            return null;
        if (!XID8_TEXT.test(resumeFrom) || BigInt(resumeFrom) > XID8_MAX)
            return "cursor-expired";
        const [state] = await query(`SELECT s.horizon < $1::xid8 AS ahead,
              COALESCE((SELECT purged_through >= $1::xid8 FROM $schema.change_log_retention), false) AS expired
         FROM (${HORIZON}) s`, [resumeFrom]);
        if (state.expired === true)
            return "cursor-expired";
        if (state.ahead === true)
            return "backend-restart";
        return null;
    }
    async snapshot() {
        const resumeFrom = this.resumeFrom;
        const read = await withReadSnapshot(this.options.context, this.source.operation, async (query) => {
            const [head] = await query(`SELECT horizon::text AS horizon FROM (${HORIZON}) s`);
            const resync = await this.resumeCheck(query, resumeFrom);
            const parameters = new SqlParameters();
            const rows = await query(this.source.selectAll(parameters), parameters.values);
            return { horizon: head.horizon, resync, rows };
        });
        this.resumeFrom = undefined;
        const records = await this.decodeRows(read.rows);
        const resync = this.pendingResync ?? read.resync;
        this.pendingResync = null;
        if (resync !== null)
            await this.deliver({ kind: "resync", reason: resync });
        this.known = new Map([...records].map(([key, record]) => [key, JSON.stringify(record)]));
        this.cursor = read.horizon;
        this.snapshotDelivered = true;
        await this.deliver({ kind: "snapshot", records: [...records.values()], cursor: read.horizon });
    }
    candidateKeys(entries) {
        const keys = [];
        const seen = new Set();
        for (const entry of entries) {
            const key = entry.record_key;
            if (seen.has(key))
                continue;
            const filterKeys = JSON.parse(entry.filter_keys);
            if (!this.known.has(key) && !this.source.mayMatch(filterKeys))
                continue;
            seen.add(key);
            keys.push(key);
        }
        return keys;
    }
    async poll() {
        const cursor = this.cursor;
        const result = await withReadSnapshot(this.options.context, this.source.operation, async (query) => {
            const [head] = await query(`SELECT s.horizon::text AS horizon,
                s.horizon < $1::xid8 AS regressed,
                COALESCE((SELECT purged_through >= $1::xid8 FROM $schema.change_log_retention), false) AS expired
           FROM (${HORIZON}) s`, [cursor]);
            if (head.expired === true)
                return { resync: "cursor-expired" };
            if (head.regressed === true)
                return { resync: "backend-restart" };
            const horizon = head.horizon;
            if (horizon === cursor)
                return { horizon, keys: [], rows: [] };
            const entries = await query(`SELECT record_key, filter_keys FROM $schema.change_log
          WHERE aggregate = $1::text AND txid >= $2::xid8 AND txid < $3::xid8
          ORDER BY txid, seq`, [this.source.aggregate, cursor, horizon]);
            const keys = this.candidateKeys(entries);
            if (keys.length === 0)
                return { horizon, keys, rows: [] };
            const parameters = new SqlParameters();
            return { horizon, keys, rows: await query(this.source.selectKeys(keys, parameters), parameters.values) };
        });
        if (result.resync !== undefined) {
            this.pendingResync = result.resync;
            this.cursor = null;
            return;
        }
        const current = await this.decodeRows(result.rows ?? []);
        const changes = [];
        for (const key of result.keys ?? []) {
            const record = current.get(key);
            if (record !== undefined) {
                const state = JSON.stringify(record);
                if (this.known.get(key) === state)
                    continue;
                changes.push({ type: this.known.has(key) ? "modified" : "added", key, record });
                this.known.set(key, state);
            }
            else if (this.known.delete(key)) {
                changes.push({ type: "removed", key, record: null });
            }
        }
        const horizon = result.horizon;
        this.cursor = horizon;
        if (changes.length > 0)
            await this.deliver({ kind: "changes", changes, cursor: horizon });
    }
}
export function watchPostgres(source, listener, options) {
    return new PostgresWatch(source, listener, options);
}
