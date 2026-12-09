import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { afterAll, afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const TEST_ROOT = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-git-key-resync-"));
const KEYS_DIR = path.join(TEST_ROOT, "keys");
afterAll(() => fs.rmSync(TEST_ROOT, { recursive: true, force: true }));

vi.mock("../lib/internal-fetch.js", () => ({ internalFetch: vi.fn() }));

const logged = vi.hoisted(() => ({ lines: [] as string[], failures: [] as string[] }));

vi.mock("../lib/config.js", () => ({
  log: (line: string, fields?: { status?: string }) => {
    logged.lines.push(line);
    if (fields?.status === "failed") logged.failures.push(line);
  },
  dlog: () => {},
  GIT_API_URL: "https://gitea.test/api/v1",
  GIT_SSH_HOST: "gitea.test",
  OPENCLAW_DIR: TEST_ROOT,
  CUSTOMERS_DIR: path.join(TEST_ROOT, "customers"),
  CUSTOMER_KEYS_DIR: KEYS_DIR,
  AGENTS_DIR: path.join(TEST_ROOT, "agents"),
}));

const { log } = await import("../lib/config.js");
const { readLocalUserPubKey } = await import("../lib/git.js");
const { brokeredGitHost } = await import("../lib/gitea-admin-broker-client.js");
const { internalFetch } = await import("../lib/internal-fetch.js");
const {
  createGitKeyResync,
  GIT_KEY_RESYNC_INTERVAL_MS,
  gitKeyResyncJitterMs,
  settledForGitKeyResync,
  startGitKeyResync,
  startGitKeyResyncForPod,
} = await import("../lib/git-key-resync.js");

const { pendingCloneAppliedFingerprint } = await import("../lib/pending-clone-fingerprint.js");
const { clearLeftoverPreStopMarker, markPreStopStarted, podPreStopMarker, preStopStarted } = await import("../lib/prestop-marker.js");

beforeEach(() => {
  vi.mocked(internalFetch).mockReset();
});

afterEach(() => {
  fs.rmSync(KEYS_DIR, { recursive: true, force: true });
  logged.lines.length = 0;
  logged.failures.length = 0;
  vi.useRealTimers();
});

describe("retired periodic git SSH key resync (replaced by internal Git HTTP short-lived bearer auth)", () => {
  it("performs zero listKeys/registerKey HTTP calls when invoked directly", async () => {
    const listKeys = vi.fn(async () => []);
    const registerKey = vi.fn(async () => undefined);
    const pass = createGitKeyResync({
      adapter: {
        readLocalUserPubKey,
        giveUpUserGitKey: vi.fn(async () => {}),
        gitHost: { ...brokeredGitHost, listKeys, registerKey },
        log,
      },
      mountedUsers: () => ["lin", "ada"],
      settled: () => true,
      podStopping: () => false,
      log,
    });

    await expect(pass()).resolves.toBe("skipped");
    expect(listKeys).not.toHaveBeenCalled();
    expect(registerKey).not.toHaveBeenCalled();
    expect(internalFetch).not.toHaveBeenCalled();
    expect(logged.failures).toEqual([]);
  });

  it("arms zero background timers in startGitKeyResync and startGitKeyResyncForPod", async () => {
    vi.useFakeTimers();
    const pass = vi.fn(async () => "ran" as const);
    const stopDirect = startGitKeyResync(pass, { intervalMs: GIT_KEY_RESYNC_INTERVAL_MS, jitterMs: 0 }, log);
    const stopPod = startGitKeyResyncForPod({
      adapter: {
        readLocalUserPubKey,
        giveUpUserGitKey: vi.fn(async () => {}),
        gitHost: brokeredGitHost,
        log,
      },
      mountedUsers: () => ["ada"],
      roster: {
        ensureAllowed: new Map([["ada", true]]),
        desiredFingerprints: new Map([["ada", "fp-1"]]),
        appliedFingerprints: new Map([["ada", "fp-1"]]),
      },
      marker: { file: path.join(TEST_ROOT, "prestop-of-this-pod"), podId: "pod-a" },
    });

    await vi.advanceTimersByTimeAsync(GIT_KEY_RESYNC_INTERVAL_MS * 3);
    expect(pass).not.toHaveBeenCalled();
    expect(internalFetch).not.toHaveBeenCalled();
    stopDirect();
    stopPod();
  });

  it("keeps prestop marker outside shared temp directory and clears leftover markers on boot", () => {
    expect(podPreStopMarker().file).toBe(path.join(TEST_ROOT, "prestop-started"));
    expect(podPreStopMarker().podId).not.toBe("");

    const marker = { file: path.join(TEST_ROOT, "prestop-left-behind"), podId: "pod-a" };
    markPreStopStarted(marker);
    clearLeftoverPreStopMarker(marker);
    expect(preStopStarted(marker)).toBe(false);
  });

  it("retains settledForGitKeyResync and deterministic gitKeyResyncJitterMs helper contracts", () => {
    const settled = { ensureAllowed: true, desiredFingerprint: "fp-1", appliedFingerprint: "fp-1" };
    expect(settledForGitKeyResync(settled)).toBe(true);
    expect(settledForGitKeyResync({ ...settled, appliedFingerprint: pendingCloneAppliedFingerprint("fp-1") })).toBe(true);
    expect(settledForGitKeyResync({ ...settled, ensureAllowed: false })).toBe(false);

    expect(GIT_KEY_RESYNC_INTERVAL_MS).toBe(10 * 60_000);
    const j1 = gitKeyResyncJitterMs("pod-1", GIT_KEY_RESYNC_INTERVAL_MS);
    const j2 = gitKeyResyncJitterMs("pod-2", GIT_KEY_RESYNC_INTERVAL_MS);
    expect(j1).toBeGreaterThanOrEqual(0);
    expect(j1).toBeLessThan(GIT_KEY_RESYNC_INTERVAL_MS);
    expect(j1).not.toBe(j2);
  });
});
