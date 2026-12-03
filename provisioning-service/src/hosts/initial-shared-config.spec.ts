import { describe, expect, it, vi } from "vitest";
import { initializeSharedSystemConfig } from "./initial-shared-config.js";

const startedAt = Date.parse("2026-12-01T17:39:20Z");
const owner = { owner: "alice", startedAt, gitCreatedAt: startedAt + 3000 };
const commit = "a".repeat(40);

function fixture() {
  const repo = {
    id: 42, full_name: "alice/system_config", default_branch: "main",
    private: true, mirror: false, archived: false, empty: true,
    created_at: new Date(startedAt + 1000).toISOString(),
  };
  let main: string | null = null;
  let tags: string[] = [];
  let racing = false;
  const contents = new Map<string, string>();
  const request = vi.fn(async (method: "GET" | "POST", path: string, _body?: unknown) => {
    if (method === "POST") {
      if (racing) { main = "b".repeat(40); return { status: 409, json: null }; }
      for (const file of (_body as { files: { path: string; content: string }[] }).files) contents.set(file.path, file.content);
      main = commit;
      repo.empty = false;
      return { status: 201, json: { commit: { sha: commit, parents: [] } } };
    }
    if (path.endsWith("/git/refs/heads/main")) return main ? { status: 200, json: [{ ref: "refs/heads/main", object: { sha: main } }] } : { status: 404, json: null };
    if (path.endsWith("/branches?limit=1")) return { status: 200, json: null };
    if (path.endsWith("/tags?limit=1")) return { status: 200, json: tags };
    if (path.includes("/contents/")) return { status: 200, json: { encoding: "base64", content: contents.get(path.split("/contents/")[1]!.split("?")[0]!) } };
    return { status: 200, json: repo };
  });
  return { repo, request, setTags: () => { tags = ["retained-ref"]; }, race: () => { racing = true; } };
}

describe("virgin Shared system config provisioning", () => {
  it("creates only the first portable preferences on unborn main and omits writes on replay", async () => {
    const h = fixture();
    await expect(initializeSharedSystemConfig(owner, h.request)).resolves.toBe(commit);
    await expect(initializeSharedSystemConfig(owner, h.request)).resolves.toBeNull();
    expect(h.request.mock.calls.filter(([method]) => method === "POST")).toEqual([[
      "POST", "/repos/alice/system_config/contents", expect.objectContaining({
        branch: expect.stringMatching(/^octogee-unborn-/u), new_branch: "main", force_push: false,
        files: [
          { operation: "create", path: "openclaw.json", content: "e30K" },
          expect.objectContaining({ operation: "create", path: ".octogee.json" }),
          expect.objectContaining({ operation: "create", path: ".gitignore" }),
        ],
      }),
    ]]);
  });

  it("refuses previously initialized empty heads, repository recreation, and existing other refs", async () => {
    for (const disqualify of [
      (h: ReturnType<typeof fixture>) => { h.repo.empty = false; },
      (h: ReturnType<typeof fixture>) => { h.repo.created_at = new Date(startedAt + 4000).toISOString(); },
      (h: ReturnType<typeof fixture>) => h.setTags(),
    ]) {
      const h = fixture();
      disqualify(h);
      await expect(initializeSharedSystemConfig(owner, h.request)).rejects.toThrow();
      expect(h.request.mock.calls.every(([method]) => method === "GET")).toBe(true);
    }
  });

  it("rejects a lost unborn create race and preserves the winning canonical baseline on retry", async () => {
    const h = fixture();
    h.race();
    await expect(initializeSharedSystemConfig(owner, h.request)).rejects.toThrow(/create an unborn branch/u);
    await expect(initializeSharedSystemConfig(owner, h.request)).resolves.toBeNull();
    expect(h.request.mock.calls.filter(([method]) => method === "POST")).toHaveLength(1);
  });
});
