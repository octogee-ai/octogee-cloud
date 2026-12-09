import { spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, expect, it } from "vitest";

const source = readFileSync(path.resolve(import.meta.dirname, "../../desktop/acceptance/familiar-desktop.sh"), "utf8");
const fail = source.match(/^fail\(\) \{.*\}$/m)?.[0] ?? "";
const configErrors = source.match(/^config_errors\(\) \{[\s\S]*?^\}/m)?.[0] ?? "";
const titleBarError = "workspace-modes.lua:543: hl.window_rule: unknown field 'hyprbars:no_bar'";

function check(readsWithErrors: string, report = titleBarError) {
  const dir = mkdtempSync(path.join(tmpdir(), "familiar-acceptance-"));
  try {
    const reads = path.join(dir, "reads");
    const result = spawnSync("bash", ["-c", `set -euo pipefail
${fail}
${configErrors}
sleep() { :; }
hyprctl() {
  printf 'read\\n' >> "$READS"
  if [[ "$READS_WITH_ERRORS" == always ]] || (( $(wc -l < "$READS") <= READS_WITH_ERRORS )); then printf '%s\\n' "$REPORT"; fi
}
config_errors "switching to omarchy"`], { env: { ...process.env, READS: reads, READS_WITH_ERRORS: readsWithErrors, REPORT: report }, encoding: "utf8" });
    return { status: result.status, stderr: result.stderr, reads: existsSync(reads) ? readFileSync(reads, "utf8").trimEnd().split("\n").length : 0 };
  } finally { rmSync(dir, { recursive: true, force: true }); }
}

describe("familiar desktop acceptance config errors", () => {
  it("passes on the first read of a clean config", () => {
    expect(check("0")).toMatchObject({ status: 0, reads: 1 });
  });

  it("passes when Hyprland reports no errors in words", () => {
    expect(check("always", "no errors")).toMatchObject({ status: 0, reads: 1 });
  });

  it("waits out errors that clear while the title bar plugins swap", () => {
    expect(check("3")).toMatchObject({ status: 0, reads: 4 });
  });

  it("fails with the errors that are still there after the settle window", () => {
    const result = check("always");
    expect(result.status).toBe(1);
    expect(result.reads).toBeGreaterThan(4);
    expect(result.stderr).toContain(`familiar desktop: hyprctl configerrors after switching to omarchy: ${titleBarError}`);
  });
});
