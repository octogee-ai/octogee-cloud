import { execFileSync } from "node:child_process";
import { pathToFileURL } from "node:url";

// Default-deny new backend paths, including services that don't exist yet.
// Existing paths outside fully migrated areas can be edited until their port lands.
const exempt = [
  "gateway/extensions/",
  "gateway/bundled-extensions/",
  "gateway/extension-sdk-types/",
  "gateway/openclaw-plugin-types/",
  "desktop/acceptance/",
  "scripts/ci/"
];

export function violations(paths, previous) {
  const existing = new Set(previous);
  return paths.filter(path => /\.[cm]?tsx?$/i.test(path)
    && (path.startsWith("provisioning-service/") || !existing.has(path))
    && !exempt.some(prefix => path.startsWith(prefix)));
}

function files(...args) {
  return execFileSync("/usr/bin/git", args, { encoding: "utf8", maxBuffer: 32 * 1024 * 1024 }).split("\0");
}

if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
  const base = process.argv[2];
  if (!base) throw new Error("Expected a base commit for the backend TypeScript check");
  const oldFiles = files("ls-tree", "--full-tree", "-rz", "--name-only", base);
  const added = violations(files("ls-files", "-z", "--full-name", "--", ":/"), oldFiles);
  if (added.length) {
    console.error("Use Go for backend code and tests. New TypeScript paths:");
    for (const path of added) console.error(JSON.stringify(path));
    process.exitCode = 1;
  }
}
