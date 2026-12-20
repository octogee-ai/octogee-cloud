import { randomBytes } from "node:crypto";
import * as fs from "fs";
import { parseTimeZone } from "@octogee/shared/types/time-zone";
import * as path from "path";

import { userEntitlements, type ContextFilePolicy } from "@octogee/shared/types/user-entitlements";
import {
  USER_OWNED_CONTEXT_FILES,
  PLATFORM_CONVERGED_CONTEXT_FILES,
  RETIRED_PLATFORM_CONTEXT_FILES,
  readTierTemplateFile,
} from "./tier-template-files.js";
import { CUSTOMERS_DIR, log } from "./config.js";

const MAX_BUILDER_NOTES_UTF16 = 4000;
const TRIM_NOTICE = "_(trimmed to 4,000 chars)_";

function assertVerifiedDirectory(dir: string): void {
  const stat = fs.lstatSync(dir);
  if (stat.isSymbolicLink() || !stat.isDirectory()) {
    throw new Error(`[context-files] refusing symlink or non-directory: ${dir}`);
  }
}

function assertRegularFileIfExists(file: string): fs.Stats | null {
  const stat = fs.lstatSync(file, { throwIfNoEntry: false }) ?? null;
  if (stat && (stat.isSymbolicLink() || !stat.isFile() || stat.nlink !== 1)) {
    throw new Error(`[context-files] refusing symlink or non-regular file: ${file}`);
  }
  return stat;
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
  const before = assertRegularFileIfExists(target);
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
    const current = assertRegularFileIfExists(target);
    if (before && (!current || current.ino !== before.ino || current.dev !== before.dev)) {
      throw new Error(`[context-files] file changed before atomic rename: ${target}`);
    }
    if (!before && current) {
      throw new Error(`[context-files] file appeared before atomic rename: ${target}`);
    }
    fs.renameSync(tmp, target);
    created = false;
  } finally {
    if (fd !== null) fs.closeSync(fd);
    if (created) fs.rmSync(tmp, { force: true });
  }
}

interface FenceState {
  ch: string;
  len: number;
}

function parseFenceLine(line: string): { fence: FenceState; trailing: string } | null {
  const trimmedLeft = line.trimStart();
  if (line.length - trimmedLeft.length > 3 || trimmedLeft.length < 3) return null;
  const ch = trimmedLeft[0]!;
  if (ch !== "`" && ch !== "~") return null;
  let len = 0;
  while (len < trimmedLeft.length && trimmedLeft[len] === ch) len += 1;
  if (len < 3) return null;
  const trailing = trimmedLeft.slice(len);
  if (ch === "`" && trailing.includes("`")) return null;
  return { fence: { ch, len }, trailing };
}

function updateFenceState(current: FenceState | null, line: string): { next: FenceState | null; isFence: boolean } {
  const parsed = parseFenceLine(line);
  if (!parsed) return { next: current, isFence: false };
  if (!current) return { next: parsed.fence, isFence: true };
  const closes = parsed.fence.ch === current.ch && parsed.fence.len >= current.len && parsed.trailing.trim() === "";
  return { next: closes ? null : current, isFence: closes };
}

function parseHeadingLevelAndTitle(line: string): { level: number; title: string; indent: number } | null {
  const trimmedLeft = line.trimStart();
  const indent = line.length - trimmedLeft.length;
  if (indent > 3 || !trimmedLeft.startsWith("#")) return null;
  let level = 0;
  while (level < trimmedLeft.length && trimmedLeft[level] === "#") level += 1;
  if (level > 6) return null;
  const after = trimmedLeft.slice(level);
  if (after.length > 0 && after[0] !== " " && after[0] !== "\t") return null;
  let title = after.trim();
  while (title.endsWith("#")) title = title.slice(0, -1);
  return { level, title: title.trim(), indent };
}

function demoteTopLevelHeadingsInNotes(markdown: string): string {
  if (!markdown) return "";
  const lines = markdown.replaceAll("\r\n", "\n").split("\n");
  let fence: FenceState | null = null;
  for (let i = 0; i < lines.length; i += 1) {
    const line = lines[i]!;
    const step = updateFenceState(fence, line);
    fence = step.next;
    if (step.isFence || fence) continue;
    const heading = parseHeadingLevelAndTitle(line);
    if (heading && heading.level <= 2) {
      const trimmedLeft = line.trimStart();
      lines[i] = `${line.slice(0, heading.indent)}###${trimmedLeft.slice(heading.level)}`;
    }
  }
  return lines.join("\n").trim();
}

