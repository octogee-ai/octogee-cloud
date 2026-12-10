import { Router, type Request, type Response } from "express";

import { githubCheckpointBranch } from "@octogee/shared/types/project";
import { isValidProjectId, isValidUsername } from "@octogee/shared/types/identity";
import {
  defaultProjectRecipe,
  isProjectRecipeId,
  PROJECT_RECIPE_IDS,
  type ProjectRecipeId,
} from "@octogee/shared/types/project";
import {
  configuredUserBootstrapAllowed,
} from "@octogee/core/gateway-live-release";
import {
  gatewayKeyOwnerId,
  systemConfigRepoName,
  workspaceRepoName,
} from "@octogee/core/gitea-naming";
import type { PlatformUserRecord } from "@octogee/core/platform-state";
import { platformStateStore } from "@octogee/core/identity/platform-state-store";
import { readHeldBuilderGitAccess } from "../fleet-broker/fresh-runtime-stores.js";
import { gitHost, issueScopedGiteaHttpToken } from "../../lib/git-host.js";
import { projectStarterFilesProblem, type ProjectStarterFile } from "../../lib/project-starter-files.js";
import { requireInternalServiceAuth } from "@octogee/core/http/auth";
import { logger } from "@octogee/core/http/logging";
import {
  deleteProjectGiteaRepo,
  ensureProjectGiteaRepo,
  ProjectRepoProvisioningError,
} from "../projects/provisioning.js";
import {
  respondProvisioningNotReady,
  respondProvisioningPending,
  routeBudget,
  type ProvisioningGitRepository,
  type ProvisioningServiceReader,
  type RouteBudget,
} from "../fleet-broker/index.js";

export const HELD_KEY_READ_TIMEOUT_MS = 5_000;
export const SERVICE_HELD_KEY_BUDGET_MS = 20_000;

function isSshPublicKey(value: unknown): value is string {
  return (
    typeof value === "string" &&
    value.length > 0 &&
    value.length <= 8192 &&
    /^(ssh-(ed25519|rsa)|ecdsa-sha2-nistp\d+) /.test(value.trim())
  );
}

function isLegacySshKeyCompatEnabled(allowLegacySshKeyCompat?: boolean): boolean {
  if (allowLegacySshKeyCompat !== undefined) return allowLegacySshKeyCompat;
  return process.env.GITEA_LEGACY_SSH_KEY_COMPAT?.trim().toLowerCase() !== "false";
}

function validSlug(res: Response, slug: unknown): slug is string {
  if (isValidUsername(slug)) return true;
  res.status(400).json({ error: "slug must be a valid workspace username" });
  return false;
}

function validRepoName(value: unknown): value is string {
  return (
    value === workspaceRepoName() ||
    value === systemConfigRepoName() ||
    isValidProjectId(value)
  );
}

interface ProjectRepoProvisionRequest {
  workspaceId: string;
  slug: string;
  name: string;
  tagline: string;
  projectType: string | null;
  visibility: "private" | "public" | "unlisted";
  recipe?: ProjectRecipeId;
  githubBacked?: boolean;
  starterFiles?: ProjectStarterFile[];
}

function validProjectRepoName(value: unknown): value is string {
  return typeof value === "string" && value.trim().length > 0 && value.length <= 200;
}

function validProjectRepoTagline(value: unknown): value is string {
  return typeof value === "string" && value.length <= 500;
}

function validProjectRepoType(value: unknown): value is string | null {
  return value === null || (typeof value === "string" && value.length <= 100);
}

function validProjectRepoVisibility(value: unknown): value is ProjectRepoProvisionRequest["visibility"] {
  return value === "private" || value === "public" || value === "unlisted";
}

function validProjectRepoRecipe(value: unknown): value is ProjectRecipeId | undefined {
  return value === undefined || isProjectRecipeId(value);
}

