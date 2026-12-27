import { spawnSync } from "node:child_process";
import * as path from "node:path";
import { describe, expect, it } from "vitest";
import { parseAllDocuments } from "yaml";
import { useUmbrellaChart } from "./helpers/umbrella-chart";

const REPO_ROOT = path.resolve(__dirname, "../..");
const GATEWAY_CHART = path.join(REPO_ROOT, "charts/octogee-gateway");
const umbrella = useUmbrellaChart("octogee-turn-capability-");

const REQUIRED_GATEWAY_VALUES: Record<string, string> = {
  gatewayId: "gw-cap-test",
  imageTag: "abc1234",
  "image.repository": "registry.example/octogee-gateway",
  "gatewayEdge.image.repository": "registry.example/gateway-edge",
  "env.mmSiteUrl": "https://mm-test.example.com",
  "env.mmInternalUrl": "http://mattermost.octogee-test.svc.cluster.local:8065",
  "gatewayEdge.publicAppOrigins[0]": "https://app-test.example.com",
};

interface EnvEntry {
  name: string;
  value?: string;
  valueFrom?: {
    secretKeyRef?: {
      name: string;
      key: string;
      optional?: boolean;
    };
  };
}

interface ContainerSpec {
  name: string;
  env?: EnvEntry[];
}

interface PodTemplate {
  spec: {
    initContainers?: ContainerSpec[];
    containers: ContainerSpec[];
  };
}

function renderGatewayDeployment(extraValues: Record<string, string> = {}): PodTemplate {
  const args = ["template", "octogee-gw-cap-test", GATEWAY_CHART, "--namespace=octogee-test"];
  for (const [k, v] of Object.entries({ ...REQUIRED_GATEWAY_VALUES, ...extraValues })) {
    args.push("--set", `${k}=${v}`);
  }
  const result = spawnSync("helm", args, { encoding: "utf-8" });
  if (result.status !== 0) {
    throw new Error(`helm template failed:\n${result.stderr}`);
  }
  for (const doc of parseAllDocuments(result.stdout)) {
    const parsed = doc.toJS() as { kind?: string; spec?: { template?: PodTemplate } } | null;
    if (parsed?.kind === "Deployment" && parsed.spec?.template) {
      return parsed.spec.template;
    }
  }
  throw new Error("no Deployment rendered from charts/octogee-gateway");
}

describe("Ed25519 turn capability secret isolation in Helm charts", () => {
  it.each([
    ["shared", { gatewayClass: "shared" }],
    ["isolated pod", { gatewayClass: "isolated", imageProfile: "isolated", runtimeKind: "cluster", computerDesktop: "none" }],
    ["isolated VM", { gatewayClass: "isolated", imageProfile: "isolated", runtimeKind: "gce-vm", computerDesktop: "omarchy" }],
  ])("mounts TURN_CAPABILITY_SIGNING_KEY ONLY in gateway-edge and strictly omits it from gateway/init (%s)", (_label, values) => {
    const pod = renderGatewayDeployment(values);
    const edge = pod.spec.containers.find((c) => c.name === "gateway-edge");
    const gateway = pod.spec.containers.find((c) => c.name === "gateway");
    expect(edge).toBeDefined();
    expect(gateway).toBeDefined();

    const edgeSigningEnv = (edge!.env ?? []).find((e) => e.name === "TURN_CAPABILITY_SIGNING_KEY");
    expect(edgeSigningEnv).toEqual({
      name: "TURN_CAPABILITY_SIGNING_KEY",
      valueFrom: {
        secretKeyRef: {
          name: "gateway-turn-capability",
          key: "private-key",
          optional: true,
        },
      },
    });

    for (const untrusted of [gateway!, ...(pod.spec.initContainers ?? [])]) {
      const names = (untrusted.env ?? []).map((e) => e.name);
      expect(names, untrusted.name).not.toContain("TURN_CAPABILITY_SIGNING_KEY");
      const secretKeys = (untrusted.env ?? [])
        .map((e) => e.valueFrom?.secretKeyRef?.key)
        .filter(Boolean);
      expect(secretKeys, untrusted.name).not.toContain("private-key");
    }
  });

  it("supports custom turnCapability.secretName and optional=false on gateway-edge", () => {
    const pod = renderGatewayDeployment({
      "turnCapability.secretName": "custom-turn-cap-key",
      "turnCapability.optional": "false",
    });
    const edge = pod.spec.containers.find((c) => c.name === "gateway-edge")!;
    const edgeSigningEnv = (edge.env ?? []).find((e) => e.name === "TURN_CAPABILITY_SIGNING_KEY");
    expect(edgeSigningEnv).toEqual({
      name: "TURN_CAPABILITY_SIGNING_KEY",
      valueFrom: {
        secretKeyRef: {
          name: "custom-turn-cap-key",
          key: "private-key",
          optional: false,
        },
      },
    });
  });

  it("mounts TURN_CAPABILITY_PUBLIC_KEY (and never the private signing key) in octogee-api", () => {
    const rendered = umbrella.helmTemplate();
    const docs = parseAllDocuments(rendered)
      .map((doc) => doc.toJS() as Record<string, any> | null)
      .filter((doc): doc is Record<string, any> => doc !== null);
    const apiDep = docs.find((d) => d.kind === "Deployment" && d.metadata?.name === "octogee-api");
    expect(apiDep).toBeDefined();
    const container = apiDep!.spec.template.spec.containers[0] as ContainerSpec;
    const pubEnv = (container.env ?? []).find((e) => e.name === "TURN_CAPABILITY_PUBLIC_KEY");
    expect(pubEnv).toEqual({
      name: "TURN_CAPABILITY_PUBLIC_KEY",
      valueFrom: {
        secretKeyRef: {
          name: "gateway-turn-capability",
          key: "public-key",
          optional: true,
        },
      },
    });
    const enforceEnv = (container.env ?? []).find((e) => e.name === "TURN_CAPABILITY_ENFORCE");
    expect(enforceEnv).toEqual({
      name: "TURN_CAPABILITY_ENFORCE",
      value: "false",
    });
    expect((container.env ?? []).map((e) => e.name)).not.toContain("TURN_CAPABILITY_SIGNING_KEY");
  });
});
