#!/usr/bin/env node
// Pure-Node verifier for packaged OpenClaw Bun AOT archives: verify-aot-archive.mjs --dir=<dir> [--source-sha=<sha>] [--bun-sha256=<sha>] [--expected-sha256=<sha>] [--plugins-file=<path>] [--json]
import { createHash } from "node:crypto";
import { createReadStream, readFileSync } from "node:fs";
import { join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { createGunzip } from "node:zlib";

export const DEFAULT_ARCHIVE_NAME = "openclaw-aot-linux-x64.tar.gz";
export const DEFAULT_PLUGINS_FILE = fileURLToPath(new URL("./plugins.txt", import.meta.url));
export const PINNED_BUN_SHA256 = "323303f7f3d43ff465f76d452a6a3a4a95c1493f76a4441b3f819f9a4e197f63";
const MANIFEST_FILE = "manifest.json";
const SUPPORT_MANIFEST_FILE = "support-manifest.json";
const RUNTIME_CHECKSUMS_FILE = "runtime-checksums.sha256";

function requireOk(condition, message) {
  if (!condition) throw new Error(`Invalid AOT archive: ${message}`);
}

function compareCodeUnits(left, right) {
  if (left < right) return -1;
  if (left > right) return 1;
  return 0;
}

export function readPluginsList(filePath) {
  return readFileSync(filePath, "utf8")
    .split(/\r?\n/)
    .map(line => line.trim())
    .filter(line => line.length > 0 && !line.startsWith("#"))
    .sort(compareCodeUnits);
}

export function parseChecksumsFile(content) {
  const entries = new Map();
  for (const line of content.split(/\r?\n/)) {
    if (!line) continue;
    const separator = line.indexOf("  ");
    requireOk(separator === 64, `malformed checksum line: ${line}`);
    const sha256 = line.slice(0, 64);
    const name = line.slice(66);
    requireOk(/^[a-f0-9]{64}$/.test(sha256), `invalid sha256 for ${name}`);
    requireOk(name.length > 0 && !entries.has(name), `duplicate or empty checksum entry: ${name}`);
    entries.set(name, sha256);
  }
  return entries;
}

export function sha256FileStream(filePath) {
  return new Promise((resolveHash, rejectHash) => {
    const hash = createHash("sha256");
    const stream = createReadStream(filePath);
    stream.on("data", chunk => hash.update(chunk));
    stream.on("error", rejectHash);
    stream.on("end", () => resolveHash(hash.digest("hex")));
  });
}

function readTarString(buffer, start, end) {
  let stop = start;
  while (stop < end && buffer[stop] !== 0) stop += 1;
  return buffer.subarray(start, stop).toString("utf8");
}

function readTarNumber(buffer, start, length) {
  if ((buffer[start] & 0x80) !== 0) {
    let value = 0n;
    for (let index = 1; index < length; index += 1) {
      value = (value << 8n) | BigInt(buffer[start + index]);
    }
    return Number(value);
  }
  const text = readTarString(buffer, start, start + length).trim();
  return text ? Number.parseInt(text, 8) : 0;
}

function parsePaxRecords(content) {
  const records = {};
  let offset = 0;
  while (offset < content.length) {
    const space = content.indexOf(" ", offset);
    if (space === -1) break;
    const length = Number.parseInt(content.slice(offset, space), 10);
    if (!Number.isFinite(length) || length <= 0) break;
    const record = content.slice(space + 1, offset + length - 1);
    const eq = record.indexOf("=");
    if (eq !== -1) records[record.slice(0, eq)] = record.slice(eq + 1);
    offset += length;
  }
  return records;
}

function isZeroBlock(block) {
  for (let index = 0; index < 512; index += 1) {
    if (block[index] !== 0) return false;
  }
  return true;
}

function trimTrailingNulls(text) {
  let end = text.length;
  while (end > 0 && text.charCodeAt(end - 1) === 0) end -= 1;
  return text.slice(0, end);
}

function createTarParser(entries) {
  const parser = {
    state: "header",
    zeroBlocks: 0,
    nextPax: null,
    nextLongName: null,
    current: null,
  };

  function finishData() {
    const cur = parser.current;
    if (cur.metaType === "x") {
      parser.nextPax = parsePaxRecords(Buffer.concat(cur.chunks).toString("utf8"));
    } else if (cur.metaType === "L") {
      parser.nextLongName = trimTrailingNulls(Buffer.concat(cur.chunks).toString("utf8"));
    } else if (cur.metaType === null) {
      entries.push({ name: cur.name, type: "file", mode: cur.mode, size: cur.size, sha256: cur.hash.digest("hex") });
    }
    parser.state = cur.padding > 0 ? "padding" : "header";
    if (cur.padding === 0) parser.current = null;
  }

  function parseHeaderFields(header) {
    const rawName = readTarString(header, 0, 100);
    const prefix = readTarString(header, 345, 500);
    const baseName = prefix ? `${prefix}/${rawName}` : rawName;
    const mode = readTarNumber(header, 100, 8);
    const rawSize = readTarNumber(header, 124, 12);
    const typeByte = header[156];
    const type = typeByte === 0 ? "0" : String.fromCharCode(typeByte);
    const size = parser.nextPax?.size ? Number.parseInt(parser.nextPax.size, 10) : rawSize;
    const rawPath = parser.nextLongName ?? parser.nextPax?.path ?? baseName;
    parser.nextPax = null;
    parser.nextLongName = null;
    return { name: rawPath.replace(/^\.\//, "").replace(/\/$/, ""), mode, size, type };
  }

  function consumeHeader(header) {
    if (isZeroBlock(header)) {
      parser.zeroBlocks += 1;
      return;
    }
    parser.zeroBlocks = 0;
    const { name, mode, size, type } = parseHeaderFields(header);
    const padding = (512 - (size % 512)) % 512;

    if (type === "x" || type === "g" || type === "L") {
      parser.current = { metaType: type, size, remaining: size, padding, chunks: [] };
      parser.state = size > 0 ? "data" : "header";
      return;
    }
    if (type === "5") {
      entries.push({ name, type: "directory", mode, size: 0, sha256: null });
      return;
    }
    if (type !== "0") {
      entries.push({ name, type: `other:${type}`, mode, size, sha256: null });
      parser.current = { metaType: "skip", size, remaining: size, padding };
      parser.state = size > 0 ? "data" : "header";
      return;
    }
    const hash = createHash("sha256");
    if (size === 0) {
      entries.push({ name, type: "file", mode, size: 0, sha256: hash.digest("hex") });
      return;
    }
    parser.current = { metaType: null, name, mode, size, remaining: size, padding, hash };
    parser.state = "data";
  }

  function step(pending) {
    if (parser.state === "header") {
      if (pending.length < 512) return { pending, progressed: false };
      consumeHeader(pending.subarray(0, 512));
      return { pending: pending.subarray(512), progressed: true };
    }
    if (parser.state === "padding") {
      if (pending.length < parser.current.padding) return { pending, progressed: false };
      const rest = pending.subarray(parser.current.padding);
      parser.current = null;
      parser.state = "header";
      return { pending: rest, progressed: true };
    }
    if (pending.length === 0) return { pending, progressed: false };
    const take = Math.min(parser.current.remaining, pending.length);
    const slice = pending.subarray(0, take);
    parser.current.remaining -= take;
    if (parser.current.metaType === null) parser.current.hash.update(slice);
    else if (parser.current.chunks) parser.current.chunks.push(slice);
    if (parser.current.remaining === 0) finishData();
    return { pending: pending.subarray(take), progressed: true };
  }

  return { parser, step };
}

export async function streamTarGzEntries(tarGzPath) {
  const entries = [];
  const gunzip = createGunzip();
  createReadStream(tarGzPath).pipe(gunzip);
  const { parser, step } = createTarParser(entries);
  let pending = Buffer.alloc(0);

  for await (const chunk of gunzip) {
    pending = pending.length ? Buffer.concat([pending, chunk]) : chunk;
    let progressed = true;
    while (progressed) {
      const next = step(pending);
      pending = next.pending;
      progressed = next.progressed;
    }
  }
  requireOk(parser.state === "header" && parser.zeroBlocks >= 1, "truncated tar archive");
  return entries;
}

function validatePluginsClosure(manifest, pluginsFile) {
  if (!pluginsFile) return;
  const expectedPlugins = readPluginsList(pluginsFile);
  const actualPlugins = [...(manifest.plugins?.embedded ?? [])].sort(compareCodeUnits);
  const missing = expectedPlugins.filter(plugin => !actualPlugins.includes(plugin));
  const extra = actualPlugins.filter(plugin => !expectedPlugins.includes(plugin));
  requireOk(
    missing.length === 0 && extra.length === 0,
    `plugins.txt closure mismatch (missing: [${missing.join(", ")}], extra: [${extra.join(", ")}])`,
  );
}

function validateManifests({ manifest, support, sourceSha, bunSha256, pluginsFile }) {
  requireOk(manifest.mode === "aot", `manifest.mode must be "aot", got ${JSON.stringify(manifest.mode)}`);
  requireOk(
    manifest.target?.platform === "linux" && manifest.target?.arch === "x64",
    `unexpected target ${JSON.stringify(manifest.target)}`,
  );
  requireOk(/^[a-f0-9]{40}$/.test(manifest.openclaw?.commit ?? ""), "manifest.openclaw.commit must be a 40-char SHA");
  if (sourceSha) {
    requireOk(manifest.openclaw.commit === sourceSha, `source commit ${manifest.openclaw.commit} does not match expected ${sourceSha}`);
  }
  requireOk(/^[a-f0-9]{64}$/.test(manifest.bun?.executableSha256 ?? ""), "manifest.bun.executableSha256 must be a 64-char SHA-256");
  if (bunSha256) {
    requireOk(manifest.bun.executableSha256 === bunSha256, `compiler sha256 ${manifest.bun.executableSha256} does not match expected ${bunSha256}`);
  }
  for (const field of ["id", "pluginSetSha256", "moduleGraphSha256"]) {
    requireOk(/^[a-f0-9]{64}$/.test(manifest.build?.[field] ?? ""), `manifest.build.${field} must be a 64-char SHA-256`);
    requireOk(manifest.build[field] === support.build?.[field], `support-manifest.json mismatch for build.${field}`);
  }
  requireOk(
    manifest.carryPatches && Object.values(manifest.carryPatches).every(digest => /^[a-f0-9]{64}$/.test(digest)),
    "manifest.carryPatches must name each applied patch with its SHA-256",
  );
  validatePluginsClosure(manifest, pluginsFile);
}

function collectArchiveInventory(tarEntries, manifest) {
  const fileMap = new Map();
  let runtimeBytes = 0;
  for (const entry of tarEntries) {
    requireOk(entry.name.length > 0 && !entry.name.startsWith("/") && !entry.name.split("/").includes(".."), `unsafe archive path ${entry.name}`);
    if (entry.type === "directory") {
      requireOk(entry.name === "runtime" || entry.name.startsWith("runtime/"), `unexpected directory ${entry.name}`);
      continue;
    }
    requireOk(entry.type === "file" && !fileMap.has(entry.name), `unexpected or duplicate entry ${entry.name} (${entry.type})`);
    if (entry.name === "openclaw") {
      requireOk((entry.mode & 0o111) !== 0, "openclaw binary is not executable");
      requireOk(entry.size === manifest.executable?.sizeBytes, "openclaw executable size mismatch");
    } else if (entry.name !== MANIFEST_FILE) {
      requireOk(entry.name.startsWith("runtime/"), `unexpected archive file ${entry.name}`);
      runtimeBytes += entry.size;
    }
    fileMap.set(entry.name, entry.sha256);
  }
  return { fileMap, runtimeBytes };
}

function computeRuntimeTreeSha256(fileMap) {
  const runtimeHash = createHash("sha256");
  const runtimePaths = [...fileMap.keys()].filter(name => name.startsWith("runtime/")).sort(compareCodeUnits);
  for (const name of runtimePaths) {
    runtimeHash.update(`${name.slice(8)}\0file\0${fileMap.get(name)}\n`);
  }
  return runtimeHash.digest("hex");
}

async function verifyTopLevelChecksums(root, archiveName, expectedArchiveSha256) {
  const checksums = parseChecksumsFile(readFileSync(join(root, "SHA256SUMS"), "utf8"));
  const expectedFiles = [archiveName, MANIFEST_FILE, SUPPORT_MANIFEST_FILE, RUNTIME_CHECKSUMS_FILE];
  requireOk(
    checksums.size === expectedFiles.length && expectedFiles.every(name => checksums.has(name)),
    `SHA256SUMS must list exactly ${expectedFiles.join(", ")}`,
  );
  if (expectedArchiveSha256) {
    requireOk(checksums.get(archiveName) === expectedArchiveSha256, "pinned archive SHA-256 mismatch");
  }
  for (const [name, expected] of checksums.entries()) {
    const actual = await sha256FileStream(join(root, name));
    requireOk(actual === expected, `checksum mismatch for ${name}`);
  }
  return checksums;
}

export async function verifyAotArchive({
  dir,
  archiveName = DEFAULT_ARCHIVE_NAME,
  expectedArchiveSha256,
  sourceSha,
  bunSha256,
  pluginsFile = DEFAULT_PLUGINS_FILE,
}) {
  const root = resolve(dir);
  const checksums = await verifyTopLevelChecksums(root, archiveName, expectedArchiveSha256);
  const manifest = JSON.parse(readFileSync(join(root, MANIFEST_FILE), "utf8"));
  const support = JSON.parse(readFileSync(join(root, SUPPORT_MANIFEST_FILE), "utf8"));
  validateManifests({ manifest, support, sourceSha, bunSha256, pluginsFile });

  const tarEntries = await streamTarGzEntries(join(root, archiveName));
  const { fileMap, runtimeBytes } = collectArchiveInventory(tarEntries, manifest);

  const expectedInventory = parseChecksumsFile(readFileSync(join(root, RUNTIME_CHECKSUMS_FILE), "utf8"));
  requireOk(fileMap.size === expectedInventory.size, `archive file count ${fileMap.size} does not match ${RUNTIME_CHECKSUMS_FILE} (${expectedInventory.size})`);
  for (const [name, expectedHash] of expectedInventory.entries()) {
    requireOk(fileMap.get(name) === expectedHash, `archive inventory mismatch for ${name}`);
  }
  requireOk(fileMap.get(MANIFEST_FILE) === checksums.get(MANIFEST_FILE), "embedded manifest.json differs from sibling manifest.json");
  requireOk(fileMap.get("openclaw") === manifest.executable?.sha256, "openclaw executable SHA-256 mismatch");
  requireOk(manifest.runtime?.symlinkCount === 0, "runtime symlinkCount must be 0");
  requireOk(manifest.runtime?.sizeBytes === runtimeBytes, `runtime sizeBytes ${manifest.runtime?.sizeBytes} does not match ${runtimeBytes}`);
  requireOk(manifest.runtime?.fileCount === fileMap.size - 2, `runtime fileCount ${manifest.runtime?.fileCount} does not match ${fileMap.size - 2}`);

  const actualRuntimeSha256 = computeRuntimeTreeSha256(fileMap);
  requireOk(actualRuntimeSha256 === manifest.runtime?.sha256, "runtime tree SHA-256 mismatch");

  return {
    archive: archiveName,
    archiveSha256: checksums.get(archiveName),
    manifestSha256: checksums.get(MANIFEST_FILE),
    executableSha256: fileMap.get("openclaw"),
    runtimeSha256: actualRuntimeSha256,
    runtimeFileCount: manifest.runtime.fileCount,
    runtimeBytes,
    embeddedPlugins: manifest.plugins?.embedded?.length ?? 0,
    build: manifest.build,
    openclaw: manifest.openclaw,
  };
}

function parseArgs(argv) {
  const options = {};
  for (let index = 0; index < argv.length; index += 1) {
    const arg = argv[index];
    if (arg.startsWith("--")) {
      const eq = arg.indexOf("=");
      if (eq !== -1) options[arg.slice(2, eq)] = arg.slice(eq + 1);
      else if (argv[index + 1] !== undefined && !argv[index + 1].startsWith("--")) {
        options[arg.slice(2)] = argv[index + 1];
        index += 1;
      } else {
        options[arg.slice(2)] = true;
      }
    } else if (!options.dir) {
      options.dir = arg;
    }
  }
  return options;
}

function resolvePluginsOption(options) {
  if (options["no-plugins-check"] === true) return null;
  if (typeof options["plugins-file"] === "string") return options["plugins-file"];
  return DEFAULT_PLUGINS_FILE;
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const options = parseArgs(process.argv.slice(2));
  if (typeof options.dir !== "string" || !options.dir) {
    console.error("Usage: verify-aot-archive.mjs --dir=<dir> [--archive=<name>] [--expected-sha256=<sha>] [--source-sha=<sha>] [--bun-sha256=<sha>] [--plugins-file=<path>] [--json]");
    process.exit(2);
  }
  try {
    const summary = await verifyAotArchive({
      dir: options.dir,
      archiveName: typeof options.archive === "string" ? options.archive : DEFAULT_ARCHIVE_NAME,
      expectedArchiveSha256: typeof options["expected-sha256"] === "string" ? options["expected-sha256"] : undefined,
      sourceSha: typeof options["source-sha"] === "string" ? options["source-sha"] : undefined,
      bunSha256: typeof options["bun-sha256"] === "string" ? options["bun-sha256"] : undefined,
      pluginsFile: resolvePluginsOption(options),
    });
    if (options.json === true) {
      process.stdout.write(`${JSON.stringify(summary, null, 2)}\n`);
    } else {
      process.stdout.write(`Verification passed\nArchive: ${summary.archiveSha256}\nManifest: ${summary.manifestSha256}\nExecutable: ${summary.executableSha256}\nRuntime: ${summary.runtimeSha256} (${summary.runtimeFileCount} files)\n`);
    }
  } catch (error) {
    console.error(error instanceof Error ? error.message : error);
    process.exit(1);
  }
}
