import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { buildkitImagePaths, cloudBakePlan, copyPublished, copyPublishedAsync, digestsFromMetadata, imageManifest, imagePaths, mergeCommands, productFindings, resolvePublished } from "../ci/cloud-build.mjs";
import { IMAGE_BUILDS } from "../ci/image-build.mjs";

const root = fileURLToPath(new URL("../..", import.meta.url));
const registry = "ghcr.io/octogee-ai/octogee-cloud";
const sha = "a".repeat(40);
const images = ["glm-controller", "octogee-api", "llm-broker", "gateway-edge", "octogee-gateway", "vm-bridge", "provisioning-service", "npm-cache-proxy", "gateway-router", "mattermost-callback-router"];
const amd64Images = ["glm-controller", "octogee-api", "llm-broker", "gateway-edge", "octogee-gateway", "octogee-gateway-builder", "vm-bridge", "provisioning-service", "npm-cache-proxy", "gateway-router", "mattermost-callback-router"];
const plan = (overrides: Record<string, unknown> = {}) =>
  cloudBakePlan({ registry, sha, platform: "linux/arm64", root, ...overrides });
const fileSha256 = (path: string) => createHash("sha256").update(readFileSync(join(root, path))).digest("hex");
const digest = (n: number) => `sha256:${String(n).repeat(64).slice(0, 64)}`;

