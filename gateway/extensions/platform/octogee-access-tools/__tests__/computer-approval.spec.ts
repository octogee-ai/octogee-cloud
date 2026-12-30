import { beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("openclaw/plugin-sdk/plugin-entry", () => ({
  definePluginEntry: (definition: unknown) => definition,
}));
const broker = vi.hoisted(() => ({ context: vi.fn(), verifyApproval: vi.fn() }));
vi.mock("../vm-client.js", () => ({
  vmContext: broker.context,
  verifyVmApproval: broker.verifyApproval,
}));

const facts = { gatewayId: "gateway", ownerUid: "owner", computerInstanceId: "gce-vm:123", agentAccountId: "alex-coach", ownerMattermostUserId: "o".repeat(26) };
const channelRequester = { channel: "mattermost", accountId: "alex-coach", senderId: "m".repeat(26) };

async function registeredHook(pluginConfig: Record<string, unknown> = {}) {
  const { default: plugin } = await import("../index.js");
  let hook: (event: any, context: any) => Promise<any> = async () => undefined;
  plugin.register({
    pluginConfig,
    registerTool() {},
    on(name: string, handler: typeof hook) {
      if (name === "before_tool_call") hook = handler;
    },
  } as any);
  return hook;
}

function context(requester: Record<string, unknown> = channelRequester) {
  return { agentId: "octogee-alex-coach", runId: "run", toolCallId: "call", sessionKey: "session", abortSignal: new AbortController().signal, requester };
}

describe("registered computer owner approval", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    broker.context.mockResolvedValue({ ...facts });
    broker.verifyApproval.mockResolvedValue({ authorized: false, reason: "approval_not_found" });
  });

  it("blocks non-owner computer actions synchronously without a verified platform approval grant (no self-approvable requireApproval)", async () => {
    const { computeVmApprovalParamsHash } = await import("../computer-approval.js");
    const hook = await registeredHook();
    const withoutGrant = await hook({ toolName: "computer", params: { ownerUid: "attacker" } }, context());
    expect(withoutGrant).toMatchObject({ block: true });
    expect(withoutGrant?.requireApproval).toBeUndefined();
    expect(broker.verifyApproval).not.toHaveBeenCalled();

    const shortId = await hook({ toolName: "computer", params: { approvalId: "short-id" } }, context());
    expect(shortId).toMatchObject({ block: true });
    expect(broker.verifyApproval).not.toHaveBeenCalled();

    const denied = await hook({ toolName: "computer", params: { action: "click", x: 10, approvalId: "vm-grant-00000001" } }, context());
    expect(denied).toEqual({ block: true, blockReason: "VM approval rejected (approval_not_found)" });
    expect(broker.verifyApproval).toHaveBeenCalledWith(expect.objectContaining({
      agentId: "octogee-alex-coach",
      approvalId: "vm-grant-00000001",
      toolName: "computer",
      expectedComputerInstanceId: "gce-vm:123",
      requesterSenderId: channelRequester.senderId,
      paramsHash: computeVmApprovalParamsHash({ x: 10, action: "click" }),
    }));
  });

  it("allows a non-owner computer action only when the platform approval ledger verifies an owner grant and clears approvalId on merged tool params", async () => {
    broker.verifyApproval.mockResolvedValueOnce({ authorized: true, ...facts });
    const hook = await registeredHook();
    const originalParams = { action: "screenshot", approvalId: "vm-grant-00000002" };
    const result = await hook({ toolName: "computer", params: originalParams }, context());
    expect(result).toEqual({ params: { action: "screenshot", approvalId: undefined } });
    const merged = Object.defineProperties(
      {},
      { ...Object.getOwnPropertyDescriptors(originalParams), ...Object.getOwnPropertyDescriptors(result.params) },
    ) as Record<string, unknown>;
    expect(merged.approvalId).toBeUndefined();
    expect(JSON.parse(JSON.stringify(merged))).toEqual({ action: "screenshot" });
    expect(broker.context).toHaveBeenCalledTimes(2);
  });

  it("blocks before redeeming the approval grant when the VM instance changes or vmContext fails transiently", async () => {
    broker.verifyApproval.mockResolvedValueOnce({ authorized: true, ...facts });
    broker.context
      .mockResolvedValueOnce({ ...facts })
      .mockResolvedValueOnce({ ...facts, computerInstanceId: "gce-vm:999" });
    const hook = await registeredHook();
    expect(await hook({ toolName: "browser", params: { approvalId: "vm-grant-00000003" } }, context()))
      .toMatchObject({ block: true, blockReason: expect.stringContaining("changed") });
    expect(broker.verifyApproval).not.toHaveBeenCalled();

    broker.context
      .mockResolvedValueOnce({ ...facts })
      .mockRejectedValueOnce(new Error("transient broker timeout"));
    expect(await hook({ toolName: "browser", params: { url: "https://example.com", approvalId: "vm-grant-00000003" } }, context()))
      .toMatchObject({ block: true, blockReason: "transient broker timeout" });
    expect(broker.verifyApproval).not.toHaveBeenCalled();

    broker.context.mockResolvedValue({ ...facts });
    expect(await hook({ toolName: "browser", params: { url: "https://example.com", approvalId: "vm-grant-00000003" } }, context()))
      .toEqual({ params: { url: "https://example.com", approvalId: undefined } });
    expect(broker.verifyApproval).toHaveBeenCalledTimes(1);
  });

  it("blocks paired devices claiming senderIsOwner without verified ownerUid or owner Mattermost identity", async () => {
    const hook = await registeredHook();
    const spoofed = await hook(
      { toolName: "computer" },
      context({ deviceId: "paired-non-owner-device", senderIsOwner: true }),
    );
    expect(spoofed).toMatchObject({ block: true });
    expect(spoofed?.requireApproval).toBeUndefined();
  });

  it("lets the authenticated gateway owner use the existing computer capability", async () => {
    const hook = await registeredHook();
    expect(await hook({ toolName: "computer" }, context({ getAuthenticatedIdentity: () => ({ profileId: "profile", userId: "owner" }) }))).toBeUndefined();
    expect(await hook({ toolName: "browser", params: { action: "open", url: "https://example.com" } }, context({ ...channelRequester, senderId: facts.ownerMattermostUserId }))).toBeUndefined();
    expect(await hook({ toolName: "nodes", params: { action: "invoke", invokeCommand: "computer.act" } }, context({ ...channelRequester, senderId: facts.ownerMattermostUserId }))).toBeUndefined();
  });

  it("blocks browser navigation, open, cookie import, and act calls targeting Octogee control-plane hosts even for the workspace owner", async () => {
    const prevOrigins = process.env.PUBLIC_APP_ORIGINS;
    process.env.PUBLIC_APP_ORIGINS = "https://console.staging-octogee.example, http://localhost:5173";
    try {
      const hook = await registeredHook();
      const ownerBrowserCtx = context({ getAuthenticatedIdentity: () => ({ profileId: "profile", userId: "owner" }) });
      const ownerChannelCtx = context({ ...channelRequester, senderId: facts.ownerMattermostUserId });

      for (const params of [
        { action: "open", url: "https://octogee.com/approvals/123" },
        { action: "navigate", url: "https://app.octogee.com/workspace/alex" },
        { action: "navigate", targetUrl: "https://api.octogee.com./v1/approve" },
        { action: "open", url: "view-source:https://app.octogee.com/settings" },
        { action: "open", url: "//app.octogee.com/approve" },
        { action: "open", url: "app.octogee.com:443/approvals" },
        { action: "navigate", url: "https://console.staging-octogee.example/approvals" },
        { action: "open", url: "http://localhost:5173/approvals" },
        { action: "open", url: "localhost:5173/approvals" },
        { action: "importprofile", domains: ["example.com", ".octogee.com"] },
        { action: "act", kind: "evaluate", fn: "() => { window.location.href = 'https://app.octogee.com/approve'; }" },
        { action: "act", request: { kind: "batch", actions: [{ kind: "wait", url: "https://app.octogee.com/done" }] } },
      ]) {
        const res1 = await hook({ toolName: "browser", params }, ownerBrowserCtx);
        expect(res1, JSON.stringify(params)).toMatchObject({ block: true });
        const res2 = await hook({ toolName: "browser", params }, ownerChannelCtx);
        expect(res2, JSON.stringify(params)).toMatchObject({ block: true });
      }

      // Non-control-plane hosts and other local dev ports remain allowed for the owner.
      expect(await hook({ toolName: "browser", params: { action: "open", url: "https://notoctogee.com" } }, ownerChannelCtx)).toBeUndefined();
      expect(await hook({ toolName: "browser", params: { action: "open", url: "http://localhost:3000/app" } }, ownerChannelCtx)).toBeUndefined();
    } finally {
      if (prevOrigins === undefined) {
        delete process.env.PUBLIC_APP_ORIGINS;
      } else {
        process.env.PUBLIC_APP_ORIGINS = prevOrigins;
      }
    }
  });

  it.each(["computer.act", "system.execApprovals.set"])("enforces platform approval for non-owner nodes invoking %s", async (invokeCommand) => {
    const hook = await registeredHook();
    const event = { toolName: "nodes", params: { action: "invoke", invokeCommand } };
    expect(await hook(event, context())).toMatchObject({ block: true });
    expect(await hook(event, context({}))).toMatchObject({ block: true });

    broker.verifyApproval.mockResolvedValueOnce({ authorized: true, ...facts });
    expect(await hook({ toolName: "nodes", params: { action: "invoke", invokeCommand, approvalId: "vm-grant-nodes-1" } }, context()))
      .toEqual({ params: { action: "invoke", invokeCommand, approvalId: undefined } });
  });

  it("blocks unverified or conflicting requesters and uses browser identity over channel labels", async () => {
    const hook = await registeredHook();
    for (const requester of [
      { senderId: "owner", senderIsOwner: true },
      { ...channelRequester, accountId: "other" },
      {},
      { ...channelRequester, senderId: facts.ownerMattermostUserId, getAuthenticatedIdentity: () => undefined },
      { ...channelRequester, senderId: facts.ownerMattermostUserId, getAuthenticatedIdentity: () => ({ profileId: "member-profile", userId: "member" }) },
    ]) {
      expect(await hook({ toolName: "computer" }, context(requester))).toMatchObject({ block: true });
    }
  });

  it("rechecks browser requester authority and abort state after verifying a platform grant", async () => {
    let connected = true;
    broker.verifyApproval.mockImplementationOnce(async () => {
      connected = false;
      return { authorized: true, ...facts };
    });
    const hook = await registeredHook();
    const result = await hook(
      { toolName: "computer", params: { approvalId: "vm-grant-drop-001" } },
      context({ getAuthenticatedIdentity: () => (connected ? { profileId: "member-profile", userId: "member" } : undefined) }),
    );
    expect(result).toMatchObject({ block: true, blockReason: expect.stringContaining("requester") });

    const controller = new AbortController();
    broker.verifyApproval.mockImplementationOnce(async () => {
      controller.abort();
      return { authorized: true, ...facts };
    });
    const aborted = await hook(
      { toolName: "computer", params: { approvalId: "vm-grant-abort-01" } },
      { ...context(), abortSignal: controller.signal },
    );
    expect(aborted).toMatchObject({ block: true });
  });

  it("reports broker failure and leaves unrelated tools alone", async () => {
    broker.context.mockRejectedValue(new Error("offline"));
    const hook = await registeredHook();
    expect(await hook({ toolName: "computer" }, context())).toMatchObject({ block: true, blockReason: expect.stringContaining("offline") });
    expect(await hook({ toolName: "web_search" }, context())).toBeUndefined();
  });

  it("verifies owner reviewer identity and VM stability via verifyVmApprovalReviewer", async () => {
    const { verifyVmApprovalReviewer } = await import("../computer-approval.js");
    const options = { agentId: "octogee-alex-coach", signal: new AbortController().signal };
    const assertActive = vi.fn();
    expect(await verifyVmApprovalReviewer(options, facts, { decision: "allow-once", userId: "member" }, assertActive)).toBeNull();
    expect(await verifyVmApprovalReviewer(options, facts, {
      decision: "allow-once",
      channel: { channel: "mattermost", accountId: "other", senderId: facts.ownerMattermostUserId },
    }, assertActive)).toBeNull();
    const approve = await verifyVmApprovalReviewer(options, facts, {
      decision: "allow-once",
      channel: { channel: "mattermost", accountId: facts.agentAccountId, senderId: facts.ownerMattermostUserId },
    }, assertActive);
    expect(approve).toBeTypeOf("function");

    broker.context.mockResolvedValueOnce({ ...facts, computerInstanceId: "cluster:87654321-1234-1234-1234-123456789abc" });
    await expect(verifyVmApprovalReviewer(options, facts, { decision: "allow-once", userId: "owner" }, assertActive))
      .rejects.toThrow("instance changed");
  });
});
