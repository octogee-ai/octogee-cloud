import { spawn, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdtempSync, readFileSync, readdirSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, relative } from "node:path";
import { setTimeout } from "node:timers/promises";
import { fileURLToPath, pathToFileURL } from "node:url";
import { IMAGE_BUILDS, NODE_BASE_DOCKERFILE, NODE_BASE_IMAGE, PLATFORM_CONTEXT, dockerfileUsesNodeBase, imagePlan } from "./image-build.mjs";
import { PLATFORM_IMAGES, PLATFORMS, PUBLISHED_PLATFORMS, SOURCE_REPOSITORY } from "../distribution/images.mjs";
import { gatewayBakePlan } from "./gateway-bake.mjs";

export { PLATFORM_IMAGES, PLATFORMS, PUBLISHED_PLATFORMS, SOURCE_REPOSITORY } from "../distribution/images.mjs";
export const CACHE_PREFIX = "octogee-cloud";

const VM_BRIDGE = { dockerfile: "vm-bridge/Dockerfile", args: {} };
const GATEWAY_BASE = "octogee-gateway-base";
const GATEWAY_SYSTEM = "octogee-gateway-system";
const ISOLATED_BASE = "octogee-gateway-builder-base";
const ISOLATED_GATEWAY = "octogee-gateway-builder";
const unpublished = [GATEWAY_BASE, GATEWAY_SYSTEM, ISOLATED_BASE, NODE_BASE_IMAGE];
const uncached = [ISOLATED_BASE, ISOLATED_GATEWAY];
const stageContexts = new Set(unpublished);
const stagesOf = { "octogee-gateway": [GATEWAY_BASE, GATEWAY_SYSTEM], [ISOLATED_GATEWAY]: [GATEWAY_BASE, GATEWAY_SYSTEM, ISOLATED_BASE] };
const placeholderAotBase = `inputs-aot-${"0".repeat(64)}`;
const RUNTIME_MODES = ["bun-aot"];
const ISOLATED_TOOLCHAIN = "gateway/isolated-toolchain";

function readPinnedRuntimeMode(root) {
  const pinPath = join(root, "gateway/openclaw-tarball/current.json");
  if (!existsSync(pinPath)) return "bun-aot";
  const pin = JSON.parse(readFileSync(pinPath, "utf8"));
  return pin.runtimeMode ?? "bun-aot";
}

const imagePlatforms = { [ISOLATED_GATEWAY]: ["linux/amd64"] };
export const platformsOf = name => imagePlatforms[name] ?? PLATFORMS;
export const imagesFor = platform => PLATFORM_IMAGES.filter(name => platformsOf(name).includes(platform));

function checkImages(images, platform) {
  const unknown = images.filter(image => !PLATFORM_IMAGES.includes(image));
  if (unknown.length) throw new Error(`Unknown platform image: ${unknown.join(", ")}`);
  const elsewhere = images.filter(image => !platformsOf(image).includes(platform));
  if (elsewhere.length) throw new Error(`${elsewhere.join(", ")} is not published for ${platform}`);
}

function checkInputs({ registry, sha, platform, runtimeMode = "bun-aot" }) {
  if (!/^[a-f0-9]{40}$/.test(sha ?? "")) throw new Error("A full source SHA is required");
  if (!/^[a-z0-9.-]+\/[a-z0-9-]+\/[a-z0-9-]+$/.test(registry ?? "")) throw new Error("Invalid registry repository");
  if (!PLATFORMS.includes(platform)) throw new Error(`Unsupported platform: ${platform}`);
  if (!RUNTIME_MODES.includes(runtimeMode)) throw new Error(`Unsupported OpenClaw runtime mode: ${runtimeMode}`);
}

function toolchainPins(root) {
  const sha256 = file => createHash("sha256").update(readFileSync(join(root, ISOLATED_TOOLCHAIN, file))).digest("hex");
  return { lockSha256: sha256("package-lock.json"), groupsSha256: sha256("groups.json") };
}

