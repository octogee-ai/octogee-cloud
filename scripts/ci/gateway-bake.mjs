import { join } from "node:path";
import { NODE_BASE_DOCKERFILE, NODE_BASE_IMAGE, PLATFORM_CONTEXT, dockerfileUsesNodeBase, nodeBaseRef, productContext } from "./image-build.mjs";

const BASE = "octogee-gateway-base";
const ISOLATED_BASE = "octogee-gateway-builder-base";
const SYSTEM = "octogee-gateway-system";
const IMAGES = ["gateway-edge", "octogee-gateway", "octogee-gateway-builder"];
const common = {
  context: PLATFORM_CONTEXT,
  platforms: ["linux/amd64"],
  attest: ["type=provenance,disabled=true", "type=sbom,disabled=true"],
  output: ["type=registry"],
};

export const PLATFORM_EDGE = { dockerfile: "gateway-edge/Dockerfile" };

const RUNTIME_MODES = ["node", "bun-aot"];
const BASE_PATTERNS = {
  node: { label: "gateway base", base: /^inputs-[a-f0-9]{64}$/, isolated: /^inputs-[a-f0-9]{64}-builder-[a-f0-9]{12}$/ },
  "bun-aot": { label: "AOT gateway base", base: /^inputs-aot-[a-f0-9]{64}$/, isolated: /^inputs-aot-[a-f0-9]{64}-builder-[a-f0-9]{12}$/ },
};

const requireImmutable = (tag, label, pattern = BASE_PATTERNS.node.base) => {
  if (!pattern.test(tag ?? "")) throw new Error(`An immutable ${label} is required`);
};

function validateBakeInputs({ repository, sha, base, isolatedBase, nodeBase, runtimeMode = "node", build }) {
  if (!/^[a-f0-9]{40}$/.test(sha)) throw new Error("A full source SHA is required");
  if (!/^[a-z0-9.-]+\/[a-z0-9-]+\/[a-z0-9-]+$/.test(repository)) throw new Error("Invalid registry repository");
  if (!RUNTIME_MODES.includes(runtimeMode)) throw new Error(`Unsupported OpenClaw runtime mode: ${runtimeMode}`);
  const modePatterns = BASE_PATTERNS[runtimeMode];
  requireImmutable(base, modePatterns.label, modePatterns.base);
  if (!modePatterns.isolated.test(isolatedBase ?? "") || !isolatedBase.startsWith(`${base}-`)) {
    throw new Error("An immutable isolated base over the gateway base is required");
  }
  if (nodeBase) requireImmutable(nodeBase, "node base");
  const unknown = build.images.filter(image => !IMAGES.includes(image));
  if (unknown.length) throw new Error(`Unknown gateway image: ${unknown.join(", ")}`);
}

function runtimeModeArgs(runtimeMode) {
  return runtimeMode === "bun-aot" ? { OPENCLAW_RUNTIME_MODE: "bun-aot" } : {};
}

function baseTargetDefinition({ repository, baseRef, runtimeMode }) {
  const modeArgs = runtimeModeArgs(runtimeMode);
  const cacheName = runtimeMode === "bun-aot" ? `${BASE}-bun-aot` : BASE;
  return {
    ...common,
    "cache-from": [`type=registry,ref=${repository}/cache/${cacheName}:buildcache`],
    "cache-to": [`type=registry,ref=${repository}/cache/${cacheName}:buildcache,mode=max`],
    dockerfile: "gateway/Dockerfile.base",
    target: "gateway-runtime",
    tags: [baseRef],
    ...(Object.keys(modeArgs).length ? { args: modeArgs } : {}),
  };
}

function edgeDefinition(edge, { repository, nodeBase, build }, cwd = process.cwd()) {
  if (edge.dockerfile !== PLATFORM_EDGE.dockerfile || (edge.context ?? PLATFORM_CONTEXT) !== PLATFORM_CONTEXT) {
    return edge;
  }
  if (!dockerfileUsesNodeBase(join(cwd, edge.dockerfile))) {
    return edge;
  }
  const source = nodeBase && !build.nodeBase ? `docker-image://${nodeBaseRef(repository, nodeBase)}` : `target:${NODE_BASE_IMAGE}`;
  return { ...edge, contexts: { ...edge.contexts, [NODE_BASE_IMAGE]: source } };
}

