import type { OpenClawConfig } from "./core.js";

export type SecretInputRef = {
  source: "env" | "file" | "exec" | "store";
  provider: string;
  id: string;
};

export type ApiKeyCredential = {
  type: "api_key";
  provider: string;
  key?: string;
  keyRef?: SecretInputRef;
  email?: string;
  metadata?: Record<string, string>;
};

export type TokenCredential = {
  type: "token";
  provider: string;
  token?: string;
  tokenRef?: SecretInputRef;
  expires?: number;
  email?: string;
};

export type OAuthCredential = {
  type: "oauth";
  provider: string;
  access: string;
  refresh: string;
  expires: number;
  email?: string;
  [key: string]: unknown;
};

export type AuthProfileCredential = ApiKeyCredential | TokenCredential | OAuthCredential;

export type AuthProfileStore = {
  version: number;
  profiles: Record<string, AuthProfileCredential>;
  order?: Record<string, string[]>;
  lastGood?: Record<string, string>;
  usageStats?: Record<string, Record<string, unknown>>;
};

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
