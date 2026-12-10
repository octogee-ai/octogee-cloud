import { spawnSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

const KIND_SMOKE = "Kind smoke (.github/workflows/kind-smoke.yml)";
export const RELEASE_SMOKES = ["Kind smoke (amd64)", "Kind isolated gateway smoke (amd64)"];

export function kindSmokeRunTitle(sha) {
  return `Kind smoke at ${sha}`;
}

export function successfulKindSmokeRun(sha, runs, jobsOf) {
  if (!/^[a-f0-9]{40}$/.test(sha ?? "")) throw new Error(`A release commit is a full 40-character SHA, not ${sha}`);
  let latest;
  for (const run of runs.filter(candidate => candidate.displayTitle === kindSmokeRunTitle(sha))) {
    const jobs = jobsOf(run.databaseId);
    const smokes = RELEASE_SMOKES.map(name => ({ name, conclusion: jobs.find(job => job.name === name)?.conclusion || "not finished" }));
    if (smokes.every(smoke => smoke.conclusion === "success")) return run.databaseId;
    const results = smokes.map(smoke => `${smoke.name}: ${smoke.conclusion}`).join(", ");
    latest ??= `its latest run there, ${run.databaseId}, ended with ${results}`;
  }
  throw new Error(`${KIND_SMOKE} has no run for ${sha} where ${RELEASE_SMOKES.join(" and ")} passed: ${latest ?? "it has not run there"}. Tag a main commit whose kind smokes passed, or run Kind smoke with workflow_dispatch for ${sha}.`);
}

function githubJobs(repository) {
  return runId => {
    // eslint-disable-next-line sonarjs/no-os-command-from-path -- gh is the GitHub CLI on the Actions runner.
    const result = spawnSync("gh", ["run", "view", String(runId), "-R", repository, "--json", "jobs", "--jq", ".jobs"], { encoding: "utf8" });
    if (result.error) throw result.error;
    if (result.status !== 0) throw new Error(`gh run view ${runId} exited with ${result.status}: ${result.stderr.trim()}`);
    return JSON.parse(result.stdout);
  };
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const flags = Object.fromEntries(process.argv.slice(2).map(arg => arg.replace(/^--/, "").split("=")));
  try {
    const runs = JSON.parse(readFileSync(flags.runs, "utf8"));
    process.stdout.write(`${successfulKindSmokeRun(flags.sha, runs, githubJobs(flags.repository))}\n`);
  } catch (error) {
    process.stderr.write(`::error::${error.message}\n`);
    process.exit(1);
  }
}
