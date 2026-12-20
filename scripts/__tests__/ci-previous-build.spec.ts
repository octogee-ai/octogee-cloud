import { spawnSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { previousBuild } from "../ci/previous-build.mjs";
import { kindSmokeRunTitle } from "../ci/release-runs.mjs";

const root = fileURLToPath(new URL("../..", import.meta.url));
const candidate = "c".repeat(40);
const parent = "b".repeat(40);
const older = "a".repeat(40);
const later = "d".repeat(40);
const run = (databaseId: number, headSha: string) => ({ databaseId, headSha });

type KindSmokeRun = {
  databaseId: number;
  displayTitle: string;
  headSha?: string;
  event?: string;
  status: string;
  conclusion: string;
};

const smokeRun = (
  databaseId: number,
  title: string,
  conclusion: string,
  overrides: Partial<KindSmokeRun> = {},
): KindSmokeRun => ({
  databaseId,
  displayTitle: title,
  status: "completed",
  conclusion,
  ...overrides,
});

function github(ancestors: string[], manifests: number[], passedKindSmoke: string[] = ancestors) {
  const asked: string[] = [];
  return {
    asked,
    isAncestor: (sha: string, of: string) => {
      asked.push(sha);
      expect(of).toBe(candidate);
      return ancestors.includes(sha);
    },
    hasManifest: (runId: number) => manifests.includes(runId),
    hasPassedKindSmoke: (sha: string) => passedKindSmoke.includes(sha),
  };
}

function runPreviousBuildCli({
  buildRuns,
  kindSmokeRuns,
  ancestors,
  manifests,
}: {
  buildRuns: { databaseId: number; headSha: string }[];
  kindSmokeRuns: KindSmokeRun[];
  ancestors: string[];
  manifests: number[];
}) {
  const dir = mkdtempSync(join(tmpdir(), "previous-build-"));
  const fixture = JSON.stringify({ candidate, buildRuns, kindSmokeRuns, ancestors, manifests });
  const stubGh = `#!${process.execPath}
const fixture = ${fixture};
const args = process.argv.slice(2);
if (args[0] === "run" && args[1] === "list") {
  const workflow = args.find(arg => arg.startsWith("--workflow="));
  if (workflow === "--workflow=build-main.yml") {
    process.stdout.write(JSON.stringify(fixture.buildRuns));
    process.exit(0);
  }
  if (workflow === "--workflow=kind-smoke.yml") {
    process.stdout.write(JSON.stringify(fixture.kindSmokeRuns));
    process.exit(0);
  }
}
if (args[0] === "api") {
  const endpoint = args[1] ?? "";
  const compare = endpoint.match(/^repos\\/[^/]+\\/[^/]+\\/compare\\/([a-f0-9]+)\\.\\.\\.([a-f0-9]+)$/);
  if (compare) {
    const [, sha, of] = compare;
    const status = of === fixture.candidate && fixture.ancestors.includes(sha) ? "ahead" : "behind";
    process.stdout.write(status);
    process.exit(0);
  }
  const artifacts = endpoint.match(/^repos\\/[^/]+\\/[^/]+\\/actions\\/runs\\/(\\d+)\\/artifacts$/);
  if (artifacts) {
    const runId = Number(artifacts[1]);
    if (fixture.manifests.includes(runId)) process.stdout.write("123\\n");
    process.exit(0);
  }
}
process.stderr.write("unexpected gh invocation: " + args.join(" ") + "\\n");
process.exit(2);
`;
  try {
    writeFileSync(join(dir, "gh"), stubGh, { mode: 0o755 });
    return spawnSync(
      process.execPath,
      ["scripts/ci/previous-build.mjs", "--repository=example/platform", `--candidate=${candidate}`],
      { cwd: root, encoding: "utf8", env: { ...process.env, PATH: `${dir}:${process.env.PATH}` } },
    );
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

describe("the previous build for the upgrade smoke", () => {
  it("takes the newest successful Build main run of a commit before the candidate", () => {
    const deps = github([parent, older], [2, 1]);

    expect(previousBuild(candidate, [run(4, later), run(3, candidate), run(2, parent), run(1, older)], deps))
      .toEqual({ sha: parent, runId: 2 });
    expect(deps.asked).toEqual([later, parent]);
  });

  it("fails naming the run when the newest earlier build's image manifest is gone, rather than reaching further back", () => {
    expect(() => previousBuild(candidate, [run(2, parent), run(1, older)], github([parent, older], [1])))
      .toThrow(`Build main run 2 published ${parent} before ${candidate}, but its image-manifest-${parent} artifact has expired or is missing`);
  });

  it("fails when no listed run published a commit before the candidate", () => {
    expect(() => previousBuild(candidate, [run(3, candidate), run(4, later)], github([], [])))
      .toThrow(`None of the last 2 successful Build main push runs published a commit before ${candidate}`);
  });

  it("needs a full candidate SHA", () => {
    expect(() => previousBuild("ccccccc", [], github([], []))).toThrow("The candidate is a full 40-character SHA, not ccccccc");
  });

  it("skips intermediate Build main commits whose Kind smoke failed, using run title rather than skewed headSha or Luna diagnostics", () => {
    const result = runPreviousBuildCli({
      buildRuns: [run(4, candidate), run(3, parent), run(2, older)],
      kindSmokeRuns: [
        smokeRun(32, `${kindSmokeRunTitle(parent)} (Luna diagnostic)`, "success", { headSha: parent }),
        smokeRun(31, kindSmokeRunTitle(parent), "failure", { headSha: candidate, event: "workflow_run" }),
        // Skewed headSha mimics GitHub setting workflow_run headSha to the branch HEAD (parent)
        // when the smoke actually tested older.
        smokeRun(30, kindSmokeRunTitle(older), "success", { headSha: parent, event: "workflow_run" }),
      ],
      ancestors: [parent, older],
      manifests: [2],
    });

    expect(result.status).toBe(0);
    expect(result.stdout).toBe(`sha=${older}\nrun-id=2\n`);
  });

  it("selects a Build main commit whose earlier Kind smoke failed when a later rerun succeeded", () => {
    const broken = "e".repeat(40);
    const result = runPreviousBuildCli({
      buildRuns: [run(4, broken), run(3, parent), run(2, older)],
      kindSmokeRuns: [
        smokeRun(41, kindSmokeRunTitle(broken), "failure", { headSha: candidate, event: "workflow_run" }),
        smokeRun(32, kindSmokeRunTitle(parent), "success", { headSha: candidate, event: "workflow_dispatch" }),
        smokeRun(31, kindSmokeRunTitle(parent), "failure", { headSha: parent, event: "workflow_run" }),
        smokeRun(21, kindSmokeRunTitle(older), "success", { headSha: older, event: "workflow_run" }),
      ],
      ancestors: [broken, parent, older],
      manifests: [4, 3, 2],
    });

    expect(result.status).toBe(0);
    expect(result.stdout).toBe(`sha=${parent}\nrun-id=3\n`);
  });

  it("fails loudly naming skipped commits when no prior Build main commit has a passing Kind smoke run", () => {
    const result = runPreviousBuildCli({
      buildRuns: [run(3, candidate), run(2, parent), run(1, older)],
      kindSmokeRuns: [
        smokeRun(21, kindSmokeRunTitle(parent), "failure"),
        smokeRun(12, kindSmokeRunTitle(older), "", { status: "in_progress" }),
        smokeRun(11, kindSmokeRunTitle(older), "skipped"),
      ],
      ancestors: [parent, older],
      manifests: [2, 1],
    });

    expect(result.status).toBe(1);
    expect(result.stderr).toContain("::error::");
    expect(result.stderr).toContain("Kind smoke");
    expect(result.stderr).toContain(parent);
    expect(result.stderr).toContain(older);
  });
});