function gatewayTargets(registry, sha, root, wanted, runtimeMode) {
  const isolated = wanted.has(ISOLATED_GATEWAY);
  const base = placeholderAotBase;
  return gatewayBakePlan({
    repository: registry, sha, base, isolatedBase: `${base}-builder-${"0".repeat(12)}`, runtimeMode,
    toolchain: isolated ? toolchainPins(root) : {},
    build: { base: true, isolatedBase: isolated, images: ["gateway-edge", "octogee-gateway", ISOLATED_GATEWAY].filter(name => wanted.has(name)) },
  }, root).target;
}

function singleTarget(name, registry, sha, root) {
  const definition = IMAGE_BUILDS[name];
  if (!definition) throw new Error(`Missing platform image definition: ${name}`);
  if (definition.context !== PLATFORM_CONTEXT) throw new Error(`${name} does not build from the platform tree`);
  if (definition.target) throw new Error(`${name} builds a named target, which the platform build does not publish`);
  const plan = imagePlan(name, { repository: registry, sha }, root);
  const dockerfile = relative(PLATFORM_CONTEXT, plan.dockerfile);
  if (!existsSync(join(root, dockerfile))) throw new Error(`${name} has no Dockerfile at ${dockerfile}`);
  const stages = new Set([...readFileSync(join(root, dockerfile), "utf8").matchAll(/^FROM\s+\S+\s+AS\s+(\S+)\s*$/gim)].map(match => match[1].toLowerCase()));
  const missing = Object.keys(plan.contexts ?? {}).filter(context => !stages.has(context));
  if (missing.length) throw new Error(`${name} needs build contexts outside the platform tree: ${missing.join(", ")}`);
  const contexts = dockerfileUsesNodeBase(join(root, dockerfile)) ? { [NODE_BASE_IMAGE]: `target:${NODE_BASE_IMAGE}` } : undefined;
  return { dockerfile, ...(contexts ? { contexts } : {}), args: plan.buildArgs, labels: plan.labels };
}

function checkContexts(name, contexts = {}) {
  const outside = Object.keys(contexts).filter(context => !stageContexts.has(context));
  if (outside.length) throw new Error(`${name} needs build contexts outside the platform tree: ${outside.join(", ")}`);
}

function cacheFor(cache, name, platform, registry) {
  const suffix = platform.replace("/", "-");
  if (cache === "gha") {
    if (uncached.includes(name)) return {};
    const scope = `${CACHE_PREFIX}-${name}-${suffix}`;
    return { "cache-from": [`type=gha,scope=${scope}`], "cache-to": [`type=gha,scope=${scope},mode=max`] };
  }
  if (cache === "registry") {
    const ref = target => `type=registry,ref=${registry}/cache/openclaw-refresh-${target}-${suffix}:buildcache`;
    const extraFrom = name === GATEWAY_BASE ? [ref("installer")] : [];
    return { "cache-from": [ref(name), ...extraFrom], "cache-to": [`${ref(name)},mode=max`] };
  }
  if (cache === "registry-main") {
    const ref = target => `type=registry,ref=${registry}/cache/${CACHE_PREFIX}-${target}-${suffix}:buildcache`;
    return { "cache-from": [ref(name)], "cache-to": [`${ref(name)},mode=max`] };
  }
  return {};
}

const BASE_TAG_PATTERNS = {
  base: /^inputs-aot-[a-f0-9]{64}$/,
  isolated: /^inputs-aot-[a-f0-9]{64}-builder-[a-f0-9]{12}$/,
};

function resolvedBaseTags({ load, push, tagPrefix, baseTag, isolatedBaseTag }, wanted) {
  if (!baseTag && !isolatedBaseTag) return {};
  if (!load && !push) throw new Error("Base image tags require load or push");
  if (!tagPrefix) throw new Error("A tag prefix is required to load or push tagged images");
  const tags = {};
  if (baseTag) {
    if (!BASE_TAG_PATTERNS.base.test(baseTag)) throw new Error("An immutable gateway base tag is required");
    if (!wanted.has(GATEWAY_BASE)) throw new Error(`${GATEWAY_BASE} is not in this build plan`);
    tags[GATEWAY_BASE] = baseTag;
  }
  if (isolatedBaseTag) {
    if (!BASE_TAG_PATTERNS.isolated.test(isolatedBaseTag)) throw new Error("An immutable isolated gateway base tag is required");
    if (baseTag && !isolatedBaseTag.startsWith(`${baseTag}-`)) throw new Error("Isolated gateway base tag must derive from the gateway base tag");
    if (!wanted.has(ISOLATED_BASE)) throw new Error(`${ISOLATED_BASE} is not in this build plan`);
    tags[ISOLATED_BASE] = isolatedBaseTag;
  }
  return tags;
}

