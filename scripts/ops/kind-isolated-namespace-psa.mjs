#!/usr/bin/env node
import { spawnSync } from "node:child_process";
import { basename, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const ROOT = resolve(fileURLToPath(new URL("../..", import.meta.url)));
const CONTROL_NS = "octogee-local";
const GATEWAY_NS = `${CONTROL_NS}-gateways`;
const POLICY_NAME = `octogee-gateway-namespace-psa-${CONTROL_NS}`;
const ADMISSION_KINDS = new Set([
  "Namespace",
  "ServiceAccount",
  "ValidatingAdmissionPolicy",
  "ValidatingAdmissionPolicyBinding",
]);

function parseStateArg(argv) {
  const flag = argv.find((arg) => arg.startsWith("--state="));
  if (!flag || flag.length <= 8) {
    throw new Error("Usage: kind-isolated-namespace-psa.mjs --state=DIR");
  }
  return resolve(flag.slice(8));
}

function run(cmd, args, { input, allowFailure = false } = {}) {
  const result = spawnSync(cmd, args, {
    encoding: "utf8",
    input,
    maxBuffer: 32 * 1024 * 1024,
  });
  if (!allowFailure && result.status !== 0) {
    throw new Error(
      `${cmd} ${args.join(" ")} failed (exit ${result.status}):\n${result.stderr || result.stdout}`,
    );
  }
  return result;
}

function parseJsonStream(text) {
  const docs = [];
  let depth = 0;
  let inString = false;
  let escaped = false;
  let start = -1;
  for (let i = 0; i < text.length; i += 1) {
    const ch = text[i];
    if (inString) {
      if (escaped) escaped = false;
      else if (ch === "\\") escaped = true;
      else if (ch === "\"") inString = false;
      continue;
    }
    if (ch === "\"") {
      inString = true;
    } else if (ch === "{") {
      if (depth === 0) start = i;
      depth += 1;
    } else if (ch === "}") {
      depth -= 1;
      if (depth === 0 && start !== -1) {
        docs.push(JSON.parse(text.slice(start, i + 1)));
        start = -1;
      }
    }
  }
  return docs;
}

function parseYamlDocs(kubectlBase, yaml) {
  const raw = run("kubectl", [...kubectlBase, "create", "--dry-run=client", "-o", "json", "-f", "-"], {
    input: yaml,
  }).stdout;
  return parseJsonStream(raw).flatMap((doc) => (doc.kind === "List" ? doc.items : [doc]));
}

function renderGatewayPod(kubectlBase, profile, name) {
  const yaml = run("helm", [
    "template",
    `octogee-gw-${name}`,
    join(ROOT, "charts/octogee-gateway"),
    "--namespace",
    GATEWAY_NS,
    "--set",
    `gatewayId=${name}`,
    "--set",
    `profile=${profile}`,
    "--set",
    "image.repository=example.invalid/octogee-gateway",
    "--set",
    "image.tag=test",
    "--set",
    "gatewayEdge.image.repository=example.invalid/gateway-edge",
    "--set",
    "gatewayEdge.image.tag=test",
    "--set",
    "gatewayEdge.publicAppOrigins[0]=http://localhost:4322",
    "--set",
    "runtimeClassName=",
    "--set",
    "env.mmInternalUrl=http://mattermost.octogee-local.svc.cluster.local:8065",
    "--set",
    "env.mmSiteUrl=http://mattermost.octogee-local.svc.cluster.local:8065",
  ]).stdout;
  const docs = parseYamlDocs(kubectlBase, yaml);
  const deployment = docs.find((d) => d.kind === "Deployment");
  if (!deployment) throw new Error(`No Deployment rendered for profile=${profile}`);
  const spec = structuredClone(deployment.spec.template.spec);
  spec.serviceAccountName = "octogee-gateway";
  return {
    apiVersion: "v1",
    kind: "Pod",
    metadata: { name: `psa-check-${name}`, namespace: GATEWAY_NS },
    spec,
  };
}

function dryRunPod(kubectlBase, pod) {
  return run(
    "kubectl",
    [...kubectlBase, "create", "--dry-run=server", "-f", "-"],
    { input: JSON.stringify(pod), allowFailure: true },
  );
}

async function waitForPolicyActive(kubectlBase, deniedPod) {
  const deadline = Date.now() + 20_000;
  let lastStderr = "";
  while (Date.now() < deadline) {
    const res = dryRunPod(kubectlBase, deniedPod);
    lastStderr = res.stderr || res.stdout || "";
    if (res.status !== 0 && /ValidatingAdmissionPolicy|gateway namespace containers/i.test(res.stderr)) {
      return;
    }
    await new Promise((r) => setTimeout(r, 500));
  }
  throw new Error(
    `ValidatingAdmissionPolicy ${POLICY_NAME} did not start denying adversarial pods within 20s (last output: ${lastStderr.trim()})`,
  );
}

async function main() {
  const state = parseStateArg(process.argv.slice(2));
  const kubectlBase = [
    `--kubeconfig=${join(state, "kubeconfig")}`,
    `--context=kind-${basename(state)}`,
  ];

  const umbrellaYaml = run("helm", [
    "template",
    "octogee",
    join(ROOT, "charts/octogee"),
    "-s",
    "templates/gateway-namespace.yaml",
    "-f",
    join(ROOT, "scripts/ops/kind/values.yaml"),
    "-f",
    join(state, "images.yaml"),
    "--namespace",
    CONTROL_NS,
    "--set",
    "global.gatewayFleet.isolatedNamespace.enabled=true",
    "--set",
    "projectRunner.apiServerEgressCidrs[0]=172.16.0.1/32",
    "--set",
    "networkPolicy.serviceCidr=10.96.0.0/12",
    "--set",
    "networkPolicy.nodeLocalDnsCidr=169.254.20.10/32",
  ]).stdout;

  const admissionDocs = parseYamlDocs(kubectlBase, umbrellaYaml).filter((doc) => {
    if (!ADMISSION_KINDS.has(doc.kind)) return false;
    if (doc.kind === "Namespace") return doc.metadata?.name === GATEWAY_NS;
    if (doc.kind === "ServiceAccount") {
      return doc.metadata?.namespace === GATEWAY_NS && doc.metadata?.name === "octogee-gateway";
    }
    return doc.metadata?.name === POLICY_NAME;
  });

  if (admissionDocs.length !== 4) {
    throw new Error(
      `Expected 4 admission resources (Namespace, ServiceAccount, ValidatingAdmissionPolicy, ValidatingAdmissionPolicyBinding); got ${admissionDocs.map((d) => `${d.kind}/${d.metadata?.name}`).join(", ")}`,
    );
  }

  const resourceExists = (kind, name, namespace) =>
    run(
      "kubectl",
      [...kubectlBase, "get", kind, name, ...(namespace ? ["-n", namespace] : []), "--ignore-not-found", "-o", "name"],
    ).stdout.trim().length > 0;

  const preexisting = {
    namespace: resourceExists("namespace", GATEWAY_NS),
    policy: resourceExists("validatingadmissionpolicy", POLICY_NAME),
    binding: resourceExists("validatingadmissionpolicybinding", POLICY_NAME),
  };
  if (preexisting.namespace || preexisting.policy || preexisting.binding) {
    throw new Error(
      `Refusing to overwrite pre-existing isolated gateway admission resources: ${JSON.stringify(preexisting)}`,
    );
  }

  let createdResources = false;
  let ephemeralTestPodCreated = false;
  let primaryError = null;
  const teardownErrors = [];
  try {
    createdResources = true;
    run("kubectl", [...kubectlBase, "apply", "-f", "-"], {
      input: JSON.stringify({ apiVersion: "v1", kind: "List", items: admissionDocs }),
    });

    const sharedPod = renderGatewayPod(kubectlBase, "standard", "shared");
    const isolatedPod = renderGatewayPod(kubectlBase, "isolated", "isolated");

    const rootGatewayPod = structuredClone(sharedPod);
    rootGatewayPod.metadata.name = "psa-deny-root-gateway";
    rootGatewayPod.spec.containers[0].securityContext.runAsNonRoot = false;
    rootGatewayPod.spec.containers[0].securityContext.runAsUser = 0;

    await waitForPolicyActive(kubectlBase, rootGatewayPod);

    for (const allowed of [sharedPod, isolatedPod]) {
      const res = dryRunPod(kubectlBase, allowed);
      if (res.status !== 0) {
        throw new Error(`Expected ${allowed.metadata.name} to be admitted in ${GATEWAY_NS}:\n${res.stderr}`);
      }
    }

    const rogueInitPod = structuredClone(sharedPod);
    rogueInitPod.metadata.name = "psa-deny-rogue-init";
    rogueInitPod.spec.initContainers.push({
      ...structuredClone(rogueInitPod.spec.initContainers[0]),
      name: "rogue-init",
    });

    const sidecarFixPermsPod = structuredClone(sharedPod);
    sidecarFixPermsPod.metadata.name = "psa-deny-fix-perms-sidecar";
    sidecarFixPermsPod.spec.initContainers[0].restartPolicy = "Always";

    const dacOverrideFixPermsPod = structuredClone(sharedPod);
    dacOverrideFixPermsPod.metadata.name = "psa-deny-fix-perms-dac-override";
    dacOverrideFixPermsPod.spec.initContainers[0].securityContext.capabilities.add.push("DAC_OVERRIDE");

    const nfsVolumePod = structuredClone(sharedPod);
    nfsVolumePod.metadata.name = "psa-deny-nfs-volume";
    nfsVolumePod.spec.volumes.push({ name: "nfs-escape", nfs: { server: "127.0.0.1", path: "/" } });

    const deniedCases = [
      { pod: rootGatewayPod, expected: /gateway namespace containers must satisfy Restricted Pod Security Standard/i },
      { pod: rogueInitPod, expected: /gateway namespace initContainers must satisfy Restricted PSA/i },
      { pod: sidecarFixPermsPod, expected: /gateway namespace initContainers must satisfy Restricted PSA/i },
      { pod: dacOverrideFixPermsPod, expected: /gateway namespace initContainers must satisfy Restricted PSA/i },
      { pod: nfsVolumePod, expected: /gateway namespace pods may only use Restricted Pod Security Standard volume types/i },
    ];

    for (const { pod, expected } of deniedCases) {
      const res = dryRunPod(kubectlBase, pod);
      if (res.status === 0) {
        throw new Error(`Expected adversarial pod ${pod.metadata.name} to be denied in ${GATEWAY_NS}`);
      }
      if (!expected.test(res.stderr)) {
        throw new Error(
          `Adversarial pod ${pod.metadata.name} failed for an unexpected reason (expected ${expected}):\n${res.stderr}`,
        );
      }
    }

    // Verify pods/ephemeralcontainers subresource is also enforced by the ValidatingAdmissionPolicy.
    const probePod = {
      apiVersion: "v1",
      kind: "Pod",
      metadata: { name: "psa-ephemeral-probe", namespace: GATEWAY_NS },
      spec: {
        serviceAccountName: "octogee-gateway",
        automountServiceAccountToken: false,
        restartPolicy: "Never",
        securityContext: {
          runAsNonRoot: true,
          runAsUser: 1000,
          runAsGroup: 1000,
          seccompProfile: { type: "RuntimeDefault" },
        },
        containers: [
          {
            name: "pause",
            image: "registry.k8s.io/pause:3.10",
            securityContext: {
              allowPrivilegeEscalation: false,
              readOnlyRootFilesystem: true,
              capabilities: { drop: ["ALL"] },
            },
          },
        ],
      },
    };
    run("kubectl", [...kubectlBase, "create", "-f", "-"], { input: JSON.stringify(probePod) });
    ephemeralTestPodCreated = true;

    const badEphemeralPatch = {
      spec: {
        ephemeralContainers: [
          {
            name: "root-debug",
            image: "registry.k8s.io/pause:3.10",
            securityContext: {
              runAsUser: 0,
              runAsNonRoot: false,
              allowPrivilegeEscalation: false,
              capabilities: { drop: ["ALL"] },
            },
          },
        ],
      },
    };
    const ephemRes = run(
      "kubectl",
      [
        ...kubectlBase,
        "patch",
        "pod",
        "psa-ephemeral-probe",
        "-n",
        GATEWAY_NS,
        "--subresource=ephemeralcontainers",
        "--dry-run=server",
        "--type=strategic",
        "-p",
        JSON.stringify(badEphemeralPatch),
      ],
      { allowFailure: true },
    );
    if (ephemRes.status === 0) {
      throw new Error("Expected noncompliant ephemeral container on pods/ephemeralcontainers to be denied");
    }
    if (!/gateway namespace ephemeral containers must satisfy Restricted Pod Security Standard/i.test(ephemRes.stderr)) {
      throw new Error(
        `Noncompliant ephemeral container failed for an unexpected reason:\n${ephemRes.stderr}`,
      );
    }

    console.log(
      `Verified ${GATEWAY_NS} baseline PSA + ${POLICY_NAME}: admitted shared/isolated gateway pods and denied 5 adversarial pods + noncompliant pods/ephemeralcontainers`,
    );
  } catch (error) {
    primaryError = error;
    throw error;
  } finally {
    const cleanup = (args) => {
      const res = run("kubectl", [...kubectlBase, ...args], { allowFailure: true });
      if (res.status !== 0) {
        teardownErrors.push(`kubectl ${args.join(" ")}: ${(res.stderr || res.stdout || "").trim()}`);
      }
    };
    if (ephemeralTestPodCreated) {
      cleanup(["delete", "pod", "psa-ephemeral-probe", "-n", GATEWAY_NS, "--ignore-not-found", "--force", "--grace-period=0"]);
    }
    if (createdResources) {
      cleanup(["delete", "validatingadmissionpolicybinding", POLICY_NAME, "--ignore-not-found"]);
      cleanup(["delete", "validatingadmissionpolicy", POLICY_NAME, "--ignore-not-found"]);
      cleanup(["delete", "namespace", GATEWAY_NS, "--ignore-not-found", "--wait=true", "--timeout=120s"]);
    }
    if (teardownErrors.length > 0 && primaryError) {
      console.error(`Teardown also failed:\n${teardownErrors.join("\n")}`);
    }
  }
  if (teardownErrors.length > 0) {
    throw new Error(`Teardown failed:\n${teardownErrors.join("\n")}`);
  }
}

await main();
