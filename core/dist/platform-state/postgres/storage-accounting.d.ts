import { type WorkspaceStorageAccounting } from "../storage-accounting.js";
import type { PostgresSession } from "./session.js";
export declare function createPostgresStorageAccountingRepository(session: PostgresSession): WorkspaceStorageAccounting;
