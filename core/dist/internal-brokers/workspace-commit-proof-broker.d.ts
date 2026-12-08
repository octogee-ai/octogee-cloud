import type { Request } from "express";
import { type CheckoutRepository } from "@octogee/shared/types/project";
export interface WorkspaceCommitProofTarget {
    agentId: string;
    slug: string;
    project: string | null;
}
export declare class WorkspaceCommitProofBrokerError extends Error {
    readonly status: number;
    constructor(status: number, message: string);
}
export declare function verifyWorkspaceCommitProofViaBroker(req: Request, target: WorkspaceCommitProofTarget, env?: Record<string, string | undefined>): Promise<CheckoutRepository | null>;