function validProjectRepoProvisionRequest(
  res: Response,
  value: unknown,
): value is ProjectRepoProvisionRequest {
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    res.status(400).json({ error: "project repo provisioning input is required" });
    return false;
  }
  const input = value as Record<string, unknown>;
  if (!validSlug(res, input.workspaceId)) return false;
  if (!isValidProjectId(input.slug)) {
    res.status(400).json({ error: "slug must be a valid project id" });
    return false;
  }
  if (!validProjectRepoName(input.name)) {
    res.status(400).json({ error: "name must be 1-200 characters" });
    return false;
  }
  if (!validProjectRepoTagline(input.tagline)) {
    res.status(400).json({ error: "tagline must be at most 500 characters" });
    return false;
  }
  if (!validProjectRepoType(input.projectType)) {
    res.status(400).json({ error: "projectType must be null or at most 100 characters" });
    return false;
  }
  if (!validProjectRepoVisibility(input.visibility)) {
    res.status(400).json({ error: "visibility must be private, public, or unlisted" });
    return false;
  }
  if (!validProjectRepoRecipe(input.recipe)) {
    res.status(400).json({ error: `recipe must be one of ${PROJECT_RECIPE_IDS.join(", ")}` });
    return false;
  }
  const starterFilesProblem = input.starterFiles === undefined ? null : projectStarterFilesProblem(input.starterFiles);
  if (starterFilesProblem) {
    res.status(400).json({ error: starterFilesProblem });
    return false;
  }
  return true;
}

interface GatewayCaller {
  gatewayId: string;
  podName: string | undefined;
}

function gatewayCallerForRequest(req: Request): GatewayCaller | null {
  const boundTenant = (req as Request & {
    boundTenant?: { kind?: unknown; gatewayId?: unknown; podName?: unknown };
  }).boundTenant;
  if (boundTenant?.kind === "gateway" && typeof boundTenant.gatewayId === "string") {
    const gatewayId = boundTenant.gatewayId.trim();
    if (gatewayId) {
      return {
        gatewayId,
        podName: typeof boundTenant.podName === "string" ? boundTenant.podName : undefined,
      };
    }
  }
  return null;
}

async function assignedSlugsForGateway(gatewayId: string): Promise<string[]> {
  const users = await platformStateStore.users.records.listByGateway(gatewayId);
  return users.flatMap((user) => (user.slug ? [user.slug] : []));
}

async function inboundMigrationRunning(gatewayId: string, user: PlatformUserRecord): Promise<boolean> {
  const operations = await platformStateStore.journal.operations.listForUid(user.uid, {
    kind: "migrate-user",
    statuses: ["running"],
  });
  return operations.some((operation) => {
    const input = operation.input as { uid?: unknown; toGatewayId?: unknown } | undefined;
    return input?.uid === user.uid && input.toGatewayId === gatewayId;
  });
}

type UserAccess = "serving" | "standby";

async function userAccessForGateway(caller: GatewayCaller, slug: string): Promise<UserAccess | null> {
  const { gatewayId, podName } = caller;
  const assigned = await assignedSlugsForGateway(gatewayId);
  if (assigned.includes(slug)) return "serving";
  const user = await platformStateStore.users.records.findBySlug(slug);
  if (user && (await inboundMigrationRunning(gatewayId, user))) return "serving";
  const gateway = await platformStateStore.gateways.roots.get(gatewayId);
  if (!configuredUserBootstrapAllowed(gateway, { gatewayId, podName, slug })) return null;
  return user?.gateway ? "standby" : "serving";
}

async function requireUserAccess(req: Request, res: Response, slug: string): Promise<{ caller: GatewayCaller; access: UserAccess } | null> {
  const caller = gatewayCallerForRequest(req);
  if (!caller) {
    logger.error("internal/gitea assignment guard failed: no gateway identity is configured");
    res.status(500).json({ error: "gateway assignment guard is not configured" });
    return null;
  }

  try {
    const bound = req.boundTenant;
    const heldAccess = bound?.kind === "gateway"
      ? await readHeldBuilderGitAccess(platformStateStore, bound, slug, `${req.method} /internal/gitea${req.path}`)
      : "denied";
    if (heldAccess === "restore") return { caller, access: "serving" };
    const access = heldAccess === "ordinary" ? await userAccessForGateway(caller, slug) : null;
    if (!access) {
      res.status(403).json({ error: "slug is not assigned to this gateway" });
      return null;
    }
    return { caller, access };
  } catch (err) {
    logger.error("internal/gitea assignment guard lookup failed", { err, gatewayId: caller.gatewayId, slug });
    res.status(502).json({ error: "gateway assignment lookup failed" });
    return null;
  }
}

