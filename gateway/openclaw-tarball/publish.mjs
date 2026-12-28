#!/usr/bin/env node
// Publish a packed OpenClaw build write-once and pin it: publish.mjs --root=<tgz> --mattermost=<tgz> [--aot=<tgz>] [--runtime-mode=node|bun-aot] --checkout=<dir> --release-tag=<tag>
import { execFile, execFileSync } from "node:child_process";
import { createHash, timingSafeEqual } from "node:crypto";
import { copyFileSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, join, resolve } from "node:path";
import { pathToFileURL, fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { differingCarryPatches } from "./aot/apply-carry-patches.mjs";
import { releaseAssets } from "./fetch-release.mjs";

const execFileAsync = promisify(execFile);
const sharedDir = fileURLToPath(new URL("../../shared", import.meta.url));
const sharedTscBin = fileURLToPath(new URL("../../shared/node_modules/.bin/tsc", import.meta.url));
const refreshCatalogScript = fileURLToPath(new URL("../../shared/refresh-model-catalog.mjs", import.meta.url));
const compiledSyncModule = fileURLToPath(new URL("../../shared/dist/server/model-catalog-sync.js", import.meta.url));

function defaultRefreshCatalog({ openclawCheckout, today }) {
  if (!existsSync(compiledSyncModule)) {
    rmSync(join(sharedDir, ".tsbuildinfo"), { force: true });
    execFileSync(sharedTscBin, ["-p", join(sharedDir, "tsconfig.json")], {
      cwd: sharedDir,
      encoding: "utf8",
      stdio: ["ignore", "inherit", "inherit"],
    });
  }
  const stdout = execFileSync(
    process.execPath,
    [refreshCatalogScript, "--json", `--openclaw-checkout=${openclawCheckout}`, `--today=${today}`],
    { encoding: "utf8", maxBuffer: 64 * 1024 * 1024, stdio: ["ignore", "pipe", "inherit"] },
  );
  return JSON.parse(stdout);
}

export const BUCKET = "gs://octogee-openclaw-fork";
export const RELEASE_REPOSITORY = "ceckert/openclaw";
const pinFile = new URL("./current.json", import.meta.url);

const sha256 = bytes => createHash("sha256").update(bytes).digest("hex");
export const sha256File = file => sha256(readFileSync(file));

const OBJECT_PREFIX = {
  root: "openclaw-fork",
  mattermost: "openclaw-mattermost",
  aot: "openclaw-aot",
};
const RUNTIME_MODES = ["node", "bun-aot"];

export function objectName(kind, hash) {
  if (!/^[a-f0-9]{64}$/.test(hash)) throw new Error("A full sha256 is required");
  const prefix = OBJECT_PREFIX[kind];
  if (!prefix) throw new Error(`Unsupported package kind: ${kind}`);
  return `${prefix}-${hash.slice(0, 8)}.tgz`;
}

function checkCarryPatches(aot, recorded) {
  if (!recorded) throw new Error(`${basename(aot)} does not record its carry patches`);
  const differing = differingCarryPatches(recorded);
  if (differing.length) throw new Error(`${basename(aot)} was built with other carry patches than this checkout: ${differing.join(", ")}`);
}

function checkAotArchive(aot, sourceSha, rootVersion, run) {
  const manifest = JSON.parse(run("tar", ["-xOf", aot, "manifest.json"]));
  if (manifest?.mode !== "aot") {
    throw new Error(`${basename(aot)} has mode ${manifest?.mode}, expected "aot"`);
  }
  if (manifest?.openclaw?.commit !== sourceSha) {
    throw new Error(`${basename(aot)} was built from ${manifest?.openclaw?.commit}, not HEAD ${sourceSha}`);
  }
  if (!manifest?.openclaw?.version || manifest.openclaw.version !== rootVersion) {
    throw new Error(`${basename(aot)} is version ${manifest?.openclaw?.version}, not the root package version ${rootVersion}`);
  }
  checkCarryPatches(aot, manifest.carryPatches);
  return manifest.carryPatches;
}

export function checkBuiltSource({ checkout, root, mattermost, aot, sourceSha }, run) {
  if (!/^[a-f0-9]{40}$/.test(sourceSha ?? "")) throw new Error("The overlay HEAD must be a full SHA");
  if (run("git", ["-C", checkout, "status", "--porcelain"]).trim()) throw new Error("The OpenClaw checkout must be clean");
  const built = JSON.parse(readFileSync(join(checkout, "dist/build-info.json"), "utf8")).commit;
  if (built !== sourceSha) throw new Error(`dist/build-info.json was built from ${built}, not HEAD ${sourceSha}`);
  for (const archive of [root, mattermost]) {
    const info = JSON.parse(run("tar", ["-xOf", archive, "package/dist/build-info.json"]));
    if (info.commit !== sourceSha) throw new Error(`${basename(archive)} was built from ${info.commit}, not HEAD ${sourceSha}`);
  }
  const packageVersion = archive => JSON.parse(run("tar", ["-xOf", archive, "package/package.json"])).version;
  const rootVersion = packageVersion(root), mattermostVersion = packageVersion(mattermost);
  if (!rootVersion || mattermostVersion !== rootVersion) throw new Error(`${basename(mattermost)} is version ${mattermostVersion}, not the root package version ${rootVersion}`);
  return { aotCarryPatches: aot && checkAotArchive(aot, sourceSha, rootVersion, run) };
}

function describe(name, run) {
  const output = run("gcloud", ["storage", "objects", "describe", `${BUCKET}/${name}`, "--format=json"], { allowFailure: true });
  return output ? JSON.parse(output) : null;
}

function readBack(name, generation, run, scratch) {
  const file = join(scratch, `readback-${name}`);
  run("gcloud", ["storage", "cp", `${BUCKET}/${name}#${generation}`, file]);
  return sha256File(file);
}

export function publishObject({ kind, file }, run, scratch) {
  const hash = sha256File(file);
  const name = objectName(kind, hash);
  let existing = describe(name, run);
  let outcome = "reused";
  if (!existing) {
    run("gcloud", ["storage", "cp", "--if-generation-match=0", file, `${BUCKET}/${name}`]);
    existing = describe(name, run);
    outcome = "created";
    if (!existing) throw new Error(`${name} is missing after its write-once copy`);
  }
  const generation = String(existing.generation);
  if (!/^\d+$/.test(generation)) throw new Error(`${name} has no generation`);
  const published = readBack(name, generation, run, scratch);
  const matches = timingSafeEqual(Buffer.from(published, "hex"), Buffer.from(hash, "hex"));
  if (!matches) throw new Error(`${name}#${generation} holds sha256 ${published}, not the packed ${hash}; never overwrite it`);
  return { kind, name, generation, sha256: hash, outcome };
}

const releaseNotes = (sourceSha, objects) => [`Octogee Gateway build from overlay commit ${sourceSha}.`, "", ...objects.map(object => `- ${object.name}: sha256 ${object.sha256}`)].join("\n");

export function mirrorRelease({ repository, tag, sourceSha, objects, date }, run, scratch, download) {
  const view = run("gh", ["release", "view", tag, "--repo", repository, "--json", "targetCommitish,isPrerelease"], { allowFailure: true });
  if (view) {
    const release = JSON.parse(view);
    if (release.targetCommitish !== sourceSha) throw new Error(`Release ${tag} targets ${release.targetCommitish}, not ${sourceSha}`);
    if (release.isPrerelease !== true) throw new Error(`Release ${tag} is not a prerelease`);
  } else {
    const assets = objects.map(object => {
      const staged = join(scratch, object.name);
      copyFileSync(object.file, staged);
      return staged;
    });
    run("gh", ["release", "create", tag, "--repo", repository, "--target", sourceSha, "--prerelease",
      "--title", `Gateway ${sourceSha.slice(0, 12)} (${date})`,
      "--notes", releaseNotes(sourceSha, objects),
      ...assets]);
  }
  return verifyMirror({ repository, tag, objects }, download);
}

export async function verifyMirror({ repository, tag, objects }, download) {
  const hasAot = objects.some(object => object.kind === "aot");
  const pin = pinFor({ sourceSha: "0".repeat(40), objects, repository, tag, runtimeMode: hasAot ? "bun-aot" : undefined });
  await Promise.all(releaseAssets(pin, { runtime: hasAot ? "bun-aot" : "node" }).map(async asset => {
    const bytes = await download(asset.url);
    const actual = sha256(bytes);
    if (actual !== asset.sha256) throw new Error(`Mirror asset ${asset.name} has sha256 ${actual}, not ${asset.sha256}`);
  }));
  return objects.map(object => `https://github.com/${repository}/releases/download/${tag}/${object.name}`);
}

export function pinFor({ sourceSha, objects, repository, tag, runtimeMode, aotCarryPatches }) {
  if (runtimeMode !== undefined && !RUNTIME_MODES.includes(runtimeMode)) {
    throw new Error(`Unsupported OpenClaw runtime mode: ${runtimeMode}`);
  }
  const root = objects.find(object => object.kind === "root");
  const mattermost = objects.find(object => object.kind === "mattermost");
  const aot = objects.find(object => object.kind === "aot");
  if (runtimeMode === "bun-aot" && !aot) {
    throw new Error("--aot is required when --runtime-mode=bun-aot");
  }
  return {
    upstreamRef: "main", sourceSha,
    openclawObject: root.name, mattermostObject: mattermost.name,
    openclawSha256: root.sha256, mattermostSha256: mattermost.sha256,
    ...(aot ? { aotObject: aot.name, aotSha256: aot.sha256, aotCarryPatches } : {}),
    ...(runtimeMode === "bun-aot" ? { runtimeMode: "bun-aot" } : {}),
    releaseRepository: repository, releaseTag: tag,
  };
}

export function evidenceTable(objects) {
  return ["| Object | Generation | SHA-256 |", "| --- | --- | --- |", ...objects.map(object => `| \`${object.name}\` | \`${object.generation}\` | \`${object.sha256}\` |`)].join("\n");
}

async function publishObjectAsync({ kind, file }, runAsync, scratch) {
  const hash = sha256File(file);
  const name = objectName(kind, hash);
  const describeAsync = async () => {
    const output = await runAsync("gcloud", ["storage", "objects", "describe", `${BUCKET}/${name}`, "--format=json"], { allowFailure: true });
    return output ? JSON.parse(output) : null;
  };
  let existing = await describeAsync();
  let outcome = "reused";
  if (!existing) {
    await runAsync("gcloud", ["storage", "cp", "--if-generation-match=0", file, `${BUCKET}/${name}`]);
    existing = await describeAsync();
    outcome = "created";
    if (!existing) throw new Error(`${name} is missing after its write-once copy`);
  }
  const generation = String(existing.generation);
  if (!/^\d+$/.test(generation)) throw new Error(`${name} has no generation`);
  const readbackFile = join(scratch, `readback-${name}`);
  await runAsync("gcloud", ["storage", "cp", `${BUCKET}/${name}#${generation}`, readbackFile]);
  const published = sha256File(readbackFile);
  const matches = timingSafeEqual(Buffer.from(published, "hex"), Buffer.from(hash, "hex"));
  if (!matches) throw new Error(`${name}#${generation} holds sha256 ${published}, not the packed ${hash}; never overwrite it`);
  return { kind, name, generation, sha256: hash, outcome };
}

function resolveRuntimeAndAot(options) {
  const runtimeMode = options["runtime-mode"] ?? options.runtimeMode;
  if (runtimeMode !== undefined && !RUNTIME_MODES.includes(runtimeMode)) {
    throw new Error(`Unsupported OpenClaw runtime mode: ${runtimeMode}`);
  }
  const hasAot = typeof options.aot === "string" && options.aot.length > 0;
  if (runtimeMode === "bun-aot" && !hasAot) {
    throw new Error("--aot is required when --runtime-mode=bun-aot");
  }
  return { runtimeMode, aot: hasAot ? resolve(options.aot) : undefined };
}

function validatePublishOptions(options) {
  for (const key of ["checkout", "root", "mattermost"]) {
    if (typeof options[key] !== "string" || !options[key]) throw new Error(`--${key} is required`);
  }
  const { runtimeMode, aot } = resolveRuntimeAndAot(options);
  const checkout = resolve(options.checkout);
  const root = resolve(options.root), mattermost = resolve(options.mattermost);
  for (const file of [root, mattermost, ...(aot ? [aot] : [])]) {
    if (!existsSync(file)) throw new Error(`Archive is missing: ${file}`);
  }
  const tag = options["release-tag"];
  if (!/^[A-Za-z0-9._-]+$/.test(tag ?? "")) throw new Error("--release-tag is required, for example gateway-<12-char-sha>-YYYYMMDD");
  return { checkout, root, mattermost, aot, runtimeMode, tag, repository: options["release-repository"] ?? RELEASE_REPOSITORY };
}

async function maybeRefreshCatalog(options, { checkout, date, refreshCatalog }) {
  if (options["skip-model-catalog"]) return { skipped: true };
  try {
    return await refreshCatalog({ openclawCheckout: checkout, today: date });
  } catch (error) {
    return { error: error instanceof Error ? error.message : String(error) };
  }
}

export async function publishBuild(options, {
  run,
  runAsync,
  download,
  writePin = pin => writeFileSync(pinFile, `${JSON.stringify(pin, null, 2)}\n`),
  refreshCatalog = defaultRefreshCatalog,
}) {
  const { checkout, root, mattermost, aot, runtimeMode, tag, repository } = validatePublishOptions(options);
  const sourceSha = run("git", ["-C", checkout, "rev-parse", "HEAD"]).trim();
  const { aotCarryPatches } = checkBuiltSource({ checkout, root, mattermost, aot, sourceSha }, run);
  const scratch = mkdtempSync(join(tmpdir(), "openclaw-publish-"));
  try {
    const specs = [
      { kind: "root", file: root },
      { kind: "mattermost", file: mattermost },
      ...(aot ? [{ kind: "aot", file: aot }] : []),
    ];
    const objects = runAsync
      ? await Promise.all(specs.map(spec => publishObjectAsync(spec, runAsync, scratch).then(object => ({ ...object, file: spec.file }))))
      : specs.map(spec => ({ ...publishObject(spec, run, scratch), file: spec.file }));
    const date = new Date().toISOString().slice(0, 10);
    const mirror = await mirrorRelease({ repository, tag, sourceSha, objects, date }, run, scratch, download);
    const pin = pinFor({ sourceSha, objects, repository, tag, runtimeMode, aotCarryPatches });
    writePin(pin);
    const modelCatalog = await maybeRefreshCatalog(options, { checkout, date, refreshCatalog });
    return { sourceSha, pin, objects: objects.map(({ file: _file, ...object }) => object), mirror, evidence: evidenceTable(objects), modelCatalog };
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
}

const run = (command, args, { allowFailure = false } = {}) => {
  try {
    return execFileSync(command, args, { encoding: "utf8", maxBuffer: 64 * 1024 * 1024, stdio: ["ignore", "pipe", allowFailure ? "ignore" : "inherit"] });
  } catch (error) {
    if (allowFailure) return "";
    throw error;
  }
};

const runAsync = async (command, args, { allowFailure = false } = {}) => {
  try {
    const pending = execFileAsync(command, args, { encoding: "utf8", maxBuffer: 64 * 1024 * 1024 });
    pending.child.stdin?.end();
    const { stdout, stderr } = await pending;
    if (!allowFailure && stderr) process.stderr.write(stderr);
    return stdout;
  } catch (error) {
    if (allowFailure) return "";
    if (error?.stderr) process.stderr.write(error.stderr);
    throw error;
  }
};

async function download(url) {
  const response = await fetch(url, { redirect: "follow" });
  if (!response.ok) throw new Error(`Downloading ${url} returned ${response.status}`);
  return Buffer.from(await response.arrayBuffer());
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const options = Object.fromEntries(process.argv.slice(2).filter(arg => arg.startsWith("--")).map(arg => {
    const [key, ...value] = arg.slice(2).split("=");
    return [key, value.length ? value.join("=") : true];
  }));
  try {
    const result = await publishBuild(options, { run, runAsync, download });
    process.stdout.write(`${JSON.stringify(result, null, 2)}\n`);
    if (result.modelCatalog && "error" in result.modelCatalog) {
      console.error(`ERROR: model catalog refresh failed (release evidence preserved above): ${result.modelCatalog.error}`);
      process.exitCode = 1;
    }
  } catch (error) {
    console.error(error instanceof Error ? error.message : error);
    process.exit(1);
  }
}
