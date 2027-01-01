import { describe, expect, it } from "vitest";

import {
  DEFAULT_USER_AGENT_FALLBACK_MODEL_REF,
  DEFAULT_USER_AGENT_MODEL_REF,
  DEFAULT_HOUSE_MODEL_REF,
  DEFAULT_OPS_AGENT_MODEL_REF,
  DEFAULT_PLATFORM_CONNECT_CONFIG,
  DEFAULT_PLATFORM_FREE_CONFIG,
  GOOGLE_CONNECT_CAPABILITY_KEYS,
  PLATFORM_CONNECT_CONFIG_DOC,
  PLATFORM_FREE_CONFIG_DOC,
  userAgentModelDefaultFromDoc,
  googleCapabilityConnectAllowed,
  googleConnectAllowed,
  googleConsentPermission,
  parseUserAgentModelDefault,
  parsePlatformConnectConfig,
  parsePlatformFreeConfig,
  parsePlatformModelConfig,
  resolveHouseModel,
  resolveOpsAgentModel,
} from "./platform-config";

describe("parsePlatformFreeConfig", () => {
  it("ships a configurable workspace-file allowance without making it a plan constant", () => {
    expect(DEFAULT_PLATFORM_FREE_CONFIG).toEqual({
      schemaVersion: 1,
      workspaceStorageGb: 10,
    });
    expect(parsePlatformFreeConfig(DEFAULT_PLATFORM_FREE_CONFIG)).toEqual(
      DEFAULT_PLATFORM_FREE_CONFIG,
    );
    expect(PLATFORM_FREE_CONFIG_DOC).toBe("free");
  });

  it.each([
    [0.5, true], [2.5, true], [1000, true],
    [0, false], [-1, false], [1000.5, false], [1001, false], [Infinity, false], [NaN, false], ["10", false], [undefined, false],
  ])("for a workspace allowance of %s GB accepts it: %s", (workspaceStorageGb, accepted) => {
    const config = { schemaVersion: 1, workspaceStorageGb };
    expect(parsePlatformFreeConfig(config)).toEqual(accepted ? config : null);
  });

  it.each([
    null, [], "free", { workspaceStorageGb: 10 }, { schemaVersion: 2, workspaceStorageGb: 10 },
    { schemaVersion: 1, workspaceStorageGb: 10, updatedBy: 7 },
  ])("rejects the malformed document %j", (document) => {
    expect(parsePlatformFreeConfig(document)).toBeNull();
  });

  it("keeps who changed the allowance and when", () => {
    const config = { schemaVersion: 1, workspaceStorageGb: 10, updatedAt: 5, updatedBy: "operator-uid" };
    expect(parsePlatformFreeConfig(config)).toEqual(config);
  });
});

describe("DEFAULT_HOUSE_MODEL_REF", () => {
  it("is the Errands tier (GPT-6 Luna) on the OpenAI platform key", () => {
    expect(DEFAULT_HOUSE_MODEL_REF).toBe("platform-openai/gpt-6-luna");
    expect(resolveHouseModel(DEFAULT_HOUSE_MODEL_REF)).toEqual({
      ref: "platform-openai/gpt-6-luna",
      provider: "openai",
      upstreamModelId: "gpt-6-luna",
    });
  });
});

const DEFAULT_USER_DIAL_FIELDS = {
  builderAgentModelRef: DEFAULT_USER_AGENT_MODEL_REF,
  builderAgentFallbackModelRef: DEFAULT_USER_AGENT_FALLBACK_MODEL_REF,
};

