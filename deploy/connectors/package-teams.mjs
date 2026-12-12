#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { constants, copyFileSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { crc32 } from "node:zlib";

function setting(env, name) {
  const value = env[name]?.trim();
  if (!value) throw new Error("Set " + name + ". See docs/teams.md.");
  return value;
}

function guid(env, name) {
  const value = setting(env, name);
  if (!/^[\da-f]{8}-(?:[\da-f]{4}-){3}[\da-f]{12}$/i.test(value) || /^0{8}-(?:0{4}-){3}0{12}$/.test(value)) {
    throw new Error(name + " must be a nonzero GUID.");
  }
  return value;
}

function publicUrl(env, name) {
  const value = setting(env, name);
  const url = URL.parse(value);
  if (!url || url.protocol !== "https:" || url.username || url.password || url.href.length > 2048) {
    throw new Error(name + " must be an HTTPS URL without credentials (up to 2048 characters).");
  }
  return url.href;
}

export function teamsManifest(env) {
  const manifest = JSON.parse(readFileSync(new URL("./teams-manifest.json", import.meta.url), "utf8"));
  manifest.id = guid(env, "MSTEAMS_MANIFEST_ID");
  manifest.bots[0].botId = guid(env, "MSTEAMS_APP_ID");
  const name = setting(env, "MSTEAMS_ORG_NAME");
  if ([...name].length > 32) throw new Error("MSTEAMS_ORG_NAME must be at most 32 characters.");
  manifest.developer = {
    name,
    websiteUrl: publicUrl(env, "MSTEAMS_WEBSITE_URL"),
    privacyUrl: publicUrl(env, "MSTEAMS_PRIVACY_URL"),
    termsOfUseUrl: publicUrl(env, "MSTEAMS_TERMS_URL"),
  };
  return manifest;
}

function hasPngHeader(bytes, size) {
  return bytes.length >= 33 && bytes.toString("hex", 0, 8) === "89504e470d0a1a0a" &&
    bytes.readUInt32BE(8) === 13 && bytes.toString("latin1", 12, 16) === "IHDR" &&
    bytes.readUInt32BE(16) === size && bytes.readUInt32BE(20) === size;
}

// Validate the PNG container and dimensions. Teams still checks the artwork.
function icon(env, name, size) {
  const bytes = readFileSync(setting(env, name));
  const invalid = new Error(name + " must be a " + size + " × " + size + " PNG.");
  if (!hasPngHeader(bytes, size)) throw invalid;
  let hasData = false;
  for (let offset = 8; offset + 12 <= bytes.length;) {
    const length = bytes.readUInt32BE(offset);
    const end = offset + 8 + length;
    if (end + 4 > bytes.length || crc32(bytes.subarray(offset + 4, end)) !== bytes.readUInt32BE(end)) throw invalid;
    const type = bytes.toString("latin1", offset + 4, offset + 8);
    if (type === "IDAT" && length) hasData = true;
    if (type === "IEND") {
      if (length || !hasData || end + 4 !== bytes.length) throw invalid;
      return bytes;
    }
    offset = end + 4;
  }
  throw invalid;
}

function packageTeams(env, output) {
  const manifest = teamsManifest(env);
  const color = icon(env, "MSTEAMS_COLOR_ICON", 192);
  const outline = icon(env, "MSTEAMS_OUTLINE_ICON", 32);
  const dir = mkdtempSync(join(tmpdir(), "octogee-teams-"));
  try {
    writeFileSync(join(dir, "manifest.json"), JSON.stringify(manifest, null, 2) + "\n");
    writeFileSync(join(dir, "color.png"), color);
    writeFileSync(join(dir, "outline.png"), outline);
    execFileSync("/usr/bin/zip", ["-q", "-X", "app.zip", "manifest.json", "color.png", "outline.png"],
      { cwd: dir, env: {} });
    copyFileSync(join(dir, "app.zip"), output, constants.COPYFILE_EXCL);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

if (import.meta.main) {
  try {
    const output = process.argv[2] ?? "octogee-teams.zip";
    if (process.argv.length > 3 || !output.endsWith(".zip")) {
      throw new Error("Usage: node deploy/connectors/package-teams.mjs [output.zip]");
    }
    packageTeams(process.env, output);
    console.log("Created " + resolve(output));
  } catch (error) {
    console.error(error.code === "EEXIST" ? "Choose a new ZIP path. The output file already exists." : error.message);
    process.exitCode = 1;
  }
}
