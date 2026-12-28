import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readdirSync, realpathSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, relative, resolve } from "node:path";
import { describe, expect, it } from "vitest";

const distribution = resolve(import.meta.dirname, "../distribution");
const native = resolve(distribution, "deployment-target.sh");
const run = (command: string[], args: string[], options: { cwd?: string; env?: NodeJS.ProcessEnv } = {}) => {
  const { status, stdout, stderr } = spawnSync(command[0], [...command.slice(1), ...args], { encoding: "utf8", ...options });
  return { status, stdout, stderr };
};

describe("deployment tools for source consumers", () => {
  it.each([
    { args: ["--check"], status: 0 },
    { args: ["--environment=test", "--reject-candidate-target"], status: 0 },
    { args: ["--target=prod-central", "--format=json"], status: 0 },
    { args: ["--helm", "--target=test-central"], status: 0 },
    { args: ["--check", "--target=test-central"], status: 1 },
    { args: ["--environment=dev"], status: 1 },
  ])("answers $args the same from the Go command and the Node entry point products still call", ({ args, status }) => {
    const answer = run([native], args);
    expect(answer.status, answer.stderr).toBe(status);
    expect(run([process.execPath, resolve(distribution, "deployment-target.mjs")], args)).toEqual(answer);
  });

  it.each(["absolute", "relative"])("runs through a chain of links with an %s target", (kind) => {
    const directory = realpathSync(mkdtempSync(join(tmpdir(), "octogee-target-link-")));
    symlinkSync(kind === "absolute" ? native : relative(directory, native), join(directory, "first"));
    symlinkSync("first", join(directory, "deployment-target"));
    symlinkSync(distribution, join(directory, "distribution"));
    const args = ["--target=test-central"];
    expect(run([join(directory, "deployment-target")], args)).toEqual(run([native], args));
    expect(run([join(directory, "distribution/deployment-target.sh")], args)).toEqual(run([native], args));
  });

  it("builds in a relative temporary directory and leaves nothing behind", () => {
    const cwd = mkdtempSync(join(tmpdir(), "octogee-target-relative-"));
    mkdirSync(join(cwd, "scratch"));
    const args = ["--target=test-central"];
    const env = { ...process.env, TMPDIR: "scratch", GOTMPDIR: tmpdir() };
    expect(run([native], args, { cwd, env })).toEqual(run([native], args));
    expect(readdirSync(join(cwd, "scratch"))).toEqual([]);
  });

  it("supports strict Bash callers and rejects unrecognized commands", () => {
    const result = spawnSync("bash", ["-euc", 'source "$1"; octogee_load_deployment_target --target=test-central; echo "$TARGET_ID"; octogee_deployment_command ../unknown', "--", resolve(distribution, "deployment.sh")], { encoding: "utf8" });
    expect(result.stdout.trim()).toBe("test-central");
    expect(result.status).toBe(2);
    expect(result.stderr).toContain("Unknown deployment command");
  });
});
