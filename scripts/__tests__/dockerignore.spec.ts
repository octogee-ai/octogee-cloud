import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const root = path.resolve(import.meta.dirname, "../..");
const entries = readFileSync(path.join(root, ".dockerignore"), "utf8")
  .split("\n")
  .map((line) => line.trim())
  .filter((line) => line !== "" && !line.startsWith("#"));

describe(".dockerignore", () => {
  it("keeps credentials out of every build context", () => {
    expect(entries).toEqual(expect.arrayContaining(["**/.env", "**/.env.*", "**/secrets", "gha-creds-*.json"]));
  });

  it("names only paths that exist in the build context", () => {
    const named = entries
      .map((entry) => entry.replace(/^!/, "").replace(/\/(\*\*)?$/, ""))
      .filter((entry) => !entry.includes("*") && entry !== ".git");
    const stale = named.filter((entry) => !existsSync(path.join(root, entry)));

    expect(stale).toEqual([]);
  });
});
