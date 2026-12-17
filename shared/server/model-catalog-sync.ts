import { existsSync } from "node:fs";
import { readFile, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import type { ModelCatalogEntry } from "../types/model-catalog.js";
import {
  buildModelCatalog,
  catalogModelRef,
  DIRECT_MODEL_CATALOG,
  projectOpenRouterCatalogEntries,
  VERTEX_MODEL_CATALOG,
} from "../types/model-catalog-direct.js";
import { parseOpenRouterCatalog } from "../types/openrouter-catalog.js";

export const OPENROUTER_CATALOG_SOURCE =
  "https://openrouter.ai/api/v1/models?supported_parameters=tools";

const DEFAULT_REPO_ROOT = resolve(fileURLToPath(new URL("../../..", import.meta.url)));

export const CATALOG_OUTPUT_PATHS = {
  openrouterTs: "shared/types/openrouter-model-catalog.generated.ts",
  coreGoJson: "core/go/modelcatalog/catalog.json",
  prebootGo: "gateway-supervisor/go/internal/prebootconfig/openrouter_catalog_data.go",
  brokerGo: "llm-broker/go/internal/broker/openrouter_catalog.go",
} as const;

export interface UntrackedDirectModel {
  provider: string;
  id: string;
  name: string;
  cost: Record<string, unknown>;
}

export interface RefreshModelCatalogOptions {
  repoRoot?: string;
  source?: string;
  today?: string;
  fetchImpl?: typeof fetch;
  syncOnly?: boolean;
  inputFile?: string;
  payload?: unknown;
  openclawCheckout?: string;
}

export interface RefreshModelCatalogResult {
  source: string;
  updatedAt: string;
  openrouterCount: number;
  written: string[];
  untrackedDirectModels: UntrackedDirectModel[];
}

export function renderOpenRouterTs(
  entries: readonly ModelCatalogEntry[],
  updatedAt: string,
  source = OPENROUTER_CATALOG_SOURCE,
): string {
  return [
    'import type { ModelCatalogEntry } from "./model-catalog.js";',
    "",
    `export const OPENROUTER_CATALOG_SOURCE = ${JSON.stringify(source)};`,
    `export const OPENROUTER_CATALOG_UPDATED_AT = ${JSON.stringify(updatedAt)};`,
    "export const OPENROUTER_MODEL_CATALOG: readonly ModelCatalogEntry[] = [",
    ...entries.map((entry) => `  ${JSON.stringify(entry)},`),
    "];",
    "",
  ].join("\n");
}

function coreCatalogRow(entry: ModelCatalogEntry, hidden: boolean): Record<string, unknown> {
  const row: Record<string, unknown> = {
    ref: catalogModelRef(entry),
    provider: entry.provider,
    id: entry.id,
    label: entry.label,
    billing: "platform",
  };
  if (typeof entry.contextTokens === "number") row.contextTokens = entry.contextTokens;
  row.reasoningEfforts = entry.reasoningEfforts;
  if (entry.defaultReasoningEffort) row.defaultReasoningEffort = entry.defaultReasoningEffort;
  if (hidden) row.hidden = true;
  return row;
}

export function renderCoreCatalogJson(openRouterEntries: readonly ModelCatalogEntry[]): string {
  const visible = buildModelCatalog(openRouterEntries).map((entry) => coreCatalogRow(entry, false));
  const hidden = VERTEX_MODEL_CATALOG.map((entry) => coreCatalogRow(entry, true));
  const rows = [...visible, ...hidden];
  return [
    "[",
    ...rows.map((row, index) => `  ${JSON.stringify(row)}${index < rows.length - 1 ? "," : ""}`),
    "]",
    "",
  ].join("\n");
}

function formatPrebootEntry(entry: ModelCatalogEntry): string {
  const fields = [
    `Provider: ${JSON.stringify(entry.provider)}`,
    `ID: ${JSON.stringify(entry.id)}`,
  ];
  if (typeof entry.contextTokens === "number") {
    fields.push(`ContextTokens: ${entry.contextTokens}`);
  }
  if (Array.isArray(entry.input) && entry.input.length > 0) {
    fields.push(`Input: []string{${entry.input.map((v) => JSON.stringify(v)).join(", ")}}`);
  }
  if (typeof entry.maxOutputTokens === "number") {
    fields.push(`HasMaxOutputTokens: true`, `MaxOutputTokens: ${entry.maxOutputTokens}`);
  }
  if (typeof entry.reasoning === "boolean") {
    fields.push(`HasReasoning: true`, `Reasoning: ${entry.reasoning}`);
  }
  return `\t{${fields.join(", ")}},`;
}

export function renderPrebootOpenRouterGo(openRouterEntries: readonly ModelCatalogEntry[]): string {
  const projected = projectOpenRouterCatalogEntries(openRouterEntries);
  return [
    "package prebootconfig",
    "",
    "var openRouterCatalogEntries = []ModelCatalogEntry{",
    ...projected.map(formatPrebootEntry),
    "}",
    "",
  ].join("\n");
}

export function renderBrokerOpenRouterGo(openRouterEntries: readonly ModelCatalogEntry[]): string {
  const json = JSON.stringify(openRouterEntries);
  const literal = json.includes("`") ? JSON.stringify(json) : `\`${json}\``;
  return [
    "package broker",
    "",
    `const openrouterCatalogJSON = ${literal}`,
    "",
  ].join("\n");
}

const UPDATED_AT_PREFIX = 'export const OPENROUTER_CATALOG_UPDATED_AT = "';
const CATALOG_ARRAY_PREFIX =
  "export const OPENROUTER_MODEL_CATALOG: readonly ModelCatalogEntry[] = ";

function extractUpdatedAt(sourceText: string): string {
  const start = sourceText.indexOf(UPDATED_AT_PREFIX);
  if (start === -1) return new Date().toISOString().slice(0, 10);
  const valueStart = start + UPDATED_AT_PREFIX.length;
  const end = sourceText.indexOf('";', valueStart);
  return end === -1 ? new Date().toISOString().slice(0, 10) : sourceText.slice(valueStart, end);
}

export function readExistingOpenRouterTs(sourceText: string): {
  entries: ModelCatalogEntry[];
  updatedAt: string;
} {
  const start = sourceText.indexOf(CATALOG_ARRAY_PREFIX);
  if (start === -1) {
    throw new Error("Could not parse OPENROUTER_MODEL_CATALOG from generated TypeScript catalog");
  }
  const arrayStart = start + CATALOG_ARRAY_PREFIX.length;
  const end = sourceText.indexOf("];", arrayStart);
  if (end === -1) {
    throw new Error("Could not find end of OPENROUTER_MODEL_CATALOG array");
  }
  const rawInner = sourceText.slice(arrayStart + 1, end).trimEnd();
  const normalizedInner = rawInner.endsWith(",") ? rawInner.slice(0, -1) : rawInner;
  const entries = JSON.parse(`[${normalizedInner}]`) as ModelCatalogEntry[];
  return {
    entries,
    updatedAt: extractUpdatedAt(sourceText),
  };
}

function hasPositiveModelCost(model: Record<string, unknown>): boolean {
  const cost = model.cost as Record<string, unknown> | undefined;
  if (!cost || typeof cost !== "object") return false;
  return (typeof cost.input === "number" && cost.input > 0) ||
    (typeof cost.output === "number" && cost.output > 0);
}

async function readBundledManifestModels(
  manifestPath: string,
  providerKey: string,
): Promise<Record<string, unknown>[]> {
  if (!existsSync(manifestPath)) return [];
  const raw = await readFile(manifestPath, "utf8");
  const parsed = JSON.parse(raw) as {
    modelCatalog?: { providers?: Record<string, { models?: unknown }> };
  };
  const models = parsed?.modelCatalog?.providers?.[providerKey]?.models;
  return Array.isArray(models) ? (models as Record<string, unknown>[]) : [];
}

function knownDirectIds(): Record<"anthropic" | "openai" | "google", Set<string>> {
  const anthropic = new Set(
    DIRECT_MODEL_CATALOG.filter((e) => e.provider === "anthropic").flatMap((e) => [
      e.id.replace(/^anthropic\//, ""),
      ...(e.aliases ?? []),
    ]),
  );
  const openai = new Set(
    DIRECT_MODEL_CATALOG.filter((e) => e.provider === "openai").map((e) => e.id),
  );
  const google = new Set(
    VERTEX_MODEL_CATALOG.filter((e) => e.api === "openai-completions").flatMap((e) => [
      e.id.replace(/^vertex\//, ""),
      ...(e.aliases ?? []),
    ]),
  );
  return { anthropic, openai, google };
}

export async function findUntrackedOpenClawDirectModels(
  openclawCheckout?: string,
): Promise<UntrackedDirectModel[]> {
  if (!openclawCheckout) return [];
  const known = knownDirectIds();
  const providers: readonly { ext: string; key: "anthropic" | "openai" | "google"; knownIds: Set<string> }[] = [
    { ext: "anthropic", key: "anthropic", knownIds: known.anthropic },
    { ext: "openai", key: "openai", knownIds: known.openai },
    { ext: "google", key: "google", knownIds: known.google },
  ];
  const untracked: UntrackedDirectModel[] = [];
  for (const { ext, key, knownIds } of providers) {
    const manifestPath = join(openclawCheckout, "extensions", ext, "openclaw.plugin.json");
    const models = await readBundledManifestModels(manifestPath, key);
    for (const model of models) {
      if (typeof model?.id !== "string" || !hasPositiveModelCost(model)) continue;
      if (!knownIds.has(model.id)) {
        untracked.push({
          provider: key,
          id: model.id,
          name: typeof model.name === "string" ? model.name : model.id,
          cost: model.cost as Record<string, unknown>,
        });
      }
    }
  }
  return untracked;
}

async function fetchOpenRouterPayload(source: string, fetchImpl: typeof fetch): Promise<unknown> {
  const response = await fetchImpl(source, { signal: AbortSignal.timeout(30_000) });
  if (!response.ok) throw new Error(`OpenRouter models returned HTTP ${response.status}`);
  return response.json();
}

async function loadOpenRouterPayload(
  options: RefreshModelCatalogOptions,
  source: string,
  fetchImpl: typeof fetch,
): Promise<unknown> {
  if (options.payload !== undefined) return options.payload;
  if (options.inputFile) return JSON.parse(await readFile(options.inputFile, "utf8")) as unknown;
  return fetchOpenRouterPayload(source, fetchImpl);
}

export async function refreshModelCatalog(
  options: RefreshModelCatalogOptions = {},
): Promise<RefreshModelCatalogResult> {
  const repoRoot = resolve(options.repoRoot ?? DEFAULT_REPO_ROOT);
  const source = options.source ?? OPENROUTER_CATALOG_SOURCE;
  const today = options.today ?? new Date().toISOString().slice(0, 10);
  const fetchImpl = options.fetchImpl ?? fetch;

  const tsPath = join(repoRoot, CATALOG_OUTPUT_PATHS.openrouterTs);
  let entries: ModelCatalogEntry[];
  let updatedAt = today;
  if (options.syncOnly) {
    const existing = readExistingOpenRouterTs(await readFile(tsPath, "utf8"));
    entries = existing.entries;
    updatedAt = existing.updatedAt;
  } else {
    const payload = await loadOpenRouterPayload(options, source, fetchImpl);
    entries = parseOpenRouterCatalog(payload, today);
  }

  const outputs = [
    { rel: CATALOG_OUTPUT_PATHS.openrouterTs, content: renderOpenRouterTs(entries, updatedAt, source) },
    { rel: CATALOG_OUTPUT_PATHS.coreGoJson, content: renderCoreCatalogJson(entries) },
    { rel: CATALOG_OUTPUT_PATHS.prebootGo, content: renderPrebootOpenRouterGo(entries) },
    { rel: CATALOG_OUTPUT_PATHS.brokerGo, content: renderBrokerOpenRouterGo(entries) },
  ];

  const written: string[] = [];
  for (const { rel, content } of outputs) {
    if (options.syncOnly && rel === CATALOG_OUTPUT_PATHS.openrouterTs) continue;
    const fullPath = join(repoRoot, rel);
    await writeFile(fullPath, content);
    written.push(rel);
  }

  const untrackedDirectModels = options.openclawCheckout
    ? await findUntrackedOpenClawDirectModels(resolve(options.openclawCheckout))
    : [];

  return {
    source,
    updatedAt,
    openrouterCount: entries.length,
    written,
    untrackedDirectModels,
  };
}