function outputFor({ name, registry, push, load, tagPrefix, short, baseTags }) {
  if (baseTags?.[name]) return { output: [load ? "type=docker" : "type=image,push=true"], tags: [`${tagPrefix}${name}:${baseTags[name]}`] };
  if (unpublished.includes(name)) return { output: ["type=cacheonly"] };
  if (load || push) {
    if (!tagPrefix) throw new Error("A tag prefix is required to load or push tagged images");
    return { output: [load ? "type=docker" : "type=image,push=true"], tags: [`${tagPrefix}${name}:${short}`] };
  }
  return { output: [`type=image,name=${registry}/${name},push-by-digest=true,name-canonical=true,push=true`] };
}

const planOptions = ({
  registry, sha, platform, root = ".", context = root, load = false, push = false, tagPrefix = "", cache = "",
  baseTag = "", isolatedBaseTag = "", runtimeMode = readPinnedRuntimeMode(root), images = imagesFor(platform),
}) => ({ registry, sha, platform, root, context, load, push, tagPrefix, cache, baseTag, isolatedBaseTag, runtimeMode, images });

const revisionLabel = sha => ({ labels: { "org.opencontainers.image.revision": sha } });

function sourceFor(name, gateway, { registry, sha, root }) {
  if (gateway[name]) return gateway[name];
  if (name === "vm-bridge") return { ...VM_BRIDGE, ...revisionLabel(sha) };
  return singleTarget(name, registry, sha, root);
}

function bakeTarget(name, source, options) {
  const { platform, root, context, cache, sha } = options;
  const { tags: _tags, output: _output, "cache-from": _from, "cache-to": _to, platforms: _platforms, attest: _attest, context: _context, ...definition } = source;
  checkContexts(name, definition.contexts);
  if (definition.contexts && Object.keys(definition.contexts).length === 0) delete definition.contexts;
  if (!existsSync(join(root, definition.dockerfile))) throw new Error(`${name} has no Dockerfile at ${definition.dockerfile}`);
  return {
    ...definition, context, platforms: [platform], ...outputFor({ ...options, name, short: sha.slice(0, 7) }), ...cacheFor(cache, name, platform, options.registry),
    attest: ["type=provenance,disabled=true", "type=sbom,disabled=true"],
    labels: { ...definition.labels, "org.opencontainers.image.source": SOURCE_REPOSITORY },
  };
}

export function cloudBakePlan(input) {
  const options = planOptions(input);
  const { registry, sha, platform, root, load, push, runtimeMode, images } = options;
  checkInputs({ registry, sha, platform, runtimeMode });
  if (load && push) throw new Error("Choose either load or push");
  checkImages(images, platform);
  const wanted = new Set(images);
  for (const image of images) (stagesOf[image] ?? []).forEach(stage => wanted.add(stage));
  const baseTags = resolvedBaseTags(options, wanted);
  const gateway = [...wanted].some(name => name.startsWith("octogee-gateway") || name === "gateway-edge") ? gatewayTargets(registry, sha, root, wanted, runtimeMode) : {};
  const target = Object.fromEntries([...wanted].map(name => [name, bakeTarget(name, sourceFor(name, gateway, options), { ...options, baseTags })]));
  if (Object.values(target).some(definition => definition.contexts?.[NODE_BASE_IMAGE] === `target:${NODE_BASE_IMAGE}`)) {
    target[NODE_BASE_IMAGE] = bakeTarget(NODE_BASE_IMAGE, { dockerfile: NODE_BASE_DOCKERFILE }, { ...options, baseTags });
  }
  return { group: { default: { targets: [...Object.keys(baseTags), ...images] } }, target };
}

