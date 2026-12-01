import { beforeEach, describe, expect, it, vi } from "vitest";

const documents = vi.hoisted(() => ({}) as Record<string, Record<string, unknown>>);
vi.mock("../identity/platform-state-store.js", async () => {
  const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
  return { platformStateStore: createDocumentFixtureStore(documents) };
});
const { resolveFileTarget } = await import("./fileTarget.js");

const READY_GITHUB_SOURCE = {
  provider: "github", owner: "octo", repo: "app",
  workingCopy: { id: "0123456789abcdef0123456789abcdef", repositoryId: 7, baseBranch: "main", baseCommit: "a".repeat(40), ready: true },
};

beforeEach(() => {
  for (const key of Object.keys(documents)) delete documents[key];
});

function project(fields: Record<string, unknown>) {
  documents["workspaces/acme/projects/orbit"] = { ownerUid: "owner-acme", giteaRepoName: "orbit", ...fields };
}

async function repositoryFor(options: Parameters<typeof resolveFileTarget>[1], projectSlug: string | null = "orbit") {
  const result = await resolveFileTarget({ slug: "acme", projectSlug, callerUid: "owner-acme", callerWorkspaceSlug: "acme" }, options);
  if (!result.ok) throw new Error(result.error);
  return result.target.repository;
}

describe("the checkout repository a resolved file target is bound to", () => {
  it("is the project's current repository ID", async () => {
    project({ giteaRepoId: 42 });
    await expect(repositoryFor({})).resolves.toEqual({ kind: "repository", id: 42 });
  });

  it("is explicitly unrecorded for a project created before repository IDs were kept", async () => {
    project({});
    await expect(repositoryFor({})).resolves.toEqual({ kind: "unrecorded-project" });
  });

  it("is the checkpoint checkout for a ready GitHub working copy", async () => {
    project({ giteaRepoId: 42, repoSource: READY_GITHUB_SOURCE });
    await expect(repositoryFor({ useProjectCheckpoint: true })).resolves.toEqual({ kind: "project-checkpoint" });
  });

  it("is the GitHub checkout for a GitHub project read through GitHub", async () => {
    project({ repoSource: READY_GITHUB_SOURCE });
    await expect(repositoryFor({ resolveGithubToken: false })).resolves.toEqual({ kind: "github-checkout" });
  });

  it("is the workspace repository for a workspace target", async () => {
    await expect(repositoryFor({}, null)).resolves.toEqual({ kind: "workspace" });
  });
});
