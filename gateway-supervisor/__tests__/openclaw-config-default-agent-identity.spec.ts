import { describe, it, expect } from "vitest";
import {
  buildProjectAgents,
  buildSafeDefaultAgent,
  buildUserAgent,
  platformOpenAiEmbeddingMemorySearch,
  platformOpenAiEmbeddingsEnabled,
  resolveDefaultAgentIdentity,
  SAFE_DEFAULT_AGENT_ID,
  type UserAgentInput,
} from "../lib/openclaw-config-users.js";
import { composeBrokerUserMountConfig } from "../lib/user-lifecycle-broker-adapter.js";
import {
  reconcileSharedGatewayAgentEntry,
  SHARED_UNKNOWN_AGENT_ALLOWED_TOOLS,
} from "@octogee/core/system-config-invariants";

const DEFAULT_AGENT = { name: "Octo", emoji: "🐙", model: "platform-openrouter/z-ai/glm-5.2" };

function mkUser(overrides: Partial<UserAgentInput> = {}): UserAgentInput {
  return {
    uid: "uid-chris",
    slug: "chris-builds-a3f2",
    customerDir: "/home/node/.openclaw/customers/chris-builds-a3f2",
    agentDir: "/home/node/.openclaw/agents/octogee-chris-builds-a3f2-coach/agent",
    defaultAgent: DEFAULT_AGENT,
    ...overrides,
  };
}

describe("resolveDefaultAgentIdentity", () => {
  const DEFAULTS = { name: "Octo", emoji: "🐙" };

  it("returns defaults when custom is undefined", () => {
    expect(resolveDefaultAgentIdentity(undefined, DEFAULTS)).toEqual(DEFAULTS);
  });

  it("uses the customized name + emoji when both are set", () => {
    expect(
      resolveDefaultAgentIdentity({ name: "Scout", emoji: "🧠" }, DEFAULTS),
    ).toEqual({ name: "Scout", emoji: "🧠" });
  });

  it("falls back to default emoji when only name is customized", () => {
    expect(
      resolveDefaultAgentIdentity({ name: "Scout", emoji: "" }, DEFAULTS),
    ).toEqual({ name: "Scout", emoji: "🐙" });
  });

  it("falls back to default name when only emoji is customized", () => {
    expect(
      resolveDefaultAgentIdentity({ name: "", emoji: "🧠" }, DEFAULTS),
    ).toEqual({ name: "Octo", emoji: "🧠" });
  });

  it("treats empty strings as missing (regression guard against `||` → `??` refactor)", () => {
    expect(
      resolveDefaultAgentIdentity({ name: "", emoji: "" }, DEFAULTS),
    ).toEqual(DEFAULTS);
  });
});

