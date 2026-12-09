import type { OpenClawConfig } from "./core.js";

export type ConfigFileSnapshot = {
  path?: string;
  exists?: boolean;
  raw?: string | null;
  parsed?: unknown;
  resolved?: OpenClawConfig;
  valid?: boolean;
  config?: OpenClawConfig;
  sourceConfig?: OpenClawConfig;
  hash?: string;
  issues?: Array<{ path: string; message: string }>;
  warnings?: Array<{ path: string; message: string }>;
  legacyIssues?: Array<{ path: string; message: string }>;
  [key: string]: unknown;
};

export declare function readConfigFileSnapshot(opts?: {
  observe?: boolean;
}): Promise<ConfigFileSnapshot>;
export declare function resolveAgentWorkspaceDir(cfg: OpenClawConfig, agentId: string): string;
export declare function resolveDefaultAgentId(cfg: OpenClawConfig): string;
export type { OpenClawConfig };
