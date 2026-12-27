import { readFileSync } from "node:fs";
import { join } from "node:path";

const SUPERVISOR_OBSERVER_PATH = "gateway-supervisor/go/internal/provisioner/schedule_observer.go";
const SUPERVISOR_MESSAGE_PATTERN = /scheduler(Missing|Aborted)OperationMessage = "([^"]+)"/gu;

const PRODUCERS = {
  MISSING: (message) => [["src/cron/migration-scope.ts", `throw new Error("${message}")`]],
  ABORTED: (message) => [
    ["src/cron/store/migration.kernel.ts", `throw new Error(\`${message.replace(/ \w+$/u, " ${row.status}")}\`)`],
    ["src/cron/store/migration.kernel.ts", `: "${message.split(" ").at(-1)}"`],
  ],
};

export function supervisorSchedulerMessages(root) {
  const go = Object.fromEntries(
    [...readFileSync(join(root, SUPERVISOR_OBSERVER_PATH), "utf8").matchAll(SUPERVISOR_MESSAGE_PATTERN)]
      .map(([, kind, text]) => [kind.toUpperCase(), text]),
  );
  if (Object.keys(PRODUCERS).some((kind) => !go[kind])) {
    throw new Error(`Supervisor scheduler messages are missing: ${JSON.stringify({ go })}`);
  }
  return go;
}

export function checkPinnedSchedulerMessages(root, checkout) {
  const messages = supervisorSchedulerMessages(root);
  const missing = Object.entries(PRODUCERS).flatMap(([kind, producers]) => producers(messages[kind])
    .filter(([path, text]) => !readFileSync(join(checkout, path), "utf8").includes(text))
    .map(([path, text]) => `${path}: ${text}`));
  if (missing.length) throw new Error(`The pinned OpenClaw scheduler no longer produces the messages the schedule observer reads:\n${missing.join("\n")}`);
}
