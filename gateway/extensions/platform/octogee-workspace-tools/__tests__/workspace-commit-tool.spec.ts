import { describe, expect, it, vi } from "vitest";

const PUSHED = "0123456789abcdef0123456789abcdef01234567";
const commit = vi.fn();

vi.mock("openclaw/plugin-sdk/plugin-entry", () => ({
  definePluginEntry: (def: unknown) => def,
}));
vi.mock("openclaw/plugin-sdk/tool-results", () => ({
  jsonResult: (payload: unknown) => ({ result: payload }),
}));
vi.mock("../commit-client.js", () => ({
  DEFAULT_CONTROL_URL: "http://127.0.0.1:3001",
  createCommitClient: () => ({ commit }),
}));

describe("workspace_commit", () => {
  it("restricts explicit onboarding completion to the workspace coach", async () => {
    commit.mockClear().mockResolvedValueOnce({ committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 });
    const { default: plugin } = await import("../index.js");
    const tools: Array<(ctx: unknown) => { execute(id: string, params: Record<string, unknown>): Promise<unknown> }> = [];
    plugin.register({ pluginConfig: {}, registerTool: (factory: (typeof tools)[number]) => tools.push(factory) } as never);
    const finish = (agentId: string) => tools[0]!({ agentId }).execute("call-1", { complete_onboarding: true });
    await expect(finish("octogee-acme-proj-site-coach")).resolves.toMatchObject({ result: { code: "not-coach" } });
    expect(commit).not.toHaveBeenCalled();
    await expect(finish("octogee-acme-coach")).resolves.toMatchObject({ result: { onboarding_complete: true, pushed: true } });
    expect(commit).toHaveBeenCalledWith("octogee-acme-coach", "acme", undefined, undefined, true);
  });

  it("returns the pushed commit so a later tool call can name it", async () => {
    commit.mockResolvedValueOnce({ committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 });
    const { default: plugin } = await import("../index.js");
    const tools: Array<(ctx: unknown) => { execute(id: string, params: Record<string, unknown>): Promise<unknown> }> = [];
    plugin.register({ pluginConfig: {}, registerTool: (factory: (typeof tools)[number]) => tools.push(factory) } as never);

    const out = await tools[0]!({ agentId: "octogee-acme-coach" }).execute("call-1", {});

    expect(out).toEqual({
      result: { committed: true, pushed: true, nothing_to_commit: false, commit: PUSHED, diverted_blobs: 0 },
    });
  });
});
