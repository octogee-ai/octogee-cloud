import { spawnSync } from "node:child_process";
import { setTimeout } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import { kindSmokeRunTitle } from "./release-runs.mjs";

const FULL_SHA = /^[a-f0-9]{40}$/;
export const RUNS_SEARCHED = 30;
export const KIND_SMOKE_RUNS_SEARCHED = 200;
const ATTEMPTS = 5;

class NoUsableBuild extends Error {}

export function manifestName(sha) {
  return `image-manifest-${sha}`;
}

export function previousBuild(candidate, runs, { isAncestor, hasManifest, hasPassedKindSmoke }) {
  if (!FULL_SHA.test(candidate ?? "")) throw new Error(`The candidate is a full 40-character SHA, not ${candidate}`);
  const skippedWithoutPassingKindSmoke = [];
  for (const run of runs) {
    if (run.headSha === candidate || !isAncestor(run.headSha, candidate)) continue;
    if (!hasPassedKindSmoke(run.headSha)) {
      skippedWithoutPassingKindSmoke.push(run.headSha);
      continue;
    }
    if (!hasManifest(run.databaseId, run.headSha)) {
      throw new Error(`Build main run ${run.databaseId} published ${run.headSha} before ${candidate}, but its ${manifestName(run.headSha)} artifact has expired or is missing`);
    }
    return { sha: run.headSha, runId: run.databaseId };
  }
  if (skippedWithoutPassingKindSmoke.length > 0) {
    throw new NoUsableBuild(
      `None of the last ${runs.length} successful Build main push runs published a commit before ${candidate} with a passing Kind smoke run ` +
      `(skipped ${skippedWithoutPassingKindSmoke.join(", ")}). Wait for Kind smoke to pass on a previous main commit or run Kind smoke with workflow_dispatch.`,
    );
  }
  throw new NoUsableBuild(`None of the last ${runs.length} successful Build main push runs published a commit before ${candidate}`);
}

function gh(args) {
  // eslint-disable-next-line sonarjs/no-os-command-from-path -- gh is the GitHub CLI on the Actions runner.
  const result = spawnSync("gh", args, { encoding: "utf8" });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error(`gh ${args.join(" ")} exited with ${result.status}: ${result.stderr.trim()}`);
  return result.stdout.trim();
}

function githubDependencies(repository) {
  let kindSmokeRuns;
  return {
    runs: () => JSON.parse(gh(["run", "list", "-R", repository, "--workflow=build-main.yml", "--event=push", "--branch=main",
      "--status=success", `--limit=${RUNS_SEARCHED}`, "--json", "databaseId,headSha"])),
    isAncestor: (sha, candidate) => gh(["api", `repos/${repository}/compare/${sha}...${candidate}`, "--jq", ".status"]) === "ahead",
    hasManifest: (runId, sha) => gh(["api", `repos/${repository}/actions/runs/${runId}/artifacts`, "--paginate", "--jq",
      `.artifacts[] | select(.name == "${manifestName(sha)}" and .expired == false) | .id`]) !== "",
    hasPassedKindSmoke: sha => {
      kindSmokeRuns ??= JSON.parse(gh(["run", "list", "-R", repository, "--workflow=kind-smoke.yml",
        `--limit=${KIND_SMOKE_RUNS_SEARCHED}`, "--json", "databaseId,displayTitle,status,conclusion"]));
      const title = kindSmokeRunTitle(sha);
      return kindSmokeRuns.some(run => run.displayTitle === title && run.status === "completed" && run.conclusion === "success");
    },
  };
}

async function search(repository, candidate, pause) {
  for (let attempt = 1; ; attempt++) {
    try {
      const github = githubDependencies(repository);
      return previousBuild(candidate, github.runs(), github);
    } catch (error) {
      if (!(error instanceof NoUsableBuild) || attempt === ATTEMPTS) throw error;
      process.stderr.write(`${error.message}\nGitHub can answer with an outdated list of runs. Asking again in ${pause} seconds.\n`);
      await setTimeout(pause * 1000);
    }
  }
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const { candidate, pause = "60", repository } = Object.fromEntries(process.argv.slice(2).map(arg => arg.replace(/^--/, "").split("=")));
  try {
    const { sha, runId } = await search(repository, candidate, Number(pause));
    process.stdout.write(`sha=${sha}\nrun-id=${runId}\n`);
  } catch (error) {
    process.stderr.write(`::error::${error.message}\n`);
    process.exit(1);
  }
}
