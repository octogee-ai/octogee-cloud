import { describe, expect, it } from "vitest";
import { parse } from "yaml";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-api-feature-flags-");

interface EnvVar {
  name: string;
  value?: string;
}

function apiEnv(extraValues?: string): EnvVar[] {
  const deployment = findDoc(chart.helmTemplate({ extraValues }), "Deployment", "octogee-api");
  expect(deployment, "the kind values render the octogee-api Deployment").not.toBeNull();
  const parsed = parse(deployment!) as { spec: { template: { spec: { containers: { env: EnvVar[] }[] } } } };
  return parsed.spec.template.spec.containers[0].env;
}

describe("octogee-api feature flags", () => {
  it("sets no ENABLED_FEATURE_FLAGS when the values enable none", () => {
    expect(apiEnv().find((entry) => entry.name === "ENABLED_FEATURE_FLAGS")).toBeUndefined();
  });

  it("projects the existing authenticated Product callback token for feature flags alone", () => {
    const extraValues = [
      "octogee-api:",
      "  productFeatureFlagsUrl: http://product-api:3002/internal/feature-flags",
    ].join("\n");
    const deployment = findDoc(chart.helmTemplate({ extraValues }), "Deployment", "octogee-api");
    const pod = parse(deployment!).spec.template.spec;
    expect(pod.containers[0].env).toContainEqual({
      name: "PRODUCT_FEATURE_FLAGS_URL",
      value: "http://product-api:3002/internal/feature-flags",
    });
    expect(pod.containers[0].volumeMounts).toContainEqual({
      name: "product-model-access-token", mountPath: "/var/run/secrets/product-model-access", readOnly: true,
    });
    expect(pod.volumes).toContainEqual({
      name: "product-model-access-token",
      projected: { sources: [{ serviceAccountToken: { path: "token", audience: "octogee-product-model-access", expirationSeconds: 3600 } }] },
    });
  });

  it("passes the enabled flags to octogee-api as one comma-separated list", () => {
    const env = apiEnv([
      "octogee-api:",
      "  featureFlags:",
      "    enabled:",
      "      - release-agent-import",
      "      - release-voice-talk",
    ].join("\n"));

    expect(env.filter((entry) => entry.name === "ENABLED_FEATURE_FLAGS"))
      .toEqual([{ name: "ENABLED_FEATURE_FLAGS", value: "release-agent-import,release-voice-talk" }]);
  });
});
