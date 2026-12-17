import type {
  ModelCatalogEntry,
  ModelInputModality,
  ModelReasoningEffort,
  ModelTokenPricing,
} from "./model-catalog.js";

const CLAUDE_MODELS: readonly {
  id: string;
  label: string;
  vertexId?: string;
  reasoningEfforts: readonly ModelReasoningEffort[];
  contextTokens?: number;
  input?: readonly ModelInputModality[];
}[] = [
  ...[
    ["claude-opus-5-5", "Claude Opus 5.5"],
    ["claude-sonnet-5-5", "Claude Sonnet 5.5"],
    ["claude-haiku-5-5", "Claude Haiku 5.5"],
  ].map(([id, label]) => ({
    id, label, contextTokens: 1_000_000,
    input: ["text", "image"] as const, reasoningEfforts: ["high", "xhigh"] as const,
  })),
  ...[
    ["claude-fable-5-1", "Claude Fable 5.1"],
    ["claude-opus-5", "Claude Opus 5"],
    ["claude-sonnet-5", "Claude Sonnet 5"],
    ["claude-opus-4-8", "Claude Opus 4.8"],
  ].map(([id, label]) => ({
    id, label, vertexId: id, contextTokens: 1_000_000,
    input: ["text", "image"] as const, reasoningEfforts: ["high"] as const,
  })),
  { id: "claude-sonnet-4-6", label: "Claude Sonnet 4.6", vertexId: "claude-sonnet-4-6", reasoningEfforts: [] },
  { id: "claude-haiku-4-5", label: "Claude Haiku 4.5", vertexId: "claude-haiku-4-5@20251001", reasoningEfforts: [] },
];

export const DIRECT_MODEL_CATALOG: readonly ModelCatalogEntry[] = [
  ...CLAUDE_MODELS.map(({ vertexId: _vertexId, id, ...rest }): ModelCatalogEntry => ({
    ...rest, provider: "anthropic", id: `anthropic/${id}`, source: "openclaw-release", aliases: [id],
  })),
  {
    provider: "openai",
    id: "gpt-6.3-astra",
    label: "GPT-6.3 Astra",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 8, outputPerMTok: 40, cacheReadPerMTok: 0.4, cacheWritePerMTok: 10 },
    pricingOverrides: [{ aboveInputTokens: 272_000, inputPerMTok: 16, outputPerMTok: 60, cacheReadPerMTok: 0.8, cacheWritePerMTok: 20 }],
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-6.2-astra",
    label: "GPT-6.2 Astra",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 8, outputPerMTok: 40, cacheReadPerMTok: 0.4, cacheWritePerMTok: 10 },
    pricingOverrides: [{ aboveInputTokens: 272_000, inputPerMTok: 16, outputPerMTok: 60, cacheReadPerMTok: 0.8, cacheWritePerMTok: 20 }],
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-6.2-sol",
    label: "GPT-6.2 Sol",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 2, outputPerMTok: 10, cacheReadPerMTok: 0.1, cacheWritePerMTok: 2.5 },
    pricingOverrides: [{ aboveInputTokens: 272_000, inputPerMTok: 4, outputPerMTok: 15, cacheReadPerMTok: 0.2, cacheWritePerMTok: 5 }],
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-6-luna",
    label: "GPT-6 Luna",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 0.1, outputPerMTok: 0.5, cacheReadPerMTok: 0.01, cacheWritePerMTok: 0.125 },
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-6.1-terra",
    label: "GPT-6.1 Terra",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 1, outputPerMTok: 5, cacheReadPerMTok: 0.05, cacheWritePerMTok: 1.25 },
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-6.1-sol",
    label: "GPT-6.1 Sol",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 2, outputPerMTok: 10, cacheReadPerMTok: 0.1, cacheWritePerMTok: 2.5 },
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-6-sol",
    label: "GPT-6 Sol",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 2, outputPerMTok: 10, cacheReadPerMTok: 0.2, cacheWritePerMTok: 2.5 },
    pricingOverrides: [{ aboveInputTokens: 272_000, inputPerMTok: 4, outputPerMTok: 15, cacheReadPerMTok: 0.4, cacheWritePerMTok: 5 }],
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-6-astra",
    label: "GPT-6 Astra",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 10, outputPerMTok: 50, cacheReadPerMTok: 1.0, cacheWritePerMTok: 12.5 },
    pricingOverrides: [{ aboveInputTokens: 272_000, inputPerMTok: 20, outputPerMTok: 75.0, cacheReadPerMTok: 2.0, cacheWritePerMTok: 25.0 }],
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-5.6-sol",
    label: "GPT-5.6 Sol",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 4, outputPerMTok: 20, cacheReadPerMTok: 0.4, cacheWritePerMTok: 5.0 },
    pricingOverrides: [{ aboveInputTokens: 272_000, inputPerMTok: 8, outputPerMTok: 30.0, cacheReadPerMTok: 0.8, cacheWritePerMTok: 10.0 }],
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-5.6-terra",
    label: "GPT-5.6 Terra",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 2, outputPerMTok: 12, cacheReadPerMTok: 0.2, cacheWritePerMTok: 2.5 },
    pricingOverrides: [{ aboveInputTokens: 272_000, inputPerMTok: 4, outputPerMTok: 18.0, cacheReadPerMTok: 0.4, cacheWritePerMTok: 5.0 }],
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-5.6-luna",
    label: "GPT-5.6 Luna",
    source: "openai",
    contextTokens: 1_050_000,
    maxOutputTokens: 128_000,
    input: ["text", "image"],
    reasoning: true,
    pricing: { inputPerMTok: 0.2, outputPerMTok: 1.2, cacheReadPerMTok: 0.02, cacheWritePerMTok: 0.25 },
    pricingOverrides: [{ aboveInputTokens: 272_000, inputPerMTok: 0.4, outputPerMTok: 1.8, cacheReadPerMTok: 0.04, cacheWritePerMTok: 0.5 }],
    reasoningEfforts: ["high", "xhigh"],
  },
  {
    provider: "openai",
    id: "gpt-5.4-mini",
    label: "GPT-5.4 Mini",
    source: "openai",
    contextTokens: 400_000,
    input: ["text", "image"],
    reasoningEfforts: [],
  },
];

