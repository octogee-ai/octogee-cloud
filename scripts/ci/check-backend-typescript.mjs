import { execFileSync } from "node:child_process";
import { pathToFileURL } from "node:url";

// Backend code, its tests and its tools are written in Go. TypeScript belongs to the OpenClaw plugins
// and the types that clients share.
const folders = [
  "gateway/bundled-extensions/",
  "gateway/extension-sdk-types/",
  "gateway/extensions/",
  "gateway/openclaw-plugin-types/",
  "shared/types/",
];

// Single files that plugins load or that check OpenClaw from elsewhere.
const files = new Set([
  "desktop/acceptance/openclaw-browser.mts",
  "desktop/acceptance/openclaw-bundled-runtime.mts",
  "desktop/acceptance/openclaw-computer-browser.mts",
  "gateway/stamp-claude-first-run.d.mts",
  "scripts/distribution/desktop-image.d.mts",
  "scripts/distribution/testing/loopback.ts",
  "scripts/test-setup/loopback-listen.ts",
  "shared/server/internal-fetch.spec.ts",
  "shared/server/internal-fetch.ts",
  "shared/server/service-logger.spec.ts",
  "shared/server/service-logger.ts",
  "shared/server/user-claim.spec.ts",
  "shared/server/user-claim.ts",
]);

export function violations(paths) {
  return paths.filter(path => /\.[cm]?tsx?$/i.test(path) && !files.has(path) && !folders.some(folder => path.startsWith(folder)));
}

if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
  const tracked = execFileSync("/usr/bin/git", ["ls-files", "-z", "--full-name", "--", ":/"], { encoding: "utf8", maxBuffer: 32 * 1024 * 1024 });
  const found = violations(tracked.split("\0"));
  if (found.length) {
    console.error("Use Go for backend code, its tests and its tools. TypeScript found:");
    for (const path of found) console.error(JSON.stringify(path));
    process.exitCode = 1;
  }
}
