#!/usr/bin/env node
import { existsSync } from "node:fs";
import { readFile, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import {
  buildModelCatalog,
  catalogModelRef,
  DIRECT_MODEL_CATALOG,
  projectOpenRouterCatalogEntries,
  VERTEX_MODEL_CATALOG,
} from "./types/model-catalog-direct.ts";
import { parseOpenRouterCatalog } from "./types/openrouter-catalog.ts";

export const OPENROUTER_CATALOG_SOURCE =
  "https://openrouter.ai/api/v1/models?supported_parameters=tools";

const DEFAULT_REPO_ROOT = resolve(fileURLToPath(new URL("..", import.meta.url)));

export const CATALOG_OUTPUT_PATHS = {
  openrouterTs: "shared/types/openrouter-model-catalog.generated.ts",
  coreGoJson: "core/go/modelcatalog/catalog.json",
  prebootGo: "gateway-supervisor/go/internal/prebootconfig/openrouter_catalog_data.go",
  brokerGo: "llm-broker/go/internal/broker/openrouter_catalog.go",
};

export function renderOpenRouterTs(entries, updatedAt, source = OPENROUTER_CATALOG_SOURCE) {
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

function coreCatalogRow(entry, hidden) {
  const row = {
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

export function renderCoreCatalogJson(openRouterEntries) {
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

function formatPrebootEntry(entry) {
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

export function renderPrebootOpenRouterGo(openRouterEntries) {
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

export function renderBrokerOpenRouterGo(openRouterEntries) {
  const json = JSON.stringify(openRouterEntries);
  const literal = json.includes("`") ? JSON.stringify(json) : `\`${json}\``;
  return [
    "package broker",
    "",
    `const openrouterCatalogJSON = ${literal}`,
    "",
  ].join("\n");
}

export function readExistingOpenRouterTs(sourceText) {
  const updatedMatch = sourceText.match(/export const OPENROUTER_CATALOG_UPDATED_AT = "([^"]+)";/);
  const listMatch = sourceText.match(
    /export const OPENROUTER_MODEL_CATALOG: readonly ModelCatalogEntry\[\] = (\[[\s\S]*\]);/,
  );
  if (!listMatch) {
    throw new Error("Could not parse OPENROUTER_MODEL_CATALOG from generated TypeScript catalog");
  }
  const entries = JSON.parse(listMatch[1].replace(/,\s*\]$/, "]"));
  return {
    entries,
    updatedAt: updatedMatch?.[1] ?? new Date().toISOString().slice(0, 10),
  };
}

function hasPositiveModelCost(model) {
  const cost = model?.cost;
  if (!cost || typeof cost !== "object") return false;
  return (typeof cost.input === "number" && cost.input > 0) ||
    (typeof cost.output === "number" && cost.output > 0);
}

function readBundledManifestModels(manifestPath, providerKey) {
  if (!existsSync(manifestPath)) return [];
  return readFile(manifestPath, "utf8").then((raw) => {
    const parsed = JSON.parse(raw);
    const models = parsed?.modelCatalog?.providers?.[providerKey]?.models;
    return Array.isArray(models) ? models : [];
  });
}

function knownDirectIds() {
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

export async function findUntrackedOpenClawDirectModels(openclawCheckout) {
  if (!openclawCheckout) return [];
  const known = knownDirectIds();
  const providers = [
    { ext: "anthropic", key: "anthropic", knownIds: known.anthropic },
    { ext: "openai", key: "openai", knownIds: known.openai },
    { ext: "google", key: "google", knownIds: known.google },
  ];
  const untracked = [];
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
          cost: model.cost,
        });
      }
    }
  }
  return untracked;
}

async function fetchOpenRouterPayload(source, fetchImpl) {
  const response = await fetchImpl(source, { signal: AbortSignal.timeout(30_000) });
  if (!response.ok) throw new Error(`OpenRouter models returned HTTP ${response.status}`);
  return response.json();
}

async function loadOpenRouterPayload(options, source, fetchImpl) {
  if (options.payload !== undefined) return options.payload;
  if (options.inputFile) return JSON.parse(await readFile(options.inputFile, "utf8"));
  return fetchOpenRouterPayload(source, fetchImpl);
}

export async function refreshModelCatalog(options = {}) {
  const repoRoot = resolve(options.repoRoot ?? DEFAULT_REPO_ROOT);
  const source = options.source ?? OPENROUTER_CATALOG_SOURCE;
  const today = options.today ?? new Date().toISOString().slice(0, 10);
  const fetchImpl = options.fetchImpl ?? fetch;

  const tsPath = join(repoRoot, CATALOG_OUTPUT_PATHS.openrouterTs);
  let entries;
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

  const written = [];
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

function parseCliArgs(argv) {
  let inputFile;
  let syncOnly = false;
  let openclawCheckout;
  for (const arg of argv) {
    if (arg === "--sync-only") {
      syncOnly = true;
    } else if (arg.startsWith("--openclaw-checkout=")) {
      openclawCheckout = arg.slice("--openclaw-checkout=".length);
    } else if (!arg.startsWith("--") && !inputFile) {
      inputFile = arg;
    }
  }
  return { inputFile, syncOnly, openclawCheckout };
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const args = parseCliArgs(process.argv.slice(2));
  const result = await refreshModelCatalog(args);
  console.log(
    `Updated ${result.openrouterCount} tool-capable OpenRouter models (${result.updatedAt}) in ${result.written.join(", ")}`,
  );
  if (result.untrackedDirectModels.length > 0) {
    console.log("Bundled OpenClaw direct models not yet in shared/types/model-catalog-direct.ts:");
    for (const model of result.untrackedDirectModels) {
      console.log(`  - ${model.provider}/${model.id} (${model.name})`);
    }
  }
}
