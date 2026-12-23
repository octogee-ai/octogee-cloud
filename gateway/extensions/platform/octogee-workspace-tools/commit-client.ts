import { createHmac } from "node:crypto";
import { WorkspaceToolError } from "./errors.js";

export const DEFAULT_CONTROL_URL = "http://127.0.0.1:3001";
export const COMMIT_PATH = "/internal/workspace/commit";
export const DEFAULT_COMMIT_TIMEOUT_MS = 20_000;

export interface DeletedPath {
  path: string;
  files: number;
}

export interface CommitResult {
  committed: boolean;
  pushed: boolean;
  nothingToCommit: boolean;
  commit: string;
  divertedBlobs: number;
  deleted?: DeletedPath[];
}

const FULL_COMMIT_HASH = /^[0-9a-f]{40}$/u;

/** Minimal structural shape of fetch — keeps the client testable without a real Response. */
export type FetchLike = (
  url: string,
  init?: { method?: string; headers?: Record<string, string>; body?: string; signal?: AbortSignal },
) => Promise<{
  ok: boolean;
  status: number;
  json: () => Promise<unknown>;
  text?: () => Promise<string>;
}>;

export interface CommitClientOptions {
  controlUrl?: string;
  fetchImpl?: FetchLike;
  agentProofSecretProvider?: (agentId: string) => Promise<string | null>;
  now?: () => number;
  timeoutMs?: number;
}

export interface CommitRequest {
  message?: string;
  project?: string;
  completeOnboarding?: boolean;
  deletePaths?: string[];
}

export interface CommitClient {
  commit(agentId: string, slug: string, request?: CommitRequest): Promise<CommitResult>;
}

const CONTROL_ERROR = "control-error" as const;

export function createWorkspaceCommitProofSignature(
  secret: string,
  timestamp: string,
  path: string,
  body: string,
): string {
  return createHmac("sha256", secret)
    .update(`octogee-workspace-commit-v1\n${timestamp}\n${path}\n${body}`)
    .digest("hex");
}

async function agentProofHeaders(
  agentId: string,
  body: string,
  opts: CommitClientOptions,
): Promise<Record<string, string>> {
  let secret: string | null;
  try {
    secret = await opts.agentProofSecretProvider?.(agentId) ?? null;
  } catch (error) {
    throw new WorkspaceToolError(
      CONTROL_ERROR,
      `could not read agent identity proof: ${error instanceof Error ? error.message : String(error)}`,
    );
  }
  if (!secret) throw new WorkspaceToolError(CONTROL_ERROR, "agent identity proof is unavailable");
  const timestamp = Math.trunc((opts.now ?? Date.now)()).toString();
  return {
    "x-octogee-agent-proof-timestamp": timestamp,
    "x-octogee-agent-proof-signature": createWorkspaceCommitProofSignature(
      secret,
      timestamp,
      COMMIT_PATH,
      body,
    ),
  };
}

export function createCommitClient(opts: CommitClientOptions = {}): CommitClient {
  const base = (opts.controlUrl ?? DEFAULT_CONTROL_URL).replace(/\/$/, "");
  const doFetch: FetchLike = opts.fetchImpl ?? (globalThis.fetch as unknown as FetchLike);

  async function commit(agentId: string, slug: string, request: CommitRequest = {}): Promise<CommitResult> {
    const serializedBody = JSON.stringify(commitBody(agentId, slug, request));
    const proofHeaders = await agentProofHeaders(agentId, serializedBody, opts);

    let resp: Awaited<ReturnType<FetchLike>>;
    try {
      resp = await doFetch(`${base}${COMMIT_PATH}`, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          ...proofHeaders,
        },
        body: serializedBody,
        signal: AbortSignal.timeout(opts.timeoutMs ?? DEFAULT_COMMIT_TIMEOUT_MS),
      });
    } catch (err) {
      throw new WorkspaceToolError(
        CONTROL_ERROR,
        `gateway-edge unreachable at ${base}: ${err instanceof Error ? err.message : String(err)}`,
      );
    }

    const parsed = await resp.json().catch(() => undefined);
    if (!resp.ok) {
      throw new WorkspaceToolError(
        CONTROL_ERROR,
        strField(parsed, "error") ?? `workspace commit failed (${resp.status})`,
        strField(parsed, "code"),
        stringArrayField(parsed, "paths"),
      );
    }

    return confirmedResult(parsed, request);
  }

  return { commit };
}

