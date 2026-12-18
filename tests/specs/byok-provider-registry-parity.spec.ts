import { describe, it, expect } from "vitest";
import { readFileSync } from "node:fs";
import path from "node:path";
import { MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS } from "@octogee/core/model-credential-materializer";
import {
  MODEL_CREDENTIAL_CATALOG,
  MODEL_CREDENTIAL_STATIC_PROVIDER_IDS,
} from "@octogee/shared/types/model-credentials";
import {
  SUPPORTED,
  CANONICAL_BASE_URL,
} from "../../platform-api/src/model-credentials/provider-key-format.js";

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

function resolverGrammarProviders(): string[] {
  const src = readSrc("gateway-supervisor/go/internal/secretresolver/secretresolver.go");
  const m = src.match(/ByokAPIKeyProviderIDs\s*=\s*\[\]string\{([\s\S]*?)\}/);
  if (!m) throw new Error("could not find ByokAPIKeyProviderIDs in secretresolver.go");
  return [...m[1].matchAll(/"([^"]+)"/g)].map(([, id]) => id).sort();
}

function brokerRouteProviders(): string[] {
  const src = readSrc("platform-api/src/routes/byok-broker.ts");
  if (src.includes("MODEL_CREDENTIAL_STATIC_PROVIDER_IDS")) {
    return catalogStaticProviders;
  }
  const m = src.match(/\(\?<provider>([^)]+)\)/);
  if (!m) throw new Error("could not find the BYOK_API_KEY_RE provider group in byok-broker.ts");
  return m[1].split("|").sort();
}

describe("BYOK provider registry parity (core PROVIDERS ↔ route ↔ Go resolver)", () => {
  it("static provider projections are backed by the shared model credential catalog", () => {
    expect(
      readSrc("platform-api/src/model-credentials/provider-key-format.ts"),
    ).toContain("MODEL_CREDENTIAL_STATIC_PROVIDER_IDS");
    expect(
      readSrc("core/src/model-credential-materializer.ts"),
    ).toContain("MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS");
    expect(
      readSrc("platform-api/src/routes/byok-broker.ts"),
    ).toContain("MODEL_CREDENTIAL_STATIC_PROVIDER_IDS");

    expect(resolverGrammarProviders()).toEqual(catalogStaticProviders);
  });

  it("core model credential materializer api_key providers == catalog active static providers", () => {
    expect(apiKeyProviders).toEqual(catalogStaticProviders);
  });

  it("gateway-edge SUPPORTED == catalog active static providers", () => {
    expect([...SUPPORTED].sort()).toEqual(catalogStaticProviders);
  });

  it("the Go secret-resolver grammar accepts exactly the catalog active static providers", () => {
    expect(resolverGrammarProviders()).toEqual(catalogStaticProviders);
  });

  it("the byok-broker api-key route grammar accepts exactly the catalog active static providers", () => {
    expect(brokerRouteProviders()).toEqual(catalogStaticProviders);
  });

  it("CANONICAL_BASE_URL matches catalog canonical base URLs", () => {
    expect(CANONICAL_BASE_URL).toEqual(catalogCanonicalBaseUrl);
  });
});
