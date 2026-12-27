import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import path from "node:path";

const repoRoot = path.resolve(__dirname, "../..");

function source(rel: string): string {
  return readFileSync(path.join(repoRoot, rel), "utf8");
}

describe("gateway-rpc local credential exceptions", () => {
  it("keeps the Go provisioner RPC client on the explicit local token bridge", () => {
    expect(source("gateway-supervisor/go/internal/provisioner/gateway_rpc.go")).toContain("AllowLegacyGatewayTokenFallback");
    expect(source("gateway-supervisor/go/internal/provisioner/provisioner.go")).toContain("CreateFleetControllerMutationGatedRPC");
  });

  it("keeps config.patch helper in @octogee/core on the explicit local token bridge", () => {
    expect(source("core/src/apply-config-patch.ts"))
      .toMatch(/createGatewayRpc\(\s*\{[\s\S]*?allowLegacyGatewayTokenFallback:\s*true/);
  });
});
