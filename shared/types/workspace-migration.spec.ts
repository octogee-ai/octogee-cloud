import { describe, expect, it } from "vitest";
import {
  WORKSPACE_MOVING_MESSAGE,
  readWorkspaceMigrationMarker,
  workspaceMigrationMessage,
} from "./workspace-migration";

describe("readWorkspaceMigrationMarker", () => {
  it.each([
    [{ state: "moving", startedAt: 5 }, { state: "moving", startedAt: 5 }],
    [{ state: "preparing", phase: "waiting", startedAt: 5 }, { state: "preparing", phase: "waiting", startedAt: 5 }],
    [
      { state: "moving", phase: "transferring", activity: "checkpointing", operationId: "op-1", startedAt: 5, extra: true },
      { state: "moving", phase: "transferring", activity: "checkpointing", operationId: "op-1", startedAt: 5 },
    ],
    [
      { state: "moving", phase: "transferring", activity: "activating", startedAt: 5 },
      { state: "moving", phase: "transferring", activity: "activating", startedAt: 5 },
    ],
    [{ state: "moving", phase: "transferring", activity: "sleeping", startedAt: 5 }, { state: "moving", phase: "transferring", startedAt: 5 }],
    [{ state: "moving", phase: "connecting", activity: "activating", startedAt: 5 }, { state: "moving", phase: "connecting", startedAt: 5 }],
    [{ state: "preparing", phase: "transferring", activity: "activating", startedAt: 5 }, { state: "preparing", phase: "transferring", startedAt: 5 }],
    [{ state: "moving", operationId: 7, startedAt: 5 }, { state: "moving", startedAt: 5 }],
  ])("reads the stored marker %j", (migration, marker) => {
    expect(readWorkspaceMigrationMarker({ migration })).toEqual(marker);
  });

  it.each([
    null, "openclaw", {}, { migration: null }, { migration: "moving" },
    { migration: { state: "done", startedAt: 5 } },
    { migration: { state: "moving" } },
    { migration: { state: "moving", startedAt: "5" } },
    { migration: { state: "moving", startedAt: NaN } },
    { migration: { state: "moving", phase: "sleeping", startedAt: 5 } },
  ])("finds no migration in %j", (openclaw) => {
    expect(readWorkspaceMigrationMarker(openclaw)).toBeNull();
  });
});

describe("workspaceMigrationMessage", () => {
  it("says what the move is doing, or only that there is one", () => {
    expect(workspaceMigrationMessage("checkpointing")).toBe("Saving your computer state");
    expect(workspaceMigrationMessage(null)).toBe(WORKSPACE_MOVING_MESSAGE);
    expect(workspaceMigrationMessage()).toBe(WORKSPACE_MOVING_MESSAGE);
  });
});
