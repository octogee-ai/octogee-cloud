// Offline consistency check. The output is an index for independent review,
// never a promotion receipt, authorization, or substitute for original files.
import { closeSync, constants, fstatSync, lstatSync, openSync, readSync } from "node:fs";
import { sep } from "node:path";
import { evaluateQualificationReceipt, evaluateWithdrawalObservation, sha256Hex } from "./qualify-openshell-canary.mjs";

const [kind, dir, ...extra] = process.argv.slice(2);
const hashes = {};
const inputs = [];
const counts = new Set(["activeSandboxContainers", "passedCount", "totalCount", "epoch", "removalGeneration",
  "fromMs", "toMs", "pending", "allocatedMs", "sessionMs", "builderMs", "runningMs"]);
const check = ok => { if (!ok) throw new Error(); };
const text = value => typeof value === "string" && value.trim().length > 0;
const integer = n => Number.isSafeInteger(n) && n >= 0;

// JSON.parse validates the grammar but discards duplicate members.
// Scan the validated text, comparing decoded names within each object.
function unambiguousJSON(bytes) {
  const source = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
  const data = JSON.parse(source, (key, value, context) => {
    // Compare to the exact JSON token before trusting any rounded JS number.
    if (counts.has(key) && typeof value === "number") {
      check(integer(value) && context.source === String(value));
    }
    return value;
  });
  const objects = [];
  for (let i = 0; i < source.length; i++) {
    if (source[i] === "{") {
      check(objects.length < 128);
      objects.push(new Set());
    } else if (source[i] === "}") {
      objects.pop();
    } else if (source[i] === '"') {
      const start = i++;
      while (source[i] !== '"') i += source[i] === "\\" ? 2 : 1;
      let end = i + 1;
      while (/\s/.test(source[end])) end++;
      if (source[end] !== ":") continue;
      const key = JSON.parse(source.slice(start, i + 1));
      const names = objects.at(-1);
      check(!names.has(key));
      names.add(key);
    }
  }
  return data;
}

function load(name) {
  // Preserve the OS lookup order for a symlink followed by "..".
  const path = dir + sep + name + ".json";
  const fd = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  const st = fstatSync(fd, { bigint: true });
  inputs.push({ fd, path, st });
  check(st.isFile() && st.size > 0n && st.size <= 4194304n);
  const bytes = Buffer.alloc(Number(st.size));
  check(readSync(fd, bytes) === bytes.length && readSync(fd, Buffer.alloc(1)) === 0);
  hashes[name] = sha256Hex(bytes);
  const data = unambiguousJSON(bytes);
  check(data && typeof data === "object" && !Array.isArray(data));
  return { bytes, data };
}

// Keep original handles open so inode reuse cannot hide a replacement.
// A private, quiescent directory remains a prerequisite after this check.
function recheckInputs() {
  for (const { fd, path, st } of inputs) {
    for (const current of [fstatSync(fd, { bigint: true }), lstatSync(path, { bigint: true })]) {
      check(current.isFile() && current.dev === st.dev && current.ino === st.ino &&
        current.size === st.size && current.mtimeNs === st.mtimeNs && current.ctimeNs === st.ctimeNs);
    }
  }
}

// Compare chronology at the source's precision. Allocation uses UnixMillis.
function time(value) {
  check(typeof value === "string");
  const parts = /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?Z$/.exec(value);
  check(parts);
  const ms = Date.parse(parts[1] + "Z");
  check(ms > 0 && new Date(ms).toISOString().slice(0, 19) === parts[1]);
  return BigInt(ms) * 1000000n + BigInt((parts[2] ?? "").padEnd(9, "0"));
}

function builder(observed) {
  const receipt = load("receipt");
  const { data: withdrawal } = load("withdrawal");
  check(receipt.data.observedTargetSha256 === hashes.observed);
  check(evaluateQualificationReceipt(receipt.bytes, { ...observed, target: "builder" }).verdict === "PASS");
  check(withdrawal.qualificationReceiptSha256 === hashes.receipt);
  check(time(withdrawal.timestamp) > time(receipt.data.timestamp));
  check(withdrawal.gatewayId === observed.gatewayId && withdrawal.openclawConfig && !("config" in withdrawal));
  check(evaluateWithdrawalObservation(withdrawal, { gatewayId: observed.gatewayId }).verdict === "PASS");
  return {};
}

function sharedEmpty(observed) {
  const { data: { placement: p, removedAt } } = load("inspection");
  const { data: report } = load("report");
  check(p.phase === "verified" && text(observed.receiptId) && observed.receiptId === p.receipt.id);
  for (const field of ["workerId", "realm", "workspaceName", "workspaceId", "placementId"]) {
    check(text(p[field]) && p[field] === observed[field] && p[field] === p.receipt[field]);
  }
  check(p.gatewayId === observed.gatewayId);
  for (const field of ["epoch", "removalGeneration"]) {
    const get = row => field === "removalGeneration" && !(field in row) ? 0 : row[field];
    check(integer(get(p)) && get(p) === get(observed) && get(p) === get(p.receipt));
  }
  check(p.epoch > 0);
  for (const field of ["complete", "adminScope", "quiesced", "absent"]) check(p.receipt[field] === true);
  const start = time(p.confirmedAt), fence = time(p.fencedAt), end = time(removedAt);
  check(start < fence && fence <= end && end <= time(p.receipt.verifiedAt));
  for (const field of ["tenantId", "builderId"]) check(text(p[field]) && p[field] === observed[field] && p[field] === report[field]);
  check(report.environment === "test" && integer(report.fromMs) && integer(report.toMs));
  check(BigInt(report.fromMs) * 1000000n <= start && BigInt(report.toMs) * 1000000n >= end);
  check(report.toMs - report.fromMs <= 31 * 86400000);
  const allocated = end / 1000000n - start / 1000000n;
  check(report.allocatedMs === Number(allocated) && report.allocatedMs > 0);
  for (const field of ["pending", "builderMs", "sessionMs", "runningMs"]) check(report[field] === 0);
  check(report.sessions === null || (Array.isArray(report.sessions) && report.sessions.length === 0));
  return { allocatedMs: report.allocatedMs };
}

try {
  check(extra.length === 0 && dir && ["builder", "shared-empty"].includes(kind));
  const { data: observed } = load("observed");
  check(observed.environment === "test" && text(observed.gatewayId));
  for (const field of ["cloudSha", "productSha"]) check(typeof observed[field] === "string" && /^[a-f0-9]{40}$/.test(observed[field]));
  const result = kind === "builder" ? builder(observed) : sharedEmpty(observed);
  recheckInputs();
  console.log(JSON.stringify({ kind, reviewRequired: true, hashes, ...result }));
} catch {
  // Never print source JSON, validation errors containing its values or private paths.
  console.error("Evidence missing or inconsistent. Check the original files against docs/openshell-evidence.md.");
  process.exitCode = 1;
} finally {
  for (const { fd } of inputs) closeSync(fd);
}
