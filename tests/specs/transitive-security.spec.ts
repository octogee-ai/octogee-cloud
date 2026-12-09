import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const repoRoot = path.resolve(import.meta.dirname, "../..");

function packageVersions(packages: Record<string, { version?: string }>, packageName: string): string[] {
  const suffix = `node_modules/${packageName}`;
  const entries = Object.entries(packages).filter(([key]) => key === suffix || key.endsWith(`/${suffix}`));
  if (entries.length === 0) throw new Error(`Lockfile does not resolve ${packageName}`);
  return entries.map(([key, entry]) => {
    if (!entry.version) throw new Error(`${key} has no version`);
    return entry.version;
  });
}

function pnpmLockVersions(lockfile: string, packageName: string): string[] {
  const source = readFileSync(path.join(repoRoot, lockfile), "utf8");
  const pattern = new RegExp(`^\\s{2}['"]?${packageName.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}@([0-9]+\\.[0-9]+\\.[0-9]+)`, "gm");
  const versions = [...new Set([...source.matchAll(pattern)].map((match) => match[1]!))];
  if (versions.length === 0) throw new Error(`Lockfile ${lockfile} does not resolve ${packageName}`);
  return versions;
}

function isAtLeast(version: string, minimum: [number, number, number]): boolean {
  const current = version.split(".").map(Number);
  return current[0] > minimum[0]
    || (current[0] === minimum[0] && current[1] > minimum[1])
    || (current[0] === minimum[0] && current[1] === minimum[1] && current[2] >= minimum[2]);
}

describe("transitive dependency security floors", () => {
  it("checks every installation and rejects missing versions", () => {
    const packages = {
      "node_modules/@hono/node-server": { version: "2.1.6" },
      "node_modules/sdk/node_modules/@hono/node-server": { version: "2.1.3" },
    };
    expect(packageVersions(packages, "@hono/node-server").every((version) => isAtLeast(version, [2, 1, 6]))).toBe(false);
    expect(() => packageVersions({}, "@hono/node-server")).toThrow();
    expect(() => packageVersions({ "node_modules/@hono/node-server": {} }, "@hono/node-server")).toThrow();
  });

  it("keeps XML parsing in pnpm-lock.yaml above advisory ranges", () => {
    expect(pnpmLockVersions("pnpm-lock.yaml", "fast-xml-parser").every((version) => isAtLeast(version, [5, 10, 1]))).toBe(true);
  });
});
