import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

const SCRIPT_DIR = dirname(fileURLToPath(import.meta.url));
const DEFAULT_ROOT = resolve(SCRIPT_DIR, "../..");
const DEFAULT_BASELINE = join(SCRIPT_DIR, "check-test-hygiene-baseline.json");

const SCANNABLE_EXT = /\.(?:tsx?|go)$/;
const TEST_FILE = /(?:\.(?:spec|test)\.tsx?|_test\.go)$/;
const NON_PROD_FILE = /(?:\.d\.ts$|\.test[-.](?:support|helpers?)\.tsx?$)/;
const NON_PROD_DIRS = new Set([
  "__tests__",
  "tests",
  "test-setup",
  "test-helper",
  "test-helpers",
  "test-util",
  "test-utils",
  "fixtures",
  "__fixtures__",
  "__mocks__",
  "mocks",
  "e2e",
  "vendor",
  "node_modules",
  "dist",
  "build",
  "testdata",
  "testutil",
]);
const ALLOW_PATH_TOKENS = new Set([
  "fixture",
  "fixtures",
  "__fixtures__",
  "testdata",
  "golden",
  "asset",
  "assets",
  "mock",
  "mocks",
  "__mocks__",
  "node_modules",
  "tmp",
  "temp",
  "tempdir",
  "tmpdir",
  "mkdtemp",
  "scratch",
]);
const JS_TEMP_MARKERS = ["mkdtemp", "tmpdir", "TempDir", "createTempDir", "makeTempDir"];
const GO_TEMP_MARKERS = ["t.TempDir", "os.MkdirTemp", "os.TempDir"];

const TEST_ONLY_IDENT = /(?:ForTesting|ForTests|ForTest|TestOnly|__reset\w*ForTest)/;
const SRC_EXT_LITERAL = /["'`][^"'`]*\.(?:tsx?|m?jsx?|cjs|go|astro|svelte|vue)["'`]/i;
const TEST_REF_LITERAL = /(?:\.(?:spec|test)\.[tj]sx?|_test\.go)["'`]/i;

const TS_EXPORT_DECL =
  /\bexport\s+(?:declare\s+)?(?:async\s+)?(?:function\*?|const|let|var|class|type|interface|enum)\s+([A-Za-z_$][\w$]*)/g;
