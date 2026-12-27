import { createHash } from "node:crypto";
import { mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, expect, it, vi } from "vitest";
import { releaseAssets, stageRelease } from "../../gateway/openclaw-tarball/fetch-release.mjs";

const bytes = (text: string) => Buffer.from(text);
const sha256 = (text: string) => createHash("sha256").update(text).digest("hex");
const pin = {
  sourceSha: "9".repeat(40),
  openclawObject: `openclaw-fork-${sha256("openclaw").slice(0, 8)}.tgz`,
  mattermostObject: `openclaw-mattermost-${sha256("mattermost").slice(0, 8)}.tgz`,
  openclawSha256: sha256("openclaw"),
  mattermostSha256: sha256("mattermost"),
  releaseRepository: "fixture/openclaw",
  releaseTag: "octogee-99999999",
};

describe("pinned OpenClaw release", () => {
  it("names each asset, its public download and the file the image build reads", () => {
    expect(releaseAssets(pin)).toEqual([
      {
        name: pin.openclawObject, sha256: pin.openclawSha256, staged: "openclaw-fork.tgz",
        url: `https://github.com/fixture/openclaw/releases/download/octogee-99999999/${pin.openclawObject}`,
      },
      {
        name: pin.mattermostObject, sha256: pin.mattermostSha256, staged: "openclaw-mattermost-fork.tgz",
        url: `https://github.com/fixture/openclaw/releases/download/octogee-99999999/${pin.mattermostObject}`,
      },
    ]);
  });

  it.each([
    [{ openclawSha256: undefined }, "full sha256"],
    [{ openclawSha256: sha256("other") }, "does not match its object name"],
    [{ releaseRepository: "not a repo" }, "release repository"],
    [{ releaseTag: "" }, "release tag"],
  ])("refuses a pin with %j", (overrides, message) => {
    expect(() => releaseAssets({ ...pin, ...overrides })).toThrow(message);
  });

  it("downloads and stages assets whose digests match the pin", async () => {
    const to = mkdtempSync(join(tmpdir(), "openclaw-release-"));
    const download = vi.fn(async (url: string) => bytes(url.endsWith(pin.openclawObject) ? "openclaw" : "mattermost"));
    await stageRelease(pin, { to, download });
    expect(readFileSync(join(to, "openclaw-fork.tgz"), "utf8")).toBe("openclaw");
    expect(readFileSync(join(to, "openclaw-mattermost-fork.tgz"), "utf8")).toBe("mattermost");
    expect(download).toHaveBeenCalledTimes(2);
  });

  it("stages local copies instead of downloading when given a directory", async () => {
    const from = mkdtempSync(join(tmpdir(), "openclaw-local-"));
    const to = mkdtempSync(join(tmpdir(), "openclaw-release-"));
    writeFileSync(join(from, pin.openclawObject), "openclaw");
    writeFileSync(join(from, pin.mattermostObject), "mattermost");
    const download = vi.fn();
    await stageRelease(pin, { to, from, download });
    expect(download).not.toHaveBeenCalled();
    expect(readFileSync(join(to, "openclaw-fork.tgz"), "utf8")).toBe("openclaw");
  });

  it("refuses an asset whose digest differs from the pin and stages nothing for it", async () => {
    const to = mkdtempSync(join(tmpdir(), "openclaw-release-"));
    await expect(stageRelease(pin, { to, download: async () => bytes("tampered") })).rejects.toThrow(`${pin.openclawObject} has sha256 ${sha256("tampered")}`);
    expect(() => readFileSync(join(to, "openclaw-fork.tgz"))).toThrow();
  });

  it("validates and stages openclaw, mattermost, and aotObject when runtime is bun-aot", async () => {
    const aotPin = {
      ...pin,
      aotObject: `openclaw-aot-${sha256("aot-bundle").slice(0, 8)}.tgz`,
      aotSha256: sha256("aot-bundle"),
    };
    expect(releaseAssets(aotPin, { runtime: "bun-aot" })).toEqual([
      {
        name: aotPin.openclawObject, sha256: aotPin.openclawSha256, staged: "openclaw-fork.tgz",
        url: `https://github.com/fixture/openclaw/releases/download/octogee-99999999/${aotPin.openclawObject}`,
      },
      {
        name: aotPin.mattermostObject, sha256: aotPin.mattermostSha256, staged: "openclaw-mattermost-fork.tgz",
        url: `https://github.com/fixture/openclaw/releases/download/octogee-99999999/${aotPin.mattermostObject}`,
      },
      {
        name: aotPin.aotObject, sha256: aotPin.aotSha256, staged: "openclaw-aot.tgz",
        url: `https://github.com/fixture/openclaw/releases/download/octogee-99999999/${aotPin.aotObject}`,
      },
    ]);
    const to = mkdtempSync(join(tmpdir(), "openclaw-release-aot-"));
    const download = vi.fn(async (url: string) => {
      if (url.endsWith(aotPin.aotObject)) return bytes("aot-bundle");
      if (url.endsWith(aotPin.openclawObject)) return bytes("openclaw");
      return bytes("mattermost");
    });
    await stageRelease(aotPin, { to, runtime: "bun-aot", download });
    expect(readFileSync(join(to, "openclaw-fork.tgz"), "utf8")).toBe("openclaw");
    expect(readFileSync(join(to, "openclaw-aot.tgz"), "utf8")).toBe("aot-bundle");
    expect(readFileSync(join(to, "openclaw-mattermost-fork.tgz"), "utf8")).toBe("mattermost");
    expect(() => releaseAssets(pin, { runtime: "bun-aot" })).toThrow("full sha256");
    expect(() => releaseAssets(pin, { runtime: "invalid" })).toThrow("Unsupported OpenClaw runtime mode: invalid");
  });

  it("defaults runtime from pin.runtimeMode when set to bun-aot and omits openclaw-fork when absent", async () => {
    const aotPin = {
      ...pin,
      aotObject: `openclaw-aot-${sha256("aot-bundle").slice(0, 8)}.tgz`,
      aotSha256: sha256("aot-bundle"),
      runtimeMode: "bun-aot",
    };
    expect(releaseAssets(aotPin).map(asset => asset.staged)).toEqual([
      "openclaw-fork.tgz",
      "openclaw-mattermost-fork.tgz",
      "openclaw-aot.tgz",
    ]);
    const to = mkdtempSync(join(tmpdir(), "openclaw-release-pin-mode-"));
    const download = vi.fn(async (url: string) => {
      if (url.endsWith(aotPin.aotObject)) return bytes("aot-bundle");
      if (url.endsWith(aotPin.openclawObject)) return bytes("openclaw");
      return bytes("mattermost");
    });
    await stageRelease(aotPin, { to, download });
    expect(readFileSync(join(to, "openclaw-aot.tgz"), "utf8")).toBe("aot-bundle");
    expect(readFileSync(join(to, "openclaw-fork.tgz"), "utf8")).toBe("openclaw");

    const { openclawObject: _o, openclawSha256: _s, ...aotOnlyPin } = aotPin;
    expect(releaseAssets(aotOnlyPin).map(asset => asset.staged)).toEqual([
      "openclaw-mattermost-fork.tgz",
      "openclaw-aot.tgz",
    ]);
  });
});
