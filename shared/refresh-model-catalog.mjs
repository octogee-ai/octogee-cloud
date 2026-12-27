#!/usr/bin/env node
import { pathToFileURL } from "node:url";
import { refreshModelCatalog } from "./dist/server/model-catalog-sync.js";

function parseCliArgs(argv) {
  let inputFile;
  let syncOnly = false;
  let json = false;
  let today;
  let openclawCheckout;
  for (const arg of argv) {
    if (arg === "--sync-only") {
      syncOnly = true;
    } else if (arg === "--json") {
      json = true;
    } else if (arg.startsWith("--today=")) {
      today = arg.slice("--today=".length);
    } else if (arg.startsWith("--openclaw-checkout=")) {
      openclawCheckout = arg.slice("--openclaw-checkout=".length);
    } else if (!arg.startsWith("--") && !inputFile) {
      inputFile = arg;
    }
  }
  return { inputFile, syncOnly, json, today, openclawCheckout };
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const { json, ...options } = parseCliArgs(process.argv.slice(2));
  const result = await refreshModelCatalog(options);
  if (json) {
    process.stdout.write(`${JSON.stringify(result)}\n`);
  } else {
    console.log(
      `Updated ${result.openrouterCount} tool-capable OpenRouter models (${result.updatedAt}) in ${result.written.join(", ")}`,
    );
    if (result.untrackedDirectModels.length > 0) {
      console.log("Bundled OpenClaw direct models not yet in shared/types/model-catalog-direct.ts:");
      for (const model of result.untrackedDirectModels) {
        console.log(`  - ${model.provider}/${model.id} (${model.name})`);
      }
    }
  }
}