export const META_MODEL_ENTRY: ModelCatalogEntry = {
  provider: "meta", id: "muse-ember-1.0", label: "Muse Ember (max)", source: "meta",
  contextTokens: 1_048_576, maxOutputTokens: 524_288, input: ["text", "image"],
  reasoning: true, reasoningEfforts: [],
  pricing: { inputPerMTok: 0.10, outputPerMTok: 0.50, cacheReadPerMTok: 0.004, cacheWritePerMTok: 0 },
  pricingOverrides: [{ aboveInputTokens: 200_000, inputPerMTok: 0.30, outputPerMTok: 1.50, cacheReadPerMTok: 0.012 }],
};

export function projectOpenRouterCatalogEntries(
  openRouterEntries: readonly ModelCatalogEntry[],
): readonly ModelCatalogEntry[] {
  return openRouterEntries
    .filter((entry) => entry.id !== "google/gemini-3.1-flash-lite-preview")
    .map((entry): ModelCatalogEntry => entry.id === "z-ai/glm-5.2"
      ? { ...entry, reasoningEfforts: ["high", "xhigh"], defaultReasoningEffort: "xhigh" }
      : entry);
}

export function buildModelCatalog(
  openRouterEntries: readonly ModelCatalogEntry[],
): readonly ModelCatalogEntry[] {
  return [
    ...DIRECT_MODEL_CATALOG,
    META_MODEL_ENTRY,
    ...projectOpenRouterCatalogEntries(openRouterEntries),
  ];
}

