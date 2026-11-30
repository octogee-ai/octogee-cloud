import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";

const root = path.resolve(import.meta.dirname, "../..");
const entries = readFileSync(path.join(root, ".dockerignore"), "utf8")
  .split("\n")
  .map((line) => line.trim())
  .filter((line) => line !== "" && !line.startsWith("#"));
const tracked = execFileSync("git", ["ls-files"], { cwd: root, encoding: "utf8" }).split("\n").filter(Boolean);

describe(".dockerignore", () => {
  it("keeps credentials out of every build context", () => {
    expect(entries).toEqual(expect.arrayContaining(["**/.env", "**/.env.*", "**/secrets", "gha-creds-*.json"]));
  });

  it("names only paths that exist in this repository", () => {
    const named = entries
      .map((entry) => entry.replace(/^!/, "").replace(/\/(\*\*)?$/, ""))
      .filter((entry) => !entry.includes("*") && entry !== ".git");
    const stale = named.filter((entry) => !tracked.some((file) => file === entry || file.startsWith(`${entry}/`)));

    expect(stale).toEqual([]);
  });
});