export function digestsFromMetadata(metadata, images = PLATFORM_IMAGES) {
  return Object.fromEntries(images.map(name => {
    const digest = metadata[name]?.["containerimage.digest"];
    if (!/^sha256:[a-f0-9]{64}$/.test(digest ?? "")) throw new Error(`No pushed digest for ${name}`);
    return [name, digest];
  }));
}

export function mergeCommands({ registry, sha, digests }) {
  const platforms = Object.keys(digests);
  for (const platform of PUBLISHED_PLATFORMS) if (!platforms.includes(platform)) throw new Error(`Missing ${platform} digests`);
  return PLATFORM_IMAGES.map(name => [
    "buildx", "imagetools", "create", `--tag=${registry}/${name}:${sha}`, `--tag=${registry}/${name}:${sha.slice(0, 7)}`,
    ...PUBLISHED_PLATFORMS.map(platform => {
      const digest = digests[platform][name];
      if (!digest) throw new Error(`Missing ${platform} digest for ${name}`);
      return `${registry}/${name}@${digest}`;
    }),
  ]);
}

export function imageManifest({ registry, sha, digests, indexes }) {
  return {
    sha, registry, source: SOURCE_REPOSITORY,
    images: Object.fromEntries(PLATFORM_IMAGES.map(name => {
      if (!/^sha256:[a-f0-9]{64}$/.test(indexes[name] ?? "")) throw new Error(`No index digest for ${name}`);
      return [name, {
        image: `${registry}/${name}@${indexes[name]}`, tag: `${registry}/${name}:${sha}`, digest: indexes[name],
        platforms: Object.fromEntries(PUBLISHED_PLATFORMS.map(platform => [platform, digests[platform][name]])),
      }];
    })),
  };
}

export function readDigestDirectory(directory) {
  const digests = {};
  for (const file of readdirSync(directory).filter(entry => entry.endsWith(".json"))) {
    const { platform, images } = JSON.parse(readFileSync(join(directory, file), "utf8"));
    if (!PUBLISHED_PLATFORMS.includes(platform) || !images || typeof images !== "object" || Array.isArray(images)) {
      throw new Error(`Unexpected digest file ${file}`);
    }
    const existing = (digests[platform] ??= {});
    for (const [name, digest] of Object.entries(images)) {
      if (Object.hasOwn(existing, name)) throw new Error(`Duplicate ${platform} digest for ${name} in ${file}`);
      existing[name] = digest;
    }
  }
  return digests;
}

