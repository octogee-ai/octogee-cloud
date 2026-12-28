import { createHash } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, describe, expect, it } from "vitest";
import { parse } from "yaml";
import { overlayGateways, proveNativeMount, requireNativeMounts, PROBE } from "../ops/kind-native-provisioner.mjs";
import { waitForUserMount } from "../ops/kind-agent-round-trip.mjs";

const REPO_ROOT = fileURLToPath(new URL("../../", import.meta.url));

const sha = "a".repeat(40);
const digest = (n: string) => `sha256:${n.repeat(64)}`;
const shared = "octogee-gateway";
const isolated = "octogee-gateway-builder";
const supervisor = createHash("sha256").update("candidate").digest("hex");
const cleanup: string[] = [];

function fixture() {
  const state = mkdtempSync(join(tmpdir(), "kind-native-"));
  cleanup.push(state);
  const source = { platform: "linux/amd64", sha, images: { [shared]: digest("1"), [isolated]: digest("2"), api: digest("3") } };
  const file = join(state, "digests.json");
  writeFileSync(file, JSON.stringify(source));
  writeFileSync(join(state, "octogee-supervisor"), "candidate");
  const builds: string[] = [];
  const overlay = () => overlayGateways(state, state, sha, (args: string[], input: string) => {
    const name = builds.length === 0 ? shared : isolated;
    const repository = `octogee-kind-registry:5000/octogee/${name}`;
    expect(args).toContain(`--tag=${repository}:native-aaaaaaa`);
    expect(args).toContain("--provenance=false");
    expect(input).toContain(`FROM ${repository}@${source.images[name]}`);
    builds.push(name);
    const metadata = args.find(arg => arg.startsWith("--metadata-file="))!.split("=")[1];
    writeFileSync(metadata, JSON.stringify({ "containerimage.digest": digest(name === shared ? "4" : "5") }));
  });
  return { state, source, file, builds, overlay };
}

function pod(image: string, uid: string, binary = supervisor) {
  return (args: string[]) => {
    if (args[0] === "get") {
      const container = { name: "gateway", image: `localhost:5001/octogee/${image}:aaaaaaa@${digest(image === shared ? "4" : "5")}` };
      return JSON.stringify({ items: [{ metadata: { name: "fixture", uid }, spec: { containers: [container] }, status: { containerStatuses: [{ name: "gateway", ready: true }] } }] });
    }
    expect(args).toEqual(["exec", "fixture", "-c", "gateway", "--", "/bin/sh", "-ec", PROBE]);
    return binary;
  };
}

afterEach(() => { for (const state of cleanup.splice(0)) rmSync(state, { recursive: true, force: true }); });

describe("disposable native Kind check", () => {
  it("rechecks placement while the matching native container becomes ready", async () => {
    const { state, overlay } = fixture();
    overlay();
    const user = { provisioningStatus: "complete", mountedGatewayId: "shared-a" };
    const probe = pod(shared, "a");
    let reads = 0;
    let ms = 0;
    const deps = {
      clock: { now: () => ms, sleep: async (delay: number) => { ms += delay; } },
      fleet: () => ({ user: ++reads === 2 ? {} : user }),
      proveNativeMount: (id: string) => proveNativeMount(state, id, "shared-a", (args: string[]) => {
        if (ms === 0) {
          expect(args[0]).toBe("get");
          return probe(args).replace('"ready":true', '"ready":false');
        }
        return probe(args);
      }),
      log: () => {},
    };
    await expect(waitForUserMount(deps, { user: "ada" }, "shared-a", 5000)).resolves.toEqual(user);
    expect(reads).toBe(3);
    expect(readFileSync(join(state, "native-mounts.jsonl"), "utf8").trim().split("\n")).toHaveLength(1);
  });

  it("changes both local digests and requires the real binary after a pod replacement", () => {
    const { state, file, builds, overlay } = fixture();
    overlay();
    expect(builds).toEqual([shared, isolated]);
    expect(JSON.parse(readFileSync(file, "utf8")).images).toEqual({ [shared]: digest("4"), [isolated]: digest("5"), api: digest("3") });
    const check = (id: string, probe: ReturnType<typeof pod>) => proveNativeMount(state, id, "shared-a", probe);
    expect(() => check("builder", pod(shared, "a"))).toThrow("ready native");
    expect(() => check("shared-a", pod(shared, "a", ""))).toThrow("mismatched");
    expect(() => check("builder", pod(isolated, "b", "old"))).toThrow("mismatched");
    check("shared-a", pod(shared, "a"));
    expect(() => requireNativeMounts(state)).toThrow("coverage");
    check("builder", pod(isolated, "b"));
    expect(() => requireNativeMounts(state)).toThrow("resume");
    check("builder", pod(isolated, "b"));
    expect(() => requireNativeMounts(state)).toThrow("resume");
    check("builder", pod(isolated, "c"));
    requireNativeMounts(state);
  });

  it("rejects an arm host, a mismatched revision and a missing Builder image before local build", () => {
    const { source, file, builds, overlay } = fixture();
    for (const bad of [{ platform: "linux/arm64" }, { sha: "d".repeat(40) }, { images: { [shared]: digest("1") } }]) {
      writeFileSync(file, JSON.stringify({ ...source, ...bad }));
      expect(overlay).toThrow("both amd64");
    }
    expect(builds).toHaveLength(0);
  });

  it("is separate from release smokes and accepts only manual main runs with read permissions", () => {
    const workflow = (name: string) => readFileSync(join(REPO_ROOT, ".github/workflows", name + ".yml"), "utf8");
    const check = parse(workflow("kind-native"));
    expect(Object.keys(check.on)).toEqual(["workflow_dispatch"]);
    expect(Object.keys(check.on.workflow_dispatch.inputs)).toEqual(["luna_diagnostic"]);
    expect(check.on.workflow_dispatch.inputs.luna_diagnostic).toMatchObject({ type: "boolean", default: false });
    expect(check.env.KIND_AGENT_MODEL).toBe("${{ inputs.luna_diagnostic && 'platform-openrouter/openai/gpt-6-luna' || 'platform-openrouter/meta/muse-ember' }}");
    expect(check["run-name"]).toBe("Native provisioner Kind check at ${{ github.sha }}${{ inputs.luna_diagnostic && ' (Luna diagnostic)' || '' }}");
    expect(workflow("kind-native").split('--model="$KIND_AGENT_MODEL"')).toHaveLength(4);
    expect(check.permissions).toEqual({ actions: "read", contents: "read" });
    expect(check.jobs.native.if).toContain("github.ref == 'refs/heads/main'");
    expect(check.jobs.native.strategy.matrix.mode).toEqual(["isolated", "upgrade"]);
    const steps = check.jobs.native.steps;
    const retained = steps.find((s: { run?: string }) => s.run?.includes("kind-upgrade.mjs verify"));
    expect(retained.env.OCTOGEE_EXPECT_NATIVE_PROVISIONER).toBeUndefined();
    expect(workflow("kind-native")).toContain("--gateway=shared-native --user=rosa");
    expect(workflow("kind-smoke")).not.toContain("OCTOGEE_KIND_NATIVE_BINARY_DIR");
    expect(workflow("release")).not.toContain("kind-native.yml");
  });
});
