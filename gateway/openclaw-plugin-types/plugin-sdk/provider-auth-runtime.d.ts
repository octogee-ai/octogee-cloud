import type { OpenClawConfig } from "./core.js";

export interface ResolvedProviderAuth {
  apiKey?: string;
  profileId?: string;
  source: string;
  mode: "api-key" | "oauth" | "token" | "aws-sdk";
}

export declare function resolveApiKeyForProvider(params: {
  provider: string;
  cfg?: OpenClawConfig;
  profileId?: string;
  preferredProfile?: string;
  store?: Record<string, unknown>;
  agentDir?: string;
  signal?: AbortSignal;
}): Promise<ResolvedProviderAuth>;