describe("public platform image plan", () => {
  it("pushes every platform image by digest for one platform from the platform tree", () => {
    const { group, target } = plan();
    expect(group.default.targets).toEqual(images);
    for (const name of images) {
      expect(target[name]).toMatchObject({
        context: root,
        platforms: ["linux/arm64"],
        output: [`type=image,name=${registry}/${name},push-by-digest=true,name-canonical=true,push=true`],
        attest: ["type=provenance,disabled=true", "type=sbom,disabled=true"],
        labels: { "org.opencontainers.image.revision": sha, "org.opencontainers.image.source": "https://github.com/octogee-ai/octogee-cloud" },
      });
      expect(target[name].tags).toBeUndefined();
    }
    expect(target["glm-controller"].dockerfile).toBe("fleet-controller/Dockerfile");
    expect(target["vm-bridge"].dockerfile).toBe("vm-bridge/Dockerfile");
    expect(target["provisioning-service"].dockerfile).toBe("provisioning-service/Dockerfile");
    expect(target["npm-cache-proxy"].dockerfile).toBe("npm-cache-proxy/Dockerfile");
    expect(target["gateway-router"].dockerfile).toBe("gateway-router/Dockerfile");
    expect(target["mattermost-callback-router"].dockerfile).toBe("mattermost-callback-router/Dockerfile");
    expect(target["octogee-gateway-base"].output).toEqual(["type=cacheonly"]);
    expect(target["octogee-gateway-system"].output).toEqual(["type=cacheonly"]);
  });

  it("builds the isolated gateway image on amd64 from an isolated base built in the same run and never published", () => {
    const { group, target } = plan({ platform: "linux/amd64" });
    expect(group.default.targets).toEqual(amd64Images);
    expect(target["octogee-gateway-builder"]).toMatchObject({
      dockerfile: "gateway/Dockerfile",
      platforms: ["linux/amd64"],
      output: [`type=image,name=${registry}/octogee-gateway-builder,push-by-digest=true,name-canonical=true,push=true`],
      contexts: {
        "octogee-gateway-base": "target:octogee-gateway-base",
        "octogee-gateway-builder-base": "target:octogee-gateway-builder-base",
        "octogee-gateway-system": "target:octogee-gateway-system",
      },
      args: { RUNTIME_BASE_IMAGE: "octogee-gateway-builder-base", IMAGE_PROFILE: "isolated" },
    });
    expect(target["octogee-gateway-builder-base"]).toMatchObject({
      dockerfile: "gateway/Dockerfile.isolated-base",
      platforms: ["linux/amd64"],
      output: ["type=cacheonly"],
      args: {
        BUILDER_TOOLCHAIN_LOCK_SHA256: fileSha256("gateway/isolated-toolchain/package-lock.json"),
        BUILDER_TOOL_GROUPS_SHA256: fileSha256("gateway/isolated-toolchain/groups.json"),
      },
    });
    expect(target["octogee-gateway-builder-base"].tags).toBeUndefined();
  });

  it("publishes no isolated gateway image for arm64, and builds no isolated base for the shared gateway alone", () => {
    expect(plan().target["octogee-gateway-builder"]).toBeUndefined();
    expect(plan().target["octogee-gateway-builder-base"]).toBeUndefined();
    const shared = plan({ platform: "linux/amd64", images: ["octogee-gateway"] }).target;
    expect(Object.keys(shared).sort()).toEqual(["octogee-gateway", "octogee-gateway-base", "octogee-gateway-system"]);
  });

  it("never takes a product overlay or product context, so every image builds from its Dockerfile's platform stages", () => {
    const { target } = plan();
    for (const definition of Object.values(target) as Array<{ contexts?: Record<string, string> }>) {
      expect(Object.entries(definition.contexts ?? {}).filter(([name, value]) => !((name.startsWith("octogee-gateway-") || name === "octogee-node-base") && value.startsWith("target:")))).toEqual([]);
    }
    expect(target["octogee-api"].contexts).toEqual({ "octogee-node-base": "target:octogee-node-base" });
    expect(target["octogee-api"].target).toBeUndefined();
    expect(target["glm-controller"].contexts).toBeUndefined();
    expect(target["octogee-node-base"]).toMatchObject({
      dockerfile: "docker/octogee-node-base/Dockerfile",
      output: ["type=cacheonly"],
    });
  });

  it.each([
    ["declares it as an empty stage", (context: string) => `FROM scratch AS ${context}\nFROM node\nCOPY --from=${context} / /packed/\n`, undefined],
    ["has no stage for it", (context: string) => `FROM node\nCOPY --from=${context} / /packed/\n`, "octogee-api needs build contexts outside the platform tree"],
  ])("builds an image without its product context only when its Dockerfile %s", (_case, dockerfile, refusal) => {
    const fixture = mkdtempSync(join(tmpdir(), "cloud-build-contexts-"));
    const definition = IMAGE_BUILDS["octogee-api"];
    IMAGE_BUILDS["octogee-api"] = { ...definition, contexts: { "packed-package": "packed" } };
    try {
      const contexts = ["packed-package"];
      mkdirSync(join(fixture, "platform-api"));
      writeFileSync(join(fixture, "platform-api/Dockerfile"), contexts.map(dockerfile).join(""));
      const build = () => plan({ root: fixture, images: ["octogee-api"] });
      if (refusal) expect(build).toThrow(`${refusal}: ${contexts.join(", ")}`);
      else expect(build().target["octogee-api"].contexts).toBeUndefined();
    } finally {
      IMAGE_BUILDS["octogee-api"] = definition;
      rmSync(fixture, { recursive: true, force: true });
    }
  });

  it("keeps its build cache in its own GitHub Actions scope and never in a registry", () => {
    const { target } = plan({ cache: "gha" });
    expect(target["glm-controller"]["cache-from"]).toEqual(["type=gha,scope=octogee-cloud-glm-controller-linux-arm64"]);
    expect(target["glm-controller"]["cache-to"]).toEqual(["type=gha,scope=octogee-cloud-glm-controller-linux-arm64,mode=max"]);
    for (const definition of Object.values(plan().target) as Array<Record<string, unknown>>) {
      expect(definition["cache-from"]).toBeUndefined();
      expect(definition["cache-to"]).toBeUndefined();
    }
  });

  it("leaves the isolated gateway and its base out of the GitHub Actions cache", () => {
    const { target } = plan({ platform: "linux/amd64", cache: "gha" });
    for (const name of ["octogee-gateway-builder-base", "octogee-gateway-builder"]) {
      expect(target[name]["cache-from"]).toBeUndefined();
      expect(target[name]["cache-to"]).toBeUndefined();
    }
    for (const name of ["octogee-gateway-base", "octogee-gateway-system", "octogee-gateway"]) {
      expect(target[name]["cache-to"]).toEqual([`type=gha,scope=octogee-cloud-${name}-linux-amd64,mode=max`]);
    }
  });

  it("caches every gateway target in the registry for refresh qualification and lets the gateway base reuse the installer cache", () => {
    const refreshRegistry = "us-central1-docker.pkg.dev/octogee/octogee";
    const { target } = plan({
      registry: refreshRegistry, platform: "linux/amd64", cache: "registry",
      images: ["octogee-gateway", "octogee-gateway-builder"], load: true, tagPrefix: `${refreshRegistry}/`,
    });
    for (const name of ["octogee-gateway-system", "octogee-gateway-builder-base", "octogee-gateway", "octogee-gateway-builder"]) {
      const ref = `type=registry,ref=${refreshRegistry}/cache/openclaw-refresh-${name}-linux-amd64:buildcache`;
      expect(target[name]["cache-from"]).toEqual([ref]);
      expect(target[name]["cache-to"]).toEqual([`${ref},mode=max`]);
    }
    expect(target["octogee-gateway-base"]["cache-from"]).toEqual([
      `type=registry,ref=${refreshRegistry}/cache/openclaw-refresh-octogee-gateway-base-linux-amd64:buildcache`,
      `type=registry,ref=${refreshRegistry}/cache/openclaw-refresh-installer-linux-amd64:buildcache`,
    ]);
    expect(target["octogee-gateway-base"]["cache-to"]).toEqual([
      `type=registry,ref=${refreshRegistry}/cache/openclaw-refresh-octogee-gateway-base-linux-amd64:buildcache,mode=max`,
    ]);
  });

  it("tags images under a prefix to push them to a local registry", () => {
    const { target } = plan({ push: true, tagPrefix: "kind-registry:5000/octogee/" });
    expect(target["gateway-edge"]).toMatchObject({ output: ["type=image,push=true"], tags: ["kind-registry:5000/octogee/gateway-edge:aaaaaaa"] });
    expect(target["octogee-gateway-base"].tags).toBeUndefined();
  });

  it("loads content-addressed gateway bases alongside qualified images when explicit base tags are requested", () => {
    const baseTag = `inputs-${"b".repeat(64)}`;
    const isolatedBaseTag = `${baseTag}-builder-${"c".repeat(12)}`;
    const { group, target } = plan({
      platform: "linux/amd64",
      images: ["octogee-gateway", "octogee-gateway-builder"],
      load: true,
      tagPrefix: "us-central1-docker.pkg.dev/octogee/octogee/",
      baseTag,
      isolatedBaseTag,
      runtimeMode: "node",
    });
    expect(group.default.targets).toEqual([
      "octogee-gateway-base", "octogee-gateway-builder-base", "octogee-gateway", "octogee-gateway-builder",
    ]);
    expect(target["octogee-gateway-base"]).toMatchObject({
      output: ["type=docker"],
      tags: [`us-central1-docker.pkg.dev/octogee/octogee/octogee-gateway-base:${baseTag}`],
    });
    expect(target["octogee-gateway-builder-base"]).toMatchObject({
      output: ["type=docker"],
      tags: [`us-central1-docker.pkg.dev/octogee/octogee/octogee-gateway-builder-base:${isolatedBaseTag}`],
    });
  });

  it("supports bun-aot runtimeMode explicitly and via gateway/openclaw-tarball/current.json", () => {
    const aotBaseTag = `inputs-aot-${"b".repeat(64)}`;
    const aotIsolatedBaseTag = `${aotBaseTag}-builder-${"c".repeat(12)}`;
    const { target } = plan({
      platform: "linux/amd64",
      images: ["octogee-gateway", "octogee-gateway-builder"],
      load: true,
      tagPrefix: "us-central1-docker.pkg.dev/octogee/octogee/",
      baseTag: aotBaseTag,
      isolatedBaseTag: aotIsolatedBaseTag,
      runtimeMode: "bun-aot",
    });
    expect(target["octogee-gateway-base"].args).toEqual({ OPENCLAW_RUNTIME_MODE: "bun-aot" });
    expect(target["octogee-gateway-base"].tags).toEqual([`us-central1-docker.pkg.dev/octogee/octogee/octogee-gateway-base:${aotBaseTag}`]);
    expect(target["octogee-gateway-builder-base"].args).toMatchObject({ OPENCLAW_RUNTIME_MODE: "bun-aot" });
    expect(target["octogee-gateway"].args).toMatchObject({ OPENCLAW_RUNTIME_MODE: "bun-aot" });
    expect(target["octogee-gateway-builder"].args).toMatchObject({ OPENCLAW_RUNTIME_MODE: "bun-aot" });

    const fixture = mkdtempSync(join(tmpdir(), "cloud-build-pin-runtime-"));
    try {
      mkdirSync(join(fixture, "gateway/openclaw-tarball"), { recursive: true });
      mkdirSync(join(fixture, "gateway/isolated-toolchain"), { recursive: true });
      writeFileSync(join(fixture, "gateway/Dockerfile"), "FROM scratch\n");
      writeFileSync(join(fixture, "gateway/Dockerfile.base"), "FROM scratch\n");
      writeFileSync(join(fixture, "gateway/Dockerfile.isolated-base"), "FROM scratch\n");
      writeFileSync(join(fixture, "gateway/isolated-toolchain/package-lock.json"), "{}\n");
      writeFileSync(join(fixture, "gateway/isolated-toolchain/groups.json"), "{}\n");
      writeFileSync(join(fixture, "gateway/openclaw-tarball/current.json"), JSON.stringify({ runtimeMode: "bun-aot" }));

      const fromPin = plan({ root: fixture, platform: "linux/amd64", images: ["octogee-gateway"] });
      expect(fromPin.target["octogee-gateway-base"].args).toEqual({ OPENCLAW_RUNTIME_MODE: "bun-aot" });
      expect(fromPin.target["octogee-gateway"].args).toMatchObject({ OPENCLAW_RUNTIME_MODE: "bun-aot" });

      const overridden = plan({ root: fixture, platform: "linux/amd64", images: ["octogee-gateway"], runtimeMode: "node" });
      expect(overridden.target["octogee-gateway-base"].args).toBeUndefined();
      expect(overridden.target["octogee-gateway"].args).not.toHaveProperty("OPENCLAW_RUNTIME_MODE");
    } finally {
      rmSync(fixture, { recursive: true, force: true });
    }
  });

  it.each([
    [{ push: true }, "tag prefix"],
    [{ push: true, load: true, tagPrefix: "x/" }, "either load or push"],
    [{ platform: "linux/amd64", images: ["octogee-gateway"], baseTag: `inputs-${"b".repeat(64)}` }, "Base image tags require load or push"],
    [{ platform: "linux/amd64", images: ["octogee-gateway"], load: true, tagPrefix: "x/", baseTag: "latest" }, "immutable gateway base tag"],
    [{ platform: "linux/amd64", images: ["octogee-gateway", "octogee-gateway-builder"], load: true, tagPrefix: "x/", runtimeMode: "node", baseTag: `inputs-${"b".repeat(64)}`, isolatedBaseTag: `inputs-${"d".repeat(64)}-builder-${"c".repeat(12)}` }, "must derive from the gateway base tag"],
    [{ platform: "linux/amd64", images: ["octogee-gateway"], load: true, tagPrefix: "x/", runtimeMode: "node", isolatedBaseTag: `inputs-${"b".repeat(64)}-builder-${"c".repeat(12)}` }, "octogee-gateway-builder-base is not in this build plan"],
    [{ platform: "linux/s390x" }, "Unsupported platform"],
    [{ images: ["artifact-worker"] }, "Unknown platform image"],
    [{ images: ["octogee-gateway-builder"] }, "octogee-gateway-builder is not published for linux/arm64"],
    [{ images: ["mattermost"] }, "Unknown platform image"],
    [{ sha: "abc" }, "full source SHA"],
  ])("refuses %j", (overrides, message) => {
    expect(() => plan(overrides)).toThrow(message);
  });
});

