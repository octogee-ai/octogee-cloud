import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { describe, expect, it } from "vitest";
import { parse } from "yaml";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-isolated-balloon-");

interface BalloonDeployment {
  spec: {
    replicas: number;
    template: {
      spec: {
        containers: Array<{
          name: string;
          command: string[];
        }>;
      };
    };
  };
}

function renderBalloonScript(sets: Record<string, string> = {}): string {
  const out = chart.helmTemplate({
    sets: {
      "builderBalloon.replicas": "1",
      ...sets,
    },
  });
  const doc = findDoc(out, "Deployment", "octogee-builder-balloon");
  expect(doc).toBeTruthy();
  const deployment = parse(doc!) as BalloonDeployment;
  expect(deployment.spec.replicas).toBe(1);
  return deployment.spec.template.spec.containers[0].command[2];
}

function runScriptWithRoots(baseRoots: string[], openclawRoots: string[]): { status: number | null; stdout: string; stderr: string } {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-balloon-exec-"));
  try {
    const rewrittenBase = baseRoots.map((entry) => {
      const target = path.join(root, entry.slice(1));
      fs.mkdirSync(target, { recursive: true });
      fs.writeFileSync(path.join(target, "f"), "ok");
      return target;
    });
    const script = renderBalloonScript()
      .replace(/roots="[^"]+"/, `roots="${rewrittenBase.join(" ")}"`)
      .replace(/count=\d+/, `count=${rewrittenBase.length}`)
      .replace(
        "for root in /opt/openclaw-aot /usr/local/lib/node_modules/openclaw; do",
        `for root in ${path.join(root, "opt/openclaw-aot")} ${path.join(root, "usr/local/lib/node_modules/openclaw")}; do`,
      )
      .replace("exec sleep infinity", "exit 0");
    for (const ocRoot of openclawRoots) {
      const target = path.join(root, ocRoot.slice(1));
      fs.mkdirSync(target, { recursive: true });
      fs.writeFileSync(path.join(target, "openclaw"), "ok");
    }
    return spawnSync("sh", ["-c", script], { encoding: "utf-8" });
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
}

describe("charts/octogee/templates/isolated-balloon.yaml", () => {
  it("omits the balloon deployment while replicas is 0", () => {
    const out = chart.helmTemplate();
    expect(findDoc(out, "Deployment", "octogee-builder-balloon")).toBeNull();
  });

  it("does not require /usr/local/lib/node_modules/openclaw unconditionally and warms whichever runtime root exists", () => {
    const script = renderBalloonScript();
    expect(script).not.toMatch(/roots="[^"]*\/usr\/local\/lib\/node_modules\/openclaw/);
    expect(script).toContain("for root in /opt/openclaw-aot /usr/local/lib/node_modules/openclaw; do");
    expect(script).toContain("no OpenClaw runtime root found");
  });

  it.each([
    { name: "bun-aot only", roots: ["/opt/openclaw-aot"], expectedCount: 3 },
    { name: "node only", roots: ["/usr/local/lib/node_modules/openclaw"], expectedCount: 3 },
    { name: "both runtimes", roots: ["/opt/openclaw-aot", "/usr/local/lib/node_modules/openclaw"], expectedCount: 4 },
  ])("warms $name successfully", ({ roots, expectedCount }) => {
    const result = runScriptWithRoots(["/usr/local/bin/node", "/opt/octogee"], roots);
    expect(result.status, result.stderr).toBe(0);
    expect(result.stdout).toContain(`isolated-balloon: warmed ${expectedCount} roots`);
  });

  it("fails closed when neither OpenClaw runtime root exists", () => {
    const result = runScriptWithRoots(["/usr/local/bin/node", "/opt/octogee"], []);
    expect(result.status).toBe(1);
    expect(result.stderr).toContain("no OpenClaw runtime root found");
  });
});
