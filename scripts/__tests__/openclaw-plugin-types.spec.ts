import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { describe, expect, it } from "vitest";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const TYPES_DIR = path.join(REPO_ROOT, "gateway", "openclaw-plugin-types");

interface EmitPluginTypesModule {
  PLUGIN_SDK_SUBPATHS: readonly string[];
  buildPluginTypesManifest: (params: {
    openclawVersion: string;
    sourceSha: string;
    subpaths?: readonly string[];
  }) => {
    name: string;
    exports: Record<string, { types: string }>;
  };
  emitPluginTypes: (params: {
    openclawDir: string;
    outDir: string;
    sourceSha?: string;
    verifySource?: boolean;
  }) => {
    outDir: string;
    openclawVersion: string;
    sourceSha: string;
    subpaths: string[];
    fileCount: number;
  };
}

const loadEmitter = async (): Promise<EmitPluginTypesModule> =>
  (await import(
    pathToFileURL(path.join(REPO_ROOT, "gateway", "openclaw-tarball", "emit-plugin-types.mjs")).href
  )) as EmitPluginTypesModule;

function sha256(filePath: string): string {
  return createHash("sha256").update(readFileSync(filePath)).digest("hex");
}

function collectPluginSdkImports(dir: string, out = new Set<string>()): Set<string> {
  if (!existsSync(dir)) return out;
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    if (entry.name === "node_modules" || entry.name === "dist" || entry.name === "__tests__") continue;
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      collectPluginSdkImports(full, out);
      continue;
    }
    if (!/\.(?:ts|mts|js|mjs)$/u.test(entry.name)) continue;
    const content = readFileSync(full, "utf8");
    for (const match of content.matchAll(/["'](openclaw\/plugin-sdk(?:\/[a-z0-9-]+)?)["']/gu)) {
      out.add(match[1]);
    }
  }
  return out;
}

function createSyntheticCheckout(root: string, subpaths: readonly string[]) {
  const exportsMap: Record<string, { default: string }> = {};
  mkdirSync(path.join(root, "src", "plugin-sdk"), { recursive: true });
  for (const subpath of subpaths) {
    exportsMap[`./plugin-sdk/${subpath}`] = { default: `./dist/plugin-sdk/${subpath}.js` };
    writeFileSync(path.join(root, "src", "plugin-sdk", `${subpath}.ts`), "export {};\n");
  }
  writeFileSync(
    path.join(root, "package.json"),
    JSON.stringify({ name: "openclaw", version: "2026.12.6", exports: exportsMap }, null, 2),
  );
}