describe("parsePlatformModelConfig", () => {
  it("accepts a catalog model ref", () => {
    expect(parsePlatformModelConfig({
      freeTierModelRef: "anthropic/claude-haiku-4-5",
      opsAgentModelRef: "platform-openrouter/z-ai/glm-5.2",
    })).toEqual({
      freeTierModelRef: "anthropic/claude-haiku-4-5",
      opsAgentModelRef: "platform-openrouter/z-ai/glm-5.2",
      ...DEFAULT_USER_DIAL_FIELDS,
    });
    expect(
      parsePlatformModelConfig({
        freeTierModelRef: "platform-openrouter/deepseek/deepseek-v4-pro",
        opsAgentModelRef: "platform-openrouter/deepseek/deepseek-v4-pro",
      }),
    ).toEqual({
      freeTierModelRef: "platform-openrouter/deepseek/deepseek-v4-pro",
      opsAgentModelRef: "platform-openrouter/deepseek/deepseek-v4-pro",
      ...DEFAULT_USER_DIAL_FIELDS,
    });
  });

  it("defaults the new Ops dial for an existing free-tier-only document", () => {
    expect(parsePlatformModelConfig({ freeTierModelRef: "anthropic/claude-haiku-4-5" })).toEqual({
      freeTierModelRef: "anthropic/claude-haiku-4-5",
      opsAgentModelRef: DEFAULT_OPS_AGENT_MODEL_REF,
      ...DEFAULT_USER_DIAL_FIELDS,
    });
  });

  it("accepts a user agent dial from any catalog provider, fallback none included", () => {
    expect(parsePlatformModelConfig({
      freeTierModelRef: DEFAULT_HOUSE_MODEL_REF,
      builderAgentModelRef: "anthropic/claude-haiku-4-5",
      builderAgentFallbackModelRef: null,
    })).toEqual({
      freeTierModelRef: DEFAULT_HOUSE_MODEL_REF,
      opsAgentModelRef: DEFAULT_OPS_AGENT_MODEL_REF,
      builderAgentModelRef: "anthropic/claude-haiku-4-5",
      builderAgentFallbackModelRef: null,
    });
  });

  it("rejects user agent refs outside the catalog", () => {
    expect(parsePlatformModelConfig({
      freeTierModelRef: DEFAULT_HOUSE_MODEL_REF,
      builderAgentModelRef: "platform-openrouter/gone/model",
    })).toBeNull();
    expect(parsePlatformModelConfig({
      freeTierModelRef: DEFAULT_HOUSE_MODEL_REF,
      builderAgentFallbackModelRef: "z-ai/glm-5.2",
    })).toBeNull();
  });

  it("accepts only OpenRouter catalog models for the Ops Agent", () => {
    expect(parsePlatformModelConfig({
      freeTierModelRef: DEFAULT_HOUSE_MODEL_REF,
      opsAgentModelRef: "anthropic/claude-haiku-4-5",
    })).toBeNull();
    expect(parsePlatformModelConfig({
      freeTierModelRef: DEFAULT_HOUSE_MODEL_REF,
      opsAgentModelRef: "platform-openrouter/gone/model",
    })).toBeNull();
  });

  it("rejects refs outside the catalog", () => {
    expect(parsePlatformModelConfig({ freeTierModelRef: "anthropic/model-not-in-catalog" })).toBeNull();
    expect(parsePlatformModelConfig({ freeTierModelRef: "z-ai/glm-5.2" })).toBeNull();
    expect(parsePlatformModelConfig({ freeTierModelRef: "" })).toBeNull();
    expect(parsePlatformModelConfig({ freeTierModelRef: 42 })).toBeNull();
    expect(parsePlatformModelConfig({})).toBeNull();
    expect(parsePlatformModelConfig(null)).toBeNull();
    expect(parsePlatformModelConfig("anthropic/claude-haiku-4-5")).toBeNull();
  });
});

describe("User agent default dial", () => {
  it("compiles to the Everyday tier (GPT-6.1 Terra) on OpenAI direct with a GLM 5.2 fallback", () => {
    expect(DEFAULT_USER_AGENT_MODEL_REF).toBe("platform-openai/gpt-6.1-terra");
    expect(DEFAULT_USER_AGENT_FALLBACK_MODEL_REF).toBe("platform-openrouter/z-ai/glm-5.2");
    expect(resolveHouseModel(DEFAULT_USER_AGENT_MODEL_REF)).not.toBeNull();
    expect(resolveHouseModel(DEFAULT_USER_AGENT_FALLBACK_MODEL_REF!)).not.toBeNull();
  });

  it("reads the stored dial field-tolerantly — invalid refs fall back per field", () => {
    expect(userAgentModelDefaultFromDoc(undefined)).toEqual({
      primary: DEFAULT_USER_AGENT_MODEL_REF,
      fallbacks: [DEFAULT_USER_AGENT_FALLBACK_MODEL_REF],
    });
    expect(userAgentModelDefaultFromDoc({
      builderAgentModelRef: "anthropic/claude-haiku-4-5",
      builderAgentFallbackModelRef: "platform-openrouter/gone/model",
    })).toEqual({
      primary: "anthropic/claude-haiku-4-5",
      fallbacks: [DEFAULT_USER_AGENT_FALLBACK_MODEL_REF],
    });
    expect(userAgentModelDefaultFromDoc({
      builderAgentFallbackModelRef: null,
    })).toEqual({
      primary: DEFAULT_USER_AGENT_MODEL_REF,
      fallbacks: [],
    });
  });

  it("drops a fallback that duplicates the primary", () => {
    expect(userAgentModelDefaultFromDoc({
      builderAgentModelRef: "platform-openrouter/z-ai/glm-5.2",
      builderAgentFallbackModelRef: "platform-openrouter/z-ai/glm-5.2",
    })).toEqual({ primary: "platform-openrouter/z-ai/glm-5.2", fallbacks: [] });
  });

  it("validates the sync-wire stamp strictly — any bad ref voids the whole stamp", () => {
    expect(parseUserAgentModelDefault({
      primary: DEFAULT_USER_AGENT_MODEL_REF,
      fallbacks: ["platform-openrouter/z-ai/glm-5.2"],
    })).toEqual({
      primary: DEFAULT_USER_AGENT_MODEL_REF,
      fallbacks: ["platform-openrouter/z-ai/glm-5.2"],
    });
    expect(parseUserAgentModelDefault({ primary: DEFAULT_USER_AGENT_MODEL_REF, fallbacks: [] }))
      .toEqual({ primary: DEFAULT_USER_AGENT_MODEL_REF, fallbacks: [] });
    expect(parseUserAgentModelDefault(undefined)).toBeNull();
    expect(parseUserAgentModelDefault({ primary: "z-ai/glm-5.2", fallbacks: [] })).toBeNull();
    expect(parseUserAgentModelDefault({
      primary: DEFAULT_USER_AGENT_MODEL_REF,
      fallbacks: ["platform-openrouter/gone/model"],
    })).toBeNull();
    expect(parseUserAgentModelDefault({ primary: DEFAULT_USER_AGENT_MODEL_REF })).toBeNull();
  });
});

