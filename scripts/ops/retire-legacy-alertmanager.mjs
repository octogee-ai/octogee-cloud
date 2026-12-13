import { spawnSync } from "node:child_process";
import { realpathSync } from "node:fs";
import { pathToFileURL } from "node:url";
import { isDeepStrictEqual } from "node:util";
import { activeDeploymentTargetSettings } from "@octogee/core/deployment-environment";

const legacy = { configSecret: { name: "alertmanager", key: "alertmanager.yaml" } };
const requiredPolicies = [
  "Octogee workload critical", "Octogee workload warning", "Octogee gateway runtime degraded",
];

function runCommand(program, args) {
  const result = spawnSync(program, args, { encoding: "utf8", timeout: 30_000, maxBuffer: 4_194_304 });
  if (result.status !== 0) throw new Error(program + " failed during " + args[0]);
  return result.stdout;
}

function verifyRoutes(project, run) {
  const policies = JSON.parse(run("gcloud", ["monitoring", "policies", "list", "--project=" + project,
    "--format=json(displayName,enabled,notificationChannels)"]));
  const channels = JSON.parse(run("gcloud", ["beta", "monitoring", "channels", "list", "--project=" + project,
    "--format=json(name,type,enabled,verificationStatus)"]));
  for (const name of requiredPolicies) {
    const matches = policies.filter(policy => policy.displayName === name);
    if (matches.length !== 1 || matches[0].enabled !== true) throw new Error("Expected one enabled policy for " + name);
    const destinations = channels.filter(channel => matches[0].notificationChannels?.includes(channel.name) &&
      channel.enabled === true && channel.verificationStatus !== "UNVERIFIED");
    for (const type of ["email", "sms", "pubsub"]) {
      if (!destinations.some(channel => channel.type === type && (type !== "sms" || channel.verificationStatus === "VERIFIED"))) {
        throw new Error("No active " + type + " destination for " + name);
      }
    }
  }
}

// The selector alone cannot distinguish the placeholder from a configured receiver.
// Require a recent failed notification on this cluster and never print the raw logs.
export function retireLegacyAlertmanager(target, args, run = runCommand) {
  if (args.length && (args.length !== 1 || args[0] !== "--apply")) {
    throw new Error("Usage: node scripts/ops/retire-legacy-alertmanager.mjs [--apply]");
  }
  if (target.lifecycle !== "active" || target.name !== "prod" || !target.kubeContext || !target.clusterProjectId) {
    throw new Error("An active PROD target is required");
  }
  const context = ["--context", target.kubeContext];
  const resource = ["operatorconfig", "config", "-n", "gmp-public", ...context];
  const read = () => JSON.parse(run("kubectl", ["get", ...resource, "-o", "json"]));
  const config = read();
  if (!config.managedAlertmanager?.configSecret) return "No managed Alertmanager selector to remove.";
  if (!isDeepStrictEqual(config.managedAlertmanager, legacy) || !config.metadata?.resourceVersion) {
    throw new Error("Refusing to detach an unrecognized managed Alertmanager configuration");
  }
  verifyRoutes(target.clusterProjectId, run);
  const logs = run("kubectl", ["logs", "statefulset/alertmanager", "-n", "gke-gmp-system", ...context,
    "-c", "alertmanager", "--since=1h", "--tail=500"]);
  if (!logs.split("\n").some(line => line.includes("discord-ops/discord") && line.includes("discord.invalid"))) {
    throw new Error("No recent evidence of the legacy Discord placeholder");
  }
  if (!args.length) return "Dry run passed. Replacement policies and channels are enabled. Would detach the legacy selector.";
  const patch = [
    { op: "test", path: "/metadata/resourceVersion", value: config.metadata.resourceVersion },
    { op: "test", path: "/managedAlertmanager", value: legacy },
    { op: "remove", path: "/managedAlertmanager" },
  ];
  run("kubectl", ["patch", ...resource, "--type=json", "-p", JSON.stringify(patch)]);
  if (read().managedAlertmanager?.configSecret) throw new Error("Selector still present after patch");
  return "Legacy Alertmanager selector detached. The Secret is unchanged.";
}

if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) {
  console.log(retireLegacyAlertmanager(activeDeploymentTargetSettings("prod"), process.argv.slice(2)));
}