describe("public platform image manifest", () => {
  const perPlatform = (names: string[], offset: number) => Object.fromEntries(names.map((name, index) => [name, digest(index + offset)]));
  const digests = { "linux/amd64": perPlatform(amd64Images, 0) };

  it("reads each pushed digest from the bake metadata", () => {
    expect(digestsFromMetadata({ "gateway-edge": { "containerimage.digest": digest(1) } }, ["gateway-edge"])).toEqual({ "gateway-edge": digest(1) });
    expect(() => digestsFromMetadata({}, ["gateway-edge"])).toThrow("No pushed digest for gateway-edge");
  });

  it("tags one index per image from its amd64 digest, and publishes no arm64 image", () => {
    const commands = mergeCommands({ registry, sha, digests });
    expect(commands).toHaveLength(amd64Images.length);
    expect(commands[0]).toEqual([
      "buildx", "imagetools", "create", `--tag=${registry}/glm-controller:${sha}`, `--tag=${registry}/glm-controller:aaaaaaa`,
      `${registry}/glm-controller@${digest(0)}`,
    ]);
    expect(mergeCommands({ registry, sha, digests: { ...digests, "linux/arm64": perPlatform(images, 7) } })).toEqual(commands);
    expect(() => mergeCommands({ registry, sha, digests: {} })).toThrow("Missing linux/amd64 digests");
  });

  it("indexes the isolated gateway image from its amd64 digest alone", () => {
    const builder = mergeCommands({ registry, sha, digests }).find(command => command.includes(`--tag=${registry}/octogee-gateway-builder:${sha}`));
    expect(builder?.slice(5)).toEqual([`${registry}/octogee-gateway-builder@${digest(5)}`]);
    const { "octogee-gateway-builder": _missing, ...amd64 } = digests["linux/amd64"];
    expect(() => mergeCommands({ registry, sha, digests: { ...digests, "linux/amd64": amd64 } }))
      .toThrow("Missing linux/amd64 digest for octogee-gateway-builder");
  });

  it("records the index and platform digests of every image", () => {
    const indexes = Object.fromEntries(amd64Images.map(name => [name, digest(9)]));
    const manifest = imageManifest({ registry, sha, digests, indexes });
    expect(Object.keys(manifest.images)).toEqual(amd64Images);
    expect(manifest.images["vm-bridge"]).toEqual({
      image: `${registry}/vm-bridge@${digest(9)}`, tag: `${registry}/vm-bridge:${sha}`, digest: digest(9),
      platforms: { "linux/amd64": digest(6) },
    });
    expect(manifest.images["octogee-gateway-builder"].platforms).toEqual({ "linux/amd64": digest(5) });
    expect(() => imageManifest({ registry, sha, digests, indexes: {} })).toThrow("No index digest");
  });

  it("reads from the bake metadata the digests of the images its platform publishes", () => {
    const directory = mkdtempSync(join(tmpdir(), "cloud-build-metadata-"));
    try {
      const metadata = join(directory, "metadata.json");
      writeFileSync(metadata, JSON.stringify(Object.fromEntries(images.map((name, index) => [name, { "containerimage.digest": digest(index) }]))));
      const digestsFor = (platform: string) => spawnSync(process.execPath, ["scripts/ci/cloud-build.mjs", "digests", `--platform=${platform}`, `--metadata=${metadata}`], { cwd: root, encoding: "utf8" });
      const arm64 = digestsFor("linux/arm64");
      expect(arm64.status, arm64.stderr).toBe(0);
      expect(JSON.parse(arm64.stdout)).toEqual({ platform: "linux/arm64", images: Object.fromEntries(images.map((name, index) => [name, digest(index)])) });
      const amd64 = digestsFor("linux/amd64");
      expect(amd64.status).not.toBe(0);
      expect(amd64.stderr).toContain("No pushed digest for octogee-gateway-builder");
    } finally {
      rmSync(directory, { recursive: true, force: true });
    }
  });
});

