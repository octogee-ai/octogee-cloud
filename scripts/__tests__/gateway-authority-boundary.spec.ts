import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const REPOSITORY_ROOT = path.resolve(__dirname, "../..");
const LEGACY_RUNTIME_COLLECTION = /(?:collection\(["']glmGateways["']\)|GLM_GATEWAYS_COLLECTION)/u;
const FLEET_BROKER_DIRECTORY = "platform-api/src/routes/fleet-broker";

const POLICY_AND_CREDENTIAL_SOURCES = [
  "gateway-edge/src/routes/byosub-health.ts",
  "platform-api/src/routes/byosub.ts",
  "core/src/model-broker/limits.ts",
  "platform-api/src/lib/sa-to-tenant.ts",
  ...readdirSync(path.join(REPOSITORY_ROOT, FLEET_BROKER_DIRECTORY))
    .filter((name) => name.endsWith(".ts"))
    .map((name) => `${FLEET_BROKER_DIRECTORY}/${name}`),
  "platform-api/src/routes/byok-broker.ts",
  "gateway-supervisor/go/internal/byosubsyncback/byosubsyncback.go",
  "gateway-supervisor/go/internal/prebootconfig/prebootconfig.go",
];

describe("durable gateway authority boundary", () => {
  it("keeps non-telemetry policy and credential paths out of the runtime revision collection", () => {
    expect(POLICY_AND_CREDENTIAL_SOURCES).toContain(`${FLEET_BROKER_DIRECTORY}/index.ts`);
    const violations = POLICY_AND_CREDENTIAL_SOURCES.filter((relativePath) =>
      LEGACY_RUNTIME_COLLECTION.test(
        readFileSync(path.join(REPOSITORY_ROOT, relativePath), "utf8"),
      ),
    );

    expect(violations).toEqual([]);
  });
});
