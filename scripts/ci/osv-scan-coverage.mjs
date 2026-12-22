import { existsSync, readFileSync, realpathSync } from "node:fs";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";

const MINIMUM_SHARE = 0.9;

function pnpmPackages(source) {
  const packages = new Set();
  let section = "";
  for (const line of source.split(/\r?\n/)) {
    if (/^\S/.test(line)) section = line.trimEnd();
    else if (section === "packages:" && /^ {2}\S.*:$/.test(line)) packages.add(line.trim().slice(0, -1).replace(/^(['"])(.*)\1$/, "$2"));
  }
  return packages;
}

function npmPackages(source) {
  const lock = JSON.parse(source);
  if (!lock.packages) throw new Error(`lockfileVersion ${lock.lockfileVersion} has no packages map, so its packages cannot be counted`);
  const installed = Object.entries(lock.packages).filter(([path, entry]) => path.includes("node_modules/") && !entry.link);
  return new Set(installed.map(([path, entry]) => `${entry.name ?? path.split("node_modules/").pop()}@${entry.version}`));
}

export function lockfilePackages(file, source) {
  return file.endsWith(".json") ? npmPackages(source) : pnpmPackages(source);
}

const canonical = file => existsSync(file) ? realpathSync(file) : resolve(file);

export function scanCoverage(report, lockfiles, read = file => readFileSync(file, "utf8")) {
  const scanned = new Map((report.results ?? []).map(result => [
    canonical(result.source.path),
    new Set((result.packages ?? []).map(entry => `${entry.package.name}@${entry.package.version}`)),
  ]));
  const failures = [];
  let packages = 0;
  for (const file of lockfiles) {
    const expected = lockfilePackages(file, read(file));
    const reported = scanned.get(canonical(file));
    const found = reported ? [...expected].filter(identity => reported.has(identity)).length : 0;
    if (!reported) failures.push(`${file}: the scanner did not report reading it (${expected.size} packages)`);
    else if (found < expected.size * MINIMUM_SHARE) failures.push(`${file}: the scanner read ${found} of ${expected.size} packages`);
    else packages += found;
  }
  return { failures, packages };
}

if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) {
  const [report, ...lockfiles] = process.argv.slice(2);
  const { failures, packages } = scanCoverage(JSON.parse(readFileSync(report, "utf8")), lockfiles);
  if (failures.length > 0) {
    console.error(`The dependency scan is incomplete, so its result cannot be trusted:\n${failures.join("\n")}`);
    process.exit(3);
  }
  console.log(`Scanned ${lockfiles.length} lockfiles and ${packages} packages.`);
}
