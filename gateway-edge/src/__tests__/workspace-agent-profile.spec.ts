import request from "supertest";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const brokerMocks = vi.hoisted(() => ({
  authorizeOwner: vi.fn(),
  openUpstream: vi.fn(),
  nativeCall: vi.fn(),
  dispose: vi.fn(),
  close: vi.fn(),
}));

vi.mock("@octogee/core/internal-brokers/automation-authorization-broker", () => ({
  authorizeAutomationOwner: brokerMocks.authorizeOwner,
}));
vi.mock("@octogee/core/http-candidates/chat-proxy/openclaw/authenticated-upstream", () => ({
  openAuthenticatedUpstream: brokerMocks.openUpstream,
}));
vi.mock("@octogee/core/http-candidates/chat-proxy/openclaw/bridge-upstream-rpc", () => ({
  attachUpstreamRpcClient: () => ({ call: brokerMocks.nativeCall, dispose: brokerMocks.dispose }),
}));

import { createApp } from "../index.js";
import { applyWorkspaceAgentProfile, readWorkspaceAgentProfile } from "../routes/workspace-agent-profile.js";

describe("applyWorkspaceAgentProfile", () => {
  it("installs the avatar and applies identity and context through OpenClaw", async () => {
    const workspace = "/home/node/.openclaw/customers/joe42";
    const agentId = "octogee-joe42-coach";
    const png = Buffer.from("test avatar");
    const writeAvatar = vi.fn().mockResolvedValue(undefined);
    const rpc = vi.fn(async (method: string, params: Record<string, unknown>) => {
      if (method === "agent") return { runId: params.idempotencyKey, status: "accepted" };
      if (method === "agent.wait") return {
        status: "ok",
        terminalReply: { disposition: "visible", text: "Anticipate decisions, stay composed, and use dry humor when it helps." },
      };
      if (method !== "agents.files.get") return { ok: true };
      if (params.name === "IDENTITY.md") return { workspace };
      return {
        workspace,
        file: { hash: "current-hash", content: params.name === "USER.md"
          ? "# USER.md\n- **What to call them:** Joe\n- **Timezone:** UTC\n"
          : "# SOUL.md\n\nKeep answers brief.\n" },
      };
    });

    const choices = {
      name: "Piper", personality: "Piper Potts from Iron Man, my chief of staff. Use dry humor.", preferredName: "Jo", png,
    };
    const { personalityJobId } = await applyWorkspaceAgentProfile(rpc, agentId, workspace, choices, writeAvatar);
    expect(personalityJobId).toMatch(/^[a-f0-9]{32}$/u);
    expect(writeAvatar).not.toHaveBeenCalled();
    expect(rpc.mock.calls.map(([method]) => method)).toEqual(["agents.files.get", "agent"]);

    const running = { ...choices, personalityJobId };
    const agentRunId = rpc.mock.calls.find(([method]) => method === "agent")?.[1].idempotencyKey;
    rpc.mockResolvedValueOnce({ file: { hash: "current-hash", content: "# SOUL.md\n\nKeep answers brief.\n" } })
      .mockResolvedValueOnce({ status: "timeout" });
    await expect(applyWorkspaceAgentProfile(rpc, agentId, workspace, running, writeAvatar)).resolves.toEqual({ personalityJobId });
    expect(writeAvatar).not.toHaveBeenCalled();

    const guidance = "Anticipate decisions, stay composed, and use dry humor when it helps.";
    await expect(applyWorkspaceAgentProfile(rpc, agentId, workspace, running, writeAvatar)).resolves.toEqual({ guidance });

    expect(writeAvatar).toHaveBeenCalledWith(workspace, png);
    expect(rpc).toHaveBeenCalledWith("agents.update", { agentId, name: "Piper", avatar: ".blobs/onboarding-avatar.png" });
    expect(rpc).toHaveBeenCalledWith("agent", expect.objectContaining({
      agentId, modelRun: true, promptMode: "none", deliver: false, timeout: 45,
      message: expect.stringContaining("Piper Potts from Iron Man"),
    }));
    expect(rpc).toHaveBeenCalledWith("agent.wait", { runId: agentRunId, timeoutMs: 500 });
    expect(rpc).toHaveBeenCalledWith("agents.files.set", {
      agentId, name: "USER.md", expectedHash: "current-hash",
      content: "# USER.md\n- **What to call them:** Jo\n- **Timezone:** UTC\n",
    });
    const soulSave = rpc.mock.calls.find(([method, params]) => method === "agents.files.set" && params.name === "SOUL.md")?.[1];
    expect(soulSave).toMatchObject({
      agentId, name: "SOUL.md", expectedHash: "current-hash",
      content: expect.stringMatching(/Keep answers brief\.[\s\S]*Anticipate decisions/),
    });
    expect(soulSave?.content).not.toContain(choices.personality);
    const read = vi.fn(async (method) => method === "agent.identity.get"
      ? { name: "Piper" }
      : { file: { content: soulSave?.content } });
    await expect(readWorkspaceAgentProfile(read, agentId)).resolves.toEqual({
      name: "Piper",
      personality: guidance,
      summary: guidance,
    });
  });

  it("rejects an avatar write if OpenClaw reports a different workspace", async () => {
    const rpc = vi.fn().mockResolvedValue({ workspace: "/other" });
    const writeAvatar = vi.fn();
    await expect(applyWorkspaceAgentProfile(rpc, "octogee-joe42-coach", "/expected", {
      png: Buffer.from("test avatar"),
    }, writeAvatar)).rejects.toThrow("Agent workspace changed");
    expect(writeAvatar).not.toHaveBeenCalled();
    expect(rpc).toHaveBeenCalledTimes(1);
  });

  it("replaces the previous guidance without rewriting other SOUL.md content", async () => {
    const original = "# SOUL.md\n\nKeep answers brief.\n";
    let content = original;
    const rpc = vi.fn(async (method: string, params: Record<string, unknown>) => {
      if (method === "agents.files.get") return { file: { content, hash: "latest-hash" } };
      if (method === "agents.files.set") content = String(params.content);
      if (method === "agent") return { runId: params.idempotencyKey };
      return { status: "ok", terminalReply: { disposition: "visible", text: "Challenge priorities constructively." } };
    });
    for (const personality of ["Like a calm editor.", "Help me prioritize."]) {
      const { personalityJobId } = await applyWorkspaceAgentProfile(rpc, "octogee-joe42-coach", undefined, { personality });
      await applyWorkspaceAgentProfile(rpc, "octogee-joe42-coach", undefined, { personality, personalityJobId });
    }
    await applyWorkspaceAgentProfile(rpc, "octogee-joe42-coach", undefined, { personality: "Help me prioritize." });

    expect(content).toContain(original);
    expect(content.match(/Challenge priorities constructively\./g)).toHaveLength(1);
    expect(content).not.toContain("Help me prioritize.");
    expect(content).not.toContain("Like a calm editor.");
    expect(rpc.mock.calls.filter(([method]) => method === "agent")).toHaveLength(2);
  });

  it("keeps the current files when OpenClaw cannot interpret the brief", async () => {
    const rpc = vi.fn(async (method: string, params: Record<string, unknown>) => {
      if (method === "agents.files.get") return { file: { content: "Existing SOUL", hash: "current-hash" } };
      if (method === "agent") return { runId: params.idempotencyKey };
      return { status: "timeout", stopReason: "timeout" };
    });
    const choices = {
      name: "Piper", personality: "Adapt to what I need each morning.",
    };
    const { personalityJobId } = await applyWorkspaceAgentProfile(rpc, "octogee-joe42-coach", undefined, choices);
    await expect(applyWorkspaceAgentProfile(rpc, "octogee-joe42-coach", undefined, { ...choices, personalityJobId }))
      .rejects.toThrow("OpenClaw did not finish interpreting the personality");
    expect(rpc.mock.calls.map(([method]) => method)).toEqual(["agents.files.get", "agent", "agents.files.get", "agent.wait"]);
  });

  it("removes a previously stored original brief while preserving the guidance", async () => {
    const guidance = "Stay relaxed, make a dry joke if it helps, and keep your advice practical.";
    let content = `# SOUL.md\n\nKeep this.\n\n<!-- octogee:onboarding-personality -->\n## Personality and directions from your human\n\n${guidance}\n\n### Your human's original brief\n\n> lyk the duude\n<!-- /octogee:onboarding-personality -->\n`;
    const rpc = vi.fn(async (method: string, params: Record<string, unknown>) => {
      if (method === "agents.files.get") return { file: { content, hash: "current-hash" } };
      if (method === "agents.files.set") content = String(params.content);
      return {};
    });
    await expect(applyWorkspaceAgentProfile(rpc, "octogee-joe42-coach", undefined, { personality: guidance }))
      .resolves.toEqual({ guidance });
    expect(content).toContain("Keep this.");
    expect(content).toContain(guidance);
    expect(content).not.toContain("lyk the duude");
    expect(rpc.mock.calls.map(([method]) => method)).toEqual(["agents.files.get", "agents.files.set"]);
  });
});

