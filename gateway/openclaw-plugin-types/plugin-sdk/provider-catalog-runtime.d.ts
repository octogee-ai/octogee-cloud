import type { OpenClawConfig } from "./core.js";

export interface ResolvedPluginProvider {
  id: string;
  label?: string;
  aliases?: string[];
  [key: string]: unknown;
}

export declare function resolvePluginProviders(params: {
  config?: OpenClawConfig;
  workspaceDir?: string;
  env?: NodeJS.ProcessEnv;
  bundledProviderAllowlistCompat?: boolean;
  bundledProviderVitestCompat?: boolean;
  onlyPluginIds?: string[];
  activate?: boolean;
  cache?: boolean;
  mode?: "runtime" | "setup";
}): ResolvedPluginProvider[];

export declare function isPluginProvidersLoadInFlight(): boolean;
