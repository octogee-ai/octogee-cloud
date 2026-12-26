import { describe, expect, it } from "vitest";
import { parse, parseAllDocuments } from "yaml";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

type Doc = Record<string, any>;

const chart = useUmbrellaChart("octogee-ha-drain-monitoring-");
const DIGEST = `sha256:${"e".repeat(64)}`;

const VMS_ENABLED: Record<string, string> = {
  "global.computer.enabled": "true",
  "global.computer.cidr": "10.8.0.0/16",
  "global.computer.projectId": "example",
  "global.computer.serviceAccountEmail": "vm@example.iam.gserviceaccount.com",
  "global.computer.kubernetesApiHost": "10.0.0.1",
  "global.computer.vmSpec.machineType": "n2-standard-2",
  "global.computer.bridge.image.tag": "aaaaaaa",
  "global.computer.bridge.image.digest": DIGEST,
};

function parseAll(rendered: string): Doc[] {
  return parseAllDocuments(rendered)
    .map((doc) => doc.toJSON() as Doc | null)
    .filter((doc): doc is Doc => doc !== null);
}

describe("HA resilience, graceful drain windows, and enforceDefaultDeny NetworkPolicy readiness", () => {
  it("configures zone topologySpreadConstraints and graceful termination windows across HA platform workloads", () => {
    const out = chart.helmTemplate({ sets: VMS_ENABLED });
    const expected: Array<{ name: string; appLabel: string; minGraceSec: number }> = [
      { name: "octogee-api", appLabel: "octogee-api", minGraceSec: 45 },
      { name: "gateway-router", appLabel: "gateway-router", minGraceSec: 45 },
      { name: "llm-broker", appLabel: "llm-broker", minGraceSec: 60 },
      { name: "octogee-vm-bridge", appLabel: "octogee-vm-bridge", minGraceSec: 45 },
      { name: "glm-controller", appLabel: "glm-controller", minGraceSec: 30 },
    ];

    for (const item of expected) {
      const raw = findDoc(out, "Deployment", item.name);
      expect(raw, `Deployment/${item.name} must render`).not.toBeNull();
      const dep = parse(raw!) as Doc;
      const podSpec = dep.spec.template.spec;
      expect(podSpec.topologySpreadConstraints, `topologySpreadConstraints on ${item.name}`).toEqual([
        {
          maxSkew: 1,
          topologyKey: "topology.kubernetes.io/zone",
          whenUnsatisfiable: "ScheduleAnyway",
          labelSelector: {
            matchLabels: { app: item.appLabel },
          },
        },
      ]);
      expect(podSpec.terminationGracePeriodSeconds, `terminationGracePeriodSeconds on ${item.name}`)
        .toBeGreaterThanOrEqual(item.minGraceSec);
    }

    const vmBridge = parse(findDoc(out, "Deployment", "octogee-vm-bridge")!) as Doc;
    expect(vmBridge.spec.strategy).toEqual({
      type: "RollingUpdate",
      rollingUpdate: { maxSurge: 1, maxUnavailable: 0 },
    });
    expect(vmBridge.spec.template.spec.containers[0].lifecycle.preStop).toBeDefined();
  });

  it("renders PDBs for multi-replica llm-broker, octogee-vm-bridge, and glm-controller while omitting them at single replica", () => {
    const multiOut = chart.helmTemplate({ sets: { ...VMS_ENABLED, "llmBroker.replicas": "2" } });
    for (const name of ["llm-broker", "octogee-vm-bridge", "glm-controller", "gateway-router"]) {
      const raw = findDoc(multiOut, "PodDisruptionBudget", name);
      expect(raw, `PodDisruptionBudget/${name} should render when replicas > 1`).not.toBeNull();
      const pdb = parse(raw!) as Doc;
      expect(pdb.spec.minAvailable).toBe(1);
      expect(pdb.spec.selector.matchLabels).toEqual({ app: name });
    }

    const singleOut = chart.helmTemplate({
      sets: {
        ...VMS_ENABLED,
        "llmBroker.replicas": "1",
        "vmBridge.replicas": "1",
        "glm-controller.replicaCount": "1",
      },
    });
    for (const name of ["llm-broker", "octogee-vm-bridge", "glm-controller"]) {
      expect(findDoc(singleOut, "PodDisruptionBudget", name), `PDB/${name} should omit at 1 replica`).toBeNull();
    }
  });

  it("omits HPAs by default and renders autoscaling/v2 HPAs (omitting Deployment spec.replicas) when enabled", () => {
    const defaultOut = chart.helmTemplate({ sets: VMS_ENABLED });
    for (const name of ["octogee-api", "gateway-router", "llm-broker", "octogee-vm-bridge"]) {
      expect(findDoc(defaultOut, "HorizontalPodAutoscaler", name)).toBeNull();
    }

    const hpaOut = chart.helmTemplate({
      sets: {
        ...VMS_ENABLED,
        "octogee-api.autoscaling.enabled": "true",
        "octogee-api.autoscaling.minReplicas": "2",
        "octogee-api.autoscaling.maxReplicas": "10",
        "gateway-edge.router.autoscaling.enabled": "true",
        "gateway-edge.router.autoscaling.minReplicas": "2",
        "gateway-edge.router.autoscaling.maxReplicas": "8",
        "llmBroker.autoscaling.enabled": "true",
        "llmBroker.autoscaling.minReplicas": "2",
        "llmBroker.autoscaling.maxReplicas": "12",
        "vmBridge.autoscaling.enabled": "true",
        "vmBridge.autoscaling.minReplicas": "2",
        "vmBridge.autoscaling.maxReplicas": "6",
      },
    });

    const cases = [
      { name: "octogee-api", min: 2, max: 10 },
      { name: "gateway-router", min: 2, max: 8 },
      { name: "llm-broker", min: 2, max: 12 },
      { name: "octogee-vm-bridge", min: 2, max: 6 },
    ];
    for (const tc of cases) {
      const hpaRaw = findDoc(hpaOut, "HorizontalPodAutoscaler", tc.name);
      expect(hpaRaw, `HPA/${tc.name} should render when enabled`).not.toBeNull();
      const hpa = parse(hpaRaw!) as Doc;
      expect(hpa.apiVersion).toBe("autoscaling/v2");
      expect(hpa.spec.scaleTargetRef).toEqual({
        apiVersion: "apps/v1",
        kind: "Deployment",
        name: tc.name,
      });
      expect(hpa.spec.minReplicas).toBe(tc.min);
      expect(hpa.spec.maxReplicas).toBe(tc.max);
      expect(hpa.spec.metrics).toEqual(
        expect.arrayContaining([
          expect.objectContaining({
            type: "Resource",
            resource: expect.objectContaining({ name: "cpu" }),
          }),
        ]),
      );

      // Deployment omits static spec.replicas when HPA manages scaling.
      const dep = parse(findDoc(hpaOut, "Deployment", tc.name)!) as Doc;
      expect(dep.spec.replicas).toBeUndefined();

      // PDB still renders because HPA minReplicas > 1.
      expect(findDoc(hpaOut, "PodDisruptionBudget", tc.name)).not.toBeNull();
    }
  });

  it("allows GMP scraping and octogee-api control calls on llm-broker-ingress, and supports enforceDefaultDeny with Service CIDR and CGNAT", () => {
    const out = chart.helmTemplate({
      sets: {
        ...VMS_ENABLED,
        "networkPolicy.enforceDefaultDeny": "true",
        "networkPolicy.controlPlaneCidr": "172.16.0.0/28",
        "networkPolicy.privateServicesCidr": "10.10.0.0/16",
        "networkPolicy.serviceCidr": "34.118.224.0/20",
      },
    });
    const docs = parseAll(out);
    const np = (name: string) => docs.find((d) => d.kind === "NetworkPolicy" && d.metadata?.name === name);

    // llm-broker-ingress allows GMP collectors and octogee-api on TCP/3010.
    const llmIngress = np("llm-broker-ingress");
    expect(llmIngress).toBeDefined();
    expect(llmIngress!.spec.ingress).toEqual(
      expect.arrayContaining([
        {
          from: [{ namespaceSelector: { matchLabels: { "kubernetes.io/metadata.name": "gke-gmp-system" } } }],
          ports: [{ protocol: "TCP", port: 3010 }],
        },
        {
          from: [{ podSelector: { matchLabels: { app: "octogee-api" } } }],
          ports: [{ protocol: "TCP", port: 3010 }],
        },
      ]),
    );

    // octogee-api-ingress and glm-controller-ingress admit GMP scraping under default deny.
    const apiIngress = np("octogee-api-ingress");
    expect(apiIngress!.spec.ingress).toEqual(
      expect.arrayContaining([
        {
          from: [{ namespaceSelector: { matchLabels: { "kubernetes.io/metadata.name": "gke-gmp-system" } } }],
          ports: [{ protocol: "TCP", port: 3001 }],
        },
      ]),
    );
    const glmIngress = np("glm-controller-ingress");
    expect(glmIngress!.spec.ingress).toEqual(
      expect.arrayContaining([
        {
          from: [{ namespaceSelector: { matchLabels: { "kubernetes.io/metadata.name": "gke-gmp-system" } } }],
          ports: [{ protocol: "TCP", port: 8080 }],
        },
      ]),
    );

    // octogee-api-egress reaches llm-broker:3010 and octogee-gateway:3001.
    const apiEgress = np("octogee-api-egress");
    expect(apiEgress!.spec.egress).toEqual(
      expect.arrayContaining([
        {
          to: [{ podSelector: { matchLabels: { app: "llm-broker" } } }],
          ports: [{ protocol: "TCP", port: 3010 }],
        },
        {
          to: [{ podSelector: { matchLabels: { app: "octogee-gateway" } } }],
          ports: [{ protocol: "TCP", port: 3001 }],
        },
      ]),
    );

    // platform-control-plane-egress includes llm-broker and allows GKE Service CIDR on 443.
    const cpEgress = np("platform-control-plane-egress");
    expect(cpEgress!.spec.podSelector.matchExpressions[0].values).toContain("llm-broker");
    expect(cpEgress!.spec.egress).toEqual(
      expect.arrayContaining([
        { to: [{ ipBlock: { cidr: "172.16.0.0/28" } }], ports: [{ protocol: "TCP", port: 443 }] },
        { to: [{ ipBlock: { cidr: "34.118.224.0/20" } }], ports: [{ protocol: "TCP", port: 443 }] },
      ]),
    );

    // platform-private-services-egress allows CGNAT 100.64.0.0/10 for GKE/Cloud SQL private peering.
    const privEgress = np("platform-private-services-egress");
    expect(privEgress!.spec.egress).toEqual(
      expect.arrayContaining([
        {
          to: [{ ipBlock: { cidr: "100.64.0.0/10" } }],
          ports: [
            { protocol: "TCP", port: 443 },
            { protocol: "TCP", port: 3307 },
            { protocol: "TCP", port: 5432 },
          ],
        },
      ]),
    );

    // platform-workload-identity-egress allows kube-system gke-metadata-server alongside link-local metadata CIDRs.
    const wiEgress = np("platform-workload-identity-egress");
    expect(wiEgress!.spec.egress).toEqual(
      expect.arrayContaining([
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
});