it("summarizes the live SOUL.md while keeping the editor's own directions separate", async () => {
  const rpc = vi.fn(async (method) => method === "agent.identity.get"
    ? { name: "Yogi" }
    : { file: { content: "# SOUL.md\n\n## Vibe\n\n**Calm** and practical.\n\n## Boundaries\n\nKeep things private.\n" } });
  await expect(readWorkspaceAgentProfile(rpc, "octogee-joe42-coach"))
    .resolves.toEqual({ name: "Yogi", personality: "", summary: "Calm and practical." });
});

describe("GATEWAY_AGENT_PROFILE_ENABLED route gating", () => {
  const gatewayId = "shared-1";
  const path = `/api/g/${gatewayId}/workspace/agent-profile`;

  beforeEach(() => {
    vi.resetAllMocks();
    vi.stubEnv("NODE_ENV", "test");
    vi.stubEnv("GATEWAY_ID", gatewayId);
    brokerMocks.openUpstream.mockResolvedValue({ close: brokerMocks.close });
  });

  afterEach(() => {
    vi.unstubAllEnvs();
  });

  it("returns 404 when GATEWAY_AGENT_PROFILE_ENABLED is unset or false", async () => {
    vi.stubEnv("GATEWAY_AGENT_PROFILE_ENABLED", "");
    const disabledApp = createApp();
    await request(disabledApp).get(path).expect(404);
    await request(disabledApp).post(path).send({ name: "Piper" }).expect(404);

    vi.stubEnv("GATEWAY_AGENT_PROFILE_ENABLED", "false");
    const falseApp = createApp();
    await request(falseApp).get(path).expect(404);
    await request(falseApp).post(path).send({ name: "Piper" }).expect(404);
    expect(brokerMocks.authorizeOwner).not.toHaveBeenCalled();
  });

  it("mounts GET and POST when GATEWAY_AGENT_PROFILE_ENABLED is true", async () => {
    vi.stubEnv("GATEWAY_AGENT_PROFILE_ENABLED", "true");
    const app = createApp();

    brokerMocks.authorizeOwner.mockResolvedValueOnce({ kind: "forbidden" });
    await request(app).post(path).set("Authorization", "Bearer other-user").send({ name: "Piper" }).expect(403);
    expect(brokerMocks.openUpstream).not.toHaveBeenCalled();

    brokerMocks.authorizeOwner.mockResolvedValue({
      kind: "authorized", gatewayId, slug: "sam42", coachChannelId: "a".repeat(26),
    });
    brokerMocks.nativeCall
      .mockResolvedValueOnce({ ok: true, result: { name: "Piper" } })
      .mockResolvedValueOnce({ ok: true, result: { file: { content: "## Vibe\n\nCalm and practical." } } });
    const profile = await request(app).get(path).set("Authorization", "Bearer workspace-owner").expect(200);
    expect(brokerMocks.authorizeOwner).toHaveBeenLastCalledWith({ gatewayId, authorization: "Bearer workspace-owner" });
    expect(profile.headers["cache-control"]).toBe("no-store");
    expect(profile.body).toEqual({ name: "Piper", personality: "", summary: "Calm and practical." });
    expect(brokerMocks.nativeCall).toHaveBeenCalledWith("agents.files.get", { agentId: "octogee-sam42-coach", name: "SOUL.md" });

    brokerMocks.nativeCall.mockResolvedValueOnce({ ok: true, result: { ok: true } });
    const save = await request(app).post(path).set("Authorization", "Bearer workspace-owner").send({ name: "Piper" }).expect(200);
    expect(save.body).toEqual({ ok: true });
    expect(brokerMocks.nativeCall).toHaveBeenCalledWith("agents.update", { agentId: "octogee-sam42-coach", name: "Piper" });
  });
});