async function broker(res: Response, op: string, fn: () => Promise<void>): Promise<void> {
  try {
    await fn();
    res.status(204).end();
  } catch (err) {
    logger.error(`internal/gitea ${op} failed`, { err });
    res.status(502).json({ error: err instanceof Error ? err.message : String(err) });
  }
}

async function awaitServiceGit(
  res: Response,
  provisioningService: ProvisioningServiceReader,
  route: string,
  slug: string,
  repository: ProvisioningGitRepository | null,
): Promise<void> {
  try {
    const user = await platformStateStore.users.records.findBySlug(slug);
    if (!user) {
      logger.error("internal/gitea: no user carries the slug", { slug });
      respondProvisioningPending(res, { route, slug }, { reason: "NotProvisioned", retryAfterSeconds: 2 });
      return;
    }
    const wait = await provisioningService.git(user.uid, repository, routeBudget());
    if (!wait.ready) {
      respondProvisioningPending(res, { route, uid: user.uid }, wait);
      return;
    }
    res.status(204).end();
  } catch (err) {
    logger.error("internal/gitea provisioning service read failed", { err, slug, repository });
    res.status(502).json({ error: err instanceof Error ? err.message : String(err) });
  }
}

interface UserGitRoute {
  op: string;
  repository: ProvisioningGitRepository | null;
}

const USER_GIT_ROUTES: readonly UserGitRoute[] = [
  { op: "ensure-org", repository: null },
  { op: "ensure-workspace-repo", repository: "workspace" },
  { op: "ensure-system-config-repo", repository: "system-config" },
  { op: "ensure-project-coach-repo", repository: "project-coaches" },
];

function userGitHandler(route: UserGitRoute, provisioningService: ProvisioningServiceReader | null) {
  return async (req: Request, res: Response): Promise<void> => {
    const { slug } = (req.body ?? {}) as { slug?: unknown };
    if (!validSlug(res, slug)) return;
    if (!(await requireUserAccess(req, res, slug))) return;
    if (!provisioningService) {
      logger.error("internal/gitea route called without provisioning-service configured", { route: route.op, slug });
      res.status(409).json({ error: "provisioning_service_not_configured" });
      return;
    }
    await awaitServiceGit(res, provisioningService, route.op, slug, route.repository);
  };
}

const router: Router = Router();

router.post("/http-token", async (req: Request, res: Response) => {
  const { slug } = (req.body ?? {}) as { slug?: unknown };
  if (!validSlug(res, slug)) return;
  const authorized = await requireUserAccess(req, res, slug);
  if (!authorized) return;
  res.setHeader("Cache-Control", "no-store");
  const scopes = authorized.access === "standby" ? ["read:repository"] : ["write:repository"];
  try {
    const issued = await issueScopedGiteaHttpToken({
      slug,
      gatewayId: authorized.caller.gatewayId,
      scopes,
      host: gitHost(),
    });
    res.json({ ...issued, scopes: issued.scopes ?? scopes });
  } catch (err) {
    logger.error("internal/gitea http-token failed", { err, slug, gatewayId: authorized.caller.gatewayId });
    res.status(502).json({ error: err instanceof Error ? err.message : String(err) });
  }
});

router.post("/ensure-project-repo", async (req: Request, res: Response) => {
  const { slug, projectName } = (req.body ?? {}) as { slug?: unknown; projectName?: unknown };
  if (!validSlug(res, slug)) return;
  if (!isValidProjectId(projectName)) {
    res.status(400).json({ error: "projectName must be a valid project id" });
    return;
  }
  if (!(await requireUserAccess(req, res, slug))) return;
  await broker(res, "ensure-project-repo", () => gitHost().ensureRepo(slug, { kind: "project", projectSlug: projectName }));
});

