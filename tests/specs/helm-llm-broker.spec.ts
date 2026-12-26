import { describe, expect, it } from "vitest";
import { parse } from "yaml";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-llm-broker-");

interface EnvVar {
  name: string;
  value?: string;
  valueFrom?: { secretKeyRef?: { name: string; key: string; optional?: boolean } };
}

interface BrokerContainer {
  image: string;
  command?: string[];
  lifecycle: { preStop: { sleep: { seconds: number } } };
  env: EnvVar[];
  volumeMounts: { name: string; mountPath: string; readOnly?: boolean }[];
}

interface BrokerPod {
  containers: BrokerContainer[];
  volumes: { name: string; projected?: unknown }[];
}

function deploymentPod(name: string, opts: { sets?: Record<string, string>; extraValues?: string } = {}): BrokerPod {
  const deployment = findDoc(chart.helmTemplate(opts), "Deployment", name);
  expect(deployment, `the kind values render the ${name} Deployment`).not.toBeNull();
  const parsed = parse(deployment!) as { spec: { template: { spec: BrokerPod } } };
  return parsed.spec.template.spec;
}

function brokerPod(opts: { sets?: Record<string, string>; extraValues?: string } = {}): BrokerPod {
  return deploymentPod("llm-broker", opts);
}

function brokerContainer(sets: Record<string, string> = {}, extraValues?: string): BrokerContainer {
  return brokerPod({ sets, extraValues }).containers[0];
}

function env(container: BrokerContainer, name: string): EnvVar | undefined {
  return container.env.find((entry) => entry.name === name);
}

