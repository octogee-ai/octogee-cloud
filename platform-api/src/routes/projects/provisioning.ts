import {
  createProjectGiteaRepo,
  giteaDeleteVerifiedRepo,
  giteaWriteFile,
  giteaWriteFiles,
  giteaWriteFilesIfAllAbsent,
} from "@octogee/core/git-host/gitea-client";
import { internalFetch } from "@octogee/core/internal-fetch";
import { workspaceGiteaOrg, projectRepoName } from "@octogee/core/gitea-naming";
import { renderReadmeTemplate } from "@octogee/core/templates/project-readmes";
import {
  notesWelcomeSeed,
  projectPlaybookSeeds,
  projectRecipeStarterSeeds,
} from "@octogee/core/templates/project-seeds";
import { seedBoardWelcomeIssue } from "../../lib/board-welcome.js";
import type { ProjectRecipeId } from "@octogee/shared/types/project";
import type { ProjectStarterFile } from "../../lib/project-starter-files.js";

export type ProjectRepoProvisioningResult =
  | { created: boolean; repositoryId: number; error: null }
  | { created: boolean; error: string };

export class ProjectRepoProvisioningError extends Error {
  constructor(
    message: string,
    readonly created: boolean,
  ) {
    super(message);
    this.name = "ProjectRepoProvisioningError";
  }
}

const README_PATH = "README.md";

export async function ensureProjectGiteaRepo(input: {
  workspaceId: string;
  slug: string;
  name: string;
  tagline: string;
  projectType: string | null;
  visibility: string;
  recipe: ProjectRecipeId;
  // GitHub-backed projects still get this Gitea repo, but their Board reads
  // the GitHub repo — a welcome issue here would be invisible (and seeding
  // into a user's imported GitHub repo is not ours to do).
  githubBacked?: boolean;
  starterFiles?: ProjectStarterFile[];
}): Promise<{ created: boolean; repositoryId: number }> {
  const org = workspaceGiteaOrg(input.workspaceId);
  const repoName = projectRepoName(input.slug);
  const playbookSeeds = [
    ...projectPlaybookSeeds({
      projectName: input.name,
      projectType: input.projectType,
      recipe: input.recipe,
      today: new Date().toISOString().slice(0, 10),
    }),
    notesWelcomeSeed(input.name),
  ];
  const platformPaths = new Set([README_PATH, ...playbookSeeds.map((seed) => seed.relPath)]);
  const collision = input.starterFiles?.find((file) => platformPaths.has(file.path));
  if (collision) {
    throw new ProjectRepoProvisioningError(`starter files must not include ${collision.path}`, false);
  }
  const { created, repositoryId } = await createProjectGiteaRepo(
    org,
    repoName,
    input.tagline || `Octogee project: ${input.name}`,
    input.visibility !== "public",
  );
  try {
    const body = renderReadmeTemplate(input.projectType, {
      name: input.name,
      tagline: input.tagline,
      owner: input.workspaceId,
      workspaceSlug: input.workspaceId,
      projectSlug: input.slug,
    });
    await giteaWriteFile(org, repoName, README_PATH, body, "auto: seed project README");
    await giteaWriteFiles(
      org,
      repoName,
      playbookSeeds.map((seed) => ({ path: seed.relPath, content: seed.content })),
      "auto: seed project playbook",
    );
    await giteaWriteFilesIfAllAbsent(
      org,
      repoName,
      starterFilesFor(input).map((file) => ({
        path: file.path,
        content: file.encoding === "base64" ? Buffer.from(file.content, "base64") : file.content,
      })),
      "auto: seed project starter",
    );
  } catch (error) {
    throw new ProjectRepoProvisioningError(errorMessage(error), created);
  }
  // A provisioning retry re-enters with the repo already created — seeding
  // again would duplicate the welcome card.
  if (created && !input.githubBacked) {
    await seedBoardWelcomeIssue({ workspaceId: input.workspaceId, slug: input.slug, name: input.name, repositoryId });
  }
  return { created, repositoryId };
}

function starterFilesFor(input: { slug: string; recipe: ProjectRecipeId; starterFiles?: ProjectStarterFile[] }): ProjectStarterFile[] {
  if (input.starterFiles) return input.starterFiles;
  return projectRecipeStarterSeeds({ projectSlug: input.slug, recipe: input.recipe }).map((seed) => ({
    path: seed.relPath,
    content: seed.content,
    ...(seed.encoding === "base64" ? { encoding: "base64" as const } : {}),
  }));
}

export async function provisionProjectRepoResult(
  input: Parameters<typeof ensureProjectGiteaRepo>[0],
): Promise<ProjectRepoProvisioningResult> {
  if (process.env.GITEA_TOKEN) {
    try {
      return { ...(await ensureProjectGiteaRepo(input)), error: null };
    } catch (error) {
      return {
        created: error instanceof ProjectRepoProvisioningError && error.created,
        error: errorMessage(error),
      };
    }
  }
  try {
    const response = await internalFetch(`${giteaBrokerBase()}/internal/gitea/provision-project-repo`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(input),
      signal: AbortSignal.timeout(30_000),
    }, { requireProjectedToken: true });
    const body = await response.json().catch(() => null);
    if (response.ok) {
      const repositoryId = brokerRepositoryId(body);
      return repositoryId === null
        ? { created: isCreatedResult(body), error: "Gitea provisioning broker returned no valid repository ID" }
        : { created: isCreatedResult(body), repositoryId, error: null };
    }
    return {
      created: isCreatedResult(body),
      error: brokerError(response.status, body),
    };
  } catch (error) {
    return { created: false, error: errorMessage(error) };
  }
}

export async function deleteProjectRepo(input: {
  workspaceId: string;
  slug: string;
}): Promise<void> {
  if (process.env.GITEA_TOKEN) {
    await deleteProjectGiteaRepo(input);
    return;
  }
  const response = await internalFetch(`${giteaBrokerBase()}/internal/gitea/delete-project-repo`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
    signal: AbortSignal.timeout(30_000),
  }, { requireProjectedToken: true });
  if (response.ok) return;
  const body = await response.json().catch(() => null);
  throw new Error(brokerError(response.status, body));
}

export async function deleteProjectGiteaRepo(input: {
  workspaceId: string;
  slug: string;
}): Promise<void> {
  await giteaDeleteVerifiedRepo(workspaceGiteaOrg(input.workspaceId), projectRepoName(input.slug));
}

function giteaBrokerBase(): string {
  const base = process.env.FLEET_BROKER_URL ?? process.env.OPENCLAW_RUNTIME_BROKER_URL;
  if (!base) throw new Error("Gitea provisioning broker is not configured");
  let trimmed = base;
  while (trimmed.endsWith("/")) trimmed = trimmed.slice(0, -1);
  return trimmed;
}

function brokerRepositoryId(value: unknown): number | null {
  const repositoryId = value && typeof value === "object" ? (value as { repositoryId?: unknown }).repositoryId : undefined;
  return typeof repositoryId === "number" && Number.isSafeInteger(repositoryId) && repositoryId > 0 ? repositoryId : null;
}

function isCreatedResult(value: unknown): boolean {
  return !!value && typeof value === "object" && (value as { created?: unknown }).created === true;
}

function brokerError(status: number, body: unknown): string {
  const error = body && typeof body === "object" && typeof (body as { error?: unknown }).error === "string"
    ? (body as { error: string }).error
    : "Gitea provisioning broker request failed";
  return `${error} (HTTP ${status})`;
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}
