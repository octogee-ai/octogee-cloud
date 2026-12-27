import { readFileSync } from "node:fs";
import path from "node:path";
import { parse } from "yaml";
import { describe, expect, it } from "vitest";

interface Rule {
  alert?: string;
  expr?: string;
  labels?: { severity?: string };
}

const rules = (
  parse(readFileSync(path.resolve(__dirname, "../../charts/monitoring/files/gmp-rules.yaml"), "utf8")) as {
    spec: { groups: Array<{ rules: Rule[] }> };
  }
).spec.groups.flatMap((group) => group.rules);
const rule = (alert: string) => rules.find((candidate) => candidate.alert === alert);

describe("fleet operation alerts", () => {
  it("pages for an account closing that runs too long, which never parks", () => {
    const overdue = rule("AccountClosingOverdue");

    expect(overdue?.labels?.severity).toBe("critical");
    expect(overdue?.expr).toContain('glm_operation_stalled{namespace=~"__ENVIRONMENT_NAMESPACES__",state="overdue"}');
    expect(rule("FleetOperationStalled")?.expr).toContain('state="parked"');
  });

  it("warns when a finished erasure left a chat account that could belong to someone else", () => {
    const doubt = rule("ErasedAccountAgentInDoubt");

    expect(doubt?.labels?.severity).toBe("warning");
    const cases = 'glm_erasure_agents_in_doubt_total{namespace=~"__ENVIRONMENT_NAMESPACES__"}';
    expect(doubt?.expr).toBe(`sum by (namespace) (increase(${cases}[1h]) > 0 or (${cases} unless last_over_time(${cases}[1d] offset 1h) == ${cases})) > 0`);
  });
});
