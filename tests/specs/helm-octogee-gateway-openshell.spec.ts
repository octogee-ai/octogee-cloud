import { describe, it, expect, beforeAll } from "vitest";
import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { parseAllDocuments, parseDocument } from "yaml";

const REPO_ROOT = path.resolve(__dirname, "../..");
const CHART_PATH = path.join(REPO_ROOT, "charts/octogee-gateway");

const BASE_REQUIRED_VALUES: Record<string, unknown> = {
  gatewayId: "shared-a",
  imageTag: "abc1234",
  image: { repository: "registry.example/octogee-gateway" },
  gatewayEdge: {
    image: { repository: "registry.example/gateway-edge" },
    publicAppOrigins: ["https://app-test.example.com"],
  },
  env: {
    mmSiteUrl: "https://mm-test.example.com",
    mmInternalUrl: "http://mattermost.octogee-test.svc.cluster.local:8065",
  },
};

const ENABLED_OPENSHELL_VALUES: Record<string, unknown> = {
  openshell: {
    shared: {
      enabled: true,
      gatewayEndpoint: "https://openshell.openshell-system.svc.cluster.local:8080",
      image: "registry.example/octogee-openshell:v1",
      networkPolicy: {
        port: 8080,
        egressCidrs: ["10.42.0.10/32"],
      },
    },
  },
};

interface K8sDoc {
  apiVersion?: string;
  kind?: string;
  metadata?: { name?: string; labels?: Record<string, string> };
  data?: Record<string, string>;
  spec?: Record<string, unknown>;
}

interface ContainerSpec {
  name: string;
  env?: Array<{ name: string; value?: string; valueFrom?: unknown }>;
  volumeMounts?: Array<{ name: string; mountPath: string; subPath?: string; readOnly?: boolean }>;
}

interface DeploymentDoc extends K8sDoc {
  spec: {
    template: {
      metadata?: { labels?: Record<string, string>; annotations?: Record<string, string> };
      spec: {
        initContainers: ContainerSpec[];
        containers: ContainerSpec[];
        volumes: Array<{
          name: string;
          configMap?: { name: string; defaultMode?: number; items?: Array<{ key: string; path: string }> };
        }>;
      };
    };
  };
}

interface NetworkPolicyDoc extends K8sDoc {
  spec: {
    podSelector: { matchLabels: Record<string, string> };
    policyTypes: string[];
    egress?: Array<{
      to?: Array<{
        ipBlock?: { cidr: string; except?: string[] };
        namespaceSelector?: { matchLabels: Record<string, string> };
        podSelector?: { matchLabels: Record<string, string> };
      }>;
      ports?: Array<{ protocol: string; port: number }>;
    }>;
  };
}

function deepMerge(
  base: Record<string, unknown>,
  override: Record<string, unknown>,
): Record<string, unknown> {
  const result: Record<string, unknown> = { ...base };
  for (const [key, val] of Object.entries(override)) {
    const existing = result[key];
    if (
      val !== null &&
      typeof val === "object" &&
      !Array.isArray(val) &&
      existing !== null &&
      typeof existing === "object" &&
      !Array.isArray(existing)
    ) {
      result[key] = deepMerge(
        existing as Record<string, unknown>,
        val as Record<string, unknown>,
      );
    } else {
      result[key] = val;
    }
  }
  return result;
}

