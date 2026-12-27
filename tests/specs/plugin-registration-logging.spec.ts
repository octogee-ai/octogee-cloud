import { describe, expect, it, vi } from "vitest";

vi.mock("openclaw/plugin-sdk/plugin-entry", () => ({
  definePluginEntry: (definition: unknown) => definition,
}));
vi.mock("openclaw/plugin-sdk/tool-results", () => ({
  jsonResult: (payload: unknown) => ({ result: payload }),
  textResult: (text: string, details: unknown) => ({ content: [{ type: "text", text }], details }),
}));
vi.mock("openclaw/plugin-sdk/security-runtime", () => ({
  wrapExternalContent: (value: string) => value,
}));

const plugins = ["chat", "status", "workspace"];
const load = (name: string) => import(`../../gateway/extensions/platform/octogee-${name}-tools/index.ts`);

describe("gateway plugin registration logging", () => {
  it.each(plugins)("%s registers tools and keeps its inventory at DEBUG", async (name) => {
    const { default: plugin } = await load(name);
    const logger = { info: vi.fn(), debug: vi.fn(), error: vi.fn() };
    const registerTool = vi.fn();
    plugin.register({
      pluginConfig: { siteUrl: "https://chat.example.test" },
      registrationMode: "full",
      runtime: { config: { current: () => ({}) }, events: { onAgentEvent: vi.fn() } },
      logger,
      registerTool,
      registerService: vi.fn(),
      registerGatewayMethod: vi.fn(),
      on: vi.fn(),
    });
    expect(registerTool).toHaveBeenCalled();
    expect(logger.debug).toHaveBeenCalledWith(expect.stringContaining("registered"));
    expect(logger.info).not.toHaveBeenCalled();
  });
});
