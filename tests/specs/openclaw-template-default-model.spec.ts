import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import path from "node:path";

import {
  catalogEntryForModelRef,
  modelRefForCatalogEntry,
} from "@octogee/shared/types/agent-models";

import { MODEL_CATALOG, VERTEX_MODEL_CATALOG } from "@octogee/shared/types/model-catalog";
import { OPENROUTER_MODEL_CATALOG } from "../../shared/types/openrouter-model-catalog.generated";
import {
  renderBrokerOpenRouterGo,
  renderCoreCatalogJson,
  renderPrebootOpenRouterGo,
} from "../../shared/refresh-model-catalog.mjs";

const repoRoot = path.resolve(__dirname, "../..");
const DEFAULT_MODEL_REF = "platform-openrouter/z-ai/glm-5.2";

function readTemplate() {
  return JSON.parse(
    readFileSync(path.join(repoRoot, "gateway/openclaw.template.json"), "utf8"),
  );
}

describe("gateway/openclaw.template.json — platform default model", () => {
  it("does not assign the unauthenticated bootstrap agent a platform-funded model", () => {
    const template = readTemplate();

    expect(template.agents.defaults).not.toHaveProperty("model");
    expect(template.agents.defaults.subagents).not.toHaveProperty("model");
  });

  it("keys the default off the shared model catalog", () => {
    const entry = catalogEntryForModelRef(DEFAULT_MODEL_REF);

    expect(entry).not.toBeNull();
    expect(modelRefForCatalogEntry(entry!)).toBe(DEFAULT_MODEL_REF);
  });

  it("keeps the platform model allowlist metadata for mounted user agents", () => {
    const template = readTemplate();
    const entry = catalogEntryForModelRef(DEFAULT_MODEL_REF)!;

    expect(template.agents.defaults.models[DEFAULT_MODEL_REF]).toEqual({
      alias: "glm",
      params: { thinking: entry.defaultReasoningEffort },
    });
    expect(entry.reasoningEfforts).toContain(entry.defaultReasoningEffort);
  });

  it("keeps the haiku fallback pin", () => {
    const template = readTemplate();

    expect(template.agents.defaults.models["anthropic/claude-haiku-4-5"]).toEqual({
      alias: "haiku",
      params: { cacheRetention: "short" },
    });
  });
});

it("keeps the Go platform picker and administrator model references aligned with the shared catalog", () => {
  const catalog = JSON.parse(readFileSync(path.join(repoRoot, "core/go/modelcatalog/catalog.json"), "utf8")) as Record<string, unknown>[];
  expect(catalog.map(({ ref, provider, label, id, hidden }) => ({ ref, provider, label, id, hidden: hidden === true }))).toEqual(
    [...MODEL_CATALOG, ...VERTEX_MODEL_CATALOG].map((entry, index) => ({
      ref: modelRefForCatalogEntry(entry), provider: entry.provider, label: entry.label, id: entry.id,
      hidden: index >= MODEL_CATALOG.length,
    })),
  );
  expect(readFileSync(path.join(repoRoot, "core/go/modelcatalog/catalog.json"), "utf8"))
    .toBe(renderCoreCatalogJson(OPENROUTER_MODEL_CATALOG));
});

it("keeps Go gateway-supervisor and llm-broker OpenRouter catalogs in sync with shared TypeScript", () => {
  expect(readFileSync(path.join(repoRoot, "gateway-supervisor/go/internal/prebootconfig/openrouter_catalog_data.go"), "utf8"))
    .toBe(renderPrebootOpenRouterGo(OPENROUTER_MODEL_CATALOG));
  expect(readFileSync(path.join(repoRoot, "llm-broker/go/internal/broker/openrouter_catalog.go"), "utf8"))
    .toBe(renderBrokerOpenRouterGo(OPENROUTER_MODEL_CATALOG));
});