function runHelmTemplate(
  overrides: Record<string, unknown> = {},
  releaseName = "octogee-gw-shared-a",
): { status: number | null; stdout: string; stderr: string } {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-helm-openshell-"));
  const valuesFile = path.join(tmpDir, "values.json");
  try {
    const merged = deepMerge(BASE_REQUIRED_VALUES, overrides);
    fs.writeFileSync(valuesFile, JSON.stringify(merged), "utf8");
    return spawnSync(
      "helm",
      [
        "template",
        releaseName,
        CHART_PATH,
        "--namespace=octogee-test",
        "-f",
        valuesFile,
      ],
      { encoding: "utf8" },
    );
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
}

function renderDocs(overrides: Record<string, unknown> = {}): { raw: string; docs: K8sDoc[] } {
  const result = runHelmTemplate(overrides);
  if (result.status !== 0) {
    throw new Error(`helm template failed (status=${String(result.status)}):\n${result.stderr}`);
  }
  const docs = parseAllDocuments(result.stdout)
    .map((doc) => doc.toJS() as K8sDoc | null)
    .filter((doc): doc is K8sDoc => Boolean(doc && doc.kind));
  return { raw: result.stdout, docs };
}

function expectRenderFailure(overrides: Record<string, unknown>): string {
  const result = runHelmTemplate(overrides);
  expect(result.status, `expected helm template to fail, got stdout:\n${result.stdout}`).not.toBe(0);
  return result.stderr;
}

function findDoc<T extends K8sDoc>(docs: K8sDoc[], kind: string, name: string): T | undefined {
  return docs.find((doc) => doc.kind === kind && doc.metadata?.name === name) as T | undefined;
}

function envMap(container: ContainerSpec): Record<string, string | undefined> {
  return Object.fromEntries((container.env ?? []).map((entry) => [entry.name, entry.value]));
}

beforeAll(() => {
  if (!fs.existsSync(CHART_PATH)) {
    throw new Error(`octogee-gateway chart not found at ${CHART_PATH}`);
  }
});

describe("charts/octogee-gateway/ — opt-in OpenShell shared barn support", () => {
  it("defaults openshell.shared.enabled to false in values.yaml and produces zero diff vs omitted values", () => {
    const values = parseDocument(
      fs.readFileSync(path.join(CHART_PATH, "values.yaml"), "utf8"),
    ).toJS() as { openshell?: { shared?: { enabled?: boolean; policyPath?: string } } };
    expect(values.openshell?.shared?.enabled).toBe(false);
    expect(values.openshell?.shared?.policyPath).toBe("/etc/octogee/openshell/policy.yaml");

    const implicitDefault = renderDocs();
    const explicitDisabled = renderDocs({
      openshell: {
        shared: {
          enabled: false,
          gatewayEndpoint: "https://ignored.example.com:8080",
          image: "registry.example/ignored:v1",
          networkPolicy: { egressCidrs: ["10.42.0.10/32"] },
        },
      },
    });
    expect(explicitDisabled.raw).toBe(implicitDefault.raw);

    expect(implicitDefault.docs.filter((doc) => doc.kind === "ConfigMap")).toHaveLength(0);
    expect(
      findDoc(implicitDefault.docs, "NetworkPolicy", "octogee-gateway-openshell-egress-shared-a"),
    ).toBeUndefined();
    const dep = findDoc<DeploymentDoc>(implicitDefault.docs, "Deployment", "octogee-gateway-shared-a");
    expect(dep).toBeDefined();
    expect(dep!.spec.template.metadata?.annotations).toBeUndefined();
    expect(dep!.spec.template.spec.volumes.map((v) => v.name)).not.toContain("openshell-policy");
    for (const container of dep!.spec.template.spec.containers) {
      expect(container.volumeMounts?.map((m) => m.name) ?? []).not.toContain("openshell-policy");
      const openshellVars = (container.env ?? []).filter((e) =>
        e.name.startsWith("OCTOGEE_SHARED_OPENSHELL_"),
      );
      expect(openshellVars).toHaveLength(0);
    }
  });

  it("renders 4-layer policy ConfigMap, read-only mount, env vars, checksum annotation, and scoped egress NetworkPolicy when enabled", () => {
    const { docs } = renderDocs(
      deepMerge(ENABLED_OPENSHELL_VALUES, {
        revisionId: "shared-a-r3",
        openshell: {
          shared: {
            command: "/usr/local/bin/openshell",
            gateway: "shared-barn",
            imageAllowlist: [
              "registry.example/octogee-openshell:v1",
              "registry.example/octogee-openshell:v2",
            ],
            agentImages: {
              "octogee-alice-coach": "registry.example/octogee-openshell:v2",
            },
            timeoutSeconds: 180,
            remoteWorkspaceDir: "/sandbox/workspace",
            remoteAgentWorkspaceDir: "/sandbox/agent",
            networkPolicy: {
              port: 8443,
              egressCidrs: ["10.42.0.10/32"],
              egressNamespaceSelector: { "kubernetes.io/metadata.name": "openshell-system" },
              egressPodSelector: { app: "openshell-gateway" },
            },
          },
        },
      }),
    );

    const cm = findDoc(docs, "ConfigMap", "octogee-gateway-shared-a-r3-openshell-policy");
    expect(cm).toBeDefined();
    const policyRaw = cm!.data?.["policy.yaml"];
    expect(policyRaw).toBeTruthy();
    const parsedPolicy = parseDocument(policyRaw!).toJS() as {
      version: number;
      filesystem_policy: {
        include_workdir: boolean;
        read_only: string[];
        read_write: string[];
      };
      landlock: { compatibility: string };
      process: { run_as_user: string; run_as_group: string };
      network_policies?: unknown;
    };
    expect(parsedPolicy.version).toBe(1);
    expect(parsedPolicy.landlock).toEqual({ compatibility: "hard_requirement" });
    expect(parsedPolicy.process).toEqual({ run_as_user: "sandbox", run_as_group: "sandbox" });
    expect(parsedPolicy.filesystem_policy.include_workdir).toBe(true);
    expect(parsedPolicy.filesystem_policy.read_write).toEqual(["/sandbox", "/tmp", "/dev/null"]);
    expect(parsedPolicy.filesystem_policy.read_only).toContain("/usr");
    expect(parsedPolicy.network_policies).toBeUndefined();

    const dep = findDoc<DeploymentDoc>(docs, "Deployment", "octogee-gateway-shared-a-r3");
    expect(dep).toBeDefined();
    const checksum = dep!.spec.template.metadata?.annotations?.["checksum/openshell-policy"];
    expect(checksum).toMatch(/^[a-f0-9]{64}$/);

    const gateway = dep!.spec.template.spec.containers.find((c) => c.name === "gateway")!;
    const edge = dep!.spec.template.spec.containers.find((c) => c.name === "gateway-edge")!;
    const gwEnv = envMap(gateway);
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_STAGED).toBe("true");
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_ENABLED).toBeUndefined();
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_GATEWAY_ENDPOINT).toBe(
      "https://openshell.openshell-system.svc.cluster.local:8080",
    );
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_POLICY).toBe("/etc/octogee/openshell/policy.yaml");
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_IMAGE).toBe("registry.example/octogee-openshell:v1");
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_COMMAND).toBe("/usr/local/bin/openshell");
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_GATEWAY).toBe("shared-barn");
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST).toBe(
      "registry.example/octogee-openshell:v1,registry.example/octogee-openshell:v2",
    );
    expect(JSON.parse(gwEnv.OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES ?? "{}")).toEqual({
      "octogee-alice-coach": "registry.example/octogee-openshell:v2",
    });
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_TIMEOUT_SECONDS).toBe("180");
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_REMOTE_WORKSPACE_DIR).toBe("/sandbox/workspace");
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_REMOTE_AGENT_WORKSPACE_DIR).toBe("/sandbox/agent");
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_WORKSPACE).toBeUndefined();
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_MODE).toBeUndefined();
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_AUTO_PROVIDERS).toBeUndefined();

    expect(gateway.volumeMounts).toContainEqual({
      name: "openshell-policy",
      mountPath: "/etc/octogee/openshell/policy.yaml",
      subPath: "policy.yaml",
      readOnly: true,
    });
    expect(dep!.spec.template.spec.volumes).toContainEqual({
      name: "openshell-policy",
      configMap: {
        name: "octogee-gateway-shared-a-r3-openshell-policy",
        defaultMode: 292,
        items: [{ key: "policy.yaml", path: "policy.yaml" }],
      },
    });

    // Sidecar and init container must not receive OpenShell env vars or policy mount
    expect(
      (edge.env ?? []).filter((e) => e.name.startsWith("OCTOGEE_SHARED_OPENSHELL_")),
    ).toHaveLength(0);
    expect(edge.volumeMounts?.map((m) => m.name) ?? []).not.toContain("openshell-policy");
    for (const init of dep!.spec.template.spec.initContainers) {
      expect(init.volumeMounts?.map((m) => m.name) ?? []).not.toContain("openshell-policy");
    }

    const np = findDoc<NetworkPolicyDoc>(
      docs,
      "NetworkPolicy",
      "octogee-gateway-openshell-egress-shared-a-r3",
    );
    expect(np).toBeDefined();
    expect(np!.spec.policyTypes).toEqual(["Egress"]);
    expect(np!.spec.podSelector.matchLabels).toEqual({
      app: "octogee-gateway",
      "gateway-instance": "shared-a-r3",
    });
    expect(np!.spec.egress).toEqual([
      {
        to: [
          { ipBlock: { cidr: "10.42.0.10/32" } },
          {
            namespaceSelector: {
              matchLabels: { "kubernetes.io/metadata.name": "openshell-system" },
            },
            podSelector: {
              matchLabels: { app: "openshell-gateway" },
            },
          },
        ],
        ports: [{ protocol: "TCP", port: 8443 }],
      },
    ]);
  });

  it("renders configurable binary-scoped L7 policy allowlist rules and updates checksum/openshell-policy on policy changes", () => {
    const baseline = renderDocs(ENABLED_OPENSHELL_VALUES);
    const baselineChecksum = findDoc<DeploymentDoc>(
      baseline.docs,
      "Deployment",
      "octogee-gateway-shared-a",
    )!.spec.template.metadata?.annotations?.["checksum/openshell-policy"];

    const withRules = renderDocs(
      deepMerge(ENABLED_OPENSHELL_VALUES, {
        openshell: {
          shared: {
            policy: {
              networkPolicies: [
                {
                  key: "npm_registry",
                  name: "npm registry (read-only)",
                  host: "registry.npmjs.org",
                  port: 443,
                  protocol: "rest",
                  allowedIps: ["104.16.0.0/16"],
                  rules: [
                    { method: "GET", path: "/**" },
                    { method: "HEAD", path: "/**" },
                  ],
                  binaries: ["/usr/local/bin/node"],
                },
              ],
            },
          },
        },
      }),
    );

    const updatedChecksum = findDoc<DeploymentDoc>(
      withRules.docs,
      "Deployment",
      "octogee-gateway-shared-a",
    )!.spec.template.metadata?.annotations?.["checksum/openshell-policy"];
    expect(updatedChecksum).toMatch(/^[a-f0-9]{64}$/);
    expect(updatedChecksum).not.toBe(baselineChecksum);

    const cm = findDoc(withRules.docs, "ConfigMap", "octogee-gateway-shared-a-openshell-policy")!;
    const parsed = parseDocument(cm.data!["policy.yaml"]).toJS() as {
      network_policies: Record<
        string,
        {
          name: string;
          endpoints: Array<{
            host: string;
            port: number;
            protocol: string;
            enforcement: string;
            allowed_ips: string[];
            rules: Array<{ allow: { method: string; path: string } }>;
          }>;
          binaries: Array<{ path: string }>;
        }
      >;
    };
    expect(parsed.network_policies.npm_registry).toEqual({
      name: "npm registry (read-only)",
      endpoints: [
        {
          host: "registry.npmjs.org",
          port: 443,
          protocol: "rest",
          enforcement: "enforce",
          allowed_ips: ["104.16.0.0/16"],
          rules: [
            { allow: { method: "GET", path: "/**" } },
            { allow: { method: "HEAD", path: "/**" } },
          ],
        },
      ],
      binaries: [{ path: "/usr/local/bin/node" }],
    });
  });

  it("mounts only the named gateway's OpenShell client bundle across revisions", () => {
    const settings = deepMerge(ENABLED_OPENSHELL_VALUES, {
      revisionId: "shared-a-r3",
      openshell: { shared: { gateway: "openshell", mountClientTLS: true } },
    });
    const { docs } = renderDocs(settings);
    const spec = findDoc<DeploymentDoc>(docs, "Deployment", "octogee-gateway-shared-a-r3")!.spec.template.spec;
    expect(spec.volumes.find((v) => v.name === "openshell-client")).toEqual({
      name: "openshell-client",
      secret: {
        secretName: "openshell-client-shared-a",
        defaultMode: 288,
        items: ["ca.crt", "tls.crt", "tls.key"].map((key) => ({ key, path: key })),
      },
    });
    for (const container of [...spec.initContainers, ...spec.containers]) {
      const mount = container.volumeMounts?.find((m) => m.name === "openshell-client");
      const hosts = container.volumeMounts?.find((m) => m.name === "openshell-known-hosts");
      if (container.name === "gateway") {
        expect(hosts).toEqual({ name: "openshell-known-hosts", mountPath: "/home/node/.config/openshell/known_hosts" });
      } else {
        expect(hosts).toBeUndefined();
      }
      if (container.name === "gateway") {
        expect(mount).toMatchObject({ readOnly: true, mountPath: "/home/node/.config/openshell/gateways/openshell/mtls" });
      } else {
        expect(mount).toBeUndefined();
      }
    }
    expect(expectRenderFailure(deepMerge(settings, {
      openshell: { shared: { gatewayEndpoint: "http://workers.example:8080" } },
    }))).toContain("requires gateway openshell");
  });

  it("requires NetworkPolicy for staged gateways", () => {
    expect(expectRenderFailure(deepMerge(ENABLED_OPENSHELL_VALUES, {
      networkPolicy: { enabled: false },
    }))).toContain("requires networkPolicy.enabled");
  });

  it("omits optional env vars when unset", () => {
    const { docs } = renderDocs(ENABLED_OPENSHELL_VALUES);
    const dep = findDoc<DeploymentDoc>(docs, "Deployment", "octogee-gateway-shared-a")!;
    const gwEnv = envMap(dep.spec.template.spec.containers.find((c) => c.name === "gateway")!);
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_STAGED).toBe("true");
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_ENABLED).toBeUndefined();
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_COMMAND).toBeUndefined();
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_GATEWAY).toBeUndefined();
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST).toBeUndefined();
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES).toBeUndefined();
    expect(gwEnv.OCTOGEE_SHARED_OPENSHELL_TIMEOUT_SECONDS).toBeUndefined();
  });

  it.each(["isolated", "builder"])(
    "fails helm template when openshell.shared.enabled=true on %s gateway class",
    (gatewayClass) => {
      const stderr = expectRenderFailure(
        deepMerge(ENABLED_OPENSHELL_VALUES, {
          gatewayClass,
          imageProfile: gatewayClass,
          runtimeKind: "gce-vm",
        }),
      );
      expect(stderr).toMatch(/allowed on shared gateways only/);
    },
  );

  it("fails helm template when gatewayEndpoint is missing", () => {
    const stderr = expectRenderFailure(
      deepMerge(ENABLED_OPENSHELL_VALUES, {
        openshell: { shared: { gatewayEndpoint: "" } },
      }),
    );
    expect(stderr).toMatch(/gatewayEndpoint/);
  });

  it("fails helm template when image is missing", () => {
    const stderr = expectRenderFailure(
      deepMerge(ENABLED_OPENSHELL_VALUES, {
        openshell: { shared: { image: "" } },
      }),
    );
    expect(stderr).toMatch(/image/);
  });

  it("fails helm template when neither egressCidrs nor egressNamespaceSelector is set", () => {
    const stderr = expectRenderFailure(
      deepMerge(ENABLED_OPENSHELL_VALUES, {
        openshell: { shared: { networkPolicy: { egressCidrs: [], egressNamespaceSelector: {} } } },
      }),
    );
    expect(stderr).toMatch(/egressCidrs or egressNamespaceSelector/);
  });

  it("fails helm template when egressPodSelector is set without egressNamespaceSelector", () => {
    const stderr = expectRenderFailure(
      deepMerge(ENABLED_OPENSHELL_VALUES, {
        openshell: {
          shared: {
            networkPolicy: {
              egressCidrs: ["10.42.0.10/32"],
              egressNamespaceSelector: {},
              egressPodSelector: { app: "openshell-gateway" },
            },
          },
        },
      }),
    );
    expect(stderr).toMatch(/egressPodSelector requires networkPolicy\.egressNamespaceSelector/);
  });

  it.each([
    "policy.yaml",
    "etc/octogee/policy.yaml",
    "/home/node/.openclaw/policy.yaml",
    "/etc/octogee/.hidden/policy.yaml",
    "/etc/octogee/.policy.yaml",
    "/etc/../etc/policy.yaml",
    "/",
  ])("fails helm template for relative, hidden, or invalid policyPath %s", (policyPath) => {
    const stderr = expectRenderFailure(
      deepMerge(ENABLED_OPENSHELL_VALUES, {
        openshell: { shared: { policyPath } },
      }),
    );
    expect(stderr).toMatch(/policyPath/);
  });

  it.each([
    "169.254.169.254/32",
    "169.254.0.0/16",
    "169.0.0.0/8",
    "0.0.0.0/0",
  ])("fails helm template when networkPolicy.egressCidrs includes forbidden CIDR %s", (cidr) => {
    const stderr = expectRenderFailure(
      deepMerge(ENABLED_OPENSHELL_VALUES, {
        openshell: { shared: { networkPolicy: { egressCidrs: [cidr] } } },
      }),
    );
    expect(stderr).toMatch(/egressCidrs/);
  });

  it.each([
    ["metadata.google.internal", []],
    ["169.254.169.254", []],
    ["10.0.0.5", []],
    ["172.16.0.1", []],
    ["192.168.1.1", []],
    ["100.64.0.1", []],
    ["127.0.0.1", []],
    ["localhost", []],
    ["*.npmjs.org", []],
    ["registry.npmjs.org", ["169.254.0.0/16"]],
    ["registry.npmjs.org", ["10.0.0.0/8"]],
    ["registry.npmjs.org", ["172.16.0.0/12"]],
    ["registry.npmjs.org", ["192.168.0.0/16"]],
    ["registry.npmjs.org", ["100.64.0.0/10"]],
    ["::169.254.169.254", []],
    ["::ffff:169.254.169.254", []],
    ["64:ff9b::169.254.169.254", []],
    ["2002:a9fe:a9fe::1", []],
    ["2001:db8::1", []],
    ["registry.npmjs.org", ["fe00::/8"]],
    ["registry.npmjs.org", ["8000::/1"]],
    ["registry.npmjs.org", ["2000::/2"]],
    ["registry.npmjs.org", ["::/0"]],
    ["registry.npmjs.org", ["::169.254.169.254"]],
    ["registry.npmjs.org", ["::ffff:169.254.169.254"]],
    ["registry.npmjs.org", ["64:ff9b::169.254.169.254"]],
    ["registry.npmjs.org", ["64:ff9b:1::/48"]],
    ["registry.npmjs.org", ["fc00::/7"]],
    ["registry.npmjs.org", ["fe80::/10"]],
    ["registry.npmjs.org", ["ff00::/8"]],
    ["registry.npmjs.org", ["2002::/16"]],
    ["registry.npmjs.org", ["2001:db8::/32"]],
    ["2606:4700:4700::/48", []],
  ])(
    "rejects forbidden policy egress target host=%s allowedIps=%j",
    (host, allowedIps) => {
      const stderr = expectRenderFailure(
        deepMerge(ENABLED_OPENSHELL_VALUES, {
          openshell: {
            shared: {
              policy: {
                networkPolicies: [
                  {
                    key: "bad_rule",
                    host,
                    port: 443,
                    allowedIps,
                    binaries: ["/usr/local/bin/node"],
                  },
                ],
              },
            },
          },
        }),
      );
      expect(stderr).toMatch(/openshell\.shared/);
    },
  );

  it("permits valid Global Unicast IPv6 addresses and CIDRs inside 2000::/3", () => {
    const { docs } = renderDocs(
      deepMerge(ENABLED_OPENSHELL_VALUES, {
        openshell: {
          shared: {
            policy: {
              networkPolicies: [
                {
                  key: "cloudflare_v6",
                  name: "Public IPv6 endpoint",
                  host: "2606:4700:4700::1111",
                  port: 443,
                  protocol: "rest",
                  allowedIps: ["2606:4700:4700::/48"],
                  binaries: ["/usr/local/bin/node"],
                },
              ],
            },
          },
        },
      }),
    );

    const cm = findDoc(docs, "ConfigMap", "octogee-gateway-shared-a-openshell-policy")!;
    const parsed = parseDocument(cm.data!["policy.yaml"]).toJS() as {
      network_policies: {
        cloudflare_v6: {
          endpoints: Array<{ host: string; allowed_ips: string[] }>;
        };
      };
    };
    expect(parsed.network_policies.cloudflare_v6.endpoints[0]).toMatchObject({
      host: "2606:4700:4700::1111",
      allowed_ips: ["2606:4700:4700::/48"],
    });
  });

  it("rejects image or agentImages outside imageAllowlist and rejects restricted readOnlyPaths", () => {
    expect(
      expectRenderFailure(
        deepMerge(ENABLED_OPENSHELL_VALUES, {
          openshell: {
            shared: {
              imageAllowlist: ["registry.example/other:v1"],
            },
          },
        }),
      ),
    ).toMatch(/not present in imageAllowlist/);

    expect(
      expectRenderFailure(
        deepMerge(ENABLED_OPENSHELL_VALUES, {
          openshell: {
            shared: {
              policy: {
                readOnlyPaths: ["/usr", "/var/run/secrets"],
              },
            },
          },
        }),
      ),
    ).toMatch(/restricted host path/);

    expect(
      expectRenderFailure(
        deepMerge(ENABLED_OPENSHELL_VALUES, {
          openshell: {
            shared: {
              policy: {
                readOnlyPaths: ["/usr", "/etc/octogee-registry-credentials"],
              },
            },
          },
        }),
      ),
    ).toMatch(/restricted host secret path/);
  });

  it("rejects forbidden schema fields (workspace, readWritePaths) via values.schema.json", () => {
    expect(
      expectRenderFailure(
        deepMerge(ENABLED_OPENSHELL_VALUES, {
          openshell: { shared: { workspace: "shared-default" } },
        }),
      ),
    ).toMatch(/additional properties|workspace/i);

    expect(
      expectRenderFailure(
        deepMerge(ENABLED_OPENSHELL_VALUES, {
          openshell: { shared: { policy: { readWritePaths: ["/etc"] } } },
        }),
      ),
    ).toMatch(/additional properties|readWritePaths/i);
  });
});
