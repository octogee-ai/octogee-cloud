import { readFileSync } from "node:fs";
import path from "node:path";
import { parse } from "yaml";
import { describe, expect, it } from "vitest";

interface Rule {
  alert?: string;
  expr?: string;
  for?: string;
  labels?: { severity?: string };
}

const rules = (
  parse(readFileSync(path.resolve(__dirname, "../../charts/monitoring/files/gmp-rules.yaml"), "utf8")) as {
    spec: { groups: Array<{ rules: Rule[] }> };
  }
).spec.groups.flatMap((group) => group.rules);

describe("gmp-rules — GatewayHighCpuUsage", () => {
  it("compares gVisor pod-slice CPU against the gateway container CPU limit", () => {
    const rule = rules.find((candidate) => candidate.alert === "GatewayHighCpuUsage");

    expect(rule).toBeDefined();
    expect(rule?.labels?.severity).toBe("warning");
    expect(rule?.for).toBe("30m");
    expect(rule?.expr).toContain('container_cpu_usage_seconds_total{job="gmp-kubelet-cadvisor"');
    expect(rule?.expr).toContain('image=""');
    expect(rule?.expr).toContain(
      'kube_pod_container_resource_limits{job="gmp-kube-state-metrics",namespace=~"(__ENVIRONMENT_NAMESPACES__)(-gateways)?",pod=~"octogee-gateway-.*",container="gateway",resource="cpu"}',
    );
    expect(rule?.expr).toContain("> 0.90");
  });
});
