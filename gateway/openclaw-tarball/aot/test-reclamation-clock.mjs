// Run with node --import tsx from a trusted OpenClaw checkout with 0006 applied.
import assert from "node:assert/strict";
import { resolve } from "node:path";
import test from "node:test";

const {
  createSqliteReclamationCommitGate,
  SqliteReclamationCommitNotPendingError,
  waitForSqliteReclamationCommit,
  withSqliteReclamationAuthorization,
} = await import(resolve("src/config/sessions/session-accessor.sqlite-reclamation-commit.ts"));

test("withdraw a posted reclamation request if the pre-wait clock read fails", async t => {
  const gate = createSqliteReclamationCommitGate();
  const failure = new Error("clock unavailable");
  await withSqliteReclamationAuthorization(gate, "proof.sqlite", () => {}, async authorize => {
    const post = () => {
      t.mock.method(process.hrtime, "bigint", () => {
        throw failure;
      }, { times: 1 });
    };
    const wait = t.mock.method(Atomics, "wait", () => "timed-out");
    assert.throws(() => waitForSqliteReclamationCommit(gate, post), error => error === failure);
    assert.equal(wait.mock.callCount(), 0);
    assert.throws(authorize, SqliteReclamationCommitNotPendingError);
  });
});
