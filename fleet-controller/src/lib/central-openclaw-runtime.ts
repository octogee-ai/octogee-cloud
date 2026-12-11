import { createHash } from "node:crypto";
import { posix } from "node:path";
import { Readable, Transform } from "node:stream";
import { pipeline } from "node:stream/promises";
import { isDeepStrictEqual } from "node:util";
import { createGunzip } from "node:zlib";
import { extract, type Header } from "tar-stream";
import type { CompareInstalledOpenClaw, OpenClawBuildComparison } from "./verified-openclaw-build.js";

const DIGEST = /^sha256:[a-f0-9]{64}$/;
const MAX_JSON = 512 * 1024;
const MAX_COMPRESSED_PAIR = 96 * 1024 * 1024;
const MAX_COMPRESSED_LAYER = 48 * 1024 * 1024;
const MAX_EXPANDED_LAYER = 192 * 1024 * 1024;
const MAX_EXPANDED_PAIR = 512 * 1024 * 1024;
const MAX_PAIR_LAYERS = 160;
const MAX_TRACKED_ENTRIES = 30_000;
const MAX_CACHED_PAIRS = 32;
const MAX_PENDING_PAIRS = 3;
const REQUEST_TIMEOUT_MS = 15_000;
const COMPARISON_TIMEOUT_MS = 180_000;
const PROTECTED_PATHS = [
  "usr/local/lib/node_modules/openclaw", "usr/local/bin/node", "usr/local/bin/openclaw",
  "usr/local/bin/entrypoint.sh", "octogee/gateway/bundled-entrypoint-runner.sh",
  "opt/openclaw-runtime-deps", "octogee/extensions", "usr/lib", "lib", "lib64",
  "etc/ld.so.conf", "etc/ld.so.conf.d", "etc/ld.so.cache", "etc/ld.so.preload",
];

type Input = { repository: string; accessToken(): Promise<string>; log(message: string): void; request?: typeof fetch };
type Descriptor = { digest: string; size: number };
type Layer = Descriptor & { diffId: string };
type Image = { layers: Layer[]; launch: unknown };
type RuntimeFiles = Map<string, string>;
type Registry = (path: string, accept: string) => Promise<Response>;

function record(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("invalid OCI record");
  return value as Record<string, unknown>;
}

function descriptor(value: unknown): Descriptor {
  const { digest, size } = record(value);
  if (typeof digest !== "string" || !DIGEST.test(digest) ||
      typeof size !== "number" || !Number.isSafeInteger(size) || size <= 0) throw new Error("invalid OCI descriptor");
  return { digest, size };
}

function digestOf(data: Uint8Array): string {
  return `sha256:${createHash("sha256").update(data).digest("hex")}`;
}

class RegistryUnavailableError extends Error {}
class RegistryComparisonBudgetError extends Error {}

const TRANSIENT_NETWORK_CODES = new Set([
  "ABORT_ERR", "ECONNREFUSED", "ECONNRESET", "ETIMEDOUT", "EAI_AGAIN",
  "UND_ERR_CONNECT_TIMEOUT", "UND_ERR_HEADERS_TIMEOUT", "UND_ERR_BODY_TIMEOUT", "UND_ERR_SOCKET",
]);

function registryUnavailable(error: unknown): boolean {
  if (error instanceof RegistryUnavailableError) return true;
  if (!(error instanceof Error)) return false;
  const code = (error as NodeJS.ErrnoException).code;
  return ["TimeoutError", "AbortError"].includes(error.name) ||
    TRANSIENT_NETWORK_CODES.has(code ?? "") ||
    (error.cause instanceof Error && error.cause !== error && registryUnavailable(error.cause));
}

function bytes(response: Response): Readable {
  const status = response.status;
  if (status === 408 || status === 429 || status >= 500) {
    throw new RegistryUnavailableError(`registry returned ${status}`);
  }
  if (!response.ok || !response.body) throw new Error(`registry returned ${status}`);
  return Readable.from(response.body);
}

async function readJson(response: Response, digest: string): Promise<Record<string, unknown>> {
  const chunks: Buffer[] = [];
  let count = 0;
  for await (const data of bytes(response)) {
    count += data.length;
    if (count > MAX_JSON) throw new Error("OCI descriptor is too large");
    chunks.push(data);
  }
  const data = Buffer.concat(chunks);
  if (digestOf(data) !== digest) throw new Error("OCI descriptor digest mismatch");
  return record(JSON.parse(data.toString("utf8")));
}

function environment(values: unknown): string[] {
  if (!Array.isArray(values) || values.some(value => typeof value !== "string")) throw new Error("invalid OCI environment");
  const keys = values.map(value => value.split("=", 1)[0]);
  if (new Set(keys).size !== keys.length) throw new Error("duplicate OCI environment names");
  return values.filter(value => !value.startsWith("BUILD_SHA=")).sort();
}

function launchIdentity(config: Record<string, unknown>): unknown {
  const runtime = record(config.config);
  const { Env, Entrypoint, Cmd, User, WorkingDir, Shell, Volumes } = runtime;
  return {
    platform: [config.os, config.architecture, config.variant ?? null],
    environment: environment(Env), Entrypoint, Cmd, User, WorkingDir, Shell, Volumes,
  };
}

