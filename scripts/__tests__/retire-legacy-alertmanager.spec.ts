import { describe, expect, it, vi } from "vitest";
import { retireLegacyAlertmanager } from "../ops/retire-legacy-alertmanager.mjs";

const target = { lifecycle: "active", name: "prod", kubeContext: "prod-context", clusterProjectId: "active-project" };
const legacy = { configSecret: { name: "alertmanager", key: "alertmanager.yaml" } };
const original = { metadata: { resourceVersion: "42" }, managedAlertmanager: legacy, collection: { keep: true } };

function fixture() {
  const policies = ["workload critical", "workload warning", "gateway runtime degraded"].map(label => ({
    displayName: "Octogee " + label, enabled: true, notificationChannels: ["a", "b", "c"],
  }));
  const channels = [
    { name: "a", type: "email", enabled: true },
    { name: "b", type: "sms", enabled: true, verificationStatus: "VERIFIED" },
    { name: "c", type: "pubsub", enabled: true },
  ];
  const state = { config: structuredClone(original) as object, logs: "discord-ops/discord[0] lookup discord.invalid",
    policies, channels, persist: true };
  const run = vi.fn((program: string, args: string[]) => {
    if (program === "gcloud") {
      expect(args).toContain("--project=active-project");
      return JSON.stringify(args.includes("policies") ? policies : channels);
    }
    expect(program).toBe("kubectl");
    expect(args).toContain("prod-context");
    if (args[0] === "logs") return state.logs;
    expect(args[1]).toBe("operatorconfig");
    if (args[0] === "get") return JSON.stringify(state.config);
    if (args[0] !== "patch") throw new Error("Unexpected command");
    if (state.persist) state.config = { collection: original.collection };
    return "";
  });
  const patches = () => run.mock.calls.filter(([, args]) => args[0] === "patch");
  return { state, run, patches };
}

describe("retire legacy Alertmanager", () => {
  it("defaults to dry run and removes only the exact versioned legacy configuration on explicit apply", () => {
    const { run, patches } = fixture();
    expect(retireLegacyAlertmanager(target, [], run)).toContain("Dry run");
    expect(patches()).toHaveLength(0);
    expect(retireLegacyAlertmanager(target, ["--apply"], run)).toContain("detached");
    expect(retireLegacyAlertmanager(target, ["--apply"], run)).toContain("No managed");
    expect(patches()).toHaveLength(1);
    expect(JSON.parse(patches()[0][1].at(-1)!)).toEqual([
      { op: "test", path: "/metadata/resourceVersion", value: "42" },
      { op: "test", path: "/managedAlertmanager", value: legacy },
      { op: "remove", path: "/managedAlertmanager" },
    ]);
  });

  it.each([
    ["a different receiver", (s) => { s.config = { ...original, managedAlertmanager: { configSecret: { name: "custom" } } }; }],
    ["additional settings", (s) => { s.config = { ...original, managedAlertmanager: { ...legacy, other: true } }; }],
    ["missing evidence", (s) => { s.logs = "discord-ops/discord[0]\ndiscord.invalid"; }],
    ["a disabled policy", (s) => { s.policies[0].enabled = false; }],
    ["a missing policy", (s) => { s.policies.pop(); }],
    ["a disconnected channel", (s) => { s.policies[1].notificationChannels.pop(); }],
    ["a disabled email", (s) => { s.channels[0].enabled = false; }],
    ["unverified SMS", (s) => { s.channels[1].verificationStatus = "UNVERIFIED"; }],
  ] as [string, (s: ReturnType<typeof fixture>["state"]) => void][])("refuses %s", (_reason, change) => {
    const { state, run, patches } = fixture();
    change(state);
    expect(() => retireLegacyAlertmanager(target, ["--apply"], run)).toThrow();
    expect(patches()).toHaveLength(0);
  });

  it("checks the target and verifies that the change persisted", () => {
    const { state, run } = fixture();
    expect(() => retireLegacyAlertmanager({ ...target, name: "test" }, ["--apply"], run)).toThrow("active PROD");
    expect(() => retireLegacyAlertmanager(target, ["--force"], run)).toThrow("Usage");
    expect(run).not.toHaveBeenCalled();
    state.persist = false;
    expect(() => retireLegacyAlertmanager(target, ["--apply"], run)).toThrow("still present");
  });
});
