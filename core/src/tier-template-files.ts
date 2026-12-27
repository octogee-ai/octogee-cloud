import * as fs from "fs";
import * as path from "path";

import { TEMPLATES_DIR } from "./config.js";
import { applyTemplatePlaceholders } from "./helpers.js";

// The platform converges AGENTS.md (TOOLS.md is retired and folded in); SOUL.md,
// USER.md, and MEMORY.md are user-owned, and BOOTSTRAP.md is transient.
export const PLATFORM_CONVERGED_CONTEXT_FILES = new Set(["AGENTS.md"]);
export const RETIRED_PLATFORM_CONTEXT_FILES = new Set(["TOOLS.md"]);
export const USER_OWNED_CONTEXT_FILES = new Set(["SOUL.md", "USER.md", "MEMORY.md"]);

function templatesRoot(): string {
  return process.env.OCTOGEE_TEMPLATES_DIR || TEMPLATES_DIR;
}

export function listTierTemplateFiles(templateKey: string): string[] {
  const templateDir = path.join(templatesRoot(), "tiers", templateKey);
  if (!fs.existsSync(templateDir)) {
    throw new Error(
      `Context template directory not found: tiers/${templateKey} (looked in ${templateDir})`,
    );
  }
  return fs
    .readdirSync(templateDir, { withFileTypes: true })
    .filter((d) => d.isFile() && d.name.endsWith(".md"))
    .map((d) => d.name)
    .sort();
}

export function readTierTemplateFile(
  templateKey: string,
  filename: string,
  vars: Record<string, string>,
): string {
  const filePath = path.join(templatesRoot(), "tiers", templateKey, filename);
  if (!fs.existsSync(filePath)) {
    throw new Error(`Template missing: ${filePath}`);
  }
  return applyTemplatePlaceholders(fs.readFileSync(filePath, "utf-8"), vars);
}

function removeLegacyContextIgnores(customerDir: string): boolean {
  const gitignorePath = path.join(customerDir, ".gitignore");
  let fd: number;
  try {
    fd = fs.openSync(gitignorePath, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
  } catch (error) {
    const code = (error as NodeJS.ErrnoException).code;
    if (code === "ENOENT" || code === "ELOOP") return false;
    throw error;
  }
  try {
    const stat = fs.fstatSync(fd);
    if (!stat.isFile()) return false;
    const original = fs.readFileSync(fd, "utf-8");
    const filtered = original
      .split(/\r?\n/)
      .filter((line) => {
        const trimmed = line.trim();
        return !PLATFORM_CONVERGED_CONTEXT_FILES.has(trimmed) && !RETIRED_PLATFORM_CONTEXT_FILES.has(trimmed);
      })
      .join("\n");
    if (filtered === original) return false;
    const staging = fs.mkdtempSync(path.join(customerDir, ".octogee-ignore-"));
    try {
      const pending = path.join(staging, "pending");
      fs.writeFileSync(pending, filtered, { encoding: "utf-8", flag: "wx", mode: stat.mode & 0o777 });
      const current = fs.lstatSync(gitignorePath, { throwIfNoEntry: false });
      if (current?.ino !== stat.ino || current.dev !== stat.dev || current.mtimeMs !== stat.mtimeMs || current.size !== stat.size) return false;
      fs.renameSync(pending, gitignorePath);
      return true;
    } finally { fs.rmSync(staging, { recursive: true, force: true }); }
  } finally { fs.closeSync(fd); }
}

// No memory/ seed here: openclaw does memory, not Octogee — its session-memory
// hook mkdirs the directory on demand and every native reader tolerates absence.
export function writeTierTemplateFiles(
  customerDir: string,
  templateKey: string,
  templateVars: Record<string, string>,
): string[] {
  const written: string[] = [];

  for (const file of listTierTemplateFiles(templateKey)) {
    const dest = path.join(customerDir, file);
    try {
      fs.writeFileSync(dest, readTierTemplateFile(templateKey, file, templateVars), { encoding: "utf-8", flag: "wx" });
      written.push(file);
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== "EEXIST") throw error;
    }
  }

  if (removeLegacyContextIgnores(customerDir)) {
    written.push(".gitignore");
  }

  return written;
}
