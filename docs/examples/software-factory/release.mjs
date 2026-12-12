import { execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";

const { GITHUB_REF, GITHUB_EVENT_NAME, GITHUB_SHA: sha, RELEASE_IMAGE: image } = process.env;
const run = randomUUID();
const share = 5;
const pinned = value => typeof value === "string" && /^[a-z0-9.:-]+\/[a-z0-9._/-]+@sha256:[a-f0-9]{64}$/.test(value);

function call(action, ...args) {
  console.log(run, action);
  return execFileSync("./ci/release-adapter", [action, run, sha, image, ...args], {
    encoding: "utf8", stdio: ["ignore", "pipe", "inherit"],
    timeout: action === "observe" ? 600_000 : 180_000, killSignal: "SIGKILL",
  }).trim();
}

function verifyReceipt(action, raw) {
  const result = JSON.parse(raw);
  if (result.run !== run || result.image !== image) throw new Error("Wrong release for " + action);
  return result;
}

function receipt(action, ...args) {
  return verifyReceipt(action, call(action, ...args));
}

function requireCurrent() {
  if (call("tip") !== sha) throw new Error("Superseded by a different main commit");
}

function verifyStaging() {
  receipt("stage");
  const check = receipt("accept");
  if (check.correctedBeforeLock !== true || check.rejectedAfterLock !== true ||
      check.unchangedAfterLock !== true) throw new Error("Address correction checks failed");
}

function verifyCanary() {
  const deployment = receipt("canary", String(share));
  if (deployment.percent !== share) throw new Error("Unexpected canary traffic share");
  const sample = receipt("observe");
  const { seconds, eligible, corrected, changesAfterLock } = sample;
  if (sample.cohort !== "canary" || ![seconds, eligible, corrected].every(Number.isSafeInteger)
      || seconds < 300 || seconds > 600 || eligible < 100 || corrected > eligible
      || corrected / eligible < 0.99 || changesAfterLock !== 0) {
    throw new Error("Missing or unhealthy canary evidence");
  }
}

function release() {
  if (GITHUB_EVENT_NAME !== "push" || GITHUB_REF !== "refs/heads/main" ||
      !/^[a-f0-9]{40}$/.test(sha) || !pinned(image)) {
    throw new Error("Expected a main push, commit SHA and immutable image");
  }

  // A rejected acquisition must never roll back or unlock someone else's run.
  const reservation = call("acquire");
  let previous;
  try {
    previous = verifyReceipt("acquire", reservation).previous;
    if (!pinned(previous)) throw new Error("Cannot verify the previous production image");
    requireCurrent();
    verifyStaging();
    requireCurrent();
  } catch (failure) {
    call("unlock");
    throw failure;
  }

  // Even a lost canary response can mean real traffic has already shifted.
  try {
    verifyCanary();
    requireCurrent();
    receipt("promote");
  } catch (failure) {
    try {
      const { restored } = receipt("rollback");
      if (restored !== previous) throw new Error("Previous production image was not restored");
    } catch (rollbackFailure) {
      throw new AggregateError([failure, rollbackFailure], "Rollback unconfirmed. Block releases and page the operator.");
    }
    call("unlock");
    throw failure;
  }
  call("unlock");
}

release();