describe("resolveOpsAgentModel", () => {
  it("names the runtime model of an OpenRouter ref", () => {
    expect(resolveOpsAgentModel("platform-openrouter/anthropic/claude-fable-5.1")?.runtimeModelRef)
      .toBe("openrouter/anthropic/claude-fable-5.1");
  });

  it("rejects non-OpenRouter models", () => {
    expect(resolveOpsAgentModel("anthropic/claude-haiku-4-5")).toBeNull();
    expect(resolveOpsAgentModel("platform-openai/gpt-5.4-mini")).toBeNull();
  });
});

describe("resolveHouseModel", () => {
  it.each([
    ["anthropic/claude-haiku-4-5", "anthropic", "claude-haiku-4-5"],
    ["platform-openai/gpt-5.4-mini", "openai", "gpt-5.4-mini"],
    ["platform-openrouter/anthropic/claude-fable-5.1", "openrouter", "anthropic/claude-fable-5.1"],
    ["platform-openrouter/z-ai/glm-5.2", "openrouter", "z-ai/glm-5.2"],
    ["platform-openrouter/deepseek/deepseek-v4-pro", "openrouter", "deepseek/deepseek-v4-pro"],
  ])("splits %s into provider %s and upstream model %s", (ref, provider, upstreamModelId) => {
    expect(resolveHouseModel(ref)).toEqual({ ref, provider, upstreamModelId });
  });

  it("returns null for a ref outside the catalog", () => {
    expect(resolveHouseModel("claude-cli/claude-opus-4-8")).toBeNull();
    expect(resolveHouseModel("z-ai/glm-5.2")).toBeNull();
  });
});

const ALL_OFF = DEFAULT_PLATFORM_CONNECT_CONFIG.googleStages;
const SPLIT_STAGES = {
  calendar: "on",
  gmail: "allowlist",
  drive: "on",
  "drive-full": "allowlist",
  tasks: "on",
  contacts: "on",
} as const;

