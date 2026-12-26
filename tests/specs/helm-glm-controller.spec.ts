import { describe, it, expect, beforeAll } from "vitest";
import { spawnSync } from "node:child_process";
import * as path from "node:path";
import * as fs from "node:fs";
import { parse, parseAllDocuments } from "yaml";

const REPO_ROOT = path.resolve(__dirname, "../..");
const CHART_PATH = path.join(REPO_ROOT, "charts/octogee/charts/glm-controller");
const REQUIRED_VALUES: Record<string, string> = {
  "global.ingressClassName": "gce",
  "global.deploymentTargetId": "test-central",
  "global.deploymentProjectId": "octogee-test",
  "image.repository": "registry.example/glm-controller",
  "image.tag": "abc1234",
  "image.digest": "sha256:" + "d".repeat(64),
  "platformRelease.sourceSha": "a".repeat(40),
  "platformRelease.gatewayImageRepository": "registry.example/octogee-gateway",
  "platformRelease.gatewayImageTag": "abc1234@sha256:" + "a".repeat(64),
  "platformRelease.builderImageTag": "abc1234@sha256:" + "c".repeat(64),
  "platformRelease.gatewayEdgeImageRepository": "registry.example/gateway-edge",
  "platformRelease.gatewayEdgeImageTag": "abc1234@sha256:" + "b".repeat(64),
  gatewayServiceAccount: "octogee-gateway@octogee-test.iam.gserviceaccount.com",
  workloadIdentityProject: "octogee",
  kmsKeyName: "projects/octogee-test/locations/us-central1/keyRings/octogee-creds/cryptoKeys/integrations-at-rest",
};

beforeAll(() => {
  if (!fs.existsSync(CHART_PATH)) {
    throw new Error(`glm-controller chart not found at ${CHART_PATH}`);
  }
});

function helmTemplate(setValues: Record<string, string> = {}, chartPath = CHART_PATH): string {
  const args = [
    "template",
    "octogee-glm-controller",
    chartPath,
    "--set",
    "global.publicAppOrigins[0]=https://app-test.example.com",
    "--namespace=octogee-test",
  ];
  for (const [k, v] of Object.entries({ ...REQUIRED_VALUES, ...setValues })) {
    args.push("--set", `${k}=${v}`);
  }
  const result = spawnSync("helm", args, { encoding: "utf-8" });
  if (result.status !== 0) {
    throw new Error(
      `helm template failed (status=${result.status}):\n--- stderr ---\n${result.stderr}\n--- stdout ---\n${result.stdout}`,
    );
  }
  return result.stdout;
}

function findDoc(out: string, kind: string, name: string): string | null {
  const docs = out.split(/^---\s*$/m);
  return (
    docs.find(
      (d) =>
        new RegExp(`^kind:\\s*${kind}\\s*$`, "m").test(d) &&
        new RegExp(`^\\s*name:\\s*${name}\\s*$`, "m").test(d),
    ) ?? null
  );
}