const withTools = async (tools: Record<string, string>, run: () => unknown) => {
  const bin = mkdtempSync(join(tmpdir(), "cloud-build-tools-"));
  const path = process.env.PATH;
  try {
    for (const [name, script] of Object.entries(tools)) {
      writeFileSync(join(bin, name), `#!/bin/sh\n${script}\n`);
      chmodSync(join(bin, name), 0o755);
    }
    process.env.PATH = `${bin}:${path}`;
    return await run();
  } finally {
    process.env.PATH = path;
    rmSync(bin, { recursive: true, force: true });
  }
};

describe("published image copy", () => {
  const amd64Only = JSON.stringify({ manifests: [{ digest: digest(1), platform: { os: "linux", architecture: "amd64" } }] });
  const copy = () => copyPublished({ registry, sha, platform: "linux/arm64", tagPrefix: "localhost:5001/octogee/", images: ["glm-controller"] });

  it("refuses an image that was not published for the host's platform, and copies nothing", async () => {
    const docker = `case "$3" in inspect) echo '${amd64Only}' ;; create) exit 9 ;; esac`;
    await expect(withTools({ docker }, copy)).rejects.toThrow(`${registry}/glm-controller:${sha} has no linux/arm64 image`);
  });

  it("explains that the commit's build did not publish and where to find a commit that did", async () => {
    const docker = `echo "ERROR: ${registry}/glm-controller:${sha}: not found" >&2; exit 1`;
    const failure = withTools({ docker }, copy);
    await expect(failure).rejects.toThrow(`Commit ${sha} has no published images: its Build main run did not publish ${registry}/glm-controller:${sha}`);
    await expect(failure).rejects.toThrow("https://github.com/octogee-ai/octogee-cloud/releases/latest");
    await expect(failure).rejects.toThrow("https://github.com/octogee-ai/octogee-cloud/actions/workflows/build-main.yml?query=branch%3Amain+is%3Asuccess");
    await expect(failure).rejects.toThrow(`run Build main with workflow_dispatch on a branch or tag at ${sha}`);
  });

  it("reports any other registry error as the registry gave it", async () => {
    const docker = `echo "ERROR: unexpected status 401 Unauthorized" >&2; exit 1`;
    const failure = withTools({ docker }, copy);
    await expect(failure).rejects.toThrow(`Could not read ${registry}/glm-controller:${sha}: ERROR: unexpected status 401 Unauthorized`);
    await expect(failure).rejects.not.toThrow("has no published images");
  });

  it("resolves the published digests for a platform without copying them", async () => {
    const directory = mkdtempSync(join(tmpdir(), "cloud-build-resolve-"));
    try {
      const calls = join(directory, "calls");
      const index = JSON.stringify({ manifests: [{ digest: digest(1), platform: { os: "linux", architecture: "amd64" } }] });
      const docker = `echo "$*" >> ${calls}; case "$3" in inspect) echo '${index}' ;; *) exit 9 ;; esac`;
      const resolved = await withTools({ docker }, () => resolvePublished({ registry, sha, platform: "linux/amd64", images: ["octogee-api", "gateway-edge"] }));
      expect(resolved).toEqual({ "octogee-api": digest(1), "gateway-edge": digest(1) });
      expect(readFileSync(calls, "utf8")).not.toContain("create");
    } finally {
      rmSync(directory, { recursive: true, force: true });
    }
  });

  it("copies by default every image published for the host's platform", async () => {
    const directory = mkdtempSync(join(tmpdir(), "cloud-build-copy-"));
    try {
      const calls = join(directory, "calls");
      const index = JSON.stringify({ manifests: [{ digest: digest(1), platform: { os: "linux", architecture: "amd64" } }] });
      const docker = `echo "$*" >> ${calls}; case "$3" in inspect) echo '${index}' ;; esac`;
      const copied = await withTools({ docker }, () => copyPublished({ registry, sha, platform: "linux/amd64", tagPrefix: "x/" })) as { images: Record<string, string> };
      expect(Object.keys(copied.images)).toEqual(amd64Images);
      expect(readFileSync(calls, "utf8")).toContain(`--tag=x/octogee-gateway-builder:aaaaaaa ${registry}/octogee-gateway-builder@${digest(1)}`);

      const copiedAsync = await withTools({ docker }, () => copyPublishedAsync({ registry, sha, platform: "linux/amd64", tagPrefix: "y/" })) as { images: Record<string, string> };
      expect(Object.keys(copiedAsync.images)).toEqual(amd64Images);
      expect(readFileSync(calls, "utf8")).toContain(`--tag=y/octogee-gateway-builder:aaaaaaa ${registry}/octogee-gateway-builder@${digest(1)}`);
    } finally {
      rmSync(directory, { recursive: true, force: true });
    }
  });

  it.each([
    [{ tagPrefix: "" }, "tag prefix"],
    [{ sha: "abc" }, "full source SHA"],
    [{ images: ["artifact-worker"] }, "Unknown platform image"],
    [{ images: ["vm-bridge", "octogee-gateway-builder"] }, "octogee-gateway-builder is not published for linux/arm64"],
  ])("refuses %j", (overrides, message) => {
    expect(() => copyPublished({ registry, sha, platform: "linux/arm64", tagPrefix: "x/", ...overrides })).toThrow(message);
  });
});