router.post("/provision-project-repo", async (req: Request, res: Response) => {
  const input = req.body;
  if (!validProjectRepoProvisionRequest(res, input)) return;
  if (!(await requireUserAccess(req, res, input.workspaceId))) return;
  try {
    const result = await ensureProjectGiteaRepo({
      workspaceId: input.workspaceId,
      slug: input.slug,
      name: input.name,
      tagline: input.tagline,
      projectType: input.projectType,
      visibility: input.visibility,
      recipe: input.recipe ?? defaultProjectRecipe(input.projectType),
      githubBacked: input.githubBacked === true,
      ...(input.starterFiles ? { starterFiles: input.starterFiles } : {}),
    });
    res.json(result);
  } catch (err) {
    logger.error("internal/gitea provision-project-repo failed", { err });
    res.status(502).json({
      error: err instanceof Error ? err.message : String(err),
      created: err instanceof ProjectRepoProvisioningError && err.created,
    });
  }
});

router.post("/delete-project-repo", async (req: Request, res: Response) => {
  const { workspaceId, slug } = (req.body ?? {}) as { workspaceId?: unknown; slug?: unknown };
  if (!validSlug(res, workspaceId)) return;
  if (!isValidProjectId(slug)) {
    res.status(400).json({ error: "slug must be a valid project id" });
    return;
  }
  if (!(await requireUserAccess(req, res, workspaceId))) return;
  await broker(res, "delete-project-repo", () => deleteProjectGiteaRepo({ workspaceId, slug }));
});

router.get("/repo-exists", async (req: Request, res: Response) => {
  const { org, repo } = req.query;
  if (!isValidUsername(org) || !(validRepoName(repo) || (typeof repo === "string" && githubCheckpointBranch(repo)))) {
    res.status(400).json({ error: "org must be a valid workspace username and repo a valid repo name" });
    return;
  }
  if (!(await requireUserAccess(req, res, org))) return;
  try {
    const exists = await gitHost().repoExists({ owner: org, repo });
    res.json({ exists });
  } catch (err) {
    logger.error("internal/gitea repo-exists failed", { err });
    res.status(502).json({ error: err instanceof Error ? err.message : String(err) });
  }
});

router.post("/archive-repo", async (req: Request, res: Response) => {
  const { org, repo } = (req.body ?? {}) as { org?: unknown; repo?: unknown };
  if (!isValidUsername(org) || !validRepoName(repo)) {
    res.status(400).json({ error: "org must be a valid workspace username and repo a valid repo name" });
    return;
  }
  if (!(await requireUserAccess(req, res, org))) return;
  await broker(res, "archive-repo", () => gitHost().archiveRepo({ owner: org, repo }));
});

export interface InternalGiteaAdminRouteDeps {
  provisioningService: ProvisioningServiceReader | null;
  allowLegacySshKeyCompat?: boolean;
}

function gatewayKeyOwnerForRequest(req: Request, res: Response): string | null {
  const caller = gatewayCallerForRequest(req);
  if (!caller?.podName) {
    res.status(403).json({ error: "gateway pod identity is required for SSH key ownership" });
    return null;
  }
  return gatewayKeyOwnerId(caller.gatewayId, caller.podName);
}

async function heldUnderOwnTitle(slug: string, publicKey: string, keyOwner: string): Promise<boolean> {
  try {
    return await gitHost().holdsKey(slug, publicKey, keyOwner, AbortSignal.timeout(HELD_KEY_READ_TIMEOUT_MS));
  } catch (err) {
    logger.warn("internal/gitea ensure-user could not read existing keys on git host", { err, slug, holder: keyOwner });
    return false;
  }
}

async function awaitServiceGitReady(
  res: Response,
  provisioningService: ProvisioningServiceReader,
  slug: string,
  budget: RouteBudget,
): Promise<boolean> {
  try {
    const user = await platformStateStore.users.records.findBySlug(slug);
    if (!user) {
      logger.error("internal/gitea: no user carries the slug", { slug });
      respondProvisioningPending(res, { route: "ensure-user", slug }, { reason: "NotProvisioned", retryAfterSeconds: 2 });
      return false;
    }
    const wait = await provisioningService.git(user.uid, null, budget);
    if (!wait.ready) {
      respondProvisioningNotReady(res, { route: "ensure-user", uid: user.uid }, wait);
      return false;
    }
    return true;
  } catch (err) {
    logger.error("internal/gitea ensure-user provisioning service read failed", { err, slug });
    res.status(502).json({ error: err instanceof Error ? err.message : String(err) });
    return false;
  }
}

