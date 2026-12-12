import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

export const PLATFORM_CONTEXT = "platform";
export const NODE_BASE_IMAGE = "octogee-node-base";
export const NODE_BASE_DOCKERFILE = "docker/octogee-node-base/Dockerfile";

export const IMAGE_BUILDS = {
  "glm-controller": { dockerfile: "platform/fleet-controller/Dockerfile", context: PLATFORM_CONTEXT },
  "octogee-api": { dockerfile: "platform/platform-api/Dockerfile", context: PLATFORM_CONTEXT },
  "llm-broker": { dockerfile: "platform/llm-broker/Dockerfile", context: PLATFORM_CONTEXT },
  "provisioning-service": { dockerfile: "platform/provisioning-service/Dockerfile", context: PLATFORM_CONTEXT },
  "npm-cache-proxy": { dockerfile: "platform/npm-cache-proxy/Dockerfile", context: PLATFORM_CONTEXT },
  "gateway-router": { dockerfile: "platform/gateway-router/Dockerfile", context: PLATFORM_CONTEXT },
  "mattermost-callback-router": { dockerfile: "platform/mattermost-callback-router/Dockerfile", context: PLATFORM_CONTEXT },
};

export const PLATFORM_IMAGES = ["glm-controller", "octogee-api", "llm-broker", "gateway-edge", "octogee-gateway", "octogee-gateway-builder", "vm-bridge", "provisioning-service", "npm-cache-proxy", "gateway-router", "mattermost-callback-router"];
export const PLATFORMS = ["linux/amd64", "linux/arm64"];
export const PUBLISHED_PLATFORMS = ["linux/amd64"];
export const SOURCE_REPOSITORY = "https://github.com/octogee-ai/octogee-cloud";
export const IMAGE_REGISTRY = "ghcr.io/octogee-ai/octogee-cloud";

export function imagePlan(name, { repository, sha, builds = IMAGE_BUILDS, nodeBase = "" }) {
  if (!builds[name]) throw new Error(`Unknown image: ${name}`);
  if (!/^[a-f0-9]{40}$/.test(sha)) throw new Error("A full source SHA is required");
  if (!/^[a-z0-9.-]+\/[a-z0-9-]+\/[a-z0-9-]+$/.test(repository)) throw new Error("Invalid registry repository");
  const { contexts, ...build } = builds[name];
  const nodeContext = nodeBase && build.context === PLATFORM_CONTEXT ? nodeBaseContext(repository, nodeBase) : {};
  return {
    ...build, contexts: { ...contexts, ...nodeContext },
    name, repository, buildArgs: { BUILD_SHA: sha.slice(0, 7) },
    tag: `${repository}/${name}:${sha.slice(0, 7)}`,
    labels: { "org.opencontainers.image.revision": sha },
    cache: `${repository}/cache/${name}:buildcache`,
  };
}

const copiedFiles = (dockerfile, context) => readFileSync(join(context, dockerfile), "utf8").split("\n")
  .filter(line => line.startsWith("COPY ") && !/\s--from=/.test(line))
  .flatMap(line => line.split(/\s+/).slice(1).filter(token => !token.startsWith("--")).slice(0, -1));

const recipe = (dockerfile, context) => [...new Set([dockerfile, ...copiedFiles(dockerfile, context)])]
  .filter(file => !(file.startsWith("gateway/openclaw-tarball/") && file.endsWith(".tgz")));

export const gatewayBaseRecipe = (context = PLATFORM_CONTEXT) => [
  ".dockerignore", "gateway/openclaw-tarball/extract-npm.sh", ...recipe("gateway/Dockerfile.base", context),
];
export const isolatedBaseRecipe = (context = PLATFORM_CONTEXT) => recipe("gateway/Dockerfile.isolated-base", context);
export const nodeBaseRecipe = (context = PLATFORM_CONTEXT) => [
  ".dockerignore", ...recipe(NODE_BASE_DOCKERFILE, context),
];

const sha256 = value => createHash("sha256").update(value).digest("hex");

export function nodeBaseTag(context = PLATFORM_CONTEXT) {
  const digest = sha256(
    nodeBaseRecipe(context).sort().map(file => `${sha256(readFileSync(join(context, file)))}  ${file}\n`).join(""),
  );
  return `inputs-${digest}`;
}

export function nodeBaseRef(repository, tag) {
  if (!/^[a-z0-9.-]+\/[a-z0-9-]+\/[a-z0-9-]+$/.test(repository)) throw new Error("Invalid registry repository");
  if (!/^inputs-[a-f0-9]{64}$/.test(tag ?? "")) throw new Error("An immutable node base tag is required");
  return `${repository}/${NODE_BASE_IMAGE}:${tag}`;
}

export function nodeBaseContext(repository, tag) {
  return { [NODE_BASE_IMAGE]: `docker-image://${nodeBaseRef(repository, tag)}` };
}

export function nodeBaseBuildArgs(ref, context = PLATFORM_CONTEXT) {
  return [
    "buildx", "build", "--platform=linux/amd64", `--file=${join(context, NODE_BASE_DOCKERFILE)}`,
    `--tag=${ref}`, "--provenance=false", "--sbom=false", "--push", context,
  ];
}

export async function ensureNodeBase(
  { repository, tag = nodeBaseTag(), context = PLATFORM_CONTEXT },
  { exists, lock = (_key, task) => task(), run, now = Date.now },
) {
  const ref = nodeBaseRef(repository, tag);
  if (await exists(ref)) return { image: NODE_BASE_IMAGE, tag, result: "found", seconds: 0 };
  return lock(`node-base-${tag}`, async () => {
    const started = now();
    if (await exists(ref)) return { image: NODE_BASE_IMAGE, tag, result: "found", seconds: 0 };
    await run("docker", nodeBaseBuildArgs(ref, context));
    return { image: NODE_BASE_IMAGE, tag, result: "built", seconds: Math.round((now() - started) / 1000) };
  });
}

export function gatewayLayerProbeArgs(image, nativeSourceSha) {
  if (!/^[a-z0-9.-]+(?::\d+)?(?:\/[a-z0-9._-]+)+@sha256:[a-f0-9]{64}$/.test(image)
      || !/^[a-f0-9]{40}$/.test(nativeSourceSha)) throw new Error("Expected an immutable Gateway image and OpenClaw SHA");
  const script = fileURLToPath(new URL("./testing/gateway-layer-bridge.mjs", import.meta.url));
  const mounted = "/octogee/scripts/layer-bridge-probe.mjs";
  const state = "/run/octogee-layer-proof";
  return [
    "run", "--rm", "--network", "none", "--read-only", "--tmpfs", state + ":mode=0700,uid=1000,gid=1000",
    "-e", "TMPDIR=" + state, "-e", "OPENCLAW_DIR=" + state, "-e", "OPENCLAW_STATE_DIR=" + state, "-e", "POD_UID=bridge-probe-pod",
    "--volume", script + ":" + mounted + ":ro", "--entrypoint", "/octogee/scripts/node_modules/.bin/tsx",
    image, mounted, nativeSourceSha,
  ];
}
