// Offline consistency check. The output is an index for independent review,
// never a promotion receipt, authorization, or substitute for original files.
import { closeSync, constants, fstatSync, openSync, readSync } from "node:fs";
import { join } from "node:path";
import { evaluateQualificationReceipt, evaluateWithdrawalObservation, sha256Hex } from "./qualify-openshell-canary.mjs";

const [kind, dir, ...extra] = process.argv.slice(2);
const hashes = {};
const check = ok => { if (!ok) throw new Error(); };
const text = value => typeof value === "string" && value.trim().length > 0;
const integer = n => Number.isSafeInteger(n) && n >= 0;

function load(name) {
  const fd = openSync(join(dir, name + ".json"), constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const st = fstatSync(fd);
    check(st.isFile() && st.size > 0 && st.size <= 4 * 1024 * 1024);
    const bytes = Buffer.alloc(st.size);
    check(readSync(fd, bytes) === st.size && readSync(fd, Buffer.alloc(1)) === 0);
    hashes[name] = sha256Hex(bytes);
    const data = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes));
    check(data && typeof data === "object" && !Array.isArray(data));
    return { bytes, data };
  } finally {
    closeSync(fd);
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
  const from = Number(start / 1000000n), to = Number(end / 1000000n);
  check(report.fromMs <= from && report.toMs >= to && report.toMs - report.fromMs <= 31 * 86400000);
  check(report.allocatedMs === to - from && report.allocatedMs > 0);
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
  console.log(JSON.stringify({ kind, reviewRequired: true, hashes, ...result }));
} catch {
  // Never print source JSON, validation errors containing its values or private paths.
  console.error("Evidence missing or inconsistent. Check the original files against docs/openshell-evidence.md.");
  process.exitCode = 1;
}
