import { parseAllDocuments, parseDocument } from "yaml";
import { describe, expect, it } from "vitest";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

type Doc = Record<string, any>;

const chart = useUmbrellaChart("octogee-security-hardening-");
const DIGEST = `sha256:${"e".repeat(64)}`;

const VMS_ENABLED = {
  "global.computer.enabled": "true",
  "global.computer.cidr": "10.8.0.0/16",
  "global.computer.projectId": "example",
  "global.computer.serviceAccountEmail": "vm@example.iam.gserviceaccount.com",
  "global.computer.kubernetesApiHost": "10.0.0.1",
  "global.computer.vmSpec.machineType": "n2-standard-2",
  "global.computer.bridge.image.tag": "aaaaaaa",
  "global.computer.bridge.image.digest": DIGEST,
};

const EDGE_INGRESS_ENABLED = {
  "edgeIngress.enabled": "true",
  "edgeIngress.hosts.api": "api.example.com",
  "edgeIngress.hosts.git": "git.example.com",
  "edgeIngress.hosts.mattermost": "chat.example.com",
  "edgeIngress.hosts.preview": "preview.example.com",
};

function parseAll(rendered: string): Doc[] {
  return parseAllDocuments(rendered)
    .map((doc) => doc.toJSON() as Doc | null)
    .filter((doc): doc is Doc => doc !== null);
}

function findParsed(docs: Doc[], kind: string, name: string): Doc | undefined {
  return docs.find((doc) => doc.kind === kind && doc.metadata?.name === name);
}

function envMap(container: Doc): Record<string, string | undefined> {
  return Object.fromEntries(
    (container.env ?? []).map((entry: { name: string; value?: string }) => [entry.name, entry.value]),
  );
}

