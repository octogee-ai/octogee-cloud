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
    expect(commit).toHaveBeenCalledWith("octogee-acme-coach", "acme", expect.objectContaining({ project: undefined, completeOnboarding: true }));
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

  it("deletes the named paths and says how many files went", async () => {
    const deleted = [{ path: "drafts", files: 3 }];
    commit.mockClear().mockResolvedValueOnce({ committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0, deleted });
    const { default: plugin } = await import("../index.js");
    const tools: Array<(ctx: unknown) => { execute(id: string, params: Record<string, unknown>): Promise<unknown> }> = [];
    plugin.register({ pluginConfig: {}, registerTool: (factory: (typeof tools)[number]) => tools.push(factory) } as never);

    const out = await tools[0]!({ agentId: "octogee-acme-coach" }).execute("call-1", { delete_paths: ["drafts"] });

    expect(commit).toHaveBeenCalledWith("octogee-acme-coach", "acme", expect.objectContaining({ project: undefined, deletePaths: ["drafts"] }));
    expect(out).toMatchObject({ result: { pushed: true, deleted } });

    commit.mockRejectedValueOnce(new Error("refused"));
    await tools[0]!({ agentId: "octogee-acme-coach" }).execute("call-2", { delete_paths: "drafts" });
    expect(commit).toHaveBeenLastCalledWith("octogee-acme-coach", "acme", expect.objectContaining({ deletePaths: "drafts" }));
  });

  it("omits channelId and turnId for local owner sessions that have runId without nativeChannelId", async () => {
    commit.mockClear().mockResolvedValueOnce({ committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 });
    const { default: plugin } = await import("../index.js");
    const tools: Array<(ctx: unknown) => { execute(id: string, params: Record<string, unknown>): Promise<unknown> }> = [];
    plugin.register({ pluginConfig: {}, registerTool: (factory: (typeof tools)[number]) => tools.push(factory) } as never);

    await tools[0]!({
      agentId: "octogee-acme-coach",
      runId: "local-control-ui-run",
      senderIsOwner: true,
    }).execute("call-3", { message: "control ui commit" });

    expect(commit).toHaveBeenCalledWith("octogee-acme-coach", "acme", {
      message: "control ui commit",
      project: undefined,
      completeOnboarding: false,
      deletePaths: undefined,
      senderIsOwner: true,
    });
  });

  it("forwards runId alongside a canonical turnId even without nativeChannelId", async () => {
    commit.mockClear().mockResolvedValueOnce({ committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 });
    const { default: plugin } = await import("../index.js");
    const tools: Array<(ctx: unknown) => { execute(id: string, params: Record<string, unknown>): Promise<unknown> }> = [];
    plugin.register({ pluginConfig: {}, registerTool: (factory: (typeof tools)[number]) => tools.push(factory) } as never);

    await tools[0]!({
      agentId: "octogee-acme-coach",
      turnId: "canonical-turn-1",
      runId: "local-run-2",
      senderIsOwner: true,
    }).execute("call-4", { message: "canonical turn without channel" });

    expect(commit).toHaveBeenCalledWith("octogee-acme-coach", "acme", {
      message: "canonical turn without channel",
      project: undefined,
      completeOnboarding: false,
      deletePaths: undefined,
      turnId: "canonical-turn-1",
      runId: "local-run-2",
      senderIsOwner: true,
    });
  });

  it("propagates canonical ctx.turnId alongside ctx.runId and fails closed without substituting runId when TURN_CAPABILITY_ENFORCE=true", async () => {
    const prevEnforce = process.env.TURN_CAPABILITY_ENFORCE;
    process.env.TURN_CAPABILITY_ENFORCE = "true";
    try {
      const { default: plugin } = await import("../index.js");
      const tools: Array<(ctx: unknown) => { execute(id: string, params: Record<string, unknown>): Promise<unknown> }> = [];
      plugin.register({ pluginConfig: {}, registerTool: (factory: (typeof tools)[number]) => tools.push(factory) } as never);

      // Missing ctx.turnId with ctx.runId present MUST fail closed rather than substituting runId.
      for (const ctx of [
        {
          agentId: "octogee-acme-coach",
          nativeChannelId: "bbbbbbbbbbbbbbbbbbbbbbbbbb",
          runId: "run-must-not-become-turn",
          senderIsOwner: true,
        },
        {
          agentId: "octogee-acme-coach",
          runId: "local-control-ui-run",
          senderIsOwner: true,
        },
      ]) {
        commit.mockClear();
        const out = await tools[0]!(ctx).execute("call-enforce-missing", { message: "should fail closed" });
        expect(out).toMatchObject({
          result: {
            code: "control-error",
            committed: false,
            pushed: false,
          },
        });
        expect(commit).not.toHaveBeenCalled();
      }

      // Canonical ctx.turnId + distinct ctx.runId forwards both distinctly.
      commit.mockClear().mockResolvedValueOnce({ committed: true, pushed: true, nothingToCommit: false, commit: PUSHED, divertedBlobs: 0 });
      const okOut = await tools[0]!({
        agentId: "octogee-acme-coach",
        nativeChannelId: "bbbbbbbbbbbbbbbbbbbbbbbbbb",
        turnId: "root-post-turn-1",
        runId: "per-run-uuid-2",
        senderIsOwner: true,
      }).execute("call-enforce-ok", { message: "attested commit" });
      expect(okOut).toMatchObject({ result: { committed: true, pushed: true } });
      expect(commit).toHaveBeenCalledWith("octogee-acme-coach", "acme", {
        message: "attested commit",
        project: undefined,
        completeOnboarding: false,
        deletePaths: undefined,
        channelId: "bbbbbbbbbbbbbbbbbbbbbbbbbb",
        turnId: "root-post-turn-1",
        runId: "per-run-uuid-2",
        senderIsOwner: true,
      });
    } finally {
      if (prevEnforce === undefined) delete process.env.TURN_CAPABILITY_ENFORCE;
      else process.env.TURN_CAPABILITY_ENFORCE = prevEnforce;
    }
  });
});