function extractTopLevelSection(markdown: string, targetHeading: string): string {
  const lines = markdown.replaceAll("\r\n", "\n").split("\n");
  const targetLower = targetHeading.toLowerCase();
  let fence: FenceState | null = null;
  let inSection = false;
  const collected: string[] = [];

  for (const line of lines) {
    const step = updateFenceState(fence, line);
    fence = step.next;
    if (step.isFence) {
      if (inSection) collected.push(line);
      continue;
    }
    const heading = fence ? null : parseHeadingLevelAndTitle(line);
    if (heading && heading.level <= 2) {
      if (inSection) break;
      if (heading.level === 2 && heading.title.toLowerCase() === targetLower) {
        inSection = true;
        continue;
      }
    }
    if (inSection) collected.push(line);
  }
  return collected.join("\n").trim();
}

function unclosedFence(markdown: string): string {
  let fence: FenceState | null = null;
  for (const line of markdown.split("\n")) {
    fence = updateFenceState(fence, line).next;
  }
  return fence ? fence.ch.repeat(fence.len) : "";
}

function truncateUTF16Safe(input: string, maxUnits: number): string {
  if (input.length <= maxUnits) return input;
  let slice = input.slice(0, maxUnits);
  const last = slice.charCodeAt(slice.length - 1);
  if (last >= 0xd800 && last <= 0xdbff) {
    slice = slice.slice(0, -1);
  }
  return slice;
}

function fitTruncatedBuilderNotes(cleanBody: string, header: string, noticeBlock: string): string {
  let budget = MAX_BUILDER_NOTES_UTF16 - header.length - noticeBlock.length;
  while (budget > 0) {
    let truncated = truncateUTF16Safe(cleanBody, budget);
    const lastNL = truncated.lastIndexOf("\n");
    if (lastNL > truncated.length / 2) {
      truncated = truncated.slice(0, lastNL);
    }
    truncated = truncated.trimEnd();
    const closing = unclosedFence(truncated);
    const withFence = closing ? `${truncated}\n${closing}` : truncated;
    const out = `${header}${withFence}${noticeBlock}`;
    const excess = out.length - MAX_BUILDER_NOTES_UTF16;
    if (excess <= 0) return out;
    budget -= Math.max(excess, 1);
  }
  return "";
}

function boundBuilderNotes(rawNotes: string): string {
  let body = demoteTopLevelHeadingsInNotes(rawNotes.replaceAll("\r\n", "\n").trim());
  if (!body) return "";
  const header = "## Builder Notes\n\n";
  const closing = unclosedFence(body);
  const closedBody = closing ? `${body}\n${closing}` : body;
  const candidate = `${header}${closedBody}\n`;
  if (candidate.length <= MAX_BUILDER_NOTES_UTF16) {
    return candidate;
  }
  if (body.endsWith(TRIM_NOTICE)) {
    body = body.slice(0, -TRIM_NOTICE.length).trim();
  }
  return fitTruncatedBuilderNotes(body, header, `\n\n${TRIM_NOTICE}\n`);
}

function composeConvergedAgents(templateBody: string, existingAgents: string | null): string {
  const base = `${templateBody.replaceAll("\r\n", "\n").trimEnd()}\n`;
  if (!existingAgents) return base;
  const notes = extractTopLevelSection(existingAgents, "Builder Notes");
  const bounded = boundBuilderNotes(notes);
  return bounded ? `${base}\n${bounded}` : base;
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
    const rawTemplate = readTierTemplateFile(policy.templateKey, file, vars);
    const dest = resolveSafeChildFile(customerDir, file);
    const existing = readRegularFileNoFollow(dest);
    const desired = file === "AGENTS.md" ? composeConvergedAgents(rawTemplate, existing) : rawTemplate;
    if (existing === desired) continue;
    writeAtomic(dest, desired);
    changed.push(file);
  }
  if (changed.length > 0) {
    log(`[context-files] ${slug}: converged ${changed.join(", ")} to the ${policy.templateKey} template`);
  }

  const filesToRemove = new Set<string>([...RETIRED_PLATFORM_CONTEXT_FILES, ...policy.removedFiles]);
  const removed: string[] = [];
  for (const file of filesToRemove) {
    const dest = resolveSafeChildFile(customerDir, file);
    const stat = fs.lstatSync(dest, { throwIfNoEntry: false });
    if (!stat) continue;
    if (stat.isSymbolicLink() || !stat.isFile() || stat.nlink !== 1) {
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
