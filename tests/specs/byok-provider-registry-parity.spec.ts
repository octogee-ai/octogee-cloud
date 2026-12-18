import { describe, it, expect } from "vitest";
import { readFileSync } from "node:fs";
import path from "node:path";
import { MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS } from "@octogee/core/model-credential-materializer";
import {
  MODEL_CREDENTIAL_CATALOG,
  MODEL_CREDENTIAL_STATIC_PROVIDER_IDS,
} from "@octogee/shared/types/model-credentials";

const repoRoot = path.resolve(__dirname, "../..");
const readSrc = (rel: string) => readFileSync(path.join(repoRoot, rel), "utf8");

const apiKeyProviders = Object.entries(MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS)
  .filter(([, spec]) => spec.mode === "api_key")
  .map(([id]) => id)
  .sort();
const catalogStaticProviders = [...MODEL_CREDENTIAL_STATIC_PROVIDER_IDS].sort();
const catalogCanonicalBaseUrl = Object.fromEntries(
  MODEL_CREDENTIAL_CATALOG
    .flatMap((entry) =>
      entry.activeSlotEligible && entry.baseUrl.kind === "canonical"
        ? [[entry.id, entry.baseUrl.value] as const]
        : [],
    ),
);

function goStaticProviders(): string[] {
  const src = readSrc("platform-api/go/internal/connections/model.go");
  const match = src.match(/var staticProviders = \[\]string\{([^}]+)\}/);
  if (!match) throw new Error("could not find staticProviders in platform-api/go/internal/connections/model.go");
  return [...match[1]!.matchAll(/"([^"]+)"/g)].map((m) => m[1]!).sort();
}

function goStaticProbeEndpoints(): Record<string, string> {
  const src = readSrc("platform-api/go/internal/connections/model.go");
  const match = src.match(/var staticEndpoints = map\[string\]string\{([^}]+)\}/);
  if (!match) throw new Error("could not find staticEndpoints in platform-api/go/internal/connections/model.go");
  return Object.fromEntries([...match[1]!.matchAll(/"([^"]+)":\s*"([^"]+)"/g)].map((m) => [m[1]!, m[2]!]));
}

function resolverGrammarProviders(): string[] {
  const src = readSrc("gateway-supervisor/go/internal/secretresolver/secretresolver.go");
  const m = src.match(/ByokAPIKeyProviderIDs\s*=\s*\[\]string\{([\s\S]*?)\}/);
  if (!m) throw new Error("could not find ByokAPIKeyProviderIDs in secretresolver.go");
  return [...m[1]!.matchAll(/"([^"]+)"/g)].map(([, id]) => id!).sort();
}

function brokerRouteProviders(): string[] {
  const src = readSrc("platform-api/go/internal/brokers/byok_credentials.go");
  const m = src.match(/var byokKeyID = regexp\.MustCompile\(`[^`]*-\(([^)]+)\)/);
  if (!m) throw new Error("could not find the byokKeyID provider group in byok_credentials.go");
  return m[1]!.split("|").sort();
}

describe("BYOK provider registry parity (core PROVIDERS ↔ Go platform-api ↔ Go resolver)", () => {
  it("static provider projections are backed by the shared model credential catalog", () => {
    expect(goStaticProviders()).toEqual(catalogStaticProviders);
    expect(
      readSrc("core/src/model-credential-materializer.ts"),
    ).toContain("MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS");
    expect(brokerRouteProviders()).toEqual(catalogStaticProviders);
    expect(resolverGrammarProviders()).toEqual(catalogStaticProviders);
  });

  it("core model credential materializer api_key providers == catalog active static providers", () => {
    expect(apiKeyProviders).toEqual(catalogStaticProviders);
  });

  it("platform-api staticProviders == catalog active static providers", () => {
    expect(goStaticProviders()).toEqual(catalogStaticProviders);
  });

  it("the Go secret-resolver grammar accepts exactly the catalog active static providers", () => {
    expect(resolverGrammarProviders()).toEqual(catalogStaticProviders);
  });

  it("the byok-broker api-key route grammar accepts exactly the catalog active static providers", () => {
    expect(brokerRouteProviders()).toEqual(catalogStaticProviders);
  });

  it("staticEndpoints probe URLs align with catalog canonical base URLs", () => {
    const endpoints = goStaticProbeEndpoints();
    for (const [provider, canonicalBaseUrl] of Object.entries(catalogCanonicalBaseUrl)) {
      expect(endpoints[provider]).toBe(`${canonicalBaseUrl}/models`);
    }
  });
});
