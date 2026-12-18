import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const repoRoot = path.resolve(__dirname, "../..");

function readRepoFile(relativePath: string): string {
  return readFileSync(path.join(repoRoot, relativePath), "utf8");
}

describe("model credential snapshot projection", () => {
  it("keeps fleet broker snapshots on the shared user snapshot projection helper", () => {
    const fleetBroker = readRepoFile("platform-api/go/internal/fleetbroker/user_snapshots.go");

    const brokerSnapshot = readRepoFile("core/go/usersnapshot/snapshot.go");
    expect(fleetBroker).toContain('"github.com/octogee-ai/octogee-cloud/core/go/usersnapshot"');
    expect(fleetBroker).toContain("batch.BuildMany(");
    expect(brokerSnapshot).toContain("db.SnapshotModels(");
    expect(fleetBroker).not.toContain("func snapshotCredentialProjection");
    expect(fleetBroker).not.toContain("func byotSystemConfigFromCredentialRecord");
  });
});
