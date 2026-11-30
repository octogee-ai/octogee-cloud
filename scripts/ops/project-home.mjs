#!/usr/bin/env node
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";

const [kubeconfig, namespace, ...extra] = process.argv.slice(2);
if (!kubeconfig || !namespace || extra.length) {
  console.error("Usage: node scripts/ops/project-home.mjs <kubeconfig> <namespace>");
  process.exit(2);
}

const services = [
  ["octogee-api", 3001],
  ["mattermost", 8065],
  ["octogee-gitea-http", 3000],
];
const children = [];
const listening = new Set();
let stopping = false;

function stop(code) {
  if (stopping) return;
  stopping = true;
  process.exitCode = code;
  for (const child of children) child.kill();
}

process.on("SIGINT", () => stop(0));
process.on("SIGTERM", () => stop(0));
for (const [service, port] of services) {
  // eslint-disable-next-line sonarjs/no-os-command-from-path -- Use the cluster operator's installed kubectl.
  const child = spawn("kubectl", [
    "--kubeconfig", kubeconfig, "-n", namespace, "port-forward", "--address=127.0.0.1",
    `svc/${service}`, `${port}:${port}`,
  ], { stdio: ["ignore", "pipe", "inherit"] });
  children.push(child);
  createInterface({ input: child.stdout }).on("line", line => {
    if (!line.startsWith(`Forwarding from 127.0.0.1:${port} ->`) || listening.has(service)) return;
    listening.add(service);
    if (listening.size === services.length) {
      console.log("Open http://localhost:3001/project-home/ and sign in with your Mattermost account. Press Ctrl-C to close the forwards.");
    }
  });
  child.on("error", error => {
    console.error(`Could not start the ${service} port-forward: ${error.message}`);
    stop(1);
  });
  child.on("exit", () => {
    if (stopping) return;
    console.error(`The ${service} port-forward closed. Restart this command to reconnect.`);
    stop(1);
  });
}
