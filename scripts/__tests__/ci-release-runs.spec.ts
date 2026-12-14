import { spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { parse } from "yaml";
import { RELEASE_SMOKES, kindSmokeRunTitle, successfulKindSmokeRun } from "../ci/release-runs.mjs";

const root = fileURLToPath(new URL("../..", import.meta.url));
const sha = "c".repeat(40);
const other = "d".repeat(40);
const run = (databaseId: number, title: string, conclusion: string) => ({ databaseId, displayTitle: title, status: "completed", conclusion });

const UPGRADE_SMOKE = "Kind upgrade smoke (amd64)";
type Jobs = Record<number, { name: string; conclusion: string }[]>;
const smokes = (shared: string, isolated: string, upgrade: string) =>
  [{ name: RELEASE_SMOKES[0], conclusion: shared }, { name: RELEASE_SMOKES[1], conclusion: isolated }, { name: UPGRADE_SMOKE, conclusion: upgrade }];
const jobsFrom = (jobs: Jobs) => (runId: number) => jobs[runId] ?? [];

function releaseCheck(runs: unknown[], jobs: Jobs) {
  const dir = mkdtempSync(join(tmpdir(), "release-runs-"));
  try {
    writeFileSync(join(dir, "runs.json"), JSON.stringify(runs));
    writeFileSync(join(dir, "gh"), `#!${process.execPath}\nprocess.stdout.write(JSON.stringify(${JSON.stringify(jobs)}[process.argv[4]] ?? []));\n`, { mode: 0o755 });
    return spawnSync(process.execPath, ["scripts/ci/release-runs.mjs", `--sha=${sha}`, `--runs=${join(dir, "runs.json")}`, "--repository=example/platform"],
      { cwd: root, encoding: "utf8", env: { ...process.env, PATH: `${dir}:${process.env.PATH}` } });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

describe("the release's kind smoke requirement", () => {
  it("excludes successful alternate-model diagnostics from release evidence", () => {
    const diagnostic = run(1, kindSmokeRunTitle(sha) + " (Luna diagnostic)", "success");
    const jobs = jobsFrom({ 1: smokes("success", "success", "success"), 2: smokes("success", "success", "success") });
    expect(() => successfulKindSmokeRun(sha, [diagnostic], jobs)).toThrow();
    expect(successfulKindSmokeRun(sha, [diagnostic, run(2, kindSmokeRunTitle(sha), "success")], jobs)).toBe(2);
  });

  it("passes with a Kind smoke run for the tagged commit where both release smokes passed, even after a failed one", () => {
    const runs = [run(3, kindSmokeRunTitle(sha), "failure"), run(2, kindSmokeRunTitle(sha), "success")];
    const jobs = { 3: smokes("failure", "success", "success"), 2: smokes("success", "success", "success") };
    expect(successfulKindSmokeRun(sha, runs, jobsFrom(jobs))).toBe(2);
    const result = releaseCheck(runs, jobs);
    expect(result.status).toBe(0);
    expect(result.stdout.trim()).toBe("2");
  });

  it("passes when only the upgrade smoke failed or has not finished", () => {
    const jobs = { 7: smokes("success", "success", "failure"), 8: smokes("success", "success", "") };
    expect(successfulKindSmokeRun(sha, [run(7, kindSmokeRunTitle(sha), "failure")], jobsFrom(jobs))).toBe(7);
    expect(successfulKindSmokeRun(sha, [{ ...run(8, kindSmokeRunTitle(sha), ""), status: "in_progress" }], jobsFrom(jobs))).toBe(8);
  });

  it("fails naming the workflow, the commit and each release smoke's result when the only run there failed one", () => {
    const result = releaseCheck([run(5, kindSmokeRunTitle(other), "success"), run(4, kindSmokeRunTitle(sha), "failure")],
      { 5: smokes("success", "success", "success"), 4: smokes("success", "failure", "success") });
    expect(result.status).toBe(1);
    expect(result.stderr).toContain(`::error::Kind smoke (.github/workflows/kind-smoke.yml) has no run for ${sha} where Kind smoke (amd64) and Kind isolated gateway smoke (amd64) passed: its latest run there, 4, ended with Kind smoke (amd64): success, Kind isolated gateway smoke (amd64): failure.`);
  });

  it("fails when a release smoke was skipped or has not finished", () => {
    expect(() => successfulKindSmokeRun(sha, [run(6, kindSmokeRunTitle(sha), "skipped")], jobsFrom({ 6: [] })))
      .toThrow("its latest run there, 6, ended with Kind smoke (amd64): not finished, Kind isolated gateway smoke (amd64): not finished.");
  });

  it("fails naming the workflow and the commit when the smokes never ran there", () => {
    expect(() => successfulKindSmokeRun(sha, [run(5, kindSmokeRunTitle(other), "success")], jobsFrom({})))
      .toThrow(`has no run for ${sha} where Kind smoke (amd64) and Kind isolated gateway smoke (amd64) passed: it has not run there.`);
  });

  it("requires the shared and isolated smoke jobs of the Kind smoke workflow, and not its upgrade smoke", () => {
    const workflow = parse(readFileSync(join(root, ".github/workflows/kind-smoke.yml"), "utf8"));
    const names = Object.values(workflow.jobs as Record<string, { name: string }>).map(job => job.name);
    expect(names).toEqual(expect.arrayContaining([...RELEASE_SMOKES, UPGRADE_SMOKE]));
    expect(RELEASE_SMOKES).not.toContain(UPGRADE_SMOKE);
  });

  it("matches the run name the Kind smoke workflow gives each run", () => {
    const workflow = parse(readFileSync(join(root, ".github/workflows/kind-smoke.yml"), "utf8"));
    const title = workflow["run-name"].replace("${{ github.event.workflow_run.head_sha || inputs.sha }}", sha);
    const suffix = "${{ inputs.luna_diagnostic && ' (Luna diagnostic)' || '' }}";
    expect(title.replace(suffix, "")).toBe(kindSmokeRunTitle(sha));
    expect(title.replace(suffix, " (Luna diagnostic)")).toBe(kindSmokeRunTitle(sha) + " (Luna diagnostic)");
  });

  it("is a step of the release job, after the Build main check", () => {
    const release = parse(readFileSync(join(root, ".github/workflows/release.yml"), "utf8"));
    const names = (release.jobs.release.steps as { name?: string; run?: string }[]).map(step => step.name);
    const check = release.jobs.release.steps.find((step: { name?: string }) => step.name === "Check the kind smokes passed at the tagged commit");
    expect(check.run).toContain("--workflow=kind-smoke.yml");
    expect(check.run).toContain("node scripts/ci/release-runs.mjs --sha=\"$SOURCE_SHA\"");
    expect(check.run).toContain("--repository=\"$GITHUB_REPOSITORY\"");
    expect(check.env.SOURCE_SHA).toBe("${{ steps.build.outputs.sha }}");
    expect(names.indexOf(check.name)).toBe(names.indexOf("Check the tag is on main and Build main published its images") + 1);
  });
});
