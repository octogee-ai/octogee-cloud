import { mkdirSync, mkdtempSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { expect, it } from "vitest";
import { resolveImport } from "../lib/platform-boundary.js";

it("resolves an import through a linked package to the real TypeScript source", () => {
  const root = realpathSync(mkdtempSync(join(tmpdir(), "platform-import-")));
  try {
    const shared = join(root, "shared");
    const from = join(root, "consumer/src/index.ts");
    mkdirSync(join(root, "consumer/src"), { recursive: true });
    mkdirSync(join(shared, "types"), { recursive: true });
    const target = join(shared, "types/model.ts");
    writeFileSync(target, "export type Model = string;");
    symlinkSync(shared, join(root, "consumer/linked"), "junction");
    expect(resolveImport("../linked/types/model.js", from, root)).toBe(target);
    expect(resolveImport("../linked/types/missing.js", from, root)).toBeNull();
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
