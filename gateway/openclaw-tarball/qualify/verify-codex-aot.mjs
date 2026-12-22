import { readFileSync } from "node:fs";

const manifest = JSON.parse(readFileSync(process.argv[2], "utf8"));
const contract = manifest.plugins?.contract;
const embedded = (entry, source) =>
  entry?.source === source && entry.entry === `/$bunfs/root/runtime/${source}`;

if (manifest.mode !== "aot" || !contract?.plugins?.codex?.runtime?.some(
  entry => embedded(entry, "dist/extensions/codex/index.js"),
)) {
  throw new Error("Missing embedded Codex runtime");
}
if (!embedded(contract.sdk?.["openclaw/plugin-sdk/native-hook-relay-runtime"], "dist/plugin-sdk/native-hook-relay-runtime.js")) {
  throw new Error("Missing embedded native-hook relay");
}

const { inspectionScope, plugin } = JSON.parse(readFileSync(0, "utf8"));
if (inspectionScope !== "cli" || plugin?.id !== "codex" || plugin.origin !== "bundled" ||
    plugin.status !== "loaded" || plugin.imported !== true) {
  throw new Error(`Expected loaded bundled Codex, got ${plugin?.origin}/${plugin?.status} imported=${plugin?.imported}`);
}
console.log("Bun AOT: bundled Codex imported and embedded native-hook relay contract verified");
