import type { GitHostNaming, ManagedGitHost } from "./types.js";
export interface GiteaGitHostConfig {
    apiBaseUrl: string;
    token: () => string;
    adminBasicAuth?: () => {
        username: string;
        password: string;
    } | null;
    fetch?: typeof fetch;
    log?: (message: string) => void;
}
export interface GiteaHttpToken {
    readonly username: string;
    readonly token: string;
    readonly authorizationHeader: string;
    readonly remoteBaseUrl: string;
    readonly expiresAt: number;
}
export interface IssueGiteaHttpTokenOptions {
    readonly gatewayId: string;
    readonly ttlMs?: number;
    readonly scopes?: readonly string[];
    readonly now?: number;
    readonly signal?: AbortSignal;
}
export interface GiteaGitHost extends ManagedGitHost {
    readonly provider: "gitea";
    primaryKey(workspaceSlug: string): Promise<string | null>;
    issueHttpToken(workspaceSlug: string, opts: IssueGiteaHttpTokenOptions): Promise<GiteaHttpToken>;
}
export declare const giteaNaming: GitHostNaming;
export declare function createGiteaGitHost(config: GiteaGitHostConfig): GiteaGitHost;
