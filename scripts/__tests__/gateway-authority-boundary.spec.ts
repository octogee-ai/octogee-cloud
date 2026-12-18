import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const REPOSITORY_ROOT = path.resolve(__dirname, "../..");
const LEGACY_RUNTIME_COLLECTION = /(?:collection\(["']glmGateways["']\)|GLM_GATEWAYS_COLLECTION)/u;
const FLEET_BROKER_DIRECTORY = "platform-api/go/internal/fleetbroker";

const POLICY_AND_CREDENTIAL_SOURCES = [
  "gateway-edge/go/internal/edgeroutes/byosub.go",
  "platform-api/go/internal/connections/model.go",
  "platform-api/go/internal/connections/model_callback.go",
  "platform-api/go/internal/connections/model_subscription.go",
  "core/src/model-broker/limits.ts",
  "platform-api/go/internal/middleware/sa_to_tenant.go",
  ...readdirSync(path.join(REPOSITORY_ROOT, FLEET_BROKER_DIRECTORY))
    .filter((name) => name.endsWith(".go") && !name.endsWith("_test.go"))
    .map((name) => `${FLEET_BROKER_DIRECTORY}/${name}`),
  "platform-api/go/internal/brokers/byok_broker.go",
  "platform-api/go/internal/brokers/byok_credentials.go",
  "gateway-supervisor/go/internal/byosubsyncback/byosubsyncback.go",
  "gateway-supervisor/go/internal/prebootconfig/prebootconfig.go",
];

describe("durable gateway authority boundary", () => {
  it("keeps non-telemetry policy and credential paths out of the runtime revision collection", () => {
    expect(POLICY_AND_CREDENTIAL_SOURCES).toContain(`${FLEET_BROKER_DIRECTORY}/routes.go`);
    expect(POLICY_AND_CREDENTIAL_SOURCES).toContain(`${FLEET_BROKER_DIRECTORY}/user_snapshots.go`);
    const violations = POLICY_AND_CREDENTIAL_SOURCES.filter((relativePath) =>
      LEGACY_RUNTIME_COLLECTION.test(
        readFileSync(path.join(REPOSITORY_ROOT, relativePath), "utf8"),
      ),
    );

    expect(violations).toEqual([]);
  });
});
