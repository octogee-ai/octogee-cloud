import type { OpenClawConfig } from "./core.js";

export declare function listAgentIds(cfg: OpenClawConfig): string[];
export declare function resolveAgentDir(cfg: OpenClawConfig, agentId: string): string;
export declare function resolveDefaultAgentDir(cfg?: OpenClawConfig): string;
export declare function resolveAgentWorkspaceDir(cfg: OpenClawConfig, agentId: string): string;
export declare function resolveApiKeyForProvider(params: {
  provider: string;
  cfg?: OpenClawConfig;
  profileId?: string;
  preferredProfile?: string;
  store?: Record<string, unknown>;
  agentDir?: string;
  signal?: AbortSignal;
}): Promise<{
  apiKey: string | undefined;
  profileId?: string;
  source: string;
  mode: "api-key" | "oauth" | "token" | "aws-sdk" | "none";
}>;
