import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { join, resolve } from "node:path";
import { tmpdir } from "node:os";
import { afterEach, describe, expect, it } from "vitest";

const builder = resolve(import.meta.dirname, "../lib/monitoring-collection-filter.mjs");
const roots: string[] = [];

function chart(base: string[], product: string[] = []): string {
  const root = mkdtempSync(join(tmpdir(), "octogee-collection-filter-"));
  roots.push(root);
  writeFileSync(join(root, "gmp-collection-filter.json"), JSON.stringify({ collection: { filter: { matchOneOf: base } } }));
  mkdirSync(join(root, "gmp-collection-filters"));
  writeFileSync(join(root, "gmp-collection-filters", "product.json"), JSON.stringify(product));
  return root;
}

function live(matchOneOf: string[] | undefined, resourceVersion: string | null = "7"): string {
  return JSON.stringify({
    ...(resourceVersion === null ? {} : { metadata: { resourceVersion } }),
    collection: matchOneOf === undefined ? {} : { filter: { matchOneOf } },
  });
}

function run(directory: string, mode: "--verify" | "--merge", input: string) {
  const result = spawnSync("node", [builder, directory, mode], { input, encoding: "utf8" });
  return { status: result.status, stdout: result.stdout, stderr: result.stderr };
}

afterEach(() => {
  for (const root of roots.splice(0)) rmSync(root, { recursive: true, force: true });
});

describe("monitoring collection filter", () => {
  it("merges this checkout's selectors ahead of the ones another target already applied, fenced on the read version", () => {
    const result = run(chart(["{job=\"a\"}"], ["{job=\"b\"}"]), "--merge", live(["{job=\"other\"}", "{job=\"a\"}"]));

    expect(result.status, result.stderr).toBe(0);
    expect(JSON.parse(result.stdout)).toEqual({
      metadata: { resourceVersion: "7" },
      collection: { filter: { matchOneOf: ["{job=\"a\"}", "{job=\"b\"}", "{job=\"other\"}"] } },
    });
  });

  it("merges into a cluster that has no collection filter yet", () => {
    const result = run(chart(["{job=\"a\"}"]), "--merge", live(undefined));

    expect(result.status, result.stderr).toBe(0);
    expect(JSON.parse(result.stdout).collection.filter.matchOneOf).toEqual(["{job=\"a\"}"]);
  });

  it("refuses to merge without a resourceVersion to fence the write", () => {
    const result = run(chart(["{job=\"a\"}"]), "--merge", live([], null));

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("no resourceVersion");
  });

  it("verifies a live filter that also carries another target's selectors", () => {
    const result = run(chart(["{job=\"a\"}"], ["{job=\"b\"}"]), "--verify", live(["{job=\"other\"}", "{job=\"b\"}", "{job=\"a\"}"]));

    expect(result.status, result.stderr).toBe(0);
  });

  it("fails verification and names each selector this checkout needs that the live filter lacks", () => {
    const result = run(chart(["{job=\"a\"}"], ["{job=\"b\"}"]), "--verify", live(["{job=\"a\"}"]));

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("gmp-public/config collection filter is missing {job=\"b\"}");
  });
});