describe("image file listing", () => {
  const docker = (exportStep: string) =>
    `case "$1" in create) echo container-1 ;; export) ${exportStep} ;; rm) exit 0 ;; esac`;

  it("lists the files of an exported image", async () => {
    await expect(withTools({ docker: docker("exit 0"), tar: "printf 'app/\\napp/main.js\\n'" }, () => imagePaths("image@sha256:1")))
      .resolves.toEqual(["app/", "app/main.js"]);
  });

  it("fails when the export fails instead of checking an empty listing", async () => {
    await expect(withTools({ docker: docker("exit 3"), tar: "cat > /dev/null" }, () => imagePaths("image@sha256:1")))
      .rejects.toThrow("docker export image@sha256:1 exited 3");
  });

  it("fails when an image lists no files", async () => {
    await expect(withTools({ docker: docker("exit 0"), tar: "cat > /dev/null" }, () => imagePaths("image@sha256:1")))
      .rejects.toThrow("image@sha256:1 lists no files");
  });
});

describe("image file listing from the build's existing snapshots", () => {
  const image = `${registry}/octogee-gateway@${digest(1)}`;
  const docker = (body: string) => `
    test "$1 $2" = 'buildx build' || exit 91
    destination=''
    for arg in "$@"; do
      case "$arg" in --output=type=local,dest=*) destination="\${arg#--output=type=local,dest=}" ;; esac
    done
    test -n "$destination" || exit 92
    ${body}
  `;

  it("reads the full path inventory from an immutable image without pulling into the Docker daemon", async () => {
    const script = docker(`printf '%s' '["app/core/dist/main.js","usr/bin/node","opt/product/private.js"]' > "$destination/paths.json"`);
    await expect(withTools({ docker: script }, () => buildkitImagePaths(image, "linux/arm64")))
      .resolves.toEqual(["app/core/dist/main.js", "usr/bin/node", "opt/product/private.js"]);
  });

  it.each([
    ["exit 7", "exited 7"],
    ["printf '[]' > \"$destination/paths.json\"", "lists no files"],
    ["printf '{}' > \"$destination/paths.json\"", "Invalid image path inventory"],
  ])("fails closed when the inventory cannot be produced: %s", async (body, error) => {
    await expect(withTools({ docker: docker(body) }, () => buildkitImagePaths(image, "linux/arm64"))).rejects.toThrow(error);
  });

  it("requires a digest and a supported platform", async () => {
    await expect(buildkitImagePaths(`${registry}/octogee-gateway:latest`, "linux/arm64")).rejects.toThrow("immutable image digest");
    await expect(buildkitImagePaths(image, "linux/s390x")).rejects.toThrow("Unsupported platform");
  });
});

