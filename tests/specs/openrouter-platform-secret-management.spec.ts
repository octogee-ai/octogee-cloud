import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const repoRoot = path.resolve(__dirname, "../..");

describe("OpenRouter platform secret management", () => {
  it("setup-secrets requires and materializes the OpenRouter platform key for LLM Broker and Ops", () => {
    const script = readFileSync(path.join(repoRoot, "scripts/setup-secrets.sh"), "utf8");

    expect(script).toContain('info "octogee-openrouter"');
    expect(script).toContain('ksecret octogee-openrouter --from-literal=api_key="$OPENROUTER_API_KEY"');
    expect(script).toContain('[[ -n "$OPENROUTER_API_KEY" ]] || fail "OPENROUTER_API_KEY not found in .env or Secret Manager"');
    const verify = readFileSync(path.join(repoRoot, "scripts/verify-secrets.sh"), "utf8");
    expect(verify).toContain('"octogee-openrouter"');
    expect(verify).toContain('"octogee-openrouter:api_key:./scripts/setup-secrets.sh ${FIX_SUFFIX}"');
  });

  it("neither creates nor requires the product's Ops Agent bearer", () => {
    const setup = readFileSync(path.join(repoRoot, "scripts/setup-secrets.sh"), "utf8");
    const verify = readFileSync(path.join(repoRoot, "scripts/verify-secrets.sh"), "utf8");
    for (const script of [setup, verify]) {
      expect(script).not.toMatch(/ops-agent-bearer|OPS_AGENT_BEARER_TOKEN/);
    }
  });
});
