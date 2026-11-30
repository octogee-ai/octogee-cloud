import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";
import { parseAllDocuments } from "yaml";

const [chartDirectory, environmentNamespaces] = process.argv.slice(2);
if (!chartDirectory || !environmentNamespaces) {
  throw new Error("Usage: monitoring-rules.mjs CHART_DIRECTORY ENVIRONMENT_NAMESPACES < deployed-clusterrules.json");
}

function ruleFiles(directory) {
  return readdirSync(directory, { withFileTypes: true }).flatMap((entry) => {
    const path = join(directory, entry.name);
    if (entry.isDirectory()) return entry.name === "templates" ? [] : ruleFiles(path);
    return entry.name === "gmp-rules.yaml" ? [path] : [];
  });
}

function canonical(value) {
  if (Array.isArray(value)) return value.map(canonical);
  if (value === null || typeof value !== "object") return value;
  return Object.fromEntries(Object.keys(value).sort().map((key) => [key, canonical(value[key])]));
}

function rulesByName(clusterRules) {
  const rules = new Map();
  for (const group of clusterRules.spec?.groups ?? []) {
    for (const rule of group.rules ?? []) {
      rules.set(`${group.name}/${rule.alert ?? rule.record}`, JSON.stringify(canonical(rule)));
    }
  }
  return rules;
}

function ruleName(key) {
  return key.slice(key.indexOf("/") + 1);
}

const checkedIn = ruleFiles(chartDirectory).sort().flatMap((file) => {
  const rendered = readFileSync(file, "utf8").replaceAll("__ENVIRONMENT_NAMESPACES__", environmentNamespaces);
  return parseAllDocuments(rendered).map((document) => {
    if (document.errors.length > 0) throw new Error(`Could not parse ${file}: ${document.errors[0].message}`);
    return document.toJS();
  }).filter((resource) => resource?.kind === "ClusterRules");
});

const onCluster = new Map(JSON.parse(readFileSync(0, "utf8")).items.map((item) => [item.metadata.name, item]));
const drift = [];
for (const resource of checkedIn) {
  const name = resource.metadata.name;
  const live = onCluster.get(name);
  if (live === undefined) {
    drift.push(`clusterrules/${name} is not deployed`);
    continue;
  }
  const wanted = rulesByName(resource);
  const actual = rulesByName(live);
  for (const [key, rule] of wanted) {
    if (!actual.has(key)) drift.push(`clusterrules/${name}: ${ruleName(key)} is not deployed`);
    else if (actual.get(key) !== rule) drift.push(`clusterrules/${name}: ${ruleName(key)} differs from the checkout`);
  }
  for (const key of actual.keys()) {
    if (!wanted.has(key)) drift.push(`clusterrules/${name}: ${ruleName(key)} is deployed but not in the checkout`);
  }
}

if (drift.length > 0) {
  const lines = drift.map((line) => "  " + line + "\n").join("");
  process.stderr.write(`Deployed alert rules differ from charts/monitoring; apply them with scripts/setup-monitoring.sh:\n${lines}`);
  process.exit(1);
}
