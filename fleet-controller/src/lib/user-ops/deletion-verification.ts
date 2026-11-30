import { createHash } from "node:crypto";
import type { UserDeletionJob } from "@octogee/core/platform-state";

export function deletionVerificationOwnerDigest(deletionId: string, uid: string): string {
  return createHash("sha256").update(JSON.stringify([deletionId, uid])).digest("hex");
}

export function deletionVerificationStatus(job: UserDeletionJob | null, uid: string): "pending" | "verified" | null {
  if (!job) return null;
  if (job.status !== "verified") return job.uid === uid ? "pending" : null;
  if (job.verificationOwnerDigest !== deletionVerificationOwnerDigest(job.deletionId, uid)) return null;
  return job.archiveId && job.completedAt !== undefined && job.verifiedAt !== undefined ? "verified" : null;
}
