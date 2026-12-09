import { randomBytes } from "node:crypto";
import * as fs from "fs";
import { parseTimeZone } from "@octogee/shared/types/time-zone";
import * as path from "path";

import { userEntitlements, type ContextFilePolicy } from "@octogee/shared/types/user-entitlements";
import {
  USER_OWNED_CONTEXT_FILES,
  PLATFORM_CONVERGED_CONTEXT_FILES,
  readTierTemplateFile,
} from "./tier-template-files.js";
import { CUSTOMERS_DIR, log } from "./config.js";

function assertVerifiedDirectory(dir: string): void {
  const stat = fs.lstatSync(dir);
  if (stat.isSymbolicLink() || !stat.isDirectory()) {
    throw new Error(`[context-files] refusing symlink or non-directory: ${dir}`);
  }
}

function assertRegularFileIfExists(file: string): void {
  const stat = fs.lstatSync(file, { throwIfNoEntry: false });
  if (stat && (stat.isSymbolicLink() || !stat.isFile() || stat.nlink !== 1)) {
    throw new Error(`[context-files] refusing symlink or non-regular file: ${file}`);
  }
}

function readRegularFileNoFollow(file: string): string | null {
  let fd: number;
  try {
    fd = fs.openSync(file, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
  } catch (error) {
    const code = (error as NodeJS.ErrnoException).code;
    if (code === "ENOENT") return null;
    if (code === "ELOOP") {
      throw new Error(`[context-files] refusing symbolic link: ${file}`);
    }
    throw error;
  }
  try {
    const stat = fs.fstatSync(fd);
    if (!stat.isFile() || stat.nlink !== 1) {
      throw new Error(`[context-files] refusing non-regular file: ${file}`);
    }
    return fs.readFileSync(fd, "utf-8");
  } finally {
    fs.closeSync(fd);
  }
}

function resolveSafeChildFile(customerDir: string, file: string): string {
  if (!file || path.basename(file) !== file || file === "." || file === "..") {
    throw new Error(`[context-files] invalid context filename: ${file}`);
  }
  const resolved = path.join(customerDir, file);
  if (path.dirname(resolved) !== customerDir) {
    throw new Error(`[context-files] context path escapes customer directory: ${file}`);
  }
  return resolved;
}

function writeAtomic(target: string, content: string): void {
  const dir = path.dirname(target);
  assertVerifiedDirectory(dir);
  assertRegularFileIfExists(target);
  const tmp = path.join(dir, `.${path.basename(target)}.${process.pid}.${randomBytes(12).toString("hex")}.tmp`);
  const flags =
    fs.constants.O_WRONLY |
    fs.constants.O_CREAT |
    fs.constants.O_EXCL |
    fs.constants.O_NOFOLLOW;
  let fd: number | null = null;
  let created = false;
  try {
    fd = fs.openSync(tmp, flags, 0o600);
    created = true;
    fs.writeFileSync(fd, content, "utf-8");
    fs.closeSync(fd);
    fd = null;
    fs.renameSync(tmp, target);
    created = false;
  } finally {
    if (fd !== null) fs.closeSync(fd);
    if (created) fs.rmSync(tmp, { force: true });
  }
}

export const UNKNOWN_TIME_ZONE = "unknown";
const TIME_ZONE_LINE = /^(- \*\*Time ?zone:\*\*)[^\n]*$/imu;
const NAME_LINE = /^(- \*\*Name:\*\*[^\n]*\n)/mu;

export function reassertUserTimeZoneLine(customerDir: string, timeZone: string | null): boolean {
  if (!timeZone) return false;
  assertVerifiedDirectory(customerDir);
  const file = path.join(customerDir, "USER.md");
  const existing = readRegularFileNoFollow(file);
  if (existing === null) return false;
  const desired = TIME_ZONE_LINE.test(existing)
    ? existing.replace(TIME_ZONE_LINE, `$1 ${timeZone}`)
    : existing.replace(NAME_LINE, `$1- **Timezone:** ${timeZone}\n`);
  if (desired === existing) return false;
  writeAtomic(file, desired);
  return true;
}

export interface ConvergedContextFileInputs {
  planInputs: Record<string, unknown>;
  contextFilePolicy?: ContextFilePolicy;
  timeZone?: unknown;
}

export function reassertConvergedContextFiles(
  slug: string,
  customerDir: string,
  userData: ConvergedContextFileInputs,
  vars: Record<string, string> = {},
): string[] {
  assertVerifiedDirectory(customerDir);
  const policy = userData.contextFilePolicy ?? userEntitlements().contextFilePolicy(userData.planInputs);
  const userOwned = policy.removedFiles.filter((file) => USER_OWNED_CONTEXT_FILES.has(file));
  if (userOwned.length > 0) {
    throw new Error(`[context-files] ${slug}: policy may not remove user-owned ${userOwned.join(", ")}`);
  }

  const changed: string[] = [];
  if (reassertUserTimeZoneLine(customerDir, parseTimeZone(userData.timeZone))) {
    changed.push("USER.md");
    log(`[context-files] ${slug}: USER.md time zone set to ${String(userData.timeZone)}`);
  }
  for (const file of PLATFORM_CONVERGED_CONTEXT_FILES) {
    const desired = readTierTemplateFile(policy.templateKey, file, vars);
    const dest = resolveSafeChildFile(customerDir, file);
    const existing = readRegularFileNoFollow(dest);
    if (existing === desired) continue;
    writeAtomic(dest, desired);
    changed.push(file);
  }
  if (changed.length > 0) {
    log(`[context-files] ${slug}: converged ${changed.join(", ")} to the ${policy.templateKey} template`);
  }

  const removed: string[] = [];
  for (const file of policy.removedFiles) {
    const dest = resolveSafeChildFile(customerDir, file);
    const stat = fs.lstatSync(dest, { throwIfNoEntry: false });
    if (!stat) continue;
    if (stat.isSymbolicLink() || !stat.isFile()) {
      throw new Error(`[context-files] ${slug}: refusing to remove symlink or non-regular file ${dest}`);
    }
    fs.unlinkSync(dest);
    removed.push(file);
  }
  if (removed.length > 0) {
    log(`[context-files] ${slug}: removed ${removed.join(", ")}`);
  }

  return [...changed, ...removed];
}

export function reassertConvergedContextFilesForSlug(
  userData: ConvergedContextFileInputs & { username?: unknown },
  usersDir: string = CUSTOMERS_DIR,
): string[] {
  const slug = userData.username;
  if (typeof slug !== "string" || !slug) {
    throw new Error(
      `[context-files] reassert userData has no username (got ${JSON.stringify(slug)}) — upstream payload bug`,
    );
  }
  return reassertConvergedContextFiles(slug, path.join(usersDir, slug), userData);
}
