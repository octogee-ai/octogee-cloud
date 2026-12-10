import type { WatchAggregate, WatchCursor, WatchListener, WatchSubscription } from "../store.js";
import { type NotificationTiming } from "./notifications.js";
import type { PostgresContext } from "./session.js";
import type { PostgresWatchSource } from "./watch-sources.js";
export interface PostgresWatchTiming {
    readonly pollIntervalMs: number;
    readonly initialRetryDelayMs: number;
    readonly maxRetryDelayMs: number;
}
export declare const DEFAULT_WATCH_TIMING: PostgresWatchTiming;
export interface WatchNotificationSource {
    subscribe(aggregate: string, wake: () => void, channel?: string): () => void;
}
export declare class PostgresListenMultiplexer implements WatchNotificationSource {
    private readonly context;
    private readonly timing;
    private client;
    private connecting;
    private reconnectTimer;
    private reconnectDelayMs;
    private closed;
    private readonly released;
    private readonly channels;
    private readonly listenedChannels;
    constructor(context: PostgresContext, timing: NotificationTiming);
    subscribe(aggregate: string, wake: () => void, channel?: string): () => void;
    close(): Promise<void>;
    private ensureConnected;
    private release;
    private listenChannel;
    private connect;
    private onNotification;
    private wakeChannel;
    private wakeAll;
    private drop;
    private scheduleReconnect;
    private disconnect;
}
export interface PostgresWatchOptions {
    readonly context: PostgresContext;
    readonly notifications?: WatchNotificationSource;
    readonly multiplexer?: PostgresListenMultiplexer;
    readonly channel?: string;
    readonly timing: PostgresWatchTiming;
    readonly resumeFrom?: WatchCursor;
    readonly onSettled: () => void;
}
export declare function watchPostgres<A extends WatchAggregate>(source: PostgresWatchSource<A>, listener: WatchListener<A>, options: PostgresWatchOptions): WatchSubscription;
