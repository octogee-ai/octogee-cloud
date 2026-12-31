import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

const matrix = JSON.parse(readFileSync(new URL("../../.github/check-packages.json", import.meta.url), "utf8"));
const services = new Set(["gateway-supervisor", "gateway-edge", "llm-broker", "platform-api", "fleet-controller", "provisioning-service", "npm-cache-proxy", "gateway-router", "mattermost-callback-router", "vm-gateway-agent"]);
const scopedExtras = new Map([
  ["desktop", ["gateway-supervisor", "vm-gateway-agent", "vm-systemd", "fleet-controller"]],
  ["charts", ["gateway-edge", "fleet-controller"]],
  ["terraform", []],
  ["vm-bridge", []],
]);
const repositoryChecks = new Set(["scripts", "scripts-installer", "scripts-operator", "scripts-smoke", "release-artifacts"]);
const documentation = /^(?:docs\/.*\.md|(?:README|AGENTS|CONTRIBUTING|SHIP|SECURITY|CODE_OF_CONDUCT)\.md)$/;

export function checkPackages(paths, full = false) {
  if (full || paths.length === 0) return matrix;
  const changed = new Set();
  for (const path of paths) {
    if (documentation.test(path)) continue;
    const [component, folder] = path.split("/");
    if (/(?:^|\/)(?:package(?:-lock)?\.json|pnpm-(?:lock|workspace)\.yaml)$/.test(path)) return matrix;
    if (services.has(component)) {
      changed.add(component);
      // The platform API consumes the broker HTTP contract.
      if (component === "llm-broker") changed.add("platform-api");
      // The PostgreSQL jobs declare which Go modules they exercise, including
      // the supervisor scheduler and state pin-roll checks in fleet-other.
      if (folder === "go") changed.add(`${component}/go`);
      continue;
    }
    const extra = scopedExtras.get(component);
    if (!extra) return matrix;
    for (const target of extra) changed.add(target);
  }
  return {
    include: matrix.include.filter(job => repositoryChecks.has(job.name)
      || job.installs.split(/\s+/).some(component => changed.has(component))),
  };
}

function pullRequestChecks(head) {
  // Compare the tested merge with its actual base. The event base can lag behind main.
  const parents = execFileSync("/usr/bin/git", ["show", "-s", "--format=%P", "HEAD"], { encoding: "utf8" }).trim().split(" ");
  if (parents.length !== 2 || parents[1] !== head) return matrix;
  let paths;
  try {
    paths = execFileSync("/usr/bin/git", ["diff", "--name-only", "--no-renames", "-z", parents[0], "HEAD", "--"], {
      encoding: "utf8", maxBuffer: 32 * 1024 * 1024,
    });
  } catch (error) {
    // Never select a subset from a truncated diff.
    if (error.code === "ENOBUFS") return matrix;
    throw error;
  }
  return checkPackages(paths.split("\0").filter(Boolean));
}

export function packageCommand(name) {
  const job = matrix.include.find(job => job.name === name);
  if (!job) throw new Error(`Unknown package check: ${name}`);
  return job.run;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const input = process.argv[2];
  if (!input) throw new Error("Usage: check-packages.mjs <NUL-delimited-paths-file>|--pull-request <head>|--full|--run <name>");
  if (input === "--run") {
    execFileSync("/bin/bash", ["--noprofile", "--norc", "-eo", "pipefail", "-c", packageCommand(process.argv[3])], { stdio: "inherit" });
  } else if (input === "--pull-request") {
    console.log(JSON.stringify(pullRequestChecks(process.argv[3])));
  } else {
    const full = input === "--full";
    const paths = full ? [] : readFileSync(input, "utf8").split("\0").filter(Boolean);
    console.log(JSON.stringify(checkPackages(paths, full)));
  }
}
