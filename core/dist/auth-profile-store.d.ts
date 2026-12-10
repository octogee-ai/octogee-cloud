export { AgentDatabaseNotInitializedError, resolveAuthDbPath, SHARED_MAIN_AGENT_ID } from "./auth-profile-sqlite.js";
export interface ProviderAuthLockUpdater {
    (params: {
        agentDir?: string;
        updater: (store: Record<string, unknown>) => boolean;
    }): Promise<unknown | null>;
}
export interface AuthProfileRuntimeAdapter {
    readStore?: (agentDir: string) => Promise<unknown | null>;
    readState?: (agentDir: string) => Promise<unknown | null>;
    writeStore?: (agentDir: string, payload: unknown) => Promise<void>;
    deleteStore?: (agentDir: string) => Promise<void>;
    updateAuthProfileStoreWithLock?: ProviderAuthLockUpdater;
}
export interface AuthProfileStoreOptions {
    runtime?: AuthProfileRuntimeAdapter;
}
export declare function configureAuthProfileRuntime(adapter: AuthProfileRuntimeAdapter | null): void;
export declare function createProviderAuthSdkAdapter(sdk: {
    updateAuthProfileStoreWithLock: ProviderAuthLockUpdater;
    loadAuthProfileStore?: (agentDir?: string) => unknown | Promise<unknown>;
}): AuthProfileRuntimeAdapter;
export declare function sharedAuthStoreUsable(openclawDir: string): Promise<boolean>;
export declare function readAuthProfileStore(agentDir: string, options?: AuthProfileStoreOptions): Promise<unknown | null>;
export declare function readAuthProfileState(agentDir: string, options?: AuthProfileStoreOptions): Promise<unknown | null>;
export declare function writeAuthProfileStore(agentDir: string, payload: unknown, options?: AuthProfileStoreOptions): Promise<void>;
export declare function deleteAuthProfileStore(agentDir: string, options?: AuthProfileStoreOptions): Promise<void>;
