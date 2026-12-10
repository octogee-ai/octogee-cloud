import { execFileSync } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { pathToFileURL } from "node:url";
import { afterEach, describe, expect, it } from "vitest";
import {
  installDefaultUserEntitlements,
  staticUserEntitlements,
} from "@octogee/shared/types/user-entitlements";
import {
  SCRIPTS_EXTENSION_MODULE_ENV,
  createScriptsCli,
  loadScriptsExtension,
  registerScriptsComposition,
  runMain,
} from "../src/main.js";

const roots: string[] = [];

afterEach(() => {
  installDefaultUserEntitlements();
  for (const root of roots.splice(0)) {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

function writeModule(filename: string, contents: string): string {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-scripts-ext-"));
  roots.push(root);
  const file = path.join(root, filename);
  fs.writeFileSync(file, contents);
  return file;
}

describe("scripts explicit composition entrypoint", () => {
  it("retires scripts/ops/overlay.mjs file shadowing", () => {
    expect(fs.existsSync(path.resolve(import.meta.dirname, "../ops/overlay.mjs"))).toBe(false);
  });

  it("registers commands explicitly via createScriptsCli without file shadowing", async () => {
    const received: string[] = [];
    const cli = createScriptsCli({
      commands: {
        ping: (argv) => {
          received.push(...argv);
          return 0;
        },
      },
    });

    expect(cli.listCommands()).toEqual(["ping"]);
    expect(await cli.run(["ping", "--env=test"])).toBe(0);
    expect(received).toEqual(["--env=test"]);
    await expect(cli.run(["missing"])).rejects.toThrow("Unknown script command: missing");
  });

  it("loads a registerScriptsExtension module via OCTOGEE_SCRIPTS_EXTENSION_MODULE", async () => {
    const extensionFile = writeModule(
      "extension.mjs",
      `export function registerScriptsExtension(ctx) {
        ctx.registerCommand("fleet", (argv) => argv.includes("--fail") ? 2 : 0);
      }\n`,
    );

    const ok = await runMain({
      env: { [SCRIPTS_EXTENSION_MODULE_ENV]: extensionFile },
      argv: ["fleet"],
    });
    expect(ok.exitCode).toBe(0);
    expect(ok.cli.listCommands()).toEqual(["fleet"]);

    const fail = await runMain({
      extensionModule: extensionFile,
      argv: ["fleet", "--fail"],
    });
    expect(fail.exitCode).toBe(2);
  });

  it("supports configureScripts and side-effect-only extension modules", async () => {
    const configModule = writeModule(
      "configure.mjs",
      `export function configureScripts() {
        return {
          commands: {
            status: () => 0,
          },
        };
      }\n`,
    );
    const cli = await loadScriptsExtension(configModule);
    expect(cli.listCommands()).toEqual(["status"]);

    const marker = path.join(path.dirname(configModule), "ran");
    const sideEffectModule = writeModule(
      "side-effect.mjs",
      `import * as fs from "node:fs";
      fs.writeFileSync(${JSON.stringify(marker)}, "ok");\n`,
    );
    await loadScriptsExtension(sideEffectModule);
    expect(fs.readFileSync(marker, "utf8")).toBe("ok");
  });

  it("applies custom user entitlements via registerScriptsComposition", () => {
    expect(() => registerScriptsComposition({ userEntitlements: staticUserEntitlements })).not.toThrow();
  });

  it("auto-loads OCTOGEE_SCRIPTS_EXTENSION_MODULE once on module import and reuses it in runMain", () => {
    const counterFile = path.join(os.tmpdir(), `octogee-scripts-ext-count-${Date.now()}-${Math.random().toString(16).slice(2)}`);
    roots.push(counterFile);
    const extensionFile = writeModule(
      "once.mjs",
      `import * as fs from "node:fs";
      let calls = 0;
      export function registerScriptsExtension(ctx) {
        calls += 1;
        fs.writeFileSync(${JSON.stringify(counterFile)}, String(calls));
        ctx.registerCommand("hello", () => 7);
      }\n`,
    );
    const mainUrl = pathToFileURL(path.resolve(import.meta.dirname, "../src/main.ts")).href;
    const tsxBin = path.resolve(import.meta.dirname, "../node_modules/.bin/tsx");
    const output = execFileSync(
      tsxBin,
      [
        "-e",
        `(async () => {
           const { runMain } = await import(${JSON.stringify(mainUrl)});
           const result = await runMain({ argv: ["hello"] });
           console.log(JSON.stringify({ exitCode: result.exitCode, commands: result.cli.listCommands() }));
         })().catch((err) => { console.error(err); process.exit(1); });`,
      ],
      {
        encoding: "utf8",
        env: { ...process.env, [SCRIPTS_EXTENSION_MODULE_ENV]: extensionFile },
      },
    ).trim();

    expect(JSON.parse(output)).toEqual({ exitCode: 7, commands: ["hello"] });
    expect(fs.readFileSync(counterFile, "utf8")).toBe("1");
  });

  it("rejects empty or missing extension module specifiers", async () => {
    await expect(loadScriptsExtension("   ")).rejects.toThrow(SCRIPTS_EXTENSION_MODULE_ENV);
    await expect(loadScriptsExtension("/nonexistent/octogee-scripts-ext.mjs")).rejects.toThrow();
  });
});
