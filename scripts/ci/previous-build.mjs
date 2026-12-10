import { spawnSync } from "node:child_process";
import { pathToFileURL } from "node:url";

const FULL_SHA = /^[a-f0-9]{40}$/;
export const RUNS_SEARCHED = 30;

export function manifestName(sha) {
  return `image-manifest-${sha}`;
}

export function previousBuild(candidate, runs, { isAncestor, hasManifest }) {
  if (!FULL_SHA.test(candidate ?? "")) throw new Error(`The candidate is a full 40-character SHA, not ${candidate}`);
  for (const run of runs) {
    if (run.headSha === candidate || !isAncestor(run.headSha, candidate)) continue;
    if (!hasManifest(run.databaseId, run.headSha)) {
      throw new Error(`Build main run ${run.databaseId} published ${run.headSha} before ${candidate}, but its ${manifestName(run.headSha)} artifact has expired or is missing`);
    }
    return { sha: run.headSha, runId: run.databaseId };
  }
  throw new Error(`None of the last ${runs.length} successful Build main push runs published a commit before ${candidate}`);
}

function gh(args) {
  // eslint-disable-next-line sonarjs/no-os-command-from-path -- gh is the GitHub CLI on the Actions runner.
  const result = spawnSync("gh", args, { encoding: "utf8" });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error(`gh ${args.join(" ")} exited with ${result.status}: ${result.stderr.trim()}`);
  return result.stdout.trim();
}

function githubDependencies(repository) {
  return {
    runs: () => JSON.parse(gh(["run", "list", "-R", repository, "--workflow=build-main.yml", "--event=push", "--branch=main",
      "--status=success", `--limit=${RUNS_SEARCHED}`, "--json", "databaseId,headSha"])),
    isAncestor: (sha, candidate) => gh(["api", `repos/${repository}/compare/${sha}...${candidate}`, "--jq", ".status"]) === "ahead",
    hasManifest: (runId, sha) => gh(["api", `repos/${repository}/actions/runs/${runId}/artifacts`, "--paginate", "--jq",
      `.artifacts[] | select(.name == "${manifestName(sha)}" and .expired == false) | .id`]) !== "",
  };
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const flags = Object.fromEntries(process.argv.slice(2).map(arg => arg.replace(/^--/, "").split("=")));
  try {
    const github = githubDependencies(flags.repository);
    const { sha, runId } = previousBuild(flags.candidate, github.runs(), github);
    process.stdout.write(`sha=${sha}\nrun-id=${runId}\n`);
  } catch (error) {
    process.stderr.write(`::error::${error.message}\n`);
    process.exit(1);
  }
}