const TS_EXPORT_LIST = /\bexport\s+(?:type\s+)?\{([^}]+)\}/g;
const GO_FUNC_DECL = /^func\s+(?:\([^)]+\)\s+)?([A-Z]\w*)/;
const GO_SINGLE_DECL = /^(?:var|const|type)\s+([A-Z]\w*)\b/;
const GO_BLOCK_START = /^(?:var|const|type)\s*\(/;
const GO_BLOCK_IDENT = /^\s+([A-Z]\w*)\b/;
const JS_VAR_DECL = /\b(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=/;
const GO_SHORT_DECL = /\b([A-Za-z_]\w*)\s*:=/;
const IDENT_WORD = /^[A-Za-z_$][\w$]*$/;

function hasNonProdDir(rel) {
  const parts = rel.split("/");
  return parts.slice(0, -1).some((part) => NON_PROD_DIRS.has(part));
}

function hasAllowedPathToken(arg) {
  const tokens = arg.toLowerCase().match(/[a-z_]+/g) ?? [];
  return tokens.some((token) => ALLOW_PATH_TOKENS.has(token));
}

function skipQuoted(src, start, quote, allowBackslash) {
  let i = start + 1;
  while (i < src.length) {
    const ch = src[i];
    if (quote !== "`" && ch === "\n") return start + 1;
    if (allowBackslash && ch === "\\") {
      i += 2;
      continue;
    }
    if (ch === quote) return i + 1;
    i += 1;
  }
  return start + 1;
}

function stripComments(src, isGo) {
  let out = "";
  let i = 0;
  while (i < src.length) {
    const ch = src[i];
    const next = src[i + 1];
    if (ch === '"' || ch === "'" || ch === "`") {
      const end = skipQuoted(src, i, ch, !(isGo && ch === "`"));
      out += src.slice(i, end);
      i = end;
      continue;
    }
    if (ch === "/" && next === "/") {
      const nl = src.indexOf("\n", i + 2);
      i = nl === -1 ? src.length : nl;
      continue;
    }
    if (ch === "/" && next === "*") {
      const end = src.indexOf("*/", i + 2);
      const slice = end === -1 ? src.slice(i) : src.slice(i, end + 2);
      out += slice.replace(/[^\n]/g, " ");
      i = end === -1 ? src.length : end + 2;
      continue;
    }
    out += ch;
    i += 1;
  }
  return out;
}

function extractTsExports(src) {
  const names = new Set();
  for (const match of src.matchAll(TS_EXPORT_DECL)) {
    names.add(match[1]);
  }
  for (const match of src.matchAll(TS_EXPORT_LIST)) {
    for (const raw of match[1].split(",")) {
      const tokens = raw.trim().split(/\s+/).filter(Boolean);
      for (const token of tokens) {
        if (token !== "type" && token !== "as" && IDENT_WORD.test(token)) {
          names.add(token);
        }
      }
    }
  }
  return [...names];
}

function extractGoExports(src) {
  const names = new Set();
  let inBlock = false;
  for (const line of src.split("\n")) {
    if (inBlock) {
      if (/^\s*\)/.test(line)) {
        inBlock = false;
        continue;
      }
      const blockMatch = GO_BLOCK_IDENT.exec(line);
      if (blockMatch) names.add(blockMatch[1]);
      continue;
    }
    if (GO_BLOCK_START.test(line)) {
      inBlock = true;
      continue;
    }
    const fnMatch = GO_FUNC_DECL.exec(line);
    if (fnMatch) {
      names.add(fnMatch[1]);
      continue;
    }
    const singleMatch = GO_SINGLE_DECL.exec(line);
    if (singleMatch) names.add(singleMatch[1]);
  }
  return [...names];
}

function extractFirstCallArg(src, openParenIdx) {
  let depth = 1;
  let i = openParenIdx + 1;
  while (i < src.length && depth > 0) {
    const ch = src[i];
    if (ch === '"' || ch === "'" || ch === "`") {
      i = skipQuoted(src, i, ch, true);
      continue;
    }
    if (ch === "(") depth += 1;
    else if (ch === ")") {
      depth -= 1;
      if (depth === 0) return src.slice(openParenIdx + 1, i).trim();
    } else if (ch === "," && depth === 1) {
      return src.slice(openParenIdx + 1, i).trim();
    }
    i += 1;
  }
  return src.slice(openParenIdx + 1, i).trim();
}

function collectTempVars(src, isGo) {
  const vars = new Set();
  const declRe = isGo ? GO_SHORT_DECL : JS_VAR_DECL;
  const markers = isGo ? GO_TEMP_MARKERS : JS_TEMP_MARKERS;
  for (const line of src.split("\n")) {
    if (!markers.some((marker) => line.includes(marker))) continue;
    const match = declRe.exec(line);
    if (match) vars.add(match[1]);
  }
  return vars;
}

function argReferencesVar(arg, vars) {
  if (vars.size === 0) return false;
  const tokens = arg.match(/[A-Za-z_$][\w$]*/g) ?? [];
  return tokens.some((token) => vars.has(token));
}

function countSourceScrapingReads(rel, stripped) {
  const isGo = rel.endsWith(".go");
  const callRe = isGo ? /\bos\.ReadFile\s*\(/g : /\breadFileSync\s*\(/g;
  const tempVars = collectTempVars(stripped, isGo);
  let count = 0;
  for (const m of stripped.matchAll(callRe)) {
    const openIdx = m.index + m[0].length - 1;
    const arg = extractFirstCallArg(stripped, openIdx);
    if (!SRC_EXT_LITERAL.test(arg)) continue;
    if (hasAllowedPathToken(arg)) continue;
    if (TEST_REF_LITERAL.test(arg)) continue;
    if (argReferencesVar(arg, tempVars)) continue;
    count += 1;
  }
  return count;
}

function listTrackedFiles(root) {
  const output = execFileSync("/usr/bin/git", ["ls-files", "-z"], {
    cwd: root,
    encoding: "utf8",
    maxBuffer: 64 * 1024 * 1024,
  });
  return output.split("\0").filter(Boolean);
}

function readTrackedFile(full) {
  try {
    return readFileSync(full, "utf8");
  } catch (err) {
    if (err?.code === "ENOENT" || err?.code === "EISDIR") return null;
    throw err;
  }
}

export function scanRepo(root) {
  const ruleA = new Set();
  const ruleB = new Map();

  for (const rel of listTrackedFiles(root)) {
    if (!SCANNABLE_EXT.test(rel)) continue;
    const content = readTrackedFile(join(root, rel));
    if (content === null) continue;
    const isGo = rel.endsWith(".go");
    const stripped = stripComments(content, isGo);

    if (TEST_FILE.test(rel)) {
      const count = countSourceScrapingReads(rel, stripped);
      if (count > 0) ruleB.set(rel, count);
      continue;
    }

    if (NON_PROD_FILE.test(rel) || hasNonProdDir(rel)) continue;
    const exports = isGo ? extractGoExports(stripped) : extractTsExports(stripped);
    for (const name of exports) {
      if (TEST_ONLY_IDENT.test(name)) ruleA.add(`${rel}::${name}`);
    }
  }

  return {
    ruleA: [...ruleA].sort(),
    ruleB: Object.fromEntries([...ruleB.entries()].sort(([a], [b]) => a.localeCompare(b))),
  };
}

export function compareWithBaseline(current, baseline) {
  const baseA = new Set(baseline.ruleA ?? []);
  const currA = new Set(current.ruleA);
  const newRuleA = current.ruleA.filter((entry) => !baseA.has(entry));
  const staleRuleA = [...baseA].filter((entry) => !currA.has(entry)).sort();

  const baseB = baseline.ruleB ?? {};
  const newRuleB = [];
  const staleRuleB = [];

  for (const [file, count] of Object.entries(current.ruleB)) {
    const allowed = baseB[file] ?? 0;
    if (count > allowed) newRuleB.push({ file, count, allowed });
  }
  for (const [file, allowed] of Object.entries(baseB)) {
    const count = current.ruleB[file] ?? 0;
    if (count < allowed) staleRuleB.push({ file, count, allowed });
  }

  return { newRuleA, staleRuleA, newRuleB, staleRuleB };
}

function parseArgs(argv) {
  const args = { root: DEFAULT_ROOT, baseline: DEFAULT_BASELINE, writeBaseline: false };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--write-baseline") {
      args.writeBaseline = true;
    } else if (arg === "--root") {
      i += 1;
      args.root = resolve(argv[i]);
    } else if (arg === "--baseline") {
      i += 1;
      args.baseline = resolve(argv[i]);
    } else {
      throw new Error(`Unknown argument: ${arg}`);
    }
  }
  return args;
}

function formatFailures(diff) {
  const lines = [];
  if (diff.newRuleA.length > 0) {
    lines.push("Rule A violations (new test-only production exports):");
    for (const entry of diff.newRuleA) lines.push(`  - ${entry}`);
  }
  if (diff.newRuleB.length > 0) {
    lines.push("Rule B violations (new test source-scraping reads):");
    for (const item of diff.newRuleB) {
      lines.push(`  - ${item.file} (${item.count} found, baseline allows ${item.allowed})`);
    }
  }
  if (diff.staleRuleA.length > 0 || diff.staleRuleB.length > 0) {
    lines.push("Stale baseline entries (debt removed — shrink baseline with --write-baseline):");
    for (const entry of diff.staleRuleA) lines.push(`  - [ruleA] ${entry}`);
    for (const item of diff.staleRuleB) {
      lines.push(`  - [ruleB] ${item.file} (${item.count} found, baseline has ${item.allowed})`);
    }
  }
  return lines.join("\n");
}

function main() {
  const args = parseArgs(process.argv.slice(2));
  const current = scanRepo(args.root);
  if (args.writeBaseline) {
    writeFileSync(args.baseline, `${JSON.stringify(current, null, 2)}\n`, "utf8");
    const ruleBTotal = Object.values(current.ruleB).reduce((sum, n) => sum + n, 0);
    console.log(
      `Wrote baseline ${args.baseline} (ruleA: ${current.ruleA.length}, ruleB: ${ruleBTotal} across ${Object.keys(current.ruleB).length} files).`,
    );
    return;
  }

  const baseline = JSON.parse(readFileSync(args.baseline, "utf8"));
  const diff = compareWithBaseline(current, baseline);
  const failed =
    diff.newRuleA.length > 0 ||
    diff.newRuleB.length > 0 ||
    diff.staleRuleA.length > 0 ||
    diff.staleRuleB.length > 0;
  if (failed) {
    console.error(formatFailures(diff));
    process.exitCode = 1;
    return;
  }
  const ruleBTotal = Object.values(current.ruleB).reduce((sum, n) => sum + n, 0);
  console.log(
    `test-hygiene OK (ruleA baseline: ${current.ruleA.length}, ruleB baseline: ${ruleBTotal} across ${Object.keys(current.ruleB).length} files).`,
  );
}

if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
  main();
}
