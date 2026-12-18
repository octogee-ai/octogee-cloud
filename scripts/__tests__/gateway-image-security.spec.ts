import * as fs from "node:fs";
import * as path from "node:path";
import { describe, expect, it } from "vitest";

const dockerfile = fs.readFileSync(path.join(__dirname, "../../gateway/Dockerfile"), "utf8");

describe("gateway image secret resolver permissions", () => {
  it("keeps the resolver executable private and owned by the OpenClaw runtime user", () => {
    expect(dockerfile).toContain(
      "exec /usr/local/bin/octogee-supervisor secret-resolver",
    );
    expect(dockerfile).toContain(
      "> /octogee/scripts/secret-resolver.mjs",
    );
    expect(dockerfile).toContain("chown node:node /octogee/scripts/secret-resolver.mjs");
    expect(dockerfile).toContain("chown root:root /octogee/scripts");
    expect(dockerfile).toContain("chmod 755 /octogee/scripts");
    expect(dockerfile).toContain("chmod 500 /octogee/scripts/secret-resolver.mjs");
  });
});
