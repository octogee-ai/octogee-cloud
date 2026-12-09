import type { OpenClawConfig } from "./core.js";

export interface AuthProfileCredential {
  type: "api_key" | "oauth" | "token";
  provider: string;
  key?: string;
  keyRef?: unknown;
  token?: string;
  tokenRef?: unknown;
  access?: string;
  refresh?: string;
  expires?: number;
  email?: string;
  accountId?: string;
  metadata?: Record<string, string>;
  [key: string]: unknown;
}

export interface AuthProfileStore {
  version: number;
  profiles: Record<string, AuthProfileCredential>;
  order?: Record<string, string[]>;
  lastGood?: Record<string, string>;
  usageStats?: Record<string, unknown>;
}

export declare function updateAuthProfileStoreWithLock(params: {
  agentDir?: string;
  profileId?: string;
  sharedStoreWrite?: boolean;
  stateDir?: string;
  saveOptions?: Record<string, unknown>;
  updater: (store: AuthProfileStore) => boolean;
}): Promise<AuthProfileStore | null>;

export declare function upsertAuthProfileWithLock(params: {
  profileId: string;
  credential: AuthProfileCredential;
  agentDir?: string;
  stateDir?: string;
}): Promise<AuthProfileStore | null>;

export declare function removeProviderAuthProfilesWithLock(params: {
  provider: string;
  agentDir?: string;
  stateDir?: string;
}): Promise<AuthProfileStore | null>;

export type { OpenClawConfig };
