import { readFileSync } from "node:fs";
import { join } from "node:path";

const SUPERVISOR_SOURCES = [
  ["gateway-supervisor/lib/gateway-schedule-observer.ts", /export const SCHEDULER_(MISSING|ABORTED)_OPERATION_MESSAGE = "([^"]+)";/gu],
  ["gateway-supervisor/go/internal/provisioner/schedule_observer.go", /scheduler(Missing|Aborted)OperationMessage = "([^"]+)"/gu],
];

const PRODUCERS = {
  MISSING: (message) => [["src/cron/migration-scope.ts", `throw new Error("${message}")`]],
  ABORTED: (message) => [
    ["src/cron/store/migration.kernel.ts", `throw new Error(\`${message.replace(/ \w+$/u, " ${row.status}")}\`)`],
    ["src/cron/store/migration.kernel.ts", `: "${message.split(" ").at(-1)}"`],
  ],
};

export function supervisorSchedulerMessages(root) {
  const found = SUPERVISOR_SOURCES.map(([path, pattern]) => Object.fromEntries(
    [...readFileSync(join(root, path), "utf8").matchAll(pattern)].map(([, kind, text]) => [kind.toUpperCase(), text]),
  ));
  const [ts, go] = found;
  if (Object.keys(PRODUCERS).some((kind) => !ts[kind] || ts[kind] !== go[kind])) {
    throw new Error(`Supervisor scheduler messages differ or are missing: ${JSON.stringify({ ts, go })}`);
  }
  return ts;
}

export function checkPinnedSchedulerMessages(root, checkout) {
  const messages = supervisorSchedulerMessages(root);
  const missing = Object.entries(PRODUCERS).flatMap(([kind, producers]) => producers(messages[kind])
    .filter(([path, text]) => !readFileSync(join(checkout, path), "utf8").includes(text))
    .map(([path, text]) => `${path}: ${text}`));
  if (missing.length) throw new Error(`The pinned OpenClaw scheduler no longer produces the messages the schedule observer reads:\n${missing.join("\n")}`);
}