function commitBody(agentId: string, slug: string, request: CommitRequest): Record<string, unknown> {
  const body: Record<string, unknown> = { agentId, slug };
  const message = request.message?.trim();
  if (message) body.message = message;
  if (request.project) body.project = request.project;
  if (request.completeOnboarding) body.completeOnboarding = true;
  if (request.deletePaths !== undefined && !(Array.isArray(request.deletePaths) && request.deletePaths.length === 0)) body.deletePaths = request.deletePaths;
  return body;
}

function confirmedResult(parsed: unknown, request: CommitRequest): CommitResult {
  const result = pushedCommitResult(parsed);
  if (request.deletePaths?.length) {
    const deleted = deletedPathsField(parsed);
    const confirmed = new Set(deleted?.map((entry) => entry.path));
    if (!deleted || !request.deletePaths.every((path) => confirmed.has(path.replace(/\/$/u, "")))) throw new WorkspaceToolError("bad-response", "Other changes were saved, but the delete was not confirmed");
    result.deleted = deleted;
  }
  if (request.completeOnboarding && boolField(parsed, "onboardingComplete") !== true) {
    throw new WorkspaceToolError("bad-response", "Checkpoint pushed, but onboarding completion was not confirmed");
  }
  return result;
}

function pushedCommitResult(parsed: unknown): CommitResult {
  const committed = boolField(parsed, "committed");
  const pushed = boolField(parsed, "pushed");
  const nothingToCommit = boolField(parsed, "nothingToCommit");
  const divertedBlobs = nonNegativeIntegerField(parsed, "divertedBlobs");
  if (committed === undefined || pushed === undefined || nothingToCommit === undefined || divertedBlobs === undefined) {
    throw new WorkspaceToolError("bad-response", "commit endpoint returned an incomplete response");
  }
  if (!pushed) {
    throw new WorkspaceToolError(CONTROL_ERROR, "commit did not reach the remote repository");
  }
  const pushedCommit = strField(parsed, "commit");
  if (pushedCommit === undefined || !FULL_COMMIT_HASH.test(pushedCommit)) {
    throw new WorkspaceToolError("bad-response", "commit endpoint did not name the pushed commit");
  }
  return { committed, pushed, nothingToCommit, commit: pushedCommit, divertedBlobs };
}

function deletedPathsField(source: unknown): DeletedPath[] | undefined {
  const value = (source as Record<string, unknown> | null | undefined)?.deleted;
  if (!Array.isArray(value)) return undefined;
  const deleted: DeletedPath[] = [];
  for (const item of value) {
    const path = strField(item, "path");
    const files = nonNegativeIntegerField(item, "files");
    if (path === undefined || files === undefined) return undefined;
    deleted.push({ path, files });
  }
  return deleted;
}

function strField(source: unknown, key: string): string | undefined {
  const value = (source as Record<string, unknown> | null | undefined)?.[key];
  return typeof value === "string" ? value : undefined;
}

function boolField(source: unknown, key: string): boolean | undefined {
  const value = (source as Record<string, unknown> | null | undefined)?.[key];
  return typeof value === "boolean" ? value : undefined;
}

function nonNegativeIntegerField(source: unknown, key: string): number | undefined {
  const value = (source as Record<string, unknown> | null | undefined)?.[key];
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : undefined;
}

function stringArrayField(source: unknown, key: string): string[] | undefined {
  const value = (source as Record<string, unknown> | null | undefined)?.[key];
  return Array.isArray(value) && value.every((item) => typeof item === "string") ? value : undefined;
}
