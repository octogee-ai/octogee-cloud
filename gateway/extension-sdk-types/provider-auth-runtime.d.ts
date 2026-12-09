import type { OpenClawConfig } from "./core.js";
import type { AuthProfileStore } from "./provider-auth.js";

export type ResolvedProviderAuth = {
  apiKey: string | undefined;
  profileId?: string;
  source: string;
  mode: "api-key" | "oauth" | "token" | "aws-sdk" | "none";
};

export declare function resolveApiKeyForProvider(params: {
  provider: string;
  cfg?: OpenClawConfig;
  profileId?: string;
  preferredProfile?: string;
  store?: AuthProfileStore;
  agentDir?: string;
  workspaceDir?: string;
  signal?: AbortSignal;
}): Promise<ResolvedProviderAuth>;
