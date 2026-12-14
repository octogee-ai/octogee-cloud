import { cpSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import { checkPinnedSchedulerMessages, supervisorSchedulerMessages } from "../ci/pinned-scheduler-messages.mjs";

const root = join(import.meta.dirname, "../..");
const OBSERVERS = ["gateway-supervisor/lib/gateway-schedule-observer.ts", "gateway-supervisor/go/internal/provisioner/schedule_observer.go"];
const scope = "src/cron/migration-scope.ts";
const kernel = "src/cron/store/migration.kernel.ts";
const pinned = {
  [scope]: '    throw new Error("Cron migration requires an exact nonempty agentIds scope");\n',
  [kernel]: '      throw new Error(`Cron migration already ${row.status}`);\n    const next = phase === "retire" ? "retired" : "aborted";\n',
};
let directory = "";

function fixture(files: Record<string, string>): string {
  directory = mkdtempSync(join(tmpdir(), "scheduler-messages-"));
  for (const [path, text] of Object.entries(files)) {
    mkdirSync(dirname(join(directory, path)), { recursive: true });
    writeFileSync(join(directory, path), text);
  }
  return directory;
}

afterEach(() => {
  if (directory) rmSync(directory, { recursive: true, force: true });
  directory = "";
});

describe("pinned scheduler messages", () => {
  it("reads the same messages from both schedule observers", () => {
    expect(supervisorSchedulerMessages(root)).toEqual({
      MISSING: "Cron migration requires an exact nonempty agentIds scope",
      ABORTED: "Cron migration already aborted",
    });
  });

  it("refuses observers whose messages differ", () => {
    const copy = fixture({});
    for (const path of OBSERVERS) cpSync(join(root, path), join(copy, path), { recursive: true });
    const go = join(copy, OBSERVERS[1]);
    writeFileSync(go, readFileSync(go, "utf8").replace("Cron migration already aborted", "Cron migration was aborted"));
    expect(() => supervisorSchedulerMessages(copy)).toThrow(/differ or are missing/u);
  });

  it("passes a pinned scheduler that still produces both messages", () => {
    expect(() => checkPinnedSchedulerMessages(root, fixture(pinned))).not.toThrow();
  });

  it.each([
    [scope, "Cron migration requires an exact nonempty agentIds scope", "Cron migration requires agentIds"],
    [kernel, "Cron migration already ${row.status}", "Cron migration is ${row.status}"],
    [kernel, '"aborted"', '"cancelled"'],
  ])("fails when the pinned %s rewords %s", (path, from, to) => {
    const checkout = fixture({ ...pinned, [path]: pinned[path as keyof typeof pinned].replace(from, to) });
    expect(() => checkPinnedSchedulerMessages(root, checkout)).toThrow(/no longer produces the messages/u);
  });
});