const VERTEX_GEMINI_MODELS: readonly {
  id: string;
  label: string;
  pricing: ModelTokenPricing;
  pricingOverrides?: ModelCatalogEntry["pricingOverrides"];
}[] = [
  {
    id: "gemini-3.1-flash-lite",
    label: "Gemini 3.1 Flash Lite",
    pricing: { inputPerMTok: 0.25, outputPerMTok: 1.5, cacheReadPerMTok: 0.025, cacheWritePerMTok: 0 },
  },
  {
    id: "gemini-3.5-flash-lite",
    label: "Gemini 3.5 Flash Lite",
    pricing: { inputPerMTok: 0.3, outputPerMTok: 2.5, cacheReadPerMTok: 0.03, cacheWritePerMTok: 0 },
  },
  {
    id: "gemini-3-flash-preview",
    label: "Gemini 3 Flash Preview",
    pricing: { inputPerMTok: 0.5, outputPerMTok: 3, cacheReadPerMTok: 0.05, cacheWritePerMTok: 0 },
  },
  {
    id: "gemini-3.8-flash",
    label: "Gemini 3.8 Flash",
    pricing: { inputPerMTok: 1.5, outputPerMTok: 7.5, cacheReadPerMTok: 0.15, cacheWritePerMTok: 0 },
  },
  {
    id: "gemini-3.5-flash",
    label: "Gemini 3.5 Flash",
    pricing: { inputPerMTok: 1.5, outputPerMTok: 9, cacheReadPerMTok: 0.15, cacheWritePerMTok: 0 },
  },
  {
    id: "gemini-3.1-pro-preview",
    label: "Gemini 3.1 Pro Preview",
    pricing: { inputPerMTok: 2, outputPerMTok: 12, cacheReadPerMTok: 0.2, cacheWritePerMTok: 0 },
    pricingOverrides: [{ aboveInputTokens: 200_000, inputPerMTok: 4, outputPerMTok: 18, cacheReadPerMTok: 0.4, cacheWritePerMTok: 0 }],
  },
  {
    id: "gemini-4-hydrogen",
    label: "Gemini 4 Hydrogen",
    pricing: { inputPerMTok: 1.5, outputPerMTok: 7.5, cacheReadPerMTok: 0.075, cacheWritePerMTok: 0 },
  },
  {
    id: "gemini-4-neon",
    label: "Gemini 4 Neon",
    pricing: { inputPerMTok: 3, outputPerMTok: 15, cacheReadPerMTok: 0.15, cacheWritePerMTok: 0 },
  },
  {
    id: "gemini-4-carbon",
    label: "Gemini 4 Carbon",
    pricing: { inputPerMTok: 4, outputPerMTok: 20, cacheReadPerMTok: 0.2, cacheWritePerMTok: 0 },
  },
];

export const VERTEX_MODEL_CATALOG: readonly ModelCatalogEntry[] = [
  ...CLAUDE_MODELS.flatMap(
    ({ vertexId, id, ...rest }): ModelCatalogEntry[] => vertexId ? [{
      ...rest,
      provider: "vertex",
      id: `vertex/${id}`,
      source: "vertex",
      api: "anthropic-messages",
      aliases: [id],
      upstreamId: vertexId,
    }] : [],
  ),
  ...VERTEX_GEMINI_MODELS.map(
    ({ id, label, pricing, pricingOverrides }): ModelCatalogEntry => ({
      provider: "vertex",
      id: `vertex/${id}`,
      label,
      source: "vertex",
      api: "openai-completions",
      aliases: [id],
      upstreamId: `google/${id}`,
      contextTokens: 1_048_576,
      maxOutputTokens: 65_536,
      input: ["text", "image"],
      reasoning: true,
      reasoningEfforts: ["high"],
      pricing,
      ...(pricingOverrides ? { pricingOverrides } : {}),
    }),
  ),
];

export function catalogModelRef(entry: Pick<ModelCatalogEntry, "provider" | "id">): string {
  if (entry.provider === "openrouter") return `platform-openrouter/${entry.id}`;
  if (entry.provider === "meta") return `platform-meta/${entry.id}`;
  if (entry.provider === "openai") return `platform-openai/${entry.id}`;
  if (entry.provider === "vertex") return `platform-vertex/${entry.id.replace(/^vertex\//, "")}`;
  return entry.id;
}
