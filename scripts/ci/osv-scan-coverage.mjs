import { existsSync, readFileSync, realpathSync } from "node:fs";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";

const MINIMUM_SHARE = 0.9;

function pnpmPackageCount(source) {
  const packages = new Set();
  let section = "";
  for (const line of source.split("\n")) {
    if (/^\S/.test(line)) section = line.trimEnd();
    else if (section === "packages:" && /^ {2}\S.*:$/.test(line)) packages.add(line.trim());
  }
  return packages.size;
}

function npmPackageCount(source) {
  const installed = Object.entries(JSON.parse(source).packages ?? {})
    .filter(([path, entry]) => path.includes("node_modules/") && !entry.link);
  return new Set(installed.map(([path, entry]) => `${entry.name ?? path.split("node_modules/").pop()}@${entry.version}`)).size;
}

export function lockfilePackageCount(file, source) {
  return file.endsWith(".json") ? npmPackageCount(source) : pnpmPackageCount(source);
}

const canonical = file => existsSync(file) ? realpathSync(file) : resolve(file);

export function scanCoverage(report, lockfiles, read = file => readFileSync(file, "utf8")) {
  const scanned = new Map((report.results ?? []).map(result => [
    canonical(result.source.path),
    new Set((result.packages ?? []).map(entry => `${entry.package.name}@${entry.package.version}`)).size,
  ]));
  const failures = [];
  let packages = 0;
  for (const file of lockfiles) {
    const expected = lockfilePackageCount(file, read(file));
    const found = scanned.get(canonical(file));
    if (found === undefined) failures.push(`${file}: the scanner did not report reading it (${expected} packages)`);
    else if (found < expected * MINIMUM_SHARE) failures.push(`${file}: the scanner read ${found} of ${expected} packages`);
    else packages += found;
  }
  return { failures, packages };
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const [report, ...lockfiles] = process.argv.slice(2);
  const { failures, packages } = scanCoverage(JSON.parse(readFileSync(report, "utf8")), lockfiles);
  if (failures.length > 0) {
    console.error(`The dependency scan is incomplete, so its result cannot be trusted:\n${failures.join("\n")}`);
    process.exit(3);
  }
  console.log(`Scanned ${lockfiles.length} lockfiles and ${packages} packages.`);
}
