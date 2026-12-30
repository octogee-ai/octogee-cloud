import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("openclaw/plugin-sdk/plugin-entry", () => ({
  definePluginEntry: (definition: unknown) => definition,
}));
vi.mock("openclaw/plugin-sdk/tool-results", () => ({
  jsonResult: (payload: unknown) => ({ result: payload }),
}));
vi.mock("node:fs/promises", () => ({
  readFile: async (path: string) => path === "/token" ? "ksa-token\n" : "",
}));

type ToolFactory = (context: Record<string, unknown>) => {
  execute: () => Promise<unknown>;
};

async function registeredFactory(): Promise<ToolFactory> {
  const { default: plugin } = await import("../index.js") as {
    default: { register: (api: unknown) => void };
  };
  let factory: ToolFactory | null = null;
  plugin.register({
    pluginConfig: { brokerUrl: "http://broker", tokenPath: "/token" },
    registerTool: (value: ToolFactory) => { factory = value; },
  });
  expect(factory).not.toBeNull();
  return factory!;
}

describe("octogee_status plugin contract", () => {
  const agentId = "octogee-mira-coach";
  const nativeChannelId = "c".repeat(26);
  const turn = { agentId, nativeChannelId, turnId: "turn-1", runId: "run-2" };
  const brokerStatus = { gatewayClass: "shared", credential: { path: "byok_api_key" }, window: {} };
  const request = vi.fn<typeof fetch>();

  beforeEach(() => {
    vi.stubEnv("TURN_CAPABILITY_ENFORCE", "true");
    vi.stubEnv("OPENCLAW_GATEWAY_TOKEN", "gateway-token");
    vi.stubEnv("GATEWAY_EDGE_INTERNAL_URL", "http://127.0.0.1:3001");
    vi.stubGlobal("fetch", request.mockReset().mockImplementation(async () => Response.json(brokerStatus)));
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.unstubAllEnvs();
  });

  it("reports status for a turn without a channel during rollout", async () => {
    vi.stubEnv("TURN_CAPABILITY_ENFORCE", "false");
    const factory = await registeredFactory();
    const result = await factory({ agentId }).execute();

    expect(result).toMatchObject({ result: { status: brokerStatus, text: expect.stringContaining("shared") } });
    expect(request).toHaveBeenCalledExactlyOnceWith("http://broker/internal/byok/agent-usage-status",
      expect.objectContaining({ body: JSON.stringify({ agentId }) }));
  });

  it("uses an attached capability without an edge lookup", async () => {
    const factory = await registeredFactory();
    await factory({ agentId, turnToken: " signed-turn " }).execute();

    expect(request).toHaveBeenCalledTimes(1);
    expect(new Headers(request.mock.calls[0][1]?.headers).get("X-Octogee-Turn-Token")).toBe("signed-turn");
  });

  it("exchanges the active turn at the edge and sends both credentials to the broker", async () => {
    request.mockResolvedValueOnce(Response.json({ token: "edge-turn" }));
    const factory = await registeredFactory();
    const result = await factory(turn).execute();

    expect(request).toHaveBeenCalledTimes(2);
    const [[edgeUrl, lookup], [brokerUrl, usage]] = request.mock.calls;
    expect(edgeUrl).toBe("http://127.0.0.1:3001/internal/turn-capability/token");
    expect(lookup?.method).toBe("POST");
    expect(new Headers(lookup?.headers).get("Authorization")).toBe("Bearer gateway-token");
    expect(JSON.parse(String(lookup?.body))).toEqual({ agentId, channelId: nativeChannelId, turnId: "turn-1", runId: "run-2" });
    expect(brokerUrl).toBe("http://broker/internal/byok/agent-usage-status");
    const headers = new Headers(usage?.headers);
    expect(headers.get("X-K8s-Sa-Token")).toBe("ksa-token");
    expect(headers.get("X-Octogee-Turn-Token")).toBe("edge-turn");
    expect(JSON.parse(String(usage?.body))).toEqual({ agentId });
    expect(result).toMatchObject({ result: { status: brokerStatus } });
  });

  it("never substitutes a run ID for a required turn ID", async () => {
    const factory = await registeredFactory();
    expect(await factory({ agentId, nativeChannelId, runId: "run-2" }).execute())
      .toMatchObject({ result: { error: expect.any(String) } });
    expect(request).not.toHaveBeenCalled();
  });

  it("allows a verified owner to use a legacy edge during rollout", async () => {
    vi.stubEnv("TURN_CAPABILITY_ENFORCE", "false");
    request.mockResolvedValueOnce(new Response(null, { status: 503 }));
    const factory = await registeredFactory();
    const result = await factory({ agentId, nativeChannelId, runId: "legacy-run", senderIsOwner: true }).execute();

    expect(JSON.parse(String(request.mock.calls[0][1]?.body))).toMatchObject({ turnId: "legacy-run" });
    expect(result).toMatchObject({ result: { status: brokerStatus } });
    expect(new Headers(request.mock.calls[1][1]?.headers).has("X-Octogee-Turn-Token")).toBe(false);
  });

  it.each([
    { status: 403, enforce: "false", senderIsOwner: true },
    { status: 503, enforce: "false", senderIsOwner: false },
    { status: 503, enforce: "true", senderIsOwner: true },
  ])("stops after edge HTTP $status with enforcement=$enforce and owner=$senderIsOwner", async ({ status, enforce, senderIsOwner }) => {
    vi.stubEnv("TURN_CAPABILITY_ENFORCE", enforce);
    request.mockResolvedValueOnce(new Response(null, { status }));
    const factory = await registeredFactory();
    expect(await factory({ ...turn, senderIsOwner }).execute()).toMatchObject({ result: { error: expect.any(String) } });
    expect(request).toHaveBeenCalledExactlyOnceWith("http://127.0.0.1:3001/internal/turn-capability/token", expect.anything());
  });
});
