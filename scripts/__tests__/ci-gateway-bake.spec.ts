import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import { buildGatewayImages, gatewayBakePlan } from "../ci/gateway-bake.mjs";

const repository = "us-central1-docker.pkg.dev/octogee/octogee";
const sha = "a".repeat(40);
const base = `inputs-${"b".repeat(64)}`;
const isolatedBase = `${base}-builder-123456789abc`;
const toolchain = { lockSha256: "c".repeat(64), groupsSha256: "d".repeat(64) };
const images = ["gateway-edge", "octogee-gateway", "octogee-gateway-builder"];
const platformOnly = mkdtempSync(join(tmpdir(), "gateway-bake-"));
const plan = (build: { base: boolean; isolatedBase: boolean; images: string[] }, root = platformOnly) =>
  gatewayBakePlan({ repository, sha, base, isolatedBase, toolchain, build }, root);
const baseRef = `${repository}/octogee-gateway-base:${base}`;
const isolatedBaseRef = `${repository}/octogee-gateway-builder-base:${isolatedBase}`;

describe("gateway bake plan", () => {
  it("builds unpublished bases in the same run and links every dependent to them in-process", () => {
    const { group, target } = plan({ base: true, isolatedBase: true, images });
    expect(group.default.targets.sort()).toEqual([...images, "octogee-gateway-base", "octogee-gateway-builder-base"].sort());
    expect(target["octogee-gateway-base"]).toMatchObject({
      dockerfile: "gateway/Dockerfile.base", target: "gateway-runtime", tags: [baseRef],
    });
    expect(target["octogee-gateway-builder-base"]).toMatchObject({
      dockerfile: "gateway/Dockerfile.isolated-base", tags: [isolatedBaseRef],
      contexts: {
        "octogee-gateway-base": "target:octogee-gateway-base",
        "octogee-gateway-system": "target:octogee-gateway-system",
      },
      args: { BUILDER_TOOLCHAIN_LOCK_SHA256: toolchain.lockSha256, BUILDER_TOOL_GROUPS_SHA256: toolchain.groupsSha256 },
    });
    expect(target["octogee-gateway-system"]).toMatchObject({
      dockerfile: "gateway/Dockerfile.base", target: "gateway-system", output: ["type=cacheonly"],
    });
    expect(target["octogee-gateway-system"]).not.toHaveProperty("tags");
    expect(target["octogee-gateway"].contexts).toEqual({
      "octogee-gateway-base": "target:octogee-gateway-base",
      "octogee-gateway-system": "target:octogee-gateway-system",
    });
    expect(target["octogee-gateway-builder"].contexts).toEqual({
      "octogee-gateway-base": "target:octogee-gateway-base",
      "octogee-gateway-builder-base": "target:octogee-gateway-builder-base",
      "octogee-gateway-system": "target:octogee-gateway-system",
    });
  });

  it("pulls published bases by their immutable tags and leaves them out of the run", () => {
    const { group, target } = plan({ base: false, isolatedBase: false, images: ["octogee-gateway-builder"] });
    expect(group.default.targets).toEqual(["octogee-gateway-builder"]);
    expect(target["octogee-gateway-builder"].contexts).toEqual({
      "octogee-gateway-base": `docker-image://${baseRef}`,
      "octogee-gateway-builder-base": `docker-image://${isolatedBaseRef}`,
      "octogee-gateway-system": "target:octogee-gateway-system",
    });
  });

  it("builds the gateway base from its packaged native dependencies", () => {
    const { group, target } = plan({ base: true, isolatedBase: false, images: [] });
    expect(group.default.targets).toEqual(["octogee-gateway-base"]);
    expect(target["octogee-gateway-base"]).not.toHaveProperty("contexts");
  });

  it("builds a new isolated base over a published gateway base", () => {
    const { group, target } = plan({ base: false, isolatedBase: true, images: [] });
    expect(group.default.targets).toEqual(["octogee-gateway-builder-base"]);
    expect(target["octogee-gateway-builder-base"].contexts).toEqual({
      "octogee-gateway-base": `docker-image://${baseRef}`,
      "octogee-gateway-system": "target:octogee-gateway-system",
    });
  });

  it("builds both gateway variants on the plain base and runs only the isolated image on the isolated base", () => {
    const { target } = plan({ base: false, isolatedBase: false, images });
    expect(target["octogee-gateway"].args).toEqual({
      BUILD_SHA: "aaaaaaa", OPENCLAW_RUNTIME_PLUGINS: "mattermost,parallel-plugin,codex", GATEWAY_SYSTEM_IMAGE: "octogee-gateway-system",
    });
    expect(target["octogee-gateway-builder"].args).toEqual({
      BUILD_SHA: "aaaaaaa", OPENCLAW_RUNTIME_PLUGINS: "mattermost,parallel-plugin,codex",
      GATEWAY_SYSTEM_IMAGE: "octogee-gateway-system", RUNTIME_BASE_IMAGE: "octogee-gateway-builder-base", IMAGE_PROFILE: "isolated",
    });
  });

  it("tags each image with the short SHA and stamps the full source revision", () => {
    const { target } = plan({ base: false, isolatedBase: false, images });
    for (const image of images) {
      expect(target[image].tags).toEqual([`${repository}/${image}:aaaaaaa`]);
      expect(target[image].labels).toEqual({ "org.opencontainers.image.revision": sha });
    }
  });

  it("imports and exports registry buildcache for shared targets while skipping cache export on multi-GB isolated targets", () => {
    const { target } = plan({ base: true, isolatedBase: true, images });
    for (const name of ["octogee-gateway-base", "octogee-gateway-system", "gateway-edge", "octogee-gateway"]) {
      expect(target[name]["cache-from"]).toEqual([`type=registry,ref=${repository}/cache/${name}:buildcache`]);
      expect(target[name]["cache-to"]).toEqual([`type=registry,ref=${repository}/cache/${name}:buildcache,mode=max`]);
    }
    expect(target["octogee-gateway-builder-base"]["cache-from"]).toBeUndefined();
    expect(target["octogee-gateway-builder-base"]["cache-to"]).toBeUndefined();
    expect(target["octogee-gateway-builder"]["cache-from"]).toEqual([`type=registry,ref=${repository}/cache/octogee-gateway:buildcache`]);
    expect(target["octogee-gateway-builder"]["cache-to"]).toBeUndefined();
  });

  it("pushes every target for linux/amd64 without attestations", () => {
    const { target } = plan({ base: true, isolatedBase: true, images });
    for (const name of [...images, "octogee-gateway-base", "octogee-gateway-builder-base"]) {
      expect(target[name]).toMatchObject({
        context: "platform", platforms: ["linux/amd64"], output: ["type=registry"],
        attest: ["type=provenance,disabled=true", "type=sbom,disabled=true"],
      });
    }
  });

  it("passes the product tree to the gateway images and builds the platform gateway-edge image without it", () => {
    const root = mkdtempSync(join(tmpdir(), "gateway-bake-product-"));
    mkdirSync(join(root, "product"), { recursive: true });
    const { target } = plan({ base: false, isolatedBase: false, images }, root);
    expect(target["gateway-edge"]).toMatchObject({ context: "platform", dockerfile: "gateway-edge/Dockerfile" });
    expect(target["gateway-edge"].contexts).toBeUndefined();
    expect(target["octogee-node-base"]).toBeUndefined();
    expect(target["octogee-gateway"].contexts).toMatchObject({ product: "product" });
    expect(target["octogee-gateway-builder"].contexts).toMatchObject({ product: "product" });
  });

  it("builds gateway-edge from the image definition the caller supplies", () => {
    const edge = { dockerfile: "consumer/edge/Dockerfile", context: "." };
    const { target } = gatewayBakePlan({ repository, sha, base, isolatedBase, toolchain, build: { base: false, isolatedBase: false, images }, edge }, platformOnly);
    expect(target["gateway-edge"]).toMatchObject({ context: ".", dockerfile: "consumer/edge/Dockerfile", tags: [`${repository}/gateway-edge:${sha.slice(0, 7)}`] });
    expect(target["octogee-gateway"]).toMatchObject({ context: "platform", dockerfile: "gateway/Dockerfile" });
  });

  it("is empty when everything is already published", () => {
    expect(plan({ base: false, isolatedBase: false, images: [] })).toEqual({ group: { default: { targets: [] } }, target: {} });
  });

  it.each([
    ["a mutable gateway base", { base: "latest" }, "gateway base"],
    ["an isolated base over another gateway base", { isolatedBase: `inputs-${"e".repeat(64)}-builder-123456789abc` }, "isolated base"],
    ["a short SHA", { sha: "aaaaaaa" }, "full source SHA"],
  ])("rejects %s", (_, override, message) => {
    expect(() => gatewayBakePlan({ repository, sha, base, isolatedBase, toolchain, build: { base: true, isolatedBase: true, images }, ...override })).toThrow(message);
  });

  it("rejects an image outside the gateway family", () => {
    expect(() => plan({ base: false, isolatedBase: false, images: ["octogee-api"] })).toThrow("octogee-api");
  });

  it("supports bun-aot runtimeMode with distinct inputs-aot base tags and forwards OPENCLAW_RUNTIME_MODE", () => {
    const aotBase = `inputs-aot-${"b".repeat(64)}`;
    const aotIsolatedBase = `${aotBase}-builder-123456789abc`;
    const { target } = gatewayBakePlan(
      {
        repository,
        sha,
        base: aotBase,
        isolatedBase: aotIsolatedBase,
        runtimeMode: "bun-aot",
        toolchain,
        build: { base: true, isolatedBase: true, images },
      },
      platformOnly,
    );
    expect(target["octogee-gateway-base"].args).toEqual({ OPENCLAW_RUNTIME_MODE: "bun-aot" });
    expect(target["octogee-gateway-base"]["cache-from"]).toEqual([`type=registry,ref=${repository}/cache/octogee-gateway-base-bun-aot:buildcache`]);
    expect(target["octogee-gateway-base"]["cache-to"]).toEqual([`type=registry,ref=${repository}/cache/octogee-gateway-base-bun-aot:buildcache,mode=max`]);
    expect(target["octogee-gateway-builder-base"].args).toMatchObject({ OPENCLAW_RUNTIME_MODE: "bun-aot" });
    expect(target["octogee-gateway"].args).toMatchObject({ OPENCLAW_RUNTIME_MODE: "bun-aot" });
    expect(target["octogee-gateway-builder"].args).toMatchObject({ OPENCLAW_RUNTIME_MODE: "bun-aot" });
    expect(target["gateway-edge"].args).not.toHaveProperty("OPENCLAW_RUNTIME_MODE");
    expect(target["octogee-gateway-system"].args).toBeUndefined();
  });

  it("keeps default node runtimeMode byte-identical without OPENCLAW_RUNTIME_MODE args and rejects mismatched base tags", () => {
    const { target } = plan({ base: true, isolatedBase: true, images });
    expect(target["octogee-gateway-base"].args).toBeUndefined();
    expect(target["octogee-gateway-builder-base"].args).not.toHaveProperty("OPENCLAW_RUNTIME_MODE");
    expect(target["octogee-gateway"].args).not.toHaveProperty("OPENCLAW_RUNTIME_MODE");
    expect(target["octogee-gateway-builder"].args).not.toHaveProperty("OPENCLAW_RUNTIME_MODE");

    expect(() =>
      gatewayBakePlan(
        { repository, sha, base, isolatedBase, runtimeMode: "bun-aot", toolchain, build: { base: true, isolatedBase: true, images } },
        platformOnly,
      ),
    ).toThrow("AOT gateway base");
    expect(() =>
      gatewayBakePlan(
        {
          repository,
          sha,
          base: `inputs-aot-${"b".repeat(64)}`,
          isolatedBase: `inputs-aot-${"b".repeat(64)}-builder-123456789abc`,
          runtimeMode: "node",
          toolchain,
          build: { base: true, isolatedBase: true, images },
        },
        platformOnly,
      ),
    ).toThrow("gateway base");
    expect(() =>
      gatewayBakePlan(
        { repository, sha, base, isolatedBase, runtimeMode: "deno", toolchain, build: { base: true, isolatedBase: true, images } },
        platformOnly,
      ),
    ).toThrow("Unsupported OpenClaw runtime mode: deno");
  });
});

