#!/usr/bin/env node
// Qualify a refreshed OpenClaw build on Cloud Build: qualify.mjs installer|postgres|images|wait [--options]
import { execFileSync } from "node:child_process";
import { cpSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const PROJECT = "octogee";
export const REGION = "us-central1";
export const SOURCE_STAGING = "gs://octogee-ci-source/openclaw-refresh";
export const PACKAGE_BUCKET = "gs://octogee-openclaw-fork";
export const REGISTRY = "us-central1-docker.pkg.dev/octogee/octogee";
export const BUILD_SERVICE_ACCOUNT = `projects/${PROJECT}/serviceAccounts/octogee-ci-build@${PROJECT}.iam.gserviceaccount.com`;
export const CONSOLE = `https://console.cloud.google.com/cloud-build/builds;region=${REGION}`;
const ROOT = fileURLToPath(new URL("../../", import.meta.url));
const QUALIFY = "gateway/openclaw-tarball/qualify";
const NATIVE_TESTS = "gateway-supervisor/go/internal/runtimerestore";
const STAGED = { root: "gateway/openclaw-tarball/openclaw-fork.tgz", mattermost: "gateway/openclaw-tarball/openclaw-mattermost-fork.tgz" };
const TERMINAL = new Set(["SUCCESS", "FAILURE", "INTERNAL_ERROR", "TIMEOUT", "CANCELLED", "EXPIRED"]);

const requireSha = (value, label) => {
  if (!/^[a-f0-9]{40}$/.test(value ?? "")) throw new Error(`${label} must be a full 40-character SHA`);
  return value;
};
const requireFile = (value, label) => {
  if (!value || !existsSync(value)) throw new Error(`${label} must name an existing file`);
  return resolve(value);
};

export function readTarEntry(archive, entry, run) {
  return run("tar", ["-xOf", archive, entry]);
}

export function archiveBuildInfo(archive, run) {
  const info = JSON.parse(readTarEntry(archive, "package/dist/build-info.json", run));
  const { version } = JSON.parse(readTarEntry(archive, "package/package.json", run));
  if (!/^[a-f0-9]{40}$/.test(info.commit ?? "")) throw new Error(`${archive} has no build-info commit`);
  if (typeof version !== "string" || !version) throw new Error(`${archive} has no package version`);
  return { commit: info.commit, version };
}

function qualifyFiles(names) {
  return names.map(name => ({ from: join(ROOT, QUALIFY, name), to: `${QUALIFY}/${name}` }));
}

export function installerBundle({ root, mattermost, published, sourceSha, version }) {
  requireSha(sourceSha, "--source-sha");
  if (!version) throw new Error("The package version is required");
  const copies = [
    { from: join(ROOT, ".dockerignore"), to: ".dockerignore" },
    { from: join(ROOT, "gateway"), to: "gateway", exclude: ["node_modules", ".tgz"] },
  ];
  const substitutions = { _SOURCE_SHA: sourceSha, _VERSION: version, _REGISTRY: REGISTRY };
  if (published) {
    Object.assign(substitutions, {
      _OPENCLAW_OBJECT: published.openclawObject,
      _OPENCLAW_SHA256: published.openclawSha256,
      _MATTERMOST_OBJECT: published.mattermostObject,
      _MATTERMOST_SHA256: published.mattermostSha256,
    });
  } else {
    copies.push({ from: root, to: STAGED.root }, { from: mattermost, to: STAGED.mattermost });
  }
  return {
    label: "installer",
    config: `${QUALIFY}/installer.cloudbuild.yaml`,
    substitutions,
    copies,
  };
}

export function postgresBundle({ root, published, sourceSha, previousObject, previousSha, nativeDdl, nativeTests }) {
  requireSha(sourceSha, "--source-sha");
  requireSha(previousSha, "--previous-sha");
  if (!/^openclaw-fork-[a-f0-9]{8}\.tgz#\d+$/.test(previousObject ?? "")) throw new Error("--previous-object must be <object name>#<generation>");
  const substitutions = {
    _SOURCE_SHA: sourceSha, _PREVIOUS_OBJECT: previousObject, _PREVIOUS_SHA: previousSha,
    _ARTIFACTS: `${SOURCE_STAGING}/${sourceSha.slice(0, 12)}/postgres-artifacts`,
  };
  const copies = [
    ...["core/go", "fleet-controller/go"].map(name => ({ from: join(ROOT, name), to: name })),
    { from: nativeTests, to: `${NATIVE_TESTS}/native.test` },
    { from: join(ROOT, "gateway/openclaw-tarball/current.json"), to: "gateway/openclaw-tarball/current.json" },
    { from: join(ROOT, "gateway/openclaw.isolated.template.json"), to: "gateway/openclaw.isolated.template.json" },
    ...qualifyFiles(["postgres.cloudbuild.yaml", "start-postgres.sh", "qualify-postgres.sh", "fetch-published-tarballs.sh"]),
    { from: nativeDdl, to: "native-ddl.json" },
  ];
  if (published) {
    Object.assign(substitutions, { _NEW_OBJECT: published.openclawObject, _NEW_SHA256: published.openclawSha256 });
  } else {
    copies.push({ from: root, to: "new-openclaw.tgz" });
  }
  return {
    label: "postgres",
    config: `${QUALIFY}/postgres.cloudbuild.yaml`,
    substitutions,
    copies,
  };
}

export function imagesBundle({ cloudSha, sourceSha }) {
  requireSha(cloudSha, "The octogee-cloud HEAD");
  requireSha(sourceSha, "The pinned sourceSha");
  return {
    label: "images",
    config: `${QUALIFY}/images.cloudbuild.yaml`,
    substitutions: { _CLOUD_SHA: cloudSha, _SOURCE_SHA: sourceSha, _REGISTRY: REGISTRY },
    archive: cloudSha,
  };
}

export function aotBundle({ sourceSha, openclawRepo = "ceckert/openclaw", applyCarry = true }) {
  requireSha(sourceSha, "--source-sha");
  if (typeof openclawRepo !== "string" || !/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(openclawRepo)) {
    throw new Error("--openclaw-repo must be owner/repo");
  }
  const apply = typeof applyCarry === "boolean" ? String(applyCarry) : applyCarry;
  if (apply !== "true" && apply !== "false") {
    throw new Error("--apply-carry must be true or false");
  }
  const repoSlug = openclawRepo.replace("/", "--");
  const variant = apply === "true" ? "carry" : "raw";
  return {
    label: "aot",
    config: "gateway/openclaw-tarball/aot/aot.cloudbuild.yaml",
    substitutions: {
      _OPENCLAW_REPO: openclawRepo,
      _SOURCE_SHA: sourceSha,
      _APPLY_CARRY: apply,
      _ARTIFACTS: `${SOURCE_STAGING}/${sourceSha.slice(0, 12)}/aot-artifacts/${repoSlug}/${variant}`,
    },
    copies: [{ from: join(ROOT, "gateway/openclaw-tarball/aot"), to: "gateway/openclaw-tarball/aot" }],
  };
}

export function submitArgs(bundle, directory, { async = false } = {}) {
  const sha = bundle.substitutions._SOURCE_SHA.slice(0, 12);
  const substitutions = Object.entries(bundle.substitutions).map(([key, value]) => `${key}=${value}`).join(",");
  return [
    "builds", "submit", `--project=${PROJECT}`, `--region=${REGION}`, `--service-account=${BUILD_SERVICE_ACCOUNT}`,
    `--config=${join(directory, bundle.config)}`, `--substitutions=${substitutions}`, `--gcs-source-staging-dir=${SOURCE_STAGING}/${sha}/${bundle.label}`,
    "--format=value(id)", ...(async ? ["--async"] : []), directory,
  ];
}

function copyEntry({ from, to, exclude = [] }, directory) {
  if (!existsSync(from)) throw new Error(`Bundle input is missing: ${from}`);
  const target = join(directory, to);
  mkdirSync(dirname(target), { recursive: true });
  cpSync(from, target, { recursive: true, filter: source => !exclude.some(part => source.split("/").pop() === part || (part.startsWith(".") && source.endsWith(part))) });
}

export function stageBundle(bundle, directory, run) {
  if (bundle.archive) {
    run("git", ["-C", ROOT, "archive", "--format=tar", `--output=${join(directory, "source.tar")}`, bundle.archive]);
    run("tar", ["-xf", join(directory, "source.tar"), "-C", directory]);
    rmSync(join(directory, "source.tar"));
  }
  for (const entry of bundle.copies ?? []) copyEntry(entry, directory);
  if (!existsSync(join(directory, bundle.config))) throw new Error(`The bundle has no ${bundle.config}`);
}

export function cleanHead(run) {
  const dirty = run("git", ["-C", ROOT, "status", "--porcelain"]).trim();
  if (dirty) throw new Error("The octogee-cloud checkout must be clean so the qualified source is exactly HEAD");
  return run("git", ["-C", ROOT, "rev-parse", "HEAD"]).trim();
}

export function writeNativeDdl(checkout, sourceSha, directory, run) {
  const head = run("git", ["-C", checkout, "rev-parse", "HEAD"]).trim();
  const dirty = run("git", ["-C", checkout, "status", "--porcelain"]).trim();
  if (head !== sourceSha || dirty) throw new Error(`The OpenClaw checkout must be clean at --source-sha ${sourceSha}; it is ${head}${dirty ? " with uncommitted changes" : ""}`);
  const ddl = run("go", ["-C", join(ROOT, "fleet-controller/go"), "run", "./cmd/qualify-store-catalog", "emit-ddl", checkout]);
  const file = join(directory, "native-ddl.json");
  writeFileSync(file, ddl);
  return file;
}

export function buildNativeTests(directory, run) {
  const file = join(directory, "native.test");
  run("env", ["GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "go", "-C", join(ROOT, NATIVE_TESTS), "test", "-c", "-o", file, "."]);
  return file;
}

export function buildStatus(id, run) {
  const [status, logUrl] = run("gcloud", ["builds", "describe", id, `--project=${PROJECT}`, `--region=${REGION}`, "--format=value(status,logUrl)"]).trim().split(/\s+/);
  return { id, status, logUrl, console: `${CONSOLE}/${id}` };
}

export async function waitForBuilds(ids, run, { sleep = ms => new Promise(done => setTimeout(done, ms)), interval = 30_000 } = {}) {
  const results = {};
  const pending = new Set(ids);
  while (pending.size) {
    for (const id of pending) {
      const result = buildStatus(id, run);
      if (TERMINAL.has(result.status)) {
        results[id] = result;
        pending.delete(id);
      }
    }
    if (pending.size) await sleep(interval);
  }
  const failed = Object.values(results).filter(result => result.status !== "SUCCESS");
  if (failed.length) throw new Error(failed.map(result => `Cloud Build ${result.id} ended ${result.status}: ${result.console}`).join("\n"));
  return results;
}

const run = (command, args) => execFileSync(command, args, { encoding: "utf8", maxBuffer: 64 * 1024 * 1024, stdio: ["ignore", "pipe", "inherit"] });

function options(argv) {
  return Object.fromEntries(argv.filter(arg => arg.startsWith("--")).map(arg => {
    const [key, ...value] = arg.slice(2).split("=");
    return [key, value.length ? value.join("=") : true];
  }));
}

function submit(bundle, { async, dryRun }) {
  const directory = mkdtempSync(join(tmpdir(), `openclaw-qualify-${bundle.label}-`));
  try {
    stageBundle(bundle, directory, run);
    const args = submitArgs(bundle, directory, { async });
    if (dryRun) return { bundle: bundle.label, directory, substitutions: bundle.substitutions, command: ["gcloud", ...args] };
    const id = run("gcloud", args).trim();
    return { bundle: bundle.label, id, ...(async ? {} : buildStatus(id, run)), console: `${CONSOLE}/${id}` };
  } finally {
    if (!dryRun) rmSync(directory, { recursive: true, force: true });
  }
}

export function publishedPinFor(sourceSha, pinPath = join(ROOT, "gateway/openclaw-tarball/current.json")) {
  const pin = JSON.parse(readFileSync(pinPath, "utf8"));
  if (pin.sourceSha !== sourceSha) throw new Error(`current.json pins ${pin.sourceSha}, not --source-sha ${sourceSha}`);
  for (const key of ["openclawObject", "openclawSha256", "mattermostObject", "mattermostSha256"]) {
    if (typeof pin[key] !== "string" || !pin[key]) throw new Error(`current.json is missing ${key}`);
  }
  return pin;
}

export function resolvePinnedVersion(opts) {
  if (typeof opts.version === "string" && opts.version) return opts.version;
  if (typeof opts.checkout === "string" && opts.checkout) {
    return JSON.parse(readFileSync(join(resolve(opts.checkout), "package.json"), "utf8")).version ?? "";
  }
  return "";
}

const COMMANDS = {
  installer: opts => {
    if (opts["from-pin"] === true && (opts.root || opts.mattermost)) {
      throw new Error("--from-pin cannot be combined with --root or --mattermost");
    }
    const usePin = opts["from-pin"] === true || (!opts.root && !opts.mattermost);
    if (usePin) {
      const published = publishedPinFor(opts["source-sha"]);
      return submit(installerBundle({ published, sourceSha: opts["source-sha"], version: resolvePinnedVersion(opts) }), opts);
    }
    const root = requireFile(opts.root, "--root");
    const { commit, version } = archiveBuildInfo(root, run);
    if (commit !== opts["source-sha"]) throw new Error(`${root} was built from ${commit}, not --source-sha`);
    return submit(installerBundle({ root, mattermost: requireFile(opts.mattermost, "--mattermost"), sourceSha: opts["source-sha"], version }), opts);
  },
  postgres: opts => {
    if (opts["from-pin"] === true && opts.root) {
      throw new Error("--from-pin cannot be combined with --root");
    }
    const usePin = opts["from-pin"] === true || !opts.root;
    const published = usePin ? publishedPinFor(opts["source-sha"]) : undefined;
    let root;
    if (!published) {
      root = requireFile(opts.root, "--root");
      const { commit } = archiveBuildInfo(root, run);
      if (commit !== opts["source-sha"]) throw new Error(`${root} was built from ${commit}, not --source-sha`);
    }
    const scratch = mkdtempSync(join(tmpdir(), "openclaw-native-ddl-"));
    try {
      const nativeDdl = writeNativeDdl(resolve(opts.checkout ?? ""), opts["source-sha"], scratch, run);
      const nativeTests = buildNativeTests(scratch, run);
      return submit(postgresBundle({ root, published, sourceSha: opts["source-sha"], previousObject: opts["previous-object"], previousSha: opts["previous-sha"], nativeDdl, nativeTests }), opts);
    } finally {
      rmSync(scratch, { recursive: true, force: true });
    }
  },
  images: opts => {
    const { sourceSha } = JSON.parse(readFileSync(join(ROOT, "gateway/openclaw-tarball/current.json"), "utf8"));
    return submit(imagesBundle({ cloudSha: cleanHead(run), sourceSha }), opts);
  },
  aot: opts => submit(aotBundle({
    sourceSha: opts["source-sha"],
    ...(opts["openclaw-repo"] !== undefined ? { openclawRepo: opts["openclaw-repo"] } : {}),
    ...(opts["apply-carry"] !== undefined ? { applyCarry: opts["apply-carry"] } : {}),
  }), opts),
  wait: (opts, ids) => waitForBuilds(ids, run),
};

async function cli([command, ...rest]) {
  if (!Object.hasOwn(COMMANDS, command ?? "")) {
    throw new Error([
      "Usage:",
      "  qualify.mjs installer (--root=<openclaw tgz> --mattermost=<mattermost tgz> | --from-pin [--version=<ver>|--checkout=<dir>]) --source-sha=<sha> [--async] [--dry-run]",
      "  qualify.mjs postgres [--root=<openclaw tgz> | --from-pin] --checkout=<clean OpenClaw checkout> --source-sha=<sha> --previous-object=<name#generation> --previous-sha=<sha> [--async] [--dry-run]",
      "  qualify.mjs images [--async] [--dry-run]   (from a clean octogee-cloud checkout whose current.json names the build)",
      "  qualify.mjs aot --source-sha=<sha> [--openclaw-repo=ceckert/openclaw] [--apply-carry=true|false] [--async] [--dry-run]",
      "  qualify.mjs wait <build id>...",
    ].join("\n"));
  }
  const opts = options(rest);
  return COMMANDS[command]({ ...opts, dryRun: opts["dry-run"] === true, async: opts.async === true }, rest.filter(arg => !arg.startsWith("--")));
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  try {
    process.stdout.write(`${JSON.stringify(await cli(process.argv.slice(2)), null, 2)}\n`);
  } catch (error) {
    console.error(error instanceof Error ? error.message : error);
    process.exit(1);
  }
}
