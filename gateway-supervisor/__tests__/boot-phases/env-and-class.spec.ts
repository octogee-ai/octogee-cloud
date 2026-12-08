import { describe, expect, it } from "vitest";
import {
  BootExit,
  configureRuntimeEnv,
  dualReadGatewayClass,
  prepareBaseEnvAndValidate,
  resolveRawGatewayClass,
} from "../../lib/boot-phases/index.js";
import { createMockBootDeps } from "./test-deps.js";

describe("boot-phases/env-and-class", () => {
  it("maps legacy builder to isolated and defaults empty GATEWAY_CLASS to shared", () => {
    expect(dualReadGatewayClass("builder")).toBe("isolated");
    expect(dualReadGatewayClass("isolated")).toBe("isolated");
    expect(dualReadGatewayClass("shared")).toBe("shared");
    expect(resolveRawGatewayClass({})).toBe("shared");
    expect(resolveRawGatewayClass({ GATEWAY_CLASS: "" })).toBe("shared");
    expect(resolveRawGatewayClass({ GATEWAY_CLASS: "builder" })).toBe("isolated");
  });

  it("pins OPENCLAW_DIR and OPENCLAW_STATE_DIR and removes prestop-finished on ephemeral homes", () => {
    const { deps } = createMockBootDeps({
      env: {
        GATEWAY_CLASS: "builder",
        GATEWAY_PROFILE: "builder",
        OPENCLAW_STATE_DIR: "/stale",
        GATEWAY_EPHEMERAL_HOME: "true",
      },
    });

    const result = prepareBaseEnvAndValidate(deps);
    expect(result).toEqual({
      gatewayClass: "isolated",
      gatewayProfile: "isolated",
      openclawDir: "/home/node/.openclaw",
    });
    expect(deps.env.OPENCLAW_DIR).toBe("/home/node/.openclaw");
    expect(deps.env.OPENCLAW_STATE_DIR).toBe("/home/node/.openclaw");
    expect(deps.fs.rm).toHaveBeenCalledWith("/home/node/.openclaw/prestop-finished", { force: true });
  });

  it("does not remove prestop-finished when GATEWAY_EPHEMERAL_HOME is not true", () => {
    const { deps } = createMockBootDeps({ env: { GATEWAY_CLASS: "shared" } });
    prepareBaseEnvAndValidate(deps);
    expect(deps.fs.rm).not.toHaveBeenCalled();
  });

  it("rejects invalid GATEWAY_CLASS and GATEWAY_PROFILE with BootExit(1)", () => {
    const badClass = createMockBootDeps({ env: { GATEWAY_CLASS: "operator" } });
    expect(() => prepareBaseEnvAndValidate(badClass.deps)).toThrow(BootExit);
    expect(badClass.stderrLines.join("")).toContain("FATAL: GATEWAY_CLASS must be shared or isolated");

    const badProfile = createMockBootDeps({
      env: { GATEWAY_CLASS: "shared", GATEWAY_PROFILE: "operator" },
    });
    expect(() => prepareBaseEnvAndValidate(badProfile.deps)).toThrow(BootExit);
    expect(badProfile.stderrLines.join("")).toContain(
      "FATAL: GATEWAY_PROFILE must be standard or isolated",
    );
  });

  it("fails loud when OPENCLAW_GATEWAY_TOKEN is missing or empty", () => {
    for (const token of [undefined, ""]) {
      const env: NodeJS.ProcessEnv = token === undefined ? {} : { OPENCLAW_GATEWAY_TOKEN: token };
      const { deps, stderrLines } = createMockBootDeps({ env });
      expect(() => configureRuntimeEnv(deps, "shared", "/home/node/.openclaw")).toThrow(BootExit);
      expect(stderrLines.join("")).toContain("FATAL: OPENCLAW_GATEWAY_TOKEN is empty or unset.");
    }
  });

  it("sets MM defaults, OCTOGEE_POD_RELAY_TOKEN, and class-specific OPENCLAW_CONFIG_PATH", () => {
    const shared = createMockBootDeps({
      env: { OPENCLAW_GATEWAY_TOKEN: "tok-shared", OPENCLAW_CONFIG_PATH: "/custom/openclaw.json" },
    });
    expect(configureRuntimeEnv(shared.deps, "shared", "/home/node/.openclaw")).toEqual({
      openclawConfigPath: "/custom/openclaw.json",
    });
    expect(shared.deps.env.MM_URL).toBe("");
    expect(shared.deps.env.MM_INTERACTIONS_CALLBACK_BASE_URL).toBe("");
    expect(shared.deps.env.MM_INTERACTIONS_ALLOWED_SOURCE_IPS).toBe("");
    expect(shared.deps.env.OCTOGEE_POD_RELAY_TOKEN).toBe("tok-shared");

    const isolated = createMockBootDeps({
      env: { OPENCLAW_GATEWAY_TOKEN: "tok-iso", OPENCLAW_CONFIG_PATH: "/ignored.json" },
    });
    expect(configureRuntimeEnv(isolated.deps, "isolated", "/home/node/.openclaw")).toEqual({
      openclawConfigPath: "/home/node/.openclaw/system_config/openclaw.json",
    });
    expect(isolated.deps.env.OPENCLAW_CONFIG_PATH).toBe(
      "/home/node/.openclaw/system_config/openclaw.json",
    );
  });
});
