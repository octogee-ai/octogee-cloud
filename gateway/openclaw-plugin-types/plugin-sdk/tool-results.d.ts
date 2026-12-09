import type { AgentToolResult } from "./core.js";

export type { AgentToolResult };
export declare function textResult<TDetails>(text: string, details: TDetails): AgentToolResult<TDetails>;
export declare function jsonResult<TDetails>(payload: TDetails): AgentToolResult<TDetails>;
