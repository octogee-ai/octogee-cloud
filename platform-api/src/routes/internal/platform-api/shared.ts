import type { NextFunction, Request, Response } from "express";
import {
  AlreadyExistsError,
  ContentionExhaustedError,
  FenceMismatchError,
  MalformedRecordError,
  MissingRecordError,
  UnsupportedOperationError,
  type PlatformStateRepositories,
  type PlatformStateStore,
  type TimeInput,
} from "@octogee/core/platform-state";
import type { authorizeChannel } from "@octogee/core/channels/channel-session-authorization";
import type { scheduleUserSelfDeletion } from "@octogee/core/admin-fleet-router";
import type { getFreshAccessTokenFromStore } from "@octogee/core/connectors/connector-tokens";
import type { githubListRepos } from "@octogee/core/git-host/github";
import type { giteaApi } from "@octogee/core/git-host/gitea-client";
import type { createProjectForActor } from "../../../lib/project-create-service.js";
import type {
  provisionProjectAgent,
  retireProjectAgentForDeletion,
} from "../../../lib/project-agent-service.js";
import type {
  deliverProjectAgentOnboarding,
  queueProjectHandoff,
} from "../../../lib/project-agent-onboarding.js";
import type {
  postGatewayModelCredentialSync,
  triggerGatewayModelCredentialSync,
} from "../../../lib/byot-sync-trigger.js";
import type { mmApi, mmUploadAvatarBuffer } from "../../../lib/mattermost.js";
import type {
  retireStoredChannel,
  setStoredChannelArchived,
} from "../../../lib/channel-lifecycle.js";
import type { deleteProjectRepo } from "../../projects/provisioning.js";
import type { deleteProjectPlatformState } from "../../../lib/project-platform-state.js";
import type { gitHost } from "../../../lib/git-host.js";
import type {
  addComment,
  createIssue,
  getIssueDetail,
  listIssues,
  listLabels,
  moveIssue,
  updateIssue,
} from "../../../lib/issues.js";

export interface PlatformStateApiDeps {
  readonly store: PlatformStateRepositories;
  readonly authorizeChannel?: typeof authorizeChannel;
  readonly scheduleUserSelfDeletion?: typeof scheduleUserSelfDeletion;
  readonly suspendAuthUser?: (uid: string) => Promise<void>;
  readonly revokeConnectorGrantsForUser?: (uid: string) => Promise<void>;
  readonly listGithubReposForOwner?: (uid: string, builderSlug: string) => Promise<Awaited<ReturnType<typeof githubListRepos>> | null>;
  readonly getFreshAccessToken?: typeof getFreshAccessTokenFromStore;
  readonly triggerByotSync?: typeof triggerGatewayModelCredentialSync;
  readonly postByotSync?: typeof postGatewayModelCredentialSync;
  readonly mmApi?: typeof mmApi;
  readonly mmUploadAvatarBuffer?: typeof mmUploadAvatarBuffer;
  readonly giteaApi?: typeof giteaApi;
  readonly giteaFetchArchive?: (input: {
    org: string;
    repo: string;
    ref: string;
    format: "tar.gz" | "zip" | "bundle";
  }) => Promise<{ status: number; contentType: string; body: Buffer } | null>;
  readonly writeGiteaFile?: (input: {
    sudoUser: string;
    org: string;
    repo: string;
    path: string;
    content: string;
    message: string;
    branch?: string;
    sha?: string;
  }) => Promise<{ path: string; sha: string | null }>;
  readonly gitHost?: typeof gitHost;
  readonly createProjectForActor?: typeof createProjectForActor;
  readonly provisionProjectAgent?: typeof provisionProjectAgent;
  readonly retireProjectAgentForDeletion?: typeof retireProjectAgentForDeletion;
  readonly queueProjectHandoff?: typeof queueProjectHandoff;
  readonly deliverProjectAgentOnboarding?: typeof deliverProjectAgentOnboarding;
  readonly retireStoredChannel?: typeof retireStoredChannel;
  readonly setStoredChannelArchived?: typeof setStoredChannelArchived;
  readonly deleteProjectRepo?: typeof deleteProjectRepo;
  readonly deleteProjectPlatformState?: typeof deleteProjectPlatformState;
  readonly issues?: {
    readonly listIssues: typeof listIssues;
    readonly listLabels: typeof listLabels;
    readonly getIssueDetail: typeof getIssueDetail;
    readonly createIssue: typeof createIssue;
    readonly updateIssue: typeof updateIssue;
    readonly moveIssue: typeof moveIssue;
    readonly addComment: typeof addComment;
  };
  readonly now?: () => number;
}