describe("buildUserAgent", () => {
  it("writes the user's agent identity into the agent's identity block", () => {
    const agent = buildUserAgent(
      mkUser({ defaultAgent: { name: "Scout", emoji: "🧠", model: "anthropic/claude-sonnet-4-6" } }),
    );
    expect(agent.identity).toEqual({ name: "Scout", emoji: "🧠" });
  });

  it("falls back to platform default identity when caller supplies the shared defaults", () => {
    const agent = buildUserAgent(mkUser());
    expect(agent.identity).toEqual({ name: "Octo", emoji: "🐙" });
  });

  it("does NOT write a `mattermost` key on the agent (OpenClaw schema rejects it)", () => {
    const agent = buildUserAgent(mkUser());
    expect(agent).not.toHaveProperty("mattermost");
  });

  it("preserves the stable agent shape without retired heartbeat config", () => {
    const agent = buildUserAgent(mkUser());
    expect(agent).not.toHaveProperty("heartbeat");
    expect(agent).toMatchObject({
      id: "octogee-chris-builds-a3f2-coach",
      name: "Octo (chris-builds-a3f2)",
      workspace: "/home/node/.openclaw/customers/chris-builds-a3f2",
      agentDir: "/home/node/.openclaw/agents/octogee-chris-builds-a3f2-coach/agent",
      model: "platform-openrouter/z-ai/glm-5.2",
      tools: { fs: { workspaceOnly: true } },
    });
  });

  it("locks a shared-gateway agent down but hands a isolated gateway agent its full OpenClaw", () => {
    const shared = buildUserAgent(mkUser());
    expect(shared.tools).toMatchObject({
      profile: "coding",
      deny: expect.arrayContaining(["exec", "process", "subagents", "terminal", "browser"]),
      fs: { workspaceOnly: true },
    });

    const user = buildUserAgent(mkUser({ hostCode: "builder-full" }));
    expect(user).not.toHaveProperty("tools");
  });

  it("threads the user's slug into the agent display name", () => {
    const agent = buildUserAgent(
      mkUser({ slug: "chris-shop", defaultAgent: { ...DEFAULT_AGENT, name: "Scout" } }),
    );
    expect(agent.name).toBe("Scout (chris-shop)");
  });

  it("emits caller-provided memory search at the native canonical path", () => {
    const memorySearch = platformOpenAiEmbeddingMemorySearch(
      "octogee-chris-builds-a3f2-coach",
      {},
    );

    const agent = buildUserAgent(mkUser({ memorySearch }));

    expect(agent).not.toHaveProperty("memorySearch");
    expect(agent).toHaveProperty("memory.search", {
      provider: "openai-compatible",
      remote: {
        baseUrl: "http://llm-broker:3010/v1",
        apiKey: {
          source: "exec",
          provider: "gcp-secret-manager",
          id: "agent-embedding-token-openai-octogee-chris-builds-a3f2-coach",
        },
      },
      model: "text-embedding-3-small",
    });
  });
});

describe("platformOpenAiEmbeddingMemorySearch", () => {
  it("normalizes the operator-selected endpoint and model", () => {
    expect(
      platformOpenAiEmbeddingMemorySearch("octogee-alice-coach", {
        PLATFORM_OPENAI_BASE_URL: "https://llm-broker.example.test/v1/",
        OPENAI_EMBEDDINGS_MODEL: "custom-embed-v1",
      }),
    ).toEqual({
      provider: "openai-compatible",
      remote: {
        baseUrl: "https://llm-broker.example.test/v1",
        apiKey: {
          source: "exec",
          provider: "gcp-secret-manager",
          id: "agent-embedding-token-openai-octogee-alice-coach",
        },
      },
      model: "custom-embed-v1",
    });
  });

  it("treats only explicit true-like env values as enabled", () => {
    expect(platformOpenAiEmbeddingsEnabled({ OPENAI_EMBEDDINGS_ENABLED: "true" })).toBe(true);
    expect(platformOpenAiEmbeddingsEnabled({ OPENAI_EMBEDDINGS_ENABLED: "1" })).toBe(true);
    expect(platformOpenAiEmbeddingsEnabled({ OPENAI_EMBEDDINGS_ENABLED: "false" })).toBe(false);
    expect(platformOpenAiEmbeddingsEnabled({})).toBe(false);
  });
});

