import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { crc32, deflateSync } from "node:zlib";
import { teamsManifest } from "./package-teams.mjs";

const command = fileURLToPath(new URL("./package-teams.mjs", import.meta.url));
const settings = {
  MSTEAMS_APP_ID: randomUUID(),
  MSTEAMS_MANIFEST_ID: randomUUID(),
  MSTEAMS_ORG_NAME: "Fixture Team",
  MSTEAMS_WEBSITE_URL: "https://example.org/support",
  MSTEAMS_TERMS_URL: "https://example.org/terms",
  MSTEAMS_PRIVACY_URL: "https://example.org/privacy",
};

function chunk(type, data) {
  const buffer = Buffer.alloc(12 + data.length);
  buffer.writeUInt32BE(data.length);
  buffer.write(type, 4);
  data.copy(buffer, 8);
  buffer.writeUInt32BE(crc32(buffer.subarray(4, -4)), buffer.length - 4);
  return buffer;
}

function png(size) {
  const header = Buffer.alloc(13);
  header.writeUInt32BE(size);
  header.writeUInt32BE(size, 4);
  header[8] = 8;
  return Buffer.concat([
    Buffer.from("89504e470d0a1a0a", "hex"), chunk("IHDR", header),
    chunk("IDAT", deflateSync(Buffer.alloc((size + 1) * size))), chunk("IEND", Buffer.alloc(0)),
  ]);
}

function fixture(t) {
  const dir = mkdtempSync(join(tmpdir(), "teams-test-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const output = join(dir, "team package.zip");
  const env = {
    ...settings, PATH: process.env.PATH, MSTEAMS_APP_PASSWORD: randomUUID(),
    MSTEAMS_COLOR_ICON: join(dir, "our logo.png"), MSTEAMS_OUTLINE_ICON: join(dir, "outline.png"),
  };
  writeFileSync(env.MSTEAMS_COLOR_ICON, png(192));
  writeFileSync(env.MSTEAMS_OUTLINE_ICON, png(32));
  const run = () => spawnSync(process.execPath, [command, output], { env, cwd: dir, encoding: "utf8" });
  return { env, output, run };
}

test("builds a three-file package with both identities and only public developer metadata", t => {
  const { env, run, output } = fixture(t);
  const result = run();
  assert.equal(result.status, 0, result.stderr);
  const read = name => execFileSync("/usr/bin/unzip", ["-p", output, name]);
  const entries = execFileSync("/usr/bin/unzip", ["-Z1", output], { encoding: "utf8" });
  assert.deepEqual(entries.trim().split("\n").sort(), ["color.png", "manifest.json", "outline.png"]);
  assert.deepEqual(read("color.png"), png(192));
  assert.deepEqual(read("outline.png"), png(32));
  const manifest = JSON.parse(read("manifest.json"));
  assert.equal(manifest.id, settings.MSTEAMS_MANIFEST_ID);
  assert.equal(manifest.bots[0].botId, settings.MSTEAMS_APP_ID);
  assert.deepEqual(manifest.bots[0].scopes, ["team"]);
  assert.deepEqual(manifest.developer, {
    name: settings.MSTEAMS_ORG_NAME, websiteUrl: settings.MSTEAMS_WEBSITE_URL,
    privacyUrl: settings.MSTEAMS_PRIVACY_URL, termsOfUseUrl: settings.MSTEAMS_TERMS_URL,
  });
  assert.equal(JSON.stringify(manifest).includes(env.MSTEAMS_APP_PASSWORD), false);
  const archive = readFileSync(output);
  assert.match(run().stderr, /already exists/);
  assert.deepEqual(readFileSync(output), archive);
});

test("rejects missing metadata, invalid GUIDs, long names and unsafe URLs", () => {
  for (const key of Object.keys(settings)) {
    assert.throws(() => teamsManifest({ ...settings, [key]: " " }), error => error.message.includes(key));
  }
  assert.throws(() => teamsManifest({ ...settings, MSTEAMS_APP_ID: "bad" }), /MSTEAMS_APP_ID/);
  assert.throws(() => teamsManifest({ ...settings, MSTEAMS_MANIFEST_ID: "00000000-0000-0000-0000-000000000000" }), /GUID/);
  assert.throws(() => teamsManifest({ ...settings, MSTEAMS_ORG_NAME: "a".repeat(33) }), /32/);
  for (const url of ["invalid", "ftp://example.org", "https://user@example.org"]) {
    assert.throws(() => teamsManifest({ ...settings, MSTEAMS_TERMS_URL: url }), /MSTEAMS_TERMS_URL/);
  }
});

test("rejects missing, incorrectly sized, damaged and truncated icons before writing a ZIP", t => {
  const { env, run, output } = fixture(t);
  const damaged = png(32);
  damaged[30] ^= 1;
  for (const data of [Buffer.from("not png"), png(192), png(32).subarray(0, 33), damaged]) {
    writeFileSync(env.MSTEAMS_OUTLINE_ICON, data);
    const result = run();
    assert.equal(result.status, 1);
    assert.match(result.stderr, /MSTEAMS_OUTLINE_ICON/);
    assert.equal(existsSync(output), false);
  }
  delete env.MSTEAMS_COLOR_ICON;
  assert.match(run().stderr, /MSTEAMS_COLOR_ICON/);
});