export function gatewayBakePlan({ repository, sha, base, isolatedBase, nodeBase = "", runtimeMode = "node", toolchain, build, edge = PLATFORM_EDGE }, cwd = process.cwd()) {
  validateBakeInputs({ repository, sha, base, isolatedBase, nodeBase, runtimeMode, build });
  const short = sha.slice(0, 7);
  const baseRef = { [BASE]: `${repository}/${BASE}:${base}`, [ISOLATED_BASE]: `${repository}/${ISOLATED_BASE}:${isolatedBase}` };
  const inRun = { [BASE]: build.base, [ISOLATED_BASE]: build.isolatedBase };
  const from = name => inRun[name] ? `target:${name}` : `docker-image://${baseRef[name]}`;
  const systemContext = { [SYSTEM]: `target:${SYSTEM}` };
  const systemArg = { GATEWAY_SYSTEM_IMAGE: SYSTEM };
  const runtimeModeArg = runtimeModeArgs(runtimeMode);
  const cached = name => ({
    "cache-from": [`type=registry,ref=${repository}/cache/${name}:buildcache`],
    "cache-to": [`type=registry,ref=${repository}/cache/${name}:buildcache,mode=max`],
  });
  const image = (name, extra = {}, cache = cached(name)) => ({
    ...common, ...cache, ...extra, tags: [`${repository}/${name}:${short}`],
    args: { BUILD_SHA: short, ...extra.args },
    labels: { "org.opencontainers.image.revision": sha },
  });
  const product = productContext(cwd);
  const runtimeArgs = { OPENCLAW_RUNTIME_PLUGINS: "mattermost,parallel-plugin,codex", ...systemArg, ...runtimeModeArg };
  const candidates = {
    [BASE]: build.base && baseTargetDefinition({ repository, baseRef: baseRef[BASE], runtimeMode }),
    [ISOLATED_BASE]: build.isolatedBase && {
      ...common, dockerfile: "gateway/Dockerfile.isolated-base", tags: [baseRef[ISOLATED_BASE]],
      contexts: { [BASE]: from(BASE), ...systemContext },
      args: { ...systemArg, ...runtimeModeArg, BUILDER_TOOLCHAIN_LOCK_SHA256: toolchain.lockSha256, BUILDER_TOOL_GROUPS_SHA256: toolchain.groupsSha256 },
    },
    [NODE_BASE_IMAGE]: Boolean(nodeBase && build.nodeBase) && {
      ...common, ...cached(NODE_BASE_IMAGE), dockerfile: NODE_BASE_DOCKERFILE, tags: [nodeBaseRef(repository, nodeBase)],
    },
    "gateway-edge": build.images.includes("gateway-edge") && image("gateway-edge", edgeDefinition(edge, { repository, nodeBase, build }, cwd)),
    "octogee-gateway": build.images.includes("octogee-gateway") && image("octogee-gateway", {
      dockerfile: "gateway/Dockerfile", contexts: { [BASE]: from(BASE), ...systemContext, ...product }, args: runtimeArgs,
    }),
    "octogee-gateway-builder": build.images.includes("octogee-gateway-builder") && image("octogee-gateway-builder", {
      dockerfile: "gateway/Dockerfile", contexts: { [BASE]: from(BASE), [ISOLATED_BASE]: from(ISOLATED_BASE), ...systemContext, ...product },
      args: { ...runtimeArgs, RUNTIME_BASE_IMAGE: ISOLATED_BASE, IMAGE_PROFILE: "isolated" },
    }, { "cache-from": [`type=registry,ref=${repository}/cache/octogee-gateway:buildcache`] }),
  };
  const target = Object.fromEntries(Object.entries(candidates).filter(([, definition]) => definition));
  const targets = Object.keys(target);
  if (Object.values(target).some(definition => definition.contexts?.[SYSTEM])) {
    target[SYSTEM] = {
      ...common, ...cached(SYSTEM), dockerfile: "gateway/Dockerfile.base", target: "gateway-system", output: ["type=cacheonly"],
    };
  }
  if (!target[NODE_BASE_IMAGE] && Object.values(target).some(definition => definition.contexts?.[NODE_BASE_IMAGE] === `target:${NODE_BASE_IMAGE}`)) {
    target[NODE_BASE_IMAGE] = {
      ...common, ...cached(NODE_BASE_IMAGE), dockerfile: NODE_BASE_DOCKERFILE, output: ["type=cacheonly"],
    };
  }
  return { group: { default: { targets } }, target };
}
