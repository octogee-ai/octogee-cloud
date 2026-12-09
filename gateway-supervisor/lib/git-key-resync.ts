import { createHash } from "node:crypto";

import type { UserLifecycleAdapter } from "@octogee/core/user-lifecycle";

import { pendingCloneOnlyStale } from "./pending-clone-fingerprint.js";
import type { PreStopMarker } from "./prestop-marker.js";

export const GIT_KEY_RESYNC_INTERVAL_MS = 10 * 60_000;

export type GitKeyResyncPass = () => Promise<"ran" | "skipped">;

export interface GitKeyResyncDeps {
  adapter: Pick<UserLifecycleAdapter, "readLocalUserPubKey" | "giveUpUserGitKey" | "gitHost" | "log">;
  mountedUsers: () => readonly string[];
  settled: (slug: string) => boolean;
  podStopping: () => boolean;
  log: (message: string, fields?: { status: "failed" }) => void;
}

export interface GitKeyResyncUserState {
  ensureAllowed: boolean;
  desiredFingerprint: string | undefined;
  appliedFingerprint: string | undefined;
}

export function settledForGitKeyResync(state: GitKeyResyncUserState): boolean {
  const { desiredFingerprint: desired, appliedFingerprint: applied } = state;
  return state.ensureAllowed &&
    desired !== undefined &&
    (desired === applied || pendingCloneOnlyStale(applied, desired));
}

export interface GitKeyResyncRoster {
  ensureAllowed: ReadonlyMap<string, boolean>;
  desiredFingerprints: ReadonlyMap<string, string>;
  appliedFingerprints: ReadonlyMap<string, string>;
}

export function settledInRoster(roster: GitKeyResyncRoster): (slug: string) => boolean {
  return (slug) => settledForGitKeyResync({
    ensureAllowed: roster.ensureAllowed.get(slug) === true,
    desiredFingerprint: roster.desiredFingerprints.get(slug),
    appliedFingerprint: roster.appliedFingerprints.get(slug),
  });
}

export function gitKeyResyncJitterMs(podId: string, intervalMs: number): number {
  return createHash("sha256").update(podId).digest().readUInt32BE(0) % intervalMs;
}

export function createGitKeyResync(_deps: GitKeyResyncDeps): GitKeyResyncPass {
  return async () => "skipped";
}

export function startGitKeyResync(
  _pass: GitKeyResyncPass,
  _schedule: { intervalMs: number; jitterMs: number },
  _log: GitKeyResyncDeps["log"],
): () => void {
  return () => undefined;
}

export interface PodGitKeyResync {
  adapter: GitKeyResyncDeps["adapter"];
  mountedUsers: () => readonly string[];
  roster: GitKeyResyncRoster;
  marker: PreStopMarker;
  intervalMs?: number;
}

export function startGitKeyResyncForPod(_input: PodGitKeyResync): () => void {
  return () => undefined;
}
