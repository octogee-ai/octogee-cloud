import { describe, expect, it } from "vitest";
import { parse } from "yaml";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-api-env-passthroughs-");

interface EnvVar {
  name: string;
  value?: string;
  valueFrom?: { secretKeyRef?: { name: string; key: string; optional?: boolean } };
}

function apiEnv(extraValues?: string, sets?: Record<string, string>): EnvVar[] {
  const deployment = findDoc(chart.helmTemplate({ extraValues, sets }), "Deployment", "octogee-api");
  expect(deployment, "the kind values render the octogee-api Deployment").not.toBeNull();
  const parsed = parse(deployment!) as { spec: { template: { spec: { containers: { env: EnvVar[] }[] } } } };
  return parsed.spec.template.spec.containers[0].env;
}

function envVar(entries: EnvVar[], name: string): EnvVar | undefined {
  return entries.find((entry) => entry.name === name);
}

describe("octogee-api optional env passthroughs", () => {
  it("omits all optional passthrough env vars when unset", () => {
    const entries = apiEnv();

    for (const name of [
      "OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN",
      "PRODUCT_API_SERVICE_ACCOUNT",
      "INTERNAL_UPSTREAM_ROUTES",
      "INTERNAL_PROXY_SIGNING_KEY",
      "PRODUCT_EVENTS_WEBHOOK_URL",
    ]) {
      expect(envVar(entries, name)).toBeUndefined();
    }
  });

  it("renders placeholder email domain, product API SA, upstream routes list, signing key secret, and webhook URL", () => {
    const entries = apiEnv([
      "octogee-api:",
      "  placeholderEmailDomain: users.example",
      "  productApiServiceAccount: custom-product-api",
      "  internalUpstreamRoutes:",
      "    - prefix: /internal/ext-items",
      "      upstream: http://product-api:3002",
      "      policy: self-scoped-gateway",
      "  internalProxySigningKeySecretName: proxy-signing-key",
      "  productEventsWebhookUrl: http://product-api:3002/internal/events",
    ].join("\n"));

    expect(envVar(entries, "OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN"))
      .toEqual({ name: "OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN", value: "users.example" });
    expect(envVar(entries, "PRODUCT_API_SERVICE_ACCOUNT"))
      .toEqual({ name: "PRODUCT_API_SERVICE_ACCOUNT", value: "custom-product-api" });
    expect(JSON.parse(envVar(entries, "INTERNAL_UPSTREAM_ROUTES")?.value ?? "null")).toEqual([
      {
        prefix: "/internal/ext-items",
        upstream: "http://product-api:3002",
        policy: "self-scoped-gateway",
      },
    ]);
    expect(envVar(entries, "INTERNAL_PROXY_SIGNING_KEY")).toEqual({
      name: "INTERNAL_PROXY_SIGNING_KEY",
      valueFrom: {
        secretKeyRef: {
          name: "proxy-signing-key",
          key: "signing-key",
          optional: false,
        },
      },
    });
    expect(envVar(entries, "PRODUCT_EVENTS_WEBHOOK_URL"))
      .toEqual({ name: "PRODUCT_EVENTS_WEBHOOK_URL", value: "http://product-api:3002/internal/events" });
  });

  it("accepts internalUpstreamRoutes as a raw JSON string and honors a custom signing key secret key", () => {
    const rawRoutes = JSON.stringify([
      {
        prefix: "/internal/ext-admin",
        upstream: "http://product-api:3002",
        policy: "platform-only",
        actors: ["product-api"],
      },
    ]);
    const entries = apiEnv([
      "octogee-api:",
      `  internalUpstreamRoutes: '${rawRoutes}'`,
      "  internalProxySigningKeySecretName: custom-secret",
      "  internalProxySigningKeySecretKey: custom-key",
    ].join("\n"));

    expect(envVar(entries, "INTERNAL_UPSTREAM_ROUTES")).toEqual({
      name: "INTERNAL_UPSTREAM_ROUTES",
      value: rawRoutes,
    });
    expect(envVar(entries, "INTERNAL_PROXY_SIGNING_KEY")?.valueFrom?.secretKeyRef).toEqual({
      name: "custom-secret",
      key: "custom-key",
      optional: false,
    });
  });
});
