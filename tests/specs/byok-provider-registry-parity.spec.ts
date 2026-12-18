import { describe, it, expect } from "vitest";
import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS } from "../../gateway-supervisor/lib/model-credential-materializer.js";
import {
  MODEL_CREDENTIAL_CATALOG,
  MODEL_CREDENTIAL_STATIC_PROVIDER_IDS,
} from "../../shared/types/model-credentials.js";

// The BYOK provider list lives across Go platform-api, gateway-supervisor, and
// shared catalog definitions that MUST agree, or a new provider "works" in
// one layer and fails at runtime in another (exactly the #1726 review finding).
// This pins them together so adding a provider to one without the others fails CI:
//   1. gateway-supervisor/lib model-credential-materializer providers (api_key entries) — what byot-sync materializes
//   2. platform-api/go/internal/connections/model.go staticProviders — what the static key route accepts + probes
//   3. platform-api/go/internal/brokers/byok_credentials.go byokKeyID — what the broker API-key route accepts
//   4. gateway-supervisor/secret-resolver.mjs BYOK_ID_RE — what the gateway resolver will resolve

const repoRoot = path.resolve(__dirname, "../..");

const readSrc = (rel: string) => {
  const moved = rel.replace(/^gateway-supervisor\/(lib|__tests__)\//, "core/src/");
  const target = existsSync(path.join(repoRoot, moved)) ? moved : rel;
  return readFileSync(path.join(repoRoot, target), "utf8");
};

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
  return [...match[1].matchAll(/"([^"]+)"/g)].map((m) => m[1]!).sort();
}

function goStaticProbeEndpoints(): Record<string, string> {
  const src = readSrc("platform-api/go/internal/connections/model.go");
  const match = src.match(/var staticEndpoints = map\[string\]string\{([^}]+)\}/);
  if (!match) throw new Error("could not find staticEndpoints in platform-api/go/internal/connections/model.go");
  return Object.fromEntries([...match[1].matchAll(/"([^"]+)":\s*"([^"]+)"/g)].map((m) => [m[1]!, m[2]!]));
}

async function resolverGrammarProviders(): Promise<string[]> {
  const resolver = await import(
    pathToFileURL(path.join(repoRoot, "gateway-supervisor/secret-resolver.mjs")).href
  ) as {
    BYOK_API_KEY_PROVIDER_IDS: readonly string[];
  };
  return [...resolver.BYOK_API_KEY_PROVIDER_IDS].sort();
}

function brokerRouteProviders(): string[] {
  const src = readSrc("platform-api/go/internal/brokers/byok_credentials.go");
  const m = src.match(/var byokKeyID = regexp\.MustCompile\(`[^`]*-\(([^)]+)\)/);
  if (!m) throw new Error("could not find the byokKeyID provider group in byok_credentials.go");
  return m[1].split("|").sort();
}

describe("BYOK provider registry parity (scripts PROVIDERS ↔ route ↔ resolver)", () => {
  it("static provider projections are backed by the shared model credential catalog", async () => {
    expect(goStaticProviders()).toEqual(catalogStaticProviders);
    expect(
      readSrc("gateway-supervisor/lib/model-credential-materializer.ts"),
    ).toContain("MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS");
    expect(brokerRouteProviders()).toEqual(catalogStaticProviders);

    const resolver = await import(
      pathToFileURL(path.join(repoRoot, "gateway-supervisor/secret-resolver.mjs")).href
    ) as {
      BYOK_API_KEY_PROVIDER_IDS?: readonly string[];
    };
    expect([...(resolver.BYOK_API_KEY_PROVIDER_IDS ?? [])].sort()).toEqual(catalogStaticProviders);
  });

  it("scripts model credential materializer api_key providers == catalog active static providers", () => {
    expect(apiKeyProviders).toEqual(catalogStaticProviders);
  });

  it("platform-api staticProviders == catalog active static providers", () => {
    expect(goStaticProviders()).toEqual(catalogStaticProviders);
  });

  it("the secret-resolver grammar accepts exactly the catalog active static providers", async () => {
    expect(await resolverGrammarProviders()).toEqual(catalogStaticProviders);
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
