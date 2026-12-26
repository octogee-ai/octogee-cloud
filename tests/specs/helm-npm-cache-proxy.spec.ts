import { describe, expect, it } from "vitest";
import { parse } from "yaml";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-npm-cache-proxy-");
const DIGEST = `sha256:${"1".repeat(64)}`;

const ENABLED = [
  "npmCacheProxy:",
  "  enabled: true",
  "  gcpServiceAccount: npm-cache-proxy@example.iam.gserviceaccount.com",
  "  upstreamRegistryUrl: https://us-npm.pkg.dev/example-project/npm/",
].join("\n");

const IMAGE = {
  "npmCacheProxy.image.repository": "registry.example/npm-cache-proxy",
  "npmCacheProxy.image.tag": "aaaaaaa",
  "npmCacheProxy.image.digest": DIGEST,
};

interface ProxyContainer {
  image: string;
  command?: string[];
}

function proxyContainer(sets: Record<string, string> = IMAGE): ProxyContainer {
  const deployment = findDoc(chart.helmTemplate({ extraValues: ENABLED, sets }), "Deployment", "octogee-npm-cache-proxy");
  expect(deployment, "the enabled proxy renders its Deployment").not.toBeNull();
  const parsed = parse(deployment!) as { spec: { template: { spec: { containers: ProxyContainer[] } } } };
  return parsed.spec.template.spec.containers[0]!;
}

describe("the npm cache proxy", () => {
  it("runs its own image's entry point, not the platform API image", () => {
    const container = proxyContainer();

    expect(container.image).toBe(`registry.example/npm-cache-proxy:aaaaaaa@${DIGEST}`);
    expect(container.command).toBeUndefined();
  });

  it.each(["repository", "tag", "digest"])("stops at render when npmCacheProxy.image.%s is empty", (field) => {
    expect(() => chart.helmTemplate({ extraValues: ENABLED, sets: { ...IMAGE, [`npmCacheProxy.image.${field}`]: "" } }))
      .toThrow(`npmCacheProxy.image.${field} is required`);
  });

  it("allows GKE Dataplane V2 Workload Identity egress to kube-system gke-metadata-server", () => {
    const policy = findDoc(
      chart.helmTemplate({ extraValues: ENABLED, sets: IMAGE }),
      "NetworkPolicy",
      "octogee-npm-cache-proxy-egress",
    );
    expect(policy, "the enabled proxy renders its egress NetworkPolicy").not.toBeNull();
    const parsed = parse(policy!) as {
      spec: {
        egress: Array<{
          to: Array<Record<string, unknown>>;
          ports: Array<{ protocol: string; port: number }>;
        }>;
      };
    };

    expect(parsed.spec.egress).toEqual(
      expect.arrayContaining([
        {
          to: [{ ipBlock: { cidr: "169.254.169.252/32" } }],
          ports: [
            { protocol: "TCP", port: 987 },
            { protocol: "TCP", port: 988 },
          ],
        },
        {
          to: [{ ipBlock: { cidr: "169.254.169.254/32" } }],
          ports: [
            { protocol: "TCP", port: 80 },
            { protocol: "TCP", port: 8080 },
          ],
        },
        {
          to: [
            {
              namespaceSelector: { matchLabels: { "kubernetes.io/metadata.name": "kube-system" } },
              podSelector: { matchLabels: { "k8s-app": "gke-metadata-server" } },
            },
          ],
          ports: [
            { protocol: "TCP", port: 987 },
            { protocol: "TCP", port: 988 },
          ],
        },
      ]),
    );
  });

  it("renders nothing for the proxy when it is disabled", () => {
    expect(findDoc(chart.helmTemplate(), "Deployment", "octogee-npm-cache-proxy")).toBeNull();
  });
});