describe("composeBrokerUserMountConfig Shared tools.allow transition", () => {
  function applyMergePatch(target: unknown, patch: unknown): unknown {
    if (patch === null || typeof patch !== "object" || Array.isArray(patch)) return structuredClone(patch);
    const base = target !== null && typeof target === "object" && !Array.isArray(target)
      ? structuredClone(target as Record<string, unknown>)
      : {};
    for (const [key, value] of Object.entries(patch as Record<string, unknown>)) {
      if (value === null) delete base[key];
      else base[key] = applyMergePatch(base[key], value);
    }
    return base;
  }

  it("clears existing Shared tools.allow via allow: null for coach and project agents on restore without colliding with unmatched route", () => {
    const slug = "lin";
    const coachId = `octogee-${slug}-coach`;
    const tideId = `octogee-${slug}-proj-tidemxi4ech7-coach`;
    const harborId = `octogee-${slug}-proj-harbormxi4dfkx-coach`;
    const current = {
      agents: {
        ownership: "explicit",
        entries: {
          [SAFE_DEFAULT_AGENT_ID]: reconcileSharedGatewayAgentEntry(SAFE_DEFAULT_AGENT_ID, {
            name: "Unmatched Mattermost route",
            workspace: `/home/node/.openclaw/workspace-${SAFE_DEFAULT_AGENT_ID}`,
          }),
          [coachId]: reconcileSharedGatewayAgentEntry(coachId, {
            workspace: `/home/node/.openclaw/customers/${slug}`,
          }),
          [tideId]: reconcileSharedGatewayAgentEntry(tideId, {
            workspace: `/home/node/.openclaw/customers/${slug}/projects/tidemxi4ech7`,
          }),
        },
      },
      bindings: [],
      channels: { mattermost: { accounts: {} } },
    };

    const coachEntry = buildUserAgent({
      uid: "uid-lin",
      slug,
      customerDir: `/home/node/.openclaw/customers/${slug}`,
      agentDir: `/home/node/.openclaw/agents/${coachId}/agent`,
      defaultAgent: DEFAULT_AGENT,
      hostCode: "customer-restricted",
    });
    const projectEntries = buildProjectAgents({
      slug,
      customerDir: `/home/node/.openclaw/customers/${slug}`,
      agentsDir: "/home/node/.openclaw/agents",
      defaultAgent: DEFAULT_AGENT,
      hostCode: "customer-restricted",
      projectAgents: [
        { projectId: "tidemxi4ech7", enabled: true, mmUserId: "mm-tide", token: "tok-tide" },
        { projectId: "harbormxi4dfkx", enabled: true, mmUserId: "mm-harbor", token: "tok-harbor" },
      ],
    });

    const { patch, replacePaths } = composeBrokerUserMountConfig(current, {
      snapshot: { uid: "uid-lin", slug, gatewayId: "shared-a", status: "complete", byotActive: false } as never,
      brokerSnapshot: { uid: "uid-lin", slug, gatewayId: "shared-a", status: "complete", channels: [], projects: [] } as never,
      isolatedGateway: false,
      evictionSlugs: [],
      projectAgents: [],
      identity: { name: "Octo", emoji: "🐙" },
      defaultAgentModelDefaults: null,
      agentEntry: coachEntry,
      userAgentEntries: [coachEntry, ...projectEntries],
      accountId: `${slug}-coach`,
      accountEntry: { baseUrl: "http://mm", botToken: { source: "file", provider: "octogee-mattermost", id: `/${slug}-coach` }, threadSessionScope: "channel" },
      projectAccounts: {},
      bindings: [],
      normalizeAccountEndpoints: false,
    });

    const entries = (patch as { agents: { entries: Record<string, Record<string, unknown>> } }).agents.entries;
    expect((entries[coachId].tools as Record<string, unknown>).allow).toBeNull();
    expect((entries[tideId].tools as Record<string, unknown>).allow).toBeNull();
    expect(entries[harborId].tools as Record<string, unknown>).not.toHaveProperty("allow");
    expect(replacePaths).toEqual(expect.arrayContaining([
      `agents.entries.${coachId}.tools.allow`,
      `agents.entries.${tideId}.tools.allow`,
    ]));

    const safeDefault = buildSafeDefaultAgent();
    expect((safeDefault.tools as Record<string, unknown>).allow).toEqual([...SHARED_UNKNOWN_AGENT_ALLOWED_TOOLS]);
    expect(safeDefault.tools as Record<string, unknown>).not.toHaveProperty("alsoAllow");

    const merged = applyMergePatch(current, patch) as {
      agents: { entries: Record<string, { tools?: Record<string, unknown> }> };
    };
    for (const [id, entry] of Object.entries(merged.agents.entries)) {
      if (!entry.tools) continue;
      expect(
        entry.tools.allow !== undefined && entry.tools.alsoAllow !== undefined,
        `${id} must not have both allow and alsoAllow`,
      ).toBe(false);
    }
  });
});