const sourceRules = [
  [/(?:^|\/)platform-api\/(project-home\/.+)$/, path => [`platform-api/${path}`]],
  [/(?:^|\/)provisioning-service\/dist\/(src\/.+?)(?:\.d\.ts|\.js\.map|\.js)$/, path => [`provisioning-service/${path}.ts`]],
  [/(?:^|\/)shared\/dist\/(.+?)(?:\.d\.ts|\.js\.map|\.js)$/, path => [`shared/${path}.ts`]],
  [/^octogee\/extensions\/([^/]+)\//, extension => [`gateway/extensions/platform/${extension}`]],
];

export function productFindings(paths, exists) {
  const findings = new Set();
  for (const raw of paths) {
    const path = raw.replace(/^\.?\//, "");
    if (path.endsWith("/") || path.startsWith("usr/") || path.startsWith("opt/openclaw-aot/")) continue;
    if (/(?:^|\/)node_modules\/@octogee\/product-/.test(path)) { findings.add(path); continue; }
    if (path.includes("node_modules/")) continue;
    if (/(?:^|\/)(?:llm-broker|fleet-controller|gateway-edge|platform-api|octogee-api)\/(?:src|dist)\//.test(path)) { findings.add(path); continue; }
    if (path.split("/").includes("product")) { findings.add(path); continue; }
    for (const [pattern, sources] of sourceRules) {
      const match = path.match(pattern);
      if (!match) continue;
      if (!sources(match[1]).some(exists)) findings.add(path);
      break;
    }
  }
  return [...findings].sort();
}

const tool = (command, args, stdio) => spawn(command, args, { stdio });

function exited(child, label) {
  return new Promise((resolve, reject) => {
    child.on("error", reject);
    child.on("close", code => (code === 0 ? resolve() : reject(new Error(`${label} exited ${code}`))));
  });
}

function collect(stream) {
  let text = "";
  stream.on("data", chunk => { text += chunk; });
  return () => text;
}

const REGISTRY_ATTEMPTS = 5;
const NOT_YET_VISIBLE = /^ERROR: .*[^"]: not found$|^unknown: blob unknown to registry/m;

async function dockerOncePushed(args, { label = `docker ${args.slice(0, 3).join(" ")}`, pause = 60 } = {}) {
  for (let attempt = 1; ; attempt++) {
    const child = tool("docker", args, ["ignore", "pipe", "pipe"]);
    const stdout = collect(child.stdout);
    const stderr = collect(child.stderr);
    child.stderr.pipe(process.stderr, { end: false });
    try {
      await exited(child, label);
      return stdout();
    } catch (error) {
      if (attempt === REGISTRY_ATTEMPTS || !NOT_YET_VISIBLE.test(stderr())) throw error;
      process.stderr.write(`${error.message}\nThe registry can take minutes to show what was just pushed. Trying again in ${pause} seconds.\n`);
      await setTimeout(pause * 1000);
    }
  }
}

export async function imagePaths(image) {
  const create = tool("docker", ["create", image], ["ignore", "pipe", "inherit"]);
  const id = collect(create.stdout);
  await exited(create, `docker create ${image}`);
  const container = id().trim();
  try {
    const exported = tool("docker", ["export", container], ["ignore", "pipe", "inherit"]);
    const tar = tool("tar", ["-t"], ["pipe", "pipe", "inherit"]);
    exported.stdout.pipe(tar.stdin);
    tar.stdin.on("error", () => {}).on("close", () => exported.stdout.resume());
    const listing = collect(tar.stdout);
    const ends = await Promise.allSettled([exited(exported, `docker export ${image}`), exited(tar, `listing ${image}`)]);
    const failed = ends.find(end => end.status === "rejected");
    if (failed) throw failed.reason;
    const paths = listing().split("\n").filter(Boolean);
    if (!paths.length) throw new Error(`${image} lists no files`);
    return paths;
  } finally {
    await exited(tool("docker", ["rm", container], "ignore"), `docker rm ${container}`);
  }
}

export async function buildkitImagePaths(image, platform, { pause } = {}) {
  if (!/@sha256:[a-f0-9]{64}$/.test(image)) throw new Error("An immutable image digest is required");
  if (!PLATFORMS.includes(platform)) throw new Error(`Unsupported platform: ${platform}`);
  const directory = mkdtempSync(join(tmpdir(), "image-paths-"));
  try {
    const dockerfile = fileURLToPath(new URL("./image-paths.Dockerfile", import.meta.url));
    await dockerOncePushed([
      "buildx", "build", `--file=${dockerfile}`, `--platform=${platform}`,
      `--build-context=subject=docker-image://${image}`, `--output=type=local,dest=${directory}`, dirname(dockerfile),
    ], { label: `Listing ${image}`, pause });
    const paths = JSON.parse(readFileSync(join(directory, "paths.json"), "utf8"));
    if (!Array.isArray(paths) || paths.some(path => typeof path !== "string" || !path)) throw new Error(`Invalid image path inventory for ${image}`);
    if (!paths.length) throw new Error(`${image} lists no files`);
    return paths;
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}

function docker(args) {
  // eslint-disable-next-line sonarjs/no-os-command-from-path -- docker is the build runner's own tool.
  const result = spawnSync("docker", args, { encoding: "utf8", stdio: ["ignore", "pipe", "inherit"] });
  if (result.status !== 0) throw new Error(`docker ${args.slice(0, 3).join(" ")} exited ${result.status}`);
  return result.stdout;
}

async function dockerAsync(args) {
  // eslint-disable-next-line sonarjs/no-os-command-from-path -- docker is the build runner's own tool.
  const child = spawn("docker", args, { stdio: ["ignore", "pipe", "inherit"] });
  const stdout = collect(child.stdout);
  await exited(child, `docker ${args.slice(0, 3).join(" ")}`);
  return stdout();
}

async function mapConcurrent(items, limit, worker) {
  const results = new Array(items.length);
  const errors = [];
  let next = 0;
  const runWorker = async () => {
    while (next < items.length) {
      const index = next++;
      try {
        results[index] = await worker(items[index], index);
      } catch (error) {
        errors[index] = error;
        next = items.length;
      }
    }
  };
  await Promise.all(Array.from({ length: Math.min(limit, items.length) }, runWorker));
  const failed = errors.find(Boolean);
  if (failed) throw failed;
  return results;
}

function options(argv) {
  return Object.fromEntries(argv.filter(arg => arg.startsWith("--")).map(arg => {
    const [key, ...value] = arg.slice(2).split("=");
    return [key, value.length ? value.join("=") : true];
  }));
}

function unbuiltCommit(sha, reference) {
  return new Error([
    `Commit ${sha} has no published images: its Build main run did not publish ${reference}. The run was cancelled, failed or is still running.`,
    `Check out the latest release (${SOURCE_REPOSITORY}/releases/latest) or main's newest built commit`,
    `(${SOURCE_REPOSITORY}/actions/workflows/build-main.yml?query=branch%3Amain+is%3Asuccess) and install again,`,
    `or ask a maintainer to run Build main with workflow_dispatch on a branch or tag at ${sha}.`,
  ].join("\n"));
}

function publishedIndex(reference, sha) {
  // eslint-disable-next-line sonarjs/no-os-command-from-path -- docker is the operator's own tool.
  const result = spawnSync("docker", ["buildx", "imagetools", "inspect", reference, "--raw"], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  if (result.status === 0) return JSON.parse(result.stdout);
  const error = (result.stderr ?? "").trim() || `docker exited ${result.status}`;
  if (/: not found$/m.test(error)) throw unbuiltCommit(sha, reference);
  throw new Error(`Could not read ${reference}: ${error}`);
}

function platformDigest(index, platform, reference) {
  const [os, architecture] = platform.split("/");
  const manifest = (index.manifests ?? []).find(entry => entry.platform?.os === os && entry.platform?.architecture === architecture);
  if (!/^sha256:[a-f0-9]{64}$/.test(manifest?.digest ?? "")) throw new Error(`${reference} has no ${platform} image`);
  return manifest.digest;
}

export function resolvePublished({ registry, sha, platform, manifest, images = imagesFor(platform) }) {
  checkInputs({ registry, sha, platform });
  checkImages(images, platform);
  const build = manifest === undefined ? undefined : JSON.parse(readFileSync(manifest, "utf8"));
  if (manifest !== undefined && (build?.sha !== sha || build?.registry !== registry)) {
    throw new Error(`Image manifest does not match ${registry} at ${sha}`);
  }
  return Object.fromEntries(images.map(name => {
    const reference = `${registry}/${name}:${sha}`;
    const digest = build ? build.images?.[name]?.platforms?.[platform] : platformDigest(publishedIndex(reference, sha), platform, reference);
    if (typeof digest !== "string" || !/^sha256:[a-f0-9]{64}$/.test(digest)) {
      throw new Error(`Image manifest: ${name} has no valid ${platform} digest`);
    }
    return [name, digest];
  }));
}

export function copyPublished({ registry, sha, platform, tagPrefix, manifest, images }) {
  if (!tagPrefix) throw new Error("A tag prefix is required to copy published images");
  const digests = resolvePublished({ registry, sha, platform, manifest, images });
  for (const [name, digest] of Object.entries(digests)) {
    docker(["buildx", "imagetools", "create", "--prefer-index=false", `--tag=${tagPrefix}${name}:${sha.slice(0, 7)}`, `${registry}/${name}@${digest}`]);
  }
  return { platform, images: digests };
}

export async function copyPublishedAsync({ registry, sha, platform, tagPrefix, manifest, images }) {
  if (!tagPrefix) throw new Error("A tag prefix is required to copy published images");
  const digests = resolvePublished({ registry, sha, platform, manifest, images });
  await mapConcurrent(Object.entries(digests), 4, ([name, digest]) =>
    dockerAsync(["buildx", "imagetools", "create", "--prefer-index=false", `--tag=${tagPrefix}${name}:${sha.slice(0, 7)}`, `${registry}/${name}@${digest}`]));
  return { platform, images: digests };
}

const lookup = opts => (opts.pause === undefined ? {} : { pause: Number(opts.pause) });

const selectedImages = opts => (typeof opts.images === "string" ? { images: opts.images.split(",") } : {});

async function tripwire(opts) {
  const root = opts.root ?? ".";
  const { platform, images: pushed } = JSON.parse(readFileSync(opts.digests, "utf8"));
  const outcomes = await mapConcurrent(Object.entries(pushed), 4, async ([name, digest]) => {
    const image = `${opts.registry}/${name}@${digest}`;
    if (opts.pull === true && opts.buildkit !== true) await dockerAsync(["pull", "--quiet", image]);
    const paths = await (opts.buildkit === true ? buildkitImagePaths(image, platform, lookup(opts)) : imagePaths(image));
    const findings = productFindings(paths, path => existsSync(join(root, path)));
    return {
      image,
      failure: findings.length ? `${image} carries files that are not platform source:\n${findings.slice(0, 50).join("\n")}` : null,
    };
  });
  const failures = outcomes.map(outcome => outcome.failure).filter(Boolean);
  if (failures.length) throw new Error(failures.join("\n"));
  return { checked: outcomes.map(outcome => outcome.image) };
}

async function publish(opts) {
  const digests = readDigestDirectory(opts.digests);
  await mapConcurrent(mergeCommands({ registry: opts.registry, sha: opts.sha, digests }), 4, args => dockerOncePushed(args, lookup(opts)));
  const indexEntries = await mapConcurrent(PLATFORM_IMAGES, 4, async name => [
    name, JSON.parse(await dockerOncePushed(["buildx", "imagetools", "inspect", `${opts.registry}/${name}:${opts.sha}`, "--format", "{{json .Manifest}}"], lookup(opts))).digest,
  ]);
  return imageManifest({ registry: opts.registry, sha: opts.sha, digests, indexes: Object.fromEntries(indexEntries) });
}

const COMMANDS = {
  plan: opts => cloudBakePlan({
    registry: opts.registry, sha: opts.sha, platform: opts.platform, root: opts.root, context: opts.context ?? opts.root,
    load: opts.load === true, push: opts.push === true, tagPrefix: opts["tag-prefix"], cache: opts.cache,
    baseTag: typeof opts["base-tag"] === "string" ? opts["base-tag"] : "",
    isolatedBaseTag: typeof opts["isolated-base-tag"] === "string" ? opts["isolated-base-tag"] : "",
    ...(typeof opts.runtime === "string" ? { runtimeMode: opts.runtime } : {}),
    ...selectedImages(opts),
  }),
  bake: async opts => {
    await dockerOncePushed(["buildx", "bake", `--file=${opts.file}`, `--metadata-file=${opts["metadata-file"]}`], lookup(opts));
    return { metadata: opts["metadata-file"] };
  },
  digests: opts => {
    if (!PLATFORMS.includes(opts.platform)) throw new Error(`Unsupported platform: ${opts.platform}`);
    return { platform: opts.platform, images: digestsFromMetadata(JSON.parse(readFileSync(opts.metadata, "utf8")), selectedImages(opts).images ?? imagesFor(opts.platform)) };
  },
  resolve: opts => ({ platform: opts.platform, sha: opts.sha, images: resolvePublished({ registry: opts.registry, sha: opts.sha, platform: opts.platform, manifest: opts.manifest, ...selectedImages(opts) }) }),
  copy: opts => copyPublishedAsync({ registry: opts.registry, sha: opts.sha, platform: opts.platform, tagPrefix: opts["tag-prefix"], manifest: opts.manifest, ...selectedImages(opts) }),
  publish,
  tripwire,
};

async function cli([command, ...rest]) {
  if (!Object.hasOwn(COMMANDS, command ?? "")) throw new Error("Usage: cloud-build.mjs plan|bake|digests|resolve|copy|publish|tripwire [--options]");
  return COMMANDS[command](options(rest));
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  try {
    process.stdout.write(`${JSON.stringify(await cli(process.argv.slice(2)), null, 2)}\n`);
  } catch (error) {
    console.error(error instanceof Error ? error.message : error);
    process.exit(1);
  }
}