export const ERR_NOT_FOUND = "not_found";
export const ERR_FORBIDDEN = "forbidden";
export const MAX_AVATAR_BYTES = 5 * 1024 * 1024;
export const MM_ID_RE = /^[a-z0-9]{26}$/u;
export const MM_USERNAME_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/u;
export const MM_CHANNEL_NAME_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/u;
export const GIT_REF_RE = /^[A-Za-z0-9._/-]{1,255}$/u;
export const GITEA_USERNAME_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/u;
export const GITEA_REPO_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$/u;

export function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

export function param(req: Request, name: string): string {
  const value = req.params[name];
  return Array.isArray(value) ? (value[0] ?? "") : (value ?? "");
}

export function queryString(req: Request, name: string): string | undefined {
  const value = req.query[name];
  if (typeof value === "string") {
    const trimmed = value.trim();
    return trimmed.length > 0 ? trimmed : undefined;
  }
  return undefined;
}

export function isNonEmptyString(value: unknown): value is string {
  return typeof value === "string" && value.trim().length > 0;
}

export function isNullableString(value: unknown): value is string | null {
  return value === null || typeof value === "string";
}

export function isNullableBoolean(value: unknown): value is boolean | null {
  return value === null || typeof value === "boolean";
}

export function isNullableNumber(value: unknown): value is number | null {
  return value === null || (typeof value === "number" && Number.isFinite(value));
}

export function isClearField(value: unknown): value is { readonly clear: true } {
  return isPlainObject(value) && value.clear === true;
}

export function isSafeUid(value: unknown): value is string {
  return typeof value === "string" && value.length > 0 && value.length <= 128 && !value.includes("/");
}

export function isValidMmId(value: unknown): value is string {
  return typeof value === "string" && MM_ID_RE.test(value);
}

export function isValidGitRef(value: unknown): value is string {
  if (typeof value !== "string" || !GIT_REF_RE.test(value)) return false;
  if (value.startsWith("/") || value.endsWith("/") || value.includes("//")) return false;
  return !value.split("/").some((segment) => segment === "." || segment === ".." || segment.includes(".."));
}

export function parseNullableTimeInput(
  value: unknown,
  defaultValue: TimeInput | null,
): TimeInput | null | undefined {
  if (value === undefined) return defaultValue;
  if (value === null) return null;
  if (typeof value === "number" && Number.isFinite(value)) return value;
  if (isPlainObject(value) && value.serverNow === true) return { serverNow: true };
  return undefined;
}

export function parseMemberJoinedAt(value: unknown): TimeInput | null | undefined {
  if (value === undefined) return { serverNow: true };
  if (isNullableNumber(value)) return value;
  return undefined;
}

export function decodeBase64Payload(raw: unknown, maxBytes: number): Buffer | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  if (!trimmed || !/^[A-Za-z0-9+/]*={0,2}$/u.test(trimmed)) return null;
  const buffer = Buffer.from(trimmed, "base64");
  if (buffer.length === 0 || buffer.length > maxBytes) return null;
  return buffer;
}

export function isNotFoundError(error: unknown): boolean {
  const status = typeof error === "object" && error !== null
    ? (error as { status?: unknown }).status
    : undefined;
  if (status === 404) return true;
  const message = error instanceof Error ? error.message : String(error);
  return /\b404\b/u.test(message) || message.includes("not_found");
}

export function hasTransactionSupport(store: PlatformStateRepositories): store is PlatformStateStore {
  return typeof (store as Partial<PlatformStateStore>).transaction === "function";
}

export function requireProductApiActor(req: Request, res: Response, next: NextFunction): void {
  const bound = req.boundTenant;
  if (bound?.kind === "platform" && bound.actor === "product-api") {
    next();
    return;
  }
  res.status(403).json({
    error: "forbidden: route requires product-api platform actor",
    code: "product-api-only",
  });
}

export function handleStoreError(error: unknown, res: Response, next: NextFunction): void {
  if (error instanceof MissingRecordError) {
    res.status(404).json({ error: ERR_NOT_FOUND, message: error.message });
    return;
  }
  if (error instanceof AlreadyExistsError) {
    res.status(409).json({ error: "already_exists", message: error.message });
    return;
  }
  if (error instanceof FenceMismatchError) {
    res.status(409).json({ error: "fence_mismatch", message: error.message });
    return;
  }
  if (error instanceof MalformedRecordError) {
    res.status(400).json({ error: "malformed_record", message: error.message });
    return;
  }
  if (error instanceof UnsupportedOperationError) {
    res.status(501).json({ error: "unsupported_operation", message: error.message });
    return;
  }
  if (error instanceof ContentionExhaustedError) {
    res.status(503).json({ error: "contention_exhausted", message: error.message });
    return;
  }
  next(error);
}

export function asyncRoute(
  handler: (req: Request, res: Response) => Promise<void>,
): (req: Request, res: Response, next: NextFunction) => void {
  return (req, res, next) => {
    handler(req, res).catch((error: unknown) => handleStoreError(error, res, next));
  };
}
