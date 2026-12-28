import { DIRECT_MODEL_CATALOG, META_MODEL_ENTRY, VERTEX_MODEL_CATALOG } from "./model-catalog-direct.js";
import { OPENROUTER_MODEL_CATALOG } from "./openrouter-model-catalog.generated.js";

export { DIRECT_MODEL_CATALOG, META_MODEL_ENTRY, VERTEX_MODEL_CATALOG, OPENROUTER_MODEL_CATALOG };

export const MODEL_CATALOG_PROVIDERS = ["anthropic", "openrouter", "openai", "vertex", "meta"] as const;
export type ModelCatalogProvider = (typeof MODEL_CATALOG_PROVIDERS)[number];

export const MODEL_REASONING_EFFORTS = ["high", "xhigh"] as const;
export type ModelReasoningEffort = (typeof MODEL_REASONING_EFFORTS)[number];

export type ModelCatalogSource = "openclaw-release" | "openrouter" | "openai" | "vertex" | "meta";
export type ModelCatalogApi = "anthropic-messages" | "openai-completions" | "openai-responses";
export const MODEL_INPUT_MODALITIES = ["text", "image"] as const;
export type ModelInputModality = (typeof MODEL_INPUT_MODALITIES)[number];

export interface ModelTokenPricing {
  inputPerMTok: number;
  outputPerMTok: number;
  cacheReadPerMTok: number;
  cacheWritePerMTok: number;
}

export interface ModelCatalogEntry {
  provider: ModelCatalogProvider;
  id: string;
  label: string;
  source: ModelCatalogSource;
  api?: ModelCatalogApi;
  aliases?: readonly string[];
  upstreamId?: string;
  contextTokens?: number;
  input?: readonly ModelInputModality[];
  maxOutputTokens?: number;
  reasoning?: boolean;
  pricing?: ModelTokenPricing;
  pricingOverrides?: readonly (Partial<ModelTokenPricing> & { aboveInputTokens: number })[];
  reasoningEfforts: readonly ModelReasoningEffort[];
  defaultReasoningEffort?: ModelReasoningEffort;
}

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

export const MODEL_CATALOG: readonly ModelCatalogEntry[] = buildModelCatalog(OPENROUTER_MODEL_CATALOG);

const BROKER_MODEL_CATALOG: readonly ModelCatalogEntry[] = [...MODEL_CATALOG, ...VERTEX_MODEL_CATALOG];

export function isModelCatalogProvider(value: unknown): value is ModelCatalogProvider {
  return (MODEL_CATALOG_PROVIDERS as readonly unknown[]).includes(value);
}

export function isModelReasoningEffort(value: unknown): value is ModelReasoningEffort {
  return value === "high" || value === "xhigh";
}

export function modelCatalogForProvider(
  provider: ModelCatalogProvider,
): readonly ModelCatalogEntry[] {
  return BROKER_MODEL_CATALOG.filter((entry) => entry.provider === provider);
}

export function modelCatalogEntryFor(
  provider: ModelCatalogProvider,
  model: string,
): ModelCatalogEntry | null {
  return BROKER_MODEL_CATALOG.find(
    (entry) =>
      entry.provider === provider &&
      (entry.id === model || entry.upstreamId === model || Boolean(entry.aliases?.includes(model))),
  ) ?? null;
}