describe("parsePlatformConnectConfig", () => {
  it("accepts a full per-capability stage map and normalizes the allowlist", () => {
    expect(
      parsePlatformConnectConfig({ googleStages: SPLIT_STAGES, googleAllowlistUids: ["u1", " u2 ", ""] }),
    ).toEqual({ googleStages: SPLIT_STAGES, googleAllowlistUids: ["u1", "u2"] });
    expect(parsePlatformConnectConfig({ googleStages: ALL_OFF })).toEqual({
      googleStages: ALL_OFF,
      googleAllowlistUids: [],
    });
  });

  it("rejects an unknown capability key", () => {
    expect(
      parsePlatformConnectConfig({ googleStages: { ...ALL_OFF, voice: "on" } }),
    ).toBeNull();
  });

  it("rejects a map missing a capability key — no silent per-key default", () => {
    const { gmail: _gmail, ...missingGmail } = ALL_OFF;
    expect(parsePlatformConnectConfig({ googleStages: missingGmail })).toBeNull();
  });

  it("rejects the old global googleStage shape", () => {
    expect(parsePlatformConnectConfig({ googleStage: "on", googleAllowlistUids: ["u1"] })).toBeNull();
    expect(parsePlatformConnectConfig({ googleStage: "allowlist" })).toBeNull();
  });

  it("rejects unknown stages and malformed docs", () => {
    expect(parsePlatformConnectConfig({ googleStages: { ...ALL_OFF, gmail: "public" } })).toBeNull();
    expect(parsePlatformConnectConfig({ googleStages: { ...ALL_OFF, gmail: 42 } })).toBeNull();
    expect(parsePlatformConnectConfig({ googleStages: "on" })).toBeNull();
    expect(parsePlatformConnectConfig({ googleStages: ALL_OFF, googleAllowlistUids: "u1" })).toBeNull();
    expect(parsePlatformConnectConfig({ googleStages: ALL_OFF, googleAllowlistUids: [42] })).toBeNull();
    expect(parsePlatformConnectConfig({})).toBeNull();
    expect(parsePlatformConnectConfig(null)).toBeNull();
    expect(parsePlatformConnectConfig("on")).toBeNull();
  });

  it("ships dark: every capability off with an empty allowlist", () => {
    expect(GOOGLE_CONNECT_CAPABILITY_KEYS).toEqual([
      "calendar",
      "gmail",
      "drive",
      "drive-full",
      "tasks",
      "contacts",
    ]);
    expect(DEFAULT_PLATFORM_CONNECT_CONFIG).toEqual({
      googleStages: {
        calendar: "off",
        gmail: "off",
        drive: "off",
        "drive-full": "off",
        tasks: "off",
        contacts: "off",
      },
      googleAllowlistUids: [],
    });
    expect(PLATFORM_CONNECT_CONFIG_DOC).toBe("connect");
  });
});

describe("googleCapabilityConnectAllowed", () => {
  const config = { googleStages: SPLIT_STAGES, googleAllowlistUids: ["u1", "u2"] };

  it("an unreadable doc admits nobody to anything", () => {
    expect(googleCapabilityConnectAllowed(null, "u1", "calendar")).toBe(false);
    expect(googleConnectAllowed(null, "u1")).toBe(false);
  });

  it("on admits any authenticated uid to that capability but never a blank one", () => {
    expect(googleCapabilityConnectAllowed(config, "anyone", "calendar")).toBe(true);
    expect(googleCapabilityConnectAllowed(config, "", "calendar")).toBe(false);
  });

  it("allowlist admits exactly the listed uids to that capability", () => {
    expect(googleCapabilityConnectAllowed(config, "u1", "gmail")).toBe(true);
    expect(googleCapabilityConnectAllowed(config, "u3", "gmail")).toBe(false);
  });

  it("off admits nobody, listed or not", () => {
    const off = { googleStages: { ...SPLIT_STAGES, gmail: "off" as const }, googleAllowlistUids: ["u1"] };
    expect(googleCapabilityConnectAllowed(off, "u1", "gmail")).toBe(false);
    expect(googleCapabilityConnectAllowed(off, "u1", "calendar")).toBe(true);
  });

  it("googleConnectAllowed is true when any capability admits the uid", () => {
    expect(googleConnectAllowed({ googleStages: ALL_OFF, googleAllowlistUids: ["u1"] }, "u1")).toBe(false);
    expect(googleConnectAllowed({ googleStages: { ...ALL_OFF, gmail: "allowlist" }, googleAllowlistUids: ["u1"] }, "u1")).toBe(true);
    expect(googleConnectAllowed({ googleStages: { ...ALL_OFF, gmail: "allowlist" }, googleAllowlistUids: ["u1"] }, "u3")).toBe(false);
  });
});

describe("googleConsentPermission", () => {
  const config = { googleStages: SPLIT_STAGES, googleAllowlistUids: ["u1"] };

  it("keeps every requested capability the uid may start", () => {
    expect(googleConsentPermission(config, "u1", ["calendar", "gmail"])).toEqual({
      permitted: ["calendar", "gmail"],
      excluded: [],
    });
  });

  it("drops only the disallowed capabilities from a mixed request, preserving order", () => {
    expect(googleConsentPermission(config, "u3", ["gmail", "calendar", "drive-full", "tasks"])).toEqual({
      permitted: ["calendar", "tasks"],
      excluded: ["gmail", "drive-full"],
    });
  });

  it("leaves nothing permitted when every requested capability is disallowed", () => {
    expect(googleConsentPermission(config, "u3", ["gmail", "drive-full"])).toEqual({
      permitted: [],
      excluded: ["gmail", "drive-full"],
    });
    expect(googleConsentPermission({ googleStages: ALL_OFF, googleAllowlistUids: ["u1"] }, "u1", ["calendar"])).toEqual({
      permitted: [],
      excluded: ["calendar"],
    });
  });
});