describe("the LLM broker on a platform-only install", () => {
  it("runs the platform broker entry from the llm-broker image", () => {
    const container = brokerContainer();

    expect(container.image).toMatch(/^registry\.example\/llm-broker:aaaaaaa@sha256:/);
    expect(container.command).toBeUndefined();
    expect(container.lifecycle.preStop).toEqual({ sleep: { seconds: 15 } });
  });

  it("mounts a required instance CA only on the configured broker", () => {
    const variable = "LLM_BROKER_PLATFORM_DB_CA_FILE";
    const name = "platform-db-ca";
    const defaults = brokerPod();
    expect(env(defaults.containers[0], variable)).toBeUndefined();
    expect(defaults.volumes.some(v => v.name === name)).toBe(false);
    const sets = { "llmBroker.platformDatabaseCAConfigMap": "fixture-instance-ca" };
    const pod = brokerPod({ sets });
    expect(env(pod.containers[0], variable)?.value).toBe("/etc/octogee/platform-db/ca.crt");
    expect(pod.containers[0].volumeMounts).toContainEqual({ name, mountPath: "/etc/octogee/platform-db", readOnly: true });
    expect(pod.volumes).toContainEqual({
      name, configMap: { name: "fixture-instance-ca", items: [{ key: "ca.crt", path: "ca.crt" }] },
    });
    const api = deploymentPod("octogee-api", { sets });
    expect(env(api.containers[0], variable)).toBeUndefined();
    expect(api.volumes.some(v => v.name === name)).toBe(false);
  });

  it.each([
    ["ANTHROPIC_API_KEY", "octogee-anthropic"],
    ["OPENROUTER_API_KEY", "octogee-openrouter"],
    ["OPENAI_API_KEY", "octogee-openai"],
  ])("reads %s only from the optional Secret %s", (name, secret) => {
    const variable = env(brokerContainer(), name);

    expect(variable?.value).toBeUndefined();
    expect(variable?.valueFrom?.secretKeyRef).toEqual({ name: secret, key: "api_key", optional: true });
  });

  it.each(["llm-broker", "octogee-api"])("enables %s owner grants from the same hosted switch", (name) => {
    const variable = "LLM_BROKER_REQUIRE_OWNER_GRANTS";
    const standalone = env(deploymentPod(name).containers[0], variable)?.value;
    expect(standalone).toBe(name === "llm-broker" ? "false" : undefined);
    const enabled = deploymentPod(name, { sets: { "global.requireOwnerGrants": "true" } }).containers[0];
    expect(env(enabled, variable)?.value).toBe("true");
  });

  it("sets a price markup only when the values name one", () => {
    expect(env(brokerContainer(), "PLATFORM_CREDIT_MARKUP_MULTIPLIER")).toBeUndefined();
    expect(env(brokerContainer({ "llmBroker.prepaidCreditMarkupMultiplier": "1.25" }), "PLATFORM_CREDIT_MARKUP_MULTIPLIER"))
      .toEqual({ name: "PLATFORM_CREDIT_MARKUP_MULTIPLIER", value: "1.25" });
  });

  it("passes budget interruption webhook and control auth settings only when set", () => {
    const defaultPod = brokerPod();
    expect(env(defaultPod.containers[0], "LLM_BROKER_BUDGET_INTERRUPTION_WEBHOOK_URL")).toBeUndefined();
    expect(env(defaultPod.containers[0], "LLM_BROKER_CONTROL_ALLOWED_SAS")).toBeUndefined();
    expect(env(defaultPod.containers[0], "LLM_BROKER_CONTROL_TOKEN_AUDIENCE")).toBeUndefined();
    expect(defaultPod.volumes.map((volume) => volume.name)).not.toContain("kubernetes-api-identity");

    const configuredPod = brokerPod({
      extraValues: [
        "llmBroker:",
        "  budgetInterruptionWebhookUrl: http://product-api:3002/internal/budget-interruption",
        "  controlAllowedServiceAccounts:",
        "    - octogee-api",
        "    - octogee-product-api",
        "  controlTokenAudience: llm-broker-control",
      ].join("\n"),
    });
    expect(env(configuredPod.containers[0], "LLM_BROKER_BUDGET_INTERRUPTION_WEBHOOK_URL"))
      .toEqual({ name: "LLM_BROKER_BUDGET_INTERRUPTION_WEBHOOK_URL", value: "http://product-api:3002/internal/budget-interruption" });
    expect(env(configuredPod.containers[0], "LLM_BROKER_CONTROL_ALLOWED_SAS"))
      .toEqual({ name: "LLM_BROKER_CONTROL_ALLOWED_SAS", value: "octogee-api,octogee-product-api" });
    expect(env(configuredPod.containers[0], "LLM_BROKER_CONTROL_TOKEN_AUDIENCE"))
      .toEqual({ name: "LLM_BROKER_CONTROL_TOKEN_AUDIENCE", value: "llm-broker-control" });
    expect(configuredPod.containers[0].volumeMounts).toContainEqual({
      name: "kubernetes-api-identity",
      mountPath: "/var/run/secrets/kubernetes-api",
      readOnly: true,
    });
    expect(configuredPod.volumes.map((volume) => volume.name)).toContain("kubernetes-api-identity");

    const stringSas = brokerContainer({}, [
      "llmBroker:",
      "  controlAllowedServiceAccounts: octogee-api,custom-control-sa",
    ].join("\n"));
    expect(env(stringSas, "LLM_BROKER_CONTROL_ALLOWED_SAS"))
      .toEqual({ name: "LLM_BROKER_CONTROL_ALLOWED_SAS", value: "octogee-api,custom-control-sa" });
  });

  it("renders Vertex Gemini house model and Google Gemini price entries", () => {
    const container = brokerContainer();
    expect(env(container, "LLM_BROKER_VERTEX_GEMINI_HOUSE_MODEL"))
      .toEqual({ name: "LLM_BROKER_VERTEX_GEMINI_HOUSE_MODEL", value: "gemini-3.1-flash-lite" });
    const prices = JSON.parse(env(container, "PLATFORM_VERTEX_MODEL_PRICES")?.value ?? "{}");
    expect(prices["google/gemini-3.1-flash-lite"]).toEqual({
      inputPerMTok: 0.25,
      outputPerMTok: 1.5,
      cacheReadPerMTok: 0.025,
      cacheWrite5mPerMTok: 0,
      cacheWrite1hPerMTok: 0,
    });
    expect(prices["google/gemini-3.1-pro-preview"].longContext).toEqual({
      aboveInputTokens: 200000,
      inputPerMTok: 4,
      outputPerMTok: 18,
      cacheReadPerMTok: 0.4,
      cacheWrite5mPerMTok: 0,
      cacheWrite1hPerMTok: 0,
    });
  });

  it("renders a PodDisruptionBudget with minAvailable: 1 only when llmBroker.replicas >= 2", () => {
    const singleOut = chart.helmTemplate({ sets: { "llmBroker.replicas": "1" } });
    expect(findDoc(singleOut, "PodDisruptionBudget", "llm-broker")).toBeNull();

    const multiOut = chart.helmTemplate({ sets: { "llmBroker.replicas": "2" } });
    const pdb = findDoc(multiOut, "PodDisruptionBudget", "llm-broker");
    expect(pdb).not.toBeNull();
    expect((parse(pdb!) as { spec: { minAvailable: number } }).spec.minAvailable).toBe(1);
  });
});
