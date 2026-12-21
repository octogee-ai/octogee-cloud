import type { OpenClawConfig } from "./core.js";

export declare function listAgentIds(cfg: OpenClawConfig): string[];
export declare function resolveAgentDir(cfg: OpenClawConfig, agentId: string): string;
export declare function resolveDefaultAgentId(cfg: OpenClawConfig): string;