describe("product tripwire", () => {
  const source = new Set([
    "core/src/identity-provider.ts", "shared/types/user.ts",
    "gateway/extensions/platform/octogee-chat-tools",
  ]);
  const exists = (path: string) => source.has(path);

  it("passes files that come from the platform tree, system files, Bun AOT OpenClaw runtime, and third-party packages", () => {
    expect(productFindings([
      "app/core/dist/identity-provider.js",
      "octogee/shared/dist/types/user.d.ts",
      "octogee/extensions/octogee-chat-tools/index.ts",
      "app/node_modules/express/index.js",
      "usr/local/lib/node_modules/openclaw/dist/product/x.js",
      "opt/openclaw-aot/openclaw",
      "opt/openclaw-aot/runtime/dist/product/x.js",
      "app/gateway-edge/dist/",
    ], exists)).toEqual([]);
  });

  it("allows the broker and controller binaries and reports leftover JavaScript", () => {
    const oldPaths = [
      "app/fleet-controller/dist/main.js",
      "app/fleet-controller/src/main.ts",
      "app/llm-broker/dist/main.js",
      "app/llm-broker/src/main.ts",
    ];
    expect(productFindings(["llm-broker", "octogee-fleet-controller", ...oldPaths], exists)).toEqual(oldPaths);
  });

  it("allows the gateway-edge binary and reports leftover gateway-edge JavaScript", () => {
    const oldPaths = ["app/gateway-edge/dist/main.js", "app/gateway-edge/src/index.ts"];
    expect(productFindings(["usr/local/bin/octogee-gateway-edge", ...oldPaths], exists)).toEqual(oldPaths);
  });

  it("traces the provisioning service's compiled modules back to its own source", () => {
    const withService = (path: string) => exists(path) || path === "provisioning-service/src/main.ts";
    expect(productFindings([
      "app/provisioning-service/dist/src/main.js",
      "app/provisioning-service/dist/src/main.js.map",
      "app/provisioning-service/dist/src/product-offer.js",
    ], withService)).toEqual(["app/provisioning-service/dist/src/product-offer.js"]);
  });

  it("traces copied Project Home assets back to platform-api/project-home and flags leftover JS", () => {
    const imageDirectory = "workspace/platform-api/project-home";
    const unexpectedAsset = `${imageDirectory}/unexpected.css`;
    expect(productFindings([
      `${imageDirectory}/index.html`,
      `${imageDirectory}/project-home.css`,
      `${imageDirectory}/project-home.js`,
      unexpectedAsset,
    ], path => existsSync(join(root, path)))).toEqual([unexpectedAsset]);

    expect(productFindings([
      "workspace/platform-api/dist/octogee-api/src/main.js",
      "workspace/platform-api/src/main.ts",
    ], path => existsSync(join(root, path)))).toEqual([
      "workspace/platform-api/dist/octogee-api/src/main.js",
      "workspace/platform-api/src/main.ts",
    ]);
  });

  it("flags compiled or copied modules with no platform source, product directories and product packages", () => {
    expect(productFindings([
      "app/gateway-edge/dist/gateway-edge/src/product-main.js",
      "app/gateway-edge/src/signup-offer.ts",
      "app/core/dist/product-deletion-context.js",
      "octogee/scripts/product/lib/octogee-entitlements.ts",
      "octogee/extensions/octogee-board-tools/index.ts",
      "app/node_modules/@octogee/product-core/dist/index.js",
    ], exists)).toEqual([
      "app/core/dist/product-deletion-context.js",
      "app/gateway-edge/dist/gateway-edge/src/product-main.js",
      "app/gateway-edge/src/signup-offer.ts",
      "app/node_modules/@octogee/product-core/dist/index.js",
      "octogee/extensions/octogee-board-tools/index.ts",
      "octogee/scripts/product/lib/octogee-entitlements.ts",
    ]);
  });
});
