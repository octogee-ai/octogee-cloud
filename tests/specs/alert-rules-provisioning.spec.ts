import { readFileSync } from "node:fs";
import path from "node:path";
import { parse } from "yaml";
import { describe, expect, it } from "vitest";

interface Rule {
  alert?: string;
  expr?: string;
  for?: string;
}

const rules = (parse(
  readFileSync(path.resolve(__dirname, "../../charts/monitoring/files/gmp-rules.yaml"), "utf8"),
) as { spec: { groups: Array<{ rules: Rule[] }> } }).spec.groups.flatMap((group) => group.rules);
const rule = (alert: string) => rules.find((candidate) => candidate.alert === alert);

describe("provisioning git key alerts", () => {
  it("alerts on rows held elsewhere for an hour, counted once across replicas", () => {
    const heldElsewhere = rule("ProvisioningGitKeyHeldElsewhere");

    expect(heldElsewhere?.expr).toMatch(/^max by \(namespace\) \(provisioning_git_keys\{/);
    expect(heldElsewhere?.expr).toContain('status="False",reason="GitKeyHeldElsewhere"');
    expect(heldElsewhere?.for).toBe("1h");
  });

  it("keeps mismatched and held-elsewhere rows in separate alerts", () => {
    expect(rule("ProvisioningGitKeyNotOnHost")?.expr).not.toContain("GitKeyHeldElsewhere");
  });
});