function installLegacySshKeyCompatRoutes(routes: Router, provisioningService: ProvisioningServiceReader | null): void {
  routes.post("/ensure-user", async (req: Request, res: Response) => {
    const { slug, pubKey, serviceHolder } = (req.body ?? {}) as { slug?: unknown; pubKey?: unknown; serviceHolder?: unknown };
    if (!validSlug(res, slug)) return;
    if (!isSshPublicKey(pubKey)) {
      res.status(400).json({ error: "pubKey must be a valid SSH public key" });
      return;
    }
    const authorized = await requireUserAccess(req, res, slug);
    if (!authorized) return;
    const keyOwner = gatewayKeyOwnerForRequest(req, res);
    if (!keyOwner) return;
    const hasServiceHolder = typeof serviceHolder === "string" && serviceHolder !== "";
    const publicKey = pubKey.trim();
    const respondRegistered = () => {
      if (hasServiceHolder) {
        res.status(200).json({ registeredOn: "git-host" });
        return;
      }
      res.status(204).end();
    };
    if (provisioningService) {
      if (await heldUnderOwnTitle(slug, publicKey, keyOwner)) {
        respondRegistered();
        return;
      }
      const budget = routeBudget(hasServiceHolder ? SERVICE_HELD_KEY_BUDGET_MS : undefined);
      if (!(await awaitServiceGitReady(res, provisioningService, slug, budget))) return;
    }
    try {
      await (authorized.access === "serving"
        ? gitHost().registerKey(slug, publicKey, keyOwner)
        : gitHost().registerKeyUnlessHeld(slug, publicKey, keyOwner));
      respondRegistered();
    } catch (err) {
      logger.error("internal/gitea ensure-user failed", { err });
      res.status(502).json({ error: err instanceof Error ? err.message : String(err) });
    }
  });

  routes.post("/release-user-key", async (req: Request, res: Response) => {
    const { slug, pubKey } = (req.body ?? {}) as { slug?: unknown; pubKey?: unknown };
    if (!validSlug(res, slug)) return;
    if (!isSshPublicKey(pubKey)) {
      res.status(400).json({ error: "pubKey must be a valid SSH public key" });
      return;
    }
    const keyOwner = gatewayKeyOwnerForRequest(req, res);
    if (!keyOwner) return;
    try {
      await gitHost().releaseKey(slug, pubKey.trim(), keyOwner);
      res.status(204).end();
    } catch (err) {
      logger.error("internal/gitea release-user-key failed", { err, slug, holder: keyOwner });
      res.status(502).json({ error: "git_key_release_failed" });
    }
  });

  routes.get("/user-pubkey", async (req: Request, res: Response) => {
    const { slug } = req.query;
    if (!validSlug(res, slug)) return;
    if (!(await requireUserAccess(req, res, slug))) return;
    try {
      const pubKey = await gitHost().primaryKey(slug);
      res.json({ pubKey });
    } catch (err) {
      logger.error("internal/gitea user-pubkey failed", { err });
      res.status(502).json({ error: err instanceof Error ? err.message : String(err) });
    }
  });

  routes.get("/user-pubkeys", async (req: Request, res: Response) => {
    const { slug } = req.query;
    if (!validSlug(res, slug)) return;
    if (!(await requireUserAccess(req, res, slug))) return;
    try {
      const pubKeys = await gitHost().listKeys(slug);
      res.json({ pubKeys });
    } catch (err) {
      logger.error("internal/gitea user-pubkeys failed", { err });
      res.status(502).json({ error: err instanceof Error ? err.message : String(err) });
    }
  });
}

export function createInternalGiteaAdminRoutes({
  provisioningService,
  allowLegacySshKeyCompat,
}: InternalGiteaAdminRouteDeps): Router {
  const routes: Router = Router();
  routes.use(requireInternalServiceAuth);
  for (const route of USER_GIT_ROUTES) routes.post(`/${route.op}`, userGitHandler(route, provisioningService));
  if (isLegacySshKeyCompatEnabled(allowLegacySshKeyCompat)) {
    installLegacySshKeyCompatRoutes(routes, provisioningService);
  }
  routes.use(router);
  return routes;
}
