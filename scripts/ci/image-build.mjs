import { existsSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { imagePlan as planSourceImage, PLATFORM_CONTEXT } from "../../distribution/images.mjs";

export {
  IMAGE_BUILDS, NODE_BASE_DOCKERFILE, NODE_BASE_IMAGE, PLATFORM_CONTEXT,
  ensureNodeBase, gatewayBaseRecipe, isolatedBaseRecipe, nodeBaseBuildArgs,
  nodeBaseContext, nodeBaseRecipe, nodeBaseRef, nodeBaseTag,
} from "../../distribution/images.mjs";

export const PRODUCT_ROOT = "product";
export const productContext = (cwd = process.cwd()) => (existsSync(join(cwd, PRODUCT_ROOT)) ? { product: PRODUCT_ROOT } : {});

export function imagePlan(name, options, cwd = process.cwd()) {
  const plan = planSourceImage(name, options);
  if (plan.context === PLATFORM_CONTEXT) Object.assign(plan.contexts, productContext(cwd));
  return plan;
}

export async function buildImage(plan, { run, exists }) {
  const args = [
    "buildx", "build", "--platform=linux/amd64", `--file=${plan.dockerfile}`,
    `--tag=${plan.tag}`, "--provenance=false", "--sbom=false", "--push",
  ];
  if (plan.target) args.push(`--target=${plan.target}`);
  for (const [name, path] of Object.entries(plan.contexts ?? {})) args.push(`--build-context=${name}=${path}`);
  for (const [key, value] of Object.entries(plan.buildArgs ?? {})) args.push(`--build-arg=${key}=${value}`);
  for (const [key, value] of Object.entries(plan.labels ?? {})) args.push(`--label=${key}=${value}`);
  if (await exists(plan.cache)) args.push(`--cache-from=type=registry,ref=${plan.cache}`);
  args.push(`--cache-to=type=registry,ref=${plan.cache},mode=max`, plan.context ?? ".");
  await run("docker", args);
}

export async function findReusable(name, { repository, sha, base = "", force = false }, { exists, script }) {
  const short = sha.slice(0, 7);
  if (await exists(`${repository}/${name}:${sha}`)) return { result: "reused (full-SHA tag)", published: true };
  if (force) return { result: "" };
  if (await exists(`${repository}/${name}:${short}`)) return { result: "reused (short tag)" };
  const check = await script("platform/scripts/lib/image-fingerprint-reuse.sh", ["check", name, repository, short, sha, base]);
  const fingerprint = check.match(/^fingerprint=(.*)$/m)?.[1] ?? "";
  return { result: /^exists=true$/m.test(check) ? "reused (fingerprint)" : "", fingerprint };
}

export async function publishImage(name, { repository, sha }, { result, fingerprint, published }, { script }) {
  if (published) return;
  if (!result && fingerprint) await script("platform/scripts/lib/image-fingerprint-reuse.sh", ["record", name, repository, sha.slice(0, 7), fingerprint]);
  await script("platform/scripts/lib/publish-full-sha-image-tag.sh", [name, repository, sha, repository.split("/")[1]]);
}

export async function ensureImage(name, options, { exists, script, build, now = Date.now }) {
  const started = now();
  const found = await findReusable(name, options, { exists, script });
  if (!found.result) await build(imagePlan(name, options));
  await publishImage(name, options, found, { script });
  return { image: name, tag: options.sha.slice(0, 7), result: found.result || "built", seconds: Math.round((now() - started) / 1000) };
}

export function buildSummary(rows) {
  const lines = rows.map(({ image, tag, result, seconds }) => `| ${image} | \`${tag}\` | ${result} | ${Math.floor(seconds / 60)}m ${seconds % 60}s |`);
  return ["### Main image build", "", "| Image | Tag | Result | Wall time |", "| --- | --- | --- | --- |", ...lines, ""].join("\n");
}

export const dockerfileUsesNodeBase = dockerfilePath =>
  existsSync(dockerfilePath) && /^ARG\s+NODE_BASE_IMAGE=octogee-node-base\b/m.test(readFileSync(dockerfilePath, "utf8"));