describe("@octogee/openclaw-plugin-types artifact", () => {
  it("matches the pinned OpenClaw source SHA, exports every subpath, and has verified provenance digests", async () => {
    const { PLUGIN_SDK_SUBPATHS } = await loadEmitter();
    const pin = JSON.parse(readFileSync(path.join(REPO_ROOT, "gateway/openclaw-tarball/current.json"), "utf8")) as {
      sourceSha: string;
    };
    const manifest = JSON.parse(readFileSync(path.join(TYPES_DIR, "package.json"), "utf8")) as {
      name: string;
      exports: Record<string, { types: string }>;
      typesVersions: Record<string, Record<string, string[]>>;
      openclaw: { version: string; sourceSha: string };
    };
    const provenance = JSON.parse(readFileSync(path.join(TYPES_DIR, "provenance.json"), "utf8")) as {
      packageName: string;
      sourceSha: string;
      subpaths: string[];
      files: Record<string, string>;
    };

    expect(manifest.name).toBe("@octogee/openclaw-plugin-types");
    expect(manifest.openclaw.sourceSha).toBe(pin.sourceSha);
    expect(provenance.packageName).toBe("@octogee/openclaw-plugin-types");
    expect(provenance.sourceSha).toBe(pin.sourceSha);
    expect(provenance.subpaths).toEqual([...PLUGIN_SDK_SUBPATHS]);
    expect(manifest.exports["."]).toEqual({ types: "./plugin-sdk/index.d.ts" });
    expect(manifest.exports["./plugin-sdk"]).toEqual({ types: "./plugin-sdk/index.d.ts" });
    expect(manifest.typesVersions["*"]).toEqual({
      "plugin-sdk": ["plugin-sdk/index.d.ts"],
      "plugin-sdk/*": ["plugin-sdk/*.d.ts"],
    });

    for (const subpath of PLUGIN_SDK_SUBPATHS) {
      const exportTarget = manifest.exports[`./plugin-sdk/${subpath}`];
      expect(exportTarget).toEqual({ types: `./plugin-sdk/${subpath}.d.ts` });
      expect(existsSync(path.join(TYPES_DIR, exportTarget.types))).toBe(true);
    }

    for (const [relativePath, expectedDigest] of Object.entries(provenance.files)) {
      expect(sha256(path.join(TYPES_DIR, relativePath))).toBe(expectedDigest);
    }
  });

  it("covers every openclaw/plugin-sdk subpath imported by octogee-cloud gateway extensions", () => {
    const manifest = JSON.parse(readFileSync(path.join(TYPES_DIR, "package.json"), "utf8")) as {
      exports: Record<string, { types: string }>;
    };
    const imported = collectPluginSdkImports(path.join(REPO_ROOT, "gateway", "bundled-extensions"));
    collectPluginSdkImports(path.join(REPO_ROOT, "gateway", "extensions", "platform"), imported);

    expect(imported.size).toBeGreaterThan(0);
    for (const specifier of imported) {
      const exportKey = `./${specifier.slice("openclaw/".length)}`;
      expect(manifest.exports[exportKey], `missing export for ${specifier}`).toBeDefined();
      expect(existsSync(path.join(TYPES_DIR, manifest.exports[exportKey].types))).toBe(true);
    }
  });

  it("typechecks a strict TypeScript consumer across all 14 plugin-sdk entrypoints with zero errors", () => {
    const temp = mkdtempSync(path.join(tmpdir(), "octogee-plugin-types-consumer-"));
    try {
      const consumer = path.join(temp, "consumer.ts");
      writeFileSync(
        consumer,
        [
          'import { definePluginEntry, jsonResult as rootJsonResult, textResult as rootTextResult } from "openclaw/plugin-sdk";',
          'import { listAgentIds, resolveAgentDir } from "openclaw/plugin-sdk/agent-runtime";',
          'import { listAgentIds as scopeListAgentIds, resolveAgentDir as scopeResolveAgentDir, resolveDefaultAgentId as scopeResolveDefaultAgentId } from "openclaw/plugin-sdk/agent-scope-runtime";',
          'import type { OpenClawPluginApi, ProviderCatalogContext, ProviderCatalogResult, UnifiedModelCatalogEntry } from "openclaw/plugin-sdk/core";',
          'import { readConfigFileSnapshot } from "openclaw/plugin-sdk/health";',
          'import { buildNativeHookRelayCommandPlan } from "openclaw/plugin-sdk/native-hook-relay-runtime";',
          'import { definePluginEntry as entryDefinePluginEntry, type OpenClawPluginApi as EntryPluginApi } from "openclaw/plugin-sdk/plugin-entry";',
          'import { updateAuthProfileStoreWithLock } from "openclaw/plugin-sdk/provider-auth";',
          'import { resolveApiKeyForProvider } from "openclaw/plugin-sdk/provider-auth-runtime";',
          'import { resolvePluginProviders } from "openclaw/plugin-sdk/provider-catalog-runtime";',
          'import { getRealtimeVoiceProvider, REALTIME_VOICE_AUDIO_FORMAT_PCM16_24KHZ, createSpeechThresholdGate, createRealtimeVoiceAgentTalkbackQueue, readPcm16AudioStats, type RealtimeVoiceBridgeCreateRequest } from "openclaw/plugin-sdk/realtime-voice";',
          'import { createLazyRealtimeVoiceBridgeLifecycle, createStreamingPcmResampler } from "openclaw/plugin-sdk/realtime-voice-provider";',
          'import { wrapExternalContent, wrapWebContent } from "openclaw/plugin-sdk/security-runtime";',
          'import { jsonResult as subJsonResult, textResult } from "openclaw/plugin-sdk/tool-results";',
          "",
          "export const plugin = entryDefinePluginEntry({",
          '  id: "consumer-smoke",',
          '  name: "Consumer Smoke",',
          '  description: "Verifies emitted declarations.",',
          "  async register(api: EntryPluginApi) {",
          "    const sameApi: OpenClawPluginApi = api;",
          "    const agents = listAgentIds(sameApi.config);",
          "    const scopeAgents = scopeListAgentIds(sameApi.config);",
          '    const dir = resolveAgentDir(sameApi.config, agents[0] ?? "main");',
          '    void scopeResolveAgentDir(sameApi.config, scopeAgents[0] ?? "main");',
          "    void scopeResolveDefaultAgentId(sameApi.config);",
          "    void definePluginEntry;",
          "    const snap = await readConfigFileSnapshot({ observe: true });",
          "    void snap.sourceConfig;",
          "    buildNativeHookRelayCommandPlan({});",
          "    await updateAuthProfileStoreWithLock({ agentDir: dir, updater: () => false });",
          '    await resolveApiKeyForProvider({ provider: "openai", cfg: api.config, agentDir: dir });',
          "    resolvePluginProviders({ config: api.config });",
          '    getRealtimeVoiceProvider("openai", api.config);',
          "    const resampler = createStreamingPcmResampler(16000, REALTIME_VOICE_AUDIO_FORMAT_PCM16_24KHZ.sampleRateHz);",
          "    resampler.flush();",
          "    const gate = createSpeechThresholdGate({ rmsThreshold: 0.02 });",
          "    gate.accept(readPcm16AudioStats(Buffer.alloc(4)));",
          '    const talkback = createRealtimeVoiceAgentTalkbackQueue({ debounceMs: 50, isStopped: () => false, logger: api.logger, logPrefix: "v", responseStyle: "brief", fallbackText: "ok", consult: async () => ({ text: "hi" }), deliver: () => {} });',
          "    talkback.close();",
          '    wrapExternalContent("hello", { source: "api" });',
          '    wrapWebContent("hello");',
          '    rootJsonResult({ ok: true });',
          '    subJsonResult({ ok: true });',
          '    rootTextResult("ok", { ok: true });',
          '    textResult("ok", { ok: true });',
          '    api.on("message_sent", (event, ctx) => { void event.isFinalReply; void ctx.sessionKey; });',
          '    api.on("before_tool_call", (_event, ctx) => { void ctx.abortSignal; void ctx.requester?.deviceId; });',
          '    api.registerGatewayMethod("octogee.ping", ({ respond, context }) => { respond(true, context.getRuntimeConfig()); }, { scope: "operator.read" });',
          "    const req: RealtimeVoiceBridgeCreateRequest = { providerConfig: {}, onAudio: () => {}, onClearAudio: () => {}, gatewayRelayTransport: ({ url }) => ({ url, headers: {} }) };",
          '    createLazyRealtimeVoiceBridgeLifecycle({ label: "smoke", request: req, clearPending: () => {}, load: async () => { throw new Error("unused"); } });',
          "  },",
          "});",
          'export const sampleCatalogEntry: UnifiedModelCatalogEntry = { kind: "text", provider: "openai", model: "gpt-5", label: "GPT-5", source: "live" };',
          "export type CheckedCatalog = [ProviderCatalogContext, ProviderCatalogResult, UnifiedModelCatalogEntry];",
          "",
        ].join("\n"),
      );
      const tsconfig = path.join(temp, "tsconfig.json");
      writeFileSync(
        tsconfig,
        JSON.stringify({
          compilerOptions: {
            target: "ES2023",
            module: "NodeNext",
            moduleResolution: "NodeNext",
            strict: true,
            noEmit: true,
            skipLibCheck: true,
            types: ["node"],
            typeRoots: [path.join(REPO_ROOT, "scripts", "node_modules", "@types")],
            paths: {
              "openclaw/plugin-sdk": [path.join(TYPES_DIR, "plugin-sdk", "index.d.ts")],
              "openclaw/plugin-sdk/*": [path.join(TYPES_DIR, "plugin-sdk", "*.d.ts")],
            },
          },
          files: [consumer],
        }),
      );
      const tsc = path.join(REPO_ROOT, "scripts", "node_modules", ".bin", "tsc");
      const result = spawnSync(tsc, ["-p", tsconfig, "--pretty", "false"], {
        encoding: "utf8",
      });
      expect(result.error).toBeUndefined();
      expect(result.status, `${result.stdout}\n${result.stderr}`).toBe(0);
    } finally {
      rmSync(temp, { recursive: true, force: true });
    }
  });

  it("emits a self-contained declaration package and rejects incomplete checkouts", async () => {
    const { buildPluginTypesManifest, emitPluginTypes, PLUGIN_SDK_SUBPATHS } = await loadEmitter();
    const temp = mkdtempSync(path.join(tmpdir(), "octogee-plugin-types-emit-"));
    try {
      const checkout = path.join(temp, "openclaw");
      const outDir = path.join(temp, "out");
      const sha = "a".repeat(40);
      createSyntheticCheckout(checkout, PLUGIN_SDK_SUBPATHS);

      const summary = emitPluginTypes({
        openclawDir: checkout,
        outDir,
        sourceSha: sha,
        verifySource: false,
      });
      expect(summary.sourceSha).toBe(sha);
      expect(summary.fileCount).toBe(PLUGIN_SDK_SUBPATHS.length + 3);
      expect(buildPluginTypesManifest({ openclawVersion: "2026.12.6", sourceSha: sha }).exports["./plugin-sdk/core"]).toEqual({
        types: "./plugin-sdk/core.d.ts",
      });

      const incomplete = path.join(temp, "incomplete");
      createSyntheticCheckout(incomplete, ["core"]);
      expect(() =>
        emitPluginTypes({
          openclawDir: incomplete,
          outDir: path.join(temp, "bad-out"),
          sourceSha: sha,
          verifySource: false,
        }),
      ).toThrow(/missing required exports/u);

      const nonOpenClaw = path.join(temp, "other");
      mkdirSync(nonOpenClaw, { recursive: true });
      writeFileSync(path.join(nonOpenClaw, "package.json"), JSON.stringify({ name: "other" }));
      expect(() =>
        emitPluginTypes({
          openclawDir: nonOpenClaw,
          outDir: path.join(temp, "other-out"),
          sourceSha: sha,
          verifySource: false,
        }),
      ).toThrow(/Expected package\.json name "openclaw"/u);
    } finally {
      rmSync(temp, { recursive: true, force: true });
    }
  });

  it("matches re-emitted plugin-sdk declarations byte-for-byte with zero drift", async () => {
    const { emitPluginTypes, PLUGIN_SDK_SUBPATHS } = await loadEmitter();
    const provenance = JSON.parse(readFileSync(path.join(TYPES_DIR, "provenance.json"), "utf8")) as {
      openclawVersion: string;
      sourceSha: string;
    };
    const temp = mkdtempSync(path.join(tmpdir(), "octogee-plugin-types-reemit-"));
    try {
      const checkout = path.join(temp, "openclaw");
      const reemitted = path.join(temp, "out");
      createSyntheticCheckout(checkout, PLUGIN_SDK_SUBPATHS);
      const manifestPath = path.join(checkout, "package.json");
      const manifest = JSON.parse(readFileSync(manifestPath, "utf8")) as Record<string, unknown>;
      manifest.version = provenance.openclawVersion;
      writeFileSync(manifestPath, JSON.stringify(manifest, null, 2));

      emitPluginTypes({
        openclawDir: checkout,
        outDir: reemitted,
        sourceSha: provenance.sourceSha,
        verifySource: false,
      });

      const committedFiles = readdirSync(path.join(TYPES_DIR, "plugin-sdk")).sort();
      const reemittedFiles = readdirSync(path.join(reemitted, "plugin-sdk")).sort();
      expect(committedFiles).toEqual(reemittedFiles);
      for (const file of committedFiles) {
        expect(readFileSync(path.join(TYPES_DIR, "plugin-sdk", file), "utf8")).toBe(
          readFileSync(path.join(reemitted, "plugin-sdk", file), "utf8"),
        );
      }
      expect(readFileSync(path.join(TYPES_DIR, "package.json"), "utf8")).toBe(
        readFileSync(path.join(reemitted, "package.json"), "utf8"),
      );
      expect(readFileSync(path.join(TYPES_DIR, "provenance.json"), "utf8")).toBe(
        readFileSync(path.join(reemitted, "provenance.json"), "utf8"),
      );
    } finally {
      rmSync(temp, { recursive: true, force: true });
    }
  });

  it("wires emit-plugin-types.mjs into pack-fork-tarball.sh", () => {
    const packer = readFileSync(path.join(REPO_ROOT, "gateway/openclaw-tarball/pack-fork-tarball.sh"), "utf8");
    expect(packer).toContain('node "$PACKER_DIR/emit-plugin-types.mjs" "$FORK_DIR" "$OUT_DIR/openclaw-plugin-types"');
  });
});
