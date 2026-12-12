import { execFileSync, spawnSync } from "node:child_process";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { hostedDeploymentTargetSettings } from "@octogee/core/deployment-environment";
import { renderDeploymentTargetHelmValues } from "@octogee/core/render-deployment-target-helm-values";
import { runDeploymentTargetResolver } from "@octogee/core/resolve-deployment-target";

const distribution = resolve(import.meta.dirname, "../../distribution");
const cli = resolve(distribution, "deployment-target.mjs");
const run = (...args: string[]) => execFileSync(process.execPath, [cli, ...args], { encoding: "utf8" });

describe("deployment tools for source consumers", () => {
  it("checks the build without requiring target selection", () => {
    expect(run("--check")).toBe("");
  });

  it("preserves target selection, release checks and Helm values", () => {
    const args = ["--environment=test", "--reject-candidate-target"];
    expect(run(...args)).toEqual(runDeploymentTargetResolver(args));
    expect(run("--helm", "--target=test-central")).toEqual(
      renderDeploymentTargetHelmValues(hostedDeploymentTargetSettings("test-central")),
    );
    expect(spawnSync(process.execPath, [cli, "--check", "--target=test-central"]).status).toBe(1);
  });

  it("supports strict Bash callers and rejects unrecognized commands", () => {
    const result = spawnSync("bash", ["-euc", 'source "$1"; octogee_load_deployment_target --target=test-central; echo "$TARGET_ID"; octogee_deployment_command ../unknown', "--", resolve(distribution, "deployment.sh")], { encoding: "utf8" });
    expect(result.stdout.trim()).toBe("test-central");
    expect(result.status).toBe(2);
    expect(result.stderr).toContain("Unknown deployment command");
  });
});
