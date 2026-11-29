import type pg from "pg";
export declare const platformStateStore: import("../platform-state/store.js").PlatformStateStore;
export declare function subscriptionOwnerLock(pool: pg.Pool): <T>(uid: string, work: () => Promise<T>, contention?: "wait" | "reject") => Promise<T>;
export declare const withSubscriptionOwner: <T>(uid: string, work: () => Promise<T>, contention?: "wait" | "reject") => Promise<T>;