describe("glm-controller chart", () => {
  it("scopes OpenShell staging to named gateways with immutable sandbox images", () => {
    const image = "registry.example/sandbox@sha256:" + "a".repeat(64);
    const settings = {
      "global.computer.enabled": "true",
      "global.computer.projectId": "octogee-test",
      "global.computer.vmSpec.desktop": "omarchy",
      "global.computer.kubernetesApiHost": "10.0.0.1",
      "openShellCanary.builder.gatewayId": "gw-test",
      "openShellCanary.builder.image": image,
      "openShellCanary.shared.gatewayId": "shared-test",
      "openShellCanary.shared.image": image,
      "openShellCanary.shared.gatewayEndpoint": "https://workers.example:8080",
      "openShellCanary.shared.networkPolicy.port": "8080",
      "openShellCanary.shared.networkPolicy.egressCidrs[0]": "10.42.0.10/32",
    };
    expect(helmTemplate()).not.toContain("OPENSHELL");
    const deployment = parse(findDoc(helmTemplate(settings), "Deployment", "glm-controller")!);
    const env = Object.fromEntries(deployment.spec.template.spec.containers[0].env.map(
      (entry: { name: string; value?: string }) => [entry.name, entry.value],
    ));
    expect(env.OCTOGEE_BUILDER_OPENSHELL_GATEWAYS).toBe("gw-test");
    expect(env.OCTOGEE_BUILDER_OPENSHELL_IMAGE).toBe(image);
    expect(env.OCTOGEE_BUILDER_OPENSHELL_GATEWAY_ENDPOINT).toBe("https://127.0.0.1:17670");
    expect(env.OCTOGEE_SHARED_OPENSHELL_CANARY_ID).toBe("shared-test");
    expect(JSON.parse(env.OCTOGEE_SHARED_OPENSHELL_CANARY_JSON)).toMatchObject({
      enabled: true, image, mountClientTLS: true, gateway: "openshell", gatewayEndpoint: "https://workers.example:8080",
      networkPolicy: { port: 8080, egressCidrs: ["10.42.0.10/32"] },
    });
    expect(() => helmTemplate({ ...settings, "openShellCanary.builder.gatewayId": "" })).toThrow(/exact gatewayId/);
    expect(() => helmTemplate({ ...settings, "openShellCanary.shared.image": "sandbox:latest" })).toThrow(/digest-pinned/);
    expect(() => helmTemplate({ ...settings, "openShellCanary.shared.networkPolicy.port": "443" })).toThrow(/must match/);
    expect(env.OCTOGEE_BUILDER_OPENSHELL_RECEIPT_SHA256).toBeUndefined();
    expect(env.OCTOGEE_BUILDER_OPENSHELL_DESKTOP_IMAGE).toBeUndefined();
  });

  it("renders persistent Shared OpenShell cleanup env and read-only mTLS secret mount independently of canary staging", () => {
    const rendered = helmTemplate({
      "openShellCleanup.gatewayEndpoint": "https://workers.example:8443",
      "openShellCleanup.clientTlsSecretName": "openshell-cleanup-client-tls",
      "openShellCleanup.cliBin": "/usr/local/bin/openshell",
    });
    const deployment = parse(findDoc(rendered, "Deployment", "glm-controller")!);
    const pod = deployment.spec.template.spec;
    const container = pod.containers[0];
    const env = Object.fromEntries(container.env.map((entry: { name: string; value?: string }) => [entry.name, entry.value]));
    expect(pod.securityContext).toMatchObject({ runAsUser: 1000, fsGroup: 1000 });
    const defaults = parse(findDoc(helmTemplate(), "Deployment", "glm-controller")!);
    expect(defaults.spec.template.spec.securityContext.fsGroup).toBeUndefined();
    expect(env.OCTOGEE_OPENSHELL_CLEANUP_ENABLED).toBe("true");
    expect(env.OCTOGEE_OPENSHELL_CLEANUP_ENDPOINT).toBe("https://workers.example:8443");
    expect(env.OCTOGEE_OPENSHELL_CLIENT_TLS_DIR).toBe("/var/run/secrets/openshell-cleanup-tls");
    expect(env.OCTOGEE_OPENSHELL_CLI_BIN).toBe("/usr/local/bin/openshell");
    expect(env.OCTOGEE_SHARED_OPENSHELL_CANARY_JSON).toBeUndefined();
    expect(container.volumeMounts).toContainEqual({
      name: "openshell-cleanup-tls",
      mountPath: "/var/run/secrets/openshell-cleanup-tls",
      readOnly: true,
    });
    expect(pod.volumes).toContainEqual({
      name: "openshell-cleanup-tls",
      secret: {
        secretName: "openshell-cleanup-client-tls",
        defaultMode: 288,
        items: [
          { key: "ca.crt", path: "openshell/gateways/openshell/mtls/ca.crt" },
          { key: "tls.crt", path: "openshell/gateways/openshell/mtls/tls.crt" },
          { key: "tls.key", path: "openshell/gateways/openshell/mtls/tls.key" },
        ],
      },
    });
    expect(() =>
      helmTemplate({
        "openShellCleanup.gatewayEndpoint": "http://workers.example:8443",
        "openShellCleanup.clientTlsSecretName": "openshell-cleanup-client-tls",
      }),
    ).toThrow(/HTTPS endpoint/);
    expect(() =>
      helmTemplate({
        "openShellCleanup.gatewayEndpoint": "https://workers.example:8443",
      }),
    ).toThrow(/clientTlsSecretName/);
  });

  it("validates and emits optional Builder OpenShell qualification receipt and desktop image metadata", () => {
    const image = "registry.example/sandbox@sha256:" + "a".repeat(64);
    const receiptSha = "b".repeat(64);
    const desktopImage = "octogee-computer-" + "c".repeat(24);
    const baseSettings = {
      "global.computer.enabled": "true",
      "global.computer.projectId": "octogee-test",
      "global.computer.vmSpec.desktop": "omarchy",
      "global.computer.kubernetesApiHost": "10.0.0.1",
      "openShellCanary.builder.gatewayId": "gw-test",
      "openShellCanary.builder.image": image,
    };

    const withMetadata = parse(
      findDoc(
        helmTemplate({
          ...baseSettings,
          "openShellCanary.builder.qualificationReceiptSha256": receiptSha,
          "openShellCanary.builder.qualifiedDesktopImage": desktopImage,
        }),
        "Deployment",
        "glm-controller",
      )!,
    );
    const env = Object.fromEntries(
      withMetadata.spec.template.spec.containers[0].env.map((entry: { name: string; value?: string }) => [
        entry.name,
        entry.value,
      ]),
    );
    expect(env.OCTOGEE_BUILDER_OPENSHELL_RECEIPT_SHA256).toBe(receiptSha);
    expect(env.OCTOGEE_BUILDER_OPENSHELL_DESKTOP_IMAGE).toBe(desktopImage);

    for (const badSha of ["not-a-sha", "A".repeat(64), "b".repeat(63), "g".repeat(64)]) {
      expect(() =>
        helmTemplate({
          ...baseSettings,
          "openShellCanary.builder.qualificationReceiptSha256": badSha,
        }),
      ).toThrow("Builder OpenShell qualificationReceiptSha256 must be a 64-character lowercase hex SHA-256 digest");
    }

    for (const badImage of ["octogee-computer-short", "octogee-computer-" + "C".repeat(24), "other-" + "c".repeat(24)]) {
      expect(() =>
        helmTemplate({
          ...baseSettings,
          "openShellCanary.builder.qualifiedDesktopImage": badImage,
        }),
      ).toThrow("Builder OpenShell qualifiedDesktopImage must match octogee-computer-<24hex>");
    }
  });

  it("configures optional per-gateway Builder OpenShell defaultImage without force-enabling fleet-wide", () => {
    const image = "registry.example/sandbox@sha256:" + "b".repeat(64);
    const settings = {
      "global.computer.enabled": "true",
      "global.computer.projectId": "octogee-test",
      "global.computer.vmSpec.desktop": "omarchy",
      "global.computer.kubernetesApiHost": "10.0.0.1",
      "builderOpenShell.defaultImage": image,
    };
    const deployment = parse(findDoc(helmTemplate(settings), "Deployment", "glm-controller")!);
    const env = Object.fromEntries(deployment.spec.template.spec.containers[0].env.map(
      (entry: { name: string; value?: string }) => [entry.name, entry.value],
    ));
    expect(env.OCTOGEE_BUILDER_OPENSHELL_DEFAULT_IMAGE).toBe(image);
    expect(env.OCTOGEE_BUILDER_OPENSHELL_ENABLED).toBeUndefined();
    expect(env.OCTOGEE_BUILDER_OPENSHELL_GATEWAYS).toBeUndefined();
    expect(() => helmTemplate({ ...settings, "builderOpenShell.defaultImage": "sandbox:latest" })).toThrow(/digest-pinned/);
    const disabledVms = findDoc(helmTemplate({ "global.computer.enabled": "false", "builderOpenShell.defaultImage": image }), "Deployment", "glm-controller") ?? "";
    expect(disabledVms).not.toContain("OCTOGEE_BUILDER_OPENSHELL_DEFAULT_IMAGE");
  });

  it("renders PostgreSQL credentials and migrations without the umbrella chart", () => {
    const out = helmTemplate({});
    const deployment = findDoc(out, "Deployment", "glm-controller");
    const migration = findDoc(out, "Job", "platform-state-migrate");

    expect(parse(deployment ?? "").metadata.annotations["octogee.com/desktop-publication-runtime"]).toBe("go");
    expect(deployment).toContain("name: PLATFORM_DB_HOST");
    expect(deployment).toContain("key: runtime-user");
    expect(deployment).not.toContain("key: migration-user");
    expect(migration).toContain("key: migration-user");
    expect(migration).toContain("key: migration-password");
  });

  it("projects a Product sizing token only when the callback is configured", () => {
    const endpoint = "http://product-api:3002/internal/product/model-access/sizing-key";
    const spec = (values: Record<string, string> = {}) =>
      parse(findDoc(helmTemplate(values), "Deployment", "glm-controller") ?? "").spec.template.spec;
    const disabled = spec();
    expect(disabled.containers[0].env).not.toContainEqual(expect.objectContaining({ name: "PRODUCT_SIZING_KEYS_URL" }));
    expect(disabled.volumes ?? []).not.toContainEqual(expect.objectContaining({ name: "product-model-access-token" }));

    const enabled = spec({ productSizingKeysUrl: endpoint });
    expect(enabled.containers[0].env).toContainEqual({ name: "PRODUCT_SIZING_KEYS_URL", value: endpoint });
    expect(enabled.containers[0].volumeMounts).toContainEqual({
      name: "product-model-access-token", mountPath: "/var/run/secrets/product-model-access", readOnly: true,
    });
    expect(enabled.volumes).toContainEqual({
      name: "product-model-access-token",
      projected: { sources: [{ serviceAccountToken: { audience: "octogee-product-model-access", path: "token", expirationSeconds: 3600 } }] },
    });
  });

  it("runs migration and expiry through the native controller", () => {
    const rendered = helmTemplate({ "global.platformState.expirySweepEnabled": "true" });
    const migration = parse(findDoc(rendered, "Job", "platform-state-migrate") ?? "");
    const expiry = parse(findDoc(rendered, "CronJob", "platform-state-expiry") ?? "");
    const binary = "/usr/local/bin/octogee-fleet-controller";
    expect(migration.spec.template.spec.containers[0].command).toEqual([binary, "migrate-platform-state"]);
    expect(expiry.spec.jobTemplate.spec.template.spec.containers[0].command).toEqual([binary, "sweep-expired"]);
    const dockerfile = fs.readFileSync(path.join(REPO_ROOT, "fleet-controller/Dockerfile"), "utf8");
    expect(dockerfile).toContain('ENTRYPOINT ["/usr/local/bin/octogee-fleet-controller"]');
    expect(dockerfile).not.toContain("ln -s " + binary);
  });

  it("keeps GCE disposal off independently of runtime selection and renders the reviewed contract", () => {
    const vm = {
      "global.computer.enabled": "true",
      "global.computer.projectId": "octogee-test",
      "global.computer.vmSpec.machineType": "n2-standard-2",
      "global.computer.kubernetesApiHost": "10.0.0.1",
    };
    const defaultOutput = helmTemplate(vm);
    expect(defaultOutput).toMatch(/name: GATEWAY_BUILDER_DISPOSABLE_PARKING\s+value: "false"/);
    expect(defaultOutput).toMatch(/name: GATEWAY_BUILDER_DISPOSABLE_STATE_CONTRACT\s+value: "unverified"/);
    const enabled = helmTemplate({ ...vm, "computerParking.disposable": "true", "computerParking.stateContract": "checkpointed-home-only-v2" });
    expect(enabled).toMatch(/name: GATEWAY_BUILDER_DISPOSABLE_PARKING\s+value: "true"/);
    expect(enabled).toMatch(/name: GATEWAY_BUILDER_DISPOSABLE_STATE_CONTRACT\s+value: "checkpointed-home-only-v2"/);
  });

  it("renders a ServiceAccount named glm-controller", () => {
    const out = helmTemplate();
    const sa = findDoc(out, "ServiceAccount", "glm-controller");
    expect(sa).not.toBeNull();
  });

  it("renders a NEG-backed Service with a long-lived BackendConfig for admin event streams", () => {
    const out = helmTemplate();
    const svc = findDoc(out, "Service", "glm-controller");
    expect(svc).not.toBeNull();
    expect(svc).toMatch(/cloud\.google\.com\/neg:\s*'?\{"ingress":true\}'?/);
    expect(svc).toMatch(/cloud\.google\.com\/backend-config:\s*'?\{"default":"glm-controller-backend"\}'?/);

    const backend = findDoc(out, "BackendConfig", "glm-controller-backend");
    expect(backend).not.toBeNull();
    expect(backend).toMatch(/timeoutSec:\s*3600/);
  });

  it("annotates the ServiceAccount with iam.gke.io/gcp-service-account for Workload Identity", () => {
    const out = helmTemplate({
      "gcpServiceAccount": "glm-controller@octogee-test.iam.gserviceaccount.com",
    });
    const sa = findDoc(out, "ServiceAccount", "glm-controller");
    expect(sa).toMatch(
      /iam\.gke\.io\/gcp-service-account:\s*"?glm-controller@octogee-test\.iam\.gserviceaccount\.com"?/,
    );
  });

  it("renders a namespace-scoped Role with the resource permissions the reconciler needs", () => {
    const out = helmTemplate();
    const role = findDoc(out, "Role", "glm-controller");
    expect(role).not.toBeNull();
    expect(role).toMatch(/resources:[\s\S]*?deployments/);
    expect(role).toMatch(/resources:[\s\S]*?services/);
    expect(role).toMatch(/resources:[\s\S]*?poddisruptionbudgets/);
    expect(role).toMatch(/resources:[\s\S]*?ingresses/);
    expect(role).toMatch(/resources:[\s\S]*?managedcertificates/);
    expect(role).toMatch(/resources:[\s\S]*?backendconfigs/);
    expect(role).toMatch(/resources:[\s\S]*?secrets/);
  });

  it("Role grants patch on deployments/scale — kubectl scale (pause/resume) hits the scale subresource, which RBAC does NOT cover via the bare deployments grant", () => {
    const out = helmTemplate();
    const role = findDoc(out, "Role", "glm-controller");
    expect(role).not.toBeNull();
    // The scale subresource is a distinct RBAC resource. Without it, the SA
    // can patch a Deployment's spec but `kubectl scale deploy/X` 403s with
    // "cannot patch resource deployments/scale" — the exact failure that
    // blocked pause/resume in TEST after the kubectl-primitives switch.
    const rule = role!.match(
      /- apiGroups:[^\n]*"apps"[\s\S]*?resources:[^\n]*deployments\/scale[\s\S]*?verbs:\s*\[(.*?)\]/,
    );
    expect(rule, "expected an apps rule listing deployments/scale").not.toBeNull();
    expect(rule![1], "deployments/scale verbs").toMatch(/patch/);
  });

  it("Role grants create on pods/exec — the restart-gateway op runs `kubectl exec ... openclaw gateway restart` (in-process restart), which RBAC does NOT cover via the bare pods get/list/watch grant", () => {
    const out = helmTemplate();
    const role = findDoc(out, "Role", "glm-controller");
    expect(role).not.toBeNull();
    // pods/exec is a distinct create-only RBAC subresource. Without it the SA
    // can read pods but `kubectl exec deploy/X -- ...` 403s with "cannot create
    // resource pods/exec". The restart-gateway handler switched from
    // `kubectl rollout restart` (covered by the deployments patch grant) to an
    // in-process OpenClaw restart via exec, so this grant is now load-bearing.
    const rule = role!.match(
      /- apiGroups:[^\n]*\n\s*resources:[^\n]*pods\/exec[\s\S]*?verbs:\s*\[(.*?)\]/,
    );
    expect(rule, "expected a rule listing pods/exec").not.toBeNull();
    expect(rule![1], "pods/exec verbs").toMatch(/create/);
  });

  it("Role can create, clean up, and read logs from Helm test hook pods", () => {
    const role = findDoc(helmTemplate(), "Role", "glm-controller");
    expect(role).not.toBeNull();
    const podRule = role!.match(
      /- apiGroups:[^\n]*\n\s*resources:\s*\["pods",\s*"events"\][\s\S]*?verbs:\s*\[(.*?)\]/,
    );
    expect(podRule, "expected the pods rule used by Helm test hooks").not.toBeNull();
    expect(podRule![1]).toMatch(/create/);
    expect(podRule![1]).toMatch(/delete/);

    const logRule = role!.match(
      /- apiGroups:[^\n]*\n\s*resources:\s*\["pods\/log"\][\s\S]*?verbs:\s*\[(.*?)\]/,
    );
    expect(logRule, "expected a pods/log rule for helm test --logs").not.toBeNull();
    expect(logRule![1]).toMatch(/get/);
  });

  it("Role grants CRUD on every namespace-scoped kind helm patches on every revision — including configmaps, serviceaccounts, cronjobs, statefulsets, RBAC", () => {
    const out = helmTemplate();
    const role = findDoc(out, "Role", "glm-controller");
    expect(role).not.toBeNull();

    const requireCrud = (resource: string) => {
      const rule = role!.match(
        new RegExp(
          `- apiGroups:[^\\n]*\\n\\s*resources:[^\\n]*${resource}[\\s\\S]*?verbs:\\s*\\[(.*?)\\]`,
        ),
      );
      expect(rule, `expected a rule for ${resource}`).not.toBeNull();
      expect(rule![1], `${resource} verbs`).toMatch(/patch/);
      expect(rule![1], `${resource} verbs`).toMatch(/create/);
      expect(rule![1], `${resource} verbs`).toMatch(/delete/);
    };

    for (const kind of [
      "configmaps",
      "serviceaccounts",
      "cronjobs",
      "statefulsets",
      "roles",
      "rolebindings",
    ]) {
      requireCrud(kind);
    }
  });

  it("Role grants CRUD on gateway-instance PVCs rendered by controller-owned releases", () => {
    const out = helmTemplate();
    const role = findDoc(out, "Role", "glm-controller");
    expect(role).not.toBeNull();
    const pvcRule = role!.match(
      /- apiGroups:[^\n]*\n\s*resources:[^\n]*persistentvolumeclaims[\s\S]*?verbs:\s*\[(.*?)\]/,
    );
    expect(pvcRule).not.toBeNull();
    expect(pvcRule![1]).toMatch(/create/);
    expect(pvcRule![1]).toMatch(/update/);
    expect(pvcRule![1]).toMatch(/patch/);
    expect(pvcRule![1]).toMatch(/delete/);
  });

  it("grants the namespace controller no cluster-scoped access", () => {
    const kinds = parseAllDocuments(helmTemplate()).map(document => document.toJSON()?.kind);
    expect(kinds).not.toContain("ClusterRole");
    expect(kinds).not.toContain("ClusterRoleBinding");
  });

  it("renders a RoleBinding wiring the SA to the Role", () => {
    const out = helmTemplate();
    const binding = findDoc(out, "RoleBinding", "glm-controller");
    expect(binding).not.toBeNull();
    expect(binding).toMatch(/kind:\s*Role/);
    expect(binding).toMatch(/name:\s*glm-controller/);
  });

  it("renders a 2-replica RollingUpdate Deployment using the configured image and leader election env", () => {
    const out = helmTemplate({
      "image.repository": "ghcr.io/octogee-ai/octogee-cloud/glm-controller",
      "image.tag": "abc1234",
    });
    const dep = findDoc(out, "Deployment", "glm-controller");
    expect(dep).not.toBeNull();
    expect(dep).toMatch(/replicas:\s*2/);
    expect(dep).toMatch(
      /image:\s*"ghcr\.io\/octogee-ai\/octogee-cloud\/glm-controller:abc1234@sha256:d{64}"/,
    );
    expect(dep).toMatch(/strategy:[\s\S]*?type:\s*RollingUpdate/);
    expect(dep).toMatch(/maxUnavailable:\s*0/);
    expect(dep).toMatch(/maxSurge:\s*1/);
    expect(dep).toMatch(/name:\s*LEADER_ELECTION_ENABLED\s*\n\s*value:\s*"true"/);
    expect(dep).toMatch(/name:\s*LEADER_ELECTION_LEASE_NAME\s*\n\s*value:\s*"glm-controller-leader"/);
    expect(dep).toMatch(/name:\s*LEADER_ELECTION_LEASE_DURATION_SECONDS\s*\n\s*value:\s*"15"/);
    expect(dep).toMatch(/name:\s*LEADER_ELECTION_RENEW_DEADLINE_SECONDS\s*\n\s*value:\s*"10"/);
    expect(dep).toMatch(/name:\s*LEADER_ELECTION_RETRY_PERIOD_MS\s*\n\s*value:\s*"2000"/);

    const customReplicas = findDoc(helmTemplate({ replicaCount: "3", "leaderElection.enabled": "false" }), "Deployment", "glm-controller");
    expect(customReplicas).toMatch(/replicas:\s*3/);
    expect(customReplicas).toMatch(/name:\s*LEADER_ELECTION_ENABLED\s*\n\s*value:\s*"false"/);
  });

  it("Role grants coordination.k8s.io leases permissions for HA leader election", () => {
    const out = helmTemplate();
    const role = findDoc(out, "Role", "glm-controller");
    expect(role).not.toBeNull();
    const leaseRule = role!.match(
      /- apiGroups:[^\n]*"coordination\.k8s\.io"[\s\S]*?resources:[^\n]*"leases"[\s\S]*?verbs:\s*\[(.*?)\]/,
    );
    expect(leaseRule, "expected a coordination.k8s.io leases rule").not.toBeNull();
    expect(leaseRule![1]).toMatch(/get/);
    expect(leaseRule![1]).toMatch(/create/);
    expect(leaseRule![1]).toMatch(/update/);
    expect(leaseRule![1]).toMatch(/patch/);
  });

  it("Deployment uses the glm-controller ServiceAccount", () => {
    const out = helmTemplate();
    const dep = findDoc(out, "Deployment", "glm-controller");
    expect(dep).toMatch(/serviceAccountName:\s*glm-controller/);
  });

  it("Deployment passes K8S_NAMESPACE via downward API", () => {
    const out = helmTemplate();
    const dep = findDoc(out, "Deployment", "glm-controller");
    expect(dep).toMatch(/name:\s*K8S_NAMESPACE[\s\S]*?fieldPath:\s*metadata\.namespace/);
  });

  it("Deployment has no retired activation or idle-sleep sweep controls", () => {
    const dep = findDoc(helmTemplate(), "Deployment", "glm-controller");
    expect(dep).not.toMatch(/ACTIVATION_LEASE_SWEEP_MS/);
    expect(dep).not.toMatch(/DEDICATED_GATEWAY_IDLE_(?:MS|SWEEP_MS)/);
  });

  it("Deployment passes the exact deployment target and data project", () => {
    const dep = findDoc(helmTemplate(), "Deployment", "glm-controller");
    expect(dep).toMatch(/name:\s*DEPLOYMENT_TARGET_ID\s*\n\s*value:\s*"test-central"/);
    expect(dep).toMatch(/name:\s*GOOGLE_CLOUD_PROJECT\s*\n\s*value:\s*"octogee-test"/);
  });

  it("Deployment passes the selected platform build and separate OpenClaw source SHA to the fleet controller", () => {
    const sourceSha = "a".repeat(40);
    const openclawSourceSha = "f".repeat(40);
    const dep = findDoc(helmTemplate({
      "platformRelease.sourceSha": sourceSha,
      "platformRelease.openclawSourceSha": openclawSourceSha,
    }), "Deployment", "glm-controller");
    expect(dep).toMatch(new RegExp(`name:\\s*BUILD_SHA\\s*\\n\\s*value:\\s*"${sourceSha}"`));
    expect(dep).toMatch(new RegExp(`name:\\s*OPENCLAW_FORK_SHA\\s*\\n\\s*value:\\s*"${openclawSourceSha}"`));
  });

  it.each(["", "abc1234", "g".repeat(40)])("rejects an omitted or invalid platform build identity before a Helm upgrade: %s", sourceSha => {
    expect(() => helmTemplate({ "platformRelease.sourceSha": sourceSha })).toThrow("full 40-character immutable build SHA");
  });

  it("Deployment passes the explicit GKE Workload Identity pool project", () => {
    const out = helmTemplate();
    const dep = findDoc(out, "Deployment", "glm-controller");
    expect(dep).toMatch(/name:\s*GKE_WORKLOAD_IDENTITY_PROJECT\s*\n\s*value:\s*"octogee"/);
    expect(dep).toMatch(/name:\s*GATEWAY_SERVICE_ACCOUNT\s*\n\s*value:\s*"octogee-gateway@octogee-test\.iam\.gserviceaccount\.com"/);
  });

  it("passes the root key from a Secret when Cloud KMS is unset", () => {
    const rendered = helmTemplate({ kmsKeyName: "", "global.encryptionRootKeySecretName": "factory-root-key" });
    const deployment = findDoc(rendered, "Deployment", "glm-controller");
    expect(deployment).toMatch(/name:\s*ENCRYPTION_ROOT_KEY\s*\n\s*valueFrom:\s*\n\s*secretKeyRef:\s*\n\s*name:\s*"factory-root-key"\s*\n\s*key:\s*root-key/);
    expect(deployment).not.toContain("OCTOGEE_KMS_KEY_NAME");
  });

  it("Deployment passes the integration KMS key needed for account-deletion revocation", () => {
    const dep = findDoc(helmTemplate(), "Deployment", "glm-controller");
    expect(dep).toMatch(
      /name:\s*OCTOGEE_KMS_KEY_NAME\s*\n\s*value:\s*"projects\/octogee-test\/locations\/us-central1\/keyRings\/octogee-creds\/cryptoKeys\/integrations-at-rest"/,
    );
  });

  it("Deployment injects only the fleet controller private key", () => {
    const out = helmTemplate();
    const dep = findDoc(out, "Deployment", "glm-controller");
    expect(dep).toMatch(
      /name:\s*FLEET_CONTROLLER_PRIVATE_KEY[\s\S]*?secretKeyRef:[\s\S]*?name:\s*octogee-fleet-controller[\s\S]*?key:\s*private-key/,
    );
    expect(dep).not.toMatch(/name:\s*FLEET_CONTROLLER_SECRET\b/);
    expect(dep).not.toMatch(/name:\s*FLEET_CONTROLLER_PUBLIC_KEY\b/);
  });

  it("mounts no secret env entries without the chart's secret-env files", () => {
    const dep = findDoc(helmTemplate(), "Deployment", "glm-controller") ?? "";
    expect(dep).toContain("FLEET_CONTROLLER_PRIVATE_KEY");
    expect(dep).not.toContain("STRIPE");
  });

  it("Deployment wires the model-key issuer over a dedicated bearer secret", () => {
    const out = helmTemplate();
    const dep = findDoc(out, "Deployment", "glm-controller") ?? "";
    expect(dep).toMatch(
      /name:\s*GATEWAY_MODEL_KEY_ISSUER_URL[\s\S]*?value:\s*"http:\/\/octogee-api\.octogee-test\.svc\.cluster\.local:3001\/internal\/model-keys\/issue"/,
    );
    expect(dep).toMatch(
      /name:\s*GATEWAY_MODEL_KEY_REVOKE_URL[\s\S]*?value:\s*"http:\/\/octogee-api\.octogee-test\.svc\.cluster\.local:3001\/internal\/model-keys\/revoke"/,
    );
    expect(dep).toMatch(
      /name:\s*GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN[\s\S]*?secretKeyRef:[\s\S]*?name:\s*gateway-model-key-issuer[\s\S]*?key:\s*bearer_token/,
    );
    expect(dep).not.toMatch(/name:\s*INTERNAL_SERVICE_KEY\b/);
  });

  it("passes Google sign-in settings to the controller only when they are set", () => {
    expect(findDoc(helmTemplate(), "Deployment", "glm-controller")).not.toContain("FLEET_GOOGLE_CLIENT_ID");
    const dep = findDoc(helmTemplate({
      "fleetIdentity.googleClientId": "client-id",
      "fleetIdentity.operatorEmails[0]": "ada@example.com",
      "fleetIdentity.operatorEmails[1]": "grace@example.com",
    }), "Deployment", "glm-controller") ?? "";
    expect(dep).toMatch(/name:\s*FLEET_GOOGLE_CLIENT_ID\s*\n\s*value:\s*"client-id"/);
    expect(dep).toMatch(/name:\s*FLEET_OPERATOR_EMAILS\s*\n\s*value:\s*"ada@example\.com,grace@example\.com"/);
  });

  it("passes the operator public key and token audience only when an operator key Secret is named", () => {
    const defaultDep = findDoc(helmTemplate(), "Deployment", "glm-controller") ?? "";
    expect(defaultDep).not.toContain("FLEET_OPERATOR_PUBLIC_KEY");
    expect(defaultDep).not.toContain("FLEET_OPERATOR_TOKEN_AUDIENCE");
    const dep = findDoc(helmTemplate({ "fleetIdentity.operatorKeySecretName": "fleet-operator-key" }), "Deployment", "glm-controller") ?? "";
    expect(dep).toMatch(
      /name:\s*FLEET_OPERATOR_PUBLIC_KEY\s*\n\s*valueFrom:\s*\n\s*secretKeyRef:\s*\n\s*name:\s*"fleet-operator-key"\s*\n\s*key:\s*public-key/,
    );
    expect(dep).toMatch(/name:\s*FLEET_OPERATOR_TOKEN_AUDIENCE\s*\n\s*value:\s*"test-central"/);
    const customAudDep = findDoc(
      helmTemplate({
        "fleetIdentity.operatorKeySecretName": "fleet-operator-key",
        "fleetIdentity.operatorTokenAudience": "prod-fleet",
      }),
      "Deployment",
      "glm-controller",
    ) ?? "";
    expect(customAudDep).toMatch(/name:\s*FLEET_OPERATOR_TOKEN_AUDIENCE\s*\n\s*value:\s*"prod-fleet"/);
  });

  it("reads the bundled deployment targets and gateway values unless the installation supplies its own", () => {
    const bundled = helmTemplate();
    expect(findDoc(bundled, "ConfigMap", "glm-controller-configuration")).toBeNull();
    const bundledDeployment = findDoc(bundled, "Deployment", "glm-controller") ?? "";
    expect(bundledDeployment).not.toContain("OCTOGEE_DEPLOYMENT_TARGETS");
    expect(bundledDeployment).not.toContain("GATEWAY_VALUES_FILE");

    const rendered = helmTemplate({
      "deploymentTargets.activeTargets.kind": "kind",
      "gatewayValues.runtimeClassName": "runc",
    });
    const configuration = parseAllDocuments(rendered)
      .map(document => document.toJSON())
      .find(document => document?.kind === "ConfigMap" && document.metadata?.name === "glm-controller-configuration");
    expect(JSON.parse(configuration.data["deployment-targets.json"])).toEqual({ activeTargets: { kind: "kind" } });
    expect(parse(configuration.data["gateway-values.yaml"])).toEqual({ runtimeClassName: "runc" });
    const dep = findDoc(rendered, "Deployment", "glm-controller") ?? "";
    expect(dep).toMatch(/name:\s*OCTOGEE_DEPLOYMENT_TARGETS\s*\n\s*value:\s*\/etc\/octogee\/configuration\/deployment-targets\.json/);
    expect(dep).toMatch(/name:\s*GATEWAY_VALUES_FILE\s*\n\s*value:\s*\/etc\/octogee\/configuration\/gateway-values\.yaml/);
    expect(dep).toMatch(/name:\s*configuration\s*\n\s*mountPath:\s*\/etc\/octogee\/configuration\s*\n\s*readOnly:\s*true/);
    expect(dep).toMatch(/name:\s*configuration\s*\n\s*configMap:\s*\n\s*name:\s*glm-controller-configuration/);
  });

  it("restarts the controller when the installation's deployment targets or gateway values change", () => {
    const checksum = (values: Record<string, string>) =>
      parse(findDoc(helmTemplate(values), "Deployment", "glm-controller") ?? "").spec.template.metadata.annotations?.["checksum/configuration"];
    const targets = { "deploymentTargets.activeTargets.kind": "kind" };

    expect(checksum({})).toBeUndefined();
    expect(checksum(targets)).toMatch(/^[0-9a-f]{16}$/);
    expect(checksum(targets)).toBe(checksum(targets));
    expect(checksum({ "deploymentTargets.activeTargets.kind": "other" })).not.toBe(checksum(targets));
    expect(checksum({ ...targets, "gatewayValues.runtimeClassName": "runc" })).not.toBe(checksum(targets));
  });

  it("leaves account retirement to the product chart", () => {
    const platform = findDoc(helmTemplate(), "Deployment", "glm-controller") ?? "";
    expect(platform).not.toContain("PROJECT_HOSTING_RETIREMENT_URL");
    expect(platform).not.toContain("project-hosting-retirement");
  });
  it("names the GCS blob bucket only for a GCS backend and refuses a GCS backend without one", () => {
    const gcs = findDoc(helmTemplate({ "global.blobStoreBackend": "gcs", "global.blobStore.gcsBucket": "blobs.example" }), "Deployment", "glm-controller");
    expect(gcs).toMatch(/name: BLOB_GCS_BUCKET\s+value: "blobs\.example"/);
    expect(() => helmTemplate({ "global.blobStoreBackend": "gcs" })).toThrow("global.blobStore.gcsBucket is required");
    expect(findDoc(helmTemplate(), "Deployment", "glm-controller")).not.toContain("BLOB_GCS_BUCKET");
  });

  it("gives the controller the provisioning service URL and a projected token for its audience only when a URL is set", () => {
    const off = findDoc(helmTemplate(), "Deployment", "glm-controller") ?? "";
    expect(off).not.toContain("PROVISIONING_SERVICE");
    expect(off).not.toContain("provisioning-service-token");

    const on = parse(findDoc(helmTemplate({ "provisioningService.url": "http://provisioning-service.octogee-test.svc.cluster.local:8080" }), "Deployment", "glm-controller") ?? "");
    const pod = on.spec.template.spec;
    const env = Object.fromEntries(pod.containers[0].env.map((entry: { name: string; value?: string }) => [entry.name, entry.value]));
    expect(env.PROVISIONING_SERVICE_URL).toBe("http://provisioning-service.octogee-test.svc.cluster.local:8080");
    expect(env.PROVISIONING_SERVICE_TOKEN_PATH).toBe("/var/run/secrets/provisioning-service/token");
    expect(pod.containers[0].volumeMounts).toContainEqual({ name: "provisioning-service-token", mountPath: "/var/run/secrets/provisioning-service", readOnly: true });
    expect(pod.volumes).toContainEqual({
      name: "provisioning-service-token",
      projected: { sources: [{ serviceAccountToken: { path: "token", audience: "provisioning-service", expirationSeconds: 3600 } }] },
    });
  });

  it("passes OIDC identity, placeholder email domain, and deploymentTargetsPath only when set", () => {
    const off = findDoc(helmTemplate(), "Deployment", "glm-controller") ?? "";
    expect(off).not.toContain("FLEET_OIDC_ISSUER");
    expect(off).not.toContain("FLEET_OIDC_AUDIENCE");
    expect(off).not.toContain("FLEET_OIDC_JWKS_URI");
    expect(off).not.toContain("OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN");
    expect(off).not.toContain("OCTOGEE_DEPLOYMENT_TARGETS");

    const on = parse(findDoc(helmTemplate({
      "oidc.issuer": "https://idp.example/tenant",
      "oidc.audience": "fleet-admin",
      "oidc.jwksUri": "https://idp.example/.well-known/jwks.json",
      placeholderEmailDomain: "users.example",
      deploymentTargetsPath: "/etc/custom/deployment-targets.json",
    }), "Deployment", "glm-controller") ?? "");
    const env = Object.fromEntries(
      on.spec.template.spec.containers[0].env.map((entry: { name: string; value?: string }) => [entry.name, entry.value]),
    );
    expect(env.FLEET_OIDC_ISSUER).toBe("https://idp.example/tenant");
    expect(env.FLEET_OIDC_AUDIENCE).toBe("fleet-admin");
    expect(env.FLEET_OIDC_JWKS_URI).toBe("https://idp.example/.well-known/jwks.json");
    expect(env.OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN).toBe("users.example");
    expect(env.OCTOGEE_DEPLOYMENT_TARGETS).toBe("/etc/custom/deployment-targets.json");

    const both = parse(findDoc(helmTemplate({
      "deploymentTargets.activeTargets.kind": "kind",
      deploymentTargetsPath: "/etc/custom/deployment-targets.json",
    }), "Deployment", "glm-controller") ?? "");
    const targetEntries = both.spec.template.spec.containers[0].env.filter(
      (entry: { name: string }) => entry.name === "OCTOGEE_DEPLOYMENT_TARGETS",
    );
    expect(targetEntries).toEqual([
      { name: "OCTOGEE_DEPLOYMENT_TARGETS", value: "/etc/octogee/configuration/deployment-targets.json" },
    ]);
  });

  it("Role scopes PodSnapshotPolicy and PodSnapshotStorageConfig mutations to the chart-managed names for Helm upgrades", () => {
    const defaultRole = parse(findDoc(helmTemplate(), "Role", "glm-controller") ?? "") as {
      rules: Array<{ apiGroups: string[]; resources: string[]; resourceNames?: string[]; verbs: string[] }>;
    };
    const psRules = defaultRole.rules.filter((rule) =>
      rule.apiGroups.some((group) => group === "podsnapshot.gke.io"),
    );

    expect(psRules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotmanualtriggers", "podsnapshots"],
      verbs: ["get", "list", "watch", "create", "update", "patch", "delete"],
    });
    expect(psRules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotpolicies", "podsnapshotstorageconfigs"],
      verbs: ["create", "list", "watch"],
    });
    expect(psRules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotpolicies"],
      resourceNames: ["octogee-gateway-sleep-policy"],
      verbs: ["get", "update", "patch", "delete"],
    });
    expect(psRules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotstorageconfigs"],
      resourceNames: ["octogee-gateway-snapshots"],
      verbs: ["get", "update", "patch", "delete"],
    });

    const customRole = parse(findDoc(helmTemplate({
      "podSnapshots.policyName": "local-sleep-policy",
      "podSnapshots.storageConfigName": "local-snap-storage",
      "global.gatewayFleet.podSnapshots.policyName": "global-sleep-policy",
      "global.gatewayFleet.podSnapshots.storageConfigName": "global-snap-storage",
    }), "Role", "glm-controller") ?? "") as {
      rules: Array<{ apiGroups: string[]; resources: string[]; resourceNames?: string[]; verbs: string[] }>;
    };
    expect(customRole.rules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotpolicies"],
      resourceNames: ["global-sleep-policy"],
      verbs: ["get", "update", "patch", "delete"],
    });
    expect(customRole.rules).toContainEqual({
      apiGroups: ["podsnapshot.gke.io"],
      resources: ["podsnapshotstorageconfigs"],
      resourceNames: ["global-snap-storage"],
      verbs: ["get", "update", "patch", "delete"],
    });
  });

  it("renders a PodDisruptionBudget with minAvailable: 1 when replicaCount >= 2 and omits it at <= 1", () => {
    const defaultOut = helmTemplate();
    const pdb = findDoc(defaultOut, "PodDisruptionBudget", "glm-controller");
    expect(pdb).not.toBeNull();
    expect((parse(pdb!) as { spec: { minAvailable: number } }).spec.minAvailable).toBe(1);

    expect(findDoc(helmTemplate({ replicaCount: "1" }), "PodDisruptionBudget", "glm-controller")).toBeNull();
    expect(findDoc(helmTemplate({ replicaCount: "0" }), "PodDisruptionBudget", "glm-controller")).toBeNull();
  });
});
