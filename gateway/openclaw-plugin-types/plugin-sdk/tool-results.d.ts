import type { AgentToolResult } from "./core.js";

export type { AgentToolResult };
export declare function textResult(text: string, details?: unknown): AgentToolResult;
export declare function jsonResult(payload: unknown): AgentToolResult;