describe("gateway image family build", () => {
  const short = sha.slice(0, 7);
  const harness = ({ existing = [] as string[], reusable = [] as string[], bakeError = undefined as Error | undefined, edge = undefined as { dockerfile: string; context?: string } | undefined, nodeBase = "", root = platformOnly } = {}) => {
    const calls: string[][] = [];
    const bakes: ReturnType<typeof gatewayBakePlan>[] = [];
    let clock = 0;
    return {
      calls,
      bakes,
      run: () => buildGatewayImages({ repository, sha, base, isolatedBase, nodeBase, toolchain, edge, root }, {
        exists: async (ref: string) => existing.includes(ref),
        script: async (file: string, args: string[]) => {
          calls.push([file, ...args]);
          return args[0] === "check" ? `fingerprint=f-${args[1]}\nexists=${reusable.includes(args[1])}\n` : "";
        },
        prepareBase: async () => { calls.push(["prepare-base"]); },
        bake: async (plan: ReturnType<typeof gatewayBakePlan>) => {
          calls.push(["bake"]);
          bakes.push(plan);
          if (bakeError) throw bakeError;
        },
        now: () => (clock += 60_000),
      }),
    };
  };
  const scriptCalls = (calls: string[][], script: string) => calls.filter(call => call[0] === `platform/scripts/lib/${script}`);
  const sizeCheck = ["platform/scripts/lib/assert-artifact-image-size.sh", `${repository}/octogee-gateway-builder:${short}`, "3100000000", "octogee"];

  it("builds the whole unpublished chain in one bake, then checks size, records fingerprints and publishes full-SHA tags", async () => {
    const { calls, bakes, run } = harness();
    const rows = await run();
    expect(bakes).toHaveLength(1);
    expect(bakes[0].group.default.targets).toHaveLength(5);
    expect(calls.indexOf(calls.find(call => call[0] === "prepare-base")!)).toBeLessThan(calls.findIndex(call => call[0] === "bake"));
    const afterBake = calls.slice(calls.findIndex(call => call[0] === "bake") + 1);
    expect(afterBake[0]).toEqual(sizeCheck);
    expect(scriptCalls(afterBake, "image-fingerprint-reuse.sh").map(call => call.slice(1))).toEqual(images.map(image => ["record", image, repository, short, `f-${image}`]));
    expect(scriptCalls(afterBake, "publish-full-sha-image-tag.sh").map(call => call[1])).toEqual(images);
    expect(rows).toEqual([
      { image: "octogee-gateway-base", tag: base, result: "built", seconds: 60 },
      { image: "octogee-gateway-builder-base", tag: isolatedBase, result: "built", seconds: 60 },
      ...images.map(image => ({ image, tag: short, result: "built", seconds: 60 })),
    ]);
  });

  it("skips the bake, the tarballs and the size check when everything already has its full-SHA tag", async () => {
    const { calls, bakes, run } = harness({ existing: [baseRef, isolatedBaseRef, ...images.map(image => `${repository}/${image}:${sha}`)] });
    const rows = await run();
    expect(bakes).toEqual([]);
    expect(calls).toEqual([]);
    expect(rows.map(row => row.result)).toEqual(["found", "found", ...images.map(() => "reused (full-SHA tag)")]);
  });

  it("prepares the gateway inputs before rebuilding only the isolated base", async () => {
    const { calls, bakes, run } = harness({ existing: [baseRef, ...images.map(image => `${repository}/${image}:${sha}`)] });
    await run();
    expect(bakes[0].group.default.targets).toEqual(["octogee-gateway-builder-base"]);
    expect(calls.slice(0, 2)).toEqual([["prepare-base"], ["bake"]]);
  });

  it("publishes reused images without baking them", async () => {
    const { calls, bakes, run } = harness({ existing: [baseRef, isolatedBaseRef, `${repository}/gateway-edge:${sha}`], reusable: ["octogee-gateway", "octogee-gateway-builder"] });
    const rows = await run();
    expect(bakes).toEqual([]);
    expect(calls.some(call => call[0] === "prepare-base" || call[1] === "record")).toBe(false);
    expect(scriptCalls(calls, "publish-full-sha-image-tag.sh").map(call => call[1])).toEqual(["octogee-gateway", "octogee-gateway-builder"]);
    expect(rows.map(row => row.result)).toEqual(["found", "found", "reused (full-SHA tag)", "reused (fingerprint)", "reused (fingerprint)"]);
  });

  it.each([
    ["fingerprint", { reusable: ["octogee-gateway-builder"] }],
    ["short tag", { existing: [`${repository}/octogee-gateway-builder:${short}`] }],
  ])("size-checks an isolated image reused by %s before promoting it to its full-SHA tag", async (_, state) => {
    const { calls, bakes, run } = harness({ existing: [baseRef, isolatedBaseRef, `${repository}/gateway-edge:${sha}`, `${repository}/octogee-gateway:${sha}`, ...(state.existing ?? [])], reusable: state.reusable });
    await run();
    expect(bakes).toEqual([]);
    expect(calls.findIndex(call => call.join(" ") === sizeCheck.join(" "))).toBeLessThan(
      calls.findIndex(call => call[0] === "platform/scripts/lib/publish-full-sha-image-tag.sh" && call[1] === "octogee-gateway-builder"),
    );
    expect(scriptCalls(calls, "assert-artifact-image-size.sh")).toEqual([sizeCheck]);
  });

  it("bakes only what changed over published bases", async () => {
    const { calls, bakes, run } = harness({ existing: [baseRef, isolatedBaseRef, `${repository}/octogee-gateway-builder:${sha}`], reusable: ["gateway-edge"] });
    await run();
    expect(bakes[0].group.default.targets).toEqual(["octogee-gateway"]);
    expect(bakes[0].target["octogee-gateway"].contexts).toEqual({
      "octogee-gateway-base": `docker-image://${baseRef}`,
      "octogee-gateway-system": "target:octogee-gateway-system",
    });
    expect(calls.findIndex(call => call[0] === "prepare-base")).toBeLessThan(calls.findIndex(call => call[0] === "bake"));
    expect(scriptCalls(calls, "assert-artifact-image-size.sh")).toEqual([]);
  });

  it("builds a standalone gateway-edge image without preparing the OpenClaw inputs", async () => {
    const { calls, bakes, run } = harness({ existing: [baseRef, isolatedBaseRef, ...images.slice(1).map(image => `${repository}/${image}:${sha}`)] });
    await run();
    expect(bakes[0].group.default.targets).toEqual(["gateway-edge"]);
    expect(bakes[0].target).not.toHaveProperty("octogee-gateway-system");
    expect(calls).not.toContainEqual(["prepare-base"]);
  });

  it("skips octogee-node-base for the Go gateway-edge Dockerfile and forwards it only when gateway-edge consumes NODE_BASE_IMAGE", async () => {
    const nodeBase = `inputs-${"f".repeat(64)}`;
    const nodeBaseImageRef = `${repository}/octogee-node-base:${nodeBase}`;
    const goEdge = harness({
      existing: [baseRef, isolatedBaseRef, ...images.slice(1).map(image => `${repository}/${image}:${sha}`)],
      nodeBase,
    });
    await goEdge.run();
    expect(goEdge.bakes[0].group.default.targets).toEqual(["gateway-edge"]);
    expect(goEdge.bakes[0].target["gateway-edge"].contexts).toBeUndefined();
    expect(goEdge.bakes[0].target["octogee-node-base"]).toBeUndefined();

    const nodeRoot = mkdtempSync(join(tmpdir(), "gateway-bake-node-edge-"));
    try {
      mkdirSync(join(nodeRoot, "gateway-edge"), { recursive: true });
      writeFileSync(join(nodeRoot, "gateway-edge/Dockerfile"), "ARG NODE_BASE_IMAGE=octogee-node-base\nFROM ${NODE_BASE_IMAGE} AS platform-npm\n");

      const published = harness({
        existing: [baseRef, isolatedBaseRef, nodeBaseImageRef, ...images.slice(1).map(image => `${repository}/${image}:${sha}`)],
        nodeBase,
        root: nodeRoot,
      });
      await published.run();
      expect(published.bakes[0].target["gateway-edge"].contexts).toEqual({
        "octogee-node-base": `docker-image://${nodeBaseImageRef}`,
      });
      expect(published.bakes[0].target["octogee-node-base"]).toBeUndefined();

      const missing = harness({
        existing: [baseRef, isolatedBaseRef, ...images.slice(1).map(image => `${repository}/${image}:${sha}`)],
        nodeBase,
        root: nodeRoot,
      });
      await missing.run();
      expect(missing.bakes[0].group.default.targets).toEqual(["octogee-node-base", "gateway-edge"]);
      expect(missing.bakes[0].target["octogee-node-base"].tags).toEqual([nodeBaseImageRef]);
      expect(missing.bakes[0].target["gateway-edge"].contexts).toEqual({
        "octogee-node-base": "target:octogee-node-base",
      });
    } finally {
      rmSync(nodeRoot, { recursive: true, force: true });
    }
  });

  it("bakes gateway-edge from the caller's image definition", async () => {
    const edge = { dockerfile: "consumer/edge/Dockerfile", context: "." };
    const { bakes, run } = harness({ existing: [baseRef, isolatedBaseRef, ...images.slice(1).map(image => `${repository}/${image}:${sha}`)], edge });
    await run();
    expect(bakes[0].target["gateway-edge"]).toMatchObject(edge);
  });

  it("salts each gateway fingerprint with the base it runs on", async () => {
    const { calls, run } = harness({ existing: [baseRef, isolatedBaseRef] });
    await run();
    expect(scriptCalls(calls, "image-fingerprint-reuse.sh").filter(call => call[1] === "check").map(call => [call[2], call.at(-1)])).toEqual([
      ["gateway-edge", ""], ["octogee-gateway", base], ["octogee-gateway-builder", isolatedBase],
    ]);
  });

  it("records and publishes nothing when the bake fails", async () => {
    const { calls, run } = harness({ bakeError: new Error("bake failed") });
    await expect(run()).rejects.toThrow("bake failed");
    expect(calls.at(-1)).toEqual(["bake"]);
  });
});
