import { describe, expect, it } from "vitest";
import { previousBuild } from "../ci/previous-build.mjs";

const candidate = "c".repeat(40);
const parent = "b".repeat(40);
const older = "a".repeat(40);
const later = "d".repeat(40);
const run = (databaseId: number, headSha: string) => ({ databaseId, headSha });

function github(ancestors: string[], manifests: number[]) {
  const asked: string[] = [];
  return {
    asked,
    isAncestor: (sha: string, of: string) => {
      asked.push(sha);
      expect(of).toBe(candidate);
      return ancestors.includes(sha);
    },
    hasManifest: (runId: number) => manifests.includes(runId),
  };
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
});