describe("umbrella chart security hardening", () => {
  it("binds the GCE VM service account to a least-privilege tokenreviews-only ClusterRole instead of system:auth-delegator", () => {
    const docs = parseAll(chart.helmTemplate({ sets: VMS_ENABLED }));
    const vmBindings = docs.filter(
      (doc) =>
        doc.kind === "ClusterRoleBinding" &&
        (doc.subjects ?? []).some((subject: Doc) => subject.name === "vm@example.iam.gserviceaccount.com"),
    );
    expect(vmBindings).toHaveLength(1);
    const binding = vmBindings[0]!;
    expect(binding.metadata.name).toBe("octogee-computer-tokenreview-octogee-local");
    expect(binding.roleRef).toEqual({
      apiGroup: "rbac.authorization.k8s.io",
      kind: "ClusterRole",
      name: "octogee-computer-tokenreviewer-octogee-local",
    });
    expect(binding.roleRef.name).not.toBe("system:auth-delegator");

    const role = findParsed(docs, "ClusterRole", "octogee-computer-tokenreviewer-octogee-local");
    expect(role).toBeDefined();
    expect(role!.rules).toEqual([
      {
        apiGroups: ["authentication.k8s.io"],
        resources: ["tokenreviews"],
        verbs: ["create"],
      },
    ]);
  });

  it("routes unmatched edge Ingress traffic to a zero-privilege 404 backend with a native command and gated NetworkPolicy", () => {
    const traefikDocs = parseAll(chart.helmTemplate({ sets: EDGE_INGRESS_ENABLED }));
    const ingress = findParsed(traefikDocs, "Ingress", "octogee-edge-ingress");
    expect(ingress).toBeDefined();
    expect(ingress!.spec.defaultBackend.service.name).toBe("octogee-edge-default-backend");
    expect(ingress!.spec.defaultBackend.service.name).not.toBe("octogee-api");

    const svc = findParsed(traefikDocs, "Service", "octogee-edge-default-backend");
    expect(svc).toBeDefined();

    const dep = findParsed(traefikDocs, "Deployment", "octogee-edge-default-backend");
    expect(dep).toBeDefined();
    const podSpec = dep!.spec.template.spec;
    expect(podSpec.automountServiceAccountToken).toBe(false);
    expect(podSpec.securityContext).toMatchObject({
      runAsNonRoot: true,
      seccompProfile: { type: "RuntimeDefault" },
    });
    const container = podSpec.containers[0];
    expect(container.securityContext).toMatchObject({
      allowPrivilegeEscalation: false,
      readOnlyRootFilesystem: true,
      capabilities: { drop: ["ALL"] },
    });
    expect(container.command).toEqual(["/usr/local/bin/octogee-fleet-controller", "edge-default-backend"]);

    expect(findParsed(traefikDocs, "NetworkPolicy", "octogee-edge-default-backend")).toBeUndefined();

    const gceDenyDocs = parseAll(
      chart.helmTemplate({
        sets: {
          ...EDGE_INGRESS_ENABLED,
          "global.ingressClassName": "gce",
          "networkPolicy.enforceDefaultDeny": "true",
          "networkPolicy.controlPlaneCidr": "172.16.0.0/28",
          "networkPolicy.privateServicesCidr": "10.10.0.0/16",
        },
      }),
    );
    const gcePolicy = findParsed(gceDenyDocs, "NetworkPolicy", "octogee-edge-default-backend");
    expect(gcePolicy).toBeDefined();
    expect(gcePolicy!.spec.policyTypes).toEqual(["Ingress", "Egress"]);
    expect(gcePolicy!.spec.egress).toEqual([]);
    expect(gcePolicy!.spec.ingress[0].from).toEqual([
      { ipBlock: { cidr: "35.191.0.0/16" } },
      { ipBlock: { cidr: "130.211.0.0/22" } },
    ]);

    const traefikDenyDocs = parseAll(
      chart.helmTemplate({
        sets: {
          ...EDGE_INGRESS_ENABLED,
          "global.ingressClassName": "traefik",
          "networkPolicy.enforceDefaultDeny": "true",
          "networkPolicy.controlPlaneCidr": "172.16.0.0/28",
          "networkPolicy.privateServicesCidr": "10.10.0.0/16",
        },
      }),
    );
    const traefikPolicy = findParsed(traefikDenyDocs, "NetworkPolicy", "octogee-edge-default-backend");
    expect(traefikPolicy).toBeDefined();
    expect(traefikPolicy!.spec.policyTypes).toEqual(["Egress"]);
    expect(traefikPolicy!.spec.egress).toEqual([]);
  });

  it("restricts gateway-egress DNS to kube-system kube-dns, removes peer :3003, and excludes link-local, CGNAT, and serviceCidr on :443", () => {
    const rendered = chart.helmTemplate({
      sets: {
        ...VMS_ENABLED,
        "gatewayFleet.networkPolicy.enabled": "true",
        "projectRunner.apiServerEgressCidrs[0]": "172.16.0.1/32",
        "networkPolicy.serviceCidr": "10.96.0.0/12",
      },
    });
    const npRaw = findDoc(rendered, "NetworkPolicy", "gateway-egress");
    expect(npRaw).toBeTruthy();
    const np = parseDocument(npRaw!).toJSON() as Doc;
    const egress: Doc[] = np.spec.egress;

    const dnsRules = egress.filter((rule) => (rule.ports ?? []).some((p: Doc) => p.port === 53));
    expect(dnsRules.length).toBeGreaterThanOrEqual(2);
    for (const rule of dnsRules) {
      for (const peer of rule.to ?? []) {
        if (peer.namespaceSelector) {
          expect(peer.namespaceSelector).toEqual({
            matchLabels: { "kubernetes.io/metadata.name": "kube-system" },
          });
          expect(peer.podSelector).toEqual({
            matchLabels: { "k8s-app": "kube-dns" },
          });
        }
      }
    }

    const peerGateway3003 = egress.filter(
      (rule) =>
        (rule.ports ?? []).some((p: Doc) => String(p.port) === "3003") &&
        (rule.to ?? []).some(
          (peer: Doc) => peer.podSelector?.matchLabels?.app === "octogee-gateway" || peer.ipBlock?.cidr === "10.8.0.0/16",
        ),
    );
    expect(peerGateway3003).toEqual([]);

    const peerGateway30873 = egress.filter(
      (rule) =>
        (rule.ports ?? []).some((p: Doc) => String(p.port) === "30873") &&
        (rule.to ?? []).some((peer: Doc) => peer.podSelector?.matchLabels?.app === "octogee-gateway"),
    );
    expect(peerGateway30873).toHaveLength(1);

    const httpsRule = egress.find(
      (rule) =>
        (rule.ports ?? []).some((p: Doc) => p.port === 443) &&
        (rule.to ?? []).some((peer: Doc) => peer.ipBlock?.cidr === "0.0.0.0/0"),
    );
    expect(httpsRule).toBeDefined();
    expect(httpsRule!.to[0].ipBlock.except).toEqual(
      expect.arrayContaining([
        "10.0.0.0/8",
        "172.16.0.0/12",
        "192.168.0.0/16",
        "169.254.0.0/16",
        "100.64.0.0/10",
        "10.96.0.0/12",
      ]),
    );
  });

  it.each(["octogee-api", "llm-broker", "glm-controller", "gateway-router"])(
    "hardens %s with readOnlyRootFilesystem and a /tmp emptyDir mount",
    (deploymentName) => {
      const docs = parseAll(chart.helmTemplate());
      const dep = findParsed(docs, "Deployment", deploymentName);
      expect(dep).toBeDefined();
      const podSpec = dep!.spec.template.spec;
      const container = podSpec.containers[0];
      expect(container.securityContext?.readOnlyRootFilesystem).toBe(true);
      expect(container.volumeMounts).toContainEqual({ name: "tmp", mountPath: "/tmp" });
      expect(podSpec.volumes).toContainEqual({ name: "tmp", emptyDir: {} });
    },
  );

  it("disables Gitea Actions and unauthenticated Gitea metrics by default", () => {
    const docs = parseAll(chart.helmTemplate());
    const giteaConfig = findParsed(docs, "Secret", "octogee-gitea-inline-config");
    expect(giteaConfig).toBeDefined();
    expect(giteaConfig!.stringData.actions).toContain("ENABLED=false");
    expect(giteaConfig!.stringData.metrics).toContain("ENABLED=false");
  });

  it("hardens Mattermost privacy, webhook, link-preview settings and uses a dedicated ServiceAccount", () => {
    const docs = parseAll(chart.helmTemplate());
    const dep = findParsed(docs, "Deployment", "mattermost");
    expect(dep).toBeDefined();
    const podSpec = dep!.spec.template.spec;
    expect(podSpec.serviceAccountName).toBe("mattermost");
    expect(podSpec.serviceAccountName).not.toBe("octogee-gateway");

    const sa = findParsed(docs, "ServiceAccount", "mattermost");
    expect(sa).toBeDefined();
    expect(sa!.automountServiceAccountToken).toBe(false);

    const env = envMap(podSpec.containers[0]);
    expect(env.MM_PRIVACYSETTINGS_SHOWEMAILADDRESS).toBe("false");
    expect(env.MM_PRIVACYSETTINGS_SHOWFULLNAME).toBe("false");
    expect(env.MM_SERVICESETTINGS_RESTRICTDIRECTMESSAGE).toBe("team");
    expect(env.MM_SERVICESETTINGS_ENABLEINCOMINGWEBHOOKS).toBe("false");
    expect(env.MM_SERVICESETTINGS_ENABLEOUTGOINGWEBHOOKS).toBe("false");
    expect(env.MM_SERVICESETTINGS_ENABLELINKPREVIEWS).toBe("false");
  });

  it("propagates custom gateway-edge.port and PodSnapshot RBAC across default-deny and isolated gateway namespace policies", () => {
    const docs = parseAll(
      chart.helmTemplate({
        namespace: "octogee-test",
        sets: {
          "networkPolicy.enforceDefaultDeny": "true",
          "networkPolicy.controlPlaneCidr": "172.16.0.0/28",
          "networkPolicy.privateServicesCidr": "10.10.0.0/16",
          "networkPolicy.serviceCidr": "10.96.0.0/12",
          "projectRunner.apiServerEgressCidrs[0]": "10.0.0.1/32",
          "gateway-edge.port": "3099",
          "gatewayFleet.isolatedNamespace.enabled": "true",
          "global.gatewayFleet.isolatedNamespace.enabled": "true",
          "gatewayFleet.podSnapshots.enabled": "true",
          "gatewayFleet.podSnapshots.gcsBucket": "gs-test-snapshots",
          // Customize ONLY umbrella gatewayFleet.podSnapshots.* (not global.*)
          "gatewayFleet.podSnapshots.policyName": "custom-sleep-policy",
          "gatewayFleet.podSnapshots.storageConfigName": "custom-snap-storage",
        },
      }),
    );

    // 1. Custom gateway-edge.port (3099) is used consistently in glm-controller,
    // octogee-api, gateway-router, and isolated gateway namespace NetworkPolicies.
    const glmEgress = findParsed(docs, "NetworkPolicy", "glm-controller-egress");
    const glmToGateway = (glmEgress?.spec.egress ?? []).find((rule: Doc) =>
      (rule.to ?? []).some((peer: Doc) => peer.podSelector?.matchLabels?.app === "octogee-gateway"),
    );
    expect((glmToGateway?.ports ?? []).map((p: Doc) => p.port)).toEqual([3099, 3003]);

    const glmIsoEgress = findParsed(docs, "NetworkPolicy", "glm-controller-to-gateway-namespace-egress");
    expect((glmIsoEgress?.spec.egress?.[0]?.ports ?? []).map((p: Doc) => p.port)).toEqual([3099, 3003]);

    const cpIsoEgress = findParsed(docs, "NetworkPolicy", "control-plane-to-gateway-namespace-egress");
    expect((cpIsoEgress?.spec.egress?.[0]?.ports ?? []).map((p: Doc) => p.port)).toEqual([3099]);

    const gwIsoIngress = findParsed(docs, "NetworkPolicy", "gateway-namespace-ingress");
    const glmIngressRule = (gwIsoIngress?.spec.ingress ?? []).find((rule: Doc) =>
      (rule.from ?? []).some((peer: Doc) => peer.podSelector?.matchLabels?.app === "glm-controller"),
    );
    expect((glmIngressRule?.ports ?? []).map((p: Doc) => p.port)).toEqual([3099, 3003]);

    // 2. Step-1 safe upgrade default: useGatewayNamespace defaults to false so
    // PodSnapshotPolicy and PodSnapshotStorageConfig stay in the control-plane
    // namespace while Role/glm-controller-gateways installs the new RBAC first.
    // No podsnapshot.gke.io objects are emitted in the isolated gateway
    // namespace during Step 1, so an existing isolated installation upgrading
    // under the previous gateway Role (which lacked podsnapshot.gke.io) never
    // hits a Forbidden GET before the new gateway Role is installed.
    const policyDocDefault = findParsed(docs, "PodSnapshotPolicy", "custom-sleep-policy");
    const storageDocDefault = findParsed(docs, "PodSnapshotStorageConfig", "custom-snap-storage");
    expect(policyDocDefault?.metadata.namespace).toBe("octogee-test");
    expect(storageDocDefault?.metadata.namespace).toBe("octogee-test");
    expect(
      docs.filter(
        (d) =>
          d.apiVersion === "podsnapshot.gke.io/v1" &&
          d.metadata?.namespace === "octogee-test-gateways",
      ),
    ).toEqual([]);

    // Step-2 opt-in: setting useGatewayNamespace=true moves both CRs into the
    // isolated gateway namespace once Role/glm-controller-gateways RBAC is live.
    const docsGatewayNs = parseAll(
      chart.helmTemplate({
        namespace: "octogee-test",
        sets: {
          "networkPolicy.enforceDefaultDeny": "true",
          "networkPolicy.controlPlaneCidr": "172.16.0.0/28",
          "networkPolicy.privateServicesCidr": "10.10.0.0/16",
          "networkPolicy.serviceCidr": "10.96.0.0/12",
          "projectRunner.apiServerEgressCidrs[0]": "10.0.0.1/32",
          "gateway-edge.port": "3099",
          "gatewayFleet.isolatedNamespace.enabled": "true",
          "global.gatewayFleet.isolatedNamespace.enabled": "true",
          "gatewayFleet.podSnapshots.enabled": "true",
          "gatewayFleet.podSnapshots.useGatewayNamespace": "true",
          "gatewayFleet.podSnapshots.gcsBucket": "gs-test-snapshots",
          "gatewayFleet.podSnapshots.policyName": "custom-sleep-policy",
          "gatewayFleet.podSnapshots.storageConfigName": "custom-snap-storage",
        },
      }),
    );
    const policyDocGwNs = findParsed(docsGatewayNs, "PodSnapshotPolicy", "custom-sleep-policy");
    const storageDocGwNs = findParsed(docsGatewayNs, "PodSnapshotStorageConfig", "custom-snap-storage");
    expect(policyDocGwNs?.metadata.namespace).toBe("octogee-test-gateways");
    expect(storageDocGwNs?.metadata.namespace).toBe("octogee-test-gateways");

    // Control-plane Role/glm-controller grants unscoped CRUD (so umbrella-only
    // gatewayFleet.podSnapshots.* customizations are always authorized).
    const cpRole = findParsed(docs, "Role", "glm-controller");
    expect(cpRole).toBeDefined();
    expect(cpRole!.rules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotmanualtriggers", "podsnapshots", "podsnapshotpolicies", "podsnapshotstorageconfigs"],
      verbs: ["get", "list", "watch", "create", "update", "patch", "delete"],
    });

    // Isolated Role/glm-controller-gateways scopes mutations via resourceNames
    // to the exact custom umbrella policy/storageConfig names.
    const gwRole = findParsed(docs, "Role", "glm-controller-gateways");
    expect(gwRole).toBeDefined();
    expect(gwRole!.rules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotpolicies", "podsnapshotstorageconfigs"],
      verbs: ["create", "list", "watch"],
    });
    expect(gwRole!.rules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotpolicies"],
      resourceNames: ["custom-sleep-policy"],
      verbs: ["get", "update", "patch", "delete"],
    });
    expect(gwRole!.rules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotstorageconfigs"],
      resourceNames: ["custom-snap-storage"],
      verbs: ["get", "update", "patch", "delete"],
    });

    // 3. Conflicting global.gatewayFleet.podSnapshots.* and local
    // gatewayFleet.podSnapshots.* names resolve consistently with global taking
    // precedence across PodSnapshotPolicy, PodSnapshotStorageConfig, and
    // Role/glm-controller-gateways (while control-plane Role/glm-controller
    // remains unscoped CRUD).
    const docsGlobalWins = parseAll(
      chart.helmTemplate({
        namespace: "octogee-test",
        sets: {
          "networkPolicy.enforceDefaultDeny": "true",
          "networkPolicy.controlPlaneCidr": "172.16.0.0/28",
          "networkPolicy.privateServicesCidr": "10.10.0.0/16",
          "networkPolicy.serviceCidr": "10.96.0.0/12",
          "projectRunner.apiServerEgressCidrs[0]": "10.0.0.1/32",
          "gatewayFleet.isolatedNamespace.enabled": "true",
          "global.gatewayFleet.isolatedNamespace.enabled": "true",
          "gatewayFleet.podSnapshots.enabled": "true",
          "gatewayFleet.podSnapshots.useGatewayNamespace": "true",
          "gatewayFleet.podSnapshots.gcsBucket": "gs-test-snapshots",
          "gatewayFleet.podSnapshots.policyName": "local-sleep-policy",
          "gatewayFleet.podSnapshots.storageConfigName": "local-snap-storage",
          "global.gatewayFleet.podSnapshots.policyName": "global-sleep-policy",
          "global.gatewayFleet.podSnapshots.storageConfigName": "global-snap-storage",
        },
      }),
    );
    expect(findParsed(docsGlobalWins, "PodSnapshotPolicy", "global-sleep-policy")?.metadata.namespace).toBe("octogee-test-gateways");
    expect(findParsed(docsGlobalWins, "PodSnapshotStorageConfig", "global-snap-storage")?.metadata.namespace).toBe("octogee-test-gateways");
    expect(findParsed(docsGlobalWins, "PodSnapshotPolicy", "local-sleep-policy")).toBeUndefined();
    expect(findParsed(docsGlobalWins, "PodSnapshotStorageConfig", "local-snap-storage")).toBeUndefined();
    const gwRoleGlobal = findParsed(docsGlobalWins, "Role", "glm-controller-gateways");
    expect(gwRoleGlobal!.rules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotpolicies"],
      resourceNames: ["global-sleep-policy"],
      verbs: ["get", "update", "patch", "delete"],
    });
    expect(gwRoleGlobal!.rules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotstorageconfigs"],
      resourceNames: ["global-snap-storage"],
      verbs: ["get", "update", "patch", "delete"],
    });
  });
});
