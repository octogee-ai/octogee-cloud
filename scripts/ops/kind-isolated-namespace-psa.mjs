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
  while (Date.now() < deadline) {
    const res = dryRunPod(kubectlBase, deniedPod);
    if (res.status !== 0 && /ValidatingAdmissionPolicy|gateway namespace containers/i.test(res.stderr)) {
      return;
    }
    await new Promise((r) => setTimeout(r, 500));
  }
  throw new Error(`ValidatingAdmissionPolicy ${POLICY_NAME} did not start denying adversarial pods within 20s`);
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

  try {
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

    const sysAdminFixPermsPod = structuredClone(sharedPod);
    sysAdminFixPermsPod.metadata.name = "psa-deny-fix-perms-sys-admin";
    sysAdminFixPermsPod.spec.initContainers[0].securityContext.capabilities.add.push("SYS_ADMIN");

    const hostPathPod = structuredClone(sharedPod);
    hostPathPod.metadata.name = "psa-deny-hostpath";
    hostPathPod.spec.volumes.push({ name: "host-escape", hostPath: { path: "/etc" } });

    for (const denied of [rootGatewayPod, rogueInitPod, sysAdminFixPermsPod, hostPathPod]) {
      const res = dryRunPod(kubectlBase, denied);
      if (res.status === 0) {
        throw new Error(`Expected adversarial pod ${denied.metadata.name} to be denied in ${GATEWAY_NS}`);
      }
    }

    console.log(
      `Verified ${GATEWAY_NS} baseline PSA + ${POLICY_NAME}: admitted shared/isolated gateway pods and denied 4 adversarial pods`,
    );
  } finally {
    run(
      "kubectl",
      [...kubectlBase, "delete", "validatingadmissionpolicybinding", POLICY_NAME, "--ignore-not-found"],
      { allowFailure: true },
    );
    run(
      "kubectl",
      [...kubectlBase, "delete", "validatingadmissionpolicy", POLICY_NAME, "--ignore-not-found"],
      { allowFailure: true },
    );
    run(
      "kubectl",
      [...kubectlBase, "delete", "namespace", GATEWAY_NS, "--ignore-not-found", "--wait=false"],
      { allowFailure: true },
    );
  }
}

await main();