async function image(registry: Registry, reference: string): Promise<Image> {
  const [name, digest] = reference.split("@");
  const meta = await readJson(await registry(`${name}/manifests/${digest}`,
    "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"), digest);
  if (Array.isArray(meta.manifests)) throw new RegistryComparisonBudgetError("OCI index does not identify the observed platform image manifest");
  const config = descriptor(meta.config);
  if (meta.schemaVersion !== 2 || !Array.isArray(meta.layers) || config.size > MAX_JSON) throw new Error("unsupported OCI image manifest");
  const configData = await readJson(await registry(`${name}/blobs/${config.digest}`, "application/octet-stream"), config.digest);
  const rootfs = record(configData.rootfs);
  const diffIds = rootfs.diff_ids;
  if (rootfs.type !== "layers" || !Array.isArray(diffIds) || diffIds.length !== meta.layers.length ||
      diffIds.some(value => typeof value !== "string" || !DIGEST.test(value))) throw new Error("invalid OCI root filesystem");
  const layers = meta.layers.map((value, index) => ({ ...descriptor(value), diffId: diffIds[index] as string }));
  return { layers, launch: launchIdentity(configData) };
}

function layerSuffixes(source: Image, target: Image): [Layer[], Layer[]] {
  const firstChange = source.layers.findIndex((layer, index) => layer.digest !== target.layers[index]?.digest || layer.diffId !== target.layers[index]?.diffId);
  const prefix = firstChange < 0 ? source.layers.length : firstChange;
  const tail: [Layer[], Layer[]] = [source.layers.slice(prefix), target.layers.slice(prefix)];
  const work = tail.flat();
  if (prefix === 0) throw new RegistryComparisonBudgetError("OCI runtime images lack a shared layer prefix");
  if (work.length > MAX_PAIR_LAYERS || work.some(layer => layer.size > MAX_COMPRESSED_LAYER) ||
      work.reduce((total, entry) => total + entry.size, 0) > MAX_COMPRESSED_PAIR) throw new RegistryComparisonBudgetError("OCI runtime comparison exceeds its budget");
  return tail;
}

