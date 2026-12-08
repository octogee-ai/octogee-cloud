import { afterEach, beforeEach, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({ internalFetch: vi.fn() }));
vi.mock("@octogee/core/internal-fetch", () => ({ internalFetch: (...args: unknown[]) => h.internalFetch(...args) }));

const { provisionProjectRepoResult } = await import("../routes/projects/provisioning.js");

const INPUT = {
  workspaceId: "mira",
  slug: "orbit",
  name: "Orbit",
  tagline: "Ship it",
  projectType: null,
  visibility: "private",
  recipe: "static-site" as const,
};

function brokerResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });
}

beforeEach(() => {
  vi.stubEnv("GITEA_TOKEN", "");
  vi.stubEnv("FLEET_BROKER_URL", "http://fleet-broker.test/");
  h.internalFetch.mockReset();
});
afterEach(() => vi.unstubAllEnvs());

it("returns the repository ID the provisioning broker reports", async () => {
  h.internalFetch.mockResolvedValueOnce(brokerResponse(200, { created: true, repositoryId: 42 }));

  await expect(provisionProjectRepoResult(INPUT)).resolves.toEqual({ created: true, repositoryId: 42, error: null });
  expect(h.internalFetch).toHaveBeenCalledWith(
    "http://fleet-broker.test/internal/gitea/provision-project-repo",
    expect.objectContaining({ method: "POST", body: JSON.stringify(INPUT) }),
    { requireProjectedToken: true },
  );
});

it.each([
  ["missing", undefined],
  ["zero", 0],
  ["negative", -4],
  ["fractional", 4.5],
  ["string", "42"],
])("fails provisioning when the broker reports a %s repository ID", async (_label, repositoryId) => {
  h.internalFetch.mockResolvedValueOnce(brokerResponse(200, { created: true, repositoryId }));

  await expect(provisionProjectRepoResult(INPUT)).resolves.toEqual({
    created: true, error: "Gitea provisioning broker returned no valid repository ID",
  });
});

it("reports a broker failure without a repository ID", async () => {
  h.internalFetch.mockResolvedValueOnce(brokerResponse(502, { created: true, error: "seed push failed" }));

  await expect(provisionProjectRepoResult(INPUT)).resolves.toEqual({
    created: true, error: "seed push failed (HTTP 502)",
  });
});
