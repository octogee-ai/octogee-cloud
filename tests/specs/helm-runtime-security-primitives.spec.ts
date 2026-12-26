import { execFileSync, spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { parseAllDocuments } from "yaml";
import { afterAll, beforeAll, describe, expect, it } from "vitest";

import { INSTALLATION_SETS, useUmbrellaChart } from "./helpers/umbrella-chart";

type Doc = Record<string, any>;

const REPO_ROOT = path.resolve(__dirname, "../..");
const UMBRELLA_PATH = path.join(REPO_ROOT, "charts/octogee");
const chart = useUmbrellaChart("octogee-runtime-security-primitives-");

function parseAll(rendered: string): Doc[] {
  return parseAllDocuments(rendered)
    .map((doc) => doc.toJSON() as Doc | null)
    .filter((doc): doc is Doc => doc !== null);
}

function findParsed(docs: Doc[], kind: string, name: string, namespace?: string): Doc | undefined {
  return docs.find(
    (doc) =>
      doc.kind === kind &&
      doc.metadata?.name === name &&
      (namespace === undefined || doc.metadata?.namespace === namespace),
  );
}

const BASELINE_CAPABILITIES = [
  "AUDIT_WRITE", "CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "MKNOD",
  "NET_BIND_SERVICE", "SETFCAP", "SETGID", "SETPCAP", "SETUID", "SYS_CHROOT",
];

function podSecurityViolations(level: string, pod: Doc): string[] {
  if (level !== "baseline" && level !== "restricted") throw new Error(`Unexpected pod security level ${level}`);
  const restricted = level === "restricted";
  const allowed = restricted ? ["NET_BIND_SERVICE"] : BASELINE_CAPABILITIES;
  const violations = ["hostNetwork", "hostPID", "hostIPC"].filter((field) => pod[field]);
  for (const volume of pod.volumes ?? []) if (volume.hostPath) violations.push(`${volume.name}: hostPath`);
  for (const container of [...(pod.initContainers ?? []), ...pod.containers]) {
    const security = { ...pod.securityContext, ...container.securityContext };
    const report = (problem: string) => violations.push(`${container.name}: ${problem}`);
    if (security.privileged) report("privileged");
    if (container.ports?.some((port: Doc) => port.hostPort)) report("hostPort");
    for (const capability of security.capabilities?.add ?? []) if (!allowed.includes(capability)) report(capability);
    if (!restricted) continue;
    if (security.runAsNonRoot !== true || security.runAsUser === 0) report("runs as root");
    if (security.allowPrivilegeEscalation !== false) report("privilege escalation");
    if (!security.capabilities?.drop?.includes("ALL")) report("keeps default capabilities");
  }
  return violations;
}

describe("upstream runtime security primitives", () => {
  describe("networkPolicy.enforceDefaultDeny safe default and explicit opt-in", () => {
    let tempDir = "";
    let packagedChart = "";

    beforeAll(() => {
      tempDir = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-default-deny-"));
      const src = path.join(tempDir, "octogee");
      fs.cpSync(UMBRELLA_PATH, src, { recursive: true });
      execFileSync("helm", ["package", src, "--destination", tempDir], { encoding: "utf8" });
      packagedChart = path.join(tempDir, "octogee-0.1.0.tgz");
    });

    afterAll(() => {
      if (tempDir) fs.rmSync(tempDir, { recursive: true, force: true });
    });

    function renderBase(extraSets: Record<string, string> = {}, isUpgrade = false) {
      const baseSets: Record<string, string> = {
        ...INSTALLATION_SETS,
        "global.deploymentTargetId": "prod-example",
        "global.deploymentProjectId": "example-project",
        "global.customerHostingProjectId": "example-project",
        "global.publicAppOrigins[0]": "https://app.example.com",
        "glm-controller.gatewayServiceAccount": "octogee-gateway@example.iam.gserviceaccount.com",
        "glm-controller.workloadIdentityProject": "example-project",
        "npmCacheProxy.enabled": "false",
        "gatewayFleet.networkPolicy.enabled": "false",
        ...extraSets,
      };
      return spawnSync(
        "helm",
        [
          "template",
          "octogee",
          packagedChart,
          "-n",
          "octogee-prod",
          ...(isUpgrade ? ["--is-upgrade"] : []),
          ...Object.entries(baseSets).flatMap(([k, v]) => ["--set", `${k}=${v}`]),
        ],
        { encoding: "utf8" },
      );
    }

    it("upgrades cleanly with minimal values by keeping enforceDefaultDeny off by default", () => {
      const ok = renderBase({}, true);
      expect(ok.status, ok.stderr).toBe(0);
      const docs = parseAll(ok.stdout);
      expect(findParsed(docs, "NetworkPolicy", "namespace-default-deny")).toBeUndefined();
    });

    it("fails closed with explicit CIDR requirement when enforceDefaultDeny=true omits CIDRs", () => {
      const failed = renderBase({
        "networkPolicy.enforceDefaultDeny": "true",
      });
      expect(failed.status).not.toBe(0);
      expect(failed.stderr).toMatch(/networkPolicy\.(?:controlPlaneCidr|privateServicesCidr) is required/);

      const ok = renderBase({
        "networkPolicy.enforceDefaultDeny": "true",
        "networkPolicy.controlPlaneCidr": "172.16.0.0/28",
        "networkPolicy.privateServicesCidr": "10.10.0.0/16",
      });
      expect(ok.status, ok.stderr).toBe(0);
      const docs = parseAll(ok.stdout);
      expect(findParsed(docs, "NetworkPolicy", "namespace-default-deny")).toBeDefined();
    });
  });

  describe("gatewayFleet.isolatedNamespace", () => {
    const BASE_ISO_SETS: Record<string, string> = {
      "gatewayFleet.isolatedNamespace.enabled": "true",
      "global.gatewayNamespace": "octogee-local-gateways",
      "projectRunner.apiServerEgressCidrs[0]": "172.16.0.1/32",
      "networkPolicy.serviceCidr": "10.96.0.0/12",
      "networkPolicy.enforceDefaultDeny": "true",
      "networkPolicy.controlPlaneCidr": "172.16.0.0/28",
      "networkPolicy.privateServicesCidr": "10.10.0.0/16",
      "serviceAccount.gcpServiceAccount": "octogee-gateway@example.iam.gserviceaccount.com",
    };

    it("omits isolated namespace resources by default", () => {
      const docs = parseAll(chart.helmTemplate({ namespace: "octogee-local" }));
      expect(findParsed(docs, "Namespace", "octogee-local-gateways")).toBeUndefined();
      expect(findParsed(docs, "Role", "glm-controller-gateways")).toBeUndefined();
      expect(findParsed(docs, "NetworkPolicy", "gateway-namespace-default-deny")).toBeUndefined();
    });

    it("renders baseline PSA namespace with restricted audit, RBAC, NetworkPolicies, and zero closed-product names by default", () => {
      const rendered = chart.helmTemplate({
        namespace: "octogee-local",
        sets: BASE_ISO_SETS,
      });
      const docs = parseAll(rendered);
      const gwNs = "octogee-local-gateways";

      const ns = findParsed(docs, "Namespace", gwNs);
      expect(ns).toBeDefined();
      expect(ns!.metadata.annotations).toMatchObject({
        "helm.sh/resource-policy": "keep",
      });
      expect(ns!.metadata.labels).toMatchObject({
        "octogee.io/gateway-fleet": "true",
        "octogee.io/control-namespace": "octogee-local",
        "pod-security.kubernetes.io/enforce": "baseline",
        "pod-security.kubernetes.io/audit": "restricted",
        "pod-security.kubernetes.io/warn": "restricted",
      });

      const sa = findParsed(docs, "ServiceAccount", "octogee-gateway", gwNs);
      expect(sa).toBeDefined();
      expect(sa!.automountServiceAccountToken).toBe(false);
      expect(sa!.metadata.annotations).toMatchObject({
        "helm.sh/resource-policy": "keep",
        "iam.gke.io/gcp-service-account": "octogee-gateway@example.iam.gserviceaccount.com",
      });

      const role = findParsed(docs, "Role", "glm-controller-gateways", gwNs);
      expect(role).toBeDefined();
      expect(role!.metadata.annotations?.["helm.sh/resource-policy"]).toBe("keep");
      const rb = findParsed(docs, "RoleBinding", "glm-controller-gateways", gwNs);
      expect(rb).toBeDefined();
      expect(rb!.metadata.annotations?.["helm.sh/resource-policy"]).toBe("keep");
      expect(rb!.subjects).toEqual([
        { kind: "ServiceAccount", name: "glm-controller", namespace: "octogee-local" },
      ]);

      for (const [policyName, policyNs] of [
        ["gateway-namespace-default-deny", gwNs],
        ["gateway-namespace-dns-egress", gwNs],
        ["gateway-namespace-egress", gwNs],
        ["gateway-namespace-agent-store-postgres-egress", gwNs],
        ["gateway-namespace-ingress", gwNs],
      ] as const) {
        const np = findParsed(docs, "NetworkPolicy", policyName, policyNs);
        expect(np, `missing NetworkPolicy ${policyName} in ${policyNs}`).toBeDefined();
        expect(np!.metadata.annotations?.["helm.sh/resource-policy"]).toBe("keep");
      }

      // Gateway pods must never reach the GCE/GKE metadata server on any address or port.
      expect(findParsed(docs, "NetworkPolicy", "gateway-namespace-workload-identity-egress", gwNs)).toBeUndefined();
      const parseIpv4 = (ip: string): number =>
        ip.split(".").reduce((acc, octet) => ((acc << 8) | Number(octet)) >>> 0, 0);
      const cidrContains = (cidr: string, ip: string): boolean => {
        const [base, prefixRaw] = cidr.split("/");
        const prefix = Number(prefixRaw);
        const mask = prefix === 0 ? 0 : (0xffffffff << (32 - prefix)) >>> 0;
        return (parseIpv4(base) & mask) === (parseIpv4(ip) & mask);
      };
      const ipBlockAllows = (block: { cidr?: string; except?: string[] }, ip: string): boolean =>
        typeof block.cidr === "string" &&
        cidrContains(block.cidr, ip) &&
        !(block.except ?? []).some((ex) => cidrContains(ex, ip));
      const gwPolicies = docs.filter((d) => d.kind === "NetworkPolicy" && d.metadata?.namespace === gwNs);
      for (const policy of gwPolicies) {
        for (const rule of (policy.spec?.egress ?? []) as Array<{
          to?: Array<{
            ipBlock?: { cidr?: string; except?: string[] };
            podSelector?: {
              matchLabels?: Record<string, string>;
              matchExpressions?: Array<{ key?: string; operator?: string; values?: string[] }>;
            };
          }>;
        }>) {
          expect(Array.isArray(rule.to) && rule.to.length > 0, `${policy.metadata?.name} must not have allow-all egress`).toBe(true);
          for (const peer of rule.to!) {
            if (peer.ipBlock) {
              expect(ipBlockAllows(peer.ipBlock, "169.254.169.254"), `${policy.metadata?.name} must not reach 169.254.169.254`).toBe(false);
              expect(ipBlockAllows(peer.ipBlock, "169.254.169.252"), `${policy.metadata?.name} must not reach 169.254.169.252`).toBe(false);
            }
            expect(peer.podSelector?.matchLabels?.["k8s-app"]).not.toBe("gke-metadata-server");
            for (const expr of peer.podSelector?.matchExpressions ?? []) {
              if (expr.key === "k8s-app") {
                expect(expr.values ?? []).not.toContain("gke-metadata-server");
              }
            }
          }
        }
      }

      for (const policyName of [
        "octogee-api-from-gateway-namespace-ingress",
        "llm-broker-from-gateway-namespace-ingress",
        "mattermost-from-gateway-namespace-ingress",
        "gitea-from-gateway-namespace-ingress",
        "legacy-gateway-to-gateway-namespace-rsync",
        "control-plane-to-gateway-namespace-egress",
        "glm-controller-to-gateway-namespace-egress",
      ] as const) {
        const np = findParsed(docs, "NetworkPolicy", policyName, "octogee-local");
        expect(np, `missing release-namespace NetworkPolicy ${policyName}`).toBeDefined();
        expect(np!.metadata.annotations?.["helm.sh/resource-policy"]).toBeUndefined();
      }

      // Cross-namespace egress from gateway pods reaches control-plane octogee-api, llm-broker,
      // mattermost (:8065), gitea (:3000/:2222), and scoped agent-store Postgres (:5432),
      // while cloud-sql-proxy stays locked to the control-plane namespace.
      const gwEgress = findParsed(docs, "NetworkPolicy", "gateway-namespace-egress", gwNs);
      expect(gwEgress!.spec.egress).toEqual(
        expect.arrayContaining([
          {
            to: [{ namespaceSelector: { matchLabels: { "kubernetes.io/metadata.name": "octogee-local" } }, podSelector: { matchLabels: { app: "octogee-api" } } }],
            ports: [{ protocol: "TCP", port: 3001 }],
          },
          {
            to: [{ namespaceSelector: { matchLabels: { "kubernetes.io/metadata.name": "octogee-local" } }, podSelector: { matchLabels: { app: "llm-broker" } } }],
            ports: [{ protocol: "TCP", port: 3010 }],
          },
          {
            to: [{ namespaceSelector: { matchLabels: { "kubernetes.io/metadata.name": "octogee-local" } }, podSelector: { matchLabels: { app: "mattermost" } } }],
            ports: [{ protocol: "TCP", port: 8065 }],
          },
          {
            to: [{ namespaceSelector: { matchLabels: { "kubernetes.io/metadata.name": "octogee-local" } }, podSelector: { matchLabels: { "app.kubernetes.io/name": "gitea" } } }],
            ports: [{ protocol: "TCP", port: 3000 }, { protocol: "TCP", port: 2222 }],
          },
        ]),
      );
      for (const rule of (gwEgress!.spec.egress ?? []) as Array<{ to?: Array<{ namespaceSelector?: { matchLabels?: Record<string, string> }; podSelector?: { matchLabels?: Record<string, string>; matchExpressions?: Array<{ values?: string[] }> } }> }>) {
        for (const peer of rule.to ?? []) {
          if (peer.namespaceSelector?.matchLabels?.["kubernetes.io/metadata.name"] === "octogee-local") {
            expect(peer.podSelector, "control-plane egress must never select the whole release namespace").toBeDefined();
            expect(peer.podSelector?.matchLabels?.app).not.toBe("cloud-sql-proxy");
            for (const expr of peer.podSelector?.matchExpressions ?? []) {
              expect(expr.values ?? []).not.toContain("cloud-sql-proxy");
            }
          }
        }
      }

      const agentStoreEgress = findParsed(docs, "NetworkPolicy", "gateway-namespace-agent-store-postgres-egress", gwNs);
      expect(agentStoreEgress!.spec.egress).toEqual([
        { to: [{ ipBlock: { cidr: "10.10.0.0/16" } }], ports: [{ protocol: "TCP", port: 5432 }] },
      ]);

      const ingress = findParsed(docs, "NetworkPolicy", "gateway-namespace-ingress", gwNs);
      expect(ingress).toBeDefined();
      const ingressApps = ingress!.spec.ingress[0].from[0].podSelector.matchExpressions[0].values;
      expect(ingressApps).toEqual(["gateway-router", "mattermost-callback-router", "octogee-api"]);

      const ctrlEgress = findParsed(docs, "NetworkPolicy", "control-plane-to-gateway-namespace-egress", "octogee-local");
      expect(ctrlEgress).toBeDefined();
      expect(ctrlEgress!.spec.podSelector.matchExpressions[0].values).toEqual([
        "gateway-router",
        "mattermost-callback-router",
        "octogee-api",
      ]);

      const tokenReviewBinding = findParsed(docs, "ClusterRoleBinding", "octogee-gateway-tokenreview-octogee-local");
      expect(tokenReviewBinding!.subjects).toEqual([
        { kind: "Group", name: "system:serviceaccounts:octogee-local", apiGroup: "rbac.authorization.k8s.io" },
        { kind: "Group", name: `system:serviceaccounts:${gwNs}`, apiGroup: "rbac.authorization.k8s.io" },
      ]);

      const readDepEnv = (name: string) => {
        const dep = findParsed(docs, "Deployment", name);
        expect(dep, `missing Deployment ${name}`).toBeDefined();
        return Object.fromEntries(
          dep!.spec.template.spec.containers[0].env.map((e: { name: string; value?: string }) => [e.name, e.value]),
        );
      };
      expect(readDepEnv("glm-controller").GATEWAY_NAMESPACE).toBe(gwNs);
      expect(readDepEnv("octogee-api").GATEWAY_NAMESPACE).toBe(gwNs);
      expect(readDepEnv("gateway-router").GATEWAY_NAMESPACE).toBe(gwNs);
      expect(readDepEnv("mattermost-callback-router").GATEWAY_NAMESPACE).toBe(gwNs);
    });

    it.each([
      ["shared", {}],
      ["isolated", { gatewayClass: "isolated", imageProfile: "isolated", sizingTier: "s", rollStrategy: "recreate" }],
    ])("admits a %s gateway pod into the gateway namespace", (_gatewayClass, values) => {
      const namespace = findParsed(
        parseAll(chart.helmTemplate({ namespace: "octogee-local", sets: BASE_ISO_SETS })),
        "Namespace",
        "octogee-local-gateways",
      );
      const sets = {
        gatewayId: "audit",
        "image.repository": "example/gateway",
        "gatewayEdge.image.repository": "example/edge",
        "env.mmSiteUrl": "https://example.test",
        "env.mmInternalUrl": "http://mattermost:8065",
        "gatewayEdge.publicAppOrigins[0]": "https://app-test.example.com",
        ...values,
      };
      const rendered = execFileSync(
        "helm",
        ["template", "audit", "charts/octogee-gateway", ...Object.entries(sets).flatMap(([key, value]) => ["--set", `${key}=${value}`])],
        { cwd: REPO_ROOT, encoding: "utf8" },
      );
      const pod = parseAll(rendered).find((doc) => doc.kind === "Deployment")!.spec.template.spec;

      expect(podSecurityViolations(namespace!.metadata.labels["pod-security.kubernetes.io/enforce"], pod)).toEqual([]);
    });

    it("activates cleanly with a single global.gatewayFleet.isolatedNamespace.enabled=true flip, preserving extraIngressPeerApps and Builder VM rsync ingress", () => {
      const docs = parseAll(
        chart.helmTemplate({
          namespace: "octogee-local",
          sets: {
            "global.gatewayFleet.isolatedNamespace.enabled": "true",
            "gatewayFleet.isolatedNamespace.enabled": "false",
            "gatewayFleet.isolatedNamespace.extraIngressPeerApps[0]": "custom-extension-api",
            "projectRunner.apiServerEgressCidrs[0]": "172.16.0.1/32",
            "networkPolicy.serviceCidr": "10.96.0.0/12",
            "networkPolicy.enforceDefaultDeny": "true",
            "networkPolicy.controlPlaneCidr": "172.16.0.0/28",
            "networkPolicy.privateServicesCidr": "10.10.0.0/16",
            "networkPolicy.agentStorePostgresCidr": "10.10.0.4/32",
            "global.computer.enabled": "true",
            "global.computer.projectId": "example-project",
            "global.computer.serviceAccountEmail": "computer@example.iam.gserviceaccount.com",
            "global.computer.cidr": "10.128.0.0/20",
            "global.computer.kubernetesApiHost": "10.128.0.2",
            "global.computer.vmSpec.machineType": "e2-standard-4",
            "global.computer.bridge.image.tag": "1.0.0",
            "global.computer.bridge.image.digest": "sha256:0000000000000000000000000000000000000000000000000000000000000001",
          },
        }),
      );
      const gwNs = "octogee-local-gateways";
      const ingress = findParsed(docs, "NetworkPolicy", "gateway-namespace-ingress", gwNs);
      expect(ingress!.spec.ingress[0].from[0].podSelector.matchExpressions[0].values).toEqual([
        "gateway-router",
        "mattermost-callback-router",
        "octogee-api",
        "custom-extension-api",
      ]);
      expect(ingress!.spec.ingress).toContainEqual({
        from: [{ ipBlock: { cidr: "10.128.0.0/20" } }],
        ports: [{ protocol: "TCP", port: 30873 }],
      });
      const agentStore = findParsed(docs, "NetworkPolicy", "gateway-namespace-agent-store-postgres-egress", gwNs);
      expect(agentStore!.spec.egress).toEqual([
        { to: [{ ipBlock: { cidr: "10.10.0.4/32" } }], ports: [{ protocol: "TCP", port: 5432 }] },
      ]);

      for (const name of ["glm-controller", "octogee-api", "gateway-router", "mattermost-callback-router"]) {
        const dep = findParsed(docs, "Deployment", name);
        const env = Object.fromEntries(
          dep!.spec.template.spec.containers[0].env.map((e: { name: string; value?: string }) => [e.name, e.value]),
        );
        expect(env.GATEWAY_NAMESPACE, `${name} should receive GATEWAY_NAMESPACE`).toBe(gwNs);
      }

      const tokenReviewBinding = findParsed(docs, "ClusterRoleBinding", "octogee-gateway-tokenreview-octogee-local");
      expect(tokenReviewBinding!.subjects).toHaveLength(2);
      expect(tokenReviewBinding!.subjects).toContainEqual({
        kind: "Group",
        name: `system:serviceaccounts:${gwNs}`,
        apiGroup: "rbac.authorization.k8s.io",
      });
    });

    it("keeps single-namespace tokenreview RBAC when isolatedNamespace is off", () => {
      const docs = parseAll(chart.helmTemplate({ namespace: "octogee-local" }));
      const tokenReviewBinding = findParsed(docs, "ClusterRoleBinding", "octogee-gateway-tokenreview-octogee-local");
      expect(tokenReviewBinding!.subjects).toEqual([
        { kind: "Group", name: "system:serviceaccounts:octogee-local", apiGroup: "rbac.authorization.k8s.io" },
      ]);
    });

    it("fails render when gatewayFleet.isolatedNamespace is enabled without aligning every control-plane workload GATEWAY_NAMESPACE", () => {
      const unalignedSets = Object.fromEntries(
        Object.entries(BASE_ISO_SETS).filter(([key]) => key !== "global.gatewayNamespace"),
      );
      expect(() =>
        chart.helmTemplate({
          namespace: "octogee-local",
          sets: unalignedSets,
        }),
      ).toThrow(/glm-controller receives GATEWAY_NAMESPACE/);

      // Aligning only glm-controller must still fail closed because gateway-router and octogee-api would omit GATEWAY_NAMESPACE.
      expect(() =>
        chart.helmTemplate({
          namespace: "octogee-local",
          sets: {
            ...unalignedSets,
            "glm-controller.gatewayNamespace": "octogee-local-gateways",
          },
        }),
      ).toThrow(/gateway-router receives GATEWAY_NAMESPACE/);

      // Aligning glm-controller + gateway-router without octogee-api must also fail closed.
      expect(() =>
        chart.helmTemplate({
          namespace: "octogee-local",
          sets: {
            ...unalignedSets,
            "glm-controller.gatewayNamespace": "octogee-local-gateways",
            "gateway-edge.router.gatewayNamespace": "octogee-local-gateways",
          },
        }),
      ).toThrow(/octogee-api receives GATEWAY_NAMESPACE/);

      // Aligning all subchart overrides explicitly succeeds.
      const explicitDocs = parseAll(
        chart.helmTemplate({
          namespace: "octogee-local",
          sets: {
            ...unalignedSets,
            "glm-controller.gatewayNamespace": "octogee-local-gateways",
            "gateway-edge.router.gatewayNamespace": "octogee-local-gateways",
            "octogee-api.gatewayNamespace": "octogee-local-gateways",
          },
        }),
      );
      for (const name of ["glm-controller", "octogee-api", "gateway-router", "mattermost-callback-router"]) {
        const dep = findParsed(explicitDocs, "Deployment", name);
        const env = Object.fromEntries(
          dep!.spec.template.spec.containers[0].env.map((e: { name: string; value?: string }) => [e.name, e.value]),
        );
        expect(env.GATEWAY_NAMESPACE, `${name} should receive GATEWAY_NAMESPACE`).toBe("octogee-local-gateways");
      }
    });

    it("renders gateway-namespace-agent-store-postgres-egress when enforceDefaultDeny=false and privateServicesCidr is set, and keeps llm-broker ingress aligned with llm-broker-ingress", () => {
      const docs = parseAll(
        chart.helmTemplate({
          namespace: "octogee-local",
          sets: {
            "global.gatewayFleet.isolatedNamespace.enabled": "true",
            "projectRunner.apiServerEgressCidrs[0]": "172.16.0.1/32",
            "networkPolicy.serviceCidr": "10.96.0.0/12",
            "networkPolicy.enforceDefaultDeny": "false",
            "networkPolicy.privateServicesCidr": "10.10.0.0/16",
          },
        }),
      );
      const gwNs = "octogee-local-gateways";
      expect(findParsed(docs, "NetworkPolicy", "gateway-namespace-default-deny", gwNs)).toBeDefined();
      const agentStoreEgress = findParsed(
        docs,
        "NetworkPolicy",
        "gateway-namespace-agent-store-postgres-egress",
        gwNs,
      );
      expect(agentStoreEgress).toBeDefined();
      expect(agentStoreEgress!.spec.egress).toEqual([
        { to: [{ ipBlock: { cidr: "10.10.0.0/16" } }], ports: [{ protocol: "TCP", port: 5432 }] },
      ]);
      // llm-broker-ingress is rendered unconditionally by llm-broker.yaml when llmBroker.enabled=true,
      // so llm-broker-from-gateway-namespace-ingress must also render to avoid blocking isolated gateways.
      expect(findParsed(docs, "NetworkPolicy", "llm-broker-ingress")).toBeDefined();
      expect(findParsed(docs, "NetworkPolicy", "llm-broker-from-gateway-namespace-ingress", "octogee-local")).toBeDefined();
      // octogee-api only has an Ingress NetworkPolicy under enforceDefaultDeny=true.
      expect(findParsed(docs, "NetworkPolicy", "octogee-api-from-gateway-namespace-ingress", "octogee-local")).toBeUndefined();
    });

    it("fails with required-value error when projectRunner is omitted or apiServerEgressCidrs is empty under isolatedNamespace", () => {
      const noProjectRunnerSets = Object.fromEntries(
        Object.entries(BASE_ISO_SETS).filter(([key]) => !key.startsWith("projectRunner.")),
      );
      expect(() =>
        chart.helmTemplate({
          namespace: "octogee-local",
          extraValues: "projectRunner: null\n",
          sets: noProjectRunnerSets,
        }),
      ).toThrow(/projectRunner\.apiServerEgressCidrs is required/);

      expect(() =>
        chart.helmTemplate({
          namespace: "octogee-local",
          extraValues: "projectRunner:\n  apiServerEgressCidrs: []\n",
          sets: noProjectRunnerSets,
        }),
      ).toThrow(/projectRunner\.apiServerEgressCidrs must contain at least one \/32 CIDR/);
    });

    it("supports generic extraIngressPeerApps without hardcoding closed-product names", () => {
      const docs = parseAll(
        chart.helmTemplate({
          namespace: "octogee-local",
          sets: {
            ...BASE_ISO_SETS,
            "gatewayFleet.isolatedNamespace.extraIngressPeerApps[0]": "custom-extension-api",
          },
        }),
      );
      const ingress = findParsed(docs, "NetworkPolicy", "gateway-namespace-ingress", "octogee-local-gateways");
      const ctrlEgress = findParsed(docs, "NetworkPolicy", "control-plane-to-gateway-namespace-egress", "octogee-local");

      expect(ingress!.spec.ingress[0].from[0].podSelector.matchExpressions[0].values).toEqual([
        "gateway-router",
        "mattermost-callback-router",
        "octogee-api",
        "custom-extension-api",
      ]);
      expect(ctrlEgress!.spec.podSelector.matchExpressions[0].values).toEqual([
        "gateway-router",
        "mattermost-callback-router",
        "octogee-api",
        "custom-extension-api",
      ]);
    });

    it("rejects mismatched or same-namespace isolatedNamespace.name values", () => {
      expect(() =>
        chart.helmTemplate({
          namespace: "octogee-local",
          sets: {
            ...BASE_ISO_SETS,
            "gatewayFleet.isolatedNamespace.name": "octogee-local",
          },
        }),
      ).toThrow(/must be distinct/);

      expect(() =>
        chart.helmTemplate({
          namespace: "octogee-local",
          sets: {
            ...BASE_ISO_SETS,
            "gatewayFleet.isolatedNamespace.name": "wrong-namespace",
          },
        }),
      ).toThrow(/must match "octogee-local-gateways"/);
    });

    it("injects GATEWAY_NAMESPACE into glm-controller from explicit or global namespace settings", () => {
      const readEnv = (sets: Record<string, string>) => {
        const docs = parseAll(chart.helmTemplate({ namespace: "octogee-local", sets }));
        const dep = findParsed(docs, "Deployment", "glm-controller");
        return Object.fromEntries(
          dep!.spec.template.spec.containers[0].env.map((e: { name: string; value?: string }) => [e.name, e.value]),
        );
      };

      expect(readEnv({}).GATEWAY_NAMESPACE).toBeUndefined();
      expect(readEnv({ "glm-controller.gatewayNamespace": "octogee-local-gateways" }).GATEWAY_NAMESPACE).toBe(
        "octogee-local-gateways",
      );
      expect(readEnv({ "global.gatewayNamespace": "octogee-local-gateways" }).GATEWAY_NAMESPACE).toBe(
        "octogee-local-gateways",
      );
      expect(
        readEnv({
          "global.gatewayFleet.isolatedNamespace.enabled": "true",
          "projectRunner.apiServerEgressCidrs[0]": "172.16.0.1/32",
          "networkPolicy.serviceCidr": "10.96.0.0/12",
        }).GATEWAY_NAMESPACE,
      ).toBe("octogee-local-gateways");
    });
  });

  describe("native cloud-sql-proxy sidecar", () => {
    it.each(["octogee-api", "glm-controller"])(
      "renders optional native sidecar initContainer on %s with restricted PSA and loopback flags",
      (workload) => {
        const offDocs = parseAll(chart.helmTemplate());
        const offDep = findParsed(offDocs, "Deployment", workload);
        expect(offDep!.spec.template.spec.initContainers).toBeUndefined();

        const onDocs = parseAll(
          chart.helmTemplate({
            sets: {
              [`${workload}.cloudSqlProxySidecar.enabled`]: "true",
              [`${workload}.cloudSqlProxySidecar.connectionName`]: "example:us-central1:platform-db",
            },
          }),
        );
        const onDep = findParsed(onDocs, "Deployment", workload);
        const initContainers = onDep!.spec.template.spec.initContainers;
        expect(initContainers).toHaveLength(1);
        const sidecar = initContainers[0];
        expect(sidecar.name).toBe("cloud-sql-proxy");
        expect(sidecar.restartPolicy).toBe("Always");
        expect(sidecar.args).toEqual(
          expect.arrayContaining([
            "--structured-logs",
            "--address=127.0.0.1",
            "--port=5432",
            "--health-check",
            "--http-address=0.0.0.0",
            "--http-port=9090",
            "--max-sigterm-delay=25s",
            "--private-ip",
            "--auto-iam-authn",
            "example:us-central1:platform-db",
          ]),
        );
        expect(sidecar.ports).toEqual(
          expect.arrayContaining([{ name: "sql-health", containerPort: 9090 }]),
        );
        expect(sidecar.startupProbe?.httpGet).toEqual({ path: "/startup", port: "sql-health" });
        expect(sidecar.startupProbe.httpGet.host).toBeUndefined();
        expect(sidecar.readinessProbe?.httpGet).toEqual({ path: "/readiness", port: "sql-health" });
        expect(sidecar.readinessProbe.httpGet.host).toBeUndefined();
        expect(sidecar.livenessProbe?.httpGet).toEqual({ path: "/liveness", port: "sql-health" });
        expect(sidecar.livenessProbe.httpGet.host).toBeUndefined();
        expect(sidecar.securityContext).toMatchObject({
          runAsNonRoot: true,
          runAsUser: 65532,
          runAsGroup: 65532,
          allowPrivilegeEscalation: false,
          readOnlyRootFilesystem: true,
          capabilities: { drop: ["ALL"] },
        });
      },
    );
  });

  describe("HA cloud-sql-proxy subchart", () => {
    it("renders HA topologySpreadConstraints, podAntiAffinity, PDB, restricted PSA, and optional auto-iam-authn", () => {
      const docs = parseAll(
        chart.helmTemplate({
          sets: {
            "cloud-sql-proxy.enabled": "true",
            "cloud-sql-proxy.connectionName": "example:us-central1:shared-db",
            "cloud-sql-proxy.replicas": "2",
            "cloud-sql-proxy.autoIamAuthn": "true",
          },
        }),
      );

      const dep = findParsed(docs, "Deployment", "cloud-sql-proxy");
      expect(dep).toBeDefined();
      expect(dep!.spec.replicas).toBe(2);
      const podSpec = dep!.spec.template.spec;
      expect(podSpec.automountServiceAccountToken).toBe(false);
      expect(podSpec.topologySpreadConstraints).toHaveLength(1);
      expect(podSpec.affinity?.podAntiAffinity?.preferredDuringSchedulingIgnoredDuringExecution).toHaveLength(2);
      expect(podSpec.securityContext).toMatchObject({
        runAsNonRoot: true,
        runAsUser: 65532,
        runAsGroup: 65532,
        seccompProfile: { type: "RuntimeDefault" },
      });
      const container = podSpec.containers[0];
      expect(container.args).toEqual(
        expect.arrayContaining([
          "--max-sigterm-delay=25s",
          "--private-ip",
          "--auto-iam-authn",
          "example:us-central1:shared-db",
        ]),
      );
      expect(container.securityContext).toMatchObject({
        runAsNonRoot: true,
        runAsUser: 65532,
        runAsGroup: 65532,
        allowPrivilegeEscalation: false,
        readOnlyRootFilesystem: true,
        capabilities: { drop: ["ALL"] },
      });

      const pdb = findParsed(docs, "PodDisruptionBudget", "cloud-sql-proxy");
      expect(pdb).toBeDefined();
      expect(pdb!.spec.minAvailable).toBe(1);
      expect(pdb!.spec.unhealthyPodEvictionPolicy).toBe("AlwaysAllow");
    });

    it("omits HA scheduling constraints and PDB when replicas=1", () => {
      const docs = parseAll(
        chart.helmTemplate({
          sets: {
            "cloud-sql-proxy.enabled": "true",
            "cloud-sql-proxy.connectionName": "example:us-central1:shared-db",
            "cloud-sql-proxy.replicas": "1",
          },
        }),
      );
      const dep = findParsed(docs, "Deployment", "cloud-sql-proxy");
      expect(dep!.spec.replicas).toBe(1);
      expect(dep!.spec.template.spec.topologySpreadConstraints).toBeUndefined();
      expect(dep!.spec.template.spec.affinity).toBeUndefined();
      expect(findParsed(docs, "PodDisruptionBudget", "cloud-sql-proxy")).toBeUndefined();
    });

    it("preserves explicit zero values for replicas and minAvailable", () => {
      const zeroReplicasDocs = parseAll(
        chart.helmTemplate({
          sets: {
            "cloud-sql-proxy.enabled": "true",
            "cloud-sql-proxy.connectionName": "example:us-central1:shared-db",
            "cloud-sql-proxy.replicas": "0",
          },
        }),
      );
      const zeroDep = findParsed(zeroReplicasDocs, "Deployment", "cloud-sql-proxy");
      expect(zeroDep!.spec.replicas).toBe(0);
      expect(zeroDep!.spec.template.spec.topologySpreadConstraints).toBeUndefined();
      expect(findParsed(zeroReplicasDocs, "PodDisruptionBudget", "cloud-sql-proxy")).toBeUndefined();

      const zeroPdbDocs = parseAll(
        chart.helmTemplate({
          sets: {
            "cloud-sql-proxy.enabled": "true",
            "cloud-sql-proxy.connectionName": "example:us-central1:shared-db",
            "cloud-sql-proxy.replicas": "2",
            "cloud-sql-proxy.minAvailable": "0",
          },
        }),
      );
      const zeroPdb = findParsed(zeroPdbDocs, "PodDisruptionBudget", "cloud-sql-proxy");
      expect(zeroPdb).toBeDefined();
      expect(zeroPdb!.spec.minAvailable).toBe(0);
    });

    it("preserves default flags when usePrivateIp or autoIamAuthn are explicitly null", () => {
      const docs = parseAll(
        chart.helmTemplate({
          extraValues: [
            "octogee-api:",
            "  cloudSqlProxySidecar:",
            "    enabled: true",
            "    connectionName: example:us-central1:platform-db",
            "    usePrivateIp: null",
            "    autoIamAuthn: null",
            "cloud-sql-proxy:",
            "  enabled: true",
            "  connectionName: example:us-central1:shared-db",
            "  usePrivateIp: null",
            "  autoIamAuthn: null",
          ].join("\n"),
        }),
      );
      const apiSidecar = findParsed(docs, "Deployment", "octogee-api")!.spec.template.spec.initContainers[0];
      expect(apiSidecar.args).toEqual(expect.arrayContaining(["--private-ip", "--auto-iam-authn"]));

      const proxyContainer = findParsed(docs, "Deployment", "cloud-sql-proxy")!.spec.template.spec.containers[0];
      expect(proxyContainer.args).toContain("--private-ip");
      expect(proxyContainer.args).not.toContain("--auto-iam-authn");
    });

    it("fails render when PodDisruptionBudget minAvailable >= replicas", () => {
      expect(() =>
        chart.helmTemplate({
          sets: {
            "cloud-sql-proxy.enabled": "true",
            "cloud-sql-proxy.connectionName": "example:us-central1:shared-db",
            "cloud-sql-proxy.replicas": "2",
            "cloud-sql-proxy.minAvailable": "2",
          },
        }),
      ).toThrow(/minAvailable \(2\) must be less than cloud-sql-proxy\.replicas \(2\)/);
    });
  });

  describe("octogee-api OIDC revocation env passthroughs", () => {
    it("preserves YAML boolean false for oidc.checkRevoked and integer 0 for oidc.revocationCacheTtlMs", () => {
      const docs = parseAll(
        chart.helmTemplate({
          extraValues: [
            "octogee-api:",
            "  oidc:",
            "    revocationProvider: http",
            "    revocationUrl: https://revocation.example.test/check",
            "    checkRevoked: false",
            "    revocationCacheTtlMs: 0",
          ].join("\n"),
        }),
      );
      const dep = findParsed(docs, "Deployment", "octogee-api");
      expect(dep).toBeDefined();
      const env = Object.fromEntries(
        dep!.spec.template.spec.containers[0].env.map((e: { name: string; value?: string }) => [e.name, e.value]),
      );
      expect(env.USER_OIDC_REVOCATION_PROVIDER).toBe("http");
      expect(env.USER_OIDC_REVOCATION_URL).toBe("https://revocation.example.test/check");
      expect(env.USER_OIDC_CHECK_REVOKED).toBe("false");
      expect(env.USER_OIDC_REVOCATION_CACHE_TTL_MS).toBe("0");

      const largeTtlDocs = parseAll(
        chart.helmTemplate({
          extraValues: [
            "octogee-api:",
            "  oidc:",
            "    revocationCacheTtlMs: 3600000",
          ].join("\n"),
        }),
      );
      const largeTtlDep = findParsed(largeTtlDocs, "Deployment", "octogee-api");
      const largeTtlEnv = Object.fromEntries(
        largeTtlDep!.spec.template.spec.containers[0].env.map((e: { name: string; value?: string }) => [e.name, e.value]),
      );
      expect(largeTtlEnv.USER_OIDC_REVOCATION_CACHE_TTL_MS).toBe("3600000");
    });
  });
});