function entryPath(name: string): string {
  if (name.includes("\\") || name.startsWith("/") || name.split("/").includes("..")) throw new Error("invalid OCI entry path");
  return posix.normalize(name).replace(/^\.\//, "").replace(/\/$/, "");
}

function withinRuntime(name: string): boolean {
  return PROTECTED_PATHS.some(root => name === root || name.startsWith(`${root}/`));
}

function isRuntimeAncestor(name: string): boolean {
  return name === "." || PROTECTED_PATHS.some(root => root.startsWith(`${name}/`));
}

function runtimeEntry(header: Header): string | null {
  const path = entryPath(header.name);
  const pieces = path.split("/");
  const marker = pieces.findIndex(part => part.startsWith(".wh."));
  if (marker >= 0) {
    const parent = pieces.slice(0, marker).join("/") || ".";
    const subject = pieces[marker] === ".wh..wh..opq" ? parent : posix.join(parent, pieces[marker].slice(4));
    if (withinRuntime(subject) || isRuntimeAncestor(subject)) throw new RegistryComparisonBudgetError("OCI layer masks installed runtime files");
    return null;
  }
  if (isRuntimeAncestor(path) && header.type !== "directory") throw new RegistryComparisonBudgetError("OCI layer replaces a runtime ancestor");
  if (!withinRuntime(path) && !isRuntimeAncestor(path)) return null;
  if (header.type !== "directory" && header.type !== "file") throw new RegistryComparisonBudgetError("OCI layer uses a link or special file in the runtime");
  if (Object.keys(header.pax ?? {}).some(key => !["path", "size", "mtime", "atime", "ctime"].includes(key))) {
    throw new RegistryComparisonBudgetError("OCI layer uses unsupported runtime metadata");
  }
  return path;
}

function meter(limit: number) {
  const hash = createHash("sha256");
  let count = 0;
  return {
    stream: new Transform({
      transform(data: Buffer, _encoding, done) {
        count += data.length;
        if (count > limit) return done(new RegistryComparisonBudgetError("OCI layer exceeded its byte budget"));
        hash.update(data);
        done(null, data);
      },
    }),
    result: () => ({ digest: `sha256:${hash.digest("hex")}`, count }),
  };
}

async function readCompressedLayer(response: Response, layer: Layer): Promise<Buffer> {
  const archive = Buffer.alloc(layer.size);
  let offset = 0;
  for await (const data of bytes(response)) {
    if (!(data instanceof Uint8Array) || offset + data.length > archive.length) {
      throw new Error("OCI layer exceeds the compressed descriptor size");
    }
    archive.set(data, offset);
    offset += data.length;
  }
  if (offset !== layer.size || digestOf(archive) !== layer.digest) {
    throw new Error("OCI layer compressed digest or size mismatch");
  }
  return archive;
}

async function scanLayer(
  archive: Buffer, layer: Layer, files: RuntimeFiles, expandedLimit: number, signal: AbortSignal,
): Promise<number> {
  const unpack = extract();
  unpack.on("entry", (header, stream, next) => {
    let path: string | null;
    try { path = runtimeEntry(header); }
    catch (error) { next(error as Error); return; }
    const hash = createHash("sha256");
    if (path) stream.on("data", chunk => {
      if (Buffer.isBuffer(chunk)) hash.update(chunk);
      else stream.destroy(new Error("OCI layer contains a non-byte data stream"));
    });
    stream.once("end", () => {
      if (path) files.set(path, JSON.stringify([header.type, header.mode, header.uid, header.gid, hash.digest("hex")]));
      if (files.size > MAX_TRACKED_ENTRIES) return next(new RegistryComparisonBudgetError("OCI runtime has too many changed files"));
      next();
    });
    stream.resume();
  });
  const expanded = meter(Math.min(expandedLimit, MAX_EXPANDED_LAYER));
  await pipeline(Readable.from([archive]), createGunzip(), expanded.stream, unpack, { signal });
  const tar = expanded.result();
  if (tar.digest !== layer.diffId) throw new Error("OCI layer root filesystem digest mismatch");
  return tar.count;
}

async function compareImages(registry: Registry, source: string, target: string, signal: AbortSignal): Promise<OpenClawBuildComparison> {
  const [left, right] = await Promise.all([image(registry, source), image(registry, target)]);
  if (!isDeepStrictEqual(left.launch, right.launch)) return "different";
  const [leftLayers, rightLayers] = layerSuffixes(left, right);
  let expanded = 0;
  async function scan(reference: string, layers: Layer[]): Promise<RuntimeFiles> {
    const files: RuntimeFiles = new Map();
    const name = reference.split("@")[0];
    for (const layer of layers) {
      const response = await registry(`${name}/blobs/${layer.digest}`, "application/octet-stream");
      const archive = await readCompressedLayer(response, layer);
      expanded += await scanLayer(archive, layer, files, MAX_EXPANDED_PAIR - expanded, signal);
    }
    return files;
  }
  const sourceFiles = await scan(source, leftLayers);
  const targetFiles = await scan(target, rightLayers);
  return isDeepStrictEqual(sourceFiles, targetFiles) ? "same" : "different";
}

function centralReference(reference: string, repository: string): string | null {
  const prefix = `${repository}/`;
  if (!reference.startsWith(prefix)) return null;
  const [image, digest] = reference.slice(prefix.length).split("@");
  return image === "octogee-gateway" && DIGEST.test(digest ?? "") && reference === `${prefix}${image}@${digest}`
    ? `${repository.slice(repository.indexOf("/") + 1)}/${image}@${digest}`
    : null;
}

function readRegistryAccessToken(readToken: Input["accessToken"]): Promise<string> {
  const deadline = AbortSignal.timeout(REQUEST_TIMEOUT_MS);
  return new Promise((resolve, reject) => {
    const timeout = () => reject(deadline.reason);
    deadline.addEventListener("abort", timeout, { once: true });
    void Promise.resolve().then(readToken).then(resolve, reject)
      .finally(() => deadline.removeEventListener("abort", timeout));
  });
}

export function createCentralOpenClawRuntimeComparison(input: Input): CompareInstalledOpenClaw {
  const request = input.request ?? fetch;
  const host = input.repository.split("/")[0];
  const cached = new Map<string, Promise<OpenClawBuildComparison>>();
  let pending = 0;
  let queued = Promise.resolve();
  return (sourceImage, targetImage) => {
    const source = centralReference(sourceImage, input.repository);
    const target = centralReference(targetImage, input.repository);
    if (!source || !target) return Promise.resolve("unknown");
    if (source === target) return Promise.resolve("same");
    const key = [source, target].sort().join("|");
    const prior = cached.get(key);
    if (prior) return prior;
    if (pending >= MAX_PENDING_PAIRS) return Promise.resolve("unavailable");
    pending++;
    const read = queued.then(async () => {
      const deadline = AbortSignal.timeout(COMPARISON_TIMEOUT_MS);
      try {
        const token = await readRegistryAccessToken(input.accessToken);
        return await compareImages((path, accept) => request(`https://${host}/v2/${path}`, {
          headers: { Authorization: `Bearer ${token}`, Accept: accept },
          signal: AbortSignal.any([deadline, AbortSignal.timeout(REQUEST_TIMEOUT_MS)]),
        }), source, target, deadline);
      } catch (error) {
        input.log(`[openclaw-build] Could not verify installed runtime for the immutable image pair: ${error instanceof Error ? error.message : String(error)}`);
        if (error instanceof RegistryComparisonBudgetError) return "budget-exceeded" as const;
        return !deadline.aborted && registryUnavailable(error) ? "unavailable" as const : "unknown" as const;
      }
    }).then(result => {
      pending--;
      if (result === "unknown" || result === "unavailable") cached.delete(key);
      return result;
    });
    queued = read.then(() => undefined);
    if (cached.size === MAX_CACHED_PAIRS) cached.delete(cached.keys().next().value!);
    cached.set(key, read);
    return read;
  };
}
