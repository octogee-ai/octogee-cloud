import { existsSync, readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";

const [chartDirectory, mode] = process.argv.slice(2);
if (!chartDirectory || (mode !== undefined && mode !== "--verify" && mode !== "--merge")) {
  throw new Error("Usage: monitoring-collection-filter.mjs CHART_DIRECTORY [--verify|--merge] (both read the live OperatorConfig on stdin)");
}

const basePath = join(chartDirectory, "gmp-collection-filter.json");
const additions = join(chartDirectory, "gmp-collection-filters");
const filter = JSON.parse(readFileSync(basePath, "utf8"));

function selectors(value, file) {
  if (!Array.isArray(value) || value.some(selector => typeof selector !== "string" || !selector.trim())) {
    throw new Error(`Expected an array of monitoring selectors in ${file}`);
  }
  return value;
}

const base = selectors(filter.collection?.filter?.matchOneOf, basePath);
const extra = existsSync(additions)
  ? readdirSync(additions, { withFileTypes: true })
    .filter(entry => entry.isFile() && entry.name.endsWith(".json"))
    .map(entry => join(additions, entry.name))
    .sort()
    .flatMap(file => selectors(JSON.parse(readFileSync(file, "utf8")), file))
  : [];
const desired = [...new Set([...base, ...extra])];
filter.collection.filter.matchOneOf = desired;

function liveSelectors(config) {
  const live = config.collection?.filter?.matchOneOf ?? [];
  return selectors(live, "gmp-public/config");
}

if (mode === "--verify") {
  const live = new Set(liveSelectors(JSON.parse(readFileSync(0, "utf8"))));
  const missing = desired.filter(selector => !live.has(selector));
  if (missing.length > 0) {
    throw new Error(`gmp-public/config collection filter is missing ${missing.join(", ")}`);
  }
} else if (mode === "--merge") {
  const live = JSON.parse(readFileSync(0, "utf8"));
  const resourceVersion = live.metadata?.resourceVersion;
  if (typeof resourceVersion !== "string" || !resourceVersion) {
    throw new Error("gmp-public/config has no resourceVersion to fence the collection filter update");
  }
  filter.collection.filter.matchOneOf = [...new Set([...desired, ...liveSelectors(live)])];
  process.stdout.write(JSON.stringify({ metadata: { resourceVersion }, ...filter }));
} else {
  process.stdout.write(JSON.stringify(filter));
}
