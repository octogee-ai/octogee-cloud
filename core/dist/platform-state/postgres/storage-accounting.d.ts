import { type WorkspaceStorageAccounting } from "../storage-accounting.js";
import type { PostgresSession } from "./session.js";
export declare const DEFAULT_STORAGE_RESERVATION_TTL_MS: number;
export interface PostgresStorageAccountingOptions {
    readonly pendingTtlMs?: number;
    readonly now?: () => number;
}
export declare function createPostgresStorageAccountingRepository(session: PostgresSession, options?: PostgresStorageAccountingOptions): WorkspaceStorageAccounting;
